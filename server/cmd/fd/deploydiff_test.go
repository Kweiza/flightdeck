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
