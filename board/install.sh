#!/usr/bin/env bash
# 보드를 이 맥의 launchd 서비스로 올린다(다시 부르면 새 설정 · 새 경로로 다시 올린다).
#
#   board/install.sh            plist 를 쓰고 bootout → bootstrap, /healthz 가 200 이면 BOARD_READY 한 줄(끝 칸 fd= 는 보드가 fd 를 읽는 주체)
#   board/install.sh --print    plist 만 stdout 으로(아무것도 안 바꾼다)
#   board/install.sh --check    다시 올리지 않고 떠 있는 보드의 /healthz 만 설치와 같은 판정으로 잰다(BOARD_READY · BOARD_INSTALL_FAILED).
#                               fd-update 가 컨테이너를 올린 뒤 부른다 - 보드는 컨테이너보다 먼저 다시 설치한다
#   board/install.sh --uninstall
#
# 설정은 환경 변수로 받아 plist 에 적는다(README 「설정」). 안 주면 지금 돌고 있는 plist 의 값을 이어받고,
# 그것도 없으면 기본값이다. 다시 설치할 때 기계별 값을 잃지 않게.
#   BOARD_PORT(7430, serve 가 가리킴) · BOARD_LOCAL_PORT(7431, 에이전트 · 로컬 확인용) · BOARD_PROJECT · BOARD_FILE_ROOTS · BOARD_LINKS · BOARD_HOSTS · FD_CONFIG
#   BOARD_TAILNET · BOARD_PREVIEW_PORTS · BOARD_AUTH(~/.config/flightdeck-board/auth.json)
#   BOARD_TS_PORT(37430): BOARD_HOSTS 가 비면 tailscale 이름과 이 포트로 「<이름>:<포트>」를 만든다
#   BOARD_OWNER_LOGIN: 접근 설정 파일이 새로 생길 때 넣을 소유자 tailnet 로그인(없으면 이 기계 tailscale 사용자).
#     로그인 · 비밀은 저장소 밖 0600 파일에만 쓰고 화면에 찍지 않는다.
#   BOARD_LABEL(com.<사용자>.flightdeck-board) · BOARD_PYTHON(/usr/bin/python3)
#   FD_BOARD_REQUIRE_DEVICE=1: 전환 점검. 보드가 fd 를 기기 토큰(fd login)으로 읽지 않으면 BOARD_READY 를 내지 않는다
#     (plist 에는 안 적는다 - 이 설치 한 번의 점검이다). fd 가 계정 단계(accounts)면 이 변수 없이도 그렇다.
#
# tailscale serve 는 건드리지 않는다(공유 설정). 경로가 없으면 칠 명령만 알려 준다.
set -euo pipefail

here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd -P)"
label="${BOARD_LABEL:-com.$(id -un).flightdeck-board}"
plist="$HOME/Library/LaunchAgents/$label.plist"
py="${BOARD_PYTHON:-/usr/bin/python3}"
log="$HOME/Library/Logs/flightdeck-board.log"
# hztries 는 보드가 /healthz 에 답하기를 기다리며 묻는 횟수다(0.2초 간격, 약 10초) - 아래 판정 덩이가 쓴다. 시험은 이 수를 줄여 그 수로 잰다.
hztries=50
mode="${1:-install}"

if [ "$(uname -s)" != "Darwin" ]; then
  echo "BOARD_INSTALL_REFUSED: launchd 는 macOS 만. 다른 OS 는 손으로: $py -I $here/board.py (환경 변수는 README 「설정」)" >&2
  exit 2
fi

if [ "$mode" = "--uninstall" ]; then
  launchctl bootout "gui/$(id -u)/$label" 2>/dev/null || true
  rm -f "$plist"
  echo "BOARD_UNINSTALLED $label"
  exit 0
fi

# 지금 plist 의 값(있으면) -> 안 준 변수의 기본.
prev() { [ -f "$plist" ] && /usr/libexec/PlistBuddy -c "Print :EnvironmentVariables:$1" "$plist" 2>/dev/null || true; }
port="${BOARD_PORT:-$(prev BOARD_PORT)}"; port="${port:-7430}"
lport="${BOARD_LOCAL_PORT:-$(prev BOARD_LOCAL_PORT)}"; lport="${lport:-7431}"
project="${BOARD_PROJECT-$(prev BOARD_PROJECT)}"
roots="${BOARD_FILE_ROOTS:-$(prev BOARD_FILE_ROOTS)}"
links="${BOARD_LINKS:-$(prev BOARD_LINKS)}"
fdcfg="${FD_CONFIG:-$(prev FD_CONFIG)}"
hosts="${BOARD_HOSTS:-$(prev BOARD_HOSTS)}"
tailnet="${BOARD_TAILNET:-$(prev BOARD_TAILNET)}"
pports="${BOARD_PREVIEW_PORTS-$(prev BOARD_PREVIEW_PORTS)}"
auth="${BOARD_AUTH:-$(prev BOARD_AUTH)}"; auth="${auth:-$HOME/.config/flightdeck-board/auth.json}"
ts_json=""
command -v tailscale >/dev/null 2>&1 && ts_json="$(tailscale status --json 2>/dev/null || true)"
ts_name="$(printf '%s' "$ts_json" | "$py" -I -c 'import json,sys; print(json.load(sys.stdin)["Self"]["DNSName"].rstrip("."))' 2>/dev/null || true)"
[ -z "$hosts" ] && [ -n "$ts_name" ] && hosts="$ts_name:${BOARD_TS_PORT:-37430}"
[ -z "$tailnet" ] && [ -n "$ts_name" ] && tailnet="${ts_name#*.}"

render() {
  LABEL="$label" PY="$py" BOARD="$here/board.py" LOG="$log" \
  E_BOARD_PORT="$port" E_BOARD_LOCAL_PORT="$lport" E_BOARD_PROJECT="$project" E_BOARD_FILE_ROOTS="$roots" E_BOARD_LINKS="$links" \
  E_BOARD_HOSTS="$hosts" E_FD_CONFIG="$fdcfg" E_BOARD_TAILNET="$tailnet" E_BOARD_PREVIEW_PORTS="$pports" \
  E_BOARD_AUTH="$auth" \
  "$py" -I -c '
import os, plistlib, sys
env = {k[2:]: v for k, v in os.environ.items() if k.startswith("E_") and v}
sys.stdout.buffer.write(plistlib.dumps({
    "Label": os.environ["LABEL"],
    "ProgramArguments": [os.environ["PY"], "-I", os.environ["BOARD"]],
    "EnvironmentVariables": env,
    "RunAtLoad": True, "KeepAlive": True, "ThrottleInterval": 10,
    "StandardErrorPath": os.environ["LOG"], "StandardOutPath": os.environ["LOG"],
}))'
}

if [ "$mode" = "--print" ]; then
  render
  exit 0
fi

owners="-"
if [ "$mode" != "--check" ]; then
mkdir -p "$(dirname "$plist")" "$(dirname "$log")"

# 접근 설정: 없으면 만든다(무작위 비밀 + 소유자 로그인), 있으면 비밀은 그대로 두고 로그인이 비었을 때만 채운다.
( umask 077; mkdir -p "$(dirname "$auth")" )
owners="$(TS_JSON="$ts_json" OWNER="${BOARD_OWNER_LOGIN:-}" AUTH="$auth" "$py" -I -c '
import json, os, secrets
path = os.environ["AUTH"]
try:
    a = json.load(open(path))
except (OSError, ValueError):
    a = {}
if not isinstance(a.get("secret"), str) or len(a["secret"]) < 32:
    a["secret"] = secrets.token_urlsafe(32)
login = os.environ.get("OWNER", "").strip()
if not login and os.environ.get("TS_JSON"):
    try:
        d = json.loads(os.environ["TS_JSON"])
        login = d["User"][str(d["Self"]["UserID"])]["LoginName"]
    except (ValueError, KeyError):
        login = ""
if not a.get("owner_logins") and login:
    a["owner_logins"] = [login]
fd = os.open(path + ".tmp", os.O_WRONLY | os.O_CREAT | os.O_TRUNC, 0o600)
with os.fdopen(fd, "w") as f:
    json.dump(a, f)
os.replace(path + ".tmp", path)
print(len(a.get("owner_logins") or []))')"
if [ "$owners" = "0" ] && [ -n "$hosts" ]; then
  echo "주의: $auth 에 소유자 로그인이 없어 tailnet 요청은 모두 403. BOARD_OWNER_LOGIN=<로그인> 으로 다시 부르거나 파일의 owner_logins 에 넣는다" >&2
fi
tmp="$(mktemp "$plist.XXXXXX")"
render >"$tmp"
plutil -lint "$tmp" >/dev/null
mv "$tmp" "$plist"
launchctl bootout "gui/$(id -u)/$label" 2>/dev/null || true
# bootout 은 비동기라 곧바로 bootstrap 하면 「이미 있음」(5)으로 진다. 빠질 때까지 잠깐 기다린다.
for _ in $(seq 1 50); do launchctl print "gui/$(id -u)/$label" >/dev/null 2>&1 || break; sleep 0.1; done
launchctl bootstrap "gui/$(id -u)" "$plist"
fi

# 보드 /healthz 를 **한 응답으로** 판정한다(아래 hzjudge): 상태 숫자 · fd 주체 · 인증 단계 · fd 실패 갈래가 다 같은 응답에서 온다 -
# 첫 조회가 200 인데 둘째 조회가 실패해 주체만 unknown 으로 바뀌는 틈이 없다. 판정은 갈래 이름만 낸다(토큰 · 주소 · 계정 없음).
hzjudge='
import json, re, sys
raw = sys.stdin.read()
body, _, code = raw.rpartition("\n")
code = code.strip() if re.fullmatch(r"[0-9]{3}", code.strip()) else "000"
def name(v):
    return v if isinstance(v, str) and re.fullmatch(r"[a-z][a-z0-9_]{0,39}", v) else None
try:
    d = json.loads(body)
except ValueError:
    d = None
if not isinstance(d, dict):
    print(code, "unreadable", "unknown", "unknown", "-", "-", "-")
else:
    print(code, "read", name(d.get("fd_principal")) or "unknown", name(d.get("fd_auth_mode")) or "unknown", name(d.get("fd_error")) or "-",
          name(d.get("fd_whoami_error")) or "-", name(d.get("convention")) or "-")'
hz=""
for _ in $(seq 1 "$hztries"); do
  hz="$( { curl -s -w '\n%{http_code}' "http://127.0.0.1:$lport/healthz" || true; } | "$py" -I -c "$hzjudge" 2>/dev/null || true)"
  [ "${hz%% *}" = "200" ] && break
  sleep 0.2
done
# hz 의 갈래(hzjudge 의 출력): 상태 숫자 · 읽음(read)/못 읽음(unreadable) · 주체 · 인증 단계 · fd 실패 갈래(fd /healthz 가 200 이 아닐 때) ·
# whoami 실패 갈래(주체가 failed 일 때) · 꼬리표 규약(convention, 새 이름 status:human* 을 읽는 보드면 human).
set -- ${hz:-000 unreadable unknown unknown - - -}
code=$1 hzread=$2 principal=$3 fdmode=$4 fderr=$5 whoerr=${6:--} convention=${7:--}
if [ "$code" != "200" ] || [ "$hzread" != "read" ]; then
  case "$fderr" in
    fd_transport_refused) hint="보드가 fd 로 보내지 않았다 - fd 주소가 루프백 밖 평문 http 다: fd 서버를 https 로 열고 fd setup --url https://… 로 고친다" ;;
    fd_unconfigured) hint="보드가 fd 설정(~/.flightdeck/config.json · servers.json)을 못 읽었다 - fd setup 으로 주소를 정한다" ;;
    fd_redirect) hint="fd 가 리다이렉트로 답했다 - 토큰을 실은 요청은 따라가지 않는다: fd 설정의 주소를 고친다" ;;
    fd_unreachable) hint="보드가 fd 에 닿지 않았다 - fd 서버가 떠 있는지 curl -s localhost:7420/healthz" ;;
    fd_response_cut) hint="fd 의 답이 중간에 끊겼다 - fd 서버의 로그를 보고 다시 설치한다" ;;
    http_*) hint="fd /healthz 가 ${fderr#http_} 로 답했다 - fd 서버의 로그를 본다" ;;
    *) hint="보드 /healthz 를 못 읽었다(상태 $code) - 보드 로그를 본다" ;;
  esac
  echo "BOARD_INSTALL_FAILED: http://127.0.0.1:$lport/healthz = $code · $hint (로그 $log)" >&2
  tail -5 "$log" >&2 || true
  exit 1
fi
# 떠 있는 보드가 사람 차례 새 이름(status:human*)을 읽는가. 아니면 이 자리의 board.py 가 아닌 옛 보드가 답한 것이다 - 옛 보드는 새 이름
# 카드를 「대기」에 두고 수신함에서 놓친다(README 「열과 상태를 바꾸는 법」). fd-update 가 플러그인 갱신 뒤 이 스크립트를 다시 부른다.
if [ "$convention" != "human" ]; then
  echo "BOARD_INSTALL_FAILED: 보드 /healthz 가 꼬리표 규약 human 을 안 낸다($convention) - 사람 차례 새 이름(status:human*)을 못 읽는 옛 board.py 가 답했다: 이 install.sh 와 같은 자리의 board.py($here/board.py)가 떴는지 로그를 본다 (로그 $log)" >&2
  exit 1
fi
# 두 포트 모두 루프백에만 묶였는가(바깥에 열리면 신원 헤더를 누구나 위조한다).
for p in "$port" "$lport"; do
  listen="$(lsof -nP -iTCP:"$p" -sTCP:LISTEN 2>/dev/null | awk 'NR>1 {print $9}' | sort -u || true)"
  if [ -z "$listen" ] || grep -qv '^127\.0\.0\.1:\|^\[::1\]:' <<<"$listen"; then
    echo "BOARD_INSTALL_FAILED: $p 포트가 루프백 밖에 묶였거나 안 열림: ${listen:-(없음)}" >&2
    exit 1
  fi
done
# 보드가 fd 를 누구로 읽는가(같은 응답의 fd_principal · fd_auth_mode). 칸이 없으면(옛 판 board.py) unknown - 조회가 실패한 것(위
# BOARD_INSTALL_FAILED)과 다르다. 보드가 whoami 를 물었는데 못 읽었으면(failed - 5xx · 전송 실패) unknown 으로 접지 않고 선다: 기기
# 토큰으로 읽는지 모른 채 BOARD_READY 를 내면 accounts 로 좁힌 뒤 보드가 401 로 선다.
if [ "$principal" = "failed" ]; then
  echo "BOARD_INSTALL_FAILED: 보드가 fd /healthz 는 읽었는데 whoami 를 못 읽었다($whoerr) - 보드가 fd 를 누구로 읽는지 모른다: fd 서버의 로그를 보고 다시 돌린다 (로그 $log)" >&2
  exit 1
fi
# 주체 이름은 보드가 고른 것을 그대로 싣는다(board.py 의 PRINCIPAL_KINDS - 서버 auth.Kinds 와 맞댄다).
if [ "$principal" != "device" ]; then
  why="보드가 기기 토큰이 아니라 $principal 로 fd 를 읽는다 - 이 기기에서 fd login 뒤 다시 돌린다(fd 인증 단계 $fdmode)"
  if [ "$fdmode" = "accounts" ] || [ "${FD_BOARD_REQUIRE_DEVICE:-}" = "1" ]; then
    echo "BOARD_INSTALL_FAILED: $why" >&2
    exit 1
  fi
  echo "주의: $why. 계정 단계(accounts)로 좁히면 보드의 fd 호출은 401 이다" >&2
fi
echo "BOARD_READY http://127.0.0.1:$port local=http://127.0.0.1:$lport label=$label board=$here/board.py hosts=${hosts:-(루프백만)} owners=$owners fd=$principal"
if [ -n "$hosts" ] && command -v tailscale >/dev/null 2>&1; then
  ts_port="${hosts##*:}"
  # pipefail 아래서 grep -q 가 먼저 끝나면 앞 명령이 SIGPIPE 로 져서 「없음」으로 읽힌다: 먼저 받아 둔다.
  serve_status="$(tailscale serve status 2>/dev/null || true)"
  if ! grep -q ":$ts_port " <<<"$serve_status"; then
    echo "tailnet 경로 없음: tailscale serve --bg --https=$ts_port http://127.0.0.1:$port 로 연다(다른 경로는 그대로 둔다)"
  fi
fi
