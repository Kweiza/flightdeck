package service

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/board"
	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/store"
)

// 알림 원장의 서비스 길을 실제 원장(PG)으로 잰다: 사람 동작 · 새 카드 · 담당자 바꾸기가 그 쓰기와 같은 Tx 에 알림을 쓰고(거절 · 끼운
// 실패 · 재생이면 0), 처리 흔적(pick leave · finish)이 확인 · 처리됨을 치며, 읽기 표면은 계정 기기 토큰만 쓴다.

// notifyRows 는 알림마다 「kind rule actor > 받는 계정들」 이다(번호 순).
func notifyRows(t *testing.T, st *store.Store) []string {
	t.Helper()
	rows, err := st.DB().Query(`SELECT n.kind || ' ' || n.rule || ' ' || coalesce(n.actor, '-') || ' > ' ||
		string_agg(t.account_id, ',' ORDER BY t.account_id)
		FROM notification n JOIN notification_target t ON t.notification_id = n.id GROUP BY n.id ORDER BY n.id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var r string
		if err := rows.Scan(&r); err != nil {
			t.Fatal(err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// plantFor 는 카드 item 에 알림 하나와 받는 계정마다 대상 행을 손으로 넣는다(흔적 · 읽기 시험의 재료).
func plantFor(t *testing.T, st *store.Store, item string, accounts ...string) int64 {
	t.Helper()
	var id int64
	if err := st.DB().QueryRow(`INSERT INTO notification(project, item_id, kind, rule, ring_by, created_at)
		VALUES ('p', $1, 'comment', 'creator', 'outside', $2) RETURNING id`, item, time.Now().UTC().Format("2006-01-02T15:04:05.000000Z")).
		Scan(&id); err != nil {
		t.Fatal(err)
	}
	for _, a := range accounts {
		if _, err := st.DB().Exec(`INSERT INTO notification_target(notification_id, account_id, project, item_id) VALUES ($1, $2, 'p', $3)`,
			id, a, item); err != nil {
			t.Fatal(err)
		}
	}
	return id
}

// markOf 는 알림 id 의 계정 몫이 「open」 · 「acked <via>」 · 「handled <via>」 중 무엇인가다.
func markOf(t *testing.T, st *store.Store, id int64, account string) string {
	t.Helper()
	var ack, handled string
	if err := st.DB().QueryRow(`SELECT coalesce(ack_via, ''), coalesce(handled_via, '') FROM notification_target
		WHERE notification_id = $1 AND account_id = $2`, id, account).Scan(&ack, &handled); err != nil {
		t.Fatal(err)
	}
	switch {
	case ack != "":
		return "acked " + ack
	case handled != "":
		return "handled " + handled
	}
	return "open"
}

func txIdem(key string) TxIdem {
	return TxIdem{Key: key, FP: "fp-" + key, ContentType: "application/json; charset=utf-8", TTL: time.Hour, Max: 64}
}

// 사람 동작은 노트와 같은 Tx 에 알림 하나를 쓴다(받는 계정은 만든 계정 - 쥔 세션이 없다). 끼운 실패는 노트 · 꼬리표 · 알림을 함께
// 되감고, 낡은 표지의 409 는 아무것도 안 쓴다.
func TestHumanActNotifiesInTheSameTx(t *testing.T) {
	f := newActFixture(t)
	rawExec(t, f.st, `UPDATE item SET created_by = 'bob' WHERE project = 'p' AND id = 'd'`)
	v := f.seen(t, "d")
	alice := asAccount("alice", auth.RoleMember)

	before := f.ledger(t)
	f.s.notifyGap = func() error { return errors.New("끼운 실패") }
	if _, err := actResult(f.s.HumanAct(alice, choose("d", "A", v))); err == nil {
		t.Fatal("끼운 실패가 안 났다")
	}
	f.s.notifyGap = nil
	if f.ledger(t) != before || len(notifyRows(t, f.st)) != 0 {
		t.Fatalf("끼운 실패 뒤 원장이 바뀌었다: %v", notifyRows(t, f.st))
	}

	res, err := actResult(f.s.HumanAct(alice, choose("d", "A", v)))
	if err != nil {
		t.Fatal(err)
	}
	if res.Notification == nil || res.Notification.Targets != 1 {
		t.Fatalf("응답의 알림 = %+v", res.Notification)
	}
	if got := notifyRows(t, f.st); !slices.Equal(got, []string{"choose creator alice > bob"}) {
		t.Fatalf("알림 = %v", got)
	}
	if n := countRows(t, f.st, `SELECT count(*) FROM notification WHERE id = $1 AND judgment_id = $2`, res.Notification.ID,
		res.Judgment.ID); n != 1 {
		t.Fatal("알림이 그 동작의 노트를 안 가리킨다")
	}
	if _, err := actResult(f.s.HumanAct(alice, choose("d", "B", v))); err == nil {
		t.Fatal("낡은 표지를 받았다")
	}
	if got := notifyRows(t, f.st); len(got) != 1 {
		t.Fatalf("409 뒤 알림 = %v", got)
	}
}

// 같은 표지로 동시에 고르면 성공 하나 · 노트 하나 · 알림 하나다(전역 쓰기 잠금 뒤 표지 대조).
func TestHumanActConcurrentChooseNotifiesOnce(t *testing.T) {
	f := newActFixture(t)
	rawExec(t, f.st, `UPDATE item SET created_by = 'bob' WHERE project = 'p' AND id = 'd'`)
	v := f.seen(t, "d")
	alice := asAccount("alice", auth.RoleMember)
	var wg sync.WaitGroup
	var mu sync.Mutex
	ok := 0
	for _, c := range []string{"A", "B", "A"} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := actResult(f.s.HumanAct(alice, choose("d", c, v))); err == nil {
				mu.Lock()
				ok++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if ok != 1 || len(f.choiceNotes(t, "d")) != 1 || len(notifyRows(t, f.st)) != 1 {
		t.Fatalf("성공 %d · 노트 %d · 알림 %v", ok, len(f.choiceNotes(t, "d")), notifyRows(t, f.st))
	}
}

func TestHumanActNotifyKind(t *testing.T) {
	for action, want := range map[string]string{board.ActChoose: judge.NotifyChoose, board.ActDone: judge.NotifyDone,
		board.ActMove: judge.NotifyMove, board.ActNote: judge.NotifyComment} {
		if got := humanActNotifyKind(action); got != want {
			t.Errorf("%s → %s (%s)", action, got, want)
		}
	}
	if addNotifyKind([]string{"x", "status:owner-ask"}) != judge.NotifyAsk || addNotifyKind([]string{judge.StatusHumanAsk}) != judge.NotifyAsk ||
		addNotifyKind([]string{judge.StatusHuman}) != judge.NotifyAdd || addNotifyKind(nil) != judge.NotifyAdd {
		t.Error("새 카드의 알림 종류가 다르다")
	}
}

// 세션 없는 새 카드는 사람 동작이다: 맡긴 일(status:human-ask)은 ask, 그 밖은 add 를 같은 Tx 에 쓰고, 같은 키의 재생은 더 안 쓴다.
// 세션이 만든 카드(MCP add)는 알리지 않는다.
func TestNewCardWithoutSessionNotifies(t *testing.T) {
	f := newHumanFixture(t, true)
	alice := asAccount("alice", auth.RoleMember)
	out, err := f.s.AddAsk(alice, AddItemInput{Project: "p", ID: "ask-1", Title: "맡긴 일", Body: "해 줘", Labels: []string{judge.StatusHumanAsk}},
		txIdem("K1"))
	if err != nil || out.Result.Notification == nil || out.Result.Notification.Targets != 1 {
		t.Fatalf("맡긴 일: %+v %v", out.Result.Notification, err)
	}
	again, err := f.s.AddAsk(alice, AddItemInput{Project: "p", ID: "ask-1", Title: "맡긴 일", Body: "해 줘", Labels: []string{judge.StatusHumanAsk}},
		txIdem("K1"))
	if err != nil || !again.Replayed {
		t.Fatalf("재생: %+v %v", again, err)
	}
	if _, err := f.s.AddItem(alice, AddItemInput{Project: "p", ID: "plain", Title: "그냥", Body: "본문"}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.AddItem(aliceDevice(), AddItemInput{Project: "p", SessionID: f.sess, ID: "by-session", Title: "세션", Body: "본문"}); err != nil {
		t.Fatal(err)
	}
	if got := notifyRows(t, f.st); !slices.Equal(got, []string{"ask creator alice > alice", "add creator alice > alice"}) {
		t.Fatalf("알림 = %v", got)
	}
}

// 받는 계정을 못 정하면(띄움 기록 상한 넘침) 새 카드째 되감는다 - 알림 없는 카드가 남지 않는다(같은 Tx). 오류는 Go 쪽 오류라 Postgres
// 트랜잭션을 죽이지 않는다: 부르는 쪽이 그것을 삼키면 카드만 커밋된다 - 그 길을 잰다.
func TestNewCardRollsBackWhenRecipientsOverflow(t *testing.T) {
	f := newHumanFixture(t, true)
	now := time.Now().UTC().Format("2006-01-02T15:04:05.000000Z")
	rawExec(t, f.st, `INSERT INTO session(id, project, machine_id, worktree, cc_session_id, state, opened_at, harness, launched_at, launched_rel,
		launched_attended) SELECT 'ov-' || g, 'p', 'm', '/w/ov' || g, 'cc-ov' || g, 'active', '`+now+`', 'claude', '`+now+`', 'd' || g, true
		FROM generate_series(1, `+strconv.Itoa(store.NotifyLaunchedMax+1)+`) g`)
	_, err := f.s.AddItem(asAccount("alice", auth.RoleMember), AddItemInput{Project: "p", ID: "ask-over", Title: "맡긴 일", Body: "해 줘",
		Labels: []string{judge.StatusHumanAsk}})
	var over *store.NotifyLaunchedOverflowError
	if !errors.As(err, &over) {
		t.Fatalf("넘쳤는데 %v", err)
	}
	if _, gerr := f.st.GetItem(context.Background(), "p", "ask-over"); !errors.Is(gerr, store.ErrNotFound) {
		t.Fatalf("되감겼어야 할 카드가 남았다: %v", gerr)
	}
	if got := notifyRows(t, f.st); len(got) != 0 {
		t.Fatalf("알림 = %v", got)
	}
}

// 담당자 바꾸기는 바뀐 때만 알림을 쓰고(같은 담당자는 0), 같은 키의 재시도는 첫 응답의 재생이라 더 안 쓴다.
func TestAssignNotifiesOnlyOnChange(t *testing.T) {
	f := newHumanFixture(t, true)
	rawExec(t, f.st, `UPDATE item SET created_by = 'alice' WHERE project = 'p' AND id = 'x'`)
	owner := asAccount("owner", auth.RoleAdmin)
	out, err := f.s.Assign(owner, AssignInput{Project: "p", ItemID: "x", Login: "bob", Idem: txIdem("A1")})
	if err != nil || out.Result.Notification == nil || out.Result.After != "bob" {
		t.Fatalf("첫 바꾸기: %+v %v", out.Result, err)
	}
	again, err := f.s.Assign(owner, AssignInput{Project: "p", ItemID: "x", Login: "bob", Idem: txIdem("A1")})
	if err != nil || !again.Replayed || string(again.Body) != string(out.Body) {
		t.Fatalf("재생: %+v %v", again, err)
	}
	same, err := f.s.Assign(owner, AssignInput{Project: "p", ItemID: "x", Login: "bob", Idem: txIdem("A2")})
	if err != nil || same.Result.Notification != nil {
		t.Fatalf("같은 담당자: %+v %v", same.Result, err)
	}
	if got := notifyRows(t, f.st); !slices.Equal(got, []string{"assign creator owner > alice"}) {
		t.Fatalf("알림 = %v", got)
	}
}

// pick leave(자기 선점 놓기)는 그 세션 계정 몫을 release 로 확인한다 - 다른 계정 몫은 그대로다(처리됨은 선점 · 닫기만).
func TestLeaveClaimAcksTheSessionAccount(t *testing.T) {
	f := newHumanFixture(t, true)
	if _, err := f.st.ClaimItem(aliceDevice(), "p", "x", f.sess, time.Time{}); err != nil {
		t.Fatal(err)
	}
	id := plantFor(t, f.st, "x", "alice", "bob")
	if _, err := f.s.LeaveClaim(aliceDevice(), LeaveInput{Project: "p", SessionID: f.sess, ItemID: "x", Reason: "다음에 이어서 한다"}); err != nil {
		t.Fatal(err)
	}
	if a, b := markOf(t, f.st, id, "alice"), markOf(t, f.st, id, "bob"); a != "acked release" || b != "open" {
		t.Fatalf("alice %s · bob %s", a, b)
	}
}

// finish(R5)는 판단을 먼저 쓰고 닫는다: 닫는 카드의 자기 몫은 judgment 로 확인되고 남의 몫은 close 로 처리됨이다. 같은 판단에 걸린
// 다른 카드는 자기 몫만 judgment 로 확인되고 남의 몫은 그대로다.
func TestFinishAcksByTheJudgmentFirst(t *testing.T) {
	f := newHumanFixture(t, true)
	if err := f.st.AddItem(ctx(), model.Item{Project: "p", ID: "other", Title: "다른 카드", Body: "b", CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.ClaimItem(aliceDevice(), "p", "x", f.sess, time.Time{}); err != nil {
		t.Fatal(err)
	}
	closing, other := plantFor(t, f.st, "x", "alice", "bob"), plantFor(t, f.st, "other", "alice", "bob")
	if _, err := f.s.Finish(aliceDevice(), FinishInput{Project: "p", SessionID: f.sess, ItemID: "x", Outcome: model.ItemDone,
		Body: "끝냈다", Links: []model.JudgmentLink{{TargetKind: "item", TargetID: "other"}}}); err != nil {
		t.Fatal(err)
	}
	got := []string{markOf(t, f.st, closing, "alice"), markOf(t, f.st, closing, "bob"), markOf(t, f.st, other, "alice"),
		markOf(t, f.st, other, "bob")}
	if want := []string{"acked judgment", "handled close", "acked judgment", "open"}; !slices.Equal(got, want) {
		t.Fatalf("닫는 카드 alice · bob, 다른 카드 alice · bob = %v (기대 %v)", got, want)
	}
}

// 읽기 표면은 계정 기기 토큰만이다(공용 토큰 · 화면 · 무주체는 403 - 아무것도 읽기 전). 목록은 번호 내림 · 배타 경계 · 더 있음 · 다음
// before, 미확인 수는 범위 전부, 남의 알림은 없는 것과 같고, 손 확인은 두 번째부터 unchanged 다.
func TestNotificationSurfaces(t *testing.T) {
	f := newHumanFixture(t, true)
	var mine []int64
	for range 3 {
		mine = append(mine, plantFor(t, f.st, "x", "alice"))
	}
	bobs := plantFor(t, f.st, "x", "bob")
	for _, c := range []context.Context{sharedCtx(), asAccount("alice", auth.RoleMember), ctx()} {
		var forbidden *NotificationForbiddenError
		if _, err := f.s.ListNotifications(c, NotifyListQuery{}); !errors.As(err, &forbidden) {
			t.Fatalf("목록: %v", err)
		}
		if _, err := f.s.AckNotification(c, mine[0]); !errors.As(err, &forbidden) {
			t.Fatalf("손 확인: %v", err)
		}
		if _, err := f.s.InboxNotify(c, "p"); !errors.As(err, &forbidden) {
			t.Fatalf("수신함: %v", err)
		}
		if f.s.NotifyTailOf(c, "p") != nil {
			t.Fatal("꼬리 셈을 냈다")
		}
	}
	alice := aliceDevice()
	page, err := f.s.ListNotifications(alice, NotifyListQuery{Project: "p", Limit: 2})
	if err != nil || len(page.Notifications) != 2 || !page.More || page.Next != mine[1] || page.Unacked != 3 ||
		page.Notifications[0].ID != mine[2] {
		t.Fatalf("첫 쪽: %+v %v", page, err)
	}
	page, err = f.s.ListNotifications(alice, NotifyListQuery{Project: "p", Limit: 2, Before: page.Next})
	if err != nil || len(page.Notifications) != 1 || page.More || page.Next != 0 || page.Notifications[0].ID != mine[0] {
		t.Fatalf("둘째 쪽: %+v %v", page, err)
	}
	for _, q := range []NotifyListQuery{{State: "open"}, {Limit: NotifyListMax + 1}, {Limit: -1}, {Before: -1}} {
		var bad *NotifyQueryError
		if _, err := f.s.ListNotifications(alice, q); !errors.As(err, &bad) {
			t.Fatalf("%+v: %v", q, err)
		}
	}
	if _, err := f.s.GetNotification(alice, bobs); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("남의 알림: %v", err)
	}
	if n, err := f.s.GetNotification(alice, mine[0]); err != nil || n.Item != "x" || n.Kind != "comment" || n.DeliveredAt != nil {
		t.Fatalf("하나: %+v %v", n, err)
	}
	if r, err := f.s.AckNotification(alice, mine[0]); err != nil || r.Unchanged || r.Notification.AckVia != store.AckManual {
		t.Fatalf("손 확인: %+v %v", r, err)
	}
	if r, err := f.s.AckNotification(alice, mine[0]); err != nil || !r.Unchanged {
		t.Fatalf("두 번째 손 확인: %+v %v", r, err)
	}
	if _, err := f.s.AckNotification(alice, bobs); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("남의 알림 손 확인: %v", err)
	}
	if all, err := f.s.ListNotifications(alice, NotifyListQuery{State: NotifyStateAll}); err != nil || len(all.Notifications) != 3 || all.Unacked != 2 {
		t.Fatalf("전부: %+v %v", all, err)
	}
	if tail := f.s.NotifyTailOf(alice, "p"); tail == nil || tail.Unacked != 2 || tail.Unread {
		t.Fatalf("꼬리 셈: %+v", tail)
	}
	if markOf(t, f.st, bobs, "bob") != "open" {
		t.Fatal("남의 몫이 바뀌었다")
	}
}

// 새 수신함은 판 2 꼴이다: 내 계정의 미확인 · 돌아온 카드(사람 상태 human-done · human-ask, 카드마다 사람 노트) · 최근 사람 노트.
func TestInboxNotifyShape(t *testing.T) {
	f := newActFixture(t)
	rawExec(t, f.st, `UPDATE item SET created_by = 'alice' WHERE project = 'p' AND id = 'd'`)
	if _, err := actResult(f.s.HumanAct(asAccount("alice", auth.RoleMember), choose("d", "A", f.seen(t, "d")))); err != nil {
		t.Fatal(err)
	}
	in, err := f.s.InboxNotify(aliceDevice(), "p")
	if err != nil {
		t.Fatal(err)
	}
	if in.Version != InboxNotifyVersion || in.Project != "p" || in.Account != "alice" || in.Notifications.Unacked != 1 ||
		len(in.Notifications.Items) != 1 || in.Notifications.Items[0].Kind != judge.NotifyChoose {
		t.Fatalf("알림 칸: %+v", in)
	}
	if len(in.Returned) != 1 || in.Returned[0].Item != "d" || in.Returned[0].HumanState != judge.StatusHumanDone || len(in.Returned[0].Notes) != 1 {
		t.Fatalf("돌아온 카드: %+v", in.Returned)
	}
	if len(in.HumanNotes) != 1 || in.HumanNotes[0].Item != "d" {
		t.Fatalf("사람 노트: %+v", in.HumanNotes)
	}
	if _, err := f.s.InboxNotify(aliceDevice(), " "); err == nil {
		t.Fatal("프로젝트 없는 수신함을 받았다")
	}
}

// launchedCells 는 세션 행의 「launched_at 있음 · launched_rel · launched_attended」 다(NULL 은 -).
func launchedCells(t *testing.T, st *store.Store, id string) string {
	t.Helper()
	var at bool
	var rel, att string
	if err := st.DB().QueryRow(`SELECT launched_at IS NOT NULL, coalesce('"' || launched_rel || '"', '-'), coalesce(launched_attended::text, '-')
		FROM session WHERE id = $1`, id).Scan(&at, &rel, &att); err != nil {
		t.Fatal(err)
	}
	if !at {
		return "- " + rel + " " + att
	}
	return "at " + rel + " " + att
}

// 띄움 기록(R1)은 띄움 관측(attended)을 실은 열기 · 재개(claude 의 SessionStart 훅)의 그 Tx 에서만 덮는다. 관측 없는 열기 · 재개(MCP ·
// CLI)는 안 건드린다 - 앞선 띄움 기록은 그대로다. 정규형이 아닌 자리는 모른다(NULL)로 적는다.
func TestOpenSessionMarksLaunchOnlyWithTheObservation(t *testing.T) {
	f := newHumanFixture(t, true)
	open := func(rel *string, attended *bool) string {
		t.Helper()
		r, err := f.s.OpenSession(sharedCtx(), OpenSessionInput{Project: "p", MachineID: "m", Worktree: "/w2", CCSessionID: "cc2",
			Harness: model.HarnessClaude, LaunchRel: rel, Attended: attended})
		if err != nil {
			t.Fatal(err)
		}
		return r.Session.ID
	}
	yes, no, sub, bad := true, false, "board", "../x"
	id := open(nil, nil)
	if got := launchedCells(t, f.st, id); got != "- - -" {
		t.Fatalf("관측 없는 열기: %s", got)
	}
	if open(&sub, &yes) != id || launchedCells(t, f.st, id) != `at "board" true` {
		t.Fatalf("관측을 실은 재개: %s", launchedCells(t, f.st, id))
	}
	open(nil, nil)
	if got := launchedCells(t, f.st, id); got != `at "board" true` {
		t.Fatalf("관측 없는 재개가 띄움 기록을 바꿨다: %s", got)
	}
	open(&bad, &no)
	if got := launchedCells(t, f.st, id); got != "at - false" {
		t.Fatalf("무인 · 모르는 자리: %s", got)
	}
}
