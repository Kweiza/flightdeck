package web

import (
	"bytes"
	"embed"
	"html/template"
	"log/slog"
	"net/http"
	"net/url"
	"strings"

	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/lang"
	"github.com/kweiza/flightdeck/internal/service"
)

//go:embed *.gohtml assets/board/index.html assets/board/img/*.png assets/board/font/*.woff2 assets/board/font/OFL.txt
var files embed.FS

// handler 는 서버 보드 · 계정 화면 한 벌이다.
type handler struct {
	svc  *service.Service
	log  *slog.Logger
	mux  *http.ServeMux
	lang lang.Lang
	// plaintext 는 화면이 「평문 전송 중」을 알리는가다(WithPlaintextNotice). 보드 문서와 계정 화면 템플릿이 이 값으로
	// 그 벌을 고른다(transportFuncs).
	plaintext bool
	// boardDoc 은 보드 페이지(GET /) 한 벌이다 - 언어(lang)가 정해진 뒤 New 가 한 번 짓는다(board.go).
	boardDoc boardDoc
}

// Option 은 선택 설정이다.
type Option func(*handler)

// WithLogger 는 로거를 바꾼다. nil 은 무시한다.
func WithLogger(l *slog.Logger) Option {
	return func(h *handler) {
		if l != nil {
			h.log = l
		}
	}
}

// WithLang 은 화면 언어를 바꾼다(FD_LANG). 한국어가 기본이다.
//
// ★ 템플릿을 언어별로 두 벌 만들지 않는다 — 두 벌은 반드시 표류한다. 렌더가 끝난 문서의
// 텍스트 노드와 보이는 속성만 옮긴다(internal/lang). 표에 없는 문장은 한국어로 남는다.
func WithLang(l lang.Lang) Option {
	return func(h *handler) { h.lang = l }
}

// WithPlaintextNotice 는 화면이 「평문 전송 중」을 알리게 한다(on). 켜면 보드 머리 표지 · 계정 화면 띠 · 비밀을 넣는 자리(암호 칸 · 토큰
// 칸 · 기기 승인 · 초대 · 재설정 링크)의 문장을 그린다. 켤지는 이 패키지가 아니라 배선이 전송 정책으로 정한다 - 판정은
// auth.PlaintextOnScreens 하나고, 이 패키지는 전송 정책을 모른다.
//
// ★ 배선(cmd/fd/serve.go 의 serveScreenOptions)이 보드(New)와 계정 화면(Screens)에 **같은 한 벌**을 넘긴다. 이 옵션이 빠지면 화면은
// 띠 없이 멀쩡히 뜬다(조용한 실패) - 그 자리를 배선 시험이 잰다.
func WithPlaintextNotice(on bool) Option {
	return func(h *handler) { h.plaintext = on }
}

// Handler 는 서버 보드와 관리 화면의 폼 쓰기를 낸다.
//
// 라우트는 여섯이다: GET / (서버 보드 - board.go, 칸반 · 진행 · 결정 · 갈래 · 카드 상세 · 화면 쓰기는 api 의 /ui/*) · GET /ui/img/{name}
// (보드 그림 - 대시보드 타일 · 빈 상태, board.go 의 serveImage) · GET /ui/font/{name} (보드 글꼴, board.go 의 serveFont) · GET /dashboard (옛 진행 · 레인 한 장의 주소 - 보드의 진행 화면으로 넘긴다) ·
// GET /index.html (걷은 로컬 Python 보드의 책갈피 - 보드로 넘긴다) · GET /projects/{key}/subprojects (갈래 관리 화면 주소 - 보드의 갈래
// 화면으로 넘긴다) · POST actions/project-view (관리 화면의 핀 · 보관 폼).
func Handler(svc *service.Service) http.Handler { return New(svc) }

// New 는 옵션을 받는 생성자다.
func New(svc *service.Service, opts ...Option) http.Handler {
	h := newHandler(svc, opts)
	h.mux = http.NewServeMux()
	h.boardDoc = newBoardDoc(h.lang, h.plaintext)
	h.mux.HandleFunc("GET /{$}", h.board)
	// 화면 경로(/ui/)라 api 사슬의 화면 머리 · 쿠키 판정을 탄다 - api 에 안 걸린 /ui/ 요청이 Fallback 으로 여기 온다.
	h.mux.HandleFunc("GET /ui/img/{name}", h.serveImage)
	h.mux.HandleFunc("GET /ui/font/{name}", h.serveFont)
	// 글자는 screen.DashboardPath 와 같다 - 라우트 감사가 리터럴만 읽는다.
	h.mux.HandleFunc("GET /dashboard", h.dashboardMoved)
	// 글자는 screen.BoardBookmarkPath 와 같다 - 라우트 감사가 리터럴만 읽는다.
	h.mux.HandleFunc("GET /index.html", h.indexMoved)
	// 글자는 screen.SubprojectsPath 의 꼴과 같다 - 라우트 감사가 리터럴만 읽는다.
	h.mux.HandleFunc("GET /projects/{key}/subprojects", h.subprojectsMoved)
	// 글자는 screen.ProjectViewPath 와 같다 - 라우트 감사가 리터럴만 읽으므로 여기는 글자를 적고, 이 꾸러미의 시험이 그 상수로 이 라우트를 친다.
	h.mux.HandleFunc("POST /actions/project-view", h.projectView)
	h.mux.HandleFunc("/", h.notFound)
	return h
}

// newHandler 는 기본값에 옵션을 입힌 설정 한 벌이다. 보드(New)와 계정 화면
// (Screens)이 **같은 옵션을 같은 자리에서** 읽는다 — 언어·로거를 화면마다 따로 받으면
// 한쪽만 영어가 되는 표류가 생긴다(로그인 화면이 FD_LANG 을 못 받던 것이 그 모양이었다).
func newHandler(svc *service.Service, opts []Option) *handler {
	h := &handler{
		svc: svc,
		// ★ service.name 을 여기서 덧칠하지 않는다 — 그 필드는 프로세스 진입점 하나가 건다.
		//   라이브러리가 각자 덧칠하면 JSON 한 줄에 같은 키가 두 번 들어가고,
		//   중복 키의 처리는 파서마다 다르다.
		log: slog.Default(),
	}
	for _, o := range opts {
		o(h)
	}
	return h
}

func (h *handler) ServeHTTP(w http.ResponseWriter, r *http.Request) { h.mux.ServeHTTP(w, r) }

func (h *handler) notFound(w http.ResponseWriter, r *http.Request) {
	// 4xx 는 로그 의무가 없다(경로 오타 한 번에 로그가 증폭된다).
	//
	// ★ **요청 경로를 본문에 되비추지 않는다.** 같은 서버의 api 쪽 404(handleUnmatched)가
	//   그 규율로 서 있는데 여기만 반대면, 그 비대칭 자체가 결함의 신호다 —
	//   지금은 text/plain + nosniff 라 XSS 가 아니지만, 이 응답이 한 번 HTML 로 바뀌거나
	//   누가 이 문자열을 다른 표면으로 옮기는 날 그 자리가 반사형 노출 통로가 된다.
	//   그리고 "어느 경로였나"는 소비자가 이미 안다 — 자기가 친 것이다.
	http.Error(w, "flightdeck 화면에 그런 경로가 없다.\n보드는 / 다(진행 · 레인은 보드 머리의 「진행」).",
		http.StatusNotFound)
}

// dashboardMoved 는 옛 대시보드 주소(책갈피 · 옛 링크)를 서버 보드의 진행 화면으로 넘긴다(303). 보던 프로젝트(project)만 싣는다 - 폼
// 값 · 질의를 목적지로 쓰지 않는다(열린 리다이렉트가 안 되게 목적지는 늘 보드 뿌리다). 상대 참조라 경로 접두 뒤에서도 맞다(seeOther).
func (h *handler) dashboardMoved(w http.ResponseWriter, r *http.Request) {
	q := url.Values{}
	q.Set("page", "progress")
	if p := strings.TrimSpace(r.URL.Query().Get("project")); p != "" {
		q.Set("project", p)
	}
	h.seeOther(w, r, "/?"+q.Encode())
}

// indexMoved 는 걷은 로컬 Python 보드의 책갈피(/index.html?project=P&item=X - 알림 글 · 옛 링크)를 서버 보드로 넘긴다(303). 그 보드가 읽던
// 두 인자(project · item)만 원값 그대로 싣는다 - 목적지는 늘 보드 뿌리다(열린 리다이렉트가 아니다). 상대 참조라 경로 접두 뒤에서도 맞다.
// 이 서버에 닿은 요청만 넘긴다 - 옛 로컬 보드의 호스트 · 포트를 가리킨 책갈피는 그 보드를 내리면 여기 오지 않는다(README 가 주소를 바꾸라고 한다).
func (h *handler) indexMoved(w http.ResponseWriter, r *http.Request) {
	q, in := url.Values{}, r.URL.Query()
	if v := in.Get("project"); v != "" {
		q.Set("project", v)
	}
	if v := in.Get("item"); v != "" {
		q.Set("item", v)
	}
	to := "/"
	if len(q) > 0 {
		to += "?" + q.Encode()
	}
	h.seeOther(w, r, to)
}

// subprojectsMoved 는 갈래 관리 화면 주소(screen.SubprojectsPath - 관리 화면의 프로젝트 절 · 책갈피)를 서버 보드의 갈래 화면으로 넘긴다
// (303). 프로젝트 키는 질의로만 싣는다(목적지는 늘 보드 뿌리 - 열린 리다이렉트가 아니다). 보드 문서는 상대 경로로 읽으므로 이 깊은 경로
// 아래에서 그대로 내지 않는다. 상대 참조의 기준은 브라우저가 보는 이스케이프된 경로다 - 키의 `%2F` 를 푼 경로로 세면 한 마디 더 올라가
// 경로 접두 밖에 착지한다.
func (h *handler) subprojectsMoved(w http.ResponseWriter, r *http.Request) {
	q := url.Values{}
	q.Set("page", "subprojects")
	q.Set("project", r.PathValue("key"))
	w.Header().Set("Location", judge.RelativeFrom(r.URL, "/?"+q.Encode()))
	w.WriteHeader(http.StatusSeeOther)
}

// surface 는 writePage 가 로그·오류 문장에 쓰는 화면 이름이다. 목적격 조사는 받침에 따라
// 갈리므로 이름과 함께 적는다 — 조사를 덧붙여 만들면 「로그인 화면를」이 나온다.
// (계정 화면들의 이름은 screens.go 의 screenPages 에 있다.)
type surface struct{ name, object string }

// writePage 는 HTML 화면 하나를 **버퍼에 다 찍은 뒤에만** 내보낸다. 계정 화면이 모두
// 이 한 길을 탄다 — 언어 경계(h.lang.HTML)·캐시 금지·전송 실패 기록이 화면마다 갈리지 않는다.
//
// ★ 스트림에 직접 찍으면 템플릿이 중간에 실패했을 때 **반쪽 HTML 이 그 상태코드로 나간다**.
// 그러면 화면은 그럴듯한데 아래쪽만 통째로 없다(로그인 화면이면 폼 없는 401 이 된다).
//
// ★ no-store: 로그인 화면은 캐시되면 로그아웃한 뒤
// 뒤로 가기로 폼이 되살아나 그 폼의 next 가 낡는다.
//
// ★ route 는 로그 값이다. 요청 경로를 그대로 싣지 않는다 - 계정 화면은 경로에 비밀이 있다(RouteLabel).
func (h *handler) writePage(r *http.Request, w http.ResponseWriter, t *template.Template, data any, status int, route string, what surface) {
	var buf bytes.Buffer
	if err := t.Execute(&buf, data); err != nil {
		h.log.ErrorContext(r.Context(), what.name+" 렌더 실패",
			"route", route, "error", err.Error())
		http.Error(w, what.object+" 렌더하지 못했다. 서버 로그의 원인 전문을 보라.",
			http.StatusInternalServerError)
		return
	}
	h.writeHTML(r, w, h.lang.HTML(buf.Bytes()), status, route, what)
}

// writeHTML 은 다 지은 HTML 문서를 낸다(캐시 금지 · 전송 실패 기록). writePage 와 보드 페이지가 이 한 길을 탄다.
func (h *handler) writeHTML(r *http.Request, w http.ResponseWriter, doc []byte, status int, route string, what surface) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	if _, err := w.Write(doc); err != nil {
		// 클라이언트가 끊은 경우가 대부분이라 WARN 이다. 다만 삼키지 않는다 —
		// 삼키면 "안 보낸 것"과 "보냈는데 끊긴 것"이 구분되지 않는다.
		h.log.WarnContext(r.Context(), what.name+" 응답 전송 중단",
			"route", route, "error", err.Error())
	}
}
