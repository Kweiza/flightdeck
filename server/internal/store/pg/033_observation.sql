-- 033 · 기기 관측 (schema_version 32 → 33). 새 표 넷만 더한다 - 기존 표 · 칸 · 행은 그대로다.
--
-- ★ 관측은 기기 하나가 저장소 하나(저장소 정체가 따로 서기 전이라 프로젝트 키 하나 = 저장소 하나)를 채집해 올린 그 기기의 그림자다. 공유
--   정본(change_set · 공유 사실 표)에는 아무것도 안 쓴다 - 승격은 뒤 카드 몫이다. 그래서 **모든 열쇠가 기기 id 로 시작한다**: 기기 사이에
--   공유 키가 없어 서로 다른 기기의 적재가 서로를 기다리지 않는다.
-- ★ observation_repo 는 (기기, 프로젝트)의 마지막 관측이다. 나이 · 세대의 정본이다.
--   ▸ cred 는 그 관측을 올린 기기 토큰의 지문(machine.token_hash)이고 그것이 세대다. seq 는 같은 cred 안에서만 맞댄다 - 다른 cred 의 관측은
--     (그 요청의 토큰이 지금 토큰일 때만 받으므로) 새 세대로 행을 갈아 끼우고 옛 세대의 자식(워크트리 · 물음 · 답)을 지운다.
--   ▸ 읽는 쪽은 cred = 그 기기의 지금 token_hash · 철회 없음 · 계정 켜짐인 행만 쓴다(store 의 obsLiveJoin) - 토큰을 갈거나 철회 · 계정
--     끄기가 먼저 커밋되면 그 기기의 관측은 지우지 않아도 안 보인다.
--   ▸ received_at 은 서버가 요청을 받은 시각, observed_at = received_at − age_ms(신선도에만 쓴다, 세대에 안 쓴다), device_at 은 기기 시계가
--     적은 채집 시각(기록만)이다.
--   ▸ default_* 는 기본 브랜치의 이름 · 로컬 끝 · 원격 이름 · 원격 끝 · 원격을 받은 시각 · 나무(JSON)다. unasked 는 저장하지 않는
--     답(bad-ref · orphan)의 요약(JSON)이다.
-- ★ observation_worktree 는 그 관측의 워크트리 하나다. 내용 지문(content_sha)이 바뀔 때만 쓴다 - 같은 내용의 행은 손대지 않는다.
--   ▸ 열쇠는 경로 원문이 아니라 경로 지문(path_sha = 경로 UTF-8 바이트의 sha256)이다 - 경로는 4 KiB 까지 받고, 압축이 안 되는 긴 경로는
--     B-tree 한 항목의 상한(약 2.7 KB)을 넘는다. 원문은 path 에 있고, 지문이 원문의 것이라는 것은 CHECK 가 맨다.
--   ▸ changed · uncommitted · tree 는 축 JSON 이고 NULL 은 그 축이 없다는 것이다(오류 축 - errors 에 그 축이 있다). since 는 이 내용이 처음
--     온 서버 시각이다.
-- ★ observation_want 는 서버가 그 기기 · 프로젝트에 발급한 물음(유효기간 안)이고 cred 는 그 발급을 받은 세대(기기 토큰 지문)다 - 적재는
--   지금 세대에 발급한 물음의 답만 받는다. observation_answer 는 그 기기가 발급받은 물음에 한 답이다.
--   kind 는 ancestry(a = sha, b = tip_sha) 또는 file(a = commit, b = 경로)이다. 답은 발급한 유효 물음에 있는 것만 받는다(store 가 거른다).
--   ▸ 답 하나는 셋 가운데 하나다: ancestry 면 result, file 이면 content_b64 또는 error. cred · at 은 그 답을 쓴 세대 · 서버 시각이다.
-- ★ 네 표는 생존 표다 - 기기 · 프로젝트가 지워지면 함께 지워지고(ON DELETE CASCADE), 내림은 행이 있어도 비우고 내린다(다음 관측이 다시
--   채운다). 칸 종류는 text · bigint · boolean 만이다(이관 카탈로그의 칸 종류).
--
-- ★ 이관 밖 새 표만 더한 증분이다(pg.NewTablesOnly). 판 범위의 위쪽(pg.ImportCeiling)이 이 판까지 오른다.
-- ★ 트랜잭션 안에서 소유 역할로 돈다. 문장 꼴은 pg.NewTablesOnly 가 받는 닫힌 목록 안이어야 한다(그 함수의 ★).

CREATE TABLE observation_repo (
  machine_id         text   NOT NULL REFERENCES machine(id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE,
  project            text   NOT NULL REFERENCES project(id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE,
  cred               text   NOT NULL CHECK (cred <> ''),
  seq                bigint NOT NULL CHECK (seq >= 1),
  body_sha           text   NOT NULL CHECK (body_sha ~ '^[0-9a-f]{64}$'),
  received_at        text   NOT NULL,
  observed_at        text   NOT NULL,
  age_ms             bigint NOT NULL CHECK (age_ms BETWEEN 0 AND 5000),
  device_at          text   NOT NULL,
  trigger            text   NOT NULL CHECK (trigger ~ '^[a-z]{1,16}:[a-z-]{1,24}$'),
  fingerprint        text   NOT NULL,
  default_name       text   NOT NULL,
  default_local_sha  text,
  default_remote     text,
  default_remote_sha text,
  default_fetched_at text,
  default_tree       text,
  unasked            text,
  PRIMARY KEY (machine_id, project)
);

CREATE INDEX observation_repo_by_project ON observation_repo(project);

CREATE TABLE observation_worktree (
  machine_id  text    NOT NULL,
  project     text    NOT NULL,
  path_sha    text    NOT NULL,
  path        text    NOT NULL CHECK (path <> ''),
  is_main     boolean NOT NULL,
  detached    boolean NOT NULL,
  locked      boolean NOT NULL,
  prunable    boolean NOT NULL,
  head_sha    text,
  branch      text,
  fork_sha    text,
  ahead       bigint  CHECK (ahead IS NULL OR ahead >= 0),
  changed     text,
  uncommitted text,
  tree        text,
  errors      text    NOT NULL,
  content_sha text    NOT NULL CHECK (content_sha ~ '^[0-9a-f]{64}$'),
  since       text    NOT NULL,
  PRIMARY KEY (machine_id, project, path_sha),
  CONSTRAINT observation_worktree_path_sha CHECK (path_sha = encode(sha256(convert_to(path, 'UTF8')), 'hex')),
  FOREIGN KEY (machine_id, project) REFERENCES observation_repo(machine_id, project) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE
);

CREATE TABLE observation_want (
  machine_id text NOT NULL,
  project    text NOT NULL,
  kind       text NOT NULL CHECK (kind IN ('ancestry', 'file')),
  a          text NOT NULL CHECK (a ~ '^[0-9a-f]{40}([0-9a-f]{24})?$'),
  b          text NOT NULL CHECK (octet_length(b) BETWEEN 1 AND 1024),
  cred       text NOT NULL CHECK (cred <> ''),
  issued_at  text NOT NULL,
  expires_at text NOT NULL,
  PRIMARY KEY (machine_id, project, kind, a, b),
  CONSTRAINT observation_want_tip CHECK (kind <> 'ancestry' OR b ~ '^[0-9a-f]{40}([0-9a-f]{24})?$'),
  FOREIGN KEY (machine_id, project) REFERENCES observation_repo(machine_id, project) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE
);

CREATE TABLE observation_answer (
  machine_id  text NOT NULL,
  project     text NOT NULL,
  kind        text NOT NULL CHECK (kind IN ('ancestry', 'file')),
  a           text NOT NULL CHECK (a ~ '^[0-9a-f]{40}([0-9a-f]{24})?$'),
  b           text NOT NULL CHECK (octet_length(b) BETWEEN 1 AND 1024),
  result      text CHECK (result IN ('ancestor', 'not-ancestor')),
  content_b64 text,
  error       text CHECK (error IN ('not_in_ref', 'too_large')),
  cred        text NOT NULL CHECK (cred <> ''),
  at          text NOT NULL,
  PRIMARY KEY (machine_id, project, kind, a, b),
  CONSTRAINT observation_answer_one CHECK (num_nonnulls(result, content_b64, error) = 1),
  CONSTRAINT observation_answer_kind CHECK ((kind = 'ancestry') = (result IS NOT NULL)),
  CONSTRAINT observation_answer_tip CHECK (kind <> 'ancestry' OR b ~ '^[0-9a-f]{40}([0-9a-f]{24})?$'),
  FOREIGN KEY (machine_id, project) REFERENCES observation_repo(machine_id, project) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE
);

GRANT SELECT, INSERT, UPDATE, DELETE ON observation_repo, observation_worktree, observation_want, observation_answer TO fd_app;
