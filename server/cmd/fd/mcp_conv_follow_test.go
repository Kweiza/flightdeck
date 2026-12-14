package main

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/window"
)

// MCP 가 이 창의 대화 비콘을 읽는 자리(readConvBeacon · mcpConversation)와 운영 진입점(runMCP)의 배선을 잰다. 비콘을 고치는 것은 훅뿐이고
// MCP 는 읽기만 한다 - 이 기기 · 이 창(같은 기계 · 같은 하네스 pid · 같은 시작 시각)의 것만, 꼴이 맞는 cc 만 따라간다.

// convAppOf 는 상태 · 홈을 시험 폴더로 묶은 App 이다.
func convAppOf(t *testing.T, extra map[string]string) *App {
	t.Helper()
	env := map[string]string{"FD_STATE_DIR": t.TempDir(), "HOME": t.TempDir(), "FD_PROJECT": "testproj", "FD_LOG": "error"}
	for k, v := range extra {
		env[k] = v
	}
	return newApp(envOf(env), quietLogger(), t.TempDir(), strings.NewReader(""))
}

// fakeHarness 는 훅이 비콘을 적을 창 좌표를 (pid, started) 로 바꾼다.
func fakeHarness(t *testing.T, pid int, started string) {
	t.Helper()
	prev := harnessProcOf
	harnessProcOf = func(*App) (int, string) { return pid, started }
	t.Cleanup(func() { harnessProcOf = prev })
}

func TestReadConvBeaconFollowsOnlyThisWindow(t *testing.T) {
	a := convAppOf(t, nil)
	k := window.Key{MachineID: a.machine, ClaudePID: 4242, Started: "start-1"}
	convs := filepath.Join(agentRoot(a.env, homeDir(a.env)), convsDirName)

	// 비콘 폴더가 없으면 모름이고, 읽기가 폴더를 만들지 않는다(MCP 는 쓰지 않는다).
	if cc, ok := a.readConvBeacon(k); ok || cc != "" {
		t.Fatalf("비콘이 없는데 (%q, %v)", cc, ok)
	}
	if _, err := os.Stat(convs); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("읽기가 비콘 폴더를 만들었다(또는 못 쟀다): %v", err)
	}

	// 훅이 적은 비콘(같은 좌표)은 읽는다 - 쓰는 쪽(touchConvBeacon)과 읽는 쪽의 파일 자리 · 꼴이 같아야 한다.
	fakeHarness(t, k.ClaudePID, k.Started)
	if gotK, _, _ := a.touchConvBeacon("cc-hook-1"); gotK != k {
		t.Fatalf("전제가 깨졌다 — 훅의 창 좌표 %+v, want %+v", gotK, k)
	}
	if cc, ok := a.readConvBeacon(k); !ok || cc != "cc-hook-1" {
		t.Fatalf("훅이 적은 비콘을 (%q, %v) 로 읽었다, (cc-hook-1, true) 여야 한다", cc, ok)
	}

	// 다른 창 · 다른 기계 · 다른 시작 시각(pid 재사용)의 좌표로는 못 읽는다.
	for _, other := range []window.Key{
		{MachineID: a.machine, ClaudePID: 4243, Started: "start-1"},
		{MachineID: a.machine, ClaudePID: 4242, Started: "start-2"},
		{MachineID: "other-machine", ClaudePID: 4242, Started: "start-1"},
		{MachineID: a.machine, ClaudePID: 0, Started: "start-1"},
	} {
		if cc, ok := a.readConvBeacon(other); ok {
			t.Errorf("좌표 %+v 로 이 창의 비콘(%q)을 읽었다", other, cc)
		}
	}

	d, err := a.openConvs()
	if err != nil {
		t.Fatal(err)
	}
	defer d.close()
	put := func(b window.ConvBeacon) {
		t.Helper()
		buf, _ := json.Marshal(b)
		if err := d.writeAtomic(k.FileName(), buf); err != nil {
			t.Fatal(err)
		}
	}
	// 꼴이 틀린 cc 는 따라가지 않는다(카드 3중키 · 경로에 실을 값이다).
	for _, bad := range []string{"cc with space", "../cc", "", strings.Repeat("c", 81)} {
		put(window.ConvBeaconOf(k, bad))
		if cc, ok := a.readConvBeacon(k); ok {
			t.Errorf("꼴이 틀린 cc %q 를 (%q) 로 따라갔다", bad, cc)
		}
	}
	// 파일 이름은 이 창인데 내용이 다른 창을 주장하면 모름이다.
	put(window.ConvBeaconOf(window.Key{MachineID: a.machine, ClaudePID: 9, Started: "start-1"}, "cc-other"))
	if cc, ok := a.readConvBeacon(k); ok {
		t.Errorf("내용의 좌표가 다른 비콘을 (%q) 로 따라갔다", cc)
	}
	// 깨진 파일도 모름이다.
	if err := d.writeAtomic(k.FileName(), []byte("{")); err != nil {
		t.Fatal(err)
	}
	if _, ok := a.readConvBeacon(k); ok {
		t.Error("깨진 비콘을 따라갔다")
	}
}

func TestMCPConversationNeedsAWindow(t *testing.T) {
	if f := convAppOf(t, nil).mcpConversation(1); f != nil {
		t.Error("부모가 init(1)인데 대화를 따라간다")
	}
	if f := convAppOf(t, nil).mcpConversation(0); f != nil {
		t.Error("부모 pid 가 없는데 대화를 따라간다")
	}
	if _, err := window.LaunchedOf(os.Getpid()); err != nil {
		t.Skipf("이 플랫폼은 프로세스 시작 시각을 못 읽는다: %v", err)
	}
	if f := convAppOf(t, map[string]string{EnvHumanDriven: "legacy"}).mcpConversation(os.Getpid()); f != nil {
		t.Error("끄는 손잡이(legacy)인데 대화를 따라간다 - 그때 훅은 비콘을 안 쓴다")
	}
	if f := convAppOf(t, nil).mcpConversation(os.Getpid()); f == nil {
		t.Error("창 좌표를 지을 수 있는데 대화를 안 따라간다")
	}
}

// ★ 운영 진입점(runMCP)을 그대로 태운다: 하네스(이 시험 프로세스의 부모)의 대화 비콘이 /clear 로 바뀌면 같은 MCP 프로세스의 다음 호출이
// 새 대화의 카드로 선점하고, 옛 대화의 신호 시각은 그 뒤 오르지 않는다. mcp.go 에서 WithConversation 을 빼면 이 시험이 빨개진다.
func TestRunMCPFollowsTheConversationBeacon(t *testing.T) {
	ppid := os.Getppid()
	started, err := window.LaunchedOf(ppid)
	if err != nil || ppid <= 1 {
		t.Skipf("이 플랫폼 · 실행에서는 부모 프로세스의 시작 시각을 못 읽는다: %v", err)
	}
	h := newHarness(t)
	if code, out := h.run("", "add", "--id", "follow-1", "--title", "따라가기", "--body", "본문"); code != 0 {
		t.Fatalf("등록(%d):\n%s", code, out)
	}
	dir := t.TempDir()
	t.Setenv("CLAUDE_CODE_SESSION_ID", "cc-mcp-old")
	t.Setenv("CLAUDE_PROJECT_DIR", dir)
	t.Chdir(dir)
	env := map[string]string{}
	for k, v := range h.env {
		env[k] = v
	}
	env["CLAUDE_CODE_SESSION_ID"] = "cc-mcp-old"
	app := newApp(envOf(env), quietLogger(), dir, strings.NewReader(""))
	fakeHarness(t, ppid, started)
	app.touchConvBeacon("cc-mcp-old")

	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	done := make(chan int, 1)
	go func() {
		done <- runMCP(ctx, app, quietLogger(), inR, outW)
		_ = outW.Close()
	}()
	lines := bufio.NewReader(outR)
	ask := func(name string, args map[string]any) string {
		t.Helper()
		if _, err := io.WriteString(inW, mcpCall(name, args)+"\n"); err != nil {
			t.Fatalf("%s 요청을 못 보냈다: %v", name, err)
		}
		line, err := lines.ReadString('\n')
		if err != nil {
			t.Fatalf("%s 응답을 못 읽었다: %v", name, err)
		}
		var f mcpFrame
		if err := json.Unmarshal([]byte(line), &f); err != nil {
			t.Fatalf("%s 응답 프레임: %v\n%s", name, err, line)
		}
		body, isErr := mcpText(t, f)
		if isErr {
			t.Fatalf("%s 실패:\n%s", name, body)
		}
		return body
	}
	db := h.st.DB()
	signalAt := func(cc string) string {
		t.Helper()
		var at sql.NullString
		err := db.QueryRow(`SELECT signal_at FROM conversation_seen WHERE cc_session_id = $1`, cc).Scan(&at)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			t.Fatal(err)
		}
		return at.String
	}
	cardOf := func(cc string) string {
		t.Helper()
		var id string
		if err := db.QueryRow(`SELECT id FROM session WHERE cc_session_id = $1`, cc).Scan(&id); err != nil {
			t.Fatalf("cc %s 의 카드: %v", cc, err)
		}
		return id
	}

	ask("board", map[string]any{})
	oldCard, oldSeen := cardOf("cc-mcp-old"), signalAt("cc-mcp-old")
	if oldSeen == "" {
		t.Fatal("전제가 깨졌다 — 옛 대화의 MCP 신호가 안 남았다")
	}

	// /clear 흉내: 훅(SessionStart)이 이 창의 대화 비콘을 새 대화로 고쳤다. MCP 프로세스는 그대로다.
	app.touchConvBeacon("cc-mcp-new")
	time.Sleep(5 * time.Millisecond) // 신호 시각이 같은 순간에 겹치지 않게
	body := ask("pick", map[string]any{"item_id": "follow-1"})
	newCard := cardOf("cc-mcp-new")
	if newCard == oldCard {
		t.Fatalf("새 대화가 옛 카드 %s 를 쓴다", oldCard)
	}
	if !strings.Contains(body, newCard) || !strings.Contains(body, "MCP 도 새 대화의 카드") {
		t.Errorf("카드를 옮긴 사실을 응답이 말하지 않는다:\n%s", body)
	}
	var claimSession string
	if err := db.QueryRow(`SELECT session_id FROM event WHERE kind = 'item.claim' ORDER BY id DESC LIMIT 1`).Scan(&claimSession); err != nil {
		t.Fatal(err)
	}
	if claimSession != newCard {
		t.Errorf("선점 사건의 세션이 %s 다, 새 대화의 카드 %s 여야 한다(옛 카드 %s)", claimSession, newCard, oldCard)
	}
	if got := signalAt("cc-mcp-old"); got != oldSeen {
		t.Errorf("/clear 뒤 MCP 호출이 옛 대화의 신호 시각을 %s → %s 로 올렸다", oldSeen, got)
	}
	if signalAt("cc-mcp-new") == "" {
		t.Error("새 대화의 MCP 신호가 안 남았다")
	}

	_ = inW.Close()
	if code := <-done; code != 0 {
		t.Fatalf("runMCP 종료 코드 %d", code)
	}
}
