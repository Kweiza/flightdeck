package service

import (
	"context"
	"fmt"
	"net/http"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/board"
	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/store"
)

// 보드 답의 전달 보고 - POST /api/v1/deliveries/{id}/emitted · /received. 받을 대화의 훅(분리 자식)이 출력 시도와 수령을 원장에 적는다.
//
// ★ 받을 대화만 쓴다: 요청의 (session, session_cc) 가 그 기기 토큰의 세션 행 · 그 행의 지금 대화여야 하고(proveConversation - notices 의
//   asks · 채팅 답과 같은 증명), 그 대화가 그 전달 줄의 받을 대화여야 한다(judge.DeliveryMine). 증명이 안 서면 403, 남의 줄 · 없는 줄은
//   둘 다 404 다(남의 대화에 전달 줄이 있는지를 알려 주지 않는다). 거절은 모두 쓰기 앞이다.
// ★ 수령과 묻기 카드 닫기는 한 Tx 다 - 「받았는데 안 닫힘」 · 「닫혔는데 수령 없음」이 원장에 남지 않는다. 같은 수령의 되풀이는 쓰기 0 이다.
// ★ 계정 알림의 확인과 독립이다: 이 보고는 알림 확인을 안 하고, 알림 확인은 전달 상태를 안 바꾼다(judge 의 delivery.go 머리).
// ★ 멱등은 업무 트랜잭션이 정본이다(사람 동작 /act 와 같은 꼴 - TxIdem): 같은 Tx 에서 인가(deliveryOfMine - 지금 대화 증명 · 받을 대화)를
//   먼저 다시 잰 **뒤** 같은 키의 기록을 찾아 첫 응답 바이트를 재생하거나(replayTxIdem), 상태를 바꾸고 그 응답을 같은 Tx 에 봉인한다
//   (sealTxIdem). 미들웨어가 커밋 뒤에 남기면 그 틈의 재기동이 같은 출력 시도를 두 번 세고, 메모리 재생은 /clear 뒤의 같은 키에도 대화
//   증명을 다시 안 재고 옛 성공을 냈다. 거절은 저장 0 이다(지금 상태에 기댄 409 가 같은 키에 굳지 않는다).

// DeliveryInput 은 전달 보고 하나다. 칸은 원값 그대로 쓴다(다듬으면 다른 대화의 줄을 친다).
//   - ID: 전달 줄 id(수령 표지 #d<id> 의 값). Session · SessionCC: 보고하는 대화. Receipt: 수령 근거(received 만 - transcript · action).
type DeliveryInput struct {
	ID, Session, SessionCC, Receipt string
	// Reporter 는 이 보고를 보낸 실행의 대화다(요청 머리 api.ReporterCCHeader - 비면 모름). SessionCC 와 같을 때만 떠난 뒤 쓰기로 센다
	// (noteReportedWrite - 기기 훑기가 떠난 대화의 몫을 대신 보낸 것은 안 센다).
	Reporter string
	// Idem 은 이 보고의 멱등 몫이다(api 가 미들웨어에서 받은 키 · 지문 - 비면 기록을 안 읽고 안 쓴다).
	Idem TxIdem
}

// DeliveryResult 는 전달 보고의 결과다(같은 Tx 에서 쓴 뒤 다시 읽은 줄). Unchanged 면 쓰지 않았다(끝난 줄 - 응답의 상태를 보고 그 줄의
// 출력을 멈춘다). CloseSkipped 는 수령은 적었지만 묻기 카드를 닫지 못한 까닭이다(남이 쥔 카드).
type DeliveryResult struct {
	Delivery     store.Delivery `json:"delivery"`
	Unchanged    bool           `json:"unchanged"`
	CloseSkipped string         `json:"close_skipped,omitempty"`
}

// 전달 보고의 거절 코드다.
const (
	CodeDeliveryForbidden  = "delivery_forbidden"  // 403 - 대화 증명이 안 선다(기기 토큰 아님 · 남의 세션 행 · 지난 cc)
	CodeDeliveryNotFound   = "not_found"           // 404 - 없는 줄 · 남의 대화 몫 줄
	CodeDeliverySuperseded = "delivery_superseded" // 409 - 받을 대화가 바뀐 · 새 답이 덮은 · 폐기한 카드 · 지난 차례 줄의 수령
	CodeDeliveryBadInput   = "bad_delivery"        // 400 - 보고하는 대화 칸이 없다 · 수령 근거 꼴이 아니다
)

// DeliveryRefusedError 는 전달 보고의 거절이다(쓰기 0). Status 는 HTTP 상태다.
type DeliveryRefusedError struct {
	Status                 int
	Code, Reason, Guidance string
}

func (e *DeliveryRefusedError) Error() string { return "전달 보고 거절: " + e.Reason }

// checkDeliveryInput 은 원장을 읽기 전에 잴 수 있는 꼴이다. 순수 함수다. received 면 수령 근거가 있어야 한다.
func checkDeliveryInput(in DeliveryInput, received bool) error {
	if in.ID == "" || in.Session == "" || in.SessionCC == "" {
		return &DeliveryRefusedError{Status: http.StatusBadRequest, Code: CodeDeliveryBadInput,
			Reason:   "전달 보고는 줄 id 와 보고하는 대화(session · session_cc)를 싣는다",
			Guidance: "notices 의 asks.deliveries 가 준 id 와 그 대화의 session · session_cc 를 실어라."}
	}
	if received && !judge.ReceiptOK(in.Receipt) {
		return &DeliveryRefusedError{Status: http.StatusBadRequest, Code: CodeDeliveryBadInput,
			Reason:   fmt.Sprintf("모르는 수령 근거 %q 다", clip(in.Receipt, 32)),
			Guidance: "receipt 는 transcript(대화 기록에서 수령 표지를 찾음) · action(그 대화가 카드에 동작함) 중 하나다."}
	}
	return nil
}

// DeliveryEmitted 는 받을 대화의 출력 시도 하나를 적는다(열린 줄 → emitted, 시도 수 +1). 끝난 줄이면 쓰기 0(Unchanged). 같은 키의 재시도는
// 인가를 다시 잰 뒤 첫 응답이다(시도 수를 두 번 세지 않는다).
func (s *Service) DeliveryEmitted(ctx context.Context, in DeliveryInput) (TxOutcome[DeliveryResult], error) {
	if err := checkDeliveryInput(in, false); err != nil {
		return TxOutcome[DeliveryResult]{}, err
	}
	return retakeTxIdem(func(attempt int) (TxOutcome[DeliveryResult], error) {
		var tx TxOutcome[DeliveryResult]
		err := s.st.Tx(ctx, func(t *store.Tx) error {
			d, err := s.deliveryOfMine(ctx, t, in)
			if err != nil {
				return err
			}
			if done, err := replayTxIdem(t, in.Idem, txIdemConflict(), &tx); done || err != nil {
				return err
			}
			var out DeliveryResult
			step := judge.DeliveryEmitStep(d.State)
			out.Unchanged = step.Unchanged
			if !step.Unchanged {
				if err := t.SetDeliveryEmitted(d.ID, s.now()); err != nil {
					return err
				}
				// 대화를 증명한 쓰기는 그 대화가 보낸 것일 때 떠난 뒤 신호로도 센다(넘겨받기의 holder_signaled 재료 - noteReportedWrite). 바뀐
				// 것이 있을 때만 - 재생(replayTxIdem) · 끝난 줄의 되풀이는 안 센다.
				if err := noteReportedWrite(t, in.Session, in.SessionCC, in.Reporter, s.now()); err != nil {
					return err
				}
			}
			if err := s.deliveryReread(t, d.ID, &out); err != nil {
				return err
			}
			return sealTxIdem(s, t, in.Idem, attempt, http.StatusOK, out, &tx)
		})
		return tx, err
	})
}

// DeliveryReceived 는 받을 대화의 수령을 적는다: 열린 줄을 받음(received)으로 끝내고, 그 카드가 묻기 카드(board.ClosesOnChatAnswer)면 같은
// Tx 에서 닫는다(closed). 이미 받음 · 닫힘이면 쓰기 0(Unchanged - 같은 수령의 되풀이). 덮인 줄 · 줄의 차례가 카드의 지금(마지막) 물은
// 차례가 아닌 줄이면 409(쓰기 0 · 닫기 0). 판정은 judge.DeliveryReceiveStep 하나다(카드의 열림 · 선점 · 물은 차례는 이 Tx 에서 다시 읽은 값).
// 수령 근거 action 을 원장 사건과 맞대지 않는 까닭은 judge 의 Receipt* 아래 ★.
func (s *Service) DeliveryReceived(ctx context.Context, in DeliveryInput) (TxOutcome[DeliveryResult], error) {
	if err := checkDeliveryInput(in, true); err != nil {
		return TxOutcome[DeliveryResult]{}, err
	}
	p := principalOf(ctx)
	return retakeTxIdem(func(attempt int) (TxOutcome[DeliveryResult], error) {
		var tx TxOutcome[DeliveryResult]
		err := s.st.Tx(ctx, func(t *store.Tx) error {
			d, err := s.deliveryOfMine(ctx, t, in)
			if err != nil {
				return err
			}
			if done, err := replayTxIdem(t, in.Idem, txIdemConflict(), &tx); done || err != nil {
				return err
			}
			var out DeliveryResult
			if err := s.deliveryReceiveTx(t, p, in, d, &out); err != nil {
				return err
			}
			return sealTxIdem(s, t, in.Idem, attempt, http.StatusOK, out, &tx)
		})
		return tx, err
	})
}

// deliveryReceiveTx 는 DeliveryReceived 의 상태 바꾸기다(인가를 지난 같은 Tx 안 - 판정 · 수령 · 닫기 · 다시 읽기).
func (s *Service) deliveryReceiveTx(t *store.Tx, p auth.Principal, in DeliveryInput, d store.Delivery, out *DeliveryResult) error {
	it, err := t.GetItem(d.Project, d.Item)
	if err != nil {
		return err
	}
	held, err := t.Claimed(d.Project, d.Item)
	if err != nil {
		return err
	}
	open, err := t.LastAskedTurn(d.Project, d.Item)
	if err != nil {
		return err
	}
	step := judge.DeliveryReceiveStep(d.State, d.Turn == open.Turn, board.ClosesOnChatAnswer(it.Labels), it.State.Closed(), held)
	if step.Superseded {
		return &DeliveryRefusedError{Status: http.StatusConflict, Code: CodeDeliverySuperseded,
			Reason:   "받을 대화가 바뀌었거나 같은 카드의 새 답 · 새 차례 · 폐기가 덮은 줄이다",
			Guidance: "이 줄의 출력을 멈춰라 - 지금 받을 몫은 notices 의 asks.deliveries 에 있다."}
	}
	out.Unchanged = step.Unchanged
	if step.Unchanged {
		return s.deliveryReread(t, d.ID, out)
	}
	now := s.now()
	if err := t.SetDeliveryReceived(d.ID, step.Next, in.Receipt, now); err != nil {
		return err
	}
	// 대화를 증명한 쓰기는 그 대화가 보낸 것일 때 떠난 뒤 신호로도 센다(noteReportedWrite) - 바뀐 것이 있을 때만(위 Unchanged 갈래는 안 온다).
	if err := noteReportedWrite(t, in.Session, in.SessionCC, in.Reporter, now); err != nil {
		return err
	}
	if s.deliveryCloseGap != nil {
		if err := s.deliveryCloseGap(); err != nil {
			return err
		}
	}
	switch {
	case step.Close:
		skipped, err := s.closeAnsweredAsk(t, p, it, in.Session, store.CloseViaDelivery, now)
		if err != nil {
			return err
		}
		if skipped != "" { // 판정과 같은 Tx 라 선점은 그대로다 - 여기 닿으면 판정 재료와 닫기 재료가 어긋났다
			return fmt.Errorf("전달 줄 %s 의 묻기 카드 닫기가 판정과 달리 건너뛰었다: %s", d.ID, skipped)
		}
	case step.Held:
		out.CloseSkipped = "선점 중인 카드라 닫지 않았다 - 수령은 적었다"
	}
	return s.deliveryReread(t, d.ID, out)
}

// deliveryOfMine 은 보고하는 대화의 증명(proveConversation)을 세운 뒤 그 대화 몫 전달 줄을 이 Tx 에서 읽는다. 증명 실패는 403, 없는 줄 ·
// 남의 줄은 404 다(줄을 읽기 전에 증명부터 - 증명 없는 주체는 줄이 있는지 가늠하지 못한다). 열린 줄인데 그 카드가 건넬 카드가 아니면
// (store 의 Tx.DeliveryCardLive - 넣기 · 읽기 거름과 같은 술어, 폐기한 카드) 409 delivery_superseded 다(쓰기 0 - 폐기 닫기가 열린 줄을 덮기
// 전에 폐기된 카드의 남은 줄이다. store 의 delivery.go 머리 ★): 출력 시도를 세지 않고, 수령으로 폐기한 카드를 받음 · 닫힘으로 적지 않는다.
func (s *Service) deliveryOfMine(ctx context.Context, t *store.Tx, in DeliveryInput) (store.Delivery, error) {
	row, why, err := proveConversation(ctx, t.Reader(), store.AuthMachineOf(principalOf(ctx)), in.Session, in.SessionCC)
	if err != nil {
		return store.Delivery{}, err
	}
	if why != "" {
		return store.Delivery{}, &DeliveryRefusedError{Status: http.StatusForbidden, Code: CodeDeliveryForbidden,
			Reason:   fmt.Sprintf("전달 보고는 그 기기 토큰의 세션 행 · 그 행의 지금 대화(session · session_cc)로만 한다(%s)", why),
			Guidance: "받은 대화의 훅이 그 대화의 session · session_cc 로 보낸다 - 계정 기기 토큰(fd login)이 필요하다."}
	}
	d, found, err := t.DeliveryOf(in.ID)
	if err != nil {
		return store.Delivery{}, err
	}
	if !found || !judge.DeliveryMine(row, in.SessionCC, d.Machine, d.CC) {
		return store.Delivery{}, &DeliveryRefusedError{Status: http.StatusNotFound, Code: CodeDeliveryNotFound,
			Reason: "그런 전달 줄이 이 대화에 없다", Guidance: "notices 의 asks.deliveries 가 준 id 를 그 대화에서 그대로 보내라."}
	}
	if judge.DeliveryOpen(d.State) {
		live, err := t.DeliveryCardLive(d.ID)
		if err != nil {
			return store.Delivery{}, err
		}
		if !live {
			return store.Delivery{}, &DeliveryRefusedError{Status: http.StatusConflict, Code: CodeDeliverySuperseded,
				Reason:   "폐기한 카드의 전달 줄이다 - 버린 카드의 답은 건네지 않는다",
				Guidance: "이 줄의 출력을 멈춰라 - 지금 받을 몫은 notices 의 asks.deliveries 에 있다."}
		}
	}
	return d, nil
}

// deliveryReread 는 같은 Tx 에서 쓴 뒤의 줄을 다시 읽어 out 에 싣는다.
func (s *Service) deliveryReread(t *store.Tx, id string, out *DeliveryResult) error {
	d, found, err := t.DeliveryOf(id)
	if err != nil {
		return err
	}
	if !found {
		return fmt.Errorf("전달 줄 %s 가 같은 Tx 에서 사라졌다", clip(id, 64))
	}
	out.Delivery = d
	return nil
}
