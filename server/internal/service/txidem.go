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
	err = t.PutIdemRecordOnce(store.IdemRecord{Key: idem.Key, Fingerprint: idem.FP, Status: out.Status,
		ContentType: idem.ContentType, Body: out.Body}, idem.TTL, idem.Max)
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
