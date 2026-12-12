-- 041 · 대화의 띄움 관측 (schema_version 40 → 41). 새 표 하나만 더한다 - 기존 표 · 칸 · 행은 그대로다.
--
-- ★ conversation_launch 는 대화 하나(기계, cc)의 마지막 띄움 관측이다: 그 대화를 띄운 세션 열기(store 의 MarkLaunched)와 같은 Tx 에서 그 순간
--   세션 행의 (machine_id, cc_session_id) 를 열쇠로 하네스 · attended · 시각을 **함께** 적는다(같은 열쇠의 다음 띄움이 덮는다 - 순서는 전역
--   쓰기 잠금 아래의 커밋 순서다). 물은 대화 사다리의 자격(store 의 turnSession - 조정 판정 judge.LaunchedCoordinator)이 이 행 하나만 읽는다.
--   ▸ 세션 행의 띄움 칸(증분 030)은 행마다 마지막 하나라 /clear 의 rekey 뒤 어느 대화의 관측인지 잃고, 하네스는 그 행의 **지금** 값이다.
--     그래서 관측을 그 순간의 대화 열쇠와 그 순간의 하네스로 따로 고정한다 - 어느 세션 행이 남겼는지 · 그 행이 지금 어느 cc 인지와 무관하다.
--   ▸ 행이 없으면 그 대화의 관측이 없다 - 자격은 부적격(모름)이다. 이 판 앞의 띄움 칸으로 짓지 않는다(어느 cc 의 관측인지 증명할 수 없다).
--   ▸ 세션 done · rekey · 세션 지우기는 이 행을 안 건드린다. 기계가 지워질 때만 함께 지워진다(ON DELETE CASCADE).
-- ★ 생존 표다 - 내림은 행이 있어도 비우고 내린다(store 의 downVolatileTables). 그래서 41 → 40(→ 39) → 41 왕복 동안 옛 판이 칸에만 남긴
--   띄움(39 의 거짓 관측 등)이 다시 올린 뒤 낡은 관측에 가려지지 않는다 - 왕복 뒤에는 모든 대화가 다음 SessionStart 까지 관측 없음이다.
--
-- ★ 이관 밖 새 표만 더한 증분이다(pg.NewTablesOnly). 판 범위의 위쪽(pg.ImportCeiling)이 이 판까지 오른다.
-- ★ 트랜잭션 안에서 소유 역할로 돈다. 문장 꼴은 pg.NewTablesOnly 가 받는 닫힌 목록 안이어야 한다(그 함수의 ★).

CREATE TABLE conversation_launch (
  machine_id    text NOT NULL REFERENCES machine(id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE,
  cc_session_id text NOT NULL CHECK (cc_session_id <> ''),
  harness       text NOT NULL,
  attended      boolean NOT NULL,
  launched_at   text NOT NULL CHECK (launched_at ~ '^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}\.[0-9]{6}Z$'),
  PRIMARY KEY (machine_id, cc_session_id)
);

GRANT SELECT, INSERT, UPDATE, DELETE ON conversation_launch TO fd_app;
