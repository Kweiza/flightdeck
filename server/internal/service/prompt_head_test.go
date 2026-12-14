package service

import (
	"errors"
	"strings"
	"testing"

	"github.com/kweiza/flightdeck/internal/board"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/store"
)

// prompt 신호에 실린 프롬프트 앞부분은 같은 Tx 의 session.prompt_head 사건 하나다(대화 cc · 순번 · 가린 앞부분). prompt 가 아닌 신호 · 순번
// 없음 · 너무 긴 앞부분은 거절하고 아무것도 안 쓴다.
func TestBeatPromptRecordsTheRedactedHead(t *testing.T) {
	f := newAckFixture(t)
	proj := f.id["proj"]
	heads := func() int {
		return countRows(t, f.st, `SELECT count(*) FROM event WHERE kind = $1`, store.EventSessionPromptHead)
	}
	secret := "password: " + strings.Repeat("s3cr3t", 4)
	if err := f.s.BeatPrompt(ctx(), proj, "", model.SignalPrompt, nil, &PromptHead{Seq: 7, Head: "이 카드 먼저 " + secret}); err != nil {
		t.Fatal(err)
	}
	if err := f.s.BeatPrompt(ctx(), proj, "", model.SignalPrompt, nil, &PromptHead{Seq: 11, Head: `{"password":"s3cr3t s3cr3t"} 이거`}); err != nil {
		t.Fatal(err)
	}
	if n := heads(); n != 2 {
		t.Fatalf("prompt_head 사건 %d, want 2", n)
	}
	if n := countRows(t, f.st, `SELECT count(*) FROM event WHERE kind = $1 AND payload LIKE '%s3cr3t%'`, store.EventSessionPromptHead); n != 0 {
		t.Fatalf("prompt_head 원장에 원값이 남은 줄 %d", n)
	}
	if n := countRows(t, f.st, `SELECT count(*) FROM event WHERE kind = $1 AND payload NOT LIKE '%s3cr3t%'
		AND (payload::json ->> 'seq') = '7' AND (payload::json ->> 'cc') = 'cc-p' AND (payload::json ->> 'head') LIKE '이 카드 먼저%'`,
		store.EventSessionPromptHead); n != 1 {
		t.Fatalf("prompt_head 본문이 가린 앞부분 · cc · 순번이 아니다(맞는 줄 %d)", n)
	}
	for _, c := range []struct {
		name string
		kind model.SignalKind
		head PromptHead
	}{
		{"prompt 아닌 신호", model.SignalTool, PromptHead{Seq: 8, Head: "x"}},
		{"순번 없음", model.SignalPrompt, PromptHead{Head: "x"}},
		{"너무 긴 앞부분", model.SignalPrompt, PromptHead{Seq: 9, Head: strings.Repeat("가", answerQuoteMaxBytes)}},
	} {
		err := f.s.BeatPrompt(ctx(), proj, "", c.kind, nil, &c.head)
		var refused *RefusedError
		if !errors.As(err, &refused) {
			t.Fatalf("%s: %v, want 거절", c.name, err)
		}
	}
	if n := heads(); n != 2 {
		t.Fatalf("거절한 신호가 사건을 남겼다: %d", n)
	}
}

// notices 의 열린 물음 카드는 지금 차례의 후보 토큰을 싣는다(채팅 「예」 승격의 재료).
func TestNoticeAsksCarryTheCurrentCandidate(t *testing.T) {
	f := newAckFixture(t)
	proj := f.id["proj"]
	f.askCard(t, "p", "a", proj)
	f.beat(t, proj)
	in := f.chatIn(t, "a", board.ActCandidate, "가", proj, "cc-p", 1)
	in.Candidate = "c0000000a"
	if _, err := actResult(f.s.HumanAct(ownerDevice(), in)); err != nil {
		t.Fatal(err)
	}
	got := f.s.NoticeAsks(ownerDevice(), proj, "cc-p")
	if len(got.Open) != 1 || got.Open[0].Candidate != "c0000000a" {
		t.Fatalf("열린 물음 = %+v, 후보 토큰을 실어야 한다", got.Open)
	}
}
