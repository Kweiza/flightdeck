-- 021 · 암호 재설정 링크 표를 더한다 (schema_version 20 → 21)
--
-- ★ SQLite 증분 021(store/migrations/021_password_reset.sql)과 같은 뜻이고 같은 판 번호다. 표의 뜻, 왜 web_session 과 따로인가
--   (옛 판의 /login 이 재설정 행을 로그인 코드로 받지 않게), 왜 내리기가 거절되는가는 그 파일 머리말에 있다. Postgres 쪽 몫만
--   적는다:
--   - 소유 역할로 한 트랜잭션 안에서 돈다(engine.stepRole).
--   - FK 는 기준선처럼 DEFERRABLE INITIALLY IMMEDIATE 다(옮기기 · 이관이 한 트랜잭션에서 순서 없이 쓸 때 미룰 수 있게).
--   - 새 표의 앱 역할 권한을 여기서 준다(기준선 끝 GRANT 는 그때 있던 표에만 들었다).

CREATE TABLE password_reset (
  token_hash text PRIMARY KEY,
  account_id text NOT NULL REFERENCES account(id) DEFERRABLE INITIALLY IMMEDIATE,
  created_by text NOT NULL REFERENCES account(id) DEFERRABLE INITIALLY IMMEDIATE,   -- 링크를 낸 관리자
  created_at text NOT NULL,
  expires_at text NOT NULL
);
CREATE INDEX password_reset_account ON password_reset(account_id);

GRANT SELECT, INSERT, UPDATE, DELETE ON password_reset TO fd_app;
