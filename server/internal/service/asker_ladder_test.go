package service

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/store"
)

// 물은 대화 사다리(진입): 쓴 대화 → 같은 카드 앞 차례의 물은 대화 → 띄운 대화 → 만든 대화. 대기열 사다리(pick)는 쓴 대화 → 띄운 대화
// 그대로다. 원장에서 잰다 - 만든 대화의 고정(item.created_cc) · 후속의 띄운 대화 물려받기 · 고정 cc 의 관측으로 자격.

// createdCCOf 는 카드의 만든 대화 칸이다(NULL 이면 빈 글).
func createdCCOf(t *testing.T, st *store.Store, project, item string) string {
	t.Helper()
	var cc *string
	if err := st.DB().QueryRow(`SELECT created_cc FROM item WHERE project = $1 AND id = $2`, project, item).Scan(&cc); err != nil {
		t.Fatal(err)
	}
	if cc == nil {
		return ""
	}
	return *cc
}

// relaunch 는 세션 행 id 를 cc 로 rekey 하고(/clear) 새 cc 의 띄움 관측(attended)을 남긴다(/clear 의 SessionStart).
func relaunch(t *testing.T, st *store.Store, id, cc string, attended bool) {
	t.Helper()
	if _, err := st.Rekey(context.Background(), id, cc); err != nil {
		t.Fatal(err)
	}
	if err := st.Tx(context.Background(), func(tx *store.Tx) error { return tx.MarkLaunched(id, nil, attended, time.Now()) }); err != nil {
		t.Fatal(err)
	}
}

// 사건 재현: 래퍼로 띄운 사람 세션(사람 손으로 판정돼 attended=true 로 관측된 조정 대화)이 결정 카드를 만들고, 소유자가 보드에서 사람 차례로
// 옮겼다(세션 없는 쓰기). 그 차례의 물은 대화는 「없음」이 아니라 카드를 만든 대화다 - 만든 순간의 cc 가 카드에 고정된다. 같은 카드
// 꼴을 다른 기계의 기기 토큰이 그 세션 id 로 들이면(결박할 수 없는 쓰기) 사다리 전체가 「없음」이다 - 두 꼴이 다른 값이다.
func TestBoardMoveOfAWrapperCardGoesToItsCreator(t *testing.T) {
	f := newBellFixture(t)
	f.coord(t, "maker", "q", "m", "cc-k", strp(""))
	maker := f.id["maker"]
	for _, id := range []string{"dec", "dec-far"} {
		if _, err := f.s.AddItem(ctx(), AddItemInput{Project: "q", SessionID: maker, ID: id, Title: "고를 일", Body: "b"}); err != nil {
			t.Fatal(err)
		}
		if got := createdCCOf(t, f.st, "q", id); got != "cc-k" {
			t.Fatalf("%s 의 만든 대화 칸 = %q, want cc-k", id, got)
		}
	}
	if _, err := f.s.SetLabels(ctx(), LabelInput{Project: "q", ItemID: "dec", Add: []string{judge.StatusHuman}}); err != nil {
		t.Fatal(err)
	}
	if got := shown(askedOf(t, f.st, "q", "dec"), f.names()); got != "maker@m/cc-k" {
		t.Fatalf("보드 옮기기로 든 차례의 물은 대화 = %s, want maker@m/cc-k", got)
	}
	if got := lastEntrySession(t, f.st, "q", "dec"); got != "" {
		t.Fatalf("진입 기록의 세션 칸 = %q - 세션 없는 쓰기다", got)
	}
	far := auth.WithPrincipal(context.Background(), auth.Principal{Kind: auth.KindDevice, AccountID: store.OwnerAccountID,
		Role: auth.RoleAdmin, MachineID: "m2", DeviceToken: "th-m2"})
	relabelAs(t, f.st, far, "q", "dec-far", maker, "owner", judge.StatusHuman)
	if got := shown(askedOf(t, f.st, "q", "dec-far"), f.names()); got != "없음" {
		t.Fatalf("다른 기계 기기 토큰 쓰기의 물은 대화 = %s, want 없음", got)
	}

	// 같은 cc 의 다른 원장 행(재개 · 다른 워크트리)은 같은 대화다: 수신함 몫이 그 대화의 것이고 pick 이 지난다.
	resumed, _, err := f.st.OpenSessionAs(ctx(), "q", "m", "/w/maker-resume", "cc-k", "", model.HarnessClaude, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	key := model.ItemRef{Project: "q", Item: "dec"}
	var gates map[model.ItemRef]store.CardGate
	if err := f.st.ReadTx(ctx(), func(r store.Reader) error {
		var err error
		gates, err = store.AskerGatesIn(ctx(), r, judge.GatePick, []model.ItemRef{key},
			judge.GateWriter{Conv: &judge.CardSession{ID: resumed.ID, Machine: "m", CC: "cc-k"}}, "", time.Now())
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if sh := judge.InboxShare(gates[key].Verdict); sh != judge.ShareMine {
		t.Fatalf("재개 행의 수신함 몫 = %v(%+v), want 이 대화 몫", sh, gates[key].Verdict)
	}
	if _, err := f.s.Pick(ctx(), PickInput{Project: "q", SessionID: resumed.ID, ItemID: "dec"}); err != nil {
		t.Fatalf("재개 행의 pick: %v", err)
	}
}

// 앞 차례 잇기: 물은 차례를 사람이 다른 조정 대화로 넘긴 뒤 답하고, 보드가 그 카드를 다시 사람 차례에 들이면(정정 · 재진입) 새 차례의
// 물은 대화는 넘겨받은 대화다 - 띄운 대화 · 만든 대화로 다시 계산하지 않는다. 다시 띄움 없이 무인 작업자가 같은 물음을 정정해도 넘겨받은
// 대화다(띄운 대화로 되돌아가지 않는다). 다른 대화가 카드를 실제로 다시 띄운 뒤의 작업자 물음은 앞 차례가 아니라 다시 띄운 대화가 받는다.
func TestReentryKeepsTheHandedAsker(t *testing.T) {
	f := newBellFixture(t)
	ask(t, f.st, "p", "card", f.id["proj"], "owner")
	if err := f.st.Tx(ctx(), func(tx *store.Tx) error {
		open, err := tx.AskedTurn("p", "card")
		if err != nil {
			return err
		}
		_, err = tx.HandAsker(store.HandoffWrite{Project: "p", Item: "card", From: open,
			To: judge.CardSession{ID: f.id["sub"], Machine: "m", CC: "cc-s"}, Via: judge.HandedBoard, By: "owner"})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if got := shown(askedOf(t, f.st, "p", "card"), f.names()); got != "sub@m/cc-s" {
		t.Fatalf("전제: 넘긴 뒤 물은 대화 = %s", got)
	}
	no := false
	worker := f.launchWorker(t, "worker", "p", "cc-w", model.HarnessClaude, &no)
	relabel(t, f.st, "p", "card", "", "", judge.StatusHumanDone)
	relabel(t, f.st, "p", "card", worker, "owner", judge.StatusHuman) // 넘기기 바로 뒤 다시 띄움 없는 작업자 정정(앞 차례를 정한 기록이 넘기기)
	if got := shown(askedOf(t, f.st, "p", "card"), f.names()); got != "sub@m/cc-s" {
		t.Fatalf("넘기기 뒤 작업자 정정의 물은 대화 = %s, want 넘겨받은 sub@m/cc-s(넘기기가 실은 띄움 표지가 그대로다)", got)
	}
	relabel(t, f.st, "p", "card", "", "", judge.StatusHumanDone)
	relabel(t, f.st, "p", "card", "", "owner", judge.StatusHuman) // 보드 정정
	if got := shown(askedOf(t, f.st, "p", "card"), f.names()); got != "sub@m/cc-s" {
		t.Fatalf("보드 재진입의 물은 대화 = %s, want 넘겨받은 sub@m/cc-s(띄운 disp 가 아니라)", got)
	}
	relabel(t, f.st, "p", "card", "", "", judge.StatusHumanDone)
	relabel(t, f.st, "p", "card", worker, "owner", judge.StatusHuman) // 다시 띄움 없는 작업자 정정
	if got := shown(askedOf(t, f.st, "p", "card"), f.names()); got != "sub@m/cc-s" {
		t.Fatalf("넘기기 뒤 다시 띄움 없는 작업자 정정의 물은 대화 = %s, want 넘겨받은 sub@m/cc-s(띄운 대화로 되돌아가지 않는다)", got)
	}
	relabel(t, f.st, "p", "card", "", "", judge.StatusHumanDone)
	var origin string
	if err := f.st.DB().QueryRow(`SELECT dispatched_by FROM item WHERE project = 'p' AND id = 'card'`).Scan(&origin); err != nil {
		t.Fatal(err)
	}
	if err := f.st.Tx(ctx(), func(tx *store.Tx) error { // 처음 띄운 대화 자신이 같은 cc 로 카드를 다시 띄운다(새 작업자)
		return tx.SetLabels("p", "card", origin, store.LabelWrite{Labels: []string{judge.StatusRunning}, DispatchedBy: strp(origin)})
	}); err != nil {
		t.Fatal(err)
	}
	relabel(t, f.st, "p", "card", worker, "owner", judge.StatusHuman)
	if got := askedOf(t, f.st, "p", "card"); got.Asker == nil || got.Asker.ID != origin || got.Asker.CC != "cc-d" {
		t.Fatalf("같은 대화가 다시 띄운 카드의 작업자 물음 = %s, want 다시 띄운 origin/cc-d(띄운 쌍이 같아도 다시 띄움이다)", shown(got, f.names()))
	}
	relabel(t, f.st, "p", "card", "", "", judge.StatusHumanDone)
	if err := f.st.Tx(ctx(), func(tx *store.Tx) error { // root 가 카드를 다시 띄운다(status:running 을 새로 단다)
		return tx.SetLabels("p", "card", f.id["root"], store.LabelWrite{Labels: []string{judge.StatusRunning}, DispatchedBy: strp(f.id["root"])})
	}); err != nil {
		t.Fatal(err)
	}
	relabel(t, f.st, "p", "card", worker, "owner", judge.StatusHuman)
	if got := shown(askedOf(t, f.st, "p", "card"), f.names()); got != "root@m/cc-r" {
		t.Fatalf("다시 띄운 카드의 작업자 물음 = %s, want 다시 띄운 root@m/cc-r(앞 차례 sub 가 아니라)", got)
	}
}

// 독립 cc 무인 작업자의 후속: 쓴 대화 · 만든 대화가 모두 작업자라도 후속은 원래 카드를 띄운 대화(띄운 세션 · 띄운 순간의 cc)를 그대로
// 물려받는다(item.inherited_by · inherited_cc) - 그 뒤 띄운 세션이 /clear 로 rekey 돼도 물려받은 cc 는 원래 카드의 것이다. 띄운 세션 칸
// (dispatched_by)은 안 건드린다(띄우지 않은 후속). 작업자가 그 후속을 사람 차례로 들이면 물은 대화는 원래 카드를 띄운 대화다.
func TestFollowupInheritsTheDispatchingConversation(t *testing.T) {
	f := newBellFixture(t)
	proj := f.id["proj"]
	if err := f.st.AddItem(ctx(), model.Item{Project: "p", ID: "w1", Title: "t", Body: "b", DispatchedBy: proj, CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	no := false
	worker := f.launchWorker(t, "worker", "p", "cc-w", model.HarnessClaude, &no)
	if _, err := f.s.Pick(ctx(), PickInput{Project: "p", SessionID: worker, ItemID: "w1"}); err != nil {
		t.Fatal(err)
	}
	relaunch(t, f.st, proj, "cc-p2", true) // 원래 카드를 띄운 대화가 그 사이 /clear - 후속은 띄운 순간의 cc 를 물려받는다
	if _, err := f.s.Finish(ctx(), FinishInput{Project: "p", SessionID: worker, ItemID: "w1", Outcome: model.ItemDone, Title: "t", Body: "끝",
		Followups: []FollowupInput{{ID: "w1-next", Title: "다음", Body: "고를 일"}}}); err != nil {
		t.Fatal(err)
	}
	var disp, by, cc, made string
	if err := f.st.DB().QueryRow(`SELECT COALESCE(dispatched_by, ''), COALESCE(inherited_by, ''), COALESCE(inherited_cc, ''),
		COALESCE(created_cc, '') FROM item WHERE project = 'p' AND id = 'w1-next'`).Scan(&disp, &by, &cc, &made); err != nil {
		t.Fatal(err)
	}
	if disp != "" || by != proj || cc != "cc-p" || made != "cc-w" {
		t.Fatalf("후속의 띄운 세션 %q · 물려받은 띄운 대화 %s/%s · 만든 대화 %s, want 없음 · proj/cc-p · cc-w", disp, f.names()[by], cc, made)
	}
	relabel(t, f.st, "p", "w1-next", worker, "owner", judge.StatusHuman)
	if got := shown(askedOf(t, f.st, "p", "w1-next"), f.names()); got != "proj@m/cc-p" {
		t.Fatalf("작업자가 들인 후속의 물은 대화 = %s, want 원래 카드를 띄운 proj@m/cc-p", got)
	}
}

// 자격은 고정 cc 의 관측으로 잰다: 카드를 만든 뒤 만든 세션 행이 /clear 로 rekey 되고 새 cc 의 관측이 반대로 나도, 만든 대화 칸의 자격은
// 만든 순간 cc 의 관측이다 - 옛 cc 가 조정 대화였으면 그 대화가 받고(새 cc 가 무인이어도), 옛 cc 가 무인이었으면 없음이다(새 cc 가 조정
// 대화여도).
func TestCreatorRungJudgesThePinnedCC(t *testing.T) {
	f := newBellFixture(t)
	f.coord(t, "maker", "q", "m", "cc-k", strp(""))
	no := false
	flip := f.launchWorker(t, "flip", "q", "cc-f1", model.HarnessClaude, &no)
	for _, c := range []struct{ item, sess string }{{"pin-coord", f.id["maker"]}, {"pin-worker", flip}} {
		if err := f.st.AddItem(ctx(), model.Item{Project: "q", ID: c.item, Title: "t", Body: "b", CreatedSession: c.sess,
			CreatedAt: time.Now()}); err != nil {
			t.Fatal(err)
		}
	}
	relaunch(t, f.st, f.id["maker"], "cc-k2", false)
	relaunch(t, f.st, flip, "cc-f2", true)
	for _, c := range []struct{ item, want string }{{"pin-coord", "maker@m/cc-k"}, {"pin-worker", "없음"}} {
		relabel(t, f.st, "q", c.item, "", "owner", judge.StatusHuman)
		if got := shown(askedOf(t, f.st, "q", c.item), f.names()); got != c.want {
			t.Errorf("%s: 물은 대화 = %s, want %s", c.item, got, c.want)
		}
	}
}

// 대기열 사다리는 진입 사다리의 새 칸(앞 차례 · 만든 대화)을 안 쓴다: 카드를 만든 대화가 조정 대화여도, 띄운 대화가 없는 카드를 무인 작업자 ·
// 세션 없는 부름이 대기열에서 집는다면의 받을 대화는 없다(지금 그대로) - 이미 대기열에 있는 답을 누가 집을 수 있는지가 바뀌지 않는다. 같은
// 카드의 진입 사다리는 만든 대화를 고른다(두 사다리가 다른 값).
func TestQueueTargetIgnoresTheEntryOnlyRungs(t *testing.T) {
	f := newBellFixture(t)
	f.coord(t, "maker", "q", "m", "cc-k", strp(""))
	if err := f.st.AddItem(ctx(), model.Item{Project: "q", ID: "queued", Title: "t", Body: "b", CreatedSession: f.id["maker"],
		CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	no := false
	worker := f.launchWorker(t, "worker", "q", "cc-w", model.HarnessClaude, &no)
	relabel(t, f.st, "q", "queued", worker, "owner", judge.StatusHuman)
	if got := shown(askedOf(t, f.st, "q", "queued"), f.names()); got != "maker@m/cc-k" {
		t.Fatalf("진입 사다리의 물은 대화 = %s, want 만든 대화 maker@m/cc-k", got)
	}
	for _, writer := range []string{worker, ""} {
		var row *store.HandoffTargetRow
		if err := f.st.Tx(ctx(), func(tx *store.Tx) error {
			var err error
			row, err = tx.QueueTarget("q", "queued", writer)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if row != nil {
			t.Errorf("쓴 세션 %q 의 대기열 받을 대화 = %s - 만든 대화 칸이 대기열 자격으로 샜다", f.names()[writer], f.names()[row.Target.Session.ID])
		}
	}
}

// 물려받기는 사슬로 잇는다: A 가 띄운 원본에서 무인 작업자가 후속 F 를 만들고, F 를 따로 띄우지 않고 집어 결정 후속 G 를 만들면 G 도 A(띄운
// 순간의 cc)를 물려받고 사람 차례 진입의 물은 대화가 A 다. 띄운 순간의 cc 를 모르는 옛 띄움(dispatched_cc NULL)은 고정 주소가 아니라 물려주지
// 않는다 - 물려주면 그 세션 행의 지금 cc 로 지어져 띄운 적 없는 대화가 받는다.
func TestFollowupInheritanceChains(t *testing.T) {
	f := newBellFixture(t)
	proj := f.id["proj"]
	if err := f.st.AddItem(ctx(), model.Item{Project: "p", ID: "w1", Title: "t", Body: "b", DispatchedBy: proj, CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	no := false
	worker := f.launchWorker(t, "worker", "p", "cc-w", model.HarnessClaude, &no)
	finish := func(item, next string) {
		t.Helper()
		if _, err := f.s.Pick(ctx(), PickInput{Project: "p", SessionID: worker, ItemID: item}); err != nil {
			t.Fatal(err)
		}
		if _, err := f.s.Finish(ctx(), FinishInput{Project: "p", SessionID: worker, ItemID: item, Outcome: model.ItemDone, Title: "t", Body: "끝",
			Followups: []FollowupInput{{ID: next, Title: "다음", Body: "고를 일"}}}); err != nil {
			t.Fatal(err)
		}
	}
	inherited := func(item string) string {
		t.Helper()
		var by, cc string
		if err := f.st.DB().QueryRow(`SELECT COALESCE(inherited_by, ''), COALESCE(inherited_cc, '') FROM item WHERE project = 'p' AND id = $1`,
			item).Scan(&by, &cc); err != nil {
			t.Fatal(err)
		}
		if by == "" {
			return "없음"
		}
		return f.names()[by] + "/" + cc
	}
	finish("w1", "f")
	finish("f", "g")
	relaunch(t, f.st, proj, "cc-p2", true) // 원본을 띄운 대화가 그 사이 /clear - 사슬은 띄운 순간의 cc 다
	for _, id := range []string{"f", "g"} {
		if got := inherited(id); got != "proj/cc-p" {
			t.Errorf("%s 가 물려받은 띄운 대화 = %s, want proj/cc-p(사슬)", id, got)
		}
	}
	relabel(t, f.st, "p", "g", worker, "owner", judge.StatusHuman)
	if got := shown(askedOf(t, f.st, "p", "g"), f.names()); got != "proj@m/cc-p" {
		t.Fatalf("사슬 끝 후속의 물은 대화 = %s, want 원본을 띄운 proj@m/cc-p", got)
	}

	if err := f.st.AddItem(ctx(), model.Item{Project: "p", ID: "old", Title: "t", Body: "b", CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	rawExec(t, f.st, `UPDATE item SET dispatched_by = '`+proj+`', dispatched_cc = NULL WHERE project = 'p' AND id = 'old'`) // 증분 035 앞의 띄움
	finish("old", "old-next")
	if got := inherited("old-next"); got != "없음" {
		t.Fatalf("cc 없는 옛 띄움의 후속이 물려받은 띄운 대화 = %s, want 없음", got)
	}
}

// 후속이 물려받을 띄운 대화는 실제로 만들 후속이 있을 때만 읽는다: 그 읽기가 닿는 칸(item.inherited_cc)을 치워 두면 후속 없는 마무리는 서고,
// 후속을 만드는 마무리는 그 읽기에서 실패한다(시험이 그 읽기에 닿는다).
func TestFinishReadsTheHeritableDispatchOnlyForNewFollowups(t *testing.T) {
	f := newBellFixture(t)
	no := false
	worker := f.launchWorker(t, "worker", "p", "cc-w", model.HarnessClaude, &no)
	for _, id := range []string{"plain", "with"} {
		if err := f.st.AddItem(ctx(), model.Item{Project: "p", ID: id, Title: "t", Body: "b", DispatchedBy: f.id["proj"], CreatedAt: time.Now()}); err != nil {
			t.Fatal(err)
		}
		if _, err := f.s.Pick(ctx(), PickInput{Project: "p", SessionID: worker, ItemID: id}); err != nil {
			t.Fatal(err)
		}
	}
	rawExec(t, f.st, `ALTER TABLE item RENAME COLUMN inherited_cc TO inherited_cc_away`)
	defer rawExec(t, f.st, `ALTER TABLE item RENAME COLUMN inherited_cc_away TO inherited_cc`)
	if _, err := f.s.Finish(ctx(), FinishInput{Project: "p", SessionID: worker, ItemID: "plain", Outcome: model.ItemDone, Title: "t",
		Body: "끝"}); err != nil {
		t.Fatalf("후속 없는 마무리가 물려받을 띄운 대화를 읽었다: %v", err)
	}
	_, err := f.s.Finish(ctx(), FinishInput{Project: "p", SessionID: worker, ItemID: "with", Outcome: model.ItemDone, Title: "t", Body: "끝",
		Followups: []FollowupInput{{ID: "with-next", Title: "다음", Body: "b"}}})
	if err == nil || !strings.Contains(err.Error(), "inherited_cc") {
		t.Fatalf("후속을 만드는 마무리 = %v, want 물려받을 띄운 대화 읽기의 실패(inherited_cc)", err)
	}
}

// 이동한 카드도 앞 차례 칸이 같은 규칙이다: 넘긴 차례를 다른 프로젝트로 옮긴 뒤(이동이 이어 남긴 기록이 앞 차례를 정한다) 다시 띄움 없는 작업자
// 정정은 넘겨받은 대화가 받는다 - 이동은 카드의 띄움 표지를 그대로 옮긴다.
func TestMovedHandedTurnKeepsThePreviousAsker(t *testing.T) {
	f := newBellFixture(t)
	ask(t, f.st, "p", "card", f.id["proj"], "owner")
	if err := f.st.Tx(ctx(), func(tx *store.Tx) error {
		open, err := tx.AskedTurn("p", "card")
		if err != nil {
			return err
		}
		_, err = tx.HandAsker(store.HandoffWrite{Project: "p", Item: "card", From: open,
			To: judge.CardSession{ID: f.id["sub"], Machine: "m", CC: "cc-s"}, Via: judge.HandedBoard, By: "owner"})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.MoveItem(ctx(), store.MoveWrite{Project: "p", ItemID: "card", To: "r"}); err != nil {
		t.Fatal(err)
	}
	if got := shown(askedOf(t, f.st, "r", "card"), f.names()); got != "sub@m/cc-s" {
		t.Fatalf("전제: 옮긴 차례의 물은 대화 = %s", got)
	}
	no := false
	worker := f.launchWorker(t, "worker", "r", "cc-w", model.HarnessClaude, &no)
	relabel(t, f.st, "r", "card", "", "", judge.StatusHumanDone)
	relabel(t, f.st, "r", "card", worker, "owner", judge.StatusHuman)
	if got := shown(askedOf(t, f.st, "r", "card"), f.names()); got != "sub@m/cc-s" {
		t.Fatalf("이동 뒤 다시 띄움 없는 작업자 정정의 물은 대화 = %s, want 넘겨받은 sub@m/cc-s", got)
	}
}
