package web

import (
	"html"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/lang"
	"github.com/kweiza/flightdeck/internal/screen"
)

// 평문 알림(transport.gohtml)의 글. 시험이 글자로 잰다 - 조각이 빠지거나 문장이 바뀌면 여기서 빨개진다.
const (
	plainLabel    = "평문 전송 중"
	plainWhy      = "이 서버는 인증서 없이 HTTP 로 받는다. 같은 망에서 엿듣는 쪽에게는 주고받는 암호 · 토큰 · 쿠키가 그대로 보인다."
	plainBand     = `<p class="plain" role="note"><strong>` + plainLabel + `</strong> - ` + plainWhy + `</p>`
	plainPassword = "이 암호는 암호화 없이 망을 지난다. 다른 곳에서 쓰는 암호를 쓰지 마라."
	plainToken    = "이 값은 암호화 없이 망을 지난다. 같은 망에서 엿듣는 쪽이 그 값으로 들어올 수 있다."
	plainDevice   = "승인하면 이 기기의 토큰이 암호화 없이 내려간다."
	plainLink     = "초대 · 재설정 링크의 토큰은 요청 줄에 그대로 실린다. 받는 사람이 링크를 열 때 같은 망에서 엿듣는 쪽에게 그 토큰이 보인다."
)

// plainPolicy 는 평문 사설망 정책이다(허용 이름 하나 - 띠 판정이 이름 목록과 무관한지도 함께 잰다).
var plainPolicy = auth.TLSPolicy{Mode: auth.TLSPlainPrivate, Hosts: []string{"nas.local"}}

// notPlainPolicies 는 띠를 달지 않는 정책 전부다(빈 값은 off 와 같다).
var notPlainPolicies = map[string]auth.TLSPolicy{
	"빈 값":   {},
	"off":   {Mode: auth.TLSOff},
	"files": {Mode: auth.TLSFiles, CertFile: "c", KeyFile: "k"},
	"proxy": {Mode: auth.TLSProxy, Trusted: []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")}},
}

// placeViews 는 자리 문장이 갈리는 화면 꼴들과 그 화면이 평문 서버에서 실어야 하는 자리 문장이다. 빈 목록은 띠만 있다는 뜻이다.
var placeViews = []struct {
	name  string
	v     screen.View
	wants []string
}{
	{"로그인(암호)", screen.Login{Action: "./login", Password: true}, []string{plainPassword, plainToken}},
	{"로그인(토큰만)", screen.Login{Action: "./login"}, []string{plainToken}},
	{"가입", screen.Signup{Role: "member", ExpiresAt: at0}, []string{plainPassword}},
	{"가입(함께 승인할 기기)", screen.Signup{Role: "member", ExpiresAt: at0,
		Devices: []screen.PendingDevice{{UserCode: "ABCD-EFGH", Name: "laptop", IP: "192.0.2.7", RequestedAt: at0}}}, []string{plainPassword, plainDevice}},
	{"암호 정하기", screen.Reset{Login: "kim", ExpiresAt: at0}, []string{plainPassword}},
	{"기기 승인(코드 입력)", screen.Device{PreviewAction: "p", ApproveAction: "a"}, nil},
	{"기기 승인(미리보기)", screen.Device{PreviewAction: "p", ApproveAction: "a",
		Preview: &screen.DevicePreview{UserCode: "ABCD-EFGH", Name: "laptop", IP: "192.0.2.7", RequestedAt: at0, ExpiresAt: at0.Add(time.Minute)}},
		[]string{plainDevice}},
	{"결과(링크 없음)", screen.Result{Title: "철회했다", Back: "./admin"}, nil},
	{"결과(한 번 보이는 링크)", screen.Result{Title: "초대를 만들었다", Link: "../invite/tok-1", Back: "../admin"}, []string{plainLink}},
	{"관리", adminFixture(), []string{plainLink}},
	{"프로젝트 지우기 확인", screen.RemoveProject{Project: "p", Action: "project-remove", Key: "k"}, nil},
	{"첨부 지우기 확인", screen.PurgeAttachment{SHA: "ab", Action: "attachment-purge", Key: "k"}, nil},
	{"보드 주소 안내", screen.Landing{Target: "./" + screen.LandingSlot + "/"}, nil},
}

// TestPlaintextBandOnEveryScreen 은 평문 사설망 서버면 계정 화면 꼴 전부(allViews)에 「평문 전송 중」 띠가 <main> 안 첫머리에 한 번 있고,
// 다른 정책(옵션 없음 포함)이면 어느 화면에도 평문 알림이 없다는 것이다.
func TestPlaintextBandOnEveryScreen(t *testing.T) {
	for _, v := range allViews {
		doc := render(t, v, 200, WithPlaintextNotice(auth.PlaintextOnScreens(plainPolicy))).Body.String()
		if strings.Count(doc, plainBand) != 1 {
			t.Errorf("%T: 평문 서버의 화면에 띠가 한 번 있어야 하는데 %d 번이다:\n%s", v, strings.Count(doc, plainBand), doc)
			continue
		}
		main, _, _ := strings.Cut(doc[strings.Index(doc, "<main"):], "</main>")
		if !strings.Contains(main, plainBand) {
			t.Errorf("%T: 띠가 <main> 밖이다", v)
		}
		if strings.Contains(doc, " style=") {
			t.Errorf("%T: 인라인 style 속성이 있다 - CSP 가 막는다", v)
		}
		for name, p := range notPlainPolicies {
			for _, opts := range [][]Option{{WithPlaintextNotice(auth.PlaintextOnScreens(p))}, nil} {
				if doc := render(t, v, 200, opts...).Body.String(); hasPlainNotice(doc) {
					t.Errorf("%T(%s, 옵션 %d개): 평문이 아닌 서버의 화면에 평문 알림이 있다", v, name, len(opts))
				}
			}
		}
	}
}

// hasPlainNotice 는 문서에 평문 알림이 하나라도 있는가다.
func hasPlainNotice(doc string) bool {
	for _, m := range []string{plainLabel, plainWhy, plainPassword, plainToken, plainDevice, plainLink, `class="plain`} {
		if strings.Contains(doc, m) {
			return true
		}
	}
	return false
}

// TestPlaintextPlaceSentences 는 비밀을 넣는 자리마다 그 문장이 한 번씩 있고(암호 칸 · 기기 승인 · 초대 · 재설정 링크), 그 자리가 없는
// 화면에는 없다는 것이다. 평문이 아닌 서버에는 어느 자리 문장도 없다.
func TestPlaintextPlaceSentences(t *testing.T) {
	for _, c := range placeViews {
		doc := render(t, c.v, 200, WithPlaintextNotice(auth.PlaintextOnScreens(plainPolicy))).Body.String()
		for _, s := range []string{plainPassword, plainToken, plainDevice, plainLink} {
			want := 0
			for _, w := range c.wants {
				if w == s {
					want = 1
				}
			}
			if got := strings.Count(doc, s); got != want {
				t.Errorf("%s: %q 가 %d 번이다 - %d 번이어야 한다", c.name, s, got, want)
			}
		}
		if doc := render(t, c.v, 200, WithPlaintextNotice(auth.PlaintextOnScreens(notPlainPolicies["off"]))).Body.String(); hasPlainNotice(doc) {
			t.Errorf("%s: off 서버에 평문 알림이 있다", c.name)
		}
	}
	// 자리: 암호 문장은 마지막 암호 칸 뒤 · 승인 문장은 승인 고르기(폼) 앞 · 링크 문장은 한 번 보이는 링크(초대 폼) 뒤다. 화면은 이름으로 찾는다.
	views := map[string]screen.View{}
	for _, c := range placeViews {
		views[c.name] = c.v
	}
	for _, o := range []struct{ view, first, then string }{
		{"로그인(암호)", `name="password"`, plainPassword},
		{"로그인(암호)", `name="token"`, plainToken},
		{"로그인(토큰만)", `name="token"`, plainToken},
		{"가입", `name="password2"`, plainPassword},
		{"가입(함께 승인할 기기)", `name="password2"`, plainPassword},
		{"가입(함께 승인할 기기)", plainDevice, `name="device"`},
		{"암호 정하기", `name="password2"`, plainPassword},
		{"기기 승인(미리보기)", plainDevice, `action="a"`},
		{"결과(한 번 보이는 링크)", `id="once-link"`, plainLink},
		{"관리", `actions/admin/invite?key=`, plainLink},
	} {
		v, ok := views[o.view]
		if !ok {
			t.Fatalf("placeViews 에 %q 가 없다", o.view)
		}
		doc := render(t, v, 200, WithPlaintextNotice(auth.PlaintextOnScreens(plainPolicy))).Body.String()
		if i, j := strings.Index(doc, o.first), strings.Index(doc, o.then); i < 0 || j < 0 || i > j {
			t.Errorf("%s: %q 가 %q 앞에 있어야 한다", o.view, o.first, o.then)
		}
	}
}

// TestPlaintextNoticesInEnglish 는 FD_LANG=en 에서 평문 알림(띠 · 자리 문장 · 보드 표지)이 영어로 나가고 한국어 원문이 남지 않는다는 것이다.
// 화면의 다른 글이 영어인지는 이 시험의 몫이 아니다(계정 화면 · 보드의 영어는 따로 잰다).
func TestPlaintextNoticesInEnglish(t *testing.T) {
	en := map[string]string{
		plainLabel:    "Unencrypted connection",
		plainWhy:      "This server accepts plain HTTP, with no certificate. Anyone listening on the same network sees the passwords, tokens and cookies sent back and forth.",
		plainPassword: "This password crosses the network unencrypted. Do not use a password you use anywhere else.",
		plainToken:    "This value crosses the network unencrypted. Anyone listening on the same network can use it to get in.",
		plainDevice:   "If you approve, this device's token is sent to it unencrypted.",
		plainLink:     "The token in an invite or reset link travels as-is in the request line. When the recipient opens the link, anyone listening on the same network sees that token.",
	}
	check := func(name, doc string, ko []string) {
		t.Helper()
		doc = html.UnescapeString(doc)
		for _, k := range ko {
			if strings.Contains(doc, k) || !strings.Contains(doc, en[k]) {
				t.Errorf("%s: %q 가 영어(%q)로 안 나갔다", name, k, en[k])
			}
		}
	}
	for _, c := range placeViews {
		doc := render(t, c.v, 200, WithPlaintextNotice(auth.PlaintextOnScreens(plainPolicy)), WithLang(lang.English)).Body.String()
		check(c.name, doc, append([]string{plainLabel, plainWhy}, c.wants...))
	}
	check("보드", getBoard(t, WithPlaintextNotice(auth.PlaintextOnScreens(plainPolicy)), WithLang(lang.English)).Body.String(), []string{plainLabel, plainWhy})
}

// TestBoardPlaintextMark 는 평문 사설망 서버의 보드 머리에 작은 표지가 한 번 있고(뜻은 title 과, 터치 · 키보드 · 화면 읽기 프로그램을
// 위해 aria-describedby 로 묶은 숨은 글), 다른 정책이면 없다는 것이다. 표지는 기동 때
// 문서에 들어가므로 CSP 해시가 그 문서와 같아야 한다(TestBoardCSPMatchesServedInlineBlocks 가 두 벌을 다 잰다).
func TestBoardPlaintextMark(t *testing.T) {
	const mark = `<strong id="plaintext" class="plain" role="note" title="` + plainWhy + `" aria-describedby="plaintext-why">` + plainLabel +
		`</strong><span id="plaintext-why" class="vh">` + plainWhy + `</span>`
	doc := getBoard(t, WithPlaintextNotice(auth.PlaintextOnScreens(plainPolicy))).Body.String()
	if strings.Count(html.UnescapeString(doc), mark) != 1 {
		t.Fatalf("평문 서버의 보드 머리에 표지가 한 번 없다:\n%s", doc[:min(len(doc), 4000)])
	}
	head, _, _ := strings.Cut(doc[strings.Index(doc, `<header class="top">`):], "</header>")
	if !strings.Contains(html.UnescapeString(head), mark) {
		t.Error("표지가 보드 머리(<header>) 밖이다")
	}
	for name, p := range notPlainPolicies {
		if doc := getBoard(t, WithPlaintextNotice(auth.PlaintextOnScreens(p))).Body.String(); strings.Contains(doc, `id="plaintext"`) || strings.Contains(doc, plainLabel) {
			t.Errorf("%s: 평문이 아닌 서버의 보드에 평문 표지가 있다", name)
		}
	}
	if doc := getBoard(t).Body.String(); strings.Contains(doc, `id="plaintext"`) {
		t.Error("옵션 없는 보드에 평문 표지가 있다")
	}
}
