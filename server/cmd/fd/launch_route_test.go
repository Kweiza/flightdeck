package main

import (
	"context"
	"errors"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/service"
	"github.com/kweiza/flightdeck/internal/store"
)

// 띄운 자리 · 사람이 연 세션인가를 훅이 채우고, 받는 곳이 다른 세션 행으로 옮겨 가면 관측이 함께 간다(결정: 수신처 이동).
// 단정의 좌표계는 최종 원장 행 · 받는 곳 · 배너다(호출 횟수가 아니다).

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

// sessionAt 은 3중키(기계 · 워크트리 · cc)의 세션 행과 그 받는 곳 소켓이다(없으면 "").
func (h *harness) sessionAt(t *testing.T, worktree, cc string) (model.Session, string) {
	t.Helper()
	ctx := context.Background()
	raw, err := os.ReadFile(filepath.Join(h.state, "machine-id"))
	if err != nil {
		t.Fatal(err)
	}
	machine := strings.TrimSpace(string(raw))
	real, err := filepath.EvalSymlinks(worktree)
	if err != nil {
		t.Fatal(err)
	}
	sess, err := h.st.FindSession(ctx, machine, real, cc)
	if errors.Is(err, store.ErrNotFound) {
		sess, err = h.st.FindSession(ctx, machine, worktree, cc)
	}
	if err != nil {
		t.Fatalf("세션 행(%s · %s) 조회 실패: %v", worktree, cc, err)
	}
	sock := ""
	for _, r := range h.inboxRows() {
		if r.SessionID == sess.ID {
			sock = r.Socket
		}
	}
	return sess, sock
}

func relOf(s model.Session) string {
	if s.LaunchRel == nil {
		return "<nil>"
	}
	return `"` + *s.LaunchRel + `"`
}

func attOf(s model.Session) string {
	if s.Attended == nil {
		return "<nil>"
	}
	if *s.Attended {
		return "true"
	}
	return "false"
}

// 실제 SessionStart(board/ 에서 띄움) → 다른 워크트리 UserPromptSubmit → 다른 저장소 → 같은 cc 의 두 프로세스.
func TestLaunchObservationTravelsWithTheSocket(t *testing.T) {
	h := newHarness(t)
	r := newLaunchRepo(t, "repo")
	other := newLaunchRepo(t, "other")
	const sockA, sockB = "/tmp/fd-launch-test/a.sock", "/tmp/fd-launch-test/b.sock"
	procA := inboxEnv(h, map[string]string{"CLAUDE_PROJECT_DIR": filepath.Join(r.root, "board"), EnvMessagingSocket: sockA})

	// 정의를 먼저 둔다(프로젝트 등록은 세션 열기가 한다).
	if code, out := h.runEnv(procA, hookPayload("SessionStart", "cc-setup", r.root), "hook", "session-start", "--harness", "claude"); code != 0 {
		t.Fatalf("준비 session-start %d: %s", code, out)
	}
	if _, err := h.st.DB().Exec(`INSERT INTO project_subproject(project, name, paths, created_at, updated_at) VALUES ($1, 'board', '["board"]', $2, $2)`,
		h.project, "2026-12-01T00:00:00.000000Z"); err != nil {
		t.Fatal(err)
	}

	// ① board/ 에서 띄운 세션의 SessionStart: 뿌리 워크트리 행에 board · true, 받는 곳 a, 배너에 서브 프로젝트 조정 역할.
	code, out := h.runEnv(procA, hookPayload("SessionStart", "cc-1", filepath.Join(r.root, "board")), "hook", "session-start", "--harness", "claude")
	if code != 0 {
		t.Fatalf("session-start %d: %s", code, out)
	}
	mustContain(t, "배너", out, "이 세션: 서브 프로젝트 board 조정(보드 알림 받음)")
	rowRoot, s := h.sessionAt(t, r.root, "cc-1")
	if relOf(rowRoot) != `"board"` || attOf(rowRoot) != "true" || s != sockA {
		t.Fatalf("SessionStart 뒤 뿌리 행 = rel %s att %s sock %q", relOf(rowRoot), attOf(rowRoot), s)
	}

	// ② 같은 프로세스가 연결 워크트리에서 프롬프트: 새 행이 board · true 를 갖고 받는 곳이 그리로 옮는다.
	if code, out := h.runEnv(procA, hookPayload("UserPromptSubmit", "cc-1", r.wt), "hook", "user-prompt", "--harness", "claude"); code != 0 {
		t.Fatalf("user-prompt %d: %s", code, out)
	}
	rowWT, s := h.sessionAt(t, r.wt, "cc-1")
	if relOf(rowWT) != `"board"` || attOf(rowWT) != "true" || s != sockA {
		t.Fatalf("다른 워크트리 프롬프트 뒤 새 행 = rel %s att %s sock %q (board · true · a 여야 한다)", relOf(rowWT), attOf(rowWT), s)
	}
	if rowRoot, s = h.sessionAt(t, r.root, "cc-1"); s != "" || relOf(rowRoot) != `"board"` {
		t.Fatalf("옮긴 뒤 뿌리 행 = rel %s sock %q (소켓 없음 · 관측 그대로여야 한다)", relOf(rowRoot), s)
	}

	// ③ 다른 저장소에서 프롬프트: board 를 복사하지 않는다 - 확인된 다른 저장소라 "".
	if code, out := h.runEnv(procA, hookPayload("UserPromptSubmit", "cc-1", other.root), "hook", "user-prompt", "--harness", "claude"); code != 0 {
		t.Fatalf("user-prompt(다른 저장소) %d: %s", code, out)
	}
	rowOther, s := h.sessionAt(t, other.root, "cc-1")
	if relOf(rowOther) != `""` || s != sockA {
		t.Fatalf("다른 저장소 행 = rel %s sock %q (\"\" · a 여야 한다)", relOf(rowOther), s)
	}

	// ④ 같은 cc 의 둘째 프로세스(뿌리에서 --resume, 소켓 b): 뿌리 행을 "" · b 로 덮는다. 첫 프로세스가 다시 뿌리에서 프롬프트를
	// 치면 그 행은 board · a 로 돌아온다 - 행의 소켓과 관측은 늘 한 프로세스의 것이다.
	procB := inboxEnv(h, map[string]string{"CLAUDE_PROJECT_DIR": r.root, EnvMessagingSocket: sockB})
	if code, out := h.runEnv(procB, hookPayload("SessionStart", "cc-1", r.root), "hook", "session-start", "--harness", "claude"); code != 0 {
		t.Fatalf("둘째 프로세스 session-start %d: %s", code, out)
	} else {
		mustContain(t, "둘째 프로세스 배너", out, "이 세션: 프로젝트 조정(보드 알림 받음)")
	}
	if rowRoot, s = h.sessionAt(t, r.root, "cc-1"); relOf(rowRoot) != `""` || s != sockB {
		t.Fatalf("둘째 프로세스 뒤 뿌리 행 = rel %s sock %q (\"\" · b)", relOf(rowRoot), s)
	}
	if code, out := h.runEnv(procA, hookPayload("UserPromptSubmit", "cc-1", r.root), "hook", "user-prompt", "--harness", "claude"); code != 0 {
		t.Fatalf("첫 프로세스 user-prompt %d: %s", code, out)
	}
	if rowRoot, s = h.sessionAt(t, r.root, "cc-1"); relOf(rowRoot) != `"board"` || s != sockA {
		t.Fatalf("첫 프로세스 프롬프트 뒤 뿌리 행 = rel %s sock %q (board · a)", relOf(rowRoot), s)
	}
	if _, s = h.sessionAt(t, other.root, "cc-1"); s != "" {
		t.Fatalf("소켓 a 의 옛 행(다른 저장소)이 남았다: %q", s)
	}
}

// 사람이 안 연 세션(-p 작업자)은 받는 곳을 안 적으니 관측도 안 남고(세션 열기는 저장하지 않는다) 배너에 역할이 없다. 새 꼴로
// attended=false 를 실은 적기는 서버 문이 409 로 거절하고 원장의 받는 곳이 그대로다.
func TestUnattendedSessionLeavesNoObservationAndIsRefused(t *testing.T) {
	h := newHarness(t)
	r := newLaunchRepo(t, "repo")
	env := inboxEnv(h, map[string]string{"CLAUDE_PROJECT_DIR": r.root, "CLAUDE_CODE_SESSION_ATTENDED": "0"})
	code, out := h.runEnv(env, hookPayload("SessionStart", "cc-w", r.root), "hook", "session-start", "--harness", "claude")
	if code != 0 || strings.Contains(out, "이 세션:") {
		t.Fatalf("작업자 session-start %d(역할이 없어야 한다): %s", code, out)
	}
	row, s := h.sessionAt(t, r.root, "cc-w")
	if attOf(row) != "<nil>" || relOf(row) != "<nil>" || s != "" {
		t.Fatalf("작업자 행 = rel %s att %s sock %q (관측 · 받는 곳 없음이어야 한다)", relOf(row), attOf(row), s)
	}
	body := strings.NewReader(`{"socket":"/tmp/fd-launch-test/w.sock","mode":"default","launch_observed":true,"attended":false}`)
	req, _ := http.NewRequest(http.MethodPut, h.srv.URL+"/api/v1/sessions/"+row.ID+"/inbox", body)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Idempotency-Key", "worker-put")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("attended=false 를 실은 적기 = %d, 409 여야 한다", resp.StatusCode)
	}
	if rows := h.inboxRows(); len(rows) != 0 {
		t.Fatalf("거절 뒤 받는 곳 = %+v", rows)
	}

	// codex 하네스는 관측을 싣지 않는다(부모의 환경을 물려받는다) - NULL 그대로.
	envC := inboxEnv(h, map[string]string{"CLAUDE_PROJECT_DIR": filepath.Join(r.root, "board")})
	if code, out := h.runEnv(envC, hookPayload("SessionStart", "cc-codex", r.root), "hook", "session-start", "--harness", "codex"); code != 0 {
		t.Fatalf("codex session-start %d: %s", code, out)
	}
	if row, _ := h.sessionAt(t, r.root, "cc-codex"); row.LaunchRel != nil || row.Attended != nil {
		t.Fatalf("codex 행에 관측이 실렸다: rel %s att %s", relOf(row), attOf(row))
	}
}

// 보드 설정이 없는 기계에서도 조정 역할은 참이다 - 배너가 「받음」과 가른다.
func TestCoordinatorBannerWithoutBoard(t *testing.T) {
	h := newHarness(t)
	r := newLaunchRepo(t, "repo")
	env := inboxEnv(h, map[string]string{"CLAUDE_PROJECT_DIR": r.root})
	if err := os.RemoveAll(filepath.Join(h.home, boardConfigDir)); err != nil {
		t.Fatal(err)
	}
	code, out := h.runEnv(env, hookPayload("SessionStart", "cc-nb", r.root), "hook", "session-start", "--harness", "claude")
	if code != 0 {
		t.Fatalf("%d: %s", code, out)
	}
	mustContain(t, "배너", out, "이 세션: 프로젝트 조정(이 기계에 보드 없음)")
	if row, _ := h.sessionAt(t, r.root, "cc-nb"); relOf(row) != "<nil>" || attOf(row) != "<nil>" {
		t.Fatalf("보드 없는 기계의 행 = rel %s att %s (받는 곳을 안 적었으니 관측도 없다)", relOf(row), attOf(row))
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

func TestCoordinatorBannerTail(t *testing.T) {
	sub := &service.LaunchPlace{Subproject: "board"}
	proj := &service.LaunchPlace{}
	cases := []struct {
		place *service.LaunchPlace
		told  string
		want  string
	}{
		{nil, inboxRegistered, ""},
		{sub, inboxRegistered, " · 이 세션: 서브 프로젝트 board 조정(보드 알림 받음)"},
		{proj, inboxNoBoard, " · 이 세션: 프로젝트 조정(이 기계에 보드 없음)"},
		{proj, inboxRefused, " · 이 세션: 프로젝트 조정(보드 알림 등록 못 함)"},
		{proj, inboxFailed, " · 이 세션: 프로젝트 조정(보드 알림 등록 못 함)"},
		{proj, inboxUnconfirmed, " · 이 세션: 프로젝트 조정(보드 알림 등록 미확인)"},
		{&service.LaunchPlace{Subproject: "Bad Name\n"}, inboxRegistered, ""},
	}
	for _, c := range cases {
		if got := coordinatorBannerTail(c.place, c.told); got != c.want {
			t.Errorf("coordinatorBannerTail(%+v, %s) = %q, 기대 %q", c.place, c.told, got, c.want)
		}
	}
}
