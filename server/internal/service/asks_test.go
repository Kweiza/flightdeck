package service

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/board"
	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/store"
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
	f.askCard(t, "q", "q-null", "")   // 받을 세션 없음이지만 이 대화(p)의 pick 범위 밖 - 같은 대기열 판정이 거른다(범위는 프로젝트 쌍마다)
	f.askCard(t, "p", "a-chose", proj)
	f.askCard(t, "p", "a-closed", proj) // 고른 뒤 닫힌 카드 - 닫혀도 정정 대상이다
	f.askCard(t, "p", "a-sub-closed", sub)
	f.card(t, "a-plain", proj, false) // 차례 밖
	f.chooseOn(t, "p", "a-chose", "나 (추천)")
	f.chooseOn(t, "p", "a-closed", "가")
	f.chooseOn(t, "p", "a-sub-closed", "가")
	f.beat(t, proj)
	f.beat(t, sub)
	f.finish(t, proj, "a-closed")
	f.finish(t, sub, "a-sub-closed")
	if it := f.itemOf(t, "a-closed"); !it.State.Closed() {
		t.Fatalf("전제: a-closed 가 닫히지 않았다(%s)", it.State)
	}
	before := inboxLedger(t, f.st)

	got := f.s.NoticeAsks(ownerDevice(), proj, "cc-p")
	if got.ForCC != AsksForCCOK || got.Refused != "" || got.OpenTruncated || got.QueueTruncated || got.RecentTruncated || got.Unknown {
		t.Fatalf("증명이 선 부름의 표지 %+v", got)
	}
	if want := []string{"q/q-mine", "p/a-mine"}; !slices.Equal(askKeys(got.Open, cardKey), want) {
		t.Errorf("open %v, want %v - 이 대화가 물은 답 없는 차례만, 카드 생성 내림차순", askKeys(got.Open, cardKey), want)
	}
	if want := []string{"p/a-null"}; !slices.Equal(askKeys(got.QueueTakeable, cardKey), want) {
		t.Errorf("queue_takeable %v, want %v", askKeys(got.QueueTakeable, cardKey), want)
	}
	// 마지막 고르기 기록 내림차순 - 닫힌 카드도, 다른 대화가 물은 닫힌 카드는 아니다
	if want := []string{"p/a-closed", "p/a-chose"}; !slices.Equal(askKeys(got.RecentChosen, chosenKey), want) {
		t.Errorf("recent_chosen %v, want %v", askKeys(got.RecentChosen, chosenKey), want)
	} else {
		for i, wantChoice := range []string{"가", "나 (추천)"} {
			if c := got.RecentChosen[i]; c.View.Chosen != wantChoice || c.ChosenAt.IsZero() || c.Via != model.HumanActViaBoard || c.ViaCC != "" {
				t.Errorf("최근 고름 %s 의 보기 %q · 때 %v · 출처 %q/%q, want %q · board", chosenKey(c), c.View.Chosen, c.ChosenAt, c.Via,
					c.ViaCC, wantChoice)
			}
		}
	}
	if len(got.Open) == 2 {
		mine, open := got.Open[1], openTurnOf(t, f.st, "a-mine")
		wantOpts := []string{"가", "나 (추천)"}
		if mine.AskedTurn != open.Turn || mine.AskedMark != open.Mark || mine.AskedTurn == 0 || !slices.Equal(mine.Options, wantOpts) ||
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
	if want := []string{"p/a-other"}; !slices.Equal(askKeys(other.Open, cardKey), want) ||
		!slices.Equal(askKeys(other.RecentChosen, chosenKey), []string{"p/a-sub-closed"}) {
		t.Errorf("다른 대화의 open %v · recent_chosen %v, want %v · [p/a-sub-closed]", askKeys(other.Open, cardKey),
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

// 목록마다 상한(judge.AsksCap)을 넘으면 상한까지만 싣고 **그 목록의** 잘림 표지만 선다 - 열린 물음이 넘쳐도 최근 고름은 「다 보였다」고,
// 최근 고름이 넘쳐도 열린 물음은 「다 보였다」고 말한다.
func TestNoticeAsksTruncateEachListAtItsCap(t *testing.T) {
	f := newAckFixture(t)
	proj := f.id["proj"]
	flags := func(a *NoticeAsks) [3]bool { return [3]bool{a.OpenTruncated, a.QueueTruncated, a.RecentTruncated} }
	for i := range judge.AsksCap {
		f.askCard(t, "p", "a-"+string(rune('a'+i)), proj)
	}
	if got := f.s.NoticeAsks(ownerDevice(), proj, "cc-p"); len(got.Open) != judge.AsksCap || flags(got) != [3]bool{} {
		t.Fatalf("상한까지: open %d · 잘림 %v, want %d · 없음", len(got.Open), flags(got), judge.AsksCap)
	}
	f.askCard(t, "p", "a-over", proj)
	if got := f.s.NoticeAsks(ownerDevice(), proj, "cc-p"); len(got.Open) != judge.AsksCap || flags(got) != [3]bool{true, false, false} {
		t.Fatalf("open 상한 넘음: open %d · 잘림 %v, want %d · open 만", len(got.Open), flags(got), judge.AsksCap)
	}

	// 아홉 장을 다 고르면 열린 물음은 비고 최근 고름이 상한을 넘는다
	for i := range judge.AsksCap {
		f.chooseOn(t, "p", "a-"+string(rune('a'+i)), "가")
	}
	f.chooseOn(t, "p", "a-over", "가")
	if got := f.s.NoticeAsks(ownerDevice(), proj, "cc-p"); len(got.RecentChosen) != judge.AsksCap || len(got.Open) != 0 ||
		flags(got) != [3]bool{false, false, true} {
		t.Fatalf("recent_chosen 상한 넘음: recent %d · open %d · 잘림 %v, want %d · 0 · recent 만", len(got.RecentChosen), len(got.Open),
			flags(got), judge.AsksCap)
	} else if got.RecentChosen[0].Item != "a-over" {
		t.Errorf("최근 고름의 맨 앞 %s, want 마지막에 고른 a-over", got.RecentChosen[0].Item)
	}
}

// 후보 읽기 상한(judge.AskCandidateReadMax)에 닿으면 그 읽기를 쓰는 목록의 잘림이다: 열린 물음 후보(open · queue_takeable 이 나눠 쓴다)가
// 넘치면 이 대화의 더 오래된 물음은 안 보여도 잘림이 선다. 최근 고름 후보(고르기 기록)가 넘치면 recent_chosen 만 잘림이다.
func TestNoticeAsksTruncateAtTheCandidateRead(t *testing.T) {
	f := newAckFixture(t)
	proj := f.id["proj"]
	f.askCard(t, "p", "a-old", proj)
	newer := time.Now().Add(time.Hour).UTC().Format(model.StampLayout)
	rawExec(t, f.st, fmt.Sprintf(`INSERT INTO item(project, id, title, body, labels, assignee, created_at)
		SELECT 'p', 'bulk-' || g, 't', 'b', '["%s"]', 'owner', '%s' FROM generate_series(1, %d) g`, judge.StatusHuman, newer, judge.AskCandidateReadMax))
	got := f.s.NoticeAsks(ownerDevice(), proj, "cc-p")
	if !got.OpenTruncated || !got.QueueTruncated || got.RecentTruncated || got.Unknown || len(got.Open) != 0 {
		t.Fatalf("열린 물음 후보 상한: open %v · 잘림 %v/%v/%v, want 빈 open · open · queue 잘림", askKeys(got.Open, cardKey),
			got.OpenTruncated, got.QueueTruncated, got.RecentTruncated)
	}
	rawExec(t, f.st, `DELETE FROM item WHERE id LIKE 'bulk-%'`)
	if got := f.s.NoticeAsks(ownerDevice(), proj, "cc-p"); got.OpenTruncated || len(got.Open) != 1 {
		t.Fatalf("대조군: open %v · 잘림 %v", askKeys(got.Open, cardKey), got.OpenTruncated)
	}

	// 창 밖 고르기 기록은 후보 읽기에 안 든다 - 상한을 넘게 쌓여도 잘림이 아니다
	old := time.Now().Add(-judge.AskChosenWindow - time.Hour).UTC().Format(model.StampLayout)
	rawExec(t, f.st, fmt.Sprintf(`INSERT INTO event(at, project, kind, payload)
		SELECT '%s', 'p', 'item.human_act', '{"item":"old-' || g || '","mode":"choose","judgment":"x"}' FROM generate_series(1, %d) g`,
		old, judge.AskCandidateReadMax+1))
	if got := f.s.NoticeAsks(ownerDevice(), proj, "cc-p"); got.RecentTruncated || got.Unknown {
		t.Fatalf("창 밖 기록이 최근 고름 후보 읽기를 채웠다: %+v", got)
	}
	now := time.Now().UTC().Format(model.StampLayout)
	rawExec(t, f.st, fmt.Sprintf(`INSERT INTO event(at, project, kind, payload)
		SELECT '%s', 'p', 'item.human_act', '{"item":"gone-' || g || '","mode":"choose","judgment":"x"}' FROM generate_series(1, %d) g`,
		now, judge.AskCandidateReadMax+1))
	got = f.s.NoticeAsks(ownerDevice(), proj, "cc-p")
	if got.OpenTruncated || got.QueueTruncated || !got.RecentTruncated || got.Unknown || len(got.Open) != 1 {
		t.Fatalf("최근 고름 후보 상한: open %d · 잘림 %v/%v/%v, want open 1 · recent 만", len(got.Open), got.OpenTruncated,
			got.QueueTruncated, got.RecentTruncated)
	}
}

// 물은 차례 값과 /act 표지는 다른 값이다: 넘긴 카드는 asked_mark(넘기기 기록) ≠ asked_turn(처음 진입) = view.turn, 옮긴 카드는
// asked_turn(옛 프로젝트의 처음 진입 - 이동이 잇는다) ≠ view.turn(새 프로젝트에 이어 남긴 진입) = asked_mark. 셋을 섞으면 어느 한 카드에서
// 갈린다.
func TestNoticeAsksCarryTheAskedTurnApartFromTheView(t *testing.T) {
	f := newAckFixture(t)
	proj, sub := f.id["proj"], f.id["sub"]
	f.askCard(t, "p", "h-handed", sub) // sub 가 물었고 사람이 proj 로 넘긴다
	f.askCard(t, "p", "h-moved", proj) // proj 가 물었고 q 로 옮긴다
	f.beat(t, proj)
	f.beat(t, sub)
	if _, err := f.hand(ctx(), proj, "cc-p", "", handCard(t, f.st, "h-handed")); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.MoveItem(ctx(), MoveInput{Project: "p", ItemID: "h-moved", To: "q"}); err != nil {
		t.Fatal(err)
	}
	got := f.s.NoticeAsks(ownerDevice(), proj, "cc-p")
	byKey := map[string]AskCard{}
	for _, c := range got.Open {
		byKey[cardKey(c)] = c
	}
	for _, tc := range []struct {
		project, item string
		want          func(open judge.AskedOpen, view int64) bool // 시험의 전제 - 세 값이 실제로 갈린다
	}{
		{"p", "h-handed", func(o judge.AskedOpen, v int64) bool { return o.Mark != o.Turn && o.Turn == v }},
		{"q", "h-moved", func(o judge.AskedOpen, v int64) bool { return o.Turn != v && o.Mark == v }},
	} {
		c, ok := byKey[tc.project+"/"+tc.item]
		if !ok {
			t.Errorf("%s/%s 가 open 에 없다: %v", tc.project, tc.item, askKeys(got.Open, cardKey))
			continue
		}
		var open judge.AskedOpen
		if err := f.st.Tx(ctx(), func(tx *store.Tx) (err error) { open, err = tx.AskedTurn(tc.project, tc.item); return err }); err != nil {
			t.Fatal(err)
		}
		shown, err := f.s.ShowItem(ctx(), ShowInput{Project: tc.project, ItemID: tc.item})
		if err != nil || shown.View == nil {
			t.Fatal(err)
		}
		if !tc.want(open, shown.View.Turn) {
			t.Fatalf("전제: %s 의 차례 %d · 세대 %d · 표지 차례 %d 가 안 갈린다", tc.item, open.Turn, open.Mark, shown.View.Turn)
		}
		if c.AskedTurn != open.Turn || c.AskedMark != open.Mark || c.View != *shown.View {
			t.Errorf("%s: asked_turn %d · asked_mark %d · view %+v, want %d · %d · %+v", tc.item, c.AskedTurn, c.AskedMark, c.View,
				open.Turn, open.Mark, *shown.View)
		}
	}
}

// 고른 출처는 동작 기록에서 읽는다: 출처를 적지 않은 기록(지금의 보드 고르기 · 이 칸 앞의 기록)과 모르는 값은 board, 채팅 기록은 chat 과
// 그 답을 쓴 대화의 cc 다. 기록은 원장에 직접 넣는다(채팅 고르기를 쓰는 길은 아직 없다 - 마지막 동작 기록을 출처 칸만 바꿔 하나 더 남긴다).
func TestNoticeAsksReadTheChoiceViaFromTheActRecord(t *testing.T) {
	f := newAckFixture(t)
	proj := f.id["proj"]
	f.askCard(t, "p", "v", proj)
	f.chooseOn(t, "p", "v", "가")
	f.beat(t, proj)
	viaOf := func() (string, string) {
		got := f.s.NoticeAsks(ownerDevice(), proj, "cc-p")
		if len(got.RecentChosen) != 1 {
			t.Fatalf("recent_chosen %v", askKeys(got.RecentChosen, chosenKey))
		}
		return got.RecentChosen[0].Via, got.RecentChosen[0].ViaCC
	}
	set := func(patch string) {
		rawExec(t, f.st, `INSERT INTO event(at, project, session_id, kind, payload)
			SELECT at, project, session_id, kind, (payload::jsonb - 'via' - 'cc' || '`+patch+`'::jsonb)::text FROM event
			WHERE kind = 'item.human_act' AND payload::jsonb->>'item' = 'v' ORDER BY id DESC LIMIT 1`)
	}
	if via, cc := viaOf(); via != model.HumanActViaBoard || cc != "" {
		t.Errorf("출처 없는 기록: %q/%q, want board", via, cc)
	}
	set(`{"via":"chat","cc":"cc-p"}`)
	if via, cc := viaOf(); via != model.HumanActViaChat || cc != "cc-p" {
		t.Errorf("채팅 기록: %q/%q, want chat/cc-p", via, cc)
	}
	set(`{"via":"tool","cc":"cc-p"}`)
	if via, cc := viaOf(); via != model.HumanActViaBoard || cc != "" {
		t.Errorf("모르는 출처: %q/%q, want board(cc 없음)", via, cc)
	}
}

// 하위 기한을 넘으면 asks 는 모름이다(for_cc unknown · asks_unknown · 빈 목록) - 「없음」으로 내지 않는다.
func TestNoticeAsksAreUnknownPastTheBudget(t *testing.T) {
	f := newAckFixture(t)
	proj := f.id["proj"]
	f.askCard(t, "p", "a-mine", proj)
	f.s.asksBudget = time.Nanosecond
	got := f.s.NoticeAsks(ownerDevice(), proj, "cc-p")
	if got.ForCC != AsksForCCUnknown || !got.Unknown || len(got.Open)+len(got.QueueTakeable)+len(got.RecentChosen) != 0 || got.Open == nil {
		t.Fatalf("기한 넘음: %+v", got)
	}
	f.s.asksBudget = 0
	if got := f.s.NoticeAsks(ownerDevice(), proj, "cc-p"); got.Unknown || got.ForCC != AsksForCCOK || len(got.Open) != 1 {
		t.Fatalf("대조군: %+v", got)
	}
}

// 다시 물은 카드(그 차례의 마지막 동작이 이제 그 고르기가 아니다)는 고르기 기록이 창 안이어도 recent_chosen 에 안 실리고, 상한은 실릴 카드에만
// 잰다 - 상한 뒤에 다시 물은 카드가 있어도 잘림이 아니다(그 카드는 열린 물음으로 돌아간다).
func TestNoticeAsksSkipAReaskedChoiceBeforeTheCap(t *testing.T) {
	f := newAckFixture(t)
	proj := f.id["proj"]
	f.askCard(t, "p", "r-old", proj)
	f.chooseOn(t, "p", "r-old", "가")
	for i := range judge.AsksCap {
		id := "a-" + string(rune('a'+i))
		f.askCard(t, "p", id, proj)
		f.chooseOn(t, "p", id, "가")
	}
	if got := f.s.NoticeAsks(ownerDevice(), proj, "cc-p"); !got.RecentTruncated {
		t.Fatalf("상한 + 1 장을 고르면 recent_chosen 잘림이어야 한다(시험 재료): %d", len(got.RecentChosen))
	}
	if _, err := f.s.SetLabels(sharedCtx(), LabelInput{Project: "p", ItemID: "r-old", Add: []string{judge.StatusHuman}}); err != nil {
		t.Fatal(err)
	}
	if v := f.shownView(t, "r-old"); v.Chosen != "" || v.HumanState != board.HumanTodo {
		t.Fatalf("다시 물은 뒤 표지 %+v", v)
	}
	got := f.s.NoticeAsks(ownerDevice(), proj, "cc-p")
	if slices.Contains(askKeys(got.RecentChosen, chosenKey), "p/r-old") || len(got.RecentChosen) != judge.AsksCap {
		t.Errorf("다시 물은 카드가 recent_chosen 에 실렸다: %v", askKeys(got.RecentChosen, chosenKey))
	}
	if got.RecentTruncated {
		t.Errorf("상한 뒤의 다시 물은 카드가 recent_chosen 잘림을 세웠다")
	}
	if len(got.Open) != 1 || got.Open[0].Item != "r-old" {
		t.Errorf("다시 물은 카드는 열린 물음이어야 한다: %+v", got.Open)
	}
}
