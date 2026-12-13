package judge

// 보드 답의 전달 - 보드(세션 없는 사람 동작)가 고른 답 하나를 그 차례의 물은 대화(기계, cc)에 건네는 일의 판정이다. 재료(전달 줄 · 카드 ·
// 대화 증명)는 store · service 가 같은 쓰기 Tx 에서 읽고, 판정은 이 파일의 순수 함수가 한다.
//
// ★ 계정 알림 확인과 따로 센다: 알림 확인(notification_target 의 ack)은 계정 단위라 받을 대화가 그 답을 한 번도 안 받았어도 빠진다. 전달은
//   받을 대화의 수령(그 대화 기록에 수령 표지가 보임 · 그 대화가 카드에 동작함)만 센다 - 알림 확인은 전달 상태를 바꾸지 않는다.

// 전달 줄의 상태(answer_delivery.state)다.
const (
	DeliveryPending    = "pending"    // 아직 출력 안 함
	DeliveryEmitted    = "emitted"    // 받을 대화의 훅이 출력을 시도했다(수령은 모름)
	DeliveryReceived   = "received"   // 받을 대화가 받았다
	DeliveryClosed     = "closed"     // 받았고 묻기 카드가 닫혔다(받기와 같은 Tx)
	DeliverySuperseded = "superseded" // 받을 대화가 바뀌었거나(넘기기) 같은 카드의 새 답 · 새 차례(다시 묻기 · 정정)가 덮었거나 카드를 폐기했다
)

// 수령 근거(answer_delivery.receipt)다.
const (
	ReceiptTranscript = "transcript" // 받을 대화의 기록에서 수령 표지(#d<id>)를 찾았다
	ReceiptAction     = "action"     // 받을 대화가 그 카드에 동작했다(pick · show · note · finish)
)

// ★ action 근거는 서버가 원장의 동작 사건으로 맞대지 않는다(결정): show 는 조회라 원장에 사건을 안 남기고(조회는 원장을 안 쓴다), pick ·
//   note · finish 의 사건은 세션 id 만 싣고 그 순간의 cc 를 안 실으며(rekey 뒤 어느 대화의 동작인지 못 가린다) 일부는 커밋 뒤 예약 쓰기라
//   빠질 수 있다 - 맞댈 증거가 원장에 없다. 수령 보고는 받을 대화 자신만 할 수 있으므로(DeliveryMine) 거짓 action 은 그 대화가 제 몫의
//   답을 스스로 놓치는 것뿐 남의 대화 · 카드를 바꾸지 못한다. 지금 훅은 transcript 만 보낸다.

// DeliveryBadgeEmits 는 수령 없이 출력 시도가 이만큼 쌓이면 보드 카드에 「전달 미확인」 표지를 다는 문턱이다.
const DeliveryBadgeEmits = 3

// DeliveryOpen 은 전달 줄이 아직 끝나지 않았나(출력 · 수령을 기다림)다. 순수 함수다.
func DeliveryOpen(state string) bool { return state == DeliveryPending || state == DeliveryEmitted }

// DeliveryUnconfirmed 는 「전달 미확인」 표지를 달 줄인가다: 아직 열려 있고 출력 시도가 문턱(DeliveryBadgeEmits) 이상이다. 순수 함수다.
func DeliveryUnconfirmed(state string, emits int64) bool {
	return DeliveryOpen(state) && emits >= DeliveryBadgeEmits
}

// ReceiptOK 는 수령 근거의 꼴인가다. 순수 함수다.
func ReceiptOK(r string) bool { return r == ReceiptTranscript || r == ReceiptAction }

// DeliveryTarget 은 고르기 하나의 받을 대화다: 그 차례의 물은 대화(asked - 고르기를 쓴 뒤 같은 Tx 에서 읽은 마지막 물은 차례)가 있고, 답을
// 쓴 대화(writerMachine · writerCC - 보드면 빈 글)가 그 대화가 아닐 때만 그 대화다. 그 밖은 nil(전달 줄 없음)이다. 순수 함수다.
//   - 물은 대화 없음(받을 세션 없음 · 제한 없는 차례): 건넬 대화가 없다 - 계정 알림 · 대기열이 맡는다.
//   - 물은 대화 자신의 채팅 답(대기열을 같은 Tx 에서 맡은 답 포함): 그 대화가 이미 답을 안다.
func DeliveryTarget(asked AskedLimit, writerMachine, writerCC string) *CardSession {
	a := asked.Asker
	if !asked.Only || a == nil || a.Machine == "" || a.CC == "" {
		return nil
	}
	if writerMachine != "" && a.Machine == writerMachine && a.CC == writerCC {
		return nil
	}
	return &CardSession{ID: a.ID, Machine: a.Machine, CC: a.CC}
}

// DeliveryMine 은 증명이 선 대화(row - 그 기기 토큰의 세션 행, cc - 그 행의 지금 cc)가 전달 줄의 받을 대화(machine, cc)인가다. 순수 함수다.
// 출력 시도 · 수령은 받을 대화만 쓴다 - 같은 기계의 다른 대화도, /clear 뒤의 새 대화도 아니다.
func DeliveryMine(row CardSession, cc, machine, targetCC string) bool {
	return row.Machine != "" && cc != "" && row.Machine == machine && cc == targetCC
}

// DeliveryStep 은 전달 줄 하나에 대한 보고(출력 시도 · 수령)의 결과다.
//   - Next: 쓸 상태(Unchanged 면 지금 상태 그대로).
//   - Unchanged: 쓰지 않는다(이미 받음 · 닫힘 - 같은 보고의 되풀이, 또는 덮인 줄의 출력 시도).
//   - Close: 수령과 같은 Tx 에서 카드를 닫는다.
//   - Superseded: 덮인 줄 · 지난 차례의 줄에 수령이 왔다(409 - 쓰기 0).
//   - Held: 묻기 카드인데 남이 쥐어 닫지 않는다(수령은 적는다 - 응답이 까닭을 싣는다).
type DeliveryStep struct {
	Next       string
	Unchanged  bool
	Close      bool
	Superseded bool
	Held       bool
}

// DeliveryEmitStep 은 출력 시도 보고의 결과다(지금 상태 state). 순수 함수다. 열린 줄은 emitted(시도 수를 하나 올린다), 끝난 줄(받음 · 닫힘 ·
// 덮임)은 쓰기 0 - 클라이언트는 응답의 상태를 보고 그 줄의 출력을 멈춘다.
func DeliveryEmitStep(state string) DeliveryStep {
	if DeliveryOpen(state) {
		return DeliveryStep{Next: DeliveryEmitted}
	}
	return DeliveryStep{Next: state, Unchanged: true}
}

// DeliveryReceiveStep 은 수령 보고의 결과다: 지금 상태 state, 줄의 차례가 카드의 지금(마지막) 물은 차례인가(current - 같은 Tx 에서 읽은
// 처음 진입 id 와 줄의 turn 이 같음), 카드가 묻기 카드인가(asks - 훅이 연 채팅 · 도구 물음, 받으면 닫는 카드), 카드가 이미 닫혔나(closed),
// 남이 쥐었나(held). 순수 함수다.
//   - 이미 받음 · 닫힘: 쓰기 0(같은 수령의 되풀이 - 멱등).
//   - 덮임: Superseded(쓰기 0 - 받을 대화가 바뀐 뒤의 늦은 수령은 이 줄을 살리지 않는다).
//   - 열렸어도 지난 차례의 줄: Superseded(쓰기 0 · 닫기 0 - 다시 묻기 · 정정이 연 새 차례의 카드를 옛 답의 수령으로 닫지 않는다).
//   - 묻기 카드: 열려 있고 안 쥐었으면 닫기와 함께 closed, 이미 닫혔으면 closed(닫기 없이), 남이 쥐었으면 received(닫지 않는다 - 수령은 적는다).
//   - 그 밖(작업 카드): received(닫지 않는다 - 그 대화가 pick 해 처리한다).
func DeliveryReceiveStep(state string, current, asks, closed, held bool) DeliveryStep {
	switch {
	case state == DeliveryReceived || state == DeliveryClosed:
		return DeliveryStep{Next: state, Unchanged: true}
	case state == DeliverySuperseded || !DeliveryOpen(state) || !current:
		return DeliveryStep{Next: state, Unchanged: true, Superseded: true}
	case asks && closed:
		return DeliveryStep{Next: DeliveryClosed}
	case asks && !held:
		return DeliveryStep{Next: DeliveryClosed, Close: true}
	case asks:
		return DeliveryStep{Next: DeliveryReceived, Held: true}
	}
	return DeliveryStep{Next: DeliveryReceived}
}
