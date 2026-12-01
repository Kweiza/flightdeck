-- 022 · 항목에 담당자 · 띄운 세션 칸을 싣고, 사람 차례에는 담당자가 있게 한다 (schema_version 21 → 22)
--
-- ★ 무엇: item.assignee(담당자 계정) · item.dispatched_by(status:running 을 단 세션) 두 칸과, V3(사람 차례 status:human 에는 담당자가
--   있다)의 마지막 방어 트리거 둘(INSERT · UPDATE). Postgres 증분 022(store/pg/022_item_assignee.sql)와 같은 뜻 · 같은 판 번호다.
--
-- ★ 칸은 NULL 을 받는다. 담당자는 사람 차례 밖에서는 없어도 되고, 띄운 세션은 세션 없는 쓰기에서 모른다.
--
-- ★ V3 는 CHECK 가 아니라 트리거다. CHECK 는 판올림 때 옛 행 전부를 재서, 담당자를 정할 계정이 없는 원장에 사람 차례 행이 하나라도
--   있으면 판올림 자체가 서고 서버가 안 뜬다. 트리거는 새 쓰기만 잰다. 판정은 JSON 배열의 **원소**로 한다(json_each) - 글자 포함으로
--   재면 `x"status:human` 같은 다른 꼬리표에 걸리고 `\u0068` 꼴 이스케이프를 놓친다. 앱의 쓰기는 서버가 같은 Tx 안에서 담당자를 먼저
--   채우므로(service 의 planLabelWrite) 이 트리거에 닿지 않는다 - 닿으면 앱 밖 쓰기이거나 서버 결함이다.
--   JSON 이 아닌 labels(손으로 고친 원장 · 결함 주입)는 원소가 없는 것으로 본다 - 앱이 그 행을 꼬리표로 못 읽는 것과 같은 뜻이고,
--   json_each 가 그 행에서 오류를 내 판올림 · 다른 칸 쓰기까지 세우지 않게 한다.
--   SQLite 의 UPDATE 트리거는 labels · assignee 를 SET 에 실은 문장에만 듣는다(다른 칸만 고치는 문장은 옛 위반 행도 그대로 지난다).
--
-- ★ 채움: 판올림 전에 이미 새 이름 status:human 을 단 열린 · 닫힌 행 가운데 담당자가 빈 것을 소유자 계정('owner' 행이 있을 때만)으로
--   채운다(새 훅이 옛 서버에 쓴 창). 바꾼 행 수를 020 처럼 대조한다. 옛 이름 status:owner* 행은 여기서 안 바꾼다 - 그 이관은 전용
--   경로(`fd admin board-convention`)가 꼬리표 · 담당자의 전후값과 사유를 원장에 남기며 한다. dispatched_by 는 채우지 않는다(옛
--   출처는 event(item.label) 의 세션에 있다 - 020 의 created_session 과 같은 판단).
--
-- ★ 되돌리기: 칸 · 트리거를 더하기만 하고, 채움은 새 칸에만 쓴다. 인덱스만 더한 증분이 아니라 내리기(`fd migrate --to 21`)는
--   거절되고, 되돌리기는 올리기 전 사본으로 한다(`fd migrate --rollback`). 이관 판 범위도 이 판 하나로 좁아진다(pg.ImportFloor).

ALTER TABLE item ADD COLUMN assignee TEXT REFERENCES account(id);
ALTER TABLE item ADD COLUMN dispatched_by TEXT REFERENCES session(id);

CREATE TEMP TABLE assignee_fill_want AS
SELECT count(*) AS n FROM item
WHERE assignee IS NULL AND EXISTS (SELECT 1 FROM account WHERE id = 'owner')
  AND EXISTS (SELECT 1 FROM json_each(CASE WHEN json_valid(item.labels) THEN item.labels ELSE '[]' END) WHERE value = 'status:human');

CREATE TEMP TABLE assignee_fill_count (
  tbl  TEXT PRIMARY KEY,
  want INTEGER NOT NULL,                  -- 채울 행 수(UPDATE 앞에 셌다)
  got  INTEGER NOT NULL,                  -- 바로 앞 UPDATE 가 바꾼 행 수
  CHECK (got = want)
);

UPDATE item SET assignee = 'owner'
WHERE assignee IS NULL AND EXISTS (SELECT 1 FROM account WHERE id = 'owner')
  AND EXISTS (SELECT 1 FROM json_each(CASE WHEN json_valid(item.labels) THEN item.labels ELSE '[]' END) WHERE value = 'status:human');
INSERT INTO assignee_fill_count(tbl, want, got) VALUES ('item', (SELECT n FROM assignee_fill_want), changes());

DROP TABLE temp.assignee_fill_want;
DROP TABLE temp.assignee_fill_count;

CREATE TRIGGER item_human_needs_assignee_insert BEFORE INSERT ON item
WHEN NEW.assignee IS NULL AND EXISTS (SELECT 1 FROM json_each(CASE WHEN json_valid(NEW.labels) THEN NEW.labels ELSE '[]' END) WHERE value = 'status:human')
BEGIN
  SELECT RAISE(ABORT, 'item_human_needs_assignee: 사람 차례(status:human)에는 담당자가 있어야 한다');
END;

CREATE TRIGGER item_human_needs_assignee_update BEFORE UPDATE OF labels, assignee ON item
WHEN NEW.assignee IS NULL AND EXISTS (SELECT 1 FROM json_each(CASE WHEN json_valid(NEW.labels) THEN NEW.labels ELSE '[]' END) WHERE value = 'status:human')
BEGIN
  SELECT RAISE(ABORT, 'item_human_needs_assignee: 사람 차례(status:human)에는 담당자가 있어야 한다');
END;
