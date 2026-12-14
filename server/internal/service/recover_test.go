package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/nulesc"
	"github.com/kweiza/flightdeck/internal/store"
	"github.com/kweiza/flightdeck/internal/store/pg"
)

// 서버 보드의 회수 셋(Reclaim · ReleaseLane · DropItem)의 본 상태 대조 · 업무 트랜잭션 멱등을 원장으로 잰다. 판정 자체(회수 판정 ·
// 판단 본문)는 reclaim_test · landing_test 가 REST · CLI 입구(ReclaimClaim · ReleaseLaneRow)로 잰다 - 같은 본체다.

func recoverIdem(key string) TxIdem {
	return TxIdem{Key: key, FP: "fp-" + key, ContentType: "application/json; charset=utf-8", TTL: time.Hour, Max: 64}
}

// ledgerPrint 는 회수가 닿는 원장 표의 행 수다 - 거절 · 재생은 이것이 그대로여야 한다(실패 계측 이벤트도 원장 쓰기다).
func ledgerPrint(t *testing.T, st *store.Store) [5]int {
	t.Helper()
	return [5]int{
		countRows(t, st, `SELECT count(*) FROM event`),
		countRows(t, st, `SELECT count(*) FROM judgment`),
		countRows(t, st, `SELECT count(*) FROM claim WHERE released_at IS NULL`),
		countRows(t, st, `SELECT count(*) FROM landing_queue WHERE left_at IS NULL`),
		countRows(t, st, `SELECT count(*) FROM item WHERE state IN ('open', 'claimed')`),
	}
}

func liveClaimAt(t *testing.T, st *store.Store, project, item string) model.Claim {
	t.Helper()
	var c model.Claim
	if err := st.Tx(context.Background(), func(tx *store.Tx) error {
		var err error
		c, err = tx.LiveClaim(project, item)
		return err
	}); err != nil {
		t.Fatalf("살아 있는 선점을 못 읽었다: %v", err)
	}
	return c
}

func TestReclaimRefusesWhatTheScreenDidNotSee(t *testing.T) {
	svc, st, sess := claimFixture(t)
	live := liveClaimAt(t, st, "p", "x")
	later := live.At.Add(time.Second)
	cases := []struct {
		name   string
		holder string
		since  time.Time
	}{
		{"다른 점유자", "ses-other", live.At},
		// 같은 세션이 놓고 다시 잡았다 - 점유자만 보면 사람이 판정하지 않은 새 선점을 푼다.
		{"같은 세션의 다른 선점", sess.ID, later},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			before := ledgerPrint(t, st)
			since := c.since
			_, err := svc.Reclaim(ctx(), ReclaimInput{Project: "p", ItemID: "x", Reason: "무신호 20시간", ExpectedHolder: strp(c.holder),
				ExpectedSince: &since, Idem: recoverIdem("k-" + c.name)})
			var conflict *RecoverConflictError
			if !errors.As(err, &conflict) || conflict.Code != CodeClaimChanged {
				t.Fatalf("err = %v, 바라는 것 409 %s", err, CodeClaimChanged)
			}
			now, ok := conflict.Current.(ClaimNow)
			if !ok || now.Holder != sess.ID || now.Since == nil || !now.Since.Equal(live.At) {
				t.Errorf("current = %#v, 바라는 것 지금 선점(%s @ %v)", conflict.Current, sess.ID, live.At)
			}
			if after := ledgerPrint(t, st); after != before {
				t.Errorf("낡은 화면의 거절이 원장을 바꿨다: %v → %v", before, after)
			}
			if n := countRows(t, st, `SELECT count(*) FROM idempotency`); n != 0 {
				t.Errorf("거절이 멱등 기록 %d건을 남겼다 - 같은 키로 고쳐 보낸 재시도가 거절을 재생받는다", n)
			}
		})
	}
}

func TestReclaimExpectedHalfIsRefusedBeforeReading(t *testing.T) {
	svc, st, _ := claimFixture(t)
	before := ledgerPrint(t, st)
	_, err := svc.Reclaim(ctx(), ReclaimInput{Project: "p", ItemID: "x", Reason: "무신호 20시간", ExpectedHolder: strp("s")})
	var bad *RecoverBadRequestError
	if !errors.As(err, &bad) || bad.Code != CodeExpectedMissing {
		t.Fatalf("err = %v, 바라는 것 400 %s", err, CodeExpectedMissing)
	}
	if after := ledgerPrint(t, st); after != before {
		t.Errorf("꼴 거절이 원장을 바꿨다: %v → %v", before, after)
	}
}

func TestReclaimSameKeyReplaysTheFirstAnswer(t *testing.T) {
	svc, st, sess := claimFixture(t)
	live := liveClaimAt(t, st, "p", "x")
	in := ReclaimInput{Project: "p", ItemID: "x", Reason: "무신호 20시간", ExpectedHolder: strp(sess.ID), ExpectedSince: &live.At,
		Idem: recoverIdem("k1")}
	first, err := svc.Reclaim(ctx(), in)
	if err != nil || first.Replayed || first.Status != http.StatusOK || first.Result.Holder != sess.ID {
		t.Fatalf("첫 회수 = %+v %v", first, err)
	}
	if n := countRows(t, st, `SELECT count(*) FROM idempotency`); n != 1 {
		t.Fatalf("멱등 기록 %d건, 바라는 것 1(회수와 같은 Tx)", n)
	}
	before := ledgerPrint(t, st)
	// 결과 모름 뒤의 재시도 - 선점은 이미 없다. 키가 같으면 「이미 없다」가 아니라 첫 응답이어야 한다.
	again, err := svc.Reclaim(ctx(), in)
	if err != nil || !again.Replayed || !bytes.Equal(again.Body, first.Body) || again.Status != first.Status {
		t.Fatalf("재시도 = %+v %v, 바라는 것 첫 응답 재생", again, err)
	}
	if again.Result.Holder != sess.ID {
		t.Errorf("재생 결과의 점유자 %q - 재인가가 읽을 대상이 비었다", again.Result.Holder)
	}
	if after := ledgerPrint(t, st); after != before {
		t.Errorf("재생이 원장을 바꿨다: %v → %v", before, after)
	}
	// 같은 키 · 다른 요청은 거절이다(재생이 아니다).
	other := in
	other.Idem.FP = "fp-other"
	var conflict *HumanActConflictError
	if _, err := svc.Reclaim(ctx(), other); !errors.As(err, &conflict) || conflict.Code != CodeIdempotencyConflict {
		t.Fatalf("다른 지문의 같은 키 = %v, 바라는 것 %s", err, CodeIdempotencyConflict)
	}
	if after := ledgerPrint(t, st); after != before {
		t.Errorf("키 충돌이 원장을 바꿨다: %v → %v", before, after)
	}
}

func TestReleaseLaneRefusesWhatTheScreenDidNotSee(t *testing.T) {
	s, st := newSvc(t)
	a, b := twoSessions(t, s)
	holder, err := s.Land(ctx(), LandInput{Project: "p", SessionID: a})
	if err != nil {
		t.Fatal(err)
	}
	waiting, err := s.Land(ctx(), LandInput{Project: "p", SessionID: b})
	if err != nil {
		t.Fatal(err)
	}
	yes, no := true, false
	cases := []struct {
		name    string
		row     int64
		session string
		held    *bool
		now     LaneRowNow
	}{
		{"점유를 대기로 봤다", holder.RowID, a, &no, LaneRowNow{Live: true, Session: a, Held: true}},
		{"대기를 점유로 봤다", waiting.RowID, b, &yes, LaneRowNow{Live: true, Session: b, Held: false}},
		{"다른 세션으로 봤다", waiting.RowID, a, &no, LaneRowNow{Live: true, Session: b, Held: false}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			before := ledgerPrint(t, st)
			_, err := s.ReleaseLane(ctx(), LaneReleaseInput{Project: "p", RowID: c.row, Reason: "8시간째 신호가 없다",
				ExpectedSession: strp(c.session), ExpectedHeld: c.held, Idem: recoverIdem("k-" + c.name)})
			var conflict *RecoverConflictError
			if !errors.As(err, &conflict) || conflict.Code != CodeLaneRowChanged {
				t.Fatalf("err = %v, 바라는 것 409 %s", err, CodeLaneRowChanged)
			}
			if got, ok := conflict.Current.(LaneRowNow); !ok || got != c.now {
				t.Errorf("current = %#v, 바라는 것 %#v", conflict.Current, c.now)
			}
			if after := ledgerPrint(t, st); after != before {
				t.Errorf("낡은 화면의 거절이 원장을 바꿨다: %v → %v", before, after)
			}
		})
	}

	// 본 대로면 회수되고, 같은 키의 재시도는 「이미 빠진 행」이 아니라 첫 응답이다.
	in := LaneReleaseInput{Project: "p", RowID: waiting.RowID, Reason: "8시간째 신호가 없다", ExpectedSession: strp(b), ExpectedHeld: &no,
		Idem: recoverIdem("k-ok")}
	first, err := s.ReleaseLane(ctx(), in)
	if err != nil || first.Replayed || first.Result.SessionID != b {
		t.Fatalf("첫 회수 = %+v %v", first, err)
	}
	// 원장 이벤트의 키는 형제 이벤트(lane.land 등)와 같은 어휘다 - 사람은 actor, 줄 행은 row. "mode" 는 형제에서 acquire|report|leave 다.
	evs, err := st.ListEvents(ctx(), "lane.release", time.Time{}, 10)
	if err != nil || len(evs) != 1 {
		t.Fatalf("lane.release 이벤트 %d건 %v, 바라는 것 1", len(evs), err)
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(evs[0].Payload), &payload); err != nil {
		t.Fatal(err)
	}
	if _, bad := payload["mode"]; bad || payload["actor"] == nil || payload["row"] == nil {
		t.Errorf("lane.release payload = %v, 바라는 것 actor · row 있음 · mode 없음", payload)
	}
	before := ledgerPrint(t, st)
	again, err := s.ReleaseLane(ctx(), in)
	if err != nil || !again.Replayed || !bytes.Equal(again.Body, first.Body) {
		t.Fatalf("재시도 = %+v %v, 바라는 것 첫 응답 재생", again, err)
	}
	if after := ledgerPrint(t, st); after != before {
		t.Errorf("재생이 원장을 바꿨다: %v → %v", before, after)
	}

	// 빠진 줄 행을 본 화면(새 키) - 명시한 줄 행이 없다: 404(DESIGN 의 표)이고 원장 변화 0 이다.
	_, err = s.ReleaseLane(ctx(), LaneReleaseInput{Project: "p", RowID: waiting.RowID, Reason: "8시간째 신호가 없다",
		ExpectedSession: strp(b), ExpectedHeld: &no, Idem: recoverIdem("k-gone")})
	var nf *store.NotFoundError
	if !errors.As(err, &nf) || nf.Kind != store.NFLiveLandingRow {
		t.Fatalf("빠진 행 = %v, 바라는 것 404 %s", err, store.NFLiveLandingRow)
	}
	if after := ledgerPrint(t, st); after != before {
		t.Errorf("빠진 행의 거절이 원장을 바꿨다: %v → %v", before, after)
	}
}

func TestDropItemClosesTheClaimWithTheDropReason(t *testing.T) {
	svc, st, sess := claimFixture(t)
	live := liveClaimAt(t, st, "p", "x")
	const reason = "범위가 사라졌다 - 다른 카드로 합쳤다"
	out, err := svc.DropItem(ctx(), DropInput{Project: "p", ItemID: "x", Reason: reason, ExpectedState: "claimed", ExpectedHolder: sess.ID,
		ExpectedSince: &live.At, Idem: recoverIdem("k1")})
	if err != nil || out.Result.Holder != sess.ID || out.Result.JudgmentID == "" {
		t.Fatalf("폐기 = %+v %v", out, err)
	}
	it, err := st.GetItem(ctx(), "p", "x")
	if err != nil || it.State != model.ItemDropped || it.CloseReason != reason {
		t.Fatalf("항목 = %s %q %v, 바라는 것 dropped · 받은 사유", it.State, it.CloseReason, err)
	}
	if n := countRows(t, st, `SELECT count(*) FROM claim WHERE item_id = 'x' AND released_at IS NOT NULL AND force_reason = $1`, reason); n != 1 {
		t.Errorf("함께 닫은 선점의 force_reason 이 폐기 사유가 아니다(%d건)", n)
	}
	j, err := st.GetJudgment(ctx(), out.Result.JudgmentID)
	if err != nil || j.Kind != model.JudgmentDecision || !strings.Contains(j.Body, "함께 닫았다") {
		t.Fatalf("폐기 판단 = %+v %v", j, err)
	}
	// 같은 키의 재시도는 「이미 종료된 항목」이 아니라 첫 응답이다.
	before := ledgerPrint(t, st)
	again, err := svc.DropItem(ctx(), DropInput{Project: "p", ItemID: "x", Reason: reason, ExpectedState: "claimed", ExpectedHolder: sess.ID,
		ExpectedSince: &live.At, Idem: recoverIdem("k1")})
	if err != nil || !again.Replayed || !bytes.Equal(again.Body, out.Body) {
		t.Fatalf("재시도 = %+v %v", again, err)
	}
	if after := ledgerPrint(t, st); after != before {
		t.Errorf("재생이 원장을 바꿨다: %v → %v", before, after)
	}
}

func TestDropItemRefusesWhatTheScreenDidNotSee(t *testing.T) {
	svc, st, sess := claimFixture(t)
	live := liveClaimAt(t, st, "p", "x")
	cases := []struct {
		name          string
		state, holder string
		since         *time.Time
	}{
		{"선점을 못 봤다", "open", "", nil},
		{"다른 점유자를 봤다", "claimed", "ses-other", &live.At},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			before := ledgerPrint(t, st)
			_, err := svc.DropItem(ctx(), DropInput{Project: "p", ItemID: "x", Reason: "필요 없어졌다", ExpectedState: c.state,
				ExpectedHolder: c.holder, ExpectedSince: c.since, Idem: recoverIdem("k-" + c.name)})
			var conflict *RecoverConflictError
			if !errors.As(err, &conflict) || conflict.Code != CodeItemChanged {
				t.Fatalf("err = %v, 바라는 것 409 %s", err, CodeItemChanged)
			}
			if got, _ := conflict.Current.(DropNow); got.State != "claimed" || got.Holder != sess.ID || got.Since == nil || !got.Since.Equal(live.At) {
				t.Errorf("current = %#v, 바라는 것 지금 선점(claimed · %s @ %v)", conflict.Current, sess.ID, live.At)
			}
			if after := ledgerPrint(t, st); after != before {
				t.Errorf("낡은 화면의 거절이 원장을 바꿨다: %v → %v", before, after)
			}
		})
	}
	// 본 점유자가 그 사이 finish 했다 - 폐기가 방금 끝난 항목의 done 을 dropped 로 덮으면 안 된다.
	if err := st.Tx(ctx(), func(tx *store.Tx) error {
		if err := tx.ForceReleaseClaim("p", "x", "finish 대신"); err != nil {
			return err
		}
		_, err := tx.CloseItem(model.ItemRef{Project: "p", Item: "x"}, model.ItemDone, "끝", store.Closer{Via: store.CloseViaWeb})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	before := ledgerPrint(t, st)
	_, err := svc.DropItem(ctx(), DropInput{Project: "p", ItemID: "x", Reason: "필요 없어졌다", ExpectedState: "claimed",
		ExpectedHolder: sess.ID, ExpectedSince: &live.At, Idem: recoverIdem("k-finished")})
	var conflict *RecoverConflictError
	if !errors.As(err, &conflict) || conflict.Code != CodeItemChanged {
		t.Fatalf("끝난 항목 = %v, 바라는 것 409 %s", err, CodeItemChanged)
	}
	if it, _ := st.GetItem(ctx(), "p", "x"); it.State != model.ItemDone || it.CloseReason != "끝" {
		t.Errorf("끝난 항목이 덮였다: %s %q", it.State, it.CloseReason)
	}
	if after := ledgerPrint(t, st); after != before {
		t.Errorf("거절이 원장을 바꿨다: %v → %v", before, after)
	}
	// 닫힌 상태를 본 화면은 꼴 거절(400)이다 - 종료는 되돌리지 않는다.
	var bad *RecoverBadRequestError
	if _, err := svc.DropItem(ctx(), DropInput{Project: "p", ItemID: "x", Reason: "필요 없어졌다", ExpectedState: "done",
		ExpectedHolder: ""}); !errors.As(err, &bad) || bad.Code != CodeBadState {
		t.Fatalf("닫힌 상태 = %v, 바라는 것 400 %s", err, CodeBadState)
	}
}

// TestDropOfTheLastChildRecordsTheParentTurn - 마지막 열린 자식을 폐기하면 부모 차례 기록(item.children_closed)이 서버 보드 입구(web)로
// 남는다. 부모는 열린 채다(사람이 다음을 고른다).
func TestDropOfTheLastChildRecordsTheParentTurn(t *testing.T) {
	svc, st := newSvc(t)
	repo := newRepo(t)
	openSession(t, svc, "p", repo, repo, "cc-1", "트랙")
	addItem(t, svc, "p", "par", nil, nil)
	if _, err := svc.AddItem(ctx(), AddItemInput{Project: "p", ID: "kid", Title: "자식", Body: "자식 본문",
		Parent: &model.ItemRef{Item: "par"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.DropItem(ctx(), DropInput{Project: "p", ItemID: "kid", Reason: "필요 없어졌다", ExpectedState: "open"}); err != nil {
		t.Fatal(err)
	}
	var n int
	var via, sess string
	if err := st.DB().QueryRow(`SELECT count(*), max(payload::jsonb->>'via'), COALESCE(max(session_id), '') FROM event WHERE kind = $1`,
		store.EventItemChildrenClosed).Scan(&n, &via, &sess); err != nil {
		t.Fatal(err)
	}
	if n != 1 || via != store.CloseViaWeb || sess != "" {
		t.Fatalf("기록 %d · 입구 %q · 세션 %q, 바라는 것 1 · web · 없음", n, via, sess)
	}
	if it, err := st.GetItem(ctx(), "p", "par"); err != nil || it.State != model.ItemOpen {
		t.Fatalf("부모 = %v %v", it.State, err)
	}
}

// TestDropJudgmentBodyIsOneImportCell - 폐기 판단 본문에 원장에서 읽은 제목(\x00 표기)을 다시 싣지 않는다(관문이 두 번 옮긴다). 받은
// 사유는 관문 한 번 옮긴 값 그대로다.
func TestDropJudgmentBodyIsOneImportCell(t *testing.T) {
	svc, st := newSvc(t)
	repo := newRepo(t)
	openSession(t, svc, "p", repo, repo, "cc-1", "트랙")
	if _, err := svc.AddItem(ctx(), AddItemInput{Project: "p", ID: "t5-d", Title: "제목\x00끝", Body: "b"}); err != nil {
		t.Fatal(err)
	}
	const reason = "사유\x00가 충분히 길다"
	out, err := svc.DropItem(ctx(), DropInput{Project: "p", ItemID: "t5-d", Reason: reason, ExpectedState: "open"})
	if err != nil {
		t.Fatal(err)
	}
	j, err := st.GetJudgment(ctx(), out.Result.JudgmentID)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(j.Body, "제목") || strings.Contains(j.Body, `\\x00`) {
		t.Errorf("폐기 본문에 원장에서 읽은 제목이 다시 실렸다: %q", j.Body)
	}
	orig := nulesc.Unescape(j.Body)
	if !strings.Contains(orig, "\n사유: "+reason+"\n") {
		t.Errorf("폐기 본문을 되돌린 글에 받은 사유 %q 가 없다: %q", reason, orig)
	}
	tb, _ := pg.TableOf("judgment")
	if want, fault, _ := pg.Cell(*tb.Col("body"), orig); fault != "" || j.Body != want {
		t.Errorf("폐기 본문 = %q, 이관이 되돌린 글을 옮긴 값 %q(%s)", j.Body, want, fault)
	}
}

func TestJudgeDropTarget(t *testing.T) {
	cases := []struct {
		state  model.ItemState
		wantOK bool
		want   string
	}{
		{model.ItemOpen, true, ""},
		{model.ItemClaimed, true, ""},
		{model.ItemDone, false, "이미 종료된 항목"},
		{model.ItemDropped, false, "이미 종료된 항목"},
		// 표 밖 - 스키마와 코드가 어긋났을 때. 통과시키면 이력이 조용히 거짓이 된다.
		{model.ItemState("landed"), false, "모르는 항목 상태"},
		{model.ItemState(""), false, "모르는 항목 상태"},
	}
	for _, c := range cases {
		err := JudgeDropTarget(c.state)
		if (err == nil) != c.wantOK {
			t.Fatalf("state=%q err=%v, 통과 기대 %v", c.state, err, c.wantOK)
		}
		if err != nil && !strings.Contains(err.Error(), c.want) {
			t.Fatalf("state=%q 사유 %q 에 %q 가 없다", c.state, err, c.want)
		}
	}
}

func TestJudgeDropObservation(t *testing.T) {
	t0 := time.Date(2026, 12, 4, 1, 2, 3, 456789000, time.UTC)
	t1 := t0.Add(time.Minute)
	claimed := func(holder string, since time.Time) DropObservation {
		return DropObservation{State: model.ItemClaimed, Holder: holder, Since: &since}
	}
	open := DropObservation{State: model.ItemOpen}
	cases := []struct {
		name     string
		saw, now DropObservation
		ok       bool
	}{
		{"같은 선점", claimed("s1", t0), claimed("s1", t0), true},
		{"빈 카드 그대로", open, open, true},
		{"닫혔다", claimed("s1", t0), DropObservation{State: model.ItemDone}, false},
		{"다른 세션", claimed("s1", t0), claimed("s2", t0), false},
		{"빈 카드가 잡혔다", open, claimed("s2", t0), false},
		{"빈 카드가 버려졌다", open, DropObservation{State: model.ItemDropped}, false},
		// G4: 같은 세션이 놓았다 다시 잡았다 - 점유자는 같아도 선점 시각이 다르면 본 선점이 아니다.
		{"같은 세션 다시 잡음", claimed("s1", t0), claimed("s1", t1), false},
		// 시각을 안 본 관측(REST · CLI 는 시각을 안 싣는다 - DropItem 이 짝을 강제한다)과 시각이 있는 지금은 같지 않다.
		{"시각 반쪽", DropObservation{State: model.ItemClaimed, Holder: "s1"}, claimed("s1", t0), false},
	}
	for _, c := range cases {
		if ok, why := JudgeDropObservation(c.saw, c.now); ok != c.ok || (!ok && why == "") {
			t.Errorf("%s: %v %q - %v 여야 한다", c.name, ok, why, c.ok)
		}
	}
}

func TestCheckRecoverReason(t *testing.T) {
	cases := []struct {
		reason string
		code   string
	}{
		{"", CodeReasonEmpty},
		{"   ", CodeReasonEmpty},
		{"짧다", CodeReasonShort},
		{" 세 글자 ", ""}, // 앞뒤 공백을 걷고 룬으로 센다 - 「세 글자」는 4룬이다
		{"넉넉한 사유", ""},
		{strings.Repeat("가", RecoverReasonMax), ""},
		{strings.Repeat("가", RecoverReasonMax+1), CodeReasonLong},
	}
	for _, c := range cases {
		err := CheckRecoverReason(c.reason)
		var bad *RecoverBadRequestError
		switch {
		case c.code == "" && err != nil:
			t.Errorf("%q: %v, 바라는 것 통과", c.reason, err)
		case c.code != "" && (!errors.As(err, &bad) || bad.Code != c.code):
			t.Errorf("%q: %v, 바라는 것 %s", c.reason, err, c.code)
		}
	}
}

// ★ 회수 셋의 사유 입구는 안내의 틀 명령이 싣는 자리표시(judge.ReasonPlaceholder · 「...」 · <사유>)를 사유로 받지 않는다 - 판단 본문이 「…」
// 하나인 회수가 원장에 남지 않는다. 화면 · REST · CLI 가 이 한 자리를 지난다(Reclaim · 줄 행 회수 · 폐기).
func TestNormalizeRecoverReasonRefusesThePlaceholder(t *testing.T) {
	for _, raw := range []string{strings.Trim(judge.ReasonPlaceholder, `"`), "...", " … ", "<사유>"} {
		var bad *RecoverBadRequestError
		if got, err := normalizeRecoverReason(raw); !errors.As(err, &bad) || bad.Code != CodeReasonEmpty || got != "" {
			t.Errorf("자리표시 사유 %q: %q %v - reason_empty 거절이어야 한다", raw, got, err)
		}
	}
	if got, err := normalizeRecoverReason("  작업자가 끝났다...  "); err != nil || got != "작업자가 끝났다..." {
		t.Errorf("실제 사유: %q %v", got, err)
	}
}
