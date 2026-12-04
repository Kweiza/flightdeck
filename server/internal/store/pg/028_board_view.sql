-- 028 · 서버 보드의 저장된 보기와 사람마다의 탭 순서 · 숨김 (schema_version 27 → 28). 새 표 둘만 더한다 - 기존 표 · 칸 · 행은 그대로다.
--
-- ★ board_view 는 보기 하나다(이름 · 종류 · spec). owner 가 NULL 이면 프로젝트 공용, 아니면 그 계정만 보는 개인 보기다. 쓰는 길은
--   service.ReviseView 하나이고(만들기 · 고치기 · 지우기), 판정(누가 · 본 개정 번호 rev · 지우기 권한 · 상한)은 그 쓰기 Tx(전역 잠금)
--   안에서 다시 읽은 행으로 한다. 추가 전용이 아니다(설정이다) - 고치기는 행을 바꾸고 rev 를 올린다.
--   ▸ spec 은 정규 JSON 글이다(board.ParseViewSpec 이 다시 지은 바이트 - 거르기 · 묶기 · 열 · 정렬). jsonb 가 아니라 text 인 까닭: 이관
--     카탈로그의 칸 종류(text · bigint · boolean)와 project_subproject.paths 의 관례 - 원장은 그 글을 해석하지 않고 서버가 쓰기 전에 잰다.
--   ▸ id 는 서버가 짓는다(v + 16 hex). 그래서 PK 가 두 번째 만들기를 못 막는다 - 같은 키의 재시도는 쓰기와 같은 Tx 의 멱등 기록이 막는다.
--   ▸ CHECK 가 「개인 보기의 주인은 만든 사람」 · 이름 · 종류 · rev 꼴을 못 박는다 - 코드가 틀려도 원장에 못 들어간다.
--   ▸ (project, owner) 색인은 화면의 보기 목록(그 프로젝트의 공용 + 내 개인)과 만들기 상한 셈이 탄다(전역 쓰기 잠금 아래의 조회다).
-- ★ board_view_pref 는 사람마다의 탭 순서(position)와 숨김(hidden)이다. 보기를 지우면 함께 지워진다(ON DELETE CASCADE). 쓰는 길은
--   service.SetViewPrefs 하나(그 사람 · 그 프로젝트의 pref 를 통째로 갈아 끼운다).
-- ★ 프로젝트를 지우면 그 프로젝트의 보기도 지운다(store 의 projectRefTables - 셈과 삭제 루프가 같은 목록). 계정은 지우지 않는다(끄기만).
--
-- ★ 이관 밖 새 표만 더한 증분이다(pg.NewTablesOnly - 이관 카탈로그 밖의 PGOnly 표). 그래서 판 범위의 위쪽(pg.ImportCeiling)이 이
--   판까지 오른다: SQLite 원본에 없는 표라 옮기지 않고, 대조는 판 28 대상에서 두 표가 있고 비었는지를 잰다. 내림(store 의
--   DownSteps)은 두 표가 모두 비었을 때만 두 표를 지우고 판 행을 지운다 - 보기가 하나라도 있으면 아무것도 안 바꾸고 거절한다.
-- ★ 트랜잭션 안에서 소유 역할로 돈다. 문장 꼴은 pg.NewTablesOnly 가 받는 닫힌 목록 안이어야 한다(그 함수의 ★).

CREATE TABLE board_view (
  id         text   NOT NULL PRIMARY KEY CHECK (id ~ '^v[0-9a-f]{16}$'),
  project    text   NOT NULL REFERENCES project(id) DEFERRABLE INITIALLY IMMEDIATE,
  owner      text   REFERENCES account(id) DEFERRABLE INITIALLY IMMEDIATE,
  name       text   NOT NULL CHECK (name <> ''),
  kind       text   NOT NULL CHECK (kind IN ('kanban', 'table', 'timeline')),
  spec       text   NOT NULL CHECK (spec <> ''),
  rev        bigint NOT NULL CHECK (rev >= 1),
  created_by text   NOT NULL REFERENCES account(id) DEFERRABLE INITIALLY IMMEDIATE,
  created_at text   NOT NULL,
  updated_by text   NOT NULL REFERENCES account(id) DEFERRABLE INITIALLY IMMEDIATE,
  updated_at text   NOT NULL,
  CONSTRAINT board_view_owner_is_creator CHECK (owner IS NULL OR owner = created_by)
);

CREATE INDEX board_view_by_project ON board_view(project, owner);

CREATE TABLE board_view_pref (
  account  text    NOT NULL REFERENCES account(id) DEFERRABLE INITIALLY IMMEDIATE,
  view_id  text    NOT NULL REFERENCES board_view(id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE,
  position bigint  NOT NULL CHECK (position >= 0),
  hidden   boolean NOT NULL,
  PRIMARY KEY (account, view_id)
);

CREATE INDEX board_view_pref_by_view ON board_view_pref(view_id);

GRANT SELECT, INSERT, UPDATE, DELETE ON board_view, board_view_pref TO fd_app;
