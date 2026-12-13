package service

import (
	"context"
	"slices"
	"strconv"
	"testing"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/judge"
)

// 옛 대화 역조회(GET /api/v1/asks?for_cc=): 부른 대화를 (토큰의 기계, 옛 cc)로 둔 notices asks 와 같은 관문 · 같은 전달 줄 읽기다. 기기 토큰이고
// 그 기계의 대화(세션 행 또는 대화 관측)일 때만 서고, 원장을 쓰지 않는다.

// pastCounts 는 역조회의 프로젝트별 카드 수를 「프로젝트:수」로 늘어놓은 것이다(응답 순 - 프로젝트 순).
func pastCounts(p *PastAsks) []string {
	out := []string{}
	for _, c := range p.Projects {
		out = append(out, c.Project+":"+strconv.Itoa(c.Cards))
	}
	return out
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
	if got.ForCC != AsksForCCOK || got.Refused != "" || got.Truncated {
		t.Fatalf("증명이 선 역조회의 표지 %+v", got)
	}
	// p: 물은 답 없는 차례 a-mine + 받을 보드 답 a-chose(남의 대화 a-other · 받을 세션 없는 a-null 은 아니다), q: q-mine
	if want := []string{"p:2", "q:1"}; !slices.Equal(pastCounts(got), want) {
		t.Errorf("프로젝트별 수 %v, want %v", pastCounts(got), want)
	}
	if after := inboxLedger(t, f.st); after != before {
		t.Errorf("역조회가 원장을 썼다(%s → %s)", before, after)
	}

	// 옛 대화의 생존과 무관하다 - 마지막 관측이 오래돼 대기열로 열린 차례도 그 대화 몫이다(관문 5층).
	f.clk.add(2 * judge.AskerGrace)
	if late, err := f.s.PastAsks(ownerDevice(), "cc-p"); err != nil || !slices.Equal(pastCounts(late), []string{"p:2", "q:1"}) {
		t.Errorf("관측이 낡은 옛 대화의 수 %v (%v), want 그대로", pastCounts(late), err)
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
	if err != nil || got.ForCC != AsksForCCOK || !slices.Equal(pastCounts(got), []string{"p:1"}) {
		t.Errorf("관측이 남은 rekey 된 옛 cc: %+v (%v), want ok · [p:1]", got, err)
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
		wantForCC, wantCounts := AsksForCCOK, []string{"p:1"}
		if tc.want != "" {
			wantForCC, wantCounts = AsksForCCRefused, []string{}
		}
		if got.ForCC != wantForCC || got.Refused != string(tc.want) || !slices.Equal(pastCounts(got), wantCounts) || got.Projects == nil {
			t.Errorf("%s: %+v, want for_cc %s · 거절 %q · 수 %v · 빈 배열", tc.name, got, wantForCC, tc.want, wantCounts)
		}
	}
}

// 카드 수는 (프로젝트, 카드)마다 한 장이다 - 열린 물음과 안 닿은 보드 답에 같은 카드가 함께 실려도 한 장, 프로젝트 순.
func TestPastAskProjectsCountEachCardOnce(t *testing.T) {
	open := []AskCard{{Project: "q", Item: "x"}, {Project: "p", Item: "a"}}
	deliv := []AskDelivery{{Project: "p", Item: "a"}, {Project: "p", Item: "b"}}
	got := pastCounts(&PastAsks{Projects: pastAskProjects(open, deliv)})
	if want := []string{"p:2", "q:1"}; !slices.Equal(got, want) {
		t.Fatalf("수 %v, want %v", got, want)
	}
}

// 잘림은 두 읽기 가운데 하나라도 상한에 닿았을 때다(열린 물음 · 안 닿은 보드 답 각각).
func TestPastAsksOfTruncatesOnEitherList(t *testing.T) {
	for _, tc := range []struct {
		open, deliv, want bool
	}{{false, false, false}, {true, false, true}, {false, true, true}} {
		if _, got := pastAsksOf(&NoticeAsks{OpenTruncated: tc.open, DeliveriesTruncated: tc.deliv}); got != tc.want {
			t.Errorf("open %v · deliveries %v 잘림: %v, want %v", tc.open, tc.deliv, got, tc.want)
		}
	}
}
