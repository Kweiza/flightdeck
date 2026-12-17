package service

import (
	"bytes"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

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
	for _, f := range fb.Failures { // 스냅숏 질의의 드라이버 원문(숨긴 표 이름)은 응답에 없다 - 고정 문구다
		if strings.Contains(f.Detail, "item_revision") {
			t.Fatalf("파생 실패 %q 에 질의 원문이 실렸다: %+v", f.Axis, fb.Failures)
		}
	}
	if fb.Item.Parent == nil || fb.Item.Parent.Item != "it1" {
		t.Fatalf("물러난 길의 항목 행에 부모 좌표가 없다: %+v", fb.Item.Parent)
	}
}

// familyOf: 그 축만 못 읽었으면 칸 없음 + family 축 실패(질의 원문은 응답에 없고 서버 기록에만), 읽었으면 그 값(빈 가족도 칸이 있다 -
// 「없음」과 「못 읽음」을 가른다).
func TestShowFamilyAxisFailure(t *testing.T) {
	var logs bytes.Buffer
	s := &Service{log: slog.New(slog.NewTextHandler(&logs, nil))}
	const raw = "pq: column item_child_secret does not exist"
	d := &derive{}
	if got := s.familyOf(ctx(), store.FamilyRead{Err: errors.New(raw)}, d); got != nil || len(d.failures) != 1 ||
		d.failures[0].Axis != store.AxisFamily || d.failures[0].Detail != derivedQueryUnreadDetail {
		t.Fatalf("못 읽은 가족 = %+v 실패 %+v", got, d.failures)
	}
	if !strings.Contains(logs.String(), raw) {
		t.Fatalf("질의 원문이 서버 기록에 없다: %q", logs.String())
	}
	d = &derive{}
	if got := s.familyOf(ctx(), store.FamilyRead{}, d); got == nil || got.Total != 0 || len(d.failures) != 0 {
		t.Fatalf("빈 가족 = %+v 실패 %+v", got, d.failures)
	}
}

// 가족 줄은 요청 카드에 건 워크스페이스 관문을 돌아가는 길이 아니다: p 의 부모에 b 의 자식을 붙이고(b 가 명부에 있을 때) 명부에서 b 를
// 뺀 뒤 p 세션의 show 는 b 자식의 좌표 · 제목 · 상태를 안 싣고 범위 밖 수 1 만 낸다. 반대 방향(b 부모를 가진 p 자식)은 부모 요약 없이
// 범위 밖 표지다(원장에 없음이 아니다). 같은 세션의 b 카드 직접 show 는 관문이 막는다 - 같은 판정이다.
func TestShowFamilyHonorsTheReadScope(t *testing.T) {
	s, st, sess := showFixture(t)
	c := ctx()
	if err := st.UpsertProject(c, model.Project{ID: "b", Path: "/nope/b", DefaultBranch: "main"}); err != nil {
		t.Fatal(err)
	}
	roster := func(m ...model.WorkspaceMember) {
		t.Helper()
		if err := st.ReplaceWorkspaceMembers(c, "p", m, time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	roster(model.WorkspaceMember{Project: "b", Path: "b"})
	addItem(t, s, "b", "bkid", nil, nil)
	addItem(t, s, "b", "bpar", nil, nil)
	addItem(t, s, "p", "pkid", nil, nil)
	for _, q := range []string{
		`UPDATE item SET parent_project = 'p', parent_id = 'it1' WHERE project = 'b' AND id = 'bkid'`,
		`UPDATE item SET parent_project = 'b', parent_id = 'bpar' WHERE project = 'p' AND id = 'pkid'`,
	} {
		if _, err := st.DB().ExecContext(c, q); err != nil {
			t.Fatal(err)
		}
	}
	familyJSON := func(f *model.ItemFamily) string {
		raw, _ := json.Marshal(f)
		return string(raw)
	}

	// 명부에 b 가 있으면 다 보인다(대조 - 범위 판정이 늘 밖으로 접히면 아래 단정이 공짜로 선다).
	par, err := s.ShowItem(c, ShowInput{Project: "p", SessionID: sess, ItemID: "it1"})
	if err != nil || par.Family == nil || len(par.Family.Children) != 1 || par.Family.OutOfScope != 0 || par.Family.Children[0].Item != "bkid" {
		t.Fatalf("명부 안의 자식 = %v %+v", err, par.Family)
	}
	kid, err := s.ShowItem(c, ShowInput{Project: "p", SessionID: sess, ItemID: "pkid"})
	if err != nil || kid.Family == nil || kid.Family.Parent == nil || kid.Family.Parent.Title != "bpar 제목" || kid.Family.ParentOutOfScope {
		t.Fatalf("명부 안의 부모 = %v %+v", err, kid.Family)
	}

	roster() // 명부에서 b 를 뺀다 - 이미 붙은 부모 관계는 남는다
	if _, err := s.ShowItem(c, ShowInput{Project: "b", SessionID: sess, ItemID: "bkid"}); err == nil {
		t.Fatal("명부 밖 카드의 직접 show 가 관문을 지났다 - 이 시험의 전제가 틀렸다")
	}
	par, err = s.ShowItem(c, ShowInput{Project: "p", SessionID: sess, ItemID: "it1"})
	if err != nil || par.Family == nil || hasAxis(par.Failures, store.AxisFamily) {
		t.Fatalf("범위 밖 자식의 show = %v %+v %+v", err, par.Family, par.Failures)
	}
	if f := par.Family; f.Total != 1 || f.Open != 1 || f.OutOfScope != 1 || len(f.Children) != 0 || f.Truncated {
		t.Fatalf("범위 밖 자식 = %+v - 셈 1/1 · 범위 밖 1 · 목록 0", f)
	}
	if j := familyJSON(par.Family); strings.Contains(j, "bkid") || strings.Contains(j, `"b"`) || strings.Contains(j, "제목") {
		t.Fatalf("범위 밖 자식의 좌표 · 제목이 실렸다: %s", j)
	}
	kid, err = s.ShowItem(c, ShowInput{Project: "p", SessionID: sess, ItemID: "pkid"})
	if err != nil || kid.Family == nil || hasAxis(kid.Failures, store.AxisFamily) {
		t.Fatalf("범위 밖 부모의 show = %v %+v %+v", err, kid.Family, kid.Failures)
	}
	if f := kid.Family; !f.ParentOutOfScope || f.Parent != nil || f.ParentMissing {
		t.Fatalf("범위 밖 부모 = %+v - 요약 없이 범위 밖 표지(원장에 없음 아님)", f)
	}
	if j := familyJSON(kid.Family); strings.Contains(j, "bpar") || strings.Contains(j, "제목") {
		t.Fatalf("범위 밖 부모의 좌표 · 제목이 실렸다: %s", j)
	}

	// 세션 없는 show(REST 셸)는 관문이 통과시키는 것과 같이 가족도 다 낸다.
	open, err := s.ShowItem(c, ShowInput{Project: "p", ItemID: "it1"})
	if err != nil || open.Family == nil || len(open.Family.Children) != 1 || open.Family.OutOfScope != 0 {
		t.Fatalf("세션 없는 show = %v %+v", err, open.Family)
	}
}
