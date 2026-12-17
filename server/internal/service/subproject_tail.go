package service

import (
	"context"
	"fmt"
	"sync/atomic"
	"time"

	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
)

// 서브 프로젝트 낡음의 응답 꼬리 - land 차례(LandResult.SubprojectDrift)와 finish(FinishResult.SubprojectDrift). 판정은
// judge.SubprojectDrift 하나이고, 글은 (*BranchDrift).Lines 하나다(RenderLand · RenderFinish 가 CLI · MCP · lane wait 에서 같은 것을
// 부른다).
//
//   - 랜딩 전(세션 HEAD 가 기본 브랜치 끝의 조상이 아니다): 브랜치 몫 - fork(merge-base) · HEAD · 끝의 나무로 「이 브랜치가 비운 범위 ·
//     더한 최상위」를 잰다. land 는 비운 범위가 있을 때만 옮김 diff 를 하나 띄워 칠 명령을 채우고, finish 는 diff 를 새로 띄우지 않는다
//     (그 제안은 틀이다).
//   - 랜딩 뒤: land 는 낼 것이 없다(브랜치 몫이 비었다). finish 는 기본 브랜치 몫의 경고 **수**와 ls 안내만 낸다 - 남의 낡음을 이 세션의
//     고칠 명령으로 바꾸지 않는다.
//
// ★ 본체가 먼저다. 꼬리는 본체 트랜잭션이 커밋된 뒤에 짓고, 응답 기한(서비스에 들어온 때 + replyBudget)의 **남은 몫**만 쓴다 - 고정
//   예산을 기한 위에 덧붙이지 않는다. DB 풀 대기 · 판정 자리 기다림 · 같은 조회에 올라탄 기다림 · git 자식 종료까지 그 몫 안이다(꼬리를
//   고루틴에서 돌리고 기한에서 끊는다 - 리더가 ctx 를 늦게 들어도 응답은 기한에 나간다). 넘기면 꼬리만 미확인(timeout)이고 본체는 성공이다.
// ★ 쓰지 않는다: 경고 행 · 이벤트를 만들지 않는다. finish 꼬리는 첫 응답 바이트에 실려 멱등 재생이 같은 바이트를 낸다.
// ★ 정의가 없으면 칸이 없다 - 정의 질의 하나 뒤 건강 질의 · git · 자리 기다림이 0 이다. 기한 안에 정의 유무조차 못 읽었으면(풀 대기 ·
//   본체가 기한을 다 씀) 칸을 비운다 - 「모른다」를 말할 근거(정의 있음)를 모르면 침묵한다(서브 프로젝트를 안 쓰는 사람에게 미확인 소음을
//   내지 않는다). 정의가 있음을 안 뒤의 실패 · 시간 초과만 미확인이다.
// ★ 세션이 댄 워크트리 경로를 git 에 열지 않는다 - 서버 저장소의 워크트리 목록에서 찾고(worktreeOf), 못 찾거나 같은 실경로의 등록이
//   둘 이상이면 HEAD 미확인이다(저장소 HEAD · 첫 등록으로 대신하지 않는다 - 「랜딩 뒤」를 남의 HEAD 로 확정하지 않는다).

// actionReplyBudget 은 land 차례 · finish 응답의 기한이다(서비스에 들어온 때부터). CLI 의 기본 시간 상한(5초) 안쪽이라 꼬리가 이미 된
// 차례 · 마무리를 시간 초과로 보이게 하지 않는다.
const actionReplyBudget = 3 * time.Second

// BranchDrift 는 land 차례 · finish 의 낡음 꼬리다(응답 꼴).
type BranchDrift struct {
	// Share 는 잰 몫이다: branch(이 브랜치 몫) · base(랜딩 뒤 finish - 기본 브랜치 몫의 수만, Items 는 비운다).
	Share  string    `json:"share"`
	Branch string    `json:"branch,omitempty"` // 잰 브랜치(서버 저장소 워크트리 목록의 이름)
	Head   string    `json:"head,omitempty"`   // 그 워크트리의 HEAD
	Tip    string    `json:"tip,omitempty"`    // 기본 브랜치 끝
	At     time.Time `json:"at,omitzero"`      // 끝을 git 에서 읽은 때(못 읽었으면 없다)
	Rev    int64     `json:"rev"`              // 잰 정의 개정(T0)
	Landed bool      `json:"landed,omitempty"` // HEAD 가 끝의 조상이다
	// 자르기 전 수다.
	Warn    int           `json:"warn"`
	Pending int           `json:"pending"`
	Unknown int           `json:"unknown"`
	Items   []judge.Drift `json:"items"`
	More    int           `json:"more,omitempty"`
}

// driftSite 는 꼬리를 짓는 자리의 차이다(land · finish).
type driftSite struct {
	name string
	// diff: 이 브랜치가 비운 범위가 있으면 fork → HEAD 옮김 diff 를 띄워 칠 명령을 채운다. 아니면 그 명령은 틀이다.
	diff bool
	// landedBase: 랜딩 뒤면 기본 브랜치 몫의 경고 수를 싣는다. 아니면 랜딩 뒤 꼬리는 빈다.
	landedBase bool
}

var (
	landSite   = driftSite{name: "land", diff: true}
	finishSite = driftSite{name: "finish", landedBase: true} // Q4 나 - diff 를 새로 안 띄운다
)

// driftTail 은 꼬리를 응답 기한 안에서 짓는다. begin 은 요청이 서비스에 들어온 때다. 기한을 넘기면 꼬리만 미확인(timeout)이다.
func (s *Service) driftTail(ctx context.Context, begin time.Time, site driftSite, project, sessionID string) *BranchDrift {
	tctx, cancel := context.WithDeadline(ctx, begin.Add(s.replyBudget))
	// 기한에서 끊고 나가면 도는 읽기도 이 취소로 멈춘다(본체가 기한을 다 썼으면 끝난 ctx 라 질의 · git 이 바로 선다).
	defer cancel()
	// defs 는 정의가 있음을 알았다는 표지다(스냅숏이 정의를 읽은 순간) - 그 전에 끊기면 침묵한다.
	var defs atomic.Bool
	done := make(chan *BranchDrift, 1)
	s.dc.behind(tctx, "branch-drift", func(tctx context.Context) {
		done <- s.branchDrift(tctx, site, project, sessionID, &defs)
	})
	select {
	case d := <-done:
		return d
	case <-tctx.Done():
		if !defs.Load() {
			return nil
		}
		return s.driftTimedOut(ctx, site, project)
	}
}

func (s *Service) driftTimedOut(ctx context.Context, site driftSite, project string) *BranchDrift {
	s.log.WarnContext(ctx, "서브 프로젝트 낡음 꼬리: 응답 기한 안에 못 지어 미확인으로 낸다", "site", site.name, "project", clip(project, 64))
	return driftUnknown(model.TreeErrTimeout)
}

// driftUnknown 은 꼬리 전체가 미확인인 한 건이다.
func driftUnknown(why string) *BranchDrift {
	return &BranchDrift{Share: judge.DriftShareBranch, Unknown: 1, Items: []judge.Drift{{Share: judge.DriftShareBranch,
		Kind: judge.DriftTreeUnknown, Level: judge.DriftUnknown, Why: why}}}
}

// branchDrift 는 꼬리 하나를 잰다(ctx 가 기한이다). 정의가 없거나 세션이 다른 프로젝트 것이면(그 HEAD 는 이 저장소의 것이 아니다)
// nil 이다. defs 는 정의가 있음을 안 순간 켠다 - 그 전에 실패했으면(정의 유무를 모른다) nil 이다.
func (s *Service) branchDrift(ctx context.Context, site driftSite, project, sessionID string, defs *atomic.Bool) *BranchDrift {
	rd, err := s.st.DriftSnapshot(ctx, project, sessionID, func() { defs.Store(true) })
	if err != nil {
		if !defs.Load() {
			s.log.WarnContext(ctx, "서브 프로젝트 낡음 꼬리: 정의 유무를 못 읽어 칸을 비운다", "site", site.name, "project", clip(project, 64),
				"error", err.Error())
			return nil
		}
		if ctx.Err() != nil {
			return driftUnknown(model.TreeErrTimeout)
		}
		s.log.WarnContext(ctx, "서브 프로젝트 낡음 꼬리: 원장 재료를 못 읽었다", "site", site.name, "project", clip(project, 64),
			"error", err.Error())
		return driftUnknown(judge.DriftWhyHealthRead)
	}
	if rd.Health == nil || rd.Session.Project != project {
		return nil
	}
	src := healthSource{Project: project, Branch: rd.Branch, Read: *rd.Health}
	in := driftInputOf(src)
	out := &BranchDrift{Share: judge.DriftShareBranch, Rev: src.Read.Rev}
	items := s.judgeTail(ctx, site, src, rd.Session.Worktree, in, out)
	out.Warn, out.Pending, out.Unknown = judge.DriftCounts(items)
	if out.Share == judge.DriftShareBase {
		items = nil // 수만 낸다(Q4 나)
	}
	out.Items, out.More = clipDrift(items, healthItemsMax, healthMaxBytes)
	return out
}

// judgeTail 은 git 재료를 읽어 판정한다(out 의 좌표 칸 · 몫을 채운다). 못 읽은 축은 그 사유로 미확인이다 - 랜딩 여부를 모르면(조상 판정
// 실패 · 그런 ref 없음 · 공통 조상 없음) 「랜딩 전」으로 접지 않는다.
func (s *Service) judgeTail(ctx context.Context, site driftSite, src healthSource, worktree string, in judge.DriftInput,
	out *BranchDrift) []judge.Drift {

	in.Branch = &judge.BranchObs{}
	if in.Tip.Err != "" {
		return judge.SubprojectDrift(in)
	}
	proj := src.Read.Project
	g := s.projectGit(ctx, proj, readNow)
	if g == nil {
		in.Tip.Err = judge.DriftWhyNoRepo // 마운트도 관측도 없다
		return judge.SubprojectDrift(in)
	}
	live := livePaths(src.Project, in)
	var tipFacts model.TreeFacts
	out.Tip, in.Tip, tipFacts, out.At = s.observeTip(ctx, g, readNow, proj, live)
	if in.Tip.Err != "" {
		return judge.SubprojectDrift(in)
	}
	ls, resolve := s.driftList(ctx, g, proj, readNow)
	w, found := worktreeOf(ctx, ls.wts, worktree, resolve)
	switch {
	case ls.err != nil:
		in.Branch.Head.Err = model.TreeErrCode(ls.err)
		return judge.SubprojectDrift(in)
	case !found || w.HEAD == "":
		in.Branch.Head.Err = judge.DriftWhyHeadUnread
		return judge.SubprojectDrift(in)
	}
	out.Branch, out.Head = w.ShortBranch(), w.HEAD
	in.Branch.Name = out.Branch
	switch anc, err := g.BoundedAncestry(ctx, w.HEAD, out.Tip); {
	case err != nil:
		in.Branch.Fork.Err = model.TreeErrCode(err)
		return judge.SubprojectDrift(in)
	case anc == judge.AncestryYes:
		out.Landed = true
		if !site.landedBase {
			return nil // 브랜치 몫이 비었다
		}
		in.Branch = nil
		out.Share = judge.DriftShareBase
		s.observeGone(ctx, g, readNow, src, &in, out.Tip, tipFacts, live, false)
		return judge.SubprojectDrift(in)
	case anc != judge.AncestryNo:
		in.Branch.Fork.Err = "ancestry_" + anc.String() // 어느 브랜치도 안 품는 HEAD(Orphan) - 갈림점이 없다
		return judge.SubprojectDrift(in)
	}
	fork, err := g.BoundedMergeBase(ctx, out.Tip, w.HEAD)
	if err != nil {
		in.Branch.Fork.Err = model.TreeErrCode(err)
		return judge.SubprojectDrift(in)
	}
	in.Branch.Fork = treeObsOf(s.treeFacts(ctx, g, readNow, proj.Path, fork, live))
	in.Branch.Head = treeObsOf(s.treeFacts(ctx, g, readNow, proj.Path, w.HEAD, live))
	switch {
	case in.Branch.Fork.Err != "" || in.Branch.Head.Err != "":
	case !site.diff:
		in.Branch.Renames.Err = judge.DriftWhyNoDiff
	case len(emptiedPaths(in.Branch.Fork.Facts, in.Branch.Head.Facts, live)) > 0:
		r, err := s.renamedPaths(ctx, g, readNow, proj.Path, newDiffBudget(), fork, w.HEAD)
		in.Branch.Renames = judge.RenameObs{Renames: r, Err: model.TreeErrCode(err)}
	}
	return judge.SubprojectDrift(in)
}

func treeObsOf(f model.TreeFacts, err error) judge.TreeObs {
	if err != nil {
		return judge.TreeObs{Err: model.TreeErrCode(err)}
	}
	return judge.TreeObs{Facts: f}
}

// emptiedPaths 는 fork 에 있고 HEAD 에 없다고 확정된 경로다(옮김 diff 를 띄울 까닭).
func emptiedPaths(fork, head model.TreeFacts, paths []string) []string {
	var out []string
	for _, p := range paths {
		if fork.Present[p] {
			if v, ok := head.Present[p]; ok && !v {
				out = append(out, p)
			}
		}
	}
	return out
}

// Lines 는 꼬리 글이다(RenderLand 의 차례 · RenderFinish - CLI · MCP · lane wait 가 이 하나를 낸다). 낼 것이 없으면 nil 이다: 칸이 없는
// 옛 서버 · 깨끗함 · 랜딩 뒤 기본 브랜치 몫의 아직 없음 · 미확인(소음)은 말하지 않는다.
func (b *BranchDrift) Lines() []string {
	if b == nil {
		return nil
	}
	if b.Share == judge.DriftShareBase {
		if b.Warn == 0 {
			return nil
		}
		return []string{fmt.Sprintf("서브 프로젝트 낡음 %d건(기본 브랜치, 이 브랜치 탓인지는 안 쟀다): fd project sub ls", b.Warn)}
	}
	var warns, unk []judge.Drift
	for _, d := range b.Items {
		switch d.Level {
		case judge.DriftWarn:
			warns = append(warns, d)
		case judge.DriftUnknown:
			unk = append(unk, d)
		}
	}
	switch {
	case b.Warn > 0:
		head := fmt.Sprintf("서브 프로젝트 낡음(이 브랜치 몫) %d건:", b.Warn)
		if b.Unknown > 0 {
			head = fmt.Sprintf("서브 프로젝트 낡음(이 브랜치 몫) %d건(미확인 %d):", b.Warn, b.Unknown)
		}
		lines := []string{head}
		shown := warns[:min(3, len(warns))]
		for _, d := range shown {
			lines = append(lines, "  "+DriftLine(d))
		}
		if rest := b.Warn - len(shown); rest > 0 {
			// ls 는 기본 브랜치 몫만 낸다 - 이 브랜치 몫의 나머지는 거기 없다.
			lines = append(lines, fmt.Sprintf("  외 %d건(이 브랜치 몫이라 fd project sub ls 에는 없다)", rest))
		}
		return lines
	case b.Unknown > 0:
		why := "잘린 목록 밖"
		if len(unk) > 0 {
			why = DriftWhyText(unk[0].Why)
		}
		return []string{"서브 프로젝트 낡음(이 브랜치 몫): 미확인(" + why + ")"}
	}
	return nil
}
