package main

import (
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/api"
	"github.com/kweiza/flightdeck/internal/runview"
)

// 작업자 run 표시 훅(hook_worker_run.go)의 시험이다: 페이로드 칸 해석이 서로 번지지 않는지, 표시 폴더 밖(업무 표식 · 띄우기 기록 · 복구
// 묶음)을 건드리지 않는지, 보내기의 남김 · 버림 갈래.

func TestRunDisplayReportReadsFieldsIndependently(t *testing.T) {
	proj := func(string) string { return "p" }
	pre := func(over map[string]any, input any) []byte {
		m := map[string]any{"session_id": "cc-1", "cwd": "/w", "hook_event_name": "PreToolUse", "tool_name": "Agent", "tool_use_id": "toolu_1",
			"tool_input": input}
		maps.Copy(m, over)
		b, _ := json.Marshal(m)
		return b
	}
	in := map[string]any{"prompt": "일 fd:a fd:none fd:b fd:a", "subagent_type": "general-purpose"}
	// 표시와 무관한 칸이 꼴 밖이어도(문자열 자리의 객체 · 배열) 보고는 선다
	path, body := RunDisplayReport(pre(map[string]any{"prompt_id": map[string]any{"x": 1}, "permission_mode": []int{1}}, in), proj)
	want := runview.StartInput{ToolUse: "toolu_1", CC: "cc-1", Project: "p", Items: []string{"a", "b"}}
	if path != api.RunsStartPath || !reflect.DeepEqual(body, want) {
		t.Fatalf("시작 보고 %q %+v(기대 %+v)", path, body, want)
	}
	for name, raw := range map[string][]byte{
		"객체 아님":         []byte(`[1,2]`),
		"깨진 JSON":       []byte(`{"hook_event_name":`),
		"지시가 글 아님":      pre(nil, map[string]any{"prompt": 7}),
		"tool_input 배열": pre(nil, []any{"fd:a"}),
		"작업자의 작업자":      pre(map[string]any{"agent_id": "ag"}, in),
		"건너뛰는 종류":       pre(nil, map[string]any{"prompt": "fd:a", "subagent_type": "Explore"}),
		"호출 id 꼴 밖":     pre(map[string]any{"tool_use_id": "a b"}, in),
		"대화 id 없음":      pre(map[string]any{"session_id": 3}, in),
		"카드 없음":         pre(nil, map[string]any{"prompt": "fd:none"}),
		"모르는 사건":        pre(map[string]any{"hook_event_name": "PostToolUse"}, in),
	} {
		if p, _ := RunDisplayReport(raw, proj); p != "" {
			t.Errorf("%s: 보고를 지었다(%s)", name, p)
		}
	}
	if p, _ := RunDisplayReport(pre(nil, in), func(string) string { return "" }); p != "" {
		t.Errorf("저장소 밖에서 보고를 지었다")
	}
	// 끝: meta.json 의 toolUseId 로
	path, body = RunDisplayReport([]byte(closePayload(t, "/w", "ag1", "toolu_9", "끝")), proj)
	if path != api.RunsEndPath || !reflect.DeepEqual(body, runview.EndInput{ToolUse: "toolu_9", AgentID: "ag1"}) {
		t.Fatalf("끝 보고 %q %+v", path, body)
	}
	if p, _ := RunDisplayReport([]byte(closePayloadMeta(t, "/w", "ag2", map[string]any{"toolUseId": "toolu_9", "parentAgentId": "agp"}, "")), proj); p != "" {
		t.Errorf("작업자의 작업자 끝을 보고했다")
	}
	if p, _ := RunDisplayReport([]byte(closePayloadMeta(t, "/w", "ag3", nil, "")), proj); p != "" {
		t.Errorf("meta 없는 끝을 보고했다")
	}
}

// snapshotTree 는 dir 아래 파일마다 내용과 수정 시각이다.
func snapshotTree(t *testing.T, dir string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.Walk(dir, func(p string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return err
		}
		b, rerr := os.ReadFile(p)
		if rerr != nil {
			return rerr
		}
		out[p] = string(b) + "|" + info.ModTime().UTC().Format(time.RFC3339Nano)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// runTestServer 는 표시 훅 시험의 서버 항목 이름이다(능력 표지 캐시의 열쇠).
const runTestServer = "run-main"

// runRig 는 표시 훅 시험의 받침이다: 응답 상태를 바꿀 수 있는 가짜 서버, 그 서버를 가리키는 이름 있는 서버 항목(능력 표지 캐시의 열쇠),
// 그리고 그 서버 앞으로 보낸 요청 기록.
type runRig struct {
	t      *testing.T
	h      *harness
	env    map[string]string
	mu     sync.Mutex
	status int
	got    []string
}

func newRunRig(t *testing.T) *runRig {
	t.Helper()
	r := &runRig{t: t, h: newHarness(t), status: http.StatusServiceUnavailable}
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		b, _ := io.ReadAll(req.Body)
		r.mu.Lock()
		defer r.mu.Unlock()
		r.got = append(r.got, req.Method+" "+req.URL.Path+" "+string(b))
		w.WriteHeader(r.status)
	}))
	t.Cleanup(fake.Close)
	r.env = maps.Clone(r.h.env)
	delete(r.env, "FD_URL") // 주소는 이름 있는 서버 항목에서 - 능력 표지 캐시가 그 이름으로 묶인다
	r.env["FD_TOKEN"] = "fdd_displaytesttoken"
	cfg, _ := ConfigPath(envOf(r.env), r.h.home)
	if err := SaveConfig(cfg, Config{Servers: []ServerEntry{{Name: runTestServer, URL: fake.URL}}}); err != nil {
		t.Fatal(err)
	}
	return r
}

// caps 는 다른 훅이 /healthz 로 적어 두는 능력 표지 캐시를 at 시각으로 둔다(workerRuns 가 표시 배선 표지).
func (r *runRig) caps(workerRuns bool, at time.Time) {
	r.t.Helper()
	root, err := turnRoot(agentRoot(envOf(r.env), r.h.home), runTestServer)
	if err != nil {
		r.t.Fatal(err)
	}
	defer root.close()
	if err := writeTurnJSON(root, "caps.json", chatCaps{At: at.UTC(), SessionMarks: true, WorkerRuns: workerRuns}); err != nil {
		r.t.Fatal(err)
	}
}

func (r *runRig) setStatus(code int) {
	r.mu.Lock()
	r.status = code
	r.mu.Unlock()
}

func (r *runRig) sent() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.got)
}

func (r *runRig) hooks() string { return filepath.Join(r.h.home, ".claude", "hooks") }

func (r *runRig) spooled() int {
	n, _ := os.ReadDir(filepath.Join(r.hooks(), runDisplayDirName, "spool"))
	return len(n)
}

func (r *runRig) hook(env map[string]string, payload string) {
	r.t.Helper()
	if code, out := r.h.runEnv(env, payload, "hook", "worker-run"); code != 0 || out != "" {
		r.t.Fatalf("표시 훅이 말했다(%d): %q", code, out)
	}
}

func TestWorkerRunHookTouchesOnlyItsFolder(t *testing.T) {
	r := newRunRig(t)
	r.caps(true, time.Now())
	repo := fdRepo(t, true)

	// 업무 폴더에 낡은 파일을 둔다 - 업무 청소 기한(10분 · 14일 · 30일)을 넘긴 것들이라 업무 훅이라면 지울 것들이다
	hooks := r.hooks()
	old := time.Now().Add(-40 * 24 * time.Hour)
	for _, f := range []string{"fd-worker-once/card2-x", "fd-worker-cards/s/t", "fd-worker-close.rejected/a.replay.json", "fd-worker-close.log"} {
		p := filepath.Join(hooks, f)
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(f), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, old, old); err != nil {
			t.Fatal(err)
		}
	}
	before := snapshotTree(t, hooks)
	business := func() map[string]string {
		snap := snapshotTree(t, hooks)
		for p := range snap {
			if strings.Contains(p, string(filepath.Separator)+runDisplayDirName+string(filepath.Separator)) {
				delete(snap, p)
			}
		}
		return snap
	}

	// 서버가 일시 거절(503)이면 보고는 남는다
	r.hook(r.env, cardPayload(t, repo, "toolu_1", map[string]any{"prompt": "일 fd:a", "prompt_id": 5}))
	if n := r.spooled(); n != 1 {
		t.Fatalf("일시 거절 뒤 스풀 %d(기대 1)", n)
	}
	// 다음 훅(끝)이 앞 보고부터 보낸다 - 성공이면 둘 다 지운다
	r.setStatus(http.StatusOK)
	r.hook(r.env, closePayload(t, repo, "ag1", "toolu_1", "끝"))
	if n := r.spooled(); n != 0 {
		t.Fatalf("성공 뒤 스풀 %d(기대 0)", n)
	}
	got := r.sent()
	if len(got) != 3 || !strings.HasPrefix(got[1], "POST "+api.RunsStartPath+" ") || !strings.HasPrefix(got[2], "POST "+api.RunsEndPath+" ") ||
		!strings.Contains(got[1], `"items":["a"]`) || !strings.Contains(got[2], `"tool_use_id":"toolu_1"`) {
		t.Fatalf("보낸 것 %q", got)
	}
	// 영구 거절(404)은 버린다
	r.setStatus(http.StatusNotFound)
	r.hook(r.env, cardPayload(t, repo, "toolu_2", map[string]any{"prompt": "fd:b"}))
	if n := r.spooled(); n != 0 {
		t.Fatalf("영구 거절 뒤 스풀 %d(기대 0)", n)
	}
	if after := business(); !reflect.DeepEqual(after, before) {
		t.Fatalf("표시 훅이 업무 폴더를 바꿨다\n 전 %v\n 뒤 %v", before, after)
	}
}

// TestWorkerRunHookSendsNothingToUnknownServer 는 표시를 배선했다고 모르는 서버(능력 표지 캐시 없음 · 낡음 · worker_runs 없는 옛 서버)에는
// 확인용 요청까지 포함해 한 건도 보내지 않고, 보고는 스풀에 남았다가 표지가 선 뒤에야 나가는지 잰다 - 옛 서버는 없는 경로에도 업무
// 한도 · 인증을 태우므로, 모르는 서버에 보내면 표시가 업무 몫을 먹는다.
func TestWorkerRunHookSendsNothingToUnknownServer(t *testing.T) {
	r := newRunRig(t)
	r.setStatus(http.StatusOK)
	repo := fdRepo(t, true)
	steps := []struct {
		name string
		set  func()
	}{
		{"캐시 없음", func() {}},
		{"옛 서버(worker_runs 없음)", func() { r.caps(false, time.Now()) }},
		{"낡은 캐시", func() { r.caps(true, time.Now().Add(-capsTTL-time.Minute)) }},
	}
	for i, st := range steps {
		st.set()
		r.hook(r.env, cardPayload(t, repo, fmt.Sprintf("toolu_%d", i), map[string]any{"prompt": "fd:a"}))
		if got := r.sent(); len(got) != 0 {
			t.Fatalf("%s: 서버에 %d건을 보냈다 %q", st.name, len(got), got)
		}
		if n := r.spooled(); n != i+1 {
			t.Fatalf("%s: 스풀 %d(기대 %d - 보고는 남는다)", st.name, n, i+1)
		}
	}
	// 표지가 서면 남은 보고가 나간다
	r.caps(true, time.Now())
	r.hook(r.env, closePayload(t, repo, "ag1", "toolu_0", "끝"))
	if got := r.sent(); len(got) != 4 {
		t.Fatalf("표지가 선 뒤 보낸 것 %d건(기대 4) %q", len(got), got)
	}
	if n := r.spooled(); n != 0 {
		t.Fatalf("보낸 뒤 스풀 %d", n)
	}
}

// TestWorkerRunSpoolDropsOtherCredential 은 다시 로그인(토큰이 바뀜) · 다른 기기 id 로 바뀐 뒤 옛 보고를 지금 토큰으로 보내지 않고 버리는지
// 잰다 - 보고는 지은 때의 목적지 · 토큰 지문 · 기기 id 에 묶인다.
func TestWorkerRunSpoolDropsOtherCredential(t *testing.T) {
	r := newRunRig(t)
	repo := fdRepo(t, true)
	// 표지를 모르는 동안 계정 A 의 토큰으로 보고 둘을 쌓는다
	r.hook(r.env, cardPayload(t, repo, "toolu_a1", map[string]any{"prompt": "fd:a"}))
	r.hook(r.env, cardPayload(t, repo, "toolu_a2", map[string]any{"prompt": "fd:b"}))
	if n := r.spooled(); n != 2 {
		t.Fatalf("쌓인 스풀 %d(기대 2)", n)
	}
	// 같은 서버에 다른 토큰(계정 B 로 다시 로그인)
	r.caps(true, time.Now())
	r.setStatus(http.StatusOK)
	other := maps.Clone(r.env)
	other["FD_TOKEN"] = "fdd_otheraccounttoken"
	r.hook(other, `{}`) // 보고 없는 훅 - 스풀만 보낸다
	if got := r.sent(); len(got) != 0 {
		t.Fatalf("다른 토큰으로 옛 보고를 보냈다 %q", got)
	}
	if n := r.spooled(); n != 0 {
		t.Fatalf("다른 토큰의 옛 보고가 스풀에 남았다 %d", n)
	}

	// 같은 토큰이라도 기기 id 가 다른 묶음은 버린다(묶음 비교 단위 확인)
	dir := filepath.Join(r.hooks(), runDisplayDirName)
	bind := runBinding{Endpoint: "e", Device: "d1"}
	if err := runSpoolPut(dir, bind, api.RunsEndPath, runview.EndInput{ToolUse: "toolu_x"}, time.Now()); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadDir(filepath.Join(dir, "spool"))
	raw, _ := os.ReadFile(filepath.Join(dir, "spool", b[0].Name()))
	var e runSpoolEntry
	if err := json.Unmarshal(raw, &e); err != nil || e.runBinding != bind || e.runBinding == (runBinding{Endpoint: "e", Device: "d2"}) {
		t.Fatalf("스풀 묶음 %+v %v", e, err)
	}
	r.hook(r.env, `{}`)
	if got := r.sent(); len(got) != 0 || r.spooled() != 0 {
		t.Fatalf("다른 묶음의 보고 %q · 스풀 %d", got, r.spooled())
	}
}

// TestBusinessHooksDoNotReachDisplay 는 업무 훅 소스(꼬리표 · 닫기 · 다시 태우기)가 표시 기호를 부르지 않는지 잰다 - 표시는 따로 뜬
// 프로세스(`fd hook worker-run`)의 일이고, 업무 훅의 해석 · 출력 · 반환 길에 표시가 끼면 표시 실패가 업무에 닿는다.
func TestBusinessHooksDoNotReachDisplay(t *testing.T) {
	marks := []string{"hookWorkerRun", "RunDisplayReport", "runSpool", "runDisplayDir", "runSendOne", "RunsStartPath", "RunsEndPath", "runview."}
	for _, f := range []string{"hook_worker.go", "hook_worker_replay.go"} {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range marks {
			if strings.Contains(string(b), m) {
				t.Errorf("업무 훅 %s 가 표시 기호 %s 를 부른다", f, m)
			}
		}
	}
	// 짝 검사 - 표시 파일에는 그 기호가 있다(빈 탐지가 초록으로 숨지 않게)
	if b, _ := os.ReadFile("hook_worker_run.go"); !strings.Contains(string(b), "func (a *App) hookWorkerRun(") {
		t.Fatal("탐지 대상 기호가 표시 파일에 없다 - 이 시험이 낡았다")
	}
}
