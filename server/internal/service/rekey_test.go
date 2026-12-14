package service

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/store"
)

// rekey 는 아무것도 안 든 카드만 옮긴다(설계 「/clear 는 새 카드」). 지금 훅은 부르지 않고 옛 linux 훅만 부르는 길이라, 그 판이 선점 ·
// 레인 · 줄 행을 든 카드를 새 대화로 옮기지 못하게 카드 인가 · 보유물 셈 · UPDATE 를 쓰기 잠금 하나에서 잰다.

type rekeyFixture struct {
	s  *Service
	st *store.Store
}

// newRekeyFixture: 프로젝트 p · q, 같은 계정(owner)의 기계 m(토큰 th-o) · m2(토큰 th-o2).
func newRekeyFixture(t *testing.T) rekeyFixture {
	t.Helper()
	s, st := newSvc(t)
	c := context.Background()
	for _, p := range []string{"p", "q"} {
		if err := st.UpsertProject(c, model.Project{ID: p, Path: "/nope/" + p, DefaultBranch: "main"}); err != nil {
			t.Fatal(err)
		}
	}
	for _, m := range []string{"m", "m2"} {
		if err := st.UpsertMachine(c, model.Machine{ID: m, Hostname: m}); err != nil {
			t.Fatal(err)
		}
	}
	rawExec(t, st,
		`INSERT INTO account(id, login, display_name, role, created_at) VALUES ('owner', 'owner', 'owner', 'admin', '2026-01-01T00:00:00.000000Z')`,
		`UPDATE machine SET account_id = 'owner', token_hash = 'th-o' WHERE id = 'm'`,
		`UPDATE machine SET account_id = 'owner', token_hash = 'th-o2' WHERE id = 'm2'`)
	for _, it := range []model.Item{{Project: "p", ID: "pi"}, {Project: "q", ID: "qi"}} {
		it.Title, it.Body, it.CreatedAt = "t", "b", time.Now()
		if err := st.AddItem(c, it); err != nil {
			t.Fatal(err)
		}
	}
	return rekeyFixture{s: s, st: st}
}

// card 는 기계 m 에 프로젝트 p 의 카드(cc)를 연다.
func (f rekeyFixture) card(t *testing.T, cc string) string {
	t.Helper()
	sess, _, err := f.st.OpenSessionAs(context.Background(), "p", "m", "/w/"+cc, cc, "", model.HarnessClaude, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	return sess.ID
}

// unchanged 는 거절 뒤 원장 변화 0 을 잰다: 카드의 cc 그대로 · rekey 사건 0 · 새 cc 의 대화 기록(신호 · 띄움) 0.
func (f rekeyFixture) unchanged(t *testing.T, card, cc string) {
	t.Helper()
	got, err := f.st.GetSession(context.Background(), card)
	if err != nil {
		t.Fatal(err)
	}
	if got.CCSessionID != cc {
		t.Fatalf("거절인데 카드의 cc 가 %q 로 옮겨졌다(want %q)", got.CCSessionID, cc)
	}
	if n := countRows(t, f.st, `SELECT count(*) FROM event WHERE kind = 'session.rekey' AND session_id = $1`, card); n != 0 {
		t.Fatalf("거절인데 session.rekey 사건 %d건", n)
	}
}

// 보유물 셈은 줄마다 따로 잰다(한 겹씩): 이 카드 프로젝트의 선점 · **다른 프로젝트**의 선점 · 레인 · 줄 행 - 하나라도 있으면 409 이고 원장
// 변화 0 이다. 빈 카드만 옮겨진다. 빈 카드를 옮겨도 새 cc 는 옛 cc 의 대화 기록(신호 · 띄움)을 물려받지 않는다.
func TestRekeyRefusesACardHoldingAnything(t *testing.T) {
	cases := []struct {
		name string
		hold func(t *testing.T, f rekeyFixture, card string)
	}{
		{"선점", func(t *testing.T, f rekeyFixture, card string) {
			if _, err := f.st.ClaimItem(ctx(), "p", "pi", card, time.Time{}); err != nil {
				t.Fatal(err)
			}
		}},
		{"다른 프로젝트의 선점", func(t *testing.T, f rekeyFixture, card string) {
			if _, err := f.st.ClaimItem(ctx(), "q", "qi", card, time.Time{}); err != nil {
				t.Fatal(err)
			}
		}},
		{"레인", func(t *testing.T, f rekeyFixture, card string) {
			if _, err := f.st.AcquireResource(ctx(), "q", "lane", store.Holder{SessionID: card}, time.Now()); err != nil {
				t.Fatal(err)
			}
		}},
		{"줄 행", func(t *testing.T, f rekeyFixture, card string) {
			if err := f.st.Tx(ctx(), func(tx *store.Tx) error {
				_, err := tx.EnqueueLanding("q", card, []string{"lane"}, time.Now())
				return err
			}); err != nil {
				t.Fatal(err)
			}
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newRekeyFixture(t)
			card := f.card(t, "cc-old")
			c.hold(t, f, card)
			_, err := f.s.Rekey(ownerDevice(), card, "cc-new")
			var holds *store.CardHoldsWorkError
			if !errors.As(err, &holds) {
				t.Fatalf("무언가 든 카드의 rekey = %v, want CardHoldsWorkError(409)", err)
			}
			f.unchanged(t, card, "cc-old")
		})
	}

	t.Run("빈 카드", func(t *testing.T) {
		f := newRekeyFixture(t)
		card := f.card(t, "cc-old")
		// 옛 cc 에 대화 기록(신호)을 남긴다 - rekey 가 그것을 새 cc 로 옮기면(승계) 빨갛다.
		if err := f.s.Beat(ownerDevice(), card, model.SignalPrompt, nil); err != nil {
			t.Fatal(err)
		}
		seenBefore := countRows(t, f.st, `SELECT count(*) FROM conversation_seen WHERE cc_session_id = 'cc-old'`)
		out, err := f.s.Rekey(ownerDevice(), card, "cc-new")
		if err != nil || out.CCSessionID != "cc-new" {
			t.Fatalf("빈 카드의 rekey = %+v %v, want cc-new", out, err)
		}
		for _, tbl := range []string{"conversation_seen", "conversation_launch"} {
			if n := countRows(t, f.st, `SELECT count(*) FROM `+tbl+` WHERE cc_session_id = 'cc-new'`); n != 0 {
				t.Errorf("rekey 가 새 cc 의 %s 행 %d개를 만들었다 - 옛 대화의 기록을 승계시킨다", tbl, n)
			}
		}
		if n := countRows(t, f.st, `SELECT count(*) FROM conversation_seen WHERE cc_session_id = 'cc-old'`); n != seenBefore {
			t.Errorf("rekey 가 옛 cc 의 대화 기록을 바꿨다(%d → %d)", seenBefore, n)
		}
	})
}

// ★ 셈은 쓰기 잠금 안이다: 잠금 밖 인가 뒤 · 쓰기 잠금 앞 틈(rekeyGap)에 다른 요청이 그 카드로 선점을 커밋하면 rekey 는 그것을 보고
// 거절한다. 잠금 밖에서 센 값으로 옮기면 그 사이 생긴 선점이 새 대화로 넘어간다.
func TestRekeyCountsHoldsUnderTheWriteLock(t *testing.T) {
	f := newRekeyFixture(t)
	card := f.card(t, "cc-old")
	f.s.rekeyGap = func() {
		if _, err := f.st.ClaimItem(ctx(), "p", "pi", card, time.Time{}); err != nil {
			t.Errorf("끼운 선점 실패: %v", err)
		}
	}
	_, err := f.s.Rekey(ownerDevice(), card, "cc-new")
	var holds *store.CardHoldsWorkError
	if !errors.As(err, &holds) {
		t.Fatalf("틈에 선점이 끼었는데 rekey = %v, want CardHoldsWorkError", err)
	}
	f.unchanged(t, card, "cc-old")
	if held, _ := f.st.ClaimedItems(ctx(), card); len(held) != 1 {
		t.Fatalf("끼운 선점이 %v - 옛 카드에 그대로여야 한다", held)
	}
}

// ★ 인가도 잠금 안에서 다시 잰다: 잠금 밖 인가를 지난 뒤 그 틈에 기기 토큰이 갈리면(철회) rekey 는 401(auth.ErrActorGone)이고 원장 변화 0 이다.
// 다른 기기 토큰의 rekey 는 같은 계정이라도 거절이다(카드 인가 - 그 카드를 연 기기만).
func TestRekeyAuthorizesUnderTheWriteLock(t *testing.T) {
	t.Run("틈에 철회된 토큰", func(t *testing.T) {
		f := newRekeyFixture(t)
		card := f.card(t, "cc-old")
		f.s.rekeyGap = func() { rawExec(t, f.st, `UPDATE machine SET token_hash = 'th-rotated' WHERE id = 'm'`) }
		if _, err := f.s.Rekey(ownerDevice(), card, "cc-new"); !errors.Is(err, auth.ErrActorGone) {
			t.Fatalf("철회된 토큰의 rekey = %v, want ErrActorGone(401)", err)
		}
		f.unchanged(t, card, "cc-old")
	})
	t.Run("다른 기기", func(t *testing.T) {
		f := newRekeyFixture(t)
		card := f.card(t, "cc-old")
		var forbidden *SessionForbiddenError
		if _, err := f.s.Rekey(farDevice(), card, "cc-new"); !errors.As(err, &forbidden) {
			t.Fatalf("다른 기기의 rekey = %v, want SessionForbiddenError(403)", err)
		}
		f.unchanged(t, card, "cc-old")
	})
}
