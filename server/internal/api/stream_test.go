package api

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/store"
)

// 기기 스트림(GET /api/v1/stream) 시험 - 와이어 · 인가 · 재생 · 격리 · 신호 순서. 끊기 · 프레임 관문 · 상한은 stream_cut_test.go.

// streamFixture 는 계정 단계 서버 한 벌과 그 앞의 실제 HTTP 서버다: 관리자(m-admin) · 회원 kim(m-kim · m-kim2) · lee(m-lee). 프로젝트는
// 관리자 세션으로 등록돼 있다. exits 는 처리기가 반환한 때다(경로 · 상태별) - 「처리기 끝」을 밖에서 재는 자리다.
type streamFixture struct {
	e                     *env
	ts                    *httptest.Server
	adminID               string // 관리자 계정 id
	admin, kim, kim2, lee string // 기기 토큰
	exits                 chan handlerExit
}

type handlerExit struct {
	path string
	code int
	at   time.Time
}

// statusTap 은 처리기가 쓴 상태 코드를 적는 감싸개다. Unwrap 으로 ResponseController(쓰기 기한 · Flush)가 밑의 응답에 닿는다.
type statusTap struct {
	http.ResponseWriter
	code int
}

func (s *statusTap) WriteHeader(code int) {
	if s.code == 0 {
		s.code = code
	}
	s.ResponseWriter.WriteHeader(code)
}

func (s *statusTap) Write(b []byte) (int, error) {
	if s.code == 0 {
		s.code = http.StatusOK
	}
	return s.ResponseWriter.Write(b)
}

func (s *statusTap) Unwrap() http.ResponseWriter { return s.ResponseWriter }

// streamWait 는 스트림 시험의 「곧 된다」 천장이다. 「얼마 안에」를 걸린 시간의 위 문턱으로 재면 부하에서 늦음만으로 지므로, 다른 깨움
// (박자 · 쓰기 기한 · 자리 대기 기한)을 노브로 이보다 멀리 미뤄 두고 천장 안에 된 것으로 잰다.
const streamWait = 10 * time.Second

func newStreamFixture(t *testing.T, tune func(*Options), prep func(*env)) *streamFixture {
	t.Helper()
	e := newEnv(t, func(o *Options) {
		o.Token = sharedToken
		o.Heartbeat = time.Hour
		if tune != nil {
			tune(o)
		}
	})
	if prep != nil {
		prep(e)
	}
	f := &streamFixture{e: e, exits: make(chan handlerExit, 1024)}
	f.ts = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tap := &statusTap{ResponseWriter: w}
		e.h.ServeHTTP(tap, r)
		select {
		case f.exits <- handlerExit{r.URL.Path, tap.code, time.Now()}:
		default:
		}
	}))
	// 닫기 전에 드레인한다 - 시험이 중간에 실패해 아무도 안 읽는 스트림 · 아직 입장 중인 요청이 남아도 처리기가 끝나 Close 가 서지 않는다.
	t.Cleanup(func() { e.srv.Drain(); f.ts.Close() })
	g := e.bootstrapOn("admin")
	f.adminID, f.admin = g.AccountID, e.device("m-admin", g.AccountID)
	e.member("kim")
	e.member("lee")
	f.kim, f.kim2, f.lee = e.device("m-kim", "kim"), e.device("m-kim2", "kim"), e.device("m-lee", "lee")
	e.openSessionWith("cc-reg", nil, bearer(f.admin))
	return f
}

// ring 은 tok 의 계정이 세션 없이 카드 하나를 만든다 - 사람 동작이라 그 계정이 받는 알림 하나가 같은 Tx 에서 쓰인다(번호를 낸다).
func (f *streamFixture) ring(t *testing.T, tok, item string) int64 {
	t.Helper()
	body := f.e.okBody(t, f.e.write(http.MethodPost, "/api/v1/items", map[string]any{
		"project": testProject, "id": item, "title": "t", "body": "b"}, bearer(tok)), "새 카드 "+item)
	n, _ := body["notification"].(map[string]any)
	id, ok := n["id"].(float64)
	if !ok {
		t.Fatalf("새 카드 %s 가 알림을 안 실었다: %v", item, body)
	}
	return int64(id)
}

// plant 는 계정 account 에 열린 알림 n 개를 SQL 로 한 번에 넣는다(신호 없음 - 깨움이 안 간다). 카드 item 이 있어야 한다.
func (f *streamFixture) plant(account, item string, n int) {
	f.e.rawExec(fmt.Sprintf(`WITH n AS (INSERT INTO notification(project, item_id, kind, rule, ring_by, created_at)
		SELECT %s, 'comment', 'creator', 'outside', '2026-01-01T00:00:00.000000Z' FROM generate_series(1, %d) RETURNING id)
		INSERT INTO notification_target(notification_id, account_id, project, item_id) SELECT id, %s FROM n`,
		sqlLit(testProject, item), n, sqlLit(account, testProject, item)))
}

// devFrame 은 SSE 프레임 하나다(빈 줄로 끝나는 덩어리).
type devFrame struct {
	at      time.Time
	retry   string
	id      string
	comment string
	data    map[string]any
	raw     string
}

func (d devFrame) kind() string {
	if d.comment != "" {
		return ": " + d.comment
	}
	k, _ := d.data["kind"].(string)
	return k
}

// devStream 은 열린 스트림 하나를 끝까지 읽는 클라이언트다. 프레임은 도착 시각과 함께 채널로, 끝은 그 시각과 읽기 오류로 온다.
type devStream struct {
	cancel context.CancelFunc
	frames chan devFrame
	fin    chan streamEnd
}

// streamEnd 는 읽는 쪽이 본 스트림의 끝이다. err 가 io.EOF 면 정상 끝(서버가 응답을 맺었다)이고, 그 밖(io.ErrUnexpectedEOF · 연결 오류)은
// 전송 절단이다 - 둘을 가르지 않으면 「처리기가 깨끗이 나갔다」와 「연결이 끊겼다」가 같은 초록이 된다.
type streamEnd struct {
	at  time.Time
	err error
}

// dial 은 path 를 연다. 200 이면 스트림을, 아니면 상태 · 본문을 낸다.
func (f *streamFixture) dial(t *testing.T, base, path string, hdr ...string) (*devStream, int, string) {
	t.Helper()
	return f.dialWith(t, http.DefaultClient, base, path, hdr...)
}

// dialWith 는 dial 이고 클라이언트를 고른다(HTTP/2 시험). dialStream 에 t.Fatal(머리를 못 받음)과 스트림 정리(t.Cleanup)만 더한다.
func (f *streamFixture) dialWith(t *testing.T, client *http.Client, base, path string, hdr ...string) (*devStream, int, string) {
	t.Helper()
	d, rep, err := dialStream(context.Background(), client, base+path, hdr...)
	if err != nil {
		t.Fatal(err)
	}
	if d != nil {
		t.Cleanup(d.cancel)
	}
	return d, rep.status, rep.body
}

// streamReply 는 머리 전에 거절된 스트림 요청의 답이다. code 는 본문이 fd 오류 꼴일 때의 코드다(아니면 빈 글).
type streamReply struct {
	status                 int
	retryAfter, body, code string
}

// dialStream 은 url 의 스트림 요청 하나다(hdr 는 이름 · 값 쌍). t 를 안 쓰므로 고루틴에서도 부른다. 200 이면 읽는 스트림을(정리는 부르는
// 쪽 몫), 아니면 상태 · Retry-After · 본문 · fd 오류 코드를 낸다. 응답 머리는 streamWait 안에 와야 한다 - 고른 클라이언트와 상관없이
// 여기서 건다(머리를 안 주고 매달리는 회귀가 꾸러미 기한까지 멈추지 않게). 머리를 못 받았으면(전송 실패 · 머리 기한) 오류다.
func dialStream(ctx context.Context, client *http.Client, url string, hdr ...string) (*devStream, streamReply, error) {
	ctx, cancel := context.WithCancel(ctx)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		cancel()
		return nil, streamReply{}, err
	}
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Add(hdr[i], hdr[i+1])
	}
	late := time.AfterFunc(streamWait, cancel)
	resp, err := client.Do(req)
	if !late.Stop() { // 머리 기한이 먼저 울렸다 - 문맥이 이미 끊겼으니 그 뒤에 온 머리도 쓰지 않는다
		if err == nil {
			resp.Body.Close()
		}
		return nil, streamReply{}, fmt.Errorf("응답 머리가 %v 안에 안 왔다", streamWait)
	}
	if err != nil {
		cancel()
		return nil, streamReply{}, err
	}
	rep := streamReply{status: resp.StatusCode, retryAfter: resp.Header.Get("Retry-After")}
	if resp.StatusCode == http.StatusOK {
		return readDevStream(resp, cancel), rep, nil
	}
	defer cancel()
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err != nil {
		return nil, rep, fmt.Errorf("거절 본문을 못 읽었다: %w", err)
	}
	rep.body = string(b)
	var eb ErrorBody
	if json.Unmarshal(b, &eb) == nil {
		rep.code = eb.Error.Code
	}
	return nil, rep, nil
}

// readDevStream 은 200 스트림 응답을 끝까지 읽는 고루틴을 띄운다. t 를 안 쓰므로 시험 고루틴 밖(동시 다시 붙기)에서도 부른다 - cancel 의
// 정리는 부르는 쪽 몫이다.
func readDevStream(resp *http.Response, cancel context.CancelFunc) *devStream {
	d := &devStream{cancel: cancel, frames: make(chan devFrame, 8192), fin: make(chan streamEnd, 1)}
	go func() {
		defer resp.Body.Close()
		br := bufio.NewReader(resp.Body)
		var fr devFrame
		var b strings.Builder
		for {
			line, err := br.ReadString('\n')
			if err != nil {
				d.fin <- streamEnd{time.Now(), err}
				close(d.frames)
				return
			}
			if line == "\n" {
				if b.Len() > 0 {
					fr.raw, fr.at = b.String(), time.Now()
					d.frames <- fr
				}
				fr, b = devFrame{}, strings.Builder{}
				continue
			}
			b.WriteString(line)
			line = strings.TrimSuffix(line, "\n")
			switch {
			case strings.HasPrefix(line, ":"):
				fr.comment = strings.TrimSpace(strings.TrimPrefix(line, ":"))
			case strings.HasPrefix(line, "retry: "):
				fr.retry = strings.TrimPrefix(line, "retry: ")
			case strings.HasPrefix(line, "id: "):
				fr.id = strings.TrimPrefix(line, "id: ")
			case strings.HasPrefix(line, "data: "):
				_ = json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &fr.data)
			}
		}
	}()
	return d
}

// open 은 기기 스트림을 열고 첫 프레임(ready)을 받아 낸다. 200 이 아니면 세운다.
func (f *streamFixture) open(t *testing.T, tok string, hdr ...string) (*devStream, devFrame) {
	t.Helper()
	d, code, body := f.dial(t, f.ts.URL, "/api/v1/stream", append([]string{"Authorization", "Bearer " + tok}, hdr...)...)
	if code != http.StatusOK {
		t.Fatalf("스트림 열기 %d %s", code, body)
	}
	r := d.next(t, "ready", 2*time.Second)
	if r.kind() != "ready" {
		t.Fatalf("첫 프레임이 ready 가 아니다: %q", r.raw)
	}
	return d, r
}

// next 는 ping 이 아닌 다음 프레임이다. wait 안에 없거나 끝나면 세운다.
func (d *devStream) next(t *testing.T, what string, wait time.Duration) devFrame {
	t.Helper()
	deadline := time.After(wait)
	for {
		select {
		case fr, ok := <-d.frames:
			if !ok {
				t.Fatalf("%s: 프레임을 기다리는데 스트림이 끝났다", what)
			}
			if fr.comment == "ping" {
				continue
			}
			return fr
		case <-deadline:
			t.Fatalf("%s: %v 안에 프레임이 없다", what, wait)
		}
	}
}

// quiet 는 wait 동안 ping 아닌 프레임이 없고 스트림도 살아 있다는 것이다.
func (d *devStream) quiet(t *testing.T, what string, wait time.Duration) {
	t.Helper()
	deadline := time.After(wait)
	for {
		select {
		case fr, ok := <-d.frames:
			if !ok {
				t.Fatalf("%s: 조용해야 할 스트림이 끝났다", what)
			}
			if fr.comment != "ping" {
				t.Fatalf("%s: 와서는 안 될 프레임 %q", what, fr.raw)
			}
		case <-deadline:
			return
		}
	}
}

// end 는 스트림 끝까지 남은 프레임과 그 끝(시각 · 읽기 오류)이다. wait 안에 안 끝나면 세운다.
func (d *devStream) end(t *testing.T, what string, wait time.Duration) ([]devFrame, streamEnd) {
	t.Helper()
	deadline := time.After(wait)
	var rest []devFrame
	for {
		select {
		case fr, ok := <-d.frames:
			if !ok {
				return rest, <-d.fin
			}
			rest = append(rest, fr)
		case <-deadline:
			t.Fatalf("%s: %v 안에 스트림이 안 끝났다(받은 것 %d)", what, wait, len(rest))
		}
	}
}

// byeOf 는 끝까지 받은 프레임의 마지막 작별 사유다(없으면 빈 글).
func byeOf(rest []devFrame) string {
	for i := len(rest) - 1; i >= 0; i-- {
		if r, ok := strings.CutPrefix(rest[i].comment, "bye "); ok {
			return r
		}
	}
	return ""
}

func (f *streamFixture) metrics(t *testing.T) string {
	t.Helper()
	return f.e.do(http.MethodGet, "/metrics", nil, bearer(f.admin)).Body.String()
}

// 와이어: 첫 프레임은 ready(retry 2000 · id 머리 · {kind, v, cursor, ping_s, retry_ms}), 새 알림은 그 계정의 스트림에만 notify 한 줄
// ({id, kind, project, item, ring_by} - 이 순서), event 줄 없음. HEAD 는 머리만이고 자리를 안 쥔다. 닫힘 · 사건은 지표에 남는다.
func TestDeviceStreamWire(t *testing.T) {
	f := newStreamFixture(t, func(o *Options) { o.Heartbeat = 7 * time.Second }, nil)
	n1 := f.ring(t, f.kim, "c1")

	req, _ := http.NewRequest(http.MethodHead, f.ts.URL+"/api/v1/stream", nil)
	req.Header.Set("Authorization", "Bearer "+f.kim)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != "text/event-stream" || len(b) != 0 ||
		f.e.srv.hub.DeviceStreams() != 0 {
		t.Fatalf("HEAD %d %q 본문 %d 자리 %d", resp.StatusCode, resp.Header.Get("Content-Type"), len(b), f.e.srv.hub.DeviceStreams())
	}

	kim, ready := f.open(t, f.kim)
	want := fmt.Sprintf("retry: 2000\nid: %d\ndata: {\"kind\":\"ready\",\"v\":2,\"cursor\":%d,\"ping_s\":7,\"retry_ms\":2000}\n", n1, n1)
	if ready.raw != want {
		t.Fatalf("ready = %q\n기대 %q", ready.raw, want)
	}
	lee, lr := f.open(t, f.lee)
	if lr.id != "0" || lr.data["cursor"] != float64(0) {
		t.Fatalf("알림 없는 계정의 ready = %q", lr.raw)
	}
	kim.quiet(t, "ready 뒤", 150*time.Millisecond)

	n2 := f.ring(t, f.kim, "c2")
	got := kim.next(t, "새 알림", 2*time.Second)
	wantN := fmt.Sprintf("id: %d\ndata: {\"id\":%d,\"kind\":\"notify\",\"project\":%q,\"item\":\"c2\",\"ring_by\":\"ledger\"}\n", n2, n2, testProject)
	if got.raw != wantN {
		t.Fatalf("notify = %q\n기대 %q", got.raw, wantN)
	}
	lee.quiet(t, "남의 알림", 300*time.Millisecond)
	if strings.Contains(ready.raw+got.raw, "event:") {
		t.Fatal("event 줄이 있다")
	}

	// 능력 표지: /healthz 가 기기 스트림의 판(ready.v)을 낸다 - agent 가 옛 서버를 양성 근거로 가른다.
	if v := decodeBody(t, f.e.do(http.MethodGet, "/healthz", nil))["device_stream_v"]; v != float64(streamVersion) {
		t.Fatalf("healthz device_stream_v = %v", v)
	}
	m := f.metrics(t)
	for _, l := range []string{"flightdeck_device_streams 2", `flightdeck_device_stream_events_total{kind="notify"} 1`,
		`flightdeck_device_stream_refused_total{reason="full"} 0`, "flightdeck_device_stream_evictions_total 0",
		`flightdeck_device_stream_signal_flush_seconds_count 1`, `flightdeck_db_begin_seconds_count{tx="write"}`} {
		if !strings.Contains(m, "\n"+l) {
			t.Errorf("지표에 %q 가 없다", l)
		}
	}
	if !strings.Contains(m, "flightdeck_device_stream_db_acquire_seconds_count ") {
		t.Error("스트림 자리 얻기 지표가 없다")
	}
	kim.cancel()
	lee.cancel()
	waitFor(t, "닫힌 스트림의 자리", 2*time.Second, func() bool { return f.e.srv.hub.DeviceStreams() == 0 })
	if l := metricLine(f.metrics(t), `flightdeck_device_stream_closes_total{reason="client"}`); !strings.HasSuffix(l, " 2") {
		t.Fatalf("클라이언트 닫힘 = %q", l)
	}
}

// 인가: 계정 기기 토큰만. 공용 토큰 · 무인증은 403(깨진 Last-Event-ID 를 실어도 - 인가가 먼저), 화면 쿠키는 API 경로가 안 받으니 401,
// 계정 단계의 FD_TOKEN(부트스트랩 전용)도 게이트가 401. 기기 토큰의 Last-Event-ID 꼴: 0 이상 10진 1~19자리 하나, 빈 값은 생략, 둘 · 꼴 틀림 · int64 넘침은 400(자리 0).
func TestDeviceStreamAuthzAndLastEventID(t *testing.T) {
	f := newStreamFixture(t, nil, nil)
	shared := []string{"Authorization", "Bearer " + sharedToken}
	for _, h := range [][]string{shared, append(slices.Clone(shared), "Last-Event-ID", "x")} {
		if _, code, body := f.dial(t, f.ts.URL, "/api/v1/stream", h...); code != http.StatusForbidden ||
			!strings.Contains(body, "notification_forbidden") {
			t.Fatalf("공용 토큰 %v = %d %s", h, code, body)
		}
	}
	cookie := f.e.webSession("kim")
	req := httptest.NewRequest(http.MethodGet, "/api/v1/stream", nil)
	cookie(req)
	if _, code, _ := f.dial(t, f.ts.URL, "/api/v1/stream", "Cookie", req.Header.Get("Cookie")); code != http.StatusUnauthorized {
		t.Fatalf("화면 쿠키 = %d", code)
	}

	anon := newEnv(t, nil)
	if w := anon.do(http.MethodGet, "/api/v1/stream", nil, withHeader("Last-Event-ID", "x")); w.Code != http.StatusForbidden ||
		!strings.Contains(w.Body.String(), "notification_forbidden") {
		t.Fatalf("무인증 = %d %s", w.Code, w.Body.String())
	}
	// 계정 단계의 FD_TOKEN 은 부트스트랩 전용이라 게이트가 먼저 401 이다(스트림까지 안 온다).
	boot := newEnv(t, func(o *Options) { o.Token = sharedToken; o.AuthMode = auth.ModeAccounts })
	if w := boot.do(http.MethodGet, "/api/v1/stream", nil, bearer(sharedToken)); w.Code != http.StatusUnauthorized {
		t.Fatalf("계정 단계의 FD_TOKEN = %d %s", w.Code, w.Body.String())
	}

	kim := []string{"Authorization", "Bearer " + f.kim}
	for _, bad := range [][]string{{"Last-Event-ID", "abc"}, {"Last-Event-ID", "-1"}, {"Last-Event-ID", "+1"}, {"Last-Event-ID", "1.0"},
		{"Last-Event-ID", "99999999999999999999"}, {"Last-Event-ID", "9223372036854775808"}, {"Last-Event-ID", "1", "Last-Event-ID", "1"}} {
		if _, code, body := f.dial(t, f.ts.URL, "/api/v1/stream", append(slices.Clone(kim), bad...)...); code != http.StatusBadRequest ||
			!strings.Contains(body, "bad_last_event_id") {
			t.Fatalf("Last-Event-ID %v = %d %s", bad, code, body)
		}
	}
	if n := f.e.srv.hub.DeviceStreams(); n != 0 {
		t.Fatalf("거절한 요청이 자리 %d 를 쥐었다", n)
	}
	for _, ok := range []string{"", "0", "9223372036854775807"} {
		d, code, body := f.dial(t, f.ts.URL, "/api/v1/stream", append(slices.Clone(kim), "Last-Event-ID", ok)...)
		if code != http.StatusOK {
			t.Fatalf("Last-Event-ID %q = %d %s", ok, code, body)
		}
		r := d.next(t, "ready", 2*time.Second)
		want := map[string]string{"": "0", "0": "0", "9223372036854775807": "9223372036854775807"}[ok]
		if r.id != want {
			t.Fatalf("Last-Event-ID %q 의 ready id %q", ok, r.id)
		}
		d.cancel()
	}

	// 기록기(쓰기 기한을 못 거는 응답)로 열면 머리 전 500 - 삼키면 읽지 않는 피어가 처리기를 영원히 붙든다.
	if w := f.e.do(http.MethodGet, "/api/v1/stream", nil, bearer(f.kim)); w.Code != http.StatusInternalServerError ||
		!strings.Contains(w.Body.String(), "stream_unsupported") {
		t.Fatalf("쓰기 기한 없는 응답 = %d %s", w.Code, w.Body.String())
	}
}

// 재생: 끊긴 동안 쌓인 알림을 L 로 다시 붙어 정확히 · 오름차순 · 중복 없이 받는다(그사이 확인된 것은 빠진다). 초기 쪽을 읽은 뒤 커밋된 것은
// 깨움으로 정확히 한 번. 받은 마지막 카드를 지워 L > H 면 resync cursor_ahead, 열린 200 은 재생 · 201 은 resync backlog.
func TestDeviceStreamReplay(t *testing.T) {
	f := newStreamFixture(t, nil, nil)
	d, r := f.open(t, f.kim)
	last := r.id
	d.cancel()

	var ids []int64
	for i := range 20 {
		ids = append(ids, f.ring(t, f.kim, "r"+strconv.Itoa(i)))
	}
	acked := ids[7]
	if w := f.e.write(http.MethodPost, "/api/v1/notifications/"+strconv.FormatInt(acked, 10)+"/ack", map[string]any{},
		bearer(f.kim)); w.Code != http.StatusOK {
		t.Fatalf("손 확인 %d %s", w.Code, w.Body.String())
	}
	d, r = f.open(t, f.kim, "Last-Event-ID", last)
	if r.id != last || r.data["cursor"] != float64(0) {
		t.Fatalf("ready = %q (커서는 보낸 L)", r.raw)
	}
	var got []int64
	for range 19 {
		fr := d.next(t, "재생", 2*time.Second)
		id, _ := strconv.ParseInt(fr.id, 10, 64)
		if fr.kind() != "notify" || fr.data["id"] != float64(id) {
			t.Fatalf("재생 프레임 %q", fr.raw)
		}
		got = append(got, id)
	}
	want := slices.DeleteFunc(slices.Clone(ids), func(id int64) bool { return id == acked })
	if !slices.Equal(got, want) {
		t.Fatalf("재생 %v\n기대 %v", got, want)
	}
	d.quiet(t, "재생 뒤", 200*time.Millisecond)
	n := f.ring(t, f.kim, "after")
	if fr := d.next(t, "재생 뒤 새 알림", 2*time.Second); fr.id != strconv.FormatInt(n, 10) {
		t.Fatalf("재생 뒤 새 알림 %q (기대 %d)", fr.raw, n)
	}
	d.quiet(t, "새 알림 뒤", 200*time.Millisecond)
	d.cancel()

	// 받은 마지막 카드를 지운다(알림이 함께 지워진다) - 머리가 내려가 L > H.
	f.e.rawExec("DELETE FROM item WHERE project = " + sqlLit(testProject) + " AND id = 'after'")
	d, r = f.open(t, f.kim, "Last-Event-ID", strconv.FormatInt(n, 10))
	rs := d.next(t, "resync", 2*time.Second)
	h := ids[19]
	if r.id != strconv.FormatInt(n, 10) || rs.kind() != "resync" || rs.data["reason"] != "cursor_ahead" || rs.data["cursor"] != float64(h) ||
		rs.id != strconv.FormatInt(h, 10) {
		t.Fatalf("L > H: ready %q resync %q (머리 %d)", r.raw, rs.raw, h)
	}
	d.quiet(t, "cursor_ahead 뒤", 150*time.Millisecond)
	d.cancel()

	// lee: 열린 200 은 재생, 201 은 resync backlog. kim 의 열린 알림(아래 300)은 lee 의 머리 · 쪽 · backlog 판정에 안 든다.
	f.ring(t, f.admin, "bulk")
	f.plant("kim", "bulk", 300)
	f.plant("lee", "bulk", 200)
	d, _ = f.open(t, f.lee, "Last-Event-ID", "0")
	for i := range 200 {
		if fr := d.next(t, "200 재생", 2*time.Second); fr.kind() != "notify" {
			t.Fatalf("200 재생 %d 번째 %q", i, fr.raw)
		}
	}
	d.quiet(t, "200 재생 뒤", 150*time.Millisecond)
	d.cancel()
	f.plant("lee", "bulk", 1)
	head := f.e.rawCell("SELECT max(notification_id)::text FROM notification_target WHERE account_id = 'lee'")
	d, _ = f.open(t, f.lee, "Last-Event-ID", "0")
	rs = d.next(t, "backlog", 2*time.Second)
	if rs.kind() != "resync" || rs.data["reason"] != "backlog" || rs.id != head {
		t.Fatalf("201 = %q (머리 %s)", rs.raw, head)
	}
	d.quiet(t, "backlog 뒤", 150*time.Millisecond)
	d.cancel()

	// 격리: 상대 계정만 쓸 때 내 ready 머리는 그대로이고 내 스트림 프레임은 0.
	adminD, ar := f.open(t, f.admin)
	f.plant("kim", "bulk", 5)
	f.ring(t, f.kim, "kim-only")
	adminD.quiet(t, "kim 만 쓸 때 관리자 스트림", 300*time.Millisecond)
	adminD.cancel()
	if _, ar2 := f.open(t, f.admin); ar2.id != ar.id {
		t.Fatalf("남의 알림이 내 머리를 옮겼다: %s → %s", ar.id, ar2.id)
	}
}

// signalTap 은 커밋 뒤 신호의 끼움(server.dropSignal)이다: hold 가 참을 내는 신호를 붙잡아 둔다 - 나중에 deliver 로 원하는 순서에 낸다.
type signalTap struct {
	mu   sync.Mutex
	hold func(store.CommitSignal) bool
	held []store.CommitSignal
}

func (p *signalTap) intercept(sig store.CommitSignal) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.hold != nil && p.hold(sig) {
		p.held = append(p.held, sig)
		return true
	}
	return false
}

func (p *signalTap) set(hold func(store.CommitSignal) bool) {
	p.mu.Lock()
	p.hold = hold
	p.mu.Unlock()
}

func (p *signalTap) take() []store.CommitSignal {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := p.held
	p.held = nil
	return out
}

func tapped(tap *signalTap) func(*env) { return func(e *env) { e.srv.dropSignal = tap.intercept } }

func wakes(sig store.CommitSignal) bool { return len(sig.Wake) > 0 }

// 신호 순서: 앞 Tx 의 신호가 늦게(뒤 Tx 의 신호 뒤에) 와도 스트림은 커서 뒤를 번호 오름으로 읽으므로 빠짐 · 겹침 없이 오름차순이다.
// 신호를 잃으면(다음 깨움 없음) 스트림에는 안 오지만 행은 원장에 있다 - 전체 맞추기(미확인 목록)가 회수한다.
func TestDeviceStreamSignalOrderAndLoss(t *testing.T) {
	tap := &signalTap{}
	f := newStreamFixture(t, nil, tapped(tap))
	d, _ := f.open(t, f.kim)

	tap.set(wakes)
	n1 := f.ring(t, f.kim, "s1")
	tap.set(nil)
	held := tap.take()
	n2 := f.ring(t, f.kim, "s2")
	for _, want := range []int64{n1, n2} {
		if fr := d.next(t, "역순 신호", 2*time.Second); fr.id != strconv.FormatInt(want, 10) {
			t.Fatalf("역순 신호 뒤 프레임 %q (기대 %d)", fr.raw, want)
		}
	}
	for _, sig := range held {
		f.e.srv.onCommit(sig)
	}
	d.quiet(t, "늦은 신호 뒤(겹침 없음)", 300*time.Millisecond)

	tap.set(wakes)
	lost := f.ring(t, f.kim, "lost")
	d.quiet(t, "잃은 신호", 400*time.Millisecond)
	tap.take()
	list := f.e.okBody(t, f.e.do(http.MethodGet, "/api/v1/notifications?state=unacked", nil, bearer(f.kim)), "미확인")
	rows, _ := list["notifications"].([]any)
	if !slices.ContainsFunc(rows, func(v any) bool { n, _ := v.(map[string]any); return n["id"] == float64(lost) }) {
		t.Fatalf("잃은 신호의 행(%d)이 미확인 목록에 없다: %v", lost, rows)
	}
	tap.set(nil)
	n3 := f.ring(t, f.kim, "s3")
	for _, want := range []int64{lost, n3} {
		if fr := d.next(t, "다음 깨움", 2*time.Second); fr.id != strconv.FormatInt(want, 10) {
			t.Fatalf("다음 깨움 뒤 프레임 %q (기대 %d)", fr.raw, want)
		}
	}
}

// 프록시(httputil.ReverseProxy) 앞에서도 새 알림이 0.5초 안에 닿는다 - 버퍼링하는 사슬이면 하트비트까지 묶인다.
func TestDeviceStreamThroughProxy(t *testing.T) {
	f := newStreamFixture(t, nil, nil)
	u, _ := url.Parse(f.ts.URL)
	px := httptest.NewServer(httputil.NewSingleHostReverseProxy(u))
	t.Cleanup(px.Close)
	d, code, body := f.dial(t, px.URL, "/api/v1/stream", "Authorization", "Bearer "+f.kim)
	if code != http.StatusOK {
		t.Fatalf("프록시 %d %s", code, body)
	}
	d.next(t, "ready", 2*time.Second)
	start := time.Now()
	n := f.ring(t, f.kim, "px")
	fr := d.next(t, "프록시 뒤 알림", 2*time.Second)
	if fr.id != strconv.FormatInt(n, 10) || fr.at.Sub(start) > 500*time.Millisecond {
		t.Fatalf("프록시 뒤 알림 %q 이 %v 걸렸다", fr.raw, fr.at.Sub(start))
	}
}
