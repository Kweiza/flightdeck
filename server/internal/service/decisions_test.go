package service

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/board"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/store"
)

// decisionsFixture 는 결정 화면 시험의 원장이다: 프로젝트 p(카드 c1) · q(카드 c1 · qc), 계정 alice. 판단은 store 로 바로 쓴다(쓴 사람은
// 요청 주체에서 온다 - auth 주체를 실은 ctx).
func decisionsFixture(t *testing.T) (*Service, *store.Store) {
	t.Helper()
	s, st := newSvc(t)
	repo := newRepo(t)
	openSession(t, s, "p", repo, repo, "cc-p", "트랙")
	repoQ := newRepo(t)
	openSession(t, s, "q", repoQ, repoQ, "cc-q", "트랙")
	if _, err := st.DB().ExecContext(ctx(), `INSERT INTO account(id, login, display_name, role, created_at) VALUES
		('alice', 'alice', 'Alice', 'member', '2026-01-01T00:00:00.000000Z')`); err != nil {
		t.Fatal(err)
	}
	addItem(t, s, "p", "c1", nil, nil)
	addItem(t, s, "q", "c1", nil, nil)
	addItem(t, s, "q", "qc", nil, nil)
	alice := auth.WithPrincipal(ctx(), auth.Principal{Kind: auth.KindDevice, AccountID: "alice", MachineID: "m1"})
	day := func(d int) time.Time { return time.Date(2026, 2, d, 9, 0, 0, 0, time.UTC) }
	for _, w := range []struct {
		ctx context.Context
		j   model.Judgment
	}{
		{alice, model.Judgment{ID: "d-old", Project: "p", At: day(1), Kind: model.JudgmentDecision, Title: "옛 결정", Body: "배포는 금요일",
			Links: []model.JudgmentLink{{TargetKind: "item", TargetID: "c1"}}}},
		{alice, model.Judgment{ID: "d-new", Project: "p", At: day(2), Kind: model.JudgmentDecision, Title: "정정 결정", Body: "배포는 목요일",
			Supersedes: "d-old", Links: []model.JudgmentLink{{TargetKind: "item", TargetID: "c1", TargetProject: "q"}}}},
		{ctx(), model.Judgment{ID: "d-anon", Project: "p", At: day(3), Kind: model.JudgmentDecision, Title: strings.Repeat("제", 400),
			Body: strings.Repeat("본", 5000)}},
		{alice, model.Judgment{ID: "h-p", Project: "p", At: day(4), Kind: model.JudgmentHandoff, Title: "넘김", Body: "배포 넘김"}},
		{alice, model.Judgment{ID: "d-q", Project: "q", At: day(5), Kind: model.JudgmentDecision, Title: "q 의 결정", Body: "배포는 q 에서",
			Links: []model.JudgmentLink{{TargetKind: "item", TargetID: "c1"}}}},
	} {
		if _, err := st.AddJudgment(w.ctx, w.j); err != nil {
			t.Fatal(err)
		}
	}
	return s, st
}

func decisionIDs(v DecisionsView) []string {
	var ids []string
	for _, r := range v.Results {
		ids = append(ids, r.ID)
	}
	return ids
}

// TestDecisionsListsOnlyThisProjectDecisions 는 결정 화면이 고른 프로젝트의 decision 만 내는지(남의 프로젝트 0건 · handoff 0건), 거르기 ·
// 쪽 · 정정 표식 · 쓴 사람 · 카드 · 자르기를 잰다.
func TestDecisionsListsOnlyThisProjectDecisions(t *testing.T) {
	s, _ := decisionsFixture(t)
	v, err := s.Decisions(ctx(), DecisionQuery{Project: "p"})
	if err != nil {
		t.Fatal(err)
	}
	if got := decisionIDs(v); !slices.Equal(got, []string{"d-anon", "d-new", "d-old"}) || v.Total != 3 || v.Limit != DecisionPageSize {
		t.Fatalf("결정 목록 %v 총수 %d 쪽 %d - p 의 decision 셋(최신 순)이어야 한다", got, v.Total, v.Limit)
	}
	rows := map[string]DecisionRow{}
	for _, r := range v.Results {
		rows[r.ID] = r
	}
	if rows["d-old"].SupersededBy != "d-new" {
		t.Errorf("정정 표식 %q - d-new 여야 한다", rows["d-old"].SupersededBy)
	}
	if a := rows["d-old"].Author; a == nil || a.ID != "alice" || rows["d-old"].Via == "" {
		t.Errorf("d-old 의 쓴 사람 %+v 표면 %q", a, rows["d-old"].Via)
	}
	if rows["d-anon"].Author != nil {
		t.Errorf("계정 없는 주체가 쓴 결정의 쓴 사람 %+v - null 이어야 한다", rows["d-anon"].Author)
	}
	if c := rows["d-old"].Cards; len(c) != 1 || !c[0].Here || c[0].Title != "c1 제목" || c[0].Project != "p" {
		t.Errorf("d-old 의 카드 %+v - 이 프로젝트의 c1(제목 실음)", c)
	}
	if c := rows["d-new"].Cards; len(c) != 1 || c[0].Here || c[0].Title != "" || c[0].Project != "q" {
		t.Errorf("d-new 의 카드 %+v - 남의 프로젝트 카드는 제목 없이 Here 거짓", c)
	}
	anon := rows["d-anon"]
	if !anon.Clipped || len([]rune(anon.Body)) != decisionBodyRunes+1 || len([]rune(anon.Title)) != decisionTitleRunes+1 ||
		!strings.HasSuffix(anon.Body, "…") {
		t.Errorf("긴 결정의 자르기: clipped=%v 본문 %d 룬 제목 %d 룬", anon.Clipped, len([]rune(anon.Body)), len([]rune(anon.Title)))
	}
	if rows["d-old"].Clipped {
		t.Error("짧은 결정이 잘렸다고 나왔다")
	}
	want := []DecisionAuthor{{ID: "alice", Count: 2}, {ID: "", Count: 1}}
	if len(v.Authors) != 2 || v.Authors[0].ID != want[0].ID || v.Authors[0].Count != 2 || v.Authors[0].Person == nil ||
		v.Authors[1].ID != "" || v.Authors[1].Count != 1 || v.Authors[1].Person != nil {
		t.Errorf("쓴 사람 보기 %+v - alice 2(q 의 결정 · p 의 handoff 는 안 센다), 계정 없음 1", v.Authors)
	}
	for _, c := range []struct {
		name string
		q    DecisionQuery
		want []string
	}{
		{"검색(앞뒤 공백은 걷는다)", DecisionQuery{Project: "p", Text: "  목요일  "}, []string{"d-new"}},
		{"카드", DecisionQuery{Project: "p", Item: "c1"}, []string{"d-old"}},
		{"쓴 계정", DecisionQuery{Project: "p", Author: "alice"}, []string{"d-new", "d-old"}},
		{"계정 없음", DecisionQuery{Project: "p", NoAuthor: true}, []string{"d-anon"}},
		{"기간", DecisionQuery{Project: "p", From: ptr(time.Date(2026, 2, 2, 0, 0, 0, 0, time.UTC)), To: ptr(time.Date(2026, 2, 3, 0, 0, 0, 0, time.UTC))}, []string{"d-new"}},
		{"쪽 너머", DecisionQuery{Project: "p", Offset: 3}, nil},
	} {
		v, err := s.Decisions(ctx(), c.q)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if got := decisionIDs(v); !slices.Equal(got, c.want) || v.Results == nil {
			t.Errorf("%s: 목록 %v, 기대 %v", c.name, got, c.want)
		}
	}
}

// TestDecisionsRefusesTheMissing 는 「명시했지만 없음」이 404 꼴(NotFound)인지 잰다: 없는 프로젝트 · 남의 프로젝트에만 있는 카드 · 없는 계정.
func TestDecisionsRefusesTheMissing(t *testing.T) {
	s, _ := decisionsFixture(t)
	for _, q := range []DecisionQuery{{Project: "nope"}, {Project: "p", Item: "qc"}, {Project: "p", Author: "nobody"}} {
		_, err := s.Decisions(ctx(), q)
		var nf *store.NotFoundError
		if !errors.As(err, &nf) {
			t.Errorf("%+v: 오류 %v - NotFound 여야 한다", q, err)
		}
	}
}

// TestJudgmentsCarryAuthor 는 진행 화면 판단 절이 결정 화면과 같은 줄(쓴 사람 · 표면)을 내는지 잰다 - 질의 한 벌로 옮긴 뒤에도 최근 목록은
// handoff · decision 만, 검색은 모든 종류다.
func TestJudgmentsCarryAuthor(t *testing.T) {
	s, _ := decisionsFixture(t)
	v, err := s.Judgments(ctx(), "p", "")
	if err != nil {
		t.Fatal(err)
	}
	ids := []string{}
	for _, r := range v.Results {
		ids = append(ids, r.ID)
		if r.ID == "h-p" && (r.Author == nil || r.Author.ID != "alice") {
			t.Errorf("h-p 의 쓴 사람 %+v", r.Author)
		}
	}
	if !slices.Equal(ids, []string{"h-p", "d-anon", "d-new", "d-old"}) {
		t.Errorf("최근 목록 %v", ids)
	}
}

// TestLinkedCardsAndDecisionAuthorsArePure 는 순수 함수 둘의 표다.
func TestLinkedCardsAndDecisionAuthorsArePure(t *testing.T) {
	links := []model.JudgmentLink{
		{TargetKind: "item", TargetID: "a"}, {TargetKind: "commit", TargetID: "abc1234"},
		{TargetKind: "item", TargetID: "b", TargetProject: "p"}, {TargetKind: "item", TargetID: "a", TargetProject: "q"},
		{TargetKind: "item", TargetID: "gone"},
	}
	got := LinkedCards("p", links, map[string]string{"a": "에이", "b": "비"})
	want := []LinkedCard{{"p", "a", "에이", true}, {"p", "b", "비", true}, {"q", "a", "", false}, {"p", "gone", "", true}}
	if !slices.Equal(got, want) {
		t.Errorf("LinkedCards = %+v, 기대 %+v", got, want)
	}
	if got := LinkedCards("p", nil, nil); got == nil || len(got) != 0 {
		t.Errorf("링크 없음 = %#v - 빈 배열([])이어야 한다", got)
	}
	people := map[string]board.Person{"b": {ID: "b", Login: "b"}}
	authors := DecisionAuthors(map[string]int{"": 9, "a": 2, "b": 2, "c": 5}, people)
	var order []string
	for _, a := range authors {
		order = append(order, a.ID)
	}
	if !slices.Equal(order, []string{"c", "a", "b", ""}) || authors[2].Person == nil || authors[0].Person != nil {
		t.Errorf("DecisionAuthors 순서 %v - 많은 순 · id 순 · 계정 없음은 맨 뒤", order)
	}
	for _, c := range []struct {
		in   string
		n    int
		want string
		cut  bool
	}{
		{"abc", 3, "abc", false}, {"abcd", 3, "abc…", true}, {"", 3, "", false}, {"가나다라", 2, "가나…", true},
		{"줄\n바꿈", 10, "줄\n바꿈", false},
	} {
		if got, cut := cutRunes(c.in, c.n); got != c.want || cut != c.cut {
			t.Errorf("cutRunes(%q, %d) = %q %v, 기대 %q %v", c.in, c.n, got, cut, c.want, c.cut)
		}
	}
}

// TestBoardCommitLinksFromRegisteredRemote 는 칸반 · 카드 상세의 커밋 링크가 등록의 원격 주소(remote_url)로 지어지고, 원격 주소 원문
// (userinfo · 토큰)이 응답 바이트에 없는지 잰다.
func TestBoardCommitLinksFromRegisteredRemote(t *testing.T) {
	s, st := newSvc(t)
	repo := newRepo(t)
	openSession(t, s, "p", repo, repo, "cc-1", "트랙")
	const remote = "https://x-access-token:tok-SECRET-1@github.com/o/r.git"
	p, err := st.GetProject(ctx(), "p")
	if err != nil {
		t.Fatal(err)
	}
	p.RemoteURL = remote
	if err := st.UpsertProject(ctx(), p); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddItem(ctx(), AddItemInput{Project: "p", ID: "x-1", Title: "t", Body: "커밋: abc1234"}); err != nil {
		t.Fatal(err)
	}
	k, err := s.Kanban(ctx(), "p", 30)
	if err != nil {
		t.Fatal(err)
	}
	item, err := s.KanbanItem(ctx(), "p", "x-1")
	if err != nil {
		t.Fatal(err)
	}
	const want = "https://github.com/o/r/commit/abc1234"
	if len(k.Cards) != 1 || len(k.Cards[0].Commits) != 1 || k.Cards[0].Commits[0].URL != want {
		t.Errorf("칸반 카드의 커밋 %+v - %s 여야 한다", k.Cards, want)
	}
	if c := item.Card.Commits; len(c) != 1 || c[0].URL != want {
		t.Errorf("카드 상세의 커밋 %+v - %s 여야 한다", c, want)
	}
	for name, v := range map[string]any{"board": k, "item": item} {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		for _, leak := range []string{"tok-SECRET-1", "x-access-token", "r.git"} {
			if strings.Contains(string(b), leak) {
				t.Errorf("%s 응답에 원격 주소 원문 조각 %q 가 실렸다", name, leak)
			}
		}
	}
}
