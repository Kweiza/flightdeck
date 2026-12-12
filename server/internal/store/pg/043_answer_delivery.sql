-- 043 · 보드 답의 전달 상태 (schema_version 42 → 43). 새 표 하나만 더한다 - 기존 표 · 칸 · 행은 그대로다.
--
-- ★ answer_delivery 는 보드(세션 없는 사람 동작)가 고른 답 하나를 그 차례의 물은 대화(기계, cc) 하나에 건네는 일의 상태다. 계정 알림
--   (notification_target 의 acked_at)과 따로 센다: 알림 확인은 계정 단위라 같은 계정의 손 확인 · 다른 기기의 처리로도 빠지지만, 전달은
--   받을 대화가 그 답을 실제로 받았는지(수령 표지가 그 대화 기록에 보임 · 그 대화가 카드에 동작함)만 센다. 알림 확인은 이 표를 안 건드린다.
--   ▸ 쓰는 자리: 고르기 기록과 같은 Tx(store 의 EnqueueAnswerDelivery - 물은 대화가 있고 쓴 대화가 그 대화가 아닐 때만 한 줄), 넘기기와
--     같은 Tx(HandAsker - 열린 줄을 superseded 로 두고 새 받을 대화에 pending 한 줄), 받을 대화의 출력 시도 · 수령 보고(같은 Tx 에서 묻기
--     카드 닫기까지).
--   ▸ state: pending(아직 출력 안 함) → emitted(출력 시도 emit_count 번, 마지막 last_emit_at) → received(수령) · closed(수령 + 묻기 카드
--     닫힘) / superseded(받을 대화가 바뀌었거나 같은 카드의 새 답이 덮음). receipt 는 수령 근거(transcript · action)이고 수령 뒤에만 있다.
--   ▸ id 는 무작위 16진 12자다(identity 가 아니다): 받을 대화의 기록에 남는 수령 표지(#d<id>)와 기기의 로컬 출력 기록이 이 값을 열쇠로 쓴다
--     - 내렸다 다시 올린 원장이 같은 번호를 다시 내면 옛 표지가 새 줄을 친다.
--   ▸ 카드 좌표(project, item_id)는 카드 이동과 함께 옮긴다(store 의 itemKeyedTables). 카드 · 기계가 지워지면 함께 지워진다.
-- ★ 생존 표다 - 내림은 행이 있어도 비우고 내린다(store 의 downVolatileTables). 42 는 이 표를 모르고, 답은 계정 알림으로 그대로 닿는다.
--   다시 올리면 그 전의 답은 전달 줄 없이(계정 알림만) 남는다.
--
-- ★ 이관 밖 새 표만 더한 증분이다(pg.NewTablesOnly). 판 범위의 위쪽(pg.ImportCeiling)이 이 판까지 오른다.
-- ★ 트랜잭션 안에서 소유 역할로 돈다. 문장 꼴은 pg.NewTablesOnly 가 받는 닫힌 목록 안이어야 한다(그 함수의 ★).

CREATE TABLE answer_delivery (
  id            text   NOT NULL PRIMARY KEY CHECK (id ~ '^[0-9a-f]{12}$'),
  project       text   NOT NULL,
  item_id       text   NOT NULL,
  turn          bigint NOT NULL CHECK (turn > 0),
  act_event_id  bigint NOT NULL CHECK (act_event_id > 0),
  judgment_id   text   NOT NULL,
  choice        text   NOT NULL,
  machine_id    text   NOT NULL REFERENCES machine(id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE,
  cc_session_id text   NOT NULL CHECK (cc_session_id <> ''),
  state         text   NOT NULL CHECK (state IN ('pending', 'emitted', 'received', 'closed', 'superseded')),
  emit_count    bigint NOT NULL CHECK (emit_count >= 0),
  last_emit_at  text   CHECK (last_emit_at IS NULL OR last_emit_at ~ '^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}\.[0-9]{6}Z$'),
  receipt       text   CHECK (receipt IN ('transcript', 'action')),
  created_at    text   NOT NULL CHECK (created_at ~ '^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}\.[0-9]{6}Z$'),
  settled_at    text   CHECK (settled_at IS NULL OR settled_at ~ '^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}\.[0-9]{6}Z$'),
  FOREIGN KEY (project, item_id) REFERENCES item(project, id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE,
  CONSTRAINT answer_delivery_receipt CHECK ((receipt IS NULL) = (state IN ('pending', 'emitted', 'superseded'))),
  CONSTRAINT answer_delivery_settled CHECK ((settled_at IS NULL) = (state IN ('pending', 'emitted'))),
  CONSTRAINT answer_delivery_emit CHECK ((last_emit_at IS NULL) = (emit_count = 0))
);

CREATE INDEX answer_delivery_open ON answer_delivery(machine_id, cc_session_id, created_at) WHERE state IN ('pending', 'emitted');

CREATE INDEX answer_delivery_by_item ON answer_delivery(project, item_id) WHERE state IN ('pending', 'emitted');

GRANT SELECT, INSERT, UPDATE, DELETE ON answer_delivery TO fd_app;
