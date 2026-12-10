package observe

import (
	"time"

	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
)

// 물음(want) 허용 판정. 서버의 want.files 를 그대로 로컬 파일 읽기 허가로 쓰지 않는다 - 읽기 **전에** 이 판정을 지난 것만 읽는다.
// 응답에서 받은 물음(Apply 가 저장할 때)과 상태 파일에서 되읽은 물음(PlanFrom)이 같은 함수를 지난다.

const (
	wantAncestryMax   = model.ObsAncestryMax // 저장하는 조상 물음 수
	wantAncestryRound = 16                   // 한 관측에서 git 으로 답하는 조상 물음 수
	wantFilesMax      = model.ObsFilesMax
)

// AllowWant 는 물음 w 가운데 기기가 답해도 되는 것만 남긴다. 순수 함수다. 파일은 경로가 정확히 워크스페이스 명부(.flightdeck.yaml)이고
// commit 이 전체 sha 인 것만 앞 8 개, 조상은 sha · tip_sha 가 전체 sha 인 것만 앞 64 개. refused 는 버린 수다.
func AllowWant(anc []model.ObsWantAncestry, files []model.ObsWantFile) (okAnc []model.ObsWantAncestry, okFiles []model.ObsWantFile, refused int) {
	for _, a := range anc {
		if judge.ObsIsSHA(a.SHA) && judge.ObsIsSHA(a.TipSHA) && len(okAnc) < wantAncestryMax {
			okAnc = append(okAnc, a)
			continue
		}
		refused++
	}
	for _, f := range files {
		if f.Path == model.ObsWorkspaceDoc && judge.ObsIsSHA(f.Commit) && len(okFiles) < wantFilesMax {
			okFiles = append(okFiles, f)
			continue
		}
		refused++
	}
	return okAnc, okFiles, refused
}

// Plan 은 이번 채집이 읽을 것이다.
type Plan struct {
	TreePaths []string                // nil 이거나 비면 나무를 안 읽는다
	Ancestry  []model.ObsWantAncestry // git 으로 답할 조상 물음(이번 몫)
	Cached    []model.ObsAncestryAnswer
	Files     []model.ObsWantFile
	Refused   int
}

func answeredKey(sha, tip string) string { return sha + " " + tip }

// PlanFrom 은 상태 st 와 대상 t 로 이번 채집의 계획을 짓는다. 순수 함수다. 저장된 물음은 받은 (origin, project, 자격) 이 지금 대상과 같고
// 10분(서버의 물음 유효기간) 안일 때만 쓰고, 같은 허용 판정을 다시 지난다. 이미 답한 조상(ancestor · not-ancestor)은 git 없이 다시 싣는다.
func PlanFrom(st RepoState, t Target, now time.Time) Plan {
	var p Plan
	if st.TreePaths != nil && len(*st.TreePaths) > 0 {
		p.TreePaths = *st.TreePaths
	}
	w := st.Want
	if w == nil || w.Origin != t.Origin || w.Project != t.Project || w.CredFP != t.CredFP || now.Sub(w.At) > model.ObsWantTTL || now.Before(w.At) {
		return p
	}
	anc, files, refused := AllowWant(w.Ancestry, w.Files)
	p.Files, p.Refused = files, refused
	for _, a := range anc {
		if r, ok := st.Answered[answeredKey(a.SHA, a.TipSHA)]; ok {
			p.Cached = append(p.Cached, model.ObsAncestryAnswer{SHA: a.SHA, TipSHA: a.TipSHA, Result: r})
			continue
		}
		if len(p.Ancestry) < wantAncestryRound {
			p.Ancestry = append(p.Ancestry, a)
		}
	}
	return p
}
