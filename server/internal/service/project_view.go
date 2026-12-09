package service

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/store"
)

// 프로젝트의 표시 축(핀 · 보관)을 바꾼다. 화면 둘 - 옛 대시보드의 /actions/project-view(폼)와 서버 보드의 /ui/project-view(fetch) - 가
// 이 한 함수로 쓴다. 판정(관리자) · 읽기 · 쓰기가 한 Tx 이고, 이벤트 꼴도 하나다(web.project.view).
//
// ★ 관리자만 한다. 핀 · 보관은 프로젝트 행 하나에 걸리고 그 행은 모든 계정의 프로젝트 줄이 함께 읽는다 - 한 회원의 클릭이 남의 화면에서
// 프로젝트를 빼거나 되살린다. 핀이 보관을 풀므로 네 축을 한꺼번에 막는다(보관만 막으면 핀이 풀기의 뒷문이 된다).
//
// ★ 토글이 아니라 **명시적 값**이다(pin · unpin · archive · unarchive). 같은 키의 재전송 · 같은 단추의 두 번 클릭이 상태를 뒤집지 않는다.

// 표시 축 이름이다.
const (
	ProjectPin       = "pin"
	ProjectUnpin     = "unpin"
	ProjectArchive   = "archive"
	ProjectUnarchive = "unarchive"
)

// ProjectViewAxes 는 받는 축 전부다. 목록 밖은 거절이다 - 화이트리스트가 아니면 오타가 조용히 아무 일도 안 하는 성공이 된다.
var ProjectViewAxes = []string{ProjectPin, ProjectUnpin, ProjectArchive, ProjectUnarchive}

// ProjectViewResult 는 바꾼 뒤의 표시 축이다(같은 Tx 에서 쓴 값).
type ProjectViewResult struct {
	ID       string `json:"id"`
	Pinned   bool   `json:"pinned"`
	Archived bool   `json:"archived"`
}

// ProjectViewAxisError 는 모르는 축이다(400). 원장을 읽기 전에 난다.
type ProjectViewAxisError struct{ Axis string }

func (e *ProjectViewAxisError) Error() string {
	return fmt.Sprintf("모르는 표시 축 %q 다 - %s 넷뿐이다", clip(e.Axis, 32), strings.Join(ProjectViewAxes, " · "))
}

// projectViewAxes 는 지금 값(pinned · archived)에 축 하나를 갈아 끼운 값이다. 순수 함수다. 핀과 보관은 함께 설 수 없다 - 핀은 「줄에
// 남긴다」 이고 보관은 「줄에서 뺀다」 라, 둘 다 켜지면 화면이 둘 중 하나를 말없이 이긴다(핀을 찍으면 보관이 풀리고, 보관하면 핀이 풀린다).
func projectViewAxes(axis string, pinned, archived, now time.Time) (time.Time, time.Time) {
	switch axis {
	case ProjectPin:
		return now, time.Time{}
	case ProjectUnpin:
		return time.Time{}, archived
	case ProjectArchive:
		return time.Time{}, now
	case ProjectUnarchive:
		return pinned, time.Time{}
	}
	return pinned, archived
}

// SetProjectView 는 프로젝트 target 의 표시 축 하나를 바꾼다.
//
// ★ 관리자 판정을 쓰기 Tx 안에서 지금 주체로 잰다(store.Tx.RequireActor - Permit: auth.RequireProjectAdmin, 프로젝트 지우기와 같은 판정). 요청 때 관리자였다는 것이 쓸
// 때도 관리자라는 보장이 아니다 - 그사이 강등 · 로그아웃 · 끄기가 커밋됐으면 아무것도 안 바꾼다.
// ★ 읽기(GetProject)와 쓰기(SetProjectView)를 **같은 Tx 안**에서 한다 - store 의 SetProjectView 는 두 축을 함께 덮으므로, 따로 읽으면
// 그 사이 다른 클릭이 정한 축이 이 쓰기에 덮여 사라진다.
func (s *Service) SetProjectView(ctx context.Context, target, axis string) (ProjectViewResult, error) {
	if !slices.Contains(ProjectViewAxes, axis) {
		return ProjectViewResult{}, &ProjectViewAxisError{Axis: axis}
	}
	p := principalOf(ctx)
	var res ProjectViewResult
	err := s.st.Tx(ctx, func(t *store.Tx) error {
		// ★ 시각은 쓰기 잠금을 얻은 **뒤**에 읽는다 - 잠금을 기다리는 사이 끝난 화면 세션이 잠금 전 시각으로 RequireActor 를 지나면 안 된다
		//   (핀 · 보관 시각도 같은 값이다).
		now := s.now()
		if _, err := t.RequireActor(store.Actor{Principal: p, Permit: auth.RequireProjectAdmin}, now); err != nil {
			return err
		}
		cur, err := t.GetProject(target)
		if err != nil {
			return err
		}
		pinned, archived := projectViewAxes(axis, cur.PinnedAt, cur.ArchivedAt, now)
		if err := t.SetProjectView(cur.ID, pinned, archived); err != nil {
			return err
		}
		res = ProjectViewResult{ID: cur.ID, Pinned: !pinned.IsZero(), Archived: !archived.IsZero()}
		return nil
	})
	if err != nil {
		return ProjectViewResult{}, err
	}
	// ★ 누가 바꿨는지를 싣는다(store.ActorPayload - 다른 쓰기 이벤트와 같은 칸). 관리자가 여럿이면 축만으로는 누가 보관했는지 원장이
	//   말하지 못한다.
	s.st.LogEvent(ctx, "web.project.view", res.ID, "", store.ActorPayload(p, "", map[string]any{"axis": axis}))
	s.log.InfoContext(ctx, "프로젝트 표시 축", "project", clip(res.ID, 64), "axis", axis)
	return res, nil
}
