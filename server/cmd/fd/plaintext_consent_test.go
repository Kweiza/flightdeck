package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/api"
	"github.com/kweiza/flightdeck/internal/auth"
)

// 평문 동의 - 루프백 밖 평문 http 서버에 비밀을 싣기 전 이 기기가 그 주소 하나에 한 허락(fd login · fd setup), 그 허락의 기록
// (plaintext-consent.json), 연결마다의 범위 판정(plaintextDial), fd doctor 의 무자격증명 /healthz.
//
// 시험의 원격 평문 서버는 이름(plainHost)으로 적은 루프백 밖 주소다 - 그 이름은 평문 동의 클라이언트의 해석 자리(plaintextLookup)에서만
// 시험 서버(127.0.0.1)로 풀린다. 동의가 없는 클라이언트는 그 이름을 풀지 못하므로, 서버가 받은 요청 0건은 「보내기 전에 섰다」의 증거다.

const plainHost = "fd.plain.test"

// lookupTo 는 평문 동의 클라이언트의 이름 해석을 표 하나로 바꾼다(표에 없는 이름은 못 푼다). 끝나면 되돌린다.
func lookupTo(t *testing.T, table map[string][]string) *lookupLog {
	t.Helper()
	log := &lookupLog{}
	old := plaintextLookup
	plaintextLookup = func(_ context.Context, host string) ([]netip.Addr, error) {
		log.add(host)
		ips, ok := table[host]
		if !ok {
			return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
		}
		var out []netip.Addr
		for _, s := range ips {
			out = append(out, netip.MustParseAddr(s))
		}
		return out, nil
	}
	t.Cleanup(func() { plaintextLookup = old })
	return log
}

type lookupLog struct {
	mu    sync.Mutex
	hosts []string
}

func (l *lookupLog) add(h string) { l.mu.Lock(); l.hosts = append(l.hosts, h); l.mu.Unlock() }

// plainURLOf 는 시험 서버를 이름으로 적은 원격 평문 주소다(포트는 그 서버의 것).
func plainURLOf(t *testing.T, srv *httptest.Server, host string) string {
	t.Helper()
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	return "http://" + net.JoinHostPort(host, u.Port())
}

// consentTerminalIs 는 표준 입력을 터미널로 볼지를 정한다(묻는 화면의 갈래). 끝나면 되돌린다.
func consentTerminalIs(t *testing.T, yes bool) {
	t.Helper()
	old := consentTerminal
	consentTerminal = func(io.Reader) bool { return yes }
	t.Cleanup(func() { consentTerminal = old })
}

// readConsentFile 은 plaintext-consent.json 을 그대로 읽는다(없으면 found 거짓).
func readConsentFile(t *testing.T, cfgPath string) (plaintextFile, bool) {
	t.Helper()
	b, err := os.ReadFile(PlaintextConsentPath(cfgPath))
	if os.IsNotExist(err) {
		return plaintextFile{}, false
	}
	if err != nil {
		t.Fatal(err)
	}
	var pf plaintextFile
	if err := json.Unmarshal(b, &pf); err != nil {
		t.Fatalf("평문 동의 파일을 못 읽었다: %v\n%s", err, b)
	}
	return pf, true
}

// ── 순수 판정 ────────────────────────────────────────────────────────────────

func TestPlaintextKey(t *testing.T) {
	for _, c := range []struct {
		raw, want string
		ok        bool
	}{
		{"http://10.0.0.5:7420", "http://10.0.0.5:7420", true},
		{"http://10.0.0.5", "http://10.0.0.5:80", true}, // 포트는 늘 적는다
		{"HTTP://FD.Example.Internal:7420/", "http://fd.example.internal:7420", true},
		{" http://10.0.0.5:7420/fd/ ", "http://10.0.0.5:7420/fd", true},
		{"http://[fd00::1]:7420", "http://[fd00::1]:7420", true},
		{"http://198.51.100.7:7420", "http://198.51.100.7:7420", true}, // 공인 주소도 꼴은 선다 - 연결이 범위 밖이라 거절한다(plaintextDial)
		{"https://10.0.0.5:7420", "", false},
		{"http://127.0.0.1:7420", "", false},
		{"http://localhost:7420", "", false},
		{"http://[::1]:7420", "", false},
		{"http://bücher.example:7420", "", false},   // 전송 층이 다른 꼴(IDNA)로 잇는 이름에는 동의를 안 적는다
		{"http://[fe80::1%25eth0]:7420", "", false}, // 영역 붙은 IPv6 는 그 꼴로 다시 못 읽는다
		{"http://10.0.0.5:7420/%66d", "http://10.0.0.5:7420/%66d", true},
		{"http://u:p@10.0.0.5:7420", "", false}, // 사용자 정보 · 쿼리 · 프래그먼트가 붙은 주소는 서버 주소가 아니다(ServerURLShapeRefusal)
		{"http://10.0.0.5:7420?x=1", "", false},
		{"http://10.0.0.5:7420/#f", "", false},
		{"ftp://10.0.0.5", "", false},
		{"10.0.0.5:7420", "", false},
		{"", "", false},
	} {
		got, ok := PlaintextKey(c.raw)
		if got != c.want || ok != c.ok {
			t.Errorf("PlaintextKey(%q) = %q, %v - %q, %v 여야 한다", c.raw, got, ok, c.want, c.ok)
		}
		// 저장한 꼴을 다시 넣어도 같은 꼴이다(설정 파일 왕복 · --allow-http-to 에 그 꼴을 그대로 줘도 맞는다).
		if again, aok := PlaintextKey(got); ok && (!aok || again != got) {
			t.Errorf("PlaintextKey 가 왕복하지 않는다: %q → %q → %q, %v", c.raw, got, again, aok)
		}
	}
	if !NeedsPlaintextConsent("http://bücher.example:7420") {
		t.Error("ASCII 아닌 이름도 원격 평문이다 - 동의를 못 적을 뿐 늘 거절이어야 한다")
	}
	if why := CredentialTransportRefusal("http://user:hunter2@bücher.example:7420", true, Credential{}, false, ""); why == "" || strings.Contains(why, "hunter2") {
		t.Errorf("적을 수 없는 주소의 거절이 없거나 사용자 정보를 실었다: %q", why)
	}
}

// TestPromptPlaintextAcceptsOnlyYes 는 묻는 화면이 그 주소를 그대로 보이고, y · yes 만 허락으로 읽는다는 것이다(빈 줄 · 그 밖은 거절,
// 한 바이트도 못 읽은 EOF 는 답 없음 - 사람이 거절한 것이 아니다). 한 줄만 읽는다.
func TestPromptPlaintextAcceptsOnlyYes(t *testing.T) {
	for _, c := range []struct {
		in   string
		want plaintextAnswer
	}{{"y\n", answerYes}, {"YES\n", answerYes}, {" y \n", answerYes}, {"\n", answerNo}, {"", answerNone}, {"n\n", answerNo},
		{"yy\n", answerNo}, {"no\ny\n", answerNo}, {"n", answerNo}} {
		var out strings.Builder
		in := strings.NewReader(c.in)
		got := promptPlaintext(&out, in, "http://10.0.0.5:7420")
		if got != c.want {
			t.Errorf("답 %q: 허락 %v 여야 하는데 %v", c.in, c.want, got)
		}
		mustContain(t, "묻는 화면", out.String(), "암호화 없는 평문 http 다: http://10.0.0.5:7420", "[y/N]")
	}
	in := strings.NewReader("y\nrest")
	promptPlaintext(io.Discard, in, "http://10.0.0.5:7420")
	if rest, _ := io.ReadAll(in); string(rest) != "rest" {
		t.Fatalf("한 줄 뒤를 삼켰다: 남은 %q", rest)
	}
}

// TestAskPlaintextOrder 는 관문의 차례다: 플래그(글자 그대로 같은 주소만) → 동의가 필요 없는 주소 → 기록된 동의 → 옛 탈출구(묻지도
// 적지도 않는다) → 터미널이면 묻는다 → 아니면 거절.
func TestAskPlaintextOrder(t *testing.T) {
	const target = "http://10.0.0.5:7420"
	a := &App{cli: &Client{}, stdin: strings.NewReader("")}
	consentTerminalIs(t, false)

	if got, err := a.askPlaintext(io.Discard, Config{}, target, target+"/", true); err != nil || got != (plaintextAsk{Consent: target, Record: true}) {
		t.Fatalf("같은 주소의 플래그를 안 받았다: %+v %v", got, err)
	}
	for _, flag := range []string{"", "http://10.0.0.5:7421", "http://10.0.0.6:7420", "http://10.0.0.5:7420/fd", "https://10.0.0.5:7420"} {
		if got, err := a.askPlaintext(io.Discard, Config{}, target, flag, true); err == nil {
			t.Errorf("다른 주소의 플래그 %q 를 받았다: %+v", flag, got)
		}
	}
	if _, err := a.askPlaintext(io.Discard, Config{}, "https://10.0.0.5:7420", "https://10.0.0.5:7420", true); err == nil ||
		!strings.Contains(err.Error(), "빼라") {
		t.Errorf("https 주소에 준 플래그를 말없이 받았다: %v", err)
	}
	if got, err := a.askPlaintext(io.Discard, Config{}, "http://127.0.0.1:7420", "", false); err != nil || got != (plaintextAsk{}) {
		t.Errorf("루프백에 동의를 물었다: %+v %v", got, err)
	}
	cfg := WithPlaintextConsent(Config{Servers: []ServerEntry{{Name: "lan", URL: target}}}, "lan", target, time.Now())
	if got, err := a.askPlaintext(io.Discard, cfg, target, "", false); err != nil || got != (plaintextAsk{Consent: target}) {
		t.Errorf("기록된 동의를 안 썼거나 다시 적으려 한다: %+v %v", got, err)
	}
	var no *noPlaintextConsent
	if _, err := a.askPlaintext(io.Discard, cfg, "http://10.0.0.5:7421", "", false); !errors.As(err, &no) ||
		!strings.Contains(no.Reason, "--"+AllowHTTPFlag+" http://10.0.0.5:7421") {
		t.Errorf("다른 포트를 기록된 동의로 통과시켰거나 처방이 없다: %v", err)
	}
	a.cli.AllowInsecureHTTP = true
	if got, err := a.askPlaintext(io.Discard, Config{}, target, "", false); err != nil || got != (plaintextAsk{}) {
		t.Errorf("옛 탈출구가 동의로 바뀌었다(동작 그대로여야 한다): %+v %v", got, err)
	}
	a.cli.AllowInsecureHTTP = false
	consentTerminalIs(t, true)
	var out strings.Builder
	a.stdin = strings.NewReader("y\n")
	if got, err := a.askPlaintext(&out, Config{}, target+"/", "", false); err != nil || got != (plaintextAsk{Consent: target, Record: true}) {
		t.Fatalf("터미널의 허락을 안 받았다: %+v %v", got, err)
	}
	mustContain(t, "묻는 화면", out.String(), "평문 http 다: "+target+"\n")
	a.stdin = strings.NewReader("\n")
	if _, err := a.askPlaintext(io.Discard, Config{}, target, "", false); !errors.As(err, &no) {
		t.Errorf("빈 답을 허락으로 읽었다: %v", err)
	}
}

// ── 설정의 기록 ──────────────────────────────────────────────────────────────

// TestPlaintextConsentIsItsOwnFileTiedToTheEntry 는 동의가 config.json 옆의 따로 둔 파일(0600)에 서버 항목 · 그 주소와 함께 적히고,
// 그 항목의 지금 주소가 같을 때만 듣는다는 것이다. 옛 판 fd 가 servers.json · config.json 을 다시 써도(모르는 칸을 버린다) 같은 주소면
// 동의가 남고, 주소를 바꿔 쓰면 그 동의는 죽는다 - 다음 쓰기가 지운다.
func TestPlaintextConsentIsItsOwnFileTiedToTheEntry(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	const lan = "http://10.0.0.5:7420"
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	cfg := WithPlaintextConsent(Config{Servers: []ServerEntry{{Name: "lan", URL: lan}}}, "lan", lan, at)
	if err := SaveConfig(path, cfg); err != nil {
		t.Fatal(err)
	}
	pf, found := readConsentFile(t, path)
	if !found || pf.Schema != PlaintextConsentSchema || len(pf.Consents) != 1 ||
		pf.Consents[0] != (PlaintextConsent{Server: "lan", URL: lan, At: at}) {
		t.Fatalf("동의 파일의 꼴이 다르다: %+v (있음 %v)", pf, found)
	}
	if fi, err := os.Stat(PlaintextConsentPath(path)); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("동의 파일 권한이 0600 이 아니다: %v %v", fi.Mode(), err)
	}
	for _, f := range []string{path, ServersPath(path)} {
		if b, _ := os.ReadFile(f); strings.Contains(string(b), "plaintext") || strings.Contains(string(b), "consent") {
			t.Fatalf("동의가 옛 판이 다시 쓰는 파일(%s)에 실렸다:\n%s", filepath.Base(f), b)
		}
	}
	env := envOf(map[string]string{"FD_STATE_DIR": dir})
	if ep := ResolveEndpoint(env, "/h"); ep.PlaintextConsent.URL != lan || ep.PlaintextConsent.Server != "lan" {
		t.Fatalf("설정의 서버로 가는 실행이 동의를 안 읽었다: %+v", ep.PlaintextConsent)
	}
	// FD_URL 이 동의한 주소와 같으면 같은 목적지다. 다르면(포트 · 기준 경로) 동의가 옮겨 가지 않는다.
	for _, c := range []struct{ fdURL, want string }{{lan + "/", lan}, {"http://10.0.0.5:7421", ""}, {lan + "/fd", ""}} {
		e := envOf(map[string]string{"FD_STATE_DIR": dir, "FD_URL": c.fdURL})
		if ep := ResolveEndpoint(e, "/h"); ep.PlaintextConsent.URL != c.want {
			t.Errorf("FD_URL=%s: 동의 %q 여야 하는데 %q", c.fdURL, c.want, ep.PlaintextConsent.URL)
		}
	}

	// 옛 판이 같은 주소로 다시 쓴다(동의 파일은 모른다) - 동의는 산다.
	writeV2(t, path, Config{Servers: []ServerEntry{{Name: "lan", URL: lan}}})
	if ep := ResolveEndpoint(env, "/h"); ep.PlaintextConsent.URL != lan {
		t.Fatalf("옛 판의 같은 주소 쓰기가 동의를 지웠다: %+v", ep.PlaintextConsent)
	}
	// 옛 판이 주소를 바꿔 쓴다(fd setup --url) - 그 동의는 새 주소의 것이 아니다.
	writeV2(t, path, Config{Servers: []ServerEntry{{Name: "lan", URL: "http://10.0.0.5:7421"}}})
	if ep := ResolveEndpoint(env, "/h"); ep.PlaintextConsent.URL != "" {
		t.Fatalf("항목 주소가 바뀌었는데 옛 동의가 산다: %+v", ep.PlaintextConsent)
	}
	if ep := ResolveEndpoint(envOf(map[string]string{"FD_STATE_DIR": dir, "FD_URL": lan}), "/h"); ep.PlaintextConsent.URL != "" {
		t.Fatalf("항목이 다른 주소로 옮겼는데 FD_URL 로 옛 주소를 치면 옛 동의가 산다: %+v", ep.PlaintextConsent)
	}
	if _, found := readConsentFile(t, path); !found {
		t.Fatal("전제가 깨졌다 - 옛 판 쓰기가 동의 파일을 건드렸다")
	}
	// 같은 판의 다음 쓰기는 죽은 동의를 지운다 - 같은 이름 · 같은 주소가 다시 생겨도 묻지 않은 동의가 되살아나지 않는다.
	if _, err := UpdateConfig(path, func(cfg *Config) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if pf, found := readConsentFile(t, path); found {
		t.Fatalf("죽은 동의를 남겼다: %+v", pf)
	}
	if _, err := UpdateConfig(path, func(cfg *Config) error {
		*cfg = UpsertServer(*cfg, ServerEntry{Name: "lan", URL: lan})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if ep := ResolveEndpoint(env, "/h"); ep.PlaintextConsent.URL != "" {
		t.Fatalf("옛 주소로 되돌리자 지운 동의가 되살아났다: %+v", ep.PlaintextConsent)
	}

	// 항목 이름이 바뀌면(다른 항목) 동의는 그 항목의 것이 아니다.
	renamed := WithPlaintextConsent(Config{Servers: []ServerEntry{{Name: "lan", URL: lan}}}, "other", lan, at)
	if _, ok := renamed.PlaintextConsentAt(lan); ok {
		t.Fatal("없는 항목 이름의 동의가 듣는다")
	}
}

// TestPlaintextConsentFileReadsHandEditsAndRefusesBrokenOnes 는 손으로 고친 꼴(끝 / · 대문자)은 같은 주소로 읽고, 동의가 될 수 없는
// 줄(https · 루프백 · 이름 없음)은 버리며, 못 읽는 파일이면 동의 없이 가고(경고) 덮어 쓰지 않는다는 것이다.
func TestPlaintextConsentFileReadsHandEditsAndRefusesBrokenOnes(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	saveServer(t, path, "http://10.0.0.5:7420", "")
	writeV1(t, PlaintextConsentPath(path), `{"schema":1,"consents":[`+
		`{"server":"default","url":"HTTP://10.0.0.5:7420/","at":"2026-01-02T03:04:05Z"},`+
		`{"server":"default","url":"https://10.0.0.5:7420","at":"2026-01-02T03:04:05Z"},`+
		`{"server":"","url":"http://10.0.0.6:7420","at":"2026-01-02T03:04:05Z"},`+
		`{"server":"x","url":"http://127.0.0.1:7420","at":"2026-01-02T03:04:05Z"}]}`)
	cfg, _, _ := LoadConfig(path)
	if len(cfg.Plaintext) != 1 || cfg.Plaintext[0].URL != "http://10.0.0.5:7420" {
		t.Fatalf("손으로 고친 동의를 같은 주소로 안 읽었거나 버릴 줄을 남겼다: %+v", cfg.Plaintext)
	}
	if ep := ResolveEndpoint(envOf(map[string]string{"FD_STATE_DIR": dir}), "/h"); ep.PlaintextConsent.URL != "http://10.0.0.5:7420" {
		t.Fatalf("손으로 고친 동의가 안 듣는다: %+v", ep.PlaintextConsent)
	}

	for _, broken := range []string{`{"schema":1,"consents":[`, `{"schema":2,"consents":[]}`} {
		writeV1(t, PlaintextConsentPath(path), broken)
		ep := ResolveEndpoint(envOf(map[string]string{"FD_STATE_DIR": dir}), "/h")
		if ep.PlaintextConsent.URL != "" || !strings.Contains(ep.Warn, "평문 동의 없이") {
			t.Fatalf("못 읽는 동의 파일(%s)인데 동의가 살았거나 경고가 없다: %+v · %q", broken, ep.PlaintextConsent, ep.Warn)
		}
		if _, err := UpdateConfig(path, func(*Config) error { return nil }); err == nil {
			t.Fatalf("못 읽는 동의 파일(%s)을 덮어 썼다", broken)
		}
		if b, _ := os.ReadFile(PlaintextConsentPath(path)); string(b) != broken {
			t.Fatalf("못 읽는 동의 파일이 바뀌었다: %q", b)
		}
	}
}

// ── 보내는 자리 ──────────────────────────────────────────────────────────────

// wireServer 는 받은 요청의 경로 · Authorization · 본문을 다 적는 시험 서버다. route 가 답한다(nil 이면 {"ok":true}).
type wireServer struct {
	*httptest.Server
	mu   sync.Mutex
	reqs []seenRequest
}

type seenRequest struct{ Host, Path, Auth, Body string }

func newWireServer(t *testing.T, route func(w http.ResponseWriter, r *http.Request)) *wireServer {
	t.Helper()
	s := &wireServer{}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		s.mu.Lock()
		s.reqs = append(s.reqs, seenRequest{r.Host, r.URL.Path, r.Header.Get("Authorization"), string(b)})
		s.mu.Unlock()
		if route != nil {
			route(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	t.Cleanup(s.Close)
	return s
}

func (s *wireServer) seen() []seenRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]seenRequest(nil), s.reqs...)
}

// consentDeviceToken 은 평문 동의한 주소로 싣는 시험 토큰이다 - 계정 기기 토큰 꼴(fdd_ + base62 43자)이고, 기기 로그인 토큰 파일에
// 둬야(loginTokenAt) 동의가 싣는다(CredentialTransportRefusal 의 좁힘 - FD_TOKEN 으로 주면 꼴과 무관하게 거절이다).
var consentDeviceToken = "fdd_" + strings.Repeat("t", 43)

// loginTokenAt 은 설정 path 의 서버 항목 default 에 fd login 이 받아 둔 것과 같은 기기 토큰 파일(consentDeviceToken - 그 주소에 묶임)을
// 쓴다.
func loginTokenAt(t *testing.T, path, entryURL string) {
	t.Helper()
	st, ok := storedTokenAt(entryURL, consentDeviceToken, "dev-consent")
	if !ok {
		t.Fatalf("토큰을 묶을 수 없는 주소다: %s", entryURL)
	}
	if err := SaveToken(path, DefaultServerName, st); err != nil {
		t.Fatal(err)
	}
}

// consentedConfig 는 서버 항목 default 를 그 주소로 두고 그 주소에 평문 동의를 적은 설정이다(토큰 없음 - 기기 토큰은 loginTokenAt 으로 둔다).
func consentedConfig(t *testing.T, dir, entryURL string) string {
	t.Helper()
	path := filepath.Join(dir, "config.json")
	key, ok := PlaintextKey(entryURL)
	if !ok {
		t.Fatalf("동의를 적을 수 없는 주소다: %s", entryURL)
	}
	cfg := WithPlaintextConsent(Config{Servers: []ServerEntry{{Name: DefaultServerName, URL: entryURL}}}, DefaultServerName, key, time.Now())
	if err := SaveConfig(path, cfg); err != nil {
		t.Fatal(err)
	}
	return path
}

// TestConsentedPlaintextCarriesTheTokenOnlyToThatAddress 는 끝에서 끝이다: 동의한 주소로는 토큰이 실리고(사설 범위 IP 로 곧장), 동의가
// 덮지 않는 주소(다른 포트 · 기준 경로 · 동의 없음)로는 요청이 아예 안 나간다(전송 거절 - 미도달이 아니다).
func TestConsentedPlaintextCarriesTheTokenOnlyToThatAddress(t *testing.T) {
	srv := newWireServer(t, nil)
	other := newWireServer(t, nil)
	lookupTo(t, map[string][]string{plainHost: {"127.0.0.1"}})
	plain, otherPlain := plainURLOf(t, srv.Server, plainHost), plainURLOf(t, other.Server, plainHost)
	dir := t.TempDir()
	loginTokenAt(t, consentedConfig(t, dir, plain), plain)
	tok := consentDeviceToken

	healthz := func(env map[string]string) error {
		cli := newClient(ResolveStateDir(envOf(env), ""), envOf(env), "/h", quietLogger())
		_, err := cli.Healthz(context.Background())
		return err
	}
	if err := healthz(map[string]string{"FD_STATE_DIR": dir}); err != nil {
		t.Fatalf("동의한 주소로 못 보냈다: %v", err)
	}
	if got := srv.seen(); len(got) != 1 || got[0].Auth != "Bearer "+tok || got[0].Host != strings.TrimPrefix(plain, "http://") {
		t.Fatalf("동의한 주소의 서버가 토큰을 실은 요청 하나를 안 받았다: %+v", got)
	}
	for _, fdURL := range []string{otherPlain, plain + "/other", "http://fd.unknown.test:7420"} {
		// 저장된 토큰은 FD_URL 을 안 따라가므로 FD_TOKEN 을 함께 준다 - 동의가 덮지 않는 주소면 그것도 보내기 전에 거절이다.
		err := healthz(map[string]string{"FD_STATE_DIR": dir, "FD_TOKEN": tok, "FD_URL": fdURL})
		var refused *TransportRefusal
		if !errors.As(err, &refused) || Unreachable(err, 0) {
			t.Errorf("FD_URL=%s: 동의가 덮지 않는 주소인데 전송 거절이 아니다: %v", fdURL, err)
		}
	}
	if got := other.seen(); len(got) != 0 {
		t.Fatalf("동의하지 않은 포트의 서버가 요청을 받았다: %+v", got)
	}
	if got := srv.seen(); len(got) != 1 {
		t.Fatalf("동의한 주소의 다른 기준 경로로 요청이 나갔다: %+v", got)
	}
}

// TestConsentedPlaintextNeverCarriesTheSharedToken 은 평문 동의가 기기 로그인 토큰 파일의 기기 토큰만 싣는다는 것이다: 같은 동의한
// 주소라도 전환 단계의 공용 토큰 자리(FD_TOKEN · config.json 의 token 칸)에서 온 값은 **꼴이 기기 토큰이어도** 보내기 전에 거절하고
// (망에 0건, 미도달이 아니다 - 서버는 그런 FD_TOKEN 도 공용 토큰으로 받는다) 사유가 그 값을 되읊지 않는다. 토큰 파일의 기기 토큰은 같은
// 주소로 나간다.
func TestConsentedPlaintextNeverCarriesTheSharedToken(t *testing.T) {
	srv := newWireServer(t, nil)
	lookupTo(t, map[string][]string{plainHost: {"127.0.0.1"}})
	plain := plainURLOf(t, srv.Server, plainHost)
	const shared = "shared-transition-token-value-0123456789"
	// consented 는 그 주소에 동의를 적은 새 디렉토리다. mirror 가 비지 않으면 config.json 의 공용 토큰 칸(첫 서버 항목의 거울)에 둔다.
	consented := func(mirror string) string {
		dir := t.TempDir()
		path := consentedConfig(t, dir, plain)
		if mirror != "" {
			cfg, err := readConfigForWrite(path)
			if err != nil {
				t.Fatal(err)
			}
			cfg.URL, cfg.Token = plain, mirror
			if err := SaveConfig(path, cfg); err != nil {
				t.Fatal(err)
			}
		}
		return dir
	}
	healthz := func(dir, fdToken string) (Endpoint, error) {
		env := map[string]string{"FD_STATE_DIR": dir}
		if fdToken != "" {
			env["FD_TOKEN"] = fdToken
		}
		cli := newClient(ResolveStateDir(envOf(env), ""), envOf(env), "/h", quietLogger())
		_, err := cli.Healthz(context.Background())
		return cli.Endpoint, err
	}
	for _, c := range []struct{ name, mirror, fdToken, secret string }{
		{"FD_TOKEN 의 공용 토큰", "", shared, shared},
		{"config.json 의 공용 토큰 칸", shared, "", shared},
		{"기기 토큰이 아닌 예약 접두", "", "fds_" + strings.Repeat("s", 43), "fds_"},
		{"기기 토큰 꼴의 FD_TOKEN", "", consentDeviceToken, consentDeviceToken},
		{"기기 토큰 꼴의 공용 토큰 칸", consentDeviceToken, "", consentDeviceToken},
	} {
		ep, err := healthz(consented(c.mirror), c.fdToken)
		if ep.PlaintextConsent.URL == "" || ep.Token == "" {
			t.Fatalf("%s: 시험 전제 - 동의 · 토큰이 안 골렸다: 토큰 출처 %q · 동의 %+v", c.name, ep.TokenSource, ep.PlaintextConsent)
		}
		var refused *TransportRefusal
		if !errors.As(err, &refused) || Unreachable(err, 0) {
			t.Errorf("%s: 동의한 주소인데 기기 토큰이 아닌 토큰이 전송 거절이 아니다: %v", c.name, err)
			continue
		}
		if strings.Contains(refused.Reason, c.secret) || !strings.Contains(refused.Reason, "fd login") || !strings.Contains(refused.Reason, "기기 토큰") {
			t.Errorf("%s: 거절 사유가 토큰을 되읊거나 처방(fd login · 기기 토큰)을 안 말한다: %q", c.name, refused.Reason)
		}
	}
	if got := srv.seen(); len(got) != 0 {
		t.Fatalf("기기 토큰이 아닌 토큰을 실은 요청이 평문으로 나갔다: %+v", got)
	}
	// 같은 동의 · 같은 주소의 토큰 파일 기기 토큰은 나간다 - 공용 토큰 칸이 있어도 토큰 파일이 먼저다.
	withLogin := consented(shared)
	loginTokenAt(t, filepath.Join(withLogin, "config.json"), plain)
	if ep, err := healthz(withLogin, ""); err != nil || !ep.DeviceLogin {
		t.Fatalf("동의한 주소로 토큰 파일의 기기 토큰을 못 보냈다: %v (출처 %q)", err, ep.TokenSource)
	}
	if got := srv.seen(); len(got) != 1 || got[0].Auth != "Bearer "+consentDeviceToken {
		t.Fatalf("동의한 주소의 서버가 기기 토큰을 실은 요청 하나를 안 받았다: %+v", got)
	}
}

// TestPlaintextDialRefusesPeersOutsideTheRange 는 동의한 주소라도 연결 상대가 사설 범위 밖이면 잇지 않는다는 것이다: 이름이 공인 주소로
// 풀리면 그 IP 로는 연결도 안 열고, 섞여 풀리면 범위 안 IP 로만 잇고, 이은 뒤의 실제 상대가 범위 밖이면(가로챈 다이얼러) 한 바이트도
// 쓰기 전에 닫는다. 이름을 못 풀면 미도달이다(전송 거절이 아니다).
func TestPlaintextDialRefusesPeersOutsideTheRange(t *testing.T) {
	lookupTo(t, map[string][]string{
		"pub.test":   {"198.51.100.7"},
		"mixed.test": {"203.0.113.9", "127.0.0.1"},
		"lan.test":   {"10.0.0.5"},
	})
	var mu sync.Mutex
	var dialed []string
	var conns []*fakeConn
	peer := "10.0.0.5:7420"
	base := func(_ context.Context, _, addr string) (net.Conn, error) {
		mu.Lock()
		defer mu.Unlock()
		dialed = append(dialed, addr)
		c := &fakeConn{remote: peer}
		conns = append(conns, c)
		return c, nil
	}
	dial := plaintextDial(base)
	ctx := context.Background()
	reset := func() { mu.Lock(); dialed, conns = nil, nil; mu.Unlock() }

	for _, addr := range []string{"pub.test:7420", "198.51.100.7:7420", "[2001:db8::1]:7420"} {
		reset()
		_, err := dial(ctx, "tcp", addr)
		var refused *TransportRefusal
		if !errors.As(err, &refused) || len(dialed) != 0 {
			t.Errorf("%s: 범위 밖 상대에 연결을 열었거나 전송 거절이 아니다(연결 %v): %v", addr, dialed, err)
		}
	}
	reset()
	peer = "127.0.0.1:7420"
	if c, err := dial(ctx, "tcp", "mixed.test:7420"); err != nil || c == nil || len(dialed) != 1 || dialed[0] != "127.0.0.1:7420" {
		t.Fatalf("섞여 풀린 이름을 범위 안 IP 로만 잇지 않았다: %v %v", dialed, err)
	}
	reset()
	peer = "198.51.100.7:7420" // 다이얼러가 고른 IP 와 다른 상대에 이었다
	_, err := dial(ctx, "tcp", "lan.test:7420")
	var refused *TransportRefusal
	if !errors.As(err, &refused) || len(conns) != 1 || !conns[0].closed || conns[0].wrote != 0 {
		t.Fatalf("이은 뒤 범위 밖 상대를 안 잡았다(닫음 %v · 쓴 바이트 %d): %v", len(conns) == 1 && conns[0].closed, func() int {
			if len(conns) == 1 {
				return conns[0].wrote
			}
			return -1
		}(), err)
	}
	reset()
	_, err = dial(ctx, "tcp", "nowhere.test:7420")
	if errors.As(err, &refused) || len(dialed) != 0 {
		t.Fatalf("이름을 못 푼 것이 전송 거절이 됐거나 연결을 열었다: %v", err)
	}
}

type fakeConn struct {
	net.Conn
	remote string
	closed bool
	wrote  int
}

func (c *fakeConn) RemoteAddr() net.Addr {
	ap := netip.MustParseAddrPort(c.remote)
	return net.TCPAddrFromAddrPort(ap)
}
func (c *fakeConn) Close() error                { c.closed = true; return nil }
func (c *fakeConn) Write(p []byte) (int, error) { c.wrote += len(p); return len(p), nil }

// TestConsentedNameResolvingToAPublicIPSendsNothing 는 끝에서 끝이다: 동의한 이름이 공인 주소로 풀리면 그 실행은 전송 거절이고(미도달이
// 아니다), 쌓인 판단은 횟수를 안 먹고 남는다.
func TestConsentedNameResolvingToAPublicIPSendsNothing(t *testing.T) {
	srv := newWireServer(t, nil)
	lookupTo(t, map[string][]string{plainHost: {"198.51.100.7"}})
	dir := t.TempDir()
	loginTokenAt(t, consentedConfig(t, dir, plainURLOf(t, srv.Server, plainHost)), plainURLOf(t, srv.Server, plainHost))
	env := map[string]string{"FD_STATE_DIR": dir, "HOME": t.TempDir()}
	cli := newClient(ResolveStateDir(envOf(env), ""), envOf(env), env["HOME"], quietLogger())
	_, err := cli.Healthz(context.Background())
	var refused *TransportRefusal
	if !errors.As(err, &refused) || !strings.Contains(refused.Reason, "198.51.100.7") {
		t.Fatalf("공인 주소로 풀린 이름이 전송 거절이 아니다: %v", err)
	}
	body, _ := json.Marshal(map[string]any{"project": "p", "kind": "decision", "title": "t", "body": "b"})
	if err := cli.Outbox.Append(OutboxEntry{Key: "s:1", At: time.Now().UTC(), Path: "/api/v1/judgments", Body: json.RawMessage(body)}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < maxReplayTries+1; i++ {
		cli.Flush(context.Background())
	}
	pending, _ := cli.Outbox.List()
	if len(pending) != 1 || pending[0].Tries != 0 {
		t.Fatalf("범위 밖 연결 거절이 큐를 바꿨다: %+v", pending)
	}
	if got := srv.seen(); len(got) != 0 {
		t.Fatalf("서버가 요청을 받았다: %+v", got)
	}
}

// TestOutboxResendStopsWhenTheOriginChanged 는 동의한 주소로 쌓인 판단을 주소가 바뀐 실행(FD_URL 의 다른 포트)이 재생하면 보내기 전에
// 거절한다는 것이다 - 새 주소의 서버는 0건을 받고, 줄은 횟수를 안 먹고 남는다.
func TestOutboxResendStopsWhenTheOriginChanged(t *testing.T) {
	srv := newWireServer(t, nil)
	moved := newWireServer(t, nil)
	lookupTo(t, map[string][]string{plainHost: {"127.0.0.1"}})
	dir := t.TempDir()
	consentedConfig(t, dir, plainURLOf(t, srv.Server, plainHost))
	env := map[string]string{"FD_STATE_DIR": dir, "FD_TOKEN": consentDeviceToken, "HOME": t.TempDir(),
		"FD_URL": plainURLOf(t, moved.Server, plainHost)}
	cli := newClient(ResolveStateDir(envOf(env), ""), envOf(env), env["HOME"], quietLogger())
	body, _ := json.Marshal(map[string]any{"project": "p", "kind": "decision", "title": "t", "body": "b"})
	if err := cli.Outbox.Append(OutboxEntry{Key: "s:1", At: time.Now().UTC(), Path: "/api/v1/judgments", Body: json.RawMessage(body)}); err != nil {
		t.Fatal(err)
	}
	var last ReplayResult
	for i := 0; i < maxReplayTries+1; i++ {
		last = cli.Flush(context.Background())
	}
	pending, _ := cli.Outbox.List()
	if len(pending) != 1 || pending[0].Tries != 0 || !strings.Contains(last.Detail, "전송 거절") {
		t.Fatalf("바뀐 주소의 재생이 거절로 남지 않았다: %+v · %+v", pending, last)
	}
	if got := append(moved.seen(), srv.seen()...); len(got) != 0 {
		t.Fatalf("재생이 망에 나갔다: %+v", got)
	}
}

// TestConsentedRouteDoesNotFollowRedirectsOutsideTheBase 는 동의가 기준 경로까지의 주소에 한 것이라, 그 밖으로 가는 리다이렉트를 토큰을
// 싣고 따라가지 않는다는 것이다.
func TestConsentedRouteDoesNotFollowRedirectsOutsideTheBase(t *testing.T) {
	srv := newWireServer(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/fd/") {
			http.Redirect(w, r, "/other"+strings.TrimPrefix(r.URL.Path, "/fd"), http.StatusTemporaryRedirect)
			return
		}
		_, _ = w.Write([]byte(`{"ok":true}`))
	})
	lookupTo(t, map[string][]string{plainHost: {"127.0.0.1"}})
	dir := t.TempDir()
	loginTokenAt(t, consentedConfig(t, dir, plainURLOf(t, srv.Server, plainHost)+"/fd"), plainURLOf(t, srv.Server, plainHost)+"/fd")
	env := map[string]string{"FD_STATE_DIR": dir}
	cli := newClient(ResolveStateDir(envOf(env), ""), envOf(env), "/h", quietLogger())
	_, err := cli.Healthz(context.Background())
	var refused *TransportRefusal
	if !errors.As(err, &refused) {
		t.Fatalf("기준 경로 밖 리다이렉트가 전송 거절이 아니다: %v", err)
	}
	for _, r := range srv.seen() {
		if strings.HasPrefix(r.Path, "/other") {
			t.Fatalf("기준 경로 밖으로 따라갔다: %+v", srv.seen())
		}
	}
}

// plainProxyProbeEnv 는 TestConsentedRouteBypassesTheEnvironmentProxy 의 아이 프로세스 표지다(환경 프록시는 프로세스마다 한 번 읽히므로
// 그 값을 정한 아이에서 잰다).
const plainProxyProbeEnv = "FD_TEST_PLAIN_PROXY_PROBE"

// TestConsentedRouteBypassesTheEnvironmentProxy 는 평문 동의로 비밀을 싣는 연결이 환경 프록시(HTTP_PROXY)를 아예 안 탄다는 것이다 -
// 프록시를 타면 평문 토큰이 프록시까지 망을 건넌다. 동의 없는 원격 평문 주소는 프록시에도 아무것도 안 보낸다. 옛 탈출구
// (FD_INSECURE_HTTP=1)는 동작 그대로 프록시를 타고, 그 로그인은 동의를 적지 않는다 - 프록시가 그 요청을 받은 것이 「아이의 환경
// 프록시가 살아 있었다」는 대조다.
func TestConsentedRouteBypassesTheEnvironmentProxy(t *testing.T) {
	if os.Getenv(plainProxyProbeEnv) == "1" {
		probePlaintextRouteProxy(t)
		return
	}
	dev, err := auth.NewToken(auth.DeviceToken)
	if err != nil {
		t.Fatal(err)
	}
	proxy := newWireServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/device/code":
			writeJSON(w, http.StatusCreated, deviceCodeBody(false))
		case "/api/v1/device/token":
			writeJSON(w, http.StatusOK, map[string]string{"token": dev, "machine_id": "dev-1", "account_id": "acc-1", "login": "kim", "name": "host"})
		default:
			writeJSON(w, http.StatusOK, map[string]any{"ok": true})
		}
	})
	target := newWireServer(t, nil)
	tu, _ := url.Parse(target.URL)
	env := []string{plainProxyProbeEnv + "=1", "HTTP_PROXY=" + proxy.URL, "FD_TEST_PROBE_TARGET_PORT=" + tu.Port()}
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		switch strings.ToUpper(k) {
		case "HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "NO_PROXY", "REQUEST_METHOD", plainProxyProbeEnv, InsecureHTTPEnv:
			continue // 아이의 프록시 환경은 이 시험이 정한 것 하나다
		}
		env = append(env, kv)
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestConsentedRouteBypassesTheEnvironmentProxy$", "-test.count=1")
	cmd.Env = env
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("아이 프로세스가 실패했다: %v\n%s", err, out)
	}
	var escaped int
	for _, r := range proxy.seen() {
		switch {
		case strings.HasPrefix(r.Host, plainHost) || strings.HasPrefix(r.Host, "fd.unconsented.test"):
			t.Fatalf("평문 동의 · 동의 없는 주소의 요청이 환경 프록시로 갔다: %+v", r)
		case strings.HasPrefix(r.Host, "fd.escape.test") && r.Path == "/api/v1/device/code":
			escaped++
		}
	}
	if escaped != 1 {
		t.Fatalf("전제가 깨졌다 - 옛 탈출구의 로그인이 환경 프록시를 안 탔다(아이의 프록시가 꺼져 있었다): %+v", proxy.seen())
	}
	if got := target.seen(); len(got) != 1 || got[0].Auth != "Bearer "+consentDeviceToken {
		t.Fatalf("동의한 주소의 서버가 토큰을 실은 요청 하나를 곧장 안 받았다: %+v", got)
	}
}

// probePlaintextRouteProxy 는 아이 쪽이다: 동의한 이름(곧장 시험 서버로) · 동의 없는 원격 평문(거절) · 옛 탈출구의 로그인(프록시로)을 친다.
func probePlaintextRouteProxy(t *testing.T) {
	lookupTo(t, map[string][]string{plainHost: {"127.0.0.1"}})
	consentTerminalIs(t, false)
	dir := t.TempDir()
	probeURL := "http://" + net.JoinHostPort(plainHost, os.Getenv("FD_TEST_PROBE_TARGET_PORT"))
	loginTokenAt(t, consentedConfig(t, dir, probeURL), probeURL)
	hit := func(env map[string]string) error {
		cli := newClient(ResolveStateDir(envOf(env), ""), envOf(env), "/h", quietLogger())
		_, err := cli.Healthz(context.Background())
		return err
	}
	if err := hit(map[string]string{"FD_STATE_DIR": dir}); err != nil {
		t.Fatalf("동의한 주소로 못 보냈다: %v", err)
	}
	var refused *TransportRefusal
	if err := hit(map[string]string{"FD_STATE_DIR": dir, "FD_TOKEN": consentDeviceToken, "FD_URL": "http://fd.unconsented.test:7420"}); !errors.As(err, &refused) {
		t.Fatalf("동의 없는 원격 평문이 전송 거절이 아니다: %v", err)
	}
	env, cfgPath := inviteEnv(t, "http://fd.escape.test:7420")
	env[InsecureHTTPEnv] = "1"
	code, out := runInviteLogin(t, env, strings.NewReader(""), "http://fd.escape.test:7420")
	if code != 0 || strings.Contains(out, "평문 동의를 서버 항목") {
		t.Fatalf("옛 탈출구의 로그인이 실패했거나 동의를 적었다(%d):\n%s", code, out)
	}
	if pf, found := readConsentFile(t, cfgPath); found {
		t.Fatalf("옛 탈출구가 영구 동의로 바뀌었다: %+v", pf)
	}
}

// TestEveryRequestButBareHealthzNeedsTheConsent 는 P3 이다: 토큰이 없어도 몸 · 경로가 작업 데이터를 싣는다(기기 코드 요청의 proof,
// 초대 청구, 바깥 큐의 몸). 그래서 자격증명 없는 GET /healthz 하나만 동의 없이 나가고, 그 밖은 토큰 유무와 상관없이 그 주소의
// 동의가 있어야 나간다. 거절은 망에 한 바이트도 안 낸다.
func TestEveryRequestButBareHealthzNeedsTheConsent(t *testing.T) {
	const remote = "http://10.0.0.5:7420"
	for _, c := range []struct {
		name, method, path, token, consent string
		body                               any
		refused                            bool
	}{
		{"토큰 없는 기기 코드 요청", http.MethodPost, "/api/v1/device/code", "", "", map[string]string{"proof": "fdd_secret"}, true},
		{"다른 포트의 동의", http.MethodPost, "/api/v1/device/code", "", "http://10.0.0.5:7421", map[string]string{"proof": "fdd_secret"}, true},
		{"토큰 없는 GET 작업 경로", http.MethodGet, "/api/v1/whoami", "", "", nil, true},
		{"토큰 없는 POST /healthz", http.MethodPost, healthzPath, "", "", nil, true},
		{"토큰을 실은 /healthz", http.MethodGet, healthzPath, "fdd_x", "", nil, true},
		{"맨 /healthz", http.MethodGet, healthzPath, "", "", nil, false},
		{"그 주소의 동의", http.MethodPost, "/api/v1/device/code", "", remote, map[string]string{"proof": "fdd_secret"}, false},
	} {
		rt := &recordingTransport{}
		cli := &Client{URL: remote, Token: c.token, PlaintextConsent: c.consent, HTTP: &http.Client{Transport: rt}}
		_, _, err := cli.do(context.Background(), c.method, c.path, c.body, "")
		var refused *TransportRefusal
		if errors.As(err, &refused) != c.refused || (c.refused && len(rt.seen) != 0) {
			t.Errorf("%s: 거절 %v 여야 하는데 %v (망에 나간 요청 %d건)", c.name, c.refused, err, len(rt.seen))
		}
	}
}

// ── fd login · fd setup ─────────────────────────────────────────────────────

// plainDeviceServer 는 기기 코드 흐름을 답하는 기록 서버다(첫 폴링에 바로 승인).
func plainDeviceServer(t *testing.T, dev string) *inviteServer {
	t.Helper()
	return newInviteServer(t, func(w http.ResponseWriter, r *http.Request, body string) {
		switch r.URL.Path {
		case "/api/v1/device/code":
			writeJSON(w, http.StatusCreated, deviceCodeBody(strings.Contains(body, `"invite"`)))
		case "/api/v1/device/token":
			writeJSON(w, http.StatusOK, map[string]string{"token": dev, "machine_id": "dev-1", "account_id": "acc-1", "login": "kim", "name": "host"})
		case "/healthz":
			writeJSON(w, http.StatusOK, map[string]any{"ok": true})
		default:
			http.NotFound(w, r)
		}
	})
}

// TestLoginAsksBeforeTheFirstSecretAndRecordsOnlyThatAddress 는 fd login 의 관문이다: 루프백 밖 평문 http 주소는 첫 비밀(기기 코드 요청)
// 전에 그 주소를 보이고 묻는다. 비대화형 · 거절 · 빈 답 · 다른 주소의 플래그는 서버에 아무것도 안 보내고 아무것도 안 적는다. 허락(터미널
// y · 같은 주소의 --allow-http-to)은 그 서버 항목에 그 주소만 적고, 다음 실행은 묻지 않고 그 주소로 토큰을 싣는다.
func TestLoginAsksBeforeTheFirstSecretAndRecordsOnlyThatAddress(t *testing.T) {
	dev, err := auth.NewToken(auth.DeviceToken)
	if err != nil {
		t.Fatal(err)
	}
	srv := plainDeviceServer(t, dev)
	lookupTo(t, map[string][]string{plainHost: {"127.0.0.1"}})
	plain := plainURLOf(t, srv.Server, plainHost)
	u, _ := url.Parse(plain)
	otherPort := "http://" + net.JoinHostPort(plainHost, "1")

	for _, c := range []struct {
		name     string
		terminal bool
		stdin    string
		args     []string
		want     string
	}{
		{"비대화형 · 플래그 없음", false, "", nil, "--" + AllowHTTPFlag + " " + plain},
		{"터미널 · 거절", true, "n\n", nil, "허락하지 않았다"},
		{"터미널 · 빈 답", true, "\n", nil, "허락하지 않았다"},
		{"다른 포트의 플래그", false, "", []string{"--" + AllowHTTPFlag, otherPort}, "글자 그대로"},
		{"다른 기준 경로의 플래그", false, "", []string{"--" + AllowHTTPFlag, plain + "/fd"}, "글자 그대로"},
		{"빈 플래그", false, "", []string{"--" + AllowHTTPFlag, ""}, "빈 값"},
	} {
		consentTerminalIs(t, c.terminal)
		env, cfgPath := inviteEnv(t, plain)
		code, out := runInviteLogin(t, env, strings.NewReader(c.stdin), append([]string{plain}, c.args...)...)
		if code == 0 || !strings.Contains(out, c.want) {
			t.Errorf("%s: 선 사유가 %q 가 아니다(%d):\n%s", c.name, c.want, code, out)
		}
		if c.terminal && !strings.Contains(out, "평문 http 다: "+plain+"\n") {
			t.Errorf("%s: 묻는 화면이 그 주소를 그대로 안 보였다:\n%s", c.name, out)
		}
		if _, found := readConsentFile(t, cfgPath); found {
			t.Errorf("%s: 허락이 없는데 동의를 적었다", c.name)
		}
		if _, found, _ := LoadToken(cfgPath, DefaultServerName); found {
			t.Errorf("%s: 토큰을 저장했다", c.name)
		}
	}
	if reqs := srv.requests(); len(reqs) != 0 {
		t.Fatalf("허락 전에 서버에 닿았다: %+v", reqs)
	}

	for _, c := range []struct {
		name     string
		terminal bool
		stdin    string
		args     []string
	}{
		{"터미널 · 허락", true, "y\n", nil},
		{"같은 주소의 플래그", false, "", []string{"--" + AllowHTTPFlag, "HTTP://" + strings.ToUpper(plainHost) + ":" + u.Port() + "/"}},
	} {
		consentTerminalIs(t, c.terminal)
		env, cfgPath := inviteEnv(t, plain)
		before := len(srv.requests())
		code, out := runInviteLogin(t, env, strings.NewReader(c.stdin), append([]string{plain}, c.args...)...)
		if code != 0 {
			t.Fatalf("%s: 로그인 실패(%d):\n%s", c.name, code, out)
		}
		mustContain(t, c.name, out, "로그인했다", "평문 동의를 서버 항목")
		mustNotLeak(t, c.name, out, dev, "poll-secret")
		pf, found := readConsentFile(t, cfgPath)
		cfg, _, _ := LoadConfig(cfgPath)
		if !found || len(pf.Consents) != 1 || pf.Consents[0].URL != plain || cfg.Server(pf.Consents[0].Server) < 0 ||
			serverURL(cfg.Servers[cfg.Server(pf.Consents[0].Server)]) != plain {
			t.Fatalf("%s: 그 서버 항목에 그 주소만 적지 않았다: %+v · 항목 %+v", c.name, pf, cfg.Servers)
		}
		if got := srv.requests()[before:]; len(got) != 2 || got[0].Path != "/api/v1/device/code" || got[1].Path != "/api/v1/device/token" {
			t.Fatalf("%s: 허락 뒤의 요청이 기기 코드 · 폴링이 아니다: %+v", c.name, got)
		}

		// 다음 실행은 묻지 않고(비대화형) 기록된 동의로 그 주소에 토큰을 싣는다.
		consentTerminalIs(t, false)
		delete(env, "FD_URL")
		cli := newClient(ResolveStateDir(envOf(env), ""), envOf(env), env["HOME"], quietLogger())
		if cli.Token != dev || cli.PlaintextConsent != plain {
			t.Fatalf("%s: 다음 실행이 토큰 · 동의를 안 읽었다: 토큰 %v · 동의 %q", c.name, cli.Token == dev, cli.PlaintextConsent)
		}
		if _, err := cli.Healthz(context.Background()); err != nil {
			t.Fatalf("%s: 동의한 주소로 못 보냈다: %v", c.name, err)
		}
		// 다시 로그인하면 묻지 않는다(기록된 동의 - 비대화형이어도 선다는 말이 없다).
		code, out = runInviteLogin(t, env, strings.NewReader(""), plain)
		if code != 0 || strings.Contains(out, "평문 동의를 서버 항목") {
			t.Fatalf("%s: 기록된 동의로 다시 로그인하지 못했거나 다시 적었다(%d):\n%s", c.name, code, out)
		}
	}
}

// TestInviteLinkDoesNotCarryConsent 는 초대 링크의 주소가 동의를 대신하지 않는다는 것이다: 동의 없는 원격 평문 링크는 초대 토큰을 보내기
// 전에 선다. 같은 주소의 --allow-http-to 를 함께 주면 그 주소로 초대가 간다.
func TestInviteLinkDoesNotCarryConsent(t *testing.T) {
	tok := newInviteToken(t)
	dev, err := auth.NewToken(auth.DeviceToken)
	if err != nil {
		t.Fatal(err)
	}
	srv := plainDeviceServer(t, dev)
	lookupTo(t, map[string][]string{plainHost: {"127.0.0.1"}})
	consentTerminalIs(t, false)
	plain := plainURLOf(t, srv.Server, plainHost)
	link := plain + "/invite/" + tok

	env, cfgPath := inviteEnv(t, plain)
	code, out := runInviteLogin(t, env, strings.NewReader(link+"\n"), "--invite", "-")
	if code == 0 || !strings.Contains(out, "평문 동의가 없다") {
		t.Fatalf("동의 없는 평문 초대 링크로 갔다(%d):\n%s", code, out)
	}
	mustNotLeak(t, "화면", out, tok)
	if reqs := srv.requests(); len(reqs) != 0 {
		t.Fatalf("초대 토큰을 보내기 전에 서지 않았다: %+v", reqs)
	}
	code, out = runInviteLogin(t, env, strings.NewReader(link+"\n"), "--invite", "-", "--"+AllowHTTPFlag, plain)
	if code != 0 {
		t.Fatalf("같은 주소의 플래그로도 초대 로그인을 못 했다(%d):\n%s", code, out)
	}
	if pf, found := readConsentFile(t, cfgPath); !found || len(pf.Consents) != 1 || pf.Consents[0].URL != plain {
		t.Fatalf("초대 로그인의 동의를 그 주소로 안 적었다: %+v", pf)
	}
	var sawInvite bool
	for _, r := range srv.requests() {
		sawInvite = sawInvite || (r.Path == "/api/v1/device/code" && strings.Contains(r.Body, tok))
	}
	if !sawInvite {
		t.Fatalf("허락한 주소로 초대가 안 갔다: %+v", srv.requests())
	}
}

// TestSetupRecordsConsentOnlyWhenAllowed 는 fd setup 의 관문이다: 같은 주소의 --allow-http-to 는 그 항목에 적고, 플래그 없는 비대화형은
// 주소만 적고 동의는 안 적으며(그 주소로는 자격증명이 안 실린다고 알린다), 다른 주소의 플래그는 아무것도 안 바꾼다. 항목 주소를 바꾸면 옛
// 동의는 지워진다. https 주소에 준 플래그는 선다.
func TestSetupRecordsConsentOnlyWhenAllowed(t *testing.T) {
	h := newHarness(t)
	consentTerminalIs(t, false)
	env := map[string]string{}
	for k, v := range h.env {
		env[k] = v
	}
	delete(env, "FD_URL")
	cfgPath, _ := ConfigPath(envOf(env), h.home)
	const lan = "http://10.0.0.5:7420"
	setup := func(args ...string) (int, string) { return h.runEnv(env, "", append([]string{"setup"}, args...)...) }
	snapshotOf := func() string { return listDir(t, filepath.Dir(cfgPath)) }

	code, out := setup("--url", lan, "--"+AllowHTTPFlag, lan+"/")
	if code != 0 {
		t.Fatalf("같은 주소의 플래그로 저장 실패(%d):\n%s", code, out)
	}
	mustContain(t, "저장 화면", out, "평문 동의 적음 · "+lan)
	if pf, found := readConsentFile(t, cfgPath); !found || len(pf.Consents) != 1 || pf.Consents[0].URL != lan {
		t.Fatalf("플래그의 동의를 안 적었다: %+v", pf)
	}

	before := snapshotOf()
	if code, out := setup("--url", "http://10.0.0.5:7421", "--"+AllowHTTPFlag, lan); code == 0 || !strings.Contains(out, "설정을 저장하지 않았다") {
		t.Fatalf("다른 주소의 플래그로 저장했다(%d):\n%s", code, out)
	}
	if code, out := setup("--url", "https://fd.example.internal:7420", "--"+AllowHTTPFlag, lan); code == 0 || !strings.Contains(out, "빼라") {
		t.Fatalf("https 주소에 준 플래그를 받았다(%d):\n%s", code, out)
	}
	if after := snapshotOf(); after != before {
		t.Fatalf("선 저장이 설정을 바꿨다:\n전 %s\n후 %s", before, after)
	}

	code, out = setup("--url", "http://10.0.0.6:7420")
	if code != 0 {
		t.Fatalf("플래그 없는 비대화형 저장이 실패했다(%d):\n%s", code, out)
	}
	mustContain(t, "저장 화면", out, "평문 동의 없음", "--"+AllowHTTPFlag+" http://10.0.0.6:7420")
	if pf, found := readConsentFile(t, cfgPath); found {
		t.Fatalf("주소를 바꿨는데 옛 동의가 남았거나 묻지 않은 동의를 적었다: %+v", pf)
	}
	if ep := ResolveEndpoint(envOf(env), h.home); ep.URL != "http://10.0.0.6:7420" || ep.PlaintextConsent.URL != "" {
		t.Fatalf("주소만 적고 동의는 없어야 한다: %s · %+v", ep.URL, ep.PlaintextConsent)
	}
	// 주소를 그대로 두고 플래그만 주면 그 항목의 지금 주소에 적는다.
	if code, out := setup("--"+AllowHTTPFlag, "http://10.0.0.6:7420"); code != 0 || !strings.Contains(out, "평문 동의 적음 · http://10.0.0.6:7420") {
		t.Fatalf("플래그만으로 지금 주소에 동의를 못 적었다(%d):\n%s", code, out)
	}
}

// ── fd doctor ───────────────────────────────────────────────────────────────

// TestDoctorReadsHealthWithoutCredentialsAndShowsConsent 는 doctor 의 첫 /healthz 가 자격증명 없이 나가고(그 뒤 /metrics 는 지금
// 자격증명으로), 이 기기의 평문 동의 · 서버가 말한 전송 모드 · 전송 거절 수를 찍는다는 것이다. 동의한 이름의 주소로 하네스 서버를 친다.
func TestDoctorReadsHealthWithoutCredentialsAndShowsConsent(t *testing.T) {
	h := newHarness(t)
	target, _ := url.Parse(h.srv.URL)
	var mu sync.Mutex
	var seen []seenRequest
	rp := httputil.NewSingleHostReverseProxy(target)
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, seenRequest{Host: r.Host, Path: r.URL.Path, Auth: r.Header.Get("Authorization")})
		mu.Unlock()
		rp.ServeHTTP(w, r)
	}))
	t.Cleanup(front.Close)
	lookupTo(t, map[string][]string{plainHost: {"127.0.0.1"}})
	plain := plainURLOf(t, front, plainHost)

	env := map[string]string{}
	for k, v := range h.env {
		env[k] = v
	}
	delete(env, "FD_URL")
	delete(env, "FD_TOKEN")
	cfgPath, _ := ConfigPath(envOf(env), h.home)
	if err := os.MkdirAll(filepath.Dir(cfgPath), 0o700); err != nil {
		t.Fatal(err)
	}
	cfg := WithPlaintextConsent(Config{Servers: []ServerEntry{{Name: DefaultServerName, URL: plain}}}, DefaultServerName, plain, time.Now())
	if err := SaveConfig(cfgPath, cfg); err != nil {
		t.Fatal(err)
	}
	loginTokenAt(t, cfgPath, plain)
	_, out := h.runEnv(env, "", "doctor")
	mustContain(t, "doctor", out, "평문 동의 있음 · "+plain+" (서버 항목 "+DefaultServerName, "전송 모드 ", "(서버가 말한 값)", "전송 거절 수  ")

	mu.Lock()
	defer mu.Unlock()
	firstHealthz, carried := -1, false
	for i, r := range seen {
		if r.Path == "/healthz" && firstHealthz < 0 {
			firstHealthz = i
		}
		carried = carried || r.Auth == "Bearer "+consentDeviceToken
	}
	if firstHealthz < 0 || seen[firstHealthz].Auth != "" {
		t.Fatalf("doctor 의 첫 /healthz 가 자격증명을 실었다(또는 안 쳤다): %+v", seen)
	}
	if !carried {
		t.Fatalf("전제가 깨졌다 - 동의한 주소로 토큰을 실은 요청이 하나도 없다(무자격증명 판정이 아무것도 안 잰다): %+v", seen)
	}
}

// TestDoctorConsentLines 는 doctor 의 평문 동의 줄이 갈래마다 처방을 싣는다는 것이다(순수 함수).
func TestDoctorConsentLines(t *testing.T) {
	const lan = "http://10.0.0.5:7420"
	pc := PlaintextConsent{Server: "lan", URL: lan, At: time.Now()}
	for _, c := range []struct {
		name   string
		raw    string
		pc     PlaintextConsent
		env    bool
		wants  []string
		absent string
	}{
		{"https", "https://fd.example.internal", PlaintextConsent{}, false, []string{"평문 동의 필요 없음"}, "!"},
		{"루프백", "http://127.0.0.1:7420", PlaintextConsent{}, false, []string{"평문 동의 필요 없음"}, "!"},
		{"있음", lan, pc, false, []string{"평문 동의 있음 · " + lan, "서버 항목 lan"}, "!"},
		{"없음", lan, PlaintextConsent{}, false, []string{"평문 동의 없음 · " + lan, "--" + AllowHTTPFlag + " " + lan}, "!"},
		{"다른 주소의 동의", "http://10.0.0.5:7421", pc, false, []string{"평문 동의 없음 · http://10.0.0.5:7421"}, "있음"},
		{"옛 탈출구", lan, PlaintextConsent{}, true, []string{"옛 탈출구 " + InsecureHTTPEnv + "=1 로 싣는다", "! " + InsecureHTTPEnv + "=1 이 켜져 있다"}, "있음"},
		{"적을 수 없는 이름", "http://bücher.example:7420", PlaintextConsent{}, false, []string{"적을 수 없다"}, "있음"},
	} {
		got := strings.Join(PlaintextConsentLines(c.raw, c.pc, c.env), "\n")
		mustContain(t, c.name, got, c.wants...)
		if strings.Contains(got, c.absent) {
			t.Errorf("%s: %q 가 없어야 한다:\n%s", c.name, c.absent, got)
		}
	}
}

// TestRenderTransportRefusalsReadsTheServersTable 는 doctor 의 전송 거절 수가 서버의 /metrics 꼴(api.RenderMetrics) · 이유 코드 표
// (auth.TransportCodes)를 그대로 읽는다는 것이다. 그 줄이 없으면 옛 판, 못 읽었으면 그렇게 말한다.
func TestRenderTransportRefusalsReadsTheServersTable(t *testing.T) {
	body := api.RenderMetrics(api.MetricsSnapshot{TransportRefused: map[string]uint64{auth.TransportCodes()[1]: 3}})
	got := RenderTransportRefusals(body, nil)
	for i, code := range auth.TransportCodes() {
		want := code + " 0"
		if i == 1 {
			want = code + " 3"
		}
		if !strings.Contains(got, want) {
			t.Fatalf("서버가 낸 %q 를 안 읽었다:\n%s\n--- /metrics\n%s", want, got, body)
		}
	}
	if got := RenderTransportRefusals("flightdeck_requests_total 3\n", nil); !strings.Contains(got, "옛 판") {
		t.Fatalf("그 줄이 없는 서버를 옛 판으로 안 읽었다: %s", got)
	}
	if got := RenderTransportRefusals("", errors.New("x")); !strings.Contains(got, "못 읽었다") {
		t.Fatalf("못 읽은 것을 말하지 않았다: %s", got)
	}
}

// ── 리뷰 고침 ────────────────────────────────────────────────────────────────

// TestAddressLoginCarriesProofOnlyToTheStoredBasePath 는 주소 로그인(fd login <주소>)이 저장된 기기 토큰(proof)을 그 항목의 주소와
// 출처 + **이스케이프된 기준 경로**까지 같은 대상에만 싣는다는 것이다(막음: 출처만 맞대어, 같은 호스트 · 포트의 다른 기준 경로에 한
// 로그인이 /a 의 토큰을 기기 코드 요청 · 교환 본문에 실었다). 승인 화면 주소는 서버가 돌려준 verification_uri 가 아니라 그 대상의
// 기준 주소 + /device 다(서버가 다른 호스트를 내도 사람에게 안 보인다).
func TestAddressLoginCarriesProofOnlyToTheStoredBasePath(t *testing.T) {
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
			m := deviceCodeBody(false)
			m["verification_uri"] = "https://approve.elsewhere.test/device"
			writeJSON(w, http.StatusCreated, m)
		case strings.HasSuffix(r.URL.Path, "/api/v1/device/token"):
			writeJSON(w, http.StatusOK, map[string]string{"token": fresh, "machine_id": "m-stored", "login": "kim", "name": "host"})
		default:
			http.NotFound(w, r)
		}
	})
	stored := srv.URL + "/a"
	for _, c := range []struct {
		base      string
		wantProof bool
	}{{"/a", true}, {"/a/", true}, {"/b", false}, {"", false}, {"/a/b", false}, {"/%61", false}} {
		env, cfgPath := inviteEnv(t, stored)
		storeDeviceToken(t, cfgPath, stored, dev, "m-stored")
		target := srv.URL + c.base
		before := len(srv.requests())
		code, out := runInviteLogin(t, env, strings.NewReader(""), target)
		if code != 0 {
			t.Fatalf("%s: 로그인 실패(%d):\n%s", c.base, code, out)
		}
		reqs := srv.requests()[before:]
		if len(reqs) != 2 {
			t.Fatalf("%s: 요청 %+v - 기기 코드 요청 · 교환 2건이어야 한다", c.base, reqs)
		}
		for _, r := range reqs {
			var body map[string]string
			_ = json.Unmarshal([]byte(r.Body), &body)
			if got := body["proof"] == dev; got != c.wantProof {
				t.Errorf("%s: %s 에 proof 를 실었는가 %v - %v 여야 한다(저장된 기준 경로 /a)", c.base, r.Path, got, c.wantProof)
			}
			if !c.wantProof && strings.Contains(r.Body, dev) {
				t.Errorf("%s: %s 본문에 저장된 토큰이 실렸다", c.base, r.Path)
			}
		}
		verify := strings.TrimRight(target, "/") + api.DeviceVerifyPath
		if !strings.Contains(out, verify+" ") || strings.Contains(out, "approve.elsewhere.test") {
			t.Errorf("%s: 승인 화면 주소가 기준 주소의 %s 가 아니다(서버 값을 썼다):\n%s", c.base, verify, out)
		}
	}
}

// TestServerURLShapeIsRefusedWhereverItComesFrom 는 P2 다: 사용자 정보(user:pass@) · 쿼리 · 프래그먼트가 붙은 서버 주소는 fd setup
// 이 저장하지 않고, fd login 이 아무것도 보내기 전에 서며, FD_URL · 손으로 고친 설정에서 와도 무자격증명 /healthz 까지 보내기 전에
// 거절한다(Go 는 사용자 정보를 Basic 인증으로 싣는다). 거절 글은 사용자 정보의 비밀을 되읊지 않는다.
func TestServerURLShapeIsRefusedWhereverItComesFrom(t *testing.T) {
	const secret = "pw-should-not-echo"
	bads := func(base string) []string {
		u, _ := url.Parse(base)
		return []string{u.Scheme + "://user:" + secret + "@" + u.Host, base + "?x=1", base + "/#frag", base + "/?"}
	}

	h := newHarness(t)
	env := map[string]string{}
	for k, v := range h.env {
		env[k] = v
	}
	delete(env, "FD_URL")
	for _, bad := range bads("https://fd.example.internal:7420") {
		code, out := h.runEnv(env, "", "setup", "--url", bad)
		if code == 0 || !strings.Contains(out, "설정을 저장하지 않았다") || !strings.Contains(out, "fd setup --url") {
			t.Errorf("setup --url %s: 저장을 안 막았다(%d):\n%s", bad, code, out)
		}
		mustNotLeak(t, "setup 거절", out, secret)
		if ep := ResolveEndpoint(envOf(env), h.home); strings.ContainsAny(ep.URL, "?#@") {
			t.Errorf("setup --url %s: 그 꼴을 저장했다: %s", bad, ep.URL)
		}
	}

	srv := newInviteServer(t, func(w http.ResponseWriter, r *http.Request, _ string) { http.NotFound(w, r) })
	for _, bad := range bads(srv.URL) {
		lenv, _ := inviteEnv(t, srv.URL)
		code, out := runInviteLogin(t, lenv, strings.NewReader(""), bad)
		if code == 0 || !strings.Contains(out, "사용자 정보") {
			t.Errorf("login %s: 보내기 전에 안 섰다(%d):\n%s", bad, code, out)
		}
		mustNotLeak(t, "login 거절", out, secret)
	}
	if reqs := srv.requests(); len(reqs) != 0 {
		t.Fatalf("꼴이 나쁜 주소로 로그인 요청이 나갔다: %+v", reqs)
	}

	for _, bad := range bads("http://127.0.0.1:7420") {
		dir := t.TempDir()
		for _, from := range []string{"FD_URL", "설정"} {
			cenv := map[string]string{"FD_STATE_DIR": dir, "HOME": t.TempDir()}
			if from == "FD_URL" {
				cenv["FD_URL"] = bad
			} else if err := SaveConfig(filepath.Join(dir, "config.json"), Config{Servers: []ServerEntry{{Name: DefaultServerName, URL: bad}}}); err != nil {
				t.Fatal(err)
			}
			cli := newClient(ResolveStateDir(envOf(cenv), ""), envOf(cenv), cenv["HOME"], quietLogger())
			rt := &recordingTransport{}
			cli.HTTP.Transport = rt
			_, err := cli.Healthz(context.Background())
			var refused *TransportRefusal
			if !errors.As(err, &refused) || len(rt.seen) != 0 {
				t.Errorf("%s=%s: 무자격증명 /healthz 가 거절이 아니거나 망에 나갔다(%d건): %v", from, bad, len(rt.seen), err)
			}
			if refused != nil && strings.Contains(refused.Reason, secret) {
				t.Errorf("%s=%s: 거절 글이 사용자 정보의 비밀을 되읊었다: %q", from, bad, refused.Reason)
			}
		}
	}
}

// TestRevokedConsentStopsTheSameClient 는 P4 다: 설정에서 읽은 평문 동의로 보내는 클라이언트는 보낼 때마다 그 동의가 아직 살아 있는지
// 다시 잰다 - 같은 클라이언트를 쥔 채 동의 파일을 지우면 다음 요청이 보내기 전에 서고, 다시 적으면 다시 나간다. 그룹이 쓸 수 있게
// 바꿔도(P5) 같은 클라이언트가 선다.
func TestRevokedConsentStopsTheSameClient(t *testing.T) {
	srv := newWireServer(t, nil)
	lookupTo(t, map[string][]string{plainHost: {"127.0.0.1"}})
	plain := plainURLOf(t, srv.Server, plainHost)
	dir := t.TempDir()
	path := consentedConfig(t, dir, plain)
	loginTokenAt(t, path, plain)
	env := map[string]string{"FD_STATE_DIR": dir, "HOME": t.TempDir()}
	cli := newClient(ResolveStateDir(envOf(env), ""), envOf(env), env["HOME"], quietLogger())
	ctx := context.Background()
	var refused *TransportRefusal
	if _, err := cli.Healthz(ctx); err != nil {
		t.Fatalf("동의한 주소로 못 보냈다: %v", err)
	}
	if err := os.Remove(PlaintextConsentPath(path)); err != nil {
		t.Fatal(err)
	}
	if _, err := cli.Healthz(ctx); !errors.As(err, &refused) {
		t.Fatalf("동의 파일을 지웠는데 같은 클라이언트가 거절하지 않았다: %v", err)
	}
	if got := srv.seen(); len(got) != 1 {
		t.Fatalf("철회 뒤에 요청이 나갔다: %+v", got)
	}
	consentedConfig(t, dir, plain)
	if _, err := cli.Healthz(ctx); err != nil {
		t.Fatalf("다시 적은 동의를 같은 클라이언트가 안 읽었다: %v", err)
	}
	if tokenFilePermsMeaningful {
		if err := os.Chmod(PlaintextConsentPath(path), 0o620); err != nil {
			t.Fatal(err)
		}
		if _, err := cli.Healthz(ctx); !errors.As(err, &refused) {
			t.Fatalf("그룹이 쓸 수 있게 바뀐 동의 파일을 같은 클라이언트가 계속 썼다: %v", err)
		}
	}
	if got := srv.seen(); len(got) != 2 {
		t.Fatalf("동의가 산 동안만 나가야 한다(2건): %+v", got)
	}
}

// TestGroupOrOtherWritableConsentFileIsNotUsed 는 P5 다: 꼴이 멀쩡한 동의 파일이라도 그룹 · 남이 쓸 수 있으면 근거로 쓰지 않는다(전송
// 거절 · chmod 600 처방 · 덮어 쓰지 않음). 읽기만 넓은 권한(0640)은 경고뿐이고 동의는 듣는다(대조).
func TestGroupOrOtherWritableConsentFileIsNotUsed(t *testing.T) {
	if !tokenFilePermsMeaningful {
		t.Skip("이 플랫폼의 권한 비트는 누가 쓸 수 있는지를 말하지 않는다")
	}
	const lan = "http://10.0.0.5:7420"
	for _, c := range []struct {
		mode os.FileMode
		used bool
	}{{0o620, false}, {0o602, false}, {0o660, false}, {0o640, true}, {0o600, true}} {
		dir := t.TempDir()
		path := consentedConfig(t, dir, lan)
		loginTokenAt(t, path, lan)
		if err := os.Chmod(PlaintextConsentPath(path), c.mode); err != nil {
			t.Fatal(err)
		}
		env := map[string]string{"FD_STATE_DIR": dir, "HOME": t.TempDir()}
		ep := ResolveEndpoint(envOf(env), env["HOME"])
		if got := ep.PlaintextConsent.URL == lan; got != c.used {
			t.Errorf("%04o: 동의를 썼는가 %v - %v 여야 한다 (경고 %q)", c.mode, got, c.used, ep.Warn)
		}
		cli := newClient(ResolveStateDir(envOf(env), ""), envOf(env), env["HOME"], quietLogger())
		rt := &recordingTransport{}
		cli.HTTP.Transport = rt
		_, err := cli.Healthz(context.Background())
		var refused *TransportRefusal
		if errors.As(err, &refused) == c.used {
			t.Errorf("%04o: 전송 거절 %v - %v 여야 한다: %v", c.mode, refused != nil, !c.used, err)
		}
		if c.used {
			continue
		}
		if !strings.Contains(ep.Warn, "chmod 600") {
			t.Errorf("%04o: 처방(chmod 600)이 없다: %q", c.mode, ep.Warn)
		}
		before, _ := os.ReadFile(PlaintextConsentPath(path))
		if _, err := UpdateConfig(path, func(*Config) error { return nil }); err == nil {
			t.Errorf("%04o: 남이 쓸 수 있는 동의 파일을 덮어 썼다", c.mode)
		}
		if after, _ := os.ReadFile(PlaintextConsentPath(path)); string(after) != string(before) {
			t.Errorf("%04o: 동의 파일이 바뀌었다", c.mode)
		}
	}
}

// TestDoctorEscapeHatchAdviceRecordsWhileTheVariableIsOn 는 P7 이다: 옛 탈출구(FD_INSECURE_HTTP=1)가 켜진 채로 doctor 가 말하는 명령
// (fd setup --allow-http-to <주소>)이 실제로 동의를 적고, 변수를 지운 뒤 그 동의로 그 주소에 싣는다. 탈출구가 켜져 있으면 묻는
// 화면은 묻지도 적지도 않으므로(askPlaintext), 처방은 그 갈래를 말하지 않는다.
func TestDoctorEscapeHatchAdviceRecordsWhileTheVariableIsOn(t *testing.T) {
	const lan = "http://10.0.0.5:7420"
	h := newHarness(t)
	consentTerminalIs(t, true)
	env := map[string]string{}
	for k, v := range h.env {
		env[k] = v
	}
	delete(env, "FD_URL")
	env[InsecureHTTPEnv] = "1"
	if code, out := h.runEnv(env, "y\n", "setup", "--url", lan); code != 0 || strings.Contains(out, "평문 동의 적음") {
		t.Fatalf("탈출구가 켜진 setup 이 실패했거나 묻고 적었다(%d):\n%s", code, out)
	}
	advice := strings.Join(PlaintextConsentLines(lan, PlaintextConsent{}, true), "\n")
	cmd := "fd setup --" + AllowHTTPFlag + " " + lan
	mustContain(t, "doctor 처방", advice, cmd, "변수를 지워라")
	if strings.Contains(advice, "fd login "+lan+" 가") {
		t.Fatalf("처방이 탈출구가 켜진 채로는 적지 않는 갈래(묻는 화면)를 말한다:\n%s", advice)
	}
	code, out := h.runEnv(env, "", strings.Fields(strings.TrimPrefix(cmd, "fd "))...)
	if code != 0 || !strings.Contains(out, "평문 동의 적음 · "+lan) {
		t.Fatalf("처방한 명령이 탈출구가 켜진 채로 동의를 안 적었다(%d):\n%s", code, out)
	}
	delete(env, InsecureHTTPEnv)
	ep := ResolveEndpoint(envOf(env), h.home)
	if ep.PlaintextConsent.URL != lan || CredentialTransportRefusal(ep.URL, true, Credential{}, false, ep.PlaintextConsent.URL) != "" {
		t.Fatalf("변수를 지운 뒤 그 동의로 싣지 못한다: %s · %+v", ep.URL, ep.PlaintextConsent)
	}
}

// peekReader 는 첫 Read 때 그때까지 화면에 나간 글을 적어 두는 입력이다(묻는 글이 답보다 먼저 보이는가).
type peekReader struct {
	out  *bytes.Buffer
	in   io.Reader
	seen *string
}

func (p peekReader) Read(b []byte) (int, error) {
	if *p.seen == "" {
		*p.seen = p.out.String() + "\x00"
	}
	return p.in.Read(b)
}

// TestPlaintextQuestionIsVisibleBeforeTheAnswerInEnglish 는 P8 이다: FD_LANG=en 의 줄 단위 번역 출력에서도 줄바꿈 없는 질문 줄
// `[y/N]:` 이 답을 읽기 전에 화면에 나가 있다(막음: 번역 writer 가 그 줄을 답이 올 때까지 쥐어 사람은 질문 없이 멈춘 터미널을 봤다).
func TestPlaintextQuestionIsVisibleBeforeTheAnswerInEnglish(t *testing.T) {
	consentTerminalIs(t, true)
	plain := "http://" + net.JoinHostPort(plainHost, "7420")
	env, _ := inviteEnv(t, plain)
	env["FD_LANG"] = "en"
	var out bytes.Buffer
	var seen string
	code := run([]string{"login", plain}, envOf(env), peekReader{out: &out, in: strings.NewReader("n\n"), seen: &seen}, &out, io.Discard)
	if code == 0 {
		t.Fatalf("거절한 답으로 로그인이 성공했다:\n%s", out.String())
	}
	if !strings.Contains(seen, "[y/N]") || !strings.Contains(seen, plain) {
		t.Fatalf("답을 읽을 때 질문 줄이 화면에 없다:\n%q", seen)
	}
}

// TestLoginOutboxGateUsesTheFreshConsent 는 P9 다: 저장된 항목 · 토큰은 있고 평문 동의는 없는 기기가 fd login <그 주소>
// --allow-http-to <그 주소> 를 하면, 자격증명을 바꾸기 전의 아웃박스 비우기가 방금 받은 허락으로 그 줄을 보낸다(막음: 설정의 기록만
// 봐서 그 줄이 동의 없음으로 거절돼 남고 로그인이 「남은 줄」로 섰다).
func TestLoginOutboxGateUsesTheFreshConsent(t *testing.T) {
	dev, err := auth.NewToken(auth.DeviceToken)
	if err != nil {
		t.Fatal(err)
	}
	fresh, err := auth.NewToken(auth.DeviceToken)
	if err != nil {
		t.Fatal(err)
	}
	srv := newInviteServer(t, func(w http.ResponseWriter, r *http.Request, _ string) {
		switch r.URL.Path {
		case "/api/v1/judgments":
			writeJSON(w, http.StatusCreated, map[string]any{"ok": true})
		case "/api/v1/device/code":
			writeJSON(w, http.StatusCreated, deviceCodeBody(false))
		case "/api/v1/device/token":
			writeJSON(w, http.StatusOK, map[string]string{"token": fresh, "machine_id": "m-stored", "login": "kim", "name": "host"})
		default:
			http.NotFound(w, r)
		}
	})
	lookupTo(t, map[string][]string{plainHost: {"127.0.0.1"}})
	consentTerminalIs(t, false)
	plain := plainURLOf(t, srv.Server, plainHost)
	env, cfgPath := inviteEnv(t, plain)
	delete(env, "FD_URL")
	storeDeviceToken(t, cfgPath, plain, dev, "m-stored")
	cli := newClient(ResolveStateDir(envOf(env), ""), envOf(env), env["HOME"], quietLogger())
	if cli.Token != dev || cli.PlaintextConsent != "" {
		t.Fatalf("전제: 저장된 토큰을 읽고 동의는 없어야 한다(토큰 %v · 동의 %q)", cli.Token == dev, cli.PlaintextConsent)
	}
	server, principal := OutboxBinding(plain, dev)
	body, _ := json.Marshal(map[string]any{"project": "p", "kind": "decision", "title": "t", "body": "b"})
	if err := cli.Outbox.Append(OutboxEntry{Key: "s:1", At: time.Now().UTC(), Path: "/api/v1/judgments", Body: json.RawMessage(body),
		Server: server, Principal: principal}); err != nil {
		t.Fatal(err)
	}
	code, out := runInviteLogin(t, env, strings.NewReader(""), plain, "--"+AllowHTTPFlag, plain)
	if code != 0 {
		t.Fatalf("방금 받은 허락으로 아웃박스를 못 비워 로그인이 섰다(%d):\n%s", code, out)
	}
	reqs := srv.requests()
	if len(reqs) < 2 || reqs[0].Path != "/api/v1/judgments" || reqs[1].Path != "/api/v1/device/code" {
		t.Fatalf("아웃박스 줄이 기기 코드 요청보다 먼저 그 주소로 안 갔다: %+v", reqs)
	}
	if pending, _ := cli.Outbox.List(); len(pending) != 0 {
		t.Fatalf("보낸 줄이 큐에 남았다: %+v", pending)
	}
}

// TestDialRefusalAfterTheHeadersWereWrittenIsOutcomeUnknown 은 3/4 m2 다: 재사용 연결에서 서버가 멱등 키 요청을 읽고 답 없이 끊으면
// net/http 는 그 요청을 새 연결로 다시 보낸다. 그때 이름이 범위 밖으로 풀려 다이얼이 거절되면, 첫 시도는 이미 서버에 닿았으니 결과
// 모름이다(전송 거절로 읽으면 쓰기가 「안 갔다」로 확정돼 다시 안 보낸다).
func TestDialRefusalAfterTheHeadersWereWrittenIsOutcomeUnknown(t *testing.T) {
	var hits atomic.Int32
	srv := newWireServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/judgments" {
			writeJSON(w, http.StatusOK, map[string]any{"ok": true})
			return
		}
		hits.Add(1)
		conn, _, err := w.(http.Hijacker).Hijack()
		if err == nil {
			_ = conn.Close()
		}
	})
	var public atomic.Bool
	old := plaintextLookup
	plaintextLookup = func(_ context.Context, host string) ([]netip.Addr, error) {
		if host != plainHost {
			return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
		}
		if public.Load() {
			return []netip.Addr{netip.MustParseAddr("198.51.100.7")}, nil
		}
		return []netip.Addr{netip.MustParseAddr("127.0.0.1")}, nil
	}
	t.Cleanup(func() { plaintextLookup = old })
	plain := plainURLOf(t, srv.Server, plainHost)
	dir := t.TempDir()
	loginTokenAt(t, consentedConfig(t, dir, plain), plain)
	env := map[string]string{"FD_STATE_DIR": dir, "HOME": t.TempDir()}
	cli := newClient(ResolveStateDir(envOf(env), ""), envOf(env), env["HOME"], quietLogger())
	ctx := context.Background()
	if _, err := cli.Healthz(ctx); err != nil {
		t.Fatalf("첫 연결을 못 열었다: %v", err)
	}
	public.Store(true)
	_, _, err := cli.do(ctx, http.MethodPost, "/api/v1/judgments", map[string]string{"project": "p"}, "k-1")
	var refused *TransportRefusal
	if hits.Load() != 1 {
		t.Fatalf("전제: 첫 시도가 서버에 한 번 닿아야 한다(%d번): %v", hits.Load(), err)
	}
	if !errors.Is(err, ErrOutcomeUnknown) || errors.As(err, &refused) {
		t.Fatalf("머리를 쓴 뒤의 다이얼 거절이 결과 모름이 아니다: %v", err)
	}
	if !strings.Contains(err.Error(), "198.51.100.7") {
		t.Fatalf("전제: 다시 다이얼이 범위 밖 상대로 거절돼야 한다: %v", err)
	}
}

// TestLogoutRevokesThePlaintextConsent 는 3/4 m5 다: fd logout 이 그 항목의 평문 동의를 함께 거둔다 - 토큰이 없는 항목이어도 동의가
// 있으면 거둔다. 다시 로그인하면 그 주소를 다시 묻는다.
func TestLogoutRevokesThePlaintextConsent(t *testing.T) {
	dir := t.TempDir()
	path := consentedConfig(t, dir, "http://10.0.0.5:7420")
	env := map[string]string{"FD_STATE_DIR": dir, "HOME": t.TempDir(), "FD_LOG": "error", "FD_TIMEOUT": "2s", "FD_PROJECT": "testproj"}
	var out, errb bytes.Buffer
	if code := run([]string{"logout"}, envOf(env), strings.NewReader(""), &out, &errb); code != 0 {
		t.Fatalf("토큰 없는 항목의 로그아웃이 실패했다(%d):\n%s%s", code, out.String(), errb.String())
	}
	mustContain(t, "logout", out.String(), "평문 동의를 거뒀다")
	if pf, found := readConsentFile(t, path); found && len(pf.Consents) != 0 {
		t.Fatalf("동의가 남았다: %+v", pf)
	}
}

// TestLogoutWithATokenRevokesTheDeviceAndTheConsent 는 3/4 m5 의 토큰 있는 갈래다: 평문 동의한 주소의 기기를 그 동의로 서버에서 철회한
// 뒤 토큰 파일과 함께 그 항목의 동의를 지운다 - 다시 로그인하면 그 주소를 다시 묻는다.
func TestLogoutWithATokenRevokesTheDeviceAndTheConsent(t *testing.T) {
	dev, err := auth.NewToken(auth.DeviceToken)
	if err != nil {
		t.Fatal(err)
	}
	srv := newInviteServer(t, func(w http.ResponseWriter, r *http.Request, _ string) {
		switch r.URL.Path {
		case "/api/v1/whoami":
			writeJSON(w, http.StatusOK, map[string]any{"machine_id": "m-stored", "login": "kim"})
		case "/api/v1/devices/m-stored/revoke":
			writeJSON(w, http.StatusOK, map[string]any{"ok": true})
		default:
			http.NotFound(w, r)
		}
	})
	lookupTo(t, map[string][]string{plainHost: {"127.0.0.1"}})
	plain := plainURLOf(t, srv.Server, plainHost)
	env, cfgPath := inviteEnv(t, plain)
	delete(env, "FD_URL")
	storeDeviceToken(t, cfgPath, plain, dev, "m-stored")
	if _, err := UpdateConfig(cfgPath, func(cfg *Config) error {
		*cfg = WithPlaintextConsent(*cfg, DefaultServerName, plain, time.Now())
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	var out, errb bytes.Buffer
	if code := run([]string{"logout"}, envOf(env), strings.NewReader(""), &out, &errb); code != 0 {
		t.Fatalf("로그아웃이 실패했다(%d):\n%s%s", code, out.String(), errb.String())
	}
	mustContain(t, "logout", out.String(), "이 기기를 철회했다", "평문 동의도 거뒀다")
	if reqs := srv.requests(); len(reqs) != 2 || reqs[1].Path != "/api/v1/devices/m-stored/revoke" {
		t.Fatalf("동의한 주소로 철회가 안 갔다: %+v", reqs)
	}
	if pf, found := readConsentFile(t, cfgPath); found && len(pf.Consents) != 0 {
		t.Fatalf("토큰을 지우고 동의는 남겼다: %+v", pf)
	}
}

// TestPublicLiteralIsRefusedBeforeAsking 는 3/4 m5 다: 사설 범위 밖 IP 리터럴 주소는 묻지도(터미널) 플래그로 받지도 않는다 - 적은
// 동의는 연결마다의 판정이 어차피 잇지 않는다.
func TestPublicLiteralIsRefusedBeforeAsking(t *testing.T) {
	const public = "http://198.51.100.7:7420"
	consentTerminalIs(t, true)
	var out strings.Builder
	a := &App{cli: &Client{}, stdin: strings.NewReader("y\n")}
	if got, err := a.askPlaintext(&out, Config{}, public, public, true); err == nil || !strings.Contains(err.Error(), "사설 범위") {
		t.Errorf("범위 밖 리터럴에 준 플래그를 받았다: %+v %v", got, err)
	}
	if got, err := a.askPlaintext(&out, Config{}, public, "", false); err == nil || got.Record || !strings.Contains(err.Error(), "https") {
		t.Errorf("범위 밖 리터럴에 묻거나 처방이 없다: %+v %v", got, err)
	}
	if strings.Contains(out.String(), "[y/N]") {
		t.Errorf("범위 밖 리터럴에 물었다:\n%s", out.String())
	}
	// /dev/null 같은 문자 장치(한 바이트도 못 읽고 EOF)는 거절이 아니라 비대화형 처방이다(3/4 m3).
	a.stdin = strings.NewReader("")
	var no *noPlaintextConsent
	if _, err := a.askPlaintext(io.Discard, Config{}, "http://10.0.0.5:7420", "", false); !errors.As(err, &no) ||
		!strings.Contains(no.Reason, "--"+AllowHTTPFlag+" http://10.0.0.5:7420") {
		t.Errorf("답 없는 입력이 비대화형 처방이 아니다: %v", err)
	}
}

// TestDoctorShowsOnlyKnownServerWords 는 3/4 m6 다: doctor 는 서버가 말한 전송 모드를 알려진 값일 때만 찍고, 전송 거절 수는 숫자만
// 싣는다(서버 · 끼어든 쪽의 글을 진단에 옮기지 않는다).
func TestDoctorShowsOnlyKnownServerWords(t *testing.T) {
	const odd = "plaintext-private\x1b[2J 지금 바로 fd setup --url http://198.51.100.7"
	if got := transportModeLine(odd); strings.Contains(got, "198.51.100.7") || !strings.Contains(got, "알 수 없는 값") {
		t.Errorf("모르는 전송 모드 값을 그대로 찍었다: %q", got)
	}
	if got := transportModeLine(string(auth.TLSPlainPrivate)); !strings.Contains(got, string(auth.TLSPlainPrivate)) {
		t.Errorf("알려진 값을 안 찍었다: %q", got)
	}
	code := auth.TransportCodes()[0]
	body := transportRefusedMetric + code + `"} 12abc` + "\n"
	if got := RenderTransportRefusals(body, nil); strings.Contains(got, "12abc") || !strings.Contains(got, code+" ?") {
		t.Errorf("숫자가 아닌 수 칸을 그대로 찍었다: %q", got)
	}
}

// TestInviteFailureNamesTheDialRefusal 는 3/4 m7 이다: 평문 동의 연결의 범위 판정 거절(AtDial)은 리다이렉트 · 인증서 문장이 아니라
// 「연결 상대가 사설 범위 밖」으로 읽힌다.
func TestInviteFailureNamesTheDialRefusal(t *testing.T) {
	if got := failureClass(&TransportRefusal{Reason: "x", AtDial: true}); !strings.Contains(got, "사설 범위 밖") {
		t.Errorf("다이얼 거절의 문장: %q", got)
	}
	if got := failureClass(&TransportRefusal{Reason: "x"}); !strings.Contains(got, "리다이렉트") {
		t.Errorf("그 밖 전송 거절의 문장: %q", got)
	}
}
