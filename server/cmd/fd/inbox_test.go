package main

import (
	"os"
	"path/filepath"
	"testing"
)

// 받는 곳(보드 알림의 배달 주소)은 훅이 이 기기의 상태 폴더에 적는다(inbox.go 「로컬 받는 곳」) - 훅이 그 파일을 적는 시험은 소켓
// 객체가 있어야 해서 유닉스 몫이다(inbox_unix_test.go). 여기는 플랫폼과 무관한 것: 조정 세션 훅 환경과 권한 모드 짐작.

const inboxTestToken = "tok-must-never-leave-the-session"

// inboxEnv 는 사람이 연 claude 세션(조정 세션 - 받는 소켓이 있다)의 훅 환경이다. 소켓 기본값은 실재하지 않는 경로다: 받는 곳 등록까지
// 보려면 실제 소켓(newFakeSock)을 extra 로 주고 설정에 서버 이름을 둔다(nameServer). extra 의 빈 값은 그 변수를 지운다.
//
// ★ 보드 설정 폴더(~/.config/flightdeck-board)는 만들지 않는다 - 0.104 부터 받는 곳 등록은 그 폴더와 무관하다.
func inboxEnv(h *harness, extra map[string]string) map[string]string {
	h.t.Helper()
	e := map[string]string{}
	for k, v := range h.env {
		e[k] = v
	}
	e["CLAUDE_CODE_SESSION_ATTENDED"] = "1"
	e[EnvMessagingSocket] = "/tmp/fd-inbox-test/claude-1.sock"
	e["CLAUDE_CODE_MESSAGING_TOKEN"] = inboxTestToken
	e["CLAUDE_PROJECT_DIR"] = filepath.Join(h.home, "proj")
	for k, v := range extra {
		if v == "" {
			delete(e, k)
		} else {
			e[k] = v
		}
	}
	return e
}

func TestModeFromArgsAndSettings(t *testing.T) {
	for args, want := range map[string]string{
		"claude --dangerously-skip-permissions":                           "bypassPermissions",
		"claude --permission-mode plan":                                   "plan",
		"claude --permission-mode=acceptEdits -c":                         "acceptEdits",
		"claude --resume abc":                                             "",
		"claude --permission-mode default --dangerously-skip-permissions": "bypassPermissions",
		"claude --permission-mode":                                        "",
	} {
		if got := modeFromArgs(args); got != want {
			t.Errorf("modeFromArgs(%q) = %q, 기대 %q", args, got, want)
		}
	}
	files := map[string]string{
		"/p/.claude/settings.json": `{"permissions":{"defaultMode":"acceptEdits"}}`,
		"/h/.claude/settings.json": `{"permissions":{"defaultMode":"bypassPermissions"}}`,
	}
	read := func(p string) ([]byte, error) {
		if v, ok := files[p]; ok {
			return []byte(v), nil
		}
		return nil, os.ErrNotExist
	}
	if got := modeFromSettings(read, "/p", "/h"); got != "acceptEdits" {
		t.Errorf("프로젝트 설정이 이겨야 한다: %q", got)
	}
	if got := modeFromSettings(read, "/q", "/h"); got != "bypassPermissions" {
		t.Errorf("사용자 설정으로 떨어져야 한다: %q", got)
	}
	if got := modeFromSettings(read, "/q", "/nohome"); got != "default" {
		t.Errorf("설정이 없으면 default: %q", got)
	}
}
