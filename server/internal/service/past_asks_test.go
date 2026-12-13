package service

import (
	"context"
	"slices"
	"testing"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/judge"
)

// 옛 대화 역조회(GET /api/v1/asks?for_cc=): 부른 대화를 (토큰의 기계, 옛 cc)로 둔 notices asks 와 같은 관문 · 같은 전달 줄 읽기다. 기기 토큰이고
// 그 기계의 대화(세션 행 또는 대화 관측)일 때만 서고, 원장을 쓰지 않는다.

func pastKeys(p *PastAsks) (open, deliv []string) {
	open = askKeys(p.Open, cardKey)
	deliv = askKeys(p.Deliveries, func(d AskDelivery) string { return d.Project + "/" + d.Item })
	return open, deliv
}

func TestPastAsksCarryTheOldConversationsShare(t *testing.T) {
	f := newAckFixture(t)
	proj, sub := f.id["proj"], f.id["sub"]
	f.askCard(t, "p", "a-mine", proj)
	f.askCard(t, "q", "q-mine", proj)
	f.askCard(t, "p", "a-other", sub)
	f.askCard(t, "p", "a-null", "") // 받을 세션 없음 - 옛 대화의 몫이 아니다(대기열 인수 후보는 가르지 않는다)
	f.askCard(t, "p", "a-chose", proj)
	f.beat(t, proj)
	f.beat(t, sub)
	f.chooseOn(t, "p", "a-chose", "가") // 보드 답 - 옛 대화가 받을 전달 줄
	before := inboxLedger(t, f.st)

	got, err := f.s.PastAsks(ownerDevice(), "cc-p")
	if err != nil {
		t.Fatal(err)
	}
	open, deliv := pastKeys(got)
	if got.ForCC != AsksForCCOK || got.Refused != "" || got.OpenTruncated || got.DeliveriesTruncated {
		t.Fatalf("증명이 선 역조회의 표지 %+v", got)
	}
	if want := []string{"q/q-mine", "p/a-mine"}; !slices.Equal(open, want) {
		t.Errorf("open %v, want %v - 옛 대화가 물은 답 없는 차례만", open, want)
	}
	if want := []string{"p/a-chose"}; !slices.Equal(deliv, want) {
		t.Errorf("deliveries %v, want %v - 옛 대화가 받을 보드 답", deliv, want)
	}
	if after := inboxLedger(t, f.st); after != before {
		t.Errorf("역조회가 원장을 썼다(%s → %s)", before, after)
	}

	// 옛 대화의 생존과 무관하다 - 마지막 관측이 오래돼 대기열로 열린 차례도 그 대화 몫이다(관문 5층).
	f.clk.add(2 * judge.AskerGrace)
	if late, err := f.s.PastAsks(ownerDevice(), "cc-p"); err != nil || !slices.Equal(askKeys(late.Open, cardKey), []string{"q/q-mine", "p/a-mine"}) {
		t.Errorf("관측이 낡은 옛 대화의 open %v (%v), want 그대로", askKeys(late.Open, cardKey), err)
	}
}

// /clear 가 세션 행의 cc 를 갈아끼워도(rekey - 창 비콘이 선 기계) 그 대화가 이 기계에서 남긴 관측으로 증명이 선다. 관측도 없으면 거절이다.
func TestPastAsksProveARekeyedConversationByItsObservation(t *testing.T) {
	f := newAckFixture(t)
	proj := f.id["proj"]
	f.askCard(t, "p", "a-mine", proj)
	if _, err := f.s.Rekey(ownerDevice(), proj, "cc-p2"); err != nil {
		t.Fatal(err)
	}
	if got, err := f.s.PastAsks(ownerDevice(), "cc-p"); err != nil || got.ForCC != AsksForCCRefused || got.Refused != string(judge.AsksUnproven) {
		t.Fatalf("세션 행도 관측도 없는 옛 cc: %+v (%v), want refused unproven", got, err)
	}
	// 관측을 남긴 뒤 rekey 한 대화(신호는 그 행의 그때 cc 로 적힌다)
	g := newAckFixture(t)
	gp := g.id["proj"]
	g.askCard(t, "p", "a-mine", gp)
	g.beat(t, gp)
	if _, err := g.s.Rekey(ownerDevice(), gp, "cc-p2"); err != nil {
		t.Fatal(err)
	}
	got, err := g.s.PastAsks(ownerDevice(), "cc-p")
	if err != nil || got.ForCC != AsksForCCOK || !slices.Equal(askKeys(got.Open, cardKey), []string{"p/a-mine"}) {
		t.Errorf("관측이 남은 rekey 된 옛 cc: %+v (%v), want ok · [p/a-mine]", got, err)
	}
}

func TestPastAsksRefuseOutsideTheMachine(t *testing.T) {
	f := newAckFixture(t)
	proj := f.id["proj"]
	f.askCard(t, "p", "a-mine", proj)
	f.beat(t, proj)
	shared := auth.WithPrincipal(context.Background(), auth.Principal{Kind: auth.KindShared})
	for _, tc := range []struct {
		name string
		c    context.Context
		cc   string
		want judge.AsksRefusal
	}{
		{"이 기계의 대화(대조군)", ownerDevice(), "cc-p", ""},
		{"다른 기계의 토큰", farDevice(), "cc-p", judge.AsksUnproven},
		{"원장에 없는 대화", ownerDevice(), "cc-none", judge.AsksUnproven},
		{"기기 토큰이 아님", shared, "cc-p", judge.AsksNoDevice},
	} {
		got, err := f.s.PastAsks(tc.c, tc.cc)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		wantForCC, wantOpen := AsksForCCOK, 1
		if tc.want != "" {
			wantForCC, wantOpen = AsksForCCRefused, 0
		}
		if got.ForCC != wantForCC || got.Refused != string(tc.want) || len(got.Open) != wantOpen || got.Open == nil || got.Deliveries == nil {
			t.Errorf("%s: %+v, want for_cc %s · 거절 %q · open %d · 빈 배열", tc.name, got, wantForCC, tc.want, wantOpen)
		}
	}
}
