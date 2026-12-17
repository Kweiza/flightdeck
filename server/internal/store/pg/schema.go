// Package pg 는 Postgres 원장의 스키마다.
//
// 두 조각이다. 둘 다 SQL 파일이 정본이고 이 패키지는 그 바이트를 싣기만 한다.
//   - Bootstrap(bootstrap.sql): 초사용자가 DB 하나에 한 번 — 역할 둘, 스키마 public · DB 의 권한, pg_trgm,
//     그리고 이미 있던 앱 역할이 행만 읽고 쓰는 역할인지 재기(아니면 멈춘다).
//   - Baseline(001_baseline.sql): 소유 역할로 — 표 · 인덱스 · 추가 전용 트리거 · 앱 역할의 권한.
//     SQLite 판 18 과 같은 뜻이고 판 번호도 18 이다(BaselineVersion).
//   - Steps(019_*.sql …): 기준선 위 증분. 소유 역할로 하나씩 돈다. SQLite 원장이 운영 원장인 동안은 SQLite 에 오르는
//     증분을 같은 판 번호 · 같은 뜻으로 여기에도 싣는다(019 가 그 첫째, 020 이 계정 · 행위자 칸, 021 이 암호 재설정 링크
//     표, 022 가 항목 담당자 칸이다) - 두 판이 갈리면 store 의 시험이 빨갛다. SQLite 판은 22 에서 멈췄고(이관 판), 그 위
//     증분(023 - 사람 차례 기록의 인덱스, 024 - 서브 프로젝트 정의 · 개정 이력의 새 표 둘, 025 - 항목의 서브 프로젝트 고정 칸과
//     정의 지우기의 고정 셈 칸, 026 - 세션의 띄운 자리 · 사람이 연 세션 칸, 027 - 항목의 부모 칸, 028 - 서버 보드의 저장된 보기 · 탭 순서 표 둘, 029 - 알림 · 알림 대상 표 둘, 030 - 세션의 띄움 기록 칸,
//     031 - 원장 초인종의 기기 점유 · 기기 세션 관측 · 시도 원장 표 셋, 032 - 첨부 · 첨부 참조 표 둘, 033 - 기기 관측 표 넷, 034 - 서버 비밀 표 하나, 035 - 물은 대화의 묶음 칸 셋, 036 - 대화 관측 보존 표 하나,
//     037 - 세션을 대화로 찾는 인덱스, 038 - 옛 보드의 세션 받는 곳 표 session_inbox 를 걷는다, 039 - 넘기기 기록을 항목으로 찾는 인덱스, 040 - 카드를 만든 대화 · 후속이 물려받은 띄운 대화 칸, 041 - 대화의 띄움 관측 표 하나, 042 - 채팅 답 후보 기록을 항목으로 찾는 인덱스, 043 - 보드 답의 전달 상태 표 하나, 044 - 채팅 답 재확인 기록을 항목으로 찾는 인덱스, 045 - 세션 카드의 대화 표지 · 끝난 대화의 미확인 표지 · 채팅 답 엇갈림을 찾는 인덱스 셋, 046 - 대화 창의 증표 · 방문 · 순번 · 끝 표지 표 넷과 살아 있는 선점의 세션 색인, 047 - 계정 단계로 좁힌 원장에서 전환 단계 쓰기의 빈 행위자 칸을 소유자에게 귀속하고 NOT NULL 로 잠그기, 048 - 프로젝트 저장소 지문 표 하나, 049 - 작업자 run 표시 표 하나, 050 - ok 로 닫힌 랜딩 줄 행을 프로젝트 · 닫힌 때로 찾는 인덱스)은
//     Postgres 에만 오른다.
//     인덱스만 더한 증분(IndexOnly)은 이관 판 범위(ImportFloor · ImportCeiling)와 기록을 잃지 않는 내림의 바탕이다. 이관 밖의
//     새 표만 더한 증분(NewTablesOnly)과 기존 표에 NULL 칸만 더한 증분(NewColumnsOnly)은 판 범위의 위쪽(ImportCeiling)과, 그 표가
//     비었을 때 · 그 칸이 모두 NULL 일 때만의 내림을 받는다. 세 갈래를 고르는 자리는 AdditionOf 하나다. 명시 폐기 규칙에 오른 옮기는
//     표 하나를 지우기만 한 증분(RetiredOf - 038)도 판 범위의 위쪽과 내림(그 표를 기준선 꼴 그대로 빈 채로 되살린다)을 받는다. 더하기
//     갈래와 폐기 갈래를 고르는 자리는 ShapeOf 하나다 - 판 범위의 위쪽(ceilingOf)과 store 의 내림이 이것만 부른다.
//
// ★ 판(schema_version 행)을 적는 것은 이 SQL 이 아니라 이전 실행기다 — SQLite 의 schema.sql 이 판 행을 안
// 적고 실행기가 적는 것과 같다.
//
// ★ 이관(SQLite → PG)이 지켜야 할 것. 저장 계층을 PG 로 옮기는 쪽도 여기를 본다. 이관의 순수 규칙은 import.go ·
// verify.go 이고(옮기는 표 목록 · 칸의 뜻 · 사전 검사 · 행 지문 · 순번), 실행은 store 의 ImportSQLite 다.
//   - identity 칼럼 다섯(pick_eval · resource_hold · event · landing_queue 의 id, item_after.seq)은
//     GENERATED ALWAYS 다. 옛 번호를 그대로 넣으려면 OwnerRole 로 `INSERT … OVERRIDING SYSTEM VALUE` 하고,
//     같은 트랜잭션에서 표마다 `ALTER SEQUENCE <pg_get_serial_sequence('<표>', '<칼럼>')> RESTART WITH n+1` 로 번호를
//     맞춘다. n 은 원본에서 이미 발급된 가장 큰 번호다. AUTOINCREMENT 표는 greatest(max(<칼럼>), sqlite_sequence.seq)
//     다 - 지워진 최고 번호도 다시 쓰지 않으므로 max(<칼럼>) 만으로 맞추면 그 번호를 다시 낸다. item_after.seq 는
//     rowid 라 max(rowid) 다. n 이 0 이면(발급된 번호가 없다) 새 시퀀스처럼 1 부터 낸다(Sequence). setval 은 쓰지
//     않는다(트랜잭션에 안 묶여 되감긴 이관이 순번만 바꿔 놓는다).
//   - snapshot 의 기본키는 (project, key_digest) 다(key 의 sha256 계산 칼럼, fd_key_digest). upsert 의 충돌
//     대상도 그것이다. 지문이 같은 다른 키는 넣기 전에 23000(snapshot_key_digest_unique)으로 거절된다.
//   - 선점(claim)을 다시 쓰는 upsert 는 살아 있는 남의 행에서 23505(claim_one_live_holder)로 거절된다.
//   - 준비(Bootstrap)는 DB 의 TEMPORARY 를 PUBLIC 에서 거둔다. DB 단위 권한이라 템플릿으로 복제한 DB 는 물려받지 않는다.
//
// ★ 이 패키지는 store 를 import 하지 않는다. 시험 도우미 storetest 가 이것을 원판 내용으로 싣고, store 의
// 패키지 안 시험이 storetest 를 부른다 — store 를 import 하면 순환이다.
package pg

import (
	_ "embed"
	"regexp"
	"slices"
	"strings"
)

// Bootstrap 은 기준선보다 먼저 초사용자가 돌리는 준비 SQL 이다. 몇 번 돌려도 같다.
//
//go:embed bootstrap.sql
var Bootstrap string

// Baseline 은 SQLite 판 18 과 같은 뜻의 PG 스키마다. 준비를 마친 빈 DB 에서 OwnerRole 로 돈다.
//
//go:embed 001_baseline.sql
var Baseline string

// BaselineVersion 은 Baseline 이 만드는 판이다. 기준선이 접어 넣은 SQLite 판(18)과 같다.
const BaselineVersion = 18

//go:embed 019_event_by_project_kind.sql
var stepEventByProjectKind string

//go:embed 020_accounts.sql
var stepAccounts string

//go:embed 021_password_reset.sql
var stepPasswordReset string

//go:embed 022_item_assignee.sql
var stepItemAssignee string

//go:embed 023_event_human_turn_by_item.sql
var stepEventHumanTurnByItem string

//go:embed 024_project_subproject.sql
var stepProjectSubproject string

//go:embed 025_item_subproject_pin.sql
var stepItemSubprojectPin string

//go:embed 026_session_launch.sql
var stepSessionLaunch string

//go:embed 027_item_parent.sql
var stepItemParent string

//go:embed 028_board_view.sql
var stepBoardView string

//go:embed 029_notification.sql
var stepNotification string

//go:embed 030_session_launched.sql
var stepSessionLaunched string

//go:embed 031_doorbell_attempt.sql
var stepDoorbellAttempt string

//go:embed 032_attachment.sql
var stepAttachment string

//go:embed 033_observation.sql
var stepObservation string

//go:embed 034_server_secret.sql
var stepServerSecret string

//go:embed 035_asker_binding.sql
var stepAskerBinding string

//go:embed 036_conversation_seen.sql
var stepConversationSeen string

//go:embed 037_session_by_conversation.sql
var stepSessionByConversation string

//go:embed 038_session_inbox_retire.sql
var stepSessionInboxRetire string

//go:embed 039_asker_handoff_by_item.sql
var stepAskerHandoffByItem string

//go:embed 040_item_created_cc.sql
var stepItemCreatedCC string

//go:embed 041_conversation_launch.sql
var stepConversationLaunch string

//go:embed 042_answer_candidate_by_item.sql
var stepAnswerCandidateByItem string

//go:embed 043_answer_delivery.sql
var stepAnswerDelivery string

//go:embed 044_answer_reaffirm_by_item.sql
var stepAnswerReaffirmByItem string

//go:embed 045_session_marks_answer_conflict.sql
var stepSessionMarksAnswerConflict string

//go:embed 046_conversation_window.sql
var stepConversationWindow string

// ActorLock 은 행위자 칸 귀속 · 잠금 하나다(047_actor_not_null.sql). 판올림의 증분 47(Steps)과 판올림 밖의 늦은 잠금(store 의
// LockActorColumns - `fd migrate lock-actors`)이 **이 글 하나를** 돈다. 판정(원장의 마지막 인증 단계 표지 · 소유자 · 빈 칸 수)도 이 SQL
// 안에 있어, 두 길이 다른 규칙으로 귀속하거나 잠그지 못한다.
//
//go:embed 047_actor_not_null.sql
var ActorLock string

// ActorLockVersion 은 ActorLock 을 싣는 증분의 판이다 - 이 판 아래 원장에는 늦은 잠금을 돌지 않는다(그 판의 서버는 칸이 비는 쓰기를 한다).
const ActorLockVersion = 47

//go:embed 048_project_repo.sql
var stepProjectRepo string

//go:embed 049_worker_run.sql
var stepWorkerRun string

//go:embed 050_landing_ok_by_project.sql
var stepLandingOKByProject string

// Step 은 기준선 위 증분 하나다. 이전 실행기(store 의 pgMigrations)와 시험 원판(Latest)이 같은 목록을 싣는다.
type Step struct {
	To   int    // 적용 뒤의 판
	Name string // 로그에 남길 이름
	SQL  string // 소유 역할로 한 트랜잭션 안에서 돈다. 판 행은 적지 않는다(실행기의 몫)
}

// Steps 는 기준선 위에 순서대로 얹는 증분 전부다. 판 번호는 BaselineVersion 바로 위부터 빈칸 없이 오른다.
var Steps = []Step{
	{To: 19, Name: "event 를 (project, kind, id) 로 찾는다", SQL: stepEventByProjectKind},
	{To: 20, Name: "계정 · 기기 토큰 · 행위자 칸, 옛 행을 소유자 계정에 귀속", SQL: stepAccounts},
	{To: 21, Name: "암호 재설정 링크 표", SQL: stepPasswordReset},
	{To: 22, Name: "항목 담당자 · 띄운 세션 칸, 사람 차례에는 담당자", SQL: stepItemAssignee},
	{To: 23, Name: "사람 차례 기록을 항목으로 찾는다", SQL: stepEventHumanTurnByItem},
	{To: 24, Name: "서브 프로젝트 정의 · 개정 이력", SQL: stepProjectSubproject},
	{To: 25, Name: "항목 서브 프로젝트 고정 칸", SQL: stepItemSubprojectPin},
	{To: 26, Name: "세션 띄운 자리 · 사람이 연 세션 칸", SQL: stepSessionLaunch},
	{To: 27, Name: "항목 부모 칸", SQL: stepItemParent},
	{To: 28, Name: "서버 보드 저장된 보기 · 사람마다 탭 순서", SQL: stepBoardView},
	{To: 29, Name: "알림 · 알림 대상", SQL: stepNotification},
	{To: 30, Name: "세션 띄움 기록 칸", SQL: stepSessionLaunched},
	{To: 31, Name: "기기 점유 · 기기 세션 관측 · 알림 시도", SQL: stepDoorbellAttempt},
	{To: 32, Name: "첨부 · 첨부 참조", SQL: stepAttachment},
	{To: 33, Name: "기기 관측", SQL: stepObservation},
	{To: 34, Name: "서버 비밀(화면 탑재 이름)", SQL: stepServerSecret},
	{To: 35, Name: "물은 대화의 묶음 칸(띄운 cc · 알림 차례 · 시도 cc)", SQL: stepAskerBinding},
	{To: 36, Name: "대화 관측 보존", SQL: stepConversationSeen},
	{To: 37, Name: "세션을 대화(기계, cc)로 찾는다", SQL: stepSessionByConversation},
	{To: 38, Name: "옛 보드의 세션 받는 곳 표를 걷는다", SQL: stepSessionInboxRetire},
	{To: 39, Name: "넘기기 기록을 항목으로 찾는다", SQL: stepAskerHandoffByItem},
	{To: 40, Name: "카드를 만든 대화 · 후속이 물려받은 띄운 대화 칸", SQL: stepItemCreatedCC},
	{To: 41, Name: "대화의 띄움 관측", SQL: stepConversationLaunch},
	{To: 42, Name: "채팅 답 후보 기록을 항목으로 찾는다", SQL: stepAnswerCandidateByItem},
	{To: 43, Name: "보드 답의 전달 상태", SQL: stepAnswerDelivery},
	{To: 44, Name: "채팅 답 재확인 기록을 항목으로 찾는다", SQL: stepAnswerReaffirmByItem},
	{To: 45, Name: "세션 카드의 대화 표지를 세션으로, 채팅 답 엇갈림을 항목으로 찾는다", SQL: stepSessionMarksAnswerConflict},
	{To: 46, Name: "대화 창의 증표 · 방문 세대 · 끝 표지, 살아 있는 선점을 세션으로 찾는다", SQL: stepConversationWindow},
	{To: ActorLockVersion, Name: "계정 단계 원장의 빈 행위자 칸을 소유자에게 귀속하고 NOT NULL 로 잠근다", SQL: ActorLock},
	{To: 48, Name: "프로젝트 저장소 지문", SQL: stepProjectRepo},
	{To: 49, Name: "작업자 run 표시(시작 · 끝)", SQL: stepWorkerRun},
	{To: 50, Name: "ok 로 닫힌 랜딩 줄 행을 프로젝트 · 닫힌 때로 찾는다", SQL: stepLandingOKByProject},
}

// IndexOnly 는 증분 SQL 이 인덱스를 더하기만 하는가와, 그렇다면 더한 인덱스의 이름(적힌 순서)이다. 순수 함수다. 판 범위의 아래쪽
// (ImportFloor)이 이것만 보고, 위쪽과 store 의 DownSteps 는 ShapeOf(그 안의 AdditionOf)를 거쳐 본다.
//
// ★ 이것이 판 범위 규칙의 바탕이다. 인덱스만 더한 증분은 표 · 칸 · 행을 바꾸지 않으므로 (1) 그 아래 판의 원장도 이관 · 대조가
// 같은 모양으로 받고(ImportFloor), (2) 그 인덱스를 지우고 판 행을 지우면 기록을 잃지 않고 아래 판으로 내린다(store 의
// DownSteps). 내림 SQL 을 손으로 따로 적지 않는다 - 올림에서 읽어 내므로 두 벌이 없다.
// ★ 받는 문장은 `CREATE INDEX <이름> ON …` 꼴뿐이다. 문장마다 그 꼴이어야 하고, 줄 전체가 `--` 주석인 줄과 빈 줄은 건너뛴다(줄
// 끝 주석이 붙은 문장은 안 받는다 - 모르는 꼴은 「인덱스만」이 아니다). UNIQUE 는 안 받는다: 아래 판이 받던 행을 거절하므로
// 옮길 것이 같지 않다. CONCURRENTLY 는 트랜잭션 안에서 못 돈다. IF NOT EXISTS 는 이미 있던 같은 이름의 인덱스를 내림이 지우게
// 된다. 이름은 따옴표 없는 식별자만 받는다.
func IndexOnly(sql string) ([]string, bool) {
	var body []string
	for _, line := range strings.Split(sql, "\n") {
		if t := strings.TrimSpace(line); t != "" && !strings.HasPrefix(t, "--") {
			body = append(body, line)
		}
	}
	var names []string
	for _, st := range strings.Split(strings.Join(body, "\n"), ";") {
		st = strings.TrimSpace(st)
		if st == "" {
			continue
		}
		m := createIndex.FindStringSubmatch(st)
		if m == nil {
			return nil, false
		}
		names = append(names, m[1])
	}
	return names, len(names) > 0
}

// createIndex 는 IndexOnly 가 받는 문장 하나의 꼴이다. 이름 뒤에 곧바로 ON 이 와야 한다 - CONCURRENTLY · IF NOT EXISTS 는 그
// 자리에서 어긋난다.
var createIndex = regexp.MustCompile(`(?is)^CREATE\s+INDEX\s+([a-z_][a-z0-9_]*)\s+ON\s+\S`)

// NewTablesOnly 는 증분 SQL 이 이관 밖의 새 표(PGOnlyTables)만 더하는가와, 그렇다면 만든 표의 이름(적힌 순서)이다. 순수 함수다.
// 판 범위의 위쪽(ImportCeiling)과 store 의 DownSteps 가 AdditionOf 를 거쳐 이것으로 증분을 가른다.
//
// ★ 왜 위쪽이 이것을 받나: 새 표만 더한 증분은 기존 표 · 칸 · 행을 바꾸지 않는다. SQLite 원본에 없는 표라 옮기지 않고, 그 판의
// 대상도 옮길 것(Tables)이 같다 - 대상의 새 표가 있고 비었는지만 따로 잰다(store 의 이관 · 대조가 대상의 실제 판으로 고른다).
// 내림은 그 표가 모두 비었을 때만 표를 지우고 판 행을 지운다 - 행이 있으면 내림이 기록을 잃으므로 거절한다(store 의 downBody).
// ★ 받는 문장은 닫힌 목록이다. 문장마다 아래 넷 가운데 하나여야 하고, 하나라도 다르면 「새 표만」이 아니다:
//   - `CREATE TABLE <새 이름> ( … )` - 괄호 뒤에 아무것도 없다(INHERITS · PARTITION · WITH · TABLESPACE · AS 를 안 받는다).
//     IF NOT EXISTS · TEMP · UNLOGGED 는 안 받는다(이름 뒤에 곧바로 괄호가 와야 한다). 같은 이름을 두 번 만들지 않는다.
//   - `CREATE [UNIQUE] INDEX <이름> ON <이 SQL 이 앞에서 만든 표> ( … ) …`
//   - `CREATE TRIGGER <이름> BEFORE UPDATE|DELETE|TRUNCATE ON <이 SQL 이 앞에서 만든 표> FOR EACH ROW|STATEMENT EXECUTE FUNCTION
//     fd_append_only('<글>')` - 기준선의 추가 전용 트리거 꼴 그대로다.
//   - `GRANT SELECT, INSERT, UPDATE, DELETE ON <이 SQL 이 앞에서 만든 표들> TO fd_app` - 앱 역할에 TRUNCATE 를 안 준다.
//
// ★ 이름은 따옴표 없는 식별자만 받는다. 따옴표 밖의 `"` · `$` · `/*` 가 있으면 안 받는다(따옴표 식별자 · 달러 인용 · 블록 주석).
// `--` 주석은 따옴표 밖에서만 주석이고, `;` 도 따옴표 밖에서만 문장을 가른다.
func NewTablesOnly(sql string) ([]string, bool) {
	stmts, ok := splitStatements(sql)
	if !ok {
		return nil, false
	}
	made := map[string]bool{}
	var tables []string
	for _, st := range stmts {
		if m := createTable.FindStringSubmatch(st); m != nil {
			if made[m[1]] || !wrapped(m[2]) {
				return nil, false
			}
			made[m[1]] = true
			tables = append(tables, m[1])
			continue
		}
		if m := createNewIndex.FindStringSubmatch(st); m != nil {
			if !made[m[2]] {
				return nil, false
			}
			continue
		}
		if m := createAppendOnlyTrigger.FindStringSubmatch(st); m != nil {
			if !made[m[1]] {
				return nil, false
			}
			continue
		}
		if m := grantRowAccess.FindStringSubmatch(st); m != nil {
			for _, n := range strings.Split(m[1], ",") {
				if !made[strings.TrimSpace(n)] {
					return nil, false
				}
			}
			continue
		}
		return nil, false
	}
	return tables, len(tables) > 0
}

// NewTablesWithIndexes 는 판 to 로 오르는 증분 SQL 이 이관 밖의 새 표(NewTablesOnly 의 닫힌 목록)와, 판 to 바로 아래에 이미 있던 표에 건
// 인덱스만 더하는가와, 그렇다면 만든 표(적힌 순서)와 기존 표에 건 인덱스(적힌 순서)다. 순수 함수다. AdditionOf 가 NewTablesOnly 다음에
// 이것을 본다 - 새 표를 더하는 증분이 그 표를 읽는 질의가 탈 기존 표의 색인을 함께 싣는 꼴이다(046).
//
// ★ 기존 표의 문장은 IndexOnly 가 받는 꼴(`CREATE INDEX <이름> ON <표> …` - UNIQUE · CONCURRENTLY · IF NOT EXISTS 없음) 하나뿐이고, <표> 는
// 판 to 바로 아래의 카탈로그에 있는 표다(옮기는 표 · 그보다 먼저 생긴 이관 밖 표). 그 색인은 행을 거절하지 않으므로 기존 표 · 칸 · 행이 그대로다.
// 내림은 새 표 갈래(빈 표 · 생존 표 비우기)와 인덱스 갈래(증분이 만든 꼴일 때만 지운다 - AddedIndexOf)를 함께 받는다. 새 표 없이 기존 표
// 색인만 있으면 IndexOnly 갈래고, 기존 표 색인이 없으면 NewTablesOnly 갈래다 - 둘 다 이 갈래가 아니다.
func NewTablesWithIndexes(sql string, to int) (tables, indexes []string, ok bool) {
	if to <= ImportVersion {
		return nil, nil, false
	}
	stmts, ok := splitStatements(sql)
	if !ok {
		return nil, nil, false
	}
	var rest []string
	for _, st := range stmts {
		m := createIndex.FindStringSubmatch(st)
		if m == nil {
			rest = append(rest, st)
			continue
		}
		on := createNewIndex.FindStringSubmatch(st)
		if on == nil {
			return nil, nil, false
		}
		if _, existing := columnsBefore(on[2], to); !existing {
			rest = append(rest, st) // 이 SQL 이 만든 표의 색인이면 새 표 갈래가 잰다
			continue
		}
		if slices.Contains(indexes, m[1]) {
			return nil, nil, false
		}
		indexes = append(indexes, m[1])
	}
	if len(indexes) == 0 {
		return nil, nil, false
	}
	tables, ok = NewTablesOnly(strings.Join(rest, ";\n"))
	if !ok {
		return nil, nil, false
	}
	return tables, indexes, true
}

// NewTablesOnly 가 받는 문장 꼴이다(BaselineDDL 도 앞 둘을 쓴다). createTable 의 둘째 묶음은 여는 괄호 뒤부터 마지막 닫는 괄호 앞까지다 -
// 그 사이에서 괄호가 닫혀 버리면(괄호 뒤에 무언가가 더 붙은 꼴) wrapped 가 거절한다. createNewIndex 의 첫 묶음은 색인 이름, 둘째는 표다.
var (
	createTable             = regexp.MustCompile(`(?s)^CREATE\s+TABLE\s+([a-z_][a-z0-9_]*)\s*\((.*)\)$`)
	createNewIndex          = regexp.MustCompile(`(?s)^CREATE\s+(?:UNIQUE\s+)?INDEX\s+([a-z_][a-z0-9_]*)\s+ON\s+([a-z_][a-z0-9_]*)\s*\(`)
	createAppendOnlyTrigger = regexp.MustCompile(`(?s)^CREATE\s+TRIGGER\s+[a-z_][a-z0-9_]*\s+BEFORE\s+(?:UPDATE|DELETE|TRUNCATE)\s+ON\s+([a-z_][a-z0-9_]*)\s+FOR\s+EACH\s+(?:ROW|STATEMENT)\s+EXECUTE\s+FUNCTION\s+fd_append_only\('[^']*'\)$`)
	grantRowAccess          = regexp.MustCompile(`(?s)^GRANT\s+SELECT\s*,\s*INSERT\s*,\s*UPDATE\s*,\s*DELETE\s+ON\s+([a-z_][a-z0-9_]*(?:\s*,\s*[a-z_][a-z0-9_]*)*)\s+TO\s+` + AppRole + `$`)
)

// NewColumnsOnly 는 판 to 로 오르는 증분 SQL 이 기존 표에 NULL 칸만 더하는가와, 그렇다면 더한 칸(적힌 순서, Since = to)과 그 칸
// 위에 만든 부분 색인의 이름(적힌 순서)이다. 순수 함수다 - 읽는 것은 SQL 글과 이 패키지의 카탈로그뿐이다. 판 범위의 위쪽
// (ImportCeiling)과 store 의 DownSteps 가 AdditionOf 를 거쳐 이것으로 증분을 가른다.
//
// ★ 왜 위쪽이 이것을 받나: 기본값 없는 NULL 칸은 기존 행을 안 바꾼다(모두 NULL 이다). SQLite 원본에는 그 칸이 없어 옮긴 원장에서는
// 모두 NULL 이고, 옮길 것(Tables)은 같다 - 이관 · 대조는 대상의 실제 판에 있는 그 칸이 증분이 만든 모양 그대로이고 모두 NULL
// 인지만 따로 잰다(store 의 pgOnlyPristine, PGOnlyColumnsAt). 내림은 그 칸이 모두 NULL 일 때만 색인 · 칸을 지운다.
// ★ 받는 문장은 닫힌 목록이다. 문장마다 아래 둘 가운데 하나여야 하고, 하나라도 다르면 「NULL 칸만」이 아니다:
//   - `ALTER TABLE <t> ADD COLUMN <c> text|bigint|boolean [CONSTRAINT <n> CHECK (<c> IS NULL OR <식>)]` - <식> 은 text 면
//     `<c> ~ '<글>'`, bigint 면 `<c> >= 0` 하나다. boolean 은 CHECK 를 안 받는다(참 · 거짓 · NULL 밖의 값이 없어 맬 꼴이 없다 -
//     CHECK 가 붙으면 그것은 값을 거절하는 제약이다). CHECK 가 `<c> IS NULL OR` 로 시작해야 「NULL 행은 늘 통과한다」가 글자로 서고,
//     그래야 「모두 NULL」이 그 판의 온전한 상태다. DEFAULT · NOT NULL · REFERENCES · GENERATED · IF NOT EXISTS · 한 문장에 둘 이상의
//     ADD 는 안 받는다(타입 · 제약 자리 뒤에 아무것도 없어야 한다).
//   - `CREATE INDEX <i> ON <t>(<칸>, …) WHERE <c> IS NOT NULL` - <c> 는 이 SQL 이 앞에서 <t> 에 더한 칸이다. 그 칸이 모두 NULL 이면
//     비어 있는 색인이다. UNIQUE 는 안 받는다(앞으로의 쓰기를 거절하는 제약이 된다).
//
// ★ <t> 는 판 to 바로 아래의 카탈로그에 있는 표다: 옮기는 표(Tables)나 그 판보다 먼저 생긴 이관 밖 표(PGOnlyAt). <c> 는 그 표의
// 카탈로그 칸(옮기는 칸 · 이관 밖 표의 칸 · 그 판보다 먼저 더한 칸)이 아니고, 이 SQL 안에서도 한 번만 더한다. 이관 판 위의
// 증분만 받는다 - 카탈로그는 이관 판의 모양이다.
// ★ 이름은 따옴표 없는 식별자만 받는다(splitStatements 의 ★). 카탈로그의 칸(pgOnlyColumns)이 이 판정의 합과 같은지는 import_test.go
// 가 잰다.
func NewColumnsOnly(sql string, to int) ([]AddedColumn, []string, bool) {
	if to <= ImportVersion {
		return nil, nil, false
	}
	stmts, ok := splitStatements(sql)
	if !ok {
		return nil, nil, false
	}
	added := map[string]map[string]bool{} // 표 → 이 SQL 이 더한 칸
	indexes := map[string]bool{}
	var cols []AddedColumn
	var idx []string
	for _, st := range stmts {
		if m := addNullColumn.FindStringSubmatch(st); m != nil {
			table, col, typ, con, check := m[1], m[2], m[3], m[4], m[5]
			have, ok := columnsBefore(table, to)
			if !ok || have[col] || added[table][col] {
				return nil, nil, false
			}
			kind := Text
			switch typ {
			case "bigint":
				kind = Int
			case "boolean":
				kind = Bool
			}
			if con != "" && !nullCheck(check, col, kind) {
				return nil, nil, false
			}
			if added[table] == nil {
				added[table] = map[string]bool{}
			}
			added[table][col] = true
			cols = append(cols, AddedColumn{Table: table, Col: Column{Name: col, Kind: kind}, Since: to, Check: con})
			continue
		}
		if m := createNullIndex.FindStringSubmatch(st); m != nil {
			name, table, on, where := m[1], m[2], m[3], m[4]
			have, _ := columnsBefore(table, to)
			if indexes[name] || !added[table][where] {
				return nil, nil, false
			}
			for _, c := range strings.Split(on, ",") {
				if c = strings.TrimSpace(c); !have[c] && !added[table][c] {
					return nil, nil, false
				}
			}
			indexes[name] = true
			idx = append(idx, name)
			continue
		}
		return nil, nil, false
	}
	return cols, idx, len(cols) > 0
}

// nullCheck 는 CHECK 몸통 body 가 칸 col 의 닫힌 꼴(NewColumnsOnly 의 ★)인가다. 꼴은 종류마다 하나다: text 는 정규식, bigint 는
// `>= 0`, boolean 은 없다(어떤 CHECK 도 닫힌 꼴이 아니다).
func nullCheck(body, col string, kind Kind) bool {
	m := nullCheckBody.FindStringSubmatch(body)
	if m == nil || m[1] != col || m[2] != col {
		return false
	}
	switch kind {
	case Int:
		return m[3] == "" && m[4] != ""
	case Text:
		return m[3] != "" && m[4] == ""
	}
	return false
}

// NewColumnsOnly 가 받는 문장 꼴이다. addNullColumn 의 다섯째 묶음은 CHECK 의 여는 괄호 뒤부터 마지막 닫는 괄호 앞까지다 - 그
// 몸통은 nullCheckBody 가 통째로 맞아야 한다(닫힌 괄호 뒤에 다른 ADD 가 붙은 꼴은 몸통이 어긋난다).
var (
	addNullColumn   = regexp.MustCompile(`(?s)^ALTER\s+TABLE\s+([a-z_][a-z0-9_]*)\s+ADD\s+COLUMN\s+([a-z_][a-z0-9_]*)\s+(text|bigint|boolean)(?:\s+CONSTRAINT\s+([a-z_][a-z0-9_]*)\s+CHECK\s*\((.*)\))?$`)
	nullCheckBody   = regexp.MustCompile(`(?s)^\s*([a-z_][a-z0-9_]*)\s+IS\s+NULL\s+OR\s+([a-z_][a-z0-9_]*)\s*(?:~\s*('[^']*')|(>=\s*0))\s*$`)
	createNullIndex = regexp.MustCompile(`(?s)^CREATE\s+INDEX\s+([a-z_][a-z0-9_]*)\s+ON\s+([a-z_][a-z0-9_]*)\s*\(\s*([a-z_][a-z0-9_]*(?:\s*,\s*[a-z_][a-z0-9_]*)*)\s*\)\s+WHERE\s+([a-z_][a-z0-9_]*)\s+IS\s+NOT\s+NULL$`)
)

// Addition 은 증분 하나가 기존 표 · 칸 · 행을 바꾸지 않고 더하기만 한 것이다(AdditionOf). 갈래는 셋이다: 인덱스만(Indexes), 이관
// 밖 새 표만(Tables), 기존 표에 NULL 칸만(Columns - 그 칸 위 부분 색인은 Indexes).
type Addition struct {
	Indexes []string      // 더한 인덱스(적힌 순서). 칸 갈래면 새 칸 위의 부분 색인이다
	Tables  []string      // 더한 이관 밖 표(적힌 순서)
	Columns []AddedColumn // 더한 NULL 칸(적힌 순서)
}

// AdditionOf 는 증분 st 가 더하기만 한 것인가와, 그렇다면 더한 것이다. 순수 함수다. 판 범위의 위쪽(ceilingOf)과 store 의 내림
// (DownSteps · downBody)은 이것을 바로 부르지 않고 폐기 갈래(RetiredOf)와 함께 고르는 ShapeOf 하나를 거친다 - 갈래를 고르는 자리가
// 둘이면 한쪽만 새 갈래를 알아 「범위에는 드는데 못 내리는」 판이 생긴다.
//
// ★ 인덱스만 더한 증분은 어느 판이든 받는다(IndexOnly). 새 표 · 새 칸 갈래는 **이관 판 위**의 증분만 받는다: 그 표 · 칸은 SQLite
// 원본에 없어 옮기지 않는 것인데, 이관 판 아래의 새 표 · 칸(021 의 password_reset, 022 의 담당자 칸)은 SQLite 에도 있는 옮기는
// 것이라 그 판 아래로 내리면 이관 카탈로그와 모양이 어긋난다.
func AdditionOf(st Step) (Addition, bool) {
	if names, ok := IndexOnly(st.SQL); ok {
		return Addition{Indexes: names}, true
	}
	if st.To <= ImportVersion {
		return Addition{}, false
	}
	if names, ok := NewTablesOnly(st.SQL); ok {
		return Addition{Tables: names}, true
	}
	if names, idx, ok := NewTablesWithIndexes(st.SQL, st.To); ok {
		return Addition{Tables: names, Indexes: idx}, true
	}
	if cols, idx, ok := NewColumnsOnly(st.SQL, st.To); ok {
		return Addition{Columns: cols, Indexes: idx}, true
	}
	return Addition{}, false
}

// RetiredOf 는 증분 st 가 명시 폐기 규칙(retirements)에 오른 옮기는 표 하나를 지우기만 한 것인가와, 그렇다면 그 표의 이름이다. 순수
// 함수다. 판 범위의 위쪽(ceilingOf)과 store 의 내림은 ShapeOf 를 거쳐 이것을 본다.
//
// ★ 받는 꼴은 하나다: SQL 이 정확히 `DROP TABLE <표>` 한 문장이고(주석 · 빈 줄은 건너뛴다), (st.To, <표>) 가 폐기 규칙의 한 줄과 같다.
// 다른 표를 지우거나, 같은 표라도 다른 판의 증분이거나, 문장이 하나라도 더 붙거나(다른 DROP · 권한 · 칸), IF EXISTS · CASCADE · 스키마
// 한정 이름 · 따옴표 식별자면 아니다 - 그 꼴은 이관 카탈로그(TablesAt)와 내림(기준선 꼴로 되살리기)이 재는 것과 다른 것을 지운다.
// ★ 왜 규칙을 이름으로 적나: 표를 지우는 증분은 행을 버린다. 「버려도 되는 표」는 SQL 꼴이 아니라 판단이라, 그 판단을 판 · 표 한 쌍으로
// 적은 곳(retirements)에 오른 것만 받는다. LeftBehind(SQLite 원본에서 안 옮기는 엔진 · 판 표)와 다른 목록이다.
func RetiredOf(st Step) (string, bool) {
	stmts, ok := splitStatements(st.SQL)
	if !ok || len(stmts) != 1 {
		return "", false
	}
	m := dropTable.FindStringSubmatch(stmts[0])
	if m == nil {
		return "", false
	}
	for _, r := range retirements {
		if r.To == st.To && r.Table == m[1] {
			return r.Table, true
		}
	}
	return "", false
}

// dropTable 은 RetiredOf 가 받는 문장 하나의 꼴이다. 이름 뒤에 아무것도 없어야 한다 - CASCADE · RESTRICT · 둘째 표가 붙으면 어긋난다.
var dropTable = regexp.MustCompile(`^DROP\s+TABLE\s+([a-z_][a-z0-9_]*)$`)

// LockedColumn 은 명시 잠금 규칙(LockOf)이 NOT NULL 로 잠그는 기존 칸 하나다.
type LockedColumn struct{ Table, Column string }

// locks 는 명시 잠금 규칙이다: 판 하나와 그 증분이 NOT NULL 로 잠그는 기존 칸들. 판단이라 판 번호로 적는다(retirements 와 같은 결 -
// 「빈 원장에서 아무것도 안 바꾸고, 채운 값은 아래 판도 받는다」는 SQL 꼴로 못 읽는다).
//
// ★ 047 은 원장의 인증 단계 표지가 「올렸다」일 때만 빈 행위자 칸을 소유자로 채우고 이 여섯 칸을 잠근다(047 머리말). 그래서 (1) 이관 대상(빈
// 원장 - 표지가 없다)에서는 아무것도 안 바꿔 판 범위의 위쪽이 건너고, (2) 내림은 NOT NULL 만 걷으면 판 46 의 모양이다 - 채운 값은 판 46
// 도 받는 값이고 잃을 기록이 아니다(store 의 downBody).
var locks = []struct {
	To      int
	Columns []LockedColumn
}{
	{ActorLockVersion, []LockedColumn{{"machine", "account_id"}, {"session", "account_id"}, {"item", "created_by"},
		{"judgment", "author"}, {"judgment", "via"}, {"item_revision", "author"}}},
}

// LockOf 는 증분 st 가 명시 잠금 규칙(locks)의 판이고 그 칸마다 `ALTER TABLE <표> ALTER COLUMN <칸> SET NOT NULL;` 줄을 싣는가와, 그렇다면
// 잠그는 칸이다. 순수 함수다. 판 범위의 위쪽(ceilingOf)과 store 의 내림은 ShapeOf 를 거쳐 이것을 본다.
//
// ★ 판만 맞고 줄이 하나라도 없으면 아니다 - 규칙과 증분이 다른 칸을 가리키면 내림이 잠그지 않은 칸을 걷거나 잠근 칸을 남긴다.
func LockOf(st Step) ([]LockedColumn, bool) {
	for _, r := range locks {
		if r.To != st.To {
			continue
		}
		for _, c := range r.Columns {
			if !strings.Contains(st.SQL, "ALTER TABLE "+c.Table+" ALTER COLUMN "+c.Column+" SET NOT NULL;") {
				return nil, false
			}
		}
		return slices.Clone(r.Columns), true
	}
	return nil, false
}

// Shape 는 판 범위의 위쪽과 store 의 내림이 받는 증분 하나의 꼴이다: 더하기만 한 것(Addition - 인덱스 · 이관 밖 새 표 · NULL 칸),
// 명시 폐기 규칙의 옮기는 표 하나를 지운 것(Retired), 명시 잠금 규칙의 칸을 잠근 것(Locked). 셋은 함께 차지 않는다.
type Shape struct {
	Addition
	// Retired 는 지운 옮기는 표다(RetiredOf). 비면 더하기 · 잠금 갈래다.
	Retired string
	// Locked 는 NOT NULL 로 잠근 칸이다(LockOf). 비면 더하기 · 폐기 갈래다.
	Locked []LockedColumn
}

// ShapeOf 는 증분 st 의 꼴이다(AdditionOf · RetiredOf · LockOf). 셋 다 아니면 거짓이다. 순수 함수다. 판 범위의 위쪽(ceilingOf)과 store 의 내림
// (DownSteps · downBody)이 **이 하나로** 고른다 - 갈래를 고르는 자리가 둘이면 한쪽만 새 갈래를 알아 「범위에는 드는데 못 내리는」 판이
// 생긴다.
func ShapeOf(st Step) (Shape, bool) {
	if add, ok := AdditionOf(st); ok {
		return Shape{Addition: add}, true
	}
	if t, ok := RetiredOf(st); ok {
		return Shape{Retired: t}, true
	}
	if cols, ok := LockOf(st); ok {
		return Shape{Locked: cols}, true
	}
	return Shape{}, false
}

// BaselineDDL 은 기준선(Baseline)이 표 table 을 만드는 문장들(적힌 순서, 주석을 걷은 것)과 그 문장들이 원장 스키마에 짓는 관계 이름이다:
// `CREATE TABLE <table> ( … )` 하나와 그 표에 거는 `CREATE [UNIQUE] INDEX <이름> ON <table>( … )`. 이름은 표 · 기본키 색인(<table>_pkey -
// Postgres 가 짓는 이름이다) · 명시 색인이다. 순수 함수다. 폐기한 표를 내림이 되살리는 자리(store 의 downBody)가 이것을 그대로 돌린다 -
// 그 표의 꼴을 Go 나 다른 SQL 에 사본으로 두지 않는다.
//
// ★ 기준선에 그 표를 가리키는 다른 문장(트리거 · ALTER · COMMENT · 다른 표의 REFERENCES)이 있으면 거짓이다 - 그것을 빼고 되살리면
// 기준선과 다른 표가 선다. 앱 역할의 권한은 기준선 끝의 `GRANT … ON ALL TABLES IN SCHEMA public` 하나라 여기 오지 않는다(되살리는 자리가
// 그 표 하나에 같은 권한을 따로 준다).
func BaselineDDL(table string) (stmts, names []string, ok bool) {
	all, ok := split(Baseline, true)
	if !ok {
		return nil, nil, false
	}
	mentions := regexp.MustCompile(`\b` + regexp.QuoteMeta(table) + `\b`)
	made := false
	for _, st := range all {
		if m := createTable.FindStringSubmatch(st); m != nil && m[1] == table {
			if made || !wrapped(m[2]) {
				return nil, nil, false
			}
			made = true
			stmts = append(stmts, st)
			names = append(names, table, table+"_pkey")
			continue
		}
		if m := createNewIndex.FindStringSubmatch(st); m != nil && m[2] == table {
			if !made {
				return nil, nil, false
			}
			stmts = append(stmts, st)
			names = append(names, m[1])
			continue
		}
		if mentions.MatchString(st) {
			return nil, nil, false
		}
	}
	return stmts, names, made
}

// wrapped 는 표 몸통(여는 괄호 뒤 · 마지막 닫는 괄호 앞)에서 괄호가 따옴표 밖으로 짝이 맞고 0 아래로 안 내려가는가다.
func wrapped(body string) bool {
	depth, quoted := 0, false
	for _, r := range body {
		switch {
		case r == '\'':
			quoted = !quoted
		case quoted:
		case r == '(':
			depth++
		case r == ')':
			depth--
			if depth < 0 {
				return false
			}
		}
	}
	return depth == 0 && !quoted
}

// splitStatements 는 SQL 을 따옴표 밖의 `;` 로 가른 문장들이다(앞뒤 공백을 걷고 빈 문장은 뺀다). 따옴표 밖의 `--` 는 줄 끝까지
// 주석으로 걷는다. 따옴표 밖의 `"` · `$` · `/*` 나 닫히지 않은 따옴표는 거짓이다 - 모르는 꼴이다.
func splitStatements(sql string) ([]string, bool) { return split(sql, false) }

// split 은 splitStatements 의 몸통이다. dollar 면 따옴표 밖의 `$$ … $$`(태그 없는 달러 인용 - 기준선의 함수 몸통)를 한 덩어리로 그대로
// 싣는다(그 안의 `;` · `--` · 따옴표는 가르지 않는다). 태그 붙은 달러 인용(`$tag$`)이나 닫히지 않은 `$$` 는 거짓이다. 기준선에서 표
// 하나의 문장을 읽는 BaselineDDL 이 dollar 로 부른다 - 증분 판정(NewTablesOnly · NewColumnsOnly · RetiredOf)은 `$` 를 받지 않는다.
func split(sql string, dollar bool) ([]string, bool) {
	var out []string
	var cur strings.Builder
	quoted := false
	flush := func() {
		if s := strings.TrimSpace(cur.String()); s != "" {
			out = append(out, s)
		}
		cur.Reset()
	}
	for i := 0; i < len(sql); i++ {
		c := sql[i]
		if quoted {
			cur.WriteByte(c)
			if c == '\'' {
				quoted = false
			}
			continue
		}
		switch {
		case c == '\'':
			quoted = true
			cur.WriteByte(c)
		case c == '-' && i+1 < len(sql) && sql[i+1] == '-':
			for i < len(sql) && sql[i] != '\n' {
				i++
			}
			cur.WriteByte('\n')
		case dollar && strings.HasPrefix(sql[i:], "$$"):
			end := strings.Index(sql[i+2:], "$$")
			if end < 0 {
				return nil, false
			}
			cur.WriteString(sql[i : i+2+end+2])
			i += 2 + end + 1
		case c == '"' || c == '$' || (c == '/' && i+1 < len(sql) && sql[i+1] == '*'):
			return nil, false
		case c == ';':
			flush()
		default:
			cur.WriteByte(c)
		}
	}
	if quoted {
		return nil, false
	}
	flush()
	return out, true
}

// 역할 이름. SQL 파일이 이 이름을 그대로 쓴다.
const (
	// OwnerRole 은 표 · 함수 · 트리거의 주인이다. 스키마를 바꾸는 이전 실행기가 이 역할로 돈다.
	OwnerRole = "fd_owner"
	// AppRole 은 서버의 역할이다. 행을 읽고 쓰기만 한다.
	AppRole = "fd_app"
)

// Fresh 는 빈 DB 하나를 기준선까지 올리는 SQL 전부다 — 초사용자 연결 하나로 한 번에 돈다.
// 준비는 초사용자로, 기준선은 소유 역할로 돈다(그래야 표의 주인이 소유 역할이다). 이전 실행기의 기준선 단이 이것이다.
func Fresh() string {
	return prepared(Baseline)
}

// Latest 는 빈 DB 하나를 기준선과 그 위 증분 전부(Steps)까지 올리는 SQL 이다 — Fresh 처럼 초사용자 연결 하나로 돌고,
// 증분도 소유 역할로 돈다. 판 행은 적지 않는다. 시험 원판(storetest)이 이것을 그대로 싣는다: 원판이 기준선에서 멈추면
// 지금 판(SchemaVersion)을 적은 시험 DB 가 증분이 만든 것 없이 돈다.
func Latest() string {
	return Through(Steps[len(Steps)-1].To)
}

// Through 는 Latest 의 판 v 꼴이다: 빈 DB 하나를 기준선과 판 v 까지의 증분으로 올리는 SQL(판 행은 적지 않는다). 지금 판이 걷은
// 표(RetiredAt)를 그 표가 있던 판의 원장에서 재는 시험이 쓴다.
func Through(v int) string {
	parts := []string{Baseline}
	for _, s := range Steps {
		if s.To <= v {
			parts = append(parts, s.SQL)
		}
	}
	return prepared(parts...)
}

// prepared 는 준비(초사용자) 뒤에 parts 를 소유 역할로 차례로 돌리는 SQL 하나로 잇는다.
func prepared(parts ...string) string {
	return Bootstrap + "\nSET ROLE " + OwnerRole + ";\n" + strings.Join(parts, "\n") + "\nRESET ROLE;\n"
}
