package api

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/url"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/screen"
	"github.com/kweiza/flightdeck/internal/store"
)

// 게이트와 관측.
//
// ★ 이 파일의 규율 하나: **401·429 는 액세스 로그에 줄을 내지 않는다.**
// 인증 실패와 한도 초과는 정의상 반복해서 오는 요청이라 건별로 남기면
// 초과 트래픽이 그대로 로그 증폭이 된다. 그 축의 정본은 /metrics 의
// flightdeck_unauthorized_total · flightdeck_rate_limited_total 이다.

type ctxKey int

const infoKey ctxKey = 1

// reqInfo 는 요청 1건의 상관 정보다. 액세스 로그와 오류 본문이 같은 값을 쓴다.
//
// SessionID 는 핸들러가 본문을 읽은 **뒤에** 채운다 — 미들웨어는 본문의 스키마를
// 모르기 때문이다. 이 값이 없으면 "어느 세션이 이 500 을 맞았나"에 답할 자리가 없다.
type reqInfo struct {
	mu        sync.Mutex
	requestID string
	sessionID string
}

func (i *reqInfo) setSession(id string) {
	if i == nil {
		return
	}
	i.mu.Lock()
	i.sessionID = clip(id, 64)
	i.mu.Unlock()
}

// id 는 요청 상관키다. 사슬 밖(nil)이면 빈 값이다.
func (i *reqInfo) id() string {
	if i == nil {
		return ""
	}
	return i.requestID
}

func (i *reqInfo) session() string {
	if i == nil {
		return ""
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.sessionID
}

func infoFrom(ctx context.Context) *reqInfo {
	v, _ := ctx.Value(infoKey).(*reqInfo)
	return v
}

// RoutePattern 은 로그·지표에 실을 라우트 이름을 만든다. 순수 함수다.
//
// ★ **실제 경로를 절대 쓰지 않는다.** 경로에는 항목 id·세션 id·스냅숏 키가 들어 있어
// 라벨에 넣으면 시계열이 요청 수만큼 늘고, 동시에 인증 없이 열려 있는 /metrics 로
// 도메인 좌표가 새어 나간다. 못 맞춘 요청은 경로 대신 고정 문자열로 접는다.
func RoutePattern(pattern, method string) string {
	p := strings.TrimSpace(pattern)
	if p == "" || p == "/" {
		m := strings.ToUpper(strings.TrimSpace(method))
		if m == "" {
			return "unmatched"
		}
		return m + " unmatched"
	}
	return p
}

// withRequestID 는 상관키를 만들고 응답 헤더에 되돌려 준다.
//
// 클라이언트가 준 X-Request-Id 가 있으면 **그것을 잇는다** — 소비자 신고와
// 서버 로그를 잇는 열쇠는 한쪽이 끊으면 그 자리에서 죽는다.
func (s *server) withRequestID(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := clip(strings.TrimSpace(r.Header.Get("X-Request-Id")), 64)
		if id == "" {
			id = store.NewID()
		}
		info := &reqInfo{requestID: id}
		w.Header().Set("X-Request-Id", id)
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), infoKey, info)))
	})
}

// withRateLimit 은 원격 주소당 한도를 건다. **한도는 기본으로 꺼져 있다.**
func (s *server) withRateLimit(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.lim.allow(hostOf(r.RemoteAddr)) {
			next.ServeHTTP(w, r)
			return
		}
		s.met.incRateLimited()
		// 로그 줄 없음 — 초과 트래픽이 그대로 로그 증폭이 되기 때문이다.
		s.writeError(w, r, Classified{
			Status: http.StatusTooManyRequests, Code: "rate_limited",
			Message:  "요청 한도를 넘었다",
			Guidance: "잠시 뒤에 다시 불러라 — 이 축은 /metrics 의 flightdeck_rate_limited_total 로만 센다.",
		})
	})
}

// withTransport 는 전송 정책(FD_TLS=proxy · plaintext-private)을 건다: 정책 밖의 연결은 자격증명을 보기 전에 403 으로 거절한다.
// 판정은 auth.JudgeTransport 하나다(proxy: 신뢰 프록시 밖 · 평문으로 넘긴 요청, plaintext-private: 허용 범위 밖 피어 · 전달 머리 ·
// 받지 않는 Host). 루프백 · 신뢰 프록시에서 온 proxy 의 헬스체크(JudgeHealthProbe)만 표지 없이 통한다 - 컨테이너 헬스체크는 안에서
// 루프백 평문으로 친다.
//
// ★ 거절은 이유마다 센다(flightdeck_transport_refused_total{reason}). 요청마다 로그 줄을 내지 않는다(401 · 429 와 같은 규율 - 밖에서
// 오는 거절은 정의상 반복된다). 대신 이유마다 처음 한 번과 그 뒤 transportAlarmEvery 에 많아야 한 번 WARN 한 줄을 낸다(인계철선 - 「이
// 포트가 정책 밖에서 닿는다」를 조용히 넘기지 않는다). 줄에 주소 · Host 값은 안 싣는다.
func (s *server) withTransport(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		v := auth.JudgeTransport(auth.TransportRequest{
			RemoteAddr: r.RemoteAddr, Host: r.Host, Header: r.Header, HealthProbe: JudgeHealthProbe(r.Method, r.URL.Path),
		}, s.opt.TLS)
		if !v.OK {
			s.met.incTransportRefused(v.Code)
			if n, due := s.transportAlarm.due(v.Code, s.now()); due {
				s.log.WarnContext(r.Context(), "전송 정책이 연결을 거절했다", "reason_code", v.Code, "reason", v.Reason,
					"tls", string(s.opt.TLS.Mode), "refused_since_last", n)
			}
			s.writeError(w, r, Classified{
				Status: http.StatusForbidden, Code: "transport_refused",
				Message:  v.Reason,
				Guidance: v.Guidance,
			})
			return
		}
		next.ServeHTTP(w, r)
	})
}

// transportAlarmEvery 는 같은 이유의 전송 거절 로그 사이의 최소 간격이다.
const transportAlarmEvery = time.Hour

// alarmGate 는 이유 코드마다 「처음 한 번 + 그 뒤 간격마다 한 번」을 고른다. 잠금 하나다.
type alarmGate struct {
	mu    sync.Mutex
	every time.Duration
	last  map[string]time.Time
	held  map[string]uint64 // 마지막 줄 뒤 말없이 센 거절 수(이번 것 포함)
}

func newAlarmGate(every time.Duration) *alarmGate {
	return &alarmGate{every: every, last: map[string]time.Time{}, held: map[string]uint64{}}
}

// due 는 이번 거절에 줄을 낼 때인가와, 그 줄이 덮는 거절 수(지난 줄 뒤부터 이번 것까지)다.
func (g *alarmGate) due(code string, now time.Time) (uint64, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.held[code]++
	if last, ok := g.last[code]; ok && now.Sub(last) < g.every {
		return 0, false
	}
	n := g.held[code]
	g.last[code], g.held[code] = now, 0
	return n, true
}

// withAuth 는 인증 게이트다. 판정은 Authenticator(auth.Gate)가 하고, 통과한 주체를 ctx 에 싣는다(auth.FromContext).
func (s *server) withAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// /healthz 는 게이트 앞에 둔다. 배너 훅이 "서버가 살아 있나 · 인증이 어떤 단계인가"를
		// 묻는 유일한 창인데, 그것을 인증 뒤에 두면 토큰 오설정 시 아무것도 알 수 없다.
		if JudgeHealthProbe(r.Method, r.URL.Path) {
			next.ServeHTTP(w, r)
			return
		}
		// 화면 글꼴은 게이트 앞이다 - 세션 전 화면(로그인 · 가입 · 암호 정하기)도 같은 글꼴로 뜬다(JudgeScreenFont).
		if JudgeScreenFont(r.Method, r.URL.Path) {
			next.ServeHTTP(w, r)
			return
		}
		// 로그인·로그아웃은 게이트 앞이다. 판정은 핸들러가 스스로 한다(login.go).
		if JudgePreSessionPath(r.URL.Path) {
			next.ServeHTTP(w, r)
			return
		}
		d := s.gate.Authenticate(r.Context(), authRequest(r))
		if !d.OK {
			s.refuseAuth(w, r, d)
			return
		}
		s.met.incPrincipal(d.Principal.Kind)
		// 기기의 맥박 - 그 기기 토큰으로 입구를 지난 요청이 기기 스트림을 살린다(Hub.noteHeard 가 계정 기기 토큰만 센다). 부르는 자리는 여기 하나다.
		s.hub.noteHeard(d.Principal)
		// 자격증명의 마지막 본 시각 - 모음에만 남기고 원장에는 자격증명 위생이 간격마다 모아서 쓴다(service.NoteSeen). 부르는 자리는 여기 하나다.
		s.svc.NoteSeen(d.Principal)
		next.ServeHTTP(w, r.WithContext(auth.WithPrincipal(r.Context(), d.Principal)))
	})
}

// HealthPath 는 헬스체크 경로다. 인증 게이트 앞이고(배너 훅 · 컨테이너 헬스체크가 토큰 오설정 때도 읽는다), FD_TLS=proxy 의
// X-Forwarded-Proto 판정에서도 빠진다(auth.JudgeTransport 의 ③).
const HealthPath = "/healthz"

// JudgeHealthProbe 는 이 요청이 헬스체크인가다. 순수 함수다. GET · HEAD 의 정확한 HealthPath 하나다. 두 관문 - 게이트 앞 통과
// (withAuth)와 전송 표지 면제(withTransport) - 이 이 한 판정을 함께 쓴다.
//
// ★ 메서드를 본다. 경로만 보면 POST /healthz 같은 다른 메서드도 두 관문을 다 건너고, mux 의 GET /healthz 가 안 받는 그 요청은
// "/" 로 떨어져 Fallback(화면)에 주체 없이 닿는다 - 면제가 헬스체크가 아닌 표면을 연다.
func JudgeHealthProbe(method, path string) bool {
	return (method == http.MethodGet || method == http.MethodHead) && path == HealthPath
}

// JudgeScreenFont 는 이 요청이 화면 글꼴(screen.FontPath) 읽기인가다. 순수 함수다. GET · HEAD 의 정확한 그 경로 하나다.
//
// ★ 세션 전 화면(로그인 · 가입 · 암호 정하기)이 그 글꼴을 부르므로 인증 게이트 앞이다. 게이트 뒤면 그 요청이 401 로 접혀 화면은 대체
// 글꼴로 뜨고 unauthorized 지표가 화면을 열 때마다 는다. 글꼴은 이 서버가 싣고 다니는 공개 파일(SIL OFL 1.1)이라 무인증으로 내도 알리는
// 상태가 없다 - 원장을 안 읽고, 응답은 누구에게나 같다.
// ★ 접두(/ui/font/)가 아니라 한 경로다. 접두로 열면 정규화 안 된 꼴(`/ui/font/../board.json`)이나 다른 /ui/ 처리기에 닿는 길을 이 면제가
// 떠안는다. 메서드도 본다(JudgeHealthProbe 와 같은 까닭 - 다른 메서드가 Fallback 에 주체 없이 닿지 않게).
// ★ 전송 관문(withTransport) · 요청자 한도(withRateLimit)는 이 면제보다 앞이라 그대로 걸린다.
func JudgeScreenFont(method, path string) bool {
	return (method == http.MethodGet || method == http.MethodHead) && path == screen.FontPath
}

// refuseAuth 는 통과 못 한 판정을 응답으로 옮긴다. 게이트와 스트림의 재확인(handleEvents)이 같은 자리를 쓴다 - 같은 판정이
// 두 자리에서 다른 응답(폼 · 상태코드 · 지표)으로 나가지 않게 한다.
func (s *server) refuseAuth(w http.ResponseWriter, r *http.Request, d auth.Decision) {
	if d.Unavailable {
		// ★ 401 로 접지 않는다. 원장 장애가 "토큰이 틀렸다"로 읽히면 사람은 멀쩡한 토큰을 갈아 치운다.
		s.log.WarnContext(r.Context(), "인증 판정 실패 - 원장에 붙지 못했다", "reason", d.Reason)
		s.writeError(w, r, Classified{
			Status: http.StatusServiceUnavailable, Code: "auth_unavailable",
			Message:  d.Reason,
			Guidance: "잠시 뒤에 다시 불러라 - 원장 상태는 /healthz 의 db_ok 가 낸다.",
		})
		return
	}
	s.met.incUnauthorized()
	// 로그 줄 없음(위 규율). 사유는 응답에만 싣는다. 사유에는 자격증명 값이 없다(auth.Decision).
	//
	// ★ HTML 을 읽는 소비자에게는 폼을 낸다. **상태코드는 401 그대로다** —
	// 리다이렉트로 덮으면 인증 실패가 지표에서 사라지고, /metrics 의
	// unauthorized 카운터가 "아무도 막히지 않았다"고 거짓말한다.
	// ★ Action 은 **여기서** 계산한다. 이 401 은 뿌리가 아닌 경로에서도 뜨는데
	// (JudgeLoginScreen 이 메서드도 경로도 안 본다) 폼 action 은 상대경로라,
	// 문서 URL 의 깊이만큼 거슬러 올라가지 않으면 /actions/login 처럼 없는 자리를
	// 가리키고 그 자리도 다시 401 이다 — 무한 폼이다.
	//
	// ★ Next 는 JudgeNext 가 아니라 JudgeNextFrom 이다. 이 요청이 GET 이 아니면
	// 그 URI 로 되돌아갈 수 없다 — 로그인 성공은 303 이고 303 은 GET 으로 재생된다.
	if s.loginForm(w, r, http.StatusUnauthorized, d.Reason, JudgeNextFrom(r.Method, r.URL.RequestURI())) {
		return
	}
	w.Header().Set("WWW-Authenticate", `Bearer realm="flightdeck"`)
	code := "unauthorized"
	if d.Code != "" {
		code = d.Code // 거절의 기계 갈래(auth.Decision.Code) - 클라이언트가 일시 중지와 영구 철회를 이것으로 가른다
	}
	s.writeError(w, r, Classified{
		Status: http.StatusUnauthorized, Code: code,
		Message:  d.Reason,
		Guidance: UnauthorizedGuidance(s.opt.AuthMode),
	})
}

// statusRecorder 는 상태코드와 바이트 수를 본다.
type statusRecorder struct {
	http.ResponseWriter
	status int
	wrote  bool
}

func (rec *statusRecorder) WriteHeader(code int) {
	if rec.wrote {
		return
	}
	rec.status, rec.wrote = code, true
	rec.ResponseWriter.WriteHeader(code)
}

func (rec *statusRecorder) Write(b []byte) (int, error) {
	if !rec.wrote {
		rec.WriteHeader(http.StatusOK)
	}
	return rec.ResponseWriter.Write(b)
}

// Unwrap 은 http.NewResponseController 가 Flush 를 찾아가게 한다.
// 없으면 SSE 가 이 래퍼 뒤에서 버퍼링돼 하트비트가 안 나간다.
func (rec *statusRecorder) Unwrap() http.ResponseWriter { return rec.ResponseWriter }

// withAccessLog 는 **게이트를 통과한 요청 1건당 1줄**을 남기고 지표를 센다.
//
// 원격 주소·포트·UA 는 **일부러 안 싣는다.** 대가는 커넥션(4-tuple)과 이을 열쇠가
// 로그에 없다는 것이다 — 미매칭 404 가 브라우저인지 탐침인지 못 가른 조사가 실제로
// 있었다(drain-ms 측정, 판단 01KZA7Y76G). 그 수요를 원장에서 재집계했더니(2026-08-07)
// 그 한 번뿐이고 이후 0건이라, 없는 수요에 로그 부피·사생활 축을 지불하지 않는다.
// 두 번째 수요가 오면 원격 포트부터 검토하라 — IP 는 이미 게이트 판정에 쓰여
// 카디널리티가 낮고, 포트가 4-tuple 을 완성한다(fd-access-log-cannot-join-connections).
func (s *server) withAccessLog(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := s.now()
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		defer func() {
			route := s.resolveRoute(r)
			dur := s.now().Sub(start).Seconds()
			s.met.observe(route, rec.status, dur)
			info := infoFrom(r.Context())
			s.log.InfoContext(r.Context(), "request served",
				"route", route,
				"status", rec.status,
				"duration", dur,
				"request_id", info.id(),
				"session_id", info.session(),
			)
		}()
		next.ServeHTTP(rec, r)
	})
}

// bodyRecorder 는 응답 본문을 함께 모은다(멱등 재생용).
type bodyRecorder struct {
	http.ResponseWriter
	status int
	body   bytes.Buffer
	wrote  bool
}

func (rec *bodyRecorder) WriteHeader(code int) {
	if rec.wrote {
		return
	}
	rec.status, rec.wrote = code, true
	rec.ResponseWriter.WriteHeader(code)
}

func (rec *bodyRecorder) Write(b []byte) (int, error) {
	if !rec.wrote {
		rec.WriteHeader(http.StatusOK)
	}
	rec.body.Write(b)
	return rec.ResponseWriter.Write(b)
}

func (rec *bodyRecorder) Unwrap() http.ResponseWriter { return rec.ResponseWriter }

// withRing 은 원장 발송 표지(누가 울리나)를 정하는 **한 자리**다 - 처리기 앞에서 judge.RingByEntry 로 정해 요청 문맥에 싣는다
// (model.WithRing). 읽는 자리는 알림을 쓰는 store 의 Tx.Notify 하나다(사람 동작 · 새 카드 · 담당자 · 닫을 차례가 모두 그것으로 쓴다).
//   - 서버 보드(`/ui/`)의 쓰기는 늘 ledger 다(원장이 계획하고 fd agent 가 울린다).
//   - `/api/v1` 쓰기는 머리 Fd-Ring 이 `ledger` 거나 없으면 ledger(머리 없이 쓰던 옛 Python 보드를 0.104 에서 걷었다 - 사람 대신 쓴 것은
//     울린다), 그 밖 값(outside 포함)이면 처리기 전에 400 bad_ring 이다(쓰기 0 · 멱등 기록 0 - 멱등보다 앞이다).
//
// ★ 머리가 여럿이면 `,` 로 이어 판정에 넘긴다 - 값 하나만 받으므로 둘이면 거절이다(어느 쪽을 믿을지 고르지 않는다).
func (s *server) withRing(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ring, err := judge.RingByEntry(r.Method, r.URL.Path, strings.Join(r.Header.Values(model.HeaderRing), ","))
		if err != nil {
			s.fail(w, r, err)
			return
		}
		next.ServeHTTP(w, r.WithContext(model.WithRing(r.Context(), ring)))
	})
}

// withIdempotency 는 쓰기 재시도를 같은 결과로 접는다.
//
// 읽기는 그대로 지나간다. 5xx 는 저장하지 않는다 — 일시 장애를 영구 응답으로
// 굳히면 하류가 복구된 뒤에도 같은 실패만 돌려주게 된다.
func (s *server) withIdempotency(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !isWrite(r.Method) {
			next.ServeHTTP(w, r)
			return
		}
		// ★ 세션 이전 경로는 멱등 표에 **아예 안 들어간다.** 키 요구만 면제하면 key 가 ""
		// 인 채로 begin() 에 들어가고, 그러면 서로 무관한 로그인 시도들이 s.entries[""]
		// 한 슬롯을 공유한다 — 틀린 토큰의 401 이 캐시된 뒤 맞는 토큰의 재시도가
		// fingerprint 불일치로 409 가 된다. 폼에 키를 심는 우회를 기각한 것과 같은 실패다.
		//
		// ★ 비밀을 내는 경로(부트스트랩)도 안 들어간다. 멱등 기록은 응답 본문을 원장에 남긴다 - 한 번만 보인다던 로그인 코드가
		// 거기 평문으로 산다(JudgeSecretResponse). 그 경로는 본문 상한을 손으로 건다.
		if JudgePreSessionPath(r.URL.Path) || JudgeSecretResponse(r.URL.Path) {
			next.ServeHTTP(w, r)
			return
		}
		// ★ 본문을 처리기가 스스로 읽는 쓰기(JudgeOwnBodyWrite - 첨부 올리기 · 관측 올리기)는 본문을 여기서 안 읽는다. 첨부는 내용
		//   주소라 같은 sha 를 두 번 올려도 같은 결과이고, 관측은 seq · 본문 지문이 재전송을 접는다(키가 필요 없다). 그 밖의 모든 쓰기는
		//   아래 1 MiB 상한 그대로다.
		//   라우트는 mux 가 고른 패턴으로 가르고(s.ownBody), 그 라우트의 비정규 철자(`%73` 등)는 본문을 한 바이트도 안 읽고 여기서
		//   거절한다 - 멱등 기록 0 · 쓰기 0.
		switch ob := s.ownBody(r); {
		case ob.Exempt():
			next.ServeHTTP(w, r)
			return
		case ob.Refuse():
			endUnread(w, http.NewResponseController(w), false)
			s.writeError(w, r, badRequest("path_not_canonical", "이 경로는 정규 철자로만 받는다(이스케이프 · 빈 마디 없이)",
				"경로를 이스케이프하지 말고 보낸다: "+model.ObservationsPath+" · /api/v1/attachments/<sha256>."))
			return
		}
		raw := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
		v := JudgeIdempotencyKey(r.Method, raw)
		if v.Bad != nil {
			s.writeError(w, r, classifyInput(v.Bad, "Idempotency-Key 헤더"))
			return
		}
		if !v.OK {
			s.writeError(w, r, badRequest("idempotency_key_required", v.Reason,
				"Idempotency-Key: <session>:<seq> 를 실어라 — 훅은 타임아웃으로 끊고 다시 부르는 것이 정상 동작이라, "+
					"이 키가 없으면 같은 신호·항목이 조용히 두 번 들어간다."))
			return
		}
		// 표의 키는 주체 범위를 붙인 것이다 - 주체마다 따로 재생한다(ScopeIdempotencyKey). 게이트 뒤라 주체가 늘 있다.
		key := ScopeIdempotencyKey(principal(r), raw)

		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, s.opt.MaxBodyBytes))
		if err != nil {
			s.writeError(w, r, Classified{
				Status: http.StatusRequestEntityTooLarge, Code: "body_too_large",
				Message: "요청 본문이 상한을 넘었다",
			})
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))

		// 지문은 이스케이프된 경로로 짓는다 - mux 는 그 꼴을 마디로 나눠 라우트와 {id} 를 고르므로, 같은 이스케이프 경로면 같은 라우트 ·
		// 같은 값이다. 푼 경로로 지으면 `/a%2Fb/x` 와 `/a/b/x` 가 같은 지문이 되어, 재시도가 다른 라우트로 처음 처리의 응답을 받는다
		// (재생의 인가 재판정 ReplayRule 은 재시도가 맞춘 라우트로 고르므로 관리자 쓰기의 옛 성공이 강등 뒤에 나간다).
		fp := Fingerprint(r.Method, r.URL.EscapedPath(), body)
		// 이 라우트가 재기동을 넘겨야 하는가. 판정은 순수 함수가 하고 사유를 함께 낸다.
		pv := JudgePersistIdempotency(r.Method, r.URL.EscapedPath()) // 마디를 mux 와 같이 이스케이프된 꼴에서 자른다(pathSegments)
		rule := s.routeRule(r)                                       // 라우트 종류 - 재생의 재인가와 저장 판정이 같은 값을 쓴다
		entry, replay, m, lerr := s.idem.begin(r.Context(), key, fp, idemRouteOf(pv, rule))
		if lerr != nil {
			// ★ 키 이름 공간을 못 읽었다 - 「키 없음」으로 접지 않고 쓰기 0 으로 거절한다(errIdemLookup). 핸들러 앞이라 아무것도
			//   안 썼고 멱등 표에도 안 남는다 - 같은 키의 재시도가 다시 판정받는다. 조회 오류 글은 로그에만 싣는다.
			s.log.WarnContext(r.Context(), "멱등 키 조회 실패 — 쓰기 0 으로 거절한다", "error", lerr.Error())
			s.writeError(w, r, Classified{
				Status: http.StatusServiceUnavailable, Code: CodeIdempotencyUnavailable,
				Message:  "멱등 키를 원장과 맞대지 못했다 — 아무것도 쓰지 않았다",
				Guidance: "잠시 뒤 같은 키로 다시 불러라 - 원장 상태는 /healthz 의 db_ok 가 낸다.",
			})
			return
		}
		if m != nil && m.Conflict {
			s.met.incConflict()
			s.writeError(w, r, Classified{
				Status: http.StatusConflict, Code: "idempotency_conflict",
				Message:  m.Reason,
				Guidance: "키는 요청 1건에 하나다 — <session>:<seq> 의 seq 를 올려라.",
			})
			return
		}
		if entry == nil {
			// 앞선 같은 키의 요청을 기다리다 끊겼다. 재시도가 맞는 상황이라 503 으로 낸다.
			s.writeError(w, r, Classified{
				Status: http.StatusServiceUnavailable, Code: "idempotency_wait_canceled",
				Message: "같은 키의 앞선 요청을 기다리다 취소됐다 — 다시 불러라",
			})
			return
		}
		if replay {
			// ★ 저장된 응답은 그 판의 인가로 받은 것이다 - 내주기 전에 **지금** 인가를 다시 잰다(service.AuthorizeSessionWrite, 처음 처리와
			//   같은 판정). 판정이 좁아진 판으로 올린 뒤의 같은 키가 지금이면 403 인 쓰기의 옛 성공을 받으면 안 된다. 거절은 재생도 쓰기도
			//   아니다(원장 변화 0).
			//
			// ★ 자격증명도 **지금** 다시 잰다. 게이트(withAuth)의 판정은 이 요청이 들어올 때의 것이고, 같은 키의 앞선 요청을 기다리는
			//   동안(begin) 그 기기가 철회 · 그 계정이 꺼질 수 있다 - 그때 옛 성공을 내주면 철회가 재생 한 번만큼 늦다. 판정은 게이트와
			//   같은 한 판정기다(s.gate). 아래 세션 쓰기의 재인가도 이 새 주체로 잰다.
			//   남은 틈(스키마 필요): 처음 판정의 대상(세션 id · 동작 종류)을 멱등 기록에 싣지 않아, 회수 · 화면 폼은 재생 때 대상을 다시
			//   못 잰다 - ReplaySessionWrite 가 요청에서 고를 수 있는 것만 다시 잰다.
			d := s.gate.Authenticate(r.Context(), authRequest(r))
			if !d.OK {
				s.refuseAuth(w, r, d)
				return
			}
			r = r.WithContext(auth.WithPrincipal(r.Context(), d.Principal))
			// ★ 계정 화면의 쓰기(관리 · 기기 승인)는 그 화면의 주체 판정을 **지금 주체로** 다시 잰다 - 강등 · 끄기가 커밋된 뒤의 같은
			//   키가 관리자 때의 옛 성공을 받으면 안 된다. 판정은 핸들러 앞과 쓰기 Tx 안의 그것과 같은 함수다(auth.JudgeAccountScreen).
			if need, ok := AccountScreenWrite(r.Method, r.URL.Path); ok {
				if v := auth.JudgeAccountScreen(d.Principal, need); !v.OK {
					s.screenRefused(w, r, v)
					return
				}
			}
			// 화면 밖의 관리자 쓰기와 기기 철회도 처음 처리와 같은 인가를 지금 주체로 다시 잰다(replayAuthorized).
			if !s.replayAuthorized(w, r, rule, d.Principal, body, entry.status) {
				return
			}
			if sw, ok := ReplaySessionWrite(r.Method, r.URL.Path, body); ok {
				if err := s.svc.AuthorizeSessionWrite(r.Context(), sw); err != nil {
					s.fail(w, r, err)
					return
				}
			}
			s.met.incReplay()
			location, ct, replayBody := ReplayedResponse(entry.status, entry.ctype, entry.body)
			if location != "" {
				w.Header().Set("Location", location)
			}
			w.Header().Set("Content-Type", bodyType(ct))
			w.Header().Set("Idempotency-Replayed", "true")
			w.WriteHeader(entry.status)
			if _, err := w.Write(replayBody); err != nil {
				s.log.WarnContext(r.Context(), "멱등 재생 응답 쓰기 실패", "error", err.Error())
			}
			return
		}

		rec := &bodyRecorder{ResponseWriter: w, status: http.StatusOK}
		defer func() {
			// ★ 요청 컨텍스트의 취소를 떼고 저장한다. 클라이언트가 응답을 받자마자 끊으면
			//   그 컨텍스트가 죽는데, 그때 저장을 건너뛰면 **끊는 클라이언트일수록**
			//   멱등 기억이 안 남는다 — 재시도하는 쪽이 정확히 그 클라이언트다.
			ct, recorded := RecordedResponse(rec.status, rec.Header(), rec.body.Bytes())
			s.idem.finish(context.WithoutCancel(r.Context()), key, entry, rule, rec.status, ct, recorded, pv.Persist)
		}()
		next.ServeHTTP(rec, r.WithContext(context.WithValue(r.Context(), idemCallKey, idemCall{key: key, fp: fp})))
	})
}

// CodeIdempotencyUnavailable 은 키 이름 공간(영속 공통 원장 · 서브 프로젝트 개정 원장)을 못 읽어 쓰기 0 으로 거절한 503 의 코드다.
// 결과가 확정된 거절이다(핸들러 앞) - 클라이언트는 「결과 모름」이 아니라 「안 됐다」로 읽는다.
const CodeIdempotencyUnavailable = "idempotency_unavailable"

// idemCall 은 멱등 미들웨어가 처음 처리로 넘긴 이 요청의 키(주체 범위)와 지문이다. 멱등을 쓰기와 같은 트랜잭션에 싣는 라우트(서브
// 프로젝트 쓰기 - 개정 행이 정본이다(idemCallOf), 카드 고정 - 공통 표의 기록을 업무 트랜잭션에서 쓴다(idemTxCallOf))가 읽는다.
type idemCall struct{ key, fp string }

const idemCallKey ctxKey = 2

// idemCallOf 는 이 요청의 멱등 키를 개정 원장에 담을 꼴(idemKeyDigest)과 지문이다. 미들웨어를 안 지난 요청이면 둘 다 빈 글이다.
func idemCallOf(ctx context.Context) (key, fp string) {
	key, fp = idemTxCallOf(ctx)
	if key == "" {
		return "", ""
	}
	return idemKeyDigest(key), fp
}

// idemTxCallOf 는 이 요청의 멱등 키(주체 범위 키 그대로 - 공통 멱등 표의 키)와 지문이다. 멱등 기록을 업무 트랜잭션에서 공통 표에
// 남기는 라우트(카드 고정)가 읽는다. 미들웨어를 안 지난 요청이면 둘 다 빈 글이다.
func idemTxCallOf(ctx context.Context) (key, fp string) {
	c, _ := ctx.Value(idemCallKey).(idemCall)
	return c.key, c.fp
}

// withRecover 는 핸들러 패닉을 500 으로 옮기고 스택을 남긴다.
//
// 다시 던지지 않는다 — 다시 던지면 net/http 가 커넥션을 닫아 버려
// 소비자가 상태코드조차 못 받고, 그러면 "무엇이 터졌나"를 물을 좌표가 사라진다.
// 대신 이 줄이 유일한 원천이 되므로 **스택을 반드시 싣는다**.
func (s *server) withRecover(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			rv := recover()
			if rv == nil {
				return
			}
			s.met.incPanic()
			info := infoFrom(r.Context())
			s.log.ErrorContext(r.Context(), "request panicked",
				"route", s.resolveRoute(r),
				"request_id", info.id(),
				"session_id", info.session(),
				"error", clip(toString(rv), 600),
				"stack", clip(string(debug.Stack()), 4000),
			)
			s.writeError(w, r, Classified{
				Status: http.StatusInternalServerError, Code: "panic",
				Message:  "서버 내부 오류다. 원인 전문은 서버 로그에 있다",
				Guidance: "이 응답의 request_id 로 로그를 찾아라.",
				Internal: true,
			})
		}()
		next.ServeHTTP(w, r)
	})
}

// withRelativeLocation 은 Location 헤더의 **경로만 있는 절대경로**를 상대 참조로 바꾼다.
//
// ★ 이 자리가 필요한 이유는 net/http.ServeMux 자신이다. 그 mux 는 경로를 정규화해야 할 때
// (`//` · `/a//b` · `/a/../` 같은 요청) RedirectHandler 로 리다이렉트를 내는데, 그 Location 이
// 경로만 있는 절대경로다 — 접두를 벗기는 프록시 뒤에서 접두 **밖**으로 떨어진다.
// 저장소 코드가 아니라 표준 라이브러리 안이라 `grep 'http.Redirect('` 로는 안 보인다.
//
// ★ **상태 코드를 여기 적지 않는다.** 앞선 판은 `307` 이라 적었는데 Go 1.25.6 은 `301` 을
// 낸다(2026-08-31 확인). 그 값은 stdlib 의 것이고 이 미들웨어는 **상태와 무관하게** Location 만
// 본다 — 적어 두면 낡고, 낡은 주석은 시험이 그 값을 못박는 근거가 된다(실제로 그렇게 됐다).
//
// ★ **이미 상대인 값은 안 건드린다.** 이 서버의 핸들러(seeOther)는 `./` · `../` 를 내고
// 그것들은 `/` 로 시작하지 않는다. 그 값을 다시 상대화하면 RelativeTo 의 to 방어(`..` 포함)에
// 걸려 `./` 로 접히고, 되돌아갈 자리를 잃는다.
func (s *server) withRelativeLocation(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rw := &relativeLocationRecorder{ResponseWriter: w, from: *r.URL}
		next.ServeHTTP(rw, r)
	})
}

// relativeLocationRecorder 는 WriteHeader 직전에 Location 을 상대화한다. statusRecorder 와
// 같은 모양이다 — WriteHeader 를 가로채고, Write 의 암묵 200 을 같은 자리에서 처리하고,
// Unwrap 을 낸다.
//
// ★ **Unwrap 이 없으면 SSE 가 죽는다.** /events 는 http.NewResponseController(w) 로 Flush 를
// 찾는데(handlers_meta.go), 이 래퍼가 Unwrap 을 안 주면 그 컨트롤러가 Flush 를 못 찾아
// 하트비트가 안 나간다 — statusRecorder 의 Unwrap 주석이 그 이유를 이미 적어 뒀다.
//
// ★ **statusRecorder 를 고쳐서 겸용하지 않는다.** 그것은 "상태코드와 바이트 수를 본다"는
// 단일 책임이다. 여기에 Location 을 얹으면 책임이 둘이 되고, 한쪽만 필요한 자리(액세스
// 로그)가 다른 쪽(Location 재작성)의 존재를 몰라도 되는 이유가 사라진다.
type relativeLocationRecorder struct {
	http.ResponseWriter
	from  url.URL // 이 요청의 URL 사본 — judge.RelativeFrom 의 기준(mux 가 정규화하기 전 값을 감쌀 때 떠 둔다)
	wrote bool
}

func (rw *relativeLocationRecorder) WriteHeader(code int) {
	if rw.wrote {
		return
	}
	rw.wrote = true
	// ★ "/" 로 시작하는 값만 상대화한다. RelativeTo 자신이 "//" 스킴 상대와 ".." 를
	// 이미 "./" 로 접으므로, 여기서 가를 것은 "이미 상대인가" 하나뿐이다.
	if loc := rw.Header().Get("Location"); strings.HasPrefix(loc, "/") {
		rw.Header().Set("Location", judge.RelativeFrom(&rw.from, loc))
	}
	rw.ResponseWriter.WriteHeader(code)
}

func (rw *relativeLocationRecorder) Write(b []byte) (int, error) {
	if !rw.wrote {
		rw.WriteHeader(http.StatusOK)
	}
	return rw.ResponseWriter.Write(b)
}

// Unwrap 은 http.NewResponseController 가 Flush 를 찾아가게 한다.
// 없으면 SSE 가 이 래퍼 뒤에서 버퍼링돼 하트비트가 안 나간다.
func (rw *relativeLocationRecorder) Unwrap() http.ResponseWriter { return rw.ResponseWriter }

func toString(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case error:
		return t.Error()
	default:
		b, err := json.Marshal(v)
		if err != nil {
			return "직렬화할 수 없는 패닉 값"
		}
		return string(b)
	}
}

// ─────────────────────────────────────────────────────────────────────────────
// 한도 — 원격 주소당 토큰 버킷
// ─────────────────────────────────────────────────────────────────────────────

// Refill 은 경과 시간만큼 토큰을 채운다. 순수 함수다.
// 상한(burst)을 넘지 않는다 — 안 막으면 오래 쉰 클라이언트가 무한 버스트를 얻는다.
func Refill(tokens float64, last, now time.Time, ratePerSec, burst float64) float64 {
	if now.After(last) {
		tokens += now.Sub(last).Seconds() * ratePerSec
	}
	if tokens > burst {
		tokens = burst
	}
	return tokens
}

type bucket struct {
	tokens float64
	last   time.Time
}

type limiter struct {
	mu      sync.Mutex
	buckets map[string]*bucket
	rate    float64 // 초당
	burst   float64
	now     func() time.Time
	// max 는 쥘 버킷 수의 상한이다(0 이면 없다). 넘치면 다 찬 버킷을 걷고, 그래도 넘치면 몇 개를 훑어 가장 많이 남은(덜 쓴) 버킷을
	// 내보낸다 - 키를 바꿔 가며 부르는 쪽이 메모리를 무한히 쓰지 못하게, 그러면서 상한을 채운 쪽이 새 요청자를 막지 못하게(새 키를
	// 거절하면 상한이 남을 막는 지렛대가 된다). 내보낸 키는 다음에 가득 찬 버킷으로 다시 선다.
	max int
	// lastSweep 은 마지막 걷기 시각이다. 걷기는 O(버킷 수)라 limiterSweepEvery 에 한 번만 한다(요청마다 돌면 그 자체가 CPU 지렛대다).
	lastSweep time.Time
}

// limiterSweepEvery 는 다 찬 버킷 걷기의 최소 간격이다.
const limiterSweepEvery = 10 * time.Second

// limiterEvictSample 은 상한에서 내보낼 버킷을 고를 때 훑는 수다(맵 순회 순서는 정해지지 않아 표본이 된다).
const limiterEvictSample = 64

// withMax 는 버킷 수 상한을 단다.
func (l *limiter) withMax(n int) *limiter { l.max = n; return l }

func newLimiter(perMinute, burst int, now func() time.Time) *limiter {
	l := &limiter{buckets: map[string]*bucket{}, now: now}
	if perMinute > 0 {
		l.rate = float64(perMinute) / 60.0
		l.burst = float64(perMinute)
		if burst > 0 {
			l.burst = float64(burst)
		}
	}
	return l
}

// allow 는 요청 1건을 통과시킬지 본다. rate 가 0 이면 **한도가 없다**.
func (l *limiter) allow(key string) bool {
	if l.rate <= 0 {
		return true
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	// 시각은 잠금 안에서 읽는다 - 잠금 밖에서 읽으면 동시 요청의 처리 순서가 시각 순서와 뒤집힌다.
	now := l.now()
	b, ok := l.buckets[key]
	if !ok {
		if l.max > 0 && len(l.buckets) >= l.max {
			l.sweepLocked(now)
			if len(l.buckets) >= l.max {
				l.evictLocked(now)
			}
		}
		b = &bucket{tokens: l.burst, last: now}
		l.buckets[key] = b
	}
	b.tokens = Refill(b.tokens, b.last, now, l.rate, l.burst)
	// last 는 「여기까지 채웠다」는 시각이라 뒤로 가지 않는다. 늦은 시각(시계 되돌림 · 주입한 시계)으로 last 를 당기면 다음 요청이 이미
	// 채운 구간을 다시 채워 한도의 합을 넘는다.
	if now.After(b.last) {
		b.last = now
	}
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	if len(l.buckets) > 10000 {
		l.sweepLocked(now)
	}
	return true
}

// sweepLocked 는 다 찬 버킷을 걷어낸다(가진 상태가 없는 것과 같다). limiterSweepEvery 안에 다시 부르면 아무것도 안 한다.
func (l *limiter) sweepLocked(now time.Time) {
	if !l.lastSweep.IsZero() && now.Sub(l.lastSweep) < limiterSweepEvery {
		return
	}
	l.lastSweep = now
	for k, b := range l.buckets {
		if Refill(b.tokens, b.last, now, l.rate, l.burst) >= l.burst {
			delete(l.buckets, k)
		}
	}
}

// evictLocked 는 버킷 몇 개(limiterEvictSample)를 훑어 가장 많이 남은 하나를 내보낸다. 많이 쓴(거의 빈) 버킷이 남으므로 쏟는 쪽의
// 한도 기록은 웬만해선 안 지워진다.
func (l *limiter) evictLocked(now time.Time) {
	victim, most, seen := "", -1.0, 0
	for k, b := range l.buckets {
		if t := Refill(b.tokens, b.last, now, l.rate, l.burst); t > most {
			victim, most = k, t
		}
		if seen++; seen >= limiterEvictSample {
			break
		}
	}
	delete(l.buckets, victim)
}

// fairPool 은 키마다의 버킷(pool)을 먼저 온 순서로 쓰되, 그것이 바닥나면 요청자마다 작은 몫(share)을 남기는 한도다. 몫은 두 단계다:
// 요청자(requester.key - IPv4 주소 · IPv6 /64)마다의 몫(share)이 그 요청자가 속한 망(requester.net - IPv4 /24 · IPv6 /48)마다의 상한
// (net, 몫의 fairNetShares 배) 안에서만 나가고, 그 위에 키의 몫 전체 상한(shareTotal)이 있다.
//   - 망 상한이 없으면 같은 망의 싼 주소 여럿이 각자 몫을 받아 몫 전체를 채운다(망 하나가 남을 다 막는다).
//   - 요청자 몫이 없으면 같은 망의 이웃 하나가 망의 몫을 다 써 소유자 몫이 없다.
//
// ★ 선착순 버킷 하나면 요청을 쏟는 쪽 하나가 그 키를 쓰는 모든 사람을 막는다(남의 로그인 · 폴링을 429 로). 몫이 있으면 쏟는 쪽이
// 버킷을 다 비워도 다른 요청자의 첫 몇 번은 통과하고, 쏟는 쪽은 제 몫만큼으로 준다. 버킷이 남은 동안 쓴 요청은 몫을 안 깎는다 - 평소
// 쓰임이 위급할 때의 몫을 먹지 않게. 몫 전체 상한이 있어 망을 아주 많이 가진 쪽도 그 키의 통과 수를 pool + shareTotal 위로 못
// 올린다(그만큼 가진 쪽이면 몫 전체도 바닥난다 - 이 한도가 못 막는 자리다).
//
// 자격증명 이전 표면의 시도 한도(attemptGate 의 대상 겹 · 서버 전체 겹)와 기기 토큰 교환의 폴링 예산(devicePollBudget)이 이 한 꼴을 쓴다.
type fairPool struct {
	pool       *limiter // 키마다
	share      *limiter // (요청자, 키)마다
	net        *limiter // (망, 키)마다
	shareTotal *limiter // 키마다
}

// fairNetShares 는 망 하나의 상한이 요청자 몫 몇 개인가다. 1 보다 커야 같은 망의 이웃 하나가 망 상한을 다 써도 다른 요청자 몫이 남고,
// 작아야 한 망이 몫 전체(shareTotal)를 못 채운다 - 시도 한도의 대상 겹(몫 2 · 전체 10)에서 망 하나는 6 이다.
const fairNetShares = 3

// fairRate 는 fairPool 한 겹의 분당 속도와 버스트다.
type fairRate struct{ perMinute, burst int }

// newFairPool 은 fairPool 하나를 만든다. max 는 겹마다 쥘 버킷 수의 상한이다(limiter.max). 망 상한은 몫의 fairNetShares 배다.
func newFairPool(pool, share, shareTotal fairRate, max int, now func() time.Time) *fairPool {
	return &fairPool{
		pool:       newLimiter(pool.perMinute, pool.burst, now).withMax(max),
		share:      newLimiter(share.perMinute, share.burst, now).withMax(max),
		net:        newLimiter(share.perMinute*fairNetShares, share.burst*fairNetShares, now).withMax(max),
		shareTotal: newLimiter(shareTotal.perMinute, shareTotal.burst, now).withMax(max),
	}
}

// allow 는 요청자 rq 의 key 요청 1건을 통과시킬지 본다(fairPool 의 ★). 요청자 몫 → 망 상한 → 몫 전체 순이다 - 제 몫을 다 쓴 요청자는
// 망 상한을 안 깎는다(이웃의 몫을 먹지 않는다).
func (f *fairPool) allow(rq requester, key string) bool {
	if f.pool.allow(key) {
		return true
	}
	return f.share.allow(rq.key+"\x00"+key) && f.net.allow(rq.net+"\x00"+key) && f.shareTotal.allow(key)
}

func hostOf(remoteAddr string) string {
	if h, _, err := net.SplitHostPort(remoteAddr); err == nil {
		return h
	}
	return remoteAddr
}
