package api

import (
	"net/http"
	"slices"
	"strings"

	"github.com/kweiza/flightdeck/internal/auth"
)

// 서버 보드(GET / 의 index.html)가 읽는 화면 데이터 경로다 - /ui/ 아래(JudgeScreenPath 가 쿠키를 인정하고, 쓰기면 withScreenWrite 가 출처 ·
// 화면 주체를 잰다 - 접두 목록 screenPathPrefixes 하나). 셋 다 읽기만 한다(세션 · 항목 · 이벤트 0).
//
// ★ 데이터는 service 의 칸반 · 카드 상세 그대로다 - 화면이 판정을 새로 짓지 않게, 열 · 표지 · 사람 축 · 내 차례를 서버가 정해 싣는다.
// ★ 오류 분류 · 액세스 로그 · 계측은 REST 와 한 길(s.fail · writeJSON)이다 - 화면 데이터라고 다른 오류 꼴을 두지 않는다.

// 화면 데이터 경로다. 라우트 표(routes)에는 글자 그대로 적는다.
const (
	uiProjectsPath = "/ui/projects.json"
	uiBoardPath    = "/ui/board.json"
	uiItemPath     = "/ui/item.json"
)

// uiProject 는 보드 머리의 프로젝트 고르기 한 칸이다. 핀이 먼저, 보관은 접는다(표시 축 - 판정은 안 읽는다).
type uiProject struct {
	ID       string `json:"id"`
	Pinned   bool   `json:"pinned"`
	Archived bool   `json:"archived"`
}

// uiLinks 는 보드 머리의 계정 화면 링크다 - 그 화면 자신의 판정(auth.JudgeAccountScreen)으로 고른다(링크는 보이는데 누르면 거절로 갈리지 않게).
type uiLinks struct {
	Device bool `json:"device"`
	Admin  bool `json:"admin"`
}

// handleUIProjects 는 프로젝트 목록 · 보는 사람 · 계정 화면 링크를 낸다.
func (s *server) handleUIProjects(w http.ResponseWriter, r *http.Request) {
	list, err := s.st.ListProjects(r.Context())
	if err != nil {
		s.fail(w, r, err)
		return
	}
	out := make([]uiProject, 0, len(list))
	for _, p := range list {
		out = append(out, uiProject{ID: p.ID, Pinned: !p.PinnedAt.IsZero(), Archived: !p.ArchivedAt.IsZero()})
	}
	// 핀 먼저, 그다음 id 순(보관은 화면이 접는다). 순서를 화면 · 맵 순회에 맡기지 않는다.
	slices.SortStableFunc(out, func(a, b uiProject) int {
		if a.Pinned != b.Pinned {
			if a.Pinned {
				return -1
			}
			return 1
		}
		return strings.Compare(a.ID, b.ID)
	})
	p := principal(r)
	_, viewer, err := s.svc.BoardViewer(r.Context())
	if err != nil {
		s.fail(w, r, err)
		return
	}
	s.writeJSON(w, r, http.StatusOK, map[string]any{
		"projects": out,
		"viewer":   viewer,
		"links": uiLinks{Device: auth.JudgeAccountScreen(p, auth.NeedAccount).OK,
			Admin: auth.JudgeAccountScreen(p, auth.NeedAdmin).OK},
	})
}

// handleUIBoard 는 칸반 한 장이다(?project=<id>&done=<끝남 장 수>).
func (s *server) handleUIBoard(w http.ResponseWriter, r *http.Request) {
	project, ok := s.requireQuery(w, r, "project", "어느 프로젝트의 칸반인지 없이는 좌표가 없다.")
	if !ok {
		return
	}
	done, err := queryInt(r, "done", 0)
	if err != nil {
		s.writeError(w, r, badRequest("bad_done", "done 이 정수가 아니다", "예: done=30"))
		return
	}
	view, err := s.svc.Kanban(r.Context(), project, done)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	s.writeJSON(w, r, http.StatusOK, view)
}

// handleUIItem 은 카드 상세다(?project=<id>&id=<항목 id> - 항목 id 에 / 가 들 수 있어 경로가 아니라 질의로 받는다).
func (s *server) handleUIItem(w http.ResponseWriter, r *http.Request) {
	project, ok := s.requireQuery(w, r, "project", "어느 프로젝트의 카드인지 없이는 좌표가 없다.")
	if !ok {
		return
	}
	id, ok := s.requireQuery(w, r, "id", "읽을 카드 id 를 줘라.")
	if !ok {
		return
	}
	view, err := s.svc.KanbanItem(r.Context(), project, id)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	s.writeJSON(w, r, http.StatusOK, view)
}
