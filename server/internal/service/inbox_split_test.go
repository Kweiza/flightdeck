package service

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/board"
	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/store"
)

// 가른 수신함(for_cc): 부른 대화가 그 카드를 pick 한다면의 관문 판정으로 카드마다 몫을 정하고, 세 목록(돌아온 카드 · 지금 열린 차례에 묶인
// 알림 · 그 카드의 사람 노트)에 같은 몫을 건다. 남의 몫은 숨기고 수만 세고, 받을 세션 없음은 묶음으로 낸다. 몫을 먼저 가른 뒤 표시 상한을
// 건다. 조회는 원장을 쓰지 않는다.

// humanDone 은 보드의 「했어」다(HumanAct - 사람 상태 human-done · 사람 노트 · 그 차례에 묶인 알림을 한 Tx 에 쓴다).
func (f *gateFixture) humanDone(t *testing.T, project, id string) {
	t.Helper()
	shown, err := f.s.ShowItem(ctx(), ShowInput{Project: project, ItemID: id})
	if err != nil || shown.View == nil {
		t.Fatalf("%s/%s 표지: %v", project, id, err)
	}
	in := actIn(id, board.ActDone, *shown.View)
	in.Project = project
	if _, err := f.s.HumanAct(ctx(), in); err != nil {
		t.Fatalf("%s/%s 했어: %v", project, id, err)
	}
}

// inboxView 는 수신함 응답을 목록별로 접는다: 알림 id · 돌아온 카드(좌표 → 몫) · 사람 노트의 카드 좌표.
type inboxView struct {
	notes    []string
	returned map[string]judge.Share
	notified []int64
	scope    *InboxScope
}

func (f *gateFixture) inbox(t *testing.T, c context.Context, project, forCC string) inboxView {
	t.Helper()
	got, err := f.s.InboxNotify(c, InboxQuery{Project: project, ForCC: forCC})
	if err != nil {
		t.Fatalf("수신함(for_cc=%q): %v", forCC, err)
	}
	v := inboxView{returned: map[string]judge.Share{}, scope: got.Scope}
	for _, n := range got.Notifications.Items {
		v.notified = append(v.notified, n.ID)
	}
	for _, r := range got.Returned {
		v.returned[r.Project+"/"+r.Item] = r.Share
	}
	for _, h := range got.HumanNotes {
		if k := h.Project + "/" + h.Item; !slices.Contains(v.notes, k) {
			v.notes = append(v.notes, k)
		}
	}
	slices.Sort(v.notified)
	slices.Sort(v.notes)
	return v
}

// notificationsOf 는 카드의 알림 id 다 - bound 면 차례에 묶인 것(turn > 0)만, 아니면 묶이지 않은 것만.
func notificationsOf(t *testing.T, st *store.Store, project, item string, bound bool) []int64 {
	t.Helper()
	cond := "COALESCE(turn, 0) = 0"
	if bound {
		cond = "turn > 0"
	}
	rows, err := st.DB().Query(`SELECT id FROM notification WHERE project = $1 AND item_id = $2 AND `+cond+` ORDER BY id`, project, item)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		out = append(out, id)
	}
	return out
}

// inboxLedger 는 조회가 쓰면 바뀌는 행 수다(이벤트 · 세션 · 대화 관측 · 확인 · 처리됨 · 멱등).
func inboxLedger(t *testing.T, st *store.Store) string {
	t.Helper()
	var parts []string
	for _, q := range []string{`SELECT count(*) FROM event`, `SELECT count(*) FROM session`, `SELECT count(*) FROM conversation_seen`,
		`SELECT count(*) FROM notification_target WHERE acked_at IS NOT NULL OR handled_at IS NOT NULL`, `SELECT count(*) FROM idempotency`} {
		parts = append(parts, fmt.Sprint(countRows(t, st, q)))
	}
	return strings.Join(parts, ",")
}

// Mine · Others(숨김 · 수) · NoReceiver(묶음) · 옛 기록(보임)이 세 목록에 같은 몫으로 걸린다. for_cc 를 안 실으면 가르지 않고(scope 없음),
// 명시했는데 그 기계에 없는 대화는 404 다. 유예가 지나면 남의 몫은 받을 세션 없음으로 내려온다.
func TestInboxSplitsByTheCallingConversation(t *testing.T) {
	f := newAckFixture(t)
	proj, sub := f.id["proj"], f.id["sub"]
	f.card(t, "i-mine", proj, true)
	f.card(t, "i-other", sub, true)
	f.card(t, "i-null", "", true)
	f.card(t, "i-plain", "", false)
	f.beat(t, proj)
	f.beat(t, sub)
	for _, id := range []string{"i-mine", "i-other", "i-null"} {
		f.humanDone(t, "p", id)
	}
	legacy := plantTurn(t, f.st, "i-other", nil, "owner") // 차례 묶음 앞의 옛 알림 - 카드의 지금 차례 몫을 따른다(계획기가 그 제한으로 울린다)
	// 물은 세션 「없음」 카드의 했어는 받을 계정(만든 세션의 계정)이 없어 알림을 안 남긴다 - 그 차례에 묶인 답을 손으로 심는다.
	plantTurn(t, f.st, "i-null", i64(openTurnOf(t, f.st, "i-null").Turn), "owner")
	plain := plantFor(t, f.st, "i-plain", "owner")
	bound := map[string][]int64{}
	for _, id := range []string{"i-mine", "i-other", "i-null"} {
		if bound[id] = notificationsOf(t, f.st, "p", id, true); len(bound[id]) == 0 {
			t.Fatalf("%s: 했어가 차례에 묶인 알림을 안 남겼다", id)
		}
	}
	sorted := func(ids ...[]int64) []int64 { out := slices.Concat(ids...); slices.Sort(out); return out }
	before := inboxLedger(t, f.st)

	mine := f.inbox(t, ownerDevice(), "p", "cc-p")
	if want := sorted(bound["i-mine"], bound["i-null"], []int64{plain}); !slices.Equal(mine.notified, want) {
		t.Errorf("물은 대화의 알림 %v, want %v - 남의 차례에 묶인 알림과 그 카드의 옛 알림(turn NULL)만 숨긴다", mine.notified, want)
	}
	if want := map[string]judge.Share{"p/i-mine": judge.ShareMine, "p/i-null": judge.ShareNoReceiver}; !maps.Equal(mine.returned, want) {
		t.Errorf("물은 대화의 돌아온 카드 %v, want %v", mine.returned, want)
	}
	if want := []string{"p/i-mine", "p/i-null"}; !slices.Equal(mine.notes, want) {
		t.Errorf("물은 대화의 사람 노트 %v, want %v", mine.notes, want)
	}
	// 미확인 수: 보이는 몫은 보인 알림 전부(표시 상한 안), 숨긴 몫은 남의 차례에 묶인 알림과 그 카드의 옛 알림이다
	if sc := mine.scope; sc == nil || *sc != (InboxScope{ForCC: "cc-p", Split: true, Hidden: 1, NoReceiver: 1, Unacked: len(mine.notified),
		HiddenNotifications: len(bound["i-other"]) + 1}) {
		t.Errorf("물은 대화의 범위 %+v", sc)
	}

	other := f.inbox(t, ownerDevice(), "p", "cc-s")
	if want := map[string]judge.Share{"p/i-other": judge.ShareMine, "p/i-null": judge.ShareNoReceiver}; !maps.Equal(other.returned, want) {
		t.Errorf("다른 대화의 돌아온 카드 %v, want %v", other.returned, want)
	}
	if want := []string{"p/i-null", "p/i-other"}; !slices.Equal(other.notes, want) {
		t.Errorf("다른 대화의 사람 노트 %v, want %v", other.notes, want)
	}
	if slices.ContainsFunc(bound["i-mine"], func(id int64) bool { return slices.Contains(other.notified, id) }) {
		t.Errorf("다른 대화에 물은 대화의 답 알림이 보인다: %v", other.notified)
	}
	if !slices.Contains(other.notified, legacy) {
		t.Errorf("그 카드의 물은 대화에 옛 알림(turn NULL) #%d 이 안 보인다: %v", legacy, other.notified)
	}

	far := f.inbox(t, farDevice(), "p", "cc-f")
	if sc := far.scope; sc == nil || sc.Hidden != 2 || sc.NoReceiver != 1 || len(far.returned) != 1 {
		t.Errorf("둘 다 남의 몫인 대화: 범위 %+v · 돌아온 카드 %v", sc, far.returned)
	}

	whole := f.inbox(t, ownerDevice(), "p", "")
	if whole.scope != nil || len(whole.returned) != 3 || len(whole.notes) != 3 {
		t.Errorf("for_cc 없는 수신함은 가르지 않는다: 범위 %+v · 돌아온 카드 %v · 노트 %v", whole.scope, whole.returned, whole.notes)
	}
	for _, r := range whole.returned {
		if r != judge.ShareUnsplit {
			t.Errorf("가르지 않은 수신함의 몫 칸 %v", whole.returned)
		}
	}

	for _, c := range []struct {
		name string
		c    context.Context
		cc   string
	}{{"없는 대화", ownerDevice(), "cc-none"}, {"다른 기계의 대화(기계는 토큰의 기계)", ownerDevice(), "cc-f"}} {
		if _, err := f.s.InboxNotify(c.c, InboxQuery{Project: "p", ForCC: c.cc}); !errors.Is(err, store.ErrNotFound) {
			t.Errorf("%s: %v, want 404", c.name, err)
		}
	}
	if after := inboxLedger(t, f.st); after != before {
		t.Fatalf("수신함 조회가 원장을 바꿨다: %s → %s", before, after)
	}

	f.clk.add(judge.AskerGrace)
	gone := f.inbox(t, ownerDevice(), "p", "cc-p")
	if want := map[string]judge.Share{"p/i-mine": judge.ShareMine, "p/i-other": judge.ShareNoReceiver, "p/i-null": judge.ShareNoReceiver}; !maps.Equal(gone.returned, want) || gone.scope.Hidden != 0 || gone.scope.NoReceiver != 2 {
		t.Errorf("유예 뒤 돌아온 카드 %v · 범위 %+v", gone.returned, gone.scope)
	}
}

// 몫은 (project, item) 마다다: 루트 r 의 수신함(멤버 p 포함)에서 같은 id 의 두 카드는 서로 다른 대화의 몫이다. 옮겨 간 카드의 옛 좌표에
// 새 카드가 서면 새 카드의 기록만 읽는다(카드 생성 시각 앞의 진입 기록은 옮겨 간 카드의 것이다 - 이벤트는 좌표를 따라 옮기지 않는다).
func TestInboxSplitKeysByProjectAndCardLifetime(t *testing.T) {
	f := newAckFixture(t)
	proj, sub, root := f.id["proj"], f.id["sub"], f.id["root"]
	f.card(t, "dup", proj, true)
	if err := f.st.AddItem(ctx(), model.Item{Project: "r", ID: "dup", Title: "t", Body: "b", CreatedSession: root, CreatedAt: time.Now(),
		Labels: []string{judge.StatusHuman}, Assignee: "owner"}); err != nil {
		t.Fatal(err)
	}
	f.card(t, "mv", sub, true)
	for _, s := range []string{proj, sub, root} {
		f.beat(t, s)
	}
	f.humanDone(t, "p", "dup")
	f.humanDone(t, "r", "dup")
	f.humanDone(t, "p", "mv")

	fromProj := f.inbox(t, ownerDevice(), "r", "cc-p")
	if fromProj.returned["p/dup"] != judge.ShareMine || fromProj.returned["r/dup"] != "" {
		t.Errorf("같은 id 두 프로젝트(물은 대화 proj): %v", fromProj.returned)
	}
	fromRoot := f.inbox(t, ownerDevice(), "r", "cc-r")
	if fromRoot.returned["r/dup"] != judge.ShareMine || fromRoot.returned["p/dup"] != "" {
		t.Errorf("같은 id 두 프로젝트(물은 대화 root): %v", fromRoot.returned)
	}

	if _, err := f.s.MoveItem(ctx(), MoveInput{Project: "p", ItemID: "mv", To: "q"}); err != nil {
		t.Fatalf("옮기기: %v", err)
	}
	if err := f.st.AddItem(ctx(), model.Item{Project: "p", ID: "mv", Title: "새 카드", Body: "b", CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	// 새 카드는 진입 기록 없이 사람 상태다(옛 판의 카드처럼) - 옛 좌표의 진입 기록(옮겨 간 카드의 것)을 읽으면 남(sub)의 몫이 된다.
	rawExec(t, f.st, `UPDATE item SET labels = '["`+judge.StatusHumanDone+`"]' WHERE project = 'p' AND id = 'mv'`)
	for _, cc := range []string{"cc-p", "cc-s"} { // cc-s 는 옮겨 간 카드를 물은 대화다 - 옛 기록을 읽으면 Mine 이 된다
		if got := f.inbox(t, ownerDevice(), "p", cc).returned["p/mv"]; got != judge.ShareOpen {
			t.Errorf("%s: 옛 좌표의 새 카드 몫 %q, want %q(그 카드의 기록 없음 = 열린 차례 아님)", cc, got, judge.ShareOpen)
		}
	}
}

// 몫을 먼저 가르고 표시 상한을 건다: 남의 몫 50장이 더 최근이어도 51번째인 내 답이 보인다(가르지 않은 수신함은 상한에 잘린다). 읽기 상한에
// 닿으면 truncated 다.
func TestInboxSplitsBeforeTheDisplayLimit(t *testing.T) {
	f := newAckFixture(t)
	proj, sub := f.id["proj"], f.id["sub"]
	f.card(t, "z-mine", proj, true)
	for i := range InboxReturnedMax {
		f.card(t, fmt.Sprintf("z-other-%02d", i), sub, true)
	}
	rawExec(t, f.st, `UPDATE item SET labels = '["`+judge.StatusHumanDone+`"]' WHERE project = 'p' AND id LIKE 'z-%'`)
	f.beat(t, proj)
	f.beat(t, sub)

	mine := f.inbox(t, ownerDevice(), "p", "cc-p")
	if mine.returned["p/z-mine"] != judge.ShareMine || len(mine.returned) != 1 || mine.scope.Hidden != InboxReturnedMax ||
		mine.scope.Truncated {
		t.Fatalf("51번째 내 답: 돌아온 카드 %v · 범위 %+v", mine.returned, mine.scope)
	}
	if whole := f.inbox(t, ownerDevice(), "p", ""); len(whole.returned) != InboxReturnedMax || whole.returned["p/z-mine"] != "" {
		t.Fatalf("가르지 않은 수신함이 상한 %d 에 안 잘렸다(시험의 전제): %d장", InboxReturnedMax, len(whole.returned))
	}

	f.card(t, "z-plain", "", false)
	for range InboxSplitReadMax + 1 {
		plantFor(t, f.st, "z-plain", "owner")
	}
	if v := f.inbox(t, ownerDevice(), "p", "cc-p"); !v.scope.Truncated || len(v.notified) != InboxNotifyMax {
		t.Fatalf("읽기 상한 닿음: 범위 %+v · 알림 %d", v.scope, len(v.notified))
	}
}

// 대기열 숨김(queue=hide)은 표지를 실은 읽기에서만 켠다: 「받을 세션 없음」 몫의 카드 · 그 몫을 따르는 알림(차례에 묶인 것과 옛 turn NULL) ·
// 사람 노트를 숨기고 scope.queued · queued_notifications 로만 센다(카드마다 한 번, 숨긴 남의 몫 · 보이는 미확인 수와 따로). 표지가 없으면 2/3
// 묶음 그대로다. 수는 표시 상한 앞에서 센다 - 더 최근의 내 답이 표시 상한을 다 채워도 대기열 카드가 수에 남는다.
func TestInboxHidesTheQueueOnlyWhenAsked(t *testing.T) {
	f := newAckFixture(t)
	proj, sub := f.id["proj"], f.id["sub"]
	f.card(t, "q-null", "", true)
	f.card(t, "q-mine", proj, true)
	f.card(t, "q-other", sub, true)
	f.beat(t, proj)
	f.beat(t, sub)
	for _, id := range []string{"q-mine", "q-other", "q-null"} {
		f.humanDone(t, "p", id)
	}
	queuedBound := plantTurn(t, f.st, "q-null", i64(openTurnOf(t, f.st, "q-null").Turn), "owner")
	queuedLegacy := plantTurn(t, f.st, "q-null", nil, "owner")
	before := inboxLedger(t, f.st)

	plain := f.inbox(t, ownerDevice(), "p", "cc-p")
	if plain.returned["p/q-null"] != judge.ShareNoReceiver || !slices.Contains(plain.notified, queuedBound) || !slices.Contains(plain.notified, queuedLegacy) ||
		plain.scope.NoReceiver != 1 || plain.scope.Queued != 0 || plain.scope.QueuedNotifications != 0 {
		t.Fatalf("표지 없는 읽기는 2/3 묶음 그대로여야 한다: 돌아온 카드 %v · 알림 %v · 범위 %+v", plain.returned, plain.notified, plain.scope)
	}

	got, err := f.s.InboxNotify(ownerDevice(), InboxQuery{Project: "p", ForCC: "cc-p", HideQueue: true})
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range got.Returned {
		if r.Item == "q-null" {
			t.Errorf("숨김 읽기에 대기열 카드가 돌아온 카드로 보인다: %+v", r)
		}
	}
	for _, n := range got.Notifications.Items {
		if n.Item == "q-null" {
			t.Errorf("숨김 읽기에 대기열 카드의 알림 #%d 이 보인다", n.ID)
		}
	}
	for _, h := range got.HumanNotes {
		if h.Item == "q-null" {
			t.Errorf("숨김 읽기에 대기열 카드의 사람 노트가 보인다: %+v", h)
		}
	}
	nullNotes := len(notificationsOf(t, f.st, "p", "q-null", true)) + 1 // 차례에 묶인 것 + 옛 turn NULL
	sc := got.Scope
	if sc == nil || sc.Queued != 1 || sc.QueuedNotifications != nullNotes || sc.NoReceiver != 0 || sc.Hidden != 1 ||
		sc.Unacked != len(got.Notifications.Items) || sc.Unacked+sc.HiddenNotifications+sc.QueuedNotifications != plain.scope.Unacked+plain.scope.HiddenNotifications {
		t.Errorf("숨김 읽기의 범위 %+v (대기열 알림 want %d, 표지 없는 읽기 %+v)", sc, nullNotes, plain.scope)
	}
	if got.Notifications.Unacked != len(plain.notified)+plain.scope.HiddenNotifications {
		t.Errorf("알림 칸의 unacked 는 계정 전체 그대로여야 한다: %d", got.Notifications.Unacked)
	}

	// 표시 상한 앞에서 센다: 더 최근의 내 답이 돌아온 카드 상한을 다 채워도 가장 오래된 대기열 카드가 수에 남는다.
	for i := range InboxReturnedMax {
		f.card(t, fmt.Sprintf("q-new-%02d", i), proj, true)
	}
	rawExec(t, f.st, `UPDATE item SET labels = '["`+judge.StatusHumanDone+`"]' WHERE project = 'p' AND id LIKE 'q-new-%'`)
	before = inboxLedger(t, f.st)
	full, err := f.s.InboxNotify(ownerDevice(), InboxQuery{Project: "p", ForCC: "cc-p", HideQueue: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(full.Returned) != InboxReturnedMax || full.Scope.Queued != 1 {
		t.Fatalf("상한이 찬 뒤 대기열 카드 수: 돌아온 카드 %d장 · 범위 %+v", len(full.Returned), full.Scope)
	}
	if after := inboxLedger(t, f.st); after != before { // 숨김 읽기도 조회다
		t.Fatalf("수신함 조회가 원장을 바꿨다: %s → %s", before, after)
	}
}
