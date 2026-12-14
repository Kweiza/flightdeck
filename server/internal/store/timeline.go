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
// ★ 구간 규칙은 claimFold 하나다. ClaimHolderAt(시각 하나의 점유자)과 타임라인(기간 안의 구간)이 같은 문장(claimHistorySQL)으로 읽은 행을
//   같은 접기로 지난다 - 「그 시각에 누가 쥐었나」와 「막대가 어디서 어디까지인가」가 다른 답을 낼 길이 없다(시험이 모든 시각에서 맞댄다).

// claimKinds 는 선점 구간을 접는 이벤트 종류다. claimHistorySQL 의 첫 IN 목록과 같다(시험이 맞댄다 - 문장은 계획 목록이 글 그대로 재므로
// 상수 하나의 글로 둔다).
//
//	item.claim         구간을 연다(payload claimed_at 이 그 회차의 취득 시각. 같은 세션의 같은 회차가 이미 쥐었으면 그대로, 다른 세션 ·
//	                   다른 회차가 쥐었으면 그 구간을 닫고 새로 연다 - 앞 반납 기록 없이
//	                   다음 선점이 온 것이라 정상 길에는 없다: 선점은 산 선점을 덮지 않는다. 이상 신호로 그린다)
//	item.finish        닫는다(반납 - payload holder 에 끝낸 선점의 회차가 있으면 그 회차의 구간만, 없는 옛 행은 열린 구간을)
//	claim.reclaim      닫는다(사람의 회수 - 옛 행은 project 가 NULL. 넘겨받기(payload via take)도 이 종류다 - 끝 글만 ClaimTakeEndKind)
//	web.claim.reclaim  닫는다(옛 웹 회수 - 옛 행은 project 가 NULL)
//	claim.leave        닫는다(놓기 - payload items 배열, 서비스가 같은 Tx 에서 ForceReleaseClaim). **제 구간만** 닫는다(아래 step) -
//	                   「제」는 payload holders 의 그 항목 값(놓은 선점의 회차 ClaimRound - 쥔 카드 · 취득 시각. 같은 대화의 형제 카드가
//	                   놓으면 쥔 카드가 행위 카드와 갈린다), 그 칸이 없는 옛 행은 이벤트의 세션(회차 모름)이다
//	web.item.drop      닫는다(폐기 - 같은 Tx 에서 ForceReleaseClaim)
//
// 안 세는 것: item.claim.fail · item.finish.refused · item.finish.fail(일어나지 않은 선점 · 반납), item.resume(이미 제 선점일 때만 난다),
// 롤백 표시 행(PayloadRolledBack - 예약 이벤트는 롤백 갈래에서도 원장에 흐른다). 랜딩은 구간을 끝내지 않는다(land → finish 차례).
var claimKinds = []string{"item.claim", "item.finish", "claim.reclaim", "web.claim.reclaim", "claim.leave", "web.item.drop"}

// claimNullProjectKinds 는 project 가 NULL 인 옛 행이 있는 종류다(옛 판은 회수 이벤트에 프로젝트를 적지 않았다). claimHistorySQL 의 둘째 IN
// 목록과 같다. 다른 종류는 늘 프로젝트를 적었으므로 NULL 을 받지 않는다 - 받으면 NULL 선점 한 행이 같은 id 를 가진 모든 프로젝트의 카드에
// 막대를 짓는다.
var claimNullProjectKinds = []string{"claim.reclaim", "web.claim.reclaim"}

const claimStartKind = "item.claim"
const claimLeaveKind = "claim.leave"
const claimReclaimKind = "claim.reclaim"

// ClaimTakeEndKind 는 넘겨받기(claim.reclaim 의 via take - Tx.LogClaimTake)가 닫은 구간의 끝 종류다(ClaimSpan.EndKind - 표시 전용). 사건
// 종류는 사람 회수와 같은 claim.reclaim 이라 접기 규칙은 같고, 끝 글만 가른다 - 보드 타임라인이 같은 창의 다음 대화가 넘겨받은 끝을 「회수」로
// 그리지 않게.
const ClaimTakeEndKind = "claim.take"

const claimFinishKind = "item.finish"

// 선점 회차를 싣는 payload 칸이다(service 가 쓰고 claimFold.step 이 읽는다). 행위 카드는 이벤트의 세션이다 - 선점 주인은 대화라 같은 대화의
// 형제 카드가 놓거나 끝내면 쥔 카드와 갈린다. 회차(취득 시각)는 예약 이벤트가 업무 커밋 **뒤** 따로 기록되는 틈(Tx.flushDeferred)에 늦게
// 들어온 놓기 · 끝내기가 그 사이 다시 집은 다음 회차의 구간을 닫지 않게 가른다.
const (
	// ClaimRoundAtKey 는 선점(item.claim) payload 에서 그 이벤트가 연 선점 회차의 취득 시각(claim.at 저장 표기)이다.
	ClaimRoundAtKey = "claimed_at"
	// LeaveHoldersKey 는 놓기(claim.leave) payload 에서 항목마다 놓은 선점의 회차(항목 id → ClaimRound)다.
	LeaveHoldersKey = "holders"
	// FinishHolderKey 는 끝내기(item.finish) payload 에서 끝낸 선점의 회차(ClaimRound)다 - 살아 있는 선점이 있었을 때만 싣는다.
	FinishHolderKey = "holder"
)

// ClaimRound 는 선점 한 회차다: 쥔 카드(세션 id)와 그 회차의 취득 시각(claim.at 의 저장 표기 - 같은 카드가 놓고 다시 집으면 갈린다).
type ClaimRound struct {
	Card string `json:"card"`
	At   string `json:"at"`
}

// RoundOf 는 선점 행 c 의 회차다. 순수 함수다.
func RoundOf(c model.Claim) ClaimRound { return ClaimRound{Card: c.SessionID, At: fmtTime(c.At)} }

// sameRound 는 두 취득 시각이 같은 회차인가다 - 한쪽이라도 모르면(옛 행 · 칸 없음) 같다고 본다(옛 뜻).
func sameRound(a, b string) bool { return a == "" || b == "" || a == b }

// closes 는 회차 r 의 놓기 · 끝내기가 열린 구간 sp 를 닫는가다: 쥔 카드가 같고 회차가 맞는다.
func (r ClaimRound) closes(sp ClaimSpan) bool {
	return sp.SessionID == r.Card && sameRound(sp.round, r.At)
}

// claimHistorySQL 은 프로젝트의 선점 종류 이력 중 시각 before 앞의 것이다(event_by_project_kind 의 (project, kind) · (NULL, 회수 종류) 범위
// 둘). 회수의 옛 행은 project 가 NULL 이라 그 두 종류만 NULL 을 함께 건다 - 항목 id 가 프로젝트를 가로질러 같으면 남의 회수가 섞일 수 있는데,
// 섞이는 방향은 「쥐었는데 안 쥔 것으로 본다」(거짓 음성)다. 반대로 짜면 회수된 선점을 살아 있는 것으로 보는 조용한 오답이 된다. 끝은
// 반열림(at < before)이다 - 「시각 t 에」는 before = t 의 다음 마이크로초다(저장 표기가 마이크로초다). ClaimHolderAt 과 타임라인이 이 문장
// 하나를 쓴다 - 타임라인은 before = 기간 끝으로 읽고 Go 가 기간 시작으로 창 앞 이력과 창 안을 가른다(창만 따로 읽는 문장 · 색인이 없다).
const claimHistorySQL = `SELECT id, at, kind, COALESCE(session_id, ''), COALESCE(project, ''), payload FROM event
	WHERE ((project = ? AND kind IN ('item.claim', 'item.finish', 'claim.reclaim', 'web.claim.reclaim', 'claim.leave', 'web.item.drop'))
	    OR (project IS NULL AND kind IN ('claim.reclaim', 'web.claim.reclaim')))
	  AND at < ?
	ORDER BY at, id LIMIT ?`

// timelineLandingsSQL 은 기간 [start, end) 안에 **ok 로 닫힌** 랜딩 줄 행이다(landing_queue - 줄 행을 읽는 정본 칸 landingCols). 랜딩 성공의
// 근거는 세션이 보낸 보고(lane.report 의 mode)가 아니라 이 행이다: 회수당한 세션의 ok 보고는 laneNotMine 갈래라 행을 ok 로 닫지 않는다
// (service.LandReport). 이 표에는 닫힌 행을 (project, left_at) 로 찾는 색인이 없다 - 표를 훑는다(줄 행 수 = 줄 선 횟수라 event 보다 작다).
var timelineLandingsSQL = `SELECT ` + landingCols + ` FROM landing_queue
	WHERE project = ? AND left_kind = ? AND left_at >= ? AND left_at < ?
	ORDER BY left_at, id LIMIT ?`

// timelineJudgmentsSQL 은 카드 id 묶음에 걸린 판단 중 기간 [start, end) 안의 것이다(itemJudgmentWhere - 카드 상세의 판단 전문과 같은 술어,
// judgment_link_by_target 색인). 제목 · 본문은 앞 judgmentLineRead 글자만 읽는다(한 줄 · 사람 동작 판정에 넉넉하다).
var timelineJudgmentsSQL = `SELECT jl.target_id, j.id, j.kind, j.at, substr(COALESCE(j.title, ''), 1, ` + strconv.Itoa(judgmentLineRead) +
	`), substr(j.body, 1, ` + strconv.Itoa(judgmentLineRead) + `), COALESCE(j.session_id, ''), COALESCE(j.author, ''), COALESCE(j.via, '') ` +
	`FROM judgment j JOIN judgment_link jl ON jl.judgment_id = j.id WHERE ` + itemJudgmentWhere +
	` AND jl.target_id = ANY(?::text[]) AND j.at >= ? AND j.at < ? ORDER BY j.at DESC, j.id DESC LIMIT ?`

// 타임라인이 원장에서 읽는 행의 상한이다. 넘으면 그 축은 실패다(일부만 접은 구간을 「전부」인 척 그리지 않는다 - 안 보임 ≠ 없음).
// 시험이 경계를 재려고 줄인다.
var (
	TimelineSeedRows     = 200_000 // 창 앞 선점 이력(창 앞에서 이미 쥔 구간의 주인을 알려면 이력을 접어야 한다 - 기간을 좁혀도 줄지 않는다)
	TimelineWindowRows   = 50_000  // 창 안 선점 이벤트
	TimelineLandingRows  = 20_000  // 창 안 ok 로 닫힌 랜딩 줄 행
	TimelineJudgmentRows = 20_000  // 창 안 (판단, 카드) 쌍
)

// 타임라인의 보조 축 이름이다(실패하면 그 축만 빈다 - Derived 실패 한 줄).
const (
	AxisTimelineSpans     = "timeline_spans"
	AxisTimelineJudgments = "timeline_judgments"
)

// ClaimSpan 은 세션 하나가 항목 하나를 쥔 구간 [Start, End) 다. End 가 nil 이면 읽은 끝(타임라인은 기간 끝, ClaimHolderAt 은 그 시각)까지
// 닫히지 않았다 - 실시간 창이면 지금도 쥐고 있고, 끝을 준 지난 창이면 그 뒤는 창 밖이라 모른다. EndKind 는 끝낸 이벤트 종류다(item.claim 이면
// 앞 반납 기록 없이 다른 세션의 선점 행이 왔다 - 이상 신호). 같은 마이크로초의 선점 · 반납은 길이 0 구간이다(어느 시각에도 안 든다).
type ClaimSpan struct {
	Item      string
	SessionID string
	Start     time.Time
	End       *time.Time
	EndKind   string
	round     string // 연 선점의 취득 시각(item.claim 의 claimed_at - 모르면 빈 글)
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

// claimFold 는 선점 종류 이벤트를 (at, id) 순으로 접어 항목마다 선점 구간을 짓는다. keep 이 nil 이 아니면 그 항목만 접는다. bySession 은 open 의
// 역(세션 → 그 세션이 지금 쥔 항목)이다 - 랜딩이 그 세션의 카드만 본다(구간 전부를 훑지 않는다).
type claimFold struct {
	keep      map[string]bool
	open      map[string]ClaimSpan
	bySession map[string]map[string]bool
	done      []ClaimSpan
}

func newClaimFold(keep map[string]bool) *claimFold {
	return &claimFold{keep: keep, open: map[string]ClaimSpan{}, bySession: map[string]map[string]bool{}}
}

// step 은 이벤트 하나를 접는다. 깨진 payload 는 오류다(건너뛰면 그 뒤 구간이 조용히 틀린다). 항목이 없거나 롤백 표시 행은 건너뛴다.
//
// ★ 놓기(claim.leave)는 열린 구간이 그 놓기가 놓은 선점의 회차일 때만 닫는다(payload holders 의 그 항목 값, 없으면 이벤트의 세션 · 회차
// 모름 - leaveRounds). 예약 이벤트는 업무 커밋 **뒤** 따로 기록되므로(Tx.flushDeferred), A 가 놓고 B 가 바로 선점하면 A 의 claim.leave 가
// B 의 item.claim 보다 늦게 들어올 수 있다 - 그 늦은 놓기가 B 의 구간을 닫지 않게 한다. 같은 대화의 형제 카드 A′ 가 A 의 선점을 놓으면
// 이벤트의 세션은 A′ 이고 holders 가 A 를 대므로 A 의 구간이 닫힌다(지금 선점과 이력이 함께 닫힌다). A 가 곧바로 다시 집으면 그
// item.claim 은 다른 회차(claimed_at)라 앞 구간을 닫고 새로 열고, 늦게 들어온 A′ 의 놓기는 회차가 달라 새 구간을 닫지 않는다. 끝내기
// (item.finish)도 회차를 실었으면 같은 규칙이다. 커밋된 놓기는 늘 제 선점이다(서비스가 남의 선점을 놓으려 하면 거절 · 롤백한다). 옛
// 네 종류의 뜻은 그대로다(대조 시험).
func (f *claimFold) step(e claimEvent) error {
	items, err := claimEventItems(e.Kind, e.Payload)
	var rounds map[string]ClaimRound
	start, endKind := "", e.Kind
	if err == nil {
		switch e.Kind {
		case claimLeaveKind:
			rounds, err = leaveRounds(e.Payload)
		case claimFinishKind:
			rounds, err = finishRound(e.Payload, items)
		case claimStartKind:
			start, _, err = payloadTopString(e.Payload, ClaimRoundAtKey)
		case claimReclaimKind:
			var via string
			if via, _, err = payloadTopString(e.Payload, "via"); via == ClaimTakeVia {
				endKind = ClaimTakeEndKind
			}
		}
	}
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
		switch {
		case !held:
		case e.Kind == claimStartKind && cur.SessionID == e.SessionID && sameRound(cur.round, start):
			continue // 같은 세션 · 같은 회차의 재선점은 구간을 끊지 않는다
		case e.Kind == claimLeaveKind:
			r, ok := rounds[it]
			if !ok {
				r = ClaimRound{Card: e.SessionID}
			}
			if !r.closes(cur) {
				continue // 놓기는 제 회차의 구간만 닫는다
			}
		case e.Kind == claimFinishKind:
			if r, ok := rounds[it]; ok && !r.closes(cur) {
				continue // 회차를 실은 끝내기도 제 회차의 구간만 닫는다
			}
		}
		if held {
			end := e.At
			cur.End, cur.EndKind = &end, endKind
			f.done = append(f.done, cur)
			f.release(cur)
		}
		if e.Kind == claimStartKind {
			sp := ClaimSpan{Item: it, SessionID: e.SessionID, Start: e.At, round: start}
			f.open[it] = sp
			if f.bySession[sp.SessionID] == nil {
				f.bySession[sp.SessionID] = map[string]bool{}
			}
			f.bySession[sp.SessionID][it] = true
		}
	}
	return nil
}

// leaveRounds 는 놓기 payload 의 holders 칸(LeaveHoldersKey - 항목 id → ClaimRound)이다. 읽는 꼴은 claimEventItems 와 같은 계약이다: 칸이
// 없거나 객체가 아니면 없음, 값이 객체가 아니거나 card 가 빈 글이면 그 항목은 없음(이벤트의 세션으로 잰다). 깨진 문서는 오류다.
func leaveRounds(payload string) (map[string]ClaimRound, error) {
	raw, ok, err := payloadTopRaw(payload, LeaveHoldersKey)
	if err != nil || !ok || len(raw) == 0 || raw[0] != '{' {
		return nil, err
	}
	var vals map[string]json.RawMessage
	if err := json.Unmarshal(raw, &vals); err != nil {
		return nil, err
	}
	out := map[string]ClaimRound{}
	for item, v := range vals {
		if r, ok := roundOf(v); ok {
			out[item] = r
		}
	}
	return out, nil
}

// finishRound 는 끝내기 payload 의 holder 칸(FinishHolderKey)을 그 이벤트의 항목에 붙인 것이다(칸이 없거나 꼴이 아니면 없음 - 옛 뜻).
func finishRound(payload string, items []string) (map[string]ClaimRound, error) {
	raw, ok, err := payloadTopRaw(payload, FinishHolderKey)
	if err != nil || !ok || len(items) == 0 {
		return nil, err
	}
	if r, ok := roundOf(raw); ok {
		return map[string]ClaimRound{items[0]: r}, nil
	}
	return nil, nil
}

// roundOf 는 회차 객체 하나다: 객체이고 card 가 비지 않은 글일 때만(at 은 글이 아니면 모름).
func roundOf(v json.RawMessage) (ClaimRound, bool) {
	if len(v) == 0 || v[0] != '{' {
		return ClaimRound{}, false
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(v, &fields) != nil {
		return ClaimRound{}, false
	}
	var r ClaimRound
	if json.Unmarshal(fields["card"], &r.Card) != nil || r.Card == "" {
		return ClaimRound{}, false
	}
	if at := fields["at"]; len(at) > 0 && at[0] == '"' {
		_ = json.Unmarshal(at, &r.At)
	}
	return r, true
}

// release 는 열린 구간 sp 를 open · bySession 에서 걷는다.
func (f *claimFold) release(sp ClaimSpan) {
	delete(f.open, sp.Item)
	delete(f.bySession[sp.SessionID], sp.Item)
	if len(f.bySession[sp.SessionID]) == 0 {
		delete(f.bySession, sp.SessionID)
	}
}

// heldBy 는 세션 session 이 지금(접은 데까지) 쥔 항목 중 only 에 든 것이다(글자 순 - only 가 nil 이면 전부).
func (f *claimFold) heldBy(session string, only map[string]bool) []string {
	var out []string
	for it := range f.bySession[session] {
		if only == nil || only[it] {
			out = append(out, it)
		}
	}
	sort.Strings(out)
	return out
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

// claimRowCap 은 선점 이력 한 번 읽기의 행 상한이다. split(원장 표기 시각) 앞 행은 이력(seed - 창 앞에서 이미 쥔 구간의 주인을 알려고 접는다),
// 같거나 뒤 행은 창(window)이다 - 둘을 따로 센다(넘침의 처방이 다르다: 이력은 기간을 좁혀도 줄지 않고, 창은 좁히면 준다). split 이 비면
// 모두 이력이다. seedOver 는 이력이 넘었을 때의 말이다(%d 자리 하나 - 상한).
type claimRowCap struct {
	split        string
	seed, window int
	seedOver     string
}

// readClaimHistory 는 claimHistorySQL(프로젝트 project · 시각 before 앞)의 행을 (at, id) 순으로 fn 에 넘긴다. 이력 · 창 행이 각 상한을 넘으면
// 오류다(LIMIT 두 상한의 합 + 1 - 저장 표기가 고정 폭이라 글 비교가 시각 비교다).
func readClaimHistory(ctx context.Context, q Reader, project, before string, c claimRowCap, fn func(claimEvent) error) error {
	seed, window := 0, 0
	return eachRow(ctx, q, claimHistorySQL, []any{project, before, c.seed + c.window + 1}, "선점 이력", func(r *rowSet) error {
		var e claimEvent
		var at string
		if err := r.Scan(&e.ID, &at, &e.Kind, &e.SessionID, &e.Project, &e.Payload); err != nil {
			return err
		}
		if c.split == "" || at < c.split {
			if seed++; seed > c.seed {
				return fmt.Errorf(c.seedOver, c.seed)
			}
		} else if window++; window > c.window {
			return fmt.Errorf("기간 안 선점 이벤트가 상한(%d)을 넘었다 - 기간을 좁혀라", c.window)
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
	c := claimRowCap{seed: TimelineSeedRows, seedOver: "선점 이력이 상한(%d)을 넘었다"}
	if err := readClaimHistory(ctx, s.db, project, before, c, fold.step); err != nil {
		return "", fmt.Errorf("선점 이력 조회 실패(project=%q item=%q): %w", clip(project, 64), clip(itemID, 64), err)
	}
	return fold.open[itemID].SessionID, nil
}

// TimelineQuery 는 타임라인 한 장의 원장 읽기다: 프로젝트 Project 의 카드 Items(거른 카드 id)의 기간 [Start, End) 구간 · 판단 · 랜딩.
// FoldOnlyWithLandings 가 참이면 구간은 랜딩을 카드에 잡는 데만 쓴다(대시보드): 기간 안 ok 로 닫힌 랜딩 행이 0이면 선점 이력을 접지 않는다
// (Spans nil · 실패 아님 - 셀 랜딩이 없다). 0 값(거짓)은 타임라인이다 - 구간을 그리므로 늘 접는다.
type TimelineQuery struct {
	Project              string
	Items                []string
	Start, End           time.Time
	FoldOnlyWithLandings bool
}

// TimelineLanding 은 기간 안에 ok 로 닫힌 랜딩 줄 행 하나다(RowID 는 줄 행 id, At 은 닫힌 때 left_at). Items 는 그 순간 그 세션이 쥔 거른
// 카드다 - 접기가 (at, id) 차례로 그 자리를 지날 때 잡는다(사후 시각 조인이 아니다). 두 표는 id 를 나누지 않으므로 같은 마이크로초의
// 이벤트보다 랜딩이 먼저다(land → finish 차례).
type TimelineLanding struct {
	RowID     int64
	At        time.Time
	SessionID string
	Items     []string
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

// Note 는 사람 노트 판정(board.HumanNoteAct · board.TurnResponse)에 넣는 판단 꼴이다 - 제목 · 본문(앞 judgmentLineRead 글자) · 세션.
func (j TimelineJudgment) Note() model.Judgment {
	return model.Judgment{ID: j.ID, Kind: j.Kind, At: j.At, Title: j.Title, Body: j.Body, SessionID: j.SessionID}
}

// TimelineRead 는 타임라인 한 장의 원장 재료를 **한 읽기 트랜잭션**에서 읽은 것이다. Spans 는 기간과 겹치는 구간(이 프로젝트 모든 카드 -
// 거른 카드 밖은 서비스가 「읽은 장 밖」으로 센다), Landings 는 기간 안에 ok 로 닫힌 랜딩(SpansErr 와 같은 축 - 같은 접기), Judgments 는
// 최신 먼저다. 축 실패는 그 축의 오류 칸이다. LandingsErr 는 랜딩만의 실패다: 보통 SpansErr 와 같고, 랜딩 행을 읽어 0 이었으면 접기가
// 실패해도 nil 이다(잡을 랜딩이 없다 - 랜딩 0 은 0 이다). Sessions 는 거른 카드의 구간 · 카드를 쥔 랜딩 · 판단이 가리킨 세션의 행이다(없는
// 세션은 Found 거짓).
type TimelineRead struct {
	Spans        []ClaimSpan
	Landings     []TimelineLanding
	SpansErr     error
	LandingsErr  error
	Judgments    []TimelineJudgment
	JudgmentsErr error
	Sessions     map[string]BoardSession
}

// Timeline 은 타임라인 한 장을 읽는다: 원장 재료(readTimelineAxes - 랜딩 · 구간 · 판단) → 가리킨 세션. 기간 끝은 원장 표기로 정확해야 한다
// (ExactStamp - 아니면 PeriodBoundError).
func (s *Store) Timeline(ctx context.Context, in TimelineQuery) (TimelineRead, error) {
	if err := in.checkBounds(); err != nil {
		return TimelineRead{}, err
	}
	keep := in.keep()
	var out TimelineRead
	err := s.readTx(ctx, func(q *txConn) error {
		var err error
		if out, err = s.readTimelineAxes(&Tx{tx: q, ctx: ctx, s: s}, q, in, keep); err != nil {
			return err
		}
		ids := map[string]bool{}
		for _, sp := range out.Spans {
			if keep[sp.Item] { // 세션 행은 거른 카드의 구간 것만 - 나머지는 세기만 한다
				ids[sp.SessionID] = true
			}
		}
		for _, l := range out.Landings {
			if len(l.Items) > 0 { // 거른 카드를 안 쥔 랜딩은 세기만 한다
				ids[l.SessionID] = true
			}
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

// checkBounds 는 기간의 두 끝이 원장 표기로 정확하고(ExactStamp) 시작이 끝 앞인가다. 아니면 PeriodBoundError 다(질의 전에 거절).
func (in TimelineQuery) checkBounds() error {
	for _, b := range []struct {
		name string
		at   time.Time
	}{{"시작", in.Start}, {"끝", in.End}} {
		if !ExactStamp(b.at) {
			return &PeriodBoundError{Bound: b.name}
		}
	}
	if !in.Start.Before(in.End) {
		return &PeriodBoundError{Bound: "시작"}
	}
	return nil
}

// keep 은 거른 카드 id 집합이다.
func (in TimelineQuery) keep() map[string]bool {
	keep := make(map[string]bool, len(in.Items))
	for _, id := range in.Items {
		keep[id] = true
	}
	return keep
}

// readTimelineAxes 는 기간 안 원장 재료를 읽기 트랜잭션 q 에서 읽는다: ok 로 닫힌 랜딩 줄 행 → 선점 이력(창 앞 · 창 안 - 문장 하나)을 접으며
// 랜딩 자리에서 그 세션의 거른 카드(keep)를 잡아 구간 · 랜딩(보조 축 timeline_spans) → 판단(보조 축 timeline_judgments). 타임라인과
// 대시보드(Dashboard - 날마다 랜딩 · 판단 수)가 이 하나를 부른다: 랜딩의 정본(ok 로 닫힌 줄 행)과 카드 잡기가 두 벌이 되지 않게. 축 실패는
// 그 축의 오류 칸이고, 저장점 자체의 실패 · 취소만 반환 오류다(readAside). in.FoldOnlyWithLandings 면 랜딩 행 0 에서 접기를 건너뛴다.
func (s *Store) readTimelineAxes(aside *Tx, q *txConn, in TimelineQuery, keep map[string]bool) (TimelineRead, error) {
	ctx := aside.ctx
	start, end := fmtTime(in.Start), fmtTime(in.End)
	var out TimelineRead
	noLandings := false // 랜딩 행을 읽었고 0 이다 - 접기가 실패해도 랜딩은 0 이다
	serr, err := s.readAside(aside, AxisTimelineSpans, func() error {
		out.Spans, out.Landings = nil, nil
		landings, err := readTimelineLandings(ctx, q, in.Project, start, end)
		if err != nil {
			return err
		}
		if noLandings = len(landings) == 0; noLandings && in.FoldOnlyWithLandings {
			return nil // 잡을 랜딩이 없고 구간은 안 그린다 - 창 앞 선점 이력(상한이 있는 긴 읽기)을 접지 않는다
		}
		fold := newClaimFold(nil) // 모든 카드를 접는다 - 읽은 장 밖 카드의 구간은 서비스가 센다
		next := 0
		land := func(upto *time.Time) { // upto 와 같거나 앞의 랜딩을 지금 접은 상태로 잡는다(nil 이면 남은 것 전부)
			for ; next < len(landings) && (upto == nil || !landings[next].At.After(*upto)); next++ {
				l := landings[next]
				l.Items = fold.heldBy(l.SessionID, keep)
				out.Landings = append(out.Landings, l)
			}
		}
		c := claimRowCap{split: start, seed: TimelineSeedRows, window: TimelineWindowRows,
			seedOver: "창 앞 선점 이력이 상한(%d)을 넘었다 - 기간을 좁혀도 줄지 않는다(그 프로젝트의 선점 이력 길이다)"}
		if err := readClaimHistory(ctx, q, in.Project, end, c, func(e claimEvent) error {
			land(&e.At)
			return fold.step(e)
		}); err != nil {
			return err
		}
		land(nil)
		out.Spans = spansInWindow(fold.spans(), in.Start)
		return nil
	})
	if err != nil {
		return TimelineRead{}, err
	}
	if serr != nil {
		out.Spans, out.Landings, out.SpansErr = nil, nil, fmt.Errorf("선점 구간 · 랜딩 읽기 실패: %w", serr)
		if !noLandings {
			out.LandingsErr = out.SpansErr
		}
	}
	jerr, err := s.readAside(aside, AxisTimelineJudgments, func() (rerr error) {
		out.Judgments, rerr = readTimelineJudgments(ctx, q, in.Project, in.Items, start, end)
		return rerr
	})
	if err != nil {
		return TimelineRead{}, err
	}
	if jerr != nil {
		out.Judgments, out.JudgmentsErr = nil, fmt.Errorf("판단 읽기 실패: %w", jerr)
	}
	return out, nil
}

// readTimelineLandings 는 프로젝트 project 의 기간 [start, end) 안에 ok 로 닫힌 랜딩 줄 행이다(닫힌 때 · id 순, Items 는 비었다 - 접기가
// 채운다). 행이 TimelineLandingRows 를 넘으면 오류다.
func readTimelineLandings(ctx context.Context, q Reader, project, start, end string) ([]TimelineLanding, error) {
	var out []TimelineLanding
	args := []any{project, string(model.LandingLeftOK), start, end, TimelineLandingRows + 1}
	err := eachRow(ctx, q, timelineLandingsSQL, args, "기간 안 랜딩 줄 행", func(r *rowSet) error {
		if len(out) >= TimelineLandingRows {
			return fmt.Errorf("기간 안 랜딩 줄 행이 상한(%d)을 넘었다 - 기간을 좁혀라", TimelineLandingRows)
		}
		row, err := scanLandingRow(r)
		if err != nil {
			return err
		}
		if row.LeftAt == nil { // 질의가 left_at 범위로 거르므로 없다 - 있으면 표의 CHECK 가 깨진 것이다
			return fmt.Errorf("ok 로 닫힌 줄 행 %d 의 left_at 이 비었다", row.ID)
		}
		out = append(out, TimelineLanding{RowID: row.ID, At: *row.LeftAt, SessionID: row.SessionID})
		return nil
	})
	return out, err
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
