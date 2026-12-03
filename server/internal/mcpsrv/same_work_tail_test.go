package mcpsrv

import (
	"context"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/service"
)

// 부모를 쥔 조정 세션의 board 꼬리: 자식을 쥔 작업자와의 겹침은 그대로 「겹침 1건」이고, 머리줄에 「그중 같은 일의 갈래 1건」, 그 줄
// 끝에 「부모 P 의 자식 C1」 표지가 붙는다. 표지 재료는 서버가 카드에 실은 claim_refs 이고 판정은 pick · amend 와 같은 OverlapsWithLive 다.
func TestBoardTailNotesSameWorkBesideTheOverlap(t *testing.T) {
	repo := newRepo(t)
	svc, _ := newSvc(t)
	srv := newServer(t, svc, repo, fullEnv(repo))
	project := filepath.Base(repo)
	bg := context.Background()

	serve(t, srv, call("board", map[string]any{})) // 내 카드를 연다
	view, err := svc.Board(bg, project, service.BoardOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var mine string
	for _, c := range view.Sessions {
		if c.View.Session.CCSessionID == "cc-session-uuid-1" {
			mine = c.View.Session.ID
		}
	}
	if mine == "" {
		t.Fatal("내 카드를 못 찾았다")
	}
	add := func(id string, paths []string, parent *model.ItemRef) {
		if _, err := svc.AddItem(bg, service.AddItemInput{Project: project, ID: id, Title: id, Body: id + " 본문", Paths: paths,
			Parent: parent}); err != nil {
			t.Fatal(err)
		}
	}
	add("P", []string{"src/"}, nil)
	if _, err := svc.Pick(bg, service.PickInput{Project: project, SessionID: mine, ItemID: "P"}); err != nil {
		t.Fatal(err)
	}
	add("C1", []string{"src/a.go"}, &model.ItemRef{Item: "P"})
	w, err := svc.OpenSession(bg, service.OpenSessionInput{
		Project: project, ProjectPath: repo, MachineID: "testhost", Hostname: "testhost", Worktree: repo,
		CCSessionID: "cc-worker", Label: "작업자"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Pick(bg, service.PickInput{Project: project, SessionID: w.Session.ID, ItemID: "C1"}); err != nil {
		t.Fatal(err)
	}

	body, isErr := toolText(t, serve(t, srv, call("board", map[string]any{}))[0])
	if isErr {
		t.Fatalf("board 실패:\n%s", body)
	}
	tail := body[strings.Index(body, "── 꼬리 ──"):]
	if !strings.Contains(tail, "겹침 1건 (거르지 않고 알린다 · 상대 규모 큰 순) - 그중 같은 일의 갈래 1건(") {
		t.Fatalf("머리줄에 갈래 수가 없다:\n%s", tail)
	}
	noted := false
	for _, line := range strings.Split(tail, "\n") {
		noted = noted || strings.Contains(line, "작업자: src/↔src/a.go") && strings.HasSuffix(line, " [같은 일의 갈래: 부모 P 의 자식 C1]")
	}
	if !noted {
		t.Fatalf("작업자 겹침 줄 끝에 표지가 없다:\n%s", tail)
	}
	if strings.Contains(tail, "겹침: 없음") {
		t.Fatalf("표지가 겹침을 지웠다:\n%s", tail)
	}
}

// 꼬리 렌더: 표지가 없으면 겹침 줄은 바이트까지 표지가 없던 때와 같고, 표지가 있으면 머리줄에 수(잘린 상대 것까지)와 줄 끝 표지가
// 붙는다. 프로젝트가 갈리면 좌표마다 프로젝트를 붙이고, 표지가 여럿이면 「외 N」.
func TestRenderTailSameWorkNote(t *testing.T) {
	plain := judge.Overlap{SessionID: "01KZPBB3AAAAAAAAAAAAAAAAAA", Label: "옆", Pairs: [][2]string{{"a", "x"}}}
	got := RenderTail(TailInput{NotesObserved: true, OverlapsObserved: true, Overlaps: []judge.Overlap{plain}})
	if !strings.Contains(got, "\n겹침 1건 (거르지 않고 알린다 · 상대 규모 큰 순):\n  · "+ShortID(plain.SessionID)+" 옆: a↔x(규모?)") ||
		strings.Contains(got, "같은 일의 갈래") {
		t.Fatalf("표지 없는 겹침 줄이 바뀌었다:\n%s", got)
	}

	ref := func(p, id string) model.ItemRef { return model.ItemRef{Project: p, Item: id} }
	os := make([]judge.Overlap, tailOverlapLimit+1)
	for i := range os {
		os[i] = plain
	}
	os[0].SameWork = []judge.SameWorkLink{{Parent: ref("p", "P"), Child: ref("p", "C1")}, {Parent: ref("p", "P"), Child: ref("p", "C3")}}
	os[1].SameWork = []judge.SameWorkLink{{Parent: ref("p", "P"), Child: ref("q", "K")}}
	os[tailOverlapLimit].SameWork = os[1].SameWork // 잘리는 상대도 머리줄 수에 든다
	got = RenderTail(TailInput{NotesObserved: true, OverlapsObserved: true, Overlaps: os})
	for _, want := range []string{
		"겹침 6건 (거르지 않고 알린다 · 상대 규모 큰 순) - 그중 같은 일의 갈래 3건(" + sameWorkGloss + "):",
		"옆: a↔x(규모?) [같은 일의 갈래: 부모 P 의 자식 C1 외 1]",
		"옆: a↔x(규모?) [같은 일의 갈래: 부모 P(프로젝트 p) 의 자식 K(프로젝트 q)]",
		"… 1건 더",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("%q 가 없다:\n%s", want, got)
		}
	}
}

// amend 본문: 겹침 줄은 그대로이고 표지가 있으면 수 한 줄이 붙는다(쌍과 표지는 꼬리에). 표지가 없으면 그 줄이 없다.
func TestRenderAmendCountsSameWork(t *testing.T) {
	res := service.AmendResult{Item: model.Item{ID: "P", Paths: []string{"src/"}}, Changed: []string{"paths"},
		Overlaps: []judge.Overlap{{SessionID: "s1", Pairs: [][2]string{{"src/", "src/a.go"}}}}}
	if got := RenderAmend(res); strings.Contains(got, "같은 일의 갈래") || !strings.Contains(got, "세션 1개와 경로가 겹친다") {
		t.Fatalf("표지 없는 amend 본문:\n%s", got)
	}
	res.Overlaps[0].SameWork = []judge.SameWorkLink{{Parent: model.ItemRef{Project: "p", Item: "P"}, Child: model.ItemRef{Project: "p", Item: "C1"}}}
	if got := RenderAmend(res); !strings.Contains(got, "세션 1개와 경로가 겹친다") || !strings.Contains(got, "겹침 중 같은 일의 갈래 1건(") {
		t.Fatalf("표지 달린 amend 본문:\n%s", got)
	}
}

// 보드 카드 정렬은 표지 재료를 안 본다 - 같은 보드에서 claim_refs 가 있든 없든 순서가 같다.
func TestRankCardsIgnoresClaimRefs(t *testing.T) {
	card := func(id string, paths []string, refs ...model.ClaimRef) service.SessionCard {
		return service.SessionCard{View: model.SessionView{Session: model.Session{ID: id}, Paths: paths}, ClaimRefs: refs}
	}
	parent := model.ClaimRef{Item: model.ItemRef{Project: "p", Item: "P"}}
	child := model.ClaimRef{Item: model.ItemRef{Project: "p", Item: "C1"}, Parent: &parent.Item}
	with := []service.SessionCard{card("z-far", []string{"doc/"}), card("k-parent", []string{"src/"}, parent), card("me", []string{"src/a.go"}, child)}
	without := []service.SessionCard{card("z-far", []string{"doc/"}), card("k-parent", []string{"src/"}), card("me", []string{"src/a.go"})}
	ids := func(cs []service.SessionCard) []string {
		var out []string
		for _, c := range cs {
			out = append(out, c.View.Session.ID)
		}
		return out
	}
	now := time.Now()
	a := ids(rankCards(service.BoardView{Sessions: with}, with, "me", now))
	b := ids(rankCards(service.BoardView{Sessions: without}, without, "me", now))
	if !reflect.DeepEqual(a, b) || a[0] != "me" || a[1] != "k-parent" {
		t.Fatalf("정렬 = %v (재료 없이 %v)", a, b)
	}
}
