package board

import (
	"time"

	"github.com/kweiza/flightdeck/internal/judge"
)

// Receiver 는 카드 하나의 받을 세션 칸이다(judge.Receiver 의 응답 꼴 - 카드 표지 Mark · 상세 표지 View · 넘기기 응답 · 받을 후보 읽기가 같은
// 꼴이다). State 가 빈 글이면 열린 물은 차례가 아니다.
//   - Turn 은 그 물은 차례의 처음 진입 id 다(넘기기 기대값). View.Turn(사람 동작의 기대값, 최근 진입 id)과 다른 칸이다.
//   - Mark 는 물은 세션의 세대다(넘기기 · pick 대기열이 바꾼다). 넘기기 · 다시 태우기의 expect_mark 가 이 값이다.
//   - Cleared 는 물은 세션 행이 /clear 로 새 대화(그 cc)를 열었다는 힌트다(판정을 당기지 않는다).
//   - Waiting 은 대기열 차례(none · quiet)에 묶인 열린 답이다(없으면 nil).
type Receiver struct {
	State      string     `json:"state,omitempty"`
	Session    string     `json:"session,omitempty"`
	Machine    string     `json:"machine,omitempty"`
	CC         string     `json:"cc,omitempty"`
	Label      string     `json:"label,omitempty"`
	Turn       int64      `json:"turn"`
	Mark       int64      `json:"mark"`
	Handed     string     `json:"handed,omitempty"`
	LastSeen   *time.Time `json:"last_seen,omitempty"`
	AliveUntil *time.Time `json:"alive_until,omitempty"`
	Cleared    string     `json:"cleared,omitempty"`
	Waiting    *Waiting   `json:"waiting,omitempty"`
}

// Waiting 은 대기열 카드 하나의 답 대기다: 그 차례에 묶인 알림의 열린 대상 수와 그 가운데 가장 이른 알림 시각.
type Waiting struct {
	Count int       `json:"count"`
	Since time.Time `json:"since"`
}

// ReceiverOf 는 받을 세션 판정 v 의 칸이다. 순수 함수다. label 은 물은 대화의 표지(ConversationLabel), cleared 는 /clear 뒤 그 세션의 지금
// cc(없으면 빈 글), wait 는 그 차례의 답 대기다 - 물은 대화가 있을 때만 cleared 를, 대기열 차례(judge.ReceiverState.Queued)이고 열린 답이
// 있을 때만 waiting 을 싣는다.
func ReceiverOf(v judge.ReceiverView, label, cleared string, wait Waiting) Receiver {
	out := Receiver{State: string(v.State), Turn: v.Turn, Mark: v.Mark, Handed: v.Handed, LastSeen: v.LastSeen}
	if a := v.Asker; a != nil {
		out.Session, out.Machine, out.CC, out.Label, out.Cleared = a.ID, a.Machine, a.CC, label, cleared
	}
	if !v.AliveUntil.IsZero() {
		until := v.AliveUntil
		out.AliveUntil = &until
	}
	if v.State.Queued() && wait.Count > 0 {
		out.Waiting = &wait
	}
	return out
}
