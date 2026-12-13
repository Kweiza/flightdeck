package judge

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
// 전용이다 - 판정은 Owner 하나이고 이 값으로 형제 갈래를 열지 않는다. 그 거절이 회수가 아니라 「쥔 카드에서 하거나 대화를 밝히는 클라이언트로
// 다시」를 안내하게 한다. 밝혔다면의 cc 는 쓴 카드의 원장 cc 다(WriterOf 가 Unproven 일 때 지은 그대로). 순수 함수다.
func (w OwnerWriter) SiblingIfDisclosed(holder OwnerCard) bool {
	if !w.Unproven {
		return false
	}
	w.Unproven = false
	return w.Owner(holder) == ClaimSibling
}

// WorktreeNote 는 형제 카드를 가리키는 문구의 워크트리 꼬리 「(워크트리 X)」다 - X 는 그 카드의 워크트리 끝 이름(store.WorktreeTail)을
// 표시용으로 자른 것이고, 비면 빈 글이다. 형제 pick 거절 · 추천 탈락 사유 · 형제 leave 거절 · 형제 finish 응답이 이 하나로 쓴다. 순수 함수다.
func WorktreeNote(tail string) string {
	if tail == "" {
		return ""
	}
	return "(워크트리 " + ClipRunes(tail, 60) + ")"
}

// OwnsClaim 은 쓰기 w 가 그 선점을 놓거나 끝낼 수 있는가다(Owner(holder).Owns()). 물은 차례 관문의 PassHolder 가 쓴다.
func (w OwnerWriter) OwnsClaim(holder OwnerCard) bool { return w.Owner(holder).Owns() }
