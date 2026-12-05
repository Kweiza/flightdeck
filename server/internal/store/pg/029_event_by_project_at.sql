-- 029 · event 를 (project, at) 로 찾는다 (schema_version 28 → 29). 인덱스 하나만 더한다 - 표 · 칸 · 행은 그대로다(데이터 변화 0).
--
-- ★ 왜: 서버 보드의 타임라인(스펙 「서버 보드」 4.14.3 의 2 · 4.14.4)은 프로젝트 하나의 기간 [start, end) 안 이벤트(선점 · 반납 · 회수 ·
--   놓기 · 폐기 · 랜딩 보고)를 읽는다(store 의 timelineWindowSQL). 지금 인덱스(event_by_kind · event_by_session · event_by_project_kind ·
--   event_human_turn_by_item)는 프로젝트의 시각 창을 범위로 못 자른다 - (project, kind) 범위는 그 종류의 이력 전부를 읽고 at 으로
--   거르고(원장과 함께 자란다), (kind, at) 범위는 모든 프로젝트의 창을 읽는다. 이 인덱스는 (project, at) 범위 하나로 그 프로젝트의 창만
--   읽는다. 일반 계획(generic plan)도 이 범위를 탄다(시험이 force_generic_plan 으로 잠근다).
-- ★ 비용: event 는 가장 자주 쓰는 표다 - INSERT 마다 인덱스 하나를 더 고친다. 대신 창 읽기가 프로젝트 이력 길이와 무관해진다.
--
-- ★ 인덱스만 더한 증분이다(pg.IndexOnly - 023 과 같은 갈래). 그래서 내림(store 의 DownSteps)은 이 인덱스와 판 29 행만 지워 28 로 돌아가고
--   기록을 잃지 않는다(지우기 전에 pg.AddedIndexOf 의 정의와 맞댄다). 이관 · 대조는 이 판의 원장도 같은 모양으로 받는다(pg.ImportCeiling).
-- ★ 트랜잭션 안에서 돈다(이전 실행기의 단 하나가 한 트랜잭션이다). 그래서 CONCURRENTLY 가 아니다 - Postgres 는 트랜잭션 블록 안의
--   CREATE INDEX CONCURRENTLY 를 거절한다. 만드는 동안 event 에 SHARE 잠금이 걸려 event 쓰기(모든 업무 쓰기의 예약 이벤트)가 기다리는데,
--   판올림은 서버를 내린 채 돌고 실행기가 업무 잠금을 쥔다(store.go 의 applyStep - 019 · 023 과 같은 절차). 소유 역할로 돈다(engine.stepRole) -
--   인덱스의 주인은 표의 주인이라 권한을 따로 줄 것이 없다.

CREATE INDEX event_by_project_at ON event(project, at);
