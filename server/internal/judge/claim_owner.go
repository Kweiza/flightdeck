package judge

// 선점 주인 판정 - 「이 선점은 이 쓰기의 것인가」를 재는 한 자리다(DESIGN 「선점의 주인은 대화다」). 지목 연산(pick 재개 · leave ·
// finish)과 물은 차례 관문의 PassHolder · 부모 닫을 차례의 Self 가 이 하나로 잰다. 순수 함수만 둔다 - 재료(쥔 카드 행 · 쓴 카드 행 · 다시 잰
// 주체)는 store 가 쓰기 Tx 안에서 읽는다(store 의 ClaimOwned · fillGate).
//
// ★ 대화 열쇠는 새로 짓지 않는다: 같은 대화는 SameLedgerConversation(기계 · cc 가 차 있고 같다), 쓴 대화는 WriterOf(쓴 카드 행 + 요청이
// 밝힌 cc - Past)다. 여기는 그 둘 위에 「주인」을 세울 뿐이다.
// ★ 같은 대화로 넓히는 갈래(형제)는 한 계정의 한 기기 안에서만 선다. cc 는 호출자가 내는 글이라 그것만 같아서는 주인이 아니다 - 계정과
// 기계는 서버가 인증한 기기 토큰에서만 온다(OwnerAuth). 다른 계정 · 다른 기기의 같은 cc 글은 남이다. 워크트리 · 경로는 기기마다 다른
// 로컬 git 의 것이라 판정 재료가 아니다.

// OwnerCard 는 선점 주인 판정의 카드 한 장이다: 원장 세션 열쇠(id · 지금 기계 · 지금 cc)와 그 카드를 연 계정(session.account_id - 계정 없이
// 열린 카드는 빈 글).
type OwnerCard struct {
	CardSession
	Account string
}

// OwnerAuth 는 형제 갈래를 여는 주체 몫이다: 쓰기 Tx 안에서 다시 잰 기기 토큰 주체의 계정 · 기계. 그 밖 주체(공용 토큰 · 무인증 전환 ·
// 화면 세션 · 서버 안 호출)와 다시 재어 사라진 주체는 영값이다 - 형제 갈래가 없다(카드 id 만).
type OwnerAuth struct {
	Account string
	Machine string
}

// OwnerWriter 는 선점을 다루는 쓰기 쪽이다: 쓴 대화(WriterOf - 쓴 카드 행과 요청이 밝힌 cc), 쓴 카드를 연 계정, 그리고 주체(OwnerAuth).
type OwnerWriter struct {
	GateWriter
	Account string
	Auth    OwnerAuth
}

// OwnsClaim 은 쓰기 w 가 카드 holder 가 쥔 선점의 주인인가다. 순수 함수다. 참은 둘 중 하나다:
//
//   - 같은 카드이고 요청이 그 카드의 지금 대화의 것이다(¬Past - /clear 전 대화의 늦은 요청은 아니다).
//   - 형제: 주체가 기기 토큰이고(Auth.Account 가 차 있다), 쓴 카드 · 쥔 카드가 둘 다 그 주체의 계정이 연 카드이며, 쓴 대화의 기계가 그
//     토큰의 기계이고, 두 카드가 같은 대화다(SameLedgerConversation - 같은 기계 · 같은 비어 있지 않은 cc).
//
// 쥔 카드가 없거나(빈 id) 쓴 카드가 원장에 없으면(Conv nil) 거짓이다.
func (w OwnerWriter) OwnsClaim(holder OwnerCard) bool {
	c := w.Conv
	switch {
	case c == nil || holder.ID == "":
		return false
	case holder.ID == c.ID && !w.Past:
		return true
	}
	return w.Auth.Account != "" && c.Machine == w.Auth.Machine &&
		w.Account == w.Auth.Account && holder.Account == w.Auth.Account &&
		holder.SameLedgerConversation(*c)
}
