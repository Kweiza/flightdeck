package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
)

// 넘겨받기(pick --take)의 기록 - 성공 사건 claim.reclaim{via:take} 은 업무 Tx 안의 INSERT 다(커밋될 때만 있다). 사람 회수의 시도 예약
// (service 의 reserveReclaim - 롤백돼도 남는다)을 쓰지 않는다: 넘겨받기가 뒤 관문(물은 차례 · 열린 자식 · 닫힌 카드)에서 되감기면 성공
// 사건도 함께 사라져야 한다. 거절은 service 가 Tx 밖에서 item.claim.fail{take:true} 로만 센다.

// ClaimTakeVia 는 넘겨받기 사건의 via 값이다(사람 회수의 claim.reclaim 에는 via 칸이 없다).
const ClaimTakeVia = "take"

// ClaimTake 는 넘겨받기 사건 한 줄의 재료다. Holder 는 넘겨준 카드(이 Tx 안에서 확정한 점유자), Round 는 그 선점의 회차, Requester 는 넘겨받은
// 카드(사건의 세션), VisitH · VisitR 은 쥔 대화의 최신 방문 · 넘겨받은 창의 지금 방문 순번이다.
type ClaimTake struct {
	Project, Item     string
	Holder, Requester string
	Round             ClaimRound
	VisitH, VisitR    int64
	Who               auth.Principal
}

// LogClaimTake 는 넘겨받기 성공 사건(claim.reclaim{via:take})을 이 Tx 에 INSERT 한다 - 업무와 원자다(롤백이면 행이 없다). 선점 이력 접기
// (claimFold)가 이 사건을 「닫는다」로 세어 쥔 카드의 구간을 닫고, 뒤의 item.claim(커밋 뒤 흐르는 예약)이 넘겨받은 카드의 구간을 연다.
// 프로젝트를 늘 싣는다 - project 가 NULL 인 claim.reclaim 은 옛 행 갈래라 같은 id 의 다른 프로젝트 구간까지 닫는다.
func (t *Tx) LogClaimTake(c ClaimTake) error {
	payload := ActorPayload(c.Who, "", map[string]any{
		"item": c.Item, "holder": clip(c.Holder, 64), "holder_round": c.Round, "via": ClaimTakeVia,
		"visit_h": c.VisitH, "visit_r": c.VisitR, TxOutcomeKey: TxCommitted,
	})
	buf, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("넘겨받기 사건 직렬화 실패: %w", err)
	}
	if err := t.insertEvent(time.Now(), c.Project, c.Requester, "claim.reclaim", string(buf)); err != nil {
		return fmt.Errorf("넘겨받기 사건 기록 실패(업무도 남기지 않는다): %w", err)
	}
	return nil
}

// VisitStamps 는 방문 하나의 표시용 시각이다(판정 재료가 아니다 - 넘겨받기 판단 본문만 읽는다). 빈 글이면 그 일이 없었다.
type VisitStamps struct {
	LeftAt, SignalAt string
}

// VisitStamps 는 이 Tx 주체(다시 잰 기기 토큰)의 기계에서 순번 entered 방문의 떠남 · 마지막 떠난 뒤 신호 시각이다. 행이 없으면(같은 Tx 라
// 정상 길에는 없다) 오류다 - 판단 본문에 「없음」으로 거짓을 박지 않는다.
func (t *Tx) VisitStamps(entered int64) (VisitStamps, error) {
	oa, err := t.ownerAuth(time.Time{})
	if err != nil {
		return VisitStamps{}, err
	}
	var left, sig sql.NullString
	switch err := t.tx.QueryRowContext(t.ctx, `SELECT left_at, last_signal_at FROM conversation_visit WHERE machine_id = ? AND entered_seq = ?`,
		oa.Machine, entered).Scan(&left, &sig); {
	case errors.Is(err, sql.ErrNoRows):
		return VisitStamps{}, fmt.Errorf("방문 %d 의 시각을 못 읽었다(행 없음)", entered)
	case err != nil:
		return VisitStamps{}, fmt.Errorf("방문 시각 읽기 실패: %w", err)
	}
	return VisitStamps{LeftAt: left.String, SignalAt: sig.String}, nil
}
