package main

import (
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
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

func TestWorkerRunHookTouchesOnlyItsFolder(t *testing.T) {
	h := newHarness(t)
	repo := fdRepo(t, true)
	var mu sync.Mutex
	status := http.StatusServiceUnavailable
	var got []string
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		defer mu.Unlock()
		got = append(got, r.Method+" "+r.URL.Path+" "+string(b))
		w.WriteHeader(status)
	}))
	defer fake.Close()
	env := maps.Clone(h.env)
	env["FD_URL"], env["FD_TOKEN"] = fake.URL, "fdd_displaytesttoken"

	// 업무 폴더에 낡은 파일을 둔다 - 업무 청소 기한(10분 · 14일 · 30일)을 넘긴 것들이라 업무 훅이라면 지울 것들이다
	hooks := filepath.Join(h.home, ".claude", "hooks")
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
	spool := filepath.Join(hooks, runDisplayDirName, "spool")
	spooled := func() int { n, _ := os.ReadDir(spool); return len(n) }

	payload := cardPayload(t, repo, "toolu_1", map[string]any{"prompt": "일 fd:a", "prompt_id": 5})
	// 서버가 일시 거절(503)이면 보고는 남는다
	if code, out := h.runEnv(env, payload, "hook", "worker-run"); code != 0 || out != "" {
		t.Fatalf("표시 훅이 말했다(%d): %q", code, out)
	}
	if n := spooled(); n != 1 {
		t.Fatalf("일시 거절 뒤 스풀 %d(기대 1)", n)
	}
	// 다음 훅(끝)이 앞 보고부터 보낸다 - 성공이면 둘 다 지운다
	mu.Lock()
	status = http.StatusOK
	mu.Unlock()
	h.runEnv(env, closePayload(t, repo, "ag1", "toolu_1", "끝"), "hook", "worker-run")
	if n := spooled(); n != 0 {
		t.Fatalf("성공 뒤 스풀 %d(기대 0)", n)
	}
	mu.Lock()
	if len(got) != 3 || !strings.HasPrefix(got[1], "POST "+api.RunsStartPath+" ") || !strings.HasPrefix(got[2], "POST "+api.RunsEndPath+" ") ||
		!strings.Contains(got[1], `"items":["a"]`) || !strings.Contains(got[2], `"tool_use_id":"toolu_1"`) {
		t.Fatalf("보낸 것 %q", got)
	}
	// 영구 거절(옛 서버의 404)은 버린다
	status = http.StatusNotFound
	mu.Unlock()
	h.runEnv(env, cardPayload(t, repo, "toolu_2", map[string]any{"prompt": "fd:b"}), "hook", "worker-run")
	if n := spooled(); n != 0 {
		t.Fatalf("영구 거절 뒤 스풀 %d(기대 0)", n)
	}
	if after := business(); !reflect.DeepEqual(after, before) {
		t.Fatalf("표시 훅이 업무 폴더를 바꿨다\n 전 %v\n 뒤 %v", before, after)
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
