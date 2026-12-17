package store

import (
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/kweiza/flightdeck/internal/store/pg"
)

// declaredTableRe 는 **사람이 선언한** 표를 찾는다.
//
// ★ `IF NOT EXISTS` 를 반드시 건너뛴다. `schema_version` 하나가 그 형태인데,
// `^CREATE TABLE [a-z_]` 같은 순진한 패턴은 그 한 줄을 놓쳐 21 을 20 으로 센다.
// 이 함정으로 세 세션이 각자 다른 수(21·23·28)를 보고했다 — 패턴에 못박아 둔다.
var declaredTableRe = regexp.MustCompile(
	`(?im)^\s*CREATE\s+(VIRTUAL\s+)?TABLE\s+(?:IF\s+NOT\s+EXISTS\s+)?([A-Za-z_][A-Za-z0-9_]*)`)

// pgDeclaredTables 는 PG 사다리(준비 + 001_baseline.sql + 기준선 위 증분)가 선언하는 표 이름에서 증분이 명시 폐기 규칙으로 걷은 표
// (pg.RetiredOf - 038 의 session_inbox)를 뺀 것을 정렬해 낸다. 걷은 표는 꼴 판정(RetiredOf)이 증분 SQL 에서 읽는다 - 규칙 밖의
// DROP TABLE 은 여기서 안 빠지므로 실제로 깐 DB 를 세는 시험(TestPGLiveSchemaMatchesTheDeclaredList)과 갈려 빨갛다.
func pgDeclaredTables(t *testing.T) []string {
	t.Helper()
	sources := map[string]string{"pg/bootstrap.sql": pg.Bootstrap, "pg/001_baseline.sql": pg.Baseline}
	var retired []string
	for _, st := range pg.Steps {
		sources["pg 증분 "+st.Name] = st.SQL
		if name, ok := pg.RetiredOf(st); ok {
			retired = append(retired, name)
		}
	}
	declared := declaredIn(t, sources)
	for _, name := range retired {
		if !slices.Contains(declared, name) {
			t.Fatalf("증분이 걷은 표 %s 를 사다리가 선언하지 않았다", name)
		}
	}
	return slices.DeleteFunc(declared, func(n string) bool { return slices.Contains(retired, n) })
}

// declaredIn 은 SQL 묶음(이름 → 본문)이 선언하는 표 이름을 정렬해 낸다.
func declaredIn(t *testing.T, sources map[string]string) []string {
	t.Helper()
	seen := make(map[string]string, 32)
	var names []string
	for src, sql := range sources {
		if strings.TrimSpace(sql) == "" {
			t.Fatalf("%s 의 SQL 이 비었다 — //go:embed 가 안 걸렸을 수 있다", src)
		}
		for _, m := range declaredTableRe.FindAllStringSubmatch(sql, -1) {
			name := m[2]
			// ★ 같은 표를 두 자리에서 선언하면 신규 설치와 업그레이드가 다른 모양의
			// DB 를 갖는다(BaseSchemaVersion 주석의 그 경로다). 수를 세기 전에 막는다.
			if prev, dup := seen[name]; dup {
				t.Fatalf("표 %q 가 %s 와 %s 두 자리에서 선언됐다 — 정의는 한 자리에만 둔다", name, prev, src)
			}
			seen[name] = src
			names = append(names, name)
		}
	}
	sort.Strings(names)
	return names
}

// wantTables 는 데이터 모델의 표 이름 전부다 — **PG 기준선이 정본이다.**
//
// ★ 재설계 스펙의 「스키마」 절이 정한 줄기다: 선언 28(SQLite) → PG 기준선 26 → 단위마다 늘어난다.
// 표를 더하거나 지우는 단위는 **이 목록을 고친다.**
var wantTables = []string{
	"account",         // 증분 020 - 사람 계정(로그인 · 역할)
	"answer_delivery", // 증분 043 - 보드 답 하나의 받을 대화 전달 상태(출력 시도 · 수령 · 닫기)
	"attachment",      // 증분 032 - 첨부 바이트 하나를 올린 계정 하나
	"attachment_ref",  // 증분 032 - 카드 · 판단이 첨부를 참조한다
	"board_view",      // 증분 028 - 서버 보드의 저장된 보기(공용 · 개인)
	"board_view_pref", // 증분 028 - 사람마다 보기 탭 순서 · 숨김
	"change_set",
	"claim",
	"conversation_clock",  // 증분 046 - 대화 창 · 방문의 순번 카운터(쓰기 잠금 안에서 올린다)
	"conversation_end",    // 증분 046 - 방문의 끝 관측(표시 · 계측)
	"conversation_launch", // 증분 041 - 대화(기계, cc)의 마지막 띄움 관측(물은 대화 사다리의 자격 재료)
	"conversation_seen",   // 증분 036 - 대화(기계, cc)의 마지막 관측(물은 차례 관문의 생존 재료)
	"conversation_visit",  // 증분 046 - 창마다 대화의 방문 세대(넘겨받기 재료)
	"conversation_window", // 증분 046 - 대화 창의 증표 지문 · 폐기
	"counter",
	"device_code",    // 증분 020 - 기기 코드 흐름(`fd login`) 한 번
	"device_report",  // 증분 031 - 기기 점유(fd agent 실행 하나가 기기의 세션 목록을 맡긴 상태)
	"device_session", // 증분 031 - 기기가 맡긴 세션 하나의 관측
	"event",
	"footprint",
	"idempotency", // SQLite 증분 002
	"invite",      // 증분 020 - 초대 링크
	"item",
	"item_after",
	"item_revision", // SQLite 증분 016
	"job",
	"judgment",
	"judgment_link",
	"landing_queue",          // SQLite 증분 003 — 랜딩 순서 큐
	"landing_queue_resource", // SQLite 증분 008 — 줄 행이 자원 집합을 갖는다
	"machine",
	"notification",         // 증분 029 - 알림(사람 동작 하나 · 쓴 때 받는 계정을 정한 줄)
	"notification_attempt", // 증분 031 - (알림, 받는 계정)을 세션 하나에 울리려는 시도
	"notification_target",  // 증분 029 - 알림의 받는 계정마다 확인 · 처리됨
	"observation_answer",   // 증분 033 - 기기가 발급받은 물음에 한 답(기기마다의 그림자)
	"observation_repo",     // 증분 033 - (기기, 프로젝트)의 마지막 관측
	"observation_want",     // 증분 033 - 서버가 그 기기 · 프로젝트에 발급한 물음
	"observation_worktree", // 증분 033 - 관측의 워크트리 하나(경로 지문 열쇠)
	"password_reset",       // 증분 021 - 암호 재설정 링크
	"pick_eval",
	"project",
	"project_member",              // SQLite 증분 014 — 루트가 멤버 프로젝트 명부를 갖는다
	"project_repo",                // 증분 048 - 프로젝트 키의 저장소 지문(루트 커밋 · 정규화한 원격 주소)
	"project_subproject",          // 증분 024 - 서브 프로젝트 정의(지금값)
	"project_subproject_revision", // 증분 024 - 서브 프로젝트 개정(추가 전용)
	"ref_state",
	"resource_hold",
	"schema_version", // SQLite 에서는 CREATE TABLE IF NOT EXISTS — 순진한 패턴이 놓치는 그 한 줄
	"server_secret",  // 증분 034 - 서버 비밀(화면 탑재 이름의 꼬리)
	"session",
	// session_inbox(SQLite 증분 018, 옛 보드의 세션 받는 곳)는 증분 038 이 걷었다 - 선언은 기준선에 남고 pgDeclaredTables 가 뺀다.
	"session_workspace",
	"signal",
	"snapshot",
	"web_session", // 증분 020 - 웹 로그인 쿠키
	"worker_run",  // 증분 049 - 작업자 run 표시(조정 대화의 Agent 호출 하나 × 카드의 시작 · 끝, 표시 원장만 쓴다)
}

// TestDeclaredTablesMatchDesign 은 설계가 못박은 표 목록을 스키마 쪽에서 지킨다.
//
// ★ 왜 문서가 아니라 여기서 지키나 — `TestToolTableIsTen`(mcpsrv/protocol_test.go) 와 같은
// 규율이다. 표를 **더하는 사람**의 빨간불이 여기서 나야 그 사람이 DESIGN 을 같이 고친다.
// 문서를 읽는 시험은 표를 안 더한 사람까지 세우고, 문서 편집이 도는 동안 계속 빨갛다.
//
// 이름 목록을 통째로 못박는다(수만 세지 않는다). 표 하나를 지우고 하나를 더하면
// 수는 그대로인데 데이터 모델은 달라지고, 그 변경이 리뷰에서 안 보이면 안 된다.
//
// PG 사다리의 선언(56)에서 증분이 걷은 표(1 - 038 의 session_inbox)를 뺀 것 = wantTables(55). DESIGN 「데이터 모델」 절의 「테이블 N개」가
// 이 수다.
func TestDeclaredTablesMatchDesign(t *testing.T) {
	if got := pgDeclaredTables(t); !slices.Equal(got, wantTables) {
		t.Errorf("선언한 표가 %d개다 — 이 시험은 %d개를 안다.\n"+
			"표를 더했거나 지웠으면 **wantTables 와 DESIGN 「데이터 모델」 절의 '테이블 N개' 도 같이 고쳐라**"+
			"(그 숫자가 곧 이 레포의 계약이고, 틀리면 아무도 계약을 검산할 수 없다).\n"+
			"실측: %v\n기대: %v", len(got), len(wantTables), got, wantTables)
	}
}

// TestPGLiveSchemaMatchesTheDeclaredList 는 기준선을 **실제로 깐** PG DB 를 센다.
//
// ★ 선언 목록(TestDeclaredTablesMatchDesign)은 SQL 글자를 세고 여기는 DB 에 남은 것을 센다 - 증분이 표를 걷으면(DROP) 둘이
// 갈린다. PG 는 그림자 표를 만들지 않으므로(pg_trgm 도 표를 안 만든다) 걸러 낼 것 없이 둘이 같아야 한다.
func TestPGLiveSchemaMatchesTheDeclaredList(t *testing.T) {
	live := liveTables(t, newPGStore(t, lockTimeout))
	if !slices.Equal(live, wantTables) {
		t.Fatalf("기준선을 깐 PG DB 의 표가 %d개, 선언은 %d개다.\n실측(DB): %v\n기대(선언): %v",
			len(live), len(wantTables), live, wantTables)
	}
}
