package service

import (
	"context"
	"errors"
	"time"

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
// 는 409, 나머지는 400).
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

	var res RegisterProjectResult
	err := s.st.Tx(ctx, func(t *store.Tx) error {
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
		v := judge.JudgeProjectRegistration(exists, stored, req)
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
