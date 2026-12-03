package service

import (
	"errors"
	"testing"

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
// 건너뛰기로 삼키지 않는다. 판단 · 종료 · 부모 · 이벤트 모두 그대로다.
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
			countRows(t, f.st, `SELECT count(*) FROM event WHERE kind = 'item.parent'`),
			countRows(t, f.st, `SELECT count(*) FROM item WHERE parent_id IS NOT NULL OR state <> 'open'`)}
	}
	before := count()
	_, err := f.s.Finish(dev, FinishInput{Project: "p", SessionID: f.sess, ItemID: "x", Outcome: model.ItemDone, Title: "끝",
		Body: "본문", Followups: []FollowupInput{{ID: "spun"}}})
	if !errors.Is(err, auth.ErrActorGone) {
		t.Fatalf("err = %v, want ErrActorGone", err)
	}
	if after := count(); after != before {
		t.Fatalf("철회된 주체의 마무리가 원장을 바꿨다(판단 · 부모 기록 · 부모/닫힘 행): %v → %v", before, after)
	}
}
