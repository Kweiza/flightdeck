-- 045 · 세션 카드의 대화 표지를 세션으로, 채팅 답 엇갈림을 항목으로 찾는다 (schema_version 44 → 45). 인덱스 둘만 더한다 - 표 · 칸 · 행은
-- 그대로다.
--
-- ★ 진행 화면 세션 줄의 대화 표지 읽기(store 의 SessionMarksOf - 그 세션 · 지금 대화의 질문 표지 · 연결할 카드 미확인 · 사람 손 판정 ·
--   최근 소유자 지시)가 event_session_mark_by_session 을 탄다: (세션, 종류) 범위의 끝 몇 행이다. 세션의 박동은 훅마다 쌓이므로 세션
--   색인(event_by_session)을 거르며 거꾸로 읽으면 그 세션의 이력 전체를 훑는다.
-- ★ 카드 상세의 「답 엇갈림」 읽기(store 의 AnswerFactsOf - 카드의 차례 진입 뒤 마지막 item.answer_conflict)가 event_answer_conflict_by_item 을
--   탄다. 042 · 044 와 같은 꼴이다.
-- ★ 내림(45 → 44)은 기록을 잃지 않는다 - 44 는 이 표지를 읽지 않고, 엇갈림 기록은 그대로 남는다(색인만 걷힌다).
-- ★ 트랜잭션 안에서 소유 역할로 돈다. 문장 꼴은 pg.IndexOnly 가 받는 꼴(`CREATE INDEX <이름> ON …`)이어야 한다.

CREATE INDEX event_session_mark_by_session ON event(session_id, kind, id) WHERE kind IN ('session.ask_mark', 'session.unlinked', 'session.human', 'session.prompt_head');
CREATE INDEX event_answer_conflict_by_item ON event(project, (payload::json ->> 'item'), id) WHERE kind = 'item.answer_conflict';
