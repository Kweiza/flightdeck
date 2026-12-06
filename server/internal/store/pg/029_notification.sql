-- 029 · 알림 원장 (schema_version 28 → 29). 새 표 둘만 더한다 - 기존 표 · 칸 · 행은 그대로다.
--
-- ★ notification 은 사람 동작 하나가 낸 알림 하나다(쓰기 Tx 안에서 그 동작과 함께 커밋된다 - store 의 Tx.Notify 한 자리). 받는 계정은
--   쓸 때 고정하고(judge.NotifyRecipients - rule 이 고른 줄이다) notification_target 행으로 남는다. 받는 세션은 여기 없다: 어느 세션을
--   깨울지는 울릴 때마다 사다리가 고르고, 그 시도 행은 증분 031 의 notification_attempt 다.
--   ▸ id 는 identity 다. 사람이 `fd inbox ack <id>` 로 치는 번호라 되감기면 옛 화면의 번호가 새 알림을 친다 - 그래서 내림은 표가 비고
--     **번호를 한 번도 낸 적이 없을 때만** 선다(store 의 downRefusal 이 identity 시퀀스의 is_called 를 잰다).
--   ▸ kind 는 그 동작이다(comment · choose · done · move · add · ask · assign · children_closed). rule 은 받는 계정을 고른 줄이다.
--   ▸ actor 는 동작한 계정(전환 주체면 NULL), actor_session 은 세션이 낸 알림(마지막 자식을 닫은 finish)의 그 세션이다 - 울릴 때 그
--     세션만 빼려는 기록 칸이라 FK 가 없다(세션 행이 옮겨지거나 지워져도 알림은 남는다). judgment_id 는 그 동작이 남긴 노트다.
--   ▸ ring_by 는 누가 울리나다: 'outside' 는 원장이 울리지 않는다(옛 Python 보드가 자기 동작을 곧바로 운다), 'ledger' 는 원장이
--     계획하고 fd agent 가 울린다(증분 031 의 시도 원장). 값은 요청의 원장 발송 표지(서버 보드 쓰기 · 표지를 실은 REST 쓰기 = ledger,
--     그 밖 outside)로 쓸 때 정해 끝까지 안 바뀐다 - 판이 바뀌어도 한 알림을 두 쪽이 울리지 않는다. 이 증분만 오른 판(30)은 'outside'
--     만 썼다.
-- ★ notification_target 은 (알림, 받는 계정) 하나다. project · item_id 는 알림 행의 사본이다 - 열린 대상 부분 색인(카드 · 계정)으로
--   흔적의 자동 확인이 전역 쓰기 잠금 안에서 그 카드의 열린 대상만 짚는다. 쓰는 자리는 Tx.Notify 하나이고 fd move 는 두 표를 함께
--   옮긴다(store 의 itemKeyedTables).
--   ▸ 확인(acked_*)은 받는 계정이 처리 흔적을 남겼거나 손으로 친 것이고(ack_via), 처리됨(handled_*)은 다른 계정의 선점 · 누군가의
--     닫기로 더 울릴 까닭이 없어진 것이다(handled_via). 미확인은 둘 다 빈 것이다. 상태는 단조다(빈 칸만 채운다).
-- ★ 카드를 지우면 그 카드의 알림 · 대상도 지운다(ON DELETE CASCADE). 프로젝트를 지우면 store 의 projectRefTables 가 지운다.
--
-- ★ 이관 밖 새 표만 더한 증분이다(pg.NewTablesOnly). 그래서 판 범위의 위쪽(pg.ImportCeiling)이 이 판까지 오른다: SQLite 원본에
--   없는 표라 옮기지 않고, 대조는 판 29 대상에서 두 표가 있고 비었는지를 잰다.
-- ★ 트랜잭션 안에서 소유 역할로 돈다. 문장 꼴은 pg.NewTablesOnly 가 받는 닫힌 목록 안이어야 한다(그 함수의 ★).

CREATE TABLE notification (
  id            bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  project       text   NOT NULL,
  item_id       text   NOT NULL,
  kind          text   NOT NULL CHECK (kind IN ('comment', 'choose', 'done', 'move', 'add', 'ask', 'assign', 'children_closed')),
  rule          text   NOT NULL CHECK (rule IN ('claimer', 'creator', 'coordinators_sub', 'coordinators')),
  actor         text   REFERENCES account(id) DEFERRABLE INITIALLY IMMEDIATE,
  actor_session text,
  judgment_id   text   REFERENCES judgment(id) DEFERRABLE INITIALLY IMMEDIATE,
  ring_by       text   NOT NULL CHECK (ring_by IN ('outside', 'ledger')),
  created_at    text   NOT NULL,
  FOREIGN KEY (project, item_id) REFERENCES item(project, id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE
);

CREATE INDEX notification_by_item ON notification(project, item_id);

CREATE TABLE notification_target (
  notification_id bigint NOT NULL REFERENCES notification(id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE,
  account_id      text   NOT NULL REFERENCES account(id) DEFERRABLE INITIALLY IMMEDIATE,
  project         text   NOT NULL,
  item_id         text   NOT NULL,
  acked_at        text,
  ack_via         text   CHECK (ack_via IN ('judgment', 'revision', 'claim', 'release', 'close', 'manual')),
  acked_session   text,
  handled_at      text,
  handled_via     text   CHECK (handled_via IN ('claim', 'close')),
  handled_session text,
  PRIMARY KEY (notification_id, account_id),
  FOREIGN KEY (project, item_id) REFERENCES item(project, id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE,
  CONSTRAINT notification_target_ack_pair CHECK ((acked_at IS NULL) = (ack_via IS NULL)),
  CONSTRAINT notification_target_handled_pair CHECK ((handled_at IS NULL) = (handled_via IS NULL))
);

CREATE INDEX notification_target_open ON notification_target(project, item_id, account_id)
  WHERE acked_at IS NULL AND handled_at IS NULL;

CREATE INDEX notification_target_open_by_account ON notification_target(account_id, notification_id)
  WHERE acked_at IS NULL AND handled_at IS NULL;

CREATE INDEX notification_target_by_account ON notification_target(account_id, notification_id);

GRANT SELECT, INSERT, UPDATE, DELETE ON notification, notification_target TO fd_app;
