package store

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"time"

	"github.com/kweiza/flightdeck/internal/model"
)

// 선점 구간 · 타임라인 읽기(스펙 「서버 보드」 4.14.3 의 2 · 4.14.4).
//
// ★ 구간 규칙은 claimFold 하나다. ClaimHolderAt(시각 하나의 점유자)과 타임라인(기간 안의 구간)이 같은 문장(claimSeedSQL)으로 읽은 행을
//   같은 접기로 지난다 - 「그 시각에 누가 쥐었나」와 「막대가 어디서 어디까지인가」가 다른 답을 낼 길이 없다(시험이 모든 시각에서 맞댄다).

// claimKinds 는 선점 구간을 접는 이벤트 종류다. claimSeedSQL · timelineWindowSQL 의 IN 목록과 같다(시험이 맞댄다 - 문장은 계획 목록이
// 글 그대로 재므로 상수 하나의 글로 둔다).
//
//	item.claim         구간을 연다(같은 세션이 이미 쥐었으면 그대로, 다른 세션이 쥐었으면 그 구간을 닫고 새로 연다 - 넘겨받음)
//	item.finish        닫는다(반납)
//	claim.reclaim      닫는다(사람의 회수 - 옛 행은 project 가 NULL)
//	web.claim.reclaim  닫는다(옛 웹 회수)
//	claim.leave        닫는다(놓기 - payload items 배열, 서비스가 같은 Tx 에서 ForceReleaseClaim)
//	web.item.drop      닫는다(폐기 - 같은 Tx 에서 ForceReleaseClaim)
//
// 안 세는 것: item.claim.fail · item.finish.refused · item.finish.fail(일어나지 않은 선점 · 반납), item.resume(이미 제 선점일 때만 난다),
// 롤백 표시 행(PayloadRolledBack - 예약 이벤트는 롤백 갈래에서도 원장에 흐른다). 랜딩(lane.report)은 구간을 끝내지 않는다(land → finish 차례).
var claimKinds = []string{"item.claim", "item.finish", "claim.reclaim", "web.claim.reclaim", "claim.leave", "web.item.drop"}

const (
	claimStartKind = "item.claim"
	claimLeaveKind = "claim.leave"
	// LandingReportKind 는 랜딩 결과 보고 이벤트다(landing.go 의 lane.report) - 타임라인의 랜딩 점은 mode ok 인 것만이다.
	LandingReportKind = "lane.report"
)

// claimSeedSQL 은 프로젝트의 선점 종류 이력 중 시각 before 앞의 것이다(event_by_project_kind 의 (project, kind) · (NULL, kind) 범위). 회수
// 이벤트의 옛 행은 project 가 NULL 이라 `project = ? OR project IS NULL` 로 건다 - 항목 id 가 프로젝트를 가로질러 같으면 남의 회수가 섞일 수
// 있는데, 섞이는 방향은 「쥐었는데 안 쥔 것으로 본다」(거짓 음성)다. 반대로 짜면 회수된 선점을 살아 있는 것으로 보는 조용한 오답이 된다.
// 끝은 반열림(at < before)이다 - 「시각 t 에」는 before = t 의 다음 마이크로초다(저장 표기가 마이크로초다).
const claimSeedSQL = `SELECT id, at, kind, COALESCE(session_id, ''), COALESCE(project, ''), payload FROM event
	WHERE kind IN ('item.claim', 'item.finish', 'claim.reclaim', 'web.claim.reclaim', 'claim.leave', 'web.item.drop')
	  AND (project = ? OR project IS NULL) AND at < ?
	ORDER BY at, id LIMIT ?`

// timelineWindowSQL 은 기간 [start, end) 안의 선점 종류 · 랜딩 보고 이벤트다(증분 029 의 event_by_project_at 의 (project, at) 범위 - 프로젝트
// 이력 길이와 무관하게 창만 읽는다). seed(at < start)와 이 문장(at >= start)을 이어 붙인 순서가 곧 (at, id) 순서다.
const timelineWindowSQL = `SELECT id, at, kind, COALESCE(session_id, ''), COALESCE(project, ''), payload FROM event
	WHERE (project = ? OR project IS NULL) AND at >= ? AND at < ?
	  AND kind IN ('item.claim', 'item.finish', 'claim.reclaim', 'web.claim.reclaim', 'claim.leave', 'web.item.drop', 'lane.report')
	ORDER BY at, id LIMIT ?`

// timelineJudgmentsSQL 은 카드 id 묶음에 걸린 판단 중 기간 [start, end) 안의 것이다(itemJudgmentWhere - 카드 상세의 판단 전문과 같은 술어,
// judgment_link_by_target 색인). 제목 · 본문은 앞 judgmentLineRead 글자만 읽는다(한 줄 · 사람 동작 판정에 넉넉하다).
var timelineJudgmentsSQL = `SELECT jl.target_id, j.id, j.kind, j.at, substr(COALESCE(j.title, ''), 1, ` + strconv.Itoa(judgmentLineRead) +
	`), substr(j.body, 1, ` + strconv.Itoa(judgmentLineRead) + `), COALESCE(j.session_id, ''), COALESCE(j.author, ''), COALESCE(j.via, '') ` +
	`FROM judgment j JOIN judgment_link jl ON jl.judgment_id = j.id WHERE ` + itemJudgmentWhere +
	` AND jl.target_id = ANY(?::text[]) AND j.at >= ? AND j.at < ? ORDER BY j.at DESC, j.id DESC LIMIT ?`

// 타임라인이 원장에서 읽는 행의 상한이다. 넘으면 그 축은 실패다(일부만 접은 구간을 「전부」인 척 그리지 않는다 - 안 보임 ≠ 없음).
// 시험이 경계를 재려고 줄인다.
var (
	TimelineSeedRows     = 200_000 // 창 앞 선점 이력(창 앞에서 이미 쥔 구간의 주인을 알려면 이력을 접어야 한다)
	TimelineWindowRows   = 50_000  // 창 안 선점 · 랜딩 이벤트
	TimelineJudgmentRows = 20_000  // 창 안 (판단, 카드) 쌍
)

// 타임라인의 보조 축 이름이다(실패하면 그 축만 빈다 - Derived 실패 한 줄).
const (
	AxisTimelineSpans     = "timeline_spans"
	AxisTimelineJudgments = "timeline_judgments"
)

// ClaimSpan 은 세션 하나가 항목 하나를 쥔 구간 [Start, End) 다. End 가 nil 이면 아직 쥐고 있다(열린 구간). EndKind 는 끝낸 이벤트 종류다
// (item.claim 이면 다른 세션이 넘겨받았다). 같은 마이크로초의 선점 · 반납은 길이 0 구간이다(어느 시각에도 안 든다).
type ClaimSpan struct {
	Item      string
	SessionID string
	Start     time.Time
	End       *time.Time
	EndKind   string
}

// Holds 는 구간이 시각 at 을 품는가다(반열림 [Start, End) - ClaimHolderAt(at) 가 at 이하 행을 접은 점유자라 끝 시각에는 이미 비었다).
func (sp ClaimSpan) Holds(at time.Time) bool {
	return !sp.Start.After(at) && (sp.End == nil || sp.End.After(at))
}

// claimEvent 는 접기에 들어가는 이벤트 한 행이다(id 는 같은 시각의 순서 - 삽입 순서).
type claimEvent struct {
	ID        int64
	At        time.Time
	Kind      string
	SessionID string
	Project   string
	Payload   string
}

// claimFold 는 선점 종류 이벤트를 (at, id) 순으로 접어 항목마다 선점 구간을 짓는다. keep 이 nil 이 아니면 그 항목만 접는다.
type claimFold struct {
	keep map[string]bool
	open map[string]ClaimSpan
	done []ClaimSpan
}

func newClaimFold(keep map[string]bool) *claimFold {
	return &claimFold{keep: keep, open: map[string]ClaimSpan{}}
}

// step 은 이벤트 하나를 접는다. 깨진 payload 는 오류다(건너뛰면 그 뒤 구간이 조용히 틀린다). 항목이 없거나 롤백 표시 행은 건너뛴다.
func (f *claimFold) step(e claimEvent) error {
	items, err := claimEventItems(e.Kind, e.Payload)
	if err != nil {
		return fmt.Errorf("선점 이력 payload 해석 실패(id=%d kind=%s): %w", e.ID, e.Kind, err)
	}
	if len(items) == 0 || PayloadRolledBack(e.Payload) {
		return nil
	}
	for _, it := range items {
		if f.keep != nil && !f.keep[it] {
			continue
		}
		cur, held := f.open[it]
		if e.Kind == claimStartKind && held && cur.SessionID == e.SessionID {
			continue // 같은 세션의 재선점은 구간을 끊지 않는다
		}
		if held {
			end := e.At
			cur.End, cur.EndKind = &end, e.Kind
			f.done = append(f.done, cur)
			delete(f.open, it)
		}
		if e.Kind == claimStartKind {
			f.open[it] = ClaimSpan{Item: it, SessionID: e.SessionID, Start: e.At}
		}
	}
	return nil
}

// spans 는 접은 구간 전부다(닫힌 것은 닫힌 순, 열린 것은 항목 순으로 뒤에).
func (f *claimFold) spans() []ClaimSpan {
	out := append([]ClaimSpan(nil), f.done...)
	ids := make([]string, 0, len(f.open))
	for id := range f.open {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		out = append(out, f.open[id])
	}
	return out
}

// claimEventItems 는 선점 종류 이벤트가 가리키는 항목들이다: 놓기(claim.leave)는 payload 의 items 배열, 나머지는 item 하나. 읽는 꼴은
// payloadTopString 의 계약(표준 JSON · 첫 값 · 글자 그대로 키 · 글 아닌 값은 없음)이고, 배열 안 글 아닌 값도 없음이다.
func claimEventItems(kind, payload string) ([]string, error) {
	if kind != claimLeaveKind {
		item, ok, err := payloadTopString(payload, "item")
		if err != nil || !ok {
			return nil, err
		}
		return []string{item}, nil
	}
	raw, ok, err := payloadTopRaw(payload, "items")
	if err != nil || !ok || len(raw) == 0 || raw[0] != '[' {
		return nil, err
	}
	var vals []json.RawMessage
	if err := json.Unmarshal(raw, &vals); err != nil {
		return nil, err
	}
	var out []string
	for _, v := range vals {
		var s string
		if len(v) > 0 && v[0] == '"' && json.Unmarshal(v, &s) == nil {
			out = append(out, s)
		}
	}
	return out, nil
}

// readClaimEvents 는 문장 query 의 행을 (at, id) 순으로 fn 에 넘긴다. 행이 limit 을 넘으면 오류다(LIMIT limit+1 로 넘침을 안다).
func readClaimEvents(ctx context.Context, q Reader, query string, args []any, limit int, what string, fn func(claimEvent) error) error {
	n := 0
	return eachRow(ctx, q, query, append(args, limit+1), what, func(r *rowSet) error {
		if n++; n > limit {
			return fmt.Errorf("%s 행이 상한(%d)을 넘었다 - 기간을 좁혀라", what, limit)
		}
		var e claimEvent
		var at string
		if err := r.Scan(&e.ID, &at, &e.Kind, &e.SessionID, &e.Project, &e.Payload); err != nil {
			return err
		}
		t, err := parseTime(at)
		if err != nil {
			return err
		}
		e.At = t
		return fn(e)
	})
}

// ClaimHolderAt 는 **시각 at 에** 이 항목을 쥐고 있던 세션 id 다. 아무도 안 쥐었으면 빈 문자열. 규칙은 claimFold 하나다(타임라인의 구간과
// 같은 함수 - 위 claimKinds 의 표).
//
// ★ 왜 `claim` 표를 안 읽는가. 그 표는 `PRIMARY KEY (project, item_id)` 라 **항목 하나에 행 하나**다 — 반납은 `released_at` 을 채우고
// 재선점은 그 행을 덮는다. 그래서 과거를 물으면 답이 없는 것이 아니라 **조용히 틀린 답**이 나온다: 지금 쥔 사람이 그때 쥔 사람인 것처럼
// 나온다. 오류도 경고도 없다. 2026-08-11 에 처방 118건을 가르다가 실물로 걸렸다. 답이 있는 곳은 추가 전용 원장뿐이다(`event_no_update` ·
// `event_no_delete` 가 잠근다).
//
// ★ 정렬에 `id` 를 함께 쓴다. 같은 마이크로초에 선점과 반납이 들어오면 `at` 만으로는 순서가 안 정해지고, 그 경계에서 답이 뒤집힌다.
// `id` 는 삽입 순서다(identity 인데 이벤트 추가가 전역 잠금에서 한 줄로 서서 번호 순서가 곧 커밋 순서다).
//
// ★ payload 의 item 은 SQL 이 아니라 Go 가 읽는다(payloadTopString). Postgres 의 JSON 해석은 문서 안 어디든 \u0000 이스케이프가 있으면
// 22P05 로 질의 전체를 죽인다 - 남의 칸에 든 것이라도 그렇다. 그래서 SQL 은 종류 · 프로젝트 · 시각으로만 거르고 이 프로젝트의 선점 이력을
// 다 받아 항목을 가린다. 이 함수는 진단용이라(업무 경로의 호출자가 없다) 더 읽는 행 수보다 한 벌의 SQL 이 앞선다.
//
// ★ 결말 표시가 롤백인 행(PayloadRolledBack)은 뺀다. 표시 없는 옛 행은 센다 - 이것은 이력 진단이지 자격 판정이 아니라, 빼면 표시 이전
// 구간의 이력이 통째로 사라진다.
func (s *Store) ClaimHolderAt(ctx context.Context, project, itemID string, at time.Time) (string, error) {
	fold := newClaimFold(map[string]bool{itemID: true})
	before := fmtTime(at.UTC().Truncate(time.Microsecond).Add(time.Microsecond))
	if err := readClaimEvents(ctx, s.db, claimSeedSQL, []any{project, before}, TimelineSeedRows, "선점 이력", fold.step); err != nil {
		return "", fmt.Errorf("선점 이력 조회 실패(project=%q item=%q): %w", clip(project, 64), clip(itemID, 64), err)
	}
	return fold.open[itemID].SessionID, nil
}

// TimelineQuery 는 타임라인 한 장의 원장 읽기다: 프로젝트 Project 의 카드 Items(거른 카드 id)의 기간 [Start, End) 구간 · 판단 · 랜딩.
type TimelineQuery struct {
	Project    string
	Items      []string
	Start, End time.Time
}

// TimelineLanding 은 기간 안의 랜딩 성공 보고 하나다(lane.report mode ok · 롤백 아님 · project = 이 프로젝트).
type TimelineLanding struct {
	EventID   int64
	At        time.Time
	SessionID string
}

// TimelineJudgment 는 기간 안의 판단 하나와 그것이 걸린 카드들(Items - 거른 카드 중)이다. Title · Body 는 앞 judgmentLineRead 글자다.
type TimelineJudgment struct {
	ID        string
	Kind      model.JudgmentKind
	At        time.Time
	Title     string
	Body      string
	SessionID string
	Author    string
	Via       string
	Items     []string
}

// TimelineRead 는 타임라인 한 장의 원장 재료를 **한 읽기 트랜잭션**에서 읽은 것이다. Spans 는 기간과 겹치는 구간(이 프로젝트 모든 카드 -
// 거른 카드 밖은 서비스가 「읽은 장 밖」으로 센다), Landings
// 는 기간 안의 랜딩 성공 보고(SpansErr 와 같은 축 - 같은 창 읽기), Judgments 는 최신 먼저다. 축 실패는 그 축의 오류 칸이다. Sessions 는
// 구간 · 판단 · 랜딩이 가리킨 세션의 행이다(없는 세션은 Found 거짓).
type TimelineRead struct {
	Spans        []ClaimSpan
	Landings     []TimelineLanding
	SpansErr     error
	Judgments    []TimelineJudgment
	JudgmentsErr error
	Sessions     map[string]BoardSession
}

// Timeline 은 타임라인 한 장을 읽는다: 창 앞 이력(seed) → 창 안 이벤트를 접어 구간 · 랜딩(보조 축 timeline_spans) → 판단(보조 축
// timeline_judgments) → 가리킨 세션. 기간 끝은 원장 표기로 정확해야 한다(ExactStamp - 아니면 PeriodBoundError).
func (s *Store) Timeline(ctx context.Context, in TimelineQuery) (TimelineRead, error) {
	for _, b := range []struct {
		name string
		at   time.Time
	}{{"시작", in.Start}, {"끝", in.End}} {
		if !ExactStamp(b.at) {
			return TimelineRead{}, &PeriodBoundError{Bound: b.name}
		}
	}
	if !in.Start.Before(in.End) {
		return TimelineRead{}, &PeriodBoundError{Bound: "시작"}
	}
	keep := make(map[string]bool, len(in.Items))
	for _, id := range in.Items {
		keep[id] = true
	}
	start, end := fmtTime(in.Start), fmtTime(in.End)
	var out TimelineRead
	err := s.readTx(ctx, func(q *txConn) error {
		aside := &Tx{tx: q, ctx: ctx, s: s}
		serr, err := s.readAside(aside, AxisTimelineSpans, func() error {
			out.Spans, out.Landings = nil, nil
			fold := newClaimFold(nil) // 모든 카드를 접는다 - 읽은 장 밖 카드의 구간은 서비스가 센다
			if err := readClaimEvents(ctx, q, claimSeedSQL, []any{in.Project, start}, TimelineSeedRows, "기간 앞 선점 이력", fold.step); err != nil {
				return err
			}
			if err := readClaimEvents(ctx, q, timelineWindowSQL, []any{in.Project, start, end}, TimelineWindowRows, "기간 안 이벤트",
				func(e claimEvent) error {
					if e.Kind != LandingReportKind {
						return fold.step(e)
					}
					if landed, err := landingOK(e, in.Project); err != nil || !landed {
						return err
					}
					out.Landings = append(out.Landings, TimelineLanding{EventID: e.ID, At: e.At, SessionID: e.SessionID})
					return nil
				}); err != nil {
				return err
			}
			out.Spans = spansInWindow(fold.spans(), in.Start)
			return nil
		})
		if err != nil {
			return err
		}
		if serr != nil {
			out.Spans, out.Landings, out.SpansErr = nil, nil, fmt.Errorf("선점 구간 · 랜딩 읽기 실패: %w", serr)
		}
		jerr, err := s.readAside(aside, AxisTimelineJudgments, func() (rerr error) {
			out.Judgments, rerr = readTimelineJudgments(ctx, q, in.Project, in.Items, start, end)
			return rerr
		})
		if err != nil {
			return err
		}
		if jerr != nil {
			out.Judgments, out.JudgmentsErr = nil, fmt.Errorf("판단 읽기 실패: %w", jerr)
		}
		ids := map[string]bool{}
		for _, sp := range out.Spans {
			if keep[sp.Item] { // 세션 행은 거른 카드의 구간 것만 - 나머지는 세기만 한다
				ids[sp.SessionID] = true
			}
		}
		for _, l := range out.Landings {
			ids[l.SessionID] = true
		}
		for _, j := range out.Judgments {
			ids[j.SessionID] = true
		}
		out.Sessions, err = readBoardSessions(ctx, q, ids)
		return err
	})
	if err != nil {
		return TimelineRead{}, err
	}
	return out, nil
}

// landingOK 는 창 안 lane.report 한 행이 이 프로젝트의 랜딩 성공인가다(mode ok · 롤백 아님 · project 가 이 프로젝트 - 창 문장은 NULL
// project 행도 함께 읽는다).
func landingOK(e claimEvent, project string) (bool, error) {
	mode, _, err := payloadTopString(e.Payload, "mode")
	if err != nil {
		return false, fmt.Errorf("랜딩 보고 payload 해석 실패(id=%d): %w", e.ID, err)
	}
	return e.Project == project && mode == "ok" && !PayloadRolledBack(e.Payload), nil
}

// spansInWindow 는 구간 중 기간 시작 start 뒤까지 이어지는 것(열렸거나 끝이 start 보다 늦다)이다. 창 끝 뒤의 행은 안 읽었으므로 모든
// 구간의 시작은 창 끝 앞이다. 순수 함수다.
func spansInWindow(spans []ClaimSpan, start time.Time) []ClaimSpan {
	out := spans[:0:0]
	for _, sp := range spans {
		if sp.End == nil || sp.End.After(start) {
			out = append(out, sp)
		}
	}
	return out
}

// readTimelineJudgments 는 카드 items 에 걸린 판단 중 기간 [start, end) 안의 것이다(최신 먼저, 판단 하나에 카드 여럿이면 한 줄 · Items
// 여럿). 질의는 카드 id 묶음(boardLinkBatch)마다 하나이고, (판단, 카드) 쌍이 TimelineJudgmentRows 를 넘으면 오류다.
func readTimelineJudgments(ctx context.Context, q Reader, project string, items []string, start, end string) ([]TimelineJudgment, error) {
	ids := append([]string(nil), items...)
	sort.Strings(ids) // 질의 순서를 고정한다(같은 입력에 같은 질의)
	byID := map[string]*TimelineJudgment{}
	rows := 0
	for len(ids) > 0 {
		n := min(len(ids), boardLinkBatch)
		args := []any{project, ids[:n:n], start, end, TimelineJudgmentRows - rows + 1}
		ids = ids[n:]
		if err := eachRow(ctx, q, timelineJudgmentsSQL, args, "타임라인 판단", func(r *rowSet) error {
			if rows++; rows > TimelineJudgmentRows {
				return fmt.Errorf("기간 안 판단 행이 상한(%d)을 넘었다 - 기간을 좁혀라", TimelineJudgmentRows)
			}
			var item, at, kind string
			var j TimelineJudgment
			if err := r.Scan(&item, &j.ID, &kind, &at, &j.Title, &j.Body, &j.SessionID, &j.Author, &j.Via); err != nil {
				return err
			}
			if cur, ok := byID[j.ID]; ok {
				cur.Items = append(cur.Items, item)
				return nil
			}
			t, err := parseTime(at)
			if err != nil {
				return err
			}
			j.Kind, j.At, j.Items = model.JudgmentKind(kind), t, []string{item}
			byID[j.ID] = &j
			return nil
		}); err != nil {
			return nil, err
		}
	}
	out := make([]TimelineJudgment, 0, len(byID))
	for _, j := range byID {
		sort.Strings(j.Items)
		out = append(out, *j)
	}
	sort.Slice(out, func(a, b int) bool {
		if !out[a].At.Equal(out[b].At) {
			return out[a].At.After(out[b].At)
		}
		return out[a].ID > out[b].ID
	})
	return out, nil
}
