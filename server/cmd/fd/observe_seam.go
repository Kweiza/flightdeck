package main

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/kweiza/flightdeck/internal/observe"
	"github.com/kweiza/flightdeck/internal/service"
)

// 관측의 꽂개 둘(설계 「요청 전 동기 관측」 · 「훅 찌르기」).
//
//   - 요청 전 동기 관측: Client.Write 맨 앞(observeBefore). 표(writeObserveTrigger)에 든 쓰기만, 요청의 대상 프로젝트가 관측 대상(세션
//     단서의 프로젝트)과 같을 때만, 부모 기한을 줄이지도 늘리지도 않는 하위 기한으로. 실패 · 건너뜀은 원래 요청에 영향이 없다.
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
	CmdInbox: "",
}

const (
	syncObsMax      = 3 * time.Second  // 요청 전 관측의 하위 기한 상한
	syncObsReserve  = 5 * time.Second  // 부모 기한에서 원래 요청 몫으로 남길 것
	syncObsMinLeft  = 8 * time.Second  // 부모 기한의 남은 몫이 이보다 적으면 관측하지 않는다
	syncObsOnceEach = 30 * time.Second // 한 프로세스에서 같은 대상은 이 안에 한 번
	syncObsLockWait = 500 * time.Millisecond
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

// obsQuietSkips 는 사람 CLI 에도 말하지 않는 건너뜀이다 - 관측을 쓰지 않는 사람(끔 · 덮어쓰기 · 토큰 없음 · 세션 전)에게 소음을 내지 않는다.
var obsQuietSkips = map[observe.Skip]bool{observe.SkipOff: true, observe.SkipEnvOverride: true, observe.SkipNoDeviceToken: true,
	observe.SkipNoSessionHint: true}

// wireClient 는 App 이 짓는 클라이언트에 꽂개를 꽂는다(첨부 바꾸기 + 요청 전 관측). newApp · bindProject 가 부른다.
func (a *App) wireClient(c *Client) {
	a.wireAttach(c)
	c.observe = a.observeBefore
}

// observeBefore 는 요청 전 동기 관측이다(Client.Write 맨 앞). 이 클라이언트를 고른 저장소(cliRepo)가 대상이다.
func (a *App) observeBefore(ctx context.Context, cmd, path string, body any) {
	trigger := writeObserveTrigger[cmd]
	if trigger == "" || ctx.Value(noSyncObserveKey{}) != nil {
		return
	}
	now := time.Now()
	p := loadObsPlan(a.env, homeDir(a.env), a.cliRepo, now)
	t, skip, claimed := observe.JudgeTarget(p.In)
	if skip != "" {
		a.obsSay(observe.Result{Outcome: observe.ResSkipped, Skip: skip, Claimed: claimed}, t)
		return
	}
	if want := observeTargetProject(cmd, path, body); want == "" || want != t.Project {
		return
	}
	budget, ok := syncObsBudget(ctx, now)
	if !ok || !a.obsFirstIn(t, now) {
		return
	}
	octx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	r := onceObs(octx, p, t, a.env, trigger, observe.Options{LockWait: syncObsLockWait, QuietIfUnreachable: syncObsOnceEach}, a.log)
	if !r.Sent() {
		a.obsSay(r, t)
	}
}

// obsFirstIn 은 이 프로세스에서 이 대상을 30초 안에 처음 관측하는가다(참이면 지금 시각을 적는다). 훅 하나가 pick → finish 를 잇달아
// 부르거나 MCP 가 쓰기를 거듭해도 관측은 한 번이다.
func (a *App) obsFirstIn(t observe.Target, now time.Time) bool {
	a.obsMu.Lock()
	defer a.obsMu.Unlock()
	k := t.Origin + "\x00" + t.Project
	if at, ok := a.obsLast[k]; ok && now.Sub(at) < syncObsOnceEach && !now.Before(at) {
		return false
	}
	if a.obsLast == nil {
		a.obsLast = map[string]time.Time{}
	}
	a.obsLast[k] = now
	return true
}

// obsSay 는 사람 CLI 에만 stderr 한 줄을 낸다(MCP · 훅은 침묵 - 로그는 Once 가 남긴다).
func (a *App) obsSay(r observe.Result, t observe.Target) {
	if a.obsHuman == nil || obsQuietSkips[r.Skip] {
		return
	}
	fmt.Fprintf(a.obsHuman, "fd: %s\n", renderObs(t, r))
}

// pokeObserve 는 훅 찌르기다: 끄기 → 플랫폼 → 대상 판정(파일만) → 예약(poke.lock 비대기 · ShouldPoke) → 분리 자식. 훅은 자식을 기다리지
// 않는다.
func (a *App) pokeObserve(trigger string) {
	if !obsAutoSpawn {
		return
	}
	now := time.Now()
	p := loadObsPlan(a.env, homeDir(a.env), a.cliRepo, now)
	t, skip, _ := observe.JudgeTarget(p.In)
	if skip != "" {
		return
	}
	if s, err := observe.Poke(p.Root, t, now); err != nil || s != "" {
		if err != nil {
			a.log.Debug("관측 찌르기 예약 실패", "reason", "poke_write_failed")
		}
		return
	}
	spawn := a.obsSpawn
	if spawn == nil {
		spawn = spawnObserveChild
	}
	if err := spawn([]string{"observe", "--background", "--trigger", trigger, "--common-dir", t.CommonDir}); err != nil {
		a.log.Warn("관측 자식을 못 띄웠다", "reason", "spawn_failed")
	}
}

// rememberSessionHint 는 서버에서 새로 받은 세션 열기 응답을 이 저장소의 세션 단서로 남긴다(observe.RefreshHint). 관측은 이 단서의
// 좌표(서버가 채택한 프로젝트 · 기본 브랜치)만 쓴다. 이 클라이언트를 고른 저장소의 세션이 아니거나(MCP 가 다른 좌표로 연 세션) 환경
// 덮어쓰기로 간 요청이면 남기지 않는다.
func (a *App) rememberSessionHint(in openReq, res service.SessionResult) {
	if strings.TrimSpace(a.cliRepo) == "" || strings.TrimSpace(res.Project.ID) == "" || in.ProjectPath != a.proj.Path ||
		obsEnvOverride(a.env) {
		return
	}
	origin, ok := OriginOf(a.cli.URL)
	if !ok {
		return
	}
	h := observe.Hint{Origin: origin, CommonDir: a.cliRepo, Project: res.Project.ID, DefaultBranch: res.Project.DefaultBranch,
		MainPath: in.ProjectPath}
	if err := observe.RefreshHint(obsRoot(a.env, homeDir(a.env)), h, time.Now()); err != nil {
		a.log.Debug("세션 단서를 못 남겼다", "reason", "hint_write_failed")
	}
}
