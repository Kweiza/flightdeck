package judge

import (
	"slices"
	"strings"
	"time"
)

// 물은 세션 넘기기 - 열린 물은 차례의 받을 대화를 바꾸는 판정이다(DESIGN 「넘기기와 대기열」). 순수 함수만 둔다. 재료(카드의 물은 차례 ·
// 대상 세션 행 · 받는 계정 · pick 범위 · 살아 있는 선점 · 대화 관측)는 store 가 쓰기 Tx 안에서 읽고, 기록은 store 의 HandAsker 하나가 쓴다.
//
// ★ 넘기기는 차례(처음 진입 id)를 바꾸지 않는다 - 물은 세션만 덮는다. 그래서 알림 ↔ 차례 결박 · 관문 · 수신함 가르기가 새 물은 세션을 따른다.
// ★ 옛 수신자의 생존은 넘기기 판정의 입력이 아니다(살아 있어도 사람은 넘긴다). 쥠은 HandoffStep 의 풀기 조건이 따로 잰다.

// ReceiverState 는 카드의 받을 세션 상태다(Receiver).
type ReceiverState string

const (
	ReceiverNone   ReceiverState = "none"   // 그 차례를 연 쓰기에 조정 세션이 없었다(물은 세션 「없음」)
	ReceiverQuiet  ReceiverState = "quiet"  // 물은 대화의 관측이 없거나 유예가 지났다
	ReceiverAlive  ReceiverState = "alive"  // 물은 대화가 살아 있다
	ReceiverLegacy ReceiverState = "legacy" // 물은 세션 기록 앞의 차례(예전 사다리로 울린다)
)

// Queued 는 그 차례가 대기열(받을 세션 없음)인가다 - none · quiet. Receiver 의 불변대로 남의 pick 관문이 OpenNoAsker · OpenAskerGone 으로
// 여는 상태와 같다. 답 대기 · 대기열 집계 · 추천 표지가 이 하나로 가른다.
func (s ReceiverState) Queued() bool { return s == ReceiverNone || s == ReceiverQuiet }

// ReceiverView 는 카드 하나의 받을 세션이다. State 가 빈 글이면 열린 물은 차례가 아니다(칸을 안 싣는다). Asker 는 none · legacy 면 nil 이다.
// LastSeen · AliveUntil 은 관측을 잰 갈래(quiet · alive)에서만 찬다.
type ReceiverView struct {
	State      ReceiverState
	Asker      *CardSession
	Turn, Mark int64
	Handed     string
	LastSeen   *time.Time
	AliveUntil time.Time
}

// Receiver 는 카드의 지금 물은 차례 open 과 물은 대화의 관측 seen(없으면 nil)으로 받을 세션을 넷으로 가른다. 순수 함수다.
//
// 불변: State ∈ {none, quiet} ⇔ 물은 대화가 아닌 세션의 pick 을 관문이 OpenNoAsker · OpenAskerGone 으로 연다(같은 재료 · 같은 now) - 생존은
// 관문과 같은 AliveAt 하나다.
func Receiver(open AskedOpen, seen *ConversationSeen, now time.Time) ReceiverView {
	v := ReceiverView{Turn: open.Turn, Mark: open.Mark, Handed: open.Handed}
	switch {
	case open.Turn <= 0:
		return ReceiverView{}
	case !open.Asked.Only:
		v.State = ReceiverLegacy
		return v
	case open.Asked.Asker == nil:
		v.State = ReceiverNone
		return v
	}
	a := *open.Asked.Asker
	v.Asker = &a
	until, last, alive := AliveAt(seen, now)
	v.LastSeen, v.AliveUntil = last, until
	v.State = ReceiverQuiet
	if alive {
		v.State = ReceiverAlive
	}
	return v
}

// FitWhy 는 받을 대상 판정(HandoffFit)의 거절 사유다. 빈 글이면 맞다.
type FitWhy string

const (
	FitNotCoordinator FitWhy = "not_coordinator" // 그 대화가 조정 세션이 아니다(물은 세션을 정하는 규칙 AskerOf 와 같은 판정)
	FitOutOfBounds    FitWhy = "out_of_bounds"   // 세션이 닫혔거나 기기가 철회됐다(계획기 후보 경계와 같은 술어)
	FitNoRecipient    FitWhy = "no_recipient"    // 그 카드의 알림이 어느 계정에도 안 간다 - 넘겨도 아무도 안 깨운다
	FitNotRecipient   FitWhy = "not_recipient"   // 대상 세션의 계정이 그 카드의 받는 계정 밖이다
	FitOutOfScope     FitWhy = "out_of_scope"    // 대상 세션이 그 카드 프로젝트를 pick 할 수 없다(워크스페이스 관문)
	FitTargetGone     FitWhy = "target_gone"     // 대상 대화가 살아 있지 않다
	// FitNoCoordinator 는 pick 대기열이 받을 대화를 정하지 못했다는 것이다(쓴 대화도 띄운 대화도 조정 세션이 아니다 - AskerSessionOf 가 nil).
	// HandoffFit 의 층이 아니라 그 앞의 「대상 없음」이다.
	FitNoCoordinator FitWhy = "no_coordinator"
)

// HandoffTarget 은 받을 대상 하나의 재료다(같은 Tx 에서 한 번 읽는다).
//   - Session: 대상 세션 행(지금 기계 · 지금 cc · 그 대화의 마지막 띄움 관측). Account: 그 세션 행의 계정(세션 → 기기 순).
//   - InBounds: 계획기 후보 경계와 같은 술어 가운데 계정 밖의 몫(세션 done 아님 · 기기 철회 아님). 계정 몫은 받는 계정 대조가 잰다.
//   - Seen: 그 대화의 관측 행(없으면 nil).
//   - Self: pick 대기열에서 지금 쓰고 있는 대화 자신이다 - 경계 · 생존은 재지 않고(지금 쓰고 있다), 받는 계정이 비면(알림이 없는 원장)
//     받는 계정 대조도 건너뛴다(그 대화는 스스로 집는다 - 깨울 일이 없다).
type HandoffTarget struct {
	Session  *TurnSession
	Account  string
	InBounds bool
	Seen     *ConversationSeen
	Self     bool
}

// HandoffCard 는 카드마다의 대상 재료다.
//   - Recipients: 그 카드에 넘기기 뒤 알림이 갈 계정(NotifyRecipients - 넘김 노트의 알림이 갈 계정과 같은 값).
//   - InScope: 대상 세션이 그 카드 프로젝트를 pick 할 수 있나(pick 의 워크스페이스 관문과 같은 판정).
type HandoffCard struct {
	Recipients []string
	InScope    bool
}

// HandoffFit 은 대상 t 가 카드 c 의 답을 받을 수 있나다. 순수 함수다. 층(위에서 처음 맞는 것):
//
//  1. 조정 대화가 아니다(AskerOf(t.Session, nil, "") 가 nil) - 물은 세션을 정하는 규칙은 진입 기록과 같은 이것 하나다(넘기기도 기록이다).
//  2. 경계 밖(InBounds 거짓) - 닫힌 세션 · 철회된 기기는 마지막 관측만으로 통과하지 않는다.
//  3. 받는 계정 없음.
//  4. 대상 계정이 받는 계정 밖. 공용 토큰 · 무인증 원장도 세션 행 계정과 받는 계정으로 잰다(같은 계정 하나라 통과한다).
//  5. pick 범위 밖.
//  6. 대상 대화가 살아 있지 않다(AliveAt - 관문과 같은 생존).
func HandoffFit(t HandoffTarget, c HandoffCard, now time.Time) FitWhy {
	switch {
	case AskerOf(t.Session, nil, "") == nil:
		return FitNotCoordinator
	case !t.Self && !t.InBounds:
		return FitOutOfBounds
	case len(c.Recipients) == 0 && !t.Self:
		return FitNoRecipient
	case len(c.Recipients) > 0 && !slices.Contains(c.Recipients, t.Account):
		return FitNotRecipient
	case !c.InScope:
		return FitOutOfScope
	}
	if t.Self {
		return ""
	}
	if _, _, alive := AliveAt(t.Seen, now); !alive {
		return FitTargetGone
	}
	return ""
}

// QueueAccountless 는 pick 대기열의 받을 대상 판정 why 가 계정 없는 대화의 받는 계정 층 거절(no_recipient · not_recipient)인가다. 순수
// 함수다. 참이면 pick 은 대기열 기록 없이 집는다(넘기기 앞 판의 동작 - 물은 세션은 그대로 없음 · 조용함이고 관문은 열린 채다): 전환 단계의
// 공용 토큰 · 무인증 기기 세션은 계정이 없어 받는 계정과 맞댈 수 없는데, 그 대화의 pick 을 막으면 넘기기 앞보다 나빠진다. 계정이 있는
// 대화 · 다른 층(조정 대화 아님 · 경계 밖 · 범위 밖 · 조용함)의 거절은 그대로다.
func QueueAccountless(t HandoffTarget, why FitWhy) bool {
	return t.Account == "" && (why == FitNoRecipient || why == FitNotRecipient)
}

// HandoffHold 는 카드의 살아 있는 선점이다(없으면 Holder 가 빈 글). HolderConv 는 점유 세션 행의 지금 대화다.
type HandoffHold struct {
	Holder     string
	HolderConv CardSession
	Since      time.Time
}

// HolderAfter 는 대상 대화 target 으로 넘긴 **뒤** 그 카드를 쥘 세션이다(빈 글이면 쥠 없음). 쥠이 없거나 쥔 대화가 대상이면 그대로고, 다른
// 대화가 쥐었으면 넘기기가 그 쥠을 푼다(빈 글 - Q-H2). 순수 함수다. 넘기기 쓰기(HandoffStep 의 풀기 · planHandoff 의 받는 계정)와 넘길 후보
// 읽기(후보마다의 받는 계정)가 이 하나로 잰다 - 후보 목록이 올바른 풀기를 실은 쓰기가 받는 대상과 같게.
func (h HandoffHold) HolderAfter(target CardSession) string {
	if h.Releases(target) {
		return ""
	}
	return h.Holder
}

// Releases 는 대상 target 으로 넘기면 그 쥠을 풀어야 하나다(다른 대화가 쥐었다).
func (h HandoffHold) Releases(target CardSession) bool {
	return h.Holder != "" && !h.HolderConv.SameLedgerConversation(target)
}

// HandoffRelease 는 화면이 본 쥠(점유 세션 · 선점 시각) - 「넘기면 이 쥠도 푼다」를 사람이 받았다.
type HandoffRelease struct {
	Holder string
	Since  time.Time
}

// HandoffWant 는 화면이 그린 기대값이다: 차례(처음 진입 id) · 세대(물은 세션을 정한 기록 id) · 풀 쥠(nil 이면 풀지 않는다).
type HandoffWant struct {
	ExpectTurn, ExpectMark int64
	Release                *HandoffRelease
}

// HandoffKind 는 카드 한 장의 넘기기 판정이다.
type HandoffKind string

const (
	HandoffHanded          HandoffKind = "handed"           // 넘긴다
	HandoffUnchanged       HandoffKind = "unchanged"        // 이미 그 대화가 물은 세션이다(쓰지 않는다)
	HandoffReleased        HandoffKind = "released"         // 이미 그 대화가 물은 세션이다 - 남의 쥠만 푼다(넘기기 기록 · 세대 그대로)
	HandoffItemClosed      HandoffKind = "item_closed"      // 닫힌 카드
	HandoffNotAskedTurn    HandoffKind = "not_asked_turn"   // 열린 물은 차례가 아니다
	HandoffTurnChanged     HandoffKind = "turn_changed"     // 그 사이 차례가 바뀌었다
	HandoffHeldByOther     HandoffKind = "held_by_other"    // 다른 대화가 쥐었는데 풀기를 안 실었다
	HandoffClaimChanged    HandoffKind = "claim_changed"    // 화면이 본 쥠과 지금 쥠이 다르다
	HandoffReceiverChanged HandoffKind = "receiver_changed" // 그 사이 물은 세션(세대)이 바뀌었다
)

// Refused 는 거절(409)인가다.
func (k HandoffKind) Refused() bool {
	return k != HandoffHanded && k != HandoffUnchanged && k != HandoffReleased
}

// HandoffResult 는 카드 한 장의 판정이다. Release 면 쓰기가 그 쥠을 같은 Tx 에서 회수와 같은 함수로 푼다.
type HandoffResult struct {
	Kind    HandoffKind
	Release bool
}

// HandoffStep 은 카드 한 장을 대상 대화 target 으로 넘길 수 있나다. 순수 함수다. 층(위에서 처음 맞는 것):
//
//  1. 닫힌 카드.
//  2. 열린 물은 차례가 아니다(Turn 0).
//  3. 차례가 화면이 그린 것과 다르다.
//  4. 쥠: 다른 대화(대상 아님)가 쥐었으면 풀기를 실었을 때만 넘긴다 - 안 실었으면 held_by_other, 실은 본 값이 지금과 다르면 claim_changed.
//     쥔 대화가 대상이거나 쥠이 없는데 본 값을 실었고 그것이 지금과 다르면 claim_changed(그 사이 쥠이 바뀌었다).
//  5. 지금 물은 세션이 대상과 같은 대화면 풀 쥠이 없을 때 unchanged(쓰지 않는다 - 남의 값을 되돌릴 일이 없다), 있을 때 released(쥠만
//     푼다 - 받을 대화가 그대로라 넘기기 기록을 새로 쓰지 않아 세대가 그대로다. 그 대화가 가진 옛 묶음이 인계되지 않는다).
//  6. 세대가 화면이 그린 것과 다르다.
//  7. 넘긴다.
//
// 옛 기록(legacy) 차례도 넘길 수 있다(넘기면 물은 세션이 정해진다).
func HandoffStep(open AskedOpen, closed bool, hold HandoffHold, want HandoffWant, target CardSession) HandoffResult {
	switch {
	case closed:
		return HandoffResult{Kind: HandoffItemClosed}
	case open.Turn <= 0:
		return HandoffResult{Kind: HandoffNotAskedTurn}
	case open.Turn != want.ExpectTurn:
		return HandoffResult{Kind: HandoffTurnChanged}
	}
	sawOther := want.Release != nil && (want.Release.Holder != hold.Holder || !want.Release.Since.Equal(hold.Since))
	release := false
	if hold.Releases(target) {
		switch {
		case want.Release == nil:
			return HandoffResult{Kind: HandoffHeldByOther}
		case sawOther:
			return HandoffResult{Kind: HandoffClaimChanged}
		}
		release = true
	} else if sawOther {
		return HandoffResult{Kind: HandoffClaimChanged}
	}
	if open.Asked.Asker != nil && open.Asked.Asker.SameLedgerConversation(target) {
		if release {
			return HandoffResult{Kind: HandoffReleased, Release: true}
		}
		return HandoffResult{Kind: HandoffUnchanged}
	}
	if open.Mark != want.ExpectMark {
		return HandoffResult{Kind: HandoffReceiverChanged}
	}
	return HandoffResult{Kind: HandoffHanded, Release: release}
}

// PinnedElsewhere 는 시도 att 가 물은 대화 asker(nil 이면 물은 세션 없음)가 아닌 대화에 고정됐나다: 시도에 고정된 (기계, cc)(att.Machine ·
// att.CC - 시도 행의 cc, 비면 그 세션 행의 cc)가 물은 대화와 같은 대화가 아니면 참. 순수 함수다. 넘기기 Tx 의 옛 임대 끝내기(store 의
// HandAsker)와 계획기(PlanNext 의 Pin 갈래)가 이 하나로 잰다.
//
// ★ 세션 id 로 맞대지 않는다 - /clear 전후 같은 세션 행 · 다른 cc 로 넘기면 세션 id 는 새 사다리에도 있다.
func PinnedElsewhere(att PlanAttempt, asker *CardSession) bool {
	return asker == nil || !asker.SameLedgerConversation(CardSession{Machine: att.Machine, CC: att.CC})
}

// RungOffLadder 는 넘기면 원장 초인종이 닿는데(ReachesAfterHandoff) 제한 없는 사다리 ①~⑤ 의 어느 칸에도 안 서는 후보의 순서 칸이다(⑤ 뒤 -
// 띄운 자리를 모르는 · 루트의 하위 디렉토리에서 띄운 루트 조정 대화). 닿음과 순서를 가르는 표지일 뿐 계획기의 칸이 아니다.
const RungOffLadder = RungProjectAll + 1

// ReachesAfterHandoff 는 카드의 사다리 입력 in(받는 계정 하나의 기기 관측 후보 - 제한 없는 범위)에서, 대화 conv 로 넘긴 뒤 계획기가 그
// 차례의 답을 울릴 사다리(물은 세션 제한 Only · Asker = conv 의 DoorbellLadder)가 비지 않나다. 순수 함수다. 후보 읽기의 「닿음」은 이것
// 하나다 - 제한 없는 사다리의 칸 조건(② · ③ · ④ 의 띄운 자리, ⑤ 의 프로젝트)은 순서에만 쓴다.
func ReachesAfterHandoff(in LadderInput, conv CardSession) bool {
	in.Asked = AskedLimit{Only: true, Asker: &conv}
	return len(DoorbellLadder(in)) > 0
}

// ReceiverCandidate 는 넘길 후보 대화 하나의 순위 재료다(받을 대상 판정 HandoffFit 을 지난 것만).
//   - Session: 그 대화의 대표 세션 행 id(넘기기 본문의 to.session - 순서의 동률 깨기).
//   - Rung: 넘기면 닿는 후보(ReachesAfterHandoff)의 순서 칸 - 제한 없는 DoorbellLadder 의 ①~⑤ 에 섰으면 그 칸, 안 섰으면 RungOffLadder. 닿지
//     않으면 0 이다.
//   - LastSeen: 그 대화의 마지막 관측(표시 · 닿지 않는 후보의 순서). Cleared: 지금 물은 세션 행의 /clear 뒤 새 대화다(힌트).
type ReceiverCandidate struct {
	Session  string
	Rung     int
	LastSeen *time.Time
	Cleared  bool
}

// Reachable 은 넘기면 원장 초인종이 그 대화에 닿는가다(순서 칸이 섰다).
func (c ReceiverCandidate) Reachable() bool { return c.Rung > 0 }

// OrderReceiverCandidates 는 넘길 후보 cs 를 제자리에서 순서대로 놓고 추천 후보의 자리(없으면 -1)를 낸다. 순수 함수다.
//   - 순서: 닿는 후보가 먼저 - 사다리 칸 순 · 같은 칸은 세션 id 순. 닿지 않는 후보는 그 뒤 - 마지막 관측 늦은 순(관측 없음은 끝) · 세션 id 순.
//     생존은 거르기(HandoffFit)에만 쓰고 순위에 안 쓴다.
//   - 추천: 닿는 후보의 첫째(/clear 관계 후보가 닿으면 그것). 닿는 후보가 없으면 없다(넘겨도 초인종이 안 닿는다 - 그 대화가 스스로 수신함을
//     읽을 때까지 기다린다). 지금 물은 대화가 살아 있으면(state alive) 추천하지 않는다 - 사람이 골라야 한다.
func OrderReceiverCandidates(cs []ReceiverCandidate, state ReceiverState) int {
	slices.SortStableFunc(cs, func(a, b ReceiverCandidate) int {
		switch {
		case a.Reachable() != b.Reachable():
			if a.Reachable() {
				return -1
			}
			return 1
		case a.Reachable() && a.Rung != b.Rung:
			return a.Rung - b.Rung
		case !a.Reachable():
			if c := laterFirst(a.LastSeen, b.LastSeen); c != 0 {
				return c
			}
		}
		return strings.Compare(a.Session, b.Session)
	})
	if state == ReceiverAlive {
		return -1
	}
	rec := -1
	for i, c := range cs {
		if !c.Reachable() {
			break
		}
		if c.Cleared {
			return i
		}
		if rec < 0 {
			rec = i
		}
	}
	return rec
}

// laterFirst 는 늦은 관측이 앞에 오는 비교다(nil 은 끝, 둘 다 nil 이면 같다).
func laterFirst(a, b *time.Time) int {
	switch {
	case a == nil && b == nil:
		return 0
	case a == nil:
		return 1
	case b == nil:
		return -1
	}
	return b.Compare(*a)
}
