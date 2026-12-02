package service

import (
	"context"
	"encoding/json"
	"errors"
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

// land 차례 · finish 의 서브 프로젝트 낡음 꼬리를 잰다: 진짜 저장소로 브랜치 몫(land 는 옮김 diff 로 칠 명령을 채우고 finish 는 diff 를
// 안 띄운다) · 랜딩 뒤(land 는 빈 꼬리, finish 는 기본 브랜치 몫의 수만), 본체 응답 기한(판정 자리를 다 채운 가짜 점유로 「자리 기다림
// 시작」 신호에 맞춰 본체가 이미 커밋됐는지 보고, 꼬리만 미확인으로 성공), ctx 를 안 듣는 리더, 재진입 교착 없음, 조상 판정 실패를
// 「랜딩 전」으로 접지 않음, 정의 0 의 비용 0.

// tailGit 은 진짜 리더를 감싸 셈 · 막기 · 조상 판정 바꾸기를 한다.
type tailGit struct {
	GitReader
	tipGate  chan struct{}         // 있으면 BranchTip 이 이것이 닫힐 때까지 ctx 를 안 듣고 선다(자식이 늦게 죽는 꼴)
	ancestry *judge.AncestryResult // 있으면 조상 판정을 이 값으로 낸다
	cg       *countGit
	// unbounded 는 옛 무상한 읽기(Worktrees · Ancestry · MergeBase)를 부른 수, bounded 는 새 길의 Bounded* 를 부른 수다.
	unbounded, bounded atomic.Int64
}

func (g *tailGit) Worktrees(ctx context.Context) ([]gitreader.Worktree, error) {
	g.unbounded.Add(1)
	return g.GitReader.Worktrees(ctx)
}

func (g *tailGit) Ancestry(ctx context.Context, sha, tip string) (judge.AncestryResult, error) {
	g.unbounded.Add(1)
	return g.GitReader.Ancestry(ctx, sha, tip)
}

func (g *tailGit) MergeBase(ctx context.Context, a, b string) (string, error) {
	g.unbounded.Add(1)
	return g.GitReader.MergeBase(ctx, a, b)
}

func (g *tailGit) BoundedWorktrees(ctx context.Context) ([]gitreader.Worktree, error) {
	g.bounded.Add(1)
	return g.GitReader.BoundedWorktrees(ctx)
}

func (g *tailGit) BoundedMergeBase(ctx context.Context, a, b string) (string, error) {
	g.bounded.Add(1)
	return g.GitReader.BoundedMergeBase(ctx, a, b)
}

func (g *tailGit) BranchTip(ctx context.Context, b string) (string, error) {
	if g.tipGate != nil {
		<-g.tipGate
	}
	return g.GitReader.BranchTip(ctx, b)
}

func (g *tailGit) BoundedAncestry(ctx context.Context, sha, tip string) (judge.AncestryResult, error) {
	g.bounded.Add(1)
	if g.ancestry != nil {
		return *g.ancestry, nil
	}
	return g.GitReader.BoundedAncestry(ctx, sha, tip)
}

type tailFixture struct {
	subFixture
	cg   *countGit
	tg   *tailGit // 준비가 끝난 뒤 시험이 손본다(준비 쓰기도 이 리더를 지난다)
	wt   string
	sess string
}

// newTailFixture 는 정의 board=[board] 와 ack 기준(개정 2)이 있는 저장소에 브랜치 mu-x 워크트리와 그 세션을 둔다.
func newTailFixture(t *testing.T) tailFixture {
	t.Helper()
	cg := &countGit{}
	tg := &tailGit{cg: cg}
	f := newSubprojectFixture(t, WithGitFactory(func(repo string) GitReader {
		cg.GitReader = gitreader.New(repo)
		tg.GitReader = cg
		return tg
	}))
	writeFile(t, f.repo, "board/a.go", "package a\n")
	runGit(t, f.repo, "add", "-A")
	runGit(t, f.repo, "commit", "-q", "-m", "board")
	f.revise(t, aliceScreen(), subSet("board", "board"))
	f.revise(t, aliceScreen(), subAck())
	wt := filepath.Join(filepath.Dir(f.repo), "wt-mu-x")
	runGit(t, f.repo, "worktree", "add", "-q", "-b", "mu-x", wt)
	sess, _, err := f.st.OpenSession(ctx(), "p", "m", wt, "cc-x", "x", time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	return tailFixture{subFixture: f, cg: cg, tg: tg, wt: wt, sess: sess.ID}
}

// moveBoard 는 브랜치에서 board/ 를 web/board/ 로 옮긴다.
func (f tailFixture) moveBoard(t *testing.T) {
	t.Helper()
	if err := mkdirAll(filepath.Join(f.wt, "web")); err != nil {
		t.Fatal(err)
	}
	runGit(t, f.wt, "mv", "board", "web/board")
	runGit(t, f.wt, "commit", "-q", "-m", "move")
}

func (f tailFixture) land(t *testing.T) LandResult {
	t.Helper()
	r, err := f.s.Land(ctx(), LandInput{Project: "p", SessionID: f.sess})
	if err != nil || r.State != "turn" {
		t.Fatalf("land: %v %+v", err, r)
	}
	return r
}

func (f tailFixture) finish(t *testing.T, item string) FinishResult {
	t.Helper()
	r, err := f.s.Finish(ctx(), FinishInput{Project: "p", SessionID: f.sess, ItemID: item, Outcome: model.ItemDone, Title: "끝",
		Body: "왜 그렇게 했나 · 무엇을 기각했나 · 일부러 안 한 것 · 확인했으나 못 한 것"})
	if err != nil {
		t.Fatalf("finish: %v", err)
	}
	return r
}

func tailWhy(d *BranchDrift) []string {
	if d == nil {
		return nil
	}
	out := []string{}
	for _, it := range d.Items {
		out = append(out, it.Kind+":"+it.Why)
	}
	return out
}

// 성공 기준 시나리오(브랜치 몫): 브랜치가 범위 폴더를 옮기면 land 차례 꼬리가 그대로 칠 명령을 낸다(새 최상위는 그 명령이 함께 푼다).
// 랜딩 전 finish 는 diff 를 새로 띄우지 않아 명령이 틀이다. 랜딩 뒤 land 는 빈 꼬리, finish 는 기본 브랜치 몫의 경고 수만 낸다.
func TestDriftTailBranchShareThenLanded(t *testing.T) {
	f := newTailFixture(t)
	f.moveBoard(t)
	claimed(t, f.s, "p", f.sess, "x")
	head := strings.TrimSpace(runGit(t, f.wt, "rev-parse", "HEAD"))
	tip := strings.TrimSpace(runGit(t, f.repo, "rev-parse", "main"))

	r0 := f.cg.renames.Load()
	lr := f.land(t)
	d := lr.SubprojectDrift
	want := []string{"서브 프로젝트 낡음(이 브랜치 몫) 1건:",
		"  ⚠ board 범위 비움. 칠 명령: fd project sub set board web/board --project p --rev 2 --reason 'board 를 web/board 로 옮김' (새 최상위 web 도 함께 풀린다)"}
	if got := d.Lines(); !slices.Equal(got, want) || d.Share != judge.DriftShareBranch || d.Branch != "mu-x" || d.Head != head ||
		d.Tip != tip || d.At.IsZero() || d.Rev != 2 || d.Landed || f.cg.renames.Load() != r0+1 {
		t.Fatalf("land 차례:\n%q\n%+v · 옮김 %d→%d", got, d, r0, f.cg.renames.Load())
	}
	// CLI · MCP 렌더가 쓰는 칸 이름 그대로 실린다.
	if b, _ := json.Marshal(lr); !strings.Contains(string(b), `"subproject_drift":{"share":"branch"`) {
		t.Fatalf("칸: %s", b)
	}

	r1 := f.cg.renames.Load()
	fr := f.finish(t, "x")
	d = fr.SubprojectDrift
	lines := d.Lines()
	if d == nil || d.Share != judge.DriftShareBranch || d.Warn != 2 || f.cg.renames.Load() != r1 || len(lines) != 3 ||
		!strings.Contains(lines[1]+lines[2], "board 범위 비움. 칠 명령(채워라): fd project sub set board '<새 경로…>'") ||
		!strings.Contains(lines[1]+lines[2], "새 최상위 web. 프로젝트 몫이면 랜딩 뒤: fd project sub ack --project p") {
		t.Fatalf("랜딩 전 finish(옮김 %d→%d):\n%q\n%+v", r1, f.cg.renames.Load(), lines, d)
	}

	runGit(t, f.repo, "merge", "-q", "--ff-only", "mu-x")
	if lr = f.land(t); lr.SubprojectDrift == nil || !lr.SubprojectDrift.Landed || lr.SubprojectDrift.Lines() != nil ||
		len(lr.SubprojectDrift.Items) != 0 {
		t.Fatalf("랜딩 뒤 land: %+v", lr.SubprojectDrift)
	}
	addItem(t, f.s, "p", "y", nil, nil)
	claimed(t, f.s, "p", f.sess, "y")
	fr = f.finish(t, "y")
	d = fr.SubprojectDrift
	if got := d.Lines(); !slices.Equal(got, []string{"서브 프로젝트 낡음 2건(기본 브랜치, 이 브랜치 탓인지는 안 쟀다): fd project sub ls"}) ||
		d.Share != judge.DriftShareBase || !d.Landed || len(d.Items) != 0 || f.cg.renames.Load() != r1 {
		t.Fatalf("랜딩 뒤 finish: %q %+v", got, d)
	}
}

// 본체 응답 기한: 판정 자리를 다 채워 꼬리가 자리를 기다리게 한다. 「자리 기다림 시작」 신호가 온 때 본체는 이미 커밋돼 있고(레인을
// 쥐었다 · 항목이 닫혔다), 응답은 기한 안에 성공으로 오며 꼬리만 미확인(시간 초과)이다. 차례 재진입도 같다.
func TestDriftTailKeepsTheReplyDeadline(t *testing.T) {
	f := newTailFixture(t)
	f.moveBoard(t)
	claimed(t, f.s, "p", f.sess, "x")
	f.s.replyBudget = 400 * time.Millisecond
	waits := make(chan readMode, 64)
	f.s.dc.slotWait = func(m readMode) { waits <- m }
	for range cap(f.s.dc.judgeSem) {
		f.s.dc.judgeSem <- struct{}{}
	}
	defer func() {
		for range cap(f.s.dc.judgeSem) {
			<-f.s.dc.judgeSem
		}
		f.s.dc.bg.Wait()
	}()
	waitStart := func(what string) {
		t.Helper()
		select {
		case m := <-waits:
			if m != readNow {
				t.Fatalf("%s: 판정 자리가 아닌 자리(%v)를 기다렸다", what, m)
			}
		case <-time.After(30 * time.Second): // 막힘 감시일 뿐 순서 맞추기가 아니다
			t.Fatalf("%s: 꼬리가 자리를 기다리지 않았다", what)
		}
	}
	timedOut := []string{"서브 프로젝트 낡음(이 브랜치 몫): 미확인(시간 초과)"}

	for _, round := range []string{"차례", "차례 재진입"} {
		start := time.Now()
		got := make(chan LandResult, 1)
		go func() {
			r, err := f.s.Land(ctx(), LandInput{Project: "p", SessionID: f.sess})
			if err != nil {
				t.Errorf("%s: %v", round, err)
			}
			got <- r
		}()
		waitStart(round)
		if h, err := f.st.HeldBy(ctx(), "p", LaneResource); err != nil || h.SessionID != f.sess {
			t.Fatalf("%s: 꼬리가 기다리는 동안 레인이 내 것이 아니다: %v %+v", round, err, h)
		}
		r := <-got
		if el := time.Since(start); el > f.s.replyBudget+2*time.Second {
			t.Fatalf("%s: 응답 기한을 넘겼다(%v)", round, el)
		}
		if r.State != "turn" || !slices.Equal(r.SubprojectDrift.Lines(), timedOut) {
			t.Fatalf("%s: %s %q", round, r.State, r.SubprojectDrift.Lines())
		}
	}

	start := time.Now()
	got := make(chan FinishResult, 1)
	go func() {
		r, err := f.s.Finish(ctx(), FinishInput{Project: "p", SessionID: f.sess, ItemID: "x", Outcome: model.ItemDone, Title: "끝",
			Body: "왜 그렇게 했나 · 무엇을 기각했나 · 일부러 안 한 것 · 확인했으나 못 한 것"})
		if err != nil {
			t.Errorf("finish: %v", err)
		}
		got <- r
	}()
	waitStart("finish")
	if f.item(t, "x").State != model.ItemDone {
		t.Fatalf("꼬리가 기다리는 동안 항목이 안 닫혔다")
	}
	if _, err := f.st.HeldBy(ctx(), "p", LaneResource); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("꼬리가 기다리는 동안 레인이 안 풀렸다: %v", err)
	}
	r := <-got
	if el := time.Since(start); el > f.s.replyBudget+2*time.Second {
		t.Fatalf("finish: 응답 기한을 넘겼다(%v)", el)
	}
	if r.Item.State != model.ItemDone || !slices.Equal(r.SubprojectDrift.Lines(), timedOut) {
		t.Fatalf("finish: %+v %q", r.Item, r.SubprojectDrift.Lines())
	}
}

// 정의를 읽은 뒤 기한을 넘기면 꼬리만 미확인이다 - 리더가 ctx 를 늦게 들어도(자식이 늦게 죽는 꼴) 응답은 기한에 나간다.
func TestDriftTailCutsAtTheDeadline(t *testing.T) {
	gate := make(chan struct{})
	f := newTailFixture(t)
	f.tg.tipGate = gate
	defer func() { close(gate); f.s.dc.bg.Wait() }()
	// 본체가 기한의 대부분을 썼다 - 꼬리는 남은 몫(0.2초)만 쓴다(고정 예산을 덧붙이면 3초를 기다린다).
	f.s.replyBudget = 3 * time.Second
	start := time.Now()
	d := f.s.driftTail(ctx(), start.Add(-f.s.replyBudget+200*time.Millisecond), landSite, "p", f.sess)
	if el := time.Since(start); el > 1500*time.Millisecond || !slices.Equal(tailWhy(d), []string{"tree_unknown:timeout"}) {
		t.Fatalf("ctx 를 안 듣는 리더 · 남은 몫: %v %q", el, tailWhy(d))
	}
	// 기한이 이미 지났으면 정의가 있는지조차 못 읽었다 - 「모른다」를 말할 근거가 없어 칸이 없다(침묵). git 도 안 묻는다.
	before := f.cg.total()
	if d := f.s.driftTail(ctx(), time.Now().Add(-time.Hour), landSite, "p", f.sess); d != nil || f.cg.total() != before {
		t.Fatalf("지난 기한: %+v · git %d→%d", d, before, f.cg.total())
	}
}

// 감싼 리더가 같은 자리를 두 번 잡지 않는다: 판정 자리를 하나만 남기고 채워도 꼬리가 기다림 없이 끝까지 선다(목록 읽기 · 끝 · 나무 ·
// 조상 · 갈림점 · 옮김이 차례로 한 자리씩).
func TestDriftTailNeedsOneSlotAtATime(t *testing.T) {
	f := newTailFixture(t)
	f.moveBoard(t)
	var waited int
	f.s.dc.slotWait = func(readMode) { waited++ }
	for range cap(f.s.dc.judgeSem) - 1 {
		f.s.dc.judgeSem <- struct{}{}
	}
	defer func() {
		for range cap(f.s.dc.judgeSem) - 1 {
			<-f.s.dc.judgeSem
		}
	}()
	d := f.land(t).SubprojectDrift
	if waited != 0 || d == nil || d.Warn != 1 || d.Unknown != 0 || d.Items[0].Fix == nil || d.Items[0].Fix.Template {
		t.Fatalf("자리 하나로 못 섰다: 기다림 %d · %+v", waited, d)
	}
}

// 꼬리(새 길)는 옛 무상한 읽기(Worktrees · Ancestry · MergeBase - 출력을 다 읽고 경계 검사가 없다)를 안 타고 Bounded* 만 쓴다. 랜딩 전
// 브랜치 몫(목록 · 조상 판정 · 갈래 지점)과 랜딩 뒤 기본 브랜치 몫(목록) 둘 다.
func TestDriftTailUsesOnlyBoundedReads(t *testing.T) {
	f := newTailFixture(t)
	f.moveBoard(t)
	u0, b0 := f.tg.unbounded.Load(), f.tg.bounded.Load()
	d := f.s.driftTail(ctx(), time.Now(), landSite, "p", f.sess)
	if d == nil || d.Warn != 1 || f.tg.unbounded.Load() != u0 || f.tg.bounded.Load()-b0 != 3 {
		t.Fatalf("랜딩 전: %+v · 옛 읽기 %d · 새 읽기 %d(목록 · 조상 · 갈래 지점 = 3)", d, f.tg.unbounded.Load()-u0, f.tg.bounded.Load()-b0)
	}
	runGit(t, f.repo, "merge", "-q", "--ff-only", "mu-x")
	u0, b0 = f.tg.unbounded.Load(), f.tg.bounded.Load()
	d = f.s.driftTail(ctx(), time.Now(), finishSite, "p", f.sess)
	if d == nil || !d.Landed || f.tg.unbounded.Load() != u0 || f.tg.bounded.Load()-b0 < 2 {
		t.Fatalf("랜딩 뒤: %+v · 옛 읽기 %d · 새 읽기 %d", d, f.tg.unbounded.Load()-u0, f.tg.bounded.Load()-b0)
	}
}

// 조상 판정이 「어느 브랜치도 안 품는다」(Orphan)면 랜딩 전으로 접지 않는다 - 갈림점 미확인 한 건이고 범위 경고 · 옮김 diff 가 없다.
func TestDriftTailDoesNotFoldUnknownAncestry(t *testing.T) {
	bad := judge.AncestryOrphan
	f := newTailFixture(t)
	f.tg.ancestry = &bad
	f.moveBoard(t)
	r0 := f.cg.renames.Load()
	d := f.land(t).SubprojectDrift
	if !slices.Equal(tailWhy(d), []string{"tree_unknown:fork_unread"}) || d.Warn != 0 || d.Landed || f.cg.renames.Load() != r0 ||
		!slices.Equal(d.Lines(), []string{"서브 프로젝트 낡음(이 브랜치 몫): 미확인(갈림점을 못 읽었다)"}) {
		t.Fatalf("%q %+v", tailWhy(d), d)
	}
}

// 세션 워크트리를 서버 저장소 목록에서 못 찾으면 HEAD 미확인이다 - 저장소 HEAD(Ref)로 대신하지 않는다.
func TestDriftTailUnknownWorktreeIsHeadUnread(t *testing.T) {
	f := newTailFixture(t)
	other, _, err := f.st.OpenSession(ctx(), "p", "m", "/elsewhere/wt", "cc-y", "y", time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	// 다른 프로젝트의 세션이면(그 HEAD 는 이 저장소의 것이 아니다) 재지 않는다 - 칸이 없다.
	if err := f.st.UpsertProject(ctx(), model.Project{ID: "q", Path: f.repo, DefaultBranch: "main"}); err != nil {
		t.Fatal(err)
	}
	stranger, _, err := f.st.OpenSession(ctx(), "q", "m", f.wt, "cc-q", "q", time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if d := f.s.driftTail(ctx(), time.Now(), landSite, "p", stranger.ID); d != nil {
		t.Fatalf("다른 프로젝트 세션: %+v", d)
	}
	refs := f.cg.ref.Load()
	r, err := f.s.Land(ctx(), LandInput{Project: "p", SessionID: other.ID})
	if err != nil || !slices.Equal(tailWhy(r.SubprojectDrift), []string{"tree_unknown:head_unread"}) || f.cg.ref.Load() != refs {
		t.Fatalf("%v %q · Ref %d→%d", err, tailWhy(r.SubprojectDrift), refs, f.cg.ref.Load())
	}
}

// 정의가 없으면 꼬리 칸이 없고 git · 자리 기다림이 0 이다(정의 질의 하나 말고 건강 질의도 없다 - store 시험).
func TestDriftTailCostsNothingWithoutDefinitions(t *testing.T) {
	f, cg := newHealthFixture(t)
	_, wt := f.repo, filepath.Join(filepath.Dir(f.repo), "wt-z")
	runGit(t, f.repo, "worktree", "add", "-q", "-b", "z", wt)
	sess, _, err := f.st.OpenSession(ctx(), "p", "m", wt, "cc-z", "z", time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	claimed(t, f.s, "p", sess.ID, "x")
	var waited int
	f.s.dc.slotWait = func(readMode) { waited++ }
	for range cap(f.s.dc.judgeSem) {
		f.s.dc.judgeSem <- struct{}{}
	}
	defer func() {
		for range cap(f.s.dc.judgeSem) {
			<-f.s.dc.judgeSem
		}
	}()
	before := cg.total()
	lr, err := f.s.Land(ctx(), LandInput{Project: "p", SessionID: sess.ID})
	if err != nil || lr.State != "turn" || lr.SubprojectDrift != nil {
		t.Fatalf("land: %v %+v", err, lr)
	}
	fr, err := f.s.Finish(ctx(), FinishInput{Project: "p", SessionID: sess.ID, ItemID: "x", Outcome: model.ItemDone, Title: "끝",
		Body: "왜 그렇게 했나 · 무엇을 기각했나 · 일부러 안 한 것 · 확인했으나 못 한 것"})
	if err != nil || fr.SubprojectDrift != nil || cg.total() != before || waited != 0 {
		t.Fatalf("finish: %v %+v · git %d→%d · 기다림 %d", err, fr.SubprojectDrift, before, cg.total(), waited)
	}
	for _, v := range []any{lr, fr} {
		if b, _ := json.Marshal(v); strings.Contains(string(b), "subproject_drift") {
			t.Fatalf("칸이 실렸다: %s", b)
		}
	}
}

// 꼬리 글: 앞 3건만 명령과 함께, 나머지는 수만(ls 로 보내지 않는다 - 브랜치 몫은 ls 에 없다). 미확인만이면 한 줄, 랜딩 뒤 기본 브랜치
// 몫은 경고가 있을 때만, 칸이 없으면(옛 서버) 아무것도 안 낸다.
func TestBranchDriftLines(t *testing.T) {
	var nilDrift *BranchDrift
	if nilDrift.Lines() != nil {
		t.Fatal("칸 없음")
	}
	var items []judge.Drift
	for _, n := range []string{"a", "b", "c", "d"} {
		items = append(items, judge.Drift{Share: judge.DriftShareBranch, Kind: judge.DriftNewTop, Level: judge.DriftWarn, Paths: []string{n},
			Fix: &judge.DriftFix{Op: model.SubprojectAck, Project: "p", Reason: judge.DriftAckReason, AfterLanding: true}})
	}
	items = append(items, judge.Drift{Share: judge.DriftShareBranch, Kind: judge.DriftTopUnknown, Level: judge.DriftUnknown, Why: judge.DriftWhyTopTrunc})
	got := (&BranchDrift{Share: judge.DriftShareBranch, Warn: 5, Unknown: 1, Items: items}).Lines()
	want := []string{"서브 프로젝트 낡음(이 브랜치 몫) 5건(미확인 1):",
		"  ⚠ 새 최상위 a. 프로젝트 몫이면 랜딩 뒤: fd project sub ack --project p --reason '현재 최상위 전체를 기준으로 채택'",
		"  ⚠ 새 최상위 b. 프로젝트 몫이면 랜딩 뒤: fd project sub ack --project p --reason '현재 최상위 전체를 기준으로 채택'",
		"  ⚠ 새 최상위 c. 프로젝트 몫이면 랜딩 뒤: fd project sub ack --project p --reason '현재 최상위 전체를 기준으로 채택'",
		"  외 2건(이 브랜치 몫이라 fd project sub ls 에는 없다)"}
	if !slices.Equal(got, want) {
		t.Fatalf("\n%q\n%q", got, want)
	}
	if got := (&BranchDrift{Share: judge.DriftShareBranch, Unknown: 3}).Lines(); !slices.Equal(got,
		[]string{"서브 프로젝트 낡음(이 브랜치 몫): 미확인(잘린 목록 밖)"}) {
		t.Fatalf("잘린 미확인: %q", got)
	}
	if got := (&BranchDrift{Share: judge.DriftShareBase, Pending: 1, Unknown: 2}).Lines(); got != nil {
		t.Fatalf("랜딩 뒤 아직 없음 · 미확인은 소음이다: %q", got)
	}
	if got := (&BranchDrift{Share: judge.DriftShareBranch, Items: []judge.Drift{}}).Lines(); got != nil {
		t.Fatalf("깨끗: %q", got)
	}
}
