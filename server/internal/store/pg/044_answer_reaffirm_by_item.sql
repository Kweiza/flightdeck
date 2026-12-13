-- 044 · 채팅 답 재확인 기록을 항목으로 찾는다 (schema_version 43 → 44). 인덱스 하나만 더한다 - 표 · 칸 · 행은 그대로다.
--
-- ★ 사람 동작(/act)의 「그 대화의 마지막 답 순번」 읽기(store 의 LastReaffirmSeq - 카드의 차례 진입 뒤 그 대화의 item.answer_reaffirm)가
--   이것을 탄다. 그 읽기는 전역 쓰기 잠금 안에서 돈다. 042 와 같은 꼴이다.
-- ★ 내림(44 → 43)은 기록을 잃지 않는다 - 43 은 재확인 기록을 읽지 않고, 재확인은 사람 동작 기록이 아니라 사람 차례 · 고른 보기를
--   바꾸지 않는다.
-- ★ 트랜잭션 안에서 소유 역할로 돈다. 문장 꼴은 pg.IndexOnly 가 받는 꼴(`CREATE INDEX <이름> ON …`)이어야 한다.

CREATE INDEX event_answer_reaffirm_by_item ON event(project, (payload::json ->> 'item'), id) WHERE kind = 'item.answer_reaffirm';
