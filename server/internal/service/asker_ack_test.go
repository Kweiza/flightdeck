package service

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/store"
)

// 처리 확인의 차례(2단계): 카드의 지금 열린 물은 차례의 답(judge.TurnBound - 그 차례에 묶인 알림과 묶음 없는 옛 알림)은 물은 대화의 몫이다 - 일반 활동(판단 · 개정 · 자기 선점
// 놓기)은 그 답을 확인하지 않고, 닫기는 finish 의 관문 판정(judge.CloseHeldTurn)대로 확인 · 처리됨을 가르며, 손 확인은 세션을 싣는다.

// newAckFixture 는 gateFixture 의 두 기계를 owner 계정에 묶는다(m 은 ownerDevice 의 토큰, m2 는 farDevice 의 토큰) - 흔적이 세션의
// 계정 몫을 확인으로 치려면 주체 · 세션의 기계 · 계정이 맞아야 한다(store.traceAccount).
func newAckFixture(t *testing.T) *gateFixture {
	t.Helper()
	f := newGateFixture(t)
	rawExec(t, f.st, `UPDATE machine SET account_id = 'owner', token_hash = 'th-o' WHERE id = 'm'`,
		`UPDATE machine SET account_id = 'owner', token_hash = 'th-o2' WHERE id = 'm2'`)
	return f
}

func farDevice() context.Context {
	return auth.WithPrincipal(context.Background(), auth.Principal{Kind: auth.KindDevice, AccountID: store.OwnerAccountID,
		Role: auth.RoleAdmin, MachineID: "m2", DeviceToken: "th-o2"})
}

// plantTurn 은 plantFor 에 차례 묶음(notification.turn)을 단다 - nil 은 이 판 앞(NULL)이다.
func plantTurn(t *testing.T, st *store.Store, item string, turn *int64, accounts ...string) int64 {
	t.Helper()
	id := plantFor(t, st, item, accounts...)
	if turn != nil {
		rawExec(t, st, fmt.Sprintf(`UPDATE notification SET turn = %d WHERE id = %d`, *turn, id))
	}
	return id
}

// openTurnOf 는 카드의 지금 물은 차례다(흔적 · 관문과 같은 읽기).
func openTurnOf(t *testing.T, st *store.Store, item string) judge.AskedOpen {
	t.Helper()
	var out judge.AskedOpen
	if err := st.Tx(ctx(), func(tx *store.Tx) (err error) { out, err = tx.AskedTurn("p", item); return err }); err != nil {
		t.Fatal(err)
	}
	return out
}

// targetOf 는 알림 id 의 계정 몫의 확인 · 처리 세션이다(NULL 이면 빈 글).
func targetOf(t *testing.T, st *store.Store, id int64, account string) (ackedSession, handledSession string) {
	t.Helper()
	var a, h sql.NullString
	if err := st.DB().QueryRow(`SELECT acked_session, handled_session FROM notification_target WHERE notification_id = $1 AND account_id = $2`,
		id, account).Scan(&a, &h); err != nil {
		t.Fatal(err)
	}
	return a.String, h.String
}

func i64(v int64) *int64 { return &v }

// 일반 활동(판단 · 개정 · 자기 선점 놓기)은 지금 열린 물은 차례에 묶인 답을 확인하지 않는다 - 물은 세션 자신의 쓰기도 같다. 카드 셋(물은
// 세션이 있는 차례 · 물은 세션 「없음」 차례 · 옛 기록 차례) × 길 셋 × 알림의 차례 넷(지금 차례 · NULL · 0 · 끝난 차례)을 잰다. 기대값은
// judge.TurnBound 로 계산한다(SQL 꼴과 판정 함수를 묶는다 - 지금 차례 · NULL 둘이 남는다). 선점은 그대로 확인한다.
func TestGeneralTraceLeavesTheOpenTurnsAnswer(t *testing.T) {
	f := newAckFixture(t)
	proj := f.id["proj"]
	type cardKind struct {
		name  string
		setup func(id string)
	}
	kinds := []cardKind{
		{"물은 세션", func(id string) { f.card(t, id, proj, true) }},
		{"물은 세션 없음", func(id string) { f.card(t, id, "", true) }},
		{"옛 기록", func(id string) { f.card(t, id, proj, true); legacyTurn(t, f.st, "p", id) }},
	}
	type path struct {
		name, via string
		before    func(id string)
		do        func(id string) error
	}
	paths := []path{
		{"판단", store.AckJudgment, nil, func(id string) error {
			_, err := f.s.Note(ownerDevice(), NoteInput{Project: "p", SessionID: proj, Kind: model.JudgmentDecision, Title: "t", Body: "b",
				Links: []model.JudgmentLink{{TargetKind: "item", TargetID: id}}})
			return err
		}},
		{"개정", store.AckRevision, nil, func(id string) error {
			body := "고친 본문"
			_, err := f.s.AmendItem(ownerDevice(), AmendInput{Project: "p", SessionID: proj, ItemID: id, Body: &body, Reason: "고침"})
			return err
		}},
		{"자기 선점 놓기", store.AckRelease, func(id string) {
			if _, err := f.s.Pick(ownerDevice(), PickInput{Project: "p", SessionID: proj, ItemID: id}); err != nil {
				t.Fatal(err)
			}
		}, func(id string) error {
			_, err := f.s.LeaveClaim(ownerDevice(), LeaveInput{Project: "p", SessionID: proj, ItemID: id, Reason: "다음에 잇는다"})
			return err
		}},
	}
	held := 0
	for ki, k := range kinds {
		for pi, p := range paths {
			id := fmt.Sprintf("g-%d-%d", ki, pi)
			k.setup(id)
			if p.before != nil {
				p.before(id)
			}
			asked := openTurnOf(t, f.st, id)
			if asked.Turn <= 0 {
				t.Fatalf("%s · %s: 카드가 물은 차례가 아니다", k.name, p.name)
			}
			turns := []*int64{i64(asked.Turn), nil, i64(0), i64(asked.Turn + 1000)}
			ids := make([]int64, len(turns))
			for i, tn := range turns {
				ids[i] = plantTurn(t, f.st, id, tn, "owner")
			}
			if err := p.do(id); err != nil {
				t.Fatalf("%s · %s: %v", k.name, p.name, err)
			}
			for i, tn := range turns {
				want := "acked " + p.via
				if judge.TurnBound(tn, asked) {
					want, held = "open", held+1
				}
				if got := markOf(t, f.st, ids[i], "owner"); got != want {
					t.Errorf("%s · %s · 알림 차례 %v: %s, want %s", k.name, p.name, fmtTurn(tn), got, want)
				}
			}
		}
	}
	if held != 2*len(kinds)*len(paths) {
		t.Fatalf("지금 차례의 답을 남긴 칸이 %d 개다(want %d) - 시험이 그 갈래에 안 닿았다", held, 2*len(kinds)*len(paths))
	}

	// 선점은 그대로 확인한다(지금 차례의 답 포함).
	f.card(t, "g-claim", proj, true)
	asked := openTurnOf(t, f.st, "g-claim")
	n := plantTurn(t, f.st, "g-claim", i64(asked.Turn), "owner")
	if _, err := f.s.Pick(ownerDevice(), PickInput{Project: "p", SessionID: proj, ItemID: "g-claim"}); err != nil {
		t.Fatal(err)
	}
	if got := markOf(t, f.st, n, "owner"); got != "acked claim" {
		t.Fatalf("물은 세션의 pick: %s, want acked claim", got)
	}
}

func fmtTurn(p *int64) string {
	if p == nil {
		return "NULL"
	}
	return fmt.Sprint(*p)
}

// 닫기는 finish 의 관문 판정이 정한다: 물은 대화의 닫기 · 물은 대화가 끝난 뒤의 닫기는 지금 차례의 답을 확인하고, 선점 행의 닫기 ·
// 세션 없는 닫기는 그 답을 어느 계정 몫이든 처리됨으로만 적는다(handled_session 은 닫은 세션). 묶음 없는 옛 답(NULL)도 지금 차례의 답이라
// (judge.TurnBound) 같은 규칙이다 - finish 의 판단(먼저 쓴다)이 일반 활동으로 확인하지 않는다. 살아 있는 남의 닫기는 409 asker_only 라 어느 답도 건드리지 않고 로그 한 줄만 남긴다.
func TestCloseAcksTheOpenTurnOnlyForTheAskingConversation(t *testing.T) {
	f := newAckFixture(t)
	proj, far, sub := f.id["proj"], f.id["far"], f.id["sub"]
	for _, id := range []string{"k-asker", "k-refuse", "k-nosess", "k-gone"} {
		f.card(t, id, proj, true)
	}
	// 선점은 알림을 심기 전에 쥔다 - 선점 자체가 확인 · 처리됨을 쓴다. 남이 쥔 채 물은 차례가 되려면 차례 밖에서 쥔 뒤 물은 대화가 묻는다(산
	// 물은 대화 앞의 남의 선점은 409, 조용한 물은 대화의 차례를 집으면 대기열로 집은 대화가 물은 세션이 된다).
	f.card(t, "k-holder", proj, false)
	if _, err := f.s.Pick(farDevice(), PickInput{Project: "p", SessionID: far, ItemID: "k-holder"}); err != nil {
		t.Fatal(err)
	}
	f.label(t, proj, "k-holder", []string{judge.StatusHuman}, nil)
	if err := f.s.Beat(ctx(), proj, model.SignalPrompt, nil); err != nil {
		t.Fatal(err)
	}
	type planted struct{ turn, null int64 }
	plant := map[string]planted{}
	for _, id := range []string{"k-holder", "k-asker", "k-refuse", "k-nosess", "k-gone"} {
		a := openTurnOf(t, f.st, id)
		plant[id] = planted{turn: plantTurn(t, f.st, id, i64(a.Turn), "owner", "alice"), null: plantTurn(t, f.st, id, nil, "owner", "alice")}
	}
	finish := func(c context.Context, sess, id string) {
		t.Helper()
		if _, err := f.s.Finish(c, FinishInput{Project: "p", SessionID: sess, ItemID: id, Outcome: model.ItemDone, Title: "t",
			Body: "끝"}); err != nil {
			t.Fatalf("%s finish: %v", id, err)
		}
	}
	type want struct {
		kind                                       judge.GateKind
		turnOwner, turnAlice, nullOwner, nullAlice string
		handledBy                                  string // 지금 차례 답의 owner 몫 handled_session
	}
	check := func(id string, from int, w want) {
		t.Helper()
		if got := f.last(t, id, from); got.v.Kind != w.kind {
			t.Errorf("%s: 판정 %s, want %s", id, got.v.Kind, w.kind)
		}
		p := plant[id]
		got := []string{markOf(t, f.st, p.turn, "owner"), markOf(t, f.st, p.turn, "alice"), markOf(t, f.st, p.null, "owner"),
			markOf(t, f.st, p.null, "alice")}
		exp := []string{w.turnOwner, w.turnAlice, w.nullOwner, w.nullAlice}
		if strings.Join(got, ",") != strings.Join(exp, ",") {
			t.Errorf("%s: 지금 차례 owner · alice, NULL owner · alice = %v, want %v", id, got, exp)
		}
		acked, handled := targetOf(t, f.st, p.turn, "owner")
		if strings.HasPrefix(w.turnOwner, "handled") && (acked != "" || handled != w.handledBy) {
			t.Errorf("%s: 지금 차례 owner 몫 확인 세션 %q · 처리 세션 %q, want 빈 글 · %q", id, acked, handled, w.handledBy)
		}
	}

	from := f.count()
	finish(farDevice(), far, "k-holder")
	check("k-holder", from, want{judge.PassHolder, "handled close", "handled close", "handled close", "handled close", far})

	from = f.count()
	finish(ownerDevice(), proj, "k-asker")
	check("k-asker", from, want{judge.PassAsker, "acked close", "handled close", "acked close", "handled close", ""})

	from = f.count()
	_, err := f.s.Finish(ownerDevice(), FinishInput{Project: "p", SessionID: sub, ItemID: "k-refuse", Outcome: model.ItemDone, Title: "t",
		Body: "끝"})
	asAskerOnly(t, "산 남의 finish", err)
	check("k-refuse", from, want{judge.Refuse, "open", "open", "open", "open", ""})
	if !strings.Contains(f.logs.String(), "op=finish") || !strings.Contains(f.logs.String(), "item=k-refuse") {
		t.Errorf("거절된 finish 가 로그를 안 남겼다:\n%s", f.logs.String())
	}

	from = f.count()
	finish(ownerDevice(), "", "k-nosess")
	check("k-nosess", from, want{judge.OpenSessionless, "handled close", "handled close", "handled close", "handled close", ""})

	f.clk.add(judge.AskerGrace)
	from = f.count()
	finish(ownerDevice(), sub, "k-gone")
	check("k-gone", from, want{judge.OpenAskerGone, "acked close", "handled close", "acked close", "handled close", ""})
}

// 손 확인의 순서(한 Tx): ① 지금 주체 · 세션 재인가 → ② 계정 대상 확인 → ③ 관문(세션을 실었고 지금 차례의 미확인 답 - 묶음 없는 옛 답 포함 -
// 일 때만 - 거절은
// 409 asker_only) → ④ 확인 쓰기(acked_session = 그 세션). 앞 단계의 거절은 관문을 부르지 않고, 어느 거절도 아무것도 안 쓴다.
func TestManualAckChecksInOrderAndRecordsTheSession(t *testing.T) {
	f := newAckFixture(t)
	proj, far, sub := f.id["proj"], f.id["far"], f.id["sub"]
	f.card(t, "a-card", proj, true)
	if err := f.s.Beat(ctx(), proj, model.SignalPrompt, nil); err != nil {
		t.Fatal(err)
	}
	cur := openTurnOf(t, f.st, "a-card").Turn
	nSub, nAsker, nBare, nNull := plantTurn(t, f.st, "a-card", i64(cur), "owner"), plantTurn(t, f.st, "a-card", i64(cur), "owner"),
		plantTurn(t, f.st, "a-card", i64(cur), "owner"), plantTurn(t, f.st, "a-card", nil, "owner")
	alices := plantTurn(t, f.st, "a-card", i64(cur), "alice")
	ack := func(c context.Context, id int64, sess string) (NotifyAckResult, error) {
		return f.s.AckNotification(c, NotifyAckInput{ID: id, SessionID: sess})
	}
	refused := func(name string, err error, ok func(error) bool, id int64) {
		t.Helper()
		if !ok(err) {
			t.Errorf("%s: %v", name, err)
		}
		if got := markOf(t, f.st, id, "owner"); got != "open" {
			t.Errorf("%s: 거절인데 %s", name, got)
		}
	}
	from := f.count()

	// ② 남의 알림 id 는 없는 알림과 같은 404 다 - 카드를 읽기 전이라 관문도 안 탄다.
	if _, err := ack(ownerDevice(), alices, proj); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("남의 알림: %v", err)
	}
	// ① 남의 기기 세션(같은 계정이라도) 403, 없는 세션 404.
	var forbidden *SessionForbiddenError
	refused("남의 기기 세션", func() error { _, err := ack(ownerDevice(), nSub, far); return err }(),
		func(err error) bool { return errors.As(err, &forbidden) }, nSub)
	refused("없는 세션", func() error { _, err := ack(ownerDevice(), nSub, "no-such-session"); return err }(),
		func(err error) bool { return errors.Is(err, store.ErrNotFound) }, nSub)
	// ① 철회된 기기 토큰 · 꺼진 계정은 지금 주체 재인가에서 선다.
	rawExec(t, f.st, `UPDATE machine SET token_hash = 'th-new' WHERE id = 'm'`)
	refused("갈린 기기 토큰", func() error { _, err := ack(ownerDevice(), nSub, proj); return err }(),
		func(err error) bool { return errors.Is(err, auth.ErrActorGone) }, nSub)
	rawExec(t, f.st, `UPDATE machine SET token_hash = 'th-o' WHERE id = 'm'`, `UPDATE account SET disabled_at = '2026-01-01T00:00:00.000000Z' WHERE id = 'owner'`)
	refused("꺼진 계정", func() error { _, err := ack(ownerDevice(), nSub, proj); return err }(),
		func(err error) bool { return errors.Is(err, auth.ErrActorGone) }, nSub)
	rawExec(t, f.st, `UPDATE account SET disabled_at = NULL WHERE id = 'owner'`)
	// ① 잠금 밖 인가를 지난 뒤 세션이 다른 기기의 것이 되면(같은 창 - afterGate) Tx 안 재인가가 세운다.
	fired := false
	f.s.afterGate = func() {
		fired = true
		rawExec(t, f.st, `UPDATE session SET machine_id = 'm2' WHERE id = '`+sub+`'`)
	}
	refused("Tx 안 재인가", func() error { _, err := ack(ownerDevice(), nSub, sub); return err }(),
		func(err error) bool { return errors.As(err, &forbidden) && forbidden.What == "notification ack" }, nSub)
	f.s.afterGate = nil
	rawExec(t, f.st, `UPDATE session SET machine_id = 'm' WHERE id = '`+sub+`'`)
	if !fired {
		t.Fatal("끼움이 안 불렸다")
	}
	if n := f.count() - from; n != 0 {
		t.Fatalf("앞 단계에서 선 손 확인이 관문을 %d 번 불렀다", n)
	}

	// ③ 산 남의 확인은 409 asker_only 이고 확인을 안 쓴다(로그 한 줄).
	from = f.count()
	refused("산 남의 확인", func() error { _, err := ack(ownerDevice(), nSub, sub); return err }(),
		func(err error) bool { var ao *AskerOnlyError; return errors.As(err, &ao) }, nSub)
	if got := f.last(t, "산 남의 확인", from); got.v.Kind != judge.Refuse || got.in.Op != judge.GateAck {
		t.Errorf("산 남의 확인: 판정 %s · %s, want Refuse · ack", got.v.Kind, got.in.Op)
	}
	if !strings.Contains(f.logs.String(), "op=ack") {
		t.Errorf("거절된 손 확인이 로그를 안 남겼다:\n%s", f.logs.String())
	}
	// 물은 대화의 확인은 PassAsker.
	from = f.count()
	if _, err := ack(ownerDevice(), nAsker, proj); err != nil {
		t.Fatal(err)
	}
	if got := f.last(t, "물은 대화의 확인", from); got.v.Kind != judge.PassAsker {
		t.Errorf("물은 대화의 확인: 판정 %s", got.v.Kind)
	}
	// 세션 없는 확인 · 이미 확인한 알림은 관문을 안 탄다.
	from = f.count()
	if _, err := ack(ownerDevice(), nBare, ""); err != nil {
		t.Fatal(err)
	}
	if r, err := ack(ownerDevice(), nAsker, sub); err != nil || !r.Unchanged {
		t.Fatalf("다시 확인: %+v %v", r, err)
	}
	if n := f.count() - from; n != 0 {
		t.Fatalf("세션 없는 · 다시 확인이 관문을 %d 번 불렀다", n)
	}
	// 묶음 없는 옛 답(turn NULL)도 지금 차례의 답이다(judge.TurnBound - 수신함 몫 · 계획기와 같은 집합): 산 남의 확인은 409, 물은 대화는 지난다.
	from = f.count()
	refused("산 남의 옛 답 확인", func() error { _, err := ack(ownerDevice(), nNull, sub); return err }(),
		func(err error) bool { var ao *AskerOnlyError; return errors.As(err, &ao) }, nNull)
	if got := f.last(t, "산 남의 옛 답 확인", from); got.v.Kind != judge.Refuse {
		t.Errorf("산 남의 옛 답 확인: 판정 %s", got.v.Kind)
	}
	if _, err := ack(ownerDevice(), nNull, proj); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		id   int64
		sess string
	}{{nAsker, proj}, {nBare, ""}, {nNull, proj}} {
		if got := markOf(t, f.st, c.id, "owner"); got != "acked manual" {
			t.Errorf("#%d: %s", c.id, got)
		}
		if acked, _ := targetOf(t, f.st, c.id, "owner"); acked != c.sess {
			t.Errorf("#%d: acked_session %q, want %q", c.id, acked, c.sess)
		}
	}
}

// 관문의 서비스 층 빈칸: 같은 cc 의 다른 기계 행은 다른 대화라 Refuse(409 - 선점 거절보다 먼저)이고, 다른 기계 토큰의 쓰기는 관문 전에
// 403 이며, 관문 재료 읽기의 실패는 그 쓰기 전체를 되감는다(닫힌 쪽 실패 - 카드는 열린 채 · 판단 0).
func TestAskerGateEdgesAtTheService(t *testing.T) {
	f := newAckFixture(t)
	proj, far, sub := f.id["proj"], f.id["far"], f.id["sub"]
	twin, _, err := f.st.OpenSessionAs(ctx(), "p", "m2", "/w/twin", "cc-p", "", model.HarnessClaude, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"e-twin", "e-forbid", "e-fault"} {
		f.card(t, id, proj, true)
	}
	if err := f.s.Beat(ctx(), proj, model.SignalPrompt, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.Pick(ownerDevice(), PickInput{Project: "p", SessionID: proj, ItemID: "e-twin"}); err != nil {
		t.Fatal(err)
	}
	from := f.count()
	_, err = f.s.Finish(farDevice(), FinishInput{Project: "p", SessionID: twin.ID, ItemID: "e-twin", Outcome: model.ItemDone, Title: "t",
		Body: "끝"})
	asAskerOnly(t, "같은 cc 다른 기계 행의 finish", err)
	if it := f.itemOf(t, "e-twin"); it.State != model.ItemClaimed {
		t.Fatalf("거절된 finish 뒤 카드 %s", it.State)
	}
	if got := f.last(t, "같은 cc 다른 기계", from); got.v.Kind != judge.Refuse {
		t.Errorf("같은 cc 다른 기계 행: 판정 %s, want Refuse", got.v.Kind)
	}

	from = f.count()
	_, err = f.s.Finish(ownerDevice(), FinishInput{Project: "p", SessionID: far, ItemID: "e-forbid", Outcome: model.ItemDone, Title: "t",
		Body: "끝"})
	var forbidden *SessionForbiddenError
	if !errors.As(err, &forbidden) || f.count() != from {
		t.Fatalf("다른 기계 토큰의 finish: %v · 관문 %d 번", err, f.count()-from)
	}

	judgments := countRows(t, f.st, `SELECT count(*) FROM judgment`)
	rawExec(t, f.st, `ALTER TABLE conversation_seen RENAME TO conversation_seen_away`)
	_, err = f.s.Finish(ownerDevice(), FinishInput{Project: "p", SessionID: sub, ItemID: "e-fault", Outcome: model.ItemDone, Title: "t",
		Body: "끝"})
	rawExec(t, f.st, `ALTER TABLE conversation_seen_away RENAME TO conversation_seen`)
	if err == nil || !strings.Contains(err.Error(), "대화 관측 조회 실패") {
		t.Fatalf("관문 재료를 못 읽었는데 finish 가 그 실패로 서지 않았다: %v", err)
	}
	if it := f.itemOf(t, "e-fault"); it.State.Closed() {
		t.Fatalf("재료 읽기 실패 뒤 카드가 닫혔다: %s", it.State)
	}
	if n := countRows(t, f.st, `SELECT count(*) FROM judgment`); n != judgments {
		t.Fatalf("재료 읽기 실패 뒤 판단이 %d → %d", judgments, n)
	}
}
