package service

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/board"
	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/store"
)

// 물은 세션 넘기기 - 사람이 열린 물은 차례의 받을 대화를 다른 대화로 바꾸는 쓰기(POST /api/v1/handoffs · /ui/handoff)와, pick 한 세션이
// 받을 세션 없는 답을 맡는 대기열(pickExplicit 의 pickQueue)이다(DESIGN 「넘기기와 대기열」). 판정은 judge(HandoffFit · HandoffStep), 기록은
// store 의 HandAsker 하나다. 넘기기는 차례를 바꾸지 않는다 - 물은 세션만 덮는다.

// 넘기기의 거절 코드다(409 · 400). 카드 상태 · 쥠 코드는 회수(recover.go) · 사람 동작(human_act.go)의 것을 같이 쓴다(item_closed ·
// turn_changed · claim_changed).
const (
	CodeNotAskedTurn  = "not_asked_turn"
	CodeHeldByOther   = "held_by_other"
	CodeTargetChanged = "target_changed"
	CodeTargetUnfit   = "target_unfit"
	CodeTargetGone    = "target_gone"
	// CodeAskerUnfit 은 pick 대기열이 받을 대화를 정하지 못한 거절이다(409). 아무것도 안 쓴 거절이고 받을 대화가 서면(조정 대화가 살아나면)
	// 같은 요청이 선다.
	CodeAskerUnfit = "asker_unfit"
)

// HandoffCardsMax 는 넘기기 요청 하나의 카드 상한이다.
const HandoffCardsMax = 50

// HandoffTo 는 받을 대상이다: 원장 세션 행 id 와 화면이 그린 그 행의 cc(지금 cc 와 다르면 409 target_changed - 그 사이 /clear 했다).
type HandoffTo struct {
	Session string `json:"session"`
	CC      string `json:"cc"`
}

// HandoffRelease 는 화면이 본 쥠이다(점유 세션 · 선점 시각) - 확인 창에서 「넘기면 이 쥠도 푼다」를 받은 카드만 싣는다.
type HandoffRelease struct {
	Holder string    `json:"holder"`
	Since  time.Time `json:"since"`
}

// HandoffCard 는 넘길 카드 한 장과 화면이 그린 기대값이다(차례 · 세대 · 풀 쥠).
type HandoffCard struct {
	Project      string          `json:"project"`
	Item         string          `json:"item"`
	ExpectedTurn int64           `json:"expected_turn"`
	ExpectedMark int64           `json:"expected_mark"`
	Release      *HandoffRelease `json:"release,omitempty"`
}

// HandoffInput 은 넘기기 요청 하나다. Idem 은 업무 트랜잭션 멱등 몫(보드 이름 공간 - 키가 비면 안 읽고 안 쓴다)이다.
type HandoffInput struct {
	To    HandoffTo
	Cards []HandoffCard
	Idem  TxIdem
}

// HandoffCardResult 는 카드 한 장의 결과다. Result 는 handed · unchanged, Note 는 넘김 노트 id, Released 는 풀은 쥠의 회수 판단 id,
// ReleasedHolder 는 풀은 쥠의 점유 세션이다(같은 키 재생 때 그 회수의 인가를 지금 주체로 다시 잰다). Receiver 는 같은 Tx 에서 다시 읽은 값이다.
type HandoffCardResult struct {
	Project        string         `json:"project"`
	Item           string         `json:"item"`
	Result         string         `json:"result"`
	Turn           int64          `json:"turn"`
	Mark           int64          `json:"mark"`
	Note           *string        `json:"note"`
	Released       *string        `json:"released"`
	ReleasedHolder string         `json:"released_holder,omitempty"`
	Receiver       board.Receiver `json:"receiver"`
}

// HandoffTarget 은 응답의 받을 대상이다(지금 값 - cc 는 대조를 지난 값).
type HandoffTarget struct {
	Session    string     `json:"session"`
	Machine    string     `json:"machine"`
	CC         string     `json:"cc"`
	Label      string     `json:"label"`
	AliveUntil *time.Time `json:"alive_until,omitempty"`
}

// HandoffResult 는 넘기기 응답 200 이다.
type HandoffResult struct {
	To    HandoffTarget       `json:"to"`
	Cards []HandoffCardResult `json:"cards"`
}

// handoffCardNow 는 409 의 current 에 싣는 카드 한 장의 지금 값이다. Result 는 그 카드의 판정(거절 코드 · 받을 대상 사유 · ok)이다.
type handoffCardNow struct {
	Project     string         `json:"project"`
	Item        string         `json:"item"`
	Result      string         `json:"result"`
	Why         judge.FitWhy   `json:"why,omitempty"`
	Turn        int64          `json:"turn"`
	Mark        int64          `json:"mark"`
	Receiver    board.Receiver `json:"receiver"`
	Holder      string         `json:"holder,omitempty"`
	HolderLabel string         `json:"holder_label,omitempty"`
	// HolderMachine · HolderCC 는 점유 세션 행의 지금 대화다(ReceiverHold 의 machine · cc 와 같은 칸 - 화면의 쥠 풀기 판정 재료).
	HolderMachine string     `json:"holder_machine,omitempty"`
	HolderCC      string     `json:"holder_cc,omitempty"`
	Since         *time.Time `json:"since,omitempty"`
}

// handoffNow 는 409 의 current 다(대상과 장마다의 지금 값).
type handoffNow struct {
	To    *HandoffTarget   `json:"to,omitempty"`
	Cards []handoffCardNow `json:"cards,omitempty"`
}

// normalized 는 요청 꼴을 잰다(Tx 앞 - 400). 카드 1~HandoffCardsMax 장, (project, item) 중복 없음, 기대값은 양수, 풀 쥠은 두 칸 다.
func (in HandoffInput) normalized() (HandoffInput, error) {
	bad := func(reason string) (HandoffInput, error) {
		return in, &RecoverBadRequestError{Code: "bad_request", Reason: reason,
			Guidance: "넘길 후보 읽기(GET /api/v1/receivers)의 receiver 로 turn · mark 를 싣고, 받을 대상은 그 후보의 세션 행 id 와 cc 를 싣는다."}
	}
	in.To.Session, in.To.CC = strings.TrimSpace(in.To.Session), strings.TrimSpace(in.To.CC)
	switch {
	case in.To.Session == "" || in.To.CC == "":
		return bad("받을 대상(to.session · to.cc)이 비었다")
	case len(in.Cards) == 0:
		return bad("넘길 카드가 없다")
	case len(in.Cards) > HandoffCardsMax:
		return bad(fmt.Sprintf("카드는 한 번에 %d 장까지다(%d 장)", HandoffCardsMax, len(in.Cards)))
	}
	seen := map[model.ItemRef]bool{}
	cards := make([]HandoffCard, len(in.Cards))
	for i, c := range in.Cards {
		c.Project, c.Item = strings.TrimSpace(c.Project), strings.TrimSpace(c.Item)
		k := model.ItemRef{Project: c.Project, Item: c.Item}
		switch {
		case c.Project == "" || c.Item == "":
			return bad(fmt.Sprintf("카드 %d 의 project · item 이 비었다", i+1))
		case seen[k]:
			return bad(fmt.Sprintf("카드 %s/%s 가 두 번 실렸다", clip(c.Project, 64), clip(c.Item, 64)))
		case c.ExpectedTurn <= 0 || c.ExpectedMark <= 0:
			return bad(fmt.Sprintf("카드 %s/%s 의 expected_turn · expected_mark 는 양수다", clip(c.Project, 64), clip(c.Item, 64)))
		case c.Release != nil && (strings.TrimSpace(c.Release.Holder) == "" || c.Release.Since.IsZero()):
			return bad(fmt.Sprintf("카드 %s/%s 의 release 는 holder 와 since 를 함께 싣는다", clip(c.Project, 64), clip(c.Item, 64)))
		}
		seen[k] = true
		cards[i] = c
	}
	in.Cards = cards
	return in, nil
}

// Handoff 는 카드들의 열린 물은 차례를 받을 대상 대화 하나로 넘긴다 - 요청 하나가 원자 단위다(한 장이라도 거절이면 전부 409, 쓰기 0).
// 순서(DESIGN 「넘기기와 대기열」): 요청 꼴(400) → Tx · 지금 주체 → 같은 키 재생(첫 응답의 카드마다 지금 주체로 사람 동작 · 풀은 쥠의 회수
// 인가를 다시 잰다) → 카드마다 항목 · 인가 → 대상 한 번(404 · cc 대조) → 카드마다 판정(HandoffFit · HandoffStep) → 다 지나면 쓰기(풀 쥠의
// 회수 · 넘기기 기록 · 넘김 노트) → 다시 읽어 응답 · 멱등 기록. 울림은 두 입구 모두 늘 원장(ledger)이다 - 입구 판정(judge.RingByEntry)이
// 정한다(머리와 무관).
func (s *Service) Handoff(ctx context.Context, in HandoffInput) (TxOutcome[HandoffResult], error) {
	in, err := in.normalized()
	if err != nil {
		return TxOutcome[HandoffResult]{}, err
	}
	// 풀 쥠의 점유 세션 신호는 트랜잭션 밖에서 읽는다(회수와 같은 까닭 - 쓰기 잠금을 쥔 채 신호 표를 기다리지 않는다). 잠금 안 판정이 지금
	// 점유자가 본 점유자와 같을 때만 풀기를 받으므로 이 관측은 같은 세션의 것이다.
	signals := map[string]string{}
	for _, c := range in.Cards {
		if c.Release != nil {
			if _, ok := signals[c.Release.Holder]; !ok {
				at, observed := s.lastSignal(ctx, c.Release.Holder)
				signals[c.Release.Holder] = signalObservation(at, observed, s.now())
			}
		}
	}
	out, err := retakeTxIdem(func(attempt int) (TxOutcome[HandoffResult], error) { return s.handoffOnce(ctx, in, signals, attempt) })
	if err != nil {
		return TxOutcome[HandoffResult]{}, err
	}
	handed := 0
	for _, c := range out.Result.Cards {
		if c.Result == string(judge.HandoffHanded) {
			handed++
		}
	}
	s.log.InfoContext(ctx, "물은 세션 넘기기", "to", clip(in.To.Session, 64), "cards", len(in.Cards), "handed", handed,
		"replayed", out.Replayed)
	return out, nil
}

// handoffPlan 은 카드 한 장의 판정과 그 재료다(쓰기 앞에 다 짓는다).
type handoffPlan struct {
	card  HandoffCard
	open  judge.AskedOpen
	hold  judge.HandoffHold
	step  judge.HandoffResult
	fit   judge.FitWhy
	label string // 앞 물은 대화 표지(노트)
}

// handoffOnce 는 Handoff 의 쓰기 트랜잭션 한 번이다.
func (s *Service) handoffOnce(ctx context.Context, in HandoffInput, signals map[string]string, attempt int) (TxOutcome[HandoffResult], error) {
	var out TxOutcome[HandoffResult]
	err := s.st.Tx(ctx, func(t *store.Tx) error {
		who, err := t.RequireActor(store.Actor{Principal: principalOf(ctx)}, s.now())
		if err != nil {
			return err
		}
		owner, err := t.OwnerAccount()
		if err != nil {
			return err
		}
		done, err := replayTxIdem(t, in.Idem, txIdemConflict(), &out)
		if err != nil {
			return err
		}
		if done {
			return s.reauthorizeHandoff(ctx, t, who, owner, out.Result)
		}
		items := make([]model.Item, len(in.Cards))
		for i, c := range in.Cards {
			if items[i], err = t.GetItem(c.Project, c.Item); err != nil {
				return err
			}
			if err := authorizeHumanAct(who, owner, items[i].Assignee, board.ActHandoff); err != nil {
				return err
			}
		}
		now := s.now()
		tgt, ok, err := t.HandoffTargetOf(in.To.Session)
		if err != nil {
			return err
		}
		if !ok {
			return &store.NotFoundError{Kind: store.NFSession, ID: in.To.Session}
		}
		to := handoffTargetView(tgt, now)
		if tgt.Target.Session.CC != in.To.CC {
			return &RecoverConflictError{Code: CodeTargetChanged,
				Reason:   fmt.Sprintf("받을 대상 세션의 대화가 바뀌었다(화면 %s, 지금 %s - 그 사이 /clear)", clip(in.To.CC, 64), clip(to.CC, 64)),
				Guidance: "받을 후보를 다시 읽고 고른다.", Current: handoffNow{To: &to}}
		}
		target := tgt.Target.Session.CardSession
		plans := make([]handoffPlan, len(in.Cards))
		for i, c := range in.Cards {
			if plans[i], err = s.planHandoff(ctx, t, c, items[i], tgt, now); err != nil {
				return err
			}
		}
		if err := handoffRefusal(t, plans, &to, now); err != nil {
			return err
		}
		// 풀 쥠은 회수와 같은 인가를 지난다(실제 점유자로 - 회수 · 재생과 같은 순서: 본 값 대조 409 뒤 403). 쓰기 앞에 다 잰다.
		for _, p := range plans {
			if p.step.Release {
				if err := s.authorizeReclaimTx(ctx, t, who, p.hold.Holder, "handoff"); err != nil {
					return err
				}
			}
		}
		res := HandoffResult{To: to, Cards: make([]HandoffCardResult, len(plans))}
		for i, p := range plans {
			r := HandoffCardResult{Project: p.card.Project, Item: p.card.Item, Result: string(p.step.Kind)}
			if p.step.Kind == judge.HandoffHanded || p.step.Release {
				if err := s.writeHandoff(t, p, target, to.Label, who, signals, now, &r); err != nil {
					return err
				}
			}
			open, err := t.AskedTurn(p.card.Project, p.card.Item)
			if err != nil {
				return err
			}
			r.Turn, r.Mark = open.Turn, open.Mark
			r.Receiver = board.ReceiverOf(judge.Receiver(open, tgt.Target.Seen, now), to.Label, "", board.Waiting{})
			res.Cards[i] = r
		}
		return sealTxIdem(s, t, in.Idem, attempt, http.StatusOK, res, &out)
	})
	if err != nil {
		return TxOutcome[HandoffResult]{}, err
	}
	return out, nil
}

// planHandoff 는 카드 한 장을 대상 tgt 로 넘길 수 있나를 판정한다(쓰지 않는다). 받는 계정은 쓰기 **뒤**의 쥔 세션으로 잰다(다른 대화의 쥠은
// 풀린다 - judge.HandoffHold.HolderAfter) - 넘김 노트의 알림이 실제로 갈 계정이다.
func (s *Service) planHandoff(ctx context.Context, t *store.Tx, c HandoffCard, it model.Item, tgt store.HandoffTargetRow,
	now time.Time) (handoffPlan, error) {
	p := handoffPlan{card: c}
	var err error
	if p.open, err = t.AskedTurn(c.Project, c.Item); err != nil {
		return p, err
	}
	if p.hold, err = t.HandoffHoldOf(c.Project, c.Item); err != nil {
		return p, err
	}
	want := judge.HandoffWant{ExpectTurn: c.ExpectedTurn, ExpectMark: c.ExpectedMark}
	if r := c.Release; r != nil {
		want.Release = &judge.HandoffRelease{Holder: r.Holder, Since: r.Since}
	}
	target := tgt.Target.Session.CardSession
	p.step = judge.HandoffStep(p.open, it.State.Closed(), p.hold, want, target)
	// 받는 계정은 「이 대상으로 넘긴 뒤」의 쥠으로 잰다(judge.HandoffHold.HolderAfter - 후보 읽기와 같은 함수). 풀기를 안 실어 거절될 카드도
	// 같은 값이다 - 그래야 거절 코드가 「쥠도 푼다」(held_by_other)이고, 받는 계정 층의 거절이 지금 쥔 대화의 계정으로 새지 않는다.
	recipients, err := t.RecipientsAfter(c.Project, c.Item, p.hold.HolderAfter(target))
	if err != nil {
		return p, err
	}
	inScope, err := pickInScope(ctx, t.Scope(), tgt.Project, c.Project)
	if err != nil {
		return p, err
	}
	p.fit = judge.HandoffFit(tgt.Target, judge.HandoffCard{Recipients: recipients, InScope: inScope}, now)
	return p, nil
}

// pickInScope 는 프로젝트 self 의 세션이 프로젝트 target 을 pick 할 수 있나다(워크스페이스 관문의 핵심 targetReach - 쓰기 관문과 같은 판정).
func pickInScope(ctx context.Context, r store.ScopeReader, self, target string) (bool, error) {
	exists, refusal, err := targetReach(ctx, r, self, target, func() (judge.Roster, error) { return rosterFrom(ctx, r, self) })
	if err != nil {
		return false, err
	}
	return exists && refusal == nil, nil
}

// handoffRefusal 은 장마다의 판정 가운데 하나라도 거절이면 409 다(요청 순서의 첫 거절 코드, current 에 장마다의 지금 값). 받을 대상 판정
// (HandoffFit)이 카드 판정(HandoffStep)보다 앞선다.
func handoffRefusal(t *store.Tx, plans []handoffPlan, to *HandoffTarget, now time.Time) error {
	code := ""
	reason := ""
	for _, p := range plans {
		if c, r := planRefusal(p); c != "" && code == "" {
			code, reason = c, fmt.Sprintf("카드 %s/%s: %s", clip(p.card.Project, 64), clip(p.card.Item, 64), r)
		}
	}
	if code == "" {
		return nil
	}
	cur := handoffNow{To: to, Cards: make([]handoffCardNow, len(plans))}
	for i, p := range plans {
		c, _ := planRefusal(p)
		if c == "" {
			c = "ok"
		}
		n := handoffCardNow{Project: p.card.Project, Item: p.card.Item, Result: c, Why: p.fit, Turn: p.open.Turn, Mark: p.open.Mark}
		var err error
		if n.Receiver, err = receiverNow(t, p.open, now); err != nil {
			return err
		}
		if p.hold.Holder != "" {
			since := p.hold.Since
			n.Holder, n.Since, n.HolderMachine, n.HolderCC = p.hold.Holder, &since, p.hold.HolderConv.Machine, p.hold.HolderConv.CC
			if n.HolderLabel, err = conversationLabel(t, p.hold.HolderConv); err != nil {
				return err
			}
		}
		cur.Cards[i] = n
	}
	return &RecoverConflictError{Code: code, Reason: "넘기지 못했다 - " + reason,
		Guidance: "아무것도 쓰지 않았다. current 의 장마다 지금 값으로 다시 그린 뒤 고른다(자동 재시도 없음).", Current: cur}
}

// planRefusal 은 카드 한 장의 거절 코드와 글이다(빈 글이면 넘기거나 그대로 둔다).
func planRefusal(p handoffPlan) (code, reason string) {
	switch p.fit {
	case "":
	case judge.FitTargetGone:
		return CodeTargetGone, "받을 대화가 살아 있지 않다"
	default:
		return CodeTargetUnfit, fitWhyText(p.fit)
	}
	if !p.step.Kind.Refused() {
		return "", ""
	}
	switch p.step.Kind {
	case judge.HandoffItemClosed:
		return CodeItemClosed, "닫힌 카드다"
	case judge.HandoffNotAskedTurn:
		return CodeNotAskedTurn, "열린 물은 차례가 아니다"
	case judge.HandoffTurnChanged:
		return CodeTurnChanged, "그 사이 차례가 바뀌었다"
	case judge.HandoffHeldByOther:
		return CodeHeldByOther, "다른 대화가 쥐고 있다 - 넘기려면 쥠도 푼다"
	case judge.HandoffClaimChanged:
		return CodeClaimChanged, "본 쥠과 지금 쥠이 다르다"
	case judge.HandoffReceiverChanged:
		return CodeReceiverChanged, "그 사이 받을 대화가 바뀌었다"
	}
	return string(p.step.Kind), "넘기지 못한다"
}

// fitWhyText 는 받을 대상 판정 사유의 글이다.
func fitWhyText(why judge.FitWhy) string {
	switch why {
	case judge.FitNotCoordinator:
		return "그 대화는 조정 세션이 아니다"
	case judge.FitOutOfBounds:
		return "그 세션이 닫혔거나 기기가 철회됐다"
	case judge.FitNoRecipient:
		return "이 카드의 알림이 어느 계정에도 안 간다 - 담당자를 정하거나 옮긴다"
	case judge.FitNotRecipient:
		return "그 세션의 계정은 이 카드의 알림을 받지 않는다"
	case judge.FitOutOfScope:
		return "그 세션은 이 카드의 프로젝트를 집을 수 없다"
	case judge.FitTargetGone:
		return "그 대화가 살아 있지 않다"
	case judge.FitNoCoordinator:
		return "이 대화도 띄운 대화도 조정 세션이 아니다"
	}
	return string(why)
}

// writeHandoff 는 카드 한 장의 넘기기 쓰기다: 풀 쥠이 있으면 회수와 같은 함수(reserveReclaim · reclaimTx), 넘기면(handed) 넘기기 기록
// (HandAsker - 옛 임대 끝내기 · 계획 신호)과 넘김 노트(addNoteTx - 받는 계정의 댓글 알림). 쥠만 푸는 판정(released - 받을 대화가 이미 대상)은
// 회수만 쓴다 - 넘기기 기록이 없어 세대가 그대로다.
func (s *Service) writeHandoff(t *store.Tx, p handoffPlan, target judge.CardSession, label string, who auth.Principal,
	signals map[string]string, now time.Time, r *HandoffCardResult) error {
	var released string
	if p.step.Release {
		holderLabel, err := conversationLabel(t, p.hold.HolderConv)
		if err != nil {
			return err
		}
		w := reclaimWrite{Project: p.card.Project, Item: p.card.Item, Holder: p.hold.Holder, Reason: "보드 넘기기 -> " + label, Who: who,
			Since: p.hold.Since, Signal: signals[p.hold.Holder], Now: now}
		reserveReclaim(t, w)
		j, err := reclaimTx(t, w)
		if err != nil {
			return err
		}
		r.Released, r.ReleasedHolder = &j.ID, p.hold.Holder
		released = fmt.Sprintf("\n풀은 쥠: %s (%s)", holderLabel, p.hold.Since.UTC().Format(time.RFC3339))
	}
	if p.step.Kind != judge.HandoffHanded {
		return nil
	}
	if _, err := t.HandAsker(store.HandoffWrite{Project: p.card.Project, Item: p.card.Item, From: p.open, To: target,
		Via: judge.HandedBoard, By: who.AccountID, At: now}); err != nil {
		return err
	}
	prev, err := previousAskerLabel(t, p.open)
	if err != nil {
		return err
	}
	j, _, err := s.addNoteTx(t, who.AccountID, p.card.Item, model.Judgment{
		Project: p.card.Project, At: now, Kind: model.JudgmentDecision,
		Title: board.NoteTitle(board.HandoffPrefix + label),
		Body:  board.HandoffPrefix + label + "\n앞 물은 대화: " + prev + released,
		Links: []model.JudgmentLink{{TargetKind: "item", TargetID: p.card.Item}},
	})
	if err != nil {
		return err
	}
	r.Note = &j.ID
	return nil
}

// previousAskerLabel 은 넘기기 앞 물은 세션의 노트 표지다: 대화 표지 · 「없음」(물은 세션 없음) · 「옛 기록」(물은 세션 기록 앞의 차례).
func previousAskerLabel(t *store.Tx, open judge.AskedOpen) (string, error) {
	switch {
	case !open.Asked.Only:
		return "옛 기록", nil
	case open.Asked.Asker == nil:
		return "없음", nil
	}
	return conversationLabel(t, *open.Asked.Asker)
}

// conversationLabel 은 대화 c 의 표지다(board.ConversationLabel - 기기 이름은 이 Tx 에서 읽는다).
func conversationLabel(t *store.Tx, c judge.CardSession) (string, error) {
	name, err := t.MachineName(c.Machine)
	if err != nil {
		return "", err
	}
	return board.ConversationLabel(name, c.Machine, c.CC), nil
}

// handoffTargetView 는 응답의 받을 대상이다(지금 cc · 표지 · 살아 있는 끝).
func handoffTargetView(tgt store.HandoffTargetRow, now time.Time) HandoffTarget {
	ts := tgt.Target.Session
	out := HandoffTarget{Session: ts.ID, Machine: ts.Machine, CC: ts.CC,
		Label: board.ConversationLabel(tgt.MachineName, ts.Machine, ts.CC)}
	if until, _, _ := judge.AliveAt(tgt.Target.Seen, now); !until.IsZero() {
		out.AliveUntil = &until
	}
	return out
}

// receiverNow 는 카드의 지금 물은 차례 open 의 받을 세션이다(물은 대화의 관측 · 표지를 이 Tx 에서 읽는다 - 409 current).
func receiverNow(t *store.Tx, open judge.AskedOpen, now time.Time) (board.Receiver, error) {
	a := open.Asked.Asker
	if a == nil {
		return board.ReceiverOf(judge.Receiver(open, nil, now), "", "", board.Waiting{}), nil
	}
	seen, err := t.ConversationSeen(a.Machine, a.CC)
	if err != nil {
		return board.Receiver{}, err
	}
	label, err := conversationLabel(t, *a)
	if err != nil {
		return board.Receiver{}, err
	}
	return board.ReceiverOf(judge.Receiver(open, seen, now), label, "", board.Waiting{}), nil
}

// reauthorizeHandoff 는 같은 키 재생 앞의 재인가다(B1): 첫 응답의 카드마다 지금 주체로 사람 동작 인가(지금 담당자)를, 쥠을 풀었던 카드면
// 그 점유 세션의 회수 인가를 다시 잰다. 하나라도 거절이면 그 거절이다 - 재생하지 않는다(강등 · 담당자 바뀜 뒤 옛 키로 성공을 받지 않게).
func (s *Service) reauthorizeHandoff(ctx context.Context, t *store.Tx, who auth.Principal, owner string, res HandoffResult) error {
	for _, c := range res.Cards {
		it, err := t.GetItem(c.Project, c.Item)
		if err != nil {
			return err
		}
		if err := authorizeHumanAct(who, owner, it.Assignee, board.ActHandoff); err != nil {
			return err
		}
		if c.ReleasedHolder != "" {
			if err := s.authorizeReclaimTx(ctx, t, who, c.ReleasedHolder, "handoff"); err != nil {
				return err
			}
		}
	}
	return nil
}

// AskerUnfitError 는 pick 대기열이 받을 대화를 정하지 못한 거절이다(409 asker_unfit): 받을 세션이 없거나 조용한 차례의 답을 이 pick 이
// 맡으려 했는데, 이 대화(무인 작업자면 띄운 조정 대화)가 조정 세션이 아니거나 받을 대상 판정(HandoffFit)을 못 지났다. 선점 · 답 확인 ·
// 시도 이벤트 앞이다 - 원장 변화는 pick 의 실패 계측 하나뿐이다.
type AskerUnfitError struct {
	Project, Item string
	Why           judge.FitWhy // judge.FitNoCoordinator 면 받을 대화를 정하지 못했다(조정 대화 없음)
}

func (e *AskerUnfitError) Error() string { return e.Message() }

// Message 는 409 의 message 다.
func (e *AskerUnfitError) Message() string {
	return fmt.Sprintf("카드 %s 는 받을 세션이 없는 답이다 - 이 대화가 맡을 수 없다(%s)", clip(e.Item, 200), fitWhyText(e.Why))
}

// Guidance 는 409 의 처방이다.
func (e *AskerUnfitError) Guidance() string {
	return "조정 대화에서 집거나, 사람이 보드에서 받을 대화로 넘긴다. 받을 대화가 서면 같은 요청이 선다."
}

// Current 는 409 의 current 다.
func (e *AskerUnfitError) Current() any { return map[string]any{"why": string(e.Why)} }

// queueVerdict 는 pick 대기열의 받을 대화 판정이다: 받을 대화 재료(row - 조정 대화가 없으면 nil), 거절 사유(why - 빈 글이면 맞다, 받을
// 대화 없음은 judge.FitNoCoordinator), 계정 없는 대화의 받는 계정 층 거절(keep - judge.QueueAccountless, 기록 없이 집는다).
type queueVerdict struct {
	row  *store.HandoffTargetRow
	why  judge.FitWhy
	keep bool
}

// judgeQueue 는 세션 session 이 카드 (project, item)을 지금 now 에 집는다면의 pick 대기열 판정이다(쓰지 않는다). 카드 하나의 길이다 -
// 여러 카드는 newQueueJudge 하나로 잰다(queueJudge.of).
func (s *Service) judgeQueue(ctx context.Context, t *store.Tx, project, item, session string, now time.Time) (queueVerdict, error) {
	return s.newQueueJudge(t, session, now).of(ctx, project, item)
}

// queueJudge 는 한 Tx 안에서 한 세션의 pick 대기열 판정을 카드마다 낸다. 받을 대화는 진입 기록과 같은 규칙(judge.AskerSessionOf - 무인
// 작업자는 카드를 띄운 조정 대화로 접는다)이고 받을 대상 판정(HandoffFit)을 지나야 한다(쓴 대화 자신이면 생존 · 경계는 재지 않는다).
// 명시 선점(pickQueue - 쓰기 Tx) · 추천의 미리 보기(askerPreview) · notices 의 대기열 인수 후보(asks)가 이 하나로 잰다.
//
// ★ 카드와 무관한 재료는 세션당 한 번 읽는다: 쓴 대화 몫(store.QueueWriter - 쓴 세션 행 · 띄움 관측 · 받을 대상이 그 대화 자신일 때의
// 재료)과 범위 판정(받을 대화의 프로젝트, 카드 프로젝트) 쌍마다 한 번. 카드마다 읽는 것은 띄운 대화 칸(쓴 대화가 조정 대화가 아닐 때)과
// 그 카드의 알림 받을 계정뿐이다.
type queueJudge struct {
	t       *store.Tx
	session string
	now     time.Time
	writer  *store.QueueWriter
	inScope map[[2]string]bool
}

func (s *Service) newQueueJudge(t *store.Tx, session string, now time.Time) *queueJudge {
	return &queueJudge{t: t, session: session, now: now, writer: store.NewQueueWriter(session), inScope: map[[2]string]bool{}}
}

// of 는 카드 (project, item)의 대기열 판정이다.
func (q *queueJudge) of(ctx context.Context, project, item string) (queueVerdict, error) {
	row, err := q.t.QueueTargetBy(project, item, q.writer)
	if err != nil || row == nil {
		return queueVerdict{why: judge.FitNoCoordinator}, err
	}
	recipients, err := q.t.RecipientsAfter(project, item, q.session)
	if err != nil {
		return queueVerdict{}, err
	}
	key := [2]string{row.Project, project}
	inScope, ok := q.inScope[key]
	if !ok {
		if inScope, err = pickInScope(ctx, q.t.Scope(), row.Project, project); err != nil {
			return queueVerdict{}, err
		}
		q.inScope[key] = inScope
	}
	why := judge.HandoffFit(row.Target, judge.HandoffCard{Recipients: recipients, InScope: inScope}, q.now)
	if judge.QueueAccountless(row.Target, why) {
		return queueVerdict{row: row, keep: true, why: why}, nil
	}
	return queueVerdict{row: row, why: why}, nil
}

// unfit 은 판정이 대기열을 막는 사유다(빈 글이면 집는다 - 맞거나 계정 없는 대화의 기록 없는 집기).
func (v queueVerdict) unfit() judge.FitWhy {
	if v.keep {
		return ""
	}
	return v.why
}

// pickQueue 는 pick 관문 판정이 대기열(OpenNoAsker · OpenAskerGone)이면 받을 대화를 정해 넘기기 쓰기 재료를 낸다 - 판정만 하고 쓰지
// 않는다(ClaimItem **앞**에서 부르고, 쓰기는 ClaimItem 뒤 같은 Tx 의 HandAsker). 대기열이 아니면 nil 이다. 판정은 judgeQueue 하나다 - 막히면
// AskerUnfitError, 계정 없는 대화의 받는 계정 층 거절(judge.QueueAccountless)은 nil(기록 없이 집는다)이다.
func (s *Service) pickQueue(ctx context.Context, t *store.Tx, project, item, session string, in judge.GateInput,
	v judge.GateVerdict) (*store.HandoffWrite, error) {
	if !v.Queued() {
		return nil, nil
	}
	qv, err := s.judgeQueue(ctx, t, project, item, session, in.Now)
	switch {
	case err != nil:
		return nil, err
	case qv.unfit() != "":
		return nil, &AskerUnfitError{Project: project, Item: item, Why: qv.unfit()}
	case qv.keep:
		s.log.InfoContext(ctx, "pick 대기열: 계정 없는 대화라 받을 대화를 기록하지 않고 집는다", "project", clip(project, 64),
			"item", clip(item, 64), "session", clip(session, 64), "why", string(qv.why))
		return nil, nil
	}
	return &store.HandoffWrite{Project: project, Item: item, From: in.Open(), To: qv.row.Target.Session.CardSession, Via: judge.HandedPick,
		By: principalOf(ctx).AccountID, Session: session, At: in.Now}, nil
}
