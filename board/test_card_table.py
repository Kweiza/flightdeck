"""칸반 카드 판정 표 하나를 board.py 로 맞댄다. 표준 라이브러리만.

표(server/internal/board/testdata/cards.json)는 같은 것을 Go 판(server/internal/board 의 board_test.go)이 맞댄다 - 두 판이 같은
입력에 같은 답을 내는 것이 이 시험의 목적이다. 판정을 고치면 표의 기대값을 고치고 두 판을 함께 고친다. 결과는 JSON 으로 한 번
돌려 맞댄다(화면이 받는 꼴 그대로 - 튜플과 목록, 빈 목록과 None 의 갈림까지).
"""
import json
import os
import re
import sys
import unittest

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, HERE)
from test_board import B  # noqa: E402  (같은 설정으로 읽은 board)

TABLE = os.path.join(HERE, "..", "server", "internal", "board", "testdata", "cards.json")


def body(lines):
    return "\n".join(lines)


def claimed(case):
    return {case["item"]["ID"]} if case["claimed"] else set()


def plain(value):
    return json.loads(json.dumps(value))


def move_plan(plan):
    """board.py 의 (더할 것, 뺄 것) 을 Go 의 LabelMove JSON 꼴로."""
    return None if plan is None else {"add": plan[0], "rm": plan[1]}


# 종류마다 사례의 칸과 board.py 를 부르는 법. Go 판(board_test.go 의 cardTable)과 같은 종류 · 같은 칸이다.
RUNNERS = {
    "directives": ({"name", "body", "bases", "want"}, lambda c: B.directives_of(body(c["body"]), c["bases"])),
    "decision": ({"name", "body", "want"},
                 lambda c: B.decision_of(body(c["body"]), B.directives_of(body(c["body"]))["choices"])),
    "chosen": ({"name", "judgments", "labels", "want"}, lambda c: B.chosen_of(c["judgments"], c["labels"])),
    "column": ({"name", "item", "claimed", "want"}, lambda c: B.column_of(c["item"], claimed(c))),
    "human_state": ({"name", "labels", "want"}, lambda c: B.owner_state_of(c["labels"])),
    "summary": ({"name", "body", "want"}, lambda c: B.summary_of(body(c["body"]))),
    "github_url": ({"remote", "want"}, lambda c: B.github_url(c["remote"])),
    "card": ({"name", "item", "claimed", "bases", "want"}, lambda c: B.card_of(c["item"], claimed(c), c["bases"])),
    "human_note_act": ({"name", "judgment", "want"}, lambda c: B.human_note_act(c["judgment"])),
    "move_labels": ({"name", "to", "want"}, lambda c: move_plan(B.move_labels(c["to"]))),
    "children_closed": ({"name", "state", "family", "want"}, lambda c: B.children_closed(c["state"], c["family"])),
}
# 글자 규칙 셋(Go 의 pytext.go 가 옮긴 것). 공백 · 줄 끝은 유니코드 전 범위를 표와 맞대고, 낱말 글자는 표본이다.
CHAR_KINDS = ("py_space", "py_line_break", "py_word")


def load_table():
    with open(TABLE, encoding="utf-8") as f:
        return json.load(f)


class CardTable(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.table = load_table()  # 못 읽으면 실패다(건너뛰지 않는다)

    def test_kinds_are_known_and_non_empty(self):
        self.assertEqual(set(self.table), {"about"} | set(RUNNERS) | set(CHAR_KINDS),
                         "표의 종류가 이 시험과 다르다 - 이 시험과 Go 시험을 함께 고쳐라")
        for kind in list(RUNNERS) + list(CHAR_KINDS):
            self.assertTrue(self.table[kind], "%s 사례가 0건이다 - 한 건도 안 잰 종류는 통과가 아니다" % kind)

    def test_board_py_matches_table(self):
        for kind, (fields, run) in RUNNERS.items():
            for case in self.table[kind]:
                with self.subTest(kind=kind, case=case.get("name") or case.get("remote")):
                    self.assertEqual(set(case), fields, "모르는 칸이나 빠진 칸")
                    self.assertEqual(plain(run(case)), case["want"])

    def test_python_text_rules(self):
        everything = [chr(c) for c in range(0x110000)]
        self.assertEqual([ord(ch) for ch in everything if ch.isspace()], self.table["py_space"])
        space = re.compile(r"\s")
        self.assertEqual([ord(ch) for ch in everything if space.fullmatch(ch)], self.table["py_space"])
        self.assertEqual([ord(ch) for ch in everything if len(("a" + ch + "b").splitlines()) == 2], self.table["py_line_break"])
        self.assertEqual("a\r\nb\r\n".splitlines(), ["a", "b"])  # CRLF 는 끊음 하나(Go 시험도 같은 꼴을 잰다)
        word = re.compile(r"\w")
        for case in self.table["py_word"]:
            with self.subTest(rune=hex(case["rune"])):
                self.assertEqual(set(case), {"rune", "want"})
                self.assertEqual(bool(word.fullmatch(chr(case["rune"]))), case["want"])


if __name__ == "__main__":
    unittest.main()
