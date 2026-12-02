-- 024 · 서브 프로젝트 정의와 그 개정 이력 (schema_version 23 → 24). 새 표 둘만 더한다 - 기존 표 · 칸 · 행은 그대로다.
--
-- ★ project_subproject 는 프로젝트 하나 안의 이름 붙은 경로 범위(정의)의 정본이다. 현재값은 이 표에서만 읽는다 - 개정에서 다시
--   계산하지 않는다. 쓰는 길은 service.ReviseSubprojects 하나이고, 정의 행과 개정 행은 같은 쓰기 Tx(전역 잠금)에서만 생긴다.
-- ★ project_subproject_revision 은 추가 전용 개정 이력이다. 프로젝트마다 rev 가 1 부터 빈칸 없이 오르는 사슬 하나이고, 행마다 그
--   이름의 고치기 직전 범위(paths_before)를 싣는다 - 현재 정의에서 rev 를 거꾸로 걸으면 어느 시점의 정의든 복원된다.
--   ▸ 추가 전용은 fd_append_only 트리거 셋(UPDATE · DELETE 는 행마다, TRUNCATE 는 문장)이다. 앱 역할에는 TRUNCATE 를 주지 않는다.
--     주인의 DDL(트리거 끄기 · 지우기)은 트리거로 못 막는다 - 기준선의 judgment · event 와 같은 한계다.
--   ▸ 개정 → 정의 FK 는 두지 않는다. rm 이 정의 행을 지운다.
--   ▸ idem_key · idem_fp 는 이 개정을 만든 요청의 멱등 키(주체 범위 키의 sha256)와 요청 지문이다. 개정과 **같은 Tx** 에 쓰므로 커밋
--     직후 재기동이 끼어도 같은 키의 재시도가 두 번째 개정을 만들지 못한다(미들웨어의 멱등 기록은 커밋 뒤라 그 틈이 있다).
--   ▸ CHECK 가 「ack 는 이름 · 앞 값 없음, 기준(base_sha · base_top) 필수 · rm 은 앞 값 있음 · 세션 ⇔ via=session · 화면 ⇔ 기기
--     없음 · 멱등 키 ⇔ 지문」을 스키마로 못 박는다 - 코드가 틀려도 원장에 못 들어간다.
--   ▸ session_id 색인은 프로젝트 지우기의 「남의 개정이 내 세션을 가리킨다」 셈(subproject_revision_foreign)이 탄다.
--   ▸ (project, name, rev) 색인은 「개정 rev 뒤 그 이름을 고친 첫 개정」(store 의 SubprojectAfter - 멱등 재생)이 탄다. PK 만으로는
--     그 프로젝트의 rev 뒤 개정을 훑는다 - 전역 쓰기 잠금 아래의 조회다.
--
-- ★ 이관 밖 새 표만 더한 증분이다(pg.NewTablesOnly - 이관 카탈로그 밖의 PGOnly 표). 그래서 판 범위의 위쪽(pg.ImportCeiling)이 이
--   판까지 오른다: SQLite 원본에 없는 표라 옮기지 않고, 대조는 판 24 대상에서 두 표가 있고 비었는지를 잰다. 내림(store 의
--   DownSteps)은 두 표가 모두 비었을 때만 두 표를 지우고 판 행을 지운다 - 행이 하나라도 있으면 아무것도 안 바꾸고 거절한다.
-- ★ 트랜잭션 안에서 소유 역할로 돈다. 문장 꼴은 pg.NewTablesOnly 가 받는 닫힌 목록 안이어야 한다(그 함수의 ★).

CREATE TABLE project_subproject (
  project    text NOT NULL REFERENCES project(id) DEFERRABLE INITIALLY IMMEDIATE,
  name       text NOT NULL CHECK (name ~ '^[a-z0-9][a-z0-9-]{0,39}$'),
  paths      text NOT NULL CHECK (paths <> '[]'),
  created_at text NOT NULL,
  updated_at text NOT NULL,
  PRIMARY KEY (project, name)
);

CREATE TABLE project_subproject_revision (
  project      text   NOT NULL REFERENCES project(id) DEFERRABLE INITIALLY IMMEDIATE,
  rev          bigint NOT NULL CHECK (rev >= 1),
  at           text   NOT NULL,
  op           text   NOT NULL CHECK (op IN ('set', 'rm', 'ack')),
  name         text   CHECK (name ~ '^[a-z0-9][a-z0-9-]{0,39}$'),
  paths_before text,
  reason       text   NOT NULL CHECK (reason <> ''),
  author       text   NOT NULL REFERENCES account(id) DEFERRABLE INITIALLY IMMEDIATE,
  machine      text   REFERENCES machine(id) DEFERRABLE INITIALLY IMMEDIATE,
  session_id   text   REFERENCES session(id) DEFERRABLE INITIALLY IMMEDIATE,
  via          text   NOT NULL CHECK (via IN ('session', 'web', 'cli')),
  base_sha     text,
  base_top     text,
  idem_key     text,
  idem_fp      text,
  PRIMARY KEY (project, rev),
  CONSTRAINT project_subproject_revision_ack_unnamed CHECK ((op = 'ack') = (name IS NULL)),
  CONSTRAINT project_subproject_revision_ack_no_before CHECK (op <> 'ack' OR paths_before IS NULL),
  CONSTRAINT project_subproject_revision_ack_has_base CHECK (op <> 'ack' OR (base_sha IS NOT NULL AND base_top IS NOT NULL)),
  CONSTRAINT project_subproject_revision_rm_has_before CHECK (op <> 'rm' OR paths_before IS NOT NULL),
  CONSTRAINT project_subproject_revision_session_via CHECK ((via = 'session') = (session_id IS NOT NULL)),
  CONSTRAINT project_subproject_revision_web_no_machine CHECK ((via = 'web') = (machine IS NULL)),
  CONSTRAINT project_subproject_revision_idem_pair CHECK ((idem_key IS NULL) = (idem_fp IS NULL))
);

CREATE UNIQUE INDEX project_subproject_revision_idem ON project_subproject_revision(idem_key) WHERE idem_key IS NOT NULL;
CREATE INDEX project_subproject_revision_by_session ON project_subproject_revision(session_id) WHERE session_id IS NOT NULL;
CREATE INDEX project_subproject_revision_by_name ON project_subproject_revision(project, name, rev);

CREATE TRIGGER project_subproject_revision_no_update BEFORE UPDATE ON project_subproject_revision
  FOR EACH ROW EXECUTE FUNCTION fd_append_only('project_subproject_revision 은 추가 전용이다 - 되돌리기는 새 개정으로 남겨라');
CREATE TRIGGER project_subproject_revision_no_delete BEFORE DELETE ON project_subproject_revision
  FOR EACH ROW EXECUTE FUNCTION fd_append_only('project_subproject_revision 은 삭제할 수 없다');
CREATE TRIGGER project_subproject_revision_no_truncate BEFORE TRUNCATE ON project_subproject_revision
  FOR EACH STATEMENT EXECUTE FUNCTION fd_append_only('project_subproject_revision 은 비울 수 없다 - 추가 전용이다');

GRANT SELECT, INSERT, UPDATE, DELETE ON project_subproject, project_subproject_revision TO fd_app;
