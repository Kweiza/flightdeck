package judge

import "github.com/kweiza/flightdeck/internal/auth"

// AttachmentUse 는 첨부 판정의 쓰임이다.
type AttachmentUse int

const (
	// UseHead 는 HEAD /api/v1/attachments/{sha} 다 - 이 주체가 다시 올릴 필요가 없는가.
	UseHead AttachmentUse = iota
	// UseGet 은 GET /att/{sha} 다 - 이 주체가 바이트를 내려받아도 되는가.
	UseGet
	// UseRef 는 본문의 att: 줄을 참조 행으로 만들어도 되는가다(쓰기 Tx 안).
	UseRef
)

// AttachmentFacts 는 판정 재료다 - 원장에서 한 질의로 읽는다(store.AttachmentFacts).
type AttachmentFacts struct {
	Stored   bool     // 그 sha 의 첨부 행이 하나라도 있다
	Mine     bool     // (sha, 주체 계정) 행이 있다 - 이 주체가 올렸다
	Projects []string // 그 sha 를 참조하는 행의 서로 다른 프로젝트 전부(프로젝트 없는 판단 참조는 빈 글)
	Present  bool     // 바이트가 자리에 있다(HEAD 만 본다)
}

// AttachmentAccess 는 주체 p 가 쓰임 use 로 그 첨부에 닿아도 되는가다. 순수 함수다. 세 쓰임의 판정이 이 한 함수에 있다:
//   - Ref  = 계정 주체(auth.AccountPrincipal) ∧ Stored ∧ (Mine ∨ 그 sha 참조의 어느 프로젝트를 볼 수 있음)
//   - Head = Ref ∧ Present(행만 있고 바이트가 없으면 다시 올려야 한다)
//   - Get  = 계정 주체 ∧ Stored ∧ 그 sha 참조의 어느 프로젝트를 볼 수 있음 - 올린 사람이어도 참조가 없으면 아니다(스펙 4.6.2)
//
// 볼 수 있음은 auth.CanView 하나다. 프로젝트 목록은 자르지 않고 받는다(앞에서 자르면 볼 수 있는 참조가 잘려 거짓 거절이 난다).
func AttachmentAccess(use AttachmentUse, p auth.Principal, f AttachmentFacts) bool {
	if !auth.AccountPrincipal(p) || !f.Stored {
		return false
	}
	visible := false
	for _, pr := range f.Projects {
		if auth.CanView(p, pr) {
			visible = true
			break
		}
	}
	switch use {
	case UseGet:
		return visible
	case UseHead:
		return f.Present && (f.Mine || visible)
	}
	return f.Mine || visible
}
