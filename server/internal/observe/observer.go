package observe

import (
	"context"
	"errors"
	"log/slog"
	"strconv"
	"time"

	"github.com/kweiza/flightdeck/internal/durable"
	"github.com/kweiza/flightdeck/internal/gitreader"
	"github.com/kweiza/flightdeck/internal/judge"
)

// Observer 는 관측 함수의 부작용 묶음이다. Once 하나가 관측의 유일한 입구다.
type Observer struct {
	Root      string                                         // ~/.flightdeck/obs
	Clock     Clock                                          // nil 이면 RealClock(필드를 고쳐 쓰지 않는다 - 여러 고루틴이 함께 쓴다)
	Git       func(t Target) Git                             // 대상의 주 저장소 경로로 지은 기기 정책 Reader
	InRepo    func(worktree, commonDir string) (bool, error) // nil 이면 gitreader.WorktreeInRepo
	Sender    Sender
	Getenv    func(string) string               // FD_OBSERVE (nil 이면 안 본다)
	WriteFile func(path string, b []byte) error // nil 이면 durable.ReplaceFile
	Log       *slog.Logger

	// 시험의 끼움 자리(운영은 nil): 잠금을 잡은 직후, 검사 · seq 쓰기를 끝낸 뒤, 응답을 반영하기 직전.
	afterLock   func()
	afterSeq    func()
	beforeApply func()
}

// Options 는 부르는 갈래의 차이다.
type Options struct {
	Kind          Kind          // 계기 갈래(사람 · 훅 · 요청 전) - 켜기 스위치 · 문턱이 갈린다
	LockWait      time.Duration // 잠금 대기(KindHook 이면 무시하고 0)
	CollectBudget time.Duration // 채집 · 인코딩 기한(0 이면 3.5초)
	DryRun        bool          // 채집 · 검사까지 - seq · 상태 · 송신 없음
	// RecheckCap 은 음성 능력 기억을 넘어 healthz 를 다시 잰다(GateInput.RecheckCap) - agent 가 목적지 · 연결 세대당 첫 다시 붙음 시도
	// 하나에만 참으로 넘긴다.
	RecheckCap bool
	// Recheck 는 송신 경계의 재판정이다: healthz 요청 직전과 PUT 직전에 한 번씩 부른다. 빈 글이 아니면 그 요청을 보내지 않고 그 사유로
	// 끝낸다(healthz · PUT · Authorization 0). 시작 때 대상을 정한 뒤 채집하는 사이 묶기 · 기준 경로 · 자격 · 디렉토리 정체가 바뀌면
	// 옛 목적지로 본문 · 토큰이 가지 않게 - 부르는 쪽이 지금 파일로 대상을 다시 지어 맞댄다(nil 이면 재지 않는다).
	Recheck func() Skip
}

// Result 의 Outcome 가운데 Classify 의 갈래가 아닌 것.
const (
	ResSkipped   = "skipped"
	ResDiscarded = "discarded" // 나이 판정이 두 번 다 버렸다(PUT 0)
	ResBug       = "bug"       // 인코딩 결함(PUT 0)
	ResLocal     = "local_failed"
	ResDryRun    = "dry_run"
)

// Result 는 관측 한 번의 결과다 - CLI · --json · 상태가 같은 값. 오류 원문을 싣지 않는다(Reason 은 사유 코드).
type Result struct {
	Outcome     string
	Skip        Skip
	Load        string
	Status      int
	Code        string
	Reason      string
	WantUnknown bool
	Seq         int64
	AgeMS       int64
	Worktrees   int
	GitExecs    int64
	Bytes       int
	CollectMS   int64
	NextAfterS  int
	Refused     int // 허용 판정이 버린 물음 수
	Claimed     []string
	// Healthz 는 이 시도가 healthz 요청을 실제로 냈는가다(fd agent 가 연결 세대의 능력 재확인을 이것으로 소비한다 - 잠금 · 예산에서
	// 빠진 시도는 소비하지 않는다).
	Healthz bool

	tried bool      // git · 네트워크를 썼다(시도 기록 · 최근 시도 문턱 · 다시 시도 물러섬의 대상)
	mix   ledgerMix // 잠금 안에서 찾은, 장부를 모르는 판이 남긴 상태 기록(장부 줄의 mix)
}

// Sent 는 적재가 됐는가(accepted · unchanged)다.
func (r Result) Sent() bool {
	return r.Outcome == OutLoaded && (r.Load == LoadAccepted || r.Load == LoadUnchanged)
}

func (o *Observer) clock() Clock {
	if o.Clock == nil {
		return RealClock()
	}
	return o.Clock
}

func (o *Observer) write(path string, b []byte) error {
	if o.WriteFile != nil {
		return o.WriteFile(path, b)
	}
	return durable.ReplaceFile(path, b)
}

func (o *Observer) log() *slog.Logger {
	if o.Log == nil {
		return slog.New(slog.DiscardHandler)
	}
	return o.Log
}

func skipped(s Skip) Result { return Result{Outcome: ResSkipped, Skip: s} }

// off 는 이 계기가 지금 꺼져 있는가다(자동 계기만 켜기 스위치를 본다).
func (o *Observer) off(k Kind) bool { return k.Auto() && !AutoOn(o.Root, o.Getenv) }

// recheck 는 송신 경계의 재판정(Options.Recheck)이다.
func recheck(opt Options) Skip {
	if opt.Recheck == nil {
		return ""
	}
	return opt.Recheck()
}

// Once 는 대상 t 를 한 번 관측해 올린다. 흐름(설계 「Observer.Once 흐름」):
//
//	켜기(자동) → 목적지 대조 → send.lock → 켜기 다시(자동) → 같은 좌표 주장 → Gate(물러섬 · 최근 시도 · 신선함 · 예산 · git 예산) →
//	능력(healthz) → 채집(at = 시작 · 워크트리 수 · 지문 대조) → 인코딩 · 최종 꼴 검사 → seq 쓰기 → PUT[마지막 로컬 I/O → 켜기 다시(자동) →
//	나이 판정(버리면 한 번만 다시 채집) → 숫자 박기] → 분류 · 반영 → 결과 기록(모든 갈래) → 잠금 놓기 → 장부 한 줄
//
// 순번 · 상태 · 예산은 잠금 안에서 읽은 값으로만 쓴다. 잠금 안의 모든 반환이 한 자리(noteResult)에서 상태에 남고, once 의 모든 반환(잠금
// 앞의 busy · 목적지 다름 · 기한 끝 포함)이 이 함수의 한 자리에서 장부에 한 줄 남는다 - 이 함수의 반환은 하나다(감사 시험). 기한 끝은
// 상태에 안 남지만(버려 둔 요청 전 관측이 상태를 고치지 않게) 장부에는 빠짐으로 남는다(D3 의 분모 · 분자 - 설계 「관측 그림자」 12.1).
func (o *Observer) Once(ctx context.Context, t Target, trigger string, opt Options) Result {
	res, at := o.once(ctx, t, trigger, opt)
	if !opt.DryRun && LedgeredSkip(res.Skip) {
		if err := AppendLedger(o.Root, t.DestKey, ResultLine(opt.Kind, trigger, LedgerRepoKey(t.CommonDir), t.Project, res, at)); err != nil {
			o.log().Warn("관측 장부를 못 썼다", "reason", "ledger_write_failed")
		}
	}
	return res
}

// recorded 는 결과가 상태에 남는가다. 순수 함수다. 꺼짐 · 기한 끝 · 마른 실행은 상태를 안 쓴다(꺼짐 뒤 obs/ 쓰기 0 - 장부도 안 쓴다).
func recorded(res Result, opt Options) bool {
	return !opt.DryRun && res.Skip != SkipOff && res.Skip != SkipDeadline
}

// once 는 Once 의 몸통이다. at 은 결과를 상태에 남긴 시각(장부 줄도 같은 시각 - 상태 기록과 장부 줄을 맞댄다)이다.
func (o *Observer) once(ctx context.Context, t Target, trigger string, opt Options) (Result, time.Time) {
	clk := o.clock()
	if o.off(opt.Kind) {
		return skipped(SkipOff), clk.Now().Wall
	}
	if ctx.Err() != nil { // 부르는 쪽 기한이 이미 끝났다 - 상태 · git · 네트워크 0(버려 둔 요청 전 관측 - 장부 한 줄만)
		return skipped(SkipDeadline), clk.Now().Wall
	}
	if dest, cred := o.Sender.Bound(); dest != t.Dest || cred != t.CredFP {
		o.log().Error("관측 송신의 목적지 · 자격이 대상과 다르다 - 보내지 않는다", "skip", string(SkipSenderMismatch))
		return skipped(SkipSenderMismatch), clk.Now().Wall
	}
	wait := opt.LockWait
	if opt.Kind == KindHook {
		wait = 0
	}
	release, skip, err := lockFile(o.Root, t.DestKey, wait)
	if err != nil {
		return Result{Outcome: ResLocal, Reason: "lock_failed"}, clk.Now().Wall
	}
	if skip != "" {
		return skipped(skip), clk.Now().Wall
	}
	defer release()
	if o.afterLock != nil {
		o.afterLock()
	}
	// 잠금을 기다리는 사이 꺼졌거나 기한이 끝났으면 상태도 안 쓴다(꺼짐 뒤 obs/ 쓰기 0).
	if o.off(opt.Kind) {
		return skipped(SkipOff), clk.Now().Wall
	}
	if ctx.Err() != nil {
		return skipped(SkipDeadline), clk.Now().Wall
	}
	now := clk.Now().Wall
	sv, rs := loadServer(o.Root, t), LoadRepoState(o.Root, t)
	// 옛 판 섞임의 증거: 이 판이 장부에 남긴 마지막 기록(옆 파일) 뒤에 상태에 남은 기록은 장부를 모르는 판이 남긴 것이다 - 지금(잠금 안,
	// 이 관측이 덮어쓰기 전) 세어 이 관측의 장부 줄에 싣는다. 상태 대조(ReadLedger 의 Expect)는 둘째 그물이다 - 최근 10건이 밀리면 못 본다.
	mix := unledgeredSince(rs, readLedgered(o.Root, t))
	res := o.attempt(ctx, clk, t, trigger, opt, &sv, &rs, now)
	at := clk.Now().Wall
	if recorded(res, opt) {
		o.record(t, sv, rs, res, trigger, at)
		res.mix = mix
	}
	o.log().Info("관측", "outcome", res.Outcome, "skip", string(res.Skip), "load", res.Load, "status", res.Status, "code", res.Code,
		"reason", res.Reason, "seq", res.Seq, "age_ms", res.AgeMS, "worktrees", res.Worktrees, "git_execs", res.GitExecs, "bytes", res.Bytes)
	return res, at
}

// attempt 는 잠금 안의 관측 한 번이다. 상태(sv · rs)는 잠금 안에서 읽은 값을 고쳐 가며, 기록 · 쓰기는 부르는 쪽(record)이 한다.
func (o *Observer) attempt(ctx context.Context, clk Clock, t Target, trigger string, opt Options, sv *ServerState, rs *RepoState,
	now time.Time) Result {
	if c := Claimants(LoadProjectHints(o.Root, t.Dest, t.Project), t.Dest, t.Project, now); len(c) > 1 {
		r := skipped(SkipClaimedTwice)
		r.Claimed = c
		return r
	}
	if s := Gate(GateInput{Server: *sv, Repo: *rs, GitLast: LoadGitLedger(o.Root).LastMinute(now), Kind: opt.Kind, DryRun: opt.DryRun,
		Now: now, RecheckCap: opt.RecheckCap}); s != "" {
		return skipped(s)
	}
	// 능력: 기억이 없거나 지났으면 healthz. 사람 관측은 음성 기억을 믿지 않고 다시 잰다 - 서버를 올린 뒤 fd observe 한 번이 자동 관측의
	// 15분 음성 기억을 새 답(빌드 좌표 포함)으로 바꾼다. agent 의 다시 붙음은 연결 세대당 한 번(RecheckCap)만 그렇게 한다.
	healthz := false
	if !opt.DryRun && (!capFresh(*sv, now) || (opt.Kind == KindManual || opt.RecheckCap) && !sv.Observations) {
		if s := recheck(opt); s != "" {
			return skipped(s)
		}
		c, err := o.Sender.Capability(ctx)
		healthz = true
		if err != nil {
			return Result{Outcome: OutUnreachable, Reason: "healthz", Healthz: true, tried: true}
		}
		if sv.CapKnown && sv.CapBuild != c.Build {
			o.log().Info("서버 빌드 좌표가 바뀌어 능력을 새로 적는다", "observations", c.Observations)
		}
		sv.CapKnown, sv.Observations, sv.CapAt, sv.CapBuild = true, c.Observations, now, c.Build
		sv.Unreach = Retry{}
		if !c.Observations {
			r := skipped(SkipNoCapability)
			r.tried, r.Healthz = true, true
			return r
		}
	}

	plan := PlanFrom(*rs, t, now)
	g := o.Git(t)
	inRepo := o.InRepo
	if inRepo == nil {
		inRepo = gitreader.WorktreeInRepo
	}
	col := Collector{Git: g, InRepo: inRepo}
	execs0 := g.Execs()
	budget := opt.CollectBudget
	if budget <= 0 {
		budget = collectBudget
	}
	res := Result{Refused: plan.Refused, Healthz: healthz, tried: true}
	done := func() Result { res.GitExecs = g.Execs() - execs0; return res }
	known := [][]string{t.Fingerprint, rs.Fingerprint}
	for again := false; ; again = true {
		at := clk.Now()
		cctx, cancel := context.WithTimeout(ctx, budget)
		facts, err := col.Collect(cctx, t, plan, known, at)
		var enc Encoded
		if err == nil {
			enc, err = Encode(cctx, EncodeInput{Target: t, Trigger: trigger, Facts: facts})
		}
		cancel()
		res.CollectMS = clk.Now().Wall.Sub(at.Wall).Milliseconds()
		var se *SkipError
		var be *BugError
		switch {
		case errors.As(err, &se):
			res.Outcome, res.Skip = ResSkipped, se.Skip
			return done()
		case errors.As(err, &be):
			o.log().Error("관측 인코딩 결함 - 보내지 않는다", "check", checkCode(be.Err))
			res.Outcome, res.Reason = ResBug, checkCode(be.Err)
			return done()
		case err != nil:
			res.Outcome, res.Skip, res.Reason = ResSkipped, SkipCollectFailed, gitreader.ReasonCode(err)
			return done()
		}
		res.Worktrees = enc.Worktrees
		if opt.DryRun {
			res.Outcome, res.Bytes = ResDryRun, len(enc.Final(0, 1))
			return done()
		}
		seq, err := o.takeSeq(t, now)
		if err != nil {
			res.Outcome, res.Reason = ResLocal, "seq_write_failed"
			return done()
		}
		res.Seq = seq
		if o.afterSeq != nil {
			o.afterSeq()
		}
		if s := recheck(opt); s != "" { // 채집하는 사이 대상이 바뀌었다 - 순번은 쓰였지만 아무것도 안 보낸다(다음 순번이 더 크다)
			res.Outcome, res.Skip = ResSkipped, s
			return done()
		}
		var offAtSend bool
		var why string
		rep := o.Sender.Put(ctx, func() ([]byte, bool) {
			if offAtSend = o.off(opt.Kind); offAtSend {
				return nil, false
			}
			age, ok, w := JudgeSend(at, clk.Now())
			if !ok {
				why = w
				return nil, false
			}
			body := enc.Final(age, seq)
			res.AgeMS, res.Bytes = age, len(body)
			sv.Budget = sv.Budget.Take(clk.Now().Wall)
			return body, true
		})
		switch {
		case rep.NotSent && offAtSend:
			res.Outcome, res.Skip = ResSkipped, SkipOff
			return done()
		case rep.NotSent && why != "" && !again:
			continue
		case rep.NotSent:
			res.Outcome, res.Reason = ResDiscarded, why
			return done()
		}
		out := Classify(rep)
		if o.beforeApply != nil {
			o.beforeApply()
		}
		after := clk.Now().Wall
		*sv, *rs = Apply(*sv, *rs, out, t, after)
		if out.Kind == OutLoaded {
			rs.Fingerprint = facts.Fingerprint
		}
		*rs = rememberAnswers(*rs, facts.Answers.Ancestry)
		switch out.Kind {
		case OutBug, OutPathCollision:
			o.log().Error("관측이 꼴 거절을 받았다(기기 쪽 결함) - 같은 본문을 되풀이하지 않게 물러선다", "status", out.Status, "code", out.Code)
		case OutSeqReused:
			o.log().Warn("관측 순번이 이미 쓰였다 - 다음 순번이 더 크다", "code", out.Code)
		}
		res.Outcome, res.Load, res.Status, res.Code, res.WantUnknown, res.NextAfterS = out.Kind, out.Load, out.Status, out.Code, out.WantUnknown, rs.NextAfterS
		res.Reason = out.Why
		return done()
	}
}

// noteResult 는 결과 하나를 상태에 남긴다. 순수 함수다. 잠금 안의 모든 반환이 이것을 지난다(Once 의 record).
//   - 시도(git · 네트워크를 썼다): 마지막 기록 · 최근 10건 · 시도 시각. 올렸으면 올린 시각, 서버에 닿았으면 미도달 물러섬을 푼다.
//     미도달은 목적지의 미도달 물러섬, 결과 모름 · 채집 실패 · 결함(인코딩 · 400 · 413)은 이 저장소의 다시 시도 물러섬(지수).
//   - 시도 없는 건너뜀(Gate · 같은 좌표 주장): 마지막 건너뜀만(시도 시각 · 마지막 기록은 그대로 - 「마지막: accepted」를 덮지 않는다).
func noteResult(sv ServerState, rs RepoState, res Result, trigger string, now time.Time) (ServerState, RepoState) {
	if !res.tried {
		rs.LastSkip = &SkipRecord{At: now, Skip: string(res.Skip), Trigger: trigger}
		return sv, rs
	}
	rec := Record{At: now, Outcome: res.Outcome, Skip: string(res.Skip), Reason: res.Reason, Load: res.Load, Code: res.Code, Seq: res.Seq,
		AgeMS: res.AgeMS, Worktrees: res.Worktrees, GitExecs: res.GitExecs, Bytes: res.Bytes, CollectMS: res.CollectMS, Trigger: trigger}
	rs.Last = &rec
	rs.History = append(rs.History, rec)
	if len(rs.History) > historyMax {
		rs.History = rs.History[len(rs.History)-historyMax:]
	}
	rs.AttemptAt = now
	if res.Status != 0 {
		sv.Unreach = Retry{}
	}
	switch {
	case res.Outcome == OutUnreachable:
		sv.Unreach = sv.Unreach.bump(now, OutUnreachable)
	case res.Sent():
		rs.SentAt, rs.Retry = now, Retry{}
	case res.Outcome == OutLoaded:
		rs.Retry = Retry{}
	case res.Outcome == OutResultLost, res.Skip == SkipCollectFailed, res.Outcome == ResBug, res.Outcome == OutBug:
		why := res.Outcome
		if res.Skip != "" {
			why = string(res.Skip)
		}
		rs.Retry = rs.Retry.bump(now, why)
	}
	return sv, rs
}

// record 는 결과를 상태에 남기고(noteResult) 기기 git 장부에 이번 git 실행 수를 더한다 - PUT 없이 끝난 채집 · 버림도 센다. 상태보다
// 먼저 옆 파일(이 판이 장부에 남길 마지막 기록 시각)을 쓴다 - 상태만 쓰이고 옆 파일을 잃으면 다음 관측이 제 기록을 섞임으로 센다(통과가
// 아니라 판정 불가 쪽으로 틀린다).
func (o *Observer) record(t Target, sv ServerState, rs RepoState, res Result, trigger string, now time.Time) {
	sv, rs = noteResult(sv, rs, res, trigger, now)
	if err := addGitExecs(o.Root, now, res.GitExecs); err != nil {
		o.log().Warn("관측 git 장부를 못 썼다", "reason", "git_ledger_write_failed")
	}
	o.saveServer(t, sv)
	if err := o.write(ledgeredPath(o.Root, t), []byte(strconv.FormatInt(now.UnixMilli(), 10)+"\n")); err != nil {
		o.log().Warn("관측 장부 옆 파일을 못 썼다", "reason", "ledgered_write_failed")
	}
	if err := o.write(statePath(o.Root, t), marshal(rs)); err != nil {
		o.log().Warn("관측 상태를 못 썼다", "reason", "state_write_failed")
	}
}

// takeSeq 는 다음 순번을 정해 파일에 쓴다(잠금 안). 쓰기에 실패하면 오류다 - 그 순번으로 보내지 않는다(다음 관측이 같은 수를 다시 쓰면
// 409 다).
func (o *Observer) takeSeq(t Target, now time.Time) (int64, error) {
	p := seqPath(o.Root, t)
	last, ok := readSeq(p)
	next := nextSeq(last, ok, now.UnixMilli())
	if err := o.write(p, []byte(strconv.FormatInt(next, 10)+"\n")); err != nil {
		return 0, err
	}
	return next, nil
}

func (o *Observer) saveServer(t Target, sv ServerState) {
	if err := o.write(serverPath(o.Root, t.DestKey), marshal(sv)); err != nil {
		o.log().Warn("관측 서버 상태를 못 썼다", "reason", "state_write_failed")
	}
}

// checkCode 는 최종 꼴 검사 실패의 코드만 낸다(문구 · 칸 원문 없음).
func checkCode(err error) string {
	var re *judge.ObsRefusal
	var de *judge.ObsDecodeError
	switch {
	case errors.As(err, &re):
		return re.Code
	case errors.As(err, &de):
		return de.Code
	}
	return "check_failed"
}
