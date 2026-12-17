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
	"sync/atomic"
	"syscall"
	"time"

	"github.com/kweiza/flightdeck/internal/buildinfo"
	"github.com/kweiza/flightdeck/internal/filelock"
	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/observe"
	"github.com/kweiza/flightdeck/internal/window"
)

// fd agent - 원장 초인종을 이 기기의 받는 세션 소켓에 울리는 상주 프로세스다(`fd agent run` 앞에서 돌기 · `fd agent status`).
//
// 서버 항목마다(계정 기기 토큰 fdd_ 만) 독립으로 돈다 - 한 서버의 실패가 다른 서버를 안 막는다. 서버 하나에 고루틴은 스트림 · 세션 목록 ·
// 시도 처리 · 미확인 맞추기 · 끝난 창 보고 · 상태 쓰기(하나)다.
//
//   - 세션 목록(PUT /api/v1/devices/self/sessions): 받는 곳 파일을 훑어 소켓을 쓰지 않는 connect 로 재고, 살아 있는 세션과 관측 번호를
//     싣는다(생존 · 관측 · 점유). 차지(gen 0)는 그 서버에 대한 이 실행의 첫 PUT 과 409 agent_superseded 뒤에만이다.
//   - 시도 처리(GET /api/v1/devices/self/attempts → 울리기 → POST /api/v1/notifications/{id}/delivered): 이 연결 세대에 유효한 PUT 이
//     있을 때만 회수한다. 울린 뒤 기록하고, 기록한 뒤 보고한다(울리고 기록 전에 죽으면 다시 운다 - 최소 한 번).
//   - 미확인 맞추기(GET /api/v1/notifications?state=unacked): 모든 ready · resync 곧, 그 밖은 5분마다 - 세션 목록 · 시도와 무관하게 돈다.
//   - 스트림(GET /api/v1/stream, agent_stream.go)은 힌트다: 정본은 미완료 시도 목록과 미확인 목록이다.
//   - 끝난 창 보고(POST /api/v1/conversations/ended, agent_conv_end.go): 하네스 프로세스가 사라진 이 기기의 창마다 그 서버가 발급한 증표로
//     마지막 방문의 끝(process_gone)을 한 번 알리고, 받으면 그 창의 파일을 지운다 - 1분마다, 세션 목록 · 시도와 무관하게 돈다.
//
// ★ 다시 띄우기는 사용자 서비스(`fd agent install` - agent_service*.go)다: 서비스 모드(`--service`)는 실행 파일이 바뀌거나 새 판 후보가
//   검증을 지나면 75 로 끝나고, 관리자(launchd · systemd)가 진입 스크립트(launch)로 검증된 판을 다시 띄운다. 손 `fd agent run` 은 실행
//   파일이 바뀌면 0 으로 끝난다(다시 띄우기는 손).

const agentHelp = "fd agent run · status · install [--label L] [--pin] [--dev] [--print] · uninstall · selfcheck"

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
	Collect       time.Duration // 한가한 세션이 첫 울릴 시도를 든 뒤 더 모으는 창(1.5초, 0 이하면 창 없음)
	ProbeBudget   time.Duration // 한 훑기의 소켓 재기 예산(3초)
	CacheFresh    time.Duration // 못 잰 세션을 지난 관측 그대로 싣는 창(60초)
	DeadClean     time.Duration // 확정 죽음 · 끝 표지를 지우기까지(1시간)
	SelfWatch     time.Duration // 실행 파일 바뀜 · 서비스 모드의 새 판 후보를 재는 주기(30초)
	LockRetry     time.Duration // 서비스 모드가 남이 쥔 agent 잠금을 다시 재는 주기(5초)
	ConvEndEvery  time.Duration // 끝난 창 훑기 · 끝 보고 주기(60초 - agent_conv_end.go)
	ConvEndGrace  time.Duration // 끝난 창을 처음 본 뒤 보고까지 기다리는 몫(30초 - 그 창의 종료 훅이 증표 파일을 다 읽게)
	ConvEndTries  int           // 결과 모름인 끝 보고를 한 창에 보내는 상한(6번 - 간격은 주기의 곱절, convEndRetryAfter)
	UnreportedCap int           // 미보고 기록의 발송 용량(1,000) - 차면 새 울림을 멈추고 보고부터
	AuditKeep     int           // 끝난 기록을 감사용으로 남기는 수(1,000)
	NoByte        func(pingS int64) time.Duration
	Backoff       func(judge.BackoffIn) time.Duration
	Wall          func() time.Time // 벽시계(단조 값 없음)
	Mono          func() time.Time // 단조 시계
	Dial          ringDialer
	// Rearm 은 시도 루프가 다음 깨움(미룬 세션의 회수 · 미룬 보고)의 타이머를 d 뒤로 다시 거는 자리다(nil 이면 t.Reset(d)). 거는 것
	// 자체가 이것이라, 시험이 감싸 건 대기를 노브 값과 맞대면 「곧」을 걸린 시간 없이 잰다.
	Rearm func(t *time.Timer, d time.Duration)
	// Verify 는 서비스 모드의 새 판 후보 검증이다(nil 이면 그 판의 `bin/fd agent selfcheck` 자식 - runRootSelfcheck).
	Verify func(ctx context.Context, root string) (string, error)

	// 관측 루프(agent_observe.go).
	ObsPlatform bool          // 이 플랫폼에서 관측 루프를 띄우는가(기본 obsAutoPlatform - linux · darwin)
	ObsTick     time.Duration // 관측 루프의 틱 · 깨움 폴더 보기(1초)
	ObsRetarget time.Duration // 대상 목록 다시 짓기 주기(30초 - 단조)
	ObsLive     time.Duration // 활동 있는 대상의 주기(30초)
	ObsIdle     time.Duration // 활동 없는 대상의 주기(5분)
	ObsRetry    time.Duration // 예산 · git 입장 · 잠금으로 미룬 대상의 다음 시도(5초)
	ObsOnce     time.Duration // Once 한 번의 기한(15초)
	ObsBeat     time.Duration // 맥박 주기(observe.BeatEvery)
	ObsHeldFor  time.Duration // 점유 확인(유효한 세션 목록 PUT)이 이만큼 넘게 없으면 미확인으로 내린다(90초 - 서버의 인계 창 120초보다 짧게)
	ObsPending  time.Duration // 미확인이 이만큼 넘으면 맥박이 stuck - 훅이 자식으로 돌아간다(60초)
	ObsIOWait   time.Duration // 떼어 낸 느린 파일 작업(단서 훑기 · 대상 재판정)을 기다리는 상한(5초 - Once 는 ObsOnce 에 더한다)
	ObsCPUEvery time.Duration // 관측 장부에 agent CPU 표본을 적는 주기(judge.DeviceCPUEvery - 5분, 단조)
	// 시험의 끼움 자리(운영은 nil): 대상을 고른 뒤 다시 짓기 앞, 시도 하나가 끝난 뒤, 대상 다시 짓기 · 맥박 · 관측 루프 끝의 차례 기록,
	// 떼어 낸 파일 작업의 시작, Once 의 채집이 git 을 짓는 순간.
	ObsBeforeTry func(server, repoKey string)
	ObsAfterTry  func(server, repoKey, trigger string, r observe.Result)
	ObsTrace     func(op string)
	ObsIO        func(op string)
	ObsGit       func(server, repoKey string)
}

func defaultAgentKnobs() agentKnobs {
	return agentKnobs{
		Tick: 5 * time.Second, Rescan: 60 * time.Second, Reconcile: 5 * time.Minute, Disabled: 10 * time.Minute,
		APITimeout: 5 * time.Second, FirstRetry: judge.AgentFirstRetry, RingMargin: 10 * time.Second,
		LineGap: judge.DoorbellLineGap, BatchGap: judge.DoorbellBatchGap, Collect: judge.DoorbellCollect, ProbeBudget: probeBudget,
		CacheFresh: 60 * time.Second, DeadClean: time.Hour, SelfWatch: 30 * time.Second, LockRetry: 5 * time.Second,
		ConvEndEvery: 60 * time.Second, ConvEndGrace: 30 * time.Second, ConvEndTries: 6,
		UnreportedCap: 1000, AuditKeep: 1000,
		NoByte:  judge.NoByteTimeout,
		Backoff: func(in judge.BackoffIn) time.Duration { return judge.Backoff(in, rand.Float64()) },
		Wall:    func() time.Time { return time.Now().Round(0) },
		Mono:    time.Now,
		Dial:    dialUnix,

		ObsPlatform: obsAutoPlatform, ObsTick: time.Second, ObsRetarget: 30 * time.Second, ObsLive: time.Duration(model.ObsNextActiveS) * time.Second,
		ObsIdle: time.Duration(model.ObsNextIdleS) * time.Second, ObsRetry: 5 * time.Second, ObsOnce: obsChildDeadline, ObsBeat: observe.BeatEvery,
		ObsHeldFor: 90 * time.Second, ObsPending: 60 * time.Second, ObsIOWait: 5 * time.Second, ObsCPUEvery: judge.DeviceCPUEvery,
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
		var opts agentRunOpts
		for _, a := range args[1:] {
			switch a {
			case "--service":
				opts.service = true
			case "--promote":
				opts.promote = true
			default:
				fmt.Fprintln(out, "모르는 인자다: "+agentHelp)
				return 2
			}
		}
		if opts.promote && !opts.service {
			fmt.Fprintln(out, "--promote 는 --service 와 함께만 쓴다(진입 스크립트 몫)")
			return 2
		}
		opts.watchSelf = true
		ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
		defer stop()
		return agentRun(ctx, env, root, out, log, defaultAgentKnobs(), opts)
	case "status":
		if len(args) > 1 {
			fmt.Fprintln(out, "모르는 인자다: "+agentHelp)
			return 2
		}
		return agentStatus(env, root, out)
	case "selfcheck":
		if len(args) > 1 {
			fmt.Fprintln(out, "모르는 인자다: "+agentHelp)
			return 2
		}
		return agentSelfcheck(env, root, out)
	case "install", "uninstall":
		return runAgentService(ctx, args[0], args[1:], env, out)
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
	ok, err := filelock.Acquire(f, 0, 0) // 한 번만 잰다 - 기다림은 agentLockWait 가 문맥 안에서 한다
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

// agentRunOpts 는 fd agent 실행의 갈래다.
type agentRunOpts struct {
	watchSelf bool // 실행 파일이 바뀌면 끝낸다(서비스 모드는 새 판 후보도 잰다)
	service   bool // 사용자 서비스가 띄웠다(launch) - 잠금을 기다리고, 판 넘김을 하고, 기동 실패는 60초를 채우고 끝낸다
	promote   bool // launch 가 next 를 재고 띄웠다 - 자기 판을 root 로 올린다
}

// agentRun 은 `fd agent run` 이다. 손 실행은 잠금을 1초 다시 시도한 뒤 못 잡으면 1, 서비스 모드는 잡을 때까지 기다린다(손으로 띄운 agent 가
// 끝나면 넘겨받는다). 끝남 코드: 신호 0 · 오류 1 · 서비스 모드의 판 넘김 · 실행 파일 바뀜 75.
func agentRun(ctx context.Context, env func(string) (string, bool), root string, out io.Writer, log *slog.Logger, k agentKnobs, opts agentRunOpts) int {
	start := time.Now()
	fail := func(msg string) int {
		fmt.Fprintln(out, msg)
		if opts.service { // 곧 죽는 기동을 관리자의 다시 띄우기와 엮어 분당 한 번으로 묶는다
			sleepCtx(ctx, launchSleepS*time.Second-time.Since(start))
		}
		return 1
	}
	if err := agentStartCheck(root); err != nil {
		return fail("fd agent 를 띄우지 못했다: " + err.Error())
	}
	var svc *agentSvc
	if opts.service {
		svc = newAgentSvc(env, homeDir(env), log)
		if k.Verify != nil {
			svc.verify = k.Verify
		}
		if opts.promote {
			svc.promoteSelf()
		}
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var moved atomic.Bool
	if opts.watchSelf {
		go agentSelfWatch(ctx, cancel, k.SelfWatch, log, svc, &moved)
	}
	exit := func() int {
		if opts.service && moved.Load() {
			return exitMoved
		}
		return 0
	}
	release, err := agentLockWait(ctx, root, opts.service, k.LockRetry, log)
	if err != nil {
		return fail("fd agent 잠금을 못 잡았다: " + err.Error())
	}
	if release == nil {
		if ctx.Err() != nil {
			return exit()
		}
		fmt.Fprintln(out, "다른 fd agent 가 이 상태 폴더에서 이미 돈다 - 하나만 띄운다(fd agent status 로 본다)")
		return 1
	}
	defer release()
	top, err := openPrivDir(root)
	if err != nil {
		return fail("fd agent 상태 폴더를 못 쓴다: " + err.Error())
	}
	defer top.close()
	dir, err := top.sub(agentDirName)
	if err != nil {
		return fail("fd agent 상태 폴더를 못 쓴다: " + err.Error())
	}
	defer dir.close()
	id, err := agentSecret(dir, "id")
	if err != nil {
		return fail("fd agent 를 띄우지 못했다: " + err.Error())
	}
	salt, err := agentSecret(dir, "salt")
	if err != nil {
		return fail("fd agent 를 띄우지 못했다: " + err.Error())
	}
	writeRunInfo(dir, env, opts.service, log)
	r := &agentRunner{get: env, home: homeDir(env), root: root, top: top, dir: dir, id: id, salt: salt, log: log, k: k}
	r.supervise(ctx)
	return exit()
}

// agentLockWait 는 agent 잠금을 잡는다. 손 실행은 1초(그사이 SessionStart 훅의 꺼짐 재기가 잠깐 쥘 수 있다), 서비스 모드는 retry(5초)마다 끝없이
// 다시 잰다(로그 한 번). 못 잡고 끝나면 release 가 nil 이다.
func agentLockWait(ctx context.Context, root string, service bool, retry time.Duration, log *slog.Logger) (func(), error) {
	every, budget := 100*time.Millisecond, time.Second
	if service {
		every = retry
	}
	start, logged := time.Now(), false
	for {
		release, held, err := agentLock(root, true)
		if err != nil {
			return nil, err
		}
		if held {
			return release, nil
		}
		if !service && time.Since(start) >= budget {
			return nil, nil
		}
		if service && !logged {
			log.Info("다른 fd agent 가 이 상태 폴더를 쥐고 있다 - 그것이 끝나면 넘겨받는다")
			logged = true
		}
		if !sleepCtx(ctx, every) {
			return nil, nil
		}
	}
}

// writeRunInfo 는 잠금을 잡은 뒤 run(표시 전용)을 쓴다. 못 써도 띄우기는 계속한다.
func writeRunInfo(dir *privDir, env func(string) (string, bool), service bool, log *slog.Logger) {
	mine := myPluginRoot(env)
	b, _ := json.Marshal(agentRunInfo{V: 1, PID: os.Getpid(), Root: mine, Version: pluginVersionAt(mine), Build: buildinfo.Short(buildinfo.Self()),
		Service: service, StartedAt: time.Now().UTC().Format(time.RFC3339Nano)})
	if err := dir.writeAtomic(agentRunFile, append(b, '\n')); err != nil {
		log.Warn("agent/run 을 못 썼다", "error", err.Error())
	}
}

// agentSelfWatch 는 틱마다 이 실행 파일이 바뀌었는지 재고(바뀌면 끝낸다), 서비스 모드면 로그 상한과 새 판 후보도 잰다(검증을 지나 root 를
// 바꿨으면 끝낸다). 서비스 모드에서 끝낸 까닭은 moved 에 남는다(종료 코드 75).
func agentSelfWatch(ctx context.Context, cancel context.CancelFunc, every time.Duration, log *slog.Logger, svc *agentSvc, moved *atomic.Bool) {
	var start ExeID
	exe, err := os.Executable()
	watchExe := err == nil && selfWatchSupported()
	if watchExe {
		if start, _, err = resolveStartID(exeIDOfPath, exe); err != nil {
			watchExe = false
		}
	}
	if !watchExe && svc == nil {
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
		if watchExe {
			now, serr := exeIDOfPath(exe)
			if act, why := Decide(start, now, ExeID{}, serr); act == ActVerify {
				log.Info("fd agent 실행 파일이 바뀌었다 - 끝낸다", "reason", why, "service", svc != nil)
				moved.Store(true)
				cancel()
				return
			}
		}
		if svc == nil {
			continue
		}
		rotateAgentLog(os.Stderr, agentLogMax)
		if svc.step(ctx) {
			moved.Store(true)
			cancel()
			return
		}
	}
}

// agentRunner 는 상태 폴더 하나의 fd agent 실행이다.
type agentRunner struct {
	get      func(string) (string, bool)
	home     string
	root     string
	top, dir *privDir // 상태 폴더 · 그 아래 agent 폴더 - 띄울 때 재고 연 핸들(상태 · 받는 곳 파일은 이 폴더 안에서만 다룬다)
	id, salt string
	log      *slog.Logger
	k        agentKnobs
	// hostMu · host 는 이 실행이 읽은 지금 호스트 판별자다(curHost - 부팅과 ID 를 다 읽었을 때만 둔다). 서버 항목의 끝 보고 고루틴들이 함께 쓴다.
	hostMu sync.Mutex
	host   window.Host
}

// curHost 는 지금 호스트 판별자다(convHost). 부팅 · ID 를 다 읽으면 이 실행 동안 그것을 쓴다(darwin 의 ID 는 외부 명령 - 실행마다 한 번).
// 하나라도 못 읽었으면 두지 않고 다음 훑기에 다시 읽는다.
func (r *agentRunner) curHost() window.Host {
	r.hostMu.Lock()
	defer r.hostMu.Unlock()
	if r.host.Marked() {
		return r.host
	}
	h := convHost()
	if h.Marked() && h.ID != "" {
		r.host = h
	}
	return h
}

// serverSpec 은 서버 항목 하나에서 fd agent 가 쓰는 것이다(설정 · 토큰 파일에서 읽는다).
type serverSpec struct {
	Name, URL, Origin, Token, Account, Machine, Consent, PinCert string
	Insecure                                                     bool
	// DeviceLogin 은 Token 이 기기 로그인 토큰 파일의 기기 토큰인가다(TokenFact.DeviceLogin - serverSpecs 는 참인 것만 낸다).
	DeviceLogin bool
}

// credential 은 이 서버에 실을 자격증명이다.
func (sp serverSpec) credential() Credential {
	return Credential{Token: sp.Token, DeviceLogin: sp.DeviceLogin}
}

// serverSpecs 는 설정의 서버 항목 가운데 기기 로그인으로 받은 계정 기기 토큰(토큰 파일 - TokenFact.DeviceLogin)이 그 주소에 묶여 있는 것 전부다.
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
		tf, found, _, _ := cfg.TokenFor(cfgPath, s.Name, u)
		if !found || !tf.DeviceLogin() {
			continue
		}
		sp := serverSpec{Name: s.Name, URL: u, Origin: origin, Token: tf.Token, Account: s.Account, Machine: firstNonEmpty(tf.DeviceID, s.DeviceID),
			PinCert: pin, Insecure: strings.TrimSpace(insecure) == "1", DeviceLogin: tf.DeviceLogin()}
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
	api      *Client  // 기기 API(전체 기한 APITimeout)
	stream   *Client  // 스트림(전체 기한 없음 - TLS · 출처 · 프록시 · 평문 동의 판정은 같은 짓기)
	regDir   *privDir // 받는 곳 폴더 - run 이 재고 연 핸들(도는 사이 경로가 바뀌어도 이 폴더만 본다)
	stopSelf context.CancelFunc
	saveCh   chan chan error

	mu  sync.Mutex
	st  agentState
	gen int64 // 지금 점유 세대(charged 일 때만 뜻이 있다)
	// runID 는 이 서버 agent 의 차지 키다(파일에 안 쓴다). 서버 agent 를 새로 띄울 때마다(토큰 교체 포함) 새로 짓는다 - 같은 run 을 다른 서버
	// agent 가 이어 쓰면 서버는 옛 실행의 재생으로 보고 그 run 의 앞선 번호로 stale 만 준다. 스트림 다시 붙기는 같은 run · 세대를 쓴다.
	runID     string
	charged   bool
	seq       int64
	chargeReq *model.DeviceSessionsPut // 결과 불명인 차지(같은 요청 그대로 다시 보낸다 - 확정 응답을 받으면 비운다)
	// excluded 는 서버가 확정 거절(403 session_forbidden · 400 bad_sessions)에서 짚은 세션이다(세션 id → 그 등록 지문). 그 등록이 사라질
	// 때까지 목록에서 뺀다 - 같은 세션이 새로 등록하면 다른 등록이라 다시 싣는다.
	excluded   map[string]string
	streamV    int
	conn       *connScope
	connSeq    int64
	scope      *connScope // 시도 처리 범위(nil 이면 회수하지 않는다)
	obs        map[string]*obsRec
	dead       map[string]deadRec
	regSig     string
	stopped    string
	warned     map[string]bool
	warnKey    string // status 경고 칸(st.Live.Warn)을 지금 쓴 까닭(warnOnce 의 key - 걷기가 그 까닭의 경고만 걷는다)
	reportWait time.Time
	// reportFails 는 잇단 보고 실패 수(백오프의 n)다 - 막힘 없이 끝난 보고 차례에서 0 으로 돌아간다.
	reportFails int
	// recGen 은 기록을 바꾼 차례(record 마다 하나), savedGen 은 상태 파일에 다 쓰인 마지막 차례다 - 보고는 둘이 같을 때만 한다(기록 → 보고).
	recGen, savedGen int64
	// batchEnd 는 세션마다 마지막으로 줄을 쓴 때다 - 같은 세션의 다음 묶음은 회수분이 달라도 BatchGap 뒤에 쓴다. ringAt 은 세션마다 정한
	// 다음 묶음의 때다(ringDue). 기다리는 동안 그 세션만 미루고(다른 세션 · 다음 회수는 안 막는다) 때가 되면 다시 회수한다. 시도 처리
	// 고루틴 하나만 쓴다.
	batchEnd, ringAt map[string]time.Time
	// gone 은 끝난 창 이름(window.Key.FileName)마다 이 실행의 끝 보고 기억이다 - 끝 보고 고루틴 하나만 쓴다(agent_conv_end.go).
	gone map[string]*goneWindow
	// convEndPause 는 옛 서버(끝 보고 경로 없음)를 본 뒤 다음 끝난 창 훑기까지 쉬는 때다(단조 - 끝 보고 고루틴 하나만 쓴다).
	convEndPause time.Time
	// convElsewhere 는 끝 보고 고루틴이 마지막으로 로그에 남긴 남의 호스트 창 수다(바뀔 때만 다시 남긴다).
	convElsewhere int
	// convScanFrom 은 다음 끝난 창 훑기가 「지금 pid 표가 아닌 창」을 읽기 시작할 자리다(scanConvWindows 의 next - 끝 보고 고루틴 하나만 쓴다).
	convScanFrom int

	wakePut, wakeFetch, wakeUnacked chan struct{}

	// 관측 루프(agent_observe.go). owner · heldAt · pendingSince · obsCtx · obsLive · obsKeys · obsOn · liveProjects 는 mu 아래.
	owner        ownState           // 기기 점유(세션 목록 PUT 의 결과)
	heldAt       time.Time          // 마지막 유효한 점유 확인(프로세스 단조)
	pendingSince time.Time          // 미확인으로 들어온 시각(프로세스 단조)
	obsParent    context.Context    // 관측 범위의 부모(run 의 ctx)
	obsCtx       context.Context    // 점유 세대마다 새로 짓는 관측 범위 - 점유를 잃으면 취소한다
	obsCancel    context.CancelFunc //
	obsLive      agentObsLive       // status 가 읽는 관측 모습(writer 가 스냅숏 때 값으로 복사한다)
	obsKeys      []string           // 맥박에 실을 대상 열쇠(관측 루프가 다시 지을 때 갈음)
	obsOn        bool               // 이 프로세스가 본 자동 관측 스위치(맥박에 싣는다)
	obsOnBy      string             // 그것을 정한 자리(observe.AutoByEnv · AutoByFile)
	liveProjects map[string]bool    // 지난 훑기에서 소켓으로 산 것이 확인된 받는 곳의 프로젝트
	obsReach     chan int64         // onReady → 관측 루프: 연결 세대(버퍼 하나 - 마지막 값이 이긴다)
	obsBase      time.Time          // 관측 루프가 뜬 시각(프로세스 단조 - obsSince 의 기준)
	beatMu       sync.Mutex         // 맥박 쓰기와 관측 루프 끝(beatEnded)의 순서
	beatEnded    bool               // 관측 루프가 끝났다 - 맥박을 더 쓰지 않는다(writer 가 지운다)
	obsProgress  atomic.Int64       // 관측 루프의 마지막 진척(obsBase 뒤 경과, 나노초 - 프로세스 단조)
	cpu          agentCPU           // 장부 cpu 표본의 기준(맥박 writer 하나만 쓴다 - startObs 가 고루틴 전에 처음 값을 둔다)
}

func newServerAgent(r *agentRunner, sp serverSpec, stopSelf context.CancelFunc) *serverAgent {
	// 기기 API 와 스트림은 일반 CLI 와 같은 길(newServerClient)로 짓는다 - 전송 직전 평문 동의를 다시 재는 것까지 같다. 스트림만 전체 기한이
	// 없다(머리 · 오류 본문 기한은 connectOnce, 본문은 무바이트 기한).
	cfgPath, _ := ConfigPath(r.get, r.home)
	api, _ := newServerClient(sp.URL, sp.credential(), sp.Consent, sp.PinCert, cfgPath, sp.Insecure, r.k.APITimeout, r.log)
	stream, _ := newServerClient(sp.URL, sp.credential(), sp.Consent, sp.PinCert, cfgPath, sp.Insecure, 0, r.log)
	s := &serverAgent{r: r, spec: sp, k: r.k, log: r.log.With("server", sp.Name), api: api, stream: stream, stopSelf: stopSelf,
		saveCh: make(chan chan error, 16), obs: map[string]*obsRec{}, dead: map[string]deadRec{}, excluded: map[string]string{}, warned: map[string]bool{},
		batchEnd: map[string]time.Time{}, ringAt: map[string]time.Time{}, wakePut: make(chan struct{}, 1), wakeFetch: make(chan struct{}, 1),
		wakeUnacked: make(chan struct{}, 1), obsReach: make(chan int64, 1)}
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
	dir, err := regFolderIn(s.r.top, s.spec.Name)
	if err != nil {
		s.stop("받는 곳 폴더를 못 쓴다: " + err.Error())
		<-ctx.Done()
		return
	}
	s.regDir = dir
	defer dir.close()
	run, err := newRunID()
	if err != nil {
		s.stop("차지 키(run)를 못 지었다: " + err.Error())
		<-ctx.Done()
		return
	}
	s.mu.Lock()
	s.runID = run
	s.mu.Unlock()
	writerDone := make(chan struct{})
	go func() { defer close(writerDone); s.writer() }()
	s.mu.Lock()
	s.st.Live = agentLive{PID: os.Getpid(), At: s.stamp()}
	s.mu.Unlock()
	s.persist(false)
	var wg sync.WaitGroup
	relay := s.startObs(ctx, &wg) // 점유 전이(세션 목록 PUT)보다 먼저 관측 범위의 부모를 세운다
	for _, loop := range []func(context.Context){s.streamLoop, s.sessionsLoop, s.attemptsLoop, s.unackedLoop, s.convEndLoop} {
		wg.Add(1)
		go func(f func(context.Context)) { defer wg.Done(); f(ctx) }(loop)
	}
	wg.Wait()
	relay.close()
	s.mu.Lock()
	s.st.Live.Connected = false
	if relay != nil {
		s.obsLive.State = obsStStopped
	}
	s.setOwnLocked(ownPending) // 남은 관측 범위를 닫는다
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
		obs := s.obsLive
		snap.Live.Obs = &obs
		gen := s.recGen
		s.mu.Unlock()
		err := saveAgentState(s.r.dir, s.spec.Name, snap)
		if err != nil {
			s.log.Warn("fd agent: 상태 파일을 못 썼다", "error", err.Error())
		} else {
			s.mu.Lock()
			s.savedGen = max(s.savedGen, gen)
			s.mu.Unlock()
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

// 세션 목록 PUT 의 경고들이다. 충돌 · 거절은 유효한 PUT 이 걷고(putAccepted), 뺀 세션은 그 등록이 다 사라지면 걷는다(forgetEndedLocked).
const (
	// 다른 실행이 이 기기를 쥐고 있다(409 agent_conflict).
	warnConflictKey = "conflict"
	warnConflict    = "다른 fd agent 가 이 기기를 쥐고 있다 - 기다린 뒤 다시 차지한다"
	// 서버가 확정 거절에서 짚은 세션을 목록에서 뺐다.
	warnExcludedKey = "excluded"
	warnExcluded    = "서버가 받지 않는 세션(남의 기기 · 꼴 틀림)을 목록에서 뺐다 - 그 받는 곳이 사라지면 걷힌다"
	// 세션 목록의 확정 거절(문제 세션을 안 짚었다) - 까닭은 상태 숫자마다(putRefusedWarn).
	warnPutKey = "put_"
)

// putRefusedWarn 은 세션 목록 확정 거절의 status 경고다. 서버 글은 싣지 않는다(상태 숫자만 - 코드는 로그에).
func putRefusedWarn(status int) string {
	return fmt.Sprintf("세션 목록이 거절됐다(상태 %d) - 다음 훑기에 새 목록으로 다시 보낸다", status)
}

// warnOnce 는 같은 까닭의 경고를 로그에 한 번만 내고, status 가 읽는 경고 칸을 고친다.
func (s *serverAgent) warnOnce(key, msg string, args ...any) {
	s.mu.Lock()
	seen := s.warned[key]
	s.warned[key] = true
	changed := s.st.Live.Warn != msg
	s.st.Live.Warn, s.warnKey = msg, key
	s.mu.Unlock()
	if !seen {
		s.log.Warn("fd agent: "+msg, args...)
	}
	if changed {
		s.persist(false) // status 가 경고를 읽는다
	}
}

// clearWarnLocked 는 match 가 참인 까닭의 경고를 걷는다: 한 번만 내기 표지를 지우고(다음에는 다시 알린다), status 경고 칸이 그 까닭의 것이면
// 비운다. 경고 칸을 비웠으면 참이다(부르는 쪽이 상태를 쓴다).
func (s *serverAgent) clearWarnLocked(match func(key string) bool) bool {
	for k := range s.warned {
		if match(k) {
			delete(s.warned, k)
		}
	}
	if s.warnKey == "" || !match(s.warnKey) {
		return false
	}
	s.st.Live.Warn, s.warnKey = "", ""
	return true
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
	s.setOwnLocked(ownPending)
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
	names, err := s.regDir.names()
	if err != nil {
		return ""
	}
	var b strings.Builder
	for _, name := range names {
		if !strings.HasSuffix(name, ".json") {
			continue
		}
		if fi, err := s.regDir.stat(name); err == nil {
			fmt.Fprintf(&b, "%s|%d;", name, fi.ModTime().UnixNano())
		}
	}
	return b.String()
}

// putTries 는 훑기 한 번에 세션 목록을 보내는 상한이다 - 충돌 기다림 · 밀려남 · 짚인 세션 빼기 · stale 차지는 같은 훑기 안에서 곧 다시 보낸다.
const putTries = 4

// scanAndPut 은 받는 곳을 훑어 세션 목록을 PUT 한다. 차지 · 409 · 거절을 이 안에서 처리한다(한 번에 많아야 putTries 번 보낸다).
//
// ★ 같은 본문을 다시 보내는 것은 결과 불명인 차지뿐이다(상태를 못 받음 · 앞단 5xx · 본문을 못 읽은 200 - judge.AgentOutcomeUnknown): 서버가
// 적용했을 수 있어 같은 run · seq · 본문 · 멱등 키로 재생해 같은 세대를 받는다. 상태를 받은 거절은 확정(쓰기 0)이라 다음 요청은 지금 목록으로
// 새로 짓는다 - 409 agent_conflict 는 기다린 뒤 다시 훑고(그사이 사라진 소켓을 싣지 않게), 문제 세션을 짚은 403 · 400 은 그 세션만 빼고 곧
// 다시, 그 밖은 다음 훑기에. 옛 목록을 늦게 다시 보내면 서버는 받아들인 지금을 관측 시각으로 적는다.
func (s *serverAgent) scanAndPut(ctx context.Context) {
	var sessions []model.DeviceSessionObs
	scanned := false
	for range putTries {
		s.mu.Lock()
		connID := s.connSeq
		req := s.chargeReq
		s.mu.Unlock()
		if req == nil {
			if !scanned {
				sessions, scanned = s.scanSessions(ctx), true
			}
			req = s.nextPut(sessions)
		}
		rep, err := s.call(ctx, http.MethodPut, "/api/v1/devices/self/sessions", req)
		if err != nil {
			// 상태를 못 받았다 - 차지면 chargeReq 를 그대로 둔다. 다음 훑기(60초)까지 기다리면 그동안 이 기기가 시도를 회수하지 못하므로 첫
			// retry 뒤에 곧 다시 보낸다.
			s.log.Debug("fd agent: 세션 목록을 못 보냈다", "error", err.Error())
			s.putSoon(s.k.FirstRetry)
			return
		}
		v := s.verdict(rep)
		if v == judge.AgentOK {
			var res model.DeviceSessionsResult
			if json.Unmarshal(rep.Body, &res) != nil {
				s.putSoon(s.k.FirstRetry) // 200 인데 본문을 못 읽었다 - 결과 불명이다
				return
			}
			if s.putAccepted(req, res, connID) || req.Gen != 0 {
				return // 유효하다 · 또는 옛 번호(쓰기 0 - 다음 훑기가 새 번호로 보낸다)
			}
			s.renewRun(req)
			continue
		}
		if s.stopFor(v, rep.Code) {
			return
		}
		if judge.AgentOutcomeUnknown(rep.Status, rep.Kind) {
			s.putSoon(max(s.k.FirstRetry, rep.RetryAfter))
			return
		}
		s.settleCharge(req) // 확정 거절(쓰기 0) - 같은 본문을 다시 보내지 않는다
		switch v {
		case judge.AgentConflict:
			var d model.AgentConflictDetail
			_ = json.Unmarshal(rep.Current, &d)
			s.setOwn(ownElsewhere) // 진 쪽은 관측하지 않는다(진행 중 Once 취소 · 맥박 elsewhere)
			s.warnOnce(warnConflictKey, warnConflict, "retry_after_s", d.RetryAfterS)
			if !sleepCtx(ctx, time.Duration(max(d.RetryAfterS, 1))*time.Second) {
				return
			}
			scanned = false // 기다린 끝에 다시 훑은 목록으로 차지한다
			continue
		case judge.AgentRecharge:
			s.superseded() // 이 자리에서 곧 다시 차지한다(다음 차례)
			continue
		}
		if named := s.excludeNamed(req, rep); len(named) > 0 {
			sessions = withoutSessions(sessions, named) // 그 세션만 빼고 곧 다시 보낸다
			continue
		}
		s.warnOnce(fmt.Sprintf("%s%d", warnPutKey, rep.Status), putRefusedWarn(rep.Status), "code", clip(rep.Code, 40))
		return
	}
	s.putSoon(s.k.FirstRetry) // 상한을 다 썼다 - 다음 훑기(60초)를 기다리지 않는다
}

// putSoon 은 d 뒤에 세션 목록을 다시 깨운다.
func (s *serverAgent) putSoon(d time.Duration) {
	time.AfterFunc(d, func() { signal1(s.wakePut) })
}

// nextPut 은 지금 점유로 다음 세션 목록 요청을 짓는다(seq + 1). 차지면 chargeReq 로 둔다 - 결과 불명이면 이 요청 그대로 다시 보낸다.
func (s *serverAgent) nextPut(sessions []model.DeviceSessionObs) *model.DeviceSessionsPut {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.seq++
	req := &model.DeviceSessionsPut{Agent: s.r.id, Run: s.runID, Seq: s.seq, Sessions: sessions}
	if s.charged {
		req.Gen = s.gen
		return req
	}
	prev := s.st.Gen
	req.PrevGen = &prev
	s.chargeReq = req
	return req
}

// settleCharge 는 req 의 응답이 확정됐다는 것이다 - 그 차지를 다시 보내지 않는다.
func (s *serverAgent) settleCharge(req *model.DeviceSessionsPut) {
	s.mu.Lock()
	if s.chargeReq == req {
		s.chargeReq = nil
	}
	s.mu.Unlock()
}

// renewRun 은 stale 인 차지 뒤다: 서버의 이 run 이 이 서버 agent 가 모르는 더 큰 번호로 앞서 있어(같은 run 을 다른 서버 agent 가 썼다) 이
// run 으로는 차지가 서지 않는다 - 새 run 을 지어 다음 차지가 새 실행이 되게 한다.
func (s *serverAgent) renewRun(req *model.DeviceSessionsPut) {
	run, err := newRunID()
	s.mu.Lock()
	if s.chargeReq == req {
		s.chargeReq = nil
	}
	if err == nil {
		s.runID = run
	}
	s.mu.Unlock()
	s.log.Info("fd agent: 차지가 옛 번호(stale)로 받혔다 - 새 run 으로 다시 차지한다")
}

// excludeNamed 는 확정 거절(403 session_forbidden · 400 bad_sessions)이 error.current(model.SessionsDetail)로 짚은 세션을 그 등록이 사라질
// 때까지 목록에서 빼고(status 경고 한 번), 뺀 세션 id 를 낸다. 요청에 실은 세션만 받는다 - 요청에 없는 id 는 서버 글이라 버린다. 짚은 것이
// 없으면(옛 서버 · 목록 전체의 꼴) 빈 것이다.
func (s *serverAgent) excludeNamed(req *model.DeviceSessionsPut, rep agentReply) map[string]bool {
	if rep.Kind != judge.BodyFdError || rep.Code != model.CodeSessionForbidden && rep.Code != model.CodeBadSessions {
		return nil
	}
	var d model.SessionsDetail
	if json.Unmarshal(rep.Current, &d) != nil {
		return nil
	}
	// 서버는 세션 id 를 judge.SessionRef 꼴로 싣는다(깨진 UTF-8 · 상한 넘는 id 는 바뀐다) - 보낸 id 에 같은 함수를 씌워 맞댄다.
	sent := make(map[string][]model.DeviceSessionObs, len(req.Sessions))
	for _, o := range req.Sessions {
		ref := judge.SessionRef(o.ID)
		sent[ref] = append(sent[ref], o)
	}
	named := map[string]bool{}
	s.mu.Lock()
	for _, ref := range d.Sessions {
		for _, o := range sent[ref] {
			s.excluded[o.ID] = o.Reg
			named[o.ID] = true
		}
	}
	s.mu.Unlock()
	if len(named) > 0 {
		s.warnOnce(warnExcludedKey, warnExcluded, "sessions", len(named), "status", rep.Status, "code", clip(rep.Code, 40))
	}
	return named
}

// withoutSessions 는 목록에서 drop 의 세션을 뺀 새 목록이다(빈 목록도 nil 이 아니다 - 세션이 없으면 []).
func withoutSessions(list []model.DeviceSessionObs, drop map[string]bool) []model.DeviceSessionObs {
	out := make([]model.DeviceSessionObs, 0, len(list))
	for _, o := range list {
		if !drop[o.ID] {
			out = append(out, o)
		}
	}
	return out
}

// putAccepted 는 200 PUT 이다. 유효하면(적용 · unchanged) 참이다. stale(옛 번호 - 서버는 쓰지 않았다)은 유효하지 않다: 차지였어도 차지로
// 치지 않고 범위 · 회수 · 관측 번호를 건드리지 않는다.
//
// 유효하면: 차지는 세대를 상태 파일에 곧 쓰고(시도 처리 전), 충돌 · 거절 경고를 걷고, 서버에 적힌 목록이 뺀 세션의 관측 번호를 걷는다(서버가
// 그 행을 지웠다 - 다시 나타나 1 부터 세어도 되감김이 아니다). 그리고 이 연결 세대의 시도 처리 범위를 연 뒤(없으면) 회수를 깨운다 - 같은
// 연결의 유효한 PUT 마다다(plan 신호 · 회수 하나를 잃어도 다음 PUT 이 임대 90초 안에 다시 회수한다).
//
// 세대가 양수가 아니거나(빈 `{}` · 0) 차지 아닌 요청과 세대가 다르면 점유 증명이 아니다: 아무것도 바꾸지 않고 곧 다시 보낸다(참 - 같은 훑기
// 안에서 되풀이하지 않는다). 점유는 미확인이면 그대로, 쥐었으면 확인 만료(ObsHeldFor)까지다.
func (s *serverAgent) putAccepted(req *model.DeviceSessionsPut, res model.DeviceSessionsResult, connID int64) bool {
	if res.Stale {
		return false
	}
	if res.Gen <= 0 || req.Gen != 0 && res.Gen != req.Gen {
		s.log.Warn("fd agent: 세션 목록 응답의 세대가 점유 증명이 아니다 - 곧 다시 보낸다", "gen", res.Gen, "want", req.Gen)
		s.putSoon(s.k.FirstRetry)
		return true
	}
	s.mu.Lock()
	charge := req.Gen == 0
	if charge {
		s.gen, s.charged = res.Gen, true
		s.st.Gen = res.Gen
		if s.chargeReq == req {
			s.chargeReq = nil
		}
	}
	if s.charged {
		s.setOwnLocked(ownHeld) // 세대를 쥐었다(확인 시각 갱신) - 관측은 이 뒤에만(시작 경합에서 진 쪽이 첫 409 전에 올리는 길이 없다)
	}
	// 받아들여졌으니 「다른 agent 가 쥐고 있다」 · 「세션 목록이 거절됐다」는 더 참이 아니다(다음 충돌 · 거절은 다시 알린다).
	cleared := s.clearWarnLocked(func(k string) bool { return k == warnConflictKey || strings.HasPrefix(k, warnPutKey) })
	sent := make(map[string]bool, len(req.Sessions))
	for _, o := range req.Sessions {
		sent[o.ID] = true
	}
	for id := range s.obs {
		if !sent[id] {
			delete(s.obs, id)
		}
	}
	s.mu.Unlock()
	if charge {
		if err := s.persist(true); err != nil {
			return true
		}
		s.log.Info("fd agent: 차지했다", "gen", res.Gen)
	} else if cleared {
		s.persist(false)
	}
	if len(res.Unknown) > 0 {
		s.log.Debug("fd agent: 원장에 없는 세션", "count", len(res.Unknown))
	}
	s.mu.Lock()
	wake := false
	if s.charged && s.conn != nil && s.conn.id == connID && s.conn.ctx.Err() == nil {
		if s.scope == nil {
			ctx, cancel := context.WithCancel(s.conn.ctx)
			s.scope = &connScope{id: connID, ctx: ctx, cancel: cancel}
		}
		wake = true
	}
	s.mu.Unlock()
	if wake {
		signal1(s.wakeFetch)
	}
	return true
}

// scanSessions 는 받는 곳을 훑어 이번 PUT 의 세션 목록을 짓는다: 소켓을 재어 실제 관측이면 관측 번호를 올리고, 못 잰 것 · 모름은 지난
// 실제 관측이 CacheFresh 안이면 그 번호 그대로(캐시), 아니면 뺀다. 64 넘으면 written_at 최근 64 만 싣는다. 서버가 짚어 뺀 세션은 재지도
// 싣지도 않고, 사라진 등록의 몫(확정 죽음 표지 · 뺀 세션)은 여기서 걷는다.
//
// ★ 스트림 연결 범위가 없는 동안은 관측 번호를 올리지 않는다(지난 번호 그대로 = 캐시 재전송 - 서버의 생존이 120초에 저절로 끊긴다). 연결이
// 없으면 이 기기는 시도를 회수하지 못하는데 생존을 늘리면 계획기가 이 기기 세션을 골라 임대 90초씩 헛돈다. 목록 갈음 · 점유는 그대로다.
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
	}
	s.mu.Lock()
	if err == nil {
		s.forgetEndedLocked(live, bad)
	}
	connected := s.conn != nil && s.conn.ctx.Err() == nil
	var probe []sessionReg
	var targets []probeTarget
	for _, r := range live {
		// 그 소켓의 주인이 아닌 등록은 무쓰기 연결이 남의 듣는 이에 닿아도 살아 있다고 알리지 않는다(울릴 등록 고르기와 같은 주인 규칙).
		if s.excludedLocked(r) || socketTaken(live, r) {
			continue
		}
		probe = append(probe, r)
		targets = append(targets, probeTarget{Socket: r.Socket, SockID: r.SockID})
	}
	s.mu.Unlock()
	results := probeSockets(ctx, s.k.Dial, targets, s.k.ProbeBudget)
	type pick struct {
		reg sessionReg
		obs int64
	}
	picked := map[string]pick{}
	alive := map[string]bool{} // 소켓으로 산 것이 확인된 등록의 프로젝트(관측 루프의 활동 신호 - 끝 표지만 없는 등록은 안 센다)
	s.mu.Lock()
	for i, r := range probe {
		o := s.obs[r.FdSession]
		switch results[i] {
		case probeAlive:
			if r.Project != "" {
				alive[r.Project] = true
			}
			delete(s.dead, r.CC)
			switch {
			case connected:
				if o == nil {
					o = &obsRec{}
					s.obs[r.FdSession] = o
				}
				o.n++
				o.last = now
			case o == nil:
				continue // 연결 범위 밖에서 처음 본 세션 - 실을 관측 번호가 없다
			}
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
	s.liveProjects = alive
	s.st.Live.Sessions, s.st.Live.Excluded = len(out), excluded
	s.mu.Unlock()
	s.persist(false)
	return out
}

// excludedLocked 는 등록 r 이 서버가 짚어 뺀 그 등록인가다.
func (s *serverAgent) excludedLocked(r sessionReg) bool {
	fp, ok := s.excluded[r.FdSession]
	return ok && r.SockID != nil && fp == regFingerprint(s.r.salt, r.CC, *r.SockID)
}

// forgetEndedLocked 는 사라진 등록의 몫을 걷는다(받는 곳 폴더를 읽었을 때만 - 못 읽으면 모른다): 확정 죽음 표지(cc 마다)와 서버가 짚어 뺀
// 세션. 뺀 세션이 다 걷히면 그 status 경고도 걷는다(훑기 끝의 상태 쓰기가 싣는다). 관측 번호는 여기서 걷지 않는다 - 서버가 그 행을 지운
// 뒤(그 세션을 뺀 목록이 적힌 뒤 - putAccepted)에 걷어야 다시 나타나 1 부터 세어도 되감김이 아니다.
//
// ★ 읽지 못한 등록 파일(unread - listRegs 의 bad, "<cc>.json")은 사라진 것이 아니다: 그 cc 의 죽음 표지는 남기고, 어느 세션의 것인지
// 모르니 뺀 세션은 그런 파일이 하나라도 있으면 걷지 않는다(걷으면 다시 읽힐 때 같은 거절을 되풀이한다).
func (s *serverAgent) forgetEndedLocked(live []sessionReg, unread []string) {
	ccs := make(map[string]bool, len(live)+len(unread))
	regs := make(map[string]bool, len(live))
	for _, r := range live {
		ccs[r.CC] = true
		if r.SockID != nil {
			regs[r.FdSession+"\n"+regFingerprint(s.r.salt, r.CC, *r.SockID)] = true
		}
	}
	for _, name := range unread {
		ccs[strings.TrimSuffix(name, ".json")] = true
	}
	for cc := range s.dead {
		if !ccs[cc] {
			delete(s.dead, cc)
		}
	}
	if len(unread) > 0 {
		return
	}
	had := len(s.excluded)
	for id, fp := range s.excluded {
		if !regs[id+"\n"+fp] {
			delete(s.excluded, id)
		}
	}
	if had > 0 && len(s.excluded) == 0 {
		s.clearWarnLocked(func(k string) bool { return k == warnExcludedKey })
	}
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
		idem = agentWriteKey(method, path, raw)
		body = json.RawMessage(raw)
	}
	resp, err := s.api.open(ctx, method, path, body, idem, nil)
	if err != nil {
		return agentReply{}, err
	}
	defer resp.Body.Close()
	return readReply(resp)
}

// agentWriteKey 는 agent 쓰기(본문 raw)의 멱등 키다 - (메서드, 경로, 본문)에서 짓는다(call · 끝 보고 sendConvEnd).
func agentWriteKey(method, path string, raw []byte) string {
	return IdempotencyKey(agentKeySession, append([]byte(method+" "+path+"\n"), raw...))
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
	gap := time.NewTimer(time.Hour) // 미룬 세션의 다음 회수 · 미룬 보고의 다음 차례
	gap.Stop()
	defer gap.Stop()
	rearm := s.k.Rearm
	if rearm == nil {
		rearm = func(t *time.Timer, d time.Duration) { t.Reset(d) }
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.wakeFetch:
		case <-t.C:
		case <-gap.C:
		}
		gap.Stop()
		var next time.Duration
		if scope := s.currentScope(); scope != nil {
			next = s.processAttempts(scope)
		}
		if d := s.reportPending(ctx); d > 0 && (next == 0 || d < next) {
			next = d
		}
		if next > 0 {
			rearm(gap, next)
		}
	}
}

// processAttempts 는 시도를 끝까지 회수해(after = 0 부터 more = false 까지) 울릴 것 · 기록 값을 다시 보고할 것으로 가르고 울린다.
// 세션마다 이번 회수에서는 한 묶음만 쓴다. 묶음의 때(ringDue - 한가한 세션은 모음 창 끝, 아니면 앞 묶음 끝 + BatchGap)가 안 된 세션과
// 접기의 남은 몫은 울리지 않고 두며(기록이 없어 서버에 임대로 남은 채 다음 회수에 다시 읽힌다) 그 가장 이른 때까지의 대기를 돌려준다(없으면
// 0). 한 세션의 대기가 다른 세션 울림과 회수를 막지 않는다.
func (s *serverAgent) processAttempts(scope *connScope) time.Duration {
	held, ok := s.fetchAttempts(scope.ctx)
	if !ok || len(held) == 0 {
		return 0
	}
	var toRing []heldAttempt
	s.mu.Lock()
	left := s.k.UnreportedCap - s.unreportedLocked() // 다시 보고로 돌리는 것도 미보고 용량을 쓴다
	capped := false
	// again 은 기록 i 를 시도 h 의 임대로 다시 보고하게 돌린다. 미보고가 아니던 기록을 되돌릴 용량이 없으면 그대로 둔다(서버에 임대로 남아
	// 다음 회수에 다시 읽힌다). 새 임대면 거절 수도 새로 센다.
	again := func(i int, h heldAttempt) {
		r := &s.st.Rang[i]
		if r.Reported != reportedNo {
			if left <= 0 {
				capped = true
				return
			}
			left--
		}
		if r.Gen != h.Gen || r.Lease != h.Lease {
			r.Gen, r.Lease, r.Rejects = h.Gen, h.Lease, 0
		}
		r.Reported = reportedNo
		s.recGen++
	}
	for _, h := range held {
		i := s.recordIndexLocked(h.ID)
		switch {
		case i < 0 || !s.st.Rang[i].sameKey(h.DeviceAttempt):
			toRing = append(toRing, h) // 기록 없음 · 논리 키 다름(덤프 복원 - 중복 허용, 유실 없음) → 울린다
		case s.st.Rang[i].Gen == h.Gen && s.st.Rang[i].Lease == h.Lease:
			// 같은 임대의 재생 - 안 울리고 기록 값을 다시 보고한다. 거듭 거절로 뺀 기록은 그대로 둔다(같은 보고는 또 거절된다).
			if s.st.Rang[i].Reported != reportedRejected {
				again(i, h)
			}
		case s.st.Rang[i].Outcome == ringDelivered || s.st.Rang[i].Outcome == ringUnknown:
			again(i, h) // 새 임대 - 그 값을 새 임대로 보고
		default:
			toRing = append(toRing, h) // failed 의 새 임대 - 새 관측 뒤라 다시 울린다
		}
	}
	s.mu.Unlock()
	if capped {
		s.room(1) // 경고만 - 용량이 비면 다음 회수가 되돌린다
	}
	if err := s.persist(true); err != nil {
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
	for sess := range s.ringAt {
		if _, ok := bySession[sess]; !ok {
			delete(s.ringAt, sess) // 그 세션의 울릴 시도가 없어졌다(보고됨 · 기한 · 철회) - 다음 것은 새로 잰다
		}
	}
	if len(toRing) == 0 || s.room(1) == 0 {
		return 0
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
		if wait := time.Until(s.ringDue(sess)); wait > 0 {
			later(wait)
			continue
		}
		delete(s.ringAt, sess)
		f, again := s.ringSession(scope.ctx, bySession[sess])
		failed = failed || f
		if again {
			later(max(time.Until(s.ringDue(sess)), time.Millisecond))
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

// ringSession 은 세션 하나의 울릴 시도 중 한 묶음을 울린다: 등록 찾기 → 묶음 접기 → 줄마다 (연결 → 등록 주인 대조 → 쓰기) 하고 기록.
// failed 는 한 줄이라도 failed 인지, again 은 다음 묶음으로 넘긴 몫(접기의 남은 몫 · 못 잰 등록 · 안 쓴 줄)이 있어 곧 다시 회수할지다(그
// 몫은 기록 없이 두어 다음 묶음의 때에 다시 접는다).
func (s *serverAgent) ringSession(ctx context.Context, held []heldAttempt) (failed, again bool) {
	held = s.liveHeld(held)
	if len(held) == 0 {
		return false, false
	}
	reg, why, err := s.findReg(held[0].Session, held[0].CC)
	if err != nil {
		return false, true // 폴더 잠금을 기한 안에 못 잡았다 - 울리지 않고 곧 다시 잰다
	}
	if why != "" {
		// 등록이 없어도 기록은 미보고 용량을 쓴다 - 든 만큼만 failed 로 기록하고 나머지는 기록 없이 둔다(서버에 임대로 남는다). 기록을 상태
		// 파일에 못 쓰면 보고하지 않는다(reportPending 이 쓰인 뒤에만 보낸다).
		n := s.room(len(held))
		for _, h := range held[:n] {
			s.record(h, ringFailed, why)
		}
		if n == 0 || s.persist(true) != nil {
			return false, false
		}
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
		if s.room(len(line.Attempts)) < len(line.Attempts) {
			return false, false // 이 줄의 시도를 다 기록할 용량이 없다 - 울리지 않는다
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
		// 줄마다 연결한 뒤 쓰기 직전에 등록 주인을 다시 잰다 - 묶음 도중 같은 소켓을 다른 세션이 차지했으면 그 줄은 쓰지 않는다.
		res, why := ringLine(ctx, s.k.Dial, reg.Socket, wire, deadline, s.stillOwner(reg))
		if res == ringUntried {
			return false, ctx.Err() == nil // 한 바이트도 안 썼다 - 보고하지 않는다(다시 잰다 · 서버가 기한 · 철회로 다시 고른다)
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

// ringDue 는 세션의 다음 묶음을 울릴 때다. 한 번 정하면 그 세션을 울릴 때까지 지킨다:
//   - 앞 묶음 끝 + BatchGap 이 아직 안 지났으면(한가하지 않음) 그 끝 - 그 사이 온 것 · 접기의 남은 몫은 모음 창 없이 그때 한 묶음으로 간다.
//   - 한가하면 지금 + Collect(모음 창) - 창 끝에 다시 회수해 그 사이 온 같은 세션의 근접 시도를 같은 묶음에 모은다. 묶음 사이 간격(5초)은
//     묶음과 묶음 사이에만 걸린다.
func (s *serverAgent) ringDue(session string) time.Time {
	if at, ok := s.ringAt[session]; ok {
		return at
	}
	end, ok := s.batchEnd[session]
	at := ringDueAt(time.Now(), end, ok, s.k.BatchGap, s.k.Collect)
	s.ringAt[session] = at
	return at
}

// ringDueAt 은 ringDue 의 규칙이다. 순수 함수다. end 는 그 세션의 앞 묶음 끝(hasEnd 가 거짓이면 없음)이다: end + gap 이 now 보다 뒤면
// (한가하지 않음) 그때 - 모음 창을 더하지 않는다. 아니면(한가함) now + collect 다.
func ringDueAt(now, end time.Time, hasEnd bool, gap, collect time.Duration) time.Time {
	if hasEnd && end.Add(gap).After(now) {
		return end.Add(gap)
	}
	return now.Add(collect)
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

// findReg 는 시도의 세션 · cc 로 받는 곳 등록을 찾는다(regFor). 폴더 잠금 아래에서 읽는다 - 훅의 등록 교체(새 등록 쓰기와 옛 등록 지우기,
// 같은 잠금 안)의 가운데를 안 읽는다. 그 경로의 소켓 객체가 등록과 다르면 stale_registration 이다. 폴더를 못 읽으면 not_local, 잠금을
// 기한 안에 못 잡으면 errDirLockBusy 다(울리지 않고 다음 회수에 다시 잰다).
func (s *serverAgent) findReg(session, cc string) (sessionReg, string, error) {
	var reg sessionReg
	why := model.WhyNotLocal
	err := withDirLock(s.regDir, regLockBudget, func() error {
		if regs, _, err := listRegs(s.regDir); err == nil {
			reg, why = regFor(regs, session, cc)
		}
		return nil
	})
	if errors.Is(err, errDirLockBusy) {
		return sessionReg{}, "", err
	}
	if err != nil {
		return sessionReg{}, model.WhyNotLocal, nil
	}
	if why != "" {
		return sessionReg{}, why, nil
	}
	if id, ok := sockIDAt(reg.Socket); !ok || reg.SockID == nil || id != *reg.SockID {
		return sessionReg{}, model.WhyStaleRegistration, nil
	}
	return reg, "", nil
}

// stillOwner 는 묶음을 시작할 때 고른 등록 reg 가 지금도 그 소켓의 주인인가를 줄마다 연결한 뒤 · 쓰기 직전에 잰다(ringLine 의 대조). 주인
// (cc · 소켓 · 객체 · 처음 등록한 차례)이 바뀌었거나 등록이 사라졌으면 failed stale_registration - 그 줄은 쓰지 않는다. 잠금을 못 잡으면
// 쓰지 않고 untried 다(기록 없이 다음 회수에 다시 잰다).
func (s *serverAgent) stillOwner(reg sessionReg) ringCheck {
	return func() (string, string) {
		cur, why, err := s.findReg(reg.FdSession, reg.CC)
		switch {
		case err != nil:
			return ringUntried, ""
		case why != "" || cur.regOwner() != reg.regOwner():
			return ringFailed, model.WhyStaleRegistration
		}
		return "", ""
	}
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
	s.recGen++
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

// room 은 n 건을 더 기록해도 미보고가 발송 용량(UnreportedCap)을 안 넘는 만큼이다(0~n). 모자라면 새 기록을 멈추고 보고부터 한다(status
// 경고). 결과 종류(울림 · 등록 없음 · 다시 보고)와 관계없이 미보고를 늘리는 기록은 이것을 먼저 거친다 - 기록하는 고루틴은 시도 처리 하나라
// 잰 뒤 기록까지 미보고를 늘리는 다른 쓰기가 끼지 않는다.
func (s *serverAgent) room(n int) int {
	s.mu.Lock()
	unreported := s.unreportedLocked()
	s.mu.Unlock()
	left := max(s.k.UnreportedCap-unreported, 0)
	if left >= n {
		return n
	}
	s.warnOnce("cap_unreported", fmt.Sprintf("미보고 기록이 %d 건이라 새 울림을 멈추고 보고부터 한다", unreported))
	return left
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

// reportStep 은 알림 하나의 보고 결과다(report 의 값).
type reportStep int

const (
	reportNext  reportStep = iota // 이 묶음은 끝났다(받음 · 끝 표지 · 영구 소멸) - 다음으로
	reportLater                   // 이 알림만 안 됐다(확정 거절 · 확인 못 함) - 다음 알림으로 넘어가고 백오프 뒤 다시
	reportHalt                    // 일시 실패 · 밀려남 · 멈춤 - 이번 보고 차례를 멈춘다
)

// reportPending 은 미보고 기록을 알림마다 16 개씩 보고하고, 다음 보고 차례까지의 대기를 돌려준다(없으면 0 - 시도 루프가 그 대기 뒤 깨운다).
//
//   - 기록이 상태 파일에 다 쓰였을 때만 보고한다(기록 → 보고). 못 쓰면 백오프 뒤 다시 쓴다.
//   - 일시 실패(전송 · 5xx · 429 · 앞단 4xx)는 서버 전체의 사정이라 이번 차례를 멈추고 백오프한다(429 · 503 의 Retry-After 를 지킨다).
//   - 한 알림의 확정 거절 · 확인 못 함은 그 알림만 남기고 다음 알림으로 넘어간다 - 맨 앞 기록 하나가 뒤 알림의 보고를 막지 않는다.
func (s *serverAgent) reportPending(ctx context.Context) time.Duration {
	s.mu.Lock()
	if !s.charged || s.unreportedLocked() == 0 {
		s.mu.Unlock()
		return 0
	}
	if wait := time.Until(s.reportWait); wait > 0 {
		s.mu.Unlock()
		return wait
	}
	unsaved := s.recGen > s.savedGen
	s.mu.Unlock()
	if unsaved && s.persist(true) != nil {
		return s.reportBackoff(agentReply{})
	}
	s.mu.Lock()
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
	later := false
	for _, n := range notes {
		recs := byNote[n]
		for len(recs) > 0 {
			k := min(len(recs), model.AttemptReportMax)
			switch s.report(ctx, n, recs[:k]) {
			case reportHalt:
				s.mu.Lock()
				wait := time.Until(s.reportWait)
				s.mu.Unlock()
				return max(wait, time.Millisecond) // 남은 기록이 있다 - 0 이면 아무도 다시 안 깨운다
			case reportLater:
				later = true
			}
			recs = recs[k:]
		}
	}
	if later {
		return s.reportBackoff(agentReply{})
	}
	s.mu.Lock()
	s.reportFails = 0
	s.mu.Unlock()
	return 0
}

// reportRejectMax 는 같은 기록의 보고가 제품의 확정 거절(4xx 오류 본문)을 받는 횟수의 상한이다. 한 번의 거절은 경합(점유가 바뀐 직후 ·
// 서버 판올림 중)일 수 있어 백오프 뒤 두 번 더 보내 보고, 세 번 다 거절이면 이 서버가 그 기록을 받지 않는 것이다 - 끝 표지(rejected)로
// 빼 미보고 용량을 영원히 쥐지 않게 한다.
const reportRejectMax = 3

// report 는 알림 하나의 시도 결과 묶음을 보고한다. 항목마다 그 시도의 임대와 논리 키(알림 created_at · 회차 · 세션)를 기록 그대로 싣는다 -
// 서버가 지금 행과 맞대 어긋나면 stale 로 돌려준다(덤프 복원 뒤 같은 번호의 새 행을 옛 결과로 닫지 않는다).
func (s *serverAgent) report(ctx context.Context, note int64, recs []rangRecord) reportStep {
	s.mu.Lock()
	gen := s.gen
	s.mu.Unlock()
	items := make([]model.AttemptReportItem, len(recs))
	for i, r := range recs {
		items[i] = model.AttemptReportItem{ID: r.Attempt, Gen: r.Gen, Lease: r.Lease, CreatedAt: r.CreatedAt, Round: r.Round, Session: r.Session,
			Outcome: r.Outcome, Why: r.Why}
	}
	path := "/api/v1/notifications/" + strconv.FormatInt(note, 10) + "/delivered"
	rep, err := s.call(ctx, http.MethodPost, path, model.AttemptReport{Agent: s.r.id, Gen: gen, Attempts: items})
	if err != nil {
		s.reportBackoff(agentReply{})
		return reportHalt
	}
	v := s.verdict(rep)
	switch {
	case v == judge.AgentOK:
		var res model.AttemptReportResults
		if json.Unmarshal(rep.Body, &res) != nil {
			s.reportBackoff(rep)
			return reportHalt
		}
		// settled · unchanged · stale 모두 서버가 받은 것이다. stale 은 그 결과가 지금 행의 것이 아니라는 뜻이라(옛 임대 · 덤프 복원 뒤
		// 다른 논리 키) 그 기록은 끝내고, 지금 행은 회수가 새 임대 · 새 논리 키로 다시 준다(새 논리 키면 다시 운다).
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
		return reportNext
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
		switch len(rest) {
		case 0:
			return reportNext
		case len(recs): // 본문이 아무것도 안 지목했다 - 같은 묶음을 곧 되풀이하지 않고 확정 거절로 센다
			s.rejectReports(recs, rep.Code)
			return reportLater
		}
		return s.report(ctx, note, rest)
	case v == judge.AgentRecharge:
		s.recharge()
		return reportHalt
	case rep.Status == http.StatusNotFound && rep.Kind == judge.BodyFdError && rep.Code == "not_found":
		if len(recs) > 1 {
			step := reportNext
			for _, r := range recs {
				switch s.report(ctx, note, []rangRecord{r}) {
				case reportHalt:
					return reportHalt
				case reportLater:
					step = reportLater
				}
			}
			return step
		}
		return s.confirmGone(ctx, recs[0])
	case s.stopFor(v, rep.Code):
		return reportHalt
	case reportRefused(rep):
		s.log.Warn("fd agent: 보고가 거절됐다", "status", rep.Status, "code", clip(rep.Code, 40))
		s.rejectReports(recs, rep.Code)
		return reportLater
	}
	s.log.Warn("fd agent: 보고를 못 했다 - 백오프 뒤 다시", "status", rep.Status, "code", clip(rep.Code, 40))
	s.reportBackoff(rep)
	return reportHalt
}

// reportRefused 는 보고 응답이 그 묶음에 대한 제품의 확정 거절인가다 - 제품 오류 본문의 400 · 404 · 409 · 410 · 413 · 422(본문 꼴 · 대상의
// 거절). 401 · 403 은 자격 · 권한(계정 · 기기 전체의 사정), 408 · 429 · 5xx 와 제품 꼴 아닌 응답(앞단)은 일시 실패다.
func reportRefused(rep agentReply) bool {
	if rep.Kind != judge.BodyFdError {
		return false
	}
	switch rep.Status {
	case http.StatusBadRequest, http.StatusNotFound, http.StatusConflict, http.StatusGone, http.StatusRequestEntityTooLarge,
		http.StatusUnprocessableEntity:
		return true
	}
	return false
}

// rejectReports 는 제품이 확정 거절한 보고의 기록마다 거절 수를 하나 올리고, reportRejectMax 에 닿은 기록은 끝 표지(rejected)로 뺀다.
func (s *serverAgent) rejectReports(recs []rangRecord, code string) {
	ended := 0
	s.mu.Lock()
	for _, r := range recs {
		if i := s.sameRecordLocked(r); i >= 0 {
			s.st.Rang[i].Rejects++
			if s.st.Rang[i].Rejects >= reportRejectMax {
				s.st.Rang[i].Reported = reportedRejected
				ended++
			}
		}
	}
	s.trimLocked()
	s.mu.Unlock()
	if ended > 0 {
		s.log.Warn("fd agent: 보고가 거듭 거절된 기록을 뺐다", "count", ended, "code", clip(code, 40))
	}
	s.persist(false)
}

// confirmGone 은 하나짜리 404 를 같은 토큰의 알림 조회로 확인한다. 제품 404 not_found(알림이 사라짐) 또는 제품 응답의 notification.id 가
// 그 알림 번호인 200(알림은 있고 그 시도는 내 것이 아님)만 영구 소멸(gone)의 증거다. 그 밖의 200(앞단 안내 HTML · 다른 알림의 본문 · 꼴
// 틀림)은 그 알림만 미보고로 두고 다음 알림으로 넘어가며, 401 · 403 · 5xx · 끊김 · 제품 꼴 아닌 404 는 일시 실패로 백오프한다.
func (s *serverAgent) confirmGone(ctx context.Context, r rangRecord) reportStep {
	rep, err := s.call(ctx, http.MethodGet, "/api/v1/notifications/"+strconv.FormatInt(r.Notification, 10), nil)
	switch {
	case err != nil:
		s.reportBackoff(agentReply{})
		return reportHalt
	case rep.Status == http.StatusNotFound && rep.Kind == judge.BodyFdError && rep.Code == "not_found":
	case rep.Status == http.StatusOK:
		if !sameNotification(rep.Body, r.Notification) {
			s.log.Warn("fd agent: 알림 조회가 그 알림의 본문이 아니다 - 미보고로 둔다", "notification", r.Notification)
			return reportLater
		}
	default:
		s.reportBackoff(rep)
		return reportHalt
	}
	stamp := s.stamp()
	s.mu.Lock()
	if i := s.sameRecordLocked(r); i >= 0 && s.st.Rang[i].Reported == reportedNo {
		s.st.Rang[i].Reported, s.st.Rang[i].GoneAt = reportedGone, stamp
	}
	s.trimLocked()
	s.mu.Unlock()
	s.persist(false)
	return reportNext
}

// sameNotification 은 알림 조회 200 의 본문이 제품 응답({"notification":{"id":…}})이고 그 id 가 want 인가다. 순수 함수다.
func sameNotification(body []byte, want int64) bool {
	var v struct {
		Notification *struct {
			ID int64 `json:"id"`
		} `json:"notification"`
	}
	return json.Unmarshal(body, &v) == nil && v.Notification != nil && v.Notification.ID == want
}

// reportBackoff 는 다음 보고 차례를 미루고 그 대기를 돌려준다 - 429 · 503 에 Retry-After 가 있으면 그만큼(+ 지터, 줄이지 않는다), 아니면
// 잇단 실패 수의 백오프다. 시도 루프가 그 대기 뒤 깨어 다시 보고한다(조용한 기기에서도 5분 주기를 기다리지 않는다).
func (s *serverAgent) reportBackoff(rep agentReply) time.Duration {
	in := judge.BackoffIn{Retry: s.k.FirstRetry}
	if rep.HasRA && (rep.Status == http.StatusTooManyRequests || rep.Status == http.StatusServiceUnavailable) {
		in.RetryAfter = rep.RetryAfter
	}
	s.mu.Lock()
	s.reportFails++
	in.Fails = s.reportFails
	s.mu.Unlock()
	wait := s.k.Backoff(in)
	s.mu.Lock()
	s.reportWait = time.Now().Add(wait)
	s.mu.Unlock()
	return wait
}

// markReported 는 recs 가운데 to 가 빈 글이 아닌 것의 보고 상태를 바꾼다(같은 임대의 기록만 - 그 사이 다시 울려 바뀐 기록은 안 건드린다).
func (s *serverAgent) markReported(recs []rangRecord, to func(rangRecord) string) {
	s.mu.Lock()
	for _, r := range recs {
		v := to(r)
		if v == "" {
			continue
		}
		if i := s.sameRecordLocked(r); i >= 0 {
			s.st.Rang[i].Reported = v
		}
	}
	s.trimLocked()
	s.mu.Unlock()
	s.persist(false)
}

// sameRecordLocked 는 r 과 같은 기록(같은 시도 · 같은 임대 · 같은 울린 때)의 자리다. 그 사이 다시 울려 바뀌었으면 -1 이다.
func (s *serverAgent) sameRecordLocked(r rangRecord) int {
	if i := s.recordIndexLocked(r.Attempt); i >= 0 && s.st.Rang[i].Gen == r.Gen && s.st.Rang[i].Lease == r.Lease && s.st.Rang[i].RangAt == r.RangAt {
		return i
	}
	return -1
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

// unackedRecent 는 상태 파일에 남기는 미확인 알림 수다. unackedPagesMax 는 맞추기 한 번에 읽는 쪽 상한이다(쪽당 200).
const (
	unackedRecent   = 50
	unackedPagesMax = 1000
)

// reconcileUnacked 는 미확인 목록을 more = false 까지 읽어 수와 최근 50 개를 상태 파일에 남긴다. 울리지 않는다. 끝까지 못 읽었으면(쪽 상한 ·
// more 인데 다음 자리 없음 · 실패) 완료(수 · 잰 때)를 쓰지 않는다 - 덜 읽은 수가 맞춘 수처럼 보이지 않게.
func (s *serverAgent) reconcileUnacked(ctx context.Context) {
	var notes []unackedNote
	count := -1
	before := int64(0)
	for page := 0; ; page++ {
		if page == unackedPagesMax {
			s.log.Warn("fd agent: 미확인 목록을 쪽 상한까지 읽고도 끝나지 않았다 - 완료로 적지 않는다", "pages", page)
			return
		}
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
		if !list.More {
			break
		}
		if list.Next <= 0 {
			s.log.Debug("fd agent: 미확인 목록이 더 있다는데 다음 자리가 없다 - 완료로 적지 않는다")
			return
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

// agentStatus 는 `fd agent status` 다. 머리에 켜짐 · 꺼짐과 서비스의 사정(agentHealthLines - doctor 와 같은 줄), 켜졌으면 서버마다 한 줄.
// 꺼졌으면 종료 1.
func agentStatus(env func(string) (string, bool), root string, out io.Writer) int {
	f := observeAgentHealth(context.Background(), env, false)
	for i, l := range agentHealthLines(f) {
		prefix := ""
		if i > 0 {
			prefix = "  "
		}
		if l.Warn && i > 0 {
			prefix = "  ! "
		}
		fmt.Fprintln(out, prefix+l.Text)
	}
	if !f.Running {
		return 1
	}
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
		fmt.Fprintln(out, "    "+agentObsLine(st.Live.Obs, time.Now()))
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
