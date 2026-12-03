-- 027 · 항목의 부모 칸 (schema_version 26 → 27). 기존 표에 NULL 칸만 더한다 - 채움이 없고 기존 행은 모두 NULL 이다.
--
-- ★ item.parent_project · item.parent_id 는 그 항목(자식)의 부모 항목 좌표다. 부모 id 가 NULL 이면 부모가 없다. 부모 프로젝트가
--   NULL 이면 자식과 같은 프로젝트다(item_after 의 dep_project 와 같은 관례) - 부모 좌표는 늘 COALESCE(parent_project, project) ·
--   parent_id 로 읽는다. 짝 규칙(부모 프로젝트만 찬 행 없음 · 자기 프로젝트를 명시하지 않음 · 한 단계)은 두 칸에 걸친 것이라 닫힌
--   꼴(pg.NewColumnsOnly) 밖이다 - CHECK 로 매지 않고 쓰는 자리 하나(store 의 부모 쓰기 인코더)가 지킨다. 항목 id 에도 DB 꼴 CHECK 가
--   없어 이 칸에도 꼴 CHECK 를 달지 않는다: 부모는 원장에 **있는** 항목만 가리키니 꼴은 그 항목이 정한다.
-- ★ FK 가 없다 - 부모는 다른 프로젝트(같은 워크스페이스)일 수 있고, 지워지거나 옮겨진 부모도 읽기가 견딘다(「원장에 없는 부모」).
-- ★ item_by_parent 는 부모가 있는 행만 담는 부분 색인이다. 칸 순서가 (parent_id, parent_project) 인 까닭: 자식 찾기는
--   `parent_id = $id AND COALESCE(parent_project, project) = $project` 꼴인데, 앞 칸이 parent_project 면 NULL 관례 때문에 두 갈래로
--   풀어야 색인을 탄다. parent_id 를 앞에 두면 같은 이름의 부모 id 를 가리키는 행만 읽고 프로젝트로 거른다 - 프로젝트의 항목 이력을
--   훑지 않는다(전역 쓰기 잠금 아래의 조회다).
--
-- ★ 기존 표에 NULL 칸만 더한 증분이다(pg.NewColumnsOnly - 닫힌 꼴). 그래서 판 범위의 위쪽(pg.ImportCeiling)이 이 판까지 오른다:
--   SQLite 원본에는 이 칸들이 없어 옮긴 원장에서는 모두 NULL 이고, 이관 · 대조는 판 27 대상에서 칸이 증분이 만든 모양 그대로이고
--   모두 NULL 인지를 잰다(store 의 pgOnlyPristine). 내림(store 의 DownSteps)은 두 칸이 모두 NULL 이고 이 증분이 만들지 않은 것이 칸에
--   걸려 있지 않으며 색인이 이 증분이 만든 꼴 그대로일 때만 색인 · 칸을 지우고 판 행을 지운다 - 부모가 하나라도 있으면 선다(자동으로
--   비우지 않는다).
-- ★ 트랜잭션 안에서 소유 역할로 돈다. 문장 꼴은 pg.NewColumnsOnly 가 받는 닫힌 목록 안이어야 한다(그 함수의 ★).

ALTER TABLE item ADD COLUMN parent_project text;

ALTER TABLE item ADD COLUMN parent_id text;

CREATE INDEX item_by_parent ON item(parent_id, parent_project) WHERE parent_id IS NOT NULL;
