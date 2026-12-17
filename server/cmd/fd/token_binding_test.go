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

	// 기준 경로 칸이 없는 옛 꼴 토큰 파일은 항목의 지금 주소(/a)의 기준 경로로 본다 - /b 로는 안 간다. 읽기는 파일을 안 고친다.
	saveBoundServer(t, path, a, "", "fdd_legacy")
	before, _ := os.ReadFile(TokenPath(path, DefaultServerName))
	cfg, _, _ = LoadConfig(path)
	if _, found, _, _ := cfg.TokenFor(path, DefaultServerName, a); !found {
		t.Fatal("옛 꼴 토큰을 항목 주소로 안 싣는다")
	}
	if _, found, _, _ := cfg.TokenFor(path, DefaultServerName, b); found {
		t.Fatal("옛 꼴 토큰을 같은 출처의 다른 기준 경로로 싣는다")
	}
	if after, _ := os.ReadFile(TokenPath(path, DefaultServerName)); string(after) != string(before) {
		t.Fatalf("읽는 자리에서 토큰 파일을 고쳐 썼다:\n전 %s\n후 %s", before, after)
	}
}

// TestFDURLToAnotherBasePathLeavesTheStoredTokenBehind 는 FD_URL 로 같은 호스트 · 포트의 다른 기준 경로를 주면 저장된 토큰이 안 따라가는가다.
func TestFDURLToAnotherBasePathLeavesTheStoredTokenBehind(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	const a, b = "https://fd.example.internal/a", "https://fd.example.internal/b"
	saveBoundServer(t, path, a, a, "fdd_token-of-a")
	if ep := ResolveEndpointFor(envOf(map[string]string{"FD_STATE_DIR": dir}), "/h", ""); ep.URL != a || ep.Token != "fdd_token-of-a" {
		t.Fatalf("전제: 항목 주소로 토큰을 안 싣는다: %s %q (%s)", ep.URL, ep.Token, ep.TokenSource)
	}
	ep := ResolveEndpointFor(envOf(map[string]string{"FD_STATE_DIR": dir, "FD_URL": b}), "/h", "")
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
	cfg, _, _ := LoadConfig(path)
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

	// 기준 경로가 그대로인 저장(같은 주소)은 옛 꼴 파일을 고쳐 쓰지 않는다.
	saveBoundServer(t, path, a, "", "fdd_legacy")
	cfg, _, _ = LoadConfig(path)
	if p, err := PlanSetupSave(cfg, path, a+"/", "", false); err != nil || p.Changed || p.Token != nil {
		t.Fatalf("같은 주소인데 토큰을 다시 쓴다: %+v %v", p, err)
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
	c, _ := newServerClient(srv.URL+"/a", strings.Repeat("r", 32), "", "", "", false, 5*time.Second, quietLogger())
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

	bare, _ := newServerClient(srv.URL+"/a", "", "", "", "", false, 5*time.Second, quietLogger())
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
