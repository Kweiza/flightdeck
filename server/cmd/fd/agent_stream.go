package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
)

// fd agent 의 스트림(GET /api/v1/stream) - 새 알림 · 계획 다시 읽기 신호를 받는 빠른 길(힌트)이다.
//
// ★ 기존 CLI 요청(전체 기한 5초 · 본문 끝까지 읽기)을 쓰지 않는 따로 된 스트리밍 요청이다 - 같은 짓기(newServerClient)로 TLS · 출처 ·
// 프록시 · 평문 동의 판정만 같이 쓴다. 대신 무바이트 기한(max(45초, 2 · ping_s + 5초))으로 반쯤 열린 연결을 끊는다. 응답 머리와 오류
// 본문(200 아님)에는 따로 ready 전 무바이트 기한을 둔다 - 200 본문의 수명만 무제한이다.
// ★ **빈 줄까지 받은 완전한 프레임만** 반영한다(id · retry · data). 빈 줄 전에 끊긴 프레임은 버린다 - 커서가 안 움직인다.
// ★ 커서는 (서버, 계정)의 것이다 - 상태 파일이 출처 · 계정 · 기기에 묶여 있어 계정이 바뀌면 버려진다. 저장은 5초마다 · 끝날 때.

// sseFrameMax 는 프레임 하나(줄 합)와 줄 하나의 상한이다. 넘으면 끊고 백오프한다.
const sseFrameMax = 64 << 10

var errSSETooBig = errors.New("SSE 프레임 · 줄이 상한을 넘었다")

// sseFrame 은 빈 줄로 끝난 프레임 하나다. 주석 줄(`: ping` · `: bye <사유>`)은 Comments 에 모은다.
type sseFrame struct {
	ID       string
	HasID    bool
	Retry    int64
	HasRetry bool
	Data     string
	HasData  bool
	Comments []string
}

// sseReader 는 SSE 를 프레임 단위로 읽는다(CRLF · LF).
type sseReader struct {
	br *bufio.Reader
}

func newSSEReader(r io.Reader) *sseReader {
	return &sseReader{br: bufio.NewReaderSize(r, sseFrameMax+2)}
}

// next 는 다음 완전한 프레임이다. 빈 줄 전에 끝나면(EOF · 끊김) 그 조각은 버리고 오류를 낸다.
func (r *sseReader) next() (sseFrame, error) {
	var f sseFrame
	var data []string
	size, seen := 0, false
	for {
		line, err := r.br.ReadSlice('\n')
		if errors.Is(err, bufio.ErrBufferFull) {
			return sseFrame{}, errSSETooBig
		}
		if err != nil {
			if err == io.EOF && len(line) > 0 {
				err = io.ErrUnexpectedEOF
			}
			return sseFrame{}, err
		}
		size += len(line)
		if size > sseFrameMax {
			return sseFrame{}, errSSETooBig
		}
		s := strings.TrimSuffix(strings.TrimSuffix(string(line), "\n"), "\r")
		if s == "" {
			if !seen {
				continue
			}
			if f.HasData = len(data) > 0; f.HasData {
				f.Data = strings.Join(data, "\n")
			}
			return f, nil
		}
		seen = true
		if c, ok := strings.CutPrefix(s, ":"); ok {
			f.Comments = append(f.Comments, strings.TrimPrefix(c, " "))
			continue
		}
		field, value, _ := strings.Cut(s, ":")
		value = strings.TrimPrefix(value, " ")
		switch field {
		case "id":
			f.ID, f.HasID = value, true
		case "retry":
			if n, err := strconv.ParseInt(value, 10, 64); err == nil && n >= 0 {
				f.Retry, f.HasRetry = n, true
			}
		case "data":
			data = append(data, value)
		}
	}
}

// streamData 는 기기 스트림 data 의 칸 전부다(ready · notify · resync · plan 이 나눠 쓴다).
type streamData struct {
	Kind    string `json:"kind"`
	V       int    `json:"v"`
	Cursor  int64  `json:"cursor"`
	PingS   int64  `json:"ping_s"`
	RetryMS int64  `json:"retry_ms"`
	ID      int64  `json:"id"`
	RingBy  string `json:"ring_by"`
	Reason  string `json:"reason"`
}

// connOutcome 은 스트림 연결 한 번의 끝이다.
type connOutcome struct {
	verdict    string        // judge.AgentVerdict 의 값(연결이 섰다가 끝났으면 AgentOK)
	code       string        // fd 오류 코드(경고 · 멈춤 사유)
	ready      bool          // ready 를 받았다
	lived      time.Duration // ready 뒤 산 시간(단조)
	retry      time.Duration // 서버가 준 retry(0 이면 그대로)
	retryAfter time.Duration
	jump       bool // 시계 뜀으로 끊었다(곧 다시, n = 0)
	tooBig     bool
}

// streamLoop 는 스트림을 붙이고 끊기면 백오프 뒤 다시 붙는다. 멈춤 갈래면 서버를 멈춘다.
func (s *serverAgent) streamLoop(ctx context.Context) {
	fails := 0
	retry := s.k.FirstRetry
	for ctx.Err() == nil {
		out := s.connectOnce(ctx)
		if ctx.Err() != nil {
			return
		}
		if out.retry > 0 {
			retry = out.retry
		}
		if out.jump {
			fails = 0 // 잠자기 · 시계 뜀 - 백오프 없이 곧 다시 붙는다(손에 든 시도는 버렸다)
			continue
		}
		if out.lived > judge.AgentLongLived {
			fails = 0
		}
		in := judge.BackoffIn{Retry: retry, Fails: fails, Lived: out.lived}
		var wait time.Duration
		switch out.verdict {
		case judge.AgentStop, judge.AgentForbidden:
			s.stopFor(out.verdict, out.code)
			return
		case judge.AgentDisabled:
			s.warnOnce("disabled", "계정이 꺼져 있다 - 10분마다 다시 묻는다")
			wait = s.k.Disabled
		case judge.AgentNoStream:
			s.warnOnce("no_stream", "이 서버는 기기 스트림이 없다(옛 판) - 미확인 맞추기만 5분마다 한다")
			s.setStreamV(0)
			wait = s.k.Reconcile
		case judge.AgentDropCursor:
			s.setCursor(nil)
			wait = s.k.Backoff(in)
		case judge.AgentRetryAfter:
			in.RetryAfter = out.retryAfter
			wait = s.k.Backoff(in)
		case judge.AgentPathWarn:
			s.warnOnce("path", "스트림 경로가 404 다(서버는 스트림을 안다) - 앞단 프록시 · 경로 접두를 본다")
			wait = s.k.Backoff(in)
		case judge.AgentWarnBackoff:
			s.warnOnce("auth_"+out.code, "스트림이 제품 코드 없이 거절됐다 - 앞단(프록시 · 게이트웨이)을 본다")
			wait = s.k.Backoff(in)
		default:
			if out.tooBig {
				s.warnOnce("too_big", "스트림 프레임이 64 KiB 를 넘어 끊었다")
			}
			wait = s.k.Backoff(in)
		}
		fails++
		if !sleepCtx(ctx, wait) {
			return
		}
	}
}

// connectOnce 는 스트림 연결 한 번이다.
func (s *serverAgent) connectOnce(ctx context.Context) connOutcome {
	hdr := http.Header{"Accept": {"text/event-stream"}}
	if cur := s.cursor(); cur != nil {
		hdr.Set("Last-Event-ID", strconv.FormatInt(*cur, 10))
	}
	rctx, cancel := context.WithCancel(ctx)
	defer cancel()
	// ★ 응답 머리 · 오류 본문은 기한 안에 끝나야 한다(ready 전 무바이트 기한) - 연결만 받고 머리를 안 보내거나 오류 본문을 끝내지 않는 앞단에
	// 다시 붙기가 멈추지 않게. http.Client.Timeout 은 200 본문의 수명까지 자르므로 쓰지 않고, 이 연결의 문맥을 기한에 끊는다.
	limit := s.k.NoByte(0)
	deadline := time.AfterFunc(limit, cancel)
	defer deadline.Stop()
	resp, err := s.stream.open(rctx, http.MethodGet, "/api/v1/stream", nil, "", hdr)
	if err != nil {
		var refused *TransportRefusal
		if errors.As(err, &refused) {
			s.warnOnce("refused", "스트림을 보내지 않았다: "+clip(refused.Reason, 200))
		}
		return connOutcome{verdict: judge.AgentBackoff}
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		deadline.Reset(limit) // 오류 본문은 머리를 받은 때부터 다시 같은 기한 안에
		resp.Body = io.NopCloser(io.LimitReader(resp.Body, sseFrameMax))
		rep, _ := readReply(resp)
		var hz judge.AgentHealthz
		if rep.Status == http.StatusNotFound {
			hz = s.healthz(ctx)
		}
		return connOutcome{verdict: judge.AgentVerdict(rep.Status, rep.Code, rep.Kind, rep.HasRA, hz), code: rep.Code,
			retryAfter: rep.RetryAfter}
	}
	if !deadline.Stop() {
		return connOutcome{verdict: judge.AgentBackoff} // 머리를 받은 바로 그때 기한이 지났다 - 문맥이 이미 끊겼다
	}
	// 읽기는 이 연결의 문맥(rctx)을 본다 - 바깥 문맥을 보면 메인 루프가 프레임을 남긴 채 끝날 때 읽기 고루틴이 agent 가 끝날 때까지 남는다.
	return s.readStream(rctx, cancel, resp.Body)
}

// healthz 는 스트림 경로가 404 일 때 같은 서버의 /healthz 를 읽는다(옛 서버 판별의 둘째 근거).
func (s *serverAgent) healthz(ctx context.Context) judge.AgentHealthz {
	rep, err := s.call(ctx, http.MethodGet, healthzPath, nil)
	if err != nil || rep.Status != http.StatusOK {
		return judge.AgentHealthz{}
	}
	var m map[string]json.RawMessage
	if json.Unmarshal(rep.Body, &m) != nil {
		return judge.AgentHealthz{}
	}
	var api string
	_ = json.Unmarshal(m["api_version"], &api)
	hz := judge.AgentHealthz{Product: api != ""}
	if raw, ok := m["device_stream_v"]; ok {
		hz.HasStreamV = true
		_ = json.Unmarshal(raw, &hz.StreamV)
	}
	return hz
}

// byteWatch 는 읽은 바이트가 있을 때마다 그 단조 시각을 남기는 읽기 자리다(무바이트 기한).
type byteWatch struct {
	r    io.Reader
	last atomic.Int64
}

func (b *byteWatch) Read(p []byte) (int, error) {
	n, err := b.r.Read(p)
	if n > 0 {
		b.last.Store(time.Now().UnixNano())
	}
	return n, err
}

type frameOrErr struct {
	f   sseFrame
	err error
}

// readStream 은 200 스트림을 끝까지 읽는다. 프레임은 읽는 고루틴이 보내고, 여기서 틱(커서 저장 · 시계 뜀)과 무바이트 기한을 함께 본다.
// ctx 는 이 연결의 문맥이다(cancel 이 끊는다) - 읽기 고루틴도 이것을 보고 연결과 함께 끝난다.
func (s *serverAgent) readStream(ctx context.Context, cancel context.CancelFunc, body io.Reader) (out connOutcome) {
	out.verdict = judge.AgentOK
	bw := &byteWatch{r: body}
	bw.last.Store(time.Now().UnixNano())
	frames := make(chan frameOrErr, 1)
	go func() {
		rd := newSSEReader(bw)
		for {
			f, err := rd.next()
			select {
			case frames <- frameOrErr{f, err}:
			case <-ctx.Done():
				return
			}
			if err != nil {
				return
			}
		}
	}()
	noByte := s.k.NoByte(0)
	var readyAt time.Time
	defer func() {
		if !readyAt.IsZero() {
			out.lived = s.k.Mono().Sub(readyAt)
		}
		cancel()
		s.onDisconnect()
	}()
	tick := time.NewTicker(s.k.Tick)
	defer tick.Stop()
	watch := time.NewTimer(noByte)
	defer watch.Stop()
	lastW, lastM := s.k.Wall(), s.k.Mono()
	saved := s.cursor()
	for {
		select {
		case <-ctx.Done():
			return out
		case fe := <-frames:
			if fe.err != nil {
				out.tooBig = errors.Is(fe.err, errSSETooBig)
				return out
			}
			v, ok := s.applyFrame(fe.f, &out)
			if ok && v.Kind == model.StreamFrameReady {
				readyAt = s.k.Mono()
				noByte = s.k.NoByte(v.PingS)
			}
		case <-watch.C:
			idle := time.Since(time.Unix(0, bw.last.Load()))
			if idle >= noByte {
				s.log.Info("fd agent: 스트림에 바이트가 안 와서 끊는다", "idle", idle.Round(time.Millisecond).String())
				return out
			}
			watch.Reset(noByte - idle)
		case <-tick.C:
			w, m := s.k.Wall(), s.k.Mono()
			if judge.ClockJumped(lastW, lastM, w, m) {
				s.log.Info("fd agent: 잠자기 · 시계 뜀 - 손에 든 시도를 버리고 곧 다시 붙는다")
				out.jump = true
				return out
			}
			lastW, lastM = w, m
			if cur := s.cursor(); !sameCursor(cur, saved) {
				saved = cur
				s.persist(false)
			}
		}
	}
}

func sameCursor(a, b *int64) bool {
	return (a == nil) == (b == nil) && (a == nil || *a == *b)
}

// applyFrame 은 완전한 프레임 하나를 반영한다: id 는 커서(plan 처럼 id 없는 프레임은 커서를 안 움직인다), retry 는 백오프 최솟값, data 의
// kind 마다 깨움. 해석한 data 를 낸다.
func (s *serverAgent) applyFrame(f sseFrame, out *connOutcome) (streamData, bool) {
	if f.HasRetry {
		out.retry = time.Duration(f.Retry) * time.Millisecond
	}
	if f.HasID {
		if n, err := strconv.ParseInt(f.ID, 10, 64); err == nil && n >= 0 {
			s.setCursor(&n)
		}
	}
	for _, c := range f.Comments {
		if why, ok := strings.CutPrefix(c, "bye "); ok {
			s.log.Info("fd agent: 서버가 스트림을 닫는다", "reason", clip(why, 40))
		}
	}
	if !f.HasData {
		return streamData{}, false
	}
	var d streamData
	if json.Unmarshal([]byte(f.Data), &d) != nil {
		return streamData{}, false
	}
	switch d.Kind {
	case model.StreamFrameReady:
		out.ready = true
		if d.RetryMS > 0 {
			out.retry = time.Duration(d.RetryMS) * time.Millisecond
		}
		s.onReady(d.V)
	case model.StreamFrameResync:
		signal1(s.wakeUnacked)
	case model.StreamFrameNotify:
		if d.RingBy == model.RingLedger && s.streamVersion() >= model.DeviceStreamV {
			signal1(s.wakeFetch)
		}
	case model.StreamFramePlan:
		if s.streamVersion() >= model.DeviceStreamV {
			signal1(s.wakeFetch)
		}
	}
	return d, true
}

// onReady 는 ready 하나다: 새 연결 세대를 열고(옛 시도 처리 범위는 닫는다) 미확인 맞추기를 곧, v2 면 PUT(seq + 1 - 차지는 아니다)을 깨운다.
func (s *serverAgent) onReady(v int) {
	s.mu.Lock()
	s.streamV = v
	s.dropScopeLocked()
	if s.conn != nil {
		s.conn.cancel()
	}
	s.connSeq++
	ctx, cancel := context.WithCancel(context.Background())
	s.conn = &connScope{id: s.connSeq, ctx: ctx, cancel: cancel}
	s.st.Live.Connected, s.st.Live.Since, s.st.Live.StreamV = true, s.stamp(), v
	s.st.Live.Warn, s.warnKey = "", ""
	conn := s.connSeq
	s.mu.Unlock()
	s.persist(false)
	sendLatest(s.obsReach, conn) // 관측 루프의 다시 붙음 사건(세대 = 이 연결)
	signal1(s.wakeUnacked)
	if v >= model.DeviceStreamV {
		signal1(s.wakePut)
	}
}

// onDisconnect 는 연결 하나의 끝이다: 연결 세대와 시도 처리 범위를 닫고(대기 중 connect · write 도 곧 끝난다) 커서를 쓴다.
func (s *serverAgent) onDisconnect() {
	s.mu.Lock()
	s.dropScopeLocked()
	if s.conn != nil {
		s.conn.cancel()
		s.conn = nil
	}
	s.st.Live.Connected = false
	s.mu.Unlock()
	s.persist(false)
}

func (s *serverAgent) setStreamV(v int) {
	s.mu.Lock()
	s.streamV = v
	s.st.Live.StreamV = v
	s.mu.Unlock()
}

func (s *serverAgent) streamVersion() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.streamV
}

func (s *serverAgent) cursor() *int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.st.Cursor == nil {
		return nil
	}
	v := *s.st.Cursor
	return &v
}

func (s *serverAgent) setCursor(v *int64) {
	s.mu.Lock()
	s.st.Cursor = v
	s.mu.Unlock()
}
