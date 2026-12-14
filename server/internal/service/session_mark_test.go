package service

import (
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/board"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/store"
)

// checkSessionMark 는 종류마다 쓰는 칸만 받는다 - 원장을 읽기 전의 꼴 거절이다.
func TestCheckSessionMarkShapes(t *testing.T) {
	ok := []SessionMarkInput{
		{Kind: MarkKindAsk, CC: "cc-1", Seq: 3, Shape: board.AskShapeYesNo, Head: "할까?"},
		{Kind: MarkKindAsk, CC: "cc-1", Shape: board.AskShapeProse},
		{Kind: MarkKindAsk, CC: "cc-1", Shape: board.AskCleared},
		{Kind: MarkKindUnlinked, CC: "cc-1", Seq: 4, Head: "A로 해", Why: "bare_named"},
		{Kind: MarkKindHuman, CC: "cc-1", Verdict: "yes", Via: "wrapper"},
		{Kind: MarkKindHuman, CC: "cc-1", Verdict: "no", Via: "print"},
		// 대화 id 길이 상한은 세션 행 cc 의 상한 하나다 - 행이 받는 cc 는 표지도 받는다.
		{Kind: MarkKindAsk, CC: strings.Repeat("c", store.SessionCCMaxBytes), Shape: board.AskShapeProse},
	}
	for _, in := range ok {
		if err := checkSessionMark(in); err != nil {
			t.Errorf("%+v: %v, want 통과", in, err)
		}
	}
	bad := []SessionMarkInput{
		{Kind: "beat", CC: "cc-1"},
		{Kind: MarkKindAsk, CC: "", Shape: board.AskShapeYesNo},
		{Kind: MarkKindAsk, CC: "cc 1", Shape: board.AskShapeYesNo},
		{Kind: MarkKindAsk, CC: strings.Repeat("c", store.SessionCCMaxBytes+1), Shape: board.AskShapeProse},
		{Kind: MarkKindAsk, CC: "cc-1", Seq: -1, Shape: board.AskShapeYesNo},
		{Kind: MarkKindAsk, CC: "cc-1", Shape: "maybe"},
		{Kind: MarkKindAsk, CC: "cc-1", Shape: board.AskCleared, Head: "글"},
		{Kind: MarkKindAsk, CC: "cc-1", Shape: board.AskShapeYesNo, Why: "x"},
		{Kind: MarkKindAsk, CC: "cc-1", Shape: board.AskShapeYesNo, Head: strings.Repeat("가", answerQuoteMaxBytes)},
		{Kind: MarkKindUnlinked, CC: "cc-1", Why: ""},
		{Kind: MarkKindUnlinked, CC: "cc-1", Why: "Bad-Why"},
		{Kind: MarkKindUnlinked, CC: "cc-1", Why: "x", Shape: board.AskShapeYesNo},
		{Kind: MarkKindHuman, CC: "cc-1", Verdict: "maybe", Via: "env"},
		{Kind: MarkKindHuman, CC: "cc-1", Verdict: "yes", Via: "guess"},
		{Kind: MarkKindHuman, CC: "cc-1", Verdict: "yes", Via: "env", Head: "x"},
		{Kind: MarkKindHuman, CC: "cc-1", Verdict: "yes", Via: "env", Seq: 2},
	}
	for _, in := range bad {
		var r *SessionMarkRefusedError
		if err := checkSessionMark(in); !errors.As(err, &r) || r.Status != http.StatusBadRequest || r.Code != CodeBadMark {
			t.Errorf("%+v: %v, want 400 bad_mark", in, err)
		}
	}
}

// 대화 표지는 세션 행의 지금 대화(cc)에만 붙고(다르면 409 cc_changed · 쓰기 0), 남의 기기는 못 쓰며, 글은 가린 뒤 남고, 신호 시각은 그대로다.
func TestRecordSessionMarkGatesOnTheCurrentConversation(t *testing.T) {
	f := newAckFixture(t)
	sess := f.id["proj"]
	marks := func() int {
		return countRows(t, f.st, `SELECT count(*) FROM event WHERE kind IN ($1, $2, $3)`,
			store.EventSessionAskMark, store.EventSessionUnlinked, store.EventSessionHuman)
	}
	seen := func() string {
		var at string
		if err := f.st.DB().QueryRowContext(ctx(), `SELECT COALESCE(string_agg(kind || '=' || at, ',' ORDER BY kind), '') FROM signal WHERE session_id = $1`,
			sess).Scan(&at); err != nil {
			t.Fatal(err)
		}
		return at
	}
	seen0 := seen()

	err := f.s.RecordSessionMark(ctx(), sess, SessionMarkInput{Kind: MarkKindAsk, CC: "cc-old", Shape: board.AskShapeYesNo, Head: "옛 질문"})
	var r *SessionMarkRefusedError
	if !errors.As(err, &r) || r.Status != http.StatusConflict || r.Code != CodeCCChanged {
		t.Fatalf("다른 대화의 표지: %v, want 409 cc_changed", err)
	}
	if err := f.s.RecordSessionMark(farDevice(), sess, SessionMarkInput{Kind: MarkKindAsk, CC: "cc-p", Shape: board.AskShapeYesNo}); err == nil {
		t.Fatal("남의 기기가 이 세션의 표지를 썼다")
	}
	if n := marks(); n != 0 {
		t.Fatalf("거절이 표지를 남겼다: %d", n)
	}

	secret := "password: " + strings.Repeat("s3cr3t", 4)
	if err := f.s.RecordSessionMark(ctx(), sess, SessionMarkInput{Kind: MarkKindAsk, CC: "cc-p", Seq: 2, Shape: board.AskShapeYesNo,
		Head: "배포할까 " + secret}); err != nil {
		t.Fatal(err)
	}
	if err := f.s.RecordSessionMark(ctx(), sess, SessionMarkInput{Kind: MarkKindHuman, CC: "cc-p", Verdict: "yes", Via: "wrapper"}); err != nil {
		t.Fatal(err)
	}
	if n := marks(); n != 2 {
		t.Fatalf("표지 %d, want 2", n)
	}
	if n := countRows(t, f.st, `SELECT count(*) FROM event WHERE payload LIKE '%s3cr3t%'`); n != 0 {
		t.Fatalf("표지 글에 원값이 남았다: %d", n)
	}
	if s1 := seen(); s1 != seen0 {
		t.Fatalf("표지가 신호 시각을 건드렸다: %s → %s", seen0, s1)
	}
	got, err := f.st.SessionMarksOf(ctx(), []store.SessionConv{{Session: sess, CC: "cc-p"}}, f.s.now())
	if err != nil {
		t.Fatal(err)
	}
	c := got[sess]
	if c == nil || c.AskMark == nil || !strings.HasPrefix(c.AskMark.Head, "배포할까") || c.Human == nil || c.Human.Via != "wrapper" {
		t.Fatalf("읽은 표지: %+v", c)
	}
}

// 잠금 밖 관문(actOnSession)을 지난 뒤 쓰기 Tx 에 들기 전에 기기 토큰이 철회되거나 · 계정이 꺼지거나 · 세션 행이 다른 기기 것이 되면 표지를
// 안 남긴다 - 쓰기 Tx 안에서 지금 주체(RequireActor)와 다시 읽은 세션 행의 인가(CanActOnSession)를 다시 잰다. 끼움 없이는 같은 주체가 쓴다.
func TestRecordSessionMarkRechecksTheActorInTheWriteTx(t *testing.T) {
	in := SessionMarkInput{Kind: MarkKindAsk, CC: "cc-p", Seq: 1, Shape: board.AskShapeYesNo, Head: "배포할까"}
	marks := func(f *gateFixture) int {
		return countRows(t, f.st, `SELECT count(*) FROM event WHERE kind = $1`, store.EventSessionAskMark)
	}
	for _, tc := range []struct {
		name string
		gap  func(f *gateFixture)
		want func(error) bool
	}{
		{"그대로", nil, func(err error) bool { return err == nil }},
		{"기기 토큰 철회", func(f *gateFixture) {
			rawExec(t, f.st, `UPDATE machine SET revoked_at = '2026-01-02T00:00:00.000000Z' WHERE id = 'm'`)
		}, func(err error) bool { return errors.Is(err, auth.ErrActorGone) }},
		{"계정 끄기", func(f *gateFixture) {
			rawExec(t, f.st, `UPDATE account SET disabled_at = '2026-01-02T00:00:00.000000Z' WHERE id = 'owner'`)
		}, func(err error) bool { return errors.Is(err, auth.ErrActorGone) }},
		{"세션 행이 다른 기기 것", func(f *gateFixture) {
			rawExec(t, f.st, `UPDATE session SET machine_id = 'm2' WHERE id = '`+f.id["proj"]+`'`)
		}, func(err error) bool { var fb *SessionForbiddenError; return errors.As(err, &fb) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newAckFixture(t)
			gaps := 0
			f.s.afterGate = func() {
				gaps++
				if tc.gap != nil {
					tc.gap(f)
				}
			}
			err := f.s.RecordSessionMark(ownerDevice(), f.id["proj"], in)
			if !tc.want(err) {
				t.Fatalf("표지 쓰기 = %v", err)
			}
			if gaps != 1 {
				t.Fatalf("관문 뒤 끼움 %d번, want 1", gaps)
			}
			want := 0
			if tc.gap == nil {
				want = 1
			}
			if n := marks(f); n != want {
				t.Fatalf("표지 %d줄, want %d", n, want)
			}
		})
	}
}

// 대화 표지 넷의 쓰기는 증분 045 의 색인 식(payload::json ->> 'cc')을 쓰기마다 푼다 - payload 의 글 값에 \u0000 이 남으면 그 쓰기(같은 Tx 의
// prompt 신호까지)가 실패한다. 글 칸에 NUL · 제어 문자를 실어도(가림이 걷고, 원장 칸 관문이 남은 \u0000 을 바꿔 넣는다) 표지 · 프롬프트
// 앞부분 · 그 신호가 남고, 지금 대화로 읽힌다.
func TestSessionMarkWritesSurviveTheCCIndex(t *testing.T) {
	f := newAckFixture(t)
	sess := f.id["proj"]
	nul := "널\x00글\x01끝"
	if err := f.s.RecordSessionMark(ctx(), sess, SessionMarkInput{Kind: MarkKindAsk, CC: "cc-p", Seq: 2, Shape: board.AskShapeYesNo,
		Head: "배포할까 " + nul}); err != nil {
		t.Fatalf("질문 표지: %v", err)
	}
	if err := f.s.RecordSessionMark(ctx(), sess, SessionMarkInput{Kind: MarkKindUnlinked, CC: "cc-p", Seq: 3, Head: nul,
		Why: "bare_named"}); err != nil {
		t.Fatalf("미확인 표지: %v", err)
	}
	read := func() *board.ProgressConversation {
		got, err := f.st.SessionMarksOf(ctx(), []store.SessionConv{{Session: sess, CC: "cc-p"}}, f.s.now())
		if err != nil {
			t.Fatal(err)
		}
		return got[sess]
	}
	if c := read(); c == nil || c.AskMark == nil || strings.ContainsAny(c.AskMark.Head, "\x00\x01") || c.Unlinked == nil {
		t.Fatalf("읽은 표지: %+v", c)
	}
	if err := f.s.BeatPrompt(ctx(), sess, "", model.SignalPrompt, nil, &PromptHead{Seq: 4, Head: "이 카드 " + nul}); err != nil {
		t.Fatalf("prompt 신호: %v", err)
	}
	if n := countRows(t, f.st, `SELECT count(*) FROM event WHERE session_id = $1 AND kind IN ($2, $3, $4) AND (payload::json ->> 'cc') = 'cc-p'`,
		sess, store.EventSessionAskMark, store.EventSessionUnlinked, store.EventSessionPromptHead); n != 3 {
		t.Fatalf("지금 대화의 표지 · 앞부분 %d줄, want 3", n)
	}
	if c := read(); c == nil || len(c.Heads) != 1 || strings.ContainsAny(c.Heads[0].Head, "\x00\x01") {
		t.Fatalf("읽은 앞부분: %+v", c)
	}
}
