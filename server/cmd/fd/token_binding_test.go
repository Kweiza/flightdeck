package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// 저장된 기기 토큰은 출처만이 아니라 받은 주소의 기준 경로까지 묶인다(StoredToken.BoundTo). 같은 호스트 · 포트의 다른 기준 경로는 앞단
// 프록시 뒤의 다른 서비스일 수 있다 - FD_URL 덮기 · 주소 바꾸기 · 같은 출처 리다이렉트 하나로 Bearer 가 그쪽으로 가면 안 된다.

func TestStoredTokenBindsOriginAndBasePath(t *testing.T) {
	st, ok := storedTokenAt("https://fd.example.internal/a", "fdd_x", "")
	if !ok || st.Base != "/a/" || st.Origin != "https://fd.example.internal:443" {
		t.Fatalf("묶음 꼴이 틀렸다: %+v %v", st, ok)
	}
	for _, c := range []struct {
		url  string
		want bool
	}{
		{"https://fd.example.internal/a", true},
		{"https://fd.example.internal:443/a/", true},
		{"https://FD.example.internal/a", true},
		{"https://fd.example.internal/b", false},
		{"https://fd.example.internal", false},
		{"https://fd.example.internal/a/b", false},
		{"https://fd.example.internal/ab", false},
		{"https://fd.example.internal/A", false},
		{"https://fd.example.internal/x/../a", false},
		{"https://fd.example.internal/%61", false},
		{"https://fd.example.internal:8443/a", false},
		{"http://fd.example.internal/a", false},
	} {
		if got := st.BoundTo(c.url); got != c.want {
			t.Errorf("%s: %v, %v 여야 한다", c.url, got, c.want)
		}
	}
	root, _ := storedTokenAt("https://fd.example.internal:443/", "fdd_x", "")
	if root.Base != "/" || !root.BoundTo("https://fd.example.internal") || root.BoundTo("https://fd.example.internal/a") {
		t.Fatalf("뿌리 묶음이 틀렸다: %+v", root)
	}
	if legacy := (StoredToken{Origin: st.Origin, Token: "fdd_x"}); legacy.BoundTo("https://fd.example.internal") {
		t.Fatal("기준 경로를 못 채운 옛 꼴 토큰이 묶였다 - 읽는 자리가 채우기 전에는 아무 데도 안 싣는다")
	}
}

// saveBoundServer 는 서버 항목 하나(entryURL)와 그 토큰 파일을 쓴다. tokenURL 이 비면 기준 경로 칸이 없는 옛 꼴 토큰 파일이다.
func saveBoundServer(t *testing.T, path, entryURL, tokenURL, token string) {
	t.Helper()
	if err := SaveConfig(path, Config{Servers: []ServerEntry{{Name: DefaultServerName, URL: entryURL}}}); err != nil {
		t.Fatal(err)
	}
	st, _ := storedTokenAt(entryURL, token, "")
	if tokenURL != "" {
		st, _ = storedTokenAt(tokenURL, token, "")
	} else {
		st.Base = ""
	}
	if err := SaveToken(path, DefaultServerName, st); err != nil {
		t.Fatal(err)
	}
}

func TestTokenForDoesNotCarryToAnotherBasePath(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	const a, b = "https://fd.example.internal/a", "https://fd.example.internal/b"
	saveBoundServer(t, path, a, a, "fdd_token-of-a")
	cfg, _, _ := LoadConfig(path)
	if tf, found, _, _ := cfg.TokenFor(path, DefaultServerName, a); !found || tf.Token != "fdd_token-of-a" {
		t.Fatalf("받은 주소로 토큰을 안 싣는다: %+v", tf)
	}
	_, found, why, _ := cfg.TokenFor(path, DefaultServerName, b)
	if found || !strings.Contains(why, "/a") {
		t.Fatalf("같은 출처의 다른 기준 경로로 토큰을 싣는다(found=%v why=%q)", found, why)
	}

	// 기준 경로 칸이 없는 옛 꼴 토큰 파일은 판정 자리(TokenFor)가 지금 주소에서 경로를 추정하지 않는다 - 못박히기 전에는 어디에도 안
	// 싣는다(못박기는 LoadConfig 의 pinLegacyTokenFiles 한 자리다).
	saveBoundServer(t, path, a, "", "fdd_legacy")
	cfg, _, _, _ = readConfig(path)
	for _, u := range []string{a, b} {
		if _, found, _, _ := cfg.TokenFor(path, DefaultServerName, u); found {
			t.Fatalf("못박히지 않은 옛 꼴 토큰을 %s 로 싣는다 - 지금 주소에서 기준 경로를 추정했다", u)
		}
	}
}

// tokenFileOf 는 서버 항목 server 의 토큰 파일을 날것과 해석한 꼴로 읽는다.
func tokenFileOf(t *testing.T, path, server string) (string, StoredToken) {
	t.Helper()
	raw, err := os.ReadFile(TokenPath(path, server))
	if err != nil {
		t.Fatal(err)
	}
	var st StoredToken
	if err := json.Unmarshal(raw, &st); err != nil {
		t.Fatalf("토큰 파일을 해석하지 못했다: %v", err)
	}
	return string(raw), st
}

// TestLegacyTokenIsPinnedOnFirstReadAndDoesNotFollowAnOldWriter 는 옛 판 설정 작성자 + 새 판 판독자 조합이다: 기준 경로 칸이 없는 옛
// 꼴 토큰 파일을 새 판이 처음 읽으면 그때 주소(/a)의 기준 경로로 못박아 다시 쓰고(0600 · 토큰 · 기기 id 그대로), 그 뒤 옛 판 fd setup
// --url 이 같은 출처의 다른 기준 경로(/b)로 설정만 바꿔도(토큰 파일은 안 건드린다) 그 토큰은 /b 로 안 실린다.
func TestLegacyTokenIsPinnedOnFirstReadAndDoesNotFollowAnOldWriter(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	const a, b = "https://fd.example.internal/a", "https://fd.example.internal/b"
	legacyTok := "fdd_" + strings.Repeat("L", 43)
	saveBoundServer(t, path, a, "", legacyTok)
	st0, _ := storedTokenAt(a, legacyTok, "dev-legacy")
	st0.Base = ""
	if err := SaveToken(path, DefaultServerName, st0); err != nil {
		t.Fatal(err)
	}
	if raw, st := tokenFileOf(t, path, DefaultServerName); st.Base != "" || strings.Contains(raw, `"base"`) {
		t.Fatalf("전제: 옛 꼴 토큰 파일이 아니다: %s", raw)
	}
	env := envOf(map[string]string{"FD_STATE_DIR": dir})
	if ep := ResolveEndpointFor(env, "/h", "", ""); ep.URL != a || ep.Token != legacyTok || !ep.DeviceLogin {
		t.Fatalf("새 판의 첫 읽기가 옛 꼴 토큰을 그때 주소로 안 싣는다: %s %q (%s · 경고 %q)", ep.URL, ep.Token, ep.TokenSource, ep.Warn)
	}
	raw, st := tokenFileOf(t, path, DefaultServerName)
	if st.Base != "/a/" || st.Origin != st0.Origin || st.Token != legacyTok || st.DeviceID != "dev-legacy" {
		t.Fatalf("첫 읽기가 그때 주소의 기준 경로로 못박지 않았다: %s", raw)
	}
	if tokenFilePermsMeaningful {
		if fi, err := os.Stat(TokenPath(path, DefaultServerName)); err != nil || fi.Mode().Perm() != 0o600 {
			t.Fatalf("못박은 토큰 파일 권한이 0600 이 아니다: %v %v", fi.Mode().Perm(), err)
		}
	}

	// 옛 판 fd setup --url: 설정의 항목 주소만 /b 로 바꾼다(그 판은 기준 경로를 몰라 토큰 파일을 다시 쓰지 않는다).
	if err := SaveConfig(path, Config{Servers: []ServerEntry{{Name: DefaultServerName, URL: b}}}); err != nil {
		t.Fatal(err)
	}
	ep := ResolveEndpointFor(env, "/h", "", "")
	if ep.URL != b || ep.Token != "" || !strings.Contains(ep.TokenSource, "안 싣는다") {
		t.Fatalf("옛 판이 기준 경로를 바꾼 뒤 못박은 토큰이 새 경로로 실렸다: %s %q (%s)", ep.URL, ep.Token, ep.TokenSource)
	}
	if again, _ := tokenFileOf(t, path, DefaultServerName); again != raw {
		t.Fatalf("못박은 토큰 파일을 다시 고쳐 썼다:\n전 %s\n후 %s", raw, again)
	}
}

// TestLegacyTokenOfAnotherOriginIsNotPinned 는 토큰 출처가 항목 주소의 출처와 다른 옛 꼴 토큰을 못박지 않는가다 - 파일 그대로, 어느
// 주소로도 안 싣는다(지금처럼).
func TestLegacyTokenOfAnotherOriginIsNotPinned(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	const entry = "https://fd.example.internal/a"
	saveBoundServer(t, path, entry, "", "fdd_legacy")
	st, _ := storedTokenAt("https://other.example.internal/a", "fdd_legacy", "")
	st.Base = ""
	if err := SaveToken(path, DefaultServerName, st); err != nil {
		t.Fatal(err)
	}
	before, _ := tokenFileOf(t, path, DefaultServerName)
	cfg, _, _ := LoadConfig(path)
	if after, _ := tokenFileOf(t, path, DefaultServerName); after != before {
		t.Fatalf("다른 출처의 옛 꼴 토큰을 못박았다:\n전 %s\n후 %s", before, after)
	}
	for _, u := range []string{entry, "https://other.example.internal/a"} {
		if _, found, _, _ := cfg.TokenFor(path, DefaultServerName, u); found {
			t.Fatalf("다른 출처의 옛 꼴 토큰을 %s 로 싣는다", u)
		}
	}
}

// TestLegacyTokenPinFailureSendsNothing 은 못박기를 못 쓰면(토큰 디렉토리에 쓸 수 없다) 경고를 내고 그 토큰을 안 싣는가다 - 지금 주소로
// 추정해 싣는 쪽으로 떨어지지 않는다.
func TestLegacyTokenPinFailureSendsNothing(t *testing.T) {
	if !tokenFilePermsMeaningful || os.Geteuid() == 0 {
		t.Skip("디렉토리 쓰기 권한으로 쓰기를 막을 수 없는 환경이다")
	}
	path := filepath.Join(t.TempDir(), "config.json")
	const a = "https://fd.example.internal/a"
	saveBoundServer(t, path, a, "", "fdd_legacy")
	tokens := filepath.Dir(TokenPath(path, DefaultServerName))
	if err := os.Chmod(tokens, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(tokens, 0o700) })
	cfg, _, warn := LoadConfig(path)
	if !strings.Contains(warn, "못박지 못했다") || strings.Contains(warn, "fdd_legacy") {
		t.Fatalf("못박기 실패를 말하지 않거나 토큰 값을 실었다: %q", warn)
	}
	if _, found, _, _ := cfg.TokenFor(path, DefaultServerName, a); found {
		t.Fatal("못박지 못한 옛 꼴 토큰을 지금 주소로 싣는다")
	}
}

// TestTokenSourceDecidesDeviceLogin 은 평문 동의 판정이 쓰는 출처(DeviceLogin)가 값의 꼴이 아니라 자리로 갈리는가다: 기기 로그인 토큰
// 파일의 기기 토큰만 참이고, 기기 토큰 꼴의 FD_TOKEN · config.json 공용 토큰 칸은 거짓이다.
func TestTokenSourceDecidesDeviceLogin(t *testing.T) {
	const u = "https://fd.example.internal:7420"
	device := "fdd_" + strings.Repeat("D", 43)
	resolve := func(t *testing.T, setup func(path string), env map[string]string) Endpoint {
		t.Helper()
		dir := t.TempDir()
		path := filepath.Join(dir, "config.json")
		if err := SaveConfig(path, Config{Servers: []ServerEntry{{Name: DefaultServerName, URL: u}}}); err != nil {
			t.Fatal(err)
		}
		setup(path)
		env["FD_STATE_DIR"] = dir
		return ResolveEndpointFor(envOf(env), "/h", "", "")
	}
	if ep := resolve(t, func(path string) {
		st, _ := storedTokenAt(u, device, "dev-1")
		if err := SaveToken(path, DefaultServerName, st); err != nil {
			t.Fatal(err)
		}
	}, map[string]string{}); ep.Token != device || !ep.DeviceLogin {
		t.Fatalf("토큰 파일의 기기 토큰이 기기 로그인 출처가 아니다: %q %v (%s)", ep.Token, ep.DeviceLogin, ep.TokenSource)
	}
	if ep := resolve(t, func(path string) {
		st, _ := storedTokenAt(u, device, "dev-1")
		if err := SaveToken(path, DefaultServerName, st); err != nil {
			t.Fatal(err)
		}
	}, map[string]string{"FD_TOKEN": device}); ep.Token != device || ep.DeviceLogin {
		t.Fatalf("기기 토큰 꼴의 FD_TOKEN 이 기기 로그인 출처로 잡혔다: %v (%s)", ep.DeviceLogin, ep.TokenSource)
	}
	if ep := resolve(t, func(path string) {
		if err := SaveConfig(path, Config{URL: u, Token: device, Servers: []ServerEntry{{Name: DefaultServerName, URL: u}}}); err != nil {
			t.Fatal(err)
		}
	}, map[string]string{}); ep.Token != device || ep.DeviceLogin {
		t.Fatalf("기기 토큰 꼴의 공용 토큰 칸이 기기 로그인 출처로 잡혔다: %q %v (%s)", ep.Token, ep.DeviceLogin, ep.TokenSource)
	}
	if ep := resolve(t, func(path string) {
		st, _ := storedTokenAt(u, "shared-in-token-file", "")
		if err := SaveToken(path, DefaultServerName, st); err != nil {
			t.Fatal(err)
		}
	}, map[string]string{}); ep.Token != "shared-in-token-file" || ep.DeviceLogin {
		t.Fatalf("토큰 파일의 공용 토큰(fd setup --token)이 기기 로그인 출처로 잡혔다: %v", ep.DeviceLogin)
	}
}

// TestFDURLToAnotherBasePathLeavesTheStoredTokenBehind 는 FD_URL 로 같은 호스트 · 포트의 다른 기준 경로를 주면 저장된 토큰이 안 따라가는가다.
func TestFDURLToAnotherBasePathLeavesTheStoredTokenBehind(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	const a, b = "https://fd.example.internal/a", "https://fd.example.internal/b"
	saveBoundServer(t, path, a, a, "fdd_token-of-a")
	if ep := ResolveEndpointFor(envOf(map[string]string{"FD_STATE_DIR": dir}), "/h", "", ""); ep.URL != a || ep.Token != "fdd_token-of-a" {
		t.Fatalf("전제: 항목 주소로 토큰을 안 싣는다: %s %q (%s)", ep.URL, ep.Token, ep.TokenSource)
	}
	ep := ResolveEndpointFor(envOf(map[string]string{"FD_STATE_DIR": dir, "FD_URL": b}), "/h", "", "")
	if ep.URL != b || ep.Token != "" || !strings.Contains(ep.TokenSource, "안 싣는다") {
		t.Fatalf("FD_URL 의 다른 기준 경로로 저장된 토큰이 실렸다: %s %q (%s)", ep.URL, ep.Token, ep.TokenSource)
	}
}

// TestSetupURLPinsALegacyTokenToTheOldBasePath 는 fd setup --url 로 같은 출처의 다른 기준 경로로 옮길 때 옛 꼴 토큰(기준 경로 칸 없음)이
// 새 기준 경로를 따라가지 않는가다 - 저장은 그 토큰을 옛 주소로 못박아 다시 쓴다.
func TestSetupURLPinsALegacyTokenToTheOldBasePath(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	const a, b = "https://fd.example.internal/a", "https://fd.example.internal/b"
	saveBoundServer(t, path, a, "", "fdd_legacy")
	cfg, _, _, _ := readConfig(path) // 못박기(LoadConfig) 전의 읽기 - 잠금 안에서 다시 세우는 계획이 보는 꼴이다
	p, err := PlanSetupSave(cfg, path, b, "", false)
	if err != nil || !p.Changed || p.Token == nil || p.Token.Base != "/a/" || !strings.Contains(p.TokenLabel, "안 싣는다") {
		t.Fatalf("옛 꼴 토큰을 옛 기준 경로로 못박지 않았다: %+v %v", p, err)
	}
	if err := p.Apply(path); err != nil {
		t.Fatal(err)
	}
	cfg, _, _ = LoadConfig(path)
	if cfg.Servers[0].URL != b {
		t.Fatalf("주소가 안 바뀌었다: %q", cfg.Servers[0].URL)
	}
	if _, found, _, _ := cfg.TokenFor(path, DefaultServerName, b); found {
		t.Fatal("주소를 바꾼 뒤 옛 꼴 토큰이 새 기준 경로로 실린다")
	}
	raw, _ := os.ReadFile(TokenPath(path, DefaultServerName))
	var st StoredToken
	if json.Unmarshal(raw, &st) != nil || st.Base != "/a/" || st.Token != "fdd_legacy" {
		t.Fatalf("토큰 파일이 옛 주소로 못박히지 않았다: %s", raw)
	}

	// 기준 경로가 그대로인 저장(같은 주소)은 옛 꼴 파일을 고쳐 쓰지 않는다(다음 LoadConfig 가 같은 값으로 못박는다) - 그 토큰은 그 주소에
	// 묶인 것으로 보고, 관문도 그 토큰으로 잰다.
	saveBoundServer(t, path, a, "", "fdd_legacy")
	cfg, _, _, _ = readConfig(path)
	if p, err := PlanSetupSave(cfg, path, a+"/", "", false); err != nil || p.Changed || p.Token != nil ||
		p.GateCred != (Credential{Token: "fdd_legacy"}) || !strings.Contains(p.TokenLabel, "묶음") {
		t.Fatalf("같은 주소인데 토큰을 다시 쓰거나 그 토큰을 못 봤다: %+v %v", p, err)
	}
}

// TestMirrorTokenIsClearedWhenTheBasePathChanges 는 거울 칸(공용 토큰)이 같은 출처의 다른 기준 경로로 주소가 바뀌면 비워지는가다 - 옛 판
// 리더는 그 토큰을 바뀐 주소로 그대로 보낸다.
func TestMirrorTokenIsClearedWhenTheBasePathChanges(t *testing.T) {
	cfg := Config{URL: "https://fd.example.internal/a", Token: "shared", Servers: []ServerEntry{{Name: DefaultServerName, URL: "https://fd.example.internal/b"}}}
	if got := syncMirror(cfg); got.Token != "" || got.URL != "https://fd.example.internal/b" {
		t.Fatalf("다른 기준 경로로 바뀌었는데 거울 토큰이 남았다: %+v", got)
	}
	cfg.Servers[0].URL = "https://fd.example.internal/a/"
	if got := syncMirror(cfg); got.Token != "shared" {
		t.Fatalf("같은 주소인데 거울 토큰을 지웠다: %+v", got)
	}
	m, ok := (&Config{URL: "https://fd.example.internal/a", Token: "shared"}).mirrorToken()
	if !ok || !m.BoundTo("https://fd.example.internal/a") || m.BoundTo("https://fd.example.internal/b") {
		t.Fatalf("거울 토큰이 거울 주소의 기준 경로에 안 묶였다: %+v", m)
	}
}

// TestLoginClaimDoesNotProveWithATokenOfAnotherBasePath 는 주소 로그인이 항목 주소와 같은 주소여도 그 토큰이 다른 기준 경로에서 받은
// 것이면 proof 로 싣지 않는가다.
func TestLoginClaimDoesNotProveWithATokenOfAnotherBasePath(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	const a, b = "https://fd.example.internal/a", "https://fd.example.internal/b"
	dev := "fdd_" + strings.Repeat("d", 43)
	saveBoundServer(t, path, a, a, dev)
	cfg, _, _ := LoadConfig(path)
	if c := loginClaim(cfg, path, DefaultServerName, a, "m-1", false); c.Proof != dev {
		t.Fatalf("전제: 같은 주소의 기기 토큰을 proof 로 안 싣는다: %+v", c)
	}
	saveBoundServer(t, path, a, b, dev)
	cfg, _, _ = LoadConfig(path)
	if c := loginClaim(cfg, path, DefaultServerName, a, "m-1", false); c.Proof != "" {
		t.Fatal("다른 기준 경로에서 받은 토큰을 proof 로 실었다")
	}
}

// TestBearerRequestDoesNotFollowARedirectOutsideTheBasePath 는 Bearer 를 실은 요청이 같은 출처의 기준 경로 밖 리다이렉트를 따라가지 않는가다
// (net/http 는 같은 호스트로 가는 리다이렉트에 Authorization 을 그대로 다시 싣는다). 기준 경로 안 리다이렉트는 따라가고, 토큰 없는 요청은
// 그대로다. 이미 더 엄격한 판정(전부 거절)을 건 클라이언트는 그 판정이 먼저다.
func TestBearerRequestDoesNotFollowARedirectOutsideTheBasePath(t *testing.T) {
	var outside []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/b/"):
			outside = append(outside, r.Header.Get("Authorization"))
			_, _ = w.Write([]byte(`{}`))
		case r.URL.Path == "/a/away":
			http.Redirect(w, r, "/b/x", http.StatusTemporaryRedirect)
		case r.URL.Path == "/a/inside":
			http.Redirect(w, r, "/a/ok", http.StatusTemporaryRedirect)
		case r.URL.Path == "/a/ok":
			if r.Header.Get("Authorization") == "" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_, _ = w.Write([]byte(`{}`))
		}
	}))
	t.Cleanup(srv.Close)
	ctx := context.Background()
	c, _ := newServerClient(srv.URL+"/a", Credential{Token: strings.Repeat("r", 32)}, "", "", "", false, 5*time.Second, quietLogger())
	_, _, err := c.do(ctx, http.MethodGet, "/away", nil, "")
	var refused *TransportRefusal
	if !errors.As(err, &refused) || Unreachable(err, 0) {
		t.Fatalf("기준 경로 밖 리다이렉트가 전송 거절이 아니다: %v", err)
	}
	if len(outside) != 0 {
		t.Fatalf("Bearer 를 싣고 기준 경로 밖으로 따라갔다(%d건)", len(outside))
	}
	if _, _, err := c.do(ctx, http.MethodGet, "/inside", nil, ""); err != nil {
		t.Fatalf("기준 경로 안 리다이렉트를 못 따라갔거나 토큰을 뗐다: %v", err)
	}

	bare, _ := newServerClient(srv.URL+"/a", Credential{}, "", "", "", false, 5*time.Second, quietLogger())
	if _, _, err := bare.do(ctx, http.MethodGet, "/away", nil, ""); err != nil || len(outside) != 1 || outside[0] != "" {
		t.Fatalf("토큰 없는 요청의 리다이렉트 동작이 바뀌었다: %v %q", err, outside)
	}

	strict := *c
	hc := *c.HTTP
	hc.CheckRedirect = refuseRedirect
	strict.HTTP = &hc
	if _, _, err := strict.do(ctx, http.MethodGet, "/inside", nil, ""); !errors.As(err, &refused) || !strings.Contains(err.Error(), "첨부") {
		t.Fatalf("전부 거절을 건 클라이언트가 기준 경로 안 리다이렉트를 따라갔다(덮어 풀렸다): %v", err)
	}
}
