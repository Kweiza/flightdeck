package judge

import (
	"fmt"
	"math/rand"
	"slices"
	"strings"
	"testing"

	"github.com/kweiza/flightdeck/internal/model"
)

// 받는 세션 사다리 표. 프로젝트 p 에 서브 프로젝트 board(board) · hooks(hooks), 프로젝트 p 는 워크스페이스 루트 r 의 멤버(자리 apps/p),
// 루트 r 에 서브 프로젝트 docs(docs). 후보는 모두 기계 m 의 받는 곳이다.

func ladderScopes() (SubprojectScope, SubprojectScope) {
	sp := SubprojectScopeOf("p", Roster{Root: "r", Members: map[string]string{"p": "apps/p"}}, []model.Subproject{
		{Name: "board", Paths: []string{"board"}}, {Name: "hooks", Paths: []string{"hooks"}},
	})
	sr := SubprojectScopeOf("r", Roster{Root: "r", Members: map[string]string{"p": "apps/p"}}, []model.Subproject{
		{Name: "docs", Paths: []string{"docs"}},
	})
	return sp, sr
}

// rcand 는 사람이 연 claude 조정 세션 후보다. rel 이 "-" 면 NULL(모름)이다.
func rcand(id, project, cc, rel string) LadderCandidate {
	c := LadderCandidate{Session: RungSession{SessionID: id, CCSessionID: cc}, Project: project,
		Machine: "m", CC: cc, Harness: model.HarnessClaude, Attended: bp(true)}
	if rel != "-" {
		c.LaunchRel = strp(rel)
	}
	return c
}

// unattended 는 사람이 연 세션이 아니라고 관측된 후보다(조정 판정에서 떨어진다).
func unattended(c LadderCandidate) LadderCandidate {
	c.Attended = bp(false)
	return c
}

func ladderIn(paths []string, pin string, keys []CardSession, cands ...LadderCandidate) LadderInput {
	sp, sr := ladderScopes()
	return LadderInput{Project: "p", CardSessions: keys, BranchesKnown: true, Attach: AttachOf(paths, pin, sp), ScopeP: sp,
		Root: "r", ScopeR: sr, Candidates: cands}
}

// ladderString 은 칸 목록을 「번호[이름 서브]:세션,세션」으로 접는다.
func ladderString(rs []Rung) string {
	var parts []string
	for _, r := range rs {
		var ids []string
		for _, s := range r.Sessions {
			ids = append(ids, s.SessionID)
		}
		name := r.Name
		if r.Subproject != "" {
			name += " " + r.Subproject
		}
		parts = append(parts, fmt.Sprintf("%d[%s]:%s", r.Rung, name, strings.Join(ids, ",")))
	}
	return strings.Join(parts, " ")
}

func TestDoorbellLadderTable(t *testing.T) {
	key := func(cc string) []CardSession { return []CardSession{{Machine: "m", CC: cc}} }
	board := []string{"board/a.go"}
	codex := rcand("s-codex", "p", "cc-x", "board")
	codex.Harness = "codex"
	worker := rcand("s-worker", "p", "cc-w", "board")
	worker.Attended = bp(false)
	legacy := rcand("s-legacy", "p", "cc-l", "-")
	legacy.Harness, legacy.Attended = "", nil
	otherMachine := rcand("s-om", "p", "cc-1", "")
	otherMachine.Machine = "m2"
	pinLostT := []string{"hooks/x"}

	cases := []struct {
		name string
		in   LadderInput
		want string
	}{
		{"1 카드를 띄운 조정 세션만 ①", ladderIn(board, "", key("cc-1"), rcand("s1", "p", "cc-1", "board"), rcand("s2", "p", "cc-2", "board")),
			"1[card]:s1 2[subproject board]:s2 5[project_all]:"},
		{"2 ① 은 같은 cc 의 다른 행 · 다른 프로젝트 행도", ladderIn(board, "", key("cc-1"), rcand("s9", "r", "cc-1", "")),
			"1[card]:s9"},
		{"2b ① 다른 기계의 같은 cc 는 아니다", ladderIn(board, "", key("cc-1"), otherMachine), "3[project]:s-om"},
		{"3 카드 세션에 받는 곳 없음 → ②", ladderIn(board, "", key("cc-gone"), rcand("s2", "p", "cc-2", "board/src")),
			"2[subproject board]:s2"},
		{"5 고정 hooks", ladderIn(board, "hooks", nil, rcand("s1", "p", "cc-1", "board"), rcand("s2", "p", "cc-2", "hooks")),
			"2[subproject hooks]:s2 3[project]: 5[project_all]:s1"},
		{"6 걸친 카드는 ② 건너뜀 → ③", ladderIn([]string{"board/a", "hooks/b"}, "", nil, rcand("s1", "p", "cc-1", "board"), rcand("s3", "p", "cc-3", "")),
			"3[project]:s3 5[project_all]:s1"},
		{"7 사라진 고정은 현재 paths 로 다시 분류", ladderIn(pinLostT, "gone", nil, rcand("s2", "p", "cc-2", "hooks")),
			"2[subproject hooks]:s2"},
		{"8 확인된 뿌리 \"\" 는 ③, NULL 은 ③ 아님(⑤)", ladderIn([]string{"x.go"}, "", nil, rcand("s3", "p", "cc-3", ""), rcand("s4", "p", "cc-4", "-")),
			"3[project]:s3 5[project_all]:s4"},
		{"8b NULL 은 ② 도 아님", ladderIn(board, "", nil, rcand("s4", "p", "cc-4", "-")), "5[project_all]:s4"},
		{"9 다른 갈래에서 띄운 세션만 → ⑤", ladderIn(board, "", nil, rcand("s2", "p", "cc-2", "hooks")), "5[project_all]:s2"},
		{"10 멤버 카드 + 루트 뿌리 세션 → ④", ladderIn(board, "", nil, rcand("sr", "r", "cc-r", "")), "4[workspace_root]:sr"},
		{"11 루트의 서브 프로젝트에서 띄운 루트 세션은 ④ 아님", ladderIn(board, "", nil, rcand("sr", "r", "cc-r", "docs")), ""},
		{"11b 루트 NULL 행은 ④ 아님", ladderIn(board, "", nil, rcand("sr", "r", "cc-r", "-")), ""},
		{"13 후보 0", ladderIn(board, "", key("cc-1")), ""},
		{"15 ① 과 ③ 둘 다 드는 세션은 ① 에만", ladderIn([]string{"x.go"}, "", key("cc-1"), rcand("s1", "p", "cc-1", ""), rcand("s3", "p", "cc-3", "")),
			"1[card]:s1 3[project]:s3"},
		{"17 codex · attended=false 행은 어느 칸에도 없다", ladderIn(board, "", key("cc-x"), codex, worker), ""},
		{"17b 옛 행(미상)은 ① · ⑤ 에 호환으로 선다", ladderIn(board, "", key("cc-l"), legacy), "1[card]:s-legacy"},
		{"17c 옛 행은 ⑤ 에도", ladderIn(board, "", nil, legacy), "5[project_all]:s-legacy"},
		{"18 직접 키가 살아 있으면 ① 은 그것만(같은 cc 로 다른 프로젝트에서 다시 연 세션은 아니다)",
			ladderIn([]string{"x.go"}, "", []CardSession{{ID: "sA", Machine: "m", CC: "cc-1"}}, rcand("sA", "p", "cc-1", ""), rcand("sB", "q", "cc-1", "")),
			"1[card]:sA"},
		{"18b 직접 키의 받는 곳이 없을 때만 보조 키",
			ladderIn([]string{"x.go"}, "", []CardSession{{ID: "sGone", Machine: "m", CC: "cc-1"}}, rcand("sA", "p", "cc-1", ""), rcand("sB", "q", "cc-1", "")),
			"1[card]:sA,sB"},
		{"18c 직접 키가 조정 판정에서 떨어지면(사람이 연 세션 아님) 보조 키",
			ladderIn([]string{"x.go"}, "", []CardSession{{ID: "sA", Machine: "m", CC: "cc-1"}}, unattended(rcand("sA", "p", "cc-1", "")), rcand("sB", "q", "cc-1", "")),
			"1[card]:sB"},
		{"18d 카드 세션마다 따로: 하나는 직접, 하나는 보조",
			ladderIn([]string{"x.go"}, "", []CardSession{{ID: "sA", Machine: "m", CC: "cc-1"}, {ID: "sGone", Machine: "m", CC: "cc-2"}},
				rcand("sA", "p", "cc-1", ""), rcand("sB", "q", "cc-1", ""), rcand("sC", "q", "cc-2", "")),
			"1[card]:sA,sC"},
		{"cc 빈 카드 세션 열쇠는 아무것도 안 맞춘다", ladderIn(board, "", []CardSession{{Machine: "m"}}, rcand("se", "p", "", "x")),
			"3[project]:se"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := ladderString(DoorbellLadder(c.in))
			if got != normLadder(c.want) {
				t.Fatalf("사다리 = %q, %q 여야 한다", got, normLadder(c.want))
			}
		})
	}
}

// normLadder 는 기대 문자열에서 빈 칸(「N[이름]:」로 끝나 세션이 없는 칸)을 뺀다 - 빈 칸은 응답에 안 나온다.
func normLadder(s string) string {
	var out []string
	for _, tok := range splitRungs(s) {
		if !strings.HasSuffix(tok, ":") {
			out = append(out, tok)
		}
	}
	return strings.Join(out, " ")
}

func splitRungs(s string) []string {
	var out []string
	for _, f := range strings.Fields(s) {
		if len(out) > 0 && !strings.Contains(f, "[") { // 「subproject board]:s2」 처럼 이름 안 빈칸으로 갈린 조각
			out[len(out)-1] += " " + f
			continue
		}
		out = append(out, f)
	}
	return out
}

// 갈래 재료를 못 읽었으면 ② · ③ · ④ 를 판정하지 않는다: ① 과 ⑤ 만(확정한 ① → 프로젝트 한정 ⑤).
func TestDoorbellLadderUnknownBranchesKeepsCardAndProject(t *testing.T) {
	in := ladderIn([]string{"board/a.go"}, "", []CardSession{{Machine: "m", CC: "cc-1"}},
		rcand("s1", "r", "cc-1", ""), rcand("s2", "p", "cc-2", "board"), rcand("s3", "p", "cc-3", ""), rcand("sr", "r", "cc-r", ""))
	in.BranchesKnown = false
	if got := ladderString(DoorbellLadder(in)); got != "1[card]:s1 5[project_all]:s2,s3" {
		t.Fatalf("재료 없는 사다리 = %q", got)
	}
}

// 루트이거나 워크스페이스 밖이면 ④ 를 건너뛴다.
func TestDoorbellLadderSkipsWorkspaceRootOutsideAMember(t *testing.T) {
	for _, root := range []string{"", "p"} {
		in := ladderIn([]string{"x.go"}, "", nil, rcand("sr", "r", "cc-r", ""))
		in.Root = root
		if got := ladderString(DoorbellLadder(in)); got != "" {
			t.Fatalf("루트 %q: 사다리 = %q, ④ 가 없어야 한다", root, got)
		}
	}
	// 카드 프로젝트가 루트 자신이면 루트 색인으로 다시 재지 않는다: 다른 갈래(board)에서 띄운 p 세션은 ⑤ 다.
	in := ladderIn([]string{"hooks/x"}, "", nil, rcand("sb", "p", "cc-b", "board"))
	in.Root = "p"
	if got := ladderString(DoorbellLadder(in)); got != "5[project_all]:sb" {
		t.Fatalf("루트인 카드의 사다리 = %q, ④ 가 없어야 한다", got)
	}
}

// 입력 순서를 섞어도 같다(칸 안 세션 id 순 · 칸 번호 순). ⑤ 는 중복 제거 전에는 ② · ③ 의 합집합 이상이다.
func TestDoorbellLadderIsOrderFreeAndProjectAllCoversBeforeDedup(t *testing.T) {
	cands := []LadderCandidate{rcand("s5", "p", "cc-5", ""), rcand("s1", "p", "cc-1", "board"), rcand("s4", "p", "cc-4", "hooks"),
		rcand("s2", "p", "cc-2", "board/x"), rcand("s3", "p", "cc-3", "-"), rcand("s0", "r", "cc-0", "")}
	base := ladderString(DoorbellLadder(ladderIn([]string{"board/a"}, "", []CardSession{{Machine: "m", CC: "cc-4"}}, cands...)))
	if base != "1[card]:s4 2[subproject board]:s1,s2 3[project]:s5 4[workspace_root]:s0 5[project_all]:s3" {
		t.Fatalf("기준 사다리 = %q", base)
	}
	r := rand.New(rand.NewSource(7))
	for i := 0; i < 20; i++ {
		sh := slices.Clone(cands)
		r.Shuffle(len(sh), func(a, b int) { sh[a], sh[b] = sh[b], sh[a] })
		if got := ladderString(DoorbellLadder(ladderIn([]string{"board/a"}, "", []CardSession{{Machine: "m", CC: "cc-4"}}, sh...))); got != base {
			t.Fatalf("섞은 입력 %d: %q ≠ %q", i, got, base)
		}
	}
	// 중복 제거 전: ⑤ ⊇ ② ∪ ③. 기대는 손으로 적은 독립 표다(판정 결과로 짓지 않는다). 후보마다 혼자 넣어 ② · ③ 은 갈래를 아는
	// 사다리에서, ⑤ 는 위 칸을 끈 사다리(갈래 모름 · 카드 세션 없음 - ⑤ 판정만 남는다)에서 잰다.
	type want struct{ upper, all bool } // upper: ② 나 ③ 에 선다, all: ⑤ 에 선다
	table := map[string]want{
		"s5": {upper: true, all: true},   // ③ 뿌리
		"s1": {upper: true, all: true},   // ② board
		"s4": {upper: false, all: true},  // 다른 갈래 hooks
		"s2": {upper: true, all: true},   // ② board 아래
		"s3": {upper: false, all: true},  // 띄운 자리 모름
		"s0": {upper: false, all: false}, // 다른 프로젝트(루트)
	}
	in := ladderIn([]string{"board/a"}, "", nil, cands...)
	for _, c := range cands {
		w, ok := table[c.Session.SessionID]
		if !ok {
			t.Fatalf("%s 의 기대가 표에 없다", c.Session.SessionID)
		}
		alone := in
		alone.Candidates = []LadderCandidate{c}
		upper := false
		for _, rg := range DoorbellLadder(alone) {
			upper = upper || rg.Rung == RungSubproject || rg.Rung == RungProject
		}
		only5 := alone
		only5.BranchesKnown = false
		all := ladderString(DoorbellLadder(only5)) == "5[project_all]:"+c.Session.SessionID
		if upper != w.upper || all != w.all {
			t.Fatalf("%s: ②③ %v · ⑤ %v, 표는 ②③ %v · ⑤ %v", c.Session.SessionID, upper, all, w.upper, w.all)
		}
		if upper && !all {
			t.Fatalf("%s 는 ② · ③ 인데 ⑤ 에 안 든다", c.Session.SessionID)
		}
	}
}

// 응답 꼴: 빈 사다리는 nil 이 아니라 빈 배열이고, 칸의 sessions 도 빈 배열이 아니다.
func TestDoorbellLadderEmptyIsAnEmptySlice(t *testing.T) {
	if got := DoorbellLadder(ladderIn(nil, "", nil)); got == nil || len(got) != 0 {
		t.Fatalf("빈 사다리 = %#v, 빈 배열이어야 한다", got)
	}
	for n := RungCard; n <= RungProjectAll; n++ {
		if RungNames[n] == "" {
			t.Fatalf("칸 %d 의 이름이 없다", n)
		}
	}
}
