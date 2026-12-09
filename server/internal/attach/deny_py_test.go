package attach

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"unicode"

	"github.com/kweiza/flightdeck/internal/board"
	"golang.org/x/text/unicode/norm"
)

// TestDeniedMatchesBoardPy 는 거절 규칙이 board/board.py 의 file_denied 와 **한 벌**인지 같은 말뭉치로 맞댄다(파이썬이 없으면 실패 -
// 건너뛰면 두 판이 조용히 갈린다). 말뭉치는 숨김 · 비밀 낱말 · 대소문자 · 확장자 없음 · 이중 확장자 · 앞 점 · 뿌리 위 낱말 · 중간 마디 링크
// 꼴(적힌 경로와 실경로가 다른 두 꼴 - 둘 다 재는 쪽은 부르는 자리다)이다.
func TestDeniedMatchesBoardPy(t *testing.T) {
	py, err := exec.LookPath("python3")
	if err != nil {
		t.Fatal("python3 가 없다 - 거절 규칙 대조를 못 한다")
	}
	prefixes := SortPrefixes([]string{"/private/tmp/claude-1000", "/tmp/claude-1000", "/data/keyboard-shots", "/data"}) // /data 는 겹친 위 뿌리
	corpus := []string{
		"/tmp/claude-1000/slug/cc/a.png", "/tmp/claude-1000/slug/cc/.hidden/a.png", "/tmp/claude-1000/.claude/a.png",
		"/tmp/claude-1000/x/.playwright-mcp/s.png", "/tmp/claude-1000/x/API_Key.png", "/tmp/claude-1000/x/my.Token.md",
		"/tmp/claude-1000/x/cert.PEM", "/tmp/claude-1000/x/a.pem.png", "/tmp/claude-1000/x/noext", "/tmp/claude-1000/x/.png",
		"/tmp/claude-1000/x/..png", "/tmp/claude-1000/x/a.tar.gz", "/tmp/claude-1000/x/a.PNG", "/tmp/claude-1000/x/a.Mp4",
		"/data/keyboard-shots/a.png", "/data/keyboard-shots/sub/auth/a.png", "/elsewhere/keyboard/a.png",
		"/private/tmp/claude-1000/x/passwd.txt", "/private/tmp/claude-1000/x/credentials.json", "/tmp/claude-1000/x/y/z.webm",
		"/tmp/claude-1000/link-mid/../.env/a.png", "/tmp/claude-1000/x/private.mov", "/tmp/claude-1000/x/스크린샷.png",
		"/tmp/claude-1000x/a.png", "/tmp/claude-1000/x/a.keystore", "/tmp/claude-1000/x/a.jsonl",
		// 넓힌 규칙: ssh 키 이름 꼴 변형 · .env 계열 · 키 확장자 낱말 · 자격 파일류, 그리고 비슷하지만 통과할 이름
		"/tmp/claude-1000/x/id_rsa.txt", "/tmp/claude-1000/x/ID_RSA.TXT", "/tmp/claude-1000/x/id-rsa.md", "/tmp/claude-1000/x/id.rsa.png",
		"/tmp/claude-1000/x/my_id_ed25519_work.txt", "/tmp/claude-1000/x/id_ecdsa.pub.txt", "/tmp/claude-1000/x/id_dsa.log",
		"/tmp/claude-1000/x/id\u200b_rsa.txt", "/tmp/claude-1000/x/\u0130d_rsa.txt", "/tmp/claude-1000/x/env.txt",
		"/tmp/claude-1000/x/prod.env.json", "/tmp/claude-1000/x/env_prod.yaml", "/tmp/claude-1000/x/dotenv.txt",
		"/tmp/claude-1000/env/a.png", "/tmp/claude-1000/x/environment.md", "/tmp/claude-1000/x/venv-notes.md",
		"/tmp/claude-1000/x/cert.pem.txt", "/tmp/claude-1000/x/a-PFX.png", "/tmp/claude-1000/x/k.p8.txt", "/tmp/claude-1000/x/putty.ppk.txt",
		"/tmp/claude-1000/x/vault.kdbx.json", "/tmp/claude-1000/x/netrc.txt", "/tmp/claude-1000/x/pgpass.txt", "/tmp/claude-1000/x/npmrc.txt",
		"/tmp/claude-1000/x/pypirc.toml", "/tmp/claude-1000/x/kubeconfig.yaml", "/tmp/claude-1000/x/service-account.json",
		"/tmp/claude-1000/x/firebase-adminsdk-x1.json", "/tmp/claude-1000/x/pemmican.png", "/tmp/claude-1000/x/idea.md",
		"/tmp/claude-1000/x/rsa-notes.md", "/tmp/claude-1000/x/p12x.png",
		// 오탐이던 이름(통과해야 한다) · 비ASCII 대소문자(ASCII 만 소문자) · 겹친 뿌리
		"/tmp/claude-1000/x/env.ts", "/tmp/claude-1000/x/vite-env.d.ts", "/tmp/claude-1000/x/P12-싱크.md", "/tmp/claude-1000/x/live-p8.sh",
		"/tmp/claude-1000/x/make-your-first-card.md", "/tmp/claude-1000/x/5sec-retry.log", "/tmp/claude-1000/x/android-rsa.md",
		"/tmp/claude-1000/x/internet-rc.md", "/tmp/claude-1000/x/\u0130D_RSA.txt", "/tmp/claude-1000/x/\u212Aey.png",
		"/tmp/claude-1000/x/a.G\u0130F", "/tmp/claude-1000/x/\u0130.env.json", "/data/keyboard-shots/b.png", "/data/x/b.png",
		// 보이지 않는 글자를 끼운 낱말 · 토큰 · 여러 조각 낱말(지운 꼴로 잰다), 앞 경계 노릇(원래 꼴로 잰다), 파이썬 3.9 가 Cf 로 모르는
		// 글자(U+0890 · U+1343F), 태그 글자, 그리고 지워도 낱말이 안 되는 이름
		"/tmp/claude-1000/x/s\u200becret.txt", "/tmp/claude-1000/x/k\u00adey.png", "/tmp/claude-1000/x/to\u200dken.md",
		"/tmp/claude-1000/x/pass\ufeffword.txt", "/tmp/claude-1000/x/au\u2060th.json", "/tmp/claude-1000/x/cred\u0890ential.md",
		"/tmp/claude-1000/x/se\U0001343Fcret.txt", "/tmp/claude-1000/x/pri\U000E0020vate.png", "/tmp/claude-1000/x/cert.pe\u200bm.txt",
		"/tmp/claude-1000/x/id_r\u200bsa.txt", "/tmp/claude-1000/x/x\u200bid_rsa.txt", "/tmp/claude-1000/s\u200becret/a.png",
		"/tmp/claude-1000/x/\u200bnotes.md", "/tmp/claude-1000/x/emoji\u200d.png", "/tmp/claude-1000/x/make-your\u00ad-first-card.md",
		"/tmp/claude-1000/x/android\u200b-rsa.md", "/tmp/claude-1000/x/env\u200b.ts",
	}
	for _, c := range foldCases {
		for _, v := range foldVariants(c.name) {
			corpus = append(corpus, "/tmp/claude-1000/x/"+v)
		}
	}
	in, _ := json.Marshal(map[string]any{"prefixes": prefixes, "paths": corpus})
	script := `
import json, sys
sys.path.insert(0, sys.argv[1])
import board
req = json.load(sys.stdin)
board.ROOT_PREFIXES = req["prefixes"]
print(json.dumps([board.file_denied(p) for p in req["paths"]], ensure_ascii=False))
`
	cmd := exec.Command(py, "-I", "-B", "-c", script, filepath.Join("..", "..", "..", "board"))
	cmd.Stdin = strings.NewReader(string(in))
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("board.py 를 못 돌렸다: %v", err)
	}
	var want []string
	if err := json.Unmarshal(out, &want); err != nil || len(want) != len(corpus) {
		t.Fatalf("파이썬 답을 못 읽었다(%v): %s", err, out)
	}
	for i, p := range corpus {
		if got := Denied(p, prefixes); got != want[i] {
			t.Errorf("%s: Go %q · board.py %q", p, got, want[i])
		}
	}
	// 표도 맞댄다(확장자 허용 목록 · 보이지 않는 글자 목록)
	tbl := exec.Command(py, "-I", "-B", "-c", `
import json, sys
sys.path.insert(0, sys.argv[1])
import board
print(json.dumps({"exts": sorted(list(board.TEXT_TYPES) + list(board.MEDIA_TYPES)), "invisible": board.INVISIBLE_RANGES}))
`, filepath.Join("..", "..", "..", "board"))
	raw, err := tbl.Output()
	if err != nil {
		t.Fatal(err)
	}
	var tables struct {
		Exts      []string
		Invisible [][2]rune
	}
	if err := json.Unmarshal(raw, &tables); err != nil {
		t.Fatalf("파이썬 표를 못 읽었다(%v): %s", err, raw)
	}
	if len(tables.Exts) != len(knownExt) {
		t.Fatalf("확장자 표 수가 다르다: Go %d · board.py %d", len(knownExt), len(tables.Exts))
	}
	for _, e := range tables.Exts {
		if !knownExt[e] {
			t.Fatalf("board.py 의 %s 가 Go 표에 없다", e)
		}
	}
	if !slices.Equal(tables.Invisible, invisibleRanges) {
		t.Fatalf("보이지 않는 글자 목록이 다르다: Go %X · board.py %X", invisibleRanges, tables.Invisible)
	}
}

// TestInvisibleCoversCf 는 보이지 않는 글자 목록이 이 Go 의 유니코드 Cf(서식) 범주를 다 덮는지 잰다 - Go 가 새 유니코드로 Cf 를 더하면
// 빨갛다(두 판의 목록을 함께 늘린다). 파이썬 쪽은 test_board.py 가 그 런타임의 unicodedata 로 같은 것을 잰다.
func TestInvisibleCoversCf(t *testing.T) {
	n := 0
	for r := rune(0); r <= unicode.MaxRune; r++ {
		if !unicode.Is(unicode.Cf, r) {
			continue
		}
		n++
		if stripInvisible(string(r)) != "" {
			t.Errorf("U+%04X 는 Cf 인데 목록에 없다(유니코드 %s)", r, unicode.Version)
		}
	}
	if n == 0 {
		t.Fatal("Cf 글자를 하나도 못 셌다")
	}
}

// TestDeniedTable 은 거절 규칙의 갈래마다 기대 판정을 손으로 박는다 - 대조 시험은 두 판이 **같이** 틀리면 못 잡는다. 줄마다 한 갈래(낱말 ·
// 여러 조각 낱말 · 토큰 · 숨김 · 통과 · ASCII 소문자 · 겹친 뿌리)만 걸리게 골랐다.
func TestDeniedTable(t *testing.T) {
	prefixes := SortPrefixes([]string{"/tmp/claude-1000"})
	cases := []struct{ path, want string }{
		{"/tmp/claude-1000/x/shot.png", ""},
		{"/tmp/claude-1000/x/id_rsa.txt", "비밀 꼴 이름: id_rsa.txt"},             // 확장자 덧붙임
		{"/tmp/claude-1000/x/ID_RSA.TXT", "비밀 꼴 이름: ID_RSA.TXT"},             // 대소문자
		{"/tmp/claude-1000/x/id-rsa.md", "비밀 꼴 이름: id-rsa.md"},               // 구분자 바꿈
		{"/tmp/claude-1000/x/id\u200b_rsa.txt", "비밀 꼴 이름: id\u200b_rsa.txt"}, // 보이지 않는 글자
		{"/tmp/claude-1000/x/id_ed25519_work.txt", "비밀 꼴 이름: id_ed25519_work.txt"},
		{"/tmp/claude-1000/x/id_ecdsa.png", "비밀 꼴 이름: id_ecdsa.png"},
		{"/tmp/claude-1000/x/id_dsa.png", "비밀 꼴 이름: id_dsa.png"},
		{"/tmp/claude-1000/x/service-account.json", "비밀 꼴 이름: service-account.json"},
		{"/tmp/claude-1000/x/firebase-adminsdk-1.json", "비밀 꼴 이름: firebase-adminsdk-1.json"},
		{"/tmp/claude-1000/x/kube_config.yaml", "비밀 꼴 이름: kube_config.yaml"},
		{"/tmp/claude-1000/x/netrc.txt", "비밀 꼴 이름: netrc.txt"},
		{"/tmp/claude-1000/x/pgpass.txt", "비밀 꼴 이름: pgpass.txt"},
		{"/tmp/claude-1000/x/npmrc.txt", "비밀 꼴 이름: npmrc.txt"},
		{"/tmp/claude-1000/x/pypirc.toml", "비밀 꼴 이름: pypirc.toml"},
		{"/tmp/claude-1000/x/api_token.png", "비밀 꼴 이름: api_token.png"}, // 옛 낱말
		{"/tmp/claude-1000/x/prod.env.json", "비밀 꼴 이름: prod.env.json"}, // 토큰 env(첫 조각 아님)
		{"/tmp/claude-1000/x/cert.pem.txt", "비밀 꼴 이름: cert.pem.txt"},   // 토큰 pem
		{"/tmp/claude-1000/x/a.p8.png", "비밀 꼴 이름: a.p8.png"},
		{"/tmp/claude-1000/x/a.p12.png", "비밀 꼴 이름: a.p12.png"},
		{"/tmp/claude-1000/x/a.pfx.png", "비밀 꼴 이름: a.pfx.png"},
		{"/tmp/claude-1000/x/a.jks.png", "비밀 꼴 이름: a.jks.png"},
		{"/tmp/claude-1000/x/a.keystore.png", "비밀 꼴 이름: a.keystore.png"},
		{"/tmp/claude-1000/x/a.ppk.txt", "비밀 꼴 이름: a.ppk.txt"},
		{"/tmp/claude-1000/x/a.kdbx.json", "비밀 꼴 이름: a.kdbx.json"},
		{"/tmp/claude-1000/x/a.dotenv.txt", "비밀 꼴 이름: a.dotenv.txt"},
		{"/tmp/claude-1000/x.pem/a.png", "비밀 꼴 이름: x.pem"}, // 디렉터리 조각도 본다
		{"/tmp/claude-1000/x/.env.txt", "숨김 경로 조각: .env.txt"},
		{"/tmp/claude-1000/x/.env.local.json", "숨김 경로 조각: .env.local.json"},
		// 통과 표(오탐이던 이름)
		{"/tmp/claude-1000/x/env.ts", ""},
		{"/tmp/claude-1000/x/vite-env.d.ts", ""},
		{"/tmp/claude-1000/x/P12-싱크.md", ""},
		{"/tmp/claude-1000/x/live-p8.sh", ""},
		{"/tmp/claude-1000/x/dotenv.txt", ""},
		{"/tmp/claude-1000/env/a.png", ""},
		{"/tmp/claude-1000/x/environment.md", ""},
		{"/tmp/claude-1000/x/pemmican.png", ""},
		{"/tmp/claude-1000/x/make-your-first-card.md", ""},
		{"/tmp/claude-1000/x/5sec-retry.log", ""},
		{"/tmp/claude-1000/x/android-rsa.md", ""},
		{"/tmp/claude-1000/x/internet-rc.md", ""},
		{"/tmp/claude-1000/x/idea.md", ""},
		// 확장자는 ASCII 만 소문자(비ASCII 대문자는 확장자가 되지 않는다), 비밀 꼴 이름은 fold 꼴로도 잰다(foldCases)
		{"/tmp/claude-1000/x/\u212Aey.png", "비밀 꼴 이름: \u212Aey.png"},
		{"/tmp/claude-1000/x/\u0130D_RSA.txt", ""},
		{"/tmp/claude-1000/x/a.G\u0130F", "보여 줄 수 있는 확장자가 아님: .g\u0130f"},
		// 보이지 않는 글자(Cf): 지운 꼴에서 낱말 · 토큰 · 여러 조각 낱말을 잰다, 사유 글은 원래 조각
		{"/tmp/claude-1000/x/s\u200becret.txt", "비밀 꼴 이름: s\u200becret.txt"},       // 폭 없는 공백
		{"/tmp/claude-1000/x/k\u00adey.png", "비밀 꼴 이름: k\u00adey.png"},             // 소프트 하이픈
		{"/tmp/claude-1000/x/to\u200dken.md", "비밀 꼴 이름: to\u200dken.md"},           // 폭 없는 이음
		{"/tmp/claude-1000/x/pass\ufeffword.txt", "비밀 꼴 이름: pass\ufeffword.txt"},   // BOM
		{"/tmp/claude-1000/x/au\u2060th.json", "비밀 꼴 이름: au\u2060th.json"},         // 낱말 이음
		{"/tmp/claude-1000/x/cred\u0890ential.md", "비밀 꼴 이름: cred\u0890ential.md"}, // 유니코드 14 Cf(파이썬 3.9 는 모른다)
		{"/tmp/claude-1000/x/se\U0001343Fcret.txt", "비밀 꼴 이름: se\U0001343Fcret.txt"},
		{"/tmp/claude-1000/x/pri\U000E0020vate.png", "비밀 꼴 이름: pri\U000E0020vate.png"}, // 태그 글자
		{"/tmp/claude-1000/x/cert.pe\u200bm.txt", "비밀 꼴 이름: cert.pe\u200bm.txt"},       // 토큰
		{"/tmp/claude-1000/x/id_r\u200bsa.txt", "비밀 꼴 이름: id_r\u200bsa.txt"},           // 여러 조각 낱말
		{"/tmp/claude-1000/x/x\u200bid_rsa.txt", "비밀 꼴 이름: x\u200bid_rsa.txt"},         // 원래 꼴: 그 글자가 앞 경계
		{"/tmp/claude-1000/s\u200becret/a.png", "비밀 꼴 이름: s\u200becret"},               // 디렉터리 조각
		{"/tmp/claude-1000/x/\u200bnotes.md", ""},                                      // 지워도 낱말이 안 된다
		{"/tmp/claude-1000/x/emoji\u200d.png", ""},
		{"/tmp/claude-1000/x/make-your\u00ad-first-card.md", ""},
		{"/tmp/claude-1000/x/android\u200b-rsa.md", ""},
		{"/tmp/claude-1000/x/env\u200b.ts", ""}, // 토큰 자리 규칙(첫 조각 아님)은 그대로
	}
	for _, c := range foldCases {
		for _, v := range foldVariants(c.name) {
			cases = append(cases, struct{ path, want string }{"/tmp/claude-1000/x/" + v, foldWant(c.want, v)})
		}
	}
	for _, c := range cases {
		if got := Denied(c.path, prefixes); got != c.want {
			t.Errorf("%q: %q, 기대 %q", c.path, got, c.want)
		}
	}
	// 겹친 뿌리: 아래 뿌리 기준으로는 통과여도 위 뿌리 기준 조각(keyboard-shots 의 key)이 걸리면 거절이다
	over := SortPrefixes([]string{"/data", "/data/keyboard-shots"})
	if got := Denied("/data/keyboard-shots/b.png", over); got != "비밀 꼴 이름: keyboard-shots" {
		t.Errorf("겹친 뿌리: %q", got)
	}
	if got := Denied("/data/keyboard-shots/b.png", []string{"/data/keyboard-shots"}); got != "" {
		t.Errorf("뿌리 하나: %q", got)
	}
	if got := Denied("/elsewhere/key/b.png", over); got != "비밀 꼴 이름: key" { // 맞은 뿌리가 없으면 전체 경로
		t.Errorf("뿌리 밖: %q", got)
	}
}

// foldCases 는 fold 꼴(호환 분해 + 대소문자 접기 + 정준 분해) 판정의 사전 부검 표다: 눈에 같은 낱말로 접히는 꼴은 비밀 꼴, 접으면 점으로
// 시작하는 꼴은 숨김, 접어도 낱말이 안 되거나 디스크에서 다른 이름인 꼴(한글, 합자, 터키어 İ · ı, 낱말 안 결합 문자)은 통과다. 이름마다
// NFC · NFD 꼴도 같은 판정이어야 한다(foldVariants). test_board.py FOLD_CASES 와 같은 표다.
var foldCases = []struct{ name, want string }{
	{"\u212Aey.png", "비밀"},                                   // 켈빈 기호 K
	{"\uFF4B\uFF45\uFF59.png", "비밀"},                         // 전각 key
	{"\uFF33\uFF25\uFF23\uFF32\uFF25\uFF34.txt", "비밀"},       // 전각 대문자 SECRET
	{"cert.\uFF50\uFF45\uFF4D.txt", "비밀"},                    // 전각 토큰 pem
	{"\uFF49\uFF44\uFF3F\uFF52\uFF53\uFF41.txt", "비밀"},       // 전각 id＿rsa(여러 조각 낱말)
	{"pa\u00DFwd.txt", "비밀"},                                 // ß -> ss
	{"PA\u1E9EWORD.md", "비밀"},                                // 대문자 ẞ -> ss
	{"\u017Fecret.txt", "비밀"},                                // 긴 s
	{"\U0001D424\U0001D41E\U0001D432.png", "비밀"},             // 수학 굵은 key
	{"\u24DA\u24D4\u24E8.png", "비밀"},                         // 동그라미 key
	{"se\uA7F2ret.txt", "비밀"},                                // 유니코드 14 위 첨자 C(foldDrift)
	{"notes\U000107A5.md", "비밀"},                             // foldDrift 글자는 낱말이 안 돼도 거절
	{"\uFF53\u200B\uFF45\uFF43\uFF52\uFF45\uFF54.txt", "비밀"}, // 전각 + 폭 없는 공백(fold 뒤 지운 꼴)
	{"x\u200B\uFF49\uFF44_rsa.txt", "비밀"},                    // 폭 없는 공백이 앞 경계(fold 원래 꼴)
	{"key\u0301.png", "비밀"},                                  // keý 분해 꼴
	{"ke\u00FD.png", "비밀"},                                   // keý 합성 꼴(APFS 에서 같은 파일)
	{"\u212Ae\u00FD.png", "비밀"},                              // 켈빈 + 합성 ý
	{"KE\u00DD.png", "비밀"},                                   // 대문자 합성 Ý
	{"\u0130.env.json", "비밀"},                                // 터키어 İ 뒤 토큰
	{"\u00B2id_rsa.txt", "비밀"},                               // ² 앞 경계(fold 는 2 라 ASCII 꼴이 잡는다)
	{"\uFF4B\u034F\uFF45\uFF59.png", "비밀"},                   // 결합 문자소 이음 U+034F
	{"k\uFE0Fey.png", "비밀"},                                  // 이체 선택자
	{"k\U000E0100ey.png", "비밀"},                              // 보충 이체 선택자
	{"\uFF53\uFF45\uFF43\uFF52\uFF45\uFF54" + strings.Repeat("\u0301", 31) + ".txt", "비밀"}, // 결합 문자 31개(x/text 가 U+034F 를 끼운다)
	{"\uFF4B\uFF45\uFF59\u0316\u0301.png", "비밀"},                                           // 결합 순서 아래 · 위
	{"\uFF4B\uFF45\uFF59\u0301\u0316.png", "비밀"},                                           // 결합 순서 위 · 아래
	{"\uFF0Egnupg.png", "숨김"},                                                              // 전각 점
	{"\u2024env.png", "숨김"},                                                                // 한 점 이끌기표
	{"\u200B.git.png", "숨김"},                                                               // 보이지 않는 글자 뒤 점
	{"\uFF0Eclaude/a.png", ""},                                                             // 접으면 허용 숨김 조각
	{"\uC2A4\uD06C\uB9B0\uC0F7.png", ""},                                                   // 한글
	{"pro\uFB01le.png", ""},                                                                // 합자 ﬁ -> fi(낱말이 안 된다)
	{"stra\u00DFe.md", ""},                                                                 // ß -> ss(낱말이 안 된다)
	{"\u0130D_RSA.txt", ""},                                                                // 터키어 İ -> i + U+0307(id 가 아니다)
	{"pr\u0131vate.png", ""},                                                               // 점 없는 ı 는 접히지 않는다
	{"ke\u0301y.png", ""},                                                                  // 낱말 안 결합 문자(kéy)
	{"caf\u00E9.md", ""},                                                                   // 합성 é
	{"\u216B-notes.md", ""},                                                                // 로마 숫자 Ⅻ -> xii
	{"\u2122-logo.png", ""},                                                                // ™ -> tm
	{"\u2764\uFE0F.png", ""},                                                               // 이모지 + 이체 선택자
	{"\uFF53" + strings.Repeat("\u0301", 30) + "ecret.txt", ""},                            // 결합 문자 30개가 낱말을 끊는다
	{"\uFF53" + strings.Repeat("\u0301", 31) + "ecret.txt", ""},                            // 결합 문자 31개가 낱말을 끊는다
	{"a\u0301\u0316uth.md", ""},                                                            // 결합 순서 위 · 아래가 낱말을 끊는다
	{"a\u0316\u0301uth.md", ""},                                                            // 결합 순서 아래 · 위가 낱말을 끊는다
}

// foldVariants 는 이름과 그 NFC · NFD 꼴이다(APFS 에서는 같은 파일).
func foldVariants(name string) []string {
	return []string{name, norm.NFC.String(name), norm.NFD.String(name)}
}

// foldWant 는 foldCases 의 기대 판정 낱말을 Denied 의 글로 바꾼다.
func foldWant(want, name string) string {
	switch want {
	case "비밀":
		return "비밀 꼴 이름: " + name
	case "숨김":
		return "숨김 경로 조각: " + name
	}
	return ""
}

// foldProbes 는 글자 하나로는 안 보이는 여러 글자 fold 꼴이다: 결합 문자 30 · 31개(x/text 는 31개째부터 U+034F 를 끼운다)와 결합 순서.
var foldProbes = []string{
	"a" + strings.Repeat("\u0301", 30) + "b", "a" + strings.Repeat("\u0301", 31) + "b", "a" + strings.Repeat("\u0301", 70) + "b",
	"\uFF4B\uFF45\uFF59\u0316\u0301", "\uFF4B\uFF45\uFF59\u0301\u0316", "\u212Ae\u00FD", "K\u034Fe",
}

// foldProjection 은 fold 꼴을 이름 규칙이 보는 만큼만 남긴다: ASCII 는 그대로, 보이지 않는 글자는 ~, 그 밖의 글자 묶음은 NUL 하나.
func foldProjection(s string) string {
	var b strings.Builder
	last := rune(-1)
	for _, r := range s {
		switch {
		case r < 0x80:
			b.WriteRune(r)
		case stripInvisible(string(r)) == "":
			b.WriteByte('~')
		case last == 0:
			continue
		default:
			b.WriteByte(0)
			r = 0
		}
		last = r
	}
	return b.String()
}

// TestFoldMatchesBoardPy 는 fold 가 board.py fold 와 한 벌인지 잰다. 모든 코드 포인트에서 fold 꼴의 투영(foldProjection - 비밀 꼴 ·
// 숨김 규칙은 ASCII 와 보이지 않는 글자로만 잰다)이 같아야 하고, 다른 글자는 foldDrift 뿐이어야 한다(그 글자는 판정이 접는 법과 무관하게
// 거절이다). 분해 꼴이라 합성이 없고 보이지 않는 글자의 결합 등급이 모두 0 이라, 글자마다 투영이 같으면 문자열의 판정도 같다 - 결합 문자
// 재정렬은 비ASCII 끼리만 자리를 바꾼다. 여러 글자 꼴(foldProbes)은 fold 꼴 자체를 맞댄다. x/text 와 파이썬 unicodedata 의 유니코드 판이
// 다르면 빨갛다. 보드가 도는 /usr/bin/python3(3.9 는 유니코드 13)가 있으면 그것으로도 잰다.
func TestFoldMatchesBoardPy(t *testing.T) {
	want := map[string]string{}
	for c := rune(0x80); c <= unicode.MaxRune; c++ {
		if 0xD800 <= c && c <= 0xDFFF {
			continue
		}
		if p := foldProjection(fold(string(c))); p != "\x00" {
			want[strconv.Itoa(int(c))] = p
		}
	}
	if len(want) == 0 {
		t.Fatal("투영이 남는 글자를 하나도 못 셌다")
	}
	probes := make([]string, len(foldProbes))
	for i, p := range foldProbes {
		probes[i] = fold(p)
	}
	py, err := exec.LookPath("python3")
	if err != nil {
		t.Fatal("python3 가 없다 - fold 대조를 못 한다")
	}
	pys := []string{py}
	if _, err := os.Stat("/usr/bin/python3"); err == nil {
		pys = append(pys, "/usr/bin/python3")
	} else {
		t.Log("/usr/bin/python3 가 없다 - 3.9 대조 건너뜀")
	}
	in, _ := json.Marshal(foldProbes)
	for _, py := range pys {
		cmd := exec.Command(py, "-I", "-B", "-c", `
import json, sys
sys.path.insert(0, sys.argv[1])
import board
def proj(s):
    out = []
    for ch in s:
        if ch < "\x80":
            out.append(ch)
        elif not board.strip_invisible(ch):
            out.append("~")
        elif not out or out[-1] != "\0":
            out.append("\0")
    return "".join(out)
chars = {}
for c in range(0x80, 0x110000):
    if 0xD800 <= c <= 0xDFFF:
        continue
    p = proj(board.fold(chr(c)))
    if p != "\0":
        chars[str(c)] = p
probes = [board.fold(p) for p in json.load(sys.stdin)]
print(json.dumps({"chars": chars, "probes": probes, "drift": sorted(board.FOLD_DRIFT)}))
`, filepath.Join("..", "..", "..", "board"))
		cmd.Stdin = strings.NewReader(string(in))
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("%s 로 board.py 를 못 돌렸다: %v", py, err)
		}
		var got struct {
			Chars  map[string]string
			Probes []string
			Drift  []rune
		}
		if err := json.Unmarshal(out, &got); err != nil {
			t.Fatalf("%s 의 답을 못 읽었다: %v", py, err)
		}
		if len(got.Drift) != len(foldDrift) {
			t.Fatalf("%s: foldDrift 표가 다르다: Go %v · board.py %X", py, foldDrift, got.Drift)
		}
		for _, r := range got.Drift {
			if !foldDrift[r] {
				t.Fatalf("%s: board.py FOLD_DRIFT 의 U+%04X 가 Go 표에 없다", py, r)
			}
		}
		keys := map[string]bool{}
		for k := range want {
			keys[k] = true
		}
		for k := range got.Chars {
			keys[k] = true
		}
		for k := range keys {
			n, _ := strconv.Atoi(k)
			if foldDrift[rune(n)] {
				continue
			}
			if got.Chars[k] != want[k] {
				t.Errorf("%s: U+%04X 의 fold 투영 Go %q · board.py %q", py, n, want[k], got.Chars[k])
			}
		}
		if !slices.Equal(got.Probes, probes) {
			for i := range probes {
				if i >= len(got.Probes) || got.Probes[i] != probes[i] {
					t.Errorf("%s: %q 의 fold Go %+q · board.py %+q", py, foldProbes[i], probes[i], got.Probes[i])
				}
			}
		}
	}
}

// TestDeniedNameJudgesRefNames 는 서버 참조 채우기의 이름 판정(DeniedName)을 잠근다: 비밀 꼴(ASCII · 켈빈 · 전각 · 합성 · 분해 꼴) · 숨김
// 이름은 고정 사유로 걸리고, 확장자 없는 손글 이름 · 빈 이름 · 디렉토리 조각만 걸리는 경로 꼴 이름은 통과한다. 확장자가 아는 꼴인 이름은
// Denied 의 조각 판정(같은 이름을 뿌리 아래 파일로 잰 것)과 같은 답이다 - 판정이 한 벌인지 맞댄다.
func TestDeniedNameJudgesRefNames(t *testing.T) {
	cases := []struct{ name, want string }{
		{"id_rsa.png", ReasonSecret},
		{"id_rsa", ReasonSecret}, // 확장자 없어도 이름 조각으로 걸린다
		{"API_Key.png", ReasonSecret},
		{"\u212aey.png", ReasonSecret},                          // 켈빈 기호 K
		{"ｓｅｃｒｅｔ.png", ReasonSecret},                            // 전각
		{"\uff4be\u00ff.png", ReasonSecret},                     // 합성 꼴 ｋeÿ - ASCII key 가 없어 fold 꼴로만 걸린다
		{"\uff4bey\u0308.png", ReasonSecret},                    // 분해 꼴로 적은 같은 이름
		{strings.Repeat("가", 200) + "id_rsa.png", ReasonSecret}, // 표시명 200 룬 경계 뒤에 숨은 낱말 - 원문을 잰다
		{"a/key.png/", ReasonSecret},                            // 끝 구분자 - 보드가 보이는 앞 조각을 잰다
		{`"id_rsa.png"`, ReasonSecret},                          // 짝 따옴표
		{"file:///x/id_rsa.png?v=1", ReasonSecret},              // file: 주소는 경로의 밑이름
		{"x\x01id_rsa.png", ReasonSecret},                       // 제어 문자를 지우기 전 꼴(지우면 id 앞 경계가 사라진다)
		{"keyboard.png", ReasonSecret},                          // 의도한 오탐 - 기기와 같은 부분 일치 정책
		{"monkey.png", ReasonSecret},
		{"s\u200becret.png", ReasonSecret},                // 낱말 사이 보이지 않는 글자
		{"prod.env.json", ReasonSecret},                   // 점 조각 토큰
		{"/Users/x/screens/id_ed25519.png", ReasonSecret}, // 경로 꼴이면 밑이름을 잰다
		{`C:\work\token.png`, ReasonSecret},               // 역슬래시도 구분자
		{".env.png", ReasonHidden},
		{"\uff0egnupg.png", ReasonHidden}, // 접으면 점
		{"화면.png", ""},
		{"화면 녹화.png", ""},
		{"같은 sha 는 한 번", ""}, // 손으로 적은 이름 - 확장자를 안 잰다
		{"글자", ""},
		{"", ""},
		{"android-rsa.md", ""},
		{".claude", ""},                      // 허용 숨김 조각
		{"/Users/x/secret/a.png", ""},        // 디렉토리 조각은 안 잰다(서버는 뿌리를 모른다)
		{"/home/mikey/tokens-app/a.png", ""}, // 홈 · 저장소 이름에 걸리지 않는다
	}
	for _, c := range cases {
		if got := DeniedName(c.name); got != c.want {
			t.Errorf("DeniedName(%q) = %q, 바람 %q", c.name, got, c.want)
		}
		base := board.DisplayName(c.name)
		if got := DeniedBase(base); got != c.want {
			t.Errorf("DeniedBase(%q) = %q, 바람 %q - 보드 표시명으로 낸 답이 갈린다", base, got, c.want)
		}
		if knownExt[asciiLower(pyExt(base))] {
			if d := Denied("/r/"+base, []string{"/r"}); (d == "") != (c.want == "") || (d != "" && deniedReason(d) != c.want) {
				t.Errorf("%q: Denied 조각 판정 %q 와 DeniedName %q 가 갈린다", c.name, d, c.want)
			}
		}
	}
}
