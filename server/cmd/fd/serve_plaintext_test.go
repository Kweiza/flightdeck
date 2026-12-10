package main

import (
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/web"
)

// TestReadAuthConfigPlaintextPrivate 는 새 값의 기동 판정 이음매다: accounts 와 함께면 뜨고 FD_ALLOWED_HOSTS 가 정책에 실린다. 전환
// 단계(FD_AUTH 빈 값 · 명시 transition)와 함께면 tls 거절이고 그 줄을 지우라고 말한다 - 칸 목록에 FD_AUTH 가 있다(값은 없다).
func TestReadAuthConfigPlaintextPrivate(t *testing.T) {
	ac, err := readAuthConfig(envMap(map[string]string{"FD_AUTH": "accounts", "FD_TLS": "plaintext-private", "FD_ALLOWED_HOSTS": "NAS.local"}), ":7420")
	if err != nil || ac.TLS.Mode != auth.TLSPlainPrivate || !slices.Equal(ac.TLS.Hosts, []string{"nas.local"}) {
		t.Fatalf("새 값 + accounts: %+v %v", ac, err)
	}
	for name, m := range map[string]map[string]string{
		"FD_AUTH 없음":         {"FD_TLS": "plaintext-private", "FD_TOKEN": "shared"},
		"FD_AUTH=transition": {"FD_TLS": "plaintext-private", "FD_AUTH": "transition", "FD_TOKEN": "shared"},
		"transition + 허용 이름": {"FD_TLS": "plaintext-private", "FD_AUTH": "transition", "FD_TOKEN": "shared", "FD_ALLOWED_HOSTS": "nas.local"},
	} {
		_, err := readAuthConfig(envMap(m), "127.0.0.1:7420")
		var ref *startRefusal
		if !errors.As(err, &ref) || ref.Code != "tls" || !slices.Contains(ref.Fields, "FD_AUTH") || !slices.Contains(ref.Fields, "FD_ALLOWED_HOSTS") {
			t.Fatalf("%s: tls 거절(칸 FD_AUTH · FD_ALLOWED_HOSTS)이어야 한다: %v", name, err)
		}
		// 줄만 지우라고 하면 빈 FD_TLS(판정 없는 평문)로 이끈다 - 지우기 전에 루프백에 묶거나 TLS 로 바꾸라는 말이 기동 판정 문구까지 와야 한다.
		for _, w := range []string{"줄", "지우기 전에", "FD_PUBLISH_ADDR=127.0.0.1:7420", "피어 · Host 판정 없이"} {
			if !strings.Contains(err.Error(), w) {
				t.Errorf("%s: 거절에 %q 가 없다: %v", name, w, err)
			}
		}
	}
	// 다른 모드의 FD_ALLOWED_HOSTS 는 기동 오류다.
	if _, err := readAuthConfig(envMap(map[string]string{"FD_AUTH": "accounts", "FD_TLS": "proxy", "FD_TRUSTED_PROXY": "10.0.0.0/8",
		"FD_ALLOWED_HOSTS": "nas.local"}), ":7420"); err == nil {
		t.Fatal("proxy 의 FD_ALLOWED_HOSTS 가 통과했다")
	}
}

// TestJudgeServeStartPlaintextPrivateBind 는 새 값의 듣는 주소 판정이 기동 판정(judgeServeStart - deploy-diff 와 같은 함수)에 실린다는 것이다:
// 허용 범위 밖 리터럴은 bind 거절, 모든 인터페이스 · 사설 리터럴은 경고와 함께 뜬다.
func TestJudgeServeStartPlaintextPrivateBind(t *testing.T) {
	env := envMap(map[string]string{"FD_AUTH": "accounts", "FD_TLS": "plaintext-private"})
	for _, addr := range []string{":7420", "0.0.0.0:7420", "192.168.1.10:7420", "nas.local:7420"} {
		ac, v, err := judgeServeStart(env, addr)
		if err != nil || v.Warn != auth.PlaintextWarning || ac.TLS.Mode != auth.TLSPlainPrivate {
			t.Errorf("%s: 경고와 함께 떠야 한다: %+v %v", addr, v, err)
		}
	}
	for _, addr := range []string{"8.8.8.8:7420", "[2001:db8::1]:7420"} {
		_, _, err := judgeServeStart(env, addr)
		var ref *startRefusal
		if !errors.As(err, &ref) || ref.Code != "bind" || ref.config {
			t.Errorf("%s: bind 거절이어야 한다: %v", addr, err)
		}
	}
}

// TestRefuseExposedListenerPlaintextPrivate 는 이름으로 준 --addr 가 실제로 허용 범위 밖에 묶였을 때 요청을 받기 전에 닫는다는 것이다 - 이름
// 판정(JudgeBind 의 앞 거름)은 이름을 받는다.
func TestRefuseExposedListenerPlaintextPrivate(t *testing.T) {
	ac := authConfig{Mode: auth.ModeAccounts, TLS: auth.TLSPolicy{Mode: auth.TLSPlainPrivate}}
	for bound, refuse := range map[string]bool{
		"192.168.1.10:7420": false, "[::]:7420": false, "0.0.0.0:7420": false, "127.0.0.1:7420": false, "[fd00::1]:7420": false,
		"203.0.113.9:7420": true, "[2001:db8::1]:7420": true,
	} {
		ln := &boundListener{addr: tcpAddr(bound)}
		err := refuseExposedListener(ln, ac, true)
		if (err != nil) != refuse || ln.closed != refuse {
			t.Errorf("%s: 거절 %v · 닫힘 %v, 기대 %v", bound, err, ln.closed, refuse)
		}
		if err != nil && (!strings.Contains(err.Error(), bound) || !strings.Contains(err.Error(), "사설 주소에서만")) {
			t.Errorf("%s: 이유가 묶인 주소 · 범위를 안 말한다: %v", bound, err)
		}
	}
}

// TestBindWarningHeadlines 는 기동 경고 줄이다: off 의 옛 줄은 글자 그대로, 새 값은 자기 머리와 평문 경고를 내고 컨테이너 안이면 피어 판정이
// 바깥을 못 가릴 수 있다는 문장을 덧붙인다. 경고가 없으면 줄이 없다.
func TestBindWarningHeadlines(t *testing.T) {
	off := authConfig{Mode: auth.ModeTransition, TLS: auth.TLSPolicy{Mode: auth.TLSOff}}
	v := auth.JudgeBind(":7420", off.TLS, off.Mode)
	if head, why := bindWarning(off, v, true); head != "평문 HTTP 로 루프백 밖에서 듣는다" || why != v.Warn {
		t.Fatalf("off 의 옛 경고 줄이 바뀌었다: %q %q", head, why)
	}
	if head, _ := bindWarning(off, auth.JudgeBind("127.0.0.1:7420", off.TLS, off.Mode), true); head != "" {
		t.Fatalf("경고 없는 기동에 줄을 낸다: %q", head)
	}
	plain := authConfig{Mode: auth.ModeAccounts, TLS: auth.TLSPolicy{Mode: auth.TLSPlainPrivate}}
	pv := auth.JudgeBind(":7420", plain.TLS, plain.Mode)
	head, why := bindWarning(plain, pv, false)
	if !strings.Contains(head, "FD_TLS=plaintext-private") || !strings.HasPrefix(why, auth.PlaintextWarning) ||
		!strings.Contains(why, "사설 IPv4 리터럴") || !strings.Contains(why, "--addr") {
		t.Fatalf("새 값 경고가 이중 스택 처방(사설 IPv4 리터럴로 묶기)을 안 말한다: %q %q", head, why)
	}
	_, inBox := bindWarning(plain, pv, true)
	if !strings.HasPrefix(inBox, auth.PlaintextWarning) || !strings.Contains(inBox, "게이트웨이") || !strings.Contains(inBox, "FD_PUBLISH_ADDR") ||
		!strings.Contains(inBox, "사설 IPv4 리터럴") {
		t.Fatalf("컨테이너 안 경고가 피어 접힘 · 게시 주소 처방을 안 말한다: %q", inBox)
	}
}

// TestLocalServerURLReachesAPlaintextPrivateServer 는 컨테이너 헬스체크(fd doctor 가 서버 설정에서 고른 주소)가 새 값의 서버를 루프백 평문으로
// 치고, 그 요청의 Host 가 전송 관문을 지난다는 것이다.
func TestLocalServerURLReachesAPlaintextPrivateServer(t *testing.T) {
	u, _, pin := LocalServerURL(envOf(map[string]string{"FD_ADDR": ":7420", "FD_TLS": "plaintext-private"}))
	if u != "http://127.0.0.1:7420" || pin != "" {
		t.Fatalf("헬스체크 주소 %s %q", u, pin)
	}
	v := auth.JudgeTransport(auth.TransportRequest{RemoteAddr: "127.0.0.1:40000", Host: strings.TrimPrefix(u, "http://"), HealthProbe: true},
		auth.TLSPolicy{Mode: auth.TLSPlainPrivate})
	if !v.OK {
		t.Fatalf("헬스체크가 전송 관문에서 막힌다: %+v", v)
	}
}

// TestServeLogsThePlaintextWarning 은 runServe 의 배선이다 - 새 값으로 기동 판정을 지나면 원장을 열기 전에 평문 경고 줄을 낸다(순수
// 판정만 재면 runServe 가 bindWarning 을 안 불러도 초록이다). 전환 단계면 원장을 열기 전에 2 로 선다.
func TestServeLogsThePlaintextWarning(t *testing.T) {
	_, logs := serveUntilBind(t, map[string]string{"FD_AUTH": "accounts", "FD_TLS": "plaintext-private", "FD_TOKEN": "plain-shared-secret"})
	if !strings.Contains(logs, "인증서 없이 평문 HTTP 로 듣는다(FD_TLS=plaintext-private)") || !strings.Contains(logs, "막지 못한다") ||
		!strings.Contains(logs, "서버를 띄우지 못했다") {
		t.Fatalf("평문 경고 없이 떴거나 기동이 막혔다: %s", logs)
	}
	if code, logs := serveUntilBind(t, map[string]string{"FD_TLS": "plaintext-private", "FD_TOKEN": "plain-shared-secret"}); code != 2 ||
		!strings.Contains(logs, "FD_AUTH=accounts 에서만") || strings.Contains(logs, "서버를 띄우지 못했다") {
		t.Fatalf("전환 단계의 새 값이 안 섰다(%d): %s", code, logs)
	}
}

// TestServeScreenOptionsCarryTransport 는 runServe 의 화면 옵션 한 벌(serveScreenOptions)이 기동 판정의 전송 정책을 보드(web.New)와 계정
// 화면(serveAPIOptions 의 Screens) **둘 다**에 싣는다는 것이다: plaintext-private 면 보드 머리 표지 · 로그인 화면 띠 · 암호 칸 문장이 있고,
// 다른 정책이면 없다. 언어도 같은 한 벌이다(FD_LANG=en 이면 그 알림이 영어다).
//
// ★ 이 배선이 빠지면 서버는 멀쩡히 뜨고 화면 시험(web 을 직접 부른다)도 초록인데 평문 서버의 화면에만 경고가 없다 - 조용한 실패라 이
// 조립 자리에서 잰다.
func TestServeScreenOptionsCarryTransport(t *testing.T) {
	for _, c := range []struct {
		name  string
		env   map[string]string
		plain bool
		label string
	}{
		{"plaintext-private", map[string]string{"FD_AUTH": "accounts", "FD_TLS": "plaintext-private"}, true, "평문 전송 중"},
		{"plaintext-private · en", map[string]string{"FD_AUTH": "accounts", "FD_TLS": "plaintext-private", "FD_LANG": "en"}, true, "Unencrypted connection"},
		{"off", map[string]string{"FD_AUTH": "accounts"}, false, "평문 전송 중"},
		{"proxy", map[string]string{"FD_AUTH": "accounts", "FD_TLS": "proxy", "FD_TRUSTED_PROXY": "10.0.0.0/8"}, false, "평문 전송 중"},
	} {
		ac, err := readAuthConfig(envMap(c.env), "127.0.0.1:7420")
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		opts := serveScreenOptions(slog.Default(), envMap(c.env), ac)
		board := httptest.NewRecorder()
		web.New(nil, opts...).ServeHTTP(board, httptest.NewRequest(http.MethodGet, "/", nil))
		login := httptest.NewRecorder()
		serveAPIOptions("", 0, slog.Default(), ac, nil, nil, opts, testBoardMount).Screens.Render(login, httptest.NewRequest(http.MethodGet, "/", nil),
			http.StatusUnauthorized, web.LoginView{Next: "/", Action: "./login", Password: true})
		for what, doc := range map[string]string{"보드": board.Body.String(), "로그인 화면": login.Body.String()} {
			if got := strings.Contains(doc, c.label); got != c.plain {
				t.Errorf("%s: %s 에 평문 알림 %q 가 %v 다 - %v 여야 한다", c.name, what, c.label, got, c.plain)
			}
		}
		if got := strings.Contains(login.Body.String(), `class="plain-hint"`); got != c.plain {
			t.Errorf("%s: 로그인 화면 암호 칸의 평문 문장이 %v 다", c.name, got)
		}
	}
}

// selfHostSection 은 평문 사설망의 README 절 제목이다(정본 · 영어). 기동 거절 문구가 정본의 제목을 글자 그대로 가리킨다.
var selfHostSection = map[string]string{"README.ko.md": "자체 구축(인증서 없이)", "README.md": "Self-hosting without a certificate"}

// TestPlaintextRefusalsCiteARealReadmeSection 은 평문 사설망을 알리는 기동 거절 문구 둘(off + accounts 의 루프백 밖 bind, 새 값 + 전환
// 단계)이 가리키는 README 절이 정본에 실제 `## ` 절로 있고, 영어 README 에 짝 절이 있는지 잰다 - 제목을 고치면 문구가 없는 절을 가리킨다.
func TestPlaintextRefusalsCiteARealReadmeSection(t *testing.T) {
	bind := auth.JudgeBind(":7420", auth.TLSPolicy{Mode: auth.TLSOff}, auth.ModeAccounts)
	_, perr := auth.ParseTLS(auth.TLSEnv{Mode: string(auth.TLSPlainPrivate)}, auth.ModeTransition)
	if !bind.Refuse || perr == nil {
		t.Fatalf("거절이 아니다: bind %+v · tls %v", bind, perr)
	}
	cite := regexp.MustCompile(`README 「([^」]+)」`)
	for what, msg := range map[string]string{"bind": bind.Reason, "tls": perr.Error()} {
		m := cite.FindStringSubmatch(msg)
		if m == nil || m[1] != selfHostSection["README.ko.md"] {
			t.Errorf("%s 거절이 README 「%s」 를 가리키지 않는다: %s", what, selfHostSection["README.ko.md"], msg)
		}
	}
	for f, head := range selfHostSection {
		if !strings.Contains(readmeBody(t, f), "\n## "+head+"\n") {
			t.Errorf("%s 에 `## %s` 절이 없다", f, head)
		}
	}
}
