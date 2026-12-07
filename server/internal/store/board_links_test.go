package store

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/model"
)

// TestBoardSnapshotLinks 는 칸반 스냅숏의 선행 축(카드 선행 좌표 · 요약 · 막히는 카드)과 마지막 판단 축을 잰다.
//
//   - 막히는 카드는 폐기 관문(Dependents · DependentItems)과 같은 판정이다: 살아 있는(open · claimed) 항목만, 교차 프로젝트 선행 포함, 같은
//     (항목, 선행)이 여러 행이어도 한 번. 범위 밖 프로젝트의 것은 수(Hidden)로만 - 좌표 · 요약을 읽지 않는다. 끝난 카드는 아무것도 막지
//     않는다(judge.ItemDepSatisfied - 키가 없다).
//   - 다른 카드의 요약은 부모 요약과 같은 범위 판정 하나다: 범위 밖 프로젝트는 제목 · 상태를 읽지 않고(OutOfScope), 원장에 없으면 Missing.
//   - 마지막 판단은 상세의 판단 전문(JudgmentsForItem)의 첫 판단과 같다(같은 술어 · 같은 차례). 다른 프로젝트의 같은 id 를 겨눈 링크는 안 센다.
//   - 묶음(boardLinkBatch)을 2 로 줄여도 같다. 축마다 따로 실패한다(보조 축 저장점): 좌표를 못 읽으면 좌표도 nil, 좌표를 읽은 뒤 막히는 카드 ·
//     요약이 실패하면 좌표는 남는다. 표 전용 축을 안 물으면(Links 거짓 - 칸반 머리) 아무것도 안 읽는다.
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
		add("p", "f")                         // 끝남 - g 가 기다려도 아무것도 막지 않는다(끝난 선행은 충족)
		add("p", "g", model.After{Item: "f"})
		add("p", "e", model.After{Item: "b"}, model.After{Project: "r", Item: "rb"})
		add("q", "qa")
		add("q", "qx", model.After{Project: "p", Item: "a"}) // 범위 밖 프로젝트가 a 를 기다린다 - 수만
		add("r", "rb", model.After{Project: "p", Item: "a"}) // 범위 안 다른 프로젝트 - 좌표 · 제목
		add("r", "rdone", model.After{Project: "p", Item: "a"})
		pgExec(t, s, `UPDATE item SET state = 'done', close_reason = '끝', closed_at = created_at WHERE (project = 'p' AND id IN ('d', 'f')) OR (project = 'r' AND id = 'rdone')`)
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
		axes := BoardAxes{Structure: true, Scope: inPR, Links: true, LastJudgment: true}
		snap, err := s.BoardSnapshot(ctx, "p", 30, axes)
		if err != nil || snap.Structure == nil {
			t.Fatalf("구조 축 = %v", err)
		}
		L := snap.Structure.BoardLinks
		if L.AfterErr != nil || L.JudgmentErr != nil {
			t.Fatalf("축 실패 = %v · %v", L.AfterErr, L.JudgmentErr)
		}
		ref := func(p, id string) model.ItemRef { return model.ItemRef{Project: p, Item: id} }
		// 막히는 카드: 살아 있는 것만, 프로젝트 · id 순. 범위 밖(q)은 수로만. 폐기 관문의 수 · 이름과 같다.
		if got, want := L.Dependents["a"].Refs, []model.ItemRef{ref("p", "b"), ref("p", "c"), ref("r", "rb")}; !slices.Equal(got, want) ||
			L.Dependents["a"].Total != 4 || L.Dependents["a"].Hidden != 1 {
			t.Errorf("a 를 기다리는 카드 = %+v, 원하는 좌표 %v · 전체 4 · 범위 밖 1", L.Dependents["a"], want)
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
			if n != L.Dependents[id].Total || len(names) != n {
				t.Errorf("%s: 보드 %d 장 · 폐기 관문 %d 장(%v) - 같은 판정이어야 한다", id, L.Dependents[id].Total, n, names)
			}
		}
		for _, id := range []string{"d", "f"} { // d 는 아무도 안 기다린다, f 는 g 가 기다리지만 끝났다(충족 - 아무것도 막지 않는다)
			if d, ok := L.Dependents[id]; ok {
				t.Errorf("끝난 카드 %s 에 막히는 카드 %+v 가 있다", id, d)
			}
		}
		if n, err := s.Dependents(ctx, "p", "f"); err != nil || n != 1 {
			t.Fatalf("f 를 기다리는 살아 있는 항목 = %d, %v - 1 이어야 시험이 뜻이 있다", n, err)
		}
		// 원래 선행 좌표: 원장 차례 그대로, 선행 없는 카드는 키가 없다.
		if c := L.After["c"]; len(c) != 4 || c[0].Item != "a" || c[1].Project != "q" || c[3].Job != "j1" {
			t.Errorf("c 의 선행 좌표 = %+v", c)
		}
		if _, ok := L.After["a"]; ok || L.After == nil {
			t.Errorf("선행 없는 카드 a = %+v", L.After)
		}
		// 요약: 범위 안은 제목 · 상태, 범위 밖은 좌표만, 원장에 없으면 Missing. 커밋 · 잡 선행은 요약이 없다.
		if b := L.Briefs[ref("p", "a")]; b.Missing || b.OutOfScope || b.Brief.Title != "제목 a" || b.Brief.State != model.ItemOpen {
			t.Errorf("a 요약 = %+v", b)
		}
		if b := L.Briefs[ref("q", "qa")]; !b.OutOfScope || b.Brief.Title != "" || b.Brief.State != "" {
			t.Errorf("범위 밖 선행 요약 = %+v - 제목 · 상태 없이 OutOfScope 여야 한다", b)
		}
		if _, ok := L.Briefs[ref("q", "qx")]; ok {
			t.Error("범위 밖 막히는 카드의 좌표를 읽었다 - 수로만 남아야 한다")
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

		// 축마다 따로 실패한다: 선행이 실패해도 마지막 판단 · 가족 · 카드는 선다(둘 다 nil - 「없음」이 아니라 「모름」). 좌표를 읽은 뒤의
		// 실패면 좌표는 남는다.
		s.asideFault = func(axis string) bool { return axis == AxisAfter }
		snap, err = s.BoardSnapshot(ctx, "p", 30, axes)
		s.asideFault = nil
		mustSnap(t, "선행 실패", err)
		if snap.Structure.AfterErr == nil || snap.Structure.Briefs != nil || snap.Structure.Dependents != nil ||
			snap.Structure.JudgmentErr != nil || len(snap.Structure.LastJudgments) == 0 || snap.Structure.FamilyErr != nil || len(snap.Items) == 0 ||
			len(snap.Structure.After["c"]) != 4 {
			t.Fatalf("선행 실패 = %v, %+v - 선행만 실패이고 좌표는 남아야 한다", err, snap.Structure.BoardLinks)
		}
		// 원래 좌표(item_after)를 못 읽으면 좌표도 「모름」(nil)이고 막히는 카드 · 요약도 안 읽는다. 카드 · 마지막 판단은 선다.
		s.asideFault = func(axis string) bool { return axis == asideAfterCoords }
		snap, err = s.BoardSnapshot(ctx, "p", 30, axes)
		s.asideFault = nil
		mustSnap(t, "선행 좌표 실패", err)
		if snap.Structure.AfterErr == nil || snap.Structure.After != nil || snap.Structure.Briefs != nil ||
			snap.Structure.Dependents != nil || snap.Structure.JudgmentErr != nil || len(snap.Structure.LastJudgments) == 0 || len(snap.Items) == 0 {
			t.Fatalf("선행 좌표 실패 = %v, %+v - 선행 축 전부 nil · 실패 한 줄이어야 한다", err, snap.Structure.BoardLinks)
		}
		s.asideFault = func(axis string) bool { return axis == AxisLastJudgment }
		snap, err = s.BoardSnapshot(ctx, "p", 30, axes)
		s.asideFault = nil
		mustSnap(t, "판단 실패", err)
		if snap.Structure.JudgmentErr == nil || snap.Structure.LastJudgments != nil || snap.Structure.AfterErr != nil ||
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
		snap, err = s.BoardSnapshot(ctx, "p", 30, BoardAxes{Structure: true, Scope: failing, Links: true})
		mustSnap(t, "범위 판정 실패", err)
		if snap.Structure.AfterErr == nil || snap.Structure.Briefs != nil || snap.Structure.Dependents != nil {
			t.Fatalf("범위 판정 실패 = %v, %+v - 선행 축 실패여야 한다", err, snap.Structure.BoardLinks)
		}
		// 표 전용 축을 안 물으면(칸반 머리) 아무것도 안 읽는다 - 실패도 없다(item_after 를 못 읽는 원장에서도).
		pgExec(t, s, `ALTER TABLE item_after RENAME TO item_after_hidden`)
		snap, err = s.BoardSnapshot(ctx, "p", 30, BoardAxes{Structure: true, Scope: inPR})
		pgExec(t, s, `ALTER TABLE item_after_hidden RENAME TO item_after`)
		mustSnap(t, "표 전용 축 안 물음", err)
		if L := snap.Structure.BoardLinks; L.After != nil || L.Dependents != nil || L.Briefs != nil || L.LastJudgments != nil ||
			L.AfterErr != nil || L.JudgmentErr != nil || len(snap.Items) == 0 {
			t.Fatalf("표 전용 축 안 물음 = %v, %+v - 아무것도 안 읽어야 한다", err, L)
		}
		// 마지막 판단만 물으면(대시보드의 막힘 타일) 선행 축은 안 읽는다 - item_after 를 못 읽는 원장에서도 실패 없이 판단만 선다.
		pgExec(t, s, `ALTER TABLE item_after RENAME TO item_after_hidden`)
		snap, err = s.BoardSnapshot(ctx, "p", 30, BoardAxes{Structure: true, Scope: inPR, LastJudgment: true})
		pgExec(t, s, `ALTER TABLE item_after_hidden RENAME TO item_after`)
		mustSnap(t, "마지막 판단만", err)
		if L := snap.Structure.BoardLinks; L.After != nil || L.Dependents != nil || L.Briefs != nil || L.AfterErr != nil ||
			L.JudgmentErr != nil || len(L.LastJudgments) == 0 {
			t.Fatalf("마지막 판단만 = %v, %+v - 선행 축은 nil, 마지막 판단은 읽어야 한다", err, L)
		}
	})
}

// mustSnap 은 축 하나의 실패가 보드 읽기 전체를 실패시키지 않았는가다(실패면 스냅숏이 없다 - 뒤 단정이 nil 을 읽기 전에 멈춘다).
func mustSnap(t *testing.T, what string, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("%s: 보드 읽기 전체가 실패했다(%v) - 축 하나의 실패는 그 축의 실패 한 줄이어야 한다", what, err)
	}
}

// TestBoardDependentsBounded 는 막히는 카드의 상한이 읽기에도 걸리는가다: 카드 하나(hub)를 1000 장이 기다려도(같은 프로젝트 600 · 범위 안 다른
// 프로젝트 300 · 범위 밖 100) 셈은 전부(Total 1000 · Hidden 100)이고, 좌표는 범위 안 앞 BoardDependentsLimit 개(프로젝트 · id 순)만, 요약도 그
// 좌표 · 카드 선행만 읽는다.
func TestBoardDependentsBounded(t *testing.T) {
	onLedger(t, func(t *testing.T, s *Store) {
		ctx := context.Background()
		for _, p := range []string{"p", "q", "r"} {
			seed(t, s, p)
		}
		if err := s.AddItem(ctx, model.Item{Project: "p", ID: "hub", Title: "허브", Body: "본문"}); err != nil {
			t.Fatal(err)
		}
		for _, c := range []struct {
			project string
			n       int
		}{{"p", 600}, {"r", 300}, {"q", 100}} {
			pgExec(t, s, `INSERT INTO item (project, id, title, body, created_at) SELECT '`+c.project+`', 'k' || lpad(g::text, 4, '0'), '제목 ' || g, '본문', `+
				`'2026-01-01T00:00:00Z' FROM generate_series(1, `+strconv.Itoa(c.n)+`) g`)
			pgExec(t, s, `INSERT INTO item_after (project, item_id, dep_item, dep_project) SELECT '`+c.project+`', 'k' || lpad(g::text, 4, '0'), 'hub', 'p' `+
				`FROM generate_series(1, `+strconv.Itoa(c.n)+`) g`)
		}
		notQ := func(_ context.Context, _ ScopeReader, project string) (bool, error) { return project != "q", nil }
		snap, err := s.BoardSnapshot(ctx, "p", 30, BoardAxes{Structure: true, Scope: notQ, Links: true})
		if err != nil || snap.Structure == nil || snap.Structure.AfterErr != nil {
			t.Fatalf("스냅숏 = %v, %+v", err, snap.Structure)
		}
		L := snap.Structure.BoardLinks
		d := L.Dependents["hub"]
		if d.Total != 1000 || d.Hidden != 100 || len(d.Refs) != BoardDependentsLimit || d.Refs[0] != (model.ItemRef{Project: "p", Item: "k0001"}) ||
			d.Refs[BoardDependentsLimit-1] != (model.ItemRef{Project: "p", Item: fmt.Sprintf("k%04d", BoardDependentsLimit)}) {
			t.Fatalf("hub 를 기다리는 카드 = 전체 %d · 범위 밖 %d · 좌표 %d %v", d.Total, d.Hidden, len(d.Refs), d.Refs)
		}
		// 요약은 그 좌표(20)와 카드들의 선행(hub 하나)만 읽었다 - 기다리는 1000 장의 좌표를 담지 않는다.
		if len(L.Briefs) != BoardDependentsLimit+1 {
			t.Fatalf("요약 %d 개 - 범위 안 앞 %d 개 + 선행 hub 하나여야 한다", len(L.Briefs), BoardDependentsLimit)
		}
		if n, err := s.Dependents(ctx, "p", "hub"); err != nil || n != d.Total {
			t.Fatalf("폐기 관문 수 = %d, %v - 보드 셈 %d 와 같아야 한다", n, err, d.Total)
		}
	})
}

// TestLastJudgmentBudget 은 마지막 판단 축의 시간 상한(lastJudgmentBudget · withStatementBudget)을 잰다:
//
//   - 판단이 몇만 건 걸린 카드가 상한을 넘으면 그 축만 실패한다(JudgmentErr 가 상한을 말하고 LastJudgments 는 nil) - 스냅숏 · 카드 ·
//     같은 Tx 의 뒤 축(사람 차례 시각)은 선다.
//   - 상한은 그 축에만 걸린다: 넘어 되감긴 뒤에도, 넘지 않고 끝난 뒤에도 그 Tx 의 statement_timeout 은 앞 값이다.
//   - 상한 안이면 같은 판정이다(가장 늦은 판단).
func TestLastJudgmentBudget(t *testing.T) {
	onLedger(t, func(t *testing.T, s *Store) {
		ctx := context.Background()
		seed(t, s, "p")
		for _, id := range []string{"a", "b"} {
			if err := s.AddItem(ctx, model.Item{Project: "p", ID: id, Title: id, Body: "본문"}); err != nil {
				t.Fatal(err)
			}
		}
		pgExec(t, s, `INSERT INTO judgment(id, project, at, kind, title, body)
			SELECT 'j' || lpad(i::text, 6, '0'), 'p', to_char(timestamp '2026-01-01' + i * interval '1 second', 'YYYY-MM-DD"T"HH24:MI:SS.US"Z"'),
			       CASE WHEN i = 50000 THEN 'blocked' ELSE 'decision' END, 't', repeat('본문', 50)
			FROM generate_series(1, 50000) i`)
		pgExec(t, s, `INSERT INTO judgment_link(judgment_id, target_kind, target_id) SELECT 'j' || lpad(i::text, 6, '0'), 'item', 'a' FROM generate_series(1, 50000) i`)
		pgExec(t, s, `ANALYZE judgment; ANALYZE judgment_link`)
		axes := BoardAxes{Structure: true, Scope: func(context.Context, ScopeReader, string) (bool, error) { return true, nil }, LastJudgment: true,
			HumanTurns: true}

		snap, err := s.BoardSnapshot(ctx, "p", 30, axes)
		mustSnap(t, "상한 안", err)
		if l := snap.Structure.LastJudgments["a"]; snap.Structure.JudgmentErr != nil || l.ID != "j050000" || l.Kind != model.JudgmentBlocked {
			t.Fatalf("상한 안 = %+v · %v - 가장 늦은 판단 j050000 이어야 한다", l, snap.Structure.JudgmentErr)
		}

		defer func(b time.Duration) { lastJudgmentBudget = b }(lastJudgmentBudget)
		lastJudgmentBudget = time.Millisecond
		snap, err = s.BoardSnapshot(ctx, "p", 30, axes)
		mustSnap(t, "상한 넘음", err)
		if e := snap.Structure.JudgmentErr; e == nil || !strings.Contains(e.Error(), "시간 상한") || snap.Structure.LastJudgments != nil ||
			snap.Structure.HumanTurnsErr != nil || len(snap.Items) != 2 {
			t.Fatalf("상한 넘음 = %v · %v · 사람 차례 %v · 카드 %d - 마지막 판단만 상한 실패여야 한다", e, snap.Structure.LastJudgments,
				snap.Structure.HumanTurnsErr, len(snap.Items))
		}

		// 상한은 그 축에만 걸리고 되돌아간다(넘어 되감긴 뒤 · 넘지 않고 끝난 뒤 둘 다).
		show := func(q *txConn) string {
			t.Helper()
			var v string
			if err := q.QueryRowContext(ctx, `SHOW statement_timeout`).Scan(&v); err != nil {
				t.Fatal(err)
			}
			return v
		}
		if err := s.readTx(ctx, func(q *txConn) error {
			aside := &Tx{tx: q, ctx: ctx, s: s}
			before := show(q)
			aerr, err := s.readAside(aside, "slow", func() error {
				return withStatementBudget(ctx, q, 20*time.Millisecond, func() error {
					_, err := q.ExecContext(ctx, `SELECT pg_sleep(0.5)`)
					return err
				})
			})
			if err != nil || aerr == nil || !strings.Contains(aerr.Error(), "시간 상한") || show(q) != before {
				t.Errorf("넘은 축 = %v · %v · 뒤 설정 %q - 축 실패이고 설정은 %q 여야 한다", err, aerr, show(q), before)
			}
			inside := ""
			aerr, err = s.readAside(aside, "fast", func() error {
				return withStatementBudget(ctx, q, 1500*time.Millisecond, func() error { inside = show(q); return nil })
			})
			if err != nil || aerr != nil || inside != "1500ms" || show(q) != before {
				t.Errorf("안 넘은 축 = %v · %v · 안 %q · 뒤 %q - 안은 1500ms, 뒤는 %q 여야 한다", err, aerr, inside, show(q), before)
			}
			_, err = q.ExecContext(ctx, `SELECT pg_sleep(0.05)`)
			return err
		}); err != nil {
			t.Fatalf("상한 뒤 문장: %v", err)
		}
	})
}
