package service

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/board"
	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/store"
)

// 물은 세션 넘기기(보드) · pick 대기열 · 넘긴 뒤 관문 꼴과 세대 조건을 원장으로 잰다. 판정 자체(HandoffFit · HandoffStep)는 judge 표가 잰다.

func asConflict(t *testing.T, what string, err error, code string) *RecoverConflictError {
	t.Helper()
	var ce *RecoverConflictError
	if !errors.As(err, &ce) || ce.Code != code {
		t.Fatalf("%s: 409 %s 여야 한다: %T %v", what, code, err, err)
	}
	return ce
}

func handedOff(t *testing.T, what string, err error) *AskerOnlyError {
	t.Helper()
	ao := asAskerOnly(t, what, err)
	if ao.Code() != CodeHandedOff {
		t.Fatalf("%s: 코드 %s, %s 여야 한다", what, ao.Code(), CodeHandedOff)
	}
	return ao
}

// handCard 는 카드의 지금 물은 차례로 지은 넘기기 카드다(화면이 상세에서 그린 값).
func handCard(t *testing.T, st *store.Store, item string) HandoffCard {
	t.Helper()
	open := openTurnOf(t, st, item)
	return HandoffCard{Project: "p", Item: item, ExpectedTurn: open.Turn, ExpectedMark: open.Mark}
}

// hand 는 주체 c 의 넘기기 요청이다(key 가 비면 멱등 없음).
func (f *gateFixture) hand(c context.Context, to, cc, key string, cards ...HandoffCard) (TxOutcome[HandoffResult], error) {
	in := HandoffInput{To: HandoffTo{Session: to, CC: cc}, Cards: cards}
	if key != "" {
		in.Idem = recoverIdem(key)
	}
	return f.s.Handoff(c, in)
}

// handPrint 는 넘기기가 닿는 원장 표의 행 수다(회수 셋 · 알림 · 멱등 · 끝난 시도) - 거절은 이것이 그대로여야 한다.
func handPrint(t *testing.T, st *store.Store) [9]int {
	t.Helper()
	p := ledgerPrint(t, st)
	return [9]int{p[0], p[1], p[2], p[3], p[4],
		countRows(t, st, `SELECT count(*) FROM notification`),
		countRows(t, st, `SELECT count(*) FROM idempotency`),
		countRows(t, st, `SELECT count(*) FROM notification_attempt WHERE outcome IS NOT NULL`),
		countRows(t, st, `SELECT count(*) FROM event WHERE kind = 'item.asker_handoff'`),
	}
}

func handoffEvents(t *testing.T, st *store.Store, item string) int {
	t.Helper()
	return countRows(t, st, `SELECT count(*) FROM event WHERE kind = 'item.asker_handoff' AND payload::jsonb->>'item' = $1`, item)
}

// 기본: 살아 있는 물은 대화 A 의 답을 살아 있는 조정 대화 B 로 넘긴다(Q-H1 - 살아 있어도 연다). 같은 Tx 에서 기록 · 넘김 노트(받는 계정의
// 댓글 알림)를 쓰고 다시 읽은 받을 세션을 낸다. 그 뒤 A 의 pick · finish 는 409 handed_off(세대 mark), B 는 지난다. 이미 받는 대화로 다시
// 넘기면 unchanged(쓰기 0)다.
func TestHandoffHandsTheOpenTurnToAnotherConversation(t *testing.T) {
	f := newAckFixture(t)
	proj, far := f.id["proj"], f.id["far"]
	f.card(t, "h1", proj, true)
	f.beat(t, proj)
	f.beat(t, far)
	before := openTurnOf(t, f.st, "h1")
	if before.Asked.Asker == nil || before.Asked.Asker.CC != "cc-p" || before.Handed != "" || before.Mark != before.Turn {
		t.Fatalf("전제: %+v", before)
	}
	out, err := f.hand(ctx(), far, "cc-f", "", handCard(t, f.st, "h1"))
	if err != nil {
		t.Fatal(err)
	}
	r := out.Result.Cards[0]
	if r.Result != string(judge.HandoffHanded) || r.Note == nil || r.Released != nil || r.Turn != before.Turn || r.Mark <= before.Mark ||
		r.Receiver.State != string(judge.ReceiverAlive) || r.Receiver.CC != "cc-f" || r.Receiver.Handed != judge.HandedBoard ||
		r.Receiver.Label == "" {
		t.Fatalf("응답 카드 %+v", r)
	}
	if to := out.Result.To; to.Session != far || to.CC != "cc-f" || to.Label == "" || to.AliveUntil == nil {
		t.Fatalf("응답 대상 %+v", to)
	}
	after := openTurnOf(t, f.st, "h1")
	if after.Turn != before.Turn || after.Mark != r.Mark || after.Handed != judge.HandedBoard || after.Asked.Asker == nil ||
		after.Asked.Asker.ID != far {
		t.Fatalf("넘긴 뒤 물은 차례 %+v", after)
	}
	var id int64
	var via, from, turn string
	if err := f.st.DB().QueryRow(`SELECT id, payload::jsonb->>'via', payload::jsonb->'from'->>'cc', payload::jsonb->>'turn' FROM event
		WHERE kind = 'item.asker_handoff' AND payload::jsonb->>'item' = 'h1'`).Scan(&id, &via, &from, &turn); err != nil {
		t.Fatal(err)
	}
	if id != r.Mark || via != judge.HandedBoard || from != "cc-p" || turn != fmt.Sprint(before.Turn) {
		t.Fatalf("넘기기 기록 id %d via %q from %q turn %q", id, via, from, turn)
	}
	var title, body string
	if err := f.st.DB().QueryRow(`SELECT title, body FROM judgment WHERE id = $1`, *r.Note).Scan(&title, &body); err != nil {
		t.Fatal(err)
	}
	if board.HumanNoteAct(model.Judgment{Title: title, Body: body}) != board.ActHandoff || !strings.Contains(body, "앞 물은 대화: ") ||
		!strings.Contains(body, "/cc-p") || strings.Contains(body, "풀은 쥠") {
		t.Fatalf("넘김 노트 %q / %q", title, body)
	}
	if n := countRows(t, f.st, `SELECT count(*) FROM notification WHERE item_id = 'h1' AND judgment_id = $1`, *r.Note); n != 1 {
		t.Fatalf("넘김 노트의 알림 %d(want 1)", n)
	}

	_, err = f.s.Pick(ctx(), PickInput{Project: "p", SessionID: proj, ItemID: "h1"})
	if ao := handedOff(t, "넘긴 뒤 옛 물은 대화의 pick", err); ao.Mark != r.Mark || ao.Handed != judge.HandedBoard || ao.Asker.CC != "cc-f" {
		t.Fatalf("거절 %+v", ao)
	}
	_, err = f.s.Finish(ctx(), FinishInput{Project: "p", SessionID: proj, ItemID: "h1", Outcome: model.ItemDone, Title: "t", Body: "끝"})
	handedOff(t, "넘긴 뒤 옛 물은 대화의 finish", err)

	print := handPrint(t, f.st)
	again, err := f.hand(ctx(), far, "cc-f", "", handCard(t, f.st, "h1"))
	if err != nil || again.Result.Cards[0].Result != string(judge.HandoffUnchanged) || again.Result.Cards[0].Note != nil {
		t.Fatalf("이미 받는 대화로 다시: %+v %v", again.Result, err)
	}
	if got := handPrint(t, f.st); got != print {
		t.Fatalf("unchanged 가 썼다: %v → %v", print, got)
	}
	f.pick(t, far, "h1")
	f.finish(t, far, "h1")
}

// 쥔 카드(Q-H2): 다른 대화가 쥐었으면 풀기를 실어야 넘긴다 - 안 실으면 409 held_by_other, 본 값이 다르면 claim_changed(쓰기 0). 실으면 회수와
// 같은 함수로 같은 Tx 에서 풀고(회수 판단) 넘긴다 - 옛 대화는 재개하지 못하고 409 handed_off(「선점도 풀렸다」). 대상이 쥐었으면 풀지 않는다.
func TestHandoffReleasesTheHeldClaimInOneTx(t *testing.T) {
	f := newAckFixture(t)
	proj, far, sub := f.id["proj"], f.id["far"], f.id["sub"]
	f.card(t, "k-asker", proj, true)
	f.beat(t, proj)
	f.pick(t, proj, "k-asker")
	f.beat(t, far)
	since := liveClaimAt(t, f.st, "p", "k-asker").At

	print := handPrint(t, f.st)
	_, err := f.hand(ctx(), far, "cc-f", "", handCard(t, f.st, "k-asker"))
	ce := asConflict(t, "쥔 카드 · 풀기 없음", err, CodeHeldByOther)
	if cur, ok := ce.Current.(handoffNow); !ok || len(cur.Cards) != 1 || cur.Cards[0].Holder != proj || cur.Cards[0].Since == nil ||
		cur.Cards[0].HolderMachine != "m" || cur.Cards[0].HolderCC != "cc-p" { // 쥔 대화 전체 - 화면이 표지 아닌 대화로 「풀기」를 잰다
		t.Fatalf("current %+v", ce.Current)
	}
	c := handCard(t, f.st, "k-asker")
	c.Release = &HandoffRelease{Holder: proj, Since: since.Add(time.Second)}
	_, err = f.hand(ctx(), far, "cc-f", "", c)
	asConflict(t, "본 쥠의 시각이 다르다", err, CodeClaimChanged)
	if got := handPrint(t, f.st); got != print {
		t.Fatalf("거절이 썼다: %v → %v", print, got)
	}

	c.Release.Since = since
	out, err := f.hand(ctx(), far, "cc-f", "", c)
	if err != nil {
		t.Fatal(err)
	}
	r := out.Result.Cards[0]
	if r.Result != string(judge.HandoffHanded) || r.Released == nil || r.ReleasedHolder != proj {
		t.Fatalf("풀고 넘긴 응답 %+v", r)
	}
	if n := countRows(t, f.st, `SELECT count(*) FROM claim WHERE item_id = 'k-asker' AND released_at IS NULL`); n != 0 {
		t.Fatalf("살아 있는 선점 %d", n)
	}
	var title, body string
	if err := f.st.DB().QueryRow(`SELECT title, body FROM judgment WHERE id = $1`, *r.Released).Scan(&title, &body); err != nil {
		t.Fatal(err)
	}
	if title != "선점 회수: k-asker" || !strings.Contains(body, "보드 넘기기 -> ") {
		t.Fatalf("회수 판단 %q / %q", title, body)
	}
	if err := f.st.DB().QueryRow(`SELECT body FROM judgment WHERE id = $1`, *r.Note).Scan(&body); err != nil || !strings.Contains(body, "풀은 쥠: ") {
		t.Fatalf("넘김 노트가 풀은 쥠을 안 댄다: %q %v", body, err)
	}
	if st := f.itemOf(t, "k-asker").State; st != model.ItemOpen {
		t.Fatalf("풀고 넘긴 카드 상태 %s", st)
	}
	_, err = f.s.Pick(ctx(), PickInput{Project: "p", SessionID: proj, ItemID: "k-asker"})
	if ao := handedOff(t, "풀린 옛 대화의 재개", err); !strings.Contains(ao.Guidance(), "선점도 풀었다") {
		t.Fatalf("처방 %q", ao.Guidance())
	}
	_, err = f.s.Finish(ctx(), FinishInput{Project: "p", SessionID: proj, ItemID: "k-asker", Outcome: model.ItemDone, Title: "t", Body: "끝"})
	handedOff(t, "풀린 옛 대화의 finish", err)
	if res, err := f.s.Pick(ctx(), PickInput{Project: "p", SessionID: far, ItemID: "k-asker"}); err != nil || res.Mode != PickClaimed {
		t.Fatalf("받은 대화의 pick: %v %v", res.Mode, err)
	}

	// 대상이 쥠: 풀지 않고 넘긴다. 제3자가 쥠: 풀기를 실어야 한다.
	for _, id := range []string{"k-target", "k-third"} {
		f.card(t, id, proj, false)
	}
	f.pick(t, far, "k-target")
	f.pick(t, sub, "k-third")
	f.label(t, proj, "k-target", []string{judge.StatusHuman}, nil)
	f.label(t, proj, "k-third", []string{judge.StatusHuman}, nil)
	f.beat(t, proj)
	f.beat(t, far)
	out, err = f.hand(ctx(), far, "cc-f", "", handCard(t, f.st, "k-target"))
	if err != nil || out.Result.Cards[0].Result != string(judge.HandoffHanded) || out.Result.Cards[0].Released != nil {
		t.Fatalf("대상이 쥔 카드: %+v %v", out.Result, err)
	}
	if n := countRows(t, f.st, `SELECT count(*) FROM claim WHERE item_id = 'k-target' AND released_at IS NULL`); n != 1 {
		t.Fatalf("대상의 선점을 풀었다(%d)", n)
	}
	_, err = f.hand(ctx(), far, "cc-f", "", handCard(t, f.st, "k-third"))
	asConflict(t, "제3자가 쥔 카드", err, CodeHeldByOther)
	c = handCard(t, f.st, "k-third")
	c.Release = &HandoffRelease{Holder: sub, Since: liveClaimAt(t, f.st, "p", "k-third").At}
	if out, err = f.hand(ctx(), far, "cc-f", "", c); err != nil || out.Result.Cards[0].Released == nil {
		t.Fatalf("제3자 쥠을 풀고 넘김: %+v %v", out.Result, err)
	}
}

// 받을 대상(B3): 없는 세션 404, cc 바뀜 409 target_changed, 받는 계정 밖 · 받는 계정 없음 · 범위 밖 · 조정 대화 아님 · 닫힌 세션 · 철회된
// 기기 409 target_unfit(current 에 사유), 조용함 409 target_gone. 어느 거절도 원장에 안 쓴다.
func TestHandoffJudgesTheTarget(t *testing.T) {
	f := newAckFixture(t)
	proj, far := f.id["proj"], f.id["far"]
	if err := f.st.UpsertMachine(ctx(), model.Machine{ID: "m3", Hostname: "m3"}); err != nil {
		t.Fatal(err)
	}
	rawExec(t, f.st, `UPDATE machine SET account_id = 'alice' WHERE id = 'm3'`)
	f.coord(t, "alice", "p", "m3", "cc-al", strp(""))
	no := false
	worker := f.launchWorker(t, "wk", "p", "cc-wk", model.HarnessClaude, &no)
	f.card(t, "t1", proj, true)
	f.card(t, "t-nobody", "", true)
	// 알림 받는 계정은 만든 계정(만든 이 · 만든 세션의 계정)과 쥔 세션의 계정이다 - 둘 다 비면 넘겨도 아무도 안 깨운다.
	rawExec(t, f.st, `UPDATE item SET created_by = NULL, created_session = NULL WHERE project = 'p' AND id = 't-nobody'`)
	for _, s := range []string{proj, far, f.id["alice"], f.id["qq"], worker} {
		f.beat(t, s)
	}
	print := handPrint(t, f.st)
	c := handCard(t, f.st, "t1")

	_, err := f.hand(ctx(), "s-nope", "cc-x", "", c)
	var nf *store.NotFoundError
	if !errors.As(err, &nf) || nf.Kind != store.NFSession {
		t.Fatalf("없는 대상 = %v, 404(세션)여야 한다", err)
	}
	_, err = f.hand(ctx(), far, "cc-f-old-xyz", "", c)
	// 글은 두 cc 를 다 적는다 - 앞 8자만이면 /clear 짝(앞이 같은 두 대화)이 같은 글로 보인다
	if ce := asConflict(t, "화면이 본 cc 와 지금 cc 가 다르다", err, CodeTargetChanged); !strings.Contains(ce.Reason, "화면 cc-f-old-xyz, 지금 cc-f ") {
		t.Fatalf("target_changed 글 %q", ce.Reason)
	}
	unfit := func(what, to, cc string, card HandoffCard, why judge.FitWhy) {
		t.Helper()
		_, err := f.hand(ctx(), to, cc, "", card)
		code := CodeTargetUnfit
		if why == judge.FitTargetGone {
			code = CodeTargetGone
		}
		ce := asConflict(t, what, err, code)
		if cur, ok := ce.Current.(handoffNow); !ok || len(cur.Cards) != 1 || cur.Cards[0].Why != why {
			t.Fatalf("%s: current %+v, 사유 %s 여야 한다", what, ce.Current, why)
		}
	}
	unfit("받는 계정 밖", f.id["alice"], "cc-al", c, judge.FitNotRecipient)
	unfit("범위 밖 프로젝트의 세션", f.id["qq"], "cc-q", c, judge.FitOutOfScope)
	unfit("무인 작업자", worker, "cc-wk", c, judge.FitNotCoordinator)
	unfit("받는 계정 없음", far, "cc-f", handCard(t, f.st, "t-nobody"), judge.FitNoRecipient)
	rawExec(t, f.st, `UPDATE session SET state = 'done' WHERE id = '`+far+`'`)
	unfit("닫힌 세션", far, "cc-f", c, judge.FitOutOfBounds)
	rawExec(t, f.st, `UPDATE session SET state = 'active' WHERE id = '`+far+`'`,
		`UPDATE machine SET revoked_at = '2026-01-01T00:00:00.000000Z' WHERE id = 'm2'`)
	unfit("철회된 기기", far, "cc-f", c, judge.FitOutOfBounds)
	rawExec(t, f.st, `UPDATE machine SET revoked_at = NULL WHERE id = 'm2'`)
	f.clk.add(judge.AskerGrace)
	unfit("조용한 대상", far, "cc-f", c, judge.FitTargetGone)
	if got := handPrint(t, f.st); got != print {
		t.Fatalf("대상 거절이 썼다: %v → %v", print, got)
	}
}

// 묶어 넘기기는 원자다: 셋 가운데 한 장이 어긋나면 전부 409(첫 거절 코드, current 에 장마다의 지금 값)이고 기록 · 노트 · 알림 · 멱등 행이
// 0 이다. 고치면 셋이 한 번에 넘어간다.
func TestHandoffBatchIsAtomic(t *testing.T) {
	f := newAckFixture(t)
	proj, far := f.id["proj"], f.id["far"]
	ids := []string{"b1", "b2", "b3"}
	for _, id := range ids {
		f.card(t, id, proj, true)
	}
	f.beat(t, proj)
	f.beat(t, far)
	cards := []HandoffCard{handCard(t, f.st, "b1"), handCard(t, f.st, "b2"), handCard(t, f.st, "b3")}
	cards[1].ExpectedMark++
	print := handPrint(t, f.st)
	_, err := f.hand(ctx(), far, "cc-f", "k-batch", cards...)
	ce := asConflict(t, "한 장이 어긋난 묶음", err, CodeReceiverChanged)
	cur, ok := ce.Current.(handoffNow)
	if !ok || len(cur.Cards) != 3 || cur.Cards[0].Result != "ok" || cur.Cards[1].Result != CodeReceiverChanged || cur.Cards[2].Result != "ok" {
		t.Fatalf("current %+v", ce.Current)
	}
	if got := handPrint(t, f.st); got != print {
		t.Fatalf("거절된 묶음이 썼다: %v → %v", print, got)
	}
	cards[1].ExpectedMark--
	out, err := f.hand(ctx(), far, "cc-f", "k-batch", cards...)
	if err != nil {
		t.Fatal(err)
	}
	for i, r := range out.Result.Cards {
		if r.Result != string(judge.HandoffHanded) || r.Item != ids[i] || handoffEvents(t, f.st, ids[i]) != 1 {
			t.Fatalf("카드 %d: %+v", i, r)
		}
	}
}

// 멱등(B1): 같은 키는 첫 응답을 재생한다(노트 · 기록 하나). 재생 앞에 카드마다 지금 주체로 다시 잰다 - 담당자가 바뀌어 사람 동작 인가를
// 잃었으면 403, 풀었던 쥠의 회수 인가를 잃었으면(강등) 403 이다. 409 는 남기지 않는다 - 낡은 세대로 거절된 키를 고쳐 다시 보내면 선다. 첫
// 처리에서도 풀 쥠은 회수 인가를 지난다(남의 계정 쥠은 403, 쓰기 0).
func TestHandoffReplayReauthorizesEveryCard(t *testing.T) {
	f := newAckFixture(t)
	proj, far := f.id["proj"], f.id["far"]
	rawExec(t, f.st, `INSERT INTO web_session(id_hash, account_id, created_at, expires_at, last_seen_at)
		VALUES ('ws-a', 'alice', '2026-01-01T00:00:00.000000Z', '2099-01-01T00:00:00.000000Z', '2026-01-01T00:00:00.000000Z')`)
	alice := auth.WithPrincipal(context.Background(), auth.Principal{Kind: auth.KindWeb, AccountID: "alice", Role: auth.RoleMember,
		WebSession: "ws-a"})
	assign := func(item, to string) {
		rawExec(t, f.st, `UPDATE item SET assignee = '`+to+`' WHERE project = 'p' AND id = '`+item+`'`)
	}
	for _, id := range []string{"i1", "i2", "i3", "i4"} {
		f.card(t, id, proj, true)
		assign(id, "alice")
	}
	f.beat(t, proj)
	f.beat(t, far)

	c := handCard(t, f.st, "i1")
	first, err := f.hand(alice, far, "cc-f", "k1", c)
	if err != nil || first.Replayed {
		t.Fatalf("첫 처리: %v %v", first.Replayed, err)
	}
	again, err := f.hand(alice, far, "cc-f", "k1", c)
	if err != nil || !again.Replayed || string(again.Body) != string(first.Body) || handoffEvents(t, f.st, "i1") != 1 ||
		countRows(t, f.st, `SELECT count(*) FROM judgment_link WHERE target_id = 'i1'`) != 1 {
		t.Fatalf("같은 키 재생: %v %v", again.Replayed, err)
	}
	assign("i1", "owner")
	var forbidden *HumanActForbiddenError
	if _, err := f.hand(alice, far, "cc-f", "k1", c); !errors.As(err, &forbidden) {
		t.Fatalf("담당자를 잃은 뒤 같은 키 = %v, 403 이어야 한다", err)
	}
	assign("i1", "alice")
	if out, err := f.hand(alice, far, "cc-f", "k2", handCard(t, f.st, "i1")); err != nil ||
		out.Result.Cards[0].Result != string(judge.HandoffUnchanged) {
		t.Fatalf("새 키 · 이미 넘김: %+v %v", out.Result, err)
	}

	stale := handCard(t, f.st, "i2")
	stale.ExpectedMark += 1000
	_, err = f.hand(alice, far, "cc-f", "k3", stale)
	asConflict(t, "낡은 세대", err, CodeReceiverChanged)
	if out, err := f.hand(alice, far, "cc-f", "k3", handCard(t, f.st, "i2")); err != nil || out.Replayed ||
		out.Result.Cards[0].Result != string(judge.HandoffHanded) {
		t.Fatalf("409 뒤 고친 같은 키: %+v %v", out, err)
	}

	// 풀 쥠의 회수 인가: 구성원 alice 는 소유자 계정 세션의 쥠을 못 푼다(첫 처리 - 쓰기 0). 관리자면 풀고, 강등 뒤 같은 키는 403.
	f.pick(t, proj, "i3")
	f.pick(t, proj, "i4")
	f.beat(t, far)
	release := func(item string) HandoffCard {
		c := handCard(t, f.st, item)
		c.Release = &HandoffRelease{Holder: proj, Since: liveClaimAt(t, f.st, "p", item).At}
		return c
	}
	print := handPrint(t, f.st)
	var reclaimForbidden *ReclaimForbiddenError
	if _, err := f.hand(alice, far, "cc-f", "k4", release("i3")); !errors.As(err, &reclaimForbidden) {
		t.Fatalf("구성원이 남의 계정 쥠을 풀기 = %v, 403(회수 인가)이어야 한다", err)
	}
	if got := handPrint(t, f.st); got != print {
		t.Fatalf("403 이 썼다: %v → %v", print, got)
	}
	rawExec(t, f.st, `UPDATE account SET role = 'admin' WHERE id = 'alice'`)
	admin := auth.WithPrincipal(context.Background(), auth.Principal{Kind: auth.KindWeb, AccountID: "alice", Role: auth.RoleAdmin,
		WebSession: "ws-a"})
	r4 := release("i4")
	if out, err := f.hand(admin, far, "cc-f", "k5", r4); err != nil || out.Result.Cards[0].ReleasedHolder != proj {
		t.Fatalf("관리자가 풀고 넘김: %+v %v", out.Result, err)
	}
	rawExec(t, f.st, `UPDATE account SET role = 'member' WHERE id = 'alice'`)
	if _, err := f.hand(alice, far, "cc-f", "k5", r4); !errors.As(err, &reclaimForbidden) {
		t.Fatalf("강등 뒤 풀기를 실었던 같은 키 = %v, 403(회수 재인가)이어야 한다", err)
	}
}

// pick 대기열(B4): 받을 세션이 없거나(none) 조용한(quiet) 차례의 답을 pick 한 조정 대화가 맡는다 - 같은 Tx 에서 넘기기 기록(via pick)을
// 남긴다. 무인 작업자는 띄운 조정 대화로 접고(그 대화가 조용하면 409 asker_unfit), 조정 대화가 없으면 409 asker_unfit(선점 · 기록 0, 실패
// 계측 하나). 옛 기록 차례는 기록하지 않는다.
func TestPickQueueRecordsTheNewReceiver(t *testing.T) {
	f := newAckFixture(t)
	proj, far := f.id["proj"], f.id["far"]
	no := false
	worker := f.launchWorker(t, "wk", "p", "cc-wk", model.HarnessClaude, &no)
	for _, id := range []string{"q-none", "q-unfit", "q-disp", "q-disp2"} {
		f.card(t, id, "", true)
	}
	rawExec(t, f.st, `UPDATE item SET dispatched_by = '`+proj+`' WHERE project = 'p' AND id IN ('q-disp', 'q-disp2')`)
	f.card(t, "q-quiet", proj, true)
	f.card(t, "q-legacy", proj, true)
	legacyTurn(t, f.st, "p", "q-legacy")
	f.beat(t, far)
	f.beat(t, worker)

	viaOf := func(item string) (via, session, cc string) {
		t.Helper()
		if err := f.st.DB().QueryRow(`SELECT payload::jsonb->>'via', coalesce(session_id, ''), payload::jsonb->'asker'->>'cc' FROM event
			WHERE kind = 'item.asker_handoff' AND payload::jsonb->>'item' = $1`, item).Scan(&via, &session, &cc); err != nil {
			t.Fatalf("%s 의 넘기기 기록: %v", item, err)
		}
		return via, session, cc
	}
	f.pick(t, far, "q-none")
	if via, sess, cc := viaOf("q-none"); via != judge.HandedPick || sess != far || cc != "cc-f" {
		t.Fatalf("none 차례의 대기열 기록 via %q session %q cc %q", via, sess, cc)
	}
	if open := openTurnOf(t, f.st, "q-none"); open.Handed != judge.HandedPick || open.Asked.Asker == nil || open.Asked.Asker.CC != "cc-f" {
		t.Fatalf("pick 뒤 물은 차례 %+v", open)
	}

	_, err := f.s.Pick(ctx(), PickInput{Project: "p", SessionID: worker, ItemID: "q-unfit"})
	var unfit *AskerUnfitError
	if !errors.As(err, &unfit) || unfit.Why != judge.FitNoCoordinator {
		t.Fatalf("조정 대화 없는 pick = %v, 409 asker_unfit 이어야 한다", err)
	}
	if got := f.ledgerOf(t, "q-unfit"); got.claims != 0 || got.claimEv != 0 || handoffEvents(t, f.st, "q-unfit") != 0 ||
		countRows(t, f.st, `SELECT count(*) FROM event WHERE kind = 'item.claim.fail' AND payload::jsonb->>'item' = 'q-unfit'
			AND payload::jsonb->>'cause' = 'asker-unfit'`) != 1 {
		t.Fatalf("asker_unfit 의 자국 %+v", got)
	}

	f.beat(t, proj)
	f.pick(t, worker, "q-disp")
	if via, sess, cc := viaOf("q-disp"); via != judge.HandedPick || sess != worker || cc != "cc-p" {
		t.Fatalf("무인 작업자의 대기열 기록 via %q session %q cc %q - 띄운 조정 대화로 접어야 한다", via, sess, cc)
	}

	f.clk.add(judge.AskerGrace)
	f.beat(t, far)
	f.beat(t, worker)
	if _, err := f.s.Pick(ctx(), PickInput{Project: "p", SessionID: worker, ItemID: "q-disp2"}); !errors.As(err, &unfit) ||
		unfit.Why != judge.FitTargetGone {
		t.Fatalf("띄운 조정 대화가 조용한 작업자의 pick = %v, 409 asker_unfit(target_gone)이어야 한다", err)
	}
	f.pick(t, far, "q-quiet")
	if via, _, cc := viaOf("q-quiet"); via != judge.HandedPick || cc != "cc-f" {
		t.Fatalf("조용한 차례의 대기열 기록 via %q cc %q", via, cc)
	}
	f.pick(t, far, "q-legacy")
	if n := handoffEvents(t, f.st, "q-legacy"); n != 0 {
		t.Fatalf("옛 기록 차례에 넘기기 기록 %d", n)
	}
}

// 다시 태우기 서버 쪽(Fable): 막혔던 보고의 세대(mark)를 실은 finish 는 그 사이 넘겨졌으면 409 receiver_changed(쓰기 0) - 받는 대화가 조용해져
// 관문이 열려도 옛 보고로 닫지 않는다. 넘겨준 옛 물은 대화의 finish 는 409 handed_off(current 에 새 세대)이고, 되넘기면 같은 요청이 선다.
func TestFinishExpectMarkRefusesAHandedTurn(t *testing.T) {
	f := newAckFixture(t)
	proj, far, sub := f.id["proj"], f.id["far"], f.id["sub"]
	f.card(t, "r1", proj, true)
	for _, s := range []string{proj, far, sub} {
		f.beat(t, s)
	}
	m0 := openTurnOf(t, f.st, "r1")
	_, err := f.s.Finish(ctx(), FinishInput{Project: "p", SessionID: far, ItemID: "r1", Outcome: model.ItemDone, Title: "t", Body: "끝"})
	if ao := asAskerOnly(t, "남의 finish", err); ao.Code() != CodeAskerOnly || ao.Mark != m0.Mark || ao.Turn != m0.Turn {
		t.Fatalf("거절 %+v", ao)
	}
	if _, err := f.hand(ctx(), sub, "cc-s", "", handCard(t, f.st, "r1")); err != nil {
		t.Fatal(err)
	}
	f.clk.add(judge.AskerGrace) // 받는 대화가 조용해져 관문은 열린다 - 세대 조건이 막는다
	f.beat(t, far)
	print := handPrint(t, f.st)
	_, err = f.s.Finish(ctx(), FinishInput{Project: "p", SessionID: far, ItemID: "r1", Outcome: model.ItemDone, Title: "t", Body: "끝",
		ExpectTurn: m0.Turn, ExpectMark: m0.Mark})
	var rc *ReceiverChangedError
	if !errors.As(err, &rc) || rc.Expect != m0.Mark {
		t.Fatalf("넘긴 뒤 옛 세대의 finish = %v, 409 receiver_changed 여야 한다", err)
	}
	if got := handPrint(t, f.st); got != print {
		t.Fatalf("receiver_changed 가 썼다: %v → %v", print, got)
	}
	f.beat(t, proj)
	f.beat(t, sub)
	_, err = f.s.Finish(ctx(), FinishInput{Project: "p", SessionID: proj, ItemID: "r1", Outcome: model.ItemDone, Title: "t", Body: "끝"})
	m1 := openTurnOf(t, f.st, "r1").Mark
	if ao := handedOff(t, "넘겨준 물은 대화의 finish", err); ao.Mark != m1 || m1 == m0.Mark {
		t.Fatalf("handed_off 의 세대 %d(want %d)", ao.Mark, m1)
	}
	if _, err := f.hand(ctx(), proj, "cc-p", "", handCard(t, f.st, "r1")); err != nil {
		t.Fatal(err)
	}
	f.finish(t, proj, "r1")
}

// 경합(잠금 대기 끼움): 넘기기가 잠금을 기다리는 사이 다른 넘기기 · 물은 대화의 차례 끝내기가 커밋되면 넘기기는 그 뒤 값으로 판정한다(409
// receiver_changed · not_asked_turn, 쓰기 0). 시계는 잠금 뒤에 읽는다 - 기다리는 사이 대상의 유예가 끝나면 target_gone 이다.
func TestHandoffJudgesAfterTheWriteLock(t *testing.T) {
	f := newAckFixture(t)
	proj, far, sub := f.id["proj"], f.id["far"], f.id["sub"]
	for _, id := range []string{"w-hand", "w-close", "w-grace"} {
		f.card(t, id, proj, true)
	}
	for _, s := range []string{proj, far, sub} {
		f.beat(t, s)
	}
	race := func(item string, inLock func(*store.Tx) error) error {
		t.Helper()
		c := handCard(t, f.st, item)
		held, release := make(chan struct{}), make(chan struct{})
		holder := make(chan error, 1)
		go func() {
			holder <- f.st.Tx(context.Background(), func(tx *store.Tx) error {
				close(held)
				<-release
				return inLock(tx)
			})
		}()
		<-held
		done := make(chan error, 1)
		go func() {
			_, err := f.hand(ctx(), far, "cc-f", "", c)
			done <- err
		}()
		waitLockWaiter(t, f.st)
		close(release)
		if err := <-holder; err != nil {
			t.Fatal(err)
		}
		return <-done
	}
	err := race("w-hand", func(tx *store.Tx) error {
		open, err := tx.AskedTurn("p", "w-hand")
		if err != nil {
			return err
		}
		_, err = tx.HandAsker(store.HandoffWrite{Project: "p", Item: "w-hand", From: open,
			To: judge.CardSession{ID: sub, Machine: "m", CC: "cc-s"}, Via: judge.HandedBoard})
		return err
	})
	asConflict(t, "잠금을 기다리는 사이 다른 넘기기", err, CodeReceiverChanged)
	err = race("w-close", func(tx *store.Tx) error {
		return tx.SetLabels("p", "w-close", proj, store.LabelWrite{Labels: []string{}}) // 사람 상태를 떼면 차례가 끝난다(EndsAskedTurn)
	})
	asConflict(t, "잠금을 기다리는 사이 물은 대화가 차례를 끝냄", err, CodeNotAskedTurn)
	err = race("w-grace", func(*store.Tx) error {
		f.clk.add(judge.AskerGrace)
		return nil
	})
	asConflict(t, "잠금을 기다리는 사이 대상의 유예가 끝남", err, CodeTargetGone)
	if n := handoffEvents(t, f.st, "w-close") + handoffEvents(t, f.st, "w-grace"); n != 0 {
		t.Fatalf("거절된 넘기기의 기록 %d", n)
	}
}

// 넘기면 계획기가 따른다(B2): 물은 대화(sb2)에 박힌 시도의 임대는 넘기기 Tx 가 끝내고(expired/reassigned - 알림은 그대로 산다), 다음
// 계획이 받을 대화(sb1)로 새 시도를 연다. 기기 시도 목록에서 새 시도는 받을 대화(sb1/ccb1)에 박히고, 넘긴 뒤 옛 대화의 늦은 보고는
// stale 이라 행을 바꾸지 않는다.
func TestPlannerFollowsTheHandoff(t *testing.T) {
	f := newPlanFixture(t)
	f.put(t, planRun1, 0, 0, 1, map[string]int64{f.sb1: 1, f.sb2: 1})
	f.settle()
	markLaunched(t, f.st, f.sb1)
	markLaunched(t, f.st, f.sb2)
	ask(t, f.st, "p", "d", f.sb2, "alice")
	alice := ledger(asAccount("alice", auth.RoleMember))
	if _, err := actResult(f.s.HumanAct(alice, choose("d", "A", f.seen(t, "d")))); err != nil {
		t.Fatal(err)
	}
	n := f.lastNotification(t)
	f.settle()
	if got, want := f.attempts(t, n), []string{"1/1/sb2/1//"}; !slices.Equal(got, want) {
		t.Fatalf("넘기기 앞 시도 %v, want %v", got, want)
	}
	old, lease, gen := f.attemptID(t, n, 1, f.sb2)

	if err := f.s.Beat(ctx(), f.sb1, model.SignalPrompt, nil); err != nil {
		t.Fatal(err)
	}
	out, err := f.s.Handoff(alice, HandoffInput{To: HandoffTo{Session: f.sb1, CC: "ccb1"}, Cards: []HandoffCard{handCard(t, f.st, "d")}})
	if err != nil {
		t.Fatal(err)
	}
	if r := out.Result.Cards[0]; r.Result != string(judge.HandoffHanded) {
		t.Fatalf("넘기기 %+v", r)
	}
	if got, want := f.attempts(t, n), []string{"1/1/sb2/1/expired/reassigned"}; !slices.Equal(got, want) {
		t.Fatalf("넘긴 Tx 뒤 옛 시도 %v, want %v", got, want)
	}
	if got := f.deviceAttempts(t, n); len(got) != 0 {
		t.Fatalf("넘긴 커밋 뒤 계획 앞의 기기 시도 목록 %v - 옛 대화 고정 임대는 0건이어야 한다", got)
	}
	f.settle()
	got := f.attempts(t, n)
	if len(got) != 2 || got[0] != "1/1/sb2/1/expired/reassigned" || !strings.HasPrefix(got[1], "1/1/sb1/") || !strings.HasSuffix(got[1], "//") {
		t.Fatalf("넘긴 뒤 계획 %v - 받을 대화(sb1)의 새 시도가 열려야 한다", got)
	}
	if mine := f.deviceAttempts(t, n); !slices.Equal(mine, []string{"sb1/ccb1"}) {
		t.Fatalf("기기 시도 목록의 알림 %d = %v, want [sb1/ccb1]", n, f.deviceAttempts(t, n))
	}
	if rs := f.report(t, n, gen, model.AttemptReportItem{ID: old, Gen: gen, Lease: lease, Outcome: model.OutcomeDelivered}); !slices.Equal(rs,
		[]string{model.ReportStale}) {
		t.Fatalf("넘긴 뒤 옛 대화의 늦은 보고 %v, want [stale]", rs)
	}
	if got := f.attempts(t, n); got[0] != "1/1/sb2/1/expired/reassigned" {
		t.Fatalf("stale 보고가 옛 시도를 바꿨다: %v", got)
	}
}

// deviceAttempts 는 bob 기기의 시도 목록(GET)에서 알림 n 의 시도마다 「세션 이름/cc」 다.
func (f *planFixture) deviceAttempts(t *testing.T, n int64) []string {
	t.Helper()
	page, err := f.s.DeviceAttempts(ledger(bobDevice()), DeviceAttemptsAsk{Agent: planAgent, Gen: 1})
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, a := range page.Attempts {
		if a.Notification == n {
			out = append(out, f.names[a.Session]+"/"+a.CC)
		}
	}
	return out
}

// 같은 세션 행 · 새 cc 로 넘기기(/clear 전후): 시도에 박힌 옛 cc 는 넘겨받은 대화가 아니라 넘기기 Tx 가 끝내고(세션 id 로 맞대지 않는다),
// 그 세션의 새 관측 뒤 계획은 같은 id 를 새 cc 로 다시 임대한다(lease + 1). 옛 임대의 늦은 보고는 stale 이다.
func TestHandoffAcrossClearEndsTheOldCC(t *testing.T) {
	f := newPlanFixture(t)
	f.put(t, planRun1, 0, 0, 1, map[string]int64{f.sb1: 1, f.sb2: 1})
	f.settle()
	markLaunched(t, f.st, f.sb2)
	ask(t, f.st, "p", "d", f.sb2, "alice")
	alice := ledger(asAccount("alice", auth.RoleMember))
	if _, err := actResult(f.s.HumanAct(alice, choose("d", "A", f.seen(t, "d")))); err != nil {
		t.Fatal(err)
	}
	n := f.lastNotification(t)
	f.settle()
	old, lease, gen := f.attemptID(t, n, 1, f.sb2)
	if _, err := f.st.Rekey(ctx(), f.sb2, "ccb2-new"); err != nil {
		t.Fatal(err)
	}
	markLaunched(t, f.st, f.sb2) // /clear 의 SessionStart 가 새 cc 의 띄움 관측을 남긴다(자격은 그 cc 의 관측으로 잰다)
	if err := f.s.Beat(ctx(), f.sb2, model.SignalPrompt, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.Handoff(alice, HandoffInput{To: HandoffTo{Session: f.sb2, CC: "ccb2-new"},
		Cards: []HandoffCard{handCard(t, f.st, "d")}}); err != nil {
		t.Fatal(err)
	}
	if got, want := f.attempts(t, n), []string{"1/1/sb2/1/expired/reassigned"}; !slices.Equal(got, want) {
		t.Fatalf("새 cc 로 넘긴 Tx 뒤 옛 cc 시도 %v, want %v", got, want)
	}
	// 끝난 시도의 재임대는 지금처럼 그 뒤의 새 실제 관측을 기다린다(judge.canRelet) - 같은 회차 · 같은 세션 행이라 새 행이 아니다.
	f.clk.add(time.Second)
	f.put(t, planRun1, 1, 0, 2, map[string]int64{f.sb1: 1, f.sb2: 2})
	f.settle()
	if got, want := f.attempts(t, n), []string{"1/1/sb2/2//"}; !slices.Equal(got, want) {
		t.Fatalf("새 관측 뒤 시도 %v, want %v(같은 id 재임대 lease 2)", got, want)
	}
	if got := f.deviceAttempts(t, n); !slices.Equal(got, []string{"sb2/ccb2-new"}) {
		t.Fatalf("새 cc 로 넘긴 뒤 기기 시도 %v, want [sb2/ccb2-new]", got)
	}
	if rs := f.report(t, n, gen, model.AttemptReportItem{ID: old, Gen: gen, Lease: lease, Outcome: model.OutcomeDelivered}); !slices.Equal(rs,
		[]string{model.ReportStale}) {
		t.Fatalf("옛 cc 임대의 늦은 보고 %v, want [stale]", rs)
	}
}

// 멱등의 두 끝(B1): 같은 키는 재기동한 서버(메모리 없는 새 Service)에서도 첫 응답을 재생한다(쓰기 0). 잠금을 안 거친 같은 키의 기록이
// 「기록 없음」을 본 뒤 · 첫 응답을 남기기 전에 들어오면 그 시도는 되감기고(넘기기 기록 · 노트 0) 승자 기록의 재생이다 - 500 이 아니다.
func TestHandoffReplaysAcrossRestartAndTheKeyRace(t *testing.T) {
	f := newAckFixture(t)
	proj, far := f.id["proj"], f.id["far"]
	f.card(t, "i1", proj, true)
	f.card(t, "i2", proj, true)
	f.beat(t, proj)
	f.beat(t, far)
	c1 := handCard(t, f.st, "i1")
	first, err := f.hand(ctx(), far, "cc-f", "k-restart", c1)
	if err != nil {
		t.Fatal(err)
	}
	print := handPrint(t, f.st)
	s2 := New(f.st, slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)), WithClock(f.clk.now))
	again, err := s2.Handoff(ctx(), HandoffInput{To: HandoffTo{Session: far, CC: "cc-f"}, Cards: []HandoffCard{c1}, Idem: recoverIdem("k-restart")})
	if err != nil || !again.Replayed || string(again.Body) != string(first.Body) {
		t.Fatalf("재기동 뒤 같은 키 = %+v %v, 첫 응답의 재생이어야 한다", again, err)
	}
	if got := handPrint(t, f.st); got != print {
		t.Fatalf("재기동 뒤 재생이 썼다: %v → %v", print, got)
	}

	winner := `{"winner":true}`
	f.s.beforeIdemPut = func(attempt int) {
		if attempt == 0 {
			rawExec(t, f.st, `INSERT INTO idempotency(key, fingerprint, status, ctype, body, at)
				VALUES ('k-race', 'fp-k-race', 200, 'application/json', '`+winner+`', '`+time.Now().UTC().Format("2006-01-02T15:04:05.000000Z")+`')`)
		}
	}
	out, err := f.hand(ctx(), far, "cc-f", "k-race", handCard(t, f.st, "i2"))
	f.s.beforeIdemPut = nil
	if err != nil || !out.Replayed || string(out.Body) != winner {
		t.Fatalf("잠금 밖에서 끼운 같은 키 = %+v %v, 승자 기록의 재생이어야 한다", out, err)
	}
	if n := handoffEvents(t, f.st, "i2"); n != 0 || openTurnOf(t, f.st, "i2").Handed != "" {
		t.Fatalf("되감긴 넘기기가 남았다: 기록 %d", n)
	}
	if got := handPrint(t, f.st); got[0] != print[0] || got[1] != print[1] || got[2] != print[2] || got[3] != print[3] || got[4] != print[4] ||
		got[5] != print[5] {
		t.Fatalf("되감긴 넘기기가 원장을 바꿨다: %v → %v", print, got)
	}
}

// 섞인 판(I1): 0.103 CLI 의 다시 태우기는 세대(expect_mark) 없이 차례(expect_turn)만 싣는다. 그 차례가 넘겨졌으면 받는 대화가 살아 있든
// 조용해져 관문이 열렸든 409 turn_changed(Unmarked - 0.103 이 인계로 다루는 코드)이고 카드는 열린 채다. 넘기기가 없는 차례의 같은 묶음은
// 그대로 지난다(0.103 동작).
func TestFinishTurnOnlyBundleIsHandedOverAfterAHandoff(t *testing.T) {
	f := newAckFixture(t)
	proj, far, sub := f.id["proj"], f.id["far"], f.id["sub"]
	f.card(t, "i1", proj, true)
	f.card(t, "i1-plain", proj, true)
	for _, s := range []string{proj, far, sub} {
		f.beat(t, s)
	}
	m0 := openTurnOf(t, f.st, "i1")
	if _, err := f.hand(ctx(), sub, "cc-s", "", handCard(t, f.st, "i1")); err != nil {
		t.Fatal(err)
	}
	bundle := func(sess, item string, turn int64) error {
		_, err := f.s.Finish(ctx(), FinishInput{Project: "p", SessionID: sess, ItemID: item, Outcome: model.ItemDone, Title: "t", Body: "끝",
			ExpectTurn: turn})
		return err
	}
	refused := func(what string, err error) {
		t.Helper()
		var tc *TurnChangedError
		if !errors.As(err, &tc) || !tc.Unmarked || tc.Expect != m0.Turn {
			t.Fatalf("%s: %v - 409 turn_changed(세대 없는 묶음)여야 한다", what, err)
		}
		if !strings.Contains(tc.Guidance(), "의 receiver.mark 를 expect_mark") {
			t.Fatalf("%s: 처방 %q", what, tc.Guidance())
		}
		if st := f.itemOf(t, "i1").State; st.Closed() {
			t.Fatalf("%s: 옛 묶음이 넘겨진 카드를 닫았다(%s)", what, st)
		}
	}
	unchanged := func(what string, print [9]int) {
		t.Helper()
		if got := handPrint(t, f.st); got != print {
			t.Fatalf("%s: 거절이 썼다: %v → %v", what, print, got)
		}
	}
	print := handPrint(t, f.st)
	refused("받는 대화가 살아 있을 때 0.103 묶음", bundle(far, "i1", m0.Turn))
	refused("옛 물은 대화의 0.103 묶음", bundle(proj, "i1", m0.Turn))
	unchanged("살아 있을 때", print)
	f.clk.add(judge.AskerGrace) // 받는 대화가 조용해져 관문은 열린다(대기열)
	f.beat(t, far)
	print = handPrint(t, f.st)
	refused("받는 대화가 조용해진 뒤 0.103 묶음", bundle(far, "i1", m0.Turn))
	unchanged("조용해진 뒤", print)
	f.beat(t, proj)
	if err := bundle(proj, "i1-plain", openTurnOf(t, f.st, "i1-plain").Turn); err != nil {
		t.Fatalf("넘기기 없는 차례의 0.103 묶음 = %v, 지나야 한다", err)
	}
}

// 계정 없는 대화(S1): 계정 있는 사람이 만든 「물은 세션 없음」 카드를 계정 없는 조정 대화가 pick 하면 받는 계정 층만 어긋난다 - 0.103 처럼
// 넘기기 기록 없이 집는다(asker_unfit 이 아니다). 물은 차례는 그대로 「없음」이다.
func TestAccountlessPickTakesTheQueueLikeBefore(t *testing.T) {
	f := newGateFixture(t)
	far := f.id["far"]
	f.card(t, "s1", "", true)
	rawExec(t, f.st, `UPDATE item SET created_by = 'owner' WHERE project = 'p' AND id = 's1'`) // 계정 있는 사람이 만든 카드(보드)
	f.beat(t, far)
	f.pick(t, far, "s1")
	if n := handoffEvents(t, f.st, "s1"); n != 0 {
		t.Fatalf("계정 없는 대화의 pick 이 넘기기 기록 %d 건을 남겼다", n)
	}
	if open := openTurnOf(t, f.st, "s1"); open.Handed != "" || open.Asked.Asker != nil {
		t.Fatalf("물은 차례가 바뀌었다 %+v", open)
	}
}

// 이미 받을 대화인 곳으로 남의 쥠만 풀며 넘기기(S7): 회수만 하고 넘기기 기록을 쓰지 않는다 - 세대(mark)가 그대로라 그 대화의 막힌 묶음이
// receiver_changed 로 인계되지 않는다. 결과는 released, 노트 없음, 회수 판단 하나.
func TestHandoffReleaseOnlyKeepsTheMark(t *testing.T) {
	f := newAckFixture(t)
	proj := f.id["proj"]
	no := false
	worker := f.launchWorker(t, "wk7", "p", "cc-wk7", model.HarnessClaude, &no)
	f.card(t, "s7", "", true)
	rawExec(t, f.st, `UPDATE item SET dispatched_by = '`+proj+`', created_by = 'owner' WHERE project = 'p' AND id = 's7'`)
	f.beat(t, proj)
	f.beat(t, worker)
	f.pick(t, worker, "s7") // 대기열: 받을 대화는 띄운 조정 대화(proj)로 접히고 쥠은 작업자 대화다
	if open := openTurnOf(t, f.st, "s7"); open.Asked.Asker == nil || open.Asked.Asker.CC != "cc-p" {
		t.Fatalf("전제: 받을 대화 %+v", open)
	}
	before, records := openTurnOf(t, f.st, "s7"), handoffEvents(t, f.st, "s7")
	c := handCard(t, f.st, "s7")
	c.Release = &HandoffRelease{Holder: worker, Since: liveClaimAt(t, f.st, "p", "s7").At}
	out, err := f.hand(ctx(), proj, "cc-p", "", c)
	if err != nil {
		t.Fatal(err)
	}
	r := out.Result.Cards[0]
	if r.Result != string(judge.HandoffReleased) || r.Note != nil || r.Released == nil || r.Mark != before.Mark {
		t.Fatalf("쥠만 푼 응답 %+v (앞 세대 %d)", r, before.Mark)
	}
	if after := openTurnOf(t, f.st, "s7"); after.Mark != before.Mark || after.Handed != before.Handed {
		t.Fatalf("세대가 바뀌었다 %+v → %+v", before, after)
	}
	if n := handoffEvents(t, f.st, "s7"); n != records {
		t.Fatalf("넘기기 기록 %d → %d - 쥠만 풀면 기록하지 않는다", records, n)
	}
	if n := countRows(t, f.st, `SELECT count(*) FROM claim WHERE item_id = 's7' AND released_at IS NULL`); n != 0 {
		t.Fatalf("살아 있는 선점 %d", n)
	}
	f.pick(t, proj, "s7")
}

// 같은 세션 행의 /clear 뒤 넘기기(대화 증명): 대화 A 가 선점을 쥔 채 물은 카드를, 행이 /clear 로 대화 B 가 된 뒤 사람이 B 로 넘겼다. 그
// 뒤 닿은 A 의 늦은 finish(밝힌 대화 A)는 409 handed_off 이고 선점 행 예외도 못 탄다 - 선점은 행에 남아 지금 대화 B 가 이어 쥔다. 대화를
// 밝히지 않은 finish(옛 클라이언트)도 A 의 것과 가를 수 없어 409 handed_off(unproven)다. 둘 다 쓰기 0 · 카드 열림이고, B 가 밝힌 finish 만
// 닫는다.
func TestHandoffToTheSameRowAfterClearRefusesTheOldConversation(t *testing.T) {
	f := newAckFixture(t)
	proj := f.id["proj"]
	f.card(t, "c1", proj, true)
	f.beat(t, proj)
	f.pick(t, proj, "c1")
	if _, err := f.st.Rekey(ctx(), proj, "cc-p2"); err != nil {
		t.Fatal(err)
	}
	markLaunched(t, f.st, proj) // /clear 의 SessionStart 가 새 cc 의 띄움 관측을 남긴다(자격은 그 cc 의 관측으로 잰다)
	f.beat(t, proj)
	out, err := f.hand(ctx(), proj, "cc-p2", "", handCard(t, f.st, "c1"))
	if err != nil {
		t.Fatal(err)
	}
	if r := out.Result.Cards[0]; r.Result != string(judge.HandoffHanded) || r.Released != nil {
		t.Fatalf("같은 행의 새 대화로 넘기기 %+v", r)
	}
	finish := func(cc string) error {
		_, err := f.s.Finish(ctx(), FinishInput{Project: "p", SessionID: proj, SessionCC: cc, ItemID: "c1", Outcome: model.ItemDone,
			Title: "t", Body: "끝"})
		return err
	}
	print := handPrint(t, f.st)
	if ao := handedOff(t, "/clear 전 대화의 늦은 finish", finish("cc-p")); ao.Unproven || ao.Asker.CC != "cc-p2" {
		t.Fatalf("거절 %+v", ao)
	}
	if ao := handedOff(t, "대화를 밝히지 않은 finish", finish("")); !ao.Unproven {
		t.Fatalf("거절 %+v", ao)
	}
	_, err = f.s.SetLabels(ctx(), LabelInput{Project: "p", SessionID: proj, SessionCC: "cc-p", ItemID: "c1", Add: []string{judge.StatusHumanDone}})
	handedOff(t, "/clear 전 대화의 늦은 꼬리표", err)
	if got := handPrint(t, f.st); got != print {
		t.Fatalf("거절이 썼다: %v → %v", print, got)
	}
	if n := countRows(t, f.st, `SELECT count(*) FROM item WHERE id = 'c1' AND state = 'claimed'`); n != 1 {
		t.Fatalf("거절 뒤 카드가 쥔 채 열려 있지 않다(%d)", n)
	}
	if err := finish("cc-p2"); err != nil {
		t.Fatalf("넘겨받은 대화 B 의 finish: %v", err)
	}
}

// 넘긴 뒤 옛 대화와 묶음 없는 옛 답(turn NULL): 그 답도 넘긴 차례의 답이라(judge.TurnBound - 수신함 몫 · 계획기와 같은 집합) 넘겨받은 대화 B 가
// 살아 있는 동안 옛 대화 A 의 손 확인은 409 handed_off(쓰기 0)이고, A 의 판단(일반 활동)도 그 답을 확인하지 않는다. B 의 손 확인만 선다.
func TestHandedTurnsNullAnswerStaysWithTheReceiver(t *testing.T) {
	f := newAckFixture(t)
	proj, far := f.id["proj"], f.id["far"]
	f.card(t, "r3", proj, true)
	f.beat(t, proj)
	f.beat(t, far)
	n := plantTurn(t, f.st, "r3", nil, "owner")
	if _, err := f.hand(ctx(), far, "cc-f", "", handCard(t, f.st, "r3")); err != nil {
		t.Fatal(err)
	}
	ack := func(c context.Context, sess string) error {
		_, err := f.s.AckNotification(c, NotifyAckInput{ID: n, SessionID: sess})
		return err
	}
	handedOff(t, "넘긴 뒤 옛 대화의 옛 답 손 확인", ack(ownerDevice(), proj))
	if got := markOf(t, f.st, n, "owner"); got != "open" {
		t.Fatalf("거절된 손 확인 뒤 %s", got)
	}
	if _, err := f.s.Note(ownerDevice(), NoteInput{Project: "p", SessionID: proj, Kind: model.JudgmentDecision, Title: "t", Body: "b",
		Links: []model.JudgmentLink{{TargetKind: "item", TargetID: "r3"}}}); err != nil {
		t.Fatal(err)
	}
	if got := markOf(t, f.st, n, "owner"); got != "open" {
		t.Fatalf("옛 대화의 판단이 넘긴 차례의 옛 답을 확인했다: %s", got)
	}
	if err := ack(farDevice(), far); err != nil {
		t.Fatalf("넘겨받은 대화의 손 확인: %v", err)
	}
	if acked, _ := targetOf(t, f.st, n, "owner"); acked != far {
		t.Fatalf("확인 세션 %q, want 넘겨받은 대화", acked)
	}
}

// 넘겨받은 대화 B 가 먼저 집은 뒤의 옛 대화 A 의 pick 도 넘긴 직후와 같은 409 handed_off(처방 그대로)다 - 점유 거절(claim_held)보다 넘기기를
// 먼저 알린다. 넘겨지지 않은 차례의 남이 쥔 카드는 지금처럼 claim_held 다.
func TestOldConversationsPickAfterTheReceiverHoldsIsHandedOff(t *testing.T) {
	f := newAckFixture(t)
	proj, far, sub := f.id["proj"], f.id["far"], f.id["sub"]
	f.card(t, "r7", proj, true)
	f.card(t, "r7-plain", proj, true)
	f.beat(t, proj)
	f.beat(t, far)
	if _, err := f.hand(ctx(), far, "cc-f", "", handCard(t, f.st, "r7")); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.Pick(farDevice(), PickInput{Project: "p", SessionID: far, ItemID: "r7"}); err != nil {
		t.Fatal(err)
	}
	_, err := f.s.Pick(ownerDevice(), PickInput{Project: "p", SessionID: proj, ItemID: "r7"})
	if ao := handedOff(t, "B 가 집은 뒤 A 의 pick", err); ao.Asker.CC != "cc-f" || !strings.Contains(ao.Guidance(), "판단(note)") {
		t.Fatalf("거절 %+v", ao)
	}
	if c := liveClaimAt(t, f.st, "p", "r7"); c.SessionID != far {
		t.Fatalf("거절 뒤 쥔 세션 %q, want 넘겨받은 대화", c.SessionID)
	}
	f.pick(t, proj, "r7-plain")
	_, err = f.s.Pick(ownerDevice(), PickInput{Project: "p", SessionID: sub, ItemID: "r7-plain"})
	var ao *AskerOnlyError
	if err == nil || errors.As(err, &ao) {
		t.Fatalf("넘겨지지 않은 차례의 남이 쥔 카드: %T %v - claim_held 여야 한다", err, err)
	}
}

// 제한 없는 사다리의 임대(cc 를 안 적은 시도)가 넘겨받을 대화 자신이면 넘기기 Tx 가 그 시도를 받을 대화의 cc 로 박는다 - 그 뒤 같은 세션 행이
// /clear 로 새 대화가 되어도 다음 계획 전의 기기 시도 목록이 그 임대를 새 대화의 cc 로 내주지 않는다(넘겨받지 않은 대화에 울리지 않는다).
func TestHandoffPinsTheUnpinnedLeaseToTheReceiver(t *testing.T) {
	f := newPlanFixture(t)
	f.put(t, planRun1, 0, 0, 1, map[string]int64{f.sb1: 1, f.sb2: 1})
	f.settle()
	markLaunched(t, f.st, f.sb1)
	alice := ledger(asAccount("alice", auth.RoleMember))
	if _, err := actResult(f.s.HumanAct(alice, choose("d", "A", f.seen(t, "d")))); err != nil {
		t.Fatal(err)
	}
	n := f.lastNotification(t)
	f.settle()
	if got := f.attempts(t, n); len(got) != 1 || !strings.HasPrefix(got[0], "1/1/sb1/") || !strings.HasSuffix(got[0], "//") {
		t.Fatalf("전제: 옛 기록 차례의 시도 %v", got)
	}
	if pinned := countRows(t, f.st, `SELECT count(*) FROM notification_attempt WHERE notification_id = $1 AND cc_session_id IS NOT NULL`,
		n); pinned != 0 {
		t.Fatalf("전제: 제한 없는 사다리의 시도는 cc 를 안 적는다(%d)", pinned)
	}
	if err := f.s.Beat(ctx(), f.sb1, model.SignalPrompt, nil); err != nil {
		t.Fatal(err)
	}
	out, err := f.s.Handoff(alice, HandoffInput{To: HandoffTo{Session: f.sb1, CC: "ccb1"}, Cards: []HandoffCard{handCard(t, f.st, "d")}})
	if err != nil {
		t.Fatal(err)
	}
	if r := out.Result.Cards[0]; r.Result != string(judge.HandoffHanded) {
		t.Fatalf("넘기기 %+v", r)
	}
	if got := f.attempts(t, n); len(got) != 1 || !strings.HasSuffix(got[0], "/1//") {
		t.Fatalf("받을 대화 자신의 임대는 끝나지 않고 lease 그대로다: %v", got)
	}
	if _, err := f.st.Rekey(ctx(), f.sb1, "ccb1-new"); err != nil {
		t.Fatal(err)
	}
	if got := f.deviceAttempts(t, n); !slices.Equal(got, []string{"sb1/ccb1"}) {
		t.Fatalf("/clear 뒤 계획 앞의 기기 시도 %v, want [sb1/ccb1] - 새 대화(ccb1-new)에 내주면 안 된다", got)
	}
}

// 대기열 사다리는 후속이 물려받은 띄운 대화를 안 쓴다: 직접 띄운 적 없고 물려받은 쌍만 있는 카드(물은 대화가 떠나 대기열에 든 차례)를 무인
// 작업자가 집으면, 물려받은 대화가 살아 있는 조정 대화여도 받을 대화가 없어 409 asker_unfit(no_coordinator) · 쓰기 0 이다 - 물려받은 쌍은 새
// 차례의 배달 주소일 뿐 이미 대기열에 있는 답을 누가 집을 수 있는지를 넓히지 않는다. 같은 카드를 그 조정 대화가 직접 띄우면 집는다(대조).
func TestPickQueueIgnoresTheInheritedDispatch(t *testing.T) {
	f := newAckFixture(t)
	proj := f.id["proj"]
	no := false
	worker := f.launchWorker(t, "wk", "p", "cc-wk", model.HarnessClaude, &no)
	for _, id := range []string{"q-inh", "q-own"} {
		f.card(t, id, "", true)
	}
	rawExec(t, f.st, `UPDATE item SET inherited_by = '`+proj+`', inherited_cc = 'cc-p' WHERE project = 'p' AND id IN ('q-inh', 'q-own')`,
		`UPDATE item SET dispatched_by = '`+proj+`', dispatched_cc = 'cc-p' WHERE project = 'p' AND id = 'q-own'`)
	f.beat(t, proj)
	f.beat(t, worker)
	if open := openTurnOf(t, f.st, "q-inh"); open.Turn <= 0 || !open.Asked.Only || open.Asked.Asker != nil {
		t.Fatalf("전제: 받을 대화 없는 열린 차례(대기열)가 아니다: %+v", open)
	}
	_, err := f.s.Pick(ctx(), PickInput{Project: "p", SessionID: worker, ItemID: "q-inh"})
	var unfit *AskerUnfitError
	if !errors.As(err, &unfit) || unfit.Why != judge.FitNoCoordinator {
		t.Fatalf("물려받은 쌍만 있는 카드의 작업자 pick = %v, 409 asker_unfit(no_coordinator)이어야 한다", err)
	}
	if got := f.ledgerOf(t, "q-inh"); got.claims != 0 || got.claimEv != 0 || handoffEvents(t, f.st, "q-inh") != 0 {
		t.Fatalf("거절한 pick 의 자국 %+v · 넘기기 %d", got, handoffEvents(t, f.st, "q-inh"))
	}
	f.pick(t, worker, "q-own")
	if n := handoffEvents(t, f.st, "q-own"); n != 1 {
		t.Fatalf("직접 띄운 카드의 작업자 pick 넘기기 기록 %d, want 1(띄운 조정 대화로 접는다)", n)
	}
}
