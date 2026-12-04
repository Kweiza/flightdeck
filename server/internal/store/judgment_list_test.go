package store

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/model"
)

// judgmentListFixture 는 판단 목록 시험의 원장이다. 프로젝트 p · q 에 같은 항목 id(card1)가 있고, q 의 판단과 q 의 카드를 거는 p 의
// 판단(cross)이 p 의 결과에 섞이는지를 갈래마다 잰다.
//
//	p decision alpha  (alice) 01-10  card1     「alpha 배포 결정」
//	p handoff  hand   (alice) 01-12  card1     - Kinds{decision} 에서 빠진다
//	p decision cross  (alice) 01-13  q 의 card1 - p 의 card1 거르기에 안 맞는다
//	p decision gamma  (없음)  01-15  -         「gamma alpha」
//	p decision beta   (bob)   01-20  card2
//	q decision qa     (alice) 01-11  q 의 card1 「alpha in q」 - p 의 어느 질의에도 안 나온다
func judgmentListFixture(t *testing.T) *Store {
	t.Helper()
	s := newStore(t)
	seed(t, s, "p")
	seed(t, s, "q")
	ctx := context.Background()
	if _, err := s.db.Exec(`INSERT INTO account(id, login, display_name, role, created_at) VALUES
		('alice', 'alice', 'Alice', 'member', '2026-01-01T00:00:00.000000Z'), ('bob', 'bob', 'Bob', 'member', '2026-01-01T00:00:00.000000Z')`); err != nil {
		t.Fatal(err)
	}
	for _, it := range []model.Item{
		{Project: "p", ID: "card1", Title: "카드 하나"}, {Project: "p", ID: "card2", Title: "카드 둘"},
		{Project: "q", ID: "card1", Title: "q 의 카드"}, {Project: "q", ID: "qonly", Title: "q 에만"},
	} {
		it.Body, it.CreatedAt = "b", time.Now()
		if err := s.AddItem(ctx, it); err != nil {
			t.Fatal(err)
		}
	}
	as := func(acc string) context.Context {
		if acc == "" {
			return ctx
		}
		return auth.WithPrincipal(ctx, auth.Principal{Kind: auth.KindDevice, AccountID: acc, MachineID: "m1"})
	}
	day := func(d int) time.Time { return time.Date(2026, 1, d, 9, 0, 0, 0, time.UTC) }
	item := func(id, project string) []model.JudgmentLink {
		return []model.JudgmentLink{{TargetKind: "item", TargetID: id, TargetProject: project}}
	}
	for _, j := range []struct {
		acc string
		j   model.Judgment
	}{
		{"alice", model.Judgment{ID: "alpha", Project: "p", At: day(10), Kind: model.JudgmentDecision, Title: "alpha 배포 결정", Body: "본문 a", Links: item("card1", "")}},
		{"alice", model.Judgment{ID: "hand", Project: "p", At: day(12), Kind: model.JudgmentHandoff, Title: "alpha 넘김", Body: "본문 h", Links: item("card1", "")}},
		{"alice", model.Judgment{ID: "cross", Project: "p", At: day(13), Kind: model.JudgmentDecision, Title: "남의 카드", Body: "본문 c", Links: item("card1", "q")}},
		{"", model.Judgment{ID: "gamma", Project: "p", At: day(15), Kind: model.JudgmentDecision, Title: "gamma alpha", Body: "본문 g"}},
		{"bob", model.Judgment{ID: "beta", Project: "p", At: day(20), Kind: model.JudgmentDecision, Title: "beta", Body: "본문 b", Links: item("card2", "")}},
		{"alice", model.Judgment{ID: "qa", Project: "q", At: day(11), Kind: model.JudgmentDecision, Title: "alpha in q", Body: "본문 q", Links: item("card1", "")}},
	} {
		if _, err := s.AddJudgment(as(j.acc), j.j); err != nil {
			t.Fatal(err)
		}
	}
	return s
}

func pageIDs(p JudgmentPage) []string {
	ids := make([]string, 0, len(p.Judgments))
	for _, j := range p.Judgments {
		ids = append(ids, j.ID)
	}
	return ids
}

// TestListJudgmentsFilters 는 거르기 갈래마다 한 사례(그 거르기 하나만 건다)로 목록 · 총수를 잰다 - 한 갈래를 빼는 변이가 그 사례에서
// 빨개진다. 어느 사례에도 프로젝트 q 의 판단(qa)이 안 나온다(남의 프로젝트 0건).
func TestListJudgmentsFilters(t *testing.T) {
	s := judgmentListFixture(t)
	ctx := context.Background()
	dec := []model.JudgmentKind{model.JudgmentDecision}
	day := func(d int) time.Time { return time.Date(2026, 1, d, 9, 0, 0, 0, time.UTC) }
	for _, c := range []struct {
		name  string
		q     JudgmentQuery
		want  []string
		total int
	}{
		{"결정 전부 최신 순", JudgmentQuery{Kinds: dec}, []string{"beta", "gamma", "cross", "alpha"}, 4},
		{"종류 없음 = 모든 종류", JudgmentQuery{}, []string{"beta", "gamma", "cross", "hand", "alpha"}, 5},
		{"카드 거르기 - 이 프로젝트의 card1 만(q 의 card1 을 거는 cross 는 아니다)", JudgmentQuery{Kinds: dec, Item: "card1"}, []string{"alpha"}, 1},
		{"쓴 계정", JudgmentQuery{Kinds: dec, Author: "alice"}, []string{"cross", "alpha"}, 2},
		{"계정 없음", JudgmentQuery{Kinds: dec, NoAuthor: true}, []string{"gamma"}, 1},
		{"기간 - 시작 포함 · 끝 제외", JudgmentQuery{Kinds: dec, From: day(10), To: day(20)}, []string{"gamma", "cross", "alpha"}, 3},
		{"기간 - 시작만", JudgmentQuery{Kinds: dec, From: day(14)}, []string{"beta", "gamma"}, 2},
		{"기간 - 끝만", JudgmentQuery{Kinds: dec, To: day(13)}, []string{"alpha"}, 1},
		{"검색 - 조각 AND, q 의 「alpha in q」는 아니다", JudgmentQuery{Kinds: dec, Text: "alpha"}, nil, 2},
		{"검색 - 조각 둘", JudgmentQuery{Kinds: dec, Text: "gamma alpha"}, []string{"gamma"}, 1},
		{"검색 - 가름표만 = 0건", JudgmentQuery{Kinds: dec, Text: " !!! "}, []string{}, 0},
		{"쪽 - 앞 둘", JudgmentQuery{Kinds: dec, Limit: 2}, []string{"beta", "gamma"}, 4},
		{"쪽 - 뒤 둘", JudgmentQuery{Kinds: dec, Limit: 2, Offset: 2}, []string{"cross", "alpha"}, 4},
		{"쪽 - 끝 너머", JudgmentQuery{Kinds: dec, Limit: 2, Offset: 10}, []string{}, 4},
		{"모두 함께", JudgmentQuery{Kinds: dec, Item: "card1", Author: "alice", From: day(1), To: day(31), Text: "배포"}, []string{"alpha"}, 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			c.q.Project = "p"
			pg, err := s.ListJudgments(ctx, c.q)
			if err != nil {
				t.Fatal(err)
			}
			got := pageIDs(pg)
			if c.want != nil && !slices.Equal(got, c.want) {
				t.Errorf("목록 %v, 기대 %v", got, c.want)
			}
			if pg.Total != c.total {
				t.Errorf("총수 %d, 기대 %d", pg.Total, c.total)
			}
			if c.want == nil && len(got) != c.total {
				t.Errorf("목록 %v 가 총수 %d 와 다르다", got, c.total)
			}
			for _, j := range pg.Judgments {
				if j.Project != "p" || j.ID == "qa" {
					t.Errorf("남의 프로젝트 판단이 섞였다: %+v", j)
				}
			}
		})
	}
}

// TestListJudgmentsSearchOrder 는 검색 순위가 유사도 먼저인지 잰다(최신 순이면 gamma 가 먼저다).
func TestListJudgmentsSearchOrder(t *testing.T) {
	s := judgmentListFixture(t)
	pg, err := s.ListJudgments(context.Background(), JudgmentQuery{Project: "p", Kinds: []model.JudgmentKind{model.JudgmentDecision}, Text: "alpha 배포 결정"})
	if err != nil {
		t.Fatal(err)
	}
	if got := pageIDs(pg); !slices.Equal(got, []string{"alpha"}) {
		t.Fatalf("목록 %v", got)
	}
	pg, err = s.ListJudgments(context.Background(), JudgmentQuery{Project: "p", Kinds: []model.JudgmentKind{model.JudgmentDecision}, Text: "alpha"})
	if err != nil {
		t.Fatal(err)
	}
	// 「gamma alpha」(01-15)가 「alpha 배포 결정」(01-10)보다 늦지만 「alpha」 와의 유사도는 alpha 쪽이 같거나 높아야 한다 - 순서는
	// similarity 가 정한다. 두 행의 유사도를 원장에 물어 기대 순서를 짓는다(숫자를 박지 않는다).
	var simA, simG float64
	if err := s.db.QueryRow(`SELECT similarity('alpha 배포 결정 본문 a', 'alpha'), similarity('gamma alpha 본문 g', 'alpha')`).Scan(&simA, &simG); err != nil {
		t.Fatal(err)
	}
	want := []string{"gamma", "alpha"}
	if simA > simG {
		want = []string{"alpha", "gamma"}
	}
	if got := pageIDs(pg); !slices.Equal(got, want) {
		t.Fatalf("검색 순위 %v, 기대 %v(유사도 alpha=%v gamma=%v)", got, want, simA, simG)
	}
}

// TestListJudgmentsSidecars 는 한 쪽에 딸린 칸(쓴 사람 · 링크 · 걸린 카드 제목 · 쓴 사람 수 · 계정)을 잰다.
func TestListJudgmentsSidecars(t *testing.T) {
	s := judgmentListFixture(t)
	pg, err := s.ListJudgments(context.Background(), JudgmentQuery{Project: "p", Kinds: []model.JudgmentKind{model.JudgmentDecision}, CountAuthors: true})
	if err != nil {
		t.Fatal(err)
	}
	if a := pg.Authors["alpha"]; a.Author != "alice" || a.Via == "" {
		t.Errorf("alpha 의 쓴 사람 %+v - alice 와 표면이어야 한다", a)
	}
	if a, ok := pg.Authors["gamma"]; !ok || a.Author != "" {
		t.Errorf("gamma 의 쓴 사람 %+v(있음=%v) - 빈 칸으로 있어야 한다", a, ok)
	}
	if want := map[string]int{"alice": 2, "bob": 1, "": 1}; !maps.Equal(pg.AuthorCounts, want) {
		t.Errorf("쓴 사람 수 %v, 기대 %v(q 의 alice · p 의 handoff 는 안 센다)", pg.AuthorCounts, want)
	}
	if want := map[string]string{"card1": "카드 하나", "card2": "카드 둘"}; !maps.Equal(pg.Items, want) {
		t.Errorf("걸린 카드 제목 %v, 기대 %v(q 의 card1 제목이 섞이면 안 된다)", pg.Items, want)
	}
	for _, j := range pg.Judgments {
		if j.ID == "alpha" && (len(j.Links) != 1 || j.Links[0].TargetID != "card1") {
			t.Errorf("alpha 의 링크 %+v", j.Links)
		}
	}
	if pg.Accounts["alice"].Login != "alice" || pg.Accounts["bob"].DisplayName != "Bob" {
		t.Errorf("계정 %+v", pg.Accounts)
	}
	pg, err = s.ListJudgments(context.Background(), JudgmentQuery{Project: "p", Kinds: []model.JudgmentKind{model.JudgmentDecision}})
	if err != nil {
		t.Fatal(err)
	}
	if pg.AuthorCounts != nil {
		t.Errorf("CountAuthors 없이 쓴 사람 수 %v 를 셌다", pg.AuthorCounts)
	}
}

// TestListJudgmentsRefusals 는 「명시했지만 없음」(없는 카드 · 남의 프로젝트에만 있는 카드 · 없는 계정)이 0건이 아니라 NotFound 인지,
// 입력 오류(쓴 계정과 계정 없음 함께 · 빈 프로젝트 · 긴 검색어)가 질의 전에 거절되는지 잰다.
func TestListJudgmentsRefusals(t *testing.T) {
	s := judgmentListFixture(t)
	ctx := context.Background()
	for _, c := range []struct {
		name string
		q    JudgmentQuery
		kind NotFoundKind
	}{
		{"없는 카드", JudgmentQuery{Project: "p", Item: "nope"}, NFItem},
		{"남의 프로젝트에만 있는 카드", JudgmentQuery{Project: "p", Item: "qonly"}, NFItem},
		{"없는 계정", JudgmentQuery{Project: "p", Author: "nobody"}, NFAccount},
	} {
		_, err := s.ListJudgments(ctx, c.q)
		var nf *NotFoundError
		if !errors.As(err, &nf) || nf.Kind != c.kind {
			t.Errorf("%s: 오류 %v - NotFound(%s) 여야 한다", c.name, err, c.kind)
		}
	}
	if _, err := s.ListJudgments(ctx, JudgmentQuery{Project: "p", Author: "alice", NoAuthor: true}); err == nil {
		t.Error("쓴 계정과 계정 없음을 함께 받았다")
	}
	if _, err := s.ListJudgments(ctx, JudgmentQuery{}); err == nil {
		t.Error("빈 프로젝트를 받았다 - 목록은 프로젝트 하나 단위다")
	}
	var long *SearchQueryTooLongError
	if _, err := s.ListJudgments(ctx, JudgmentQuery{Project: "p", Text: strings.Repeat("a", MaxSearchQueryBytes+1)}); !errors.As(err, &long) {
		t.Errorf("긴 검색어: 오류 %v - SearchQueryTooLongError 여야 한다", err)
	}
}
