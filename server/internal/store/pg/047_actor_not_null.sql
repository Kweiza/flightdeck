-- 047 · 계정 단계로 좁힌 원장에서 전환 단계 쓰기의 빈 행위자 칸을 소유자에게 귀속하고 NOT NULL 로 잠근다 (schema_version 46 → 47)
--
-- ★ 무엇이 비어 있나. 증분 020 이 옛 행을 소유자에게 귀속한 뒤에도 전환 단계(빈 FD_AUTH · FD_AUTH=transition)의 계정이 없는 주체(공용
--   토큰 FD_TOKEN · 무인증)는 행위자 칸을 비운 채 쓴다(store 의 Tx.author - 계정이 없으면 NULL). 그 행은 020 이 지난 뒤 생겨 귀속할 길이
--   없었다. 칸은 store 의 actorColumns 여섯이다: machine.account_id · session.account_id · item.created_by · judgment.author ·
--   judgment.via · item_revision.author.
-- ★ 언제 잠그나. 원장의 마지막 인증 단계 표지(event 의 server.auth_mode, id 가 가장 큰 행 - store 의 LastAuthMode)가 「올렸다」일 때만이다:
--   표지가 있고 그 mode 가 transition 이 아니다(accounts, 또는 읽지 못한 값 - auth.JudgeLedgerMode 처럼 모르는 것을 transition 으로 접지
--   않는다). 표지가 없거나 transition 이면 아무것도 안 바꾼다 - 그 원장은 지금도 공용 토큰이 계정 없이 쓰므로 NOT NULL 이면 그 쓰기가 다
--   선다. mode 는 payload 최상위 객체의 **첫** mode 값이 문자열일 때만 받는다(store 의 payloadTopString 과 같은 계약, 022 의 json_each 와
--   같은 읽기). 서버는 표지를 다듬어(TrimSpace) 적으므로 앞뒤 ASCII 공백만 벗긴다.
-- ★ 누구에게 귀속하나. 소유자 - 022 와 같은 규칙(store 의 ownerAccount): 'owner' 행, 없으면 커밋된 첫 부트스트랩 기록의 계정. 고정 id 로
--   찾지 않는다 - 빈 원장에서 부트스트랩으로 시작한 서버의 첫 관리자도 소유자다. 빈 행위자 칸이 있는데 소유자를 확정할 기록이 없으면
--   아무것도 안 바꾼다(귀속도 잠금도) - 일부만 잠그거나 판올림을 세우지 않는다. 빈 칸이 0 이면 소유자 없이도 잠근다.
-- ★ 귀속 규칙은 020 과 같다: 기기는 이름이 비었으면 hostname 을 이름으로, 판단의 via 가 비었으면 세션 · `[fdboard]` 머리 · 그 밖(cli).
--   item.created_session 은 채우지 않는다(020 머리말 - 만든 세션은 event 에 있다).
-- ★ 소유 역할로 한 트랜잭션 안에서 돈다(engine.stepRole). 추가 전용 트리거 judgment_no_update · item_revision_no_update 는 귀속하는 동안만
--   끄고 같은 블록 끝에서 켠다 - 블록 어디서 오류가 나도 트랜잭션이 통째로 되감겨 꺼진 채 남지 않는다. 표마다 UPDATE 앞에서 빈 행 수를
--   재고 GET DIAGNOSTICS 의 ROW_COUNT 와 다르면 증분 전체를 되감는다(020 과 같은 대조).
-- ★ 잠근 원장은 다시 transition 으로 되돌려도(FD_AUTH=transition 명시) 공용 토큰 쓰기가 NOT NULL(23502)로 선다 - 기기 토큰 · 화면 세션은
--   계정이 있어 그대로 쓴다. 공용 토큰 쓰기까지 되살리려면 판을 내린다.
-- ★ 꼴은 명시 잠금 규칙(pg.LockOf - 「47 · 행위자 칸 여섯」)이다. 내림(`fd migrate --to 46`)은 여섯 칸의 NOT NULL 만 걷는다(DROP NOT NULL -
--   store 의 downBody). 채운 값은 그대로 둔다 - 판 46 도 그 값을 받고, 채운 것은 소유자라는 사실이지 잃을 기록이 아니다. 빈 칸으로까지
--   되돌리려면 판올림 전 사본(`fd migrate --rollback`)이다.
-- ★ 이관(SQLite → Postgres)의 대상은 빈 원장이라(표지가 없다) 이 증분이 아무것도 안 바꾼 판이다 - 판 범위의 위쪽(pg.ImportCeiling)이 이
--   판을 건넌다. 옮긴 뒤 오른 원장(README 업그레이드 덩이 7)은 원본 사본이 올린 표지와 빈 행위자 칸을 함께 지녔을 때만 이 증분이 그 칸을
--   채워 사본과 어긋나고, 대조가 그 행을 어긋남으로 보인다.
-- ★ 판올림 밖에서도 이 SQL 그대로 돈다(pg.ActorLock - store 의 LockActorColumns, `fd migrate lock-actors`). 판 47 을 지난 뒤에
--   accounts 로 옮긴 원장은 판올림이 다시 오지 않아 이 블록이 돌 자리가 없다 - 같은 판정 · 같은 귀속을 그 명령이 소유 역할로 한 번 더
--   돈다. 그래서 이 블록은 몇 번 돌아도 같다: 빈 칸이 0 이면 귀속 없이 잠그기만 하고, 이미 잠긴 칸의 SET NOT NULL 은 아무것도 안 바꾼다.
-- ★ 문장 꼴: 잠금은 칸마다 `ALTER TABLE <표> ALTER COLUMN <칸> SET NOT NULL;` 한 줄이다(pg.LockOf 가 그 줄을 찾는다).

DO $lock$
DECLARE
  want     bigint;
  got      bigint;
  pending  bigint;
  owner_id text;
  marker   text;
  ledger_mode text := '?';
  ev       record;
  doc      json;
  mode_v   json;
  tx_v     json;
  acc_v    json;
BEGIN
  SELECT payload INTO marker FROM event WHERE kind = 'server.auth_mode' ORDER BY id DESC LIMIT 1;
  IF NOT FOUND THEN
    RETURN; -- 표지가 없다 - 전환 단계 그대로다
  END IF;
  BEGIN
    doc := marker::json;
    IF json_typeof(doc) = 'object' THEN
      SELECT j.value INTO mode_v FROM json_each(doc) WITH ORDINALITY AS j(key, value, n) WHERE j.key = 'mode' ORDER BY j.n LIMIT 1;
      IF json_typeof(mode_v) = 'string' AND btrim(mode_v #>> '{}', E' \t\n\r\f') <> '' THEN
        ledger_mode := btrim(mode_v #>> '{}', E' \t\n\r\f');
      END IF;
    END IF;
  EXCEPTION WHEN invalid_text_representation OR untranslatable_character THEN
    ledger_mode := '?'; -- 못 읽은 표지는 「올렸다」로 읽는다
  END;
  IF ledger_mode = 'transition' THEN
    RETURN;
  END IF;

  SELECT (SELECT count(*) FROM machine WHERE account_id IS NULL)
       + (SELECT count(*) FROM session WHERE account_id IS NULL)
       + (SELECT count(*) FROM item WHERE created_by IS NULL)
       + (SELECT count(*) FROM judgment WHERE author IS NULL OR via IS NULL)
       + (SELECT count(*) FROM item_revision WHERE author IS NULL)
    INTO pending;

  IF pending > 0 THEN
    SELECT id INTO owner_id FROM account WHERE id = 'owner';
    IF owner_id IS NULL THEN
      FOR ev IN SELECT payload FROM event WHERE kind = 'account.bootstrap' ORDER BY id LOOP
        BEGIN
          doc := ev.payload::json;
          CONTINUE WHEN json_typeof(doc) <> 'object';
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
    IF owner_id IS NULL THEN
      RETURN; -- 귀속할 소유자를 확정할 기록이 없다 - 귀속도 잠금도 안 한다
    END IF;

    ALTER TABLE judgment DISABLE TRIGGER judgment_no_update;
    ALTER TABLE item_revision DISABLE TRIGGER item_revision_no_update;

    SELECT count(*) INTO want FROM machine WHERE account_id IS NULL;
    UPDATE machine SET account_id = owner_id, name = coalesce(name, hostname) WHERE account_id IS NULL;
    GET DIAGNOSTICS got = ROW_COUNT;
    IF got <> want THEN
      RAISE EXCEPTION '전환 단계 행 귀속: machine 행 %개 중 %개만 바뀌었다', want, got;
    END IF;

    SELECT count(*) INTO want FROM session WHERE account_id IS NULL;
    UPDATE session SET account_id = owner_id WHERE account_id IS NULL;
    GET DIAGNOSTICS got = ROW_COUNT;
    IF got <> want THEN
      RAISE EXCEPTION '전환 단계 행 귀속: session 행 %개 중 %개만 바뀌었다', want, got;
    END IF;

    SELECT count(*) INTO want FROM item WHERE created_by IS NULL;
    UPDATE item SET created_by = owner_id WHERE created_by IS NULL;
    GET DIAGNOSTICS got = ROW_COUNT;
    IF got <> want THEN
      RAISE EXCEPTION '전환 단계 행 귀속: item 행 %개 중 %개만 바뀌었다', want, got;
    END IF;

    SELECT count(*) INTO want FROM judgment WHERE author IS NULL OR via IS NULL;
    UPDATE judgment SET author = coalesce(author, owner_id),
      via = coalesce(via, CASE WHEN session_id IS NOT NULL THEN 'session'
                               WHEN substr(coalesce(title, ''), 1, 9) = '[fdboard]' THEN 'web'
                               ELSE 'cli' END)
    WHERE author IS NULL OR via IS NULL;
    GET DIAGNOSTICS got = ROW_COUNT;
    IF got <> want THEN
      RAISE EXCEPTION '전환 단계 행 귀속: judgment 행 %개 중 %개만 바뀌었다', want, got;
    END IF;

    SELECT count(*) INTO want FROM item_revision WHERE author IS NULL;
    UPDATE item_revision SET author = owner_id WHERE author IS NULL;
    GET DIAGNOSTICS got = ROW_COUNT;
    IF got <> want THEN
      RAISE EXCEPTION '전환 단계 행 귀속: item_revision 행 %개 중 %개만 바뀌었다', want, got;
    END IF;

    ALTER TABLE judgment ENABLE TRIGGER judgment_no_update;
    ALTER TABLE item_revision ENABLE TRIGGER item_revision_no_update;
  END IF;

  ALTER TABLE machine ALTER COLUMN account_id SET NOT NULL;
  ALTER TABLE session ALTER COLUMN account_id SET NOT NULL;
  ALTER TABLE item ALTER COLUMN created_by SET NOT NULL;
  ALTER TABLE judgment ALTER COLUMN author SET NOT NULL;
  ALTER TABLE judgment ALTER COLUMN via SET NOT NULL;
  ALTER TABLE item_revision ALTER COLUMN author SET NOT NULL;
END
$lock$;
