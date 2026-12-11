-- 039 · 넘기기 기록을 항목으로 찾는다 (schema_version 38 → 39). 인덱스 하나만 더한다 - 표 · 칸 · 행은 그대로다.
--
-- ★ 물은 차례의 셋째 읽기(store 의 askedTurnOf · askedTurnsIn - 경계 기록 뒤의 마지막 item.asker_handoff)가 이것을 탄다. 그 읽기는 관문 ·
--   진입 기록 · 이동 · 알림 결박 자리마다 전역 쓰기 잠금 안에서 돈다. 019(project, kind, id)로도 돌지만 그러면 그 프로젝트의 경계 뒤 넘기기
--   수에 비례한다(pick 대기열이 꾸준히 쌓는다). 023 과 같은 꼴이되 부분 조건이 한 종류라 kind 칸을 키에서 뺀다.
-- ★ 내림(39 → 38)에는 관문이 붙는다(store 의 handoffDownRefusal): 38 은 넘기기를 읽지 않으므로 넘긴 열린 차례가 있으면 그 카드의 받을 대화가
--   바뀐다 - 그런 카드가 하나라도 있으면 거절한다.
-- ★ 트랜잭션 안에서 소유 역할로 돈다. 문장 꼴은 pg.IndexOnly 가 받는 꼴(`CREATE INDEX <이름> ON …`)이어야 한다.

CREATE INDEX event_asker_handoff_by_item ON event(project, (payload::json ->> 'item'), id) WHERE kind = 'item.asker_handoff';
