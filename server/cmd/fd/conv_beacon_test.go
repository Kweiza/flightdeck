package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/lang"
	"github.com/kweiza/flightdeck/internal/window"
)

// 대화 비콘(conv_beacon.go)과 SessionStart(clear) 배너를 가짜 서버로 잰다. 창은 이 시험 프로세스 자신이다(harnessProcOf 를 이 pid 와 그 실제
// 시작 시각으로 바꾼다 - 가지치기가 살아 있는 창으로 본다).

type pastRig struct {
	t     *testing.T
	srv   *httptest.Server
	mu    sync.Mutex
	asks  []string // 받은 역조회의 for_cc(받은 순서)
	body  string   // 역조회 응답 본문(비면 404 no_route - 옛 서버)
	state string
	home  string
	cwd   string
	token string
}

func newPastRig(t *testing.T) *pastRig {
	t.Helper()
	pid := os.Getpid()
	started, err := window.LaunchedOf(pid)
	if err != nil {
		t.Skipf("이 플랫폼은 프로세스 시작 시각을 못 읽는다: %v", err)
	}
	prev := harnessProcOf
	harnessProcOf = func(*App) (int, string) { return pid, started }
	t.Cleanup(func() { harnessProcOf = prev })
	r := &pastRig{t: t, state: t.TempDir(), home: t.TempDir(), cwd: t.TempDir(), token: pastTestToken}
	r.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case q.URL.Path == "/healthz":
			_, _ = w.Write([]byte(`{"ok":true,"db_ok":true,"api_version":"` + clientAPIVersion + `"}`))
		case q.URL.Path == "/api/v1/asks":
			r.mu.Lock()
			r.asks = append(r.asks, q.URL.Query().Get("for_cc"))
			body := r.body
			r.mu.Unlock()
			if body == "" {
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"error":{"code":"no_route","message":"없는 경로"}}`))
				return
			}
			_, _ = w.Write([]byte(body))
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":{"code":"no_route","message":"없는 경로"}}`))
		}
	}))
	t.Cleanup(r.srv.Close)
	return r
}

func (r *pastRig) env(cc string) map[string]string {
	return map[string]string{"FD_STATE_DIR": r.state, "HOME": r.home, "FD_PROJECT": "testproj", "FD_LOG": "error", "FD_URL": r.srv.URL,
		"FD_TOKEN": r.token, "CLAUDE_CODE_SESSION_ID": cc}
}

// hook 은 훅 하나를 이 시험 프로세스 안에서 돌린다(출력 본문).
func (r *pastRig) hook(event, hookName, cc, source string) string {
	r.t.Helper()
	payload, _ := json.Marshal(map[string]string{"session_id": cc, "cwd": r.cwd, "hook_event_name": hookName, "source": source, "prompt": "x"})
	var out, errb bytes.Buffer
	run([]string{"hook", event, "--harness", "claude"}, envOf(r.env(cc)), bytes.NewReader(payload), &out, &errb)
	return out.String()
}

func (r *pastRig) asked() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.asks...)
}

// beacons 는 대화 비콘 폴더의 비콘 전부다(이름 → 내용).
func (r *pastRig) beacons() map[string]window.ConvBeacon {
	r.t.Helper()
	out := map[string]window.ConvBeacon{}
	ents, err := os.ReadDir(filepath.Join(r.state, convsDirName))
	if err != nil {
		return out
	}
	for _, e := range ents {
		raw, err := os.ReadFile(filepath.Join(r.state, convsDirName, e.Name()))
		if err != nil {
			r.t.Fatal(err)
		}
		var b window.ConvBeacon
		if err := json.Unmarshal(raw, &b); err != nil {
			r.t.Fatalf("%s: %v", e.Name(), err)
		}
		out[e.Name()] = b
	}
	return out
}

// onlyBeacon 은 비콘 하나의 cc 와 수정 시각이다(하나가 아니면 실패).
func (r *pastRig) onlyBeacon() (string, time.Time) {
	r.t.Helper()
	bs := r.beacons()
	if len(bs) != 1 {
		r.t.Fatalf("비콘 %d개, want 1: %v", len(bs), bs)
	}
	for name, b := range bs {
		fi, err := os.Stat(filepath.Join(r.state, convsDirName, name))
		if err != nil {
			r.t.Fatal(err)
		}
		return b.CC, fi.ModTime()
	}
	return "", time.Time{}
}

const pastAsksTwo = `{"for_cc":"ok","projects":[{"project":"p","cards":1},{"project":"q","cards":1}],"truncated":false}`

// 동기 훅(user-prompt · stop)이 비콘을 고치고 값이 같으면 안 쓴다. 비동기 훅(post-tool · pre-compact · session-end)은 안 쓴다.
func TestConvBeaconFollowsOnlySyncHooks(t *testing.T) {
	r := newPastRig(t)
	r.hook("user-prompt", "UserPromptSubmit", "cc-old", "")
	if cc, _ := r.onlyBeacon(); cc != "cc-old" {
		t.Fatalf("user-prompt 뒤 비콘 %q, want cc-old", cc)
	}
	// 수정 시각을 옛날로 돌려 두고 같은 값의 stop 뒤에도 그대로인지 본다(다시 쓰면 지금 시각이 된다)
	old := time.Now().Add(-time.Hour).Truncate(time.Second)
	for name := range r.beacons() {
		if err := os.Chtimes(filepath.Join(r.state, convsDirName, name), old, old); err != nil {
			t.Fatal(err)
		}
	}
	r.hook("stop", "Stop", "cc-old", "")
	if cc2, mt := r.onlyBeacon(); cc2 != "cc-old" || !mt.Equal(old) {
		t.Errorf("같은 값의 stop 이 비콘을 다시 썼다(%q · 수정 시각 %v, want %v)", cc2, mt, old)
	}
	for _, ev := range [][2]string{{"post-tool", "PostToolUse"}, {"pre-compact", "PreCompact"}, {"session-end", "SessionEnd"}} {
		r.hook(ev[0], ev[1], "cc-late", "")
		if cc, _ := r.onlyBeacon(); cc != "cc-old" {
			t.Errorf("비동기 훅 %s 가 비콘을 %q 로 바꿨다", ev[0], cc)
		}
	}
	r.hook("stop", "Stop", "cc-next", "")
	if cc, _ := r.onlyBeacon(); cc != "cc-next" {
		t.Errorf("다른 cc 의 stop 뒤 비콘 %q, want cc-next", cc)
	}
}

// SessionStart(clear) 에서만, 같은 창의 비콘이 다른 cc 를 가리킬 때만 옛 cc 로 역조회해 한 줄을 낸다. 배너는 시간을 약속하지 않는다.
func TestSessionStartClearBannerFromTheBeacon(t *testing.T) {
	r := newPastRig(t)
	r.body = pastAsksTwo
	r.hook("user-prompt", "UserPromptSubmit", "cc-old", "")
	out := r.hook("session-start", "SessionStart", "cc-new", "clear")
	if got := r.asked(); len(got) != 1 || got[0] != "cc-old" {
		t.Fatalf("역조회 %v, want [cc-old]", got)
	}
	line := pastAsksBanner(2, false)
	if !strings.Contains(out, line) {
		t.Fatalf("배너에 옛 대화 줄이 없다(want %q):\n%s", line, out)
	}
	if regexp.MustCompile(`[0-9]+ ?(분|시간|초)|minute|hour`).MatchString(line) {
		t.Errorf("배너가 시간을 약속한다: %q", line)
	}
	if cc, _ := r.onlyBeacon(); cc != "cc-new" {
		t.Errorf("SessionStart 뒤 비콘 %q, want cc-new", cc)
	}

	// 같은 창에서 다시 clear 하되 앞 대화(cc-new)가 물은 것이 없으면 0줄
	r.body = `{"for_cc":"ok","projects":[],"truncated":false}`
	if out := r.hook("session-start", "SessionStart", "cc-third", "clear"); strings.Contains(out, "옛 대화") {
		t.Errorf("물은 것이 없는데 배너가 났다:\n%s", out)
	}
	if got := r.asked(); len(got) != 2 || got[1] != "cc-new" {
		t.Errorf("둘째 역조회 %v, want [.. cc-new]", got)
	}
}

func TestSessionStartBannerZeroLinesOutsideAKnownClear(t *testing.T) {
	for _, tc := range []struct {
		name   string
		source string
		prime  bool   // 앞 대화의 user-prompt 로 비콘을 심는가
		body   string // 역조회 응답(비면 옛 서버 404)
		token  string
		ask    bool // 역조회를 부르는가
	}{
		{"startup", "startup", true, pastAsksTwo, pastTestToken, false},
		{"resume", "resume", true, pastAsksTwo, pastTestToken, false},
		{"compact", "compact", true, pastAsksTwo, pastTestToken, false},
		{"fork", "fork", true, pastAsksTwo, pastTestToken, false},
		{"비콘 없음", "clear", false, pastAsksTwo, pastTestToken, false},
		{"기기 토큰 아님", "clear", true, pastAsksTwo, "plain-shared-token", false},
		{"옛 서버(404 no_route)", "clear", true, "", pastTestToken, true},
		{"거절(다른 기계)", "clear", true, `{"for_cc":"refused","refused":"unproven","projects":[]}`, pastTestToken, true},
		{"목록 없는 꼴", "clear", true, `{"for_cc":"ok"}`, pastTestToken, true},
		{"옛 꼴(카드 목록)", "clear", true, `{"for_cc":"ok","open":[{"project":"p","item":"a"}],"deliveries":[]}`, pastTestToken, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newPastRig(t)
			r.body, r.token = tc.body, tc.token
			if tc.prime {
				r.hook("user-prompt", "UserPromptSubmit", "cc-old", "")
			}
			out := r.hook("session-start", "SessionStart", "cc-new", tc.source)
			if strings.Contains(out, "옛 대화") {
				t.Errorf("배너가 났다:\n%s", out)
			}
			if got := r.asked(); (len(got) > 0) != tc.ask {
				t.Errorf("역조회 %v, want 부름 %v", got, tc.ask)
			}
			if cc, _ := r.onlyBeacon(); cc != "cc-new" {
				t.Errorf("비콘 %q, want cc-new(출처와 무관하게 새 대화를 적는다)", cc)
			}
		})
	}
}

func TestParsePastAsks(t *testing.T) {
	for _, tc := range []struct {
		name string
		raw  string
		n    int
		more bool
		ok   bool
	}{
		{"프로젝트 수의 합", pastAsksTwo, 2, false, true},
		{"잘림", `{"for_cc":"ok","projects":[{"project":"p","cards":3}],"truncated":true}`, 3, true, true},
		{"빈 목록", `{"for_cc":"ok","projects":[]}`, 0, false, true},
		{"거절", `{"for_cc":"refused","projects":[]}`, 0, false, false},
		{"목록 없음", `{"for_cc":"ok"}`, 0, false, false},
		{"빈 프로젝트", `{"for_cc":"ok","projects":[{"cards":1}]}`, 0, false, false},
		{"음수", `{"for_cc":"ok","projects":[{"project":"p","cards":-1}]}`, 0, false, false},
		{"JSON 아님", `<html>`, 0, false, false},
	} {
		n, more, ok := parsePastAsks([]byte(tc.raw))
		if n != tc.n || more != tc.more || ok != tc.ok {
			t.Errorf("%s: (%d, %v, %v), want (%d, %v, %v)", tc.name, n, more, ok, tc.n, tc.more, tc.ok)
		}
	}
	if pastAsksBanner(0, false) != "" {
		t.Error("0장 · 잘림 없음인데 배너가 났다")
	}
	// 잘림은 확인한 수와 조회 한계를 나눠 말한다 - 「넘게」로 옛 대화 몫을 부풀리지 않고, 확인한 카드가 0장이어도 사라지지 않는다.
	for n, want := range map[int]string{8: "확인된 8장 · 일부 미조회", 0: "확인된 0장 · 일부 미조회"} {
		if b := pastAsksBanner(n, true); !strings.Contains(b, want) || strings.Contains(b, "넘게") {
			t.Errorf("잘린 배너(%d장) %q, want 「%s」", n, b, want)
		}
	}
}

// 가지치기는 이 기계의 끝난 지 오래된 창(그 pid 의 시작 시각이 다름 · convRetireAge 넘음)만 걷고, 갓 끝난 창(그 끝 보고와 지우기는 fd agent
// 몫) · 산 창 · 남의 기계 · 못 읽는 파일은 둔다.
func TestPruneConvBeaconsKeepsLiveAndForeign(t *testing.T) {
	r := newPastRig(t)
	r.hook("user-prompt", "UserPromptSubmit", "cc-live", "")
	live := r.beacons()
	dir := filepath.Join(r.state, convsDirName)
	plant := func(b window.ConvBeacon) string {
		raw, _ := json.Marshal(b)
		name := b.Key().FileName()
		if err := os.WriteFile(filepath.Join(dir, name), raw, 0o600); err != nil {
			t.Fatal(err)
		}
		return name
	}
	var machine string
	for _, b := range live {
		machine = b.MachineID
	}
	dead := plant(window.ConvBeaconOf(window.Key{MachineID: machine, ClaudePID: os.Getpid(), Started: "1.000001"}, window.Host{}, "cc-dead"))
	young := plant(window.ConvBeaconOf(window.Key{MachineID: machine, ClaudePID: os.Getpid(), Started: "1.000002"}, window.Host{}, "cc-young"))
	foreign := plant(window.ConvBeaconOf(window.Key{MachineID: "other-machine", ClaudePID: os.Getpid(), Started: "1.000001"}, window.Host{}, "cc-far"))
	if err := os.WriteFile(filepath.Join(dir, "junk.json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	ageFile(t, filepath.Join(dir, dead), convRetireAge+time.Hour)
	ageFile(t, filepath.Join(dir, young), convRetireAge-time.Hour)
	ageFile(t, filepath.Join(dir, foreign), convRetireAge+time.Hour)
	r.hook("session-start", "SessionStart", "cc-live", "resume")
	got := r.beacons2(t)
	if got[dead] {
		t.Errorf("끝난 지 오래된 창 비콘 %s 가 남았다", dead)
	}
	if !got[young] {
		t.Errorf("갓 끝난 창 비콘 %s 를 지웠다(fd agent 의 끝 보고 재료)", young)
	}
	for name := range live {
		if !got[name] {
			t.Errorf("산 창 비콘 %s 를 지웠다", name)
		}
	}
	if !got[foreign] || !got["junk.json"] {
		t.Errorf("남의 기계 · 못 읽는 파일을 지웠다: %v", got)
	}
}

// ageFile 은 path 의 수정 시각을 age 전으로 돌린다.
func ageFile(t *testing.T, path string, age time.Duration) {
	t.Helper()
	at := time.Now().Add(-age)
	if err := os.Chtimes(path, at, at); err != nil {
		t.Fatal(err)
	}
}

// beacons2 는 비콘 폴더의 파일 이름 집합이다(못 읽는 파일 포함).
func (r *pastRig) beacons2(t *testing.T) map[string]bool {
	ents, err := os.ReadDir(filepath.Join(r.state, convsDirName))
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]bool{}
	for _, e := range ents {
		out[e.Name()] = true
	}
	return out
}

// 옛 대화 줄은 FD_LANG=en 에서 한글 0자다(두 꼴 다).
func TestPastAsksBannerHasEnglish(t *testing.T) {
	for _, b := range []string{pastAsksBanner(2, false), pastAsksBanner(8, true), pastAsksBanner(0, true)} {
		if got := lang.English.Text(b); lang.HasHangul(got) {
			t.Errorf("번역이 덮지 못했다: %q → %q", b, got)
		}
	}
}

// pastTestToken 은 기기 토큰 꼴의 시험 값이다.
var pastTestToken = "fdd_" + strings.Repeat("P", 43)

// 역조회 기한은 1.5초와 훅의 남은 몫(SessionStart 기한 - 끝 몫 - 지난 시간) 가운데 짧은 것이다. 남은 몫이 없으면 부르지 않는다.
func TestPastAsksBudgetFollowsTheHookDeadline(t *testing.T) {
	for _, tc := range []struct {
		elapsed, want time.Duration
	}{
		{0, pastAsksBudget},
		{sessionStartHookTimeout - sessionStartTail - 200*time.Millisecond, 200 * time.Millisecond},
		{sessionStartHookTimeout - sessionStartTail, 0},
		{sessionStartHookTimeout, 0},
	} {
		if got := pastAsksBudgetAt(tc.elapsed); got != tc.want {
			t.Errorf("pastAsksBudgetAt(%v) = %v, want %v", tc.elapsed, got, tc.want)
		}
	}
}

// 기한 상수는 hooks.json 의 SessionStart 훅 기한과 같다.
func TestSessionStartHookTimeoutMatchesHooksJSON(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join(pluginRoot(t), "hooks", "hooks.json"))
	if err != nil {
		t.Fatal(err)
	}
	var hf hooksFile
	if err := json.Unmarshal(raw, &hf); err != nil {
		t.Fatal(err)
	}
	groups := hf.Hooks["SessionStart"]
	if len(groups) != 1 || len(groups[0].Hooks) != 1 || time.Duration(groups[0].Hooks[0].Timeout)*time.Second != sessionStartHookTimeout {
		t.Fatalf("SessionStart 훅 기한이 %v 와 다르다: %+v", sessionStartHookTimeout, groups)
	}
}

// 페이로드를 못 읽은 훅은 환경 변수의 cc 로 비콘을 고치지 않는다(하네스 환경은 /clear 를 넘어 옛 cc 로 남는다).
func TestConvBeaconIgnoresTheEnvironmentCC(t *testing.T) {
	r := newPastRig(t)
	r.hook("user-prompt", "UserPromptSubmit", "cc-new", "")
	for _, ev := range [][2]string{{"user-prompt", "UserPromptSubmit"}, {"stop", "Stop"}} {
		var out, errb bytes.Buffer
		run([]string{"hook", ev[0], "--harness", "claude"}, envOf(r.env("cc-env-old")), strings.NewReader("{깨진"), &out, &errb)
		if cc, _ := r.onlyBeacon(); cc != "cc-new" {
			t.Errorf("%s: 페이로드 없는 훅이 비콘을 환경의 %q 로 고쳤다", ev[0], cc)
		}
	}
}

// SessionStart 는 첫 네트워크 전에 비콘을 고친다 - 서버가 멈춰 훅 기한에 잘려도 다음 /clear 의 재료가 남는다.
func TestSessionStartTouchesTheBeaconBeforeTheNetwork(t *testing.T) {
	r := newPastRig(t)
	r.hook("user-prompt", "UserPromptSubmit", "cc-old", "")
	hit, release := make(chan struct{}, 1), make(chan struct{})
	gated := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		select {
		case hit <- struct{}{}:
		default:
		}
		<-release
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer gated.Close()
	r.srv.Close()
	r.srv = gated
	done := make(chan struct{})
	go func() {
		defer close(done)
		r.hook("session-start", "SessionStart", "cc-new", "clear")
	}()
	select {
	case <-hit:
	case <-done:
		t.Fatal("SessionStart 가 네트워크 없이 끝났다 - 시험 전제")
	}
	cc, _ := r.onlyBeacon()
	close(release)
	<-done
	if cc != "cc-new" {
		t.Fatalf("첫 네트워크 때 비콘이 %q 다(want cc-new) - 네트워크 뒤에 고친다", cc)
	}
}

// 사람 손 판정을 끈 손잡이(FD_HUMAN_DRIVEN=legacy)면 옛 동작이다 - 비콘을 안 쓰고 /clear 배너도 없다.
func TestConvBeaconOffUnderTheLegacyHumanSwitch(t *testing.T) {
	r := newPastRig(t)
	r.body = pastAsksTwo
	legacy := func(event, hookName, cc, source string) string {
		env := r.env(cc)
		env["FD_HUMAN_DRIVEN"] = "legacy"
		payload, _ := json.Marshal(map[string]string{"session_id": cc, "cwd": r.cwd, "hook_event_name": hookName, "source": source, "prompt": "x"})
		var out, errb bytes.Buffer
		run([]string{"hook", event, "--harness", "claude"}, envOf(env), bytes.NewReader(payload), &out, &errb)
		return out.String()
	}
	legacy("user-prompt", "UserPromptSubmit", "cc-old", "")
	out := legacy("session-start", "SessionStart", "cc-new", "clear")
	if bs := r.beacons(); len(bs) != 0 {
		t.Errorf("끄는 손잡이에서 비콘을 썼다: %v", bs)
	}
	if strings.Contains(out, "옛 대화") || len(r.asked()) != 0 {
		t.Errorf("끄는 손잡이에서 배너 · 역조회가 났다(%v):\n%s", r.asked(), out)
	}
}

// 가지치기 상한은 이 기계의 오래된 창 파일만 센다(남의 기계 파일 · 갓 끝난 창이 이름 순 앞자리에서 상한을 채워 뒤의 오래된 끝난 창을 못
// 걷는 일이 없다). 시작 시각을 잠깐 못 읽은 산 창은 두고, 못 읽었고 프로세스가 없는 창은 걷는다.
func TestPruneConvBeaconsCapCountsOnlyThisMachine(t *testing.T) {
	r := newPastRig(t)
	r.hook("user-prompt", "UserPromptSubmit", "cc-live", "")
	var machine, live string
	for name, b := range r.beacons() {
		machine, live = b.MachineID, name
	}
	dir := filepath.Join(r.state, convsDirName)
	plant := func(b window.ConvBeacon) string {
		raw, _ := json.Marshal(b)
		name := b.Key().FileName()
		if err := os.WriteFile(filepath.Join(dir, name), raw, 0o600); err != nil {
			t.Fatal(err)
		}
		return name
	}
	if machine == "0" {
		t.Skip("이 기계 id 가 남의 기계 시험 값과 같다")
	}
	for i := range convPruneMax + 10 { // 이름 순으로 이 기계 비콘보다 앞서는 남의 기계 파일(「0-」 머리 - 「-」는 이스케이프 안 하는 가름이라 가장 앞)
		ageFile(t, filepath.Join(dir, plant(window.ConvBeaconOf(window.Key{MachineID: "0", ClaudePID: i + 2, Started: "1.000001"}, window.Host{}, "cc-far"))),
			convRetireAge+time.Hour)
	}
	for i := range convPruneMax + 10 { // 이름 순으로 이 기계의 다른 창 모두보다 앞서는 갓 끝난 창(pid 1 - 「1-」는 어느 pid 보다 앞)
		plant(window.ConvBeaconOf(window.Key{MachineID: machine, ClaudePID: 1, Started: fmt.Sprintf("0.%06d", i+1)}, window.Host{}, "cc-young"))
	}
	dead := plant(window.ConvBeaconOf(window.Key{MachineID: machine, ClaudePID: os.Getpid(), Started: "1.000001"}, window.Host{}, "cc-dead"))
	gone := plant(window.ConvBeaconOf(window.Key{MachineID: machine, ClaudePID: 1 << 30, Started: "1.000001"}, window.Host{}, "cc-gone"))
	ageFile(t, filepath.Join(dir, dead), convRetireAge+time.Hour)
	ageFile(t, filepath.Join(dir, gone), convRetireAge+time.Hour)
	prev := convLaunchedOf
	convLaunchedOf = func(pid int) (string, error) {
		if pid == os.Getpid() || pid == 1<<30 {
			return "", errors.New("잠깐 못 읽음")
		}
		return prev(pid)
	}
	defer func() { convLaunchedOf = prev }()
	r.hook("session-start", "SessionStart", "cc-live", "resume")
	got := r.beacons2(t)
	if got[gone] {
		t.Errorf("못 읽었고 프로세스가 없는 창 비콘 %s 가 남았다", gone)
	}
	if !got[live] || !got[dead] {
		t.Errorf("시작 시각을 잠깐 못 읽은 산 창 비콘을 지웠다: live=%v dead=%v", got[live], got[dead])
	}
	convLaunchedOf = prev
	r.hook("session-start", "SessionStart", "cc-live", "resume")
	if got := r.beacons2(t); got[dead] || !got[live] {
		t.Errorf("시작 시각이 다른 창 비콘 %s 를 남의 기계 파일 뒤에서 못 걷었다(live=%v)", dead, got[live])
	}
}
