package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/kweiza/flightdeck/internal/filelock"
	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
)

// fd agent - 원장 초인종을 이 기기의 받는 세션 소켓에 울리는 상주 프로세스다(`fd agent run` 앞에서 돌기 · `fd agent status`).
//
// 서버 항목마다(계정 기기 토큰 fdd_ 만) 독립으로 돈다 - 한 서버의 실패가 다른 서버를 안 막는다. 서버 하나에 고루틴은 스트림 · 세션 목록 ·
// 시도 처리 · 미확인 맞추기 · 상태 쓰기(하나)다.
//
//   - 세션 목록(PUT /api/v1/devices/self/sessions): 받는 곳 파일을 훑어 소켓을 쓰지 않는 connect 로 재고, 살아 있는 세션과 관측 번호를
//     싣는다(생존 · 관측 · 점유). 차지(gen 0)는 그 서버에 대한 이 실행의 첫 PUT 과 409 agent_superseded 뒤에만이다.
//   - 시도 처리(GET /api/v1/devices/self/attempts → 울리기 → POST /api/v1/notifications/{id}/delivered): 이 연결 세대에 유효한 PUT 이
//     있을 때만 회수한다. 울린 뒤 기록하고, 기록한 뒤 보고한다(울리고 기록 전에 죽으면 다시 운다 - 최소 한 번).
//   - 미확인 맞추기(GET /api/v1/notifications?state=unacked): 모든 ready · resync 곧, 그 밖은 5분마다 - 세션 목록 · 시도와 무관하게 돈다.
//   - 스트림(GET /api/v1/stream, agent_stream.go)은 힌트다: 정본은 미완료 시도 목록과 미확인 목록이다.
//
// ★ 다시 띄우기는 손이다(사용자 서비스 · 터미널). 실행 파일이 바뀌면 깨끗이 끝낸다.

const agentHelp = "fd agent run · fd agent status"

// agentKnobs 는 fd agent 의 시간 · 한도와 끼움 자리다. 운영은 defaultAgentKnobs 이고, 시험이 줄인 값 · 가짜 시계 · 막히는 연결을 끼운다.
type agentKnobs struct {
	Tick          time.Duration // 커서 저장 · 시계 뜀 · 받는 곳 목록 바뀜을 재는 틱(5초)
	Rescan        time.Duration // 소켓 훑기 · PUT 주기(60초)
	Reconcile     time.Duration // 미확인 맞추기 · 시도 회수 · 옛 서버 다시 보기 주기(5분)
	Disabled      time.Duration // 계정 꺼짐의 다시 묻기 주기(10분)
	APITimeout    time.Duration // 기기 API 요청 하나의 전체 기한(5초 - 스트림은 이것을 안 쓴다)
	FirstRetry    time.Duration // 첫 ready 전의 retry(2초)
	RingMargin    time.Duration // 로컬 기한 = 요청 시작 + expires_in − 이것(10초)
	LineGap       time.Duration // 한 묶음의 줄 사이(250 ms)
	BatchGap      time.Duration // 같은 세션 다음 묶음까지(5초)
	ProbeBudget   time.Duration // 한 훑기의 소켓 재기 예산(3초)
	CacheFresh    time.Duration // 못 잰 세션을 지난 관측 그대로 싣는 창(60초)
	DeadClean     time.Duration // 확정 죽음 · 끝 표지를 지우기까지(1시간)
	SelfWatch     time.Duration // 실행 파일 바뀜을 재는 주기(30초)
	UnreportedCap int           // 미보고 기록의 발송 용량(1,000) - 차면 새 울림을 멈추고 보고부터
	AuditKeep     int           // 끝난 기록을 감사용으로 남기는 수(1,000)
	NoByte        func(pingS int64) time.Duration
	Backoff       func(judge.BackoffIn) time.Duration
	Wall          func() time.Time // 벽시계(단조 값 없음)
	Mono          func() time.Time // 단조 시계
	Dial          ringDialer
}

func defaultAgentKnobs() agentKnobs {
	return agentKnobs{
		Tick: 5 * time.Second, Rescan: 60 * time.Second, Reconcile: 5 * time.Minute, Disabled: 10 * time.Minute,
		APITimeout: 5 * time.Second, FirstRetry: judge.AgentFirstRetry, RingMargin: 10 * time.Second,
		LineGap: judge.DoorbellLineGap, BatchGap: judge.DoorbellBatchGap, ProbeBudget: probeBudget,
		CacheFresh: 60 * time.Second, DeadClean: time.Hour, SelfWatch: 30 * time.Second,
		UnreportedCap: 1000, AuditKeep: 1000,
		NoByte:  judge.NoByteTimeout,
		Backoff: func(in judge.BackoffIn) time.Duration { return judge.Backoff(in, rand.Float64()) },
		Wall:    func() time.Time { return time.Now().Round(0) },
		Mono:    time.Now,
		Dial:    dialUnix,
	}
}

// runAgent 는 `fd agent …` 다. App 을 만들지 않는다 - 저장소 좌표 · 세션 축과 무관하게 서버 항목 전부를 돈다.
func runAgent(ctx context.Context, args []string, env func(string) (string, bool), out io.Writer, log *slog.Logger) int {
	if len(args) == 0 {
		fmt.Fprintln(out, "하위 명령이 없다: "+agentHelp)
		return 2
	}
	root := agentRoot(env, homeDir(env))
	switch args[0] {
	case "run":
		if len(args) > 1 {
			fmt.Fprintln(out, "모르는 인자다: "+agentHelp)
			return 2
		}
		ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
		defer stop()
		return agentRun(ctx, env, root, out, log, defaultAgentKnobs(), true)
	case "status":
		return agentStatus(root, out)
	}
	fmt.Fprintln(out, "모르는 하위 명령이다: "+agentHelp)
	return 2
}

// agentLock 은 agent 잠금(<상태>/agent/lock)을 잡는다. held 가 거짓이면 남이 쥐고 있다. create 가 거짓이면(진단) 폴더 · 파일을 만들지 않고,
// 없으면 아무도 안 쥔 것이다.
func agentLock(root string, create bool) (release func(), held bool, err error) {
	if !filelock.Supported {
		return nil, false, errors.New("이 플랫폼은 파일 잠금을 못 건다")
	}
	path := filepath.Join(root, agentDirName, "lock")
	flags := os.O_RDWR | agentOpenFlags
	if create {
		if _, err := privateDir(root, agentDirName); err != nil {
			return nil, false, err
		}
		flags |= os.O_CREATE
	}
	f, err := os.OpenFile(path, flags, 0o600)
	if errors.Is(err, os.ErrNotExist) && !create {
		return func() {}, true, nil
	}
	if err != nil {
		return nil, false, err
	}
	ok, err := filelock.TryLock(f)
	if err != nil || !ok {
		f.Close()
		return nil, false, err
	}
	return func() { filelock.Unlock(f); f.Close() }, true, nil
}

// agentOff 는 이 상태 폴더의 fd agent 가 꺼져 있는가다(잠금을 잡을 수 있으면 꺼짐). 폴더 · 파일을 만들지 않는다.
func agentOff(root string) bool {
	release, held, err := agentLock(root, false)
	if err != nil || !held {
		return err != nil
	}
	release()
	return true
}

// agentOffLine 은 fd doctor · status 의 꺼짐 한 줄이다.
const agentOffLine = "fd agent 꺼짐 - 초인종이 안 간다(fd agent run 으로 띄운다)"

// agentRun 은 `fd agent run` 이다. 잠금을 못 잡으면 1 로 끝난다. watchSelf 가 참이면 실행 파일이 바뀔 때 깨끗이 끝낸다.
func agentRun(ctx context.Context, env func(string) (string, bool), root string, out io.Writer, log *slog.Logger, k agentKnobs, watchSelf bool) int {
	if !agentSupported {
		fmt.Fprintln(out, "이 플랫폼에서는 fd agent 가 초인종(유닉스 소켓)을 울리지 못한다")
		return 1
	}
	release, held, err := agentLock(root, true)
	if err != nil {
		fmt.Fprintln(out, "fd agent 잠금을 못 잡았다: "+err.Error())
		return 1
	}
	if !held {
		fmt.Fprintln(out, "다른 fd agent 가 이 상태 폴더에서 이미 돈다 - 하나만 띄운다(fd agent status 로 본다)")
		return 1
	}
	defer release()
	dir := filepath.Join(root, agentDirName)
	id, err := agentSecret(dir, "id")
	if err == nil {
		var salt string
		if salt, err = agentSecret(dir, "salt"); err == nil {
			var run string
			if run, err = newRunID(); err == nil {
				ctx, cancel := context.WithCancel(ctx)
				defer cancel()
				if watchSelf {
					go agentSelfWatch(ctx, cancel, k.SelfWatch, log)
				}
				r := &agentRunner{get: env, home: homeDir(env), root: root, dir: dir, id: id, salt: salt, run: run, log: log, k: k}
				r.supervise(ctx)
				return 0
			}
		}
	}
	fmt.Fprintln(out, "fd agent 를 띄우지 못했다: "+err.Error())
	return 1
}

// agentSelfWatch 는 이 실행 파일이 바뀌면 cancel 로 깨끗이 끝낸다(다시 띄우기는 손 - 서비스 관리자 · 터미널).
func agentSelfWatch(ctx context.Context, cancel context.CancelFunc, every time.Duration, log *slog.Logger) {
	if !selfWatchSupported() {
		return
	}
	exe, err := os.Executable()
	if err != nil {
		return
	}
	start, _, err := resolveStartID(exeIDOfPath, exe)
	if err != nil {
		return
	}
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		now, serr := exeIDOfPath(exe)
		if act, why := Decide(start, now, ExeID{}, serr); act == ActVerify {
			log.Info("fd agent 실행 파일이 바뀌었다 - 끝낸다(다시 띄우기는 손이다)", "reason", why)
			cancel()
			return
		}
	}
}

// agentRunner 는 상태 폴더 하나의 fd agent 실행이다.
type agentRunner struct {
	get       func(string) (string, bool)
	home      string
	root, dir string
	id, salt  string
	run       string // 이 실행의 차지 키(파일에 안 쓴다)
	log       *slog.Logger
	k         agentKnobs
}

// serverSpec 은 서버 항목 하나에서 fd agent 가 쓰는 것이다(설정 · 토큰 파일에서 읽는다).
type serverSpec struct {
	Name, URL, Origin, Token, Account, Machine, Consent, PinCert string
	Insecure                                                     bool
}

// serverSpecs 는 설정의 서버 항목 가운데 계정 기기 토큰(fdd_)이 그 주소의 origin 에 묶여 있는 것 전부다.
func (r *agentRunner) serverSpecs() ([]serverSpec, string) {
	cfgPath, _ := ConfigPath(r.get, r.home)
	cfg, _, warn := LoadConfig(cfgPath)
	if cfg.Unreadable != "" {
		return nil, cfg.Unreadable
	}
	insecure, _ := r.get(InsecureHTTPEnv)
	var out []serverSpec
	for _, s := range cfg.Servers {
		if JudgeServerName(s.Name) != nil {
			continue
		}
		u, pin := strings.TrimRight(strings.TrimSpace(s.URL), "/"), ""
		if u == "" {
			u, _, pin = LocalServerURL(r.get)
		}
		origin, ok := OriginOf(u)
		if !ok {
			continue
		}
		tf, found, _, _ := cfg.TokenFor(cfgPath, s.Name, origin)
		if !found || !isDeviceToken(tf.Token) {
			continue
		}
		sp := serverSpec{Name: s.Name, URL: u, Origin: origin, Token: tf.Token, Account: s.Account, Machine: firstNonEmpty(tf.DeviceID, s.DeviceID),
			PinCert: pin, Insecure: strings.TrimSpace(insecure) == "1"}
		if pc, ok := cfg.PlaintextConsentAt(u); ok {
			sp.Consent = pc.URL
		}
		out = append(out, sp)
	}
	return out, warn
}

// configFingerprint 는 설정 · 토큰 파일의 바뀜을 재는 지문이다(이름 · 크기 · 수정 시각).
func (r *agentRunner) configFingerprint() string {
	cfgPath, _ := ConfigPath(r.get, r.home)
	paths := []string{cfgPath, ServersPath(cfgPath), PlaintextConsentPath(cfgPath)}
	tokDir := filepath.Dir(TokenPath(cfgPath, "x"))
	if ents, err := os.ReadDir(tokDir); err == nil {
		for _, e := range ents {
			paths = append(paths, filepath.Join(tokDir, e.Name()))
		}
	}
	var b strings.Builder
	for _, p := range paths {
		if fi, err := os.Stat(p); err == nil {
			fmt.Fprintf(&b, "%s|%d|%d;", p, fi.Size(), fi.ModTime().UnixNano())
		}
	}
	return b.String()
}

type serverHandle struct {
	spec   serverSpec
	agent  *serverAgent
	cancel context.CancelFunc
	done   chan struct{}
}

// supervise 는 서버 항목마다 서버 agent 를 띄우고, 설정 · 토큰 파일이 바뀌면 바뀐 항목 · 멈춘 항목을 다시 띄운다.
func (r *agentRunner) supervise(ctx context.Context) {
	handles := map[string]*serverHandle{}
	stopAll := func(keep func(string) bool) {
		for name, h := range handles {
			if keep(name) {
				continue
			}
			h.cancel()
			<-h.done
			delete(handles, name)
		}
	}
	defer stopAll(func(string) bool { return false })
	fp := "\x00"
	t := time.NewTicker(r.k.Tick)
	defer t.Stop()
	for {
		if now := r.configFingerprint(); now != fp {
			fp = now
			specs, warn := r.serverSpecs()
			if warn != "" {
				r.log.Warn("fd agent: 설정 경고", "reason", clip(warn, 300))
			}
			want := map[string]serverSpec{}
			for _, sp := range specs {
				want[sp.Name] = sp
			}
			stopAll(func(name string) bool {
				h := handles[name]
				sp, ok := want[name]
				return ok && sp == h.spec && !h.agent.isStopped()
			})
			for _, sp := range specs {
				if _, ok := handles[sp.Name]; ok {
					continue
				}
				h := &serverHandle{spec: sp, done: make(chan struct{})}
				sctx, cancel := context.WithCancel(ctx)
				h.cancel = cancel
				h.agent = newServerAgent(r, sp, cancel)
				handles[sp.Name] = h
				go func() { defer close(h.done); h.agent.run(sctx) }()
			}
			if len(specs) == 0 {
				r.log.Warn("fd agent: 계정 기기 토큰이 있는 서버 항목이 없다 - fd login 뒤 설정이 바뀌면 붙는다")
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// ── 서버 agent ──

// connScope 는 스트림 연결 세대 하나다. 시도 처리는 이 연결에 유효한 PUT 이 있을 때 만든 범위(scope)에서만 돈다 - 연결이 끝나거나 ·
// 밀려나거나 · 시계가 뛰면 범위를 취소해 대기 중 connect · write 도 곧 끝난다.
type connScope struct {
	id     int64
	ctx    context.Context
	cancel context.CancelFunc
}

type obsRec struct {
	n    int64     // 이 실행 안의 실제 관측 번호
	last time.Time // 마지막 실제 관측(단조)
}

type deadRec struct {
	fp    string
	since time.Time
}

// serverAgent 는 서버 항목 하나의 fd agent 다.
type serverAgent struct {
	r        *agentRunner
	spec     serverSpec
	k        agentKnobs
	log      *slog.Logger
	api      *Client // 기기 API(전체 기한 APITimeout)
	stream   *Client // 스트림(기한 없음 - TLS · 출처 · 프록시 판정은 같은 짓기)
	regDir   string
	stopSelf context.CancelFunc
	saveCh   chan chan error

	mu         sync.Mutex
	st         agentState
	gen        int64 // 지금 점유 세대(charged 일 때만 뜻이 있다)
	charged    bool
	seq        int64
	chargeReq  *model.DeviceSessionsPut // 응답을 못 받은 차지(같은 요청 그대로 다시 보낸다)
	streamV    int
	conn       *connScope
	connSeq    int64
	scope      *connScope // 시도 처리 범위(nil 이면 회수하지 않는다)
	obs        map[string]*obsRec
	dead       map[string]deadRec
	regSig     string
	stopped    string
	warned     map[string]bool
	reportWait time.Time
	// batchEnd 는 세션마다 마지막으로 줄을 쓴 때다 - 같은 세션의 다음 묶음은 회수분이 달라도 BatchGap 뒤에 쓴다. 기다리는 동안 그 세션만
	// 미루고(다른 세션 · 다음 회수는 안 막는다) 때가 되면 다시 회수한다. 시도 처리 고루틴 하나만 쓴다.
	batchEnd map[string]time.Time

	wakePut, wakeFetch, wakeUnacked chan struct{}
}

func newServerAgent(r *agentRunner, sp serverSpec, stopSelf context.CancelFunc) *serverAgent {
	route := plaintextRoute(sp.URL, sp.Consent)
	hcAPI, _ := newHTTPClient(r.k.APITimeout, sp.PinCert, route)
	hcStream, _ := newHTTPClient(0, sp.PinCert, route)
	api := &Client{URL: sp.URL, Token: sp.Token, AllowInsecureHTTP: sp.Insecure, PlaintextConsent: sp.Consent, HTTP: hcAPI, Log: r.log,
		Now: func() time.Time { return time.Now().UTC() }}
	stream := *api
	stream.HTTP = hcStream
	s := &serverAgent{r: r, spec: sp, k: r.k, log: r.log.With("server", sp.Name), api: api, stream: &stream, stopSelf: stopSelf,
		saveCh: make(chan chan error, 16), obs: map[string]*obsRec{}, dead: map[string]deadRec{}, warned: map[string]bool{},
		batchEnd: map[string]time.Time{}, wakePut: make(chan struct{}, 1), wakeFetch: make(chan struct{}, 1), wakeUnacked: make(chan struct{}, 1)}
	st, why := loadAgentState(r.dir, sp.Name, sp.Origin, sp.Account, sp.Machine)
	if why != "" {
		s.log.Info("fd agent: "+why, "reason", why)
	}
	s.st = st
	return s
}

func signal1(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

// run 은 서버 하나의 고루틴들을 띄우고 모두 끝나면 마지막 상태를 쓴다.
func (s *serverAgent) run(ctx context.Context) {
	dir, err := regFolder(s.r.root, s.spec.Name)
	if err != nil {
		s.stop("받는 곳 폴더를 못 쓴다: " + err.Error())
		<-ctx.Done()
		return
	}
	s.regDir = dir
	writerDone := make(chan struct{})
	go func() { defer close(writerDone); s.writer() }()
	s.mu.Lock()
	s.st.Live = agentLive{PID: os.Getpid(), At: s.stamp()}
	s.mu.Unlock()
	s.persist(false)
	var wg sync.WaitGroup
	for _, loop := range []func(context.Context){s.streamLoop, s.sessionsLoop, s.attemptsLoop, s.unackedLoop} {
		wg.Add(1)
		go func(f func(context.Context)) { defer wg.Done(); f(ctx) }(loop)
	}
	wg.Wait()
	s.mu.Lock()
	s.st.Live.Connected = false
	s.mu.Unlock()
	s.persist(true)
	close(s.saveCh)
	<-writerDone
}

func (s *serverAgent) stamp() string { return s.k.Wall().UTC().Format(model.StampLayout) }

// writer 는 상태 파일을 쓰는 하나뿐인 길이다. 요청마다 그때의 상태를 떠서 쓴다(늦게 뜬 것이 늘 뒤에 쓰인다).
func (s *serverAgent) writer() {
	for done := range s.saveCh {
		s.mu.Lock()
		snap := s.st
		snap.Rang = append([]rangRecord(nil), s.st.Rang...)
		snap.Unacked.Recent = append([]unackedNote(nil), s.st.Unacked.Recent...)
		snap.Live.At = s.stamp()
		s.mu.Unlock()
		err := saveAgentState(s.r.dir, s.spec.Name, snap)
		if err != nil {
			s.log.Warn("fd agent: 상태 파일을 못 썼다", "error", err.Error())
		}
		if done != nil {
			done <- err
		}
	}
}

// persist 는 상태 쓰기를 청한다. wait 면 쓰기가 끝날 때까지 기다린다(세대 · 기록은 쓰고 나서 다음 일을 한다).
func (s *serverAgent) persist(wait bool) error {
	if !wait {
		select {
		case s.saveCh <- nil:
		default: // 쓰기가 밀려 있으면 그 쓰기가 지금 상태를 뜬다
		}
		return nil
	}
	done := make(chan error, 1)
	s.saveCh <- done
	return <-done
}

// stop 은 이 서버를 멈춘다(자격증명 철회 · 알림 표면 403 등). 설정 · 토큰 파일이 바뀌면 supervise 가 다시 띄운다.
func (s *serverAgent) stop(why string) {
	s.mu.Lock()
	first := s.stopped == ""
	s.stopped = why
	s.st.Live.Stopped = why
	s.st.Live.Connected = false
	s.mu.Unlock()
	if first {
		s.log.Warn("fd agent: 이 서버를 멈춘다", "reason", why)
	}
	s.persist(false)
	s.stopSelf()
}

func (s *serverAgent) isStopped() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stopped != ""
}

// 다른 실행이 이 기기를 쥐고 있을 때(409 agent_conflict)의 경고다 - 차지에 성공하면 걷는다(putAccepted).
const (
	warnConflictKey = "conflict"
	warnConflict    = "다른 fd agent 가 이 기기를 쥐고 있다 - 기다린 뒤 다시 차지한다"
)

// warnOnce 는 같은 까닭의 경고를 로그에 한 번만 내고, status 가 읽는 경고 칸을 고친다.
func (s *serverAgent) warnOnce(key, msg string, args ...any) {
	s.mu.Lock()
	seen := s.warned[key]
	s.warned[key] = true
	changed := s.st.Live.Warn != msg
	s.st.Live.Warn = msg
	s.mu.Unlock()
	if !seen {
		s.log.Warn("fd agent: "+msg, args...)
	}
	if changed {
		s.persist(false) // status 가 경고를 읽는다
	}
}

// stopFor 는 응답 갈래가 서버를 멈추는 것이면 멈추고 참이다.
func (s *serverAgent) stopFor(verdict, code string) bool {
	switch verdict {
	case judge.AgentStop:
		s.stop("자격증명이 거절됐다(" + code + ") - fd login 을 다시 해라")
	case judge.AgentForbidden:
		s.stop("이 서버가 알림 표면을 거절했다(403 " + code + ") - 계정 기기 토큰(fd login)인지 본다")
	default:
		return false
	}
	return true
}

// ── 점유 · 범위 ──

// superseded 는 409 agent_superseded 뒤다: 손에 든 시도를 버리고 진행 중 쓰기를 취소한다. 다음 PUT 이 차지다(세션 목록 PUT 이
// 받았으면 그 자리에서 곧 다시 차지한다).
func (s *serverAgent) superseded() {
	s.mu.Lock()
	s.charged = false
	s.dropScopeLocked()
	s.mu.Unlock()
	s.log.Info("fd agent: 점유가 바뀌었다 - 다시 차지한다")
}

// recharge 는 세션 목록 밖(시도 회수 · 보고)에서 밀려났을 때다 - 곧 다시 차지하도록 세션 목록을 깨운다.
func (s *serverAgent) recharge() {
	s.superseded()
	signal1(s.wakePut)
}

func (s *serverAgent) dropScopeLocked() {
	if s.scope != nil {
		s.scope.cancel()
		s.scope = nil
	}
}

// currentScope 는 지금 시도 처리 범위다(없으면 nil).
func (s *serverAgent) currentScope() *connScope {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.scope == nil || s.scope.ctx.Err() != nil {
		return nil
	}
	return s.scope
}

// ── 세션 목록 PUT ──

func (s *serverAgent) sessionsLoop(ctx context.Context) {
	t := time.NewTicker(s.k.Tick)
	defer t.Stop()
	var last time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.wakePut:
		case <-t.C:
			sig := s.regSignature()
			s.mu.Lock()
			same := sig == s.regSig
			s.mu.Unlock()
			if same && time.Since(last) < s.k.Rescan {
				continue
			}
		}
		s.mu.Lock()
		ok := s.streamV >= model.DeviceStreamV && s.stopped == ""
		s.mu.Unlock()
		if !ok {
			continue
		}
		last = time.Now()
		s.scanAndPut(ctx)
	}
}

// regSignature 는 받는 곳 폴더 목록(이름 · 수정 시각)의 지문이다 - 바뀌면 틱에서 곧 훑는다.
func (s *serverAgent) regSignature() string {
	ents, err := os.ReadDir(s.regDir)
	if err != nil {
		return ""
	}
	var b strings.Builder
	for _, e := range ents {
		if !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		if fi, err := e.Info(); err == nil {
			fmt.Fprintf(&b, "%s|%d;", e.Name(), fi.ModTime().UnixNano())
		}
	}
	return b.String()
}

// scanAndPut 은 받는 곳을 훑어 세션 목록을 PUT 한다. 차지 · 409 를 이 안에서 처리한다(한 번에 많아야 세 번 보낸다).
func (s *serverAgent) scanAndPut(ctx context.Context) {
	sessions := s.scanSessions(ctx)
	for range 3 {
		s.mu.Lock()
		connID := s.connSeq
		req := s.chargeReq
		if req == nil || s.charged {
			s.seq++
			req = &model.DeviceSessionsPut{Agent: s.r.id, Run: s.r.run, Seq: s.seq, Sessions: sessions}
			if s.charged {
				req.Gen = s.gen
			} else {
				prev := s.st.Gen
				req.PrevGen = &prev
				s.chargeReq = req
			}
		}
		s.mu.Unlock()
		rep, err := s.call(ctx, http.MethodPut, "/api/v1/devices/self/sessions", req)
		if err != nil {
			// 응답을 잃었다 - 차지면 chargeReq 를 그대로 둔다(같은 요청 그대로 다시 보내 서버가 같은 세대로 재생한다). 다음 훑기(60초)까지
			// 기다리면 그동안 이 기기가 시도를 회수하지 못하므로, 첫 retry 뒤에 곧 다시 보낸다.
			s.log.Debug("fd agent: 세션 목록을 못 보냈다", "error", err.Error())
			time.AfterFunc(s.k.FirstRetry, func() { signal1(s.wakePut) })
			return
		}
		switch v := s.verdict(rep); v {
		case judge.AgentOK:
			var res model.DeviceSessionsResult
			if json.Unmarshal(rep.Body, &res) != nil {
				return
			}
			s.putAccepted(req, res, connID)
			return
		case judge.AgentConflict:
			s.mu.Lock()
			s.chargeReq = nil // 거절(쓰기 0) - 다음 차지는 새 본문이어도 된다
			s.mu.Unlock()
			var d model.AgentConflictDetail
			_ = json.Unmarshal(rep.Current, &d)
			wait := time.Duration(max(d.RetryAfterS, 1)) * time.Second
			s.warnOnce(warnConflictKey, warnConflict, "retry_after_s", d.RetryAfterS)
			if !sleepCtx(ctx, wait) {
				return
			}
		case judge.AgentRecharge:
			s.superseded() // 이 자리에서 곧 다시 차지한다(다음 차례)
		default:
			if !s.stopFor(v, rep.Code) {
				s.log.Warn("fd agent: 세션 목록이 거절됐다", "status", rep.Status, "code", clip(rep.Code, 40))
			}
			return
		}
	}
}

// putAccepted 는 200 PUT 이다(적용 · unchanged · stale 모두 유효). 차지면 세대를 상태 파일에 곧 쓰고(시도 처리 전), 이 연결 세대에 시도
// 처리 범위를 연 뒤 회수를 깨운다.
func (s *serverAgent) putAccepted(req *model.DeviceSessionsPut, res model.DeviceSessionsResult, connID int64) {
	s.mu.Lock()
	charge := req.Gen == 0
	if charge {
		s.gen, s.charged, s.chargeReq = res.Gen, true, nil
		s.st.Gen = res.Gen
		// 차지했으니 「다른 agent 가 쥐고 있다」는 더 참이 아니다 - status 경고 칸과 한 번만 내기 표지를 걷는다(다음 충돌은 다시 알린다).
		if s.warned[warnConflictKey] {
			delete(s.warned, warnConflictKey)
			if s.st.Live.Warn == warnConflict {
				s.st.Live.Warn = ""
			}
		}
	}
	s.mu.Unlock()
	if charge {
		if err := s.persist(true); err != nil {
			return
		}
		s.log.Info("fd agent: 차지했다", "gen", res.Gen)
	}
	if len(res.Unknown) > 0 {
		s.log.Debug("fd agent: 원장에 없는 세션", "count", len(res.Unknown))
	}
	s.mu.Lock()
	opened := false
	if s.conn != nil && s.conn.id == connID && s.conn.ctx.Err() == nil && s.scope == nil {
		ctx, cancel := context.WithCancel(s.conn.ctx)
		s.scope = &connScope{id: connID, ctx: ctx, cancel: cancel}
		opened = true
	}
	s.mu.Unlock()
	if opened {
		signal1(s.wakeFetch)
	}
}

// scanSessions 는 받는 곳을 훑어 이번 PUT 의 세션 목록을 짓는다: 소켓을 재어 실제 관측이면 관측 번호를 올리고, 못 잰 것 · 모름은 지난
// 실제 관측이 CacheFresh 안이면 그 번호 그대로(캐시), 아니면 뺀다. 64 넘으면 written_at 최근 64 만 싣는다.
func (s *serverAgent) scanSessions(ctx context.Context) []model.DeviceSessionObs {
	sig := s.regSignature()
	regs, bad, err := listRegs(s.regDir)
	if err != nil {
		s.log.Warn("fd agent: 받는 곳 폴더를 못 읽었다", "error", err.Error())
	}
	if len(bad) > 0 {
		s.warnOnce("bad_reg", "읽지 못한 받는 곳 파일이 있다(심볼릭 · 권한 · 꼴) - 건너뛴다", "count", len(bad))
	}
	now := s.k.Mono()
	wall := s.k.Wall()
	var live []sessionReg
	var targets []probeTarget
	for _, r := range regs {
		if r.ended() {
			if at, err := time.Parse(model.StampLayout, r.WrittenAt); err == nil && wall.Sub(at) >= s.k.DeadClean {
				_, _ = regRemoveIf(s.regDir, r.CC, r.fingerprint())
			}
			continue
		}
		if r.FdSession == "" || r.Socket == "" {
			continue
		}
		live = append(live, r)
		targets = append(targets, probeTarget{Socket: r.Socket, SockID: r.SockID})
	}
	results := probeSockets(ctx, s.k.Dial, targets, s.k.ProbeBudget)
	type pick struct {
		reg sessionReg
		obs int64
	}
	picked := map[string]pick{}
	s.mu.Lock()
	for i, r := range live {
		o := s.obs[r.FdSession]
		switch results[i] {
		case probeAlive:
			delete(s.dead, r.CC)
			if o == nil {
				o = &obsRec{}
				s.obs[r.FdSession] = o
			}
			o.n++
			o.last = now
		case probeDead:
			fp := r.fingerprint()
			d, ok := s.dead[r.CC]
			if !ok || d.fp != fp {
				d = deadRec{fp: fp, since: now}
				s.dead[r.CC] = d
			}
			if now.Sub(d.since) >= s.k.DeadClean {
				s.mu.Unlock()
				_, _ = regRemoveIf(s.regDir, r.CC, fp)
				s.mu.Lock()
				delete(s.dead, r.CC)
			}
			continue
		default:
			if o == nil || now.Sub(o.last) > s.k.CacheFresh {
				continue
			}
		}
		if p, ok := picked[r.FdSession]; !ok || r.WrittenAt > p.reg.WrittenAt {
			picked[r.FdSession] = pick{reg: r, obs: o.n}
		}
	}
	s.mu.Unlock()
	all := make([]pick, 0, len(picked))
	for _, p := range picked {
		all = append(all, p)
	}
	sort.Slice(all, func(i, j int) bool {
		if all[i].reg.WrittenAt != all[j].reg.WrittenAt {
			return all[i].reg.WrittenAt > all[j].reg.WrittenAt
		}
		return all[i].reg.FdSession < all[j].reg.FdSession
	})
	excluded := 0
	if len(all) > model.DeviceSessionsMax {
		excluded = len(all) - model.DeviceSessionsMax
		all = all[:model.DeviceSessionsMax]
		s.warnOnce("cap", fmt.Sprintf("살아 있는 세션이 %d 개를 넘어 최근 %d 개만 싣는다", model.DeviceSessionsMax, model.DeviceSessionsMax), "excluded", excluded)
	}
	out := make([]model.DeviceSessionObs, 0, len(all))
	for _, p := range all {
		o := model.DeviceSessionObs{ID: p.reg.FdSession, Reg: regFingerprint(s.r.salt, p.reg.CC, *p.reg.SockID), Obs: p.obs}
		if p.reg.LaunchObserved {
			o.LaunchRel = model.OptString{Set: true, Null: p.reg.LaunchRel == nil}
			if p.reg.LaunchRel != nil {
				o.LaunchRel.V = *p.reg.LaunchRel
			}
			o.Attended = model.OptBool{Set: true, Null: p.reg.Attended == nil}
			if p.reg.Attended != nil {
				o.Attended.V = *p.reg.Attended
			}
		}
		out = append(out, o)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	s.mu.Lock()
	s.regSig = sig
	s.st.Live.Sessions, s.st.Live.Excluded = len(out), excluded
	s.mu.Unlock()
	s.persist(false)
	return out
}

// ── 기기 API 호출 ──

// agentReply 는 상태를 받은 응답 하나다(본문은 읽은 것 - 가렸다).
type agentReply struct {
	Status     int
	Body       []byte
	Kind, Code string
	Current    json.RawMessage
	RetryAfter time.Duration
	HasRA      bool
}

const agentReplyMax = 4 << 20

// call 은 기기 API 요청 하나다. 상태를 못 받았으면 오류다(전송 거절 · 미도달 · 결과 모름 · 성공 본문 읽기 실패).
//
// ★ 쓰기(본문이 있는 PUT · POST)는 Idempotency-Key 를 싣는다 - 서버의 모든 쓰기 규칙이다. 키는 (agent, 경로, 본문)에서 짓는다: 응답을
// 못 받은 재시도는 같은 요청 그대로라(같은 run · seq · 본문의 차지 재생, 같은 보고 묶음) 같은 키로 서버가 재인가 뒤 재생하고, 다음 번호 ·
// 다른 묶음은 본문이 달라 새 키다. 본문에 agent id 가 들어 있어 다른 기기 · 상태 폴더와 키가 겹치지 않는다.
func (s *serverAgent) call(ctx context.Context, method, path string, body any) (agentReply, error) {
	idem := ""
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return agentReply{}, fmt.Errorf("요청 직렬화 실패: %w", err)
		}
		idem = IdempotencyKey(agentKeySession, append([]byte(method+" "+path+"\n"), raw...))
		body = json.RawMessage(raw)
	}
	resp, err := s.api.open(ctx, method, path, body, idem, nil)
	if err != nil {
		return agentReply{}, err
	}
	defer resp.Body.Close()
	return readReply(resp)
}

// agentKeySession 은 agent 쓰기의 멱등 키 머리다(세션이 없는 상주 프로세스 - 키의 고유성은 본문의 agent id 가 진다).
const agentKeySession = "fd-agent"

func readReply(resp *http.Response) (agentReply, error) {
	raw, rerr := io.ReadAll(io.LimitReader(resp.Body, agentReplyMax))
	if rerr != nil && resp.StatusCode < 400 {
		return agentReply{}, fmt.Errorf("%w: 응답 본문 읽기 실패: %v", ErrOutcomeUnknown, rerr)
	}
	rep := agentReply{Status: resp.StatusCode, Body: raw}
	rep.Kind, rep.Code = judge.AgentBodyKind(resp.StatusCode, resp.Header.Get("Content-Type"), raw)
	if rep.Kind == judge.BodyFdError {
		var e struct {
			Error struct {
				Current json.RawMessage `json:"current"`
			} `json:"error"`
		}
		if json.Unmarshal(raw, &e) == nil {
			rep.Current = e.Error.Current
		}
	}
	rep.RetryAfter, rep.HasRA = parseRetryAfter(resp.Header.Get("Retry-After"))
	return rep, nil
}

// parseRetryAfter 는 Retry-After 의 초(정수)다. 날짜 꼴 · 음수 · 해석 실패는 없음이다.
func parseRetryAfter(v string) (time.Duration, bool) {
	n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
	if err != nil || n < 0 {
		return 0, false
	}
	return time.Duration(n) * time.Second, true
}

// verdict 는 기기 API 응답의 갈래다(스트림 밖 - 404 의 옛 서버 판별은 스트림만 한다).
func (s *serverAgent) verdict(rep agentReply) string {
	return judge.AgentVerdict(rep.Status, rep.Code, rep.Kind, rep.HasRA, judge.AgentHealthz{})
}

// ── 시도 처리 ──

// heldAttempt 는 회수한 시도 하나와 그 로컬 기한(요청 시작 단조 시각 + expires_in − RingMargin)이다. 잠자기 · 시계 뜀은 단조 기한이
// 못 잡는다 - 그때는 스트림이 연결 세대를 끝내 시도 처리 범위가 취소되므로 손에 든 시도가 함께 버려진다.
type heldAttempt struct {
	model.DeviceAttempt
	deadline time.Time // 벽 기준이 아니라 time.Now() 단조 값
}

func (s *serverAgent) attemptsLoop(ctx context.Context) {
	t := time.NewTicker(s.k.Reconcile)
	defer t.Stop()
	gap := time.NewTimer(time.Hour) // 묶음 간격으로 미룬 세션의 다음 회수
	gap.Stop()
	defer gap.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.wakeFetch:
		case <-t.C:
		case <-gap.C:
		}
		gap.Stop()
		if scope := s.currentScope(); scope != nil {
			if d := s.processAttempts(scope); d > 0 {
				gap.Reset(d)
			}
		}
		s.reportPending(ctx)
	}
}

// processAttempts 는 시도를 끝까지 회수해(after = 0 부터 more = false 까지) 울릴 것 · 기록 값을 다시 보고할 것으로 가르고 울린다.
// 세션마다 이번 회수에서는 한 묶음만 쓴다. 앞 묶음에서 BatchGap 이 안 지난 세션과 접기의 남은 몫은 울리지 않고 두며(기록이 없어 서버에
// 임대로 남은 채 다음 회수에 다시 읽힌다) 그 가장 이른 때까지의 대기를 돌려준다(없으면 0). 한 세션의 간격이 다른 세션 울림과 회수를
// 막지 않는다.
func (s *serverAgent) processAttempts(scope *connScope) time.Duration {
	held, ok := s.fetchAttempts(scope.ctx)
	if !ok || len(held) == 0 {
		return 0
	}
	var toRing []heldAttempt
	s.mu.Lock()
	for _, h := range held {
		i := s.recordIndexLocked(h.ID)
		switch {
		case i < 0 || !s.st.Rang[i].sameKey(h.DeviceAttempt):
			toRing = append(toRing, h) // 기록 없음 · 논리 키 다름(덤프 복원 - 중복 허용, 유실 없음) → 울린다
		case s.st.Rang[i].Gen == h.Gen && s.st.Rang[i].Lease == h.Lease:
			s.st.Rang[i].Reported = reportedNo // 같은 임대의 재생 - 안 울리고 기록 값을 다시 보고한다
		case s.st.Rang[i].Outcome == ringDelivered || s.st.Rang[i].Outcome == ringUnknown:
			s.st.Rang[i].Gen, s.st.Rang[i].Lease, s.st.Rang[i].Reported = h.Gen, h.Lease, reportedNo // 새 임대 - 그 값을 새 임대로 보고
		default:
			toRing = append(toRing, h) // failed 의 새 임대 - 새 관측 뒤라 다시 울린다
		}
	}
	s.mu.Unlock()
	if err := s.persist(true); err != nil {
		return 0
	}
	if len(toRing) == 0 || s.capReached(1) {
		return 0
	}
	bySession := map[string][]heldAttempt{}
	var order []string
	for _, h := range toRing {
		if _, ok := bySession[h.Session]; !ok {
			order = append(order, h.Session)
		}
		bySession[h.Session] = append(bySession[h.Session], h)
	}
	sort.Strings(order)
	failed := false
	var next time.Duration
	later := func(d time.Duration) {
		if d > 0 && (next == 0 || d < next) {
			next = d
		}
	}
	s.pruneBatchEnd()
	for _, sess := range order {
		if scope.ctx.Err() != nil {
			return 0
		}
		if wait := s.batchWait(sess); wait > 0 {
			later(wait)
			continue
		}
		f, carry := s.ringSession(scope.ctx, bySession[sess])
		failed = failed || f
		if carry {
			later(max(s.batchWait(sess), time.Millisecond))
		}
	}
	if failed {
		signal1(s.wakePut) // 곧 다시 훑고 PUT - 서버가 다음 칸을 고른다
	}
	return next
}

// fetchAttempts 는 미완료 시도 목록을 끝까지 읽는다. 쪽마다 요청 시작 시각으로 로컬 기한을 잰다.
func (s *serverAgent) fetchAttempts(ctx context.Context) ([]heldAttempt, bool) {
	s.mu.Lock()
	gen, charged := s.gen, s.charged
	s.mu.Unlock()
	if !charged {
		return nil, false
	}
	var out []heldAttempt
	var after int64
	for {
		start := time.Now()
		q := url.Values{"agent": {s.r.id}, "gen": {strconv.FormatInt(gen, 10)}, "after": {strconv.FormatInt(after, 10)},
			"limit": {strconv.Itoa(model.AttemptsPageMax)}}
		rep, err := s.call(ctx, http.MethodGet, "/api/v1/devices/self/attempts?"+q.Encode(), nil)
		if err != nil {
			return nil, false
		}
		if rep.Status != http.StatusOK {
			if v := s.verdict(rep); v == judge.AgentRecharge {
				s.recharge()
			} else if !s.stopFor(v, rep.Code) {
				s.log.Warn("fd agent: 시도 목록을 못 읽었다", "status", rep.Status, "code", clip(rep.Code, 40))
			}
			return nil, false
		}
		var page model.DeviceAttemptsPage
		if json.Unmarshal(rep.Body, &page) != nil {
			return nil, false
		}
		for _, a := range page.Attempts {
			out = append(out, heldAttempt{DeviceAttempt: a, deadline: start.Add(time.Duration(a.ExpiresInMS)*time.Millisecond - s.k.RingMargin)})
			after = max(after, a.ID)
		}
		if !page.More || len(page.Attempts) == 0 {
			return out, true
		}
	}
}

// liveHeld 는 로컬 기한 안의 것만이다(지난 것은 버린다 - 서버에 남아 있으면 다시 읽힌다).
func (s *serverAgent) liveHeld(hs []heldAttempt) []heldAttempt {
	now := time.Now()
	var out []heldAttempt
	for _, h := range hs {
		if now.Before(h.deadline) {
			out = append(out, h)
		}
	}
	return out
}

// ringSession 은 세션 하나의 울릴 시도 중 한 묶음을 울린다: 등록 찾기 → 묶음 접기 → 줄마다 울리고 기록. failed 는 한 줄이라도 failed
// 인지, carry 는 접기가 다음 묶음으로 넘긴 몫이 있는지다(그 몫은 기록 없이 두어 BatchGap 뒤 회수에서 다시 접는다).
func (s *serverAgent) ringSession(ctx context.Context, held []heldAttempt) (failed, carry bool) {
	held = s.liveHeld(held)
	if len(held) == 0 {
		return false, false
	}
	reg, why := s.findReg(held[0].Session, held[0].CC)
	if why != "" {
		for _, h := range held {
			s.record(h, ringFailed, why)
		}
		_ = s.persist(true)
		return true, false
	}
	byID := map[int64]heldAttempt{}
	as := make([]model.DeviceAttempt, len(held))
	for i, h := range held {
		byID[h.ID] = h
		as[i] = h.DeviceAttempt
	}
	session := held[0].Session
	fold := judge.FoldBatch(as)
	for i, line := range fold.Lines {
		if i > 0 && !sleepCtx(ctx, s.k.LineGap) {
			return false, false
		}
		if s.capReached(len(line.Attempts)) {
			return false, false
		}
		deadline := byID[line.Attempts[0].ID].deadline
		for _, a := range line.Attempts {
			if d := byID[a.ID].deadline; d.Before(deadline) {
				deadline = d
			}
		}
		wire, err := judge.DoorbellWire(reg.CC, reg.Mode, line.Head)
		if err != nil {
			return false, false
		}
		res, why := ringLine(ctx, s.k.Dial, reg.Socket, wire, deadline)
		if res == ringUntried {
			return false, false // 한 바이트도 안 썼다 - 보고하지 않는다(서버가 기한 · 철회로 다시 고른다)
		}
		if res != ringFailed {
			s.batchEnd[session] = time.Now() // 바이트가 나갔다 - 다음 묶음은 여기서 BatchGap 뒤
		}
		for _, a := range line.Attempts {
			s.record(byID[a.ID], res, why)
		}
		if err := s.persist(true); err != nil {
			return false, false
		}
		if res == ringFailed {
			return true, false // 남은 줄은 안 쓰고 보고도 안 한다
		}
	}
	return false, len(fold.Carry) > 0
}

// batchWait 는 같은 세션의 앞 묶음이 끝난 때부터 BatchGap 이 지날 때까지 남은 대기다(없거나 지났으면 0) - 접기의 남은 몫이든 다음
// 회수분이든 같은 규칙이다. 기다리지 않는다.
func (s *serverAgent) batchWait(session string) time.Duration {
	end, ok := s.batchEnd[session]
	if !ok {
		return 0
	}
	return max(end.Add(s.k.BatchGap).Sub(time.Now()), 0)
}

// pruneBatchEnd 는 BatchGap 이 지난 세션 기록을 지운다(사라진 세션의 기록이 쌓이지 않게).
func (s *serverAgent) pruneBatchEnd() {
	now := time.Now()
	for k, end := range s.batchEnd {
		if now.Sub(end) >= s.k.BatchGap {
			delete(s.batchEnd, k)
		}
	}
}

// findReg 는 시도의 세션 · cc 로 받는 곳 등록을 찾는다. 없으면 not_local, cc 가 다르면 cc_mismatch, 그 경로의 소켓 객체가 등록과
// 다르면 stale_registration 이다.
func (s *serverAgent) findReg(session, cc string) (sessionReg, string) {
	regs, _, err := listRegs(s.regDir)
	if err != nil {
		return sessionReg{}, model.WhyNotLocal
	}
	var found *sessionReg
	for i := range regs {
		r := regs[i]
		if r.ended() || r.FdSession != session {
			continue
		}
		if found == nil || (r.CC == cc && found.CC != cc) || (r.CC == cc) == (found.CC == cc) && r.WrittenAt > found.WrittenAt {
			found = &r
		}
	}
	switch {
	case found == nil:
		return sessionReg{}, model.WhyNotLocal
	case found.CC != cc:
		return sessionReg{}, model.WhyCCMismatch
	}
	if id, ok := sockIDAt(found.Socket); !ok || found.SockID == nil || id != *found.SockID {
		return sessionReg{}, model.WhyStaleRegistration
	}
	return *found, ""
}

// record 는 울린 결과를 기록한다(같은 시도 id 의 옛 기록은 갈음). 끝난 기록은 감사용으로 최근 AuditKeep 개만 남긴다.
func (s *serverAgent) record(h heldAttempt, outcome, why string) {
	rec := rangRecord{Attempt: h.ID, CreatedAt: h.CreatedAt, Notification: h.Notification, Round: h.Round, Session: h.Session,
		Gen: h.Gen, Lease: h.Lease, Outcome: outcome, Why: why, RangAt: s.stamp(), Reported: reportedNo}
	s.mu.Lock()
	defer s.mu.Unlock()
	if i := s.recordIndexLocked(h.ID); i >= 0 {
		s.st.Rang = append(s.st.Rang[:i], s.st.Rang[i+1:]...)
	}
	s.st.Rang = append(s.st.Rang, rec)
	s.trimLocked()
}

func (s *serverAgent) recordIndexLocked(id int64) int {
	for i := range s.st.Rang {
		if s.st.Rang[i].Attempt == id {
			return i
		}
	}
	return -1
}

// capReached 는 줄 하나(n 건)를 더 울리면 미보고 기록이 발송 용량을 넘는가다. 넘으면 새 울림을 멈추고 보고부터 한다(status 경고).
func (s *serverAgent) capReached(n int) bool {
	s.mu.Lock()
	unreported := s.unreportedLocked()
	s.mu.Unlock()
	if unreported+n <= s.k.UnreportedCap {
		return false
	}
	s.warnOnce("cap_unreported", fmt.Sprintf("미보고 기록이 %d 건이라 새 울림을 멈추고 보고부터 한다", unreported))
	return true
}

func (s *serverAgent) unreportedLocked() int {
	n := 0
	for _, r := range s.st.Rang {
		if r.Reported == reportedNo {
			n++
		}
	}
	return n
}

// trimLocked 는 끝난 기록(yes · gone · conflict · forbidden)을 오래된 것부터 지워 AuditKeep 개만 남긴다. 미보고는 지우지 않는다.
func (s *serverAgent) trimLocked() {
	done := len(s.st.Rang) - s.unreportedLocked()
	if done <= s.k.AuditKeep {
		return
	}
	drop := done - s.k.AuditKeep
	out := s.st.Rang[:0]
	for _, r := range s.st.Rang {
		if drop > 0 && r.Reported != reportedNo {
			drop--
			continue
		}
		out = append(out, r)
	}
	s.st.Rang = out
}

// ── 보고 ──

// reportPending 은 미보고 기록을 알림마다 16 개씩 보고한다. 일시 실패 뒤에는 백오프 동안 쉰다.
func (s *serverAgent) reportPending(ctx context.Context) {
	s.mu.Lock()
	if !s.charged || time.Now().Before(s.reportWait) {
		s.mu.Unlock()
		return
	}
	byNote := map[int64][]rangRecord{}
	var notes []int64
	for _, r := range s.st.Rang {
		if r.Reported != reportedNo {
			continue
		}
		if _, ok := byNote[r.Notification]; !ok {
			notes = append(notes, r.Notification)
		}
		byNote[r.Notification] = append(byNote[r.Notification], r)
	}
	s.mu.Unlock()
	sort.Slice(notes, func(i, j int) bool { return notes[i] < notes[j] })
	for _, n := range notes {
		recs := byNote[n]
		for len(recs) > 0 {
			k := min(len(recs), model.AttemptReportMax)
			if !s.report(ctx, n, recs[:k]) {
				return
			}
			recs = recs[k:]
		}
	}
}

// report 는 알림 하나의 시도 결과 묶음을 보고한다. 거짓이면 이번 보고 차례를 멈춘다(일시 실패 · 밀려남 · 멈춤).
func (s *serverAgent) report(ctx context.Context, note int64, recs []rangRecord) bool {
	s.mu.Lock()
	gen := s.gen
	s.mu.Unlock()
	items := make([]model.AttemptReportItem, len(recs))
	for i, r := range recs {
		items[i] = model.AttemptReportItem{ID: r.Attempt, Gen: r.Gen, Lease: r.Lease, Outcome: r.Outcome, Why: r.Why}
	}
	path := "/api/v1/notifications/" + strconv.FormatInt(note, 10) + "/delivered"
	rep, err := s.call(ctx, http.MethodPost, path, model.AttemptReport{Agent: s.r.id, Gen: gen, Attempts: items})
	if err != nil {
		s.reportBackoff()
		return false
	}
	v := s.verdict(rep)
	switch {
	case v == judge.AgentOK:
		var res model.AttemptReportResults
		if json.Unmarshal(rep.Body, &res) != nil {
			s.reportBackoff()
			return false
		}
		ok := map[int64]bool{}
		for _, r := range res.Results {
			if r.Result == model.ReportSettled || r.Result == model.ReportUnchanged || r.Result == model.ReportStale {
				ok[r.ID] = true
			}
		}
		s.markReported(recs, func(r rangRecord) string {
			if ok[r.Attempt] {
				return reportedYes
			}
			return ""
		})
		return true
	case rep.Code == model.CodeAttemptForbidden || rep.Code == model.CodeAttemptSettled:
		var d model.AttemptsDetail
		_ = json.Unmarshal(rep.Current, &d)
		named := map[int64]bool{}
		for _, id := range d.Attempts {
			named[id] = true
		}
		end := map[string]string{model.CodeAttemptForbidden: reportedForbidden, model.CodeAttemptSettled: reportedConflict}[rep.Code]
		var rest []rangRecord
		for _, r := range recs {
			if !named[r.Attempt] {
				rest = append(rest, r)
			}
		}
		s.markReported(recs, func(r rangRecord) string {
			if named[r.Attempt] {
				return end
			}
			return ""
		})
		if len(rest) == len(recs) || len(rest) == 0 {
			return len(rest) == 0 // 본문이 아무것도 안 지목하면 같은 묶음을 되풀이하지 않는다
		}
		return s.report(ctx, note, rest)
	case v == judge.AgentRecharge:
		s.recharge()
		return false
	case rep.Status == http.StatusNotFound && rep.Kind == judge.BodyFdError && rep.Code == "not_found":
		if len(recs) > 1 {
			for _, r := range recs {
				if !s.report(ctx, note, []rangRecord{r}) {
					return false
				}
			}
			return true
		}
		return s.confirmGone(ctx, recs[0])
	}
	if !s.stopFor(v, rep.Code) {
		s.log.Warn("fd agent: 보고가 거절됐다", "status", rep.Status, "code", clip(rep.Code, 40))
		s.reportBackoff()
	}
	return false
}

// confirmGone 은 하나짜리 404 를 같은 토큰의 알림 조회로 확인한다. 제품 404 not_found(알림이 사라짐) · 200(알림은 있고 그 시도는 내 것이
// 아님)이면 영구 소멸(gone), 그 밖(401 · 403 · 5xx · 끊김 · 제품 꼴 아닌 404)은 일시 실패로 두고 백오프한다.
func (s *serverAgent) confirmGone(ctx context.Context, r rangRecord) bool {
	rep, err := s.call(ctx, http.MethodGet, "/api/v1/notifications/"+strconv.FormatInt(r.Notification, 10), nil)
	gone := err == nil && (rep.Status == http.StatusOK ||
		rep.Status == http.StatusNotFound && rep.Kind == judge.BodyFdError && rep.Code == "not_found")
	if !gone {
		s.reportBackoff()
		return false
	}
	stamp := s.stamp()
	s.mu.Lock()
	if i := s.recordIndexLocked(r.Attempt); i >= 0 && s.st.Rang[i].Reported == reportedNo {
		s.st.Rang[i].Reported, s.st.Rang[i].GoneAt = reportedGone, stamp
	}
	s.trimLocked()
	s.mu.Unlock()
	s.persist(false)
	return true
}

func (s *serverAgent) reportBackoff() {
	s.mu.Lock()
	s.reportWait = time.Now().Add(s.k.Backoff(judge.BackoffIn{Retry: s.k.FirstRetry, Fails: 1}))
	s.mu.Unlock()
}

// markReported 는 recs 가운데 to 가 빈 글이 아닌 것의 보고 상태를 바꾼다(같은 임대의 기록만 - 그 사이 다시 울려 바뀐 기록은 안 건드린다).
func (s *serverAgent) markReported(recs []rangRecord, to func(rangRecord) string) {
	s.mu.Lock()
	for _, r := range recs {
		v := to(r)
		if v == "" {
			continue
		}
		if i := s.recordIndexLocked(r.Attempt); i >= 0 && s.st.Rang[i].Gen == r.Gen && s.st.Rang[i].Lease == r.Lease &&
			s.st.Rang[i].RangAt == r.RangAt {
			s.st.Rang[i].Reported = v
		}
	}
	s.trimLocked()
	s.mu.Unlock()
	s.persist(false)
}

// ── 미확인 맞추기 ──

func (s *serverAgent) unackedLoop(ctx context.Context) {
	for {
		t := time.NewTimer(s.k.Reconcile)
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-s.wakeUnacked:
		case <-t.C:
		}
		t.Stop()
		s.reconcileUnacked(ctx)
	}
}

// unackedRecent 는 상태 파일에 남기는 미확인 알림 수다.
const unackedRecent = 50

// reconcileUnacked 는 미확인 목록을 next 가 빌 때까지(more = false) 읽어 수와 최근 50 개를 상태 파일에 남긴다. 울리지 않는다.
func (s *serverAgent) reconcileUnacked(ctx context.Context) {
	var notes []unackedNote
	count := -1
	before := int64(0)
	for page := 0; page < 1000; page++ {
		q := url.Values{"state": {"unacked"}, "limit": {"200"}}
		if before > 0 {
			q.Set("before", strconv.FormatInt(before, 10))
		}
		rep, err := s.call(ctx, http.MethodGet, "/api/v1/notifications?"+q.Encode(), nil)
		if err != nil {
			return
		}
		if rep.Status != http.StatusOK {
			if v := s.verdict(rep); !s.stopFor(v, rep.Code) {
				s.log.Debug("fd agent: 미확인 목록을 못 읽었다", "status", rep.Status)
			}
			return
		}
		var list struct {
			Notifications []struct {
				ID       int64           `json:"id"`
				Kind     string          `json:"kind"`
				RingBy   string          `json:"ring_by"`
				Delivery *model.Delivery `json:"delivery"`
			} `json:"notifications"`
			Unacked int   `json:"unacked"`
			More    bool  `json:"more"`
			Next    int64 `json:"next"`
		}
		if json.Unmarshal(rep.Body, &list) != nil {
			return
		}
		if count < 0 {
			count = list.Unacked
		}
		for _, n := range list.Notifications {
			if len(notes) < unackedRecent {
				notes = append(notes, unackedNote{ID: n.ID, Kind: n.Kind, RingBy: n.RingBy, Delivery: n.Delivery})
			}
		}
		if !list.More || list.Next <= 0 {
			break
		}
		before = list.Next
	}
	s.mu.Lock()
	s.st.Unacked = agentUnacked{Count: max(count, len(notes)), Recent: notes, At: s.stamp()}
	s.mu.Unlock()
	s.persist(false)
}

// sleepCtx 는 d 만큼 쉰다. ctx 가 먼저 끝나면 거짓이다.
func sleepCtx(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// ── fd agent status ──

// agentStatus 는 `fd agent status` 다. 잠금이 잡히면 꺼짐(종료 1), 아니면 서버마다 한 줄.
func agentStatus(root string, out io.Writer) int {
	if agentOff(root) {
		fmt.Fprintln(out, agentOffLine)
		return 1
	}
	fmt.Fprintln(out, "fd agent 켜짐")
	dir := filepath.Join(root, agentDirName)
	for _, name := range agentStateFiles(dir) {
		b, err := readPrivateFile(agentStatePath(dir, name), agentFileMax)
		if err != nil {
			fmt.Fprintf(out, "  서버 %s: 상태 파일을 못 읽었다(%s)\n", name, clip(err.Error(), 120))
			continue
		}
		var st agentState
		if json.Unmarshal(b, &st) != nil {
			fmt.Fprintf(out, "  서버 %s: 상태 파일을 해석하지 못했다\n", name)
			continue
		}
		fmt.Fprintln(out, "  "+agentStatusLine(name, st))
	}
	return 0
}

// agentStatusLine 은 서버 하나의 상태 한 줄이다. 순수 함수다.
func agentStatusLine(name string, st agentState) string {
	unrep, gone := 0, 0
	for _, r := range st.Rang {
		switch r.Reported {
		case reportedNo:
			unrep++
		case reportedGone:
			gone++
		}
	}
	conn := "연결 안 됨"
	switch {
	case st.Live.Stopped != "":
		conn = "멈춤(" + st.Live.Stopped + ")"
	case st.Live.Connected:
		conn = "연결됨(붙은 때 " + st.Live.Since + ")"
	}
	sessions := fmt.Sprintf("세션 %d", st.Live.Sessions)
	if st.Live.Excluded > 0 {
		sessions += fmt.Sprintf("(64 넘어 뺀 %d)", st.Live.Excluded)
	}
	line := fmt.Sprintf("서버 %s: %s · gen %d · 미보고 %d · 영구 소멸 %d · 미확인 %d · %s", name, conn, st.Gen, unrep, gone, st.Unacked.Count, sessions)
	if st.Live.Warn != "" {
		line += " · 경고: " + st.Live.Warn
	}
	return line
}
