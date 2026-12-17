package service

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/store"
)

// finish 가 후속에 거는 기본 부모(finish_parent.go)의 시험이다.

func finishWith(s *Service, sessionID, itemID string, fs ...FollowupInput) (FinishResult, error) {
	return s.Finish(ctx(), FinishInput{
		Project: "p", SessionID: sessionID, ItemID: itemID, Outcome: model.ItemDone, Title: "끝냈다",
		Body: "왜 그렇게 했나 · 무엇을 기각했나 · 일부러 안 한 것 · 확인했으나 못 한 것", Followups: fs,
	})
}

func newFollowup(id string, after ...model.After) FollowupInput {
	return FollowupInput{ID: id, Title: id + " 제목", Body: id + " 본문", After: after}
}

func parentOf(t *testing.T, st *store.Store, id string) *model.ItemRef {
	t.Helper()
	it, err := st.GetItem(ctx(), "p", id)
	if err != nil {
		t.Fatalf("항목 %s 읽기: %v", id, err)
	}
	return it.Parent
}

func ref(id string) model.ItemRef { return model.ItemRef{Project: "p", Item: id} }

// 뿌리 카드를 마무리하며 그 카드를 선행(after)으로 거는 후속을 만들면 **명시한 선행이 이긴다**: 그 후속은 부모 없이 만들어지고
// (after_is_parent), 선행 없는 후속은 마무리 항목의 자식이 된다. 판단 · 종료는 그대로다.
func TestFinishFollowupAfterRootSkipsParentButCreatesTheFollowup(t *testing.T) {
	s, st := newSvc(t)
	repo, wt := newRepoWithWorktree(t, "feat")
	me := openSession(t, s, "p", repo, wt, "cc-1", "트랙")
	addItem(t, s, "p", "root", nil, nil)
	claimed(t, s, "p", me.Session.ID, "root")

	res, err := finishWith(s, me.Session.ID, "root",
		newFollowup("waits-root", model.After{Item: "root"}), newFollowup("plain"))
	if err != nil {
		t.Fatalf("마무리: %v", err)
	}
	if len(res.Followups) != 2 || res.Item.State != model.ItemDone {
		t.Fatalf("후속 · 종료가 그대로여야 한다: %+v", res)
	}
	if p := parentOf(t, st, "waits-root"); p != nil {
		t.Fatalf("after=부모 후속의 부모 = %+v, want 없음(명시 선행이 이긴다)", p)
	}
	if p := parentOf(t, st, "plain"); p == nil || *p != ref("root") {
		t.Fatalf("plain 의 부모 = %+v, want p/root", p)
	}
	fp := res.FollowupParents
	if fp == nil || fp.Changed != 1 || fp.Parent == nil || *fp.Parent != ref("root") || fp.FlattenedFrom != nil {
		t.Fatalf("응답 부모 칸 = %+v", fp)
	}
	if len(fp.Skipped) != 1 || fp.Skipped[0].Item != ref("waits-root") || fp.Skipped[0].Code != FollowupParentAfterIsParent {
		t.Fatalf("건너뛴 것 = %+v, want waits-root after_is_parent", fp.Skipped)
	}
	if n := countRows(t, st, `SELECT count(*) FROM event WHERE kind = 'item.parent'`); n != 1 {
		t.Fatalf("item.parent %d건, want 1", n)
	}
	if n := countRows(t, st, `SELECT count(*) FROM event WHERE kind = 'item.followup_parent_skipped'
		AND payload LIKE '%waits-root%' AND payload LIKE '%after_is_parent%'`); n != 1 {
		t.Fatalf("item.followup_parent_skipped %d건, want 1", n)
	}
	if n := countRows(t, st, `SELECT count(*) FROM item_after WHERE item_id = 'waits-root' AND dep_item = 'root'`); n != 1 {
		t.Fatalf("명시 선행 %d행, want 1", n)
	}
	// 응답 항목도 쓴 뒤의 부모를 싣는다
	for _, f := range res.Followups {
		if f.ID == "plain" && (f.Parent == nil || *f.Parent != ref("root")) {
			t.Fatalf("응답 항목 plain 의 부모 = %+v", f.Parent)
		}
	}
}

// 자식 카드를 마무리하면 후속은 그 뿌리 밑으로 펴지고(flattened_from = 마무리 항목), 마무리 항목(형제)을 선행으로 거는 후속도 받는다.
func TestFinishFollowupOfChildGoesUnderRootAndKeepsSiblingAfter(t *testing.T) {
	s, st := newSvc(t)
	repo, wt := newRepoWithWorktree(t, "feat")
	me := openSession(t, s, "p", repo, wt, "cc-1", "트랙")
	addItem(t, s, "p", "root", nil, nil)
	if _, err := s.AddItem(ctx(), AddItemInput{Project: "p", ID: "kid", Title: "t", Body: "b", Parent: &model.ItemRef{Item: "root"}}); err != nil {
		t.Fatal(err)
	}
	claimed(t, s, "p", me.Session.ID, "kid")

	res, err := finishWith(s, me.Session.ID, "kid", newFollowup("next", model.After{Item: "kid"}))
	if err != nil {
		t.Fatalf("마무리: %v", err)
	}
	if p := parentOf(t, st, "next"); p == nil || *p != ref("root") {
		t.Fatalf("next 의 부모 = %+v, want p/root(펴짐)", p)
	}
	fp := res.FollowupParents
	if fp == nil || fp.Changed != 1 || *fp.Parent != ref("root") || fp.FlattenedFrom == nil || *fp.FlattenedFrom != ref("kid") ||
		len(fp.Skipped) != 0 {
		t.Fatalf("응답 부모 칸 = %+v", fp)
	}
	if n := countRows(t, st, `SELECT count(*) FROM item_after WHERE item_id = 'next' AND dep_item = 'kid'`); n != 1 {
		t.Fatalf("형제 선행 %d행, want 1", n)
	}
}

// 이은 후속(LinkedFollowups)은 지금 부모가 없을 때만 붙인다. 이미 다른 부모가 있으면 그대로 두고(수 0), 응답은 그것을 붙인 것과
// 갈라 말한다. 새로 만든 후속이 없어도(이은 것만) 부모를 쓰고, 그 쓰기는 이 세션의 것이다(item.parent 의 session_id).
func TestFinishLinkedFollowupsAttachOnlyOrphans(t *testing.T) {
	s, st := newSvc(t)
	repo, wt := newRepoWithWorktree(t, "feat")
	me := openSession(t, s, "p", repo, wt, "cc-1", "트랙")
	addItem(t, s, "p", "root", nil, nil)
	addItem(t, s, "p", "other", nil, nil)
	claimed(t, s, "p", me.Session.ID, "root")
	addItemAs(t, s, "p", me.Session.ID, "orphan")
	if _, err := s.AddItem(ctx(), AddItemInput{Project: "p", SessionID: me.Session.ID, ID: "adopted", Title: "t", Body: "b",
		Parent: &model.ItemRef{Item: "other"}}); err != nil {
		t.Fatal(err)
	}
	parentEvents := countRows(t, st, `SELECT count(*) FROM event WHERE kind = 'item.parent'`)

	res, err := finishWith(s, me.Session.ID, "root", FollowupInput{ID: "orphan"}, FollowupInput{ID: "adopted"})
	if err != nil {
		t.Fatalf("마무리: %v", err)
	}
	if len(res.Followups) != 0 || len(res.LinkedFollowups) != 2 {
		t.Fatalf("이은 것만이어야 한다: %+v", res)
	}
	if p := parentOf(t, st, "orphan"); p == nil || *p != ref("root") {
		t.Fatalf("orphan 의 부모 = %+v, want p/root", p)
	}
	if p := parentOf(t, st, "adopted"); p == nil || *p != ref("other") {
		t.Fatalf("adopted 의 부모 = %+v, want 그대로 p/other", p)
	}
	fp := res.FollowupParents
	if fp == nil || fp.Changed != 1 || len(fp.Attached) != 1 || fp.Attached[0] != ref("orphan") || *fp.Parent != ref("root") {
		t.Fatalf("응답 부모 칸 = %+v", fp)
	}
	if len(fp.Kept) != 1 || fp.Kept[0].Item != ref("adopted") || fp.Kept[0].Parent != ref("other") {
		t.Fatalf("그대로 둔 것 = %+v", fp.Kept)
	}
	if n := countRows(t, st, `SELECT count(*) FROM event WHERE kind = 'item.parent'`); n != parentEvents+1 {
		t.Fatalf("item.parent %d → %d, want +1(그대로 둔 것은 0)", parentEvents, n)
	}
	if n := countRows(t, st, `SELECT count(*) FROM event WHERE kind = 'item.parent' AND session_id = $1
		AND payload LIKE '%followup_link%'`, me.Session.ID); n != 1 {
		t.Fatalf("이 세션의 followup_link 부모 기록 %d건, want 1", n)
	}
}

// 잠금 밖 관문 뒤 기기 토큰이 철회됐으면 이은 후속만 있는 마무리도 쓰기 Tx 안에서 묶음 전체가 선다(ErrActorGone) - 후속 하나의
// 건너뛰기로 삼키지 않는다. 판단 · 종료 · 부모 · 이벤트(종류 불문 - item.finish 예약 · item.finish.fail 도) 모두 그대로다.
func TestFinishLinkedOnlyWithRevokedActorWritesNothing(t *testing.T) {
	f := newHumanFixture(t, true)
	dev := aliceDevice()
	if _, err := f.s.Pick(dev, PickInput{Project: "p", SessionID: f.sess, ItemID: "x"}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.AddItem(dev, AddItemInput{Project: "p", SessionID: f.sess, ID: "spun", Title: "t", Body: "b"}); err != nil {
		t.Fatal(err)
	}
	rawExec(t, f.st, `UPDATE machine SET revoked_at = '2026-01-02T00:00:00.000000Z' WHERE id = 'm'`)
	count := func() [3]int {
		return [3]int{countRows(t, f.st, `SELECT count(*) FROM judgment`),
			countRows(t, f.st, `SELECT count(*) FROM event`),
			countRows(t, f.st, `SELECT count(*) FROM item WHERE parent_id IS NOT NULL OR state <> 'open'`)}
	}
	before := count()
	_, err := f.s.Finish(dev, FinishInput{Project: "p", SessionID: f.sess, ItemID: "x", Outcome: model.ItemDone, Title: "끝",
		Body: "본문", Followups: []FollowupInput{{ID: "spun"}}})
	if !errors.Is(err, auth.ErrActorGone) {
		t.Fatalf("err = %v, want ErrActorGone", err)
	}
	if after := count(); after != before {
		t.Fatalf("철회된 주체의 마무리가 원장을 바꿨다(판단 · 이벤트 전체 · 부모/닫힘 행): %v → %v", before, after)
	}
}

// ledgerShape 는 마무리 하나가 바꿀 수 있는 원장 축을 센다: 판단 · 이벤트 전체(종류 불문) · 항목 수 · 부모가 있거나 닫힌 항목.
func ledgerShape(t *testing.T, st *store.Store) [4]int {
	t.Helper()
	return [4]int{countRows(t, st, `SELECT count(*) FROM judgment`),
		countRows(t, st, `SELECT count(*) FROM event`),
		countRows(t, st, `SELECT count(*) FROM item`),
		countRows(t, st, `SELECT count(*) FROM item WHERE parent_id IS NOT NULL OR state <> 'open'`)}
}

// onceClock 은 무장한 함수를 다음 시계 읽기에서 한 번 돌리는 시계다. Finish 는 분류 뒤 · 트랜잭션 앞에서 시계를 읽으므로 그 자리가
// 경합 창이다(TestFinishSkipsALinkTargetThatClosedBetweenClassifyAndTx 와 같은 자리).
type onceClock struct{ arm func() }

func (c *onceClock) now() time.Time {
	if f := c.arm; f != nil {
		c.arm = nil
		f()
	}
	return time.Now()
}

// 재인가는 후속 유무 · 거른 결과와 상관없이 늘 한다. 이을 후속이 분류 뒤 닫히고 같은 사이 기기가 철회되면, 거른 뒤 남은 것이 0 이어도
// 마무리는 ErrActorGone 으로 서고 판단 · 종료 · 부모 · 후속 · 이벤트 모두 그대로다(후속 없는 마무리는
// TestFinishWithoutFollowupsRechecksTheWriterInTheTx).
func TestFinishRechecksTheWriterEvenWhenTheOnlyLinkClosedMeanwhile(t *testing.T) {
	c := &onceClock{}
	f := newHumanFixture(t, true, WithClock(c.now))
	dev := aliceDevice()
	if _, err := f.s.Pick(dev, PickInput{Project: "p", SessionID: f.sess, ItemID: "x"}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.AddItem(dev, AddItemInput{Project: "p", SessionID: f.sess, ID: "spun", Title: "t", Body: "b"}); err != nil {
		t.Fatal(err)
	}
	var before [4]int
	c.arm = func() {
		if err := f.st.SetItemState(ctx(), "p", "spun", model.ItemDone, ""); err != nil {
			t.Errorf("창 안에서 이을 대상 닫기: %v", err)
		}
		rawExec(t, f.st, `UPDATE machine SET revoked_at = '2026-01-02T00:00:00.000000Z' WHERE id = 'm'`)
		before = ledgerShape(t, f.st)
	}
	_, err := f.s.Finish(dev, FinishInput{Project: "p", SessionID: f.sess, ItemID: "x", Outcome: model.ItemDone, Title: "끝",
		Body: "본문", Followups: []FollowupInput{{ID: "spun"}}})
	if c.arm != nil {
		t.Fatal("시계 후크가 안 불렸다 - 창이 안 벌어졌다")
	}
	if !errors.Is(err, auth.ErrActorGone) {
		t.Fatalf("err = %v, want ErrActorGone(이을 것이 걸러졌어도 재인가는 늘 한다)", err)
	}
	if after := ledgerShape(t, f.st); after != before {
		t.Fatalf("철회된 주체의 마무리가 원장을 바꿨다(판단 · 이벤트 전체 · 항목 · 부모/닫힘): %v → %v", before, after)
	}
}

// 후속 없는 마무리도 쓰기 Tx 안에서 주체 · 세션을 다시 잰다(requireWriterAs(finish)). 잠금 밖 관문(actOnSession · probeWriter)을 지난
// 뒤 · 쓰기 Tx 앞 틈(afterGate)에 기기가 철회되거나, 세션이 다른 기기의 것이 되거나, 세션이 지워지면 마무리는 그 거절로 서고 판단 · 종료
// · 선점 반납 · 이벤트(종류 불문 - item.finish 예약 · item.finish.fail 도)가 모두 그대로다. 앞 검사만 믿으면 철회된 주체가 항목을 닫는다.
func TestFinishWithoutFollowupsRechecksTheWriterInTheTx(t *testing.T) {
	cases := []struct {
		name   string
		finish func() context.Context // 마무리를 부르는 주체
		race   func(t *testing.T, f humanFixture)
		want   func(err error) bool
	}{
		{"기기 철회", aliceDevice,
			func(t *testing.T, f humanFixture) {
				rawExec(t, f.st, `UPDATE machine SET revoked_at = '2026-01-02T00:00:00.000000Z' WHERE id = 'm'`)
			},
			func(err error) bool { return errors.Is(err, auth.ErrActorGone) }},
		{"기기 토큰 교체", aliceDevice,
			func(t *testing.T, f humanFixture) {
				rawExec(t, f.st, `UPDATE machine SET token_hash = 'th-rotated' WHERE id = 'm'`)
			},
			func(err error) bool { return errors.Is(err, auth.ErrActorGone) }},
		{"세션이 남의 기기로", aliceDevice,
			func(t *testing.T, f humanFixture) {
				rawExec(t, f.st, `UPDATE session SET machine_id = 'm2' WHERE id = '`+f.sess+`'`)
			},
			func(err error) bool {
				var forbidden *SessionForbiddenError
				return errors.As(err, &forbidden) && forbidden.What == "finish" && strings.HasPrefix(err.Error(), "finish 거절: ")
			}},
		{"세션 지워짐(전환 단계 주체)", sharedCtx,
			func(t *testing.T, f humanFixture) {
				rawExec(t, f.st, `DELETE FROM session WHERE id = '`+f.sess+`'`)
			},
			func(err error) bool {
				var nf *store.NotFoundError
				return errors.As(err, &nf) && nf.Kind == store.NFSession
			}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newHumanFixture(t, true)
			if err := f.st.UpsertMachine(ctx(), model.Machine{ID: "m2", Hostname: "h2"}); err != nil {
				t.Fatal(err)
			}
			var before [4]int
			fired := false
			f.s.afterGate = func() {
				f.s.afterGate = nil
				fired = true
				tc.race(t, f)
				before = ledgerShape(t, f.st)
			}
			_, err := f.s.Finish(tc.finish(), FinishInput{Project: "p", SessionID: f.sess, ItemID: "x", Outcome: model.ItemDone,
				Title: "끝", Body: "본문"})
			if !fired {
				t.Fatal("끼움 자리가 안 불렸다 - 앞 관문에서 끊겨 틈이 안 벌어졌다")
			}
			if !tc.want(err) {
				t.Fatalf("err = %v, want 쓰기 Tx 안 재인가 거절", err)
			}
			if after := ledgerShape(t, f.st); after != before {
				t.Fatalf("재인가에 선 마무리가 원장을 바꿨다(판단 · 이벤트 전체 · 항목 · 부모/닫힘): %v → %v", before, after)
			}
			if it := f.item(t, "x"); it.State != model.ItemOpen {
				t.Fatalf("항목 상태 = %s, want open(닫히지 않음)", it.State)
			}
		})
	}
}

// armParentEventFailure 는 item.parent 이벤트가 들어가는 문장을 실패시키는 트리거를 건다(부모 쓰기의 DB 실패).
func armParentEventFailure(t *testing.T, st *store.Store) {
	t.Helper()
	rawExec(t, st,
		`CREATE FUNCTION fd_test_fail_parent_event() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN
			IF NEW.kind = 'item.parent' THEN RAISE EXCEPTION 'fd test: 부모 기록 실패'; END IF; RETURN NEW; END $$`,
		`CREATE TRIGGER fd_test_fail_parent_event BEFORE INSERT ON event FOR EACH ROW EXECUTE FUNCTION fd_test_fail_parent_event()`)
}

// 부모 건너뛰기 기록은 그 후속과 같은 트랜잭션의 INSERT 다: 첫 후속이 after_is_parent 로 건너뛰어진 뒤 둘째 후속의 부모 쓰기가
// DB 오류로 묶음 전체를 되감으면, 건너뛰기 행도 함께 사라진다(커밋 뒤 따로 흘리는 예약 이벤트였으면 남는다).
func TestFinishFollowupParentSkipRollsBackWithTheBatch(t *testing.T) {
	s, st := newSvc(t)
	repo, wt := newRepoWithWorktree(t, "feat")
	me := openSession(t, s, "p", repo, wt, "cc-1", "트랙")
	addItem(t, s, "p", "root", nil, nil)
	claimed(t, s, "p", me.Session.ID, "root")
	armParentEventFailure(t, st)

	_, err := finishWith(s, me.Session.ID, "root", newFollowup("waits-root", model.After{Item: "root"}), newFollowup("plain"))
	if err == nil || !strings.Contains(err.Error(), "fd test: 부모 기록 실패") {
		t.Fatalf("err = %v, want 둘째 후속의 부모 기록 실패로 묶음 전체가 선다", err)
	}
	// 부모 쪽 오류는 후속 등록 실패(followupWriteError - 원장 사유가 「후속 등록」으로 굳는다)로 감싸지 않고 그대로 올린다.
	var fwErr *followupWriteError
	if errors.As(err, &fwErr) {
		t.Fatalf("부모 기록 실패를 후속 등록 실패로 감쌌다: %v", err)
	}
	if n := countRows(t, st, `SELECT count(*) FROM event WHERE kind = 'item.followup_parent_skipped'`); n != 0 {
		t.Fatalf("되감긴 마무리의 부모 건너뛰기 기록이 %d건 남았다, want 0", n)
	}
	if n := countRows(t, st, `SELECT count(*) FROM judgment`); n != 0 {
		t.Fatalf("판단 %d건, want 0(묶음이 되감겼다)", n)
	}
	// 쓰기 전 거절이 아니므로 시도 기록(item.finish 예약)과 실패 이벤트는 그대로 남는다.
	if n := countRows(t, st, `SELECT count(*) FROM event WHERE kind IN ('item.finish', 'item.finish.fail')`); n != 2 {
		t.Fatalf("시도 · 실패 기록 %d건, want 2(관문 거절이 아닌 실패의 계측은 그대로)", n)
	}
}

// wsParentFixture 는 루트 r(멤버 q)의 세션이 q 의 카드 x 를 쥔 원장이다. 시계 후크로 분류 뒤 · 트랜잭션 앞에서 명부를 지울 수 있다.
func wsParentFixture(t *testing.T) (*Service, *store.Store, *onceClock, string) {
	t.Helper()
	c := &onceClock{}
	s, st := newSvc(t, WithClock(c.now))
	for _, p := range []string{"r", "q"} {
		if err := st.UpsertProject(ctx(), model.Project{ID: p, Path: "/" + p, DefaultBranch: "main"}); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.UpsertMachine(ctx(), model.Machine{ID: "m", Hostname: "h"}); err != nil {
		t.Fatal(err)
	}
	rawExec(t, st, `INSERT INTO project_member(root_project, member_project, path, declared_at)
		VALUES ('r', 'q', 'q', '2026-01-01T00:00:00.000000Z')`)
	sess, _, err := st.OpenSession(ctx(), "r", "m", "/wt", "cc1", "라벨", time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.AddItem(ctx(), model.Item{Project: "q", ID: "x", Title: "t", Body: "b", CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Pick(ctx(), PickInput{Project: "q", SessionID: sess.ID, ItemID: "x"}); err != nil {
		t.Fatal(err)
	}
	return s, st, c, sess.ID
}

// 부모 쓰기의 쓰는 쪽 관문 거절(session_scope)은 후속 하나의 건너뛰기가 아니라 묶음 전체의 거절이다: 분류 뒤 · 트랜잭션 앞에서
// 명부가 줄어 세션이 후속의 프로젝트에 닿지 않게 되면 마무리는 ParentGateError(403)로 서고, 판단 · 종료 · 부모 · 후속 · 건너뛰기 ·
// 이벤트(종류 불문) 모두 그대로다. 새로 만드는 후속과 이은 후속 둘 다 잰다.
func TestFinishParentGateRefusalSinksTheWholeFinish(t *testing.T) {
	for _, tc := range []struct {
		name string
		f    FollowupInput
	}{
		{"새 후속", newFollowup("fresh")},
		{"이은 후속", FollowupInput{ID: "spun"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, st, c, sess := wsParentFixture(t)
			if _, err := s.AddItem(ctx(), AddItemInput{Project: "q", SessionID: sess, ID: "spun", Title: "t", Body: "b"}); err != nil {
				t.Fatal(err)
			}
			var before [4]int
			c.arm = func() {
				rawExec(t, st, `DELETE FROM project_member WHERE root_project = 'r'`)
				before = ledgerShape(t, st)
			}
			_, err := s.Finish(ctx(), FinishInput{Project: "q", SessionID: sess, ItemID: "x", Outcome: model.ItemDone, Title: "끝",
				Body: "본문", Followups: []FollowupInput{tc.f}})
			if c.arm != nil {
				t.Fatal("시계 후크가 안 불렸다 - 창이 안 벌어졌다")
			}
			var gate *store.ParentGateError
			if !errors.As(err, &gate) || gate.Code != store.CodeSessionScope || gate.Status() != http.StatusForbidden {
				t.Fatalf("err = %v, want session_scope ParentGateError(403)", err)
			}
			if after := ledgerShape(t, st); after != before {
				t.Fatalf("관문 거절된 마무리가 원장을 바꿨다(판단 · 이벤트 전체 · 항목 · 부모/닫힘): %v → %v", before, after)
			}
		})
	}
}

// 이은 후속의 카드가 분류 때 본 카드가 아니면(옮겨지고 같은 좌표에 새 카드) 부모를 쓰지 않고 건너뛴다(link_target_changed) - 남이
// 만든 부모 없는 카드에 이 마무리의 부모를 쓰지 않는다. 건너뛰기는 응답 · 원장에 남고 마무리는 그대로 간다.
func TestFinishDoesNotParentASwappedLinkTarget(t *testing.T) {
	c := &onceClock{}
	s, st := newSvc(t, WithClock(c.now))
	repo, wt := newRepoWithWorktree(t, "feat")
	me := openSession(t, s, "p", repo, wt, "cc-1", "트랙")
	addItem(t, s, "p", "root", nil, nil)
	claimed(t, s, "p", me.Session.ID, "root")
	addItemAs(t, s, "p", me.Session.ID, "spun")
	if err := st.UpsertProject(ctx(), model.Project{ID: "p2", Path: "/p2", DefaultBranch: "main"}); err != nil {
		t.Fatal(err)
	}
	c.arm = func() {
		if _, err := st.MoveItem(ctx(), store.MoveWrite{Project: "p", ItemID: "spun", To: "p2"}); err != nil {
			t.Errorf("창 안에서 옮기기: %v", err)
		}
		if err := st.AddItem(ctx(), model.Item{Project: "p", ID: "spun", Title: "남의 카드", Body: "b", CreatedAt: time.Now()}); err != nil {
			t.Errorf("창 안에서 같은 좌표에 새 카드: %v", err)
		}
	}
	res, err := finishWith(s, me.Session.ID, "root", FollowupInput{ID: "spun"})
	if c.arm != nil {
		t.Fatal("시계 후크가 안 불렸다 - 창이 안 벌어졌다")
	}
	if err != nil {
		t.Fatalf("마무리: %v", err)
	}
	if p := parentOf(t, st, "spun"); p != nil {
		t.Fatalf("같은 좌표의 새 카드에 부모 %+v 를 썼다, want 없음", p)
	}
	fp := res.FollowupParents
	if fp == nil || fp.Changed != 0 || len(fp.Skipped) != 1 || fp.Skipped[0].Item != ref("spun") ||
		fp.Skipped[0].Code != FollowupParentLinkTargetChanged {
		t.Fatalf("응답 부모 칸 = %+v, want spun link_target_changed 하나", fp)
	}
	if n := countRows(t, st, `SELECT count(*) FROM event WHERE kind = 'item.followup_parent_skipped'
		AND payload LIKE '%link_target_changed%'`); n != 1 {
		t.Fatalf("건너뛰기 기록 %d건, want 1", n)
	}
	if n := countRows(t, st, `SELECT count(*) FROM event WHERE kind = 'item.parent' AND payload LIKE '%followup_link%'`); n != 0 {
		t.Fatalf("이은 후속 부모 기록 %d건, want 0", n)
	}
}

// 잠금 앞 관문 뒤 세션이 다른 기기의 것이 되면(같은 창) 이은 후속만 있는 마무리도 Tx 안 재인가가 세션 몫 거절로 세우고, 그 문구의
// 동사는 finish 다(label 이 아니다). 원장 변화는 종류 불문 0 이다.
func TestFinishLinkedOnlySessionForbiddenSaysFinish(t *testing.T) {
	c := &onceClock{}
	f := newHumanFixture(t, true, WithClock(c.now))
	dev := aliceDevice()
	if _, err := f.s.Pick(dev, PickInput{Project: "p", SessionID: f.sess, ItemID: "x"}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.AddItem(dev, AddItemInput{Project: "p", SessionID: f.sess, ID: "spun", Title: "t", Body: "b"}); err != nil {
		t.Fatal(err)
	}
	if err := f.st.UpsertMachine(ctx(), model.Machine{ID: "m2", Hostname: "h2"}); err != nil {
		t.Fatal(err)
	}
	var before [4]int
	c.arm = func() {
		rawExec(t, f.st, `UPDATE session SET machine_id = 'm2'`)
		before = ledgerShape(t, f.st)
	}
	_, err := f.s.Finish(dev, FinishInput{Project: "p", SessionID: f.sess, ItemID: "x", Outcome: model.ItemDone, Title: "끝",
		Body: "본문", Followups: []FollowupInput{{ID: "spun"}}})
	if c.arm != nil {
		t.Fatal("시계 후크가 안 불렸다 - 창이 안 벌어졌다")
	}
	var forbidden *SessionForbiddenError
	if !errors.As(err, &forbidden) || forbidden.What != "finish" || !strings.HasPrefix(err.Error(), "finish 거절: ") {
		t.Fatalf("err = %v, want finish 의 세션 몫 거절", err)
	}
	if after := ledgerShape(t, f.st); after != before {
		t.Fatalf("세션 몫 거절된 마무리가 원장을 바꿨다: %v → %v", before, after)
	}
}

// 판 27 뒤 finish 의 후속은 부모 소급(store.BackfillParents)의 대상 밖이다: 기본 부모를 걸었든(item.parent via followup) 건너뛰었든
// (item.followup_parent_skipped) 같은 트랜잭션에 부모를 정한 기록이 있다. 그 뒤 사람이 부모를 떼도 소급은 되살리지 않는다(쓰기 0).
func TestFinishFollowupsAreOutsideTheParentBackfill(t *testing.T) {
	s, st := newSvc(t)
	repo, wt := newRepoWithWorktree(t, "feat")
	me := openSession(t, s, "p", repo, wt, "cc-1", "트랙")
	addItem(t, s, "p", "root", nil, nil)
	claimed(t, s, "p", me.Session.ID, "root")
	if _, err := finishWith(s, me.Session.ID, "root", newFollowup("waits-root", model.After{Item: "root"}), newFollowup("plain")); err != nil {
		t.Fatalf("마무리: %v", err)
	}
	if err := st.Tx(ctx(), func(tx *store.Tx) error { // 사람이 plain 의 부모를 뗀다
		_, err := tx.SetParent(store.ParentWrite{Child: ref("plain"), Via: "cli"})
		return err
	}); err != nil {
		t.Fatalf("떼기: %v", err)
	}
	before := countRows(t, st, `SELECT count(*) FROM event`)
	dry, err := st.BackfillParents(ctx(), store.BackfillOptions{DryRun: true})
	if err != nil {
		t.Fatalf("소급 마른 실행: %v", err)
	}
	if dry.Total() != 2 || len(dry.Filled) != 0 || len(dry.Kept) != 2 {
		t.Fatalf("소급 마른 실행 %+v", dry)
	}
	for _, e := range dry.Kept {
		if e.Code != store.BackfillHasParentHistory || e.Parent != nil {
			t.Fatalf("판 27 뒤 후속의 소급 결과 %+v", e)
		}
	}
	rep, err := st.BackfillParents(ctx(), store.BackfillOptions{Expect: dry.Fingerprint})
	if err != nil || !rep.Committed || len(rep.Filled) != 0 {
		t.Fatalf("소급 본 실행: %v %+v", err, rep)
	}
	if p := parentOf(t, st, "plain"); p != nil {
		t.Fatalf("사람이 뗀 부모를 소급이 되살렸다: %+v", p)
	}
	if n := countRows(t, st, `SELECT count(*) FROM event`); n != before {
		t.Fatalf("소급이 이벤트를 %d → %d 로 바꿨다", before, n)
	}
}
