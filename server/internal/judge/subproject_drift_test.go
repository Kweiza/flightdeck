package judge

import (
	"encoding/json"
	"fmt"
	"math/rand"
	"slices"
	"strings"
	"testing"

	"github.com/kweiza/flightdeck/internal/model"
)

// 낡음 판정 표 시험이다. 단정은 늘 결과 전체(종류 · 몫 · 정의 · 경로 · 브랜치 · 사유 · 칠 명령)를 맞댄다 - 건수만 보는 단정은 키 없음을
// 없음으로 세는 변이를 놓친다.

// tf 는 마운트 나무 사실이다: top 은 최상위 이름, present 는 물은 경로의 답(키 없음은 안 넣는다).
func tf(top []string, present map[string]bool) model.TreeFacts {
	f := model.TreeFacts{Commit: strings.Repeat("a", 40), Source: model.TreeSourceMount, Top: []model.TreeName{}, Present: present}
	for _, n := range top {
		f.Top = append(f.Top, model.TreeName{Name: n})
	}
	return f
}

func def(name string, paths ...string) model.Subproject {
	return model.Subproject{Name: name, Paths: paths}
}

// baseIn 은 기본 브랜치 몫의 기본 입력이다: 프로젝트 p · 개정 7 · 기준(끝 최상위와 같다) · 선점 없음(다 봤다).
func baseIn(defs []model.Subproject, top []string, present map[string]bool) DriftInput {
	return DriftInput{Project: "p", Defs: defs, Rev: 7, Base: DriftBase{Known: true, Rev: 5, Top: slices.Clone(top)},
		Tip: TreeObs{Facts: tf(top, present)}}
}

// line 은 낡음 한 건의 맞대기 글이다.
func line(d Drift) string {
	s := d.Share + " " + d.Kind + " " + d.Level
	if d.Subproject != "" {
		s += " " + d.Subproject
	}
	if len(d.Paths) > 0 {
		s += " " + fmt.Sprint(d.Paths)
	}
	if d.More > 0 {
		s += fmt.Sprintf(" +%d", d.More)
	}
	if d.Branch != "" {
		s += " @" + d.Branch
		if d.BranchMore > 0 {
			s += fmt.Sprintf("+%d", d.BranchMore)
		}
	}
	if d.Shadow != nil {
		s += " (" + d.Shadow.Code + " " + d.Shadow.Member + ")"
	}
	if d.Why != "" {
		s += " ?" + d.Why
	}
	if d.Fix != nil {
		s += " ⇒ " + d.Fix.Command()
		if d.Fix.Template {
			s += " [틀]"
		}
		if d.Fix.AfterLanding {
			s += " [랜딩 뒤]"
		}
	}
	if d.Alt != nil {
		s += " | " + d.Alt.Command()
	}
	if len(d.Also) > 0 {
		s += " also" + fmt.Sprint(d.Also)
	}
	return s
}

func lines(ds []Drift) []string {
	out := []string{}
	for _, d := range ds {
		out = append(out, line(d))
	}
	return out
}

func expectDrift(t *testing.T, name string, in DriftInput, want ...string) {
	t.Helper()
	got := lines(SubprojectDrift(in))
	if want == nil {
		want = []string{}
	}
	if !slices.Equal(got, want) {
		t.Errorf("%s:\n got  %q\n want %q", name, got, want)
	}
}

const (
	tmplSet = "fd project sub set board '<새 경로…>' --project p --rev 7 --reason '<사유>' [틀] | fd project sub rm board --project p --rev 7 --reason '<사유>'"
	ackCmd  = "fd project sub ack --project p --reason '현재 최상위 전체를 기준으로 채택'"
)

// 기본 브랜치 몫(설계 「낡음 표」 1~30 과 조정 결정의 인수시험).
func TestSubprojectDriftBaseShare(t *testing.T) {
	top := []string{"board", "docs", "server"}
	board := []model.Subproject{def("board", "board")}

	expectDrift(t, "1 정의 0", baseIn(nil, top, map[string]bool{}))
	expectDrift(t, "2 끝에 있음 · 기준 = 끝", baseIn(board, top, map[string]bool{"board": true}))
	expectDrift(t, "3 끝에 없음", baseIn(board, top, map[string]bool{"board": false}),
		"base scope_empty warn board [board] ⇒ "+tmplSet)
	expectDrift(t, "4 일부 없음", baseIn([]model.Subproject{def("board", "board", "docs/board")}, top,
		map[string]bool{"board": true, "docs/board": false}),
		"base scope_missing warn board [docs/board] ⇒ fd project sub set board '<새 경로…>' --project p --rev 7 --reason '<사유>' [틀] | fd project sub rm board --project p --rev 7 --reason '<사유>'")

	heads := func(hs ...HeadObs) HeadsObs { return HeadsObs{Seen: hs} }
	head := func(br string, present map[string]bool) HeadObs {
		return HeadObs{Branch: br, Obs: TreeObs{Facts: tf(nil, present)}}
	}

	in := baseIn(board, top, map[string]bool{"board": false})
	in.Heads = heads(head("x", map[string]bool{"board": true}))
	expectDrift(t, "5 선점 X 에 있음", in, "base scope_pending info board [board] @x")

	two := []model.Subproject{def("board", "a", "b")}
	in = baseIn(two, top, map[string]bool{"a": false, "b": false})
	in.Heads = heads(head("x", map[string]bool{"a": true, "b": true}))
	expectDrift(t, "6 둘 다 X 에", in, "base scope_pending info board [a b] @x")
	in.Heads = heads(head("x", map[string]bool{"a": true, "b": false}))
	expectDrift(t, "7 하나만 X 에", in,
		"base scope_missing warn board [b] ⇒ "+tmplSet,
		"base scope_pending info board [a] @x")

	in = baseIn(two, top, map[string]bool{"a": true})
	expectDrift(t, "8 키 하나 없음", in, "base tree_unknown unknown board [b] ?path_refused")
	in = baseIn(two, top, map[string]bool{})
	expectDrift(t, "9 키 전부 없음 - empty 가 아니다", in, "base tree_unknown unknown board [a b] ?path_refused")
	in = baseIn(two, top, map[string]bool{"a": false})
	expectDrift(t, "10 없음 + 키 없음 - empty 가 아니고 명령은 틀", in,
		"base scope_missing warn board [a] ⇒ "+tmplSet,
		"base tree_unknown unknown board [b] ?path_refused")

	member := Roster{Root: "p", Members: map[string]string{"lib": "libs/x"}}
	shadowDefs := []model.Subproject{def("board", "board"), def("libs", "libs/x/y", "tools")}
	in = baseIn(shadowDefs, top, map[string]bool{"board": true})
	in.Roster = member
	in.Tip = TreeObs{Err: model.TreeErrTimeout}
	expectDrift(t, "11 끝 축 오류 + 가려짐 공존", in,
		"base shadowed warn libs (subproject_member_overlap lib) ⇒ fd project sub set libs tools --project p --rev 7 --reason '멤버 lib 자리와 겹친 경로를 뺌' | fd project sub rm libs --project p --rev 7 --reason '멤버 lib 자리와 겹쳐 지움'",
		"base tree_unknown unknown ?timeout")

	in = baseIn([]model.Subproject{def("lib", "nowhere")}, top, map[string]bool{"nowhere": false})
	in.Roster = member
	expectDrift(t, "12 가려짐 name_taken - 경로를 안 잰다", in,
		"base shadowed warn lib (subproject_name_taken ) ⇒ fd project sub rm lib --project p --rev 7 --reason '이름 lib 이 프로젝트 · 멤버 이름과 같아 지움(다른 이름으로 다시 set)'")
	in = baseIn([]model.Subproject{def("libs", "libs")}, append(slices.Clone(top), "libs"), map[string]bool{"libs": true})
	in.Roster = member
	expectDrift(t, "13 member_overlap 의 나머지 없음 → rm", in,
		"base shadowed warn libs (subproject_member_overlap lib) ⇒ fd project sub rm libs --project p --rev 7 --reason '멤버 lib 자리와 겹쳐 지움'")
	in = baseIn([]model.Subproject{def("libs", "libs")}, top, map[string]bool{"libs": false})
	in.Roster = member
	expectDrift(t, "14 가려짐 + 끝에 없음 → shadowed 한 건만", in,
		"base shadowed warn libs (subproject_member_overlap lib) ⇒ fd project sub rm libs --project p --rev 7 --reason '멤버 lib 자리와 겹쳐 지움'")

	newTop := func(defs []model.Subproject, present map[string]bool) DriftInput {
		in := baseIn(defs, append(slices.Clone(top), "web"), present)
		in.Base.Top = slices.Clone(top)
		return in
	}
	expectDrift(t, "15 새 최상위", newTop(nil, nil)) // 정의 0 이면 새 최상위도 안 잰다(평시 비용 0)
	expectDrift(t, "15 새 최상위(정의 있음)", newTop(board, map[string]bool{"board": true}),
		"base new_top warn [web] ⇒ "+ackCmd)
	in = newTop(board, map[string]bool{"board": true})
	in.Base.Top = append(in.Base.Top, "web")
	expectDrift(t, "16 기준에 있음", in)
	expectDrift(t, "17 아래 범위가 덮음", newTop([]model.Subproject{def("board", "web/board")}, map[string]bool{"web/board": true}))
	expectDrift(t, "18 같은 범위", newTop([]model.Subproject{def("board", "web")}, map[string]bool{"web": true}))
	expectDrift(t, "19 성분 경계 webapp", newTop([]model.Subproject{def("board", "webapp")}, map[string]bool{"webapp": true}),
		"base new_top warn [web] ⇒ "+ackCmd)
	in = newTop([]model.Subproject{def("board", "board"), def("web", "web/x")}, map[string]bool{"board": true})
	in.Roster = Roster{Root: "p", Members: map[string]string{"web": "elsewhere"}} // 정의 web 은 이름이 멤버와 같아 가려진다
	expectDrift(t, "20 가려진 범위는 덮지 않음", in,
		"base shadowed warn web (subproject_name_taken ) ⇒ fd project sub rm web --project p --rev 7 --reason '이름 web 이 프로젝트 · 멤버 이름과 같아 지움(다른 이름으로 다시 set)'",
		"base new_top warn [web] ⇒ "+ackCmd)
	in = newTop(board, map[string]bool{"board": true})
	in.Roster = Roster{Root: "p", Members: map[string]string{"w": "web/x"}}
	expectDrift(t, "21 멤버 자리가 덮음", in)
	in.Roster = Roster{Root: "p", Members: map[string]string{"w": "../web"}}
	expectDrift(t, "22 루트 밖 자리는 안 덮음", in, "base new_top warn [web] ⇒ "+ackCmd)

	in = newTop(board, map[string]bool{"board": true})
	in.Base = DriftBase{}
	expectDrift(t, "23 기준 없음 - ack 도 대상 프로젝트를 싣는 틀", in,
		"base top_unknown unknown ?no_baseline ⇒ fd project sub ack --project p --reason '<사유>' [틀]")
	in.Base = DriftBase{Why: DriftWhyBaseUnread}
	expectDrift(t, "23b 기준 행을 못 읽음(범위 축은 그대로)", in, "base top_unknown unknown ?base_unread")
	in = newTop(board, map[string]bool{"board": true})
	in.Base.Top = append(slices.Clone(top), "web")
	expectDrift(t, "24 ack 뒤 사라짐", in)

	in = baseIn(board, top, map[string]bool{"board": true})
	in.Base.Top = append(slices.Clone(top), "vendor")
	in.Tip.Facts.Top = append(in.Tip.Facts.Top, model.TreeName{Name: "vendor2", Gitlink: true})
	expectDrift(t, "25 옛 기준의 여분 무해 · gitlink 는 새 최상위가 아니다", in)

	in = newTop(board, map[string]bool{"board": true})
	in.Tip.Facts.TopTruncated = true
	expectDrift(t, "26 잘린 끝: 나열된 새 이름 + 미확인", in,
		"base new_top warn [web] ⇒ "+ackCmd, "base top_unknown unknown ?top_truncated")

	in = newTop(board, map[string]bool{"board": true})
	in.Tip.Facts.Top = append(in.Tip.Facts.Top, model.TreeName{Name: "bad\x1bname"}, model.TreeName{Name: "x\uFFFD", Lossy: true})
	expectDrift(t, "28 제어 문자 이름도 새 최상위 · 치환값 이름은 미확인", in,
		"base new_top warn [bad\x1bname] ⇒ "+ackCmd,
		"base new_top warn [web] ⇒ "+ackCmd,
		"base top_unknown unknown [x\uFFFD] ?top_lossy")
}

// 안 보임 ≠ 없음: 선점 HEAD 를 다 확인하기 전에는 범위 비움을 확정하지 않고 명령을 안 낸다(결정 1, 설계 사례 29 를 고친다).
func TestSubprojectDriftUnseenHeadsAreNotAbsence(t *testing.T) {
	top := []string{"server"}
	board := []model.Subproject{def("board", "board")}
	head := func(br string, present map[string]bool) HeadObs {
		return HeadObs{Branch: br, Obs: TreeObs{Facts: tf(nil, present)}}
	}

	in := baseIn(board, top, map[string]bool{"board": false})
	in.Heads = HeadsObs{Seen: []HeadObs{{Branch: "x", Obs: TreeObs{Err: model.TreeErrTimeout}}}}
	expectDrift(t, "29 HEAD 하나 못 읽음", in, "base tree_unknown unknown board [board] ?heads_unread")

	in.Heads = HeadsObs{Seen: []HeadObs{head("x", map[string]bool{})}}
	expectDrift(t, "HEAD 키 누락은 없음이 아니다", in, "base tree_unknown unknown board [board] ?heads_unread")
	in.Heads = HeadsObs{Seen: []HeadObs{head("x", map[string]bool{"board": false})}}
	expectDrift(t, "HEAD false 는 없음 확정", in, "base scope_empty warn board [board] ⇒ "+tmplSet)

	in.Heads = HeadsObs{Unread: 1, Seen: []HeadObs{head("x", map[string]bool{"board": false})}}
	expectDrift(t, "워크트리를 못 찾은 선점", in, "base tree_unknown unknown board [board] ?heads_unread")
	in.Heads = HeadsObs{Err: model.TreeErrGit}
	expectDrift(t, "목록 실패", in, "base tree_unknown unknown board [board] ?heads_unread")

	// 16 번째 HEAD 는 보고 17 번째는 상한 밖이다(service 가 Capped 로 센다) - 17 번째에 있을 수 있으니 비움이 아니다.
	var seen []HeadObs
	for i := range DriftHeadsMax {
		seen = append(seen, head(fmt.Sprintf("b%02d", i), map[string]bool{"board": false}))
	}
	in.Heads = HeadsObs{Seen: seen, Capped: 1}
	expectDrift(t, "17 번째 HEAD 는 상한 밖", in, "base tree_unknown unknown board [board] ?heads_capped")
	in.Heads = HeadsObs{Seen: slices.Clone(seen)}
	in.Heads.Seen[DriftHeadsMax-1] = head("b15", map[string]bool{"board": true})
	expectDrift(t, "16 번째 HEAD 에 있음", in, "base scope_pending info board [board] @b15")
	in.Heads.Seen[0] = head("b00", map[string]bool{"board": true})
	expectDrift(t, "여러 브랜치는 이름순 첫째 + 수", in, "base scope_pending info board [board] @b00+1")
}

// 정렬: 종류 → 몫 → 정의 → 경로열 전체 → 브랜치 → 사유. 입력 순서를 섞어도 같다(사례 27 · 30).
func TestSubprojectDriftOrderIsTotal(t *testing.T) {
	defs := []model.Subproject{def("a", "a1"), def("b", "b1", "b2"), def("c", "c1"), def("d", "d1"), def("e", "e1")}
	present := map[string]bool{"a1": false, "b1": false, "b2": true, "c1": false, "d1": false}
	top := []string{"z", "y", "server"}
	in := baseIn(defs, top, present)
	in.Base.Top = []string{"server"}
	in.Heads = HeadsObs{Seen: []HeadObs{{Branch: "x", Obs: TreeObs{Facts: tf(nil, map[string]bool{"a1": false, "b1": false, "c1": false, "d1": true})}}}}
	want := lines(SubprojectDrift(in))
	if w, p, u := DriftCounts(SubprojectDrift(in)); w != 5 || p != 1 || u != 1 {
		t.Fatalf("수 = 경고 %d · 아직 없음 %d · 미확인 %d: %q", w, p, u, want)
	}
	kinds := []string{}
	for _, d := range SubprojectDrift(in) {
		kinds = append(kinds, d.Kind)
	}
	if !slices.Equal(kinds, []string{DriftScopeEmpty, DriftScopeEmpty, DriftScopeMissing, DriftNewTop, DriftNewTop, DriftScopePending, DriftTreeUnknown}) {
		t.Fatalf("종류 순서 %v", kinds)
	}
	r := rand.New(rand.NewSource(1))
	for range 50 {
		sh := in
		sh.Defs = slices.Clone(defs)
		r.Shuffle(len(sh.Defs), func(i, j int) { sh.Defs[i], sh.Defs[j] = sh.Defs[j], sh.Defs[i] })
		for i := range sh.Defs {
			p := slices.Clone(sh.Defs[i].Paths)
			r.Shuffle(len(p), func(i, j int) { p[i], p[j] = p[j], p[i] })
			sh.Defs[i].Paths = p
		}
		sh.Tip.Facts.Top = slices.Clone(in.Tip.Facts.Top)
		r.Shuffle(len(sh.Tip.Facts.Top), func(i, j int) { sh.Tip.Facts.Top[i], sh.Tip.Facts.Top[j] = sh.Tip.Facts.Top[j], sh.Tip.Facts.Top[i] })
		if got := lines(SubprojectDrift(sh)); !slices.Equal(got, want) {
			t.Fatalf("섞은 입력의 결과가 다르다:\n%q\n%q", got, want)
		}
	}
	// 같은 종류 · 정의 · 첫 경로의 동률은 경로열 전체 · 브랜치 · 사유가 가른다.
	x := []Drift{{Kind: DriftTreeUnknown, Subproject: "a", Paths: []string{"p", "q"}, Why: "z"},
		{Kind: DriftTreeUnknown, Subproject: "a", Paths: []string{"p"}, Why: "z"},
		{Kind: DriftTreeUnknown, Subproject: "a", Paths: []string{"p"}, Why: "a"}}
	slices.SortFunc(x, driftCompare)
	if x[0].Why != "a" || len(x[2].Paths) != 2 {
		t.Fatalf("동률 정렬 %+v", x)
	}
}

// 경로는 8 개까지 싣고 넘은 수를 단다. 칠 명령은 자르기 전 전체 범위다.
func TestSubprojectDriftClipsPathsButNotTheCommand(t *testing.T) {
	var paths []string
	present := map[string]bool{}
	var pairs []model.Rename
	for i := range 10 {
		p := fmt.Sprintf("old%02d", i)
		paths = append(paths, p)
		present[p] = false
		pairs = append(pairs, model.Rename{From: p + "/f", To: fmt.Sprintf("new/old%02d/f", i)})
	}
	in := baseIn([]model.Subproject{def("big", paths...)}, []string{"new"}, present)
	in.Base.Top = []string{}
	in.Moves = map[string]RenameObs{"big": {Renames: model.Renames{Pairs: pairs}}}
	got := SubprojectDrift(in)
	if len(got) != 1 || len(got[0].Paths) != DriftPathsMax || got[0].More != 2 || len(got[0].Fix.Paths) != 10 || got[0].Fix.Template ||
		!slices.Equal(got[0].Also, []string{"new"}) {
		t.Fatalf("%q", lines(got))
	}
}

// 기본 브랜치 몫의 옮김 제안(설계 3.5): set 의 기준 커밋에서 끝까지의 옮김으로 짓는다.
func TestSubprojectDriftBaseMoveProposal(t *testing.T) {
	in := baseIn([]model.Subproject{def("board", "board")}, []string{"web"}, map[string]bool{"board": false})
	in.Base.Top = []string{"board"}
	mv := model.Renames{Pairs: []model.Rename{{From: "board/a.go", To: "web/board/a.go"}, {From: "board/x/b.go", To: "web/board/x/b.go"}}}
	in.Moves = map[string]RenameObs{"board": {Renames: mv}}
	expectDrift(t, "폴더 옮김", in,
		"base scope_empty warn board [board] ⇒ fd project sub set board web/board --project p --rev 7 --reason 'board 를 web/board 로 옮김' also[web]")

	sibling := mv // 성분 경계: boardx 는 board 아래가 아니다 - 그 쌍이 board 의 목적지를 흔들면 안 된다
	sibling.Pairs = append(slices.Clone(mv.Pairs), model.Rename{From: "boardx/y", To: "lib/boardx/y"})
	sibling.Deleted = []string{"boardxx"}
	in.Moves = map[string]RenameObs{"board": {Renames: sibling}}
	expectDrift(t, "옆 이름(boardx)의 옮김 · 지움은 board 의 증거가 아니다", in,
		"base scope_empty warn board [board] ⇒ fd project sub set board web/board --project p --rev 7 --reason 'board 를 web/board 로 옮김' also[web]")

	part := mv
	part.Deleted = []string{"board/gone.go"}
	in.Moves = map[string]RenameObs{"board": {Renames: part}}
	expectDrift(t, "부분 옮김은 증명이 아니다 - 경고 유지, 틀", in,
		"base scope_empty warn board [board] ⇒ "+tmplSet, "base new_top warn [web] ⇒ "+ackCmd)
	in.Moves = map[string]RenameObs{"board": {Err: model.TreeErrIncomplete}}
	expectDrift(t, "옮김을 다 못 읽음", in, "base scope_empty warn board [board] ⇒ "+tmplSet, "base new_top warn [web] ⇒ "+ackCmd)
	lossy := mv
	lossy.Pairs = append(slices.Clone(mv.Pairs), model.Rename{From: "board/\uFFFD", To: "web/board/\uFFFD", Lossy: true})
	in.Moves = map[string]RenameObs{"board": {Renames: lossy}}
	expectDrift(t, "치환값 이름 쌍은 증거가 아니다", in, "base scope_empty warn board [board] ⇒ "+tmplSet, "base new_top warn [web] ⇒ "+ackCmd)
}

// 브랜치 몫(설계 31~42 와 인수시험).
func TestSubprojectDriftBranchShare(t *testing.T) {
	board := []model.Subproject{def("board", "board")}
	br := func(defs []model.Subproject, fork, head, tip model.TreeFacts, mv RenameObs) DriftInput {
		return DriftInput{Project: "p", Defs: defs, Rev: 7, Base: DriftBase{Known: true, Top: []string{"board", "server"}},
			Tip: TreeObs{Facts: tip}, Branch: &BranchObs{Name: "mu-x", Fork: TreeObs{Facts: fork}, Head: TreeObs{Facts: head}, Renames: mv}}
	}
	fork := tf([]string{"board", "server"}, map[string]bool{"board": true})
	head := tf([]string{"server", "web"}, map[string]bool{"board": false})
	tip := tf([]string{"board", "server"}, map[string]bool{"board": true})
	moved := RenameObs{Renames: model.Renames{Pairs: []model.Rename{{From: "board/a", To: "web/board/a"}, {From: "board/b/c", To: "web/board/b/c"}}}}

	expectDrift(t, "31 옮김 → 구체 set, web 은 also", br(board, fork, head, tip, moved),
		"branch scope_empty warn board [board] ⇒ fd project sub set board web/board --project p --rev 7 --reason 'board 를 web/board 로 옮김' also[web]")
	expectDrift(t, "32 옮김 못 읽음 → 틀 + new_top 랜딩 뒤", br(board, fork, head, tip, RenameObs{Err: model.TreeErrNotObserved}),
		"branch scope_empty warn board [board] ⇒ "+tmplSet,
		"branch new_top warn [web] ⇒ "+ackCmd+" [랜딩 뒤]")
	two := RenameObs{Renames: model.Renames{Pairs: []model.Rename{{From: "board/a", To: "web/board/a"}, {From: "board/b", To: "app/board/b"}}}}
	expectDrift(t, "33 목적지 접두 둘", br(board, fork, head, tip, two),
		"branch scope_empty warn board [board] ⇒ "+tmplSet, "branch new_top warn [web] ⇒ "+ackCmd+" [랜딩 뒤]")
	in := br(board, fork, head, tip, moved)
	in.Roster = Roster{Root: "p", Members: map[string]string{"m": "web/board/inner"}}
	expectDrift(t, "34 제안 범위가 멤버 자리와 겹침(web 은 멤버 자리가 덮는다)", in, "branch scope_empty warn board [board] ⇒ "+tmplSet)
	long := RenameObs{Renames: model.Renames{Pairs: []model.Rename{{From: "board/a", To: strings.Repeat("w", 600) + "/a"}}}}
	expectDrift(t, "34b 512 바이트 넘는 목적지", br(board, fork, head, tip, long),
		"branch scope_empty warn board [board] ⇒ "+tmplSet, "branch new_top warn [web] ⇒ "+ackCmd+" [랜딩 뒤]")
	dash := RenameObs{Renames: model.Renames{Pairs: []model.Rename{{From: "board/a", To: "-w/a"}}}}
	expectDrift(t, "34c 옵션처럼 읽히는 목적지 → 틀", br(board, fork, tf([]string{"server", "-w"}, map[string]bool{"board": false}), tip, dash),
		"branch scope_empty warn board [board] ⇒ "+tmplSet, "branch new_top warn [-w] ⇒ "+ackCmd+" [랜딩 뒤]")

	expectDrift(t, "35 끝에서도 없음 확정 → 브랜치 몫 0", br(board, fork, tf([]string{"server"}, map[string]bool{"board": false}),
		tf([]string{"server"}, map[string]bool{"board": false}), moved))
	expectDrift(t, "36 fork 에 없던 경로", br(board, tf([]string{"server"}, map[string]bool{"board": false}),
		tf([]string{"server"}, map[string]bool{"board": false}), tip, moved))
	h37 := tf([]string{"board", "server", "tools"}, map[string]bool{"board": true})
	expectDrift(t, "37 새 최상위", br(board, fork, h37, tip, moved), "branch new_top warn [tools] ⇒ "+ackCmd+" [랜딩 뒤]")
	expectDrift(t, "38 끝에도 있음(남이 먼저 랜딩)", br(board, fork, h37, tf([]string{"board", "server", "tools"}, map[string]bool{"board": true}), moved))
	in = br(board, fork, h37, tip, moved)
	in.Base.Top = append(in.Base.Top, "tools")
	expectDrift(t, "39 기준에 있음", in)
	in.Base = DriftBase{}
	expectDrift(t, "40 기준 없어도 낸다", in, "branch new_top warn [tools] ⇒ "+ackCmd+" [랜딩 뒤]")

	in = br(board, fork, head, tip, moved)
	in.Branch.Fork = TreeObs{Err: model.TreeErrTimeout}
	expectDrift(t, "41 fork 못 읽음", in, "branch tree_unknown unknown ?fork_unread")
	in = br(board, fork, head, tip, moved)
	in.Branch.Head = TreeObs{Err: model.TreeErrTimeout}
	expectDrift(t, "41 HEAD 못 읽음", in, "branch tree_unknown unknown ?head_unread")
	in = br(board, fork, head, tip, moved)
	in.Tip = TreeObs{Err: model.TreeErrNoRef}
	expectDrift(t, "끝 못 읽음", in, "branch tree_unknown unknown ?no_ref")

	ab := []model.Subproject{def("board", "a", "b")}
	expectDrift(t, "42 경로 둘 중 하나만 옮김", br(ab, tf([]string{"a", "b"}, map[string]bool{"a": true, "b": true}),
		tf([]string{"b", "z"}, map[string]bool{"a": false, "b": true}), tf([]string{"a", "b"}, map[string]bool{"a": true, "b": true}),
		RenameObs{Renames: model.Renames{Pairs: []model.Rename{{From: "a/f", To: "z/a/f"}}}}),
		"branch scope_missing warn board [a] ⇒ fd project sub set board b z/a --project p --rev 7 --reason 'a 를 z/a 로 옮김' also[z]")

	// [a,b]: fork · 끝에는 a 만, HEAD 에는 b 만 - a 는 빠졌지만 범위 전체는 비지 않았다(HEAD 의 전체 범위로 판정).
	expectDrift(t, "[a,b] 교차 교체", br(ab, tf([]string{"a"}, map[string]bool{"a": true, "b": false}),
		tf([]string{"b"}, map[string]bool{"a": false, "b": true}), tf([]string{"a"}, map[string]bool{"a": true, "b": false}), RenameObs{Err: "x"}),
		"branch scope_missing warn board [a] ⇒ "+tmplSet)
	// 끝의 키 없음은 「있음」이 아니다 - 비웠는지 · 기본 몫인지 모른다.
	expectDrift(t, "끝 키 없음", br(board, fork, head, tf([]string{"board"}, map[string]bool{}), moved),
		"branch new_top warn [web] ⇒ "+ackCmd+" [랜딩 뒤]", "branch tree_unknown unknown board [board] ?path_refused")
	// fork 의 키 없음도 「없었다」가 아니다 - 이 브랜치가 비웠는지 모른다.
	expectDrift(t, "fork 키 없음", br(board, tf([]string{"board", "server"}, map[string]bool{}), head, tip, moved),
		"branch new_top warn [web] ⇒ "+ackCmd+" [랜딩 뒤]", "branch tree_unknown unknown board [board] ?path_refused")
	// HEAD 키 없음이 낀 정의는 비움 확정이 아니고 명령은 틀이다.
	expectDrift(t, "HEAD 키 누락이 낀 정의", br(ab, tf([]string{"a", "b"}, map[string]bool{"a": true, "b": true}),
		tf([]string{"z"}, map[string]bool{"a": false}), tf([]string{"a", "b"}, map[string]bool{"a": true, "b": true}),
		RenameObs{Renames: model.Renames{Pairs: []model.Rename{{From: "a/f", To: "z/a/f"}}}}),
		"branch scope_missing warn board [a] ⇒ "+tmplSet, "branch new_top warn [z] ⇒ "+ackCmd+" [랜딩 뒤]",
		"branch tree_unknown unknown board [b] ?path_refused")
	// 잘린 fork · 끝 목록에 없는 이름은 새 이름의 증거가 아니다.
	tr := fork
	tr.TopTruncated = true
	expectDrift(t, "잘린 fork", br(board, tr, h37, tip, moved), "branch top_unknown unknown ?top_truncated")
	tr = tip
	tr.TopTruncated = true
	expectDrift(t, "잘린 끝", br(board, fork, h37, tr, moved), "branch top_unknown unknown ?top_truncated")
	tr = h37
	tr.TopTruncated = true
	expectDrift(t, "잘린 HEAD - 나열된 이름은 잰다", br(board, fork, tr, tip, moved),
		"branch new_top warn [tools] ⇒ "+ackCmd+" [랜딩 뒤]", "branch top_unknown unknown ?top_truncated")
}

// 칠 명령 글: 인자마다 셸 따옴표, 대상 프로젝트 · 개정, 틀은 자리표시(사례 43 의 판정 쪽 - 실제 CLI 파서 왕복은 cmd/fd 가 잰다).
func TestDriftFixCommand(t *testing.T) {
	for _, c := range []struct {
		f    DriftFix
		want string
	}{
		{DriftFix{Op: "set", Project: "p", Name: "board", Paths: []string{"web/board", "a b", "it's", ":(top)x", "한글"}, Rev: 3, Reason: "board 를 a b 로 옮김"},
			`fd project sub set board web/board 'a b' 'it'\''s' ':(top)x' '한글' --project p --rev 3 --reason 'board 를 a b 로 옮김'`},
		{DriftFix{Op: "rm", Project: "멤버", Name: "x", Rev: 0, Reason: "r"}, `fd project sub rm x --project '멤버' --rev 0 --reason 'r'`},
		{DriftFix{Op: "ack", Project: "p", Reason: DriftAckReason}, ackCmd},
		{DriftFix{Op: "set", Project: "p", Name: "b", Rev: 2, Template: true}, `fd project sub set b '<새 경로…>' --project p --rev 2 --reason '<사유>'`},
	} {
		if got := c.f.Command(); got != c.want {
			t.Errorf("%+v:\n got  %s\n want %s", c.f, got, c.want)
		}
	}
	// 응답 꼴: 칸 이름이 렌더 · 웹의 계약이다.
	b, _ := json.Marshal(Drift{Share: "base", Kind: DriftNewTop, Level: DriftWarn, Paths: []string{"w"}, Fix: &DriftFix{Op: "ack", Project: "p", Reason: "r"}})
	if string(b) != `{"share":"base","kind":"new_top","level":"warn","paths":["w"],"fix":{"op":"ack","project":"p","reason":"r"}}` {
		t.Fatalf("JSON %s", b)
	}
}

// LivePaths 는 살아 있는 정의의 경로만(가려진 정의 제외) 정렬 · 중복 제거한다.
func TestScopeLivePaths(t *testing.T) {
	s := SubprojectScopeOf("p", Roster{Root: "p", Members: map[string]string{"m": "libs"}},
		[]model.Subproject{def("b", "z", "a"), def("c", "libs/x"), def("d", "m1")})
	if got := s.LivePaths(); !slices.Equal(got, []string{"a", "m1", "z"}) {
		t.Fatalf("%v", got)
	}
}

// 치환값 이름(Lossy)은 정체성 비교 전에 미확인이다: 끝의 깨진 이름의 치환값이 기준의 실제 `�` 이름과 같아도 「이미 있던 것」이
// 아니고, fork 의 깨진 이름이 HEAD 의 정상 이름을 「이미 있던 것」으로 만들지 않는다.
func TestSubprojectDriftLossyNamesAreNotIdentity(t *testing.T) {
	board := []model.Subproject{def("board", "board")}
	in := baseIn(board, []string{"board"}, map[string]bool{"board": true})
	in.Base.Top = []string{"board", "x�"} // 기준에 실제로 `�` 가 든 이름이 있었다
	in.Tip.Facts.Top = append(in.Tip.Facts.Top, model.TreeName{Name: "x�", Lossy: true})
	expectDrift(t, "기준의 실제 \\uFFFD 이름과 같은 치환값", in, "base top_unknown unknown [x�] ?top_lossy")

	fork := tf([]string{"board"}, map[string]bool{"board": true})
	fork.Top = append(fork.Top, model.TreeName{Name: "web", Lossy: true})
	head := tf([]string{"board", "web"}, map[string]bool{"board": true})
	br := DriftInput{Project: "p", Defs: board, Rev: 7, Base: DriftBase{Known: true, Top: []string{"board"}},
		Tip:    TreeObs{Facts: tf([]string{"board"}, map[string]bool{"board": true})},
		Branch: &BranchObs{Name: "mu-x", Fork: TreeObs{Facts: fork}, Head: TreeObs{Facts: head}}}
	expectDrift(t, "fork 의 깨진 이름은 HEAD 의 정상 이름의 증거가 아니다", br, "branch new_top warn [web] ⇒ "+ackCmd+" [랜딩 뒤]")

	// 저장된 쪽도 같다: 깨진 이름을 승인한 기준(ack 는 치환값 `x�` 를 그대로 남긴다) 뒤 그것을 실제 `�` 가 든 정상 이름으로 바꿔도, 그
	// 이름은 기준과 글이 같다는 것만으로 「이미 있던 것」이 아니다 - 조용히 사라지지 않고 미확인이다.
	acked := baseIn(board, []string{"board"}, map[string]bool{"board": true})
	acked.Base.Top = []string{"board", "x\uFFFD"}
	acked.Tip.Facts.Top = append(acked.Tip.Facts.Top, model.TreeName{Name: "x\uFFFD"})
	expectDrift(t, "깨진 이름 ack 뒤 실제 \\uFFFD 이름", acked, "base top_unknown unknown [x\uFFFD] ?top_lossy")
	// 브랜치 몫도: fork · 끝에 있던 실제 `�` 이름도 HEAD 의 같은 글 이름의 증거가 아니다.
	fork = tf([]string{"board", "y\uFFFD"}, map[string]bool{"board": true})
	br.Branch.Fork = TreeObs{Facts: fork}
	br.Branch.Head = TreeObs{Facts: tf([]string{"board", "y\uFFFD"}, map[string]bool{"board": true})}
	expectDrift(t, "fork 의 실제 \\uFFFD 이름", br, "branch top_unknown unknown [y\uFFFD] ?top_lossy")
}

// 모호한 옮김 짝(같은 내용의 목적지가 둘 이상 - git 이 고른 짝은 후보 하나)은 구체 명령의 증거가 아니다: 경고는 남고 명령은 틀이다.
func TestSubprojectDriftAmbiguousRenameIsTemplate(t *testing.T) {
	in := baseIn([]model.Subproject{def("board", "board")}, []string{"x", "y"}, map[string]bool{"board": false})
	in.Base.Top = []string{"board"}
	in.Moves = map[string]RenameObs{"board": {Renames: model.Renames{Pairs: []model.Rename{{From: "board/a", To: "x/board/a", Ambiguous: true}}}}}
	expectDrift(t, "모호한 짝", in, "base scope_empty warn board [board] ⇒ "+tmplSet,
		"base new_top warn [x] ⇒ "+ackCmd, "base new_top warn [y] ⇒ "+ackCmd)
	in.Moves["board"].Renames.Pairs[0].Ambiguous = false
	expectDrift(t, "같은 짝이 모호하지 않으면 구체", in,
		"base scope_empty warn board [board] ⇒ fd project sub set board x/board --project p --rev 7 --reason 'board 를 x/board 로 옮김' also[x]",
		"base new_top warn [y] ⇒ "+ackCmd)
}

// 구체 set 의 사유는 서버 상한(SubprojectReasonMax rune) 안이다: 긴 경로 여럿을 옮기면 앞에서부터 들어가는 만큼만 싣고 나머지는 수로
// 센다(경로 열 전체를 이으면 서버가 거절한다). 하나도 안 들어가면 수만 적는다.
func TestSubprojectDriftMoveReasonFitsTheServer(t *testing.T) {
	var paths []string
	present := map[string]bool{}
	var pairs []model.Rename
	for i := range 12 {
		p := fmt.Sprintf("%s%02d", strings.Repeat("가", 160), i) // 경로 하나 482 바이트 · 162 자
		paths = append(paths, p)
		present[p] = false
		pairs = append(pairs, model.Rename{From: p + "/f", To: "n/" + p + "/f"})
	}
	in := baseIn([]model.Subproject{def("big", paths...)}, []string{"n"}, present)
	in.Base.Top = []string{}
	in.Moves = map[string]RenameObs{"big": {Renames: model.Renames{Pairs: pairs}}}
	got := SubprojectDrift(in)
	if len(got) != 1 || got[0].Fix == nil || got[0].Fix.Template {
		t.Fatalf("구체 명령이 아니다: %q", lines(got))
	}
	r := got[0].Fix.Reason
	if n := len([]rune(r)); n > SubprojectReasonMax || !strings.HasSuffix(r, "곳") || !strings.Contains(r, " 외 ") {
		t.Fatalf("사유 %d 자: %q", n, r)
	}
	long := [][2]string{{strings.Repeat("a", 1500), strings.Repeat("b", 1500)}}
	if r := moveReason(long); r != "범위 경로 1개를 옮김" {
		t.Fatalf("하나도 안 들어감: %q", r)
	}
	edge := [][2]string{{"a", "b"}}
	if r := moveReason(edge); r != "a 를 b 로 옮김" {
		t.Fatalf("짧은 것: %q", r)
	}
}

// 틀은 그대로 붙여 넣어도 서지 않는다: 사람이 채울 값(set 의 경로 · 모든 틀의 사유)은 자리표시이고 자리표시는 DriftHole 이다 - 틀에
// 구체 사유가 들어 있어도(가려짐 rm 틀 등) 사유 자리에는 자리표시가 온다. 구체 값에 자리표시 꼴이 있으면 구체 명령이 아니다.
func TestDriftTemplatesCarryOnlyHoles(t *testing.T) {
	for _, f := range []DriftFix{
		{Op: model.SubprojectSet, Project: "p", Name: "b", Rev: 2, Template: true},
		{Op: model.SubprojectRm, Project: "p", Name: "b", Rev: 2, Template: true, Reason: "멤버 m 자리와 겹쳐 지움"},
		{Op: model.SubprojectAck, Project: "p", Template: true},
		{Op: model.SubprojectAck, Project: "p", Template: true, Reason: DriftAckReason},
	} {
		_, paths, reason := f.Values()
		if !DriftHole(reason) || (f.Op == model.SubprojectSet && (len(paths) != 1 || !DriftHole(paths[0]))) {
			t.Errorf("%+v: 채울 자리가 자리표시가 아니다: %q %q", f, paths, reason)
		}
	}
	if DriftHole("<") || DriftHole("a<b>") || !DriftHole(" <x> ") {
		t.Fatal("자리표시 꼴")
	}
	if commandSafe("p", "b", []string{"<web>"}, "r") || commandSafe("p", "b", nil, "<r>") {
		t.Fatal("자리표시 꼴 값은 구체 명령이 아니다")
	}
}
