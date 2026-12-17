package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/kweiza/flightdeck/internal/gitreader"
	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/store"
)

// 서브 프로젝트 낡음의 기본 브랜치 몫(건강) - 보드 JSON(subproject_health) · GET subprojects(health) 에 싣는다. 배너 · doctor · ls 가
// 같은 SubprojectHealth.Line 을 낸다. 판정은 judge.SubprojectDrift 하나다.
//
// 순서: 원장 스냅숏 하나(T0 - 정의 · 명부 · 개정 · 프로젝트 경로 · 선점 · 기준, store.HealthRead) → 트랜잭션 밖 git(끝 · 나무 사실 ·
// 끝에 없는 경로가 있을 때만 선점 HEAD, GET 이면 옮김 diff) → 판정 → 자르기.
//
// ★ 쓰지 않는다: 별도 경고 행 · 이벤트를 만들지 않고, 끝을 ref 보관(refState · rememberRef)으로 읽지 않는다 - BranchTip 을 바로
//   읽는다. 그래서 이 길은 원장 쓰기가 0 이다(ref_state 포함).
// ★ 실패는 그 축만이다: git 을 못 읽거나 예산(보드 2초 · GET 4초)을 넘기면 미확인 한 건이고 감싼 응답은 그대로 성공한다. 응답에는
//   사유 코드만 싣는다(git stderr 원문은 안 싣는다). 예산은 원장 스냅숏 **앞**에서 센다(건강 SQL 의 잠금 대기도 그 안 - store 가
//   남은 몫으로 묶는다). GET 예산은 CLI 의 HTTP 기한(5초)보다 작다 - CLI 가 요청 전체 실패가 아니라 미확인 축을 받는다.
// ★ 워크트리 → HEAD 대응은 관측이다: 세션 워크트리는 목록 항목과 실경로가 **정확히** 같고 그 실경로의 등록이 하나뿐일 때만 그 HEAD 를
//   쓰고(접두 일치는 저장소 안 하위 경로를 주 체크아웃으로 둔갑시킨다), 화면 자리의 보관본 목록은 refreshAfter(5초) 안일 때만 증거로
//   쓴다.
// ★ 정의가 없으면 nil 이다 - 추가 질의 · git · 자리 기다림이 0 이다(스냅숏이 건강 재료를 안 읽는다).

// 건강 읽기의 예산 · 상한이다.
const (
	healthScreenBudget = 2 * time.Second // 보드 JSON(화면 자리)
	healthReadBudget   = 4 * time.Second // GET subprojects(ls · doctor · 쓰기 뒤 읽기 - 진단 자리, 판정 자리를 안 잡는다). CLI 기한(5초) 안쪽
	// healthListMaxAge 는 화면 자리가 워크트리 목록 보관본을 선점 HEAD 의 증거로 쓰는 나이 상한이다(화면 보관본의 새로 읽기 문턱과 같다).
	// 더 묵은 목록의 HEAD 는 그 사이 커밋을 못 본 값이라 「다 확인했다」의 증거가 아니다 - 미확인(heads_unread)이다.
	healthListMaxAge = ScreenRefreshAfter
	healthItemsMax   = 50        // 응답에 싣는 건수(넘은 수는 More)
	healthMaxBytes   = 256 << 10 // 응답에 싣는 건들의 JSON 바이트 상한(넘기 전까지 싣고 More)
)

// SubprojectHealth 는 기본 브랜치 몫 낡음이다(응답 꼴).
type SubprojectHealth struct {
	Rev     int64         `json:"rev"`         // 잰 정의 개정(T0)
	BaseRev int64         `json:"base_rev"`    // 기준(마지막 ack) 개정(0 = 기준 없음 · 못 읽음)
	Tip     string        `json:"tip"`         // 잰 기본 브랜치 끝(못 읽었으면 빈 글)
	At      time.Time     `json:"at,omitzero"` // 끝을 git 에서 읽은 때(못 읽었으면 없다)
	Warn    int           `json:"warn"`        // 자르기 전 경고 수
	Pending int           `json:"pending"`     // 자르기 전 「아직 없음」 수
	Unknown int           `json:"unknown"`     // 자르기 전 미확인 수
	Items   []judge.Drift `json:"items"`
	More    int           `json:"more,omitempty"` // 자른 건수
	// Err 는 건강 재료를 원장에서 못 읽은 단계다(store.HealthStage*). 그 단계 뒤 축은 Items 의 미확인으로도 실린다.
	Err string `json:"err,omitempty"`
}

// healthSource 는 건강 한 번의 원장 재료(T0)다.
type healthSource struct {
	Project string
	Branch  store.BranchSource
	Read    store.HealthRead // 정의 개정 머리(Rev)도 여기서 온다
}

// subprojectHealth 는 기본 브랜치 몫을 잰다(GET 이면 moves 로 옮김 제안을 붙인다 - 화면은 diff 를 안 띄운다). mode 의 git 자리에서
// by(스냅숏 앞에서 잰 예산의 끝)까지 읽는다.
func (s *Service) subprojectHealth(ctx context.Context, mode readMode, by time.Time, src healthSource, moves bool) *SubprojectHealth {
	in := driftInputOf(src)
	h := &SubprojectHealth{Rev: src.Read.Rev, BaseRev: in.Base.Rev, Err: src.Read.Stage}
	if in.Tip.Err == "" {
		ctx, cancel := context.WithDeadline(ctx, by)
		defer cancel()
		proj := src.Read.Project
		if g := s.projectGit(ctx, proj, mode); g == nil {
			in.Tip.Err = judge.DriftWhyNoRepo // 마운트도 관측도 없다
		} else {
			live := livePaths(src.Project, in)
			var tipFacts model.TreeFacts
			h.Tip, in.Tip, tipFacts, h.At = s.observeTip(ctx, g, mode, proj, live)
			if in.Tip.Err == "" {
				s.observeGone(ctx, g, mode, src, &in, h.Tip, tipFacts, live, moves)
			}
		}
	}
	h.Items = judge.SubprojectDrift(in)
	h.Warn, h.Pending, h.Unknown = judge.DriftCounts(h.Items)
	h.Items, h.More = clipDrift(h.Items, healthItemsMax, healthMaxBytes)
	return h
}

// driftInputOf 는 원장 재료로 판정 입력의 원장 몫(정의 · 명부 · 개정 · 기준)을 짓는다. 순수 함수다. 프로젝트 · 선점을 못 읽었으면
// 끝 축이 미확인(health_unread), 옮김 기준 · ack 기준을 못 읽었으면 기준이 미확인(base_unread)이다 - 가려짐은 그대로 낸다.
func driftInputOf(src healthSource) judge.DriftInput {
	in := judge.DriftInput{Project: src.Project, Roster: judge.RosterOf(src.Branch.Root, src.Branch.Members), Defs: src.Branch.Defs, Rev: src.Read.Rev}
	hr := src.Read
	switch hr.Stage {
	case store.HealthStageProject, store.HealthStageHeads:
		in.Tip.Err = judge.DriftWhyHealthRead
		in.Base.Why = judge.DriftWhyBaseUnread
		return in
	case store.HealthStageMoves, store.HealthStageBase:
		in.Base.Why = judge.DriftWhyBaseUnread
	default:
		if hr.BaseKnown {
			in.Base = judge.DriftBase{Known: true, Rev: hr.BaseRev, Top: hr.BaseTop}
		}
	}
	switch {
	case strings.TrimSpace(hr.Project.Path) == "":
		in.Tip.Err = judge.DriftWhyNoRepo
	case strings.TrimSpace(hr.Project.DefaultBranch) == "":
		in.Tip.Err = model.TreeErrNoRef
	}
	return in
}

// livePaths 는 판정 입력의 살아 있는 범위 경로다(나무 사실에 물을 경로 - 건강 · land/finish 꼬리가 같은 것을 묻는다).
func livePaths(project string, in judge.DriftInput) []string {
	return judge.SubprojectScopeOf(project, in.Roster, in.Defs).LivePaths()
}

// observeTip 은 기본 브랜치 끝(BranchTip)과 그 나무 사실(살아 있는 범위 경로 paths)을 읽는다. 못 읽으면 obs.Err 가 사유 코드다. at 은
// 끝을 git 에서 읽은 때다(보관본을 쓰지 않으니 이것이 실제 관측 시각이다). land · finish 의 브랜치 몫도 같은 끝을 이 함수로 읽는다.
func (s *Service) observeTip(ctx context.Context, g GitReader, mode readMode, proj model.Project, paths []string) (
	tip string, obs judge.TreeObs, facts model.TreeFacts, at time.Time) {

	tip, err := defaultTip(ctx, g, proj)
	if err != nil {
		s.logTree(ctx, "기본 브랜치 끝", proj, err)
		return "", judge.TreeObs{Err: model.TreeErrCode(err)}, model.TreeFacts{}, time.Time{}
	}
	at = s.now()
	facts, err = s.treeFacts(ctx, g, mode, proj.Path, tip, paths)
	if err != nil {
		s.logTree(ctx, "기본 브랜치 끝의 나무", proj, err)
		return tip, judge.TreeObs{Err: model.TreeErrCode(err)}, model.TreeFacts{}, at
	}
	return tip, judge.TreeObs{Facts: facts}, facts, at
}

// observeGone 은 기본 브랜치 몫의 둘째 단계다: 끝에 없는 범위 경로가 있을 때만 선점 HEAD 들(그리고 moves 면 정의마다 옮김 재료)을
// 읽어 in 에 채운다. 건강(보드 · GET)과 랜딩 뒤 finish 꼬리가 같은 이 함수를 지난다.
func (s *Service) observeGone(ctx context.Context, g GitReader, mode readMode, src healthSource, in *judge.DriftInput, tip string,
	tipFacts model.TreeFacts, live []string, moves bool) {

	gone := absentPaths(tipFacts, live)
	if len(gone) == 0 {
		return
	}
	repo := src.Read.Project.Path
	in.Heads = s.observeHeads(ctx, g, mode, src.Read.Project, src.Read.Heads, gone)
	if moves && src.Read.Stage == "" {
		in.Moves = s.driftMoves(ctx, g, mode, repo, src, tip, tipFacts)
	}
}

// absentPaths 는 paths 가운데 나무에서 없음 확정(키가 있고 false)인 것이다.
func absentPaths(f model.TreeFacts, paths []string) []string {
	var out []string
	for _, p := range paths {
		if v, ok := f.Present[p]; ok && !v {
			out = append(out, p)
		}
	}
	return out
}

// observeHeads 는 살아 있는 선점의 워크트리 HEAD 마다 끝에 없는 경로 gone 의 있음을 읽는다. 워크트리는 서버 저장소의 `worktree list`
// 에서 찾는다(세션이 댄 경로를 git 에 열지 않는다 - pickHeads). 화면 자리에서 목록 보관본이 healthListMaxAge 보다 묵었으면 모든 선점이
// Unread 다. 분리된 HEAD 의 워크트리는 브랜치 이름 대신 짧은 sha 로 낸다.
func (s *Service) observeHeads(ctx context.Context, g GitReader, mode readMode, proj model.Project, heads []store.HealthHead, gone []string) judge.HeadsObs {
	var out judge.HeadsObs
	if len(heads) == 0 {
		return out
	}
	repo := proj.Path
	ls, resolve := s.driftList(ctx, g, proj, mode)
	if ls.err != nil {
		out.Err = model.TreeErrCode(ls.err)
		return out
	}
	if mode == readScreen && s.now().Sub(ls.at) > healthListMaxAge {
		out.Unread = len(heads)
		return out
	}
	var picked []gitreader.Worktree
	picked, out.Unread, out.Capped = pickHeads(ctx, ls.wts, heads, resolve)
	for _, w := range picked {
		o := judge.HeadObs{Branch: w.ShortBranch()}
		if o.Branch == "" {
			o.Branch = shortSHA(w.HEAD)
		}
		if f, err := s.treeFacts(ctx, g, mode, repo, w.HEAD, gone); err != nil {
			o.Obs.Err = model.TreeErrCode(err)
		} else {
			o.Obs.Facts = f
		}
		out.Seen = append(out.Seen, o)
	}
	return out
}

// pickHeads 는 선점들의 워크트리를 목록 항목과 맞대 읽을 HEAD 들(목록 경로 순, 같은 항목은 한 번)과 못 찾은 수 · 상한 밖 수를 낸다.
// resolve 는 실경로 풀이다(운영은 realPath - 시험이 부른 수를 센다).
//
//   - 문맥은 모으기 **전**과 모으는 루프마다 잰다: 끝났으면 모으지도 정렬하지도 않고 모든 선점이 unread 다(상한 밖 0).
//   - 상한은 대조 **전에** 건다: 세션 워크트리 경로(원문 그대로, 같은 글은 하나)를 경로 순으로 judge.DriftHeadsMax 개까지 고르고 넘는
//     것은 capped 다. 대조는 실경로 풀이(파일 시스템 조회)라, 상한 뒤에 걸면 선점 수만큼 조회가 응답 기한 밖까지 이어진다.
//   - 경로는 풀기 전에 정리(Clean)하지 않는다 - `링크/..` 는 링크 대상의 부모인데 정리는 링크 자리의 부모로 바꿔 다른 워크트리를 고른다.
//   - 목록은 한 번만 푼다(realWorktrees). 대조는 실경로가 **정확히** 같고 그 실경로의 등록이 **하나뿐**일 때만 선다(realWorktrees.lookup).
//   - 워크트리가 빈 선점 · 못 푼 · 못 찾은 · HEAD 없는 · 문맥이 끝나 못 푼 것은 unread 다(저장소 HEAD 로 대신하지 않는다).
func pickHeads(ctx context.Context, list []gitreader.Worktree, heads []store.HealthHead, resolve func(string) (string, bool)) (
	picked []gitreader.Worktree, unread, capped int) {

	var wts []string
	seen := map[string]bool{}
	for _, hd := range heads {
		if ctx.Err() != nil {
			return nil, len(heads), 0
		}
		if strings.TrimSpace(hd.Worktree) == "" {
			unread++
			continue
		}
		if p := hd.Worktree; !seen[p] {
			seen[p] = true
			wts = append(wts, p)
		}
	}
	if ctx.Err() != nil {
		return nil, len(heads), 0
	}
	slices.Sort(wts)
	if len(wts) > judge.DriftHeadsMax {
		capped = len(wts) - judge.DriftHeadsMax
		wts = wts[:judge.DriftHeadsMax]
	}
	if len(wts) == 0 {
		return nil, unread, capped
	}
	ix := indexRealWorktrees(ctx, list, resolve)
	byPath := map[string]gitreader.Worktree{}
	for _, p := range wts {
		if ctx.Err() != nil {
			unread++
			continue
		}
		real, ok := resolve(p)
		if !ok {
			unread++
			continue
		}
		w, ok := ix.lookup(real)
		if !ok || w.HEAD == "" { // 꼴이 아닌 HEAD 는 부르는 쪽의 TreeFacts 가 invalid_input 으로 미확인이 된다
			unread++
			continue
		}
		byPath[w.Path] = w
	}
	for _, p := range slices.Sorted(maps.Keys(byPath)) {
		picked = append(picked, byPath[p])
	}
	return picked, unread, capped
}

// realWorktrees 는 워크트리 목록을 실경로로 한 번 푼 색인이다(실경로 → 그 실경로로 풀리는 등록들). complete 는 목록 전부를 풀었다는
// 뜻이다 - 문맥이 끝나 덜 푼 색인으로는 「하나뿐」을 말할 수 없어 아무것도 안 찾는다.
type realWorktrees struct {
	byReal   map[string][]gitreader.Worktree
	complete bool
}

// indexRealWorktrees 는 목록의 경로마다 resolve 를 한 번 부른다(빈 경로 · 못 푼 경로는 뺀다 - 없는 자리는 어느 실경로와도 같지 않다).
// 부르기 전마다 문맥을 잰다.
func indexRealWorktrees(ctx context.Context, list []gitreader.Worktree, resolve func(string) (string, bool)) realWorktrees {
	ix := realWorktrees{byReal: make(map[string][]gitreader.Worktree, len(list))}
	for _, w := range list {
		if ctx.Err() != nil {
			return ix
		}
		if strings.TrimSpace(w.Path) == "" {
			continue
		}
		if r, ok := resolve(w.Path); ok {
			ix.byReal[r] = append(ix.byReal[r], w)
		}
	}
	ix.complete = true
	return ix
}

// lookup 은 실경로 real 로 풀리는 등록이 **정확히 하나**일 때 그것이다. 둘 이상이면(옛 등록이 남은 자리를 다른 워크트리 · 주 체크아웃이
// 쓰는 꼴 - HEAD 가 같든 다르든) 어느 것이 그 세션의 것인지 모르니 못 찾음이다 - 첫 항목을 고르면 남의 HEAD 로 「랜딩 뒤」를 확정한다.
// 접두 일치(품는 항목)는 쓰지 않는다 - 목록에서 사라진 저장소 안 워크트리가 주 체크아웃 HEAD 로 둔갑한다.
func (ix realWorktrees) lookup(real string) (gitreader.Worktree, bool) {
	if ws := ix.byReal[real]; ix.complete && len(ws) == 1 {
		return ws[0], true
	}
	return gitreader.Worktree{}, false
}

// worktreeOf 는 세션 워크트리 wt 하나를 목록에서 찾는다(land · finish 꼬리 - pickHeads 와 같은 풀이 · 같은 색인 · 같은 「하나뿐」 규칙).
// resolve 는 경로 풀이다(마운트 목록이면 realPath, 관측 목록이면 samePath - driftList).
func worktreeOf(ctx context.Context, list []gitreader.Worktree, wt string, resolve func(string) (string, bool)) (gitreader.Worktree, bool) {
	if strings.TrimSpace(wt) == "" {
		return gitreader.Worktree{}, false
	}
	real, ok := resolve(wt)
	if !ok {
		return gitreader.Worktree{}, false
	}
	return indexRealWorktrees(ctx, list, resolve).lookup(real)
}

// driftList 는 서브 프로젝트 낡음이 읽는 워크트리 목록과 그 경로 풀이다. g 는 projectGit 이 낸 리더다:
//   - 마운트(slotGit): 파생 보관소의 목록 읽기(그 함수가 자리를 스스로 잡으므로 자리 잡는 리더를 넘기지 않는다 - 한 자리를 두 번 잡지
//     않게)와 서버 파일 시스템의 실경로 풀이(realPath).
//   - 관측(*obsReader): 관측 목록과 경로 정리 맞대기(samePath) - 마운트가 없는 서버에서 실경로를 풀면 모든 경로가 못 풀린다.
//   - 관측 먼저(fallbackReader): 관측이 목록을 답하면 관측 갈래, 관측 없음이면 마운트 갈래다.
func (s *Service) driftList(ctx context.Context, g GitReader, proj model.Project, mode readMode) (listSnap, func(string) (string, bool)) {
	obsList := func(r GitReader) (listSnap, bool) {
		wts, err := r.BoundedWorktrees(ctx)
		if errors.Is(err, model.ErrNotObserved) && s.mountOn(proj.Path) {
			return listSnap{}, false
		}
		return listSnap{wts: wts, err: err, at: s.now()}, true
	}
	switch r := g.(type) {
	case *obsReader:
		ls, _ := obsList(r)
		return ls, samePath
	case fallbackReader:
		if ls, ok := obsList(r.obs); ok {
			return ls, samePath
		}
	}
	return s.dc.driftWorktreeList(ctx, s.git(proj.Path), proj.Path, mode, s.now), realPath
}

// realPath 는 원문 경로 p 의 심볼릭 링크를 푼 실경로다 - 풀기 전에 정리(Clean)하지 않는다(EvalSymlinks 가 `..` 를 앞서 푼 실경로 위에서
// 처리한다). 못 풀면 ok=false 다(정리한 글로 대신하지 않는다 - 부르는 쪽은 미확인으로 둔다). 읽기만 한다(lstat).
func realPath(p string) (string, bool) {
	r, err := filepath.EvalSymlinks(p)
	if err != nil {
		return "", false
	}
	return r, true
}

// driftMoves 는 끝에 없는 경로가 있는 살아 있는 정의마다 옮김 제안 재료(그 정의의 마지막 set 기준 커밋 → 끝)를 읽는다. 요청 하나의
// diff 예산(newDiffBudget) 안이고, 기준 커밋이 없거나 못 읽으면 그 정의의 제안이 틀이다.
func (s *Service) driftMoves(ctx context.Context, g GitReader, mode readMode, repo string, src healthSource, tip string,
	tipFacts model.TreeFacts) map[string]judge.RenameObs {

	out := map[string]judge.RenameObs{}
	budget := newDiffBudget()
	scope := judge.SubprojectScopeOf(src.Project, judge.RosterOf(src.Branch.Root, src.Branch.Members), src.Branch.Defs)
	for _, d := range scope.Live {
		if len(absentPaths(tipFacts, d.Paths)) == 0 {
			continue
		}
		from := src.Read.LastSet[d.Name]
		if from == "" {
			out[d.Name] = judge.RenameObs{Err: judge.DriftWhyNoBaseSHA}
			continue
		}
		r, err := s.renamedPaths(ctx, g, mode, repo, budget, from, tip)
		out[d.Name] = judge.RenameObs{Renames: r, Err: model.TreeErrCode(err)}
	}
	return out
}

// clipDrift 는 앞에서부터 n 건 · JSON maxBytes 바이트까지 싣고 자른 건수를 낸다. 첫 건도 상한을 잰다 - 넘으면 싣지 않고 수만 낸다
// (최상위 이름 · 경로 하나가 상한을 혼자 넘을 수 있다). 바이트는 실린 목록의 json.Marshal 그대로 센다: 대괄호 둘 + 건 + 건 사이 쉼표.
// 수(Warn · Pending · Unknown)는 부르는 쪽이 자르기 전에 센다.
func clipDrift(items []judge.Drift, n int, maxBytes int) ([]judge.Drift, int) {
	size := len("[]")
	for i, d := range items {
		b, _ := json.Marshal(d)
		size += len(b)
		if i > 0 {
			size += len(",")
		}
		if i >= n || size > maxBytes {
			return append([]judge.Drift{}, items[:i]...), len(items) - i
		}
	}
	if items == nil {
		items = []judge.Drift{}
	}
	return items, 0
}

func (s *Service) logTree(ctx context.Context, what string, proj model.Project, err error) {
	s.log.WarnContext(ctx, "서브 프로젝트 낡음: "+what+"을 못 읽었다", "project", clip(proj.ID, 64),
		"repo", clip(filepath.Base(proj.Path), 64), "code", model.TreeErrCode(err))
}

// ─────────────────────────────────────────────────────────────────────────────
// 표시 - 보드 배너 · doctor · ls · 쓰기 뒤 읽기가 같은 글을 쓴다
// ─────────────────────────────────────────────────────────────────────────────

// Line 은 건강 한 줄이다(보드 배너 · doctor · ls · 쓰기 뒤 읽기). 앞 3건만 이름으로 낸다. 수는 자르기 전 수다.
func (h *SubprojectHealth) Line() string {
	var warns, pend, unk []judge.Drift
	for _, d := range h.Items {
		switch d.Level {
		case judge.DriftWarn:
			warns = append(warns, d)
		case judge.DriftInfo:
			pend = append(pend, d)
		default:
			unk = append(unk, d)
		}
	}
	tail := func() string {
		parts := driftSideCounts(h.Pending, h.Unknown)
		if len(parts) == 0 {
			return ""
		}
		return " (" + strings.Join(parts, " · ") + ")"
	}
	switch {
	case h.Warn > 0:
		var names []string
		for _, d := range warns[:min(3, len(warns))] {
			names = append(names, DriftShort(d))
		}
		more := ""
		if rest := h.Warn - len(names); rest > 0 {
			more = fmt.Sprintf(" 외 %d건", rest)
		}
		return fmt.Sprintf("서브 프로젝트 낡음 %d건: %s%s%s", h.Warn, strings.Join(names, " · "), more, tail())
	case h.Unknown > 0:
		why := "잘린 목록 밖"
		if len(unk) > 0 {
			why = DriftWhyText(unk[0].Why)
		}
		return "서브 프로젝트 낡음: 미확인(" + why + ")" + tail()
	case h.Pending > 0:
		s := fmt.Sprintf("서브 프로젝트 낡음 없음 · 아직 없음 %d건", h.Pending)
		if len(pend) > 0 {
			s += "(" + DriftShort(pend[0]) + ")"
		}
		return s
	}
	return fmt.Sprintf("서브 프로젝트 낡음 없음(기본 브랜치 %s · 개정 %d)", stampSHA(h.Tip), h.Rev)
}

// Counts 는 수 한 줄이다(ls 의 머리): 「낡음 N건 · 아직 없음 n · 미확인 m」(0 인 뒤 둘은 뺀다). 뒤 둘은 Line 의 꼬리와 같은 함수다.
func (h *SubprojectHealth) Counts() string {
	return strings.Join(append([]string{fmt.Sprintf("낡음 %d건", h.Warn)}, driftSideCounts(h.Pending, h.Unknown)...), " · ")
}

// driftSideCounts 는 아직 없음 · 미확인 수의 조각이다(0 은 뺀다) - Line 의 꼬리와 Counts 가 같이 쓴다.
func driftSideCounts(pending, unknown int) []string {
	var parts []string
	if pending > 0 {
		parts = append(parts, fmt.Sprintf("아직 없음 %d", pending))
	}
	if unknown > 0 {
		parts = append(parts, fmt.Sprintf("미확인 %d", unknown))
	}
	return parts
}

// Stamp 는 잰 좌표다(ls 의 머리): 기본 브랜치 끝 · 정의 개정 · 기준(마지막 ack) 개정.
func (h *SubprojectHealth) Stamp() string {
	base := "기준 없음"
	if h.BaseRev > 0 {
		base = fmt.Sprintf("기준 개정 %d", h.BaseRev)
	}
	return fmt.Sprintf("기본 브랜치 %s · 개정 %d · %s", stampSHA(h.Tip), h.Rev, base)
}

// DriftShort 는 낡음 한 건의 짧은 이름이다(Line 의 앞 3건).
func DriftShort(d judge.Drift) string {
	paths := driftPaths(d)
	switch d.Kind {
	case judge.DriftScopeEmpty:
		return d.Subproject + " 범위 비움"
	case judge.DriftScopeMissing:
		return d.Subproject + " 범위 경로 없음(" + paths + ")"
	case judge.DriftShadowed:
		if d.Shadow != nil && d.Shadow.Code == judge.SubprojectMemberOverlap {
			return d.Subproject + " 가려짐(멤버 " + DriftName(d.Shadow.Member) + ")"
		}
		return d.Subproject + " 가려짐(이름이 프로젝트 · 멤버와 같다)"
	case judge.DriftNewTop:
		return "새 최상위 " + paths
	case judge.DriftScopePending:
		s := paths + ", 브랜치 " + DriftName(d.Branch) + " 에 있음"
		if d.BranchMore > 0 {
			s += fmt.Sprintf(" 외 %d", d.BranchMore)
		}
		return s
	}
	what := "새 최상위"
	if d.Kind == judge.DriftTreeUnknown {
		what = "범위"
		if d.Subproject != "" {
			what = d.Subproject + " 범위"
		}
	}
	return what + ": 미확인(" + DriftWhyText(d.Why) + ")"
}

// DriftLine 은 낡음 한 건의 긴 줄이다(ls · 쓰기 뒤 읽기): 수준 표지 · 짧은 이름 · 칠 명령. 명령 글은 judge.DriftFix.Command 하나다.
func DriftLine(d judge.Drift) string {
	mark := map[string]string{judge.DriftWarn: "⚠", judge.DriftInfo: "·"}[d.Level]
	if mark == "" {
		mark = "?"
	}
	s := mark + " " + DriftShort(d)
	if f := d.Fix; f != nil {
		switch {
		case f.Template:
			s += ". 칠 명령(채워라): " + f.Command()
		case f.AfterLanding:
			s += ". 프로젝트 몫이면 랜딩 뒤: " + f.Command()
		default:
			s += ". 칠 명령: " + f.Command()
		}
	}
	if d.Alt != nil {
		s += " · 지울 것이면: " + d.Alt.Command()
	}
	if len(d.Also) > 0 {
		s += " (새 최상위 " + strings.Join(clipNames(d.Also), ", ") + " 도 함께 풀린다)"
	}
	return s
}

// DriftWhyText 는 미확인 사유 코드의 글이다(driftWhyTexts). 모르는 코드는 코드 그대로다(지어내지 않는다).
func DriftWhyText(code string) string {
	if t, ok := driftWhyTexts[code]; ok {
		return t
	}
	if code == model.TreeErrOutside || code == model.TreeErrLazyFetch {
		return "저장소를 안전하게 못 읽는다(" + code + ")"
	}
	return "기본 브랜치를 못 읽었다(" + DriftName(code) + ")"
}

// driftWhyTexts 는 미확인 사유 코드 → 글이다. 영어 카탈로그(lang)가 이 글 전부를 옮긴다(시험이 이 표를 돈다).
var driftWhyTexts = map[string]string{
	judge.DriftWhyNoBaseline:  "기준 없음, fd project sub ack",
	judge.DriftWhyBaseUnread:  "기준을 원장에서 못 읽었다",
	judge.DriftWhyHealthRead:  "건강 재료를 원장에서 못 읽었다",
	judge.DriftWhyNoRepo:      "서버에 저장소 경로가 없다",
	judge.DriftWhyTopTrunc:    "최상위 목록이 잘렸다",
	judge.DriftWhyTopLossy:    "UTF-8 이 아니거나 치환 문자를 담은 최상위 이름은 기준과 못 맞댄다",
	judge.DriftWhyPathRefused: "경로를 못 물었다",
	judge.DriftWhyHeadsUnread: "기본 브랜치에 없다 · 선점 브랜치를 다 못 읽어 아직 없음인지 모른다",
	judge.DriftWhyHeadsCapped: fmt.Sprintf("기본 브랜치에 없다 · 선점 브랜치 %d개 밖은 안 봤다", judge.DriftHeadsMax),
	judge.DriftWhyForkUnread:  "갈림점을 못 읽었다",
	judge.DriftWhyHeadUnread:  "HEAD 를 못 읽었다",
	model.TreeErrNoRef:        "기본 브랜치가 없다",
	model.TreeErrTooLarge:     "최상위가 상한을 넘었다",
	model.TreeErrTimeout:      "시간 초과",
	model.TreeErrNotObserved:  "관측 없음",
}

// driftPaths 는 건의 경로 표시다(이름마다 DriftName, 잘린 수는 「외 n」).
func driftPaths(d judge.Drift) string {
	s := strings.Join(clipNames(d.Paths), ", ")
	if d.More > 0 {
		s += fmt.Sprintf(" 외 %d", d.More)
	}
	return s
}

func clipNames(names []string) []string {
	out := make([]string, 0, len(names))
	for _, n := range names {
		out = append(out, DriftName(n))
	}
	return out
}

// DriftName 은 저장소에서 온 이름의 표시다: 제어 문자는 \xNN 으로(응답 꼬리에 가짜 줄을 못 끼운다), 64 runes 로 자른다. 표시
// 전용이다 - 판정 · 명령은 원값을 쓴다.
func DriftName(s string) string {
	var b strings.Builder
	n := 0
	for _, r := range s {
		if n == 64 {
			b.WriteString("…")
			break
		}
		if unicode.IsControl(r) {
			if r < utf8.RuneSelf {
				fmt.Fprintf(&b, `\x%02x`, r)
			} else {
				fmt.Fprintf(&b, `\u%04x`, r)
			}
		} else {
			b.WriteRune(r)
		}
		n++
	}
	return b.String()
}
