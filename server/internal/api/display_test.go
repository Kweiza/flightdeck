package api

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/service"
	"github.com/kweiza/flightdeck/internal/store"
	"github.com/kweiza/flightdeck/internal/store/storetest/freshstore"
)

// displayMode 는 차등 시험의 표시 갈래다.
type displayMode int

const (
	displayOff     displayMode = iota // main 과 같은 조립 - 표시 원장 없음
	displayBroken                     // 표시 원장을 열었다 닫음 - 표시의 모든 원장 일이 실패한다
	displayWorking                    // 표시 정상
)

// newDisplayEnv 는 newEnv 와 같은 서버에 표시 원장을 mode 대로 단다.
func newDisplayEnv(t *testing.T, mode displayMode, tune func(*Options)) *env {
	t.Helper()
	repo := filepath.Join(t.TempDir(), "repo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	logs := &syncBuffer{}
	log := slog.New(slog.NewJSONHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	st, dbPath := freshstore.OpenOn(t, freshstore.Postgres, log)
	svc := service.New(st, log)
	opt := Options{Log: log}
	if mode != displayOff {
		d, err := store.OpenDisplay(dbPath, log)
		if err != nil {
			t.Fatalf("표시 원장: %v", err)
		}
		if mode == displayBroken {
			_ = d.Close()
		} else {
			t.Cleanup(func() { _ = d.Close() })
		}
		opt.Display = d
	}
	if tune != nil {
		tune(&opt)
	}
	srv := newServer(svc, opt)
	return &env{t: t, srv: srv, h: srv.handler(), st: st, svc: svc, logs: logs, dbPath: dbPath, repo: repo}
}

// displayDevice 는 계정 · 기기 행을 달고 그 기기 토큰을 낸다.
func displayDevice(e *env, machine string) string {
	e.member("acc-" + machine)
	return e.device(machine, "acc-"+machine)
}

func TestDisplayRoutesStartEndRead(t *testing.T) {
	e := newDisplayEnv(t, displayWorking, nil)
	sess := e.openSession("cc-1")
	for _, id := range []string{"a", "b"} {
		e.okBody(t, e.write(http.MethodPost, "/api/v1/items", map[string]any{"project": testProject, "session_id": sess, "id": id, "title": id, "body": id}), "항목")
	}
	tok := displayDevice(e, "m-run")
	other := displayDevice(e, "m-other")

	w := e.do(http.MethodPost, RunsStartPath, map[string]any{"tool_use_id": "toolu_1", "session_cc": "cc-1", "project": testProject, "items": []string{"a", "zz"}}, bearer(tok))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `{"item":"a","result":"started"}`) || !strings.Contains(w.Body.String(), `{"item":"zz","result":"unknown"}`) {
		t.Fatalf("시작 %d %s", w.Code, w.Body.String())
	}
	// 읽기 - 열린 run 하나
	w = e.do(http.MethodGet, RunsPath+"?project="+testProject, nil, bearer(other))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"item":"a","open":1,"stale":0`) {
		t.Fatalf("읽기 %d %s", w.Code, w.Body.String())
	}
	// 남의 기기는 끝내지 못한다
	if w = e.do(http.MethodPost, RunsEndPath, map[string]any{"tool_use_id": "toolu_1"}, bearer(other)); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"ended":0`) {
		t.Fatalf("남의 끝 %d %s", w.Code, w.Body.String())
	}
	if w = e.do(http.MethodPost, RunsEndPath, map[string]any{"tool_use_id": "toolu_1", "agent_id": "ag-1"}, bearer(tok)); !strings.Contains(w.Body.String(), `"ended":1`) {
		t.Fatalf("끝 %d %s", w.Code, w.Body.String())
	}
	// 화면 읽기(무인증 전환 서버의 루프백 - 보드와 같은 범위)
	if w = e.do(http.MethodGet, UIRunsPath+"?project="+testProject, nil); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"open":0`) {
		t.Fatalf("화면 읽기 %d %s", w.Code, w.Body.String())
	}
	// 기기 토큰이 아니면 적지 못한다 · 꼴 밖은 400 · 모르는 칸은 400
	if w = e.do(http.MethodPost, RunsStartPath, map[string]any{"tool_use_id": "t", "session_cc": "c", "project": testProject, "items": []string{"a"}}); w.Code != http.StatusForbidden {
		t.Errorf("무인증 시작 %d", w.Code)
	}
	if w = e.do(http.MethodPost, RunsEndPath, map[string]any{"tool_use_id": "a b"}, bearer(tok)); w.Code != http.StatusBadRequest {
		t.Errorf("꼴 밖 %d", w.Code)
	}
	if w = e.do(http.MethodPost, RunsEndPath, map[string]any{"tool_use_id": "t", "extra": 1}, bearer(tok)); w.Code != http.StatusBadRequest {
		t.Errorf("모르는 칸 %d", w.Code)
	}
	// 다른 메서드 · 이웃 경로는 표시 사슬이 아니다(업무의 응답을 받는다)
	if JudgeDisplayPath(http.MethodGet, RunsStartPath) || JudgeDisplayPath(http.MethodPost, RunsPath) || JudgeDisplayPath(http.MethodPost, RunsStartPath+"/") {
		t.Error("표시 경로 판정이 틀렸다")
	}
	// 경로 표(displayRoutes)와 클라이언트가 쓰는 경로 상수가 같은 넷이다
	want := map[string]bool{"POST " + RunsStartPath: true, "POST " + RunsEndPath: true, "GET " + RunsPath: true, "GET " + UIRunsPath: true}
	if !maps.Equal(displayPatterns, want) {
		t.Errorf("표시 경로 표 %v, want %v", displayPatterns, want)
	}
}

// TestDisplayReadsPassViewGate 는 표시 읽기 · 시작이 업무 읽기와 같은 열람 관문(auth.CanView)을 지나고, 걸러지면 없는 프로젝트를 물은 답과
// 같은 404 인지 잰다(run 요약 · started/unknown 이 볼 수 없는 프로젝트의 카드 있음을 알리지 않게).
func TestDisplayReadsPassViewGate(t *testing.T) {
	blind := auth.Principal{Kind: auth.KindBootstrap}
	e := newDisplayEnv(t, displayWorking, func(o *Options) { o.Authenticator = fixedAuth{p: blind} })
	missing := ClassifyError(projectNotFound(testProject))
	for _, path := range []string{RunsPath, UIRunsPath} {
		w := e.do(http.MethodGet, path+"?project="+testProject, nil)
		var body ErrorBody
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || w.Code != http.StatusNotFound || body.Error.Code != missing.Code ||
			body.Error.Message != missing.Message {
			t.Errorf("%s: 볼 수 없는 주체의 읽기 %d %s(기대 404 %s %q)", path, w.Code, w.Body.String(), missing.Code, missing.Message)
		}
	}
	// 시작은 기기 주체만 닿으므로, 관문 판정을 기기 주체로 직접 잰다 - 볼 수 없으면(계정 없는 기기) 기기 판정에서, 볼 수 있으면 통과다
	for _, c := range []struct {
		p    auth.Principal
		code int
	}{
		{blind, http.StatusForbidden},
		{auth.Principal{Kind: auth.KindDevice, MachineID: "m", AccountID: "a", Role: auth.RoleMember}, http.StatusOK},
	} {
		e := newDisplayEnv(t, displayWorking, func(o *Options) { o.Authenticator = fixedAuth{p: c.p} })
		w := e.do(http.MethodPost, RunsStartPath, map[string]any{"tool_use_id": "toolu_v", "session_cc": "cc-1", "project": testProject, "items": []string{"a"}})
		if w.Code != c.code {
			t.Errorf("시작(%+v) %d %s(기대 %d)", c.p, w.Code, w.Body.String(), c.code)
		}
	}
}

// TestHealthzMarksWorkerRuns 는 표시를 배선한 서버만 healthz 에 worker_runs 를 싣는지 잰다 - 클라이언트는 이 표지를 본 서버에만 표시 보고를
// 보낸다(옛 서버 · 표시 원장 없는 서버에는 칸이 없다).
func TestHealthzMarksWorkerRuns(t *testing.T) {
	for mode, want := range map[displayMode]bool{displayOff: false, displayWorking: true} {
		e := newDisplayEnv(t, mode, nil)
		w := e.do(http.MethodGet, "/healthz", nil)
		if got := strings.Contains(w.Body.String(), `"worker_runs":true`); got != want || strings.Contains(w.Body.String(), `"worker_runs":false`) {
			t.Errorf("갈래 %d: healthz 의 worker_runs %v(기대 %v) %s", mode, got, want, w.Body.String())
		}
	}
}

// TestDisplayRateLimitIsSeparate 는 표시 보고가 업무 한도 몫을 쓰지 않고, 표시 한도를 다 써도 업무가 통하는지 잰다.
func TestDisplayRateLimitIsSeparate(t *testing.T) {
	e := newDisplayEnv(t, displayWorking, func(o *Options) {
		o.RatePerMinute, o.Burst = 1, 2
		o.DisplayRatePerMinute = 1
	})
	tok := displayDevice(e, "m-run")
	// 표시: 첫 하나만 통하고 나머지는 표시 한도
	for i := 0; i < 5; i++ {
		w := e.do(http.MethodPost, RunsEndPath, map[string]any{"tool_use_id": "toolu_x"}, bearer(tok))
		if want := map[bool]int{true: http.StatusOK, false: http.StatusTooManyRequests}[i == 0]; w.Code != want {
			t.Fatalf("표시 %d번째 %d(기대 %d) %s", i, w.Code, want, w.Body.String())
		}
		if i > 0 && !strings.Contains(w.Body.String(), "display_rate_limited") {
			t.Fatalf("표시 거절이 표시 한도가 아니다: %s", w.Body.String())
		}
	}
	// 업무: 순간 허용치 둘이 그대로 남아 있다(표시 여섯 건이 업무 몫을 안 썼다)
	for i := 0; i < 2; i++ {
		if w := e.do(http.MethodGet, "/api/v1/items?project="+testProject, nil); w.Code == http.StatusTooManyRequests {
			t.Fatalf("업무 %d번째가 한도에 걸렸다 - 표시가 업무 몫을 썼다", i)
		}
	}
	// 업무 몫을 다 쓴 뒤에도 표시는 제 버킷대로다(업무 거절이 표시 거절 코드로 새지 않는다)
	if w := e.do(http.MethodGet, "/api/v1/items?project="+testProject, nil); w.Code != http.StatusTooManyRequests || !strings.Contains(w.Body.String(), `"rate_limited"`) {
		t.Fatalf("업무 세 번째 %d %s", w.Code, w.Body.String())
	}
}

// 차등 정규화 - 업무 응답에서 매번 달라지는 값(시각 · 무작위 id · 요청 id)만 지운다. 정수(event 번호 · 차례 번호)는 그대로 맞댄다.
var (
	diffStamp = regexp.MustCompile(`\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(\.\d+)?(Z|[+-]\d{2}:\d{2})`)
	diffULID  = regexp.MustCompile(`\b[0-9A-HJKMNP-TV-Z]{26}\b`)
	diffReqID = regexp.MustCompile(`"request_id":"[^"]*"`)
	diffAgo   = regexp.MustCompile(`\d+(초|분|시간|일) 전`)
	diffAge   = regexp.MustCompile(`"oldest":\d+`) // 큐 잔고의 가장 오래된 항목 나이(나노초 - 벽시계)
)

func diffNormalize(body string, ids map[string]string) string {
	body = diffReqID.ReplaceAllString(body, `"request_id":"R"`)
	body = diffStamp.ReplaceAllString(body, "T")
	body = diffAgo.ReplaceAllString(body, "N 전")
	body = diffAge.ReplaceAllString(body, `"oldest":N`)
	return diffULID.ReplaceAllStringFunc(body, func(id string) string {
		if v, ok := ids[id]; ok {
			return v
		}
		ids[id] = fmt.Sprintf("ID%d", len(ids)+1)
		return ids[id]
	})
}

// businessScript 는 업무 각본 하나를 돌려 응답(상태 + 정규화한 본문)들을 낸다. between 은 업무 요청 사이마다 불린다(표시 보고를 끼워 넣는 자리).
func businessScript(t *testing.T, e *env, between func(step int)) []string {
	t.Helper()
	ids := map[string]string{}
	var out []string
	rec := func(w *httptest.ResponseRecorder) {
		out = append(out, fmt.Sprintf("%d %s", w.Code, diffNormalize(strings.ReplaceAll(w.Body.String(), e.repo, "REPO"), ids)))
		between(len(out))
	}
	sess := e.openSession("cc-1")
	between(0)
	for _, id := range []string{"a", "b", "c"} {
		rec(e.write(http.MethodPost, "/api/v1/items", map[string]any{"project": testProject, "session_id": sess, "id": id, "title": id, "body": id}))
	}
	rec(e.write(http.MethodPost, "/api/v1/items/a/claim", map[string]any{"project": testProject, "session_id": sess}))
	rec(e.write(http.MethodPost, "/api/v1/items/b/label", map[string]any{"project": testProject, "session_id": sess, "add": []string{judge.StatusRunning}}))
	rec(e.write(http.MethodPost, "/api/v1/items/c/label", map[string]any{"project": testProject, "session_id": sess, "add": []string{judge.StatusHumanDone}}))
	rec(e.write(http.MethodPost, "/api/v1/items/a/finish", map[string]any{"project": testProject, "session_id": sess,
		"outcome": "done", "title": "닫음", "body": "닫는다. 기각한 것 없음, 안 한 것 없음"}))
	rec(e.write(http.MethodPost, "/api/v1/items/b/label", map[string]any{"project": testProject, "session_id": sess, "remove": []string{judge.StatusRunning}}))
	rec(e.do(http.MethodGet, "/ui/board.json?project="+testProject, nil))
	rec(e.do(http.MethodGet, "/api/v1/items/a?project="+testProject, nil))
	rec(e.do(http.MethodGet, "/api/v1/items/c?project="+testProject, nil))
	rec(e.do(http.MethodGet, "/api/v1/judgments?project="+testProject, nil))
	rec(e.do(http.MethodPost, RunsStartPath+"x", nil)) // 표시 경로 이웃의 모르는 경로는 업무의 404 그대로다
	rec(e.do(http.MethodGet, RunsStartPath, nil))      // 표시 경로의 다른 메서드도 업무 사슬이다
	// healthz 는 표시 배선 표지(worker_runs) 칸 하나만 갈래마다 다르다 - 그 칸을 빼고 맞댄다(TestHealthzMarksWorkerRuns 가 칸 자체를 잰다)
	hz := e.do(http.MethodGet, "/healthz", nil)
	hz.Body = bytes.NewBufferString(strings.Replace(hz.Body.String(), `,"worker_runs":true`, "", 1))
	rec(hz)
	var evMax string
	evMax = e.rawCell("SELECT coalesce(max(id), 0) FROM event")
	out = append(out, "event max "+evMax)
	return out
}

// TestDisplayLeavesBusinessBytesUnchanged 는 표시가 없음(main) · 표시가 실패함 · 표시가 정상이고 표시 보고를 업무 사이마다 끼워 넣음, 세
// 서버에서 같은 업무 각본의 응답 상태 · 본문 · event 번호가 같은지 잰다. 다른 것은 healthz 의 표시 배선 표지 칸 하나뿐이다.
func TestDisplayLeavesBusinessBytesUnchanged(t *testing.T) {
	run := func(mode displayMode) []string {
		e := newDisplayEnv(t, mode, nil)
		var tok string
		if mode != displayOff {
			tok = displayDevice(e, "m-run")
		}
		return businessScript(t, e, func(step int) {
			if mode == displayOff {
				return
			}
			tu := fmt.Sprintf("toolu_%d", step)
			ws := e.do(http.MethodPost, RunsStartPath, map[string]any{"tool_use_id": tu, "session_cc": "cc-1", "project": testProject, "items": []string{"a", "b", "c"}}, bearer(tok))
			we := e.do(http.MethodPost, RunsEndPath, map[string]any{"tool_use_id": tu}, bearer(tok))
			wr := e.do(http.MethodGet, UIRunsPath+"?project="+testProject, nil)
			want := http.StatusOK
			if mode == displayBroken {
				want = http.StatusServiceUnavailable
			}
			// 각본 첫머리(항목 전)의 시작은 카드가 없어 unknown 이지만 성공이다
			if ws.Code != want || we.Code != want || wr.Code != want {
				t.Fatalf("표시 보고(%d) %d %d %d - %s", mode, ws.Code, we.Code, wr.Code, ws.Body.String())
			}
		})
	}
	base := run(displayOff)
	for _, mode := range []displayMode{displayBroken, displayWorking} {
		got := run(mode)
		if len(got) != len(base) {
			t.Fatalf("갈래 %d: 응답 수 %d(기대 %d)", mode, len(got), len(base))
		}
		for i := range base {
			if got[i] != base[i] {
				t.Errorf("갈래 %d 의 %d번째 업무 응답이 main 과 다르다\n main %s\n 얻음 %s", mode, i, base[i], got[i])
			}
		}
	}
}

// TestDisplayRateLimitKeysRequesterBehindProxy 는 FD_TLS=proxy 뒤에서 표시 한도가 프록시 주소가 아니라 요청자마다 따로 세는지 잰다 -
// 원격 주소로 지으면 프록시 뒤 기기 전부가 한 버킷을 나눠, 한 기기가 남의 표시를 굶긴다.
func TestDisplayRateLimitKeysRequesterBehindProxy(t *testing.T) {
	pol := auth.TLSPolicy{Mode: auth.TLSProxy, Trusted: []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")}}
	e := newDisplayEnv(t, displayWorking, func(o *Options) { o.TLS = pol; o.DisplayRatePerMinute = 1 })
	tok := displayDevice(e, "m-run")
	via := func(client string) []reqOpt {
		return []reqOpt{bearer(tok), withRemote("10.9.8.7:1234"), withHeader("X-Forwarded-Proto", "https"), withHeader("X-Forwarded-For", client)}
	}
	end := map[string]any{"tool_use_id": "toolu_x"}
	if w := e.do(http.MethodPost, RunsEndPath, end, via("192.0.2.1")...); w.Code != http.StatusOK {
		t.Fatalf("첫 요청자의 첫 보고 %d %s", w.Code, w.Body.String())
	}
	if w := e.do(http.MethodPost, RunsEndPath, end, via("192.0.2.1")...); w.Code != http.StatusTooManyRequests {
		t.Fatalf("첫 요청자의 둘째 보고가 한도에 안 걸렸다 %d", w.Code)
	}
	if w := e.do(http.MethodPost, RunsEndPath, end, via("198.51.100.9")...); w.Code != http.StatusOK {
		t.Fatalf("같은 프록시 뒤 다른 요청자가 남의 표시 한도에 걸렸다 %d %s", w.Code, w.Body.String())
	}
}
