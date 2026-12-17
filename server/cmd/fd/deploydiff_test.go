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
	"time"
)

// TestMain 은 이 시험 바이너리를 fd 로도 쓰게 한다: FDT_RUN_AS_FD=1 이면 시험 대신 fd 의 run 을 돈다. README · fd-update 절차
// 시험의 대역 docker 가 `compose run … flightdeck deploy-diff` 를 이것으로 돌린다 - 사슬이 맞대는 것은 진짜 `fd deploy-diff` 다.
// FDT_PROC_NET_ROUTE · FDT_PROC_NET_IPV6_ROUTE 의 파일을 일회 컨테이너의 경로 표(procNetRoute · procNetIPv6Route)로 읽는다 - 제품 바이너리에는
// 이 손잡이가 없다.
// testTurnWindow 는 시험 프로세스 안 훅의 창 식별자다(TestMain 이 turnWindowOf 를 이 값으로 바꾼다 - 빈 글이면 「창을 못 가림」).
var testTurnWindow = "w-test-1"

// realTurnWindowOf 는 TestMain 이 바꾸기 전의 실제 창 식별 함수다(패키지 변수 초기화는 TestMain 보다 먼저다).
var realTurnWindowOf = turnWindowOf

func TestMain(m *testing.M) {
	if os.Getenv("FDT_RUN_AS_FD") == "1" {
		// 경로 표 자리는 이 손잡이로만 준다 - 없으면 빈 자리(못 읽음 = 모름)다. 시험 기계의 진짜 /proc 를 읽지 않는다.
		procNetRoute, procNetIPv6Route = os.Getenv("FDT_PROC_NET_ROUTE"), os.Getenv("FDT_PROC_NET_IPV6_ROUTE")
		gateChildSetup() // 출시 관문 시험(settle_gate_test.go)의 손잡이 - 그 환경이 없으면 아무것도 안 한다
		os.Exit(run(os.Args[1:], os.LookupEnv, os.Stdin, os.Stdout, os.Stderr))
	}
	// 시험 프로세스 안에서 도는 훅은 정산 자식을 띄우지 않는다 - 이 시험 바이너리가 FDT_RUN_AS_FD 없이 다시 떠 시험 전체를 돈다. 자식을
	// 재는 시험은 settleSpawn 을 바꾸거나 실제 바이너리(FDT_RUN_AS_FD=1)로 훅을 돌린다.
	settleSpawn = func([]string, string) error { return nil }
	// 시험 프로세스 안의 훅에는 하네스 조상이 없어 창을 못 가린다 - 창 하나(testTurnWindow)로 본다. 창 식별 자체는 realTurnWindowOf 시험과
	// 실제 바이너리로 도는 출시 관문 시험(CLAUDE_PID = 시험 프로세스)이 잰다.
	turnWindowOf = func(*App) string { return testTurnWindow }
	// 부팅을 넘는 호스트 ID 는 고정값으로 본다(darwin 은 외부 명령 ioreg - 훅마다 띄우지 않는다). 실제 읽기는 window 패키지 시험이 잰다.
	convHostIDOf = func(time.Duration) string { return "test-host" }
	code := m.Run()
	// 절차 시험의 공용 대역 실행 파일(sharedTool)을 지운다. 패닉 · -timeout 으로 끝나면 여기 안 와 $TMPDIR/fd-fake-tools-* 가 남는다.
	removeSharedTools()
	os.Exit(code)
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
		{"인자를 받았다", deployRunning + render, []string{"--db", "x"}, 2, "인자는 --proxy-peer 하나만 받는다"},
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

// TestDeployDiffAdmitsTheFirstAttachDir 는 FD_ATTACH_DIR 를 처음 싣는 갱신이 서지 않는다는 것이다: 옛 판 inspect(그 키가 없다)와
// compose 고정값(/data/attachments)을 싣는 렌더는 같다(0). 렌더 값이 다르거나, 도는 쪽에 이미 있는데 값이 다르거나, 도는 쪽에만 있으면
// (내림) 그대로 다르다(1) - 줄은 칸 이름뿐이다.
func TestDeployDiffAdmitsTheFirstAttachDir(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	str := func(s string) *string { return &s }
	for _, tc := range []struct {
		name    string
		running []string
		render  *string
		rc      int
	}{
		{"옛 판에 없고 렌더가 고정값", nil, str("/data/attachments"), 0},
		{"둘 다 고정값", []string{"FD_ATTACH_DIR=/data/attachments"}, str("/data/attachments"), 0},
		{"옛 판에 없고 렌더가 다른 자리", nil, str("/data/other-attach"), 1},
		{"옛 판에 없고 렌더가 빈 값", nil, str(""), 1},
		{"도는 쪽이 다른 자리", []string{"FD_ATTACH_DIR=/data/other-attach"}, str("/data/attachments"), 1},
		{"도는 쪽에만 있다", []string{"FD_ATTACH_DIR=/data/attachments"}, nil, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := deployCase{runningEnv: tc.running}
			if tc.render != nil {
				c.env = map[string]*string{"FD_ATTACH_DIR": tc.render}
			}
			rc, out := runDeployCase(t, c)
			if rc != tc.rc || (tc.rc == 1) != strings.Contains(out, "flightdeck: 환경 FD_ATTACH_DIR") {
				t.Fatalf("rc=%d(기대 %d):\n%s", rc, tc.rc, out)
			}
			if strings.Contains(out, "other-attach") {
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

// route6Table 은 /proc/net/ipv6_route 꼴의 표다(머리 없음, 주소는 네트워크 순서 그대로의 32 자리 16진): 망 안 경로 하나, 기본
// 경로마다 한 줄(gws), 그리고 커널이 lo 에 두는 거절 기본 경로(플래그에 UP · GATEWAY 가 없다).
func route6Table(gws ...netip.Addr) string {
	h := func(a netip.Addr) string { b := a.As16(); return fmt.Sprintf("%x", b[:]) }
	zero := h(netip.IPv6Unspecified())
	var sb strings.Builder
	fmt.Fprintf(&sb, "%s 40 %s 00 %s 00000100 00000001 00000000 00000001     eth0\n", h(netip.MustParseAddr("2001:db8:2::")), zero, zero)
	for _, gw := range gws {
		fmt.Fprintf(&sb, "%s 00 %s 00 %s 00000400 00000001 00000000 00000003     eth0\n", zero, zero, h(gw))
	}
	fmt.Fprintf(&sb, "%s 00 %s 00 %s ffffffff 00000001 00000000 00200200       lo\n", zero, zero, zero)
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
	// 닻: 리틀 엔디언 기계의 커널은 192.0.2.1(네트워크 순서 C0 00 02 01)을 010200C0 로 찍는다 - routeHex 는 구현과 같은 모형
	// (NativeEndian)이라 모형이 틀리면 둘 다 초록이다. 고정 글자 한 줄로 그 모형을 잰다.
	if binary.NativeEndian.Uint16([]byte{1, 0}) == 1 {
		fixed := "Iface\tDestination\tGateway \tFlags\tRefCnt\tUse\tMetric\tMask\t\tMTU\tWindow\tIRTT\neth0\t00000000\t010200C0\t0003\t0\t0\t0\t00000000\t0\t0\t0\n"
		if got, ok := defaultGatewayV4(fixed); !ok || got != a {
			t.Errorf("리틀 엔디언 커널의 고정 글자 010200C0 를 %v %v 로 읽었다(기대 %v)", got, ok, a)
		}
	}
	// nextGateway 는 procNetRoute 의 파일을 읽는다 - 없으면 모른다.
	dir := t.TempDir()
	defer func(p string) { procNetRoute = p }(procNetRoute)
	procNetRoute = filepath.Join(dir, "route")
	if _, ok := nextGateway(false); ok {
		t.Fatal("경로 표가 없는데 게이트웨이를 냈다")
	}
	mustWrite(t, procNetRoute, routeTable(b))
	if got, ok := nextGateway(false); !ok || got != b {
		t.Fatalf("경로 표의 게이트웨이를 못 읽었다: %v %v", got, ok)
	}
	// 상한: 꼭 상한 크기의 표는 읽고, 한 바이트라도 넘치면 모른다 - 자른 표의 앞쪽 기본 경로를 고르지 않는다(뒤에 다른 게이트웨이의
	// 기본 경로가 있을 수 있다). 빈 줄은 건너뛰는 줄이라 표의 뜻은 같다.
	base := routeTable(b)
	mustWrite(t, procNetRoute, base+strings.Repeat("\n", routeTableLimit-len(base)))
	if got, ok := nextGateway(false); !ok || got != b {
		t.Fatalf("꼭 상한 크기의 경로 표를 못 읽었다: %v %v", got, ok)
	}
	mustWrite(t, procNetRoute, base+strings.Repeat("\n", routeTableLimit+1-len(base)))
	if got, ok := nextGateway(false); ok {
		t.Fatalf("상한을 넘친 경로 표에서 게이트웨이 %v 를 냈다 - 모른다여야 한다", got)
	}
}

// TestDefaultGatewayV6ReadsTheKernelRouteTable 는 IPv6 경로 표에서 기본 경로(::/0, UP · GATEWAY)의 다음 홉을 IPv4 와 같은 규칙으로
// 읽는지다: 둘이 다르거나 · :: · 링크 로컬 · 칸을 못 읽으면 모른다. lo 의 거절 기본 경로는 건너뛴다. 상한도 같은 읽기 함수다.
func TestDefaultGatewayV6ReadsTheKernelRouteTable(t *testing.T) {
	a, b := netip.MustParseAddr("2001:db8::1"), netip.MustParseAddr("2001:db8:1::1")
	for _, tc := range []struct {
		name, table string
		want        netip.Addr
	}{
		{"기본 경로 하나", route6Table(a), a},
		{"같은 다음 홉의 기본 경로 둘", route6Table(a, a), a},
		{"다음 홉이 다른 기본 경로 둘", route6Table(a, b), netip.Addr{}},
		{"기본 경로가 없다(lo 의 거절 경로만)", route6Table(), netip.Addr{}},
		{"다음 홉이 ::", route6Table(netip.IPv6Unspecified()), netip.Addr{}},
		{"다음 홉이 링크 로컬", route6Table(netip.MustParseAddr("fe80::1")), netip.Addr{}},
		{"게이트웨이 플래그가 없다", strings.Replace(route6Table(a), " 00000003 ", " 00000001 ", 1), netip.Addr{}},
		{"목적지 길이가 0 이 아니다", strings.Replace(route6Table(a), strings.Repeat("0", 32)+" 00 "+strings.Repeat("0", 32)+" 00 2001", strings.Repeat("0", 32)+" 01 "+strings.Repeat("0", 32)+" 00 2001", 1), netip.Addr{}},
		{"칸이 모자란 줄", route6Table(a) + strings.Repeat("0", 32) + " 00\n", netip.Addr{}},
		{"16진이 아닌 주소", strings.Replace(route6Table(a), "20010db8", "zz010db8", 1), netip.Addr{}},
		{"빈 글", "", netip.Addr{}},
	} {
		got, ok := defaultGatewayV6(tc.table)
		if ok != tc.want.IsValid() || got != tc.want {
			t.Errorf("%s: %v %v (기대 %v)", tc.name, got, ok, tc.want)
		}
	}
	dir := t.TempDir()
	defer func(p string) { procNetIPv6Route = p }(procNetIPv6Route)
	procNetIPv6Route = filepath.Join(dir, "ipv6_route")
	if _, ok := nextGateway(true); ok {
		t.Fatal("IPv6 경로 표가 없는데 게이트웨이를 냈다")
	}
	mustWrite(t, procNetIPv6Route, route6Table(b))
	if got, ok := nextGateway(true); !ok || got != b {
		t.Fatalf("IPv6 경로 표의 다음 홉을 못 읽었다: %v %v", got, ok)
	}
	mustWrite(t, procNetIPv6Route, route6Table(b)+strings.Repeat("\n", routeTableLimit+1-len(route6Table(b))))
	if got, ok := nextGateway(true); ok {
		t.Fatalf("상한을 넘친 IPv6 경로 표에서 %v 를 냈다", got)
	}
}

// peerGateways 는 도는 서버 inspect 의 망 하나의 게이트웨이 둘이다(빈 글은 Docker 가 빈 칸으로 낸 것이다).
type peerGateways struct{ v4, v6 string }

// runPeerCase 는 deployRunning 의 서버 컨테이너에 env 와 망 게이트웨이(nets - nil 이면 NetworkSettings 가 없다)를 얹고, 렌더의
// flightdeck 환경을 next 로 바꿔(nil 값은 지운다) deploy-diff(args) 를 돌린다. 다음 기동의 망 게이트웨이는 gw4 · gw6(빈 글이면 못
// 쟀다)이고, 계열마다 읽었는지를 낸다. running 은 서버 컨테이너만 남긴다 - only 가 참이면.
func runPeerCase(t *testing.T, args, runningEnv []string, nets map[string]peerGateways, next map[string]*string, gw4, gw6 string, only bool) (rc int, out string, asked [2]bool) {
	t.Helper()
	var r []map[string]any
	var n map[string]any
	if err := json.Unmarshal([]byte(deployRunning), &r); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(deployRender(nil)), &n); err != nil {
		t.Fatal(err)
	}
	cfg := r[0]["Config"].(map[string]any)
	for _, kv := range runningEnv {
		cfg["Env"] = append(cfg["Env"].([]any), kv)
	}
	if nets != nil {
		m := map[string]any{}
		for name, g := range nets {
			m[name] = map[string]any{"Gateway": g.v4, "IPv6Gateway": g.v6, "IPAddress": "192.0.2.200"}
		}
		r[0]["NetworkSettings"] = map[string]any{"Networks": m}
	}
	if only {
		r = r[:1]
	}
	e := n["services"].(map[string]any)["flightdeck"].(map[string]any)["environment"].(map[string]any)
	for k, v := range next {
		if v == nil {
			delete(e, k)
		} else {
			e[k] = *v
		}
	}
	a, _ := json.Marshal(r)
	b, _ := json.Marshal(n)
	gateway := func(v6 bool) (netip.Addr, bool) {
		s := gw4
		if v6 {
			s, asked[1] = gw6, true
		} else {
			asked[0] = true
		}
		if s == "" {
			return netip.Addr{}, false
		}
		return netip.MustParseAddr(s), true
	}
	var buf bytes.Buffer
	rc = deployDiffWith(args, strings.NewReader(string(a)+"\n"+string(b)+"\n"), &buf, gateway)
	return rc, buf.String(), asked
}

// TestDeployDiffGatesTheNextProxyPeer 는 다음 기동의 망 게이트웨이(새 판 일회 컨테이너의 기본 경로)를 도는 서버의 근거에 따라 재는지다.
//   - 정확: 도는 서버가 제 망 게이트웨이 주소 하나짜리 항목(/32 · /128)을 신뢰하면 같은 계열의 다음 게이트웨이가 다음 신뢰 목록 밖이거나
//     못 재면 1 로 끝나고 고칠 줄(옛 게이트웨이 항목만 바꾼다 - 다른 프록시 항목은 그대로)을 낸다.
//   - 넓음: 넓은 범위가 게이트웨이를 우연히 덮을 뿐이면 재서 밖이거나 못 재도 경고만 내고 0 이다(내림을 막지 않는다).
//   - 모름: proxy 인데 정책을 서버의 해석으로 못 읽거나, 주소 하나짜리 항목이 있는데 게이트웨이를 하나도 못 읽었으면(멈췄다 · 재시작
//     중이다) 다음 게이트웨이를 두 계열 다 재서 잰 것이 모두 신뢰 안일 때만 지나고, 아니면 proxy-peer-unknown 이다.
//   - 근거 없음(proxy 아님 · 다른 주소의 항목 · 다음 기동이 proxy 아님)이면 재지도 않는다.
//
// ★ compose 프로젝트 이름이 판 디렉토리라 판올림마다 망이 새로 생기던 때, 선택 파일의 FD_TRUSTED_PROXY(옛 게이트웨이 /32)가 어긋나
// 새 서버가 모든 요청을 403 으로 거절했다 - 기동 판정 · 구조 맞대기는 그것을 못 본다.
func TestDeployDiffGatesTheNextProxyPeer(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	const was, now, other = "192.0.2.1", "198.51.100.1", "203.0.113.7"
	const was6, now6 = "2001:db8::1", "2001:db8:1::1"
	str := func(s string) *string { return &s }
	proxyTo := func(list string) map[string]*string {
		return map[string]*string{"FD_TLS": str("proxy"), "FD_TRUSTED_PROXY": str(list)}
	}
	trusts := func(list string) []string { return []string{"FD_TLS=proxy", "FD_TRUSTED_PROXY=" + list} }
	v4net := map[string]peerGateways{"v1_default": {was, ""}}
	for _, tc := range []struct {
		name       string
		runningEnv []string
		nets       map[string]peerGateways
		next       map[string]*string
		gw4, gw6   string
		rc         int
		want       []string // 출력에 있어야 할 것(rc 0 이면 「같다」는 따로 잰다)
		asks       [2]bool  // 다음 기동의 IPv4 · IPv6 게이트웨이를 읽었나
	}{
		{"게이트웨이가 그대로다", trusts(was + "/32"), v4net, proxyTo(was + "/32"), was, "", 0, nil, [2]bool{true, false}},
		{"다음 게이트웨이를 선택 파일에 적었다", trusts(was + "/32"), v4net, proxyTo(now + "/32"), now, "", 0, nil, [2]bool{true, false}},
		{"다음 신뢰 목록이 범위로 덮는다", trusts(was + "/32"), v4net, proxyTo("198.51.100.0/24"), now, "", 0, nil, [2]bool{true, false}},
		{"다음 게이트웨이가 신뢰 밖이다", trusts(was + "/32"), v4net, proxyTo(was + "/32"), now, "", 1,
			[]string{"flightdeck: 프록시 피어 판정 거절(proxy-peer) - 칸 FD_TRUSTED_PROXY", "옛 게이트웨이 항목만 " + now + "/32 로 바꾸고 다른 항목은 그대로 둔 뒤"}, [2]bool{true, false}},
		{"주소만 적은 항목도 그 주소 하나다", trusts(was), v4net, proxyTo(was), now, "", 1, []string{"(proxy-peer)"}, [2]bool{true, false}},
		{"두 프록시 목록 - 다음 게이트웨이가 밖이다", trusts(was + "/32," + other + "/32"), v4net, proxyTo(was + "/32," + other + "/32"), now, "", 1,
			[]string{"(proxy-peer)", "옛 게이트웨이 항목만 " + now + "/32 로 바꾸고 다른 항목은 그대로 둔 뒤"}, [2]bool{true, false}},
		{"두 프록시 목록 - 옛 게이트웨이 항목만 바꿨다", trusts(was + "/32," + other + "/32"), v4net, proxyTo(now + "/32," + other + "/32"), now, "", 0, nil, [2]bool{true, false}},
		{"다음 게이트웨이를 못 읽었다", trusts(was + "/32"), v4net, proxyTo(was + "/32"), "", "", 1,
			[]string{"(proxy-peer-unknown) - 칸 FD_TRUSTED_PROXY", "`docker network inspect <배포 이름>-net` 에 그 계열의 게이트웨이가 있는지, internal 망이 아닌지 본다"}, [2]bool{true, false}},
		{"망 둘 중 하나의 게이트웨이를 믿는다", trusts(was + "/32"), map[string]peerGateways{"a": {"203.0.113.1", ""}, "b": {was, ""}}, proxyTo(was + "/32"), now, "", 1,
			[]string{"(proxy-peer)"}, [2]bool{true, false}},
		{"넓은 범위가 게이트웨이를 덮을 뿐이다 - 다음은 밖", trusts("192.0.2.0/24"), v4net, proxyTo("192.0.2.0/24"), now, "", 0,
			[]string{"deploy-diff: 경고 - 내림은 막지 않는다", "(proxy-peer-wide)", now + " 는 다음 기동의 신뢰 프록시 밖이다", now + "/32 항목을 더한다"}, [2]bool{true, false}},
		{"넓은 범위가 게이트웨이를 덮을 뿐이다 - 다음은 못 읽음", trusts("192.0.2.0/24"), v4net, proxyTo("192.0.2.0/24"), "", "", 0,
			[]string{"(proxy-peer-wide)", "IPv4 망 게이트웨이를 못 읽었다"}, [2]bool{true, false}},
		{"넓은 범위가 게이트웨이를 덮을 뿐이다 - 다음도 안", trusts("192.0.2.0/24"), v4net, proxyTo("192.0.2.0/24"), "192.0.2.129", "", 0, nil, [2]bool{true, false}},
		{"넓은 범위와 게이트웨이 항목이 같이 있다", trusts("192.0.2.0/24," + was + "/32"), v4net, proxyTo("192.0.2.0/24," + was + "/32"), now, "", 1, []string{"(proxy-peer)"}, [2]bool{true, false}},
		{"도는 서버가 proxy 가 아니다", nil, v4net, proxyTo(was + "/32"), now, "", 0, nil, [2]bool{false, false}},
		{"도는 서버가 제 게이트웨이를 안 믿는다(프록시가 다른 자리 - 범위)", trusts("203.0.113.0/24"), v4net, proxyTo("203.0.113.0/24"), now, "", 0, nil, [2]bool{false, false}},
		{"도는 서버가 제 게이트웨이를 안 믿는다(프록시가 다른 자리 - 주소 하나)", trusts(other + "/32"), v4net, proxyTo(other + "/32"), now, "", 0, nil, [2]bool{false, false}},
		{"도는 서버의 신뢰 목록을 못 읽는다 - 다음 게이트웨이가 밖", trusts(was + "/32,???"), v4net, proxyTo(was + "/32"), now, "", 1,
			[]string{"(proxy-peer-unknown)", "전송 정책을 이 판의 해석으로 못 읽었다", "다음 기동의 망 게이트웨이 " + now + " 가 다음 기동의 신뢰 프록시 밖이다"}, [2]bool{true, true}},
		{"도는 서버의 신뢰 목록을 못 읽는다 - 다음 기동은 그 게이트웨이를 믿는다", trusts(was + "/32,???"), v4net, proxyTo(now + "/32"), now, "", 0, nil, [2]bool{true, true}},
		{"도는 서버가 멈춰 게이트웨이가 없다 - 다음 게이트웨이가 밖", trusts(was + "/32"), nil, proxyTo(was + "/32"), now, "", 1,
			[]string{"(proxy-peer-unknown)", "멈췄거나 재시작 중이다", now + " 가 다음 기동의 신뢰 프록시 밖이다", "손으로 맞댄다"}, [2]bool{true, true}},
		{"도는 서버가 멈춰 게이트웨이가 빈 글이다 - 다음도 못 읽음", trusts(was + "/32"), map[string]peerGateways{"v1_default": {"", ""}}, proxyTo(was + "/32"), "", "", 1,
			[]string{"(proxy-peer-unknown)", "다음 기동의 망 게이트웨이를 못 읽었다"}, [2]bool{true, true}},
		{"도는 서버가 멈췄다 - 다음 기동은 그 게이트웨이를 믿는다", trusts(was + "/32"), nil, proxyTo(was + "/32," + now + "/32"), now, "", 0, nil, [2]bool{true, true}},
		{"도는 서버가 멈췄다 - 다음 IPv6 게이트웨이가 밖", trusts(was + "/32"), nil, proxyTo(now + "/32"), now, now6, 1, []string{"(proxy-peer-unknown)", now6 + " 가"}, [2]bool{true, true}},
		{"도는 서버가 멈췄는데 넓은 범위만 신뢰한다", trusts("192.0.2.0/24"), nil, proxyTo("192.0.2.0/24"), now, "", 0, nil, [2]bool{false, false}},
		{"IPv6 게이트웨이 항목 - 다음 IPv6 게이트웨이가 밖", trusts(was6 + "/128"), map[string]peerGateways{"v6": {was, was6}}, proxyTo(was6 + "/128"), now, now6, 1,
			[]string{"(proxy-peer)", "옛 게이트웨이 항목만 " + now6 + "/128 로 바꾸고"}, [2]bool{false, true}},
		{"IPv6 게이트웨이 항목 - 다음 IPv6 게이트웨이를 못 읽었다", trusts(was6 + "/128"), map[string]peerGateways{"v6": {was, was6}}, proxyTo(was6 + "/128"), now, "", 1,
			[]string{"(proxy-peer-unknown)", "IPv6 망 게이트웨이를 그 주소 하나짜리 항목으로"}, [2]bool{false, true}},
		{"IPv6 게이트웨이 항목 - 다음 IPv6 게이트웨이를 적었다", trusts(was6 + "/128"), map[string]peerGateways{"v6": {was, was6}}, proxyTo(now6 + "/128"), now, now6, 0, nil, [2]bool{false, true}},
		{"IPv4-mapped 항목은 IPv4 게이트웨이를 안 담는다(전송 관문과 같다)", trusts("::ffff:" + was + "/128"), v4net, proxyTo("::ffff:" + was + "/128"), now, "", 0, nil, [2]bool{false, false}},
		{"다음 기동이 proxy 가 아니다", trusts(was + "/32"), v4net, map[string]*string{"FD_TLS": nil, "FD_TRUSTED_PROXY": nil}, now, "", 0, nil, [2]bool{false, false}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rc, out, asked := runPeerCase(t, nil, tc.runningEnv, tc.nets, tc.next, tc.gw4, tc.gw6, false)
			if asked != tc.asks {
				t.Errorf("다음 기동의 게이트웨이를 읽었나(IPv4 · IPv6) %v(기대 %v) - 근거 없는 계열은 이 컨테이너의 경로 표를 읽지 않는다", asked, tc.asks)
			}
			if rc != tc.rc || strings.Contains(out, "기동 판정 거절") || strings.Contains(out, "도는 컨테이너와 다르다") {
				t.Fatalf("rc=%d(기대 %d) 또는 다른 거절로 냈다:\n%s", rc, tc.rc, out)
			}
			if tc.rc == 0 && !strings.Contains(out, "deploy-diff: 같다") {
				t.Fatalf("지날 배치인데 「같다」가 없다:\n%s", out)
			}
			if tc.rc == 0 && len(tc.want) == 0 && strings.Contains(out, "경고") {
				t.Errorf("경고할 것이 없는데 경고를 냈다:\n%s", out)
			}
			for _, w := range tc.want {
				if !strings.Contains(out, w) {
					t.Errorf("%q 가 없다:\n%s", w, out)
				}
			}
			// 고칠 줄은 목록 통째가 아니라 옛 게이트웨이 항목만 바꾸게 한다 - 다른 프록시의 항목을 지우는 줄을 내지 않는다.
			if strings.Contains(out, "FD_TRUSTED_PROXY="+tc.gw4) || strings.Contains(out, "그 줄을 FD_TRUSTED_PROXY=") {
				t.Errorf("목록 통째를 게이트웨이 하나로 바꾸는 줄을 냈다:\n%s", out)
			}
			// 값은 잰 다음 게이트웨이뿐이다 - 서버 토큰 · 도는 서버의 게이트웨이 · 주소 · 신뢰 목록의 다른 항목은 안 낸다.
			for _, leak := range []string{"secret-server-token", was + " ", was + "/", "192.0.2.0/", "203.0.113", "192.0.2.200", was6 + " ", was6 + "/", "???"} {
				if strings.Contains(out, leak) {
					t.Errorf("잰 게이트웨이 말고 입력의 값(%q)을 냈다:\n%s", leak, out)
				}
			}
		})
	}
}

// TestDeployDiffProxyPeerOnly 는 `deploy-diff --proxy-peer` 가 구조 맞대기 · 기동 판정 없이 프록시 피어 판정만 하는지다 - README 의
// SQLite → Postgres 이행이 옛 서버(구조가 늘 다르다 · 이관 전 원장 관문이 선다)를 내리기 전에 부른다. 도는 서버 컨테이너는 꼭 하나여야
// 하고, 다음 기동의 전송 정책을 서버의 해석으로 못 읽으면 선다. 그 밖의 인자는 2 다.
func TestDeployDiffProxyPeerOnly(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	const was, now = "192.0.2.1", "198.51.100.1"
	str := func(s string) *string { return &s }
	running := []string{"FD_TLS=proxy", "FD_TRUSTED_PROXY=" + was + "/32"}
	nets := map[string]peerGateways{"old_default": {was, ""}}
	// 렌더는 도는 컨테이너와 구조가 다르다(원장 · 원장 기록 자리 · DB) - --proxy-peer 는 재지 않는다.
	next := func(list string) map[string]*string {
		return map[string]*string{"FD_TLS": str("proxy"), "FD_TRUSTED_PROXY": str(list), "FD_DB": str("postgres://fd_server@db:5432/other"), "FD_LEDGER": str("/elsewhere")}
	}
	for _, tc := range []struct {
		name string
		next map[string]*string
		args []string
		only bool
		rc   int
		want string
	}{
		{"다음 게이트웨이가 신뢰 밖이다", next(was + "/32"), []string{"--proxy-peer"}, true, 1, "(proxy-peer) - 칸 FD_TRUSTED_PROXY"},
		{"다음 게이트웨이를 적었다", next(now + "/32"), []string{"--proxy-peer"}, true, 0, "deploy-diff --proxy-peer: 지난다"},
		{"구조가 다른 db 컨테이너가 같이 와도 피어만 잰다", next(now + "/32"), []string{"--proxy-peer"}, false, 0, "deploy-diff --proxy-peer: 지난다"},
		{"다음 정책을 못 읽는다", map[string]*string{"FD_TLS": str("proxy"), "FD_TRUSTED_PROXY": nil}, []string{"--proxy-peer"}, true, 1, "flightdeck: 기동 판정 거절(tls) - 칸 FD_TLS"},
		{"인자가 더 있다", next(now + "/32"), []string{"--proxy-peer", "x"}, true, 2, "인자는 --proxy-peer 하나만 받는다"},
		{"모르는 인자", next(now + "/32"), []string{"--peer"}, true, 2, "인자는 --proxy-peer 하나만 받는다"},
		{"플래그 없이는 구조를 맞댄다", next(now + "/32"), nil, false, 1, "flightdeck: 환경 FD_DB"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rc, out, _ := runPeerCase(t, tc.args, running, nets, tc.next, now, "", tc.only)
			if rc != tc.rc || !strings.Contains(out, tc.want) {
				t.Fatalf("rc=%d(기대 %d), %q 가 없다:\n%s", rc, tc.rc, tc.want, out)
			}
			if slices.Contains(tc.args, "--proxy-peer") && tc.rc != 2 && (strings.Contains(out, "도는 컨테이너와 다르다") || strings.Contains(out, "ledger")) {
				t.Errorf("--proxy-peer 가 구조 맞대기 · 원장 관문을 돌렸다:\n%s", out)
			}
		})
	}
	// 도는 서버 컨테이너가 없거나 둘이면 판정할 근거를 모른다 - 지난다고 하지 않는다.
	var r []json.RawMessage
	if err := json.Unmarshal([]byte(deployRunning), &r); err != nil {
		t.Fatal(err)
	}
	arr := func(cs ...json.RawMessage) string { b, _ := json.Marshal(cs); return string(b) }
	for _, c := range []struct{ name, in, want string }{
		{"서버 컨테이너가 없다", arr(r[1]), "flightdeck: 도는 컨테이너가 없다"},
		{"서버 컨테이너가 둘이다", arr(r[0], r[0]), "flightdeck: 도는 컨테이너가 둘 이상이다"},
	} {
		var out bytes.Buffer
		if rc := runDeployDiff([]string{"--proxy-peer"}, strings.NewReader(c.in+"\n"+deployRender(nil)+"\n"), &out); rc != 1 || !strings.Contains(out.String(), c.want) {
			t.Errorf("%s: rc=%d, %q 가 없다:\n%s", c.name, rc, c.want, out.String())
		}
	}
}

// TestDeployDiffAdmitsRetiringTheRepoMounts 는 저장소 마운트를 떼는 갱신(덮개 compose.observed.yaml)이 맞대기에서 서지 않는다는 것이다:
// 도는 서버의 원본 = 대상인 읽기 전용 bind 가 다음 렌더에 없고 다음 렌더의 FD_GIT_READER 가 observed-only 일 때만 같다고 치고 경고 한 줄을
// 낸다. 깃발 없이 마운트만 빠지거나(서버가 마운트로 읽으려 든다) 도는 마운트가 쓰기 가능이면 그대로 다르다. 기본 렌더(마운트 그대로)는
// 지금처럼 같다.
func TestDeployDiffAdmitsRetiringTheRepoMounts(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	repoVols := `,
    {"type":"bind","source":"/repos/one","target":"/repos/one","read_only":true},{"type":"bind","source":"/repos/one","target":"/repos/one","read_only":true}]`
	if !strings.Contains(deployRender(nil), repoVols) {
		t.Fatal("시험 렌더의 저장소 슬롯 꼴이 바뀌었다")
	}
	retire := func(flag string) string {
		r := strings.Replace(deployRender(nil), repoVols, "]", 1)
		if flag != "" {
			r = strings.Replace(r, `"FD_LEDGER":"/ledger",`, `"FD_LEDGER":"/ledger","FD_GIT_READER":"`+flag+`",`, 1)
		}
		return r
	}
	rwRunning := strings.Replace(deployRunning, `"Destination":"/repos/one"}`, `"Destination":"/repos/one","RW":true}`, 1)
	for _, tc := range []struct {
		name, running, render string
		rc                    int
		say                   string
	}{
		{"기본 렌더는 그대로 같다", deployRunning, deployRender(nil), 0, "같다"},
		{"observed-only 로 떼면 경고하고 지난다", deployRunning, retire("observed-only"), 0, "저장소 마운트 1개를 뗀다"},
		{"깃발 없이 떼면 다르다", deployRunning, retire(""), 1, "flightdeck: 마운트 /repos/one"},
		{"observed 로 떼면 다르다(마운트로 물러난다)", deployRunning, retire("observed"), 1, "flightdeck: 마운트 /repos/one"},
		{"쓰기 가능 마운트는 다르다", rwRunning, retire("observed-only"), 1, "flightdeck: 마운트 /repos/one"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			rc := runDeployDiff(nil, strings.NewReader(tc.running+"\n"+tc.render+"\n"), &out)
			if rc != tc.rc || !strings.Contains(out.String(), tc.say) {
				t.Fatalf("rc=%d(기대 %d), %q 가 없다:\n%s", rc, tc.rc, tc.say, out.String())
			}
			if strings.Contains(out.String(), "/repos/one") && tc.rc == 0 {
				t.Fatalf("경고가 마운트 경로(값)를 냈다:\n%s", out.String())
			}
		})
	}
}
