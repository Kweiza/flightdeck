package service

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
)

// notices 의 asks: 부른 대화 (세션 행, cc) 가 그 기기 토큰의 행 · 지금 대화일 때만 싣고, 몫은 카드마다 「그 대화가 지금 pick 하면」의 물은
// 차례 관문(수신함 가르기와 같은 함수)으로 가른다. 경계는 원장 전체(항목마다 프로젝트), 조회는 원장을 쓰지 않는다.

const askBody = "### 질문\n무엇으로 할까\n### 보기: 가\n첫 길\n### 보기: 나 (추천)\n둘째 길\n선택: 가 | 나 (추천)\n"

// askCard 는 프로젝트 project 에 세션 asker 가 만든 사람 차례 카드(결정 꼴 본문)를 연다. asker 가 비면 물은 세션 「없음」이다.
func (f *gateFixture) askCard(t *testing.T, project, id, asker string) {
	t.Helper()
	it := model.Item{Project: project, ID: id, Title: "t-" + id, Body: askBody, CreatedSession: asker, CreatedAt: time.Now(),
		Labels: []string{judge.StatusHuman}, Assignee: "owner"}
	if err := f.st.AddItem(context.Background(), it); err != nil {
		t.Fatal(err)
	}
}

// chooseOn 은 보드의 고르기다(HumanAct - 사람 상태 human-done · 고르기 노트 한 Tx).
func (f *gateFixture) chooseOn(t *testing.T, project, id, choice string) {
	t.Helper()
	shown, err := f.s.ShowItem(ctx(), ShowInput{Project: project, ItemID: id})
	if err != nil || shown.View == nil {
		t.Fatalf("%s/%s 표지: %v", project, id, err)
	}
	in := choose(id, choice, *shown.View)
	in.Project = project
	if _, err := f.s.HumanAct(ctx(), in); err != nil {
		t.Fatalf("%s/%s 고르기: %v", project, id, err)
	}
}

func askKeys[T any](cards []T, key func(T) string) []string {
	out := []string{}
	for _, c := range cards {
		out = append(out, key(c))
	}
	return out
}

func cardKey(c AskCard) string     { return c.Project + "/" + c.Item }
func chosenKey(c AskChosen) string { return c.Project + "/" + c.Item }

func TestNoticeAsksCarryOnlyThisConversationsShare(t *testing.T) {
	f := newAckFixture(t)
	proj, sub := f.id["proj"], f.id["sub"]
	f.askCard(t, "p", "a-mine", proj)
	f.askCard(t, "q", "q-mine", proj) // 같은 대화가 다른 프로젝트에 만든 카드 - 경계는 원장 전체다
	f.askCard(t, "p", "a-other", sub) // 살아 있는 다른 대화의 몫
	f.askCard(t, "p", "a-null", "")   // 받을 세션 없음 - 이 조정 대화가 대기열에서 집을 수 있다
	f.askCard(t, "p", "a-chose", proj)
	f.card(t, "a-plain", proj, false) // 차례 밖
	f.chooseOn(t, "p", "a-chose", "나 (추천)")
	f.beat(t, proj)
	f.beat(t, sub)
	before := inboxLedger(t, f.st)

	got := f.s.NoticeAsks(ownerDevice(), proj, "cc-p")
	if got.ForCC != AsksForCCOK || got.Refused != "" || got.Truncated || got.Unread {
		t.Fatalf("증명이 선 부름의 표지 %+v", got)
	}
	if want := []string{"q/q-mine", "p/a-mine"}; !slices.Equal(askKeys(got.Open, cardKey), want) {
		t.Errorf("open %v, want %v - 이 대화가 물은 답 없는 차례만, 카드 생성 내림차순", askKeys(got.Open, cardKey), want)
	}
	if want := []string{"p/a-null"}; !slices.Equal(askKeys(got.QueueTakeable, cardKey), want) {
		t.Errorf("queue_takeable %v, want %v", askKeys(got.QueueTakeable, cardKey), want)
	}
	if want := []string{"p/a-chose"}; !slices.Equal(askKeys(got.RecentChosen, chosenKey), want) {
		t.Errorf("recent_chosen %v, want %v", askKeys(got.RecentChosen, chosenKey), want)
	} else if c := got.RecentChosen[0]; c.View.Chosen != "나 (추천)" || c.ChosenAt.IsZero() {
		t.Errorf("최근 고름의 보기 %q · 때 %v", c.View.Chosen, c.ChosenAt)
	}
	if len(got.Open) == 2 {
		mine, open := got.Open[1], openTurnOf(t, f.st, "a-mine")
		wantOpts := []string{"가", "나 (추천)"}
		if mine.Turn != open.Turn || mine.Mark != open.Mark || mine.Turn == 0 || !slices.Equal(mine.Options, wantOpts) ||
			mine.OptsHash != judge.OptsHash(wantOpts) || mine.Recommend != "나 (추천)" || mine.Title != "t-a-mine" {
			t.Errorf("물음 카드 %+v, want 차례 %d · 세대 %d · 보기 %v · 추천 「나 (추천)」", mine, open.Turn, open.Mark, wantOpts)
		}
		shown, err := f.s.ShowItem(ctx(), ShowInput{Project: "p", ItemID: "a-mine"})
		if err != nil || shown.View == nil || *shown.View != mine.View {
			t.Errorf("물음 카드의 표지 %+v, want 상세의 표지 %+v (%v)", mine.View, shown.View, err)
		}
	}
	if after := inboxLedger(t, f.st); after != before {
		t.Errorf("조회가 원장을 썼다(%s → %s)", before, after)
	}

	// 다른 대화(sub)로 부르면 그 대화 몫만 - 이 대화의 카드는 안 실린다
	other := f.s.NoticeAsks(ownerDevice(), sub, "cc-s")
	if want := []string{"p/a-other"}; !slices.Equal(askKeys(other.Open, cardKey), want) || len(other.RecentChosen) != 0 {
		t.Errorf("다른 대화의 open %v · recent_chosen %v, want %v · 없음", askKeys(other.Open, cardKey),
			askKeys(other.RecentChosen, chosenKey), want)
	}

	// 대기열 인수 후보는 pick 대기열 판정이 선 것만이다 - 사람이 연 조정 대화가 아닌 세션(무인)은 받을 세션 없는 답을 맡지 못한다
	no := false
	wk, err := f.s.OpenSession(ctx(), OpenSessionInput{Project: "p", MachineID: "m", Hostname: "m", Worktree: "/w/wk", CCSessionID: "cc-w",
		Harness: model.HarnessClaude, Attended: &no})
	if err != nil {
		t.Fatal(err)
	}
	if w := f.s.NoticeAsks(ownerDevice(), wk.Session.ID, "cc-w"); w.ForCC != AsksForCCOK || len(w.QueueTakeable) != 0 {
		t.Errorf("무인 세션의 queue_takeable %v, want 없음(%+v)", askKeys(w.QueueTakeable, cardKey), w)
	}

	// 고름은 창(24시간) 밖이면 안 실린다
	f.clk.add(judge.AskChosenWindow + time.Minute)
	if late := f.s.NoticeAsks(ownerDevice(), proj, "cc-p"); len(late.RecentChosen) != 0 {
		t.Errorf("창 밖 고름이 실렸다: %v", askKeys(late.RecentChosen, chosenKey))
	}
}

// 증명이 안 서면(다른 기계 토큰 · 행의 지금 cc 가 아님 · 없는 행 · 기기 토큰 아님) 목록은 비고 거절 표지가 실린다.
func TestNoticeAsksRefuseAnUnprovenConversation(t *testing.T) {
	f := newAckFixture(t)
	proj := f.id["proj"]
	f.askCard(t, "p", "a-mine", proj)
	shared := auth.WithPrincipal(context.Background(), auth.Principal{Kind: auth.KindShared})
	for _, tc := range []struct {
		name          string
		c             context.Context
		session, cc   string
		want          judge.AsksRefusal
		wantOpenCount int
	}{
		{"증명이 선다(대조군)", ownerDevice(), proj, "cc-p", "", 1},
		{"다른 기계의 토큰", farDevice(), proj, "cc-p", judge.AsksUnproven, 0},
		{"행의 지금 cc 가 아님", ownerDevice(), proj, "cc-s", judge.AsksUnproven, 0},
		{"없는 세션 행", ownerDevice(), "no-such-session", "cc-p", judge.AsksUnproven, 0},
		{"기기 토큰이 아님", shared, proj, "cc-p", judge.AsksNoDevice, 0},
	} {
		got := f.s.NoticeAsks(tc.c, tc.session, tc.cc)
		wantForCC := AsksForCCOK
		if tc.want != "" {
			wantForCC = AsksForCCRefused
		}
		if got.ForCC != wantForCC || got.Refused != string(tc.want) || len(got.Open) != tc.wantOpenCount ||
			len(got.QueueTakeable)+len(got.RecentChosen) != 0 || got.Open == nil || got.QueueTakeable == nil || got.RecentChosen == nil {
			t.Errorf("%s: %+v, want for_cc %s · 거절 %q · open %d · 빈 배열", tc.name, got, wantForCC, tc.want, tc.wantOpenCount)
		}
	}
}

// 목록마다 상한(judge.AsksCap)을 넘으면 상한까지만 싣고 asks_truncated 다.
func TestNoticeAsksTruncateAtTheCap(t *testing.T) {
	f := newAckFixture(t)
	proj := f.id["proj"]
	for i := range judge.AsksCap {
		f.askCard(t, "p", "a-"+string(rune('a'+i)), proj)
	}
	if got := f.s.NoticeAsks(ownerDevice(), proj, "cc-p"); len(got.Open) != judge.AsksCap || got.Truncated {
		t.Fatalf("상한까지: open %d · 잘림 %v, want %d · 아님", len(got.Open), got.Truncated, judge.AsksCap)
	}
	f.askCard(t, "p", "a-over", proj)
	if got := f.s.NoticeAsks(ownerDevice(), proj, "cc-p"); len(got.Open) != judge.AsksCap || !got.Truncated {
		t.Fatalf("상한 넘음: open %d · 잘림 %v, want %d · 잘림", len(got.Open), got.Truncated, judge.AsksCap)
	}
}
