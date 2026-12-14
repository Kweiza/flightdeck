-- 046 · 대화 창의 증표 · 방문 세대 · 끝 표지, 살아 있는 선점을 세션으로 찾는 색인 (schema_version 45 → 46). 새 표 넷과 기존 표 claim 의
-- 색인 하나만 더한다 - 기존 표 · 칸 · 행은 그대로다.
--
-- ★ 창(window)은 하네스 프로세스 하나다. 식별(window_id)은 기기가 짓는 신고값이라 그것만으로는 그 창이 보낸 요청인지 증명되지 않는다. 그래서
--   서버가 그 창의 **첫** 띄움(SessionStart - 띄움 관측을 실은 기기 토큰 주체의 세션 열기)에 증표를 발급하고 원장에는 그 sha256 만 둔다
--   (conversation_window.cred_sha). 같은 창의 다음 띄움은 증표로 창을 증명해야 그 창의 방문으로 적힌다. 창 행이 있는데 증표가 없거나 틀리면
--   그 창을 **폐기**한다(cred_sha NULL · revoked_seq · revoked_at) - 같은 창 식별을 다시 내는 것만으로는 발급도 복구도 안 된다. 창 행이 없을
--   때만 발급한다(행이 없는 창은 방문 이력도 없다 - 방문은 창과 함께 지워진다).
-- ★ 정리 기준은 둘이다. 창 행은 30일 동안 아무 띄움도 없을 때(touched_at - 폐기된 창도 쓰이는 동안은 닿는다) 그 방문과 함께 지운다 - 쓰이는
--   폐기 창이 정리돼 새 증표를 받지 않게. 폐기된 창의 **방문**은 폐기 시각(revoked_at)에서 30일 뒤 지운다(창 행은 남는다) - 폐기된 창은 다시
--   증명되지 않아 폐기 직전의 열린 방문이 닫힐 길이 없으므로, 창 행 보존을 따르면 그 방문이 그 창이 쓰이는 동안 내내 남는다.
-- ★ 방문(conversation_visit)은 한 창에서 한 대화(cc)가 지금 대화인 구간이다. 같은 대화의 compact · 재개는 방문을 잇고, 대화가 바뀌면 앞 방문을
--   닫고(left_seq) 새 방문을 연다 - 떠났다 돌아오면 새 방문이다. 창을 증명하지 못한 띄움은 **증명 안 된 방문**(window_id NULL - 닫히지 않는다)
--   한 행이다: 그 대화의 이전 자격을 무효화한다. 창마다 열린 방문은 하나다(conversation_visit_open - 코드 버그가 둘을 만들면 커밋이 실패한다).
-- ★ 순서는 순번(seq)으로만 잰다: conversation_clock 의 한 행 카운터를 **쓰기 잠금 안에서** 하나 올려 얻는다(전역 쓰기 잠금이라 순번 순서 =
--   커밋 순서). 방문 진입 · 떠남 · 창 폐기 · 떠난 뒤 신호(last_signal_seq - 최신 방문이 닫힌 대화의 신호) · 끝 표지가 순번을 받는다.
--   *_at 칸은 표시 · 정리 전용이다 - 권한 판정에 안 들어간다(active_at - 열린 방문의 마지막 신호 - 은 30일 정리가 살아 있는 대화를 가르는
--   재료다). 카운터 행은 이 증분이 넣지 않는다: 첫 순번 발급이 원장 시계의 마이크로초에서
--   세운다(store 의 clockNext) - 내림 왕복으로 비운 뒤에도 순번이 옛 값(기기 파일 · 사건에 남은 방문 번호)보다 작아지지 않는다.
-- ★ 끝 표지(conversation_end)는 그 방문의 끝 관측(종료 훅 · 하네스 프로세스 사라짐)이다. 표시 · 계측 전용이고 넘겨받을 자격에 안 들어간다.
--   seq 는 같은 방문의 창 떠남(left_seq)과 어느 쪽이 먼저 적혔나를 가르는 순번이다.
-- ★ 넷 다 생존 표다 - 내림은 행이 있어도 비우고 내린다(store 의 downVolatileTables). 비면 모든 대화가 「창 기록 없음」이고 넘겨받기는 거절
--   쪽이다(다음 띄움 둘이 다시 채운다). 기계가 지워지면 함께 지워진다(ON DELETE CASCADE).
-- ★ claim_live_by_session 은 세션 카드의 살아 있는 선점 셈(rekey · 카드 닫기 관문 · 형제 카드의 선점 읽기)이 탄다. 전역 쓰기 잠금 안의 질의라
--   항목 수에 비례해 훑지 않게 살아 있는 행만 담는다. 내림은 이 색인을 지운다(기록을 잃지 않는다).
--
-- ★ 이관 밖 새 표와 기존 표의 색인만 더한 증분이다(pg.AdditionOf 의 새 표 갈래). 판 범위의 위쪽(pg.ImportCeiling)이 이 판까지 오른다.
-- ★ 트랜잭션 안에서 소유 역할로 돈다. 문장 꼴은 pg.NewTablesOnly 가 받는 닫힌 목록과 기존 표의 `CREATE INDEX <이름> ON <표>(…)` 이어야 한다.

CREATE TABLE conversation_clock (
  id bigint PRIMARY KEY CHECK (id = 1),
  n  bigint NOT NULL CHECK (n >= 1)
);

CREATE TABLE conversation_window (
  machine_id  text NOT NULL REFERENCES machine(id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE,
  window_id   text NOT NULL CHECK (window_id ~ '^w[0-9a-f]{16}$'),
  cred_sha    text CHECK (cred_sha IS NULL OR cred_sha ~ '^[0-9a-f]{64}$'),
  revoked_seq bigint CHECK (revoked_seq IS NULL OR revoked_seq >= 1),
  revoked_at  text CHECK (revoked_at IS NULL OR revoked_at ~ '^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}\.[0-9]{6}Z$'),
  touched_at  text NOT NULL CHECK (touched_at ~ '^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}\.[0-9]{6}Z$'),
  CHECK ((cred_sha IS NULL) = (revoked_seq IS NOT NULL)),
  CHECK ((revoked_seq IS NULL) = (revoked_at IS NULL)),
  PRIMARY KEY (machine_id, window_id)
);

CREATE INDEX conversation_window_by_touched ON conversation_window (touched_at);
-- 폐기된 창의 방문 정리(revoked_at - 폐기 시각 기준)가 탄다. 창 행 보존(touched_at - 쓰이는 동안 폐기 상태 유지)과 따로 잰다.
CREATE INDEX conversation_window_revoked ON conversation_window (revoked_at) WHERE revoked_at IS NOT NULL;

CREATE TABLE conversation_visit (
  machine_id      text NOT NULL REFERENCES machine(id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE,
  entered_seq     bigint NOT NULL CHECK (entered_seq >= 1),
  window_id       text CHECK (window_id IS NULL OR window_id ~ '^w[0-9a-f]{16}$'),
  cc_session_id   text NOT NULL CHECK (cc_session_id <> ''),
  left_seq        bigint CHECK (left_seq IS NULL OR left_seq > entered_seq),
  last_signal_seq bigint CHECK (last_signal_seq IS NULL OR (left_seq IS NOT NULL AND last_signal_seq > left_seq)),
  entered_at      text NOT NULL CHECK (entered_at ~ '^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}\.[0-9]{6}Z$'),
  left_at         text CHECK (left_at IS NULL OR left_at ~ '^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}\.[0-9]{6}Z$'),
  -- 떠난 뒤 신호의 시각(표시 · 계측 전용 - 넘겨받기 판단 본문과 거짓 막힘 계측이 읽는다). 판정은 last_signal_seq 만 본다.
  last_signal_at  text CHECK (last_signal_at IS NULL OR last_signal_at ~ '^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}\.[0-9]{6}Z$'),
  -- 열린 방문의 마지막 신호 활동 시각(정리 전용 - 30일 정리가 마지막 띄움이 아니라 마지막 활동으로 잰다. 한 시간 넘게 낡았을 때만 다시 적는다).
  active_at       text CHECK (active_at IS NULL OR active_at ~ '^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}\.[0-9]{6}Z$'),
  CHECK (window_id IS NOT NULL OR left_seq IS NULL),
  CHECK ((left_seq IS NULL) = (left_at IS NULL)),
  CHECK ((last_signal_seq IS NULL) = (last_signal_at IS NULL)),
  PRIMARY KEY (machine_id, entered_seq),
  FOREIGN KEY (machine_id, window_id) REFERENCES conversation_window(machine_id, window_id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE
);

CREATE INDEX conversation_visit_by_cc ON conversation_visit (machine_id, cc_session_id, entered_seq);
-- 창 하나의 방문 전부(닫힌 것 포함) - 정리가 지울 대화를 고르는 읽기와 창 행 삭제의 cascade 가 탄다. 열린 방문만 담은 부분 UNIQUE 로는 못 탄다.
CREATE INDEX conversation_visit_by_window ON conversation_visit (machine_id, window_id, entered_seq);
CREATE UNIQUE INDEX conversation_visit_open ON conversation_visit (machine_id, window_id) WHERE window_id IS NOT NULL AND left_seq IS NULL;
CREATE INDEX conversation_visit_unproven ON conversation_visit (entered_at) WHERE window_id IS NULL;

CREATE TABLE conversation_end (
  machine_id  text NOT NULL,
  entered_seq bigint NOT NULL,
  how         text NOT NULL CHECK (how IN ('session_end', 'process_gone')),
  reason      text CHECK (reason IS NULL OR (octet_length(reason) BETWEEN 1 AND 64)),
  seq         bigint NOT NULL CHECK (seq >= 1),
  ended_at    text NOT NULL CHECK (ended_at ~ '^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}\.[0-9]{6}Z$'),
  PRIMARY KEY (machine_id, entered_seq, how),
  FOREIGN KEY (machine_id, entered_seq) REFERENCES conversation_visit(machine_id, entered_seq) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE
);

GRANT SELECT, INSERT, UPDATE, DELETE ON conversation_clock, conversation_window, conversation_visit, conversation_end TO fd_app;

CREATE INDEX claim_live_by_session ON claim(session_id, project, item_id) WHERE released_at IS NULL;
