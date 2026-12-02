-- 025 · 항목의 서브 프로젝트 고정 칸과 정의 지우기의 고정 셈 칸 (schema_version 24 → 25). 기존 표에 NULL 칸만 더한다 - 채움이
-- 없고 기존 행은 모두 NULL 이다.
--
-- ★ item.subproject_pin 은 사람이 카드에 고른 서브 프로젝트 이름이다. NULL 이 「자동」이다(읽을 때 경로로 계산한다). 이름 꼴은
--   정의(project_subproject.name)와 같다. FK 는 없다 - 정의가 지워지거나 가려져도 고정은 남아 「고정한 서브 프로젝트가 정의에
--   없다」로 읽힌다. 앱 역할의 권한은 item 표 단위라 따로 주지 않는다.
-- ★ item_by_subproject_pin 은 고정이 있는 행만 담는 부분 색인이다. 정의 지우기(rm)가 같은 Tx 에서 그 이름에 걸린 고정을 세고, 정의
--   목록이 이름마다 고정 수를 셀 때 탄다 - 프로젝트의 항목 이력을 훑지 않는다(전역 쓰기 잠금 아래의 조회다).
-- ★ project_subproject_revision.pinned_open · pinned_closed 는 rm 개정이 정의를 지우기 직전에 센 그 이름의 고정 수다(열림 = open ·
--   claimed, 닫힘 = done · dropped). 개정 행에 남겨 같은 멱등 키의 재생이 처음 응답과 같은 수를 낸다 - 뒤에 읽으면 그 뒤 동작이
--   섞인다. set · ack 개정과 이 판 전에 남은 rm 개정은 NULL 이다(세지 않았다). 둘이 함께 차고 rm 에만 차는 것은 쓰는 길
--   (store 의 ReviseSubproject)이 하나라 거기서 지킨다.
--
-- ★ 기존 표에 NULL 칸만 더한 증분이다(pg.NewColumnsOnly - 닫힌 꼴). 그래서 판 범위의 위쪽(pg.ImportCeiling)이 이 판까지 오른다:
--   SQLite 원본에는 이 칸들이 없어 옮긴 원장에서는 모두 NULL 이고, 이관 · 대조는 판 25 대상에서 칸이 증분이 만든 모양 그대로이고
--   모두 NULL 인지를 잰다(store 의 pgOnlyPristine). 내림(store 의 DownSteps)은 칸이 모두 NULL 이고 이 증분이 만들지 않은 것이 칸에
--   걸려 있지 않을 때만 색인 · 칸을 지우고 판 행을 지운다.
-- ★ 트랜잭션 안에서 소유 역할로 돈다. 문장 꼴은 pg.NewColumnsOnly 가 받는 닫힌 목록 안이어야 한다(그 함수의 ★).

ALTER TABLE item ADD COLUMN subproject_pin text
  CONSTRAINT item_subproject_pin_name CHECK (subproject_pin IS NULL OR subproject_pin ~ '^[a-z0-9][a-z0-9-]{0,39}$');

CREATE INDEX item_by_subproject_pin ON item(project, subproject_pin) WHERE subproject_pin IS NOT NULL;

ALTER TABLE project_subproject_revision ADD COLUMN pinned_open bigint
  CONSTRAINT project_subproject_revision_pinned_open CHECK (pinned_open IS NULL OR pinned_open >= 0);

ALTER TABLE project_subproject_revision ADD COLUMN pinned_closed bigint
  CONSTRAINT project_subproject_revision_pinned_closed CHECK (pinned_closed IS NULL OR pinned_closed >= 0);
