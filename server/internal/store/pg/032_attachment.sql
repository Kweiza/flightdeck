-- 032 · 첨부 (schema_version 31 → 32). 새 표 둘만 더한다 - 기존 표 · 칸 · 행은 그대로다.
--
-- ★ attachment 는 (바이트, 올린 계정) 하나다. 바이트 자체는 디스크(첨부 볼륨)에 내용 주소로 있고, 이 행은 「누가 올렸나」와 그 바이트의
--   크기 · 형식이다. 같은 바이트를 둘이 올리면 행이 둘이다 - 둘 다 「올린 사람」이어야 HEAD · 참조가 풀린다.
--   ▸ size · mime 은 그 sha 의 첫 행이 정한다: 둘째 행은 첫 행의 값을 복사한다(판이 바뀌어 형식 판정이 달라져도 행마다 안 갈린다).
--   ▸ uploaded_machine 은 올린 기기다(기록 칸 - 기기 행이 지워져도 남는다, FK 없음).
--   ▸ unref_at 은 지우기 쓸기의 표시다: 참조 없음을 전역 쓰기 잠금 아래 확인한 시각. 참조가 생기면 같은 잠금 아래 지운다. 한 sha 의 모든
--     행이 표시된 지 7일이 지나고 그때도 참조가 없으면 그 sha 의 행을 한 문장으로 지우고(store 의 DeleteUnreferenced), 바이트는 그 커밋이
--     확정된 뒤에 지운다.
-- ★ attachment_ref 는 카드(항목) 또는 판단 하나가 그 바이트를 참조한다는 것이다. 쓰는 자리는 본문을 쓰는 store 의 세 작성자(AddItem ·
--   AmendItem · AddJudgment)가 부르는 Tx.fillAttachmentRefs 하나다 - 파라미터가 아니다.
--   ▸ 항목 참조는 (project, item_id) 로 항목을 가리킨다(fd move 가 함께 옮긴다 - itemKeyedTables). 판단 참조의 project 는 판단 행의 사본이다
--     (판단은 추가 전용이라 안 바뀐다, 프로젝트 없는 판단은 NULL).
--   ▸ 참조 → 첨부 FK 는 없다(첨부 열쇠가 (sha, 계정)이다). 「참조가 있으면 첨부 행이 있다」는 잠금 규율로 선다: 참조 INSERT 와 GC 의 첨부
--     DELETE 가 둘 다 전역 쓰기 잠금 안에서 서로를 다시 읽는다. 깨진 참조(덤프 복원 등)는 GET 404 일 뿐이다.
--   ▸ 이름(name)은 본문 줄의 원래 이름이다(표시용, 많아야 200 룬 - 빈 글이면 이름 없음).
--
-- ★ 이관 밖 새 표만 더한 증분이다(pg.NewTablesOnly). 판 범위의 위쪽(pg.ImportCeiling)이 이 판까지 오른다. 내림은 두 표가 모두 비었을 때만
--   선다 - 디스크의 바이트는 내림이 건드리지 않는다.
-- ★ 트랜잭션 안에서 소유 역할로 돈다. 문장 꼴은 pg.NewTablesOnly 가 받는 닫힌 목록 안이어야 한다(그 함수의 ★).

CREATE TABLE attachment (
  sha256           text   NOT NULL CHECK (sha256 ~ '^[0-9a-f]{64}$'),
  uploaded_by      text   NOT NULL REFERENCES account(id) DEFERRABLE INITIALLY IMMEDIATE,
  uploaded_machine text,
  size             bigint NOT NULL CHECK (size > 0),
  mime             text   NOT NULL CHECK (mime <> ''),
  created_at       text   NOT NULL,
  unref_at         text,
  PRIMARY KEY (sha256, uploaded_by)
);

CREATE TABLE attachment_ref (
  sha256      text NOT NULL CHECK (sha256 ~ '^[0-9a-f]{64}$'),
  project     text REFERENCES project(id) DEFERRABLE INITIALLY IMMEDIATE,
  item_id     text,
  judgment_id text REFERENCES judgment(id) DEFERRABLE INITIALLY IMMEDIATE,
  name        text NOT NULL,
  created_at  text NOT NULL,
  CONSTRAINT attachment_ref_one_target CHECK ((item_id IS NULL) <> (judgment_id IS NULL)),
  CONSTRAINT attachment_ref_item_project CHECK (item_id IS NULL OR project IS NOT NULL),
  FOREIGN KEY (project, item_id) REFERENCES item(project, id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE
);

CREATE UNIQUE INDEX attachment_ref_item_once ON attachment_ref(project, item_id, sha256) WHERE item_id IS NOT NULL;

CREATE UNIQUE INDEX attachment_ref_judgment_once ON attachment_ref(judgment_id, sha256) WHERE judgment_id IS NOT NULL;

CREATE INDEX attachment_ref_by_sha ON attachment_ref(sha256, project);

GRANT SELECT, INSERT, UPDATE, DELETE ON attachment, attachment_ref TO fd_app;
