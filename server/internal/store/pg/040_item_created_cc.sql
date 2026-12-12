-- 040 · 카드를 만든 대화 (schema_version 39 → 40). 기존 표에 NULL 칸만 더한다 - 채움이 없고 기존 행은 모두 NULL 이다.
--
-- ★ item.created_cc 는 카드를 만든 세션(created_session)이 그 카드를 만든 순간 그 세션 행의 cc 다(등록과 같은 Tx). 사람 차례 진입의
--   물은 대화 사다리(DESIGN 「받는 세션 사다리」 - 쓴 대화 → 앞 차례의 물은 대화 → 띄운 대화 → 만든 대화)의 마지막 칸이다 - 보드 옮기기
--   같은 세션 없는 쓰기가 들인 차례도 카드를 만든 조정 대화가 받는다. 그 사이 만든 세션 행이 /clear 로 rekey 돼도 지금 cc 로 바뀌지
--   않는다. NULL 은 이 판 앞에 만든 카드 · 세션 없이 만든 카드다(사다리가 그 칸을 건너뛴다 - 지금 cc 로 짓지 않는다).
--
-- ★ 기존 표에 NULL 칸만 더한 증분이다(pg.NewColumnsOnly - 닫힌 꼴). 쓸 때 정한 묶음이라 내림은 먼저 비우고 내린다(store 의
--   downVolatileColumns) - 39 는 그 칸을 읽지 않는다.
-- ★ 트랜잭션 안에서 소유 역할로 돈다. 문장 꼴은 pg.NewColumnsOnly 가 받는 닫힌 목록 안이어야 한다(그 함수의 ★).

ALTER TABLE item ADD COLUMN created_cc text;
