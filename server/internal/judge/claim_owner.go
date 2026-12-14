package judge

import (
	"fmt"

	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/shellq"
)

// 선점 주인 판정 - 「이 선점은 이 쓰기의 것인가」를 재는 한 자리다(DESIGN 「선점의 주인은 대화다」). 지목 연산(pick 재개 · leave ·
// finish)과 물은 차례 관문의 PassHolder · 부모 닫을 차례의 Self, 그리고 같은 대화의 다른 카드가 쥔 선점을 보여 주는 읽기(배너 · 보드 ·
// 처방 · 추천)가 이 하나로 잰다. 순수 함수만 둔다 - 재료(쥔 카드 행 · 쓴 카드 행 · 다시 잰 주체)는 store 가 쓰기 Tx 안에서 읽는다
// (store 의 ClaimOwned · fillGate).
//
// ★ 대화 열쇠는 새로 짓지 않는다: 같은 대화는 SameLedgerConversation(기계 · cc 가 차 있고 같다), 쓴 대화는 WriterOf(쓴 카드 행 + 요청이
// 밝힌 cc - Past · Unproven)다. 여기는 그 둘 위에 「주인」을 세울 뿐이다.
// ★ 같은 대화로 넓히는 갈래(형제)는 한 계정의 한 기기 안에서만 선다. cc 는 호출자가 내는 글이라 그것만 같아서는 주인이 아니다 - 계정과
// 기계는 서버가 인증한 기기 토큰에서만 온다(OwnerAuth). 다른 계정 · 다른 기기의 같은 cc 글은 남이다. 워크트리 · 경로는 기기마다 다른
// 로컬 git 의 것이라 판정 재료가 아니다.

// OwnerCard 는 선점 주인 판정의 카드 한 장이다: 원장 세션 열쇠(id · 지금 기계 · 지금 cc)와 그 카드를 연 계정(session.account_id - 계정 없이
// 열린 카드는 빈 글).
type OwnerCard struct {
	CardSession
	Account string
}

// OwnerAuth 는 계정 소유 선점을 다루는 주체 몫이다: 쓰기 Tx 안에서 다시 잰 기기 토큰 주체의 계정 · 기계. 그 밖 주체(공용 토큰 · 무인증
// 전환 · 화면 세션 · 서버 안 호출)는 영값이다 - 계정 소유 선점의 주인이 못 된다(전환 주체가 연 카드의 선점은 카드 id 만 - 옛 동작).
type OwnerAuth struct {
	Account string
	Machine string
}

// owns 는 주체 a 가 카드 c(쥔 카드 · 쓴 카드)를 연 계정 · 기기의 주체인가다.
func (a OwnerAuth) owns(c OwnerCard) bool {
	return a.Account != "" && a.Account == c.Account && a.Machine == c.Machine
}

// Owns 는 owns 의 바깥 이름이다 - 넘겨받기 재료(store 의 Tx.TakeFacts)가 쥔 카드의 계정 · 기기를 같은 함수로 잰다.
func (a OwnerAuth) Owns(c OwnerCard) bool { return a.owns(c) }

// OwnerWriter 는 선점을 다루는 쓰기 쪽이다: 쓴 대화(WriterOf - 쓴 카드 행과 요청이 밝힌 cc), 쓴 카드를 연 계정, 그리고 주체(OwnerAuth).
type OwnerWriter struct {
	GateWriter
	Account string
	Auth    OwnerAuth
}

// ClaimOwner 는 쓰기와 선점의 관계다.
type ClaimOwner int

const (
	// ClaimOther 는 남의 선점이다(또는 선점이 없다).
	ClaimOther ClaimOwner = iota
	// ClaimSelf 는 같은 카드의 지금 대화의 선점이다 - pick 재개 · leave · finish 다 된다.
	ClaimSelf
	// ClaimSibling 은 한 계정의 한 기기 안에서 같은 대화(원장 cc)가 다른 워크트리에서 연 카드의 선점이다 - 주인은 그 대화라 leave · finish
	// 는 되지만, pick 재개는 카드마다다(한 조정 대화가 띄운 병렬 작업자끼리도 형제라 재개를 열면 두 작업자가 한 항목을 쥔다).
	ClaimSibling
)

// Owns 는 그 선점을 놓거나 끝낼 수 있는 관계인가다(같은 카드 또는 형제).
func (o ClaimOwner) Owns() bool { return o != ClaimOther }

// Owner 는 쓰기 w 와 카드 holder 가 쥔 선점의 관계다. 순수 함수다.
//
//   - 쥔 카드가 없거나(빈 id) 쓴 카드가 원장에 없거나(Conv nil) 요청이 /clear 전 대화의 것이면(Past) 남이다.
//   - 같은 카드: 계정 없이 열린 카드(전환 주체의 행)는 카드 id 만으로 Self 다(옛 동작). 계정이 연 카드는 주체가 그 계정 · 그 기기의 다시
//     잰 기기 토큰일 때만 Self 다 - 공용 토큰 · 화면 세션이 카드 id 만 대서 남의 계정 선점을 다루지 못하게.
//   - 형제: 요청이 대화를 밝혔고(¬Unproven - 밝히지 않은 옛 클라이언트에는 형제 갈래가 없다), 주체가 기기 토큰이며 쓴 카드 · 쥔 카드가
//     둘 다 그 주체의 계정 · 기기가 연 카드이고, 두 카드의 **원장** cc 가 같다(SameLedgerConversation). ¬Past 라 쓴 대화의 cc 는 쓴 카드의
//     원장 cc 다 - 요청이 낸 cc 가 원장 값을 대신하지 못한다.
func (w OwnerWriter) Owner(holder OwnerCard) ClaimOwner {
	c := w.Conv
	if c == nil || holder.ID == "" || w.Past {
		return ClaimOther
	}
	if holder.ID == c.ID {
		if holder.Account == "" || w.Auth.owns(holder) {
			return ClaimSelf
		}
		return ClaimOther
	}
	writer := OwnerCard{CardSession: *c, Account: w.Account}
	if w.Unproven || !w.Auth.owns(writer) || !w.Auth.owns(holder) || !holder.SameLedgerConversation(*c) {
		return ClaimOther
	}
	return ClaimSibling
}

// SiblingIfDisclosed 는 대화를 밝히지 않은 요청(Unproven - 옛 클라이언트 · cc 를 못 읽은 fd)이 밝혔다면 쥔 카드가 형제였을 것인가다. 표시
// 전용이다 - 판정은 Owner 하나이고 이 값으로 형제 갈래를 열지 않는다. 그 닫기(leave · finish) 거절이 회수가 아니라 「쥔 카드에서 하거나 대화를 밝히는
// 클라이언트로 다시」(UndisclosedSiblingGuidance)를 안내하게 한다. 밝혔다면의 cc 는 쓴 카드의 원장 cc 다(WriterOf 가 Unproven 일 때 지은 그대로). 순수 함수다.
func (w OwnerWriter) SiblingIfDisclosed(holder OwnerCard) bool {
	if !w.Unproven {
		return false
	}
	w.Unproven = false
	return w.Owner(holder) == ClaimSibling
}

// WorktreeNote 는 형제 카드를 가리키는 문구의 워크트리 꼬리 「(워크트리 X)」다 - X 는 그 카드의 워크트리 끝 이름(store.WorktreeTail)을
// 표시용으로 자른 것이고, 비면 빈 글이다. 형제 finish · leave 응답의 줄(HolderCardLine)이 이 하나로 쓴다. 순수 함수다.
//
// ★ 워크트리 끝 이름은 그 요청의 **응답에만** 싣고, 원장의 영구 기록에는 사본을 남기지 않는다. 영구 기록(판단 본문 · item.*.fail 같은
// 실패 이벤트 · 추천 탈락 기록 pick_eval - 진행 화면의 사유 예시로 프로젝트를 읽는 다른 계정도 본다)에는 카드 id 와 거절 종류만 남긴다:
// 판단에는 빈 글로 부르고(HolderCardLine), 거절은 이름을 사유가 아니라 응답 전용 칸(store.ClaimHeldError.HolderWorktree ·
// service.RefusedError.Note)에 싣고 - 사유는 오류 글(Error)이 되어 실패 이벤트에 남는다 -, 추천 탈락은 저장한 뒤 응답 사본에만
// 덧붙인다(RejectionsInResponse).
func WorktreeNote(tail string) string {
	if tail == "" {
		return ""
	}
	return "(워크트리 " + ClipRunes(tail, 60) + ")"
}

// HeldWorktreeNote 는 거절 응답에 덧붙이는 「쥔 카드의 워크트리: X.」다(비면 빈 글) - 형제 pick 거절 · 대화를 안 밝힌 형제 닫기 거절이
// 응답 전용 칸의 이름을 이 하나로 낸다(API 의 claim_held · refused 메시지, 묶음 pick 의 탈락 상세, 추천 응답의 형제 탈락 상세 -
// RejectionsInResponse). 순수 함수다.
func HeldWorktreeNote(tail string) string {
	if tail == "" {
		return ""
	}
	return "쥔 카드의 워크트리: " + ClipRunes(tail, 60) + "."
}

// CloseVerb 는 선점을 닫는 동사다(finish · leave). 형제 카드 줄의 동사와 대화를 안 밝힌 형제 거절의 처방이 이 값으로 갈린다 - 처방은
// 원래 동작 하나만 다시 부르게 한다(leave 거절에 finish 를 권하지 않는다).
type CloseVerb int

const (
	CloseFinish CloseVerb = iota + 1
	CloseLeave
)

// HolderCardLine 은 같은 대화의 다른 카드 card 가 쥔 선점을 이 카드에서 닫았다(finish) · 놓았다(leave)는 한 줄이다(줄바꿈 없음). 카드
// 표기는 호출자가 정한다(원장 판단은 전체 id, 렌더는 짧은 id). worktree 는 그 카드의 워크트리 끝 이름이고 응답의 렌더만 넘긴다 - 판단
// 본문은 빈 글로 부른다(WorktreeNote 의 ★). 영어 표(lang 의 catalog)가 동사 · 워크트리 유무마다 줄 전체를 옮긴다. 순수 함수다.
func HolderCardLine(card, worktree string, verb CloseVerb) string {
	done := "닫았다"
	if verb == CloseLeave {
		done = "놓았다"
	}
	return "★ 같은 대화의 다른 카드 " + card + WorktreeNote(worktree) + " 가 쥔 선점을 이 카드에서 " + done + "."
}

// 닫기(finish · leave)가 주인이 아니라 거절될 때와 형제 pick 거절의 처방 중 같은 카드(SameCard) · 형제(Sibling) · 대화를 안 밝힌 형제
// (Undisclosed) 세 갈래의 글은 이 자리에서 쓴다 - 사유는 store(finish 의 ClaimHeldError) · service(leave 의 RefusedError)가, 처방은
// API(claim_held 의 guidance) · service(leave)가 부른다. 남의 선점(회수 - 사람)의 사유 · 처방과 형제 pick 거절의 사유(store.JudgeClaim)는
// 여기 없다. 세 갈래 모두 다른 계정 · 다른 기기의 선점에는 서지 않는다 - Sibling · Undisclosed 는 같은 계정 · 같은 기기 · 같은 원장 cc 일
// 때만(Owner · SiblingIfDisclosed), SameCard 는 요청이 스스로 낸 카드 id 에만 선다. 그리고 요청자가 주인이라고 단정하지 않는다 - 확인한
// 것은 카드들의 원장상 관계뿐이다(cc 없는 요청 · /clear 전 대화의 늦은 요청 · 카드 id 만 댄 공용 토큰일 수 있다).

// SameCardNotOwner 는 선점이 요청 카드 자신의 것인데 그 요청이 주인이 아닌 거절의 사유다(Owner 가 같은 카드에서 ClaimOther: 요청이 /clear
// 전 대화(Past)의 것이거나, 계정이 연 카드인데 주체가 그 계정 · 기기의 다시 잰 기기 토큰이 아니다). pick 재개 · finish · leave 가 같은 글을 낸다.
const SameCardNotOwner = "이 카드의 선점이지만 이 요청은 그 주인이 아니다 — /clear 전 대화의 늦은 요청이거나, 그 카드를 연 계정 · 기기의 토큰이 아니다"

// SameCardNotOwnerGuidance 는 SameCardNotOwner 거절의 처방이다: 그 카드의 선점이니 회수가 아니라, 그 카드를 연 계정 · 기기의 **지금**
// 대화에서 그 계정 · 기기의 토큰으로 다시 부른다. 이 글을 받는 쪽은 그 주인이 아니다(Owner 가 같은 카드에서 ClaimOther) - 갈래는 둘이다.
//   - 요청이 밝힌 cc 가 그 행의 지금 cc 와 다르다(WriterOf 의 Past): 행의 cc 는 아무것도 안 든 카드의 rekey(옛 판 훅)로만 바뀌므로, 그
//     선점은 rekey **뒤에** 그 행의 지금 대화가 집은 것이다. 늦은 요청을 보낸 쪽이 앞 대화다 - 그 요청은 버린다. 회수를 권하면 지금 대화의
//     살아 있는 선점을 푼다.
//   - 계정이 연 카드인데 주체가 그 계정 · 그 기기의 기기 토큰이 아니다(OwnerAuth.owns): 같은 계정의 **다른 기기**도 여기다. 회수를
//     권하면(CanReclaim 은 같은 계정이면 받는다) 다른 기기가 첫 기기에서 살아 있는 선점을 푸는 길이 처방에 실린다.
//
// 서버는 두 갈래를 가를 수 있다(Past 는 WriterOf 가 같은 Tx 에서 낸 값, 토큰은 owns 의 결과). 그래도 글을 하나로 두는 것은 두 갈래의 맞는
// 길이 같아서다 - 주인은 그 카드를 연 계정 · 기기의 지금 대화이고, 그 대화가 아닌 요청은 버리거나 그 대화 · 그 토큰으로 옮긴다. 그래서 칠
// 회수 명령을 싣지 않는다 - 앞 대화 카드의 회수 안내(PriorConversationClaimAdvice)는 보드 줄 전용이다.
const SameCardNotOwnerGuidance = "이 카드의 선점이다 — 주인은 그 카드를 연 계정 · 기기의 지금 대화다(/clear 를 지나 이 카드를 이어받은 대화면 그 대화). " +
	"그 대화에서, 그 계정 · 기기의 토큰(`fd login`)으로 다시 불러라. /clear 전 대화가 보낸 늦은 요청이면 그 요청은 버린다 - 회수할 일이 아니다."

// PriorConversationClaimAdvice 는 보드의 「이 창의 앞 대화 카드」 줄(mcpsrv.RenderPriorCards)의 길이다: 앞 대화(/clear · 재개 전)의 선점을
// 지금 대화에서 이어 하려면 먼저 넘겨받고(`fd pick <항목> --take` - 같은 창의 앞 방문 대화의 선점만 서버가 받는다), 넘겨받기가 거절되면
// 그 거절의 처방을 따른다. 그 줄을 읽는 쪽은 새 대화이고, 그 카드는 같은 계정 · 같은 기기에서 대화를 따라 떠나 온 카드라 이 길이 맞다. 같은
// 카드 거절의 처방(SameCardNotOwnerGuidance)은 이 글을 쓰지 않는다 - 그 거절을 받는 쪽은 앞 대화다.
//
// ★ 거절은 회수의 방아쇠가 아니다. 넘겨받기 거절 사유 가운데 other_window · holder_signaled · holder_open_elsewhere · holder_current 는 쥔
// 대화가 다른 곳에서 살아 있다는 증거다 - 사유마다 처방이 다르다(TakeRefusal). 그래서 이 줄은 「거절되면 회수」라고 말하지 않고, 회수는 조건이
// 붙은 한 줄(ReclaimLine - 그 카드가 끝났거나 오래 조용할 때만 사람이)로만 싣는다.
//
// 칠 명령 둘은 원래 프로젝트를 싣는다(TakeCommand · ReclaimLine 의 ReclaimCommand - 보드 줄의 선점은 그 보드 프로젝트의 것이다). 끼울 값이 파서가 그 글자
// 그대로 못 읽는 꼴이면 그 자리는 자리표시(<항목> · <프로젝트>)이고, 회수의 사유는 늘 자리표시라 회수 명령은 틀이다(붙여 넣어도 원장
// 변화 0). 넘겨받기 명령의 항목 자리표시는 `fd pick` 파서가 거절한다. 순수 함수다.
//
// ★ /clear · 재개 뒤의 대화는 언제나 새 카드이고 선점의 주인은 그것을 집은 대화다 - 앞 대화의 선점은 지금 대화의 것도, 그 형제의 것도
// 아니다. 그래서 「지금 대화에서 다시 불러라」는 이 줄의 길이 아니다(새 카드에서 부르면 남의 선점으로 거절된다). 넘겨받기가 먼저인 것은
// 같은 창이 이어 가는 자기 일이라 사람 회수가 필요 없어서다 - 회수는 그 뒤의 길이다.
func PriorConversationClaimAdvice(project, item string) string {
	return "앞 대화의 선점은 이 대화의 것이 아니다 - 이어서 하려면 넘겨받는다: " + TakeCommand(project, item) +
		" · 넘겨받기가 거절되면 그 거절의 처방을 따른다. " + ReclaimLine(project, item)
}

// siblingAdvice 는 형제 선점(같은 대화의 다른 카드가 쥔 선점)의 권고 「그 카드에서 이어 하거나, 이 카드에서 <닫기> 로 닫는다」다 - 형제 사유
// (SiblingClaimReason - pick 거절 · 추천 탈락)와 처방(SiblingClaimGuidance)이 이 한 자리의 글을 쓴다. closeVerbs 는 닫는 동사(명령) 목록이다.
func siblingAdvice(closeVerbs string) string {
	return "그 카드에서 이어 하거나, 이 카드에서 " + closeVerbs + " 로 닫는다"
}

// SiblingClaimReason 은 형제 선점의 사유다: 같은 대화의 다른 카드 holder 가 쥔 선점이라 pick 재개는 그 카드에서 한다. 단건 pick 거절
// (store.JudgeClaim 의 ClaimSibling 갈래 - 오류 글이 되어 item.claim.fail 에 남는다)과 추천 탈락 상세(rejectionsFor - pick_eval 에 남는다)가
// 이 하나를 쓴다. 둘 다 공유 기록이라 워크트리 이름은 싣지 않는다(WorktreeNote 의 ★). 순수 함수다.
func SiblingClaimReason(holder string) string {
	return "같은 대화의 다른 카드 " + holder + " 가 쥔 선점이다 — pick 재개는 카드마다다: " + siblingAdvice("finish · leave")
}

// SiblingClaimGuidance 는 형제 pick 거절(같은 대화의 다른 카드가 쥔 선점 - ClaimHeldError.Sibling)의 처방이다: 그 카드에서 이어 하거나
// 이 카드에서 닫는다(pick 재개는 카드마다다). 칠 명령은 원래 프로젝트를 싣고(--project), 실행되지 않는 꼴(본문 없는 finish)을 내지 않는다.
// 순수 함수다.
func SiblingClaimGuidance(project, item string) string {
	leave := "leave"
	if cmd := leaveCommand(project, item); cmd != "" {
		leave = cmd
	}
	return "같은 대화의 다른 카드가 쥔 선점이다 — " + siblingAdvice("finish(본문 · 옵션을 갖춰) · "+leave) + "(pick 재개는 카드마다다)."
}

// UndisclosedSiblingReason 은 대화를 안 밝힌 요청(SiblingIfDisclosed 가 참)의 닫기 거절 사유다: 항목 item 은 이 카드와 원장상 같은 대화인
// 다른 카드 holder 가 쥐었는데, 이 요청이 대화를 밝히지 않아 이 요청의 것으로 못 잰다. 워크트리 이름은 싣지 않는다(WorktreeNote 의 ★ - 이
// 글은 실패 이벤트에 남는다). 두 입력은 여기서 자른다(제어 문자 · 길이) - 부르는 자리마다 다르게 자르지 않게. 순수 함수다.
func UndisclosedSiblingReason(item, holder string) string {
	return fmt.Sprintf("%s 는 이 카드와 원장상 같은 대화인 다른 카드 %s 가 쥔 선점인데, 이 요청이 대화(session_cc)를 밝히지 않아 이 요청의 것으로 못 잰다",
		ClipRunes(item, 64), ClipRunes(holder, 64))
}

// UndisclosedSiblingGuidance 는 UndisclosedSiblingReason 거절의 처방이다: 그 카드를 연 계정 · 기기의 현재 대화에서, 그 카드에서 하거나
// 대화를 밝히는 클라이언트(fd · 플러그인을 올린 것)로 이 카드에서 **원래 동작(verb) 하나를 원래 프로젝트로** 다시 부른다. leave 는 칠 명령
// (--leave · --project)을 싣고, finish 는 본문 · 옵션을 그대로 둔 채 다시 부르라고만 한다(본문 없는 `fd finish <id>` 는 실행되지 않는다).
// 회수로 보내지 않되 요청자가 주인이라고 단정하지 않는다. 파서가 그대로 못 읽는 id · 프로젝트면 명령 줄을 내지 않는다(PickArg). 순수 함수다.
func UndisclosedSiblingGuidance(verb CloseVerb, project, item string) string {
	again := "같은 finish 를 본문 · 옵션 그대로"
	if PickArg(project) {
		again += "(`--project " + shellq.Word(project) + "`)"
	}
	if verb == CloseLeave {
		again = "같은 leave 를"
		if cmd := leaveCommand(project, item); cmd != "" {
			again = cmd + " 로"
		}
	}
	return "그 카드를 연 계정 · 기기의 현재 대화에서 다시 불러라: 그 카드(워크트리)에서, 또는 대화를 밝히는 클라이언트(fd · 플러그인을 올린 것)로 " +
		"이 카드에서 " + again + " 다시. 회수(fd claim release)는 이 선점에 쓰는 것이 아니다."
}

// leaveCommand 는 원래 프로젝트의 항목을 놓는 칠 명령 「`fd pick <id> --project <p> --leave "사유"`」다 - 집기 명령과 같은 함수
// (PickCommand)로 짓는다. 그래서 끼울 값이 파서가 그 글자 그대로 못 읽는 꼴(빈 프로젝트 · `-` 로 시작 · 앞뒤 공백 · 제어 문자)이면 빈
// 글이다(명령 줄을 내지 않는다 - --project 없는 명령은 지금 프로젝트의 같은 id 를, `-` 로 시작하는 id 는 플래그로 읽힌다).
func leaveCommand(project, item string) string {
	cmd, ok := PickCommand(model.ItemRef{Project: project, Item: item}, `--leave "사유"`)
	if !ok {
		return ""
	}
	return "`" + cmd + "`"
}

// OwnsClaim 은 쓰기 w 가 그 선점을 놓거나 끝낼 수 있는가다(Owner(holder).Owns()). 물은 차례 관문의 PassHolder 가 쓴다.
func (w OwnerWriter) OwnsClaim(holder OwnerCard) bool { return w.Owner(holder).Owns() }
