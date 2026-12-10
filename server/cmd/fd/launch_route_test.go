//go:build unix

package main

import (
	"errors"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/service"
)

// 띄운 자리 · 사람이 연 세션인가를 훅이 재어 로컬 받는 곳 파일(inbox.go 「로컬 받는 곳」)에 소켓과 한 기록으로 적고, 받는 곳이 다른 세션
// 행으로 옮겨 가면 관측이 함께 간다(결정: 수신처 이동). 단정의 좌표계는 받는 곳 파일 · 원장 세션 행 · 배너다(호출 횟수가 아니다).
// 받는 곳은 소켓 객체를 재야 적히므로 유닉스 몫이다.

// launchRepo 는 커밋 하나가 든 저장소와 그 연결 워크트리다.
type launchRepo struct{ root, wt string }

func gitRun(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@example.invalid", "-c", "init.defaultBranch=main"}, args...)...)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

func newLaunchRepo(t *testing.T, name string) launchRepo {
	t.Helper()
	root := filepath.Join(t.TempDir(), name)
	if err := os.MkdirAll(filepath.Join(root, "board", "src"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "board", "src", "f.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRun(t, root, "init", "-q")
	gitRun(t, root, "add", ".")
	gitRun(t, root, "commit", "-q", "-m", "init")
	wt := filepath.Join(root, ".wt", "x")
	gitRun(t, root, "worktree", "add", "-q", "-b", "x", wt)
	return launchRepo{root: root, wt: wt}
}

func hookPayload(event, cc, cwd string) string {
	extra := ""
	if event == "SessionStart" {
		extra = `,"source":"startup"`
	} else {
		extra = `,"prompt":"x","permission_mode":"default"`
	}
	return `{"session_id":"` + cc + `","cwd":"` + cwd + `","hook_event_name":"` + event + `"` + extra + `}`
}

func relOf(p *string) string {
	if p == nil {
		return "<nil>"
	}
	return `"` + *p + `"`
}

func attOf(p *bool) string {
	if p == nil {
		return "<nil>"
	}
	if *p {
		return "true"
	}
	return "false"
}

// unboundFrom 은 세션 행 row 에 묶인 산 받는 곳이 없는지 잰다 - 받는 곳이 다른 행으로 옮겨 가면 옛 행에는 남지 않는다.
func (h *harness) unboundFrom(t *testing.T, step string, row model.Session) {
	t.Helper()
	for cc, r := range h.receivers() {
		if !r.ended() && r.FdSession == row.ID {
			t.Fatalf("%s: 옛 세션 행 %s 에 받는 곳 %s 가 남았다: %s", step, row.ID, cc, regLine(r, true))
		}
	}
}

// 실제 SessionStart(board/ 에서 띄움) → 다른 워크트리 UserPromptSubmit → 다른 저장소 → 같은 cc 의 두 프로세스. 받는 곳 파일은 cc 하나에
// 하나라, 프롬프트가 다른 세션 행을 열면 그 파일이 새 행으로 옮고 그 프로세스가 다시 잰 관측이 소켓과 함께 덮인다.
func TestLaunchObservationTravelsWithTheSocket(t *testing.T) {
	h := newHarness(t)
	h.nameServer()
	r := newLaunchRepo(t, "repo")
	other := newLaunchRepo(t, "other")
	dir := shortDir(t)
	sockA, sockB := newFakeSock(t, filepath.Join(dir, "a.sock")), newFakeSock(t, filepath.Join(dir, "b.sock"))
	procA := inboxEnv(h, map[string]string{"CLAUDE_PROJECT_DIR": filepath.Join(r.root, "board"), EnvMessagingSocket: sockA.path})

	// 정의를 먼저 둔다(프로젝트 등록은 세션 열기가 한다).
	if code, out := h.runEnv(procA, hookPayload("SessionStart", "cc-setup", r.root), "hook", "session-start", "--harness", "claude"); code != 0 {
		t.Fatalf("준비 session-start %d: %s", code, out)
	}
	if _, err := h.st.DB().Exec(`INSERT INTO project_subproject(project, name, paths, created_at, updated_at) VALUES ($1, 'board', '["board"]', $2, $2)`,
		h.project, "2026-12-01T00:00:00.000000Z"); err != nil {
		t.Fatal(err)
	}

	// ① board/ 에서 띄운 세션의 SessionStart: 받는 곳이 뿌리 워크트리 행에 board · true · 소켓 a 로 적히고, 배너에 서브 프로젝트 조정 역할.
	code, out := h.runEnv(procA, hookPayload("SessionStart", "cc-1", filepath.Join(r.root, "board")), "hook", "session-start", "--harness", "claude")
	if code != 0 {
		t.Fatalf("session-start %d: %s", code, out)
	}
	mustContain(t, "배너", out, "이 세션: 서브 프로젝트 board 조정(보드 알림 받는 곳 등록됨)")
	rowRoot := h.rowAt(t, r.root, "cc-1")
	h.wantReceiver(t, "① SessionStart", "cc-1", rowRoot, `"board"`, "true", sockA)

	// ② 같은 프로세스가 연결 워크트리에서 프롬프트: 새 행이 열리고 받는 곳이 board · true · a 를 지닌 채 그리로 옮는다.
	if code, out := h.runEnv(procA, hookPayload("UserPromptSubmit", "cc-1", r.wt), "hook", "user-prompt", "--harness", "claude"); code != 0 {
		t.Fatalf("user-prompt %d: %s", code, out)
	}
	rowWT := h.rowAt(t, r.wt, "cc-1")
	if rowWT.ID == rowRoot.ID {
		t.Fatal("전제가 깨졌다 - 연결 워크트리의 프롬프트가 새 세션 행을 안 열었다")
	}
	h.wantReceiver(t, "② 다른 워크트리 프롬프트", "cc-1", rowWT, `"board"`, "true", sockA)
	h.unboundFrom(t, "② 옮긴 뒤 뿌리 행", rowRoot)

	// ③ 다른 저장소에서 프롬프트: board 를 복사하지 않는다 - 확인된 다른 저장소라 "".
	if code, out := h.runEnv(procA, hookPayload("UserPromptSubmit", "cc-1", other.root), "hook", "user-prompt", "--harness", "claude"); code != 0 {
		t.Fatalf("user-prompt(다른 저장소) %d: %s", code, out)
	}
	rowOther := h.rowAt(t, other.root, "cc-1")
	h.wantReceiver(t, "③ 다른 저장소 프롬프트", "cc-1", rowOther, `""`, "true", sockA)
	h.unboundFrom(t, "③ 옮긴 뒤 연결 워크트리 행", rowWT)

	// ④ 같은 cc 의 둘째 프로세스(뿌리에서 --resume, 소켓 b): 받는 곳을 뿌리 행 "" · b 로 덮는다. 첫 프로세스가 다시 뿌리에서 프롬프트를
	// 치면 board · a 로 돌아온다 - 받는 곳의 소켓과 관측은 늘 한 프로세스의 것이다.
	procB := inboxEnv(h, map[string]string{"CLAUDE_PROJECT_DIR": r.root, EnvMessagingSocket: sockB.path})
	if code, out := h.runEnv(procB, hookPayload("SessionStart", "cc-1", r.root), "hook", "session-start", "--harness", "claude"); code != 0 {
		t.Fatalf("둘째 프로세스 session-start %d: %s", code, out)
	} else {
		mustContain(t, "둘째 프로세스 배너", out, "이 세션: 프로젝트 조정(보드 알림 받는 곳 등록됨)")
	}
	h.wantReceiver(t, "④ 둘째 프로세스 SessionStart", "cc-1", rowRoot, `""`, "true", sockB)
	if code, out := h.runEnv(procA, hookPayload("UserPromptSubmit", "cc-1", r.root), "hook", "user-prompt", "--harness", "claude"); code != 0 {
		t.Fatalf("첫 프로세스 user-prompt %d: %s", code, out)
	}
	h.wantReceiver(t, "④ 첫 프로세스 프롬프트", "cc-1", rowRoot, `"board"`, "true", sockA)
	h.unboundFrom(t, "④ 소켓 a 의 옛 행(다른 저장소)", rowOther)
}

// 사람이 안 연 세션(-p 작업자)은 실제 소켓이 있어도 받는 곳을 안 적고 배너에 역할이 없다. 옛 원장 받는 곳 경로는 없다(PUT · DELETE
// …/inbox 가 404) - attended=false 를 실어 보내도 받는 곳이 생기지 않는다. codex 하네스는 부모의 소켓 · ATTENDED=1 을 물려받아도 안 적는다.
func TestUnattendedSessionLeavesNoReceiver(t *testing.T) {
	h := newHarness(t)
	h.nameServer()
	r := newLaunchRepo(t, "repo")
	s := newFakeSock(t, filepath.Join(shortDir(t), "w.sock"))
	env := inboxEnv(h, map[string]string{"CLAUDE_PROJECT_DIR": r.root, "CLAUDE_CODE_SESSION_ATTENDED": "0", EnvMessagingSocket: s.path})
	code, out := h.runEnv(env, hookPayload("SessionStart", "cc-w", r.root), "hook", "session-start", "--harness", "claude")
	if code != 0 || strings.Contains(out, "이 세션:") {
		t.Fatalf("작업자 session-start %d(역할이 없어야 한다): %s", code, out)
	}
	if reg, ok := h.receiver("cc-w"); ok {
		t.Fatalf("작업자의 받는 곳 = %s, 없어야 한다", regLine(reg, ok))
	}
	row := h.rowAt(t, r.root, "cc-w")
	for _, method := range []string{http.MethodPut, http.MethodDelete} {
		body := strings.NewReader(`{"socket":"` + s.path + `","mode":"default","launch_observed":true,"attended":false}`)
		req, _ := http.NewRequest(method, h.srv.URL+"/api/v1/sessions/"+row.ID+"/inbox", body)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Idempotency-Key", "worker-"+method)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("옛 받는 곳 경로 %s = %d, 404 여야 한다(0.104 에서 걷었다)", method, resp.StatusCode)
		}
	}
	if regs := h.receivers(); len(regs) != 0 {
		t.Fatalf("옛 경로를 친 뒤 받는 곳 = %+v, 없어야 한다", regs)
	}

	// codex 하네스는 관측도 받는 곳도 싣지 않는다(부모의 환경을 물려받는다).
	envC := inboxEnv(h, map[string]string{"CLAUDE_PROJECT_DIR": filepath.Join(r.root, "board"), EnvMessagingSocket: s.path})
	if code, out := h.runEnv(envC, hookPayload("SessionStart", "cc-codex", r.root), "hook", "session-start", "--harness", "codex"); code != 0 ||
		strings.Contains(out, "이 세션:") {
		t.Fatalf("codex session-start %d(역할이 없어야 한다): %s", code, out)
	}
	if regs := h.receivers(); len(regs) != 0 {
		t.Fatalf("codex 뒤 받는 곳 = %+v, 없어야 한다", regs)
	}
}

// 조정 세션 배너의 꼬리는 로컬 받는 곳 적기의 결과를 그대로 말한다(실제 훅): 적었으면 등록됨, 적을 자리가 없으면(설정에 서버 이름 없음)
// 건너뜀, 적으려다 못 했으면(그 경로에 소켓 객체가 없다) 등록 못 함. 조정 역할은 셋 모두 참이다. 옛 보드 설정 폴더가 남아 있든 없든 같다.
func TestCoordinatorBannerTellsTheLocalReceiver(t *testing.T) {
	for _, c := range []struct {
		name                 string
		named, socket, board bool
		want                 string
	}{
		{"등록됨 · 보드 설정 폴더 남음", true, true, true, "등록됨"},
		{"등록됨 · 보드 설정 폴더 없음", true, true, false, "등록됨"},
		{"건너뜀 - 서버 이름 없음", false, true, false, "건너뜀"},
		{"등록 못 함 - 소켓 객체 없음", true, false, false, "등록 못 함"},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newHarness(t)
			if c.named {
				h.nameServer()
			}
			r := newLaunchRepo(t, "repo")
			sock := filepath.Join(shortDir(t), "c.sock")
			if c.socket {
				newFakeSock(t, sock)
			}
			env := inboxEnv(h, map[string]string{"CLAUDE_PROJECT_DIR": r.root, EnvMessagingSocket: sock})
			if c.board {
				if err := os.MkdirAll(filepath.Join(h.home, retiredBoardDir), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			code, out := h.runEnv(env, hookPayload("SessionStart", "cc-nb", r.root), "hook", "session-start", "--harness", "claude")
			if code != 0 {
				t.Fatalf("%d: %s", code, out)
			}
			mustContain(t, "배너", out, "이 세션: 프로젝트 조정(보드 알림 받는 곳 "+c.want+")")
			if reg, ok := h.receiver("cc-nb"); ok != (c.want == "등록됨") {
				t.Fatalf("받는 곳 = %s, 배너(%s)와 맞아야 한다", regLine(reg, ok), c.want)
			}
		})
	}
}

func TestLaunchRelOf(t *testing.T) {
	same := func(p string) (string, error) { return "/real" + p, nil }
	fail := func(string) (string, error) { return "", errors.New("x") }
	link := func(p string) (string, error) { return strings.Replace(p, "/link/", "/r/", 1), nil } // 같은 저장소를 링크로 부른 경로
	cases := []struct {
		name, out, session string
		real               func(string) (string, error)
		want, why          string
	}{
		{"root", "/r/.git\n\n", "/r/.git\n\n", same, `""`, ""},
		{"sub", "/r/.git\nboard/src/\n", "/r/.git\n\n", same, `"board/src"`, ""},
		{"session prefix ignored", "/r/.git\nboard/\n", "/r/.git\nx/\n", same, `"board"`, ""},
		{"space kept", "/r/.git\n my dir /\n", "/r/.git\n\n", same, `" my dir "`, ""},
		{"other repo", "/q/.git\nboard/\n", "/r/.git\n\n", same, `""`, ""},
		{"trailing space is another repo", "/r/gd\nboard/\n", "/r/gd \n\n", same, `""`, ""},
		{"same repo through a link", "/link/.git\nboard/\n", "/r/.git\n\n", link, `"board"`, ""},
		{"no trailing newline", "/r/.git\nboard/", "/r/.git\n\n", same, "<nil>", "shape"},
		{"newline in name", "/r/.git\na\nb/\n", "/r/.git\n\n", same, "<nil>", "shape"},
		{"newline in name after slash", "/r/.git\na/\nb/\n", "/r/.git\n\n", same, "<nil>", "shape"},
		{"prefix without slash", "/r/.git\nboard\n", "/r/.git\n\n", same, "<nil>", "shape"},
		{"empty common", "\nboard/\n", "/r/.git\n\n", same, "<nil>", "shape"},
		{"no session repo", "/r/.git\nboard/\n", "", same, "<nil>", "shape"},
		{"session one line", "/r/.git\nboard/\n", "/r/.git\n", same, "<nil>", "shape"},
		{"session newline in name", "/r/.git\nboard/\n", "/r/g\nd\n\n", same, "<nil>", "shape"},
		{"session no trailing newline", "/r/.git\nboard/\n", "/r/.git\n", same, "<nil>", "shape"},
		{"realpath fails", "/r/.git\nboard/\n", "/r/.git\n\n", fail, "<nil>", "realpath"},
		{"bad utf8", "/r/.git\n\xff/\n", "/r/.git\n\n", same, "<nil>", "utf8"},
		{"dotdot", "/r/.git\n../x/\n", "/r/.git\n\n", same, "<nil>", "dot_part"},
	}
	for _, c := range cases {
		rel, why := launchRelOf(c.out, c.session, c.real)
		got := "<nil>"
		if rel != nil {
			got = `"` + *rel + `"`
		}
		if got != c.want || why != c.why {
			t.Errorf("%s: launchRelOf = (%s, %q), 기대 (%s, %q)", c.name, got, why, c.want, c.why)
		}
	}
}

// 배너 꼬리는 로컬 받는 곳 적기의 결과 셋(등록됨 · 건너뜀 · 등록 못 함)을 말하고, regApply 의 결과는 recvOf 가 그 셋으로 접는다. 모르는
// 결과는 「등록됨」으로 지어내지 않는다.
func TestCoordinatorBannerTail(t *testing.T) {
	sub := &service.LaunchPlace{Subproject: "board"}
	proj := &service.LaunchPlace{}
	cases := []struct {
		place *service.LaunchPlace
		recv  string
		want  string
	}{
		{nil, recvRegistered, ""},
		{sub, recvRegistered, " · 이 세션: 서브 프로젝트 board 조정(보드 알림 받는 곳 등록됨)"},
		{proj, recvRegistered, " · 이 세션: 프로젝트 조정(보드 알림 받는 곳 등록됨)"},
		{proj, recvSkipped, " · 이 세션: 프로젝트 조정(보드 알림 받는 곳 건너뜀)"},
		{proj, recvFailed, " · 이 세션: 프로젝트 조정(보드 알림 받는 곳 등록 못 함)"},
		{proj, "", " · 이 세션: 프로젝트 조정(보드 알림 받는 곳 등록 못 함)"},
		{&service.LaunchPlace{Subproject: "Bad Name\n"}, recvRegistered, ""},
	}
	for _, c := range cases {
		if got := coordinatorBannerTail(c.place, c.recv); got != c.want {
			t.Errorf("coordinatorBannerTail(%+v, %q) = %q, 기대 %q", c.place, c.recv, got, c.want)
		}
	}
	for res, want := range map[string]string{
		regWritten: recvRegistered, regReplaced: recvRegistered, regEnded: recvRegistered,
		regLate:  recvSkipped,
		regYield: recvFailed, "": recvFailed,
	} {
		if got := recvOf(res); got != want {
			t.Errorf("recvOf(%q) = %q, 기대 %q", res, got, want)
		}
	}
}
