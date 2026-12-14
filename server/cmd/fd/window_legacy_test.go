//go:build unix

package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/window"
)

// 판 경계: 배포 때 열려 있던 창은 훅이 옛 판(넷째 조각 없는 이름 · pid 표 없는 창 식별)으로 돌고 Bash 의 fd 는 새 판이다. 읽기만 하는 증명
// (넘겨받기 · 일반 선점의 표시용 증명)은 이 창 이름의 파일이 없으면 옛 이름 파일을 옛 식별로 싣는다. 쓰는 쪽은 물러서지 않는다.

// oldHookLaunch 는 옛 판 훅의 SessionStart 한 번이다: 옛 좌표(pid 표 없음)의 창 식별 · 증표로 세션을 열고, 옛 판이 적던 그대로(판별자 칸
// 없음) 옛 이름의 증표 파일을 적는다.
func oldHookLaunch(t *testing.T, h *harness, env map[string]string, old window.Key, cc string) {
	t.Helper()
	cwd, _ := os.Getwd()
	app := newApp(envOf(as(env, cc, "")), quietLogger(), cwd, nil)
	prev, _, ok := readWcredIn(h.state, old)
	req := app.sessionReq(cc, "")
	req.Launched, req.Window = true, windowIDOf(old)
	if ok {
		req.WindowCred = prev.Cred
	}
	res, stale, err := app.openSession(context.Background(), req, nil)
	if err != nil || stale || (res.WindowCred == "" && !ok) || res.Visit == 0 {
		t.Fatalf("옛 판 훅의 세션 열기 = %+v %v %v", res, stale, err)
	}
	next, write := nextWcred(prev, ok, old, window.Host{}, app.credScope(), res.WindowCred, cc, res.Visit)
	if !ok { // 옛 판은 판별자 없이 지었다(nextWcred 는 pid 표 없는 좌표를 새로 짓지 않는다)
		next = wcredFile{V: wcredV, MachineID: old.MachineID, ClaudePID: old.ClaudePID, ClaudeStarted: old.Started, Window: windowIDOf(old),
			Scope: app.credScope(), Cred: res.WindowCred, Visits: []wcredVisit{{CC: cc, Visit: res.Visit}}}
		write = true
	}
	if !write {
		return
	}
	raw, _ := json.Marshal(next)
	if strings.Contains(string(raw), `"host"`) {
		t.Fatalf("옛 판 파일에 판별자 칸: %s", raw)
	}
	dir := filepath.Join(h.state, wcredDirName)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, old.FileName()), raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

// ★ 실서버: 옛 판 훅이 연 창에서 새 판 CLI 의 `fd pick <id> --take` 가 옛 이름 파일 · 옛 식별로 서버 증명까지 가서 넘겨받는다. 새 판 CLI 는
// 옛 이름 파일을 고치지도 지우지도 않고 새 이름 파일을 만들지도 않는다.
func TestNewCLITakesInAWindowAnOldHookOpened(t *testing.T) {
	onHost(t, hostA, nil)
	h, env, k := newTakeRig(t)
	old := k
	old.Space = ""
	oldHookLaunch(t, h, env, old, "cc-first")
	if code, out := h.runEnv(as(env, "cc-first", ""), "", "add", "--id", "tk-1", "--title", "넘길 일", "--body", "본문"); code != 0 {
		t.Fatalf("add: %s", out)
	}
	if code, out := h.runEnv(as(env, "cc-first", ""), "", "pick", "tk-1"); code != 0 {
		t.Fatalf("첫 대화의 pick: %s", out)
	}
	oldHookLaunch(t, h, env, old, "cc-after-clear")
	oldPath := filepath.Join(h.state, wcredDirName, old.FileName())
	before := readFileOrNil(t, oldPath)
	code, out := h.runEnv(as(env, "cc-after-clear", ""), "", "pick", "tk-1", "--take")
	if code != 0 || !strings.Contains(out, "넘겨받음: 이 창의 앞 대화가 쥔 선점을 넘겨받았다") {
		t.Fatalf("옛 판 창의 넘겨받기 rc %d:\n%s", code, out)
	}
	var holder string
	if err := h.st.DB().QueryRow(`SELECT s.cc_session_id FROM claim c JOIN session s ON s.id = c.session_id
		WHERE c.item_id = 'tk-1' AND c.released_at IS NULL`).Scan(&holder); err != nil || holder != "cc-after-clear" {
		t.Fatalf("넘겨받기 뒤 점유 대화 = %q %v", holder, err)
	}
	if string(readFileOrNil(t, oldPath)) != string(before) {
		t.Fatal("새 판 CLI 가 옛 이름 파일을 고쳤다")
	}
	if raw := readFileOrNil(t, filepath.Join(h.state, wcredDirName, k.FileName())); raw != nil {
		t.Fatal("새 판 CLI 가 새 이름 파일을 만들었다")
	}
}

// 새 이름 파일이 있으면 그것이 이 창의 증표다(못 읽어도 옛 이름으로 물러나지 않는다). 옛 이름 파일은 판별자가 없을 때만 · 이 서버의 증표일
// 때만 쓴다. 쓰는 쪽(훅의 세션 열기 증명 windowProof)은 옛 이름으로 물러나지 않는다.
func TestTheReadOnlyProofPrefersTheNewName(t *testing.T) {
	onHost(t, hostA, nil)
	env, state := newGoneState(t)
	k := keyOn(liveKey(t), hostA)
	old := k
	old.Space = ""
	const url = "https://fd.example"
	scope := credScope(url)
	launched := time.Now().Add(-time.Hour) // 이 창이 뜬 시각 - 옛 이름 파일은 그 뒤에 쓰였다
	writeOld := func(h window.Host, scope string) string {
		t.Helper()
		cred := newCred(t)
		raw, _ := json.Marshal(wcredFile{V: wcredV, MachineID: old.MachineID, ClaudePID: old.ClaudePID, ClaudeStarted: old.Started,
			Window: windowIDOf(old), Scope: scope, Cred: cred, Visits: []wcredVisit{{CC: "cc-o", Visit: 4}}, Host: h})
		if err := os.WriteFile(filepath.Join(state, wcredDirName, old.FileName()), raw, 0o600); err != nil {
			t.Fatal(err)
		}
		return cred
	}
	oldCred := writeOld(window.Host{}, scope)
	if win, f := windowProofReadAt(state, k, scope, launched); win != windowIDOf(old) || f.Cred != oldCred || f.visitOf("cc-o") != 4 {
		t.Fatalf("옛 이름만 있을 때 = %q %+v", win, f)
	}
	// 이 창이 뜨기 전에 쓰인 옛 이름 파일(앞 부팅의 같은 pid · 틱 - linux)은 받지 않는다. 여유(legacyProofSlack) 안쪽은 받는다.
	oldPath := filepath.Join(state, wcredDirName, old.FileName())
	for _, c := range []struct {
		age  time.Duration
		want bool
	}{{time.Hour + 2*legacyProofSlack, false}, {time.Hour + legacyProofSlack/2, true}} {
		at := time.Now().Add(-c.age)
		if err := os.Chtimes(oldPath, at, at); err != nil {
			t.Fatal(err)
		}
		if _, f := windowProofReadAt(state, k, scope, launched); (f.Cred == oldCred) != c.want {
			t.Fatalf("창이 뜬 시각보다 %v 앞에 쓰인 옛 이름 파일 = %+v, 받음 %v 이어야", c.age-time.Hour, f, c.want)
		}
	}
	if win, f := windowProofReadAt(state, k, scope, time.Time{}); win != windowIDOf(k) || f.Cred != "" {
		t.Fatalf("창이 뜬 시각을 모르는데 옛 이름으로 물러났다: %q %+v", win, f)
	}
	app := newApp(envOf(map[string]string{"FD_STATE_DIR": state, "HOME": env["HOME"], "FD_URL": url}), quietLogger(), t.TempDir(), nil)
	if win, cred := app.windowProof(k); win != windowIDOf(k) || cred != "" {
		t.Fatalf("쓰는 쪽이 옛 이름으로 물러났다: %q %q", win, cred)
	}
	writeOld(window.Host{}, credScope("https://other.example"))
	if win, f := windowProofReadAt(state, k, scope, launched); win != windowIDOf(k) || f.Cred != "" {
		t.Fatalf("다른 서버의 옛 증표를 실었다: %q %+v", win, f)
	}
	writeOld(hostA, scope) // 판별자가 실린 옛 이름(옛 판은 이 칸을 안 쓴다) - 옛 판 파일이 아니다
	if _, f := windowProofReadAt(state, k, scope, launched); f.Cred != "" {
		t.Fatalf("판별자 있는 옛 이름 파일로 증명했다: %+v", f)
	}
	writeOld(window.Host{}, scope)
	plantWcred(t, state, k, url, []wcredVisit{{CC: "cc-n", Visit: 9}}, hostA)
	nf, _, _ := readWcredIn(state, k)
	if win, f := windowProofReadAt(state, k, scope, launched); win != windowIDOf(k) || f.Cred != nf.Cred {
		t.Fatalf("새 이름이 있는데 = %q %+v", win, f)
	}
	if err := os.WriteFile(filepath.Join(state, wcredDirName, k.FileName()), []byte("{깨짐"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, f := windowProofReadAt(state, k, scope, launched); f.Cred != "" {
		t.Fatalf("못 읽는 새 이름 파일을 두고 옛 이름으로 물러났다: %+v", f)
	}
}
