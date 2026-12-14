package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/kweiza/flightdeck/internal/service"
	"github.com/kweiza/flightdeck/internal/window"
)

// ★ 증표는 비밀이다: 일반 pick(CLI 단독 · 묶음, MCP 단독 · 묶음)의 본문은 이 창의 증표 파일이 지금 서버의 범위일 때만 window_cred 를 싣는다.
// 다른 서버가 발급한 증표 · 파일 없음이면 키째 없다(창 식별은 실어도 된다 - 비밀이 아니다). 넘겨받기 경로(takeProof)만이 아니라 선점
// 경로(claimProof)도 같은 관문을 지나는지 잠근다.
func TestPickCarriesTheWindowCredOnlyInScope(t *testing.T) {
	r := newWcredRig(t)
	app := newApp(envOf(r.env("cc-a")), quietLogger(), r.cwd, strings.NewReader(""))
	cred := newCred(t)
	r.reply = func(int, map[string]any) (int, string) {
		return http.StatusOK, `{"session":{"ID":"s-1","Project":"testproj","CCSessionID":"cc-a"},"project":{"id":"testproj"}}`
	}
	dir := filepath.Join(r.state, wcredDirName)
	visits := []wcredVisit{{CC: "cc-a", Visit: 7}}
	write := func(scope string) {
		t.Helper()
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		raw, _ := json.Marshal(wcredFile{V: wcredV, MachineID: r.k.MachineID, ClaudePID: r.k.ClaudePID, ClaudeStarted: r.k.Started,
			Window: windowIDOf(r.k.ClaudePID, r.k.Started), Scope: scope, Cred: cred, Visits: visits})
		if err := os.WriteFile(filepath.Join(dir, r.k.FileName()), raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	lastClaim := func() map[string]any {
		t.Helper()
		r.mu.Lock()
		defer r.mu.Unlock()
		if len(r.claims) == 0 {
			t.Fatal("선점 요청이 없었다")
		}
		c := r.claims[len(r.claims)-1]
		r.claims = nil
		return c
	}
	be := newMCPBackend(app)
	be.win = r.k
	paths := map[string]func(){
		"CLI 단독": func() {
			run([]string{"pick", "a"}, envOf(r.env("cc-a")), strings.NewReader(""), io.Discard, io.Discard)
		},
		"CLI 묶음": func() {
			run([]string{"pick", "a", "b"}, envOf(r.env("cc-a")), strings.NewReader(""), io.Discard, io.Discard)
		},
		"MCP 단독": func() {
			_, _ = be.Pick(context.Background(), service.PickInput{Project: "testproj", SessionID: "s-1", SessionCC: "cc-a", ItemID: "a"})
		},
		"MCP 묶음": func() {
			_, _ = be.Pick(context.Background(), service.PickInput{Project: "testproj", SessionID: "s-1", SessionCC: "cc-a", ItemIDs: []string{"a", "b"}})
		},
	}
	for _, c := range []struct {
		name     string
		prep     func()
		wantCred bool
	}{
		{"같은 범위", func() { write(app.credScope()) }, true},
		{"다른 서버", func() { write(credScope("https://other.example")) }, false},
		{"파일 없음", func() { _ = os.Remove(filepath.Join(dir, r.k.FileName())) }, false},
		// 증표 파일에 이 대화의 방문이 없으면 셋 다 빠진다(claimProof - 방문 없는 증표는 서버가 넘겨받기 줄을 세울 수 없다).
		{"이 대화의 방문 없음", func() {
			visits = []wcredVisit{{CC: "cc-other", Visit: 9}}
			write(app.credScope())
			visits = []wcredVisit{{CC: "cc-a", Visit: 7}}
		}, false},
	} {
		for name, send := range paths {
			c.prep()
			send()
			body := lastClaim()
			got, has := body["window_cred"]
			if has != c.wantCred || (c.wantCred && got != cred) {
				t.Errorf("%s · %s: window_cred = %v(있음 %v), want 있음 %v", c.name, name, got, has, c.wantCred)
			}
			// 창 식별은 증표와 함께만 나간다(claimProof - 증표 없는 창 식별은 서버가 증명할 길이 없는 반쪽 칸이다).
			if _, hasWin := body["window"]; hasWin != c.wantCred {
				t.Errorf("%s · %s: window 있음 %v, want %v", c.name, name, hasWin, c.wantCred)
			}
			if v, hasVisit := body["visit"]; hasVisit != c.wantCred || (c.wantCred && v != float64(7)) {
				t.Errorf("%s · %s: visit = %v(있음 %v), want 있음 %v · 7", c.name, name, v, hasVisit, c.wantCred)
			}
			if has && raw(body) == "" {
				t.Errorf("%s · %s: 본문을 못 읽었다", c.name, name)
			}
		}
	}
}

func raw(v map[string]any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

// ★ 운영 배선: newMCPServer(runMCP)가 지은 백엔드는 대화 비콘과 같은 이 창의 좌표(부모 하네스)로 증표를 싣는다 - be.win = follow.key 가
// 빠지면 운영 MCP 의 선점 · 넘겨받기가 늘 「증표 없음」이 되는데 손으로 지은 백엔드 시험은 그것을 못 잡는다. 실제 runMCP 로 pick 을 불러
// 서버 앞 프록시가 받은 본문에 이 창의 증표가 실렸는지 잰다.
func TestRunMCPCarriesThisWindowsCredOnPick(t *testing.T) {
	ppid := os.Getppid()
	started, err := window.LaunchedOf(ppid)
	if err != nil || ppid <= 1 {
		t.Skipf("이 플랫폼 · 실행에서는 부모 프로세스의 시작 시각을 못 읽는다: %v", err)
	}
	h := newHarness(t)
	if code, out := h.run("", "add", "--id", "wire-1", "--title", "배선", "--body", "본문"); code != 0 {
		t.Fatalf("등록(%d):\n%s", code, out)
	}
	var mu sync.Mutex
	var claims []map[string]any
	h.wrap = func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
			if q.Method == http.MethodPost && strings.HasSuffix(q.URL.Path, "/claim") {
				body, _ := io.ReadAll(q.Body)
				var m map[string]any
				_ = json.Unmarshal(body, &m)
				mu.Lock()
				claims = append(claims, m)
				mu.Unlock()
				q.Body = io.NopCloser(strings.NewReader(string(body)))
			}
			next.ServeHTTP(w, q)
		})
	}
	h.down()
	h.up()
	dir := t.TempDir()
	t.Setenv("CLAUDE_CODE_SESSION_ID", "cc-wire")
	t.Setenv("CLAUDE_PROJECT_DIR", dir)
	t.Chdir(dir)
	env := map[string]string{}
	for k, v := range h.env {
		env[k] = v
	}
	env["CLAUDE_CODE_SESSION_ID"] = "cc-wire"
	app := newApp(envOf(env), quietLogger(), dir, strings.NewReader(""))
	k := window.Key{MachineID: app.machine, ClaudePID: ppid, Started: started}
	cred := newCred(t)
	wdir := filepath.Join(agentRoot(app.env, homeDir(app.env)), wcredDirName)
	if err := os.MkdirAll(wdir, 0o700); err != nil {
		t.Fatal(err)
	}
	f, _ := json.Marshal(wcredFile{V: wcredV, MachineID: k.MachineID, ClaudePID: k.ClaudePID, ClaudeStarted: k.Started,
		Window: windowIDOf(k.ClaudePID, k.Started), Scope: app.credScope(), Cred: cred, Visits: []wcredVisit{{CC: "cc-wire", Visit: 5}}})
	if err := os.WriteFile(filepath.Join(wdir, k.FileName()), f, 0o600); err != nil {
		t.Fatal(err)
	}
	fakeHarness(t, ppid, started)
	app.touchConvBeacon("cc-wire")
	ask, stop := driveRunMCP(t, app)
	defer stop()
	ask("pick", map[string]any{"item_id": "wire-1"})
	mu.Lock()
	defer mu.Unlock()
	if len(claims) != 1 || claims[0]["window_cred"] != cred || claims[0]["window"] != windowIDOf(ppid, started) || claims[0]["visit"] != float64(5) {
		t.Fatalf("운영 MCP 의 pick 본문에 이 창의 증표가 없다: %v", claims)
	}
}
