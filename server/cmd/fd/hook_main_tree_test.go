package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// 주 트리 막기(스펙 4.2.5).

// guardFixture 는 묶인 주 저장소(무시 규칙 · 추적 파일 · 링크된 워크트리 · 하위 저장소)와 묶이지 않은 저장소다.
type guardFixture struct {
	main, linked, nested, unbound string
	repos                         []RepoBinding
}

// guardGit 은 dir 에서 git 한 줄을 돌린다(실패하면 시험 실패).
func guardGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@example.invalid"}, args...)...)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

func newGuardFixture(t *testing.T) guardFixture {
	t.Helper()
	f := guardFixture{main: gitRepo(t), unbound: gitRepo(t)}
	write := func(p, s string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(f.main, ".gitignore"), "ignored.txt\n.wt/\n")
	write(filepath.Join(f.main, "tracked.go"), "package x\n")
	guardGit(t, f.main, "add", ".gitignore", "tracked.go")
	guardGit(t, f.main, "commit", "-q", "-m", "base")
	f.linked = filepath.Join(f.main, ".wt", "item-a")
	guardGit(t, f.main, "worktree", "add", "-q", "-b", "item-a", f.linked)
	f.nested = filepath.Join(f.main, "vendor", "sub")
	write(filepath.Join(f.nested, "keep"), "")
	guardGit(t, f.nested, "init", "-q")
	f.repos = []RepoBinding{{CommonDir: filepath.Join(f.main, ".git"), Server: "s", Project: "proj"}}
	return f
}

func TestJudgeMainTreeEdit(t *testing.T) {
	f := newGuardFixture(t)
	cases := []struct {
		name string
		path string
		deny bool
	}{
		{"주 트리의 추적 파일", filepath.Join(f.main, "tracked.go"), true},
		{"주 트리의 새 파일(없는 디렉토리)", filepath.Join(f.main, "new", "dir", "x.go"), true},
		{"무시 파일", filepath.Join(f.main, "ignored.txt"), false},
		{"git 내부", filepath.Join(f.main, ".git", "info", "exclude"), false},
		{"링크된 워크트리", filepath.Join(f.linked, "tracked.go"), false},
		{"주 트리 안 하위 저장소", filepath.Join(f.nested, "keep"), false},
		{"묶이지 않은 저장소", filepath.Join(f.unbound, "a.go"), false},
		{"git 밖", filepath.Join(t.TempDir(), "a.go"), false},
		{"상대경로", "tracked.go", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			v := JudgeMainTreeEdit(context.Background(), f.repos, []string{c.path}, checkIgnored)
			if (v.Deny != "") != c.deny || v.Warn != "" {
				t.Fatalf("판정 %+v - 막기 %v 여야 한다", v, c.deny)
			}
			if c.deny && (!strings.Contains(v.Deny, "fd pick") || !strings.Contains(v.Deny, mainTreeGuardEnv+"=off")) {
				t.Fatalf("막는 글에 pick 명령과 끄는 법이 없다: %q", v.Deny)
			}
		})
	}
	// 여러 경로 중 하나라도 막을 자리면 막는다.
	if v := JudgeMainTreeEdit(context.Background(), f.repos, []string{filepath.Join(f.linked, "a"), filepath.Join(f.main, "b")}, checkIgnored); v.Deny == "" {
		t.Fatal("둘째 경로가 주 트리인데 지났다")
	}
	// 심볼릭 링크로 들어온 주 트리도 막는다.
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(f.main, link); err != nil {
		t.Skipf("심볼릭 링크를 못 만든다: %v", err)
	}
	if v := JudgeMainTreeEdit(context.Background(), f.repos, []string{filepath.Join(link, "tracked.go")}, checkIgnored); v.Deny == "" {
		t.Fatal("링크를 거친 주 트리 편집이 지났다")
	}
}

// 판정이 실패하면 허용하고 알린다(fail-open).
func TestJudgeMainTreeEditFailsOpen(t *testing.T) {
	f := newGuardFixture(t)
	boom := func(context.Context, string, string) (bool, error) { return false, errors.New("git 이 없다") }
	v := JudgeMainTreeEdit(context.Background(), f.repos, []string{filepath.Join(f.main, "tracked.go")}, boom)
	if v.Deny != "" || !strings.Contains(v.Warn, "git 이 없다") {
		t.Fatalf("허용 + 경고여야 한다: %+v", v)
	}
}

// runGuard 는 진입점(run)으로 훅 하나를 돌려 stdout 을 낸다.
func runGuard(t *testing.T, env map[string]string, payload any) string {
	t.Helper()
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if code := run([]string{"hook", "main-tree-guard", "--harness", "claude"}, envOf(env), bytes.NewReader(raw), &out, io.Discard); code != 0 {
		t.Fatalf("종료 코드 %d - 훅은 늘 0 이다", code)
	}
	return out.String()
}

func TestMainTreeGuardHookEndToEnd(t *testing.T) {
	f := newGuardFixture(t)
	state := t.TempDir()
	env := map[string]string{"FD_STATE_DIR": state, "HOME": t.TempDir(), "FD_LOG": "error"}
	edit := map[string]any{"session_id": "cc", "cwd": f.main, "hook_event_name": "PreToolUse", "tool_name": "Edit",
		"tool_input": map[string]any{"file_path": "tracked.go"}}

	if got := runGuard(t, env, edit); got != "" {
		t.Fatalf("묶기가 없으면 아무것도 안 낸다: %q", got)
	}
	writeV2(t, filepath.Join(state, "config.json"), Config{Schema: 2, Servers: []ServerEntry{{Name: "s", URL: "http://127.0.0.1:1"}}, Repos: f.repos})

	got := runGuard(t, env, edit)
	var raw map[string]map[string]string
	if err := json.Unmarshal([]byte(got), &raw); err != nil {
		t.Fatalf("출력이 훅 계약 JSON 이 아니다: %q", got)
	}
	if h := raw["hookSpecificOutput"]; h["hookEventName"] != "PreToolUse" || h["permissionDecision"] != "deny" || !strings.Contains(h["permissionDecisionReason"], "tracked.go") {
		t.Fatalf("주 트리 편집을 막아야 한다: %q", got)
	}

	for name, mut := range map[string]func(e map[string]string, p map[string]any){
		"깃발 off":   func(e map[string]string, _ map[string]any) { e[mainTreeGuardEnv] = "off" },
		"다른 도구":    func(_ map[string]string, p map[string]any) { p["tool_name"] = "Read" },
		"링크된 워크트리": func(_ map[string]string, p map[string]any) { p["cwd"] = f.linked },
		"깨진 설정": func(e map[string]string, _ map[string]any) {
			e["FD_STATE_DIR"] = t.TempDir()
			_ = os.WriteFile(filepath.Join(e["FD_STATE_DIR"], "servers.json"), []byte("{"), 0o600)
		},
	} {
		t.Run(name, func(t *testing.T) {
			e, p := map[string]string{}, map[string]any{}
			for k, v := range env {
				e[k] = v
			}
			for k, v := range edit {
				p[k] = v
			}
			mut(e, p)
			if got := runGuard(t, e, p); got != "" {
				t.Fatalf("지나야 한다: %q", got)
			}
		})
	}
	// 페이로드가 깨져도 0 이고 아무것도 안 낸다.
	var out bytes.Buffer
	if code := run([]string{"hook", "main-tree-guard"}, envOf(env), strings.NewReader("{"), &out, io.Discard); code != 0 || out.Len() != 0 {
		t.Fatalf("깨진 페이로드: 코드 %d 출력 %q", code, out.String())
	}
}
