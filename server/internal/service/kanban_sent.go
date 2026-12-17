package service

import (
	"context"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/store"
)

// axisSent 는 칸반의 보낸 쪽 집계 실패 이름이다(Failures 한 줄).
const axisSent = "sent"

// KanbanSent 는 칸반의 보낸 쪽 집계다: 보는 계정이 사람으로 보낸 원장 발송 알림의 받는 쪽 전달 상태를 카드마다 나쁜 쪽 하나로 접은 것
// (judge.SentChip). 어느 기기 · 세션이 받았는지는 싣지 않는다.
//   - Cards: 카드 id → waiting(전달 대기) · unknown(전달 불명) · unread(안 읽힘). 칩이 없는 카드는 없다.
//   - Unread · Waiting: 그 칩의 카드 장 수(머리 「안 읽힘 a장 · 전달 대기 b장」 - 대상 수가 아니다).
//   - Clipped: 열린 대상이 상한(store.SentTargetsMax)을 넘어 오래된 것을 안 셌다.
type KanbanSent struct {
	Unread  int               `json:"unread"`
	Waiting int               `json:"waiting"`
	Cards   map[string]string `json:"cards"`
	Clipped bool              `json:"clipped"`
}

// kanbanSent 는 프로젝트 project 의 보낸 쪽 집계다(지금 now). 계정이 없는 주체(공용 토큰 · 무인증)는 보낸 사람이 아니라 nil 이고, 못 읽으면
// nil 과 실패 한 줄(sent)이다 - 칩 0 을 「안 읽힌 것 없음」으로 접지 않는다.
func (s *Service) kanbanSent(ctx context.Context, project string, now time.Time, d *derive) *KanbanSent {
	p, _ := auth.FromContext(ctx)
	if p.AccountID == "" {
		return nil
	}
	var got store.SentTargets
	err := s.st.ReadTx(ctx, func(r store.Reader) error {
		var err error
		got, err = store.SentTargetsIn(ctx, r, project, p.AccountID)
		return err
	})
	if err != nil {
		s.failQuery(ctx, d, axisSent, err)
		return nil
	}
	out := &KanbanSent{Cards: map[string]string{}, Clipped: got.Clipped}
	for _, t := range got.Targets {
		res := judge.Delivery(model.RingLedger, t.Target, store.PlanAttemptsOf(t.Attempts), now)
		if res.Delivery == nil {
			continue
		}
		if c := judge.SentChip(out.Cards[t.Item], res.Delivery.State); c != "" {
			out.Cards[t.Item] = c
		}
	}
	for _, c := range out.Cards {
		switch c {
		case model.DeliveryUnread:
			out.Unread++
		case model.DeliveryWaiting:
			out.Waiting++
		}
	}
	return out
}
