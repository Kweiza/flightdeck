package service

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/store"
)

// 프로젝트 등록 - 프로젝트 키를 저장소 지문(루트 커밋 · 정규화한 원격 주소)에 묶는다(POST /api/v1/projects, 증분 048). 세션 열기의 자동
// 등록(마운트 주인 길 · 깃발)을 대신하는 길이다: 등록된 키라야 소유자 밖 기기가 세션을 연다(OpenSession 의 409 project_unregistered).

// RegisterProjectInput 은 등록 요청이다. 모든 칸은 기기의 git 에서 온다(`fd project register`).
type RegisterProjectInput struct {
	Key           string   // 프로젝트 키 - 기본은 주 저장소 basename
	Roots         []string // 루트 커밋 sha(얕은 클론이면 빈다)
	RemoteURL     string   // 원격 주소 원문 - 정규화해 지문으로 쓰고, 자격증명은 버린다
	DefaultBranch string   // 새로 만들 때의 기본 브랜치(비면 main). 있는 키의 기본 브랜치는 안 바꾼다
}

// RegisterProjectResult 는 등록 결과다. MatchedBy 가 받은 까닭이다(judge.RegMatch*) - remote 면 루트 없이 원격 주소로 맞댔다는 뜻이고
// Note 가 그 사실을 사람 말로 적는다.
type RegisterProjectResult struct {
	Project       string                `json:"project"`
	Created       bool                  `json:"created"`
	MatchedBy     string                `json:"matched_by"`
	DefaultBranch string                `json:"default_branch"`
	Fingerprint   model.RepoFingerprint `json:"fingerprint"`
	Note          string                `json:"note,omitempty"`
}

// ProjectRegistration 은 등록된 프로젝트 하나의 읽기다(GET /api/v1/projects/{key}). 서버 마운트 경로는 싣지 않는다 - 등록 뒤에는
// 뜻이 없는 값이다(마운트 리더가 도는 동안만 원장에 남는다).
type ProjectRegistration struct {
	Project       string                `json:"project"`
	DefaultBranch string                `json:"default_branch"`
	CreatedAt     time.Time             `json:"created_at"`
	Archived      bool                  `json:"archived"`
	Fingerprint   model.RepoFingerprint `json:"fingerprint"`
}

// ProjectRegisterError 는 등록의 업무 거절이다(아무것도 쓰기 전). Code 는 judge.RegCode* 이고 api 가 상태로 옮긴다(fingerprint_mismatch
// 는 409, adopt_forbidden 은 403, 나머지는 400).
type ProjectRegisterError struct{ Code, Reason string }

func (e *ProjectRegisterError) Error() string { return "project register 거절: " + e.Reason }

// RegisterProject 는 프로젝트 키를 지문에 묶는다. 없는 키면 프로젝트와 지문을 만들고, 있는 키면 지문을 대조한다
// (judge.JudgeProjectRegistration). 판정은 쓰기와 같은 트랜잭션에서 다시 읽은 지문으로 한다 - 같은 키의 등록 둘이 겹쳐도 앞선 커밋의
// 지문으로 뒤를 잰다(전역 쓰기 잠금).
func (s *Service) RegisterProject(ctx context.Context, in RegisterProjectInput) (RegisterProjectResult, error) {
	p := principalOf(ctx)
	if v := CanRegisterProject(p); !v.OK {
		return RegisterProjectResult{}, &RegisterForbiddenError{Reason: v.Reason}
	}
	if why := judge.ProjectKeyRefusal(in.Key); why != "" {
		return RegisterProjectResult{}, &ProjectRegisterError{Code: judge.RegCodeBadKey, Reason: why}
	}
	branch := in.DefaultBranch
	if branch == "" {
		branch = "main"
	}
	if why := judge.BranchNameRefusal(branch); why != "" {
		return RegisterProjectResult{}, &ProjectRegisterError{Code: judge.RegCodeBadDefaultBranch, Reason: why}
	}
	req, why := judge.CanonicalFingerprint(in.Roots, in.RemoteURL)
	if why != "" {
		return RegisterProjectResult{}, &ProjectRegisterError{Code: judge.RegCodeBadFingerprint, Reason: why}
	}
	// 지문 없는 옛 프로젝트의 입양 근거(judge.AdoptBasis): 맡길 수 있는 주체(마운트 주인 길 · 관리자)가 아니면 서버가 그 프로젝트 마운트에서
	// 직접 읽은 루트다. git 은 트랜잭션 밖에서 부른다 - 경로가 빈 글이면(등록으로 만든 프로젝트) 읽을 것이 없고 그 프로젝트는 지문이 있다.
	opener, err := s.openerVerdict(ctx)
	if err != nil {
		return RegisterProjectResult{}, err
	}
	adopt := judge.AdoptBasis{Trusted: opener.OwnerPath || p.Admin()}
	if !adopt.Trusted {
		if known, err := s.st.GetProject(ctx, in.Key); err == nil {
			adopt.ServerRoots = s.mountRoots(ctx, known.Path)
		}
	}

	var res RegisterProjectResult
	err = s.st.Tx(ctx, func(t *store.Tx) error {
		now := s.now()
		proj, err := t.GetProject(in.Key)
		exists := err == nil
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
		var stored model.RepoFingerprint
		if exists {
			if stored, err = t.ProjectFingerprint(in.Key); err != nil {
				return err
			}
		}
		v := judge.JudgeProjectRegistration(exists, stored, req, adopt)
		if !v.OK {
			return &ProjectRegisterError{Code: v.Code, Reason: v.Reason}
		}
		if !exists {
			remote := ""
			if len(req.Remotes) > 0 {
				remote = req.Remotes[0]
			}
			// 등록으로 만든 프로젝트에는 서버 마운트 경로가 없다(빈 글) - 마운트 리더가 도는 동안은 주인 길의 세션 열기가 단다(OpenSession).
			proj = model.Project{ID: in.Key, RemoteURL: remote, DefaultBranch: branch, CreatedAt: now}
			if err := t.UpsertProject(proj); err != nil {
				return err
			}
		}
		if err := t.AddProjectFingerprint(in.Key, v.Add, now); err != nil {
			return err
		}
		after, err := t.ProjectFingerprint(in.Key)
		if err != nil {
			return err
		}
		res = RegisterProjectResult{Project: in.Key, Created: !exists, MatchedBy: v.MatchedBy,
			DefaultBranch: proj.DefaultBranch, Fingerprint: after}
		if v.MatchedBy == judge.RegMatchRemote {
			res.Note = "루트 커밋 없이(얕은 클론) 정규화한 원격 주소로 같은 저장소라고 봤다 - 깊은 클론에서 다시 등록하면 루트로 맞댄다"
		}
		t.LogEvent("project.register", in.Key, "", map[string]any{
			"matched_by": v.MatchedBy, "created": !exists, "principal": clip(p.Label(), 160),
			"roots_added": len(v.Add.Roots), "remotes_added": len(v.Add.Remotes),
		})
		return nil
	})
	if err != nil {
		return RegisterProjectResult{}, err
	}
	s.log.InfoContext(ctx, "프로젝트 등록", "project", clip(in.Key, 64), "matched_by", res.MatchedBy, "created", res.Created)
	return res, nil
}

// ProjectRegistrationOf 는 등록된 프로젝트 하나와 그 지문이다. 없으면 store.ErrNotFound 를 감싼 오류다. 읽기만 한다.
func (s *Service) ProjectRegistrationOf(ctx context.Context, key string) (ProjectRegistration, error) {
	proj, err := s.st.GetProject(ctx, key)
	if err != nil {
		return ProjectRegistration{}, err
	}
	fp, err := s.st.ProjectFingerprint(ctx, key)
	if err != nil {
		return ProjectRegistration{}, err
	}
	return ProjectRegistration{Project: proj.ID, DefaultBranch: proj.DefaultBranch, CreatedAt: proj.CreatedAt,
		Archived: !proj.ArchivedAt.IsZero(), Fingerprint: fp}, nil
}

// suggestLimit 은 `fd project register --suggest` 가 받는 워크트리 수의 상한이다(사람이 훑어볼 목록이다).
const suggestLimit = 200

// SuggestVerdict 는 워크트리 제안 읽기의 판정이다. OK 면 Machines 의 세션만 읽는다.
type SuggestVerdict struct {
	OK       bool
	Machines []string
	Reason   string
}

// JudgeWorktreeSuggest 는 주체 p 가 어느 기기의 세션 워크트리를 읽어도 되는가다. 순수 함수다. legacy 는 클라이언트가 댄 옛 machine id 다
// (계정 단계 전의 세션이 그 값으로 열렸다). opener 는 그 주체의 세션 열기 판정이다(JudgeSessionOpener).
//
// ★ 클라이언트가 댄 id 로 남의 세션을 읽지 않는다: 기기 토큰은 **자기 기기 id** 의 세션만 읽는다. 옛 machine id 를 더하는 것은 마운트
// 주인 길(소유자 계정의 기기 · 전환 단계 주체 · 서버 안 호출)뿐이다 - 계정 단계 전의 세션은 모두 그 길로 열렸고, 그 주체는 지금도 보드에서
// 모든 세션의 워크트리를 본다. 소유자 밖 기기가 옛 id 를 대도 그 id 는 안 더한다(조용히 빼고 자기 기기만).
func JudgeWorktreeSuggest(p auth.Principal, opener OpenerVerdict, legacy string) SuggestVerdict {
	if !opener.OK {
		return SuggestVerdict{Reason: opener.Reason}
	}
	var ms []string
	if p.Kind == auth.KindDevice && p.MachineID != "" {
		ms = append(ms, p.MachineID)
	}
	if l := strings.TrimSpace(legacy); opener.OwnerPath && l != "" && (len(ms) == 0 || ms[0] != l) {
		ms = append(ms, l)
	}
	if len(ms) == 0 {
		return SuggestVerdict{Reason: "읽을 기기가 없다 - 기기 토큰(`fd login`)으로 부르거나 옛 machine id 를 함께 준다"}
	}
	return SuggestVerdict{OK: true, Machines: ms}
}

// SuggestForbiddenError 는 워크트리 제안을 읽을 수 없는 주체의 읽기다(403).
type SuggestForbiddenError struct{ Reason string }

func (e *SuggestForbiddenError) Error() string { return "worktree suggest 거절: " + e.Reason }

// DeviceWorktrees 는 이 주체의 기기(와 주인 길이면 옛 machine id)의 세션이 열렸던 워크트리다(JudgeWorktreeSuggest). 읽기만 한다.
func (s *Service) DeviceWorktrees(ctx context.Context, legacy string) ([]model.SeenWorktree, error) {
	opener, err := s.openerVerdict(ctx)
	if err != nil {
		return nil, err
	}
	v := JudgeWorktreeSuggest(principalOf(ctx), opener, legacy)
	if !v.OK {
		return nil, &SuggestForbiddenError{Reason: v.Reason}
	}
	return s.st.SessionWorktreesOf(ctx, v.Machines, suggestLimit)
}

// rootCommitReader 는 루트 커밋을 읽는 리더다(*gitreader.Reader). GitReader 에 없는 물음이라 따로 묻는다 - 시험의 가짜 리더처럼 이 물음이
// 없는 리더면 서버가 읽은 루트가 없는 것이다(맞댈 근거 없음).
type rootCommitReader interface {
	RootCommits(ctx context.Context, rev string) ([]string, error)
}

// mountRoots 는 서버가 저장소 경로 path 에서 직접 읽은 루트 커밋이다(정렬 · 중복 없음). 마운트를 안 읽는 서버(observed-only) · 빈 경로 ·
// 못 읽음은 빈다 - 부르는 쪽은 「근거 없음」으로 넘어진다(입양 · 경로 달기를 안 한다).
func (s *Service) mountRoots(ctx context.Context, path string) []string {
	if !s.mountOn(path) {
		return nil
	}
	rr, ok := s.git(path).(rootCommitReader)
	if !ok {
		return nil
	}
	var roots []string
	err := withSlot(s.dc, ctx, readSession, func(err error) error { return err }, func() error {
		var err error
		roots, err = rr.RootCommits(ctx, "HEAD")
		return err
	})
	if err != nil {
		s.log.WarnContext(ctx, "저장소 루트 커밋을 못 읽었다 - 지문 맞대기 근거 없음으로 간다", "path", clip(path, 200), "error", err.Error())
		return nil
	}
	return roots
}
