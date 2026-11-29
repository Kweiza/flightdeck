package main

import (
	"bytes"
	"context"
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
)

// fd login --invite - (login_invite.go). 서버는 가짜다(기록 서버) - 재는 것은 클라이언트가 무엇을 보내고 · 어디로 안 보내고 · 무엇을
// 화면에 안 찍는가다. 서버의 초대 묶기 · 가입 화면은 서버 쪽 시험이 잰다.

func newInviteToken(t *testing.T) string {
	t.Helper()
	v, err := auth.NewToken(auth.InviteToken)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

// ── 링크 풀기 ─────────────────────────────────────────────────────────────

func TestParseInviteLink(t *testing.T) {
	tok := newInviteToken(t)
	for _, c := range []struct{ link, server string }{
		{"https://fd.example.internal:7420/invite/" + tok, "https://fd.example.internal:7420"},
		{"https://fd.example.internal:7420/invite/" + tok + "/", "https://fd.example.internal:7420"}, // 뒤 슬래시
		{"https://proxy.example/fd/invite/" + tok, "https://proxy.example/fd"},                       // 경로 접두
		{"https://proxy.example/fd/invite/" + tok + "?from=mail", "https://proxy.example/fd"},        // 쿼리는 버린다
		{"https://proxy.example/fd/invite/" + tok + "#top", "https://proxy.example/fd"},              // 조각도
		{"  https://proxy.example/invite/" + tok + "\n", "https://proxy.example"},                    // 앞뒤 공백
		{"https://proxy.example/invite/fd/invite/" + tok, "https://proxy.example/invite/fd"},         // 마지막 /invite/ 가 가른다
		{"HTTP://127.0.0.1:7420/invite/" + tok, "http://127.0.0.1:7420"},                             // 전송 판정은 그 뒤 fd login 이 한다
	} {
		got, err := ParseInviteLink(c.link)
		if err != nil || got.Server != c.server || got.Token != tok {
			t.Errorf("%q: %+v %v, 기대 서버 %q", c.link, got, err, c.server)
		}
	}

	body := strings.TrimPrefix(tok, string(auth.InviteToken))
	for name, link := range map[string]string{
		"비었다":          "",
		"공백뿐":          "   ",
		"토큰만":          tok,
		"체계 없음":        "fd.example.internal/invite/" + tok,
		"토큰이 비었다":      "https://fd.example.internal/invite/",
		"잘린 토큰":        "https://fd.example.internal/invite/" + tok[:20],
		"로그인 코드":       "https://fd.example.internal/invite/" + string(auth.LoginCode) + body,
		"기기 토큰":        "https://fd.example.internal/invite/" + string(auth.DeviceToken) + body,
		"재설정 링크의 토큰":   "https://fd.example.internal/invite/" + string(auth.ResetToken) + body,
		"invite 경로 없음": "https://fd.example.internal/join/" + tok,
		"뒤에 마디가 더":     "https://fd.example.internal/invite/" + tok + "/more",
		"사용자 정보":       "https://someone@fd.example.internal/invite/" + tok,
	} {
		got, err := ParseInviteLink(link)
		if err == nil {
			t.Errorf("%s: 통과했다(%+v)", name, got)
			continue
		}
		if strings.Contains(err.Error(), body[:12]) {
			t.Errorf("%s: 오류에 토큰이 실렸다: %v", name, err)
		}
	}
}

// TestLoginTargetTakesTheServerFromTheInvite 는 fd login 이 갈 주소다: 초대 링크를 주면 그 링크의 주소, 위치 인자와 함께면 거절, 인자 꼴도
// 받는다(안내만 안 한다).
func TestLoginTargetTakesTheServerFromTheInvite(t *testing.T) {
	tok := newInviteToken(t)
	link := "https://fd.example.internal/fd/invite/" + tok
	app := func(stdin string) *App {
		return &App{cli: &Client{URL: "http://127.0.0.1:7420"}, stdin: strings.NewReader(stdin)}
	}
	for _, c := range []struct {
		name, pos, flag string
		invited         bool
		stdin           string
		want            string
		wantInvite      bool
	}{
		{"아무것도 없다", "", "", false, "", "http://127.0.0.1:7420", false},
		{"위치 인자", " https://other.example/ ", "", false, "", "https://other.example", false},
		{"--invite -", "", "-", true, link + "\n", "https://fd.example.internal/fd", true},
		{"--invite <링크>", "", link, true, "", "https://fd.example.internal/fd", true},
	} {
		got, inv, err := app(c.stdin).loginTarget(c.pos, c.flag, c.invited)
		if err != nil || got != c.want || (inv != nil) != c.wantInvite || (inv != nil && inv.Token != tok) {
			t.Errorf("%s: %q %+v %v, 기대 %q", c.name, got, inv, err, c.want)
		}
	}
	for _, c := range []struct{ name, pos, flag, want string }{
		{"위치 인자와 함께", "https://other.example", "-", "함께"},
		{"--invite \"\"", "", "", "빈"},
		{"--invite \" \"", "", " ", "빈"},
	} {
		_, _, err := app(link).loginTarget(c.pos, c.flag, true)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: 거절되지 않았거나 사유가 %q 가 아니다: %v", c.name, c.want, err)
		}
	}
}

// ── --invite - 의 표준 입력 ─────────────────────────────────────────────────────

// TestInviteStdinIsReadBySetupsReader 는 `--invite -` 와 `fd setup --token -` 이 표준 입력을 **같은 함수**로 읽는가다(사본이면 한쪽만
// 고칠 때 어긋난다). 둘의 판정이 같은 입력에 같은 거절을 내는지(값 · 터미널 · 빈 값 · 상한 · 여러 줄)와, 두 판정 함수가 그 함수를 부르는지를
// 함께 잰다.
func TestInviteStdinIsReadBySetupsReader(t *testing.T) {
	tok := newInviteToken(t)
	link := "https://fd.example.internal/invite/" + tok
	notTTY := func(io.Reader) bool { return false }
	viaInvite := func(stdin io.Reader, tty func(io.Reader) bool) (string, error) {
		inv, err := resolveInviteLink("-", stdin, tty)
		return inv.Token, err
	}
	viaSetup := func(stdin io.Reader, tty func(io.Reader) bool) (string, error) {
		return resolveSetupToken(setupTokenInput{Flag: "-", FlagGiven: true, Stdin: stdin, IsTerminal: tty})
	}
	for _, c := range []struct {
		name  string
		stdin func() io.Reader
		tty   func(io.Reader) bool
		want  string // 빈 글이면 통과
	}{
		{"파이프 한 줄", func() io.Reader { return strings.NewReader(link + "\n") }, notTTY, ""},
		{"터미널", func() io.Reader { return failReader{t} }, func(io.Reader) bool { return true }, "터미널"},
		{"판정이 없다", func() io.Reader { return failReader{t} }, nil, "터미널"},
		{"표준 입력이 없다", func() io.Reader { return nil }, notTTY, "표준 입력이 없다"},
		{"빈 값", func() io.Reader { return strings.NewReader(" \n") }, notTTY, "비었다"},
		{"상한", func() io.Reader { return strings.NewReader(link + strings.Repeat("a", maxTokenBytes)) }, notTTY, "너무 길다"},
		{"여러 줄", func() io.Reader { return strings.NewReader(link + "\n" + link + "\n") }, notTTY, "줄이 여럿"},
	} {
		for who, f := range map[string]func(io.Reader, func(io.Reader) bool) (string, error){"--invite -": viaInvite, "--token -": viaSetup} {
			got, err := f(c.stdin(), c.tty)
			switch {
			case c.want == "" && (err != nil || got == ""):
				t.Errorf("%s · %s: 안 통했다: %q %v", who, c.name, got, err)
			case c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want) || !strings.Contains(err.Error(), who)):
				t.Errorf("%s · %s: 거절이 %q · %q 를 안 말한다: %v", who, c.name, c.want, who, err)
			case err != nil && strings.Contains(err.Error(), tok[:12]):
				t.Errorf("%s · %s: 오류에 읽은 값이 실렸다: %v", who, c.name, err)
			}
		}
	}

	// 두 판정 함수가 같은 표준 입력 함수를 부른다(소스로 잰다 - 같은 거절을 내는 사본은 위 표가 못 가른다).
	calls := map[string]bool{}
	fset := token.NewFileSet()
	for _, file := range []string{"setup.go", "login_invite.go"} {
		f, err := parser.ParseFile(fset, file, nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range f.Decls {
			fd, ok := d.(*ast.FuncDecl)
			if !ok || (fd.Name.Name != "resolveSetupToken" && fd.Name.Name != "resolveInviteLink") {
				continue
			}
			ast.Inspect(fd.Body, func(n ast.Node) bool {
				if ce, ok := n.(*ast.CallExpr); ok {
					if id, ok := ce.Fun.(*ast.Ident); ok && id.Name == "readStdinSecret" {
						calls[fd.Name.Name] = true
					}
				}
				return true
			})
		}
	}
	for _, fn := range []string{"resolveSetupToken", "resolveInviteLink"} {
		if !calls[fn] {
			t.Errorf("%s 가 readStdinSecret 을 부르지 않는다 - 표준 입력 읽기의 사본이 생겼다", fn)
		}
	}
}

// ── 명령 길(기록 서버) ─────────────────────────────────────────────────────────

// inviteServer 는 받은 요청을 다 적는 가짜 서버다. route 가 경로마다 답한다(없는 경로는 404).
type inviteServer struct {
	*httptest.Server
	mu   sync.Mutex
	reqs []recordedRequest
}

// Path 는 풀린 경로(r.URL.Path), Wire 는 줄에 실려 온 이스케이프된 꼴(r.URL.EscapedPath) 그대로다 - `%2F` 를 가르는 프록시가 보는 것이 Wire 다.
type recordedRequest struct{ Method, Path, Wire, Body string }

func newInviteServer(t *testing.T, route func(w http.ResponseWriter, r *http.Request, body string)) *inviteServer {
	t.Helper()
	s := &inviteServer{}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		s.mu.Lock()
		s.reqs = append(s.reqs, recordedRequest{r.Method, r.URL.Path, r.URL.EscapedPath(), string(b)})
		s.mu.Unlock()
		route(w, r, string(b))
	}))
	t.Cleanup(s.Close)
	return s
}

func (s *inviteServer) requests() []recordedRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]recordedRequest(nil), s.reqs...)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func deviceCodeBody(bound bool) map[string]any {
	m := map[string]any{"device_code": "poll-secret", "user_code": "BCDF-GHJK", "verification_uri": "/device",
		"expires_at": time.Now().Add(10 * time.Minute).UTC(), "interval_seconds": 1}
	if bound {
		m["invite_bound"] = true
	}
	return m
}

// inviteEnv 는 가짜 홈 · 상태 디렉토리 위의 환경이다 - 운영 설정(~/.flightdeck)을 안 건드린다. FD_URL 은 기록 서버다(기본 주소의 진짜
// 서버를 치지 않는다).
func inviteEnv(t *testing.T, fdURL string) (map[string]string, string) {
	t.Helper()
	home := t.TempDir()
	env := map[string]string{"HOME": home, "FD_STATE_DIR": filepath.Join(home, "state"), "FD_URL": fdURL, "FD_LOG": "error",
		"FD_TIMEOUT": "10s", "FD_PROJECT": "testproj"}
	cfgPath, _ := ConfigPath(envOf(env), home)
	return env, cfgPath
}

// runInviteLogin 은 fd login 을 한 번 돌린다(폴링의 기다림은 없앤다). stdout · stderr 를 함께 낸다.
func runInviteLogin(t *testing.T, env map[string]string, stdin io.Reader, args ...string) (int, string) {
	t.Helper()
	old := loginSleep
	loginSleep = func(context.Context, time.Duration) error { return nil }
	defer func() { loginSleep = old }()
	var out, errb bytes.Buffer
	code := run(append([]string{"login"}, args...), envOf(env), stdin, &out, &errb)
	return code, out.String() + errb.String()
}

func mustNotLeak(t *testing.T, what, got string, secrets ...string) {
	t.Helper()
	for _, s := range secrets {
		if s != "" && strings.Contains(got, s) {
			t.Errorf("%s 에 비밀 원값이 실렸다:\n%s", what, got)
		}
	}
}

// TestLoginInviteBoundPollsAndSaves 는 끝에서 끝이다: 링크(경로 접두 포함)를 표준 입력으로 받아 그 주소에 초대를 실은 기기 코드를 받고,
// 묶였으면 가입 안내를 낸 뒤 지금 흐름대로 폴링해 토큰을 그 origin 에 저장한다. 초대 토큰은 device/code 본문에만 가고 화면에는 없다.
func TestLoginInviteBoundPollsAndSaves(t *testing.T) {
	tok := newInviteToken(t)
	dev, err := auth.NewToken(auth.DeviceToken)
	if err != nil {
		t.Fatal(err)
	}
	var answered atomic.Bool // 첫 폴링은 승인 대기다
	srv := newInviteServer(t, func(w http.ResponseWriter, r *http.Request, body string) {
		switch r.URL.Path {
		case "/fd/api/v1/device/code":
			writeJSON(w, http.StatusCreated, deviceCodeBody(true))
		case "/fd/api/v1/device/token":
			if !answered.Swap(true) {
				writeJSON(w, http.StatusConflict, map[string]any{"error": map[string]string{"code": "authorization_pending", "message": "아직"}})
				return
			}
			writeJSON(w, http.StatusOK, map[string]string{"token": dev, "machine_id": "dev-1", "account_id": "acc-1", "login": "kim", "name": "host"})
		default:
			http.NotFound(w, r)
		}
	})
	env, cfgPath := inviteEnv(t, srv.URL)
	code, out := runInviteLogin(t, env, strings.NewReader(srv.URL+"/fd/invite/"+tok+"\n"), "--invite", "-")
	if code != 0 {
		t.Fatalf("로그인 실패(%d):\n%s", code, out)
	}
	mustContain(t, "안내", out, "BCDF-GHJK", "함께 승인할 기기", srv.URL+"/fd/device", "로그인했다")
	mustNotLeak(t, "화면", out, tok, dev, "poll-secret")

	var sawInvite, polled int
	for _, r := range srv.requests() {
		var b map[string]string
		_ = json.Unmarshal([]byte(r.Body), &b)
		switch r.Path {
		case "/fd/api/v1/device/code":
			if b["invite"] == tok {
				sawInvite++
			}
		case "/fd/api/v1/device/token":
			polled++
			if strings.Contains(r.Body, tok) {
				t.Errorf("폴링 본문에 초대 토큰이 실렸다: %s", r.Body)
			}
		}
	}
	if sawInvite != 1 || polled != 2 {
		t.Fatalf("기기 코드 요청의 초대 %d건 · 폴링 %d건 - 1 · 2 여야 한다: %+v", sawInvite, polled, srv.requests())
	}
	st, found, _ := LoadToken(cfgPath, DefaultServerName)
	origin, _ := OriginOf(srv.URL)
	if !found || st.Token != dev || st.Origin != origin || st.DeviceID != "dev-1" {
		t.Fatalf("받은 토큰을 그 origin 에 저장하지 않았다: %+v (found=%v)", st, found)
	}
	cfg, _, _ := LoadConfig(cfgPath)
	if i := cfg.Server(DefaultServerName); i < 0 || cfg.Servers[i].URL != srv.URL+"/fd" {
		t.Fatalf("서버 항목이 링크의 주소(접두 포함)가 아니다: %+v", cfg.Servers)
	}
	mustNotLeak(t, "설정 디렉토리", listDir(t, filepath.Dir(cfgPath)), tok)
}

// TestLoginInviteStopsOnAnOldServer 는 초대를 모르는 옛 서버(invite_bound 없음)에서 선다는 것이다 - 그 코드를 승인해도 가입이 아니다.
// 폴링하지 않고 아무것도 저장하지 않으며, 안내는 서버 주소만 싣는다.
func TestLoginInviteStopsOnAnOldServer(t *testing.T) {
	tok := newInviteToken(t)
	srv := newInviteServer(t, func(w http.ResponseWriter, r *http.Request, body string) {
		if r.URL.Path == "/api/v1/device/code" {
			writeJSON(w, http.StatusCreated, deviceCodeBody(false))
			return
		}
		http.NotFound(w, r)
	})
	env, cfgPath := inviteEnv(t, srv.URL)
	code, out := runInviteLogin(t, env, strings.NewReader(srv.URL+"/invite/"+tok), "--invite", "-")
	if code == 0 {
		t.Fatalf("옛 서버인데 로그인이 성공했다:\n%s", out)
	}
	mustContain(t, "옛 서버 안내", out, "초대 로그인을 모른다", "fd login "+srv.URL+" ")
	mustNotLeak(t, "화면", out, tok, "poll-secret")
	for _, r := range srv.requests() {
		if r.Path == "/api/v1/device/token" {
			t.Fatalf("옛 서버에서 폴링했다: %+v", srv.requests())
		}
	}
	if _, found, _ := LoadToken(cfgPath, DefaultServerName); found {
		t.Fatal("옛 서버에서 선 로그인이 토큰 파일을 남겼다")
	}
}

// TestLoginInviteShowsTheRefusal 는 404 invite_refused 면 이 CLI 의 문장으로 까닭과 상태 수를 보이고 선다는 것이다. 서버 문장 ·
// 코드는 싣지 않는다 - 초대를 실은 요청이다(deviceCodeFailure).
func TestLoginInviteShowsTheRefusal(t *testing.T) {
	tok := newInviteToken(t)
	srv := newInviteServer(t, func(w http.ResponseWriter, r *http.Request, body string) {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": map[string]string{
			"code": "invite_refused", "message": "이 초대 링크는 쓸 수 없다", "request_id": "req-1"}})
	})
	env, _ := inviteEnv(t, srv.URL)
	code, out := runInviteLogin(t, env, strings.NewReader(srv.URL+"/invite/"+tok), "--invite", "-")
	if code == 0 {
		t.Fatalf("거절된 초대로 로그인이 성공했다:\n%s", out)
	}
	mustContain(t, "거절 안내", out, "초대를 받지 않았다", "상태 404")
	mustNotLeak(t, "화면", out, tok, "이 초대 링크는 쓸 수 없다")
	if n := len(srv.requests()); n != 1 {
		t.Fatalf("거절 뒤에도 요청을 보냈다(%d건): %+v", n, srv.requests())
	}
}

// TestLoginInviteHidesATokenTheServerEchoes 는 서버가 받은 초대 링크를 오류 글에 되비춰도 화면에 원값이 안 남는다는 것이다.
func TestLoginInviteHidesATokenTheServerEchoes(t *testing.T) {
	tok := newInviteToken(t)
	for _, status := range []int{http.StatusNotFound, http.StatusBadGateway} {
		srv := newInviteServer(t, func(w http.ResponseWriter, r *http.Request, body string) {
			var req map[string]string
			_ = json.Unmarshal([]byte(body), &req)
			code := "invite_refused"
			if status != http.StatusNotFound {
				code = "upstream"
			}
			writeJSON(w, status, map[string]any{"error": map[string]string{
				"code": code, "message": "받은 초대 " + req["invite"] + " 를 못 썼다", "request_id": "req-1"}})
		})
		env, _ := inviteEnv(t, srv.URL)
		code, out := runInviteLogin(t, env, strings.NewReader(srv.URL+"/invite/"+tok), "--invite", "-")
		if code == 0 {
			t.Fatalf("%d 거절로 로그인이 성공했다:\n%s", status, out)
		}
		// 서버 글은 싣지 않고 상태만 남긴다(초대를 실은 요청이다).
		mustContain(t, "되비친 거절", out, "상태 "+strconv.Itoa(status))
		mustNotLeak(t, "되비친 거절의 화면", out, tok, tok[len(auth.InviteToken):], "받은 초대")
	}
}

// TestLoginInviteHidesAnEscapedEcho 는 되비친 토큰이 어떤 꼴(접두 · 몸통 일부의 JSON 이스케이프 · HTML 엔티티, 코드 칸)로 와도 화면에
// 안 남는다는 것이다 - 초대를 실은 요청의 실패는 서버 글을 싣지 않는다(deviceCodeFailure).
func TestLoginInviteHidesAnEscapedEcho(t *testing.T) {
	tok := newInviteToken(t)
	body := tok[len(auth.InviteToken):]
	for _, c := range []struct {
		status   int
		raw, loc string
	}{
		{http.StatusNotFound, `{"error":{"code":"invite_refused","message":"받은 초대 fdi\u005f` + body + ` 를 못 썼다"}}`, ""},
		{http.StatusBadRequest, `{"error":{"code":"bad","message":"받은 초대 fdi\u005f` + body + `"}}`, ""},
		{http.StatusBadGateway, `<p>fdi&#95;` + body + `</p>`, ""},
		// 몸통 가운데 한 글자만 엔티티 · 이스케이프로 적으면 어떤 글자 맞추기 가림도 비켜 간다 - 서버 글을 아예 싣지 않아야 선다.
		{http.StatusBadGateway, `<p>fdi&#95;` + body[:6] + `&#` + strconv.Itoa(int(body[6])) + `;` + body[7:] + `</p>`, ""},
		{http.StatusNotFound, `{"error":{"code":"invite_refused","message":"` + body[:6] + `\u00` + strconv.FormatInt(int64(body[6]), 16) + body[7:] + `"}}`, ""},
		// 코드 칸에 실어 와도 싣지 않는다(코드도 서버 글이다).
		{http.StatusBadRequest, `{"error":{"code":"fdi\u005f` + body + `"}}`, ""},
		// 못 읽는 Location 은 Go 의 전송 층이 오류 글에 그대로 인용한다(본문이 아니어도 서버가 고른 글이다).
		{http.StatusFound, "", "%zz" + body},
		// 다른 출처로의 리다이렉트는 따라가지 않고 거절하는데, 그 거절 글의 대상 호스트도 서버가 고른 글이다.
		{http.StatusTemporaryRedirect, "", "https://" + body + ".example.invalid/x"},
	} {
		srv := newInviteServer(t, func(w http.ResponseWriter, r *http.Request, _ string) {
			if c.loc != "" {
				w.Header().Set("Location", c.loc)
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(c.status)
			_, _ = io.WriteString(w, c.raw)
		})
		env, _ := inviteEnv(t, srv.URL)
		code, out := runInviteLogin(t, env, strings.NewReader(srv.URL+"/invite/"+tok), "--invite", "-")
		if code == 0 {
			t.Fatalf("%d 거절로 로그인이 성공했다:\n%s", c.status, out)
		}
		mustNotLeak(t, "이스케이프로 되비친 거절의 화면", out, tok, body, body[:6], body[7:])
	}
	// 풀어 낸 오류 글의 가림은 그 자체로도 선다(보낸 비밀을 모르는 다른 명령의 오류도 이 길을 탄다).
	e := parseAPIError(http.StatusNotFound, "/x", []byte(`{"error":{"code":"c","message":"fdi\u005f`+body+`","guidance":"fdr\u005f`+body+`"}}`))
	mustNotLeak(t, "풀어 낸 오류 글", e.Error(), body)
}

// TestLoginInviteRefusesBeforeSending 은 서버에 묻기 전의 거절이다: 터미널 표준 입력(실제 판정 readerIsTerminal 을 문자 장치로 탄다) ·
// 서버 주소 인자와 함께 · 빈 값 · 루프백 아닌 평문 http. 어느 것도 서버에 닿지 않는다.
func TestLoginInviteRefusesBeforeSending(t *testing.T) {
	tok := newInviteToken(t)
	srv := newInviteServer(t, func(w http.ResponseWriter, r *http.Request, body string) { http.NotFound(w, r) })
	env, _ := inviteEnv(t, srv.URL)
	dev, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer dev.Close()
	link := srv.URL + "/invite/" + tok
	for _, c := range []struct {
		name  string
		stdin io.Reader
		args  []string
		want  string
	}{
		{"터미널 표준 입력", dev, []string{"--invite", "-"}, "터미널"},
		{"주소 인자 먼저", strings.NewReader(link), []string{srv.URL, "--invite", "-"}, "함께"},
		{"주소 인자 나중", strings.NewReader(link), []string{"--invite", "-", srv.URL}, "함께"},
		{"빈 값", strings.NewReader(link), []string{"--invite", ""}, "빈"},
		{"원격 평문 http", strings.NewReader("http://fd.example.internal:7420/invite/" + tok), []string{"--invite", "-"}, "평문 http"},
	} {
		code, out := runInviteLogin(t, env, c.stdin, c.args...)
		if code == 0 || !strings.Contains(out, c.want) {
			t.Errorf("%s: 거절되지 않았거나 사유가 %q 가 아니다(%d):\n%s", c.name, c.want, code, out)
		}
		mustNotLeak(t, c.name, out, tok)
	}
	if reqs := srv.requests(); len(reqs) != 0 {
		t.Fatalf("보내기 전에 거절해야 하는데 서버에 닿았다: %+v", reqs)
	}
}

// TestLoginInviteDoesNotFollowCrossOriginRedirects 는 초대를 실은 요청이 다른 출처로 리다이렉트되면 따라가지 않는다는 것이다(checkRedirect).
// 307 · 308 은 본문을 그대로 다시 보낸다 - 같은 출처로의 307 이 초대를 다시 싣는 것을 대조로 먼저 재서, 다른 출처의 서버가 받은 요청 0건이
// 「따라가지 않았다」의 증거가 되게 한다.
func TestLoginInviteDoesNotFollowCrossOriginRedirects(t *testing.T) {
	tok := newInviteToken(t)
	other := newInviteServer(t, func(w http.ResponseWriter, r *http.Request, body string) {
		writeJSON(w, http.StatusCreated, deviceCodeBody(true))
	})
	var status atomic.Int32 // 0 이면 대조(같은 출처)
	first := newInviteServer(t, func(w http.ResponseWriter, r *http.Request, body string) {
		switch r.URL.Path {
		case "/api/v1/device/code":
			loc := other.URL + r.URL.Path
			st := int(status.Load())
			if st == 0 {
				loc, st = "/moved", http.StatusTemporaryRedirect // 대조: 같은 출처
			}
			w.Header().Set("Location", loc)
			w.WriteHeader(st)
		case "/moved":
			writeJSON(w, http.StatusCreated, deviceCodeBody(false))
		default:
			http.NotFound(w, r)
		}
	})
	env, _ := inviteEnv(t, first.URL)
	link := first.URL + "/invite/" + tok

	// 대조: 같은 출처의 307 은 따라가고 본문(초대)을 다시 보낸다.
	runInviteLogin(t, env, strings.NewReader(link), "--invite", "-")
	resent := false
	for _, r := range first.requests() {
		resent = resent || (r.Path == "/moved" && r.Method == http.MethodPost && strings.Contains(r.Body, tok))
	}
	if !resent {
		t.Fatalf("대조가 안 섰다 - 같은 출처의 307 이 초대를 다시 보내지 않았다: %+v", first.requests())
	}

	for _, st := range []int{http.StatusFound, http.StatusTemporaryRedirect, http.StatusPermanentRedirect} {
		status.Store(int32(st))
		code, out := runInviteLogin(t, env, strings.NewReader(link), "--invite", "-")
		if code == 0 || !strings.Contains(out, "리다이렉트") {
			t.Errorf("%d: 다른 출처 리다이렉트에서 서지 않았거나 사유가 없다(%d):\n%s", st, code, out)
		}
		mustNotLeak(t, "화면", out, tok)
		if reqs := other.requests(); len(reqs) != 0 {
			t.Fatalf("%d: 다른 출처의 서버가 요청 %d건을 받았다(초대 실림 %v)", st, len(reqs), strings.Contains(reqs[0].Body, tok))
		}
	}
}

// TestInviteLoginCarriesProofOnlyToTheStoredBasePath 는 초대 로그인이 저장된 기기 토큰(proof) · 기기 id 를 그 항목의 주소와 **기준
// 경로까지** 같은 링크에만 싣는다는 것이다(막음: 출처만 맞대어, 같은 호스트의 다른 기준 경로 서비스가 이 기기의 토큰을 받았다).
// 판정은 아웃박스 묶음과 같은 함수(OutboxBinding)다 - 끝의 / 는 같은 자리다.
func TestInviteLoginCarriesProofOnlyToTheStoredBasePath(t *testing.T) {
	dev, err := auth.NewToken(auth.DeviceToken)
	if err != nil {
		t.Fatal(err)
	}
	srv := newInviteServer(t, func(w http.ResponseWriter, r *http.Request, _ string) {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": map[string]string{"code": "invite_refused", "message": "없다"}})
	})
	for _, c := range []struct {
		link      string
		wantProof bool
	}{
		{srv.URL + "/a/invite/", true},
		{srv.URL + "/a/./invite/", true},
		{srv.URL + "/b/invite/", false},
		{srv.URL + "/invite/", false},
		{srv.URL + "/a/b/invite/", false},
	} {
		env, cfgPath := inviteEnv(t, srv.URL+"/a")
		origin, _ := OriginOf(srv.URL)
		if _, err := UpdateConfig(cfgPath, func(cfg *Config) error {
			if err := SaveToken(cfgPath, DefaultServerName, StoredToken{Origin: origin, Token: dev, DeviceID: "m-stored"}); err != nil {
				return err
			}
			*cfg = UpsertServer(*cfg, ServerEntry{Name: DefaultServerName, URL: srv.URL + "/a", DeviceID: "m-stored"})
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		before := len(srv.requests())
		if code, out := runInviteLogin(t, env, strings.NewReader(c.link+newInviteToken(t)), "--invite", "-"); code == 0 {
			t.Fatalf("%s: 거절된 초대로 로그인이 성공했다:\n%s", c.link, out)
		}
		reqs := srv.requests()[before:]
		if len(reqs) != 1 || !strings.HasSuffix(reqs[0].Path, "/api/v1/device/code") {
			t.Fatalf("%s: 요청 %+v - 기기 코드 요청 하나여야 한다", c.link, reqs)
		}
		var body map[string]string
		_ = json.Unmarshal([]byte(reqs[0].Body), &body)
		if got := body["proof"] == dev; got != c.wantProof {
			t.Errorf("%s: proof 를 실었는가 %v - %v 여야 한다(저장된 기준 경로 /a)", c.link, got, c.wantProof)
		}
		if got := body["machine_hint"] == "m-stored"; got != c.wantProof {
			t.Errorf("%s: 저장된 기기 id 를 힌트로 냈는가 %v - %v 여야 한다", c.link, got, c.wantProof)
		}
	}
}

// TestLoginExchangeFailureShowsOnlyTheCLIsWords 는 기기 토큰 교환의 실패가 이 CLI 의 고정 문구 + 상태 수만 낸다는 것이다(막음: 서버 ·
// 전송 층의 글을 그대로 찍어, 폴링 비밀을 되비친 글이 화면 · 로그에 남았다). 아는 거절 코드는 그 문구, 모르는 것은 한 문장이다.
func TestLoginExchangeFailureShowsOnlyTheCLIsWords(t *testing.T) {
	poll, err := auth.NewToken(auth.DeviceCode)
	if err != nil {
		t.Fatal(err)
	}
	body := poll[len(auth.DeviceCode):]
	for _, c := range []struct {
		status int
		code   string
		want   string
	}{
		{http.StatusNotFound, "device_code_unknown", "서버가 이 기기 코드를 모른다"},
		{http.StatusGone, "device_code_expired", "만료됐다"},
		{http.StatusForbidden, "account_disabled", "승인한 계정이 꺼져 있다"},
		{http.StatusBadRequest, "fdc\\u005f" + body, "기기 토큰으로 바꾸지 못했다"},
		{http.StatusInternalServerError, "internal", "기기 토큰으로 바꾸지 못했다"},
	} {
		srv := newInviteServer(t, func(w http.ResponseWriter, r *http.Request, _ string) {
			switch {
			case strings.HasSuffix(r.URL.Path, "/device/code"):
				m := deviceCodeBody(false)
				m["device_code"] = poll
				writeJSON(w, http.StatusCreated, m)
			default:
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(c.status)
				_, _ = io.WriteString(w, `{"error":{"code":"`+c.code+`","message":"되비친 글 fdc\u005f`+body+`","guidance":"`+
					body[:6]+`\u00`+strconv.FormatInt(int64(body[6]), 16)+body[7:]+`"}}`)
			}
		})
		env, _ := inviteEnv(t, srv.URL)
		code, out := runInviteLogin(t, env, strings.NewReader(""))
		if code == 0 {
			t.Fatalf("%d 거절로 로그인이 성공했다:\n%s", c.status, out)
		}
		mustContain(t, "교환 거절", out, c.want, "상태 "+strconv.Itoa(c.status))
		mustNotLeak(t, "교환 거절의 화면", out, poll, body, body[:6], body[7:], "되비친 글")
	}
}

// storeDeviceToken 은 서버 항목 default 를 주소 entryURL 과 그 출처에 묶인 기기 토큰(proof) · 기기 id 로 둔다.
func storeDeviceToken(t *testing.T, cfgPath, entryURL, tok, deviceID string) {
	t.Helper()
	origin, _ := OriginOf(entryURL)
	if _, err := UpdateConfig(cfgPath, func(cfg *Config) error {
		if err := SaveToken(cfgPath, DefaultServerName, StoredToken{Origin: origin, Token: tok, DeviceID: deviceID}); err != nil {
			return err
		}
		*cfg = UpsertServer(*cfg, ServerEntry{Name: DefaultServerName, URL: entryURL, DeviceID: deviceID})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// TestInviteLoginSendsProofOnlyToTheStoredAddress 는 초대 로그인이 proof 를 실으면 기기 코드 요청 · 교환을 **저장된 항목의 주소**로만
// 보낸다는 것이다(막음: 판정은 정리한 기준 경로로 맞대고 요청은 링크의 원래 경로로 보내, `%2F` 를 가르는 프록시 뒤에서는 판정을 지난
// 링크가 다른 서비스로 그 토큰을 보냈다). 링크에서는 초대 토큰만 꺼낸다 - 줄에 실린 경로(Wire)로 재고, 항목 주소도 링크의 꼴로 안 덮는다.
func TestInviteLoginSendsProofOnlyToTheStoredAddress(t *testing.T) {
	dev, err := auth.NewToken(auth.DeviceToken)
	if err != nil {
		t.Fatal(err)
	}
	fresh, err := auth.NewToken(auth.DeviceToken)
	if err != nil {
		t.Fatal(err)
	}
	srv := newInviteServer(t, func(w http.ResponseWriter, r *http.Request, _ string) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/api/v1/device/code"):
			writeJSON(w, http.StatusCreated, deviceCodeBody(true))
		case strings.HasSuffix(r.URL.Path, "/api/v1/device/token"):
			writeJSON(w, http.StatusOK, map[string]string{"token": fresh, "machine_id": "m-stored", "login": "kim", "name": "host"})
		default:
			http.NotFound(w, r)
		}
	})
	stored := srv.URL + "/other"
	for _, base := range []string{
		"/a%2F..%2Fother", // 정리하면 /other - 이스케이프를 가르는 프록시에는 /a 아래다
		"/other/x/..",
		"/other/.",
		"/other", // 대조: 꼴이 같아도 같은 자리로 간다
	} {
		env, cfgPath := inviteEnv(t, stored)
		storeDeviceToken(t, cfgPath, stored, dev, "m-stored")
		link := srv.URL + base + "/invite/" + newInviteToken(t)
		before := len(srv.requests())
		code, out := runInviteLogin(t, env, strings.NewReader(link), "--invite", "-")
		if code != 0 {
			t.Fatalf("%s: 로그인 실패(%d):\n%s", base, code, out)
		}
		var proofs int
		for _, r := range srv.requests()[before:] {
			if r.Wire != "/other/api/v1/device/code" && r.Wire != "/other/api/v1/device/token" {
				t.Errorf("%s: 저장된 주소(/other) 밖의 경로 %q 로 요청이 나갔다(proof 실림 %v)", base, r.Wire, strings.Contains(r.Body, dev))
			}
			if strings.Contains(r.Body, dev) {
				proofs++
			}
		}
		if proofs != 2 {
			t.Errorf("%s: proof 를 실은 요청 %d건 - 기기 코드 요청 · 교환 2건이어야 한다(대조가 안 섰다)", base, proofs)
		}
		cfg, _, _ := LoadConfig(cfgPath)
		if i := cfg.Server(DefaultServerName); i < 0 || cfg.Servers[i].URL != stored {
			t.Errorf("%s: 서버 항목의 주소가 저장된 주소가 아니다(링크의 꼴로 덮었다): %+v", base, cfg.Servers)
		}
		if base != "/other" && strings.Contains(out, base) {
			t.Errorf("%s: 안내가 링크의 주소를 서버 주소로 찍었다:\n%s", base, out)
		}
	}
}

// TestLoginProofDoesNotFollowRedirectsOutsideTheBase 는 proof 를 실은 요청(초대 로그인 · 주소 로그인의 기기 코드 요청 · 교환)이 같은
// 출처라도 저장된 기준 경로 밖으로 가는 리다이렉트를 따라가지 않는다는 것이다 - 307 · 308 은 본문(proof)을 다시 보낸다. 기준 경로 안의
// 리다이렉트는 따라간다(대조).
func TestLoginProofDoesNotFollowRedirectsOutsideTheBase(t *testing.T) {
	dev, err := auth.NewToken(auth.DeviceToken)
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var at, loc string // 리다이렉트를 낼 자리(device/code · device/token)와 그 Location
	var status int
	srv := newInviteServer(t, func(w http.ResponseWriter, r *http.Request, _ string) {
		mu.Lock()
		redirectAt, location, st := at, loc, status
		mu.Unlock()
		if r.URL.EscapedPath() == "/a/api/v1/device/"+redirectAt {
			w.Header().Set("Location", location)
			w.WriteHeader(st)
			return
		}
		switch {
		case strings.HasSuffix(r.URL.Path, "/device/code"):
			writeJSON(w, http.StatusCreated, deviceCodeBody(true))
		case strings.HasSuffix(r.URL.Path, "/device/token"):
			writeJSON(w, http.StatusOK, map[string]string{"token": dev, "machine_id": "m-stored", "login": "kim", "name": "host"})
		default:
			http.NotFound(w, r)
		}
	})
	stored := srv.URL + "/a"
	type flow struct {
		name  string
		stdin func() string
		args  []string
	}
	flows := []flow{
		{"초대", func() string { return stored + "/invite/" + newInviteToken(t) }, []string{"--invite", "-"}},
		{"주소", func() string { return "" }, []string{stored}},
	}
	followed := func(reqs []recordedRequest) []string {
		var off []string
		for _, r := range reqs {
			if r.Wire != "/a/api/v1/device/code" && r.Wire != "/a/api/v1/device/token" {
				off = append(off, r.Wire)
			}
		}
		return off
	}
	for _, f := range flows {
		for _, step := range []string{"code", "token"} {
			// 대조: 기준 경로 안의 307 은 따라가고 proof 를 다시 보낸다.
			mu.Lock()
			at, loc, status = step, "/a/moved/device/"+step, http.StatusTemporaryRedirect
			mu.Unlock()
			env, cfgPath := inviteEnv(t, stored)
			storeDeviceToken(t, cfgPath, stored, dev, "m-stored")
			before := len(srv.requests())
			runInviteLogin(t, env, strings.NewReader(f.stdin()), f.args...)
			resent := false
			for _, r := range srv.requests()[before:] {
				resent = resent || (r.Wire == "/a/moved/device/"+step && strings.Contains(r.Body, dev))
			}
			if !resent {
				t.Fatalf("%s · %s: 대조가 안 섰다 - 기준 경로 안의 307 이 proof 를 다시 보내지 않았다: %+v", f.name, step, srv.requests()[before:])
			}

			for _, target := range []string{
				"/b/api/v1/device/" + step,
				"/a/../b/api/v1/device/" + step,
				"/a/%2E%2E/b/api/v1/device/" + step,
				"/a%2F..%2Fb/api/v1/device/" + step,
				"/ab/api/v1/device/" + step,
			} {
				for _, st := range []int{http.StatusTemporaryRedirect, http.StatusPermanentRedirect} {
					mu.Lock()
					at, loc, status = step, target, st
					mu.Unlock()
					env, cfgPath := inviteEnv(t, stored)
					storeDeviceToken(t, cfgPath, stored, dev, "m-stored")
					before := len(srv.requests())
					code, out := runInviteLogin(t, env, strings.NewReader(f.stdin()), f.args...)
					if code == 0 || !strings.Contains(out, "리다이렉트") {
						t.Errorf("%s · %s · %d %s: 기준 경로 밖 리다이렉트에서 서지 않았거나 사유가 없다(%d):\n%s", f.name, step, st, target, code, out)
					}
					if off := followed(srv.requests()[before:]); len(off) != 0 {
						t.Errorf("%s · %s · %d %s: 리다이렉트를 따라가 기준 경로 밖에 요청 %d건(%v) - proof 가 실렸다", f.name, step, st, target, len(off), off)
					}
					mustNotLeak(t, "화면", out, dev)
				}
			}
		}
	}
}
