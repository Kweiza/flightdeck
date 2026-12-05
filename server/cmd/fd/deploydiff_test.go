package main

import (
	"bytes"
	"crypto/x509"
	"encoding/binary"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// TestMain 은 이 시험 바이너리를 fd 로도 쓰게 한다: FDT_RUN_AS_FD=1 이면 시험 대신 fd 의 run 을 돈다. README · fd-update 절차
// 시험의 대역 docker 가 `compose run … flightdeck deploy-diff` 를 이것으로 돌린다 - 사슬이 맞대는 것은 진짜 `fd deploy-diff` 다.
// FDT_PROC_NET_ROUTE 가 있으면 그 파일을 일회 컨테이너의 경로 표(procNetRoute)로 읽는다 - 제품 바이너리에는 이 손잡이가 없다.
func TestMain(m *testing.M) {
	if os.Getenv("FDT_RUN_AS_FD") == "1" {
		if p := os.Getenv("FDT_PROC_NET_ROUTE"); p != "" {
			procNetRoute = p
		}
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
	t.Setenv("HOME", t.TempDir())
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
	t.Setenv("HOME", t.TempDir())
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

// deployCase 는 기동 판정 시험의 입력이다: 도는 서버에 덧붙일 env · 기동 명령(Cmd), 렌더의 flightdeck 환경(nil 값은 지운다) ·
// entrypoint · command(nil 이면 렌더에 안 적는다 - 빈 목록은 `[]` 로 적힌다).
type deployCase struct {
	runningEnv, runningCmd []string
	env                    map[string]*string
	entry, command         []string
}

// runDeployCase 는 deployRunning · deployRender(nil) 에 c 를 얹어 fd deploy-diff 를 돌린다.
func runDeployCase(t *testing.T, c deployCase) (int, string) {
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
	for _, kv := range c.runningEnv {
		cfg["Env"] = append(cfg["Env"].([]any), kv)
	}
	if c.runningCmd != nil {
		cfg["Cmd"] = c.runningCmd
	}
	fd := next["services"].(map[string]any)["flightdeck"].(map[string]any)
	e := fd["environment"].(map[string]any)
	for k, v := range c.env {
		if v == nil {
			delete(e, k)
		} else {
			e[k] = *v
		}
	}
	if c.entry != nil {
		fd["entrypoint"] = c.entry
	}
	if c.command != nil {
		fd["command"] = c.command
	}
	a, _ := json.Marshal(running)
	b, _ := json.Marshal(next)
	var out bytes.Buffer
	rc := runDeployDiff(nil, strings.NewReader(string(a)+"\n"+string(b)+"\n"), &out)
	return rc, out.String()
}

// writeTLSPair 는 dir 에 자체 서명 인증서와 그 키를 PEM 으로 쓰고 두 경로를 낸다.
func writeTLSPair(t *testing.T, dir, name string) (cert, key string) {
	t.Helper()
	c, der := selfSignedCert(t, name)
	kd, err := x509.MarshalPKCS8PrivateKey(c.PrivateKey)
	if err != nil {
		t.Fatal(err)
	}
	cert, key = filepath.Join(dir, name+".crt"), filepath.Join(dir, name+".key")
	if err := os.WriteFile(cert, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(key, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: kd}), 0o600); err != nil {
		t.Fatal(err)
	}
	return cert, key
}

// TestDeployDiffRunsTheServerStartGate 는 포트 · 마운트 · 원장 환경이 같아도 다음 기동의 서버가 기동 판정에서 서면 deploy-diff 가
// 1 로 끝나는지다 - 렌더의 flightdeck 환경 · 기동 명령으로 서버와 같은 판정(parseServeFlags · judgeServeStart · auth.ServerTLSConfig ·
// ledgerGate)을 돌리고, 원장의 인증 단계 표지 판정(auth.JudgeLedgerMode)을 도는 서버의 FD_AUTH 와 맞댄다. 줄은 거절 코드 · 칸
// 이름뿐이다(처방 글 · 값 · 인증서 경로를 안 낸다). FD_TLS=files 는 인증서와 키를 실제로 읽어 짝을 잰다. `command: []` 는 이미지
// 기본값이 아니라 빈 명령이고, 기동 명령의 --db 는 FD_DB 대신 원장 관문을 지난다.
func TestDeployDiffRunsTheServerStartGate(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home) // 원장 관문이 재는 이 환경의 SQLite 원장 자리(~/.flightdeck/fd.db) - 시험 밖 원장을 안 본다
	certDir := t.TempDir()
	cert, key := writeTLSPair(t, certDir, "fd.example")
	_, otherKey := writeTLSPair(t, certDir, "other.example")
	str := func(s string) *string { return &s }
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
	files := func(c, k string) map[string]*string {
		return with(nil, "FD_TLS", "files", "FD_TLS_CERT", c, "FD_TLS_KEY", k)
	}
	sqliteDB := []string{"serve", "--db", "/data/fd.db"}
	pgDB := []string{"serve", "--db", "postgres://fd_server@db:5432/flightdeck"}
	for _, tc := range []struct {
		name string
		c    deployCase
		want string // 빈 글이면 지난다(0)
	}{
		{"그대로", deployCase{}, ""},
		{"신뢰 프록시를 갖춘 proxy", deployCase{env: proxy}, ""},
		{"FD_TLS=proxy 인데 신뢰 프록시가 없다", deployCase{env: with(nil, "FD_TLS", "proxy")}, "flightdeck: 기동 판정 거절(tls) - 칸 FD_TLS · FD_TLS_CERT · FD_TLS_KEY · FD_TRUSTED_PROXY"},
		{"공백뿐인 토큰", deployCase{env: with(nil, "FD_TOKEN", "  ")}, "flightdeck: 기동 판정 거절(token-blank) - 칸 FD_TOKEN"},
		{"모르는 인증 단계", deployCase{env: with(nil, "FD_AUTH", "bogus")}, "flightdeck: 기동 판정 거절(auth-mode) - 칸 FD_AUTH"},
		{"토큰 없는 transition 이 모든 인터페이스에서 듣는다", deployCase{env: with(nil, "FD_TOKEN", "<nil>")}, "flightdeck: 기동 판정 거절(anonymous) - 칸 FD_TOKEN"},
		{"토큰 없는 transition 이 FD_ADDR 로 루프백에 묶였다", deployCase{env: with(nil, "FD_TOKEN", "", "FD_ADDR", "127.0.0.1:7420")}, ""},
		{"토큰 없는 transition 이 기동 명령의 --addr 로 루프백에 묶였다", deployCase{env: with(nil, "FD_TOKEN", ""), runningCmd: []string{"serve", "--addr", "127.0.0.1:7420"}, command: []string{"serve", "--addr", "127.0.0.1:7420"}}, ""},
		{"accounts 가 루프백 밖 평문으로 듣는다", deployCase{env: with(nil, "FD_AUTH", "accounts")}, "flightdeck: 기동 판정 거절(bind) - 칸 FD_ADDR"},
		{"평문 사설망을 accounts 로 띄운다", deployCase{env: with(nil, "FD_AUTH", "accounts", "FD_TLS", "plaintext-private", "FD_ALLOWED_HOSTS", "nas.local")}, ""},
		{"평문 사설망을 전환 단계로 띄운다", deployCase{env: with(nil, "FD_TLS", "plaintext-private")}, "flightdeck: 기동 판정 거절(tls) - 칸 FD_TLS"},
		{"평문 사설망에 신뢰 프록시가 남았다", deployCase{env: with(proxy, "FD_AUTH", "accounts", "FD_TLS", "plaintext-private")}, "flightdeck: 기동 판정 거절(tls) - 칸 FD_TLS"},
		{"평문 사설망이 공인 주소에 묶인다", deployCase{env: with(nil, "FD_AUTH", "accounts", "FD_TLS", "plaintext-private", "FD_ADDR", "203.0.113.9:7420")}, "flightdeck: 기동 판정 거절(bind) - 칸 FD_ADDR"},
		{"다른 모드에 허용 이름이 남았다", deployCase{env: with(proxy, "FD_ALLOWED_HOSTS", "nas.local")}, "flightdeck: 기동 판정 거절(tls) - 칸 FD_TLS"},
		{"좁힌 원장을 FD_AUTH 없이 띄운다", deployCase{runningEnv: []string{"FD_AUTH=accounts"}, env: proxy}, "flightdeck: 기동 판정 거절(ledger-mode) - 칸 FD_AUTH"},
		{"좁힌 원장을 accounts 로 띄운다", deployCase{runningEnv: []string{"FD_AUTH=accounts"}, env: with(proxy, "FD_AUTH", "accounts")}, ""},
		{"serve 가 아닌 기동 명령", deployCase{command: []string{"doctor"}}, "flightdeck: 기동 판정 거절(command)"},
		{"빈 기동 명령(command: [])", deployCase{command: []string{}}, "flightdeck: 기동 판정 거절(command)"},
		{"진입점을 바꿨다", deployCase{entry: []string{"/bin/sh"}}, "flightdeck: 기동 판정 거절(command)"},
		{"빈 진입점(entrypoint: [])", deployCase{entry: []string{}}, "flightdeck: 기동 판정 거절(command)"},
		{"serve 플래그를 못 읽는다", deployCase{command: []string{"serve", "--rate-per-minute", "many"}}, "flightdeck: 기동 판정 거절(command)"},
		{"인증서와 키가 짝이다", deployCase{env: files(cert, key)}, ""},
		{"키가 다른 인증서의 것이다", deployCase{env: files(cert, otherKey)}, "flightdeck: 기동 판정 거절(tls-files) - 칸 FD_TLS_CERT · FD_TLS_KEY"},
		{"키 파일 이름을 잘못 적었다", deployCase{env: files(cert, key+".missing")}, "flightdeck: 기동 판정 거절(tls-files) - 칸 FD_TLS_CERT · FD_TLS_KEY"},
		{"기동 명령의 --db 가 SQLite 원장이다", deployCase{runningCmd: sqliteDB, command: sqliteDB}, "flightdeck: 기동 판정 거절(ledger) - 칸 FD_DB · command --db"},
		{"기동 명령의 --db 가 Postgres 원장이다", deployCase{runningCmd: pgDB, command: pgDB}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rc, out := runDeployCase(t, tc.c)
			if tc.want == "" {
				if rc != 0 || !strings.Contains(out, "deploy-diff: 같다") {
					t.Fatalf("기동 판정을 지날 렌더인데 rc=%d:\n%s", rc, out)
				}
				return
			}
			if rc != 1 || !strings.Contains(out, tc.want) || strings.Contains(out, "다음 기동이 도는 컨테이너와 다르다") {
				t.Fatalf("rc=%d(기대 1), %q 가 없거나 구조 차이로 냈다:\n%s", rc, tc.want, out)
			}
			for _, leak := range []string{"secret-server-token", "172.16.0.0", "CIDR", "bogus", "평문 HTTP", "many", certDir, "/data/fd.db", "README",
				"nas.local", "203.0.113.9", "사설"} {
				if strings.Contains(out, leak) {
					t.Fatalf("거절 코드 · 칸 이름 말고 값 · 처방 글(%q)을 냈다:\n%s", leak, out)
				}
			}
		})
	}
}

// TestDeployDiffGatesTheLedgerOutsideTheCommand 는 기동 명령에 --db 가 없으면 서버처럼 이 환경의 SQLite 원장 자리(HOME 의
// ~/.flightdeck/fd.db, 컨테이너면 /data/fd.db)에 이관 표지 없는 원장이 남았는지 재고(ledgerGate), --db 로 Postgres 원장을
// 명시하면 재지 않는다는 것이다.
func TestDeployDiffGatesTheLedgerOutsideTheCommand(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	if err := os.MkdirAll(filepath.Join(home, ".flightdeck"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".flightdeck", "fd.db"), []byte("SQLite format 3\x00"), 0o600); err != nil {
		t.Fatal(err)
	}
	if rc, out := runDeployCase(t, deployCase{}); rc != 1 || !strings.Contains(out, "flightdeck: 기동 판정 거절(ledger) - 칸 FD_DB · command --db") {
		t.Fatalf("이관 표지 없는 SQLite 원장 옆의 기동을 받았다(rc=%d):\n%s", rc, out)
	}
	pgDB := []string{"serve", "--db", "postgres://fd_server@db:5432/flightdeck"}
	if rc, out := runDeployCase(t, deployCase{runningCmd: pgDB, command: pgDB}); rc != 0 {
		t.Fatalf("--db 로 명시한 Postgres 원장을 거절했다(rc=%d):\n%s", rc, out)
	}
}

// TestDeployDiffComparesTheServeCommandLedger 는 다음 기동의 기동 명령 --db 가 도는 서버와 다르면(FD_DB 는 같아도) 다르다는 것이다 -
// --db 는 FD_DB 보다 먼저인 원장이다. 줄은 칸 이름뿐이다.
func TestDeployDiffComparesTheServeCommandLedger(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	other := []string{"serve", "--db", "postgres://fd_server@db:5432/other"}
	for _, tc := range []struct {
		name            string
		running, render []string
		rc              int
	}{
		{"둘 다 --db 가 없다", nil, nil, 0},
		{"다음 기동만 --db 로 다른 원장을 고른다", nil, other, 1},
		{"도는 서버만 --db 로 띄웠다", other, nil, 1},
		{"같은 --db", other, other, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rc, out := runDeployCase(t, deployCase{runningCmd: tc.running, command: tc.render})
			if rc != tc.rc || (tc.rc == 1) != strings.Contains(out, "flightdeck: 기동 명령 --db") {
				t.Fatalf("rc=%d(기대 %d):\n%s", rc, tc.rc, out)
			}
			if strings.Contains(out, "/other") {
				t.Fatalf("칸 이름 말고 값을 냈다:\n%s", out)
			}
		})
	}
}

// routeHex 는 커널이 경로 표의 주소 칸에 찍는 꼴이다: 네트워크 순서의 32비트를 이 기계의 바이트 순서로 읽어 %08X.
func routeHex(a netip.Addr) string {
	b := a.As4()
	return fmt.Sprintf("%08X", binary.NativeEndian.Uint32(b[:]))
}

// routeTable 은 /proc/net/route 꼴의 표다: 머리 한 줄, 망 안 경로 하나, 그리고 기본 경로마다 한 줄(gws). 주소 칸은 routeHex 꼴이라
// 시험이 어느 바이트 순서의 기계에서도 커널과 같은 표를 만든다.
func routeTable(gws ...netip.Addr) string {
	var sb strings.Builder
	sb.WriteString("Iface\tDestination\tGateway \tFlags\tRefCnt\tUse\tMetric\tMask\t\tMTU\tWindow\tIRTT                                                       \n")
	for _, gw := range gws {
		fmt.Fprintf(&sb, "eth0\t00000000\t%s\t0003\t0\t0\t0\t00000000\t0\t0\t0                                                                               \n", routeHex(gw))
	}
	net := netip.MustParseAddr("198.18.0.0")
	fmt.Fprintf(&sb, "eth0\t%s\t00000000\t0001\t0\t0\t0\t%s\t0\t0\t0                                                                               \n", routeHex(net), routeHex(netip.MustParseAddr("255.255.255.0")))
	return sb.String()
}

// TestDefaultGatewayV4ReadsTheKernelRouteTable 는 경로 표에서 기본 경로의 게이트웨이를 읽고, 모르는 것(머리가 그 꼴이 아니다 · 칸을 못
// 읽는다 · 기본 경로가 없다 · 둘이 다르다 · 0.0.0.0 · 게이트웨이 플래그가 없다 · 마스크가 0 이 아니다)을 한 값으로 고르지 않는다는
// 것이다. 실제 커널이 찍는 꼴(머리의 `Gateway ` · 줄 끝의 공백 · 탭)을 그대로 쓴다.
func TestDefaultGatewayV4ReadsTheKernelRouteTable(t *testing.T) {
	a, b := netip.MustParseAddr("192.0.2.1"), netip.MustParseAddr("198.51.100.1")
	noGatewayFlag := strings.Replace(routeTable(a), "\t0003\t", "\t0001\t", 1)
	down := strings.Replace(routeTable(a), "\t0003\t", "\t0002\t", 1)
	splitHalf := strings.Replace(routeTable(a), "\t0003\t0\t0\t0\t00000000\t", "\t0003\t0\t0\t0\t"+routeHex(netip.MustParseAddr("128.0.0.0"))+"\t", 1)
	for _, tc := range []struct {
		name, table string
		want        netip.Addr // 영값이면 모른다
	}{
		{"기본 경로 하나", routeTable(a), a},
		{"같은 게이트웨이의 기본 경로 둘", routeTable(a, a), a},
		{"게이트웨이가 다른 기본 경로 둘", routeTable(a, b), netip.Addr{}},
		{"기본 경로가 없다", routeTable(), netip.Addr{}},
		{"게이트웨이 플래그가 없다(직접 붙은 기본 경로)", noGatewayFlag, netip.Addr{}},
		{"꺼진 경로", down, netip.Addr{}},
		{"게이트웨이가 0.0.0.0", routeTable(netip.IPv4Unspecified()), netip.Addr{}},
		{"목적지 0 의 반쪽 경로(0.0.0.0/1 - 기본 경로가 아니다)", splitHalf, netip.Addr{}},
		{"빈 글", "", netip.Addr{}},
		{"머리가 다른 표", strings.Replace(routeTable(a), "Gateway", "Via", 1), netip.Addr{}},
		{"칸이 모자란 줄", routeTable(a) + "eth0\t00000000\n", netip.Addr{}},
		{"16진이 아닌 주소", strings.Replace(routeTable(a), "\t00000000\t", "\tzzzzzzzz\t", 1), netip.Addr{}},
	} {
		got, ok := defaultGatewayV4(tc.table)
		if ok != tc.want.IsValid() || got != tc.want {
			t.Errorf("%s: %v %v (기대 %v)", tc.name, got, ok, tc.want)
		}
	}
	// nextGateway 는 procNetRoute 의 파일을 읽는다 - 없으면 모른다.
	dir := t.TempDir()
	defer func(p string) { procNetRoute = p }(procNetRoute)
	procNetRoute = filepath.Join(dir, "route")
	if _, ok := nextGateway(); ok {
		t.Fatal("경로 표가 없는데 게이트웨이를 냈다")
	}
	mustWrite(t, procNetRoute, routeTable(b))
	if got, ok := nextGateway(); !ok || got != b {
		t.Fatalf("경로 표의 게이트웨이를 못 읽었다: %v %v", got, ok)
	}
}

// TestDeployDiffGatesTheNextProxyPeer 는 도는 서버가 제 망 게이트웨이를 신뢰 프록시로 받는 배치(FD_TLS=proxy)에서, 다음 기동의 망
// 게이트웨이(새 판 일회 컨테이너의 기본 경로)가 다음 기동의 신뢰 프록시 밖이거나 모르면 deploy-diff 가 1 로 끝나고 고칠 줄을 내는지다.
// 술어의 겹마다 따로 잰다: 도는 서버가 proxy 가 아니다 · 제 게이트웨이를 안 믿는다 · 게이트웨이를 안 냈다 · 신뢰 목록을 못 읽는다 ·
// 다음 기동이 proxy 가 아니다면 재지 않는다(게이트웨이를 읽지도 않는다).
// ★ compose 프로젝트 이름이 판 디렉토리라 판올림마다 망이 새로 생기던 때, 선택 파일의 FD_TRUSTED_PROXY(옛 게이트웨이 /32)가 어긋나
// 새 서버가 모든 요청을 403 으로 거절했다 - 기동 판정 · 구조 맞대기는 그것을 못 본다.
func TestDeployDiffGatesTheNextProxyPeer(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	const was, now = "192.0.2.1", "198.51.100.1"
	str := func(s string) *string { return &s }
	proxyTo := func(list string) map[string]*string {
		return map[string]*string{"FD_TLS": str("proxy"), "FD_TRUSTED_PROXY": str(list)}
	}
	running := []string{"FD_TLS=proxy", "FD_TRUSTED_PROXY=" + was + "/32"}
	for _, tc := range []struct {
		name       string
		runningEnv []string
		gateways   map[string]string // 도는 서버의 망 → 게이트웨이(nil 이면 NetworkSettings 가 없다)
		next       map[string]*string
		gw         string // 다음 기동의 망 게이트웨이(빈 글이면 못 읽었다)
		want       string // 빈 글이면 지난다(0)
		asks       bool   // 다음 기동의 게이트웨이를 읽는가
	}{
		{"게이트웨이가 그대로다", running, map[string]string{"v1_default": was}, proxyTo(was + "/32"), was, "", true},
		{"다음 게이트웨이를 선택 파일에 적었다", running, map[string]string{"v1_default": was}, proxyTo(now + "/32"), now, "", true},
		{"다음 신뢰 목록이 범위로 덮는다", running, map[string]string{"v1_default": was}, proxyTo("198.51.100.0/24"), now, "", true},
		{"다음 게이트웨이가 신뢰 밖이다", running, map[string]string{"v1_default": was}, proxyTo(was + "/32"), now,
			"flightdeck: 프록시 피어 판정 거절(proxy-peer) - 칸 FD_TRUSTED_PROXY", true},
		{"다음 게이트웨이를 못 읽었다", running, map[string]string{"v1_default": was}, proxyTo(was + "/32"), "",
			"flightdeck: 프록시 피어 판정 거절(proxy-peer-unknown) - 칸 FD_TRUSTED_PROXY", true},
		{"망 둘 중 하나의 게이트웨이를 믿는다", running, map[string]string{"a": "203.0.113.1", "b": was}, proxyTo(was + "/32"), now,
			"flightdeck: 프록시 피어 판정 거절(proxy-peer)", true},
		{"도는 서버가 proxy 가 아니다", []string{"FD_TRUSTED_PROXY=" + was + "/32"}, map[string]string{"v1_default": was}, proxyTo(was + "/32"), now, "", false},
		{"도는 서버가 제 게이트웨이를 안 믿는다(프록시가 다른 자리)", []string{"FD_TLS=proxy", "FD_TRUSTED_PROXY=203.0.113.0/24"},
			map[string]string{"v1_default": was}, proxyTo("203.0.113.0/24"), now, "", false},
		{"도는 서버의 신뢰 목록을 못 읽는다", []string{"FD_TLS=proxy", "FD_TRUSTED_PROXY=" + was + "/32,???"}, map[string]string{"v1_default": was},
			proxyTo(was + "/32"), now, "", false},
		{"도는 서버의 게이트웨이가 없다", running, nil, proxyTo(was + "/32"), now, "", false},
		{"도는 서버의 게이트웨이가 빈 글이다", running, map[string]string{"host": ""}, proxyTo(was + "/32"), now, "", false},
		{"다음 기동이 proxy 가 아니다", running, map[string]string{"v1_default": was}, map[string]*string{"FD_TLS": nil, "FD_TRUSTED_PROXY": nil}, now, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var r []map[string]any
			var n map[string]any
			if err := json.Unmarshal([]byte(deployRunning), &r); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal([]byte(deployRender(nil)), &n); err != nil {
				t.Fatal(err)
			}
			cfg := r[0]["Config"].(map[string]any)
			for _, kv := range tc.runningEnv {
				cfg["Env"] = append(cfg["Env"].([]any), kv)
			}
			if tc.gateways != nil {
				nets := map[string]any{}
				for name, gw := range tc.gateways {
					nets[name] = map[string]any{"Gateway": gw, "IPAddress": "192.0.2.200"}
				}
				r[0]["NetworkSettings"] = map[string]any{"Networks": nets}
			}
			e := n["services"].(map[string]any)["flightdeck"].(map[string]any)["environment"].(map[string]any)
			for k, v := range tc.next {
				if v == nil {
					delete(e, k)
				} else {
					e[k] = *v
				}
			}
			a, _ := json.Marshal(r)
			b, _ := json.Marshal(n)
			asked := false
			gateway := func() (netip.Addr, bool) {
				asked = true
				if tc.gw == "" {
					return netip.Addr{}, false
				}
				return netip.MustParseAddr(tc.gw), true
			}
			var out bytes.Buffer
			rc := deployDiffWith(nil, strings.NewReader(string(a)+"\n"+string(b)+"\n"), &out, gateway)
			if asked != tc.asks {
				t.Errorf("다음 기동의 게이트웨이를 읽었나 %v(기대 %v) - 근거 없는 배치에서 이 컨테이너의 경로 표를 읽지 않는다", asked, tc.asks)
			}
			if tc.want == "" {
				if rc != 0 || !strings.Contains(out.String(), "deploy-diff: 같다") {
					t.Fatalf("지날 배치인데 rc=%d:\n%s", rc, out.String())
				}
				return
			}
			if rc != 1 || !strings.Contains(out.String(), tc.want) || strings.Contains(out.String(), "기동 판정 거절") || strings.Contains(out.String(), "도는 컨테이너와 다르다") {
				t.Fatalf("rc=%d(기대 1), %q 가 없거나 다른 거절로 냈다:\n%s", rc, tc.want, out.String())
			}
			// 고칠 줄은 잰 게이트웨이 하나의 /32 다. 그 밖의 값(서버 토큰 · 도는 서버 · 렌더의 신뢰 목록)은 안 낸다.
			if fix := "FD_TRUSTED_PROXY=" + tc.gw + "/32 로 고치고"; tc.gw != "" && !strings.Contains(out.String(), fix) {
				t.Errorf("고칠 줄 %q 를 안 냈다:\n%s", fix, out.String())
			}
			for _, leak := range []string{"secret-server-token", was, "203.0.113", "192.0.2.200"} {
				if strings.Contains(out.String(), leak) {
					t.Errorf("잰 게이트웨이 말고 입력의 값(%q)을 냈다:\n%s", leak, out.String())
				}
			}
		})
	}
}
