//go:build unix

package main

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/api"
	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
)

// fd agent 시험의 받침: 기기 API 꼴(model/device_api.go) 그대로 답하는 httptest 가짜 서버, 받은 줄을 남기는 가짜 유닉스 소켓, 시계 ·
// 백오프 · 연결을 끼운 agent 실행. 서버 쪽 동작(계획 · 원장)은 서버 시험이 잰다 - 여기서는 와이어 계약만 믿는다.

const (
	agentTestServer  = "main"
	agentTestAccount = "acct-test"
	agentTestMachine = "machine-test"
)

// agentTestToken 은 계정 기기 토큰 꼴(fdd_ + base62 43자)이다.
var agentTestToken = "fdd_" + strings.Repeat("T", 43)

// ── 가짜 기기 서버 ──

type fakeReply struct {
	status int
	ctype  string
	body   string
	hdr    http.Header
	delay  time.Duration
}

func jsonReply(status int, v any) *fakeReply {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return &fakeReply{status: status, ctype: "application/json", body: string(b)}
}

// fdErrReply 는 api.ErrorBody 꼴의 오류다({"error":{code, message, request_id, current}}).
func fdErrReply(status int, code string, current any) *fakeReply {
	detail := map[string]any{"code": code, "message": "시험 거절", "request_id": "req-test"}
	if current != nil {
		detail["current"] = current
	}
	return jsonReply(status, map[string]any{"error": detail})
}

type streamConn struct {
	n       int
	lastID  string
	hasLast bool
	auth    string
	send    chan string
	end     chan struct{}
	gone    chan struct{}
	once    sync.Once
}

// write 는 프레임 글 하나를 보낼 차례에 싣고, close 는 연결을 맺는다. close 앞에 실은 글은 모두 쓰인 뒤에 닫힌다(serveStream) - 「쓰고 닫기」가
// 시험의 차례 그대로다.
func (c *streamConn) write(s string) { c.send <- s }
func (c *streamConn) close()         { c.once.Do(func() { close(c.end) }) }

type fakeReport struct {
	Note int64
	Body model.AttemptReport
}

type fakeDevice struct {
	t   *testing.T
	srv *httptest.Server

	mu       sync.Mutex
	paths    []string          // 받은 요청 "METHOD /경로?쿼리" 차례
	rings    map[string]string // "METHOD /경로" → 마지막 Fd-Ring 머리
	puts     []model.DeviceSessionsPut
	fetches  []url.Values
	reports  []fakeReport
	noteGets []int64
	unackeds []url.Values
	gen      int64
	attempts []model.DeviceAttempt
	settled  map[int64]bool
	keys     map[string][]string // 쓰기의 Idempotency-Key(메서드 + 경로마다 받은 차례대로)
	altToken string              // agentTestToken 말고도 받는 토큰(토큰 교체 시험 - 비면 없다)

	streamFn   func(n int, r *http.Request) *fakeReply // nil 응답이면 스트림을 연다
	readyFn    func(n int, last string) string
	putFn      func(n int, p model.DeviceSessionsPut) *fakeReply
	attemptsFn func(q url.Values) *fakeReply
	reportFn   func(n int, rep fakeReport) *fakeReply
	noteFn     func(id int64) *fakeReply
	unackedFn  func(q url.Values) *fakeReply // nil 응답이면 빈 목록
	healthzFn  func() *fakeReply

	conns chan *streamConn
	nconn atomic.Int32
	quit  chan struct{}

	// 관측 경로(agent_observe_test.go). Bearer · 멱등 키 검사보다 **앞에서** 가른다 - 무자격 healthz 와 멱등 키 없는 관측 PUT 이 실제 계약이다.
	prefixes []string    // 기준 경로 접두(이것을 떼고 경로를 고른다)
	obsHz    []obsReq    // /healthz 전부(자격 유무와 무관하게 헤더로 가르기 전에 적는다 - 관측 시험은 Auth 가 빈 것만 허용한다)
	obsPuts  []obsReq    // PUT /api/v1/observations
	obsHzBad func() bool // 참이면 관측 healthz 가 fd 서버의 답이 아니다(판 칸 없음 - 미도달)
	obsCap   bool        // healthz 의 observations 칸(기본 참 - newFakeDevice)
	obsPutFn func(obsReq) *fakeReply
	obsHold  func(r *http.Request) // 관측 PUT 을 막아 둘 자리(nil 이면 곧 답한다)
	tokens   []string              // agentTestToken 말고도 받는 토큰
}

// obsReq 는 가짜 서버가 받은 관측 요청 하나다.
type obsReq struct {
	Prefix, Auth, Idem, Trigger, Project string
	Body                                 []byte
	Canceled                             bool // 막아 둔 사이 클라이언트가 끊었다
}

func newFakeDevice(t *testing.T) *fakeDevice {
	f := &fakeDevice{t: t, obsCap: true, rings: map[string]string{}, settled: map[int64]bool{}, keys: map[string][]string{}, conns: make(chan *streamConn, 64), quit: make(chan struct{})}
	f.srv = httptest.NewServer(f)
	t.Cleanup(func() {
		close(f.quit)
		f.srv.CloseClientConnections()
		f.srv.Close()
	})
	return f
}

// set 은 잠금 아래에서 바꾼다(agent 가 도는 동안 응답을 바꿀 때).
func (f *fakeDevice) set(fn func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn()
}

// setAttempts 는 미완료 시도 목록을 갈음한다(그 id 의 끝남 표시는 지운다).
func (f *fakeDevice) setAttempts(as ...model.DeviceAttempt) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.attempts = as
	for _, a := range as {
		delete(f.settled, a.ID)
	}
}

func (f *fakeDevice) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	prefix := ""
	f.mu.Lock()
	for _, p := range f.prefixes {
		if rest, ok := strings.CutPrefix(r.URL.Path, p+"/"); ok {
			prefix, r.URL.Path = p, "/"+rest
			break
		}
	}
	f.mu.Unlock()
	if f.serveObs(w, r, prefix) {
		return
	}
	f.mu.Lock()
	f.paths = append(f.paths, r.Method+" "+r.URL.RequestURI())
	f.rings[r.Method+" "+r.URL.Path] = r.Header.Get(model.HeaderRing)
	key := r.Header.Get("Idempotency-Key")
	write := r.Method != http.MethodGet && r.Method != http.MethodHead
	if write {
		f.keys[r.Method+" "+r.URL.Path] = append(f.keys[r.Method+" "+r.URL.Path], key)
	}
	alt := f.altToken
	tokens := f.tokens
	f.mu.Unlock()
	if bearer := r.Header.Get("Authorization"); bearer != "Bearer "+agentTestToken && (alt == "" || bearer != "Bearer "+alt) &&
		!slices.ContainsFunc(tokens, func(t string) bool { return bearer == "Bearer "+t }) {
		f.reply(w, fdErrReply(http.StatusUnauthorized, "credential_unknown", nil))
		return
	}
	if write && key == "" { // 실제 서버와 같다 - 모든 쓰기는 멱등 키를 싣는다
		f.reply(w, fdErrReply(http.StatusBadRequest, "idempotency_key_required", nil))
		return
	}
	p := r.URL.Path
	switch {
	case r.Method == http.MethodGet && p == healthzPath:
		f.mu.Lock()
		fn := f.healthzFn
		f.mu.Unlock()
		if fn != nil {
			f.reply(w, fn())
			return
		}
		f.reply(w, jsonReply(http.StatusOK, map[string]any{"status": "ok", "api_version": "1", "device_stream_v": model.DeviceStreamV}))
	case r.Method == http.MethodGet && p == "/api/v1/stream":
		f.serveStream(w, r)
	case r.Method == http.MethodPut && p == "/api/v1/devices/self/sessions":
		f.servePut(w, r)
	case r.Method == http.MethodGet && p == "/api/v1/devices/self/attempts":
		f.serveAttempts(w, r)
	case r.Method == http.MethodPost && strings.HasPrefix(p, "/api/v1/notifications/") && strings.HasSuffix(p, "/delivered"):
		f.serveReport(w, r)
	case r.Method == http.MethodGet && p == "/api/v1/notifications":
		q := r.URL.Query()
		f.mu.Lock()
		f.unackeds = append(f.unackeds, q)
		fn := f.unackedFn
		f.mu.Unlock()
		if fn != nil {
			if rep := fn(q); rep != nil {
				f.reply(w, rep)
				return
			}
		}
		f.reply(w, jsonReply(http.StatusOK, map[string]any{"notifications": []any{}, "unacked": 0, "more": false, "next": 0}))
	case r.Method == http.MethodGet && strings.HasPrefix(p, "/api/v1/notifications/"):
		id, _ := strconv.ParseInt(strings.TrimPrefix(p, "/api/v1/notifications/"), 10, 64)
		f.mu.Lock()
		f.noteGets = append(f.noteGets, id)
		fn := f.noteFn
		f.mu.Unlock()
		if fn != nil {
			f.reply(w, fn(id))
			return
		}
		f.reply(w, fdErrReply(http.StatusNotFound, "not_found", nil))
	default:
		f.reply(w, fdErrReply(http.StatusNotFound, "no_route", nil))
	}
}

// serveObs 는 관측 경로(/healthz · PUT /api/v1/observations)를 받아 적는다 - 적기는 헤더로 가르기 **전**이다(자격을 실은 healthz 도 obsHz 에
// 남아 공통 단정이 잡는다). 자격 있는 healthz 는 적은 뒤 기기 API 쪽(옛 서버 판별)으로 넘긴다. 다른 경로면 거짓이다.
func (f *fakeDevice) serveObs(w http.ResponseWriter, r *http.Request, prefix string) bool {
	if r.Method == http.MethodGet && r.URL.Path == healthzPath {
		f.mu.Lock()
		f.obsHz = append(f.obsHz, obsReq{Prefix: prefix, Auth: r.Header.Get("Authorization")})
		f.mu.Unlock()
	}
	switch {
	case r.Method == http.MethodGet && r.URL.Path == healthzPath && r.Header.Get("Authorization") == "":
		f.mu.Lock()
		cap, bad := f.obsCap, f.obsHzBad
		f.mu.Unlock()
		if bad != nil && bad() {
			f.reply(w, jsonReply(http.StatusOK, map[string]any{"status": "ok"}))
			return true
		}
		f.reply(w, jsonReply(http.StatusOK, map[string]any{"status": "ok", "api_version": "1", "device_stream_v": model.DeviceStreamV,
			"observations": cap}))
		return true
	case r.URL.Path == model.ObservationsPath:
		body, _ := io.ReadAll(r.Body)
		var b struct {
			Trigger string `json:"trigger"`
			Project string `json:"project"`
		}
		_ = json.Unmarshal(body, &b)
		q := obsReq{Prefix: prefix, Auth: r.Header.Get("Authorization"), Idem: r.Header.Get("Idempotency-Key"), Trigger: b.Trigger,
			Project: b.Project, Body: body}
		f.mu.Lock()
		hold, fn := f.obsHold, f.obsPutFn
		f.mu.Unlock()
		if hold != nil {
			hold(r)
			q.Canceled = r.Context().Err() != nil
		}
		f.mu.Lock()
		f.obsPuts = append(f.obsPuts, q)
		f.mu.Unlock()
		if fn != nil {
			if rep := fn(q); rep != nil {
				f.reply(w, rep)
				return true
			}
		}
		f.reply(w, &fakeReply{status: http.StatusOK, ctype: "application/json", hdr: http.Header{model.HeaderObservations: {"1"}},
			body: `{"accepted":true,"want":{"ancestry":[],"files":[]},"want_unknown":false,"next_after_s":300}`})
		return true
	}
	return false
}

func (f *fakeDevice) obsPutsCopy() []obsReq {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]obsReq(nil), f.obsPuts...)
}

func (f *fakeDevice) obsHzCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.obsHz)
}

func (f *fakeDevice) obsHzCopy() []obsReq {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]obsReq(nil), f.obsHz...)
}

func (f *fakeDevice) reply(w http.ResponseWriter, rep *fakeReply) {
	if rep.delay > 0 {
		time.Sleep(rep.delay)
	}
	for k, vs := range rep.hdr {
		for _, v := range vs {
			w.Header().Add(k, v)
		}
	}
	if rep.ctype != "" {
		w.Header().Set("Content-Type", rep.ctype)
	}
	w.WriteHeader(rep.status)
	_, _ = io.WriteString(w, rep.body)
}

func (f *fakeDevice) serveStream(w http.ResponseWriter, r *http.Request) {
	n := int(f.nconn.Add(1))
	f.mu.Lock()
	fn, rf := f.streamFn, f.readyFn
	f.mu.Unlock()
	if fn != nil {
		if rep := fn(n, r); rep != nil {
			f.reply(w, rep)
			return
		}
	}
	c := &streamConn{n: n, lastID: r.Header.Get("Last-Event-ID"), hasLast: len(r.Header.Values("Last-Event-ID")) > 0,
		auth: r.Header.Get("Authorization"), send: make(chan string, 256), end: make(chan struct{}), gone: make(chan struct{})}
	defer close(c.gone)
	w.Header().Set("Content-Type", "text/event-stream")
	w.WriteHeader(http.StatusOK)
	fl := w.(http.Flusher)
	cur, _ := strconv.ParseInt(c.lastID, 10, 64)
	ready := readyText(model.DeviceStreamV, cur, 20)
	if rf != nil {
		ready = rf(n, c.lastID)
	}
	_, _ = io.WriteString(w, ready)
	fl.Flush()
	f.conns <- c
	emit := func(s string) bool {
		if _, err := io.WriteString(w, s); err != nil {
			return false
		}
		fl.Flush()
		return true
	}
	for {
		select {
		case s := <-c.send:
			if !emit(s) {
				return
			}
		case <-c.end:
			// 닫기 앞에 실은 글을 다 쓰고 맺는다 - 한 select 가 둘 다 준비된 것을 무작위로 고르면 닫기가 앞 글을 앞지른다.
			for {
				select {
				case s := <-c.send:
					if !emit(s) {
						return
					}
				default:
					return
				}
			}
		case <-r.Context().Done():
			return
		case <-f.quit:
			return
		}
	}
}

func (f *fakeDevice) servePut(w http.ResponseWriter, r *http.Request) {
	var p model.DeviceSessionsPut
	if err := json.NewDecoder(r.Body).Decode(&p); err != nil {
		f.reply(w, fdErrReply(http.StatusBadRequest, "bad_request", nil))
		return
	}
	f.mu.Lock()
	f.puts = append(f.puts, p)
	n, fn := len(f.puts), f.putFn
	f.mu.Unlock()
	if fn != nil {
		if rep := fn(n, p); rep != nil {
			f.reply(w, rep)
			return
		}
	}
	f.mu.Lock()
	gen := p.Gen
	switch {
	case p.Gen == 0:
		f.gen++
		gen = f.gen
	case p.Gen != f.gen:
		f.mu.Unlock()
		f.reply(w, fdErrReply(http.StatusConflict, model.CodeAgentSuperseded, nil))
		return
	}
	f.mu.Unlock()
	f.reply(w, jsonReply(http.StatusOK, model.DeviceSessionsResult{Gen: gen, Accepted: len(p.Sessions), Unknown: []string{},
		AliveS: model.DeviceAliveSeconds}))
}

func (f *fakeDevice) serveAttempts(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	f.mu.Lock()
	f.fetches = append(f.fetches, q)
	fn := f.attemptsFn
	f.mu.Unlock()
	if fn != nil {
		if rep := fn(q); rep != nil {
			f.reply(w, rep)
			return
		}
	}
	after, _ := strconv.ParseInt(q.Get("after"), 10, 64)
	f.mu.Lock()
	list := []model.DeviceAttempt{}
	for _, a := range f.attempts {
		if !f.settled[a.ID] && a.ID > after {
			list = append(list, a)
		}
	}
	f.mu.Unlock()
	f.reply(w, jsonReply(http.StatusOK, model.DeviceAttemptsPage{Attempts: list}))
}

func (f *fakeDevice) serveReport(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/api/v1/notifications/"), "/delivered"), 10, 64)
	var body model.AttemptReport
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		f.reply(w, fdErrReply(http.StatusBadRequest, model.CodeBadReport, nil))
		return
	}
	rep := fakeReport{Note: id, Body: body}
	f.mu.Lock()
	f.reports = append(f.reports, rep)
	n, fn := len(f.reports), f.reportFn
	f.mu.Unlock()
	if fn != nil {
		if out := fn(n, rep); out != nil {
			f.reply(w, out)
			return
		}
	}
	var res model.AttemptReportResults
	f.mu.Lock()
	for _, it := range body.Attempts {
		f.settled[it.ID] = true
		res.Results = append(res.Results, model.AttemptReportResult{ID: it.ID, Result: model.ReportSettled})
	}
	f.mu.Unlock()
	f.reply(w, jsonReply(http.StatusOK, res))
}

// nextConn 은 다음 스트림 연결(ready 를 쓴 뒤)이다.
func (f *fakeDevice) nextConn(t *testing.T) *streamConn {
	t.Helper()
	select {
	case c := <-f.conns:
		return c
	case <-time.After(agentWait):
		t.Fatalf("스트림 연결을 %s 안에 못 받았다(지금까지 %d 번)", agentWait, f.nconn.Load())
		return nil
	}
}

// noConn 은 d 동안 새 스트림 연결이 없음을 잰다.
func (f *fakeDevice) noConn(t *testing.T, d time.Duration, why string) {
	t.Helper()
	select {
	case c := <-f.conns:
		t.Fatalf("%s - 그런데 스트림 연결 %d 번째가 섰다", why, c.n)
	case <-time.After(d):
	}
}

func (f *fakeDevice) keysCopy(route string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.keys[route]...)
}

func (f *fakeDevice) putsCopy() []model.DeviceSessionsPut {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]model.DeviceSessionsPut(nil), f.puts...)
}

func (f *fakeDevice) reportsCopy() []fakeReport {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]fakeReport(nil), f.reports...)
}

func (f *fakeDevice) fetchCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.fetches)
}

func (f *fakeDevice) fetchesCopy() []url.Values {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]url.Values(nil), f.fetches...)
}

func (f *fakeDevice) unackedCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.unackeds)
}

// reported 는 지금까지 보고된 (시도 id → 마지막 보고 항목)이다.
func (f *fakeDevice) reported() map[int64]model.AttemptReportItem {
	out := map[int64]model.AttemptReportItem{}
	for _, r := range f.reportsCopy() {
		for _, it := range r.Body.Attempts {
			out[it.ID] = it
		}
	}
	return out
}

// ── 스트림 프레임 ──

func sseText(id string, v any) string {
	b, err := api.EncodeSSE(id, v)
	if err != nil {
		panic(err)
	}
	return string(b)
}

func readyText(v int, cursor, pingS int64) string {
	return "retry: 2000\n" + sseText(strconv.FormatInt(cursor, 10),
		map[string]any{"kind": model.StreamFrameReady, "v": v, "cursor": cursor, "ping_s": pingS, "retry_ms": 2000})
}

func notifyText(id int64, ringBy string) string {
	return sseText(strconv.FormatInt(id, 10),
		map[string]any{"id": id, "kind": model.StreamFrameNotify, "project": "proj", "item": "card", "ring_by": ringBy})
}

const planText = "data: {\"kind\":\"plan\"}\n\n"

func resyncText(cursor int64, reason string) string {
	return sseText("", map[string]any{"kind": model.StreamFrameResync, "cursor": cursor, "reason": reason})
}

// ── 가짜 받는 세션 소켓 ──

type fakeSock struct {
	path string
	ln   net.Listener
	mu   sync.Mutex
	got  []string
}

// shortDir 은 소켓을 둘 짧은 임시 폴더다(macOS 유닉스 소켓 경로 104바이트 한도 - t.TempDir 는 길다).
func shortDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "fda")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return dir
}

func newFakeSock(t *testing.T, path string) *fakeSock {
	t.Helper()
	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Fatalf("가짜 소켓을 못 열었다(%s): %v", path, err)
	}
	s := &fakeSock{path: path, ln: ln}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				_ = c.SetReadDeadline(time.Now().Add(agentWait))
				b, _ := io.ReadAll(c)
				if len(b) > 0 {
					s.mu.Lock()
					s.got = append(s.got, string(b))
					s.mu.Unlock()
				}
			}()
		}
	}()
	return s
}

func (s *fakeSock) lines() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.got...)
}

// heads 는 받은 줄마다 초인종 글의 첫 줄(봉투 안 첫 줄)이다.
func (s *fakeSock) heads(t *testing.T) []string {
	t.Helper()
	var out []string
	for _, l := range s.lines() {
		out = append(out, doorbellHeadOf(t, l))
	}
	return out
}

func doorbellHeadOf(t *testing.T, line string) string {
	t.Helper()
	var w struct {
		Type      string `json:"type"`
		SessionID string `json:"session_id"`
		From      string `json:"from"`
		Message   struct {
			Content string `json:"content"`
		} `json:"message"`
	}
	if !strings.HasSuffix(line, "\n") || strings.Count(line, "\n") != 1 {
		t.Fatalf("받은 줄이 한 줄(끝 줄바꿈 하나)이 아니다: %q", line)
	}
	if err := json.Unmarshal([]byte(line), &w); err != nil {
		t.Fatalf("받은 줄이 JSON 이 아니다: %v (%q)", err, line)
	}
	parts := strings.Split(w.Message.Content, "\n")
	if w.Type != "user" || w.From != judge.DoorbellSender || len(parts) != 4 || parts[2] != judge.DoorbellSecondLine {
		t.Fatalf("받은 줄의 꼴이 초인종이 아니다: %q", line)
	}
	return parts[1]
}

// ── 끼운 agent 실행 ──

type fakeClock struct{ wall, mono atomic.Int64 }

func (c *fakeClock) Wall() time.Time { return time.Now().Round(0).Add(time.Duration(c.wall.Load())) }
func (c *fakeClock) Mono() time.Time { return time.Now().Add(time.Duration(c.mono.Load())) }

type agentRig struct {
	t       *testing.T
	f       *fakeDevice
	root    string
	home    string
	env     map[string]string
	k       agentKnobs
	clock   *fakeClock
	sockDir string

	mu          sync.Mutex
	backoffs    []judge.BackoffIn
	noBytes     []int64
	backoffWait time.Duration
	noByteWait  time.Duration
	dialFn      func(ctx context.Context, path string) (net.Conn, error)
	sent        map[string][]time.Time // 소켓 자리마다 agent 가 줄 하나를 쓰기 시작한 때(보내는 쪽 시각 - 쓰지 않은 연결은 안 든다)

	logs   *lockedBuffer
	out    *lockedBuffer
	cancel context.CancelFunc
	done   chan int
}

func newAgentRig(t *testing.T) *agentRig {
	t.Helper()
	return newAgentRigOn(t, newFakeDevice(t))
}

// newAgentRigOn 은 가짜 서버 f 를 함께 쓰는 받침이다(상태 폴더는 따로 - 두 상태 폴더 시험).
func newAgentRigOn(t *testing.T, f *fakeDevice) *agentRig {
	t.Helper()
	// 무바이트 기한은 기본으로 안 걸린다(한 시간) - 가짜 서버는 ping 을 안 보내서, 짧으면 부하로 시험이 늘어진 사이 스트림이 끊기고 다시 붙어
	// (ready 가 경고 칸을 비우고 · 쓴 프레임이 죽은 연결로 간다) 시험이 잰 것과 다른 길을 탄다. 그 기한을 재는 시험만 줄인다.
	r := &agentRig{t: t, f: f, root: t.TempDir(), home: t.TempDir(), clock: &fakeClock{}, sockDir: shortDir(t),
		backoffWait: 10 * time.Millisecond, noByteWait: time.Hour, logs: &lockedBuffer{}, out: &lockedBuffer{}}
	r.env = map[string]string{"FD_STATE_DIR": r.root, "HOME": r.home}
	r.saveConfig(agentTestAccount)
	k := defaultAgentKnobs()
	k.Tick = 20 * time.Millisecond
	k.Rescan = 250 * time.Millisecond
	k.Reconcile = time.Hour
	k.APITimeout = agentWait / 3 // 기한을 재는 시험만 줄인다 - 부하에서 가짜 서버의 한 답이 몇 초 걸려도 그 요청을 실패로 치지 않게
	k.LineGap = time.Millisecond
	k.BatchGap = 5 * time.Millisecond
	k.Collect = 0 // 모음 창 없음 - 창을 재는 시험만 켠다
	k.SelfWatch = time.Hour
	k.NoByte = func(pingS int64) time.Duration {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.noBytes = append(r.noBytes, pingS)
		return r.noByteWait
	}
	k.Backoff = func(in judge.BackoffIn) time.Duration {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.backoffs = append(r.backoffs, in)
		return r.backoffWait
	}
	k.Wall, k.Mono = r.clock.Wall, r.clock.Mono
	k.Dial = func(ctx context.Context, path string) (net.Conn, error) {
		r.mu.Lock()
		fn := r.dialFn
		r.mu.Unlock()
		if fn == nil {
			fn = dialUnix
		}
		c, err := fn(ctx, path)
		if err != nil {
			return nil, err
		}
		return &sentConn{Conn: c, first: func() {
			at := time.Now()
			r.mu.Lock()
			defer r.mu.Unlock()
			if r.sent == nil {
				r.sent = map[string][]time.Time{}
			}
			r.sent[path] = append(r.sent[path], at)
		}}, nil
	}
	r.k = k
	t.Cleanup(func() {
		if t.Failed() {
			logs := r.logs.String()
			if len(logs) > 12000 {
				logs = logs[len(logs)-12000:]
			}
			t.Logf("fd agent 기록(끝):\n%s\n출력:\n%s", logs, r.out.String())
		}
	})
	t.Cleanup(r.stop)
	return r
}

// saveConfig 는 서버 항목 main(가짜 서버 주소 · 계정) 과 그 기기 토큰을 쓴다.
func (r *agentRig) saveConfig(account string) {
	r.t.Helper()
	path, _ := ConfigPath(envOf(r.env), r.home)
	if err := SaveConfig(path, Config{Servers: []ServerEntry{{Name: agentTestServer, URL: r.f.srv.URL, Account: account}}}); err != nil {
		r.t.Fatalf("설정을 못 썼다: %v", err)
	}
	origin, ok := OriginOf(r.f.srv.URL)
	if !ok {
		r.t.Fatalf("origin 을 못 읽었다: %s", r.f.srv.URL)
	}
	if err := SaveToken(path, agentTestServer, StoredToken{Origin: origin, Token: agentTestToken, DeviceID: agentTestMachine}); err != nil {
		r.t.Fatalf("토큰을 못 썼다: %v", err)
	}
}

func (r *agentRig) start() {
	r.t.Helper()
	if r.cancel != nil {
		r.t.Fatal("agent 가 이미 돈다")
	}
	ctx, cancel := context.WithCancel(context.Background())
	r.cancel, r.done = cancel, make(chan int, 1)
	log := slog.New(slog.NewTextHandler(r.logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	k := r.k
	go func() { r.done <- agentRun(ctx, envOf(r.env), r.root, r.out, log, k, agentRunOpts{}) }()
}

func (r *agentRig) stop() {
	if r.cancel == nil {
		return
	}
	r.cancel()
	select {
	case <-r.done:
	case <-time.After(agentWait):
		r.t.Errorf("fd agent 가 %s 안에 안 끝났다", agentWait)
	}
	r.cancel = nil
}

func (r *agentRig) setDial(fn func(ctx context.Context, path string) (net.Conn, error)) {
	r.mu.Lock()
	r.dialFn = fn
	r.mu.Unlock()
}

// sentConn 은 첫 쓰기 때 first 를 한 번 부르는 연결이다(rig 가 보낸 줄의 시각을 보내는 쪽에서 적는다).
type sentConn struct {
	net.Conn
	once  sync.Once
	first func()
}

func (c *sentConn) Write(b []byte) (int, error) {
	c.once.Do(c.first)
	return c.Conn.Write(b)
}

// sentLines 는 s 로 보낸 줄이 모두 s 에 닿을 때까지 기다린 뒤(받는 쪽의 기록은 보고보다 늦을 수 있다) 줄마다 보낸 때를 낸다. 줄 사이
// 간격은 보낸 쪽 시각으로 잰다 - 받는 쪽 시각은 부하에서 받기가 밀리면 간격이 줄어 아래 문턱이 늦음만으로 진다.
func (r *agentRig) sentLines(t *testing.T, s *fakeSock) []time.Time {
	t.Helper()
	sent := func() []time.Time {
		r.mu.Lock()
		defer r.mu.Unlock()
		return append([]time.Time(nil), r.sent[s.path]...)
	}
	waitFor(t, s.path+" 로 보낸 줄이 다 닿는다", func() bool { return len(s.lines()) == len(sent()) })
	return sent()
}

func (r *agentRig) backoffsCopy() []judge.BackoffIn {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]judge.BackoffIn(nil), r.backoffs...)
}

func (r *agentRig) stateDir() string { return filepath.Join(r.root, agentDirName) }

// state 는 상태 파일 <상태>/agent/main.json 을 읽는다(없으면 빈 값).
func (r *agentRig) state() agentState {
	var st agentState
	b, err := os.ReadFile(agentStatePath(r.stateDir(), agentTestServer))
	if err == nil {
		_ = json.Unmarshal(b, &st)
	}
	return st
}

func (r *agentRig) record(id int64) (rangRecord, bool) {
	for _, rec := range r.state().Rang {
		if rec.Attempt == id {
			return rec, true
		}
	}
	return rangRecord{}, false
}

func (r *agentRig) sock(name string) *fakeSock {
	return newFakeSock(r.t, filepath.Join(r.sockDir, name))
}

func (r *agentRig) regDir() *privDir {
	r.t.Helper()
	dir, err := regFolder(r.root, agentTestServer)
	if err != nil {
		r.t.Fatalf("받는 곳 폴더: %v", err)
	}
	r.t.Cleanup(dir.close)
	return dir
}

// stateH 는 agent 폴더의 핸들이다(없으면 만든다 - 상태 파일을 미리 쓰거나 읽는 자리).
func (r *agentRig) stateH() *privDir {
	r.t.Helper()
	dir, err := openPrivDir(r.root, agentDirName)
	if err != nil {
		r.t.Fatalf("agent 폴더: %v", err)
	}
	r.t.Cleanup(dir.close)
	return dir
}

// register 는 훅의 SessionStart 처럼 차례를 받아 받는 곳을 적는다.
func (r *agentRig) register(cc, session string, s *fakeSock) {
	r.t.Helper()
	dir := r.regDir()
	k, err := regTakeTick(dir)
	if err != nil {
		r.t.Fatalf("차례: %v", err)
	}
	id, ok := sockIDAt(s.path)
	if !ok {
		r.t.Fatalf("소켓 객체를 못 쟀다: %s", s.path)
	}
	res, err := regApply(dir, regEventStart, k, sessionReg{CC: cc, FdSession: session, Socket: s.path, SockID: &id, Mode: "bypassPermissions"}, time.Now())
	if err != nil || (res != regWritten && res != regReplaced) {
		r.t.Fatalf("받는 곳을 못 적었다: %s %v", res, err)
	}
}

// testAttempt 는 기기 API 꼴의 시도 하나다(만든 때는 id 로 갈린다).
func testAttempt(id, note int64, session, cc, item string) model.DeviceAttempt {
	return model.DeviceAttempt{ID: id, Gen: 1, Lease: 1, Notification: note,
		CreatedAt: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC).Add(time.Duration(id) * time.Second).Format(model.StampLayout),
		AgeS:      30, Round: 1, Rung: 1, Session: session, CC: cc, Kind: "comment", Project: "proj", Item: item, ExpiresInMS: 60_000}
}

// agentWait 는 「곧 된다」를 기다리는 모든 자리(waitFor · waitChan · nextConn · 받침의 읽기 · 멈춤)의 한 천장이다. 된 순간 돌아오므로 초록
// 시험의 시간은 안 늘고, 천장은 못 된 시험이 지는 데만 걸린다. 자리마다 몇 초를 박으면 같은 맥에서 시험이 겹친 부하(lsof · 고루틴 깨움이
// 수 초씩 밀린다)에서 「늦음」을 「안 됨」으로 읽어 회차마다 다른 시험이 진다. 「얼마 안에」 자체가 제품 계약인 자리(무바이트 · 요청 기한 ·
// 재보고 간격)는 그 노브를 시험이 직접 줄여 재고, 이 천장을 쓰지 않는다.
const agentWait = time.Minute

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	end := time.Now().Add(agentWait)
	for !cond() {
		if time.Now().After(end) {
			t.Fatalf("%s - %s 안에 안 됐다", what, agentWait)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// hold 는 d 동안 cond 가 늘 참인지 잰다.
func hold(t *testing.T, d time.Duration, what string, cond func() bool) {
	t.Helper()
	end := time.Now().Add(d)
	for time.Now().Before(end) {
		if !cond() {
			t.Fatalf("%s - 깨졌다", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}
