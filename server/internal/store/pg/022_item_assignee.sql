-- 022 · 항목에 담당자 · 띄운 세션 칸을 싣고, 사람 차례에는 담당자가 있게 한다 (schema_version 21 → 22)
--
-- ★ SQLite 증분 022(store/migrations/022_item_assignee.sql)와 같은 뜻이고 같은 판 번호다. 칸의 뜻, 왜 CHECK 가 아니라 트리거인가,
--   무엇을 채우고 무엇을 안 채우는가, 왜 내리기가 거절되는가는 그 파일 머리말에 있다. Postgres 쪽 몫만 적는다:
--   - 소유 역할로 한 트랜잭션 안에서 돈다(engine.stepRole).
--   - FK 는 기준선처럼 DEFERRABLE INITIALLY IMMEDIATE 다.
--   - 판정 함수 fd_labels_have 는 JSON 배열의 **원소**로 잰다. 먼저 jsonb 로 읽고(이스케이프를 푼 원소 비교), jsonb 가 못 읽는
--     문서(\u0000 · 짝 없는 서로게이트 - 이관이 원문 그대로 옮긴 옛 행)는 원소마다 따로 푼다. 못 푸는 원소는 찾는 값일 수 없다
--     (찾는 값에는 NUL · 서로게이트가 없다). 글자 포함(strpos)으로 재지 않는다 - `x"status:human` 에 걸리고 `\u0068` 꼴을 놓친다.
--   - JSON 배열이 아닌 labels 는 원소가 없는 것으로 본다(거짓) - 판정 함수가 그 행에서 오류를 내 판올림 · 다른 칸 쓰기까지 세우지
--     않게(SQLite 증분의 json_valid 갈래와 같은 뜻).
--   - 거절은 SQLSTATE 23514(check_violation), 제약 이름 자리에 트리거 이름을 싣는다.
--   - 채움 대조는 020 처럼 GET DIAGNOSTICS 로 잰다. 소유자는 SQLite 증분과 같은 규칙(store 의 ownerAccount)으로 찾는다 - 'owner' 행,
--     없으면 커밋된 첫 부트스트랩 기록의 계정. JSON 이 아니거나 객체가 아닌 payload 는 건너뛴다(판올림을 세우지 않게). 키는 첫 값만,
--     문자열일 때만 받는다(SQLite 증분 · store 의 payloadTopString 과 같은 계약) - json 의 ->> 는 중복 키의 마지막 값을 내므로 json_each
--     를 문서 순서로 읽는다.

ALTER TABLE item ADD COLUMN assignee text REFERENCES account(id) DEFERRABLE INITIALLY IMMEDIATE;
ALTER TABLE item ADD COLUMN dispatched_by text REFERENCES session(id) DEFERRABLE INITIALLY IMMEDIATE;

CREATE FUNCTION fd_labels_have(labels text, want text) RETURNS boolean
LANGUAGE plpgsql IMMUTABLE STRICT AS $$
DECLARE
  e json;
BEGIN
  BEGIN
    RETURN labels::jsonb @> jsonb_build_array(want);
  EXCEPTION WHEN untranslatable_character OR invalid_text_representation THEN
    NULL; -- jsonb 가 못 읽는 문서다 - 아래에서 원소마다 푼다
  END;
  BEGIN
    FOR e IN SELECT json_array_elements(labels::json) LOOP
      BEGIN
        IF e #>> '{}' = want THEN
          RETURN true;
        END IF;
      EXCEPTION WHEN untranslatable_character OR invalid_text_representation THEN
        NULL; -- 못 푸는 원소는 찾는 값일 수 없다
      END;
    END LOOP;
  EXCEPTION WHEN invalid_text_representation OR invalid_parameter_value THEN
    RETURN false; -- JSON 배열이 아니다(손으로 고친 원장 · 결함 주입) - 원소가 없는 것으로 본다(SQLite 의 json_valid 갈래와 같은 뜻)
  END;
  RETURN false;
END
$$;

DO $$
DECLARE
  want     bigint;
  got      bigint;
  owner_id text;
  ev       record;
  doc      json;
  tx_v     json;
  acc_v    json;
BEGIN
  SELECT id INTO owner_id FROM account WHERE id = 'owner';
  IF owner_id IS NULL THEN
    FOR ev IN SELECT payload FROM event WHERE kind = 'account.bootstrap' ORDER BY id LOOP
      BEGIN
        doc := ev.payload::json;
        CONTINUE WHEN json_typeof(doc) <> 'object';
        -- 키마다 **첫 값**(문서 순서)만 본다 - json 의 ->> 는 중복 키의 마지막 값을 낸다(jsonb 는 마지막만 남긴다). store 의
        -- payloadTopString 과 같은 계약이다: 첫 값이 문자열일 때만 받는다.
        SELECT j.value INTO tx_v FROM json_each(doc) WITH ORDINALITY AS j(key, value, n) WHERE j.key = 'tx' ORDER BY j.n LIMIT 1;
        SELECT j.value INTO acc_v FROM json_each(doc) WITH ORDINALITY AS j(key, value, n) WHERE j.key = 'account_id' ORDER BY j.n LIMIT 1;
        IF json_typeof(tx_v) = 'string' AND tx_v #>> '{}' = 'committed' AND json_typeof(acc_v) = 'string' THEN
          SELECT id INTO owner_id FROM account WHERE id = acc_v #>> '{}';
          EXIT WHEN owner_id IS NOT NULL;
        END IF;
      EXCEPTION WHEN invalid_text_representation OR untranslatable_character THEN
        CONTINUE; -- JSON 이 아니거나 못 푸는 값(\u0000) - 커밋을 단정할 관측이 없다
      END;
    END LOOP;
  END IF;
  SELECT count(*) INTO want FROM item
  WHERE owner_id IS NOT NULL AND assignee IS NULL AND fd_labels_have(labels, 'status:human');
  UPDATE item SET assignee = owner_id
  WHERE owner_id IS NOT NULL AND assignee IS NULL AND fd_labels_have(labels, 'status:human');
  GET DIAGNOSTICS got = ROW_COUNT;
  IF got <> want THEN
    RAISE EXCEPTION '사람 차례 담당자 채움: item 행 %개 중 %개만 바뀌었다', want, got;
  END IF;
END
$$;

CREATE FUNCTION fd_item_human_needs_assignee() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
  RAISE EXCEPTION USING
    ERRCODE    = 'check_violation',
    MESSAGE    = format('사람 차례(status:human)에는 담당자가 있어야 한다(항목 %s/%s)', NEW.project, NEW.id),
    TABLE      = TG_TABLE_NAME,
    CONSTRAINT = TG_NAME;
END
$$;

CREATE TRIGGER item_human_needs_assignee_insert BEFORE INSERT ON item
  FOR EACH ROW WHEN (NEW.assignee IS NULL AND fd_labels_have(NEW.labels, 'status:human'))
  EXECUTE FUNCTION fd_item_human_needs_assignee();

CREATE TRIGGER item_human_needs_assignee_update BEFORE UPDATE OF labels, assignee ON item
  FOR EACH ROW WHEN (NEW.assignee IS NULL AND fd_labels_have(NEW.labels, 'status:human'))
  EXECUTE FUNCTION fd_item_human_needs_assignee();
