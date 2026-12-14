package store

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
)

// 대화의 끝 보고(ReportEnd)와 쥔 대화의 끝 계측 재료(HolderEndFacts)의 원장 시험이다. 끝은 표시 · 계측 전용이다 - 방문을 닫지 않고 넘겨받기
// 재료를 바꾸지 않는다.

// report 는 주체 c 의 끝 보고 하나다.
func (f winFixture) report(c context.Context, r EndReport) (EndResult, error) {
	var out EndResult
	err := f.s.Tx(c, func(tx *Tx) (err error) {
		out, err = tx.ReportEnd(r, winT0.Add(time.Hour))
		return err
	})
	return out, err
}

// endRows 는 기기 machine 의 끝 표지 수, endEvents 는 conversation.ended 사건 수(extra 는 payload 조건)다.
func (f winFixture) endRows(t *testing.T, machine string) int64 {
	t.Helper()
	return pgCount(t, f.s, `SELECT count(*) FROM conversation_end WHERE machine_id = ?`, machine)
}

func (f winFixture) endEvents(t *testing.T, extra string) int64 {
	t.Helper()
	return pgCount(t, f.s, `SELECT count(*) FROM event WHERE kind = 'conversation.ended'`+extra)
}

// 끝 표지는 증명된 그 방문에 선다. 같은 (기계, 방문, 갈래)는 한 행이고(재시도가 안전하다), 종료 훅과 프로세스 사라짐은 같은 방문에 두
// 행이다. 같은 대화가 다른 창에서 다시 열린 뒤 도착한 앞 방문의 끝도 그 앞 방문의 표지이고 사건에 stale 이 붙는다(held 없음) - 최신 방문에는
// 아무것도 안 붙어 표시(HolderEndSeen - 최신 방문만)는 끝을 안 본다. 방문은 닫지 않는다.
func TestReportEndMarksTheProvenVisit(t *testing.T) {
	f := newWinFixture(t)
	e, _ := f.launch(t, f.devA, "m-a", "cc-h", LaunchWindow{Window: winA}, winT0)
	credA := e.Cred
	r := EndReport{CC: "cc-h", Window: LaunchWindow{Window: winA, Cred: credA}, Visit: e.Visit, How: judge.EndSessionEnd, Reason: "exit"}
	before := f.visits(t, "m-a")

	got, err := f.report(f.devA, r)
	if err != nil || !got.Marked {
		t.Fatalf("첫 보고 = %+v %v", got, err)
	}
	if n := f.endRows(t, "m-a"); n != 1 {
		t.Fatalf("표지 %d 행", n)
	}
	if n := pgCount(t, f.s, `SELECT count(*) FROM conversation_end WHERE machine_id = 'm-a' AND entered_seq = ? AND how = 'session_end'
		AND reason = 'exit' AND seq > ?`, e.Visit, e.Visit); n != 1 {
		t.Fatalf("표지 칸(방문 · 갈래 · 사유 · 방문보다 뒤 순번) %d 행", n)
	}
	if n := f.endEvents(t, ` AND payload::jsonb->>'how' = 'session_end' AND payload::jsonb->>'machine' = 'm-a'
		AND (payload::jsonb->>'visit')::bigint = `+fmt.Sprint(e.Visit)+` AND payload::jsonb->>'held' = '0' AND payload::jsonb->>'tx' = 'committed'`); n != 1 {
		t.Fatalf("끝 사건 %d", n)
	}
	if after := f.visits(t, "m-a"); !reflect.DeepEqual(after, before) {
		t.Fatalf("끝 보고가 방문을 바꿨다: %v → %v", before, after)
	}

	// 같은 키 다시: 행 1, 사건 그대로.
	if got, err := f.report(f.devA, r); err != nil || !got.Duplicate || got.Marked {
		t.Fatalf("되풀이 = %+v %v", got, err)
	}
	if f.endRows(t, "m-a") != 1 || f.endEvents(t, "") != 1 {
		t.Fatalf("되풀이 뒤 표지 %d · 사건 %d", f.endRows(t, "m-a"), f.endEvents(t, ""))
	}
	// 같은 방문의 프로세스 사라짐은 따로 한 행(종료 훅 누락을 같은 방문끼리 센다).
	pg := r
	pg.How, pg.Reason = judge.EndProcessGone, ""
	if got, err := f.report(f.devA, pg); err != nil || !got.Marked {
		t.Fatalf("프로세스 사라짐 = %+v %v", got, err)
	}
	if n := f.endRows(t, "m-a"); n != 2 {
		t.Fatalf("두 갈래 표지 %d 행", n)
	}

	// H 가 다른 창에서 다시 열린 뒤 앞 방문의 끝이 늦게 온다: 그 앞 방문의 표지 1 · stale 사건 1(held 없음), 최신 방문에는 표지 0.
	eb, _ := f.launch(t, f.devA, "m-a", "cc-h", LaunchWindow{Window: winB}, winT0.Add(2*time.Hour))
	late := r
	late.Reason = "late"
	pgExec(t, f.s, `DELETE FROM conversation_end`)
	got, err = f.report(f.devA, late)
	if err != nil || !got.Stale || !got.Marked {
		t.Fatalf("늦은 앞 방문 = %+v %v", got, err)
	}
	if n := pgCount(t, f.s, `SELECT count(*) FROM conversation_end WHERE machine_id = 'm-a' AND entered_seq = ? AND how = 'session_end'
		AND reason = 'late'`, e.Visit); n != 1 || f.endRows(t, "m-a") != 1 {
		t.Fatalf("늦은 앞 방문의 표지 %d 행(전부 %d)", n, f.endRows(t, "m-a"))
	}
	if n := f.endEvents(t, ` AND payload::jsonb->>'stale' = 'true' AND (payload::jsonb->>'visit')::bigint = `+fmt.Sprint(e.Visit)+`
		AND payload::jsonb->>'held' IS NULL AND payload::jsonb->>'window' = '`+winA+`' AND payload::jsonb->>'cc' = 'cc-h'`); n != 1 {
		t.Fatalf("stale 사건 %d", n)
	}
	if got, err := f.report(f.devA, late); err != nil || !got.Duplicate || !got.Stale || got.Marked {
		t.Fatalf("늦은 앞 방문 되풀이 = %+v %v", got, err)
	}
	if n := f.endEvents(t, ` AND payload::jsonb->>'stale' = 'true'`); n != 1 {
		t.Fatalf("되풀이 뒤 stale 사건 %d", n)
	}
	if after := f.visits(t, "m-a"); len(after) != len(before)+1 {
		t.Fatalf("늦은 끝이 방문을 바꿨다: %v → %v", before, after)
	}
	var seen HolderEndSeen
	if err := f.s.Tx(f.devA, func(tx *Tx) (err error) {
		var id string
		if err := tx.tx.QueryRowContext(tx.ctx, `SELECT id FROM session WHERE machine_id = 'm-a' AND cc_session_id = 'cc-h'`).Scan(&id); err != nil {
			return err
		}
		seen, err = tx.HolderEndSeen(id, func(judge.OwnerCard) (bool, error) { return true, nil })
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if seen.Latest == nil || seen.Latest.Seq != eb.Visit || len(seen.Marks) != 0 || seen.View().How != judge.EndNone {
		t.Fatalf("최신 방문의 끝 관측 = %+v", seen)
	}
	// 범위 판정이 못 읽으면 그 오류가 그대로 올라온다 - 「범위 밖(안 보임)」으로 접지 않는다. 범위 밖은 오류 없이 방문을 안 읽는다.
	errScope := errors.New("범위 판정 읽기 실패")
	for _, c := range []struct {
		name    string
		verdict bool
		err     error
	}{{"판정 오류", false, errScope}, {"범위 밖", false, nil}} {
		var got HolderEndSeen
		err := f.s.Tx(f.devA, func(tx *Tx) (err error) {
			var id string
			if err := tx.tx.QueryRowContext(tx.ctx, `SELECT id FROM session WHERE machine_id = 'm-a' AND cc_session_id = 'cc-h'`).Scan(&id); err != nil {
				return err
			}
			got, err = tx.HolderEndSeen(id, func(judge.OwnerCard) (bool, error) { return c.verdict, c.err })
			if errors.Is(err, errScope) {
				return nil // 단정은 아래에서 - Tx 는 오류 없이 닫는다
			}
			return err
		})
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if !got.Found || got.Shown || got.Latest != nil || got.Marks != nil {
			t.Fatalf("%s: 끝 관측 = %+v", c.name, got)
		}
	}
	var gotErr error
	_ = f.s.Tx(f.devA, func(tx *Tx) error {
		var id string
		if err := tx.tx.QueryRowContext(tx.ctx, `SELECT id FROM session WHERE machine_id = 'm-a' AND cc_session_id = 'cc-h'`).Scan(&id); err != nil {
			return err
		}
		_, gotErr = tx.HolderEndSeen(id, func(judge.OwnerCard) (bool, error) { return false, errScope })
		return nil
	})
	if !errors.Is(gotErr, errScope) {
		t.Fatalf("범위 판정 오류를 삼켰다: %v", gotErr)
	}
}

// 방문 번호가 없는 보고(기기 파일에 그 대화의 방문이 없음)는 표지 없이 계측 사건 하나다.
func TestReportEndWithoutVisitOnlyCounts(t *testing.T) {
	f := newWinFixture(t)
	e, _ := f.launch(t, f.devA, "m-a", "cc-h", LaunchWindow{Window: winA}, winT0)
	got, err := f.report(f.devA, EndReport{CC: "cc-h", Window: LaunchWindow{Window: winA, Cred: e.Cred}, How: judge.EndSessionEnd})
	if err != nil || !got.NoVisit || got.Marked {
		t.Fatalf("방문 없는 보고 = %+v %v", got, err)
	}
	if f.endRows(t, "m-a") != 0 || f.endEvents(t, ` AND payload::jsonb->>'no_visit' = 'true'`) != 1 {
		t.Fatal("방문 없는 보고의 자국이 틀렸다")
	}
}

// 증명 못 한 창 · 남의 방문 · 다른 기기의 창은 모두 같은 거절(ErrConversationUnknown)이고 쓰기 0 이다. 다른 기기 토큰은 그 기기의 창 · 방문
// 번호 · 증표를 다 알아도 끝으로 적지 못한다(기계는 토큰에서만 온다). 기기 토큰이 아닌 주체도 쓰기 0.
func TestReportEndRefusesWhatThisDeviceCannotProve(t *testing.T) {
	f := newWinFixture(t)
	e, _ := f.launch(t, f.devA, "m-a", "cc-h", LaunchWindow{Window: winA}, winT0)
	eb, _ := f.launch(t, f.devA, "m-a", "cc-o", LaunchWindow{Window: winB}, winT0)
	good := EndReport{CC: "cc-h", Window: LaunchWindow{Window: winA, Cred: e.Cred}, Visit: e.Visit, How: judge.EndSessionEnd}
	bad := func(mut func(*EndReport)) EndReport { r := good; mut(&r); return r }
	for name, tc := range map[string]struct {
		c context.Context
		r EndReport
	}{
		"증표 틀림":       {f.devA, bad(func(r *EndReport) { r.Window.Cred = eb.Cred })},
		"증표 없음":       {f.devA, bad(func(r *EndReport) { r.Window.Cred = "" })},
		"없는 창":        {f.devA, bad(func(r *EndReport) { r.Window = LaunchWindow{Window: winC, Cred: e.Cred} })},
		"다른 대화의 방문":   {f.devA, bad(func(r *EndReport) { r.Visit = eb.Visit })},
		"다른 대화 이름":    {f.devA, bad(func(r *EndReport) { r.CC = "cc-o" })},
		"없는 방문":       {f.devA, bad(func(r *EndReport) { r.Visit = e.Visit + 1000 })},
		"다른 기기 토큰":    {f.devB, good},
		"기기 토큰 아님":    {context.Background(), good},
		"다른 창의 같은 방문": {f.devA, bad(func(r *EndReport) { r.Window = LaunchWindow{Window: winB, Cred: eb.Cred} })},
	} {
		t.Run(name, func(t *testing.T) {
			clock := f.clock(t)
			got, err := f.report(tc.c, tc.r)
			if !errors.Is(err, ErrConversationUnknown) {
				t.Fatalf("= %+v %v", got, err)
			}
			if f.endRows(t, "m-a")+f.endRows(t, "m-b") != 0 || f.endEvents(t, "") != 0 || f.clock(t) != clock {
				t.Fatal("거절이 무언가 썼다")
			}
		})
	}
	// 같은 좌표로 맞게 보내면 선다(위 거절이 좌표 탓이 아니었다).
	if got, err := f.report(f.devA, good); err != nil || !got.Marked {
		t.Fatalf("맞는 보고 = %+v %v", got, err)
	}
}

// 끝 표지는 넘겨받기 재료가 아니다(I6): 표지를 넣어도 빼도 TakeFacts 가 같다.
func TestEndMarksAreNotTakeFacts(t *testing.T) {
	f := newWinFixture(t)
	e, h := f.launch(t, f.devA, "m-a", "cc-h", LaunchWindow{Window: winA}, winT0)
	_, r := f.launch(t, f.devA, "m-a", "cc-r", LaunchWindow{Window: winA, Cred: e.Cred}, winT0.Add(time.Minute))
	in := TakeInput{Requester: r, Holder: h, Window: LaunchWindow{Window: winA, Cred: e.Cred}}
	before := f.facts(t, f.devA, in)
	for _, how := range []string{judge.EndSessionEnd, judge.EndProcessGone} {
		if got, err := f.report(f.devA, EndReport{CC: "cc-h", Window: in.Window, Visit: e.Visit, How: how}); err != nil || !got.Marked {
			t.Fatalf("%s 보고 = %+v %v", how, got, err)
		}
	}
	if after := f.facts(t, f.devA, in); !reflect.DeepEqual(after, before) {
		t.Fatalf("끝 표지가 넘겨받기 재료를 바꿨다:\n%+v\n%+v", before, after)
	}
}

// 쥔 대화의 끝 계측 재료: 창 기록이 없으면 후계 모름 · 끝 없음, 같은 창에 다음 방문이 들어오면 창 떠남이 끝이고 후계는 넘겨받기와 같은 판정,
// 쥔 대화가 그 창의 지금 방문이면 후계 없음. 끝 표지가 창 떠남보다 먼저 적혔으면 그것이 끝이다.
func TestHolderEndFacts(t *testing.T) {
	f := newWinFixture(t)
	read := func(holder string) HolderEndFacts {
		t.Helper()
		var out HolderEndFacts
		if err := f.s.Tx(context.Background(), func(tx *Tx) (err error) { out, err = tx.HolderEndFacts(holder); return err }); err != nil {
			t.Fatal(err)
		}
		return out
	}
	// 창 기록 없음(옛 훅의 열기 - 방문 표를 안 건드린다).
	var bare string
	if err := f.s.Tx(f.devA, func(tx *Tx) error {
		sess, _, err := tx.OpenSessionAs("p", "m-a", "/repo/p", "cc-bare", "", model.HarnessClaude, winT0)
		bare = sess.ID
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if h := read(bare); h.Latest != nil || judge.WindowSuccessor(h.Successor) != judge.SuccessorUnknown {
		t.Fatalf("창 기록 없음 = %+v", h)
	}
	if _, ok := judge.ConversationEnded(read(bare).Latest, time.Time{}, nil); ok {
		t.Fatal("창 기록이 없는데 끝이 관측됐다")
	}

	e, h := f.launch(t, f.devA, "m-a", "cc-h", LaunchWindow{Window: winA}, winT0)
	if got := read(h); judge.WindowSuccessor(got.Successor) != judge.SuccessorNo || got.Latest == nil || !got.Latest.Open() {
		t.Fatalf("지금 방문인 H = %+v", got)
	}
	// 종료 훅이 먼저 적히고, 그 뒤 같은 창에 다음 방문이 들어온다.
	if _, err := f.report(f.devA, EndReport{CC: "cc-h", Window: LaunchWindow{Window: winA, Cred: e.Cred}, Visit: e.Visit, How: judge.EndSessionEnd}); err != nil {
		t.Fatal(err)
	}
	f.launch(t, f.devA, "m-a", "cc-r", LaunchWindow{Window: winA, Cred: e.Cred}, winT0.Add(time.Minute))
	got := read(h)
	if judge.WindowSuccessor(got.Successor) != judge.SuccessorYes {
		t.Fatalf("같은 창의 다음 방문 = %+v", got.Successor)
	}
	end, ok := judge.ConversationEnded(got.Latest, got.LeftAt, got.Marks)
	if !ok || end.How != judge.EndSessionEnd || end.At.IsZero() {
		t.Fatalf("먼저 적힌 끝 = %+v %v", end, ok)
	}
	// 그 창이 폐기되면 그 창의 지금 방문도 증명되지 않는다 - 후계 없음.
	pgExec(t, f.s, `UPDATE conversation_window SET cred_sha = NULL, revoked_seq = 1, revoked_at = touched_at WHERE window_id = ?`, winA)
	if got := read(h); judge.WindowSuccessor(got.Successor) != judge.SuccessorNo {
		t.Fatalf("폐기된 창의 후계 = %+v", got.Successor)
	}
	pgExec(t, f.s, `UPDATE conversation_window SET cred_sha = repeat('a', 64), revoked_seq = NULL, revoked_at = NULL WHERE window_id = ?`, winA)
	// 표지가 없으면 창 떠남이 끝이다(시각은 떠남 시각).
	pgExec(t, f.s, `DELETE FROM conversation_end`)
	got = read(h)
	if end, ok := judge.ConversationEnded(got.Latest, got.LeftAt, got.Marks); !ok || end.How != judge.EndWindowLeft || !end.At.Equal(winT0.Add(time.Minute)) {
		t.Fatalf("창 떠남 = %+v %v", end, ok)
	}
	// H 가 다른 창에서 다시 열리면(최신 방문 = 그 창의 열린 방문) 후계 없음 · 끝 없음.
	f.launch(t, f.devA, "m-a", "cc-h", LaunchWindow{Window: winB}, winT0.Add(2*time.Minute))
	got = read(h)
	if judge.WindowSuccessor(got.Successor) != judge.SuccessorNo {
		t.Fatalf("다시 열린 H 의 후계 = %+v", got.Successor)
	}
	if _, ok := judge.ConversationEnded(got.Latest, got.LeftAt, got.Marks); ok {
		t.Fatal("다시 열린 H 에 끝이 관측됐다(앞 방문의 끝을 셌다)")
	}
}

// 표지 없는 끝 계측 사건(no_visit)은 같은 열쇠(갈래 · 방문 · 창 · 대화)면 한 줄이다(응답을 잃은 재시도 · 훅 재실행). 열쇠가 다르면 따로
// 센다. 기기 하나가 한 시간 안에 상한(judge.EndMeasureCap)을 넘기면 넘침 표지 한 줄 뒤 버린다 - 다른 기기는 따로 센다. 표지가 있는 stale 사건은
// 표지의 열쇠가 되풀이를 거르고 상한에 들지 않는다.
func TestEndMeasureEventsAreDedupedAndCapped(t *testing.T) {
	f := newWinFixture(t)
	e, _ := f.launch(t, f.devA, "m-a", "cc-h", LaunchWindow{Window: winA}, winT0)
	w := LaunchWindow{Window: winA, Cred: e.Cred}
	noVisit := func(cc string) {
		t.Helper()
		if got, err := f.report(f.devA, EndReport{CC: cc, Window: w, How: judge.EndSessionEnd}); err != nil || !got.NoVisit {
			t.Fatalf("방문 없는 보고(%s) = %+v %v", cc, got, err)
		}
	}
	noVisit("cc-h")
	noVisit("cc-h")
	if n := f.endEvents(t, ` AND payload::jsonb->>'no_visit' = 'true' AND payload::jsonb->>'cc' = 'cc-h' AND payload::jsonb->>'window' = '`+winA+`'`); n != 1 {
		t.Fatalf("같은 열쇠의 no_visit %d 줄", n)
	}
	// 늦은 앞 방문(stale)은 표지의 열쇠로 한 줄이다.
	f.launch(t, f.devA, "m-a", "cc-h", LaunchWindow{Window: winB}, winT0.Add(time.Hour))
	late := EndReport{CC: "cc-h", Window: w, Visit: e.Visit, How: judge.EndSessionEnd}
	for range 2 {
		if got, err := f.report(f.devA, late); err != nil || !got.Stale {
			t.Fatalf("늦은 앞 방문 = %+v %v", got, err)
		}
	}
	if n := f.endEvents(t, ` AND payload::jsonb->>'stale' = 'true'`); n != 1 {
		t.Fatalf("같은 열쇠의 stale %d 줄", n)
	}
	late.How = judge.EndProcessGone
	if _, err := f.report(f.devA, late); err != nil {
		t.Fatal(err)
	}
	if n := f.endEvents(t, ` AND payload::jsonb->>'stale' = 'true'`); n != 2 {
		t.Fatalf("다른 갈래의 stale 이 접혔다(%d 줄)", n)
	}
	// 상한: 지금 no_visit 1 줄(stale 2 줄은 상한 밖). 상한까지 채우고, 넘친 첫 보고는 넘침 표지, 그 뒤는 버린다.
	for i := 1; i < judge.EndMeasureCap; i++ {
		noVisit(fmt.Sprintf("cc-fill-%d", i))
	}
	if n := f.endEvents(t, ` AND payload::jsonb->>'machine' = 'm-a' AND payload::jsonb->>'no_visit' = 'true'`); n != judge.EndMeasureCap {
		t.Fatalf("상한까지 %d 줄", n)
	}
	noVisit("cc-over-1")
	noVisit("cc-over-2")
	if n := f.endEvents(t, ` AND payload::jsonb->>'over_cap' = 'true' AND payload::jsonb->>'machine' = 'm-a'`); n != 1 {
		t.Fatalf("넘침 표지 %d 줄", n)
	}
	if n := f.endEvents(t, ` AND payload::jsonb->>'machine' = 'm-a' AND payload::jsonb->>'stale' IS NULL`); n != judge.EndMeasureCap+1 {
		t.Fatalf("넘친 뒤 사건 %d 줄", n)
	}
	// 상한에 닿은 뒤에도 늦은 앞 방문의 끝은 표지 · 사건으로 선다(표지가 거르므로 상한이 막을 까닭이 없다).
	late.Visit, late.How = e.Visit, judge.EndSessionEnd
	pgExec(t, f.s, `DELETE FROM conversation_end`)
	if got, err := f.report(f.devA, late); err != nil || !got.Marked || !got.Stale {
		t.Fatalf("상한 뒤 늦은 앞 방문 = %+v %v", got, err)
	}
	// 다른 기기는 제 몫을 따로 센다.
	eb, _ := f.launch(t, f.devB, "m-b", "cc-b", LaunchWindow{Window: winC}, winT0)
	if got, err := f.report(f.devB, EndReport{CC: "cc-b", Window: LaunchWindow{Window: winC, Cred: eb.Cred}, How: judge.EndSessionEnd}); err != nil || !got.NoVisit {
		t.Fatalf("다른 기기 = %+v %v", got, err)
	}
	if n := f.endEvents(t, ` AND payload::jsonb->>'machine' = 'm-b' AND payload::jsonb->>'no_visit' = 'true'`); n != 1 {
		t.Fatalf("다른 기기의 no_visit %d 줄", n)
	}
}
