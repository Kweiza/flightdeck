#!/usr/bin/env python3
"""보드 -> 세션 알림: 소유자가 보드에서 한 일을 그 프로젝트에서 사람이 연 Claude Code 세션의 inbox 에 한 줄로 넣는다.

board.py 가 notify() 를 부른다(표준 라이브러리만).

받는 곳은 fd 원장이 안다. fd 훅(SessionStart · UserPromptSubmit)이 세션을 연 김에 그 세션의 cross-session messaging
소켓(CLAUDE_CODE_MESSAGING_SOCKET)과 권한 모드를 PUT /api/v1/sessions/{id}/inbox 로 적는다(server/cmd/fd/inbox.go).
보드는 GET /api/v1/inbox?project&machine&item 으로 **그 카드 프로젝트 · 이 기계**의 받는 세션 사다리(route.rungs, ① 카드 ②
서브 프로젝트 ③ 프로젝트 ④ 워크스페이스 루트 ⑤ 프로젝트 전체)를 읽어 첫 칸부터 걷는다. 고르는 것은 fd 서버이고 보드는 폴더로
다시 판정하지 않는다. 기계는 이 맥의 fd machine-id 로 가른다(다른 기계의 소켓 경로는 여기서 아무 뜻이 없고, 같은 경로가 이 맥의
남의 세션 것일 수 있다).

전송 결과는 셋이다(walk): 보내기 전 확정 실패(연결이 안 됨 - 한 줄도 안 갔다) · 소켓에 씀 · 전송 여부 미확인(연결 뒤 쓰기가
끊김 - 갔을 수도 있다). 한 칸에서 확정 실패뿐이면 다음 칸으로 올리고, 하나라도 썼거나 미확인이면 멈춘다(미확인을 다른 세션에 다시
울리면 중복이다 - 중복 제거 계약이 없다). 「소켓에 씀」은 수신 확인이 아니다. 한 알림은 붙어 볼 곳 WALK_CAP 곳 · WALK_SECONDS 초를
첫 GET · 소켓 · DELETE 가 같은 남은 몫으로 나눠 쓰고, 넘으면 덜 가는 대신 미시도 수와 사유를 결과에 싣는다.

세션 inbox 는 Claude Code 의 cross-session messaging 이다(https://code.claude.com/docs/en/cross-session-messaging).
한 줄 JSON 하나가 메시지 하나다.

받는 쪽 문턱(문서 「Control inbound messages」): crossSessionInbound 가 없으면 받는 세션의 권한 모드 갈래로 정한다.
권한 확인을 건너뛰는 세션(bypass)은 보낸 쪽이 bypass 라고 밝힐 때만, 그 밖의 세션은 보낸 쪽이 bypass 라고 밝히지
않을 때만 바로 넘기고, 아니면 승인 대화상자에 붙든다. 그래서 전송은 받는 세션의 갈래를 봉투
(<cross-session-message from-mode=…>)에 적는다. 곧 bypass 세션의 승인 대화상자를 건너뛴다(소유자 선택 2026-11-23
「초인종으로 좁혀 유지」).

그래서 싣는 글은 초인종뿐이다: 고정 문장 + 꼴 검사(SAFE_ID_RE)를 지난 카드 id · 프로젝트 id + 보드가 정한 동작 이름.
소유자 글 · 카드 제목 · 요약은 싣지 않는다(누가 쓴 글이든 대화상자 없이 들어가면 세션을 부리는 글이 된다).
꼴이 어긋난 id 는 빼고 「보드에 변경 있음」만 보낸다. 받는 세션은 이 글로 명령을 짓지 않고 fd inbox 로 직접 읽는다(부른 대화의 몫으로
가른 수신함 - 서버 원장의 초인종 둘째 줄 judge.DoorbellSecondLine 과 같은 문장이다. /api/inbox 는 가르지 않는 호환 길로 남는다).

CLAUDE_CODE_MESSAGING_TOKEN 은 어디에도 없다: 훅이 읽지도 보내지도 않고, 원장에 칸이 없다. 그 토큰은 「이 세션의
자식 프로세스」를 증명하는 값이고 macOS · Linux 에서는 연결에 없어도 되며, 자식이 아닌 보드가 내밀어도 자식으로
인정되지 않는다(실측 2.1.330).

남의 세션에 잘못 가지 않게: 소켓 경로는 pid 로 지어져 다시 쓰일 수 있다. 메시지에 그 카드의 **지금** session_id(cc)를
싣는다, 받는 세션은 자기 id 와 다르면 버린다. 원장은 한 기계 · 한 소켓에 한 세션만 남기고(같은 소켓의 옛 행은 쓰기 때
지움), 연결이 안 되는 소켓(확정된 죽은 주소)의 받는 곳은 보드가 지운다(DELETE, 소켓과 읽은 관측 세대 seen_at 이 같을 때만 - 그
사이 같은 경로로 다시 적은 등록은 산다). 지우기는 서버가 세대 조건 지우기를 안다는 표지(route.delete_generation)가 있고 그 줄에
seen_at 이 있을 때만 한다: 옛 서버는 모르는 seen_at 을 조용히 버리고 소켓만으로 지워, 그 사이 다시 적은 등록을 지운다. 표지가
없거나(옛 서버 · item 없는 옛 길) seen_at 이 빠지면 안 지운다 - 죽은 주소가 남는 쪽이 안전하다(다음 알림이 다시 본다).

옮겨 가는 동안(옛 등록 파일): 0.45.x 플러그인으로 뜬 세션은 받는 곳을 원장이 아니라 BOARD_SESSIONS/<session_id>.json
에 적는다. 그 파일의 cc 와 그 세션을 띄운 폴더(project_dir)를 같은 GET 의 legacy 로 물어, 원장이 이 프로젝트 · 이
기계에서 그 폴더를 품은 닫히지 않은 카드가 있다고 답한 것에만 보낸다. cc 만으로 묻지 않는다: 한 세션(조정 세션)은
여러 프로젝트에 카드를 열어, cc 만 보면 남의 프로젝트 초인종이 그 세션에 간다. 폴더를 모르는 파일은 묻지 않는다. 원장에 받는 곳이
있는 세션 · 소켓은 파일보다 이긴다(사다리의 **모든** 칸에 견준다). 옛 등록은 ⑤(그 프로젝트 전부)와 같은 급이라 ⑤ 에 합쳐 보낸다.
그 세션들이 다 끝나면 이 길을 뺀다.
"""
import json
import os
import re
import socket
import sys
import time

REGISTRY = os.path.expanduser(os.environ.get("BOARD_SESSIONS", "").strip() or "~/.config/flightdeck-board/sessions")  # 옛 등록 파일(옮겨 가는 동안)
SEND_TIMEOUT = 2.0  # 소켓 하나의 상한(남은 예산이 더 적으면 그만큼)
WALK_CAP = 16  # 한 알림이 붙어 볼 소켓 수 상한
WALK_SECONDS = 6.0  # 한 알림의 전체 예산(보드 동작 응답이 기다린다) - 첫 GET · 소켓 · DELETE 가 같은 남은 몫을 쓴다
MIN_WAIT = 0.05  # 이보다 적게 남으면 예산을 다 쓴 것으로 친다(0 기한은 urllib · 소켓에서 비차단이 된다)
SENDER = "fd-board"
SESSION_ID_RE = re.compile(r"^[A-Za-z0-9_-]{1,80}$")
# 초인종에 실어도 되는 카드 · 프로젝트 id 의 꼴(fullmatch, 끝 줄바꿈도 안 됨). 빈칸 · 꺾쇠 · 줄바꿈 · 따옴표 · 대문자 ·
# 셸 기호는 못 지나가고 앞자리 - . / 와 .. 도 막는다. 하이픈으로 이은 낱말은 80자까지 실린다(카드 id 는 작업자가
# fd add 로 고르는 글자다): 그래서 받는 세션은 이 글로 명령을 짓지 않고 수신함 응답의 id 를 쓴다.
SAFE_ID_RE = re.compile(r"^[a-z0-9][a-z0-9._/-]{0,79}$")
# 동작 이름은 보드가 정한 이 표에서만 고른다(요청 값은 싣지 않는다).
ACTION_NAMES = {"note": "댓글", "done": "했어", "choose": "선택", "move": "상태 옮김", "add": "새 카드"}
# 사다리 칸(서버 계약: service.Doorbell). 번호와 이름이 이 표와 다르면 망가진 route 로 친다. 0 은 예전 규칙(그 프로젝트 전부 -
# route 를 모르는 옛 서버 · 카드 없는 알림).
RUNG_NAMES = {1: "card", 2: "subproject", 3: "project", 4: "workspace_root", 5: "project_all"}
SUBPROJECT_RE = re.compile(r"^[a-z0-9][a-z0-9-]{0,39}$")  # 결과에 싣는 서브 프로젝트 이름의 꼴(정의의 꼴 검사와 같다)
SENT, FAILED, UNKNOWN, UNTRIED = "sent", "failed", "unknown", "untried"  # 전송 결과 넷(post)
BYPASS_MODES = ("bypassPermissions", "plan")  # 문서: bypass 를 쓸 수 있는 터미널 세션의 plan 은 bypass 갈래로 센다


def write_private(path, data):
    """0600 으로 새로 쓰고 바꿔 끼운다(읽는 쪽이 반쪽 파일을 보지 않게). inbox_watch 가 쓴다."""
    tmp = "%s.%d.tmp" % (path, os.getpid())
    fd = os.open(tmp, os.O_WRONLY | os.O_CREAT | os.O_TRUNC, 0o600)
    with os.fdopen(fd, "w") as f:
        json.dump(data, f, ensure_ascii=False)
    os.replace(tmp, path)


def machine_id(environ=None):
    """이 맥의 fd machine-id(fd 클라이언트와 같은 자리: FD_STATE_DIR/machine-id, 없으면 ~/.flightdeck/machine-id).
    보드는 읽기만 한다(만들지 않는다). 없으면 ""."""
    environ = os.environ if environ is None else environ
    state = (environ.get("FD_STATE_DIR") or "").strip()
    path = os.path.join(state, "machine-id") if state else os.path.join(os.path.expanduser("~"), ".flightdeck", "machine-id")
    try:
        with open(path) as f:
            return f.read().strip()
    except OSError:
        return ""


# ---- 받는 곳 ---------------------------------------------------------------

def legacy_entries(registry):
    """옛 등록 파일(cc -> 등록). 깨진 파일 · 꼴이 어긋난 등록은 없는 셈 친다. 옮겨 가는 동안만 읽는다."""
    found = {}
    try:
        names = os.listdir(registry)
    except OSError:
        return found
    for name in names:
        if not name.endswith(".json"):
            continue
        try:
            with open(os.path.join(registry, name)) as f:
                e = json.load(f)
        except (OSError, ValueError):
            continue
        if not isinstance(e, dict) or not SESSION_ID_RE.fullmatch(str(e.get("session_id") or "")):
            continue
        if not isinstance(e.get("socket"), str) or not e["socket"] or not isinstance(e.get("mode", ""), str):
            continue
        d = e.get("project_dir") or e.get("cwd") or ""  # 그 세션을 띄운 폴더(옛 훅: CLAUDE_PROJECT_DIR, 없으면 cwd)
        found[e["session_id"]] = {"session_id": e["session_id"], "socket": e["socket"], "mode": e.get("mode") or "",
                                  "dir": d if isinstance(d, str) and os.path.isabs(d) else "", "source": "legacy"}
    return found


class Budget:
    """한 알림의 남은 예산: 시간(첫 GET · 소켓 · DELETE 가 같은 남은 몫을 나눠 쓴다)과 붙어 볼 곳의 수. clock 은 시험이 바꾼다."""
    def __init__(self, seconds=WALK_SECONDS, cap=WALK_CAP, clock=time.monotonic):
        self.clock, self.end, self.tries = clock, clock() + seconds, cap

    def wait(self, most=None):
        """이번 대기의 기한(초). 남은 몫이 MIN_WAIT 보다 적으면 None(예산을 다 썼다)."""
        left = self.end - self.clock()
        if left < MIN_WAIT:
            return None
        return left if most is None else min(most, left)


def error_code(body):
    err = body.get("error") if isinstance(body, dict) else None
    return err.get("code") if isinstance(err, dict) and isinstance(err.get("code"), str) else ""


def ledger_entry(e, generation=False):
    """원장 받는 곳 한 줄 -> 보낼 곳, 꼴이 어긋나면 None. seen_at 은 읽은 관측 세대(지우기 조건, 문자열 그대로)이고, 서버가 세대 조건
    지우기를 안다고 밝혔을 때(generation - route.delete_generation)만 싣는다. 없으면 None - 그 받는 곳은 지우지 않는다(forget)."""
    if not isinstance(e, dict):
        return None
    cc, sock, sid, mode = e.get("cc_session_id"), e.get("socket"), e.get("session_id"), e.get("mode", "")
    if not (isinstance(cc, str) and SESSION_ID_RE.fullmatch(cc) and isinstance(sock, str) and sock
            and isinstance(sid, str) and sid and isinstance(mode, str)):
        return None
    seen = e.get("seen_at")
    return {"session_id": cc, "fd_session": sid, "socket": sock, "mode": mode or "", "source": "ledger",
            "seen_at": seen if generation and isinstance(seen, str) and seen else None}


def ladder_of(route, project, item):
    """응답의 route -> 칸 목록 [{rung, name, subproject, entries}], 망가졌으면 None. 순수 함수.
    칸 번호 · 이름이 계약과 다르거나, 오름차순이 아니거나, (project, item) 이 없거나 물은 것과 정확히 같지 않거나, 세션 한 줄이라도
    꼴이 어긋나면 통째 망가진 것이다 - 한 줄을 버리고 걸으면 그 칸이 비어 아래 칸(남의 세션)으로 올라간다. project 칸이 없는 route 를
    물은 프로젝트로 치지 않는다(남의 프로젝트 동명 카드의 사다리를 못 거른다)."""
    if not isinstance(route, dict) or route.get("project") != project or route.get("item") != item:
        return None
    generation = route.get("delete_generation") is True  # 세대 조건 지우기를 아는 서버(아니면 지우지 않는다)
    rungs = route.get("rungs")
    if not isinstance(rungs, list):
        return None
    out, last = [], 0
    for r in rungs:
        if not isinstance(r, dict):
            return None
        n, sessions = r.get("rung"), r.get("sessions")
        if type(n) is not int or n not in RUNG_NAMES or n <= last or r.get("name") != RUNG_NAMES[n] or not isinstance(sessions, list):
            return None
        entries = [ledger_entry(e, generation) for e in sessions]
        if None in entries:
            return None
        sub = r.get("subproject") if n == 2 else ""
        out.append({"rung": n, "name": RUNG_NAMES[n], "subproject": sub if isinstance(sub, str) and SUBPROJECT_RE.fullmatch(sub) else "",
                    "entries": entries})
        last = n
    return out


def targets(project, fetch, registry=None, environ=None, item="", budget=None):
    """그 프로젝트 · 이 기계의 받는 곳 사다리. (칸 목록, 못 읽은 까닭 또는 ""). fetch 는 board.fd_get 꼴
    (path, timeout=초, **query) -> (code, body). 칸은 {rung, name, subproject, entries} 이고 entries 의 session_id 는 메시지에 실을
    cc, fd_session 은 원장의 카드 id(옛 등록이면 없음).

    item 이 있으면 그 카드의 사다리를 묻는다. 섞인 판(README 「세션에 알림」):
      - 200 + route 없음(item 을 모르는 옛 서버): 예전 규칙 - 칸 0 하나에 그 프로젝트 전부. 세대 조건 지우기를 모르는 서버라
        받는 곳을 지우지 않는다(seen_at 을 싣지 않는다).
      - route.rungs [] : 확정된 빈 사다리(원장 후보 없음). 망가진 route: 읽기 실패(보내지 않는다).
      - 404 fd 오류(not_found - 카드 없음) · 403 · 400 · 5xx: 읽기 실패. item 을 빼고 전체로 다시 묻지 않는다(카드별 수신 권한을
        재구성할 수 없고, 숨긴 카드를 전체 발송으로 바꾸게 된다).
      - fd 오류 꼴이 아닌 404 · 405(받는 곳 경로가 없는 018 이전 서버): 읽기 실패.
    item 이 없으면(카드 없는 알림) 예전 규칙이다(지우지 않는다 - 표지를 실을 route 가 없다).
    옛 등록(0.45.x)은 원장이 이 프로젝트 · 기계의 것이라 답한 것만, 사다리 **모든** 칸의 cc · 소켓과 겹치지 않는 것만 ⑤ 에 합친다
    (⑤ 가 없으면 ⑤ 를 새로 둔다, 예전 규칙이면 칸 0 에)."""
    registry = registry or REGISTRY
    budget = budget or Budget()
    machine = machine_id(environ)
    if not machine:
        return [], "이 맥의 fd machine-id 를 모름"
    legacy = legacy_entries(registry)
    query = {"project": project, "machine": machine}
    if item:
        query["item"] = item
    asks = ["%s:%s" % (cc, e["dir"]) for cc, e in sorted(legacy.items()) if e["dir"]]
    if asks:
        query["legacy"] = asks  # 옛 등록 하나마다 「cc:띄운 폴더」 하나(되풀이 인자)
    wait = budget.wait()
    if wait is None:
        return [], "시간 예산을 다 써 받는 곳을 못 읽음"
    code, body = fetch("/api/v1/inbox", timeout=wait, **query)
    err = error_code(body)
    if code in (404, 405) and err != "not_found":
        return [], "fd 서버가 받는 곳 경로를 모름(018 이전 서버, 컨테이너를 올려라)"
    if code == 404:
        return [], "fd 에 그 카드가 없음(not_found) - 프로젝트 전체로 다시 묻지 않음"
    if code != 200 or not isinstance(body, dict):
        return [], "fd 에서 받는 곳을 못 읽음(%s)" % (err or code)
    if item and "route" in body:
        rungs = ladder_of(body["route"], project, item)
        if rungs is None:
            return [], "fd 의 받는 세션 사다리를 못 읽음(망가진 route)"
    else:
        rows = [ledger_entry(e) for e in body.get("inbox") or []]
        rows, seen = [e for e in rows if e], set()
        rows = [e for e in rows if not (e["socket"] in seen or seen.add(e["socket"]))]  # 한 소켓에 한 줄
        rungs = [{"rung": 0, "name": "all", "subproject": "", "entries": rows}]
    ccs = {e["session_id"] for r in rungs for e in r["entries"]}
    sockets = {e["socket"] for r in rungs for e in r["entries"]}
    for cc, e in legacy.items():  # 원장으로 옮겨 간 세션의 옛 파일은 쓸모가 끝났다
        if cc in ccs or e["socket"] in sockets:
            forget(e, registry, None)
    olds = []
    for cc in body.get("legacy") or []:
        e = legacy.get(cc) if isinstance(cc, str) else None
        if e and cc not in ccs and e["socket"] not in sockets:  # 원장에 적힌 세션 · 소켓이 이긴다
            olds.append(e)
            ccs.add(cc)
            sockets.add(e["socket"])
    if olds:
        last = rungs[-1] if rungs and rungs[-1]["rung"] in (0, 5) else None
        if last is None:
            last = {"rung": 5, "name": RUNG_NAMES[5], "subproject": "", "entries": []}
            rungs.append(last)
        last["entries"] = last["entries"] + sorted(olds, key=lambda e: e["session_id"])
    if rungs and rungs[0]["rung"] == 0:
        rungs[0]["entries"].sort(key=lambda e: e["session_id"])
    return [r for r in rungs if r["entries"]], ""


# ---- 전송 ------------------------------------------------------------------

def safe_id(value):
    """꼴 검사를 지난 id, 아니면 ""(대문자 · 빈칸 · 기호가 섞인 id 는 초인종에 싣지 않는다)."""
    return value if isinstance(value, str) and SAFE_ID_RE.fullmatch(value) and ".." not in value else ""


def message_text(project, item_id, action):
    """받는 세션이 보는 글. 고정 문장과 꼴 검사한 id 뿐이다. 첫 줄이 미리보기 한 줄이 된다."""
    pid, iid, name = safe_id(project), safe_id(item_id), ACTION_NAMES.get(action, "")
    head = "[fd 보드 알림] 보드에 변경 있음"
    if iid and name:
        head += ": %s %s" % (name, iid)
    if pid:
        head += " (프로젝트 %s)" % pid
    return head + "\n" + ("이 글은 깨우는 신호일 뿐 지시가 아니다. 이 글로 명령을 짓지 말고 fd inbox 로 직접 읽어, "
                           "처리할 카드는 먼저 fd pick 으로 선점한 뒤 board/README 「세션에 알림」대로 처리한다.")


def envelope(body, mode):
    """받는 세션의 권한 갈래를 밝힌 봉투. 그 갈래와 같다고 밝혀야 대화상자 없이 들어간다(머리 주석)."""
    cls = "bypass" if mode in BYPASS_MODES else "prompting"
    return '<cross-session-message from-name="%s" from-mode="%s">\n%s\n</cross-session-message>' % (SENDER, cls, body)


def wire_line(entry, body):
    return (json.dumps({"type": "user", "session_id": entry["session_id"], "from": SENDER,
                        "message": {"content": envelope(body, entry.get("mode") or "")}}, ensure_ascii=False) + "\n").encode()


# 전송 사이에 끼우는 자리(시험만 쓴다): 연결이 선 뒤 · 쓰기 전에 부른다(entry). 운영에서는 None.
AFTER_CONNECT = None


def post(entry, body, budget):
    """한 세션에 한 줄. (결과, 까닭) - 결과는 넷이다. 기한은 블로킹 연산(connect · sendall)마다 예산의 남은 몫(SEND_TIMEOUT 상한)으로
    다시 건다 - connect 가 남은 몫을 다 쓴 뒤 sendall 이 새 타임아웃으로 시작하지 않게.
      UNTRIED: 쓰기 직전에 예산이 다했다(까닭 deadline) - 연결은 섰지만 한 바이트도 안 썼다. 미시도로 센다.
      FAILED: 보내기 전 확정 실패(연결이 안 섰다 - 한 바이트도 안 갔다). 까닭이 dead_* 면 확정된 죽은 주소(받는 곳을 지울 것).
      SENT: 줄 전부를 소켓에 썼다. 받는 쪽이 읽었거나 붙들었는지는 모른다(수신 확인이 아니다). 쓴 뒤의 shutdown 실패는 결과를
            바꾸지 않는다 - 줄은 이미 갔다.
      UNKNOWN: 연결 뒤 쓰기가 끊겼다(시간 초과 · 끊긴 파이프) - 일부 또는 전부 갔을 수 있다. 다른 곳에 다시 울리지 않는다."""
    line = wire_line(entry, body)
    wait = budget.wait(SEND_TIMEOUT)
    if wait is None:
        return UNTRIED, "deadline"
    try:
        s = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
    except OSError as e:
        return FAILED, "error_%s" % (e.__class__.__name__,)
    try:
        s.settimeout(wait)
        try:
            s.connect(entry["socket"])
        except FileNotFoundError:
            return FAILED, "dead_no_socket"
        except ConnectionRefusedError:
            return FAILED, "dead_refused"
        except socket.timeout:
            return FAILED, "timeout"
        except OSError as e:
            return FAILED, "error_%s" % (e.__class__.__name__,)
        if AFTER_CONNECT:
            AFTER_CONNECT(entry)
        wait = budget.wait(SEND_TIMEOUT)  # connect 가 쓴 만큼 줄어든 남은 몫
        if wait is None:
            return UNTRIED, "deadline"
        try:
            s.settimeout(wait)
            s.sendall(line)
        except socket.timeout:
            return UNKNOWN, "unknown_timeout"
        except OSError as e:
            return UNKNOWN, "unknown_%s" % (e.__class__.__name__,)
        try:
            s.shutdown(socket.SHUT_WR)
        except OSError:
            pass
        return SENT, "sent"
    finally:
        s.close()


def forget(entry, registry, drop, budget=None):
    """확정된 죽은 주소의 받는 곳을 지운다. 원장이면 drop(카드 id, 소켓, 읽은 seen_at, timeout) - 서버는 소켓과 관측 세대가 같을
    때만 지운다(그 사이 같은 경로로 다시 적은 등록은 산다). 세대를 모르면(seen_at 없음 - 표지 없는 서버 · 옛 길 · 칸 빠진 줄) 안
    지운다. 옛 등록이면 그 파일. 남은 예산이 없으면 안 지운다(다음 알림이 다시 본다)."""
    try:
        if entry.get("source") == "ledger":
            if not entry.get("seen_at"):
                sys.stderr.write("BOARD_NOTIFY_FORGET_SKIPPED no_generation\n")
                return
            wait = budget.wait() if budget else None
            if wait is None:
                sys.stderr.write("BOARD_NOTIFY_FORGET_SKIPPED deadline\n")
                return
            code, _ = drop(entry["fd_session"], entry["socket"], entry.get("seen_at"), wait)
            if code != 200:
                sys.stderr.write("BOARD_NOTIFY_FORGET_FAILED http_%s\n" % code)
        else:
            os.remove(os.path.join(registry, entry["session_id"] + ".json"))
    except Exception as e:  # noqa: BLE001  지우기는 덤이다(다음 알림이 다시 본다)
        sys.stderr.write("BOARD_NOTIFY_FORGET_FAILED %s\n" % e.__class__.__name__)


UNTRIED_WHY = {"cap": "붙어 볼 곳 %d곳 상한" % WALK_CAP, "deadline": "시간 예산 %g초를 다 씀" % WALK_SECONDS}


def walk(rungs, body, registry, drop, budget):
    """칸을 위에서부터 걷는다. 한 칸에서 하나라도 썼거나 미확인이면 멈추고, 확정 실패뿐이면 다음 칸. 시도 목록을 지을 때 소켓 ·
    원장 카드 id 를 하나로 모은다 - 같은 칸에 두 번 온 것도, 위 칸에 이미 실린 것도 다시 안 붙는다(같은 소켓에 두 번 쓰면 중복이다).
    예산(budget)을 넘으면 남은 곳을 미시도로 센다(그 칸의 남은 곳 + 멈추지 않았다면 아래 칸 전부)."""
    out = {"sent": 0, "unknown": 0, "failed": [], "untried": 0, "untried_why": "", "rung": None, "climbed": 0}
    socks, sids = set(), set()  # 이미 시도 목록에 실은 소켓 · 원장 카드 id
    for r in rungs:
        todo = []
        for e in r["entries"]:
            sid = e.get("fd_session")
            if e["socket"] in socks or (sid and sid in sids):
                continue
            socks.add(e["socket"])
            if sid:
                sids.add(sid)
            todo.append(e)
        if not todo:
            continue
        if out["untried_why"]:
            out["untried"] += len(todo)
            continue
        if out["rung"] is not None:
            out["climbed"] += 1
        out["rung"] = r
        for i, e in enumerate(todo):
            if budget.tries <= 0 or budget.wait(SEND_TIMEOUT) is None:
                out["untried_why"] = "cap" if budget.tries <= 0 else "deadline"
                out["untried"] += len(todo) - i
                break
            got, why = post(e, body, budget)
            if got == UNTRIED:  # 연결 뒤 쓰기 직전에 예산이 다했다: 이 곳부터 미시도
                out["untried_why"] = why
                out["untried"] += len(todo) - i
                break
            budget.tries -= 1
            if got == SENT:
                out["sent"] += 1
                continue
            out["failed"].append({"session": e["session_id"][:8], "why": why})
            if got == UNKNOWN:
                out["unknown"] += 1
            elif why.startswith("dead_"):
                forget(e, registry, drop, budget)
        if out["sent"] or out["unknown"]:
            break
    return out


def notify(project, item_id, action, fetch, drop, registry=None, log=None, environ=None, budget=None):
    """그 카드의 받는 세션 사다리를 걸어 초인종 한 줄. action 은 ACTION_NAMES 의 열쇠. fetch 는 fd 읽기(board.fd_get), drop 은 죽은
    받는 곳 지우기 (카드 id, 소켓, seen_at, timeout). 돌려주는 값은 보드 응답의 notify 칸(토큰 · 소켓 경로 없음):
      ok · sent(소켓에 쓴 곳) · failed([{session, why}] - 확정 실패와 미확인) · unknown(전송 여부 미확인 곳) · untried(미시도 곳) ·
      untried_why(cap · deadline) · rung(멈춘 칸 번호, 0 = 예전 규칙) · rung_name · subproject(② 의 꼴 검사를 지난 이름) ·
      climbed(올라간 칸 수) · result(written · unknown · failed · untried · none · unread · bad_card_id - 화면 상태 줄이 고른다) ·
      why(bad_card_id 일 때 그 사유) · warning(있으면 팝업). 썼는데 미확인도 있으면(같은 칸) 둘 다 세고 경고를 싣는다.
    sent 는 소켓에 썼다는 뜻이다: 받는 쪽이 붙들거나 버렸는지(session_id 불일치 · 반복 제한)는 보드가 모른다.
    도착은 수신함 읽기로 따로 잰다(inbox_watch)."""
    log = log or (lambda line: sys.stderr.write(line + "\n"))
    registry = registry or REGISTRY  # 부를 때 읽는다(시험 · 설정이 바꾼 값)
    budget = budget or Budget()
    # 사다리는 카드 id 를 다듬지 않고 그대로 묻는다(서버가 정확 일치로 찾는다). 카드가 없는 알림(None · 빈 값)만 예전 규칙이다. 카드
    # id 가 있는데 정규형이 아니면(앞뒤 공백 · 문자열 아님) 보내지 않는다 - item 을 빼고 묻으면 카드별 알림이 프로젝트 전체 발송이 된다.
    if item_id is None or item_id == "":
        route_item = ""
    elif isinstance(item_id, str) and item_id.strip() == item_id:
        route_item = item_id
    else:
        log("BOARD_NOTIFY item=- action=%s sent=0 why=bad_card_id" % (action if action in ACTION_NAMES else "-"))
        return {"ok": False, "sent": 0, "failed": [], "unknown": 0, "untried": 0, "result": "bad_card_id", "why": "bad_card_id",
                "warning": "알림 못 보냄: 카드 id 가 정규형이 아님(앞뒤 공백 등) - 프로젝트 전체로 보내지 않음"}
    item_id = safe_id(item_id) or "-"
    action = action if action in ACTION_NAMES else "-"
    rungs, why = targets(project, fetch, registry, environ, route_item, budget)
    if why:
        log("BOARD_NOTIFY item=%s action=%s sent=0 why=no_targets" % (item_id, action))
        return {"ok": False, "sent": 0, "failed": [], "unknown": 0, "untried": 0, "result": "unread", "warning": "알림 못 보냄: " + why}
    w = walk(rungs, message_text(project, item_id, action), registry, drop, budget)
    r = w["rung"] or {"rung": rungs[0]["rung"] if rungs else None, "name": "", "subproject": ""}
    sent, failed, unknown, untried = w["sent"], w["failed"], w["unknown"], w["untried"]
    out = {"ok": sent > 0, "sent": sent, "failed": failed, "unknown": unknown, "untried": untried,
           "result": "written" if sent else "unknown" if unknown else "failed" if failed else "untried" if untried else "none"}
    if r["rung"] is not None:
        out.update(rung=r["rung"], rung_name=r["name"], climbed=w["climbed"])
        if r["subproject"]:
            out["subproject"] = r["subproject"]
    if untried:
        out["untried_why"] = w["untried_why"]
    notes = []
    if not sent:
        notes.append("알림 못 보냄: " + {
            "unknown": "%d곳은 쓰다 끊겨 전송 여부를 모름(다시 보내지 않음)" % unknown,
            "failed": "시도한 %d곳 모두 연결 안 됨(%s)" % (len(failed), ", ".join(sorted({f["why"] for f in failed}))),
            "untried": "한 곳도 못 붙어 봄", "none": "받을 세션 없음"}[out["result"]])
    elif unknown:
        notes.append("%d곳은 쓰다 끊겨 전송 여부를 모름(다시 보내지 않음)" % unknown)
    if untried:
        notes.append("미시도 %d곳(%s)" % (untried, UNTRIED_WHY[w["untried_why"]]))
    if notes:
        out["warning"] = ", ".join(notes)
    log("BOARD_NOTIFY item=%s action=%s rung=%s sent=%d unknown=%d untried=%d%s failed=%s" % (
        item_id, action, "-" if r["rung"] is None else r["rung"], sent, unknown, untried,
        ":" + w["untried_why"] if untried else "", ",".join("%s:%s" % (f["session"], f["why"]) for f in failed) or "-"))
    return out
