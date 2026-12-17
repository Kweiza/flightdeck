package main

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync/atomic"
	"time"

	"github.com/kweiza/flightdeck/internal/observe"
	"github.com/kweiza/flightdeck/internal/service"
)

// 관측의 꽂개 둘(설계 「요청 전 동기 관측」 · 「훅 찌르기」). 둘 다 자동 관측이다 - 켜기 스위치(기본 꺼짐)와 플랫폼(obsAutoPlatform)이
// 맨 앞이다.
//
//   - 요청 전 동기 관측: Client.Write 맨 앞(observeBefore). 표(writeObserveTrigger)에 든 쓰기만, 요청의 대상 프로젝트 · 목적지가 관측
//     대상(세션 단서의 프로젝트 · 목적지)과 같을 때만. 입구에서 부모 기한을 먼저 재고 첫 시각 기준 **절대** 종료 시각을 정한다 - 그 시각이
//     지나면 관측이 어디서 멈췄든(느린 파일 체계 포함) 원래 요청으로 간다. 실패 · 건너뜀은 원래 요청에 영향이 없다.
//   - 훅 찌르기(pokeObserve): 파일만 읽고 예약 파일 하나를 잠금 안에서 쓴 뒤 분리 자식을 띄운다. git · HTTP · 관측 상태 쓰기 0.

// writeObserveTrigger 는 Client.Write 의 명령 → 요청 전 관측 계기다. 빈 글은 「관측하지 않음」이다. **모든 쓰기 명령이 이 표에 있어야
// 한다** - 표 밖 명령은 관측하지 않지만, 새 명령이 결정 없이 빠지지 않게 시험(observe_seam_test.go)이 소스의 Write 호출 전부와 맞댄다.
var writeObserveTrigger = map[string]string{
	"pick":         "cmd:pick",
	"finish":       "cmd:finish",
	CmdLandAcquire: "cmd:land",
	CmdLandReport:  "cmd:land-report",
	CmdProjectSub:  "cmd:project-sub",

	"beat": "", "note": "", "add": "", "alloc": "",
	CmdLandLeave: "", CmdLaneRelease: "", CmdClaimRelease: "", CmdClaimLeave: "", CmdProjectRemove: "", CmdMove: "",
	CmdAfterCut: "", CmdLabel: "", CmdPrescriptions: "", CmdAmend: "", CmdAssign: "", CmdProjectSubPin: "", CmdParent: "",
	CmdInbox: "", CmdProjectRegister: "", // 등록은 관측을 안 탄다(관측 클라이언트에 안 꽂힌 서버 항목 클라이언트로 간다 - clientForServer)
}

const (
	syncObsMax      = 3 * time.Second // 요청 전 관측의 하위 기한 상한
	syncObsReserve  = 5 * time.Second // 부모 기한에서 원래 요청 몫으로 남길 것
	syncObsMinLeft  = 8 * time.Second // 부모 기한의 남은 몫이 이보다 적으면 관측하지 않는다
	syncObsLockWait = 500 * time.Millisecond
	syncObsGrace    = 250 * time.Millisecond // 종료 시각 뒤 취소된 관측이 결과를 적고 끝나기를 기다리는 유예(멈춘 파일 체계면 안 기다리고 간다)
)

// syncObsBudget 은 요청 전 관측의 하위 기한이다. 순수 함수다. 부모에 기한이 있으면 남은 몫이 8초 이상일 때만 min(3초, 남은 몫 - 5초),
// 없으면 3초. ok 가 거짓이면 관측하지 않는다.
func syncObsBudget(ctx context.Context, now time.Time) (time.Duration, bool) {
	dl, ok := ctx.Deadline()
	if !ok {
		return syncObsMax, true
	}
	left := dl.Sub(now)
	if left < syncObsMinLeft {
		return 0, false
	}
	return min(syncObsMax, left-syncObsReserve), true
}

// observeTargetProject 는 쓰기 요청이 겨누는 프로젝트다(형식별 추출). 순수 함수다. 모르면 빈 글(관측하지 않는다).
func observeTargetProject(cmd, path string, body any) string {
	switch b := body.(type) {
	case claimReq:
		return b.Project
	case takeReq:
		return b.Project
	case finishReq:
		return b.Project
	case landReq:
		return b.Project
	}
	if cmd == CmdProjectSub {
		return subprojectsTarget(path)
	}
	return ""
}

type noSyncObserveKey struct{}

// WithoutSync 는 요청 전 관측을 건너뛰는 ctx 다(fd lane wait 의 둘째 취득부터 - 폴링이 관측을 되풀이하지 않게).
func WithoutSync(ctx context.Context) context.Context {
	return context.WithValue(ctx, noSyncObserveKey{}, true)
}

// obsQuietSkips 는 사람 CLI 에도 말하지 않는 건너뜀이다 - 관측을 쓰지 않는 사람(끔 · 덮어쓰기 · 토큰 없음 · 세션 전)과 정상 문턱(방금
// 올림 · 방금 시도)에 소음을 내지 않는다.
var obsQuietSkips = map[observe.Skip]bool{observe.SkipOff: true, observe.SkipEnvOverride: true, observe.SkipNoDeviceToken: true,
	observe.SkipNoSessionHint: true, observe.SkipFresh: true, observe.SkipRecentAttempt: true}

// wireClient 는 App 이 짓는 클라이언트에 꽂개를 꽂는다(첨부 바꾸기 + 요청 전 관측). newApp · bindProject 가 부른다. 관측은 그 클라이언트
// c 의 목적지와 맞댄다.
func (a *App) wireClient(c *Client) {
	a.wireAttach(c)
	c.observe = func(ctx context.Context, cmd, path string, body any) { a.observeBefore(ctx, c, cmd, path, body) }
}

// obsSaid 는 동기 관측 하나의 결과 - 사람 CLI 에 한 줄 낼 것(say 가 거짓이면 침묵).
type obsSaid struct {
	r   observe.Result
	t   observe.Target
	say bool
}

// observeBefore 는 요청 전 동기 관측이다(Client.Write 맨 앞). 이 클라이언트를 고른 저장소(cliRepo)가 대상이다. 순서: 표 · 플랫폼 →
// **부모 기한**(입구 시각 하나로 재고 절대 종료 시각을 정한다) → 그 기한 안의 고루틴에서 재료 읽기 · 대상 판정 · 미리 보기(Peek) · Once →
// 끝나거나 종료 시각(+ 짧은 유예)이 지나면 원래 요청으로. 종료 시각이 지나 버려 둔 관측은 기한이 끝난 ctx 라 git · HTTP · 상태 쓰기를 더
// 하지 않고(Once 가 잠금 앞에서 기한을 본다), 출력도 내지 않는다.
//
// 기한 때문에 못 한 관측도 장부에는 빠짐 한 줄로 남는다(D3 의 분모 · 분자 - 예산이 가장 모자란 요청이 둘 다에서 사라지지 않게). 부모 기한이
// 모자라면 끝난 기한으로 같은 몸통(syncObserve)을 돌려 대상 판정 · 미리 보기만 하고(대상이면 Once 가 기한 끝 한 줄), 유예만큼만 기다린다.
// 유예가 지나도록 대상을 못 정했으면(재료 읽기가 멎었다) 여기서 대상 미확인 한 줄을 적는다. 한 요청의 줄은 하나다 - 대상을 정한 몸통과 기다림을
// 접은 여기가 claim 하나를 다퉈 이긴 쪽만 적는다(늦게 풀린 몸통은 아무것도 쓰지 않고 끝난다).
func (a *App) observeBefore(ctx context.Context, c *Client, cmd, path string, body any) {
	trigger := writeObserveTrigger[cmd]
	if trigger == "" || !obsAutoPlatform || ctx.Value(noSyncObserveKey{}) != nil {
		return
	}
	want := observeTargetProject(cmd, path, body)
	if want == "" {
		return
	}
	start := time.Now()
	cliDest, _ := AttachDest(c.URL)
	budget, ok := syncObsBudget(ctx, start)
	if !ok {
		budget = 0 // 관측할 몫이 없다 - 끝난 기한으로 대상 판정만 하고 기한 빠짐을 남긴다
	}
	octx, cancel := context.WithDeadline(ctx, start.Add(budget))
	defer cancel()
	var claim atomic.Bool
	out := make(chan obsSaid, 1)
	go func() { out <- a.syncObserve(octx, start, trigger, want, cliDest, &claim) }()
	select {
	case s := <-out:
		if s.say {
			a.obsSay(s.r, s.t)
		}
		return
	case <-octx.Done():
	}
	select {
	case <-out:
	case <-time.After(syncObsGrace):
		if claim.CompareAndSwap(false, true) {
			a.obsLedgerUnconfirmed(start, trigger, want, cliDest)
		}
	}
}

// syncObserve 는 요청 전 관측의 몸통이다(observeBefore 의 기한 안 고루틴 - 기한이 이미 끝났어도 대상 판정 · 미리 보기는 끝까지 해 기한
// 빠짐을 Once 가 장부에 적게 한다). 대상을 정한 뒤 claim 을 잡는다 - 부르는 쪽이 먼저 잡았으면(기다림을 접고 미확인 한 줄을 적었다) 아무것도
// 쓰지 않고 끝난다.
func (a *App) syncObserve(ctx context.Context, now time.Time, trigger, want, cliDest string, claim *atomic.Bool) obsSaid {
	load := a.obsLoadPlan
	if load == nil {
		load = loadObsPlan
	}
	p := load(a.env, homeDir(a.env), a.cliRepo, now, observe.KindSync)
	t, skip, claimed := observe.JudgeTarget(p.In)
	if skip != "" {
		return obsSaid{observe.Result{Outcome: observe.ResSkipped, Skip: skip, Claimed: claimed}, t, true}
	}
	if t.Project != want || t.Dest != cliDest || !claim.CompareAndSwap(false, true) {
		return obsSaid{}
	}
	if s := gateObs(p.Root, t, observe.KindSync, false, trigger, now, a.log); s != "" {
		return obsSaid{observe.Result{Outcome: observe.ResSkipped, Skip: s}, t, true}
	}
	r := onceObs(ctx, p, t, a.env, trigger, observe.Options{Kind: observe.KindSync, LockWait: syncObsLockWait}, a.log, obsHow{})
	return obsSaid{r, t, !r.Sent()}
}

// obsLedgerUnconfirmed 는 대상을 정하기 전에 기다림을 접은 요청 전 관측의 장부 한 줄이다(observe.SkipUnconfirmed - 이 저장소 · 요청의
// 프로젝트 · 목적지 좌표로). 대상 판정을 못 했으니 켜기 스위치는 떼어 낸 쓰기 안에서 본다 - 꺼졌으면 적지 않고(꺼짐 뒤 obs/ 쓰기 0), 멎은
// 파일 체계가 원래 요청을 obsLedgerWait 넘게 붙들지 않는다. 환경 덮어쓰기면 적지 않는다.
func (a *App) obsLedgerUnconfirmed(now time.Time, trigger, want, cliDest string) {
	if cliDest == "" || obsEnvOverride(a.env) {
		return
	}
	get := envGetter(a.env)
	write := func(root, destKey string, l observe.LedgerLine) error {
		if on, _ := observe.AutoSource(root, get); !on {
			return nil
		}
		return obsLedgerAppend(root, destKey, l)
	}
	obsLedgerPut(obsRoot(a.env, homeDir(a.env)), observe.DestKey(cliDest), write,
		observe.SkipLine(observe.KindSync, trigger, observe.LedgerRepoKey(a.cliRepo), want, observe.SkipUnconfirmed, now), a.log)
}

// obsSay 는 사람 CLI 에만 stderr 한 줄을 낸다(MCP · 훅은 침묵 - 로그는 Once 가 남긴다).
func (a *App) obsSay(r observe.Result, t observe.Target) {
	if a.obsHuman == nil || obsQuietSkips[r.Skip] {
		return
	}
	fmt.Fprintf(a.obsHuman, "fd: %s\n", renderObs(t, r))
}

// peekObs 는 cmd/fd 의 모든 잠금 없는 Gate 재료 읽기다(요청 전 관측 · fd agent 의 미리 보기). 시험이 부름 수를 센다(훅의 넘김 갈래는
// 이것도 훅 예약도 부르지 않는다).
var peekObs = observe.LoadGate

// gateObs 는 Once 앞의 잠금 없는 Gate 미리 보기다(요청 전 관측 · fd agent). 건너뛰면 장부에 한 줄 남긴다 - cmd/fd 에서 observe.Gate 를
// 부르는 자리는 이것 하나다(감사 시험).
func gateObs(root string, t observe.Target, k observe.Kind, recheck bool, trigger string, now time.Time, log *slog.Logger) observe.Skip {
	s := observe.Gate(peekObs(root, t, k, recheck, now))
	if s != "" {
		obsLedgerSkip(root, t.DestKey, observe.LedgerRepoKey(t.CommonDir), t.Project, k, trigger, s, now, log)
	}
	return s
}

// obsLedgerAppend 는 cmd/fd 가 Once 밖에서 장부 줄을 쓰는 한 자리다(막지 않는 쓰기 observe.LedgerWriter 의 몸통 · agent send 줄 - 시험이
// 멎는 writer 를 넣는다, 운영은 observe.AppendLedger).
var obsLedgerAppend = observe.AppendLedger

// obsLedgerWait 는 Once 밖 갈래의 장부 한 줄을 기다리는 상한이다 - 장부 파일 체계가 멎어도 훅 반환 · 요청 전 관측 · agent 시도가 이보다
// 오래 서지 않는다(그 줄은 떼어 낸 쓰기가 풀리면 마저 쓴다).
const obsLedgerWait = 250 * time.Millisecond

// obsLedgerSkip 은 Once 밖에서 끝난 관측 갈래(미리 보기 · 훅 예약 · agent 대상 재판정)의 장부 한 줄이다 - Once 안의 반환은 Once 가
// 적는다. 꺼짐 · 환경 덮어쓰기는 적지 않는다(observe.LedgeredSkip - Once 와 같은 술어). 쓰기는 떼어 내 obsLedgerWait 까지만 기다리고,
// 실패는 사유 코드 로그뿐이다(관측 · 원래 요청에 영향 없음 - 잃은 줄은 그 목적지의 다음 줄 lost 칸으로 간다).
func obsLedgerSkip(root, destKey, rk, project string, k observe.Kind, trigger string, skip observe.Skip, now time.Time, log *slog.Logger) {
	if !observe.LedgeredSkip(skip) {
		return
	}
	obsLedgerPut(root, destKey, obsLedgerAppend, observe.SkipLine(k, trigger, rk, project, skip, now), log)
}

// obsLedgerPut 은 Once 밖 장부 한 줄의 기한 있는 비차단 쓰기다: 떼어 낸 쓰기(observe.LedgerWriter)에 맡기고 obsLedgerWait 까지만 기다린다.
func obsLedgerPut(root, destKey string, write func(root, destKey string, l observe.LedgerLine) error, l observe.LedgerLine, log *slog.Logger) {
	w := observe.NewLedgerWriter(root, destKey, write)
	w.Put(l)
	if !w.Close(obsLedgerWait) {
		log.Debug("관측 장부 쓰기를 두고 간다", "reason", "ledger_write_slow")
	}
}

// pokeObs 는 훅 예약(observe.Poke - 안에서 상태를 읽어 Gate 를 잰다)이다. 시험이 부름 수를 센다.
var pokeObs = observe.Poke

// 훅 예약 갈래의 장부 전용 사유(Once 의 사유가 아니다).
const (
	skipPokeFailed  observe.Skip = "poke_failed"  // 예약 파일을 못 썼다
	skipSpawnFailed observe.Skip = "spawn_failed" // 관측 자식을 못 띄웠다
)

// pokeObserve 는 훅 찌르기다: 플랫폼 → 켜기 스위치 · 대상 판정(파일만) → fd agent 넘기기(맥박) → 예약(poke.lock 비대기 · 60초 간격 · Gate -
// 프로젝트 없음 · 물러섬 · 음성 능력 · git 예산을 자식 전에) → 분리 자식. 훅은 자식을 기다리지 않는다.
//
// 넘기기: 이 상태 폴더의 fd agent 가 이 저장소를 맡았으면(맥박 serving · pending) 깨움 파일 하나만 쓰고 끝낸다 - 관측 상태 · 예약 파일은
// 부르지도 읽지도 않는다. 다른 실행이 이 기기를 쥐었으면(elsewhere) 아무것도 안 한다. 맥박이 없거나 낡았거나 못 잰 것이면 지금처럼 자식이다.
func (a *App) pokeObserve(trigger string) {
	if !obsAutoPlatform {
		return
	}
	now := time.Now()
	p := loadObsPlan(a.env, homeDir(a.env), a.cliRepo, now, observe.KindHook)
	t, skip, _ := observe.JudgeTarget(p.In)
	if skip != "" {
		return
	}
	state := agentRoot(a.env, homeDir(a.env))
	b, ok := readBeat(state, t.Dest, t.ServerName)
	// 판정 시각은 맥박을 읽은 **뒤**의 시각이다 - 위 now 와 읽기 사이에 agent 가 새로 쓴 맥박이 「미래」로 읽혀 자식으로 가지 않게.
	switch observe.JudgeHand(b, ok, t, time.Now()) {
	case observe.HandNone:
		return
	case observe.HandWake:
		if err := writeWake(state, t, now); err == nil {
			return
		}
		a.log.Debug("관측 깨움을 못 적었다 - 자식으로 간다", "reason", "wake_write_failed")
	}
	rk := observe.LedgerRepoKey(t.CommonDir)
	if s, err := pokeObs(p.Root, t, now); err != nil || s != "" {
		if err != nil {
			a.log.Debug("관측 찌르기 예약 실패", "reason", "poke_write_failed")
			s = skipPokeFailed
		}
		obsLedgerSkip(p.Root, t.DestKey, rk, t.Project, observe.KindHook, trigger, s, now, a.log)
		return
	}
	spawn := a.obsSpawn
	if spawn == nil {
		spawn = spawnObserveChild
	}
	if err := spawn([]string{"observe", "--background", "--trigger", trigger, "--common-dir", t.CommonDir}); err != nil {
		a.log.Warn("관측 자식을 못 띄웠다", "reason", "spawn_failed")
		obsLedgerSkip(p.Root, t.DestKey, rk, t.Project, observe.KindHook, trigger, skipSpawnFailed, now, a.log)
	}
}

// rememberSessionHint 는 서버에서 새로 받은 세션 열기 응답을 이 저장소의 세션 단서로 남긴다(observe.RefreshHint). 관측은 이 단서의
// 좌표(서버가 채택한 프로젝트 · 기본 브랜치, 세션을 연 목적지 - 기준 경로까지, 그때의 디렉토리 정체)만 쓴다. 이 클라이언트를 고른
// 저장소의 세션이 아니거나(MCP 가 다른 좌표로 연 세션) 환경 덮어쓰기로 간 요청이면 남기지 않는다. 자동 관측이 꺼져 있어도 남긴다 -
// 켠 뒤(또는 사람 fd observe 가) 세션을 다시 열지 않고 쓸 수 있게.
func (a *App) rememberSessionHint(in openReq, res service.SessionResult) {
	if strings.TrimSpace(a.cliRepo) == "" || strings.TrimSpace(res.Project.ID) == "" || in.ProjectPath != a.proj.Path ||
		obsEnvOverride(a.env) {
		return
	}
	dest, ok := AttachDest(a.cli.URL)
	if !ok {
		return
	}
	h := observe.Hint{Dest: dest, CommonDir: a.cliRepo, DirID: observe.DirIdentity(a.cliRepo), Project: res.Project.ID,
		DefaultBranch: res.Project.DefaultBranch, MainPath: in.ProjectPath}
	if err := observe.RefreshHint(obsRoot(a.env, homeDir(a.env)), h, time.Now()); err != nil {
		a.log.Debug("세션 단서를 못 남겼다", "reason", "hint_write_failed")
	}
}
