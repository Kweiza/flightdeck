package service

import (
	"context"
	"path/filepath"
	"strings"
	"time"

	"github.com/kweiza/flightdeck/internal/judge"
)

// LandRemote 는 원격 절차가 push 하는 원격 이름이다. 등록 지문의 원격(origin 원문)과 같은 이름이다(fd project register).
const LandRemote = "origin"

// LandProcedure 는 land 차례 응답이 싣는 원격 랜딩 절차다(설계 4.11 「머신 사이 랜딩」).
//
// ★ nil 이 「지금처럼」이다 - 서버가 저장소 마운트와 그 세션의 워크트리를 자기 파일시스템에서 볼 때(마운트가 있는 기기)는 칸이 없고, 렌더 · CLI 는
// 옛 응답과 똑같이 그린다. 옛 서버도 칸이 없다. 옛 클라이언트는 모르는 칸을 버린다.
type LandProcedure struct {
	Remote string `json:"remote"`           // push 할 원격(LandRemote)
	Branch string `json:"branch,omitempty"` // 원격의 기본 브랜치. 비면 서버가 모른다(judge.LandRefRefusal 를 못 지난 값) - fd land --push 는 거절한다
	Why    string `json:"why"`              // 왜 원격 절차인가(judge.LandProcedureRemote)
}

// landProcedure 는 차례를 쥔 세션에 낼 절차를 고른다. 원장을 쓰지 않고 git 도 안 부른다(stat 둘) - 응답 기한(begin + replyBudget)
// 안에서 원장을 읽고, 못 읽으면 원격 절차다(원격 절차는 어느 기기에서나 맞다, judge/land_procedure.go 머리말).
func (s *Service) landProcedure(ctx context.Context, begin time.Time, project, sessionID string) *LandProcedure {
	tctx, cancel := context.WithDeadline(ctx, begin.Add(s.replyBudget))
	defer cancel()
	f := judge.LandProcedureFacts{MountOff: s.gitMode == GitReadObservedOnly, ProjectPresence: judge.PathUnknown, TreePresence: judge.PathUnknown}
	branch := ""
	if proj, err := s.st.GetProject(tctx, project); err == nil {
		f.ProjectPath, f.ProjectPresence = proj.Path, dirPresence(proj.Path)
		// 렌더된 절차는 사람이 셸에 붙여넣는다 - 브랜치 이름 규칙과 셸 안전 글자를 지난 값만 싣고, 아니면 칸을 비운다(judge.LandRefRefusal).
		if judge.LandRefRefusal(proj.DefaultBranch) == "" {
			branch = proj.DefaultBranch
		}
	}
	if sess, err := s.st.GetSession(tctx, sessionID); err == nil {
		f.Worktree = sess.Worktree
		// ★ 세션이 스스로 적은 경로는 마운트 주인 길 기기의 것이고 프로젝트 마운트 안일 때만 stat 한다 - 그 밖을 stat 하면 클라이언트가
		// 서버 파일시스템의 아무 경로 존재나 묻는다. 밖이면 stat 없이 원격 절차다(까닭은 judge.LandTreeUnseenWhy 하나).
		if !f.MountOff && pathInside(f.ProjectPath, sess.Worktree) && s.machineMountHosts(tctx, []string{sess.MachineID}, func(string, error) {})[sess.MachineID] {
			f.TreePresence = dirPresence(filepath.Clean(sess.Worktree))
		}
	}
	remote, why := judge.LandProcedureRemote(f)
	if !remote {
		return nil
	}
	return &LandProcedure{Remote: LandRemote, Branch: branch, Why: why}
}

// pathInside 는 p 가 정리(filepath.Clean)한 뒤 절대 경로이고 root 와 같거나 그 아래인가다. 순수 함수다.
func pathInside(root, p string) bool {
	if strings.TrimSpace(root) == "" || strings.TrimSpace(p) == "" || !filepath.IsAbs(root) || !filepath.IsAbs(p) {
		return false
	}
	r, c := filepath.Clean(root), filepath.Clean(p)
	return c == r || strings.HasPrefix(c, strings.TrimSuffix(r, string(filepath.Separator))+string(filepath.Separator))
}
