package judge

import (
	"fmt"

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
// 표시용으로 자른 것이고, 비면 빈 글이다. 형제 pick 거절 · 추천 탈락 사유 · 대화를 안 밝힌 형제 닫기 거절 · 형제 finish · leave 응답이 이 하나로
// 쓴다. 순수 함수다.
func WorktreeNote(tail string) string {
	if tail == "" {
		return ""
	}
	return "(워크트리 " + ClipRunes(tail, 60) + ")"
}

// 닫기(finish · leave)가 주인이 아니라 거절될 때의 사유 · 처방 글 - 사유는 store(finish 의 ClaimHeldError) · service(leave 의 RefusedError)가,
// 처방은 API(claim_held 의 guidance) · service(leave)가 이 한 자리에서 쓴다. 처방은 판정 갈래마다 하나다: 남의 선점은 회수(사람), 같은
// 카드의 주인 아님(SameCard)은 그 카드의 지금 대화 · 그 토큰, 대화를 안 밝힌 형제(Undisclosed)는 그 카드 또는 대화를 밝히는 클라이언트다.
// 앞 둘은 다른 계정 · 다른 기기의 선점을 「이 대화의 것」이라 말하지 않는다 - Undisclosed 는 SiblingIfDisclosed(같은 계정 · 같은 기기 ·
// 같은 원장 cc)가 참일 때만 선다.

// SameCardNotOwner 는 선점이 요청 카드 자신의 것인데 그 요청이 주인이 아닌 거절의 사유다(Owner 가 같은 카드에서 ClaimOther: 요청이 /clear
// 전 대화(Past)의 것이거나, 계정이 연 카드인데 주체가 그 계정 · 기기의 다시 잰 기기 토큰이 아니다). pick 재개 · finish · leave 가 같은 글을 낸다.
const SameCardNotOwner = "이 카드의 선점이지만 이 요청은 그 주인이 아니다 — /clear 전 대화의 늦은 요청이거나, 그 카드를 연 계정 · 기기의 토큰이 아니다"

// SameCardNotOwnerGuidance 는 SameCardNotOwner 거절의 처방이다. 세션 행은 /clear 를 지나도 같은 id 로 이어지고 cc 만 새 대화로 바뀐다
// (WriterOf) - 그래서 그 카드의 주인은 지금 대화이고, 지금 있는 길은 지금 대화에서 · 그 카드를 연 계정 · 기기의 토큰으로 다시 부르는 것이다.
// 회수로 보내지 않는다(그 카드의 선점은 남의 것이 아니다).
const SameCardNotOwnerGuidance = "이 카드의 선점이다 — 지금 대화(/clear 뒤)에서, 그 카드를 연 계정 · 기기의 토큰(`fd login`)으로 다시 불러라."

// UndisclosedSiblingReason 은 대화를 안 밝힌 요청(SiblingIfDisclosed 가 참)의 닫기 거절 사유다: 항목 item 은 같은 대화의 다른 카드
// holder(워크트리 끝 이름 worktree)가 쥐었는데, 이 요청으로는 이 대화의 것으로 못 잰다. 순수 함수다.
func UndisclosedSiblingReason(item, holder, worktree string) string {
	return fmt.Sprintf("%s 는 같은 대화의 다른 카드 %s%s 가 쥔 선점인데, 이 요청이 대화(session_cc)를 밝히지 않아 이 대화의 것으로 못 잰다",
		item, holder, WorktreeNote(worktree))
}

// UndisclosedSiblingGuidance 는 UndisclosedSiblingReason 거절의 처방이다: 그 카드에서 닫거나, 대화를 밝히는 클라이언트(fd · 플러그인을 올린
// 것)로 이 카드에서 다시 부른다. 회수로 보내지 않는다 - 주인은 이 대화다. 칠 명령의 항목 id 는 셸 인용 도우미로 감싸고, 제어 문자가 든 id 면
// 명령 줄을 내지 않는다. 순수 함수다.
func UndisclosedSiblingGuidance(item string) string {
	onCard := "그 카드(워크트리)에서 닫거나"
	if shellq.Plain(item) {
		w := shellq.Word(item)
		onCard = "그 카드(워크트리)에서 `fd finish " + w + "` · `fd pick " + w + " --leave \"사유\"` 로 닫거나"
	}
	return onCard + ", 대화를 밝히는 클라이언트(fd · 플러그인을 올린 것)로 이 카드에서 다시 불러라. " +
		"회수(fd claim release)는 이 선점에 쓰는 것이 아니다 - 주인은 이 대화다."
}

// OwnsClaim 은 쓰기 w 가 그 선점을 놓거나 끝낼 수 있는가다(Owner(holder).Owns()). 물은 차례 관문의 PassHolder 가 쓴다.
func (w OwnerWriter) OwnsClaim(holder OwnerCard) bool { return w.Owner(holder).Owns() }
