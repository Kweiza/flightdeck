package store

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/store/pg"
)

// 알림 원장(증분 029 · 030)을 잠근다: 받는 계정(쓸 때 정한다) · 처리 흔적(확인 · 처리됨) · 카드 옮기기 · 끼운 실패의 되감기 · 증분의
// 모양과 내림(번호를 낸 적이 있는 표는 비어도 안 내린다).

// notifyFixture 는 계정 둘(a · b)과 그 기기(m-a · m-b) · 세션(sa · sb, claude 하네스)이다. ctxA · ctxB 는 그 기기 토큰의 주체다.
type notifyFixture struct {
	sa, sb     model.Session
	pa, pb     auth.Principal
	ctxA, ctxB context.Context
}

func notifyAccounts(t *testing.T, s *Store, project string) notifyFixture {
	t.Helper()
	ctx := context.Background()
	seed(t, s, project)
	var f notifyFixture
	for _, who := range []string{"a", "b"} {
		addAccount(t, s, who, auth.RoleMember)
		addDevice(t, s, "m-"+who, who, true)
		sess, _, err := s.OpenSessionAs(ctx, project, "m-"+who, "/w/"+who, "cc-"+who, "", model.HarnessClaude, time.Time{})
		if err != nil {
			t.Fatal(err)
		}
		p := auth.Principal{Kind: auth.KindDevice, AccountID: who, MachineID: "m-" + who}
		if who == "a" {
			f.sa, f.pa, f.ctxA = sess, p, auth.WithPrincipal(ctx, p)
		} else {
			f.sb, f.pb, f.ctxB = sess, p, auth.WithPrincipal(ctx, p)
		}
	}
	return f
}

// plantNotification 은 알림 하나와 받는 계정마다 대상 행을 손으로 넣는다(흔적 시험의 재료 - 받는 계정 규칙과 떼어 잰다).
func plantNotification(t *testing.T, s *Store, project, item string, accounts ...string) int64 {
	t.Helper()
	var id int64
	if err := s.db.QueryRowContext(context.Background(), `INSERT INTO notification(project, item_id, kind, rule, ring_by, created_at)
		VALUES (?, ?, 'comment', 'claimer', 'outside', ?) RETURNING id`, project, item, fmtTime(time.Now().UTC())).Scan(&id); err != nil {
		t.Fatal(err)
	}
	for _, a := range accounts {
		pgExec(t, s, `INSERT INTO notification_target(notification_id, account_id, project, item_id) VALUES (?, ?, ?, ?)`, id, a, project, item)
	}
	return id
}

// targetStates 는 알림 id 의 대상마다 「open」 · 「acked <via>」 · 「handled <via>」 다(계정 순).
func targetStates(t *testing.T, s *Store, id int64) map[string]string {
	t.Helper()
	rows, err := s.db.QueryContext(context.Background(), `SELECT account_id, coalesce(ack_via, ''), coalesce(handled_via, ''),
		acked_at IS NULL, handled_at IS NULL FROM notification_target WHERE notification_id = ?`, id)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var acct, ack, handled string
		var noAck, noHandled bool
		if err := rows.Scan(&acct, &ack, &handled, &noAck, &noHandled); err != nil {
			t.Fatal(err)
		}
		switch {
		case noAck && noHandled:
			out[acct] = "open"
		case !noAck && noHandled:
			out[acct] = "acked " + ack
		case noAck && !noHandled:
			out[acct] = "handled " + handled
		default:
			out[acct] = "both " + ack + "/" + handled // 칸 짝 제약이 막아야 하는 꼴
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func statesEqual(got map[string]string, want map[string]string) bool {
	if len(got) != len(want) {
		return false
	}
	for k, v := range want {
		if got[k] != v {
			return false
		}
	}
	return true
}

// 처리 흔적 다섯(판단 · 개정 · 선점 · 닫기, 자기 선점 놓기는 서비스 시험)을 실제 store 쓰기로 남겨, 흔적을 쓴 세션의 계정 몫은 그 길로
// 확인되고 다른 계정 몫은 선점 · 닫기에서만 처리됨이 되는지, 주체에 안 묶인 흔적은 확인 0 이고 닫기만 열린 대상 전부를 처리됨으로
// 치는지, 거절된 닫기 · 이어 쥐기(쓰기 0)는 아무것도 안 바꾸는지 잰다.
func TestNotifyTraceMarksByTheWriteThatHappened(t *testing.T) {
	onLedger(t, func(t *testing.T, s *Store) {
		f := notifyAccounts(t, s, "p")
		shared := auth.WithPrincipal(context.Background(), auth.Principal{Kind: auth.KindShared, Role: auth.RoleAdmin})
		note := func(ctx context.Context, sess, item string) error {
			_, err := s.AddJudgment(ctx, model.Judgment{Project: "p", SessionID: sess, Kind: model.JudgmentDecision, Body: "본다",
				Links: []model.JudgmentLink{{TargetKind: "item", TargetID: item}}})
			return err
		}
		closeBy := func(ctx context.Context, item string, by Closer) error {
			return s.Tx(ctx, func(x *Tx) error {
				_, err := x.CloseItem(model.ItemRef{Project: "p", Item: item}, model.ItemDone, "끝", by)
				return err
			})
		}
		cases := []struct {
			name    string
			prepare func(item string)
			do      func(item string) error
			wantErr bool
			want    map[string]string
		}{
			{name: "판단", do: func(it string) error { return note(f.ctxA, f.sa.ID, it) },
				want: map[string]string{"a": "acked judgment", "b": "open"}},
			{name: "개정", do: func(it string) error {
				return s.Tx(f.ctxA, func(x *Tx) error {
					_, err := x.AmendItem("p", it, AmendPatch{Title: strp("고친 제목"), Reason: "고침"}, f.sa.ID)
					return err
				})
			}, want: map[string]string{"a": "acked revision", "b": "open"}},
			{name: "선점", do: func(it string) error {
				_, err := s.ClaimItem(f.ctxA, "p", it, f.sa.ID, time.Time{})
				return err
			}, want: map[string]string{"a": "acked claim", "b": "handled claim"}},
			{name: "닫기", do: func(it string) error {
				return closeBy(f.ctxA, it, Closer{Via: CloseViaFinish, Actor: f.pa, SessionID: f.sa.ID})
			}, want: map[string]string{"a": "acked close", "b": "handled close"}},
			// 남의 주체가 세션 a 의 id 를 실었다 - 세션 id 로 남의 몫을 확인하지 못한다. 닫기는 처리됨 칠 대상을 가를 계정이 없어 전부다.
			{name: "남의 주체 판단", do: func(it string) error { return note(f.ctxB, f.sa.ID, it) },
				want: map[string]string{"a": "open", "b": "open"}},
			// 같은 계정이라도 세션의 기기가 아닌 기기 토큰이면 확인하지 않는다 - 세션 id 를 실은 다른 기기의 쓰기다.
			{name: "같은 계정 다른 기기 판단", do: func(it string) error {
				return note(auth.WithPrincipal(context.Background(), auth.Principal{Kind: auth.KindDevice, AccountID: "a", MachineID: "m-b"}), f.sa.ID, it)
			}, want: map[string]string{"a": "open", "b": "open"}},
			{name: "공용 토큰 판단", do: func(it string) error { return note(shared, f.sa.ID, it) },
				want: map[string]string{"a": "open", "b": "open"}},
			// 계정에 안 묶인 선점(공용 토큰 · 남의 주체가 실은 세션 id)은 누가 맡았는지를 계정으로 못 가린다 - 대상을 그대로 둔다(P3).
			{name: "공용 토큰 선점", do: func(it string) error {
				_, err := s.ClaimItem(shared, "p", it, f.sa.ID, time.Time{})
				return err
			}, want: map[string]string{"a": "open", "b": "open"}},
			{name: "남의 주체 선점", do: func(it string) error {
				_, err := s.ClaimItem(f.ctxB, "p", it, f.sa.ID, time.Time{})
				return err
			}, want: map[string]string{"a": "open", "b": "open"}},
			{name: "공용 토큰 닫기", do: func(it string) error {
				return closeBy(shared, it, Closer{Via: CloseViaFinish, Actor: auth.Principal{Kind: auth.KindShared}, SessionID: f.sa.ID})
			}, want: map[string]string{"a": "handled close", "b": "handled close"}},
			{name: "세션 없는 닫기", do: func(it string) error { return closeBy(context.Background(), it, Closer{Via: CloseViaDirect}) },
				want: map[string]string{"a": "handled close", "b": "handled close"}},
			{name: "거절된 닫기", prepare: func(it string) {
				pgExec(t, s, `UPDATE item SET state = 'done', closed_at = ? WHERE project = 'p' AND id = ?`, fmtTime(time.Now().UTC()), it)
			}, do: func(it string) error {
				return closeBy(f.ctxA, it, Closer{Via: CloseViaFinish, Actor: f.pa, SessionID: f.sa.ID})
			}, wantErr: true, want: map[string]string{"a": "open", "b": "open"}},
			{name: "이어 쥐기", prepare: func(it string) {
				if _, err := s.ClaimItem(f.ctxA, "p", it, f.sa.ID, time.Time{}); err != nil {
					t.Fatal(err)
				}
			}, do: func(it string) error {
				_, err := s.ClaimItem(f.ctxA, "p", it, f.sa.ID, time.Time{})
				return err
			}, want: map[string]string{"a": "open", "b": "open"}},
		}
		mustItem(t, s, "p", "it-other")
		for i, c := range cases {
			t.Run(c.name, func(t *testing.T) {
				it := fmt.Sprintf("it-%d", i)
				mustItem(t, s, "p", it)
				if c.prepare != nil {
					c.prepare(it)
				}
				id := plantNotification(t, s, "p", it, "a", "b")
				other := plantNotification(t, s, "p", "it-other", "a", "b") // 다른 카드의 알림은 어느 흔적에도 안 걸린다
				err := c.do(it)
				if (err != nil) != c.wantErr {
					t.Fatalf("동작 오류 %v (오류 기대 %v)", err, c.wantErr)
				}
				if got := targetStates(t, s, id); !statesEqual(got, c.want) {
					t.Fatalf("대상 %v, 기대 %v", got, c.want)
				}
				if got := targetStates(t, s, other); !statesEqual(got, map[string]string{"a": "open", "b": "open"}) {
					t.Fatalf("다른 카드의 알림이 바뀌었다: %v", got)
				}
			})
		}
	})
}

// 먼저 확인된 몫은 뒤 흔적이 덮지 않는다(처음 길이 남는다), 확인 · 처리됨이 끝난 대상은 다시 열리지 않는다.
func TestNotifyTraceKeepsTheFirstMark(t *testing.T) {
	onLedger(t, func(t *testing.T, s *Store) {
		f := notifyAccounts(t, s, "p")
		mustItem(t, s, "p", "it")
		id := plantNotification(t, s, "p", "it", "a", "b")
		if _, err := s.ClaimItem(f.ctxA, "p", "it", f.sa.ID, time.Time{}); err != nil {
			t.Fatal(err)
		}
		if err := s.Tx(f.ctxA, func(x *Tx) error {
			_, err := x.CloseItem(model.ItemRef{Project: "p", Item: "it"}, model.ItemDone, "끝", Closer{Via: CloseViaFinish, Actor: f.pa,
				SessionID: f.sa.ID})
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if got := targetStates(t, s, id); !statesEqual(got, map[string]string{"a": "acked claim", "b": "handled claim"}) {
			t.Fatalf("닫기가 앞선 선점의 표시를 덮었다: %v", got)
		}
	})
}

// 흔적의 주체 · 시각은 부르는 쪽이 넘긴 것이다(P1): ctx 에 주체가 없는 Tx 에서도 넘긴 주체로 묶고 넘긴 시각을 찍는다. 게이트가 본 기기가
// 쓰기 잠금을 기다리는 사이 철회됐거나 토큰이 갈렸으면(fd login) 같은 Tx 의 재확인(ActorNow)이 ErrActorGone 으로 흔적 · 확인 · 그 쓰기를
// 함께 되감는다. 열린 대상이 없는 카드는 재확인 없이 지난다(흔적이 아무것도 안 바꾼다).
func TestNotifyTraceTakesTheActorAndRechecksIt(t *testing.T) {
	onLedger(t, func(t *testing.T, s *Store) {
		f := notifyAccounts(t, s, "p")
		mustItem(t, s, "p", "it")
		id := plantNotification(t, s, "p", "it", "a", "b")
		at := time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)
		if err := s.Tx(context.Background(), func(x *Tx) error {
			return x.NotifyTrace(TraceBy{Principal: f.pa, At: at}, "p", "it", f.sa.ID, AckJudgment, "")
		}); err != nil {
			t.Fatal(err)
		}
		if got := targetStates(t, s, id); !statesEqual(got, map[string]string{"a": "acked judgment", "b": "open"}) {
			t.Fatalf("넘긴 주체로 안 묶였다: %v", got)
		}
		var got string
		if err := s.db.QueryRowContext(context.Background(), `SELECT acked_at FROM notification_target WHERE notification_id = ? AND
			account_id = 'a'`, id).Scan(&got); err != nil || got != fmtTime(at) {
			t.Fatalf("확인 시각 %q(%v), 기대 넘긴 시각 %q", got, err, fmtTime(at))
		}

		note := func(ctx context.Context) error {
			_, err := s.AddJudgment(ctx, model.Judgment{Project: "p", SessionID: f.sb.ID, Kind: model.JudgmentDecision, Body: "본다",
				Links: []model.JudgmentLink{{TargetKind: "item", TargetID: "it"}}})
			return err
		}
		judgments := pgCount(t, s, `SELECT count(*) FROM judgment`)
		// 토큰이 갈렸다: 게이트가 본 주체는 옛 지문을 든다.
		old := f.pb
		old.DeviceToken = "old-token-hash"
		if err := note(auth.WithPrincipal(context.Background(), old)); !errors.Is(err, auth.ErrActorGone) {
			t.Fatalf("갈린 토큰의 판단 = %v, want ErrActorGone", err)
		}
		// 철회됐다.
		pgExec(t, s, `UPDATE machine SET revoked_at = ? WHERE id = 'm-b'`, fmtTime(time.Now().UTC()))
		if err := note(f.ctxB); !errors.Is(err, auth.ErrActorGone) {
			t.Fatalf("철회된 기기의 판단 = %v, want ErrActorGone", err)
		}
		if got := targetStates(t, s, id); got["b"] != "open" {
			t.Fatalf("사라진 자격증명이 확인을 남겼다: %v", got)
		}
		if n := pgCount(t, s, `SELECT count(*) FROM judgment`); n != judgments {
			t.Fatalf("되감긴 판단이 남았다: %d → %d", judgments, n)
		}
		// 열린 대상이 없는 카드에는 재확인이 안 걸린다(흔적이 바꿀 것이 없다).
		mustItem(t, s, "p", "quiet")
		if _, err := s.AddJudgment(f.ctxB, model.Judgment{Project: "p", SessionID: f.sb.ID, Kind: model.JudgmentDecision, Body: "본다",
			Links: []model.JudgmentLink{{TargetKind: "item", TargetID: "quiet"}}}); err != nil {
			t.Fatalf("열린 대상 없는 카드의 판단 = %v", err)
		}
	})
}

// fd move(R8): P 의 카드를 Q 로 옮기면 알림 · 대상이 함께 가고, P 에 같은 id 의 새 카드가 생겨도 P 의 흔적은 옛 알림을 안 건드리며 Q
// 의 흔적만 확인한다.
func TestMovedNotificationFollowsTheCard(t *testing.T) {
	onLedger(t, func(t *testing.T, s *Store) {
		f := notifyAccounts(t, s, "P")
		seed(t, s, "Q")
		mustItem(t, s, "P", "it")
		id := plantNotification(t, s, "P", "it", "a")
		if _, err := s.MoveItem(context.Background(), MoveWrite{Project: "P", ItemID: "it", To: "Q", SessionID: f.sa.ID,
			SessionPermit: func(auth.Principal, model.Session) error { return nil }}); err != nil {
			t.Fatal(err)
		}
		if n := pgCount(t, s, `SELECT count(*) FROM notification n JOIN notification_target t ON t.notification_id = n.id
			WHERE n.id = ? AND n.project = 'Q' AND t.project = 'Q' AND n.item_id = 'it' AND t.item_id = 'it'`, id); n != 1 {
			t.Fatalf("알림 · 대상이 Q 로 함께 안 갔다(%d)", n)
		}
		mustItem(t, s, "P", "it") // 옮긴 자리에 같은 id 의 새 카드
		if _, err := s.AddJudgment(f.ctxA, model.Judgment{Project: "P", SessionID: f.sa.ID, Kind: model.JudgmentDecision, Body: "P 의 새 카드",
			Links: []model.JudgmentLink{{TargetKind: "item", TargetID: "it"}}}); err != nil {
			t.Fatal(err)
		}
		if got := targetStates(t, s, id); got["a"] != "open" {
			t.Fatalf("P 의 새 카드 흔적이 옮긴 카드의 알림을 쳤다: %v", got)
		}
		sq, _, err := s.OpenSessionAs(context.Background(), "Q", "m-a", "/w/q", "cc-q", "", model.HarnessClaude, time.Time{})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.AddJudgment(f.ctxA, model.Judgment{Project: "Q", SessionID: sq.ID, Kind: model.JudgmentDecision, Body: "Q 의 카드",
			Links: []model.JudgmentLink{{TargetKind: "item", TargetID: "it"}}}); err != nil {
			t.Fatal(err)
		}
		if got := targetStates(t, s, id); got["a"] != "acked judgment" {
			t.Fatalf("Q 의 흔적이 옮긴 카드의 알림을 확인하지 않았다: %v", got)
		}
	})
}

// lastNotification 은 원장의 마지막 알림 하나의 「kind rule actor actor_session」 과 받는 계정(정렬)이다.
func lastNotification(t *testing.T, s *Store) (string, []string) {
	t.Helper()
	var id int64
	var head string
	if err := s.db.QueryRowContext(context.Background(), `SELECT id, kind || ' ' || rule || ' ' || coalesce(actor, '-') || ' ' ||
		coalesce(actor_session, '-') FROM notification ORDER BY id DESC LIMIT 1`).Scan(&id, &head); err != nil {
		t.Fatal(err)
	}
	states := targetStates(t, s, id)
	var accts []string
	for a := range states {
		accts = append(accts, a)
	}
	slices.Sort(accts)
	return head, accts
}

// 받는 계정은 쓸 때 정한다: 지금 쥔 세션의 계정 → 만든 계정. 둘 다 없으면 알림을 안 쓴다(nil). 모르는 종류는 오류다.
func TestNotifyPicksClaimerThenCreator(t *testing.T) {
	onLedger(t, func(t *testing.T, s *Store) {
		f := notifyAccounts(t, s, "p")
		mustItem(t, s, "p", "it")
		notify := func(kind string) (*NotifyRecord, error) {
			var rec *NotifyRecord
			err := s.Tx(context.Background(), func(x *Tx) error {
				var e error
				rec, e = x.Notify(NotifyWrite{Project: "p", ItemID: "it", Kind: kind, Actor: "a"})
				return e
			})
			return rec, err
		}
		if rec, err := notify(judge.NotifyComment); err != nil || rec != nil {
			t.Fatalf("받는 계정이 없는 카드: %+v %v (nil · nil)", rec, err)
		}
		if n := pgCount(t, s, `SELECT count(*) FROM notification`); n != 0 {
			t.Fatalf("받는 계정이 없는데 알림 %d", n)
		}
		pgExec(t, s, `UPDATE item SET created_by = 'a' WHERE project = 'p' AND id = 'it'`)
		if rec, err := notify(judge.NotifyComment); err != nil || rec == nil || rec.Targets != 1 {
			t.Fatalf("만든 계정: %+v %v", rec, err)
		}
		if head, accts := lastNotification(t, s); head != "comment creator a -" || !slices.Equal(accts, []string{"a"}) {
			t.Fatalf("만든 계정 줄: %s %v", head, accts)
		}
		if _, err := s.ClaimItem(f.ctxB, "p", "it", f.sb.ID, time.Time{}); err != nil {
			t.Fatal(err)
		}
		if _, err := notify(judge.NotifyDone); err != nil {
			t.Fatal(err)
		}
		if head, accts := lastNotification(t, s); head != "done claimer a -" || !slices.Equal(accts, []string{"b"}) {
			t.Fatalf("쥔 세션 줄: %s %v", head, accts)
		}
		if _, err := notify("ring"); err == nil || !strings.Contains(err.Error(), "모르는 알림 종류") {
			t.Fatalf("모르는 종류를 받았다: %v", err)
		}
	})
}

// 사람이 맡긴 일(ask)의 받는 계정: 24시간 안에 띄운(claude · 사람이 연 세션으로 관측된) 조정 세션의 계정 전원 → 없으면 만든 계정.
// 관측이 없거나(attended 거짓) 24시간 밖이면 세지 않는다. 띄운 자리를 모르는 것(rel nil)은 프로젝트 줄에 센다.
func TestNotifyAskPicksLaunchedCoordinators(t *testing.T) {
	onLedger(t, func(t *testing.T, s *Store) {
		f := notifyAccounts(t, s, "p")
		addAccount(t, s, "c", auth.RoleMember)
		mustItem(t, s, "p", "it")
		pgExec(t, s, `UPDATE item SET created_by = 'c' WHERE project = 'p' AND id = 'it'`)
		now := time.Now().UTC()
		root := ""
		step := func(sess string, rel *string, attended bool, at time.Time, wantHead string, want ...string) {
			t.Helper()
			if err := s.Tx(context.Background(), func(x *Tx) error {
				if sess != "" {
					if err := x.MarkLaunched(sess, rel, attended, at); err != nil {
						return err
					}
				}
				_, err := x.Notify(NotifyWrite{Project: "p", ItemID: "it", Kind: judge.NotifyAsk, At: now})
				return err
			}); err != nil {
				t.Fatal(err)
			}
			if head, accts := lastNotification(t, s); head != wantHead || !slices.Equal(accts, want) {
				t.Fatalf("받는 줄 %s %v, 기대 %s %v", head, accts, wantHead, want)
			}
		}
		step("", nil, false, now, "ask creator - -", "c")
		step(f.sa.ID, nil, true, now, "ask coordinators - -", "a")
		step(f.sb.ID, &root, false, now, "ask coordinators - -", "a")
		step(f.sb.ID, &root, true, now.Add(-NotifyLaunchWindow-time.Minute), "ask coordinators - -", "a")
		step(f.sb.ID, &root, true, now, "ask coordinators - -", "a", "b")
	})
}

// 카드 갈래가 서브 프로젝트 S 면 S 에서 띄운 조정 세션의 계정만 받는다(그 밖은 프로젝트 줄).
func TestNotifyAskPrefersTheSubproject(t *testing.T) {
	onLedger(t, func(t *testing.T, s *Store) {
		f := notifyAccounts(t, s, "p")
		pgExec(t, s, `INSERT INTO project_subproject VALUES ('p', 'board', '["board"]', ?, ?)`, fmtTime(time.Now()), fmtTime(time.Now()))
		if err := s.AddItem(context.Background(), model.Item{Project: "p", ID: "it", Title: "it", Body: "본문",
			Paths: []string{"board/x.py"}}); err != nil {
			t.Fatal(err)
		}
		pgExec(t, s, `UPDATE item SET created_by = 'b' WHERE project = 'p' AND id = 'it'`)
		board, root := "board", ""
		if err := s.Tx(context.Background(), func(x *Tx) error {
			if err := x.MarkLaunched(f.sa.ID, &board, true, time.Now()); err != nil {
				return err
			}
			if err := x.MarkLaunched(f.sb.ID, &root, true, time.Now()); err != nil {
				return err
			}
			_, err := x.Notify(NotifyWrite{Project: "p", ItemID: "it", Kind: judge.NotifyAsk})
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if head, accts := lastNotification(t, s); head != "ask coordinators_sub - -" || !slices.Equal(accts, []string{"a"}) {
			t.Fatalf("서브 프로젝트 줄: %s %v", head, accts)
		}
	})
}

// 띄움 기록 묶음이 상한을 넘으면 받는 계정을 정하지 않고 동작째 되감는다(일부만 보고 고르지 않는다).
func TestNotifyAskRefusesTooManyLaunches(t *testing.T) {
	onLedger(t, func(t *testing.T, s *Store) {
		notifyAccounts(t, s, "p")
		mustItem(t, s, "p", "it")
		now := fmtTime(time.Now().UTC())
		pgExec(t, s, `INSERT INTO session(id, project, machine_id, worktree, cc_session_id, state, opened_at, harness, launched_at,
			launched_rel, launched_attended)
			SELECT 'ov-' || g, 'p', 'm-a', '/w/ov' || g, 'cc-ov' || g, 'active', ?, 'claude', ?, 'd' || g, true
			FROM generate_series(1, ?) g`, now, now, NotifyLaunchedMax+1)
		err := s.Tx(context.Background(), func(x *Tx) error {
			_, err := x.Notify(NotifyWrite{Project: "p", ItemID: "it", Kind: judge.NotifyAsk})
			return err
		})
		var over *NotifyLaunchedOverflowError
		if !errors.As(err, &over) {
			t.Fatalf("상한을 넘었는데 %v", err)
		}
		if n := pgCount(t, s, `SELECT count(*) FROM notification`); n != 0 {
			t.Fatalf("넘쳤는데 알림 %d", n)
		}
	})
}

// 상한은 거른 뒤에 센다(P4): 무인 · 다른 하네스 · 꺼진 계정의 띄움이 상한(NotifyLaunchedMax)을 넘게 쌓여도 받는 계정 고르기는 그것들을
// 안 보고 만든 계정에게 보낸다(되감김 없음). 사람이 띄운 조정 세션이 하나 생기면 그 계정이 받는다.
func TestNotifyAskFiltersLaunchesBeforeTheCap(t *testing.T) {
	onLedger(t, func(t *testing.T, s *Store) {
		f := notifyAccounts(t, s, "p")
		addAccount(t, s, "c", auth.RoleMember)
		addDevice(t, s, "m-c", "c", true)
		pgExec(t, s, `UPDATE account SET disabled_at = ? WHERE id = 'c'`, fmtTime(time.Now().UTC()))
		mustItem(t, s, "p", "it")
		pgExec(t, s, `UPDATE item SET created_by = 'b' WHERE project = 'p' AND id = 'it'`)
		now := fmtTime(time.Now().UTC())
		for _, c := range []struct{ prefix, machine, harness, attended string }{
			{"un", "m-a", "claude", "false"}, {"cx", "m-a", "codex", "true"}, {"off", "m-c", "claude", "true"},
		} {
			pgExec(t, s, `INSERT INTO session(id, project, machine_id, worktree, cc_session_id, state, opened_at, harness, launched_at,
				launched_rel, launched_attended)
				SELECT ? || g, 'p', ?, '/w/' || ? || g, 'cc-' || ? || g, 'active', ?, ?, ?, 'd' || g, `+c.attended+`
				FROM generate_series(1, ?) g`, c.prefix, c.machine, c.prefix, c.prefix, now, c.harness, now, NotifyLaunchedMax+1)
		}
		ask := func() {
			t.Helper()
			if err := s.Tx(context.Background(), func(x *Tx) error {
				_, err := x.Notify(NotifyWrite{Project: "p", ItemID: "it", Kind: judge.NotifyAsk})
				return err
			}); err != nil {
				t.Fatalf("거를 띄움만 넘쳤는데 %v", err)
			}
		}
		ask()
		if head, accts := lastNotification(t, s); head != "ask creator - -" || !slices.Equal(accts, []string{"b"}) {
			t.Fatalf("받는 줄 %s %v, 기대 만든 계정 b", head, accts)
		}
		root := ""
		if err := s.Tx(context.Background(), func(x *Tx) error { return x.MarkLaunched(f.sa.ID, &root, true, time.Now()) }); err != nil {
			t.Fatal(err)
		}
		ask()
		if head, accts := lastNotification(t, s); head != "ask coordinators - -" || !slices.Equal(accts, []string{"a"}) {
			t.Fatalf("받는 줄 %s %v, 기대 조정 세션 a", head, accts)
		}
	})
}

// 목록 · 하나 읽기의 카드 제목은 공통 조회 한 곳에서 120 rune 으로 자른다(P13) - 긴 제목이 응답 · 글을 부풀리지 않는다.
func TestNotificationTitleIsClipped(t *testing.T) {
	onLedger(t, func(t *testing.T, s *Store) {
		notifyAccounts(t, s, "p")
		mustItem(t, s, "p", "it")
		long := strings.Repeat("가", NotifyTitleRunes+80)
		pgExec(t, s, `UPDATE item SET title = ? WHERE project = 'p' AND id = 'it'`, long)
		id := plantNotification(t, s, "p", "it", "a")
		ctx := context.Background()
		list, err := NotificationsIn(ctx, s.db, NotifyQuery{Account: "a", Limit: 5})
		if err != nil || len(list) != 1 {
			t.Fatalf("목록 %+v %v", list, err)
		}
		one, err := NotificationIn(ctx, s.db, "a", id)
		if err != nil {
			t.Fatal(err)
		}
		want := strings.Repeat("가", NotifyTitleRunes)
		if list[0].Title != want || one.Title != want {
			t.Fatalf("제목 rune 목록 %d · 하나 %d, 기대 %d", len([]rune(list[0].Title)), len([]rune(one.Title)), NotifyTitleRunes)
		}
	})
}

// 끼운 실패(첫 대상 행 뒤)는 같은 Tx 의 동작(판단)과 알림을 함께 되감는다 - 알림 · 대상 · 판단 0.
func TestNotifyFaultRollsBackTheAct(t *testing.T) {
	onLedger(t, func(t *testing.T, s *Store) {
		notifyAccounts(t, s, "p")
		mustItem(t, s, "p", "it")
		pgExec(t, s, `UPDATE item SET created_by = 'a' WHERE project = 'p' AND id = 'it'`)
		s.notifyFault = func(stage string) bool { return stage == notifyFaultTarget }
		err := s.Tx(context.Background(), func(x *Tx) error {
			if _, err := x.AddJudgment(model.Judgment{Project: "p", Kind: model.JudgmentDecision, Body: "[fdboard] 댓글"}); err != nil {
				return err
			}
			_, err := x.Notify(NotifyWrite{Project: "p", ItemID: "it", Kind: judge.NotifyComment})
			return err
		})
		if err == nil {
			t.Fatal("끼운 실패가 안 났다")
		}
		if n := pgCount(t, s, `SELECT (SELECT count(*) FROM notification) + (SELECT count(*) FROM notification_target) +
			(SELECT count(*) FROM judgment)`); n != 0 {
			t.Fatalf("되감았는데 행 %d", n)
		}
	})
}

// 마지막 자식이 닫히면 부모의 「닫을 차례」 알림(children_closed)이 그 닫기와 같은 Tx 에 선다: 행위자 · 닫은 세션이 실리고(그 세션만
// 울리지 않을 몫), 받는 계정은 부모를 쥔 세션 → 만든 계정이다. 첫 자식은 알림이 아니다.
func TestLastChildCloseNotifiesTheParent(t *testing.T) {
	onLedger(t, func(t *testing.T, s *Store) {
		family(t, s, "C1", "C2")
		f := notifyAccounts(t, s, "p")
		pgExec(t, s, `UPDATE item SET created_by = 'b' WHERE project = 'p' AND id = 'P'`)
		by := Closer{Via: CloseViaFinish, Actor: f.pa, SessionID: f.sa.ID}
		if _, err := closeAs(t, s, "C1", model.ItemDone, by); err != nil {
			t.Fatal(err)
		}
		if n := pgCount(t, s, `SELECT count(*) FROM notification`); n != 0 {
			t.Fatalf("첫 자식에 알림 %d", n)
		}
		if _, err := closeAs(t, s, "C2", model.ItemDone, by); err != nil {
			t.Fatal(err)
		}
		head, accts := lastNotification(t, s)
		if head != "children_closed creator a "+f.sa.ID || !slices.Equal(accts, []string{"b"}) {
			t.Fatalf("부모 알림 %s %v", head, accts)
		}
		if n := pgCount(t, s, `SELECT count(*) FROM notification WHERE item_id = 'P'`); n != 1 {
			t.Fatalf("부모 알림 %d (1)", n)
		}
	})
}

// 받는 계정의 목록 · 셈 · 하나 읽기 · 손 확인: 번호 내림 · 배타 경계, 미확인만, 남의 알림은 없는 것과 같다, 두 번째 손 확인은 안 바꾼다.
func TestNotificationReadsAndManualAck(t *testing.T) {
	onLedger(t, func(t *testing.T, s *Store) {
		notifyAccounts(t, s, "p")
		mustItem(t, s, "p", "it")
		var ids []int64
		for range 3 {
			ids = append(ids, plantNotification(t, s, "p", "it", "a"))
		}
		mine := plantNotification(t, s, "p", "it", "b")
		ctx := context.Background()
		got, err := NotificationsIn(ctx, s.db, NotifyQuery{Account: "a", Unacked: true, Limit: 2})
		if err != nil || len(got) != 3 || got[0].ID != ids[2] || got[1].ID != ids[1] {
			t.Fatalf("첫 쪽(하나 더 읽는다): %+v %v", got, err)
		}
		if got, err = NotificationsIn(ctx, s.db, NotifyQuery{Account: "a", Unacked: true, Before: ids[1], Limit: 2}); err != nil ||
			len(got) != 1 || got[0].ID != ids[0] {
			t.Fatalf("배타 경계: %+v %v", got, err)
		}
		if n, err := UnackedCountIn(ctx, s.db, "a", []string{"p"}); err != nil || n != 3 {
			t.Fatalf("미확인 셈 %d %v", n, err)
		}
		if _, err := NotificationIn(ctx, s.db, "a", mine); !errors.Is(err, ErrNotFound) {
			t.Fatalf("남의 알림을 읽었다: %v", err)
		}
		ack := func(account string, id int64) (model.Notification, bool, error) {
			var n model.Notification
			var changed bool
			err := s.Tx(ctx, func(x *Tx) error {
				var e error
				n, changed, e = x.AckNotification(account, id, "", time.Now())
				return e
			})
			return n, changed, err
		}
		if n, changed, err := ack("a", ids[0]); err != nil || !changed || n.AckVia != AckManual || n.AckedAt == nil || n.Title != "it" {
			t.Fatalf("손 확인: %+v %v %v", n, changed, err)
		}
		if _, changed, err := ack("a", ids[0]); err != nil || changed {
			t.Fatalf("두 번째 손 확인이 바꿨다: %v %v", changed, err)
		}
		if _, _, err := ack("a", mine); !errors.Is(err, ErrNotFound) {
			t.Fatalf("남의 알림을 확인했다: %v", err)
		}
		if got := targetStates(t, s, mine); got["b"] != "open" {
			t.Fatalf("남의 몫이 바뀌었다: %v", got)
		}
		if n, err := UnackedCountIn(ctx, s.db, "a", nil); err != nil || n != 2 {
			t.Fatalf("확인 뒤 미확인 셈 %d %v", n, err)
		}
	})
}

// 알림 종류 · 받는 줄 · 확인 · 처리됨 길의 목록은 증분 029 의 CHECK 와 같다(한쪽만 늘면 쓰기가 런타임에 죽거나 죽은 값이 남는다).
func TestNotifyListsMatchTheChecks(t *testing.T) {
	onLedger(t, func(t *testing.T, s *Store) {
		quoted := regexp.MustCompile(`'([a-z_]+)'::text`)
		check := func(table, col string) []string {
			t.Helper()
			var def string
			if err := s.db.QueryRowContext(context.Background(), `SELECT pg_get_constraintdef(c.oid) FROM pg_constraint c
				WHERE c.conrelid = ?::regclass AND c.contype = 'c' AND pg_get_constraintdef(c.oid) LIKE '%' || ? || '%ANY%'`,
				table, col).Scan(&def); err != nil {
				t.Fatalf("%s.%s 의 CHECK: %v", table, col, err)
			}
			var out []string
			for _, m := range quoted.FindAllStringSubmatch(def, -1) {
				out = append(out, m[1])
			}
			slices.Sort(out)
			return out
		}
		sorted := func(xs ...string) []string { out := slices.Clone(xs); slices.Sort(out); return out }
		for _, c := range []struct {
			table, col string
			want       []string
		}{
			{"notification", "kind", sorted(judge.NotifyKinds...)},
			{"notification", "rule", sorted(judge.NotifyRules...)},
			{"notification", "ring_by", []string{model.RingLedger, model.RingOutside}},
			{"notification_target", "ack_via", sorted(AckJudgment, AckRevision, AckClaim, AckRelease, AckClose, AckManual)},
			{"notification_target", "handled_via", sorted(HandledClaim, HandledClose)},
		} {
			if got := check(c.table, c.col); !slices.Equal(got, c.want) {
				t.Errorf("%s.%s 의 CHECK %v, 코드 %v", c.table, c.col, got, c.want)
			}
		}
	})
}

// 판 28 → 29 → 30 의 카탈로그 차이는 그 증분이 더한 것뿐이다: 029 는 두 표의 것만(칸 · 제약 · 색인 · 권한 · 시퀀스), 030 은 session 의
// 칸 셋 · CHECK 둘(카탈로그의 이름 · 꼴 그대로) · 부분 색인 하나.
func TestMigrations029And030AddOnlyTheirObjects(t *testing.T) {
	_, s28 := ledgerAtVersion(t, 28)
	_, s29 := ledgerAtVersion(t, 29)
	_, s30 := ledgerAtVersion(t, 30)
	added, removed := catalogDiff(catalogSnapshot(t, s28), catalogSnapshot(t, s29))
	if len(removed) != 0 || len(added) == 0 {
		t.Fatalf("증분 029 가 지웠거나 더한 것이 없다: 더함 %q 지움 %q", added, removed)
	}
	for _, a := range added {
		if !strings.Contains(a, "notification") {
			t.Errorf("증분 029 가 알림 표 밖을 바꿨다: %q", a)
		}
	}
	added, removed = catalogDiff(catalogSnapshot(t, s29), catalogSnapshot(t, s30))
	var want []string
	for _, c := range pg.PGOnlyColumnsAt(30) {
		if c.Since != 30 {
			continue
		}
		want = append(want, "col "+c.Table+"."+c.Col.Name+" "+c.Col.Kind.String()+" YES ")
		if c.Check != "" {
			want = append(want, "con "+c.Table+" "+c.Check+" "+c.CheckDef)
		}
	}
	idx, ok := pg.AddedIndexOf("session_launched")
	if !ok {
		t.Fatal("session_launched 의 꼴이 없다")
	}
	want = append(want, "idx "+idx.Def)
	slices.Sort(want)
	if len(want) != 6 || len(removed) != 0 || !slices.Equal(added, want) {
		t.Fatalf("증분 030 의 카탈로그 차이가 다르다:\n더함 %q\n지움 %q\n기대 %q", added, removed, want)
	}
}

// 판 30 원장은 알림 표가 번호를 낸 적이 없을 때만 28 로 내린다: 내리면 갓 깐 판 28 과 같고 다시 올리면 처음 판 30 과 같다. 띄움 기록
// 칸(session.launched_*)은 24시간 휘발 기록이라 내림이 먼저 비우고 내린다 - 세션 행은 그대로이고 다시 올리면 그 칸은 NULL 이다(다음
// 세션 열기가 다시 쓴다). 알림 번호를 낸 적이 있으면 표가 비었어도(카드 삭제의 CASCADE) 그 번호를 대고 거절하며 아무것도 안 바꾼다(R2 -
// 다시 올리면 옛 화면의 #번호가 새 알림을 친다).
// mustRefuseDown 은 원장 path 를 판 to 로 내리는 것이 거절되고(사유에 want 가 다 있고) 판 · 카탈로그가 그대로인지 잰다.
func mustRefuseDown(t *testing.T, path string, s *Store, to int, want ...string) {
	t.Helper()
	before := catalogSnapshot(t, s)
	v := pgCount(t, s, `SELECT max(version) FROM schema_version`)
	err := MigrateTo(context.Background(), path, to, quietLog())
	if err == nil {
		t.Fatal("내렸다")
	}
	for _, w := range append(want, "아무것도 바꾸지 않았다") {
		if !strings.Contains(err.Error(), w) {
			t.Fatalf("사유에 %q 가 없다: %v", w, err)
		}
	}
	if got := pgCount(t, s, `SELECT max(version) FROM schema_version`); got != v || !slices.Equal(catalogSnapshot(t, s), before) {
		t.Fatalf("거절했는데 원장이 바뀌었다(판 %d → %d)", v, got)
	}
}

func TestMigrateDownClearsLaunchesAndRefusesIssuedNotifications(t *testing.T) {
	ctx := context.Background()
	_, fresh28 := ledgerAtVersion(t, 28)
	want28 := catalogSnapshot(t, fresh28)

	path, s := ledgerAtVersion(t, 30)
	at30 := catalogSnapshot(t, s)
	seed(t, s, "p")
	mustSessionAtOldSchema(t, s, "p", "cc-null") // 띄움 기록 칸이 NULL 인 세션은 내림을 막지 않는다
	if err := MigrateTo(ctx, path, 28, quietLog()); err != nil {
		t.Fatalf("빈 표 · NULL 칸의 30→28 내림: %v", err)
	}
	if got := catalogSnapshot(t, s); !slices.Equal(got, want28) {
		added, removed := catalogDiff(want28, got)
		t.Fatalf("30→28 내린 원장이 갓 깐 판 28 과 다르다: 더함 %q 지움 %q", added, removed)
	}
	if err := raiseLedger(t, path, 30, nil); err != nil {
		t.Fatalf("28→30 다시 올리기: %v", err)
	}
	if got := catalogSnapshot(t, s); !slices.Equal(got, at30) {
		t.Fatal("다시 올린 판 30 이 처음과 다르다")
	}

	t.Run("띄움 기록은 비우고 내린다", func(t *testing.T) {
		pgExec(t, s, `UPDATE session SET launched_at = ?, launched_rel = 'sub', launched_attended = true WHERE cc_session_id = 'cc-null'`,
			fmtTime(time.Now().UTC()))
		sessions := pgCount(t, s, `SELECT count(*) FROM session`)
		if err := MigrateTo(ctx, path, 29, quietLog()); err != nil {
			t.Fatalf("띄움 기록이 있는 30→29 내림: %v", err)
		}
		_, fresh29 := ledgerAtVersion(t, 29)
		if got, want := catalogSnapshot(t, s), catalogSnapshot(t, fresh29); !slices.Equal(got, want) {
			added, removed := catalogDiff(want, got)
			t.Fatalf("30→29 내린 원장이 갓 깐 판 29 와 다르다: 더함 %q 지움 %q", added, removed)
		}
		if n := pgCount(t, s, `SELECT count(*) FROM session`); n != sessions {
			t.Fatalf("내림이 세션 행을 지웠다: %d → %d", sessions, n)
		}
		if err := raiseLedger(t, path, 30, nil); err != nil {
			t.Fatalf("29→30 다시 올리기: %v", err)
		}
		if n := pgCount(t, s, `SELECT count(*) FROM session WHERE launched_at IS NOT NULL OR launched_rel IS NOT NULL OR
			launched_attended IS NOT NULL`); n != 0 {
			t.Fatalf("다시 올린 띄움 기록 칸에 옛 값 %d행", n)
		}
	})
	t.Run("번호를 낸 알림 표", func(t *testing.T) {
		path, s := ledgerAtVersion(t, 29)
		seed(t, s, "p")
		mustItemAtOldSchema(t, s, "p", "it")
		pgExec(t, s, `INSERT INTO notification(project, item_id, kind, rule, ring_by, created_at) VALUES ('p', 'it', 'comment', 'creator',
			'outside', ?)`, fmtTime(time.Now().UTC()))
		pgExec(t, s, `DELETE FROM item WHERE project = 'p' AND id = 'it'`) // 카드 삭제 - 알림은 CASCADE 로 사라지고 표는 빈다
		if n := pgCount(t, s, `SELECT count(*) FROM notification`); n != 0 {
			t.Fatalf("전제: 표가 비어야 한다(%d)", n)
		}
		mustRefuseDown(t, path, s, 28, "번호를 낸 적이 있다", "notification.id 마지막 1")
	})
}
