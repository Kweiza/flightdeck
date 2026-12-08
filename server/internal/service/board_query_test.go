package service

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/board"
	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/store"
)

// TestCardFactsWorkerKnown 은 작업 중 사용자 거르기 사실이 셋으로 갈리는가다: 작업 세션 참조가 없으면 「없음」(알려진 빈 값 - @none 이 든다),
// 참조한 세션 행과 그 계정을 읽었으면 그 계정, 그 밖(세션 행이 원장에 없다 · 계정 없는 세션)은 「모름」(어느 worker 값에도 안 든다 - 화면의
// 「미확인」과 같은 카드). 모름을 없음으로 접으면 worker=@none 이 작업 중인 카드를 「작업자 없음」으로 낸다.
func TestCardFactsWorkerKnown(t *testing.T) {
	kc := KanbanCard{Card: board.Card{ID: "c1", Column: board.ColumnRunning}}
	for _, c := range []struct {
		name   string
		worker *board.WorkerFacts
		known  bool
		want   string
	}{
		{"작업 세션 참조가 없다", nil, true, ""},
		{"세션 행 · 계정을 읽었다", &board.WorkerFacts{Found: true, AccountID: "a1"}, true, "a1"},
		{"참조한 세션 행이 원장에 없다", &board.WorkerFacts{Found: false, AccountID: "a1"}, false, ""},
		{"계정 없는 세션", &board.WorkerFacts{Found: true, MachineName: "m"}, false, ""},
	} {
		cf := cardFacts(kc, model.Item{ID: "c1"}, nil, board.PeopleFacts{Worker: c.worker})
		if cf.WorkerKnown != c.known || cf.Worker != c.want {
			t.Errorf("%s: 작업자 %q · 앎 %v, 기대 %q · %v", c.name, cf.Worker, cf.WorkerKnown, c.want, c.known)
		}
		none := board.Filter{Worker: []string{board.FilterNone}}
		if got := none.Match(cf, ""); got != (c.worker == nil) {
			t.Errorf("%s: worker=@none 이 %v - 작업 세션 참조가 없는 카드만 들어야 한다", c.name, got)
		}
	}
}

// TestKanbanGlance 는 칸반 한 장(board.json)의 기다림 · 막힘 · 한눈 목록을 잰다:
//
//   - 사람 차례에 두 번 들어간 카드의 turn_at 은 마지막 진입 시각이다(원장의 마지막 진입 기록과 같은 값).
//   - 막힘은 cardBlocked 하나다(끝난 카드는 마지막 판단이 blocked 여도 막히지 않았다). counts.blocked 는 전부 세고 glance 목록은 늦은
//     것부터 5장에서 자른다.
//   - 거른 질의(turn=mine - 사람 차례 카드 몇 장만 남는다)에서도 glance · counts.blocked 는 거르기 전 값이다.
//   - 마지막 판단 축을 못 읽으면 blocked · glance.blocked 가 null 이고 counts.blocked 키가 없으며 실패 한 줄 last_judgment 다. 사람 차례
//     진입 축을 못 읽으면 turn_at 이 null 이고 실패 한 줄 turn_at 이다(0 · 빈 목록으로 접지 않는다).
func TestKanbanGlance(t *testing.T) {
	s, st := newSvc(t)
	projectRow(t, st, "p")
	rawExec(t, st, `INSERT INTO account(id, login, display_name, role, created_at) VALUES ('alice', 'alice', 'alice', 'member', '2026-01-01T00:00:00.000000Z')`)
	add := func(id string, labels ...string) {
		t.Helper()
		if err := st.AddItem(ctx(), model.Item{Project: "p", ID: id, Title: "제목 " + id, Body: "요약 " + id, Labels: labels,
			Assignee: "alice", CreatedAt: time.Now()}); err != nil {
			t.Fatalf("항목 %s: %v", id, err)
		}
	}
	setLabels := func(id string, labels ...string) {
		t.Helper()
		if err := st.SetLabels(ctx(), "p", id, labels, ""); err != nil {
			t.Fatalf("꼬리표 %s: %v", id, err)
		}
	}
	base := time.Date(2026, 1, 2, 3, 0, 0, 0, time.UTC)
	blocked := func(id string, minute int) {
		t.Helper()
		if _, err := st.AddJudgment(ctx(), model.Judgment{Project: "p", Kind: model.JudgmentBlocked, Title: "막힘 " + id, Body: "본문",
			At: base.Add(time.Duration(minute) * time.Minute), Links: []model.JudgmentLink{{TargetKind: "item", TargetID: id}}}); err != nil {
			t.Fatal(err)
		}
	}
	add("h1", judge.StatusHuman)
	setLabels("h1")
	setLabels("h1", judge.StatusHuman) // 두 번째 진입
	add("ans", judge.StatusHuman)      // 사람 차례 → 했어(동작 기록 · human-done): 진입 기록이 있어도 turn_at 은 null, back_at 은 동작 시각
	setLabels("ans", judge.StatusHumanDone)
	ansAt := recordAct(t, st, "ans")
	// 옮겨 와 다시 만든 카드: 원장의 진입이 지금 카드의 생성보다 앞서면(같은 좌표 옛 카드의 진입) 그 카드의 차례가 아니다(store.RecordOfCard).
	add("re", judge.StatusHuman)
	rawExec(t, st, `UPDATE item SET created_at = '2099-01-01T00:00:00.000000Z' WHERE project = 'p' AND id = 're'`)
	for i := range 6 {
		id := fmt.Sprintf("b%d", i)
		add(id)
		blocked(id, i)
		add(fmt.Sprintf("r%d", i), judge.StatusRunning)
	}
	add("fin")
	blocked("fin", 60)
	add("db", judge.StatusHuman) // 돌아간 꼬리표를 단 채 닫힌 카드: 사람 차례가 아니다(board.InHumanTurnState) - back_at · 내 할 일 수에 안 든다
	setLabels("db", judge.StatusHumanDone)
	if _, err := st.DB().ExecContext(ctx(), `UPDATE item SET state = 'done', close_reason = '끝', closed_at = created_at WHERE project = 'p' AND id IN ('fin', 'db')`); err != nil {
		t.Fatal(err)
	}
	last := lastEventAt(t, st, store.EventItemHumanTurn, "h1")
	var entries int
	if err := st.DB().QueryRowContext(ctx(), `SELECT count(*) FROM event WHERE project = 'p' AND kind = 'item.human_turn' AND payload::json ->> 'item' = 'h1'`).Scan(&entries); err != nil || entries != 2 {
		t.Fatalf("h1 의 진입 기록 %d 개(%v) - 둘이어야 한다", entries, err)
	}

	ids := func(ls []BoardCardLine) []string {
		var out []string
		for _, l := range ls {
			out = append(out, l.ID)
		}
		return out
	}
	full := BoardQueryInput{Filter: board.Filter{Project: "p"}, Done: 30}
	mine := BoardQueryInput{Filter: board.Filter{Project: "p", Turn: board.FilterMine}, Done: 30}
	for _, in := range []BoardQueryInput{full, mine} {
		v, err := s.KanbanQuery(ctx(), in)
		if err != nil {
			t.Fatal(err)
		}
		if len(v.Failures) != 0 {
			t.Errorf("실패 줄 = %+v", v.Failures)
		}
		if n, ok := v.Counts[CountBlocked]; !ok || n != 6 {
			t.Errorf("turn=%q: counts.blocked = %d(%v) - 거르기 전 6 이어야 한다", in.Filter.Turn, n, ok)
		}
		// 내 할 일(h1 · re - 보는 이가 계정 없는 주체라 담당과 무관) · 돌아간 것(ans - 닫힌 db 는 아니다)도 거르기 전 수다.
		if n, ok := v.Counts[CountMine]; !ok || n != 2 {
			t.Errorf("turn=%q: counts.mine = %d(%v) - 거르기 전 내 할 일 2 여야 한다", in.Filter.Turn, n, ok)
		}
		if n, ok := v.Counts[CountAnswered]; !ok || n != 1 {
			t.Errorf("turn=%q: counts.answered = %d(%v) - 거르기 전 돌아간 카드 1 이어야 한다", in.Filter.Turn, n, ok)
		}
		if got, want := ids(v.Glance.Blocked), []string{"b5", "b4", "b3", "b2", "b1"}; !slices.Equal(got, want) {
			t.Errorf("turn=%q: glance.blocked = %v - 늦은 것부터 5장 %v", in.Filter.Turn, got, want)
		}
		if b := v.Glance.Blocked; len(b) > 0 && (b[0].Line != "막힘 b5" || !b[0].At.Equal(base.Add(5*time.Minute))) {
			t.Errorf("glance.blocked[0] = %+v - 마지막 판단의 줄 · 시각", b[0])
		}
		if len(v.Glance.Running) != 5 || !slices.Contains([]string{"r0", "r1", "r2", "r3", "r4", "r5"}, v.Glance.Running[0].ID) {
			t.Errorf("turn=%q: glance.running = %v - 진행 중 열에서 5장", in.Filter.Turn, ids(v.Glance.Running))
		}
		if got := ids(v.Glance.Answered); !slices.Equal(got, []string{"ans"}) || !v.Glance.Answered[0].At.Equal(ansAt) {
			t.Errorf("turn=%q: glance.answered = %+v - 돌아간 카드 ans 하나, 시각은 동작 %v", in.Filter.Turn, v.Glance.Answered, ansAt)
		}
		if in.Filter.Turn == board.FilterMine {
			if len(v.Cards) >= 16 {
				t.Errorf("내 차례에 카드 %d 장 - 거르기가 안 걸렸다(이 시험은 거른 질의의 한눈을 잰다)", len(v.Cards))
			}
			continue
		}
		cards := map[string]KanbanCard{}
		for _, c := range v.Cards {
			cards[c.ID] = c
		}
		if c := cards["h1"]; c.TurnAt == nil || !c.TurnAt.Equal(last) {
			t.Errorf("h1 turn_at = %v - 마지막 진입 %v", c.TurnAt, last)
		}
		for id, want := range map[string]bool{"b0": true, "h1": false, "fin": false, "r0": false} {
			if c := cards[id]; c.Blocked == nil || *c.Blocked != want {
				t.Errorf("%s blocked = %v - %v 여야 한다", id, c.Blocked, want)
			}
		}
		for _, id := range []string{"b0", "r0", "ans", "fin", "re", "db"} {
			if cards[id].TurnAt != nil {
				t.Errorf("%s turn_at = %v - 할 일이 아니거나(돌아간 카드도) 생성 앞 진입뿐인 카드는 null", id, cards[id].TurnAt)
			}
		}
		for id, c := range cards {
			if (id == "ans") != (c.BackAt != nil) {
				t.Errorf("%s back_at = %v - 돌아간 카드 ans 만 싣는다", id, c.BackAt)
			}
		}
		if c := cards["ans"]; c.BackAt == nil || !c.BackAt.Equal(ansAt) {
			t.Errorf("ans back_at = %v - 동작 시각 %v", c.BackAt, ansAt)
		}
	}

	failed := func(v KanbanView, axis string) bool {
		for _, f := range v.Failures {
			if f.Axis == axis {
				return true
			}
		}
		return false
	}
	// 마지막 판단 축 실패: 막힘은 모름(null · 키 없음), 진입 시각은 선다.
	if _, err := st.DB().ExecContext(ctx(), `ALTER TABLE judgment_link RENAME TO judgment_link_hidden`); err != nil {
		t.Fatal(err)
	}
	v, err := s.KanbanQuery(ctx(), full)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := v.Counts[CountBlocked]; ok || v.Glance.Blocked != nil || !failed(v, store.AxisLastJudgment) || failed(v, store.AxisHumanTurns) {
		t.Errorf("판단 축 실패: counts %v · glance.blocked %v · 실패 %+v", v.Counts, v.Glance.Blocked, v.Failures)
	}
	for _, c := range v.Cards {
		if c.Blocked != nil || c.LastJudgment != nil {
			t.Errorf("판단 축 실패에 %s blocked %v · 판단 %v - null 이어야 한다", c.ID, c.Blocked, c.LastJudgment)
		}
		if c.ID == "h1" && c.TurnAt == nil {
			t.Error("판단 축 실패에 진입 시각까지 빠졌다")
		}
	}
	if raw, _ := json.Marshal(v.Glance); !strings.Contains(string(raw), `"blocked":null`) {
		t.Errorf("glance = %s - blocked 가 null 로 실려야 한다", raw)
	}
	if _, err := st.DB().ExecContext(ctx(), `ALTER TABLE judgment_link_hidden RENAME TO judgment_link`); err != nil {
		t.Fatal(err)
	}

	// 사람 차례 진입 축 실패(진입 색인이 가리키는 표를 못 읽는다): turn_at 이 null, 실패 한 줄 turn_at, 막힘은 선다.
	if _, err := st.DB().ExecContext(ctx(), `ALTER TABLE event RENAME TO event_hidden`); err != nil {
		t.Fatal(err)
	}
	defer st.DB().ExecContext(ctx(), `ALTER TABLE event_hidden RENAME TO event`)
	v, err = s.KanbanQuery(ctx(), full)
	if err != nil {
		t.Fatal(err)
	}
	if !failed(v, store.AxisHumanTurns) || v.Counts[CountBlocked] != 6 {
		t.Errorf("진입 축 실패: 실패 %+v · counts %v", v.Failures, v.Counts)
	}
	if _, ok := v.Counts[CountAnswered]; ok || v.Counts[CountMine] != 2 {
		t.Errorf("진입 축 실패: counts %v - answered 키가 없고(돌아간 때를 모른다) mine 은 선다(꼬리표 판정)", v.Counts)
	}
	for _, c := range v.Cards {
		if c.TurnAt != nil || c.BackAt != nil {
			t.Errorf("진입 축 실패에 %s turn_at = %v · back_at = %v - null 이어야 한다", c.ID, c.TurnAt, c.BackAt)
		}
	}
	if v.Glance.Answered != nil {
		t.Errorf("진입 축 실패에 glance.answered = %v - 돌아간 때를 모르니 null 이어야 한다", ids(v.Glance.Answered))
	}
}

// recordAct 는 카드 id 에 사람 동작(했어) 기록을 남기고(서비스의 노트 길과 같은 store.Tx.RecordHumanAct) 그 기록의 시각을 돌려준다.
func recordAct(t *testing.T, st *store.Store, id string) time.Time {
	t.Helper()
	if err := st.Tx(ctx(), func(tx *store.Tx) error { return tx.RecordHumanAct("p", id, "", board.ActDone) }); err != nil {
		t.Fatalf("동작 %s: %v", id, err)
	}
	return lastEventAt(t, st, store.EventItemHumanAct, id)
}

// lastEventAt 은 카드 id 의 kind 기록 가운데 마지막 것의 시각이다.
func lastEventAt(t *testing.T, st *store.Store, kind, id string) time.Time {
	t.Helper()
	var raw string
	if err := st.DB().QueryRowContext(ctx(), `SELECT at FROM event WHERE project = 'p' AND kind = $1 AND payload::json ->> 'item' = $2
		ORDER BY id DESC LIMIT 1`, kind, id).Scan(&raw); err != nil {
		t.Fatalf("%s 의 %s 기록: %v", id, kind, err)
	}
	at, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil {
		t.Fatal(err)
	}
	return at
}

// TestKanbanGlanceTimes 는 한눈 목록과 사람 차례 시각이 만든 순이 아니라 반영 · 작업 순으로 서는지 잰다:
//
//   - answered: a0..a5 를 차례로 만들고 a1..a5, 마지막에 a0 을 「했어」로 돌려보내면 [a0 a5 a4 a3 a2] 다(만든 순이면 a0 이 빠진다). 동작
//     기록 없이 꼬리표만 돌려보낸 카드의 back_at 은 마지막 진입, 진입도 없이 돌아간 것(보드에서 맡긴 새 일)은 생성 시각이다.
//   - running: 시각은 작업 세션의 마지막 신호 → 선점 시각 → 생성 시각 순으로 대체한다(신호 · 선점 · 생성 시각이 서로 엇갈린 카드 셋).
//   - 선점된 사람 차례 할 일: 진행 중 열이어도 turn_at 은 그 진입이다(차례는 꼬리표가 정한다 - board.InHumanTurnState). 꼬리표 그대로 풀려도 같다.
//   - 사람 차례 축 · 한눈은 칸반 한 장(board.json)만 읽는다: 질의 한 장(/ui/query.json)은 turn_at · back_at 이 null 이고 glance ·
//     counts.blocked 키가 없다.
func TestKanbanGlanceTimes(t *testing.T) {
	s, st := newSvc(t)
	projectRow(t, st, "p")
	rawExec(t, st, `INSERT INTO account(id, login, display_name, role, created_at) VALUES ('alice', 'alice', 'alice', 'member', '2026-01-01T00:00:00.000000Z')`)
	now := time.Now().UTC().Truncate(time.Microsecond)
	ago := func(m int) time.Time { return now.Add(-time.Duration(m) * time.Minute) }
	add := func(id string, born time.Time, labels ...string) {
		t.Helper()
		if err := st.AddItem(ctx(), model.Item{Project: "p", ID: id, Title: "제목 " + id, Body: "요약 " + id, Labels: labels,
			Assignee: "alice", CreatedAt: born}); err != nil {
			t.Fatalf("항목 %s: %v", id, err)
		}
	}
	setLabels := func(id string, labels ...string) {
		t.Helper()
		if err := st.SetLabels(ctx(), "p", id, labels, ""); err != nil {
			t.Fatalf("꼬리표 %s: %v", id, err)
		}
	}
	add("ask", ago(500), judge.StatusHumanAsk) // 진입 · 동작 기록 없이 돌아간 것
	add("lbl", ago(400), judge.StatusHuman)
	setLabels("lbl", judge.StatusHumanDone) // 동작 기록 없이 꼬리표만
	lblEntry := lastEventAt(t, st, store.EventItemHumanTurn, "lbl")
	for i := range 6 {
		add(fmt.Sprintf("a%d", i), ago(300-i), judge.StatusHuman)
	}
	var a0 time.Time
	for _, i := range []int{1, 2, 3, 4, 5, 0} { // 먼저 만든 a0 을 마지막에 돌려보낸다
		id := fmt.Sprintf("a%d", i)
		setLabels(id, judge.StatusHumanDone)
		a0 = recordAct(t, st, id)
	}
	add("cr", ago(200), judge.StatusHuman)
	crEntry := lastEventAt(t, st, store.EventItemHumanTurn, "cr")

	// 진행 중 셋: rs 는 신호(1분 전) · 선점(60분 전) · 생성(30분 전), rc 는 신호 없이 선점(10분 전) · 생성(95분 전), rn 은 꼬리표만(생성 90분 전).
	// 신호를 무시하면 rs 가, 선점을 무시하면 rc 가, 정렬을 빼면(만든 순 rc · rn · rs) 순서가 어긋난다.
	stamp := func(at time.Time) string { return "'" + at.Format("2006-01-02T15:04:05.000000Z") + "'" }
	rawExec(t, st, `INSERT INTO machine(id, hostname, first_seen, last_seen) VALUES ('m', 'm', `+stamp(ago(999))+`, `+stamp(ago(999))+`)`,
		`INSERT INTO session(id, project, machine_id, worktree, cc_session_id, opened_at) VALUES ('s1', 'p', 'm', '/w1', 'c1', `+stamp(ago(999))+`)`,
		`INSERT INTO session(id, project, machine_id, worktree, cc_session_id, opened_at) VALUES ('s2', 'p', 'm', '/w2', 'c2', `+stamp(ago(999))+`)`,
		`INSERT INTO signal(session_id, kind, at) VALUES ('s1', 'tool', `+stamp(ago(1))+`)`)
	add("rc", ago(95))
	add("rn", ago(90), judge.StatusRunning)
	add("rs", ago(30))
	claim := func(id, sid string, at time.Time) {
		t.Helper()
		if _, err := st.ClaimItem(ctx(), "p", id, sid, at); err != nil {
			t.Fatalf("선점 %s: %v", id, err)
		}
	}
	claim("rs", "s1", ago(60))
	claim("rc", "s2", ago(10))

	ids := func(ls []BoardCardLine) []string {
		var out []string
		for _, l := range ls {
			out = append(out, l.ID)
		}
		return out
	}
	full := BoardQueryInput{Filter: board.Filter{Project: "p"}, Done: 30}
	kanban := func() (KanbanView, map[string]KanbanCard) {
		t.Helper()
		v, err := s.KanbanQuery(ctx(), full)
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range v.Failures { // 선점 세션의 git 파생(없는 경로)은 이 시험의 축이 아니다
			if f.Axis == store.AxisHumanTurns || f.Axis == store.AxisLastJudgment {
				t.Errorf("실패 줄 = %+v", f)
			}
		}
		cards := map[string]KanbanCard{}
		for _, c := range v.Cards {
			cards[c.ID] = c
		}
		return v, cards
	}
	v, cards := kanban()
	if got, want := ids(v.Glance.Answered), []string{"a0", "a5", "a4", "a3", "a2"}; !slices.Equal(got, want) {
		t.Errorf("glance.answered = %v - 돌려보낸 순(늦은 것부터) %v", got, want)
	}
	if n := v.Counts[CountAnswered]; n != 8 { // 목록은 5장에서 잘리고 수는 전부다(ask · lbl · a0..a5) - 화면의 「외 N장」
		t.Errorf("counts.answered = %d - 돌아간 카드 전부 8", n)
	}
	if l := v.Glance.Answered; len(l) > 0 && !l[0].At.Equal(a0) {
		t.Errorf("glance.answered[0] 시각 = %v - a0 의 동작 %v", l[0].At, a0)
	}
	for id, want := range map[string]time.Time{"a0": a0, "lbl": lblEntry, "ask": ago(500)} {
		if c := cards[id]; c.BackAt == nil || !c.BackAt.Equal(want) || c.TurnAt != nil {
			t.Errorf("%s back_at = %v · turn_at = %v - back_at %v · turn_at null 이어야 한다", id, c.BackAt, c.TurnAt, want)
		}
	}
	if c := cards["cr"]; c.TurnAt == nil || !c.TurnAt.Equal(crEntry) || c.BackAt != nil {
		t.Errorf("cr turn_at = %v · back_at = %v - 진입 %v · null", c.TurnAt, c.BackAt, crEntry)
	}
	if got, want := ids(v.Glance.Running), []string{"rs", "rc", "rn"}; !slices.Equal(got, want) {
		t.Errorf("glance.running = %v - 신호 → 선점 → 생성 시각으로 %v", got, want)
	}
	for i, want := range []time.Time{ago(1), ago(10), ago(90)} {
		if l := v.Glance.Running; i < len(l) && !l[i].At.Equal(want) {
			t.Errorf("glance.running[%d] (%s) 시각 = %v - %v", i, l[i].ID, l[i].At, want)
		}
	}

	// 질의 한 장(/ui/query.json)은 사람 차례 축 · 한눈을 안 싣는다.
	q, err := s.BoardQuery(ctx(), full)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := q.Counts[CountBlocked]; ok {
		t.Errorf("질의 한 장: counts %v - counts.blocked 키가 없어야 한다", q.Counts)
	}
	for _, c := range q.Cards {
		if c.TurnAt != nil || c.BackAt != nil {
			t.Errorf("질의 한 장의 %s turn_at = %v · back_at = %v - 칸반만 읽는다", c.ID, c.TurnAt, c.BackAt)
		}
	}
	if raw, _ := json.Marshal(q); strings.Contains(string(raw), `"glance"`) {
		t.Errorf("질의 한 장 응답에 glance 키가 실렸다 - 칸반 한 장만 싣는다")
	}

	// 선점된 사람 차례 할 일(진행 중 열 - 내 차례 행에 든다): turn_at 은 열과 무관하게 그 진입이다. 꼬리표 그대로 풀려도 같다.
	claim("cr", "s2", ago(5))
	if _, cards := kanban(); cards["cr"].Column != board.ColumnRunning || cards["cr"].MyTurn != board.HumanTodo || cards["cr"].TurnAt == nil ||
		!cards["cr"].TurnAt.Equal(crEntry) {
		t.Errorf("선점된 cr: 열 %s · my_turn %q · turn_at %v - 진행 중 열 · todo · 선점 전 진입 %v", cards["cr"].Column, cards["cr"].MyTurn, cards["cr"].TurnAt, crEntry)
	}
	if err := st.ReleaseClaim(ctx(), "p", "cr", "s2"); err != nil {
		t.Fatal(err)
	}
	if _, cards := kanban(); cards["cr"].Column != board.ColumnHuman || cards["cr"].TurnAt == nil || !cards["cr"].TurnAt.Equal(crEntry) {
		t.Errorf("풀린 cr: 열 %s · turn_at %v - 사람 차례 열 · 선점 전 진입 %v", cards["cr"].Column, cards["cr"].TurnAt, crEntry)
	}

	// 선점된 돌아간 카드(진행 중 열 - 화면은 열과 무관하게 my_turn back 「반영됨」): 시각 · 목록 · 수가 같은 판정(board.InHumanTurnState)이다 -
	// 사람 차례 열에서만 세면 화면의 줄은 있는데 수가 빠진다.
	claim("a0", "s2", ago(2))
	v, cards = kanban()
	if c := cards["a0"]; c.Column != board.ColumnRunning || c.MyTurn != board.HumanBack || c.BackAt == nil || !c.BackAt.Equal(a0) {
		t.Errorf("선점된 a0: 열 %s · my_turn %q · back_at %v - 진행 중 열 · back · 돌려보낸 때 %v", c.Column, c.MyTurn, c.BackAt, a0)
	}
	if n := v.Counts[CountAnswered]; n != 8 {
		t.Errorf("선점된 a0: counts.answered = %d - 열과 무관하게 돌아간 카드 전부 8", n)
	}
	if got, want := ids(v.Glance.Answered), []string{"a0", "a5", "a4", "a3", "a2"}; !slices.Equal(got, want) {
		t.Errorf("선점된 a0: glance.answered = %v - 진행 중 열이어도 돌려보낸 순 %v", got, want)
	}
	if got := ids(v.Glance.MyAnswered); !slices.Equal(got, ids(v.Glance.Answered)) { // 계정 없는 주체: 돌아간 카드 전부가 「내 것」(board.MyTurn)
		t.Errorf("선점된 a0: glance.my_answered = %v - 계정 없는 주체는 answered 와 같다 %v", got, ids(v.Glance.Answered))
	}
	if !slices.Contains(ids(v.Glance.Running), "a0") {
		t.Errorf("선점된 a0: glance.running = %v - 진행 중 목록에도 그대로 든다(따로 센다)", ids(v.Glance.Running))
	}
}

// TestKanbanGlanceMyAnswered 는 내 돌아간 카드(glance.my_answered)가 거르기 전에 서버에서 모이는지 잰다: 남의 최근 반환 6장과 더 오래된 내 반환
// 1장이 있을 때, 내 카드와 맞지 않는 검색어로 걸러도 my_answered 는 [내 카드]이고(answered 의 앞 5장에는 없다), 검색 전후에 한눈이 같다.
func TestKanbanGlanceMyAnswered(t *testing.T) {
	s, st := newSvc(t)
	projectRow(t, st, "p")
	rawExec(t, st, `INSERT INTO account(id, login, display_name, role, created_at) VALUES ('alice', 'alice', 'alice', 'admin', '2026-01-01T00:00:00.000000Z')`,
		`INSERT INTO account(id, login, display_name, role, created_at) VALUES ('bob', 'bob', 'bob', 'member', '2026-01-01T00:00:00.000000Z')`)
	now := time.Now().UTC().Truncate(time.Microsecond)
	add := func(id, title string, born time.Time) {
		t.Helper()
		if err := st.AddItem(ctx(), model.Item{Project: "p", ID: id, Title: title, Body: "요약", Labels: []string{judge.StatusHumanAsk},
			CreatedAt: born}); err != nil {
			t.Fatalf("항목 %s: %v", id, err)
		}
	}
	add("mine", "내 오래된 반환", now.Add(-10*time.Hour)) // 진입 · 동작 없이 돌아간 것 - back_at 은 생성 시각(남의 것보다 이르다)
	for i := range 6 {
		add(fmt.Sprintf("o%d", i), fmt.Sprintf("남의 배포 %d", i), now.Add(-time.Duration(i+1)*time.Minute))
	}
	rawExec(t, st, `UPDATE item SET created_by = 'bob' WHERE project = 'p'`, `UPDATE item SET created_by = 'alice' WHERE project = 'p' AND id = 'mine'`)
	alice := asAccount("alice", auth.RoleAdmin)
	glance := func(q ...string) (BoardGlance, map[string]int, int) {
		t.Helper()
		v, err := s.KanbanQuery(alice, BoardQueryInput{Filter: board.Filter{Project: "p", Q: q}, Done: 30})
		if err != nil {
			t.Fatal(err)
		}
		return *v.Glance, v.Counts, len(v.Cards)
	}
	ids := func(ls []BoardCardLine) []string {
		out := []string{}
		for _, l := range ls {
			out = append(out, l.ID)
		}
		return out
	}
	all, counts, n := glance()
	searched, sCounts, sn := glance("배포")
	if sn >= n || sn != 6 {
		t.Fatalf("검색 「배포」가 카드 %d / %d 장 - 남의 6장만 남아야 한다(이 시험은 내 카드를 거른 답을 잰다)", sn, n)
	}
	if got := ids(searched.MyAnswered); !slices.Equal(got, []string{"mine"}) {
		t.Errorf("검색 뒤 glance.my_answered = %v - 거르기 전 내 반환 [mine]", got)
	}
	if slices.Contains(ids(searched.Answered), "mine") || len(searched.Answered) != 5 {
		t.Errorf("glance.answered = %v - 프로젝트 최근 5장(남의 것)이라 mine 이 없다(그래서 my_answered 가 따로다)", ids(searched.Answered))
	}
	if !slices.Equal(ids(all.MyAnswered), ids(searched.MyAnswered)) || !slices.Equal(ids(all.Answered), ids(searched.Answered)) ||
		counts[CountAnswered] != 7 || sCounts[CountAnswered] != 7 {
		t.Errorf("검색 전후 한눈이 다르다: my %v / %v · answered %v / %v · 수 %d / %d", ids(all.MyAnswered), ids(searched.MyAnswered),
			ids(all.Answered), ids(searched.Answered), counts[CountAnswered], sCounts[CountAnswered])
	}
}

// TestKanbanBackAtAfterMove 는 다른 프로젝트로 옮긴 돌아간 카드의 back_at 이 옮기기 전과 같은지 잰다(store 의 carryHumanTurn). 대상
// 프로젝트에는 같은 id 로 살다 떠난 옛 카드의 기록(진입 · 동작, 옮긴 카드의 것보다 늦은 시각)이 남아 있다 - 그 시각을 채택하면 안 된다.
//
//   - mv: 「했어」로 돌려보낸 카드 - 옛 동작의 시각 그대로(이동 시각이 아니다).
//   - lb: 동작 없이 꼬리표만 돌려보낸 카드 - 옛 진입 시각.
//   - nw: 진입 · 동작 없이 돌아간 카드(보드에서 맡긴 새 일) - 생성 시각.
func TestKanbanBackAtAfterMove(t *testing.T) {
	s, st := newSvc(t)
	projectRow(t, st, "p")
	projectRow(t, st, "q")
	rawExec(t, st, `INSERT INTO account(id, login, display_name, role, created_at) VALUES ('alice', 'alice', 'alice', 'member', '2026-01-01T00:00:00.000000Z')`)
	now := time.Now().UTC().Truncate(time.Microsecond)
	add := func(id string, born time.Time, labels ...string) {
		t.Helper()
		if err := st.AddItem(ctx(), model.Item{Project: "p", ID: id, Title: "제목 " + id, Body: "요약 " + id, Labels: labels,
			Assignee: "alice", CreatedAt: born}); err != nil {
			t.Fatalf("항목 %s: %v", id, err)
		}
	}
	back := func(id string) {
		t.Helper()
		if err := st.SetLabels(ctx(), "p", id, []string{judge.StatusHumanDone}, ""); err != nil {
			t.Fatalf("꼬리표 %s: %v", id, err)
		}
	}
	add("mv", now.Add(-3*time.Hour), judge.StatusHuman)
	mvAct := recordAct(t, st, "mv")
	back("mv")
	add("lb", now.Add(-2*time.Hour), judge.StatusHuman)
	lbEntry := lastEventAt(t, st, store.EventItemHumanTurn, "lb")
	back("lb")
	nwBorn := now.Add(-time.Hour)
	add("nw", nwBorn, judge.StatusHumanAsk)
	later := "'" + now.Add(time.Hour).Format("2006-01-02T15:04:05.000000Z") + "'"
	for _, id := range []string{"mv", "lb", "nw"} { // q 에 같은 id 로 살다 떠난 옛 카드의 기록
		rawExec(t, st, `INSERT INTO event(at, project, kind, payload) VALUES (`+later+`, 'q', 'item.human_turn', '{"item":"`+id+`","tx":"committed"}')`,
			`INSERT INTO event(at, project, kind, payload) VALUES (`+later+`, 'q', 'item.human_act', '{"item":"`+id+`","mode":"done","tx":"committed"}')`)
	}
	for _, id := range []string{"mv", "lb", "nw"} {
		if _, err := st.MoveItem(ctx(), store.MoveWrite{Project: "p", ItemID: id, To: "q"}); err != nil {
			t.Fatalf("옮기기 %s: %v", id, err)
		}
	}
	v, err := s.KanbanQuery(ctx(), BoardQueryInput{Filter: board.Filter{Project: "q"}, Done: 30})
	if err != nil {
		t.Fatal(err)
	}
	cards := map[string]KanbanCard{}
	for _, c := range v.Cards {
		cards[c.ID] = c
	}
	for id, want := range map[string]time.Time{"mv": mvAct, "lb": lbEntry, "nw": nwBorn} {
		if c, ok := cards[id]; !ok || c.HumanState != board.HumanBack || c.BackAt == nil || !c.BackAt.Equal(want) {
			t.Errorf("옮긴 %s: 상태 %q · back_at %v - 옮기기 전 값 %v 여야 한다", id, c.HumanState, c.BackAt, want)
		}
	}
	ids := []string{}
	for _, l := range v.Glance.Answered {
		ids = append(ids, l.ID)
	}
	if want := []string{"lb", "mv", "nw"}; !slices.Equal(ids, want) {
		t.Errorf("glance.answered = %v - 옮기기 전 시각으로 늦은 것부터 %v", ids, want)
	}
}

// TestKanbanBackAtAfterMoveWithBrokenStamps 는 사람 차례 기록의 시각 칸이 망가졌거나 범위 밖인 카드를 옮기고 읽을 때, 쓰는 쪽(store 의
// carryHumanTurn)과 읽는 쪽(칸반 turn_at · back_at)이 같은 사슬(store.HumanTurnStamps)로 그 카드 하나만 「모름」으로 가리는지 잰다. 망가진
// 기록은 시험 PG 에 직접 덧붙인다(event 는 추가 전용이라 그 카드의 마지막 기록이 된다). p 에서 q 로 옮기는 돌아간 카드:
//
//   - ok: 시각이 성한 「했어」 카드 - 옛 동작 시각, 표지 없음(대조군).
//   - ba: 동작 시각이 망가졌다 - 옛 진입 시각, 모름.
//   - be: 동작 시각은 빈 글, 진입 시각도 망가졌다 - 생성 시각, 모름.
//   - en: 동작 없이 꼬리표만 돌려보냈고 진입 시각이 망가졌다 - 생성 시각, 모름.
//   - ao: 진입은 망가졌고 그 뒤 동작은 성하다 - 그 동작 시각, 표지 없음(쓰지 않는 고리는 해석하지 않는다).
//   - fu: 동작 시각이 2099년 - 지금 뒤라 채택하지 않고 옛 진입 시각, 모름.
//   - pe: 동작 없이 진입 시각이 생성 앞 - 옛 카드의 기록이라 생성 시각, 표지 없음. q 에 남은 같은 id 옛 기록(범위 안 시각)도 채택하지 않는다.
//
// 이어서: en 을 q 에서 p 로 되옮겨도(p 에 그 카드의 망가진 옛 진입이 경계 앞에 남는다) p 의 사람 차례 축은 서고 p 에 남은 카드의 시각이
// 그대로다. ba · ok 를 q 에서 r 로 한 번 더 옮기면 표지가 그대로 이어진다(ba 만). p 에 남은 할 일 카드의 진입이 망가지면 그 카드만 turn_at
// null · 모름이고 축은 실패하지 않는다.
func TestKanbanBackAtAfterMoveWithBrokenStamps(t *testing.T) {
	s, st := newSvc(t)
	for _, p := range []string{"p", "q", "r"} {
		projectRow(t, st, p)
	}
	rawExec(t, st, `INSERT INTO account(id, login, display_name, role, created_at) VALUES ('alice', 'alice', 'alice', 'member', '2026-01-01T00:00:00.000000Z')`)
	now := time.Now().UTC().Truncate(time.Microsecond)
	stamp := func(at time.Time) string { return at.UTC().Format("2006-01-02T15:04:05.000000Z") }
	moved := []string{"ok", "ba", "be", "en", "ao", "fu", "pe"}
	born := map[string]time.Time{}
	entry := map[string]time.Time{}
	acted := map[string]time.Time{}
	add := func(i int, id string) {
		t.Helper()
		born[id] = now.Add(-time.Duration(10-i) * time.Hour)
		if err := st.AddItem(ctx(), model.Item{Project: "p", ID: id, Title: "제목 " + id, Body: "요약 " + id, Labels: []string{judge.StatusHuman},
			Assignee: "alice", CreatedAt: born[id]}); err != nil {
			t.Fatalf("항목 %s: %v", id, err)
		}
		entry[id] = lastEventAt(t, st, store.EventItemHumanTurn, id)
	}
	for i, id := range moved {
		add(i, id)
		if id != "en" && id != "pe" {
			acted[id] = recordAct(t, st, id)
		}
		if err := st.SetLabels(ctx(), "p", id, []string{judge.StatusHumanDone}, ""); err != nil {
			t.Fatalf("꼬리표 %s: %v", id, err)
		}
	}
	add(7, "st") // p 에 남는 할 일 - 성함
	add(8, "tb") // p 에 남는 할 일 - 진입이 망가진다
	ev := func(project, kind, id, at, mode string) {
		t.Helper()
		payload := `{"item":"` + id + `","tx":"committed"}`
		if mode != "" {
			payload = `{"item":"` + id + `","judgment":"","mode":"` + mode + `","tx":"committed"}`
		}
		if _, err := st.DB().ExecContext(ctx(), `INSERT INTO event(at, project, kind, payload) VALUES ($1, $2, $3, $4)`, at, project, kind, payload); err != nil {
			t.Fatal(err)
		}
	}
	ev("p", store.EventItemHumanAct, "ba", "어제쯤", board.ActDone)
	ev("p", store.EventItemHumanTurn, "be", "2026-13-45T99:00:00Z", "")
	ev("p", store.EventItemHumanAct, "be", "", board.ActDone)
	ev("p", store.EventItemHumanTurn, "en", "망가짐", "")
	ev("p", store.EventItemHumanTurn, "ao", "망가짐", "")
	acted["ao"] = now.Add(-10 * time.Minute)
	ev("p", store.EventItemHumanAct, "ao", stamp(acted["ao"]), board.ActDone)
	ev("p", store.EventItemHumanAct, "fu", "2099-01-01T00:00:00.000000Z", board.ActDone)
	ev("p", store.EventItemHumanTurn, "pe", stamp(born["pe"].Add(-time.Hour)), "")
	ev("q", store.EventItemHumanTurn, "pe", stamp(now.Add(-30*time.Minute)), "") // q 에 같은 id 로 살다 떠난 옛 카드
	ev("q", store.EventItemHumanAct, "pe", stamp(now.Add(-20*time.Minute)), board.ActDone)
	ev("p", store.EventItemHumanTurn, "tb", "망가짐", "")
	move := func(from, to string, ids ...string) {
		t.Helper()
		for _, id := range ids {
			if _, err := st.MoveItem(ctx(), store.MoveWrite{Project: from, ItemID: id, To: to}); err != nil {
				t.Fatalf("옮기기 %s %s → %s: %v - 옛 기록 시각이 망가져도 이동은 선다", id, from, to, err)
			}
		}
	}
	kanban := func(project string) map[string]KanbanCard {
		t.Helper()
		v, err := s.KanbanQuery(ctx(), BoardQueryInput{Filter: board.Filter{Project: project}, Done: 30})
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range v.Failures {
			if f.Axis == store.AxisHumanTurns {
				t.Errorf("%s 의 사람 차례 축 실패 %+v - 망가진 시각은 그 카드만 가린다", project, f)
			}
		}
		cards := map[string]KanbanCard{}
		for _, c := range v.Cards {
			cards[c.ID] = c
		}
		return cards
	}
	type want struct {
		at      time.Time
		unknown bool
	}
	// carried 는 project 에 이어 남긴 카드 id 의 동작 기록이 한 행이고, 그 at_unknown 표지가 unknown 과 맞는지 잰다 - 키가 있는가와 값이
	// JSON 불리언 true 인가를 따로 단정한다(->> 는 문자열 "true" 와 불리언을, 키 없음과 null 을 못 가른다).
	carried := func(project, id string, unknown bool) {
		t.Helper()
		var rows int
		var has bool
		var typ, val sql.NullString
		if err := st.DB().QueryRowContext(ctx(), `SELECT count(*), bool_or(payload::jsonb ? 'at_unknown'),
			max(jsonb_typeof(payload::jsonb -> 'at_unknown')), max((payload::jsonb -> 'at_unknown')::text) FROM event
			WHERE project = $1 AND kind = $2 AND payload::json ->> 'item' = $3`, project, store.EventItemHumanAct, id).Scan(&rows, &has, &typ, &val); err != nil {
			t.Fatal(err)
		}
		if rows != 1 || has != unknown || unknown && (typ.String != "boolean" || val.String != "true") {
			t.Errorf("%s 에 이어 남긴 %s 의 동작 기록: %d 행 · 키 %v · 꼴 %v · 값 %v - 한 행 · 키 %v(있으면 불리언 true)", project, id, rows, has, typ, val, unknown)
		}
	}
	check := func(project string, cards map[string]KanbanCard, wants map[string]want) {
		t.Helper()
		for id, w := range wants {
			c, ok := cards[id]
			if !ok || c.HumanState != board.HumanBack || c.BackAt == nil || !c.BackAt.Equal(w.at) || c.AtUnknown != w.unknown {
				t.Errorf("%s 의 %s: 상태 %q · back_at %v · at_unknown %v - %v · %v 여야 한다", project, id, c.HumanState, c.BackAt, c.AtUnknown, w.at, w.unknown)
			}
			carried(project, id, w.unknown)
		}
	}

	move("p", "q", moved...)
	q := map[string]want{"ok": {acted["ok"], false}, "ba": {entry["ba"], true}, "be": {born["be"], true}, "en": {born["en"], true},
		"ao": {acted["ao"], false}, "fu": {entry["fu"], true}}
	check("q", kanban("q"), q)
	if c := kanban("q")["pe"]; c.BackAt == nil || !c.BackAt.Equal(born["pe"]) || c.AtUnknown {
		t.Errorf("q 의 pe: back_at %v · at_unknown %v - 생성 시각 %v · false(생성 앞 진입 · q 의 옛 카드 기록을 채택하지 않는다)", c.BackAt, c.AtUnknown, born["pe"])
	}

	p := kanban("p")
	if c := p["st"]; c.TurnAt == nil || !c.TurnAt.Equal(entry["st"]) || c.AtUnknown {
		t.Errorf("p 의 st: turn_at %v · at_unknown %v - 진입 %v · false", c.TurnAt, c.AtUnknown, entry["st"])
	}
	if c := p["tb"]; c.TurnAt != nil || !c.AtUnknown {
		t.Errorf("p 의 tb: turn_at %v · at_unknown %v - 진입을 못 읽어 null · 모름", c.TurnAt, c.AtUnknown)
	}

	move("q", "p", "en") // P → Q → P: p 에 en 의 망가진 옛 진입이 경계 앞에 남는다
	p = kanban("p")
	check("p", p, map[string]want{"en": {born["en"], true}})
	if c := p["st"]; c.TurnAt == nil || !c.TurnAt.Equal(entry["st"]) {
		t.Errorf("왕복 뒤 p 의 st: turn_at %v - 진입 %v 그대로여야 한다", c.TurnAt, entry["st"])
	}

	move("q", "r", "ba", "ok") // 두 번째 이동에도 표지가 이어진다(ba 만)
	check("r", kanban("r"), map[string]want{"ba": {entry["ba"], true}, "ok": {acted["ok"], false}})
}

// TestLineTopKeepsNewestFirst 는 한눈 · 대시보드 막힌 카드의 앞 몇 장(lineTop)이 후보 전부를 줄 세운 앞 몇 장과 같고 수는 전부인지 잰다
// (시각이 같은 줄은 id 순).
func TestLineTopKeepsNewestFirst(t *testing.T) {
	base := time.Date(2026, 1, 2, 3, 0, 0, 0, time.UTC)
	var all []BoardCardLine
	top := newLineTop(glanceShown)
	for i := range 40 {
		l := BoardCardLine{ID: fmt.Sprintf("c%02d", (i*17)%40), At: base.Add(time.Duration((i*7)%13) * time.Minute)}
		all = append(all, l)
		top.push(l)
	}
	slices.SortStableFunc(all, func(a, b BoardCardLine) int {
		if newerLine(a, b) {
			return -1
		}
		if newerLine(b, a) {
			return 1
		}
		return 0
	})
	if !slices.Equal(top.lines, all[:glanceShown]) || top.total != 40 {
		t.Fatalf("앞 %d 장 = %+v (수 %d) - %+v (수 40)", glanceShown, top.lines, top.total, all[:glanceShown])
	}
	if empty := newLineTop(glanceShown); empty.lines == nil || empty.total != 0 {
		t.Fatalf("빈 목록 = %#v - 빈 목록(JSON [])이어야 한다", empty.lines)
	}
}

// TestKanbanItemBlocked 는 카드 상세(item.json)의 막힘이 목록과 같은 판정(judgeCard)인지 잰다: 마지막 판단이 blocked 인 대기 카드는 목록 · 상세
// 모두 blocked 참이고 마지막 판단 줄이 같다(막힘 판에서 연 서랍이 「대기」로 말하지 않는다). 막힘 뒤 다른 판단이 걸리면 둘 다 거짓, 판단이 없으면
// 거짓이다(판단을 못 읽은 상세는 judgeCard 를 부르지 않아 null 이다 - 그 축만 따로 끊을 길이 없어 여기서는 재지 않는다: 판단 링크 표를 숨기면
// 상세가 통째로 실패한다).
func TestKanbanItemBlocked(t *testing.T) {
	s, st := newSvc(t)
	projectRow(t, st, "p")
	for _, id := range []string{"w", "un", "plain"} {
		if err := st.AddItem(ctx(), model.Item{Project: "p", ID: id, Title: "제목 " + id, CreatedAt: time.Now()}); err != nil {
			t.Fatal(err)
		}
	}
	base := time.Date(2026, 1, 2, 3, 0, 0, 0, time.UTC)
	judgeItem := func(id string, kind model.JudgmentKind, minute int) {
		t.Helper()
		if _, err := st.AddJudgment(ctx(), model.Judgment{Project: "p", Kind: kind, Title: string(kind) + " " + id, Body: "본문",
			At: base.Add(time.Duration(minute) * time.Minute), Links: []model.JudgmentLink{{TargetKind: "item", TargetID: id}}}); err != nil {
			t.Fatal(err)
		}
	}
	judgeItem("w", model.JudgmentBlocked, 1)
	judgeItem("un", model.JudgmentBlocked, 1)
	judgeItem("un", model.JudgmentDecision, 2) // 막힘 뒤 결정 - 더는 막히지 않았다
	v, err := s.KanbanQuery(ctx(), BoardQueryInput{Filter: board.Filter{Project: "p"}, Done: 30})
	if err != nil {
		t.Fatal(err)
	}
	list := map[string]KanbanCard{}
	for _, c := range v.Cards {
		list[c.ID] = c
	}
	for id, want := range map[string]bool{"w": true, "un": false, "plain": false} {
		item, err := s.KanbanItem(ctx(), "p", id)
		if err != nil {
			t.Fatal(err)
		}
		c, l := item.Card, list[id]
		if c.Column != board.ColumnWaiting || c.Blocked == nil || *c.Blocked != want || l.Blocked == nil || *l.Blocked != *c.Blocked {
			show := func(b *bool) string {
				if b == nil {
					return "null"
				}
				return fmt.Sprint(*b)
			}
			t.Errorf("%s: 상세 열 %s · blocked %s, 목록 blocked %s - 둘 다 %v 여야 한다", id, c.Column, show(c.Blocked), show(l.Blocked), want)
		}
		if (c.LastJudgment == nil) != (l.LastJudgment == nil) || c.LastJudgment != nil && *c.LastJudgment != *l.LastJudgment {
			t.Errorf("%s: 상세 마지막 판단 %+v - 목록 %+v 와 같아야 한다", id, c.LastJudgment, l.LastJudgment)
		}
		if raw, _ := json.Marshal(item); want && !strings.Contains(string(raw), `"blocked":true`) {
			t.Errorf("%s: 상세 응답에 \"blocked\":true 가 없다 - 서랍의 상태 칸(P.slotOf)이 「대기」로 그린다", id)
		}
	}
}
