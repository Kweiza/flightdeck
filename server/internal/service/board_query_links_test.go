package service

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/kweiza/flightdeck/internal/board"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/store"
)

// 표 보기의 선행 칩 · 막히는 카드 · 마지막 판단 한 줄(BoardQuery 의 after · blocks · last_judgment)을 잰다: 다른 카드의 제목은 열람 범위 안의
// 것만 싣고(범위 밖은 좌표만 · 막히는 것은 수만), 막히는 카드는 상한까지 + 전체 수, 칸마다 글 상한이 있어 응답이 선행 수에 비례해 묶인다.

// TestBoardQueryLinksKeepOutOfScopeTitles - 범위 밖 프로젝트 q 의 제목은 선행으로 걸어도 · q 가 이 카드를 기다려도 응답 바이트에 0 번이다.
func TestBoardQueryLinksKeepOutOfScopeTitles(t *testing.T) {
	s, st := newSvc(t)
	for _, p := range []string{"p", "q", "r"} {
		projectRow(t, st, p)
	}
	const secret = "범위밖비밀제목"
	raw := func(project, id, title string, after ...model.After) {
		t.Helper()
		if err := st.AddItem(ctx(), model.Item{Project: project, ID: id, Title: title, Body: "본문", After: after}); err != nil {
			t.Fatalf("항목 %s/%s: %v", project, id, err)
		}
	}
	raw("p", "a", "앞 일")
	raw("q", "qa", secret+" 선행")
	raw("p", "c", "남을 기다리는 일", model.After{Project: "q", Item: "qa"}, model.After{Item: "a"})
	raw("q", "qx", secret+" 기다림", model.After{Project: "p", Item: "a"})
	raw("r", "rb", "옆 프로젝트 일", model.After{Project: "p", Item: "a"})
	s.scopeHook = replaceScope(func(_ context.Context, _ store.ScopeReader, project string) (bool, error) { return project != "q", nil })
	defer func() { s.scopeHook = nil }()

	v, err := s.BoardQuery(ctx(), BoardQueryInput{Filter: board.Filter{Project: "p"}, Done: 30})
	if err != nil {
		t.Fatal(err)
	}
	body, _ := json.Marshal(v)
	if strings.Contains(string(body), secret) {
		t.Fatalf("범위 밖 프로젝트의 제목이 응답에 실렸다: %s", body)
	}
	cards := map[string]KanbanCard{}
	for _, c := range v.Cards {
		cards[c.ID] = c
	}
	c := cards["c"]
	if len(c.After) != 2 || !c.After[0].OutOfScope || c.After[0].Title != "" || c.After[0].Project != "q" ||
		c.After[1].Title != "앞 일" || c.After[1].State != model.ItemOpen || c.After[1].Project != "p" {
		t.Errorf("c 의 선행 = %+v", c.After)
	}
	a := cards["a"].Blocks
	if a == nil || a.Total != 3 || a.Hidden != 1 || len(a.Items) != 2 || a.Items[0].Item != "c" || a.Items[1].Project != "r" || a.Items[1].Title != "옆 프로젝트 일" {
		t.Errorf("a 를 기다리는 카드 = %+v", a)
	}
	if b := cards["c"].Blocks; b == nil || b.Total != 0 || len(b.Items) != 0 {
		t.Errorf("아무도 안 기다리는 카드 = %+v - 빈 목록(없음)이어야 한다", b)
	}
	if len(v.Failures) != 0 {
		t.Errorf("실패 줄 = %+v", v.Failures)
	}

	// 범위 판정이 실패하면 선행 축 실패 한 줄(겉말)이고 blocks 는 null 이다(「없음」으로 지어 내지 않는다). 원문은 응답에 없다.
	const marker = "끼운-범위-원문"
	s.scopeHook = replaceScope(func(_ context.Context, _ store.ScopeReader, project string) (bool, error) {
		if project == "q" {
			return false, fmt.Errorf("%s 조회 실패", marker)
		}
		return true, nil
	})
	v, err = s.BoardQuery(ctx(), BoardQueryInput{Filter: board.Filter{Project: "p"}, Done: 30})
	if err != nil {
		t.Fatal(err)
	}
	body, _ = json.Marshal(v)
	failed := false
	for _, f := range v.Failures {
		failed = failed || f.Axis == store.AxisAfter
	}
	if !failed || strings.Contains(string(body), marker) || strings.Contains(string(body), secret) {
		t.Fatalf("범위 판정 실패 = %+v - 선행 실패 한 줄 · 원문 없음이어야 한다", v.Failures)
	}
	for _, c := range v.Cards {
		if c.Blocks != nil {
			t.Errorf("%s 의 blocks = %+v - 선행 축 실패면 null 이다", c.ID, c.Blocks)
		}
		if c.LastJudgment != nil {
			t.Errorf("%s 의 마지막 판단 = %+v - 판단이 없다", c.ID, c.LastJudgment)
		}
	}
}

// TestBoardQueryLinksAreBounded - 막히는 카드는 BoardBlocksLimit 장까지 + 전체 수, 선행 · 막히는 카드의 제목은 familyTitle 상한, 판단 줄은
// board.JudgmentLineRunes 상한이다. 그래서 카드 하나가 더하는 바이트는 (선행 수 + 상한) × 제목 상한 + 줄 상한으로 묶인다.
func TestBoardQueryLinksAreBounded(t *testing.T) {
	s, st := newSvc(t)
	projectRow(t, st, "p")
	long := strings.Repeat("긴", 1000)
	if err := st.AddItem(ctx(), model.Item{Project: "p", ID: "root", Title: long, Body: "본문"}); err != nil {
		t.Fatal(err)
	}
	const many = BoardBlocksLimit + 7
	for i := range many {
		if err := st.AddItem(ctx(), model.Item{Project: "p", ID: fmt.Sprintf("k%02d", i), Title: long, Body: "본문",
			After: []model.After{{Item: "root"}}}); err != nil {
			t.Fatal(err)
		}
	}
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	for i, body := range []string{"옛 줄", "\n\n   " + long + "\n둘째 줄"} {
		if _, err := st.AddJudgment(ctx(), model.Judgment{Project: "p", Kind: model.JudgmentHandoff, Body: body, At: at.Add(time.Duration(i) * time.Minute),
			Links: []model.JudgmentLink{{TargetKind: "item", TargetID: "root"}}}); err != nil {
			t.Fatal(err)
		}
	}
	v, err := s.BoardQuery(ctx(), BoardQueryInput{Filter: board.Filter{Project: "p"}, Done: 30})
	if err != nil {
		t.Fatal(err)
	}
	var root, kid KanbanCard
	for _, c := range v.Cards {
		switch c.ID {
		case "root":
			root = c
		case "k00":
			kid = c
		}
	}
	b := root.Blocks
	if b == nil || b.Total != many || b.Hidden != 0 || len(b.Items) != BoardBlocksLimit || b.Items[0].Item != "k00" {
		t.Fatalf("막히는 카드 = %+v - 앞 %d 장과 전체 %d 여야 한다", b, BoardBlocksLimit, many)
	}
	maxTitle := 0
	for _, it := range b.Items {
		maxTitle = max(maxTitle, utf8.RuneCountInString(it.Title))
		if !it.TitleTruncated {
			t.Errorf("%s 의 긴 제목이 잘렸다는 표시가 없다", it.Item)
		}
	}
	if a := kid.After; len(a) != 1 || !a[0].TitleTruncated || utf8.RuneCountInString(a[0].Title) > maxTitle || maxTitle == 0 || maxTitle >= 1000 {
		t.Errorf("선행 제목 = %d 룬 · 막히는 카드 제목 상한 %d 룬", utf8.RuneCountInString(kid.After[0].Title), maxTitle)
	}
	j := root.LastJudgment
	if j == nil || j.Kind != model.JudgmentHandoff || utf8.RuneCountInString(j.Line) > board.JudgmentLineRunes || !strings.HasPrefix(j.Line, "긴긴") ||
		!j.At.Equal(at.Add(time.Minute)) {
		t.Fatalf("마지막 판단 = %+v - 가장 늦은 판단의 첫 줄을 %d 룬으로 잘라야 한다", j, board.JudgmentLineRunes)
	}
	// 카드 하나의 선행 · 막히는 카드 · 판단 칸 바이트 상한: 요약 하나 ≤ 제목 상한 × 3 바이트 + 좌표 · 칸 이름 몫.
	const perBrief = 3*200 + 200
	for _, c := range v.Cards {
		n := 0
		for _, x := range []any{c.After, c.Blocks, c.LastJudgment} {
			raw, _ := json.Marshal(x)
			n += len(raw)
		}
		if limit := (len(c.After)+BoardBlocksLimit)*perBrief + 3*board.JudgmentLineRunes + 200; n > limit {
			t.Errorf("%s 의 선행 · 판단 칸이 %d 바이트 - 상한 %d 를 넘는다", c.ID, n, limit)
		}
	}

	// 판단 링크를 못 읽으면 마지막 판단 축 실패 한 줄이고 칸은 모두 null 이다(「판단 없음」으로 접지 않는다). 카드 · 선행은 선다.
	if _, err := st.DB().ExecContext(ctx(), `ALTER TABLE judgment_link RENAME TO judgment_link_hidden`); err != nil {
		t.Fatal(err)
	}
	v, err = s.BoardQuery(ctx(), BoardQueryInput{Filter: board.Filter{Project: "p"}, Done: 30})
	if err != nil || len(v.Cards) != many+1 {
		t.Fatalf("판단 축 실패 = %v, 카드 %d 장 - 카드는 서야 한다", err, len(v.Cards))
	}
	axes := map[string]bool{}
	for _, f := range v.Failures {
		axes[f.Axis] = true
	}
	if !axes[store.AxisLastJudgment] || axes[store.AxisAfter] {
		t.Fatalf("실패 줄 = %+v - 마지막 판단만이어야 한다", v.Failures)
	}
	for _, c := range v.Cards {
		if c.LastJudgment != nil || c.Blocks == nil {
			t.Errorf("%s: 판단 %+v · 막히는 카드 %+v - 판단은 null, 선행 축은 그대로여야 한다", c.ID, c.LastJudgment, c.Blocks)
		}
	}
}

// TestBoardQueryLinksAxes 는 표 전용 축의 판정 몇 가지를 잰다:
//
//   - 끝난 카드는 아무것도 막지 않는다(선행 판정 judge.ItemDepSatisfied 와 같은 규칙 - 빈 목록), 버린 카드는 막히는 카드를 그대로 센다.
//   - 마지막 판단 한 줄은 토큰 꼴을 가린 뒤 자른다(제목 없는 판단의 본문 첫 줄에 붙여 넣은 토큰이 응답에 없다).
//   - 원래 선행 좌표(item_after)를 못 읽으면 카드마다 after · blocks 가 null 이고 실패 한 줄 after 다 - 질의 전체는 선다(빈 목록으로 지어 내지 않는다).
//   - 칸반 한 장(KanbanQuery)은 표 전용 축(선행 · 막히는 카드)을 안 읽는다: after · blocks 가 늘 null 이고, 그 원장 표를 못 읽어도 그 실패 줄이
//     없다. 마지막 판단은 막힘의 재료라 칸반도 읽는다(못 읽으면 실패 한 줄 last_judgment - TestKanbanGlance).
func TestBoardQueryLinksAxes(t *testing.T) {
	s, st := newSvc(t)
	projectRow(t, st, "p")
	raw := func(id string, after ...model.After) {
		t.Helper()
		if err := st.AddItem(ctx(), model.Item{Project: "p", ID: id, Title: "제목 " + id, Body: "본문", After: after}); err != nil {
			t.Fatalf("항목 %s: %v", id, err)
		}
	}
	raw("fin")
	raw("drp")
	raw("w1", model.After{Item: "fin"})
	raw("w2", model.After{Item: "drp"})
	if _, err := st.DB().ExecContext(ctx(), `UPDATE item SET state = 'done', close_reason = '끝', closed_at = created_at WHERE project = 'p' AND id = 'fin'`); err != nil {
		t.Fatal(err)
	}
	if _, err := st.DB().ExecContext(ctx(), `UPDATE item SET state = 'dropped', close_reason = '접음', closed_at = created_at WHERE project = 'p' AND id = 'drp'`); err != nil {
		t.Fatal(err)
	}
	token := "fdd_" + strings.Repeat("A1b2C3", 7) + "x"
	if _, err := st.AddJudgment(ctx(), model.Judgment{Project: "p", Kind: model.JudgmentDecision, Body: "\n  붙여 넣은 " + token + " 끝\n둘째 줄",
		At: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC), Links: []model.JudgmentLink{{TargetKind: "item", TargetID: "w1"}}}); err != nil {
		t.Fatal(err)
	}
	cardsOf := func(v BoardQueryView) map[string]KanbanCard {
		out := map[string]KanbanCard{}
		for _, c := range v.Cards {
			out[c.ID] = c
		}
		return out
	}
	q := BoardQueryInput{Filter: board.Filter{Project: "p"}, Done: 30}
	v, err := s.BoardQuery(ctx(), q)
	if err != nil {
		t.Fatal(err)
	}
	cards := cardsOf(v)
	if b := cards["fin"].Blocks; b == nil || b.Total != 0 || len(b.Items) != 0 {
		t.Errorf("끝난 카드의 막히는 카드 = %+v - 빈 목록이어야 한다(끝난 선행은 충족)", b)
	}
	if b := cards["drp"].Blocks; b == nil || b.Total != 1 || len(b.Items) != 1 || b.Items[0].Item != "w2" {
		t.Errorf("버린 카드의 막히는 카드 = %+v - 영영 안 풀리는 w2 를 센다", b)
	}
	body, _ := json.Marshal(v)
	if j := cards["w1"].LastJudgment; j == nil || strings.Contains(string(body), token) || !strings.Contains(j.Line, "fdd_…") || !strings.HasPrefix(j.Line, "붙여 넣은") {
		t.Fatalf("마지막 판단 줄 = %+v - 토큰을 가린 첫 줄이어야 한다", j)
	}

	// 원래 선행 좌표를 못 읽는다: 선행 축 실패 한 줄, 카드마다 after · blocks 가 null, 카드 · 마지막 판단은 선다.
	if _, err := st.DB().ExecContext(ctx(), `ALTER TABLE item_after RENAME TO item_after_hidden`); err != nil {
		t.Fatal(err)
	}
	v, err = s.BoardQuery(ctx(), q)
	if err != nil || len(v.Cards) != 4 {
		t.Fatalf("선행 좌표 실패 = %v, 카드 %d 장 - 질의는 서야 한다", err, len(v.Cards))
	}
	axes := map[string]bool{}
	for _, f := range v.Failures {
		axes[f.Axis] = true
	}
	if !axes[store.AxisAfter] || axes[store.AxisLastJudgment] {
		t.Fatalf("실패 줄 = %+v - 선행만이어야 한다", v.Failures)
	}
	for _, c := range v.Cards {
		if c.After != nil || c.Blocks != nil {
			t.Errorf("%s: after %+v · blocks %+v - 좌표를 못 읽었으면 null 이어야 한다", c.ID, c.After, c.Blocks)
		}
	}
	if j := cardsOf(v)["w1"].LastJudgment; j == nil {
		t.Error("선행 실패에 마지막 판단까지 빠졌다")
	}
	if raw, _ := json.Marshal(cardsOf(v)["w1"]); !strings.Contains(string(raw), `"after":null`) {
		t.Errorf("w1 = %s - after 가 null 로 실려야 한다(빈 목록 금지)", raw)
	}

	// 칸반 한 장은 표 전용 축을 안 읽는다 - item_after 를 못 읽는 원장에서도 그 실패 줄이 없고 칸은 null 이다(마지막 판단은 선다).
	k, err := s.KanbanQuery(ctx(), q)
	if err != nil || len(k.Cards) != 4 {
		t.Fatalf("칸반 = %v, 카드 %d 장", err, len(k.Cards))
	}
	for _, f := range k.Failures {
		if f.Axis == store.AxisAfter || f.Axis == store.AxisLastJudgment {
			t.Errorf("칸반 실패 줄 %+v - 칸반은 표 전용 축을 안 읽고, 마지막 판단은 읽었다", f)
		}
	}
	for _, c := range k.Cards {
		if c.After != nil || c.Blocks != nil || c.Blocked == nil {
			t.Errorf("칸반 카드 %s: after %+v · blocks %+v · 막힘 %v - 선행 칸은 늘 null, 막힘은 읽은 값이어야 한다", c.ID, c.After, c.Blocks, c.Blocked)
		}
	}
	if j := cardsOf(k.BoardQueryView)["w1"].LastJudgment; j == nil {
		t.Error("칸반 카드 w1 의 마지막 판단이 없다 - 칸반도 그 축을 읽는다")
	}
}
