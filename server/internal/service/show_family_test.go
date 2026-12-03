package service

import (
	"errors"
	"testing"

	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/store"
)

// show 의 가족 칸 배선: 스냅숏의 가족이 ShowResult.Family 로 오고, 그 축을 못 읽었거나 스냅숏 전체를 못 읽어 물러난 길이면 칸이
// 없고(nil) family 축의 파생 실패로 남는다(「부모 · 자식 없음」으로 접지 않는다).
func TestShowCarriesFamilyFromTheSnapshot(t *testing.T) {
	s, st, sess := showFixture(t)
	addItem(t, s, "p", "it2", []string{"internal/"}, nil)
	if _, err := st.DB().ExecContext(ctx(), `UPDATE item SET parent_id = 'it1' WHERE project = 'p' AND id = 'it2'`); err != nil {
		t.Fatal(err)
	}
	par, err := s.ShowItem(ctx(), ShowInput{Project: "p", SessionID: sess, ItemID: "it1"})
	if err != nil || par.Family == nil || hasAxis(par.Failures, store.AxisFamily) {
		t.Fatalf("부모 show = %v 가족 %+v 실패 %+v", err, par.Family, par.Failures)
	}
	if par.Family.Total != 1 || par.Family.Open != 1 || len(par.Family.Children) != 1 ||
		par.Family.Children[0].ItemRef != (model.ItemRef{Project: "p", Item: "it2"}) {
		t.Fatalf("부모의 가족 = %+v", par.Family)
	}
	kid, err := s.ShowItem(ctx(), ShowInput{Project: "p", SessionID: sess, ItemID: "it2"})
	if err != nil || kid.Family == nil || kid.Family.Parent == nil || kid.Family.Parent.Title != "it1 제목" || kid.Family.Total != 0 {
		t.Fatalf("자식 show = %v 가족 %+v", err, kid.Family)
	}

	// 스냅숏 전체를 못 읽은 길(개정 표가 안 읽힌다): 본문은 내고 가족은 미확인이다.
	if _, err := st.DB().ExecContext(ctx(), `ALTER TABLE item_revision RENAME TO item_revision_hidden`); err != nil {
		t.Fatal(err)
	}
	fb, err := s.ShowItem(ctx(), ShowInput{Project: "p", SessionID: sess, ItemID: "it2"})
	if err != nil || fb.Item.ID != "it2" || fb.Family != nil || !hasAxis(fb.Failures, store.AxisFamily) {
		t.Fatalf("물러난 길 = %v 가족 %+v 실패 %+v - 가족은 칸 없음 + family 축 실패여야 한다", err, fb.Family, fb.Failures)
	}
	if fb.Item.Parent == nil || fb.Item.Parent.Item != "it1" {
		t.Fatalf("물러난 길의 항목 행에 부모 좌표가 없다: %+v", fb.Item.Parent)
	}
}

// familyOf: 그 축만 못 읽었으면 칸 없음 + family 축 실패, 읽었으면 그 값(빈 가족도 칸이 있다 - 「없음」과 「못 읽음」을 가른다).
func TestShowFamilyAxisFailure(t *testing.T) {
	d := &derive{}
	if got := familyOf(store.FamilyRead{Err: errors.New("자식 셈 실패")}, d); got != nil || len(d.failures) != 1 ||
		d.failures[0].Axis != store.AxisFamily {
		t.Fatalf("못 읽은 가족 = %+v 실패 %+v", got, d.failures)
	}
	d = &derive{}
	if got := familyOf(store.FamilyRead{}, d); got == nil || got.Total != 0 || len(d.failures) != 0 {
		t.Fatalf("빈 가족 = %+v 실패 %+v", got, d.failures)
	}
}
