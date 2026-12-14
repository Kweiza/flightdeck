package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/window"
)

// 실제 서버(PG)와 실제 SessionStart 훅 두 번(첫 띄움 · /clear)으로 창 증표가 왕복한다: 첫 띄움이 받은 증표로 /clear 가 그 창을 증명해 방문이
// 둘이 되고(폐기 0), 증표 파일의 방문 번호가 원장의 진입 순번과 같다.
func TestSessionStartWindowCredRoundTripOnTheLedger(t *testing.T) {
	h := newHarness(t)
	pid := os.Getpid()
	started, err := window.LaunchedOf(pid)
	if err != nil {
		t.Skipf("이 플랫폼은 프로세스 시작 시각을 못 읽는다: %v", err)
	}
	prev := harnessProcOf
	harnessProcOf = func(*App) (int, string) { return pid, started }
	t.Cleanup(func() { harnessProcOf = prev })
	at := time.Now().UTC().Format(model.StampLayout)
	tok, err := auth.NewToken(auth.DeviceToken)
	if err != nil {
		t.Fatal(err)
	}
	db := h.st.DB()
	if _, err := db.Exec(`INSERT INTO account(id, login, display_name, role, created_at) VALUES ('owner','owner','owner','admin',$1)`, at); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO machine(id, hostname, first_seen, last_seen, account_id, name, token_hash, token_prefix)
		VALUES ('m-a','m-a',$1,$1,'owner','m-a',$2,$3)`, at, auth.Hash(tok), auth.Prefix(tok)); err != nil {
		t.Fatal(err)
	}
	h.down()
	h.mode = auth.ModeAccounts
	h.up()
	env := inboxEnv(h, map[string]string{"FD_TOKEN": tok})
	cwd := t.TempDir()
	for _, step := range []struct{ cc, source string }{{"cc-first", "startup"}, {"cc-after-clear", "clear"}} {
		payload, _ := json.Marshal(map[string]string{"session_id": step.cc, "cwd": cwd, "hook_event_name": "SessionStart", "source": step.source})
		if code, out := h.runEnv(env, string(payload), "hook", "session-start", "--harness", "claude"); code != 0 || strings.Contains(out, "세션 등록에 실패") {
			t.Fatalf("%s: %d %s", step.source, code, out)
		}
	}
	var windows, revoked, proven, unproven int
	if err := db.QueryRow(`SELECT (SELECT count(*) FROM conversation_window WHERE machine_id = 'm-a'),
		(SELECT count(*) FROM conversation_window WHERE revoked_seq IS NOT NULL),
		(SELECT count(*) FROM conversation_visit WHERE window_id IS NOT NULL),
		(SELECT count(*) FROM conversation_visit WHERE window_id IS NULL)`).Scan(&windows, &revoked, &proven, &unproven); err != nil {
		t.Fatal(err)
	}
	if windows != 1 || revoked != 0 || proven != 2 || unproven != 0 {
		t.Fatalf("창 %d · 폐기 %d · 증명된 방문 %d · 증명 안 된 방문 %d, want 1 · 0 · 2 · 0", windows, revoked, proven, unproven)
	}
	app := newApp(envOf(env), quietLogger(), cwd, nil)
	k := spaced(window.Key{MachineID: app.machine, ClaudePID: pid, Started: started})
	raw, err := os.ReadFile(filepath.Join(h.state, wcredDirName, k.FileName()))
	if err != nil {
		t.Fatal(err)
	}
	var f wcredFile
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatal(err)
	}
	var sha string
	if err := db.QueryRow(`SELECT cred_sha FROM conversation_window WHERE machine_id = 'm-a'`).Scan(&sha); err != nil || auth.Hash(f.Cred) != sha {
		t.Fatalf("파일의 증표가 원장 지문과 다르다(%v)", err)
	}
	if len(f.Visits) != 2 {
		t.Fatalf("파일의 방문 %+v, want 2", f.Visits)
	}
	for _, v := range f.Visits {
		var n int
		if err := db.QueryRow(`SELECT count(*) FROM conversation_visit WHERE machine_id = 'm-a' AND cc_session_id = $1 AND entered_seq = $2`,
			v.CC, v.Visit).Scan(&n); err != nil || n != 1 {
			t.Errorf("파일의 방문 %+v 가 원장에 %d 행(%v)", v, n, err)
		}
	}
}
