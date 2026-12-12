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
	rev, col, turn, hs := v.Rev, v.Column, v.Turn, v.HumanState
	return HumanActInput{Project: "p", ItemID: id, Action: action, ExpectedRev: &rev, ExpectedColumn: &col, ExpectedTurn: &turn,
		ExpectedHumanState: &hs}
}

func choose(id, choice string, v board.View) HumanActInput {
	in := actIn(id, board.ActChoose, v)
	in.Choice = choice
	return in
}

// ledger 는 원장의 업무 행 · 커밋된 이벤트를 한 줄로 찍는다. 거절 앞뒤가 같아야 한다(멱등 행은 api 시험이 잰다).
func (f humanFixture) ledger(t *testing.T) string {
	t.Helper()
	return f.ledgerWith(t, `SELECT COUNT(*) FROM event WHERE payload NOT LIKE '%rolled_back%'`)
}

// noteLedger 는 ledger 에서 실패 계측(*.fail - Note 의 logFail 이 거절마다 남기는 이벤트)을 뺀 것이다. 옛 길(Note)의 거절을 잰다.
func (f humanFixture) noteLedger(t *testing.T) string {
	t.Helper()
	return f.ledgerWith(t, `SELECT COUNT(*) FROM event WHERE payload NOT LIKE '%rolled_back%' AND kind NOT LIKE '%.fail'`)
}

// answerLedger 는 ledger 에서 엇갈림 기록(item.answer_conflict)을 뺀 것이다 - 이미 고른 차례의 다른 고르기는 그 기록 하나만 더한다.
func (f humanFixture) answerLedger(t *testing.T) string {
	t.Helper()
	return f.ledgerWith(t, `SELECT COUNT(*) FROM event WHERE payload NOT LIKE '%rolled_back%' AND kind <> 'item.answer_conflict'`)
}

// conflicts 는 카드 id 의 엇갈림 기록 수다.
func (f humanFixture) conflicts(t *testing.T, id string) int {
	t.Helper()
	return countRows(t, f.st, `SELECT count(*) FROM event WHERE kind = 'item.answer_conflict' AND (payload::json ->> 'item') = '`+id+`'`)
}

// wantKept 는 이미 고른 차례의 다른 고르기가 409 가 아니라 200 conflict 로 먼저 값 winner 를 지켰는지 잰다(노트 없음 · 고른 보기 그대로).
func wantKept(t *testing.T, res HumanActResult, err error, winner string) {
	t.Helper()
	if err != nil || res.Outcome != OutcomeConflict || res.View.Chosen != winner || res.Judgment != nil || !res.View.Acted {
		t.Fatalf("이미 고른 차례의 다른 고르기 = %q 고른 %q 노트 %v: %v, want conflict · %s", res.Outcome, res.View.Chosen, res.Judgment, err, winner)
	}
}

func (f humanFixture) ledgerWith(t *testing.T, events string) string {
	t.Helper()
	var b strings.Builder
	for _, q := range []string{
		`SELECT COUNT(*) FROM judgment`, `SELECT COUNT(*) FROM judgment_link`, `SELECT COUNT(*) FROM item_revision`,
		`SELECT COUNT(*) FROM claim`, `SELECT COUNT(*) FROM item`, events,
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
	if v.Column != board.ColumnHuman || v.HumanState != board.HumanTodo || v.Turn == 0 || v.Acted || v.Chosen != "" {
		t.Fatalf("처음 표지 = %+v", v)
	}
	res, err := actResult(f.s.HumanAct(asAccount("alice", auth.RoleMember), choose("d", "A", v)))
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
	if res.View.Chosen != "A" || res.View.Turn != v.Turn || !res.View.Acted || res.View.HumanState != board.HumanBack || res.Assignee != "alice" {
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
	addActItem(t, f, "flipped")
	flippedSeen := f.seen(t, "flipped") // 사람 차례(todo)를 본 뒤 꼬리표만 human-done 으로 - 세대 · 열 · 개정은 그대로
	if _, err := f.s.SetLabels(sharedCtx(), LabelInput{Project: "p", ItemID: "flipped", Add: []string{judge.StatusHumanDone}}); err != nil {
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
	noState := actIn("d", board.ActDone, v)
	noState.ExpectedHumanState = nil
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
		{"했어에 사람 상태가 없다", alice, noState, CodeExpectedMissing, false},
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
		{"사람 상태가 바뀌었다", alice, choose("flipped", "A", flippedSeen), CodeHumanStateChanged, true},
		{"남의 카드 고르기", asAccount("bob", auth.RoleMember), choose("d", "A", v), "human_act_forbidden", false},
		{"부트스트랩 주체", auth.WithPrincipal(ctx(), auth.Principal{Kind: auth.KindBootstrap}), choose("d", "A", v),
			"human_act_forbidden", false},
		{"없는 카드", alice, ghost, "not_found", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			before := f.ledger(t)
			_, err := actResult(f.s.HumanAct(c.c, c.in))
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

// TestHumanActSameSeenTwiceOnlyFirstWins 는 같은 표지로 두 번 고르면(두 번 누름 · 낡은 탭) 첫 요청만 서고 둘째는 200 conflict(먼저 값 유지 +
// 엇갈림 기록 하나)이며 응답 표지에 이긴 보기가 실리는지 잰다. 같은 보기면 same(쓰기 0)이다. 옛 보드가 두 요청 길(/judgments → /label)로 남긴
// 고르기도 같은 세대를 닫는다.
func TestHumanActSameSeenTwiceOnlyFirstWins(t *testing.T) {
	f := newActFixture(t)
	v := f.seen(t, "d")
	alice := asAccount("alice", auth.RoleMember)
	if _, err := actResult(f.s.HumanAct(alice, choose("d", "A", v))); err != nil {
		t.Fatal(err)
	}
	before := f.ledger(t)
	res, err := actResult(f.s.HumanAct(alice, choose("d", "A", v)))
	if err != nil || res.Outcome != OutcomeSame || !res.Unchanged || f.ledger(t) != before {
		t.Fatalf("같은 보기 둘째 = %q %v (원장 바뀜 %v)", res.Outcome, err, f.ledger(t) != before)
	}
	kept := f.answerLedger(t)
	res, err = actResult(f.s.HumanAct(alice, choose("d", "B", v)))
	wantKept(t, res, err, "A")
	if f.answerLedger(t) != kept || len(f.choiceNotes(t, "d")) != 1 || f.conflicts(t, "d") != 1 {
		t.Fatal("진 고르기가 엇갈림 기록 밖의 원장을 바꿨다")
	}

	// 옛 보드(두 요청 길: /judgments 로 제목 · 본문을 쓴 노트(세션 없음), 그다음 /label)가 먼저 고른 카드: 새 화면의 낡은 표지는
	// 엇갈림(conflict)이고 응답 표지에 옛 길이 고른 보기가 실린다.
	addActItem(t, f, "legacy")
	lv := f.seen(t, "legacy")
	oldBoardChoose(t, f, sharedCtx(), "legacy", "B")
	if _, err := f.s.SetLabels(sharedCtx(), LabelInput{Project: "p", ItemID: "legacy", Add: []string{judge.StatusHumanDone}}); err != nil {
		t.Fatal(err)
	}
	res, err = actResult(f.s.HumanAct(alice, choose("legacy", "A", lv)))
	wantKept(t, res, err, "B")
}

// TestHumanActDoneThenReaskRefusesTheOldSeen 은 「했어 → 조정자가 다시 묻기」 뒤 꼬리표 · rev · 열이 처음과 같아도 그 앞에 본 표지로는
// 못 하는지(turn_changed) 잰다 - 세대가 그 차이를 가른다. 다시 읽은 표지로는 된다.
func TestHumanActDoneThenReaskRefusesTheOldSeen(t *testing.T) {
	f := newActFixture(t)
	v0 := f.seen(t, "d")
	alice := asAccount("alice", auth.RoleMember)
	done := actIn("d", board.ActDone, v0)
	if _, err := actResult(f.s.HumanAct(alice, done)); err != nil {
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
		_, err := actResult(f.s.HumanAct(alice, in))
		if code, cur := conflictCode(err); code != CodeTurnChanged || cur == nil || *cur != v1 {
			t.Fatalf("%s 낡은 표지 = %q %+v: %v", in.Action, code, cur, err)
		}
		if f.ledger(t) != before {
			t.Fatal("거절인데 원장이 바뀌었다")
		}
	}
	if _, err := actResult(f.s.HumanAct(alice, choose("d", "A", v1))); err != nil {
		t.Fatalf("다시 읽은 표지로는 고른다: %v", err)
	}
}

// oldBoardChoose 는 옛 보드의 고르기 첫 요청(POST /judgments - 세션 없는 고르기 꼴 노트)이다. 둘째 요청(/label)은 부른 쪽이 따로 한다.
func oldBoardChoose(t *testing.T, f humanFixture, c context.Context, id, choice string) {
	t.Helper()
	if _, err := f.s.Note(c, oldChoiceNote(id, choice)); err != nil {
		t.Fatal(err)
	}
}

func oldChoiceNote(id, choice string) NoteInput {
	return NoteInput{Project: "p", ItemID: id, Kind: model.JudgmentDecision, Title: board.ChoiceTitle(choice),
		Body: board.ChoicePrefix + choice}
}

// TestHumanActTurnIsTheEntryNotTheLastNote 는 세대가 「사람 차례에 들어간 기록」이라 세 반쪽 길이 모두 갈리는지 잰다.
//
//	(a) 옛 보드가 고르기 노트만 쓰고 꼬리표(/label)에서 실패: 꼬리표는 아직 사람 차례지만 이 세대의 고르기가 남았다 - 본 표지가 그
//	    앞이든 뒤든 새 길의 둘째 고르기는 already_chosen 이다(current 에 옛 길의 보기).
//	(b) 했어 꼬리표만 쓰이고(노트 없음) 조정자가 fd label 로 다시 묻기: 그 앞에 본 표지는 turn_changed, 다시 읽으면 고른다.
//	(c) 노트 없이 꼬리표로 차례를 끝내고(진행 중으로) 다시 묻기: (b) 와 같다.
func TestHumanActTurnIsTheEntryNotTheLastNote(t *testing.T) {
	alice := asAccount("alice", auth.RoleMember)
	t.Run("(a) 노트만 남은 옛 고르기", func(t *testing.T) {
		f := newActFixture(t)
		v0 := f.seen(t, "d")
		oldBoardChoose(t, f, sharedCtx(), "d", "B") // /label 은 실패했다 - 꼬리표는 status:human 그대로
		v1 := f.seen(t, "d")
		if v1.HumanState != board.HumanTodo || v1.Turn != v0.Turn || !v1.Acted || v1.Chosen != "B" {
			t.Fatalf("반쪽 고르기 뒤 표지 = %+v (앞 %+v)", v1, v0)
		}
		for _, v := range []board.View{v0, v1} {
			before := f.answerLedger(t)
			res, err := actResult(f.s.HumanAct(alice, choose("d", "A", v)))
			wantKept(t, res, err, "B")
			if f.answerLedger(t) != before {
				t.Fatal("엇갈림인데 엇갈림 기록 밖의 원장이 바뀌었다")
			}
		}
		if _, err := actResult(f.s.HumanAct(alice, actIn("d", board.ActDone, v1))); conflictCodeOnly(err) != CodeAlreadyChosen {
			t.Fatalf("반쪽 고르기 뒤 했어 = %v", err)
		}
		// 조정자가 다시 묻기(꼬리표를 human-done 으로 맞춘 뒤 다시 human)면 새 세대라 고른다.
		reask(t, f, "d")
		if _, err := actResult(f.s.HumanAct(alice, choose("d", "A", f.seen(t, "d")))); err != nil {
			t.Fatalf("다시 묻기 뒤 고르기 = %v", err)
		}
	})
	t.Run("(b) 했어 꼬리표만 쓰이고 다시 묻기", func(t *testing.T) {
		f := newActFixture(t)
		v0 := f.seen(t, "d")
		if _, err := f.s.SetLabels(sharedCtx(), LabelInput{Project: "p", ItemID: "d", Add: []string{judge.StatusHumanDone}}); err != nil {
			t.Fatal(err)
		}
		if _, err := f.s.SetLabels(sharedCtx(), LabelInput{Project: "p", ItemID: "d", Add: []string{judge.StatusHuman}}); err != nil {
			t.Fatal(err)
		}
		staleThenFresh(t, f, v0)
	})
	t.Run("(c) 노트 없이 진행 중으로 끝내고 다시 묻기", func(t *testing.T) {
		f := newActFixture(t)
		v0 := f.seen(t, "d")
		if _, err := f.s.SetLabels(sharedCtx(), LabelInput{Project: "p", ItemID: "d", Add: []string{judge.StatusRunning},
			Rm: []string{judge.StatusHuman}}); err != nil {
			t.Fatal(err)
		}
		if _, err := f.s.SetLabels(sharedCtx(), LabelInput{Project: "p", ItemID: "d", Add: []string{"status:owner"},
			Rm: []string{judge.StatusRunning}}); err != nil { // 옛 철자로 다시 묻기도 들어감이다
			t.Fatal(err)
		}
		staleThenFresh(t, f, v0)
	})
}

// staleThenFresh 는 다시 묻기 뒤 그 앞의 표지 v0 는 turn_changed(원장 변화 0)이고 다시 읽은 표지로는 고른다는 것이다.
func staleThenFresh(t *testing.T, f humanFixture, v0 board.View) {
	t.Helper()
	alice := asAccount("alice", auth.RoleMember)
	v1 := f.seen(t, "d")
	if v1.Rev != v0.Rev || v1.Column != v0.Column || v1.HumanState != v0.HumanState || v1.Turn <= v0.Turn || v1.Acted {
		t.Fatalf("다시 묻기 뒤 표지 %+v (앞 %+v) - 세대만 커져야 한다", v1, v0)
	}
	before := f.ledger(t)
	if _, err := actResult(f.s.HumanAct(alice, choose("d", "A", v0))); conflictCodeOnly(err) != CodeTurnChanged {
		t.Fatalf("낡은 표지 = %v", err)
	}
	if f.ledger(t) != before {
		t.Fatal("거절인데 원장이 바뀌었다")
	}
	if _, err := actResult(f.s.HumanAct(alice, choose("d", "A", v1))); err != nil {
		t.Fatalf("다시 읽은 표지로는 고른다: %v", err)
	}
}

// reask 는 조정자의 다시 묻기다(fd label: human-done 으로 맞춘 뒤 human).
func reask(t *testing.T, f humanFixture, id string) {
	t.Helper()
	for _, l := range []string{judge.StatusHumanDone, judge.StatusHuman} {
		if _, err := f.s.SetLabels(sharedCtx(), LabelInput{Project: "p", ItemID: id, Add: []string{l}}); err != nil {
			t.Fatal(err)
		}
	}
}

func conflictCodeOnly(err error) string {
	code, _ := conflictCode(err)
	return code
}

// TestHumanActMovedCardKeepsItsTurnClosed 는 프로젝트를 옮긴 사람 차례 카드가 새 세대로 잇되(옮기기 전에 본 표지는 turn_changed) 옛
// 차례에 남은 고르기는 그대로 닫혀 있는지(다른 보기는 conflict - 먼저 값 A 유지) 잰다.
func TestHumanActMovedCardKeepsItsTurnClosed(t *testing.T) {
	f := newActFixture(t)
	if err := f.st.UpsertProject(ctx(), model.Project{ID: "q", Path: "/q", DefaultBranch: "main"}); err != nil {
		t.Fatal(err)
	}
	addActItem(t, f, "open")
	oldBoardChoose(t, f, sharedCtx(), "d", "A") // d 는 고르기 노트만 남은 반쪽(꼬리표는 사람 차례 그대로), open 은 아직 아무도 안 골랐다
	seenQ := func(id string) board.View {
		r, err := f.s.ShowItem(ctx(), ShowInput{Project: "q", ItemID: id})
		if err != nil || r.View == nil {
			t.Fatalf("q/%s show = %v", id, err)
		}
		return *r.View
	}
	alice := asAccount("alice", auth.RoleMember)
	for _, c := range []struct {
		id    string
		acted bool
		code  string
	}{{"d", true, OutcomeConflict}, {"open", false, OutcomeChosen}} {
		v0 := f.seen(t, c.id)
		if _, err := f.st.MoveItem(ctx(), store.MoveWrite{Project: "p", ItemID: c.id, To: "q"}); err != nil {
			t.Fatal(err)
		}
		v1 := seenQ(c.id)
		if v1.Turn <= v0.Turn || v1.Acted != c.acted {
			t.Fatalf("%s 옮긴 뒤 표지 %+v (앞 %+v)", c.id, v1, v0)
		}
		stale := choose(c.id, "A", v0)
		stale.Project = "q"
		if _, err := actResult(f.s.HumanAct(alice, stale)); conflictCodeOnly(err) != CodeTurnChanged {
			t.Fatalf("%s 옮기기 전 표지 = %v", c.id, err)
		}
		fresh := choose(c.id, "B", v1)
		fresh.Project = "q"
		if res, err := actResult(f.s.HumanAct(alice, fresh)); err != nil || res.Outcome != c.code {
			t.Fatalf("%s 옮긴 뒤 표지 = %q %v, want %q", c.id, res.Outcome, err, c.code)
		}
	}
	// 옮겨 간 뒤 옛 프로젝트에 같은 id 로 새로 등록한 사람 차례 카드는 새 세대다(등록이 진입을 남긴다) - 옛 카드의 고르기 기록에 막히지 않는다.
	if err := f.st.AddItem(ctx(), model.Item{Project: "p", ID: "d", Title: "d", Body: actBody, Labels: []string{judge.StatusHuman},
		Assignee: "alice", CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if v := f.seen(t, "d"); v.Acted || v.Turn == 0 {
		t.Fatalf("같은 id 로 새로 등록한 카드의 표지 = %+v", v)
	}
	if _, err := actResult(f.s.HumanAct(alice, choose("d", "A", f.seen(t, "d")))); err != nil {
		t.Fatalf("새로 등록한 카드 고르기 = %v", err)
	}
}

// TestOldPathTurnNoteIsAuthorized 는 옛 길(Note - /judgments)로 남기는 사람 차례 꼴 노트(고르기 · 했어)가 새 길과 같은 인가를 거치는지
// 잰다: 계정 주체(화면 · 기기)는 관리자 · 소유자 · 그 카드의 지금 담당자만, 전환 단계 주체는 옛 동작 그대로. 거절은 원장 변화 0 이다.
// 댓글 꼴 · 세션 노트 · 사람 동작 꼴이 아닌 노트는 이 판정을 안 탄다.
func TestOldPathTurnNoteIsAuthorized(t *testing.T) {
	doneNote := func(id string) NoteInput {
		return NoteInput{Project: "p", ItemID: id, Kind: model.JudgmentDecision, Title: board.NoteTitle(board.DoneText), Body: board.DoneText}
	}
	other := func(id, title, body string) NoteInput {
		return NoteInput{Project: "p", ItemID: id, Kind: model.JudgmentDecision, Title: title, Body: body}
	}
	bobDevice := auth.WithPrincipal(context.Background(), auth.Principal{Kind: auth.KindDevice, AccountID: "bob",
		Role: auth.RoleMember, MachineID: "m-bob", DeviceToken: "th-b"})
	cases := []struct {
		name string
		c    context.Context
		in   NoteInput
		ok   bool
	}{
		{"회원이 남의 카드에 옛 꼴 고르기", asAccount("bob", auth.RoleMember), oldChoiceNote("d", "A"), false},
		{"회원 기기가 남의 카드에 옛 꼴 했어", bobDevice, doneNote("d"), false},
		{"담당자의 옛 꼴 고르기", asAccount("alice", auth.RoleMember), oldChoiceNote("d", "A"), true},
		{"담당자 기기의 옛 꼴 했어", aliceDevice(), doneNote("d"), true},
		{"관리자 · 소유자의 옛 꼴 고르기", asAccount("owner", auth.RoleAdmin), oldChoiceNote("d", "B"), true},
		{"공용 토큰(옛 보드)의 옛 꼴 고르기", sharedCtx(), oldChoiceNote("d", "A"), true},
		{"무인증(옛 보드)의 옛 꼴 했어", auth.WithPrincipal(ctx(), auth.Principal{Kind: auth.KindAnonymous}), doneNote("d"), true},
		{"회원이 남의 카드에 댓글 꼴", asAccount("bob", auth.RoleMember),
			other("d", board.NoteTitle(board.CommentTitle), board.ChoicePrefix+"A"), true},
		{"회원이 남의 카드에 손으로 쓴 노트", asAccount("bob", auth.RoleMember), other("d", "메모", board.ChoicePrefix+"A"), true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newActFixture(t)
			if err := f.st.UpsertMachine(ctx(), model.Machine{ID: "m-bob", Hostname: "h-bob"}); err != nil {
				t.Fatal(err)
			}
			rawExec(t, f.st, `UPDATE machine SET account_id = 'bob', token_hash = 'th-b' WHERE id = 'm-bob'`)
			before := f.noteLedger(t)
			_, err := f.s.Note(c.c, c.in)
			var fb *HumanActForbiddenError
			switch {
			case c.ok && err != nil:
				t.Fatalf("서야 한다: %v", err)
			case !c.ok && !errors.As(err, &fb):
				t.Fatalf("403 human_act_forbidden 이어야 한다: %v", err)
			case !c.ok && f.noteLedger(t) != before:
				t.Fatal("거절인데 원장(실패 계측 말고)이 바뀌었다")
			}
			// 선 사람 차례 꼴 노트는 이 세대를 닫는다(옛 길도 같은 기록) - 아닌 노트는 안 닫는다.
			if got, want := f.seen(t, "d").Acted, c.ok && board.TurnAct(model.Judgment{Title: c.in.Title, Body: c.in.Body}) != ""; got != want {
				t.Fatalf("acted = %v, want %v", got, want)
			}
		})
	}
	// 세션 노트는 사람 노트가 아니다 - 같은 제목이어도 인가 · 차례 기록을 안 탄다(세션 쓰기의 인가는 actOnSession 이 따로 잰다).
	f := newActFixture(t)
	in := oldChoiceNote("d", "A")
	in.SessionID = f.sess
	if _, err := f.s.Note(sharedCtx(), in); err != nil {
		t.Fatalf("세션 노트 = %v", err)
	}
	if f.seen(t, "d").Acted {
		t.Fatal("세션 노트가 차례를 닫았다")
	}
}

// TestOldPathTurnNoteAuthorizesAfterTheLock 는 옛 길 노트의 인가 시각이 쓰기 잠금을 얻은 뒤의 시각인지 잰다: 화면 세션이 잠금을
// 기다리는 사이에 끝나면 옛 꼴 고르기는 서지 않는다(새 길 /act 와 같다). 노트 작성 시각(잠금 밖)으로 인가하면 끝난 세션이 고른다.
func TestOldPathTurnNoteAuthorizesAfterTheLock(t *testing.T) {
	f := newActFixture(t)
	t0 := time.Date(2026, 11, 30, 9, 0, 0, 0, time.UTC)
	var clock atomic.Int64
	clock.Store(t0.UnixNano())
	f.s.now = func() time.Time { return time.Unix(0, clock.Load()).UTC() }
	rawExec(t, f.st, `INSERT INTO web_session(id_hash, account_id, created_at, expires_at, last_seen_at)
		VALUES ('ws-a', 'alice', '2026-11-30T08:00:00.000000Z', '2026-11-30T09:01:00.000000Z', '2026-11-30T08:00:00.000000Z')`)
	alice := auth.WithPrincipal(context.Background(), auth.Principal{Kind: auth.KindWeb, AccountID: "alice", Role: auth.RoleMember,
		WebSession: "ws-a"})
	before := f.noteLedger(t)

	held, release := make(chan struct{}), make(chan struct{})
	holder := make(chan error, 1)
	go func() {
		holder <- f.st.Tx(context.Background(), func(*store.Tx) error { close(held); <-release; return nil })
	}()
	<-held
	done := make(chan error, 1)
	go func() {
		_, err := f.s.Note(alice, oldChoiceNote("d", "A"))
		done <- err
	}()
	// 노트가 잠금을 기다리기 시작하면(쓰기 잠금 대기 하나) 세션이 끝난 뒤로 시계를 옮기고 잠금을 놓는다.
	for deadline := time.Now().Add(3 * time.Second); ; {
		if countRows(t, f.st, `SELECT count(*) FROM pg_stat_activity
			WHERE datname = current_database() AND wait_event_type = 'Lock' AND wait_event = 'advisory'`) == 1 {
			break
		}
		if time.Now().After(deadline) {
			close(release)
			t.Fatal("노트가 쓰기 잠금을 기다리지 않는다")
		}
		time.Sleep(10 * time.Millisecond)
	}
	clock.Store(t0.Add(2 * time.Minute).UnixNano())
	close(release)
	if err := <-holder; err != nil {
		t.Fatal(err)
	}
	if err := <-done; !errors.Is(err, auth.ErrActorGone) {
		t.Fatalf("잠금을 기다리는 사이 끝난 세션의 옛 꼴 고르기 = %v, want auth.ErrActorGone", err)
	}
	if f.noteLedger(t) != before || len(f.choiceNotes(t, "d")) != 0 {
		t.Fatal("거절인데 원장(실패 계측 말고)이 바뀌었다")
	}
}

// TestHumanActCommentReadsTheTurnOnce 는 댓글이 사람 차례 기록을 쓰기 뒤에 한 번만 읽는지 잰다(쓰기 전 표지를 안 읽는다 - 댓글은
// 표지를 맞대지 않는다). 쓰기 전에만 읽히지 않는 기록(가리키는 노트의 때가 깨진 동작 기록)을 심고, 쓰는 사이(humanActGap)에 그 뒤로
// 새 동작 기록을 더한다 - 쓰기 전에 읽으면 깨진 기록에서 서고, 쓴 뒤 한 번만 읽으면 새 기록을 읽어 선다.
func TestHumanActCommentReadsTheTurnOnce(t *testing.T) {
	f := newActFixture(t)
	rawExec(t, f.st,
		`INSERT INTO judgment(id, project, at, kind, title, body) VALUES ('j-bad', 'p', '때가 아니다', 'decision', 't', 'b')`,
		`INSERT INTO event(at, project, kind, payload)
		 VALUES ('2026-11-30T09:00:00.000000Z', 'p', 'item.human_act', '{"item":"d","judgment":"j-bad","mode":"choose","tx":"committed"}')`)
	alice := asAccount("alice", auth.RoleMember)
	// 심은 기록이 닿는가: 표지를 맞대는 동작(쓰기 전에 읽는다)은 거기서 선다.
	if _, err := actResult(f.s.HumanAct(alice, choose("d", "A", board.View{}))); err == nil || !strings.Contains(err.Error(), "동작 노트") {
		t.Fatalf("깨진 동작 기록 위의 고르기 = %v, want 동작 노트 조회 실패", err)
	}
	f.s.humanActGap = func() error {
		rawExec(t, f.st, `INSERT INTO event(at, project, kind, payload)
			VALUES ('2026-11-30T09:00:01.000000Z', 'p', 'item.human_act', '{"item":"d","mode":"done","tx":"committed"}')`)
		return nil
	}
	defer func() { f.s.humanActGap = nil }()
	r, err := actResult(f.s.HumanAct(alice, HumanActInput{Project: "p", ItemID: "d", Action: board.ActNote, Text: "메모"}))
	if err != nil {
		t.Fatalf("댓글 = %v - 쓰기 전에 차례 기록을 읽었다", err)
	}
	if r.Judgment == nil || !r.View.Acted {
		t.Fatalf("댓글의 결과 = %+v, want 노트 · 쓴 뒤의 표지", r)
	}
}

// TestHumanActPreDeployChoiceNoteClosesTheTurn 는 배포 전 카드(진입 기록이 없는 세대 0)에 옛 보드가 남긴 고르기 노트만 있을 때 - 옛
// 꼴로 원장에 바로 넣은 것이다(새 서버 길은 동작 기록을 같이 남긴다) - 새 길의 고르기를 already_chosen 으로 거절하고 current 에 그
// 노트의 보기를 싣는지 잰다. 노트가 이 차례 것인지 지난 차례 것인지 가를 기록이 없어서다. 명시적으로 다시 물으면(진입 기록이 생긴다)
// 고른다.
func TestHumanActPreDeployChoiceNoteClosesTheTurn(t *testing.T) {
	f := newHumanFixture(t, true)
	// 배포 전 카드: 사람 차례 꼬리표 · 담당자는 있고 진입 · 동작 기록은 없다(그 판의 서버는 기록을 안 남겼다).
	rawExec(t, f.st,
		`INSERT INTO item(project, id, title, body, state, labels, assignee, created_at)
		 VALUES ('p', 'old', 'old', '`+actBody+`', 'open', '["status:human"]', 'alice', '2026-11-01T00:00:00.000000Z')`,
		`INSERT INTO judgment(id, project, session_id, at, kind, title, body)
		 VALUES ('j-old', 'p', NULL, '2026-11-02T00:00:00.000000Z', 'decision', '`+board.ChoiceTitle("A")+`', '`+board.ChoicePrefix+`A')`,
		`INSERT INTO judgment_link(judgment_id, target_kind, target_id, target_project) VALUES ('j-old', 'item', 'old', 'p')`)
	if n := countRows(t, f.st, `SELECT count(*) FROM event WHERE kind IN ('item.human_turn', 'item.human_act')`); n != 0 {
		t.Fatalf("배포 전 카드에 사람 차례 기록이 %d 개다", n)
	}
	v := f.seen(t, "old")
	if v.Turn != 0 || !v.Acted || v.Chosen != "A" || v.HumanState != board.HumanTodo {
		t.Fatalf("배포 전 카드의 표지 = %+v, want 세대 0 · acted · chosen A · todo", v)
	}
	alice := asAccount("alice", auth.RoleMember)
	before := f.answerLedger(t)
	res, err := actResult(f.s.HumanAct(alice, choose("old", "B", v)))
	wantKept(t, res, err, "A")
	if f.answerLedger(t) != before {
		t.Fatal("엇갈림인데 엇갈림 기록 밖의 원장이 바뀌었다")
	}
	// 명시적 다시 묻기(진입 기록이 생긴다) 뒤에는 고른다.
	reask(t, f, "old")
	v = f.seen(t, "old")
	if v.Turn == 0 || v.Acted || v.Chosen != "" {
		t.Fatalf("다시 물은 뒤의 표지 = %+v", v)
	}
	if _, err := actResult(f.s.HumanAct(alice, choose("old", "B", v))); err != nil {
		t.Fatalf("다시 물은 뒤 고르기 = %v", err)
	}
	if got := f.seen(t, "old"); got.Chosen != "B" || !got.Acted {
		t.Fatalf("다시 물은 뒤 고른 표지 = %+v", got)
	}
}

// TestHumanActChosenIsThisTurnsWinner 는 current.chosen 이 이 세대의 동작 기록이 가리키는 노트의 보기인지 잰다: 지난 세대에 A 를
// 고른 뒤 시계가 되돌아가 이 세대에 B 가 이겼으면(노트의 때는 A 가 더 늦다) 둘째 고르기의 엇갈림은 B 를 지킨다.
func TestHumanActChosenIsThisTurnsWinner(t *testing.T) {
	f := newActFixture(t)
	t0 := time.Date(2026, 11, 30, 9, 0, 0, 0, time.UTC)
	var clock atomic.Int64
	clock.Store(t0.UnixNano())
	f.s.now = func() time.Time { return time.Unix(0, clock.Load()).UTC() }
	alice := asAccount("alice", auth.RoleMember)
	if _, err := actResult(f.s.HumanAct(alice, choose("d", "A", f.seen(t, "d")))); err != nil {
		t.Fatal(err)
	}
	reask(t, f, "d")
	clock.Store(t0.Add(-time.Hour).UnixNano()) // 시계가 되돌아갔다 - 이 세대의 노트가 지난 세대의 노트보다 이르다
	v := f.seen(t, "d")
	if _, err := actResult(f.s.HumanAct(alice, choose("d", "B", v))); err != nil {
		t.Fatal(err)
	}
	if got := f.seen(t, "d").Chosen; got != "B" {
		t.Fatalf("이 세대에 이긴 보기 = %q, want B", got)
	}
	res, err := actResult(f.s.HumanAct(alice, choose("d", "A", v)))
	wantKept(t, res, err, "B")
}

// TestHumanActConflictRefusesCodesOutsideTheList 는 current 를 싣는 409 를 HumanActCurrentCodes 밖의 코드로 만들면 패닉하는지 잰다 -
// 그 목록이 멱등 저장 제외의 근거라 목록 밖 코드로 current 가 실리면 재생이 재인가 없이 상태를 낸다.
func TestHumanActConflictRefusesCodesOutsideTheList(t *testing.T) {
	for _, code := range HumanActCurrentCodes {
		if c := humanActConflict(code, "r", "g", board.View{}); c.Current == nil || c.Code != code {
			t.Fatalf("%s = %+v", code, c)
		}
	}
	defer func() {
		if recover() == nil {
			t.Fatal("목록 밖 코드(done_by_coordinator)로 current 를 실었는데 패닉하지 않았다")
		}
	}()
	humanActConflict(CodeDoneByCoordinator, "r", "g", board.View{})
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
	res, err := actResult(f.s.HumanAct(asAccount("alice", auth.RoleMember), choose("d", "B", v)))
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
	res, err := actResult(f.s.HumanAct(alice, stay))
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
	if res, err := actResult(f.s.HumanAct(alice, stay)); err != nil || !res.Unchanged || f.ledger(t) != before {
		t.Fatalf("옛 철자의 같은 열 = %+v %v", res, err)
	}
	run := actIn("d", board.ActMove, f.seen(t, "d"))
	run.To = board.ColumnRunning
	before0 := f.seen(t, "d")
	res, err = actResult(f.s.HumanAct(alice, run))
	if err != nil || res.Unchanged || res.View.Column != board.ColumnRunning || res.Judgment == nil ||
		board.HumanNoteAct(*res.Judgment) != board.ActMove || res.View.Turn != before0.Turn || res.View.Acted {
		t.Fatalf("진행 중으로 = %+v %v", res, err)
	}
	if !slices.Equal(f.item(t, "d").Labels, []string{judge.StatusRunning}) {
		t.Fatalf("꼬리표 = %v", f.item(t, "d").Labels)
	}
	// 사람 차례로 되돌려 옮기면 새로 들어감이라 세대가 커진다(그 앞에 본 표지의 고르기는 낡는다).
	back := actIn("d", board.ActMove, res.View)
	back.To = board.ColumnHuman
	res, err = actResult(f.s.HumanAct(alice, back))
	if err != nil || res.View.Column != board.ColumnHuman || res.View.Turn <= before0.Turn || res.View.HumanState != board.HumanTodo {
		t.Fatalf("사람 차례로 = %+v %v", res, err)
	}
	if _, err := actResult(f.s.HumanAct(alice, choose("d", "A", before0))); conflictCodeOnly(err) != CodeTurnChanged {
		t.Fatalf("되돌린 뒤 옛 표지 = %v", err)
	}
}

// TestHumanActCommentsNeverChoose 는 댓글이 누구의 것이든(담당자 아닌 회원 · 고르기 본문 흉내) 고른 보기 · 세대 · 꼬리표를 안 바꾸고,
// 닫힌 카드에도 남는지 잰다.
func TestHumanActCommentsNeverChoose(t *testing.T) {
	f := newActFixture(t)
	v := f.seen(t, "d")
	note := actIn("d", board.ActNote, v)
	note.ExpectedRev, note.ExpectedColumn, note.ExpectedTurn, note.ExpectedHumanState = nil, nil, nil, nil
	note.Text = board.ChoicePrefix + "B"
	res, err := actResult(f.s.HumanAct(asAccount("bob", auth.RoleMember), note))
	if err != nil || res.Judgment == nil || board.HumanNoteAct(*res.Judgment) != board.ActNote {
		t.Fatalf("남의 댓글 = %+v %v", res, err)
	}
	after := f.seen(t, "d")
	if after != v {
		t.Fatalf("댓글이 표지를 바꿨다: %+v -> %+v", v, after)
	}
	if _, err := actResult(f.s.HumanAct(asAccount("alice", auth.RoleMember), choose("d", "A", v))); err != nil {
		t.Fatalf("댓글 뒤에도 본 표지 그대로 고른다: %v", err)
	}
	rawExec(t, f.st, `UPDATE item SET state = 'done', closed_at = '2026-01-02T00:00:00.000000Z' WHERE project = 'p' AND id = 'd'`)
	note.Text = "닫힌 뒤 한마디"
	if _, err := actResult(f.s.HumanAct(asAccount("bob", auth.RoleMember), note)); err != nil {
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
			_, err := actResult(f.s.HumanAct(c.c, actIn(id, board.ActDone, f.seen(t, id))))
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
	_, err := actResult(f.s.HumanAct(asAccount("alice", auth.RoleMember), choose("d", "A", v)))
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

// judgeRace 는 같은 표지 v 로 고른 둘의 결과가 고름(chosen) 하나 · 엇갈림(conflict - 먼저 값 유지) 하나 · 이긴 보기 · 고르기 노트와 링크
// 하나 · 엇갈림 기록 하나 · 노트의 행위자가 이긴 계정인지 잰다.
func judgeRace(t *testing.T, f humanFixture, id string, v board.View, rs []raceResult) raceResult {
	t.Helper()
	var win, lose []raceResult
	for _, r := range rs {
		switch {
		case r.err == nil && r.res.Outcome == OutcomeChosen:
			win = append(win, r)
		case r.err == nil && r.res.Outcome == OutcomeConflict:
			lose = append(lose, r)
		}
	}
	if len(win) != 1 || len(lose) != 1 {
		t.Fatalf("고름 %d · 엇갈림 %d (%+v)", len(win), len(lose), rs)
	}
	w, l := win[0], lose[0]
	if cur := l.res.View; cur.Chosen != w.choice || cur.Turn != v.Turn || !cur.Acted || l.res.Judgment != nil {
		t.Fatalf("진 쪽(%s) = %+v", l.who, l.res)
	}
	if n := f.conflicts(t, id); n != 1 {
		t.Fatalf("엇갈림 기록 %d 개, want 1", n)
	}
	notes := f.choiceNotes(t, id)
	if len(notes) != 1 || notes[0].ID != w.res.Judgment.ID || notes[0].Body != board.ChoicePrefix+w.choice || len(notes[0].Links) != 1 {
		t.Fatalf("고르기 노트 = %+v, 이긴 쪽 %s(%s)", notes, w.who, w.choice)
	}
	if got := f.seen(t, id); got.Chosen != w.choice || got.Turn != v.Turn || !got.Acted {
		t.Fatalf("뒤 표지 = %+v", got)
	}
	var author string
	if err := f.st.DB().QueryRow(`SELECT COALESCE(author, '') FROM judgment WHERE id = $1`, w.res.Judgment.ID).Scan(&author); err != nil {
		t.Fatal(err)
	}
	if author != w.who {
		t.Fatalf("고르기 노트의 행위자 %q, 이긴 쪽 %q", author, w.who)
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
				res, err := actResult(f.s.HumanAct(asAccount(who.acct, who.role), choose(id, who.choice, v)))
				rs[k] = raceResult{who.acct, who.choice, res, err}
			}()
		}
		close(start)
		wg.Wait()
		wins[judgeRace(t, f, id, v, rs).who]++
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
		{"관리자 먼저", side{"owner", auth.RoleAdmin, board.ActChoose, "A"}, side{"alice", auth.RoleMember, board.ActChoose, "B"}, OutcomeConflict},
		{"담당자 먼저", side{"alice", auth.RoleMember, board.ActChoose, "B"}, side{"owner", auth.RoleAdmin, board.ActChoose, "A"}, OutcomeConflict},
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
				res, err := actResult(f.s.HumanAct(asAccount(c.first.acct, c.first.role), in(c.first)))
				rs[0] = raceResult{c.first.acct, c.first.choice, res, err}
			}()
			<-entered // 먼저 온 쪽이 잠금을 쥐고 꼬리표를 썼다
			secondDone := make(chan struct{})
			go func() {
				defer wg.Done()
				defer close(secondDone)
				res, err := actResult(f.s.HumanAct(asAccount(c.second.acct, c.second.role), in(c.second)))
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
			if c.code == OutcomeConflict {
				if rs[1].err != nil || rs[1].res.Outcome != c.code || rs[1].res.View.Turn != v.Turn || !rs[1].res.View.Acted {
					t.Fatalf("뒤 요청 = %+v: %v", rs[1].res, rs[1].err)
				}
			} else if code, cur := conflictCode(rs[1].err); code != c.code || cur == nil || cur.Turn != v.Turn || !cur.Acted {
				t.Fatalf("뒤 요청 = %q %+v: %v", code, cur, rs[1].err)
			}
			if c.first.action == board.ActChoose {
				judgeRace(t, f, id, v, rs)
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

// actResult 는 사람 동작의 결과만 본다(이 파일의 시험은 서버 안 호출이라 멱등 키가 없다 - 재생 축은 api 시험이 잰다).
func actResult(out TxOutcome[HumanActResult], err error) (HumanActResult, error) {
	return out.Result, err
}

// 사람 동작(HumanAct)과 보드의 새 카드(AddAsk)도 카드 부모와 같은 sealTxIdem · retakeTxIdem 을 탄다: 잠금을 안 거친 같은 키의 기록이
// 「기록 없음」을 본 뒤 · 첫 응답을 남기기 전에 들어오면 그 시도는 되감기고(노트 · 카드 · 이벤트 0) 승자 기록의 재생이다 - 500 이 아니다.
func TestTxIdemKeyTakenReplaysTheWinnerForActAndAsk(t *testing.T) {
	f := newActFixture(t)
	winner := `{"winner":true}`
	idem := func(key string) TxIdem {
		return TxIdem{Key: key, FP: "fp-" + key, ContentType: "application/json; charset=utf-8", TTL: time.Hour, Max: 64}
	}
	plant := func(key string) {
		f.s.beforeIdemPut = func(attempt int) {
			if attempt == 0 {
				rawExec(t, f.st, `INSERT INTO idempotency(key, fingerprint, status, ctype, body, at)
					VALUES ('`+key+`', 'fp-`+key+`', 200, 'application/json', '`+winner+`', '`+time.Now().UTC().Format("2006-01-02T15:04:05.000000Z")+`')`)
			}
		}
	}
	// 모든 이벤트를 센다(f.ledger 는 rolled_back 표지 계측을 빼고 센다 - 되감긴 시도의 예약 계측도 0 이어야 한다).
	events := func() int { return countRows(t, f.st, `SELECT count(*) FROM event`) }
	before, ev := f.ledger(t), events()
	plant("KA")
	in := choose("d", "A", f.seen(t, "d"))
	in.Idem = idem("KA")
	out, err := f.s.HumanAct(asAccount("alice", auth.RoleMember), in)
	f.s.beforeIdemPut = nil
	if err != nil || !out.Replayed || string(out.Body) != winner {
		t.Fatalf("사람 동작: 승자 기록의 재생이어야 한다: %+v %v", out, err)
	}
	if after := f.ledger(t); after != before || events() != ev {
		t.Fatalf("사람 동작: 되감긴 시도가 원장을 바꿨다(이벤트 %d → %d)\n  %s\n→ %s", ev, events(), before, after)
	}
	plant("KB")
	got, err := f.s.AddAsk(asAccount("alice", auth.RoleMember), AddItemInput{Project: "p", ID: "ask-x", Title: "새 일", Body: "새 일"}, idem("KB"))
	f.s.beforeIdemPut = nil
	if err != nil || !got.Replayed || string(got.Body) != winner {
		t.Fatalf("새 카드: 승자 기록의 재생이어야 한다: %+v %v", got, err)
	}
	if after := f.ledger(t); after != before || events() != ev {
		t.Fatalf("새 카드: 되감긴 시도가 원장을 바꿨다(이벤트 %d → %d)\n  %s\n→ %s", ev, events(), before, after)
	}
}

// 옛 길(/judgments)의 사람 차례 꼴 노트는 아직 안 끝난 열린 차례에만 적는다: 이미 고른 차례는 409 already_chosen, 「했어」로 끝난 차례는
// 409 turn_changed, 닫힌 카드는 409 item_closed 이고 원장을 안 쓴다(새 길의 엇갈림 · 정정 갈래를 옛 길이 우회해 고른 값을 덮지 않게).
// 다시 물은 뒤에는 다시 적는다.
func TestOldPathTurnNoteRefusesASpentTurn(t *testing.T) {
	f := newActFixture(t)
	alice := asAccount("alice", auth.RoleMember)
	oldBoardChoose(t, f, alice, "d", "A")
	if v := f.seen(t, "d"); !v.Acted || v.Chosen != "A" {
		t.Fatalf("옛 길 첫 고르기 뒤 표지 %+v", v)
	}
	for _, c := range []struct {
		name string
		in   NoteInput
		code string
	}{
		{"고른 차례의 다른 고르기", oldChoiceNote("d", "B"), CodeAlreadyChosen},
		{"고른 차례의 같은 고르기", oldChoiceNote("d", "A"), CodeAlreadyChosen},
		{"고른 차례의 했어", NoteInput{Project: "p", ItemID: "d", Kind: model.JudgmentDecision, Title: board.NoteTitle(board.DoneText),
			Body: board.DoneText}, CodeAlreadyChosen},
	} {
		before := f.noteLedger(t)
		_, err := f.s.Note(alice, c.in)
		if code := conflictCodeOnly(err); code != c.code {
			t.Fatalf("%s = %q %v, want %s", c.name, code, err, c.code)
		}
		if f.noteLedger(t) != before {
			t.Fatalf("%s 거절이 원장을 썼다", c.name)
		}
	}
	if v := f.seen(t, "d"); v.Chosen != "A" {
		t.Fatalf("거절 뒤 고른 값 %q - A 그대로여야 한다", v.Chosen)
	}
	// 댓글은 차례 꼴이 아니라 그대로 남는다.
	if _, err := f.s.Note(alice, NoteInput{Project: "p", ItemID: "d", Kind: model.JudgmentDecision, Title: board.NoteTitle(board.CommentTitle),
		Body: "참고"}); err != nil {
		t.Fatalf("고른 차례의 댓글 = %v", err)
	}
	reask(t, f, "d")
	oldBoardChoose(t, f, alice, "d", "B")
	if v := f.seen(t, "d"); v.Chosen != "B" {
		t.Fatalf("다시 물은 뒤 옛 길 고르기 = %q", v.Chosen)
	}

	addActItem(t, f, "e")
	if _, err := actResult(f.s.HumanAct(alice, actIn("e", board.ActDone, f.seen(t, "e")))); err != nil {
		t.Fatal(err)
	}
	_, err := f.s.Note(alice, oldChoiceNote("e", "A"))
	if code := conflictCodeOnly(err); code != CodeTurnChanged {
		t.Fatalf("했어로 끝난 차례의 옛 길 고르기 = %q %v", code, err)
	}

	addActItem(t, f, "g")
	rawExec(t, f.st, `UPDATE item SET state = 'done' WHERE project = 'p' AND id = 'g'`)
	before := f.noteLedger(t)
	_, err = f.s.Note(alice, oldChoiceNote("g", "A"))
	if code := conflictCodeOnly(err); code != CodeItemClosed {
		t.Fatalf("닫힌 카드의 옛 길 고르기 = %q %v", code, err)
	}
	if f.noteLedger(t) != before {
		t.Fatal("닫힌 카드 거절이 원장을 썼다")
	}
}
