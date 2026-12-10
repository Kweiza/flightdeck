package web

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/nulesc"
	"github.com/kweiza/flightdeck/internal/service"
	"github.com/kweiza/flightdeck/internal/store"
)

// 화면 폼 쓰기는 하나만 남았다 - 관리 화면의 프로젝트 핀 · 보관(POST /actions/project-view). 옛 대시보드의 회수 둘 · 폐기 하나는 서버
// 보드의 화면 쓰기(/ui/reclaim · /ui/lane-release · /ui/drop - api)로 옮겼다: 같은 서비스(Reclaim · ReleaseLane · DropItem)가 화면이
// 본 상태 대조 · 업무 트랜잭션 멱등까지 진다.

// ActionVerdict 는 폼 쓰기 요청의 판정이다. **불리언이 아니라 사유를 담는다** —
// 사유가 없으면 "축이 비었다"와 "그런 프로젝트가 없다"가 같은 실패로 접힌다.
type ActionVerdict struct {
	OK     bool
	Reason string // 항상 채운다
}

// checkInput 은 폼 값 in(구조체를 가리키는 포인터)에 쓰기 길의 입력 규칙을 건다 - api 의 요청 풀기와 같은 nulesc.Fields 다(이름
// 칸의 NUL, 어느 칸이든 깨진 UTF-8 은 거절). 값은 바꾸지 않는다. 거절이면 그 자리에서 응답하고 false 다.
func (h *handler) checkInput(w http.ResponseWriter, r *http.Request, route string, in any) bool {
	err := nulesc.Fields(in)
	var refused *nulesc.Refusal
	switch {
	case errors.As(err, &refused) && errors.Is(err, nulesc.ErrUTF8):
		http.Error(w, fmt.Sprintf("폼 칸 %s 이 올바른 UTF-8 이 아니다.\n뒤로 가서 고쳐 다시 보내라.", refused.Pointer), http.StatusBadRequest)
		return false
	case refused != nil:
		http.Error(w, fmt.Sprintf("폼 칸 %s 에 NUL(U+0000)이 있다 - 이름 칸의 NUL 은 받지 않는다(사유 같은 자유 글의 NUL 은 \\x00 "+
			"표기로 담긴다).\n뒤로 가서 고쳐 다시 보내라.", refused.Pointer), http.StatusBadRequest)
		return false
	case err != nil:
		h.log.ErrorContext(r.Context(), "폼 값에 입력 규칙을 걸지 못했다", "route", route, "error", err.Error())
		http.Error(w, "폼을 읽지 못했다. 서버 로그의 원인 전문을 보라.", http.StatusInternalServerError)
		return false
	}
	return true
}

// seeOther 는 303 과 함께 **상대 참조**를 Location 에 싣는다.
//
// ★ **http.Redirect 를 안 쓴다.** 그 함수는 상대 URL 을 받아도 요청 경로 기준으로
// 절대화해서 내보낸다(net/http server.go 의 olddir+url → path.Clean). 이 자리에는
// `"../?"` 라고 쓰여 있었는데 실제로 나간 값은 `"/?"` 였고, 아래 back() 의 옛 주석이
// "하위 경로에 마운트돼도 성립한다"고 적어 그 사실을 가렸다. 소스의 상대경로는
// 그 함수를 지나며 사라진다.
func (h *handler) seeOther(w http.ResponseWriter, r *http.Request, to string) {
	w.Header().Set("Location", judge.RelativeFrom(r.URL, to))
	w.WriteHeader(http.StatusSeeOther)
}

// ─────────────────────────────────────────────────────────────────────────────
// 표시 축 — 핀·보관
//
// ★ 이 축이 사유를 안 받는 근거: 사유가 필수인 셋은 전부 **남의 일을 뺏거나 되돌릴 수
// 없는** 것이다. 핀과 보관은 둘 다 아니다 — 내 판이고 클릭 하나로 돌아온다. 요구하면
// 원장에 의미 없는 문자열만 쌓이고 화면에는 프로젝트마다 입력칸이 붙는다.
// ─────────────────────────────────────────────────────────────────────────────

// ProjectViewInput 은 표시 축 폼에서 온 것 전부다.
type ProjectViewInput struct {
	Project string // 눌렀을 때 보고 있던 프로젝트. 돌아갈 자리다
	Target  string // 축을 바꿀 프로젝트
	Axis    string // pin · unpin · archive · unarchive
}

// ParseProjectAxis 는 버튼 값 "pin:<id>" 를 축과 대상으로 가른다. 순수 함수다.
//
// ★ 토글("이 프로젝트를 뒤집어라")이 아니라 **명시적 값**인 이유는 멱등이다. 화면 쓰기는
// 렌더 시각 키로 멱등을 걸고 있는데, 토글이면 같은 키의 재전송이 상태를 뒤집어 그 멱등이
// 거짓말이 된다. pin 을 두 번 보내면 두 번 다 핀이다.
//
// ★ 첫 콜론에서만 가른다 — 프로젝트 id 는 [A-Za-z0-9._/-] 이라 콜론이 없어야 정상이지만,
// 여기서 뒤를 통째로 대상으로 두면 이상한 id 가 "없는 프로젝트"로 정확히 거절된다.
// 뒤에서 또 자르면 엉뚱한 프로젝트에 맞을 수 있다.
func ParseProjectAxis(raw string) (axis, target string) {
	a, t, ok := strings.Cut(strings.TrimSpace(raw), ":")
	if !ok || a == "" || t == "" {
		return "", ""
	}
	return a, t
}

// JudgeProjectView 는 표시 축 요청이 성립하는지 판정한다. 순수 함수다.
// known 은 등록된 프로젝트 id 전부다.
func JudgeProjectView(in ProjectViewInput, known []string) ActionVerdict {
	if strings.TrimSpace(in.Project) == "" {
		return ActionVerdict{Reason: "돌아갈 프로젝트가 비었다 — 폼의 project 필드가 안 왔다"}
	}
	if strings.TrimSpace(in.Axis) == "" {
		return ActionVerdict{Reason: "축이 비었다 — 버튼 값이 pin:<id> 꼴이어야 한다"}
	}
	if !slices.Contains(service.ProjectViewAxes, in.Axis) { // 목록은 쓰기 서비스의 것 하나다
		return ActionVerdict{Reason: fmt.Sprintf("모르는 축 %q — pin·unpin·archive·unarchive 넷뿐이다",
			Clip(in.Axis, 32))}
	}
	if strings.TrimSpace(in.Target) == "" {
		return ActionVerdict{Reason: "대상 프로젝트가 비었다"}
	}
	for _, k := range known {
		if k == in.Target {
			return ActionVerdict{OK: true, Reason: "등록된 프로젝트다"}
		}
	}
	return ActionVerdict{Reason: fmt.Sprintf("프로젝트 %q 가 등록돼 있지 않다", Clip(in.Target, 64))}
}

// projectView 는 표시 축을 바꾼다.
//
// ★ 관리자만 한다. 핀 · 보관은 프로젝트 행 하나에 걸리고 그 행은 모든 계정의 프로젝트 줄이 함께 읽는다 - 한 회원의 클릭이 남의
// 화면에서 프로젝트를 빼거나 되살린다. 핀이 보관을 풀므로 네 축을 한꺼번에 막는다(보관만 막으면 핀이 풀기의 뒷문이 된다).
// 판정은 API 의 프로젝트 지우기와 같은 한 판정(auth.JudgeProjectAdmin - 관리자의 브라우저 로그인만)이고, 폼을 읽기 전이다. 거절 문구는
// 그 판정의 사유다(관리자가 아님 · 기기 토큰 · 계정 없는 공용 토큰은 처방이 다르다).
func (h *handler) projectView(w http.ResponseWriter, r *http.Request) {
	principal, _ := auth.FromContext(r.Context())
	if v := auth.JudgeProjectAdmin(principal); !v.OK {
		http.Error(w, "핀 · 보관을 못 바꾼다: "+v.Reason, http.StatusForbidden)
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, "폼을 읽지 못했다: "+Clip(err.Error(), 200), http.StatusBadRequest)
		return
	}
	axis, target := ParseProjectAxis(r.PostFormValue("axis"))
	in := ProjectViewInput{
		Project: strings.TrimSpace(r.PostFormValue("project")),
		Target:  target,
		Axis:    axis,
	}
	if !h.checkInput(w, r, "POST /actions/project-view", &in) {
		return
	}

	ctx := r.Context()
	st := h.svc.Store()
	projects, err := st.ListProjects(ctx)
	if err != nil {
		h.log.ErrorContext(ctx, "프로젝트 목록 조회 실패",
			"route", "POST /actions/project-view", "error", err.Error())
		http.Error(w, "프로젝트 목록을 읽지 못했다. 잠시 뒤 다시 하라.", http.StatusInternalServerError)
		return
	}
	known := make([]string, 0, len(projects))
	for _, p := range projects {
		known = append(known, p.ID)
	}
	if v := JudgeProjectView(in, known); !v.OK {
		http.Error(w, fmt.Sprintf("표시 축 거절: %s\n대상: %s\n뒤로 가서 다시 하라.",
			v.Reason, Clip(in.Target, 64)), http.StatusBadRequest)
		return
	}

	// 판정(관리자 - 쓰기 Tx 안에서 지금 주체로) · 읽기 · 쓰기 · 이벤트는 서비스 한 함수다(service.SetProjectView). 서버 보드의
	// /ui/project-view 도 같은 함수를 부른다 - 두 화면이 따로 Tx 를 짓지 않는다.
	if _, err := h.svc.SetProjectView(ctx, in.Target, in.Axis); err != nil {
		// ★ "없는 대상"과 "서버 결함"은 처방이 다르다. JudgeProjectView 가 이미 known 목록으로 존재를 확인했으므로
		// 여기서 나는 NotFound 는 그 확인과 이 Tx 사이에 프로젝트가 지워진 경합뿐이다. 클라이언트가 들고 있던 목록이 낡았다는 뜻이라
		// 400 이 맞다 — 서버 결함이 아니다.
		// 판정 거절은 그 사유를 그대로 싣는다(강등 · 기기 토큰 · 공용 토큰은 처방이 다르다). 로그인이 끝났으면 그 사실이다.
		var refused *auth.ScreenRefusedError
		if errors.As(err, &refused) {
			http.Error(w, "핀 · 보관을 못 바꾼다: "+refused.Verdict.Reason, http.StatusForbidden)
			return
		}
		if errors.Is(err, auth.ErrActorGone) {
			http.Error(w, "핀 · 보관을 못 바꾼다: "+auth.ErrActorGone.Error(), http.StatusForbidden)
			return
		}
		var nf *store.NotFoundError
		if errors.As(err, &nf) {
			h.log.ErrorContext(ctx, "프로젝트 조회 실패",
				"route", "POST /actions/project-view", "project", Clip(in.Target, 64), "error", err.Error())
			http.Error(w, "프로젝트를 읽지 못했다: "+Clip(err.Error(), 200), http.StatusBadRequest)
			return
		}
		h.log.ErrorContext(ctx, "표시 축 갱신 실패",
			"route", "POST /actions/project-view", "project", Clip(in.Target, 64), "error", err.Error())
		http.Error(w, "표시 축을 바꾸지 못했다.", http.StatusInternalServerError)
		return
	}

	h.seeOther(w, r, ProjectViewReturn(r.PostFormValue("back"), in))
}

// ProjectViewReturn 은 표시 축 쓰기가 성공한 뒤 돌아갈 자리다(뿌리 기준 절대경로 - 깊이는 seeOther 가 센다). 순수 함수다.
//
// ★ back 이 정확히 "admin" 일 때만 관리 화면(/admin)이고, 그 밖의 값은 전부 서버 보드(/)다. 폼 값을 목적지로 쓰지 않는다 - 쓰면
// 링크 하나로 남의 사이트로 보내는 열린 리다이렉트가 된다. 갈래를 늘릴 때는 이 한 자리에 이름을 더한다.
//
// ★ 관리 화면에는 notice 코드로 축 이름 자체(pin/unpin/archive/unarchive)와 대상(item)을 싣는다 - 관리 화면이 그 둘로 문장을 짓는다.
// 관리 화면에는 보던 프로젝트가 없어 project 를 안 싣는다. 보드에는 보던 프로젝트만 싣는다(보드는 알림 코드를 읽지 않는다).
func ProjectViewReturn(back string, in ProjectViewInput) string {
	q := url.Values{}
	if back == "admin" {
		q.Set("notice", in.Axis)
		q.Set("item", in.Target)
		return "/admin?" + q.Encode()
	}
	q.Set("project", in.Project)
	return "/?" + q.Encode()
}

// Clip 은 응답 · 로그에 실을 외부 문자열을 자르고 제어문자를 걷어낸다. 순수 함수다.
func Clip(s string, n int) string {
	s = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return ' '
		}
		return r
	}, s)
	s = strings.TrimSpace(s)
	rs := []rune(s)
	if len(rs) <= n {
		return s
	}
	return string(rs[:n]) + "…"
}
