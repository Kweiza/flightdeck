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
CREATE TABLE change_set (
  project     TEXT NOT NULL REFERENCES project(id),
  base_sha    TEXT NOT NULL,
  head_sha    TEXT NOT NULL,
  paths       TEXT NOT NULL,           -- JSON 배열
  computed_at TEXT NOT NULL,
  PRIMARY KEY (project, base_sha, head_sha)
);
INSERT INTO "change_set"(rowid,"project","base_sha","head_sha","paths","computed_at") VALUES(1,'bench','0123456789abcdef0123456789abcdef01234567','0123456789abcdef0123456789abcdef01234567','[]','2026-12-01T15:45:07.936535Z');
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
INSERT INTO "claim"(rowid,"project","item_id","session_id","at","released_at","force_reason") VALUES(1,'bench','fx-alpha','01M8S4FYTV3Q45WK6M1TH24K8Y','2026-12-01T15:45:07.937613Z','2026-12-01T15:45:07.942641Z',NULL);
INSERT INTO "claim"(rowid,"project","item_id","session_id","at","released_at","force_reason") VALUES(2,'bench','fx-beta','01M8S4FYTXAZSFVMX8AZYYXR5E','2026-12-01T15:45:07.943755Z','2026-12-01T15:45:07.945077Z',NULL);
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
CREATE TABLE event (
  id         INTEGER PRIMARY KEY AUTOINCREMENT,
  at         TEXT NOT NULL,
  project    TEXT,
  session_id TEXT,
  kind       TEXT NOT NULL,
  payload    TEXT NOT NULL DEFAULT '{}'
);
INSERT INTO "event"("id","at","project","session_id","kind","payload") VALUES(1,'2026-12-01T15:45:07.932080Z','bench',NULL,'session.open','{"cc_session":"cc-fixture-00","machine":"fixture-m","tx":"committed","worktree":"/srv/fd-fixture/wt-00"}');
INSERT INTO "event"("id","at","project","session_id","kind","payload") VALUES(2,'2026-12-01T15:45:07.933505Z','bench',NULL,'session.open','{"cc_session":"cc-fixture-01","machine":"fixture-m","tx":"committed","worktree":"/srv/fd-fixture/wt-01"}');
INSERT INTO "event"("id","at","project","session_id","kind","payload") VALUES(3,'2026-12-01T15:45:07.934255Z','bench','01M8S4FYTV3Q45WK6M1TH24K8Y','item.add','{"after":0,"item":"fx-alpha","paths":1,"tx":"committed"}');
INSERT INTO "event"("id","at","project","session_id","kind","payload") VALUES(4,'2026-12-01T15:45:07.934959Z','bench','01M8S4FYTV3Q45WK6M1TH24K8Y','item.add','{"after":0,"item":"fx-beta","paths":1,"tx":"committed"}');
INSERT INTO "event"("id","at","project","session_id","kind","payload") VALUES(5,'2026-12-01T15:45:07.935595Z','bench','01M8S4FYTV3Q45WK6M1TH24K8Y','item.add','{"after":1,"item":"fx-gamma","paths":1,"tx":"committed"}');
INSERT INTO "event"("id","at","project","session_id","kind","payload") VALUES(6,'2026-12-01T15:45:07.937278Z','bench','01M8S4FYTXAZSFVMX8AZYYXR5E','item.pick','{"count":3,"picked":"fx-alpha","picked_count":2,"skipped":1}');
INSERT INTO "event"("id","at","project","session_id","kind","payload") VALUES(7,'2026-12-01T15:45:07.938538Z','bench','01M8S4FYTV3Q45WK6M1TH24K8Y','item.claim','{"dropped_paths":[],"item":"fx-alpha","outside":0,"overlaps":0,"paths":1,"tx":"committed"}');
INSERT INTO "event"("id","at","project","session_id","kind","payload") VALUES(8,'2026-12-01T15:45:07.939314Z','bench','01M8S4FYTV3Q45WK6M1TH24K8Y','judgment.note','{"bytes":42,"item":"fx-alpha","mode":"decision","tx":"committed"}');
INSERT INTO "event"("id","at","project","session_id","kind","payload") VALUES(9,'2026-12-01T15:45:07.940301Z','bench','01M8S4FYTXAZSFVMX8AZYYXR5E','judgment.note','{"bytes":34,"item":"","mode":"ask","tx":"committed"}');
INSERT INTO "event"("id","at","project","session_id","kind","payload") VALUES(10,'2026-12-01T15:45:07.941391Z','bench','01M8S4FYTV3Q45WK6M1TH24K8Y','lane.land','{"mode":"acquire","resources":1,"tx":"committed"}');
INSERT INTO "event"("id","at","project","session_id","kind","payload") VALUES(11,'2026-12-01T15:45:07.941488Z','bench','01M8S4FYTV3Q45WK6M1TH24K8Y','lane.grant','{"resources":1,"row":1,"tx":"committed"}');
INSERT INTO "event"("id","at","project","session_id","kind","payload") VALUES(12,'2026-12-01T15:45:07.942026Z','bench','01M8S4FYTV3Q45WK6M1TH24K8Y','lane.report','{"bytes":16,"mode":"ok","tx":"committed"}');
INSERT INTO "event"("id","at","project","session_id","kind","payload") VALUES(13,'2026-12-01T15:45:07.942896Z','bench','01M8S4FYTV3Q45WK6M1TH24K8Y','item.finish','{"attempted":1,"bytes":47,"count":1,"item":"fx-alpha","linked":0,"mode":"done","tx":"committed"}');
INSERT INTO "event"("id","at","project","session_id","kind","payload") VALUES(14,'2026-12-01T15:45:07.943011Z','bench','01M8S4FYTV3Q45WK6M1TH24K8Y','item.followup_created','{"item":"fx-delta","tx":"committed","why":"이 마무리의 followups 로 만들었다 — 다음 마무리에서 이을 수 있다"}');
INSERT INTO "event"("id","at","project","session_id","kind","payload") VALUES(15,'2026-12-01T15:45:07.944491Z','bench','01M8S4FYTXAZSFVMX8AZYYXR5E','item.claim','{"dropped_paths":[],"item":"fx-beta","outside":0,"overlaps":0,"paths":1,"tx":"committed"}');
INSERT INTO "event"("id","at","project","session_id","kind","payload") VALUES(16,'2026-12-01T15:45:07.945320Z','bench','01M8S4FYTXAZSFVMX8AZYYXR5E','item.finish','{"attempted":0,"bytes":20,"count":0,"item":"fx-beta","linked":0,"mode":"dropped","tx":"committed"}');
INSERT INTO "event"("id","at","project","session_id","kind","payload") VALUES(17,'2026-12-01T15:45:07.946148Z','bench','01M8S4FYTV3Q45WK6M1TH24K8Y','item.label','{"after":["area:docs"],"before":[],"item":"fx-gamma","tx":"committed"}');
INSERT INTO "event"("id","at","project","session_id","kind","payload") VALUES(18,'2026-12-01T15:45:07.947114Z','bench','01M8S4FYTV3Q45WK6M1TH24K8Y','item.amend','{"changed":["title"],"item":"fx-gamma","reason":"제목을 고친다","rev":1,"tx":"committed"}');
INSERT INTO "event"("id","at","project","session_id","kind","payload") VALUES(19,'2026-12-01T15:45:07.947832Z','bench',NULL,'counter.alloc','{"count":1,"mode":"fixture-seq"}');
INSERT INTO "event"("id","at","project","session_id","kind","payload") VALUES(20,'2026-12-01T15:45:07.948248Z','bench',NULL,'counter.alloc','{"count":2,"mode":"fixture-seq"}');
INSERT INTO "event"("id","at","project","session_id","kind","payload") VALUES(21,'2026-12-01T15:45:07.948851Z','bench','01M8S4FYTXAZSFVMX8AZYYXR5E','session.state','{"reason":"","state":"done","tx":"committed"}');
INSERT INTO "event"("id","at","project","session_id","kind","payload") VALUES(22,'2026-12-01T15:45:07.949375Z','gone',NULL,'session.open','{"cc_session":"cc-fixture-gone","machine":"fixture-m","tx":"committed","worktree":"/srv/fd-fixture/gone"}');
INSERT INTO "event"("id","at","project","session_id","kind","payload") VALUES(23,'2026-12-01T15:45:07.949988Z','gone','01M8S4FYVDC49X8G8CY36E85JY','lane.land','{"mode":"acquire","resources":1,"tx":"committed"}');
INSERT INTO "event"("id","at","project","session_id","kind","payload") VALUES(24,'2026-12-01T15:45:07.950083Z','gone','01M8S4FYVDC49X8G8CY36E85JY','lane.grant','{"resources":1,"row":2,"tx":"committed"}');
INSERT INTO "event"("id","at","project","session_id","kind","payload") VALUES(25,'2026-12-01T15:45:07.950580Z','gone','01M8S4FYVDC49X8G8CY36E85JY','lane.report','{"bytes":13,"mode":"ok","tx":"committed"}');
INSERT INTO "event"("id","at","project","session_id","kind","payload") VALUES(26,'2026-12-01T15:45:07.951544Z','gone',NULL,'project.remove','{"project":"gone","tx":"committed"}');
INSERT INTO "event"("id","at","project","session_id","kind","payload") VALUES(27,'2026-12-01T15:45:07.951652Z','gone',NULL,'project.removed','{"actor":"anonymous","counts":{"change_set":0,"claim":0,"counter":0,"event":4,"item":0,"job":0,"judgment":0,"judgment_foreign":0,"landing_queue":1,"pick_eval":0,"ref_state":0,"resource_hold":1,"session":1,"session_workspace":1,"snapshot":0},"reason":"고정본: 지운 발번을 남긴다"}');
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
INSERT INTO "footprint"(rowid,"session_id","path","origin","first_at","last_at") VALUES(1,'01M8S4FYTV3Q45WK6M1TH24K8Y','server/alpha/','claimed','2026-12-01T15:45:07.937613Z','2026-12-01T15:45:07.937613Z');
INSERT INTO "footprint"(rowid,"session_id","path","origin","first_at","last_at") VALUES(2,'01M8S4FYTXAZSFVMX8AZYYXR5E','server/beta.go','claimed','2026-12-01T15:45:07.943755Z','2026-12-01T15:45:07.943755Z');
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
INSERT INTO "idempotency"(rowid,"key","fingerprint","status","ctype","body","at") VALUES(1,'bench-3','f0090992dba0fe37692e3623a53f95bf73d15fdc47f0756089432ba2d7d9686a',201,'application/json; charset=utf-8',X'7B226974656D223A7B2250726F6A656374223A2262656E6368222C224944223A2266782D616C706861222C225469746C65223A22EAB3A0ECA095EBB3B820ECB2AB20ED95ADEBAAA9222C22426F6479223A22EAB280EC838920EAB3A0ECA095EBB3B820EBB3B8EBACB8202D20EBA088EC9DB8EC9D8420ED8384EB8BA4222C225061746873223A5B227365727665722F616C7068612F225D2C224C6162656C73223A5B22617265613A73746F7265225D2C225374617465223A226F70656E222C22436C6F7365526561736F6E223A22222C224C616E646564526566223A22222C22437265617465644174223A22323032362D31322D30315431353A34353A30372E3933343035335A222C22436C6F7365644174223A6E756C6C2C224166746572223A6E756C6C2C224372656174656453657373696F6E223A22222C2241737369676E6565223A22222C22446973706174636865644279223A22227D7D','2026-12-01T15:45:07.934442Z');
INSERT INTO "idempotency"(rowid,"key","fingerprint","status","ctype","body","at") VALUES(2,'bench-4','aec79cd99948c02c95b6fa286c8e5d9dbfac2005dac676d078d7d56fc137dff8',201,'application/json; charset=utf-8',X'7B226974656D223A7B2250726F6A656374223A2262656E6368222C224944223A2266782D62657461222C225469746C65223A226C616E65206D6978656420ED95ADEBAAA9222C22426F6479223A22456E676C69736820626F64792077697468206C616E6520746F6B656E222C225061746873223A5B227365727665722F626574612E676F225D2C224C6162656C73223A5B5D2C225374617465223A226F70656E222C22436C6F7365526561736F6E223A22222C224C616E646564526566223A22222C22437265617465644174223A22323032362D31322D30315431353A34353A30372E3933343831315A222C22436C6F7365644174223A6E756C6C2C224166746572223A6E756C6C2C224372656174656453657373696F6E223A22222C2241737369676E6565223A22222C22446973706174636865644279223A22227D7D','2026-12-01T15:45:07.935103Z');
INSERT INTO "idempotency"(rowid,"key","fingerprint","status","ctype","body","at") VALUES(3,'bench-5','3d36573c5d2d4b74fe0d5b4ea8708148dc0000511aa4220f27a8710339bee025',201,'application/json; charset=utf-8',X'7B226974656D223A7B2250726F6A656374223A2262656E6368222C224944223A2266782D67616D6D61222C225469746C65223A22EB92A4EB94B0EBA5B4EB8A9420ED95ADEBAAA9222C22426F6479223A22EC958CED8C8C20EB92A4EC979020EC98A8EB8BA4222C225061746873223A5B22646F63732F225D2C224C6162656C73223A5B5D2C225374617465223A226F70656E222C22436C6F7365526561736F6E223A22222C224C616E646564526566223A22222C22437265617465644174223A22323032362D31322D30315431353A34353A30372E3933353432395A222C22436C6F7365644174223A6E756C6C2C224166746572223A5B7B224974656D223A2266782D616C706861222C224A6F62223A22222C22534841223A22222C2250726F6A656374223A22227D5D2C224372656174656453657373696F6E223A22222C2241737369676E6565223A22222C22446973706174636865644279223A22227D7D','2026-12-01T15:45:07.935738Z');
INSERT INTO "idempotency"(rowid,"key","fingerprint","status","ctype","body","at") VALUES(4,'bench-7','87a3d28907ccc885b98b8f98a8c092047430be0d96bd9579c9444ea58374a40e',201,'application/json; charset=utf-8',X'7B226A7564676D656E74223A7B224944223A2230314D385334465956324235354E504A57513450315439543952222C2250726F6A656374223A2262656E6368222C2253657373696F6E4944223A2230314D3853344659545633513435574B364D31544832344B3859222C224174223A22323032362D31322D30315431353A34353A30372E393338395A222C224B696E64223A226465636973696F6E222C225469746C65223A22EAB3A0ECA095EBB3B820ED8C90EB8BA820ED9598EB8298222C22426F6479223A22EAB280EC838920EB82B1EBA7903A20EAB3A0ECA095EBB3B820C2B720ED8C90EB8BA820C2B7206C616E65222C2253757065727365646573223A22222C224C696E6B73223A5B7B225461726765744B696E64223A226974656D222C225461726765744944223A2266782D616C706861222C2254617267657450726F6A656374223A22227D2C7B225461726765744B696E64223A2273657373696F6E222C225461726765744944223A2230314D3853344659545633513435574B364D31544832344B3859222C2254617267657450726F6A656374223A22227D5D7D2C22726563697069656E7473223A5B2230314D38533446595458415A5346564D5838415A595958523545225D2C2266726573686E657373223A7B22536F75726365223A22676974222C224F627365727665644174223A22323032362D31322D30315431353A34353A30372E393338395A222C225374616C65223A66616C73657D7D','2026-12-01T15:45:07.939825Z');
INSERT INTO "idempotency"(rowid,"key","fingerprint","status","ctype","body","at") VALUES(5,'bench-8','ec83e2c0a639a18ed88a34afd8ab5604e7ba080e2ffc55e30162b2fe170625e1',201,'application/json; charset=utf-8',X'7B226A7564676D656E74223A7B224944223A2230314D3853344659563446563030585257324844574D56544358222C2250726F6A656374223A2262656E6368222C2253657373696F6E4944223A2230314D38533446595458415A5346564D5838415A595958523545222C224174223A22323032362D31322D30315431353A34353A30372E3934303038385A222C224B696E64223A2261736B222C225469746C65223A226D6978656420EB82B1EBA79020ED8C90EB8BA8222C22426F6479223A22ED98BCED95A9206D6978656420EBB3B8EBACB82C20EBA088EC9DB820EB8C80EAB8B0222C2253757065727365646573223A22222C224C696E6B73223A5B7B225461726765744B696E64223A2273657373696F6E222C225461726765744944223A2230314D38533446595458415A5346564D5838415A595958523545222C2254617267657450726F6A656374223A22227D5D7D2C22726563697069656E7473223A5B2230314D3853344659545633513435574B364D31544832344B3859225D2C2266726573686E657373223A7B22536F75726365223A22676974222C224F627365727665644174223A22323032362D31322D30315431353A34353A30372E3934303038385A222C225374616C65223A66616C73657D7D','2026-12-01T15:45:07.940769Z');
INSERT INTO "idempotency"(rowid,"key","fingerprint","status","ctype","body","at") VALUES(6,'bench-11','37685a65aa7021f8ae1f04d481f3229808e432358707560ea02daf7b09b8a449',200,'application/json; charset=utf-8',X'7B226974656D223A7B2250726F6A656374223A2262656E6368222C224944223A2266782D616C706861222C225469746C65223A22EAB3A0ECA095EBB3B820ECB2AB20ED95ADEBAAA9222C22426F6479223A22EAB280EC838920EAB3A0ECA095EBB3B820EBB3B8EBACB8202D20EBA088EC9DB8EC9D8420ED8384EB8BA4222C225061746873223A5B227365727665722F616C7068612F225D2C224C6162656C73223A5B22617265613A73746F7265225D2C225374617465223A22646F6E65222C22436C6F7365526561736F6E223A22222C224C616E646564526566223A22222C22437265617465644174223A22323032362D31322D30315431353A34353A30372E3933343035335A222C22436C6F7365644174223A22323032362D31322D30315431353A34353A30372E3934323635315A222C224166746572223A6E756C6C2C224372656174656453657373696F6E223A22222C2241737369676E6565223A22222C22446973706174636865644279223A22227D2C226A7564676D656E74223A7B224944223A2230314D385334465956363539505A31345651465841544E334A58222C2250726F6A656374223A2262656E6368222C2253657373696F6E4944223A2230314D3853344659545633513435574B364D31544832344B3859222C224174223A22323032362D31322D30315431353A34353A30372E3934323431365A222C224B696E64223A2268616E646F6666222C225469746C65223A22EC958CED8C8C20EBA788EBACB4EBA6AC222C22426F6479223A22EBA788EBACB4EBA6AC20EBB3B8EBACB8202D20666F6C6C6F77757020ED9598EB8298EBA5BC20EB82A8EAB8B4EB8BA4222C2253757065727365646573223A22222C224C696E6B73223A5B7B225461726765744B696E64223A226974656D222C225461726765744944223A2266782D616C706861222C2254617267657450726F6A656374223A22227D2C7B225461726765744B696E64223A226974656D222C225461726765744944223A2266782D67616D6D61222C2254617267657450726F6A656374223A22227D2C7B225461726765744B696E64223A226974656D222C225461726765744944223A2266782D64656C7461222C2254617267657450726F6A656374223A22227D5D7D2C22666F6C6C6F77757073223A5B7B2250726F6A656374223A2262656E6368222C224944223A2266782D64656C7461222C225469746C65223A22666F6C6C6F77757020ED95ADEBAAA9222C22426F6479223A22ED9B84EC868D20EBB3B8EBACB8222C225061746873223A5B227365727665722F64656C74612F225D2C224C6162656C73223A5B5D2C225374617465223A226F70656E222C22436C6F7365526561736F6E223A22222C224C616E646564526566223A22222C22437265617465644174223A22323032362D31322D30315431353A34353A30372E3934323431365A222C22436C6F7365644174223A6E756C6C2C224166746572223A6E756C6C2C224372656174656453657373696F6E223A2230314D3853344659545633513435574B364D31544832344B3859222C2241737369676E6565223A22222C22446973706174636865644279223A22227D5D2C227374696C6C5F68656C64223A5B5D2C2271756575655F62616C616E6365223A7B22636C6F736564223A312C226164646564223A312C226F70656E223A332C2273746172766564223A302C226F6C64657374223A373630353030302C22726570726F223A7B2246696E6973686573223A312C22466F6C6C6F77757073223A312C2241646473223A307D2C22726570726F5F77696E646F77223A32307D2C2261667465725F63616E646964617465223A2230313233343536373839616263646566303132333435363738396162636465663031323334353637222C2266726573686E657373223A7B22536F75726365223A226462222C224F627365727665644174223A22323032362D31322D30315431353A34353A30372E3934323431365A222C225374616C65223A747275657D7D','2026-12-01T15:45:07.943482Z');
INSERT INTO "idempotency"(rowid,"key","fingerprint","status","ctype","body","at") VALUES(7,'bench-13','a94afe9e4ba53e63f1f595a5017ef7aae93b29006a6f46b3aafcd3773128f7eb',200,'application/json; charset=utf-8',X'7B226974656D223A7B2250726F6A656374223A2262656E6368222C224944223A2266782D62657461222C225469746C65223A226C616E65206D6978656420ED95ADEBAAA9222C22426F6479223A22456E676C69736820626F64792077697468206C616E6520746F6B656E222C225061746873223A5B227365727665722F626574612E676F225D2C224C6162656C73223A5B5D2C225374617465223A2264726F70706564222C22436C6F7365526561736F6E223A22EAB3A0ECA095EBB3B8EC9790EC849C20ECA091EB8A9420EAB088EB9E98222C224C616E646564526566223A22222C22437265617465644174223A22323032362D31322D30315431353A34353A30372E3933343831315A222C22436C6F7365644174223A22323032362D31322D30315431353A34353A30372E3934353038375A222C224166746572223A6E756C6C2C224372656174656453657373696F6E223A22222C2241737369676E6565223A22222C22446973706174636865644279223A22227D2C226A7564676D656E74223A7B224944223A2230314D385334465956385636385044415942324B434832574252222C2250726F6A656374223A2262656E6368222C2253657373696F6E4944223A2230314D38533446595458415A5346564D5838415A595958523545222C224174223A22323032362D31322D30315431353A34353A30372E3934343936375A222C224B696E64223A2268616E646F6666222C225469746C65223A22EBB2A0ED838020ECA091EC9D8C222C22426F6479223A22ECA091EC9D8020EAB98CEB8BAD20EBB3B8EBACB8222C2253757065727365646573223A22222C224C696E6B73223A5B7B225461726765744B696E64223A226974656D222C225461726765744944223A2266782D62657461222C2254617267657450726F6A656374223A22227D5D7D2C227374696C6C5F68656C64223A5B5D2C2271756575655F62616C616E6365223A7B22636C6F736564223A312C226164646564223A302C226F70656E223A322C2273746172766564223A302C226F6C64657374223A393533383030302C22726570726F223A7B2246696E6973686573223A322C22466F6C6C6F77757073223A312C2241646473223A307D2C22726570726F5F77696E646F77223A32307D2C2266726573686E657373223A7B22536F75726365223A226462222C224F627365727665644174223A22323032362D31322D30315431353A34353A30372E3934343936375A222C225374616C65223A747275657D7D','2026-12-01T15:45:07.945663Z');
INSERT INTO "idempotency"(rowid,"key","fingerprint","status","ctype","body","at") VALUES(8,'bench-17','03830fcf941dbc070693ac17982bf009caf6c7c3ef3a381cf80dcfc60c2b904d',200,'application/json; charset=utf-8',X'7B22636F756E746572223A22666978747572652D736571222C2270726F6A656374223A2262656E6368222C2276616C7565223A317D','2026-12-01T15:45:07.947929Z');
INSERT INTO "idempotency"(rowid,"key","fingerprint","status","ctype","body","at") VALUES(9,'bench-18','03830fcf941dbc070693ac17982bf009caf6c7c3ef3a381cf80dcfc60c2b904d',200,'application/json; charset=utf-8',X'7B22636F756E746572223A22666978747572652D736571222C2270726F6A656374223A2262656E6368222C2276616C7565223A327D','2026-12-01T15:45:07.948345Z');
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
INSERT INTO "item"(rowid,"project","id","title","body","paths","labels","state","close_reason","landed_ref","created_at","closed_at","created_by","created_session","assignee","dispatched_by") VALUES(1,'bench','fx-alpha','고정본 첫 항목','검색 고정본 본문 - 레인을 탄다','["server/alpha/"]','["area:store"]','done',NULL,NULL,'2026-12-01T15:45:07.934053Z','2026-12-01T15:45:07.942651Z',NULL,'01M8S4FYTV3Q45WK6M1TH24K8Y',NULL,NULL);
INSERT INTO "item"(rowid,"project","id","title","body","paths","labels","state","close_reason","landed_ref","created_at","closed_at","created_by","created_session","assignee","dispatched_by") VALUES(2,'bench','fx-beta','lane mixed 항목','English body with lane token','["server/beta.go"]','[]','dropped','고정본에서 접는 갈래',NULL,'2026-12-01T15:45:07.934811Z','2026-12-01T15:45:07.945087Z',NULL,'01M8S4FYTV3Q45WK6M1TH24K8Y',NULL,NULL);
INSERT INTO "item"(rowid,"project","id","title","body","paths","labels","state","close_reason","landed_ref","created_at","closed_at","created_by","created_session","assignee","dispatched_by") VALUES(3,'bench','fx-gamma','뒤따르는 항목(고침)','알파 뒤에 온다','["docs/"]','["area:docs"]','open',NULL,NULL,'2026-12-01T15:45:07.935429Z',NULL,NULL,'01M8S4FYTV3Q45WK6M1TH24K8Y',NULL,NULL);
INSERT INTO "item"(rowid,"project","id","title","body","paths","labels","state","close_reason","landed_ref","created_at","closed_at","created_by","created_session","assignee","dispatched_by") VALUES(4,'bench','fx-delta','followup 항목','후속 본문','["server/delta/"]','[]','open',NULL,NULL,'2026-12-01T15:45:07.942416Z',NULL,NULL,'01M8S4FYTV3Q45WK6M1TH24K8Y',NULL,NULL);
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
INSERT INTO "item_revision"(rowid,"project","item_id","rev","at","session_id","title","body","paths","reason","author") VALUES(1,'bench','fx-gamma',1,'2026-12-01T15:45:07.946990Z','01M8S4FYTV3Q45WK6M1TH24K8Y','뒤따르는 항목','알파 뒤에 온다','["docs/"]','제목을 고친다',NULL);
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
INSERT INTO "judgment"(rowid,"id","project","session_id","at","kind","title","body","supersedes","author","via") VALUES(1,'01M8S4FYV2B55NPJWQ4P1T9T9R','bench','01M8S4FYTV3Q45WK6M1TH24K8Y','2026-12-01T15:45:07.938900Z','decision','고정본 판단 하나','검색 낱말: 고정본 · 판단 · lane',NULL,NULL,'session');
INSERT INTO "judgment"(rowid,"id","project","session_id","at","kind","title","body","supersedes","author","via") VALUES(2,'01M8S4FYV4FV00XRW2HDWMVTCX','bench','01M8S4FYTXAZSFVMX8AZYYXR5E','2026-12-01T15:45:07.940088Z','ask','mixed 낱말 판단','혼합 mixed 본문, 레인 대기',NULL,NULL,'session');
INSERT INTO "judgment"(rowid,"id","project","session_id","at","kind","title","body","supersedes","author","via") VALUES(3,'01M8S4FYV659PZ14VQFXATN3JX','bench','01M8S4FYTV3Q45WK6M1TH24K8Y','2026-12-01T15:45:07.942416Z','handoff','알파 마무리','마무리 본문 - followup 하나를 남긴다',NULL,NULL,'session');
INSERT INTO "judgment"(rowid,"id","project","session_id","at","kind","title","body","supersedes","author","via") VALUES(4,'01M8S4FYV8V68PDAYB2KCH2WBR','bench','01M8S4FYTXAZSFVMX8AZYYXR5E','2026-12-01T15:45:07.944967Z','handoff','베타 접음','접은 까닭 본문',NULL,NULL,'session');
CREATE TABLE judgment_link (
  judgment_id TEXT NOT NULL REFERENCES judgment(id) ON DELETE CASCADE,
  target_kind TEXT NOT NULL CHECK (target_kind IN ('item','job','commit','session')),
  target_id   TEXT NOT NULL, target_project TEXT,
  PRIMARY KEY (judgment_id, target_kind, target_id)
);
INSERT INTO "judgment_link"(rowid,"judgment_id","target_kind","target_id","target_project") VALUES(1,'01M8S4FYV2B55NPJWQ4P1T9T9R','item','fx-alpha',NULL);
INSERT INTO "judgment_link"(rowid,"judgment_id","target_kind","target_id","target_project") VALUES(2,'01M8S4FYV2B55NPJWQ4P1T9T9R','session','01M8S4FYTV3Q45WK6M1TH24K8Y',NULL);
INSERT INTO "judgment_link"(rowid,"judgment_id","target_kind","target_id","target_project") VALUES(3,'01M8S4FYV4FV00XRW2HDWMVTCX','session','01M8S4FYTXAZSFVMX8AZYYXR5E',NULL);
INSERT INTO "judgment_link"(rowid,"judgment_id","target_kind","target_id","target_project") VALUES(4,'01M8S4FYV659PZ14VQFXATN3JX','item','fx-alpha',NULL);
INSERT INTO "judgment_link"(rowid,"judgment_id","target_kind","target_id","target_project") VALUES(5,'01M8S4FYV659PZ14VQFXATN3JX','item','fx-gamma',NULL);
INSERT INTO "judgment_link"(rowid,"judgment_id","target_kind","target_id","target_project") VALUES(6,'01M8S4FYV659PZ14VQFXATN3JX','item','fx-delta',NULL);
INSERT INTO "judgment_link"(rowid,"judgment_id","target_kind","target_id","target_project") VALUES(7,'01M8S4FYV8V68PDAYB2KCH2WBR','item','fx-beta',NULL);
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
INSERT INTO "landing_queue"("id","project","session_id","enqueued_at","left_at","left_kind","left_detail") VALUES(1,'bench','01M8S4FYTV3Q45WK6M1TH24K8Y','2026-12-01T15:45:07.941099Z','2026-12-01T15:45:07.941905Z','ok','고정본 랜딩');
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
INSERT INTO "machine"(rowid,"id","hostname","first_seen","last_seen","account_id","name","token_hash","token_prefix","token_origin","issued_at","revoked_at","revoked_by") VALUES(1,'fixture-m','fixture','2026-12-01T15:45:07.931242Z','2026-12-01T15:45:07.949079Z',NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL);
CREATE TABLE password_reset (
  token_hash TEXT NOT NULL PRIMARY KEY,
  account_id TEXT NOT NULL REFERENCES account(id),
  created_by TEXT NOT NULL REFERENCES account(id),   -- 링크를 낸 관리자
  created_at TEXT NOT NULL,
  expires_at TEXT NOT NULL
);
CREATE TABLE pick_eval (
  id         INTEGER PRIMARY KEY AUTOINCREMENT,
  project    TEXT NOT NULL,
  session_id TEXT NOT NULL,
  at         TEXT NOT NULL,
  picked     TEXT,                     -- 묶음 **선두**의 항목 id 또는 NULL(적격 0건)
  rejected   TEXT NOT NULL             -- JSON: [{item, reason_code, detail}]
, picked_with TEXT);
INSERT INTO "pick_eval"("id","project","session_id","at","picked","rejected","picked_with") VALUES(1,'bench','01M8S4FYTXAZSFVMX8AZYYXR5E','2026-12-01T15:45:07.937183Z','fx-alpha','[{"item":"fx-beta","reason_code":"not-top","detail":"적격이지만 추천 묶음에 없다(추천 선두는 fx-alpha, 묶음 2건)"}]','["fx-gamma"]');
CREATE TABLE project (
  id              TEXT PRIMARY KEY,
  path            TEXT NOT NULL,          -- 서버 머신에서의 절대경로
  remote_url      TEXT,                   -- 없어도 Tier A 는 완전히 돈다
  default_branch  TEXT NOT NULL DEFAULT 'main',
  config          TEXT,                   -- .flightdeck.yaml 의 캐시(JSON). 정본은 레포 안의 파일
  config_from_sha TEXT,                   -- 그 캐시를 읽어 온 커밋. 어긋나면 UI 가 낡음을 표시한다
  created_at      TEXT NOT NULL
, pinned_at   TEXT, archived_at TEXT);
INSERT INTO "project"(rowid,"id","path","remote_url","default_branch","config","config_from_sha","created_at","pinned_at","archived_at") VALUES(1,'bench','/srv/fd-fixture/repo',NULL,'wt-00',NULL,NULL,'2026-12-01T15:45:07.931242Z',NULL,NULL);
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
CREATE TABLE ref_state (
  project TEXT NOT NULL REFERENCES project(id),
  ref     TEXT NOT NULL,
  sha     TEXT NOT NULL,
  subject TEXT,
  at      TEXT NOT NULL,               -- 이 값을 관측한 시각. UI 가 신선도를 이걸로 표시한다
  PRIMARY KEY (project, ref)
);
INSERT INTO "ref_state"(rowid,"project","ref","sha","subject","at") VALUES(1,'bench','wt-00','0123456789abcdef0123456789abcdef01234567',NULL,'2026-12-01T15:45:07.943960Z');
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
INSERT INTO "resource_hold"("id","project","resource","session_id","job_id","acquired_at","released_at","force_reason") VALUES(1,'bench','landing','01M8S4FYTV3Q45WK6M1TH24K8Y',NULL,'2026-12-01T15:45:07.941099Z','2026-12-01T15:45:07.941894Z',NULL);
CREATE TABLE schema_version (
  version    INTEGER NOT NULL,
  applied_at TEXT    NOT NULL
);
INSERT INTO "schema_version"(rowid,"version","applied_at") VALUES(1,1,'2026-12-01T15:45:07.912598Z');
INSERT INTO "schema_version"(rowid,"version","applied_at") VALUES(2,2,'2026-12-01T15:45:07.912954Z');
INSERT INTO "schema_version"(rowid,"version","applied_at") VALUES(3,3,'2026-12-01T15:45:07.913379Z');
INSERT INTO "schema_version"(rowid,"version","applied_at") VALUES(4,4,'2026-12-01T15:45:07.913926Z');
INSERT INTO "schema_version"(rowid,"version","applied_at") VALUES(5,5,'2026-12-01T15:45:07.914118Z');
INSERT INTO "schema_version"(rowid,"version","applied_at") VALUES(6,6,'2026-12-01T15:45:07.914296Z');
INSERT INTO "schema_version"(rowid,"version","applied_at") VALUES(7,7,'2026-12-01T15:45:07.915019Z');
INSERT INTO "schema_version"(rowid,"version","applied_at") VALUES(8,8,'2026-12-01T15:45:07.915276Z');
INSERT INTO "schema_version"(rowid,"version","applied_at") VALUES(9,9,'2026-12-01T15:45:07.915742Z');
INSERT INTO "schema_version"(rowid,"version","applied_at") VALUES(10,10,'2026-12-01T15:45:07.915899Z');
INSERT INTO "schema_version"(rowid,"version","applied_at") VALUES(11,11,'2026-12-01T15:45:07.916089Z');
INSERT INTO "schema_version"(rowid,"version","applied_at") VALUES(12,12,'2026-12-01T15:45:07.916441Z');
INSERT INTO "schema_version"(rowid,"version","applied_at") VALUES(13,13,'2026-12-01T15:45:07.916870Z');
INSERT INTO "schema_version"(rowid,"version","applied_at") VALUES(14,14,'2026-12-01T15:45:07.917115Z');
INSERT INTO "schema_version"(rowid,"version","applied_at") VALUES(15,15,'2026-12-01T15:45:07.917632Z');
INSERT INTO "schema_version"(rowid,"version","applied_at") VALUES(16,16,'2026-12-01T15:45:07.917907Z');
INSERT INTO "schema_version"(rowid,"version","applied_at") VALUES(17,17,'2026-12-01T15:45:07.918157Z');
INSERT INTO "schema_version"(rowid,"version","applied_at") VALUES(18,18,'2026-12-01T15:45:07.918398Z');
INSERT INTO "schema_version"(rowid,"version","applied_at") VALUES(19,19,'2026-12-01T15:45:07.918595Z');
INSERT INTO "schema_version"(rowid,"version","applied_at") VALUES(20,20,'2026-12-01T15:45:07.924370Z');
INSERT INTO "schema_version"(rowid,"version","applied_at") VALUES(21,21,'2026-12-01T15:45:07.924790Z');
INSERT INTO "schema_version"(rowid,"version","applied_at") VALUES(22,22,'2026-12-01T15:45:07.926168Z');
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
INSERT INTO "session"(rowid,"id","project","machine_id","worktree","cc_session_id","label","state","blocked_why","opened_at","harness","account_id") VALUES(1,'01M8S4FYTV3Q45WK6M1TH24K8Y','bench','fixture-m','/srv/fd-fixture/wt-00','cc-fixture-00','wt-00','active',NULL,'2026-12-01T15:45:07.931242Z',NULL,NULL);
INSERT INTO "session"(rowid,"id","project","machine_id","worktree","cc_session_id","label","state","blocked_why","opened_at","harness","account_id") VALUES(2,'01M8S4FYTXAZSFVMX8AZYYXR5E','bench','fixture-m','/srv/fd-fixture/wt-01','cc-fixture-01','wt-01','done',NULL,'2026-12-01T15:45:07.932847Z',NULL,NULL);
CREATE TABLE session_inbox (
  session_id TEXT PRIMARY KEY REFERENCES session(id) ON DELETE CASCADE,  -- signal · footprint 와 같다: 카드와 함께 간다
  machine_id TEXT NOT NULL REFERENCES machine(id),
  socket     TEXT NOT NULL CHECK (length(socket) > 0),
  mode       TEXT NOT NULL,                  -- 받는 세션의 권한 모드(빈 값 = 모름)
  seen_at    TEXT NOT NULL                   -- 마지막으로 훅이 적은 때(사람이 볼 기록, 판정에는 안 씀)
);
CREATE TABLE session_workspace (
  session_id TEXT NOT NULL REFERENCES session(id) ON DELETE CASCADE,
  project    TEXT NOT NULL REFERENCES project(id),
  path       TEXT NOT NULL,
  is_primary INTEGER NOT NULL DEFAULT 0,
  PRIMARY KEY (session_id, path)
);
INSERT INTO "session_workspace"(rowid,"session_id","project","path","is_primary") VALUES(1,'01M8S4FYTV3Q45WK6M1TH24K8Y','bench','/srv/fd-fixture/wt-00',1);
INSERT INTO "session_workspace"(rowid,"session_id","project","path","is_primary") VALUES(2,'01M8S4FYTXAZSFVMX8AZYYXR5E','bench','/srv/fd-fixture/wt-01',1);
CREATE TABLE signal (
  session_id TEXT NOT NULL REFERENCES session(id) ON DELETE CASCADE,
  kind       TEXT NOT NULL CHECK (kind IN ('prompt','tool','mcp','commit','push')),
  at         TEXT NOT NULL,
  PRIMARY KEY (session_id, kind)
);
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
INSERT INTO "snapshot"(rowid,"project","key","value","method","evidence","input_digest","computed_at") VALUES(1,'bench','fixture-progress','3/5','manual','고정본 손 판정 근거',NULL,'2026-12-01T15:45:07.947468Z');
CREATE TABLE web_session (
  id_hash      TEXT NOT NULL PRIMARY KEY,
  account_id   TEXT NOT NULL REFERENCES account(id),
  created_at   TEXT NOT NULL,
  expires_at   TEXT NOT NULL,
  last_seen_at TEXT NOT NULL,
  user_agent   TEXT
);
CREATE VIRTUAL TABLE judgment_fts USING fts5(
  title, body, content='judgment', content_rowid='rowid'
);
INSERT INTO "judgment_fts"("judgment_fts") VALUES('rebuild');
DELETE FROM sqlite_sequence;
INSERT INTO sqlite_sequence(name, seq) VALUES('event', 27);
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
