-- 034 · 서버 비밀 (schema_version 33 → 34). 새 표 하나만 더한다 - 기존 표 · 칸 · 행은 그대로다.
--
-- ★ server_secret 은 설치(원장) 하나에 하나씩 서는 서버의 비밀 값이다. 지금은 화면 탑재 이름의 짐작할 수 없는 꼬리(board_mount) 하나뿐이다
--   - 보드 화면이 `/fd-<포트>-<이 값>/` 아래에 서고 로그인 쿠키가 그 경로로 묶인다(api 의 mount.go). 같은 호스트의 다른 포트 서버는 이 값을
--   모르므로 브라우저를 그 경로로 부를 수 없다.
--   ▸ 원장에 둔다: 서버 둘이 한 원장을 쓰든 · 다시 뜨든 · 원장을 백업에서 되살리든 같은 값이어야 북마크와 쿠키가 산다. 서버가 처음 뜰 때
--     만든다(store 의 BoardMount - 없으면 넣고 있으면 그 값, 두 서버가 함께 떠도 하나만 선다).
--   ▸ 고치지 않는다. 바꾸는 길은 행을 지우고 서버를 다시 띄우는 것이다(사람은 새 보드 주소로 다시 로그인한다).
--   ▸ created_at 은 그 값이 선 시각이다 - 그 앞에 구운 옛(Path=/) 세션 쿠키만 탑재 범위로 옮겨 굽는다(api 의 JudgeCookieRescope).
--
-- ★ 이관 밖 새 표만 더한 증분이다(pg.NewTablesOnly). 판 범위의 위쪽(pg.ImportCeiling)이 이 판까지 오른다. 내림은 행이 있어도 비우고 내린다
--   (store 의 downVolatileTables) - 다시 올리면 새 값이 서고, 사람은 새 보드 주소로 다시 로그인한다.
-- ★ 트랜잭션 안에서 소유 역할로 돈다. 문장 꼴은 pg.NewTablesOnly 가 받는 닫힌 목록 안이어야 한다(그 함수의 ★).

CREATE TABLE server_secret (
  name       text PRIMARY KEY CHECK (name IN ('board_mount')),
  value      text NOT NULL CHECK (value ~ '^[0-9a-f]{32}$'),
  created_at text NOT NULL
);

GRANT SELECT, INSERT, UPDATE, DELETE ON server_secret TO fd_app;
