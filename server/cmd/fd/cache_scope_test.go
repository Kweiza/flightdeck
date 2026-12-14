package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// 캐시 범위는 서버(정규화한 기준 URL)와 주체(토큰 지문)로 갈린다. 같은 서버를 다르게 적은 주소는 같은 범위다.
func TestCacheScopeSeparatesServerAndPrincipal(t *testing.T) {
	const tok = "fdd_secret-token-value"
	base := CacheScope("https://fd.example:8443/ledger", tok)
	for _, same := range []string{"https://FD.example:8443/ledger/", " https://fd.example:8443/ledger "} {
		if got := CacheScope(same, " "+tok+" "); got != base {
			t.Errorf("같은 서버 · 같은 토큰인데 범위가 갈렸다: %q → %s, 기준 %s", same, got, base)
		}
	}
	for name, other := range map[string]string{
		"다른 토큰":    CacheScope("https://fd.example:8443/ledger", "fdd_other"),
		"토큰 없음":    CacheScope("https://fd.example:8443/ledger", ""),
		"다른 호스트":   CacheScope("https://fd2.example:8443/ledger", tok),
		"다른 기준 경로": CacheScope("https://fd.example:8443/other", tok),
		"다른 포트":    CacheScope("https://fd.example:9443/ledger", tok),
	} {
		if other == base {
			t.Errorf("%s 인데 범위가 같다: %s", name, other)
		}
	}
	if strings.Contains(base, tok) || strings.ContainsAny(base, "/\\.") || len(base) != 32 {
		t.Errorf("범위 이름이 토큰을 담거나 폴더 이름으로 못 쓴다: %q", base)
	}
}

// 같은 상태 폴더에서 계정(토큰) · 서버 항목을 바꾸면, 서버에 못 닿을 때 앞 주체의 응답을 못 읽는다. 같은 주체는 그대로 읽는다.
func TestOfflineReadNeverReplaysAnotherCredentialsCache(t *testing.T) {
	const path = "/api/v1/board?project=p"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"holder_ends":[{"card":"c1","end":"session_end"}]}`))
	}))
	other := httptest.NewServer(http.NotFoundHandler())
	otherURL := other.URL
	other.Close() // 닿지 않는 다른 서버 항목

	sd := StateDir{Path: t.TempDir()}
	cliOf := func(url, token string) *Client {
		return &Client{
			URL: url, Token: token,
			HTTP:  &http.Client{Timeout: time.Second},
			Cache: newCache(sd), // 실행마다 새 프로세스처럼 새 Cache
			Log:   quietLogger(),
			Now:   func() time.Time { return time.Now().UTC() },
		}
	}
	ctx := context.Background()
	if res, err := cliOf(srv.URL, "fdd_account_a").Read(ctx, path); err != nil || !res.Fresh {
		t.Fatalf("전제: 살아 있는 서버 읽기 실패(fresh=%v): %v", res.Fresh, err)
	}
	url := srv.URL
	srv.Close()

	for name, cli := range map[string]*Client{
		"다른 계정 토큰":      cliOf(url, "fdd_account_b"),
		"토큰 없음":         cliOf(url, ""),
		"다른 서버 · 같은 토큰": cliOf(otherURL, "fdd_account_a"),
	} {
		res, err := cli.Read(ctx, path)
		if err == nil || len(res.Body) != 0 {
			t.Errorf("%s: 앞 주체의 캐시를 재생했다(err=%v): %s", name, err, res.Body)
		}
		if lc := cli.cache().LastContact(); !lc.IsZero() {
			t.Errorf("%s: 앞 주체의 마지막 접속(%s)을 이 자격증명의 것으로 셌다", name, lc)
		}
	}

	res, err := cliOf(url+"/", " fdd_account_a ").Read(ctx, path)
	if err != nil || res.Fresh || !strings.Contains(string(res.Body), "holder_ends") || res.Banner == "" {
		t.Fatalf("같은 주체 · 같은 서버인데 캐시를 못 읽었다(fresh=%v banner=%q): %v", res.Fresh, res.Banner, err)
	}
}

// 범위 없이 쌓인 옛 판 캐시 칸(캐시 폴더 바로 아래 .json)은 읽히지 않고, 새 판의 첫 Put 이 지운다. 임시 파일 · 범위 폴더는 안 건드린다.
func TestLegacyFlatCacheIsNeverReadAndIsPruned(t *testing.T) {
	const path = "/api/v1/board?project=p"
	root := t.TempDir()
	legacy := filepath.Join(root, CacheKey(path))
	tmp := filepath.Join(root, CacheKey(path)+".abc.tmp")
	for _, f := range []string{legacy, tmp} {
		if err := os.WriteFile(f, []byte(`{"at":"2026-01-01T00:00:00Z","path":"`+path+`","body":{"holder_ends":[1]}}`), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	c := &Cache{dir: root}
	s := c.For("http://127.0.0.1:1", "fdd_x")
	if e, err := s.Get(path); err == nil {
		t.Fatalf("옛 판 칸(범위 모름)을 읽었다: %s", e.Body)
	}
	if lc := s.LastContact(); !lc.IsZero() {
		t.Fatalf("옛 판 칸의 시각(%s)을 마지막 접속으로 셌다", lc)
	}
	if _, err := os.Stat(legacy); err != nil {
		t.Fatalf("전제: 읽기만으로 옛 칸이 사라졌다(지우기는 Put 몫): %v", err)
	}
	if err := s.Put("/other", []byte(`{}`), time.Now()); err != nil {
		t.Fatalf("Put 실패: %v", err)
	}
	if _, err := os.Stat(legacy); !os.IsNotExist(err) {
		t.Fatalf("첫 Put 뒤에도 옛 판 칸이 남았다: %v", err)
	}
	if _, err := os.Stat(tmp); err != nil {
		t.Fatalf("옛 판이 쓰는 중일 수 있는 임시 파일을 지웠다: %v", err)
	}
	if _, err := s.Get("/other"); err != nil {
		t.Fatalf("범위 칸을 정리가 지웠다: %v", err)
	}
	// 옛 판 바이너리가 다시 써도 이 프로세스는 다시 훑지 않고(한 번), 끝내 읽지도 않는다.
	if err := os.WriteFile(legacy, []byte(`{"at":"2026-01-01T00:00:00Z","path":"`+path+`","body":{}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Get(path); err == nil {
		t.Fatal("다시 쓰인 옛 판 칸을 읽었다")
	}
}
