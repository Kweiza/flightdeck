package api

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/service"
	"github.com/kweiza/flightdeck/internal/store"
)

// 기기 SSE(GET /api/v1/stream) - 알림 원장의 새 알림을 그 계정의 기기에 알리는 빠른 길(힌트)이다. 정본은 원장의 행이고 agent 는 붙을 때마다와
// 5분마다 「미확인 전체」(GET /notifications?state=unacked)로 맞춘다.
//
//   - 첫 프레임은 늘 ready(`retry: 2000` · `id: C0` · {kind, v, cursor, ping_s, retry_ms}) - C0 은 검증 · 정규화한 Last-Event-ID, 없으면 머리.
//   - 그다음 resync(cursor_ahead · backlog) · 초기 재생 notify 들 · 없음 중 하나, 그 뒤는 깨움마다 notify({id, kind, project, item, ring_by}).
//   - 계획 깨움(Hub.WakePlan - 이 기기에 새 시도 · 재임대)마다 `data: {"kind":"plan"}` - **id 줄이 없다**(알림 커서를 안 움직이는 「시도
//     목록 다시 읽기」 힌트, 정본은 GET /api/v1/devices/self/attempts). notify 와 같은 인가 관문(emit)을 지난다.
//   - `: ping` 20초(Options.Heartbeat), 끝은 `: bye <사유>`(보장하지 않는다).
//   - 그 기기 토큰으로 인가를 지난 요청이 Options.DeviceUnheard(240초) 넘게 없으면 다음 안 들림 판정에서 `: bye unheard`(deviceStream.stillHeard -
//     쉬면 박자마다, 바쁘면 판정 기한이 지난 뒤 첫 데이터 프레임 · 루프 바퀴 앞).
//   - 커서는 계정 자기 번호 공간이고 **새 알림 전용**이다. 다른 계정의 대상 · 내용 · 전역 머리를 내지 않는다.

// 기기 스트림의 상수.
const (
	// DeviceStreamMaxDefault 는 서버 전체 기기 스트림 자리의 기본값이다(반환 전 처리기까지 센다).
	DeviceStreamMaxDefault = 256
	// deviceStreamCandidates 는 재인가를 기다리는 후보의 상한이다 - 후보가 끝없이 쌓이지 않게.
	deviceStreamCandidates = 64
	// deviceStreamsPerDevice 는 기기 하나의 살아 있는 스트림 상한이다 - 넘으면 같은 기기의 가장 오래된 것을 민다(같은 기기의 겹친 다시 붙기 -
	// 서버가 옛 연결의 끝을 아직 못 본 사이 · 여러 실행). 통째로 말이 없는 기기의 연결은 밀 새 연결이 없어 안 들리는 기기 끊기가 맡는다.
	deviceStreamsPerDevice = 4
	// streamRetry 는 ready 의 retry 다 - agent 백오프의 실제 최솟값(지터는 그 위로만).
	streamRetry = 2 * time.Second
	// streamReplayMax 는 초기 재생의 상한이다 - 넘으면 resync backlog(201번째 행으로 가른다).
	streamReplayMax = 200
	// streamPage 는 깨움 뒤 읽기의 쪽 크기다.
	streamPage = 100
	// streamDBBudget 은 스트림 DB 일 하나(자리 대기 + 연결 + 질의, 재인가 포함)의 기한이다.
	streamDBBudget = 5 * time.Second
	// StreamDBSlotsDefault 는 스트림 DB 일의 동시 자리다. 운영 풀 8 에서 서버 잠금 1 · 이것 2 를 빼면 업무 Tx · 게이트 · 흘리기 몫은 5 다.
	StreamDBSlotsDefault = 2
	// StreamWriteTimeoutDefault 는 프레임 하나(Write + Flush)의 쓰기 기한 기본값이다.
	StreamWriteTimeoutDefault = 10 * time.Second
	// streamVersion 은 ready.v · /healthz device_stream_v - agent 의 기능 확인이다(2: plan 프레임 · 기기 API).
	streamVersion = model.DeviceStreamV
)

// 스트림 끝 사유 - 지표 라벨(device_stream_closes_total{reason})과 기기 스트림의 `: bye <사유>` 가 이 글을 그대로 쓴다. 자격증명 갈래
// (revoked · replaced · reauth)는 store 의 CredentialEnd.Reason 이다.
const (
	reasonClient   = "client"
	reasonEvicted  = "evicted"
	reasonDraining = "draining"
	reasonExpired  = "expired"
	reasonWrite    = "write"
	reasonDB       = "db"
	// reasonUnheard 는 그 기기가 Options.DeviceUnheard 넘게 안 들려 서버가 끊은 것이다(Hub.endIfUnheard).
	reasonUnheard = "unheard"
)

// streamEventKinds 는 기기 스트림이 ready 뒤에 내는 데이터 프레임 종류 전부다(/metrics 의 device_stream_events_total 라벨 - 늘 다 낸다).
var streamEventKinds = []string{model.StreamFrameNotify, model.StreamFrameResync, model.StreamFramePlan}

// streamCloseReasons 는 기기 스트림 닫힘의 라벨 전부다(/metrics 가 늘 다 낸다).
var streamCloseReasons = []string{reasonClient, store.EndRevoked, store.EndReplaced, store.EndReauth, reasonEvicted, reasonDraining,
	reasonWrite, reasonDB, reasonUnheard}

var lastEventIDShape = regexp.MustCompile(`^[0-9]{1,19}$`)

// ParseLastEventID 는 Last-Event-ID 머리 값들을 읽는다. 순수 함수다. 머리가 없거나 빈 값이면 생략(has 거짓), 머리가 둘 이상이거나 꼴이
// 틀리면(10진 숫자 1~19자리가 아니거나 int64 를 넘음) ok 거짓 - 「명시했지만 틀림」을 생략으로 접지 않는다. 0 은 받는다(알림 없는 계정의
// ready 커서).
func ParseLastEventID(vals []string) (v int64, has, ok bool) {
	switch {
	case len(vals) == 0:
		return 0, false, true
	case len(vals) > 1:
		return 0, false, false
	case vals[0] == "":
		return 0, false, true
	case !lastEventIDShape.MatchString(vals[0]):
		return 0, false, false
	}
	n, err := strconv.ParseInt(vals[0], 10, 64)
	if err != nil {
		return 0, false, false
	}
	return n, true, true
}

// 기기 스트림의 data 꼴(필드 순서가 와이어 순서다).
type readyFrame struct {
	Kind    string `json:"kind"`
	V       int    `json:"v"`
	Cursor  int64  `json:"cursor"`
	PingS   int64  `json:"ping_s"`
	RetryMS int64  `json:"retry_ms"`
}

type notifyFrame struct {
	ID      int64  `json:"id"`
	Kind    string `json:"kind"`
	Project string `json:"project"`
	Item    string `json:"item"`
	RingBy  string `json:"ring_by"`
}

type planFrame struct {
	Kind string `json:"kind"`
}

// planBytes 는 plan 프레임이다 - id 줄이 없다(알림 커서를 안 움직인다).
var planBytes = func() []byte {
	b, err := EncodeSSE("", planFrame{Kind: model.StreamFramePlan})
	if err != nil {
		panic(err) // 고정 꼴이라 일어나지 않는다
	}
	return b
}()

type resyncFrame struct {
	Kind   string `json:"kind"`
	Cursor int64  `json:"cursor"`
	Reason string `json:"reason"`
}

func frameID(n int64) string { return strconv.FormatInt(n, 10) }

// streamHeaders 는 SSE 응답 머리다(화면 · 기기 같다).
func streamHeaders(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no") // nginx 가 버퍼링하면 하트비트가 죽는다
}

// streamUnsupported 는 쓰기 기한을 못 거는 사슬의 응답이다(머리 전 500 + 로그). 삼키면 읽지 않는 피어가 처리기를 영원히 붙든다.
func (s *server) streamUnsupported(w http.ResponseWriter, r *http.Request, err error) {
	s.log.ErrorContext(r.Context(), "SSE 쓰기 기한을 걸 수 없다 - 스트림을 열지 않는다", "error", err.Error())
	s.writeError(w, r, Classified{Status: http.StatusInternalServerError, Code: "stream_unsupported",
		Message: "이 서버 조립은 스트림의 쓰기 기한을 걸 수 없다", Guidance: "서버 로그를 보고 응답 감싸개의 Unwrap 을 확인하라."})
}

// deadlineHandle 은 응답의 쓰기 기한 손잡이를 **한 번** 만들고 걸 수 있는지 잰다(구독 전, 머리 전). 못 걸면 500 을 쓰고 nil 이다.
func (s *server) deadlineHandle(w http.ResponseWriter, r *http.Request) *http.ResponseController {
	rc := http.NewResponseController(w)
	if err := rc.SetWriteDeadline(time.Time{}); err != nil {
		s.streamUnsupported(w, r, err)
		return nil
	}
	return rc
}

// refusedStreamBody 는 본문을 실은 SSE 요청(Content-Length > 0 · chunked)을 구독 전에 400 으로 거절한다(참이면 응답을 썼다).
//
// ★ 응답에 Connection: close 를 단다. 안 달면 net/http 는 응답 머리를 쓰기 전에 읽지 않은 본문을 배출하려고 **읽는데**, 그 읽기에는 기한이
// 없어(서버 읽기 기한 0) 본문을 안 보내는 피어 앞에서 처리기가 머리 쓰기에서 선다 - 관문이 당기는 것은 쓰기 기한이라 그 읽기를 못 깬다.
// 닫을 연결이면 배출하지 않는다.
func (s *server) refusedStreamBody(w http.ResponseWriter, r *http.Request) bool {
	if r.ContentLength == 0 && len(r.TransferEncoding) == 0 {
		return false
	}
	w.Header().Set("Connection", "close")
	s.writeError(w, r, badRequest("stream_body", "스트림 요청은 본문을 싣지 않는다", "본문 없이 GET 으로 붙어라."))
	return true
}

// 머리 전 503 거절의 갈래 - 지표 라벨(device_stream_refused_total{reason})이 이 글을 그대로 쓴다.
const (
	refuseFull     = "full"     // 서버 전체 · 후보 자리가 찼다
	refuseDraining = "draining" // 서버가 드레인 중이다 - 새 서버에 붙어라
	refuseRetry    = "retry"    // 후보가 승격 전에 두 번 잇달아 끊겼다
	refuseDB       = "db"       // 머리 · 초기 재생을 못 읽었다
)

// streamRefusals 는 거절 지표의 라벨 전부다(/metrics 가 늘 다 낸다).
var streamRefusals = []string{refuseFull, refuseDraining, refuseRetry, refuseDB}

// streamRetryAfter 는 머리 전 일시 거절(드레인 · 재시도 · 원장 · 입장 재판정의 자리 대기 기한)의 Retry-After(초)다 - ready 의 retry
// (streamRetry)와 같은 값이라 agent 백오프의 아래 경계가 거절 길에서도 하나다.
var streamRetryAfter = strconv.FormatInt(int64(streamRetry/time.Second), 10)

// refuseStream 은 머리 전 503 거절이다. 갈래마다 코드 · Retry-After 가 있다(Retry-After 는 agent 백오프의 아래 경계 - 지터는 그 위로만).
func (s *server) refuseStream(w http.ResponseWriter, r *http.Request, why string) {
	s.met.streamRefused(why)
	c := Classified{Status: http.StatusServiceUnavailable}
	after := streamRetryAfter
	switch why {
	case refuseFull:
		after = "30"
		c.Code, c.Message = "stream_full", "기기 스트림 자리가 찼다"
		c.Guidance = "Retry-After 뒤에 다시 붙어라. 그동안 알림은 GET /api/v1/notifications?state=unacked 로 맞춘다."
	case refuseDraining:
		c.Code, c.Message, c.Guidance = "server_draining", "서버가 내려가는 중이다", "Retry-After 뒤에 같은 커서로 다시 붙어라."
	case refuseRetry:
		c.Code, c.Message, c.Guidance = "stream_retry", "자격증명이 바뀌는 중이라 스트림을 못 열었다", "Retry-After 뒤에 같은 커서로 다시 붙어라."
	default:
		c.Code, c.Message, c.Guidance = "stream_unavailable", "알림 머리를 못 읽었다", "Retry-After 뒤에 같은 Last-Event-ID 로 다시 붙어라."
	}
	w.Header().Set("Retry-After", after)
	s.writeError(w, r, c)
}

// refuseAdmitAuth 는 스트림 입장(기기 후보 · 화면 /events)의 자리 안 재판정(slotAuth)이 통과 못 한 것을 답한다. 꼴(401 · 503
// auth_unavailable)은 게이트와 같은 refuseAuth 한 자리이고, 판정하지 못한 503(자리 대기 기한 넘김 · 원장 장애)에만 다른 머리 전 일시
// 거절과 같은 Retry-After 를 단다 - 몰림에서 자리를 기다리다 기한을 넘긴 입장도 관문 코드와 같은 물러섬 지시를 받는다(게이트의 일반
// 요청은 그대로다).
func (s *server) refuseAdmitAuth(w http.ResponseWriter, r *http.Request, d auth.Decision) {
	if d.Unavailable {
		w.Header().Set("Retry-After", streamRetryAfter)
	}
	s.refuseAuth(w, r, d)
}

// withStreamSlot 은 스트림의 DB 일 하나를 자리(세마포어) 안에서 돌린다. 기한(streamBudget)은 자리 대기까지 포함한다 - 끝 · 드레인에
// 취소되는 스트림 문맥이 대기와 질의를 깬다. 입장 재판정(기기 후보 · 화면 /events)도 이 자리 안이다 - 풀이 막힌 동안 후보가 자리 밖에서
// 기한 없이 매달려 후보 자리를 쥐지 않게.
func (s *server) withStreamSlot(ctx context.Context, fn func(ctx context.Context) error) error {
	ctx, cancel := context.WithTimeout(ctx, s.streamBudget)
	defer cancel()
	if s.slotWait != nil {
		s.slotWait()
	}
	select {
	case s.streamSem <- struct{}{}:
	case <-ctx.Done():
		return fmt.Errorf("스트림 DB 자리를 못 얻었다: %w", ctx.Err())
	}
	defer func() { <-s.streamSem }()
	n := s.streamInflight.Add(1)
	defer s.streamInflight.Add(-1)
	for {
		peak := s.streamPeak.Load()
		if n <= peak || s.streamPeak.CompareAndSwap(peak, n) {
			break
		}
	}
	return fn(ctx)
}

// slotAuth 는 게이트 재판정을 스트림 DB 자리 안에서 한다. 자리를 못 얻으면(예산 넘김 · 끝 · 드레인) 원장 장애 판정이다(503 - 401 로 접지 않는다).
// started 는 판정을 부르기 직전 시각이다 - 「마지막 성공 인가」를 판정이 끝난 뒤로 적으면 판정 시간만큼 만기 상한이 늘어난다. 허브의 단조
// 시계(Hub.mono)로 뜬다 - 인가 낡음(deviceStream.fresh)과 안 들림 판정이 한 시계라 그 둘의 순서가 시험에서도 운영과 같다.
func (s *server) slotAuth(ctx context.Context, req auth.Request, then func(ctx context.Context)) (d auth.Decision, started time.Time) {
	err := s.withStreamSlot(ctx, func(ctx context.Context) error {
		started = s.hub.mono()
		d = s.gate.Authenticate(ctx, req)
		if d.OK && then != nil {
			then(ctx)
		}
		return nil
	})
	if err != nil {
		d = auth.Decision{Unavailable: true, Reason: "스트림 DB 자리를 못 얻어 자격증명을 다시 재지 못했다"}
	}
	return d, started
}

// streamRead 는 자리 안에서 풀의 연결 하나로 fn 을 돌린다(store.StreamRead) - 자리 얻기 지표는 세마포어 대기 + 연결 획득이다. 못 얻고
// 기한이 끝난 것도 그때까지 걸린 시간으로 센다(성공만 세면 막힌 꼬리가 분포에서 사라진다).
func (s *server) streamRead(ctx context.Context, fn func(context.Context, store.Reader) error) error {
	t0, acquired := time.Now(), false
	err := s.withStreamSlot(ctx, func(ctx context.Context) error {
		return s.st.StreamRead(ctx, func() { acquired = true; s.met.streamAcquired(time.Since(t0)) },
			func(rd store.Reader) error { return fn(ctx, rd) })
	})
	if err != nil && !acquired {
		s.met.streamAcquired(time.Since(t0))
	}
	return err
}

// handleStream 은 기기 SSE 다(GET /api/v1/stream, 계정 기기 토큰만 - withNotifyGate 가 먼저 걸고 여기서 다시 잰다).
//
// 순서가 계약이다: 본문(실었으면 400) · Last-Event-ID 꼴(틀리면 400, 자리 0) → HEAD 면 머리만 → 쓰기 기한 손잡이(한 번) → **후보 등록**(끊기만
// 받는다) → 게이트 재판정(자리 안 · 끝에 묶인 문맥, 그사이 철회 커밋이면 401) · 같은 계정 · 기기 → **승격**(드레인 · 끝 보류 · 전체 자리 ·
// 기기 상한 · 밀기) → 머리 H · 초기 재생 첫 쪽(실패면 아직 머리를 안 썼으니 503 JSON) → 머리 · ready → 재생 · 루프. 후보 등록이 재판정보다
// 먼저인 까닭: 재판정 뒤 · 등록 앞에 커밋된 철회는 등록 안 된 스트림을 못 고른다. H 를 승격 뒤에 읽는 까닭: 승격 뒤 커밋된 알림은 깨움이,
// 앞의 것은 초기 재생(≤ H)이 맡아 빠짐 · 겹침이 없다.
func (s *server) handleStream(w http.ResponseWriter, r *http.Request) {
	// 기기 스트림은 계정의 알림 원장(여러 프로젝트)을 민다 - 프로젝트를 고르지 않은 읽기의 입구로 잰다.
	if !s.requireNotifications(w, r) || s.refusedStreamBody(w, r) || !s.viewable(w, r, "") {
		return
	}
	last, hasLast, ok := ParseLastEventID(r.Header.Values("Last-Event-ID"))
	if !ok {
		s.writeError(w, r, badRequest("bad_last_event_id", "Last-Event-ID 는 머리 하나에 0 이상의 10진 정수다",
			"받은 마지막 완전한 프레임의 id 를 그대로 실어라. 커서를 모르면 머리를 빼고 붙어라."))
		return
	}
	if r.Method == http.MethodHead {
		streamHeaders(w)
		w.WriteHeader(http.StatusOK)
		return
	}
	rc := s.deadlineHandle(w, r)
	if rc == nil {
		return
	}
	a := s.admitDevice(w, r)
	if a == nil {
		return
	}
	defer s.hub.Unsubscribe(a.sub)
	defer a.cancel()
	a.sub.gate.attach(rc)
	ds := &deviceStream{s: s, w: w, sub: a.sub, account: a.who.AccountID, role: a.who.Role, req: authRequest(r), lastAuth: a.authAt,
		judged: a.authAt}
	defer func() { s.met.streamClosed(ds.why) }()
	// 박자는 승격 직후 하나를 만들어 스트림이 끝날 때까지 쓴다 - 초기 재생 동안에도 돌고(처리기가 바쁜 동안 울린 박자 하나는 채널 칸에 남는다),
	// 재생이 끝나 루프에 들어설 때 새로 세지 않는다. 루프 앞에서 만들면 재생 끝에서 첫 박자까지 박자 하나가 통째로 더해져 판정 사이가 늘어난다.
	beats, stopBeats := s.beatTicker()
	defer stopBeats()

	ready, rows, err := ds.initial(a.ctx, last, hasLast)
	if err != nil {
		switch g := a.sub.gate.ended(); {
		case r.Context().Err() != nil:
			ds.why = reasonClient // 클라이언트가 끊었다 - 쓸 곳이 없다
			return
		case g == reasonDraining:
			ds.why = g
			s.refuseStream(w, r, refuseDraining)
			return
		case g != "":
			ds.why = g
		default:
			ds.why = reasonDB
			s.log.WarnContext(r.Context(), "기기 스트림 초기 읽기 실패 - 머리 전 503", "error", err.Error())
		}
		s.refuseStream(w, r, refuseDB)
		return
	}
	streamHeaders(w)
	w.WriteHeader(http.StatusOK)
	if !ds.frame(ready) || !ds.deliver(a.ctx, rows) {
		return
	}
	ds.loop(a.ctx, beats)
}

// beatTicker 는 기기 스트림 하나의 박자(Heartbeat 주기)와 그 멈춤이다. 시험이 끼운 만들개(server.ticker)가 있으면 그것이다.
func (s *server) beatTicker() (<-chan time.Time, func()) {
	if s.ticker != nil {
		return s.ticker(s.opt.Heartbeat)
	}
	t := time.NewTicker(s.opt.Heartbeat)
	return t.C, t.Stop
}

// admitted 는 승격된 기기 스트림 하나다: 구독 · 끝에 취소되는 스트림 문맥 · 재판정의 주체와 그 판정을 시작한 때(첫 「마지막 성공 인가」).
type admitted struct {
	sub    *Sub
	ctx    context.Context
	cancel context.CancelFunc
	who    auth.Principal
	authAt time.Time
}

// admitDevice 는 후보 등록 → 재판정 → 승격이다. 실패면 응답을 쓰고 nil 이다. 후보가 승격 전에 자격증명 끝으로 끊겼으면 게이트부터 한 번 더
// 지난다 - 철회면 401, 역할 바꾸기(reauth)면 새 역할로 통과한다. 두 번 잇달아 끊기면 503 stream_retry(자리가 찬 것이 아니다). 드레인은
// 재시도 사유가 아니다 - 곧 503 server_draining.
func (s *server) admitDevice(w http.ResponseWriter, r *http.Request) *admitted {
	for range 2 {
		a, retry := s.admitOnce(w, r)
		if !retry {
			return a
		}
	}
	s.refuseStream(w, r, refuseRetry)
	return nil
}

// admitOnce 는 입장 한 번이다. (nil, 참)이면 후보가 자격증명 끝으로 끊겨 다시 잴 차례이고, (nil, 거짓)이면 응답을 썼다(또는 클라이언트가 떠났다).
func (s *server) admitOnce(w http.ResponseWriter, r *http.Request) (*admitted, bool) {
	p := principal(r)
	cand, err := s.hub.Candidate(OwnerOf(p))
	switch {
	case errors.Is(err, errDraining):
		s.refuseStream(w, r, refuseDraining)
		return nil, false
	case err != nil:
		s.refuseStream(w, r, refuseFull)
		return nil, false
	}
	// 후보의 문맥은 등록 즉시 끝에 묶인다 - 끊기 · 드레인이 자리 대기 · 재판정을 곧 깨운다.
	ctx, cancel := context.WithCancel(r.Context())
	cand.gate.setCancel(cancel)
	drop := func() { s.hub.Unsubscribe(cand); cancel() }
	d, authAt := s.slotAuth(ctx, authRequest(r), nil)
	for {
		switch end := cand.gate.ended(); {
		case end == reasonDraining:
			drop()
			s.refuseStream(w, r, refuseDraining)
			return nil, false
		case end != "":
			drop()
			return nil, true
		case r.Context().Err() != nil:
			drop()
			return nil, false
		case !d.OK:
			drop()
			s.refuseAdmitAuth(w, r, d)
			return nil, false
		case !service.CanUseNotifications(d.Principal).OK || d.Principal.AccountID != p.AccountID || d.Principal.MachineID != p.MachineID:
			drop()
			s.fail(w, r, &service.NotificationForbiddenError{Reason: "다시 잰 주체가 이 스트림의 계정 기기 토큰이 아니다"})
			return nil, false
		}
		evicted, err := s.hub.Promote(cand)
		switch {
		case err == nil:
			s.met.streamEvicted(evicted)
			return &admitted{sub: cand, ctx: ctx, cancel: cancel, who: d.Principal, authAt: authAt}, false
		case errors.Is(err, errStreamFull):
			drop()
			s.refuseStream(w, r, refuseFull)
			return nil, false
		case errors.Is(err, errHeld):
			// 그 자격증명 쓰기의 COMMIT 왕복 중이다 - 결말을 기다린다(커밋이면 끝 표시로, 확정 롤백이면 풀려 다시 승격).
			cand.gate.waitUnheld(ctx)
		}
		// errHeld 를 기다렸거나 errCandidateCut(끊기 · 드레인의 끝 표시) - 위 갈래가 끝 사유로 가른다.
	}
}

// deviceStream 은 열린 기기 스트림 하나의 상태다(처리기 고루틴 하나만 만진다).
type deviceStream struct {
	s       *server
	w       io.Writer
	sub     *Sub
	account string
	role    string // 인가받은 역할 - 박자 재인가가 달라진 것을 보면 bye reauth(역할 바꾸기 신호를 잃은 경우)
	req     auth.Request
	cursor  int64
	// lastAuth 는 마지막 **성공** 인가를 시작한 때다(허브 단조 시계 - slotAuth). 그로부터 재인가 주기(Heartbeat)가 지나면 데이터 프레임을 내기
	// 전에 먼저 다시 잰다.
	lastAuth time.Time
	// judged 는 마지막 안 들림 판정의 때다(허브 단조 시계 - stillHeard). 판정 기한(Heartbeat)은 인가 낡음과 따로 이것에서 센다 - 재인가의 자리
	// 대기 · DB 실패가 판정을 늦추지 않게.
	judged  time.Time
	missed  int    // 잇단 DB 실패 수(재인가 · 쪽 읽기) - 둘이면 bye db. 재인가 성공만 되돌린다
	pending bool   // 재인가 · 쪽 읽기를 못 해 미룬 전송이 있다 - 다음 박자에 커서부터 다시 읽는다
	planDue bool   // 재인가를 못 해 아직 못 낸 plan 프레임이 있다 - 다음 박자에 낸다(여럿은 하나로)
	resync  []byte // 아직 못 낸 resync 프레임(초기 갈래)
	woke    time.Time
	why     string
}

// initial 은 머리 H 와 초기 재생 첫 쪽을 읽어(자리 안) ready 프레임과 낼 재생 행을 낸다. 커서는 재생이면 L(행마다 오른다), 그 밖이면 H 다.
// resync 갈래(cursor_ahead · backlog)는 프레임을 미뤄 둔다 - ready 뒤 첫 데이터로 재인가 관문을 지난다.
func (ds *deviceStream) initial(ctx context.Context, last int64, hasLast bool) ([]byte, []store.StreamNote, error) {
	var head int64
	var rows []store.StreamNote
	err := ds.s.streamRead(ctx, func(ctx context.Context, rd store.Reader) error {
		var err error
		if head, err = store.StreamHeadIn(ctx, rd, ds.account); err != nil {
			return err
		}
		if hasLast && last < head {
			rows, err = store.StreamPageIn(ctx, rd, ds.account, store.StreamPage{After: last, Upto: head, Limit: streamReplayMax + 1})
		}
		return err
	})
	if err != nil {
		return nil, nil, err
	}
	c0 := head
	if hasLast {
		c0 = last
	}
	pingS := int64((ds.s.opt.Heartbeat + time.Second - 1) / time.Second)
	ready, err := encodeFrame(streamRetry, frameID(c0), readyFrame{Kind: model.StreamFrameReady, V: streamVersion, Cursor: c0, PingS: pingS,
		RetryMS: streamRetry.Milliseconds()})
	if err != nil {
		return nil, nil, err
	}
	reason := ""
	switch {
	case hasLast && last > head:
		reason = "cursor_ahead"
	case len(rows) > streamReplayMax:
		reason = "backlog"
	case hasLast && last < head:
		ds.cursor = last // 재생 - 낸 행마다 오른다(다 내면 H 까지의 나머지는 닫힌 것뿐이다)
		return ready, rows, nil
	}
	ds.cursor = head
	if reason != "" {
		if ds.resync, err = EncodeSSE(frameID(head), resyncFrame{Kind: model.StreamFrameResync, Cursor: head, Reason: reason}); err != nil {
			return nil, nil, err
		}
	}
	return ready, nil, nil
}

func notifyOf(n store.StreamNote) ([]byte, error) {
	return EncodeSSE(frameID(n.ID), notifyFrame{ID: n.ID, Kind: model.StreamFrameNotify, Project: n.Project, Item: n.Item, RingBy: n.RingBy})
}

// frame 은 프레임 하나를 프레임 관문으로 쓴다. 스트림이 끝났으면(끝 표시 · 쓰기 실패) 작별을 시도하고 거짓이다.
func (ds *deviceStream) frame(f []byte) bool {
	ended, err := ds.sub.gate.write(ds.w, f, ds.s.opt.StreamWriteTimeout)
	switch {
	case ended != "":
		ds.close(ended)
		return false
	case err != nil:
		ds.why = reasonWrite
		return false
	}
	return true
}

// emit 은 데이터 프레임 하나를 **인가 관문** 뒤에 쓴다: 마지막 성공 인가가 재인가 주기를 넘었으면 먼저 다시 재고(안 들림 판정 포함), 못 쟀으면
// 쓰지 않고 미룬다(pending). 인가는 새롭지만 안 들림 판정 기한이 지났으면 판정만 한다(DB 없음). 초기 재생 · resync · 깨움 뒤 notify 가 모두 이
// 하나를 지난다 - 그래서 마지막 성공 인가 뒤 데이터를 낼 수 있는 시간은 재인가 주기 + 프레임 하나(쓰기 기한)다. sent 는 썼는가, alive 는
// 스트림이 살아 있는가다.
func (ds *deviceStream) emit(ctx context.Context, f []byte) (sent, alive bool) {
	switch {
	case !ds.fresh():
		if !ds.reauth(ctx) {
			return false, false
		}
		if !ds.fresh() {
			ds.pending = true
			return false, true
		}
	case ds.judgeDue() && !ds.stillHeard(ctx):
		return false, false
	}
	if !ds.frame(f) {
		return false, false
	}
	return true, true
}

// deliver 는 미룬 resync 와 행들을 emit 으로 낸다 - 초기 재생과 깨움 뒤 쪽이 같은 이것을 지난다. 전송 지표 · 커서는 그 프레임의 Flush 가 성공한
// 뒤에만 오른다. 못 낸 것은 미룬다(커서가 마지막으로 낸 번호라 다음 읽기가 그 뒤부터 다시 읽는다). 거짓이면 스트림이 끝났다.
func (ds *deviceStream) deliver(ctx context.Context, rows []store.StreamNote) bool {
	if ds.resync != nil {
		sent, alive := ds.emit(ctx, ds.resync)
		if !sent {
			return alive
		}
		ds.resync = nil
		ds.s.met.streamEvent(model.StreamFrameResync)
	}
	for _, n := range rows {
		f, err := notifyOf(n)
		if err != nil {
			ds.s.log.ErrorContext(ctx, "기기 스트림 notify 직렬화 실패 - 닫는다", "error", err.Error())
			ds.close(reasonWrite)
			return false
		}
		sent, alive := ds.emit(ctx, f)
		if !sent {
			return alive
		}
		ds.cursor = n.ID
		ds.s.met.streamEvent(model.StreamFrameNotify)
		if !ds.woke.IsZero() {
			ds.s.met.streamFlushed(time.Since(ds.woke))
			ds.woke = time.Time{}
		}
	}
	return true
}

// close 는 끝을 표시하고(처음 사유가 이긴다) 작별 줄을 한 번 시도한다.
func (ds *deviceStream) close(reason string) {
	ds.sub.gate.end(reason)
	ds.why = ds.sub.gate.ended()
	ds.sub.gate.bye(ds.w, ": bye "+ds.why+"\n\n")
}

// loop 는 열린 스트림의 본체다. 반환이 곧 스트림의 끝이다(구독 해제는 처리기의 defer). beats 는 처리기가 승격 직후 만든 박자다.
//
// 바퀴마다 먼저 안 들림 판정 기한을 본다 - 바쁜 일(재생 · 잇단 쪽)이 기한을 넘겨 끝났으면 박자의 ping 쓰기를 기다리지 않고 곧 잰다.
func (ds *deviceStream) loop(ctx context.Context, beats <-chan time.Time) {
	s := ds.s
	for {
		if ds.judgeDue() && !ds.stillHeard(ctx) {
			return
		}
		select {
		case <-s.draining:
			ds.close(reasonDraining)
			return
		case <-ds.sub.Done():
			ds.close(ds.sub.gate.ended())
			return
		case <-ctx.Done():
			if g := ds.sub.gate.ended(); g != "" {
				ds.close(g)
			} else {
				ds.why = reasonClient
			}
			return
		case <-beats:
			// ping 은 DB 없이 먼저 쓴다 - 자리 다툼이 다른 기기의 ping 을 굶기지 않게. 재인가는 그 뒤다.
			if !ds.frame(heartbeatPing) || !ds.reauth(ctx) {
				return
			}
			if ds.pending && ds.fresh() && !ds.pump(ctx) {
				return
			}
			if ds.planDue && ds.fresh() && !ds.plan(ctx) {
				return
			}
		case <-ds.sub.plan:
			if !ds.plan(ctx) {
				return
			}
		case at := <-ds.sub.wake:
			// 깨움을 먼저 뺐다(select) - 읽는 사이 커밋된 것은 다음 깨움이 남아 있다.
			if ds.woke.IsZero() {
				ds.woke = at
			}
			if !ds.pump(ctx) {
				return
			}
		}
	}
}

var heartbeatPing = []byte(": ping\n\n")

// plan 은 plan 프레임 하나를 인가 관문(emit) 뒤에 쓴다. 관문이 미루면 planDue 로 남겨 다음 박자에 낸다. 거짓이면 스트림이 끝났다.
func (ds *deviceStream) plan(ctx context.Context) bool {
	ds.planDue = true
	sent, alive := ds.emit(ctx, planBytes)
	if sent {
		ds.planDue = false
		ds.s.met.streamEvent(model.StreamFramePlan)
	}
	return alive
}

// fresh 는 마지막 성공 인가가 재인가 주기 안인가다(허브의 단조 시계 - lastAuth 를 뜬 slotAuth 와 같은 시계).
func (ds *deviceStream) fresh() bool { return ds.s.hub.mono().Sub(ds.lastAuth) < ds.s.opt.Heartbeat }

// judgeDue 는 마지막 안 들림 판정에서 박자(Heartbeat)가 지났는가다(허브 단조 시계).
func (ds *deviceStream) judgeDue() bool { return ds.s.hub.mono().Sub(ds.judged) >= ds.s.opt.Heartbeat }

// stillHeard 는 안 들림 판정 하나다(Hub.endIfUnheard). 그 기기가 안 들려 끊었으면 INFO 한 줄 · 작별을 쓰고 거짓이다. 판정한 때(판정 앞 표본 -
// 늦게 적으면 기한이 판정 시간만큼 늘어난다)를 judged 에 적는다.
//
// ★ 앞단 프록시 뒤에서는 서버 소켓의 상대가 로컬 전달기라 ping 쓰기가 늘 성공해, 잠든 · 망이 끊긴 · 얼어붙은 기기의 스트림이 쓰기 기한으로는
// 안 끝난다 - 이 판정이 그 장치다. 도는 자리는 재인가 맨 앞(쉬는 스트림은 박자마다 · DB 재인가 앞이라 끊을 스트림은 마지막에 DB 자리를 안 쓴다)과,
// 판정 기한(judgeDue)이 지난 뒤의 첫 데이터 프레임 앞(emit) · 루프 바퀴 앞이다. 박자는 스트림마다 하나라(재생 동안에도 돈다) 판정 사이는 박자
// 하나 + 그때 돌던 프레임 쓰기 하나 + 쪽 읽기 하나를 넘지 않는다.
func (ds *deviceStream) stillHeard(ctx context.Context) bool {
	at := ds.s.hub.mono()
	if e, cut := ds.s.hub.endIfUnheard(ds.sub, ds.s.opt.DeviceUnheard); cut {
		ds.s.log.InfoContext(ctx, "기기 스트림을 끊는다 - 그 기기가 안 들린다", "machine", auth.Prefix(ds.sub.owner.Machine),
			"silent_s", int64(e.Silent/time.Second), "floor", e.Floor, "lived_s", int64(e.Lived/time.Second))
		ds.close(ds.sub.gate.ended()) // 끝 표시는 허브가 했다 - 첫 사유를 그대로 작별로 쓴다
		return false
	}
	ds.judged = at
	return true
}

// reauth 는 안 들림 판정(stillHeard) 뒤 게이트로 다시 잰다(자리 안). 거절 · 역할이 달라졌으면 스트림을 닫고 거짓이다. 자리 · 원장을 못 얻으면 그
// 박자는 건너뛰되 잇단 DB 실패가 둘이면 bye db. 쉬는 스트림에서는 박자마다, 데이터를 내는 스트림(초기 재생 · 잇단 쪽 · plan)에서는 인가가
// Heartbeat 넘게 낡은 뒤 첫 프레임 앞(emit)에서 돈다.
func (ds *deviceStream) reauth(ctx context.Context) bool {
	if !ds.stillHeard(ctx) {
		return false
	}
	d, started := ds.s.slotAuth(ctx, ds.req, nil)
	if g := ds.sub.gate.ended(); g != "" {
		ds.close(g)
		return false
	}
	switch {
	case d.Unavailable:
		return ds.missDB() // 이 박자는 건너뛴다 - 인가가 낡으면 데이터는 emit 이 미룬다
	case !d.OK || !service.CanUseNotifications(d.Principal).OK || d.Principal.AccountID != ds.account ||
		d.Principal.DeviceToken != ds.sub.owner.DeviceToken:
		ds.close(store.EndRevoked)
		return false
	case d.Principal.Role != ds.role:
		// 역할 바꾸기 신호를 잃었다 - 옛 역할을 쥔 이 연결을 닫는다(같은 토큰으로 다시 붙으면 새 역할로 받는다).
		ds.close(store.EndReauth)
		return false
	}
	ds.lastAuth, ds.missed = started, 0
	return true
}

// missDB 는 DB 일(재인가 · 쪽 읽기) 하나를 못 한 것을 센다. 잇달아 둘이면 bye db 로 닫고 거짓이다.
func (ds *deviceStream) missDB() bool {
	if ds.missed++; ds.missed >= 2 {
		ds.close(reasonDB)
		return false
	}
	return true
}

// pump 는 커서 뒤의 열린 알림을 쪽마다 읽어 낸다(쪽을 메모리로 다 읽고 연결 · 자리를 반납한 뒤에 쓴다). 미룬 resync 가 먼저다. 쪽 읽기가 한 번
// 못 되면 커서를 그대로 두고 다음 박자에 다시 읽는다(잇단 실패 둘이면 bye db - 실패 하나에 닫으면 풀이 막힌 동안 다시 붙기가 짐을 더 얹는다).
func (ds *deviceStream) pump(ctx context.Context) bool {
	ds.pending = false
	if !ds.deliver(ctx, nil) {
		return false
	}
	if ds.pending {
		return true
	}
	for {
		var rows []store.StreamNote
		err := ds.s.streamRead(ctx, func(ctx context.Context, rd store.Reader) error {
			var err error
			rows, err = store.StreamPageIn(ctx, rd, ds.account, store.StreamPage{After: ds.cursor, Limit: streamPage})
			return err
		})
		if err != nil {
			if g := ds.sub.gate.ended(); g != "" {
				ds.close(g)
				return false
			}
			if ctx.Err() != nil {
				ds.why = reasonClient
				return false
			}
			ds.s.log.WarnContext(ctx, "기기 스트림 쪽 읽기 실패 - 다음 박자에 커서부터 다시 읽는다", "error", err.Error())
			ds.pending = true
			return ds.missDB()
		}
		if !ds.deliver(ctx, rows) {
			return false
		}
		if ds.pending {
			return true
		}
		if len(rows) < streamPage {
			ds.woke = time.Time{} // 이 깨움은 다 읽었다 - 낸 것이 없으면 다음 깨움의 표본에 안 섞는다
			return true
		}
	}
}
