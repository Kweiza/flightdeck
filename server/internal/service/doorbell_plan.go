package service

import (
	"container/heap"
	"context"
	"errors"
	"sync"
	"time"

	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/store"
)

// 원장 초인종 계획기 - 열린 원장 발송(ring_by ledger) 알림의 (알림, 받는 계정) 쌍마다 다음 시도를 서버 시계로 고르고 적는다(judge.PlanNext).
// fd serve 하나에서만 돈다(서버 잠금을 쥔 동안 - 잠금을 잃으면 문맥과 함께 선다).
//
// 깨움 셋:
//   - 커밋 뒤 계정 계획 신호(store.CommitSignal.Plan): 그 계정의 쌍을 50 쌍씩 끝까지 다시 잰다.
//   - 메모리 때 더미: PlanNext 가 낸 다음 때(Plan.WakeAt). 그때가 되면 그 쌍 하나를 다시 잰다.
//   - 주기 훑기: 기동 때 한 번, 그 뒤 PlannerSweepEvery 마다 모든 쌍을 (알림, 계정) 열쇠로 50 쌍씩 끝까지(다음 훑기는 처음부터). 신호를
//     잃었거나 · 재기동으로 때 더미가 비었거나 · 한 쌍의 계획이 실패한 것을 이것이 거둔다.
//
// 쌍 하나: 잠금 밖 읽기 스냅숏에서 재료(쌍 · 카드 사다리 · 세션 관측)를 읽어 PlanNext → 쓸 행이 없으면 때만 잡는다 / 있으면 쓰기 Tx 하나에서
// 전역 잠금 아래 같은 재료를 **다시 읽고** PlanNext 를 다시 돌려 그 결과를 적는다(store.Tx.PlanAttempts). 새 planned 의 기기 깨움은 store 가
// 커밋 뒤 신호(CommitSignal.WakePlan)로 낸다 - 이 Tx 는 계정 계획 신호를 내지 않으므로 제 신호로 다시 돌지 않는다.
// ★ 계획은 늘 자기 Tx 다 - 사람 동작 Tx 에 끼지 않으므로 계획 실패가 그 동작을 되감지 않는다. 실패한 쌍은 로그만 남기고 다음 훑기가 다시 본다.
// ★ 후보 사다리는 카드 상세의 「알림이 갈 칸」과 같은 재료 · 같은 판정(judge.DoorbellLadder)이다. 다른 것은 후보 한 가지뿐이다: 받는 곳
// 행(소켓) 대신 받는 계정의 기기 세션 관측(fd agent 가 맡긴 세션 목록)이 후보를 세운다.

// PlannerSweepEvery 는 계획기의 주기 훑기 간격이다.
const PlannerSweepEvery = 5 * time.Minute

// plannerWaitCap 은 때 더미를 한 번 기다리는 상한이다. 대기는 단조 시계로 재는데 결정은 서버 시계로 하므로, 서버 시계가 뛰면(잠든 기계 ·
// 시계 맞춤 · 시험 빌드의 시계 주입) 이만큼 안에 때를 다시 잰다.
const plannerWaitCap = 30 * time.Second

// Planner 는 원장 초인종 계획기다. NewPlanner 로 만들고, OnCommit 을 store 커밋 신호에 달고, Run 을 서버 잠금 아래 돌린다.
type Planner struct {
	s          *Service
	poke       chan struct{}
	sweepEvery time.Duration

	mu       sync.Mutex
	accounts map[string]struct{}
	due      map[store.PairKey]time.Time
	heap     dueHeap

	// dropSignal 은 끼움 자리다: 참이면 계정 계획 신호를 버린다(신호를 잃어도 주기 훑기가 거두는가를 잰다). nil 이면 버리지 않는다.
	dropSignal func() bool
	// writeGap 은 시험 전용 후크다: 쓰기 Tx 안에서 다시 잰 계획을 적기 직전에 부른다. 오류를 내면 그 계획 Tx 만 되감긴다. 운영은 nil.
	writeGap func(store.PairKey) error
}

// PlannerOption 은 계획기의 선택 설정이다.
type PlannerOption func(*Planner)

// withPlanSignalDrop 은 계정 계획 신호를 버리는 끼움을 단다(drop 이 참을 내는 동안). 시험 빌드의 실기동 끼움(LiveTestSeams)과 시험이 쓴다.
func withPlanSignalDrop(drop func() bool) PlannerOption {
	return func(p *Planner) { p.dropSignal = drop }
}

// NewPlanner 는 서비스 s 의 원장 · 시계 · 로그로 도는 계획기를 만든다.
func NewPlanner(s *Service, opts ...PlannerOption) *Planner {
	p := &Planner{s: s, poke: make(chan struct{}, 1), sweepEvery: PlannerSweepEvery,
		accounts: map[string]struct{}{}, due: map[store.PairKey]time.Time{}}
	for _, o := range opts {
		o(p)
	}
	return p
}

// OnCommit 은 store 커밋 신호를 받는다(store.CommitListener). 계획을 다시 잴 계정을 적고 계획기를 찌른다 - 커밋 길에서 불리므로 막지 않는다.
// 끊은 스트림이 없으니 0 이다.
func (p *Planner) OnCommit(sig store.CommitSignal) int {
	if len(sig.Plan) == 0 || (p.dropSignal != nil && p.dropSignal()) {
		return 0
	}
	p.mu.Lock()
	for _, a := range sig.Plan {
		p.accounts[a] = struct{}{}
	}
	p.mu.Unlock()
	select {
	case p.poke <- struct{}{}:
	default: // 이미 찔렀다 - 계정은 맵에 쌓였다
	}
	return 0
}

// Run 은 계획기를 ctx 가 끝날 때까지 돌린다. 기동 때 훑기 한 번, 그 뒤 신호 · 때 더미 · 주기 훑기를 한 고루틴에서 차례로 처리한다.
func (p *Planner) Run(ctx context.Context) {
	p.sweep(ctx)
	sweep := time.NewTicker(p.sweepEvery)
	defer sweep.Stop()
	for ctx.Err() == nil {
		wait := time.NewTimer(p.nextWait())
		select {
		case <-ctx.Done():
		case <-p.poke:
			p.signaled(ctx)
		case <-wait.C:
			p.dueNow(ctx)
		case <-sweep.C:
			p.sweep(ctx)
		}
		wait.Stop()
	}
}

// signaled 는 쌓인 계정 신호를 비우고 그 계정마다 쌍을 끝까지 다시 잰다.
func (p *Planner) signaled(ctx context.Context) {
	p.mu.Lock()
	accounts := make([]string, 0, len(p.accounts))
	for a := range p.accounts {
		accounts = append(accounts, a)
	}
	clear(p.accounts)
	p.mu.Unlock()
	for _, a := range accounts {
		p.scan(ctx, a)
	}
}

// sweep 은 모든 계정의 쌍을 끝까지 다시 잰다(주기 훑기).
func (p *Planner) sweep(ctx context.Context) {
	p.scan(ctx, "")
}

// scan 은 계정 account(비면 모두)의 쌍을 (알림, 계정) 열쇠로 store.PairScanMax 씩 끝까지 읽어 쌍마다 다시 잰다. 쪽마다 읽기 스냅숏 하나다.
//
// ★ planned 가 남은 쌍도 읽는다(store.PendingPairsIn): 세션 목록 PUT 이 그 세션을 빼거나 기기가 철회되면(두 Tx 모두 그 planned 의 계정에 계획
// 신호를 싣는다) 그 planned 를 곧바로 끝내고 다음 칸을 골라야 한다 - 기한(90초)까지 기다리면 「그 칸 세션을 끄면 곧바로 아래 칸」이
// 깨진다. 끝난 쌍은 판정이 가른다(쓸 행 없음). 계정 끄기는 계획 신호를 싣지 않는다 - 후보 경계가 계정 상태를 안 보므로 다시 재도 바뀔
// 것이 없고, 꺼진 계정의 기기는 목록 PUT · 시도 GET 이 문 앞에서 막혀 관측이 끊기므로 그 planned 는 기한 · 생존 끝(늦어도 120초)에 끝난다.
func (p *Planner) scan(ctx context.Context, account string) {
	q := store.PairScan{Account: account, Limit: store.PairScanMax}
	for ctx.Err() == nil {
		var page []store.PairKey
		err := p.s.st.ReadTx(ctx, func(r store.Reader) error {
			var err error
			page, err = store.PendingPairsIn(ctx, r, q)
			return err
		})
		if err != nil {
			p.s.log.WarnContext(ctx, "계획할 쌍을 못 읽었다 - 다음 훑기가 다시 본다", "account", clip(account, 64), "error", err.Error())
			return
		}
		for _, k := range page {
			if ctx.Err() != nil {
				return
			}
			_ = p.pair(ctx, k)
		}
		if len(page) < q.Limit {
			return
		}
		q.After = page[len(page)-1]
	}
}

// dueNow 는 때가 된 쌍을 다시 잰다. 먼저 다 꺼낸 뒤 잰다 - 잰 결과가 다시 잡는 때가 같은 차례에 또 꺼내지지 않게.
func (p *Planner) dueNow(ctx context.Context) {
	now := p.s.now()
	p.mu.Lock()
	var keys []store.PairKey
	for p.heap.Len() > 0 && !p.heap[0].at.After(now) {
		e := heap.Pop(&p.heap).(dueEntry)
		if at, ok := p.due[e.key]; ok && at.Equal(e.at) {
			delete(p.due, e.key)
			keys = append(keys, e.key)
		}
	}
	p.mu.Unlock()
	for _, k := range keys {
		if ctx.Err() != nil {
			return
		}
		_ = p.pair(ctx, k)
	}
}

// nextWait 는 다음 때까지 기다릴 시간이다(plannerWaitCap 이 상한, 지났으면 0).
func (p *Planner) nextWait() time.Duration {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.heap.Len() == 0 {
		return plannerWaitCap
	}
	return min(max(p.heap[0].at.Sub(p.s.now()), 0), plannerWaitCap)
}

// setDue 는 쌍 k 의 다음 때를 at 으로 갈아 끼운다(zero 면 지운다 - 더미의 옛 항목은 꺼낼 때 버린다).
func (p *Planner) setDue(k store.PairKey, at time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if at.IsZero() {
		delete(p.due, k)
		return
	}
	if cur, ok := p.due[k]; ok && cur.Equal(at) {
		return
	}
	p.due[k] = at
	heap.Push(&p.heap, dueEntry{at: at, key: k})
}

// pair 는 쌍 k 하나를 다시 잰다: 잠금 밖 스냅숏에서 PlanNext → 쓸 행이 있으면 쓰기 Tx 하나에서 다시 읽고 다시 재서 적는다. 다음 때를 잡는다.
// 실패는 로그 한 줄이고 그 쌍의 때를 지운다(주기 훑기가 다시 본다).
func (p *Planner) pair(ctx context.Context, k store.PairKey) error {
	var plan judge.Plan
	err := p.s.st.ReadTx(ctx, func(r store.Reader) error {
		in, ok, err := p.material(ctx, r, k, p.s.now())
		if ok {
			plan = judge.PlanNext(in)
		}
		return err
	})
	if err == nil && plan.HasWrites() {
		err = p.s.st.Tx(ctx, func(t *store.Tx) error {
			at := p.s.now() // 잠금을 얻은 뒤의 지금이다
			in, ok, err := p.material(ctx, t.Reader(), k, at)
			if err != nil || !ok {
				plan = judge.Plan{}
				return err
			}
			if plan = judge.PlanNext(in); !plan.HasWrites() {
				return nil
			}
			if p.writeGap != nil {
				if err := p.writeGap(k); err != nil {
					return err
				}
			}
			_, err = t.PlanAttempts(store.AttemptPlan{Key: k, Plan: plan, At: at})
			return err
		})
	}
	switch {
	case errors.Is(err, store.ErrNotFound): // 대상이 지워졌다(카드 지움의 CASCADE) - 더 볼 것이 없다
		p.setDue(k, time.Time{})
		return nil
	case err != nil:
		p.setDue(k, time.Time{})
		if ctx.Err() == nil {
			p.s.log.WarnContext(ctx, "원장 초인종 계획에 실패했다 - 다음 훑기가 다시 본다", "notification", k.Notification,
				"account", clip(k.Account, 64), "error", err.Error())
		}
		return err
	}
	p.setDue(k, plan.WakeAt)
	return nil
}

// material 은 읽는 면 r 에서 쌍 k 의 계획 재료를 읽는다(now 는 결정의 지금). ok 가 거짓이면 계획할 쌍이 아니다(원장 발송이 아니다).
// 대상이 닫혔으면 사다리를 읽지 않는다 - 판정이 닫힘을 먼저 보고 planned 만 끝낸다.
func (p *Planner) material(ctx context.Context, r store.Reader, k store.PairKey, now time.Time) (judge.PlanInput, bool, error) {
	m, err := store.PairMaterialIn(ctx, r, k)
	if err != nil {
		return judge.PlanInput{}, false, err
	}
	if m.RingBy != model.RingLedger {
		return judge.PlanInput{}, false, nil
	}
	in := judge.PlanInput{Now: now, Target: m.Target, Attempts: store.PlanAttemptsOf(m.Attempts), ActorSession: m.ActorSession,
		Sessions: map[string]judge.PlanSession{}}
	if m.Target.Acked || m.Target.Handled {
		return in, true, nil
	}
	cands, err := p.s.deviceLadder(ctx, r, m.Project, m.Item, k.Account, now, m.Turn, &in)
	if err != nil {
		return judge.PlanInput{}, false, err
	}
	for _, c := range cands {
		in.Sessions[c.Session.ID] = judge.PlanSession{Machine: c.Session.MachineID, ObservedAt: c.Obs.ObservedAt, InBounds: true}
	}
	// planned 시도의 세션이 후보에 없으면(관측이 끊겼다 · 다른 프로젝트 · 카드 열쇠 바뀜) 그 세션의 목록 · 경계 · 관측을 따로 읽는다 -
	// 후보에 없다고 「목록에 없음」으로 접으면 끊긴 관측(lapsed)을 철회(withdrawn)로 적고, 범위만 바뀐 아직 사는 임대를 끊는다.
	var outside []string
	for _, a := range m.Attempts {
		if _, ok := in.Sessions[a.Session]; a.Outcome == "" && !ok {
			outside = append(outside, a.Session)
		}
	}
	listed, err := store.PlanSessionsIn(ctx, r, k.Account, outside)
	if err != nil {
		return judge.PlanInput{}, false, err
	}
	for id, ps := range listed {
		in.Sessions[id] = ps
	}
	return in, true, nil
}

// deviceLadder 는 카드 (project, item) 의 받는 계정 account 몫 사다리를 in.Ladder 에 채우고 그 후보(서버 지금 now 에 살아 있는 기기 세션
// 관측)를 낸다. bound 는 그 알림이 난 차례의 묶음이다(notification.turn - judge.NotificationAsked).
//
// ★ 카드 상세의 「알림이 갈 칸」(cardRoute → ladderRead)과 같은 재료다: 카드 세션 열쇠(CardSessionKeysIn) · 갈래 재료(doorbellBranches -
// 못 읽으면 ① · ⑤ 만) · judge.DoorbellLadder 하나. 후보 범위(ladderScopeOf)는 계정 · 기기 경계(DeviceCandidatesIn) 안에서 살아 있는 세션
// 가운데 카드 프로젝트 · 그 루트 · 카드 직접 키(띄운 · 만든 · 선점 세션) · 카드 세션의 정확한 (기계, cc) 의 합이다 - 다른 프로젝트로 간
// 같은 세션도 ① 에 서고, 관측이 끊긴 직접 키는 보조 키를 가리지 않는다. 물은 세션 제한이면 물은 대화의 (기계, cc) 하나만 읽는다. 후보가
// 상한을 넘으면 오류다(자르지 않는다). 카드가 지워졌으면 빈 카드다(프로젝트 칸만).
// ★ 알림이 난 차례가 지금 차례가 아니면(다시 물음 · 진행 중) 사다리를 짓지 않고 in.Stop 을 세운다 - 그 알림의 초인종을 멈춘다. 물은
// 세션 제한이면 in.Pin 을 세운다 - 고른 시도가 그 대화의 cc 를 박는다.
func (s *Service) deviceLadder(ctx context.Context, r store.Reader, project, item, account string, now time.Time, bound *int64,
	in *judge.PlanInput) ([]store.DeviceCandidate, error) {
	card, keys, err := cardSessionsIn(ctx, r, project, item)
	switch {
	case errors.Is(err, store.ErrNotFound):
		card, keys = store.DoorbellCard{}, nil
	case err != nil:
		return nil, err
	}
	asked, stop := judge.NotificationAsked(bound, card.Turn, card.Asked)
	if stop {
		in.Stop, in.Ladder = model.WhyTurnEnded, []judge.Rung{}
		return nil, nil
	}
	card.Asked, in.Pin = asked, asked.Only
	sc := ladderScopeOf(project, card, keys)
	q := store.DeviceCandidateQuery{Account: account, Project: sc.Project, Sessions: sc.Sessions, Now: now}
	for _, k := range sc.Keys {
		if k.CC != "" {
			q.Pairs = append(q.Pairs, store.MachineCC{Machine: k.Machine, CC: k.CC})
		}
	}
	cands, err := store.DeviceCandidatesIn(ctx, r, q)
	if err != nil {
		return nil, err
	}
	lin := ladderInputOf(project, card, keys)
	lin.Candidates = deviceLadderCandidates(cands)
	if _, err := s.doorbellBranches(ctx, r, card, &lin); err != nil {
		return nil, err
	}
	in.Ladder = judge.DoorbellLadder(lin)
	return cands, nil
}

// cardSessionsIn 은 카드 (project, item) 와 그 직접 세션(띄운 · 만든 · 선점)의 원장 열쇠다 - 사다리 ① 의 재료(카드 상세 미리보기 · 계획이
// 같이 쓴다). 카드가 없으면 store.ErrNotFound 다.
func cardSessionsIn(ctx context.Context, r store.Reader, project, item string) (store.DoorbellCard, []judge.CardSession, error) {
	card, err := store.DoorbellCardIn(ctx, r, project, item)
	if err != nil {
		return card, nil, err
	}
	keys, err := store.CardSessionKeysIn(ctx, r, cardSessionIDs(card))
	return card, keys, err
}

// cardSessionIDs 는 카드의 직접 세션 id 셋이다(빈 글 포함 - CardSessionKeysIn 이 건너뛴다).
func cardSessionIDs(card store.DoorbellCard) []string {
	return []string{card.Sessions.Dispatched, card.Sessions.Created, card.Sessions.Claimer}
}

// ladderScope 는 카드 사다리의 후보를 읽을 범위다: Project(비면 프로젝트 · 루트 범위를 안 읽는다), Sessions(카드 직접 세션 id), Keys
// (그 열쇠의 (기계, cc) - 보조 키).
type ladderScope struct {
	Project  string
	Sessions []string
	Keys     []judge.CardSession
}

// ladderScopeOf 는 카드의 후보 범위다. 사다리 재료를 짓는 세 자리(Doorbell · ladderRead · deviceLadder)가 이것 하나로 범위를 정한다.
//   - 물은 세션 제한(card.Asked.Only): 물은 대화의 (기계, cc) 하나뿐이다(「없음」이면 빈 범위). 프로젝트 · 루트 · 카드 세션 후보는 그 차례의
//     사다리에 서지 않으므로 읽지 않는다 - 무관한 후보가 상한(store.DoorbellCandidateMax)을 채워 받을 대화가 살아 있는데 읽기가 실패하지 않게.
//     물은 대화는 원장 행이 아니라 묻던 대화의 cc 로 찾는다 - 그 cc 의 --resume(다른 원장 행)이 후보가 되고, rekey 로 cc 가 바뀐 같은 원장
//     행은 다른 대화라 판정(judge.DoorbellLadder)이 떨군다.
//   - 그 밖: 카드 프로젝트 · 그 루트 · 카드 직접 세션 · 그 열쇠의 cc.
func ladderScopeOf(project string, card store.DoorbellCard, keys []judge.CardSession) ladderScope {
	if card.Asked.Only {
		if a := card.Asked.Asker; a != nil {
			return ladderScope{Keys: []judge.CardSession{*a}}
		}
		return ladderScope{}
	}
	sc := ladderScope{Project: project, Keys: keys}
	for _, id := range cardSessionIDs(card) {
		if id != "" {
			sc.Sessions = append(sc.Sessions, id)
		}
	}
	return sc
}

// ccs 는 범위 열쇠의 cc 다(① 의 보조 키). machine 이 비지 않으면 그 기계의 열쇠만이다 - 후보가 그 기계의 받는 곳뿐인 자리(Doorbell).
func (sc ladderScope) ccs(machine string) []string {
	var out []string
	for _, k := range sc.Keys {
		if k.CC != "" && (machine == "" || k.Machine == machine) {
			out = append(out, k.CC)
		}
	}
	return out
}

// ladderInputOf 는 카드의 사다리 재료 머리다(프로젝트 · 카드 세션 열쇠 · 물은 세션 제한). 후보 · 갈래 재료는 부른 쪽이 채운다.
func ladderInputOf(project string, card store.DoorbellCard, keys []judge.CardSession) judge.LadderInput {
	return judge.LadderInput{Project: project, CardSessions: keys, Asked: card.Asked}
}

// deviceLadderCandidates 는 기기 세션 후보를 사다리 입력으로 옮긴다(ladderCandidates 의 기기 관측 쪽 - 소켓 없이 닿는다).
// attended · launch_rel 은 기기가 관측해 맡긴 값이 있으면 그것이고, 관측이 비었으면(옛 훅의 등록) 세션 행의 값이다.
func deviceLadderCandidates(cands []store.DeviceCandidate) []judge.LadderCandidate {
	out := make([]judge.LadderCandidate, 0, len(cands))
	for _, c := range cands {
		attended, launch := c.Session.Attended, c.Session.LaunchRel
		if c.Obs.Attended != nil {
			attended = c.Obs.Attended
		}
		if c.Obs.LaunchRel != nil {
			launch = c.Obs.LaunchRel
		}
		out = append(out, judge.LadderCandidate{Inbox: model.SessionInbox{SessionID: c.Session.ID, CCSessionID: c.Session.CCSessionID},
			Project: c.Session.Project, Machine: c.Session.MachineID, CC: c.Session.CCSessionID, Harness: c.Session.Harness,
			Attended: attended, LaunchRel: launch, Observed: true})
	}
	return out
}

// dueEntry 는 때 더미의 항목이다.
type dueEntry struct {
	at  time.Time
	key store.PairKey
}

// dueHeap 은 이른 때가 위인 더미다(container/heap).
type dueHeap []dueEntry

func (h dueHeap) Len() int           { return len(h) }
func (h dueHeap) Less(i, j int) bool { return h[i].at.Before(h[j].at) }
func (h dueHeap) Swap(i, j int)      { h[i], h[j] = h[j], h[i] }
func (h *dueHeap) Push(x any)        { *h = append(*h, x.(dueEntry)) }
func (h *dueHeap) Pop() any {
	old := *h
	e := old[len(old)-1]
	*h = old[:len(old)-1]
	return e
}
