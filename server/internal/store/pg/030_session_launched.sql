-- 030 · 세션의 띄움 기록 (schema_version 29 → 30). 기존 표에 NULL 칸만 더한다 - 채움이 없고 기존 행은 모두 NULL 이다.
--
-- ★ 사람이 보드에서 맡긴 일(status:human-ask)의 받는 계정은 「24시간 안에 그 갈래에서 조정 세션을 띄운 계정」이다(judge.NotifyRecipients).
--   그 「띄운」의 근거가 이 칸 셋이다: SessionStart 훅의 세션 열기(신규 · 재개 둘 다)가 띄움 관측(attended)을 실어 **성공했을 때** 그
--   열기 Tx 안에서 덮는다(store 의 Tx.MarkLaunched). 관측 없는 열기(MCP · CLI) · 받는 곳 소켓 등록 · 신호(seen_at)는 띄움이 아니다.
--   ▸ launched_at 은 마지막으로 띄운(열었거나 이어 연) 시각, launched_rel 은 그때의 띄운 자리(026 의 launch_rel 과 같은 꼴 - 정규형이
--     아니면 NULL 이다), launched_attended 는 그때 사람이 연 세션이었나다.
--   ▸ 026 의 launch_rel · attended 와 따로 두는 까닭: 그 둘은 받는 곳 소켓을 분류하는 관측이라 받는 곳 적기 하나가 쓴다(소켓이 없는
--     세션은 비어 있다). 띄움은 소켓과 무관한 사실이다 - 한 칸에 두 쓰는 자리를 두면 한쪽이 다른 쪽의 뜻을 덮는다.
--   ▸ 이 판 앞의 이력(launched_at 이 빈 세션)은 띄운 세션으로 세지 않는다 - 열린 시각은 있어도 그때의 관측이 없다.
-- ★ (project, launched_at) 부분 색인은 받는 계정 읽기가 탄다(사람의 새 카드 하나마다, 전역 쓰기 잠금 안).
--
-- ★ 기존 표에 NULL 칸만 더한 증분이다(pg.NewColumnsOnly - 닫힌 꼴). 내림은 칸이 모두 NULL 일 때만 선다(026 과 같은 규칙) - 띄움 기록이
--   하나라도 있으면 되살릴 길이 없어 거절한다.
-- ★ 트랜잭션 안에서 소유 역할로 돈다. 문장 꼴은 pg.NewColumnsOnly 가 받는 닫힌 목록 안이어야 한다(그 함수의 ★).

ALTER TABLE session ADD COLUMN launched_at text
  CONSTRAINT session_launched_at_shape CHECK (launched_at IS NULL OR launched_at ~ '^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}\.[0-9]{6}Z$');

ALTER TABLE session ADD COLUMN launched_rel text
  CONSTRAINT session_launched_rel_shape CHECK (launched_rel IS NULL OR launched_rel ~ '^([^/[:cntrl:]]+(/[^/[:cntrl:]]+)*)?$');

ALTER TABLE session ADD COLUMN launched_attended boolean;

CREATE INDEX session_launched ON session(project, launched_at) WHERE launched_at IS NOT NULL;
