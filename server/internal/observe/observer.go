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
	Clock     Clock                                          // nil 이면 RealClock
	Git       func(t Target) Git                             // 대상의 주 저장소 경로로 지은 기기 정책 Reader
	InRepo    func(worktree, commonDir string) (bool, error) // nil 이면 gitreader.WorktreeInRepo
	Sender    Sender
	Getenv    func(string) string               // FD_OBSERVE (nil 이면 안 본다)
	WriteFile func(path string, b []byte) error // nil 이면 durable.ReplaceFile
	Log       *slog.Logger

	// 시험의 끼움 자리(운영은 nil): 검사 · seq 쓰기를 끝낸 뒤 시계를 읽기 직전, 응답을 반영하기 직전.
	afterSeq    func()
	beforeApply func()
}

// Options 는 부르는 갈래의 차이다.
type Options struct {
	Hook               bool          // 훅 계기(자식): 잠금은 한 번만 재고, 예산은 양보 문턱까지
	LockWait           time.Duration // 잠금 대기(Hook 이면 무시하고 0)
	CollectBudget      time.Duration // 채집 기한(0 이면 3.5초)
	QuietIfUnreachable time.Duration // 이 안에 미도달 기록이 있으면 건너뛴다(동기 관측 30초)
	DryRun             bool          // 채집 · 검사까지 - seq · 상태 · 송신 없음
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
}

// Sent 는 적재가 됐는가(accepted · unchanged)다.
func (r Result) Sent() bool {
	return r.Outcome == OutLoaded && (r.Load == LoadAccepted || r.Load == LoadUnchanged)
}

func (o *Observer) clock() Clock {
	if o.Clock == nil {
		o.Clock = RealClock()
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

// Once 는 대상 t 를 한 번 관측해 올린다. 흐름(설계 「Observer.Once 흐름」):
//
//	끄기 → send.lock → 잠금 안 다시 판정(같은 좌표 주장 · 물러섬 · 자격 · 프로젝트 없음 · 미도달 · 능력 · 예산) → 능력(healthz)
//	→ 채집(at = 시작) → 인코딩 · 최종 꼴 검사 → seq 쓰기 → 시계 읽기 · 나이 판정(버리면 한 번만 다시 채집) → 숫자 박기 → PUT
//	→ 분류 · 반영(상태 원자 쓰기) → 잠금 놓기
//
// 순번 · 상태 · 예산은 잠금 안에서 읽은 값으로만 쓴다.
func (o *Observer) Once(ctx context.Context, t Target, trigger string, opt Options) Result {
	if IsOff(o.Root, o.Getenv) {
		return skipped(SkipOff)
	}
	if origin, cred := o.Sender.Bound(); origin != t.Origin || cred != t.CredFP {
		o.log().Error("관측 송신의 목적지 · 자격이 대상과 다르다 - 보내지 않는다", "skip", string(SkipSenderMismatch))
		return skipped(SkipSenderMismatch)
	}
	wait := opt.LockWait
	if opt.Hook {
		wait = 0
	}
	release, skip, err := lockFile(o.Root, t.OriginKey, wait)
	if err != nil {
		return Result{Outcome: ResLocal, Reason: "lock_failed"}
	}
	if skip != "" {
		return skipped(skip)
	}
	defer release()
	res := o.locked(ctx, t, trigger, opt)
	o.log().Info("관측", "outcome", res.Outcome, "skip", string(res.Skip), "load", res.Load, "status", res.Status, "code", res.Code,
		"reason", res.Reason, "seq", res.Seq, "age_ms", res.AgeMS, "worktrees", res.Worktrees, "git_execs", res.GitExecs, "bytes", res.Bytes)
	return res
}

func (o *Observer) locked(ctx context.Context, t Target, trigger string, opt Options) Result {
	clk := o.clock()
	now := clk.Now().Wall
	if c := Claimants(LoadHints(o.Root, t.Origin), t.Origin, t.Project, now); len(c) > 1 {
		r := skipped(SkipClaimedTwice)
		r.Claimed = c
		return r
	}
	sv, rs := loadServer(o.Root, t), LoadRepoState(o.Root, t)
	switch s := serverSkip(sv, t, now); {
	case s != "":
		return skipped(s)
	case now.Before(rs.NoProjectUntil):
		return skipped(SkipNoProject)
	case opt.QuietIfUnreachable > 0 && !sv.Unreachable.IsZero() && now.Sub(sv.Unreachable) < opt.QuietIfUnreachable:
		return skipped(SkipUnreachable)
	case !opt.DryRun && !sv.Budget.Allow(now, opt.Hook):
		return skipped(SkipBudget)
	}
	if !opt.DryRun && !capFresh(sv, now) {
		c, err := o.Sender.Capability(ctx)
		if err != nil {
			sv.Unreachable = now
			o.saveServer(t, sv)
			return Result{Outcome: OutUnreachable, Reason: "healthz"}
		}
		sv.CapKnown, sv.Observations, sv.CapAt, sv.CapBuild = true, c.Observations, now, c.Build
		o.saveServer(t, sv)
		if !c.Observations {
			return skipped(SkipNoCapability)
		}
	}

	plan := PlanFrom(rs, t, now)
	fp := t.Fingerprint
	if len(fp) == 0 {
		fp = rs.Fingerprint
	}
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
	res := Result{Refused: plan.Refused}
	for attempt := 0; ; attempt++ {
		at := clk.Now()
		cctx, cancel := context.WithTimeout(ctx, budget)
		facts, err := col.Collect(cctx, t, plan, fp, at)
		cancel()
		res.CollectMS = clk.Now().Wall.Sub(at.Wall).Milliseconds()
		res.GitExecs = g.Execs() - execs0
		if err != nil {
			res.Outcome, res.Skip, res.Reason = ResSkipped, SkipCollectFailed, gitreader.ReasonCode(err)
			return res
		}
		enc, err := Encode(EncodeInput{Target: t, Trigger: trigger, Facts: facts})
		var se *SkipError
		var be *BugError
		switch {
		case errors.As(err, &se):
			res.Outcome, res.Skip = ResSkipped, se.Skip
			return res
		case errors.As(err, &be):
			o.log().Error("관측 인코딩 결함 - 보내지 않는다", "check", checkCode(be.Err))
			res.Outcome, res.Reason = ResBug, checkCode(be.Err)
			return res
		}
		res.Worktrees = enc.Worktrees
		if opt.DryRun {
			res.Outcome, res.Bytes = ResDryRun, len(enc.Final(0, 1))
			return res
		}
		seq, err := o.takeSeq(t, now)
		if err != nil {
			res.Outcome, res.Reason = ResLocal, "seq_write_failed"
			return res
		}
		res.Seq = seq
		if o.afterSeq != nil {
			o.afterSeq()
		}
		age, ok, why := JudgeSend(at, clk.Now())
		if !ok {
			if attempt == 0 {
				continue
			}
			res.Outcome, res.Reason = ResDiscarded, why
			return res
		}
		body := enc.Final(age, seq)
		res.AgeMS, res.Bytes = age, len(body)
		sendAt := clk.Now().Wall
		sv.Budget = sv.Budget.Take(sendAt)
		out := Classify(o.Sender.Put(ctx, body))
		if o.beforeApply != nil {
			o.beforeApply()
		}
		after := clk.Now().Wall
		sv, rs = Apply(sv, rs, out, t, after)
		if len(t.Fingerprint) == 0 {
			rs.Fingerprint = facts.Fingerprint
		}
		rs = rememberAnswers(rs, facts.Answers.Ancestry)
		res.Outcome, res.Load, res.Status, res.Code, res.WantUnknown, res.NextAfterS = out.Kind, out.Load, out.Status, out.Code, out.WantUnknown, rs.NextAfterS
		rec := Record{At: after, Outcome: out.Kind, Load: out.Load, Code: out.Code, Seq: seq, AgeMS: age, Worktrees: res.Worktrees,
			GitExecs: res.GitExecs, Bytes: res.Bytes, CollectMS: res.CollectMS, Trigger: trigger}
		rs.Last = &rec
		rs.History = append(rs.History, rec)
		if len(rs.History) > historyMax {
			rs.History = rs.History[len(rs.History)-historyMax:]
		}
		o.saveServer(t, sv)
		if err := o.write(statePath(o.Root, t), marshal(rs)); err != nil {
			o.log().Warn("관측 상태를 못 썼다", "reason", "state_write_failed")
		}
		return res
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
	if err := o.write(serverPath(o.Root, t.OriginKey), marshal(sv)); err != nil {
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
