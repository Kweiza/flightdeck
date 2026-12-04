package store

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/model"
)

// TestBoardSnapshotLinks 는 칸반 스냅숏의 선행 축(카드 선행 요약 · 막히는 카드)과 마지막 판단 축을 잰다.
//
//   - 막히는 카드는 폐기 관문(Dependents · DependentItems)과 같은 판정이다: 살아 있는(open · claimed) 항목만, 교차 프로젝트 선행 포함, 같은
//     (항목, 선행)이 여러 행이어도 한 번.
//   - 다른 카드의 요약은 부모 요약과 같은 범위 판정 하나다: 범위 밖 프로젝트는 제목 · 상태를 읽지 않고(OutOfScope), 원장에 없으면 Missing.
//   - 마지막 판단은 상세의 판단 전문(JudgmentsForItem)의 첫 판단과 같다(같은 술어 · 같은 차례). 다른 프로젝트의 같은 id 를 겨눈 링크는 안 센다.
//   - 묶음(boardLinkBatch)을 2 로 줄여도 같다. 축마다 따로 실패한다(보조 축 저장점).
func TestBoardSnapshotLinks(t *testing.T) {
	onLedger(t, func(t *testing.T, s *Store) {
		ctx := context.Background()
		for _, p := range []string{"p", "q", "r"} {
			seed(t, s, p)
		}
		old := boardLinkBatch
		boardLinkBatch = 2
		t.Cleanup(func() { boardLinkBatch = old })
		add := func(project, id string, after ...model.After) {
			t.Helper()
			if err := s.AddItem(ctx, model.Item{Project: project, ID: id, Title: "제목 " + id, Body: "본문", After: after}); err != nil {
				t.Fatalf("항목 %s/%s: %v", project, id, err)
			}
		}
		add("p", "a")
		add("p", "b", model.After{Item: "a"})
		add("p", "c", model.After{Item: "a"}, model.After{Project: "q", Item: "qa"}, model.After{Item: "gone"}, model.After{Job: "j1"})
		add("p", "d", model.After{Item: "a"}) // 끝남 - 막히는 카드가 아니다
		add("p", "e", model.After{Item: "b"}, model.After{Project: "r", Item: "rb"})
		add("q", "qa")
		add("q", "qx", model.After{Project: "p", Item: "a"}) // 범위 밖 프로젝트가 a 를 기다린다 - 수만
		add("r", "rb", model.After{Project: "p", Item: "a"}) // 범위 안 다른 프로젝트 - 좌표 · 제목
		add("r", "rdone", model.After{Project: "p", Item: "a"})
		pgExec(t, s, `UPDATE item SET state = 'done', close_reason = '끝', closed_at = created_at WHERE (project = 'p' AND id = 'd') OR (project = 'r' AND id = 'rdone')`)
		pgExec(t, s, `UPDATE item SET state = 'claimed' WHERE project = 'p' AND id = 'c'`)

		sess := mustSession(t, s, "p", "cc-links")
		base := time.Date(2026, 1, 2, 3, 0, 0, 0, time.UTC)
		judge := func(project, title, body string, at time.Time, links ...model.JudgmentLink) model.Judgment {
			t.Helper()
			j, err := s.AddJudgment(ctx, model.Judgment{Project: project, SessionID: sess.ID, Kind: model.JudgmentDecision, Title: title, Body: body, At: at,
				Links: links})
			if err != nil {
				t.Fatal(err)
			}
			return j
		}
		item := func(id string) model.JudgmentLink { return model.JudgmentLink{TargetKind: "item", TargetID: id} }
		judge("p", "", "옛 판단", base, item("b"))
		last := judge("p", "", "\n\n  새 판단 첫 줄\n둘째 줄 "+strings.Repeat("길", 600), base.Add(time.Hour), item("b"), item("e"))
		judge("p", "남의 b", "다른 프로젝트의 같은 id", base.Add(2*time.Hour), model.JudgmentLink{TargetKind: "item", TargetID: "b", TargetProject: "q"})
		judge("p", "잡 판단", "카드가 아닌 링크", base.Add(3*time.Hour), model.JudgmentLink{TargetKind: "job", TargetID: "b"})

		inPR := func(_ context.Context, _ ScopeReader, project string) (bool, error) {
			return project == "p" || project == "r", nil
		}
		snap, err := s.BoardSnapshot(ctx, "p", 30, BoardAxes{Structure: true, Scope: inPR})
		if err != nil || snap.Structure == nil {
			t.Fatalf("구조 축 = %v", err)
		}
		L := snap.Structure.BoardLinks
		if L.AfterErr != nil || L.JudgmentErr != nil {
			t.Fatalf("축 실패 = %v · %v", L.AfterErr, L.JudgmentErr)
		}
		ref := func(p, id string) model.ItemRef { return model.ItemRef{Project: p, Item: id} }
		// 막히는 카드: 살아 있는 것만, 프로젝트 · id 순. 폐기 관문의 수 · 이름과 같다.
		if got, want := L.Dependents["a"], []model.ItemRef{ref("p", "b"), ref("p", "c"), ref("q", "qx"), ref("r", "rb")}; !slices.Equal(got, want) {
			t.Errorf("a 를 기다리는 카드 = %v, 원하는 것 %v", got, want)
		}
		for _, id := range []string{"a", "b", "c", "e"} {
			n, err := s.Dependents(ctx, "p", id)
			if err != nil {
				t.Fatal(err)
			}
			names, err := s.DependentItems(ctx, "p", id)
			if err != nil {
				t.Fatal(err)
			}
			if n != len(L.Dependents[id]) || len(names) != n {
				t.Errorf("%s: 보드 %d 장 · 폐기 관문 %d 장(%v) - 같은 판정이어야 한다", id, len(L.Dependents[id]), n, names)
			}
		}
		if _, ok := L.Dependents["d"]; ok {
			t.Error("아무도 안 기다리는 카드에 키가 있다")
		}
		// 요약: 범위 안은 제목 · 상태, 범위 밖은 좌표만, 원장에 없으면 Missing. 커밋 · 잡 선행은 요약이 없다.
		if b := L.Briefs[ref("p", "a")]; b.Missing || b.OutOfScope || b.Brief.Title != "제목 a" || b.Brief.State != model.ItemOpen {
			t.Errorf("a 요약 = %+v", b)
		}
		for _, r := range []model.ItemRef{ref("q", "qa"), ref("q", "qx")} {
			if b := L.Briefs[r]; !b.OutOfScope || b.Brief.Title != "" || b.Brief.State != "" {
				t.Errorf("범위 밖 %v 요약 = %+v - 제목 · 상태 없이 OutOfScope 여야 한다", r, b)
			}
		}
		if b := L.Briefs[ref("r", "rb")]; b.OutOfScope || b.Brief.Title != "제목 rb" {
			t.Errorf("범위 안 다른 프로젝트 요약 = %+v", b)
		}
		if b := L.Briefs[ref("p", "gone")]; !b.Missing || b.Brief.Title != "" {
			t.Errorf("원장에 없는 선행 = %+v", b)
		}
		if _, ok := L.Briefs[ref("r", "rdone")]; ok {
			t.Error("끝난 막히는 항목의 요약을 읽었다")
		}
		// 마지막 판단: 상세 판단 전문의 첫 판단과 같다. 다른 프로젝트 · 카드 아닌 링크는 안 센다. 제목 · 본문은 앞만 읽는다.
		for _, id := range []string{"b", "e"} {
			l, ok := L.LastJudgments[id]
			full, err := s.JudgmentsForItem(ctx, "p", id)
			if err != nil {
				t.Fatal(err)
			}
			if !ok || len(full) == 0 || l.ID != full[0].ID || l.ID != last.ID || l.Kind != model.JudgmentDecision || !l.At.Equal(last.At) {
				t.Errorf("%s 의 마지막 판단 = %+v, 상세 첫 판단 %+v", id, l, full)
			}
			if n := len([]rune(l.Body)); n != judgmentLineRead {
				t.Errorf("%s 판단 본문 %d 룬 - 앞 %d 룬만 읽어야 한다", id, n, judgmentLineRead)
			}
		}
		if _, ok := L.LastJudgments["a"]; ok {
			t.Error("판단이 없는 카드에 키가 있다")
		}

		// 축마다 따로 실패한다: 선행이 실패해도 마지막 판단 · 가족 · 카드는 선다(둘 다 nil - 「없음」이 아니라 「모름」).
		s.asideFault = func(axis string) bool { return axis == AxisAfter }
		snap, err = s.BoardSnapshot(ctx, "p", 30, BoardAxes{Structure: true, Scope: inPR})
		s.asideFault = nil
		if err != nil || snap.Structure.AfterErr == nil || snap.Structure.Briefs != nil || snap.Structure.Dependents != nil ||
			snap.Structure.JudgmentErr != nil || len(snap.Structure.LastJudgments) == 0 || snap.Structure.FamilyErr != nil || len(snap.Items) == 0 {
			t.Fatalf("선행 실패 = %v, %+v - 선행만 실패여야 한다", err, snap.Structure.BoardLinks)
		}
		s.asideFault = func(axis string) bool { return axis == AxisLastJudgment }
		snap, err = s.BoardSnapshot(ctx, "p", 30, BoardAxes{Structure: true, Scope: inPR})
		s.asideFault = nil
		if err != nil || snap.Structure.JudgmentErr == nil || snap.Structure.LastJudgments != nil || snap.Structure.AfterErr != nil ||
			len(snap.Structure.Dependents) == 0 {
			t.Fatalf("판단 실패 = %v, %+v - 마지막 판단만 실패여야 한다", err, snap.Structure.BoardLinks)
		}
		// 범위 판정이 실패하면 선행 축 실패다(범위 안 · 밖으로 접지 않는다).
		failing := func(_ context.Context, _ ScopeReader, project string) (bool, error) {
			if project == "p" {
				return true, nil
			}
			return false, context.DeadlineExceeded
		}
		snap, err = s.BoardSnapshot(ctx, "p", 30, BoardAxes{Structure: true, Scope: failing})
		if err != nil || snap.Structure.AfterErr == nil || snap.Structure.Briefs != nil || snap.Structure.Dependents != nil {
			t.Fatalf("범위 판정 실패 = %v, %+v - 선행 축 실패여야 한다", err, snap.Structure.BoardLinks)
		}
	})
}
