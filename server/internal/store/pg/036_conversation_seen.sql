-- 036 · 대화 관측 보존 (schema_version 35 → 36). 새 표 하나만 더한다 - 기존 표 · 칸 · 행은 그대로다.
--
-- ★ conversation_seen 은 대화 하나(기계, cc)의 마지막 관측 시각이다. 물은 차례 관문(DESIGN 「처리 자격 관문」)의 「물은 대화가 살아
--   있나」가 이 행 하나만 읽는다 - 받는 곳 목록(device_session)은 기기의 다음 전체 보고에서 빠진 세션의 행을 곧바로 지우고(유예가 없다),
--   신호 표(signal)는 세션 행에 묶여 /clear 뒤의 rekey 가 옛 대화의 신호를 새 대화의 것으로 바꿔 보인다. 그래서 관측을 그 순간의 대화
--   열쇠로 따로 남긴다.
--   ▸ signal_at 은 그 대화의 마지막 prompt · tool · mcp 신호(서버 시각)다. commit · push 는 워크트리의 일이라 안 넣는다.
--   ▸ device_at 은 그 대화의 마지막 기기 관측 오름(device_session.observed_at 이 오른 서버 시각)이다.
--   ▸ 두 칸은 쓰는 순간 세션 행의 (machine_id, cc_session_id)로 적고(원래 쓰기와 같은 Tx), 뒤로 되돌리지 않는다(더 늦은 시각만 덮는다).
--   ▸ 세션 done · 목록에서 빠짐 · rekey 는 이 행을 안 건드린다. 기계가 지워질 때만 함께 지워진다(ON DELETE CASCADE).
-- ★ 생존 표다 - 내림은 행이 있어도 비우고 내린다(store 의 downVolatileTables). 비면 판정은 「관측 없음」(열린 쪽)이고 다음 신호가 다시
--   채운다. 칸 종류는 text 뿐이다(이관 카탈로그의 칸 종류).
--
-- ★ 이관 밖 새 표만 더한 증분이다(pg.NewTablesOnly). 판 범위의 위쪽(pg.ImportCeiling)이 이 판까지 오른다.
-- ★ 트랜잭션 안에서 소유 역할로 돈다. 문장 꼴은 pg.NewTablesOnly 가 받는 닫힌 목록 안이어야 한다(그 함수의 ★).

CREATE TABLE conversation_seen (
  machine_id    text NOT NULL REFERENCES machine(id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE,
  cc_session_id text NOT NULL CHECK (cc_session_id <> ''),
  signal_at     text CHECK (signal_at IS NULL OR signal_at ~ '^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}\.[0-9]{6}Z$'),
  device_at     text CHECK (device_at IS NULL OR device_at ~ '^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}\.[0-9]{6}Z$'),
  PRIMARY KEY (machine_id, cc_session_id),
  CHECK (signal_at IS NOT NULL OR device_at IS NOT NULL)
);

GRANT SELECT, INSERT, UPDATE, DELETE ON conversation_seen TO fd_app;
