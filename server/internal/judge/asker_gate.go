package judge

import (
	"slices"
	"time"

	"github.com/kweiza/flightdeck/internal/model"
)

// 물은 차례 관문 - 열린 물은 차례 카드의 처리(새 선점 · finish · 사람 상태 꼬리표 · 답 처리 확인)를 그 차례를 물은 대화에 묶는 판정이다.
// 순수 함수만 둔다. 재료(카드의 물은 차례 · 쓴 세션 행 · 선점 행 · 대화 관측)는 store 가 쓰기 Tx 안에서 읽고(store 의 AskerGateInput),
// 판정은 이 파일 하나가 한다(DESIGN 「처리 자격 관문」).
//
// ★ 대변 인정은 「쓴 세션 행의 지금 (기계, cc) = 물은 세션의 (기계, cc)」 하나다(CardSession.SameLedgerConversation). 진입 기록의 접기(AskerOf - 무인
// 작업자를 띄운 조정 대화로 접는다)는 「누가 물었나」를 적는 데만 쓰고 여기서 부르지 않는다: 그 접기는 카드의 띄운 대화를 돌려줄 뿐 쓴
// 세션과 그 대화의 관계를 재지 않는다 - 무관한 무인 세션이 띄운 카드에 쓰면 띄운 대화로 접혀 지나간다.
// ★ 살아 있음(AskerAliveUntil)은 이 관문의 입력으로만 쓴다. 세션 상태 · 선점 · 레인 · 받는 곳을 바꾸지 않고 회수 · 반납 · 닫기 · 추천
// 순위 · 기아 가중의 입력이 아니다(DESIGN §4 「생존」의 예외 범위). 틀리면 열리는 쪽이다 - 관측이 없거나 유예가 지나면 연다.

// AskerGrace 는 물은 대화의 마지막 관측 뒤 그 대화의 몫으로 두는 유예다. 명시적 끝(/clear · fd close)도 같은 유예를 받는다.
const AskerGrace = 15 * time.Minute

// SameLedgerConversation 은 두 원장 세션 열쇠가 같은 대화인가다: 둘 다 기계 · cc 가 차 있고 같다. 순수 함수다. 물은 세션 사다리(askerLadder ·
// cardRung 의 보조 키) · 관문 · 수신함 몫이 이 하나로 잰다. 같은 cc 의 --resume(다른 원장 행)과 그 대화가 띄운 하위 작업자(부모 cc)는
// 같은 대화이고, 같은 원장 행이라도 /clear 로 cc 가 바뀌었으면 다른 대화다. 기계 · cc 가 빈 열쇠(CLI 세션)는 어느 대화와도 같지 않다.
// ★ 원장 열쇠를 원문 그대로 맞댄다(인가 판정이다). 훅이 배달한 cc 글끼리의 판정(패키지 함수 SameConversation - 앞뒤 공백을 걷는다)과
// 다르다 - 이쪽은 기계까지 한 열쇠다.
func (a CardSession) SameLedgerConversation(b CardSession) bool {
	return a.Machine != "" && a.CC != "" && a.Machine == b.Machine && a.CC == b.CC
}

// HumanState 는 꼬리표의 사람 상태 하나다(정규 철자 - 옛 철자는 CanonStatus 로 접힌다): StatusHuman · StatusHumanDone · StatusHumanAsk,
// 없으면 빈 글. 순수 함수다. 쓰기는 사람 셋을 하나만 남기므로(PlanHumanLabels) 원장의 꼬리표에는 많아야 하나다 - 그래도 둘이면 꼬리표
// 순서의 처음 것이다.
func HumanState(labels []string) string {
	for _, l := range labels {
		if c := CanonStatus(l); slices.Contains(HumanStatuses, c) {
			return c
		}
	}
	return ""
}

// EndsAskedTurn 은 꼬리표가 before 에서 after 로 바뀌며 열린 물은 차례가 끝나는가다: before 가 물은 차례이고, after 는 차례 밖(진행 중 ·
// 할 일 · 사람이 맡긴 새 일)이거나 다시 묻기(새 차례 - EntersHumanTurn)다. 순수 함수다.
func EndsAskedTurn(before, after []string) bool {
	return AskedTurnOpen(before) && (!AskedTurnOpen(after) || EntersHumanTurn(before, after))
}

// TouchesAskedTurn 은 세션을 실은 꼬리표 쓰기가 물은 차례 관문을 타는가다: before 가 물은 차례이고, 정규화 전후 사람 상태가 바뀌거나
// (「사람이 답했다」를 세션이 만드는 human → human-done 포함) 차례가 끝난다(EndsAskedTurn). 순수 함수다. 사람 상태 그대로인 다른
// 꼬리표 · 철자만 바뀜 · 차례 밖 카드(running 떼기 포함) · 처음 묻기(진입 기록이 물은 세션을 정한다)는 안 탄다. after 는 서버가 쓸
// 정규화된 꼬리표다(planLabelWrite 뒤).
func TouchesAskedTurn(before, after []string) bool {
	return AskedTurnOpen(before) && (HumanState(before) != HumanState(after) || EndsAskedTurn(before, after))
}

// ConversationSeen 은 대화 하나(기계, cc)의 마지막 관측이다(원장 conversation_seen 의 행 - 증분 036). SignalAt 은 마지막 prompt · tool ·
// mcp 신호, DeviceAt 은 마지막 기기 관측 오름이다(없으면 nil).
type ConversationSeen struct {
	SignalAt *time.Time
	DeviceAt *time.Time
}

// LastSeen 은 두 관측 가운데 늦은 시각이다(기기 관측의 생존 창은 안 더한다 - 표시용). 둘 다 없으면 nil 이다.
func (c ConversationSeen) LastSeen() *time.Time {
	switch {
	case c.SignalAt == nil:
		return c.DeviceAt
	case c.DeviceAt == nil || c.SignalAt.After(*c.DeviceAt):
		return c.SignalAt
	}
	return c.DeviceAt
}

// AskerAliveUntil 은 그 대화를 살아 있다고 보는 마지막 시각(이 시각 앞까지 산다)이다: max(SignalAt, DeviceAt + 기기 생존 창) + AskerGrace.
// 관측이 하나도 없으면 거짓이다. 순수 함수다. 시각 비교는 해석한 값으로 한다(원장 글의 사전순에 기대지 않는다).
func AskerAliveUntil(seen ConversationSeen) (time.Time, bool) {
	var last time.Time
	ok := false
	if seen.SignalAt != nil {
		last, ok = *seen.SignalAt, true
	}
	if seen.DeviceAt != nil {
		if d := seen.DeviceAt.Add(model.DeviceAliveSeconds * time.Second); !ok || d.After(last) {
			last = d
		}
		ok = true
	}
	if !ok {
		return time.Time{}, false
	}
	return last.Add(AskerGrace), true
}

// GateOp 는 관문이 걸리는 쓰기다.
type GateOp string

const (
	GatePick   GateOp = "pick"   // 새 선점(재개 아님)
	GateFinish GateOp = "finish" // done · dropped
	GateLabel  GateOp = "label"  // 물은 차례의 사람 상태를 바꾸거나 차례를 끝내는 꼬리표 쓰기(TouchesAskedTurn)
	GateAck    GateOp = "ack"    // 물은 차례 알림의 손 확인
)

// GateKind 는 관문 판정의 갈래다. Refuse 만 거절이고 나머지는 통과다.
type GateKind string

const (
	OpenNoTurn      GateKind = "open_no_turn"     // 열린 물은 차례가 아니다(차례 밖 · 물은 세션 기록 없는 옛 차례 · 닫힌 카드 · 없는 카드)
	OpenSessionless GateKind = "open_sessionless" // 세션 단서 없는 쓰기(사람 셸 · 보드 옛 길 - 호환 경로)
	OpenNoAsker     GateKind = "open_no_asker"    // 그 차례의 물은 세션이 「없음」(null 기록)
	PassAsker       GateKind = "pass_asker"       // 쓴 세션이 물은 대화다
	PassHolder      GateKind = "pass_holder"      // finish 를 쓴 세션이 그 카드의 살아 있는 선점 행 자신이다
	OpenAskerGone   GateKind = "open_asker_gone"  // 물은 대화의 관측이 없거나 마지막 관측 + 유예가 지났다
	Refuse          GateKind = "refuse"           // 물은 대화가 살아 있다 - 409 asker_only
	// RefuseUnproven 은 대화를 밝히지 않은 쓰기(옛 클라이언트)가 사람이 보드에서 같은 세션 행의 다른 대화로 넘긴(/clear 전 대화에서
	// 그 뒤 대화로) 차례를 그 행으로 처리하려 했다 - 409 handed_off. 그 행의 /clear 전 대화가 보낸 늦은 요청과 가를 수 없다(관측을 안
	// 본다 - 받는 대화의 생존과 무관하다).
	RefuseUnproven GateKind = "refuse_unproven"
)

// GateInput 은 관문 판정의 재료다. 모두 쓰기 Tx 안(전역 쓰기 잠금 뒤)에서 읽은 값이다.
//   - Asked · Turn: 카드의 지금 물은 차례 제한과 그 차례의 처음 진입 id(store 의 cardAsked). Only 가 거짓이면 차례 밖이다.
//   - Writer: 쓴 대화 - 쓴 세션 행의 id · 지금 기계와, 요청이 밝힌 cc(밝히지 않았으면 그 행의 지금 cc). 세션 없는 쓰기 · 원장에 없는
//     세션 id 는 nil 이다(GateWriter).
//   - WriterPast: 요청이 밝힌 cc 가 쓴 세션 행의 지금 cc 가 아니다(/clear 전 대화의 늦은 요청).
//   - WriterUnproven: 세션은 있으나 요청이 대화를 밝히지 않았다(session_cc 를 모르는 옛 클라이언트).
//   - AuthMachine · AuthAccount: 기기 토큰의 기계 · 계정(그 밖 주체는 빈 글).
//   - WriterAccount: 쓴 세션 행을 연 계정(session.account_id - 없으면 빈 글). PassHolder 의 형제 갈래(OwnerWriter.OwnsClaim)만 본다.
//   - Holder · HolderRead: 카드의 살아 있는 선점 행을 쥔 카드(id · 지금 기계 · 지금 cc · 연 계정 - 없으면 영값)와, 그것을 읽었나.
//   - Seen · SeenRead: 물은 대화의 관측 행(없으면 nil)과, 그것을 읽었나.
//   - Now: 쓰기 잠금을 얻은 뒤 읽은 서버 시계.
//   - Mark · Handed: 카드의 지금 물은 세션을 정한 기록의 id(세대)와 넘기기 갈래(AskedOpen 의 같은 칸). 층 판정은 이 둘을 안 본다 - 거절의
//     꼴(handed_off · asker_only)과 세대 조건(MarkGone)만 본다.
//
// ★ 앞 층에서 판정이 나면 뒤 층의 재료를 읽지 않는다 - AskerGateStep 이 「다음 재료가 필요한가」를 낸다(물은 대화 자신의 쓰기는 관측
// 질의를 안 탄다).
type GateInput struct {
	Op            GateOp
	Asked         AskedLimit
	Turn          int64
	Writer        *CardSession
	WriterAccount string
	AuthMachine   string
	AuthAccount   string
	Holder        OwnerCard
	HolderRead    bool
	Seen          *ConversationSeen
	SeenRead      bool
	Now           time.Time
	Mark          int64
	Handed        string
	WriterPast    bool
	// WriterUnproven 은 GateWriter.Unproven 이다.
	WriterUnproven bool
	// HandedFrom · HandedFromRead: 지금 물은 세션을 정한 기록(Mark)이 보드 넘기기면 그 앞 물은 세션(넘기기 payload 의 from - 세션이
	// 아니거나 다른 기록이면 nil)과, 그것을 읽었나. 밝히지 않은 쓰기가 받는 대화의 행으로 올 때만 읽는다(RefuseUnproven 의 재료).
	HandedFrom     *CardSession
	HandedFromRead bool
}

// GateWriter 는 쓰기를 한 대화다(관문 입력의 Writer · WriterPast · WriterUnproven). WriterOf 하나가 짓는다.
type GateWriter struct {
	Conv     *CardSession
	Past     bool
	Unproven bool
}

// WriterOf 는 쓴 세션 행 row(ok 가 거짓이면 원장에 없다)와 요청이 밝힌 대화 proof(session_cc - 그 요청을 만들 때 본 그 행의 cc, 비면
// 밝히지 않음)로 쓴 대화를 짓는다. 순수 함수다.
//
// ★ 옛 판 linux 훅은 /clear 때 빈 카드를 새 cc 로 옮겼다(rekey 가 cc 만 바꾼다 - 서버는 지금도 아무것도 안 든 카드의 rekey 를
// 받는다). 그런 행은 /clear 를 지나 같은 id 로 이어지므로 행의 **지금** cc 만으로는 요청을 만든 대화를 모른다 - /clear
// 전 대화 A 가 보낸 늦은 요청이 그 사이 같은 행으로 넘겨받은 새 대화 B 의 쓰기로 읽힌다. 밝힌 cc 가 있으면 그것이 쓴 대화이고(지금 cc 와
// 다르면 Past), 없으면 지금 cc 로 읽되 밝히지 않았음(Unproven)을 남긴다.
func WriterOf(row CardSession, ok bool, proof string) GateWriter {
	if !ok {
		return GateWriter{}
	}
	if proof == "" {
		return GateWriter{Conv: &row, Unproven: true}
	}
	past := proof != row.CC
	row.CC = proof
	return GateWriter{Conv: &row, Past: past}
}

// ClaimWriter 는 관문 입력의 쓴 쪽을 선점 주인 판정의 꼴로 옮긴 것이다(PassHolder 가 OwnerWriter.OwnsClaim 으로 잰다).
func (in GateInput) ClaimWriter() OwnerWriter {
	return OwnerWriter{GateWriter: GateWriter{Conv: in.Writer, Past: in.WriterPast, Unproven: in.WriterUnproven},
		Account: in.WriterAccount, Auth: OwnerAuth{Account: in.AuthAccount, Machine: in.AuthMachine}}
}

// GateVerdict 는 관문 판정이다. LastSeen · AliveUntil 은 관측을 잰 갈래(OpenAskerGone · Refuse)에서만 찬다.
type GateVerdict struct {
	Kind       GateKind
	LastSeen   *time.Time
	AliveUntil time.Time
}

// Refused 는 거절(409 asker_only)인가다.
func (v GateVerdict) Refused() bool { return v.Kind == Refuse || v.Kind == RefuseUnproven }

// Queued 는 관문이 대기열(받을 세션 없음 · 조용함 - OpenNoAsker · OpenAskerGone)로 열었나다. Receiver 의 불변대로 받을 세션 상태의
// ReceiverState.Queued 와 같은 집합이다 - pick 대기열 기록(pickQueue)과 추천의 미리 보기가 이 하나로 가른다.
func (v GateVerdict) Queued() bool { return v.Kind == OpenNoAsker || v.Kind == OpenAskerGone }

// GateNeed 는 판정을 마치려면 더 읽어야 할 재료다.
type GateNeed int

const (
	NeedNothing    GateNeed = iota // 판정이 났다
	NeedHolder                     // 카드의 살아 있는 선점 행을 쥔 카드(Holder)
	NeedSeen                       // 물은 대화의 관측 행(Seen)
	NeedHandedFrom                 // 물은 세션을 정한 보드 넘기기의 앞 물은 세션(HandedFrom)
)

// unprovenToHandedRow 는 대화를 밝히지 않은 쓰기가 사람이 보드에서 넘긴 받는 대화의 세션 행으로 왔나다 - 그때만 그 넘기기가 같은 행
// 안에서였는지(HandedFrom)를 읽는다. 대기열(pick 넘기기)은 넣지 않는다 - 그 넘기기는 쓴 행 자신이 pick 으로 적은 것이라 옛 클라이언트의
// 대기열 일(pick → finish)을 막는다.
func unprovenToHandedRow(in GateInput) bool {
	return in.WriterUnproven && in.Handed == HandedBoard && in.Asked.Asker.ID != "" && in.Asked.Asker.ID == in.Writer.ID
}

// sameRowHandoff 는 그 보드 넘기기가 같은 세션 행의 다른 대화(/clear 전)에서 지금 대화로였나다 - 그 행의 /clear 전 대화가 보낸 늦은
// 요청이 받는 대화의 쓰기로 읽힐 수 있는 꼴이다(RefuseUnproven). 다른 행에서 넘겨받은 대화의 옛 클라이언트는 지금처럼 잰다.
func sameRowHandoff(in GateInput) bool {
	f, a := in.HandedFrom, in.Asked.Asker
	return f != nil && f.ID == a.ID && f.CC != a.CC
}

// AskerGateStep 은 관문을 층 순서대로 재다가, 다음 층의 재료를 아직 안 읽었으면 그 재료를 낸다(판정은 빈 값). 순수 함수다. 층(위에서
// 처음 맞는 것):
//
//  1. OpenNoTurn: 열린 물은 차례가 아니다(Asked.Only 거짓).
//  2. OpenSessionless: 세션 없는 쓰기(Writer nil).
//  3. OpenNoAsker: 물은 세션 기록이 「없음」.
//  4. RefuseUnproven: 대화를 밝히지 않은 쓰기가 받는 대화의 세션 행으로 왔고, 그 보드 넘기기가 같은 행의 /clear 전 대화에서였다
//     (unprovenToHandedRow · sameRowHandoff).
//  5. PassAsker: 같은 대화(CardSession.SameLedgerConversation)이고, 기기 토큰이면 쓴 세션이 그 토큰의 기계 세션이다. 쓴 대화는 요청이
//     밝힌 cc 다(WriterOf).
//  6. PassHolder: finish 이고 쓴 쪽이 카드의 살아 있는 선점의 주인이다(OwnerWriter.OwnsClaim - 지목 연산의 주인 판정과 같은 함수): 쓴
//     세션이 선점 **행** 자신이고 요청이 그 행의 지금 대화의 것이거나(같은 행의 /clear 전 대화는 아니다 - 선점은 행에 남아 지금 대화가
//     이어 쥔다), 한 계정의 한 기기 토큰 안에서 같은 대화(cc)의 형제 카드다. 선점을 쥔 쪽까지 막으면 아무도 그 카드를 못 끝낸다.
//  7. OpenAskerGone: 물은 대화의 관측이 없거나 Now ≥ AskerAliveUntil(AliveAt).
//  8. Refuse.
//
// ★ 대변(4)을 살아 있음(6)보다 먼저 잰다 - 물은 대화 자신의 쓰기(흔한 길)는 관측 질의를 안 탄다.
func AskerGateStep(in GateInput) (GateVerdict, GateNeed) {
	switch {
	case !in.Asked.Only:
		return GateVerdict{Kind: OpenNoTurn}, NeedNothing
	case in.Writer == nil:
		return GateVerdict{Kind: OpenSessionless}, NeedNothing
	case in.Asked.Asker == nil:
		return GateVerdict{Kind: OpenNoAsker}, NeedNothing
	case unprovenToHandedRow(in) && !in.HandedFromRead:
		return GateVerdict{}, NeedHandedFrom
	case unprovenToHandedRow(in) && sameRowHandoff(in):
		return GateVerdict{Kind: RefuseUnproven}, NeedNothing
	case in.Writer.SameLedgerConversation(*in.Asked.Asker) && (in.AuthMachine == "" || in.Writer.Machine == in.AuthMachine):
		return GateVerdict{Kind: PassAsker}, NeedNothing
	}
	if in.Op == GateFinish {
		if !in.HolderRead {
			return GateVerdict{}, NeedHolder
		}
		if in.ClaimWriter().OwnsClaim(in.Holder) {
			return GateVerdict{Kind: PassHolder}, NeedNothing
		}
	}
	if !in.SeenRead {
		return GateVerdict{}, NeedSeen
	}
	until, last, alive := AliveAt(in.Seen, in.Now)
	v := GateVerdict{Kind: Refuse, LastSeen: last, AliveUntil: until}
	if !alive {
		v.Kind = OpenAskerGone
	}
	return v, NeedNothing
}

// AliveAt 은 대화 관측 seen(없으면 nil)으로 그 대화가 지금 now 에 살아 있나다: 살아 있다고 보는 끝(AskerAliveUntil - 관측이 없으면 영 시각),
// 마지막 관측(표시용 - 없으면 nil), 살아 있음(now < 끝). 순수 함수다. 관문 7층(AskerGateStep) · 받을 세션 상태(Receiver) · 넘기기 대상
// 판정(HandoffFit)이 이 하나로 잰다 - 셋이 같은 재료 · 같은 now 면 같은 답이다.
func AliveAt(seen *ConversationSeen, now time.Time) (until time.Time, lastSeen *time.Time, alive bool) {
	if seen == nil {
		return time.Time{}, nil, false
	}
	until, ok := AskerAliveUntil(*seen)
	return until, seen.LastSeen(), ok && now.Before(until)
}

// AskerGate 는 재료를 다 읽은 입력의 판정이다(읽지 않은 재료는 없음으로 본다). 순수 함수다. 판정은 AskerGateStep 하나다.
func AskerGate(in GateInput) GateVerdict {
	in.HolderRead, in.SeenRead = true, true
	v, _ := AskerGateStep(in)
	return v
}

// AskedOpen 은 카드의 지금 물은 차례다(store 의 cardAsked): Turn 은 열린 물은 차례의 처음 진입 id(차례 밖이면 0), Asked 는 그 차례의 물은
// 세션 제한이다. Mark 는 그 물은 세션을 정한 기록(진입 · 이동 경계 · 넘기기 가운데 마지막)의 event id - 세대다(차례 밖이면 0). Handed 는
// 물은 세션이 넘기기로 정해졌으면 그 갈래(HandedBoard · HandedPick), 아니면 빈 글이다(이동 경계가 넘기기 갈래를 잇는다).
type AskedOpen struct {
	Turn   int64
	Asked  AskedLimit
	Mark   int64
	Handed string
}

// Gate 는 이 물은 차례로 쓰기 op 의 관문 입력을 짓는다(쓴 대화 writer · 토큰 기계 authMachine · 잠금 뒤 시계 now). 선점 · 관측 재료는
// 비어 있다 - AskerGateStep 이 필요하다고 낼 때 읽는다. 쓰기 Tx 의 관문(store.AskerGateInput)과 미리 보기(store.AskerGatesIn)가 이
// 하나로 짓는다.
func (o AskedOpen) Gate(op GateOp, writer *CardSession, authMachine string, now time.Time) GateInput {
	return o.GateBy(op, GateWriter{Conv: writer}, authMachine, now)
}

// GateBy 는 Gate 에 쓴 대화의 증명(GateWriter - 밝힌 cc 가 행의 지금 cc 가 아님 · 밝히지 않음)까지 싣는다. Gate 는 대화를 밝힌 읽기(for_cc)의
// 꼴이다.
func (o AskedOpen) GateBy(op GateOp, w GateWriter, authMachine string, now time.Time) GateInput {
	return GateInput{Op: op, Asked: o.Asked, Turn: o.Turn, Mark: o.Mark, Handed: o.Handed, Writer: w.Conv, WriterPast: w.Past,
		WriterUnproven: w.Unproven, AuthMachine: authMachine, Now: now}
}

// Open 은 관문 입력이 실은 물은 차례다(Gate 의 거꾸로 - pick 대기열이 관문 판정과 같은 재료로 넘기기를 적는다).
func (in GateInput) Open() AskedOpen {
	return AskedOpen{Turn: in.Turn, Asked: in.Asked, Mark: in.Mark, Handed: in.Handed}
}

// 넘기기 갈래(AskedOpen.Handed · 넘기기 기록의 via)다.
const (
	HandedBoard = "board" // 사람이 보드에서 넘겼다
	HandedPick  = "pick"  // 받을 세션이 없거나 조용한 차례를 새로 pick 한 대화가 맡았다(대기열)
)

// MarkGone 은 세대 조건 expect(물은 세션을 정한 기록 id, 0 이면 조건 없음)가 카드의 지금 세대 mark 와 어긋났나다 - 그 사이 넘겨졌거나
// 이동했거나 차례가 바뀌었다. 참이면 그 조건을 실은 finish 는 409 receiver_changed(확정 거절)다: 넘기기 앞에 막혔던 옛 보고로 넘겨진
// 카드를 닫지 않는다. 순수 함수다.
func MarkGone(expect, mark int64) bool { return expect > 0 && mark != expect }

// TurnGone 은 차례 조건 expect(처음 진입 id, 0 이면 조건 없음)가 카드의 지금 물은 차례 turn 과 어긋났나다 - 그 차례가 끝났거나(turn 0)
// 다시 물어 새 차례다. 참이면 그 조건을 실은 finish 는 409 turn_changed(확정 거절)다: 물은 차례 관문에 막혔던 옛 보고로 새 차례를 닫지
// 않는다. 순수 함수다.
func TurnGone(expect, turn int64) bool { return expect > 0 && turn != expect }

// GateWant 는 finish 의 관문 조건이다: 차례(처음 진입 id)와 세대(물은 세션을 정한 기록 id). 0 은 그 조건 없음이다(다른 쓰기는 빈 값).
type GateWant struct{ Turn, Mark int64 }

// WantMiss 는 관문 조건이 카드의 지금 물은 차례와 어긋난 꼴이다(GateWant.Miss). 빈 글이면 맞다.
type WantMiss string

const (
	WantTurnGone WantMiss = "turn_gone" // 차례 조건이 어긋났다(차례가 끝났거나 다시 물었다) - 409 turn_changed
	WantMarkGone WantMiss = "mark_gone" // 세대 조건이 어긋났다(넘겨졌거나 옮겨졌다) - 409 receiver_changed
	// WantUnmarked 는 차례 조건만 있고 세대 조건이 없는데 그 차례의 물은 세션이 넘기기로 정해졌다는 것이다 - 넘기기를 모르는 판(0.103)의
	// 다시 태우기 꼴이다. 넘기기 앞에 막힌 보고인지 증명하지 못하므로 그 판이 인계로 알아듣는 409 turn_changed 로 거절한다(확정).
	WantUnmarked WantMiss = "unmarked"
)

// Miss 는 관문 조건 w 가 카드의 지금 물은 차례 open(닫힌 · 없는 카드는 빈 값)과 어긋났나다. 순수 함수다. 관문(service.askerGate)과 닫힌 카드의
// 앞 관문(service.refuseClosedFinish)이 이것 하나로 잰다. 순서: 차례 → 세대 → 넘겨진 차례의 세대 없는 조건.
//
// ★ 세대 없는 조건(WantUnmarked)은 넘기기 갈래(open.Handed)가 있을 때만 거절이다 - 넘기기가 없던 차례(이동 경계만 있어도)의 옛 묶음은
// 0.103 처럼 차례 조건만으로 선다.
func (w GateWant) Miss(open AskedOpen) WantMiss {
	switch {
	case TurnGone(w.Turn, open.Turn):
		return WantTurnGone
	case MarkGone(w.Mark, open.Mark):
		return WantMarkGone
	case w.Turn > 0 && w.Mark <= 0 && open.Handed != "":
		return WantUnmarked
	}
	return ""
}

// TurnBound 는 알림(그 알림이 난 순간의 차례 묶음 notifTurn - nil 은 이 판 앞, 0 은 차례 밖, 양수는 처음 진입 id)이 카드의 지금 열린 물은
// 차례 open 의 답인가다. 순수 함수다. 지금 열린 물은 차례에 묶인 알림과, 차례 묶음이 없는 이 판 앞의 옛 알림(turn NULL - 카드의 지금 차례를
// 따른다)이다. 0(차례 밖에서 난 알림) · 끝난 차례의 알림 · 열린 물은 차례가 아닌 카드의 알림은 아니다.
//
// ★ 이 집합 하나를 다섯 자리가 같이 쓴다 - 계획기가 카드의 지금 물은 세션 제한으로 울리는 알림(NotificationAsked 가 카드 제한을 내는 것), 수신함
// 가르기의 카드 몫(InboxShare), 손 확인의 관문(AckNotification), 일반 활동(판단 · 개정 · 놓기)이 확인하지 않는 답, 닫기가 처리됨으로만 적는
// 답(CloseHeldTurn - store 의 turnBoundSQL 이 이 함수의 SQL 꼴이다), 답 대기 집계(store.TurnWaitsIn). 한 자리만 좁으면 그 틈으로 남의 답이
// 새거나(넘긴 뒤 옛 대화가 turn NULL 답을 손 확인 · 판단으로 지운다) 받을 대화가 못 본다.
// ★ 물은 세션 유무(세션 · null · 칸 없는 옛 기록)와 무관하다 - null 차례의 「받을 세션 없음」 답도 판단 하나로 확인되지 않는다.
func TurnBound(notifTurn *int64, open AskedOpen) bool {
	return open.Turn > 0 && (notifTurn == nil || *notifTurn == open.Turn)
}

// CloseHeldTurn 은 finish 의 관문 입력 in · 판정 v 로 그 닫기가 「확인」으로 적지 않을 열린 물은 차례(처음 진입 id)다. 0 이면 거르지
// 않는다(지금처럼 쓴 계정 몫은 확인 · 다른 계정 몫은 처리됨). 순수 함수다.
//
// 답의 수신권은 물은 대화에만 있다: 물은 대화 자신(PassAsker)과 관문이 열린 갈래(차례 밖 · 물은 세션 「없음」 · 유예 지남 - 그 답을 맡을
// 세션이 없어 닫는 쪽이 처리자다)는 지금처럼 확인한다. 선점 행의 마무리(PassHolder) · 세션 없는 쓰기(OpenSessionless)는 닫을 권리만 있고
// 답을 받은 것이 아니라, 그 차례의 답(TurnBound)은 어느 계정 몫이든 처리됨(close)만 적는다. 거절(Refuse)은 관문이 켜지면 닫기에
// 닿지 않는다(쓰기 전 409) - 닿더라도 같은 쪽(처리됨만)이다.
func CloseHeldTurn(in GateInput, v GateVerdict) int64 {
	switch v.Kind {
	case PassAsker, OpenNoTurn, OpenNoAsker, OpenAskerGone:
		return 0
	}
	if in.Turn <= 0 {
		return 0
	}
	return in.Turn
}

// Share 는 수신함에서 부른 대화의 몫이다(InboxShare).
type Share string

const (
	ShareUnsplit    Share = ""            // 부른 대화를 안 실었다 - 가르지 않는다
	ShareMine       Share = "mine"        // 부른 대화가 물은 대화다 - 보인다
	ShareOpen       Share = "open"        // 열린 물은 차례가 아니다(옛 기록 · 사람이 맡긴 새 일 · 진행 중) - 지금처럼 보인다
	ShareNoReceiver Share = "no_receiver" // 받을 세션 없음(null · 유예 지남) - 「pick 하면 맡는다」 묶음
	ShareOthers     Share = "others"      // 살아 있는 다른 대화의 몫 - 숨기고 수만 센다
)

// InboxShare 는 부른 대화가 그 카드를 pick 한다면의 관문 판정(Op 는 GatePick)을 수신함 몫으로 옮긴다. 순수 함수다.
// 불변: 「Mine 으로 보인다」 ⇔ 「그 대화의 pick 을 관문이 대변으로 통과시킨다」. PassHolder 는 pick 판정에 안 나온다(선점자는 재개라
// 이 표를 안 타고, 답의 수신권은 물은 대화에만 있다) - 나오면 숨긴다.
func InboxShare(v GateVerdict) Share {
	switch v.Kind {
	case PassAsker:
		return ShareMine
	case OpenNoTurn:
		return ShareOpen
	case OpenSessionless:
		return ShareUnsplit
	case OpenNoAsker, OpenAskerGone:
		return ShareNoReceiver
	}
	return ShareOthers
}
