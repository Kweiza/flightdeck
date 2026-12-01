-- flightdeck SQLite 원장 판 22 고정본. 손으로 고치지 마라 - 만든 시험: internal/service/sqlite_v22_fixture_test.go
PRAGMA foreign_keys=OFF;
BEGIN;
CREATE TABLE account (
  id            TEXT NOT NULL PRIMARY KEY,
  login         TEXT NOT NULL CHECK (login <> ''),
  display_name  TEXT NOT NULL,
  email         TEXT,
  role          TEXT NOT NULL CHECK (role IN ('member','admin')),
  password_hash TEXT,                     -- argon2id. NULL 은 「로그인할 수 없다」(재설정 링크로만 단다, 머리말)
  created_at    TEXT NOT NULL,
  disabled_at   TEXT,
  UNIQUE (login)
);
INSERT INTO "account"(rowid,"id","login","display_name","email","role","password_hash","created_at","disabled_at") VALUES(1,'01M8S58BNS7749FWY5HH9P3SPD','fx-admin','고정본 관리자',NULL,'admin',NULL,'2026-11-30T09:00:00.000000Z',NULL);
INSERT INTO "account"(rowid,"id","login","display_name","email","role","password_hash","created_at","disabled_at") VALUES(2,'01M8S58BPJYV5B65RVDG4J5HRQ','fx-member','고정본 회원',NULL,'member','$argon2id$v=19$m=19456,t=2,p=1$Xv+57kzZBwnnL2Jqf00xkA$zaj2VUJ4Rd+NKLCEqZ0WKiBSNGWaJ+TKoXUJFlPGFDI','2026-11-30T09:00:00.000000Z',NULL);
CREATE TABLE change_set (
  project     TEXT NOT NULL REFERENCES project(id),
  base_sha    TEXT NOT NULL,
  head_sha    TEXT NOT NULL,
  paths       TEXT NOT NULL,           -- JSON 배열
  computed_at TEXT NOT NULL,
  PRIMARY KEY (project, base_sha, head_sha)
);
INSERT INTO "change_set"(rowid,"project","base_sha","head_sha","paths","computed_at") VALUES(1,'bench','0123456789abcdef0123456789abcdef01234567','0123456789abcdef0123456789abcdef01234567','[]','2026-12-01T15:58:27.497853Z');
CREATE TABLE claim (
  project      TEXT NOT NULL,
  item_id      TEXT NOT NULL,
  session_id   TEXT NOT NULL REFERENCES session(id),
  at           TEXT NOT NULL,
  released_at  TEXT,
  force_reason TEXT,                   -- 남의 선점을 뺏었다면 사유 필수(아래 CHECK)
  PRIMARY KEY (project, item_id),
  FOREIGN KEY (project, item_id) REFERENCES item(project, id) ON DELETE CASCADE
);
INSERT INTO "claim"(rowid,"project","item_id","session_id","at","released_at","force_reason") VALUES(1,'bench','fx-alpha','01M8S58BN55JJ9T3V6ZVR3PCGN','2026-12-01T15:58:27.498999Z','2026-12-01T15:58:27.503747Z',NULL);
INSERT INTO "claim"(rowid,"project","item_id","session_id","at","released_at","force_reason") VALUES(2,'bench','fx-beta','01M8S58BN60ZBM1079HV207JZF','2026-12-01T15:58:27.505656Z','2026-12-01T15:58:27.507203Z',NULL);
CREATE TABLE counter (
  project TEXT NOT NULL REFERENCES project(id),
  name    TEXT NOT NULL,
  value   INTEGER NOT NULL DEFAULT 0,
  PRIMARY KEY (project, name)
);
INSERT INTO "counter"(rowid,"project","name","value") VALUES(1,'bench','fixture-seq',2);
CREATE TABLE device_code (
  code_hash      TEXT NOT NULL PRIMARY KEY,
  user_code      TEXT NOT NULL,
  machine_hint   TEXT,                    -- 클라이언트가 보낸 옛 machine-id(같은 계정일 때만 그 행에 토큰을 단다). FK 가 없다
  requested_name TEXT NOT NULL,
  requested_ip   TEXT NOT NULL,
  requested_at   TEXT NOT NULL,
  invite_id      TEXT REFERENCES invite(id),   -- 초대 가입 흐름에서 만든 것만. 자동 승인은 이 초대에만 듣는다
  expires_at     TEXT NOT NULL,
  approved_by    TEXT REFERENCES account(id),
  approved_at    TEXT,
  issued_machine TEXT REFERENCES machine(id),
  UNIQUE (user_code),
  CHECK ((approved_by IS NULL) = (approved_at IS NULL)),
  CHECK (issued_machine IS NULL OR approved_by IS NOT NULL)
);
INSERT INTO "device_code"(rowid,"code_hash","user_code","machine_hint","requested_name","requested_ip","requested_at","invite_id","expires_at","approved_by","approved_at","issued_machine") VALUES(1,'2744494bb043da2f96803073d51af898841adca8193b7d2a788489b3c48844f1','SCCS-KTQZ',NULL,'fixture-device','192.0.2.0','2026-11-30T09:00:00.000000Z','01M8S58BNTP0MY6K5CQAD07RPT','2026-11-30T09:10:00.000000Z','01M8S58BPJYV5B65RVDG4J5HRQ','2026-11-30T09:00:00.000000Z',NULL);
INSERT INTO "device_code"(rowid,"code_hash","user_code","machine_hint","requested_name","requested_ip","requested_at","invite_id","expires_at","approved_by","approved_at","issued_machine") VALUES(2,'e41707751d185e355a12f3261605e0ff7b96b209ba9b3c29410257ffe2a70e28','HVWD-TGWJ',NULL,'fixture-pending','192.0.2.1','2026-11-30T09:00:00.000000Z',NULL,'2026-11-30T09:10:00.000000Z',NULL,NULL,NULL);
CREATE TABLE event (
  id         INTEGER PRIMARY KEY AUTOINCREMENT,
  at         TEXT NOT NULL,
  project    TEXT,
  session_id TEXT,
  kind       TEXT NOT NULL,
  payload    TEXT NOT NULL DEFAULT '{}'
);
INSERT INTO "event"("id","at","project","session_id","kind","payload") VALUES(1,'2026-12-01T15:58:27.493582Z','bench',NULL,'session.open','{"cc_session":"cc-fixture-00","machine":"fixture-m","tx":"committed","worktree":"/srv/fd-fixture/wt-00"}');
INSERT INTO "event"("id","at","project","session_id","kind","payload") VALUES(2,'2026-12-01T15:58:27.494833Z','bench',NULL,'session.open','{"cc_session":"cc-fixture-01","machine":"fixture-m","tx":"committed","worktree":"/srv/fd-fixture/wt-01"}');
INSERT INTO "event"("id","at","project","session_id","kind","payload") VALUES(3,'2026-12-01T15:58:27.495503Z','bench','01M8S58BN55JJ9T3V6ZVR3PCGN','item.add','{"after":0,"item":"fx-alpha","paths":1,"tx":"committed"}');
INSERT INTO "event"("id","at","project","session_id","kind","payload") VALUES(4,'2026-12-01T15:58:27.496231Z','bench','01M8S58BN55JJ9T3V6ZVR3PCGN','item.add','{"after":0,"item":"fx-beta","paths":1,"tx":"committed"}');
INSERT INTO "event"("id","at","project","session_id","kind","payload") VALUES(5,'2026-12-01T15:58:27.496890Z','bench','01M8S58BN55JJ9T3V6ZVR3PCGN','item.add','{"after":1,"item":"fx-gamma","paths":1,"tx":"committed"}');
INSERT INTO "event"("id","at","project","session_id","kind","payload") VALUES(6,'2026-12-01T15:58:27.498630Z','bench','01M8S58BN60ZBM1079HV207JZF','item.pick','{"count":3,"picked":"fx-alpha","picked_count":2,"skipped":1}');
INSERT INTO "event"("id","at","project","session_id","kind","payload") VALUES(7,'2026-12-01T15:58:27.499691Z','bench','01M8S58BN55JJ9T3V6ZVR3PCGN','item.claim','{"dropped_paths":[],"item":"fx-alpha","outside":0,"overlaps":0,"paths":1,"tx":"committed"}');
INSERT INTO "event"("id","at","project","session_id","kind","payload") VALUES(8,'2026-12-01T15:58:27.500429Z','bench','01M8S58BN55JJ9T3V6ZVR3PCGN','judgment.note','{"bytes":42,"item":"fx-alpha","mode":"decision","tx":"committed"}');
INSERT INTO "event"("id","at","project","session_id","kind","payload") VALUES(9,'2026-12-01T15:58:27.501393Z','bench','01M8S58BN60ZBM1079HV207JZF','judgment.note','{"bytes":34,"item":"","mode":"ask","tx":"committed"}');
INSERT INTO "event"("id","at","project","session_id","kind","payload") VALUES(10,'2026-12-01T15:58:27.502500Z','bench','01M8S58BN55JJ9T3V6ZVR3PCGN','lane.land','{"mode":"acquire","resources":1,"tx":"committed"}');
INSERT INTO "event"("id","at","project","session_id","kind","payload") VALUES(11,'2026-12-01T15:58:27.502602Z','bench','01M8S58BN55JJ9T3V6ZVR3PCGN','lane.grant','{"resources":1,"row":1,"tx":"committed"}');
INSERT INTO "event"("id","at","project","session_id","kind","payload") VALUES(12,'2026-12-01T15:58:27.503149Z','bench','01M8S58BN55JJ9T3V6ZVR3PCGN','lane.report','{"bytes":16,"mode":"ok","tx":"committed"}');
INSERT INTO "event"("id","at","project","session_id","kind","payload") VALUES(13,'2026-12-01T15:58:27.504006Z','bench','01M8S58BN55JJ9T3V6ZVR3PCGN','item.finish','{"attempted":1,"bytes":47,"count":1,"item":"fx-alpha","linked":0,"mode":"done","tx":"committed"}');
INSERT INTO "event"("id","at","project","session_id","kind","payload") VALUES(14,'2026-12-01T15:58:27.504101Z','bench','01M8S58BN55JJ9T3V6ZVR3PCGN','item.followup_created','{"item":"fx-delta","tx":"committed","why":"이 마무리의 followups 로 만들었다 — 다음 마무리에서 이을 수 있다"}');
INSERT INTO "event"("id","at","project","session_id","kind","payload") VALUES(15,'2026-12-01T15:58:27.506584Z','bench','01M8S58BN60ZBM1079HV207JZF','item.claim','{"dropped_paths":[],"item":"fx-beta","outside":0,"overlaps":0,"paths":1,"tx":"committed"}');
INSERT INTO "event"("id","at","project","session_id","kind","payload") VALUES(16,'2026-12-01T15:58:27.507456Z','bench','01M8S58BN60ZBM1079HV207JZF','item.finish','{"attempted":0,"bytes":20,"count":0,"item":"fx-beta","linked":0,"mode":"dropped","tx":"committed"}');
INSERT INTO "event"("id","at","project","session_id","kind","payload") VALUES(17,'2026-12-01T15:58:27.508381Z','bench','01M8S58BN55JJ9T3V6ZVR3PCGN','item.label','{"after":["area:docs"],"before":[],"item":"fx-gamma","tx":"committed"}');
INSERT INTO "event"("id","at","project","session_id","kind","payload") VALUES(18,'2026-12-01T15:58:27.508918Z','bench','01M8S58BN55JJ9T3V6ZVR3PCGN','item.amend','{"changed":["title"],"item":"fx-gamma","reason":"제목을 고친다","rev":1,"tx":"committed"}');
INSERT INTO "event"("id","at","project","session_id","kind","payload") VALUES(19,'2026-12-01T15:58:27.509551Z','bench',NULL,'counter.alloc','{"count":1,"mode":"fixture-seq"}');
INSERT INTO "event"("id","at","project","session_id","kind","payload") VALUES(20,'2026-12-01T15:58:27.509993Z','bench',NULL,'counter.alloc','{"count":2,"mode":"fixture-seq"}');
INSERT INTO "event"("id","at","project","session_id","kind","payload") VALUES(21,'2026-12-01T15:58:27.510507Z','bench','01M8S58BN60ZBM1079HV207JZF','session.state','{"reason":"","state":"done","tx":"committed"}');
INSERT INTO "event"("id","at","project","session_id","kind","payload") VALUES(22,'2026-12-01T15:58:27.511002Z','gone',NULL,'session.open','{"cc_session":"cc-fixture-gone","machine":"fixture-m","tx":"committed","worktree":"/srv/fd-fixture/gone"}');
INSERT INTO "event"("id","at","project","session_id","kind","payload") VALUES(23,'2026-12-01T15:58:27.511592Z','gone','01M8S58BNP3DYF2NRJMP59PKTD','lane.land','{"mode":"acquire","resources":1,"tx":"committed"}');
INSERT INTO "event"("id","at","project","session_id","kind","payload") VALUES(24,'2026-12-01T15:58:27.511690Z','gone','01M8S58BNP3DYF2NRJMP59PKTD','lane.grant','{"resources":1,"row":2,"tx":"committed"}');
INSERT INTO "event"("id","at","project","session_id","kind","payload") VALUES(25,'2026-12-01T15:58:27.512189Z','gone','01M8S58BNP3DYF2NRJMP59PKTD','lane.report','{"bytes":13,"mode":"ok","tx":"committed"}');
INSERT INTO "event"("id","at","project","session_id","kind","payload") VALUES(26,'2026-12-01T15:58:27.513185Z','gone',NULL,'project.remove','{"project":"gone","tx":"committed"}');
INSERT INTO "event"("id","at","project","session_id","kind","payload") VALUES(27,'2026-12-01T15:58:27.513291Z','gone',NULL,'project.removed','{"actor":"anonymous","counts":{"change_set":0,"claim":0,"counter":0,"event":4,"item":0,"job":0,"judgment":0,"judgment_foreign":0,"landing_queue":1,"pick_eval":0,"ref_state":0,"resource_hold":1,"session":1,"session_workspace":1,"snapshot":0},"reason":"고정본: 지운 발번을 남긴다"}');
INSERT INTO "event"("id","at","project","session_id","kind","payload") VALUES(28,'2026-12-01T15:58:27.513536Z',NULL,NULL,'account.bootstrap','{"account_id":"01M8S58BNS7749FWY5HH9P3SPD","login":"fx-admin","tx":"committed"}');
INSERT INTO "event"("id","at","project","session_id","kind","payload") VALUES(29,'2026-12-01T15:58:27.513916Z',NULL,NULL,'web_session.login','{"account_id":"01M8S58BNS7749FWY5HH9P3SPD","tx":"committed","via":"login-code"}');
INSERT INTO "event"("id","at","project","session_id","kind","payload") VALUES(30,'2026-12-01T15:58:27.514135Z',NULL,NULL,'invite.create','{"by":"01M8S58BNS7749FWY5HH9P3SPD","has_email":false,"invite_id":"01M8S58BNTP0MY6K5CQAD07RPT","role":"member","tx":"committed"}');
INSERT INTO "event"("id","at","project","session_id","kind","payload") VALUES(31,'2026-12-01T15:58:27.514414Z',NULL,NULL,'device_code.create','{"hint_dropped":false,"invite_id":"01M8S58BNTP0MY6K5CQAD07RPT","machine_hint":"","tx":"committed"}');
INSERT INTO "event"("id","at","project","session_id","kind","payload") VALUES(32,'2026-12-01T15:58:27.538978Z',NULL,NULL,'device_code.approve','{"account_id":"01M8S58BPJYV5B65RVDG4J5HRQ","replaces":false,"target_machine":"","tx":"committed","via":"invite"}');
INSERT INTO "event"("id","at","project","session_id","kind","payload") VALUES(33,'2026-12-01T15:58:27.539115Z',NULL,NULL,'invite.accept','{"account_id":"01M8S58BPJYV5B65RVDG4J5HRQ","device_approved":true,"invite_id":"01M8S58BNTP0MY6K5CQAD07RPT","login":"fx-member","role":"member","tx":"committed"}');
INSERT INTO "event"("id","at","project","session_id","kind","payload") VALUES(34,'2026-12-01T15:58:27.539483Z',NULL,NULL,'invite.create','{"by":"01M8S58BNS7749FWY5HH9P3SPD","has_email":false,"invite_id":"01M8S58BPKY2VT6PNM966NVPQW","role":"admin","tx":"committed"}');
INSERT INTO "event"("id","at","project","session_id","kind","payload") VALUES(35,'2026-12-01T15:58:27.539782Z',NULL,NULL,'device_code.create','{"hint_dropped":false,"invite_id":"","machine_hint":"","tx":"committed"}');
INSERT INTO "event"("id","at","project","session_id","kind","payload") VALUES(36,'2026-12-01T15:58:27.540046Z',NULL,NULL,'account.reset_link','{"account_id":"01M8S58BPJYV5B65RVDG4J5HRQ","by":"01M8S58BNS7749FWY5HH9P3SPD","tx":"committed"}');
CREATE TABLE footprint (
  session_id TEXT NOT NULL REFERENCES session(id) ON DELETE CASCADE,
  path       TEXT NOT NULL,
  origin     TEXT NOT NULL CHECK (origin IN ('observed','declared','claimed')),
  first_at   TEXT NOT NULL,
  last_at    TEXT NOT NULL,
  -- ★ origin 을 뭉개지 않는다. 뭉개면 "선언했으나 안 건드림"과 "선언 없이 건드림"이
  --   구분되지 않고, 그러면 "겹침 없음"과 "이 축을 안 본다"도 구분되지 않는다.
  PRIMARY KEY (session_id, path, origin)
);
INSERT INTO "footprint"(rowid,"session_id","path","origin","first_at","last_at") VALUES(1,'01M8S58BN55JJ9T3V6ZVR3PCGN','server/alpha/','claimed','2026-12-01T15:58:27.498999Z','2026-12-01T15:58:27.498999Z');
INSERT INTO "footprint"(rowid,"session_id","path","origin","first_at","last_at") VALUES(2,'01M8S58BN60ZBM1079HV207JZF','server/beta.go','claimed','2026-12-01T15:58:27.505656Z','2026-12-01T15:58:27.505656Z');
CREATE TABLE idempotency (
  key         TEXT PRIMARY KEY,        -- Idempotency-Key 원문(<session>:<seq>)
  fingerprint TEXT NOT NULL,           -- method+path+body 의 해시. 키 재사용 탐지의 유일한 축
  status      INTEGER NOT NULL,
  ctype       TEXT NOT NULL,
  body        BLOB NOT NULL,           -- 응답 본문 원문. 재생은 바이트가 같아야 한다
  at          TEXT NOT NULL,           -- 저장 시각. TTL 청소의 축이다

  -- 5xx 는 저장하지 않는다. 산문이 아니라 제약으로 둔다 —
  -- 이 규율이 깨지면 하류 복구 뒤에도 장애 응답이 영구히 재생된다.
  CHECK (status >= 100 AND status < 500)
);
INSERT INTO "idempotency"(rowid,"key","fingerprint","status","ctype","body","at") VALUES(1,'bench-3','266fae83899bd105b1ea7bca818be5e6a2ac484482f87fc83df5c2327369504a',201,'application/json; charset=utf-8',X'7B226974656D223A7B2250726F6A656374223A2262656E6368222C224944223A2266782D616C706861222C225469746C65223A22EAB3A0ECA095EBB3B820ECB2AB20ED95ADEBAAA9222C22426F6479223A22EAB280EC838920EAB3A0ECA095EBB3B820EBB3B8EBACB8202D20EBA088EC9DB8EC9D8420ED8384EB8BA4222C225061746873223A5B227365727665722F616C7068612F225D2C224C6162656C73223A5B22617265613A73746F7265225D2C225374617465223A226F70656E222C22436C6F7365526561736F6E223A22222C224C616E646564526566223A22222C22437265617465644174223A22323032362D31322D30315431353A35383A32372E3439353330375A222C22436C6F7365644174223A6E756C6C2C224166746572223A6E756C6C2C224372656174656453657373696F6E223A22222C2241737369676E6565223A22222C22446973706174636865644279223A22227D7D','2026-12-01T15:58:27.495712Z');
INSERT INTO "idempotency"(rowid,"key","fingerprint","status","ctype","body","at") VALUES(2,'bench-4','ba307d2d81125d507e19acbb55b69ec26e5c2add41dda0d1adab89a0b4a29479',201,'application/json; charset=utf-8',X'7B226974656D223A7B2250726F6A656374223A2262656E6368222C224944223A2266782D62657461222C225469746C65223A226C616E65206D6978656420ED95ADEBAAA9222C22426F6479223A22456E676C69736820626F64792077697468206C616E6520746F6B656E222C225061746873223A5B227365727665722F626574612E676F225D2C224C6162656C73223A5B5D2C225374617465223A226F70656E222C22436C6F7365526561736F6E223A22222C224C616E646564526566223A22222C22437265617465644174223A22323032362D31322D30315431353A35383A32372E3439363038345A222C22436C6F7365644174223A6E756C6C2C224166746572223A6E756C6C2C224372656174656453657373696F6E223A22222C2241737369676E6565223A22222C22446973706174636865644279223A22227D7D','2026-12-01T15:58:27.496378Z');
INSERT INTO "idempotency"(rowid,"key","fingerprint","status","ctype","body","at") VALUES(3,'bench-5','43f207d618612021333528a255f553ee3348b2ff99fe8fbe31c98a8919aef453',201,'application/json; charset=utf-8',X'7B226974656D223A7B2250726F6A656374223A2262656E6368222C224944223A2266782D67616D6D61222C225469746C65223A22EB92A4EB94B0EBA5B4EB8A9420ED95ADEBAAA9222C22426F6479223A22EC958CED8C8C20EB92A4EC979020EC98A8EB8BA4222C225061746873223A5B22646F63732F225D2C224C6162656C73223A5B5D2C225374617465223A226F70656E222C22436C6F7365526561736F6E223A22222C224C616E646564526566223A22222C22437265617465644174223A22323032362D31322D30315431353A35383A32372E3439363730375A222C22436C6F7365644174223A6E756C6C2C224166746572223A5B7B224974656D223A2266782D616C706861222C224A6F62223A22222C22534841223A22222C2250726F6A656374223A22227D5D2C224372656174656453657373696F6E223A22222C2241737369676E6565223A22222C22446973706174636865644279223A22227D7D','2026-12-01T15:58:27.497039Z');
INSERT INTO "idempotency"(rowid,"key","fingerprint","status","ctype","body","at") VALUES(4,'bench-7','b9450de500513556207513aca930cc3f44601733edf437e4095e80b93c19d1e9',201,'application/json; charset=utf-8',X'7B226A7564676D656E74223A7B224944223A2230314D38533538424E434137423633334E443641433635393137222C2250726F6A656374223A2262656E6368222C2253657373696F6E4944223A2230314D38533538424E35354A4A39543356365A5652335043474E222C224174223A22323032362D31322D30315431353A35383A32372E3530303035325A222C224B696E64223A226465636973696F6E222C225469746C65223A22EAB3A0ECA095EBB3B820ED8C90EB8BA820ED9598EB8298222C22426F6479223A22EAB280EC838920EB82B1EBA7903A20EAB3A0ECA095EBB3B820C2B720ED8C90EB8BA820C2B7206C616E65222C2253757065727365646573223A22222C224C696E6B73223A5B7B225461726765744B696E64223A226974656D222C225461726765744944223A2266782D616C706861222C2254617267657450726F6A656374223A22227D2C7B225461726765744B696E64223A2273657373696F6E222C225461726765744944223A2230314D38533538424E35354A4A39543356365A5652335043474E222C2254617267657450726F6A656374223A22227D5D7D2C22726563697069656E7473223A5B2230314D38533538424E36305A424D3130373948563230374A5A46225D2C2266726573686E657373223A7B22536F75726365223A22676974222C224F627365727665644174223A22323032362D31322D30315431353A35383A32372E3530303035325A222C225374616C65223A66616C73657D7D','2026-12-01T15:58:27.500925Z');
INSERT INTO "idempotency"(rowid,"key","fingerprint","status","ctype","body","at") VALUES(5,'bench-8','fe1c1bb6534b9764938d156be0e8b5be9c36892938c63f71ff9490eeec35f2ec',201,'application/json; charset=utf-8',X'7B226A7564676D656E74223A7B224944223A2230314D38533538424E4444344541335458335A32363545305333222C2250726F6A656374223A2262656E6368222C2253657373696F6E4944223A2230314D38533538424E36305A424D3130373948563230374A5A46222C224174223A22323032362D31322D30315431353A35383A32372E3530313138365A222C224B696E64223A2261736B222C225469746C65223A226D6978656420EB82B1EBA79020ED8C90EB8BA8222C22426F6479223A22ED98BCED95A9206D6978656420EBB3B8EBACB82C20EBA088EC9DB820EB8C80EAB8B0222C2253757065727365646573223A22222C224C696E6B73223A5B7B225461726765744B696E64223A2273657373696F6E222C225461726765744944223A2230314D38533538424E36305A424D3130373948563230374A5A46222C2254617267657450726F6A656374223A22227D5D7D2C22726563697069656E7473223A5B2230314D38533538424E35354A4A39543356365A5652335043474E225D2C2266726573686E657373223A7B22536F75726365223A22676974222C224F627365727665644174223A22323032362D31322D30315431353A35383A32372E3530313138365A222C225374616C65223A66616C73657D7D','2026-12-01T15:58:27.501850Z');
INSERT INTO "idempotency"(rowid,"key","fingerprint","status","ctype","body","at") VALUES(6,'bench-11','3b77fc07bbaa47d6800d0f67cce1fb6d49e6e9f82d7e0595999e76860f33bc53',200,'application/json; charset=utf-8',X'7B226974656D223A7B2250726F6A656374223A2262656E6368222C224944223A2266782D616C706861222C225469746C65223A22EAB3A0ECA095EBB3B820ECB2AB20ED95ADEBAAA9222C22426F6479223A22EAB280EC838920EAB3A0ECA095EBB3B820EBB3B8EBACB8202D20EBA088EC9DB8EC9D8420ED8384EB8BA4222C225061746873223A5B227365727665722F616C7068612F225D2C224C6162656C73223A5B22617265613A73746F7265225D2C225374617465223A22646F6E65222C22436C6F7365526561736F6E223A22222C224C616E646564526566223A22222C22437265617465644174223A22323032362D31322D30315431353A35383A32372E3439353330375A222C22436C6F7365644174223A22323032362D31322D30315431353A35383A32372E3530333735375A222C224166746572223A6E756C6C2C224372656174656453657373696F6E223A22222C2241737369676E6565223A22222C22446973706174636865644279223A22227D2C226A7564676D656E74223A7B224944223A2230314D38533538424E465446584D3557524A5137593744533150222C2250726F6A656374223A2262656E6368222C2253657373696F6E4944223A2230314D38533538424E35354A4A39543356365A5652335043474E222C224174223A22323032362D31322D30315431353A35383A32372E3530333532315A222C224B696E64223A2268616E646F6666222C225469746C65223A22EC958CED8C8C20EBA788EBACB4EBA6AC222C22426F6479223A22EBA788EBACB4EBA6AC20EBB3B8EBACB8202D20666F6C6C6F77757020ED9598EB8298EBA5BC20EB82A8EAB8B4EB8BA4222C2253757065727365646573223A22222C224C696E6B73223A5B7B225461726765744B696E64223A226974656D222C225461726765744944223A2266782D616C706861222C2254617267657450726F6A656374223A22227D2C7B225461726765744B696E64223A226974656D222C225461726765744944223A2266782D67616D6D61222C2254617267657450726F6A656374223A22227D2C7B225461726765744B696E64223A226974656D222C225461726765744944223A2266782D64656C7461222C2254617267657450726F6A656374223A22227D5D7D2C22666F6C6C6F77757073223A5B7B2250726F6A656374223A2262656E6368222C224944223A2266782D64656C7461222C225469746C65223A22666F6C6C6F77757020ED95ADEBAAA9222C22426F6479223A22ED9B84EC868D20EBB3B8EBACB8222C225061746873223A5B227365727665722F64656C74612F225D2C224C6162656C73223A5B5D2C225374617465223A226F70656E222C22436C6F7365526561736F6E223A22222C224C616E646564526566223A22222C22437265617465644174223A22323032362D31322D30315431353A35383A32372E3530333532315A222C22436C6F7365644174223A6E756C6C2C224166746572223A6E756C6C2C224372656174656453657373696F6E223A2230314D38533538424E35354A4A39543356365A5652335043474E222C2241737369676E6565223A22222C22446973706174636865644279223A22227D5D2C227374696C6C5F68656C64223A5B5D2C2271756575655F62616C616E6365223A7B22636C6F736564223A312C226164646564223A312C226F70656E223A332C2273746172766564223A302C226F6C64657374223A373433373030302C22726570726F223A7B2246696E6973686573223A312C22466F6C6C6F77757073223A312C2241646473223A307D2C22726570726F5F77696E646F77223A32307D2C2261667465725F63616E646964617465223A2230313233343536373839616263646566303132333435363738396162636465663031323334353637222C2266726573686E657373223A7B22536F75726365223A226462222C224F627365727665644174223A22323032362D31322D30315431353A35383A32372E3530333532315A222C225374616C65223A747275657D7D','2026-12-01T15:58:27.505322Z');
INSERT INTO "idempotency"(rowid,"key","fingerprint","status","ctype","body","at") VALUES(7,'bench-13','237a696b31028ec3e6da20231d21723a080548c49f8e933f9f23e6e6f4404857',200,'application/json; charset=utf-8',X'7B226974656D223A7B2250726F6A656374223A2262656E6368222C224944223A2266782D62657461222C225469746C65223A226C616E65206D6978656420ED95ADEBAAA9222C22426F6479223A22456E676C69736820626F64792077697468206C616E6520746F6B656E222C225061746873223A5B227365727665722F626574612E676F225D2C224C6162656C73223A5B5D2C225374617465223A2264726F70706564222C22436C6F7365526561736F6E223A22EAB3A0ECA095EBB3B8EC9790EC849C20ECA091EB8A9420EAB088EB9E98222C224C616E646564526566223A22222C22437265617465644174223A22323032362D31322D30315431353A35383A32372E3439363038345A222C22436C6F7365644174223A22323032362D31322D30315431353A35383A32372E3530373231325A222C224166746572223A6E756C6C2C224372656174656453657373696F6E223A22222C2241737369676E6565223A22222C22446973706174636865644279223A22227D2C226A7564676D656E74223A7B224944223A2230314D38533538424E4B4341464A434E5A53535136583335384D222C2250726F6A656374223A2262656E6368222C2253657373696F6E4944223A2230314D38533538424E36305A424D3130373948563230374A5A46222C224174223A22323032362D31322D30315431353A35383A32372E3530373039375A222C224B696E64223A2268616E646F6666222C225469746C65223A22EBB2A0ED838020ECA091EC9D8C222C22426F6479223A22ECA091EC9D8020EAB98CEB8BAD20EBB3B8EBACB8222C2253757065727365646573223A22222C224C696E6B73223A5B7B225461726765744B696E64223A226974656D222C225461726765744944223A2266782D62657461222C2254617267657450726F6A656374223A22227D5D7D2C227374696C6C5F68656C64223A5B5D2C2271756575655F62616C616E6365223A7B22636C6F736564223A312C226164646564223A302C226F70656E223A322C2273746172766564223A302C226F6C64657374223A31303339303030302C22726570726F223A7B2246696E6973686573223A322C22466F6C6C6F77757073223A312C2241646473223A307D2C22726570726F5F77696E646F77223A32307D2C2266726573686E657373223A7B22536F75726365223A226462222C224F627365727665644174223A22323032362D31322D30315431353A35383A32372E3530373039375A222C225374616C65223A747275657D7D','2026-12-01T15:58:27.507825Z');
INSERT INTO "idempotency"(rowid,"key","fingerprint","status","ctype","body","at") VALUES(8,'bench-17','03830fcf941dbc070693ac17982bf009caf6c7c3ef3a381cf80dcfc60c2b904d',200,'application/json; charset=utf-8',X'7B22636F756E746572223A22666978747572652D736571222C2270726F6A656374223A2262656E6368222C2276616C7565223A317D','2026-12-01T15:58:27.509646Z');
INSERT INTO "idempotency"(rowid,"key","fingerprint","status","ctype","body","at") VALUES(9,'bench-18','03830fcf941dbc070693ac17982bf009caf6c7c3ef3a381cf80dcfc60c2b904d',200,'application/json; charset=utf-8',X'7B22636F756E746572223A22666978747572652D736571222C2270726F6A656374223A2262656E6368222C2276616C7565223A327D','2026-12-01T15:58:27.510092Z');
CREATE TABLE invite (
  id         TEXT NOT NULL PRIMARY KEY,
  token_hash TEXT NOT NULL,               -- 초대 링크 토큰의 sha256
  created_by TEXT NOT NULL REFERENCES account(id),
  role       TEXT NOT NULL CHECK (role IN ('member','admin')),
  email      TEXT,
  created_at TEXT NOT NULL,
  expires_at TEXT NOT NULL,
  used_at    TEXT,
  used_by    TEXT REFERENCES account(id),
  revoked_at TEXT,
  UNIQUE (token_hash),
  CHECK ((used_at IS NULL) = (used_by IS NULL)),
  CHECK (used_at IS NULL OR revoked_at IS NULL)
);
INSERT INTO "invite"(rowid,"id","token_hash","created_by","role","email","created_at","expires_at","used_at","used_by","revoked_at") VALUES(1,'01M8S58BNTP0MY6K5CQAD07RPT','e9e3b1e73f2dc1acb77337dab670405d1a68ee528e4df6370546d56de89b3d41','01M8S58BNS7749FWY5HH9P3SPD','member',NULL,'2026-11-30T09:00:00.000000Z','2026-12-07T09:00:00.000000Z','2026-11-30T09:00:00.000000Z','01M8S58BPJYV5B65RVDG4J5HRQ',NULL);
INSERT INTO "invite"(rowid,"id","token_hash","created_by","role","email","created_at","expires_at","used_at","used_by","revoked_at") VALUES(2,'01M8S58BPKY2VT6PNM966NVPQW','663df4cabdf9768fd3ac06a6b7fccc1c586bf8c3860d55375232a910479f8c29','01M8S58BNS7749FWY5HH9P3SPD','admin',NULL,'2026-11-30T09:00:00.000000Z','2026-12-07T09:00:00.000000Z',NULL,NULL,NULL);
CREATE TABLE item (
  project      TEXT NOT NULL REFERENCES project(id),
  id           TEXT NOT NULL,          -- 사람이 정한다. 브랜치 이름으로도 쓰이므로 전역 유일해야 한다
  title        TEXT NOT NULL,
  body         TEXT NOT NULL,
  paths        TEXT NOT NULL DEFAULT '[]',   -- JSON 배열
  labels       TEXT NOT NULL DEFAULT '[]',   -- JSON 배열. ★ 표시 전용 — 어떤 배제 판정에도 안 쓴다
  state        TEXT NOT NULL DEFAULT 'open'
               CHECK (state IN ('open','claimed','done','dropped')),
  close_reason TEXT,
  landed_ref   TEXT,                   -- ★ 러너가 실제로 fast-forward 한 sha 만 들어간다.
                                       --   기존 도구는 "메인 트리의 지금 HEAD"를 적어 남의 커밋이
                                       --   이 항목의 랜딩 sha 로 박혔다(3회 관측, 미수정).
  created_at   TEXT NOT NULL,
  closed_at    TEXT, created_by TEXT REFERENCES account(id), created_session TEXT REFERENCES session(id), assignee TEXT REFERENCES account(id), dispatched_by TEXT REFERENCES session(id),
  PRIMARY KEY (project, id),

  -- 사유 없는 폐기는 나중에 되짚을 수 없다
  CHECK (state <> 'dropped' OR (close_reason IS NOT NULL AND close_reason <> ''))
);
INSERT INTO "item"(rowid,"project","id","title","body","paths","labels","state","close_reason","landed_ref","created_at","closed_at","created_by","created_session","assignee","dispatched_by") VALUES(1,'bench','fx-alpha','고정본 첫 항목','검색 고정본 본문 - 레인을 탄다','["server/alpha/"]','["area:store"]','done',NULL,NULL,'2026-12-01T15:58:27.495307Z','2026-12-01T15:58:27.503757Z',NULL,'01M8S58BN55JJ9T3V6ZVR3PCGN',NULL,NULL);
INSERT INTO "item"(rowid,"project","id","title","body","paths","labels","state","close_reason","landed_ref","created_at","closed_at","created_by","created_session","assignee","dispatched_by") VALUES(2,'bench','fx-beta','lane mixed 항목','English body with lane token','["server/beta.go"]','[]','dropped','고정본에서 접는 갈래',NULL,'2026-12-01T15:58:27.496084Z','2026-12-01T15:58:27.507212Z',NULL,'01M8S58BN55JJ9T3V6ZVR3PCGN',NULL,NULL);
INSERT INTO "item"(rowid,"project","id","title","body","paths","labels","state","close_reason","landed_ref","created_at","closed_at","created_by","created_session","assignee","dispatched_by") VALUES(3,'bench','fx-gamma','뒤따르는 항목(고침)','알파 뒤에 온다','["docs/"]','["area:docs"]','open',NULL,NULL,'2026-12-01T15:58:27.496707Z',NULL,NULL,'01M8S58BN55JJ9T3V6ZVR3PCGN',NULL,NULL);
INSERT INTO "item"(rowid,"project","id","title","body","paths","labels","state","close_reason","landed_ref","created_at","closed_at","created_by","created_session","assignee","dispatched_by") VALUES(4,'bench','fx-delta','followup 항목','후속 본문','["server/delta/"]','[]','open',NULL,NULL,'2026-12-01T15:58:27.503521Z',NULL,NULL,'01M8S58BN55JJ9T3V6ZVR3PCGN',NULL,NULL);
CREATE TABLE item_after (
  project  TEXT NOT NULL,
  item_id  TEXT NOT NULL,
  dep_item TEXT,                       -- 미랜딩 선행: 항목 id
  dep_job  TEXT,                       -- 진행 중 잡 (Tier B)
  dep_sha  TEXT, dep_project TEXT,                       -- 랜딩된 것: 커밋 sha
  FOREIGN KEY (project, item_id) REFERENCES item(project, id) ON DELETE CASCADE,

  -- ★ 브랜치 이름을 담을 컬럼이 없다. 랜딩이 끝나면 규율대로 브랜치가 삭제되고,
  --   그러면 merge-base 가 해석 불가를 내 "조건이 충족되는 바로 그 순간" 판정이 깨진다.
  --   쓸 수 없게 만들어 막는다.
  CHECK ((dep_item IS NOT NULL) + (dep_job IS NOT NULL) + (dep_sha IS NOT NULL) = 1)
);
INSERT INTO "item_after"(rowid,"project","item_id","dep_item","dep_job","dep_sha","dep_project") VALUES(1,'bench','fx-gamma','fx-alpha',NULL,NULL,NULL);
CREATE TABLE item_revision (
  project    TEXT NOT NULL,
  item_id    TEXT NOT NULL,
  rev        INTEGER NOT NULL,              -- 1부터. 이 항목에서 몇 번째 개정인가
  at         TEXT NOT NULL,
  session_id TEXT REFERENCES session(id),   -- 누가 고쳤나. 세션을 못 얻어도 개정은 남긴다
  title      TEXT NOT NULL,                 -- ★ 고치기 직전의 값
  body       TEXT NOT NULL,
  paths      TEXT NOT NULL,                 -- JSON 배열
  reason     TEXT NOT NULL CHECK (reason <> ''), author TEXT REFERENCES account(id),
  PRIMARY KEY (project, item_id, rev),
  FOREIGN KEY (project, item_id) REFERENCES item(project, id)
);
INSERT INTO "item_revision"(rowid,"project","item_id","rev","at","session_id","title","body","paths","reason","author") VALUES(1,'bench','fx-gamma',1,'2026-12-01T15:58:27.508769Z','01M8S58BN55JJ9T3V6ZVR3PCGN','뒤따르는 항목','알파 뒤에 온다','["docs/"]','제목을 고친다',NULL);
CREATE TABLE job (
  id         TEXT PRIMARY KEY,
  project    TEXT NOT NULL REFERENCES project(id),
  kind       TEXT NOT NULL CHECK (kind IN ('land','exec')),
  item_id    TEXT,
  session_id TEXT REFERENCES session(id),
  branch     TEXT,
  recipe     TEXT,
  state      TEXT NOT NULL DEFAULT 'queued'
             CHECK (state IN ('queued','running','ok','fail','stalled','bypassed')),
  -- 사유를 뭉개지 않는다 — 재시도해도 되는 것과 안 되는 것이 갈린다
  fail_kind  TEXT CHECK (fail_kind IS NULL OR fail_kind IN (
               'conflict','verify','seed','raced','infra','timeout','admission','push')),
  queued_at  TEXT NOT NULL,
  started_at TEXT,
  ended_at   TEXT,
  beat_at    TEXT,
  base_sha   TEXT,
  head_sha   TEXT,
  landed_sha TEXT,
  image_tag  TEXT,
  ack_at     TEXT,                     -- ★ NULL = 미확인. 결과의 주인은 세션이 아니라 항목이다 —
                                       --   세션이 사라져도 다음에 그 항목을 집는 세션이 먼저 받는다
  log_tail   TEXT
);
CREATE TABLE judgment (
  id         TEXT PRIMARY KEY,
  project    TEXT REFERENCES project(id),
  session_id TEXT REFERENCES session(id),
  at         TEXT NOT NULL,
  kind       TEXT NOT NULL CHECK (kind IN (
               'handoff',    -- 마무리: 무엇이 랜딩됐나·어떻게 검증했나·일부러 안 한 것·후속
               'decision',   -- 되돌리기 비싼 결정과 그 근거
               'blocked',    -- 막힘(사유 필수)
               'ask',        -- 남이 건드리면 곤란한 것 — 커밋 전 의도를 나르는 유일한 축
               'now',        -- 지금 하는 것
               'rejected',   -- 검토했으나 기각한 후보
               'not-done',   -- 일부러 안 한 것과 그 이유
               'verified',   -- 확인했으나 결과가 "문제 없음"이었던 조사
               'draft')),    -- PreCompact 자동 초안
  title      TEXT,
  body       TEXT NOT NULL,
  supersedes TEXT REFERENCES judgment(id), author TEXT REFERENCES account(id), via TEXT CHECK (via IN ('session','web','cli')),
  CHECK (body <> '')
);
INSERT INTO "judgment"(rowid,"id","project","session_id","at","kind","title","body","supersedes","author","via") VALUES(1,'01M8S58BNCA7B633ND6AC65917','bench','01M8S58BN55JJ9T3V6ZVR3PCGN','2026-12-01T15:58:27.500052Z','decision','고정본 판단 하나','검색 낱말: 고정본 · 판단 · lane',NULL,NULL,'session');
INSERT INTO "judgment"(rowid,"id","project","session_id","at","kind","title","body","supersedes","author","via") VALUES(2,'01M8S58BNDD4EA3TX3Z265E0S3','bench','01M8S58BN60ZBM1079HV207JZF','2026-12-01T15:58:27.501186Z','ask','mixed 낱말 판단','혼합 mixed 본문, 레인 대기',NULL,NULL,'session');
INSERT INTO "judgment"(rowid,"id","project","session_id","at","kind","title","body","supersedes","author","via") VALUES(3,'01M8S58BNFTFXM5WRJQ7Y7DS1P','bench','01M8S58BN55JJ9T3V6ZVR3PCGN','2026-12-01T15:58:27.503521Z','handoff','알파 마무리','마무리 본문 - followup 하나를 남긴다',NULL,NULL,'session');
INSERT INTO "judgment"(rowid,"id","project","session_id","at","kind","title","body","supersedes","author","via") VALUES(4,'01M8S58BNKCAFJCNZSSQ6X358M','bench','01M8S58BN60ZBM1079HV207JZF','2026-12-01T15:58:27.507097Z','handoff','베타 접음','접은 까닭 본문',NULL,NULL,'session');
CREATE TABLE judgment_link (
  judgment_id TEXT NOT NULL REFERENCES judgment(id) ON DELETE CASCADE,
  target_kind TEXT NOT NULL CHECK (target_kind IN ('item','job','commit','session')),
  target_id   TEXT NOT NULL, target_project TEXT,
  PRIMARY KEY (judgment_id, target_kind, target_id)
);
INSERT INTO "judgment_link"(rowid,"judgment_id","target_kind","target_id","target_project") VALUES(1,'01M8S58BNCA7B633ND6AC65917','item','fx-alpha',NULL);
INSERT INTO "judgment_link"(rowid,"judgment_id","target_kind","target_id","target_project") VALUES(2,'01M8S58BNCA7B633ND6AC65917','session','01M8S58BN55JJ9T3V6ZVR3PCGN',NULL);
INSERT INTO "judgment_link"(rowid,"judgment_id","target_kind","target_id","target_project") VALUES(3,'01M8S58BNDD4EA3TX3Z265E0S3','session','01M8S58BN60ZBM1079HV207JZF',NULL);
INSERT INTO "judgment_link"(rowid,"judgment_id","target_kind","target_id","target_project") VALUES(4,'01M8S58BNFTFXM5WRJQ7Y7DS1P','item','fx-alpha',NULL);
INSERT INTO "judgment_link"(rowid,"judgment_id","target_kind","target_id","target_project") VALUES(5,'01M8S58BNFTFXM5WRJQ7Y7DS1P','item','fx-gamma',NULL);
INSERT INTO "judgment_link"(rowid,"judgment_id","target_kind","target_id","target_project") VALUES(6,'01M8S58BNFTFXM5WRJQ7Y7DS1P','item','fx-delta',NULL);
INSERT INTO "judgment_link"(rowid,"judgment_id","target_kind","target_id","target_project") VALUES(7,'01M8S58BNKCAFJCNZSSQ6X358M','item','fx-beta',NULL);
CREATE TABLE landing_queue (
  id          INTEGER PRIMARY KEY AUTOINCREMENT,   -- 이것이 순번이다
  project     TEXT NOT NULL REFERENCES project(id),
  session_id  TEXT NOT NULL REFERENCES session(id),
  enqueued_at TEXT NOT NULL,
  left_at     TEXT,
  left_kind   TEXT,        -- ok | fail | leave | finish | force
  left_detail TEXT,

  -- 빠진 시각과 빠진 종류는 함께 있거나 함께 없다. 한쪽만 채워지면
  -- "아직 줄에 있다"와 "빠졌는데 종류를 모른다"가 같은 행 모양이 된다.
  CHECK ((left_at IS NULL) = (left_kind IS NULL)),

  -- ★ 사유 없는 회수는 나중에 되짚을 수 없다. 그 규율을 산문이 아니라 제약으로 만든다
  --   (item.state='dropped' → close_reason 이 그 본이다).
  --   ok·finish 만 면제된다 — 정상 종료라 "왜"가 종류 자체에 들어 있다.
  CHECK (left_kind IS NULL
         OR left_kind IN ('ok','finish')
         OR (left_detail IS NOT NULL AND left_detail <> '')),

  -- ★ 종류는 다섯뿐이다. Go 쪽 ValidateLandingLeave 가 1차 방어이고 이것이 최종 방어다 —
  --   판정을 애플리케이션에만 두면 우회할 코드가 언제든 생긴다(resource.go:78-81 규율).
  --   job.fail_kind 가 같은 모양으로 값을 열거한다.
  CHECK (left_kind IS NULL
         OR left_kind IN ('ok','fail','leave','finish','force'))
);
INSERT INTO "landing_queue"("id","project","session_id","enqueued_at","left_at","left_kind","left_detail") VALUES(1,'bench','01M8S58BN55JJ9T3V6ZVR3PCGN','2026-12-01T15:58:27.502197Z','2026-12-01T15:58:27.503030Z','ok','고정본 랜딩');
CREATE TABLE landing_queue_resource (
  row_id   INTEGER NOT NULL REFERENCES landing_queue(id),
  resource TEXT NOT NULL,
  PRIMARY KEY (row_id, resource),
  CHECK (resource <> '')
);
INSERT INTO "landing_queue_resource"(rowid,"row_id","resource") VALUES(1,1,'landing');
CREATE TABLE machine (
  id         TEXT PRIMARY KEY,            -- 클라이언트가 생성해 로컬에 보관하는 안정 id
  hostname   TEXT NOT NULL,
  first_seen TEXT NOT NULL,
  last_seen  TEXT NOT NULL
, account_id TEXT REFERENCES account(id), name TEXT, token_hash TEXT, token_prefix TEXT, token_origin TEXT, issued_at TEXT, revoked_at TEXT, revoked_by TEXT REFERENCES account(id));
INSERT INTO "machine"(rowid,"id","hostname","first_seen","last_seen","account_id","name","token_hash","token_prefix","token_origin","issued_at","revoked_at","revoked_by") VALUES(1,'fixture-m','fixture','2026-12-01T15:58:27.492760Z','2026-12-01T15:58:27.510716Z',NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL);
CREATE TABLE password_reset (
  token_hash TEXT NOT NULL PRIMARY KEY,
  account_id TEXT NOT NULL REFERENCES account(id),
  created_by TEXT NOT NULL REFERENCES account(id),   -- 링크를 낸 관리자
  created_at TEXT NOT NULL,
  expires_at TEXT NOT NULL
);
INSERT INTO "password_reset"(rowid,"token_hash","account_id","created_by","created_at","expires_at") VALUES(1,'b2fc6acf7d4690becdb932598142278a926e6b65036f9329d0da8200d54d63d6','01M8S58BPJYV5B65RVDG4J5HRQ','01M8S58BNS7749FWY5HH9P3SPD','2026-11-30T09:00:00.000000Z','2026-12-01T09:00:00.000000Z');
CREATE TABLE pick_eval (
  id         INTEGER PRIMARY KEY AUTOINCREMENT,
  project    TEXT NOT NULL,
  session_id TEXT NOT NULL,
  at         TEXT NOT NULL,
  picked     TEXT,                     -- 묶음 **선두**의 항목 id 또는 NULL(적격 0건)
  rejected   TEXT NOT NULL             -- JSON: [{item, reason_code, detail}]
, picked_with TEXT);
INSERT INTO "pick_eval"("id","project","session_id","at","picked","rejected","picked_with") VALUES(1,'bench','01M8S58BN60ZBM1079HV207JZF','2026-12-01T15:58:27.498503Z','fx-alpha','[{"item":"fx-beta","reason_code":"not-top","detail":"적격이지만 추천 묶음에 없다(추천 선두는 fx-alpha, 묶음 2건)"}]','["fx-gamma"]');
CREATE TABLE project (
  id              TEXT PRIMARY KEY,
  path            TEXT NOT NULL,          -- 서버 머신에서의 절대경로
  remote_url      TEXT,                   -- 없어도 Tier A 는 완전히 돈다
  default_branch  TEXT NOT NULL DEFAULT 'main',
  config          TEXT,                   -- .flightdeck.yaml 의 캐시(JSON). 정본은 레포 안의 파일
  config_from_sha TEXT,                   -- 그 캐시를 읽어 온 커밋. 어긋나면 UI 가 낡음을 표시한다
  created_at      TEXT NOT NULL
, pinned_at   TEXT, archived_at TEXT);
INSERT INTO "project"(rowid,"id","path","remote_url","default_branch","config","config_from_sha","created_at","pinned_at","archived_at") VALUES(1,'bench','/srv/fd-fixture/repo',NULL,'wt-00',NULL,NULL,'2026-12-01T15:58:27.492760Z',NULL,NULL);
CREATE TABLE project_member (
  root_project   TEXT NOT NULL REFERENCES project(id) ON DELETE CASCADE,
  member_project TEXT NOT NULL,
  -- 루트 상대 경로. 슬래시 구분이다(커밋된 파일에서 온 값이라 OS 와 무관하다)
  path           TEXT NOT NULL,
  -- 이 행이 명부에서 마지막으로 확인된 시각. 파일이 정본이라 «언제 읽은 캐시인가»가
  -- 곧 이 값의 뜻이다 — 낡은 명부를 최신인 척 읽지 않게 doctor 가 이것을 찍는다
  declared_at    TEXT NOT NULL,
  PRIMARY KEY (root_project, member_project)
);
INSERT INTO "project_member"(rowid,"root_project","member_project","path","declared_at") VALUES(1,'bench','fx-member-repo','libs/member','2026-11-30T09:00:00.000000Z');
CREATE TABLE ref_state (
  project TEXT NOT NULL REFERENCES project(id),
  ref     TEXT NOT NULL,
  sha     TEXT NOT NULL,
  subject TEXT,
  at      TEXT NOT NULL,               -- 이 값을 관측한 시각. UI 가 신선도를 이걸로 표시한다
  PRIMARY KEY (project, ref)
);
INSERT INTO "ref_state"(rowid,"project","ref","sha","subject","at") VALUES(1,'bench','wt-00','0123456789abcdef0123456789abcdef01234567',NULL,'2026-12-01T15:58:27.505994Z');
CREATE TABLE resource_hold (
  id           INTEGER PRIMARY KEY AUTOINCREMENT,
  project      TEXT NOT NULL REFERENCES project(id),
  resource     TEXT NOT NULL,
  session_id   TEXT REFERENCES session(id),
  job_id       TEXT,
  acquired_at  TEXT NOT NULL,
  released_at  TEXT,
  force_reason TEXT,
  CHECK ((session_id IS NOT NULL) + (job_id IS NOT NULL) = 1)
);
INSERT INTO "resource_hold"("id","project","resource","session_id","job_id","acquired_at","released_at","force_reason") VALUES(1,'bench','landing','01M8S58BN55JJ9T3V6ZVR3PCGN',NULL,'2026-12-01T15:58:27.502197Z','2026-12-01T15:58:27.503018Z',NULL);
CREATE TABLE schema_version (
  version    INTEGER NOT NULL,
  applied_at TEXT    NOT NULL
);
INSERT INTO "schema_version"(rowid,"version","applied_at") VALUES(1,1,'2026-12-01T15:58:27.472884Z');
INSERT INTO "schema_version"(rowid,"version","applied_at") VALUES(2,2,'2026-12-01T15:58:27.473199Z');
INSERT INTO "schema_version"(rowid,"version","applied_at") VALUES(3,3,'2026-12-01T15:58:27.473607Z');
INSERT INTO "schema_version"(rowid,"version","applied_at") VALUES(4,4,'2026-12-01T15:58:27.474164Z');
INSERT INTO "schema_version"(rowid,"version","applied_at") VALUES(5,5,'2026-12-01T15:58:27.474367Z');
INSERT INTO "schema_version"(rowid,"version","applied_at") VALUES(6,6,'2026-12-01T15:58:27.474555Z');
INSERT INTO "schema_version"(rowid,"version","applied_at") VALUES(7,7,'2026-12-01T15:58:27.475488Z');
INSERT INTO "schema_version"(rowid,"version","applied_at") VALUES(8,8,'2026-12-01T15:58:27.475840Z');
INSERT INTO "schema_version"(rowid,"version","applied_at") VALUES(9,9,'2026-12-01T15:58:27.476340Z');
INSERT INTO "schema_version"(rowid,"version","applied_at") VALUES(10,10,'2026-12-01T15:58:27.476516Z');
INSERT INTO "schema_version"(rowid,"version","applied_at") VALUES(11,11,'2026-12-01T15:58:27.476722Z');
INSERT INTO "schema_version"(rowid,"version","applied_at") VALUES(12,12,'2026-12-01T15:58:27.477026Z');
INSERT INTO "schema_version"(rowid,"version","applied_at") VALUES(13,13,'2026-12-01T15:58:27.477530Z');
INSERT INTO "schema_version"(rowid,"version","applied_at") VALUES(14,14,'2026-12-01T15:58:27.477825Z');
INSERT INTO "schema_version"(rowid,"version","applied_at") VALUES(15,15,'2026-12-01T15:58:27.478368Z');
INSERT INTO "schema_version"(rowid,"version","applied_at") VALUES(16,16,'2026-12-01T15:58:27.478705Z');
INSERT INTO "schema_version"(rowid,"version","applied_at") VALUES(17,17,'2026-12-01T15:58:27.478983Z');
INSERT INTO "schema_version"(rowid,"version","applied_at") VALUES(18,18,'2026-12-01T15:58:27.479369Z');
INSERT INTO "schema_version"(rowid,"version","applied_at") VALUES(19,19,'2026-12-01T15:58:27.479674Z');
INSERT INTO "schema_version"(rowid,"version","applied_at") VALUES(20,20,'2026-12-01T15:58:27.485588Z');
INSERT INTO "schema_version"(rowid,"version","applied_at") VALUES(21,21,'2026-12-01T15:58:27.486009Z');
INSERT INTO "schema_version"(rowid,"version","applied_at") VALUES(22,22,'2026-12-01T15:58:27.487549Z');
CREATE TABLE session (
  id            TEXT PRIMARY KEY,                 -- 서버 발급 ULID
  project       TEXT NOT NULL REFERENCES project(id),
  machine_id    TEXT NOT NULL REFERENCES machine(id),
  worktree      TEXT NOT NULL,                    -- 절대경로
  cc_session_id TEXT NOT NULL,                    -- Claude Code 세션 id (훅 입력)
  label         TEXT,                             -- 표시 전용. 어떤 필터의 축도 아니다
  state         TEXT NOT NULL DEFAULT 'active'
                CHECK (state IN ('active','paused','blocked','done')),
  blocked_why   TEXT,                             -- state='blocked' 면 필수 (아래 CHECK)
  opened_at     TEXT NOT NULL, harness TEXT, account_id TEXT REFERENCES account(id),

  -- ★ 3중키. 워크트리 경로만으로는 안 된다 — 경로는 규율상 재사용된다(지우고 다시 만든다).
  --   경로만 키로 쓰면 옛 세션 행과 합쳐지거나 유니크 위반이 난다.
  --   그리고 이 스키마 어디에도 접두 일치가 없으므로 조상 트리의 등록을 물려받는 것이
  --   원리적으로 불가능하다 — 마커를 물려받아 남의 절을 덮어쓴 사고(2026-07-28·07-29, 원문 영구 소실)가
  --   발생할 물리적 자리가 사라진다.
  UNIQUE (machine_id, worktree, cc_session_id),

  -- 공허한 단정 금지: 막혔다고만 쓰고 왜인지 안 남기는 것을 막는다
  CHECK (state <> 'blocked' OR (blocked_why IS NOT NULL AND blocked_why <> ''))
);
INSERT INTO "session"(rowid,"id","project","machine_id","worktree","cc_session_id","label","state","blocked_why","opened_at","harness","account_id") VALUES(1,'01M8S58BN55JJ9T3V6ZVR3PCGN','bench','fixture-m','/srv/fd-fixture/wt-00','cc-fixture-00','wt-00','active',NULL,'2026-12-01T15:58:27.492760Z',NULL,NULL);
INSERT INTO "session"(rowid,"id","project","machine_id","worktree","cc_session_id","label","state","blocked_why","opened_at","harness","account_id") VALUES(2,'01M8S58BN60ZBM1079HV207JZF','bench','fixture-m','/srv/fd-fixture/wt-01','cc-fixture-01','wt-01','done',NULL,'2026-12-01T15:58:27.494597Z',NULL,NULL);
CREATE TABLE session_inbox (
  session_id TEXT PRIMARY KEY REFERENCES session(id) ON DELETE CASCADE,  -- signal · footprint 와 같다: 카드와 함께 간다
  machine_id TEXT NOT NULL REFERENCES machine(id),
  socket     TEXT NOT NULL CHECK (length(socket) > 0),
  mode       TEXT NOT NULL,                  -- 받는 세션의 권한 모드(빈 값 = 모름)
  seen_at    TEXT NOT NULL                   -- 마지막으로 훅이 적은 때(사람이 볼 기록, 판정에는 안 씀)
);
INSERT INTO "session_inbox"(rowid,"session_id","machine_id","socket","mode","seen_at") VALUES(1,'01M8S58BN55JJ9T3V6ZVR3PCGN','fixture-m','fixture.sock','default','2026-11-30T09:00:00.000000Z');
CREATE TABLE session_workspace (
  session_id TEXT NOT NULL REFERENCES session(id) ON DELETE CASCADE,
  project    TEXT NOT NULL REFERENCES project(id),
  path       TEXT NOT NULL,
  is_primary INTEGER NOT NULL DEFAULT 0,
  PRIMARY KEY (session_id, path)
);
INSERT INTO "session_workspace"(rowid,"session_id","project","path","is_primary") VALUES(1,'01M8S58BN55JJ9T3V6ZVR3PCGN','bench','/srv/fd-fixture/wt-00',1);
INSERT INTO "session_workspace"(rowid,"session_id","project","path","is_primary") VALUES(2,'01M8S58BN60ZBM1079HV207JZF','bench','/srv/fd-fixture/wt-01',1);
CREATE TABLE signal (
  session_id TEXT NOT NULL REFERENCES session(id) ON DELETE CASCADE,
  kind       TEXT NOT NULL CHECK (kind IN ('prompt','tool','mcp','commit','push')),
  at         TEXT NOT NULL,
  PRIMARY KEY (session_id, kind)
);
INSERT INTO "signal"(rowid,"session_id","kind","at") VALUES(1,'01M8S58BN55JJ9T3V6ZVR3PCGN','prompt','2026-11-30T09:00:00.000000Z');
CREATE TABLE snapshot (
  project      TEXT NOT NULL REFERENCES project(id),
  key          TEXT NOT NULL,
  value        TEXT NOT NULL,
  method       TEXT NOT NULL CHECK (method IN ('command','manual')),
  evidence     TEXT,                   -- method='manual' 이면 필수
  input_digest TEXT,                   -- 판정 당시 입력의 해시. 현재와 다르면 UI 가 "낡음"을 붙인다
  computed_at  TEXT NOT NULL,
  PRIMARY KEY (project, key),
  CHECK (method <> 'manual' OR (evidence IS NOT NULL AND evidence <> ''))
);
INSERT INTO "snapshot"(rowid,"project","key","value","method","evidence","input_digest","computed_at") VALUES(1,'bench','fixture-progress','3/5','manual','고정본 손 판정 근거',NULL,'2026-12-01T15:58:27.509194Z');
CREATE TABLE web_session (
  id_hash      TEXT NOT NULL PRIMARY KEY,
  account_id   TEXT NOT NULL REFERENCES account(id),
  created_at   TEXT NOT NULL,
  expires_at   TEXT NOT NULL,
  last_seen_at TEXT NOT NULL,
  user_agent   TEXT
);
INSERT INTO "web_session"(rowid,"id_hash","account_id","created_at","expires_at","last_seen_at","user_agent") VALUES(1,'f4c4eefb32740fcddfb8e272fee6129ca2f518060adfdc8e5180f55a9fae8d0b','01M8S58BNS7749FWY5HH9P3SPD','2026-11-30T09:00:00.000000Z','2026-12-14T09:00:00.000000Z','2026-11-30T09:00:00.000000Z','fixture-agent');
INSERT INTO "web_session"(rowid,"id_hash","account_id","created_at","expires_at","last_seen_at","user_agent") VALUES(2,'639cb23a215aca41536960e4cae6aa12fe2c789359674ca0670582fbe23d50df','01M8S58BPJYV5B65RVDG4J5HRQ','2026-11-30T09:00:00.000000Z','2026-12-14T09:00:00.000000Z','2026-11-30T09:00:00.000000Z','fixture-agent');
CREATE VIRTUAL TABLE judgment_fts USING fts5(
  title, body, content='judgment', content_rowid='rowid'
);
INSERT INTO "judgment_fts"("judgment_fts") VALUES('rebuild');
DELETE FROM sqlite_sequence;
INSERT INTO sqlite_sequence(name, seq) VALUES('event', 36);
INSERT INTO sqlite_sequence(name, seq) VALUES('landing_queue', 2);
INSERT INTO sqlite_sequence(name, seq) VALUES('pick_eval', 1);
INSERT INTO sqlite_sequence(name, seq) VALUES('resource_hold', 2);
CREATE INDEX event_by_kind ON event(kind, at);
CREATE INDEX event_by_project_kind ON event(project, kind, id);
CREATE INDEX event_by_session ON event(session_id, at);
CREATE INDEX footprint_by_path ON footprint(path);
CREATE INDEX idempotency_by_at ON idempotency(at);
CREATE INDEX item_after_by_item ON item_after(project, item_id);
CREATE INDEX item_by_state ON item(project, state, created_at);
CREATE INDEX job_by_state ON job(project, state, queued_at);
CREATE INDEX job_unacked ON job(project, ack_at) WHERE ack_at IS NULL;
CREATE INDEX judgment_by_kind ON judgment(project, kind, at);
CREATE INDEX judgment_by_session ON judgment(session_id, at);
CREATE INDEX judgment_link_by_target ON judgment_link(target_kind, target_id);
CREATE UNIQUE INDEX landing_queue_one_live_per_session
  ON landing_queue(project, session_id) WHERE left_at IS NULL;
CREATE INDEX landing_queue_resource_by_name
  ON landing_queue_resource(resource, row_id);
CREATE INDEX landing_queue_waiting
  ON landing_queue(project, id) WHERE left_at IS NULL;
CREATE UNIQUE INDEX machine_token_hash ON machine(token_hash);
CREATE INDEX password_reset_account ON password_reset(account_id);
CREATE INDEX project_member_by_member ON project_member(member_project);
CREATE UNIQUE INDEX resource_one_holder
  ON resource_hold(project, resource) WHERE released_at IS NULL;
CREATE INDEX session_by_project ON session(project, state);
CREATE UNIQUE INDEX session_inbox_socket ON session_inbox(machine_id, socket);
CREATE TRIGGER event_no_delete BEFORE DELETE ON event
BEGIN
  SELECT RAISE(ABORT, 'event 는 삭제할 수 없다');
END;
CREATE TRIGGER event_no_update BEFORE UPDATE ON event
BEGIN
  SELECT RAISE(ABORT, 'event 는 추가 전용이다');
END;
CREATE TRIGGER item_human_needs_assignee_insert BEFORE INSERT ON item
WHEN NEW.assignee IS NULL AND EXISTS (SELECT 1 FROM json_each(CASE WHEN NOT json_valid(NEW.labels) THEN '[]' WHEN json_type(NEW.labels) = 'array' THEN NEW.labels ELSE '[]' END) WHERE value = 'status:human')
BEGIN
  SELECT RAISE(ABORT, 'item_human_needs_assignee: 사람 차례(status:human)에는 담당자가 있어야 한다');
END;
CREATE TRIGGER item_human_needs_assignee_update BEFORE UPDATE OF labels, assignee ON item
WHEN NEW.assignee IS NULL AND EXISTS (SELECT 1 FROM json_each(CASE WHEN NOT json_valid(NEW.labels) THEN '[]' WHEN json_type(NEW.labels) = 'array' THEN NEW.labels ELSE '[]' END) WHERE value = 'status:human')
BEGIN
  SELECT RAISE(ABORT, 'item_human_needs_assignee: 사람 차례(status:human)에는 담당자가 있어야 한다');
END;
CREATE TRIGGER item_revision_no_delete BEFORE DELETE ON item_revision
BEGIN SELECT RAISE(ABORT, 'item_revision 은 추가 전용이다 — 지우면 복구 경로가 0이 된다'); END;
CREATE TRIGGER item_revision_no_update
BEFORE UPDATE OF item_id, rev, at, session_id, title, body, paths, reason, author ON item_revision
BEGIN SELECT RAISE(ABORT, 'item_revision 은 추가 전용이다 — 개정은 새 rev 로 쌓아라'); END;
CREATE TRIGGER judgment_fts_ins AFTER INSERT ON judgment
BEGIN
  INSERT INTO judgment_fts(rowid, title, body) VALUES (new.rowid, new.title, new.body);
END;
CREATE TRIGGER judgment_no_delete BEFORE DELETE ON judgment
BEGIN
  SELECT RAISE(ABORT, 'judgment 는 삭제할 수 없다');
END;
CREATE TRIGGER judgment_no_update BEFORE UPDATE ON judgment
BEGIN
  SELECT RAISE(ABORT, 'judgment 는 추가 전용이다 — 정정은 새 행 + supersedes 로 남겨라');
END;
COMMIT;
