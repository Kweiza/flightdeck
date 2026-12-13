package store

import (
	"context"
	"strconv"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/board"
)

// markTx 는 표지 하나를 그 시각으로 남긴다.
func markTx(t *testing.T, s *Store, session string, m SessionMark, at time.Time) {
	t.Helper()
	if err := s.Tx(context.Background(), func(tx *Tx) error { return tx.RecordSessionMark("p", session, m, at) }); err != nil {
		t.Fatalf("표지 %s 기록 실패: %v", m.Kind, err)
	}
}

func headTx(t *testing.T, s *Store, session, cc string, seq int64, head string, at time.Time) {
	t.Helper()
	if err := s.Tx(context.Background(), func(tx *Tx) error { return tx.RecordPromptHead("p", session, cc, seq, head, at) }); err != nil {
		t.Fatalf("프롬프트 머리 기록 실패: %v", err)
	}
}

// TestSessionMarksOfReadsOnlyTheCurrentConversation 은 대화 표지 읽기가 세션 행의 지금 대화(cc)의 것만 모으고, 질문 표지는 지움 · 뒤
// 소유자 지시로 사라지며, 미확인은 창 안 · 번호 겹침 없이 세는지 잠근다.
func TestSessionMarksOfReadsOnlyTheCurrentConversation(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	seed(t, s, "p")
	sess, _, err := s.OpenSession(ctx, "p", "m1", "/w/A", "cc-1", "", time.Time{})
	if err != nil {
		t.Fatalf("세션 등록 실패: %v", err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	at := now.Add(-time.Minute)

	// 다른 대화(옛 cc)의 표지는 안 물려받는다.
	markTx(t, s, sess.ID, SessionMark{Kind: EventSessionAskMark, CC: "cc-0", Seq: 1, Shape: board.AskShapeYesNo, Head: "옛 질문"}, at)
	markTx(t, s, sess.ID, SessionMark{Kind: EventSessionHuman, CC: "cc-0", Verdict: "no", Via: "print"}, at)
	got, err := s.SessionMarksOf(ctx, []SessionConv{{Session: sess.ID, CC: "cc-1"}}, now)
	if err != nil || len(got) != 0 {
		t.Fatalf("다른 대화의 표지가 섞였다: %+v, %v", got, err)
	}

	headTx(t, s, sess.ID, "cc-1", 1, "첫 지시", at)
	markTx(t, s, sess.ID, SessionMark{Kind: EventSessionAskMark, CC: "cc-1", Seq: 2, Shape: board.AskShapeYesNo, Head: "배포할까?"}, at)
	markTx(t, s, sess.ID, SessionMark{Kind: EventSessionHuman, CC: "cc-1", Verdict: "yes", Via: "wrapper"}, at)
	for _, seq := range []int64{3, 3, 4} { // 같은 번호의 다시 보냄은 한 건
		markTx(t, s, sess.ID, SessionMark{Kind: EventSessionUnlinked, CC: "cc-1", Seq: seq, Head: "A로 해", Why: "bare_named"}, at)
	}
	markTx(t, s, sess.ID, SessionMark{Kind: EventSessionUnlinked, CC: "cc-1", Seq: 1, Head: "창 밖"}, now.Add(-board.ConvUnlinkedWindow-time.Hour))
	got, err = s.SessionMarksOf(ctx, []SessionConv{{Session: sess.ID, CC: "cc-1"}, {Session: "없는 세션", CC: ""}}, now)
	if err != nil {
		t.Fatalf("표지 읽기 실패: %v", err)
	}
	c := got[sess.ID]
	if c == nil || c.AskMark == nil || c.AskMark.Head != "배포할까?" || c.AskMark.Shape != board.AskShapeYesNo {
		t.Fatalf("질문 표지가 없다: %+v", c)
	}
	if c.Human == nil || c.Human.Verdict != "yes" || c.Human.Via != "wrapper" {
		t.Fatalf("사람 손 판정이 틀렸다: %+v", c.Human)
	}
	if c.Unlinked == nil || c.Unlinked.Count != 2 || c.Unlinked.More || c.Unlinked.Head != "A로 해" {
		t.Fatalf("미확인은 창 안 번호 둘이다: %+v", c.Unlinked)
	}
	if len(c.Heads) != 1 || c.Heads[0].Head != "첫 지시" {
		t.Fatalf("최근 소유자 지시: %+v", c.Heads)
	}
	if len(got) != 1 {
		t.Fatalf("대화를 모르는 세션은 읽지 않는다: %+v", got)
	}

	// 다음 사람 지시가 오면 질문 표지는 저절로 사라진다(지움 표지가 없어도).
	headTx(t, s, sess.ID, "cc-1", 5, "다음 지시", now)
	got, _ = s.SessionMarksOf(ctx, []SessionConv{{Session: sess.ID, CC: "cc-1"}}, now)
	if c := got[sess.ID]; c == nil || c.AskMark != nil || len(c.Heads) != 2 || c.Heads[0].Head != "다음 지시" {
		t.Fatalf("뒤 지시가 질문 표지를 지우지 않았다: %+v", c)
	}
	// 새 질문 뒤 지움 표지.
	markTx(t, s, sess.ID, SessionMark{Kind: EventSessionAskMark, CC: "cc-1", Seq: 6, Shape: board.AskShapeProse, Head: "어느 쪽?"}, now)
	got, _ = s.SessionMarksOf(ctx, []SessionConv{{Session: sess.ID, CC: "cc-1"}}, now)
	if c := got[sess.ID]; c == nil || c.AskMark == nil || c.AskMark.Shape != board.AskShapeProse {
		t.Fatalf("새 질문 표지가 없다: %+v", c)
	}
	markTx(t, s, sess.ID, SessionMark{Kind: EventSessionAskMark, CC: "cc-1", Shape: board.AskCleared}, now)
	got, _ = s.SessionMarksOf(ctx, []SessionConv{{Session: sess.ID, CC: "cc-1"}}, now)
	if c := got[sess.ID]; c == nil || c.AskMark != nil {
		t.Fatalf("지움 표지가 질문을 거두지 않았다: %+v", c)
	}
}

// TestSessionMarksOfReadsSessionsInOneBatch 는 세션 여럿을 한 번에 읽어도 표지가 제 세션 · 제 대화로만 가고, 최근 소유자 지시는 늦은 것부터
// 상한 개이며, 같은 세션이 두 번 와도 한 번만 세는지 잠근다.
func TestSessionMarksOfReadsSessionsInOneBatch(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	seed(t, s, "p")
	a, _, err := s.OpenSession(ctx, "p", "m1", "/w/A", "cc-a", "", time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	b, _, err := s.OpenSession(ctx, "p", "m1", "/w/B", "cc-b", "", time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	for i := int64(1); i <= board.ConvHeadsMax+2; i++ {
		headTx(t, s, a.ID, "cc-a", i, "지시 "+strconv.FormatInt(i, 10), now)
	}
	markTx(t, s, b.ID, SessionMark{Kind: EventSessionAskMark, CC: "cc-b", Seq: 1, Shape: board.AskShapeYesNo, Head: "B 질문"}, now)
	markTx(t, s, b.ID, SessionMark{Kind: EventSessionUnlinked, CC: "cc-b", Seq: 2, Head: "B 미확인", Why: "bare_named"}, now)
	got, err := s.SessionMarksOf(ctx, []SessionConv{{Session: a.ID, CC: "cc-a"}, {Session: b.ID, CC: "cc-b"}, {Session: a.ID, CC: "cc-a"}}, now)
	if err != nil || len(got) != 2 {
		t.Fatalf("두 세션 = %+v, %v", got, err)
	}
	ca, cb := got[a.ID], got[b.ID]
	if ca.AskMark != nil || ca.Unlinked != nil || len(ca.Heads) != board.ConvHeadsMax || ca.Heads[0].Head != "지시 5" || ca.Heads[2].Head != "지시 3" {
		t.Fatalf("A 의 표지 = %+v", ca)
	}
	if cb.AskMark == nil || cb.AskMark.Head != "B 질문" || cb.Unlinked == nil || cb.Unlinked.Count != 1 || len(cb.Heads) != 0 {
		t.Fatalf("B 의 표지 = %+v", cb)
	}
}

// TestSessionMarksOfUnlinkedCapSaysMore 는 미확인을 상한까지 꽉 채워 읽으면 「넘게」(More)인지 잠근다.
func TestSessionMarksOfUnlinkedCapSaysMore(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	seed(t, s, "p")
	sess, _, err := s.OpenSession(ctx, "p", "m1", "/w/A", "cc-1", "", time.Time{})
	if err != nil {
		t.Fatalf("세션 등록 실패: %v", err)
	}
	now := time.Now().UTC()
	for i := 0; i < board.ConvUnlinkedMax; i++ {
		markTx(t, s, sess.ID, SessionMark{Kind: EventSessionUnlinked, CC: "cc-1", Seq: int64(i + 1)}, now)
	}
	got, err := s.SessionMarksOf(ctx, []SessionConv{{Session: sess.ID, CC: "cc-1"}}, now)
	if err != nil {
		t.Fatal(err)
	}
	if u := got[sess.ID].Unlinked; u == nil || u.Count != board.ConvUnlinkedMax || !u.More {
		t.Fatalf("상한까지 읽었으면 넘게다: %+v", u)
	}
}

// TestRecordSessionMarkRefusesUnknownKind 는 모르는 종류를 원장에 쓰지 않는지 잠근다.
func TestRecordSessionMarkRefusesUnknownKind(t *testing.T) {
	s := newStore(t)
	seed(t, s, "p")
	err := s.Tx(context.Background(), func(tx *Tx) error {
		return tx.RecordSessionMark("p", "s", SessionMark{Kind: "session.beat", CC: "cc"}, time.Now())
	})
	if err == nil {
		t.Fatal("모르는 종류를 받았다")
	}
}

// TestAnswerFactsOfReadsTheTurnsCandidateAndConflict 는 상세의 채팅 답 칸이 그 차례 뒤의 마지막 후보 · 엇갈림만 읽는지 잠근다.
func TestAnswerFactsOfReadsTheTurnsCandidateAndConflict(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	seed(t, s, "p")
	mustItem(t, s, "p", "it-a")
	now := time.Now().UTC().Truncate(time.Second)
	rec := func(f func(tx *Tx) error) {
		t.Helper()
		if err := s.Tx(ctx, f); err != nil {
			t.Fatal(err)
		}
	}
	rec(func(tx *Tx) error {
		return tx.RecordAnswerCandidate("p", "it-a", "", AnswerCandidate{Turn: 1, Mark: 1, ID: "c00000001", Choice: "옛", Seq: 1}, now)
	})
	var turn int64
	if err := s.db.QueryRowContext(ctx, `SELECT MAX(id) FROM event`).Scan(&turn); err != nil {
		t.Fatal(err)
	}
	if f, err := s.AnswerFactsOf(ctx, "p", "it-a", turn); err != nil || f.Candidate != nil || f.Conflict != nil {
		t.Fatalf("차례 앞 후보는 안 읽는다: %+v, %v", f, err)
	}
	if f, err := s.AnswerFactsOf(ctx, "p", "it-a", 0); err != nil || f.Candidate != nil {
		t.Fatalf("차례 없음은 빈 칸이다: %+v, %v", f, err)
	}
	rec(func(tx *Tx) error {
		return tx.RecordAnswerCandidate("p", "it-a", "", AnswerCandidate{Turn: turn, Mark: 1, ID: "c0000000a", Choice: "A", Seq: 2, Quote: "A로"}, now)
	})
	rec(func(tx *Tx) error {
		return tx.RecordAnswerCandidate("p", "it-a", "", AnswerCandidate{Turn: turn, Mark: 1, ID: "c0000000b", Choice: "B", Seq: 3, Quote: "아니 B"}, now)
	})
	rec(func(tx *Tx) error {
		return tx.RecordAnswerConflict("p", "it-a", "", AnswerConflict{Turn: turn, Kept: "A", KeptVia: "board", Late: "B", LateVia: "chat",
			LateMachine: "m1", LateCC: "cc-1", Quote: "B로"}, now)
	})
	rec(func(tx *Tx) error { // 다른 카드의 엇갈림은 안 섞인다
		return tx.RecordAnswerConflict("p", "it-b", "", AnswerConflict{Turn: turn, Kept: "X", Late: "Y"}, now)
	})
	f, err := s.AnswerFactsOf(ctx, "p", "it-a", turn)
	if err != nil {
		t.Fatal(err)
	}
	if f.Candidate == nil || f.Candidate.Token != "c0000000b" || f.Candidate.Choice != "B" || f.Candidate.Quote != "아니 B" || f.Candidate.At.IsZero() {
		t.Fatalf("지금 후보는 마지막 것이다: %+v", f.Candidate)
	}
	if f.Conflict == nil || f.Conflict.Kept != "A" || f.Conflict.Late != "B" || f.Conflict.LateVia != "chat" || f.Conflict.Quote != "B로" {
		t.Fatalf("엇갈림: %+v", f.Conflict)
	}
}

// TestSessionMarkNULPassesTheCCIndex 는 대화 표지 · 프롬프트 앞부분의 글 값에 U+0000 이 와도(가림을 안 거친 store 직접 쓰기) 쓰기가 서는지
// 잠근다 - 증분 045 의 색인 식(payload::json ->> 'cc')은 쓰기마다 payload 를 풀고, 글 값의 \u0000 은 그 해석을 죽인다. 원장 칸 관문이
// 그 글 토큰을 바꿔 넣어야 표지 쓰기(와 같은 Tx 의 신호)가 산다.
func TestSessionMarkNULPassesTheCCIndex(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	seed(t, s, "p")
	sess, _, err := s.OpenSession(ctx, "p", "m1", "/w/A", "cc-1", "", time.Time{})
	if err != nil {
		t.Fatalf("세션 등록 실패: %v", err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	markTx(t, s, sess.ID, SessionMark{Kind: EventSessionAskMark, CC: "cc-1", Seq: 1, Shape: board.AskShapeYesNo, Head: "널\x00글"}, now)
	got, err := s.SessionMarksOf(ctx, []SessionConv{{Session: sess.ID, CC: "cc-1"}}, now)
	if c := got[sess.ID]; err != nil || c == nil || c.AskMark == nil {
		t.Fatalf("NUL 글 표지를 못 읽었다: %+v, %v", c, err)
	}
	headTx(t, s, sess.ID, "cc-1", 2, "앞\x00부분", now)
	got, err = s.SessionMarksOf(ctx, []SessionConv{{Session: sess.ID, CC: "cc-1"}}, now)
	if c := got[sess.ID]; err != nil || c == nil || len(c.Heads) != 1 {
		t.Fatalf("NUL 글 앞부분을 못 읽었다: %+v, %v", c, err)
	}
}
