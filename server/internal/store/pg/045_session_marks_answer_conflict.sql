-- 045 · 세션 카드의 대화 표지를 세션으로 · 끝난 대화의 미확인 표지를 프로젝트로, 채팅 답 엇갈림을 항목으로 찾는다 (schema_version 44 → 45).
-- 인덱스 셋만 더한다 - 표 · 칸 · 행은 그대로다.
--
-- ★ 진행 화면 세션 줄의 대화 표지 읽기(store 의 SessionMarksOf - 그 세션 · 지금 대화의 질문 표지 · 연결할 카드 미확인 · 사람 손 판정 ·
--   최근 소유자 지시)가 event_session_mark_by_session 을 탄다: (세션, 종류, 대화) 범위의 끝 몇 행이다. 세션의 박동은 훅마다 쌓이므로 세션
--   색인(event_by_session)을 거르며 거꾸로 읽으면 그 세션의 이력 전체를 훑는다. 대화(payload 의 cc)도 색인 키다 - 한 세션 행에 /clear ·
--   재개로 대화가 여럿 쌓이면 (세션, 종류) 범위를 cc 로 사후에 거르는 읽기는 지금 대화의 행이 나올 때까지 앞 대화의 행을 다 훑는다(행이
--   하나도 없으면 범위 전부). 대화 키는 cc 원문이 아니라 고정 길이 지문 md5(payload::json ->> 'cc')다 - 색인 키 길이가 cc 길이와 무관해
--   44 까지 받은 긴 cc(세션 행의 cc 상한 앞에 들어온 행)도 판올림 · 쓰기에서 색인 행 크기 한도에 걸리지 않는다. 읽는 문장(sessionMarksSQL)은
--   그 식을 글자 그대로 써 Index Cond 에 들고, 지문 충돌을 원문 동등 조건으로 다시 거른다.
-- ★ 식은 이 네 종류의 쓰기마다 payload 를 JSON 으로 푼다 - 문서가 아니거나 어느 글에든 \u0000 이 있으면 그 쓰기가 실패한다. 업무 쓰기는
--   원장 칸 관문(store 의 cellgate - event.payload 는 JSON 칸이다)이 문서가 아닌 값 · 짝 없는 서로게이트 · 키의 U+0000 을 거절하고 글 값의
--   \u0000 을 바꿔 넣은 뒤에 닿는다(pg.Cell - 이관도 같은 함수). 시험: store 의 TestSessionMarkNULPassesTheCCIndex · service 의 TestSessionMarkWritesSurviveTheCCIndex.
-- ★ 진행 화면의 「끝난 대화의 연결할 카드 미확인」 읽기(store 의 EndedUnlinkedSessions - 창(2시간) 밖으로 나간 세션의 미확인 창(7일) 안
--   표지)가 event_unlinked_by_project 를 탄다: (프로젝트, 시각 하한) 범위다. (project, kind, id) 범위는 그 프로젝트의 미확인 이력 전부를,
--   (kind, at) 범위는 남의 프로젝트의 창까지 훑는다. 계획 시험: store 의 planUnlinkedByProject.
-- ★ 카드 상세의 「답 엇갈림」 읽기(store 의 AnswerFactsOf - 카드의 차례 진입 뒤 마지막 item.answer_conflict)가 event_answer_conflict_by_item 을
--   탄다. 042 · 044 와 같은 꼴이다.
-- ★ 내림(45 → 44)은 기록을 잃지 않는다 - 44 는 이 표지를 읽지 않고, 엇갈림 기록은 그대로 남는다(색인만 걷힌다).
-- ★ 트랜잭션 안에서 소유 역할로 돈다. 문장 꼴은 pg.IndexOnly 가 받는 꼴(`CREATE INDEX <이름> ON …`)이어야 한다.

CREATE INDEX event_session_mark_by_session ON event(session_id, kind, md5(payload::json ->> 'cc'), id) WHERE kind IN ('session.ask_mark', 'session.unlinked', 'session.human', 'session.prompt_head');
CREATE INDEX event_answer_conflict_by_item ON event(project, (payload::json ->> 'item'), id) WHERE kind = 'item.answer_conflict';
CREATE INDEX event_unlinked_by_project ON event(project, at) WHERE kind = 'session.unlinked';
