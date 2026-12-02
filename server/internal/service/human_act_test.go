package service

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/board"
	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/store"
)

// 사람 동작(HumanAct)을 실제 원장(PG)으로 잰다: 한 쓰기 Tx 의 표지 대조 · 인가 · 경합 · 거절의 원장 변화 0 · 롤백.
// 계정은 humanFixture 의 셋이다 - owner(관리자 · 서버 소유자), alice(회원, 결정 카드의 담당자), bob(회원, 남).

// actBody 는 보기 둘(A · B)의 결정 카드 본문이다.
const actBody = "### 질문\n무엇으로 할까?\n### 보기: A\n가\n### 보기: B\n나\n선택: A | B"

// addActItem 은 alice 가 맡은 사람 차례(status:human) 결정 카드 id 를 만든다.
func addActItem(t *testing.T, f humanFixture, id string) {
	t.Helper()
	if err := f.st.AddItem(ctx(), model.Item{Project: "p", ID: id, Title: id, Body: actBody, CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.SetLabels(sharedCtx(), LabelInput{Project: "p", ItemID: id, Add: []string{judge.StatusHuman}}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.DB().Exec(`UPDATE item SET assignee = 'alice' WHERE project = 'p' AND id = $1`, id); err != nil {
		t.Fatal(err)
	}
}

func newActFixture(t *testing.T) humanFixture {
	t.Helper()
	f := newHumanFixture(t, true)
	addActItem(t, f, "d")
	return f
}

// seen 은 화면이 상세에서 본 표지다(show 의 view).
func (f humanFixture) seen(t *testing.T, id string) board.View {
	t.Helper()
	r, err := f.s.ShowItem(ctx(), ShowInput{Project: "p", ItemID: id})
	if err != nil {
		t.Fatal(err)
	}
	if r.View == nil {
		t.Fatalf("%s 의 show 에 view 가 없다(파생 %+v)", id, r.Derived)
	}
	return *r.View
}

// actIn 은 표지 v 를 그대로 기대값으로 싣는 요청이다.
func actIn(id, action string, v board.View) HumanActInput {
	rev, col, turn := v.Rev, v.Column, v.Turn
	return HumanActInput{Project: "p", ItemID: id, Action: action, ExpectedRev: &rev, ExpectedColumn: &col, ExpectedTurn: &turn}
}

func choose(id, choice string, v board.View) HumanActInput {
	in := actIn(id, board.ActChoose, v)
	in.Choice = choice
	return in
}

// ledger 는 원장의 업무 행 · 커밋된 이벤트를 한 줄로 찍는다. 거절 앞뒤가 같아야 한다(멱등 행은 api 시험이 잰다).
func (f humanFixture) ledger(t *testing.T) string {
	t.Helper()
	var b strings.Builder
	for _, q := range []string{
		`SELECT COUNT(*) FROM judgment`, `SELECT COUNT(*) FROM judgment_link`, `SELECT COUNT(*) FROM item_revision`,
		`SELECT COUNT(*) FROM claim`, `SELECT COUNT(*) FROM item`,
		`SELECT COUNT(*) FROM event WHERE payload NOT LIKE '%rolled_back%'`,
	} {
		fmt.Fprintf(&b, "%d ", countRows(t, f.st, q))
	}
	rows, err := f.st.DB().Query(`SELECT id, labels, COALESCE(assignee, ''), state FROM item ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var id, labels, assignee, state string
		if err := rows.Scan(&id, &labels, &assignee, &state); err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(&b, "| %s %s %s %s ", id, labels, assignee, state)
	}
	return b.String()
}

// choiceNotes 는 항목 id 에 걸린 고르기 노트(board.HumanNoteAct)다.
func (f humanFixture) choiceNotes(t *testing.T, id string) []model.Judgment {
	t.Helper()
	js, err := f.st.JudgmentsForItem(ctx(), "p", id)
	if err != nil {
		t.Fatal(err)
	}
	return slices.DeleteFunc(js, func(j model.Judgment) bool { return board.HumanNoteAct(j) != board.ActChoose })
}

func conflictCode(err error) (string, *board.View) {
	var c *HumanActConflictError
	if errors.As(err, &c) {
		return c.Code, c.Current
	}
	return "", nil
}

func TestHumanActChooseWritesLabelAndNoteInOneTx(t *testing.T) {
	f := newActFixture(t)
	v := f.seen(t, "d")
	if v.Column != board.ColumnHuman || v.HumanState != board.HumanTodo || v.Turn != "" || v.Chosen != "" {
		t.Fatalf("처음 표지 = %+v", v)
	}
	res, err := f.s.HumanAct(asAccount("alice", auth.RoleMember), choose("d", "A", v))
	if err != nil {
		t.Fatal(err)
	}
	if res.Judgment == nil || res.Judgment.SessionID != "" || res.Judgment.Title != board.ChoiceTitle("A") ||
		res.Judgment.Body != board.ChoicePrefix+"A" {
		t.Fatalf("노트 = %+v", res.Judgment)
	}
	if !slices.Equal(res.Labels.After, []string{judge.StatusHumanDone}) || !slices.Equal(res.Labels.Added, []string{judge.StatusHumanDone}) ||
		!slices.Equal(res.Labels.Removed, []string{judge.StatusHuman}) {
		t.Fatalf("꼬리표 = %+v", res.Labels)
	}
	if res.View.Chosen != "A" || res.View.Turn != res.Judgment.ID || res.View.HumanState != board.HumanBack || res.Assignee != "alice" {
		t.Fatalf("뒤 표지 = %+v 담당자 %q", res.View, res.Assignee)
	}
	if got := f.seen(t, "d"); got != res.View {
		t.Fatalf("show 의 view %+v 가 /act 의 뒤 표지 %+v 와 다르다", got, res.View)
	}
	if notes := f.choiceNotes(t, "d"); len(notes) != 1 || len(notes[0].Links) != 1 || notes[0].Links[0].TargetID != "d" {
		t.Fatalf("고르기 노트 · 링크 = %+v", notes)
	}
}

// TestHumanActRefusalsLeaveLedgerUnchanged 는 거절 코드마다 원장(업무 행 · 커밋된 이벤트)이 그대로인지 잰다.
func TestHumanActRefusalsLeaveLedgerUnchanged(t *testing.T) {
	f := newActFixture(t)
	addActItem(t, f, "back")
	if _, err := f.s.SetLabels(sharedCtx(), LabelInput{Project: "p", ItemID: "back", Add: []string{judge.StatusHumanDone}}); err != nil {
		t.Fatal(err)
	}
	addActItem(t, f, "shut")
	shutSeen := f.seen(t, "shut")
	rawExec(t, f.st, `UPDATE item SET state = 'done', closed_at = '2026-01-02T00:00:00.000000Z' WHERE project = 'p' AND id = 'shut'`)
	addActItem(t, f, "edited")
	editedSeen := f.seen(t, "edited")
	body := actBody + "\n덧붙임"
	if err := f.st.Tx(ctx(), func(x *store.Tx) error {
		_, err := x.AmendItem("p", "edited", store.AmendPatch{Body: &body, Reason: "고침"}, "")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	addActItem(t, f, "grabbed")
	grabbedSeen := f.seen(t, "grabbed")
	if _, err := f.st.ClaimItem(ctx(), "p", "grabbed", f.sess, time.Now()); err != nil {
		t.Fatal(err)
	}
	v := f.seen(t, "d")
	alice := asAccount("alice", auth.RoleMember)
	noTurn := actIn("d", board.ActChoose, v)
	noTurn.Choice, noTurn.ExpectedTurn = "A", nil
	noCol := actIn("d", board.ActMove, v)
	noCol.To, noCol.ExpectedColumn = board.ColumnRunning, nil
	moveTo := func(to string) HumanActInput { in := actIn("d", board.ActMove, v); in.To = to; return in }
	bad := actIn("d", "close", v)
	empty := actIn("d", board.ActNote, v)
	empty.Text = "  "
	ghost := choose("nope", "A", v)

	cases := []struct {
		name   string
		c      context.Context
		in     HumanActInput
		code   string // 400 · 409 의 코드, 403 은 human_act_forbidden, 404 는 not_found
		hasCur bool
	}{
		{"고르기에 세대가 없다", alice, noTurn, CodeExpectedMissing, false},
		{"옮기기에 열이 없다", alice, noCol, CodeExpectedMissing, false},
		{"모르는 동작", alice, bad, CodeBadAction, false},
		{"모르는 열", alice, moveTo("nowhere"), CodeBadColumn, false},
		{"빈 댓글", alice, empty, CodeEmptyNote, false},
		{"빈 보기", alice, choose("d", " ", v), CodeBadChoice, false},
		{"본문에 없는 보기", alice, choose("d", "C", v), CodeBadChoice, false},
		{"끝남으로 옮기기", alice, moveTo(board.ColumnDone), CodeDoneByCoordinator, false},
		{"닫힌 카드 고르기", alice, choose("shut", "A", shutSeen), CodeItemClosed, true},
		{"본문이 고쳐졌다", alice, choose("edited", "A", editedSeen), CodeRevMismatch, true},
		{"그사이 선점됐다", alice, choose("grabbed", "A", grabbedSeen), CodeColumnMismatch, true},
		{"사람 차례가 아니다", alice, choose("back", "A", f.seen(t, "back")), CodeNotHumanTurn, true},
		{"남의 카드 고르기", asAccount("bob", auth.RoleMember), choose("d", "A", v), "human_act_forbidden", false},
		{"부트스트랩 주체", auth.WithPrincipal(ctx(), auth.Principal{Kind: auth.KindBootstrap}), choose("d", "A", v),
			"human_act_forbidden", false},
		{"없는 카드", alice, ghost, "not_found", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			before := f.ledger(t)
			_, err := f.s.HumanAct(c.c, c.in)
			var (
				bad *HumanActBadRequestError
				con *HumanActConflictError
				fb  *HumanActForbiddenError
				nf  *store.NotFoundError
				got string
				cur bool
			)
			switch {
			case errors.As(err, &bad):
				got = bad.Code
			case errors.As(err, &con):
				got, cur = con.Code, con.Current != nil
			case errors.As(err, &fb):
				got = "human_act_forbidden"
			case errors.As(err, &nf):
				got = "not_found"
			}
			if got != c.code || cur != c.hasCur {
				t.Fatalf("거절 = %q(current %v), want %q(current %v): %v", got, cur, c.code, c.hasCur, err)
			}
			if after := f.ledger(t); after != before {
				t.Fatalf("거절인데 원장이 바뀌었다\n앞 %s\n뒤 %s", before, after)
			}
		})
	}
}

// TestHumanActSameSeenTwiceOnlyFirstWins 는 같은 표지로 두 번 고르면(두 번 누름 · 낡은 탭) 첫 요청만 서고 둘째는 already_chosen 이며
// current 에 이긴 보기가 실리는지 잰다. 옛 보드가 두 요청 길로 남긴 고르기 노트도 같은 세대다.
func TestHumanActSameSeenTwiceOnlyFirstWins(t *testing.T) {
	f := newActFixture(t)
	v := f.seen(t, "d")
	alice := asAccount("alice", auth.RoleMember)
	if _, err := f.s.HumanAct(alice, choose("d", "A", v)); err != nil {
		t.Fatal(err)
	}
	before := f.ledger(t)
	_, err := f.s.HumanAct(alice, choose("d", "B", v))
	if code, cur := conflictCode(err); code != CodeAlreadyChosen || cur == nil || cur.Chosen != "A" {
		t.Fatalf("둘째 = %q %+v: %v", code, cur, err)
	}
	if f.ledger(t) != before || len(f.choiceNotes(t, "d")) != 1 {
		t.Fatal("진 고르기가 원장에 남았다")
	}

	// 옛 보드(두 요청 길: /judgments 로 제목 · 본문을 쓴 노트(세션 없음), 그다음 /label)가 먼저 고른 카드: 새 화면의 낡은 표지는
	// already_chosen 이고 current 에 옛 길이 고른 보기가 실린다.
	addActItem(t, f, "legacy")
	lv := f.seen(t, "legacy")
	if _, err := f.st.AddJudgment(ctx(), model.Judgment{Project: "p", At: time.Now(), Kind: model.JudgmentDecision,
		Title: board.ChoiceTitle("B"), Body: board.ChoicePrefix + "B",
		Links: []model.JudgmentLink{{TargetKind: "item", TargetID: "legacy"}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.SetLabels(sharedCtx(), LabelInput{Project: "p", ItemID: "legacy", Add: []string{judge.StatusHumanDone}}); err != nil {
		t.Fatal(err)
	}
	if code, cur := conflictCode(func() error { _, err := f.s.HumanAct(alice, choose("legacy", "A", lv)); return err }()); code != CodeAlreadyChosen ||
		cur.Chosen != "B" {
		t.Fatalf("옛 고르기 뒤 = %q %+v", code, cur)
	}
}

// TestHumanActDoneThenReaskRefusesTheOldSeen 은 「했어 → 조정자가 다시 묻기」 뒤 꼬리표 · rev · 열이 처음과 같아도 그 앞에 본 표지로는
// 못 하는지(turn_changed) 잰다 - 세대가 그 차이를 가른다. 다시 읽은 표지로는 된다.
func TestHumanActDoneThenReaskRefusesTheOldSeen(t *testing.T) {
	f := newActFixture(t)
	v0 := f.seen(t, "d")
	alice := asAccount("alice", auth.RoleMember)
	done := actIn("d", board.ActDone, v0)
	if _, err := f.s.HumanAct(alice, done); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.SetLabels(sharedCtx(), LabelInput{Project: "p", ItemID: "d", Add: []string{judge.StatusHuman}}); err != nil {
		t.Fatal(err)
	}
	v1 := f.seen(t, "d")
	if v1.Rev != v0.Rev || v1.Column != v0.Column || v1.HumanState != v0.HumanState || v1.Turn == v0.Turn {
		t.Fatalf("다시 묻기 뒤 표지 %+v (앞 %+v) - 세대만 달라야 한다", v1, v0)
	}
	for _, in := range []HumanActInput{choose("d", "A", v0), actIn("d", board.ActDone, v0)} {
		before := f.ledger(t)
		_, err := f.s.HumanAct(alice, in)
		if code, cur := conflictCode(err); code != CodeTurnChanged || cur == nil || *cur != v1 {
			t.Fatalf("%s 낡은 표지 = %q %+v: %v", in.Action, code, cur, err)
		}
		if f.ledger(t) != before {
			t.Fatal("거절인데 원장이 바뀌었다")
		}
	}
	if _, err := f.s.HumanAct(alice, choose("d", "A", v1)); err != nil {
		t.Fatalf("다시 읽은 표지로는 고른다: %v", err)
	}
}

// TestHumanActClaimedHumanCardCanChoose 는 세션이 선점한 사람 차례 카드(열은 진행 중)도 그 표지로 고를 수 있는지 잰다.
func TestHumanActClaimedHumanCardCanChoose(t *testing.T) {
	f := newActFixture(t)
	if _, err := f.st.ClaimItem(ctx(), "p", "d", f.sess, time.Now()); err != nil {
		t.Fatal(err)
	}
	v := f.seen(t, "d")
	if v.Column != board.ColumnRunning || v.HumanState != board.HumanTodo {
		t.Fatalf("선점된 사람 차례 표지 = %+v", v)
	}
	res, err := f.s.HumanAct(asAccount("alice", auth.RoleMember), choose("d", "B", v))
	if err != nil || res.View.Chosen != "B" || res.View.Column != board.ColumnRunning {
		t.Fatalf("선점된 카드 고르기 = %+v %v", res.View, err)
	}
}

// TestHumanActMove 는 옮기기의 꼬리표 · 노트와, 이미 그 열이면 아무것도 안 쓰는지(옛 철자도) 잰다.
func TestHumanActMove(t *testing.T) {
	f := newActFixture(t)
	alice := asAccount("alice", auth.RoleMember)
	before := f.ledger(t)
	stay := actIn("d", board.ActMove, f.seen(t, "d"))
	stay.To = board.ColumnHuman
	res, err := f.s.HumanAct(alice, stay)
	if err != nil || !res.Unchanged || res.Judgment != nil {
		t.Fatalf("같은 열 = %+v %v", res, err)
	}
	if f.ledger(t) != before {
		t.Fatal("같은 열로 옮겼는데 원장이 바뀌었다")
	}
	rawExec(t, f.st, `UPDATE item SET labels = '["status:owner"]' WHERE project = 'p' AND id = 'd'`) // 옛 철자
	before = f.ledger(t)
	stay = actIn("d", board.ActMove, f.seen(t, "d"))
	stay.To = board.ColumnHuman
	if res, err := f.s.HumanAct(alice, stay); err != nil || !res.Unchanged || f.ledger(t) != before {
		t.Fatalf("옛 철자의 같은 열 = %+v %v", res, err)
	}
	run := actIn("d", board.ActMove, f.seen(t, "d"))
	run.To = board.ColumnRunning
	res, err = f.s.HumanAct(alice, run)
	if err != nil || res.Unchanged || res.View.Column != board.ColumnRunning || res.Judgment == nil ||
		board.HumanNoteAct(*res.Judgment) != board.ActMove || res.View.Turn != res.Judgment.ID {
		t.Fatalf("진행 중으로 = %+v %v", res, err)
	}
	if !slices.Equal(f.item(t, "d").Labels, []string{judge.StatusRunning}) {
		t.Fatalf("꼬리표 = %v", f.item(t, "d").Labels)
	}
}

// TestHumanActCommentsNeverChoose 는 댓글이 누구의 것이든(담당자 아닌 회원 · 고르기 본문 흉내) 고른 보기 · 세대 · 꼬리표를 안 바꾸고,
// 닫힌 카드에도 남는지 잰다.
func TestHumanActCommentsNeverChoose(t *testing.T) {
	f := newActFixture(t)
	v := f.seen(t, "d")
	note := actIn("d", board.ActNote, v)
	note.ExpectedRev, note.ExpectedColumn, note.ExpectedTurn = nil, nil, nil
	note.Text = board.ChoicePrefix + "B"
	res, err := f.s.HumanAct(asAccount("bob", auth.RoleMember), note)
	if err != nil || res.Judgment == nil || board.HumanNoteAct(*res.Judgment) != board.ActNote {
		t.Fatalf("남의 댓글 = %+v %v", res, err)
	}
	after := f.seen(t, "d")
	if after.Rev != v.Rev || after.Column != v.Column || after.Turn != v.Turn || after.Chosen != v.Chosen || after.HumanState != v.HumanState {
		t.Fatalf("댓글이 표지를 바꿨다: %+v -> %+v", v, after)
	}
	if _, err := f.s.HumanAct(asAccount("alice", auth.RoleMember), choose("d", "A", v)); err != nil {
		t.Fatalf("댓글 뒤에도 본 표지 그대로 고른다: %v", err)
	}
	rawExec(t, f.st, `UPDATE item SET state = 'done', closed_at = '2026-01-02T00:00:00.000000Z' WHERE project = 'p' AND id = 'd'`)
	note.Text = "닫힌 뒤 한마디"
	if _, err := f.s.HumanAct(asAccount("bob", auth.RoleMember), note); err != nil {
		t.Fatalf("닫힌 카드 댓글 = %v", err)
	}
}

// TestHumanActPrincipals 는 주체 갈래마다 상태 동작이 서는지 잰다(순수 표는 TestCanHumanAct).
func TestHumanActPrincipals(t *testing.T) {
	cases := []struct {
		name string
		c    context.Context
		ok   bool
	}{
		{"담당자 화면", asAccount("alice", auth.RoleMember), true},
		{"담당자 기기", aliceDevice(), true},
		{"관리자 · 소유자", asAccount("owner", auth.RoleAdmin), true},
		{"공용 토큰", sharedCtx(), true},
		{"남", asAccount("bob", auth.RoleMember), false},
	}
	for i, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newHumanFixture(t, true)
			id := fmt.Sprintf("c%d", i)
			addActItem(t, f, id)
			_, err := f.s.HumanAct(c.c, actIn(id, board.ActDone, f.seen(t, id)))
			var fb *HumanActForbiddenError
			if c.ok != (err == nil) || (!c.ok && !errors.As(err, &fb)) {
				t.Fatalf("ok=%v 기대, err=%v", c.ok, err)
			}
		})
	}
}

// TestHumanActRollsBackWhenNoteFails 는 꼬리표를 쓴 뒤 노트가 실패하면 꼬리표까지 되돌아가는지(한 Tx) 잰다.
func TestHumanActRollsBackWhenNoteFails(t *testing.T) {
	f := newActFixture(t)
	v := f.seen(t, "d")
	before := f.ledger(t)
	reached := false
	f.s.humanActGap = func() error { reached = true; return errors.New("노트 앞에서 끊김") }
	_, err := f.s.HumanAct(asAccount("alice", auth.RoleMember), choose("d", "A", v))
	f.s.humanActGap = nil
	if err == nil || !reached {
		t.Fatalf("끊긴 동작이 성공했다(끼움 자리 %v): %v", reached, err)
	}
	if after := f.ledger(t); after != before {
		t.Fatalf("롤백 뒤 원장이 다르다\n앞 %s\n뒤 %s", before, after)
	}
	if got := f.seen(t, "d"); got != v {
		t.Fatalf("롤백 뒤 표지 %+v, 앞 %+v", got, v)
	}
}

// raceResult 는 경합 한 쪽의 결과다.
type raceResult struct {
	who, choice string
	res         HumanActResult
	err         error
}

// judgeRace 는 같은 표지로 고른 둘의 결과가 성공 하나 · already_chosen 하나 · 이긴 보기 · 고르기 노트와 링크 하나인지 잰다.
func judgeRace(t *testing.T, f humanFixture, id string, rs []raceResult) raceResult {
	t.Helper()
	var win, lose []raceResult
	for _, r := range rs {
		if r.err == nil {
			win = append(win, r)
		} else {
			lose = append(lose, r)
		}
	}
	if len(win) != 1 || len(lose) != 1 {
		t.Fatalf("성공 %d · 실패 %d (%+v)", len(win), len(lose), rs)
	}
	w, l := win[0], lose[0]
	if code, cur := conflictCode(l.err); code != CodeAlreadyChosen || cur == nil || cur.Chosen != w.choice || cur.Turn != w.res.Judgment.ID {
		t.Fatalf("진 쪽(%s) = %q %+v: %v", l.who, code, cur, l.err)
	}
	notes := f.choiceNotes(t, id)
	if len(notes) != 1 || notes[0].ID != w.res.Judgment.ID || notes[0].Body != board.ChoicePrefix+w.choice || len(notes[0].Links) != 1 {
		t.Fatalf("고르기 노트 = %+v, 이긴 쪽 %s(%s)", notes, w.who, w.choice)
	}
	if got := f.seen(t, id); got.Chosen != w.choice || got.Turn != w.res.Judgment.ID {
		t.Fatalf("뒤 표지 = %+v", got)
	}
	return w
}

// TestHumanActRaceTwentyTimes 는 인가된 두 계정(관리자 · 담당자)이 같은 표지로 동시에 다른 보기를 고르는 것을 20번 잰다.
func TestHumanActRaceTwentyTimes(t *testing.T) {
	f := newHumanFixture(t, true)
	wins := map[string]int{}
	for i := 0; i < 20; i++ {
		id := fmt.Sprintf("r%02d", i)
		addActItem(t, f, id)
		v := f.seen(t, id)
		rs := make([]raceResult, 2)
		start := make(chan struct{})
		var wg sync.WaitGroup
		for k, who := range []struct{ acct, role, choice string }{{"owner", auth.RoleAdmin, "A"}, {"alice", auth.RoleMember, "B"}} {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				res, err := f.s.HumanAct(asAccount(who.acct, who.role), choose(id, who.choice, v))
				rs[k] = raceResult{who.acct, who.choice, res, err}
			}()
		}
		close(start)
		wg.Wait()
		wins[judgeRace(t, f, id, rs).who]++
	}
	t.Logf("이긴 쪽 %v", wins)
}

// TestHumanActOrderedRace 는 먼저 온 쪽이 꼬리표를 쓴 뒤 노트 앞에서 멈춘 사이에 뒤 요청을 보내, 뒤 요청이 잠금에서 기다렸다가 먼저 커밋된
// 것을 보고 진다는 것을 순서를 고정해 잰다(두 계정 순서 모두, 그리고 했어 대 고르기).
func TestHumanActOrderedRace(t *testing.T) {
	type side struct{ acct, role, action, choice string }
	cases := []struct {
		name          string
		first, second side
		code          string
	}{
		{"관리자 먼저", side{"owner", auth.RoleAdmin, board.ActChoose, "A"}, side{"alice", auth.RoleMember, board.ActChoose, "B"}, CodeAlreadyChosen},
		{"담당자 먼저", side{"alice", auth.RoleMember, board.ActChoose, "B"}, side{"owner", auth.RoleAdmin, board.ActChoose, "A"}, CodeAlreadyChosen},
		{"했어 먼저", side{"alice", auth.RoleMember, board.ActDone, ""}, side{"owner", auth.RoleAdmin, board.ActChoose, "A"}, CodeTurnChanged},
	}
	for i, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newHumanFixture(t, true)
			id := fmt.Sprintf("o%d", i)
			addActItem(t, f, id)
			v := f.seen(t, id)
			in := func(s side) HumanActInput { x := actIn(id, s.action, v); x.Choice = s.choice; return x }
			entered, release := make(chan struct{}), make(chan struct{})
			var once atomic.Bool
			f.s.humanActGap = func() error {
				if once.CompareAndSwap(false, true) {
					close(entered)
					<-release
				}
				return nil
			}
			defer func() { f.s.humanActGap = nil }()
			rs := make([]raceResult, 2)
			var wg sync.WaitGroup
			wg.Add(2)
			go func() {
				defer wg.Done()
				res, err := f.s.HumanAct(asAccount(c.first.acct, c.first.role), in(c.first))
				rs[0] = raceResult{c.first.acct, c.first.choice, res, err}
			}()
			<-entered // 먼저 온 쪽이 잠금을 쥐고 꼬리표를 썼다
			secondDone := make(chan struct{})
			go func() {
				defer wg.Done()
				defer close(secondDone)
				res, err := f.s.HumanAct(asAccount(c.second.acct, c.second.role), in(c.second))
				rs[1] = raceResult{c.second.acct, c.second.choice, res, err}
			}()
			select {
			case <-secondDone:
				t.Fatalf("뒤 요청이 앞 Tx 를 안 기다리고 끝났다: %v", rs[1].err)
			case <-time.After(300 * time.Millisecond):
			}
			close(release)
			wg.Wait()
			if rs[0].err != nil {
				t.Fatalf("먼저 온 쪽 = %v", rs[0].err)
			}
			if code, cur := conflictCode(rs[1].err); code != c.code || cur == nil || cur.Turn != rs[0].res.Judgment.ID {
				t.Fatalf("뒤 요청 = %q %+v: %v", code, cur, rs[1].err)
			}
			if c.first.action == board.ActChoose {
				judgeRace(t, f, id, rs)
			} else if len(f.choiceNotes(t, id)) != 0 {
				t.Fatal("진 고르기가 노트를 남겼다")
			}
		})
	}
}

// TestShowAndBoardCarryTheSnapshotMarks 는 상세의 view 와 목록의 open_marks 가 같은 함수(board.ViewOf · MarkOf)의 값인지 잰다.
func TestShowAndBoardCarryTheSnapshotMarks(t *testing.T) {
	f := newActFixture(t)
	body := actBody + "\n고침"
	if err := f.st.Tx(ctx(), func(x *store.Tx) error {
		_, err := x.AmendItem("p", "d", store.AmendPatch{Body: &body, Reason: "고침"}, "")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	v := f.seen(t, "d")
	if v.Rev != 1 || v.Column != board.ColumnHuman {
		t.Fatalf("view = %+v", v)
	}
	bv, err := f.s.Board(ctx(), "p", BoardOptions{IncludeQueue: true})
	if err != nil {
		t.Fatal(err)
	}
	if got := bv.OpenMarks["d"]; got != v.Mark {
		t.Fatalf("open_marks[d] = %+v, view 의 표지 %+v", got, v.Mark)
	}
	if got := bv.OpenMarks["x"]; got != (board.Mark{Rev: 0, Column: board.ColumnWaiting}) {
		t.Fatalf("open_marks[x] = %+v", got)
	}
}
