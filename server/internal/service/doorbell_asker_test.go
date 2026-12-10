package service

import (
	"context"
	"database/sql"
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

// 카드의 답은 물은 세션에만 간다(1/3): 사람 차례에 들어가는 쓰기가 그 차례의 물은 세션을 진입 기록에 늘 싣고(세션 또는 「없음」), 열린
// 물은 차례의 사다리는 그 대화 한 칸이거나 빈 사다리다. 원장에서 잰다 - 기록(누가 · 접기 · 다시 묻기 · 이동) · 사다리(두 초인종이 같은 판정) ·
// 알림의 차례 묶음 · 시도의 대화 고정.

// relabel 은 세션 sess 의 꼬리표 쓰기(store 의 SetLabels - 진입 기록이 서는 자리)로 카드의 꼬리표를 labels 로 통째로 바꾼다. 사람
// 차례(status:human)에는 담당자 assignee 를 함께 쓴다(V3).
func relabel(t *testing.T, st *store.Store, project, item, sess, assignee string, labels ...string) {
	t.Helper()
	relabelAs(t, st, context.Background(), project, item, sess, assignee, labels...)
}

// relabelAs 는 주체 c(ctx 의 인증 주체)로 하는 relabel 이다.
func relabelAs(t *testing.T, st *store.Store, c context.Context, project, item, sess, assignee string, labels ...string) {
	t.Helper()
	err := st.Tx(c, func(tx *store.Tx) error {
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

// legacyTurn 은 카드에 이 판 앞의 진입 기록(물은 세션 칸이 없다)을 하나 더 남긴다 - 업그레이드 전에 물은 차례다. 시각은 그 카드의 마지막
// 진입 기록 그대로다(카드 생성 뒤). event 는 고칠 수 없는 원장이라 새 행으로 넣는다.
func legacyTurn(t *testing.T, st *store.Store, project, item string) {
	t.Helper()
	rawExec(t, st, fmt.Sprintf(`INSERT INTO event(at, project, session_id, kind, payload)
		SELECT at, project, NULL, kind, json_build_object('item', '%s', 'tx', 'committed')::text FROM event
		WHERE project = '%s' AND kind = 'item.human_turn' AND (payload::json ->> 'item') = '%s' ORDER BY id DESC LIMIT 1`, item, project, item))
}

// markLaunched 는 세션 id 를 사람이 띄운 claude 세션으로 만든다: 하네스 claude(선언) · 띄움 관측 attended=true(세션 열기 길의
// MarkLaunched 와 같은 칸). 하네스 없이 연 시험 세션(store 의 OpenSession)을 조정 세션으로 세울 때 쓴다.
func markLaunched(t *testing.T, st *store.Store, id string) {
	t.Helper()
	rawExec(t, st, `UPDATE session SET harness = 'claude' WHERE id = '`+id+`'`)
	if err := st.Tx(context.Background(), func(tx *store.Tx) error { return tx.MarkLaunched(id, nil, true, time.Now()) }); err != nil {
		t.Fatal(err)
	}
}

// askedOf 는 카드의 사다리 재료가 읽는 물은 세션 제한이다(DoorbellCardIn - 사다리 · 계획 · 옛 등록 답이 같은 값을 읽는다).
func askedOf(t *testing.T, st *store.Store, project, item string) judge.AskedLimit {
	t.Helper()
	var out store.DoorbellCard
	if err := st.ReadTx(context.Background(), func(r store.Reader) error {
		var err error
		out, err = store.DoorbellCardIn(context.Background(), r, project, item)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return out.Asked
}

// shown 은 제한을 읽을 글로 접는다: 제한 없음 「예전」, 「없음」, 세션이면 「원장 행 이름@기계/cc」.
func shown(a judge.AskedLimit, names map[string]string) string {
	switch {
	case !a.Only:
		return "예전"
	case a.Asker == nil:
		return "없음"
	}
	n := names[a.Asker.ID]
	if n == "" {
		n = a.Asker.ID
	}
	return n + "@" + a.Asker.Machine + "/" + a.Asker.CC
}

// names 는 세션 id → 이름이다.
func (f bellFixture) names() map[string]string {
	out := map[string]string{}
	for n, id := range f.id {
		out[id] = n
	}
	return out
}

// launchWorker 는 실제 세션 열기 길(service.OpenSession)로 세션을 연다: claude -p · SDK 작업자는 SessionStart 훅이 attended=false 를
// 싣고(띄움 관측 - 조정 세션이 아니다), MCP · CLI 열기와 다른 하네스는 attended 를 안 싣는다(띄움 관측 없음). 받는 곳은 안 적는다.
func (f bellFixture) launchWorker(t *testing.T, name, project, cc, harness string, attended *bool) string {
	t.Helper()
	res, err := f.s.OpenSession(context.Background(), OpenSessionInput{Project: project, MachineID: "m", Hostname: "m", Worktree: "/w/" + name,
		CCSessionID: cc, Harness: harness, Attended: attended})
	if err != nil {
		t.Fatal(err)
	}
	f.id[name] = res.Session.ID
	return res.Session.ID
}

// 진입 기록의 물은 세션: 조정 세션(그 대화의 띄움 관측)이 쓰면 그 세션, 무인 작업자 · 띄움 관측 없는 세션 · 다른 하네스가 쓰면 카드를 띄운
// 조정 세션, 세션 없는 쓰기 · 원장에 없는 세션은 「없음」. 조정 세션의 하위 작업자(같은 cc 의 다른 워크트리 행 - 띄움 관측 없음)는 그 조정
// 대화다. 이벤트 세션 칸은 원장에 있는 쓴 세션이다. 다시 물으면 새 차례 · 새 물은 세션이다.
func TestHumanTurnEntryRecordsTheAsker(t *testing.T) {
	f := newBellFixture(t)
	var origin string
	if err := f.st.DB().QueryRow(`SELECT dispatched_by FROM item WHERE project = 'p' AND id = 'card'`).Scan(&origin); err != nil {
		t.Fatal(err)
	}
	f.id["origin"] = origin
	no := false
	worker := f.launchWorker(t, "worker", "p", "cc-w", model.HarnessClaude, &no)
	mcp := f.launchWorker(t, "mcp", "p", "cc-x", model.HarnessClaude, nil)
	codex := f.launchWorker(t, "codex", "p", "cc-c", model.HarnessCodex, nil)
	agent, _, err := f.st.OpenSessionAs(context.Background(), "p", "m", "/w/proj-agent", "cc-p", "", model.HarnessClaude, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	f.id["proj-agent"] = agent.ID
	cases := []struct {
		name, project, item, writer string
		want                        string
		eventSess                   string
	}{
		{"조정 세션이 묻는다", "p", "card", f.id["proj"], "proj@m/cc-p", f.id["proj"]},
		{"무인 작업자(claude -p - attended=false)는 띄운 세션으로 접는다", "p", "card", worker, "origin@m/cc-d", worker},
		{"띄움 관측 없는 세션(MCP 열기)도 띄운 세션으로 접는다", "p", "card", mcp, "origin@m/cc-d", mcp},
		{"다른 하네스도 띄운 세션으로 접는다", "p", "card", codex, "origin@m/cc-d", codex},
		{"띄운 세션 없는 카드의 작업자는 「없음」", "q", "card", worker, "없음", worker},
		{"조정 세션의 하위 작업자(같은 cc 의 워크트리 행)는 그 조정 대화", "q", "card", agent.ID, "proj-agent@m/cc-p", agent.ID},
		{"세션 없는 쓰기(보드의 옮기기)는 「없음」", "p", "card", "", "없음", ""},
		{"원장에 없는 세션 id 는 「없음」", "p", "card", "01NOPE00000000000000000000", "없음", ""},
		{"다시 물으면 새 물은 세션", "p", "card", f.id["sub"], "sub@m/cc-s", f.id["sub"]},
	}
	prev := int64(0)
	for _, c := range cases {
		ask(t, f.st, c.project, c.item, c.writer, "owner")
		if got := shown(askedOf(t, f.st, c.project, c.item), f.names()); got != c.want {
			t.Errorf("%s: 물은 세션 = %s, want %s", c.name, got, c.want)
		}
		if got := lastEntrySession(t, f.st, c.project, c.item); got != c.eventSess {
			t.Errorf("%s: 진입 기록의 세션 칸 = %q, want %q", c.name, got, c.eventSess)
		}
		if c.project == "p" {
			turn := turnOf(t, f.st, c.project, c.item)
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
	if got := shown(askedOf(t, f.st, "p", "born-asked"), f.names()); got != "proj@m/cc-p" {
		t.Fatalf("등록으로 든 차례의 물은 세션 = %s", got)
	}
}

// 기기 토큰 쓰기의 물은 세션은 그 토큰의 기계 세션일 때만이다: 다른 기계의 세션 id 를 대면 「없음」이다(띄운 세션으로도 접지 않는다). 같은
// 기계 · 공용 토큰 · 서버 안 호출은 지금 그대로다.
func TestAskerIsBoundToTheTokenMachine(t *testing.T) {
	f := newBellFixture(t)
	device := func(machine string) context.Context {
		return auth.WithPrincipal(context.Background(), auth.Principal{Kind: auth.KindDevice, AccountID: store.OwnerAccountID,
			Role: auth.RoleAdmin, MachineID: machine, DeviceToken: "th-" + machine})
	}
	shared := auth.WithPrincipal(context.Background(), auth.Principal{Kind: auth.KindShared})
	for _, c := range []struct {
		name string
		ctx  context.Context
		want string
	}{
		{"다른 기계의 토큰", device("m2"), "없음"},
		{"그 세션 기계의 토큰", device("m"), "proj@m/cc-p"},
		{"공용 토큰", shared, "proj@m/cc-p"},
	} {
		relabelAs(t, f.st, c.ctx, "p", "card", f.id["proj"], "owner", judge.StatusRunning)
		relabelAs(t, f.st, c.ctx, "p", "card", f.id["proj"], "owner", judge.StatusHuman)
		if got := shown(askedOf(t, f.st, "p", "card"), f.names()); got != c.want {
			t.Errorf("%s: 물은 세션 = %s, want %s", c.name, got, c.want)
		}
	}
}

// 열린 물은 차례의 사다리는 물은 세션 한 칸(①)이다: 만든 · 띄운 세션과 ②~⑤ 로 떨어지지 않고, 물은 대화가 없으면 빈 사다리다. 세 상태가
// 갈린다 - 이 판 앞의 옛 차례(칸 없음)는 예전 사다리, 세션 없는 쓰기가 연 차례(「없음」)는 빈 사다리, 세션이 연 차례는 그 대화. 선점은 차례를
// 끊지 않고, 진행 중(status:running)이 붙으면 사람 꼬리표가 남아도 차례 밖이다. 같은 cc 의 --resume 은 같은 대화이고, rekey(/clear)로 cc 가
// 바뀐 원장 행은 다른 대화다.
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
	const claimed = "1:disp,sub 3:proj 4:root 5:null" // sub 가 선점한 카드의 예전 사다리(선점 세션도 ①)
	steps := []struct {
		name string
		do   func()
		want string
	}{
		{"세션 없는 쓰기가 연 차례 - 물은 세션 「없음」, 빈 사다리", func() { ask(t, f.st, "p", "card", "", "owner") }, ""},
		{"이 판 앞의 옛 차례(물은 세션 칸 없음) - 예전 사다리", func() { legacyTurn(t, f.st, "p", "card") }, legacy},
		{"proj 가 묻는다", func() { ask(t, f.st, "p", "card", f.id["proj"], "owner") }, "1:proj"},
		{"사람이 답했다(human-done)", func() { relabel(t, f.st, "p", "card", "", "", judge.StatusHumanDone) }, "1:proj"},
		{"옛 철자 owner-done", func() { relabel(t, f.st, "p", "card", "", "", "status:owner-done") }, "1:proj"},
		{"답한 뒤 진행 중이 붙었다(human-done + running) - 진행 중, 예전 사다리", func() {
			relabel(t, f.st, "p", "card", f.id["proj"], "", judge.StatusHumanDone, judge.StatusRunning)
		}, legacy},
		{"사람이 맡긴 새 일(human-ask)은 차례 밖", func() { relabel(t, f.st, "p", "card", "", "", judge.StatusHumanAsk) }, legacy},
		{"진행 중은 차례 밖", func() { relabel(t, f.st, "p", "card", f.id["proj"], "", judge.StatusRunning) }, legacy},
		{"sub 가 선점한다 - 차례 밖이면 선점 세션도 ①", func() {
			if _, err := f.st.ClaimItem(context.Background(), "p", "card", f.id["sub"], time.Now()); err != nil {
				t.Fatal(err)
			}
		}, claimed},
		{"선점된 카드에 proj 가 묻는다 - 선점은 차례를 끊지 않는다", func() {
			relabel(t, f.st, "p", "card", f.id["proj"], "owner", judge.StatusHuman)
		}, "1:proj"},
		{"선점된 채 사람이 답했다", func() { relabel(t, f.st, "p", "card", "", "", judge.StatusHumanDone) }, "1:proj"},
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

// 옛 등록 답(legacy)도 물은 세션 제한을 따른다: 옛 보드는 그 답을 사다리 밖 ⑤ 에 덧붙여 울리므로, 제한이면 물은 대화(같은 기계 · cc) 하나만
// 남고 「없음」 · 다른 기계의 물은 세션이면 빈 배열이다. 차례 밖 · 옛 차례는 그대로다.
func TestDoorbellLegacyAnswerFollowsTheAsker(t *testing.T) {
	f := newBellFixture(t)
	q := DoorbellQuery{Project: "p", Item: "card", Legacy: []store.LegacyAsk{{CC: "cc-p", Dir: "/w/proj"}, {CC: "cc-s", Dir: "/w/sub"}}}
	legacyOf := func() string {
		t.Helper()
		got, err := f.s.Doorbell(ownerDevice(), q)
		if err != nil {
			t.Fatal(err)
		}
		if got.Legacy == nil {
			t.Fatal("legacy 는 빈 배열이어야 한다(null 이 아니라)")
		}
		return fmt.Sprint(got.Legacy)
	}
	steps := []struct {
		name string
		do   func()
		want string
	}{
		{"차례 밖", func() {}, "[cc-p cc-s]"},
		{"proj 가 물었다", func() { ask(t, f.st, "p", "card", f.id["proj"], "owner") }, "[cc-p]"},
		{"사람이 답했다", func() { relabel(t, f.st, "p", "card", "", "", judge.StatusHumanDone) }, "[cc-p]"},
		{"물은 대화가 옛 등록에 없다(qq)", func() { ask(t, f.st, "p", "card", f.id["qq"], "owner") }, "[]"},
		{"다른 기계 세션이 물었다", func() { ask(t, f.st, "p", "card", f.id["far"], "owner") }, "[]"},
		{"세션 없는 쓰기가 연 차례", func() { ask(t, f.st, "p", "card", "", "owner") }, "[]"},
		{"이 판 앞의 옛 차례", func() { legacyTurn(t, f.st, "p", "card") }, "[cc-p cc-s]"},
	}
	for _, s := range steps {
		s.do()
		if got := legacyOf(); got != s.want {
			t.Fatalf("%s: legacy = %s, want %s", s.name, got, s.want)
		}
	}
}

// 무인 작업자가 물은 카드는 그 카드를 띄운 조정 세션이 받는다(실제 세션 열기 길 - claude -p 의 SessionStart 가 attended=false 를 싣는다):
// 띄운 원장 행(origin)은 받는 곳이 없고 같은 cc 의 받는 곳(disp - 다른 프로젝트 행)이 ① 이다. 작업자가 다른 세션을 깨우지 않는다(②~⑤ 없음).
func TestDoorbellRouteFoldsAWorkerToItsDispatcher(t *testing.T) {
	f := newBellFixture(t)
	no := false
	ask(t, f.st, "p", "card", f.launchWorker(t, "worker", "p", "cc-w", model.HarnessClaude, &no), "owner")
	got, err := f.s.Doorbell(ownerDevice(), DoorbellQuery{Project: "p", Item: "card"})
	if err != nil || f.ladder(got) != "1:disp" {
		t.Fatalf("작업자가 물은 카드 = %q, %v - 띄운 세션의 대화(disp)만이어야 한다", f.ladder(got), err)
	}
}

// 물은 대화는 띄운 순간의 부모 대화다: 조정 세션이 카드를 띄우고(status:running) 그 뒤 /clear 로 rekey 했으면, 작업자가 물은 답은 rekey 뒤의
// 새 대화가 아니라 띄운 순간의 대화로 간다 - 그 대화가 없으면 빈 사다리다.
func TestAskerIsTheDispatchTimeConversation(t *testing.T) {
	f := newBellFixture(t)
	c := context.Background()
	if err := f.st.AddItem(c, model.Item{Project: "p", ID: "h8", Title: "t", Body: "b", Paths: []string{"x.go"}, CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.SetLabels(c, LabelInput{Project: "p", ItemID: "h8", SessionID: f.id["proj"], Add: []string{judge.StatusRunning}}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.Rekey(c, f.id["proj"], "cc-p-cleared"); err != nil {
		t.Fatal(err)
	}
	no := false
	ask(t, f.st, "p", "h8", f.launchWorker(t, "worker", "p", "cc-w", model.HarnessClaude, &no), "owner")
	if got := shown(askedOf(t, f.st, "p", "h8"), f.names()); got != "proj@m/cc-p" {
		t.Fatalf("물은 세션 = %s, want proj@m/cc-p(띄운 순간의 대화)", got)
	}
	got, err := f.s.Doorbell(ownerDevice(), DoorbellQuery{Project: "p", Item: "h8"})
	if err != nil || f.ladder(got) != "" {
		t.Fatalf("사다리 = %q, %v - rekey 뒤의 새 대화로 가면 안 된다(빈 사다리)", f.ladder(got), err)
	}
}

// 카드를 다른 프로젝트로 옮겨도 그 차례의 물은 세션이 따라간다(이동은 묻기가 아니다). 옮겨 간 프로젝트에 같은 id 로 살다 떠난 옛 카드의
// 진입(다른 물은 세션)은 이 카드의 물은 세션으로 읽히지 않는다 - 이동이 이어 남긴 기록이 경계이고, 그 뒤에 사람 동작이 더 붙어도 경계는 그
// 기록에 남는다. 같은 id 로 다시 만든 카드는 떠난 옛 카드의 물은 세션을 읽지 않는다.
func TestAskerFollowsTheCardAcrossProjects(t *testing.T) {
	f := newBellFixture(t)
	c := context.Background()
	add := func(project, id string, labels ...string) {
		t.Helper()
		if err := f.st.AddItem(c, model.Item{Project: project, ID: id, Title: "t", Body: "b", Paths: []string{"x.go"}, Labels: labels,
			Assignee: "owner", CreatedAt: time.Now()}); err != nil {
			t.Fatal(err)
		}
	}
	move := func(from, id, to string) {
		t.Helper()
		if _, err := f.st.MoveItem(c, store.MoveWrite{Project: from, ItemID: id, To: to}); err != nil {
			t.Fatal(err)
		}
	}
	asked := func(project, id string) string { t.Helper(); return shown(askedOf(t, f.st, project, id), f.names()) }

	// 사람 차례 그대로 옮긴다.
	add("p", "mv")
	ask(t, f.st, "p", "mv", f.id["proj"], "owner")
	move("p", "mv", "q")
	if got := asked("q", "mv"); got != "proj@m/cc-p" {
		t.Fatalf("옮긴 사람 차례의 물은 세션 = %s", got)
	}

	// q 에 같은 id 로 살다 떠난 옛 카드(qq 가 물었다)를 남기고, p 의 같은 id 카드가 답을 받은 채(human-done) q 로 온다.
	add("q", "st")
	ask(t, f.st, "q", "st", f.id["qq"], "owner")
	move("q", "st", "r")
	add("p", "st")
	ask(t, f.st, "p", "st", f.id["proj"], "owner")
	relabel(t, f.st, "p", "st", "", "", judge.StatusHumanDone)
	move("p", "st", "q")
	if got := asked("q", "st"); got != "proj@m/cc-p" {
		t.Fatalf("옛 카드 진입이 남은 프로젝트로 옮긴 답한 카드의 물은 세션 = %s(옛 카드의 qq 가 아니다)", got)
	}
	// 옮긴 뒤 사람 동작이 더 붙어도(옛 길의 했어) 경계는 이어 남긴 기록이다.
	if err := f.st.Tx(c, func(tx *store.Tx) error { return tx.RecordHumanAct("q", "st", "", board.ActDone) }); err != nil {
		t.Fatal(err)
	}
	if got := asked("q", "st"); got != "proj@m/cc-p" {
		t.Fatalf("옮긴 뒤 동작이 붙은 카드의 물은 세션 = %s", got)
	}

	// 세션 없는 쓰기가 연 차례를 옮기면 「없음」이 따라간다(옛 카드의 물은 세션이 새어 들지 않는다).
	add("q", "st2")
	ask(t, f.st, "q", "st2", f.id["qq"], "owner")
	move("q", "st2", "r")
	add("p", "st2")
	ask(t, f.st, "p", "st2", "", "owner")
	relabel(t, f.st, "p", "st2", "", "", judge.StatusHumanDone)
	move("p", "st2", "q")
	if got := asked("q", "st2"); got != "없음" {
		t.Fatalf("세션 없는 쓰기가 연 차례를 옮긴 뒤 = %s", got)
	}

	// 같은 id 로 다시 만든 카드(사람 차례를 거치지 않은 human-done)는 떠난 옛 카드의 물은 세션을 읽지 않는다.
	add("q", "re")
	ask(t, f.st, "q", "re", f.id["qq"], "owner")
	move("q", "re", "r")
	time.Sleep(2 * time.Millisecond) // 생성 시각이 옛 진입보다 뒤여야 한다(마이크로초 해상도)
	add("q", "re", judge.StatusHumanDone)
	if got := asked("q", "re"); got != "예전" {
		t.Fatalf("다시 만든 카드의 물은 세션 = %s, 옛 카드의 것을 읽으면 안 된다", got)
	}
}

// 제한 차례의 후보는 물은 대화 하나만 읽는다: 그 프로젝트에 받는 곳이 상한(store.DoorbellCandidateMax)보다 많아도 물은 대화가 살아 있으면
// 그 한 칸이다(무관한 후보가 상한을 채워 읽기가 실패하지 않는다). 제한이 없으면 지금처럼 상한을 넘는 것이 오류다.
func TestRestrictedLadderReadsOnlyTheAskedConversation(t *testing.T) {
	f := newBellFixture(t)
	c := context.Background()
	yes := true
	for i := range store.DoorbellCandidateMax {
		sess, _, err := f.st.OpenSessionAs(c, "p", "m", fmt.Sprintf("/w/bulk%03d", i), fmt.Sprintf("cc-bulk%03d", i), "", model.HarnessClaude,
			time.Time{})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.st.PutInbox(c, sess.ID, fmt.Sprintf("/s/bulk%03d", i), "default", store.LaunchObs{Observed: true, Rel: strp(""),
			Attended: &yes}, time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	read := func() (string, error) {
		got, err := f.s.Doorbell(ownerDevice(), DoorbellQuery{Project: "p", Item: "card"})
		return f.ladder(got), err
	}
	if got, err := read(); err == nil {
		t.Fatalf("차례 밖 카드 = %q - 상한을 넘으면 오류여야 한다(이 시험의 전제)", got)
	}
	ask(t, f.st, "p", "card", f.id["proj"], "owner")
	if got, err := read(); err != nil || got != "1:proj" {
		t.Fatalf("물은 차례 = %q, %v - 물은 대화 하나만 읽어야 한다", got, err)
	}
	var preview string
	if err := f.st.ReadTx(c, func(r store.Reader) error {
		card, keys, err := cardSessionsIn(c, r, "p", "card")
		if err != nil {
			return err
		}
		in, _, err := f.s.ladderRead(c, r, "p", card, keys)
		if err != nil {
			return err
		}
		for _, rg := range judge.DoorbellLadder(in) {
			for _, s := range rg.Sessions {
				preview += fmt.Sprintf("%d:%s", rg.Rung, f.names()[s.SessionID])
			}
		}
		return nil
	}); err != nil || preview != "1:proj" {
		t.Fatalf("카드 상세의 알림이 갈 칸 = %q, %v", preview, err)
	}
}

// 두 초인종(옛 보드의 카드별 받는 곳 읽기 · 원장 초인종 계획)과 카드 상세의 「알림이 갈 칸」은 같은 판정 하나를 쓴다: 물은 세션이 서면
// 셋이 함께 그 한 칸으로 바뀐다. 계획의 후보도 물은 대화 하나만 읽는다.
func TestBothDoorbellsFollowTheAsker(t *testing.T) {
	f := newPlanFixture(t)
	f.put(t, planRun1, 0, 0, 1, map[string]int64{f.sb1: 1, f.sb2: 1})
	for _, id := range []string{f.sb1, f.sb2} {
		if _, err := f.st.PutInbox(ctx(), id, "/tmp/sock-"+f.names[id], "socket", store.LaunchObs{}, f.clk.now()); err != nil {
			t.Fatal(err)
		}
	}
	read := func() (preview, plan, cands []string) {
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
			cs, err := f.s.deviceLadder(ctx(), r, "p", "d", "bob", f.clk.now(), nil, &pin)
			if err != nil {
				return err
			}
			plan = shape(pin.Ladder)
			cands = []string{}
			for _, c := range cs {
				cands = append(cands, f.names[c.Session.ID])
			}
			slices.Sort(cands)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		return preview, plan, cands
	}
	if preview, plan, cands := read(); !slices.Equal(plan, []string{"card:sb1", "project_all:sb2"}) || !slices.Equal(preview, plan) ||
		!slices.Equal(cands, []string{"sb1", "sb2"}) {
		t.Fatalf("이 판 앞의 옛 차례 - 계획 %v · 미리보기 %v · 후보 %v", plan, preview, cands)
	}
	markLaunched(t, f.st, f.sb2)
	ask(t, f.st, "p", "d", f.sb2, "alice")
	if preview, plan, cands := read(); !slices.Equal(plan, []string{"card:sb2"}) || !slices.Equal(preview, plan) ||
		!slices.Equal(cands, []string{"sb2"}) {
		t.Fatalf("sb2 가 물은 차례 - 계획 %v · 미리보기 %v · 후보 %v, 계획 · 미리보기 [card:sb2] · 후보 [sb2] 여야 한다", plan, preview, cands)
	}
}

// 물은 대화로 고른 원장 시도는 그 대화의 cc 를 박는다: 고른 뒤 그 세션 행이 /clear 로 rekey 돼도 기기가 받는 시도의 cc 는 고른 대화다(기기는
// 지금 등록의 cc 와 다르면 보내지 않는다 - cc_mismatch). 제한 없는 사다리의 시도는 지금 세션 행의 cc 를 따른다(지금 동작).
func TestLedgerAttemptPinsTheAskedConversation(t *testing.T) {
	f := newPlanFixture(t)
	f.put(t, planRun1, 0, 0, 1, map[string]int64{f.sb1: 1, f.sb2: 1})
	f.settle()
	markLaunched(t, f.st, f.sb2)
	ask(t, f.st, "p", "d", f.sb2, "alice")
	alice := asAccount("alice", auth.RoleMember)
	if _, err := actResult(f.s.HumanAct(ledger(alice), choose("d", "A", f.seen(t, "d")))); err != nil {
		t.Fatal(err)
	}
	n := f.lastNotification(t)
	f.settle()
	if got, want := f.attempts(t, n), []string{"1/1/sb2/1//"}; !slices.Equal(got, want) {
		t.Fatalf("물은 차례의 시도 %v, want %v", got, want)
	}
	// 옛 차례 카드(d2)의 시도는 대화를 박지 않는다.
	if _, err := actResult(f.s.HumanAct(ledger(alice), choose("d2", "A", f.seen(t, "d2")))); err != nil {
		t.Fatal(err)
	}
	n2 := f.lastNotification(t)
	f.settle()
	if got := f.attempts(t, n2); len(got) == 0 {
		t.Fatalf("옛 차례 카드의 시도 %v", got)
	}
	for _, id := range []string{f.sb1, f.sb2} {
		if _, err := f.st.Rekey(ctx(), id, f.names[id]+"-cleared"); err != nil {
			t.Fatal(err)
		}
	}
	page, err := f.s.DeviceAttempts(ledger(bobDevice()), DeviceAttemptsAsk{Agent: planAgent, Gen: 1})
	if err != nil {
		t.Fatal(err)
	}
	got := map[int64][]string{}
	for _, a := range page.Attempts {
		got[a.Notification] = append(got[a.Notification], f.names[a.Session]+"/"+a.CC)
	}
	if !slices.Equal(got[n], []string{"sb2/ccb2"}) {
		t.Fatalf("물은 차례 시도의 대화 = %v, want [sb2/ccb2](고른 대화 - rekey 뒤의 cc 가 아니다) - %v", got[n], got)
	}
	if len(got[n2]) == 0 {
		t.Fatalf("옛 차례 시도가 없다 - %v", got)
	}
	for _, a := range got[n2] {
		if name, _, _ := strings.Cut(a, "/"); a != name+"/"+name+"-cleared" {
			t.Fatalf("옛 차례 시도의 대화 = %v - 지금 세션 행의 cc 여야 한다", got[n2])
		}
	}
}

// 알림은 그 알림이 난 차례에 묶인다: 그 차례가 끝나면(다른 세션이 다시 물음 · 진행 중) 그 알림의 planned 를 turn_ended 로 끝내고 더 울리지
// 않는다 - 낡은 답이 새 물은 세션이나 예전 사다리로 가지 않는다. 카드를 옮겨도 같은 차례라 그대로 울린다.
func TestStaleAnswerStopsRinging(t *testing.T) {
	f := newPlanFixture(t)
	f.put(t, planRun1, 0, 0, 1, map[string]int64{f.sb1: 1, f.sb2: 1})
	f.settle()
	markLaunched(t, f.st, f.sb1)
	markLaunched(t, f.st, f.sb2)
	alice := asAccount("alice", auth.RoleMember)
	answer := func(item string) int64 {
		t.Helper()
		ask(t, f.st, "p", item, f.sb2, "alice")
		if _, err := actResult(f.s.HumanAct(ledger(alice), choose(item, "A", f.seen(t, item)))); err != nil {
			t.Fatal(err)
		}
		n := f.lastNotification(t)
		f.settle()
		if got, want := f.attempts(t, n), []string{"1/1/sb2/1//"}; !slices.Equal(got, want) {
			t.Fatalf("%s 의 시도 %v, want %v", item, got, want)
		}
		return n
	}
	sweep := func() { f.p.sweep(ctx()); f.settle() }

	// 다른 세션(sb1)이 다시 묻는다.
	n := answer("d")
	ask(t, f.st, "p", "d", f.sb1, "alice")
	sweep()
	if got, want := f.attempts(t, n), []string{"1/1/sb2/1/expired/turn_ended"}; !slices.Equal(got, want) {
		t.Fatalf("다시 물은 뒤 낡은 알림의 시도 %v, want %v", got, want)
	}
	// 진행 중이 된다.
	n2 := answer("d2")
	relabel(t, f.st, "p", "d2", f.sb2, "", judge.StatusHumanDone, judge.StatusRunning)
	sweep()
	if got, want := f.attempts(t, n2), []string{"1/1/sb2/1/expired/turn_ended"}; !slices.Equal(got, want) {
		t.Fatalf("진행 중이 된 뒤 낡은 알림의 시도 %v, want %v", got, want)
	}
	// 옮겨도 같은 차례다.
	if err := f.st.UpsertProject(ctx(), model.Project{ID: "q", Path: "/q", DefaultBranch: "main"}); err != nil {
		t.Fatal(err)
	}
	addActItem(t, f.humanFixture, "d3")
	rawExec(t, f.st, `UPDATE item SET created_by = 'bob' WHERE project = 'p' AND id = 'd3'`)
	n3 := answer("d3")
	if _, err := f.st.MoveItem(ctx(), store.MoveWrite{Project: "p", ItemID: "d3", To: "q"}); err != nil {
		t.Fatal(err)
	}
	sweep()
	if got, want := f.attempts(t, n3), []string{"1/1/sb2/1//"}; !slices.Equal(got, want) {
		t.Fatalf("옮긴 카드의 알림 시도 %v, want %v(같은 차례 - 멈추지 않는다)", got, want)
	}
}
