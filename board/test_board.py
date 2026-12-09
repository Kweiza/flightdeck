"""board.py 의 순수 규칙 시험. 표준 라이브러리만: python3 -I -m unittest discover -s board -p 'test_*.py'

Go 시험(server/cmd/fd/board_py_test.go)이 이것을 돌리고 「OK」 줄을 단언한다.
"""
import atexit
import http.client
import io
import json
import importlib
import shutil
import stat
import os
import subprocess
import sys
import tempfile
import unittest
import unittest.mock
import urllib.parse

HERE = os.path.dirname(os.path.abspath(__file__))

# WAIT 는 「곧 끝난다」를 기다리는 자식 프로세스(bash · node)의 한 천장이다. 끝난 순간 돌아오므로 초록 시험의 시간은 안 늘고, 천장은 못
# 끝난 시험이 지는 데만 걸린다. 몇십 초를 자리마다 박으면 같은 맥에서 시험이 겹친 부하(파이썬 · 셸 기동이 수 초씩 밀린다)에서 늦음을 실패로
# 읽는다. 「얼마 안에」가 계약인 자리는 그 노브를 줄여 재고 이 천장을 쓰지 않는다(InstallReady 의 TRIES).
WAIT = 60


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

# 카드 본문 판정(규약 줄 · 결정 카드 · 고른 보기 · 열 · 사람 차례 묶음 · 요약 · 카드)은 표 하나
# (server/internal/board/testdata/cards.json)로 test_card_table.py 가 잰다 - 같은 표를 Go 판이 함께 잰다.


class PreviewBase(unittest.TestCase):
    def test_preview_base(self):
        raw = [{"name": "모두 미리보기", "url": "https://all/"}, {"name": "게임 미리보기", "url": "https://g/", "project": "game"},
               {"name": "콘솔", "url": "https://c/", "project": "game"}, {"name": "남 미리보기", "url": "https://o/", "project": "other"}]
        self.assertEqual(B.preview_base_of(raw, "game"), "https://g/")  # 프로젝트 것이 모두 것보다 먼저
        self.assertEqual(B.preview_base_of(raw, "x"), "https://all/")
        self.assertEqual(B.preview_base_of(raw[2:3], "game"), "")
        self.assertEqual(B.preview_base_of({"bad": 1}, "game"), "")


class Counts(unittest.TestCase):
    def test_done_counts_ledger_total_not_loaded(self):
        closed = {"items": [{"ID": "d%d" % i, "State": "done"} for i in range(3)], "count": 3, "total": 120}
        dash = {"open_items": [{"ID": "o1", "State": "open"}]}
        self.assertEqual(B.board_of("p", dash, closed)["counts"], {"owner": 0, "running": 0, "waiting": 1, "done": 120})
        del closed["total"]  # 옛 서버: 불러온 수
        self.assertEqual(B.board_of("p", dash, closed)["counts"]["done"], 3)
        for bad in ("120", True, -1):
            self.assertEqual(B.board_of("p", dash, dict(closed, total=bad))["counts"]["done"], 3)


class Claims(unittest.TestCase):
    def test_str_and_dict(self):
        dash = {"sessions": [
            {"view": {"Claims": ["a", {"ItemID": "b"}, {"ItemID": "c", "ReleasedAt": "2026-11-23T00:00:00Z"}]}},
            {"view": {"Claims": None}}, {}]}
        self.assertEqual(B.claimed_ids(dash), {"a", "b"})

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

    def test_secret_name_variants(self):
        for name in ("id_rsa.txt", "ID_RSA.TXT", "id-ed25519.md", "id.ecdsa.png", "id\u200b_rsa.txt", "prod.env.json", "cert.pem.txt",
                     "a.p12.png", "putty.ppk.txt", "netrc.txt", "kube_config.yaml", "service-account.json", "firebase-adminsdk-1.json"):
            self.assertIn("비밀", B.file_denied("/r/" + name), name)
        self.assertIn("숨김", B.file_denied("/r/.env.local.json"))
        for name in ("environment.md", "pemmican.png", "idea.md", "rsa-notes.md", "env.ts", "vite-env.d.ts", "P12-싱크.md", "live-p8.sh",
                     "make-your-first-card.md", "5sec-retry.log", "android-rsa.md", "internet-rc.md", "dotenv.txt"):  # 오탐이던 이름
            self.assertEqual(B.file_denied("/r/" + name), "", name)

    # fold 꼴(호환 분해 + 대소문자 접기 + 정준 분해) 사전 부검 표(fd 첨부 deny_py_test.go foldCases 와 같은 표): 눈에 같은 낱말로 접히는 꼴은
    # 비밀 꼴, 접으면 점으로 시작하는 꼴은 숨김, 접어도 낱말이 안 되거나 디스크에서 다른 이름인 꼴(한글, 합자, 터키어 İ · ı, 낱말 안 결합
    # 문자)은 통과다. 이름마다 NFC · NFD 꼴도 같은 판정이어야 한다(APFS 에서는 같은 파일).
    FOLD_CASES = (
        ("\u212aey.png", "비밀"),  # 켈빈 기호 K
        ("\uff4b\uff45\uff59.png", "비밀"),  # 전각 key
        ("\uff33\uff25\uff23\uff32\uff25\uff34.txt", "비밀"),  # 전각 대문자 SECRET
        ("cert.\uff50\uff45\uff4d.txt", "비밀"),  # 전각 토큰 pem
        ("\uff49\uff44\uff3f\uff52\uff53\uff41.txt", "비밀"),  # 전각 id＿rsa(여러 조각 낱말)
        ("pa\u00dfwd.txt", "비밀"),  # ß -> ss
        ("PA\u1e9eWORD.md", "비밀"),  # 대문자 ẞ -> ss
        ("\u017fecret.txt", "비밀"),  # 긴 s
        ("\U0001d424\U0001d41e\U0001d432.png", "비밀"),  # 수학 굵은 key
        ("\u24da\u24d4\u24e8.png", "비밀"),  # 동그라미 key
        ("se\ua7f2ret.txt", "비밀"),  # 유니코드 14 위 첨자 C(foldDrift)
        ("notes\U000107a5.md", "비밀"),  # foldDrift 글자는 낱말이 안 돼도 거절
        ("\uff53\u200b\uff45\uff43\uff52\uff45\uff54.txt", "비밀"),  # 전각 + 폭 없는 공백(fold 뒤 지운 꼴)
        ("x\u200b\uff49\uff44_rsa.txt", "비밀"),  # 폭 없는 공백이 앞 경계(fold 원래 꼴)
        ("key\u0301.png", "비밀"),  # keý 분해 꼴
        ("ke\u00fd.png", "비밀"),  # keý 합성 꼴(APFS 에서 같은 파일)
        ("\u212ae\u00fd.png", "비밀"),  # 켈빈 + 합성 ý
        ("KE\u00dd.png", "비밀"),  # 대문자 합성 Ý
        ("\u0130.env.json", "비밀"),  # 터키어 İ 뒤 토큰
        ("\u00b2id_rsa.txt", "비밀"),  # ² 앞 경계(fold 는 2 라 ASCII 꼴이 잡는다)
        ("\uff4b\u034f\uff45\uff59.png", "비밀"),  # 결합 문자소 이음 U+034F
        ("k\ufe0fey.png", "비밀"),  # 이체 선택자
        ("k\U000e0100ey.png", "비밀"),  # 보충 이체 선택자
        ("\uff53\uff45\uff43\uff52\uff45\uff54" + "\u0301" * 31 + ".txt", "비밀"),  # 결합 문자 31개(x/text 가 U+034F 를 끼운다)
        ("\uff4b\uff45\uff59\u0316\u0301.png", "비밀"),  # 결합 순서 아래 · 위
        ("\uff4b\uff45\uff59\u0301\u0316.png", "비밀"),  # 결합 순서 위 · 아래
        ("\uff0egnupg.png", "숨김"),  # 전각 점
        ("\u2024env.png", "숨김"),  # 한 점 이끌기표
        ("\u200b.git.png", "숨김"),  # 보이지 않는 글자 뒤 점
        ("\uff0eclaude/a.png", ""),  # 접으면 허용 숨김 조각
        ("\uc2a4\ud06c\ub9b0\uc0f7.png", ""),  # 한글
        ("pro\ufb01le.png", ""),  # 합자 ﬁ -> fi(낱말이 안 된다)
        ("stra\u00dfe.md", ""),  # ß -> ss(낱말이 안 된다)
        ("\u0130D_RSA.txt", ""),  # 터키어 İ -> i + U+0307(id 가 아니다)
        ("pr\u0131vate.png", ""),  # 점 없는 ı 는 접히지 않는다
        ("ke\u0301y.png", ""),  # 낱말 안 결합 문자(kéy)
        ("caf\u00e9.md", ""),  # 합성 é
        ("\u216b-notes.md", ""),  # 로마 숫자 Ⅻ -> xii
        ("\u2122-logo.png", ""),  # ™ -> tm
        ("\u2764\ufe0f.png", ""),  # 이모지 + 이체 선택자
        ("\uff53" + "\u0301" * 30 + "ecret.txt", ""),  # 결합 문자 30개가 낱말을 끊는다
        ("\uff53" + "\u0301" * 31 + "ecret.txt", ""),  # 결합 문자 31개가 낱말을 끊는다
        ("a\u0301\u0316uth.md", ""),  # 결합 순서 위 · 아래가 낱말을 끊는다
        ("a\u0316\u0301uth.md", ""),  # 결합 순서 아래 · 위가 낱말을 끊는다
    )

    def test_secret_name_fold(self):
        import unicodedata
        reason = {"비밀": "비밀 꼴 이름: ", "숨김": "숨김 경로 조각: "}
        for name, want in self.FOLD_CASES:
            for v in {name, unicodedata.normalize("NFC", name), unicodedata.normalize("NFD", name)}:
                self.assertEqual(B.file_denied("/r/" + v), reason[want] + v if want else "", ascii(v))

    def test_secret_name_invisible(self):
        # 보이지 않는 글자(Cf)를 지운 꼴에서 낱말 · 토큰 · 여러 조각 낱말을 잰다(U+0890 · U+1343F 는 3.9 의 unicodedata 가 Cf 로 모른다),
        # 원래 꼴도 잰다(x<U+200B>id_rsa 의 그 글자는 앞 경계). 사유 글은 원래 조각이다.
        for name in ("s\u200becret.txt", "k\u00adey.png", "to\u200dken.md", "pass\ufeffword.txt", "au\u2060th.json",
                     "cred\u0890ential.md", "se\U0001343Fcret.txt", "pri\U000E0020vate.png", "cert.pe\u200bm.txt", "id_r\u200bsa.txt",
                     "x\u200bid_rsa.txt"):
            self.assertEqual(B.file_denied("/r/" + name), "비밀 꼴 이름: " + name, name)
        for name in ("\u200bnotes.md", "emoji\u200d.png", "make-your\u00ad-first-card.md", "android\u200b-rsa.md", "env\u200b.ts"):
            self.assertEqual(B.file_denied("/r/" + name), "", name)

    def test_invisible_covers_cf(self):
        # 명시 목록이 이 파이썬의 unicodedata Cf 를 다 덮는다(새 유니코드가 Cf 를 더하면 빨갛다 - Go 목록과 함께 늘린다)
        import unicodedata
        cf = [c for c in range(0x110000) if unicodedata.category(chr(c)) == "Cf"]
        self.assertTrue(cf)
        self.assertEqual([("U+%04X" % c) for c in cf if B.strip_invisible(chr(c))], [], unicodedata.unidata_version)

    def test_overlapping_roots_check_each(self):
        keep = B.ROOT_PREFIXES
        B.ROOT_PREFIXES = ["/data/keyboard-shots", "/data"]
        try:
            self.assertIn("keyboard-shots", B.file_denied("/data/keyboard-shots/b.png"))  # 위 뿌리 기준 조각도 잰다
            self.assertEqual(B.file_denied("/data/x/b.png"), "")
        finally:
            B.ROOT_PREFIXES = keep

    def test_secret_head(self):
        self.assertTrue(B.secret_head(b"-----BEGIN OPENSSH PRIVATE KEY-----\n"))
        self.assertTrue(B.secret_head(b"PuTTY-User-Key-File-3: ssh-rsa\n"))
        self.assertTrue(B.secret_head("-----BEGIN RSA PRIVATE KEY-----".encode("utf-16")))  # UTF-16
        self.assertTrue(B.secret_head(b"a" * 500 + b"-----BEGIN PRIVATE KEY-----"))  # 512 경계 걸침
        self.assertFalse(B.secret_head(b"a" * 512 + b"-----BEGIN PRIVATE KEY-----"))  # 512 뒤 시작
        self.assertFalse(B.secret_head(b"-----BEGIN CERTIFICATE-----\n"))
        self.assertFalse(B.secret_head(b"AWS_SECRET_ACCESS_KEY=$X\n"))  # 이름만
        aws_longest = 'aws_secret_access_key"' + " " * 32 + "=" + " " * 32 + '"wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY'
        for enc in ("utf-16", "utf-16-le", "utf-16-be"):  # 원본 510 근처에서 시작한 UTF-16 가장 긴 표지(256 바이트)도 끝까지 읽는다
            self.assertTrue(B.secret_head(("a" * 254 + aws_longest).encode(enc)), enc)
            self.assertTrue(B.secret_head(("a" * 254 + "-----BEGIN OPENSSH PRIVATE KEY-----").encode(enc)), enc)
            self.assertFalse(B.secret_head(("a" * 600 + "-----BEGIN PRIVATE KEY-----").encode(enc)), enc)
        v = b"wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY"  # 40자 값 꼴(문서 예시 값)
        for head in (b'{"AWS_SECRET_ACCESS_KEY": "' + v + b'"}',  # JSON: 이름 뒤 닫는 따옴표
                     b'{\n  "aws_secret_access_key" : "' + v + b'"\n}',
                     b'{"Aws_Secret_Access_Key":"' + v + b'"}',  # 대소문자 섞임
                     b"default:\n  aws_secret_access_key: " + v + b"\n",  # YAML
                     b"aws_secret_access_key: '" + v + b"'\n",
                     b"export AWS_SECRET_ACCESS_KEY=" + v + b"\n",  # export
                     b'export aws_SECRET_access_KEY="' + v + b'"\n',
                     b'"aws_secret_access_key":\r\n' + b" " * 30 + b'"' + v + b'"',  # 줄바꿈을 낀 공백
                     b"`AWS_SECRET_ACCESS_KEY`: `" + v + b"`",  # 마크다운 백틱
                     b"a" * 511 + b'aws_secret_access_key"' + b" " * 32 + b"=" + b" " * 32 + b'"' + v,  # 가장 긴 꼴(128)이 511 에서
                     '{"AWS_SECRET_ACCESS_KEY": "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY"}'.encode("utf-16")):
            self.assertTrue(B.secret_head(head), head)
        for head in (b'{"AWS_SECRET_ACCESS_KEY": "<your secret access key>"}',  # 값 없는 설명 문서
                     "AWS_SECRET_ACCESS_KEY: 비밀 접근 키(값은 여기 적지 않는다)\n".encode(),
                     b'export AWS_SECRET_ACCESS_KEY="${AWS_SECRET}"\n',
                     b"| AWS_SECRET_ACCESS_KEY | 40 |\n",
                     b'{"aws_secret_access_key": "' + v[:39] + b'"}',  # 39자
                     b'aws_secret_access_key"' + b" " * 33 + b"= " + v):  # 공백 상한(32)을 넘는다
            self.assertFalse(B.secret_head(head), head)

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
                keyed = os.path.join(root, "notes.txt")  # 이름은 평범한데 내용이 개인 키
                with open(keyed, "wb") as f:
                    f.write(b"-----BEGIN RSA PRIVATE KEY-----\nMIIE\n")
                self.assertEqual(B.file_policy(keyed), (None, "비밀 꼴 내용"))
            finally:
                B.FILE_ROOTS, B.ROOT_PREFIXES = keep


class FileOpenRace(unittest.TestCase):
    """판정(realpath · 뿌리 · 이름)과 열기 사이 · 탐색 도중 · 연 뒤의 경합. 시험 훅 B.seam(자리, 값)이 그 창에서 경로를 바꿔치기한다(잠들기 없이
    결정적). 뿌리 base/p/root 안 sub/shot.txt 는 'inside', 뿌리 밖 base/out 의 같은 꼴 경로는 'LEAK'(비밀 꼴 머리가 아니라 내용 검사로는
    못 막는다)."""

    def setUp(self):
        self.base = os.path.realpath(tempfile.mkdtemp())
        self.addCleanup(shutil.rmtree, self.base)
        self.root, self.out = os.path.join(self.base, "p", "root"), os.path.join(self.base, "out")
        for d, body in ((self.root, b"inside"), (self.out, b"LEAK")):
            os.makedirs(os.path.join(d, "sub"))
            with open(os.path.join(d, "sub", "shot.txt"), "wb") as f:
                f.write(body)
        self.shot = os.path.join(self.root, "sub", "shot.txt")
        keep = B.FILE_ROOTS, B.ROOT_PREFIXES, B.seam
        self.addCleanup(self.restore, keep)
        B.FILE_ROOTS, B.ROOT_PREFIXES = B.roots_of(self.root)

    def restore(self, keep):
        B.FILE_ROOTS, B.ROOT_PREFIXES, B.seam = keep
        fd = B._ROOT_FDS.pop(self.root, None)
        if fd is not None:
            os.close(fd)

    def opened(self, path):
        real, f, why = B.file_open(path)
        if f:
            with f:
                return real, f.read(), why
        return real, None, why

    def racing(self, at, swap, path=None, want=None):
        """자리 at 에서 swap(값)을 한 번 부르고 file_open 결과를 낸다. 훅이 그 자리에서 정말 불렸는지(값)도 잰다."""
        seen = []

        def seam(where, value):
            if where == at and not seen:
                seen.append(value)
                swap(value)
        B.seam = seam
        try:
            got = self.opened(path or self.shot)
        finally:
            B.seam = None
        self.assertEqual(seen, [want or self.shot])
        return got

    def write(self, path, body):
        os.makedirs(os.path.dirname(path), exist_ok=True)
        with open(path, "wb") as f:
            f.write(body)

    def test_baseline_serves_inside(self):
        self.assertEqual(self.opened(self.shot), (self.shot, b"inside", ""))

    def test_middle_dir_swapped_to_symlink(self):
        """O_NOFOLLOW 는 끝 마디만 본다: 중간 디렉토리를 뿌리 밖으로 가는 기호 링크로 바꾸면 경로째 열기는 따라간다."""
        def swap(_):
            os.rename(os.path.join(self.root, "sub"), os.path.join(self.root, "sub.old"))
            os.symlink(os.path.join(self.out, "sub"), os.path.join(self.root, "sub"))
        self.assertEqual(self.racing("open", swap), (None, None, "기호 링크"))

    def test_root_swapped_to_symlink_before_first_use(self):
        def swap(_):
            os.rename(self.root, self.root + ".old")
            os.symlink(self.out, self.root)
        self.assertEqual(self.racing("open", swap), (None, None, "기호 링크"))

    def test_root_swapped_to_symlink_after_first_use(self):
        """뿌리 fd 를 쥔 뒤에는 처음 연 디렉토리로 내려간다 - 그 디렉토리는 이제 뿌리 경로에 없으니 연 핸들 경로 대조가 거절한다."""
        self.assertEqual(self.opened(self.shot)[2], "")

        def swap(_):
            os.rename(self.root, self.root + ".old")
            os.symlink(self.out, self.root)
        self.assertEqual(self.racing("open", swap), (None, None, "연 핸들 경로가 판정한 경로와 다름"))

    def test_root_ancestor_renamed_between_requests(self):
        """뿌리 위 조각을 이름 바꾸기로 갈아 끼우면(기호 링크가 아니라 진짜 디렉토리) 경로로 다시 연 뿌리는 바깥 디렉토리다 - 고정 뿌리 fd 로 막는다."""
        self.write(os.path.join(self.base, "q", "root", "sub", "shot.txt"), b"LEAK")
        self.assertEqual(self.opened(self.shot)[2], "")

        def swap(_):
            os.rename(os.path.join(self.base, "p"), os.path.join(self.base, "p.old"))
            os.rename(os.path.join(self.base, "q"), os.path.join(self.base, "p"))
        self.assertEqual(self.racing("open", swap), (None, None, "연 핸들 경로가 판정한 경로와 다름"))

    def test_root_deleted_and_recreated_is_taken_again(self):
        self.assertEqual(self.opened(self.shot)[2], "")
        shutil.rmtree(self.root)
        self.write(self.shot, b"again")
        self.assertEqual(self.opened(self.shot), (self.shot, b"again", ""))

    def test_last_part_swapped_to_symlink(self):
        def swap(_):
            os.rename(self.shot, self.shot + ".old")
            os.symlink(os.path.join(self.out, "sub", "shot.txt"), self.shot)
        self.assertEqual(self.racing("open", swap), (None, None, "기호 링크"))

    def test_middle_dir_swapped_to_file(self):
        def swap(_):
            os.rename(os.path.join(self.root, "sub"), os.path.join(self.root, "sub.old"))
            self.write(os.path.join(self.root, "sub"), b"x")
        self.assertEqual(self.racing("open", swap), (None, None, "파일이 없음"))

    def test_middle_part_must_be_a_directory(self):
        """중간 조각은 O_DIRECTORY 로만 연다 - 일반 파일을 중간 조각으로 열어 다음 조각까지 가지 않는다(탐색 훅이 안 불린다)."""
        self.write(os.path.join(self.root, "plain.txt"), b"x")
        walked = []
        B.seam = lambda at, v: walked.append(v) if at == "walk" else None
        self.assertEqual(self.opened(os.path.join(self.root, "plain.txt", "shot.txt")), (None, None, "파일이 없음"))
        self.assertEqual(walked, [])

    def test_middle_dir_moved_out_during_walk(self):
        """중간 디렉토리를 연 뒤 그것을 뿌리 밖으로 옮겨도 다음 openat 은 그 fd 로 이어진다 - 연 핸들의 실경로가 뿌리 밖이라 거절한다."""
        deep = os.path.join(self.root, "sub", "deep", "shot.txt")
        self.write(deep, b"inside")

        def swap(_):
            os.rename(os.path.join(self.root, "sub"), os.path.join(self.out, "moved"))
        self.assertEqual(self.racing("walk", swap, deep, "sub"), (None, None, "연 핸들 경로가 판정한 경로와 다름"))

    def test_link_count_is_read_after_open(self):
        def swap(_):
            os.link(self.shot, os.path.join(self.root, "twin.txt"))
        self.assertEqual(self.racing("opened", swap), (None, None, "하드 링크"))

    def test_hard_link_is_refused(self):
        """뿌리 밖 파일을 뿌리 안 이름으로 하드 링크하면 realpath 는 뿌리 안이다 - 링크 수(2)로 막는다(뿌리 안끼리의 하드 링크도)."""
        os.link(os.path.join(self.out, "sub", "shot.txt"), os.path.join(self.root, "hl.txt"))
        self.assertEqual(self.opened(os.path.join(self.root, "hl.txt")), (None, None, "하드 링크"))
        os.link(self.shot, os.path.join(self.root, "twin.txt"))
        self.assertEqual(self.opened(self.shot), (None, None, "하드 링크"))

    def test_moved_after_open_is_judged_by_file_identity(self):
        """연 뒤 연 파일을 뿌리 안 다른 이름으로 옮기고 판정한 이름 자리에 다른 파일을 놓으면(링크 수 1 그대로, 핸들 경로도 뿌리 안 통과 이름)
        판정한 경로는 이제 다른 파일이다 - 파일 동일성은 이름 규칙과 따로 (st_dev, st_ino) 로 잰다."""
        def swap(_):
            os.rename(self.shot, os.path.join(self.root, "sub", "moved.txt"))
            self.write(self.shot, b"other")
        self.assertEqual(self.racing("opened", swap), (None, None, "연 핸들 경로가 판정한 경로와 다름"))

    def test_hard_link_window_left_open(self):
        """남은 창(file_open 설명 「하드 링크」)을 고정한다: 연 뒤 · 링크 수를 재기 전에 밖의 이름을 지우면 링크 수는 1 이다. 그 뒤 판정은
        핸들의 지금 실경로(fd_path)에 달렸고, 그 값은 플랫폼 · vnode 이름 캐시에 따라 셋 중 하나다 - 뿌리 안 이름이면 창이 열려 뿌리 밖
        내용이 나가고(문서화된 한계, 이 순서에서만), 지운 밖의 이름이면 「연 핸들 경로가 판정한 경로와 다름」, 못 재면 「실경로를 못 잼」이다.
        셋을 fd_path 를 바꿔 끼워 하나씩 결정적으로 재고, 실제 플랫폼의 결과는 그 셋 가운데 하나인지만 잰다(Linux 는 /proc 이 늘 뿌리 안
        이름이라 창이 열린다). 창이 닫히거나 결과가 셋 밖이면 빨갛다 - 설명과 기대를 함께 고친다."""
        outside = os.path.join(self.out, "sub", "shot.txt")
        hl = os.path.join(self.root, "hl.txt")
        leaked, gone, lost = (hl, b"LEAK", ""), (None, None, "연 핸들 경로가 판정한 경로와 다름"), (None, None, "실경로를 못 잼")
        real_fd_path = B.fd_path

        def run(held=None, fake=False):
            os.link(outside, hl)

            def swap(_):
                os.remove(outside)

            def fd_path(fd):  # 뿌리 디렉토리 fd 는 그대로, 연 파일의 실경로만 바꿔 끼운다
                return held if fake and stat.S_ISREG(os.fstat(fd).st_mode) else real_fd_path(fd)
            try:
                with unittest.mock.patch.object(B, "fd_path", fd_path):
                    return self.racing("opened", swap, hl, hl)
            finally:
                os.link(hl, outside)
                os.remove(hl)
        self.assertEqual(run(hl, True), leaked)
        self.assertEqual(run(outside, True), gone)
        self.assertEqual(run(None, True), lost)
        got = run()
        self.assertIn(got, (leaked, gone, lost))
        if sys.platform.startswith("linux"):
            self.assertEqual(got, leaked)

    def test_directory_with_allowed_extension_does_not_leak_fd(self):
        shots = os.path.join(self.root, "shots.png")
        os.mkdir(shots)
        self.assertEqual(self.opened(self.shot)[2], "")  # 뿌리 fd 를 먼저 쥔다
        before, got = len(os.listdir("/dev/fd")), []
        for _ in range(20):
            try:
                got.append(self.opened(shots))
            except OSError as e:  # 예전 꼴: fdopen 이 디렉토리에서 터지고 fd 가 샌다 - 새는지를 먼저 잰다
                got.append(e)
        self.assertEqual(len(os.listdir("/dev/fd")) - before, 0)
        self.assertEqual(got, [(None, None, "파일이 없음")] * 20)

    def test_other_device_is_refused(self):
        """하위 마운트(뿌리와 다른 장치)로 내려가지 않는다 - 중간 디렉토리 · 끝 파일 둘 다. 마운트는 권한이 들어 fstat 의 장치만 바꿔 흉내 낸다."""
        real_fstat = os.fstat

        def faking(name):
            def fstat(fd):
                st = real_fstat(fd)
                if (B.fd_path(fd) or "").endswith(os.sep + name):
                    return os.stat_result((st[0], st[1], st[2] + 1) + tuple(st[3:]))
                return st
            return fstat
        for name in ("sub", "shot.txt"):
            with unittest.mock.patch.object(B.os, "fstat", faking(name)):
                self.assertEqual(self.opened(self.shot), (None, None, "하위 마운트"), name)

    def test_case_and_compat_alias_is_judged_by_the_name_on_disk(self):
        """APFS 는 대소문자 · 정규화를 무시해 U+212A(켈빈)로 적은 Key.txt 가 key.txt 를 연다. 공유 이름 규칙이 fold 꼴로 열기 전에 막고,
        그 규칙을 빠져나간 별칭이 있어도 연 핸들의 디스크 이름으로 다시 잰다(여기서는 앞 판정을 통과로 바꿔 뒤 판정만 잰다). 대소문자를
        가리는 파일 시스템(Linux)에서는 그런 파일이 없다."""
        self.write(os.path.join(self.root, "a", "key.txt"), b"plain")
        alias = os.path.join(self.root, "a", "\u212aey.txt")
        self.assertEqual(self.opened(alias), (None, None, "비밀 꼴 이름: \u212aey.txt"))
        with unittest.mock.patch.object(B, "file_denied", lambda path: ""):
            real, body, why = self.opened(alias)
        self.assertEqual((real, body), (None, None))
        self.assertIn(why, ("비밀 꼴 이름: key.txt", "파일이 없음"))
        if sys.platform == "darwin":
            self.assertEqual(why, "비밀 꼴 이름: key.txt")

    def test_compat_named_file_is_judged_folded(self):
        """디스크 이름 자체가 켈빈 꼴(\u212aey.txt)이면 공유 이름 규칙(fd 첨부와 한 벌)이 fold 꼴로 열기 전에 막는다."""
        named = os.path.join(self.root, "b", "\u212aey.txt")
        self.write(named, b"plain")
        self.assertEqual(B.file_denied(named), "비밀 꼴 이름: \u212aey.txt")
        self.assertEqual(self.opened(named), (None, None, "비밀 꼴 이름: \u212aey.txt"))

    @unittest.skipIf(os.geteuid() == 0, "root 는 디렉토리 권한을 안 탄다")
    def test_search_only_directory(self):
        """실행 권한만 있는 중간 디렉토리: Linux 는 O_PATH 로 내려가고, macOS 는 O_PATH 가 없어 「읽을 수 없음」이다."""
        xonly = os.path.join(self.root, "xonly")
        self.write(os.path.join(xonly, "shot.txt"), b"x-only")
        os.chmod(xonly, 0o100)
        self.addCleanup(os.chmod, xonly, 0o700)
        want = (os.path.join(xonly, "shot.txt"), b"x-only", "") if hasattr(os, "O_PATH") else (None, None, "읽을 수 없음")
        self.assertEqual(self.opened(os.path.join(xonly, "shot.txt")), want)

    def test_static_middle_symlink_out_of_root(self):
        """뿌리 밖으로 가는 중간 링크는 realpath 판정이 막는다. 이름 규칙이 먼저 걸리지 않게(macOS 실경로의 /private) 이름 판정의 뿌리
        접두에 base 를 더해, 사유가 정확히 「허용 뿌리 밖」인지 잰다."""
        B.ROOT_PREFIXES = sorted(set(B.ROOT_PREFIXES) | {self.base}, key=len, reverse=True)
        os.symlink(os.path.join(self.out, "sub"), os.path.join(self.root, "away"))
        self.assertEqual(self.opened(os.path.join(self.root, "away", "shot.txt")), (None, None, "허용 뿌리(%s) 밖" % self.root))

    def test_symlinks_inside_root_still_serve_the_real_path(self):
        """뿌리 안에서 뿌리 안을 가리키는 기호 링크(끝 마디 · 중간)와 링크로 적은 뿌리(macOS 의 /tmp → /private/tmp 꼴)는 그대로 된다 -
        realpath 로 푼 실제 경로를 내려가므로."""
        os.symlink("sub/shot.txt", os.path.join(self.root, "alias.txt"))
        os.symlink("sub", os.path.join(self.root, "sublink"))
        for path in (os.path.join(self.root, "alias.txt"), os.path.join(self.root, "sublink", "shot.txt")):
            self.assertEqual(self.opened(path), (self.shot, b"inside", ""), path)
        alias_root = os.path.join(self.base, "rootlink")
        os.symlink(self.root, alias_root)
        B.FILE_ROOTS, B.ROOT_PREFIXES = B.roots_of(alias_root)
        self.assertEqual(self.opened(os.path.join(alias_root, "sub", "shot.txt")), (self.shot, b"inside", ""))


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


class CutResp(Resp):
    """상태 줄 뒤 본문을 읽다가 끊기는 응답(IncompleteRead)."""

    def read(self, *a):
        raise http.client.IncompleteRead(b'{"action": "cho', 40)


class Opener:
    """fd 로 나가는 연결 자리(FD_OPENER)에 끼우는 가짜. open 이 make() 의 값을 돌려주거나 그 예외를 던진다."""

    def __init__(self, make):
        self.make = make

    def open(self, req, timeout=None):
        out = self.make()
        if isinstance(out, BaseException):
            raise out
        return out


class FdCallCut(unittest.TestCase):
    """결과 모름: 상태 줄을 받은 뒤 본문이 끊기거나(IncompleteRead) 깨지면 fd_response_cut, 응답 머리에서 끊기면(BadStatusLine 등
    http.client 의 예외) fd_unreachable 이다 - 어느 쪽도 처리 안 된 예외로 보드 요청을 죽이지 않고, act_server 가 act_unknown 으로 접는다."""

    def call(self, make):
        keep = B.fd_config, B.FD_OPENER
        B.fd_config, B.FD_OPENER = (lambda: ("http://127.0.0.1:1", "t")), Opener(make)
        try:
            return B.fd_call("POST", "/api/v1/items/c1/act", {"action": "done"})
        finally:
            B.fd_config, B.FD_OPENER = keep

    def test_cut_and_broken_bodies(self):
        for name, make, want in [("본문 끊김", lambda: CutResp(b""), "fd_response_cut"),
                                 ("깨진 JSON", lambda: Resp(b'{"action": '), "fd_response_cut"),
                                 ("머리 끊김", lambda: http.client.BadStatusLine("x"), "fd_unreachable"),
                                 ("연결 끊김", lambda: http.client.RemoteDisconnected("x"), "fd_unreachable")]:
            with self.subTest(name=name):
                code, body = self.call(make)
                self.assertEqual((code, body["error"]["code"]), (502, want))
                self.assertEqual(B.fd_error_of(code, body), want)
                self.assertIn(want, B.FD_RESULT_UNKNOWN)
        code, body = self.call(lambda: Resp(b'{"action": "done"}'))
        self.assertEqual((code, body), (200, {"action": "done"}))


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
                   B.fd_post("/api/v1/judgments", {"title": "t"}), B.drop_inbox("s1", "/tmp/x.sock", "2026-11-24T00:00:00.500000Z")]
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
    # TRIES 는 덩이가 /healthz 를 되묻는 횟수(install.sh 의 hztries, 운영 50)를 시험에서 줄인 값이다. 운영 수 그대로면 200 이 아닌 답
    # 하나에 대역 curl · 파이썬 판정이 50 번 떠서, 부하에서 파이썬 기동이 늘어지면 한 번의 덩이가 자식 기한을 넘겼다. 되묻기 계약(200 이
    # 올 때까지 정해진 수만큼)은 이 수로 잰다(self.calls).
    TRIES = 3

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
                      "\nport=7430 lport=7431 label=L here=/x hosts= owners=1 log=/dev/null hztries=%d\n" % self.TRIES + self.block + "\n")
            p = subprocess.run(["bash", "-c", script], env=env, capture_output=True, text=True, timeout=WAIT)
            with open(env["CALLS"]) as f:
                self.calls = int(f.read().strip() or 0)
        return p.returncode, p.stdout, p.stderr

    def test_install_asks_fifty_times_outside_the_judged_block(self):
        """되묻기 횟수는 판정 덩이 밖(설치 머리)에서 정한다 - 덩이 안에 두면 시험이 줄인 수를 덩이가 덮어 운영 수로 돈다. 운영 수는 50 번
        (0.2초 간격, 보드가 뜨기를 약 10초 기다린다)이다."""
        with open(os.path.join(HERE, "install.sh")) as f:
            src = f.read()
        self.assertIn("\nhztries=50\n", src)
        self.assertLess(src.index("\nhztries=50\n"), src.index(self.START))
        self.assertNotIn("hztries=", self.block)
        self.assertIn('seq 1 "$hztries"', self.block)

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
        self.assertEqual(self.calls, self.TRIES, "연결 실패를 hztries 번 되묻고 판정해야 한다")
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
            self.assertEqual(self.calls, self.TRIES, (fd_error, "200 이 아닌 답을 hztries 번 되묻고 판정해야 한다"))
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
            p = subprocess.run(["bash", os.path.join(HERE, "install.sh"), "--check"], env=env, capture_output=True, text=True, timeout=WAIT)
            self.assertEqual(p.returncode, 0, p.stderr)
            self.assertTrue(p.stdout.strip().startswith("BOARD_READY "), p.stdout)
            self.assertFalse(os.path.exists(calls), open(calls).read() if os.path.exists(calls) else "")
            self.assertFalse(os.path.exists(os.path.join(d, "Library", "LaunchAgents")), "plist 를 썼다")
            self.assertFalse(os.path.exists(os.path.join(d, ".config")), "접근 설정을 썼다")
            env["FAKE_HZ"] = json.dumps({"ok": True, "fd": True, "fd_principal": "device", "fd_auth_mode": "accounts"})
            p = subprocess.run(["bash", os.path.join(HERE, "install.sh"), "--check"], env=env, capture_output=True, text=True, timeout=WAIT)
            self.assertEqual(p.returncode, 1, p.stdout)
            self.assertIn("꼬리표 규약 human", p.stderr)


class Access(unittest.TestCase):
    def deny(self, path, method="GET", local=False, auth=AUTH, **h):
        return B.access_denied({k.replace("_", "-"): v for k, v in h.items()}, path, method, local, auth)

    def test_public_port_always_needs_owner(self):
        self.assertIn("신원", self.deny("/", Host=TS))
        self.assertIn("신원", self.deny("/", Host="127.0.0.1:7430"))  # Host 를 루프백으로 위조해도
        self.assertIn("신원", self.deny("/api/board", Host="127.0.0.1:7430", Sec_Fetch_Site="same-origin"))
        self.assertIn("소유자", self.deny("/", Host=TS, Tailscale_User_Login="other@example.com"))
        self.assertEqual(self.deny("/", Host=TS, Tailscale_User_Login="Owner@Example.com"), "")
        # / 밖은 이 보드의 페이지에서 온 요청만(Sec-Fetch-Site). 쿠키는 더 쓰지 않는다 - 옛 쿠키를 들고 와도 머리가 없으면 거절.
        self.assertIn("Sec-Fetch-Site", self.deny("/api/board", Host=TS, Tailscale_User_Login=OWNER))
        self.assertIn("Sec-Fetch-Site", self.deny("/api/board", Host=TS, Tailscale_User_Login=OWNER, Cookie="fdboard=" + SECRET))
        for site in ("same-site", "cross-site", "Same-Site"):  # 같은 호스트 다른 포트(미리보기)는 same-site 다
            self.assertIn("페이지에서 온 요청이 아님", self.deny("/file", Host=TS, Tailscale_User_Login=OWNER, Sec_Fetch_Site=site))
            self.assertIn("페이지에서 온 요청이 아님", self.deny("/api/note", "POST", Host=TS, Tailscale_User_Login=OWNER, Sec_Fetch_Site=site))
        self.assertEqual(self.deny("/api/board", Host=TS, Tailscale_User_Login=OWNER, Sec_Fetch_Site="same-origin"), "")
        self.assertEqual(self.deny("/api/note", "POST", Host=TS, Tailscale_User_Login=OWNER, Sec_Fetch_Site="same-origin"), "")
        # 주소 줄에 친 것(none)은 읽기만.
        self.assertEqual(self.deny("/file", Host=TS, Tailscale_User_Login=OWNER, Sec_Fetch_Site="none"), "")
        self.assertEqual(self.deny("/file", "HEAD", Host=TS, Tailscale_User_Login=OWNER, Sec_Fetch_Site="none"), "")
        self.assertIn("페이지에서 온 요청이 아님", self.deny("/api/note", "POST", Host=TS, Tailscale_User_Login=OWNER, Sec_Fetch_Site="none"))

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

    def test_file_is_served_from_the_judged_handle(self):
        """머리를 잰 뒤 경로를 바꿔치기해도(키 파일로) 판정한 그 핸들의 바이트가 나간다 - 본문 · Range · tail 모두. 키 파일을 바로 부르면 403."""
        with tempfile.TemporaryDirectory() as root:
            shot, key = os.path.join(root, "shot.txt"), os.path.join(root, "k.txt")
            keep = B.FILE_ROOTS, B.ROOT_PREFIXES, B.file_open
            B.FILE_ROOTS, B.ROOT_PREFIXES = B.roots_of(root)
            real_open = B.file_open

            def swapping(raw):
                got = real_open(raw)
                with open(key, "wb") as f:
                    f.write(b"-----BEGIN RSA PRIVATE KEY-----\nSECRET\n")
                os.replace(key, shot)  # 판정 뒤 같은 경로를 키 파일로
                return got

            owner = {"Tailscale_User_Login": OWNER, "Sec_Fetch_Site": "same-origin"}
            try:
                for q, extra, want in (("", {}, b"line1\nline2\n"), ("", {"Range": "bytes=0-4"}, b"line1"), ("&tail=1", {}, b"line2\n")):
                    with open(shot, "wb") as f:
                        f.write(b"line1\nline2\n")
                    B.file_open = swapping
                    r = self.call(self.pub, "/file?path=" + urllib.parse.quote(shot) + q, **owner, **extra)
                    B.file_open = real_open
                    self.assertEqual(r.data, want, (q, extra))
                r = self.call(self.pub, "/file?path=" + urllib.parse.quote(shot), **owner)  # 지금 그 경로는 키 파일이다
                self.assertEqual((r.status, self.refusal(r)), (403, "비밀 꼴 내용"))
            finally:
                B.FILE_ROOTS, B.ROOT_PREFIXES, B.file_open = keep

    def test_public_spoofed_loopback_host_gets_403_and_no_cookie(self):
        r = self.call(self.pub, "/")
        self.assertEqual(r.status, 403)
        self.assertIsNone(r.getheader("Set-Cookie"))

    def test_public_owner_gets_no_secret_cookie_and_the_old_one_is_dropped(self):
        """/ 는 쿠키를 굽지 않는다 - 쿠키는 포트를 가리지 않아 같은 호스트의 다른 포트 서버가 받는다. 옛 판이 구운 fdboard(Path=/)는
        보이는 대로 지운다(Max-Age=0, 같은 Path)."""
        r = self.call(self.pub, "/", Tailscale_User_Login=OWNER, Cookie="fdboard=" + SECRET)
        self.assertEqual(r.status, 200)
        self.assertEqual(r.getheaders().count(("Set-Cookie", B.LEGACY_COOKIE_DROP)), 1)
        self.assertEqual(B.LEGACY_COOKIE_DROP, "fdboard=; Max-Age=0; Path=/; HttpOnly; SameSite=Strict")
        self.assertNotIn(SECRET, " ".join(v for _, v in r.getheaders()))

    def test_public_file_and_api_need_the_boards_own_page(self):
        me = {"Tailscale_User_Login": OWNER}
        self.assertEqual(self.call(self.pub, "/file?path=/x.png", **me).status, 403)
        self.assertEqual(self.call(self.pub, "/api/config", **me).status, 403)
        self.assertEqual(self.call(self.pub, "/api/config", Cookie="fdboard=" + SECRET, **me).status, 403)  # 옛 쿠키는 더 안 통한다
        self.assertEqual(self.call(self.pub, "/api/config", Sec_Fetch_Site="same-site", **me).status, 403)
        self.assertEqual(self.call(self.pub, "/api/config", Sec_Fetch_Site="same-origin", **me).status, 200)
        self.assertEqual(self.call(self.pub, "/", Host="evil.example:7430", **me).status, 421)

    def test_second_login_is_refused_even_with_a_valid_cookie(self):
        """운영 절차 「둘째 사람 확인」 의 시험판. 같은 허용 파일(owner_logins)로 소유자 + 이 보드 페이지(Sec-Fetch-Site)는 통하고,
        둘째 로그인은 **이 보드 페이지에서 와도** 모든 경로에서 403 이다 - 페이지 밖이라 난 403(소유자 + 머리 없음)과 까닭으로 가른다."""
        with tempfile.TemporaryDirectory() as root:
            shot = os.path.join(root, "shot.png")
            with open(shot, "wb") as f:
                f.write(b"png")
            keep = B.FILE_ROOTS, B.ROOT_PREFIXES
            B.FILE_ROOTS, B.ROOT_PREFIXES = B.roots_of(root)
            try:
                file_path = "/file?path=" + urllib.parse.quote(shot)
                owner = {"Tailscale_User_Login": OWNER, "Sec_Fetch_Site": "same-origin"}
                self.assertEqual(self.call(self.pub, "/", **owner).status, 200)
                r = self.call(self.pub, file_path, **owner)
                self.assertEqual((r.status, r.data), (200, b"png"))
                no_cookie = self.call(self.pub, file_path, Tailscale_User_Login=OWNER)
                self.assertEqual(no_cookie.status, 403)
                self.assertIn("Sec-Fetch-Site", self.refusal(no_cookie))  # 페이지 밖이라 난 403 의 까닭
                second = {"Tailscale_User_Login": SECOND, "Sec_Fetch_Site": "same-origin"}
                for path in ("/", "/healthz", file_path, "/api/config"):
                    for h in (second, {"Tailscale_User_Login": SECOND}):  # 이 보드 페이지에서 와도 · 머리 없이도
                        r = self.call(self.pub, path, **h)
                        self.assertEqual(r.status, 403, (path, h))
                        self.assertIn("소유자", self.refusal(r), (path, h))
                        self.assertNotIn("Sec-Fetch-Site", self.refusal(r), (path, h))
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
        me = {"Tailscale_User_Login": OWNER}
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



class FakeFd:
    """사람 동작 길(README 「사람 동작」)의 가짜 fd. health 는 /healthz 의 답, act 는 POST …/act 의 답이다. 보드가 보낸 요청을
    전부 적는다(sent) - 「옛 요청 0」 을 개수로 잰다."""

    ITEM = {"item": {"ID": "c1", "State": "open", "Labels": ["status:human"], "Body": "선택: A | B"}}

    def __init__(self, health, act=(200, {"action": "choose", "unchanged": False})):
        self.health, self.act, self.sent = health, act, []

    def get(self, path, **q):
        self.sent.append(("GET", path))
        return self.health if path == "/healthz" else (200, self.ITEM)

    def post(self, path, body):
        self.sent.append(("POST", path, body))
        if path.endswith("/act"):
            return self.act() if callable(self.act) else self.act
        return 200, {"ok": True}

    def posts(self):
        return [s[1] for s in self.sent if s[0] == "POST"]


class HumanActRoute(unittest.TestCase):
    """섞인 판: 정상 옛 /healthz(human_act 칸 없음)일 때만 옛 두 요청 길, 새 서버면 /act 한 요청, 그 밖(형식 오류 · health 실패 ·
    /act 거절 · 5xx · 결과 모름)은 옛 요청 0."""

    NEW = (200, {"ok": True, "human_act": True})
    OLD = (200, {"ok": True})
    SEEN = {"expected_rev": 3, "expected_column": "owner", "expected_turn": 7, "expected_human_state": "todo"}

    def setUp(self):
        self.keep = B.fd_get, B.fd_post

    def tearDown(self):
        B.fd_get, B.fd_post = self.keep

    def run_with(self, fd, path, req):
        B.fd_get, B.fd_post = fd.get, fd.post
        return B.perform(path, "p", req, tell=False)

    def test_route_table(self):
        cases = [
            (self.NEW, "act"),
            ((200, {"ok": False, "human_act": True}), ""),  # 새 서버가 스스로 아프다고 답했다 - 200 이어도 쓰기 0
            ((200, {"human_act": True}), ""),  # ok 칸이 없다
            (self.OLD, "legacy"),
            ((200, {"ok": True, "auth_mode": "accounts"}), "legacy"),
            ((200, {"ok": False}), ""),  # 아픈 옛 서버: 옛 두 요청을 걸지 않는다
            ((200, {}), ""),
            ((200, {"ok": "true"}), ""),
            ((200, {"ok": True, "human_act": False}), ""),
            ((200, {"ok": True, "human_act": "true"}), ""),
            ((200, {"ok": True, "human_act": 1}), ""),
            ((200, {"ok": True, "human_act": None}), ""),
            ((200, []), ""),
            ((200, "ok"), ""),
            ((503, {"ok": True, "human_act": True}), ""),
            ((503, {"ok": True}), ""),
            ((502, {"error": {"code": "fd_unreachable", "message": "x"}}), ""),
            ((404, {"error": {"code": "not_found"}}), ""),
        ]
        for (code, body), want in cases:
            with self.subTest(code=code, body=body):
                self.assertEqual(B.act_route(code, body), want)

    def test_new_server_sends_one_act_with_the_seen_marks(self):
        for path, req, action in [("/api/choose", dict(self.SEEN, id="c1", choice="A"), "choose"),
                                  ("/api/done", dict(self.SEEN, id="c1"), "done"),
                                  ("/api/move", {"id": "c1", "to": "running", "expected_rev": 3, "expected_column": "owner"}, "move"),
                                  ("/api/note", {"id": "c1", "text": "좋아"}, "note")]:
            with self.subTest(path=path):
                fd = FakeFd(self.NEW, (200, {"action": action, "unchanged": False}))
                code, body = self.run_with(fd, path, req)
                self.assertEqual(code, 200)
                self.assertEqual([s[:2] for s in fd.sent], [("GET", "/healthz"), ("POST", "/api/v1/items/c1/act")])
                want = {"project": "p", "action": action}
                want.update({k: v for k, v in req.items() if k != "id"})
                self.assertEqual(fd.sent[1][2], want)  # 화면이 본 표지 그대로 - 보드가 읽어 채우지 않는다

    def test_new_server_card_id_is_one_path_segment(self):
        fd = FakeFd(self.NEW)
        self.run_with(fd, "/api/note", {"id": "a/b c", "text": "x"})
        self.assertEqual(fd.posts(), ["/api/v1/items/a%2Fb%20c/act"])

    def test_old_server_takes_the_frozen_two_request_path(self):
        fd = FakeFd(self.OLD)
        code, _ = self.run_with(fd, "/api/choose", dict(self.SEEN, id="c1", choice="A"))
        self.assertEqual(code, 200)
        self.assertEqual(fd.posts(), ["/api/v1/judgments", "/api/v1/items/c1/label"])
        self.assertNotIn("/api/v1/items/c1/act", fd.posts())

    def test_unknown_capability_sends_nothing(self):
        for health in [(200, {}), (200, {"ok": True, "human_act": "yes"}), (200, {"ok": False}), (503, {"ok": False}),
                       (502, {"error": {"code": "fd_unreachable", "message": "x"}}), (200, "x")]:
            for path, req in [("/api/choose", dict(self.SEEN, id="c1", choice="A")), ("/api/note", {"id": "c1", "text": "x"}),
                              ("/api/move", {"id": "c1", "to": "running"}), ("/api/done", dict(self.SEEN, id="c1"))]:
                with self.subTest(health=health, path=path):
                    fd = FakeFd(health)
                    code, body = self.run_with(fd, path, req)
                    self.assertEqual((code, body["error"]["code"]), (502, "fd_health"))
                    self.assertEqual(fd.sent, [("GET", "/healthz")])  # 항목 GET 도 옛 POST 도 0

    def test_act_refusals_pass_through_and_send_no_old_request(self):
        current = {"rev": 4, "column": "owner", "human_state": "back", "turn": 9, "acted": True, "chosen": "B"}
        for act in [(409, {"error": {"code": "already_chosen", "message": "먼저 골랐다", "current": current}}),
                    (409, {"error": {"code": "done_by_coordinator", "message": "x"}}),
                    (403, {"error": {"code": "human_act_forbidden", "message": "x"}}),
                    (404, {"error": {"code": "not_found", "message": "x"}}),
                    (400, {"error": {"code": "expected_missing", "message": "x"}}),
                    (500, {"error": {"code": "internal", "message": "x"}}),
                    (503, {"error": {"code": "http_503", "message": "x"}})]:
            with self.subTest(act=act):
                fd = FakeFd(self.NEW, act)
                code, body = self.run_with(fd, "/api/choose", dict(self.SEEN, id="c1", choice="A"))
                self.assertEqual((code, body), act)  # 상태 · 코드 · current 를 그대로
                self.assertEqual(fd.posts(), ["/api/v1/items/c1/act"])

    def test_unknown_result_asks_to_reread_and_does_not_retry(self):
        for cut in ("fd_unreachable", "fd_response_cut"):
            with self.subTest(cut=cut):
                fd = FakeFd(self.NEW, (502, {"error": {"code": cut, "message": "timed out"}}))
                code, body = self.run_with(fd, "/api/done", dict(self.SEEN, id="c1"))
                self.assertEqual((code, body["error"]["code"], body["error"]["reread"]), (502, "act_unknown", True))
                self.assertEqual(fd.posts(), ["/api/v1/items/c1/act"])
        # 보내기 전에 막힌 갈래(설정 · 전송 거절)는 결과를 아는 실패다 - 그대로 낸다.
        fd = FakeFd(self.NEW, (502, {"error": {"code": "fd_transport_refused", "message": "x"}}))
        code, body = self.run_with(fd, "/api/done", dict(self.SEEN, id="c1"))
        self.assertEqual((code, body["error"]["code"]), (502, "fd_transport_refused"))

    def test_tell_only_saved_changes(self):
        told = []
        keep = B.tell_sessions
        B.tell_sessions = lambda project, path, req, body: told.append(path) or body
        try:
            for act, want in [((200, {"action": "move", "unchanged": False}), ["/api/move"]),
                              ((409, {"error": {"code": "rev_mismatch", "message": "x"}}), [])]:
                told.clear()
                fd = FakeFd(self.NEW, act)
                B.fd_get, B.fd_post = fd.get, fd.post
                B.perform("/api/move", "p", {"id": "c1", "to": "running", "expected_rev": 1, "expected_column": "owner"}, tell=True)
                self.assertEqual(told, want)
        finally:
            B.tell_sessions = keep
        # 바뀐 것이 없는 옮기기(unchanged)는 tell_sessions 가 거른다(알림 · 감시 0)
        self.assertEqual(B.tell_sessions("p", "/api/move", {"id": "c1"}, {"unchanged": True}), {"unchanged": True})


class Marks(unittest.TestCase):
    """목록 카드의 표지(open_marks · 선점 카드의 GET view)와 상세 카드(view)."""

    def test_mark_of_view(self):
        for view, want in [({"rev": 0, "column": "waiting"}, {"rev": 0, "column": "waiting"}),
                           ({"rev": 7, "column": "owner", "turn": 9, "acted": True}, {"rev": 7, "column": "owner"}),
                           ({"rev": True, "column": "owner"}, None), ({"rev": "7", "column": "owner"}, None),
                           ({"rev": 7, "column": ""}, None), ({"rev": 7}, None), (None, None), ([], None)]:
            with self.subTest(view=view):
                self.assertEqual(B.mark_of_view(view), want)

    def test_board_cards_show_the_mark_column(self):
        dash = {"open_items": [{"ID": "a", "State": "open", "Labels": []}, {"ID": "b", "State": "open", "Labels": []}],
                "open_marks": {"a": {"rev": 2, "column": "running"}}}
        cards = {c["id"]: c for c in B.board_of("p", dash, {"items": []})["cards"]}
        self.assertEqual((cards["a"]["mark"], cards["a"]["column"]), ({"rev": 2, "column": "running"}, "running"))
        self.assertEqual((cards["b"]["mark"], cards["b"]["column"]), (None, "waiting"))  # 옛 서버: 표지 없음, 보드가 잰 열

    def test_claimed_card_mark_comes_from_its_own_view(self):
        keep = B.fd_get
        B.fd_get = lambda path, **q: (200, {"item": {"ID": "c", "State": "open", "Labels": []},
                                            "view": {"rev": 5, "column": "running", "turn": 0, "acted": False, "human_state": "",
                                                     "chosen": ""}})
        try:
            dash = {"open_items": [], "open_marks": {}, "sessions": [{"view": {"Claims": ["c"]}}]}
            B.add_claimed_items(dash, "p")
        finally:
            B.fd_get = keep
        self.assertEqual(dash["open_marks"], {"c": {"rev": 5, "column": "running"}})

    def test_item_card_reads_the_view(self):
        item = {"ID": "d", "State": "open", "Labels": ["status:human-done"],
                "Body": "### 질문\n무엇?\n### 보기: A\n가\n### 보기: B\n나\n선택: A | B"}
        notes = [{"ID": "j1", "At": "2026-01-01T00:00:00Z", "Title": "[fdboard] 소유자 선택: A", "Body": "소유자 선택: A",
                  "SessionID": ""}]
        old = B.item_card({"item": item, "judgments": notes})
        self.assertEqual((old["mark"], old["decision"]["chosen"]), (None, "A"))  # 옛 서버: 보드가 판단에서 읽는다
        view = {"rev": 1, "column": "owner", "human_state": "back", "turn": 4, "acted": True, "chosen": "B"}
        new = B.item_card({"item": item, "judgments": notes, "view": view})
        self.assertEqual((new["mark"], new["column"], new["decision"]["chosen"]), ({"rev": 1, "column": "owner"}, "owner", "B"))


class ChildrenClosed(unittest.TestCase):
    """열린 부모의 「닫을 차례」 칩: open_families(목록) · 선점 카드의 family(같은 응답) · 상세의 family."""

    def test_rule(self):
        for state, fam, want in [("open", {"open": 0, "total": 2}, True), ("claimed", {"open": 0, "total": 1}, True),
                                 ("open", {"open": 1, "total": 2}, False),  # 열린 자식이 남았다
                                 ("open", {"open": 0, "total": 0}, False),  # 자식을 뗀 0/0 은 차례가 아니다
                                 ("done", {"open": 0, "total": 2}, False), ("dropped", {"open": 0, "total": 2}, False),
                                 ("open", None, False), ("open", {"total": 2}, False),  # 셈 없음 · 반쪽 = 옛 서버, 다 닫힘이 아니다
                                 ("open", {"open": False, "total": 2}, False), ("open", {"open": "0", "total": 2}, False)]:
            with self.subTest(state=state, fam=fam):
                self.assertEqual(B.children_closed(state, fam), want)

    def test_board_cards_carry_the_chip(self):
        dash = {"open_items": [{"ID": "p", "State": "open", "Labels": []}, {"ID": "q", "State": "open", "Labels": []},
                               {"ID": "r", "State": "open", "Labels": []}],
                "open_families": {"p": {"open": 0, "total": 3}, "q": {"open": 1, "total": 3}}}
        closed = {"items": [{"ID": "d", "State": "done", "Labels": []}]}
        cards = {c["id"]: c for c in B.board_of("x", dash, closed)["cards"]}
        self.assertEqual((cards["p"]["children"], cards["p"]["children_closed"]), ({"open": 0, "total": 3}, True))
        self.assertEqual((cards["q"]["children"], cards["q"]["children_closed"]), ({"open": 1, "total": 3}, False))
        self.assertEqual((cards["r"]["children"], cards["r"]["children_closed"]), (None, False))
        self.assertEqual((cards["d"]["children"], cards["d"]["children_closed"]), (None, False))
        old = {c["id"]: c for c in B.board_of("x", {"open_items": dash["open_items"]}, closed)["cards"]}  # 옛 서버: 칸 없음
        self.assertFalse(any(c["children_closed"] for c in old.values()))

    def test_claimed_parent_family_comes_from_its_own_response(self):
        keep = B.fd_get
        B.fd_get = lambda path, **q: (200, {"item": {"ID": "c", "State": "claimed", "Labels": []},
                                            "family": {"open": 0, "total": 2, "truncated": False}})
        try:
            dash = {"open_items": [], "sessions": [{"view": {"Claims": ["c"]}}]}
            B.add_claimed_items(dash, "x")
        finally:
            B.fd_get = keep
        cards = {c["id"]: c for c in B.board_of("x", dash, {"items": []})["cards"]}
        self.assertTrue(cards["c"]["children_closed"])
        self.assertTrue(B.item_card({"item": {"ID": "c", "State": "open", "Labels": []},
                                     "family": {"open": 0, "total": 2}})["children_closed"])


NODE = shutil.which("node")


def js_piece(src, head):
    """src(index.html)에서 head 로 시작하는 선언 하나를 괄호를 맞춰 떼어 낸다: 함수 선언은 본문의 닫는 } 까지, 그 밖(const · let · 식 문장)은
    깊이 0 의 ; 까지. 따옴표 · 템플릿 글 · 줄 주석 안의 괄호는 세지 않는다(떼는 조각에 정규식 글자는 없다)."""
    if src.count(head) != 1:
        raise AssertionError("index.html 에 %r 가 %d 번 있다(한 번이어야 뗀다)" % (head, src.count(head)))
    i = j = src.index(head)
    fn, depth = "function " in head, 0
    while j < len(src):
        ch = src[j]
        if ch in "\"'`":
            j += 1
            while src[j] != ch:
                j += 2 if src[j] == "\\" else 1
        elif src.startswith("//", j):
            j = src.index("\n", j)
        elif ch in "([{":
            depth += 1
        elif ch in ")]}":
            depth -= 1
            if fn and ch == "}" and depth == 0:
                return src[i:j + 1]
        elif ch == ";" and depth == 0 and not fn:
            return src[i:j + 1]
        j += 1
    raise AssertionError("%r 의 끝을 못 찾았다" % head)


# 상세 판 장면의 가짜 전역: openDetail 이 쓰는 것만. getJSON · decisionBlock 은 장면이 푸는 약속을 돌려준다. 화면을 바꾼 일은
# t.log 에 차례대로 남는다(["title", 글] · ["body", 그린 것의 JSON]).
DETAIL_HARNESS = r"""
const defer = () => { let res, rej; const p = new Promise((a, b) => { res = a; rej = b; }); return { p, res, rej }; };
const flush = () => new Promise((r) => setImmediate(r));
function stage() {
  const t = { log: [], pend: [], decs: [], dec: [] };
  const node = (tag, cls, text) => ({ tag, cls: cls || "", text: text == null ? "" : String(text), kids: [], append(...k) { this.kids.push(...k); } });
  const els = {
    "#panel": { hidden: true },
    "#p-title": { set textContent(v) { t.log.push(["title", String(v)]); } },
    "#p-body": { scrollTop: 0, replaceChildren(...k) { t.log.push(["body", JSON.stringify(k)]); } },
  };
  t.open = build({
    state: { open: null, project: "P", cards: [] }, $: (s) => els[s], el: node,
    getJSON: () => { const d = defer(); t.pend.push(d); return d.p; },
    decisionBlock: (dc, it) => { const d = defer(); t.dec.push(it.ID); t.decs.push(d); return d.p; },
    ownerBlock: () => [], statusMenu: () => null, mediaSections: () => [], commentForm: () => node("div", "comment"),
    section: (name, ...kids) => ({ section: name, kids }), fmt: () => "", COL_NAME: {}, MARK: "[fdboard]",
    document: { querySelectorAll: () => [] }, CSS: { escape: (s) => s },
  });
  t.node = node;
  t.answer = (id, tag, decision) => ({ item: { ID: id, Title: "제목-" + tag, Body: "본문-" + tag, State: "open", Labels: [] },
    card: decision ? { decision: { question: "질문-" + tag, options: [] } } : {}, view: null, judgments: [], revisions: [] });
  t.last = (kind) => (t.log.filter((x) => x[0] === kind).pop() || [kind, ""])[1];
  return t;
}
const scenes = {
  // A 의 결정 카드를 그리는(마크다운을 기다리는) 사이 B 를 연다. A 가 끝나도 화면은 B 의 것이고, B 를 풀면 B 가 그린다.
  async late_success() {
    const t = stage();
    const a = t.open("A");
    t.pend[0].res(t.answer("A", "A", true)); await flush();
    const b = t.open("B"), mark = t.log.length;
    t.decs[0].res(t.node("div", "decision", "결정-A")); await flush();
    const afterA = t.log.slice(mark);
    t.pend[1].res(t.answer("B", "B", true)); await flush();
    t.decs[1].res(t.node("div", "decision", "결정-B")); await flush();
    await Promise.all([a, b]);
    return { after_a: afterA, last_title: t.last("title"), last_body: t.last("body") };
  },
  // A 를 읽는 사이 B 를 열고 B 를 다 그린 뒤 A 의 읽기가 실패한다. A 의 「못 읽음」이 B 화면에 붙지 않는다.
  async late_failure() {
    const t = stage();
    const a = t.open("A"), b = t.open("B");
    t.pend[1].res(t.answer("B", "B", false)); await flush();
    const mark = t.log.length;
    t.pend[0].rej(new Error("실패-A")); await flush();
    await Promise.all([a, b]);
    return { after_fail: t.log.slice(mark), last_body: t.last("body") };
  },
  // 같은 카드를 두 번 연다(동작 뒤 다시 읽기와 겹침). 둘째 답이 먼저 오고 첫 답이 늦게 와도 첫 답이 둘째를 덮지 않는다.
  async same_card() {
    const t = stage();
    const one = t.open("A"), two = t.open("A");
    t.pend[1].res(t.answer("A", "A2", false)); await flush();
    const mark = t.log.length, drawn = t.last("body");
    t.pend[0].res(t.answer("A", "A1", false)); await flush();
    await Promise.all([one, two]);
    return { drawn, after_old: t.log.slice(mark) };
  },
  // A 를 읽는 사이 B 를 열었다. 늦게 온 A 의 답으로는 그리기(결정 카드 마크다운)를 시작하지 않는다.
  async stale_start() {
    const t = stage();
    const a = t.open("A"), b = t.open("B");
    t.pend[0].res(t.answer("A", "A", true)); await flush();
    const dec = t.dec.slice();
    t.decs.forEach((d) => d.res(t.node("div", "decision", "결정-A")));  // 시작했다면 끝내 준다(장면이 멈추지 않게)
    t.pend[1].res(t.answer("B", "B", false)); await flush();
    await Promise.all([a, b]);
    return { dec, last_body: t.last("body") };
  },
};
scenes[process.argv[2]]().then((r) => console.log(JSON.stringify(r)), (e) => { console.error((e && e.stack) || e); process.exit(1); });
"""


# 끌어 놓기 장면의 가짜 전역: cardEl · 열의 drop 듣개가 쓰는 것만. 「진행 중」 열 하나에 놓고, moveTo · popup 부름을 남긴다.
# 놓은 창의 목록에는 같은 id 카드가 다른 표지(rev 9 · waiting)로 있다 - 판정이 이것을 다시 찾으면 답이 달라진다.
DRAG_HARNESS = r"""
const state = { project: "A", open: null, dragging: false,
  cards: [{ id: "x1", project: "A", mark: { rev: 9, column: "waiting" }, column: "waiting" }] };
const node = (tag, cls, text) => ({ tag, cls, text, kids: [], dataset: {}, on: {}, append(...k) { this.kids.push(...k); },
  setAttribute() {}, addEventListener(t, f) { this.on[t] = f; } });
const sec = { dataset: { col: "running" }, on: {}, addEventListener(t, f) { this.on[t] = f; }, classList: { add() {}, remove() {} } };
const calls = [];
const { DRAG_TYPE, cardEl, dropOf } = build({ state, el: node, quickActions: () => null, fmt: () => "", base: (p) => p,
  fileURL: (p) => p, openDetail: () => {}, document: { querySelectorAll: () => [sec] },
  popup: (text) => { calls.push(["popup", text]); }, moveTo: (...a) => { calls.push(["moveTo", ...a]); } });
const safe = (raw, project) => { try { return dropOf(raw, project); } catch (e) { return { error: String(e) }; } };
const dt = { data: {}, effectAllowed: "", setData(t, v) { this.data[t] = String(v); } };
cardEl({ id: "x1", project: "A", mark: { rev: 3, column: "owner" }, column: "owner", title: "카드" }).on.dragstart({ dataTransfer: dt });
const raw = dt.data[DRAG_TYPE];
// 놓기: data 를 실은 끌기를 project 창의 「진행 중」 열에 놓고 그때 부른 것을 돌려준다
const drop = (data, project) => {
  state.project = project; calls.length = 0;
  sec.on.drop({ preventDefault() {}, dataTransfer: { getData: (t) => data[t] || "" } });
  return calls.slice();
};
console.log(JSON.stringify({ type: DRAG_TYPE, data: dt.data, effect: dt.effectAllowed, dragging: state.dragging,
  same: safe(raw, "A"), other: safe(raw, "B"), table: JSON.parse(process.argv[2]).map((r) => safe(r, "A")),
  drop_same: drop(dt.data, "A"), drop_other: drop(dt.data, "B"), drop_plain: drop({ "text/plain": "x1" }, "A"),
  drop_here: drop({ [DRAG_TYPE]: JSON.stringify({ project: "A", id: "x1", mark: null, column: "running" }) }, "A") }));
"""


class BoardScript(unittest.TestCase):
    """index.html 스크립트의 조각(함수 · 상수)을 소스에서 떼어, 쓰는 전역만 가짜로 주고 node 로 돌린다 - 화면 전체를 띄우지 않는다.
    끌어 놓기 묶음(cardEl 의 dragstart · dropOf · 열의 drop 듣개), 상세 판의 늦은 답(openDetail), 동작 답의 2xx 판정(post)."""

    BUNDLE = "application/x-fdboard-card"

    @classmethod
    def setUpClass(cls):
        if not NODE:
            raise unittest.SkipTest("node 가 없다: 보드 화면 스크립트 조각을 node 로 돌려 재는 시험이라 건너뛴다")
        with open(os.path.join(HERE, "index.html"), encoding="utf-8") as f:
            cls.html = f.read()

    def build(self, names, heads, returns):
        """names 를 env 에서 꺼내 쓰는 build(env) 안에 heads 조각을 넣고 returns 를 돌려주는 JS 글."""
        return ("function build(env) {\n  const { %s } = env;\n%s\n  return %s;\n}\n"
                % (", ".join(names), "\n".join(js_piece(self.html, h) for h in heads), returns))

    def node(self, code, *args):
        """code 를 임시 파일로 써 node 로 돌리고(천장 WAIT) 마지막 줄의 JSON 을 돌려준다."""
        with tempfile.TemporaryDirectory() as d:
            path = os.path.join(d, "piece.js")
            with open(path, "w", encoding="utf-8") as f:
                f.write(code)
            p = subprocess.run([NODE, path] + list(args), cwd=d, capture_output=True, encoding="utf-8", timeout=WAIT)
        self.assertEqual(p.returncode, 0, "node 가 실패했다:\n" + p.stderr)
        self.assertTrue(p.stdout.strip(), "node 가 답 없이 끝났다(장면의 약속이 풀리지 않음)")
        return json.loads(p.stdout.strip().splitlines()[-1])

    # ---- 끌어 놓기 ----

    def drag(self, table=()):
        code = (self.build(["state", "el", "quickActions", "fmt", "base", "fileURL", "openDetail", "document", "popup", "moveTo"],
                           ["const DRAG_TYPE =", "function putDrag(", "function dropOf(", "function cardEl(",
                            'document.querySelectorAll(".column").forEach('],
                           "{ DRAG_TYPE, cardEl, dropOf }") + DRAG_HARNESS)
        return self.node(code, json.dumps(list(table)))

    def test_drag_start_puts_one_bundle(self):
        r = self.drag()
        self.assertEqual(r["type"], self.BUNDLE)
        # 묶음 하나만 싣는다 - text/plain id 는 옛 판 화면이 자기 목록에서 같은 id 를 찾아 다른 프로젝트 카드를 옮긴다
        self.assertEqual(sorted(r["data"]), [self.BUNDLE])
        self.assertEqual(json.loads(r["data"][self.BUNDLE]),
                         {"project": "A", "id": "x1", "mark": {"rev": 3, "column": "owner"}, "column": "owner"})
        self.assertEqual((r["effect"], r["dragging"]), ("move", True))

    def test_drop_reads_only_the_bundle(self):
        r = self.drag()
        # 같은 프로젝트: 끌기 시작 때의 표지 · 열 그대로(놓은 창 목록의 rev 9 · waiting 이 아니라)
        self.assertEqual(r["same"], {"id": "x1", "mark": {"rev": 3, "column": "owner"}, "column": "owner", "project": "A"})
        # 다른 프로젝트 창에 놓았다: 거절(까닭 하나, 옮길 id 는 내지 않는다)
        self.assertEqual(sorted(r["other"]), ["refuse"])
        self.assertTrue(r["other"]["refuse"])

    def test_drop_handler_sends_only_the_bundle(self):
        r = self.drag()
        # 같은 프로젝트 창: 묶음의 id · 표지 · 프로젝트로 옮긴다
        self.assertEqual(r["drop_same"], [["moveTo", "x1", "running", {"rev": 3, "column": "owner"}, "A"]])
        # 다른 프로젝트 창: 까닭만 알리고 요청 0
        self.assertEqual([c[0] for c in r["drop_other"]], ["popup"])
        # 묶음 없는 끌기(옛 판 화면의 text/plain id 등) · 이미 그 열인 카드: 아무것도 안 한다
        self.assertEqual((r["drop_plain"], r["drop_here"]), ([], []))

    def test_drop_table(self):
        bundle = {"project": "A", "id": "x1", "mark": None, "column": "waiting"}
        table = [(json.dumps(bundle), {"id": "x1", "mark": None, "column": "waiting", "project": "A"}),
                 (json.dumps({k: v for k, v in bundle.items() if k != "mark"}), {"id": "x1", "mark": None, "column": "waiting", "project": "A"})]
        broken = ["", "{", "x1", '"x1"', "3", "null", "[]", "{}", json.dumps([bundle]),
                  json.dumps(dict(bundle, id="")), json.dumps(dict(bundle, id=7)),
                  json.dumps({k: v for k, v in bundle.items() if k != "id"}),
                  json.dumps({k: v for k, v in bundle.items() if k != "project"}),
                  json.dumps({k: v for k, v in bundle.items() if k != "column"})]
        table += [(raw, None) for raw in broken]  # 보드 카드가 아니거나 깨진 묶음: 아무것도 안 한다
        got = self.drag([raw for raw, _ in table])["table"]
        for (raw, want), g in zip(table, got):
            with self.subTest(raw=raw):
                self.assertEqual(g, want)

    # ---- 상세 판 ----

    def detail(self, scene):
        code = (self.build(["state", "$", "el", "getJSON", "decisionBlock", "ownerBlock", "statusMenu", "mediaSections", "section",
                            "commentForm", "fmt", "COL_NAME", "MARK", "document", "CSS"],
                           ["let detailSeq =", "async function openDetail("], "openDetail") + DETAIL_HARNESS)
        return self.node(code, scene)

    def test_detail_late_success_does_not_draw(self):
        r = self.detail("late_success")
        self.assertEqual(r["after_a"], [], "A 의 결정 카드를 그리는 사이 B 를 열었는데 A 가 제목 · 본문을 바꿨다")
        self.assertEqual(r["last_title"], "제목-B")
        self.assertIn("본문-B", r["last_body"])
        self.assertIn("결정-B", r["last_body"])

    def test_detail_late_failure_does_not_draw(self):
        r = self.detail("late_failure")
        self.assertEqual(r["after_fail"], [], "B 를 그린 뒤 A 의 읽기 실패가 B 화면을 바꿨다")
        self.assertIn("본문-B", r["last_body"])

    def test_detail_same_card_older_answer_loses(self):
        r = self.detail("same_card")
        self.assertIn("본문-A2", r["drawn"])
        self.assertEqual(r["after_old"], [], "같은 카드의 첫 요청 답이 늦게 와서 둘째 답을 덮었다")

    def test_detail_stale_answer_does_not_start(self):
        r = self.detail("stale_start")
        self.assertEqual(r["dec"], [], "B 를 연 뒤 온 A 의 답으로 결정 카드를 그리기 시작했다")
        self.assertIn("본문-B", r["last_body"])

    # ---- 세션 알림 상태 줄 ----

    def test_told_line_separates_written_none_failed_unknown_untried(self):
        """상태 줄(README 「세션에 알림」): 소켓에 씀 · 받을 세션 없음 · 시도 실패 · 미확인 · 미시도를 가르고, 서브 프로젝트 이름은 꼴
        검사를 지난 것만 싣는다. 모르는 결과 · 꼴이 이상한 응답은 아무 글도 짓지 않는다(지어내지 않는다)."""
        cases = [
            ({"result": "written", "sent": 1, "rung": 2, "subproject": "board", "climbed": 0}, "알림: ② 서브 프로젝트 board 1곳 소켓에 씀(받았는지는 모름)"),
            ({"result": "written", "sent": 2, "rung": 5, "climbed": 1}, "알림: ⑤ 프로젝트 전체로 올림, 2곳 소켓에 씀(받았는지는 모름)"),
            ({"result": "written", "sent": 1, "rung": 2, "subproject": "<b>x</b>", "climbed": 0}, "알림: ② 서브 프로젝트 1곳 소켓에 씀(받았는지는 모름)"),
            ({"result": "written", "sent": 1, "rung": 0, "climbed": 0}, "알림: 예전 규칙(프로젝트 전부) 1곳 소켓에 씀(받았는지는 모름)"),
            ({"result": "written", "sent": 1, "rung": 9, "climbed": 2}, "알림: 1곳 소켓에 씀(받았는지는 모름)"),
            ({"result": "written", "sent": 1, "rung": 1, "climbed": 0, "untried": 3, "untried_why": "cap"},
             "알림: ① 카드 1곳 소켓에 씀(받았는지는 모름) · 미시도 3곳(16곳 상한)"),
            ({"result": "unknown", "unknown": 1, "rung": 1, "climbed": 0}, "알림: ① 카드 1곳 전송 여부 미확인(다시 안 보냄)"),
            ({"result": "failed", "failed": [{}, {}], "untried": 1, "untried_why": "deadline"}, "알림: 시도한 2곳 모두 연결 안 됨 · 미시도 1곳(시간 예산 넘음)"),
            ({"result": "untried", "untried": 2, "untried_why": "zzz"}, "알림: 한 곳도 못 붙어 봄 · 미시도 2곳(사유 모름)"),
            ({"result": "none"}, "알림: 받을 세션 없음"),
            ({"result": "unread"}, "알림: 받는 곳을 못 읽음"),
            ({"result": "constructor"}, ""), ({"result": "rm -rf"}, ""), ({}, ""), (None, ""), ("written", ""),
            ({"ok": True, "sent": 1, "failed": []}, ""),  # 옛 보드 서버의 notify(result 없음): 지어내지 않는다
            ({"result": "bad_card_id", "why": "bad_card_id"}, "알림: 카드 id 꼴이 어긋나 안 보냄"),
        ]
        warned = [  # 같은 칸에서 쓴 곳과 미확인 곳이 함께: 두 수를 다 싣고 경고 꼴
            ({"result": "written", "sent": 1, "unknown": 1, "rung": 1, "climbed": 0},
             "알림: ① 카드 1곳 소켓에 씀(받았는지는 모름), 1곳 전송 여부 미확인(다시 안 보냄)"),
            ({"result": "written", "sent": 2, "unknown": 3, "rung": 5, "climbed": 1, "untried": 1, "untried_why": "deadline"},
             "알림: ⑤ 프로젝트 전체로 올림, 2곳 소켓에 씀(받았는지는 모름), 3곳 전송 여부 미확인(다시 안 보냄) · 미시도 1곳(시간 예산 넘음)"),
        ]
        code = (self.build([], ["const RUNG_LABEL =", "const UNTRIED_WHY =", "function toldLine("], "toldLine") +
                "const toldLine = build({});\nconsole.log(JSON.stringify(%s.map((c) => toldLine(c[0]))));\n"
                % json.dumps(cases + warned))
        got = self.node(code)
        for (n, want), g in zip(cases, got):
            with self.subTest(n=n):
                self.assertEqual(g, {"text": want, "warn": False})
        for (n, want), g in zip(warned, got[len(cases):]):
            with self.subTest(n=n):
                self.assertEqual(g, {"text": want, "warn": True})

    def test_told_status_marks_partial_unknown_as_warning(self):
        """상태 줄은 쓴 곳 · 미확인 곳이 함께일 때 경고 꼴(setStatus 의 err)로 보인다. 그 밖의 알림 결과는 보통 꼴이다."""
        code = (self.build(["setStatus", "popup"], ["const RUNG_LABEL =", "const UNTRIED_WHY =", "function toldLine(",
                                                     "function toldStatus("], "toldStatus") +
                "const out = [];\n"
                "const toldStatus = build({ setStatus: (t, e) => out.push([t, !!e]), popup: () => {} });\n"
                "toldStatus({ notify: { result: 'written', sent: 1, unknown: 1, rung: 1, climbed: 0 } }, '저장함');\n"
                "toldStatus({ notify: { result: 'written', sent: 1, unknown: 0, rung: 1, climbed: 0 } }, '저장함');\n"
                "console.log(JSON.stringify(out));\n")
        got = self.node(code)
        self.assertEqual(got, [["저장함 · 알림: ① 카드 1곳 소켓에 씀(받았는지는 모름), 1곳 전송 여부 미확인(다시 안 보냄)", True],
                               ["저장함 · 알림: ① 카드 1곳 소켓에 씀(받았는지는 모름)", False]])

    # ---- 동작 답 ----

    def test_post_2xx_needs_a_json_object(self):
        cases = [("array", 200, "[]"), ("number", 200, "3"), ("text", 200, '"x"'), ("null", 200, "null"), ("broken", 200, "{"),
                 ("empty", 204, ""), ("object", 200, "{}"), ("fields", 200, '{"ok": true}')]
        code = (self.build(["state", "fetch"], ["const unknownResult =", "async function post("], "post") +
                "(async () => {\n  const out = {};\n"
                "  for (const [name, status, text] of %s) {\n" % json.dumps(cases) +
                "    const post = build({ state: { project: 'P' },\n"
                "      fetch: async () => ({ ok: status >= 200 && status < 300, status, json: async () => JSON.parse(text) }) });\n"
                "    try { out[name] = { value: await post('/api/act', { id: 'x' }) }; }\n"
                "    catch (e) { out[name] = { code: e.code || '', reread: !!e.reread }; }\n"
                "  }\n  console.log(JSON.stringify(out));\n"
                "})().catch((e) => { console.error((e && e.stack) || e); process.exit(1); });\n")
        r = self.node(code)
        for name in ("array", "number", "text", "null", "broken", "empty"):
            with self.subTest(name=name):  # 2xx 여도 JSON 객체가 아니면 결과를 모른다: 다시 읽는다
                self.assertEqual(r[name], {"code": "act_unknown", "reread": True})
        self.assertEqual(r["object"], {"value": {}})
        self.assertEqual(r["fields"], {"value": {"ok": True}})


if __name__ == "__main__":
    unittest.main()
