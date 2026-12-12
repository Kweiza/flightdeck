package store

import (
	"context"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
)

// 넘기기 기록의 읽기 · 내림(PG): 일괄 읽기와 한 카드 읽기가 넘기기를 같은 규칙으로 읽고, 넘긴 열린 차례가 남아 있으면 39→38 을 거절한다.

// handoffConv 는 시험의 대화 열쇠다(기계 m-<n>, cc cc-<n>).
func handoffConv(n int) judge.CardSession {
	return judge.CardSession{ID: fmt.Sprintf("s-%d", n), Machine: fmt.Sprintf("m-%d", n), CC: fmt.Sprintf("cc-%d", n)}
}

// handTo 는 카드의 지금 물은 차례를 대화 to 로 넘긴다(via 갈래).
func handTo(t *testing.T, s *Store, project, item string, to judge.CardSession, via string) {
	t.Helper()
	if err := s.Tx(context.Background(), func(tx *Tx) error {
		open, err := tx.AskedTurn(project, item)
		if err != nil {
			return err
		}
		_, err = tx.HandAsker(HandoffWrite{Project: project, Item: item, From: open, To: to, Via: via, By: "owner"})
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

// 일괄 읽기(askedTurnsIn - 수신함 · 추천 · 미리 보기)는 한 카드 읽기(Tx.AskedTurn - 쓰기 관문)와 같은 차례 · 물은 세션 · 세대 · 갈래다: 무작위
// 기록 열(진입 · 보드 넘기기 · pick 넘기기 · 다른 차례의 넘기기 · 못 읽는 넘기기 · 모르는 갈래), 넘긴 뒤 옮긴 카드(경계가 넘겨받은 갈래를
// 잇는다), 같은 좌표의 새 카드(옛 카드의 넘기기를 안 읽는다).
func TestAskedTurnsInAgreesWithOneCardReadAcrossHandoffs(t *testing.T) {
	ctx := context.Background()
	s := newPGStore(t, lockTimeout)
	addAccount(t, s, "owner", "admin")
	for _, p := range []string{"p", "q"} {
		pgExec(t, s, `INSERT INTO project(id, path, default_branch, created_at) VALUES (?, ?, 'main', '2026-01-01T00:00:00.000000Z')`, p, "/r/"+p)
	}
	add := func(project, id string) {
		t.Helper()
		if err := s.AddItem(ctx, model.Item{Project: project, ID: id, Title: "t", Body: "b", Labels: []string{judge.StatusHuman},
			Assignee: "owner", CreatedAt: time.Now()}); err != nil {
			t.Fatal(err)
		}
	}
	rawHandoff := func(project, item, body string) {
		t.Helper()
		pgExec(t, s, `INSERT INTO event(at, project, kind, payload) VALUES (?, ?, 'item.asker_handoff', ?)`,
			fmtTime(time.Now().UTC()), project, body)
	}
	rng := rand.New(rand.NewPCG(7, 38))
	var keys []model.ItemRef
	handed := 0
	for i := range 24 {
		id := fmt.Sprintf("c%02d", i)
		add("p", id)
		keys = append(keys, model.ItemRef{Project: "p", Item: id})
		for range 1 + rng.IntN(5) {
			var open judge.AskedOpen
			if err := s.Tx(ctx, func(tx *Tx) (err error) { open, err = tx.AskedTurn("p", id); return err }); err != nil {
				t.Fatal(err)
			}
			switch op := rng.IntN(6); {
			case op == 0 || open.Turn <= 0:
				c := handoffConv(rng.IntN(4))
				if err := s.Tx(ctx, func(tx *Tx) error {
					return tx.insertHumanTurnEntry("p", id, "", turnMark{known: true, asker: turnAskerOfSession(&c)})
				}); err != nil {
					t.Fatal(err)
				}
			case op == 1:
				handTo(t, s, "p", id, handoffConv(rng.IntN(4)), judge.HandedBoard)
				handed++
			case op == 2:
				handTo(t, s, "p", id, handoffConv(rng.IntN(4)), judge.HandedPick)
				handed++
			case op == 3:
				rawHandoff("p", id, fmt.Sprintf(`{"item":%q,"turn":%d,"asker":{"session":"s-9","machine":"m-9","cc":"cc-9"},"via":"board"}`,
					id, open.Turn+1000))
			case op == 4:
				rawHandoff("p", id, fmt.Sprintf(`{"item":%q,"turn":%d,"asker":null,"via":"board"}`, id, open.Turn))
			default:
				rawHandoff("p", id, fmt.Sprintf(`{"item":%q,"turn":%d,"asker":{"session":"s-9","machine":"m-9","cc":"cc-9"},"via":"x"}`,
					id, open.Turn))
			}
		}
	}
	if handed < 5 {
		t.Fatalf("전제: 넘기기 %d 번 - 무작위 열이 넘기기를 거의 안 냈다", handed)
	}
	// 넘긴 뒤 옮긴 카드: 이동 경계가 넘겨받은 물은 세션과 갈래를 잇는다.
	add("p", "moved")
	handTo(t, s, "p", "moved", handoffConv(5), judge.HandedBoard)
	if _, err := s.MoveItem(ctx, MoveWrite{Project: "p", ItemID: "moved", To: "q"}); err != nil {
		t.Fatal(err)
	}
	keys = append(keys, model.ItemRef{Project: "q", Item: "moved"})
	// 같은 좌표의 새 카드: 떠난 옛 카드의 넘기기 기록(지금 카드보다 이르다)을 안 읽는다.
	pgExec(t, s, `INSERT INTO event(at, project, kind, payload) VALUES ('2026-01-01T00:00:00.000000Z', 'q', 'item.human_turn',
		'{"item":"reborn","asker":null,"tx":"committed"}')`)
	rawHandoff("q", "reborn", `{"item":"reborn","turn":1,"asker":{"session":"s-9","machine":"m-9","cc":"cc-9"},"via":"board"}`)
	add("q", "reborn")
	keys = append(keys, model.ItemRef{Project: "q", Item: "reborn"})

	var gates map[model.ItemRef]CardGate
	if err := s.ReadTx(ctx, func(r Reader) (err error) {
		gates, err = AskerGatesIn(ctx, r, judge.GatePick, keys, judge.GateWriter{}, "", time.Now())
		return err
	}); err != nil {
		t.Fatal(err)
	}
	sawHanded := 0
	for _, k := range keys {
		var one judge.AskedOpen
		if err := s.Tx(ctx, func(tx *Tx) (err error) { one, err = tx.AskedTurn(k.Project, k.Item); return err }); err != nil {
			t.Fatal(err)
		}
		got := gates[k].Open
		if got.Turn != one.Turn || got.Mark != one.Mark || got.Handed != one.Handed || got.Asked.Only != one.Asked.Only ||
			(got.Asked.Asker == nil) != (one.Asked.Asker == nil) || got.Asked.Asker != nil && *got.Asked.Asker != *one.Asked.Asker {
			t.Errorf("%s/%s: 일괄 %+v · 한 카드 %+v", k.Project, k.Item, got, one)
		}
		if one.Handed != "" {
			sawHanded++
		}
	}
	if sawHanded == 0 {
		t.Fatal("전제: 넘겨받은 카드가 하나도 없다")
	}
	moved := gates[model.ItemRef{Project: "q", Item: "moved"}].Open
	if moved.Turn <= 0 || moved.Handed != judge.HandedBoard || moved.Asked.Asker == nil || moved.Asked.Asker.CC != "cc-5" {
		t.Fatalf("옮긴 카드가 넘겨받은 물은 세션 · 갈래를 안 이었다: %+v", moved)
	}
	if reborn := gates[model.ItemRef{Project: "q", Item: "reborn"}].Open; reborn.Asked.Asker != nil || reborn.Handed != "" {
		t.Fatalf("새 카드가 옛 카드의 넘기기를 읽었다: %+v", reborn)
	}
}

// 내림(B6): 넘긴 열린 물은 차례가 남아 있으면 39→38 을 거절하고 아무것도 안 바꾼다(그 카드를 글에 댄다). 같은 대화로 되넘겨 38 꼴과 같아진
// 카드 · 닫힌 차례는 막지 않는다. 38 으로 내린 원장은 갓 깐 38 과 같고, 다시 올리면 갓 깐 39 와 같다.
func TestMigrate039DownRefusesAHandedOpenTurn(t *testing.T) {
	ctx := context.Background()
	want := map[int][]string{}
	for _, v := range []int{38, 39} {
		_, fresh := ledgerAtVersion(t, v)
		want[v] = catalogSnapshot(t, fresh)
	}
	// 넘기기는 지금 판의 쓰기(HandAsker - 판 40 의 칸을 읽는다)라 지금 판에서 쓰고 39 로 내린 뒤 잰다(40 · 41 은 쓸 때 정한 칸 · 생존 표라 비우고 내린다).
	path, s := ledgerAtVersion(t, SchemaVersion)
	addAccount(t, s, "owner", "admin")
	pgExec(t, s, `INSERT INTO project(id, path, default_branch, created_at) VALUES ('p', '/r/p', 'main', '2026-01-01T00:00:00.000000Z')`)
	for _, id := range []string{"handed", "back"} {
		pgExec(t, s, `INSERT INTO item(project, id, title, body, paths, labels, state, created_at, assignee)
			VALUES ('p', ?, 't', 'b', '[]', ?, 'open', ?, 'owner')`, id, `["`+judge.StatusHuman+`"]`, fmtTime(time.Now()))
		a := handoffConv(1)
		if err := s.Tx(ctx, func(tx *Tx) error {
			return tx.insertHumanTurnEntry("p", id, "", turnMark{known: true, asker: turnAskerOfSession(&a)})
		}); err != nil {
			t.Fatal(err)
		}
		handTo(t, s, "p", id, handoffConv(2), judge.HandedBoard)
	}
	handTo(t, s, "p", "back", handoffConv(1), judge.HandedBoard) // 같은 대화로 되넘김 - 38 꼴과 물은 세션이 같다
	if err := MigrateTo(ctx, path, 39, quietLog()); err != nil {
		t.Fatalf("지금 판 → 39: %v", err)
	}

	events := pgCount(t, s, `SELECT count(*) FROM event`)
	err := MigrateTo(ctx, path, 38, quietLog())
	if err == nil || !strings.Contains(err.Error(), "p/handed") || strings.Contains(err.Error(), "p/back") || !strings.Contains(err.Error(), "증분 39") {
		t.Fatalf("넘긴 열린 차례가 있는 39→38 = %v - 거절하고 p/handed 만 대야 한다", err)
	}
	if v, r, idx, n := downFacts(t, s, 39, "event_asker_handoff_by_item"); v != 39 || r != 1 || !idx || int64(n) != events {
		t.Fatalf("거절한 내림이 원장을 바꿨다: 판 %d · 판 39 행 %d · 색인 %v · 이벤트 %d(기대 39 · 1 · true · %d)", v, r, idx, n, events)
	}

	if err := s.SetLabels(ctx, "p", "handed", []string{}, ""); err != nil { // 사람 상태를 떼면 차례가 끝난다(judge.EndsAskedTurn)
		t.Fatal(err)
	}
	if err := MigrateTo(ctx, path, 38, quietLog()); err != nil {
		t.Fatalf("차례를 닫은 뒤 39→38: %v", err)
	}
	if got := catalogSnapshot(t, s); !slices.Equal(got, want[38]) {
		added, removed := catalogDiff(want[38], got)
		t.Fatalf("내린 판 38 이 갓 깐 판과 다르다: 더함 %q 지움 %q", added, removed)
	}
	if err := raiseLedger(t, path, 39, nil); err != nil {
		t.Fatalf("38→39: %v", err)
	}
	if got := catalogSnapshot(t, s); !slices.Equal(got, want[39]) {
		added, removed := catalogDiff(want[39], got)
		t.Fatalf("다시 올린 판 39 가 갓 깐 판과 다르다: 더함 %q 지움 %q", added, removed)
	}
}
