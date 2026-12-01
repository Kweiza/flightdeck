package service

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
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
			// 옛 훅의 FD_OWNER(--add status:owner)를 회원의 기기 토큰 주체가 보낸다 → 새 이름 + 담당자 = 소유자 계정(회원은 CanAssign
			// 밖이라 자기를 앉히지 못한다 - DefaultAssignee)
			res, err := f.s.SetLabels(aliceDevice(), LabelInput{Project: "p", SessionID: f.sess, ItemID: "x",
				Add: []string{"status:owner"}})
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(res.After, []string{judge.StatusHuman}) {
				t.Errorf("after = %v", res.After)
			}
			if it := f.item(t, "x"); it.Assignee != store.OwnerAccountID || !slices.Equal(it.Labels, []string{judge.StatusHuman}) {
				t.Errorf("저장 = %v / %q, want [status:human] / 소유자", it.Labels, it.Assignee)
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

// TestDefaultAssignee 는 빈 카드의 담당자 기본값이 CanAssign(주체, 소유자, "") 하나로 갈리는지 겹마다 잰다: 그 판정이 통과하는
// 관리자만 자기 계정이고, 회원 · 전환 단계 주체 · 서버 안 호출은 소유자 계정이며, 소유자가 없으면 빈 글(부르는 자리의 409)이다.
// 소유자 계정 자신은 두 갈래가 같은 값(소유자)이라 겹으로 가르지 않는다.
func TestDefaultAssignee(t *testing.T) {
	dev := func(acct, role string) auth.Principal {
		return auth.Principal{Kind: auth.KindDevice, AccountID: acct, Role: role, MachineID: "m"}
	}
	cases := []struct {
		name, owner string
		p           auth.Principal
		want        string
	}{
		{"관리자(소유자 아님)", "owner", dev("adm", auth.RoleAdmin), "adm"},
		{"화면 세션 관리자", "owner", auth.Principal{Kind: auth.KindWeb, AccountID: "adm", Role: auth.RoleAdmin}, "adm"},
		{"소유자 계정", "owner", dev("owner", auth.RoleMember), "owner"},
		{"회원은 소유자에게", "owner", dev("alice", auth.RoleMember), "owner"},
		{"공용 토큰(역할 admin)", "owner", auth.Principal{Kind: auth.KindShared, Role: auth.RoleAdmin}, "owner"},
		{"무인증(역할 admin)", "owner", auth.Principal{Kind: auth.KindAnonymous, Role: auth.RoleAdmin}, "owner"},
		{"부트스트랩", "owner", auth.Principal{Kind: auth.KindBootstrap}, "owner"},
		{"서버 안 호출", "owner", auth.Principal{}, "owner"},
		{"소유자 없음 · 관리자", "", dev("adm", auth.RoleAdmin), "adm"},
		{"소유자 없음 · 회원", "", dev("alice", auth.RoleMember), ""},
		{"소유자 없음 · 공용 토큰", "", auth.Principal{Kind: auth.KindShared, Role: auth.RoleAdmin}, ""},
	}
	for _, c := range cases {
		if got := DefaultAssignee(c.p, c.owner); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
}

// TestLabelHumanDefaultFollowsCanAssign 는 꼬리표 쓰기가 빈 카드의 담당자를 채울 때 /assign 의 판정을 돌아가지 않는지 두 엔진에서
// 잰다: 회원은 자기를 못 앉히고(소유자), 관리자는 자기다. 역할은 게이트 시각의 주체가 아니라 쓰기 Tx 안에서 다시 읽은 계정 행에서
// 온다 - 강등된 관리자는 소유자에게, 승격된 회원은 자기에게.
func TestLabelHumanDefaultFollowsCanAssign(t *testing.T) {
	for _, e := range bothLedgers() {
		t.Run(e.name, func(t *testing.T) {
			f := newHumanFixture(t, e, true)
			rawExec(t, f.st, `INSERT INTO account(id, login, display_name, role, created_at) VALUES ('adm', 'adm', 'adm', 'admin', '2026-01-01T00:00:00.000000Z')`)
			for _, id := range []string{"a1", "a2", "a3", "a4"} {
				if err := f.st.AddItem(context.Background(), model.Item{Project: "p", ID: id, Title: "t", Body: "b", CreatedAt: time.Now()}); err != nil {
					t.Fatal(err)
				}
			}
			human := func(ctx context.Context, id string) string {
				t.Helper()
				if _, err := f.s.SetLabels(ctx, LabelInput{Project: "p", ItemID: id, Add: []string{judge.StatusHuman}}); err != nil {
					t.Fatalf("%s: %v", id, err)
				}
				return f.item(t, id).Assignee
			}
			if got := human(asAccount("alice", auth.RoleMember), "a1"); got != store.OwnerAccountID {
				t.Errorf("회원 → %q, want 소유자", got)
			}
			if got := human(asAccount("adm", auth.RoleAdmin), "a2"); got != "adm" {
				t.Errorf("관리자 → %q, want adm", got)
			}
			rawExec(t, f.st, `UPDATE account SET role = 'member' WHERE id = 'adm'`,
				`UPDATE account SET role = 'admin' WHERE id = 'alice'`)
			if got := human(asAccount("adm", auth.RoleAdmin), "a3"); got != store.OwnerAccountID {
				t.Errorf("강등된 관리자(게이트 시각 admin) → %q, want 소유자", got)
			}
			if got := human(asAccount("alice", auth.RoleMember), "a4"); got != "alice" {
				t.Errorf("승격된 회원(게이트 시각 member) → %q, want alice", got)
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
			if !slices.Equal(it.Labels, []string{judge.StatusHuman, judge.StatusRunning}) || it.Assignee != store.OwnerAccountID ||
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
// 출처 · 띄운 세션 칸을 NULL 로 바꿔 쓰지 않는지 잰다. 전환 단계 주체는 「처음부터 미등록」(옛 동작, 칸만 빈다)과 「잠금 앞에서 있다가
// 지워짐」(404)을 가른다 - 그 둘을 가르는 것이 잠금 앞의 probeWriter 다.
func TestRequireWriterRefusesAVanishedSession(t *testing.T) {
	for _, e := range bothLedgers() {
		t.Run(e.name, func(t *testing.T) {
			f := newHumanFixture(t, e, true)
			run := func(ctx context.Context, pr writeProbe) (writer, error) {
				var w writer
				err := f.st.Tx(ctx, func(tx *store.Tx) error {
					var err error
					w, err = f.s.requireWriter(ctx, tx, pr)
					return err
				})
				return w, err
			}
			var nf *store.NotFoundError
			if _, err := run(aliceDevice(), writeProbe{sessionID: "gone-session"}); !errors.As(err, &nf) || nf.Kind != store.NFSession {
				t.Fatalf("기기 주체 err = %v, want 세션 없음", err)
			}
			// 전환 단계 주체: 처음부터 없던 세션은 옛 동작 - 칸이 비는 것뿐이다
			pr, err := f.s.probeWriter(sharedCtx(), "gone-session")
			if err != nil || pr.seen {
				t.Fatalf("없는 세션의 잠금 앞 관측 = %+v, %v", pr, err)
			}
			w, err := run(sharedCtx(), pr)
			if err != nil || w.session != "" {
				t.Fatalf("전환 단계 주체 · 처음부터 없음 = %q, %v", w.session, err)
			}
			// 잠금 앞에서 있던 세션이 잠금 안에서 없으면 404 다
			if pr, err = f.s.probeWriter(sharedCtx(), f.sess); err != nil || !pr.seen {
				t.Fatalf("있는 세션의 잠금 앞 관측 = %+v, %v", pr, err)
			}
			if _, err := run(sharedCtx(), writeProbe{sessionID: "gone-session", seen: true}); !errors.As(err, &nf) || nf.Kind != store.NFSession {
				t.Fatalf("전환 단계 주체 · 확인 뒤 지워짐 err = %v, want 세션 없음", err)
			}
			// 잠금 앞에서 있고 지금도 있으면 그 세션이다
			if w, err := run(sharedCtx(), pr); err != nil || w.session != f.sess {
				t.Fatalf("전환 단계 주체 · 있음 = %q, %v", w.session, err)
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

// TestAuthorizeAssignJudgesTheRecordedHandoff 는 멱등 재생 앞 재판정이 넘기기 갈래를 원장의 지금 담당자가 아니라 저장된 응답의
// before(처음 처리가 본 담당자)로 재는지 본다: 넘긴 사람의 재시도는 통과하고, 그 뒤 카드를 받은 사람은 자기가 안 한 넘기기의
// 성공을 못 받으며, 넘긴 사람이 그 사이 꺼졌으면 401 이다. 관리자 · 소유자는 before 와 상관없이 통과한다.
func TestAuthorizeAssignJudgesTheRecordedHandoff(t *testing.T) {
	for _, e := range bothLedgers() {
		t.Run(e.name, func(t *testing.T) {
			f := newHumanFixture(t, e, true)
			rawExec(t, f.st, `UPDATE item SET assignee = 'bob' WHERE id = 'x'`)
			bob := asAccount("bob", auth.RoleMember)
			res, err := f.s.Assign(bob, AssignInput{Project: "p", ItemID: "x", Login: "alice"})
			if err != nil || res.Before != "bob" {
				t.Fatalf("넘기기 = %+v, %v", res, err)
			}
			var forbidden *AssignForbiddenError
			if err := f.s.AuthorizeAssign(bob, "p", "x", res.Before); err != nil {
				t.Errorf("넘긴 사람의 재생 = %v, want 통과", err)
			}
			if err := f.s.AuthorizeAssign(aliceDevice(), "p", "x", res.Before); !errors.As(err, &forbidden) {
				t.Errorf("받은 사람(지금 담당자)의 재생 = %v, want 403", err)
			}
			if err := f.s.AuthorizeAssign(bob, "p", "x", ""); !errors.As(err, &forbidden) {
				t.Errorf("before 없는 회원의 재생 = %v, want 403", err)
			}
			if err := f.s.AuthorizeAssign(asAccount("owner", auth.RoleMember), "p", "x", ""); err != nil {
				t.Errorf("소유자의 재생 = %v, want 통과", err)
			}
			var nf *store.NotFoundError
			if err := f.s.AuthorizeAssign(bob, "p", "nope", res.Before); !errors.As(err, &nf) {
				t.Errorf("없는 항목의 재생 = %v, want 404", err)
			}
			rawExec(t, f.st, `UPDATE account SET disabled_at = '2026-01-02T00:00:00.000000Z' WHERE id = 'bob'`)
			if err := f.s.AuthorizeAssign(bob, "p", "x", res.Before); !errors.Is(err, auth.ErrActorGone) {
				t.Errorf("꺼진 넘긴 사람의 재생 = %v, want ErrActorGone", err)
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
			// 재생 앞 재판정도 Tx 안에서 다시 읽은 주체로 같은 규칙(CanAssign)을 잰다 - 강등된 alice 는 관리자 갈래로 못 지난다
			if err := f.s.AuthorizeAssign(ctx, "p", "x", ""); !errors.As(err, &forbidden) {
				t.Errorf("AuthorizeAssign(강등된 관리자) = %v, want 403", err)
			}
			if got := f.item(t, "x").Assignee; got != "bob" {
				t.Errorf("담당자 = %q", got)
			}
		})
	}
}

// TestFinishSkipsAFollowupWhoseLabelsAreRefused 는 후속 하나의 꼬리표가 거절(담당자로 정할 계정이 없다 · 사람 상태가 둘이다)이면 그
// 후속만 건너뛰고(SkippedFollowups · item.followup_skipped) 판단과 다른 후속은 남는지 잰다 - 후속 하나 때문에 판단이 죽지 않는다.
func TestFinishSkipsAFollowupWhoseLabelsAreRefused(t *testing.T) {
	s, st := newSvc(t) // 계정이 없는 원장 - 사람 차례 후속의 담당자를 정할 계정이 없다
	repo, wt := newRepoWithWorktree(t, "feat")
	me := openSession(t, s, "p", repo, wt, "cc-1", "트랙")
	addItem(t, s, "p", "w", nil, nil)
	claimed(t, s, "p", me.Session.ID, "w")
	res, err := s.Finish(ctx(), FinishInput{
		Project: "p", SessionID: me.Session.ID, ItemID: "w",
		Outcome: model.ItemDone, Title: "w", Body: "①…②…③…④…",
		Followups: []FollowupInput{
			{ID: "human", Title: "사람", Body: "b", Labels: []string{"status:human"}},
			{ID: "both", Title: "둘", Body: "b", Labels: []string{"status:human", "status:human-done"}},
			{ID: "plain", Title: "보통", Body: "b", Labels: []string{"m"}},
		},
	})
	if err != nil {
		t.Fatalf("후속 꼬리표 거절이 판단까지 죽였다: %v", err)
	}
	if !slices.Equal(res.SkippedFollowups, []string{"human", "both"}) || len(res.Followups) != 1 || res.Followups[0].ID != "plain" {
		t.Fatalf("skipped=%v followups=%v", res.SkippedFollowups, res.Followups)
	}
	if n := countRows(t, st, `SELECT count(*) FROM judgment`); n != 1 {
		t.Errorf("판단 %d건", n)
	}
	if n := countRows(t, st, `SELECT count(*) FROM item WHERE id IN ('human', 'both')`); n != 0 {
		t.Errorf("건너뛴 후속이 %d건 만들어졌다", n)
	}
	if n := countRows(t, st, `SELECT count(*) FROM event WHERE kind = 'item.followup_skipped'`); n != 2 {
		t.Errorf("item.followup_skipped %d건", n)
	}
	if n := countRows(t, st, `SELECT count(*) FROM judgment_link WHERE target_id IN ('human', 'both')`); n != 0 {
		t.Errorf("건너뛴 후속에 판단 링크 %d건", n)
	}
}

// TestWriteRefusesASessionDeletedAfterTheGate 는 세션을 처음 본 뒤(관문을 지난 뒤) 쓰기 Tx 에 들기 전에 그 세션이 지워지면 add · label 이
// 404 이고 원장이 그대로인지 두 엔진에서 잰다(전환 단계 주체). 관문 뒤에 세션을 다시 재면 이 창의 삭제를 「처음부터 미등록」으로
// 오인해 출처 칸이 빈 성공이 된다 - 처음 본 값(probeWriter)을 Tx 까지 넘기는 것이 이 시험의 몫이다.
func TestWriteRefusesASessionDeletedAfterTheGate(t *testing.T) {
	for _, e := range bothLedgers() {
		t.Run(e.name, func(t *testing.T) {
			f := newHumanFixture(t, e, true)
			f.s.afterGate = func() { rawExec(t, f.st, `DELETE FROM session WHERE id = '`+f.sess+`'`) }
			before := f.events(t, "item.label")
			var nf *store.NotFoundError
			_, err := f.s.SetLabels(sharedCtx(), LabelInput{Project: "p", SessionID: f.sess, ItemID: "x", Add: []string{"m"}})
			if !errors.As(err, &nf) || nf.Kind != store.NFSession {
				t.Fatalf("label err = %v, want 세션 없음", err)
			}
			if it := f.item(t, "x"); len(it.Labels) != 0 {
				t.Errorf("거절됐는데 꼬리표가 바뀌었다: %v", it.Labels)
			}
			if got := f.events(t, "item.label"); got != before {
				t.Errorf("item.label %d → %d", before, got)
			}
			// add: 세션을 다시 열고 같은 창에서 지운다
			sess, _, err := f.st.OpenSession(context.Background(), "p", "m", "/wt2", "cc2", "라벨2", time.Time{})
			if err != nil {
				t.Fatal(err)
			}
			f.s.afterGate = func() { rawExec(t, f.st, `DELETE FROM session WHERE id = '`+sess.ID+`'`) }
			_, err = f.s.AddItem(sharedCtx(), AddItemInput{Project: "p", ID: "y", Title: "t", Body: "b", SessionID: sess.ID})
			if !errors.As(err, &nf) || nf.Kind != store.NFSession {
				t.Fatalf("add err = %v, want 세션 없음", err)
			}
			if _, err := f.st.GetItem(context.Background(), "p", "y"); !errors.Is(err, store.ErrNotFound) {
				t.Errorf("거절된 add 가 항목을 만들었다: %v", err)
			}
		})
	}
}

// finishEventPayload 는 그 세션의 하나뿐인 item.finish 의 count · attempted 다.
func finishEventPayload(t *testing.T, st *store.Store, session string) (count, attempted int) {
	t.Helper()
	evs, err := st.ListSessionEvents(context.Background(), session, "item.finish", time.Time{})
	if err != nil || len(evs) != 1 {
		t.Fatalf("item.finish 이벤트가 %d건이다(err=%v)", len(evs), err)
	}
	var p struct {
		Count     *int `json:"count"`
		Attempted *int `json:"attempted"`
	}
	if err := json.Unmarshal([]byte(evs[0].Payload), &p); err != nil || p.Count == nil || p.Attempted == nil {
		t.Fatalf("payload %s 를 못 읽었다: %v", evs[0].Payload, err)
	}
	return *p.Count, *p.Attempted
}

// TestFinishSkipsFollowupsAfterARefusedFollowup 은 꼬리표 거절로 빠진 후속을 선행(after)으로 가리키는 같은 요청의 후속이 사슬로 함께
// 빠지고(만들면 아무도 집을 수 없다) 좌표 · 사유가 원장에 남으며, item.finish 의 count 가 실제로 만든 수인지 잰다.
func TestFinishSkipsFollowupsAfterARefusedFollowup(t *testing.T) {
	s, st := newSvc(t) // 계정이 없는 원장 - 사람 차례 후속은 거절된다
	repo, wt := newRepoWithWorktree(t, "feat")
	me := openSession(t, s, "p", repo, wt, "cc-1", "트랙")
	addItem(t, s, "p", "w", nil, nil)
	claimed(t, s, "p", me.Session.ID, "w")
	res, err := s.Finish(ctx(), FinishInput{
		Project: "p", SessionID: me.Session.ID, ItemID: "w",
		Outcome: model.ItemDone, Title: "w", Body: "①…②…③…④…",
		Followups: []FollowupInput{
			{ID: "c", Title: "셋째", Body: "b", After: []model.After{{Item: "b"}}}, // 사슬: 앞에 와도 빠진다
			{ID: "a", Title: "사람", Body: "b", Labels: []string{"status:human"}},
			{ID: "b", Title: "둘째", Body: "b", After: []model.After{{Item: "a"}}},
			{ID: "d", Title: "보통", Body: "b"},
		},
	})
	if err != nil {
		t.Fatalf("마무리 실패: %v", err)
	}
	if !slices.Equal(res.SkippedFollowups, []string{"a", "b", "c"}) || len(res.Followups) != 1 || res.Followups[0].ID != "d" {
		t.Fatalf("skipped=%v followups=%v", res.SkippedFollowups, res.Followups)
	}
	if n := countRows(t, st, `SELECT count(*) FROM item WHERE id IN ('a', 'b', 'c')`); n != 0 {
		t.Errorf("빠진 후속 · 그 뒤 후속이 %d건 만들어졌다", n)
	}
	if n := countRows(t, st, `SELECT count(*) FROM event WHERE kind = 'item.followup_skipped' AND payload LIKE '%"after":"p/a"%' AND payload LIKE '%"item":"b"%'`); n != 1 {
		t.Errorf("b 의 건너뜀(선행 p/a) 기록 %d건", n)
	}
	if n := countRows(t, st, `SELECT count(*) FROM event WHERE kind = 'item.followup_skipped' AND payload LIKE '%"after":"p/b"%' AND payload LIKE '%"item":"c"%'`); n != 1 {
		t.Errorf("c 의 건너뜀(선행 p/b) 기록 %d건", n)
	}
	if count, attempted := finishEventPayload(t, st, me.Session.ID); count != 1 || attempted != 4 {
		t.Errorf("item.finish count=%d attempted=%d, want 1 · 4", count, attempted)
	}
}

// TestFinishCountsOnlyCreatedFollowups 는 후속이 모두 꼬리표 거절로 빠지면 item.finish 의 count 가 0 인지(계획값 1 이 아니다) 잰다 -
// 재생산율 R 의 분자다(store.QueueReproduction).
func TestFinishCountsOnlyCreatedFollowups(t *testing.T) {
	s, st := newSvc(t)
	repo, wt := newRepoWithWorktree(t, "feat")
	me := openSession(t, s, "p", repo, wt, "cc-1", "트랙")
	addItem(t, s, "p", "w", nil, nil)
	claimed(t, s, "p", me.Session.ID, "w")
	if _, err := s.Finish(ctx(), FinishInput{
		Project: "p", SessionID: me.Session.ID, ItemID: "w",
		Outcome: model.ItemDone, Title: "w", Body: "①…②…③…④…",
		Followups: []FollowupInput{{ID: "a", Title: "사람", Body: "b", Labels: []string{"status:human"}}},
	}); err != nil {
		t.Fatalf("마무리 실패: %v", err)
	}
	if count, attempted := finishEventPayload(t, st, me.Session.ID); count != 0 || attempted != 1 {
		t.Errorf("item.finish count=%d attempted=%d, want 0 · 1", count, attempted)
	}
	if rep, err := st.QueueReproduction(context.Background(), "p", 10); err != nil || rep.Followups != 0 {
		t.Errorf("재생산율 분자 = %+v, %v - 만든 것이 0 이면 0 이다", rep, err)
	}
}

// assignRefusal 은 err 가 그 코드의 담당자 거절(409)이면 그 오류다. 아니면 시험을 멈춘다.
func assignRefusal(t *testing.T, err error, code string) *AssignRefusedError {
	t.Helper()
	var refused *AssignRefusedError
	if !errors.As(err, &refused) || refused.Code != code {
		t.Fatalf("err = %v, want 409 %s", err, code)
	}
	return refused
}

// TestLabelHumanRefusesADisabledOwner 는 기본 담당자로 정한 소유자 계정이 꺼져 있으면 꼬리표 쓰기(label · add)가 `fd assign` 과 같은
// 409 assignee_disabled 로 서고 원장이 그대로인지 두 엔진에서 잰다 - 회원 · 공용 토큰 두 갈래. 판정은 쓰기 Tx 안에서 다시 읽은 계정 행이라
// 다시 켜면 같은 쓰기가 선다. 자기 계정이 기본값인 관리자는 소유자가 꺼져 있어도 선다.
func TestLabelHumanRefusesADisabledOwner(t *testing.T) {
	for _, e := range bothLedgers() {
		t.Run(e.name, func(t *testing.T) {
			f := newHumanFixture(t, e, true)
			rawExec(t, f.st,
				`INSERT INTO account(id, login, display_name, role, created_at) VALUES ('adm', 'adm', 'adm', 'admin', '2026-01-01T00:00:00.000000Z')`,
				`UPDATE account SET disabled_at = '2026-01-02T00:00:00.000000Z' WHERE id = 'owner'`)
			labels, adds := f.events(t, "item.label"), f.events(t, "item.add")
			for name, c := range map[string]context.Context{"회원": aliceDevice(), "공용 토큰": sharedCtx()} {
				in := LabelInput{Project: "p", ItemID: "x", Add: []string{judge.StatusHuman}}
				if name == "회원" {
					in.SessionID = f.sess
				}
				_, err := f.s.SetLabels(c, in)
				if r := assignRefusal(t, err, CodeAssigneeDisabled); r.Guidance != disabledOwnerGuidance {
					t.Errorf("%s 안내 = %q", name, r.Guidance)
				}
				_, err = f.s.AddItem(c, AddItemInput{Project: "p", ID: "y", Title: "t", Body: "b", Labels: []string{"status:owner"}})
				assignRefusal(t, err, CodeAssigneeDisabled)
			}
			if it := f.item(t, "x"); len(it.Labels) != 0 || it.Assignee != "" {
				t.Errorf("거절됐는데 바뀌었다: %v / %q", it.Labels, it.Assignee)
			}
			if n := countRows(t, f.st, `SELECT count(*) FROM item WHERE id = 'y'`); n != 0 {
				t.Errorf("거절된 add 가 항목 %d건을 만들었다", n)
			}
			if l, a := f.events(t, "item.label"), f.events(t, "item.add"); l != labels || a != adds {
				t.Errorf("거절이 이벤트를 남겼다: item.label %d → %d, item.add %d → %d", labels, l, adds, a)
			}
			// 관리자는 자기 계정이 기본값이다 - 꺼진 소유자와 상관없다
			if _, err := f.s.AddItem(asAccount("adm", auth.RoleAdmin), AddItemInput{Project: "p", ID: "z", Title: "t", Body: "b",
				Labels: []string{judge.StatusHuman}}); err != nil {
				t.Fatalf("관리자 add = %v", err)
			}
			if got := f.item(t, "z").Assignee; got != "adm" {
				t.Errorf("관리자 add 담당자 = %q, want adm", got)
			}
			rawExec(t, f.st, `UPDATE account SET disabled_at = NULL WHERE id = 'owner'`)
			if _, err := f.s.SetLabels(sharedCtx(), LabelInput{Project: "p", ItemID: "x", Add: []string{judge.StatusHuman}}); err != nil {
				t.Fatalf("소유자를 켠 뒤 = %v", err)
			}
			if got := f.item(t, "x").Assignee; got != store.OwnerAccountID {
				t.Errorf("소유자를 켠 뒤 담당자 = %q", got)
			}
		})
	}
}

// bootstrapGuided · adminGuided 는 no_assignee_account 안내가 어느 길(첫 관리자 만들기 · 관리자가 직접 정하기)을 가리키는가다.
// 시험이 기대값을 noAssigneeGuidance 로 다시 지으면 그 함수의 갈래를 합쳐도 같은 값끼리 맞아 초록이 된다 - 글로 잰다.
func bootstrapGuided(g string) bool {
	return strings.Contains(g, "fd admin bootstrap --login") && !strings.Contains(g, "fd assign")
}

func adminGuided(g string) bool {
	return strings.Contains(g, "fd assign") && strings.Contains(g, judge.StatusHuman) && !strings.Contains(g, "fd admin bootstrap --login")
}

// TestNoAssigneeGuidance 는 담당자로 정할 계정이 없을 때의 안내가 부트스트랩이 서는 조건(관리자 0명)으로 갈리는지 잰다.
func TestNoAssigneeGuidance(t *testing.T) {
	zero, some := noAssigneeGuidance(0), noAssigneeGuidance(1)
	if !bootstrapGuided(zero) {
		t.Errorf("관리자 0명 = %q", zero)
	}
	if !adminGuided(some) {
		t.Errorf("관리자 있음 = %q", some)
	}
	if noAssigneeGuidance(3) != some {
		t.Errorf("관리자 수가 1 넘으면 같은 안내다")
	}
}

// TestLabelHumanWithoutOwnerRecordGuidesByAdmins 는 소유자 확정 기록이 없는 원장의 409 no_assignee_account 안내를 두 엔진에서 잰다:
// 관리자가 있으면(부트스트랩이 거절된다) 관리자가 직접 정하라는 안내, 관리자 0명이면(계정이 있어도) 부트스트랩 안내다. 어느 쪽이든
// 원장 변화 0 이고, 관리자 주체는 자기 계정으로 선다.
func TestLabelHumanWithoutOwnerRecordGuidesByAdmins(t *testing.T) {
	for _, e := range bothLedgers() {
		t.Run(e.name, func(t *testing.T) {
			f := newHumanFixture(t, e, false)
			// 회원만 있는 원장(관리자 0명) - 부트스트랩이 선다
			rawExec(t, f.st, `INSERT INTO account(id, login, display_name, role, created_at) VALUES ('alice', 'alice', 'alice', 'member', '2026-01-01T00:00:00.000000Z')`)
			before := f.events(t, "item.label")
			label := func(c context.Context) error {
				_, err := f.s.SetLabels(c, LabelInput{Project: "p", ItemID: "x", Add: []string{judge.StatusHuman}})
				return err
			}
			if r := assignRefusal(t, label(sharedCtx()), CodeNoAssigneeAccount); !bootstrapGuided(r.Guidance) {
				t.Errorf("관리자 0명 안내 = %q", r.Guidance)
			}
			// 관리자는 있는데 소유자 기록이 없다(020 의 owner 도 부트스트랩 기록도 없다)
			rawExec(t, f.st, `INSERT INTO account(id, login, display_name, role, created_at) VALUES ('adm', 'adm', 'adm', 'admin', '2026-01-01T00:00:00.000000Z')`)
			for name, c := range map[string]context.Context{"회원": asAccount("alice", auth.RoleMember), "공용 토큰": sharedCtx()} {
				if r := assignRefusal(t, label(c), CodeNoAssigneeAccount); !adminGuided(r.Guidance) {
					t.Errorf("%s: 관리자 있음 안내 = %q", name, r.Guidance)
				}
			}
			if it := f.item(t, "x"); len(it.Labels) != 0 || it.Assignee != "" {
				t.Errorf("거절됐는데 바뀌었다: %v / %q", it.Labels, it.Assignee)
			}
			if got := f.events(t, "item.label"); got != before {
				t.Errorf("거절이 item.label 을 남겼다 %d → %d", before, got)
			}
			// 안내대로 관리자 토큰으로 달면 그 관리자가 담당자다
			if err := label(asAccount("adm", auth.RoleAdmin)); err != nil {
				t.Fatalf("관리자 = %v", err)
			}
			if got := f.item(t, "x").Assignee; got != "adm" {
				t.Errorf("관리자 담당자 = %q", got)
			}
		})
	}
}

// TestFinishSkipsFollowupsTheDefaultAssigneeRefuses 는 finish 후속의 담당자 기본값 거절 - 꺼진 소유자(assignee_disabled), 관리자는
// 있는데 소유자 기록이 없는 원장(no_assignee_account) - 이 판단을 롤백하지 않고 그 후속만 건너뛰며 사유를 남기는지 두 엔진에서 잰다.
func TestFinishSkipsFollowupsTheDefaultAssigneeRefuses(t *testing.T) {
	cases := []struct {
		name, setup, why string
	}{
		{"꺼진 소유자", `INSERT INTO account(id, login, display_name, role, created_at, disabled_at) VALUES ('owner', 'owner', 'owner', 'admin', '2026-01-01T00:00:00.000000Z', '2026-01-02T00:00:00.000000Z')`, "꺼져 있다"},
		{"소유자 기록 없음", `INSERT INTO account(id, login, display_name, role, created_at) VALUES ('adm', 'adm', 'adm', 'admin', '2026-01-01T00:00:00.000000Z')`, "담당자로 정할 계정이 없다"},
	}
	for _, e := range bothLedgers() {
		for _, c := range cases {
			t.Run(e.name+"/"+c.name, func(t *testing.T) {
				s, st := e.open(t)
				repo, wt := newRepoWithWorktree(t, "feat")
				me := openSession(t, s, "p", repo, wt, "cc-1", "트랙")
				addItem(t, s, "p", "w", nil, nil)
				claimed(t, s, "p", me.Session.ID, "w")
				rawExec(t, st, c.setup)
				res, err := s.Finish(ctx(), FinishInput{
					Project: "p", SessionID: me.Session.ID, ItemID: "w",
					Outcome: model.ItemDone, Title: "w", Body: "①…②…③…④…",
					Followups: []FollowupInput{
						{ID: "human", Title: "사람", Body: "b", Labels: []string{"status:owner"}},
						{ID: "plain", Title: "보통", Body: "b"},
					},
				})
				if err != nil {
					t.Fatalf("담당자 거절이 판단까지 죽였다: %v", err)
				}
				if !slices.Equal(res.SkippedFollowups, []string{"human"}) || len(res.Followups) != 1 || res.Followups[0].ID != "plain" {
					t.Fatalf("skipped=%v followups=%v", res.SkippedFollowups, res.Followups)
				}
				if n := countRows(t, st, `SELECT count(*) FROM judgment`); n != 1 {
					t.Errorf("판단 %d건", n)
				}
				if n := countRows(t, st, `SELECT count(*) FROM item WHERE id = 'human'`); n != 0 {
					t.Errorf("건너뛴 후속이 %d건 만들어졌다", n)
				}
				if n := countRows(t, st, `SELECT count(*) FROM event WHERE kind = 'item.followup_skipped' AND payload LIKE '%"item":"human"%' AND payload LIKE '%`+c.why+`%'`); n != 1 {
					t.Errorf("건너뜀 기록(사유 %q) %d건", c.why, n)
				}
			})
		}
	}
}

// TestApplyConventionJudgesTheOwnerLikeALabelWrite 는 규약 이관이 빈 담당자를 소유자로 채울 때 꼬리표 쓰기의 기본값과 같은 판정을
// 지나는지 두 엔진에서 잰다: 꺼진 소유자는 409 assignee_disabled, 관리자는 있는데 소유자 기록이 없으면 관리자 안내의
// no_assignee_account, 채울 카드 없이 남은 위반(022 이전 행)의 거절도 같은 안내다. 어느 쪽이든 한 Tx 라 아무것도 안 바뀐다.
func TestApplyConventionJudgesTheOwnerLikeALabelWrite(t *testing.T) {
	for _, e := range bothLedgers() {
		t.Run(e.name, func(t *testing.T) {
			f := newHumanFixture(t, e, true)
			bg := context.Background()
			rawExec(t, f.st, `UPDATE item SET labels = '["status:owner"]' WHERE id = 'x'`,
				`UPDATE account SET disabled_at = '2026-01-02T00:00:00.000000Z' WHERE id = 'owner'`)
			_, err := f.s.ApplyConvention(bg, false, false, "시험")
			if r := assignRefusal(t, err, CodeAssigneeDisabled); r.Guidance != disabledOwnerGuidance {
				t.Errorf("꺼진 소유자 안내 = %q", r.Guidance)
			}
			if it := f.item(t, "x"); !slices.Equal(it.Labels, []string{"status:owner"}) || it.Assignee != "" {
				t.Errorf("거절됐는데 바뀌었다: %v / %q", it.Labels, it.Assignee)
			}
			// 소유자 기록을 없앤다(020 의 owner 를 지운다) - 관리자 adm 은 남는다
			rawExec(t, f.st, `INSERT INTO account(id, login, display_name, role, created_at) VALUES ('adm', 'adm', 'adm', 'admin', '2026-01-01T00:00:00.000000Z')`,
				`UPDATE machine SET account_id = NULL WHERE account_id = 'owner'`,
				`UPDATE session SET account_id = NULL WHERE account_id = 'owner'`,
				`DELETE FROM account WHERE id = 'owner'`)
			_, err = f.s.ApplyConvention(bg, false, false, "시험")
			if r := assignRefusal(t, err, CodeNoAssigneeAccount); !adminGuided(r.Guidance) {
				t.Errorf("소유자 기록 없음 안내 = %q", r.Guidance)
			}
			// 채울 옛 카드가 없고 022 이전의 새 이름 행만 남았다 - 잔여 위반 거절도 같은 안내다
			drop := `DROP TRIGGER item_human_needs_assignee_insert`
			if e.name == "postgres" {
				drop += ` ON item`
			}
			rawExec(t, f.st, `UPDATE item SET labels = '[]' WHERE id = 'x'`, drop,
				`INSERT INTO item(project, id, title, body, paths, labels, state, created_at) VALUES
				 ('p', 'h', 't', 'b', '[]', '["status:human"]', 'open', '2026-01-01T00:00:00.000000Z')`)
			_, err = f.s.ApplyConvention(bg, false, false, "시험")
			var refused *ConventionRefusedError
			if !errors.As(err, &refused) || !adminGuided(refused.Reason) {
				t.Errorf("잔여 위반 err = %v, want 관리자 안내", err)
			}
			if got := f.events(t, store.EventItemConvention); got != 0 {
				t.Errorf("기록 %d 건", got)
			}
		})
	}
}
