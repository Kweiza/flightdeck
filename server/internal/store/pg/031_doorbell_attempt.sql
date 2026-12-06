-- 031 · 원장 초인종의 기기 점유 · 기기 세션 관측 · 시도 원장 (schema_version 30 → 31). 새 표 셋만 더한다 - 기존 표 · 칸 · 행은 그대로다.
--
-- ★ device_report 는 기기 하나의 점유다(fd agent 한 실행이 그 기기의 세션 목록을 서버에 맡긴 상태). 쓰는 자리는 세션 목록 PUT 하나다.
--   ▸ agent_id 는 상태 폴더의 agent id, run_id 는 그 실행의 차지 키(둘 다 128비트 무작위 32 hex)다. gen 은 서버가 내는 점유 세대로,
--     차지(gen 0 요청)가 새 실행을 받을 때마다 오른다 - 시도의 임대(holder_gen)와 보고 · 조회의 (agent, gen)이 이 값과 맞아야 한다.
--   ▸ seq · body_sha 는 같은 세대 안의 마지막 목록 번호와 그 본문 지문이다(같은 번호의 재전송은 같은 본문이어야 한다).
--   ▸ reported_at 은 마지막으로 목록을 받아들인 서버 시각이다(다른 실행의 차지를 거절하는 창의 기준).
-- ★ device_session 은 그 기기가 맡긴 세션 하나의 관측이다. 목록 PUT 이 기기 집합을 통째로 갈아 끼운다.
--   ▸ reg 는 등록 지문(기기 소금으로 감은 cc · 소켓 객체, 16 hex)이다 - 소켓 경로 · 모드는 원장에 없다.
--   ▸ (obs_gen, obs) 는 관측 열쇠다: 실제 관측(무쓰기 connect 성공)마다 오르고, observed_at 은 그 열쇠가 오른 서버 시각이다 - 같은
--     열쇠의 재전송(캐시)은 observed_at 을 안 올리므로 생존 창을 늘리지 못한다.
--   ▸ launch_rel · attended 는 그 세션 등록의 띄운 자리 · 사람이 연 세션 관측이다(026 의 session 칸과 같은 꼴 - 라우팅 힌트이지 권한
--     근거가 아니다).
--   ▸ 두 생존 표는 기기 · 세션이 지워지면 함께 지워진다(ON DELETE CASCADE). 내림은 행이 있어도 지운다 - 다음 목록 PUT 이 다시 채운다.
--   ▸ 세션 열쇠 색인(device_session_by_session)은 세션 행이 지워질 때의 CASCADE 와 세션 id 로 찾는 읽기(후보 · 주인)가 쓴다. 관측
--     시각 색인은 두지 않는다 - 후보 읽기는 세션 · 기기 열쇠로 좁힌 뒤 생존 창을 거른다.
-- ★ notification_attempt 는 (알림, 받는 계정) 하나를 세션 하나에 울리려는 시도다. 쓰는 자리는 계획 Tx(새 시도 · 재임대 · 끝내기 ·
--   skipped)와 시도 결과 보고 Tx 둘이다(store 의 Tx.PlanAttempts · Tx.SettleAttempts).
--   ▸ round 는 회차(첫 울림이 1), rung 은 사다리 칸(1~5)이다. 9 는 구조 상한이고 회차 수의 규칙은 서버 판정에 있다.
--   ▸ session_id · machine_id 는 고른 세션과 그 기기의 기록 칸이다 - FK 가 없다(actor_session 과 같은 규율: 세션 · 기기 행이 지워져도
--     시도 기록은 대상이 남는 동안 남는다).
--   ▸ (lease, holder_gen, leased_at, expires_at) 은 임대다. 같은 id 를 다시 내면 lease 가 오르고 holder_gen 은 그때 그 기기의 점유
--     세대다(점유 세대처럼 1 부터 - obs_gen 도 같다). 보고는 (holder_gen, lease) 가 맞을 때만 그 행을 바꾼다 - 옛 세대 · 옛 임대의 보고는 새 임대를 못 바꾼다.
--   ▸ outcome NULL 이 planned(임대 중)다. 끝값과 settled_at(서버가 끝값을 정한 서버 시각)은 짝이다. why 는 끝값의 까닭이다(허용
--     목록은 서버 판정 judge.RingWhy).
--   ▸ (알림, 계정, 회차, 세션)은 한 번이다(UNIQUE) - 같은 회차 같은 세션에 두 시도를 내지 않는다.
--   ▸ id 는 identity 다. 기기가 로컬 기록의 열쇠로 쓰므로 되감기면 옛 기록이 새 시도를 가리킨다 - 내림은 표가 비고 번호를 한 번도
--     낸 적이 없을 때만 선다(store 의 downRefusal 이 identity 시퀀스의 is_called 를 잰다).
--   ▸ 시도는 대상이 지워지면 함께 지워진다(ON DELETE CASCADE). fd move 는 대상의 좌표만 바꾸므로 시도 행은 그대로다.
--
-- ★ 이관 밖 새 표만 더한 증분이다(pg.NewTablesOnly). 그래서 판 범위의 위쪽(pg.ImportCeiling)이 이 판까지 오른다: SQLite 원본에
--   없는 표라 옮기지 않고, 대조는 판 31 대상에서 세 표가 있고 비었는지를 잰다.
-- ★ 수 칸은 bigint 하나다(이관 카탈로그의 칸 종류 - text · bigint · boolean). 범위는 CHECK 가 맨다.
-- ★ 트랜잭션 안에서 소유 역할로 돈다. 문장 꼴은 pg.NewTablesOnly 가 받는 닫힌 목록 안이어야 한다(그 함수의 ★).

CREATE TABLE device_report (
  machine_id  text   NOT NULL PRIMARY KEY REFERENCES machine(id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE,
  agent_id    text   NOT NULL CHECK (agent_id ~ '^[0-9a-f]{32}$'),
  run_id      text   NOT NULL CHECK (run_id ~ '^[0-9a-f]{32}$'),
  gen         bigint NOT NULL CHECK (gen >= 1),
  seq         bigint NOT NULL CHECK (seq >= 1),
  body_sha    text   NOT NULL,
  reported_at text   NOT NULL
);

CREATE TABLE device_session (
  machine_id  text    NOT NULL REFERENCES machine(id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE,
  session_id  text    NOT NULL REFERENCES session(id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE,
  reg         text    NOT NULL CHECK (reg ~ '^[0-9a-f]{16}$'),
  launch_rel  text,
  attended    boolean,
  obs_gen     bigint  NOT NULL CHECK (obs_gen >= 1),
  obs         bigint  NOT NULL CHECK (obs >= 1),
  observed_at text    NOT NULL,
  PRIMARY KEY (machine_id, session_id),
  CONSTRAINT device_session_launch_rel_shape CHECK (launch_rel IS NULL OR launch_rel ~ '^([^/[:cntrl:]]+(/[^/[:cntrl:]]+)*)?$')
);

CREATE INDEX device_session_by_session ON device_session(session_id);

CREATE TABLE notification_attempt (
  id              bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  notification_id bigint NOT NULL,
  account_id      text   NOT NULL,
  round           bigint NOT NULL CHECK (round BETWEEN 1 AND 9),
  rung            bigint NOT NULL CHECK (rung BETWEEN 1 AND 5),
  session_id      text   NOT NULL,
  machine_id      text   NOT NULL,
  chosen_at       text   NOT NULL,
  lease           bigint NOT NULL CHECK (lease >= 1),
  holder_gen      bigint NOT NULL CHECK (holder_gen >= 1),
  leased_at       text   NOT NULL,
  expires_at      text   NOT NULL,
  outcome         text   CHECK (outcome IN ('delivered', 'unknown', 'failed', 'expired', 'skipped')),
  why             text   CHECK (why ~ '^[a-z_]{1,32}$'),
  settled_at      text,
  CONSTRAINT notification_attempt_settled_pair CHECK ((outcome IS NULL) = (settled_at IS NULL)),
  CONSTRAINT notification_attempt_once UNIQUE (notification_id, account_id, round, session_id),
  FOREIGN KEY (notification_id, account_id) REFERENCES notification_target(notification_id, account_id) ON DELETE CASCADE
    DEFERRABLE INITIALLY IMMEDIATE
);

CREATE INDEX notification_attempt_pending ON notification_attempt(machine_id, id) WHERE outcome IS NULL;

CREATE INDEX notification_attempt_by_pair ON notification_attempt(notification_id, account_id, round);

GRANT SELECT, INSERT, UPDATE, DELETE ON device_report, device_session, notification_attempt TO fd_app;
