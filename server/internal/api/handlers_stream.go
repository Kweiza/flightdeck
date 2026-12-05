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
	"github.com/kweiza/flightdeck/internal/service"
	"github.com/kweiza/flightdeck/internal/store"
)

// 기기 SSE(GET /api/v1/stream) - 알림 원장의 새 알림을 그 계정의 기기에 알리는 빠른 길(힌트)이다. 정본은 원장의 행이고 agent 는 붙을 때마다와
// 5분마다 「미확인 전체」(GET /notifications?state=unacked)로 맞춘다.
//
//   - 첫 프레임은 늘 ready(`retry: 2000` · `id: C0` · {kind, v, cursor, ping_s, retry_ms}) - C0 은 검증 · 정규화한 Last-Event-ID, 없으면 머리.
//   - 그다음 resync(cursor_ahead · backlog) · 초기 재생 notify 들 · 없음 중 하나, 그 뒤는 깨움마다 notify({id, kind, project, item, ring_by}).
//   - `: ping` 20초(Options.Heartbeat), 끝은 `: bye <사유>`(보장하지 않는다).
//   - 커서는 계정 자기 번호 공간이고 **새 알림 전용**이다. 다른 계정의 대상 · 내용 · 전역 머리를 내지 않는다.

// 기기 스트림의 상수.
const (
	// DeviceStreamMaxDefault 는 서버 전체 기기 스트림 자리의 기본값이다(반환 전 처리기까지 센다).
	DeviceStreamMaxDefault = 256
	// deviceStreamCandidates 는 재인가를 기다리는 후보의 상한이다 - 후보가 끝없이 쌓이지 않게.
	deviceStreamCandidates = 64
	// deviceStreamsPerDevice 는 기기 하나의 살아 있는 스트림 상한이다 - 넘으면 같은 기기의 가장 오래된 것을 민다(잠자기 뒤 반쯤 열린 TCP).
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
	// streamVersion 은 ready.v - agent 의 기능 확인이다(시도 커서가 오면 2).
	streamVersion = 1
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
)

// streamCloseReasons 는 기기 스트림 닫힘의 라벨 전부다(/metrics 가 늘 다 낸다).
var streamCloseReasons = []string{reasonClient, store.EndRevoked, store.EndReplaced, store.EndReauth, reasonEvicted, reasonDraining,
	reasonWrite, reasonDB}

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

// refuseStreamFull 은 기기 스트림 자리가 찬 응답이다(머리 전 503 + Retry-After).
func (s *server) refuseStreamFull(w http.ResponseWriter, r *http.Request) {
	s.met.streamRefused("full")
	w.Header().Set("Retry-After", "30")
	s.writeError(w, r, Classified{Status: http.StatusServiceUnavailable, Code: "stream_full",
		Message: "기기 스트림 자리가 찼다", Guidance: "Retry-After 뒤에 다시 붙어라. 그동안 알림은 GET /api/v1/notifications?state=unacked 로 맞춘다."})
}

// withStreamSlot 은 스트림의 DB 일 하나를 자리(세마포어) 안에서 돌린다. 기한(streamDBBudget)은 자리 대기까지 포함한다 - 끝 · 드레인에
// 취소되는 스트림 문맥이 대기와 질의를 깬다.
func (s *server) withStreamSlot(ctx context.Context, fn func(ctx context.Context) error) error {
	ctx, cancel := context.WithTimeout(ctx, streamDBBudget)
	defer cancel()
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
// 순서가 계약이다: Last-Event-ID 꼴(틀리면 400, 자리 0) → HEAD 면 머리만 → 쓰기 기한 손잡이 → **후보 등록**(끊기만 받는다) → 게이트
// 재판정(그사이 철회 커밋이면 401) · 같은 계정 · 기기 → **승격**(전체 자리 · 기기 상한 · 밀기) → 머리 H · 초기 재생 첫 쪽(실패면 아직
// 머리를 안 썼으니 503 JSON) → 머리 · ready · 재생 → 루프. 후보 등록이 재판정보다 먼저인 까닭: 재판정 뒤 · 등록 앞에 커밋된 철회는 등록
// 안 된 스트림을 못 고른다. H 를 승격 뒤에 읽는 까닭: 승격 뒤 커밋된 알림은 깨움이, 앞의 것은 초기 재생(≤ H)이 맡아 빠짐 · 겹침이 없다.
func (s *server) handleStream(w http.ResponseWriter, r *http.Request) {
	if !s.requireNotifications(w, r) {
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
	rc := http.NewResponseController(w)
	if err := rc.SetWriteDeadline(time.Time{}); err != nil {
		s.streamUnsupported(w, r, err)
		return
	}
	sub := s.admitDevice(w, r)
	if sub == nil {
		return
	}
	defer s.hub.Unsubscribe(sub)
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	sub.gate.setCancel(cancel)
	ds := &deviceStream{s: s, w: w, sub: sub, account: principal(r).AccountID, req: authRequest(r), lastAuth: time.Now()}
	defer func() { s.met.streamClosed(ds.why) }()

	frames, err := ds.initial(ctx, last, hasLast)
	if err != nil {
		ds.why = reasonDB
		if g := sub.gate.ended(); g != "" {
			ds.why = g
		}
		s.log.WarnContext(r.Context(), "기기 스트림 초기 읽기 실패 - 머리 전 503", "error", err.Error())
		s.writeError(w, r, Classified{Status: http.StatusServiceUnavailable, Code: "stream_unavailable",
			Message: "알림 머리를 못 읽었다", Guidance: "잠시 뒤 같은 Last-Event-ID 로 다시 붙어라."})
		return
	}
	_ = sub.gate.attach(rc) // 걸 수 있음을 위에서 쟀다
	streamHeaders(w)
	w.WriteHeader(http.StatusOK)
	for _, f := range frames {
		if !ds.frame(f) {
			return
		}
	}
	ds.loop(ctx)
}

// admitDevice 는 후보 등록 → 재판정 → 승격이다. 실패면 응답을 쓰고 nil 이다. 후보가 승격 전에 끊겼으면(그사이 커밋된 끊기) 게이트부터 한
// 번 더 지난다 - 철회면 401, 역할 바꾸기(reauth)면 새 역할로 통과한다.
func (s *server) admitDevice(w http.ResponseWriter, r *http.Request) *Sub {
	p := principal(r)
	for range 2 {
		cand, err := s.hub.Candidate(OwnerOf(p))
		if err != nil {
			s.refuseStreamFull(w, r)
			return nil
		}
		d := s.gate.Authenticate(r.Context(), authRequest(r))
		if !d.OK {
			s.hub.Unsubscribe(cand)
			s.refuseAuth(w, r, d)
			return nil
		}
		if v := service.CanUseNotifications(d.Principal); !v.OK || d.Principal.AccountID != p.AccountID || d.Principal.MachineID != p.MachineID {
			s.hub.Unsubscribe(cand)
			s.fail(w, r, &service.NotificationForbiddenError{Reason: "다시 잰 주체가 이 스트림의 계정 기기 토큰이 아니다"})
			return nil
		}
		evicted, err := s.hub.Promote(cand)
		switch {
		case err == nil:
			s.met.streamEvicted(evicted)
			return cand
		case errors.Is(err, errStreamFull):
			s.hub.Unsubscribe(cand)
			s.refuseStreamFull(w, r)
			return nil
		}
		s.hub.Unsubscribe(cand) // errCandidateCut - 다시 잰다
	}
	s.refuseStreamFull(w, r)
	return nil
}

// deviceStream 은 열린 기기 스트림 하나의 상태다(처리기 고루틴 하나만 만진다).
type deviceStream struct {
	s       *server
	w       io.Writer
	sub     *Sub
	account string
	req     auth.Request
	cursor  int64
	// lastAuth 는 마지막 **성공** 인가 시각이다. 그로부터 재인가 주기(Heartbeat)가 지나면 데이터를 내기 전에 먼저 다시 잰다.
	lastAuth time.Time
	missed   int  // 잇달아 못 한 재인가 수(자리 · 원장) - 둘이면 bye db
	pending  bool // 재인가를 못 해 미룬 읽기가 있다
	why      string
}

// initial 은 머리 H 와 초기 재생을 읽어 첫 프레임들(ready 와 그 뒤)을 낸다. 커서는 H 가 된다.
func (ds *deviceStream) initial(ctx context.Context, last int64, hasLast bool) ([][]byte, error) {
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
		return nil, err
	}
	ds.cursor = head
	c0 := head
	if hasLast {
		c0 = last
	}
	pingS := int64((ds.s.opt.Heartbeat + time.Second - 1) / time.Second)
	ready, err := encodeFrame(streamRetry, frameID(c0), readyFrame{Kind: "ready", V: streamVersion, Cursor: c0, PingS: pingS,
		RetryMS: streamRetry.Milliseconds()})
	if err != nil {
		return nil, err
	}
	out := [][]byte{ready}
	reason := ""
	switch {
	case hasLast && last > head:
		reason = "cursor_ahead"
	case len(rows) > streamReplayMax:
		reason = "backlog"
	}
	if reason != "" {
		f, err := EncodeSSE(frameID(head), resyncFrame{Kind: "resync", Cursor: head, Reason: reason})
		if err != nil {
			return nil, err
		}
		ds.s.met.streamEvent("resync")
		return append(out, f), nil
	}
	for _, n := range rows {
		f, err := notifyOf(n)
		if err != nil {
			return nil, err
		}
		ds.s.met.streamEvent("notify")
		out = append(out, f)
	}
	return out, nil
}

func notifyOf(n store.StreamNote) ([]byte, error) {
	return EncodeSSE(frameID(n.ID), notifyFrame{ID: n.ID, Kind: "notify", Project: n.Project, Item: n.Item, RingBy: n.RingBy})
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

// close 는 끝을 표시하고(처음 사유가 이긴다) 작별 줄을 한 번 시도한다.
func (ds *deviceStream) close(reason string) {
	ds.sub.gate.end(reason)
	ds.why = ds.sub.gate.ended()
	ds.sub.gate.bye(ds.w, ": bye "+ds.why+"\n\n")
}

// loop 는 열린 스트림의 본체다. 반환이 곧 스트림의 끝이다(구독 해제는 처리기의 defer).
func (ds *deviceStream) loop(ctx context.Context) {
	s := ds.s
	beat := time.NewTicker(s.opt.Heartbeat)
	defer beat.Stop()
	for {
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
		case <-beat.C:
			// ping 은 DB 없이 먼저 쓴다 - 자리 다툼이 다른 기기의 ping 을 굶기지 않게. 재인가는 그 뒤다.
			if !ds.frame(heartbeatPing) || !ds.reauth(ctx) {
				return
			}
			if ds.pending && ds.fresh() {
				ds.pending = false
				if !ds.pump(ctx, time.Time{}) {
					return
				}
			}
		case at := <-ds.sub.wake:
			// 깨움을 먼저 뺐다(select) - 읽는 사이 커밋된 것은 다음 깨움이 남아 있다.
			if !ds.pump(ctx, at) {
				return
			}
		}
	}
}

var heartbeatPing = []byte(": ping\n\n")

// fresh 는 마지막 성공 인가가 재인가 주기 안인가다.
func (ds *deviceStream) fresh() bool { return time.Since(ds.lastAuth) < ds.s.opt.Heartbeat }

// reauth 는 게이트로 다시 잰다(자리 안). 거절이면 스트림을 닫고 거짓이다. 자리 · 원장을 못 얻으면 그 박자는 건너뛰되 두 번 잇달아면 bye db.
func (ds *deviceStream) reauth(ctx context.Context) bool {
	var d auth.Decision
	err := ds.s.withStreamSlot(ctx, func(ctx context.Context) error {
		d = ds.s.gate.Authenticate(ctx, ds.req)
		return nil
	})
	if g := ds.sub.gate.ended(); g != "" {
		ds.close(g)
		return false
	}
	switch {
	case err != nil || d.Unavailable:
		if ds.missed++; ds.missed >= 2 {
			ds.close(reasonDB)
			return false
		}
		return true
	case !d.OK || !service.CanUseNotifications(d.Principal).OK || d.Principal.AccountID != ds.account ||
		d.Principal.DeviceToken != ds.sub.owner.DeviceToken:
		ds.close(store.EndRevoked)
		return false
	}
	ds.lastAuth, ds.missed = time.Now(), 0
	return true
}

// pump 는 커서 뒤의 열린 알림을 쪽마다 읽어 낸다(쪽을 메모리로 다 읽고 연결 · 자리를 반납한 뒤에 쓴다). 프레임마다 인가가 낡았으면 먼저
// 다시 재고, 못 쟀으면 그 notify 를 내지 않고 다음 박자로 미룬다. at 은 깨움 신호의 시각이다(첫 프레임의 신호 → flush 표본, 없으면 영값).
func (ds *deviceStream) pump(ctx context.Context, at time.Time) bool {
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
			} else if ctx.Err() != nil {
				ds.why = reasonClient
			} else {
				ds.s.log.WarnContext(ctx, "기기 스트림 읽기 실패 - 닫는다(다시 붙으면 커서로 재생한다)", "error", err.Error())
				ds.close(reasonDB)
			}
			return false
		}
		for _, n := range rows {
			if !ds.fresh() {
				if !ds.reauth(ctx) {
					return false
				}
				if !ds.fresh() {
					ds.pending = true
					return true
				}
			}
			f, err := notifyOf(n)
			if err != nil || !ds.frame(f) {
				return false
			}
			ds.cursor = n.ID
			ds.s.met.streamEvent("notify")
			if !at.IsZero() {
				ds.s.met.streamFlushed(time.Since(at))
				at = time.Time{}
			}
		}
		if len(rows) < streamPage {
			return true
		}
	}
}
