package store

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/model"
)

// 마지막 자식의 닫을 차례(item.children_closed)의 시험이다: 전이는 한 번 · 닫힘과 같은 트랜잭션 · 부모 열림 · 열린 자식 0, 다시 닫기 ·
// 떼기는 전이가 아니다, 셈 실패는 닫힘까지 되감고 저장점에 가둔 꼬리 읽기의 실패는 부른 쪽이 흡수하면 저장점 밖을 안 죽인다.

type closedEvent struct {
	Parent       model.ItemRef `json:"parent"`
	Last         model.ItemRef `json:"last"`
	Total        int           `json:"total"`
	Via          string        `json:"via"`
	Actor        string        `json:"actor"`
	ActorAccount string        `json:"actor_account"`
	Tx           string        `json:"tx"`
	Project      string        `json:"-"`
	Session      string        `json:"-"`
}

func childrenClosedEvents(t *testing.T, s *Store) []closedEvent {
	t.Helper()
	rows, err := s.db.QueryContext(context.Background(),
		`SELECT COALESCE(project, ''), COALESCE(session_id, ''), payload FROM event WHERE kind = ? ORDER BY id`, EventItemChildrenClosed)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []closedEvent
	for rows.Next() {
		var p, sess, body string
		if err := rows.Scan(&p, &sess, &body); err != nil {
			t.Fatal(err)
		}
		var e closedEvent
		if err := json.Unmarshal([]byte(body), &e); err != nil {
			t.Fatalf("payload 해석 실패: %v\n%s", err, body)
		}
		e.Project, e.Session = p, sess
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func itemStateOf(t *testing.T, s *Store, project, id string) string {
	t.Helper()
	var st string
	if err := s.db.QueryRowContext(context.Background(), `SELECT state FROM item WHERE project = ? AND id = ?`, project, id).Scan(&st); err != nil {
		t.Fatal(err)
	}
	return st
}

// family 는 p 에 부모 P 와 자식들을 만든다(같은 프로젝트).
func family(t *testing.T, s *Store, kids ...string) {
	t.Helper()
	seed(t, s, "p")
	mustItem(t, s, "p", "P")
	for _, k := range kids {
		mustItem(t, s, "p", k)
		childOf(t, s, "p", k, "", "P")
	}
}

func closeAs(t *testing.T, s *Store, id string, state model.ItemState, by Closer) (*CloseTurn, error) {
	t.Helper()
	var turn *CloseTurn
	err := s.Tx(context.Background(), func(tx *Tx) error {
		var err error
		turn, err = tx.CloseItem(model.ItemRef{Project: "p", Item: id}, state, "끝", by)
		return err
	})
	return turn, err
}

// 첫 자식 done 은 전이가 아니고, 마지막 자식을 dropped 로 닫으면 전이 하나(total 2 · via · 행위자 · 세션 · 부모 프로젝트).
// 부모는 그대로 열려 있다(자동 닫기 0).
func TestCloseTurnFiresOnceOnTheLastChild(t *testing.T) {
	onLedger(t, func(t *testing.T, s *Store) {
		family(t, s, "C1", "C2")
		sess := mustSession(t, s, "p", "cc-1")
		if turn, err := closeAs(t, s, "C1", model.ItemDone, Closer{Via: CloseViaFinish, SessionID: sess.ID}); err != nil || turn != nil {
			t.Fatalf("첫 자식: 전이 %+v 오류 %v - 열린 형제가 있어 전이가 아니다", turn, err)
		}
		if n := len(childrenClosedEvents(t, s)); n != 0 {
			t.Fatalf("열린 형제가 남았는데 이벤트 %d", n)
		}
		by := Closer{Via: CloseViaWeb, Actor: auth.Principal{Kind: auth.KindWeb, AccountID: "acc-1"}}
		turn, err := closeAs(t, s, "C2", model.ItemDropped, by)
		if err != nil {
			t.Fatal(err)
		}
		want := CloseTurn{Parent: model.ItemRef{Project: "p", Item: "P"}, Last: model.ItemRef{Project: "p", Item: "C2"}, Total: 2}
		if turn == nil || *turn != want {
			t.Fatalf("전이 = %+v, 원하는 것 %+v", turn, want)
		}
		evs := childrenClosedEvents(t, s)
		if len(evs) != 1 {
			t.Fatalf("이벤트 %d, 원하는 것 1", len(evs))
		}
		e := evs[0]
		if e.Parent != want.Parent || e.Last != want.Last || e.Total != 2 || e.Via != CloseViaWeb || e.ActorAccount != "acc-1" ||
			e.Actor != "account:acc-1" || e.Tx != TxCommitted || e.Project != "p" || e.Session != "" {
			t.Fatalf("이벤트 = %+v", e)
		}
		if st := itemStateOf(t, s, "p", "P"); st != "open" {
			t.Fatalf("부모가 %s 다 - 자동으로 닫지 않는다", st)
		}
	})
}

// 이미 닫힌 부모는 차례가 없다. 부모 없는 항목 · 원장에 없는 부모도 전이가 아니다.
func TestCloseTurnSkipsClosedOrMissingParent(t *testing.T) {
	onLedger(t, func(t *testing.T, s *Store) {
		family(t, s, "C1")
		pgExec(t, s, `UPDATE item SET state = 'done' WHERE project = 'p' AND id = 'P'`)
		mustItem(t, s, "p", "orphan")
		childOf(t, s, "p", "orphan", "", "gone")
		mustItem(t, s, "p", "solo")
		for _, id := range []string{"C1", "orphan", "solo"} {
			if turn, err := closeAs(t, s, id, model.ItemDone, Closer{Via: CloseViaDirect}); err != nil || turn != nil {
				t.Fatalf("%s: 전이 %+v 오류 %v", id, turn, err)
			}
		}
		if n := len(childrenClosedEvents(t, s)); n != 0 {
			t.Fatalf("이벤트 %d, 원하는 것 0", n)
		}
	})
}

// 다 닫힌 뒤 새 자식이 붙고 다시 다 닫히면 새 전이다(이벤트 2). 다른 프로젝트의 자식도 셈에 든다.
func TestCloseTurnFiresAgainAfterANewChild(t *testing.T) {
	onLedger(t, func(t *testing.T, s *Store) {
		family(t, s, "C1")
		seed(t, s, "q")
		if _, err := closeAs(t, s, "C1", model.ItemDone, Closer{Via: CloseViaDirect}); err != nil {
			t.Fatal(err)
		}
		mustItem(t, s, "q", "C2")
		childOf(t, s, "q", "C2", "p", "P")
		if err := s.Tx(context.Background(), func(tx *Tx) error {
			turn, err := tx.CloseItem(model.ItemRef{Project: "q", Item: "C2"}, model.ItemDone, "", Closer{Via: CloseViaDirect})
			if err == nil && (turn == nil || turn.Total != 2) {
				t.Errorf("두 번째 전이 = %+v (원하는 것 total 2)", turn)
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
		evs := childrenClosedEvents(t, s)
		if len(evs) != 2 || evs[1].Last != (model.ItemRef{Project: "q", Item: "C2"}) || evs[1].Project != "p" {
			t.Fatalf("이벤트 = %+v", evs)
		}
	})
}

// 같은 마지막 자식을 다시 닫으면(다른 키의 finish · 웹 폐기 뒤 finish) ItemClosedError 이고 첫 종료 사유 · 이벤트가 그대로다.
func TestCloseTurnDoesNotRefireOnReclose(t *testing.T) {
	onLedger(t, func(t *testing.T, s *Store) {
		family(t, s, "C1")
		if _, err := closeAs(t, s, "C1", model.ItemDropped, Closer{Via: CloseViaWeb}); err != nil {
			t.Fatal(err)
		}
		_, err := closeAs(t, s, "C1", model.ItemDone, Closer{Via: CloseViaFinish})
		var closed *ItemClosedError
		if !errors.As(err, &closed) {
			t.Fatalf("다시 닫기 = %v, 원하는 것 ItemClosedError", err)
		}
		var reason string
		if err := s.db.QueryRowContext(context.Background(), `SELECT state || ':' || close_reason FROM item WHERE project = 'p' AND id = 'C1'`).
			Scan(&reason); err != nil || reason != "dropped:끝" {
			t.Fatalf("첫 종료가 바뀌었다: %q %v", reason, err)
		}
		if evs := childrenClosedEvents(t, s); len(evs) != 1 || evs[0].Via != CloseViaWeb {
			t.Fatalf("이벤트 = %+v, 원하는 것 첫 닫기의 1", evs)
		}
	})
}

// 떼기로 열린 자식이 빠져 「다 닫힘」이 되는 것은 전이가 아니다.
func TestCloseTurnNotOnDetach(t *testing.T) {
	onLedger(t, func(t *testing.T, s *Store) {
		family(t, s, "C1", "C2")
		if _, err := closeAs(t, s, "C1", model.ItemDone, Closer{Via: CloseViaDirect}); err != nil {
			t.Fatal(err)
		}
		pgExec(t, s, `UPDATE item SET parent_id = NULL WHERE project = 'p' AND id = 'C2'`)
		if _, err := closeAs(t, s, "C2", model.ItemDone, Closer{Via: CloseViaDirect}); err != nil {
			t.Fatal(err)
		}
		if n := len(childrenClosedEvents(t, s)); n != 0 {
			t.Fatalf("이벤트 %d - 뗀 자식을 닫은 것은 부모의 전이가 아니다", n)
		}
	})
}

// 닫은 트랜잭션이 뒤에서 되감기면 이벤트도 함께 사라진다(같은 트랜잭션의 INSERT - 예약 이벤트가 아니다).
func TestCloseTurnRollsBackWithTheClose(t *testing.T) {
	onLedger(t, func(t *testing.T, s *Store) {
		family(t, s, "C1")
		boom := errors.New("뒤에서 실패")
		err := s.Tx(context.Background(), func(tx *Tx) error {
			if _, err := tx.CloseItem(model.ItemRef{Project: "p", Item: "C1"}, model.ItemDone, "", Closer{Via: CloseViaFinish}); err != nil {
				return err
			}
			return boom
		})
		if !errors.Is(err, boom) {
			t.Fatal(err)
		}
		if n, st := len(childrenClosedEvents(t, s)), itemStateOf(t, s, "p", "C1"); n != 0 || st != "open" {
			t.Fatalf("되감긴 닫기: 이벤트 %d 상태 %s, 원하는 것 0 · open", n, st)
		}
	})
}

// 전이 셈을 못 읽으면(끼운 진짜 질의 실패) 닫힘까지 되감긴다 - 닫힘만 커밋되면 그 전이는 다시 오지 않는다. 고친 뒤 다시 닫으면 선다.
func TestCloseTurnTallyFailureRollsBackTheClose(t *testing.T) {
	onLedger(t, func(t *testing.T, s *Store) {
		family(t, s, "C1")
		s.closeFault = func(stage string) bool { return stage == closeFaultTally }
		_, err := closeAs(t, s, "C1", model.ItemDone, Closer{Via: CloseViaFinish})
		s.closeFault = nil
		if err == nil {
			t.Fatal("셈 실패가 삼켜졌다")
		}
		if n, st := len(childrenClosedEvents(t, s)), itemStateOf(t, s, "p", "C1"); n != 0 || st != "open" {
			t.Fatalf("셈 실패 뒤: 이벤트 %d 상태 %s, 원하는 것 0 · open", n, st)
		}
		if turn, err := closeAs(t, s, "C1", model.ItemDone, Closer{Via: CloseViaFinish}); err != nil || turn == nil {
			t.Fatalf("다시 닫기: %+v %v", turn, err)
		}
	})
}

// 꼬리 읽기(ParentTurnOf)의 범위 · 쥔 세션 갈래. 저장점에 가둔 질의 실패를 부른 쪽이 흡수하면(이 시험은 받기만 한다) 닫힘 · 이벤트가
// 커밋된다 - 마무리는 드라이버 오류를 흡수하지 않으므로(service 의 parentTurnTail) 그 경우는 마무리 전체가 되감긴다.
func TestParentTurnOfReadsScopeAndHolder(t *testing.T) {
	onLedger(t, func(t *testing.T, s *Store) {
		ctx := context.Background()
		family(t, s, "C1", "C2", "C3")
		me := mustSession(t, s, "p", "cc-me")
		other := mustSession(t, s, "p", "cc-other")
		in := func(context.Context, ScopeReader, string) (bool, error) { return true, nil }
		out := func(context.Context, ScopeReader, string) (bool, error) { return false, nil }
		turn := CloseTurn{Parent: model.ItemRef{Project: "p", Item: "P"}, Last: model.ItemRef{Project: "p", Item: "C1"}, Total: 3}
		view := func(scope FamilyScope, sess string) model.ParentTurn {
			t.Helper()
			var pt model.ParentTurn
			if err := s.Tx(ctx, func(tx *Tx) (err error) { pt, err = tx.ParentTurnOf(turn, scope, ClaimWriter{Session: sess}); return }); err != nil {
				t.Fatal(err)
			}
			return pt
		}
		if pt := view(in, me.ID); pt.Holder != model.ParentHolderNone || pt.OutOfScope || pt.Total != 3 || pt.Parent != turn.Parent {
			t.Fatalf("아무도 안 쥠: %+v", pt)
		}
		if pt := view(out, me.ID); !pt.OutOfScope || pt.Holder != "" || pt.HolderSession != "" {
			t.Fatalf("범위 밖에 쥔 쪽이 실렸다: %+v", pt)
		}
		if _, err := s.ClaimItem(ctx, "p", "P", other.ID, time.Time{}); err != nil {
			t.Fatal(err)
		}
		if pt := view(in, me.ID); pt.Holder != model.ParentHolderOther || pt.HolderSession != other.ID || pt.HolderEnded {
			t.Fatalf("다른 세션: %+v", pt)
		}
		// 쥔 세션이 닫힌 카드면(옛 원장의 흔적 - 제품 길은 선점 든 카드 닫기를 거절한다) 쥔 쪽은 그대로 other 이고 표지만 선다.
		pgExec(t, s, `UPDATE session SET state = 'done' WHERE id = ?`, other.ID)
		if pt := view(in, me.ID); pt.Holder != model.ParentHolderOther || pt.HolderSession != other.ID || !pt.HolderEnded {
			t.Fatalf("닫힌 카드가 쥠: %+v", pt)
		}
		if pt := view(out, me.ID); pt.HolderEnded || pt.HolderSession != "" {
			t.Fatalf("범위 밖에 쥔 세션 · 표지가 실렸다: %+v", pt)
		}
		pgExec(t, s, `UPDATE session SET state = 'active' WHERE id = ?`, other.ID)
		if pt := view(out, me.ID); pt.HolderSession != "" {
			t.Fatalf("범위 밖에 쥔 세션이 실렸다: %+v", pt)
		}
		if pt := view(in, other.ID); pt.Holder != model.ParentHolderSelf {
			t.Fatalf("자기: %+v", pt)
		}

		// 저장점 안 실패(끼운 진짜 질의 실패)는 바깥 트랜잭션의 닫힘 · 이벤트를 안 죽인다.
		s.closeFault = func(stage string) bool { return stage == closeFaultView }
		defer func() { s.closeFault = nil }()
		var verr error
		if err := s.Tx(ctx, func(tx *Tx) error {
			tn, err := tx.CloseItem(model.ItemRef{Project: "p", Item: "C1"}, model.ItemDone, "", Closer{Via: CloseViaFinish})
			if err != nil || tn != nil {
				t.Errorf("C1: %+v %v", tn, err)
			}
			for _, id := range []string{"C2", "C3"} {
				if tn, err = tx.CloseItem(model.ItemRef{Project: "p", Item: id}, model.ItemDone, "", Closer{Via: CloseViaFinish}); err != nil {
					return err
				}
			}
			if tn == nil {
				t.Error("마지막 자식에 전이가 없다")
				return nil
			}
			verr = tx.Savepoint(func(sp *Tx) error { _, err := sp.ParentTurnOf(*tn, in, ClaimWriter{Session: me.ID}); return err })
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if verr == nil {
			t.Fatal("끼운 꼬리 실패가 안 났다")
		}
		if n, st := len(childrenClosedEvents(t, s)), itemStateOf(t, s, "p", "C3"); n != 1 || st != "done" {
			t.Fatalf("꼬리 실패 뒤: 이벤트 %d 상태 %s, 원하는 것 1 · done", n, st)
		}
	})
}

// 두 마지막 자식을 두 트랜잭션이 함께 닫아도 전이는 하나다(전역 쓰기 잠금으로 줄 서 뒤의 것만 열린 0 을 본다). 첫 트랜잭션이
// C1 을 닫고 잠금을 쥔 채 서 있는 동안 둘째(C2 닫기)를 별도 고루틴으로 띄우고, 둘째가 그 잠금을 **기다리기 시작한 것**(pg_locks 의
// 권고 잠금 대기자)을 본 뒤에야 첫째를 놓는다 - 둘째의 BEGIN 이 첫째의 커밋 뒤로 밀린 순차 실행으로 접히지 않게.
func TestCloseTurnConcurrentLastChildrenFireOnce(t *testing.T) {
	onLedger(t, func(t *testing.T, s *Store) {
		family(t, s, "C1", "C2")
		entered, release := make(chan struct{}), make(chan struct{})
		var once sync.Once
		rel := func() { once.Do(func() { close(release) }) }
		defer rel() // 아래 단정이 실패해도 쥔 트랜잭션을 놓는다(놓지 않으면 정리가 그 연결을 영영 기다린다)
		var wg sync.WaitGroup
		errs := make([]error, 2)
		firstDone := make(chan struct{}) // 첫 고루틴이 끝났다(잠금을 쥐기 전에 실패했으면 entered 없이 여기로 온다)
		wg.Add(2)
		go func() {
			defer wg.Done()
			defer close(firstDone)
			errs[0] = s.Tx(context.Background(), func(tx *Tx) error {
				if _, err := tx.CloseItem(model.ItemRef{Project: "p", Item: "C1"}, model.ItemDone, "", Closer{Via: CloseViaFinish}); err != nil {
					return err
				}
				close(entered)
				<-release // 쓰기 잠금을 쥔 채 - 다른 트랜잭션이 C2 를 닫으러 들어온다
				return nil
			})
		}()
		// 첫 닫기 자체가 회귀하면 entered 는 영영 안 닫힌다 - 무기한 기다리지 않고 원인(첫 트랜잭션의 오류 · 시간 초과)을 보고한다.
		select {
		case <-entered:
		case <-firstDone:
			t.Fatalf("첫 트랜잭션이 C1 을 닫고 잠금을 쥐기 전에 끝났다: %v", errs[0])
		case <-time.After(30 * time.Second):
			t.Fatal("첫 트랜잭션이 30초 안에 C1 을 닫지 못했다(잠금 · 질의 대기)")
		}
		if n := lockWaiters(t, s); n != 0 {
			t.Fatalf("둘째를 띄우기 전에 잠금 대기자 %d", n)
		}
		go func() {
			defer wg.Done()
			_, errs[1] = closeAs(t, s, "C2", model.ItemDone, Closer{Via: CloseViaFinish})
		}()
		waitUntil(t, "C2 닫기가 쓰기 잠금을 기다리기 시작한다(직렬화 안 됨이면 대기자가 0 으로 남는다)", func() bool { return lockWaiters(t, s) == 1 })
		rel()
		wg.Wait()
		if errs[0] != nil || errs[1] != nil {
			t.Fatal(errs)
		}
		if evs := childrenClosedEvents(t, s); len(evs) != 1 || evs[0].Total != 2 || evs[0].Last != (model.ItemRef{Project: "p", Item: "C2"}) {
			t.Fatalf("이벤트 = %+v, 원하는 것 하나(total 2 · 마지막 C2 - 잠금을 기다린 쪽이 열린 0 을 본다)", evs)
		}
	})
}

// 보드의 자식 셈(OpenSnapshot.Families): 열린 카드 중 자식이 있는 것만, 다른 프로젝트의 자식 · 닫힌 자식까지 센다.
func TestOpenSnapshotFamilies(t *testing.T) {
	onLedger(t, func(t *testing.T, s *Store) {
		family(t, s, "C1", "C2")
		seed(t, s, "q")
		mustItem(t, s, "q", "C3")
		childOf(t, s, "q", "C3", "p", "P")
		mustItem(t, s, "q", "P") // 다른 프로젝트의 같은 이름 - 셈에 안 섞인다
		mustItem(t, s, "q", "Cq")
		childOf(t, s, "q", "Cq", "", "P")
		for _, id := range []string{"C1", "C2"} {
			if _, err := closeAs(t, s, id, model.ItemDone, Closer{Via: CloseViaDirect}); err != nil {
				t.Fatal(err)
			}
		}
		snap, err := s.OpenSnapshot(context.Background(), "p", time.Time{})
		if err != nil {
			t.Fatal(err)
		}
		if got := snap.Families; len(got) != 1 || got["P"] != (model.ChildCount{Open: 1, Total: 3}) || snap.FamiliesErr != nil {
			t.Fatalf("셈 = %+v (%v), 원하는 것 P: 열린 1 / 전체 3", got, snap.FamiliesErr)
		}

		// 셈의 진짜 질의 실패(보조 축 저장점 안)는 그 칸만 비우고 오류로 남긴다 - 목록 · 표지와 뒤의 갈래 축은 그대로 읽힌다.
		s.asideFault = func(axis string) bool { return axis == AxisFamily }
		bad, err := s.OpenSnapshot(context.Background(), "p", time.Time{})
		s.asideFault = nil
		if err != nil {
			t.Fatalf("자식 셈 실패가 스냅숏 전체를 죽였다: %v", err)
		}
		if bad.Families != nil || bad.FamiliesErr == nil || len(bad.Items) != len(snap.Items) || bad.Branch.Err != nil {
			t.Fatalf("셈 실패 뒤 = 셈 %+v 오류 %v 항목 %d(원래 %d) 갈래 %v - 셈만 비고 나머지는 그대로여야 한다", bad.Families, bad.FamiliesErr,
				len(bad.Items), len(snap.Items), bad.Branch.Err)
		}
	})
}
