package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/gitreader"
	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/lang"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/store"
)

// 서브 프로젝트 낡음의 미확인 경계를 잰다: 세션 워크트리 ↔ 목록의 정확 대응(저장소 안 하위 경로가 주 체크아웃으로 둔갑하지 않는다),
// 화면 보관본 목록의 나이, 틀 명령의 원장 변화 0 과 구체 명령의 서버 통과, 첫 건의 바이트 상한, 정의 유무를 모르는 꼬리의 침묵,
// 건강 SQL 의 잠금 대기가 예산 안에 갇힘, 영어 카탈로그의 사유 전부.

// 저장소 **안** 워크트리(`<저장소>/.flightdeck/worktrees/topic`)가 목록에서 사라지고 주 체크아웃만 남아도, 그 선점은 주 체크아웃
// HEAD 로 읽히지 않는다(미확인) - 범위 비움 경고를 확정하지 않는다.
func TestSubprojectHealthMissingInnerWorktreeIsUnread(t *testing.T) {
	f, _ := newHealthFixture(t)
	f.revise(t, aliceScreen(), subSet("board", "board")) // board 는 기본 브랜치에 없다
	f.revise(t, aliceScreen(), subAck())
	inner := filepath.Join(f.repo, ".flightdeck", "worktrees", "topic")
	if err := mkdirAll(inner); err != nil {
		t.Fatal(err)
	}
	sess, _, err := f.st.OpenSession(ctx(), "p", "m", inner, "cc-in", "in", time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	claimed(t, f.s, "p", sess.ID, "x")
	p := f.page(t)
	if got := healthLines(p.Health); !slices.Equal(got,
		[]string{"? board 범위: 미확인(기본 브랜치에 없다 · 선점 브랜치를 다 못 읽어 아직 없음인지 모른다)"}) || p.Health.Warn != 0 {
		t.Fatalf("저장소 안 사라진 워크트리가 주 체크아웃으로 읽혔다: %q", got)
	}
}

// 꼬리도 같다: 사라진 저장소 안 워크트리의 세션은 HEAD 미확인이고, 주 체크아웃 HEAD 로 「랜딩 뒤」를 판정하지 않는다.
func TestDriftTailMissingInnerWorktreeIsNotLanded(t *testing.T) {
	f := newTailFixture(t)
	inner := filepath.Join(f.repo, ".flightdeck", "worktrees", "topic")
	if err := mkdirAll(inner); err != nil {
		t.Fatal(err)
	}
	sess, _, err := f.st.OpenSession(ctx(), "p", "m", inner, "cc-in", "in", time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	for _, site := range []driftSite{landSite, finishSite} {
		d := f.s.driftTail(ctx(), time.Now(), site, "p", sess.ID)
		if !slices.Equal(tailWhy(d), []string{"tree_unknown:head_unread"}) || d.Landed || d.Head != "" {
			t.Fatalf("%s: %q %+v", site.name, tailWhy(d), d)
		}
	}
}

// 화면 자리의 워크트리 목록 보관본은 healthListMaxAge(5초) 안일 때만 선점 HEAD 의 증거다: 묵으면 그 사이 브랜치 커밋을 못 본 HEAD
// 라 경고도 아직 없음도 내지 않고 미확인이다. 진단 자리(GET)는 늘 새로 읽어 그대로 본다.
func TestObserveHeadsStaleScreenListIsUnread(t *testing.T) {
	head := strings.Repeat("7", 40)
	g := &listGit{list: []gitreader.Worktree{{Path: "/w/x", HEAD: head, Branch: "refs/heads/mu-x"}},
		treeGit: &treeGit{facts: func(_ context.Context, _ int64, c string, _ []string) (model.TreeFacts, error) {
			f := mountFacts(c)
			f.Present["board"] = true
			return f, nil
		}}}
	s := memoSvc(g)
	now := time.Unix(1_700_000_000, 0)
	s.now = func() time.Time { return now }
	s.dc.maxAge, s.dc.refreshAfter = time.Hour, ScreenRefreshAfter
	heads := []store.HealthHead{{Worktree: "/w/x"}}
	if h := s.observeHeads(ctx(), readScreen, "/r", heads, []string{"board"}); len(h.Seen) != 1 || h.Unread != 0 {
		t.Fatalf("새 목록: %+v", h)
	}
	now = now.Add(healthListMaxAge + time.Second)
	stale := s.observeHeads(ctx(), readScreen, "/r", heads, []string{"board"})
	s.dc.bg.Wait() // 화면이 띄운 뒤의 새로 읽기
	if len(stale.Seen) != 0 || stale.Unread != 1 {
		t.Fatalf("묵은 목록을 증거로 썼다: %+v", stale)
	}
	in := judge.DriftInput{Project: "p", Defs: []model.Subproject{{Name: "board", Paths: []string{"board"}}}, Rev: 2,
		Base: judge.DriftBase{Known: true, Top: []string{}}, Heads: stale,
		Tip: judge.TreeObs{Facts: model.TreeFacts{Source: model.TreeSourceMount, Top: []model.TreeName{}, Present: map[string]bool{"board": false}}}}
	var got []string
	for _, d := range judge.SubprojectDrift(in) {
		got = append(got, d.Kind+":"+d.Level+":"+d.Why)
	}
	if !slices.Equal(got, []string{"tree_unknown:unknown:heads_unread"}) {
		t.Fatalf("묵은 목록의 판정: %q", got)
	}
	if h := s.observeHeads(ctx(), readSession, "/r", heads, []string{"board"}); len(h.Seen) != 1 || h.Unread != 0 {
		t.Fatalf("진단 자리는 새로 읽는다: %+v", h)
	}
}

// 분리된 HEAD 의 워크트리는 브랜치 이름 대신 짧은 sha 로 낸다(빈 브랜치 이름 「브랜치  에 있음」이 아니다).
func TestObserveHeadsDetachedHeadIsShortSHA(t *testing.T) {
	head := strings.Repeat("ab", 20)
	g := &listGit{list: []gitreader.Worktree{{Path: "/w/d", HEAD: head}},
		treeGit: &treeGit{facts: func(_ context.Context, _ int64, c string, _ []string) (model.TreeFacts, error) {
			f := mountFacts(c)
			f.Present["board"] = true
			return f, nil
		}}}
	h := memoSvc(g).observeHeads(ctx(), readSession, "/r", []store.HealthHead{{Worktree: "/w/d"}}, []string{"board"})
	if len(h.Seen) != 1 || h.Seen[0].Branch != shortSHA(head) {
		t.Fatalf("%+v", h)
	}
	d := judge.Drift{Kind: judge.DriftScopePending, Level: judge.DriftInfo, Paths: []string{"board"}, Branch: h.Seen[0].Branch}
	if got := DriftShort(d); got != "board, 브랜치 "+shortSHA(head)+" 에 있음" {
		t.Fatalf("%q", got)
	}
}

// 첫 건도 응답 바이트 상한을 잰다: 혼자 상한을 넘는 건은 싣지 않고 수만 낸다.
func TestClipDriftChecksTheFirstItem(t *testing.T) {
	huge := []judge.Drift{{Kind: judge.DriftNewTop, Paths: []string{strings.Repeat("x", healthMaxBytes)}}, {Kind: judge.DriftNewTop}}
	got, more := clipDrift(huge, healthItemsMax, healthMaxBytes)
	if len(got) != 0 || got == nil || more != 2 {
		t.Fatalf("첫 건: %d %v %d", len(got), got == nil, more)
	}
	if b, _ := json.Marshal(got); string(b) != "[]" {
		t.Fatalf("빈 목록은 []: %s", b)
	}
}

// 틀 명령은 그대로 붙여 넣어도 원장 변화 0 이다: judge 가 내는 모든 틀(범위 경고의 set · rm, 기준 없음의 ack, 파서가 못 받는 이름의
// 가려짐 rm)을 그 값 그대로 서버 쓰기에 넣으면 꼴 거절(400)이다. 구체 명령은 서버 검증(사유 상한 포함)을 지나 실제로 선다.
func TestDriftCommandsAgainstTheServer(t *testing.T) {
	f, _ := newHealthFixture(t)
	var paths []string
	for i := range 12 {
		paths = append(paths, fmt.Sprintf("%s%02d", strings.Repeat("가", 160), i))
	}
	f.revise(t, aliceScreen(), subSet("big", paths...))
	present := map[string]bool{}
	var pairs []model.Rename
	for _, p := range paths {
		present[p] = false
		pairs = append(pairs, model.Rename{From: p + "/f", To: "n/" + p + "/f"})
	}
	top := judge.TreeObs{Facts: model.TreeFacts{Source: model.TreeSourceMount, Top: []model.TreeName{{Name: "n"}}, Present: present}}
	in := judge.DriftInput{Project: "p", Defs: []model.Subproject{{Name: "big", Paths: paths}}, Rev: 1, Tip: top,
		Moves: map[string]judge.RenameObs{"big": {Renames: model.Renames{Pairs: pairs}}}}
	var templates []judge.DriftFix
	var concrete *judge.DriftFix
	for _, d := range judge.SubprojectDrift(in) { // 구체 set(긴 사유) + 기준 없음 ack 틀
		for _, fx := range []*judge.DriftFix{d.Fix, d.Alt} {
			switch {
			case fx == nil:
			case fx.Template:
				templates = append(templates, *fx)
			default:
				concrete = fx
			}
		}
	}
	in.Moves = nil
	for _, d := range judge.SubprojectDrift(in) { // 옮김 재료 없음 → set 틀 · rm 틀
		if d.Fix != nil && d.Fix.Template && d.Fix.Op == model.SubprojectSet {
			templates = append(templates, *d.Fix, *d.Alt)
		}
	}
	shadowIn := judge.DriftInput{Project: "p", Defs: []model.Subproject{{Name: "-x", Paths: []string{"m/a"}}}, Rev: 1, Tip: top,
		Roster: judge.Roster{Root: "p", Members: map[string]string{"m": "m"}}}
	for _, d := range judge.SubprojectDrift(shadowIn) {
		if d.Kind == judge.DriftShadowed && d.Fix != nil && d.Fix.Template {
			templates = append(templates, *d.Fix)
		}
	}
	ops := map[string]int{}
	for _, fx := range templates {
		ops[fx.Op]++
	}
	if concrete == nil || ops[model.SubprojectSet] != 1 || ops[model.SubprojectRm] != 2 || ops[model.SubprojectAck] != 1 {
		t.Fatalf("시험 재료가 모자란다: 구체 %v · 틀 %v", concrete != nil, ops)
	}
	for _, fx := range templates {
		name, ps, reason := fx.Values()
		var rev *int64 // 명령이 싣는 그대로 - ack 에는 --rev 가 없다
		if fx.Op != model.SubprojectAck {
			rev = &fx.Rev
		}
		before := f.ledger(t)
		_, err := f.s.ReviseSubprojects(aliceScreen(), SubprojectInput{Project: fx.Project, Op: fx.Op, Name: name, Paths: ps, Reason: reason,
			ExpectedRev: rev})
		var bad *SubprojectBadRequestError
		if !errors.As(err, &bad) {
			t.Fatalf("틀이 꼴 거절이 아니다: %s → %v", fx.Command(), err)
		}
		if after := f.ledger(t); after != before {
			t.Fatalf("틀이 원장을 바꿨다: %s\n%s → %s", fx.Command(), before, after)
		}
	}
	// 자리표시 하나만 남겨도(사유는 채움) 서버가 거절한다 - 경로 자리.
	before := f.ledger(t)
	if _, err := f.s.ReviseSubprojects(aliceScreen(), SubprojectInput{Project: "p", Op: model.SubprojectSet, Name: "big",
		Paths: []string{"<새 경로…>"}, Reason: "옮김"}); subprojectCode(err) != CodeSubprojectPaths || f.ledger(t) != before {
		t.Fatalf("경로 자리표시: %v", err)
	}
	name, ps, reason := concrete.Values()
	rev := concrete.Rev
	if n := len([]rune(reason)); n > SubprojectReasonMax || n < SubprojectReasonMax/2 {
		t.Fatalf("구체 사유 %d 자 - 상한 가까이까지 실어야 한다(시험 전제)", n)
	}
	r := f.revise(t, aliceScreen(), SubprojectInput{Project: concrete.Project, Op: concrete.Op, Name: name, Paths: ps, Reason: reason,
		ExpectedRev: &rev})
	if r.Rev != 2 {
		t.Fatalf("구체 명령이 안 섰다: %+v", r)
	}
}

// 정의가 없으면 본체가 기한을 다 써도 꼬리는 침묵한다(정의 유무를 모르면 「모른다」를 말하지 않는다) - 칸도 응답 바이트에 없다.
// 정의가 있어도 기한이 정의를 읽기 전에 지났으면 마찬가지다.
func TestDriftTailIsSilentWithoutKnownDefinitions(t *testing.T) {
	f, _ := newHealthFixture(t)
	wt := filepath.Join(filepath.Dir(f.repo), "wt-z")
	runGit(t, f.repo, "worktree", "add", "-q", "-b", "z", wt)
	sess, _, err := f.st.OpenSession(ctx(), "p", "m", wt, "cc-z", "z", time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	claimed(t, f.s, "p", sess.ID, "x")
	// 꼬리 몸통도 같다: 정의를 읽기 전에 실패하면(끝난 ctx) 기한 고르기와 무관하게 칸이 없다.
	done, cancel := context.WithCancel(ctx())
	cancel()
	var defs atomic.Bool
	if d := f.s.branchDrift(done, finishSite, "p", sess.ID, &defs); d != nil || defs.Load() {
		t.Fatalf("정의 전 실패: %+v", d)
	}
	f.s.replyBudget = time.Nanosecond // 본체가 기한을 다 쓴다
	lr, err := f.s.Land(ctx(), LandInput{Project: "p", SessionID: sess.ID})
	if err != nil || lr.SubprojectDrift != nil {
		t.Fatalf("land: %v %+v", err, lr.SubprojectDrift)
	}
	fr, err := f.s.Finish(ctx(), FinishInput{Project: "p", SessionID: sess.ID, ItemID: "x", Outcome: model.ItemDone, Title: "끝",
		Body: "왜 그렇게 했나 · 무엇을 기각했나 · 일부러 안 한 것 · 확인했으나 못 한 것"})
	if err != nil || fr.SubprojectDrift != nil {
		t.Fatalf("finish: %v %+v", err, fr.SubprojectDrift)
	}
	for _, v := range []any{lr, fr} {
		if b, _ := json.Marshal(v); strings.Contains(string(b), "subproject_drift") {
			t.Fatalf("칸이 실렸다: %s", b)
		}
	}
}

// 영어 출력은 미확인 사유 전부(driftWhyTexts 의 모든 코드 · 저장소 경계 코드 · 모르는 코드)를 옮긴다 - 꼬리 줄(Lines)과 건강
// 한 줄(Line, 아직 없음 · 미확인 수 꼬리 포함) 둘 다 한글이 남지 않는다.
func TestDriftWhyTextsAreAllInTheEnglishCatalog(t *testing.T) {
	codes := []string{model.TreeErrOutside, model.TreeErrLazyFetch, "some_new_code"}
	for c := range driftWhyTexts {
		codes = append(codes, c)
	}
	if len(codes) < 3+15 {
		t.Fatalf("사유 표가 줄었다: %d", len(codes))
	}
	for _, c := range codes {
		item := judge.Drift{Share: judge.DriftShareBranch, Kind: judge.DriftTreeUnknown, Level: judge.DriftUnknown, Why: c}
		lines := (&BranchDrift{Share: judge.DriftShareBranch, Unknown: 1, Items: []judge.Drift{item}}).Lines()
		lines = append(lines, (&SubprojectHealth{Unknown: 2, Pending: 1, Items: []judge.Drift{item}}).Line(),
			(&SubprojectHealth{Unknown: 1, Items: []judge.Drift{item}}).Line())
		for _, l := range lines {
			if en := lang.English.Text(l); lang.HasHangul(en) {
				t.Errorf("%s: 영어에 한글이 남았다: %q → %q", c, l, en)
			}
		}
	}
}
