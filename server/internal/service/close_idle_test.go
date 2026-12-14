package service

import (
	"errors"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/store"
)

// 비었을 때만 닫기(CloseIdle - /clear 의 SessionEnd 훅): 선점 · 레인 · 줄 행(모든 프로젝트) 가운데 하나라도 든 카드는 닫지 않는다(원장 변화 0).
// 사람의 닫기(SetState done)는 선점만 본다 - 그 뜻은 그대로다.
func TestCloseIdleRefusesACardHoldingAnything(t *testing.T) {
	holds := []struct {
		name string
		hold func(t *testing.T, f rekeyFixture, card string)
		want error
	}{
		{"선점", func(t *testing.T, f rekeyFixture, card string) {
			if _, err := f.st.ClaimItem(ctx(), "p", "pi", card, time.Time{}); err != nil {
				t.Fatal(err)
			}
		}, &store.SessionHoldsClaimsError{}},
		{"다른 프로젝트의 레인", func(t *testing.T, f rekeyFixture, card string) {
			if _, err := f.st.AcquireResource(ctx(), "q", "lane", store.Holder{SessionID: card}, time.Now()); err != nil {
				t.Fatal(err)
			}
		}, &store.SessionHoldsWorkError{}},
		{"줄 행", func(t *testing.T, f rekeyFixture, card string) {
			if err := f.st.Tx(ctx(), func(tx *store.Tx) error {
				_, err := tx.EnqueueLanding("q", card, []string{"lane"}, time.Now())
				return err
			}); err != nil {
				t.Fatal(err)
			}
		}, &store.SessionHoldsWorkError{}},
	}
	for _, c := range holds {
		t.Run(c.name, func(t *testing.T) {
			f := newRekeyFixture(t)
			card := f.card(t, "cc-old")
			c.hold(t, f, card)
			changed, err := f.s.CloseIdle(ownerDevice(), card, "", "/clear")
			if !errorsAsSame(err, c.want) || changed {
				t.Fatalf("무언가 든 카드의 비었을 때만 닫기 = %v, want %T", err, c.want)
			}
			f.stillOpen(t, card)
		})
	}
	t.Run("빈 카드", func(t *testing.T) {
		f := newRekeyFixture(t)
		card := f.card(t, "cc-old")
		if changed, err := f.s.CloseIdle(ownerDevice(), card, "", "/clear"); err != nil || !changed {
			t.Fatalf("빈 카드의 비었을 때만 닫기 = %v (닫음 %v)", err, changed)
		}
		if got, _ := f.st.GetSession(ctx(), card); got.State != model.SessionDone {
			t.Fatalf("빈 카드가 %q 다 - 닫혀야 한다", got.State)
		}
	})
	t.Run("이미 닫힌 카드는 쓰기 0", func(t *testing.T) {
		// 참 멱등: 같은 /clear 의 SessionEnd 가 다시 와도 상태 사건이 겹쳐 쌓이지 않고, 둘째는 「안 바꿨다」를 돌려준다(API 가 SSE 를 다시
		// 안 낸다).
		f := newRekeyFixture(t)
		card := f.card(t, "cc-old")
		for i, want := range []bool{true, false} {
			if changed, err := f.s.CloseIdle(ownerDevice(), card, "", "/clear"); err != nil || changed != want {
				t.Fatalf("%d번째 비었을 때만 닫기 = %v (닫음 %v, 기대 %v)", i+1, err, changed, want)
			}
		}
		if n := countRows(t, f.st, `SELECT count(*) FROM event WHERE kind = 'session.state' AND session_id = $1`, card); n != 1 {
			t.Fatalf("두 번 닫은 카드의 session.state 사건이 %d건 - 1건이어야 한다", n)
		}
	})
	t.Run("사람의 닫기는 레인을 안 본다", func(t *testing.T) {
		f := newRekeyFixture(t)
		card := f.card(t, "cc-old")
		holds[1].hold(t, f, card)
		if err := f.s.SetState(ownerDevice(), card, model.SessionDone, "/clear"); err != nil {
			t.Fatalf("레인만 든 카드의 사람 닫기 = %v - fd close 의 뜻은 그대로여야 한다", err)
		}
	})
}

// ★ 셈은 쓰기 잠금 안이다(걸쇠): 인가 뒤 · 쓰기 잠금 앞 틈(stateGap)에 그 카드가 줄을 서면 비었을 때만 닫기는 그것을 보고 거절한다. 잠금
// 밖에서 센 값으로 닫으면 그 사이 선 줄 행이 닫힌 카드에 남는다.
func TestCloseIdleCountsHoldsUnderTheWriteLock(t *testing.T) {
	f := newRekeyFixture(t)
	card := f.card(t, "cc-old")
	f.s.stateGap = func() {
		if err := f.st.Tx(ctx(), func(tx *store.Tx) error {
			_, err := tx.EnqueueLanding("p", card, []string{"lane"}, time.Now())
			return err
		}); err != nil {
			t.Errorf("끼운 줄 서기 실패: %v", err)
		}
	}
	var work *store.SessionHoldsWorkError
	if _, err := f.s.CloseIdle(ownerDevice(), card, "", "/clear"); !errors.As(err, &work) {
		t.Fatalf("틈에 줄 행이 끼었는데 비었을 때만 닫기 = %v, want SessionHoldsWorkError", err)
	}
	f.stillOpen(t, card)
}

// stillOpen 은 거절 뒤 원장 변화 0 을 잰다: 카드가 닫히지 않았고 상태 사건이 없다. 무언가 든 카드를 열어 두는 것은 설계상 정상이라 실패
// 사건(session.state.fail)도 남기지 않는다 - 레인을 든 채 /clear 할 때마다 원장에 실패가 쌓이면 안 된다.
func (f rekeyFixture) stillOpen(t *testing.T, card string) {
	t.Helper()
	got, err := f.st.GetSession(ctx(), card)
	if err != nil {
		t.Fatal(err)
	}
	if got.State == model.SessionDone {
		t.Fatal("거절인데 카드가 닫혔다")
	}
	if n := countRows(t, f.st, `SELECT count(*) FROM event WHERE kind = 'session.state' AND session_id = $1`, card); n != 0 {
		t.Fatalf("거절인데 session.state 사건 %d건", n)
	}
	if n := countRows(t, f.st, `SELECT count(*) FROM event WHERE kind = 'session.state.fail' AND session_id = $1`, card); n != 0 {
		t.Fatalf("예상된 거절인데 session.state.fail 사건 %d건", n)
	}
}

// errorsAsSame 은 err 이 want 와 같은 꼴의 오류인가다(둘 중 하나의 포인터 꼴).
func errorsAsSame(err, want error) bool {
	switch want.(type) {
	case *store.SessionHoldsClaimsError:
		var e *store.SessionHoldsClaimsError
		return errors.As(err, &e)
	case *store.SessionHoldsWorkError:
		var e *store.SessionHoldsWorkError
		return errors.As(err, &e)
	}
	return false
}

// ★ 비었을 때만 닫기도 인가를 잠금 안에서 다시 잰다(RekeyChecked 와 같은 꼴): 잠금 밖 인가 뒤 그 틈에 기기 토큰이 갈리면 401 이고 카드는
// 열린 채다. 종료 훅이 본 대화(cc)가 카드 행의 지금 대화가 아니면(그 사이 rekey) 409 session_conversation_moved 이고 쓰기 0 이다(실패
// 사건도 없다 - 늦은 훅의 정상 갈래다). cc 를 안 댄 옛 훅은 지금처럼 대조 없이 닫는다.
func TestCloseIdleRechecksUnderTheWriteLock(t *testing.T) {
	t.Run("틈에 철회된 토큰", func(t *testing.T) {
		f := newRekeyFixture(t)
		card := f.card(t, "cc-old")
		f.s.stateGap = func() { rawExec(t, f.st, `UPDATE machine SET token_hash = 'th-rotated' WHERE id = 'm'`) }
		if _, err := f.s.CloseIdle(ownerDevice(), card, "cc-old", "/clear"); !errors.Is(err, auth.ErrActorGone) {
			t.Fatalf("철회된 토큰의 비었을 때만 닫기 = %v, want ErrActorGone(401)", err)
		}
		if got, _ := f.st.GetSession(ctx(), card); got.State == model.SessionDone {
			t.Fatal("철회된 토큰이 카드를 닫았다")
		}
		if n := countRows(t, f.st, `SELECT count(*) FROM event WHERE kind = 'session.state' AND session_id = $1`, card); n != 0 {
			t.Fatalf("거절인데 session.state 사건 %d건", n)
		}
	})
	t.Run("틈에 다른 기기의 카드가 됨", func(t *testing.T) {
		// 잠금 밖 인가 뒤 그 카드가 다른 기기(m2)의 것이 되면 잠금 안 카드 인가(sessionPermit)가 거절한다 - 지금 주체(m)는 그대로 유효하다.
		f := newRekeyFixture(t)
		card := f.card(t, "cc-old")
		f.s.stateGap = func() { rawExec(t, f.st, `UPDATE session SET machine_id = 'm2' WHERE id = '`+card+`'`) }
		var forbidden *SessionForbiddenError
		if _, err := f.s.CloseIdle(ownerDevice(), card, "cc-old", "/clear"); !errors.As(err, &forbidden) {
			t.Fatalf("다른 기기의 카드가 된 비었을 때만 닫기 = %v, want SessionForbiddenError(403)", err)
		}
		if got, _ := f.st.GetSession(ctx(), card); got.State == model.SessionDone {
			t.Fatal("다른 기기의 카드를 닫았다")
		}
	})
	t.Run("옮겨진 대화", func(t *testing.T) {
		f := newRekeyFixture(t)
		card := f.card(t, "cc-old")
		if _, err := f.s.Rekey(ownerDevice(), card, "cc-new"); err != nil {
			t.Fatal(err)
		}
		var moved *SessionConversationMovedError
		if changed, err := f.s.CloseIdle(ownerDevice(), card, "cc-old", "/clear"); !errors.As(err, &moved) || changed {
			t.Fatalf("옛 대화의 늦은 종료 훅 = %v (닫음 %v), want SessionConversationMovedError", err, changed)
		}
		f.stillOpen(t, card)
		if changed, err := f.s.CloseIdle(ownerDevice(), card, "cc-new", "/clear"); err != nil || !changed {
			t.Fatalf("지금 대화의 종료 훅 = %v (닫음 %v)", err, changed)
		}
	})
	t.Run("cc 없는 옛 훅", func(t *testing.T) {
		f := newRekeyFixture(t)
		card := f.card(t, "cc-old")
		if changed, err := f.s.CloseIdle(ownerDevice(), card, "", "/clear"); err != nil || !changed {
			t.Fatalf("cc 없는 닫기 = %v (닫음 %v)", err, changed)
		}
	})
}
