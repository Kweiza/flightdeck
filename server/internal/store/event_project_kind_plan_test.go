package store

import (
	"context"
	"encoding/json"
	"go/ast"
	"go/token"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
)

// event 를 project + kind 로 거르는 문장이 어느 인덱스 범위를 타는지 잠근다(증분 019 의 event_by_project_kind
// (project, kind, id) 와 그 대상이 아닌 문장).
//
// ★ Postgres 는 일반 계획(generic plan)을 강제해서 잰다. 서버는 pgx 의 문 캐시로 이 문장을 prepared 문으로 두고, 서버가
// 여섯 번째 실행부터 일반 계획으로 바꿀 수 있다 - 그 계획은 project 값을 모른다. 인덱스가 없던 때의 일반 계획은 기본키를
// 거꾸로 훑으며 거르는 쪽이었고, 그 프로젝트의 행이 LIMIT 보다 적으면 표 전체를 읽었다. 맞춤 계획(custom)만 재면 그
// 갈래를 못 본다 - 값을 넣은 계획은 project 의 빈도를 알고 다른 인덱스를 고른다.
// ★ plan_cache_mode 는 이 시험의 연결 하나에만 건다(SET, 세션 단위). 서버의 연결 인자(pgSessionParams)에는 없다.

// eventPlan 은 문장이 event 를 읽는 모양으로 지켜야 할 것이다.
type eventPlan int

const (
	// planProjectKind: event 를 event_by_project_kind 의 (project, kind) 범위로만 읽는다.
	planProjectKind eventPlan = iota
	// planProjectKindOrdered: 위에 더해 id 순서를 인덱스에서 받는다(정렬 단계가 없다) - ORDER BY id … LIMIT 이 LIMIT 에서 멈춘다.
	planProjectKindOrdered
	// planProjectKindFromID: 위에 더해 셋째 키(id)의 하한이 범위 조건이다 - 범위를 다 읽고 id 로 사후에 거르지 않는다.
	planProjectKindFromID
	// planWindow: 시각 창(at 하한)으로 자른 인덱스 범위를 탄다 - 프로젝트의 그 종류 이력 전부를 읽고 거르지 않는다.
	planWindow
	// planProjectKindOrWindow: event 를 읽는 범위마다 event_by_project_kind 의 (project, kind) 범위이거나 시각 창 범위다. 「전체」
	// 셈과 창 셈을 한 문장에 둔 집계(AckReach)다.
	planProjectKindOrWindow
	// planHumanTurnByItem: event 를 event_human_turn_by_item(증분 023)의 (project, kind, 항목) 범위로만 읽고 id 순서를 인덱스에서
	// 받는다(정렬 단계가 없다 - LIMIT 1 이 범위 끝 한 행에서 멈춘다). 사람 차례 기록(humanTurnOf)과, 카드 묶음마다 그 범위 끝을 읽는
	// 마지막 진입 · 그 뒤 동작(lastHumanTurnsSQL - 항목 값이 자리표시가 아니라 묶음의 열 t.item)이다.
	planHumanTurnByItem
	// planWindowOnly: event 를 읽는 색인 마디 **모두**가 시각 창(at 하한)으로 자른 범위다 - 창 범위와 (project, kind) 범위를 비트맵으로 겹친
	// 계획(BitmapAnd)도 아니다(그 (project, kind) 쪽이 그 프로젝트의 그 종류 이력 전부를 훑는다). 대시보드의 사람 차례 진입 창
	// (humanTurnWindowSQL)이다.
	planWindowOnly
	// planClaimHistory: event 를 event_by_project_kind 의 범위로만 읽는다 - 이 프로젝트(project = $n)의 선점 종류 범위와 project 가 NULL 인
	// 옛 회수 행(project IS NULL)의 회수 종류 범위다(종류 없는 (project) 범위 · 다른 인덱스 · 표 훑기가 아니다). 선점 이력(claimHistorySQL -
	// ClaimHolderAt · 타임라인이 같은 문장 - 타임라인은 기간 끝까지 읽고 Go 가 기간 시작으로 가른다)이다.
	planClaimHistory
	// planHandoffByItem: event 를 event_asker_handoff_by_item(증분 039 - kind 'item.asker_handoff' 부분 색인)의 (project, 항목) 범위로만
	// 읽고 id 순서를 인덱스에서 받는다. 물은 차례의 셋째 읽기(넘기기 - humanTurnHandoffSQL)다.
	planHandoffByItem
	// planAskedTurnByItem: 물은 차례 일괄(askedTurnsSQL)이다 - 진입 · 경계는 planHumanTurnByItem 의 범위, 넘기기는 planHandoffByItem 의
	// 범위로만 읽는다(카드 묶음의 열 t.item).
	planAskedTurnByItem
	// planCandidateByItem: event 를 event_answer_candidate_by_item(증분 042 - kind 'item.answer_candidate' 부분 색인)의 (project, 항목) 범위로만
	// 읽고 id 순서를 인덱스에서 받는다. 사람 동작의 「지금 후보」 읽기(currentCandidateSQL)다.
	planCandidateByItem
	// planReaffirmByItem: event 를 event_answer_reaffirm_by_item(증분 044 - kind 'item.answer_reaffirm' 부분 색인)의 (project, 항목, id 하한)
	// 범위로만 읽는다. 사람 동작의 「그 대화의 마지막 재확인 순번」 읽기(lastReaffirmSQL)다.
	planReaffirmByItem
	// planConflictByItem: event 를 event_answer_conflict_by_item(증분 045 - kind 'item.answer_conflict' 부분 색인)의 (project, 항목, id 하한)
	// 범위 끝으로만 읽는다. 상세의 「답 엇갈림」 읽기(answerConflictSQL)다.
	planConflictByItem
	// planSessionMarkBySession: event 를 event_session_mark_by_session(증분 045 - 대화 표지 넷의 부분 색인)의 (세션, 종류 글자, 대화 지문 md5) 범위로만
	// 읽고 id 순서를 인덱스에서 받는다(정렬 단계가 없다 - 갈래마다 LIMIT 에서 멈춘다). 세션 묶음의 대화 표지 읽기(sessionMarksSQL)다. 세션 · 대화는
	// 묶음 열(c.sid · c.cc)이라 Index Cond 에 $n 이 안 남는다 - 일반 계획 표지는 그 대신 종류가 글자인지로 본다(kind = $n 이면 이 색인을 못
	// 탄다). 대화가 Index Cond 에 없으면(cc 를 사후 거름) 한 세션 행에 쌓인 앞 대화들의 행을 지금 대화의 행이 나올 때까지 다 훑는다.
	planSessionMarkBySession
	// planUnlinkedByProject: event 를 event_unlinked_by_project(증분 045 - kind 'session.unlinked' 부분 색인)의 (project, at 하한) 범위로만
	// 읽는다 - 그 프로젝트의 미확인 이력 전부((project, kind, id) 범위)도 남의 프로젝트의 창((kind, at) 범위)도 아니다. 진행 화면의 「끝난
	// 대화의 미확인」 읽기(endedUnlinkedSQL)다.
	planUnlinkedByProject
)

// eventPlanStatement 는 잴 문장 하나다. pgArgs 는 EXECUTE 에 넣는 SQL 상수 목록이다. built 는 실행 중에 잇는 문장이다 - 소스에
// 그 글 그대로의 조각이 없고, 만드는 함수가 eventPlanSites 에 있다.
type eventPlanStatement struct {
	name   string
	sql    string
	pgArgs string
	want   eventPlan
	built  bool
}

const planWindowStart = "'2026-01-01T00:00:00.000000Z'"

// eventPlanStatements 는 event 를 project + kind 로 거르는 문장 전부다. 목록이 소스와 같은지는 TestEventPlanStatementsAreListed
// 가 잰다. 실행 중에 잇는 문장(convFinishesSQL)은 IN 목록의 길이 둘을 잰다.
var eventPlanStatements = []eventPlanStatement{
	{"CloseDeclarationsByItem", closeDeclarationsSQL, "'p03', 5000", planProjectKindOrdered, false},
	{"QueueReproduction 마무리 창", reproFinishesSQL, "'p03', 20", planProjectKindOrdered, false},
	{"QueueReproduction 추가", reproAddsSQL, "'p03', 1", planProjectKindFromID, false},
	{"사람 차례 진입(humanTurnOf)", humanTurnEntrySQL, "'p03', 'i63'", planHumanTurnByItem, false},
	{"사람 차례 동작(humanTurnOf)", humanTurnActSQL, "'p03', 'i63', 1", planHumanTurnByItem, false},
	{"물은 차례 경계(askedTurnOf)", humanTurnBoundarySQL, "'p03', 'i63', 1", planHumanTurnByItem, false},
	{"물은 차례 넘기기(askedTurnOf)", humanTurnHandoffSQL, "'p03', 'i63', 1", planHandoffByItem, false},
	{"지금 후보(CurrentCandidate)", currentCandidateSQL, "'p03', 'i63', 1", planCandidateByItem, false},
	{"재확인 순번(LastReaffirmSeq)", lastReaffirmSQL, "'p03', 'i63', 1, 'm1', 'cc1'", planReaffirmByItem, false},
	{"답 엇갈림(AnswerFactsOf)", answerConflictSQL, "'p03', 'i63', 1", planConflictByItem, false},
	{"대화 표지(SessionMarksOf)", sessionMarksSQL, "ARRAY['s3','s4'], ARRAY['cc0','cc1'], 3, " + planWindowStart + ", 32", planSessionMarkBySession, false},
	{"끝난 대화의 미확인(EndedUnlinkedSessions)", endedUnlinkedSQL, "'p03', " + planWindowStart + ", ARRAY['s3','s4'], 21", planUnlinkedByProject, false},
	{"세션 사건(ListSessionEvents)", listSessionEventsSQL, "'s3', 'session.beat', 'session.beat', " + planWindowStart, planWindow, false},
	{"물은 차례 일괄(askedTurnsIn)", askedTurnsSQL, "ARRAY['i63','i64'], 'p03', 'p03', 'p03'", planAskedTurnByItem, false},
	{"마지막 사람 차례 진입 · 동작(칸반 turn_at · back_at)", lastHumanTurnsSQL, "ARRAY['i63','i64'], 'p03', 'p03'", planHumanTurnByItem, false},
	{"AckReach", ackReachSQL, "chr(31), 'p03'" + strings.Repeat(", "+planWindowStart, 4), planProjectKindOrWindow, false},
	{"ConversationLifecycle 카드 하나", convFinishesSQL("?"), "'p03', 's3', " + planWindowStart, planWindow, true},
	{"ConversationLifecycle 카드 셋", convFinishesSQL("?,?,?"), "'p03', 's3', 's23', 's43', " + planWindowStart, planWindow, true},
	{"선점 이력(ClaimHolderAt · 타임라인)", claimHistorySQL, "'p03', '2026-01-02T00:00:00.000000Z', 250001", planClaimHistory, false},
	{"사람 차례 진입 창(대시보드)", humanTurnWindowSQL, "'p03', " + planWindowStart + ", '2026-01-02T00:00:00.000000Z', 20001",
		planWindowOnly, false},
	{"관측 그림자 배치 줄(흘려 읽기)", obsShadowLinesSQL, "'obs.shadow.tally', " + planWindowStart + ", '2026-01-02T00:00:00.000000Z', 'p03', 0, 500",
		planWindowOnly, false},
	{"관측 그림자 최근 불일치", obsShadowRecentSQL, "'obs.disagree', " + planWindowStart + ", '2026-01-02T00:00:00.000000Z', 'p03', 20",
		planWindowOnly, false},
}

// seedProjectKindEvents 는 프로젝트 스물에 걸친 합성 이벤트를 넣는다: 대부분 세션 박동 · 처방이고 마무리 · 추가는 드물다.
// 한 프로젝트의 마무리가 LIMIT(5000)보다 훨씬 적다 - 인덱스가 없을 때 일반 계획이 표 전체를 읽는 모양이다. 대화 표지는 세션 대부분에
// 몇 행씩이고, 세션 하나(s3)에는 대화 마흔이 종류마다 수천 행을 쌓았다 - /clear · 재개가 잦은 오래 산 세션 행의 모양이다.
// Postgres 는 통계가 계획을 고르므로 넣은 뒤 ANALYZE 한다. 값은 합성이다(운영 원장과 무관하다).
const seedProjectKindEventsPG = `
	INSERT INTO event(at, project, session_id, kind, payload)
	SELECT to_char(timestamp '2026-01-01' + i * interval '10 second', 'YYYY-MM-DD"T"HH24:MI:SS.US"Z"'),
	       'p' || lpad((i % 20)::text, 2, '0'), 's' || (i % 900),
	       CASE WHEN i % 167 = 0 THEN 'item.finish' WHEN i % 151 = 0 THEN 'item.add'
	            WHEN i % 7 = 0 THEN 'prescribe' ELSE 'session.beat' END,
	       '{"item":"i' || i || '","mode":"done"}'
	FROM generate_series(1, 60000) AS i;
	INSERT INTO event(at, project, kind, payload)
	SELECT to_char(timestamp '2026-01-01' + i * interval '10 second', 'YYYY-MM-DD"T"HH24:MI:SS.US"Z"'),
	       'p' || lpad((i % 20)::text, 2, '0'), CASE WHEN i % 3 = 0 THEN 'item.human_act' ELSE 'item.human_turn' END,
	       '{"item":"i' || (i % 400) || '","mode":"choose"}'
	FROM generate_series(1, 20000) AS i;
	INSERT INTO event(at, project, kind, payload)
	SELECT to_char(timestamp '2026-01-01' + i * interval '30 second', 'YYYY-MM-DD"T"HH24:MI:SS.US"Z"'),
	       'p' || lpad((i % 20)::text, 2, '0'), 'item.asker_handoff', '{"item":"i' || (i % 400) || '","turn":1,"via":"board"}'
	FROM generate_series(1, 2000) AS i;
	INSERT INTO event(at, project, session_id, kind, payload)
	SELECT to_char(timestamp '2026-01-01' + i * interval '37 second', 'YYYY-MM-DD"T"HH24:MI:SS.US"Z"'),
	       CASE WHEN i % 50 = 1 THEN NULL ELSE 'p' || lpad((i % 20)::text, 2, '0') END, 's' || (i % 900),
	       (ARRAY['item.claim', 'claim.reclaim', 'claim.leave', 'web.item.drop', 'lane.report'])[1 + i % 5],
	       '{"item":"i' || (i % 400) || '","mode":"ok"}'
	FROM generate_series(1, 6000) AS i;
	INSERT INTO event(at, project, kind, payload) VALUES
	       ('2026-01-01T00:00:00.000000Z', 'p03', 'session.beat', 'JSON 이 아니다'),
	       ('2026-01-01T00:00:00.000000Z', 'p03', 'session.beat', '{"item":"\u0000"}');
	INSERT INTO event(at, project, session_id, kind, payload)
	SELECT to_char(timestamp '2026-01-01' + i * interval '41 second', 'YYYY-MM-DD"T"HH24:MI:SS.US"Z"'),
	       'p' || lpad((i % 20)::text, 2, '0'), 's' || (i % 900),
	       (ARRAY['session.ask_mark', 'session.unlinked', 'session.human', 'session.prompt_head'])[1 + i % 4],
	       '{"cc":"cc' || (i % 3) || '","seq":' || i || '}'
	FROM generate_series(1, 4000) AS i;
	INSERT INTO event(at, project, session_id, kind, payload)
	SELECT to_char(timestamp '2026-01-01' + i * interval '13 second', 'YYYY-MM-DD"T"HH24:MI:SS.US"Z"'), 'p03', 's3',
	       (ARRAY['session.ask_mark', 'session.unlinked', 'session.human', 'session.prompt_head'])[1 + i % 4],
	       '{"cc":"cc' || (i / 4 % 40) || '","seq":' || i || '}'
	FROM generate_series(1, 16000) AS i;
	ANALYZE event;`

// planNode 는 EXPLAIN (FORMAT JSON) 의 계획 마디 하나다(쓰는 칸만).
type planNode struct {
	Type      string     `json:"Node Type"`
	Relation  string     `json:"Relation Name"`
	Index     string     `json:"Index Name"`
	IndexCond string     `json:"Index Cond"`
	Filter    string     `json:"Filter"`
	Plans     []planNode `json:"Plans"`
	// EXPLAIN ANALYZE 만 채운다: 마디가 낸 행 수 · 거름으로 버린 행 수(색인이 실제로 몇 행을 훑었나).
	ActualRows float64 `json:"Actual Rows"`
	Filtered   float64 `json:"Rows Removed by Filter"`
	// EXPLAIN (ANALYZE, BUFFERS) 만 채운다: 그 마디(아래 마디 포함)가 공유 버퍼에서 찾은 · 디스크에서 읽은 블록 수.
	SharedHit  float64 `json:"Shared Hit Blocks"`
	SharedRead float64 `json:"Shared Read Blocks"`
}

func (n planNode) walk(f func(planNode)) {
	f(n)
	for _, c := range n.Plans {
		c.walk(f)
	}
}

// pgPlanFault 는 Postgres 계획 하나가 want 를 어기는 까닭이다. 지키면 "" 이다. 순수 함수다 - 판정 자체를 합성 계획으로 따로 잰다
// (TestEventPlanJudgesCatchTheBadShapes).
//
// ★ event 를 읽는 마디만 본다(Relation 이 event 이거나 인덱스 이름이 event_ 로 시작한다). 다른 표(session · judgment)의 마디는
// 이 증분의 몫이 아니다.
func pgPlanFault(root planNode, want eventPlan) string {
	var idx []planNode
	var bad []string
	sorted := false
	root.walk(func(n planNode) {
		switch {
		case n.Type == "Seq Scan" && n.Relation == "event":
			bad = append(bad, "event 를 Seq Scan 으로 읽는다")
		case strings.HasPrefix(n.Index, "event_"):
			idx = append(idx, n)
		case n.Type == "Sort" || n.Type == "Incremental Sort":
			sorted = true
		}
	})
	if len(idx) == 0 {
		bad = append(bad, "event 를 인덱스로 읽는 마디가 없다")
	}
	// 일반 계획이면 값 대신 매개변수가 남는다 - 맞춤 계획을 잰 것이 아님을 여기서 본다.
	generic := false
	for _, n := range idx {
		generic = generic || strings.Contains(n.IndexCond, "$")
	}
	if len(idx) > 0 && !generic && want != planSessionMarkBySession {
		bad = append(bad, "잰 계획이 일반 계획이 아니다(Index Cond 에 $n 이 없다) - plan_cache_mode 가 안 걸렸다")
	}
	switch want {
	case planProjectKind, planProjectKindOrdered, planProjectKindFromID:
		for _, n := range idx {
			if n.Index != "event_by_project_kind" {
				bad = append(bad, n.Type+" "+n.Index+" 로도 읽는다")
			} else if !pgProjectKindRange(n) {
				bad = append(bad, "범위 조건이 project · kind 둘 다가 아니다: "+n.IndexCond)
			} else if want == planProjectKindFromID && !strings.Contains(n.IndexCond, "(id >= $") {
				bad = append(bad, "id 하한이 범위 조건에 없다(범위를 다 읽고 거른다): "+n.IndexCond)
			}
		}
		if want != planProjectKind && sorted {
			bad = append(bad, "id 순서를 인덱스에서 안 받고 다시 정렬한다 - LIMIT 에서 못 멈춘다")
		}
	case planWindow:
		windowed := false
		for _, n := range idx {
			windowed = windowed || pgWindowRange(n)
		}
		if !windowed {
			bad = append(bad, "at 하한으로 자른 인덱스 범위가 없다 - 그 프로젝트의 그 종류 이력을 다 읽고 거른다")
		}
	case planHumanTurnByItem, planHandoffByItem, planAskedTurnByItem, planCandidateByItem, planReaffirmByItem, planConflictByItem:
		for _, n := range idx {
			if why := itemRangeFault(n, want); why != "" {
				bad = append(bad, why)
			}
		}
		if sorted {
			bad = append(bad, "id 순서를 인덱스에서 안 받고 다시 정렬한다 - LIMIT 에서 못 멈춘다")
		}
	case planSessionMarkBySession:
		for _, n := range idx {
			if n.Index != "event_session_mark_by_session" || !strings.Contains(n.IndexCond, "(session_id = c.sid)") ||
				!strings.Contains(n.IndexCond, "(kind = 'session.") || !strings.Contains(n.IndexCond, "(md5(((payload)::json ->> 'cc'::text)) = md5(c.cc))") {
				bad = append(bad, n.Type+" "+n.Index+" 가 (세션, 종류 글자, 대화 지문) 범위가 아니다: "+n.IndexCond)
			} else if !strings.Contains(n.Filter, "(((payload)::json ->> 'cc'::text) = c.cc)") {
				bad = append(bad, n.Type+" "+n.Index+" 가 지문 충돌을 원문 cc 로 다시 거르지 않는다: "+n.Filter)
			}
		}
		if len(idx) != 4 {
			bad = append(bad, "대화 표지 갈래 넷이 저마다 색인 범위를 타지 않는다: "+strconv.Itoa(len(idx))+" 마디")
		}
		if sorted {
			bad = append(bad, "id 순서를 인덱스에서 안 받고 다시 정렬한다 - LIMIT 에서 못 멈춘다")
		}
	case planUnlinkedByProject:
		for _, n := range idx {
			if n.Index != "event_unlinked_by_project" || !strings.Contains(n.IndexCond, "(project = $") || !pgWindowRange(n) {
				bad = append(bad, n.Type+" "+n.Index+" 가 (프로젝트, at 하한) 범위가 아니다: "+n.IndexCond)
			}
		}
	case planClaimHistory:
		for _, n := range idx {
			if n.Index != "event_by_project_kind" || !strings.Contains(n.IndexCond, "(kind = ") ||
				!strings.Contains(n.IndexCond, "(project = $") && !strings.Contains(n.IndexCond, "(project IS NULL)") {
				bad = append(bad, n.Type+" "+n.Index+" 가 (이 프로젝트 · NULL, 선점 종류) 범위가 아니다: "+n.IndexCond)
			}
		}
	case planWindowOnly:
		for _, n := range idx {
			if !pgWindowRange(n) {
				bad = append(bad, n.Type+" "+n.Index+" 가 창 범위가 아니다(그 종류 이력을 훑는다): "+n.IndexCond)
			}
		}
	case planProjectKindOrWindow:
		for _, n := range idx {
			if !pgProjectKindRange(n) && !pgWindowRange(n) {
				bad = append(bad, n.Type+" "+n.Index+" 가 (project, kind) 범위도 창 범위도 아니다: "+n.IndexCond)
			}
		}
	}
	return strings.Join(bad, "; ")
}

// itemRangeFault 는 항목 범위 계획(planHumanTurnByItem · planHandoffByItem · planAskedTurnByItem)의 마디 하나가 어긋난 까닭이다(맞으면 "").
// 사람 차례 색인은 (project, kind 'item.human_*', 항목), 넘기기 색인(부분 색인 - kind 는 색인의 조건)은 (project, 항목) 범위여야 한다.
func itemRangeFault(n planNode, want eventPlan) string {
	item := strings.Contains(n.IndexCond, "->> 'item'::text) = $") || strings.Contains(n.IndexCond, "->> 'item'::text) = t.item)")
	project := strings.Contains(n.IndexCond, "(project = $")
	switch {
	case n.Index == "event_human_turn_by_item" && want != planHandoffByItem && want != planCandidateByItem && want != planReaffirmByItem &&
		want != planConflictByItem:
		if !project || !strings.Contains(n.IndexCond, "(kind = 'item.human_") || !item {
			return "범위 조건이 project · kind · 항목 셋 다가 아니다: " + n.IndexCond
		}
	case n.Index == "event_asker_handoff_by_item" && want != planHumanTurnByItem && want != planCandidateByItem && want != planReaffirmByItem &&
		want != planConflictByItem:
		if !project || !item {
			return "넘기기 범위 조건이 project · 항목 둘 다가 아니다: " + n.IndexCond
		}
	case n.Index == "event_answer_candidate_by_item" && want == planCandidateByItem:
		if !project || !item {
			return "후보 범위 조건이 project · 항목 둘 다가 아니다: " + n.IndexCond
		}
	case n.Index == "event_answer_reaffirm_by_item" && want == planReaffirmByItem:
		if !project || !item || !strings.Contains(n.IndexCond, "(id > $") {
			return "재확인 범위 조건이 project · 항목 · id 하한 셋 다가 아니다: " + n.IndexCond
		}
	case n.Index == "event_answer_conflict_by_item" && want == planConflictByItem:
		if !project || !item || !strings.Contains(n.IndexCond, "(id > $") {
			return "엇갈림 범위 조건이 project · 항목 · id 하한 셋 다가 아니다: " + n.IndexCond
		}
	default:
		return n.Type + " " + n.Index + " 로도 읽는다"
	}
	return ""
}

// pgProjectKindRange 는 마디가 event_by_project_kind 의 (project, kind) 범위인가다.
func pgProjectKindRange(n planNode) bool {
	return n.Index == "event_by_project_kind" && strings.Contains(n.IndexCond, "(project = ") && strings.Contains(n.IndexCond, "(kind = ")
}

// pgWindowRange 는 마디의 범위 조건에 at 하한(매개변수)이 있는가다.
func pgWindowRange(n planNode) bool { return strings.Contains(n.IndexCond, "(at >= $") }

func TestEventPlanStatementsHoldTheirPlan(t *testing.T) {
	t.Run("postgres 일반 계획", func(t *testing.T) {
		ctx := context.Background()
		s := newPGStore(t, lockTimeout)
		pgExec(t, s, seedProjectKindEventsPG)
		c, err := s.db.raw.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		simple := pgx.QueryExecModeSimpleProtocol // PREPARE · EXECUTE 를 서버의 SQL 로 보낸다(드라이버의 prepared 문이 아니다)
		if _, err := c.ExecContext(ctx, `SET plan_cache_mode = force_generic_plan`, simple); err != nil {
			t.Fatal(err)
		}
		for i, st := range eventPlanStatements {
			t.Run(st.name, func(t *testing.T) {
				bound, err := enginePG.bind(st.sql)
				if err != nil {
					t.Fatal(err)
				}
				name := "pk" + strconv.Itoa(i)
				if _, err := c.ExecContext(ctx, "PREPARE "+name+" AS "+bound, simple); err != nil {
					t.Fatalf("PREPARE: %v", err)
				}
				var raw string
				if err := c.QueryRowContext(ctx, "EXPLAIN (FORMAT JSON) EXECUTE "+name+"("+st.pgArgs+")", simple).Scan(&raw); err != nil {
					t.Fatalf("EXPLAIN: %v", err)
				}
				var plans []struct {
					Plan planNode `json:"Plan"`
				}
				if err := json.Unmarshal([]byte(raw), &plans); err != nil || len(plans) != 1 {
					t.Fatalf("계획을 못 읽었다(%v): %s", err, raw)
				}
				if why := pgPlanFault(plans[0].Plan, st.want); why != "" {
					t.Fatalf("일반 계획이 어긋났다 - %s:\n%s", why, raw)
				}
			})
		}
	})
}

// TestEventPlanJudgesCatchTheBadShapes 는 판정이 어긋난 계획을 실제로 잡는지 합성 계획으로 잰다 - 판정이 무르면 위 시험이
// 초록으로 숨는다. 모양은 리뷰가 짚은 갈래다: id 하한이 사후 거름으로 밀린 계획, 창 없이 프로젝트 이력을 다 읽는 계획.
func TestEventPlanJudgesCatchTheBadShapes(t *testing.T) {
	pk := func(cond string) planNode {
		return planNode{Type: "Bitmap Index Scan", Index: "event_by_project_kind", IndexCond: cond}
	}
	heap := func(kids ...planNode) planNode {
		return planNode{Type: "Bitmap Heap Scan", Relation: "event", Plans: kids}
	}
	// markPlan 은 대화 표지 갈래 넷의 계획이다 - 갈래마다 (세션, 종류 글자) 범위에 cc 조건(빈 글이면 없음)을 더한다.
	const markCC = " AND (md5(((payload)::json ->> 'cc'::text)) = md5(c.cc))"
	const markRecheck = "(((payload)::json ->> 'cc'::text) = c.cc)"
	markPlanF := func(cc, filter string) planNode {
		var arms []planNode
		for _, k := range []string{"ask_mark", "human", "prompt_head", "unlinked"} {
			arms = append(arms, planNode{Type: "Limit", Plans: []planNode{{Type: "Index Scan Backward", Index: "event_session_mark_by_session",
				IndexCond: "((session_id = c.sid) AND (kind = 'session." + k + "'::text)" + cc + ")", Filter: filter}}})
		}
		return planNode{Type: "Nested Loop", Plans: []planNode{{Type: "Function Scan"}, {Type: "Append", Plans: arms}}}
	}
	markPlan := func(cc string) planNode { return markPlanF(cc, markRecheck) }
	good := map[eventPlan]planNode{
		planProjectKindFromID: heap(pk("((project = $1) AND (kind = 'item.add'::text) AND (id >= $2))")),
		planHumanTurnByItem: {Type: "Limit", Plans: []planNode{{Type: "Index Scan", Index: "event_human_turn_by_item",
			IndexCond: "((project = $1) AND (kind = 'item.human_act'::text) AND (((payload)::json ->> 'item'::text) = $2) AND (id > $3))"}}},
		planHandoffByItem: {Type: "Limit", Plans: []planNode{{Type: "Index Scan Backward", Index: "event_asker_handoff_by_item",
			IndexCond: "((project = $1) AND (((payload)::json ->> 'item'::text) = $2) AND (id > $3))"}}},
		planCandidateByItem: {Type: "Limit", Plans: []planNode{{Type: "Index Scan Backward", Index: "event_answer_candidate_by_item",
			IndexCond: "((project = $1) AND (((payload)::json ->> 'item'::text) = $2) AND (id > $3))"}}},
		planReaffirmByItem: {Type: "Aggregate", Plans: []planNode{{Type: "Index Scan", Index: "event_answer_reaffirm_by_item",
			IndexCond: "((project = $1) AND (((payload)::json ->> 'item'::text) = $2) AND (id > $3))"}}},
		planConflictByItem: {Type: "Limit", Plans: []planNode{{Type: "Index Scan Backward", Index: "event_answer_conflict_by_item",
			IndexCond: "((project = $1) AND (((payload)::json ->> 'item'::text) = $2) AND (id > $3))"}}},
		planAskedTurnByItem: {Type: "Nested Loop", Plans: []planNode{
			{Type: "Index Scan", Index: "event_human_turn_by_item",
				IndexCond: "((project = $2) AND (kind = 'item.human_turn'::text) AND (((payload)::json ->> 'item'::text) = t.item))"},
			{Type: "Index Scan", Index: "event_asker_handoff_by_item",
				IndexCond: "((project = $4) AND (((payload)::json ->> 'item'::text) = t.item) AND (id > GREATEST(COALESCE(e.id, 0))))"}}},
		planSessionMarkBySession: markPlan(markCC),
		planUnlinkedByProject: {Type: "Limit", Plans: []planNode{{Type: "Nested Loop", Plans: []planNode{
			{Type: "Index Scan", Index: "event_unlinked_by_project", IndexCond: "((project = $1) AND (at >= $2))"},
			{Type: "Index Scan", Index: "session_pkey", IndexCond: "(id = e.session_id)"}}}}},
		planClaimHistory: {Type: "Sort", Plans: []planNode{heap(planNode{Type: "BitmapOr", Plans: []planNode{
			pk("((project = $1) AND (kind = ANY ('{item.claim,item.finish}'::text[])))"),
			pk("((project IS NULL) AND (kind = ANY ('{claim.reclaim,web.claim.reclaim}'::text[])))"),
		}})}},
		planWindowOnly: {Type: "Limit", Plans: []planNode{heap(planNode{Type: "Bitmap Index Scan", Index: "event_by_kind",
			IndexCond: "((kind = 'item.human_turn'::text) AND (at >= $2) AND (at < $3))"})}},
		planWindow: {Type: "Sort", Plans: []planNode{heap(planNode{Type: "BitmapAnd", Plans: []planNode{
			pk("((project = $1) AND (kind = 'item.finish'::text))"),
			{Type: "Bitmap Index Scan", Index: "event_by_session", IndexCond: "((session_id = $2) AND (at >= $3))"},
		}})}},
	}
	for want, plan := range good {
		if why := pgPlanFault(plan, want); why != "" {
			t.Errorf("맞는 합성 계획(%d)을 거절했다: %s", want, why)
		}
	}
	for _, c := range []struct {
		name string
		plan planNode
		want eventPlan
	}{
		{"id 하한이 사후 거름", heap(pk("((project = $1) AND (kind = 'item.add'::text))")), planProjectKindFromID},
		{"창 없이 프로젝트 이력", heap(pk("((project = $1) AND (kind = 'item.finish'::text))")), planWindow},
		{"표 훑기", planNode{Type: "Seq Scan", Relation: "event"}, planWindow},
		{"다른 인덱스", heap(planNode{Type: "Bitmap Index Scan", Index: "event_by_kind", IndexCond: "(kind = $1)"}), planProjectKind},
		{"창 없는 다른 인덱스", heap(planNode{Type: "Bitmap Index Scan", Index: "event_by_kind", IndexCond: "(kind = $1)"}),
			planProjectKindOrWindow},
		{"다시 정렬", planNode{Type: "Sort", Plans: []planNode{heap(pk("((project = $1) AND (kind = 'x'::text))"))}}, planProjectKindOrdered},
		{"맞춤 계획", heap(pk("((project = 'p03'::text) AND (kind = 'item.add'::text) AND (id >= '1'::bigint))")), planProjectKindFromID},
		{"항목 없는 (project, kind) 범위", heap(pk("((project = $1) AND (kind = 'item.human_turn'::text))")), planHumanTurnByItem},
		{"항목을 사후 거름", planNode{Type: "Index Scan", Index: "event_human_turn_by_item",
			IndexCond: "((project = $1) AND (kind = 'item.human_turn'::text))"}, planHumanTurnByItem},
		{"선점 이력을 종류 없이", heap(pk("((project = $1))")), planClaimHistory},
		{"선점 이력을 다른 인덱스로", heap(planNode{Type: "Bitmap Index Scan", Index: "event_by_kind",
			IndexCond: "((kind = ANY ('{item.claim}'::text[])) AND (at < $2))"}), planClaimHistory},
		{"선점 이력의 NULL 범위를 종류 없이", heap(planNode{Type: "BitmapOr", Plans: []planNode{
			pk("((project = $1) AND (kind = ANY ('{item.claim}'::text[])))"), pk("((project IS NULL))")}}), planClaimHistory},
		{"창 범위와 (project, kind) 범위의 비트맵 겹침", heap(planNode{Type: "BitmapAnd", Plans: []planNode{
			pk("((project = $1) AND (kind = 'item.human_turn'::text))"),
			{Type: "Bitmap Index Scan", Index: "event_by_kind", IndexCond: "((kind = 'item.human_turn'::text) AND (at >= $2) AND (at < $3))"}}}),
			planWindowOnly},
		{"창 없이 (project, kind, id) 차례", planNode{Type: "Limit", Plans: []planNode{{Type: "Index Scan", Index: "event_by_project_kind",
			IndexCond: "((project = $1) AND (kind = 'item.human_turn'::text))"}}}, planWindowOnly},
		{"넘기기를 (project, kind) 범위로", heap(pk("((project = $1) AND (kind = 'item.asker_handoff'::text))")), planHandoffByItem},
		{"넘기기를 사람 차례 색인으로", planNode{Type: "Index Scan", Index: "event_human_turn_by_item",
			IndexCond: "((project = $1) AND (kind = 'item.human_turn'::text) AND (((payload)::json ->> 'item'::text) = $2))"}, planHandoffByItem},
		{"넘기기 항목을 사후 거름", planNode{Type: "Index Scan", Index: "event_asker_handoff_by_item", IndexCond: "(project = $1)"},
			planHandoffByItem},
		{"후보를 (project, kind) 범위로", heap(pk("((project = $1) AND (kind = 'item.answer_candidate'::text))")), planCandidateByItem},
		{"후보를 넘기기 색인으로", planNode{Type: "Index Scan", Index: "event_asker_handoff_by_item",
			IndexCond: "((project = $1) AND (((payload)::json ->> 'item'::text) = $2))"}, planCandidateByItem},
		{"후보 항목을 사후 거름", planNode{Type: "Index Scan", Index: "event_answer_candidate_by_item", IndexCond: "(project = $1)"},
			planCandidateByItem},
		{"재확인을 종류 색인으로", planNode{Type: "Index Scan", Index: "event_by_kind", IndexCond: "(kind = 'item.answer_reaffirm'::text)"},
			planReaffirmByItem},
		{"재확인을 (project, kind) 범위로", heap(pk("((project = $1) AND (kind = 'item.answer_reaffirm'::text) AND (id > $2))")), planReaffirmByItem},
		{"엇갈림을 종류 색인으로", planNode{Type: "Sort", Plans: []planNode{{Type: "Index Scan", Index: "event_by_kind",
			IndexCond: "(kind = 'item.answer_conflict'::text)"}}}, planConflictByItem},
		{"엇갈림 id 하한을 사후 거름", planNode{Type: "Index Scan Backward", Index: "event_answer_conflict_by_item",
			IndexCond: "((project = $1) AND (((payload)::json ->> 'item'::text) = $2))"}, planConflictByItem},
		{"재확인 id 하한을 사후 거름", planNode{Type: "Index Scan", Index: "event_answer_reaffirm_by_item",
			IndexCond: "((project = $1) AND (((payload)::json ->> 'item'::text) = $2))"}, planReaffirmByItem},
		{"사람 차례 읽기가 넘기기 색인을 탐", planNode{Type: "Index Scan", Index: "event_asker_handoff_by_item",
			IndexCond: "((project = $1) AND (((payload)::json ->> 'item'::text) = $2))"}, planHumanTurnByItem},
		{"일괄의 넘기기를 표 훑기로", planNode{Type: "Nested Loop", Plans: []planNode{{Type: "Index Scan", Index: "event_human_turn_by_item",
			IndexCond: "((project = $2) AND (kind = 'item.human_turn'::text) AND (((payload)::json ->> 'item'::text) = t.item))"},
			{Type: "Seq Scan", Relation: "event"}}}, planAskedTurnByItem},
		{"대화 표지를 세션 색인으로(종류 매개변수)", planNode{Type: "Limit", Plans: []planNode{{Type: "Index Scan Backward", Index: "event_by_session",
			IndexCond: "(session_id = $1)"}}}, planSessionMarkBySession},
		{"대화 표지를 종류 색인으로", planNode{Type: "Limit", Plans: []planNode{{Type: "Index Scan Backward", Index: "event_by_kind",
			IndexCond: "(kind = 'session.ask_mark'::text)"}}}, planSessionMarkBySession},
		{"대화 표지 범위에 종류가 없음", planNode{Type: "Limit", Plans: []planNode{{Type: "Index Scan Backward", Index: "event_session_mark_by_session",
			IndexCond: "((session_id = c.sid) AND (md5(((payload)::json ->> 'cc'::text)) = md5(c.cc)))"}}}, planSessionMarkBySession},
		{"대화 표지의 대화를 사후 거름(옛 (세션, 종류, id) 색인)", markPlan(""), planSessionMarkBySession},
		{"대화 표지의 대화를 원문 키로(지문 아닌 옛 045 색인)", markPlan(" AND (((payload)::json ->> 'cc'::text) = c.cc)"), planSessionMarkBySession},
		{"대화 표지의 지문 충돌을 원문으로 다시 안 거름", markPlanF(markCC, ""), planSessionMarkBySession},
		{"끝난 대화의 미확인을 프로젝트 이력으로", heap(pk("((project = $1) AND (kind = 'session.unlinked'::text))")), planUnlinkedByProject},
		{"끝난 대화의 미확인을 모든 프로젝트 창으로", heap(planNode{Type: "Bitmap Index Scan", Index: "event_by_kind",
			IndexCond: "((kind = 'session.unlinked'::text) AND (at >= $2))"}), planUnlinkedByProject},
		{"끝난 대화의 미확인을 창 없이", planNode{Type: "Index Scan", Index: "event_unlinked_by_project", IndexCond: "(project = $1)"},
			planUnlinkedByProject},
		{"항목 범위를 다시 정렬", planNode{Type: "Sort", Plans: []planNode{{Type: "Index Scan", Index: "event_human_turn_by_item",
			IndexCond: "((project = $1) AND (kind = 'item.human_act'::text) AND (((payload)::json ->> 'item'::text) = $2))"}}},
			planHumanTurnByItem},
	} {
		if pgPlanFault(c.plan, c.want) == "" {
			t.Errorf("Postgres 판정이 %s 계획을 통과시켰다", c.name)
		}
	}
}

// eventProjectKindShape 는 「event 를 읽으며 project 를 자리표로 거르거나 session_id 를 자리표 · 묶음 열(c.sid 같은 별칭.열)로 거르고,
// kind 로 거른다」인 문장 조각을 알아본다. 순서 · LIMIT 은 안 본다 - LIMIT 없는 문장(재생산율의 추가 셈 · 집계)도 같은 범위를 탄다.
// session_id 갈래는 세션 범위 부분 색인(045 의 event_session_mark_by_session)을 타야 하는 문장이다 - kind = ? 로 쓰면 일반 계획이 그 색인을
// 못 탄다(023 과 같은 까닭).
var eventProjectKindShape = []*regexp.Regexp{
	regexp.MustCompile(`(?is)\bFROM\s+event\b`),
	regexp.MustCompile(`(?is)\bproject\s*=\s*\?|\bsession_id\s*=\s*(\?|[a-z_]\w*\.[a-z_]\w*)`),
	regexp.MustCompile(`(?is)\bkind\s*(=|IN\b)`),
}

// eventPlanSites 는 그 꼴의 문장 조각이 목록의 상수가 아니어도 되는 함수와 그 까닭이다(실행 중에 잇는 문장 · 부분 색인 대상이 아닌 문장).
var eventPlanSites = map[site]string{
	{"conversation.go", "convFinishesSQL"}: "IN 목록을 실행 중에 잇는다 - eventPlanStatements 가 이 함수로 길이 둘을 잰다",
	{"session.go", "CloseSessionWhoseWorktreeIsGone"}: "세션 하나의 닫기 조건(NOT EXISTS)이 그 세션 행(session.id)의 닫기 사건 종류를 본다 - " +
		"부분 색인 대상 종류가 아니고 세션 범위(event_by_session)를 탄다",
}

// TestEventPlanStatementsAreListed 는 store 의 Go 소스에서 그 꼴의 문장 조각이 eventPlanStatements 의 상수이거나 eventPlanSites 의
// 함수 안에만 있는지 잰다. 같은 꼴을 새로 쓰고 목록에 안 더하면 그 문장의 계획을 아무도 안 잰다.
//
// ★ 문자열 조각을 하나씩 본다. 실행 중에 이어 붙이는 문장(IN 목록 뒤에 거름이 오는 것)은 조각마다 보므로 꼴이 한 조각에
// 다 있어야 잡힌다 - 그래서 그 문장은 만드는 함수(convFinishesSQL)로 목록에 둔다.
func TestEventPlanStatementsAreListed(t *testing.T) {
	listed := map[string]bool{}
	for _, st := range eventPlanStatements {
		listed[st.sql] = true
	}
	src := parseStoreSource(t)
	foundSQL := map[string]bool{}
	seenSite := map[site]bool{}
	var bad []string
	src.each(func(at site, n ast.Node) {
		lit, ok := n.(*ast.BasicLit)
		if !ok || lit.Kind != token.STRING {
			return
		}
		q, err := strconv.Unquote(lit.Value)
		if err != nil {
			return
		}
		for _, re := range eventProjectKindShape {
			if !re.MatchString(q) {
				return
			}
		}
		switch _, bySite := eventPlanSites[at]; {
		case listed[q]:
			foundSQL[q] = true
		case bySite:
			seenSite[at] = true
		default:
			bad = append(bad, at.String()+" "+src.fset.Position(lit.Pos()).String()+": "+clip(strings.Join(strings.Fields(q), " "), 120))
		}
	})
	if len(bad) > 0 {
		t.Errorf("event 를 project + kind 로 거르는 문장이 목록 밖에 있다 - 상수로 두고 eventPlanStatements 에 더하거나(지킬 계획과 "+
			"함께) 까닭과 함께 eventPlanSites 에 둬라:\n%s", strings.Join(bad, "\n"))
	}
	// 목록이 낡지 않았는지: 상수 문장은 그 글 그대로 소스에 있어야 하고, 자리는 그 함수 안에 그 꼴이 있어야 한다.
	for _, st := range eventPlanStatements {
		if !st.built && !foundSQL[st.sql] {
			t.Errorf("목록의 %s 문장이 소스에서 그 꼴로 안 보인다 - 정규식이 낡았거나 문장이 바뀌었다", st.name)
		}
	}
	for at, why := range eventPlanSites {
		if !seenSite[at] {
			t.Errorf("자리 목록이 낡았다: %s(%s)에 그 꼴의 조각이 없다", at, clip(why, 40))
		}
	}
}

// TestHumanTurnWindowSkipsOldRows 는 대시보드의 사람 차례 진입 창(humanTurnWindowSQL)이 **오래된 진입만 많은** 프로젝트에서 그 이력을 훑지 않는지
// 실제 실행(EXPLAIN ANALYZE)으로 잰다: 한 프로젝트에 창 앞 진입 3만 행 · 창 안 3 행, 남의 프로젝트 창 안 5 행. 맞춤 계획(값을 아는 계획)과
// 일반 계획(서버가 여섯 번째 실행부터 쓸 수 있는 계획) 모두 event 를 읽는 색인 마디가 창 안 행 수 언저리만 내고 거름으로 버리는 행도 그만큼이다
// - (project, kind, id) 차례를 받으려 그 프로젝트의 진입 이력을 다 훑으면 3만 행이 나온다.
func TestHumanTurnWindowSkipsOldRows(t *testing.T) {
	ctx := context.Background()
	s := newPGStore(t, lockTimeout)
	pgExec(t, s, `
	INSERT INTO event(at, project, kind, payload)
	SELECT to_char(timestamp '2025-01-01' + i * interval '10 second', 'YYYY-MM-DD"T"HH24:MI:SS.US"Z"'), 'old', 'item.human_turn',
	       '{"item":"i' || (i % 300) || '","tx":"committed"}'
	FROM generate_series(1, 30000) AS i;
	INSERT INTO event(at, project, kind, payload)
	SELECT to_char(timestamp '2025-01-01' + i * interval '10 second', 'YYYY-MM-DD"T"HH24:MI:SS.US"Z"'), 'p' || (i % 20), 'session.beat', '{}'
	FROM generate_series(1, 30000) AS i;
	INSERT INTO event(at, project, kind, payload)
	SELECT to_char(timestamp '2026-06-01' + i * interval '1 hour', 'YYYY-MM-DD"T"HH24:MI:SS.US"Z"'), CASE WHEN i <= 3 THEN 'old' ELSE 'p' || i END,
	       'item.human_turn', '{"item":"w' || i || '","tx":"committed"}'
	FROM generate_series(1, 8) AS i;
	ANALYZE event;`)
	c, err := s.db.raw.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	simple := pgx.QueryExecModeSimpleProtocol
	bound, err := enginePG.bind(humanTurnWindowSQL)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.ExecContext(ctx, "PREPARE turnwin AS "+bound, simple); err != nil {
		t.Fatalf("PREPARE: %v", err)
	}
	for _, mode := range []string{"force_custom_plan", "force_generic_plan"} {
		t.Run(mode, func(t *testing.T) {
			if _, err := c.ExecContext(ctx, "SET plan_cache_mode = "+mode, simple); err != nil {
				t.Fatal(err)
			}
			var raw string
			if err := c.QueryRowContext(ctx, "EXPLAIN (ANALYZE, FORMAT JSON) EXECUTE turnwin('old', '2026-06-01T00:00:00.000000Z', "+
				"'2026-06-02T00:00:00.000000Z', 20001)", simple).Scan(&raw); err != nil {
				t.Fatalf("EXPLAIN: %v", err)
			}
			var plans []struct {
				Plan planNode `json:"Plan"`
			}
			if err := json.Unmarshal([]byte(raw), &plans); err != nil || len(plans) != 1 {
				t.Fatalf("계획을 못 읽었다(%v): %s", err, raw)
			}
			rows, read := 0.0, 0
			plans[0].Plan.walk(func(n planNode) {
				if n.Type == "Seq Scan" && n.Relation == "event" {
					t.Errorf("event 를 Seq Scan 으로 읽는다")
				}
				if strings.HasPrefix(n.Index, "event_") {
					read++
					if !strings.Contains(n.IndexCond, "(at >= ") {
						t.Errorf("%s %s 가 창 범위가 아니다: %s", n.Type, n.Index, n.IndexCond)
					}
					if n.ActualRows > 20 {
						t.Errorf("%s %s 가 %v 행을 냈다 - 창 안 행(8) 언저리여야 한다(옛 이력을 훑는다)", n.Type, n.Index, n.ActualRows)
					}
				}
				if n.Filtered > 20 {
					t.Errorf("%s 가 거름으로 %v 행을 버렸다 - 옛 이력을 읽고 거른다", n.Type, n.Filtered)
				}
				if n.Type == "Limit" || n.Type == "Seq Scan" || n.Relation == "event" {
					rows = max(rows, n.ActualRows)
				}
			})
			if read == 0 || rows != 3 {
				t.Fatalf("색인 마디 %d · 낸 행 %v - 창 안 이 프로젝트 행 3 이어야 한다:\n%s", read, rows, raw)
			}
		})
	}
}
