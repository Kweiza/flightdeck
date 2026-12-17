package api

import (
	"net/http"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/store"
)

// 보드 · REST 읽기의 열람 관문이다(스펙 4.6.2 「판정은 CanView(주체, 프로젝트) 한 함수」 · DESIGN 「서버 보드」의 열람 범위).
//
// ★ 원장 내용을 내는 GET 은 모두 이 파일의 둘 중 하나를 지난다: 읽기 전에 그 프로젝트를 재는 viewableAs(viewable · viewQuery 가 그것을
// 부른다)와, 여러 프로젝트를 걸친 줄을 거르는 visibleOnly. 판정 자체는 auth.CanView 하나이고 이 둘만 그것을 부른다 - 프로젝트별 열람이
// 생기면 그 한 함수가 바뀌고 표면은 그대로다. TestReadRoutesPassViewGate 가 라우트 표의 GET 마다 이 관문에 닿는지(결과를 버리지 않는지)를
// 호출 그래프로 재고, 원장 내용을 안 내는 GET(계정 · 기기 자기 몫 · 세션 이전 화면 · 운영 지표 · 첨부 판정)은 사유와 함께 표에 적는다.
//
// ★ 거절은 「없음」과 같은 404 다(프로젝트면 store.NotFoundError 의 프로젝트 - 없는 프로젝트를 물은 답과 같은 글). 볼 수 없는 프로젝트가
// 있는지를 거절의 꼴로 알리지 않는다.

// viewable 은 주체가 프로젝트 project 를 볼 수 있으면 참이고, 아니면 「그 프로젝트가 없다」 404 를 쓰고 거짓이다. project 가 빈 글이면
// 프로젝트를 고르지 않은 읽기(여러 프로젝트를 걸친 목록의 입구)다 - 그때 거절은 좌표 없는 404 다.
func (s *server) viewable(w http.ResponseWriter, r *http.Request, project string) bool {
	return s.viewableAs(w, r, project, projectNotFound(project))
}

// viewableAs 는 viewable 의 본체다: 거절이면 missing(그 대상의 「없음」)으로 답한다. 읽은 뒤에야 프로젝트를 아는 대상(id 로 찾은 세션 ·
// 알림)은 그 대상의 없음으로 답한다 - 볼 수 없는 것과 없는 것을 같은 글로 낸다.
func (s *server) viewableAs(w http.ResponseWriter, r *http.Request, project string, missing error) bool {
	if auth.CanView(principal(r), project) {
		return true
	}
	s.fail(w, r, missing)
	return false
}

// viewQuery 는 질의 인자 project(필수)를 읽고 열람 관문을 지난다. 없으면 400 missing_project(why 가 처방), 볼 수 없으면 404 다.
func (s *server) viewQuery(w http.ResponseWriter, r *http.Request, why string) (string, bool) {
	project, ok := s.requireQuery(w, r, "project", why)
	if !ok || !s.viewable(w, r, project) {
		return "", false
	}
	return project, true
}

// visibleOnly 는 rows 에서 주체가 볼 수 있는 프로젝트(projectOf)의 줄만 남긴다(순서 그대로, 새 조각). 여러 프로젝트를 걸친 목록
// (프로젝트 목록 · 전 프로젝트 판단 검색 · 옛 대화 몫 물음 수)이 이것으로 거른다.
func visibleOnly[T any](r *http.Request, rows []T, projectOf func(T) string) []T {
	p := principal(r)
	out := make([]T, 0, len(rows))
	for _, row := range rows {
		if auth.CanView(p, projectOf(row)) {
			out = append(out, row)
		}
	}
	return out
}

// projectNotFound 는 프로젝트 project 의 「없음」이다(빈 글이면 좌표 없는 없음).
func projectNotFound(project string) error {
	if project == "" {
		return store.ErrNotFound
	}
	return &store.NotFoundError{Kind: store.NFProject, ID: project}
}
