package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/runview"
	"github.com/kweiza/flightdeck/internal/store"
)

// 작업자 run 표시 표면이다(시작 · 끝 보고, 프로젝트의 run 요약).
//
// ★ 업무 사슬과 자원을 나눠 쓰지 않는다. 미들웨어 사슬에서 업무 한도(withRateLimit) **앞에서** 갈라져(withDisplay) 표시 전용 사슬로만 간다:
//   전송 관문(앞에서 이미 지남) → 표시 한도(displayLim, 업무 lim 과 다른 버킷) → 표시 인증(표시 원장 풀 위 auth.Gate) → 처리기.
//   업무 한도 · 업무 인증 · 자격증명 본 시각(NoteSeen) · 기기 맥박(noteHeard) · 멱등 · 고리 · 접근 로그를 지나지 않는다. 그래서 표시 보고가
//   몰려도 업무 요청의 한도 몫 · 연결 · 응답이 바뀌지 않고, 표시 원장이 없거나 죽어도 업무 경로는 이 파일을 거치지 않는다.
// ★ 시작 · 끝 보고는 기기 토큰 주체만이다(기계 · 계정은 주체에서). 읽기와 시작은 업무 읽기와 같은 열람 관문(viewable · viewQuery -
//   auth.CanView)을 지나고, 걸러지면 없는 프로젝트와 같은 404 다.

// DisplayStore 는 표시 표면이 쓰는 원장이다(store.Display 가 만족한다). 표시 인증도 이것으로 묻는다.
type DisplayStore interface {
	auth.Directory
	RunStart(ctx context.Context, in store.RunStart) ([]store.RunCardResult, error)
	RunEnd(ctx context.Context, in store.RunEnd) (int64, error)
	RunsOf(ctx context.Context, project string) ([]store.Run, error)
}

var _ DisplayStore = (*store.Display)(nil)

// 표시 경로다.
const (
	RunsStartPath = "/api/v1/runs/start"
	RunsEndPath   = "/api/v1/runs/end"
	RunsPath      = "/api/v1/runs"
	UIRunsPath    = "/ui/runs.json"
)

// displayRatePerMinute 는 표시 한도의 기본값(원격 주소당 분당)이다. 업무 한도(기본 꺼짐)와 따로 늘 켜 둔다 - 표시는 버려도 되는 보고라
// 넘으면 429 로 버린다.
const displayRatePerMinute = 240

// displayBodyMax 는 표시 보고 본문의 상한이다.
const displayBodyMax = 16 << 10

// displayRoutes 는 표시 표면의 경로 표다: (메서드 경로) → 처리기. 표시 경로를 아는 자리는 이 한 함수다 - 갈래 판정(JudgeDisplayPath)과
// 처리(serveDisplay)가 이 표를 읽고, 열람 관문 감사(view_test)가 routes() 와 이 표를 합쳐 GET 마다 관문에 닿는지 잰다(mux 밖이라 routes()
// 만 읽으면 이 경로들을 못 본다). 무늬는 글자 그대로 적는다 - 감사가 호출 그래프에서 글자와 처리기 이름을 읽는다.
func (s *server) displayRoutes(add func(pattern string, h http.HandlerFunc)) {
	add("POST /api/v1/runs/start", s.displayStart)
	add("POST /api/v1/runs/end", s.displayEnd)
	add("GET /api/v1/runs", s.displayRuns)
	add("GET /ui/runs.json", s.displayRuns)
}

// displayPatterns 는 표시 경로 표의 무늬 모음이다(displayRoutes 에서 짓는다 - 처리기는 부르지 않고 이름만 묶으므로 빈 server 로 된다).
var displayPatterns = func() map[string]bool {
	out := map[string]bool{}
	(*server)(nil).displayRoutes(func(p string, _ http.HandlerFunc) { out[p] = true })
	return out
}()

// JudgeDisplayPath 는 이 요청이 표시 표면인가다. 순수 함수다. 메서드까지 정확히 본다(표의 무늬와 글자 그대로) - 다른 메서드 · 이웃 경로는
// 업무 사슬로 가서 업무의 404 · 405 를 받는다.
func JudgeDisplayPath(method, path string) bool {
	return displayPatterns[method+" "+path]
}

// displaySurface 는 표시 표면의 상태다(서버마다 한 벌). store 가 nil 이면 표시가 꺼져 있다(503 display_unavailable).
type displaySurface struct {
	store DisplayStore
	gate  auth.Authenticator
	lim   *limiter
}

// newDisplaySurface 는 표시 표면을 짓는다. 인증은 업무 판정기(Options.Authenticator)를 그대로 쓰지 않고 표시 원장으로 같은 판정기를 새로
// 짓는다 - 주입된 판정기가 있으면(시험 · 다른 인증) 그것을 쓴다(그 판정기가 업무 풀을 쓰는지는 조립의 몫이다).
func newDisplaySurface(opt Options) displaySurface {
	rate := opt.DisplayRatePerMinute
	if rate == 0 {
		rate = displayRatePerMinute
	}
	d := displaySurface{store: opt.Display, lim: newLimiter(rate, 0, opt.Clock).withMax(10000)}
	switch {
	case opt.Authenticator != nil:
		d.gate = opt.Authenticator
	case opt.Display != nil:
		d.gate = auth.NewGate(opt.AuthMode, opt.Token, opt.Display, opt.Clock)
	}
	return d
}

// withDisplay 는 표시 경로를 업무 사슬 앞에서 가른다(파일 머리의 ★).
func (s *server) withDisplay(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !JudgeDisplayPath(r.Method, r.URL.Path) {
			next.ServeHTTP(w, r)
			return
		}
		s.serveDisplay(w, r)
	})
}

// serveDisplay 는 표시 사슬이다: 표시 한도 → 표시 원장 있음 → 표시 인증 → 처리기.
func (s *server) serveDisplay(w http.ResponseWriter, r *http.Request) {
	// 표시 사슬은 업무의 withRecover 안쪽을 지나지 않으므로 제 패닉을 스스로 거둔다(그 요청만 500).
	defer func() {
		if v := recover(); v != nil {
			s.log.ErrorContext(r.Context(), "작업자 run 표시가 패닉으로 멈췄다(업무와 무관)", "error", clip(fmt.Sprint(v), 200))
			s.writeError(w, r, Classified{Status: http.StatusInternalServerError, Code: "display_failed", Message: "작업자 run 표시가 멈췄다", Internal: true})
		}
	}()
	d := s.disp
	if !d.lim.allow(requesterKey(r, s.opt.TLS)) { // 업무 한도처럼 원격 주소로 지으면 프록시 뒤 기기 전부가 한 버킷을 나눈다
		s.writeError(w, r, Classified{Status: http.StatusTooManyRequests, Code: "display_rate_limited",
			Message: "표시 보고 한도를 넘었다", Guidance: "표시 보고는 버려도 된다 - 업무 요청의 한도와는 따로다.", RetryAfter: 30})
		return
	}
	if d.store == nil || d.gate == nil {
		s.writeError(w, r, Classified{Status: http.StatusServiceUnavailable, Code: "display_unavailable",
			Message: "이 서버는 작업자 run 표시를 싣지 않는다(표시 원장이 꺼져 있다)", Guidance: "업무는 그대로다 - 표시만 없다."})
		return
	}
	dec := d.gate.Authenticate(r.Context(), authRequest(r))
	if !dec.OK {
		status, code := http.StatusUnauthorized, "unauthorized"
		if dec.Unavailable {
			status, code = http.StatusServiceUnavailable, "auth_unavailable"
		} else if dec.Code != "" {
			code = dec.Code
		}
		s.writeError(w, r, Classified{Status: status, Code: code, Message: dec.Reason})
		return
	}
	// 주체를 업무 사슬과 같은 자리(요청 문맥)에 싣는다 - 처리기가 업무와 같은 열람 관문(viewable · viewQuery)을 지난다.
	r = r.WithContext(auth.WithPrincipal(r.Context(), dec.Principal))
	key := r.Method + " " + r.URL.Path
	s.displayRoutes(func(p string, h http.HandlerFunc) {
		if p == key {
			h(w, r)
		}
	})
}

// on 은 표시 표면이 배선됐는가다(표시 원장 · 인증이 있다). healthz 의 worker_runs 표지가 이것이다 - 클라이언트는 이 표지를 본 서버에만
// 표시 보고를 보낸다(옛 서버는 없는 경로에도 업무 한도 · 인증을 먼저 태우므로, 모르는 서버에 보내면 표시가 업무 몫을 먹는다).
func (d displaySurface) on() bool { return d.store != nil && d.gate != nil }

// displayBad 는 표시 보고의 꼴 거절이다(쓰기 0).
func displayBad(why string) Classified {
	return Classified{Status: http.StatusBadRequest, Code: "run_bad_request", Message: why,
		Guidance: "시작: tool_use_id · session_cc · project · items, 끝: tool_use_id · agent_id(선택). fd 의 worker-run 훅이 짓는다."}
}

// displayDevice 는 보고를 적을 수 있는 주체와 그 주체다 - 기기 토큰만(기계 · 계정이 주체에서 온다).
func (s *server) displayDevice(w http.ResponseWriter, r *http.Request) (auth.Principal, bool) {
	p := principal(r)
	if p.Kind == auth.KindDevice && p.MachineID != "" && p.AccountID != "" {
		return p, true
	}
	s.writeError(w, r, Classified{Status: http.StatusForbidden, Code: "run_forbidden",
		Message: "작업자 run 보고는 기기 토큰으로만 적는다", Guidance: "fd login 으로 받은 기기 토큰으로 보낸다."})
	return p, false
}

// decodeDisplay 는 표시 보고 본문을 읽는다(상한 · 모르는 칸 거절).
func decodeDisplay(r *http.Request, v any) error {
	dec := json.NewDecoder(io.LimitReader(r.Body, displayBodyMax+1))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return errors.New("본문이 꼴 밖의 JSON 이다")
	}
	return nil
}

// displayFail 은 표시 원장 실패다 - 그 요청만 503 이다(업무는 모른다).
func (s *server) displayFail(w http.ResponseWriter, r *http.Request, err error) {
	s.log.WarnContext(r.Context(), "작업자 run 표시 실패(업무와 무관)", "error", err.Error())
	s.writeError(w, r, Classified{Status: http.StatusServiceUnavailable, Code: "display_failed",
		Message: "작업자 run 표시를 적거나 읽지 못했다", Guidance: "표시만의 실패다 - 업무는 그대로다.", RetryAfter: 30})
}

func (s *server) displayStart(w http.ResponseWriter, r *http.Request) {
	p, ok := s.displayDevice(w, r)
	if !ok {
		return
	}
	var in runview.StartInput
	if err := decodeDisplay(r, &in); err != nil {
		s.writeError(w, r, displayBad(err.Error()))
		return
	}
	if why := runview.CheckStart(in); why != "" {
		s.writeError(w, r, displayBad(why))
		return
	}
	// 볼 수 없는 프로젝트는 없는 프로젝트와 같은 404 다 - 카드마다의 started · unknown 이 남의 프로젝트의 카드 있음을 알리지 않는다.
	if !s.viewable(w, r, in.Project) {
		return
	}
	res, err := s.disp.store.RunStart(r.Context(), store.RunStart{Machine: p.MachineID, Account: p.AccountID,
		ToolUse: in.ToolUse, CC: in.CC, Project: in.Project, Items: in.Items, Now: s.now()})
	if err != nil {
		s.displayFail(w, r, err)
		return
	}
	s.writeJSON(w, r, http.StatusOK, map[string]any{"cards": res})
}

func (s *server) displayEnd(w http.ResponseWriter, r *http.Request) {
	p, ok := s.displayDevice(w, r)
	if !ok {
		return
	}
	var in runview.EndInput
	if err := decodeDisplay(r, &in); err != nil {
		s.writeError(w, r, displayBad(err.Error()))
		return
	}
	if why := runview.CheckEnd(in); why != "" {
		s.writeError(w, r, displayBad(why))
		return
	}
	n, err := s.disp.store.RunEnd(r.Context(), store.RunEnd{Machine: p.MachineID, ToolUse: in.ToolUse, AgentID: in.AgentID, Now: s.now()})
	if err != nil {
		s.displayFail(w, r, err)
		return
	}
	s.writeJSON(w, r, http.StatusOK, map[string]any{"ended": n})
}

func (s *server) displayRuns(w http.ResponseWriter, r *http.Request) {
	project, ok := s.viewQuery(w, r, "어느 프로젝트의 작업자 run 인지 project 로 고른다")
	if !ok {
		return
	}
	if len(project) > 200 {
		s.writeError(w, r, displayBad("project 가 너무 길다"))
		return
	}
	runs, err := s.disp.store.RunsOf(r.Context(), project)
	if err != nil {
		s.displayFail(w, r, err)
		return
	}
	s.writeJSON(w, r, http.StatusOK, runview.ViewOf(project, runs, s.now()))
}
