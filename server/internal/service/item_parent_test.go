package service

import (
	"context"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"strings"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/store"
)

// 카드 부모 쓰기(SetItemParent)의 서비스 몫을 잰다: 거절은 원장 변화 0, 부모 칸 · item.parent 기록 · 멱등 기록은 한 트랜잭션,
// expected_parent 의 세 상태는 펴진 최종 부모로 unchanged 를 먼저 정한 뒤 지금 부모와 맞대고, 인가는 카드 고정과 같은 계정 주체 표다.

// parentFixture 는 humanFixture(프로젝트 p · alice 의 기기 m · 그 세션)에 카드 root · mid(root 의 자식) · kid · other 와 명부 밖
// 프로젝트 q 의 카드 q1 을 더한다.
type parentFixture struct {
	humanFixture
}

func newParentFixture(t *testing.T) parentFixture {
	t.Helper()
	f := newHumanFixture(t, true)
	c := context.Background()
	rawExec(t, f.st, `INSERT INTO web_session(id_hash, account_id, created_at, expires_at, last_seen_at)
		VALUES ('wh', 'alice', '2026-01-01T00:00:00.000000Z', '2999-01-01T00:00:00.000000Z', '2026-01-01T00:00:00.000000Z')`)
	if err := f.st.UpsertProject(c, model.Project{ID: "q", Path: "/nope/q", DefaultBranch: "main"}); err != nil {
		t.Fatal(err)
	}
	for _, it := range []model.Item{{Project: "p", ID: "root"}, {Project: "p", ID: "mid"}, {Project: "p", ID: "kid"},
		{Project: "p", ID: "other"}, {Project: "q", ID: "q1"}} {
		it.Title, it.Body, it.CreatedAt = "t", "b", time.Now()
		if err := f.st.AddItem(c, it); err != nil {
			t.Fatal(err)
		}
	}
	rawExec(t, f.st, `UPDATE item SET parent_id = 'root' WHERE project = 'p' AND id = 'mid'`)
	return parentFixture{f}
}

// ledger 는 부모 쓰기가 건드릴 수 있는 자리다: 부모 칸 전부 · item.parent 기록 수 · 멱등 기록 수.
func (f parentFixture) ledger(t *testing.T) string {
	t.Helper()
	rows, err := f.st.DB().Query(`SELECT project || '/' || id || '=' || COALESCE(parent_project, '-') || ':' || COALESCE(parent_id, '-')
		FROM item ORDER BY project, id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var cells []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatal(err)
		}
		cells = append(cells, s)
	}
	return fmt.Sprintf("부모 %s · 기록 %d · 멱등 %d", strings.Join(cells, " "),
		countRows(t, f.st, `SELECT count(*) FROM event WHERE kind = 'item.parent'`), countRows(t, f.st, `SELECT count(*) FROM idempotency`))
}

func (f parentFixture) parentOf(t *testing.T, id string) string {
	t.Helper()
	var p *string
	if err := f.st.DB().QueryRow(`SELECT parent_id FROM item WHERE project = 'p' AND id = $1`, id).Scan(&p); err != nil {
		t.Fatal(err)
	}
	if p == nil {
		return "-"
	}
	return *p
}

func pref(id string) *model.ItemRef { return &model.ItemRef{Item: id} }

func attach(id, parent string) ItemParentInput {
	return ItemParentInput{Project: "p", ItemID: id, Parent: pref(parent)}
}

func detach(id string) ItemParentInput {
	return ItemParentInput{Project: "p", ItemID: id, Detach: true}
}

func expecting(in ItemParentInput, parent *model.ItemRef) ItemParentInput {
	in.Expected = &ParentExpect{Parent: parent}
	return in
}

func keyedParent(in ItemParentInput, key string) ItemParentInput {
	in.Idem = TxIdem{Key: key, FP: "fp-" + key, ContentType: "application/json; charset=utf-8", TTL: time.Hour, Max: 64}
	return in
}

// parentCode 는 부모 쓰기 거절의 코드다(분류 표면이 내는 것과 같은 축).
func parentCode(err error) string {
	var ref *RefusedError
	var con *HumanActConflictError
	var gate *store.ParentGateError
	var pr *judge.ParentRefusal
	var sf *SessionForbiddenError
	var nf *store.NotFoundError
	switch {
	case err == nil:
		return ""
	case errors.As(err, &ref):
		return "refused"
	case errors.As(err, &con):
		return con.Code
	case errors.As(err, &gate):
		return gate.Code
	case errors.As(err, &pr):
		return pr.Code
	case errors.As(err, &sf):
		return "session_forbidden"
	case errors.Is(err, auth.ErrActorGone):
		return "actor_gone"
	case errors.As(err, &nf):
		return "not_found"
	}
	return "기타: " + err.Error()
}

// expected_parent 는 생략 · 「부모 없음」 · 좌표 셋이다. unchanged 는 펴진 최종 부모로 먼저 정하고(그러면 기대값과 무관하게 쓰기 0),
// 바꿀 때만 지금 부모와 맞댄다(요청한 부모가 아니라). 어긋나면 409 parent_mismatch 이고 원장 변화 0 이다.
func TestSetItemParentExpectedHasThreeStates(t *testing.T) {
	f := newParentFixture(t)
	d := aliceDevice()
	root := &model.ItemRef{Project: "p", Item: "root"}
	step := func(name string, in ItemParentInput, code, wantParent string) ItemParentResult {
		t.Helper()
		before := f.ledger(t)
		out, err := f.s.SetItemParent(d, in)
		if parentCode(err) != code {
			t.Fatalf("%s: %q(%v) - %q 여야 한다", name, parentCode(err), err, code)
		}
		if code != "" && f.ledger(t) != before {
			t.Fatalf("%s: 거절인데 원장이 바뀌었다\n  %s\n→ %s", name, before, f.ledger(t))
		}
		if got := f.parentOf(t, "kid"); got != wantParent {
			t.Fatalf("%s: kid 의 부모 %s(기대 %s)", name, got, wantParent)
		}
		return out.Result
	}
	// 생략: 맞대지 않는다.
	r := step("생략 · 붙이기", attach("kid", "root"), "", "root")
	if r.Before != nil || !model.SameRef(r.After, root) || r.Unchanged || r.Via != "cli" {
		t.Fatalf("붙이기 결과: %+v", r)
	}
	// 「부모 없음」 기대인데 지금 root: 409.
	step("부모 없음 기대 · 떼기", expecting(detach("kid"), nil), CodeParentMismatch, "root")
	// 좌표 기대(project 생략 = 카드의 프로젝트)가 맞으면 선다.
	step("좌표 기대 · 떼기", expecting(detach("kid"), pref("root")), "", "-")
	// 「부모 없음」 기대 · mid 로 붙이기: 펴져 root 의 자식이다.
	r = step("부모 없음 기대 · 펴지는 붙이기", expecting(attach("kid", "mid"), nil), "", "root")
	if !model.SameRef(r.After, root) || !model.SameRef(r.FlattenedFrom, &model.ItemRef{Project: "p", Item: "mid"}) {
		t.Fatalf("펴진 결과: %+v", r)
	}
	// 같은 요청을 다시: 최종 부모(root)가 지금 부모라 unchanged - 「부모 없음」 기대가 어긋나도 409 가 아니다.
	before := countRows(t, f.st, `SELECT count(*) FROM event WHERE kind = 'item.parent'`)
	if r = step("펴진 대상이 지금 부모", expecting(attach("kid", "mid"), nil), "", "root"); !r.Unchanged ||
		countRows(t, f.st, `SELECT count(*) FROM event WHERE kind = 'item.parent'`) != before {
		t.Fatalf("펴진 대상 = 지금 부모인데 unchanged 가 아니거나 기록이 남았다: %+v", r)
	}
	// 기대는 지금 부모와 맞댄다 - 요청 부모(mid)를 기대로 대면 지금(root)과 달라 409 다.
	step("요청 부모를 기대로", expecting(attach("kid", "other"), pref("mid")), CodeParentMismatch, "root")
	// 다른 프로젝트 좌표 기대는 그 프로젝트로 맞댄다(q/root 는 p/root 가 아니다).
	step("다른 프로젝트의 같은 id 기대", expecting(attach("kid", "other"), &model.ItemRef{Project: "q", Item: "root"}),
		CodeParentMismatch, "root")
	step("맞는 기대로 옮기기", expecting(attach("kid", "other"), root), "", "other")
}

// 인가는 카드 고정과 같은 계정 주체 표다(canWriteAsAccount): 계정의 기기 토큰 · 화면은 통과, 공용 토큰 · 무인증 · 기기 없는 기기 주체 ·
// 게이트를 안 지난 영값 주체는 403 parent_forbidden. 세션 관문(화면 + 세션 400 · 남의 기기 세션 403 · 없는 세션 404 · 범위 밖 403)과
// 꼴 거절(400)을 포함해 모든 거절이 원장 변화 0 이다.
func TestSetItemParentAuthzTableAndRefusals(t *testing.T) {
	f := newParentFixture(t)
	c := context.Background()
	if err := f.st.UpsertMachine(c, model.Machine{ID: "m2", Hostname: "h2"}); err != nil {
		t.Fatal(err)
	}
	rawExec(t, f.st, `UPDATE machine SET account_id = 'bob', token_hash = 'th-b' WHERE id = 'm2'`)
	bobs, _, err := f.st.OpenSession(c, "p", "m2", "/wt2", "cc2", "", time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	as := func(p auth.Principal) context.Context { return auth.WithPrincipal(context.Background(), p) }
	withSess := func(in ItemParentInput, s string) ItemParentInput { in.SessionID = s; return in }
	for _, cs := range []struct {
		name string
		ctx  context.Context
		in   ItemParentInput
		code string
	}{
		{"공용 토큰", sharedCtx(), attach("kid", "root"), store.CodeParentForbidden},
		{"무인증", as(auth.Principal{Kind: auth.KindAnonymous, Role: auth.RoleAdmin}), attach("kid", "root"), store.CodeParentForbidden},
		{"기기 없는 기기 주체", as(auth.Principal{Kind: auth.KindDevice, AccountID: "alice", Role: auth.RoleMember}), attach("kid", "root"),
			store.CodeParentForbidden},
		{"화면 밖 경로의 웹 주체", asAccount("alice", auth.RoleMember), attach("kid", "root"), store.CodeParentForbidden},
		{"영값 주체", context.Background(), attach("kid", "root"), store.CodeParentForbidden},
		{"공용 토큰 · 없는 카드", sharedCtx(), attach("nope", "root"), store.CodeParentForbidden},
		// 주체 판정이 세션 조회보다 먼저다 - 새 권한 없는 주체에게 세션이 있는지 없는지를 말하지 않는다.
		{"공용 토큰 · 없는 세션", sharedCtx(), withSess(attach("kid", "root"), "no-such"), store.CodeParentForbidden},
		{"계정 없는 기기 · 없는 세션", as(auth.Principal{Kind: auth.KindDevice, MachineID: "m2", Role: auth.RoleMember}),
			withSess(attach("kid", "root"), "no-such"), store.CodeParentForbidden},
		{"계정 없는 기기 · 남의 세션", as(auth.Principal{Kind: auth.KindDevice, MachineID: "m2", Role: auth.RoleMember}),
			withSess(attach("kid", "root"), f.sess), store.CodeParentForbidden},
		{"화면 + 세션", aliceScreen(), withSess(attach("kid", "root"), f.sess), "refused"},
		{"남의 기기 세션", aliceDevice(), withSess(attach("kid", "root"), bobs.ID), "session_forbidden"},
		{"없는 세션", aliceDevice(), withSess(attach("kid", "root"), "no-such"), "not_found"},
		{"세션 범위 밖 카드", aliceDevice(), withSess(ItemParentInput{Project: "q", ItemID: "q1", Detach: true}, f.sess), store.CodeSessionScope},
		{"부모 · 떼기 둘 다", aliceDevice(), ItemParentInput{Project: "p", ItemID: "kid", Parent: pref("root"), Detach: true}, "refused"},
		{"부모 · 떼기 둘 다 없음", aliceDevice(), ItemParentInput{Project: "p", ItemID: "kid"}, "refused"},
		{"빈 부모 item", aliceDevice(), attach("kid", ""), "refused"},
		{"공백 품은 부모", aliceDevice(), attach("kid", " root"), "refused"},
		{"공백 품은 기대", aliceDevice(), expecting(detach("kid"), pref("root ")), "refused"},
		{"빈 항목", aliceDevice(), attach(" ", "root"), "refused"},
		// 자식 id 도 원문 검사다 - 다듬으면 ' mid ' 가 실제 mid 의 부모를 뗀다(mid 는 root 의 자식이다).
		{"앞뒤 공백 품은 항목 떼기", aliceDevice(), detach(" mid "), "refused"},
		{"공백 품은 항목 붙이기", aliceDevice(), attach("kid ", "root"), "refused"},
		// 좌표의 project 도 원문 꼴이다 - 공백 · 제어 문자는 「부모 없음」 404 · parent_mismatch 409 가 아니라 400 이다.
		{"공백 품은 부모 프로젝트", aliceDevice(), ItemParentInput{Project: "p", ItemID: "kid", Parent: &model.ItemRef{Project: " p", Item: "root"}},
			"refused"},
		{"공백뿐인 부모 프로젝트", aliceDevice(), ItemParentInput{Project: "p", ItemID: "kid", Parent: &model.ItemRef{Project: "  ", Item: "root"}},
			"refused"},
		{"제어 문자 품은 기대 프로젝트", aliceDevice(), expecting(detach("mid"), &model.ItemRef{Project: "p\x1bq", Item: "root"}), "refused"},
		{"없는 카드", aliceDevice(), attach("nope", "root"), judge.CodeItemMissing},
		{"없는 부모", aliceDevice(), attach("kid", "ghost"), judge.CodeParentMissing},
		{"워크스페이스 밖 부모", aliceDevice(), ItemParentInput{Project: "p", ItemID: "kid", Parent: &model.ItemRef{Project: "q", Item: "q1"}},
			judge.CodeParentOutside},
		{"자식 있는 카드를 자식으로", aliceDevice(), attach("root", "other"), judge.CodeChildHasChildren},
	} {
		before := f.ledger(t)
		_, err := f.s.SetItemParent(cs.ctx, keyedParent(cs.in, "k-"+cs.name))
		if got := parentCode(err); got != cs.code {
			t.Errorf("%s: %q 여야 한다, %q(%v)", cs.name, cs.code, got, err)
		}
		if after := f.ledger(t); after != before {
			t.Errorf("%s: 거절했는데 원장이 바뀌었다\n  %s\n→ %s", cs.name, before, after)
		}
	}
	// 통과 두 갈래: 계정의 기기 토큰(via cli) · 화면(via web).
	for _, cs := range []struct {
		ctx context.Context
		in  ItemParentInput
		via string
	}{{aliceDevice(), attach("kid", "root"), "cli"}, {aliceScreen(), detach("kid"), "web"}} {
		out, err := f.s.SetItemParent(cs.ctx, cs.in)
		if err != nil || out.Result.Via != cs.via || out.Result.Unchanged {
			t.Fatalf("통과 %s: %+v %v", cs.via, out.Result, err)
		}
	}
	// 쓰기 트랜잭션 안의 재판정(store.Actor.Permit)도 같은 판정이다 - 밖 관문을 지난 주체의 칸은 잠금 안에서 바뀌지 않아 공개 입구로는
	// 이 겹만 못 세운다(카드 고정의 TestPinAuthzLayersEachRefuse 와 같은 까닭). 공용 주체로 같은 쓰기 자리를 직접 부른다.
	shared, _ := auth.FromContext(sharedCtx())
	err = f.st.Tx(c, func(tx *store.Tx) error {
		_, err := tx.SetParent(store.ParentWrite{Child: model.ItemRef{Project: "p", Item: "kid"},
			Parent: &model.ItemRef{Project: "p", Item: "root"}, Via: "cli", // store 의 부모 쓰기는 전체 좌표만 받는다(parent_bad_ref)
			Actor: store.Actor{Principal: shared, Permit: permitItemParent}})
		return err
	})
	if parentCode(err) != store.CodeParentForbidden {
		t.Fatalf("안 겹: %q(%v)", parentCode(err), err)
	}
}

// 같은 키의 재전송은 첫 응답 바이트이고 값을 되돌리지 않으며(그 사이 남이 떼었어도) 기록 0 이다. 재생도 지금 주체 관문을 지난다 -
// 계정이 꺼진 뒤의 같은 키는 거절이고 원장 그대로다.
func TestSetItemParentReplayIsTheFirstResponseAfterTheGate(t *testing.T) {
	f := newParentFixture(t)
	in := keyedParent(attach("kid", "root"), "K")
	first, err := f.s.SetItemParent(aliceDevice(), in)
	if err != nil || first.Replayed {
		t.Fatalf("첫 처리: %+v %v", first, err)
	}
	if _, err := f.s.SetItemParent(aliceDevice(), detach("kid")); err != nil {
		t.Fatal(err)
	}
	before := f.ledger(t)
	again, err := f.s.SetItemParent(aliceDevice(), in)
	if err != nil || !again.Replayed || string(again.Body) != string(first.Body) || again.Status != first.Status {
		t.Fatalf("재생: %+v %v", again, err)
	}
	if after := f.ledger(t); after != before || f.parentOf(t, "kid") != "-" {
		t.Fatalf("재생이 원장을 바꿨다(값을 되돌렸다)\n  %s\n→ %s", before, after)
	}
	other := in
	other.Idem.FP = "다른 요청"
	if _, err := f.s.SetItemParent(aliceDevice(), other); parentCode(err) != CodeIdempotencyConflict {
		t.Fatalf("같은 키 · 다른 요청: %v", err)
	}
	rawExec(t, f.st, `UPDATE account SET disabled_at = '2026-01-01T00:00:00Z' WHERE id = 'alice'`)
	if _, err := f.s.SetItemParent(aliceDevice(), in); parentCode(err) != "actor_gone" {
		t.Fatalf("꺼진 계정의 같은 키: %q(%v) - 재생 앞에서 거절해야 한다", parentCode(err), err)
	}
	if after := f.ledger(t); after != before {
		t.Fatalf("거절된 재생이 원장을 바꿨다\n  %s\n→ %s", before, after)
	}
}

// 잠금 밖 관문을 지난 뒤 쓰기 Tx 앞 틈(afterGate)에 남이 먼저 부모를 붙이면, 「부모 없음」 기대의 붙이기는 잠금 아래에서 다시 읽어
// 409 다(쓰기 0). 판정이 밖에서 읽은 값이면 남의 부모를 덮는다.
func TestSetItemParentJudgesWhatItReadsUnderTheLock(t *testing.T) {
	f := newParentFixture(t)
	fired, before := false, ""
	f.s.afterGate = func() {
		if !fired {
			fired = true
			if _, err := f.s.SetItemParent(aliceDevice(), attach("kid", "other")); err != nil {
				t.Errorf("틈의 쓰기: %v", err)
			}
			before = f.ledger(t)
		}
	}
	_, err := f.s.SetItemParent(aliceDevice(), keyedParent(expecting(attach("kid", "root"), nil), "K"))
	f.s.afterGate = nil
	if !fired || parentCode(err) != CodeParentMismatch {
		t.Fatalf("끼움 %v · 거절 %q(%v)", fired, parentCode(err), err)
	}
	if after := f.ledger(t); after != before || f.parentOf(t, "kid") != "other" {
		t.Fatalf("잠금 아래 거절인데 원장이 바뀌었다\n  %s\n→ %s", before, after)
	}
}

// 잠금을 안 거친 같은 키의 기록이 「기록 없음」을 본 뒤 · 첫 응답을 남기기 전에 들어오면 그 시도는 되감기고(부모 · 기록 0) 승자 기록의
// 재생이다 - 500 이 아니다(카드 고정과 같은 retakeTxIdem).
func TestSetItemParentIdemKeyTakenReplaysTheWinner(t *testing.T) {
	f := newParentFixture(t)
	winner := `{"winner":true}`
	f.s.beforeIdemPut = func(attempt int) {
		if attempt == 0 {
			rawExec(t, f.st, `INSERT INTO idempotency(key, fingerprint, status, ctype, body, at)
				VALUES ('K', 'fp-K', 200, 'application/json', '`+winner+`', '`+time.Now().UTC().Format("2006-01-02T15:04:05.000000Z")+`')`)
		}
	}
	out, err := f.s.SetItemParent(aliceDevice(), keyedParent(attach("kid", "root"), "K"))
	f.s.beforeIdemPut = nil
	if err != nil || !out.Replayed || string(out.Body) != winner {
		t.Fatalf("승자 기록의 재생이어야 한다: %+v %v", out, err)
	}
	if f.parentOf(t, "kid") != "-" || countRows(t, f.st, `SELECT count(*) FROM event WHERE kind = 'item.parent'`) != 0 {
		t.Fatal("되감긴 시도가 부모 · 기록을 남겼다")
	}
}

// expected_parent 맞대기는 없는 카드(404) 다음 · 다른 판정 거절 앞이다(설계 순서). 그 사이 남이 부모를 붙였는데 고른 부모가 없거나
// 막히면, 판정 거절(parent_missing)이 아니라 원인(parent_mismatch)을 낸다. 없는 카드는 여전히 item_missing 이고, 이미 원하는 끝 상태면
// 기대가 어긋나도 unchanged 다. 모두 원장 변화 0 이다.
func TestSetItemParentExpectComesBeforeJudgement(t *testing.T) {
	f := newParentFixture(t)
	for _, c := range []struct {
		name string
		in   ItemParentInput
		code string
	}{
		{"지금 부모 root · 부모 없음 기대 · 없는 부모", expecting(attach("mid", "ghost"), nil), CodeParentMismatch},
		{"지금 부모 root · other 기대 · 자기 자신", expecting(attach("mid", "mid"), pref("other")), CodeParentMismatch},
		{"없는 카드는 그대로 404", expecting(attach("nope", "root"), pref("other")), judge.CodeItemMissing},
		{"맞는 기대면 판정 거절", expecting(attach("mid", "ghost"), pref("root")), judge.CodeParentMissing},
		{"이미 그 부모면 기대가 어긋나도 unchanged", expecting(attach("mid", "root"), nil), ""},
	} {
		before := f.ledger(t)
		_, err := f.s.SetItemParent(aliceDevice(), c.in)
		if got := parentCode(err); got != c.code {
			t.Errorf("%s: %q(%v) - %q 여야 한다", c.name, got, err, c.code)
		}
		if after := f.ledger(t); after != before {
			t.Errorf("%s: 원장이 바뀌었다\n  %s\n→ %s", c.name, before, after)
		}
	}
}

// 서비스의 쓰기 트랜잭션은 store 의 주체 재판정에 permitItemParent 를 꽂는다(소스 감사). 밖 관문을 지난 주체의 칸은 잠금 안에서
// 바뀌지 않아 공개 입구로는 이 겹을 못 세운다(TestSetItemParentAuthzTableAndRefusals 의 안 겹은 store 를 직접 부른다) - 배선이 빠진
// 회귀는 이 감사가 잡는다. 같은 키 · 다른 요청 거절 값은 부를 때마다 새 값이다(요청 사이에 칸이 새지 않게).
func TestSetItemParentWiresTheTxPermit(t *testing.T) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "item_parent.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	var found, wired int
	ast.Inspect(file, func(n ast.Node) bool {
		fn, ok := n.(*ast.FuncDecl)
		if !ok || fn.Name.Name != "itemParentOnce" {
			return true
		}
		found++
		ast.Inspect(fn.Body, func(m ast.Node) bool {
			lit, ok := m.(*ast.CompositeLit)
			if !ok {
				return true
			}
			if sel, ok := lit.Type.(*ast.SelectorExpr); !ok || sel.Sel.Name != "Actor" {
				return true
			}
			for _, e := range lit.Elts {
				kv, ok := e.(*ast.KeyValueExpr)
				if !ok {
					continue
				}
				if k, _ := kv.Key.(*ast.Ident); k != nil && k.Name == "Permit" {
					if v, _ := kv.Value.(*ast.Ident); v != nil && v.Name == "permitItemParent" {
						wired++
					}
				}
			}
			return true
		})
		return false
	})
	if found != 1 || wired != 1 {
		t.Fatalf("itemParentOnce %d개 · store.Actor{Permit: permitItemParent} %d개 - 둘 다 1 이어야 한다", found, wired)
	}
	if a, b := parentIdemConflict(), parentIdemConflict(); a == b {
		t.Fatal("부모 쓰기의 멱등 충돌 값을 요청끼리 같이 쓴다")
	}
	if a, b := pinIdemConflict(), pinIdemConflict(); a == b {
		t.Fatal("고정 쓰기의 멱등 충돌 값을 요청끼리 같이 쓴다")
	}
}
