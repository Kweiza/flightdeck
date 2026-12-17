-- 049 · 작업자 run 표시 (schema_version 48 → 49). 새 표 하나만 더한다 - 기존 표 · 칸 · 행은 그대로다.
--
-- ★ worker_run 은 조정 대화의 Agent 호출 하나(tool_use_id) × 카드 하나의 시작 · 끝이다. **표시 전용**이다 - 판정 재료(꼬리표 · 선점 ·
--   넘겨받기 · 물은 차례 · finish · 닫기)가 아니고, 업무 코드는 이 표를 읽지도 쓰지도 않는다.
--   ▸ 이 표를 쓰고 읽는 것은 표시 원장(store 의 Display - 업무와 다른 연결 풀)뿐이다. 업무 트랜잭션은 이 표에 문장을 내지 않으므로
--     FOREIGN KEY 가 없다(카드 · 기계 FK 가 있으면 카드 이동 · 지우기가 표시 쓰기의 행 잠금을 기다린다).
--   ▸ 행 번호(id)는 이 표의 IDENTITY 다 - 업무 event.id · 대화 순번과 다른 번호 공간이라 표시 사건이 업무 번호를 소비하지 않는다.
--   ▸ 기계 · 계정은 표시 인증이 다시 잰 기기 토큰 주체에서만 온다. 끝은 같은 기계의 그 tool_use_id 행에만 붙는다.
--   ▸ 열림은 ended_at IS NULL 이다. 오래된 행은 표시 원장이 지운다(끝난 지 · 시작한 지 14일).
-- ★ 행이 있으면 내림을 거절한다(store 의 downRefusal - 기본 규칙). 빈 표면 지우고 내린다.
--
-- ★ 이관 밖 새 표만 더한 증분이다(pg.NewTablesOnly). 판 범위의 위쪽(pg.ImportCeiling)이 이 판까지 오른다.
-- ★ 트랜잭션 안에서 소유 역할로 돈다. 문장 꼴은 pg.NewTablesOnly 가 받는 닫힌 목록 안이어야 한다(그 함수의 ★).

CREATE TABLE worker_run (
  id            bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  machine_id    text NOT NULL CHECK (machine_id <> ''),
  account_id    text NOT NULL CHECK (account_id <> ''),
  tool_use_id   text NOT NULL CHECK (tool_use_id ~ '^[A-Za-z0-9_-]{1,128}$'),
  project       text NOT NULL CHECK (project <> ''),
  item_id       text NOT NULL CHECK (item_id <> ''),
  cc_session_id text NOT NULL CHECK (cc_session_id <> ''),
  agent_id      text CHECK (agent_id IS NULL OR agent_id ~ '^[A-Za-z0-9_-]{1,128}$'),
  started_at    text NOT NULL CHECK (started_at ~ '^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}\.[0-9]{6}Z$'),
  ended_at      text CHECK (ended_at IS NULL OR ended_at ~ '^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}\.[0-9]{6}Z$'),
  UNIQUE (machine_id, tool_use_id, project, item_id)
);

-- 프로젝트의 run 읽기(보드), 기계의 열린 run 끝내기, 오래된 행 지우기가 탄다.
CREATE INDEX worker_run_by_project ON worker_run (project, item_id);
CREATE INDEX worker_run_open_by_call ON worker_run (machine_id, tool_use_id) WHERE ended_at IS NULL;
CREATE INDEX worker_run_by_start ON worker_run (started_at);

GRANT SELECT, INSERT, UPDATE, DELETE ON worker_run TO fd_app;
