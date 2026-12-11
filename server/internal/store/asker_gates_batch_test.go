package store

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
)

// 수신함 · 추천의 관문 미리 보기(AskerGatesIn)는 카드 수에 비례해 질의하지 않는다: 같은 대화가 물은 열린 차례 카드가 2장이든 40장이든
// 질의 수가 같다(카드 행 · 물은 차례 경계는 프로젝트마다 묶음 하나, 물은 대화의 관측은 대화마다 한 번). 판정은 카드마다 그대로다 - 차례는
// 그 카드의 진입 id, 물은 대화 자신은 PassAsker, 남은 관측이 없으면 OpenAskerGone, 차례 밖 카드는 OpenNoTurn.
func TestAskerGatesInQueriesDoNotGrowWithCards(t *testing.T) {
	ctx := context.Background()
	s := newPGStore(t, lockTimeout)
	addAccount(t, s, "owner", "admin")
	asker := model.TurnAsker{Session: "s-asker", Machine: "m", CC: "cc-asker"}
	entries := map[string]int64{}
	seed := func(project string, n int) []model.ItemRef {
		pgExec(t, s, `INSERT INTO project(id, path, default_branch, created_at) VALUES (?, ?, 'main', '2026-01-01T00:00:00.000000Z')`,
			project, "/r/"+project)
		var keys []model.ItemRef
		for i := range n {
			id := fmt.Sprintf("%s-c%02d", project, i)
			if err := s.AddItem(ctx, model.Item{Project: project, ID: id, Title: "t", Body: "b", Labels: []string{judge.StatusHuman},
				Assignee: "owner", CreatedAt: time.Now()}); err != nil {
				t.Fatal(err)
			}
			if err := s.Tx(ctx, func(tx *Tx) error {
				return tx.insertHumanTurnEntry(project, id, "", turnMark{known: true, asker: &asker})
			}); err != nil {
				t.Fatal(err)
			}
			entries[project+"/"+id] = pgCount(t, s, `SELECT max(id) FROM event WHERE kind = 'item.human_turn' AND project = ? AND payload::json ->> 'item' = ?`,
				project, id)
			keys = append(keys, model.ItemRef{Project: project, Item: id})
		}
		return keys
	}
	small, large := seed("p-small", 2), seed("p-large", 40)
	if err := s.AddItem(ctx, model.Item{Project: "p-large", ID: "plain", Title: "t", Body: "b", CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	large = append(large, model.ItemRef{Project: "p-large", Item: "plain"})
	other := &judge.CardSession{ID: "s-other", Machine: "m", CC: "cc-other"}
	self := &judge.CardSession{ID: "s-asker-resume", Machine: "m", CC: "cc-asker"}
	run := func(keys []model.ItemRef, writer *judge.CardSession) (map[model.ItemRef]CardGate, int) {
		t.Helper()
		var out map[model.ItemRef]CardGate
		var n int
		if err := s.ReadTx(ctx, func(r Reader) error {
			c := &queryCounter{Reader: r}
			var err error
			out, err = AskerGatesIn(ctx, c, judge.GatePick, keys, judge.GateWriter{Conv: writer}, "m", time.Now())
			n = c.n
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return out, n
	}
	gotSmall, nSmall := run(small, other)
	gotLarge, nLarge := run(large, other)
	if nSmall != nLarge || nSmall > 3 {
		t.Fatalf("질의 수가 카드 수에 따라 바뀐다: 2장 %d · 41장 %d(want 같고 3 이하 - 카드 행 · 경계 · 관측 하나씩)", nSmall, nLarge)
	}
	for _, got := range []map[model.ItemRef]CardGate{gotSmall, gotLarge} {
		for k, g := range got {
			if k.Item == "plain" {
				if g.Verdict.Kind != judge.OpenNoTurn || g.Open.Turn != 0 {
					t.Fatalf("차례 밖 카드 %s: %+v", k.Item, g)
				}
				continue
			}
			if want := entries[k.Project+"/"+k.Item]; g.Open.Turn != want || g.Verdict.Kind != judge.OpenAskerGone ||
				g.Open.Asked.Asker == nil || g.Open.Asked.Asker.CC != "cc-asker" {
				t.Fatalf("%s: 차례 %d(want %d) · 판정 %s · 물은 세션 %+v", k.Item, g.Open.Turn, want, g.Verdict.Kind, g.Open.Asked.Asker)
			}
		}
	}
	if len(gotLarge) != 41 {
		t.Fatalf("판정 %d 장(want 41)", len(gotLarge))
	}
	mine, nMine := run(large, self)
	if nMine != 2 {
		t.Fatalf("물은 대화 자신의 미리 보기 질의 %d(want 2 - 관측을 안 읽는다)", nMine)
	}
	if g := mine[model.ItemRef{Project: "p-large", Item: "p-large-c07"}]; g.Verdict.Kind != judge.PassAsker {
		t.Fatalf("물은 대화 자신의 판정 %s(want PassAsker)", g.Verdict.Kind)
	}
}

// 일괄 읽기(AskerGatesIn → askedTurnsIn)의 차례는 한 카드 읽기(Tx.AskedTurn - 쓰기 관문의 읽기)와 같다: 차례 밖 카드, 진입 기록이 있는
// 카드, 옮겨 와 이어 남긴 동작 기록(carried_turn 경계)으로 옛 프로젝트의 처음 진입 id 를 잇는 카드, 같은 좌표에 살다 떠난 옛 카드의 기록이
// 지금 카드보다 이른 카드(기록 없음).
func TestAskerGatesInAgreesWithTheOneCardRead(t *testing.T) {
	ctx := context.Background()
	s := newPGStore(t, lockTimeout)
	addAccount(t, s, "owner", "admin")
	for _, p := range []string{"p", "q"} {
		pgExec(t, s, `INSERT INTO project(id, path, default_branch, created_at) VALUES (?, ?, 'main', '2026-01-01T00:00:00.000000Z')`, p, "/r/"+p)
	}
	add := func(project, id string, labels ...string) {
		t.Helper()
		if err := s.AddItem(ctx, model.Item{Project: project, ID: id, Title: "t", Body: "b", Labels: labels, Assignee: "owner",
			CreatedAt: time.Now()}); err != nil {
			t.Fatal(err)
		}
	}
	entryOf := func(project, id string) int64 {
		t.Helper()
		return pgCount(t, s, `SELECT COALESCE(max(id), 0) FROM event WHERE kind = 'item.human_turn' AND project = ? AND payload::json ->> 'item' = ?`,
			project, id)
	}
	add("q", "plain")
	add("q", "asked", judge.StatusHuman)
	add("p", "moved", judge.StatusHuman)
	origin := entryOf("p", "moved")
	if err := s.SetLabels(ctx, "p", "moved", []string{judge.StatusHumanDone}, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.MoveItem(ctx, MoveWrite{Project: "p", ItemID: "moved", To: "q"}); err != nil {
		t.Fatal(err)
	}
	pgExec(t, s, `INSERT INTO event(at, project, kind, payload) VALUES ('2026-01-01T00:00:00.000000Z', 'q', 'item.human_turn', '{"item":"reborn","tx":"committed"}')`)
	add("q", "reborn", judge.StatusHumanDone)
	keys := []model.ItemRef{{Project: "q", Item: "plain"}, {Project: "q", Item: "asked"}, {Project: "q", Item: "moved"}, {Project: "q", Item: "reborn"}}
	var gates map[model.ItemRef]CardGate
	if err := s.ReadTx(ctx, func(r Reader) (err error) {
		gates, err = AskerGatesIn(ctx, r, judge.GatePick, keys, judge.GateWriter{}, "", time.Now())
		return err
	}); err != nil {
		t.Fatal(err)
	}
	want := map[string]int64{"plain": 0, "asked": entryOf("q", "asked"), "moved": origin, "reborn": 0}
	for _, k := range keys {
		var one judge.AskedOpen
		if err := s.Tx(ctx, func(tx *Tx) (err error) { one, err = tx.AskedTurn(k.Project, k.Item); return err }); err != nil {
			t.Fatal(err)
		}
		got := gates[k].Open
		if got.Turn != want[k.Item] || one.Turn != want[k.Item] || got.Asked.Only != one.Asked.Only ||
			(got.Asked.Asker == nil) != (one.Asked.Asker == nil) || got.Asked.Asker != nil && *got.Asked.Asker != *one.Asked.Asker {
			t.Errorf("%s: 일괄 %+v · 한 카드 %+v(want 차례 %d)", k.Item, got, one, want[k.Item])
		}
	}
	if want["asked"] <= 0 || origin <= 0 {
		t.Fatalf("전제: 진입 기록 asked %d · moved %d", want["asked"], origin)
	}
}
