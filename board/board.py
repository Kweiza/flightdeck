#!/usr/bin/env python3
"""flightdeck 칸반 보드: 소유자의 작업 데스크톱. 정적 페이지 하나, fd API 프록시, 로컬 파일 창구.

토큰은 이 프로세스만 안다(~/.flightdeck/config.json · 옆 servers.json · tokens/, 요청마다 다시 읽음). 페이지 · 응답 ·
로그에는 토큰을 싣지 않는다. 원본은 fd 하나다: 소유자가 보드에서 한 일은 fd 의 꼬리표와
판단 노트(note)로만 남고, 이 프로세스는 아무 상태도 갖지 않는다.

열(column) 판정은 column_of() 한 곳에 있다:
  끝남       = state done · dropped
  진행 중    = 꼬리표 status:running, 또는 어느 세션이 선점 중
  사람 차례 = 꼬리표 status:human(담당자가 할 일), status:human-done · status:human-ask(조정자에게 돌아간 것).
  옛 이름 status:owner* 도 같은 뜻으로 읽고(LEGACY_HUMAN), 더하기는 옛 철자로 보낸다(wire_labels - 새 서버가 새 이름으로 바꿔 적는다).
  대기       = 그 밖의 열린 항목

카드 본문 규약(README 「카드 본문 규약」)은 directives_of() 한 곳에서 읽는다.
결정 카드 꼴(### 질문 · 배경 · 보기: · 추천)은 decision_of(), 소유자가 고른 보기는 chosen_of() 에서 읽는다.
"""
import datetime
import errno
import fcntl
import hmac
import http.client
import ipaddress
import json
import mimetypes
import os
import re
import stat
import subprocess
import sys
import threading
import time
import unicodedata
import urllib.error
import urllib.parse
import urllib.request
import uuid
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, HERE)
import inbox_watch  # noqa: E402
import session_inbox  # noqa: E402  (같은 폴더의 모듈, -I 는 스크립트 폴더를 path 에 넣지 않는다)


def env(name, default=""):
    return os.environ.get(name, "").strip() or default


# 설정은 모두 환경 변수다(README 「설정」). 기계마다 다른 값은 install.sh 가 launchd plist 에 적는다.
CONFIG = os.path.expanduser(env("FD_CONFIG", "~/.flightdeck/config.json"))
LINKS = os.path.expanduser(env("BOARD_LINKS", "~/.config/flightdeck-board/links.json"))
ADDR = env("BOARD_ADDR", "127.0.0.1")
PORT = int(env("BOARD_PORT", "7430"))  # tailscale serve 가 가리키는 곳: 모든 요청이 소유자 신원을 지녀야 한다
LOCAL_PORT = int(env("BOARD_LOCAL_PORT", "7431"))  # 에이전트 · 로컬 확인용, serve 가 가리키지 않는다(127.0.0.1 고정)
DEFAULT_PROJECT = env("BOARD_PROJECT")  # 비면 화면이 프로젝트 목록의 첫째를 고른다
TIMEOUT = 10
MAX_POST = 64 * 1024
CHUNK = 256 * 1024
# 하네스 스크래치패드(/private/tmp/claude-<uid>)와 저장소들. 작업자가 카드에 다는 그림 · 파일이 사는 곳이다.
DEFAULT_FILE_ROOTS = "~/Developments:/private/tmp/claude-%d" % os.getuid()


def roots_of(spec):
    """'a:b' -> (FILE_ROOTS, ROOT_PREFIXES). 허용 판정은 realpath(FILE_ROOTS), 조각 검사는 적힌 꼴 · realpath ·
    /private 를 뗀 꼴(/tmp → /private/tmp 같은 macOS 별칭) 어느 쪽으로 와도 뿌리를 떼도록 ROOT_PREFIXES 로."""
    given = [os.path.normpath(os.path.expanduser(p.strip())) for p in spec.split(":") if p.strip()]
    roots = [os.path.realpath(p) for p in given]
    prefixes = set(given) | set(roots)
    prefixes |= {p[len("/private"):] for p in prefixes if p.startswith("/private/")}
    return roots, sorted(prefixes, key=len, reverse=True)


FILE_ROOTS, ROOT_PREFIXES = roots_of(env("BOARD_FILE_ROOTS", DEFAULT_FILE_ROOTS))

# 미리보기 확인(/api/embed)이 대신 부를 수 있는 곳: 이 기계 tailnet 접미사 아래 이름, 그리고 정한 포트의 이 맥.
TAILNET = env("BOARD_TAILNET").lower().strip(".")  # 예: <tailnet>.ts.net (install.sh 가 tailscale 에서 읽음)
PREVIEW_PORTS = {int(p) for p in env("BOARD_PREVIEW_PORTS").split(",") if p.strip().isdigit()}

# 접근 비밀 · 소유자 로그인: 저장소 밖 파일(install.sh 가 0600 으로 만든다). 값은 응답 · 로그에 싣지 않는다.
AUTH_FILE = os.path.expanduser(env("BOARD_AUTH", "~/.config/flightdeck-board/auth.json"))
# 보낸 것은 도착이 아니다(README 「세션에 알림」): 소유자 동작과 수신함 읽기를 맞대어 오래 안 읽힌 것을 화면에 경고.
WATCH_FILE = os.path.expanduser(env("BOARD_WATCH", "~/.config/flightdeck-board/inbox-watch.json"))
UNREAD_MINUTES = max(1, int(env("BOARD_UNREAD_MINUTES", "15") or 15))
WATCH = inbox_watch.Watch(WATCH_FILE, UNREAD_MINUTES)
# 옛 판이 / 에서 구운 쿠키(값 = 설치 비밀, Path=/). 이제 굽지 않는다 - 쿠키는 포트를 가리지 않아 같은 호스트의 다른 포트 서버(미리보기)가
# 그 비밀을 받는다. / 응답이 보이는 대로 지운다(LEGACY_COOKIE_DROP).
LEGACY_COOKIE = "fdboard"
LEGACY_COOKIE_DROP = "%s=; Max-Age=0; Path=/; HttpOnly; SameSite=Strict" % LEGACY_COOKIE


def read_auth(path):
    """{"secret": str, "owner_logins": [str]} 또는 None(없거나 깨짐)."""
    try:
        with open(path) as f:
            a = json.load(f)
    except (OSError, ValueError):
        return None
    if not isinstance(a, dict) or not isinstance(a.get("secret"), str) or len(a["secret"]) < 32:
        return None
    logins = [l.strip().lower() for l in a.get("owner_logins") or [] if isinstance(l, str) and l.strip()]
    return {"secret": a["secret"], "owner_logins": logins}


AUTH = read_auth(AUTH_FILE)

# 꼬리표: 열을 가르는 것. 카드의 꼬리표 칩에서는 뺀다(열이 이미 말한다).
# 이름의 정본은 fd 의 judge.HumanStatuses · judge.LegacyHumanStatus 다(Go 시험 TestBoardKnowsHumanLabels 가 이 두 줄을 맞댄다).
# 읽기는 두 철자를 다 받는다(canon_labels) - 이관 전의 열린 카드와 옛 훅 · 옛 서버가 쓴 옛 이름. 판정 · 화면은 새 이름으로 하고,
# 서버에 **보내는 더하기**만 옛 철자다(wire_labels): 새 서버는 저장할 때 새 이름으로 바꿔 적고, 옛 서버에는 다른 기기의 옛 보드가
# 읽는 철자로 남는다. 새 철자를 직접 보내는 것은 옛 이름 읽기를 걷을 때(board-legacy-human-read-retire) 함께 바꾼다.
HUMAN_TODO, HUMAN_DONE, HUMAN_ASK, RUNNING = "status:human", "status:human-done", "status:human-ask", "status:running"
LEGACY_HUMAN = {"status:owner": HUMAN_TODO, "status:owner-done": HUMAN_DONE, "status:owner-ask": HUMAN_ASK}  # 옛 이름 -> 새 이름
WIRE_HUMAN = {new: old for old, new in LEGACY_HUMAN.items()}  # 새 이름 -> 보내는 철자(옛 이름)
STATUS_LABELS = (HUMAN_TODO, HUMAN_DONE, HUMAN_ASK, RUNNING)  # 새 이름(판정 · 화면)
CONVENTION = "human"  # /healthz 의 convention: 이 보드가 새 이름(과 옛 이름)을 읽는다 - fd-update 가 다시 설치한 뒤 이것으로 잰다
# 보드가 남기는 판단 노트의 제목 머리. 검색 낱말이기도 하다(/api/inbox 가 이 낱말로 찾는다).
NOTE_MARK = "[fdboard]"
NOTE_KIND = "decision"
# 사람 노트의 글 머리. 정본은 fd 의 board 꾸러미(view.go)다 - 새 서버는 /act 로 같은 꼴을 스스로 쓰고, 옛 서버에는 이 보드가 쓴다.
CHOICE_PREFIX = "소유자 선택: "  # 고르기 노트 본문 머리(chosen_of 가 다시 읽는다)
DONE_TEXT = "소유자: 했어"  # 「했어」 노트의 제목(머리 뒤) · 본문
MOVE_PREFIX = "소유자: 옮김 -> "  # 상태 옮기기가 남기는 노트 머리(제목 · 본문)
COMMENT_TITLE = "소유자 댓글"  # 댓글 노트의 제목(머리 뒤)
COLUMN_NAMES = {"waiting": "대기", "owner": "사람 차례", "running": "진행 중"}  # 옮기기 노트가 적는 열 이름

# 소유자: 는 사람: 의 옛 이름. 줄 하나에만 건다 - 규약 줄 · 결정 꼴 · 요약이 scan_lines 한 벌로 이것을 쓴다.
DIRECTIVE_LINE_RE = re.compile(r"^\s*(미리보기|그림|영상|파일|링크|커밋|사람|소유자|선택)\s*:\s*(.*?)\s*$")
SHA_RE = re.compile(r"\b[0-9a-f]{7,40}\b")


def fenced_lines(lines):
    """줄마다 코드 덩이 울타리(여는 줄 · 닫는 줄과 그 사이)인가. 줄 앞뒤 공백은 걷고 잰다. 닫히지 않은 울타리는 끝까지.
    울타리 꼴은 CommonMark 를 따른다(들여쓰기는 따지지 않는다 - Go 판 fencedLines 와 같다): 여는 줄은 ``` 또는 ~~~ 3개 이상, ``` 로 여는
    줄의 나머지에 백틱이 있으면 울타리가 아니다. 닫는 줄은 여는 글자와 같은 글자만 여는 길이 이상이다(뒤에 공백만)."""
    out, ch, n = [], "", 0
    for line in lines:
        t = line.strip()
        c, k = fence_run(t)
        if not n:
            opens = k >= 3 and (c == "~" or "`" not in t[k:])
            if opens:
                ch, n = c, k
            out.append(opens)
            continue
        out.append(True)
        if c == ch and k >= n and k == len(t):
            n = 0
    return out


def fence_run(t):
    """t 머리의 ` 또는 ~ 연속 -> (글자, 길이). 머리가 둘 다 아니면 ("", 0)."""
    if not t or t[0] not in "`~":
        return "", 0
    k = 1
    while k < len(t) and t[k] == t[0]:
        k += 1
    return t[0], k


def scan_lines(body):
    """본문 한 번의 줄 해석 -> (줄, 코드 덩이 표, 규약 줄이 차지한 줄 표, [(키, 값, 첫 줄, 끝 줄)]).

    줄 경계는 str.splitlines 하나다(단독 CR · U+2028 도 줄 끝). 코드 덩이 안의 줄은 규약 줄이 아니다. 값이 빈 규약 줄은 다음 빈칸 아닌 줄
    (코드 덩이 밖) 통째가 값이다. 규약 줄 · 결정 꼴이 이 하나를 쓴다(Go 판 scanLines 와 같다).
    """
    lines = (body or "").splitlines()
    fenced = fenced_lines(lines)
    owned = [False] * len(lines)
    hits = []
    i = 0
    while i < len(lines):
        m = None if fenced[i] else DIRECTIVE_LINE_RE.match(lines[i])
        if not m:
            i += 1
            continue
        key, val, last = m.group(1), m.group(2), i
        if val == "":
            j = i + 1
            while j < len(lines) and not fenced[j] and not lines[j].strip():
                j += 1
            if j >= len(lines) or fenced[j]:
                i += 1
                continue
            val, last = lines[j].strip(), j
        for k in range(i, last + 1):
            owned[k] = True
        hits.append((key, val, i, last))
        i = last + 1
    return lines, fenced, owned, hits


def safe_link(url):
    """링크: 줄 주소가 걸 수 있는 주소인가(화면 hrefOf 와 같은 규칙): 절대 http · https, 호스트가 있고, 사용자 정보(@)가 없다."""
    if not url.startswith(("https://", "http://")) or any(c.isspace() for c in url):
        return False
    try:
        parts = urllib.parse.urlsplit(url)
        return "@" not in parts.netloc and bool(parts.hostname)
    except ValueError:
        return False


# ---- 순수 규칙 -------------------------------------------------------------

def canon_label(label):
    """옛 이름이면 새 이름, 아니면 그대로. 순수 함수."""
    return LEGACY_HUMAN.get(label, label)


def canon_labels(labels):
    """꼬리표를 새 이름으로 읽은 집합. 순수 함수. 판정은 모두 이것으로 한다(두 철자를 한 자리에서 접는다)."""
    return {canon_label(l) for l in labels or []}


def wire_labels(names):
    """서버에 더하기로 보낼 철자. 순수 함수. 사람 상태의 새 이름은 옛 철자로 보낸다(새 서버는 새 이름으로 바꿔 적는다)."""
    return [WIRE_HUMAN.get(n, n) for n in names or []]


def spelled(labels, names):
    """카드에 실제로 붙은 철자 중 새 이름이 names 에 드는 것(빼기 요청용). 순수 함수. 옛 서버는 이름을 안 바꾸므로 붙은 철자 그대로 뺀다."""
    return [l for l in labels or [] if canon_label(l) in names]


def column_of(item, claimed):
    if item.get("State") in ("done", "dropped"):
        return "done"
    labels = canon_labels(item.get("Labels"))
    if RUNNING in labels or item["ID"] in claimed:
        return "running"
    if labels & {HUMAN_TODO, HUMAN_DONE, HUMAN_ASK}:
        return "owner"
    return "waiting"


def owner_state_of(labels):
    """사람 차례 열 안의 묶음: todo(담당자가 할 일) · back(조정자에게 돌아간 것) · ''."""
    labels = canon_labels(labels)
    if HUMAN_DONE in labels or HUMAN_ASK in labels:
        return "back"
    if HUMAN_TODO in labels:
        return "todo"
    return ""


def github_url(remote):
    """git remote 주소 -> https://github.com/<org>/<repo>, 깃허브가 아니면 ''."""
    remote = (remote or "").strip()
    m = re.match(r"^(?:git@github\.com:|ssh://git@github\.com/|https://github\.com/)([^/]+/[^/]+?)(?:\.git)?/?$", remote)
    return "https://github.com/" + m.group(1) if m else ""


def preview_url_of(val, base):
    """미리보기 줄 값 -> 전체 URL, 못 만들면 ''. 주소 뒤 쿼리 · 경로 · 조각(? / #)만 적었으면 기본 주소에 붙인다."""
    if val.startswith(("https://", "http://")):
        return val
    if val.startswith(("?", "/", "#")) and base.startswith(("https://", "http://")):
        return urllib.parse.urljoin(base, val)
    return ""


def directives_of(body, bases=None):
    """본문의 규약 줄을 모은다. 한 종류 여러 줄 가능, 모르는 접두어는 본문 그대로.
    bases: {"repo": GitHub 주소(커밋 링크), "preview": 그 프로젝트 미리보기 주소(상대 미리보기 줄)}."""
    bases = bases or {}
    repo_url = bases.get("repo") or ""
    d = {"previews": [], "preview_missing": [], "images": [], "videos": [], "files": [], "links": [], "commits": [],
         "owner": [], "choices": []}
    for key, val, _, _ in scan_lines(body)[3]:
        if key == "미리보기":
            url = preview_url_of(val, bases.get("preview") or "")
            d["previews" if url else "preview_missing"].append(url or val)
        elif key == "그림":
            d["images"].append(val)
        elif key == "영상":
            d["videos"].append(val)
        elif key == "파일":
            d["files"].append(val)
        elif key == "링크":
            name, _, url = val.rpartition("|")
            url = url.strip()
            if safe_link(url):
                d["links"].append({"name": name.strip() or url, "url": url})
        elif key == "커밋":
            for sha in SHA_RE.findall(val):
                d["commits"].append({"sha": sha, "url": repo_url + "/commit/" + sha if repo_url else ""})
        elif key in ("사람", "소유자"):
            d["owner"].append(val)
        elif key == "선택":
            d["choices"] += [c.strip() for c in val.split("|") if c.strip()]
    return d


# 결정 카드 본문 꼴(README 「사람에게 고르게 할 때」): ### 질문 / ### 배경 / ### 보기: 이름 / ### 추천
DECISION_HEAD_RE = re.compile(r"^###\s+(질문|배경|추천|보기\s*[:：]\s*(.+?))\s*$")
COLON_HEAD_RE = re.compile(r"^(질문|배경|추천|보기)\s*[:：]\s*(.*?)\s*$")  # 줄 맨 앞만(목록 · 들여쓰기 안은 내용)
OPTION_ITEM_RE = re.compile(r"^[-*]\s+(.+?)\s*[:：]\s+(.+?)\s*$")  # 「보기:」 아래 「- 이름: 설명」
RECOMMEND_MARK = "(추천)"
JUDGE_RE = re.compile(r"^\s*[-*]?\s*((?:Claude|Codex|Fable|Opus|astra)[^:：]{0,30}?)\s*[:：]\s*(.+?)\s*$", re.I)  # 판정자는 콜론 앞 전체
SPLIT_WORDS = ("의견 갈림", "의견이 갈", "갈렸")


def bare_choice(name):
    """보기 이름에서 끝의 「(추천)」을 뗀 것. 본문 머리와 선택: 줄을 이걸로 맞댄다."""
    name = (name or "").strip()
    if name.endswith(RECOMMEND_MARK):
        name = name[:-len(RECOMMEND_MARK)].rstrip()
    return name


def decision_sections(body):
    """본문을 결정 꼴 머리로 나눈다 -> [(머리, 보기 이름 또는 None, 내용 글, [(내용 줄, 코드 덩이 안인가)])]. 규약 줄은 내용에서 뺀다.

    머리는 두 꼴을 같게 읽는다: 「### 질문」 · 「### 보기: 이름」 머리 줄, 또는 줄 맨 앞의 「질문: 내용」 ·
    「보기:」(아래 「- 이름: 설명」 목록이 보기 하나씩, 들여 쓴 이음 줄은 그 보기 본문) 줄.
    """
    out, cur, option_list = [], None, False
    lines, fenced, owned, _ = scan_lines(body)
    for li, line in enumerate(lines):
        if owned[li]:
            continue  # 규약 줄(값이 다음 줄이면 그 줄까지)은 절 글이 아니다 - 한 줄씩 다시 재지 않는다
        if fenced[li]:
            if cur is not None:
                cur[2].append((line, True))  # 코드 덩이 안은 머리가 아니라 그 절의 글이다
            continue
        m, c = DECISION_HEAD_RE.match(line.strip()), COLON_HEAD_RE.match(line)
        item = OPTION_ITEM_RE.match(line) if option_list else None
        if m or c:
            kind, name, rest = (m.group(1), m.group(2), "") if m else (c.group(1), None, c.group(2))
            if kind.startswith("보기"):
                kind, name = "보기", name if m else (rest or None)
                rest = ""
            option_list = c is not None and kind == "보기" and name is None
            cur = None if option_list else (kind, name, [(rest, False)] if rest else [])
            if cur:
                out.append(cur)
        elif item:
            cur = ("보기", item.group(1), [(item.group(2), False)])
            out.append(cur)
        elif line.strip().startswith("## ") or line.strip().startswith("### "):
            cur, option_list = None, False  # 꼴 밖의 머리가 나오면 그 절은 끝난다
        elif cur is not None:
            cur[2].append((line, False))
    return [(k, n, section_text(ls), ls) for k, n, ls in out]


def section_text(rows):
    """절의 내용 줄 [(줄, 코드 덩이 안인가)] -> 앞뒤 공백을 걷은 글."""
    return "\n".join(line for line, _ in rows).strip()


def judges_of(rows, names):
    """추천 절의 판정자 줄(Claude: … / Codex: …)과 그 줄이 처음 이름 댄 보기. 갈림 여부를 함께 낸다.
    rows 는 절의 내용 줄 [(줄, 코드 덩이 안인가)]다 - 코드 덩이 안의 판정자 꼴 줄은 예시 글이라 나머지 글에 남고, 갈림 낱말도 코드 덩이
    밖 줄에서만 센다(Go 판 judgesOf 와 같다)."""
    judges, rest = [], []
    for line, fenced in rows:
        m = None if fenced else JUDGE_RE.match(line)
        if not m:
            rest.append(line)
            continue
        said = m.group(2)
        hits = [(said.find(n), n) for n in names if n and n in said]
        judges.append({"who": m.group(1), "text": said, "pick": min(hits)[1] if hits else ""})
    picks = {j["pick"] for j in judges if j["pick"]}
    split = len(picks) > 1 or any(w in l for l, f in rows if not f for w in SPLIT_WORDS)
    return judges, split, "\n".join(rest).strip()


def decision_of(body, choices):
    return decision_parts(body, choices)[0]


def first_line(rows):
    """절의 내용 줄 [(줄, 코드 덩이 안인가)]에서 코드 덩이 밖의 첫 비지 않은 줄(앞뒤 공백 걷음). 없으면 ''."""
    return next((l.strip() for l, f in rows if not f and l.strip()), "")


def decision_parts(body, choices):
    """-> (결정 묶음, 카드 요약 한 줄). 결정 꼴이 있으면 {question, background, options, recommendation, judges, split, recommended},
    없으면 (None, ''). 요약은 질문 절의 코드 덩이 밖 첫 줄이다(Go 판 decisionOf 의 셋째 값과 같다).

    보기 이름은 선택: 줄의 보기와 「(추천)」을 뗀 채로 맞대고, 버튼이 보낼 값(choice)은 선택: 줄의 원문이다.
    """
    secs = decision_sections(body)
    q = next(((t, rows) for k, _, t, rows in secs if k == "질문"), None)
    opts = [(n, t) for k, n, t, _ in secs if k == "보기"]
    if q is None or not opts:
        return None, ""
    question, q_rows = q
    by_bare = {bare_choice(c): c for c in choices}
    options = []
    for name, text in opts:
        raw = by_bare.get(bare_choice(name), "")
        options.append({"name": bare_choice(name), "body": text, "choice": raw,
                        "recommended": name.strip().endswith(RECOMMEND_MARK) or raw.endswith(RECOMMEND_MARK)})
    rec_rows = next((rows for k, _, _, rows in secs if k == "추천"), [])
    judges, split, rec_rest = judges_of(rec_rows, [o["name"] for o in options])
    rec = next((o["name"] for o in options if o["recommended"]), "")
    return {"question": question, "background": next((t for k, _, t, _ in secs if k == "배경"), ""),
            "options": options, "recommendation": rec_rest, "judges": judges, "split": split,
            "recommended": rec, "chosen": ""}, first_line(q_rows)


def note_title(rest):
    """사람 노트의 제목: NOTE_MARK 와 빈칸 하나 뒤의 글. 순수 함수."""
    return "%s %s" % (NOTE_MARK, rest)


def human_note_act(j):
    """사람 노트가 무슨 동작의 자취인가: choose · done · move · note, 사람 노트가 아니거나 모르는 꼴이면 ''. 순수 함수.
    제목과 본문을 둘 다 본다 - 댓글 본문은 자유 입력이라 「소유자 선택: …」 으로 시작할 수 있다(Go 의 board.HumanNoteAct 와 같은
    규칙, 표 cards.json 의 human_note_act 가 맞댄다)."""
    if not is_owner_note(j):
        return ""
    t, b = j.get("Title") or "", j.get("Body") or ""
    if t.startswith(note_title(CHOICE_PREFIX)) and b.startswith(CHOICE_PREFIX):
        return "choose"
    if t == note_title(DONE_TEXT) and b == DONE_TEXT:
        return "done"
    if t.startswith(note_title(MOVE_PREFIX)) and b.startswith(MOVE_PREFIX):
        return "move"
    if t == note_title(COMMENT_TITLE):
        return "note"
    return ""


def note_order(j):
    """노트를 늦은 순으로 놓는 열쇠: 때, 때가 같으면 id(원장 정렬 at DESC, id DESC 와 같다). 순수 함수."""
    return at_key(j), j.get("ID") or ""


def chosen_of(judgments, labels):
    """사람이 보드에서 고른 보기(가장 늦은 고르기 노트, 때가 같으면 id 가 큰 것). 조정자가 다시 묻는 중(status:human)이면 ''.
    고르기 노트는 human_note_act 로 가린다(제목과 본문 둘 다)."""
    if HUMAN_TODO in canon_labels(labels):
        return ""
    picks = [j for j in judgments or [] if human_note_act(j) == "choose"]
    return max(picks, key=note_order)["Body"][len(CHOICE_PREFIX):].strip() if picks else ""


def summary_of(body):
    """요약 한 줄: 규약 줄이 차지한 줄(빈 `그림:` 다음 줄의 값까지) · 코드 덩이 안의 줄 · 장부 머리 줄이 아닌 첫 줄, 앞뒤 공백을 걷고 200자.
    줄 해석은 scan_lines 한 벌이다(Go 판 summaryOf 와 같다)."""
    lines, fenced, owned, _ = scan_lines(body)
    for li, line in enumerate(lines):
        line = line.strip()
        if line and not owned[li] and not fenced[li] and not line.startswith("(Artifact 장부"):
            return line[:200]
    return ""


def card_of(item, claimed, bases=None):
    body = item.get("Body") or ""
    d = directives_of(body, bases)
    repo_url = (bases or {}).get("repo") or ""
    decision, decision_summary = decision_parts(body, d["choices"])
    labels = item.get("Labels") or []
    if not d["commits"] and item.get("LandedRef"):
        d["commits"] = [{"sha": item["LandedRef"],
                         "url": repo_url + "/commit/" + item["LandedRef"] if repo_url else ""}]
    return {
        "id": item["ID"],
        "title": item.get("Title") or item["ID"],
        "summary": decision_summary[:200] if decision else summary_of(body),
        "decision": decision,
        "labels": [l for l in labels if canon_label(l) not in STATUS_LABELS],
        "status_labels": [l for l in STATUS_LABELS if l in canon_labels(labels)],  # 새 이름으로(화면은 이것만 본다)
        "owner_state": owner_state_of(labels),
        "state": item.get("State"),
        "close_reason": item.get("CloseReason") or "",
        "column": column_of(item, claimed),
        "claimed": item["ID"] in claimed,
        "created_at": item.get("CreatedAt"),
        "closed_at": item.get("ClosedAt"),
        "updated_at": item.get("ClosedAt") or item.get("CreatedAt"),
        **d,
    }


def claimed_ids(dash):
    ids = set()
    for s in dash.get("sessions") or []:
        for c in (s.get("view") or {}).get("Claims") or []:
            # 서버 판에 따라 선점이 항목 id 문자열이거나 {ItemID, ReleasedAt} 객체다
            if isinstance(c, str):
                ids.add(c)
            elif isinstance(c, dict) and c.get("ItemID") and not c.get("ReleasedAt"):
                ids.add(c["ItemID"])
    return ids


def add_claimed_items(dash, project):
    """새 flightdeck 은 선점된 항목을 open_items 에서 뺀다. 진행 중 열에 보이도록 하나씩 읽어 붙인다. 그 카드의 표지(끌어 옮기기의
    기대값)와 자식 셈은 같은 응답의 view · family 다(한 스냅숏) - 목록의 open_marks · open_families 에는 없다."""
    items = dash.setdefault("open_items", []) or []
    dash["open_items"] = items
    marks = dash.get("open_marks") if isinstance(dash.get("open_marks"), dict) else {}
    dash["open_marks"] = marks
    fams = dash.get("open_families") if isinstance(dash.get("open_families"), dict) else {}
    dash["open_families"] = fams
    have = {i.get("ID") for i in items}
    for iid in sorted(claimed_ids(dash) - have):
        code, body = fd_get(item_path(iid), project=project)
        if code == 200 and isinstance(body.get("item"), dict):
            items.append(body["item"])
            mark = mark_of_view(body.get("view"))
            if mark:
                marks[iid] = mark
            if isinstance(body.get("family"), dict):
                fams[iid] = body["family"]  # 선점된 부모의 셈은 같은 응답(한 스냅숏)의 가족 칸에서


def mark_of_view(view):
    """fd 의 view(또는 open_marks 의 한 값) -> 카드 표지 {"rev", "column"}, 못 읽으면 None. 순수 함수."""
    if not isinstance(view, dict):
        return None
    rev, col = view.get("rev"), view.get("column")
    if isinstance(rev, int) and not isinstance(rev, bool) and isinstance(col, str) and col:
        return {"rev": rev, "column": col}
    return None


def with_mark(card, mark):
    """카드에 표지를 싣는다. 표지가 있으면 보이는 열이 표지의 열이다 - 끌어 옮기기가 그 열을 기대값으로 보내므로, 사람이 본 열과
    보내는 열이 같아야 한다(카드의 열은 대시보드의 세션 선점에서 따로 읽어 시점이 다를 수 있다). 옛 서버는 표지가 없다(None)."""
    card["mark"] = mark
    if mark:
        card["column"] = mark["column"]
    return card


def children_closed(state, fam):
    """열린 부모의 「닫을 차례」 칩 판정. 순수 함수. fam 은 fd 의 자식 셈({"open", "total"} - dashboard.json 의 open_families 한 값,
    또는 GET 항목의 family)이다. 부모가 열려 있고 자식이 있고(total > 0) 다 닫혔으면(open == 0) 참이다. 자식을 뗀 0/0 · 셈을 못 읽음
    (칸 없음 · 꼴이 다름 - 옛 서버)은 거짓이다 - 안 보임은 「다 닫힘」이 아니다. 부모는 자동으로 닫히지 않는다: 이 칩이 그 차례를 보인다."""
    if state in ("done", "dropped") or not isinstance(fam, dict):
        return False
    total, opened = fam.get("total"), fam.get("open")
    if not all(isinstance(v, int) and not isinstance(v, bool) for v in (total, opened)):
        return False
    return total > 0 and opened == 0


def with_family(card, fam):
    """카드에 자식 셈과 「닫을 차례」 칩 판정을 싣는다(children_closed). 셈이 없으면 children 은 None 이다."""
    ok = isinstance(fam, dict) and all(isinstance(fam.get(k), int) and not isinstance(fam.get(k), bool) for k in ("open", "total"))
    card["children"] = {"open": fam["open"], "total": fam["total"]} if ok else None
    card["children_closed"] = children_closed(card.get("state"), fam)
    return card


def item_card(body, bases=None):
    """fd 항목 응답(GET /api/v1/items/{id}) -> 상세 카드. 순수 함수. 새 서버는 같은 스냅숏의 view 가 열 · 고른 보기를 준다. 옛
    서버(view 없음)는 보드가 판단에서 읽는다(같은 규칙 - cards.json 이 Go 와 맞댄다)."""
    view = body.get("view") if isinstance(body.get("view"), dict) else None
    card = with_family(with_mark(card_of(body["item"], set(), bases), mark_of_view(view)), body.get("family"))
    if card["decision"]:
        chosen = view.get("chosen") if view else None
        card["decision"]["chosen"] = chosen if isinstance(chosen, str) else \
            chosen_of(body.get("judgments"), body["item"].get("Labels"))
    return card


def board_of(project, dash, closed, bases=None):
    claimed = claimed_ids(dash)
    marks = dash.get("open_marks") if isinstance(dash.get("open_marks"), dict) else {}
    fams = dash.get("open_families") if isinstance(dash.get("open_families"), dict) else {}
    cards = [with_family(with_mark(card_of(i, claimed, bases), mark_of_view(marks.get(i.get("ID")))), fams.get(i.get("ID")))
             for i in dash.get("open_items") or []]
    cards += [with_family(with_mark(card_of(i, claimed, bases), None), None) for i in closed.get("items") or []]
    counts = {k: 0 for k in ("owner", "running", "waiting", "done")}
    for c in cards:
        counts[c["column"]] += 1
    total = closed.get("total")  # 원장의 닫힌 항목 전체 수(불러온 장 수가 아니다). 옛 서버는 없어 불러온 수로 둔다
    if isinstance(total, int) and not isinstance(total, bool) and total > counts["done"]:
        counts["done"] = total
    return {"project": project, "at": dash.get("at"), "counts": counts, "repo": (bases or {}).get("repo") or "", "cards": cards}


def move_labels(target):
    """열 이름 -> (더할 꼬리표, 뺄 꼬리표), 둘 다 새 이름. 끝남은 여기서 다루지 않는다(닫기는 조정자가 커밋과 함께).
    Go 의 board.MoveLabels 와 같은 답(뺄 것은 STATUS_LABELS 순서), 표 cards.json 의 move_labels 가 맞댄다."""
    if target == "running":
        return [RUNNING], [HUMAN_TODO, HUMAN_DONE, HUMAN_ASK]
    if target == "owner":
        return [HUMAN_TODO], [HUMAN_DONE, HUMAN_ASK, RUNNING]
    if target == "waiting":
        return [], list(STATUS_LABELS)
    return None


def embed_verdict(headers):
    """미리보기 응답 머리 -> (보드 iframe 안에서 열리는가, 까닭).

    보드는 스레드 Godot 를 iframe 안에서 돌리려고 COEP 를 건다. 그러면 iframe 문서는
    COEP 와 함께 Cross-Origin-Resource-Policy(cross-origin · same-site)를 보내야 열린다(브라우저 실측)."""
    h = {k.lower(): (v or "").strip().lower() for k, v in headers.items()}
    if h.get("x-frame-options") in ("deny", "sameorigin"):
        return False, "X-Frame-Options=%s" % h["x-frame-options"]
    if "frame-ancestors" in h.get("content-security-policy", ""):
        return False, "CSP frame-ancestors"
    if h.get("cross-origin-embedder-policy", "unsafe-none") in ("", "unsafe-none"):
        return False, "Cross-Origin-Embedder-Policy 없음"
    if h.get("cross-origin-resource-policy") not in ("cross-origin", "same-site"):
        return False, "Cross-Origin-Resource-Policy: cross-origin 없음(미리보기 서버가 보내야 함)"
    return True, "iframe 으로 열림"


LABEL_RE = re.compile(r"^[a-z0-9-]+$")


def embed_allowed(url, tailnet=None, ports=None):
    """(부를 수 있나, 까닭). 이 기계 tailnet 접미사 아래 이름(포트 무관), 또는 PREVIEW_PORTS 의 localhost · 127.0.0.1 만.
    사용자 정보 · 이상한 이름은 거절한다(보드가 아무 곳이나 대신 부르는 창구가 되지 않게)."""
    tailnet = TAILNET if tailnet is None else tailnet
    ports = PREVIEW_PORTS if ports is None else ports
    try:
        u = urllib.parse.urlparse(url or "")
        port = u.port or (443 if u.scheme == "https" else 80)
    except ValueError:
        return False, "주소를 못 읽음"
    host = (u.hostname or "").lower()
    if u.scheme not in ("http", "https") or "@" in u.netloc:
        return False, "http(s) 주소만, 사용자 정보 없이"
    if host in ("localhost", "127.0.0.1"):
        return (True, "") if port in ports else (False, "이 맥은 미리보기 포트(BOARD_PREVIEW_PORTS)만 미리 확인함")
    if tailnet and host.endswith("." + tailnet) and all(LABEL_RE.match(p) for p in host[:-len(tailnet) - 1].split(".")):
        return True, ""
    return False, "이 기계 tailnet(BOARD_TAILNET) 이름 · 미리보기 포트의 이 맥만 미리 확인함"


class NoRedirect(urllib.request.HTTPRedirectHandler):
    """리다이렉트는 따라가지 않는다: 허용한 이름이 바깥 · 내부 주소로 넘기는 길(SSRF)을 막는다."""

    def redirect_request(self, req, fp, code, msg, headers, newurl):
        return None


EMBED_OPENER = urllib.request.build_opener(NoRedirect)


def embed_check(url):
    """보드가 대신 HEAD 를 쳐 본다. 허용 목록(embed_allowed)만, 리다이렉트는 안 따라간다."""
    ok, why = embed_allowed(url)
    if not ok:
        return {"ok": False, "reason": why}
    try:
        with EMBED_OPENER.open(urllib.request.Request(url, method="HEAD"), timeout=5) as r:
            ok, why = embed_verdict(dict(r.headers))
    except urllib.error.HTTPError as e:
        ok, why = False, ("리다이렉트(HTTP %d)는 따라가지 않음" % e.code) if 300 <= e.code < 400 else "HTTP %d" % e.code
    except (urllib.error.URLError, OSError) as e:
        ok, why = False, "미리보기 서버에 닿지 않음(%s)" % getattr(e, "reason", e)
    return {"ok": ok, "reason": why}


def is_owner_note(j):
    """보드가 남긴 소유자 노트: 제목 머리 [fdboard] 이고 세션이 없다(보드는 세션 없이 쓴다). 세션이 [fdboard] 제목을
    흉내 내 쓴 노트는 소유자 노트가 아니다(수신함이 받는 세션의 믿음의 기준이라서)."""
    return (j.get("Title") or "").startswith(NOTE_MARK) and not j.get("SessionID")


# 이 보드를 부르는 이름만(DNS 리바인딩 막기). X-Forwarded-Host 는 믿지 않는다. 이름은 판정의 근거가 아니다
# (위조할 수 있다): 신원은 어느 포트로 왔는지(PORT · LOCAL_PORT)와 access_denied 가 가른다.
# 루프백 밖의 이름(tailnet 이름:포트 등)은 BOARD_HOSTS 로 준다(install.sh 가 tailscale 에서 읽어 적는다).
BOARD_HOSTS = {"127.0.0.1:%d" % PORT, "localhost:%d" % PORT} | {
    h.strip().lower() for h in env("BOARD_HOSTS").split(",") if h.strip()}
LOCAL_HOSTS = {"127.0.0.1:%d" % LOCAL_PORT, "localhost:%d" % LOCAL_PORT}
SECRET_HEADER = "X-Board-Secret"  # 로컬 포트의 쓰기가 지녀야 하는 설치 비밀


def host_ok(headers, hosts=None):
    return (headers.get("Host") or "").strip().lower() in (BOARD_HOSTS if hosts is None else hosts)


def same_origin(headers, hosts=None):
    """쓰기는 이 보드 자신의 페이지에서 온 것만. (통과, 까닭)."""
    sfs = (headers.get("Sec-Fetch-Site") or "").strip()
    origin = (headers.get("Origin") or "").strip()
    if sfs and sfs != "same-origin":
        return False, "Sec-Fetch-Site=%s" % sfs
    if origin:
        hosts = BOARD_HOSTS if hosts is None else hosts
        host = urllib.parse.urlparse(origin).netloc.lower()
        if host not in hosts:
            return False, "Origin %s 이 이 보드(%s)가 아님" % (host, ", ".join(sorted(hosts)))
    if not sfs and not origin:
        return False, "Origin 도 Sec-Fetch-Site 도 없음"
    return True, "같은 출처"


def access_denied(headers, path, method="GET", local=False, auth=None):
    """'' 이면 통과, 아니면 거절 까닭. host_ok 를 지난 요청에만 부른다. Host 이름은 보지 않는다(위조할 수 있다).

    - 바깥 포트(PORT, tailscale serve 가 가리킴): 모든 요청이 serve 가 붙이는 Tailscale-User-Login 을 지니고 그것이
      소유자 로그인 목록에 있어야 한다. 헤더 없음(태그 기기 · Host 위조 포함)은 거절. / 밖(/api/* · /file)은 이 보드의
      페이지에서 온 요청이어야 한다(fetch_site_denied - 다른 사이트 · 같은 호스트 다른 포트가 소유자 브라우저로 부르는 길).
      쿠키는 쓰지 않는다: 쿠키는 포트를 가리지 않아 같은 호스트의 다른 포트 서버가 그 값을 받는다.
    - 로컬 포트(LOCAL_PORT, 127.0.0.1 고정, serve 가 안 가리킴): 신원 헤더 없이 읽기를 받고, 쓰기는 설치 비밀
      (X-Board-Secret)을 요구한다.
    바깥에서 이 헤더를 위조할 수 없는 것은 두 포트가 루프백에만 묶였을 때다(check_bind).
    같은 사용자의 로컬 프로세스는 비밀 파일을 읽고 헤더를 흉내 낼 수 있다(README 「접근」)."""
    auth = AUTH if auth is None else auth
    if not auth:
        return "접근 설정(%s)이 없음: board/install.sh 를 다시 돌린다" % AUTH_FILE
    if local:
        if method in ("GET", "HEAD"):
            return ""
        given = (headers.get(SECRET_HEADER) or "").strip()
        return "" if given and hmac.compare_digest(given.encode(), auth["secret"].encode()) else \
            "로컬 포트의 쓰기는 %s(설치 비밀)가 있어야 함" % SECRET_HEADER
    login = (headers.get("Tailscale-User-Login") or "").strip().lower()
    if not login:
        return "tailnet 신원(Tailscale-User-Login)이 없음: tailscale serve 로만 부른다(로컬 확인은 %d 포트)" % LOCAL_PORT
    if login not in auth["owner_logins"]:
        return "소유자 로그인이 아님"
    if path in ("/", "/index.html", "/healthz"):
        return ""
    return fetch_site_denied(headers, method)


def fetch_site_denied(headers, method):
    """'' 이면 이 보드의 페이지에서 온 요청이다. 브라우저가 붙이는 Sec-Fetch-Site 로 가른다(페이지가 못 고친다):
    same-origin 만 받고, 사람이 주소 줄에 친 것(none)은 읽기(GET · HEAD)만. same-site(같은 호스트 다른 포트 · 하위 이름)와
    cross-site 는 거절. 머리가 없으면(이 머리를 안 붙이는 옛 브라우저 · 브라우저 밖 도구) 거절이다 - 닫힌 쪽. 로컬 포트의 도구는
    이 판정을 안 탄다(access_denied 의 local 갈래)."""
    sfs = (headers.get("Sec-Fetch-Site") or "").strip().lower()
    if sfs == "same-origin" or (sfs == "none" and method in ("GET", "HEAD")):
        return ""
    if not sfs:
        return "Sec-Fetch-Site 가 없음: 이 보드의 페이지에서 연다(이 머리를 붙이는 브라우저 - README 「접근」)"
    return "이 보드의 페이지에서 온 요청이 아님(Sec-Fetch-Site=%s)" % sfs[:32]


def loopback_host(host):
    """이 맥 자신인가(fd 클라이언트의 IsLoopbackHost 와 같은 규칙): 이름은 localhost 하나, 주소는 127.0.0.0/8 · ::1(IPv4 사상 포함)."""
    h = (host or "").strip().lower().rstrip(".").strip("[]")
    if h == "localhost":
        return True
    try:
        a = ipaddress.ip_address(h)
    except ValueError:
        return False
    return (getattr(a, "ipv4_mapped", None) or a).is_loopback


def check_bind(addr):
    """보드는 루프백에만 묶는다. 바깥 주소에 열면 Tailscale-User-Login 을 누구나 위조할 수 있다."""
    if loopback_host(addr):
        return
    raise SystemExit("BOARD_BIND_REFUSED: BOARD_ADDR=%s 는 루프백이 아님. 보드는 127.0.0.1 에만 열고 "
                     "바깥에는 tailscale serve 로만 낸다" % addr)


SECRET_WORDS = ("key", "secret", "token", "credential", "password", "passwd", "private", "auth",  # 조각 안 어디든(serviceAccountKey 도), 오탐은 감수
                "netrc", "pgpass", "npmrc", "pypirc")  # 자격 파일류
# 보이지 않는 글자의 명시 목록(fd 첨부 invisibleRanges 와 한 벌 - 대조 시험이 맞댄다): 서식 글자(유니코드 15 의 Cf 전부)와 기본 무시 글자 가운데
# Mn(U+034F · U+17B4..17B5 · U+180B..180F · 이체 선택자 U+FE00..FE0F · U+E0100..E01EF). unicodedata 를 안 쓰는 까닭: 보드가 도는 3.9 는
# 유니코드 13 이라 U+0890 · U+0891 · U+13439..1343F · U+180F 를 모른다. 이 목록을 지운 꼴에서도 이름 규칙을 잰다(s<U+200B>ecret).
# 결합 등급이 0 아닌 글자는 없다(정규화의 결합 문자 재정렬이 이 글자를 ASCII 글자 너머로 옮기지 않는다).
INVISIBLE_RANGES = ((0x00AD, 0x00AD), (0x034F, 0x034F), (0x0600, 0x0605), (0x061C, 0x061C), (0x06DD, 0x06DD), (0x070F, 0x070F),
                    (0x0890, 0x0891), (0x08E2, 0x08E2), (0x17B4, 0x17B5), (0x180B, 0x180F), (0x200B, 0x200F), (0x202A, 0x202E),
                    (0x2060, 0x2064), (0x2066, 0x206F), (0xFE00, 0xFE0F), (0xFEFF, 0xFEFF), (0xFFF9, 0xFFFB), (0x110BD, 0x110BD),
                    (0x110CD, 0x110CD), (0x13430, 0x1343F), (0x1BCA0, 0x1BCA3), (0x1D173, 0x1D17A), (0xE0001, 0xE0001), (0xE0020, 0xE007F),
                    (0xE0100, 0xE01EF))
_INVISIBLE = dict.fromkeys(c for lo, hi in INVISIBLE_RANGES for c in range(lo, hi + 1))  # str.translate 가 지우는 표
# 여러 조각 낱말은 조각 사이 a-z0-9 아닌 글자를 건너뛴다(id_rsa.txt · ID-RSA.md). ssh 키 이름은 앞이 처음이거나 a-z0-9 아닌 글자일 때만(android-rsa.md 통과).
SECRET_JOINED = re.compile(r"(?:^|[^a-z0-9])id[^a-z0-9]*(?:rsa|dsa|ecdsa|ed25519)|service[^a-z0-9]*account|admin[^a-z0-9]*sdk"
                           r"|kube[^a-z0-9]*config")
# 점으로 자른 조각 가운데 첫 조각이 아닌 것이 이것이면(prod.env.json · cert.pem.txt), env.ts · vite-env.d.ts 는 통과
SECRET_TOKENS = {"env", "dotenv", "pem", "p8", "p12", "pfx", "jks", "keystore", "ppk", "kdbx"}
DOT_ALLOWED = {".claude", ".playwright-mcp"}  # 작업자 워크트리 · 스크린숏이 사는 곳
# 내용 머리 비밀 꼴(fd 첨부 blob.SecretHead 와 한 벌 - 대조 시험이 맞댄다). 표지는 앞 HEAD_LEN 안에서 시작하고, 읽는 폭은 가장 긴 표지까지.
SECRET_HEAD = re.compile(rb"-----BEGIN (?:[A-Z0-9]{1,10} ){0,4}PRIVATE KEY(?: BLOCK)?-----"
                         rb"|---- BEGIN SSH2 ENCRYPTED PRIVATE KEY ----"
                         rb"|PuTTY-User-Key-File-[0-9]{1,3}:"
                         rb"|AGE-SECRET-KEY-1[0-9A-Z]{58}"
                         rb"|[Aa][Ww][Ss]_[Ss][Ee][Cc][Rr][Ee][Tt]_[Aa][Cc][Cc][Ee][Ss][Ss]_[Kk][Ee][Yy][\"'\x60]?[ \t\r\n]{0,32}[=:][ \t\r\n]{0,32}[\"'\x60]?"
                         rb"[A-Za-z0-9/+]{40}")  # aws: JSON · YAML · export · 마크다운 백틱 꼴, 공백은 \s 말고 묶음(\v 차이)으로 32 까지(읽는 폭)
HEAD_LEN = 512
HEAD_MARKER_MAX = 128  # 가장 긴 표지(aws 갈래)의 바이트 수
HEAD_SCAN_LEN = HEAD_LEN + 2 * HEAD_MARKER_MAX  # 두 배는 UTF-16 꼴(글자마다 2 바이트) 몫
_ASCII_LOWER = str.maketrans("ABCDEFGHIJKLMNOPQRSTUVWXYZ", "abcdefghijklmnopqrstuvwxyz")


def ascii_lower(s):
    """A-Z 만 소문자로(İ 같은 비ASCII 는 그대로 - fd 첨부의 Go 판과 같은 결과를 내려고). 확장자 판정은 이 꼴로만 잰다(숨김 · 비밀 꼴
    이름은 fold 꼴로도 - name_forms)."""
    return s.translate(_ASCII_LOWER)


def strip_invisible(s):
    """INVISIBLE_RANGES 의 글자를 지운다(서버 attachname stripInvisible 과 한 벌). 판정에만 쓴다(사유 글은 원래 조각)."""
    return s.translate(_INVISIBLE)


# 보드가 도는 3.9(유니코드 13)와 fd 첨부의 x/text(유니코드 15)의 fold 가 판정에 닿게 다른 글자(fd 첨부 foldDrift 와 한 벌): 유니코드 14 가 더한,
# ASCII 로 접히는 위 첨자 글자들. 이 글자가 든 조각은 접는 법을 맞추지 않고 비밀 꼴로 거절한다(닫힌 쪽, 일반 이름에 안 쓰인다). 대조 시험이
# 모든 코드 포인트에서 두 판의 fold 를 맞대어 남는 차이가 이 표뿐인지 잰다.
FOLD_DRIFT = frozenset((0xA7F2, 0xA7F3, 0xA7F4, 0x107A5))


def fold(s):
    """호환 분해(NFKD) → 대소문자 접기 → 정준 분해(NFD) → U+034F 지우기(fd 첨부 fold 와 한 벌). APFS 는 정규화 · 대소문자를 무시해 이름을
    찾고(U+212A 켈빈 기호로 적은 Key.txt 가 key.txt 를 연다), 전각 · 수학 글자 · ß 같은 꼴은 눈에는 같은 낱말이다. 분해 꼴이라 합성
    여부(keý 와 key<U+0301>)가 판정을 가르지 않는다. U+034F 는 x/text 가 결합 문자 31개째부터 끼우고 파이썬은 안 끼우므로 두 판이 같아지게
    지운다. 판정에만 쓴다(사유 글은 원래 조각)."""
    return unicodedata.normalize("NFD", unicodedata.normalize("NFKD", s).casefold()).replace("\u034f", "")


def name_forms(part):
    """경로 조각 하나를 재는 꼴들(서버 attachname nameForms 와 한 벌). ASCII 조각은 ASCII 소문자 꼴 하나다(fold 해도 같다). 비ASCII 조각은 ASCII
    소문자 꼴과 fold 꼴을, 각각 원래 꼴과 보이지 않는 글자를 지운 꼴로 잰다 - 지운 꼴은 낱말 사이에 숨긴 글자(s<U+200B>ecret)를, 원래 꼴은
    그 글자가 ssh 키 이름의 앞 경계 노릇을 하던 것(x<U+200B>id_rsa)을, fold 꼴은 켈빈 · 전각 · ß · 합성 글자를 잡고, ASCII 꼴은 fold 가 앞
    경계를 지우는 것(² 는 fold 에서 2 라 ²id_rsa 의 id 앞이 a-z0-9 가 된다)을 잡는다."""
    low = ascii_lower(part)
    if part.isascii():
        return (low,)
    f = fold(part)
    return (low, strip_invisible(low), f, strip_invisible(f))


def hidden_name(forms):
    """조각의 어느 꼴(forms = name_forms(조각))이든 점으로 시작하고 허용 숨김 조각이 아니면 숨김이다(fd 첨부 hiddenName, ．gnupg · ․env 처럼
    접으면 점인 꼴도)."""
    return any(p.startswith(".") and p not in DOT_ALLOWED for p in forms)


def secret_name(part, forms):
    """경로 조각 하나가 비밀 꼴 이름인가(fd 첨부 secretName 과 한 벌). 어느 꼴(forms = name_forms(part))이든 걸리면 비밀 꼴이다(닫힌 쪽),
    FOLD_DRIFT 글자가 들어 있어도 그렇다."""
    return any(ord(c) in FOLD_DRIFT for c in part) or any(_secret_form(p) for p in forms)


def _secret_form(p):
    """소문자로 바꾼(ASCII 또는 fold) 조각 하나에 세 규칙(낱말 · 여러 조각 낱말 · 점 조각 토큰)을 잰다(fd 첨부 secretForm)."""
    return (any(w in p for w in SECRET_WORDS) or SECRET_JOINED.search(p) is not None
            or any(t in SECRET_TOKENS for t in p.split(".")[1:]))


def secret_head(head):
    """내용 앞 바이트가 개인 키 · 비밀 값 꼴인가(fd 첨부 blob.SecretHead 와 한 벌). 앞 HEAD_SCAN_LEN 만 보고 표지는 HEAD_LEN 안에서
    시작해야 한다. UTF-16 꼴(글자마다 NUL - LE · BE 같다)은 NUL 을 뺀 머리로 한 번 더 잰다(그 꼴의 시작 자리는 NUL 을 뺀 머리에서 잰다 -
    원본 HEAD_LEN 안에서 시작한 표지는 반드시 잡는다)."""
    head = head[:HEAD_SCAN_LEN]
    for b in (head, head.replace(b"\0", b"")):
        m = SECRET_HEAD.search(b)
        if m and m.start() < HEAD_LEN:
            return True
    return False


def denied_parts(rest):
    for part in rest.split(os.sep):
        if not part:
            continue
        forms = name_forms(part)  # fold 는 조각마다 한 번
        if hidden_name(forms):
            return "숨김 경로 조각: %s" % part
        if secret_name(part, forms):
            return "비밀 꼴 이름: %s" % part
    return ""


def file_denied(path):
    """허용 목록: 아는 글 · 그림 · 영상 확장자만, 숨김 조각(.git · .certs · .env · .ssh 등) 금지, 비밀 꼴 이름 금지.
    뿌리 자체(/private/tmp/… 의 private 등)는 우리가 정한 값이라 그 아래 조각만 보고, 겹친 뿌리면 맞은 뿌리마다 따로 잰다(fd 첨부 Denied 와 같게)."""
    ext = ascii_lower(os.path.splitext(path)[1])
    if ext not in TEXT_TYPES and ext not in MEDIA_TYPES:
        return "보여 줄 수 있는 확장자가 아님: %s" % (ext or "(없음)")
    matched = False
    for root in ROOT_PREFIXES:
        if path.startswith(root + os.sep):
            matched = True
            why = denied_parts(path[len(root):])
            if why:
                return why
    return "" if matched else denied_parts(path)


seam = None  # 시험 훅 seam(자리, 값): "open"(판정 뒤 · 열기 전, 실제 경로) · "walk"(중간 조각 하나를 연 뒤, 그 조각) · "opened"(끝 조각을 연 뒤, 실제 경로)
# 뿌리 · 중간 조각은 디렉토리로만(O_DIRECTORY), Linux 는 O_PATH 로 연다(실행 권한만 있는 디렉토리도 내려간다 - macOS 는 O_PATH 가 없어 읽기 권한이 든다).
DIR_FLAGS = getattr(os, "O_PATH", os.O_RDONLY) | os.O_DIRECTORY | os.O_NOFOLLOW
FILE_FLAGS = os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK  # O_NONBLOCK: FIFO 에서 멈추지 않게
_ROOT_FDS = {}  # 뿌리 실제 경로 -> 처음 연 디렉토리 fd(요청마다 dup 해서 쓴다 - 요청 사이 뿌리 위 조각 바꿔치기에 안 흔들린다)
_ROOT_LOCK = threading.Lock()


def _seam(at, value):
    if seam:
        seam(at, value)


def fd_path(fd):
    """연 핸들의 지금 실경로(macOS fcntl F_GETPATH, Linux /proc/self/fd 의 readlink). 못 재면 None. macOS 는 지워진 파일 · 디렉토리에도
    마지막 경로를 그대로 돌려주고, Linux 는 끝에 ' (deleted)' 를 붙인다."""
    try:
        if hasattr(fcntl, "F_GETPATH"):
            return os.fsdecode(fcntl.fcntl(fd, fcntl.F_GETPATH, bytes(1024)).split(b"\0", 1)[0])
        return os.readlink("/proc/self/fd/%d" % fd)
    except OSError:
        return None


def root_fd(root):
    """뿌리 root 의 디렉토리 fd 사본(부르는 쪽이 닫는다). 처음 쓸 때(또는 시작 때 warm_roots) 한 번 경로로 열고 그 뒤로는 같은 fd 를 dup 한다 -
    요청 사이 뿌리의 위 조각을 이름 바꾸기로 갈아 끼워도 처음 연 디렉토리 밖으로 안 나간다(갈아 끼운 뒤 그 디렉토리는 뿌리 경로에 없으니 연 핸들
    경로 대조가 거절한다). 다시 잡는 것은 처음 연 디렉토리가 지워졌을 때뿐이다: Linux 는 링크 수 0, macOS 는 링크 수가 그대로라 「뿌리 경로가
    다른 디렉토리인데 처음 연 fd 의 경로는 아직 뿌리 경로」(지워진 디렉토리의 F_GETPATH 는 옛 경로, 이름을 바꿨으면 새 경로)로 가른다."""
    with _ROOT_LOCK:
        fd = _ROOT_FDS.get(root)
        if fd is not None and _root_gone(fd, root):
            os.close(fd)  # 다른 요청은 dup 한 사본을 쥐므로 닫아도 그쪽 fd 가 바뀌지 않는다
            fd = None
        if fd is None:
            fd = _open_at(root, DIR_FLAGS, None)
            _ROOT_FDS[root] = fd
        return os.dup(fd)


def _root_gone(fd, root):
    st = os.fstat(fd)
    if st.st_nlink == 0:
        return True
    try:
        now = os.stat(root)
    except OSError:
        return False
    return (now.st_dev, now.st_ino) != (st.st_dev, st.st_ino) and fd_path(fd) == root


def warm_roots():
    """시작할 때 있는 뿌리를 미리 연다(없는 뿌리는 처음 쓸 때)."""
    for r in FILE_ROOTS:
        try:
            os.close(root_fd(r))
        except OSError:
            pass


def file_open(raw):
    """(실제 경로, 연 파일, '') 또는 (None, None, 까닭). 허용 뿌리 판정은 realpath 로(기호 링크 탈출 금지). 파일은 한 번만 열되
    경로째 열지 않고 맞은 뿌리의 고정 fd 에서 한 조각씩 O_NOFOLLOW 로 내려가 연다(open_under). 연 핸들로 일반 파일 · 링크 수 1 · 뿌리와
    같은 장치인지, 판정한 실제 경로가 지금도 연 핸들과 같은 파일이고((st_dev, st_ino)) 핸들의 지금 실경로(fd_path)가 뿌리 아래이며 그 아래
    조각(디스크에 적힌 이름)이 이름 규칙을 통과하는지, 내용 머리를 잰다
    (judge_handle). 부르는 쪽은 같은 핸들로 본문을 낸다(머리를 잰 뒤 경로를 바꿔치기해도 다른 파일이 안 나간다).
    남은 창 둘:
    - 하드 링크: 뿌리 밖 파일을 뿌리 안 이름으로 링크 → 우리가 연다 → 밖의 이름을 지운다(링크 수 1) → 링크 수를 잰다 → 밖의 이름을 다시
      링크한다. 그 순간 핸들의 유일한 이름은 뿌리 안이라 같은 파일 대조도 통과한다(macOS 는 이 순서에서 F_GETPATH 가 지운 이름에 묶여
      뿌리 밖 경로라 거절되기도 하지만 이름 캐시에 기댄 우연이다). 열기와 「이름이 하나뿐」을 한 번에 묻는 수단이 파이썬에 없다(그 공격자는 같은 사용자로
      뿌리에 쓸 수 있고 그 파일을 읽을 수 있어 복사로도 같은 일을 한다).
    - 같은 inode 에 덮어쓰기: 머리를 잰 뒤 같은 파일에 키를 써 넣으면 본문에 실린다. 불변 사본(fd 첨부의 비공개 사본)은 두지 않는다 -
      보드는 큰 영상을 Range 로 흘려 내므로."""
    if not raw:
        return None, None, "path 가 없음"
    p = os.path.expanduser(raw)
    if not os.path.isabs(p):
        return None, None, "절대 경로만"
    norm = os.path.normpath(p)
    real = os.path.realpath(norm)
    for candidate in (norm, real):
        why = file_denied(candidate)
        if why:
            return None, None, why
    root = next((r for r in FILE_ROOTS if real.startswith(r + os.sep)), None)
    if root is None:
        return None, None, "허용 뿌리(%s) 밖" % ", ".join(FILE_ROOTS)
    _seam("open", real)
    try:
        fd, dev = open_under(root, real[len(root) + 1:].split(os.sep))
    except (FileNotFoundError, NotADirectoryError):
        return None, None, "파일이 없음"
    except OSError as e:
        return None, None, {errno.ELOOP: "기호 링크", errno.EXDEV: "하위 마운트"}.get(e.errno, "읽을 수 없음")
    try:
        why = judge_handle(fd, real, root, dev)
        f = None if why else os.fdopen(fd, "rb")
    except BaseException:
        os.close(fd)
        raise
    if why:
        os.close(fd)
        return None, None, why
    return real, f, ""


def same_file(path, st):
    """path 가 지금 st(연 핸들의 fstat)와 같은 파일인가. 기호 링크는 따라가지 않는다. 못 재면 다른 파일이다."""
    try:
        now = os.stat(path, follow_symlinks=False)
    except OSError:
        return False
    return (now.st_dev, now.st_ino) == (st.st_dev, st.st_ino)


def judge_handle(fd, real, root, dev):
    """연 핸들 판정: '' 또는 까닭. fd 의 소유는 부르는 쪽에 남는다(원시 fd 로 재고, 파일 객체는 통과한 뒤에 만든다 - 디렉토리를 fdopen 하면
    예외라 fd 가 샌다)."""
    _seam("opened", real)
    try:
        st = os.fstat(fd)
        if not stat.S_ISREG(st.st_mode):
            return "파일이 없음"
        if st.st_nlink != 1:
            return "하드 링크"
        if st.st_dev != dev:
            return "하위 마운트"
        held = fd_path(fd)
        if held is None:
            return "실경로를 못 잼"
        # 파일 동일성은 이름 규칙(fold)과 따로 잰다: 판정한 실제 경로가 지금 가리키는 것이 연 핸들과 같은 파일인가((st_dev, st_ino)).
        # 대소문자 · 정규화 별칭으로 열었어도 같은 파일이면 같고, 연 뒤 이름을 바꿔치기했으면 다르다(링크 수 1 이라 그 파일의 이름은 하나다).
        if not held.startswith(root + os.sep) or not same_file(real, st):
            return "연 핸들 경로가 판정한 경로와 다름"
        # 뿌리 아래 조각을 디스크에 적힌 이름으로 다시 잰다(APFS 는 요청 꼴과 다르다: 부른 이름의 대소문자 · 정규화 별칭이 연 파일)
        why = denied_parts(held[len(root):])
        if why:
            return why
        want = min(st.st_size, HEAD_SCAN_LEN)
        head = os.pread(fd, want, 0)
        if len(head) != want:
            return "읽을 수 없음"
    except OSError:
        return "읽을 수 없음"
    return "비밀 꼴 내용" if secret_head(head) else ""


def open_under(root, parts):
    """뿌리 root 의 고정 fd 에서 parts 를 한 조각씩 openat(dir_fd=…, O_NOFOLLOW)로 내려가 끝 조각을 읽기로 연다 -> (fd, 뿌리 장치).
    어느 조각이든 기호 링크면 ELOOP, 중간 조각이 뿌리와 다른 장치(하위 마운트)면 EXDEV 다."""
    dfd = root_fd(root)
    try:
        dev = os.fstat(dfd).st_dev
        for part in parts[:-1]:
            nxt = _open_at(part, DIR_FLAGS, dfd)
            os.close(dfd)
            dfd = nxt
            if os.fstat(dfd).st_dev != dev:
                raise OSError(errno.EXDEV, "하위 마운트", part)
            _seam("walk", part)
        return _open_at(parts[-1], FILE_FLAGS, dfd), dev
    finally:
        os.close(dfd)


def _open_at(part, flags, dfd):
    """os.open(part, flags, dir_fd=dfd). O_DIRECTORY | O_NOFOLLOW 는 기호 링크를 ENOTDIR 로 돌려(macOS · Linux O_PATH) 「없음」과
    갈리지 않으니, 거절된 뒤 lstat 으로 사유만 ELOOP 로 다듬는다(열기 제한은 그대로)."""
    try:
        return os.open(part, flags, dir_fd=dfd)
    except NotADirectoryError:
        try:
            link = stat.S_ISLNK(os.stat(part, dir_fd=dfd, follow_symlinks=False).st_mode)
        except OSError:
            link = False
        if link:
            raise OSError(errno.ELOOP, "기호 링크", part) from None
        raise


def file_policy(raw):
    """(실제 경로, '') 또는 (None, 까닭) - file_open 의 판정만(핸들은 닫는다)."""
    real, f, why = file_open(raw)
    if f:
        f.close()
    return real, why


TEXT_TYPES = {".md": "text/markdown", ".markdown": "text/markdown", ".log": "text/plain", ".txt": "text/plain",
              ".json": "application/json", ".jsonl": "application/x-ndjson", ".csv": "text/csv",
              ".gd": "text/plain", ".py": "text/plain", ".sh": "text/plain", ".toml": "text/plain",
              ".yaml": "text/plain", ".yml": "text/plain", ".ts": "text/plain", ".tscn": "text/plain"}
MEDIA_TYPES = {".mp4": "video/mp4", ".m4v": "video/mp4", ".webm": "video/webm", ".mov": "video/quicktime",
               ".webp": "image/webp", ".png": "image/png", ".jpg": "image/jpeg", ".jpeg": "image/jpeg",
               ".gif": "image/gif", ".ogg": "audio/ogg", ".wav": "audio/wav", ".mp3": "audio/mpeg"}


def content_type_of(path):
    ext = os.path.splitext(path)[1].lower()
    if ext in TEXT_TYPES:
        return TEXT_TYPES[ext] + "; charset=utf-8"
    if ext in MEDIA_TYPES:
        return MEDIA_TYPES[ext]
    t = mimetypes.guess_type(path)[0] or "application/octet-stream"
    return t + "; charset=utf-8" if t.startswith("text/") else t


def parse_range(header, size):
    """'bytes=a-b' 하나 -> (start, end) 포함 구간, 없으면 None, 못 맞추면 'bad'."""
    m = re.match(r"^\s*bytes=(\d*)-(\d*)\s*$", header or "")
    if not m or (not m.group(1) and not m.group(2)):
        return None if not header else "bad"
    if m.group(1):
        start = int(m.group(1))
        end = int(m.group(2)) if m.group(2) else size - 1
    else:
        n = int(m.group(2))
        start, end = max(0, size - n), size - 1
    end = min(end, size - 1)
    if start > end or start >= size:
        return "bad"
    return start, end


def tail_bytes(f, lines):
    """연 파일 f 의 끝 lines 줄(바이트). 큰 로그도 끝에서부터만 읽는다."""
    f.seek(0, os.SEEK_END)
    pos, buf = f.tell(), b""
    while pos > 0 and buf.count(b"\n") <= lines:
        step = min(CHUNK, pos)
        pos -= step
        f.seek(pos)
        buf = f.read(step) + buf
    return b"\n".join(buf.split(b"\n")[-(lines + 1):])


# ---- fd ------------------------------------------------------------------

FD_DEFAULT_URL = "http://127.0.0.1:7420"
SERVER_NAME_RE = re.compile(r"^[a-z0-9][a-z0-9._-]{0,63}$")


def origin_of(url):
    """주소의 체계 · 호스트 · 포트(fd 클라이언트의 OriginOf 와 같은 꼴). 못 읽으면 빈 글."""
    try:
        u = urllib.parse.urlsplit((url or "").strip().rstrip("/"))
        port = u.port
    except ValueError:
        return ""
    if not u.scheme or not u.hostname:
        return ""
    scheme = u.scheme.lower()
    return "%s://%s:%s" % (scheme, u.hostname.lower(), port or (443 if scheme == "https" else 80))


def read_token_file(name):
    """fd 설정 판 2 의 토큰 파일(설정 옆 tokens/<서버 이름>, {"origin", "token"}). 없거나 깨졌으면 None."""
    if not SERVER_NAME_RE.match(name or ""):
        return None
    try:
        with open(os.path.join(os.path.dirname(CONFIG), "tokens", name)) as f:
            got = json.load(f)
    except (OSError, ValueError):
        return None
    return got if isinstance(got, dict) else None


def endpoint_of(cfg, servers, token_of, env_url="", env_token=""):
    """(fd 주소, 토큰). 순수 함수(token_of 는 토큰 파일 읽기). fd 클라이언트의 ResolveEndpoint 와 같은 규칙:
    주소는 FD_URL > config.json 의 url(첫 서버의 주소) > 기본. 토큰은 FD_TOKEN > 요청 주소와 같은 origin 에서 받은 저장된 토큰 > 없음
    - 셸에 남은 FD_URL 이 저장된 토큰을 다른 호스트로 싣지 않는다.
    cfg 는 config.json(판 1 꼴 url · token - 옛 판 fd 와 함께 쓰는 파일), servers 는 그 옆 servers.json(판 2 의 servers[] · repos[],
    없으면 빈 dict)이다. 저장된 토큰 후보는 첫 서버(servers.json 의 servers[0], 없으면 default)의 토큰 파일이 먼저, 그다음이
    config.json 의 공용 토큰(그 url 의 origin 에 묶인다)이다 - 앞선 판은 config.json 이 판 1 꼴이면 토큰 파일을 안 보고 공용 토큰을
    골라 기기 토큰으로 로그인한 머신(accounts 단계)에서 거절됐다. 서버 항목이 하나도 없으면(빈 설정) 저장된 토큰을 안 싣는다."""
    url = (cfg.get("url") or FD_DEFAULT_URL).strip().rstrip("/")
    lst = servers.get("servers") if isinstance(servers, dict) else None
    first = lst[0] if isinstance(lst, list) and lst and isinstance(lst[0], dict) else {}
    configured = bool(first) or bool((cfg.get("url") or "").strip()) or bool((cfg.get("token") or "").strip())
    if env_url:
        url = env_url.strip().rstrip("/")
    if env_token:
        return url, env_token
    if not configured:
        return url, ""
    cands = []
    tok = token_of(first.get("name") or "default") or {}
    if str(tok.get("token") or "").strip():
        cands.append((str(tok.get("token")).strip(), str(tok.get("origin") or "").strip()))
    if str(cfg.get("token") or "").strip():
        cands.append((str(cfg.get("token")).strip(), origin_of((cfg.get("url") or FD_DEFAULT_URL).rstrip("/"))))
    want = origin_of(url)
    for token, bound in cands:
        if bound and bound == want:
            return url, token
    return url, ""


def read_json_dict(path, required):
    """JSON 객체 파일 하나. 없으면(required 가 아닐 때) 빈 dict, 깨졌으면 예외."""
    try:
        with open(path) as f:
            got = json.load(f)
    except FileNotFoundError:
        if required:
            raise
        return {}
    return got if isinstance(got, dict) else {}


def fd_config():
    """(fd 주소, 토큰). 환경 FD_URL · FD_TOKEN 이 있으면 그것, 없으면 fd 클라이언트 설정 파일(요청마다 다시 읽음 - config.json 과
    그 옆 servers.json · tokens/)."""
    cfg, servers = {}, {}
    try:
        cfg = read_json_dict(CONFIG, True)
    except (OSError, ValueError):
        if not (env("FD_URL") and env("FD_TOKEN")):
            raise
    try:
        servers = read_json_dict(os.path.join(os.path.dirname(CONFIG), "servers.json"), False)
    except (OSError, ValueError):
        # 깨진 서버 목록은 fd 클라이언트처럼 어느 서버에도 보내지 않는다(fail closed) - config.json 의 첫 서버가 그 목록의 첫 서버인지
        # 모른다. 환경 FD_URL 로 이 실행의 주소를 정했으면 그것(토큰은 FD_TOKEN 뿐)이다.
        if not env("FD_URL"):
            raise
        return endpoint_of({}, {}, read_token_file, env("FD_URL"), env("FD_TOKEN"))
    return endpoint_of(cfg, servers, read_token_file, env("FD_URL"), env("FD_TOKEN"))


def fd_proxies(env_proxies):
    """fd 호출이 탈 프록시. 순수 함수. https 만 환경 프록시(HTTPS_PROXY · NO_PROXY)를 따르고 http 는 늘 직접 연결이다. http 는
    루프백뿐인데(transport_refusal), 기본 opener 는 루프백 http 도 환경 HTTP_PROXY 로 보낸다(NO_PROXY 에 없으면) - 그러면
    Authorization 이 평문으로 그 프록시에 실린다. fd 의 Go 클라이언트(ProxyFromEnvironment)도 루프백은 프록시에 안 보낸다."""
    return {k: v for k, v in env_proxies.items() if k in ("https", "no")}


def fd_opener():
    """fd 로 가는 요청의 opener 하나(fd_call 만 쓴다): 리다이렉트를 안 따르고(Authorization 이 다른 곳으로 따라가지 않게), 프록시는
    fd_proxies 대로. 환경은 부를 때 읽는다."""
    return urllib.request.build_opener(NoRedirect, urllib.request.ProxyHandler(fd_proxies(urllib.request.getproxies())))


FD_OPENER = fd_opener()


def transport_refusal(url):
    """'' 이면 보내도 된다, 아니면 거절 까닭. 순수 함수. fd 로 가는 요청 전부(fd_call 하나: /api/* · /healthz · whoami)가 연결을
    열기 전에 이 판정을 지난다: https 는 어디든, http 는 루프백만. 루프백 밖 평문 http 는 Authorization(기기 토큰 · 공용 토큰)과
    본문을 망에 그대로 싣는다. 리다이렉트 막기(NoRedirect)는 첫 요청의 머리를 지키지 못한다. 토큰 유무와 무관하게 막는다(토큰
    없는 요청도 루프백 밖에서는 통하지 않는다 - 서버의 무인증 통과는 루프백 직접 연결뿐이다). 까닭에는 체계 · 호스트 · 포트만 싣는다."""
    try:
        u = urllib.parse.urlsplit((url or "").strip())
        host = u.hostname
        u.port  # 잘못된 포트는 여기서 ValueError
    except ValueError:
        return "fd 주소를 못 읽음 - https://<호스트>:<포트> 꼴로 적는다"
    scheme = (u.scheme or "").lower()
    if not host:
        return "fd 주소에 호스트가 없음 - https://<호스트>:<포트> 꼴로 적는다"
    if scheme == "https" or (scheme == "http" and loopback_host(host)):
        return ""
    if scheme == "http":
        return ("루프백 밖 평문 http(%s)로는 fd 에 보내지 않음 - 토큰이 망에 그대로 실린다. fd 서버를 https 로 열고 "
                "fd 설정의 주소를 https:// 로 고친다" % origin_of(url))
    return "모르는 주소 체계(%s) - fd 주소는 http(루프백) · https 만" % scheme[:20]


def fd_call(method, path, body=None, timeout=None, **query):
    """fd 에 한 요청 -> (코드, 본문). timeout 은 이 요청의 기한(초, 생략이면 TIMEOUT) - 세션 알림은 한 알림의 남은 예산을 넘긴다."""
    try:
        base, token = fd_config()
    except (OSError, ValueError) as e:
        return 502, {"error": {"code": "fd_unconfigured",
                               "message": "fd 주소 · 토큰을 못 읽음(%s, 또는 환경 FD_URL · FD_TOKEN): %s" % (CONFIG, e)}}
    url = base + path + ("?" + urllib.parse.urlencode(query, doseq=True) if query else "")  # 목록 값은 되풀이 인자
    why = transport_refusal(url)
    if why:  # 머리(Authorization)를 만들기 전, 연결을 열기 전
        return 502, {"error": {"code": "fd_transport_refused", "message": why}}
    headers = {"Authorization": "Bearer " + token} if token else {}
    data = None
    if body is not None:
        data = json.dumps(body, ensure_ascii=False).encode()
        headers["Content-Type"] = "application/json"
        headers["Idempotency-Key"] = "fdboard:" + uuid.uuid4().hex
    req = urllib.request.Request(url, data=data, method=method, headers=headers)
    try:
        with FD_OPENER.open(req, timeout=timeout or TIMEOUT) as r:
            status = r.status
            try:
                return status, json.load(r)
            except (http.client.HTTPException, OSError, ValueError) as e:
                # 상태 줄은 받았는데 본문을 끝까지 못 읽었다(IncompleteRead · 연결 끊김 · 시간 초과 · 깨진 JSON). 보낸 쓰기는 섰는지 모른다.
                return 502, {"error": {"code": "fd_response_cut",
                                       "message": "flightdeck 의 답(HTTP %d)을 끝까지 못 읽음: %s" % (status, e.__class__.__name__)}}
    except urllib.error.HTTPError as e:
        if 300 <= e.code < 400:
            return 502, {"error": {"code": "fd_redirect",
                                   "message": "flightdeck 서버가 리다이렉트(HTTP %d)로 답함 - 토큰을 실은 요청은 따라가지 않음, 설정 주소를 고쳐라" % e.code}}
        try:
            out = json.load(e)
        except Exception:
            out = {"error": {"code": "http_%d" % e.code, "message": e.reason}}
        return e.code, out
    except (urllib.error.URLError, http.client.HTTPException, OSError, ValueError) as e:
        return 502, {"error": {"code": "fd_unreachable", "message": "flightdeck 서버에 닿지 않음: %s" % e}}


def fd_get(path, timeout=None, **query):
    return fd_call("GET", path, timeout=timeout, **query)


def fd_post(path, body):
    return fd_call("POST", path, body)


PRINCIPAL_KINDS = ("device", "shared", "anonymous", "web", "bootstrap")  # fd 의 auth.Kind 전부
AUTH_MODES = ("transition", "accounts")


def principal_of(code, body):
    """fd GET /api/v1/whoami 의 답을 보드가 fd 를 읽는 주체 하나로. 순수 함수. 200 이면 그 kind(모르는 값은 unknown), 401 이면
    rejected(fd 가 이 자격증명을 거절했다), 404 면 unknown(whoami 가 없는 옛 서버), 그 밖(5xx · 403 · 429 · 보드 쪽 전송 실패 ·
    거절)은 failed(물었는데 답을 못 읽었다 - 주체를 모른다고 접지 않는다, install.sh 가 설치를 멈춘다). 계정 이름 · 기기 id 는
    옮기지 않는다."""
    if code == 401:
        return "rejected"
    if code == 200:
        return body["kind"] if isinstance(body, dict) and body.get("kind") in PRINCIPAL_KINDS else "unknown"
    if code == 404:
        return "unknown"
    return "failed"


def auth_mode_of(body):
    """fd /healthz 의 auth_mode(transition · accounts). 없거나(0.56 이하) 못 읽으면 unknown. 순수 함수."""
    v = body.get("auth_mode") if isinstance(body, dict) else None
    return v if v in AUTH_MODES else "unknown"


def health_of():
    """(상태, 본문) 보드 /healthz. fd /healthz 가 200 일 때만 whoami 를 묻는다(같은 fd_call, 같은 자격증명). 본문에는 갈래 이름만
    싣는다: fd_principal(principal_of) · fd_auth_mode(auth_mode_of), whoami 를 못 읽었으면(failed) 그 갈래 fd_whoami_error(fd_error_of).
    install.sh 의 BOARD_READY 의 fd= 가 이것을 읽는다."""
    code, body = fd_get("/healthz")
    ok = code == 200
    principal, who_error = "unknown", None
    if ok:
        wcode, wbody = fd_get("/api/v1/whoami")
        principal = principal_of(wcode, wbody)
        if principal == "failed":
            who_error = fd_error_of(wcode, wbody)
    fd_ok = body.get("ok", False) if isinstance(body, dict) else False
    out = {"ok": ok, "fd": fd_ok, "fd_principal": principal, "fd_auth_mode": auth_mode_of(body), "convention": CONVENTION}
    if not ok:
        out["fd_error"] = fd_error_of(code, body)
    if who_error:
        out["fd_whoami_error"] = who_error
    return (200 if ok else 502), out


FD_CALL_ERRORS = ("fd_unconfigured", "fd_transport_refused", "fd_redirect", "fd_unreachable", "fd_response_cut")  # fd_call 이 스스로 내는 갈래
# 보낸 쓰기의 결과를 모르는 갈래: 닿지 않음(보내기 전인지 뒤인지 모른다) · 답이 중간에 끊김. 이 둘이면 다시 보내지 않고 다시 읽게 한다.
FD_RESULT_UNKNOWN = ("fd_unreachable", "fd_response_cut")


def fd_error_of(code, body):
    """fd 응답(/healthz · whoami)이 200 이 아닐 때의 갈래 이름 하나. 순수 함수. fd_call 이 연결 전 · 전송에서 낸 갈래(FD_CALL_ERRORS)면 그 이름,
    아니면 fd 가 답한 상태 숫자(http_<n>). 메시지(주소 · 사유 원문)는 싣지 않는다 - install.sh 가 이 이름으로 처방을 고른다."""
    err = body.get("error") if isinstance(body, dict) else None
    c = err.get("code") if isinstance(err, dict) else None
    if c in FD_CALL_ERRORS:
        return c
    return "http_%d" % code if isinstance(code, int) and 100 <= code <= 599 else "unknown"


def drop_inbox(session_id, sock, seen_at, timeout=None):
    """연결이 안 되는 소켓의 받는 곳을 fd 원장에서 지운다(소켓과 읽은 관측 세대 seen_at 이 같을 때만 - README 「세션에 알림」).
    세대 없이는 지우지 않는다: 부르는 쪽(session_inbox.forget)은 세대 조건 지우기를 아는 서버(route.delete_generation)가 낸 seen_at 이
    있을 때만 부르고, 여기서도 빈 세대면 요청을 안 보낸다(소켓만 맞대면 그 사이 같은 경로로 다시 적은 등록을 지운다)."""
    if not isinstance(seen_at, str) or not seen_at:
        return 0, {"error": {"code": "no_generation"}}
    return fd_call("DELETE", "/api/v1/sessions/" + urllib.parse.quote(session_id, safe="") + "/inbox",
                   {"socket": sock, "seen_at": seen_at}, timeout=timeout)


def item_path(iid):
    return "/api/v1/items/" + urllib.parse.quote(iid, safe="")


def owner_note(project, iid, title, body):
    return fd_post("/api/v1/judgments", {"project": project, "kind": NOTE_KIND, "item_id": iid,
                                         "title": note_title(title), "body": body})


def set_labels(project, iid, add, rm):
    """add 는 새 이름으로 받아 보내는 철자로 옮긴다(wire_labels). rm 은 카드에 붙은 철자 그대로다(spelled)."""
    return fd_post(item_path(iid) + "/label", {"project": project, "add": wire_labels(add), "rm": rm})


_project_cache = {}  # project -> (읽은 때, {"path", "repo"})
_projects_list = [0, []]  # [읽은 때, fd 의 프로젝트 목록]


def projects_list():
    """fd /api/v1/projects 의 목록(10분 기억, 200 일 때만 기억해 fd 가 잠깐 안 닿아도 10분씩 비지 않게)."""
    if _projects_list[1] and time.time() - _projects_list[0] < 600:
        return _projects_list[1]
    code, body = fd_get("/api/v1/projects")
    if code != 200:
        return _projects_list[1]
    _projects_list[:] = [time.time(), [p for p in body.get("projects") or [] if isinstance(p, dict)]]
    return _projects_list[1]


def project_of(project):
    """fd 프로젝트의 저장소 폴더와 GitHub 주소(10분 기억). 커밋 링크가 읽는다."""
    hit = _project_cache.get(project)
    if hit and time.time() - hit[0] < 600:
        return hit[1]
    path, url = "", ""
    found_list = projects_list()
    if found_list:
        path = next((p.get("path") for p in found_list if p.get("id") == project), "") or ""
        if path and os.path.isdir(path):
            try:
                out = subprocess.run(["git", "-C", path, "remote", "get-url", "origin"],
                                     capture_output=True, text=True, timeout=5)
                url = github_url(out.stdout)
            except (OSError, subprocess.SubprocessError):
                url = ""
    found = {"path": path if path and os.path.isdir(path) else "", "repo": url}
    if found_list:  # fd 가 안 닿았던 빈 답은 기억하지 않는다
        _project_cache[project] = (time.time(), found)
    return found


def links_of(raw, project):
    """links 파일 -> 그 프로젝트의 위 링크 줄. 항목에 "project" 가 없으면 모든 프로젝트에, 있으면 그 프로젝트에만."""
    if not isinstance(raw, list):
        raise ValueError("links 파일은 [{\"name\", \"url\", \"project\"?}] 목록이어야 함")
    return [{"name": l.get("name") or l["url"], "url": l["url"]} for l in raw
            if isinstance(l, dict) and l.get("url") and l.get("project") in (None, "", project)]


PREVIEW_LINK_WORD = "미리보기"  # 이름에 이 낱말이 든 위 링크가 그 프로젝트의 미리보기 주소다


def preview_base_of(raw, project):
    """links 파일 -> 상대 미리보기 줄을 붙일 기본 주소. 그 프로젝트 것이 모든 프로젝트 것보다 먼저, 없으면 ''."""
    if not isinstance(raw, list):
        return ""
    found = [l for l in raw if isinstance(l, dict) and PREVIEW_LINK_WORD in (l.get("name") or "")
             and str(l.get("url") or "").startswith(("https://", "http://"))]
    for scope in (project, None):
        hit = next((l["url"] for l in found if (l.get("project") or None) == scope), "")
        if hit:
            return hit
    return ""


def load_links():
    with open(LINKS) as f:
        return json.load(f)


def bases_of(project):
    """카드 링크를 만들 프로젝트 주소들. links 파일이 없거나 깨졌으면 미리보기 기본 주소만 빈다(위 링크 줄이 까닭을 낸다)."""
    try:
        preview = preview_base_of(load_links(), project)
    except (OSError, ValueError):
        preview = ""
    return {"repo": project_of(project)["repo"], "preview": preview}


def read_links(project):
    """(코드, 응답). 파일이 없으면 빈 줄(기계별 설정이라 없어도 된다), 깨졌으면 500 으로 까닭을 낸다."""
    try:
        return 200, {"links": links_of(load_links(), project), "file": LINKS}
    except FileNotFoundError:
        return 200, {"links": [], "file": LINKS, "missing": True}
    except (OSError, ValueError, KeyError) as e:
        return 500, err("links_unreadable", "%s 을 못 읽음: %s" % (LINKS, e))


def err(code, message, **extra):
    return {"error": {"code": code, "message": message, **extra}}


# ---- 소유자 동작 (POST) ---------------------------------------------------

def act_note(project, req):
    text = (req.get("text") or "").strip()
    if not text:
        return 400, err("empty", "댓글이 비었음")
    return owner_note(project, req["id"], COMMENT_TITLE, text)


def act_done(project, req, item):
    labels = item.get("Labels") or []
    if HUMAN_TODO not in canon_labels(labels):
        return 409, err("not_owner_turn", "사람 차례(status:human) 카드가 아님")
    code, body = set_labels(project, req["id"], [HUMAN_DONE], spelled(labels, {HUMAN_TODO}))
    if code != 200:
        return code, body
    return owner_note(project, req["id"], DONE_TEXT, DONE_TEXT)


def act_choose(project, req, item):
    choice = (req.get("choice") or "").strip()
    choices = directives_of(item.get("Body") or "")["choices"]
    if choice not in choices:
        return 400, err("bad_choice", "본문의 선택 보기에 없는 값", choices=choices)
    code, body = owner_note(project, req["id"], CHOICE_PREFIX + choice[:80], CHOICE_PREFIX + choice)
    if code not in (200, 201):
        return code, body
    labels = item.get("Labels") or []
    return set_labels(project, req["id"], [HUMAN_DONE], spelled(labels, {HUMAN_TODO}))


def act_move(project, req, item):
    to = req.get("to")
    if to == "done":
        return 409, err("done_by_coordinator", "끝남으로는 옮기지 않음: 닫기는 조정자가 커밋과 함께 한다. "
                                               "끝났다고 알리려면 「했어」나 댓글을 남겨 줘.")
    plan = move_labels(to)
    if plan is None:
        return 400, err("bad_column", "모르는 열: %s" % to)
    add, rm = plan
    labels = item.get("Labels") or []
    rm = spelled(labels, set(rm))  # 붙은 철자 그대로(옛 이름 포함) 뺀다
    add = [l for l in add if l not in canon_labels(labels)]
    if not add and not rm:
        return 200, {"item": item, "unchanged": True}
    code, body = set_labels(project, req["id"], add, rm)
    if code != 200:
        return code, body
    # 수신함(/api/inbox)에 흔적이 남게: 초인종은 동작 이름만 싣고, 받는 세션은 수신함만 믿는다.
    return owner_note(project, req["id"], MOVE_PREFIX + COLUMN_NAMES[to], MOVE_PREFIX + COLUMN_NAMES[to])


def act_add(project, req):
    title = (req.get("title") or "").strip()
    if not title:
        return 400, err("empty", "제목이 비었음")
    body = (req.get("body") or "").strip() or title
    iid = "owner-" + time.strftime("%Y%m%d-%H%M%S") + "-" + uuid.uuid4().hex[:4]
    return fd_post("/api/v1/items", {"project": project, "id": iid, "title": title,
                                     "body": body + "\n\n(소유자가 보드에서 맡긴 일)", "labels": wire_labels([HUMAN_ASK])})


ACTIONS = {"/api/note": act_note, "/api/done": act_done, "/api/choose": act_choose, "/api/move": act_move}
ACT_NAMES = {"/api/note": "note", "/api/done": "done", "/api/choose": "choose", "/api/move": "move"}  # fd /act 의 action
ACT_FIELDS = ("expected_rev", "expected_column", "expected_turn", "expected_human_state", "choice", "to", "text")  # 화면이 보낸 그대로 옮기는 칸


def act_route(code, body):
    """fd /healthz 의 답 -> 사람 동작의 길. 순수 함수.
    "act": 새 서버(human_act 참) - /act 한 요청. "legacy": 칸이 없는 정상 옛 서버 - 옛 두 요청 길(act_*).
    "": 못 정함(health 실패 · 형식 오류 · ok 가 참이 아님 · human_act 가 참이 아닌 값) - 아무것도 보내지 않는다. 섞인 판에서 옛 길로
    떨어지면 기대값 대조 · 한 Tx 가 조용히 빠지므로, 옛 길은 「옛 서버라고 확인된 경우」에만 간다. 200 이어도 ok 가 참이 아니면 fd 가
    스스로 아프다고 답한 것이라 어느 길로도 보내지 않는다."""
    if code != 200 or not isinstance(body, dict) or body.get("ok") is not True:
        return ""
    if "human_act" in body:
        return "act" if body["human_act"] is True else ""
    return "legacy"


def act_body(project, path, req):
    """보드 동작 요청 -> fd POST /api/v1/items/{id}/act 본문. 순수 함수. 화면이 본 표지(expected_*)는 받은 그대로 싣는다 - 보드가 따로
    읽어 채우지 않는다(그러면 사람이 본 것이 아니라 지금 것을 기대값으로 보낸다)."""
    out = {"project": project, "action": ACT_NAMES[path]}
    out.update({k: req[k] for k in ACT_FIELDS if k in req})
    return out


def act_server(project, path, req):
    """새 서버의 사람 동작 한 요청. 응답의 상태 · 코드 · current 를 그대로 돌려준다(화면이 409 의 current 로 다시 그린다). 보낸 뒤
    답을 못 받았거나 중간에 끊겼으면(FD_RESULT_UNKNOWN) 결과를 모른다 - 옛 길로 다시 보내지 않고, 화면이 상세를 다시 읽게
    act_unknown 으로 낸다."""
    code, body = fd_post(item_path(req["id"]) + "/act", act_body(project, path, req))
    if fd_error_of(code, body) in FD_RESULT_UNKNOWN:
        return 502, err("act_unknown", "flightdeck 의 답을 못 받아 결과를 모른다 - 상세를 다시 읽어 확인한 뒤 다시 하라",
                        reread=True)
    return code, body

# 세션 알림(README 「세션에 알림」): 동작마다 초인종에 실을 동작 이름의 열쇠(session_inbox.ACTION_NAMES).
# 소유자 글 · 카드 제목 · 요약은 싣지 않는다. 받는 세션이 /api/inbox 와 fd 에서 읽는다.
TOLD = {"/api/note": "note", "/api/done": "done", "/api/choose": "choose", "/api/move": "move", "/api/add": "add"}


def tell_sessions(project, path, req, body):
    """소유자 동작이 저장된 뒤: 수신함 감시에 적고(inbox_watch), 그 프로젝트의 세션에 초인종 한 줄. 결과는 응답의
    notify 칸에, 실패는 경고와 로그로. 둘은 따로 지킨다(감시가 터져도 초인종은 나간다). 여기서 무엇이 터져도 이미
    저장된 동작의 응답은 그대로 나간다(다시 누르면 노트가 둘이 된다)."""
    if not isinstance(body, dict) or body.get("unchanged"):
        return body
    # 새 카드의 id 는 보드가 지었다: fd 응답의 것만 믿는다(요청 값은 싣지 않는다).
    iid = ((body.get("item") or {}).get("ID") or "") if path == "/api/add" else (req.get("id") or "")
    iid = iid if isinstance(iid, str) else ""
    try:
        WATCH.acted(project, iid, TOLD[path])
    except Exception as e:  # noqa: BLE001
        sys.stderr.write("BOARD_INBOX_WATCH_FAILED %s\n" % e.__class__.__name__)
    try:
        body["notify"] = session_inbox.notify(project, iid, TOLD[path], fd_get, drop_inbox)
    except Exception as e:  # noqa: BLE001  알림은 덤이다: 까닭을 남기고 동작 응답을 지킨다
        sys.stderr.write("BOARD_NOTIFY_FAILED %s\n" % e.__class__.__name__)
        body["notify"] = {"ok": False, "sent": 0, "failed": [], "warning": "알림 못 보냄: 보드 오류 %s" % e.__class__.__name__}
    return body


AT_RE = re.compile(r"^(\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d)(\.\d+)?(Z|[+-]\d\d:\d\d)$")


def parse_at(s):
    """fd 의 RFC 3339 때(나노초까지) -> 유닉스 초, 못 읽으면 None.

    소수는 여섯 자리로 자르거나 0 으로 채운다: fd 는 끝의 0 을 떼어 0~9 자리로 내고, 보드가 도는 /usr/bin/python3(3.9)의
    fromisoformat 은 3 · 6 자리만 읽는다(3.11 부터는 아무 자리나 읽어 새 판으로는 안 보인다). 마이크로초 아래는 버린다."""
    m = AT_RE.match(s or "") if isinstance(s, str) else None
    if not m:
        return None
    frac = "." + (m.group(2) or ".")[1:7].ljust(6, "0")
    try:
        return datetime.datetime.fromisoformat(m.group(1) + frac + ("+00:00" if m.group(3) == "Z" else m.group(3))).timestamp()
    except ValueError:
        return None


def at_key(j):
    """판단 · 노트를 때 순으로 놓는 열쇠(못 읽는 때는 맨 앞). 때 문자열로 정렬하지 않는다 - fd 는 소수 자리 끝의 0 을 떼어
    내므로(RFC 3339 나노초) 문자열로는 같은 초 안에서 「…00Z」 가 「…00.5Z」 보다 뒤로 간다. Go 판(board.Chosen)은 때로 잰다."""
    return parse_at(j.get("At")) or 0.0


def claims_at(dash):
    """대시보드의 선점 -> {카드: 가장 늦게 선점한 때}. 놓은 선점도 집었던 흔적이다. 문자열 선점(옛 서버)은 때가 없어 뺀다."""
    out = {}
    for s in dash.get("sessions") or []:
        for c in (s.get("view") or {}).get("Claims") or []:
            at = parse_at(c.get("At")) if isinstance(c, dict) and c.get("ItemID") else None
            if at is not None:
                out[c["ItemID"]] = max(at, out.get(c["ItemID"], at))
    return out


def handled_at(body, claimed_at=None):
    """항목 응답(GET /api/v1/items/{id}) -> 세션이 그 카드를 원장에서 다룬 가장 늦은 때, 없으면 None.
    세는 것: 소유자 노트가 아닌 판단(note · finish), 개정(amend), 닫힘, 선점(pick, claimed_at).
    fd show 같은 읽기는 원장에 남지 않아 셀 수 없다."""
    item = body.get("item") or {}
    times = [parse_at(j.get("At")) for j in body.get("judgments") or [] if isinstance(j, dict) and not is_owner_note(j)]
    times += [parse_at(r.get("At")) for r in body.get("revisions") or [] if isinstance(r, dict)]
    times += [parse_at(item.get("ClosedAt")), claimed_at]
    return max((t for t in times if t is not None), default=None)


SETTLE_ASKED = {}  # (프로젝트, 카드) -> 원장에 마지막으로 물은 때(화면 새로 고침마다 다시 묻지 않게)
SETTLE_EVERY = 60


def settle_unread(project, dash):
    """늦은 소유자 동작의 카드마다 원장 흔적을 읽어, 세션이 그 뒤 다뤘으면 읽힘으로 친다."""
    claims = claims_at(dash or {})
    for iid in WATCH.unread(project)["late_items"]:
        now = WATCH.clock()
        if now - SETTLE_ASKED.get((project, iid), -SETTLE_EVERY) < SETTLE_EVERY:
            continue
        SETTLE_ASKED[(project, iid)] = now
        code, body = fd_get(item_path(iid), project=project)
        at = handled_at(body, claims.get(iid)) if code == 200 and isinstance(body, dict) else claims.get(iid)
        if at is not None:
            WATCH.handled(project, iid, at)


def unread_or_empty(project, dash=None):
    """화면의 안 읽힘 경고. 덤이라 터지면 빈 값(보드 화면을 막지 않는다)."""
    try:
        settle_unread(project, dash)
        return WATCH.unread(project)
    except Exception as e:  # noqa: BLE001
        sys.stderr.write("BOARD_INBOX_WATCH_FAILED %s\n" % e.__class__.__name__)
        return None


def perform(path, project, req, tell):
    """POST 동작 하나 -> (코드, 응답). tell 이면(소유자 포트) 저장에 성공한 동작을 세션에 알린다(tell_sessions).
    로컬 포트의 쓰기는 에이전트 · 이 맥의 확인이라 「소유자가 했다」고 알리지 않는다."""
    item = None
    if path == "/api/add":
        code, body = act_add(project, req)
    else:
        act = ACTIONS.get(path)
        if not act:
            return 404, err("not_found", path)
        if not req.get("id"):
            return 400, err("missing_id", "id 가 없음")
        hcode, hbody = fd_get("/healthz")
        route = act_route(hcode, hbody)
        if route == "act":
            code, body = act_server(project, path, req)
        elif route != "legacy":
            return 502, err("fd_health", "flightdeck 서버의 능력(/healthz)을 못 읽어 아무것도 보내지 않았다 - 잠시 뒤 다시 하라",
                            fd=fd_error_of(hcode, hbody) if hcode != 200 else "bad_health")
        elif act is act_note:  # 옛 서버(human_act 칸 없음): 옛 두 요청 길 - 이 판에서 얼린다
            code, body = act(project, req)
        else:
            code, detail = fd_get(item_path(req["id"]), project=project)
            if code != 200:
                return code, detail
            item = detail.get("item") or {}
            if item.get("State") in ("done", "dropped"):
                return 409, err("closed", "닫힌 항목은 꼬리표를 바꾸지 않음(댓글은 됨)")
            code, body = act(project, req, item)
    if tell and code in (200, 201):
        body = tell_sessions(project, path, req, body)
    return code, body


def inbox_of(project):
    """조정자가 한 번에 읽는 것: 돌아온 카드(human-done · human-ask, 옛 이름 owner-done · owner-ask 도)와 그 소유자 노트, 최근 소유자 노트.
    kind 값(owner-ask · owner-done)은 받는 세션이 읽는 이름이라 그대로 둔다."""
    code, dash = fd_get("/api/v1/dashboard.json", project=project)
    if code != 200:
        return code, dash
    items = []
    for it in dash.get("open_items") or []:
        labels = it.get("Labels") or []
        canon = canon_labels(labels)
        if HUMAN_DONE not in canon and HUMAN_ASK not in canon:
            continue
        c2, detail = fd_get(item_path(it["ID"]), project=project)
        notes = [j for j in (detail.get("judgments") or []) if is_owner_note(j)] if c2 == 200 else []
        notes.sort(key=at_key)
        items.append({"id": it["ID"], "title": it.get("Title"), "labels": labels,
                      "kind": "owner-ask" if HUMAN_ASK in canon else "owner-done",
                      "body": it.get("Body") or "",
                      "owner_notes": [{"at": j.get("At"), "title": j.get("Title"), "body": j.get("Body")}
                                      for j in notes]})
    code, found = fd_get("/api/v1/judgments", q=NOTE_MARK.strip("[]"), project=project, limit=200)
    recent = []
    if code == 200:
        js = sorted((j for j in found.get("judgments") or [] if is_owner_note(j)),
                    key=at_key, reverse=True)[:30]
        for j in js:
            target = next((l.get("TargetID") for l in j.get("Links") or [] if l.get("TargetKind") == "item"), "")
            recent.append({"at": j.get("At"), "item": target, "title": j.get("Title"), "body": j.get("Body")})
    return 200, {"project": project, "at": dash.get("at"), "items": items, "recent_owner_notes": recent}


# ---- HTTP ----------------------------------------------------------------

class Handler(BaseHTTPRequestHandler):
    """바깥 포트(PORT). 로컬 포트는 LocalHandler."""
    server_version = "fd-board/3"
    local = False
    hosts = BOARD_HOSTS

    def log_message(self, fmt, *args):  # 경로만, 머리(토큰 없음)는 안 적는다
        sys.stderr.write("%s %s\n" % (self.log_date_time_string(), fmt % args))

    def common_headers(self):
        self.send_header("Cache-Control", "no-store")
        self.send_header("X-Content-Type-Options", "nosniff")
        # 미리보기(스레드 Godot)를 iframe 안에서 돌리려면 보드도 교차 출처 격리여야 한다.
        self.send_header("Cross-Origin-Opener-Policy", "same-origin")
        self.send_header("Cross-Origin-Embedder-Policy", "credentialless")

    def send(self, code, body, ctype="application/json; charset=utf-8", extra=None):
        data = body if isinstance(body, bytes) else json.dumps(body, ensure_ascii=False).encode()
        self.send_response(code)
        for k, v in (extra or {}).items():
            self.send_header(k, v)
        self.send_header("Content-Type", ctype)
        self.send_header("Content-Length", str(len(data)))
        self.common_headers()
        self.end_headers()
        self.wfile.write(data)

    def query(self):
        u = urllib.parse.urlparse(self.path)
        return u.path, {k: v[0] for k, v in urllib.parse.parse_qs(u.query).items()}

    def gate(self, path):
        """Host · 신원 · 쿠키 · 비밀. 통과면 False, 거절 응답을 보냈으면 True."""
        if not host_ok(self.headers, self.hosts):
            self.send(421, err("host", "이 보드의 이름으로만 부름"))
            return True
        why = access_denied(self.headers, path, self.command, self.local)
        if why:
            self.send(403, err("access", why))
            return True
        return False

    def do_HEAD(self):
        path, q = self.query()
        if self.gate(path):
            return
        if path == "/file":
            return self.serve_file(q, head=True)
        return self.send(405, err("method", "HEAD 는 /file 만"))

    def do_GET(self):
        path, q = self.query()
        if self.gate(path):
            return
        if path in ("/", "/index.html"):
            with open(os.path.join(HERE, "index.html"), "rb") as f:
                page = f.read()
            if self.local:  # 로컬 포트는 비밀을 내주지 않는다(쓰기는 X-Board-Secret 으로)
                return self.send(200, page, "text/html; charset=utf-8")
            return self.send(200, page, "text/html; charset=utf-8", extra={"Set-Cookie": LEGACY_COOKIE_DROP})
        if path == "/healthz":
            return self.send(*health_of())
        if path == "/api/config":
            return self.send(200, {"default_project": DEFAULT_PROJECT})
        if path == "/api/links":
            return self.send(*read_links(q.get("project") or DEFAULT_PROJECT))
        if path == "/api/projects":
            code, body = fd_get("/api/v1/projects")
            if code != 200:
                return self.send(code, body)
            ps = [p["id"] for p in body.get("projects", []) if not p.get("archived") and p.get("items", 0) > 0]
            return self.send(200, {"projects": sorted(ps)})
        project = q.get("project") or DEFAULT_PROJECT
        if path in ("/api/board", "/api/item", "/api/inbox") and not project:
            return self.send(400, err("missing_project", "project 가 없음(?project=<id>, 또는 환경 BOARD_PROJECT)"))
        if path == "/api/board":
            done = max(1, min(int(q.get("done", "30") or 30), 500))
            code, dash = fd_get("/api/v1/dashboard.json", project=project)
            if code != 200:
                return self.send(code, dash)
            add_claimed_items(dash, project)
            code, closed = fd_get("/api/v1/items", project=project, state="closed", limit=done)
            if code != 200:
                return self.send(502, err("closed_list_failed",
                                          "닫힌 항목 목록(GET /api/v1/items)을 못 읽음: %s" % code, fd=closed))
            out = board_of(project, dash, closed, bases_of(project))
            out["unread"] = unread_or_empty(project, dash)
            return self.send(200, out)
        if path == "/api/item":
            iid = q.get("id", "")
            if not iid:
                return self.send(400, err("missing_id", "id 가 없음"))
            code, body = fd_get(item_path(iid), project=project)
            if code == 200 and body.get("item"):
                body["card"] = item_card(body, bases_of(project))
            return self.send(code, body)
        if path == "/api/embed":
            ok, why = same_origin(self.headers, self.hosts)
            if not ok:
                return self.send(403, err("cross_origin", "이 보드의 페이지에서 온 요청만: " + why))
            return self.send(200, embed_check(q.get("url", "")))
        if path == "/api/inbox":
            asked = WATCH.clock()  # 읽기 전에 잰다: 읽는 사이 저장된 동작은 이 응답에 없으니 읽힘이 아니다
            code, body = inbox_of(project)
            if code == 200 and self.local:  # 조정 세션은 로컬 포트로 읽는다: 그때까지의 소유자 동작은 읽힘
                WATCH.read(project, at=asked)
            return self.send(code, body)
        if path == "/file":
            return self.serve_file(q)
        return self.send(404, err("not_found", path))

    def serve_file(self, q, head=False):
        real, f, why = file_open(q.get("path", ""))
        if not f:
            code = 404 if why == "파일이 없음" else (400 if why in ("path 가 없음", "절대 경로만") else 403)
            return self.send(code, err("file_refused", why))
        with f:  # 판정한 그 핸들로만 낸다(경로를 다시 열지 않는다)
            self.send_open_file(f, real, q, head)

    def send_open_file(self, f, real, q, head):
        ctype = content_type_of(real)
        if q.get("tail"):
            data = tail_bytes(f, max(1, min(int(q["tail"]), 5000)))
            return self.send(200, b"" if head else data, ctype)
        size = os.fstat(f.fileno()).st_size
        rng = parse_range(self.headers.get("Range"), size)
        if rng == "bad":
            self.send_response(416)
            self.send_header("Content-Range", "bytes */%d" % size)
            self.send_header("Content-Length", "0")
            self.common_headers()
            self.end_headers()
            return
        start, end = rng if rng else (0, size - 1)
        length = max(0, end - start + 1)
        self.send_response(206 if rng else 200)
        self.send_header("Content-Type", ctype)
        self.send_header("Content-Length", str(length))
        self.send_header("Accept-Ranges", "bytes")
        if rng:
            self.send_header("Content-Range", "bytes %d-%d/%d" % (start, end, size))
        # 파일이 문서로 열려도 이 보드의 출처로 스크립트를 돌리지 못하게.
        self.send_header("Content-Security-Policy", "sandbox")
        self.send_header("Cross-Origin-Resource-Policy", "same-origin")
        self.common_headers()
        self.end_headers()
        if head:
            return
        f.seek(start)
        left = length
        try:
            while left > 0:
                chunk = f.read(min(CHUNK, left))
                if not chunk:
                    break
                self.wfile.write(chunk)
                left -= len(chunk)
        except (BrokenPipeError, ConnectionResetError):
            pass  # 영상 탐색 중 브라우저가 끊는 것은 정상

    def do_POST(self):
        path, q = self.query()
        if self.gate(path):
            return
        ok, why = (True, "") if self.local else same_origin(self.headers, self.hosts)  # 로컬은 gate 가 비밀을 봤다
        if not ok:
            return self.send(403, err("cross_origin", "이 보드의 페이지에서 온 쓰기만 받음: " + why))
        if not (self.headers.get("Content-Type") or "").startswith("application/json"):
            return self.send(415, err("content_type", "application/json 만"))
        n = int(self.headers.get("Content-Length") or 0)
        if n <= 0 or n > MAX_POST:
            return self.send(413, err("size", "본문 크기 %d (1..%d)" % (n, MAX_POST)))
        try:
            req = json.loads(self.rfile.read(n))
            assert isinstance(req, dict)
        except (ValueError, AssertionError):
            return self.send(400, err("bad_json", "JSON 객체가 아님"))
        project = req.get("project") or DEFAULT_PROJECT
        if not project:
            return self.send(400, err("missing_project", "project 가 없음"))
        return self.send(*perform(path, project, req, tell=not self.local))


class LocalHandler(Handler):
    """로컬 포트(LOCAL_PORT): 에이전트 · 로컬 확인용. 신원 헤더 없이 읽기, 쓰기는 설치 비밀."""
    local = True
    hosts = LOCAL_HOSTS


def main():
    check_bind(ADDR)
    if not AUTH:
        raise SystemExit("BOARD_AUTH_MISSING: %s 이 없거나 깨짐(secret 32자 이상). board/install.sh 가 만든다" % AUTH_FILE)
    if LOCAL_PORT == PORT:
        raise SystemExit("BOARD_PORT_CLASH: BOARD_LOCAL_PORT 와 BOARD_PORT 가 같음(%d)" % PORT)
    warm_roots()
    srv = ThreadingHTTPServer((ADDR, PORT), Handler)
    local = ThreadingHTTPServer(("127.0.0.1", LOCAL_PORT), LocalHandler)
    threading.Thread(target=local.serve_forever, daemon=True).start()
    # 소유자 로그인 · 비밀은 적지 않는다(수만).
    sys.stderr.write("BOARD_READY http://%s:%d local=http://127.0.0.1:%d project=%s hosts=%s roots=%s links=%s "
                     "tailnet=%s preview_ports=%s owners=%d\n" % (
                         ADDR, PORT, LOCAL_PORT, DEFAULT_PROJECT or "(첫째)", ",".join(sorted(BOARD_HOSTS)),
                         ":".join(FILE_ROOTS), LINKS, TAILNET or "(없음)",
                         ",".join(map(str, sorted(PREVIEW_PORTS))) or "(없음)", len(AUTH["owner_logins"])))
    srv.serve_forever()


if __name__ == "__main__":
    main()
