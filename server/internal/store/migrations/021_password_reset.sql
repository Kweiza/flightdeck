-- 021 · 암호 재설정 링크 표를 더한다 (schema_version 20 → 21)
--
-- ★ 무엇: 표 하나(password_reset)와 그 계정 인덱스. 행 하나가 관리자가 낸 재설정 링크 하나다. token_hash 는 링크 토큰(fdr_)의
--   sha256(16진)이고 원문은 어디에도 없다. 쓰면 행을 지운다. Postgres 증분 021(store/pg/021_password_reset.sql)과 같은 뜻 ·
--   같은 판 번호다.
--
-- ★ 왜 따로인가. 로그인 코드(web_session 행)와 재설정은 힘이 다르다 - 재설정은 암호를 바꾸고 그 계정의 다른 세션을 전부
--   끝낸다. 재설정 행을 옛 판(20)이 읽는 표(web_session)에 두면 옛 판의 /login 이 그 행을 로그인 코드로 받는다. 그래서 옛 판이
--   모르는 새 표다.
--
-- ★ 표 하나를 더할 뿐이라 있던 행 · 칸은 하나도 안 바뀐다(migrate_guard_test.go 의 파괴 축에 안 걸린다).
--
-- ★ 인덱스만 더한 증분이 아니다. 그래서 내리기(`fd migrate --to 20`)는 거절되고(store 의 DownSteps), 되돌리기는 올리기 전 사본으로
--   한다(`fd migrate --rollback`). 이관 판 범위도 이 판 하나로 좁아진다(pg.ImportFloor).
--
-- ★ 기본키에 NOT NULL 을 적는다. SQLite 는 INTEGER 가 아닌 PRIMARY KEY 에 NULL 을 받는다(020 머리말의 그 동작).

CREATE TABLE password_reset (
  token_hash TEXT NOT NULL PRIMARY KEY,
  account_id TEXT NOT NULL REFERENCES account(id),
  created_by TEXT NOT NULL REFERENCES account(id),   -- 링크를 낸 관리자
  created_at TEXT NOT NULL,
  expires_at TEXT NOT NULL
);
CREATE INDEX password_reset_account ON password_reset(account_id);
