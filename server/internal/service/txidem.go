package service

import (
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/kweiza/flightdeck/internal/store"
)

// 업무 트랜잭션이 멱등 정본인 쓰기(카드 고정 · 카드 부모 · 사람 동작 · 보드의 새 카드)의 공통 몫이다. 미들웨어는 이 라우트들의 응답을 아무것도 남기지 않고
// (api 의 KeepIdemResponse · idemRoute.txLedger), 서비스가 쓰기와 **같은 트랜잭션**에서 공통 멱등 표의 기록을 읽어 재생하거나 첫
// 응답 바이트를 남긴다. 재생은 그 라우트의 지금 인가 · 세션 관문을 지난 뒤에만 부른다 - 부르는 자리가 그 순서를 지킨다.

// TxIdem 은 그런 쓰기 한 건의 멱등 몫이다(api 가 미들웨어에서 받은 것을 넘긴다). Key 는 주체 범위 키 그대로(공통 멱등 표의 키), FP 는
// 요청 지문, ContentType 은 응답 꼴, TTL · Max 는 공통 표의 보존 규칙이다. Key 가 비면(서버 안 호출) 멱등 기록을 안 읽고 안 쓴다.
type TxIdem struct {
	Key, FP, ContentType string
	TTL                  time.Duration
	Max                  int
}

// TxOutcome 은 그런 쓰기의 반환이다. Status · Body · ContentType 은 응답 그대로(첫 처리는 200 과 Result 를 직렬화한 것, 재생은 첫 처리
// 때 같은 트랜잭션에 남긴 기록의 상태 · 바이트) - api 는 이것을 손대지 않고 낸다. Replayed 면 같은 키의 재시도를 첫 응답으로 접었다
// (그때 Result 는 첫 처리 당시의 것이다).
type TxOutcome[R any] struct {
	Result      R
	Status      int
	Body        []byte
	ContentType string
	Replayed    bool
}

// replayTxIdem 은 같은 키의 기록이 있으면 그 첫 응답을 out 에 채우고 참이다. 키는 같은데 요청(지문)이 다르면 conflict(409)다 - 키는
// 요청 하나에 하나다. 쓰기 트랜잭션 안에서 그 쓰기의 인가 · 세션 관문을 지난 뒤에만 부른다(재생도 지금 관문을 지난다). 조회 오류는
// 「없음」이 아니다 - 그대로 올려 쓰기 0 으로 끝낸다.
func replayTxIdem[R any](t *store.Tx, idem TxIdem, conflict error, out *TxOutcome[R]) (bool, error) {
	if idem.Key == "" {
		return false, nil
	}
	rec, found, err := t.IdemRecord(idem.Key)
	if err != nil || !found {
		return false, err
	}
	if rec.Fingerprint != idem.FP {
		return true, conflict
	}
	if err := json.Unmarshal(rec.Body, &out.Result); err != nil {
		return true, fmt.Errorf("멱등 기록을 못 읽었다: %w", err)
	}
	out.Status, out.Body, out.ContentType, out.Replayed = rec.Status, rec.Body, rec.ContentType, true
	return true, nil
}

// sealTxIdem 은 첫 처리의 결과 res 를 응답 바이트(상태 status - 고정 · 부모 · 사람 동작은 200, 보드의 새 카드는 201)로 out 에 채우고,
// 키가 있으면 그 바이트를 **같은 트랜잭션**의 멱등 기록으로 남긴다 - 쓰기가 커밋되면 이 기록도 커밋된다. 앞 replayTxIdem 이 잠금
// 아래에서 「없음」을 봤는데 키가 있으면 잠금 밖 기록이 끼었다(store.ErrIdemKeyTaken) - 덮지 않고 되감는다(retakeTxIdem 이 처음부터
// 다시 판정한다). 되감는 시도는 실패가 아니라 「승자의 결과를 낼 차례」라, 그 시도가 예약한 계측(LogEvent - 롤백 뒤에도 rolled_back
// 표지로 남는다)도 버린다(Tx.DiscardReserved) - 재생은 원장 변화 0 이다. attempt 는 시험 후크만 읽는다.
func sealTxIdem[R any](s *Service, t *store.Tx, idem TxIdem, attempt, status int, res R, out *TxOutcome[R]) error {
	body, err := json.Marshal(res)
	if err != nil {
		return fmt.Errorf("응답 직렬화 실패: %w", err)
	}
	out.Result, out.Body, out.Status, out.ContentType = res, body, status, idem.ContentType
	if idem.Key == "" {
		return nil
	}
	if s.beforeIdemPut != nil {
		s.beforeIdemPut(attempt)
	}
	err = t.PutIdemRecordOnce(idem.record(out.Status, out.Body), idem.TTL, idem.Max)
	if errors.Is(err, store.ErrIdemKeyTaken) {
		t.DiscardReserved()
	}
	return err
}

// retakeTxIdem 은 쓰기 트랜잭션 한 번(once)을 부르고, 첫 응답을 남기는 자리에서 같은 키의 기록을 만났으면(store.ErrIdemKeyTaken - 그
// 시도는 통째로 되감겼다) 같은 판정을 처음부터 **한 번 더** 지난다: 관문을 다시 지나 승자 기록을 읽고 같은 지문이면 재생, 다르면 409
// 다. 500 으로 끝내지 않는다 - 승자가 그 키의 결과다.
func retakeTxIdem[R any](once func(attempt int) (TxOutcome[R], error)) (TxOutcome[R], error) {
	out, err := once(0)
	if errors.Is(err, store.ErrIdemKeyTaken) {
		out, err = once(1)
	}
	if err != nil {
		return TxOutcome[R]{}, err
	}
	return out, nil
}

// record 는 이 멱등 몫의 기록 한 줄(상태 status · 응답 바이트 body)이다. 두 저장 길(sealTxIdem · sealCommitted)이 이 하나로 짓는다.
func (idem TxIdem) record(status int, body []byte) store.IdemRecord {
	return store.IdemRecord{Key: idem.Key, Fingerprint: idem.FP, Status: status, ContentType: idem.ContentType, Body: body}
}

// sealCommitted 는 미들웨어가 커밋 뒤에 응답을 남기는 쓰기(마무리 · 판단 · 발번 - api 의 JudgePersistIdempotency 가 Persist 로 고른
// 라우트)가 업무 트랜잭션 **안에서** 같은 키의 기록을 먼저 남기는 자리다. res 는 그 Tx 가 커밋 때 아는 응답(상태 status)이다. 키가
// 비면(서버 안 호출 · 미들웨어를 안 지난 호출) 아무것도 안 쓴다.
//
// ★ 왜 두 번 남기나: 미들웨어의 기록은 업무 커밋 **뒤의** 따로 커밋이라, 두 커밋 사이에 서버가 죽으면 업무(추가 전용 판단 · 되돌릴
// 수 없는 발번)는 남고 멱등 기록은 없다 - 재기동 뒤 같은 키의 재시도(아웃박스 재생)가 같은 판단을 하나 더 남기고 번호를 하나 더
// 태운다. 이 기록이 업무와 한 Tx 라 그 틈이 없다. 커밋 뒤 미들웨어는 지문이 같은 이 행을 다 지은 응답으로 갈아 끼운다
// (store.PutIdemRecord) - 이 행이 재생되는 것은 그 사이에 죽었을 때뿐이고, 그때 커밋 뒤에 재는 축은 Derived 가 「못 쟀다」로
// 말한다(sealedDerived).
//
// ★ 재생 판정은 이 자리가 아니라 미들웨어다(begin 이 영속 기록을 핸들러 앞에서 재생한다 - 지금 판과 같은 관문). 그래서 이미 있는
// 같은 지문의 기록(지금 판정이 재생하지 않는 옛 거절 - KeepIdemResponse)은 덮고, 다른 지문이면 덮지 않고 ErrIdemKeyTaken 으로
// 되감는다(store.Tx.PutIdemRecord) - 그 5xx 는 남지 않고, 같은 키의 재시도는 승자 기록으로 재생 · 충돌을 받는다.
func sealCommitted(t *store.Tx, idem TxIdem, status int, res any) error {
	if idem.Key == "" {
		return nil
	}
	body, err := json.Marshal(res)
	if err != nil {
		return fmt.Errorf("응답 직렬화 실패: %w", err)
	}
	return t.PutIdemRecord(idem.record(status, body), idem.TTL, idem.Max)
}

// sealedDetail 은 sealCommitted 의 기록이 못 잰 축의 사유다.
const sealedDetail = "이 응답은 업무 트랜잭션이 커밋 때 남긴 멱등 기록이다 - 커밋 직후 서버가 멈춰 커밋 뒤에 재는 이 축은 재지 못했다"

// sealedDerived 는 sealCommitted 로 남길 응답의 신선도다 - 커밋 뒤에 재는 축(axes)마다 「못 쟀다」를 싣는다. 빈 칸이 「0건 · 없음」으로
// 읽히지 않게.
func sealedDerived(now time.Time, axes ...string) Derived {
	d := &derive{}
	for _, a := range axes {
		d.note(a, sealedDetail)
	}
	return d.result(now)
}
