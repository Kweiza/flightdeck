package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/gitreader"
	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/store"
)

// 서브 프로젝트 낡음의 기본 브랜치 몫(SubprojectHealth)을 잰다: 진짜 저장소로 성공 기준 시나리오, 정의 0 의 비용 0, 쓰기 0(ref_state
// 포함 내용 비교), 화면 · 진단 자리(판정 자리를 안 잡는다), 예산 넘김, 선점 HEAD 상한 · 못 찾은 워크트리, 원장 재료 실패 단계.

// countGit 은 진짜 리더를 감싸 메서드마다 부른 수를 센다.
type countGit struct {
	GitReader
	tip, facts, renames, worktrees, ref atomic.Int64
}

func (g *countGit) BranchTip(ctx context.Context, b string) (string, error) {
	g.tip.Add(1)
	return g.GitReader.BranchTip(ctx, b)
}
func (g *countGit) TreeFacts(ctx context.Context, c string, p []string) (model.TreeFacts, error) {
	g.facts.Add(1)
	return g.GitReader.TreeFacts(ctx, c, p)
}
func (g *countGit) RenamedPaths(ctx context.Context, a, b string) (model.Renames, error) {
	g.renames.Add(1)
	return g.GitReader.RenamedPaths(ctx, a, b)
}
func (g *countGit) Worktrees(ctx context.Context) ([]gitreader.Worktree, error) {
	g.worktrees.Add(1)
	return g.GitReader.Worktrees(ctx)
}
func (g *countGit) BoundedWorktrees(ctx context.Context) ([]gitreader.Worktree, error) {
	g.worktrees.Add(1)
	return g.GitReader.BoundedWorktrees(ctx)
}
func (g *countGit) Ref(ctx context.Context, r string) (model.RefState, error) {
	g.ref.Add(1)
	return g.GitReader.Ref(ctx, r)
}
func (g *countGit) total() int64 {
	return g.tip.Load() + g.facts.Load() + g.renames.Load() + g.worktrees.Load() + g.ref.Load()
}

// newHealthFixture 는 subFixture 에 세는 리더를 단다.
func newHealthFixture(t *testing.T, opts ...Option) (subFixture, *countGit) {
	t.Helper()
	cg := &countGit{}
	f := newSubprojectFixture(t, append(opts, WithGitFactory(func(repo string) GitReader {
		cg.GitReader = gitreader.New(repo)
		return cg
	}))...)
	return f, cg
}

func (f subFixture) page(t *testing.T) SubprojectsPage {
	t.Helper()
	p, err := f.s.Subprojects(ctx(), "p", SubprojectsQuery{})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func healthLines(h *SubprojectHealth) []string {
	if h == nil {
		return nil
	}
	out := []string{}
	for _, d := range h.Items {
		out = append(out, DriftLine(d))
	}
	return out
}

// 성공 기준 시나리오(기본 브랜치 몫): 범위 폴더를 옮긴 커밋이 기본 브랜치에 들어오면 ls 가 그대로 칠 명령을 내고, 그 명령을 치면
// 다음 읽기에서 줄이 사라진다. 새 최상위는 그 명령이 함께 푼다.
func TestSubprojectHealthMoveScenario(t *testing.T) {
	f, _ := newHealthFixture(t)
	writeFile(t, f.repo, "board/a.go", "package a\n")
	runGit(t, f.repo, "add", "-A")
	runGit(t, f.repo, "commit", "-q", "-m", "board")
	f.revise(t, aliceScreen(), subSet("board", "board"))

	p := f.page(t)
	if p.Health == nil || p.Health.Warn != 0 || p.Health.Unknown != 1 || p.Health.BaseRev != 0 ||
		!slices.Equal(healthLines(p.Health), []string{"? 새 최상위: 미확인(기준 없음, fd project sub ack). 칠 명령(채워라): fd project sub ack --project p --reason '<사유>'"}) {
		t.Fatalf("기준 없음: %+v %q", p.Health, healthLines(p.Health))
	}
	f.revise(t, aliceScreen(), subAck())
	p = f.page(t)
	tip := strings.TrimSpace(runGit(t, f.repo, "rev-parse", "main"))
	if h := p.Health; h.Warn+h.Pending+h.Unknown != 0 || h.Rev != 2 || h.BaseRev != 2 || h.Tip != tip || h.At.IsZero() ||
		h.Line() != "서브 프로젝트 낡음 없음(기본 브랜치 "+tip[:12]+" · 개정 2)" {
		t.Fatalf("ack 뒤 깨끗해야 한다: %+v %s", h, h.Line())
	}

	runGit(t, f.repo, "mv", "board", "web")
	writeFile(t, f.repo, "web/keep.txt", "x\n")
	runGit(t, f.repo, "mv", "web", "tmpweb")
	runGit(t, f.repo, "commit", "-q", "-m", "tmp")
	// 폴더 옮김: board/ → web/board/
	runGit(t, f.repo, "reset", "-q", "--hard", tip)
	runGit(t, f.repo, "mv", "board", "boardtmp")
	if err := mkdirAll(filepath.Join(f.repo, "web")); err != nil {
		t.Fatal(err)
	}
	runGit(t, f.repo, "mv", "boardtmp", "web/board")
	runGit(t, f.repo, "commit", "-q", "-m", "move")

	p = f.page(t)
	want := []string{"⚠ board 범위 비움. 칠 명령: fd project sub set board web/board --project p --rev 2 --reason 'board 를 web/board 로 옮김' (새 최상위 web 도 함께 풀린다)"}
	if got := healthLines(p.Health); !slices.Equal(got, want) || p.Health.Warn != 1 {
		t.Fatalf("옮김 뒤:\n%q\n%q", got, want)
	}
	if l := p.Health.Line(); l != "서브 프로젝트 낡음 1건: board 범위 비움" {
		t.Fatalf("Line %q", l)
	}
	rev := int64(2)
	in := subSet("board", "web/board")
	in.ExpectedRev = &rev
	f.revise(t, aliceScreen(), in)
	if p = f.page(t); p.Health.Warn+p.Health.Unknown+p.Health.Pending != 0 {
		t.Fatalf("칠 명령 뒤 줄이 남았다: %q", healthLines(p.Health))
	}
}

func mkdirAll(p string) error { return os.MkdirAll(p, 0o755) }

// 끝에 없는 경로가 살아 있는 선점 브랜치의 HEAD 에 있으면 「아직 없음」이다(경고가 아니다). 선점 세션의 워크트리를 서버 저장소의
// 목록에서 찾는다.
func TestSubprojectHealthPendingOnClaimedBranch(t *testing.T) {
	f, cg := newHealthFixture(t)
	wt := filepath.Join(filepath.Dir(f.repo), "wt-x")
	runGit(t, f.repo, "worktree", "add", "-q", "-b", "mu-x", wt)
	writeFile(t, wt, "board/a.go", "package a\n")
	runGit(t, wt, "add", "-A")
	runGit(t, wt, "commit", "-q", "-m", "board on branch")
	f.revise(t, aliceScreen(), subSet("board", "board"))
	f.revise(t, aliceScreen(), subAck())

	sess, _, err := f.st.OpenSession(ctx(), "p", "m", wt, "cc-x", "x", time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	rawExec(t, f.st, fmt.Sprintf(`INSERT INTO claim(project, item_id, session_id, at) VALUES ('p', 'x', '%s', '2026-01-01T00:00:00.000000Z')`, sess.ID))
	p := f.page(t)
	if got := healthLines(p.Health); !slices.Equal(got, []string{"· board, 브랜치 mu-x 에 있음"}) || p.Health.Warn != 0 || p.Health.Pending != 1 {
		t.Fatalf("pending: %q %+v", got, p.Health)
	}
	if p.Health.Line() != "서브 프로젝트 낡음 없음 · 아직 없음 1건(board, 브랜치 mu-x 에 있음)" {
		t.Fatalf("Line %q", p.Health.Line())
	}
	// 워크트리를 목록에서 못 찾는 선점(다른 기기의 경로)은 저장소 HEAD 로 대신하지 않는다 - 비움을 확정하지 않는다.
	other, _, err := f.st.OpenSession(ctx(), "p", "m", "/elsewhere/wt", "cc-y", "y", time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	rawExec(t, f.st, `UPDATE claim SET released_at = '2026-01-01T00:00:01.000000Z' WHERE released_at IS NULL`)
	rawExec(t, f.st, `INSERT INTO item(project, id, title, body, paths, labels, state, created_at) VALUES
		('p', 'y', 't', 'b', '[]', '[]', 'open', '2026-01-01T00:00:00.000000Z')`)
	rawExec(t, f.st, fmt.Sprintf(`INSERT INTO claim(project, item_id, session_id, at) VALUES ('p', 'y', '%s', '2026-01-01T00:00:02.000000Z')`, other.ID))
	refs := cg.ref.Load()
	p = f.page(t)
	if got := healthLines(p.Health); !slices.Equal(got,
		[]string{"? board 범위: 미확인(기본 브랜치에 없다 · 선점 브랜치를 다 못 읽어 아직 없음인지 모른다)"}) || p.Health.Warn != 0 {
		t.Fatalf("못 찾은 선점: %q", got)
	}
	if cg.ref.Load() != refs {
		t.Fatalf("저장소 HEAD(Ref)로 대신 읽었다")
	}
}

// 정의가 없으면 건강 칸이 없고, 보드 · GET 이 건강 몫 git(끝 · 나무 · 옮김 · 목록 · Ref)을 0 번 부르며 자리를 기다리지 않는다.
func TestSubprojectHealthCostsNothingWithoutDefinitions(t *testing.T) {
	f, cg := newHealthFixture(t)
	var waited atomic.Int64
	f.s.dc.slotWait = func(readMode) { waited.Add(1) }
	for range cap(f.s.dc.judgeSem) { // 판정 자리를 다 채워 둔다 - 건강이 그 자리를 기다리면 멈춘다
		f.s.dc.judgeSem <- struct{}{}
	}
	p := f.page(t)
	if p.Health != nil || cg.total() != 0 || waited.Load() != 0 {
		t.Fatalf("정의 0: 건강 %+v · git %d · 자리 기다림 %d", p.Health, cg.total(), waited.Load())
	}
	b, _ := json.Marshal(p)
	if strings.Contains(string(b), `"health"`) {
		t.Fatalf("칸이 실렸다: %s", b)
	}
	before := cg.total()
	v, err := f.s.Board(ctx(), "p", BoardOptions{IncludeQueue: true})
	if err != nil || v.SubprojectHealth != nil {
		t.Fatalf("보드: %v %+v", err, v.SubprojectHealth)
	}
	if n := cg.tip.Load() + cg.facts.Load() + cg.renames.Load(); n != 0 {
		t.Fatalf("보드가 건강 몫 git 을 %d 번 불렀다(전체 %d → %d)", n, before, cg.total())
	}
}

// GET(진단)은 판정 자리(readNow)를 잡지 않는다 - 판정 자리를 다 채워도 막히지 않고 기다림도 없다. 보드는 화면 자리이고 옮김 diff 를
// 안 띄운다(제안은 틀).
func TestSubprojectHealthSlotsAndProposalsBySurface(t *testing.T) {
	f, cg := newHealthFixture(t)
	f.revise(t, aliceScreen(), subSet("board", "board"))
	f.revise(t, aliceScreen(), subAck())
	var waits []readMode
	f.s.dc.slotWait = func(m readMode) { waits = append(waits, m) }
	for range cap(f.s.dc.judgeSem) {
		f.s.dc.judgeSem <- struct{}{}
	}
	p := f.page(t)
	if p.Health == nil || p.Health.Warn != 1 || len(waits) != 0 {
		t.Fatalf("GET: %+v · 기다림 %v", p.Health, waits)
	}
	r0 := cg.renames.Load()
	v, err := f.s.Board(ctx(), "p", BoardOptions{IncludeQueue: true})
	if err != nil || v.SubprojectHealth == nil || v.SubprojectHealth.Warn != 1 || cg.renames.Load() != r0 {
		t.Fatalf("보드: %v %+v · 옮김 %d→%d", err, v.SubprojectHealth, r0, cg.renames.Load())
	}
	if fx := v.SubprojectHealth.Items[0].Fix; fx == nil || !fx.Template {
		t.Fatalf("보드의 범위 경고 명령은 틀이어야 한다: %+v", fx)
	}
}

// 건강 읽기는 원장을 쓰지 않는다 - ref_state 를 포함한 내용 비교로 잰다(행 수가 아니라). 끝을 ref 보관(rememberRef)으로 읽으면
// ref_state 의 at 이 바뀌어 빨갛다.
func TestSubprojectHealthWritesNothing(t *testing.T) {
	f, _ := newHealthFixture(t, WithScreenSnapshots(time.Hour, 2*time.Hour, 5*time.Second))
	f.revise(t, aliceScreen(), subSet("board", "board"))
	dump := func() string {
		var b strings.Builder
		for _, tbl := range []string{"ref_state", "event", "idempotency", "project_subproject", "project_subproject_revision", "session",
			"claim", "item", "project"} {
			rows, err := f.st.DB().QueryContext(ctx(), `SELECT row_to_json(t)::text FROM `+tbl+` t ORDER BY 1`)
			if err != nil {
				t.Fatal(err)
			}
			for rows.Next() {
				var s string
				if err := rows.Scan(&s); err != nil {
					t.Fatal(err)
				}
				b.WriteString(tbl + " " + s + "\n")
			}
			rows.Close()
		}
		return b.String()
	}
	// GET 은 ref 보관을 거치는 길이 없다 - 빈 ref_state 에서 GET 뒤에도 비어 있어야 한다(끝을 refState · rememberRef 로 읽으면 행이 생긴다).
	before := dump()
	_ = f.page(t)
	if after := dump(); after != before {
		t.Fatalf("GET 의 건강 읽기가 원장을 바꿨다:\n--- 앞\n%s--- 뒤\n%s", before, after)
	}
	// 보드의 기존 축(겹침 · 브랜치)은 기본 브랜치 끝을 ref 보관에 남긴다 - 이 커밋 몫이 아니라 화면 보관본을 켜고 먼저 채운 뒤 시계를
	// 세워, 기존 축은 보관본을 쓰고 건강 축만 새로 읽게 해 잰다.
	if _, err := f.s.Board(ctx(), "p", BoardOptions{IncludeQueue: true}); err != nil {
		t.Fatal(err)
	}
	frozen := f.s.now()
	f.s.now = func() time.Time { return frozen }
	before = dump()
	if !strings.Contains(before, "ref_state ") {
		t.Fatalf("ref 보관이 안 찼다 - 비교가 ref_state 에 닿지 않는다:\n%s", before)
	}
	if v, err := f.s.Board(ctx(), "p", BoardOptions{IncludeQueue: true}); err != nil || v.SubprojectHealth == nil {
		t.Fatalf("보드: %v %+v", err, v.SubprojectHealth)
	}
	if after := dump(); after != before {
		t.Fatalf("보드의 건강 읽기가 원장을 바꿨다:\n--- 앞\n%s--- 뒤\n%s", before, after)
	}
}

// 예산을 넘기면 그 축만 미확인(timeout)이고 응답은 선다 - 가려짐은 그대로 낸다.
func TestSubprojectHealthBudgetIsAxisOnly(t *testing.T) {
	g := &treeGit{facts: func(ctx context.Context, _ int64, _ string, _ []string) (model.TreeFacts, error) {
		<-ctx.Done()
		return model.TreeFacts{}, ctx.Err()
	}}
	tg := &tipGit{GitReader: g, tip: strings.Repeat("1", 40)}
	s := memoSvc(tg)
	s.log = slog.New(slog.NewTextHandler(io.Discard, nil))
	src := healthSource{Project: "p",
		Branch: store.BranchSource{Defs: []model.Subproject{{Name: "board", Paths: []string{"board"}}, {Name: "lib", Paths: []string{"x"}}},
			Root: "p", Members: []model.WorkspaceMember{{Project: "lib", Path: "lib"}}},
		Read: store.HealthRead{Project: model.Project{ID: "p", Path: "/r", DefaultBranch: "main"}, Rev: 3, BaseKnown: true, BaseTop: []string{}}}
	start := time.Now()
	h := s.subprojectHealth(ctx(), readScreen, time.Now().Add(50*time.Millisecond), src, false)
	if time.Since(start) > 5*time.Second {
		t.Fatalf("예산을 안 지켰다")
	}
	kinds := []string{}
	for _, d := range h.Items {
		kinds = append(kinds, d.Kind+":"+d.Why)
	}
	if !slices.Equal(kinds, []string{"shadowed:", "tree_unknown:timeout"}) || h.Tip == "" || h.Warn != 1 || h.Unknown != 1 {
		t.Fatalf("%v %+v", kinds, h)
	}
}

type tipGit struct {
	GitReader
	tip string
}

func (g *tipGit) BranchTip(context.Context, string) (string, error) { return g.tip, nil }

// 선점 HEAD: 세션 워크트리 경로(같은 경로는 하나) 순으로 16 개까지 **대조 전에** 고르고 넘은 수는 Capped, 고른 것 가운데 목록에
// 없는 세션 워크트리(하위 디렉토리 포함) · HEAD 없는 항목 · 워크트리가 빈 선점은 Unread 다. 같은 목록 항목은 한 번 읽는다.
func TestObserveHeadsCapsAndCountsUnseen(t *testing.T) {
	// 경로는 실제 디렉토리다(대조는 실경로 풀이 - 못 푸는 경로는 미확인). /nowhere 만 없다.
	root := worktreeRoot(t, "bare")
	var list []gitreader.Worktree
	var heads []store.HealthHead
	for i := range judge.DriftHeadsMax + 1 {
		p := filepath.Join(root, fmt.Sprintf("w/%02d", i))
		if err := mkdirAll(p + "/sub"); err != nil {
			t.Fatal(err)
		}
		list = append(list, gitreader.Worktree{Path: p, HEAD: strings.Repeat(fmt.Sprint(i%10), 40), Branch: fmt.Sprintf("refs/heads/b%02d", i)})
		heads = append(heads, store.HealthHead{Worktree: p + "/sub"}, store.HealthHead{Worktree: p})
	}
	list = append(list, gitreader.Worktree{Path: root + "/bare", Bare: true})
	heads = append(heads, store.HealthHead{Worktree: root + "/nowhere"}, store.HealthHead{Worktree: root + "/bare"}, store.HealthHead{Worktree: ""})
	var asked []string
	g := &listGit{list: list, treeGit: &treeGit{facts: func(_ context.Context, _ int64, c string, p []string) (model.TreeFacts, error) {
		asked = append(asked, c)
		f := mountFacts(c)
		f.Present["board"] = false
		return f, nil
	}}}
	s := memoSvc(g)
	h := s.observeHeads(ctx(), s.gitIn("/r", readSession), readSession, model.Project{Path: "/r"}, heads, []string{"board"})
	// 경로 순 앞 16 개: /bare · /nowhere · /w/00 · /w/00/sub … /w/06 · /w/06/sub. 나머지 20 개는 Capped 다. 워크트리 하위 디렉토리를 쥔
	// 세션(…/sub)은 못 찾음이다 - 품는 항목으로 대응하지 않는다(정확 일치). Unread = 빈 워크트리 1 + /nowhere + /bare(HEAD 없음) + sub 7.
	if len(h.Seen) != 7 || h.Capped != 2*(judge.DriftHeadsMax+1)+2-judge.DriftHeadsMax || h.Unread != 1+1+1+7 || h.Err != "" ||
		h.Seen[0].Branch != "b00" || h.Seen[6].Branch != "b06" {
		t.Fatalf("%+v", h)
	}
	g.err = errors.New("목록 실패")
	s = memoSvc(g)
	if h := s.observeHeads(ctx(), s.gitIn("/r", readSession), readSession, model.Project{Path: "/r"}, heads, []string{"board"}); h.Err != model.TreeErrGit || len(h.Seen) != 0 {
		t.Fatalf("목록 실패: %+v", h)
	}
}

type listGit struct {
	*treeGit
	list []gitreader.Worktree
	err  error
}

func (g *listGit) BoundedWorktrees(context.Context) ([]gitreader.Worktree, error) {
	return g.list, g.err
}

// 원장 재료를 못 읽은 단계마다 판정 입력: 프로젝트 · 선점이면 끝 축 미확인(가려짐은 남는다), 옮김 기준 · ack 기준이면 기준만 미확인.
func TestDriftInputOfHealthStages(t *testing.T) {
	src := healthSource{Project: "p", Branch: store.BranchSource{Defs: []model.Subproject{{Name: "a", Paths: []string{"a"}}}},
		Read: store.HealthRead{Project: model.Project{Path: "/r", DefaultBranch: "main"}, Rev: 4, BaseKnown: true, BaseRev: 2, BaseTop: []string{"a"}}}
	for _, c := range []struct {
		stage    string
		tip, why string
		known    bool
	}{
		{"", "", "", true},
		{store.HealthStageProject, judge.DriftWhyHealthRead, judge.DriftWhyBaseUnread, false},
		{store.HealthStageHeads, judge.DriftWhyHealthRead, judge.DriftWhyBaseUnread, false},
		{store.HealthStageMoves, "", judge.DriftWhyBaseUnread, false},
		{store.HealthStageBase, "", judge.DriftWhyBaseUnread, false},
	} {
		s := src
		s.Read.Stage = c.stage
		in := driftInputOf(s)
		if in.Tip.Err != c.tip || in.Base.Why != c.why || in.Base.Known != c.known || in.Rev != 4 {
			t.Errorf("%q: %+v", c.stage, in)
		}
	}
	s := src
	s.Read.Project.Path = ""
	if in := driftInputOf(s); in.Tip.Err != judge.DriftWhyNoRepo {
		t.Errorf("경로 없음: %+v", in.Tip)
	}
}

// 응답 자르기는 건수 상한과 직렬화 바이트 상한 둘 다다. 표시 이름은 제어 문자를 \xNN 으로 보이고 64 자에서 자른다.
func TestClipDriftAndDisplayName(t *testing.T) {
	big := []judge.Drift{}
	for i := range 3 {
		big = append(big, judge.Drift{Kind: judge.DriftNewTop, Paths: []string{strings.Repeat(fmt.Sprint(i), 200<<10)}})
	}
	if got, more := clipDrift(big, healthItemsMax, healthMaxBytes); len(got) != 1 || more != 2 { // 둘째에서 넘는다
		t.Fatalf("바이트 상한: %d %d", len(got), more)
	}
	if n := DriftName("a\nb\x1b" + strings.Repeat("가", 70)); n != `a\x0ab\x1b`+strings.Repeat("가", 60)+"…" {
		t.Fatalf("표시 이름 %q", n)
	}
}

// 건강 한 번의 수(경고 · 미확인)는 응답 자르기 전 판정 전체로 센다 - subprojectHealth 를 그대로 지나 잰다(잘린 미확인 하나가 0 으로
// 읽히면 안 된다).
func TestSubprojectHealthCountsBeforeClipThroughTheReader(t *testing.T) {
	names := []string{"board"}
	for i := range 60 {
		names = append(names, fmt.Sprintf("t%02d", i))
	}
	g := &treeGit{facts: func(_ context.Context, _ int64, c string, _ []string) (model.TreeFacts, error) {
		f := mountFacts(c, names...)
		f.Top = append(f.Top, model.TreeName{Name: "�", Lossy: true})
		return f, nil
	}}
	s := memoSvc(&tipGit{GitReader: g, tip: strings.Repeat("1", 40)})
	s.log = slog.New(slog.NewTextHandler(io.Discard, nil))
	src := healthSource{Project: "p", Branch: store.BranchSource{Defs: []model.Subproject{{Name: "board", Paths: []string{"board"}}}},
		Read: store.HealthRead{Project: model.Project{ID: "p", Path: "/r", DefaultBranch: "main"}, Rev: 3, BaseKnown: true, BaseRev: 2,
			BaseTop: []string{"board"}}}
	h := s.subprojectHealth(ctx(), readSession, time.Now().Add(time.Second), src, false)
	if h.Warn != 60 || h.Unknown != 1 || len(h.Items) != healthItemsMax || h.More != 11 ||
		h.Line() != "서브 프로젝트 낡음 60건: 새 최상위 t00 · 새 최상위 t01 · 새 최상위 t02 외 57건 (미확인 1)" {
		t.Fatalf("경고 %d · 미확인 %d · 실림 %d · 자름 %d · %q", h.Warn, h.Unknown, len(h.Items), h.More, h.Line())
	}
}

// splitListGit 은 옛 목록(Worktrees)과 새 길 목록(BoundedWorktrees)이 다른 답을 내는 대역이다.
type splitListGit struct {
	GitReader
	old []gitreader.Worktree
	err error
}

func (g splitListGit) Worktrees(context.Context) ([]gitreader.Worktree, error) { return g.old, nil }
func (g splitListGit) BoundedWorktrees(context.Context) ([]gitreader.Worktree, error) {
	return nil, g.err
}

// 새 길의 워크트리 목록은 옛 목록과 보관 칸을 나눈다: 화면이 먼저 보관한 옛(경계 검사 · 상한 없는) 목록을 새 길이 받지 않고, 새 길의
// 거절도 옛 목록 칸에 안 샌다.
func TestDriftWorktreeListKeepsItsOwnCell(t *testing.T) {
	g := splitListGit{old: []gitreader.Worktree{{Path: "/r", HEAD: c1}}, err: &model.TreeError{Code: model.TreeErrOutside}}
	s := memoSvc(g)
	s.dc.maxAge, s.dc.refreshAfter = time.Hour, time.Hour
	if ls := s.dc.worktreeList(ctx(), g, "/r", readScreen, s.now); ls.err != nil || len(ls.wts) != 1 {
		t.Fatalf("옛 목록: %+v", ls)
	}
	if ls := s.dc.driftWorktreeList(ctx(), g, "/r", readScreen, s.now); model.TreeErrCode(ls.err) != model.TreeErrOutside || ls.wts != nil {
		t.Fatalf("새 길이 옛 목록 칸의 답을 받았다: %+v", ls)
	}
	if ls := s.dc.worktreeList(ctx(), g, "/r", readScreen, s.now); ls.err != nil || len(ls.wts) != 1 {
		t.Fatalf("새 길의 거절이 옛 목록 칸에 샜다: %+v", ls)
	}
}

// worktreeRoot 는 실경로인 새 임시 디렉토리에 rels 를 만들고 그 경로를 낸다(선점 대조는 실경로 풀이라 없는 경로는 미확인이다).
func worktreeRoot(t *testing.T, rels ...string) string {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rels {
		if err := mkdirAll(filepath.Join(root, r)); err != nil {
			t.Fatal(err)
		}
	}
	return root
}
