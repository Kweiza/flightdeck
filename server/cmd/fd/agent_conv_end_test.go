//go:build unix

package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/window"
)

// fd agent 의 끝난 창 보고: 하네스 프로세스가 사라진 창의 마지막 방문 끝(process_gone)을 그 창 증표로 한 번 알리고, 서버가 받았을 때만 그 창의
// 파일을 지운다. 결과 모름은 같은 본문 · 같은 키로 정해진 횟수까지, 확정 결과 · 옛 서버는 다시 안 보낸다.

// goneRig 는 끝난 창 보고 한 서버 agent 다(상태 폴더 root · 서버 url · 토큰 tok · 가짜 단조 시계).
type goneRig struct {
	s     *serverAgent
	clock *fakeClock
}

func newGoneRig(t *testing.T, env map[string]string, url, tok string) *goneRig {
	t.Helper()
	get := envOf(env)
	home := homeDir(get)
	root := agentRoot(get, home)
	top, err := openPrivDir(root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(top.close)
	dir, err := top.sub(agentDirName)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(dir.close)
	clock := &fakeClock{}
	k := defaultAgentKnobs()
	k.APITimeout = 5 * time.Second
	k.Mono, k.Wall = clock.Mono, clock.Wall
	r := &agentRunner{get: get, home: home, root: root, top: top, dir: dir, log: quietLogger(), k: k}
	origin, _ := OriginOf(url)
	return &goneRig{s: newServerAgent(r, serverSpec{Name: "main", URL: url, Origin: origin, Token: tok}, func() {}), clock: clock}
}

func (g *goneRig) pass()                        { g.s.reportGoneWindows(context.Background()) }
func (g *goneRig) after(d time.Duration)        { g.clock.mono.Add(int64(d)) }
func (g *goneRig) gone(name string) *goneWindow { return g.s.gone[name] }

// deadWindow 는 이 시험 동안 창 k(시험 프로세스)를 끝난 창으로 보이게 한다(그 pid 의 시작 시각이 다르다 - pid 재사용).
func deadWindow(t *testing.T, k window.Key) {
	t.Helper()
	prev := convLaunchedOf
	convLaunchedOf = func(pid int) (string, error) {
		if pid == k.ClaudePID {
			return k.Started + "9", nil
		}
		return prev(pid)
	}
	t.Cleanup(func() { convLaunchedOf = prev })
}

// windowFiles 는 상태 폴더 state 에 창 k 의 비콘 · 증표 파일이 남았나다.
func windowFiles(state string, k window.Key) (beacon, cred bool) {
	_, be := os.Stat(filepath.Join(state, convsDirName, k.FileName()))
	_, ce := os.Stat(filepath.Join(state, wcredDirName, k.FileName()))
	return be == nil, ce == nil
}

func countOf(t *testing.T, h *harness, q string) int {
	t.Helper()
	var n int
	if err := h.st.DB().QueryRow(q).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// ★ 본체: 실제 SessionStart 훅이 적은 창 파일 → fd agent → 시험 PG 서버. 산 창은 안 보낸다. 끝난 창은 처음 본 뒤 유예가 지나야 보내고, 그
// 창의 마지막 대화 방문에 process_gone 표지 한 행이 선 뒤 그 창의 파일이 지워진다. 같은 계정의 다른 기기 토큰은 같은 파일을 다 읽어
// 보내도 404 conversation_unknown 이고 쓰기 0 이며, 그 파일을 안 지운다(그 기기의 산 창일 수 있다).
func TestAgentReportsTheGoneWindowOnce(t *testing.T) {
	h, env, k := newTakeRig(t)
	launch(t, h, env, "cc-first", "startup")
	launch(t, h, env, "cc-second", "clear")
	at := time.Now().UTC().Format(model.StampLayout)
	tokB, err := auth.NewToken(auth.DeviceToken)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.st.DB().Exec(`INSERT INTO machine(id, hostname, first_seen, last_seen, account_id, name, token_hash, token_prefix)
		VALUES ('m-b','m-b',$1,$1,'owner','m-b',$2,$3)`, at, auth.Hash(tokB), auth.Prefix(tokB)); err != nil {
		t.Fatal(err)
	}
	a := newGoneRig(t, env, h.srv.URL, env["FD_TOKEN"])
	b := newGoneRig(t, env, h.srv.URL, tokB)
	marks := `SELECT count(*) FROM conversation_end e JOIN conversation_visit v USING (machine_id, entered_seq)
		WHERE e.how = 'process_gone' AND v.cc_session_id = 'cc-second' AND v.window_id IS NOT NULL`
	all := `SELECT (SELECT count(*) FROM conversation_end) + (SELECT count(*) FROM event WHERE kind = 'conversation.ended')`

	a.pass() // 산 창
	if n := countOf(t, h, all); n != 0 || len(a.s.gone) != 0 {
		t.Fatalf("산 창을 보고했다(%d · %v)", n, a.s.gone)
	}

	deadWindow(t, k)
	b.pass()
	b.after(time.Minute)
	b.pass()
	if n := countOf(t, h, all); n != 0 {
		t.Fatalf("다른 기기 토큰의 보고가 %d 행을 썼다", n)
	}
	if g := b.gone(k.FileName()); g == nil || !g.settled || g.tries != 0 {
		t.Fatalf("다른 기기 토큰의 거절 뒤 기억 = %+v", g)
	}
	if be, ce := windowFiles(h.state, k); !be || !ce {
		t.Fatalf("증명 못 한 창의 파일을 지웠다(비콘 %v · 증표 %v)", be, ce)
	}

	a.pass()
	if n := countOf(t, h, all); n != 0 {
		t.Fatalf("유예 안에 보냈다(%d)", n)
	}
	a.after(a.s.k.ConvEndGrace - time.Second)
	a.pass()
	if n := countOf(t, h, all); n != 0 {
		t.Fatalf("유예가 끝나기 전에 보냈다(%d)", n)
	}
	a.after(time.Second)
	a.pass()
	if n := countOf(t, h, marks); n != 1 {
		t.Fatalf("마지막 대화 방문의 process_gone 표지 %d 행", n)
	}
	if n := countOf(t, h, `SELECT count(*) FROM conversation_end`); n != 1 {
		t.Fatalf("표지 %d 행(앞 대화 방문에도 썼다)", n)
	}
	if be, ce := windowFiles(h.state, k); be || ce {
		t.Fatalf("받은 뒤 창 파일이 남았다(비콘 %v · 증표 %v)", be, ce)
	}
	a.after(time.Hour)
	a.pass()
	if n := countOf(t, h, `SELECT count(*) FROM event WHERE kind = 'conversation.ended'`); n != 1 {
		t.Fatalf("끝 사건 %d", n)
	}
}

// fakeEnd 는 끝 보고 경로만 받는 가짜 서버다(상태 status · 본문 body 로 답하고 받은 멱등 키를 적는다).
type fakeEnd struct {
	mu     sync.Mutex
	status int
	body   string
	keys   []string
	bodies []convEndReq
	srv    *httptest.Server
}

func newFakeEnd(t *testing.T, status int, body string) *fakeEnd {
	f := &fakeEnd{status: status, body: body}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		if r.URL.Path != conversationEndedPath {
			http.NotFound(w, r)
			return
		}
		var req convEndReq
		_ = json.NewDecoder(r.Body).Decode(&req)
		f.keys, f.bodies = append(f.keys, r.Header.Get("Idempotency-Key")), append(f.bodies, req)
		if f.body == "" {
			http.Error(w, "404 page not found", f.status)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(f.status)
		_, _ = w.Write([]byte(f.body))
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeEnd) hits() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.keys)
}

// plantGoneWindow 는 이 시험 프로세스 창의 증표 파일(범위 url · 방문 목록)과 비콘(대화 cc)을 상태 폴더에 심고 그 창을 끝난 창으로 보이게 한다.
func plantGoneWindow(t *testing.T, url, cc string, visits []wcredVisit) (map[string]string, string, window.Key) {
	t.Helper()
	state := t.TempDir()
	env := map[string]string{"FD_STATE_DIR": state, "HOME": t.TempDir()}
	pid := os.Getpid()
	started, err := window.LaunchedOf(pid)
	if err != nil {
		t.Skipf("이 플랫폼은 프로세스 시작 시각을 못 읽는다: %v", err)
	}
	k := window.Key{MachineID: "m-local", ClaudePID: pid, Started: started}
	idPath, _ := MachineIDPath(envOf(env), env["HOME"])
	for _, d := range []string{convsDirName, wcredDirName} {
		if err := os.MkdirAll(filepath.Join(state, d), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(idPath, []byte(k.MachineID+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	f := wcredFile{V: wcredV, MachineID: k.MachineID, ClaudePID: pid, ClaudeStarted: started, Window: windowIDOf(pid, started),
		Scope: credScope(url), Cred: newCred(t), Visits: visits}
	raw, _ := json.Marshal(f)
	if err := os.WriteFile(filepath.Join(state, wcredDirName, k.FileName()), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if cc != "" {
		raw, _ = json.Marshal(window.ConvBeaconOf(k, cc))
		if err := os.WriteFile(filepath.Join(state, convsDirName, k.FileName()), raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	deadWindow(t, k)
	return env, state, k
}

// 결과 모름(5xx)은 같은 본문 · 같은 멱등 키로, 주기의 곱절로 벌어지는 간격마다 정해진 횟수까지만 다시 보내고 파일은 둔다.
func TestAgentRetriesAnUnsureEndReportWithinTheLimit(t *testing.T) {
	f := newFakeEnd(t, http.StatusInternalServerError, `{"error":{"code":"internal","message":"x"}}`)
	env, state, k := plantGoneWindow(t, f.srv.URL, "cc-x", []wcredVisit{{CC: "cc-x", Visit: 7}})
	g := newGoneRig(t, env, f.srv.URL, agentTestToken)
	g.s.k.ConvEndGrace = 0
	every := g.s.k.ConvEndEvery
	g.pass()
	if f.hits() != 1 {
		t.Fatalf("첫 보냄 %d", f.hits())
	}
	for try := 1; try < g.s.k.ConvEndTries; try++ {
		wait := convEndRetryAfter(every, try)
		g.after(wait - time.Second)
		g.pass()
		if f.hits() != try {
			t.Fatalf("%d번째 간격(%s) 안에 다시 보냈다(%d)", try, wait, f.hits())
		}
		g.after(time.Second)
		g.pass()
		if f.hits() != try+1 {
			t.Fatalf("%d번째 간격 뒤 보냄 %d", try, f.hits())
		}
	}
	g.after(24 * time.Hour)
	g.pass()
	if f.hits() != g.s.k.ConvEndTries {
		t.Fatalf("상한(%d)을 넘겨 보냈다(%d)", g.s.k.ConvEndTries, f.hits())
	}
	for i, key := range f.keys {
		if key == "" || key != f.keys[0] || f.bodies[i] != f.bodies[0] {
			t.Fatalf("재시도 %d 의 키 · 본문이 다르다: %q %+v", i, key, f.bodies[i])
		}
	}
	if b := f.bodies[0]; b.How != "process_gone" || b.SessionCC != "cc-x" || b.Visit != 7 || b.Window != windowIDOf(k.ClaudePID, k.Started) {
		t.Fatalf("보고 본문 = %+v", b)
	}
	if be, ce := windowFiles(state, k); !be || !ce {
		t.Fatalf("받지 않은 창의 파일을 지웠다(비콘 %v · 증표 %v)", be, ce)
	}
}

// 옛 서버(평문 404) · 증명 못 함(conversation_unknown) · 그 밖 확정 거절은 한 번 보내고 다시 안 보내며 파일을 둔다. 받으면 지운다.
func TestAgentSettlesADefiniteEndOutcome(t *testing.T) {
	for _, c := range []struct {
		name   string
		status int
		body   string
		retire bool
	}{
		{"옛 서버", http.StatusNotFound, "", false},
		{"증명 못 함", http.StatusNotFound, `{"error":{"code":"conversation_unknown","message":"x"}}`, false},
		{"꼴 거절", http.StatusBadRequest, `{"error":{"code":"conversation_end_bad","message":"x"}}`, false},
		{"받음", http.StatusOK, `{"marked":true}`, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newFakeEnd(t, c.status, c.body)
			env, state, k := plantGoneWindow(t, f.srv.URL, "cc-x", []wcredVisit{{CC: "cc-x", Visit: 3}})
			g := newGoneRig(t, env, f.srv.URL, agentTestToken)
			g.s.k.ConvEndGrace = 0
			g.pass()
			g.after(24 * time.Hour)
			g.pass()
			if f.hits() != 1 {
				t.Fatalf("보냄 %d", f.hits())
			}
			if be, ce := windowFiles(state, k); be == c.retire || ce == c.retire {
				t.Fatalf("파일 남음(비콘 %v · 증표 %v), 지워야 함 %v", be, ce, c.retire)
			}
		})
	}
}

// 다른 서버가 발급한 증표의 창 · 대화를 모르는 창은 보내지 않는다. 비콘이 없으면 증표 파일의 마지막 방문 대화로 보낸다.
func TestAgentSendsOnlyThisServersProvenWindows(t *testing.T) {
	f := newFakeEnd(t, http.StatusOK, `{"marked":true}`)
	env, _, _ := plantGoneWindow(t, "https://other.example", "cc-x", []wcredVisit{{CC: "cc-x", Visit: 3}})
	g := newGoneRig(t, env, f.srv.URL, agentTestToken)
	g.s.k.ConvEndGrace = 0
	g.pass()
	if f.hits() != 0 {
		t.Fatalf("다른 서버의 증표를 이 서버에 보냈다(%d)", f.hits())
	}

	env, _, _ = plantGoneWindow(t, f.srv.URL, "", nil)
	g = newGoneRig(t, env, f.srv.URL, agentTestToken)
	g.s.k.ConvEndGrace = 0
	g.pass()
	if f.hits() != 0 {
		t.Fatalf("대화를 모르는 창을 보냈다(%d)", f.hits())
	}

	env, _, _ = plantGoneWindow(t, f.srv.URL, "", []wcredVisit{{CC: "cc-a", Visit: 2}, {CC: "cc-b", Visit: 5}})
	g = newGoneRig(t, env, f.srv.URL, agentTestToken)
	g.s.k.ConvEndGrace = 0
	g.pass()
	if f.hits() != 1 || f.bodies[0].SessionCC != "cc-b" || f.bodies[0].Visit != 5 {
		t.Fatalf("비콘 없는 창의 보고 = %d %+v", f.hits(), f.bodies)
	}
}

// 결과 모름 간격은 주기의 곱절이고 16배에서 멈춘다.
func TestConvEndRetryAfter(t *testing.T) {
	for tries, want := range map[int]time.Duration{0: time.Minute, 1: time.Minute, 2: 2 * time.Minute, 3: 4 * time.Minute, 5: 16 * time.Minute, 9: 16 * time.Minute} {
		if got := convEndRetryAfter(time.Minute, tries); got != want {
			t.Errorf("%d → %s, want %s", tries, got, want)
		}
	}
}
