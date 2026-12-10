-- 037 · 세션을 대화(기계, cc)로 찾는다 (schema_version 36 → 37). 인덱스 하나만 더한다 - 표 · 칸 · 행은 그대로다.
--
-- ★ 전역 쓰기 잠금 안에서 대화 열쇠로 세션 행을 찾는 질의가 이것을 탄다: 사람 차례 진입의 띄움 관측 읽기(store 의 turnSession - 같은 술어
--   + launched_at)와 수신함의 대화 확인. 기존 UNIQUE(machine_id, worktree, cc_session_id)는 가운데 칸이 끼어 cc 로 좁히지 못한다(PG 17
--   에는 skip scan 이 없다 - 한 기계의 세션 행 전부를 훑는다).
-- ★ 036(새 표)과 따로 둔다 - 증분 하나는 한 갈래(인덱스만 · 새 표만 · NULL 칸만)여야 내림이 그 갈래의 규칙으로 고른다(pg.AdditionOf).
-- ★ 트랜잭션 안에서 소유 역할로 돈다. 문장 꼴은 pg.IndexOnly 가 받는 꼴(`CREATE INDEX <이름> ON …`)이어야 한다.

CREATE INDEX session_by_conversation ON session(machine_id, cc_session_id);
