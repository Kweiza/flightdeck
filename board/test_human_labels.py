"""사람 차례 꼬리표의 두 철자(새 status:human* · 옛 status:owner*) 시험. 표준 라이브러리만.

보드는 두 철자를 다 읽고 새 이름만 쓴다. 빼기는 카드에 실제로 붙은 철자로 보낸다 - 옛 서버는 이름을 안 바꿔, 새 이름만 빼라고
보내면 옛 철자가 남는다. 수신함(/api/inbox)과 「대기」 옮기기가 옛 철자 카드를 놓치지 않는지도 본다.
"""
import os
import sys
import unittest

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
from test_board import B  # noqa: E402  (같은 설정으로 읽은 board)


class Names(unittest.TestCase):
    def test_both_spellings_read_the_same(self):
        for old, new in (("status:owner", "status:human"), ("status:owner-done", "status:human-done"),
                         ("status:owner-ask", "status:human-ask")):
            for l in (old, new):
                self.assertEqual(B.column_of({"ID": "x", "State": "open", "Labels": [l]}, set()), "owner", l)
            self.assertEqual(B.owner_state_of([old]), B.owner_state_of([new]))
        self.assertEqual(B.owner_state_of(["status:human"]), "todo")
        self.assertEqual(B.owner_state_of(["status:human-ask"]), "back")
        self.assertEqual(B.owner_state_of(["status:human-done"]), "back")
        self.assertEqual(B.column_of({"ID": "x", "State": "open", "Labels": ["status:humane"]}, set()), "waiting")

    def test_card_folds_status_labels_to_new_names(self):
        card = B.card_of({"ID": "x", "Body": "b", "State": "open", "Labels": ["status:owner-done", "ui"]}, set())
        self.assertEqual(card["status_labels"], ["status:human-done"])  # 화면은 새 이름만 본다
        self.assertEqual(card["labels"], ["ui"])  # 옛 철자도 칩에서 빠진다
        self.assertEqual(card["owner_state"], "back")

    def test_chosen_waits_while_asking_in_either_spelling(self):
        js = [{"At": "1", "Title": "[fdboard] 소유자 선택: A", "Body": "소유자 선택: A", "SessionID": ""}]
        for l in ("status:human", "status:owner"):
            self.assertEqual(B.chosen_of(js, [l]), "", l)
        self.assertEqual(B.chosen_of(js, ["status:human-done"]), "A")

    def test_person_line_and_old_owner_line(self):
        d = B.directives_of("할 일: 작업 설명\n사람: 버튼 누르기\n소유자: 옛 줄\n")
        self.assertEqual(d["owner"], ["버튼 누르기", "옛 줄"])  # 할 일: 은 작업 설명이라 사람 몫으로 안 읽는다
        self.assertEqual(B.summary_of("사람: 버튼\n본문 첫 줄"), "본문 첫 줄")

    def test_write_names_are_new(self):
        self.assertEqual(B.STATUS_LABELS, ("status:human", "status:human-done", "status:human-ask", "status:running"))
        for target in ("running", "owner", "waiting"):
            add, rm = B.move_labels(target)
            self.assertFalse([l for l in add + rm if "owner" in l], target)


class Actions(unittest.TestCase):
    """fd 를 흉내 내 보드가 보내는 꼬리표 요청을 잰다."""
    def setUp(self):
        self.keep = (B.fd_get, B.fd_post)
        self.posts = []
        self.items = {}
        B.fd_post = lambda path, body: self.posts.append((path, body)) or (200, {"ok": True})

        def get(path, **q):
            if "dashboard" in path:
                return 200, {"at": "t", "open_items": list(self.items.values())}
            if path.startswith("/api/v1/items/"):
                iid = path.rsplit("/", 1)[1]
                return 200, {"item": self.items[iid], "judgments": [
                    {"At": "1", "Title": "[fdboard] 소유자: 했어", "Body": "소유자: 했어", "SessionID": ""}]}
            return 200, {"judgments": []}
        B.fd_get = get

    def tearDown(self):
        B.fd_get, B.fd_post = self.keep

    def labels_sent(self):
        return [(b["add"], b["rm"]) for p, b in self.posts if p.endswith("/label")]

    def test_done_on_old_spelling_removes_that_spelling(self):
        for l in ("status:owner", "status:human"):
            self.posts.clear()
            code, _ = B.act_done("p", {"id": "c"}, {"ID": "c", "Labels": [l, "m"]})
            self.assertEqual(code, 200)
            self.assertEqual(self.labels_sent(), [(["status:owner-done"], [l])], l)
        code, body = B.act_done("p", {"id": "c"}, {"ID": "c", "Labels": ["status:human-ask"]})
        self.assertEqual((code, body["error"]["code"]), (409, "not_owner_turn"))

    def test_choose_sends_old_spelling(self):
        item = {"ID": "c", "Body": "선택: A | B", "Labels": ["status:human"]}
        B.act_choose("p", {"id": "c", "choice": "A"}, item)
        self.assertEqual(self.labels_sent(), [(["status:owner-done"], ["status:human"])])

    def test_move_to_waiting_strips_both_spellings(self):
        item = {"ID": "c", "Labels": ["status:owner-done", "status:human-ask", "status:running", "m"]}
        B.act_move("p", {"id": "c", "to": "waiting"}, item)
        self.assertEqual(self.labels_sent(), [([], ["status:owner-done", "status:human-ask", "status:running"])])

    def test_move_to_running_and_owner(self):
        B.act_move("p", {"id": "c", "to": "running"}, {"ID": "c", "Labels": ["status:owner"]})
        self.assertEqual(self.labels_sent(), [(["status:running"], ["status:owner"])])
        self.posts.clear()
        B.act_move("p", {"id": "c", "to": "owner"}, {"ID": "c", "Labels": ["status:running"]})
        self.assertEqual(self.labels_sent(), [(["status:owner"], ["status:running"])])
        self.posts.clear()
        code, body = B.act_move("p", {"id": "c", "to": "owner"}, {"ID": "c", "Labels": ["status:owner"]})
        self.assertTrue(body.get("unchanged"))  # 옛 철자도 이미 사람 차례다
        self.assertEqual(self.posts, [])

    def test_new_card_asks_in_old_spelling(self):
        B.act_add("p", {"title": "t"})
        self.assertEqual(self.posts[-1][1]["labels"], ["status:owner-ask"])

    def test_writes_send_old_spelling(self):
        """보드가 서버에 보내는 더하기에는 새 철자가 없다 - 섞인 판에서 옛 서버 · 다른 기기의 옛 보드가 읽는 철자로 남게(새 서버는 바꿔 적는다)."""
        self.assertEqual(B.wire_labels(["status:human", "status:human-done", "status:human-ask", "status:running", "m"]),
                         ["status:owner", "status:owner-done", "status:owner-ask", "status:running", "m"])
        for to, labels in (("owner", ["status:running"]), ("running", ["status:human"]), ("waiting", ["status:human"])):
            B.act_move("p", {"id": "c", "to": to}, {"ID": "c", "Labels": labels})
        B.act_done("p", {"id": "c"}, {"ID": "c", "Labels": ["status:human"]})
        B.act_add("p", {"title": "t"})
        sent = [l for p, b in self.posts for l in (b.get("add") or b.get("labels") or [])]
        self.assertTrue(sent)
        self.assertFalse([l for l in sent if l.startswith("status:human")], sent)

    def test_inbox_finds_both_spellings(self):
        self.items = {i: {"ID": i, "Title": i, "Labels": [l]} for i, l in (
            ("a", "status:owner-done"), ("b", "status:human-done"), ("c", "status:owner-ask"), ("d", "status:human-ask"),
            ("e", "status:human"), ("f", "status:owner"))}
        code, body = B.inbox_of("p")
        self.assertEqual(code, 200)
        got = {it["id"]: it["kind"] for it in body["items"]}
        self.assertEqual(got, {"a": "owner-done", "b": "owner-done", "c": "owner-ask", "d": "owner-ask"})
        self.assertTrue(all(it["owner_notes"] for it in body["items"]))


if __name__ == "__main__":
    unittest.main()
