-- 050 · ok 로 닫힌 랜딩 줄 행을 프로젝트 · 닫힌 때로 찾는다 (schema_version 49 → 50). 인덱스 하나만 더한다 - 표 · 칸 · 행은 그대로다.
--
-- ★ 원격 랜딩 확인의 「최근 원격 랜딩 보고」 읽기(store 의 RecentRemoteLandings - 기한 안에 ok 로 닫힌 줄 행, 늦은 것부터 상한까지)가
--   이것을 탄다. 그 읽기는 관측 적재마다 want 발급(쓰기 Tx)과 보드마다 돈다 - 이 인덱스가 없으면 landing_queue 의 닫힌 이력 전체를 훑는다
--   (기존 인덱스는 열린 행 부분 인덱스뿐이다). 질의는 left_kind 를 글자 그대로('ok') 적는다 - 매개변수면 일반 계획이 이 부분 인덱스를 못 쓴다.
-- ★ 내림(50 → 49)은 기록을 잃지 않는다 - 인덱스만 지운다(49 는 같은 읽기를 표 훑기로 한다).
-- ★ 트랜잭션 안에서 소유 역할로 돈다. 문장 꼴은 pg.IndexOnly 가 받는 꼴(`CREATE INDEX <이름> ON …`)이어야 한다.

CREATE INDEX landing_queue_ok_by_project ON landing_queue(project, left_at, id) WHERE left_kind = 'ok';
