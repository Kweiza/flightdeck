//go:build unix

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/kweiza/flightdeck/internal/service"
	"github.com/kweiza/flightdeck/internal/window"
)

// 창 좌표의 넷째 축(pid 표 - 부팅 · pid 이름공간): 상태 폴더 · 기기 토큰을 함께 쓰는 두 pid 이름공간에서 pid · 시작 시각이 겹쳐도 두 창은 다른
// 파일 · 다른 창 식별이고, 서로의 증표를 싣거나 덮어쓰지 않는다. 종료 훅은 방문 번호를 종료 사건 시점에 정한다.

// readFileOrNil 은 path 의 내용이다(없으면 nil).
func readFileOrNil(t *testing.T, path string) []byte {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return raw
}

// ★ 실제 훅 → 시험 PG 서버: 같은 상태 폴더 · 같은 기기 토큰을 쓰는 두 pid 이름공간(같은 부팅)에서 같은 pid · 같은 시작 시각의 창이 뜨면 두
// 창이다 - 파일 둘 · 창 식별 둘 · 증표 둘이고, 뒤 창의 띄움이 앞 창의 증표로 방문을 열거나 앞 창을 폐기하지 않는다. 앞 창은 그 뒤에도 제
// 증표로 다음 방문을 연다.
func TestTwoPidNamespacesAreTwoWindows(t *testing.T) {
	nsA, nsB := hostA, window.Host{ID: hostA.ID, Boot: hostA.Boot, PidNS: "ns-2"}
	onHost(t, nsA, nil)
	h, env, _ := newTakeRig(t)
	app := newApp(envOf(env), quietLogger(), t.TempDir(), nil)
	kA := app.harnessWindow()
	launch(t, h, env, "cc-a", "startup")
	pathA := filepath.Join(h.state, wcredDirName, kA.FileName())
	before := readFileOrNil(t, pathA)
	fA, _, okA := readWcredIn(h.state, kA)
	if !okA || fA.Host != nsA {
		t.Fatalf("앞 창 증표 파일 = %+v (읽힘 %v)", fA, okA)
	}

	onHost(t, nsB, nil)
	kB := app.harnessWindow()
	if kB.FileName() == kA.FileName() || windowIDOf(kB) == windowIDOf(kA) || kB.ClaudePID != kA.ClaudePID || kB.Started != kA.Started {
		t.Fatalf("다른 이름공간의 같은 pid · 시작 시각이 같은 창이다: %+v %+v", kA, kB)
	}
	launch(t, h, env, "cc-b", "startup")
	if !bytes.Equal(readFileOrNil(t, pathA), before) {
		t.Fatal("뒤 창의 띄움이 앞 창의 증표 파일을 고쳤다")
	}
	fB, _, okB := readWcredIn(h.state, kB)
	if !okB || fB.Host != nsB || fB.Cred == fA.Cred || fB.Window != windowIDOf(kB) || fB.visitOf("cc-b") == 0 {
		t.Fatalf("뒤 창 증표 파일 = %+v (읽힘 %v)", fB, okB)
	}
	db := h.st.DB()
	var live, revoked int
	if err := db.QueryRow(`SELECT count(*) FILTER (WHERE revoked_seq IS NULL), count(*) FILTER (WHERE revoked_seq IS NOT NULL) FROM conversation_window`).
		Scan(&live, &revoked); err != nil {
		t.Fatal(err)
	}
	if live != 2 || revoked != 0 {
		t.Fatalf("창 행 산 것 %d · 폐기 %d, want 2 · 0", live, revoked)
	}

	onHost(t, nsA, nil)
	launch(t, h, env, "cc-a2", "clear")
	fA2, _, ok := readWcredIn(h.state, kA)
	if !ok || fA2.Cred != fA.Cred || fA2.visitOf("cc-a2") == 0 {
		t.Fatalf("앞 창이 제 증표로 다음 방문을 못 열었다: %+v", fA2)
	}
}

// ★ 이 창 좌표의 이름인데 내용의 판별자가 다른 파일(손상 · 남의 것)은 그 증표를 싣지도 그 파일을 덮어쓰지도 않는다. 옛 판 이름(넷째 축 없음)의
// 같은 pid · 시작 시각 파일은 다른 창이다 - 새 판 훅은 그 파일을 읽지도 고치지도 않고 제 이름으로 새 창을 연다(옛 판과 다른 창 식별).
func TestAWindowNeverUsesAFileOfAnotherHost(t *testing.T) {
	onHost(t, hostA, nil)
	h, env, _ := newTakeRig(t)
	app := newApp(envOf(env), quietLogger(), t.TempDir(), nil)
	k := app.harnessWindow()
	other := window.Host{ID: hostA.ID, Boot: hostA.Boot, PidNS: "ns-2"}
	// 이름은 이 창(hostA 의 pid 표), 내용은 다른 이름공간.
	if err := os.MkdirAll(filepath.Join(h.state, wcredDirName), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(h.state, convsDirName), 0o700); err != nil {
		t.Fatal(err)
	}
	foreignCred := newCred(t)
	fw, _ := json.Marshal(wcredFile{V: wcredV, MachineID: k.MachineID, ClaudePID: k.ClaudePID, ClaudeStarted: k.Started,
		Window: windowIDOf(keyOn(k, other)), Scope: app.credScope(), Cred: foreignCred, Visits: []wcredVisit{{CC: "cc-x", Visit: 1}}, Host: other})
	fb, _ := json.Marshal(window.ConvBeaconOf(keyOn(k, other), other, "cc-x"))
	wPath, bPath := filepath.Join(h.state, wcredDirName, k.FileName()), filepath.Join(h.state, convsDirName, k.FileName())
	for p, raw := range map[string][]byte{wPath: fw, bPath: fb} {
		if err := os.WriteFile(p, raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// 옛 판 이름의 같은 pid · 시작 시각 파일(판별자 없음).
	oldK := k
	oldK.Space = ""
	oldCred := newCred(t)
	ow, _ := json.Marshal(wcredFile{V: wcredV, MachineID: k.MachineID, ClaudePID: k.ClaudePID, ClaudeStarted: k.Started,
		Window: windowIDOf(oldK), Scope: app.credScope(), Cred: oldCred, Visits: []wcredVisit{{CC: "cc-old", Visit: 1}}})
	oPath := filepath.Join(h.state, wcredDirName, oldK.FileName())
	if err := os.WriteFile(oPath, ow, 0o600); err != nil {
		t.Fatal(err)
	}
	if win, cred := app.windowProof(k); win != "" || cred != "" {
		t.Fatalf("판별자가 다른 파일로 증명했다: %q %q", win, cred)
	}
	// 서버가 새 증표를 냈다 해도(이 창 식별로) 그 이름의 남의 파일을 덮어쓰지 않는다.
	app.keepWindowCred(k, app.credScope(), "cc-z", service.SessionResult{WindowCred: newCred(t), Visit: 9})
	launch(t, h, env, "cc-new", "startup")
	for p, raw := range map[string][]byte{wPath: fw, bPath: fb, oPath: ow} {
		if !bytes.Equal(readFileOrNil(t, p), raw) {
			t.Fatalf("%s 를 고쳤다", filepath.Base(p))
		}
	}
	// 옛 판 이름의 창은 옛 판 식별 그대로 읽힌다(새 판 agent 가 그 창 행과 맞춘다) - 새 판 창과 식별이 다르다.
	if f, _, ok := readWcredIn(h.state, oldK); !ok || f.Cred != oldCred || windowIDOf(oldK) == windowIDOf(k) {
		t.Fatalf("옛 판 파일 = %+v (읽힘 %v)", f, ok)
	}
	var n int
	if err := h.st.DB().QueryRow(`SELECT count(*) FROM conversation_window`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("증명 못 한 창의 띄움이 창 행 %d 을 세웠다(창 식별을 실었다)", n)
	}
}

// ★ 종료 훅은 방문 번호를 종료 사건 시점(훅 시작)에 정한다. 훅이 카드를 닫는 사이 같은 창이 A → B → A 로 돌아와 증표 파일에 새 A 방문이
// 더해져도, 늦게 나가는 끝 보고는 끝난 첫 A 방문을 싣는다(새 A 방문을 끝으로 적지 않는다).
func TestSessionEndFixesTheVisitAtTheEndEvent(t *testing.T) {
	onHost(t, hostA, nil)
	h, env, k := newTakeRig(t)
	target, _ := url.Parse(h.srv.URL)
	var mu sync.Mutex
	var ended []convEndReq
	mutated, armed := false, false
	path := filepath.Join(h.state, wcredDirName, k.FileName())
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		if r.URL.Path == conversationEndedPath {
			var req convEndReq
			_ = json.Unmarshal(body, &req)
			ended = append(ended, req)
		} else if armed && !mutated && strings.Contains(r.URL.Path, "/sessions") && r.Method == http.MethodPost {
			// 끝 보고 앞의 카드 닫기 길에서: 같은 창에 B · 새 A 방문이 들어온 뒤의 증표 파일.
			var f wcredFile
			raw, _ := os.ReadFile(path)
			if json.Unmarshal(raw, &f) == nil && len(f.Visits) > 0 {
				last := f.Visits[len(f.Visits)-1].Visit
				f.Visits = append(f.Visits, wcredVisit{CC: "cc-b", Visit: last + 1}, wcredVisit{CC: "cc-a", Visit: last + 2})
				out, _ := json.Marshal(f)
				_ = os.WriteFile(path, out, 0o600)
				mutated = true
			}
		}
		mu.Unlock()
		req, _ := http.NewRequestWithContext(r.Context(), r.Method, target.String()+r.URL.RequestURI(), bytes.NewReader(body))
		req.Header = r.Header.Clone()
		resp, err := http.DefaultTransport.RoundTrip(req)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		for k, vs := range resp.Header {
			w.Header()[k] = vs
		}
		w.WriteHeader(resp.StatusCode)
		_, _ = w.Write(raw)
	}))
	t.Cleanup(front.Close)
	env["FD_URL"] = front.URL
	launch(t, h, env, "cc-a", "startup")
	f, _, ok := readWcredIn(h.state, k)
	first := f.visitOf("cc-a")
	if !ok || first == 0 {
		t.Fatalf("첫 A 방문 = %d (읽힘 %v)", first, ok)
	}
	mu.Lock()
	armed = true
	mu.Unlock()
	sessionEnd(t, h, env, "cc-a", "clear")
	mu.Lock()
	defer mu.Unlock()
	if !mutated {
		t.Fatal("전제가 깨졌다 - 훅이 도는 사이 증표 파일을 못 바꿨다")
	}
	if after, _, _ := readWcredIn(h.state, k); after.visitOf("cc-a") != first+2 {
		t.Fatalf("전제가 깨졌다 - 바뀐 파일의 A 방문 = %d", after.visitOf("cc-a"))
	}
	if len(ended) != 1 || ended[0].Visit != first || ended[0].SessionCC != "cc-a" {
		t.Fatalf("끝 보고 = %+v, want 첫 A 방문 %d", ended, first)
	}
}

// ★ 종료 훅도 fd agent 와 같은 받음 판정(convEndResultOf)을 쓴다: 성공 상태라도 본문이 끝 보고 결과가 아니면(로그인 화면 · 프록시 대체
// 페이지) 받음으로 적지 않고 실패 줄을 남긴다.
func TestSessionEndLogsAnInvalidBody(t *testing.T) {
	for _, c := range []struct {
		body string
		ok   bool
	}{
		{`<html>로그인</html>`, false},
		{`{}`, false},
		{`{"marked":true}`, true},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(c.body))
		}))
		var logs bytes.Buffer
		cwd := t.TempDir()
		env := map[string]string{"FD_STATE_DIR": t.TempDir(), "HOME": t.TempDir(), "FD_URL": srv.URL, "FD_PROJECT": "testproj"}
		app := newApp(envOf(env), slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})), cwd, nil)
		req := convEndReq{SessionCC: "cc-a", Window: "w0123456789abcdef", WindowCred: "fdw_x", Visit: 3, How: "session_end"}
		if !app.sendConversationEnd(context.Background(), req, convEndBudget) {
			t.Fatal("보내지 않았다")
		}
		srv.Close()
		failed, sent := strings.Contains(logs.String(), "끝 보고 실패"), strings.Contains(logs.String(), "끝 보고를 보냈다")
		if sent != c.ok || failed == c.ok {
			t.Errorf("본문 %q: 받음 줄 %v · 실패 줄 %v", c.body, sent, failed)
		}
	}
}
