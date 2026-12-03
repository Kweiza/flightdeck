package store

// 항목의 부모 칸(증분 027 - item.parent_project · item.parent_id)을 읽는 자리의 공통 조각이다.
//
// ★ 칸의 뜻은 증분 SQL(pg/027_item_parent.sql)이 정본이다: 부모 id 가 NULL 이면 부모가 없고, 부모 프로젝트가 NULL 이면 자식과 같은
// 프로젝트다. 부모 좌표는 늘 COALESCE(parent_project, project) · parent_id 로 읽는다.

// itemChildrenWhere 는 부모 좌표 하나를 가리키는 자식 행(item)의 거름이다. 자리표시는 둘이고 순서는 **부모 id, 부모 프로젝트**다.
// 자식 있음 · 자식 셈 · 자식 목록 · 이동의 역조회가 모두 이 꼴로 찾는다.
//
// ★ 왜 이 꼴인가: 색인 item_by_parent 의 앞 칸이 parent_id 다. `parent_id = ?` 가 범위 조건이라 같은 id 를 가리키는 행(여러
// 프로젝트의 동명 부모를 가리키는 자식들)만 읽고, 프로젝트는 그 행들에서 거른다 - 프로젝트의 항목 이력을 훑지 않는다(전역 쓰기 잠금
// 아래의 조회다). `parent_id = ?` 는 부분 색인의 조건(parent_id IS NOT NULL)을 함의하므로 일반 계획에서도 그 색인을 탈 수 있다.
// 그 계획과 실제로 읽은 행 수는 item_parent_schema_test.go 가 잰다 - 거름을 바꾸면 그 시험을 같은 꼴로 옮겨라.
const itemChildrenWhere = `parent_id = ? AND COALESCE(parent_project, project) = ?`
