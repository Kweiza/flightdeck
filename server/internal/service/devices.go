package service

import (
	"context"
	"fmt"

	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/store"
)

// 기기 API - fd agent 가 원장 초인종을 맡는 세 표면이다(모두 계정 기기 토큰만, 기기는 토큰에서만 읽는다).
//   - PUT  /api/v1/devices/self/sessions: 세션 목록(생존 · 관측 · 점유). 순서 ① 꼴 → ② 자기 계정 세션마다 CanActOnSession → ③ 점유 →
//     ④ 번호 → ⑤ 적용. 거절은 까닭이 된 세션을 error.current 로 짚는다(model.SessionsDetail).
//   - GET  /api/v1/devices/self/attempts: 이 기기가 지금 울릴 시도(읽기 전용).
//   - POST /api/v1/notifications/{id}/delivered: 시도 결과 보고(수신 확인이 아니다).
//
// ★ 인가는 알림 표면과 한 판정이다(CanUseNotifications). 쓰기 둘은 쓰기 Tx 안에서 지금 주체를 다시 읽고(RequireActor - 잠금을 기다리는
// 사이 철회 · 토큰 교체 · 계정 끄기면 401) 그 주체로 다시 잰다. 멱등 재생은 따로 없다 - 같은 요청의 재시도가 처음부터 다시 지나 ①~③ 을
// 지금 다시 잰 뒤 업무 멱등(같은 번호 · 같은 본문 → unchanged, 같은 임대 · 같은 끝값 → unchanged)에 닿는다.
// ★ 거절은 늘 쓰기 0 이다(*judge.DeviceRefusal · NotFound · 401 · 403). 시각은 잠금 안의 서버 시계 하나다.

// DeviceQueryError 는 기기 시도 목록 물음의 잘못이다(400 bad_query).
type DeviceQueryError struct{ Reason string }

func (e *DeviceQueryError) Error() string { return "기기 시도 목록 물음: " + e.Reason }

// DeviceAttemptsAsk 는 GET /api/v1/devices/self/attempts 의 물음이다. Limit 0 은 model.AttemptsPageMax 다.
type DeviceAttemptsAsk struct {
	Agent string
	Gen   int64
	After int64
	Limit int
}

// normalized 는 물음을 잰다. 순수 함수다. 원값을 다듬지 않는다.
func (q DeviceAttemptsAsk) normalized() (DeviceAttemptsAsk, error) {
	switch {
	case !judge.AgentIDOK(q.Agent):
		return q, &DeviceQueryError{Reason: "agent 는 32자리 소문자 16진수다"}
	case q.Gen < 1:
		return q, &DeviceQueryError{Reason: "gen 은 1 이상이다(세션 목록 PUT 이 준 세대)"}
	case q.After < 0:
		return q, &DeviceQueryError{Reason: "after 는 0 이상이다"}
	case q.Limit < 0 || q.Limit > model.AttemptsPageMax:
		return q, &DeviceQueryError{Reason: fmt.Sprintf("limit 은 1 이상 %d 이하다", model.AttemptsPageMax)}
	case q.Limit == 0:
		q.Limit = model.AttemptsPageMax
	}
	return q, nil
}

// PutDeviceSessions 는 토큰 기기의 세션 목록을 맡는다(PUT /api/v1/devices/self/sessions).
func (s *Service) PutDeviceSessions(ctx context.Context, req model.DeviceSessionsPut) (model.DeviceSessionsResult, error) {
	if _, err := notifyAccount(ctx); err != nil {
		return model.DeviceSessionsResult{}, err
	}
	if r := judge.CheckSessionsPut(req); r != nil { // ① 꼴은 잠금 전에 거른다(쓰기 Tx 안에서 store 가 같은 함수로 다시 잰다)
		return model.DeviceSessionsResult{}, r
	}
	var out model.DeviceSessionsResult
	err := s.st.Tx(ctx, func(t *store.Tx) error {
		at := s.now() // 잠금을 얻은 뒤의 지금이다
		p, err := t.RequireActor(store.Actor{Principal: principalOf(ctx)}, at)
		if err != nil {
			return err
		}
		if v := CanUseNotifications(p); !v.OK {
			return &NotificationForbiddenError{Reason: v.Reason}
		}
		ids := make([]string, len(req.Sessions))
		for i, o := range req.Sessions {
			ids[i] = o.ID
		}
		owners, err := t.DeviceSessionOwners(p.AccountID, ids)
		if err != nil {
			return err
		}
		// ② 세션마다 소유권 - 자기 계정 범위만 본다: 원장에 없는 세션과 남의 계정 세션은 판정할 것이 없다(응답의 unknown - 남의 계정 세션의
		// 있음을 알리지 않는다). 같은 계정 다른 기기의 세션이 하나라도 있으면 목록 전부 0행이고 그 세션들을 짚는다.
		var foreign []string
		for _, id := range ids {
			if o, ok := owners[id]; ok && !CanActOnSession(p, o.Session).OK {
				foreign = append(foreign, id)
			}
		}
		if len(foreign) > 0 {
			s.log.WarnContext(ctx, "세션 목록을 거절했다(같은 계정 다른 기기 세션)", "sessions", len(foreign), "principal", p.Label())
			return judge.SessionForbiddenRefusal(foreign)
		}
		out, err = t.PutDeviceSessions(store.DevicePut{Machine: p.MachineID, Account: p.AccountID, Req: req, At: at})
		return err
	})
	if err != nil {
		return model.DeviceSessionsResult{}, err
	}
	return out, nil
}

// DeviceAttempts 는 토큰 기기가 지금 울릴 시도 한 쪽이다(GET /api/v1/devices/self/attempts). 쓰지 않는다.
func (s *Service) DeviceAttempts(ctx context.Context, q DeviceAttemptsAsk) (model.DeviceAttemptsPage, error) {
	if _, err := notifyAccount(ctx); err != nil {
		return model.DeviceAttemptsPage{}, err
	}
	q, err := q.normalized()
	if err != nil {
		return model.DeviceAttemptsPage{}, err
	}
	p := principalOf(ctx)
	var out model.DeviceAttemptsPage
	err = s.st.ReadTx(ctx, func(r store.Reader) error {
		var err error
		out, err = store.DeviceAttemptsIn(ctx, r, store.DeviceAttemptsQuery{Machine: p.MachineID, Account: p.AccountID, Agent: q.Agent,
			Gen: q.Gen, After: q.After, Limit: q.Limit, Now: s.now()})
		return err
	})
	if err != nil {
		return model.DeviceAttemptsPage{}, err
	}
	return out, nil
}

// ReportAttempts 는 알림 notification 의 시도 결과 보고다(POST /api/v1/notifications/{id}/delivered).
func (s *Service) ReportAttempts(ctx context.Context, notification int64, rep model.AttemptReport) (model.AttemptReportResults, error) {
	if _, err := notifyAccount(ctx); err != nil {
		return model.AttemptReportResults{}, err
	}
	if r := judge.CheckAttemptReport(rep); r != nil {
		return model.AttemptReportResults{}, r
	}
	var out model.AttemptReportResults
	err := s.st.Tx(ctx, func(t *store.Tx) error {
		at := s.now()
		p, err := t.RequireActor(store.Actor{Principal: principalOf(ctx)}, at)
		if err != nil {
			return err
		}
		if v := CanUseNotifications(p); !v.OK {
			return &NotificationForbiddenError{Reason: v.Reason}
		}
		out, err = t.SettleAttempts(store.AttemptSettle{Principal: p, Notification: notification, Report: rep, At: at})
		return err
	})
	if err != nil {
		return model.AttemptReportResults{}, err
	}
	return out, nil
}
