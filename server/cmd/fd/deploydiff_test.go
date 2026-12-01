package main

import (
	"bytes"
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"
)

// TestMain 은 이 시험 바이너리를 fd 로도 쓰게 한다: FDT_RUN_AS_FD=1 이면 시험 대신 fd 의 run 을 돈다. README · fd-update 절차
// 시험의 대역 docker 가 `compose run … migrate deploy-diff` 를 이것으로 돌린다 - 사슬이 맞대는 것은 진짜 `fd deploy-diff` 다.
func TestMain(m *testing.M) {
	if os.Getenv("FDT_RUN_AS_FD") == "1" {
		os.Exit(run(os.Args[1:], os.LookupEnv, os.Stdin, os.Stdout, os.Stderr))
	}
	os.Exit(m.Run())
}

// testBinary 는 이 시험 바이너리의 자리다(대역 docker 가 fd 로 부른다).
func testBinary(t *testing.T) string {
	t.Helper()
	p, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// deployRunning 은 도는 배치의 docker inspect 배열이다(실제 inspect 의 꼴 - 서버 토큰 · 이미지가 심은 env · 익명 볼륨도 있다).
const deployRunning = `[
 {"Config":{"Env":["FD_DB=postgres://fd_server@db:5432/flightdeck","FD_LEDGER=/ledger","PGPASSFILE=/run/secrets/fd_pg_server_pgpass","FD_TOKEN=secret-server-token","PATH=/usr/bin"],
   "Labels":{"com.docker.compose.service":"flightdeck","com.docker.compose.project":"0.64.1"}},
  "HostConfig":{"PortBindings":{"7420/tcp":[{"HostIp":"127.0.0.1","HostPort":"7420"}]}},
  "Mounts":[{"Type":"bind","Source":"/home/u/.flightdeck","Destination":"/data"},{"Type":"bind","Source":"/home/u/.flightdeck-ledger","Destination":"/ledger"},
   {"Type":"bind","Source":"/etc/fd/server.pgpass","Destination":"/run/secrets/fd_pg_server_pgpass"},{"Type":"bind","Source":"/repos/one","Destination":"/repos/one"}]},
 {"Config":{"Env":["POSTGRES_DB=flightdeck","PG_VERSION=17"],"Labels":{"com.docker.compose.service":"db"}},
  "HostConfig":{"PortBindings":{}},
  "Mounts":[{"Type":"volume","Name":"flightdeck-pgdata","Destination":"/var/lib/postgresql/data"},{"Type":"volume","Name":"flightdeck-pgrun","Destination":"/var/run/postgresql"},
   {"Type":"volume","Name":"0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef","Destination":"/var/lib/postgresql"}]},
 {"Config":{"Env":["PGHOST=db","PGPORT=5432","PGDATABASE=flightdeck","PGUSER=fd_backup","PGPASSFILE=/run/secrets/fd_pg_backup_pgpass","FD_DB_BACKUP_DIR=/backups/daily"],
   "Labels":{"com.docker.compose.service":"db-backup"}},
  "HostConfig":{"PortBindings":null},
  "Mounts":[{"Type":"bind","Source":"/var/backups/fd","Destination":"/backups"},{"Type":"bind","Source":"/etc/fd/backup.pgpass","Destination":"/run/secrets/fd_pg_backup_pgpass"}]}
]`

// deployRendered 는 그 배치와 같은 다음 기동의 compose config JSON 이다 - 바꿀 칸만 자리 표시(@PUB@ · @LEDGER@ · @DB@ · @VOL@ ·
// @SECRET@)로 둔다. 같은 서비스의 저장소 마운트가 겹치는 것(FD_REPOS2… 의 기본값)도 실제 렌더의 꼴이다.
const deployRendered = `{"name":"0.65.0","services":{
 "db":{"environment":{"POSTGRES_DB":"@DB@"},"volumes":[{"type":"volume","source":"pgdata","target":"/var/lib/postgresql/data"},{"type":"volume","source":"pgrun","target":"/var/run/postgresql"}]},
 "db-backup":{"environment":{"FD_DB_BACKUP_DIR":"/backups/daily","PGDATABASE":"@DB@","PGHOST":"db","PGPASSFILE":"/run/secrets/fd_pg_backup_pgpass","PGPORT":"5432","PGUSER":"fd_backup"},
   "volumes":[{"type":"bind","source":"/var/backups/fd","target":"/backups"}],"secrets":[{"source":"fd_pg_backup_pgpass"}]},
 "flightdeck":{"environment":{"FD_DB":"postgres://fd_server@db:5432/@DB@","FD_LEDGER":"/ledger","FD_TOKEN":"secret-server-token","PGPASSFILE":"/run/secrets/fd_pg_server_pgpass"},
   "ports":[{@PUB@"target":7420,"published":"7420","protocol":"tcp"}],
   "volumes":[{"type":"bind","source":"/home/u/.flightdeck","target":"/data"},{"type":"bind","source":"@LEDGER@","target":"/ledger"},
    {"type":"bind","source":"/repos/one","target":"/repos/one","read_only":true},{"type":"bind","source":"/repos/one","target":"/repos/one","read_only":true}],
   "secrets":[{"source":"fd_pg_server_pgpass"}]},
 "migrate":{"environment":{"FD_DB":"anything"}}},
 "volumes":{"pgdata":{"name":"@VOL@","external":true},"pgrun":{"name":"flightdeck-pgrun","external":true}},
 "secrets":{"fd_pg_backup_pgpass":{"file":"/etc/fd/backup.pgpass"},"fd_pg_server_pgpass":{"file":"@SECRET@"}}}`

func deployRender(over map[string]string) string {
	base := map[string]string{"@PUB@": `"host_ip":"127.0.0.1",`, "@LEDGER@": "/home/u/.flightdeck-ledger", "@DB@": "flightdeck",
		"@VOL@": "flightdeck-pgdata", "@SECRET@": "/etc/fd/server.pgpass"}
	for k, v := range over {
		base[k] = v
	}
	s := deployRendered
	for k, v := range base {
		s = strings.ReplaceAll(s, k, v)
	}
	return s
}

// TestDeployDiffComparesTheStructure 는 fd deploy-diff 가 서비스마다 게시 포트(주소 포함) · 마운트(원본 · 대상, 시크릿 파일 포함) ·
// 원장 환경 키를 맞대고, 다르면 다른 칸의 이름만 내며 1 로 끝나는지다. 같은 렌더는 0 이다 - 렌더에 없는 익명 볼륨 · 이미지 env ·
// 서버 토큰 · one-shot 서비스는 맞대지 않는다.
func TestDeployDiffComparesTheStructure(t *testing.T) {
	for _, tc := range []struct {
		name string
		over map[string]string
		rc   int
		want []string
	}{
		{"같다", nil, 0, nil},
		{"게시 주소가 빠졌다", map[string]string{"@PUB@": ""}, 1, []string{"flightdeck: 게시 포트"}},
		{"게시 주소가 다르다", map[string]string{"@PUB@": `"host_ip":"0.0.0.0",`}, 1, []string{"flightdeck: 게시 포트"}},
		{"원장 기록 자리가 다르다", map[string]string{"@LEDGER@": "/srv/other-ledger"}, 1, []string{"flightdeck: 마운트 /ledger"}},
		{"DB 가 다르다", map[string]string{"@DB@": "other"}, 1, []string{"db: 환경 POSTGRES_DB", "db-backup: 환경 PGDATABASE", "flightdeck: 환경 FD_DB"}},
		{"데이터 볼륨이 다르다", map[string]string{"@VOL@": "other-pgdata"}, 1, []string{"db: 마운트 /var/lib/postgresql/data"}},
		{"서버 pgpass 파일이 다르다", map[string]string{"@SECRET@": "/etc/fd/other.pgpass"}, 1, []string{"flightdeck: 마운트 /run/secrets/fd_pg_server_pgpass"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			rc := runDeployDiff(nil, strings.NewReader(deployRunning+"\n"+deployRender(tc.over)+"\n"), &out)
			var got []string
			for _, ln := range strings.Split(strings.TrimSpace(out.String()), "\n")[1:] {
				got = append(got, strings.TrimSpace(ln))
			}
			if rc != tc.rc || !slices.Equal(got, tc.want) {
				t.Fatalf("rc=%d(기대 %d), 다른 칸 %q(기대 %q):\n%s", rc, tc.rc, got, tc.want, out.String())
			}
			for _, secret := range []string{"secret-server-token", "/srv/other-ledger", "/etc/fd/", "127.0.0.1", "other"} {
				if tc.rc != 0 && strings.Contains(out.String(), secret) && !strings.Contains(strings.Join(tc.want, " "), secret) {
					t.Fatalf("다른 칸의 이름 말고 값(%q)을 냈다:\n%s", secret, out.String())
				}
			}
		})
	}
}

// TestDeployDiffRefusesWhatItCannotCompare 는 맞댈 수 없는 입력이 「같다」가 아니라는 것이다: 서비스의 도는 컨테이너가 없거나
// 둘이거나, 렌더에 없으면 다르다(1). 입력을 못 읽거나 인자를 받으면 2 다.
func TestDeployDiffRefusesWhatItCannotCompare(t *testing.T) {
	var running []json.RawMessage
	if err := json.Unmarshal([]byte(deployRunning), &running); err != nil {
		t.Fatal(err)
	}
	arr := func(cs ...json.RawMessage) string { b, _ := json.Marshal(cs); return string(b) }
	render := deployRender(nil)
	for _, tc := range []struct {
		name, in string
		args     []string
		rc       int
		want     string
	}{
		{"db 컨테이너가 없다", arr(running[0], running[2]) + render, nil, 1, "db: 도는 컨테이너가 없다"},
		{"서버 컨테이너가 둘이다", arr(running[0], running[0], running[1], running[2]) + render, nil, 1, "flightdeck: 도는 컨테이너가 둘 이상이다"},
		{"렌더에 db-backup 이 없다", deployRunning + strings.Replace(render, `"db-backup":`, `"db-backup-gone":`, 1), nil, 1, "db-backup: 다음 기동의 렌더에 없다"},
		{"렌더가 없다", deployRunning, nil, 2, "둘째 입력"},
		{"inspect 가 배열이 아니다", `{"x":1}` + render, nil, 2, "첫 입력"},
		{"인자를 받았다", deployRunning + render, []string{"--db", "x"}, 2, "인자를 받지 않는다"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			if rc := runDeployDiff(tc.args, strings.NewReader(tc.in), &out); rc != tc.rc || !strings.Contains(out.String(), tc.want) {
				t.Fatalf("rc=%d(기대 %d), %q 가 없다:\n%s", rc, tc.rc, tc.want, out.String())
			}
		})
	}
}

// TestDeployDiffRunsTheServerStartGate 는 포트 · 마운트 · 원장 환경이 같아도 다음 기동의 서버가 기동 판정에서 서면 deploy-diff 가
// 1 로 끝나는지다 - 렌더의 flightdeck 환경 · 기동 명령으로 서버와 같은 판정(parseServeFlags · judgeServeStart)을 돌리고, 원장의
// 인증 단계 표지 판정(auth.JudgeLedgerMode)을 도는 서버의 FD_AUTH 와 맞댄다. 줄은 거절 코드 · 칸 이름뿐이다(처방 글 · 값을 안 낸다).
func TestDeployDiffRunsTheServerStartGate(t *testing.T) {
	str := func(s string) *string { return &s }
	run := func(t *testing.T, runningEnv []string, env map[string]*string, entry, command []string) (int, string) {
		t.Helper()
		var running []map[string]any
		var next map[string]any
		if err := json.Unmarshal([]byte(deployRunning), &running); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal([]byte(deployRender(nil)), &next); err != nil {
			t.Fatal(err)
		}
		cfg := running[0]["Config"].(map[string]any)
		for _, kv := range runningEnv {
			cfg["Env"] = append(cfg["Env"].([]any), kv)
		}
		fd := next["services"].(map[string]any)["flightdeck"].(map[string]any)
		e := fd["environment"].(map[string]any)
		for k, v := range env {
			if v == nil {
				delete(e, k)
			} else {
				e[k] = *v
			}
		}
		if entry != nil {
			fd["entrypoint"] = entry
		}
		if command != nil {
			fd["command"] = command
		}
		a, _ := json.Marshal(running)
		b, _ := json.Marshal(next)
		var out bytes.Buffer
		rc := runDeployDiff(nil, strings.NewReader(string(a)+"\n"+string(b)+"\n"), &out)
		return rc, out.String()
	}
	proxy := map[string]*string{"FD_TLS": str("proxy"), "FD_TRUSTED_PROXY": str("172.16.0.0/12")}
	with := func(base map[string]*string, kv ...string) map[string]*string {
		m := map[string]*string{}
		for k, v := range base {
			m[k] = v
		}
		for i := 0; i+1 < len(kv); i += 2 {
			if kv[i+1] == "<nil>" {
				m[kv[i]] = nil
			} else {
				m[kv[i]] = str(kv[i+1])
			}
		}
		return m
	}
	for _, tc := range []struct {
		name           string
		running        []string
		env            map[string]*string
		entry, command []string
		want           string // 빈 글이면 지난다(0)
	}{
		{"그대로", nil, nil, nil, nil, ""},
		{"신뢰 프록시를 갖춘 proxy", nil, proxy, nil, nil, ""},
		{"FD_TLS=proxy 인데 신뢰 프록시가 없다", nil, with(nil, "FD_TLS", "proxy"), nil, nil, "flightdeck: 기동 판정 거절(tls) - 칸 FD_TLS · FD_TLS_CERT · FD_TLS_KEY · FD_TRUSTED_PROXY"},
		{"공백뿐인 토큰", nil, with(nil, "FD_TOKEN", "  "), nil, nil, "flightdeck: 기동 판정 거절(token-blank) - 칸 FD_TOKEN"},
		{"모르는 인증 단계", nil, with(nil, "FD_AUTH", "bogus"), nil, nil, "flightdeck: 기동 판정 거절(auth-mode) - 칸 FD_AUTH"},
		{"토큰 없는 transition 이 모든 인터페이스에서 듣는다", nil, with(nil, "FD_TOKEN", "<nil>"), nil, nil, "flightdeck: 기동 판정 거절(anonymous) - 칸 FD_TOKEN"},
		{"토큰 없는 transition 이 FD_ADDR 로 루프백에 묶였다", nil, with(nil, "FD_TOKEN", "", "FD_ADDR", "127.0.0.1:7420"), nil, nil, ""},
		{"토큰 없는 transition 이 기동 명령의 --addr 로 루프백에 묶였다", nil, with(nil, "FD_TOKEN", ""), nil, []string{"serve", "--addr", "127.0.0.1:7420"}, ""},
		{"accounts 가 루프백 밖 평문으로 듣는다", nil, with(nil, "FD_AUTH", "accounts"), nil, nil, "flightdeck: 기동 판정 거절(bind) - 칸 FD_ADDR"},
		{"좁힌 원장을 FD_AUTH 없이 띄운다", []string{"FD_AUTH=accounts"}, proxy, nil, nil, "flightdeck: 기동 판정 거절(ledger-mode) - 칸 FD_AUTH"},
		{"좁힌 원장을 accounts 로 띄운다", []string{"FD_AUTH=accounts"}, with(proxy, "FD_AUTH", "accounts"), nil, nil, ""},
		{"serve 가 아닌 기동 명령", nil, nil, nil, []string{"doctor"}, "flightdeck: 기동 판정 거절(command)"},
		{"진입점을 바꿨다", nil, nil, []string{"/bin/sh"}, nil, "flightdeck: 기동 판정 거절(command)"},
		{"serve 플래그를 못 읽는다", nil, nil, nil, []string{"serve", "--rate-per-minute", "many"}, "flightdeck: 기동 판정 거절(command)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rc, out := run(t, tc.running, tc.env, tc.entry, tc.command)
			if tc.want == "" {
				if rc != 0 || !strings.Contains(out, "deploy-diff: 같다") {
					t.Fatalf("기동 판정을 지날 렌더인데 rc=%d:\n%s", rc, out)
				}
				return
			}
			if rc != 1 || !strings.Contains(out, tc.want) || strings.Contains(out, "다음 기동이 도는 컨테이너와 다르다") {
				t.Fatalf("rc=%d(기대 1), %q 가 없거나 구조 차이로 냈다:\n%s", rc, tc.want, out)
			}
			for _, leak := range []string{"secret-server-token", "172.16.0.0", "CIDR", "bogus", "평문 HTTP", "many"} {
				if strings.Contains(out, leak) {
					t.Fatalf("거절 코드 · 칸 이름 말고 값 · 처방 글(%q)을 냈다:\n%s", leak, out)
				}
			}
		})
	}
}
