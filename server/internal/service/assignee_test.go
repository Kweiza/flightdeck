package service

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/store"
)

// 담당자 규약(증분 022)의 서비스 몫을 두 엔진에서 잰다: 꼬리표 쓰기의 이름 바꾸기 · 담당자 기본값 · 띄운 세션, 쓰기 Tx 안의 주체
// 재판정, assign 의 인가.

// humanFixture 는 계정 셋(owner 관리자 · alice · bob 회원), alice 의 기기 m(토큰 지문 th-a) 위 세션 하나, 열린 항목 x 를 만든다.
type humanFixture struct {
	s    *Service
	st   *store.Store
	sess string
}

func newHumanFixture(t *testing.T, e ledgerEngine, withAccounts bool) humanFixture {
	t.Helper()
	s, st := e.open(t)
	ctx := context.Background()
	if err := st.UpsertProject(ctx, model.Project{ID: "p", Path: "/p", DefaultBranch: "main"}); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertMachine(ctx, model.Machine{ID: "m", Hostname: "h"}); err != nil {
		t.Fatal(err)
	}
	if withAccounts {
		rawExec(t, st,
			`INSERT INTO account(id, login, display_name, role, created_at) VALUES ('owner', 'owner', 'owner', 'admin', '2026-01-01T00:00:00.000000Z')`,
			`INSERT INTO account(id, login, display_name, role, created_at) VALUES ('alice', 'alice', 'alice', 'member', '2026-01-01T00:00:00.000000Z')`,
			`INSERT INTO account(id, login, display_name, role, created_at) VALUES ('bob', 'bob', 'bob', 'member', '2026-01-01T00:00:00.000000Z')`,
			`UPDATE machine SET account_id = 'alice', token_hash = 'th-a' WHERE id = 'm'`)
	}
	sess, _, err := st.OpenSession(ctx, "p", "m", "/wt", "cc1", "라벨", time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.AddItem(ctx, model.Item{Project: "p", ID: "x", Title: "t", Body: "b", CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	return humanFixture{s: s, st: st, sess: sess.ID}
}

func aliceDevice() context.Context {
	return auth.WithPrincipal(context.Background(), auth.Principal{Kind: auth.KindDevice, AccountID: "alice",
		Role: auth.RoleMember, MachineID: "m", DeviceToken: "th-a"})
}

func asAccount(id, role string) context.Context {
	return auth.WithPrincipal(context.Background(), auth.Principal{Kind: auth.KindWeb, AccountID: id, Role: role})
}

func sharedCtx() context.Context {
	return auth.WithPrincipal(context.Background(), auth.Principal{Kind: auth.KindShared, Role: auth.RoleAdmin})
}

func (f humanFixture) item(t *testing.T, id string) model.Item {
	t.Helper()
	it, err := f.st.GetItem(context.Background(), "p", id)
	if err != nil {
		t.Fatal(err)
	}
	return it
}

func (f humanFixture) events(t *testing.T, kind string) int {
	t.Helper()
	n, err := f.st.CountEvents(context.Background(), kind, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func TestLabelHumanRenamesAndFillsAssignee(t *testing.T) {
	for _, e := range bothLedgers() {
		t.Run(e.name, func(t *testing.T) {
			f := newHumanFixture(t, e, true)
			// 옛 훅의 FD_OWNER(--add status:owner)를 기기 토큰 주체가 보낸다 → 새 이름 + 담당자 = 그 주체의 계정
			res, err := f.s.SetLabels(aliceDevice(), LabelInput{Project: "p", SessionID: f.sess, ItemID: "x",
				Add: []string{"status:owner"}})
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(res.After, []string{judge.StatusHuman}) {
				t.Errorf("after = %v", res.After)
			}
			if it := f.item(t, "x"); it.Assignee != "alice" || !slices.Equal(it.Labels, []string{judge.StatusHuman}) {
				t.Errorf("저장 = %v / %q, want [status:human] / alice", it.Labels, it.Assignee)
			}
		})
	}
}

func TestLabelHumanDefaultsToOwnerForSharedPrincipal(t *testing.T) {
	for _, e := range bothLedgers() {
		t.Run(e.name, func(t *testing.T) {
			f := newHumanFixture(t, e, true)
			if _, err := f.s.SetLabels(sharedCtx(), LabelInput{Project: "p", ItemID: "x", Add: []string{judge.StatusHuman}}); err != nil {
				t.Fatal(err)
			}
			if got := f.item(t, "x").Assignee; got != store.OwnerAccountID {
				t.Errorf("담당자 = %q, want 소유자", got)
			}
		})
	}
}

func TestLabelHumanWithoutAnyAccountIsRefusedAndWritesNothing(t *testing.T) {
	for _, e := range bothLedgers() {
		t.Run(e.name, func(t *testing.T) {
			f := newHumanFixture(t, e, false)
			before := f.events(t, "item.label")
			_, err := f.s.SetLabels(sharedCtx(), LabelInput{Project: "p", ItemID: "x", Add: []string{judge.StatusHuman}})
			var refused *AssignRefusedError
			if !errors.As(err, &refused) || refused.Code != "no_assignee_account" {
				t.Fatalf("err = %v, want no_assignee_account", err)
			}
			if it := f.item(t, "x"); len(it.Labels) != 0 || it.Assignee != "" {
				t.Errorf("거절됐는데 바뀌었다: %v / %q", it.Labels, it.Assignee)
			}
			if got := f.events(t, "item.label"); got != before {
				t.Errorf("거절됐는데 item.label 이 %d → %d", before, got)
			}
		})
	}
}

func TestLabelHumanKeepsAnExistingAssignee(t *testing.T) {
	for _, e := range bothLedgers() {
		t.Run(e.name, func(t *testing.T) {
			f := newHumanFixture(t, e, true)
			rawExec(t, f.st, `UPDATE item SET assignee = 'bob' WHERE id = 'x'`)
			if _, err := f.s.SetLabels(aliceDevice(), LabelInput{Project: "p", SessionID: f.sess, ItemID: "x",
				Add: []string{judge.StatusHuman}}); err != nil {
				t.Fatal(err)
			}
			if got := f.item(t, "x").Assignee; got != "bob" {
				t.Errorf("담당자를 덮었다: %q", got)
			}
			// 사람 차례를 떼도 담당자는 그대로다
			if _, err := f.s.SetLabels(aliceDevice(), LabelInput{Project: "p", SessionID: f.sess, ItemID: "x",
				Rm: []string{"status:owner"}}); err != nil {
				t.Fatal(err)
			}
			if it := f.item(t, "x"); it.Assignee != "bob" || len(it.Labels) != 0 {
				t.Errorf("옛 철자 빼기 뒤 = %v / %q", it.Labels, it.Assignee)
			}
		})
	}
}

func TestLabelRefusesTwoHumanStatesAtOnce(t *testing.T) {
	f := newHumanFixture(t, bothLedgers()[0], true)
	_, err := f.s.SetLabels(sharedCtx(), LabelInput{Project: "p", ItemID: "x",
		Add: []string{judge.StatusHuman, "status:owner-done"}})
	var refused *RefusedError
	if !errors.As(err, &refused) {
		t.Fatalf("err = %v, want RefusedError", err)
	}
	if it := f.item(t, "x"); len(it.Labels) != 0 {
		t.Errorf("거절됐는데 바뀌었다: %v", it.Labels)
	}
}

func TestAddItemRenamesLegacyHumanLabels(t *testing.T) {
	for _, e := range bothLedgers() {
		t.Run(e.name, func(t *testing.T) {
			f := newHumanFixture(t, e, true)
			if _, err := f.s.AddItem(sharedCtx(), AddItemInput{Project: "p", ID: "y", Title: "t", Body: "b",
				Labels: []string{"status:owner-ask"}}); err != nil {
				t.Fatal(err)
			}
			if it := f.item(t, "y"); !slices.Equal(it.Labels, []string{judge.StatusHumanAsk}) || it.Assignee != "" {
				t.Errorf("y = %v / %q", it.Labels, it.Assignee)
			}
			if _, err := f.s.AddItem(aliceDevice(), AddItemInput{Project: "p", ID: "z", Title: "t", Body: "b",
				SessionID: f.sess, Labels: []string{"status:owner", judge.StatusRunning}}); err != nil {
				t.Fatal(err)
			}
			it := f.item(t, "z")
			if !slices.Equal(it.Labels, []string{judge.StatusHuman, judge.StatusRunning}) || it.Assignee != "alice" ||
				it.DispatchedBy != f.sess {
				t.Errorf("z = %v / %q / %q", it.Labels, it.Assignee, it.DispatchedBy)
			}
		})
	}
}

func TestLabelRunningRecordsDispatchingSession(t *testing.T) {
	for _, e := range bothLedgers() {
		t.Run(e.name, func(t *testing.T) {
			f := newHumanFixture(t, e, true)
			// status:running 이 아닌 더하기는 세션이 있어도 칸을 안 바꾼다
			if _, err := f.s.SetLabels(aliceDevice(), LabelInput{Project: "p", SessionID: f.sess, ItemID: "x", Add: []string{"m"}}); err != nil {
				t.Fatal(err)
			}
			if got := f.item(t, "x").DispatchedBy; got != "" {
				t.Fatalf("running 아닌 더하기가 띄운 세션을 %q 로 채웠다", got)
			}
			// 세션 없는 더하기는 칸을 안 바꾼다
			if _, err := f.s.SetLabels(sharedCtx(), LabelInput{Project: "p", ItemID: "x", Add: []string{judge.StatusRunning}}); err != nil {
				t.Fatal(err)
			}
			if got := f.item(t, "x").DispatchedBy; got != "" {
				t.Fatalf("세션 없는 더하기가 띄운 세션을 %q 로 채웠다", got)
			}
			// 이미 붙어 있어도 세션이 더하면 그 세션이다
			if _, err := f.s.SetLabels(aliceDevice(), LabelInput{Project: "p", SessionID: f.sess, ItemID: "x",
				Add: []string{judge.StatusRunning}}); err != nil {
				t.Fatal(err)
			}
			if got := f.item(t, "x").DispatchedBy; got != f.sess {
				t.Fatalf("띄운 세션 = %q, want %q", got, f.sess)
			}
			// 떼도 그대로다
			if _, err := f.s.SetLabels(aliceDevice(), LabelInput{Project: "p", SessionID: f.sess, ItemID: "x",
				Rm: []string{judge.StatusRunning}}); err != nil {
				t.Fatal(err)
			}
			if got := f.item(t, "x").DispatchedBy; got != f.sess {
				t.Errorf("떼고 나서 띄운 세션 = %q", got)
			}
			// 전환 단계 주체가 원장에 없는 세션 id 로 더하면 옛 동작 그대로 칸이 비는 것뿐이다(쓰기는 선다)
			if _, err := f.s.SetLabels(sharedCtx(), LabelInput{Project: "p", SessionID: "no-such", ItemID: "x",
				Add: []string{"y"}}); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// TestLabelAfterGateRevocationWritesNothing 는 게이트를 지난 뒤 그 기기 토큰이 철회되면 쓰기 Tx 안에서 거절되고 행 · 이벤트가
// 그대로인지 잰다. actOnSession(잠금 밖)은 세션의 기기만 보고 철회는 안 본다 - 이 거절은 Tx 안의 requireWriter 몫이다.
func TestLabelAfterGateRevocationWritesNothing(t *testing.T) {
	for _, e := range bothLedgers() {
		t.Run(e.name, func(t *testing.T) {
			f := newHumanFixture(t, e, true)
			rawExec(t, f.st, `UPDATE machine SET revoked_at = '2026-01-02T00:00:00.000000Z' WHERE id = 'm'`)
			before := f.events(t, "item.label")
			_, err := f.s.SetLabels(aliceDevice(), LabelInput{Project: "p", SessionID: f.sess, ItemID: "x",
				Add: []string{judge.StatusHuman}})
			if !errors.Is(err, auth.ErrActorGone) {
				t.Fatalf("err = %v, want ErrActorGone", err)
			}
			_, err = f.s.AddItem(aliceDevice(), AddItemInput{Project: "p", ID: "y", Title: "t", Body: "b", SessionID: f.sess})
			if !errors.Is(err, auth.ErrActorGone) {
				t.Fatalf("add err = %v, want ErrActorGone", err)
			}
			if it := f.item(t, "x"); len(it.Labels) != 0 || it.Assignee != "" {
				t.Errorf("거절됐는데 바뀌었다: %v / %q", it.Labels, it.Assignee)
			}
			if _, err := f.st.GetItem(context.Background(), "p", "y"); !errors.Is(err, store.ErrNotFound) {
				t.Errorf("거절된 add 가 항목을 만들었다: %v", err)
			}
			if got := f.events(t, "item.label"); got != before {
				t.Errorf("item.label %d → %d", before, got)
			}
			for _, k := range []string{"item.add", "item.add.fail"} {
				if got := f.events(t, k); got != 0 {
					t.Errorf("%s = %d, want 0", k, got)
				}
			}
		})
	}
}

// TestRequireWriterRefusesAVanishedSession 은 잠금 안에서 다시 읽은 세션이 없으면(게이트 뒤에 지워졌다) 기기 주체의 쓰기가 404 이고
// 출처 · 띄운 세션 칸을 NULL 로 바꿔 쓰지 않는지 잰다.
func TestRequireWriterRefusesAVanishedSession(t *testing.T) {
	for _, e := range bothLedgers() {
		t.Run(e.name, func(t *testing.T) {
			f := newHumanFixture(t, e, true)
			err := f.st.Tx(aliceDevice(), func(tx *store.Tx) error {
				_, err := f.s.requireWriter(aliceDevice(), tx, "gone-session")
				return err
			})
			var nf *store.NotFoundError
			if !errors.As(err, &nf) || nf.Kind != store.NFSession {
				t.Fatalf("err = %v, want 세션 없음", err)
			}
			// 전환 단계 주체는 옛 동작 - 없는 세션은 칸이 비는 것뿐이다
			err = f.st.Tx(sharedCtx(), func(tx *store.Tx) error {
				w, err := f.s.requireWriter(sharedCtx(), tx, "gone-session")
				if err == nil && w.session != "" {
					t.Errorf("없는 세션이 띄운 세션 값으로 남았다: %q", w.session)
				}
				return err
			})
			if err != nil {
				t.Fatalf("전환 단계 주체: %v", err)
			}
		})
	}
}

func TestCanAssign(t *testing.T) {
	dev := func(acct, role string) auth.Principal {
		return auth.Principal{Kind: auth.KindDevice, AccountID: acct, Role: role, MachineID: "m"}
	}
	cases := []struct {
		name    string
		p       auth.Principal
		current string
		ok      bool
	}{
		{"관리자", dev("adm", auth.RoleAdmin), "bob", true},
		{"소유자 계정", dev("owner", auth.RoleMember), "bob", true},
		{"지금 담당자(넘기기)", dev("bob", auth.RoleMember), "bob", true},
		{"남이 맡은 카드", dev("alice", auth.RoleMember), "bob", false},
		{"빈 카드도 규칙 밖이면 거절", dev("alice", auth.RoleMember), "", false},
		{"화면 세션 관리자", auth.Principal{Kind: auth.KindWeb, AccountID: "adm", Role: auth.RoleAdmin}, "bob", true},
		{"공용 토큰(역할 admin)", auth.Principal{Kind: auth.KindShared, Role: auth.RoleAdmin}, "", false},
		{"무인증(역할 admin)", auth.Principal{Kind: auth.KindAnonymous, Role: auth.RoleAdmin}, "", false},
		{"부트스트랩", auth.Principal{Kind: auth.KindBootstrap}, "", false},
		{"서버 안 호출", auth.Principal{}, "", false},
	}
	for _, c := range cases {
		if got := CanAssign(c.p, "owner", c.current); got.OK != c.ok || got.Reason == "" {
			t.Errorf("%s: %+v, want ok=%v", c.name, got, c.ok)
		}
	}
}

func TestAssign(t *testing.T) {
	for _, e := range bothLedgers() {
		t.Run(e.name, func(t *testing.T) {
			f := newHumanFixture(t, e, true)
			// 소유자가 bob 에게
			res, err := f.s.Assign(asAccount("owner", auth.RoleAdmin), AssignInput{Project: "p", ItemID: "x", Login: "bob"})
			if err != nil {
				t.Fatal(err)
			}
			if res.Before != "" || res.After != "bob" || res.Item.Assignee != "bob" {
				t.Fatalf("res = %+v", res)
			}
			// alice(회원)는 bob 의 카드를 못 가져간다
			before := f.events(t, store.EventItemAssign)
			_, err = f.s.Assign(aliceDevice(), AssignInput{Project: "p", ItemID: "x", Login: "alice"})
			var forbidden *AssignForbiddenError
			if !errors.As(err, &forbidden) {
				t.Fatalf("err = %v, want 403", err)
			}
			if got := f.item(t, "x").Assignee; got != "bob" {
				t.Fatalf("거절됐는데 담당자 = %q", got)
			}
			// 공용 토큰도 못 한다
			if _, err := f.s.Assign(sharedCtx(), AssignInput{Project: "p", ItemID: "x", Login: "alice"}); !errors.As(err, &forbidden) {
				t.Fatalf("공용 토큰 err = %v, want 403", err)
			}
			if got := f.events(t, store.EventItemAssign); got != before {
				t.Errorf("거절이 item.assign 을 남겼다 %d → %d", before, got)
			}
			// bob(지금 담당자)은 alice 에게 넘긴다
			if res, err = f.s.Assign(asAccount("bob", auth.RoleMember), AssignInput{Project: "p", ItemID: "x", Login: "alice"}); err != nil {
				t.Fatal(err)
			}
			if res.Before != "bob" || res.After != "alice" {
				t.Errorf("넘기기 = %+v", res)
			}
			// 같은 담당자로 다시 - 원장을 늘리지 않는다
			n := f.events(t, store.EventItemAssign)
			if _, err := f.s.Assign(asAccount("owner", auth.RoleAdmin), AssignInput{Project: "p", ItemID: "x", Login: "alice"}); err != nil {
				t.Fatal(err)
			}
			if got := f.events(t, store.EventItemAssign); got != n {
				t.Errorf("같은 담당자가 item.assign 을 남겼다 %d → %d", n, got)
			}
			// 없는 로그인 · 꺼진 계정 · 닫힌 항목
			var nf *store.NotFoundError
			if _, err := f.s.Assign(asAccount("owner", auth.RoleAdmin), AssignInput{Project: "p", ItemID: "x", Login: "nobody"}); !errors.As(err, &nf) || nf.Kind != store.NFAccount {
				t.Errorf("없는 로그인 err = %v", err)
			}
			rawExec(t, f.st, `UPDATE account SET disabled_at = '2026-01-02T00:00:00.000000Z' WHERE id = 'bob'`)
			var refused *AssignRefusedError
			if _, err := f.s.Assign(asAccount("owner", auth.RoleAdmin), AssignInput{Project: "p", ItemID: "x", Login: "bob"}); !errors.As(err, &refused) || refused.Code != "assignee_disabled" {
				t.Errorf("꺼진 계정 err = %v", err)
			}
			rawExec(t, f.st, `UPDATE item SET state = 'done' WHERE id = 'x'`)
			if _, err := f.s.Assign(asAccount("owner", auth.RoleAdmin), AssignInput{Project: "p", ItemID: "x", Login: "alice"}); !errors.As(err, &refused) || refused.Code != "item_closed" {
				t.Errorf("닫힌 항목 err = %v", err)
			}
		})
	}
}

// TestAssignJudgesTheActorInsideTheTx 는 요청의 주체(관리자)가 그 뒤 강등됐으면 Tx 안에서 다시 읽은 역할로 거절되는지 잰다.
func TestAssignJudgesTheActorInsideTheTx(t *testing.T) {
	for _, e := range bothLedgers() {
		t.Run(e.name, func(t *testing.T) {
			f := newHumanFixture(t, e, true)
			rawExec(t, f.st, `UPDATE item SET assignee = 'bob' WHERE id = 'x'`)
			// 게이트가 본 alice 는 관리자였다 - 강등이 먼저 커밋됐다
			ctx := auth.WithPrincipal(context.Background(), auth.Principal{Kind: auth.KindDevice, AccountID: "alice",
				Role: auth.RoleAdmin, MachineID: "m", DeviceToken: "th-a"})
			_, err := f.s.Assign(ctx, AssignInput{Project: "p", ItemID: "x", Login: "alice"})
			var forbidden *AssignForbiddenError
			if !errors.As(err, &forbidden) {
				t.Fatalf("err = %v, want 403", err)
			}
			// 재생 앞 재판정은 그 재생 요청의 게이트가 읽은 주체로 같은 규칙(CanAssign)을 잰다
			if err := f.s.AuthorizeAssign(aliceDevice(), "p", "x"); !errors.As(err, &forbidden) {
				t.Errorf("AuthorizeAssign(회원) = %v, want 403", err)
			}
			if err := f.s.AuthorizeAssign(asAccount("bob", auth.RoleMember), "p", "x"); err != nil {
				t.Errorf("AuthorizeAssign(지금 담당자) = %v, want 통과", err)
			}
			if got := f.item(t, "x").Assignee; got != "bob" {
				t.Errorf("담당자 = %q", got)
			}
		})
	}
}
