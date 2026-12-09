package main

// README 의 Postgres 절차(「업그레이드: SQLite 원장을 Postgres 로」 · 「켜기 전에 섰을 때」)와 fd-update
// 스킬의 갱신 사슬을 글자 그대로 떼어, 대역 docker 로 돌리는 시험이다.
//
// ★ 글자가 아니라 **도는 모양**을 잰다. 이 절차들은 한때 단계마다 `&&` 사슬이었다 - 사슬은 그 단계 안에서만 서고, 다음 단계는
//   앞 단계가 섰어도 돌았다(옛 서버를 못 내렸는데 옮기고, 계정 검사가 섰는데 선택 파일을 켠다). 그래서 셸이 실제로 어디서 서는지,
//   선 뒤에 무엇이 남는지(선택 파일 · 이관 표지 · 원장 사본)를 실제 셸로 잰다.
// ★ 셸은 사람이 붙여 넣는 꼴 그대로다: 대화형 zsh(`zsh -f -i`, macOS 의 기본 셸)와 대화형 bash(macOS 에서는 /bin/bash 3.2)에
//   덩이를 표준 입력으로 준다. 비대화형 `-c` 로는 못 보는 것이 있다 - 대화형 zsh 는 `interactivecomments` 가 꺼져 있어 `#` 줄을
//   명령으로 돌리고(`set -e` 덩이가 그 첫 줄에서 선다), zsh · bash 3.2 에는 `readarray` 가 없다.
// ★ 셸 함수(fdc · fdrepos · fdwhere · srvsql · nodump)도 README 의 정의를 그대로 쓴다 - 대역은 docker 하나다. 대역은 부른 것을
//   (자리 · 넘긴 선택 파일 · 저장소 마운트 · 인자) 적고, 상태 디렉토리로 서버 컨테이너를 흉내 내고, 이관이 남기는 표지를 만든다.
//   업그레이드 3 이 사본을 뜨는 sqlite3 도 대역이다(원본을 사본 자리로 복사하고 부른 것을 적는다). 운영 docker · 운영 자리(/etc/flightdeck · 홈)는 건드리지 않는다: 선택 파일 자리를 시험 자리로 바꿔 쓰고 HOME 을 시험
//   자리로 준다.

import (
	"context"
	"crypto/sha256"
	"fmt"
	"maps"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/store"
	"github.com/kweiza/flightdeck/internal/store/pg"
	"github.com/kweiza/flightdeck/internal/store/storetest"
)

// readmeProcs 는 README 하나에서 뗀 절차 덩이다.
type readmeProcs struct {
	defs, upgrade, measure, back string
	// recover 는 업그레이드 머리의 옛 서버 복구 한 덩이다(원장과 같은 판의 설치본에서 띄운다 - 다른 판의 migrate 가 원본을 올린다).
	recover string
	// prep4 는 준비 4 의 선택 파일 쓰기(`{ cat <<'EOF'` … `} > …/compose.env.off`)다.
	prep4 string
	// prep 은 준비 덩이 전체(1~5)다. raise 는 사본만 sqlite-last 의 fd 로 올리는 한 줄이다(「원장이 이관 판(22)이어야 한다」).
	prep, raise string
	// blocks 는 README 의 bash 블록 전부다 - 나온 차례 그대로.
	blocks []string
}

// readmeBlocks 는 글의 ```bash 블록들이다. 목록 안에 들여 쓴 블록은 그 들여쓰기만큼 걷어 낸다.
func readmeBlocks(body string) []string {
	var out []string
	for _, m := range regexp.MustCompile("(?ms)^([ \t]*)```bash\n(.*?)\n[ \t]*```[ \t]*$").FindAllStringSubmatch(body, -1) {
		lines := strings.Split(m[2], "\n")
		for i, ln := range lines {
			lines[i] = strings.TrimPrefix(ln, m[1])
		}
		out = append(out, strings.Join(lines, "\n"))
	}
	return out
}

func readmeBody(t *testing.T, readme string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(pluginRoot(t), readme))
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func loadReadmeProcs(t *testing.T, readme string) readmeProcs {
	t.Helper()
	blocks := readmeBlocks(readmeBody(t, readme))
	one := func(what, marker string) string {
		t.Helper()
		var hit []string
		for _, b := range blocks {
			if strings.Contains(b, marker) {
				hit = append(hit, b)
			}
		}
		if len(hit) != 1 {
			t.Fatalf("%s 에서 %s 덩이(%q 를 담은 bash 블록)가 %d 개다 - 하나여야 한다", readme, what, marker, len(hit))
		}
		return hit[0]
	}
	p := readmeProcs{blocks: blocks}
	// 셸 함수: 준비 5 의 fdc · fdrepos · fdwhere · sql · srvsql · nodump(블록 끝까지). 다른 절의 정의는 끌어오지 않는다 - 덩이가
	// 쓰는 함수는 문서에서 그 덩이보다 앞(준비)에 정의돼 있어야 한다. 한때 관리 명령 절의 srvsql 을 미리 넣어 재서, 문서 순서로는
	// 업그레이드 6 이 정의 없는 srvsql 에서 서는 것을 가렸다(TestREADMEChunksRunInDocumentOrder 가 준비 덩이 전체부터 잇는다).
	setup := one("준비", "fdc() {")
	p.prep = setup
	p.defs = setup[strings.Index(setup, "fdc() {"):] + "\n"
	if i, j := strings.Index(setup, "{ cat <<'EOF'\n"), strings.Index(setup, "\n} > /etc/flightdeck/compose.env.off\n"); i < 0 || j < i {
		t.Fatalf("%s 의 준비 덩이에서 4 의 선택 파일 쓰기를 못 찾았다", readme)
	} else {
		p.prep4 = setup[i : j+len("\n} > /etc/flightdeck/compose.env.off\n")]
	}
	p.upgrade = one("업그레이드 2-8", "import-sqlite --from /data/fd-move.db --dry-run")
	p.measure = one("켜기 전에 섰을 때 - 재기", "elif fdc run --rm --no-deps migrate migrate verify --from /data/fd-move.db; then")
	p.back = one("켜기 전에 섰을 때 - 돌아가기", `rm -f "$HOME/.flightdeck/fd.db.moved-to-postgres"`)
	p.recover = one("옛 서버 복구", `fdsamever "$o"`)
	p.raise = one("사본 판올림", "go run ./cmd/fd migrate --db")
	// 업그레이드의 1 은 fdwhere 한 줄이다 - 시험의 「처음 돌기」가 그 줄을 그대로 앞에 붙인다.
	n := 0
	for _, b := range blocks {
		if strings.TrimSpace(b) == "fdwhere" {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("%s 에서 1 단계(fdwhere 한 줄) 블록이 %d 개다 - 업그레이드에 하나다", readme, n)
	}
	return p
}

// fakeDocker 는 대역 docker 다. 부른 것을 FDT_LOG 에 한 줄씩 적는다:
// `PWD=<자리> ENV=<COMPOSE_ENV_FILES> REPOS=<FD_REPOS>,<FD_REPOS2>,<FD_REPOS3>,<FD_REPOS4> ARGS=<인자>`.
// FDT_FAIL(정규식)에 맞는 인자면 1 로 끝난다. FDT_STATE/created 가 있으면 서버 컨테이너(flightdeck)와 db 컨테이너가 있고,
// FDT_STATE/up 이 있으면 서버가 돈다(stop 은 멈추기만, down 은 지운다). FDT_STATE/started 는 서버가 한 번이라도 돌았다는 것이다
// (없으면 `.State.Status` 가 created - 만들기만 하고 못 돌았다). FDT_STATE/hash 는 그 컨테이너들을 만든 설정의 config-hash 다(up 이
// 그때의 FDT_HASH 로 적는다, 기본 h1). `config --hash` 는 지금의 FDT_HASH 를 낸다. FDT_UP_CREATE_ONLY 가 있으면 up 은 컨테이너를
// 만들기만 하고 실패한다(db · migrate 에서 섰다). FDT_MOUNTS 가 있으면 서버의 저장소 마운트는 그 줄들이다(기본 /repos/one ·
// /repos/two). 서버 env(`-f` 조회)는 FD_DB(FDT_FD_DB) · FD_TOKEN(FDT_FD_TOKEN, 기본 token-of-the-running-server) · FD_AUTH(FDT_FD_AUTH
// 가 있을 때만)다. FDT_TRACK_TOKEN 이 있으면 up 이 받은 FD_TOKEN 을 적어 두고 서버 env 가 그 값을 낸다(띄운 서버의 토큰). 부를 때의
// FD_TOKEN · FD_AUTH 는 FDT_LOG.auth 에, FD_UID · FD_GID 는 FDT_LOG.uid 에 따로 적는다. FDT_NAMES 는 다른 프로젝트에 남은 컨테이너 이름이다.
// FDT_NAMES_LATER 는 down 뒤 두 번째 이름 조회부터 나오는 컨테이너 이름이다(내린 뒤 누가 다시 만들었다). FDT_NO_NET 이 있으면 compose 의
// run · up 이 망(<배포 이름>-net)이 없다며 선다. FDT_STATE/pgrows 가
// 있으면 Postgres 원장에 행이 있고, FDT_STATE/moved 가 있으면 판 표에 이관 기록이 있다 - 둘 중 하나면 빈 대상을 요구하는 판
// 깔기(`--require-empty`, 예행 포함)와 이관의 예행이 「대상이 비어 있지 않다」로 선다. 본 이관이 커밋하며 이관 기록을 남기고, 사본이
// 빈 원장(내용 empty)이 아니면 행도 남긴다. 이관 · 대조는 `--from` 의 원장(/data 는 ~/.flightdeck)이 없으면 서고, 이관은 그 내용이 v21 이면
// 「원본이 SQLite 판 21 이다」로 선다(판올림 전 사본). 본 이관은 커밋한 뒤 그 원장 옆에 이관 표지를 남긴다 - FDT_IMPORT_NOMARK 가
// 있으면 커밋만 하고 표지를 못 남겼다며 선다. db-roles 를 띄우면 그 앞의 migrate 처럼 원장 관문을 잰다: 원장 자리에 표지 없는
// fd.db 가 있으면 선다.
//
// 갱신 사슬(fd-update)의 맞대기: 옵션 없는 `inspect <이름 …>`(flightdeck · dbid · bkid)는 도는 배치의 docker inspect 배열을 낸다 -
// FDT_STATE/running.env(그 배치를 띄운 선택 파일)로 게시 포트(주소) · 마운트 · 원장 환경을 그리고, db 의 데이터 볼륨만 FDT_PGVOL
// 로 바꿀 수 있다. `config --format json` 은 선택 파일(COMPOSE_ENV_FILES)과 셸의 FD_REPOS… · HOME 으로 같은 칸을 compose 처럼
// 렌더한다(선택 파일이 없거나 pgpass · 덤프 자리 줄이 없으면 compose 처럼 그 변수를 대고 선다). 서버의 인증 · 전송 칸(FD_AUTH ·
// FD_TLS · FD_TLS_CERT · FD_TLS_KEY · FD_TRUSTED_PROXY · FD_ALLOWED_HOSTS)은 셸에 있으면(빈 값도) 그 값, 없으면 선택 파일의 줄이다 - compose 처럼.
// 도는 서버의 inspect 는 FDT_FD_AUTH 가 있을 때 FD_AUTH 를, running.env 에 FD_TLS · FD_TRUSTED_PROXY 줄이 있으면 그 둘을 싣고, FDT_GATEWAY 가
// 있으면 그 망 게이트웨이(NetworkSettings)를 싣는다. 둘의 기본값은 compose.yaml 과 같다. `run … -T flightdeck deploy-diff`(새 서버와 같은
// 마운트 · 사용자의 일회 컨테이너)는 이 시험 바이너리를 fd 로 돌려(FDT_FD · FDT_RUN_AS_FD) 그 뒤 인자(--proxy-peer)와 표준 입력을
// 그대로 넘긴다 - 맞대는 것은 진짜 `fd deploy-diff` 다. 그 일회 컨테이너의 경로 표(다음 기동의 망 게이트웨이)는 FDT_PROC_NET_ROUTE ·
// FDT_PROC_NET_IPV6_ROUTE 의 파일이다(TestMain - 없으면 못 잰다).
//
// 업그레이드 8 의 건강 확인: `port flightdeck 7420` 은 선택 파일(COMPOSE_ENV_FILES)의 FD_PUBLISH_ADDR 로 게시한 주소를 compose 처럼
// 낸다(주소가 없으면 0.0.0.0). `cp flightdeck:<자리> <곳>` 은 FDT_TLS_CERT_SRC 가 있으면 그 파일을 곳에 옮기고, 없으면 컨테이너에
// 그 파일이 없다며 선다.
const fakeDocker = `#!/bin/sh
printf 'PWD=%s ENV=%s REPOS=%s,%s,%s,%s ARGS=%s\n' "$PWD" "${COMPOSE_ENV_FILES-}" "${FD_REPOS-}" "${FD_REPOS2-}" "${FD_REPOS3-}" "${FD_REPOS4-}" "$*" >> "$FDT_LOG"
printf 'ARGS=%s TOKEN=%s AUTH=%s\n' "$*" "${FD_TOKEN-<unset>}" "${FD_AUTH-<unset>}" >> "$FDT_LOG.auth"
printf 'ARGS=%s UID=%s GID=%s\n' "$*" "${FD_UID-<unset>}" "${FD_GID-<unset>}" >> "$FDT_LOG.uid"
if [ -n "${FDT_FAIL-}" ] && printf '%s' "$*" | grep -Eq -- "$FDT_FAIL"; then echo "대역 docker: 실패를 낸다($*)" >&2; exit 1; fi
st=$FDT_STATE
selv() { [ -n "$1" ] && [ -f "$1" ] && sed -n "s/^$2=//p" "$1" | tail -n 1; }
sel() {
  i=$(selv "$1" FD_PG_INSTANCE); i=${i:-flightdeck}; d=$(selv "$1" FD_PG_DATABASE); d=${d:-flightdeck}
  pub=$(selv "$1" FD_PUBLISH_ADDR); pub=${pub:-7420}; hport=${pub##*:}; hip=; case "$pub" in *:*) hip=${pub%:*};; esac
  led=$(selv "$1" FD_LEDGER_HOST); led=${led:-$HOME/.flightdeck-ledger}
  sp=$(selv "$1" FD_PG_SERVER_PGPASS_HOST); bp=$(selv "$1" FD_PG_BACKUP_PGPASS_HOST); bk=$(selv "$1" FD_BACKUP_HOST)
}
ijson() {
  sel "$st/running.env"; env=; ports=; ms=; net=
  case "$1" in
  flightdeck)
    env="\"FD_DB=postgres://fd_server@db:5432/$d\",\"FD_LEDGER=/ledger\",\"PGPASSFILE=/run/secrets/fd_pg_server_pgpass\",\"FD_TOKEN=${FDT_FD_TOKEN-token-of-the-running-server}\""
    [ -z "${FDT_FD_AUTH+x}" ] || env="$env,\"FD_AUTH=$FDT_FD_AUTH\""
    for k in FD_TLS FD_TRUSTED_PROXY; do v=$(selv "$st/running.env" "$k"); [ -z "$v" ] || env="$env,\"$k=$v\""; done
    [ -z "${FDT_GATEWAY-}" ] || net="\"v_default\":{\"Gateway\":\"$FDT_GATEWAY\"}"
    ports="\"7420/tcp\":[{\"HostIp\":\"$hip\",\"HostPort\":\"$hport\"}]"
    ms="{\"Type\":\"bind\",\"Source\":\"$HOME/.flightdeck\",\"Destination\":\"/data\"},{\"Type\":\"bind\",\"Source\":\"$led\",\"Destination\":\"/ledger\"},{\"Type\":\"bind\",\"Source\":\"$sp\",\"Destination\":\"/run/secrets/fd_pg_server_pgpass\"}"
    if [ -n "${FDT_MOUNTS+x}" ]; then rs=$FDT_MOUNTS; else rs=$(printf '%s\n' /repos/one /repos/two); fi
    while IFS= read -r m; do [ -z "$m" ] || ms="$ms,{\"Type\":\"bind\",\"Source\":\"$m\",\"Destination\":\"$m\"}"; done <<EOF
$rs
EOF
    ;;
  db)
    env="\"POSTGRES_DB=$d\",\"PG_VERSION=17\""
    ms="{\"Type\":\"volume\",\"Name\":\"${FDT_PGVOL:-$i-pgdata}\",\"Destination\":\"/var/lib/postgresql/data\"},{\"Type\":\"volume\",\"Name\":\"$i-pgrun\",\"Destination\":\"/var/run/postgresql\"}" ;;
  db-backup)
    env="\"PGHOST=db\",\"PGPORT=5432\",\"PGDATABASE=$d\",\"PGUSER=fd_backup\",\"PGPASSFILE=/run/secrets/fd_pg_backup_pgpass\",\"FD_DB_BACKUP_DIR=/backups/daily\""
    ms="{\"Type\":\"bind\",\"Source\":\"$bk\",\"Destination\":\"/backups\"},{\"Type\":\"bind\",\"Source\":\"$bp\",\"Destination\":\"/run/secrets/fd_pg_backup_pgpass\"}" ;;
  esac
  printf '{"Config":{"Env":[%s],"Labels":{"com.docker.compose.service":"%s"}},"HostConfig":{"PortBindings":{%s}},"Mounts":[%s],"NetworkSettings":{"Networks":{%s}}}' "$env" "$1" "$ports" "$ms" "$net"
}
case "$1" in
compose)
  from=; next=
  for a in "$@"; do if [ -n "$next" ]; then from=$HOME/.flightdeck/${a#/data/}; fi; next=; if [ "$a" = --from ]; then next=1; fi; done
  if [ -n "$from" ] && [ ! -f "$from" ]; then echo "대역 docker: 원본($from)이 없다" >&2; exit 1; fi
  if [ -n "${FDT_NO_NET-}" ]; then case " $* " in *" run "*|*" up "*)
    sel "${COMPOSE_ENV_FILES-}"; echo "network $i-net declared as external, but could not be found" >&2; exit 1 ;; esac; fi
  case " $* " in
  *" import-sqlite "*" --dry-run "*)
    if [ -e "$st/pgrows" ]; then echo "대상이 비어 있지 않다(item 3 행) - 이관은 빈 원장에만 쓴다" >&2; exit 1; fi
    if [ -e "$st/moved" ]; then echo "대상이 비어 있지 않다(schema_version 의 이관 기록) - 이관은 빈 원장에만 쓴다" >&2; exit 1; fi
    if [ "$(cat "$from")" = v21 ]; then echo "원본이 SQLite 판 21 이다 - 이관 판(22)까지 올린 뒤 옮긴다" >&2; exit 1; fi ;;
  *" import-sqlite "*)
    if [ "$(cat "$from")" = v21 ]; then echo "원본이 SQLite 판 21 이다 - 이관 판(22)까지 올린 뒤 옮긴다" >&2; exit 1; fi
    : > "$st/moved"; [ "$(cat "$from")" = empty ] || : > "$st/pgrows"
    if [ -n "${FDT_IMPORT_NOMARK-}" ]; then echo "옮겼다(3 행, 커밋했다) - 그런데 원본 옆에 이관 표지를 남기지 못했다" >&2; exit 1; fi
    : > "$from.moved-to-postgres" ;;
  *" migrate --to "*" --require-empty "*)
    if [ -e "$st/pgrows" ]; then echo "대상이 비어 있지 않다(item 3 행) - 판을 바꾸지 않는다" >&2; exit 1; fi
    if [ -e "$st/moved" ]; then echo "대상이 비어 있지 않다(schema_version 의 이관 기록) - 판을 바꾸지 않는다" >&2; exit 1; fi ;;
  *" -T flightdeck deploy-diff "*) dd="$*"; FDT_RUN_AS_FD=1 "$FDT_FD" deploy-diff ${dd#* -T flightdeck deploy-diff}; exit $? ;;
  *" port flightdeck 7420 "*) sel "${COMPOSE_ENV_FILES-}"; echo "${hip:-0.0.0.0}:$hport" ;;
  *" cp flightdeck:"*)
    for a in "$@"; do last=$a; done
    if [ -z "${FDT_TLS_CERT_SRC-}" ] || ! cp "$FDT_TLS_CERT_SRC" "$last"; then echo "Error response from daemon: Could not find the file in container flightdeck" >&2; exit 1; fi ;;
  *" up -d --build db-roles "*)
    if [ -e "$HOME/.flightdeck/fd.db" ] && [ ! -e "$HOME/.flightdeck/fd.db.moved-to-postgres" ]; then echo "대역 docker: 원장 관문 - 원장 자리에 표지 없는 fd.db 가 있다" >&2; exit 1; fi ;;
  *" ps -aq db-roles "*) echo rolesid ;;
  *" ps -aq db "*) [ ! -e "$st/created" ] || echo dbid ;;
  *" ps -aq flightdeck "*) [ ! -e "$st/created" ] || echo srvid ;;
  *" config --hash "*) for a in "$@"; do last=$a; done; echo "$last ${FDT_HASH:-h1}" ;;
  *" config --format json "*)
    f=${COMPOSE_ENV_FILES-}
    for k in FD_PG_SERVER_PGPASS_HOST FD_PG_BACKUP_PGPASS_HOST FD_BACKUP_HOST; do
      if [ -z "$f" ] || ! grep -qs "^$k=." "$f"; then echo "required variable $k is missing a value" >&2; exit 1; fi
    done
    sel "$f"; r1=${FD_REPOS:-$HOME}; hj=; [ -z "$hip" ] || hj="\"host_ip\":\"$hip\","
    ae=; for k in FD_AUTH FD_TLS FD_TLS_CERT FD_TLS_KEY FD_TRUSTED_PROXY FD_ALLOWED_HOSTS; do eval "v=\${$k-}; isset=\${$k+x}"; [ -n "$isset" ] || v=$(selv "$f" "$k"); ae="$ae,\"$k\":\"$v\""; done
    vs="{\"type\":\"bind\",\"source\":\"$HOME/.flightdeck\",\"target\":\"/data\"},{\"type\":\"bind\",\"source\":\"$led\",\"target\":\"/ledger\"}"
    for rr in "$r1" "${FD_REPOS2:-$r1}" "${FD_REPOS3:-$r1}" "${FD_REPOS4:-$r1}"; do vs="$vs,{\"type\":\"bind\",\"source\":\"$rr\",\"target\":\"$rr\",\"read_only\":true}"; done
    printf '{"name":"v","services":{"db":{"environment":{"POSTGRES_DB":"%s"},"volumes":[{"type":"volume","source":"pgdata","target":"/var/lib/postgresql/data"},{"type":"volume","source":"pgrun","target":"/var/run/postgresql"}]},' "$d"
    printf '"db-backup":{"environment":{"FD_DB_BACKUP_DIR":"/backups/daily","PGDATABASE":"%s","PGHOST":"db","PGPASSFILE":"/run/secrets/fd_pg_backup_pgpass","PGPORT":"5432","PGUSER":"fd_backup"},"volumes":[{"type":"bind","source":"%s","target":"/backups"}],"secrets":[{"source":"fd_pg_backup_pgpass"}]},' "$d" "$bk"
    printf '"flightdeck":{"environment":{"FD_ADDR":":7420","FD_DB":"postgres://fd_server@db:5432/%s","FD_LEDGER":"/ledger","FD_TOKEN":"%s"%s,"PGPASSFILE":"/run/secrets/fd_pg_server_pgpass"},"ports":[{%s"target":7420,"published":"%s","protocol":"tcp"}],"volumes":[%s],"secrets":[{"source":"fd_pg_server_pgpass"}]}},' "$d" "${FD_TOKEN-}" "$ae" "$hj" "$hport" "$vs"
    printf '"volumes":{"pgdata":{"name":"%s-pgdata","external":true},"pgrun":{"name":"%s-pgrun","external":true}},"secrets":{"fd_pg_backup_pgpass":{"file":"%s"},"fd_pg_server_pgpass":{"file":"%s"}}}\n' "$i" "$i" "$bp" "$sp" ;;
  *" stop flightdeck "*) rm -f "$st/up" ;;
  *" down "*) rm -f "$st/up" "$st/created" "$st/started" "$st/hash"; : > "$st/downed" ;;
  esac
  case "$*" in *" up -d"|*" up -d --build")
    : > "$st/created"; echo "${FDT_HASH:-h1}" > "$st/hash"
    [ -z "${FDT_TRACK_TOKEN-}" ] || printf '%s' "${FD_TOKEN-}" > "$st/token"
    if [ -n "${FDT_UP_CREATE_ONLY-}" ]; then echo "대역 docker: 만들기만 하고 섰다" >&2; exit 1; fi
    : > "$st/up"; : > "$st/started" ;;
  esac
  exit 0 ;;
inspect)
  [ -e "$st/created" ] || { echo "Error: No such object: flightdeck" >&2; exit 1; }
  case " $* " in *" -f "*|*" --format "*) ;; *)
    shift; out=
    for c in "$@"; do
      case "$c" in flightdeck) s=flightdeck;; dbid) s=db;; bkid) s=db-backup;; *) echo "Error: No such object: $c" >&2; exit 1;; esac
      out="$out${out:+,}$(ijson "$s")"
    done
    printf '[%s]\n' "$out"; exit 0 ;;
  esac
  case "$*" in
  *working_dir*) echo "$FDT_W" ;;
  *compose.project*) echo "$FDT_P" ;;
  *config-hash*) cat "$st/hash" ;;
  *State.Status*) if [ -e "$st/up" ]; then echo running; elif [ -e "$st/started" ]; then echo exited; else echo created; fi ;;
  *Mounts*) if [ -n "${FDT_MOUNTS+x}" ]; then printf '%s\n' "$FDT_MOUNTS"; else printf '%s\n' /repos/one /repos/two; fi ;;
  *Config.Env*) echo "FD_DB=${FDT_FD_DB:-/data/fd.db}"
    if [ -n "${FDT_TRACK_TOKEN-}" ] && [ -e "$st/token" ]; then echo "FD_TOKEN=$(cat "$st/token")"; else echo "FD_TOKEN=${FDT_FD_TOKEN-token-of-the-running-server}"; fi
    [ -z "${FDT_FD_AUTH+x}" ] || echo "FD_AUTH=$FDT_FD_AUTH" ;;
  esac
  exit 0 ;;
ps)
  case "$*" in
  *service=flightdeck*) [ ! -e "$st/up" ] || echo srvid ;;
  *service=db) [ ! -e "$st/created" ] || echo dbid ;;
  *service=db-backup*oneoff=False*) [ ! -e "$st/created" ] || echo bkid ;;
  *service=db-backup*) [ -z "${FDT_DUMPS-}" ] || echo "$FDT_DUMPS" ;;
  *" --format {{.Names}}") [ ! -e "$st/created" ] || echo flightdeck; [ -z "${FDT_NAMES-}" ] || echo "$FDT_NAMES"
    if [ -n "${FDT_NAMES_LATER-}" ] && [ -e "$st/downed" ]; then [ ! -e "$st/names-seen" ] || echo "$FDT_NAMES_LATER"; : > "$st/names-seen"; fi ;;
  esac
  exit 0 ;;
wait) echo "${FDT_WAIT:-0}"; exit 0 ;;
esac
exit 0
`

// fakeSQLite 는 대역 sqlite3 다. 부른 것을 FDT_LOG 에 `SQLITE3 PWD=<자리> ARGS=<인자>` 로 적고, 두 부름만 받는다(`-readonly` 는 앞에
// 올 수 있다):
//   - `<원장> "VACUUM INTO '<사본>'"` 은 원장을 사본 자리로 뜬다(사본 자리에 파일이 있으면 진짜처럼 선다). 원장 옆에 -wal 이 있으면
//     진짜처럼 다룬다: 사본은 WAL 의 커밋까지 담고(원장 + WAL), 읽기 전용(`-readonly`)이 아니면 닫으며 체크포인트해 WAL 을 원장에
//     옮기고 지운다 - 원장 파일의 내용이 바뀐다(진짜 sqlite3 와 같다 - 읽기 전용 연결은 체크포인트하지 않는다). FDT_SQLITE_RACE 가
//     있으면 뜬 뒤 원장에 한 건 쓴다(뜨는 동안 다른 프로세스가 썼다).
//   - `-readonly <원장> 'SELECT MAX(version) FROM schema_version'` 은 원장의 판을 낸다: 내용이 `v<N>` 이면 N, 아니면 22.
//   - `-version` 은 판(FDT_SQLITE_VERSION, 기본 3.45.1)을 진짜처럼 낸다 - FDT_LOG 에 적지 않는다(부름 수를 세는 시험이 그대로다).
//
// FDT_SQLITE_FAIL 이 있으면 (`-version` 밖의 부름이) 실패한다. FDT_SQLITE_WAL_LEFT 가 empty 면 읽기 전용으로 뜬 뒤 빈 fd.db-wal 을
// 남긴다(진짜 sqlite3 가 쓸 수 있는 디렉토리에서 그렇게 한다 - 쓴 것은 없다), commit 이면 뜬 뒤 fd.db-wal 에 커밋 한 건을 쓴다.
const fakeSQLite = `#!/bin/sh
if [ "$*" = -version ]; then echo "${FDT_SQLITE_VERSION:-3.45.1} 2024-01-30 16:01:20 fake"; exit 0; fi
printf 'SQLITE3 PWD=%s ARGS=%s\n' "$PWD" "$*" >> "$FDT_LOG"
if [ -n "${FDT_SQLITE_FAIL-}" ]; then echo "대역 sqlite3: 실패를 낸다" >&2; exit 1; fi
ro=; if [ "$1" = -readonly ]; then ro=1; shift; fi
if [ $# -eq 2 ] && [ -n "$ro" ] && [ -f "$1" ] && [ "$2" = 'SELECT MAX(version) FROM schema_version' ]; then
  v=$(cat "$1"); case "$v" in v[0-9]*) echo "${v#v}" ;; *) echo 22 ;; esac; exit 0
fi
to=$(printf '%s\n' "$2" | sed -n "s/^VACUUM INTO '\(.*\)'\$/\1/p")
if [ $# -ne 2 ] || [ -z "$to" ] || [ ! -f "$1" ]; then echo "대역 sqlite3: 모르는 부름($*)" >&2; exit 1; fi
if [ -e "$to" ]; then echo "Runtime error: output file already exists" >&2; exit 1; fi
if [ -f "$1-wal" ]; then cat "$1" "$1-wal" > "$to"; else cp "$1" "$to"; fi
if [ -z "$ro" ] && [ -f "$1-wal" ]; then cat "$1-wal" >> "$1" && rm -f "$1-wal"; fi
if [ -n "${FDT_SQLITE_RACE-}" ]; then printf '+race' >> "$1"; fi
case "${FDT_SQLITE_WAL_LEFT-}" in empty) [ -e "$1-wal" ] || : > "$1-wal" ;; commit) printf '+commit' >> "$1-wal" ;; esac
`

// fakeCurl 은 업그레이드 8 의 건강 확인 대역이다: 부른 인자를 FDT_LOG 에 `CURL ARGS=<인자>` 로 적고 /healthz 의 몸을 낸다(FDT_DB_OK
// 가 있으면 db_ok 가 그 값). FDT_CURL_FAIL 이 있으면 연결을 못 한 curl 처럼 출력 없이 7 로 끝난다.
const fakeCurl = `#!/bin/sh
printf 'CURL ARGS=%s\n' "$*" >> "$FDT_LOG"
if [ -n "${FDT_CURL_FAIL-}" ]; then echo "curl: (7) Failed to connect" >&2; exit 7; fi
echo "{\"ok\":true,\"db_ok\":${FDT_DB_OK:-true},\"db_locale_ok\":true}"
`

// fakeGit · fakeGo 는 sqlite-last 한 줄(「원장이 이관 판(22)이어야 한다」)의 대역이다. git 은 clone 이면 그 자리에 server 를 만들고,
// rev-parse 는 태그 sqlite-last 가 가리킬 커밋을 낸다. status 는 FDT_GIT_STATUS(작업 트리에 남은 파일 줄, 기본 빈 값 - 깨끗하다)를 낸다. go 는 `run ./cmd/fd migrate --db <사본>` 만 받아 사본을 v22 로 고친다. 둘 다
// 부른 자리와 인자를 FDT_LOG 에 적는다. fakeSudo 는 적기만 한다 - 시험이 운영 자리에 손대지 않는다.
const (
	fakeGit = `#!/bin/sh
printf 'GIT PWD=%s ARGS=%s\n' "$PWD" "$*" >> "$FDT_LOG"
case "$1" in
clone) mkdir -p "$3/server" ;;
rev-parse) echo 777d366c2536867f6daa00f6675164613375fed6 ;;
status) [ -z "${FDT_GIT_STATUS-}" ] || printf '%s\n' "$FDT_GIT_STATUS" ;;
esac
`
	fakeGo = `#!/bin/sh
printf 'GO PWD=%s ARGS=%s\n' "$PWD" "$*" >> "$FDT_LOG"
[ "$1 $2 $3 $4" = "run ./cmd/fd migrate --db" ] && [ -f "$5" ] || { echo "대역 go: 모르는 부름($*)" >&2; exit 1; }
echo v22 > "$5"
`
	fakeSudo = `#!/bin/sh
printf 'SUDO ARGS=%s\n' "$*" >> "$FDT_LOG"
`
)

// procShell 은 덩이를 붙여 넣는 셸 하나다. stdin 이면 덩이를 표준 입력으로 준다(대화형 셸에 붙여 넣는 꼴), 아니면 `-c` 로 준다.
type procShell struct {
	name  string
	path  string
	args  []string
	stdin bool
}

// pasteShells 는 사람이 덩이를 붙여 넣는 셸이다 - 대화형 bash(macOS 면 /bin/bash 3.2)와, 있으면 대화형 zsh.
func pasteShells(t *testing.T) []procShell {
	t.Helper()
	bash := "/bin/bash"
	if _, err := os.Stat(bash); err != nil {
		p, err := exec.LookPath("bash")
		if err != nil {
			t.Fatalf("bash 가 없다 - README 절차를 셸로 재지 못한다: %v", err)
		}
		bash = p
	}
	out := []procShell{{"bash -i", bash, []string{"--norc", "--noprofile", "--noediting", "-i"}, true}}
	if zsh, err := exec.LookPath("zsh"); err == nil {
		out = append(out, procShell{"zsh -f -i", zsh, []string{"-f", "-i"}, true})
	}
	return out
}

// procRun 은 절차 시험의 갈래 하나를 다른 갈래와 함께(병렬로) 돌린다. 갈래는 저마다 제 판(newProcRig - 임시 홈 · 선택 파일 자리 ·
// 대역 docker · 기록)을 세우고 셸을 명시한 env 로 띄우므로, 프로세스 환경 · 작업 디렉터리 · 패키지 변수를 나누지 않는다. 갈래 안의
// 차례(다시 붙여 넣기 같은)는 한 갈래 안에 둔다 - 갈래 사이에 이어지는 상태를 두지 마라.
// ★ 갈래가 많은 절차 시험(셸 · 대역 프로세스를 수십 번 띄운다)을 직렬로 돌리면 이 패키지 시험 시간의 큰 몫이 그 사슬 하나에 몰려,
// 부하가 걸린 기계에서 `go test ./...` 의 기본 제한을 넘겼다.
func procRun(t *testing.T, name string, f func(t *testing.T)) bool {
	t.Helper()
	return t.Run(name, func(t *testing.T) {
		t.Parallel()
		f(t)
	})
}

// procRig 는 시험 한 판의 자리다: 홈(~/.flightdeck 가 /data 다) · 선택 파일 자리 · 대역 docker · 상태 · 기록.
type procRig struct {
	t                          *testing.T
	shell                      procShell
	procs                      readmeProcs
	home, etc, state, log, bin string
	work, old                  string // 이 판의 자리(절차를 돌리는 곳) · 도는 서버의 라벨이 가리키는 자리
	env                        map[string]string
}

func newProcRig(t *testing.T, shell procShell, procs readmeProcs) *procRig {
	t.Helper()
	root := t.TempDir()
	r := &procRig{t: t, shell: shell, procs: procs, env: map[string]string{}}
	for _, d := range []*string{&r.home, &r.etc, &r.state, &r.bin, &r.work, &r.old} {
		*d = filepath.Join(root, "d"+randHex(t, 4))
		if err := os.MkdirAll(*d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	r.log = filepath.Join(root, "docker.log")
	if err := os.MkdirAll(filepath.Join(r.home, ".flightdeck"), 0o700); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{"docker": fakeDocker, "sqlite3": fakeSQLite, "git": fakeGit, "go": fakeGo, "sudo": fakeSudo, "curl": fakeCurl} {
		r.tool(name, body)
	}
	// 옛 판의 자리는 원장(대역 sqlite3 로 판 22)과 같은 판을 안다 - 마지막 SQLite 증분이 022 다.
	r.knows(r.old, 22)
	return r
}

// tool 은 이 판의 대역 bin 에 name 이라는 대역 실행 파일(본문 body)을 둔다 - 이미 있으면 바꾼다. 파일은 sharedTool 의 공용 자리를
// 가리키는 링크다. 링크 자리에 바로 쓰면 공용 파일이 바뀌므로 write 는 대역 bin 아래를 거절한다 - 판의 대역은 이것으로만 바꾼다.
func (r *procRig) tool(name, body string) {
	r.t.Helper()
	linkTool(r.t, filepath.Join(r.bin, name), body)
}

// knows 는 자리 dir 를 SQLite 판 v 를 아는 설치본으로 둔다(server/internal/store/migrations 의 마지막 증분이 v 다).
func (r *procRig) knows(dir string, v int) {
	r.t.Helper()
	m := filepath.Join(dir, "server", "internal", "store", "migrations")
	if err := os.MkdirAll(m, 0o700); err != nil {
		r.t.Fatal(err)
	}
	for _, n := range []int{v - 1, v} {
		r.write(filepath.Join(m, fmt.Sprintf("%03d_step.sql", n)), "")
	}
}

// withoutSQLite 는 sqlite3 가 없는 PATH 를 준다 - 대역 bin 과 시스템 자리의 실행 파일을 sqlite3 만 빼고 한 디렉토리에 잇는다
// (macOS 는 /usr/bin/sqlite3 가 기본으로 있어 PATH 에서 대역만 빼서는 못 잰다).
func (r *procRig) withoutSQLite() {
	r.t.Helper()
	dir := filepath.Join(r.t.TempDir(), "nosqlite")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		r.t.Fatal(err)
	}
	for _, src := range []string{r.bin, "/usr/bin", "/bin", "/usr/sbin", "/sbin"} {
		ents, _ := os.ReadDir(src)
		for _, e := range ents {
			if e.Name() == "sqlite3" {
				continue
			}
			if _, err := os.Lstat(filepath.Join(dir, e.Name())); err == nil {
				continue // 앞 자리가 이긴다 - PATH 의 차례와 같다
			}
			if err := os.Symlink(filepath.Join(src, e.Name()), filepath.Join(dir, e.Name())); err != nil {
				r.t.Fatal(err)
			}
		}
	}
	if _, err := os.Lstat(filepath.Join(dir, "sqlite3")); err == nil {
		r.t.Fatal("sqlite3 를 뺀 PATH 에 sqlite3 가 있다")
	}
	r.env["PATH"] = dir
}

// sqliteCalls 는 기록 가운데 sqlite3 호출이다.
func sqliteCalls(calls []string) []string {
	var out []string
	for _, c := range calls {
		if strings.HasPrefix(c, "SQLITE3 ") {
			out = append(out, c)
		}
	}
	return out
}

// setMtime 은 파일의 mtime 을 지금에서 d 만큼 옮긴다 - 내용은 그대로다.
func (r *procRig) setMtime(path string, d time.Duration) {
	r.t.Helper()
	at := time.Now().Add(d)
	if err := os.Chtimes(path, at, at); err != nil {
		r.t.Fatal(err)
	}
}

// srcPrint 는 원장 자리(dir)의 원본 지문이다 - 업그레이드 3 의 srcprint 와 같은 꼴(파일마다 `이름 크기 sha256`, 없거나 0 바이트면 `이름 -`).
// 3 이 사본 옆에 남긴 지문이 이 꼴과 같은지는 「끝까지 돈다」가 잰다.
func srcPrint(dir string) string {
	var b strings.Builder
	for _, f := range []string{"fd.db", "fd.db-wal"} {
		raw, err := os.ReadFile(filepath.Join(dir, f))
		if err != nil || len(raw) == 0 { // 덩이의 srcprint 처럼 없는 파일과 0 바이트 파일은 같은 「-」다
			fmt.Fprintf(&b, "%s -\n", f)
			continue
		}
		fmt.Fprintf(&b, "%s %d %x\n", f, len(raw), sha256.Sum256(raw))
	}
	return b.String()
}

// copied 는 3 이 사본을 뜬 자리를 둔다: 사본(body)과 그 옆에 지금 원본의 지문(fd-move.db.source).
func (r *procRig) copied(body string) {
	r.t.Helper()
	r.write(r.data("fd-move.db"), body)
	r.write(r.data("fd-move.db.source"), srcPrint(r.data("")))
}

func (r *procRig) data(name string) string { return filepath.Join(r.home, ".flightdeck", name) }
func (r *procRig) on() string              { return filepath.Join(r.etc, "compose.env") }
func (r *procRig) off() string             { return r.on() + ".off" }

func (r *procRig) write(path, body string) {
	r.t.Helper()
	if rel, err := filepath.Rel(r.bin, path); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		r.t.Fatalf("%s 는 대역 bin 아래다 - 그 자리는 공용 대역을 가리키는 링크라 바로 쓰면 공용 파일이 바뀐다. tool 로 바꿔라", path)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		r.t.Fatal(err)
	}
}

func (r *procRig) exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// authOf 는 마지막 exec 에서 args 를 담은 docker 호출이 받은 FD_TOKEN · FD_AUTH 다(`TOKEN=<값> AUTH=<값>`, 없으면 빈 글).
func (r *procRig) authOf(args string) string { return r.envOf(".auth", " TOKEN=", args) }

// uidOf 는 마지막 exec 에서 args 를 담은 docker 호출이 받은 FD_UID · FD_GID 다(`UID=<값> GID=<값>`, 없으면 빈 글).
func (r *procRig) uidOf(args string) string { return r.envOf(".uid", " UID=", args) }

func (r *procRig) envOf(suffix, mark, args string) string {
	raw, _ := os.ReadFile(r.log + suffix)
	got := ""
	for _, l := range strings.Split(string(raw), "\n") {
		if i := strings.Index(l, mark); i >= 0 && strings.Contains(l[:i], args) {
			got = l[i+1:]
		}
	}
	return got
}

func (r *procRig) read(path string) string {
	r.t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		r.t.Fatalf("%s 를 못 읽었다: %v", path, err)
	}
	return strings.TrimSpace(string(raw))
}

// serverUp 은 도는 서버(라벨 프로젝트 p · 자리 w)를 둔다.
func (r *procRig) serverUp(p, w string) {
	r.write(filepath.Join(r.state, "created"), "")
	r.write(filepath.Join(r.state, "up"), "")
	r.env["FDT_P"], r.env["FDT_W"] = p, w
}

// sub 는 글의 운영 자리(/etc/flightdeck)를 이 판의 자리로 바꾼다.
func (r *procRig) sub(s string) string { return strings.ReplaceAll(s, "/etc/flightdeck", r.etc) }

// exec 는 cwd 에서 스크립트를 이 판의 셸로 돌리고 출력과 docker 기록 줄을 낸다. 종료 코드는 스크립트가 `BLOCK_RC=` 로 찍는다
// (대화형 셸은 표준 입력이 끝나면 마지막 명령의 코드로 끝나 덩이의 코드를 잃는다).
func (r *procRig) exec(cwd, script string) (rc string, calls []string, out string) {
	r.t.Helper()
	_ = os.Remove(r.log)
	_ = os.Remove(r.log + ".auth")
	_ = os.Remove(r.log + ".uid")
	var cmd *exec.Cmd
	if r.shell.stdin {
		cmd = exec.Command(r.shell.path, r.shell.args...)
		cmd.Stdin = strings.NewReader(script + "\n")
	} else {
		cmd = exec.Command(r.shell.path, append(append([]string{}, r.shell.args...), "-c", script)...)
	}
	cmd.Dir = cwd
	env := []string{"HOME=" + r.home, "PATH=" + r.bin + ":/usr/bin:/bin:/usr/sbin:/sbin", "LANG=C.UTF-8",
		"FDT_LOG=" + r.log, "FDT_STATE=" + r.state, "FDT_FD=" + testBinary(r.t), "PS1=", "PS2=", "BASH_SILENCE_DEPRECATION_WARNING=1"}
	for k, v := range r.env {
		env = append(env, k+"="+v)
	}
	cmd.Env = env
	b, _ := cmd.CombinedOutput()
	out = string(b)
	if m := regexp.MustCompile(`BLOCK_RC=(\d+)`).FindStringSubmatch(out); m != nil {
		rc = m[1]
	} else {
		r.t.Fatalf("%s: 덩이의 종료 코드가 안 나왔다(셸이 덩이 전에 섰다):\n%s", r.shell.name, out)
	}
	if raw, err := os.ReadFile(r.log); err == nil {
		calls = strings.Split(strings.TrimSpace(string(raw)), "\n")
	}
	return rc, calls, out
}

// run 은 셸 함수 정의 뒤 cwd 에서 앞줄(prelude)과 덩이(block)를 돌린다. 덩이의 부분 셸이 닫힌 바로 뒤에 그 종료 코드를 찍어
// 낸다(덩이 뒤의 curl 같은 줄이 코드를 덮지 않게).
func (r *procRig) run(cwd, prelude, block string) (rc string, calls []string, out string) {
	r.t.Helper()
	body := r.sub(block) + "\n"
	if !strings.Contains(body, "\n)\n") {
		r.t.Fatalf("덩이가 `)` 줄로 닫히는 부분 셸이 아니다:\n%s", block)
	}
	body = strings.Replace(body, "\n)\n", "\n)\necho \"BLOCK_RC=$?\"\n", 1)
	return r.exec(cwd, r.sub(r.procs.defs)+"\ncd '"+cwd+"' || exit 99\n"+prelude+"\n"+body)
}

// composeCalls 는 기록 가운데 compose 호출만 낸다.
func composeCalls(calls []string) []string {
	var out []string
	for _, c := range calls {
		if strings.Contains(c, " ARGS=compose ") {
			out = append(out, c)
		}
	}
	return out
}

// called 는 compose 호출 가운데 인자가 args 로 끝나는 첫 줄이다(없으면 "").
func called(calls []string, args string) string {
	for _, c := range composeCalls(calls) {
		if strings.HasSuffix(c, " "+args) {
			return c
		}
	}
	return ""
}

// calledAt 은 compose 호출 가운데 인자가 args 로 끝나는 첫 줄의 차례다(없으면 -1).
func calledAt(calls []string, args string) int {
	if at := calledAll(calls, args); len(at) > 0 {
		return at[0]
	}
	return -1
}

// calledAll 은 compose 호출 가운데 인자가 args 로 끝나는 줄의 차례 전부다.
func calledAll(calls []string, args string) []int {
	var at []int
	for i, c := range composeCalls(calls) {
		if strings.HasSuffix(c, " "+args) {
			at = append(at, i)
		}
	}
	return at
}

// upgradeVerify 는 업그레이드의 6(계정을 바꾸기 전) · 7(켜기 전)이 옮긴 사본과 Postgres 원장을 맞대는 compose 호출이다.
const upgradeVerify = "run --rm migrate migrate verify --from /data/fd-move.db"

// measureEmpty 는 「켜기 전에 섰을 때」 가 의 빈 원장 재기다 - 4 와 같은 판정(빈 대상)을 판을 바꾸지 않고 잰다.
const measureEmpty = "run --rm migrate migrate --to 22 --require-empty --dry-run"

// measureVerify 는 가 가 Postgres 원장에 원장 행이 있을 때 옮긴 사본과 맞대는 compose 호출이다(앞의 재기가 db 를 띄웠다).
const measureVerify = "run --rm --no-deps migrate migrate verify --from /data/fd-move.db"

// upgradeImport 는 업그레이드 5 의 본 이관이다 - 원본이 아니라 3 이 뜬 사본을 옮긴다.
const upgradeImport = "run --rm --no-deps migrate migrate import-sqlite --from /data/fd-move.db"

// ran 은 기록 줄이 자리 pwd · 선택 파일 env 로 돌았는지다.
func ran(c, pwd, env string) bool { return strings.HasPrefix(c, "PWD="+pwd+" ENV="+env+" REPOS=") }

// healthCalls 는 기록 가운데 건강 확인의 curl 호출이다.
func healthCalls(calls []string) []string {
	var out []string
	for _, c := range calls {
		if strings.HasPrefix(c, "CURL ") {
			out = append(out, c)
		}
	}
	return out
}

// cpDest 는 건강 확인이 서버 인증서를 꺼내 둔 자리(첫 `cp flightdeck:` 호출의 끝 인자)다(없으면 "").
func cpDest(calls []string) string {
	for _, c := range composeCalls(calls) {
		if _, a, ok := strings.Cut(c, " ARGS=compose cp flightdeck:"); ok {
			if f := strings.Fields(a); len(f) == 2 {
				return f[1]
			}
		}
	}
	return ""
}

// TestREADMEProceduresStopWhole 은 README(정본 · 번역본)의 두 절차(업그레이드 · 켜기 전에 섰을 때)가 첫 실패에서 통째로 서고, 선 자리에 맞는 것만 남기며, 다시
// 붙여 넣으면 된 단계를 건너뛰는지 잰다 - 사람이 붙여 넣는 대화형 셸로.
func TestREADMEProceduresStopWhole(t *testing.T) {
	t.Parallel()
	for _, readme := range []string{"README.ko.md", "README.md"} {
		procs := loadReadmeProcs(t, readme)
		for _, shell := range pasteShells(t) {
			procRun(t, readme+"/"+shell.name, func(t *testing.T) {
				procRun(t, "업그레이드", func(t *testing.T) { checkUpgrade(t, shell, procs) })
				procRun(t, "켜기 전에 섰을 때", func(t *testing.T) { checkBeforeSwitchOn(t, shell, procs) })
				procRun(t, "옛 서버 복구", func(t *testing.T) { checkRecover(t, shell, procs) })
			})
		}
	}
}

// step6Check 는 업그레이드 덩이의 6 이 계정을 바꾸기(db-roles) 전에 migrate 컨테이너로 돌리는 fd 명령의 인자다(컨테이너의 진입점이
// fd 다). 사본 자리 /data/fd-move.db 는 from 으로 바꾼다. 6 의 그 자리에 fd 명령이 하나가 아니면 시험이 선다.
func step6Check(t *testing.T, upgrade, from string) []string {
	t.Helper()
	return upgradeCheck(t, upgrade, ": '6.", "fdc up -d --build db-roles", from)
}

// step7Check 는 업그레이드 덩이의 7 이 켜기 전에 migrate 컨테이너로 돌리는 재대조 fd 명령의 인자다(step6Check 와 같다).
func step7Check(t *testing.T, upgrade, from string) []string {
	t.Helper()
	return upgradeCheck(t, upgrade, ": '7.", "if ! grep -qs '^COMPOSE_FILE", from)
}

// upgradeCheck 는 업그레이드 덩이에서 head 부터 tail 앞까지에 migrate 컨테이너로 도는 fd 명령 하나의 인자다. 사본 자리
// /data/fd-move.db 는 from 으로 바꾼다. 그 자리에 fd 명령이 하나가 아니면 시험이 선다.
func upgradeCheck(t *testing.T, upgrade, head, tail, from string) []string {
	t.Helper()
	i := strings.Index(upgrade, head)
	j := -1
	if i >= 0 {
		j = strings.Index(upgrade[i:], tail)
	}
	if i < 0 || j < 0 {
		t.Fatalf("업그레이드 덩이에서 %q 뒤 %q 앞 자리를 못 찾았다", head, tail)
	}
	m := regexp.MustCompile(`fdc run --rm migrate (migrate [^;\n]*)`).FindAllStringSubmatch(upgrade[i:i+j], -1)
	if len(m) != 1 {
		t.Fatalf("%q 의 자리에 migrate 컨테이너로 도는 fd 명령이 %d 개다 - 두 원장을 맞대는 하나여야 한다: %q", head, len(m), m)
	}
	args := strings.Fields(m[0][1])
	for k, a := range args {
		if a == "/data/fd-move.db" {
			args[k] = from
		}
	}
	return args
}

// TestUpgradeStep6RefusesMixedVersions 는 업그레이드 6 의 db-roles 앞 명령을 README(정본 · 번역본)에서 글자 그대로 떼어, 판이 섞인
// 진짜 두 원장에 돌린다: 사본이 이관 판 아래(올리지 않은 사본 · 옛 판에서 옮기다 선 원장)이고 Postgres 원장이 이관 판이거나, 그
// 반대면 거절해 덩이가 계정을 바꾸기 전에 선다. 둘 다 이관 판이고 맞으면 지난다. 컨테이너의 migrate 는 Postgres 원장을 FD_DB 로
// 받는다(compose.yaml).
func TestUpgradeStep6RefusesMixedVersions(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t)
	old := pg.ImportFloor() - 1
	for _, c := range []struct {
		name      string
		lite, pgv int
		rc        int
		want      string
	}{
		{"SQLite 가 옛 판 · Postgres 가 이관 판", old, pg.ImportVersion, 1, fmt.Sprintf("원본이 SQLite 판 %d 이다", old)},
		{"SQLite 가 이관 판 · Postgres 가 옛 판", pg.ImportVersion, old, 1, "대상이 이관 판 범위"},
		{"둘 다 이관 판", pg.ImportVersion, pg.ImportVersion, 0, "두 원장이 맞다"},
	} {
		t.Run(c.name, func(t *testing.T) {
			src := storetest.EmptySQLiteV22(t) // 이 판에는 SQLite 판올림이 없다 - 고정본 스키마를 깔고 옛 판은 판 기록을 낮춘다
			if c.lite < pg.ImportVersion {
				lowerSQLiteLedger(t, src)
			}
			dsn := storetest.NewBare(t, "")
			if err := store.MigrateTo(ctx, dsn, c.pgv, quietLogger()); err != nil {
				t.Fatalf("Postgres 원장을 판 %d 로: %v", c.pgv, err)
			}
			env := maps.Clone(h.env)
			env[dbEnv] = dsn
			var ran [][]string
			for _, readme := range []string{"README.ko.md", "README.md"} {
				args := step6Check(t, loadReadmeProcs(t, readme).upgrade, src)
				if len(ran) > 0 && !slices.Equal(ran[0], args) {
					t.Fatalf("두 README 의 6 명령이 다르다: %q · %q", ran[0], args)
				}
				ran = append(ran, args)
				rc, out := h.runEnv(env, "", args...)
				if rc != c.rc || !strings.Contains(out, c.want) {
					t.Fatalf("%s 의 6 명령 fd %q: rc=%d(기대 %d), %q 가 없다:\n%s", readme, args, rc, c.rc, c.want, out)
				}
			}
		})
	}
}

// TestUpgradeStep7ComparesTheRaisedLedger 는 업그레이드 7 의 재대조 명령을 README(정본 · 번역본)에서 글자 그대로 떼어, 6 의 db-roles
// 앞 migrate 가 이 판(store.SchemaVersion)까지 올린 진짜 Postgres 원장에 돌린다: 사본(이관 판 고정본)을 이관 판 원장에 옮기고
// 이 판까지 올린 뒤에도 7 이 두 원장을 맞다고 해야 덩이가 켜고 띄운다. 이관 판 위의 증분은 인덱스만 · 이관 밖 새 표만 · 기존 표에
// NULL 칸만 더하므로(pg.ImportCeiling) 옮긴 것이 그대로이고, 새 표는 비어 있고 새 칸은 모두 NULL 이라 대조를 지난다(pg.PGOnlyAt ·
// pg.PGOnlyColumnsAt).
func TestUpgradeStep7ComparesTheRaisedLedger(t *testing.T) {
	if store.SchemaVersion <= pg.ImportVersion {
		t.Fatalf("이 판 %d 이 이관 판 %d 위가 아니다 - 오른 원장을 재는 이 시험의 전제를 다시 써라", store.SchemaVersion, pg.ImportVersion)
	}
	ctx := context.Background()
	h := newHarness(t)
	src := storetest.SQLiteV22(t)
	dsn := storetest.NewBare(t, "")
	if err := store.MigrateTo(ctx, dsn, pg.ImportVersion, quietLogger()); err != nil {
		t.Fatalf("Postgres 원장을 이관 판 %d 로: %v", pg.ImportVersion, err)
	}
	storetest.SettleClients(t, dsn, 0) // 이관은 대상에 붙은 다른 연결을 거절한다
	if _, err := store.ImportSQLite(ctx, src, dsn, store.TransferOptions{}, quietLogger()); err != nil {
		t.Fatalf("사본을 옮기지 못했다: %v", err)
	}
	// db-roles 앞 migrate 컨테이너의 판올림이다(판을 올리기 전에 덤프를 뜬다 - compose 의 FD_BACKUP_DIR, 덤프는 가짜다).
	if err := store.MigrateWith(ctx, dsn, store.MigrateOptions{BackupDir: fakeDumpOnPath(t, dsn)}, quietLogger()); err != nil {
		t.Fatalf("옮긴 원장을 이 판 %d 로: %v", store.SchemaVersion, err)
	}
	env := maps.Clone(h.env)
	env[dbEnv] = dsn
	var ran [][]string
	for _, readme := range []string{"README.ko.md", "README.md"} {
		args := step7Check(t, loadReadmeProcs(t, readme).upgrade, src)
		if len(ran) > 0 && !slices.Equal(ran[0], args) {
			t.Fatalf("두 README 의 7 명령이 다르다: %q · %q", ran[0], args)
		}
		ran = append(ran, args)
		if rc, out := h.runEnv(env, "", args...); rc != 0 || !strings.Contains(out, "두 원장이 맞다") {
			t.Fatalf("%s 의 7 명령 fd %q 가 판 %d 원장을 맞대지 못했다: rc=%d\n%s", readme, args, store.SchemaVersion, rc, out)
		}
	}
}

// upgradeRig 는 업그레이드 전의 자리다: 꺼 둔 선택 파일, SQLite 원장(사본은 아직 없다), 옛 판 자리에서 도는 서버.
func upgradeRig(t *testing.T, shell procShell, procs readmeProcs) *procRig {
	r := newProcRig(t, shell, procs)
	r.write(r.off(), updatePGSel)
	r.write(r.data("fd.db"), "old")
	r.serverUp("oldp", r.old)
	return r
}

// switchedOnRig 는 업그레이드가 7 에서 선택 파일을 켠 뒤 8 전에 선 자리다: 켠 선택 파일, 원본 · 사본과 두 표지, Postgres 원장의
// 행, 내려간 서버.
func switchedOnRig(t *testing.T, shell procShell, procs readmeProcs) *procRig {
	r := newProcRig(t, shell, procs)
	r.write(r.on(), updatePGSel)
	r.write(r.data("fd.db"), "old")
	r.copied("old")
	r.write(r.data("fd-move.db.moved-to-postgres"), "")
	r.write(r.data("fd.db.moved-to-postgres"), "")
	r.write(filepath.Join(r.state, "pgrows"), "")
	return r
}

// newShellAuth 는 새 셸이 「다시 돌 때(새 셸)」의 읽기 줄로 다시 주는 서버 토큰이다(1 의 fdwhere 가 읽어 둔 값은 새 셸에 없다).
const newShellAuth = "export FD_TOKEN='token-of-the-running-server'"

const newShellRepos = "export FD_REPOS='/repos/one' FD_REPOS2='/repos/two' FD_REPOS3='' FD_REPOS4=''; " + newShellAuth

func checkUpgrade(t *testing.T, shell procShell, procs readmeProcs) {
	procRun(t, "끝까지 돈다", func(t *testing.T) {
		r := upgradeRig(t, shell, procs)
		rc, calls, out := r.run(r.work, "fdwhere", procs.upgrade)
		if rc != "0" {
			t.Fatalf("덩이가 %s 로 섰다:\n%s", rc, out)
		}
		if !r.exists(r.on()) || r.exists(r.off()) || !r.exists(r.data("fd.db.moved-to-postgres")) || !r.exists(r.data("fd-move.db.moved-to-postgres")) {
			t.Fatalf("끝난 뒤 선택 파일 · 표지가 맞지 않다(켬 %v · 끔 %v · 원장 자리 표지 %v · 사본 표지 %v)", r.exists(r.on()), r.exists(r.off()),
				r.exists(r.data("fd.db.moved-to-postgres")), r.exists(r.data("fd-move.db.moved-to-postgres")))
		}
		// 3 은 원장 자리에서 읽기 전용 sqlite3 의 VACUUM INTO 로 사본을 .part 에 뜬 뒤 옮긴다 - 반쯤 쓴 사본이 남지 않고, 원본은 읽기만 한다.
		if sq := sqliteCalls(calls); len(sq) != 1 || sq[0] != "SQLITE3 PWD="+r.data("")+" ARGS=-readonly fd.db VACUUM INTO 'fd-move.db.part'" {
			t.Errorf("3 이 원장 자리에서 읽기 전용 VACUUM INTO 로 사본을 한 번 뜨지 않았다: %q", sq)
		}
		if r.read(r.data("fd-move.db")) != "old" || r.exists(r.data("fd-move.db.part")) || r.read(r.data("fd.db")) != "old" {
			t.Error("3 이 뜬 사본이 원본과 다르거나 .part 가 남았거나 원본이 바뀌었다")
		}
		// 3 은 사본 옆에 원본의 지문(크기 · sha256)을 남긴다 - 셸의 wc · openssl 출력을 이 꼴로 접는다.
		if got, want := r.read(r.data("fd-move.db.source")), strings.TrimSpace(srcPrint(r.data(""))); got != want || r.exists(r.data("fd-move.db.source.part")) {
			t.Errorf("3 이 남긴 원본 지문이 %q 다 - %q 여야 한다(.part 남음 %v)", got, want, r.exists(r.data("fd-move.db.source.part")))
		}
		if sq := sqliteCalls(calls); len(sq) == 1 {
			d, s3, b := slices.Index(calls, called(calls, "-p oldp down")), slices.Index(calls, sq[0]), slices.Index(calls, called(calls, "build"))
			if d < 0 || s3 < d || b < s3 {
				t.Errorf("3 의 사본이 2 의 내리기 뒤 · 4 의 짓기 전에 뜨지 않았다:\n%s", strings.Join(calls, "\n"))
			}
		}
		for _, want := range []struct{ args, pwd, env string }{
			{"-p oldp down", r.old, ""},
			{fmt.Sprintf("run --rm migrate migrate --to %d --require-empty", pg.ImportVersion), r.work, r.off()},
			{"run --rm --no-deps migrate migrate import-sqlite --from /data/fd-move.db --dry-run", r.work, r.off()},
			{upgradeImport, r.work, r.off()},
			{upgradeVerify, r.work, r.off()},
			{"up -d --build", r.work, r.on()},
		} {
			if c := called(calls, want.args); !ran(c, want.pwd, want.env) {
				t.Errorf("`%s` 가 자리 %s · 선택 파일 %q 로 안 돌았다: %q", want.args, want.pwd, want.env, c)
			}
		}
		// ★ 이 판은 SQLite 원장을 열지 않는다 - 원본(/data/fd.db)을 판올림 · 이관 · 대조에 주는 호출이 없다.
		if strings.Contains(strings.Join(composeCalls(calls), "\n"), "/data/fd.db") {
			t.Errorf("덩이가 원본(/data/fd.db)을 compose 에 줬다 - 옮기고 맞대는 것은 사본이다:\n%s", strings.Join(calls, "\n"))
		}
		if v, d := calledAll(calls, upgradeVerify), calledAt(calls, "up -d --build db-roles"); len(v) != 2 || d < 0 || v[0] > d || v[1] < d {
			t.Errorf("6 이 두 원장의 판을 db-roles(그 앞의 migrate 가 원장을 올린다) 전에 맞대고 7 이 그 뒤에 다시 맞대야 한다(맞대기 %v · db-roles %d):\n%s",
				v, d, strings.Join(calls, "\n"))
		}
		if c := called(calls, "up -d --build"); !strings.Contains(c, " REPOS=/repos/one,/repos/two,, ") {
			t.Errorf("8 의 up 이 1 이 읽은 저장소 마운트로 안 돌았다: %q", c)
		}
		// 8 은 띄운 뒤 ps -a 를 내고, 건강 확인이 띄운 서비스의 게시 주소(compose port)와 렌더(compose config)를 켠 선택 파일로 읽는다.
		if cc, u := composeCalls(calls), calledAt(calls, "up -d --build"); u < 0 || !slices.EqualFunc(cc[u+1:], []string{"ps -a", "port flightdeck 7420", "config --format json"},
			func(c, want string) bool {
				return ran(c, r.work, r.on()) && strings.HasSuffix(c, " ARGS=compose "+want)
			}) {
			t.Errorf("8 의 올리기 뒤 compose 호출이 ps -a · port · config(켠 선택 파일)가 아니다:\n%s", strings.Join(calls, "\n"))
		}
		// 8 은 「8 끝」 뒤에 부분 셸(set -eu) 안에서 /healthz 를 따로 잰다 - 그 출력과 건강 확인 줄이 덩이의 종료 코드(부분 셸이
		// 닫힌 뒤 찍는다)보다 먼저, 「8 끝」 뒤에 나온다.
		e8 := regexp.MustCompile(`8 끝: |8 done: `).FindStringIndex(out)
		ok := regexp.MustCompile(`건강 확인: /healthz 의 db_ok · db_locale_ok 가 true 다|health check: db_ok and db_locale_ok of /healthz are true`).FindStringIndex(out)
		h, b := strings.Index(out, `"db_locale_ok":true}`), strings.Index(out, "BLOCK_RC=")
		if e8 == nil || ok == nil || h < e8[0] || ok[0] < h || ok[0] > b {
			t.Errorf("8 이 「8 끝」 뒤에 부분 셸 안에서 /healthz 를 재고 건강 확인 줄을 따로 내지 않았다:\n%s", out)
		}
		// 건강 확인은 환경 프록시 · ~/.curlrc 를 타지 않는다(-q 는 첫 인자여야 ~/.curlrc 를 건너뛴다). 모든 인터페이스에 게시한
		// 서버(선택 파일에 FD_PUBLISH_ADDR 가 없다)는 루프백으로 묻고, FD_TLS 가 files 가 아니면 http 다.
		if c := healthCalls(calls); len(c) != 1 || !strings.HasPrefix(c[0], "CURL ARGS=-q --noproxy * ") || !strings.HasSuffix(c[0], " http://127.0.0.1:7420/healthz") {
			t.Errorf("8 의 건강 확인이 -q --noproxy '*' 로 게시 주소의 /healthz 를 한 번 재지 않았다: %v", c)
		}
	})
	// 중요: 건강 확인은 띄운 서비스의 실제 엔드포인트로 묻는다 - 게시 주소 · 포트는 compose port, 전송은 렌더의 FD_TLS 다. 한때
	//   localhost:7420 의 http 로만 물어, 다른 주소 · 포트에 게시했거나 FD_TLS=files 인 서버를 「닿지 못했다」로 냈다.
	procRun(t, "건강 확인은 띄운 서버의 게시 주소 · 포트로 묻는다", func(t *testing.T) {
		r := upgradeRig(t, shell, procs)
		r.write(r.off(), updatePGSel+"FD_PUBLISH_ADDR=127.0.0.1:17420\n")
		rc, calls, out := r.run(r.work, "fdwhere", procs.upgrade)
		if c := healthCalls(calls); rc != "0" || len(c) != 1 || !strings.HasSuffix(c[0], " http://127.0.0.1:17420/healthz") {
			t.Fatalf("건강 확인이 게시 주소 · 포트(127.0.0.1:17420)로 묻지 않았다(rc=%s): %v\n%s", rc, c, out)
		}
	})
	procRun(t, "FD_TLS=files 면 서버 인증서를 믿을 CA 로 주고 https 로 묻는다", func(t *testing.T) {
		r := upgradeRig(t, shell, procs)
		r.write(r.off(), updatePGSel+"FD_TLS=files\nFD_TLS_CERT=/certs/fd.crt\nFD_TLS_KEY=/certs/fd.key\n")
		r.env["FDT_TLS_CERT_SRC"], _ = writeTLSPair(t, t.TempDir(), "fd.example.test")
		rc, calls, out := r.run(r.work, "fdwhere", procs.upgrade)
		if rc != "0" || !ran(called(calls, "cp flightdeck:/certs/fd.crt "+cpDest(calls)), r.work, r.on()) {
			t.Fatalf("건강 확인이 렌더의 FD_TLS_CERT 를 띄운 서버에서 꺼내지 않았다(rc=%s):\n%s\n%s", rc, strings.Join(calls, "\n"), out)
		}
		// 검증을 끄지 않는다(-k · --insecure 없음) - 꺼낸 서버 인증서를 CA 로 주고, 그 DNS 이름으로 게시 주소에 붙는다.
		c := healthCalls(calls)
		if len(c) != 1 || !strings.Contains(c[0], " --cacert "+cpDest(calls)+" ") ||
			!strings.HasSuffix(c[0], " --connect-to fd.example.test:7420:127.0.0.1:7420 https://fd.example.test:7420/healthz") ||
			strings.Contains(c[0], " -k") || strings.Contains(c[0], "--insecure") {
			t.Fatalf("건강 확인이 서버 인증서를 CA 로 준 https 로 묻지 않았다: %v", c)
		}
		if r.exists(cpDest(calls)) {
			t.Errorf("건강 확인이 꺼낸 인증서 사본(%s)을 남겼다", cpDest(calls))
		}
		if !regexp.MustCompile(`건강 확인: /healthz 의 db_ok · db_locale_ok 가 true 다|health check: db_ok and db_locale_ok of /healthz are true`).MatchString(out) {
			t.Fatalf("https 건강 확인이 끝 줄을 내지 않았다:\n%s", out)
		}
	})
	procRun(t, "FD_TLS=files 인데 서버 인증서를 못 꺼내면 TLS 확인 건너뜀 한 줄로 끝난다", func(t *testing.T) {
		r := upgradeRig(t, shell, procs)
		r.write(r.off(), updatePGSel+"FD_TLS=files\nFD_TLS_CERT=/certs/fd.crt\nFD_TLS_KEY=/certs/fd.key\n")
		rc, calls, out := r.run(r.work, "fdwhere", procs.upgrade)
		if rc != "0" || len(healthCalls(calls)) != 0 || !regexp.MustCompile(`건강 확인: TLS 확인 건너뜀|health check: TLS check skipped`).MatchString(out) ||
			len(regexp.MustCompile(`건강 확인: |health check: `).FindAllString(out, -1)) != 1 {
			t.Fatalf("인증서를 못 꺼냈는데 「TLS 확인 건너뜀」 한 줄로 끝나지 않았다(rc=%s):\n%s\n%s", rc, strings.Join(calls, "\n"), out)
		}
		if d := cpDest(calls); d == "" || r.exists(d) {
			t.Errorf("못 꺼낸 인증서 자리(%q)를 남겼거나 꺼내려 하지 않았다", d)
		}
	})
	// 막음(사소): 「8 끝」 과 건강 확인을 갈라 낸다 - /healthz 에 닿지 못했거나 db_ok 가 true 가 아니면 덩이가 0 아닌 코드로 끝난다.
	//   한때는 닿지 못해도 안내 한 줄만 내고 0 으로 끝나, 서버가 안 뜬 업그레이드가 끝난 것으로 보였다.
	for _, tc := range []struct{ name, env, val, why string }{
		{"닿지 못한다", "FDT_CURL_FAIL", "1", `건강 확인: http://127\.0\.0\.1:7420/healthz 에 닿지 못했다\(curl 7 |health check: http://127\.0\.0\.1:7420/healthz did not answer \(curl 7 `},
		{"게시 주소를 못 읽는다", "FDT_FAIL", "port flightdeck 7420$", `건강 확인: 띄운 서버의 게시 주소\(compose port\)|health check: could not read the published address`},
		{"db_ok 가 false", "FDT_DB_OK", "false", `건강 확인: /healthz 의 db_ok · db_locale_ok 가 true 가 아니다|health check: db_ok and db_locale_ok of /healthz are not true`},
	} {
		procRun(t, "건강 확인이 서면 「8 끝」 뒤에 0 아닌 코드로 끝난다: "+tc.name, func(t *testing.T) {
			r := upgradeRig(t, shell, procs)
			r.env[tc.env] = tc.val
			rc, calls, out := r.run(r.work, "fdwhere", procs.upgrade)
			if rc == "0" || called(calls, "up -d --build") == "" || !regexp.MustCompile(`8 끝: |8 done: `).MatchString(out) {
				t.Fatalf("건강 확인이 섰는데 덩이가 0 으로 끝났거나 8 을 돌지 않았다(rc=%s):\n%s\n%s", rc, strings.Join(calls, "\n"), out)
			}
			// 갈래마다 제 사유 한 줄로 선다 - 닿지 못했는데 db_ok 갈래까지 가서 두 사유를 내지 않는다.
			if !regexp.MustCompile(tc.why).MatchString(out) || len(regexp.MustCompile(`건강 확인: |health check: `).FindAllString(out, -1)) != 1 {
				t.Fatalf("건강 확인이 사유를 대지 않았다:\n%s", out)
			}
		})
	}
	procRun(t, "올리기는 도는 서버의 토큰 · 인증 단계로 뜬다", func(t *testing.T) {
		// 중요: 서버를 내린 뒤 클라이언트 쪽 사본(~/.flightdeck/token · config.json)에서 FD_TOKEN 을 찾아 빈 값 · 옛 값으로 띄웠다.
		// 1 의 fdwhere 가 내리기 전에 도는 서버의 값을 이 셸에 읽어 둔다.
		r := upgradeRig(t, shell, procs)
		r.write(r.data("token"), "client-copy")
		rc, _, out := r.run(r.work, "fdwhere", procs.upgrade)
		// 도는 서버에 FD_AUTH 가 없다 - 셸로 넘기지 않는다(빈 값을 넘기면 선택 파일의 줄을 이긴다).
		if a := r.authOf("up -d --build"); rc != "0" || a != "TOKEN=token-of-the-running-server AUTH=<unset>" {
			t.Fatalf("8 의 up 이 도는 서버의 토큰으로 안 떴다(rc=%s): %q\n%s", rc, a, out)
		}
		if strings.Contains(out, "token-of-the-running-server") {
			t.Fatalf("fdwhere 가 토큰을 출력했다:\n%s", out)
		}
		for _, tok := range []string{"", "  "} { // 공백뿐도 빈 것이다 - 서버는 그 값으로 기동을 거절한다
			r = upgradeRig(t, shell, procs)
			r.env["FDT_FD_TOKEN"] = tok
			rc, calls, out := r.run(r.work, "fdwhere", procs.upgrade)
			if rc == "0" || len(composeCalls(calls)) != 0 || !strings.Contains(out, "FD_TOKEN") {
				t.Fatalf("도는 서버의 토큰이 %q 인데 덩이가 서지 않았다(rc=%s):\n%s\n%s", tok, rc, strings.Join(calls, "\n"), out)
			}
		}
	})
	// ★ 인증 단계는 값이 있고 선택 파일에 FD_AUTH= 줄이 없을 때만 셸로 싣는다(composeAuthCarry) - 줄이 있으면 그 줄이 정한다.
	//   셸 값은 빈 값도 선택 파일보다 먼저라, 실으면 파일에 고쳐 적은 단계를 도는 서버의 옛 값이 이긴다.
	procRun(t, "fdwhere 는 선택 파일에 FD_AUTH 줄이 없을 때만 도는 서버의 인증 단계를 싣는다", func(t *testing.T) {
		for _, tc := range []struct{ name, file, auth, say string }{
			{"줄이 없다", "", "AUTH=accounts", "export FD_AUTH=accounts"},
			{"줄이 있다", "FD_AUTH=transition\n", "AUTH=<unset>", "선택 파일이 정한다|the selection file decides"},
		} {
			r := upgradeRig(t, shell, procs)
			r.env["FDT_FD_AUTH"] = "accounts"
			if tc.file != "" {
				r.write(r.off(), updatePGSel+tc.file)
				r.write(r.on(), tc.file)
			}
			rc, _, out := r.run(r.work, "fdwhere", procs.upgrade)
			if a := r.authOf("up -d --build"); rc != "0" || a != "TOKEN=token-of-the-running-server "+tc.auth {
				t.Fatalf("%s: 8 의 up 이 받은 인증 단계 = %q(기대 %s, rc=%s)\n%s", tc.name, a, tc.auth, rc, out)
			}
			if !regexp.MustCompile(tc.say).MatchString(out) {
				t.Fatalf("%s: fdwhere 의 끝 줄이 인증 단계를 %q 로 대지 않았다:\n%s", tc.name, tc.say, out)
			}
		}
	})
	// ★ SQLite 원장도 선택 파일을 쓴다 - 「계정 단계로 옮기기」 6 의 FD_AUTH=accounts 줄(덮개 줄 없이). Postgres 인지는 덮개 줄
	//   (composeEnvPG)로 재므로 그 파일이 있어도 업그레이드는 「켜져 있다」로 서지 않는다. 준비 4 가 그 줄을 꺼 둔 파일에 잇고,
	//   7 이 켤 때 꺼 둔 파일로 바꿔 끼운다 - 계정 단계 줄을 잃지 않는다.
	procRun(t, "SQLite 원장의 선택 파일은 준비 4 가 잇고 7 이 바꿔 끼운다", func(t *testing.T) {
		r := newProcRig(t, shell, procs)
		r.write(r.on(), "FD_AUTH=accounts\nFD_TLS=proxy\nFD_TRUSTED_PROXY=192.0.2.1/32\n")
		r.write(r.data("fd.db"), "old")
		r.serverUp("oldp", r.old)
		r.env["FDT_FD_AUTH"] = "accounts"
		if rc, _, out := r.exec(r.work, r.sub(procs.prep4)+"\necho \"BLOCK_RC=$?\""); rc != "0" {
			t.Fatalf("준비 4 가 %s 로 섰다:\n%s", rc, out)
		}
		if off := r.read(r.off()); !strings.Contains(off, "COMPOSE_FILE=compose.yaml:compose.postgres.yaml\n") || !strings.HasSuffix(off, "\nFD_AUTH=accounts\nFD_TLS=proxy\nFD_TRUSTED_PROXY=192.0.2.1/32") {
			t.Fatalf("준비 4 가 선택 파일의 줄을 꺼 둔 파일에 잇지 않았다:\n%s", off)
		}
		rc, calls, out := r.run(r.work, "fdwhere", procs.upgrade)
		if rc != "0" {
			t.Fatalf("SQLite 원장의 선택 파일이 있는 업그레이드가 %s 로 섰다:\n%s\n%s", rc, strings.Join(calls, "\n"), out)
		}
		if c := called(calls, upgradeImport); !ran(c, r.work, r.off()) {
			t.Errorf("5 의 옮기기가 꺼 둔 파일로 안 돌았다: %q", c)
		}
		if on := r.read(r.on()); r.exists(r.off()) || !strings.HasPrefix(on, "COMPOSE_FILE=compose.yaml:compose.postgres.yaml\n") || !strings.HasSuffix(on, "\nFD_AUTH=accounts\nFD_TLS=proxy\nFD_TRUSTED_PROXY=192.0.2.1/32") {
			t.Fatalf("7 이 꺼 둔 파일로 바꿔 끼우지 않았다(꺼 둔 파일 남음 %v):\n%s", r.exists(r.off()), on)
		}
		if c := called(calls, "up -d --build"); !ran(c, r.work, r.on()) || r.authOf("up -d --build") != "TOKEN=token-of-the-running-server AUTH=<unset>" {
			t.Errorf("8 이 켠 선택 파일 · 그 파일의 인증 단계로 안 떴다: %q · %q", c, r.authOf("up -d --build"))
		}
	})
	// ★ 켤 파일(꺼 둔 파일)이 켠 파일의 줄을 다 담는지는 2 가 옛 서버를 내리기 **전에** 먼저 잰다(7 과 같은 offkeeps) - 7 에서야 서면
	//   옛 서버를 내리고 옮긴 뒤라, 2 앞의 신뢰 주소 재기(꺼 둔 파일로 잰다)가 켤 파일과 다른 파일을 잰 셈이 된다.
	procRun(t, "켠 선택 파일에 꺼 둔 파일에 없는 줄이 있으면 2 가 내리기 전에 선다", func(t *testing.T) {
		r := upgradeRig(t, shell, procs)
		r.write(r.on(), "FD_AUTH=accounts\nFD_EXTRA_SECRET=value-not-to-print\n")
		r.env["FDT_FD_AUTH"] = "accounts"
		rc, calls, out := r.run(r.work, "fdwhere", procs.upgrade)
		if rc == "0" || len(composeCalls(calls)) != 0 || !r.exists(filepath.Join(r.state, "up")) || !r.exists(r.off()) ||
			r.read(r.on()) != "FD_AUTH=accounts\nFD_EXTRA_SECRET=value-not-to-print" {
			t.Fatalf("켜면 줄을 잃는데 2 가 내리기 전에 서지 않았다(rc=%s):\n%s\n%s", rc, strings.Join(calls, "\n"), out)
		}
		// ★ 잃을 줄은 키 이름만 댄다 - 값(선택 파일에 적은 비밀 · 접속 정보)은 출력에 싣지 않는다.
		if !regexp.MustCompile(`(^|[^0-9])2: `).MatchString(out) || !strings.Contains(out, "FD_AUTH FD_EXTRA_SECRET") || strings.Contains(out, "value-not-to-print") ||
			!(strings.Contains(out, "켜면 그 줄을 잃는다") || strings.Contains(out, "would lose them")) {
			t.Fatalf("2 가 잃을 줄의 키와 처방을 대지 않았거나 값을 냈다:\n%s", out)
		}
		// 처방은 덧붙이기가 아니라 고쳐 적기다 — 꺼 둔 파일에 같은 키 줄이 이미 있으면 둘이 되어 마지막 줄이 이긴다.
		if !(strings.Contains(out, "고쳐 적고(같은 키 줄은 하나로)") || strings.Contains(out, "fix them in")) || !(strings.Contains(out, "같은 키 줄은 하나로") || strings.Contains(out, "one line per key")) {
			t.Fatalf("2 의 처방이 같은 키 줄을 하나로 고쳐 적으라고 하지 않는다:\n%s", out)
		}
		// 그 줄을 꺼 둔 파일에 고쳐 적고 다시 붙여 넣으면 처음부터 돌아 켠다(서버가 아직 돌아 fdwhere 가 읽는다).
		r.write(r.off(), updatePGSel+"FD_AUTH=accounts\nFD_EXTRA_SECRET=value-not-to-print\n")
		if rc, _, out := r.run(r.work, "fdwhere", procs.upgrade); rc != "0" || r.exists(r.off()) || !strings.Contains(r.read(r.on()), "COMPOSE_FILE=") {
			t.Fatalf("줄을 고쳐 적은 뒤 다시 돈 덩이가 켜지 않았다(rc=%s):\n%s", rc, out)
		}
	})
	// 5 까지 된 자리(사본 표지)에서 다시 붙여 넣으면 2 를 건너뛰므로 7 이 같은 판정(offkeeps)으로 켜기 전에 다시 잰다.
	procRun(t, "5 뒤에 켠 선택 파일에 꺼 둔 파일에 없는 줄이 생기면 7 이 켜지 않는다", func(t *testing.T) {
		r := newProcRig(t, shell, procs)
		r.write(r.off(), updatePGSel)
		r.write(r.data("fd.db"), "old")
		r.copied("old")
		r.write(r.data("fd-move.db.moved-to-postgres"), "")
		r.write(filepath.Join(r.state, "pgrows"), "")
		r.write(r.on(), "FD_AUTH=accounts\nFD_EXTRA_SECRET=value-not-to-print\n")
		rc, calls, out := r.run(r.work, newShellRepos, procs.upgrade)
		if rc == "0" || called(calls, "up -d --build") != "" || called(calls, upgradeVerify) == "" || !r.exists(r.off()) ||
			!regexp.MustCompile(`(^|[^0-9])7: `).MatchString(out) || !strings.Contains(out, "FD_AUTH FD_EXTRA_SECRET") || strings.Contains(out, "value-not-to-print") {
			t.Fatalf("켜면 줄을 잃는데 7 이 켰거나 사유를 대지 않았다(rc=%s):\n%s\n%s", rc, strings.Join(calls, "\n"), out)
		}
		r.write(r.off(), updatePGSel+"FD_AUTH=accounts\nFD_EXTRA_SECRET=value-not-to-print\n")
		if rc, _, out := r.run(r.work, newShellRepos, procs.upgrade); rc != "0" || r.exists(r.off()) || !strings.Contains(r.read(r.on()), "COMPOSE_FILE=") {
			t.Fatalf("줄을 고쳐 적은 뒤 다시 돈 덩이가 켜지 않았다(rc=%s):\n%s", rc, out)
		}
	})
	// ★ 이 판은 고정 이름 망(<배포 이름>-net)에 붙어 옛 판(판 디렉토리의 기본 망)과 게이트웨이가 다르다. 도는 옛 서버가 FD_TLS=proxy 로
	//   제 망 게이트웨이를 그 주소 하나짜리 항목으로 신뢰하면 2 가 내리기 **전에** 이 판의 망 게이트웨이(꺼 둔 파일로 띄운 flightdeck
	//   일회 컨테이너의 경로 표)를 꺼 둔 파일의 신뢰 주소와 맞대고, 밖이면 아무것도 안 바꾸고 고칠 값을 대며 선다. 망이 없으면 같은
	//   자리에서 compose 가 서고 아무것도 안 바뀐다. 켠 파일 · 꺼 둔 파일을 똑같이 고쳐야 이어 가고(한쪽만 고치면 offkeeps 가 선다),
	//   7 이 켠 파일이 그 값을 지닌다. 한때 2 는 망도 신뢰 주소도 재지 않고 내려, 8 이 띄운 서버가 프록시의 모든 요청을 403 으로 냈다.
	procRun(t, "2 는 내리기 전에 이 판의 망과 신뢰 주소를 잰다", func(t *testing.T) {
		const was, next, other = "192.0.2.1", "198.51.100.1", "203.0.113.7"
		r := upgradeRig(t, shell, procs)
		route := filepath.Join(t.TempDir(), "route")
		r.write(route, routeTable(netip.MustParseAddr(next)))
		r.env["FDT_PROC_NET_ROUTE"], r.env["FDT_GATEWAY"] = route, was
		trust := func(gw string) string { return "FD_TLS=proxy\nFD_TRUSTED_PROXY=" + gw + "/32," + other + "/32\n" }
		r.write(filepath.Join(r.state, "running.env"), trust(was))
		r.write(r.on(), trust(was))
		r.write(r.off(), updatePGSel+trust(was))
		up := filepath.Join(r.state, "up")
		stoppedAt2 := func(what, rc string, calls []string, out string) {
			t.Helper()
			if rc == "0" || called(calls, "-p oldp down") != "" || !r.exists(up) || len(sqliteCalls(calls)) != 0 || !regexp.MustCompile(`(^|[^0-9])2: `).MatchString(out) {
				t.Fatalf("%s: 2 가 옛 서버를 내리기 전에 서지 않았다(rc=%s):\n%s\n%s", what, rc, strings.Join(calls, "\n"), out)
			}
		}
		r.env["FDT_NO_NET"] = "1"
		rc, calls, out := r.run(r.work, "fdwhere", procs.upgrade)
		stoppedAt2("망이 없다", rc, calls, out)
		if !strings.Contains(out, "network flightdeck-net declared as external, but could not be found") {
			t.Fatalf("망이 없는데 compose 의 사유가 안 나왔다:\n%s", out)
		}
		delete(r.env, "FDT_NO_NET")
		rc, calls, out = r.run(r.work, "fdwhere", procs.upgrade)
		stoppedAt2("신뢰 주소 밖", rc, calls, out)
		if c := called(calls, deployDiffArgs+" --proxy-peer"); !ran(c, r.work, r.off()) || !strings.Contains(out, "(proxy-peer)") ||
			!strings.Contains(out, "옛 게이트웨이 항목만 "+next+"/32 로 바꾸고") {
			t.Fatalf("2 가 꺼 둔 파일로 이 판의 망 게이트웨이를 맞대 고칠 값을 대지 않았다(%q):\n%s\n%s", c, strings.Join(calls, "\n"), out)
		}
		if strings.Contains(out, was) || strings.Contains(out, other) || strings.Contains(out, "token-of-the-running-server") {
			t.Fatalf("2 가 잰 게이트웨이 말고 입력의 값(도는 신뢰 주소 · 다른 항목 · 서버 토큰)을 냈다:\n%s", out)
		}
		r.write(r.off(), updatePGSel+trust(next))
		rc, calls, out = r.run(r.work, "fdwhere", procs.upgrade)
		stoppedAt2("꺼 둔 파일만 고쳤다", rc, calls, out)
		if !strings.Contains(out, "FD_TRUSTED_PROXY") || called(calls, deployDiffArgs+" --proxy-peer") != "" {
			t.Fatalf("한쪽만 고쳤는데 2 가 켜면 잃을 줄(FD_TRUSTED_PROXY)로 맞대기 전에 서지 않았다:\n%s\n%s", strings.Join(calls, "\n"), out)
		}
		r.write(r.on(), trust(next))
		rc, calls, out = r.run(r.work, "fdwhere", procs.upgrade)
		if rc != "0" || !ran(called(calls, "-p oldp down"), r.old, r.on()) || !strings.Contains(r.read(r.on()), "FD_TRUSTED_PROXY="+next+"/32,"+other+"/32") {
			t.Fatalf("두 파일을 똑같이 고쳤는데 덩이가 끝까지 돌지 않았거나 켠 파일이 그 값을 잃었다(rc=%s):\n%s\n%s", rc, strings.Join(calls, "\n"), out)
		}
		if d, dd := calledAt(calls, "-p oldp down"), calledAt(calls, deployDiffArgs+" --proxy-peer"); dd < 0 || dd > d {
			t.Fatalf("2 의 맞대기(%d)가 내리기(%d) 전에 돌지 않았다:\n%s", dd, d, strings.Join(calls, "\n"))
		}
	})
	procRun(t, "옛 서버를 못 내리면 아무것도 안 옮긴다", func(t *testing.T) {
		r := upgradeRig(t, shell, procs)
		r.env["FDT_FAIL"] = "-p oldp down$"
		rc, calls, out := r.run(r.work, "fdwhere", procs.upgrade)
		if rc == "0" || called(calls, "build") != "" || strings.Contains(strings.Join(calls, "\n"), "import-sqlite") || len(sqliteCalls(calls)) != 0 {
			t.Fatalf("내리기가 섰는데 덩이가 이어 갔다(rc=%s):\n%s\n%s", rc, strings.Join(calls, "\n"), out)
		}
		if !r.exists(r.off()) || r.exists(r.on()) || r.exists(r.data("fd.db.moved-to-postgres")) || r.exists(r.data("fd-move.db")) {
			t.Fatal("내리기가 섰는데 선택 파일 · 표지 · 사본이 바뀌었다")
		}
	})
	// ★ 3 은 사본이 이미 있으면 다시 뜨지 않는다 - sqlite-last 로 사본만 올린 뒤 다시 붙여 넣은 덩이가 올린 사본을 옛 판의 원본으로
	//   덮으면 5 의 예행이 다시 「판이 낮다」로 선다. 다만 원본(fd.db · fd.db-wal)이 사본을 뜬 때의 지문(크기 · sha256, 사본 옆
	//   fd-move.db.source)과 다르면(사본을 뜬 뒤 옛 서버가 원본에 썼다) 그 쓰기를 잃지 않게 짓기 전에 선다. 수정 시각으로 재던 때는
	//   같은 초 안의 쓰기 · 시각을 되돌린 복원을 놓치고, 내용이 같은 touch 에 섰다.
	procRun(t, "사본이 이미 있으면 3 이 다시 뜨지 않는다", func(t *testing.T) {
		r := upgradeRig(t, shell, procs)
		r.copied("raised")
		r.setMtime(r.data("fd.db"), time.Hour) // 시각만 바뀐 원본(내용 같음)은 쓰기가 아니다
		rc, calls, out := r.run(r.work, "fdwhere", procs.upgrade)
		if rc != "0" || len(sqliteCalls(calls)) != 0 || r.read(r.data("fd-move.db")) != "raised" || called(calls, upgradeImport) == "" || !r.exists(r.data("fd.db.moved-to-postgres")) {
			t.Fatalf("사본이 있는 자리에서 3 이 다시 떴거나 사본을 덮었거나 그 사본을 옮기지 않았다(rc=%s · sqlite3 %q):\n%s\n%s", rc, sqliteCalls(calls), strings.Join(calls, "\n"), out)
		}
	})
	for _, tc := range []struct{ name, file, body string }{
		{"원본에 한 건 썼다", "fd.db", "old+1"},
		{"원본의 WAL 에 한 건 썼다", "fd.db-wal", "written"},
		{"크기가 같은 쓰기", "fd.db", "new"},
	} {
		procRun(t, "사본을 뜬 뒤 "+tc.name+" - 3 이 짓기 전에 선다", func(t *testing.T) {
			r := upgradeRig(t, shell, procs)
			r.copied("stale")
			r.write(r.data(tc.file), tc.body)
			r.setMtime(r.data(tc.file), -24*time.Hour) // 시각은 사본보다 옛것이다 - 지문으로만 잡힌다
			rc, calls, out := r.run(r.work, "fdwhere", procs.upgrade)
			if rc == "0" || called(calls, "build") != "" || strings.Contains(strings.Join(calls, "\n"), "import-sqlite") || len(sqliteCalls(calls)) != 0 {
				t.Fatalf("원본이 사본의 지문과 다른데 3 이 이어 갔거나 사본을 다시 떴다(rc=%s):\n%s\n%s", rc, strings.Join(calls, "\n"), out)
			}
			if r.read(r.data("fd-move.db")) != "stale" || !strings.Contains(out, r.data("fd-move.db.source")) || !strings.Contains(out, "fd-move.db*") {
				t.Fatalf("3 이 사본을 건드렸거나 지문 파일 · 옮길 사본 파일을 대지 않았다:\n%s", out)
			}
		})
	}
	procRun(t, "사본 옆에 지문이 없으면 3 이 짓기 전에 선다", func(t *testing.T) {
		r := upgradeRig(t, shell, procs)
		r.write(r.data("fd-move.db"), "unknown-age")
		rc, calls, out := r.run(r.work, "fdwhere", procs.upgrade)
		if rc == "0" || called(calls, "build") != "" || len(sqliteCalls(calls)) != 0 || r.read(r.data("fd-move.db")) != "unknown-age" {
			t.Fatalf("때를 모르는 사본에서 3 이 이어 갔다(rc=%s):\n%s\n%s", rc, strings.Join(calls, "\n"), out)
		}
	})
	// 원장이 WAL 을 쓰면 읽고 쓰는 sqlite3 는 닫으며 체크포인트해 원본 파일을 바꾼다 - 3 은 읽기 전용으로 열어 원본(fd.db · fd.db-wal)을
	// 바꾸지 않는다. 바꾸면 3 의 앞뒤 지문이 달라 3 이 선다(-readonly 를 빼면 이 시험이 빨갛다).
	procRun(t, "WAL 원장: 3 이 뜬 사본은 WAL 의 쓰기를 담고 원본은 그대로며 6 이 원장 자리에 표지를 남긴다", func(t *testing.T) {
		r := upgradeRig(t, shell, procs)
		r.write(r.data("fd.db-wal"), "+wal")
		rc, calls, out := r.run(r.work, "fdwhere", procs.upgrade)
		if rc != "0" || r.read(r.data("fd-move.db")) != "old+wal" || !r.exists(r.data("fd.db.moved-to-postgres")) {
			t.Fatalf("WAL 원장의 업그레이드가 섰거나 사본이 WAL 의 쓰기를 잃었다(rc=%s · 사본 %q):\n%s\n%s", rc, r.read(r.data("fd-move.db")), strings.Join(calls, "\n"), out)
		}
		if r.read(r.data("fd.db")) != "old" || !r.exists(r.data("fd.db-wal")) || r.read(r.data("fd.db-wal")) != "+wal" {
			t.Fatal("3 이 원본(fd.db · fd.db-wal)을 바꿨다 - 읽기 전용으로 떠야 한다")
		}
	})
	// 중요: 지문이 사본보다 늦었다 - 사본을 뜬 **뒤에** 한 번만 재서, 뜨는 동안의 쓰기가 사본에는 없고 지문에는 있었다(6 이 같다고
	//   보고 표지를 남겼다). 3 은 뜨기 앞뒤로 지문을 재 다르면 사본을 버리고 선다.
	procRun(t, "3 이 뜨는 동안 원본이 바뀌면 사본을 버리고 짓기 전에 선다", func(t *testing.T) {
		r := upgradeRig(t, shell, procs)
		r.env["FDT_SQLITE_RACE"] = "1"
		rc, calls, out := r.run(r.work, "fdwhere", procs.upgrade)
		if rc == "0" || called(calls, "build") != "" || len(sqliteCalls(calls)) != 1 {
			t.Fatalf("뜨는 동안 원본이 바뀌었는데 3 이 이어 갔다(rc=%s):\n%s\n%s", rc, strings.Join(calls, "\n"), out)
		}
		for _, f := range []string{"fd-move.db", "fd-move.db.source", "fd-move.db.part", "fd-move.db.source.part"} {
			if r.exists(r.data(f)) {
				t.Errorf("뜨는 동안 원본이 바뀌었는데 %s 가 남았다", f)
			}
		}
		if !regexp.MustCompile(`3: 사본을 뜨는 동안|3: the fingerprint of the original \(fd.db, fd.db-wal\) changed while`).MatchString(out) {
			t.Fatalf("3 이 사유를 대지 않았다:\n%s", out)
		}
		// 쓴 것을 멈추고 다시 붙여 넣으면 새로 뜬다.
		delete(r.env, "FDT_SQLITE_RACE")
		if rc, calls, out := r.run(r.work, newShellRepos+"; p=oldp w='"+r.old+"'", procs.upgrade); rc != "0" || len(sqliteCalls(calls)) != 1 || r.read(r.data("fd-move.db")) != r.read(r.data("fd.db")) {
			t.Fatalf("다시 붙여 넣은 덩이가 새로 뜨지 않았다(rc=%s):\n%s\n%s", rc, strings.Join(calls, "\n"), out)
		}
	})
	// 3 의 첫 줄은 서버 컨테이너가 없는지 다시 본다 - 2 와 같은 함수(srvgone)다. 2 가 본 뒤 다른 프로젝트의 서버 컨테이너가 생겼으면
	// 3 이 지문을 재고 사본을 뜨기 전에 선다.
	procRun(t, "3 의 첫 줄이 서버 컨테이너가 없는지 다시 본다", func(t *testing.T) {
		r := upgradeRig(t, shell, procs)
		r.env["FDT_NAMES_LATER"] = "flightdeck"
		rc, calls, out := r.run(r.work, "fdwhere", procs.upgrade)
		if rc == "0" || len(sqliteCalls(calls)) != 0 || called(calls, "build") != "" || r.exists(r.data("fd-move.db")) {
			t.Fatalf("2 뒤에 서버 컨테이너가 생겼는데 3 이 떴다(rc=%s):\n%s\n%s", rc, strings.Join(calls, "\n"), out)
		}
		if !regexp.MustCompile(`2 끝: |2 done: `).MatchString(out) || !regexp.MustCompile(`(^|[^0-9])3: (서버 컨테이너|the server container)`).MatchString(out) {
			t.Fatalf("2 를 지나 3 의 첫 줄에서 서지 않았다:\n%s", out)
		}
	})
	procRun(t, "원장이 없으면 3 이 짓기 전에 선다", func(t *testing.T) {
		r := upgradeRig(t, shell, procs)
		_ = os.Remove(r.data("fd.db"))
		rc, calls, out := r.run(r.work, "fdwhere", procs.upgrade)
		if rc == "0" || called(calls, "build") != "" || len(sqliteCalls(calls)) != 0 || r.exists(r.data("fd-move.db")) {
			t.Fatalf("원장이 없는데 3 이 이어 갔다(rc=%s):\n%s\n%s", rc, strings.Join(calls, "\n"), out)
		}
	})
	procRun(t, "3 의 sqlite3 가 서면 반쯤 쓴 사본을 남기지 않고, 다시 붙여 넣으면 새로 뜬다", func(t *testing.T) {
		r := upgradeRig(t, shell, procs)
		r.env["FDT_SQLITE_FAIL"] = "1"
		r.write(r.data("fd-move.db.part"), "half")
		rc, calls, out := r.run(r.work, "fdwhere", procs.upgrade)
		if rc == "0" || called(calls, "build") != "" || r.exists(r.data("fd-move.db")) {
			t.Fatalf("sqlite3 가 섰는데 3 이 이어 갔거나 사본 이름이 생겼다(rc=%s):\n%s\n%s", rc, strings.Join(calls, "\n"), out)
		}
		delete(r.env, "FDT_SQLITE_FAIL")
		rc, calls, out = r.run(r.work, newShellRepos+"; p=oldp w='"+r.old+"'", procs.upgrade)
		if rc != "0" || len(sqliteCalls(calls)) != 1 || r.read(r.data("fd-move.db")) != "old" || r.exists(r.data("fd-move.db.part")) {
			t.Fatalf("다시 붙여 넣은 덩이가 남은 .part 를 치우고 사본을 새로 뜨지 않았다(rc=%s):\n%s\n%s", rc, strings.Join(calls, "\n"), out)
		}
	})
	// 읽기 전용 원본의 VACUUM INTO 는 sqlite3 3.28.0 부터다 - 낮은 판은 옛 서버를 내린 뒤 3 에서 선다. 덩이는 2 앞에서 판을 재고 선다.
	for _, v := range []struct {
		version string
		ok      bool
	}{{"3.27.2", false}, {"3.9.0", false}, {"2.8.17", false}, {"3.28.0", true}, {"3.100.1", true}} {
		procRun(t, "sqlite3 "+v.version, func(t *testing.T) {
			r := upgradeRig(t, shell, procs)
			r.env["FDT_SQLITE_VERSION"] = v.version
			rc, calls, out := r.run(r.work, "fdwhere", procs.upgrade)
			if v.ok {
				if rc != "0" || len(sqliteCalls(calls)) != 1 {
					t.Fatalf("sqlite3 %s 에서 업그레이드가 섰다(rc=%s):\n%s\n%s", v.version, rc, strings.Join(calls, "\n"), out)
				}
				return
			}
			if rc == "0" || len(composeCalls(calls)) != 0 || len(sqliteCalls(calls)) != 0 || !strings.Contains(out, "3.28.0") {
				t.Fatalf("sqlite3 %s 인데 덩이가 2 전에 3.28.0 을 대며 서지 않았다(rc=%s):\n%s\n%s", v.version, rc, strings.Join(calls, "\n"), out)
			}
			if !r.exists(filepath.Join(r.state, "up")) || r.exists(r.data("fd-move.db")) {
				t.Fatal("sqlite3 판이 낮아 섰는데 옛 서버가 내려갔거나 사본이 생겼다")
			}
		})
	}
	// 지문은 없는 fd.db-wal 과 0 바이트 fd.db-wal 을 같은 상태로 본다 - 쓸 수 있는 디렉토리의 읽기 전용 연결은 빈 WAL 을 남긴다(쓴 것이
	// 없다). 커밋이 든 WAL(크기 · 해시가 다르다)은 여전히 다르다.
	procRun(t, "3 의 읽기 전용 연결이 빈 WAL 을 남겨도 사본을 확정한다", func(t *testing.T) {
		r := upgradeRig(t, shell, procs)
		r.env["FDT_SQLITE_WAL_LEFT"] = "empty"
		rc, calls, out := r.run(r.work, "fdwhere", procs.upgrade)
		if rc != "0" || r.read(r.data("fd-move.db")) != "old" || !r.exists(r.data("fd.db.moved-to-postgres")) {
			t.Fatalf("빈 WAL 을 쓰기로 보고 섰다(rc=%s):\n%s\n%s", rc, strings.Join(calls, "\n"), out)
		}
		if raw, err := os.ReadFile(r.data("fd.db-wal")); err != nil || len(raw) != 0 {
			t.Fatalf("대역이 빈 WAL 을 남기지 않았다(%q, %v) - 시험이 그 경우를 재지 않았다", raw, err)
		}
	})
	procRun(t, "3 이 뜨는 동안 WAL 에 커밋이 들면 사본을 버리고 선다", func(t *testing.T) {
		r := upgradeRig(t, shell, procs)
		r.env["FDT_SQLITE_WAL_LEFT"] = "commit"
		rc, calls, out := r.run(r.work, "fdwhere", procs.upgrade)
		if rc == "0" || called(calls, "build") != "" || r.exists(r.data("fd-move.db")) || !regexp.MustCompile(`3: 사본을 뜨는 동안|3: the fingerprint of the original \(fd.db, fd.db-wal\) changed while`).MatchString(out) {
			t.Fatalf("뜨는 동안 WAL 에 커밋이 들었는데 3 이 이어 갔다(rc=%s):\n%s\n%s", rc, strings.Join(calls, "\n"), out)
		}
	})
	procRun(t, "sqlite3 가 없으면 2 전에 서고, 사본이 있으면 sqlite3 없이 간다", func(t *testing.T) {
		r := upgradeRig(t, shell, procs)
		r.withoutSQLite()
		rc, calls, out := r.run(r.work, "fdwhere", procs.upgrade)
		if rc == "0" || len(composeCalls(calls)) != 0 || !strings.Contains(out, "sqlite3") {
			t.Fatalf("sqlite3 가 없는데 덩이가 2 전에 서지 않았다(rc=%s):\n%s\n%s", rc, strings.Join(calls, "\n"), out)
		}
		if !r.exists(filepath.Join(r.state, "up")) || !r.exists(r.off()) || r.exists(r.data("fd-move.db")) {
			t.Fatal("sqlite3 가 없어 섰는데 옛 서버가 내려갔거나 선택 파일 · 사본이 바뀌었다")
		}
		r.copied("old")
		if rc, calls, out := r.run(r.work, "fdwhere", procs.upgrade); rc != "0" || called(calls, upgradeImport) == "" {
			t.Fatalf("사본이 있는데 sqlite3 가 없다고 섰다(rc=%s):\n%s\n%s", rc, strings.Join(calls, "\n"), out)
		}
	})
	// 옛 판의 덩이는 사본 없이 원본을 옮기고 원본 옆(원장 자리)에 표지를 남긴다. 그 자리(원장 자리 표지는 있고 사본 표지는 없다)를
	// 이 판의 덩이가 이으면 원본이 없는 사본을 뜨거나 원본을 다시 옮기려 든다 - 2 전에 서서 처방을 댄다.
	procRun(t, "옛 판의 덩이로 옮기다 섰으면 이 판의 덩이로 잇지 않는다", func(t *testing.T) {
		r := upgradeRig(t, shell, procs)
		r.write(r.data("fd.db.moved-to-postgres"), "")
		rc, calls, out := r.run(r.work, "fdwhere", procs.upgrade)
		if rc == "0" || len(composeCalls(calls)) != 0 || len(sqliteCalls(calls)) != 0 {
			t.Fatalf("옛 판의 덩이로 옮기다 선 자리에서 이 판의 덩이가 이어 갔다(rc=%s):\n%s\n%s", rc, strings.Join(calls, "\n"), out)
		}
		if !strings.Contains(out, "옛 판의 덩이로 옮기다 섰으면") && !strings.Contains(out, "A move that stopped with the block of the old version") {
			t.Fatalf("덩이가 처방(「옛 판의 덩이로 옮기다 섰으면」)을 대지 않았다:\n%s", out)
		}
	})
	procRun(t, "계정 검사가 서면 선택 파일을 켜지 않고, 다시 돌면 6 부터 잇는다", func(t *testing.T) {
		r := upgradeRig(t, shell, procs)
		r.env["FDT_WAIT"] = "1"
		rc, calls, out := r.run(r.work, "fdwhere", procs.upgrade)
		if v, d := calledAll(calls, upgradeVerify), calledAt(calls, "up -d --build db-roles"); rc == "0" || len(v) != 1 || d < 0 || v[0] > d {
			t.Fatalf("db-roles 가 섰는데 덩이가 7 의 맞대기로 갔다(rc=%s · 맞대기 %v · db-roles %d):\n%s\n%s", rc, v, d, strings.Join(calls, "\n"), out)
		}
		if !r.exists(r.off()) || r.exists(r.on()) || !r.exists(r.data("fd.db.moved-to-postgres")) || !r.exists(r.data("fd-move.db.moved-to-postgres")) {
			t.Fatal("db-roles 가 섰는데 선택 파일이 켜졌거나 표지가 없다")
		}
		// 새 셸: 1 이 낸 저장소 마운트 줄만 다시 준다(서버가 내려가 fdwhere 는 못 읽는다).
		r.env["FDT_WAIT"] = "0"
		rc, calls, out = r.run(r.work, newShellRepos, procs.upgrade)
		if rc != "0" {
			t.Fatalf("다시 돈 덩이가 %s 로 섰다:\n%s", rc, out)
		}
		joined := strings.Join(calls, "\n")
		if strings.Contains(joined, " down") || strings.Contains(joined, "import-sqlite") || len(sqliteCalls(calls)) != 0 || called(calls, upgradeVerify) == "" {
			t.Fatalf("다시 돈 덩이가 2-5 를 건너뛰고 6 부터 돌지 않았다:\n%s", joined)
		}
		if !r.exists(r.on()) || r.exists(r.off()) {
			t.Fatal("다시 돈 덩이가 선택 파일을 켜지 않았다")
		}
	})
	// 사본 표지가 남은 자리(5 까지 됐다)에서 6 의 대조가 서는 갈래: 사본과 Postgres 원장이 이관 판에서 안 맞거나 못 쟀다. 6 은 계정을
	// 바꾸기 전에 두 원장을 맞대고 처방을 대며 선다 - 원장 자리에 표지도 남기지 않는다(대조가 맞기 전에 표지를 남기면 db-roles 앞의
	// migrate 가 원장 관문을 지나 Postgres 원장을 올리고, 원본은 옛 판이 못 연다). 그 맞대기가 판이 섞인 두 원장을 실제로 거절하는지는
	// TestUpgradeStep6RefusesMixedVersions 가 6 의 그 명령을 진짜 원장에 돌려 잰다 - 여기서는 대역 docker 로 그 거절 뒤 덩이의 갈래만 본다.
	procRun(t, "사본 표지가 있고 두 원장이 이관 판에서 맞지 않으면 6 이 계정 · 원장 자리 표지를 바꾸기 전에 선다", func(t *testing.T) {
		r := upgradeRig(t, shell, procs)
		r.copied("old")
		r.write(r.data("fd-move.db.moved-to-postgres"), "")
		r.env["FDT_FAIL"] = "verify --from /data/fd-move.db$"
		rc, calls, out := r.run(r.work, newShellRepos, procs.upgrade)
		joined := strings.Join(calls, "\n")
		if rc == "0" || strings.Contains(joined, "db-roles") || len(calledAll(calls, upgradeVerify)) != 1 {
			t.Fatalf("판이 안 맞는 두 원장에서 6 이 db-roles · 7 의 맞대기로 갔다(rc=%s):\n%s\n%s", rc, joined, out)
		}
		if !strings.Contains(out, "켜기 전에 섰을 때") && !strings.Contains(out, "Stopped before switching on") {
			t.Fatalf("6 이 서면서 처방(「켜기 전에 섰을 때」)을 대지 않았다:\n%s", out)
		}
		if !r.exists(r.off()) || r.exists(r.on()) || r.exists(r.data("fd.db.moved-to-postgres")) || !r.exists(r.data("fd-move.db.moved-to-postgres")) {
			t.Fatalf("6 의 대조가 섰는데 선택 파일이 켜졌거나 원장 자리에 표지가 생겼거나 사본 표지가 없어졌다(원장 자리 표지 %v)", r.exists(r.data("fd.db.moved-to-postgres")))
		}
	})
	// ★ 막음: 사본을 뜬 뒤 옛 서버가 원본에 한 건 썼으면(수정 시각은 사본보다 옛것이어도) 6 이 원장 자리에 표지를 남기지 않는다 -
	//   표지를 남기면 db-roles 앞의 migrate 가 원장 관문을 지나고, Postgres 원장은 그 한 건을 모른 채 서버가 뜬다.
	for _, file := range []string{"fd.db", "fd.db-wal"} {
		procRun(t, "6 에서 원본("+file+")이 사본을 뜬 때의 지문과 다르면 원장 자리에 표지를 남기지 않고 선다", func(t *testing.T) {
			r := upgradeRig(t, shell, procs)
			r.copied("old")
			r.write(r.data("fd-move.db.moved-to-postgres"), "")
			r.write(r.data(file), "old+1")
			r.setMtime(r.data(file), -24*time.Hour)
			rc, calls, out := r.run(r.work, newShellRepos, procs.upgrade)
			if rc == "0" || strings.Contains(strings.Join(calls, "\n"), "db-roles") || r.exists(r.data("fd.db.moved-to-postgres")) || r.exists(r.on()) {
				t.Fatalf("사본 뒤에 원본이 쓰였는데 6 이 원장 자리에 표지를 남겼거나 db-roles · 켜기로 갔다(rc=%s):\n%s\n%s", rc, strings.Join(calls, "\n"), out)
			}
			if called(calls, upgradeVerify) == "" || !strings.Contains(out, r.data("fd-move.db.source")) {
				t.Fatalf("6 이 맞대기 뒤에 원본의 지문을 재지 않았거나 지문 파일을 대지 않았다:\n%s", out)
			}
		})
	}
	procRun(t, "옛 자리의 선택 파일이 남았으면 compose 를 안 부른다", func(t *testing.T) {
		r := upgradeRig(t, shell, procs)
		r.write(r.data("compose.env"), "COMPOSE_FILE=compose.yaml:compose.postgres.yaml\n")
		rc, calls, out := r.run(r.work, "fdwhere", procs.upgrade)
		if rc == "0" || len(composeCalls(calls)) != 0 || !strings.Contains(out, "~/.flightdeck/compose.env") {
			t.Fatalf("옛 자리 관문이 안 섰다(rc=%s):\n%s\n%s", rc, strings.Join(calls, "\n"), out)
		}
	})
	// 어느 원장(볼륨 · DB)인지는 선택 파일에만 있다 - 셸이 주면(빈 값도) 새 셸에서 빠져 다른 볼륨을 고를 수 있어 관문이 선다.
	for _, kv := range [][2]string{{"FD_PG_INSTANCE", "other"}, {"FD_PG_DATABASE", ""}} {
		procRun(t, "셸이 "+kv[0]+" 를 주면 compose 를 안 부른다", func(t *testing.T) {
			r := upgradeRig(t, shell, procs)
			r.env[kv[0]] = kv[1]
			rc, calls, out := r.run(r.work, "fdwhere", procs.upgrade)
			if rc == "0" || len(composeCalls(calls)) != 0 || !strings.Contains(out, "unset FD_PG_INSTANCE FD_PG_DATABASE") {
				t.Fatalf("셸의 %s=%q 에 관문이 안 섰다(rc=%s):\n%s\n%s", kv[0], kv[1], rc, strings.Join(calls, "\n"), out)
			}
			if !r.exists(r.off()) || r.exists(r.data("fd.db.moved-to-postgres")) {
				t.Fatal("관문이 섰는데 선택 파일 · 표지가 바뀌었다")
			}
		})
	}
	procRun(t, "표지 없이 선택 파일이 켜져 있으면 시작하지 않는다", func(t *testing.T) {
		r := upgradeRig(t, shell, procs)
		if err := os.Rename(r.off(), r.on()); err != nil {
			t.Fatal(err)
		}
		rc, calls, _ := r.run(r.work, "fdwhere", procs.upgrade)
		if rc == "0" || len(composeCalls(calls)) != 0 {
			t.Fatalf("켜진 선택 파일 · 표지 없음에서 덩이가 compose 를 불렀다(rc=%s):\n%s", rc, strings.Join(calls, "\n"))
		}
	})
	procRun(t, "켠 뒤 새 셸에서 이으면 띄우기 전에 선택 파일의 원장을 다시 맞댄다", func(t *testing.T) {
		r := switchedOnRig(t, shell, procs)
		rc, calls, out := r.run(r.work, newShellRepos, procs.upgrade)
		if rc != "0" {
			t.Fatalf("켠 뒤 이은 덩이가 %s 로 섰다:\n%s", rc, out)
		}
		v, u := calledAt(calls, upgradeVerify), calledAt(calls, "up -d --build")
		if v < 0 || u < 0 || v > u || !ran(composeCalls(calls)[v], r.work, r.on()) {
			t.Fatalf("켠 뒤 이은 덩이가 켠 선택 파일로 맞댄 뒤에 띄우지 않았다:\n%s", strings.Join(calls, "\n"))
		}
		joined := strings.Join(calls, "\n")
		if strings.Contains(joined, " down") || strings.Contains(joined, "import-sqlite") || strings.Contains(joined, "db-roles") || len(sqliteCalls(calls)) != 0 {
			t.Fatalf("켠 뒤 이은 덩이가 2-6 을 다시 돌았다:\n%s", joined)
		}
	})
	procRun(t, "켠 뒤 맞대기가 서면 띄우지 않는다", func(t *testing.T) {
		r := switchedOnRig(t, shell, procs)
		r.env["FDT_FAIL"] = "verify --from /data/fd-move.db$"
		rc, calls, _ := r.run(r.work, newShellRepos, procs.upgrade)
		if rc == "0" || called(calls, "up -d --build") != "" {
			t.Fatalf("맞대기가 섰는데 덩이가 띄웠다(rc=%s):\n%s", rc, strings.Join(calls, "\n"))
		}
	})
	// ★ 서버 컨테이너가 **있다**는 것만으로 7 의 맞대기를 건너뛰지 않는다. `ps -aq` 는 만들기만 하고 못 돈 컨테이너도 낸다 - 8 의 up
	//   이 db · migrate 에서 서면 서버 컨테이너는 created 로 남고, 원장에 쓴 적이 없다.
	procRun(t, "8 의 up 이 만들기만 하고 섰으면 다시 돌 때 맞댄 뒤에 띄운다", func(t *testing.T) {
		r := switchedOnRig(t, shell, procs)
		r.env["FDT_UP_CREATE_ONLY"] = "1"
		if rc, calls, out := r.run(r.work, newShellRepos, procs.upgrade); rc == "0" || called(calls, upgradeVerify) == "" {
			t.Fatalf("만들기만 한 up 에서 덩이가 0 으로 끝났거나 맞대지 않았다(rc=%s):\n%s\n%s", rc, strings.Join(calls, "\n"), out)
		}
		if !r.exists(filepath.Join(r.state, "created")) || r.exists(filepath.Join(r.state, "started")) {
			t.Fatal("대역이 만들기만 한 서버 컨테이너를 남기지 않았다 - 시험이 그 자리를 못 잰다")
		}
		delete(r.env, "FDT_UP_CREATE_ONLY")
		rc, calls, out := r.run(r.work, newShellRepos, procs.upgrade)
		v, u := calledAt(calls, upgradeVerify), calledAt(calls, "up -d --build")
		if rc != "0" || v < 0 || u < 0 || v > u {
			t.Fatalf("만들기만 한 서버 컨테이너가 있는 자리에서 다시 돈 덩이가 맞댄 뒤에 띄우지 않았다(rc=%s):\n%s\n%s", rc, strings.Join(calls, "\n"), out)
		}
	})
	served := func(r *procRig, hash string) {
		for _, n := range []string{"created", "started"} {
			r.write(filepath.Join(r.state, n), "")
		}
		r.write(filepath.Join(r.state, "hash"), hash+"\n")
	}
	procRun(t, "새 셸에서 서버 토큰 없이 이으면 fdc 가 렌더 · 기동 전에 선다", func(t *testing.T) {
		// 막음: 서버를 내린 뒤 새 셸에서 FD_TOKEN · FD_AUTH 없이 8 의 fdc up 을 하면 서버가 공용 토큰 없이(무인증으로) 떴다.
		for _, tok := range []string{"", "export FD_TOKEN='  '"} {
			r := switchedOnRig(t, shell, procs)
			served(r, "h1")
			rc, calls, out := r.run(r.work, "export FD_REPOS='/repos/one' FD_REPOS2='/repos/two' FD_REPOS3='' FD_REPOS4=''; "+tok, procs.upgrade)
			if rc == "0" || called(calls, "up -d --build") != "" || called(calls, "config --hash flightdeck") != "" || !strings.Contains(out, "read -rs FD_TOKEN") {
				t.Fatalf("토큰 %q 로 덩이가 렌더 · 기동했거나 무엇을 줄지 안 댔다(rc=%s):\n%s\n%s", tok, rc, strings.Join(calls, "\n"), out)
			}
		}
		r := switchedOnRig(t, shell, procs)
		served(r, "h1")
		r.env["FDT_FD_AUTH"] = "accounts"
		rc, calls, out := r.run(r.work, "export FD_REPOS='/repos/one' FD_REPOS2='/repos/two' FD_REPOS3='' FD_REPOS4=''; export FD_AUTH=accounts", procs.upgrade)
		if rc != "0" || called(calls, "up -d --build") == "" {
			t.Fatalf("계정 단계(FD_AUTH=accounts)는 공용 토큰 없이도 떠야 한다(rc=%s):\n%s\n%s", rc, strings.Join(calls, "\n"), out)
		}
		// ★ 계정 단계가 선택 파일의 줄에만 있어도(fdwhere 가 셸로 넘기지 않았다) fdc 는 compose 가 읽는 차례대로 그 줄을 읽어 지난다.
		r = switchedOnRig(t, shell, procs)
		served(r, "h1")
		r.write(r.on(), updatePGSel+"FD_AUTH=accounts\n")
		r.env["FDT_FD_AUTH"] = "accounts"
		rc, calls, out = r.run(r.work, "export FD_REPOS='/repos/one' FD_REPOS2='/repos/two' FD_REPOS3='' FD_REPOS4=''", procs.upgrade)
		if rc != "0" || called(calls, "up -d --build") == "" || r.authOf("up -d --build") != "TOKEN= AUTH=<unset>" {
			t.Fatalf("선택 파일의 FD_AUTH=accounts 줄로 fdc 가 공용 토큰 없이 띄우지 않았다(rc=%s · %q):\n%s\n%s", rc, r.authOf("up -d --build"), strings.Join(calls, "\n"), out)
		}
	})
	procRun(t, "이 자리의 서버가 이미 돌았고 설정이 같으면 맞대지 않고 8 만 돈다", func(t *testing.T) {
		r := switchedOnRig(t, shell, procs)
		served(r, "h1")
		rc, calls, out := r.run(r.work, newShellRepos, procs.upgrade)
		if rc != "0" || strings.Contains(strings.Join(calls, "\n"), "verify") || called(calls, "up -d --build") == "" {
			t.Fatalf("돈 서버가 있는 자리에서 덩이가 맞댔거나 띄우지 않았다(rc=%s):\n%s\n%s", rc, strings.Join(calls, "\n"), out)
		}
		for _, svc := range []string{"db", "flightdeck"} {
			if c := called(calls, "config --hash "+svc); !ran(c, r.work, r.on()) {
				t.Errorf("7 이 켠 선택 파일로 %s 의 설정을 렌더해 맞대지 않았다: %q", svc, c)
			}
		}
	})
	procRun(t, "이 자리에서 돈 서버의 설정이 지금과 다르면 띄우지 않는다", func(t *testing.T) {
		r := switchedOnRig(t, shell, procs)
		served(r, "h1")
		r.env["FDT_HASH"] = "h2"
		rc, calls, out := r.run(r.work, newShellRepos, procs.upgrade)
		if rc == "0" || called(calls, "up -d --build") != "" || strings.Contains(strings.Join(calls, "\n"), "verify") {
			t.Fatalf("만든 설정과 지금 설정이 다른데 덩이가 띄웠거나 맞대기로 갔다(rc=%s):\n%s\n%s", rc, strings.Join(calls, "\n"), out)
		}
		if !strings.Contains(out, "config-hash") && !strings.Contains(out, "settings that created") && !strings.Contains(out, "만든 설정") {
			t.Fatalf("설정이 다르다는 사유를 대지 않았다:\n%s", out)
		}
	})
	procRun(t, "서버 컨테이너의 상태를 못 읽으면 띄우지 않는다", func(t *testing.T) {
		r := switchedOnRig(t, shell, procs)
		served(r, "h1")
		r.env["FDT_FAIL"] = "State.Status"
		rc, calls, out := r.run(r.work, newShellRepos, procs.upgrade)
		if rc == "0" || called(calls, "up -d --build") != "" {
			t.Fatalf("상태 조회가 섰는데 덩이가 띄웠다(rc=%s):\n%s\n%s", rc, strings.Join(calls, "\n"), out)
		}
	})
	procRun(t, "5 의 옮기기가 서면 이 기계의 사본 표지 자리를 댄다", func(t *testing.T) {
		r := upgradeRig(t, shell, procs)
		r.env["FDT_FAIL"] = "import-sqlite --from /data/fd-move.db$"
		rc, _, out := r.run(r.work, "fdwhere", procs.upgrade)
		if rc == "0" || !strings.Contains(out, "touch '"+r.data("fd-move.db.moved-to-postgres")+"'") {
			t.Fatalf("옮기기가 선 자리에서 덩이가 이 기계의 사본 표지 자리(%s)를 대지 않았다(rc=%s):\n%s", r.data("fd-move.db.moved-to-postgres"), rc, out)
		}
		if r.exists(r.data("fd.db.moved-to-postgres")) || r.exists(r.data("fd-move.db.moved-to-postgres")) {
			t.Fatal("옮기기가 섰는데 표지가 생겼다")
		}
	})
	// ★ 커밋은 됐는데 표지만 못 남겼다: 덩이가 댄 대로 이 기계에서 사본 옆에 표지를 남기고 다시 붙여 넣으면 다시 옮기지 않고(사본도
	//   다시 뜨지 않고) 6 의 대조부터 잇는다.
	procRun(t, "커밋 뒤 표지를 못 남겼으면 표지를 남기고 다시 붙여 넣을 때 다시 옮기지 않는다", func(t *testing.T) {
		r := upgradeRig(t, shell, procs)
		r.env["FDT_IMPORT_NOMARK"] = "1"
		rc, calls, out := r.run(r.work, "fdwhere", procs.upgrade)
		if rc == "0" || len(calledAll(calls, upgradeImport)) != 1 || called(calls, upgradeVerify) != "" || r.exists(r.data("fd-move.db.moved-to-postgres")) {
			t.Fatalf("표지 없이 선 옮기기 뒤 덩이가 6 으로 갔거나 표지가 생겼다(rc=%s):\n%s\n%s", rc, strings.Join(calls, "\n"), out)
		}
		delete(r.env, "FDT_IMPORT_NOMARK")
		r.write(r.data("fd-move.db.moved-to-postgres"), "")
		rc, calls, out = r.run(r.work, newShellRepos, procs.upgrade)
		joined := strings.Join(calls, "\n")
		if rc != "0" || strings.Contains(joined, "import-sqlite") || strings.Contains(joined, " down") || len(sqliteCalls(calls)) != 0 || called(calls, upgradeVerify) == "" {
			t.Fatalf("사본 표지를 남기고 다시 붙여 넣은 덩이가 다시 옮겼거나 6 부터 잇지 않았다(rc=%s):\n%s\n%s", rc, joined, out)
		}
		if !r.exists(r.data("fd.db.moved-to-postgres")) || !r.exists(r.on()) {
			t.Fatal("다시 붙여 넣은 덩이가 원장 자리 표지를 남기고 켜지 않았다")
		}
	})
	// 2 의 남은 컨테이너 조회가 실패해도 「안 남았다」로 읽지 않는다(빈 출력은 docker 가 섰다는 뜻일 수 있다).
	for _, fail := range []string{"^ps -aq --filter label=com.docker.compose.project=oldp$", "^ps -a --format"} {
		procRun(t, "2 의 조회가 실패하면 짓지도 옮기지도 않는다: "+fail, func(t *testing.T) {
			r := upgradeRig(t, shell, procs)
			r.env["FDT_FAIL"] = fail
			rc, calls, out := r.run(r.work, "fdwhere", procs.upgrade)
			if rc == "0" || called(calls, "build") != "" || strings.Contains(strings.Join(calls, "\n"), "import-sqlite") {
				t.Fatalf("2 의 조회가 섰는데 덩이가 이어 갔다(rc=%s):\n%s\n%s", rc, strings.Join(calls, "\n"), out)
			}
		})
	}
	procRun(t, "다른 프로젝트에 서버 컨테이너가 남았으면 짓지 않는다", func(t *testing.T) {
		r := upgradeRig(t, shell, procs)
		r.env["FDT_NAMES"] = "flightdeck"
		rc, calls, out := r.run(r.work, "fdwhere", procs.upgrade)
		if rc == "0" || called(calls, "build") != "" || !strings.Contains(out, "(flightdeck)") {
			t.Fatalf("남은 서버 컨테이너에 덩이가 서지 않았다(rc=%s):\n%s\n%s", rc, strings.Join(calls, "\n"), out)
		}
		r = upgradeRig(t, shell, procs)
		r.env["FDT_NAMES"] = "flightdeck-db"
		if rc, _, out := r.run(r.work, "fdwhere", procs.upgrade); rc != "0" {
			t.Fatalf("이름이 flightdeck 으로 시작할 뿐인 컨테이너에 덩이가 섰다(rc=%s):\n%s", rc, out)
		}
	})
	// 공백이 든 저장소 경로는 한 경로다 - 1 이 읽은 그대로 8 의 up 에 넘어간다.
	procRun(t, "공백이 든 저장소 마운트가 8 에 그대로 넘어간다", func(t *testing.T) {
		r := upgradeRig(t, shell, procs)
		r.env["FDT_MOUNTS"] = "/repos/team one\n/repos/two"
		rc, calls, out := r.run(r.work, "fdwhere", procs.upgrade)
		if c := called(calls, "up -d --build"); rc != "0" || !strings.Contains(c, " REPOS=/repos/team one,/repos/two,, ") {
			t.Fatalf("공백 경로가 8 의 up 에 한 경로로 안 넘어갔다(rc=%s): %q\n%s", rc, c, out)
		}
	})
	procRun(t, "저장소 마운트가 넷을 넘으면 1 이 서고 아무것도 안 부른다", func(t *testing.T) {
		r := upgradeRig(t, shell, procs)
		r.env["FDT_MOUNTS"] = "/r/1\n/r/2\n/r/3\n/r/4\n/r/5"
		rc, calls, out := r.run(r.work, "fdwhere", procs.upgrade)
		if rc == "0" || len(composeCalls(calls)) != 0 || !strings.Contains(out, "다섯째부터") {
			t.Fatalf("마운트 다섯에 1 이 서지 않았다(rc=%s):\n%s\n%s", rc, strings.Join(calls, "\n"), out)
		}
	})
	procRun(t, "결과를 모르는 5 를 다시 붙여 넣어도 두 번 옮기지 않고 가 를 댄다", func(t *testing.T) {
		// 앞 실행의 5 가 커밋한 직후 끊겼다: Postgres 원장에 행이 있고 표지는 없다. 서버는 앞 실행이 내렸다 - 새 셸에서 1 의 끝 두
		// 줄을 다시 준다.
		r := newProcRig(t, shell, procs)
		r.write(r.off(), updatePGSel)
		r.write(r.data("fd.db"), "old")
		r.write(filepath.Join(r.state, "pgrows"), "")
		rc, calls, out := r.run(r.work, newShellRepos+"; p=oldp w='"+r.old+"'", procs.upgrade)
		if rc == "0" || called(calls, upgradeImport) != "" || strings.Contains(strings.Join(calls, "\n"), "import-sqlite") {
			t.Fatalf("행이 있는 원장에 덩이가 다시 옮겼거나 4 를 지나 예행으로 갔다(rc=%s):\n%s", rc, strings.Join(calls, "\n"))
		}
		// ★ 빈 대상 확인은 첫 스키마 변경(4 의 판 깔기) **앞**이다 - 행이 있는 원장이면 4 가 판을 바꾸지 않고 선다.
		if c := called(calls, fmt.Sprintf("run --rm migrate migrate --to %d --require-empty", pg.ImportVersion)); c == "" || calledAt(calls, "build") > calledAt(calls, fmt.Sprintf("run --rm migrate migrate --to %d --require-empty", pg.ImportVersion)) {
			t.Fatalf("4 가 빈 대상을 요구하며 판을 깔지 않았다:\n%s", strings.Join(calls, "\n"))
		}
		if !strings.Contains(out, "대상이 비어 있지 않다") || !(strings.Contains(out, "「켜기 전에 섰을 때」의 가") || strings.Contains(out, `A of "Stopped before switching on"`)) {
			t.Fatalf("예행이 선 자리에서 덩이가 「켜기 전에 섰을 때」의 가 를 대지 않았다:\n%s", out)
		}
		if r.exists(r.data("fd.db.moved-to-postgres")) || r.exists(r.data("fd-move.db.moved-to-postgres")) || r.exists(r.on()) {
			t.Fatal("예행이 섰는데 표지가 생겼거나 선택 파일이 켜졌다")
		}
	})
	// ★ fdwhere 는 조회(라벨 · 마운트)가 **모두** 성공한 뒤에야 p · w · FD_REPOS … 를 둔다 - 하나만 서도 셋 다 빈 채다. 서버가 없을
	//   때만이 아니라 서버가 도는데 조회 하나가 실패할 때도 잰다(마운트를 먼저 읽고 라벨에서 서면 FD_REPOS 가 남았다).
	for _, tc := range []struct{ name, fail string }{{"서버가 없다", ""}, {"라벨 조회가 실패한다", "Labels"}, {"마운트 조회가 실패한다", "Mounts"}} {
		procRun(t, "fdwhere 가 못 읽으면 앞서 읽은 값을 비우고 덩이가 선다: "+tc.name, func(t *testing.T) {
			r := upgradeRig(t, shell, procs)
			if tc.fail == "" {
				_ = os.Remove(filepath.Join(r.state, "created"))
				_ = os.Remove(filepath.Join(r.state, "up"))
			} else {
				r.env["FDT_FAIL"] = tc.fail
			}
			stale := "p=stale w='" + r.old + "'; export FD_REPOS=/stale FD_REPOS2=/stale2; fdwhere; " +
				`echo "AFTER p=${p-none} w=${w-none} R=${FD_REPOS-none},${FD_REPOS2-none}"`
			rc, calls, out := r.run(r.work, stale, procs.upgrade)
			if !strings.Contains(out, "AFTER p=none w=none R=none,none") {
				t.Fatalf("못 읽은 fdwhere 가 앞서 읽은 값을 남겼다:\n%s", out)
			}
			if rc == "0" || len(composeCalls(calls)) != 0 {
				t.Fatalf("fdwhere 가 못 읽었는데 덩이가 compose 를 불렀다(rc=%s):\n%s", rc, strings.Join(calls, "\n"))
			}
		})
	}
}

func checkBeforeSwitchOn(t *testing.T, shell procShell, procs readmeProcs) {
	// stopped 는 업그레이드가 6 의 대조 뒤 · 7 이 켜기 전에 선 자리다: 꺼 둔 선택 파일, 원본 · 사본과 두 표지, 옮긴 행과 이관
	// 기록이 있는 Postgres 원장, 내려간 서버.
	stopped := func(t *testing.T) *procRig {
		r := newProcRig(t, shell, procs)
		r.write(r.off(), updatePGSel)
		r.write(r.data("fd.db"), "old")
		r.copied("old")
		r.write(r.data("fd-move.db.moved-to-postgres"), "")
		r.write(r.data("fd.db.moved-to-postgres"), "")
		r.write(filepath.Join(r.state, "pgrows"), "")
		r.write(filepath.Join(r.state, "moved"), "")
		r.env["FD_REPOS"] = "/repos/one"
		return r
	}
	// backPrelude 는 나 의 앞줄이다 - 새 셸에서 1 의 끝 두 줄(p · w)과 서버 토큰을 다시 준다. w 는 옛 판의 자리다.
	backPrelude := func(r *procRig) string { return "p=oldp w='" + r.old + "'; " + newShellAuth }
	// 가 는 언제나 Postgres 원장에 원장 행이나 이관 기록이 있는지 재고(4 와 같은 판정, 판을 바꾸지 않는다), 있으면 사본과 맞대 끝
	// 줄 하나로 가른다 - 이번 실행의 마지막 「n 끝」 줄이나 표지만으로 고르지 않는다(표지 없이 커밋했을 수 있다).
	empty := func(r *procRig) {
		_ = os.Remove(filepath.Join(r.state, "pgrows"))
		_ = os.Remove(filepath.Join(r.state, "moved"))
	}
	for _, tc := range []struct {
		name   string
		setup  func(r *procRig)
		want   string // 끝 줄(가 끝 · A done)의 정규식
		verify bool   // 사본과 맞댔다
	}{
		{"옮겼고 사본 표지가 있다", func(*procRig) {}, `가 끝: 옮겼다 - 사본과 맞다\(사본 표지가 있다\)|A done: moved - matches the copy \(copy marker there\)`, true},
		{"옮겼는데 사본 표지만 없다", func(r *procRig) { _ = os.Remove(r.data("fd-move.db.moved-to-postgres")) },
			`가 끝: 옮겼다 - 사본과 맞다\(사본 표지가 없다\)|A done: moved - matches the copy \(copy marker missing\)`, true},
		{"커밋 전이다", func(r *procRig) {
			empty(r)
			_ = os.Remove(r.data("fd-move.db.moved-to-postgres"))
		}, `가 끝: 커밋 전이다|A done: before the commit`, false},
		// 중요: 행 없는 사본을 옮긴 원장에는 행이 없다 - 커밋의 증거는 이관 기록이다. 표지를 쓰기 전에 끊겼으면 가 가 행 수로
		//   「커밋 전」을 내고, 그대로 이어 가면 다시 옮긴다(돌아가면 두 원장이 갈라진다).
		{"행 없는 사본을 옮겼고 표지 전에 끊겼다", func(r *procRig) {
			empty(r)
			r.write(filepath.Join(r.state, "moved"), "")
			r.copied("empty")
			_ = os.Remove(r.data("fd-move.db.moved-to-postgres"))
			_ = os.Remove(r.data("fd.db.moved-to-postgres"))
		}, `가 끝: 옮겼다 - 사본과 맞다\(사본 표지가 없다\)|A done: moved - matches the copy \(copy marker missing\)`, true},
		{"사본 표지가 있는데 행이 없다", empty, `가 끝: 멈춘다 - |A done: stop - `, false},
		{"행이 있는데 맞댈 사본이 없다", func(r *procRig) { _ = os.Remove(r.data("fd-move.db")) }, `가 끝: 멈춘다 - .*fd-move\.db|A done: stop - .*fd-move\.db`, false},
		{"사본과 맞지 않는다", func(r *procRig) { r.env["FDT_FAIL"] = "migrate verify" },
			`가 끝: 사본과 맞지 않거나 못 쟀다|A done: no match with the copy, or not measured`, true},
	} {
		procRun(t, "재기: "+tc.name, func(t *testing.T) {
			r := stopped(t)
			tc.setup(r)
			rc, calls, out := r.run(r.work, "", procs.measure)
			ends := regexp.MustCompile(`(가 끝|A done): [^\n]*`).FindAllString(out, -1) // 줄 머리에 대화형 zsh 의 빈 프롬프트(%)가 붙는다
			if rc != "0" || len(ends) != 1 || !regexp.MustCompile(tc.want).MatchString(ends[0]) {
				t.Fatalf("재기의 끝 줄이 %q 가 아니다(rc=%s, 끝 줄 %q):\n%s\n%s", tc.want, rc, ends, strings.Join(calls, "\n"), out)
			}
			b, e, v := calledAt(calls, "build"), calledAt(calls, measureEmpty), calledAt(calls, measureVerify)
			if b < 0 || e < b || !ran(called(calls, measureEmpty), r.work, r.off()) || !ran(called(calls, "build"), r.work, r.off()) {
				t.Fatalf("재기가 이 자리에서 꺼 둔 파일로 이미지를 지은 뒤 빈 원장을 재지 않았다:\n%s", strings.Join(calls, "\n"))
			}
			if tc.verify != (v >= 0) || (v >= 0 && (v < e || !ran(called(calls, measureVerify), r.work, r.off()))) {
				t.Fatalf("재기가 행이 있을 때만 · 잰 뒤에 · 꺼 둔 파일로 사본과 맞대지 않았다(맞대야 한다=%v):\n%s", tc.verify, strings.Join(calls, "\n"))
			}
			if regexp.MustCompile(`(?m)/data/fd\.db( |$)`).MatchString(strings.Join(calls, "\n")) || len(calledAll(calls, "migrate --to 22 --require-empty")) != 0 {
				t.Fatalf("재기가 원본(/data/fd.db)을 맞댔거나 판을 바꾸는 판 깔기를 불렀다:\n%s", strings.Join(calls, "\n"))
			}
			if !r.exists(r.off()) || r.exists(r.on()) {
				t.Fatal("재기가 선택 파일을 바꿨다")
			}
		})
	}
	for _, tc := range []struct {
		name  string
		setup func(r *procRig)
	}{
		{"선택 파일이 켜져 있다", func(r *procRig) { _ = os.Rename(r.off(), r.on()) }},
		{"서버가 돈다", func(r *procRig) { r.serverUp("newp", r.work) }},
	} {
		procRun(t, "재기가 선다: "+tc.name, func(t *testing.T) {
			r := stopped(t)
			tc.setup(r)
			rc, calls, out := r.run(r.work, "", procs.measure)
			if rc == "0" || len(composeCalls(calls)) != 0 {
				t.Fatalf("재기가 서지 않고 compose 를 불렀다(rc=%s):\n%s\n%s", rc, strings.Join(calls, "\n"), out)
			}
		})
	}
	procRun(t, "돌아가기: 겹을 내리고 두 표지를 지우고 옛 판의 자리에서 띄운다", func(t *testing.T) {
		r := stopped(t)
		rc, calls, out := r.run(r.work, backPrelude(r), procs.back)
		if rc != "0" {
			t.Fatalf("돌아가기가 %s 로 섰다:\n%s", rc, out)
		}
		down, up, ps := called(calls, "down"), called(calls, "-p oldp up -d --build"), called(calls, "-p oldp ps -a")
		if !ran(down, r.work, r.off()) || !ran(up, r.old, "") || !ran(ps, r.old, "") || calledAt(calls, "down") > calledAt(calls, "-p oldp up -d --build") {
			t.Fatalf("돌아가기가 이 자리에서 꺼 둔 파일로 내린 뒤 옛 판의 자리(%s)에서 선택 파일 없이 띄우지 않았다:\n%s", r.old, strings.Join(calls, "\n"))
		}
		if r.exists(r.data("fd.db.moved-to-postgres")) || r.exists(r.data("fd-move.db.moved-to-postgres")) || !r.exists(r.off()) || r.exists(r.on()) {
			t.Fatal("돌아간 뒤 표지가 남았거나 선택 파일이 바뀌었다")
		}
		if r.read(r.data("fd-move.db")) != "old" || r.read(r.data("fd.db")) != "old" {
			t.Fatal("돌아가기가 사본 · 원본을 건드렸다 - 두 표지만 지운다")
		}
		// ★ 돌아간 뒤 옛 서버가 원본에 쓴다. 다음 업그레이드 덩이는 사본 표지가 없으니 2 로 그 서버를 내리고, 3 이 낡은 사본에서
		//   선다 - 사본 표지가 남았으면 2-5 를 건너뛰어 옛 서버를 띄운 채 6 으로 갔다.
		r.env["FDT_P"], r.env["FDT_W"] = "oldp", r.old
		r.write(r.data("fd.db"), "written")
		rc, calls, out = r.run(r.work, "fdwhere", procs.upgrade)
		if c := called(calls, "-p oldp down"); rc == "0" || !ran(c, r.old, "") || called(calls, "build") != "" || strings.Contains(strings.Join(calls, "\n"), "db-roles") {
			t.Fatalf("돌아간 뒤의 업그레이드가 옛 서버를 내리고 낡은 사본에서 서지 않았다(rc=%s):\n%s\n%s", rc, strings.Join(calls, "\n"), out)
		}
		if r.exists(r.data("fd.db.moved-to-postgres")) || r.read(r.data("fd-move.db")) != "old" {
			t.Fatal("돌아간 뒤의 업그레이드가 원장 자리에 표지를 남겼거나 사본을 덮었다")
		}
	})
	// SQLite 원장의 선택 파일(덮개 줄 없이 계정 단계 줄)은 켜진 것이 아니다 - 재기 · 돌아가기가 서지 않고, 돌아간 서버는 그 줄로 뜬다.
	procRun(t, "덮개 줄 없는 선택 파일은 켜진 것이 아니다", func(t *testing.T) {
		r := stopped(t)
		r.write(r.on(), "FD_AUTH=accounts\n")
		if rc, calls, out := r.run(r.work, "", procs.measure); rc != "0" || !ran(called(calls, measureVerify), r.work, r.off()) {
			t.Fatalf("덮개 줄 없는 선택 파일에서 재기가 섰거나 꺼 둔 파일로 안 맞댔다(rc=%s):\n%s\n%s", rc, strings.Join(calls, "\n"), out)
		}
		rc, calls, out := r.run(r.work, backPrelude(r), procs.back)
		if rc != "0" || !ran(called(calls, "-p oldp up -d --build"), r.old, r.on()) || r.exists(r.data("fd.db.moved-to-postgres")) || r.exists(r.data("fd-move.db.moved-to-postgres")) || r.read(r.on()) != "FD_AUTH=accounts" {
			t.Fatalf("덮개 줄 없는 선택 파일에서 돌아가기가 섰거나 옛 판의 자리에서 그 파일로 안 띄웠다(rc=%s):\n%s\n%s", rc, strings.Join(calls, "\n"), out)
		}
	})
	for _, tc := range []struct {
		name    string
		prelude func(r *procRig) string
		setup   func(r *procRig)
	}{
		{"선택 파일이 켜져 있다", backPrelude, func(r *procRig) { _ = os.Rename(r.off(), r.on()) }},
		{"p · w 가 없다(새 셸에서 1 의 끝 줄을 안 줬다)", func(*procRig) string { return newShellAuth }, func(*procRig) {}},
		{"옛 판의 자리가 없다", func(r *procRig) string { return "p=oldp w='" + r.old + "/gone'; " + newShellAuth }, func(*procRig) {}},
		// ★ 옛 판의 자리가 원장과 다른 판이면 그 compose 의 migrate 가 원본을 그 판으로 올린다 - 아무것도 바꾸기 전에 선다.
		{"옛 판의 자리가 원장과 다른 판이다", backPrelude, func(r *procRig) { r.write(r.data("fd.db"), "v21") }},
	} {
		procRun(t, "돌아가기가 선다: "+tc.name, func(t *testing.T) {
			r := stopped(t)
			tc.setup(r)
			rc, calls, out := r.run(r.work, tc.prelude(r), procs.back)
			if rc == "0" || len(composeCalls(calls)) != 0 || !r.exists(r.data("fd.db.moved-to-postgres")) || !r.exists(r.data("fd-move.db.moved-to-postgres")) {
				t.Fatalf("돌아가기가 서지 않고 compose 를 불렀거나 표지를 지웠다(rc=%s):\n%s\n%s", rc, strings.Join(calls, "\n"), out)
			}
		})
	}
}

// checkRecover 는 업그레이드 머리의 옛 서버 복구 한 덩이를 대역 docker 로 돌린다. 옛 서버는 내려가 있다(옛 판의 스킬이 내리고
// 이 판의 compose 로 띄우려다 섰다). 덩이는 원장과 같은 SQLite 판의 자리(o)에서만 띄운다 - 다른 판의 compose 는 서버보다 먼저 도는
// migrate 로 원본을 그 판까지 올린다. 원본을 22 로 올려도 된다고 고른 때(raise_original=yes)만 sqlite-last 의 체크아웃에서 띄운다.
func checkRecover(t *testing.T, shell procShell, procs readmeProcs) {
	down := func(t *testing.T) *procRig {
		r := newProcRig(t, shell, procs)
		r.write(r.data("fd.db"), "old")
		r.write(r.data("token"), "token-of-the-old-server")
		return r
	}
	procRun(t, "원장과 같은 판의 자리에서 띄운다", func(t *testing.T) {
		r := down(t)
		rc, calls, out := r.run(r.work, "o='"+r.old+"'", procs.recover)
		if up, ps := called(calls, "up -d --build"), called(calls, "ps -a"); rc != "0" || !ran(up, r.old, "") || !ran(ps, r.old, "") || len(composeCalls(calls)) != 2 {
			t.Fatalf("복구가 o(%s)에서 선택 파일 없이 짓고 띄우지 않았다(rc=%s):\n%s\n%s", r.old, rc, strings.Join(calls, "\n"), out)
		}
		if a := r.authOf("up -d --build"); !strings.HasPrefix(a, "TOKEN=token-of-the-old-server ") {
			t.Fatalf("복구가 서버 토큰 파일의 토큰으로 띄우지 않았다: %q", a)
		}
		if r.read(r.data("fd.db")) != "old" {
			t.Fatal("복구가 원본을 바꿨다")
		}
	})
	for _, tc := range []struct {
		name    string
		prelude func(r *procRig) string
		setup   func(r *procRig)
	}{
		{"o 를 안 줬다", func(*procRig) string { return "" }, func(*procRig) {}},
		{"o 가 원장보다 높은 판이다", func(r *procRig) string { return "o='" + r.old + "'" }, func(r *procRig) { r.write(r.data("fd.db"), "v21") }},
		{"o 가 판을 모르는 자리다", func(r *procRig) string { return "o='" + r.work + "'" }, func(*procRig) {}},
	} {
		procRun(t, "선다: "+tc.name, func(t *testing.T) {
			r := down(t)
			tc.setup(r)
			before := r.read(r.data("fd.db"))
			rc, calls, out := r.run(r.work, tc.prelude(r), procs.recover)
			if rc == "0" || len(composeCalls(calls)) != 0 || r.read(r.data("fd.db")) != before {
				t.Fatalf("복구가 서지 않고 compose 를 불렀거나 원본을 바꿨다(rc=%s):\n%s\n%s", rc, strings.Join(calls, "\n"), out)
			}
		})
	}
	// 원본을 22 로 올려도 된다는 동의는 새 원장을 만들어도 된다는 동의가 아니다 - 원본이 없거나 비었으면 raise_original=yes 도 fdlast ·
	// compose 전에 선다(옛 판의 migrate 가 그 자리에 새 원장을 만들고 서버가 빈 원장으로 뜬다).
	for _, empty := range []bool{false, true} {
		procRun(t, fmt.Sprintf("선다: raise_original=yes 인데 원본이 없다(0 바이트 %v)", empty), func(t *testing.T) {
			r := down(t)
			if empty {
				r.write(r.data("fd.db"), "")
			} else {
				_ = os.Remove(r.data("fd.db"))
			}
			rc, calls, out := r.run(r.work, "raise_original=yes", procs.recover)
			if rc == "0" || len(composeCalls(calls)) != 0 || strings.Contains(strings.Join(calls, "\n"), "GIT ") {
				t.Fatalf("원본이 없는데 raise_original=yes 의 복구가 sqlite-last 를 받거나 띄웠다(rc=%s):\n%s\n%s", rc, strings.Join(calls, "\n"), out)
			}
			if !regexp.MustCompile(`원본 원장\(~/\.flightdeck/fd\.db\)이 없거나 비었다|the original ledger \(~/\.flightdeck/fd\.db\) is missing or empty`).MatchString(out) {
				t.Fatalf("원본이 없다는 사유를 대지 않았다:\n%s", out)
			}
		})
	}
	// fdlast 가 재사용하는 체크아웃은 태그의 커밋이 맞아도 고친 · 추적 안 된 파일(compose · 증분)이 빌드에 실린다 - 깨끗하지 않으면
	// 아무것도 지우지 않고(checkout · clean · reset 을 안 부른다) 띄우기 전에 선다.
	procRun(t, "선다: sqlite-last 체크아웃이 깨끗하지 않다", func(t *testing.T) {
		r := down(t)
		if err := os.MkdirAll(filepath.Join(r.home, "flightdeck-sqlite-last", "server"), 0o755); err != nil {
			t.Fatal(err)
		}
		r.env["FDT_GIT_STATUS"] = "?? compose.override.yaml\n M server/internal/store/migrations/022_item_assignee.sql"
		rc, calls, out := r.run(r.work, "raise_original=yes", procs.recover)
		joined := strings.Join(calls, "\n")
		if rc == "0" || len(composeCalls(calls)) != 0 || regexp.MustCompile(`ARGS=(checkout|clean|reset|stash|fetch)`).MatchString(joined) || !strings.Contains(joined, "ARGS=status --porcelain") {
			t.Fatalf("깨끗하지 않은 체크아웃에서 이어 갔거나 지웠다(rc=%s):\n%s\n%s", rc, joined, out)
		}
		if !regexp.MustCompile(`flightdeck-sqlite-last 가 깨끗하지 않다|flightdeck-sqlite-last is not clean`).MatchString(out) {
			t.Fatalf("깨끗하지 않다는 사유를 대지 않았다:\n%s", out)
		}
	})
	procRun(t, "원본을 올려도 된다고 고르면 sqlite-last 의 체크아웃에서 띄운다", func(t *testing.T) {
		r := down(t)
		rc, calls, out := r.run(r.work, "raise_original=yes", procs.recover)
		last := filepath.Join(r.home, "flightdeck-sqlite-last")
		if up := called(calls, "up -d --build"); rc != "0" || !ran(up, last, "") {
			t.Fatalf("raise_original=yes 의 복구가 sqlite-last 의 체크아웃(%s)에서 띄우지 않았다(rc=%s):\n%s\n%s", last, rc, strings.Join(calls, "\n"), out)
		}
		if !strings.Contains(strings.Join(calls, "\n"), "ARGS=checkout -q sqlite-last") {
			t.Fatalf("raise_original=yes 의 복구가 sqlite-last 를 받아 확인하지 않았다:\n%s", strings.Join(calls, "\n"))
		}
	})
}

// pasteSections 는 사람이 블록을 그대로 터미널에 붙여 넣는 README 절이다 - 「빠른 시작」 · 「계정 단계로 옮기기」 · 「자체 구축(인증서 없이)」 ·
// 「Postgres 원장」. min 은 그 절에서 찾아야 할 bash 블록의 최소 개수다(절을 잘못 자르면 블록을 몇 개 못 찾고 조용히 초록이 된다).
var pasteSections = []struct {
	readme, head string
	min          int
}{
	{"README.ko.md", "\n## 빠른 시작\n", 1}, {"README.ko.md", "\n## 계정 단계로 옮기기\n", 11},
	{"README.ko.md", "\n## " + selfHostSection["README.ko.md"] + "\n", 2}, {"README.ko.md", "\n## Postgres 원장\n", 12},
	{"README.md", "\n## Quick start\n", 1}, {"README.md", "\n## Moving to the accounts stage\n", 11},
	{"README.md", "\n## " + selfHostSection["README.md"] + "\n", 2}, {"README.md", "\n## Postgres ledger\n", 12},
}

// pasteSection 은 README 의 그 절(다음 `## ` 앞까지)과 그 절의 bash 블록이다.
func pasteSection(t *testing.T, readme, head string, min int) (sec string, blocks []string) {
	t.Helper()
	_, sec, ok := strings.Cut(readmeBody(t, readme), head)
	if !ok {
		t.Fatalf("%s 에 %q 절이 없다", readme, strings.TrimSpace(head))
	}
	sec, _, _ = strings.Cut(sec, "\n## ")
	blocks = readmeBlocks(sec)
	if len(blocks) < min {
		t.Fatalf("%s 의 %q 절에서 bash 블록을 %d 개만 찾았다 - 절을 잘못 잘랐다", readme, strings.TrimSpace(head), len(blocks))
	}
	return sec, blocks
}

// TestREADMEPostgresBlocksHaveNoHashComments 는 README 의 붙여 넣는 절(「빠른 시작」 · 「Postgres 원장」)에 있는 bash 블록 어디에도
// 낱말 머리의 `#`(주석)가 없는지 잰다. 설명은 `: '…'` 나 산문이다.
//
// ★ 대화형 zsh(macOS 의 기본 셸)는 `interactivecomments` 가 꺼져 있어 `#` 를 주석으로 읽지 않는다: `#` 줄은 「command not found: #」
//
//	이고 `set -e` 덩이는 그 첫 줄에서 선다. 줄 끝의 `# …` 는 앞 명령의 인자가 되고(`f='…' # 자리를 채운다` 는 f 를 셸에 안 남긴다,
//	빠른 시작의 `curl … # {…}` 는 `#` 와 그 뒤를 curl 의 주소로 넘긴다). 절차 덩이는 TestREADMEProceduresStopWhole 이 `zsh -f -i`
//	로 돌려 잡지만, 준비 · 덤프 · 명령 설명 블록은 돌리지 않으므로 글자로 잰다.
func TestREADMEPostgresBlocksHaveNoHashComments(t *testing.T) {
	for _, tc := range pasteSections {
		_, blocks := pasteSection(t, tc.readme, tc.head, tc.min)
		for _, b := range blocks {
			bad, open := hashWords(b)
			for _, ln := range bad {
				t.Errorf("%s 의 %s 절 bash 블록에 `#` 주석이 있다 - 대화형 zsh 가 명령 · 인자로 돈다(`: '…'` 나 산문으로 옮긴다):\n  %s", tc.readme, strings.TrimSpace(tc.head), ln)
			}
			if open {
				t.Errorf("%s 의 bash 블록이 따옴표를 닫지 않는다(재는 쪽이 길을 잃었다):\n%s", tc.readme, b)
			}
		}
	}
}

// maskedQuery 는 docker 조회의 실패를 빈 출력으로 삼키는 꼴이다: 조건 안의 명령 치환(`[ -n "$(docker …)" ]`), 공백으로 가르는 위치
// 인자(`set -- $(docker …)`), 명령 치환을 바로 쓰는 cd · 변수(`cd "$(docker …)"`, `NAME="$(docker …)" cmd`), 종료 코드로 있음을
// 재는 inspect(`if docker inspect …`: 없는 것과 docker 가 선 것을 가르지 못한다).
var maskedQuery = regexp.MustCompile(`\[ -[nz] "\$\((docker|fdc) |set -- \$\((docker|fdc) |cd "\$\(docker |[A-Z_]+="\$\(docker |if !? ?docker inspect `)

// fencedLines 는 글의 코드 울타리(```) 안 줄들이다 - 산문(조회 꼴을 설명하는 인라인 코드)은 뺀다.
func fencedLines(body string) []string {
	var out []string
	in := false
	for _, ln := range strings.Split(body, "\n") {
		if strings.HasPrefix(strings.TrimSpace(ln), "```") {
			in = !in
			continue
		}
		if in {
			out = append(out, ln)
		}
	}
	return out
}

// TestProceduresTakeDockerQueriesAsAssignments 는 README 의 붙여 넣는 절과 fd-update 스킬의 명령 블록이 docker 조회를 따로 선
// 대입(`x=$(docker …)`)으로만 받는지 잰다.
//
// ★ 대입은 docker 의 실패로 끝나 `set -e` 덩이 · `&&` 사슬이 그 자리에서 선다. 조건 안의 명령 치환은 docker 가 실패해도 빈 출력을
//
//	「없다 · 섰다」로 읽고 지나간다 - 72시간 되돌리기의 4 는 docker ps 가 실패하면 서버가 멈췄다고 보고 낸 파일을 맞대 놓았고,
//	갱신 사슬은 라벨을 못 읽으면 지금 자리 · 디렉토리 이름의 프로젝트를 내렸다. 도는 꼴은 TestREADMEProceduresStopWhole ·
//	TestUpdateSkillChainRunsInEveryShell 이 대역 docker 의 실패로 재고, 이 시험은 새로 쓰는 덩이가 그 꼴로 돌아가지 않게 글자로 잰다.
func TestProceduresTakeDockerQueriesAsAssignments(t *testing.T) {
	check := func(where string, lines []string) {
		for _, ln := range lines {
			if m := maskedQuery.FindString(ln); m != "" {
				t.Errorf("%s 의 명령이 docker 조회를 대입 아닌 꼴(%q)로 받는다 - 실패를 빈 출력으로 삼킨다(`x=$(docker …)` 로 떼어 받는다):\n  %s", where, m, strings.TrimSpace(ln))
			}
		}
	}
	for _, tc := range pasteSections {
		_, blocks := pasteSection(t, tc.readme, tc.head, tc.min)
		check(tc.readme+" "+strings.TrimSpace(tc.head), strings.Split(strings.Join(blocks, "\n"), "\n"))
	}
	for _, f := range []string{"SKILL.ko.md", "SKILL.md"} {
		raw, err := os.ReadFile(filepath.Join(pluginRoot(t), "skills", "fd-update", f))
		if err != nil {
			t.Fatal(err)
		}
		lines := fencedLines(string(raw))
		if len(lines) < 5 {
			t.Fatalf("fd-update/%s 에서 명령 블록 줄을 %d 개만 찾았다", f, len(lines))
		}
		check("fd-update/"+f, lines)
	}
}

// composeUp 은 compose 로 띄우는 자리다(fdc · docker compose 의 up -d, 사이의 -p · 프로젝트 인자 포함).
var composeUp = regexp.MustCompile(`(fdc|docker compose)( -p [^ ]+)? up -d( --build)?`)

// TestEveryUpBuilds 는 README 의 붙여 넣는 절(블록과 인라인 코드 모두)과 docs/server 의 서버 띄우기가 compose 의 `up -d` 를 모두
// `--build` 로 부르는지 잰다.
//
// ★ 이미지 이름이 판을 안 타는 고정 이름(`flightdeck:local` · `flightdeck-pg:local`)이다. `--build` 없는 up 은 그 이름의 이미지가
//
//	있으면 짓지 않는다 - 다른 판의 자리에서 지은 이미지로 뜬다. 켜기 전에 섰을 때 옛 판으로 다시 띄우는 up 은 업그레이드 3 이 새 판으로
//	지은 이미지를 집었고, 빠른 시작은 받은 판이 아니라 앞서 지은 판으로 떴다.
func TestEveryUpBuilds(t *testing.T) {
	texts := map[string]string{}
	for _, tc := range pasteSections {
		sec, _ := pasteSection(t, tc.readme, tc.head, tc.min)
		texts[tc.readme+" "+strings.TrimSpace(tc.head)] = sec
	}
	for _, f := range []string{"docs/server.ko.md", "docs/server.md"} {
		texts[f] = readmeBody(t, f)
	}
	total := 0
	for where, text := range texts {
		for _, m := range composeUp.FindAllStringSubmatch(text, -1) {
			total++
			if m[3] == "" {
				t.Errorf("%s 의 `%s` 가 --build 없이 띄운다 - 고정 이름의 옛 이미지로 뜬다", where, m[0])
			}
		}
	}
	if total < 20 {
		t.Fatalf("compose 의 up -d 를 %d 곳만 찾았다 - 재는 쪽이 자리를 잃었다", total)
	}
}

// hashWords 는 셸 글(block)에서 따옴표 밖 낱말 머리에 `#` 가 있는 줄과, 끝에서 따옴표 · 명령 치환이 열린 채인지를 낸다. 큰따옴표
// 안의 `$(…)` 는 따옴표 밖으로 다시 센다(그 안의 작은따옴표 · 큰따옴표가 바깥을 닫지 않는다). here-doc 의 몸은 건너뛴다.
func hashWords(block string) (bad []string, open bool) {
	heredoc := regexp.MustCompile(`<<-?\s*'?"?([A-Za-z_]+)'?"?`)
	type frame struct {
		kind  byte // 'u' 따옴표 밖 · 'd' 큰따옴표 · 's' 작은따옴표
		depth int  // 'u' 안의 맨 괄호 깊이 - 0 에서 만난 `)` 는 이 틀을 연 `$(` 를 닫는다
	}
	stack := []frame{{kind: 'u'}}
	until := ""
	for _, ln := range strings.Split(block, "\n") {
		if until != "" {
			if strings.TrimSpace(ln) == until {
				until = ""
			}
			continue
		}
		rs := []rune(ln)
		prev, esc, hit := ' ', false, false
		for k := 0; k < len(rs); k++ {
			c, top := rs[k], &stack[len(stack)-1]
			subst := c == '$' && k+1 < len(rs) && rs[k+1] == '('
			switch {
			case top.kind == 's':
				if c == '\'' {
					stack = stack[:len(stack)-1]
				}
			case esc:
				esc = false
			case c == '\\':
				esc = true
			case subst:
				stack = append(stack, frame{kind: 'u'})
				k++
			case top.kind == 'd':
				if c == '"' {
					stack = stack[:len(stack)-1]
				}
			case c == '\'':
				stack = append(stack, frame{kind: 's'})
			case c == '"':
				stack = append(stack, frame{kind: 'd'})
			case c == '(':
				top.depth++
			case c == ')':
				if top.depth > 0 {
					top.depth--
				} else if len(stack) > 1 {
					stack = stack[:len(stack)-1]
				}
			case c == '#' && strings.ContainsRune(" \t;&|()", prev):
				hit = true
			}
			prev = c
		}
		if hit {
			bad = append(bad, ln)
		}
		if m := heredoc.FindStringSubmatch(ln); m != nil && stack[len(stack)-1].kind == 'u' {
			until = m[1]
		}
	}
	return bad, len(stack) != 1 || until != ""
}

// skillShells 는 fd-update 의 갱신 사슬을 돌릴 셸이다 - 붙여 넣는 대화형 셸에 더해, 사슬을 명령으로 돌리는 비대화형 셸(bash · zsh).
func skillShells(t *testing.T) []procShell {
	out := pasteShells(t)
	for _, s := range append([]procShell(nil), out...) {
		args := []string{"--norc", "--noprofile"}
		if strings.HasPrefix(s.name, "zsh") {
			args = []string{"-f"}
		}
		out = append(out, procShell{strings.Fields(s.name)[0] + " -c", s.path, args, false})
	}
	return out
}

// updateChain 은 fd-update 스킬(f)에서 내리기 · 새 자리 cd · 올리기 사슬을 떼어, 자리 표시(마켓플레이스 · 새 버전)를 M · V 로 채운다.
func updateChain(t *testing.T, f string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(pluginRoot(t), "skills", "fd-update", f))
	if err != nil {
		t.Fatal(err)
	}
	var hit []string
	for _, c := range shellChains(string(raw)) {
		if strings.Contains(c, composeCmd+" down") && strings.Contains(c, composeCmd+" up -d") {
			hit = append(hit, c)
		}
	}
	if len(hit) != 1 {
		t.Fatalf("fd-update/%s 에서 내리기 · 올리기 사슬이 %d 개다 - 하나여야 한다", f, len(hit))
	}
	return strings.NewReplacer("<마켓플레이스>", "M", "<새 버전>", "V", "<marketplace>", "M", "<new version>", "V").Replace(hit[0])
}

// updateSelfcheck 는 fd-update 의 3 이 새 판 자리에서 묻는 사전 점검 한 줄이다(글 안의 `…selfcheck --migrate-first` 꼴).
func updateSelfcheck(t *testing.T, f string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(pluginRoot(t), "skills", "fd-update", f))
	if err != nil {
		t.Fatal(err)
	}
	hit := regexp.MustCompile("`([^`]*selfcheck --migrate-first)`").FindAllStringSubmatch(string(raw), -1)
	if len(hit) != 1 {
		t.Fatalf("fd-update/%s 에서 사전 점검 줄이 %d 개다 - 하나여야 한다", f, len(hit))
	}
	return hit[0][1]
}

// deployDiffArgs 는 갱신 사슬이 새 판 자리의 flightdeck 일회 컨테이너(새 서버와 같은 마운트 · 사용자)로 도는 맞대기다(표준 입력으로
// inspect 와 렌더를 받는다).
const deployDiffArgs = "run --rm --build --no-deps -T flightdeck deploy-diff"

// updatePGSel 은 갱신 사슬 시험의 선택 파일이다 - README 「Postgres 로 띄우기」 준비 4 의 줄(배포 이름 · pgpass · 덤프 자리)이다.
// updatePGDB 는 그 파일이 렌더하는 서버의 원장(FD_DB)이다.
const (
	updatePGSel = "COMPOSE_FILE=compose.yaml:compose.postgres.yaml\nFD_PG_INSTANCE=flightdeck\nFD_PG_SERVER_PGPASS_HOST=/etc/flightdeck/server.pgpass\n" +
		"FD_PG_BACKUP_PGPASS_HOST=/etc/flightdeck/backup.pgpass\nFD_BACKUP_HOST=/var/backups/flightdeck\n"
	updatePGDB = "postgres://fd_server@db:5432/flightdeck"
	// updatePGProxy 는 accounts 단계 배치의 전송 줄이다 - 그 단계는 루프백 밖 평문으로 뜨지 않는다(auth.JudgeBind).
	updatePGProxy = "FD_TLS=proxy\nFD_TRUSTED_PROXY=172.16.0.0/12\n"
)

// TestUpdateSkillChainStopsBeforeTheProxyPeerBreaks 는 도는 서버가 제 망 게이트웨이를 신뢰 프록시로 받는 배치(FD_TLS=proxy,
// FD_TRUSTED_PROXY=<게이트웨이>/32)에서 다음 기동의 망 게이트웨이(새 판 flightdeck 일회 컨테이너의 경로 표)가 선택 파일의 신뢰 프록시
// 밖이면, fd-update 의 갱신 사슬이 스킬의 글자 그대로(정본 · 번역본) 내리기 전에 서고 고칠 줄(목록에서 옛 게이트웨이 항목만 <다음
// 게이트웨이>/32 로 바꾼다 - 다른 프록시 항목은 그대로)을 내며, 선택 파일을 그대로 고치면 내리고 올리는지다.
// ★ compose 프로젝트 이름이 판 디렉토리라 판올림마다 망이 새로 생기던 때, 갱신 직후 모든 요청이 403 이었다 - 사슬의 맞대기는 렌더 ·
// 마운트 · 기동 판정만 재 그것을 못 봤다.
func TestUpdateSkillChainStopsBeforeTheProxyPeerBreaks(t *testing.T) {
	t.Parallel()
	const was, next = "192.0.2.1", "198.51.100.1"
	for _, f := range []string{"SKILL.ko.md", "SKILL.md"} {
		chain := updateChain(t, f)
		shell := skillShells(t)[0]
		// 두 프록시 목록: 고칠 줄은 옛 게이트웨이 항목만 바꾸라고 한다 - 줄 통째 바꾸기(FD_TRUSTED_PROXY=<값>)는 다른 프록시 항목을 지운다.
		for _, tc := range []struct{ name, rest string }{{"한 항목", ""}, {"두 프록시", ",203.0.113.7/32"}} {
			procRun(t, f+"/"+shell.name+"/"+tc.name, func(t *testing.T) {
				r := newProcRig(t, shell, readmeProcs{})
				dst := filepath.Join(r.home, ".claude", "plugins", "cache", "M", "flightdeck", "V")
				if err := os.MkdirAll(dst, 0o700); err != nil {
					t.Fatal(err)
				}
				route := filepath.Join(t.TempDir(), "route")
				r.write(route, routeTable(netip.MustParseAddr(next)))
				r.env["FDT_PROC_NET_ROUTE"], r.env["FDT_GATEWAY"], r.env["FDT_FD_DB"] = route, was, updatePGDB
				running := updatePGSel + "FD_TLS=proxy\nFD_TRUSTED_PROXY=" + was + "/32" + tc.rest + "\n"
				r.write(filepath.Join(r.state, "running.env"), running)
				r.write(r.on(), running)
				r.serverUp("oldp", r.old)
				script := r.sub(chain) + "\necho \"BLOCK_RC=$?\""
				rc, calls, out := r.exec(r.work, script)
				if rc == "0" || called(calls, "down") != "" || called(calls, "up -d --build") != "" || !r.exists(filepath.Join(r.state, "up")) ||
					!strings.Contains(out, "(proxy-peer)") || !strings.Contains(out, "옛 게이트웨이 항목만 "+next+"/32 로 바꾸고 다른 항목은 그대로 둔") ||
					strings.Contains(out, "FD_TRUSTED_PROXY="+next) {
					t.Fatalf("다음 기동의 망 게이트웨이가 신뢰 밖인데 사슬이 내리기 전에 서서 옛 항목만 바꿀 줄을 내지 않았다(rc=%s):\n%s\n%s", rc, strings.Join(calls, "\n"), out)
				}
				if strings.Contains(out, "token-of-the-running-server") || strings.Contains(out, was) || (tc.rest != "" && strings.Contains(out, "203.0.113.7")) {
					t.Errorf("맞대기가 잰 게이트웨이 말고 입력의 값(서버 토큰 · 도는 신뢰 주소 · 다른 항목)을 냈다:\n%s", out)
				}
				// 옛 항목만 그 값으로 바꾸면 내리고 새 자리에서 올린다 - 도는 서버의 env 는 그대로다(running.env).
				r.write(r.on(), updatePGSel+"FD_TLS=proxy\nFD_TRUSTED_PROXY="+next+"/32"+tc.rest+"\n")
				r.serverUp("oldp", r.old)
				rc, calls, out = r.exec(r.work, script)
				if c := called(calls, "up -d --build"); rc != "0" || !ran(called(calls, "down"), r.old, r.on()) || !ran(c, dst, r.on()) || !strings.Contains(out, "deploy-diff: 같다") {
					t.Fatalf("고친 선택 파일로 사슬이 내리고 올리지 않았다(rc=%s):\n%s\n%s", rc, strings.Join(calls, "\n"), out)
				}
			})
		}
	}
}

// rollbackGatewayMeasure 는 망이 생기기 전의 판으로 되돌릴 때 그 판 자리의 기본 망(<판 디렉토리에서 점을 뺀 프로젝트>_default)의
// IPv4 게이트웨이를 재는 줄이다 - 게이트웨이마다 한 줄(println)이고 IPv6 줄 · 빈 줄을 거른다.
const rollbackGatewayMeasure = `docker network inspect "$(basename "$PWD" | tr -d .)_default" -f '{{range .IPAM.Config}}{{println .Gateway}}{{end}}' | grep -v -e : -e '^$'`

// netGatewayMeasure 는 fd-update 가 망이 없을 때 만들고 재는 줄이다 - 만들기와 재기가 같은 배포 이름(선택 파일의 FD_PG_INSTANCE)을 쓴다.
const netGatewayMeasure = `fdi=$(sed -n 's/^FD_PG_INSTANCE=//p' /etc/flightdeck/compose.env | tail -n 1) && docker network create "${fdi:-flightdeck}-net" >/dev/null && docker network inspect "${fdi:-flightdeck}-net" -f '{{range .IPAM.Config}}{{println .Gateway}}{{end}}' | grep -v -e : -e '^$'`

// TestRollbackFixesTheTrustBeforeStarting 은 망이 생기기 전의 판으로 되돌리는 문단(fd-update 스킬 · README 「옮긴 뒤 되돌리기」,
// 정본 · 번역본)이 그 판의 기본 망 게이트웨이를 **띄우기 전에** 재 선택 파일의 항목을 고치게 하고, 띄운 뒤 고치기는 놓쳤을 때의
// 복구로만 두는지 문면의 차례로 잠근다. 망 문단은 같은 배포 이름으로 만들고 재며 옛 항목만 바꾸게 하는지 본다.
// ★ 한때 되돌리기 문단은 「올린 뒤 다시 재 고친다」뿐이라, 따르면 고칠 때까지 프록시로 오는 요청이 모두 403 이었다 - 그 판의
// 기본 망은 띄우기 전의 점검(compose run)이 이미 만든다.
func TestRollbackFixesTheTrustBeforeStarting(t *testing.T) {
	type doc struct{ file, head, before, recovery string }
	skill := func(f string) string {
		raw, err := os.ReadFile(filepath.Join(pluginRoot(t), "skills", "fd-update", f))
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	// para 는 글(body)에서 head 로 시작하는 문단(스킬은 그 한 줄, README 는 그 글머리 - 다음 글머리 앞까지)이다.
	para := func(where, body, head string) string {
		_, rest, ok := strings.Cut(body, head)
		if !ok {
			t.Fatalf("%s 에서 %q 문단을 못 찾았다", where, head)
		}
		if i := strings.Index(rest, "\n- "); i >= 0 && strings.HasPrefix(head, "- ") {
			return rest[:i]
		}
		if i := strings.Index(rest, "\n"); i >= 0 && !strings.HasPrefix(head, "- ") {
			return rest[:i]
		}
		return rest
	}
	for _, d := range []doc{
		{"SKILL.ko.md", "**되돌릴 때도 이걸 먼저 물어라.**", "**4 를 돌기 전에**", "이 순서를 놓쳤을 때의 복구"},
		{"SKILL.md", "**Ask this first when rolling back too.**", "**before running step 4**", "the recovery for when this order was missed"},
		{"README.ko.md", "- **옛 판 플러그인으로 되돌리기**", "**`fdc up` 전에**", "이 순서를 놓쳤을 때의 복구"},
		{"README.md", "- **Going back to the old plugin version**", "**before `fdc up`**", "the recovery for when this order was missed"},
	} {
		body := ""
		if strings.HasPrefix(d.file, "SKILL") {
			body = skill(d.file)
		} else {
			body = readmeBody(t, d.file)
		}
		p := para(d.file, body, d.head)
		b, m, r := strings.Index(p, d.before), strings.Index(p, rollbackGatewayMeasure), strings.Index(p, d.recovery)
		if b < 0 || m < 0 || r < 0 || !(b < m && m < r) {
			t.Errorf("%s 의 되돌리기 문단이 「띄우기 전에 → 기본 망 게이트웨이 재기 → 놓쳤을 때의 복구」 차례가 아니다(%d · %d · %d):\n%s", d.file, b, m, r, p)
		}
	}
	for _, d := range []struct{ file, head, only, prune string }{
		{"SKILL.ko.md", "**서버 · 원장 컨테이너가 붙는 망은 고정 이름 external 이다**", "옛 게이트웨이 항목만 잰 값의 `/32` 로 바꾸고 다른 항목은 그대로 둔다", "prune` 으로 지워지지 않았다면"},
		{"SKILL.md", "**The network the server and ledger containers join has a fixed external name**", "replace only that old gateway entry in the selection file's list with the measured value as `/32` and leave the other entries as they are", "unless `docker network prune` or `docker system prune` removed it"},
	} {
		body := skill(d.file)
		if p := para(d.file, body, d.head); !strings.Contains(p, netGatewayMeasure) || !strings.Contains(p, d.only) {
			t.Errorf("%s 의 망 문단이 같은 배포 이름으로 만들고 재거나(%v) 옛 항목만 바꾸게(%v) 하지 않는다:\n%s", d.file, strings.Contains(p, netGatewayMeasure), strings.Contains(p, d.only), p)
		}
		if !strings.Contains(body, d.prune) {
			t.Errorf("%s 가 망이 남는 조건(prune 으로 지워지지 않았다면)을 대지 않는다", d.file)
		}
	}
}

// TestUpdateSkillChainRunsInEveryShell 은 fd-update 의 갱신 사슬(마운트 읽기 → 관문 → 옛 자리에서 내리기 → 새 자리 cd → 올리기)을
// 스킬의 글자 그대로 bash(macOS 면 3.2) · zsh 에서, 대화형 · 비대화형으로 돌린다. 올리기가 새 자리에서 읽은 저장소 마운트 전부로
// 돌고, 마운트를 못 읽으면 아무 compose 도 안 부르는지 잰다.
//
// ★ 사슬의 첫 줄이 `readarray` 였을 때 zsh · bash 3.2 에서 그 줄이 127 로 서서 갱신이 아예 안 됐고(zsh 의 `${R[0]}` 는 비기도
//
//	한다), 시험은 사슬을 글자로만 봐 초록이었다. 그래서 실제로 돌린다.
func TestUpdateSkillChainRunsInEveryShell(t *testing.T) {
	t.Parallel()
	for _, f := range []string{"SKILL.ko.md", "SKILL.md"} {
		chain := updateChain(t, f)
		for _, shell := range skillShells(t) {
			procRun(t, f+"/"+shell.name, func(t *testing.T) {
				r := newProcRig(t, shell, readmeProcs{})
				// 클라이언트 쪽 사본 - 사슬이 읽으면 안 되는 값이다.
				for name, body := range map[string]string{"token": "client-copy", "config.json": `{"url": "http://127.0.0.1:7420", "token": "client-copy"}`} {
					if err := os.WriteFile(r.data(name), []byte(body), 0o600); err != nil {
						t.Fatal(err)
					}
				}
				dst := filepath.Join(r.home, ".claude", "plugins", "cache", "M", "flightdeck", "V")
				if err := os.MkdirAll(dst, 0o700); err != nil {
					t.Fatal(err)
				}
				script := r.sub(chain) + "\necho \"BLOCK_RC=$?\""
				// 도는 서버는 Postgres 원장이고 선택 파일이 그 원장을 고른다 - 이 판의 compose 는 Postgres 배치 하나다. 도는 배치는 같은
				// 선택 파일로 떴다(running.env - 대역 inspect 가 그 파일로 도는 컨테이너를 그린다).
				r.write(r.on(), updatePGSel)
				r.write(filepath.Join(r.state, "running.env"), updatePGSel)
				r.env["FDT_FD_DB"] = updatePGDB
				r.serverUp("oldp", r.old)
				rc, calls, out := r.exec(r.work, script)
				if rc != "0" {
					t.Fatalf("갱신 사슬이 %s 로 섰다:\n%s", rc, out)
				}
				if c := called(calls, "down"); !ran(c, r.old, r.on()) {
					t.Errorf("내리기가 도는 서버의 자리에서 안 돌았다: %q", c)
				}
				// ★ 내리기 전에 새 자리에서 올리기와 **같은 입력**(선택 파일 · 저장소 마운트 · 토큰 · 인증 단계)으로 다음 기동을 렌더하고,
				//   새 판의 fd deploy-diff 가 그 렌더를 도는 컨테이너와 맞댄다.
				render, diff, up := called(calls, "config --format json"), called(calls, deployDiffArgs), called(calls, "up -d --build")
				if !ran(render, dst, r.on()) || calledAt(calls, "config --format json") > calledAt(calls, "down") || !ran(diff, dst, r.on()) || calledAt(calls, deployDiffArgs) > calledAt(calls, "down") {
					t.Errorf("내리기 전에 새 자리 · 선택 파일로 다음 기동을 렌더하고 맞대지 않았다: %q · %q\n%s", render, diff, out)
				}
				if head := func(c string) string { h, _, _ := strings.Cut(c, " ARGS="); return h }; head(render) != head(up) || r.authOf("config --format json") != r.authOf("up -d --build") {
					t.Errorf("맞대기 렌더와 올리기의 입력이 다르다: %q · %q / %q · %q", render, up, r.authOf("config --format json"), r.authOf("up -d --build"))
				}
				// ★ 맞대기는 새 서버와 같은 서비스(flightdeck)의 일회 컨테이너로, 올리기와 같은 uid · gid · 토큰으로 돈다 - FD_TLS=files 면
				//   새 서버의 마운트 · 사용자로 인증서 · 키를 실제로 읽는다(migrate 컨테이너는 그 마운트도 그 사용자도 아니다).
				if u := r.uidOf(deployDiffArgs); u == "" || strings.Contains(u, "<unset>") || u != r.uidOf("up -d --build") || r.authOf(deployDiffArgs) != r.authOf("up -d --build") {
					t.Errorf("맞대기가 올리기와 같은 uid · gid · 토큰으로 안 돌았다: %q · %q / 올리기 %q · %q", u, r.authOf(deployDiffArgs), r.uidOf("up -d --build"), r.authOf("up -d --build"))
				}
				if !strings.Contains(out, "deploy-diff: 같다") {
					t.Errorf("맞대기가 같다고 내지 않았다:\n%s", out)
				}
				if c := called(calls, "up -d --build"); !ran(c, dst, r.on()) || !strings.Contains(c, " REPOS=/repos/one,/repos/two,, ") {
					t.Errorf("올리기가 새 자리 · 읽은 저장소 마운트로 안 돌았다: %q\n%s", c, out)
				}
				if called(calls, "logs --no-log-prefix migrate") != "" {
					t.Errorf("올리기가 됐는데 사슬이 migrate 의 기록을 냈다:\n%s", strings.Join(calls, "\n"))
				}
				// ★ 올리기는 도는 서버의 FD_TOKEN · FD_AUTH 로 뜬다 - 내리기 전에 읽은 값이다. 클라이언트 쪽 사본(~/.flightdeck/token ·
				//   config.json 의 token)은 읽지 않는다(중요: 내린 뒤 그 사본에서 찾아 빈 값 · 옛 값으로 띄웠다).
				if a := r.authOf("up -d --build"); a != "TOKEN=token-of-the-running-server AUTH=<unset>" {
					t.Errorf("올리기가 도는 서버의 토큰 · 인증 단계로 안 떴다: %q", a)
				}
				// ★ 3 의 사전 점검(selfcheck)은 올리기와 같은 uid · gid 로 돈다 - 0700 원장 디렉토리의 주인이 1000 이 아니면 기본 uid 의
				//   점검 컨테이너는 /data 를 못 읽어 정상 원장을 거절한다.
				upUID := r.uidOf("up -d --build")
				if rc, _, out := r.exec(r.work, updateSelfcheck(t, f)+"\necho \"BLOCK_RC=$?\""); rc != "0" || upUID == "" || strings.Contains(upUID, "<unset>") || r.uidOf("selfcheck --migrate-first") != upUID {
					t.Errorf("사전 점검이 올리기와 같은 uid · gid 로 안 돌았다(rc=%s): %q · 올리기 %q\n%s", rc, r.uidOf("selfcheck --migrate-first"), upUID, out)
				}
				// accounts 단계는 루프백 밖 평문으로 뜨지 않는다(서버의 기동 판정) - 도는 배치처럼 신뢰 프록시 뒤에 둔다.
				r.env["FDT_FD_TOKEN"], r.env["FDT_FD_AUTH"] = "", "accounts"
				r.write(r.on(), updatePGSel+updatePGProxy)
				r.serverUp("oldp", r.old)
				rc, _, out = r.exec(r.work, script)
				if a := r.authOf("up -d --build"); rc != "0" || a != "TOKEN= AUTH=accounts" {
					t.Errorf("accounts 단계의 빈 토큰 서버를 그대로 못 올렸다(rc=%s): %q\n%s", rc, a, out)
				}
				// 선택 파일의 FD_AUTH= 줄이 다음 기동의 단계를 정한다 - 도는 서버의 값을 셸로 넘기지 않는다(맞대기 렌더도 같다).
				r.write(r.on(), updatePGSel+updatePGProxy+"FD_AUTH=accounts\n")
				r.serverUp("oldp", r.old)
				rc, calls, out = r.exec(r.work, script)
				if c := called(calls, "up -d --build"); rc != "0" || !ran(c, dst, r.on()) || r.authOf("up -d --build") != "TOKEN= AUTH=<unset>" || r.authOf("config --format json") != "TOKEN= AUTH=<unset>" {
					t.Errorf("FD_AUTH= 줄이 있는 선택 파일에서 사슬이 섰거나 그 파일 · 그 줄로 안 렌더 · 올렸다(rc=%s): %q · %q\n%s", rc, c, r.authOf("up -d --build"), out)
				}
				// ★ 포트 · 마운트 · 원장 환경이 같아도 새 서버가 기동 판정에서 서면 내리지 않는다(deploy-diff 가 렌더 환경으로 서버와 같은
				//   판정을 돈다): FD_TLS=proxy 인데 FD_TRUSTED_PROXY 줄이 빠진 선택 파일, 루프백 밖 평문의 accounts, 짝이 안 맞는 인증서 ·
				//   키(FD_TLS=files - 실제로 읽어 잰다). 거절 코드 · 칸 이름만 낸다 - 처방 글(설정 값 · 경로가 실린다)은 싣지 않는다.
				tlsDir := t.TempDir()
				certA, _ := writeTLSPair(t, tlsDir, "a.example")
				_, keyB := writeTLSPair(t, tlsDir, "b.example")
				for _, tc := range []struct{ name, file, code string }{
					{"신뢰 프록시 줄이 빠졌다", updatePGSel + "FD_TLS=proxy\nFD_AUTH=accounts\n", "기동 판정 거절(tls) - 칸 FD_TLS"},
					{"루프백 밖 평문", updatePGSel + "FD_AUTH=accounts\n", "기동 판정 거절(bind) - 칸 FD_ADDR"},
					{"인증서와 키의 짝이 안 맞는다", updatePGSel + "FD_TLS=files\nFD_TLS_CERT=" + certA + "\nFD_TLS_KEY=" + keyB + "\nFD_AUTH=accounts\n",
						"기동 판정 거절(tls-files) - 칸 FD_TLS_CERT · FD_TLS_KEY"},
				} {
					r.write(r.on(), tc.file)
					r.serverUp("oldp", r.old)
					rc, calls, out = r.exec(r.work, script)
					if rc == "0" || called(calls, "down") != "" || called(calls, "up -d --build") != "" || !strings.Contains(out, tc.code) || !r.exists(filepath.Join(r.state, "up")) {
						t.Errorf("%s: 새 서버가 기동 판정에서 설 렌더인데 사슬이 내리기 전에 서지 않았다(rc=%s):\n%s\n%s", tc.name, rc, strings.Join(calls, "\n"), out)
					}
					if strings.Contains(out, "CIDR") || strings.Contains(out, "평문 HTTP") || strings.Contains(out, tlsDir) {
						t.Errorf("%s: 맞대기가 기동 판정의 처방 글을 냈다 - 코드 · 칸 이름만:\n%s", tc.name, out)
					}
				}
				// ★ 내리기 **전에** 도는 배치와 다음 기동의 렌더를 맞댄다. 어긋나면 옛 서버를 그대로 두고 선다: 도는 서버가 SQLite
				//   원장이다(선택 파일 없음 · 계정 단계 줄만 · Postgres 준비를 .off 로만 마쳤다 - 이 판은 그 원장을 열지 않는다), 렌더가
				//   선다(선택 파일을 꺼 두었다), 또는 렌더가 도는 컨테이너와 게시 포트(주소) · 마운트(원본 · 대상) · 원장 환경에서 다르다 -
				//   다르면 다른 칸의 이름만 대고 값(토큰 · 경로)은 내지 않는다. 한때 FD_DB 글자 · 볼륨 이름만 맞대 게시 주소가 빠진
				//   선택 파일(루프백 묶기를 말없이 푼다) · 다른 원장 기록 자리를 같다고 내리고 올렸다.
				for _, tc := range []struct{ name, db, on, off, running, vol, fail, want string }{
					{"SQLite 서버 · 선택 파일 없음", "/data/fd.db", "", "", "", "", "", "업그레이드: SQLite 원장을 Postgres 로"},
					{"SQLite 서버 · 계정 단계 줄만", "/data/fd.db", "FD_AUTH=accounts\n", "", "", "", "", "업그레이드: SQLite 원장을 Postgres 로"},
					{"SQLite 서버 · 꺼 둔 Postgres 선택 파일", "/data/fd.db", "", updatePGSel, "", "", "", "업그레이드: SQLite 원장을 Postgres 로"},
					{"SQLite 서버 · 켠 Postgres 선택 파일", "", updatePGSel, "", "", "", "", "업그레이드: SQLite 원장을 Postgres 로"},
					{"Postgres 서버 · 선택 파일을 꺼 두었다", updatePGDB, "", updatePGSel, "", "", "", "FD_PG_SERVER_PGPASS_HOST"},
					{"루프백에 게시한 서버 · 게시 주소가 빠진 선택 파일", updatePGDB, updatePGSel, "", updatePGSel + "FD_PUBLISH_ADDR=127.0.0.1:7420\n", "", "", "flightdeck: 게시 포트"},
					{"원장 기록 자리(FD_LEDGER_HOST)가 다르다", updatePGDB, updatePGSel + "FD_LEDGER_HOST=/srv/ledger-b\n", "", updatePGSel + "FD_LEDGER_HOST=/srv/ledger-a\n", "", "", "flightdeck: 마운트 /ledger"},
					{"서버 pgpass 자리가 다르다", updatePGDB, strings.Replace(updatePGSel, "server.pgpass", "server2.pgpass", 1), "", "", "", "", "flightdeck: 마운트 /run/secrets/fd_pg_server_pgpass"},
					{"렌더가 다른 DB", updatePGDB, updatePGSel + "FD_PG_DATABASE=other\n", "", "", "", "", "flightdeck: 환경 FD_DB"},
					{"렌더가 다른 볼륨", updatePGDB, updatePGSel + "FD_PG_INSTANCE=other\n", "", "", "", "", "db: 마운트 /var/lib/postgresql/data"},
					{"도는 db 의 볼륨이 다르다", updatePGDB, updatePGSel, "", "", "other-pgdata", "", "db: 마운트 /var/lib/postgresql/data"},
					{"db 조회가 실패한다", updatePGDB, updatePGSel, "", "", "", "service=db$", ""},
					{"도는 컨테이너 inspect 가 실패한다", updatePGDB, updatePGSel, "", "", "", "^inspect flightdeck dbid", ""},
					{"렌더가 실패한다", updatePGDB, updatePGSel, "", "", "", "config --format json", ""},
					{"맞대기가 못 돈다", updatePGDB, updatePGSel, "", "", "", "deploy-diff", "다음 기동|the next start"},
				} {
					_ = os.Remove(r.on())
					_ = os.Remove(r.off())
					if tc.on != "" {
						r.write(r.on(), tc.on)
					}
					if tc.off != "" {
						r.write(r.off(), tc.off)
					}
					if tc.running != "" {
						r.write(filepath.Join(r.state, "running.env"), tc.running)
					}
					r.env["FDT_FD_DB"] = tc.db
					if tc.vol != "" {
						r.env["FDT_PGVOL"] = tc.vol
					}
					if tc.fail != "" {
						r.env["FDT_FAIL"] = tc.fail
					}
					r.serverUp("oldp", r.old)
					rc, calls, out = r.exec(r.work, script)
					delete(r.env, "FDT_PGVOL")
					delete(r.env, "FDT_FAIL")
					r.write(filepath.Join(r.state, "running.env"), updatePGSel)
					said := slices.ContainsFunc(strings.Split(tc.want, "|"), func(w string) bool { return strings.Contains(out, w) }) // ko | en
					if rc == "0" || called(calls, "down") != "" || called(calls, "up -d --build") != "" || !said || !r.exists(filepath.Join(r.state, "up")) {
						t.Errorf("%s: 사슬이 내리기 전에 서지 않았거나 다른 칸을 대지 않았다(rc=%s):\n%s\n%s", tc.name, rc, strings.Join(calls, "\n"), out)
					}
					if strings.Contains(out, "token-of-the-running-server") || strings.Contains(out, "/srv/ledger-") {
						t.Errorf("%s: 맞대기가 값(서버 토큰 · 경로)을 냈다:\n%s", tc.name, out)
					}
				}
				_ = os.Remove(r.off())
				r.env["FDT_FD_DB"] = updatePGDB
				// ★ 빈 토큰 관문은 다음 기동의 실효 단계로 잰다(composeNextAuth): 도는 서버가 accounts 여도 선택 파일의 FD_AUTH= 줄(마지막
				//   줄)이 transition 이거나 비었으면 내리기 전에 선다 - 내린 뒤의 기동은 그 줄로 뜬다.
				for _, file := range []string{"FD_AUTH=transition\n", "FD_AUTH=\n", "FD_AUTH=accounts\nFD_AUTH=transition\n"} {
					r.write(r.on(), file)
					r.serverUp("oldp", r.old)
					rc, calls, out = r.exec(r.work, script)
					if rc == "0" || len(composeCalls(calls)) != 0 || !strings.Contains(out, "FD_TOKEN") {
						t.Errorf("빈 토큰 accounts 서버 · 선택 파일 %q: 사슬이 내리기 전에 서지 않았다(rc=%s):\n%s\n%s", file, rc, strings.Join(calls, "\n"), out)
					}
				}
				_ = os.Remove(r.on())
				delete(r.env, "FDT_FD_AUTH")
				for _, tok := range []string{"", " \t "} { // 공백뿐도 빈 것이다 - 서버는 그 값으로 기동을 거절한다
					r.env["FDT_FD_TOKEN"] = tok
					r.serverUp("oldp", r.old)
					rc, calls, out = r.exec(r.work, script)
					if rc == "0" || len(composeCalls(calls)) != 0 || !strings.Contains(out, "FD_TOKEN") {
						t.Errorf("도는 서버의 FD_TOKEN 이 %q 인데 사슬이 내리기 전에 서지 않았다(rc=%s):\n%s\n%s", tok, rc, strings.Join(calls, "\n"), out)
					}
				}
				delete(r.env, "FDT_FD_TOKEN")
				r.write(r.on(), updatePGSel)
				// ★ 올리기가 서면(migrate 가 되돌리기 창 · 증분 실패로 섰다) 사슬이 새 자리의 migrate 기록으로 그 사유를 보이고 실패로
				//   끝난다 - `up -d` 는 「migrate 가 성공하지 않았다」만 말한다.
				r.serverUp("oldp", r.old)
				r.env["FDT_UP_CREATE_ONLY"] = "1"
				rc, calls, out = r.exec(r.work, script)
				delete(r.env, "FDT_UP_CREATE_ONLY")
				if c := called(calls, "logs --no-log-prefix migrate"); rc == "0" || !ran(c, dst, r.on()) {
					t.Errorf("올리기가 섰는데 사슬이 새 자리에서 migrate 의 기록을 보이지 않았거나 성공으로 끝났다(rc=%s): %q\n%s", rc, c, out)
				}
				// 서버가 없으면(마운트를 못 읽는다) 아무것도 내리지도 올리지도 않는다.
				_ = os.Remove(filepath.Join(r.state, "created"))
				_ = os.Remove(filepath.Join(r.state, "up"))
				rc, calls, out = r.exec(r.work, script)
				if rc == "0" || len(composeCalls(calls)) != 0 {
					t.Errorf("마운트를 못 읽었는데 사슬이 compose 를 불렀다(rc=%s):\n%s\n%s", rc, strings.Join(calls, "\n"), out)
				}
				// 공백이 든 저장소 경로는 한 경로다 - docker 가 낸 한 줄이 슬롯 하나로 간다.
				r.serverUp("oldp", r.old)
				r.env["FDT_MOUNTS"] = "/repos/team one\n/repos/two"
				rc, calls, out = r.exec(r.work, script)
				if c := called(calls, "up -d --build"); rc != "0" || !strings.Contains(c, " REPOS=/repos/team one,/repos/two,, ") {
					t.Errorf("공백 경로가 올리기에 한 경로로 안 넘어갔다(rc=%s): %q\n%s", rc, c, out)
				}
				// ★ 내리기 **전에** 서는 자리들: 조회(라벨 · 마운트 · 서버 env · 덤프)가 실패하거나, 마운트가 없거나 넷을 넘는다. 어느
				//   것이든 docker 의 빈 출력을 「없다 · 섰다」로 읽고 지나가면 다른 자리 · 다른 프로젝트를 내리거나 마운트를 잃는다.
				for _, tc := range []struct{ name, mounts, fail string }{
					{"라벨 조회가 실패한다", "", "Labels"},
					{"마운트 조회가 실패한다", "", "Mounts"},
					{"서버 env 조회가 실패한다", "", "Config.Env"},
					{"덤프 조회가 실패한다", "", "^ps -q --filter label=com.docker.compose.service=db-backup"},
					{"마운트가 없다", "-", ""},
					{"마운트가 넷을 넘는다", "/r/1\n/r/2\n/r/3\n/r/4\n/r/5", ""},
				} {
					r.serverUp("oldp", r.old)
					delete(r.env, "FDT_MOUNTS")
					r.env["FDT_FAIL"] = tc.fail
					switch tc.mounts {
					case "":
					case "-":
						r.env["FDT_MOUNTS"] = ""
					default:
						r.env["FDT_MOUNTS"] = tc.mounts
					}
					rc, calls, out = r.exec(r.work, script)
					if rc == "0" || len(composeCalls(calls)) != 0 {
						t.Errorf("%s: 사슬이 서지 않고 compose 를 불렀다(rc=%s):\n%s\n%s", tc.name, rc, strings.Join(calls, "\n"), out)
					}
				}
			})
		}
	}
}

// TestTokenGateReadsTheNextStartMode 는 fdwhere(README 정본 · 번역본)와 fd-update 의 내리기 줄이 빈 토큰 관문을 한 글자
// (composeNextAuth + composeTokenGate)로 쓰고, 그 관문이 도는 서버의 값이 아니라 다음 기동의 실효 인증 단계로 잰다는 것이다: 선택
// 파일에 FD_AUTH= 줄이 있으면 그 마지막 값(빈 값이면 기본 transition), 없으면 도는 서버의 값. fdwhere 를 사람이 붙여 넣는 셸로 돌린다
// (fd-update 사슬의 같은 갈래는 TestUpdateSkillChainRunsInEveryShell).
//
// ★ 한때 관문은 도는 서버의 FD_AUTH 로 쟀다 - 빈 토큰 accounts 서버에서 선택 파일을 transition 으로 고친(또는 빈 FD_AUTH= 줄) 채
// 갱신하면 관문을 지나 내린 뒤, 공용 토큰 없이 transition 으로 뜨려 들었다.
func TestTokenGateReadsTheNextStartMode(t *testing.T) {
	t.Parallel()
	gate := composeTokenGate
	for _, f := range []string{"README.ko.md", "README.md"} {
		text, _ := pasteSection(t, f, map[string]string{"README.ko.md": "\n## Postgres 원장\n", "README.md": "\n## Postgres ledger\n"}[f], 12)
		_, fdwhere, _ := strings.Cut(text, "\nfdwhere() {\n")
		fdwhere, _, _ = strings.Cut(fdwhere, "\n}\n")
		if !strings.Contains(fdwhere, gate) || strings.Contains(readmeBody(t, f), `"$fdauth" != accounts`) {
			t.Errorf("%s 의 fdwhere 가 빈 토큰 관문을 composeTokenGate 한 글자로 쓰지 않는다(또는 도는 서버의 값으로 재는 줄이 남았다)", f)
		}
	}
	for _, f := range []string{"SKILL.ko.md", "SKILL.md"} {
		raw, err := os.ReadFile(filepath.Join(pluginRoot(t), "skills", "fd-update", f))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(updateChain(t, f), gate) || strings.Contains(string(raw), `"$fdauth" != accounts`) {
			t.Errorf("fd-update/%s 의 내리기 줄이 빈 토큰 관문을 composeTokenGate 한 글자로 쓰지 않는다", f)
		}
	}
	for _, readme := range []string{"README.ko.md", "README.md"} {
		procs := loadReadmeProcs(t, readme)
		for _, shell := range pasteShells(t) {
			procRun(t, readme+"/"+shell.name, func(t *testing.T) {
				for _, tc := range []struct {
					name, file string
					pass       bool
				}{
					{"줄이 없으면 도는 서버의 accounts", "", true},
					{"줄이 accounts", "FD_AUTH=accounts\n", true},
					{"줄이 transition", "FD_AUTH=transition\n", false},
					{"줄이 비었다", "FD_AUTH=\n", false},
					{"마지막 줄이 비었다", "FD_AUTH=accounts\nFD_AUTH=\n", false},
				} {
					r := newProcRig(t, shell, procs)
					r.serverUp("p1", r.work)
					r.env["FDT_FD_TOKEN"], r.env["FDT_FD_AUTH"] = "", "accounts"
					if tc.file != "" {
						r.write(r.on(), tc.file)
					}
					rc, _, out := r.run(r.work, "", "(\n  fdwhere\n)")
					if (rc == "0") != tc.pass || (!tc.pass && !strings.Contains(out, "FD_TOKEN")) {
						t.Errorf("빈 토큰 accounts 서버 · %s: fdwhere rc=%s (지날 것 %v)\n%s", tc.name, rc, tc.pass, out)
					}
				}
			})
		}
	}
}

// boardReinstallHead 는 fd-update 갱신 사슬의 첫 줄이다 - 보드를 쓰는 머신이면 새 판 자리의 board/install.sh 로 보드를 다시 설치한다.
var boardReinstallHead = regexp.MustCompile(`^\[ ! -d ~/\.config/flightdeck-board \] \|\| ~/\.claude/plugins/cache/<[^>\n]+>/flightdeck/<[^>\n]+>/board/install\.sh &&\n`)

// TestUpdateSkillReinstallsTheBoardFirst 는 fd-update 의 갱신 사슬이 보드를 **컨테이너보다 먼저** 다시 설치하고, 올린 뒤 떠 있는 보드를
// `--check` 로 다시 재는지 스킬의 글자 그대로 돌려 잰다. 보드 설치가 서면(BOARD_INSTALL_FAILED) 아무 compose 도 부르지 않는다.
//
// ★ 순서가 섞인 판의 몫이다(배포 순서: 두 철자를 읽는 쪽을 먼저). 새 서버 · 새 훅이 새 이름(status:human*)을 쓰기 시작한 뒤에 보드를
//
//	다시 설치하면, 그 사이 옛 보드가 사람 차례 카드를 「대기」에 두고 수신함에서 놓친다. 새 보드는 옛 이름도 읽어 옛 서버 곁에서 돌아도
//	된다.
func TestUpdateSkillReinstallsTheBoardFirst(t *testing.T) {
	t.Parallel()
	for _, f := range []string{"SKILL.ko.md", "SKILL.md"} {
		chain := updateChain(t, f)
		shell := skillShells(t)[len(pasteShells(t))] // 비대화형 bash
		procRun(t, f, func(t *testing.T) {
			r := newProcRig(t, shell, readmeProcs{})
			dst := filepath.Join(r.home, ".claude", "plugins", "cache", "M", "flightdeck", "V")
			if err := os.MkdirAll(filepath.Join(dst, "board"), 0o700); err != nil {
				t.Fatal(err)
			}
			// 대역 install.sh - 부른 인자를 docker 기록과 같은 파일에 남긴다(차례를 한 줄로 잰다).
			linkTool(t, filepath.Join(dst, "board", "install.sh"),
				"#!/bin/sh\necho \"BOARD $*\" >> \"$FDT_LOG\"\n[ -z \"${FDT_BOARD_FAIL-}\" ] || { echo BOARD_INSTALL_FAILED >&2; exit 1; }\necho BOARD_READY\n")
			script := r.sub(chain) + "\necho \"BLOCK_RC=$?\""
			at := func(calls []string, pred func(string) bool) int {
				for i, c := range calls {
					if pred(c) {
						return i
					}
				}
				return -1
			}
			isCompose := func(c string) bool { return strings.Contains(c, " ARGS=compose ") }
			r.write(r.on(), updatePGSel) // 도는 서버는 Postgres 원장이다(TestUpdateSkillChainRunsInEveryShell)
			r.write(filepath.Join(r.state, "running.env"), updatePGSel)
			r.env["FDT_FD_DB"] = updatePGDB
			// 보드를 안 쓰는 머신(설정 자리가 없다)은 보드를 건드리지 않는다.
			r.serverUp("oldp", r.old)
			rc, calls, out := r.exec(r.work, script)
			if rc != "0" || at(calls, func(c string) bool { return strings.HasPrefix(c, "BOARD") }) >= 0 {
				t.Fatalf("보드 없는 머신에서 사슬이 섰거나 보드를 불렀다(rc=%s):\n%s\n%s", rc, strings.Join(calls, "\n"), out)
			}
			if err := os.MkdirAll(filepath.Join(r.home, ".config", "flightdeck-board"), 0o700); err != nil {
				t.Fatal(err)
			}
			r.serverUp("oldp", r.old)
			rc, calls, out = r.exec(r.work, script)
			install := at(calls, func(c string) bool { return c == "BOARD " })
			check := at(calls, func(c string) bool { return c == "BOARD --check" })
			first := at(calls, isCompose)
			up := at(calls, func(c string) bool { return isCompose(c) && strings.HasSuffix(c, " up -d --build") })
			if rc != "0" || install < 0 || first < 0 || install > first || up < 0 || check < up {
				t.Fatalf("보드 다시 설치가 compose 보다 먼저 · 확인이 올리기 뒤가 아니다(rc=%s, 설치 %d · 첫 compose %d · 올리기 %d · 확인 %d):\n%s\n%s",
					rc, install, first, up, check, strings.Join(calls, "\n"), out)
			}
			// 보드 설치가 서면 내리지도 올리지도 않는다.
			r.serverUp("oldp", r.old)
			r.env["FDT_BOARD_FAIL"] = "1"
			rc, calls, out = r.exec(r.work, script)
			if rc == "0" || len(composeCalls(calls)) != 0 {
				t.Fatalf("보드 설치가 섰는데 사슬이 compose 를 불렀다(rc=%s):\n%s\n%s", rc, strings.Join(calls, "\n"), out)
			}
		})
	}
}

// TestReadmeQuotesTheLedgerUnassignedLine 은 README(ko · en)의 Postgres 이관 전 확인이 board-convention 이 실제로 내는 줄 머리
// (ledgerUnassignedHead - 바꾸기 전 원장 전체의 담당자 없는 사람 차례 행)를 글자 그대로 인용하는지 본다. 가상 적용 뒤의 열린 카드 수
// (「남은 열린 카드」)로 재면 그 행이 원장에 남아도 0 이 나온다.
func TestReadmeQuotesTheLedgerUnassignedLine(t *testing.T) {
	for _, f := range []string{"README.ko.md", "README.md"} {
		b, err := os.ReadFile(filepath.Join("..", "..", "..", f))
		if err != nil {
			t.Fatal(err)
		}
		if want := "「" + ledgerUnassignedHead + "N」"; !strings.Contains(string(b), want) {
			t.Errorf("%s 가 %q 를 인용하지 않는다", f, want)
		}
	}
}

// TestReadmeSQLiteLastSentenceNamesTheRaiseException 은 README(ko · en)의 「`sqlite-last` 는 사본을 올리는 데만 쓴다」 문장이 기본
// 경로(원장이 22 가 아니면 서버로 띄우지 않는다)와 그 예외(원본을 올려도 된다고 고른 복구 `raise_original=yes` 만 그 판으로 띄운다)를
// 한 문장에 함께 적는지 본다. 예외 없이 「띄우지 않는다」고만 쓰면 옛 서버 복구의 raise_original=yes 갈래와 어긋난다.
func TestReadmeSQLiteLastSentenceNamesTheRaiseException(t *testing.T) {
	for _, tc := range []struct{ f, head, end, base string }{
		{"README.ko.md", "`sqlite-last` 는 여기서 사본을 올리는 데만 쓴다", "다. ", "기본으로는"},
		{"README.md", "`sqlite-last` is used here only to raise the copy", ". ", "by default"},
	} {
		b, err := os.ReadFile(filepath.Join("..", "..", "..", tc.f))
		if err != nil {
			t.Fatal(err)
		}
		_, rest, ok := strings.Cut(string(b), tc.head)
		sentence, _, ended := strings.Cut(rest, tc.end)
		if !ok || !ended {
			t.Fatalf("%s 에 %q 로 시작해 끝나는 문장이 없다", tc.f, tc.head)
		}
		if !strings.Contains(sentence, tc.base) || !strings.Contains(sentence, "`raise_original=yes`") {
			t.Errorf("%s 의 sqlite-last 문장이 기본 경로(%q)와 raise_original=yes 예외를 함께 적지 않는다:%s", tc.f, tc.base, sentence)
		}
	}
}

// TestREADMEChunksRunInDocumentOrder 는 README(정본 · 번역본)의 덩이를 문서에 **나온 차례대로** 한 셸에 이어 붙여 돌린다: 준비
// 덩이(1~5 - 셸 함수 정의까지)부터 업그레이드 덩이까지의 블록을 차례로 걷되, 그 자리에 닿았을 때만 도는 갈래 블록(처음 띄우기 ·
// 옛 서버 복구 · 사본 판올림)은 건너뛴다 - 갈래로 분류하지 않은 블록이 그 사이에 있으면 선다. 준비 뒤에 이 판의 자리로 cd 한다.
// 길은 준비 → 업그레이드 1(fdwhere) → 업그레이드 덩이(사본이 판 21 이라 5 의 예행에서 선다)이고, 이어 사본만 sqlite-last 의 fd 로
// 올리는 한 줄 → 업그레이드 덩이 다시(끝까지 간다). 블록을 이름으로 찾아 시험이 정한 차례로 잇지 않는다 - fdwhere 블록이 업그레이드
// 덩이 뒤로 가면 덩이가 1 의 값 없이 돌아 빨강이다. 다른 절의 함수를 미리 넣지 않는다.
//
// ★ 한때 시험은 관리 명령 절의 srvsql 을 미리 넣고 덩이마다 새 셸로 재서, 문서 순서로 붙여 넣으면 6 이 정의 없는 srvsql 에서
// 서는 것, sqlite-last 한 줄이 셸의 자리를 체크아웃 안으로 옮겨 다시 붙여 넣은 덩이가 다른 자리에서 짓는 것을 가렸다.
func TestREADMEChunksRunInDocumentOrder(t *testing.T) {
	t.Parallel()
	for _, readme := range []string{"README.ko.md", "README.md"} {
		procs := loadReadmeProcs(t, readme)
		for _, shell := range pasteShells(t) {
			procRun(t, readme+"/"+shell.name, func(t *testing.T) {
				r := newProcRig(t, shell, procs)
				r.write(r.data("fd.db"), "v21")
				r.serverUp("oldp", r.old)
				mark := func(name string) string {
					return "\necho \"" + name + "_RC=$?\"; echo 'MARK " + name + "' >> \"$FDT_LOG\"\n"
				}
				chunk := func(name string) string {
					body := r.sub(procs.upgrade) + "\n"
					if !strings.Contains(body, "\n)\n") {
						t.Fatalf("업그레이드 덩이가 `)` 줄로 닫히는 부분 셸이 아니다")
					}
					return strings.Replace(body, "\n)\n", "\n)"+mark(name), 1)
				}
				script, between := "", false
				for _, b := range procs.blocks {
					switch {
					case b == procs.prep:
						script += r.sub(b) + mark("PREP") + "cd '" + r.work + "' || exit 99\n"
						between = true
					case strings.TrimSpace(b) == "fdwhere":
						script += "fdwhere" + mark("WHERE")
					case b == procs.upgrade:
						script += chunk("FIRST")
						between = false
					case b == procs.recover || b == procs.raise || strings.Contains(b, "mv -n /etc/flightdeck/compose.env.off "):
						// 갈래 블록이다 - 그 자리에 닿았을 때만 돈다(옛 서버 복구 · 사본 판올림 · 처음 띄우기).
					case between:
						t.Fatalf("준비와 업그레이드 덩이 사이에 갈래로 분류하지 않은 블록이 있다 - 문서 순서의 길에 넣을지 정한다:\n%s", b)
					}
				}
				script += r.sub(procs.raise) + mark("RAISE") + "echo \"PWD_AFTER_RAISE=$PWD\"\n" +
					chunk("AGAIN") + "echo \"BLOCK_RC=$?\""
				_, calls, out := r.exec(r.work, script)
				for name, want := range map[string]string{"PREP": "0", "WHERE": "0", "FIRST": "1", "RAISE": "0", "AGAIN": "0"} {
					if m := regexp.MustCompile(name + `_RC=(\d+)`).FindStringSubmatch(out); m == nil || m[1] != want {
						t.Errorf("%s 의 종료 코드가 %v 다 - %s 여야 한다", name, m, want)
					}
				}
				if !strings.Contains(out, "원본이 SQLite 판 21 이다") {
					t.Errorf("판 21 사본에서 첫 덩이가 5 의 예행으로 서지 않았다")
				}
				// ★ sqlite-last 한 줄은 부분 셸이다 - 이 셸의 자리(이 판)를 체크아웃 안으로 옮기지 않는다.
				if !strings.Contains(out, "PWD_AFTER_RAISE="+r.work+"\n") {
					t.Errorf("sqlite-last 한 줄이 이 셸의 자리를 바꿨다")
				}
				raised := slices.Index(calls, "MARK RAISE")
				if raised < 0 {
					t.Fatalf("sqlite-last 한 줄의 표가 기록에 없다:\n%s\n%s", strings.Join(calls, "\n"), out)
				}
				checkout := filepath.Join(r.home, "flightdeck-sqlite-last")
				var goCalls []string
				for _, c := range calls {
					if strings.HasPrefix(c, "GO ") {
						goCalls = append(goCalls, c)
					}
				}
				if len(goCalls) != 1 || goCalls[0] != "GO PWD="+filepath.Join(checkout, "server")+" ARGS=run ./cmd/fd migrate --db "+r.data("fd-move.db") {
					t.Errorf("사본 판올림이 sqlite-last 체크아웃의 server 에서 사본 하나로 돌지 않았다: %q", goCalls)
				}
				again := composeCalls(calls[raised:])
				if c := called(again, "build"); !ran(c, r.work, r.off()) {
					t.Errorf("다시 붙여 넣은 덩이가 이 판의 자리에서 짓지 않았다: %q", c)
				}
				if c := called(again, "-c exec psql -X -v ON_ERROR_STOP=1 -d \"$FD_DB\" \"$@\" sh"); c == "" {
					t.Errorf("6 이 준비 5 의 srvsql 로 서버 계정을 재지 않았다:\n%s", strings.Join(again, "\n"))
				}
				if r.read(r.data("fd-move.db")) != "v22" || !r.exists(r.data("fd.db.moved-to-postgres")) || !r.exists(r.on()) || r.exists(r.off()) {
					t.Errorf("문서 순서로 이은 업그레이드가 올린 사본을 옮겨 켜지 않았다")
				}
				if t.Failed() {
					t.Logf("기록:\n%s\n출력:\n%s", strings.Join(calls, "\n"), out)
				}
				// 같은 한 줄을 다시 돌려도(체크아웃이 이미 있다) 다시 받지 않고 태그만 읽는다.
				rc, calls, out := r.exec(r.work, r.sub(procs.defs)+"\n"+r.sub(procs.raise)+"\necho \"BLOCK_RC=$?\"")
				var clones int
				for _, c := range calls {
					if strings.HasPrefix(c, "GIT ") && strings.Contains(c, " ARGS=clone ") {
						clones++
					}
				}
				if rc != "0" || clones != 0 || !slices.Contains(calls, "GIT PWD="+checkout+" ARGS=fetch -q --tags origin") {
					t.Errorf("체크아웃이 있는데 sqlite-last 한 줄이 다시 받았거나 태그를 다시 읽지 않았다(rc=%s):\n%s\n%s", rc, strings.Join(calls, "\n"), out)
				}
			})
		}
	}
}
