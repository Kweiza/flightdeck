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
--   json_each 가 그 행에서 오류를 내 판올림 · 다른 칸 쓰기까지 세우지 않게 한다. JSON 이어도 **배열**이 아니면(객체 · 최상위 문자열)
--   원소가 없는 것으로 본다 - json_each 는 객체의 값 · 최상위 스칼라 자신도 한 줄로 내므로, 배열만 재는 Postgres 판정(fd_labels_have)과
--   어긋나지 않게 한다.
--   SQLite 의 UPDATE 트리거는 labels · assignee 를 SET 에 실은 문장에만 듣는다(다른 칸만 고치는 문장은 옛 위반 행도 그대로 지난다).
--
-- ★ 채움: 판올림 전에 이미 새 이름 status:human 을 단 열린 · 닫힌 행 가운데 담당자가 빈 것을 소유자 계정으로 채운다(새 훅이 옛 서버에
--   쓴 창). 소유자는 서버의 판정(store 의 ownerAccount)과 같은 규칙으로 찾는다: 'owner' 행이 있으면 그것, 없으면 커밋된 첫 부트스트랩
--   기록(event account.bootstrap, payload 의 tx = committed, id 순)의 account_id 가운데 계정 행이 있는 첫 것. 키는 그 이름의 **첫
--   값**만 보고 그것이 JSON 문자열일 때만 받는다(store 의 payloadTopString 과 같은 계약) - 중복 키면 뒤 값을 안 보고, 숫자 1 은 계정
--   id "1" 이 아니다. json_extract 대신 json_each 를 문서 순서(id)로 읽는다: 중복 키의 어느 값을 내는지 기대지 않는다. 고정 id 'owner' 만
--   보면 첫 관리자를 부트스트랩으로 만든 원장(020 이 'owner' 를 안 만든 원장)에서 담당자가 비고, 그 행은 엔진 간 이관 때 대상의
--   INSERT 트리거에 막힌다. 둘 다 없으면 채우지 않는다. 바꾼 행 수를 020 처럼 대조한다. 옛 이름 status:owner* 행은 여기서 안 바꾼다 - 그 이관은 전용
--   경로(`fd admin board-convention`)가 꼬리표 · 담당자의 전후값과 사유를 원장에 남기며 한다. dispatched_by 는 채우지 않는다(옛
--   출처는 event(item.label) 의 세션에 있다 - 020 의 created_session 과 같은 판단).
--
-- ★ 되돌리기: 칸 · 트리거를 더하기만 하고, 채움은 새 칸에만 쓴다. 인덱스만 더한 증분이 아니라 내리기(`fd migrate --to 21`)는
--   거절되고, 되돌리기는 올리기 전 사본으로 한다(`fd migrate --rollback`). 이관 판 범위도 이 판 하나로 좁아진다(pg.ImportFloor).

ALTER TABLE item ADD COLUMN assignee TEXT REFERENCES account(id);
ALTER TABLE item ADD COLUMN dispatched_by TEXT REFERENCES session(id);

CREATE TEMP TABLE assignee_fill_owner AS
SELECT COALESCE(
  (SELECT id FROM account WHERE id = 'owner'),
  (SELECT a.id FROM event e JOIN account a
     ON a.id = (SELECT CASE WHEN j.type = 'text' THEN j.value END
                FROM json_each(CASE WHEN json_valid(e.payload) AND json_type(e.payload) = 'object' THEN e.payload ELSE '{}' END) j
                WHERE j.key = 'account_id' ORDER BY j.id LIMIT 1)
   WHERE e.kind = 'account.bootstrap'
     AND (SELECT CASE WHEN j.type = 'text' THEN j.value END
          FROM json_each(CASE WHEN json_valid(e.payload) AND json_type(e.payload) = 'object' THEN e.payload ELSE '{}' END) j
          WHERE j.key = 'tx' ORDER BY j.id LIMIT 1) = 'committed'
   ORDER BY e.id LIMIT 1)) AS id;

CREATE TEMP TABLE assignee_fill_want AS
SELECT count(*) AS n FROM item
WHERE assignee IS NULL AND (SELECT id FROM assignee_fill_owner) IS NOT NULL
  AND EXISTS (SELECT 1 FROM json_each(CASE WHEN NOT json_valid(item.labels) THEN '[]' WHEN json_type(item.labels) = 'array' THEN item.labels ELSE '[]' END) WHERE value = 'status:human');

CREATE TEMP TABLE assignee_fill_count (
  tbl  TEXT PRIMARY KEY,
  want INTEGER NOT NULL,                  -- 채울 행 수(UPDATE 앞에 셌다)
  got  INTEGER NOT NULL,                  -- 바로 앞 UPDATE 가 바꾼 행 수
  CHECK (got = want)
);

UPDATE item SET assignee = (SELECT id FROM assignee_fill_owner)
WHERE assignee IS NULL AND (SELECT id FROM assignee_fill_owner) IS NOT NULL
  AND EXISTS (SELECT 1 FROM json_each(CASE WHEN NOT json_valid(item.labels) THEN '[]' WHEN json_type(item.labels) = 'array' THEN item.labels ELSE '[]' END) WHERE value = 'status:human');
INSERT INTO assignee_fill_count(tbl, want, got) VALUES ('item', (SELECT n FROM assignee_fill_want), changes());

DROP TABLE temp.assignee_fill_owner;
DROP TABLE temp.assignee_fill_want;
DROP TABLE temp.assignee_fill_count;

CREATE TRIGGER item_human_needs_assignee_insert BEFORE INSERT ON item
WHEN NEW.assignee IS NULL AND EXISTS (SELECT 1 FROM json_each(CASE WHEN NOT json_valid(NEW.labels) THEN '[]' WHEN json_type(NEW.labels) = 'array' THEN NEW.labels ELSE '[]' END) WHERE value = 'status:human')
BEGIN
  SELECT RAISE(ABORT, 'item_human_needs_assignee: 사람 차례(status:human)에는 담당자가 있어야 한다');
END;

CREATE TRIGGER item_human_needs_assignee_update BEFORE UPDATE OF labels, assignee ON item
WHEN NEW.assignee IS NULL AND EXISTS (SELECT 1 FROM json_each(CASE WHEN NOT json_valid(NEW.labels) THEN '[]' WHEN json_type(NEW.labels) = 'array' THEN NEW.labels ELSE '[]' END) WHERE value = 'status:human')
BEGIN
  SELECT RAISE(ABORT, 'item_human_needs_assignee: 사람 차례(status:human)에는 담당자가 있어야 한다');
END;
