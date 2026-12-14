//go:build unix

package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/window"
)

// fd agent 의 끝난 창 보고: 이 호스트에서 끝을 잰 창의 마지막 방문 끝(process_gone)을 그 창 증표로 한 번 알리고, 서버가 받았을 때만 그 창의
// 파일을 지운다. 결과 모름은 같은 본문 · 같은 키로 정해진 횟수까지, 확정 결과는 다시 안 보내고, 옛 서버 · 못 닿음은 그 훑기를 멈춘다.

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

// hostA 는 시험의 「이 호스트의 이 부팅」 판별자다(onHost).
var hostA = window.Host{ID: "host-a", Boot: "boot-1", PidNS: "ns-1"}

// onHost 는 이 시험 동안 지금 프로세스의 호스트 판별자를 h 로(err 가 있으면 못 읽음으로) 바꾼다 - 훅(같은 프로세스)과 agent 가 함께 본다.
func onHost(t *testing.T, h window.Host, err error) {
	t.Helper()
	prev := convHostOf
	convHostOf = func() (window.Host, error) { return h, err }
	t.Cleanup(func() { convHostOf = prev })
}

// liveKey 는 이 시험 프로세스 창의 좌표다(기계 m-local, 지금 시작 시각 - 산 창).
func liveKey(t *testing.T) window.Key {
	t.Helper()
	pid := os.Getpid()
	started, err := window.LaunchedOf(pid)
	if err != nil {
		t.Skipf("이 플랫폼은 프로세스 시작 시각을 못 읽는다: %v", err)
	}
	return window.Key{MachineID: "m-local", ClaudePID: pid, Started: started}
}

// newGoneState 는 기계 id(m-local)만 적힌 빈 상태 폴더와 그 환경이다.
func newGoneState(t *testing.T) (map[string]string, string) {
	t.Helper()
	state := t.TempDir()
	env := map[string]string{"FD_STATE_DIR": state, "HOME": t.TempDir()}
	idPath, _ := MachineIDPath(envOf(env), env["HOME"])
	for _, d := range []string{convsDirName, wcredDirName} {
		if err := os.MkdirAll(filepath.Join(state, d), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(idPath, []byte("m-local\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return env, state
}

// plantWindow 는 상태 폴더 state 에 창 k 의 증표 파일(범위 url · 방문 목록 · 판별자 h)과, cc 가 있으면 비콘(같은 판별자)을 심는다.
func plantWindow(t *testing.T, state string, k window.Key, url, cc string, visits []wcredVisit, h window.Host) {
	t.Helper()
	plantWcred(t, state, k, url, visits, h)
	if cc != "" {
		plantBeacon(t, state, k, cc, h)
	}
}

func plantWcred(t *testing.T, state string, k window.Key, url string, visits []wcredVisit, h window.Host) {
	t.Helper()
	f := wcredFile{V: wcredV, MachineID: k.MachineID, ClaudePID: k.ClaudePID, ClaudeStarted: k.Started, Window: windowIDOf(k.ClaudePID, k.Started),
		Scope: credScope(url), Cred: newCred(t), Visits: visits, Host: h}
	raw, _ := json.Marshal(f)
	if err := os.WriteFile(filepath.Join(state, wcredDirName, k.FileName()), raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

func plantBeacon(t *testing.T, state string, k window.Key, cc string, h window.Host) {
	t.Helper()
	raw, _ := json.Marshal(window.ConvBeaconOf(k, h, cc))
	if err := os.WriteFile(filepath.Join(state, convsDirName, k.FileName()), raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

// plantGoneWindow 는 이 호스트(hostA)에서 적힌 이 시험 프로세스 창의 증표 · 비콘을 심고 그 창을 끝난 창으로 보이게 한다.
func plantGoneWindow(t *testing.T, url, cc string, visits []wcredVisit) (map[string]string, string, window.Key) {
	t.Helper()
	onHost(t, hostA, nil)
	env, state := newGoneState(t)
	k := liveKey(t)
	plantWindow(t, state, k, url, cc, visits, hostA)
	deadWindow(t, k)
	return env, state, k
}

// ★ 본체: 실제 SessionStart 훅이 적은 창 파일(판별자 포함) → fd agent → 시험 PG 서버. 산 창은 안 보낸다. 끝난 창은 처음 본 뒤 유예가 지나야
// 보내고, 그 창의 마지막 대화 방문에 process_gone 표지 한 행이 선 뒤 그 창의 파일이 지워진다.
// ★ 같은 주소에 계정이 다른 서버 항목이 하나 더 있으면(범위가 같다) 그 항목의 고루틴도 같은 창을 보낸다 - 그 창을 발급받지 않은 계정이라
// 404 conversation_unknown · 쓰기 0 이고, 그 뒤에 도는 발급 계정의 항목이 보고할 재료(파일)를 지우지 않는다.
func TestAgentReportsTheGoneWindowOnce(t *testing.T) {
	onHost(t, hostA, nil)
	h, env, k := newTakeRig(t)
	launch(t, h, env, "cc-first", "startup")
	launch(t, h, env, "cc-second", "clear")
	if f, _, ok := readWcredIn(h.state, k); !ok || f.Host != hostA {
		t.Fatalf("훅이 적은 증표 파일의 판별자 = %+v (읽힘 %v)", f.Host, ok)
	}
	at := time.Now().UTC().Format(model.StampLayout)
	tokB, err := auth.NewToken(auth.DeviceToken)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`INSERT INTO account(id, login, display_name, role, created_at) VALUES ('acc-b','acc-b','acc-b','member',$1)`,
		`INSERT INTO machine(id, hostname, first_seen, last_seen, account_id, name, token_hash, token_prefix)
		VALUES ('m-b','m-b',$1,$1,'acc-b','m-b',$2,$3)`,
	} {
		args := []any{at}
		if strings.Contains(q, "machine") {
			args = append(args, auth.Hash(tokB), auth.Prefix(tokB))
		}
		if _, err := h.st.DB().Exec(q, args...); err != nil {
			t.Fatal(err)
		}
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
		t.Fatalf("다른 계정 항목의 보고가 %d 행을 썼다", n)
	}
	if g := b.gone(k.FileName()); g == nil || !g.settled || g.tries != 0 {
		t.Fatalf("다른 계정 항목의 거절 뒤 기억 = %+v", g)
	}
	if be, ce := windowFiles(h.state, k); !be || !ce {
		t.Fatalf("404 뒤 창 파일을 지웠다 - 발급 계정 항목의 재료(비콘 %v · 증표 %v)", be, ce)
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
	if n := countOf(t, h, `SELECT count(*) FROM event WHERE kind = 'conversation.ended'`); n != 1 {
		t.Fatalf("끝 사건 %d", n)
	}
}

// ★ 실서버 왕복: 첫 보냄이 원장에 커밋됐는데 응답을 잃으면(결과 모름) 파일을 두고 같은 본문 · 같은 키로 다시 보내고, 서버는 그 키를 재생한다 -
// 표지 한 행 · 사건 하나, 재생을 받은 뒤에 파일을 지운다.
func TestAgentReplaysAnEndReportWhoseResponseWasLost(t *testing.T) {
	onHost(t, hostA, nil)
	h, env, k := newTakeRig(t)
	target, _ := url.Parse(h.srv.URL)
	var mu sync.Mutex
	var keys []string
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		req, _ := http.NewRequestWithContext(r.Context(), r.Method, target.String()+r.URL.RequestURI(), strings.NewReader(string(body)))
		req.Header = r.Header.Clone()
		resp, err := http.DefaultTransport.RoundTrip(req)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		if r.URL.Path == conversationEndedPath {
			mu.Lock()
			keys = append(keys, r.Header.Get("Idempotency-Key"))
			first := len(keys) == 1
			mu.Unlock()
			if first {
				panic(http.ErrAbortHandler) // 서버는 커밋했고 응답은 잃는다
			}
		}
		for k, vs := range resp.Header {
			w.Header()[k] = vs
		}
		w.WriteHeader(resp.StatusCode)
		_, _ = w.Write(raw)
	}))
	t.Cleanup(front.Close)
	env["FD_URL"] = front.URL
	launch(t, h, env, "cc-first", "startup")
	deadWindow(t, k)
	a := newGoneRig(t, env, front.URL, env["FD_TOKEN"])
	a.s.k.ConvEndGrace = 0
	all := `SELECT (SELECT count(*) FROM conversation_end) * 10 + (SELECT count(*) FROM event WHERE kind = 'conversation.ended')`

	a.pass()
	if n := countOf(t, h, all); n != 11 {
		t.Fatalf("첫 보냄 뒤 표지*10+사건 = %d, want 11(서버는 커밋했다)", n)
	}
	if g := a.gone(k.FileName()); g == nil || g.settled || g.tries != 1 {
		t.Fatalf("응답을 잃은 뒤 기억 = %+v", g)
	}
	if be, ce := windowFiles(h.state, k); !be || !ce {
		t.Fatalf("결과 모름에 창 파일을 지웠다(비콘 %v · 증표 %v)", be, ce)
	}
	a.after(convEndRetryAfter(a.s.k.ConvEndEvery, 1))
	a.pass()
	mu.Lock()
	defer mu.Unlock()
	if len(keys) != 2 || keys[0] == "" || keys[0] != keys[1] {
		t.Fatalf("재시도 키 = %q", keys)
	}
	if n := countOf(t, h, all); n != 11 {
		t.Fatalf("재생 뒤 표지*10+사건 = %d, want 11", n)
	}
	if be, ce := windowFiles(h.state, k); be || ce {
		t.Fatalf("재생을 받은 뒤 창 파일이 남았다(비콘 %v · 증표 %v)", be, ce)
	}
}

// fakeEnd 는 끝 보고 경로만 받는 가짜 서버다(상태 status · 본문 body 로 답하고 받은 멱등 키를 적는다). abort 면 요청을 다 읽은 뒤 연결을
// 끊는다(응답 없음).
type fakeEnd struct {
	mu     sync.Mutex
	status int
	body   string
	abort  bool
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
		if f.abort {
			panic(http.ErrAbortHandler)
		}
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

// 결과 모름(5xx - 서버의 상태를 받음)은 같은 본문 · 같은 멱등 키로, 주기의 곱절로 벌어지는 간격마다 정해진 횟수까지만 다시 보내고 파일은 둔다.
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

// 증명 못 함(conversation_unknown) · 그 밖 확정 거절(꼴 · 토큰 401 · 403)은 한 번 보내고 다시 안 보내며 파일을 둔다. 받으면 지운다.
func TestAgentSettlesADefiniteEndOutcome(t *testing.T) {
	for _, c := range []struct {
		name   string
		status int
		body   string
		retire bool
	}{
		{"증명 못 함", http.StatusNotFound, `{"error":{"code":"conversation_unknown","message":"x"}}`, false},
		{"꼴 거절", http.StatusBadRequest, `{"error":{"code":"conversation_end_bad","message":"x"}}`, false},
		{"토큰 거절 401", http.StatusUnauthorized, `{"error":{"code":"unauthorized","message":"x"}}`, false},
		{"주체 거절 403", http.StatusForbidden, `{"error":{"code":"forbidden","message":"x"}}`, false},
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

// 두 번째 끝난 창(같은 프로세스 pid · 다른 시작 시각 - 끝난 창)을 심는다.
func secondGoneWindow(t *testing.T, state, url string) window.Key {
	t.Helper()
	k := liveKey(t)
	k.Started = "1.000001"
	plantWindow(t, state, k, url, "cc-y", []wcredVisit{{CC: "cc-y", Visit: 4}}, hostA)
	return k
}

// 옛 서버(평문 404)는 창마다 정하지 않는다 - 그 훑기를 멈추고 한 시간 뒤 다시 묻는다(서버를 올리면 agent 를 다시 띄우지 않아도 나간다). 파일은 둔다.
func TestAgentPausesOnAnOldServer(t *testing.T) {
	f := newFakeEnd(t, http.StatusNotFound, "")
	env, state, k := plantGoneWindow(t, f.srv.URL, "cc-x", []wcredVisit{{CC: "cc-x", Visit: 3}})
	k2 := secondGoneWindow(t, state, f.srv.URL)
	g := newGoneRig(t, env, f.srv.URL, agentTestToken)
	g.s.k.ConvEndGrace = 0
	g.pass()
	if f.hits() != 1 {
		t.Fatalf("옛 서버를 본 훑기가 멈추지 않았다(%d)", f.hits())
	}
	g.after(convEndNoRouteWait - time.Second)
	g.pass()
	if f.hits() != 1 {
		t.Fatalf("쉬는 동안 다시 물었다(%d)", f.hits())
	}
	f.mu.Lock()
	f.status, f.body = http.StatusOK, `{"marked":true}`
	f.mu.Unlock()
	g.after(time.Second)
	g.pass()
	if f.hits() != 3 {
		t.Fatalf("서버를 올린 뒤 보냄 %d, want 3(두 창)", f.hits())
	}
	for _, kk := range []window.Key{k, k2} {
		if be, ce := windowFiles(state, kk); be || ce {
			t.Fatalf("받은 뒤 창 파일이 남았다(비콘 %v · 증표 %v)", be, ce)
		}
	}
}

// 서버에 못 닿으면(응답 없이 끊김) 그 훑기를 멈춘다 - 남은 창은 다음 주기에 잰다. 서버의 상태를 받은 결과 모름(5xx)은 멈추지 않는다.
func TestAgentStopsTheScanWhenTheServerIsUnreachable(t *testing.T) {
	f := newFakeEnd(t, http.StatusOK, `{"marked":true}`)
	f.abort = true
	env, state, _ := plantGoneWindow(t, f.srv.URL, "cc-x", []wcredVisit{{CC: "cc-x", Visit: 3}})
	secondGoneWindow(t, state, f.srv.URL)
	g := newGoneRig(t, env, f.srv.URL, agentTestToken)
	g.s.k.ConvEndGrace = 0
	g.pass()
	if f.hits() != 1 {
		t.Fatalf("못 닿은 뒤에도 다른 창을 보냈다(%d)", f.hits())
	}
	g.pass() // 첫 창은 재시도 간격 안 - 남은 창만
	if f.hits() != 2 {
		t.Fatalf("다음 주기에 남은 창을 안 보냈다(%d)", f.hits())
	}

	f5 := newFakeEnd(t, http.StatusInternalServerError, `{"error":{"code":"internal","message":"x"}}`)
	env, state, _ = plantGoneWindow(t, f5.srv.URL, "cc-x", []wcredVisit{{CC: "cc-x", Visit: 3}})
	secondGoneWindow(t, state, f5.srv.URL)
	g = newGoneRig(t, env, f5.srv.URL, agentTestToken)
	g.s.k.ConvEndGrace = 0
	g.pass()
	if f5.hits() != 2 {
		t.Fatalf("상태를 받은 결과 모름에 훑기를 멈췄다(%d)", f5.hits())
	}
}

// 폴더 목록을 한 번 못 읽어도 이 실행의 기억(settled)을 지우지 않는다 - 증명 못 한 창을 다시 보내지 않는다.
func TestAgentKeepsItsMemoryWhenTheScanFails(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root 는 권한을 무시한다")
	}
	f := newFakeEnd(t, http.StatusNotFound, `{"error":{"code":"conversation_unknown","message":"x"}}`)
	env, state, k := plantGoneWindow(t, f.srv.URL, "cc-x", []wcredVisit{{CC: "cc-x", Visit: 3}})
	g := newGoneRig(t, env, f.srv.URL, agentTestToken)
	g.s.k.ConvEndGrace = 0
	g.pass()
	dir := filepath.Join(state, wcredDirName)
	if err := os.Chmod(dir, 0); err != nil {
		t.Fatal(err)
	}
	g.after(time.Minute)
	g.pass()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if gw := g.gone(k.FileName()); gw == nil || !gw.settled {
		t.Fatalf("훑기 실패 뒤 기억 = %+v", gw)
	}
	g.after(time.Minute)
	g.pass()
	if f.hits() != 1 {
		t.Fatalf("훑기 실패 뒤 정한 창을 다시 보냈다(%d)", f.hits())
	}
}

// agent 를 다시 띄우면(새 기억) 404 로 정한 창에 한 번 더 보내고, 그래도 파일을 둔다.
func TestAgentResendsAnUnprovenWindowAfterRestart(t *testing.T) {
	f := newFakeEnd(t, http.StatusNotFound, `{"error":{"code":"conversation_unknown","message":"x"}}`)
	env, state, k := plantGoneWindow(t, f.srv.URL, "cc-x", []wcredVisit{{CC: "cc-x", Visit: 3}})
	for run := 1; run <= 2; run++ {
		g := newGoneRig(t, env, f.srv.URL, agentTestToken)
		g.s.k.ConvEndGrace = 0
		g.pass()
		g.after(24 * time.Hour)
		g.pass()
		if f.hits() != run {
			t.Fatalf("%d번째 실행 뒤 보냄 %d", run, f.hits())
		}
	}
	if f.keys[0] != f.keys[1] {
		t.Fatalf("다시 띄운 뒤 키가 다르다: %q", f.keys)
	}
	if be, ce := windowFiles(state, k); !be || !ce {
		t.Fatalf("404 창 파일을 지웠다(비콘 %v · 증표 %v)", be, ce)
	}
}

// 같은 대화(cc)를 연 두 창 가운데 끝난 창의 방문만 보고한다.
func TestAgentReportsOnlyTheGoneWindowOfAConversation(t *testing.T) {
	f := newFakeEnd(t, http.StatusOK, `{"marked":true}`)
	onHost(t, hostA, nil)
	env, state := newGoneState(t)
	live := liveKey(t)
	gone := live
	gone.Started = "1.000001"
	plantWindow(t, state, live, f.srv.URL, "cc-x", []wcredVisit{{CC: "cc-x", Visit: 3}}, hostA)
	plantWindow(t, state, gone, f.srv.URL, "cc-x", []wcredVisit{{CC: "cc-x", Visit: 9}}, hostA)
	g := newGoneRig(t, env, f.srv.URL, agentTestToken)
	g.s.k.ConvEndGrace = 0
	g.pass()
	if f.hits() != 1 || f.bodies[0].Visit != 9 || f.bodies[0].Window != windowIDOf(gone.ClaudePID, gone.Started) {
		t.Fatalf("보고 = %d %+v", f.hits(), f.bodies)
	}
	if be, ce := windowFiles(state, live); !be || !ce {
		t.Fatalf("산 창 파일을 지웠다(비콘 %v · 증표 %v)", be, ce)
	}
}

// 산 창의 시작 시각을 잠깐 못 읽으면(권한 · 일시 오류 - 프로세스는 있다) 끝난 창으로 보지 않는다.
func TestAgentDoesNotReportWhileTheStartTimeIsUnreadable(t *testing.T) {
	f := newFakeEnd(t, http.StatusOK, `{"marked":true}`)
	onHost(t, hostA, nil)
	env, state := newGoneState(t)
	k := liveKey(t)
	plantWindow(t, state, k, f.srv.URL, "cc-x", []wcredVisit{{CC: "cc-x", Visit: 3}}, hostA)
	prev := convLaunchedOf
	convLaunchedOf = func(pid int) (string, error) {
		if pid == k.ClaudePID {
			return "", errors.New("일시 오류")
		}
		return prev(pid)
	}
	t.Cleanup(func() { convLaunchedOf = prev })
	g := newGoneRig(t, env, f.srv.URL, agentTestToken)
	g.s.k.ConvEndGrace = 0
	g.pass()
	g.after(time.Hour)
	g.pass()
	if f.hits() != 0 {
		t.Fatalf("시작 시각을 못 읽은 산 창을 보고했다(%d)", f.hits())
	}
}

// ★ 창 파일의 호스트 판별자로 끝을 먼저 가른다: 다른 호스트 · 같은 부팅의 다른 pid 이름공간 · 지금 판별자를 못 읽음 · 판별자 없는 옛 창은
// pid 표가 끝났다고 해도 보내지 않고 파일을 둔다(상태 폴더를 함께 쓰는 남의 산 창). 이 호스트의 앞 부팅 창은 pid 가 살아 있어도(재사용) 끝이다.
func TestAgentJudgesTheWindowsHost(t *testing.T) {
	other := window.Host{ID: "host-b", Boot: "boot-9", PidNS: "ns-1"}
	otherNS := window.Host{ID: "host-a", Boot: "boot-1", PidNS: "ns-2"}
	pastBoot := window.Host{ID: "host-a", Boot: "boot-0", PidNS: "ns-1"}
	for _, c := range []struct {
		name           string
		beacon, wcred  window.Host
		cur            window.Host
		curErr         error
		pidDead, sends bool
	}{
		{"이 호스트 · 끝남", hostA, hostA, hostA, nil, true, true},
		{"이 호스트 · 산 창", hostA, hostA, hostA, nil, false, false},
		{"다른 호스트", other, other, hostA, nil, true, false},
		{"같은 부팅 · 다른 이름공간", otherNS, otherNS, hostA, nil, true, false},
		{"지금 판별자 못 읽음", hostA, hostA, window.Host{}, errors.New("x"), true, false},
		{"판별자 없는 옛 창", window.Host{}, window.Host{}, hostA, nil, true, false},
		{"앞 부팅 · pid 는 산 창", pastBoot, pastBoot, hostA, nil, false, true},
		{"앞 부팅인데 ID 를 모름", window.Host{Boot: "boot-0"}, window.Host{Boot: "boot-0"}, hostA, nil, true, false},
		{"한 파일만 다른 호스트", other, hostA, hostA, nil, true, false},
		{"증표만 다른 호스트", hostA, other, hostA, nil, true, false},
		{"비콘은 옛 판 · 증표는 이 호스트", window.Host{}, hostA, hostA, nil, true, true},
		{"비콘은 이 호스트 · 증표는 앞 부팅 · 산 창", hostA, pastBoot, hostA, nil, false, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newFakeEnd(t, http.StatusOK, `{"marked":true}`)
			onHost(t, c.cur, c.curErr)
			env, state := newGoneState(t)
			k := liveKey(t)
			plantWcred(t, state, k, f.srv.URL, []wcredVisit{{CC: "cc-x", Visit: 3}}, c.wcred)
			plantBeacon(t, state, k, "cc-x", c.beacon)
			if c.pidDead {
				deadWindow(t, k)
			}
			g := newGoneRig(t, env, f.srv.URL, agentTestToken)
			g.s.k.ConvEndGrace = 0
			g.pass()
			if sent := f.hits() == 1; sent != c.sends || f.hits() > 1 {
				t.Fatalf("보냄 %d, 보내야 함 %v", f.hits(), c.sends)
			}
			if be, ce := windowFiles(state, k); be == c.sends || ce == c.sends {
				t.Fatalf("파일 남음(비콘 %v · 증표 %v), 지워야 함 %v", be, ce, c.sends)
			}
		})
	}
}

// ★ 가지치기도 같은 판별: 30일 넘은 창 가운데 다른 호스트의 창은 pid 표가 끝났다고 해도 두고, 앞 부팅의 창은 pid 가 살아 있어도 걷으며,
// 판별자 없는 옛 창은 pid 로 잰다(옛 판 가지치기와 같은 상한 - 영영 남지 않게).
func TestPruneJudgesTheWindowsHost(t *testing.T) {
	onHost(t, hostA, nil)
	env, state := newGoneState(t)
	app := newApp(envOf(env), quietLogger(), t.TempDir(), nil)
	if app.machine != "m-local" {
		t.Fatalf("기계 = %q", app.machine)
	}
	base := liveKey(t)
	at := func(started string) window.Key { k := base; k.Started = started; return k }
	foreignDead := at("1.000001")
	pastAlive := base
	unmarkedDead := at("1.000002")
	thisDead := at("1.000003")
	thisYoung := at("1.000004")
	plant := func(k window.Key, h window.Host, old bool) {
		plantWindow(t, state, k, "https://x.example", "cc-x", nil, h)
		if old {
			for _, d := range []string{convsDirName, wcredDirName} {
				ageFile(t, filepath.Join(state, d, k.FileName()), convRetireAge+time.Hour)
			}
		}
	}
	plant(foreignDead, window.Host{ID: "host-b", Boot: "boot-9"}, true)
	plant(pastAlive, window.Host{ID: "host-a", Boot: "boot-0", PidNS: "ns-1"}, true)
	plant(unmarkedDead, window.Host{}, true)
	plant(thisDead, hostA, true)
	plant(thisYoung, hostA, false)
	app.pruneConvBeacons()
	for _, c := range []struct {
		name string
		k    window.Key
		keep bool
	}{
		{"다른 호스트", foreignDead, true},
		{"앞 부팅", pastAlive, false},
		{"판별자 없음 · 끝남", unmarkedDead, false},
		{"이 호스트 · 끝남", thisDead, false},
		{"이 호스트 · 젊음", thisYoung, true},
	} {
		if be, ce := windowFiles(state, c.k); be != c.keep || ce != c.keep {
			t.Errorf("%s: 비콘 %v · 증표 %v, 남아야 함 %v", c.name, be, ce, c.keep)
		}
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

// 훅이 부르는 주소와 agent 의 서버 항목 주소가 표기만 다르면(대소문자 · 기본 포트 · 끝 /) 같은 범위다 - 그 창의 끝 보고가 빠지지 않는다.
func TestCredScopeFoldsNotation(t *testing.T) {
	for _, u := range []string{"HTTPS://Fd.Example", "https://fd.example:443/", "https://fd.example/"} {
		if credScope(u) != credScope("https://fd.example") {
			t.Errorf("%s 의 범위가 다르다", u)
		}
	}
	if credScope("https://fd.example/a") == credScope("https://fd.example") {
		t.Error("경로 접두가 다른 서버를 같은 범위로 봤다")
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

// 끝 보고 결과 갈래와 「서버의 상태를 받았나」(훑기를 멈출지)를 오류마다 가른다.
func TestConvEndOutcomeOf(t *testing.T) {
	api := func(status int, code string) error { return &APIError{Status: status, Code: code} }
	for _, c := range []struct {
		name    string
		err     error
		want    convEndOutcome
		reached bool
	}{
		{"받음", nil, convEndSent, true},
		{"못 닿음", errors.New("dial tcp: connection refused"), convEndUnsure, false},
		{"결과 모름", ErrOutcomeUnknown, convEndUnsure, false},
		{"게이트웨이", upstreamError(http.StatusBadGateway, []byte("<html>")), convEndUnsure, false},
		{"옛 서버 평문 404", api(http.StatusNotFound, ""), convEndNoRoute, true},
		{"옛 서버 405", api(http.StatusMethodNotAllowed, "x"), convEndNoRoute, true},
		{"증명 못 함", api(http.StatusNotFound, "conversation_unknown"), convEndUnproven, true},
		{"꼴 거절", api(http.StatusBadRequest, "x"), convEndRefused, true},
		{"401", api(http.StatusUnauthorized, "x"), convEndRefused, true},
		{"403", api(http.StatusForbidden, "x"), convEndRefused, true},
		{"408", api(http.StatusRequestTimeout, "x"), convEndUnsure, true},
		{"429", api(http.StatusTooManyRequests, "x"), convEndUnsure, true},
		{"500", api(http.StatusInternalServerError, "x"), convEndUnsure, true},
	} {
		if got := convEndOutcomeOf(c.err); got != c.want {
			t.Errorf("%s: %d, want %d", c.name, got, c.want)
		}
		if got := convEndReached(c.err); got != c.reached {
			t.Errorf("%s: 닿음 %v, want %v", c.name, got, c.reached)
		}
	}
}

// 훅이 적는 대화 비콘에는 지금 판별자가 실리고, 판별자를 잠깐 못 읽은 훅은 이 창의 앞 비콘의 판별자를 둔다(일시 실패로 지우지 않는다).
func TestBeaconCarriesTheHost(t *testing.T) {
	r := newPastRig(t)
	onHost(t, hostA, nil)
	r.hook("user-prompt", "UserPromptSubmit", "cc-a", "")
	only := func() window.ConvBeacon {
		bs := r.beacons()
		if len(bs) != 1 {
			t.Fatalf("비콘 %d개", len(bs))
		}
		for _, b := range bs {
			return b
		}
		return window.ConvBeacon{}
	}
	if b := only(); b.Host != hostA || b.CC != "cc-a" {
		t.Fatalf("비콘 = %+v", b)
	}
	onHost(t, window.Host{}, errors.New("x"))
	r.hook("user-prompt", "UserPromptSubmit", "cc-b", "")
	if b := only(); b.Host != hostA || b.CC != "cc-b" {
		t.Fatalf("판별자를 못 읽은 뒤 비콘 = %+v", b)
	}
	other := window.Host{ID: "host-a", Boot: "boot-2", PidNS: "ns-1"}
	onHost(t, other, nil)
	r.hook("user-prompt", "UserPromptSubmit", "cc-b", "")
	if b := only(); b.Host != other {
		t.Fatalf("판별자가 바뀐 뒤 비콘 = %+v", b)
	}
}
