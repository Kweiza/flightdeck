// Package mail 은 초대 · 암호 재설정 링크를 사람에게 전하는 자리다(설계 「관리자 화면」 · 확장 자리).
//
// ★ 기본 구현(Screen)은 메일을 안 보낸다 - 링크를 관리자 화면에 한 번 보이고 사람이 전한다. 조립(fd serve)이 Mailer 를 안 꽂아도
// 표면은 Screen 으로 접는다: 기본값이 곧 안전한 쪽이라 배선이 빠져도 링크가 어딘가로 새지 않는다. SMTP 같은 구현은 후속이다.
package mail

import (
	"context"
	"time"
)

// Kind 는 무엇을 전하는 메일인가다.
type Kind string

const (
	KindInvite        Kind = "invite"
	KindPasswordReset Kind = "password_reset"
)

// Message 는 전할 것 하나다.
//
// ★ Path 는 비밀을 싣는다(초대 · 재설정 토큰). 구현은 이 값을 로그 · 오류 · 지표에 싣지 않는다 - 보낼 곳(받는 사람의 메일함)에만 싣는다.
type Message struct {
	Kind Kind
	// To 는 받는 사람 메일 주소다. 비면 받는 사람을 모른다(화면에 보이는 수밖에 없다).
	To string
	// Login 은 그 계정의 로그인 이름이다(재설정). 초대면 비어 있다.
	Login string
	// Path 는 이 서버의 절대 경로다(`/invite/<토큰>` · `/reset/<토큰>`). 서버 주소는 붙이지 않는다 - 표면이 Host 로 주소를 짓지 않는다.
	Path      string
	ExpiresAt time.Time
}

// Receipt 는 전한 결과다.
type Receipt struct {
	// ShowLink 가 참이면 화면이 링크를 한 번 보인다(사람이 전한다).
	ShowLink bool
	// Note 는 화면에 보일 한 줄이다.
	Note string
}

// Mailer 는 링크를 전하는 길이다. 오류를 내면 표면은 링크를 화면에 보인다(링크를 잃지 않는다).
type Mailer interface {
	Deliver(ctx context.Context, m Message) (Receipt, error)
}

// Screen 은 메일을 안 보내는 기본 구현이다.
type Screen struct{}

// Deliver 는 아무 데도 안 보내고 링크를 화면에 보이라고 답한다.
func (Screen) Deliver(context.Context, Message) (Receipt, error) {
	return Receipt{ShowLink: true, Note: "이 서버는 메일을 안 보낸다 - 아래 링크를 받을 사람에게 직접 전해라(한 번만 보인다)."}, nil
}

// FailedNote 는 Mailer 가 오류를 냈을 때 화면이 보이는 한 줄이다.
const FailedNote = "메일을 못 보냈다 - 아래 링크를 받을 사람에게 직접 전해라(한 번만 보인다)."
