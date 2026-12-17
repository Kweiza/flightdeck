// Package api 는 flightdeck 의 **정본 표면**이다 — REST + SSE.
//
// 설계 원칙 ③: "정합성 경로는 REST, MCP 는 그 위의 얇은 껍데기. 둘 다 같은 순수 함수를 부른다."
// 그래서 이 패키지에는 조합 로직이 없다. 하는 일은 넷뿐이다:
//
//  1. HTTP 를 service 계층의 인자로 옮기고 결과를 JSON 으로 되옮긴다
//  2. 게이트를 지킨다 — 인증 · 멱등 · 한도 · 패닉
//  3. 관측을 남긴다 — 액세스 로그 1줄 · /metrics · SSE
//  4. **오류에서 내부 좌표를 걷어낸다**(원인 전문은 로그로, 고칠 거리는 응답으로)
//
// 판정은 전부 순수 함수(JudgeAuth·JudgeIdempotencyKey·JudgeIdemMatch·
// JudgePersistIdempotency·ClassifyError·ConflictAdvice·RoutePattern·RenderMetrics·
// EncodeSSE)에 있고 시험이 그 함수를 직접 부른다.
// 판정이 핸들러 본문에 흩어지면 시험이 그 로직의 **사본**을 단정하게 되고 변이가 조용히 샌다.
package api

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/mail"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/screen"
	"github.com/kweiza/flightdeck/internal/service"
	"github.com/kweiza/flightdeck/internal/store"
)

// Options 는 서버 표면의 설정이다.
type Options struct {
	// Token 은 FD_TOKEN(공유 토큰)이다. 전환 단계에서 비면 자격증명 없는 요청이 무인증으로 통과한다 — 그 사실을 /healthz 가
	// 알린다. 계정 단계에서는 부트스트랩 전용이다(auth.Gate).
	Token string
	// AuthMode 는 인증 단계다(FD_AUTH). 영값은 전환 단계다(withDefaults).
	AuthMode auth.Mode
	// TLS 는 전송 정책이다(FD_TLS). 영값은 평문이다. proxy 면 게이트가 신뢰 프록시 밖의 연결을 거절하고, 세션 쿠키의 Secure 도
	// 이것이 정한다.
	TLS auth.TLSPolicy
	// Authenticator 는 요청 → 주체 판정이다. nil 이면 원장(service 의 store)으로 auth.Gate 를 만든다 — 바꿔 끼우는 자리는 조립
	// (fd serve)과 시험이다.
	Authenticator auth.Authenticator
	// Heartbeat 는 SSE 주석 줄 간격이다. 0 이면 20초.
	Heartbeat time.Duration
	// SSEBuffer 는 구독자당 버퍼 이벤트 수다. 0 이면 32.
	SSEBuffer int
	// StreamWriteTimeout 은 SSE 프레임 하나(Write + Flush)의 쓰기 기한이다(화면 · 기기 둘 다). 0 이면 10초.
	StreamWriteTimeout time.Duration
	// DeviceStreamMax 는 서버 전체 기기 스트림(GET /api/v1/stream) 자리다(반환 전 처리기까지 센다). 0 이면 256.
	DeviceStreamMax int
	// StreamDBSlots 는 기기 스트림 DB 일(머리 · 쪽 읽기 · 재인가)의 동시 자리다. 0 이면 2.
	StreamDBSlots int
	// DeviceUnheard 는 기기 스트림의 끊기 문턱이다(그 기기 토큰으로 인가를 지난 요청이 이만큼 넘게 없으면 다음 재인가에서 bye unheard). 0 이면
	// model.DeviceUnheardSeconds. 시험의 손잡이다 - 환경 변수 · 설정으로 내지 않는다.
	DeviceUnheard time.Duration
	// RatePerMinute 는 원격 주소당 분당 허용 요청 수다. **0 이면 한도가 없다.**
	RatePerMinute int
	// Burst 는 한도의 순간 허용치다. 0 이면 RatePerMinute.
	Burst int
	// Display 는 작업자 run 표시 원장이다(업무 원장과 다른 연결 풀 - store.OpenDisplay). nil 이면 표시 경로가 503 display_unavailable 이고
	// 업무는 그대로다(display.go).
	Display DisplayStore
	// DisplayRatePerMinute 는 표시 경로의 원격 주소당 분당 한도다(업무 한도와 다른 버킷). 0 이면 displayRatePerMinute, 음수면 한도 없음.
	DisplayRatePerMinute int
	// MaxBodyBytes 는 요청 본문 상한이다. 0 이면 1MiB.
	MaxBodyBytes int64
	// IdempotencyTTL·IdempotencyMax 는 멱등 표의 보존 구간과 최대 항목 수다.
	IdempotencyTTL time.Duration
	IdempotencyMax int
	// Log 는 구조화 로거다. nil 이면 slog.Default().
	Log *slog.Logger
	// Clock 은 시계다. nil 이면 time.Now().UTC.
	Clock func() time.Time

	// SelfUpdate 는 자동 갱신 축의 현재 상태를 낸다. nil 이면 "배선 안 됨"으로 답한다.
	//
	// ★ 콜백인 이유: 이 값은 **계속 변한다.** 조립 시점의 스냅숏을 박으면
	// /healthz 가 영원히 기동 직후 상태를 낸다.
	SelfUpdate func() SelfUpdateStatus

	// LedgerBackup 은 판단 원장 주기 백업의 현재 상태를 낸다. nil 이면 "배선 안 됨"으로 답한다.
	//
	// ★ SelfUpdate 와 같은 이유로 콜백이다 — 이 값은 회차마다 바뀐다.
	LedgerBackup func() LedgerBackupStatus

	// Fallback 은 REST 라우트에 안 걸린 요청을 받을 핸들러다(보통 대시보드).
	// nil 이면 JSON 404 를 낸다.
	//
	// ★ 이 옵션이 있는 이유는 화면을 **게이트 사슬 안**에 두기 위해서다.
	// 앞선 판은 바깥 mux 에서 `mux.Handle("/", webH)` 로 붙였고, 그래서 대시보드의
	// 쓰기 둘(선점 회수·항목 폐기)이 인증·한도·멱등·패닉복구·액세스로그·지표를
	// 전부 안 탔다. 토큰을 켠 배포에서 REST 는 401 을 내는데 화면 쪽은
	// 비루프백 무인증 POST 가 303 으로 통과하고 **항목이 실제로 폐기됐다**(실물 재현).
	//
	// 이 제품이 막으려는 것이 "남의 작업을 통째로 집는 사고"인데 그 사고를
	// 아무나 원격에서 낼 수 있었다. 조립을 두 자리로 나누면 한쪽만 잠기고,
	// 그 비대칭은 잠겨 있다고 믿게 만들어서 안 잠근 것보다 나쁘다.
	Fallback http.Handler

	// Screens 는 계정 화면(로그인 · 가입 · 암호 정하기 · 기기 승인 · 관리 · 결과)의 렌더러다. nil 이면 화면이 없다 - 401 은 JSON
	// 으로 접히고, 계정 화면 경로는 JSON 오류를 낸다.
	//
	// ★ Fallback 과 **같은 이유의 같은 모양**이다. 자격증명 · 쿠키 · 시도 한도를 아는 자리(여기)와 템플릿을 가진 자리
	// (internal/web)가 다른데, 화면은 게이트 사슬 안에 있어야 하므로 그 응답을 내는 것도 이 계층이다. 값 꼴은 두 꾸러미가 함께 아는
	// internal/screen 에 있다 - api 는 HTML 을 모르고, web 은 토큰을 모른다.
	//
	// ★ 상태 코드 · 보안 머리(Cache-Control · Referrer-Policy · CSP)는 이 계층이 정해 넘긴다. 렌더러는 받은 상태 코드를 그대로
	// 쓴다(미리 쓰면 렌더러가 500 을 내야 할 때 머리가 이미 나가 있다).
	Screens screen.Renderer

	// Mailer 는 초대 · 재설정 링크를 사람에게 전하는 길이다. nil 이면 mail.Screen(메일을 안 보내고 링크를 화면에 한 번 보인다)이다 -
	// 배선이 빠져도 링크가 어디로도 새지 않는 쪽이 기본값이다.
	Mailer mail.Mailer

	// Mount 는 화면 탑재 이름(`fd-<포트>-<Key>`)의 짐작할 수 없는 꼬리와 그 값이 선 시각이다(store.BoardMount - 원장에 하나). 비면
	// 프로세스마다 새 무작위 꼬리다(withDefaults) - 다시 뜨면 보드 주소가 바뀌고 옛 세션 쿠키를 옮겨 굽지 않는다(Since 영값). 운영 배선
	// (fd serve 의 serveAPIOptions)은 원장의 값을 반드시 넘긴다.
	Mount store.BoardMountKey

	// Attachments 는 첨부 저장 · 열람의 서비스다(service.OpenAttachments - fd serve 가 볼륨을 열어 넘긴다). nil 이면 첨부 자리가 없는
	// 서버다(바이트 길은 503 attachments_off).
	Attachments *service.Attachments
}

// LoginView 는 로그인 폼을 그리는 데 필요한 것 전부다(screen.Login - web 과 같은 꼴 하나다).
//
// ★ **토큰 값을 안 담는다.** 되비추면 그 값이 HTML 에 실려 나가고, web/notFound 가
// 요청 경로에 대해 세워둔 규율("소비자가 이미 아는 것을 되비추지 않는다")이 여기서 깨진다.
// Next 는 호출부가 JudgeNext 를, Action 은 JudgeLoginAction 을 이미 지난 값이다 - 렌더러가 다시 재지 않는다(두 벌은 표류한다).
type LoginView = screen.Login

func (o Options) withDefaults() Options {
	if o.Heartbeat <= 0 {
		o.Heartbeat = 20 * time.Second
	}
	if o.SSEBuffer <= 0 {
		o.SSEBuffer = 32
	}
	if o.StreamWriteTimeout <= 0 {
		o.StreamWriteTimeout = StreamWriteTimeoutDefault
	}
	if o.DeviceStreamMax <= 0 {
		o.DeviceStreamMax = DeviceStreamMaxDefault
	}
	if o.StreamDBSlots <= 0 {
		o.StreamDBSlots = StreamDBSlotsDefault
	}
	if o.DeviceUnheard <= 0 {
		o.DeviceUnheard = model.DeviceUnheardSeconds * time.Second
	}
	if o.MaxBodyBytes <= 0 {
		o.MaxBodyBytes = 1 << 20
	}
	if o.IdempotencyTTL <= 0 {
		o.IdempotencyTTL = 24 * time.Hour
	}
	if o.IdempotencyMax <= 0 {
		o.IdempotencyMax = 4096
	}
	if o.Log == nil {
		o.Log = slog.Default()
	}
	if o.Mailer == nil {
		o.Mailer = mail.Screen{}
	}
	if o.Clock == nil {
		o.Clock = func() time.Time { return time.Now().UTC() }
	}
	if o.AuthMode == "" {
		o.AuthMode = auth.ModeTransition
	}
	if o.TLS.Mode == "" {
		o.TLS.Mode = auth.TLSOff
	}
	if o.Mount.Key == "" {
		o.Mount = store.BoardMountKey{Key: ephemeralMountKey()}
	}
	return o
}

// server 는 표면 하나다. 상태는 전부 여기 모인다.
type server struct {
	svc  *service.Service
	st   *store.Store
	log  *slog.Logger
	opt  Options
	hub  *Hub
	met  *metrics
	idem *idemStore
	lim  *limiter
	now  func() time.Time
	// disp 는 작업자 run 표시 표면이다(display.go - 업무 한도 · 인증 · 원장 풀과 따로).
	disp displaySurface

	// deviceIssue · devicePollBudget · devicePoll 은 기기 코드 흐름의 자격증명 이전 한도다(device_limit.go). 일반 한도(lim)와 달리
	// 늘 켜져 있다.
	deviceIssue       *limiter
	deviceIssueGlobal *limiter
	devicePollBudget  *devicePollBudget
	devicePoll        *devicePollGate
	// attempts 는 자격증명 이전 화면(로그인 · 가입 · 재설정 · 기기 승인 코드)의 시도 한도와 암호 해시 자리다(attempt_limit.go).
	attempts *attemptGate
	// obs 는 관측 올리기의 기기당 한도 · 동시 자리다(handlers_observations.go - 본문을 읽기 전에 잡는다).
	obs *obsGuard
	// transportAlarm 은 전송 거절 로그의 인계철선이다(withTransport - 이유마다 처음 한 번 + 한 시간에 많아야 한 번).
	transportAlarm *alarmGate

	// mux 는 라우팅 표다. 게이트가 **mux 에 닿기 전에** 되돌아 나갈 때
	// 라우트 라벨을 스스로 풀기 위해 보관한다 — 아래 resolveRoute 참조.
	mux *http.ServeMux

	// draining 은 **서버가 종료 중이다**는 사실이다. Drain() 이 닫고, 수명이 정해지지
	// 않은 응답(지금은 SSE 하나)이 이것으로 빠져나온다.
	//
	// ★ 이 사실을 **요청 컨텍스트로 나르지 않는다.** 그것이 이 자리의 결함이었다 —
	// BaseContext 가 serveCtx 였을 때 "서버가 종료 중이다"와 "이 요청은 그만둬도 된다"가
	// 한 값으로 접혔고, 그래서 드레인이 마무리 대신 절단이었다. 두 사실은 채널이 다르다.
	//
	// ★ **수명이 정해지지 않은 응답을 새로 만들면 이 채널을 봐야 한다.** 안 보면 그
	// 핸들러 하나가 셧다운 유예를 통째로 쓴다 — srv.Shutdown 은 요청 컨텍스트를 안 끊으므로
	// 스트림이 스스로 나가는 다른 길이 없다. 컴파일러가 이것을 못 잡는다(Go 에는 "이 채널을
	// select 해야 한다"를 강제할 수단이 없다). 대신 유예를 넘기면 ERROR 가 뜨고, 넘기지
	// 않아도 "서버 종료" 의 drain_ms 가 그 값이 자라는 것을 말한다.
	//
	// ★ 통지는 **select 에 앉아 있는 핸들러에게만** 닿는다. w.Write 안에서 막힌 스트림
	// (수신 윈도가 찬 죽은 피어)은 이 채널로도, 요청 컨텍스트 취소로도 못 깨운다 —
	// 오늘도 그렇고 고친 뒤에도 그렇다. 그것을 푸는 것은 유예 만료 뒤의 srv.Close() 하나다.
	// 그래서 유예 초과 ERROR 는 "계약 위반"과 "죽은 피어" 둘 다를 뜻할 수 있다
	// (후속: fd-sse-write-deadline-unbounded).
	draining  chan struct{}
	drainOnce sync.Once

	// gate 는 요청 → 주체 판정이다(Options.Authenticator 또는 기본 auth.Gate).
	gate auth.Authenticator

	// streamSem 은 기기 스트림 DB 일의 자리다(Options.StreamDBSlots). streamInflight · streamPeak 는 그 안의 동시 수와 최고치다(시험 · 진단).
	streamSem      chan struct{}
	streamInflight atomic.Int32
	streamPeak     atomic.Int32
	// streamBudget 는 스트림 DB 일 하나의 기한이다(streamDBBudget - 시험이 줄인다).
	streamBudget time.Duration
	// dropSignal 은 시험의 끼움 자리다: 커밋 뒤 신호를 받자마자 불려 참이면 그 신호를 버린다(운영은 nil). 신호를 잃은 커밋을 전체 맞추기 ·
	// ping 재인가가 메우는지 재는 길이다.
	dropSignal func(store.CommitSignal) bool
	// slotWait 는 시험의 관측 자리다: 스트림 DB 일이 자리(streamSem)를 얻으려 들기 직전에 불린다(운영은 nil). 자리가 다 찬 시험이
	// 「대기에 앉았다」를 잠자기 대신 이것으로 기다린다.
	slotWait func()
	// ticker 는 시험의 끼움 자리다: nil 이 아니면 기기 스트림이 박자(Heartbeat 티커) 대신 이것이 낸 채널에서 박자를 받고 끝에 그 멈춤을
	// 부른다(운영은 nil - beatTicker). 스트림마다 승격 직후 한 번 부른다. 시험이 박자 하나를 직접 일으켜 그 박자의 재인가를 잰다.
	ticker func(period time.Duration) (<-chan time.Time, func())
}

// resolveRoute 는 이 요청의 라우트 라벨을 낸다.
//
// ★ r.Pattern 은 **mux 가 매칭한 뒤에야** 채워진다. 그래서 멱등·인증처럼 mux 앞에서
// 되돌아 나가는 게이트의 응답은 라벨이 전부 `<METHOD> unmatched` 가 됐다 —
// 재생(201)·충돌(409)·키 없음(400) 셋 다.
//
// 이 레포의 로그 규율은 "route 는 메트릭 라벨과 **같은 문자열**"이다. 그 결선이 여기서 끊기면
// 아웃박스 재생 구간처럼 **정의상 재시도가 몰리는 트래픽**이 통째로 unmatched 로 뭉쳐,
// 어느 라우트가 재생되는지를 지표로 볼 수 없다.
//
// mux.Handler 는 매칭만 하고 핸들러를 부르지 않으므로 부작용이 없다.
func (s *server) resolveRoute(r *http.Request) string {
	if p := strings.TrimSpace(r.Pattern); p != "" && p != "/" {
		return RoutePattern(p, r.Method)
	}
	if s.mux != nil {
		if _, pattern := s.mux.Handler(r); pattern != "" {
			return RoutePattern(pattern, r.Method)
		}
	}
	return RoutePattern("", r.Method)
}

// Drain 은 수명이 정해지지 않은 응답에 종료를 알린다. 여러 번 불러도 안전하다.
//
// ★ goroutine 도 채널도 **새로 만들지 않는다** — 닫기 한 번이다. 그래서 join 할 것이
// 없고 이 호출은 못 매달린다. 통지를 받은 핸들러가 실제로 나갔는지의 판정자는
// srv.Shutdown 하나다("커넥션이 유휴가 됐는가"). 여기서 세지 않는다 — 판정자가 둘이면
// 반드시 어긋나고, 그때 어느 쪽이 정본인지 말해 주는 것이 없다.
//
// ★ 허브에도 드레인을 표시한다(Hub.Drain) - 열린 스트림은 끝 표시를 받고(select 에 앉은 처리기는 그 신호로, 쓰기에서 막힌 처리기는 관문이
// 당긴 기한으로 나온다), 그 뒤의 등록 · 승격은 머리 전에 503 이다.
// ★ 첨부에도 드레인을 표시한다(service.Attachments.Drain) - 그 뒤 새 올리기는 본문 전에 503 attachment_draining 이고, 진행 중인 올리기는
// 끝까지 간다(볼륨 잠금은 그것들이 끝난 뒤 Close 가 푼다).
func (s *server) Drain() {
	s.drainOnce.Do(func() {
		close(s.draining)
		s.hub.Drain()
		s.opt.Attachments.Drain()
	})
}

// Handler 는 조립된 표면이다 — http.Handler 이면서 **종료를 통지받는다.**
//
// Serve 가 http.Handler 를 안 받는 이유: SSE 는 요청 컨텍스트로 안 끝난다(이 축의 전부다).
// 통지 경로를 타입 단언(`if d, ok := h.(interface{ Drain() })`)으로 두면 누가 핸들러를
// 한 겹 감싸는 순간 **조용히** 사라지고, 그 결과는 "모든 종료가 유예를 통째로 쓴다"는
// 침묵한 회귀다. 원칙 ① 그대로 — 검사가 아니라 **넘길 수 없다는 부재**로 막는다.
type Handler interface {
	http.Handler
	Drain()
}

// surface 는 게이트 사슬과 종료 통지를 한 값으로 묶는다.
//
// ★ *server 에 ServeHTTP 를 달지 않는다. 달면 **사슬을 안 탄 핸들러**가 Handler 로
// 새는 길이 생긴다 — newServer 만 부르는 시험의 결과가 그대로 Handler 를 만족하게 되고,
// 컴파일은 통과하는데 인증·멱등·한도가 전부 빠진 표면이 조립된다.
type surface struct {
	http.Handler // 게이트 사슬
	srv          *server
}

func (f surface) Drain() { f.srv.Drain() }

// generalOptionsToHandler 는 Serve 가 OPTIONS * 를 net/http 의 기본 응답(처리기 없이 빈 200) 대신 처리기 사슬로 보내는가다.
// plaintext-private 만 참이다 - 그 모드의 약속은 「모든 요청이 전송 관문을 지난다」라, 범위 밖 · 받지 않는 Host 의 OPTIONS * 도 403 과
// 계수를 받아야 한다. 다른 모드는 옛 동작 그대로다.
func (f surface) generalOptionsToHandler() bool { return f.srv.opt.TLS.Mode == auth.TLSPlainPrivate }

// NewServer 는 라우팅과 게이트를 얹은 핸들러를 만든다.
//
// 라우팅은 표준 http.ServeMux 의 메서드·패턴 문법이다(Go 1.22+). 프레임워크가 없다 —
// 라우트 패턴 문자열이 그대로 액세스 로그와 /metrics 의 라벨이 되므로,
// 라우터가 그 문자열을 돌려주는 것 자체가 이 계층이 필요로 하는 기능의 전부다.
func NewServer(svc *service.Service, opt Options) Handler {
	s := newServer(svc, opt)
	return surface{Handler: s.handler(), srv: s}
}

// handler 는 라우팅 표를 짓고(s.mux) 게이트 사슬로 감싼다. 운영(NewServer)과 시험이 같은 배선을 쓴다 - 시험이 사슬만 따로 지으면
// s.mux 가 비어 mux 로 라우트를 고르는 게이트(멱등 재생의 인가 · 라우트 라벨)가 시험에서만 다른 길로 간다.
func (s *server) handler() http.Handler {
	s.mux = s.routes()
	return s.chain(s.mux)
}

// hubClock 은 허브의 시계다: 서비스가 있으면 서비스 시계다 - 허브의 탄생 · 붙은 시각을 관측의 받은 시각(handlePutObservation 이
// 허브의 Stamp 로 찍는다)과 견주므로 세 시각이 서비스 시계에서 한 줄로 나와야 한다. 서비스 없는 조립은 api 시계다.
func hubClock(svc *service.Service, clock func() time.Time) func() time.Time {
	if svc != nil {
		return svc.Now
	}
	return clock
}

// newServer 는 상태만 만든다. 라우팅과 분리한 이유는 시험이 **같은 게이트 사슬**에
// 다른 핸들러를 끼워 넣을 수 있어야 하기 때문이다 — 패닉 복구처럼 정상 라우트로는
// 만들 수 없는 축이 있고, 그 축을 시험용 사슬로 따로 조립하면 시험이 사본을 단정하게 된다.
func newServer(svc *service.Service, opt Options) *server {
	opt = opt.withDefaults()
	// ★ service.name 을 여기서 덧칠하지 않는다. 그 필드는 **프로세스 진입점 하나**가 건다
	//   (cmd/fd 의 newLoggerNamed). 라이브러리 계층이 각자 덧칠하면 JSON 한 줄에 같은 키가
	//   여러 번 들어가고, 중복 키의 처리는 파서마다 다르다 — 수집기 판올림 한 번에
	//   "어느 프로세스가 무엇을 했나"라는 축이 조용히 사라진다.
	s := &server{
		svc:      svc,
		log:      opt.Log,
		opt:      opt,
		draining: make(chan struct{}),

		hub:  NewHub(opt.SSEBuffer, hubClock(svc, opt.Clock)),
		met:  newMetrics(),
		idem: newIdemStore(opt.IdempotencyTTL, opt.IdempotencyMax, opt.Clock),
		lim:  newLimiter(opt.RatePerMinute, opt.Burst, opt.Clock),
		now:  opt.Clock,
		disp: newDisplaySurface(opt),

		deviceIssue:       newLimiter(deviceIssuePerMinute, deviceIssueBurst, opt.Clock),
		deviceIssueGlobal: newLimiter(deviceIssueGlobalPerMinute, deviceIssueGlobalBurst, opt.Clock),
		devicePollBudget:  newDevicePollBudget(opt.Clock),
		devicePoll:        newDevicePollGate(),
		attempts:          newAttemptGate(opt.Clock),
		transportAlarm:    newAlarmGate(transportAlarmEvery),
		obs:               newObsGuard(opt.Clock),
	}
	if svc != nil {
		svc.AttachObsShadowStream(s.hub.StreamSnapshot) // 관측 그림자의 「조용함」 확인(꺼져 있으면 아무것도 안 한다)
	}
	s.idem.log = opt.Log
	s.hub.lim.devices = opt.DeviceStreamMax
	s.streamSem = make(chan struct{}, opt.StreamDBSlots)
	s.streamBudget = streamDBBudget
	if svc != nil {
		s.st = svc.Store()
		// 멱등 기록의 영속 계층. Store 가 없으면(시험의 대조 조립) 메모리 전용으로 돈다.
		if s.st != nil {
			s.idem.db = s.st
			// 원장 쓰기의 커밋 뒤 신호(새 알림 깨우기 · 자격증명 끝)와 그 COMMIT 직전의 끝 보류를 이 표면의 허브가 받는다.
			s.st.OnPrepare(s.onPrepare)
			s.st.OnCommit(s.onCommit)
		}
	}
	s.gate = s.authenticator()
	return s
}

// onCommit 은 원장 쓰기의 커밋 뒤 신호를 허브로 옮긴다: 끝난 자격증명의 열린 스트림을 끊고(먼저) 새 알림을 받은 계정의 기기 스트림을
// 깨우고, 새 시도 · 재임대를 받은 기기의 스트림에 계획 다시 읽기를 알린다(계정 계획 신호 CommitSignal.Plan 은 계획기가 따로 듣는다). 끊은 수를 돌려준다(철회 응답의 streams_cut). 커밋 길에서 불리므로 막지 않는다 - 허브 잠금 안의 순회와 막지 않는 보내기뿐이다.
func (s *server) onCommit(sig store.CommitSignal) int {
	if s.dropSignal != nil && s.dropSignal(sig) {
		return 0
	}
	n := 0
	for _, e := range sig.Ends {
		n += s.hub.End(e)
	}
	if len(sig.Wake) > 0 {
		s.hub.Wake(sig.Wake, sig.At)
	}
	if len(sig.WakePlan) > 0 {
		s.hub.WakePlan(sig.WakePlan)
	}
	return n
}

// onPrepare 는 자격증명 쓰기가 COMMIT 을 보내기 직전에 그 끝들이 고르는 스트림을 보류한다(새 프레임 · 승격 멈춤). 돌려준 풀기는 결말 뒤에
// 한 번 불린다 - 커밋이면 끊기(onCommit) 뒤라 기다리던 쓰기는 끝 표시로 깨고, 확정 롤백이면 그대로 이어 쓴다. 전역 쓰기 잠금 안에서 불리므로
// 허브 잠금 안의 순회뿐이다.
func (s *server) onPrepare(ends []store.CredentialEnd) func() {
	holds := make([]*endHold, 0, len(ends))
	for _, e := range ends {
		holds = append(holds, s.hub.Hold(EndMatch(e)))
	}
	return func() {
		for _, h := range holds {
			s.hub.Release(h)
		}
	}
}

// authenticator 는 주입된 판정기, 없으면 원장으로 만든 기본 판정기다. 원장이 없는 조립(시험의 대조 조립)은 계정 자격증명을
// 모두 거절한다 - nil 포인터를 인터페이스에 담으면 「원장이 있다」로 읽혀 조회에서 터진다.
func (s *server) authenticator() auth.Authenticator {
	if s.opt.Authenticator != nil {
		return s.opt.Authenticator
	}
	var dir auth.Directory
	if s.st != nil {
		dir = s.st
	}
	return auth.NewGate(s.opt.AuthMode, s.opt.Token, dir, s.opt.Clock)
}

// routes 는 표면 목록이다. 설계 §6 의 REST 표와 1:1 이다.
func (s *server) routes() *http.ServeMux {
	mux := http.NewServeMux()

	// 세션 — D 계층. 사람이 branch·head·sha 를 적을 자리가 **없다**(설계 §5).
	mux.HandleFunc("POST /api/v1/sessions", s.handleOpenSession)
	mux.HandleFunc("GET /api/v1/sessions", s.handleFindSession)
	mux.HandleFunc("PATCH /api/v1/sessions/{id}", s.handlePatchSession)
	mux.HandleFunc("POST /api/v1/sessions/{id}/signals", s.handleSignal)
	mux.HandleFunc("POST /api/v1/sessions/{id}/workspaces", s.handleWorkspace)
	// 옛 훅 호환 — 아무것도 안 든 카드의 cc 를 옮긴다(지금 훅은 안 부른다 - /clear 는 새 카드).
	mux.HandleFunc("POST /api/v1/sessions/{id}/rekey", s.handleRekey)
	// 훅 전용 — /clear 로 끝난 대화의 카드를 아무것도 안 들었을 때만 닫는다(service.CloseIdle).
	mux.HandleFunc("POST /api/v1/sessions/{id}/close-idle", s.handleCloseIdle)
	// 훅 · fd agent 전용 — 기기가 본 대화(방문)의 끝을 적는다(표시 · 계측 전용 - 방문 · 선점 · 넘겨받기 자격을 안 바꾼다). 기기 토큰만.
	mux.HandleFunc("POST /api/v1/conversations/ended", s.handleConversationEnded)
	// 처방은 턴마다 돈다. **세션 카드 파생을 안 도는 표면이다** — /notices 와 같은 이유(설계 §6).
	mux.HandleFunc("POST /api/v1/sessions/{id}/prescriptions", s.handlePrescriptions)
	// 수신함: 그 프로젝트의 내 알림(view=notifications 하나 - 계약은 handlers_inbox.go 머리말). 알림 표면이라 계정 기기 토큰만.
	mux.HandleFunc("GET /api/v1/inbox", s.handleInbox)
	// 알림 원장(handlers_notification.go) - 계정 기기 토큰만.
	mux.HandleFunc("GET /api/v1/notifications", s.handleListNotifications)
	mux.HandleFunc("GET /api/v1/notifications/{id}", s.handleGetNotification)
	mux.HandleFunc("POST /api/v1/notifications/{id}/ack", s.handleAckNotification)
	// 기기 API - fd agent 의 원장 초인종(handlers_device.go). 모두 계정 기기 토큰만, 기기는 토큰에서만.
	mux.HandleFunc("POST /api/v1/notifications/{id}/delivered", s.handleReportAttempts)
	mux.HandleFunc("PUT /api/v1/devices/self/sessions", s.handlePutDeviceSessions)
	mux.HandleFunc("GET /api/v1/devices/self/attempts", s.handleDeviceAttempts)
	// 기기 SSE(handlers_stream.go) - 계정 기기 토큰만. 새 알림을 그 계정의 기기에 알리는 빠른 길이고 정본은 위 목록이다.
	mux.HandleFunc("GET /api/v1/stream", s.handleStream)

	// 큐 — Q 계층.
	mux.HandleFunc("GET /api/v1/items/next", s.handleNextItem)
	// 항목 하나를 **읽는다**(선점하지 않는다 — 그래서 닫힌 항목도 준다).
	//
	// ★ `/items/next` 와 안 부딪힌다. Go 1.22 의 ServeMux 는 리터럴이 와일드카드를
	//   이기므로 `GET /items/next` 가 늘 먼저 걸린다 — 등록 순서와 무관하다.
	mux.HandleFunc("GET /api/v1/items/{id}", s.handleShowItem)
	// 닫힌 항목 목록(읽기). 열린 항목은 dashboard.json 의 open_items 가 정본이라 여기 없다.
	mux.HandleFunc("GET /api/v1/items", s.handleListClosedItems)
	mux.HandleFunc("POST /api/v1/items", s.handleAddItem)
	// 카드 칸(decision · lines)이 있는 쓰기의 전용 경로 셋 - 옛 서버는 404 no_route = 쓰기 0(card_convention.go).
	mux.HandleFunc("POST /api/v1/items/card", s.handleAddItemCard)
	mux.HandleFunc("POST /api/v1/items/{id}/finish/card", s.handleFinishItemCard)
	mux.HandleFunc("POST /api/v1/items/{id}/amend/card", s.handleAmendItemCard)
	mux.HandleFunc("POST /api/v1/items/{id}/claim", s.handleClaimItem)
	mux.HandleFunc("POST /api/v1/items/{id}/claim/release", s.handleReclaimClaim)
	// 넘겨받기(같은 창의 다음 대화가 앞 대화의 선점 하나를) - 전용 경로라 옛 서버에서는 404 = 실행 안 됨(claim 경로에 칸을 두면 옛 서버가
	// 칸을 버리고 빈 항목을 선점한다).
	mux.HandleFunc("POST /api/v1/items/{id}/take", s.handleTakeItem)
	// 반납은 항목 id 가 **선택**이라 경로에 안 싣는다 — 세션이 쥔 전부가 대상일 수 있다.
	// 회수와 경로를 가른 것도 의도다: 두 축은 방벽이 서로 반대라 한 손잡이에 얹으면 뜻이 흐려진다.
	mux.HandleFunc("POST /api/v1/claims/leave", s.handleLeaveClaim)
	mux.HandleFunc("POST /api/v1/items/{id}/finish", s.handleFinishItem)
	// 물은 세션 넘기기(handlers_handoff.go) - 사람 표면이다(세션 칸이 없다). 서버 보드의 /ui/handoff 와 같은 처리다.
	mux.HandleFunc("POST /api/v1/handoffs", s.serveHandoff)
	mux.HandleFunc("GET /api/v1/receivers", s.serveReceivers) // 넘길 후보 읽기 - 서버 보드의 /ui/receivers.json 과 같은 처리다
	mux.HandleFunc("POST /api/v1/items/{id}/move", s.handleMoveItem)
	// 꼬리표. 고칠 수 있는 축은 이 하나뿐이다 — move·after/cut 과 같은 전용 동사다.
	mux.HandleFunc("POST /api/v1/items/{id}/label", s.handleLabelItem)
	// 담당자. 해도 되는지는 service.CanAssign(소유자 · 관리자 · 지금 담당자)이다.
	mux.HandleFunc("POST /api/v1/items/{id}/assign", s.handleAssignItem)
	// 사람 동작(칸반의 고르기 · 했어 · 옮기기 · 댓글) - 꼬리표와 노트를 한 Tx 에서, 화면이 본 표지와 맞대고. handlers_items.go 의 actRequest.
	mux.HandleFunc("POST /api/v1/items/{id}/act", s.handleHumanAct)
	// 보드 답의 전달 보고(handlers_delivery.go) - 받을 대화의 훅이 출력 시도 · 수령을 적는다(수령은 묻기 카드 닫기와 한 Tx).
	mux.HandleFunc("POST /api/v1/deliveries/{id}/emitted", s.handleDeliveryEmitted)
	mux.HandleFunc("POST /api/v1/deliveries/{id}/received", s.handleDeliveryReceived)
	// 본문 제자리 수정. 축은 title·body·paths 셋뿐이다 — handlers_items.go 의 amendRequest 참고.
	mux.HandleFunc("POST /api/v1/items/{id}/amend", s.handleAmendItem)
	// 조건부 개정(fd attach --backfill 전용) - 지금 본문 해시가 기대값일 때만. 옛 서버에는 이 경로가 없어 쓰기가 404 로 실패한다.
	mux.HandleFunc("POST /api/v1/items/{id}/amend/conditional", s.handleConditionalAmend)
	// 선행 절단. DELETE 가 아니라 POST 인 이유는 handlers_items.go 의 cutAfterRequest 에 있다.
	mux.HandleFunc("POST /api/v1/items/{id}/after/cut", s.handleCutAfter)

	// 랜딩 레인 — 순서와 배타. 셋(서기·보고·이탈)이 한 라우트인 이유는 handlers_landing.go 에 있다.
	mux.HandleFunc("POST /api/v1/landing", s.handleLand)
	mux.HandleFunc("POST /api/v1/landing/rows/{id}/release", s.handleReleaseLaneRow)
	mux.HandleFunc("GET /api/v1/landing/queue", s.handleLandingQueue)

	// 판단 — J 계층. **추가 전용**이라 PUT·DELETE 가 없다.
	mux.HandleFunc("POST /api/v1/judgments", s.handleAddJudgment)
	mux.HandleFunc("GET /api/v1/judgments", s.handleSearchJudgments)

	// 발번·스냅숏.
	mux.HandleFunc("POST /api/v1/counters/{name}/next", s.handleCounter)
	mux.HandleFunc("GET /api/v1/snapshots/{key}", s.handleGetSnapshot)
	mux.HandleFunc("PUT /api/v1/snapshots/{key}", s.handlePutSnapshot)

	// 프로젝트 축. 화면 없이(fd project ls) 등록된 프로젝트와 그 실적을 보는 유일한 길이다.
	mux.HandleFunc("GET /api/v1/projects", s.handleListProjects)
	// 등록 · 지문 대조(`fd project register`) - 프로젝트 키를 저장소의 루트 커밋 · 원격 주소에 묶는다. 등록된 키라야 소유자 밖 기기가 세션을 연다.
	mux.HandleFunc("POST /api/v1/projects", s.handleRegisterProject)
	mux.HandleFunc("GET /api/v1/projects/{id}", s.handleGetProject)
	// 이 기기의 세션이 열렸던 워크트리(`fd project register --suggest`) - 디스크를 훑지 않는 등록 제안의 재료다.
	mux.HandleFunc("GET /api/v1/worktrees/seen", s.handleDeviceWorktrees)
	// 잔해 삭제 — 이 계획에서 유일하게 되돌릴 수 없는 표면이다. 안전판은 service 가 쥔다.
	mux.HandleFunc("POST /api/v1/projects/{id}/remove", s.handleRemoveProject)
	// 서브 프로젝트 정의(프로젝트 안의 이름 붙은 경로 범위)와 그 개정 이력. 쓰기는 개정을 하나 남긴다(추가 전용).
	mux.HandleFunc("GET /api/v1/projects/{id}/subprojects", s.handleListSubprojects)
	mux.HandleFunc("POST /api/v1/projects/{id}/subprojects", s.handleReviseSubprojects)
	mux.HandleFunc("POST /api/v1/items/{id}/subproject", s.handleSubprojectPin)
	// 카드의 부모를 바꾸거나 뗀다(사람 전용 - MCP 도구 없음). 계정 주체만(service.CanSetItemParent), 멱등은 업무 트랜잭션.
	mux.HandleFunc("POST /api/v1/items/{id}/parent", s.handleItemParent)

	// 첨부(handlers_attachments.go). PUT 은 스트리밍이라 멱등 본문 읽기 밖이다(JudgeOwnBodyWrite). /att/ 는 화면 경로라 쿠키로도 읽는다.
	// 기기 관측(handlers_observations.go). 처리기가 본문을 스스로 읽는다 - 멱등 밖(JudgeOwnBodyWrite), Idempotency-Key 를 안 받는다.
	mux.HandleFunc("PUT /api/v1/observations", s.handlePutObservation)
	// 관측 그림자 합산(handlers_observations.go) - 계정에 묶인 관리자만(service.CanReadObsShadow). 읽기만 한다.
	mux.HandleFunc("GET /api/v1/observations/shadow", s.handleGetObsShadow)
	mux.HandleFunc("PUT /api/v1/attachments/{sha}", s.handlePutAttachment)
	mux.HandleFunc("HEAD /api/v1/attachments/{sha}", s.handleHeadAttachment)
	mux.HandleFunc("POST /api/v1/attachments/refs", s.handleRefillAttachments)
	mux.HandleFunc("GET /api/v1/attachments", s.handleAttachmentLimits)
	mux.HandleFunc("GET /api/v1/attachments/legacy/items", s.handleLegacyItems)
	mux.HandleFunc("GET /att/{sha}", s.handleGetAtt)

	// 화면·알림·진단.
	mux.HandleFunc("GET /api/v1/dashboard.json", s.handleDashboard)
	// 서버 보드의 화면 데이터(handlers_ui.go). 화면 경로(/ui/ - JudgeScreenPath)라 쿠키로 읽는다. 페이지(GET /)는 Fallback(web)이 낸다.
	mux.HandleFunc("GET /ui/projects.json", s.handleUIProjects)
	mux.HandleFunc("GET /ui/board.json", s.handleUIBoard)
	mux.HandleFunc("GET /ui/item.json", s.handleUIItem)
	mux.HandleFunc("GET /ui/receivers.json", s.serveReceivers)
	mux.HandleFunc("GET /ui/progress.json", s.handleUIProgress)
	mux.HandleFunc("GET /ui/judgments.json", s.handleUIJudgments)
	mux.HandleFunc("GET /ui/decisions.json", s.handleUIDecisions)
	mux.HandleFunc("GET /ui/subprojects.json", s.handleUISubprojects)
	mux.HandleFunc("GET /ui/query.json", s.handleUIQuery)
	mux.HandleFunc("GET /ui/timeline.json", s.handleUITimeline)
	mux.HandleFunc("GET /ui/stats.json", s.handleUIStats)
	mux.HandleFunc("GET /ui/views.json", s.handleUIViews)
	// 서버 보드의 화면 쓰기(handlers_ui.go) - 새 쓰기 길이 아니다: REST 와 같은 서비스를 같은 처리 함수로 부른다. /ui/ 라 출처 대조 ·
	// 화면 주체(브라우저 쿠키만 - auth.JudgeScreenWriter)를 함께 탄다.
	mux.HandleFunc("POST /ui/act", s.handleUIAct)
	mux.HandleFunc("POST /ui/assign", s.handleUIAssign)
	mux.HandleFunc("POST /ui/add", s.handleUIAdd)
	mux.HandleFunc("POST /ui/project-view", s.handleUIProjectView)
	mux.HandleFunc("POST /ui/reclaim", s.handleUIReclaim)
	mux.HandleFunc("POST /ui/lane-release", s.handleUILaneRelease)
	mux.HandleFunc("POST /ui/drop", s.handleUIDrop)
	mux.HandleFunc("POST /ui/parent", s.handleUIParent)
	mux.HandleFunc("POST /ui/handoff", s.serveHandoff)
	mux.HandleFunc("POST /ui/subprojects", s.handleUIReviseSubprojects)
	mux.HandleFunc("POST /ui/views", s.handleUIReviseView)
	mux.HandleFunc("POST /ui/view-prefs", s.handleUIViewPrefs)
	mux.HandleFunc("GET /api/v1/notices", s.handleNotices) // 꼬리 전용. 세션 카드 파생을 안 돈다
	mux.HandleFunc("GET /api/v1/asks", s.handlePastAsks)   // 옛 대화 몫 물음(SessionStart(clear) 배너) - handlers_asks.go
	mux.HandleFunc("GET /api/v1/events", s.handleEvents)
	mux.HandleFunc("GET /events", s.handleEvents) // 짧은 별칭. 화면이 이걸 문다
	mux.HandleFunc("GET /healthz", s.handleHealthz)
	mux.HandleFunc("GET /metrics", s.handleMetrics)

	// 화면 로그인. **게이트 앞에서 갈라진다**(withAuth·withIdempotency 가 함께 보는
	// JudgePreSessionPath) — 로그인이 게이트 뒤에 있으면 로그인하려면 이미 로그인돼 있어야 한다.
	mux.HandleFunc("POST /admin/bootstrap", s.handleBootstrap)
	mux.HandleFunc("POST /api/v1/devices/{id}/revoke", s.handleRevokeDevice)
	mux.HandleFunc("PATCH /api/v1/admin/accounts/{id}", s.handleSetAccountDisabled)
	// 기기 로그인(`fd login`). 코드 내기 · 교환은 자격증명 이전이라 게이트 앞이다(JudgePreSessionPath). 경로는 글자 그대로 적는다
	// (라우트 표 시험이 리터럴만 읽는다) - DeviceCodePath · DeviceTokenPath 와 같은 글자인지는 TestDeviceRoutesUseTheirConstants 가 잰다.
	mux.HandleFunc("POST /api/v1/device/code", s.handleDeviceCode)
	mux.HandleFunc("POST /api/v1/device/token", s.handleDeviceToken)
	mux.HandleFunc("GET /api/v1/whoami", s.handleWhoAmI)
	mux.HandleFunc("GET /api/v1/devices", s.handleListDevices)

	mux.HandleFunc("GET /login", s.handleLogin)
	mux.HandleFunc("POST /login", s.handleLogin)
	mux.HandleFunc("POST /logout", s.handleLogout)

	// 계정 화면(account_screens.go). 초대 · 재설정은 자격증명 이전이라 게이트 앞이다(JudgePreSessionPath - 경로의 토큰이 자격증명이다).
	// 기기 승인 · 관리는 화면 세션(쿠키)으로 연다(JudgeScreenPath) - 관리자 계정의 기기 토큰으로는 못 연다(auth.JudgeAccountScreen).
	mux.HandleFunc("GET /invite/{token}", s.handleInviteForm)
	mux.HandleFunc("POST /invite/{token}", s.handleInviteAccept)
	mux.HandleFunc("POST /invite", s.handleInviteAccept) // 토큰은 숨은 칸 - 탑재 안의 한 마디 경로라 쿠키가 탑재 범위에 앉는다(linkForm)
	mux.HandleFunc("GET /reset/{token}", s.handleResetForm)
	mux.HandleFunc("POST /reset/{token}", s.handleResetConsume)
	mux.HandleFunc("POST /reset", s.handleResetConsume)
	mux.HandleFunc("GET /device", s.handleDeviceScreen)
	mux.HandleFunc("POST /actions/device/preview", s.handleDevicePreview)
	mux.HandleFunc("POST /actions/device/approve", s.handleDeviceApprove)
	mux.HandleFunc("GET /admin", s.handleAdminScreen)
	mux.HandleFunc("POST /actions/admin/invite", s.handleAdminInvite)
	mux.HandleFunc("POST /actions/admin/invite-revoke", s.handleAdminInviteRevoke)
	mux.HandleFunc("POST /actions/admin/account-role", s.handleAdminAccountRole)
	mux.HandleFunc("POST /actions/admin/account-disable", s.handleAdminAccountDisable)
	mux.HandleFunc("POST /actions/admin/reset-link", s.handleAdminResetLink)
	mux.HandleFunc("POST /actions/admin/device-revoke", s.handleAdminDeviceRevoke)
	mux.HandleFunc("POST /actions/admin/project-remove", s.handleAdminProjectRemove)
	mux.HandleFunc("POST /actions/admin/attachment-purge", s.handleAdminAttachmentPurge)
	mux.HandleFunc("POST /actions/admin/attach-limits", s.handleAdminAttachLimits)

	// 못 맞춘 요청. Fallback 이 있으면 그쪽으로 넘기고, 없으면 JSON 404 다.
	// 기본 404 는 평문이라 클라이언트가 오류 본문을 파싱하는 경로가 두 벌이 된다.
	//
	// ★ Fallback 도 이 mux 안에 있으므로 chain() 의 게이트를 **전부** 탄다.
	// 바깥 mux 에서 붙이면 그 사슬을 통째로 우회한다.
	if s.opt.Fallback != nil {
		mux.Handle("/", s.opt.Fallback)
	} else {
		mux.HandleFunc("/", s.handleUnmatched)
	}

	return mux
}

// chain 은 게이트를 순서대로 감싼다. **순서가 계약이다.**
//
//	mount — 화면 탑재(/fd-<포트>-<꼬리>/ - mount.go)를 벗기고 문맥에 적고 Referrer-Policy 를 단다. 그 아래 모든 층은 탑재 없는 경로를 본다
//	secretPaths — 토큰을 싣는 경로(/invite/<토큰> · /reset/<토큰>)면 어느 층의 응답이든 no-store · strict-origin 을 단다.
//	              그래서 맨 바깥이다(꼴 판정은 아래 secretShape)
//	screenHeaders — 서버 보드(/ui/* · 보드 페이지 "/")면 어느 층의 응답이든 no-store · nosniff(보드 페이지는 COOP · COEP 도)를
//	              단다(ScreenHeaders) - 재생 · 401 · 출처 403 · 전송 거절도 처리기를 안 타므로 그 앞이다
//	attachmentMark - 첨부 경로 묶음이면 어느 층의 응답이든 능력 머리 Fd-Attachments 를 단다(같은 까닭으로 앞이다)
//	requestID  — 상관키를 만든다. 401·429 응답에도 실린다
//	 transport — 403. FD_TLS=proxy 의 신뢰 프록시 밖 연결, plaintext-private 의 범위 밖 피어 · 전달 머리 · 받지 않는 Host
//	             (auth.JudgeTransport). 자격증명을 보기 전이다. 로그 줄은 이유마다 인계철선 하나(계수가 정본). 처리기를 타는
//	             모든 요청이 여기를 지난다 - net/http 가 처리기 전에 답하는 것(Host 가 둘 · 문법 밖 Host 의 400)만 예외고,
//	             OPTIONS * 는 plaintext-private 에서 처리기로 보낸다(Serve 의 DisableGeneralOptionsHandler)
//	  secretShape - 토큰을 싣는 경로의 정규화 안 된 꼴 · 토큰 한 마디가 아닌 깊이는 404 다(mux 의 정규화 리다이렉트 · 401 폼의
//	              next 가 토큰을 되싣는다). 전송 관문 안이라 범위 밖 요청은 404 가 아니라 403 이다
//	  mountSlash - 끝 / 없는 탑재 이름을 탑재 뿌리로 303(JudgeMountSlash). 이름을 이미 아는 요청자라 인증 앞이다
//	  rateLimit — 429. 로그 줄 없음(초과 트래픽이 그대로 로그 증폭이 된다)
//	    auth    — 401(원장 장애는 503). 로그 줄 없음. 통과한 주체를 ctx 에 싣는다
//	     mountRedirect - 통과한 요청자의 탑재 밖 화면 페이지 · 머리 없는 첨부 GET · HEAD 를 303 으로 탑재 안으로(JudgeMountRedirect).
//	                     자격증명 없는 요청자는 auth 의 401 자리에서 이름 없는 안내(landing)를 받는다 - 탑재 이름을 알리지 않는다
//	     cookieRescope - 탑재 보드 뿌리 GET 이 쿠키로 인증되면 그 쿠키를 탑재 범위로 다시 굽고 Path=/ 것을 지운다(JudgeCookieRescope - 세션은 꼬리가 서기 전에 구운 것만)
//	      accessLog — 여기서부터 "게이트를 통과한 요청"이다. 1건당 1줄
//	       notifyGate — 403. 알림 원장의 새 표면(NotifySurface)은 계정 기기 토큰만 - 멱등 키 · 본문 · URL · 질의 검사보다 먼저다
//	        screenWrite — 403. 화면 폼의 출처와 주체(브라우저 주체만 - auth.JudgeScreenWriter)를 대조하고 쿼리 키를 헤더로 올린다
//	          nulGate   — URL(경로 · 질의)의 NUL 을 400 으로(nul.go)
//	            idempotency — 쓰기 재시도를 같은 결과로 접는다
//	              recover   — 패닉을 500 으로. 액세스 로그가 그 500 을 본다
//
// recover 가 accessLog **안쪽**인 이유: 바깥에 두면 패닉 요청의 액세스 로그가
// 상태코드 0 으로 남아 "무엇이 500 을 냈나"를 지표에서 못 찾는다.
//
// screenWrite 가 idempotency **바깥**인 이유: 안쪽에 두면 키가 헤더로 올라가기 전에
// 이미 400 이 나간 뒤다. accessLog 안쪽인 이유: 여기서 내는 403 도 로그에 남아야 한다.
func (s *server) chain(h http.Handler) http.Handler {
	return s.withMount(s.withSecretPaths(s.withScreenHeaders(s.withCapabilityMarks(s.withRequestID(s.withTransport(s.withSecretPathShape(s.withMountSlash(s.withDisplay(s.withRateLimit(s.withAuth(s.withMountRedirect(s.withCookieRescope(s.withAccessLog(s.withScreenPathShape(s.withNotifyGate(s.withScreenWrite(s.withURLGate(s.withRing(s.withIdempotency(s.withAttachmentRefs(s.withRecover(s.withRelativeLocation(h)))))))))))))))))))))))
}

// ShutdownGrace 는 드레인이 인플라이트에 주는 시간이다.
//
// ★ 공개인 이유는 이 값이 **자기 갱신 반응 시간의 항**이기 때문이다
// (cmd/fd/selfwatch.go 의 selfUpdateReactionBudget 이 이 값을 더한다). 여기서만 알면
// 그쪽이 같은 숫자를 다시 적게 되고, 두 벌은 반드시 표류한다.
//
// **10초의 근거(2026-08-05 실측).** 정본 서버 액세스 로그 6시간(요청 2902건)에서
// 라우트별 소요를 갈랐다. 수명이 정해진 요청의 **관측 최댓값이 0.864초**이고
// (`GET /{$}` — 보드 파생 git 호출을 포함한 가장 무거운 자리), 가장 무거운 REST 는
// `GET /api/v1/items/next` p95 0.249초다. 유예는 그 최댓값의 **12배**다.
// 꼬리(p95 59.9초 · max 971초)는 **전부 `GET /events`** 였다 — 그것이 수명이 정해지지
// 않은 유일한 응답이고, 그래서 유예가 아니라 Drain() 통지로 나간다.
// 재측정(2026-08-07): 같은 라우트 max 0.864s(08-05)→2.757s(08-06)→1.313s(현 세대 17h·1678건) — 요동이지 추세가 아니다. 배수는 7.6배로 돌아왔다.
//
// ★ **액세스 로그가 못 보는 항이 하나 있다.** 요청 줄을 아직 한 줄도 안 보낸 커넥션
// (`StateNew`)은 로그에 원리적으로 안 남는데, `srv.Shutdown` 은 그런 커넥션을 **5초가
// 지나기 전에는 유휴로 안 친다**(net/http 의 규칙이다). 즉 말 없는 소켓 하나가 붙어 있으면
// 인플라이트가 0건이어도 드레인이 5초를 쓴다(실측 5.31초). 그래서 위 "12배 여유"는
// 요청 축의 값이고, 실제 여유는 그 항이 실재할 때 절반 이하다 — 유예는 아직 안 깨지지만
// **항을 다 셌다고 말하면 거짓이다.** 그리고 그 5초는 아래 drain_ms 에 인플라이트 대기와
// 구분 없이 합산된다(후속: fd-drain-ms-conflates-statenew-floor).
// ★ 컨테이너의 stop_grace_period 는 이 값보다 **커야 한다**(compose.yaml —
// TestComposeStopGraceExceedsShutdownGrace 가 그 부등식을 붙든다).
const ShutdownGrace = 10 * time.Second

// Listen 은 수신 주소를 연다. **바인드 성공을 값으로 낸다.**
//
// 포트 선점은 **사유를 남기고 종료한다**(설계 §7) — 조용히 실패하면
// 전 세션이 "서버 미도달"만 보고 원인을 모른다.
//
// ★ Serve 에서 뽑아낸 이유는 호출부가 "리스너가 실제로 열렸다"를 알아야 하기 때문이다.
// 배포 관측(cmd/fd 의 noteBuild)이 정확히 그 사실에 매달린다 — 뜨지도 못한 기동이 원장에
// 배포를 남기면 LastDeployAt 이 **한 번도 응답한 적 없는 바이너리**의 시각을 낸다.
//
// ★ **ready 콜백이 아니라 값이다.** 콜백을 받으면 시험이 넘길 수 있는 것이 nil 뿐이라
// 콜백 안이 안 잠긴다 — 이 저장소가 자기 갱신 축에서 이미 치른 값이다(2026-08-07 실측,
// cmd/fd 의 serveAPIOptions 주석). 값으로 내면 순서가 호출부에서 자명해지고, 그 순서를
// 어기는 것은 시험이 잡는다(cmd/fd 의 TestServeSkipsDeployNoteWhenBindFails).
//
// ★ ctx 를 받는 이유는 실패 로그가 ErrorContext 라서다 — 상관키를 잃지 않으려면 함께 온다.
func Listen(ctx context.Context, addr string, log *slog.Logger) (net.Listener, error) {
	if log == nil {
		log = slog.Default()
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		log.ErrorContext(ctx, "포트를 열 수 없다 — 이미 쓰고 있는 프로세스가 있는지 확인해라",
			"route", clip(addr, 120), "error", err.Error())
		return nil, fmt.Errorf("%s 를 열 수 없다: %w", addr, err)
	}
	return ln, nil
}

// ErrCutInflight 는 Serve 의 ctx 를 끊는 사유(context.WithCancelCause)로 주면 정상 드레인(유예를 주고 마무리) 대신 진행 중인
// 요청의 문맥을 곧바로 끊고 핸들러가 돌아오기를 기다린다는 표지다. 사유는 이것을 감싸도 된다(errors.Is).
var ErrCutInflight = errors.New("진행 중인 요청을 유예 없이 끊는다")

// Serve 는 핸들러를 **이미 열린 리스너**에 붙이고 ctx 가 끝날 때까지 돌린다.
//
// ★ 리스너 소유권을 가져간다 — srv.Serve 가 반환할 때 net/http 가 ln 을 닫으므로
// 호출부는 Listen 이 준 것을 넘긴 뒤 잊으면 된다. 정리 경로를 두 벌로 만들지 않는다.
//
// ★ h 가 http.Handler 가 아니라 Handler 인 이유는 Handler 의 독 코멘트에 있다.
func Serve(ctx context.Context, ln net.Listener, h Handler, log *slog.Logger) error {
	if log == nil {
		log = slog.Default()
	}
	// service.name 은 진입점이 이미 걸어 두었다 — 여기서 다시 걸면 한 줄에 두 번 찍힌다.

	// ★ 인플라이트 요청 컨텍스트를 ctx 에서 **뗀다.** 취소만 뗀다 —
	// middleware.go 의 멱등 기록 저장이 쓰는 것과 같은 관용구다.
	// (값은 안 옮겨진다: 이 ctx 에는 실린 값이 없다. 상관키는 requestID 미들웨어가
	// r.Context() 에 걸고 그것은 여기보다 하류다. 그 사실이 바뀌면 이 줄도 바뀐다.)
	//
	// 떼기 전에는 드레인 신호가 곧 절단이었다: BaseContext 가 serveCtx 라 취소 한 번에
	// 모든 r.Context() 가 죽었고, srv.Shutdown 은 **이미 다 죽은 뒤에** 도착해 기다릴
	// 대상이 없었다. 즉 Shutdown 을 부르면서 그것이 할 일을 먼저 없앤 배선이었다.
	//
	// ★ 인플라이트를 **유예를 주고** 끊는 자리는 아래 2단 하나이고 그때는 ERROR 로 말한다.
	// 유예 없이 끊는 갈래는 둘이다: 리스너가 스스로 죽었을 때(살릴 리스너가 없다 - "서버가 멈췄다"가
	// 원인을 낸다)와 호출자가 ErrCutInflight 로 끊었을 때다. 둘 다 끊은 뒤 핸들러가 돌아오기를
	// 기다린다(joinInflight) - 돌아온 뒤에야 호출자가 원장을 닫는다.
	baseCtx, cutInflight := context.WithCancel(context.WithoutCancel(ctx))
	defer cutInflight()

	srv := &http.Server{
		Handler:           h,
		ReadHeaderTimeout: 10 * time.Second,
		// WriteTimeout 을 걸지 않는다 — SSE 는 수명이 정해지지 않은 응답이라
		// 상한을 걸면 정상 구독이 주기적으로 끊긴다.
		IdleTimeout:    120 * time.Second,
		BaseContext:    func(net.Listener) context.Context { return baseCtx },
		ErrorLog:       slog.NewLogLogger(log.Handler(), slog.LevelWarn),
		ReadTimeout:    0,
		MaxHeaderBytes: 1 << 20,
	}
	if g, ok := h.(interface{ generalOptionsToHandler() bool }); ok && g.generalOptionsToHandler() {
		srv.DisableGeneralOptionsHandler = true
	}

	done := make(chan error, 1)
	go func() {
		log.InfoContext(ctx, "서버 기동", "route", clip(ln.Addr().String(), 120))
		err := srv.Serve(ln)
		if errors.Is(err, http.ErrServerClosed) {
			err = nil
		}
		done <- err
	}()

	// joinInflight 는 인플라이트를 끊은 뒤 핸들러가 돌아오기를 유예까지 기다린다. srv.Serve 가 이미 돌아왔어도 Shutdown 은 남은
	// 연결이 유휴가 될 때(= 핸들러 반환)까지 기다린다 - net/http 가 핸들러를 join 하는 유일한 수단이다. 끊긴 요청 문맥을 안 보는
	// 핸들러는 유예를 넘기고, 그때는 강제로 닫되 join 하지 못한다(아래 2단과 같은 한계).
	joinInflight := func(why string) {
		cutInflight()
		shutCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), ShutdownGrace)
		defer cancel()
		if err := srv.Shutdown(shutCtx); err != nil {
			log.ErrorContext(ctx, "끊은 인플라이트가 유예 안에 안 돌아왔다 — 강제로 닫는다", "why", why,
				"grace", ShutdownGrace.String(), "error", err.Error())
			_ = srv.Close()
		}
	}

	select {
	case err := <-done:
		// 리스너가 스스로 죽었다(포트 회수·fd 고갈). 매달린 스트림을 남길 이유가 없다 - 알리고(Drain) 인플라이트를 끊은 뒤 핸들러가
		// 돌아오기를 기다린다(joinInflight). 기다리지 않으면 호출자가 곧바로 원장을 닫고 서버 잠금을 놓는데 핸들러는 아직 살아서
		// 닫힌 DB 를 만나거나 잠금 없이 쓴다.
		h.Drain()
		if err != nil {
			log.ErrorContext(ctx, "서버가 멈췄다", "error", err.Error())
		}
		joinInflight("listener")
		return err
	case <-ctx.Done():
		t0 := time.Now()
		if cause := context.Cause(ctx); errors.Is(cause, ErrCutInflight) {
			// ★ 유예를 주지 않는다. 호출자가 「지금 받은 요청도 더 쓰면 안 된다」고 했다(서버 잠금을 잃었다 - 다른 서버가 같은 원장을
			// 쥐었을 수 있다). 정상 드레인처럼 10초를 주면 그동안 잠금 없이 원장에 쓴다. 끊고, 핸들러가 돌아오기를 기다린다.
			h.Drain()
			log.WarnContext(ctx, "인플라이트를 유예 없이 끊는다", "reason", cause.Error())
			joinInflight("cut")
			<-done
			log.InfoContext(ctx, "서버 종료", "drain_ms", time.Since(t0).Milliseconds())
			return nil
		}

		// 1단 — 수명이 정해지지 않은 응답에 종료를 알린다.
		//
		// ★ **Shutdown 보다 먼저다.** srv.Shutdown 은 요청 컨텍스트를 안 끊고, 커넥션이
		// 유휴가 되는 길은 핸들러 반환 하나뿐이다. 이 통지가 없으면 SSE 구독 하나가
		// 아래 유예를 통째로 쓰고, 모든 종료·모든 자기 갱신이 그만큼 늦어진다.
		// ★ RegisterOnShutdown 을 안 쓴다: 그쪽은 `go f()` 라 순서 보장이 없고 Shutdown 이
		// 기다리지도 않는다 — join 할 자 없는 goroutine 을 하나 늘릴 뿐이다.
		h.Drain()

		shutCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), ShutdownGrace)
		defer cancel()
		if err := srv.Shutdown(shutCtx); err != nil {
			// 2단 — 유예를 넘겼다. **여기서 처음으로** 인플라이트를 끊는다.
			//
			// cutInflight 를 Close 보다 먼저 부르는 이유: 요청이 띄운 자식(git 서브프로세스)까지
			// 걷히게 하려면 컨텍스트가 끊겨야 한다. Close 만 하면 커넥션은 닫히는데 핸들러와
			// 그 자식은 계속 돈다.
			//
			// ★ 그래도 이 함수는 핸들러 goroutine 을 **join 하지 않는다** — net/http 가 그 수단을
			// 안 준다. 그래서 반환 뒤 호출자가 store 를 닫으면 아직 도는 쿼리가
			// "database is closed" 로 죽을 수 있다. 절단 사유가 두 벌이 되는 것뿐이고 파손은
			// 아니지만, 이 갈래가 ERROR 로 표시되는 이유 중 하나다.
			log.ErrorContext(ctx, "유예 안에 마무리를 못 했다 — 인플라이트를 끊고 강제로 닫는다",
				"grace", ShutdownGrace.String(), "error", err.Error())
			cutInflight()
			if cerr := srv.Close(); cerr != nil {
				log.ErrorContext(ctx, "강제 종료도 실패했다", "error", cerr.Error())
			}
		}
		<-done
		// ★ drain_ms 를 남긴다. 성공한 자기 갱신은 exec 로 상태가 통째로 사라지므로
		// (selfwatch.go 의 "성공은 여기 안 남는다"), 이 한 줄이 **이 축을 사후에 잴 수 있는
		// 유일한 자리**다. 드레인이 2ms 에서 8초로 자라도 이것 없이는 아무 데도 안 남는다 —
		// ERROR 는 유예를 넘겼는지만 말하는 이진 판별이다.
		//
		// ★ **이 값은 두 사실을 접는다**(이 레포가 대체로 금지하는 것이다): "인플라이트가 그만큼
		// 걸렸다"와 "말 없는 StateNew 소켓이 net/http 의 5초 바닥을 밟았다"가 안 갈린다.
		// 지금 가르지 않는 이유는 net/http 가 그 구분을 밖으로 안 내주기 때문이고, 그 사실을
		// 여기 적어 두는 것이 지금 할 수 있는 전부다. 5초 근처의 drain_ms 는 그 바닥을 먼저 의심해라.
		//
		// ★ 이 줄은 stderr 뿐이라 **컨테이너 세대와 함께 지워진다**(제거 시 docker 가 json 로그를
		// 지운다 — 2026-08-06 하루 7세대 실측). 세대를 넘겨 남기는 기구는 일부러 없다: 자랄
		// 원천(≥5초 침묵 소켓)이 실측 0건이다(fd-shutdown-log-dies-with-container-generation).
		log.InfoContext(ctx, "서버 종료", "drain_ms", time.Since(t0).Milliseconds())
		return nil
	}
}

// clip 은 로그·오류에 실을 외부 문자열을 자르고 제어문자를 걷어낸다.
// (service.clip 과 같은 규율이지만 그쪽은 비공개다.)
func clip(s string, n int) string {
	s = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return ' '
		}
		return r
	}, s)
	rs := []rune(s)
	if len(rs) <= n {
		return s
	}
	return string(rs[:n]) + "…"
}
