package api

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/service"
	"github.com/kweiza/flightdeck/internal/store"
)

// 관측 올리기의 연결 · 본문 · 경로 · 오류 분류 시험(고침: 디코딩 메모리 · 연결 자리 · 비정규 철자 · 503 · 시각 왕복).

// obsConnEnv 는 실제 HTTP 서버 위 관측 환경이다: 기기 m-a 의 토큰 원값과 서버.
func obsConnEnv(t *testing.T) (*env, string, *httptest.Server) {
	t.Helper()
	e := newEnv(t, func(o *Options) { o.Token = sharedToken })
	tok := e.device("m-a", e.bootstrapOn("admin").AccountID)
	e.openSessionWith("cc-a", nil, bearer(tok))
	e.srv.obs.rate = newLimiter(0, 0, e.srv.now)
	ts := httptest.NewServer(e.h)
	t.Cleanup(ts.Close)
	return e, tok, ts
}

// stalledPut 은 원시 연결로 머리와 본문 앞 조각만 보내고 멈춘 뒤 답을 기다린다(5초). 답이 안 오면 실패다.
func stalledPut(t *testing.T, ts *httptest.Server, path, tok string, length int, sent string) *http.Response {
	t.Helper()
	conn, err := net.Dial("tcp", ts.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	fmt.Fprintf(conn, "PUT %s HTTP/1.1\r\nHost: x\r\nAuthorization: Bearer %s\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s",
		path, tok, length, sent)
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatalf("멈춘 송신이 답을 못 받았다(서버가 남은 본문을 기다린다): %v", err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	return resp
}

func putOver(t *testing.T, ts *httptest.Server, tok string, doc map[string]any) (int, string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPut, ts.URL+model.ObservationsPath, strings.NewReader(jsonOf(t, doc)))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Type", contentTypeJSON)
	resp, err := ts.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

// 본문을 읽기 전의 거절(403 · 429 · 길이 머리 413)과 읽기 기한 거절(408)은 실제 연결에서 멈춘 송신에게도 곧바로 닿고 연결을 닫는다.
// 그 뒤 다음 정상 요청은 자리를 얻는다.
func TestObservationConnectionIsReleased(t *testing.T) {
	e, tok, ts := obsConnEnv(t)
	body := jsonOf(t, obsDoc(1, nil))

	check := func(name string, resp *http.Response, status int, code string) {
		t.Helper()
		out, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != status || !strings.Contains(string(out), code) || !resp.Close {
			t.Errorf("%s: %d close=%v %s", name, resp.StatusCode, resp.Close, out)
		}
		if code == "obs_busy" && resp.Header.Get("Retry-After") == "" {
			t.Errorf("%s: Retry-After 가 없다", name)
		}
	}
	check("공용 토큰 403", stalledPut(t, ts, model.ObservationsPath, sharedToken, len(body), body[:10]), http.StatusForbidden,
		"observation_forbidden")

	release, ok := e.srv.obs.take("m-a")
	if !ok {
		t.Fatal("자리를 못 잡았다")
	}
	check("자리 429", stalledPut(t, ts, model.ObservationsPath, tok, len(body), body[:10]), http.StatusTooManyRequests, "obs_busy")
	release()

	check("길이 머리 413", stalledPut(t, ts, model.ObservationsPath, tok, model.ObsBodyMax+1, ""), http.StatusRequestEntityTooLarge,
		"body_too_large")

	e.srv.obs.readBudget = 300 * time.Millisecond
	check("읽기 기한 408", stalledPut(t, ts, model.ObservationsPath, tok, len(body), body[:10]), http.StatusRequestTimeout, "body_timeout")
	e.srv.obs.readBudget = obsReadBudget

	if code, out := putOver(t, ts, tok, obsDoc(1, nil)); code != http.StatusOK {
		t.Fatalf("거절 뒤 정상 관측 %d %s - 자리가 안 돌아왔다", code, out)
	}
}

// deadlineTap 은 연결 기한 호출을 적는 기록기다. readErr 가 있으면 읽기 기한을 못 거는 연결이다.
type deadlineTap struct {
	*httptest.ResponseRecorder
	readErr     error
	read, write []time.Time
}

func (d *deadlineTap) SetReadDeadline(t time.Time) error {
	d.read = append(d.read, t)
	return d.readErr
}

func (d *deadlineTap) SetWriteDeadline(t time.Time) error {
	d.write = append(d.write, t)
	return nil
}

func (e *env) putObsTap(tap *deadlineTap, body io.Reader, opts ...reqOpt) {
	r := httptest.NewRequest(http.MethodPut, model.ObservationsPath, body)
	r.Header.Set("Content-Type", contentTypeJSON)
	r.RemoteAddr = "127.0.0.1:54321"
	for _, o := range opts {
		o(r)
	}
	e.h.ServeHTTP(tap, r)
}

// 읽기 기한을 못 거는 연결로는 본문을 안 읽는다(멈춘 송신이 자리를 영영 쥔다). 응답은 쓰기 기한을 건 뒤에 쓴다(성공 · 거절 모두).
// 끝까지 읽은 성공에서만 읽기 기한을 푼다.
func TestObservationDeadlines(t *testing.T) {
	e, adm := obsEnv(t)
	before := e.obsState()
	cr := &countReader{r: strings.NewReader(jsonOf(t, obsDoc(1, nil)))}
	tap := &deadlineTap{ResponseRecorder: httptest.NewRecorder(), readErr: http.ErrNotSupported}
	e.putObsTap(tap, cr, adm)
	if tap.Code != http.StatusInternalServerError || cr.n.Load() != 0 || e.obsState() != before {
		t.Fatalf("기한 없는 연결 %d · 읽음 %d · %s → %s", tap.Code, cr.n.Load(), before, e.obsState())
	}
	// 기한을 못 건 연결은 서버 쪽 실패(failed)다 - 요청의 잘못(refused)으로 세지 않는다.
	if put := e.srv.met.snapshot(0, 0).Obs.Put; put[obsFailed] != 1 || put[obsRefused] != 0 {
		t.Errorf("기한 없는 연결의 계측 %v", put)
	}

	for _, c := range []struct {
		name   string
		doc    map[string]any
		status int
	}{{"성공", obsDoc(1, nil), http.StatusOK}, {"꼴 거절", obsDoc(2, map[string]any{"worktrees": nil}), http.StatusBadRequest}} {
		tap := &deadlineTap{ResponseRecorder: httptest.NewRecorder()}
		start := time.Now()
		e.putObsTap(tap, strings.NewReader(jsonOf(t, c.doc)), adm)
		if tap.Code != c.status {
			t.Fatalf("%s: %d %s", c.name, tap.Code, tap.Body.String())
		}
		if len(tap.write) == 0 || tap.write[len(tap.write)-1].Before(start) || tap.write[len(tap.write)-1].After(time.Now().Add(obsWriteBudget)) {
			t.Errorf("%s: 응답 쓰기 기한이 안 걸렸다 %v", c.name, tap.write)
		}
		if n := len(tap.read); n < 2 || !tap.read[n-1].IsZero() {
			t.Errorf("%s: 끝까지 읽은 본문의 읽기 기한을 안 풀었다 %v", c.name, tap.read)
		}
	}
}

// 본문을 처리기가 읽는 두 라우트(관측 · 첨부)는 mux 가 고른 패턴으로 가르고, 그 라우트의 비정규 철자(이스케이프 · 빈 마디)는 전체
// 미들웨어 사슬에서 본문을 한 바이트도 안 읽고 400 이다 - 멱등 기록 0 · 쓰기 0. 관측 쪽 응답에도 능력 머리가 있다.
func TestOwnBodyNonCanonicalSpellingsAreRefusedBeforeTheBody(t *testing.T) {
	e, adm := obsEnv(t)
	sha := strings.Repeat("a", 64)
	for _, p := range []string{"/api/v1/%6Fbservations", "/api/v1/observation%73", "/api/v1//observations",
		"/api/v1/%61ttachments/" + sha, "/api/v1/attachments//" + sha} {
		before, idem := e.obsState(), e.rawCount("idempotency")
		cr := &countReader{r: strings.NewReader(jsonOf(t, obsDoc(1, nil)))}
		r := httptest.NewRequest(http.MethodPut, "/", cr)
		r.URL.RawPath, r.URL.Path = p, mustUnescape(t, p)
		r.Header.Set("Content-Type", contentTypeJSON)
		r.RemoteAddr = "127.0.0.1:54321"
		adm(r)
		withKey("cc-a:900")(r)
		w := httptest.NewRecorder()
		e.h.ServeHTTP(deadlineRecorder{w}, r)
		if w.Code != http.StatusBadRequest || errCode(t, w) != "path_not_canonical" {
			t.Errorf("%s: %d %s", p, w.Code, w.Body.String())
		}
		if cr.n.Load() != 0 {
			t.Errorf("%s: 거절 전에 본문을 %d 번 읽었다", p, cr.n.Load())
		}
		if e.obsState() != before || e.rawCount("idempotency") != idem {
			t.Errorf("%s: 상태 · 멱등 기록이 바뀌었다", p)
		}
		if strings.Contains(p, "bservation") && w.Header().Get(model.HeaderObservations) != "1" {
			t.Errorf("%s: 관측 능력 머리가 없다", p)
		}
	}
	// 정규 철자는 그 패턴으로 면제 · 다른 라우트는 해당 없음(mux 가 실제로 고른 패턴).
	for _, c := range []struct {
		method, path string
		want         OwnBodyRoute
	}{
		{http.MethodPut, model.ObservationsPath, OwnBodyRoute{Pattern: obsPattern, Own: true, Canonical: true}},
		{http.MethodPut, "/api/v1/attachments/" + sha, OwnBodyRoute{Pattern: uploadPattern, Own: true, Canonical: true}},
		{http.MethodPut, "/api/v1/%6Fbservations", OwnBodyRoute{Pattern: obsPattern, Own: true}},
		{http.MethodPost, "/api/v1/judgments", OwnBodyRoute{}},
		{http.MethodPost, model.ObservationsPath, OwnBodyRoute{}},
	} {
		r := httptest.NewRequest(c.method, "/", nil)
		r.URL.RawPath, r.URL.Path = c.path, mustUnescape(t, c.path)
		if got := e.srv.ownBody(r); got != c.want {
			t.Errorf("%s %s: %+v (want %+v)", c.method, c.path, got, c.want)
		}
	}
}

func mustUnescape(t *testing.T, p string) string {
	t.Helper()
	r := httptest.NewRequest(http.MethodGet, "http://x"+p, nil)
	return r.URL.Path
}

// 오류 분류: 적재 전 확정 실패(판 다름 · 잠금 대기 초과 · 적재 기한)는 503 + Retry-After, 교착은 따로 코드 붙인 내부 결함, 나머지는 공통
// 분류 그대로다.
func TestClassifyObsError(t *testing.T) {
	for _, c := range []struct {
		name   string
		err    error
		budget bool
		status int
		code   string
		retry  bool
	}{
		{"판 다름", &store.ObsSchemaError{Ledger: 32, Binary: 33}, false, 503, "obs_schema_mismatch", true},
		{"잠금 대기", &store.TxFault{Kind: store.FaultLockUnavailable}, false, 503, "obs_ledger_busy", true},
		{"적재 기한", fmt.Errorf("x: %w", context.DeadlineExceeded), true, 503, "obs_ledger_busy", true},
		{"교착", &store.TxFault{Kind: store.FaultDeadlock}, false, 500, "obs_deadlock", false},
		{"seq 재사용", &service.ObsSeqReusedError{}, false, 409, "obs_seq_reused", false},
		{"그 밖", errors.New("boom"), false, 500, "internal", false},
	} {
		got := ClassifyObsError(c.err, c.budget)
		if got.Status != c.status || got.Code != c.code || (got.RetryAfter > 0) != c.retry {
			t.Errorf("%s: %+v", c.name, got)
		}
		if c.code == "obs_deadlock" && !got.Internal {
			t.Errorf("%s: 결함인데 내부 오류가 아니다", c.name)
		}
	}
}

// 처리기에서: 판이 다르면 · 프로젝트 행 잠금을 기한 안에 못 받으면 503 과 Retry-After 머리이고 아무것도 안 적는다.
func TestObservation503CarriesRetryAfter(t *testing.T) {
	e, adm := obsEnv(t)
	before := e.obsState()

	tx, err := e.st.DB().BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(`SELECT id FROM project WHERE id = $1 FOR UPDATE`, testProject); err != nil {
		t.Fatal(err)
	}
	e.srv.obs.loadBudget = 500 * time.Millisecond
	w := e.putObsRaw(strings.NewReader(jsonOf(t, obsDoc(1, nil))), adm)
	_ = tx.Rollback()
	e.srv.obs.loadBudget = obsLoadBudget
	if w.Code != http.StatusServiceUnavailable || errCode(t, w) != "obs_ledger_busy" || w.Header().Get("Retry-After") == "" {
		t.Errorf("잠금 기한 %d %s %q", w.Code, w.Body.String(), w.Header().Get("Retry-After"))
	}

	e.rawExec(`INSERT INTO schema_version(version, applied_at) VALUES (99, 't')`)
	w = e.putObsRaw(strings.NewReader(jsonOf(t, obsDoc(1, nil))), adm)
	e.rawExec(`DELETE FROM schema_version WHERE version = 99`)
	if w.Code != http.StatusServiceUnavailable || errCode(t, w) != "obs_schema_mismatch" || w.Header().Get("Retry-After") == "" {
		t.Errorf("판 다름 %d %s %q", w.Code, w.Body.String(), w.Header().Get("Retry-After"))
	}
	if got := e.obsState(); got != before {
		t.Fatalf("503 이 적었다 %s → %s", before, got)
	}
}

// 시각: UTC 로 옮긴 해가 원장 표기(0000~9999)를 벗어나는 observed_at · fetched_at 은 쓰기 전 400 이고 원장이 그대로다 - 다른 기기의
// want 가 깨지지 않는다.
func TestObservationTimeMustRoundTripInUTC(t *testing.T) {
	e, adm := obsEnv(t)
	if w := e.putObsRaw(strings.NewReader(jsonOf(t, obsDoc(1, nil))), adm); w.Code != http.StatusOK {
		t.Fatalf("첫 관측 %d %s", w.Code, w.Body.String())
	}
	before := e.obsState()
	for _, c := range []struct{ field, value string }{
		{"observed_at", "0000-01-01T00:30:00+01:00"},
		{"observed_at", "9999-12-31T23:30:00-01:00"},
		{"fetched_at", "0000-01-01T00:30:00+01:00"},
		{"fetched_at", "9999-12-31T23:30:00-01:00"},
	} {
		doc := obsDoc(2, nil)
		if c.field == "observed_at" {
			doc["observed_at"] = c.value
		} else {
			doc["default_branch"] = map[string]any{"name": "main", "remote": "origin", "remote_sha": obsSHA(3), "fetched_at": c.value}
		}
		w := e.putObsRaw(strings.NewReader(jsonOf(t, doc)), adm)
		if w.Code != http.StatusBadRequest || errCode(t, w) != judge.ObsBadField || !strings.Contains(w.Body.String(), c.field) {
			t.Errorf("%s=%s: %d %s", c.field, c.value, w.Code, w.Body.String())
		}
	}
	if got := e.obsState(); got != before {
		t.Fatalf("거절한 시각이 적혔다 %s → %s", before, got)
	}
	w := e.putObsRaw(strings.NewReader(jsonOf(t, obsDoc(3, map[string]any{"observed_at": "9999-12-31T23:59:59.999999Z"}))), adm)
	if o := decodeResult(t, w); !o.Accepted || o.WantUnknown {
		t.Fatalf("경계 안 시각 %d %s", w.Code, w.Body.String())
	}
}

// 디코딩 메모리: 상한을 넘는 배열은 원소를 담기 전에, 넘긴 그 원소에서 훑기가 멈춘다(읽은 오프셋으로 잰다). 중첩 배열 · 맵도 같다.
func TestObservationScanStopsAtTheCap(t *testing.T) {
	const n = 100000
	elems := func(prefix, elem string, k int) string {
		return prefix + "[" + strings.TrimSuffix(strings.Repeat(elem+",", k), ",") + "]"
	}
	for _, c := range []struct {
		name, body string
		cap        int
		elemLen    int
	}{
		{"worktrees", `{"project":"p","worktrees":` + elems("", `{}`, n)[0:] + `}`, model.ObsWorktreesMax, 3},
		{"축 paths", `{"project":"p","worktrees":[{"changed":{"paths":` + elems("", `"a"`, n) + `}}]}`, model.ObsAxisPathsMax, 4},
		{"present 맵", `{"default_branch":{"tree":{"present":{` + strings.TrimSuffix(strings.Repeat(`"k":true,`, n), ",") + `}}}}`,
			model.ObsPresentMax, 9},
		{"answers.files", `{"answers":{"files":` + elems("", `{}`, n) + `}}`, model.ObsFilesMax, 3},
	} {
		off, err := judge.ScanObservation([]byte(c.body))
		var de *judge.ObsDecodeError
		if !errors.As(err, &de) || de.Code != judge.ObsBadField {
			t.Errorf("%s: 상한을 넘었는데 %v", c.name, err)
			continue
		}
		if limit := int64(120 + (c.cap+2)*c.elemLen); off > limit {
			t.Errorf("%s: 오프셋 %d 까지 읽었다(상한 %d 원소면 %d 안에서 멈춰야 한다)", c.name, off, c.cap, limit)
		}
		var dst model.ObservationPut
		if cl, ok := DecodeObservation([]byte(c.body), &dst); ok || cl.Code != judge.ObsBadField {
			t.Errorf("%s: DecodeObservation 이 훑기를 안 지났다 %v %+v", c.name, ok, cl)
		}
	}
	// 상한 그대로는 지난다.
	if _, err := judge.ScanObservation([]byte(`{"worktrees":` + elems("", `{}`, model.ObsWorktreesMax) + `}`)); err != nil {
		t.Fatalf("상한 그대로 %v", err)
	}
	if _, err := judge.ScanObservation([]byte(strings.Repeat(`{"a":`, 20) + "1" + strings.Repeat("}", 20))); err == nil {
		t.Fatal("깊이 상한을 넘었는데 지났다")
	}
}

// 적재 시점 나이가 정확히 0 인 표본도 센다(값 0 을 「적재 안 함」으로 읽지 않는다). 적재 전 거절은 안 센다.
func TestObsAgeAtLoadCountsAZeroSample(t *testing.T) {
	m := newMetrics()
	m.obsTrace(service.ObsTrace{Result: obsAccepted, Loaded: true}, nil, false)
	m.obsTrace(service.ObsTrace{}, &service.ObsForbiddenError{}, false)
	if got := m.snapshot(0, 0).Obs.AgeAtLoad; got.Count != 1 || got.Buckets[0] != 1 {
		t.Fatalf("나이 0 표본 %+v", got)
	}
}
