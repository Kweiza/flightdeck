"""board.py 의 순수 규칙 시험. 표준 라이브러리만: python3 -I -m unittest discover -s board -p 'test_*.py'

Go 시험(server/cmd/fd/board_py_test.go)이 이것을 돌리고 「OK」 줄을 단언한다.
"""
import atexit
import io
import json
import importlib
import shutil
import os
import sys
import tempfile
import unittest
import urllib.parse

HERE = os.path.dirname(os.path.abspath(__file__))


def load_board(**env):
    """환경을 주고 board 를 새로 읽는다(설정은 읽을 때 정해진다)."""
    keep = {k: os.environ.get(k) for k in env}
    os.environ.update(env)
    try:
        sys.path.insert(0, HERE)
        import board
        return importlib.reload(board)
    finally:
        sys.path.remove(HERE)
        for k, v in keep.items():
            if v is None:
                os.environ.pop(k, None)
            else:
                os.environ[k] = v


WATCH_DIR = tempfile.mkdtemp(prefix="fdbw")  # 수신함 감시 파일: 시험이 사람의 설정 폴더에 쓰지 않게
atexit.register(shutil.rmtree, WATCH_DIR, True)
B = load_board(BOARD_WATCH=os.path.join(WATCH_DIR, "inbox-watch.json"), BOARD_FILE_ROOTS="/nonexistent-root", BOARD_LINKS="/nonexistent/links.json",
               FD_CONFIG="/nonexistent/config.json", BOARD_PROJECT="", BOARD_HOSTS="board.example.ts.net:37430",
               BOARD_AUTH="/nonexistent/auth.json", BOARD_TAILNET="", BOARD_PREVIEW_PORTS="", BOARD_ADDR="", BOARD_PORT="", BOARD_LOCAL_PORT="")

DECISION = """맨 윗줄 요약
### 질문
붉은 테두리를 쓸까?
지금 정해야 카드 그림을 뽑는다.
### 배경
- 지금 테두리는 회색
### 보기: 붉은 테두리 (추천)
눈에 띈다.
그림: /x/red.png
### 보기: 회색 그대로
일이 없다.
### 추천
붉은 테두리가 낫다.
Claude: 붉은 테두리, 구매 버튼이 산다
- Codex: 회색 그대로, 덜 시끄럽다
선택: 붉은 테두리 (추천) | 회색 그대로
"""


class Directives(unittest.TestCase):
    def test_lines(self):
        d = B.directives_of("미리보기: https://p.ts.net:1/\n그림: /a.png\n영상: /b.mp4\n파일: /c.md\n"
                            "링크: 콘솔 | https://play.google.com/\n커밋: abc1234 def5678\n"
                            "소유자: 누를 것 · 탭 · 버튼\n선택: A | B\n미리보기: 상대주소", {"repo": "https://github.com/o/r"})
        self.assertEqual(d["previews"], ["https://p.ts.net:1/"])
        self.assertEqual(d["preview_missing"], ["상대주소"])
        self.assertEqual(d["images"], ["/a.png"])
        self.assertEqual(d["videos"], ["/b.mp4"])
        self.assertEqual(d["files"], ["/c.md"])
        self.assertEqual(d["links"], [{"name": "콘솔", "url": "https://play.google.com/"}])
        self.assertEqual([c["url"] for c in d["commits"]],
                         ["https://github.com/o/r/commit/abc1234", "https://github.com/o/r/commit/def5678"])
        self.assertEqual(d["owner"], ["누를 것 · 탭 · 버튼"])
        self.assertEqual(d["choices"], ["A", "B"])

    def test_relative_preview(self):
        """주소 뒤 쿼리 · 경로만 적은 미리보기는 그 프로젝트 미리보기 주소에 붙여 전체 URL 이 된다."""
        body = "미리보기: ?run=s21&gate=22\n미리보기: /play/?x=1\n미리보기: #t"
        d = B.directives_of(body, {"preview": "https://p.ts.net:9/game/"})
        self.assertEqual(d["previews"], ["https://p.ts.net:9/game/?run=s21&gate=22", "https://p.ts.net:9/play/?x=1",
                                         "https://p.ts.net:9/game/#t"])
        self.assertEqual(d["preview_missing"], [])
        d = B.directives_of(body)  # 기본 주소가 없으면 버리지 않고 까닭 자리로
        self.assertEqual(d["previews"], [])
        self.assertEqual(d["preview_missing"], ["?run=s21&gate=22", "/play/?x=1", "#t"])

    def test_preview_base(self):
        raw = [{"name": "모두 미리보기", "url": "https://all/"}, {"name": "게임 미리보기", "url": "https://g/", "project": "game"},
               {"name": "콘솔", "url": "https://c/", "project": "game"}, {"name": "남 미리보기", "url": "https://o/", "project": "other"}]
        self.assertEqual(B.preview_base_of(raw, "game"), "https://g/")  # 프로젝트 것이 모두 것보다 먼저
        self.assertEqual(B.preview_base_of(raw, "x"), "https://all/")
        self.assertEqual(B.preview_base_of(raw[2:3], "game"), "")
        self.assertEqual(B.preview_base_of({"bad": 1}, "game"), "")

    def test_github_url(self):
        for remote in ("git@github.com:team/game-x.git", "https://github.com/team/game-x", "ssh://git@github.com/team/game-x.git"):
            self.assertEqual(B.github_url(remote), "https://github.com/team/game-x")
        self.assertEqual(B.github_url("git@gitlab.com:a/b.git"), "")


COLON_DECISION = """질문: 청크를 어떤 크기로 자를까요? 측정에서 떨어졌습니다.

배경:
- 1,500자는 500자보다 낮다: 0.917→0.817
- 원인은 하루 기록 하나

보기:
- 하루 기록만 500자 (추천): 날짜 노트만 500자로.
  합치기 전에 다시 채점한다.
- 1,500자 그대로 + qwen3: 원가 그대로.

추천: 하루 기록만 500자. 떨어진 곳만 고친다.
Fable: 하루 기록만 500자, 구현이 작다
astra: 1,500자 그대로 + qwen3, 원가가 먼저
선택: 하루 기록만 500자 (추천) | 1,500자 그대로 + qwen3
"""


class Counts(unittest.TestCase):
    def test_done_counts_ledger_total_not_loaded(self):
        closed = {"items": [{"ID": "d%d" % i, "State": "done"} for i in range(3)], "count": 3, "total": 120}
        dash = {"open_items": [{"ID": "o1", "State": "open"}]}
        self.assertEqual(B.board_of("p", dash, closed)["counts"], {"owner": 0, "running": 0, "waiting": 1, "done": 120})
        del closed["total"]  # 옛 서버: 불러온 수
        self.assertEqual(B.board_of("p", dash, closed)["counts"]["done"], 3)
        for bad in ("120", True, -1):
            self.assertEqual(B.board_of("p", dash, dict(closed, total=bad))["counts"]["done"], 3)


class Decision(unittest.TestCase):
    def test_colon_form(self):
        """머리를 ### 대신 「질문:」 줄로, 보기를 「보기:」 아래 「- 이름: 설명」 목록으로 써도 같은 결정 묶음이다."""
        d = B.decision_of(COLON_DECISION, B.directives_of(COLON_DECISION)["choices"])
        self.assertEqual(d["question"], "청크를 어떤 크기로 자를까요? 측정에서 떨어졌습니다.")
        self.assertEqual(d["background"], "- 1,500자는 500자보다 낮다: 0.917→0.817\n- 원인은 하루 기록 하나")
        self.assertEqual([o["name"] for o in d["options"]], ["하루 기록만 500자", "1,500자 그대로 + qwen3"])
        self.assertEqual(d["options"][0]["body"], "날짜 노트만 500자로.\n  합치기 전에 다시 채점한다.")
        self.assertEqual([o["choice"] for o in d["options"]], ["하루 기록만 500자 (추천)", "1,500자 그대로 + qwen3"])
        self.assertEqual(d["recommended"], "하루 기록만 500자")
        self.assertEqual(d["recommendation"], "하루 기록만 500자. 떨어진 곳만 고친다.")
        self.assertEqual(len(d["judges"]), 2)
        self.assertTrue(d["split"])

    def test_heading_option_keeps_bullets(self):
        """### 보기: 이름 아래의 「- 가: 나」 목록은 보기 본문이다(보기로 쪼개지 않는다)."""
        body = "### 질문\n고를까?\n### 보기: 가\n- 좋은 점: 빠름\n- 나쁜 점: 비쌈\n### 보기: 나\n그대로\n선택: 가 | 나"
        d = B.decision_of(body, B.directives_of(body)["choices"])
        self.assertEqual([o["name"] for o in d["options"]], ["가", "나"])
        self.assertEqual(d["options"][0]["body"], "- 좋은 점: 빠름\n- 나쁜 점: 비쌈")

    def test_four_parts(self):
        d = B.decision_of(DECISION, B.directives_of(DECISION)["choices"])
        self.assertEqual(d["question"], "붉은 테두리를 쓸까?\n지금 정해야 카드 그림을 뽑는다.")
        self.assertEqual(d["background"], "- 지금 테두리는 회색")
        self.assertEqual([o["name"] for o in d["options"]], ["붉은 테두리", "회색 그대로"])
        self.assertEqual([o["choice"] for o in d["options"]], ["붉은 테두리 (추천)", "회색 그대로"])
        self.assertEqual(d["options"][0]["body"], "눈에 띈다.")  # 그림: 줄은 절 글에서 빠진다
        self.assertEqual(d["recommended"], "붉은 테두리")
        self.assertEqual([(j["who"], j["pick"]) for j in d["judges"]], [("Claude", "붉은 테두리"), ("Codex", "회색 그대로")])
        self.assertTrue(d["split"])
        self.assertEqual(d["recommendation"], "붉은 테두리가 낫다.")

    def test_card_summary_is_question(self):
        card = B.card_of({"ID": "x", "Body": DECISION, "Labels": ["status:owner", "ui"], "State": "open"}, set())
        self.assertEqual(card["summary"], "붉은 테두리를 쓸까?")
        self.assertEqual(card["column"], "owner")
        self.assertEqual(card["labels"], ["ui"])

    def test_old_form(self):
        body = "고를 것\n선택: A안 | B안"
        self.assertIsNone(B.decision_of(body, B.directives_of(body)["choices"]))
        self.assertEqual(B.card_of({"ID": "y", "Body": body}, set())["choices"], ["A안", "B안"])

    def test_chosen(self):
        js = [{"Title": "[fdboard] 소유자 선택: A", "Body": "소유자 선택: A", "At": "2026-11-23T01:00:00Z"},
              {"Title": "[fdboard] 소유자 선택: B", "Body": "소유자 선택: B", "At": "2026-11-23T02:00:00Z"},
              {"Title": "남의 노트", "Body": "소유자 선택: C", "At": "2026-11-23T03:00:00Z"}]
        self.assertEqual(B.chosen_of(js, ["status:owner-done"]), "B")
        self.assertEqual(B.chosen_of(js, ["status:owner"]), "")  # 조정자가 다시 묻는 중


class Claims(unittest.TestCase):
    def test_str_and_dict(self):
        dash = {"sessions": [
            {"view": {"Claims": ["a", {"ItemID": "b"}, {"ItemID": "c", "ReleasedAt": "2026-11-23T00:00:00Z"}]}},
            {"view": {"Claims": None}}, {}]}
        self.assertEqual(B.claimed_ids(dash), {"a", "b"})

    def test_column(self):
        self.assertEqual(B.column_of({"ID": "a", "State": "open"}, {"a"}), "running")
        self.assertEqual(B.column_of({"ID": "a", "State": "done", "Labels": ["status:running"]}, {"a"}), "done")
        self.assertEqual(B.column_of({"ID": "a", "State": "open", "Labels": ["status:owner-ask"]}, set()), "owner")
        self.assertEqual(B.column_of({"ID": "a", "State": "open"}, set()), "waiting")

    def test_move(self):
        self.assertEqual(B.move_labels("waiting"), ([], list(B.STATUS_LABELS)))
        self.assertIsNone(B.move_labels("done"))


class Files(unittest.TestCase):
    def test_private_tmp_root(self):
        roots, prefixes = B.roots_of("/private/tmp/claude-1000")
        self.assertIn("/tmp/claude-1000", prefixes)  # /tmp 로 와도 뿌리를 뗀다
        keep = B.ROOT_PREFIXES
        B.ROOT_PREFIXES = prefixes
        try:
            self.assertEqual(B.file_denied("/private/tmp/claude-1000/proj/sess/scratchpad/shot.png"), "")
            self.assertEqual(B.file_denied("/tmp/claude-1000/proj/sess/scratchpad/shot.png"), "")
            self.assertIn("비밀", B.file_denied("/private/var/shot.png"))  # 뿌리 밖의 private 는 그대로 막힌다
        finally:
            B.ROOT_PREFIXES = keep

    def test_refusals(self):
        self.assertIn("숨김", B.file_denied("/r/.certs/firebase/app.json"))
        self.assertIn("숨김", B.file_denied("/r/.env.png"))
        self.assertIn("숨김", B.file_denied("/r/repo/.git/HEAD.txt"))
        self.assertEqual(B.file_denied("/r/.claude/worktrees/a/shot.png"), "")
        self.assertIn("비밀", B.file_denied("/r/serviceAccountKey.json"))
        self.assertIn("확장자", B.file_denied("/r/notes.pdf"))

    def test_symlink_escape(self):
        with tempfile.TemporaryDirectory() as root, tempfile.TemporaryDirectory() as outside:
            inside = os.path.join(root, "shot.png")
            open(inside, "wb").close()
            secret = os.path.join(outside, "leak.png")
            open(secret, "wb").close()
            link = os.path.join(root, "link.png")
            os.symlink(secret, link)
            keep = B.FILE_ROOTS, B.ROOT_PREFIXES
            B.FILE_ROOTS, B.ROOT_PREFIXES = B.roots_of(root)
            try:
                self.assertEqual(B.file_policy(inside), (os.path.realpath(inside), ""))
                real, why = B.file_policy(link)
                self.assertIsNone(real)
                self.assertTrue(why)
                self.assertEqual(B.file_policy("shot.png"), (None, "절대 경로만"))
                self.assertEqual(B.file_policy(os.path.join(root, "none.png")), (None, "파일이 없음"))
            finally:
                B.FILE_ROOTS, B.ROOT_PREFIXES = keep


class Config(unittest.TestCase):
    def test_hosts(self):
        self.assertTrue(B.host_ok({"Host": "127.0.0.1:7430"}))
        self.assertTrue(B.host_ok({"Host": "board.example.ts.net:37430"}))
        self.assertFalse(B.host_ok({"Host": "evil.example:7430"}))
        self.assertFalse(B.same_origin({"Origin": "https://evil.example"})[0])
        self.assertTrue(B.same_origin({"Sec-Fetch-Site": "same-origin"})[0])

    def test_no_default_project(self):
        self.assertEqual(B.DEFAULT_PROJECT, "")

    def test_links(self):
        raw = [{"name": "모두", "url": "https://a/"}, {"name": "게임", "url": "https://b/", "project": "game"},
               {"name": "남", "url": "https://c/", "project": "other"}, {"name": "주소 없음"}]
        self.assertEqual([l["name"] for l in B.links_of(raw, "game")], ["모두", "게임"])
        self.assertEqual(B.read_links("game"), (200, {"links": [], "file": "/nonexistent/links.json", "missing": True}))
        with self.assertRaises(ValueError):
            B.links_of({"name": "x"}, "game")


OWNER = "owner@example.com"
SECOND = "second@example.com"
SECRET = "s" * 40
AUTH = {"secret": SECRET, "owner_logins": [OWNER]}
TS = "board.example.ts.net:37430"


class FdEndpoint(unittest.TestCase):
    """보드가 fd 에 싣는 주소 · 토큰(fd 클라이언트 설정 판 1 · 판 2). 저장된 토큰은 받은 origin 으로만 간다."""

    TOK = {"default": {"origin": "https://fd.example.internal:7420", "token": "t-device"}}
    # config.json 은 판 1 꼴이다(옛 판 fd 와 함께 쓰는 파일), servers.json 이 판 2 칸이다.
    CFG = {"url": "https://FD.example.internal:7420/"}
    SRV = {"schema": 2, "servers": [{"name": "default", "attach_roots": []}], "repos": []}

    def test_reads_the_token_file_of_the_first_server(self):
        self.assertEqual(B.endpoint_of(self.CFG, self.SRV, self.TOK.get), ("https://FD.example.internal:7420", "t-device"))

    def test_device_token_wins_over_the_shared_token_even_without_servers_json(self):
        """막음: config.json 이 판 1 꼴이면 토큰 파일을 안 보고 공용 토큰을 골랐다 - 로그인한 머신(accounts 단계)에서 거절됐다."""
        shared = dict(self.CFG, token="t-shared")
        self.assertEqual(B.endpoint_of(shared, {}, self.TOK.get)[1], "t-device")
        self.assertEqual(B.endpoint_of(shared, self.SRV, self.TOK.get)[1], "t-device")
        self.assertEqual(B.endpoint_of(shared, {}, {}.get)[1], "t-shared")  # 토큰 파일이 없을 때만 공용 토큰
        named = {"schema": 2, "servers": [{"name": "home"}], "repos": []}
        self.assertEqual(B.endpoint_of(shared, named, {"home": self.TOK["default"]}.get)[1], "t-device")
        self.assertEqual(B.endpoint_of(shared, named, self.TOK.get)[1], "t-shared")  # 첫 서버의 이름으로 찾는다

    def test_never_sends_a_token_to_another_origin(self):
        self.assertEqual(B.endpoint_of(self.CFG, self.SRV, self.TOK.get, "https://other.example:7420"), ("https://other.example:7420", ""))
        moved = {"default": {"origin": "https://old.example:7420", "token": "t-old"}}
        self.assertEqual(B.endpoint_of(self.CFG, self.SRV, moved.get)[1], "")
        # 토큰 파일이 다른 origin 의 것이면 같은 origin 의 공용 토큰으로 간다(fd 클라이언트의 TokenFor 와 같다).
        self.assertEqual(B.endpoint_of(dict(self.CFG, token="t-shared"), self.SRV, moved.get)[1], "t-shared")

    def test_env_token_wins_when_given(self):
        self.assertEqual(B.endpoint_of(self.CFG, self.SRV, self.TOK.get, "https://other.example:7420", "t-env"), ("https://other.example:7420", "t-env"))

    def test_v1_keeps_working(self):
        v1 = {"url": "http://127.0.0.1:7420", "token": "t-shared"}
        self.assertEqual(B.endpoint_of(v1, {}, {}.get), ("http://127.0.0.1:7420", "t-shared"))
        self.assertEqual(B.endpoint_of({"token": "t-shared"}, {}, {}.get), ("http://127.0.0.1:7420", "t-shared"))
        self.assertEqual(B.endpoint_of(v1, {}, {}.get, "http://elsewhere.example:7420")[1], "")
        self.assertEqual(B.endpoint_of({}, {}, self.TOK.get), ("http://127.0.0.1:7420", ""))  # 빈 설정은 저장된 토큰을 안 싣는다

    def test_fd_config_reads_both_files(self):
        import tempfile
        d = tempfile.mkdtemp()
        old = B.CONFIG
        try:
            B.CONFIG = os.path.join(d, "config.json")
            with open(B.CONFIG, "w") as f:
                json.dump({"url": "https://fd.example.internal:7420", "token": "t-shared"}, f)
            os.makedirs(os.path.join(d, "tokens"))
            with open(os.path.join(d, "tokens", "home"), "w") as f:
                json.dump({"origin": "https://fd.example.internal:7420", "token": "t-device"}, f)
            self.assertEqual(B.fd_config()[1], "t-shared")  # servers.json 이 없으면 첫 서버는 default
            with open(os.path.join(d, "servers.json"), "w") as f:
                json.dump({"schema": 2, "servers": [{"name": "home"}], "repos": []}, f)
            self.assertEqual(B.fd_config(), ("https://fd.example.internal:7420", "t-device"))
        finally:
            B.CONFIG = old

    def test_fd_config_refuses_a_broken_servers_json(self):
        """깨진 servers.json 은 「묶기 없음」이 아니다 - config.json 의 주소 · 토큰으로 보내지 않고 선다(fd 클라이언트와 같은 fail closed).
        환경 FD_URL 로 이 실행의 주소를 정했으면 그것이고, 토큰은 FD_TOKEN 뿐이다(저장된 토큰은 안 싣는다)."""
        import tempfile
        d = tempfile.mkdtemp()
        old, old_env = B.CONFIG, B.env
        try:
            B.CONFIG = os.path.join(d, "config.json")
            with open(B.CONFIG, "w") as f:
                json.dump({"url": "https://fd-a.example.internal:7420", "token": "t-shared-a"}, f)
            with open(os.path.join(d, "servers.json"), "w") as f:
                f.write("{ broken")
            B.env = lambda k, default="": ""
            with self.assertRaises(ValueError):
                B.fd_config()
            B.env = lambda k, default="": {"FD_URL": "https://fd-a.example.internal:7420"}.get(k, default)
            self.assertEqual(B.fd_config(), ("https://fd-a.example.internal:7420", ""))
        finally:
            B.CONFIG, B.env = old, old_env

    def test_fd_call_does_not_follow_redirects(self):
        """fd 가 리다이렉트로 답하면 따라가지 않는다 - Authorization 이 다른 출처로 따라가면 토큰이 샌다."""
        import http.server
        import threading
        seen = []

        class Sink(http.server.BaseHTTPRequestHandler):
            def do_GET(self):
                seen.append(self.headers.get("Authorization"))
                self.send_response(200)
                self.send_header("Content-Type", "application/json")
                self.end_headers()
                self.wfile.write(b"{}")

            def log_message(self, *a):
                pass

        sink = http.server.HTTPServer(("127.0.0.1", 0), Sink)

        class Redirect(http.server.BaseHTTPRequestHandler):
            def do_GET(self):
                self.send_response(307)
                self.send_header("Location", "http://localhost:%d/stolen" % sink.server_port)
                self.end_headers()

            def log_message(self, *a):
                pass

        red = http.server.HTTPServer(("127.0.0.1", 0), Redirect)
        for srv in (sink, red):
            threading.Thread(target=srv.serve_forever, daemon=True).start()
        keep = B.fd_config
        B.fd_config = lambda: ("http://127.0.0.1:%d" % red.server_port, "t-secret")
        try:
            status, out = B.fd_call("GET", "/api/v1/board")
        finally:
            B.fd_config = keep
            for srv in (sink, red):
                srv.shutdown()
                srv.server_close()
        self.assertEqual(seen, [])  # 다른 출처로 안 갔다
        self.assertEqual(status, 502)
        self.assertEqual(out["error"]["code"], "fd_redirect")

    def test_origin_matches_the_go_client(self):
        self.assertEqual(B.origin_of("HTTPS://Fd.Example:443/x"), "https://fd.example:443")
        self.assertEqual(B.origin_of("http://[::1]:7420"), "http://::1:7420")
        self.assertEqual(B.origin_of("no-scheme"), "")


class Recorder:
    """fd 로 나가는 연결의 자리(FD_OPENER)를 대신한다. 여기 닿은 요청이 망에 나간 요청이다 - 루프백 밖 이름은 시험 기계에서
    실제 서버로 풀 수 없으므로(풀리지 않으면 거절이 없어도 0건이라 시험이 헛돈다) 전송 자리에서 센다."""

    def __init__(self, body=b'{"ok": true}'):
        self.seen, self.body = [], body

    def open(self, req, timeout=None):
        self.seen.append((req.full_url, req.get_header("Authorization")))
        r = Resp(self.body)
        r.status = 200
        return r


class Resp(io.BytesIO):
    status = 200


class FdTransport(unittest.TestCase):
    """막음: 루프백 밖 평문 http 는 Authorization 을 망에 싣는다 - NoRedirect 는 첫 요청의 머리를 못 지킨다. fd 로 가는 요청 전부가
    fd_call 한 자리에서 연결을 열기 전에 transport_refusal 을 지난다."""

    def with_fd(self, url, rec):
        keep = B.fd_config, B.FD_OPENER
        B.fd_config, B.FD_OPENER = (lambda: (url, "t-secret")), rec
        return keep

    def test_refusal_table(self):
        for ok in ("https://fd.example.internal:7420", "HTTPS://fd.example.internal", "http://127.0.0.1:7420", "http://127.8.9.1:7420",
                   "http://localhost:7420", "http://LOCALHOST.:7420", "http://[::1]:7420", "http://[::ffff:127.0.0.1]:7420"):
            self.assertEqual(B.transport_refusal(ok + "/healthz"), "", ok)
        for bad in ("http://fd.example.internal:7420", "http://100.64.0.1:7420", "http://0.0.0.0:7420", "http://[::]:7420",
                    "http://localhost.example:7420", "ftp://127.0.0.1/x", "file:///etc/hosts", "no-scheme", "http://", "http://h:99999"):
            self.assertNotEqual(B.transport_refusal(bad), "", bad)
        self.assertIn("http://fd.example.internal:7420", B.transport_refusal("http://fd.example.internal:7420/api/v1/whoami"))

    def test_sends_nothing_to_plain_http_off_loopback(self):
        rec = Recorder()
        keep = self.with_fd("http://fd.example.internal:7420", rec)
        try:
            got = [B.fd_get("/api/v1/projects"), B.fd_get("/healthz"), B.fd_get("/api/v1/whoami"),
                   B.fd_post("/api/v1/judgments", {"title": "t"}), B.drop_inbox("s1", "/tmp/x.sock")]
            health = B.health_of()
        finally:
            B.fd_config, B.FD_OPENER = keep
        self.assertEqual(rec.seen, [])  # 연결을 하나도 안 열었다
        for code, body in got:
            self.assertEqual((code, body["error"]["code"]), (502, "fd_transport_refused"))
            self.assertNotIn("t-secret", json.dumps(body, ensure_ascii=False))
            self.assertNotIn("t-se", body["error"]["message"])
        self.assertEqual(health, (502, {"ok": False, "fd": False, "fd_principal": "unknown", "fd_auth_mode": "unknown", "convention": "human",
                                        "fd_error": "fd_transport_refused"}))

    def test_loopback_http_and_https_still_go(self):
        for url in ("http://127.0.0.1:7420", "http://localhost:7420", "http://[::1]:7420", "https://fd.example.internal:7420"):
            rec = Recorder()
            keep = self.with_fd(url, rec)
            try:
                code, _ = B.fd_get("/api/v1/projects")
            finally:
                B.fd_config, B.FD_OPENER = keep
            self.assertEqual(code, 200, url)
            self.assertEqual(rec.seen, [(url + "/api/v1/projects", "Bearer t-secret")], url)


    def test_loopback_http_never_rides_the_environment_proxy(self):
        """막음: 기본 opener 는 루프백 http 도 환경 HTTP_PROXY 로 보낸다 - Bearer 가 평문으로 그 프록시에 실린다. 프록시를 세운
        환경에서 fd_opener 를 지어도 프록시 수신은 0건이고 fd 가 직접 받는다. https 만 환경 프록시를 따른다(fd_proxies)."""
        import http.server
        import threading
        hits = {"proxy": [], "fd": []}

        def handler(name):
            class H(http.server.BaseHTTPRequestHandler):
                def do_GET(self):
                    hits[name].append((self.path, self.headers.get("Authorization")))
                    self.send_response(200)
                    self.send_header("Content-Type", "application/json")
                    self.end_headers()
                    self.wfile.write(b'{"ok": true}')

                def log_message(self, *a):
                    pass
            return H

        proxy = http.server.HTTPServer(("127.0.0.1", 0), handler("proxy"))
        fd = http.server.HTTPServer(("127.0.0.1", 0), handler("fd"))
        for srv in (proxy, fd):
            threading.Thread(target=srv.serve_forever, daemon=True).start()
        pu = "http://127.0.0.1:%d" % proxy.server_port
        names = ("HTTP_PROXY", "http_proxy", "HTTPS_PROXY", "https_proxy", "ALL_PROXY", "all_proxy", "NO_PROXY", "no_proxy")
        saved = {k: os.environ.get(k) for k in names}
        keep = B.fd_config, B.FD_OPENER
        try:
            for k in names:
                os.environ.pop(k, None)
            os.environ.update({"HTTP_PROXY": pu, "http_proxy": pu, "HTTPS_PROXY": pu, "https_proxy": pu, "ALL_PROXY": pu, "all_proxy": pu})
            B.fd_config = lambda: ("http://127.0.0.1:%d" % fd.server_port, "t-secret")
            B.FD_OPENER = B.fd_opener()
            code, _ = B.fd_get("/api/v1/whoami")
        finally:
            B.fd_config, B.FD_OPENER = keep
            for k, v in saved.items():
                if v is None:
                    os.environ.pop(k, None)
                else:
                    os.environ[k] = v
            for srv in (proxy, fd):
                srv.shutdown()
                srv.server_close()
        self.assertEqual(hits["proxy"], [])  # 프록시에는 아무것도 안 갔다
        self.assertEqual((code, hits["fd"]), (200, [("/api/v1/whoami", "Bearer t-secret")]))
        self.assertEqual(B.fd_proxies({"http": pu, "https": pu, "ftp": pu, "no": "x"}), {"https": pu, "no": "x"})


class Principal(unittest.TestCase):
    """보드 /healthz 의 fd_principal · fd_auth_mode: 갈래 이름만(계정 이름 · 기기 id · 토큰 없음)."""

    def test_principal_of(self):
        for kind in ("device", "shared", "anonymous", "web", "bootstrap"):
            self.assertEqual(B.principal_of(200, {"kind": kind, "login": "owner", "machine_id": "m1"}), kind)
        self.assertEqual(B.principal_of(200, {"kind": "admin"}), "unknown")
        self.assertEqual(B.principal_of(200, {}), "unknown")
        self.assertEqual(B.principal_of(200, None), "unknown")
        self.assertEqual(B.principal_of(401, {"error": {"code": "credential_revoked"}}), "rejected")
        self.assertEqual(B.principal_of(401, None), "rejected")
        self.assertEqual(B.principal_of(404, {"kind": "device"}), "unknown")  # whoami 가 없는 옛 서버
        # 물었는데 답을 못 읽었다(5xx · 보드 쪽 전송 실패 · 거절) - unknown 으로 접지 않는다(install.sh 가 멈춘다).
        for code in (403, 429, 500, 502, 503):
            self.assertEqual(B.principal_of(code, {"kind": "device"}), "failed", code)

    def test_health_of_names_the_whoami_failure(self):
        """fd /healthz 는 200 인데 whoami 가 5xx · 전송 실패면 fd_principal 은 failed 이고 fd_whoami_error 가 그 갈래 이름이다(원문 없음).
        whoami 가 404(옛 서버)면 unknown 이고 fd_whoami_error 를 싣지 않는다."""
        keep = B.fd_get
        try:
            for who, principal, err in (((503, {"error": {"code": "http_503", "message": "Bearer secret"}}), "failed", "http_503"),
                                        ((502, {"error": {"code": "fd_unreachable", "message": "dial 127.0.0.1"}}), "failed", "fd_unreachable"),
                                        ((404, {}), "unknown", None), ((200, {"kind": "device"}), "device", None)):
                B.fd_get = lambda path, _w=who, **q: (200, {"ok": True, "auth_mode": "accounts"}) if path == "/healthz" else _w
                code, body = B.health_of()
                self.assertEqual((code, body["fd_principal"], body.get("fd_whoami_error")), (200, principal, err), who)
                self.assertNotIn("secret", json.dumps(body))
        finally:
            B.fd_get = keep

    def test_auth_mode_of(self):
        self.assertEqual(B.auth_mode_of({"auth_mode": "transition"}), "transition")
        self.assertEqual(B.auth_mode_of({"auth_mode": "accounts"}), "accounts")
        for body in ({}, {"auth_mode": "open"}, {"auth_mode": None}, None, []):
            self.assertEqual(B.auth_mode_of(body), "unknown", body)


class Embed(unittest.TestCase):
    def test_allowlist(self):
        ok = lambda u: B.embed_allowed(u, "tail0.ts.net", {8000})[0]
        self.assertTrue(ok("https://mac.tail0.ts.net:30818/"))
        self.assertFalse(ok("https://mac.othertail.ts.net/"))  # 남의 tailnet
        self.assertFalse(ok("https://mac.tail0.ts.net.evil.example/"))
        self.assertFalse(ok("https://user@mac.tail0.ts.net/"))
        self.assertFalse(ok("http://127.0.0.1:7420/"))  # fd 서버 같은 이 맥의 다른 포트
        self.assertTrue(ok("http://localhost:8000/"))
        self.assertFalse(ok("file:///etc/passwd"))
        self.assertFalse(B.embed_allowed("https://mac.tail0.ts.net/", "", set())[0])  # tailnet 미설정이면 안 부름

    def test_redirect_not_followed(self):
        import http.server
        import threading
        hits = []

        class H(http.server.BaseHTTPRequestHandler):
            def do_HEAD(self):
                hits.append(self.path)
                self.send_response(302)
                self.send_header("Location", "http://127.0.0.1:%d/next" % self.server.server_port)
                self.end_headers()

            def log_message(self, *a):
                pass

        srv = http.server.HTTPServer(("127.0.0.1", 0), H)
        t = threading.Thread(target=srv.serve_forever, daemon=True)
        t.start()
        keep = B.PREVIEW_PORTS
        B.PREVIEW_PORTS = {srv.server_port}
        try:
            v = B.embed_check("http://127.0.0.1:%d/start" % srv.server_port)
        finally:
            B.PREVIEW_PORTS = keep
            srv.shutdown()
            srv.server_close()
        self.assertFalse(v["ok"])
        self.assertIn("리다이렉트", v["reason"])
        self.assertEqual(hits, ["/start"])  # /next 로 안 갔다


class InstallReady(unittest.TestCase):
    """install.sh 의 마지막 판정(보드 /healthz 한 응답의 상태 · fd= · 기기 토큰이 아니면 경고 또는 BOARD_INSTALL_FAILED). install.sh 는
    launchd 를 건드리므로 통째로 돌리지 않는다 - 그 판정 덩이만 소스에서 잘라, 보드 /healthz 를 흉내 내는 curl 함수(부를 때마다
    FAKE_HZ<n> 의 n 번째 답, 다 쓰면 마지막 답)와 루프백만 내는 lsof 함수와 함께 bash 로 돌린다."""

    START = "# 보드 /healthz 를 **한 응답으로** 판정한다"
    END = 'owners=$owners fd=$principal"'

    @classmethod
    def setUpClass(cls):
        with open(os.path.join(HERE, "install.sh")) as f:
            src = f.read()
        i, j = src.index(cls.START), src.index(cls.END) + len(cls.END)
        cls.block = src[i:j]

    def run_block(self, *answers, require=None):
        """answers 는 (본문, 상태 숫자) 차례다. 상태 숫자가 None 이면 그 조회는 연결 실패(curl 이 000 을 내고 7 로 끝난다)다.
        부른 횟수는 파일에 센다 - install.sh 는 curl 을 $( … ) 안에서 부르므로 셸 변수로 세면 부름마다 첫 답이 나온다."""
        import subprocess
        with tempfile.TemporaryDirectory() as d:
            env = {"PATH": os.environ.get("PATH", "/usr/bin:/bin"), "HOME": d, "N": str(len(answers)),
                   "CALLS": os.path.join(d, "calls")}
            for n, (body, code) in enumerate(answers, 1):
                env["FAKE_HZ%d" % n] = body
                env["FAKE_CODE%d" % n] = "" if code is None else str(code)
            if require is not None:
                env["FD_BOARD_REQUIRE_DEVICE"] = require
            script = ("set -euo pipefail\necho 0 > \"$CALLS\"\n"
                      "curl() { local calls b c; calls=$(( $(cat \"$CALLS\") + 1 )); echo \"$calls\" > \"$CALLS\"; "
                      "[ \"$calls\" -le \"$N\" ] || calls=$N; eval \"b=\\${FAKE_HZ$calls} c=\\${FAKE_CODE$calls}\"; "
                      "printf '%s' \"$b\"; if [ -z \"$c\" ]; then printf '\\n000'; return 7; fi; printf '\\n%s' \"$c\"; }\n"
                      "lsof() { printf 'COMMAND PID USER FD TYPE DEVICE SIZE NODE NAME\\npy 1 u 3u IPv4 0 0t0 TCP 127.0.0.1:%s (LISTEN)\\n' \"${3#-iTCP:}\"; }\n"
                      "sleep() { :; }\npy=" + sys.executable +
                      "\nport=7430 lport=7431 label=L here=/x hosts= owners=1 log=/dev/null\n" + self.block + "\n")
            p = subprocess.run(["bash", "-c", script], env=env, capture_output=True, text=True, timeout=30)
            self.calls = int(open(env["CALLS"]).read().strip() or 0)
        return p.returncode, p.stdout, p.stderr

    def hz(self, principal=None, mode=None, fd_error=None, ok=True, convention="human"):
        d = {"ok": ok, "fd": ok}
        if convention is not None:
            d["convention"] = convention
        if principal is not None:
            d["fd_principal"] = principal
        if mode is not None:
            d["fd_auth_mode"] = mode
        if fd_error is not None:
            d["fd_error"] = fd_error
        return json.dumps(d)

    def test_old_board_without_the_human_convention_fails(self):
        """막음: 떠 있는 보드가 /healthz 에 convention human 을 안 내면(옛 board.py) BOARD_READY 대신 BOARD_INSTALL_FAILED 다 - 옛 보드는
        사람 차례 새 이름 카드를 「대기」에 두고 수신함에서 놓친다."""
        for conv in (None, "owner"):
            code, out, err = self.run_block((self.hz("device", "accounts", convention=conv), 200))
            self.assertEqual(code, 1, conv)
            self.assertNotIn("BOARD_READY", out, conv)
            self.assertIn("꼬리표 규약 human", err, conv)
        code, out, err = self.run_block((self.hz("device", "accounts"), 200))
        self.assertEqual(code, 0, err)

    def test_device_is_ready_without_a_warning(self):
        for mode in ("transition", "accounts"):
            code, out, err = self.run_block((self.hz("device", mode), 200), require="1")
            self.assertEqual(code, 0, err)
            self.assertTrue(out.strip().startswith("BOARD_READY ") and out.strip().endswith(" fd=device"), out)
            self.assertEqual(err, "")

    def test_every_principal_kind_passes_through(self):
        """install.sh 는 주체 목록을 따로 두지 않고 보드가 고른 이름을 싣는다 - 보드의 PRINCIPAL_KINDS(서버 auth.Kinds 와 Go 시험이
        맞댄다) 전부가 fd=<이름> 으로 나온다. 목록을 다시 두면 서버에 갈래가 늘 때 그 주체가 unknown 으로 읽힌다."""
        for kind in B.PRINCIPAL_KINDS + ("rejected", "unknown"):
            code, out, err = self.run_block((self.hz(kind, "transition"), 200))
            self.assertEqual(code, 0, (kind, err))
            self.assertTrue(out.strip().endswith(" fd=" + kind), (kind, out))

    def test_shared_in_transition_warns_and_is_ready(self):
        code, out, err = self.run_block((self.hz("shared", "transition"), 200))
        self.assertEqual(code, 0, err)
        self.assertTrue(out.strip().endswith(" fd=shared"), out)
        self.assertIn("기기 토큰이 아니라 shared", err)
        self.assertNotIn("BOARD_INSTALL_FAILED", err)

    def test_not_device_fails_in_accounts_or_when_cutover_check_asks(self):
        for principal, mode, require in (("shared", "accounts", None), ("rejected", "accounts", None), ("unknown", "accounts", "0"),
                                         ("shared", "transition", "1"), ("anonymous", "transition", "1"), (None, None, "1")):
            code, out, err = self.run_block((self.hz(principal, mode), 200), require=require)
            self.assertEqual(code, 1, (principal, mode, require))
            self.assertNotIn("BOARD_READY", out, (principal, mode, require))
            self.assertIn("BOARD_INSTALL_FAILED: 보드가 기기 토큰이 아니라 %s 로" % (principal or "unknown"), err)

    def test_judges_the_same_response_that_answered_200(self):
        """막음: 첫 조회가 200 이면 그 응답으로 주체 · 단계를 판정한다 - 그 뒤 조회가 실패해도 fd=unknown 으로 바뀌어 accounts 서버가
        BOARD_READY 로 지나가는 일이 없다. 대역 curl 은 둘째 부름부터 연결 실패다."""
        code, out, err = self.run_block((self.hz("shared", "accounts"), 200), ("", None))
        self.assertEqual(code, 1, out)
        self.assertIn("BOARD_INSTALL_FAILED: 보드가 기기 토큰이 아니라 shared 로", err)
        self.assertEqual(self.calls, 1, "200 을 받은 뒤 /healthz 를 다시 물었다")
        code, out, err = self.run_block((self.hz("device", "accounts"), 200), ("", None))
        self.assertEqual(code, 0, err)
        self.assertTrue(out.strip().endswith(" fd=device"), out)

    def test_unreadable_answer_fails_but_missing_fields_read_unknown(self):
        """조회 실패(200 인데 본문을 못 읽음 · 연결 실패)는 늘 BOARD_INSTALL_FAILED 다. 칸이 없는 것(옛 판 board.py)은 unknown 이고
        전환 단계면 경고만이다 - 둘을 가른다."""
        for body in ("not json", "[]", ""):
            code, out, err = self.run_block((body, 200))
            self.assertEqual(code, 1, body)
            self.assertNotIn("BOARD_READY", out, body)
            self.assertIn("보드 /healthz 를 못 읽었다(상태 200)", err, body)
        code, out, err = self.run_block(("", None))
        self.assertEqual(code, 1, out)
        self.assertIn("= 000 · 보드 /healthz 를 못 읽었다", err)
        for body in (self.hz(), self.hz("device; rm -rf /", "transition")):
            code, out, err = self.run_block((body, 200))
            self.assertEqual(code, 0, (body, err))
            self.assertTrue(out.strip().endswith(" fd=unknown"), (body, out))
            self.assertIn("기기 토큰이 아니라 unknown", err)
        code, out, err = self.run_block((self.hz("device; rm -rf /", "accounts"), 200))
        self.assertEqual(code, 1, out)

    def test_whoami_failure_stops_but_an_old_board_reads_unknown(self):
        """막음: 보드 /healthz 가 200 인데 보드의 whoami 가 5xx · 전송 실패(fd_principal failed)면 unknown 으로 접지 않고
        BOARD_INSTALL_FAILED 로 선다 - 전환 단계 · 확인 요구 없음이어도. 칸이 없는 것(옛 판 board.py)만 unknown 이다(경고 뒤 BOARD_READY)."""
        for whoerr in ("http_503", "fd_unreachable"):
            d = json.loads(self.hz("failed", "transition"))
            d["fd_whoami_error"] = whoerr
            code, out, err = self.run_block((json.dumps(d), 200))
            self.assertEqual(code, 1, (whoerr, out))
            self.assertNotIn("BOARD_READY", out, whoerr)
            self.assertIn("BOARD_INSTALL_FAILED: 보드가 fd /healthz 는 읽었는데 whoami 를 못 읽었다(%s)" % whoerr, err)
        code, out, err = self.run_block((self.hz(None, None), 200))
        self.assertEqual(code, 0, err)
        self.assertTrue(out.strip().endswith(" fd=unknown"), out)
        self.assertNotIn("BOARD_INSTALL_FAILED", err)

    def test_failure_names_the_fd_error(self):
        """보드 /healthz 가 502 면 fd 실패 갈래(fd_error)로 처방을 고른다 - 평문 http 거절을 「fd 서버가 떠 있는지」로 안내하지 않는다.
        메시지 원문(주소)은 안 싣는다."""
        for fd_error, want in (("fd_transport_refused", "보드가 fd 로 보내지 않았다 - fd 주소가 루프백 밖 평문 http"),
                               ("fd_unconfigured", "보드가 fd 설정"), ("fd_redirect", "fd 가 리다이렉트로"),
                               ("fd_unreachable", "보드가 fd 에 닿지 않았다"), ("http_503", "fd /healthz 가 503 로 답했다")):
            code, out, err = self.run_block((self.hz("unknown", "unknown", fd_error, ok=False), 502))
            self.assertEqual(code, 1, fd_error)
            self.assertIn("= 502 · " + want, err, fd_error)
            if fd_error != "fd_unreachable":
                self.assertNotIn("떠 있는지", err, fd_error)


    @unittest.skipUnless(sys.platform == "darwin", "install.sh 는 macOS 만 돈다(launchd)")
    def test_check_mode_judges_without_reinstalling(self):
        """--check 는 plist · 접근 설정을 쓰지 않고 launchd 를 안 부른 채 떠 있는 보드의 /healthz 만 같은 판정으로 잰다 - fd-update 가
        컨테이너를 올린 뒤 부른다(보드는 컨테이너보다 먼저 다시 설치한다). 대역 launchctl · plutil · curl · lsof 를 PATH 앞에 둔다."""
        import subprocess
        with tempfile.TemporaryDirectory() as d:
            bin_ = os.path.join(d, "bin")
            os.mkdir(bin_)
            calls = os.path.join(d, "calls")
            fakes = {
                "launchctl": 'echo "launchctl $*" >> "$CALLS"',
                "plutil": 'echo "plutil $*" >> "$CALLS"',
                "tailscale": "exit 1",
                "curl": "printf '%s\\n200' \"$FAKE_HZ\"",
                "lsof": "printf 'COMMAND PID USER FD TYPE DEVICE SIZE NODE NAME\\npy 1 u 3u IPv4 0 0t0 TCP 127.0.0.1:%s (LISTEN)\\n' \"${3#-iTCP:}\"",
            }
            for name, body in fakes.items():
                path = os.path.join(bin_, name)
                with open(path, "w") as f:
                    f.write("#!/bin/sh\n" + body + "\n")
                os.chmod(path, 0o755)
            env = {"PATH": bin_ + ":/usr/bin:/bin:/usr/sbin:/sbin", "HOME": d, "CALLS": calls, "BOARD_PYTHON": sys.executable,
                   "FAKE_HZ": json.dumps({"ok": True, "fd": True, "convention": "human", "fd_principal": "device", "fd_auth_mode": "accounts"})}
            p = subprocess.run(["bash", os.path.join(HERE, "install.sh"), "--check"], env=env, capture_output=True, text=True, timeout=60)
            self.assertEqual(p.returncode, 0, p.stderr)
            self.assertTrue(p.stdout.strip().startswith("BOARD_READY "), p.stdout)
            self.assertFalse(os.path.exists(calls), open(calls).read() if os.path.exists(calls) else "")
            self.assertFalse(os.path.exists(os.path.join(d, "Library", "LaunchAgents")), "plist 를 썼다")
            self.assertFalse(os.path.exists(os.path.join(d, ".config")), "접근 설정을 썼다")
            env["FAKE_HZ"] = json.dumps({"ok": True, "fd": True, "fd_principal": "device", "fd_auth_mode": "accounts"})
            p = subprocess.run(["bash", os.path.join(HERE, "install.sh"), "--check"], env=env, capture_output=True, text=True, timeout=60)
            self.assertEqual(p.returncode, 1, p.stdout)
            self.assertIn("꼬리표 규약 human", p.stderr)


class Access(unittest.TestCase):
    def deny(self, path, method="GET", local=False, auth=AUTH, **h):
        return B.access_denied({k.replace("_", "-"): v for k, v in h.items()}, path, method, local, auth)

    def test_public_port_always_needs_owner(self):
        self.assertIn("신원", self.deny("/", Host=TS))
        self.assertIn("신원", self.deny("/", Host="127.0.0.1:7430"))  # Host 를 루프백으로 위조해도
        self.assertIn("신원", self.deny("/api/board", Host="127.0.0.1:7430", Cookie="fdboard=" + SECRET))
        self.assertIn("소유자", self.deny("/", Host=TS, Tailscale_User_Login="other@example.com"))
        self.assertEqual(self.deny("/", Host=TS, Tailscale_User_Login="Owner@Example.com"), "")
        self.assertIn("쿠키", self.deny("/api/board", Host=TS, Tailscale_User_Login=OWNER))
        self.assertIn("쿠키", self.deny("/file", Host=TS, Tailscale_User_Login=OWNER, Cookie="fdboard=wrong"))
        self.assertEqual(self.deny("/api/board", Host=TS, Tailscale_User_Login=OWNER, Cookie="a=b; fdboard=" + SECRET), "")

    def test_local_port_reads_free_writes_need_secret(self):
        self.assertEqual(self.deny("/api/inbox", local=True), "")
        self.assertEqual(self.deny("/file", "HEAD", local=True), "")
        self.assertIn("X-Board-Secret", self.deny("/api/note", "POST", local=True))
        self.assertIn("X-Board-Secret", self.deny("/api/note", "POST", local=True, X_Board_Secret="wrong"))
        self.assertIn("X-Board-Secret", self.deny("/api/note", "POST", local=True, Cookie="fdboard=" + SECRET))
        self.assertEqual(self.deny("/api/note", "POST", local=True, X_Board_Secret=SECRET), "")

    def test_no_auth_file(self):
        self.assertIn("install.sh", B.access_denied({}, "/", "GET", True, {}))
        self.assertIsNone(B.read_auth("/nonexistent/auth.json"))

    def test_bind_loopback_only(self):
        self.assertEqual(B.ADDR, "127.0.0.1")
        self.assertEqual((B.PORT, B.LOCAL_PORT), (7430, 7431))
        B.check_bind("127.0.0.1")
        B.check_bind("::1")
        for bad in ("0.0.0.0", "100.64.0.1", "::"):
            with self.assertRaises(SystemExit):
                B.check_bind(bad)


class Http(unittest.TestCase):
    """실제 두 Handler(바깥 · 로컬)를 띄워 신원 · 쿠키 · 비밀 · embed 같은 출처를 본다. Host 는 설정 포트 이름으로
    준다(판정은 Host 가 아니라 어느 서버로 왔는지로 갈린다는 것이 이 시험의 요점이다)."""

    @classmethod
    def setUpClass(cls):
        import threading
        cls.keep = B.AUTH, B.Handler.log_message
        B.AUTH = AUTH
        B.Handler.log_message = lambda *a: None
        cls.pub = B.ThreadingHTTPServer(("127.0.0.1", 0), B.Handler)
        cls.loc = B.ThreadingHTTPServer(("127.0.0.1", 0), B.LocalHandler)
        for srv in (cls.pub, cls.loc):
            threading.Thread(target=srv.serve_forever, daemon=True).start()

    @classmethod
    def tearDownClass(cls):
        for srv in (cls.pub, cls.loc):
            srv.shutdown()
            srv.server_close()
        B.AUTH, B.Handler.log_message = cls.keep

    def call(self, srv, path, method="GET", body=None, **h):
        import http.client
        host = "127.0.0.1:7431" if srv is self.loc else "127.0.0.1:7430"
        c = http.client.HTTPConnection("127.0.0.1", srv.server_port, timeout=5)
        c.request(method, path, body=body, headers={"Host": host, **{k.replace("_", "-"): v for k, v in h.items()}})
        r = c.getresponse()
        r.data = r.read()
        c.close()
        return r

    def refusal(self, r):
        return json.loads(r.data)["error"]["message"]

    def test_public_spoofed_loopback_host_gets_403_and_no_cookie(self):
        r = self.call(self.pub, "/")
        self.assertEqual(r.status, 403)
        self.assertIsNone(r.getheader("Set-Cookie"))

    def test_public_owner_gets_strict_cookie(self):
        r = self.call(self.pub, "/", Tailscale_User_Login=OWNER)
        self.assertEqual(r.status, 200)
        self.assertEqual(r.getheader("Set-Cookie"), "fdboard=%s; HttpOnly; SameSite=Strict; Path=/" % SECRET)

    def test_public_file_and_api_need_cookie(self):
        me = {"Tailscale_User_Login": OWNER}
        self.assertEqual(self.call(self.pub, "/file?path=/x.png", **me).status, 403)
        self.assertEqual(self.call(self.pub, "/api/config", **me).status, 403)
        self.assertEqual(self.call(self.pub, "/api/config", Cookie="fdboard=" + SECRET, **me).status, 200)
        self.assertEqual(self.call(self.pub, "/", Host="evil.example:7430", **me).status, 421)

    def test_second_login_is_refused_even_with_a_valid_cookie(self):
        """운영 절차 「둘째 사람 확인」 의 시험판. 같은 허용 파일(owner_logins)로 소유자 + 쿠키는 통하고, 둘째 로그인은 **유효한 쿠키를
        들고도** 모든 경로에서 403 이다 - 쿠키가 없어서 난 403(소유자 + 쿠키 없음)과 까닭으로 가른다."""
        with tempfile.TemporaryDirectory() as root:
            shot = os.path.join(root, "shot.png")
            with open(shot, "wb") as f:
                f.write(b"png")
            keep = B.FILE_ROOTS, B.ROOT_PREFIXES
            B.FILE_ROOTS, B.ROOT_PREFIXES = B.roots_of(root)
            try:
                file_path = "/file?path=" + urllib.parse.quote(shot)
                owner = {"Tailscale_User_Login": OWNER, "Cookie": "fdboard=" + SECRET}
                self.assertEqual(self.call(self.pub, "/", **owner).status, 200)
                r = self.call(self.pub, file_path, **owner)
                self.assertEqual((r.status, r.data), (200, b"png"))
                no_cookie = self.call(self.pub, file_path, Tailscale_User_Login=OWNER)
                self.assertEqual(no_cookie.status, 403)
                self.assertIn("쿠키", self.refusal(no_cookie))  # 쿠키가 없어서 난 403 의 까닭
                second = {"Tailscale_User_Login": SECOND, "Cookie": "fdboard=" + SECRET}
                for path in ("/", "/healthz", file_path, "/api/config"):
                    for h in (second, {"Tailscale_User_Login": SECOND}):  # 유효한 쿠키를 들고도 · 쿠키 없이도
                        r = self.call(self.pub, path, **h)
                        self.assertEqual(r.status, 403, (path, h))
                        self.assertIn("소유자", self.refusal(r), (path, h))
                        self.assertNotIn("쿠키", self.refusal(r), (path, h))
                        self.assertIsNone(r.getheader("Set-Cookie"))
                        self.assertNotIn(b"png", r.data)
            finally:
                B.FILE_ROOTS, B.ROOT_PREFIXES = keep

    def test_healthz_says_which_principal_reads_fd(self):
        """보드 /healthz 의 fd_principal · fd_auth_mode 는 실제 fd 응답(/healthz · whoami)에서 온다. whoami 는 fd /healthz 가 200 일
        때만 묻는다. 본문에 계정 이름 · 기기 id · 토큰이 없다."""
        import http.server
        import threading
        state = {"health": 200, "whoami": (200, {"kind": "device", "login": "owner", "machine_id": "m-1", "machine_name": "mac"})}
        seen = []

        class Fd(http.server.BaseHTTPRequestHandler):
            def do_GET(self):
                seen.append((self.path, self.headers.get("Authorization")))
                code, body = (state["health"], {"ok": state["health"] == 200, "auth_mode": "accounts"}) \
                    if self.path == "/healthz" else state["whoami"]
                data = json.dumps(body).encode()
                self.send_response(code)
                self.send_header("Content-Type", "application/json")
                self.send_header("Content-Length", str(len(data)))
                self.end_headers()
                self.wfile.write(data)

            def log_message(self, *a):
                pass

        fd = http.server.HTTPServer(("127.0.0.1", 0), Fd)
        threading.Thread(target=fd.serve_forever, daemon=True).start()
        keep = B.fd_config
        B.fd_config = lambda: ("http://127.0.0.1:%d" % fd.server_port, "t-device-secret")
        try:
            r = self.call(self.loc, "/healthz")
            self.assertEqual(r.status, 200)
            self.assertEqual(json.loads(r.data), {"ok": True, "fd": True, "fd_principal": "device", "fd_auth_mode": "accounts", "convention": "human"})
            for leak in (b"t-device", b"owner", b"m-1", b"mac"):
                self.assertNotIn(leak, r.data)
            self.assertEqual(seen, [("/healthz", "Bearer t-device-secret"), ("/api/v1/whoami", "Bearer t-device-secret")])
            state["whoami"] = (401, {"error": {"code": "credential_revoked"}})
            self.assertEqual(json.loads(self.call(self.loc, "/healthz").data)["fd_principal"], "rejected")
            state["whoami"] = (404, {"error": {"code": "not_found"}})
            self.assertEqual(json.loads(self.call(self.loc, "/healthz").data)["fd_principal"], "unknown")
            state["health"] = 503
            del seen[:]
            r = self.call(self.loc, "/healthz")
            self.assertEqual(r.status, 502)
            self.assertEqual(json.loads(r.data)["fd_principal"], "unknown")
            self.assertEqual([p for p, _ in seen], ["/healthz"])  # fd 가 아프면 whoami 를 안 묻는다
        finally:
            B.fd_config = keep
            fd.shutdown()
            fd.server_close()

    def test_public_embed_same_origin(self):
        me = {"Tailscale_User_Login": OWNER, "Cookie": "fdboard=" + SECRET}
        self.assertEqual(self.call(self.pub, "/api/embed?url=https://x/", **me).status, 403)
        self.assertEqual(self.call(self.pub, "/api/embed?url=https://x/", Sec_Fetch_Site="cross-site", **me).status, 403)
        self.assertEqual(self.call(self.pub, "/api/embed?url=https://x/", Sec_Fetch_Site="same-origin", **me).status, 200)

    def test_local_port(self):
        r = self.call(self.loc, "/")
        self.assertEqual(r.status, 200)
        self.assertIsNone(r.getheader("Set-Cookie"))  # 로컬 포트는 비밀을 내주지 않는다
        self.assertEqual(self.call(self.loc, "/api/config").status, 200)
        self.assertEqual(self.call(self.loc, "/api/config", Host="127.0.0.1:7430").status, 421)
        body = '{"project": "p", "id": "x", "text": "t"}'
        js = {"Content_Type": "application/json"}
        self.assertEqual(self.call(self.loc, "/api/note", "POST", body, **js).status, 403)
        # 비밀이 맞으면 관문을 지나 fd 를 부른다(시험의 fd 설정이 없어 502).
        self.assertEqual(self.call(self.loc, "/api/note", "POST", body, X_Board_Secret=SECRET, **js).status, 502)


if __name__ == "__main__":
    unittest.main()
