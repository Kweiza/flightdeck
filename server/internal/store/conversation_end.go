package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/kweiza/flightdeck/internal/judge"
)

// 대화의 끝 관측(증분 046 의 conversation_end)이다 - 끝 보고를 적는 자리(ReportEnd)와 쥔 대화의 끝 · 창 후계를 계측용으로 읽는 자리
// (HolderEndFacts)가 이 파일 하나다. 표 뜻은 046_conversation_window.sql 이 정본이다.
//
// ★ 끝은 표시 · 계측 전용이다. 이 파일은 방문을 닫지 않고(left_seq 를 안 쓴다) 넘겨받기 재료(TakeFacts)에 아무것도 더하지 않는다 - 끝 표지가
//   있어도 없어도 넘겨받기 · 회수 판정은 같다(judge.TakeVerdict 는 끝을 모른다).
// ★ 범위는 서버가 인증한 기기 토큰의 기계 하나다. 보고가 댄 창 · 증표 · 방문 · 대화는 그 기계 안의 좌표일 뿐이고, 증표로 그 창을 증명하고
//   그 방문이 그 창 · 그 대화의 것일 때만 받는다 - 다른 기기 · 다른 창 · 다른 대화의 방문을 끝으로 적지 못한다.

// ErrConversationUnknown 은 끝 보고가 가리킨 창 · 방문을 그 기계에서 증명하지 못했다는 거절이다(창 행 없음 · 폐기 · 증표 틀림 · 방문 없음 ·
// 그 방문이 그 창이나 그 대화의 것이 아님). 「없음」과 「남의 것」을 가르지 않는 한 오류다(404). 아무것도 안 쓴다.
var ErrConversationUnknown = errors.New("그 창 · 방문을 이 기기에서 증명하지 못했다")

// EndReport 는 끝 보고 하나다: 대화 CC 가 창 Window(증표 Window.Cred 로 증명)의 방문 Visit 에서 How 갈래로 끝났다. Visit 이 0 이면 기기의
// 증표 파일에 그 대화의 방문이 없었다(표지 없이 계측만). Reason 은 종료 사유(표시 · 계측 - 비면 없음).
type EndReport struct {
	CC     string
	Window LaunchWindow
	Visit  int64
	How    string
	Reason string
}

// EndResult 는 끝 보고를 적은 결과다. Marked 는 끝 표지를 새로 적었다, Duplicate 는 같은 (기계, 방문, 갈래) 표지가 이미 있었다, Stale 은 그
// 방문이 그 대화의 최신 방문이 아니다(같은 대화가 다시 열린 뒤 도착한 앞 방문의 보고 - 표지는 그 앞 방문에 붙고 사건에 stale 이 붙는다.
// Marked · Duplicate 와 함께 온다), NoVisit 은 방문 번호 없이 와 계측만 남겼다.
//
// ★ 계약: 오류 없이 끝난 ReportEnd 의 결과는 Marked · Duplicate · NoVisit 가운데 하나가 늘 참이다(Stale 홀로는 없다). 클라이언트는 이 셋으로
// 「원장이 받았다」를 읽고 그때만 창 파일을 지운다(cmd/fd convEndResultOf) - 새 성공 갈래도 셋 가운데 하나를 싣는다
// (TestReportEndSuccessAlwaysSaysWhichWay 가 소스의 모든 return 으로 잰다).
type EndResult struct {
	Marked, Duplicate, Stale, NoVisit bool
}

// 끝 관측 문장이다. 모두 색인을 탄다(conversation_end 기본 열쇠 · conversation_visit 기본 열쇠 · conversation_visit_by_cc · session_by_conversation ·
// claim_live_by_session) - 전역 쓰기 잠금 안의 질의다(TestWindowQueriesUseIndexes).
const (
	visitByKeyQuery = `SELECT ` + visitCols + ` FROM conversation_visit WHERE machine_id = ? AND entered_seq = ?`
	visitEndsQuery  = `SELECT how, seq, ended_at FROM conversation_end WHERE machine_id = ? AND entered_seq = ? ORDER BY seq`
	insertEndSQL    = `INSERT INTO conversation_end(machine_id, entered_seq, how, reason, seq, ended_at) VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT (machine_id, entered_seq, how) DO NOTHING`
	// conversationHeldQuery 는 기계의 대화 하나의 카드들이 쥔 살아 있는 선점 수다(끝날 때 선점을 든 방문의 계측).
	conversationHeldQuery = `SELECT count(*) FROM session s JOIN claim c ON c.session_id = s.id AND c.released_at IS NULL
		WHERE s.machine_id = ? AND s.cc_session_id = ?`
	// elsewhereEndedQuery 는 대화의 최신 방문(순번 ?) 말고 열린 방문의 수와, 그 가운데 종료 훅의 끝 표지(session_end)가 있는 수다(넘겨받기
	// holder_open_elsewhere 거절의 반사실 계측 judge.TakeIfEndClosed - D2 가 버린 「session_end 가 방문을 닫는다」의 몫. process_gone 은 세지
	// 않는다 - 그 정책과 섞이지 않게). 최신 방문이 아닌 방문의 표지는 그 방문이 최신일 때 온 보고이거나 최신이 아니게 된 뒤 늦게 온 보고
	// (ReportEnd 의 stale)다 - 뒤의 것까지 세야 「다른 창에서 재개한 뒤 앞 창을 닫음」 길의 반사실이 선다.
	elsewhereEndedQuery = `SELECT count(*), count(*) FILTER (WHERE EXISTS (SELECT 1 FROM conversation_end e
		WHERE e.machine_id = v.machine_id AND e.entered_seq = v.entered_seq AND e.how = '` + judge.EndSessionEnd + `'))
		FROM conversation_visit v WHERE v.machine_id = ? AND v.cc_session_id = ? AND v.entered_seq <> ? AND v.left_seq IS NULL`
	// visitLeftAtQuery 는 닫힌 방문의 떠남 시각이다(끝 관측의 나이).
	visitLeftAtQuery = `SELECT left_at FROM conversation_visit WHERE machine_id = ? AND entered_seq = ?`
	// endMeasureRecentQuery 는 기계(?)가 시각 ? 뒤에 남긴 표지 없는 끝 계측 사건(no_visit · 넘침 표지)이다(judge.EndMeasureAdmit 의 재료 -
	// event_by_kind 의 (kind, at) 범위를 탄다). 상한 + 넘침 표지보다 많이 읽을 까닭이 없다. 표지가 있는 사건(stale 포함)은 표지의 기본
	// 열쇠가 되풀이를 거르므로 여기 안 든다.
	endMeasureRecentQuery = `SELECT payload FROM event WHERE kind = 'conversation.ended' AND at >= ? AND payload::json->>'machine' = ?
		AND (payload::json->>'no_visit' = 'true' OR payload::json->>'over_cap' = 'true')
		ORDER BY at LIMIT ?`
)

// ReportEnd 는 이 Tx 주체(다시 잰 기기 토큰)의 기기에서 온 끝 보고 r 을 적는다:
//
//   - 주체가 기기 토큰이 아니거나 창을 증명하지 못하면(행 없음 · 폐기 · 증표 틀림) ErrConversationUnknown - 쓰기 0.
//   - 방문 번호가 없으면 표지 없이 계측 사건 하나(conversation.ended{no_visit}).
//   - 그 방문이 없거나 그 창 · 그 대화의 것이 아니면 ErrConversationUnknown - 쓰기 0.
//   - 그 밖은 끝 표지(기계, 방문, 갈래) 한 행을 ON CONFLICT DO NOTHING 으로 적고, 새로 적었을 때만 같은 Tx 사건 conversation.ended 하나.
//   - 그 방문이 그 대화의 최신 방문이 아니어도(같은 대화가 다시 열린 뒤 늦게 온 앞 방문의 끝) 표지는 증명된 **그 방문**에 적는다 - 사건에
//     stale 이 붙고 held 는 안 싣는다(그 대화는 다음 방문에서 살아 있다). 표시(judge.ConversationEnded)는 최신 방문의 표지만 읽으므로 늦은
//     끝이 살아 있는 다음 방문을 끝으로 보이지 못한다. 반사실 계측(elsewhereEndedQuery)은 그 표지를 센다.
//
// 사건은 모두 업무 Tx 안 INSERT 라(insertCommittedEvent) 표지와 함께 커밋되거나 함께 사라진다. 방문을 닫지 않는다.
func (t *Tx) ReportEnd(r EndReport, at time.Time) (EndResult, error) {
	at = atStamp(at)
	oa, err := t.ownerAuth(at)
	if err != nil {
		return EndResult{}, err
	}
	machine := oa.Machine
	if machine == "" {
		return EndResult{}, ErrConversationUnknown
	}
	switch proof, err := t.proveWindow(machine, r.Window); {
	case err != nil:
		return EndResult{}, err
	case proof != judge.WindowProven:
		return EndResult{}, ErrConversationUnknown
	}
	event := map[string]any{"machine": machine, "how": r.How, "visit": r.Visit}
	if r.Reason != "" {
		event["reason"] = r.Reason
	}
	if r.Visit <= 0 {
		event["no_visit"] = true
		return EndResult{NoVisit: true}, t.logEndMeasure(machine, r, event)
	}
	v, err := visitRow(t, visitByKeyQuery, "끝 보고의 방문", machine, r.Visit)
	if err != nil {
		return EndResult{}, err
	}
	if v == nil || v.Window != r.Window.Window || v.CC != r.CC {
		return EndResult{}, ErrConversationUnknown
	}
	latest, err := t.latestVisit(machine, r.CC)
	if err != nil {
		return EndResult{}, err
	}
	stale := latest == nil || latest.Seq != v.Seq
	n, err := t.clockNext()
	if err != nil {
		return EndResult{}, err
	}
	res, err := t.tx.ExecContext(t.ctx, insertEndSQL, machine, v.Seq, r.How, nullStr(r.Reason), n, fmtTime(at))
	if err != nil {
		return EndResult{}, fmt.Errorf("끝 표지 기록 실패: %w", err)
	}
	if k, err := res.RowsAffected(); err != nil {
		return EndResult{}, fmt.Errorf("끝 표지 기록 결과 읽기 실패: %w", err)
	} else if k == 0 {
		return EndResult{Duplicate: true, Stale: stale}, nil
	}
	if stale {
		event["stale"], event["window"], event["cc"] = true, r.Window.Window, r.CC
		return EndResult{Marked: true, Stale: true}, t.insertCommittedEvent("conversation.ended", event)
	}
	var held int
	if err := t.tx.QueryRowContext(t.ctx, conversationHeldQuery, machine, r.CC).Scan(&held); err != nil {
		return EndResult{}, fmt.Errorf("끝난 대화의 선점 셈 실패: %w", err)
	}
	event["held"] = held
	return EndResult{Marked: true}, t.insertCommittedEvent("conversation.ended", event)
}

// logEndMeasure 는 표지 없는 끝 계측 사건(no_visit) event 를 같은 Tx 에 적는다 - 기계 machine 이 judge.EndMeasureWindow 안에 같은 열쇠
// (갈래 · 방문 · 창 · 대화)를 이미 남겼으면 안 적고(재시도는 한 줄), 상한(judge.EndMeasureCap)에 닿았으면 넘침 표지 한 줄로 바꿔 적고, 그 너머는
// 버린다(judge.EndMeasureAdmit - 넘침 표지도 상한에 든다). 창 · 대화는 열쇠라 사건에 싣는다. 시각 기준은 사건이 찍히는 시계(insertCommittedEvent
// 의 지금)다.
func (t *Tx) logEndMeasure(machine string, r EndReport, event map[string]any) error {
	key := judge.EndMeasureKey{How: r.How, Visit: max(r.Visit, 0), Window: r.Window.Window, CC: r.CC}
	var prior []judge.EndMeasureKey
	since := fmtTime(time.Now().Add(-judge.EndMeasureWindow))
	err := eachRow(t.ctx, t.tx, endMeasureRecentQuery, []any{since, machine, judge.EndMeasureCap + 1}, "끝 계측 사건", func(rs *rowSet) error {
		var raw string
		if err := rs.Scan(&raw); err != nil {
			return err
		}
		var p struct {
			How     string `json:"how"`
			Visit   int64  `json:"visit"`
			Window  string `json:"window"`
			CC      string `json:"cc"`
			OverCap bool   `json:"over_cap"`
		}
		if err := json.Unmarshal([]byte(raw), &p); err != nil {
			return fmt.Errorf("끝 계측 사건을 못 풀었다: %w", err)
		}
		prior = append(prior, judge.EndMeasureKey{How: p.How, Visit: max(p.Visit, 0), Window: p.Window, CC: p.CC, OverCap: p.OverCap})
		return nil
	})
	if err != nil {
		return err
	}
	switch write, overCap := judge.EndMeasureAdmit(prior, key); {
	case !write:
		return nil
	case overCap:
		return t.insertCommittedEvent("conversation.ended", map[string]any{"machine": machine, "over_cap": true})
	}
	event["window"], event["cc"] = r.Window.Window, r.CC
	return t.insertCommittedEvent("conversation.ended", event)
}

// HolderEndSeen 은 카드 holder 를 쥔 대화의 끝 관측 재료다(표시 · 계측 전용 - 판정 재료가 아니다). Card 는 그 카드 행(계정 · 기계 · 지금
// cc)이고 Found 가 거짓이면 카드가 없다. Latest 는 그 대화의 최신 방문(없으면 nil - 창 기록 없음), LeftAt 은 그 방문이 닫혔을 때의 떠남 시각,
// Marks 는 그 방문의 끝 표지다. Shown 이 거짓이면 보는 쪽이 그 카드를 못 봐서(sees - service 의 endSeesOf) 방문을 읽지 않았다.
type HolderEndSeen struct {
	Card   judge.OwnerCard
	Found  bool
	Shown  bool
	Latest *judge.Visit
	LeftAt time.Time
	Marks  []judge.VisitEnd
}

// View 는 이 재료의 끝 관측 칸이다(judge.EndViewOf - 최신 방문만).
func (s HolderEndSeen) View() judge.EndView { return judge.EndViewOf(s.Latest, s.LeftAt, s.Marks) }

// HolderEndSeen 은 카드 holder 의 HolderEndSeen 을 이 Tx 에서 읽는다. 기계 · 계정은 카드 행의 것이다(그 카드를 연 기기 토큰이 정한 서버 값).
// sees 가 그 카드를 거절하면(범위 밖 - 보는 쪽이 이 Tx 로 판정한다, 판정 읽기 오류는 그대로 오류) 카드 행만 읽고 방문 · 끝 표지는 읽지
// 않는다. 카드가 없거나 대화가 없으면 방문이 없다(영값 - 창 기록 없음, judge.EndNoRecord). 읽기만 한다.
func (t *Tx) HolderEndSeen(holder string, sees func(judge.OwnerCard) (bool, error)) (HolderEndSeen, error) {
	var out HolderEndSeen
	card, ok, err := ownerCardIn(t.ctx, t.tx, holder)
	if err != nil || !ok {
		return out, err
	}
	out.Card, out.Found = card, true
	if shown, err := sees(card); err != nil || !shown {
		return out, err
	}
	out.Shown = true
	if card.Machine == "" || card.CC == "" {
		return out, nil
	}
	if out.Latest, err = t.latestVisit(card.Machine, card.CC); err != nil || out.Latest == nil {
		return out, err
	}
	hv := out.Latest
	if out.Marks, err = t.visitEnds(card.Machine, hv.Seq); err != nil {
		return out, err
	}
	if !hv.Open() {
		var left sql.NullString
		if err := t.tx.QueryRowContext(t.ctx, visitLeftAtQuery, card.Machine, hv.Seq).Scan(&left); err != nil {
			return out, fmt.Errorf("방문 떠남 시각 읽기 실패: %w", err)
		}
		if left.Valid {
			out.LeftAt, _ = parseTime(left.String)
		}
	}
	return out, nil
}

// HolderEndFacts 는 카드 holder 의 대화(그 카드 행의 기계 · 지금 cc)의 끝 관측과 창 후계 재료다 - 계측 전용(사람 회수의 claim.reclaim payload ·
// 넘겨받기 거절의 item.claim.fail). 판정 재료가 아니다(넘겨받기 · 회수는 이것을 안 읽는다).
type HolderEndFacts struct {
	// HolderEndSeen 은 그 대화의 최신 방문 · 떠남 시각 · 끝 표지다(Latest 가 nil 이면 창 기록 없음).
	HolderEndSeen
	// Successor 는 Latest 의 창의 지금 열린 방문을 요청 쪽으로 세운 넘겨받기 재료다(judge.WindowSuccessor). nil 이면 모름(최신 방문이 없거나
	// 창을 증명 못 한 띄움이다).
	Successor *judge.TakeFacts
	// ElsewhereOpen 은 최신 방문 말고 열린 방문의 수, ElsewhereSessionEnd 는 그 가운데 종료 훅의 끝 표지(session_end)가 있는 수다.
	ElsewhereOpen, ElsewhereSessionEnd int
}

// HolderEndFacts 는 카드 holder 의 HolderEndFacts 를 이 Tx 에서 읽는다. 기계는 카드 행의 것이다(사람 회수의 주체는 기기가 아닐 수 있다 - 카드
// 행의 기계는 그 카드를 연 기기 토큰이 정한 서버 값이다). 카드가 없거나 대화가 없으면 영값(모름)이다. 읽기만 한다.
func (t *Tx) HolderEndFacts(holder string) (HolderEndFacts, error) {
	var out HolderEndFacts
	var err error
	if out.HolderEndSeen, err = t.HolderEndSeen(holder, func(judge.OwnerCard) (bool, error) { return true, nil }); err != nil || out.Latest == nil {
		return out, err
	}
	machine, cc, hv := out.Card.Machine, out.Card.CC, out.Latest
	if err := t.tx.QueryRowContext(t.ctx, elsewhereEndedQuery, machine, cc, hv.Seq).Scan(&out.ElsewhereOpen, &out.ElsewhereSessionEnd); err != nil {
		return out, fmt.Errorf("다른 곳에 열린 방문의 끝 읽기 실패: %w", err)
	}
	if hv.Window == "" {
		return out, nil
	}
	out.Successor, err = t.successorFacts(machine, hv, out.ElsewhereOpen > 0)
	return out, err
}

// successorFacts 는 대화의 최신 방문 hv 의 창에 지금 열린 방문을 요청 쪽으로 세운 넘겨받기 재료다. 요청 쪽 증명(증표)은 그 창이 폐기 안
// 됐다는 것으로 대신한다(그 창의 지금 방문은 제 증표를 가졌다). 열린 방문이 없으면 Current 가 nil 이라 판정이 거절한다.
func (t *Tx) successorFacts(machine string, hv *judge.Visit, openElsewhere bool) (*judge.TakeFacts, error) {
	credSHA, found, err := t.windowCred(machine, hv.Window)
	if err != nil || !found {
		return nil, err
	}
	f := &judge.TakeFacts{RequesterOwned: true, HolderOwned: true, Window: judge.WindowRevoked, WindowID: hv.Window,
		HolderCC: hv.CC, HolderLatest: hv, HolderOpenElsewhere: openElsewhere}
	if !credSHA.Valid {
		return f, nil
	}
	f.Window = judge.WindowProven
	cur, err := t.openVisit(machine, hv.Window)
	if err != nil || cur == nil {
		return f, err
	}
	f.Current, f.RequesterCC, f.RequestVisit = cur, cur.CC, cur.Seq
	if f.RequesterLatest, err = t.latestVisit(machine, cur.CC); err != nil {
		return nil, err
	}
	return f, nil
}

// visitEnds 는 기계 machine 의 방문 seq 의 끝 표지다(순번 순).
func (t *Tx) visitEnds(machine string, seq int64) ([]judge.VisitEnd, error) {
	var out []judge.VisitEnd
	err := eachRow(t.ctx, t.tx, visitEndsQuery, []any{machine, seq}, "방문의 끝 표지", func(r *rowSet) error {
		var e judge.VisitEnd
		var at string
		if err := r.Scan(&e.How, &e.Seq, &at); err != nil {
			return err
		}
		e.At, _ = parseTime(at)
		out = append(out, e)
		return nil
	})
	return out, err
}
