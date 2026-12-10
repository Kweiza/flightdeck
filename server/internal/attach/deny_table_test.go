package attach

import (
	"strings"
	"testing"

	"github.com/kweiza/flightdeck/internal/attachname"
	"github.com/kweiza/flightdeck/internal/board"
	"golang.org/x/text/unicode/norm"
)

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
// NFC · NFD 꼴도 같은 판정이어야 한다(foldVariants). 걷은 Python 보드의 FOLD_CASES 와 같은 표였다(금 표 testdata/deny.json 의 말뭉치에도 든다).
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
		if got := attachname.DeniedName(c.name); got != c.want {
			t.Errorf("DeniedName(%q) = %q, 바람 %q", c.name, got, c.want)
		}
		base := board.DisplayName(c.name)
		if got := attachname.DeniedBase(base); got != c.want {
			t.Errorf("DeniedBase(%q) = %q, 바람 %q - 보드 표시명으로 낸 답이 갈린다", base, got, c.want)
		}
		if knownExt[attachname.ASCIILower(pyExt(base))] {
			if d := Denied("/r/"+base, []string{"/r"}); (d == "") != (c.want == "") || (d != "" && deniedReason(d) != c.want) {
				t.Errorf("%q: Denied 조각 판정 %q 와 DeniedName %q 가 갈린다", c.name, d, c.want)
			}
		}
	}
}
