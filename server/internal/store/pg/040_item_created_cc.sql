-- 040 · 카드를 만든 대화 · 후속이 물려받은 띄운 대화 (schema_version 39 → 40). 기존 표에 NULL 칸만 더한다 - 채움이 없고 기존 행은 모두
-- NULL 이다.
--
-- ★ item.created_cc 는 카드를 만든 세션(created_session)이 그 카드를 만든 순간 그 세션 행의 cc 다(등록과 같은 Tx). 사람 차례 진입의
--   물은 대화 사다리(DESIGN 「받는 세션 사다리」 - 쓴 대화 → 앞 차례의 물은 대화 → 띄운 대화 → 만든 대화)의 마지막 칸이다 - 보드 옮기기
--   같은 세션 없는 쓰기가 들인 차례도 카드를 만든 조정 대화가 받는다. 그 사이 만든 세션 행이 /clear 로 rekey 돼도 지금 cc 로 바뀌지
--   않는다. NULL 은 이 판 앞에 만든 카드 · 세션 없이 만든 카드다(사다리가 그 칸을 건너뛴다 - 지금 cc 로 짓지 않는다).
-- ★ item.inherited_by · inherited_cc 는 후속 카드가 원래 카드(마무리한 항목)에서 물려받은 띄운 대화다(원래 카드의 dispatched_by ·
--   dispatched_cc 를 finish 의 후속 생성 Tx 에서 그대로). 사다리의 띄운 대화 칸이 그 카드 자신의 띄운 세션이 없을 때 이것을 쓴다 - 독립
--   cc 무인 작업자의 후속은 쓴 · 만든 대화가 모두 작업자라 이것 없이는 받을 대화가 없다. dispatched_by 와 따로 두는 까닭: 그 칸은
--   「status:running 을 단 세션」이라 진행 현황 · 칸반의 작업 중 사용자가 읽는다 - 띄우지 않은 후속을 거기 올리지 않는다. 사다리 힌트라
--   세션 참조(FK)가 아니다 - 가리키는 세션 행이 지워지면 그 칸을 건너뛴다.
--
-- ★ item.dispatched_mark 는 카드를 띄운 쓰기(dispatched_by 를 정하는 쓰기 - status:running 을 새로 단 쓰기 · 등록)마다 새로 정하는 표지다(같은
--   Tx, 서버 발급 id). 같은 대화가 다시 띄워도 바뀐다. 사람 차례 진입 · 넘기기 기록이 그 순간 값을 싣고, 다음 차례가 그 사이 카드를 실제로
--   다시 띄웠는지를 이 값의 같음으로 잰다(judge.PreviousStands - 시각 비교가 아니다). 띄운 세션 행이 지워져 dispatched_by 가 비어도 안 바뀐다.
--   NULL 은 이 판 앞에 띄웠거나 띄운 적 없는 카드다.
-- ★ 기존 표에 NULL 칸만 더한 증분이다(pg.NewColumnsOnly - 닫힌 꼴). 쓸 때 정한 묶음이라 내림은 값이 있어도 칸째 지운다(store 의
--   downVolatileColumns - 값을 세지도 비우지도 않는다) - 39 는 그 칸을 읽지 않는다. 다시 올리면 네 칸은 모두 NULL 이다: 그 사이 다음 차례가
--   아직 없던 카드는 만든 대화 · 물려받은 띄운 대화 칸을 잃어 다음 진입이 남은 칸(쓴 · 앞 차례 · 띄운 대화)으로만 정해진다. 띄움 표지가 비면
--   기록에 실린 표지와 달라 다음 진입의 앞 차례 칸이 서지 않는다(띄운 대화가 받는다 - 보수 쪽). 이미 적힌 진입
--   기록의 물은 세션은 payload 에 있어 바뀌지 않는다.
-- ★ 올림 · 내림 모두 item 에 ACCESS EXCLUSIVE 를 잡는다(칸 더하기 · 지우기는 카탈로그만 바꿔 쥐는 시간은 짧다). 잡기 전에는 그 표를 읽는
--   긴 트랜잭션 뒤에서 기다리고, 기다리는 동안 뒤에 온 읽기도 줄을 선다. 기다림의 상한은 실행기 연결의 lock_timeout 이다 - 넘으면 그 단이
--   되감기고 판은 그대로다(다시 돌린다).
-- ★ 트랜잭션 안에서 소유 역할로 돈다. 문장 꼴은 pg.NewColumnsOnly 가 받는 닫힌 목록 안이어야 한다(그 함수의 ★).

ALTER TABLE item ADD COLUMN created_cc text;

ALTER TABLE item ADD COLUMN inherited_by text;

ALTER TABLE item ADD COLUMN inherited_cc text;

ALTER TABLE item ADD COLUMN dispatched_mark text;
