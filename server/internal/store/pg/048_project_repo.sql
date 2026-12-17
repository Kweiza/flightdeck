-- 048 · 프로젝트 저장소 지문 (schema_version 47 → 48). 새 표 하나만 더한다 - 기존 표 · 칸 · 행은 그대로다.
--
-- ★ 프로젝트 키(project.id)는 서버 안의 이름이고, 그 이름이 **어느 저장소인가**는 이 표가 말한다. 지문은 둘이다:
--   - root: 저장소의 루트 커밋 sha(부모 없는 커밋 - `git rev-list --max-parents=0 HEAD`). 같은 저장소의 클론이면 겹친다. 소문자 hex
--     40(sha1) 또는 64(sha256).
--   - remote: 정규화한 원격 주소(judge.NormalizeRemote - 스킴 · 사용자 정보 · `.git` 꼬리를 뗀 `host/경로`). 얕은 클론이라 루트를 못
--     본 등록의 보조 대조다. 자격증명(`user:token@`)은 정규화가 떼므로 이 칸에 남지 않는다.
-- ★ 등록(POST /api/v1/projects)이 없는 키면 프로젝트와 지문을 함께 만들고, 있는 키면 지문을 대조한다(judge.JudgeProjectRegistration):
--   루트가 하나라도 겹치면 같은 저장소(새 루트는 더한다), 하나도 안 겹치면 거절이다. 지문이 하나도 없는 옛 프로젝트(세션 열기의 자동
--   등록으로 생긴 것)는 첫 등록의 지문을 받는다.
-- ★ 프로젝트를 지우면 함께 지운다(ON DELETE CASCADE) - 지문은 프로젝트의 설정이라 지우기를 막지 않는다.
--
-- ★ 이관 밖 새 표만 더한 증분이다(pg.AdditionOf 의 새 표 갈래). 판 범위의 위쪽(pg.ImportCeiling)이 이 판까지 오른다.
-- ★ 트랜잭션 안에서 소유 역할로 돈다. 문장 꼴은 pg.NewTablesOnly 가 받는 닫힌 목록이어야 한다.

CREATE TABLE project_repo (
  project    text NOT NULL REFERENCES project(id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE,
  kind       text NOT NULL CHECK (kind IN ('root', 'remote')),
  value      text NOT NULL CHECK (value <> ''),
  created_at text NOT NULL CHECK (created_at ~ '^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}\.[0-9]{6}Z$'),
  CHECK (kind <> 'root' OR value ~ '^([0-9a-f]{40}|[0-9a-f]{64})$'),
  PRIMARY KEY (project, kind, value)
);

GRANT SELECT, INSERT, UPDATE, DELETE ON project_repo TO fd_app;
