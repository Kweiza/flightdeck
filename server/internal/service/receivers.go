package service

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/kweiza/flightdeck/internal/board"
	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/store"
)

// 받을 세션 읽기 표면(DESIGN 「넘기기와 대기열」) - 카드 칸(board.Mark · board.View 의 receiver), 머리 집계(receiver_waits), 넘길 후보
// (GET /api/v1/receivers · /ui/receivers.json). 모두 조회만 한다 - 세션 · 이벤트 · 표지를 쓰지 않는다. 판정은 judge 의 순수 함수(Receiver ·
// HandoffFit · DoorbellLadder · OrderReceiverCandidates)이고 재료는 쓰기 관문 · 계획기와 같은 읽기다.

// AxisReceiver 는 받을 세션 칸 · 답 대기 집계의 실패 이름이다(Failures 한 줄 - 칸이 없는 것을 「받을 세션 있음」으로 읽지 않게).
const AxisReceiver = "receiver"

// ReceiverCardsMax 는 한 장(칸반 · 대시보드)에서 받을 세션 칸을 읽는 열린 물은 차례 카드의 상한이다(id 순 앞부터 - 넘으면 집계가 Clipped,
// 표시는 「앞 N장」).
const ReceiverCardsMax = 500

// ReceiverWaits 는 머리의 답 대기 집계다: 대기열 차례(받을 세션 없음 - none · quiet)에 열린 답이 묶인 카드 수(Cards), 그 답의 열린 대상 수
// (Count), 가장 이른 답 시각(Oldest - 없으면 null), 상한(ReceiverCardsMax)을 넘어 뒤 카드를 안 셌는가(Clipped). 원장 「전달 대기」(KanbanSent -
// 받을 세션은 있는데 초인종이 안 닿는다)와 따로 센다.
type ReceiverWaits struct {
	Cards   int        `json:"cards"`
	Count   int        `json:"count"`
	Oldest  *time.Time `json:"oldest"`
	Clipped bool       `json:"clipped"`
}

// openReceivers 는 프로젝트 project 의 항목 items 가운데 열린 물은 차례 카드마다 받을 세션 칸과 그 머리 집계를 한 읽기 스냅숏에서 짓는다(지금
// now). 못 읽으면 nil 둘과 실패 한 줄(receiver)이다 - 칸 없음을 「받을 세션 있음」 · 집계 0 으로 접지 않는다.
func (s *Service) openReceivers(ctx context.Context, project string, items []model.Item, now time.Time, d *derive) (map[string]*board.Receiver,
	*ReceiverWaits) {
	var keys []model.ItemRef
	for _, it := range items {
		if !it.State.Closed() && judge.AskedTurnOpen(it.Labels) {
			keys = append(keys, model.ItemRef{Project: project, Item: it.ID})
		}
	}
	slices.SortFunc(keys, func(a, b model.ItemRef) int { return strings.Compare(a.Item, b.Item) })
	waits := &ReceiverWaits{Clipped: len(keys) > ReceiverCardsMax}
	keys = keys[:min(len(keys), ReceiverCardsMax)]
	out := map[string]*board.Receiver{}
	if len(keys) == 0 {
		return out, waits
	}
	err := s.st.ReadTx(ctx, func(r store.Reader) error {
		got, err := receiversIn(ctx, r, keys, now)
		if err != nil {
			return err
		}
		for k, rc := range got {
			out[k.Item] = rc
		}
		return nil
	})
	if err != nil {
		s.failQuery(ctx, d, AxisReceiver, err)
		return nil, nil
	}
	for _, rc := range out {
		if w := rc.Waiting; w != nil {
			waits.Cards++
			waits.Count += w.Count
			if waits.Oldest == nil || w.Since.Before(*waits.Oldest) {
				since := w.Since
				waits.Oldest = &since
			}
		}
	}
	return out, waits
}

// receiversIn 은 읽는 면 r 에서 카드 keys 의 받을 세션 칸이다(열린 물은 차례 카드만 - store.ReceiversIn). 답 대기(store.TurnWaitsIn)는 대기열
// 차례(judge.ReceiverState.Queued)의 카드만 프로젝트마다 한 번 읽는다 - 칸의 waiting 과 머리 집계가 이 하나다.
func receiversIn(ctx context.Context, r store.Reader, keys []model.ItemRef, now time.Time) (map[model.ItemRef]*board.Receiver, error) {
	reads, err := store.ReceiversIn(ctx, r, keys, now)
	if err != nil {
		return nil, err
	}
	turns := map[string]map[string]int64{}
	for k, rd := range reads {
		if rd.View.State.Queued() {
			if turns[k.Project] == nil {
				turns[k.Project] = map[string]int64{}
			}
			turns[k.Project][k.Item] = rd.View.Turn
		}
	}
	waits := map[model.ItemRef]store.TurnWait{}
	for project, t := range turns {
		got, err := store.TurnWaitsIn(ctx, r, project, t)
		if err != nil {
			return nil, err
		}
		for item, w := range got {
			waits[model.ItemRef{Project: project, Item: item}] = w
		}
	}
	out := make(map[model.ItemRef]*board.Receiver, len(reads))
	for k, rd := range reads {
		label := ""
		if a := rd.View.Asker; a != nil {
			label = board.ConversationLabel(rd.MachineName, a.Machine, a.CC)
		}
		w := waits[k]
		rc := board.ReceiverOf(rd.View, label, rd.ClearedTo, board.Waiting{Count: w.Count, Since: w.Since})
		out[k] = &rc
	}
	return out, nil
}

// ReceiverHold 는 카드의 살아 있는 쥠이다(넘기기 「쥠도 푼다」의 기대값 - release.holder · release.since). Machine · CC 는 점유 세션 행의 지금
// 대화다(judge.HandoffHold.HolderConv) - 화면이 「그 대상으로 넘기면 이 쥠을 푸는가」(judge.HandoffHold.Releases)를 표지가 아니라 대화 전체로
// 잰다(표지는 cc 앞 8자라 다른 두 대화가 같을 수 있다).
type ReceiverHold struct {
	Holder  string    `json:"holder"`
	Since   time.Time `json:"since"`
	Label   string    `json:"label"`
	Machine string    `json:"machine"`
	CC      string    `json:"cc"`
}

// ReceiverCandidate 는 넘길 후보 대화 하나다(받을 대상 판정 HandoffFit 을 지난 것만).
//   - Reachable: 그 대화로 넘기면 원장 초인종이 닿는다 - 넘긴 뒤 계획기가 그 차례를 울리는 판정(judge.ReachesAfterHandoff - 후보를 수신자로
//     고정한 사다리, 받는 계정은 넘긴 뒤의 것) 그대로다.
//   - Rung: 순서 칸 - 닿는 후보가 제한 없는 사다리(judge.DoorbellLadder)의 ①~⑤ 에 섰으면 그 칸, 안 섰으면 6(judge.RungOffLadder - 띄운 자리를
//     모르는 · 루트의 하위 디렉토리에서 띄운 대화), 닿지 않으면 0.
//   - Project · LaunchRel: 그 세션 행의 프로젝트와 기기가 관측한 띄운 자리(닿지 않으면 nil - 모른다).
//   - Claims · ClaimsOutOfScope: 그 대화가 쥔 살아 있는 선점 가운데 카드 프로젝트의 읽기 범위 안 좌표와, 범위 밖의 수.
//   - ClearedOfCurrent: 지금 물은 세션 행이 /clear 로 연 그 대화다.
//   - Recommended: 추천 후보(judge.OrderReceiverCandidates).
type ReceiverCandidate struct {
	Session          string          `json:"session"`
	Machine          string          `json:"machine"`
	MachineName      string          `json:"machine_name"`
	CC               string          `json:"cc"`
	Label            string          `json:"label"`
	Rung             int             `json:"rung"`
	Reachable        bool            `json:"reachable"`
	LastSeen         *time.Time      `json:"last_seen"`
	AliveUntil       *time.Time      `json:"alive_until"`
	Claims           []model.ItemRef `json:"claims"`
	ClaimsOutOfScope int             `json:"claims_out_of_scope"`
	Project          string          `json:"project"`
	LaunchRel        *string         `json:"launch_rel"`
	ClearedOfCurrent bool            `json:"cleared_of_current"`
	Recommended      bool            `json:"recommended"`
}

// ReceiverSameAsker 는 같은 물은 대화가 받을 세션인 다른 열린 물은 차례 카드 하나다(「이 대화가 물은 n장 모두 넘기기」의 재료 - 장마다
// 기대값 turn · mark · 쥠).
type ReceiverSameAsker struct {
	Project string        `json:"project"`
	Item    string        `json:"item"`
	Title   string        `json:"title"`
	Turn    int64         `json:"turn"`
	Mark    int64         `json:"mark"`
	Hold    *ReceiverHold `json:"hold"`
}

// ReceiversView 는 카드 하나의 넘길 후보 읽기다. Receiver 는 열린 물은 차례가 아니면 null 이고 그때 후보 · 같은 물은 대화 카드는 빈 목록이다.
// Truncated 는 후보(ReceiverCandidatesMax) · 후보 대화 읽기(store.ReceiverSessionMax) · 같은 물은 대화 카드(ReceiverSameAskerMax) 가운데 하나가
// 상한을 넘었다는 것이다.
type ReceiversView struct {
	Project    string              `json:"project"`
	Item       string              `json:"item"`
	At         time.Time           `json:"at"`
	Receiver   *board.Receiver     `json:"receiver"`
	Hold       *ReceiverHold       `json:"hold"`
	Candidates []ReceiverCandidate `json:"candidates"`
	SameAsker  []ReceiverSameAsker `json:"same_asker"`
	Truncated  bool                `json:"truncated"`
}

// ReceiverCandidatesMax · ReceiverSameAskerMax 는 넘길 후보 · 같은 물은 대화 카드의 표시 상한이다.
const (
	ReceiverCandidatesMax = 32
	ReceiverSameAskerMax  = 50
)

// Receivers 는 카드 (project, item)의 넘길 후보를 읽는다(조회만 한다 - 한 읽기 스냅숏). 읽기 범위 관문은 카드 상세(KanbanItem → ShowItem)와
// 같은 GateTargetProject 이고, 없는 카드는 store.ErrNotFound(404)다.
//
// 후보 범위는 제한을 푼 사다리 범위다(ladderScopeOf 에 물은 세션 제한을 비운 카드 - 카드 프로젝트 · 그 루트 · 카드 세션의 대화): 물은 세션이
// 「없음」이거나 살아 있는 카드에서도 다른 대화가 후보로 선다. 후보 대화는 받는 계정마다의 기기 세션 관측(accountLadders - 원장 초인종이 쓰는
// 재료)과 원장 세션 행(store.ReceiverSessionsIn - 관측 없는 열린 대화)에서 온다. 후보마다 그 대화로 넘긴 뒤의 받는 계정으로 받을 대상 판정
// (judge.HandoffFit - 넘기기 쓰기와 같은 재료 · 같은 함수 · 같은 now)을 지난 것만 싣고, 닿음은 넘긴 뒤 계획기의 판정(judge.ReachesAfterHandoff)
// 이다. 지금 물은 대화 자신은 뺀다(칸 receiver 가 그 대화다).
func (s *Service) Receivers(ctx context.Context, project, item string) (ReceiversView, error) {
	project, err := s.GateTargetProject(ctx, "", strings.TrimSpace(project))
	if err != nil {
		return ReceiversView{}, err
	}
	item = strings.TrimSpace(item)
	now := s.now()
	out := ReceiversView{Project: project, Item: item, At: now, Candidates: []ReceiverCandidate{}, SameAsker: []ReceiverSameAsker{}}
	err = s.st.ReadSnapTx(ctx, func(t *store.Tx) error {
		r := t.Reader()
		it, err := t.GetItem(project, item)
		if err != nil {
			return err
		}
		key := model.ItemRef{Project: project, Item: item}
		got, err := receiversIn(ctx, r, []model.ItemRef{key}, now)
		if err != nil {
			return err
		}
		hold, err := t.HandoffHoldOf(project, item)
		if err != nil {
			return err
		}
		if out.Hold, err = holdView(t, hold); err != nil {
			return err
		}
		rc := got[key]
		if rc == nil || it.State.Closed() {
			return nil
		}
		out.Receiver = rc
		if out.Candidates, out.Truncated, err = s.receiverCandidates(ctx, t, project, item, hold, rc, now); err != nil {
			return err
		}
		same, clipped, err := sameAskerCards(ctx, t, project, item, rc)
		out.SameAsker, out.Truncated = same, out.Truncated || clipped
		return err
	})
	if err != nil {
		return ReceiversView{}, err
	}
	return out, nil
}

// receiverHold 는 카드의 살아 있는 쥠과 그 점유 대화의 표지다(없으면 nil).
func receiverHold(t *store.Tx, project, item string) (*ReceiverHold, error) {
	h, err := t.HandoffHoldOf(project, item)
	if err != nil {
		return nil, err
	}
	return holdView(t, h)
}

// holdView 는 쥠 h 의 표시 꼴이다(쥠이 없으면 nil).
func holdView(t *store.Tx, h judge.HandoffHold) (*ReceiverHold, error) {
	if h.Holder == "" {
		return nil, nil
	}
	label := ""
	if h.HolderConv.CC != "" {
		var err error
		if label, err = conversationLabel(t, h.HolderConv); err != nil {
			return nil, err
		}
	}
	return &ReceiverHold{Holder: h.Holder, Since: h.Since, Label: label, Machine: h.HolderConv.Machine, CC: h.HolderConv.CC}, nil
}

// ladderRungs 는 계정 사다리들(per - 제한 없는 범위)에 선 대화마다 가장 앞 칸이다(같은 칸이면 세션 id 가 작은 쪽 - 고르는 순서가 읽기 순서와
// 무관하다). 순서에만 쓴다 - 「닿음」은 후보를 수신자로 고정한 판정(judge.ReachesAfterHandoff)이다. 순수 함수다.
func ladderRungs(per []accountLadder) map[store.MachineCC]reachInfo {
	reach := map[store.MachineCC]reachInfo{}
	for _, a := range per {
		obs := make(map[string]store.DeviceCandidate, len(a.Cands))
		for _, c := range a.Cands {
			obs[c.Session.ID] = c
		}
		for _, rung := range judge.DoorbellLadder(a.In) {
			for _, rs := range rung.Sessions {
				c, ok := obs[rs.SessionID]
				if !ok {
					continue
				}
				k := store.MachineCC{Machine: c.Session.MachineID, CC: c.Session.CCSessionID}
				if prev, ok := reach[k]; !ok || rung.Rung < prev.rung || (rung.Rung == prev.rung && c.Session.ID < prev.cand.Session.ID) {
					reach[k] = reachInfo{rung: rung.Rung, cand: c}
				}
			}
		}
	}
	return reach
}

// reachInfo 는 사다리에 선 대화 하나의 자리다(가장 앞 칸 · 그 칸의 세션 · 기기 관측).
type reachInfo struct {
	rung int
	cand store.DeviceCandidate
}

// reachAfterHandoff 는 대화 to 로 넘긴 뒤 받는 계정 recipients 가운데 하나라도 원장 초인종이 그 대화에 닿나다 - 계획기가 넘긴 차례를 울리는
// 판정(judge.ReachesAfterHandoff - 물은 세션 제한 사다리) 그대로다. 순수 함수다.
func reachAfterHandoff(per []accountLadder, recipients []string, to judge.CardSession) bool {
	for _, a := range per {
		if slices.Contains(recipients, a.Account) && judge.ReachesAfterHandoff(a.In, to) {
			return true
		}
	}
	return false
}

// receiverCandidates 는 카드의 넘길 후보와 그 상한 넘침이다(Receivers 의 머리말).
//
// ★ 후보마다 그 대화로 넘긴 **뒤**의 받는 계정으로 거른다(hold.HolderAfter - 넘기기 쓰기 planHandoff 와 같은 함수): 다른 대화가 쥔 카드는 넘기면
// 쥠이 풀려 받는 계정이 바뀐다. 그래서 받는 계정은 많아야 둘(쥠 유지 · 풂)이고, 기기 관측은 두 집합의 합에서 읽는다 - 목록이 「올바른 풀기를
// 실은 넘기기 쓰기가 받는 대상」과 같다.
func (s *Service) receiverCandidates(ctx context.Context, t *store.Tx, project, item string, hold judge.HandoffHold, rc *board.Receiver,
	now time.Time) ([]ReceiverCandidate, bool, error) {
	r := t.Reader()
	card, keys, err := cardSessionsIn(ctx, r, project, item)
	if err != nil {
		return nil, false, err
	}
	card.Asked = judge.AskedLimit{} // 제한 푼 범위 - 물은 세션 제한은 읽기 앞에서 비운다(순위에서만 풀지 않는다)
	recipientsOf := map[string][]string{}
	var accounts []string
	for _, h := range []string{hold.Holder, ""} {
		if _, ok := recipientsOf[h]; ok {
			continue
		}
		got, err := t.RecipientsAfter(project, item, h)
		if err != nil {
			return nil, false, err
		}
		recipientsOf[h] = got
		accounts = append(accounts, got...)
	}
	slices.Sort(accounts)
	accounts = slices.Compact(accounts)
	_, per, err := s.accountLadders(ctx, r, project, card, keys, accounts, now)
	if err != nil {
		return nil, false, err
	}
	rungs := ladderRungs(per)
	sc := ladderScopeOf(project, card, keys)
	rows, truncated, err := store.ReceiverSessionsIn(ctx, r, store.ReceiverSessionQuery{Project: sc.Project, Sessions: sc.Sessions, Pairs: sc.pairs()})
	if err != nil {
		return nil, false, err
	}
	// 대화마다 대표 세션 행: 사다리 칸에 선 세션, 그다음 기기 관측 후보(세션 id 작은 쪽), 그다음 원장 행(가장 새 행). 기기 관측 후보는 띄운
	// 자리(launch_rel)의 재료다.
	observed := map[store.MachineCC]store.DeviceCandidate{}
	for _, a := range per {
		for _, c := range a.Cands {
			k := store.MachineCC{Machine: c.Session.MachineID, CC: c.Session.CCSessionID}
			if prev, ok := observed[k]; k.CC != "" && (!ok || c.Session.ID < prev.Session.ID) {
				observed[k] = c
			}
		}
	}
	for k, ri := range rungs {
		observed[k] = ri.cand
	}
	sessions := map[store.MachineCC]string{}
	for k, c := range observed {
		sessions[k] = c.Session.ID
	}
	for _, row := range rows {
		k := store.MachineCC{Machine: row.Machine, CC: row.CC}
		if _, ok := sessions[k]; !ok {
			sessions[k] = row.Session
		}
	}
	scopes := map[string]bool{}
	byID := map[string]ReceiverCandidate{}
	var order []judge.ReceiverCandidate
	for k, id := range sessions {
		if k.Machine == rc.Machine && k.CC == rc.CC {
			continue // 지금 물은 대화 자신(칸 receiver)
		}
		tgt, ok, err := t.HandoffTargetOf(id)
		if err != nil {
			return nil, false, err
		}
		if !ok {
			continue
		}
		inScope, seen := scopes[tgt.Project]
		if !seen {
			if inScope, err = pickInScope(ctx, t.Scope(), tgt.Project, project); err != nil {
				return nil, false, err
			}
			scopes[tgt.Project] = inScope
		}
		recipients := recipientsOf[hold.HolderAfter(tgt.Target.Session.CardSession)]
		if judge.HandoffFit(tgt.Target, judge.HandoffCard{Recipients: recipients, InScope: inScope}, now) != "" {
			continue
		}
		c := ReceiverCandidate{Session: id, Machine: k.Machine, MachineName: tgt.MachineName, CC: k.CC,
			Label: board.ConversationLabel(tgt.MachineName, k.Machine, k.CC), Project: tgt.Project, Claims: []model.ItemRef{},
			ClearedOfCurrent: rc.Cleared != "" && k.Machine == rc.Machine && k.CC == rc.Cleared}
		if until, last, _ := judge.AliveAt(tgt.Target.Seen, now); last != nil {
			c.LastSeen = last
			if !until.IsZero() {
				c.AliveUntil = &until
			}
		}
		if reachAfterHandoff(per, recipients, judge.CardSession{ID: id, Machine: k.Machine, CC: k.CC}) {
			c.Rung, c.Reachable, c.LaunchRel = judge.RungOffLadder, true, observed[k].Obs.LaunchRel
			if ri, ok := rungs[k]; ok {
				c.Rung = ri.rung
			}
		}
		byID[id] = c
		order = append(order, judge.ReceiverCandidate{Session: id, Rung: c.Rung, LastSeen: c.LastSeen, Cleared: c.ClearedOfCurrent})
	}
	rec := judge.OrderReceiverCandidates(order, judge.ReceiverState(rc.State))
	order, rec, clipped := clipKeepingRecommended(order, rec, ReceiverCandidatesMax)
	truncated = truncated || clipped
	convs := make([]store.MachineCC, 0, len(order))
	for _, o := range order {
		c := byID[o.Session]
		convs = append(convs, store.MachineCC{Machine: c.Machine, CC: c.CC})
	}
	claims, err := store.ConversationClaimsIn(ctx, r, convs)
	if err != nil {
		return nil, false, err
	}
	// 쥔 카드 좌표는 카드 프로젝트의 읽기 범위(워크스페이스 관문 - 보드의 다른 카드 좌표와 같은 판정) 안만 싣고 밖은 수만 남긴다.
	claimScopes := map[string]bool{project: true}
	out := make([]ReceiverCandidate, 0, len(order))
	for i, o := range order {
		c := byID[o.Session]
		c.Recommended = i == rec
		for _, ref := range claims[store.MachineCC{Machine: c.Machine, CC: c.CC}] {
			in, ok := claimScopes[ref.Project]
			if !ok {
				if in, err = pickInScope(ctx, t.Scope(), project, ref.Project); err != nil {
					return nil, false, err
				}
				claimScopes[ref.Project] = in
			}
			if in {
				c.Claims = append(c.Claims, ref)
			} else {
				c.ClaimsOutOfScope++
			}
		}
		out = append(out, c)
	}
	return out, truncated, nil
}

// clipKeepingRecommended 는 순서대로 놓인 후보 order(추천 자리 rec, 없으면 -1)를 max 개로 자른다. 추천은 자르기에서 빠지지 않는다 - 상한 밖이면
// 남는 마지막 자리로 올리고 나머지 순서는 그대로 둔다. 잘린 순서 · 그 안의 추천 자리 · 잘렸나를 낸다. 순수 함수다.
func clipKeepingRecommended(order []judge.ReceiverCandidate, rec, max int) ([]judge.ReceiverCandidate, int, bool) {
	if len(order) <= max {
		return order, rec, false
	}
	if rec >= max {
		moved := order[rec]
		copy(order[max:rec+1], order[max-1:rec])
		order[max-1], rec = moved, max-1
	}
	return order[:max], rec, true
}

// sameAskerCards 는 프로젝트 project 의 다른 열린 물은 차례 카드 가운데 받을 세션이 rc 의 대화와 같은 것이다(id 순, 상한 ReceiverSameAskerMax
// - 넘으면 clipped). 물은 대화가 없는 차례(none · legacy)는 빈 목록이다.
func sameAskerCards(ctx context.Context, t *store.Tx, project, item string, rc *board.Receiver) ([]ReceiverSameAsker, bool, error) {
	out := []ReceiverSameAsker{}
	if rc.CC == "" {
		return out, false, nil
	}
	asked, err := store.AskedByIn(ctx, t.Reader(), project, store.MachineCC{Machine: rc.Machine, CC: rc.CC})
	if err != nil {
		return nil, false, err
	}
	for _, a := range asked {
		if a.Item == item {
			continue
		}
		if len(out) == ReceiverSameAskerMax {
			return out, true, nil
		}
		it, err := t.GetItem(project, a.Item)
		if err != nil {
			return nil, false, err
		}
		hold, err := receiverHold(t, project, a.Item)
		if err != nil {
			return nil, false, err
		}
		out = append(out, ReceiverSameAsker{Project: project, Item: a.Item, Title: it.Title, Turn: a.Open.Turn, Mark: a.Open.Mark, Hold: hold})
	}
	return out, false, nil
}
