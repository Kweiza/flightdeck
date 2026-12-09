package api

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/service"
	"github.com/kweiza/flightdeck/internal/store"
)

// 관측 올리기 표면(handlers_observations.go)의 시험. 상태는 관측 표 넷의 행 수와 부모 행의 (seq, 지문)으로 잰다.

func obsSHA(i int) string { return fmt.Sprintf("%040x", i) }

// obsDoc 은 꼴이 맞는 관측 본문이다(주 워크트리 하나 + 축이 오류인 워크트리 하나). over 의 값이 nil 이면 그 칸을 뺀다.
func obsDoc(seq int, over map[string]any) map[string]any {
	d := map[string]any{
		"project": testProject, "repo_fingerprint": []string{obsSHA(1)}, "seq": seq, "observed_at": "2026-12-01T09:00:00Z",
		"age_ms": 300, "trigger": "agent:tick", "default_branch": map[string]any{"name": "main", "local_sha": obsSHA(1)},
		"worktrees": []any{
			map[string]any{"path": "/w/main", "is_main": true, "head_sha": obsSHA(1), "changed": map[string]any{"paths": []string{}},
				"uncommitted": map[string]any{"paths": []string{"a.go"}}},
			map[string]any{"path": "/w/x", "head_sha": obsSHA(2), "branch": "x",
				"errors": map[string]string{"changed": "git diff 실패", "uncommitted": "git status 실패"}},
		},
	}
	for k, v := range over {
		if v == nil {
			delete(d, k)
		} else {
			d[k] = v
		}
	}
	return d
}

// obsState 는 관측 표 넷의 행 수와 부모 행의 (seq, 지문)이다.
func (e *env) obsState() string {
	e.t.Helper()
	return e.rawCell(`SELECT (SELECT count(*) FROM observation_repo) || '/' || (SELECT count(*) FROM observation_worktree) || '/' ||
		(SELECT count(*) FROM observation_want) || '/' || (SELECT count(*) FROM observation_answer) || '/' ||
		COALESCE((SELECT string_agg(seq || ':' || body_sha, ',') FROM observation_repo), '-')`)
}

// countReader 는 Read 가 불린 횟수를 센다(본문을 읽기 전에 거절했는가). 길이를 모르는 본문이다(ContentLength 없음).
type countReader struct {
	r     io.Reader
	n     atomic.Int64
	onOne func()
}

func (c *countReader) Read(p []byte) (int, error) {
	if c.n.Add(1) == 1 && c.onOne != nil {
		c.onOne()
	}
	return c.r.Read(p)
}

// putObsRaw 는 본문 reader 그대로 PUT 한다(멱등 키 없이).
func (e *env) putObsRaw(body io.Reader, opts ...reqOpt) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodPut, model.ObservationsPath, body)
	r.Header.Set("Content-Type", contentTypeJSON)
	r.RemoteAddr = "127.0.0.1:54321"
	for _, o := range opts {
		o(r)
	}
	w := httptest.NewRecorder()
	e.h.ServeHTTP(deadlineRecorder{w}, r)
	return w
}

// deadlineRecorder 는 연결 기한을 받는 기록기다 - 관측 처리기는 읽기 기한을 못 거는 연결의 본문을 안 읽는다(실제 연결은
// TestObservationConnectionIsReleased 가 잰다).
type deadlineRecorder struct{ *httptest.ResponseRecorder }

func (deadlineRecorder) SetReadDeadline(time.Time) error  { return nil }
func (deadlineRecorder) SetWriteDeadline(time.Time) error { return nil }

func jsonOf(t *testing.T, v any) string {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// obsEnv 는 전환 단계 · 공용 토큰 서버에 관리자 기기 m-a 와 그 세션(프로젝트 등록)을 세운다.
func obsEnv(t *testing.T) (*env, reqOpt) {
	e := newEnv(t, func(o *Options) { o.Token = sharedToken })
	adm := bearer(e.device("m-a", e.bootstrapOn("admin").AccountID))
	e.openSessionWith("cc-a", nil, adm)
	e.srv.obs.rate = newLimiter(0, 0, e.srv.now) // 기기당 한도는 TestObservationRefusalsBeforeTheBody 가 잰다
	return e, adm
}

func errCode(t *testing.T, w *httptest.ResponseRecorder) string {
	t.Helper()
	code, _ := errorOf(t, w)["code"].(string)
	return code
}

// 본문을 읽기 전의 거절(게이트 401 · 인가 403 · 한도 429 · 자리 429)은 본문을 한 바이트도 안 읽고 아무것도 안 쓴다. 모든 응답에 능력 머리가 있다.
func TestObservationRefusalsBeforeTheBody(t *testing.T) {
	type try struct {
		name   string
		e      *env
		opts   []reqOpt
		status int
		code   string
	}
	check := func(c try) {
		t.Helper()
		before := c.e.obsState()
		body := &countReader{r: strings.NewReader(jsonOf(t, obsDoc(1, nil)))}
		w := c.e.putObsRaw(body, c.opts...)
		if w.Code != c.status || (c.code != "" && errCode(t, w) != c.code) {
			t.Errorf("%s: %d %s", c.name, w.Code, w.Body.String())
		}
		if body.n.Load() != 0 {
			t.Errorf("%s: 거절 전에 본문을 %d 번 읽었다", c.name, body.n.Load())
		}
		if w.Header().Get(model.HeaderObservations) != "1" {
			t.Errorf("%s: 능력 머리가 없다", c.name)
		}
		if got := c.e.obsState(); got != before {
			t.Errorf("%s: 상태가 바뀌었다 %s → %s", c.name, before, got)
		}
	}

	acct := newEnv(t, func(o *Options) { o.Token = sharedToken; o.AuthMode = auth.ModeAccounts })
	check(try{"계정 단계 무자격", acct, nil, http.StatusUnauthorized, ""})

	e, adm := obsEnv(t)
	check(try{"전환 단계 공용 토큰", e, []reqOpt{bearer(sharedToken)}, http.StatusForbidden, "observation_forbidden"})
	anon := newEnv(t, nil)
	check(try{"전환 단계 무인증", anon, nil, http.StatusForbidden, "observation_forbidden"})
	for name, p := range map[string]auth.Principal{
		"화면 세션":       {Kind: auth.KindWeb, AccountID: "admin", Screen: true},
		"머리 없는 기기 토큰": {Kind: auth.KindDevice, AccountID: "admin", MachineID: "m-a", DeviceToken: "x"},
		"계정 없는 기기":    {Kind: auth.KindDevice, MachineID: "m-a", DeviceToken: "x", Bearer: true},
	} {
		fake := newEnv(t, func(o *Options) { o.Authenticator = fixedAuth{p} })
		check(try{name, fake, nil, http.StatusForbidden, "observation_forbidden"})
	}

	// 자리: 기기당 1 · 전체 2.
	release, ok := e.srv.obs.take("m-a")
	if !ok {
		t.Fatal("자리를 못 잡았다")
	}
	check(try{"같은 기기 동시", e, []reqOpt{adm}, http.StatusTooManyRequests, "obs_busy"})
	release()
	r1, _ := e.srv.obs.take("m-x")
	r2, _ := e.srv.obs.take("m-y")
	check(try{"서버 전체 동시", e, []reqOpt{adm}, http.StatusTooManyRequests, "obs_busy"})
	r1()
	r2()

	// 한도: 기기당 분당(순간 1 로 줄인다 - obsEnv 가 풀어 둔 것을 다시 건다). 첫 요청은 통과한다.
	e.srv.obs.rate = newLimiter(1, 1, e.srv.now)
	if w := e.putObsRaw(strings.NewReader(jsonOf(t, obsDoc(1, nil))), adm); w.Code != http.StatusOK {
		t.Fatalf("첫 관측 %d %s", w.Code, w.Body.String())
	}
	check(try{"분당 한도", e, []reqOpt{adm}, http.StatusTooManyRequests, "obs_rate_limited"})
	// 순서: 한도가 자리보다 앞이다 - 한도를 넘은 기기는 자리가 다 찼어도 obs_rate_limited 이고, 자리를 잡지 않는다(같은 기기의 다음
	// 정상 요청이 그 자리를 쓴다).
	r1, _ = e.srv.obs.take("m-x")
	r2, _ = e.srv.obs.take("m-y")
	check(try{"한도와 자리 둘 다 넘음", e, []reqOpt{adm}, http.StatusTooManyRequests, "obs_rate_limited"})
	r1()
	r2()
	if e.srv.obs.n != 0 {
		t.Fatalf("한도 거절이 자리 %d 개를 쥐고 남겼다", e.srv.obs.n)
	}
}

type fixedAuth struct{ p auth.Principal }

func (f fixedAuth) Authenticate(context.Context, auth.Request) auth.Decision {
	return auth.Decision{OK: true, Principal: f.p}
}

// 엄격 해석: 누락 · null · 축 없음 · 덧붙은 바이트 · 모르는 칸 · 상한 넘는 본문(길이 머리 없음 포함)은 4xx 이고 상태가 그대로다.
func TestObservationStrictBodyKeepsState(t *testing.T) {
	e, adm := obsEnv(t)
	if w := e.putObsRaw(strings.NewReader(jsonOf(t, obsDoc(1, nil))), adm); w.Code != http.StatusOK {
		t.Fatalf("첫 관측 %d %s", w.Code, w.Body.String())
	}
	before := e.obsState()
	axis := func(changed any) []any {
		w := map[string]any{"path": "/w/main", "is_main": true, "uncommitted": map[string]any{"paths": []string{}}}
		if changed != nil {
			w["changed"] = changed
		}
		return []any{w}
	}
	valid := jsonOf(t, obsDoc(2, nil))
	big := `{"project":"` + strings.Repeat("x", model.ObsBodyMax) + `"}`
	for _, c := range []struct {
		name, body string
		known      bool // 길이를 아는 본문인가
		status     int
		code       string
	}{
		{"워크트리 누락", jsonOf(t, obsDoc(2, map[string]any{"worktrees": nil})), true, 400, "obs_field_missing"},
		{"워크트리 null", jsonOf(t, obsDoc(2, map[string]any{"worktrees": json.RawMessage("null")})), true, 400, "obs_field_null"},
		{"null 축", jsonOf(t, obsDoc(2, map[string]any{"worktrees": axis(json.RawMessage("null"))})), true, 400, "obs_field_null"},
		{"객체도 오류도 없는 축", jsonOf(t, obsDoc(2, map[string]any{"worktrees": axis(nil)})), true, 400, "obs_axis_unknown"},
		{"정상 JSON 뒤 덧붙은 객체", valid + `{}`, true, 400, "trailing_data"},
		{"정상 JSON 뒤 덧붙은 글", valid + "\n x", false, 400, "trailing_data"},
		{"모르는 칸", jsonOf(t, obsDoc(2, map[string]any{"machine_id": "m-b"})), true, 400, "bad_json"},
		{"중첩의 모르는 칸", jsonOf(t, obsDoc(2, map[string]any{"worktrees": []any{map[string]any{"path": "/w", "is_main": true,
			"changed": map[string]any{"paths": []string{}, "extra": 1}, "uncommitted": map[string]any{"paths": []string{}}}}})), true, 400, "bad_json"},
		{"null 본문", "null", true, 400, "bad_json"},
		{"배열 본문", "[" + valid + "]", true, 400, "bad_json"},
		{"상한 + 1(길이 앎)", big, true, 413, "body_too_large"},
		{"상한 + 1(길이 머리 없음)", big, false, 413, "body_too_large"},
	} {
		var body io.Reader = strings.NewReader(c.body)
		if !c.known {
			body = &countReader{r: body}
		}
		w := e.putObsRaw(body, adm)
		if w.Code != c.status || errCode(t, w) != c.code {
			t.Errorf("%s: %d %s", c.name, w.Code, clipBody(w.Body.String()))
		}
		if got := e.obsState(); got != before {
			t.Errorf("%s: 상태가 바뀌었다 %s → %s", c.name, before, got)
		}
	}
	if w := e.putObsRaw(strings.NewReader(valid), adm); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"accepted":true`) {
		t.Fatalf("거절 뒤 정상 관측 %d %s", w.Code, w.Body.String())
	}
}

func decodeResult(t *testing.T, w *httptest.ResponseRecorder) model.ObservationResult {
	t.Helper()
	if w.Code != http.StatusOK {
		t.Fatalf("관측 %d %s", w.Code, w.Body.String())
	}
	var out model.ObservationResult
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	return out
}

// 받기 · 번호 판정 · want 발급 · 발급한 물음의 답 · tree_paths · want 실패의 접힘 · healthz 능력.
func TestObservationAcceptAndWant(t *testing.T) {
	e, adm := obsEnv(t)
	put := func(doc map[string]any) *httptest.ResponseRecorder {
		return e.putObsRaw(strings.NewReader(jsonOf(t, doc)), adm)
	}

	out := decodeResult(t, put(obsDoc(1, nil)))
	if !out.Accepted || out.StaleSeq || out.Unchanged || out.ObservedAt == nil || out.Want == nil || out.WantUnknown {
		t.Fatalf("첫 관측 %+v", out)
	}
	live := e.rawCell("SELECT count(*) FROM session WHERE project = '"+testProject+"' AND machine_id = 'm-a' AND state <> 'done'") != "0"
	if want := map[bool]int{true: model.ObsNextActiveS, false: model.ObsNextIdleS}[live]; out.NextAfterS != want {
		t.Errorf("next_after_s %d, 살아 있는 세션 %v", out.NextAfterS, live)
	}
	// 끝은 로컬(원격 보고가 없다) obsSHA(1). 주 아닌 워크트리 head obsSHA(2) × 끝, 끝 커밋의 명부 파일.
	if len(out.Want.Ancestry) != 1 || out.Want.Ancestry[0] != (model.ObsWantAncestry{SHA: obsSHA(2), TipSHA: obsSHA(1), Tip: "main"}) ||
		len(out.Want.Files) != 1 || out.Want.Files[0] != (model.ObsWantFile{Commit: obsSHA(1), Path: model.ObsWorkspaceDoc}) || out.Want.TreePaths != nil {
		t.Fatalf("want %+v", out.Want)
	}
	if n := e.rawCell("SELECT count(*) FROM observation_want WHERE machine_id = 'm-a'"); n != "2" {
		t.Fatalf("발급 기록 %s 행", n)
	}
	if strings.Contains(put(obsDoc(1, nil)).Body.String(), `"tree_paths"`) {
		t.Error("정의가 없는데 tree_paths 칸이 있다")
	}
	state := e.obsState()

	// 같은 seq · 같은 본문(age_ms 만 다름) = unchanged, 같은 seq 다른 본문 = 409, 낮은 seq = stale. 셋 다 쓰기 0(발급 연장 빼고).
	if o := decodeResult(t, put(obsDoc(1, map[string]any{"age_ms": 4000}))); !o.Accepted || !o.Unchanged || o.ObservedAt != nil {
		t.Errorf("재전송 %+v", o)
	}
	if w := put(obsDoc(1, map[string]any{"trigger": "hook:stop"})); w.Code != http.StatusConflict || errCode(t, w) != "obs_seq_reused" {
		t.Errorf("같은 seq 다른 본문 %d %s", w.Code, w.Body.String())
	}
	if got := e.obsState(); got != state {
		t.Errorf("재전송 · 409 가 상태를 바꿨다 %s → %s", state, got)
	}
	decodeResult(t, put(obsDoc(3, nil)))
	if o := decodeResult(t, put(obsDoc(2, nil))); o.Accepted || !o.StaleSeq {
		t.Errorf("낮은 seq %+v", o)
	}

	// 발급한 물음의 답은 남고, 발급 안 한 물음의 답은 버려 센다.
	answers := map[string]any{"ancestry": []any{
		map[string]string{"sha": obsSHA(2), "tip_sha": obsSHA(1), "result": "ancestor"},
		map[string]string{"sha": obsSHA(3), "tip_sha": obsSHA(1), "result": "ancestor"},
	}}
	o := decodeResult(t, put(obsDoc(4, map[string]any{"answers": answers})))
	if n := e.rawCell("SELECT count(*) FROM observation_answer"); n != "1" {
		t.Fatalf("답 %s 행", n)
	}
	if len(o.Want.Ancestry) != 0 {
		t.Errorf("답한 물음을 또 묻는다 %+v", o.Want.Ancestry)
	}
	metrics := e.do(http.MethodGet, "/metrics", nil, adm).Body.String()
	for _, line := range []string{`flightdeck_obs_answers_dropped_total{why="not_issued"} 1`, `flightdeck_obs_put_total{result="accepted"} 3`,
		`flightdeck_obs_put_total{result="unchanged"} 2`, `flightdeck_obs_put_total{result="stale"} 1`, `flightdeck_obs_put_total{result="refused"} 1`} {
		if !strings.Contains(metrics, line) {
			t.Errorf("지표에 %q 가 없다", line)
		}
	}
	if got := metricValue(t, metrics, `flightdeck_tx_lock_wait_seconds_count{lock="project_row"}`); got == "0" {
		t.Error("관측 적재의 프로젝트 행 대기가 계측에 없다")
	}

	// tree_paths 는 정의 전부의 합집합이다.
	now := time.Now().UTC().Format("2006-01-02T15:04:05.000000Z")
	e.rawExec(`INSERT INTO project_subproject(project, name, paths, created_at, updated_at) VALUES ('` + testProject + `', 'web', '["web","docs"]', '` +
		now + `', '` + now + `'), ('` + testProject + `', 'srv', '["server"]', '` + now + `', '` + now + `')`)
	if o := decodeResult(t, put(obsDoc(5, nil))); fmt.Sprint(o.Want.TreePaths) != "[docs server web]" {
		t.Errorf("tree_paths %v", o.Want.TreePaths)
	}

	// want 를 못 지으면(재료 읽기 실패) 적재는 그대로 200 이고 want:null · want_unknown 이다.
	e.rawExec(`ALTER TABLE project_subproject RENAME TO project_subproject_gone`)
	w := put(obsDoc(6, nil))
	e.rawExec(`ALTER TABLE project_subproject_gone RENAME TO project_subproject`)
	if o := decodeResult(t, w); !o.Accepted || o.Want != nil || !o.WantUnknown || !strings.Contains(w.Body.String(), `"want":null`) {
		t.Errorf("want 실패 %s", w.Body.String())
	}
	if got := e.rawCell("SELECT seq FROM observation_repo"); got != "6" {
		t.Errorf("want 실패가 적재를 되돌렸다(seq %s)", got)
	}

	// 원장 판이 이 바이너리 판과 다르면(판올림 · 내림 중) 503 이고 아무것도 안 쓴다.
	state = e.obsState()
	e.rawExec(`INSERT INTO schema_version(version, applied_at) VALUES (9999, '2026-12-01T00:00:00.000000Z')`)
	w = put(obsDoc(8, nil))
	e.rawExec(`DELETE FROM schema_version WHERE version = 9999`)
	if w.Code != http.StatusServiceUnavailable || errCode(t, w) != "obs_schema_mismatch" {
		t.Errorf("판 다름 %d %s", w.Code, w.Body.String())
	}
	if got := e.obsState(); got != state {
		t.Errorf("판 다름이 썼다 %s → %s", state, got)
	}

	if hz := e.do(http.MethodGet, "/healthz", nil).Body.String(); !strings.Contains(hz, `"observations":true`) {
		t.Errorf("healthz 능력 %s", hz)
	}
	// 멱등 키를 실어도 멱등 표에 안 들어간다(키 없는 길과 같다).
	idem := e.rawCell("SELECT count(*) FROM idempotency")
	decodeResult(t, e.putObsRaw(strings.NewReader(jsonOf(t, obsDoc(7, nil))), adm, withKey("k-obs")))
	if n := e.rawCell("SELECT count(*) FROM idempotency"); n != idem {
		t.Errorf("멱등 기록 %s → %s 행", idem, n)
	}
}

// 지우기와 관측: 관측이 먼저면 200 뒤 지우기가 자식까지 지워 고아 0, 지우기가 먼저면 404 · 쓰기 0.
func TestObservationAndProjectRemoval(t *testing.T) {
	e, adm := obsEnv(t)
	decodeResult(t, e.putObsRaw(strings.NewReader(jsonOf(t, obsDoc(1, nil))), adm))
	if got := e.obsState(); !strings.HasPrefix(got, "1/2/2/0/") {
		t.Fatalf("관측 뒤 상태 %s", got)
	}
	e.okBody(t, e.write(http.MethodPost, "/api/v1/projects/"+testProject+"/remove", map[string]any{"reason": "관측 뒤 지우기", "confirm": true}, bearer(sharedToken)), "지우기") // 관리자 기기 토큰은 못 지운다(auth.JudgeProjectAdmin)
	if got := e.obsState(); got != "0/0/0/0/-" {
		t.Fatalf("지운 뒤 관측 고아 %s", got)
	}
	w := e.putObsRaw(strings.NewReader(jsonOf(t, obsDoc(2, nil))), adm)
	if w.Code != http.StatusNotFound {
		t.Fatalf("지운 프로젝트에 관측 %d %s", w.Code, w.Body.String())
	}
	if got := e.obsState(); got != "0/0/0/0/-" {
		t.Fatalf("지운 뒤 관측이 썼다 %s", got)
	}
}

type obsClock struct{ at atomic.Int64 }

func (c *obsClock) now() time.Time       { return time.Unix(0, c.at.Load()).UTC() }
func (c *obsClock) set(t time.Time)      { c.at.Store(t.UnixNano()) }
func (c *obsClock) step(d time.Duration) { c.at.Add(int64(d)) }
func metricValue(t *testing.T, text, name string) string {
	t.Helper()
	m := regexp.MustCompile(`(?m)^` + regexp.QuoteMeta(name) + ` (\S+)$`).FindStringSubmatch(text)
	if m == nil {
		t.Fatalf("지표 %s 가 없다", name)
	}
	return m[1]
}

// 나이는 독립된 채집 시각 Tc 를 기준으로 잰다: 기기 시계(±10분)는 무관하고, observed_at 은 Tc 그대로(송신 전 대기만 빼면 된다), 본문 읽기 ·
// 잠금 대기는 observed_at 을 늦추지 않고 「적재 때의 나이」에 든다.
func TestObservationAgeFromAnIndependentCollectionTime(t *testing.T) {
	e, adm := obsEnv(t)
	clk := &obsClock{}
	e.svc = service.New(e.st, slog.New(slog.NewJSONHandler(e.logs, nil)), service.WithClock(clk.now))
	e.restart()
	e.srv.obs.rate = newLimiter(0, 0, e.srv.now)

	tc := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
	const send, read, lock = 300 * time.Millisecond, 2 * time.Second, time.Second
	clk.set(tc.Add(send)) // 채집 Tc → 기기가 300ms 뒤 보낸다
	held, release := make(chan struct{}), make(chan struct{})
	go func() {
		_ = e.st.ObsTx(context.Background(), "m-a", testProject, func(*store.ObsTx) error { close(held); <-release; return nil })
	}()
	<-held
	body := &countReader{r: strings.NewReader(jsonOf(t, obsDoc(1, map[string]any{"observed_at": tc.Add(10 * time.Minute).Format(time.RFC3339)}))),
		onOne: func() { clk.step(read) }}
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() { done <- e.putObsRaw(body, adm) }()
	deadline := time.Now().Add(4 * time.Second)
	for e.rawCell("SELECT count(*) FROM pg_locks WHERE locktype = 'advisory' AND NOT granted") == "0" {
		if time.Now().After(deadline) {
			t.Fatal("관측 적재가 잠금을 기다리지 않았다")
		}
		time.Sleep(10 * time.Millisecond)
	}
	clk.step(lock)
	close(release)
	out := decodeResult(t, <-done)
	if out.ObservedAt == nil || !out.ObservedAt.Equal(tc) {
		t.Fatalf("observed_at %v, Tc %v", out.ObservedAt, tc)
	}
	if got := e.rawCell("SELECT observed_at FROM observation_repo"); got != tc.Format("2006-01-02T15:04:05.000000Z") {
		t.Errorf("적힌 observed_at %s", got)
	}
	m := e.do(http.MethodGet, "/metrics", nil, adm).Body.String()
	if got := metricValue(t, m, "flightdeck_obs_send_delay_seconds_sum"); got != "0.300000" {
		t.Errorf("송신 전 대기 합 %s", got)
	}
	if got := metricValue(t, m, "flightdeck_obs_age_at_load_seconds_sum"); got != fmt.Sprintf("%.6f", (send+read+lock).Seconds()) {
		t.Errorf("적재 때 나이 합 %s", got)
	}

	// 기기 시계가 10분 늦어도 같다.
	tc2 := tc.Add(time.Hour)
	clk.set(tc2.Add(send))
	out = decodeResult(t, e.putObsRaw(strings.NewReader(jsonOf(t, obsDoc(2, map[string]any{"observed_at": tc2.Add(-10 * time.Minute).Format(time.RFC3339)}))), adm))
	if out.ObservedAt == nil || !out.ObservedAt.Equal(tc2) {
		t.Fatalf("두 번째 observed_at %v, Tc %v", out.ObservedAt, tc2)
	}
}

// 라우트 글자와 판정 상수가 같다(갈리면 멱등 면제 · 능력 머리가 그 라우트를 놓친다). 본문을 스스로 읽는 고정 경로 라우트는 관측 하나다.
func TestObservationRouteUsesItsConstant(t *testing.T) {
	n := 0
	for _, site := range registeredRoutes(t) {
		if JudgeOwnBodyWrite(site.method, site.path) && !strings.Contains(site.path, "{") {
			n++
			if site.method != http.MethodPut || site.path != model.ObservationsPath {
				t.Errorf("%s %s 가 판정에 걸린다", site.method, site.path)
			}
		}
	}
	if n != 1 {
		t.Errorf("본문을 스스로 읽는 고정 경로 라우트 %d 개(관측 하나여야 한다)", n)
	}
}

// 나무 축의 세 상태를 저장까지 가른다: top 누락 · null 은 400(원장 불변 - 「모름」을 빈 나무로 적지 않는다), 빈 top 은 빈 나무로 적는다.
// present 의 null 값은 400(참거짓으로 풀면 조용히 false), 명시한 false 는 false 로, present 를 빼면 모든 경로가 미확인(빈 맵)으로 적힌다.
func TestObservationTreeStatesAreKeptApart(t *testing.T) {
	e, adm := obsEnv(t)
	tree := func(over map[string]any) map[string]any {
		tr := map[string]any{"commit": obsSHA(1), "top": []string{"docs", "server"}, "present": map[string]any{"docs": true}}
		for k, v := range over {
			if v == nil {
				delete(tr, k)
			} else {
				tr[k] = v
			}
		}
		return obsDoc(1, map[string]any{"default_branch": map[string]any{"name": "main", "local_sha": obsSHA(1), "tree": tr}})
	}
	before := e.obsState()
	for _, c := range []struct {
		name string
		over map[string]any
		code string
	}{
		{"top 누락", map[string]any{"top": nil}, "obs_field_missing"},
		{"top null", map[string]any{"top": json.RawMessage("null")}, "obs_field_null"},
		{"present 값 null", map[string]any{"present": map[string]any{"docs": nil}}, "obs_field_null"},
	} {
		if w := e.putObsRaw(strings.NewReader(jsonOf(t, tree(c.over))), adm); w.Code != http.StatusBadRequest || errCode(t, w) != c.code {
			t.Errorf("%s: %d %s", c.name, w.Code, w.Body.String())
		}
		if got := e.obsState(); got != before {
			t.Fatalf("%s: 거절한 관측이 원장을 바꿨다 %s → %s", c.name, before, got)
		}
	}
	stored := func(seq int, over map[string]any) string {
		t.Helper()
		doc := tree(over)
		doc["seq"] = seq
		if w := e.putObsRaw(strings.NewReader(jsonOf(t, doc)), adm); w.Code != http.StatusOK {
			t.Fatalf("seq %d: %d %s", seq, w.Code, w.Body.String())
		}
		return e.rawCell(`SELECT default_tree FROM observation_repo`)
	}
	sha := obsSHA(1)
	for _, c := range []struct {
		name string
		seq  int
		over map[string]any
		want string
	}{
		{"빈 나무", 1, map[string]any{"top": []string{}, "present": map[string]any{"docs": false}},
			`{"commit":"` + sha + `","top":[],"top_truncated":false,"present":{"docs":false}}`},
		{"present 없음 = 모두 미확인", 2, map[string]any{"present": nil},
			`{"commit":"` + sha + `","top":["docs","server"],"top_truncated":false,"present":{}}`},
		{"명시한 참", 3, nil, `{"commit":"` + sha + `","top":["docs","server"],"top_truncated":false,"present":{"docs":true}}`},
	} {
		if got := stored(c.seq, c.over); got != c.want {
			t.Errorf("%s: 적힌 나무 %s(기대 %s)", c.name, got, c.want)
		}
	}
}

// 지문 계약: 같은 seq 를 다시 보내며 기기 채집 시각(observed_at)만 새로 찍어도 unchanged 다 - 409 가 아니고, 쓰기 0(처음 적힌 기기 시각
// 그대로)이다. 내용이 다르면 그대로 409 다.
func TestObservationResendWithANewDeviceTimeIsUnchanged(t *testing.T) {
	e, adm := obsEnv(t)
	put := func(doc map[string]any) (int, model.ObservationResult) {
		t.Helper()
		w := e.putObsRaw(strings.NewReader(jsonOf(t, doc)), adm)
		var out model.ObservationResult
		if w.Code == http.StatusOK {
			if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
				t.Fatal(err)
			}
		}
		return w.Code, out
	}
	if code, _ := put(obsDoc(1, nil)); code != http.StatusOK {
		t.Fatalf("첫 관측 %d", code)
	}
	before, dev := e.obsState(), e.rawCell(`SELECT device_at FROM observation_repo`)
	if code, out := put(obsDoc(1, map[string]any{"observed_at": "2026-12-01T09:00:07Z"})); code != http.StatusOK || !out.Unchanged {
		t.Fatalf("시각만 다른 재전송 %d %+v", code, out)
	}
	if e.obsState() != before || e.rawCell(`SELECT device_at FROM observation_repo`) != dev {
		t.Fatalf("시각만 다른 재전송이 썼다")
	}
	if code, _ := put(obsDoc(1, map[string]any{"trigger": "agent:other"})); code != http.StatusConflict {
		t.Fatalf("내용이 다른 같은 seq %d", code)
	}
}
