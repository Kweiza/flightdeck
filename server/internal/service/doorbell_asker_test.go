package service

import (
	"context"
	"database/sql"
	"slices"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/store"
)

// 카드의 답은 물은 세션에만 간다(1/3): 사람 차례에 들어가는 쓰기가 그 차례의 물은 세션을 진입 기록에 싣고, 열린 차례의 사다리는 그 세션
// 한 칸이거나 빈 사다리다. 원장에서 잰다 - 기록(누가 · 접기 · 다시 묻기 · 이동) · 사다리(두 초인종이 같은 판정).

// relabel 은 세션 sess 의 꼬리표 쓰기(store 의 SetLabels - 진입 기록이 서는 자리)로 카드의 꼬리표를 labels 로 통째로 바꾼다. 사람
// 차례(status:human)에는 담당자 assignee 를 함께 쓴다(V3).
func relabel(t *testing.T, st *store.Store, project, item, sess, assignee string, labels ...string) {
	t.Helper()
	err := st.Tx(context.Background(), func(tx *store.Tx) error {
		lw := store.LabelWrite{Labels: labels}
		if slices.Contains(labels, judge.StatusHuman) {
			lw.Assignee = &assignee
		}
		return tx.SetLabels(project, item, sess, lw)
	})
	if err != nil {
		t.Fatalf("%s/%s 꼬리표 %v: %v", project, item, labels, err)
	}
}

// ask 는 세션 sess 가 카드를 사람 차례로 다시 묻는 것이다(차례 밖으로 한 번 뺐다가 들인다 - 늘 새 진입).
func ask(t *testing.T, st *store.Store, project, item, sess, assignee string) {
	t.Helper()
	relabel(t, st, project, item, sess, assignee, judge.StatusRunning)
	relabel(t, st, project, item, sess, assignee, judge.StatusHuman)
}

// turnOf 는 카드의 사람 차례(쓰기 잠금 아래 읽기)다.
func turnOf(t *testing.T, st *store.Store, project, item string) model.HumanTurn {
	t.Helper()
	var out model.HumanTurn
	if err := st.Tx(context.Background(), func(tx *store.Tx) error {
		var err error
		out, err = tx.HumanTurn(project, item)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return out
}

// lastEntrySession 은 카드의 마지막 진입 기록의 이벤트 세션 칸이다(NULL 이면 빈 글).
func lastEntrySession(t *testing.T, st *store.Store, project, item string) string {
	t.Helper()
	var s sql.NullString
	if err := st.DB().QueryRow(`SELECT session_id FROM event WHERE project = $1 AND kind = 'item.human_turn'
		AND (payload::json ->> 'item') = $2 ORDER BY id DESC LIMIT 1`, project, item).Scan(&s); err != nil {
		t.Fatal(err)
	}
	return s.String
}

func (f bellFixture) asker(id string) *model.TurnAsker {
	var m, cc string
	if err := f.st.DB().QueryRow(`SELECT machine_id, cc_session_id FROM session WHERE id = $1`, id).Scan(&m, &cc); err != nil {
		panic(err)
	}
	return &model.TurnAsker{Session: id, Machine: m, CC: cc}
}

func sameAsker(a, b *model.TurnAsker) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

// openWorker 는 사람이 안 연 세션(-p · SDK 작업자, attended=false)이나 다른 하네스의 세션을 연다.
func (f bellFixture) openWorker(t *testing.T, name, project, cc, harness string, attended *bool) string {
	t.Helper()
	sess, _, err := f.st.OpenSessionAs(context.Background(), project, "m", "/w/"+name, cc, "", harness, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if attended != nil {
		rawExec(t, f.st, `UPDATE session SET attended = `+map[bool]string{true: "true", false: "false"}[*attended]+` WHERE id = '`+sess.ID+`'`)
	}
	f.id[name] = sess.ID
	return sess.ID
}

// 진입 기록의 물은 세션: 조정 세션이 쓰면 그 세션, 무인 작업자 · 다른 하네스가 쓰면 카드를 띄운 조정 세션, 세션 없는 쓰기 · 원장에 없는
// 세션은 없음. 이벤트 세션 칸은 원장에 있는 쓴 세션이다. 다시 물으면 새 차례 · 새 물은 세션이다.
func TestHumanTurnEntryRecordsTheAsker(t *testing.T) {
	f := newBellFixture(t)
	var origin string
	if err := f.st.DB().QueryRow(`SELECT dispatched_by FROM item WHERE project = 'p' AND id = 'card'`).Scan(&origin); err != nil {
		t.Fatal(err)
	}
	no := false
	worker := f.openWorker(t, "worker", "p", "cc-w", model.HarnessClaude, &no)
	codex := f.openWorker(t, "codex", "p", "cc-x", model.HarnessCodex, nil)
	cases := []struct {
		name, item, writer string
		asker              *model.TurnAsker
		eventSess          string
	}{
		{"조정 세션이 묻는다", "card", f.id["proj"], f.asker(f.id["proj"]), f.id["proj"]},
		{"무인 작업자는 띄운 세션으로 접는다", "card", worker, f.asker(origin), worker},
		{"다른 하네스도 띄운 세션으로 접는다", "card", codex, f.asker(origin), codex},
		{"띄운 세션 없는 카드의 작업자는 물은 세션이 없다", "card@q", worker, nil, worker},
		{"세션 없는 쓰기(보드의 옮기기)", "card", "", nil, ""},
		{"원장에 없는 세션 id", "card", "01NOPE00000000000000000000", nil, ""},
		{"다시 물으면 새 물은 세션", "card", f.id["sub"], f.asker(f.id["sub"]), f.id["sub"]},
	}
	prev := int64(0)
	for _, c := range cases {
		project, item := "p", c.item
		if c.item == "card@q" {
			project, item = "q", "card"
		}
		ask(t, f.st, project, item, c.writer, "owner")
		turn := turnOf(t, f.st, project, item)
		if !sameAsker(turn.Asker, c.asker) {
			t.Errorf("%s: 물은 세션 = %+v, want %+v", c.name, turn.Asker, c.asker)
		}
		if got := lastEntrySession(t, f.st, project, item); got != c.eventSess {
			t.Errorf("%s: 진입 기록의 세션 칸 = %q, want %q", c.name, got, c.eventSess)
		}
		if project == "p" {
			if turn.Turn <= prev {
				t.Errorf("%s: 차례 세대 %d 가 앞 %d 보다 커야 한다", c.name, turn.Turn, prev)
			}
			prev = turn.Turn
		}
	}
	// 등록(AddItem)으로 사람 차례에 든 카드도 만든 세션이 물은 세션이다.
	if err := f.st.AddItem(context.Background(), model.Item{Project: "p", ID: "born-asked", Title: "t", Body: "b", Labels: []string{judge.StatusHuman},
		Assignee: "owner", CreatedSession: f.id["proj"], CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if got := turnOf(t, f.st, "p", "born-asked").Asker; !sameAsker(got, f.asker(f.id["proj"])) {
		t.Fatalf("등록으로 든 차례의 물은 세션 = %+v", got)
	}
}

// 열린 사람 차례의 사다리는 물은 세션 한 칸(①)이다: 만든 · 띄운 세션과 ②~⑤ 로 떨어지지 않고, 물은 대화가 없으면 빈 사다리다. 같은 cc 의
// --resume(다른 프로젝트 · 다른 원장 행)은 같은 대화이고, rekey(/clear)로 cc 가 바뀐 원장 행은 다른 대화다. 차례 밖(맡긴 새 일 ·
// 진행 중)과 물은 세션 기록이 없는 차례는 예전 사다리 그대로다.
func TestDoorbellRouteGoesOnlyToTheAsker(t *testing.T) {
	f := newBellFixture(t)
	route := func() string {
		t.Helper()
		got, err := f.s.Doorbell(ownerDevice(), DoorbellQuery{Project: "p", Item: "card"})
		if err != nil {
			t.Fatal(err)
		}
		if len(got.Route.Rungs) > 0 && !slices.Equal(got.Inbox, got.Route.Rungs[0].Sessions) {
			t.Fatalf("inbox 는 첫 칸이어야 한다: %+v", got)
		}
		return f.ladder(got)
	}
	const legacy = "1:disp 2:sub 3:proj 4:root 5:null"
	steps := []struct {
		name string
		do   func()
		want string
	}{
		{"물은 세션 기록이 없는 차례(세션 없는 쓰기)", func() { ask(t, f.st, "p", "card", "", "owner") }, legacy},
		{"proj 가 묻는다", func() { ask(t, f.st, "p", "card", f.id["proj"], "owner") }, "1:proj"},
		{"사람이 답했다(human-done)", func() { relabel(t, f.st, "p", "card", "", "", judge.StatusHumanDone) }, "1:proj"},
		{"옛 철자 owner-done", func() { relabel(t, f.st, "p", "card", "", "", "status:owner-done") }, "1:proj"},
		{"사람이 맡긴 새 일(human-ask)은 차례 밖", func() { relabel(t, f.st, "p", "card", "", "", judge.StatusHumanAsk) }, legacy},
		{"진행 중은 차례 밖", func() { relabel(t, f.st, "p", "card", f.id["proj"], "", judge.StatusRunning) }, legacy},
		{"다시 묻는다", func() { relabel(t, f.st, "p", "card", f.id["proj"], "owner", judge.StatusHuman) }, "1:proj"},
		{"물은 세션의 받는 곳이 없다 - 아래 칸으로 안 떨어진다", func() {
			rawExec(t, f.st, `DELETE FROM session_inbox WHERE session_id = '`+f.id["proj"]+`'`)
		}, ""},
		{"같은 cc 의 --resume(다른 프로젝트 행)", func() { f.coord(t, "resumed", "q", "m", "cc-p", strp("")) }, "1:resumed"},
		{"물은 원장 행이 돌아오면 직접 키 먼저", func() { f.coord(t, "proj", "p", "m", "cc-p", strp("")) }, "1:proj"},
		{"/clear 의 rekey 로 cc 가 바뀐 원장 행은 다른 대화", func() {
			if _, err := f.st.Rekey(context.Background(), f.id["proj"], "cc-p-cleared"); err != nil {
				t.Fatal(err)
			}
		}, "1:resumed"},
		{"같은 대화가 다 사라지면 빈 사다리", func() {
			rawExec(t, f.st, `DELETE FROM session_inbox WHERE session_id = '`+f.id["resumed"]+`'`)
		}, ""},
		{"다른 기계 세션이 물으면 이 기계의 보드에는 빈 사다리", func() { ask(t, f.st, "p", "card", f.id["far"], "owner") }, ""},
	}
	for _, s := range steps {
		s.do()
		if got := route(); got != s.want {
			t.Fatalf("%s: 사다리 = %q, want %q", s.name, got, s.want)
		}
	}
}

// 무인 작업자가 물은 카드는 그 카드를 띄운 조정 세션이 받는다: 띄운 원장 행(origin)은 받는 곳이 없고 같은 cc 의 받는 곳(disp - 다른
// 프로젝트 행)이 ① 이다. 작업자가 다른 세션을 깨우지 않는다(②~⑤ 없음).
func TestDoorbellRouteFoldsAWorkerToItsDispatcher(t *testing.T) {
	f := newBellFixture(t)
	no := false
	ask(t, f.st, "p", "card", f.openWorker(t, "worker", "p", "cc-w", model.HarnessClaude, &no), "owner")
	got, err := f.s.Doorbell(ownerDevice(), DoorbellQuery{Project: "p", Item: "card"})
	if err != nil || f.ladder(got) != "1:disp" {
		t.Fatalf("작업자가 물은 카드 = %q, %v - 띄운 세션의 대화(disp)만이어야 한다", f.ladder(got), err)
	}
}

// 카드를 다른 프로젝트로 옮겨도 그 차례의 물은 세션이 따라간다(이동은 묻기가 아니다). 옮겨 간 프로젝트에 같은 id 로 살다 떠난 옛 카드의
// 진입(다른 물은 세션)은 이 카드의 물은 세션으로 읽히지 않는다 - 이동이 이어 남긴 기록이 경계다(사람이 답한 카드도).
func TestAskerFollowsTheCardAcrossProjects(t *testing.T) {
	f := newBellFixture(t)
	c := context.Background()
	add := func(project, id string) {
		if err := f.st.AddItem(c, model.Item{Project: project, ID: id, Title: "t", Body: "b", Paths: []string{"x.go"}, CreatedAt: time.Now()}); err != nil {
			t.Fatal(err)
		}
	}
	move := func(from, id, to string) {
		if _, err := f.st.MoveItem(c, store.MoveWrite{Project: from, ItemID: id, To: to}); err != nil {
			t.Fatal(err)
		}
	}
	cardAsker := func(project, id string) *judge.CardSession {
		var out store.DoorbellCard
		if err := f.st.ReadTx(c, func(r store.Reader) error {
			var err error
			out, err = store.DoorbellCardIn(c, r, project, id)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return out.Asker
	}
	want := f.asker(f.id["proj"])
	key := &judge.CardSession{ID: want.Session, Machine: want.Machine, CC: want.CC}

	// 사람 차례 그대로 옮긴다.
	add("p", "mv")
	ask(t, f.st, "p", "mv", f.id["proj"], "owner")
	move("p", "mv", "q")
	if got := turnOf(t, f.st, "q", "mv").Asker; !sameAsker(got, want) {
		t.Fatalf("옮긴 사람 차례의 물은 세션 = %+v, want %+v", got, want)
	}
	if got := cardAsker("q", "mv"); got == nil || *got != *key {
		t.Fatalf("옮긴 카드의 사다리 재료 = %+v, want %+v", got, key)
	}

	// q 에 같은 id 로 살다 떠난 옛 카드(qq 가 물었다)를 남기고, p 의 같은 id 카드가 답을 받은 채(human-done) q 로 온다.
	add("q", "st")
	ask(t, f.st, "q", "st", f.id["qq"], "owner")
	move("q", "st", "r")
	add("p", "st")
	ask(t, f.st, "p", "st", f.id["proj"], "owner")
	relabel(t, f.st, "p", "st", "", "", judge.StatusHumanDone)
	move("p", "st", "q")
	if got := turnOf(t, f.st, "q", "st").Asker; !sameAsker(got, want) {
		t.Fatalf("옛 카드 진입이 남은 프로젝트로 옮긴 답한 카드의 물은 세션 = %+v, want %+v(옛 카드의 qq 가 아니다)", got, want)
	}
	if got := cardAsker("q", "st"); got == nil || *got != *key {
		t.Fatalf("옮긴 답한 카드의 사다리 재료 = %+v, want %+v", got, key)
	}
	// 물은 세션 기록이 없는 차례를 옮기면 옛 카드의 물은 세션이 새어 들지 않는다(null 경계).
	add("q", "st2")
	ask(t, f.st, "q", "st2", f.id["qq"], "owner")
	move("q", "st2", "r")
	add("p", "st2")
	ask(t, f.st, "p", "st2", "", "owner")
	relabel(t, f.st, "p", "st2", "", "", judge.StatusHumanDone)
	move("p", "st2", "q")
	if got := turnOf(t, f.st, "q", "st2").Asker; got != nil {
		t.Fatalf("물은 세션 없는 차례를 옮긴 뒤 = %+v, nil 이어야 한다", got)
	}
}

// 두 초인종(옛 보드의 카드별 받는 곳 읽기 · 원장 초인종 계획)과 카드 상세의 「알림이 갈 칸」은 같은 판정 하나를 쓴다: 물은 세션이 서면
// 셋이 함께 그 한 칸으로 바뀐다.
func TestBothDoorbellsFollowTheAsker(t *testing.T) {
	f := newPlanFixture(t)
	f.put(t, planRun1, 0, 0, 1, map[string]int64{f.sb1: 1, f.sb2: 1})
	for _, id := range []string{f.sb1, f.sb2} {
		if _, err := f.st.PutInbox(ctx(), id, "/tmp/sock-"+f.names[id], "socket", store.LaunchObs{}, f.clk.now()); err != nil {
			t.Fatal(err)
		}
	}
	read := func() (preview, plan []string) {
		t.Helper()
		shape := func(rungs []judge.Rung) []string {
			out := []string{}
			for _, r := range rungs {
				for _, s := range r.Sessions {
					out = append(out, r.Name+":"+f.names[s.SessionID])
				}
			}
			return out
		}
		if err := f.st.ReadTx(ctx(), func(r store.Reader) error {
			card, keys, err := cardSessionsIn(ctx(), r, "p", "d")
			if err != nil {
				return err
			}
			in, _, err := f.s.ladderRead(ctx(), r, "p", card, keys)
			if err != nil {
				return err
			}
			preview = shape(judge.DoorbellLadder(in))
			var pin judge.PlanInput
			if _, err := f.s.deviceLadder(ctx(), r, "p", "d", "bob", f.clk.now(), &pin); err != nil {
				return err
			}
			plan = shape(pin.Ladder)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		return preview, plan
	}
	if preview, plan := read(); !slices.Equal(plan, []string{"card:sb1", "project_all:sb2"}) || !slices.Equal(preview, plan) {
		t.Fatalf("물은 세션 없는 차례 - 계획 %v · 미리보기 %v", plan, preview)
	}
	ask(t, f.st, "p", "d", f.sb2, "alice")
	if preview, plan := read(); !slices.Equal(plan, []string{"card:sb2"}) || !slices.Equal(preview, plan) {
		t.Fatalf("sb2 가 물은 차례 - 계획 %v · 미리보기 %v, 둘 다 [card:sb2] 여야 한다", plan, preview)
	}
}
