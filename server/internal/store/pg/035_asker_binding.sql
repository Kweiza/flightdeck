-- 035 · 물은 대화의 묶음 (schema_version 34 → 35). 기존 표에 NULL 칸만 더한다 - 채움이 없고 기존 행은 모두 NULL 이다.
--
-- ★ 사람 차례 카드의 초인종은 그 차례를 물은 대화(기계, cc)에만 간다(DESIGN 「받는 세션 사다리」의 물은 세션). 그 대화를 「지금」 값으로
--   다시 짓지 않게, 쓸 때 정한 값을 남기는 칸 셋이다:
--   ▸ item.dispatched_cc 는 띄운 세션(dispatched_by)이 카드를 띄운 순간 그 세션 행의 cc 다(status:running 을 단 쓰기와 같은 Tx).
--     무인 작업자가 물으면 물은 세션은 이 대화다 - 그 사이 부모가 /clear 로 rekey 됐어도 지금 cc 로 바뀌지 않는다. NULL 은 이 판 앞의
--     띄움이다(지금 cc 로 짓는다).
--   ▸ notification.turn 은 알림이 난 순간 카드가 열린 물은 차례였으면 그 차례의 처음 진입 기록 id(이동을 건너도 같다), 아니면 0 이다.
--     원장 초인종 계획은 이 값이 지금 차례와 같을 때만 그 차례의 물은 세션으로 울리고, 다르면(다시 물음 · 진행 중 · 닫힘) 그 알림의
--     초인종을 멈춘다. NULL 은 이 판 앞의 알림이다(지금 카드로 짓는다).
--   ▸ notification_attempt.cc_session_id 는 물은 세션 제한 차례의 시도가 고른 대화의 cc 다. 기기는 이 cc 로 받는 곳을 찾고, 그 세션
--     행이 그 사이 rekey 돼 지금 등록의 cc 가 다르면 보내지 않는다(cc_mismatch). NULL 은 제한 없는 사다리의 시도 · 이 판 앞의 시도다
--     (지금 세션 행의 cc).
--
-- ★ 기존 표에 NULL 칸만 더한 증분이다(pg.NewColumnsOnly - 닫힌 꼴). 셋 다 쓸 때 정한 묶음이라 내림은 먼저 비우고 내린다(store 의
--   downVolatileColumns) - 비우면 이 판 앞의 동작(지금 값으로 짓기)으로 돌아간다.
-- ★ 트랜잭션 안에서 소유 역할로 돈다. 문장 꼴은 pg.NewColumnsOnly 가 받는 닫힌 목록 안이어야 한다(그 함수의 ★).

ALTER TABLE item ADD COLUMN dispatched_cc text;

ALTER TABLE notification ADD COLUMN turn bigint
  CONSTRAINT notification_turn_shape CHECK (turn IS NULL OR turn >= 0);

ALTER TABLE notification_attempt ADD COLUMN cc_session_id text;
