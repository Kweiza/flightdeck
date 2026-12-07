package service

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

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
	add("ans", judge.StatusHumanDone)
	// 옮겨 와 다시 만든 카드: 원장의 진입이 지금 카드의 생성보다 앞서면(같은 좌표 옛 카드의 진입) 그 카드의 차례가 아니다(turnOfCard).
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
	if _, err := st.DB().ExecContext(ctx(), `UPDATE item SET state = 'done', close_reason = '끝', closed_at = created_at WHERE project = 'p' AND id = 'fin'`); err != nil {
		t.Fatal(err)
	}
	var lastRaw string
	if err := st.DB().QueryRowContext(ctx(), `SELECT at FROM event WHERE project = 'p' AND kind = 'item.human_turn' AND payload::json ->> 'item' = 'h1'
		ORDER BY id DESC LIMIT 1`).Scan(&lastRaw); err != nil {
		t.Fatal(err)
	}
	last, err := time.Parse(time.RFC3339Nano, lastRaw)
	if err != nil {
		t.Fatal(err)
	}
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
		if got, want := ids(v.Glance.Blocked), []string{"b5", "b4", "b3", "b2", "b1"}; !slices.Equal(got, want) {
			t.Errorf("turn=%q: glance.blocked = %v - 늦은 것부터 5장 %v", in.Filter.Turn, got, want)
		}
		if b := v.Glance.Blocked; len(b) > 0 && (b[0].Line != "막힘 b5" || !b[0].At.Equal(base.Add(5*time.Minute))) {
			t.Errorf("glance.blocked[0] = %+v - 마지막 판단의 줄 · 시각", b[0])
		}
		if len(v.Glance.Running) != 5 || !slices.Contains([]string{"r0", "r1", "r2", "r3", "r4", "r5"}, v.Glance.Running[0].ID) {
			t.Errorf("turn=%q: glance.running = %v - 진행 중 열에서 5장", in.Filter.Turn, ids(v.Glance.Running))
		}
		if got := ids(v.Glance.Answered); !slices.Equal(got, []string{"ans"}) {
			t.Errorf("turn=%q: glance.answered = %v - 돌아간 카드 ans 하나", in.Filter.Turn, got)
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
		for _, id := range []string{"b0", "r0", "ans", "fin", "re"} {
			if cards[id].TurnAt != nil {
				t.Errorf("%s turn_at = %v - 사람 차례(할 일) 진입이 없거나 생성 앞 진입뿐인 카드는 null", id, cards[id].TurnAt)
			}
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
	for _, c := range v.Cards {
		if c.TurnAt != nil {
			t.Errorf("진입 축 실패에 %s turn_at = %v - null 이어야 한다", c.ID, c.TurnAt)
		}
	}
}
