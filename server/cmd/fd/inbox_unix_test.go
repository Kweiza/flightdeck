//go:build unix

package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/store"
)

// 받는 곳(보드 알림의 배달 주소)을 훅이 이 기기의 상태 폴더에 적는다(inbox.go 「로컬 받는 곳」): <상태>/sessions/<서버 이름>/<cc>.json.
// 원장에는 아무것도 안 적는다(0.104 에서 원장의 받는 곳을 걷었다). 받는 곳은 소켓 객체를 재야 적히므로 유닉스 몫이다(agentSupported).

// retiredBoardDir 는 옛 로컬 보드의 설정 폴더다(홈 아래). 0.103 까지는 이 폴더가 없으면 받는 곳을 안 적었다 - 지금은 아무 뜻이 없다.
const retiredBoardDir = ".config/flightdeck-board"

// nameServer 는 이 기기 설정에 시험 서버를 이름 있는 항목(agentTestServer)으로 둔다. 훅은 서버 이름으로 받는 곳 폴더를 고르므로 이름이
// 없으면 받는 곳을 건너뛴다. FD_URL 이 주소를 덮어도 이름은 그대로다.
func (h *harness) nameServer() {
	h.t.Helper()
	if err := SaveConfig(filepath.Join(h.state, "config.json"), Config{Servers: []ServerEntry{{Name: agentTestServer, URL: h.srv.URL}}}); err != nil {
		h.t.Fatal(err)
	}
}

// receivers 는 이 기기의 로컬 받는 곳 파일이다(cc → 등록 · 끝 표지). 훅과 같은 상태 폴더 규칙(agentRoot)으로 찾는다.
func (h *harness) receivers() map[string]sessionReg {
	h.t.Helper()
	return newRegRig(h.t, agentRoot(envOf(h.env), h.home)).regs()
}

// receiver 는 cc 의 로컬 받는 곳 파일이다(없으면 ok 가 거짓).
func (h *harness) receiver(cc string) (sessionReg, bool) {
	h.t.Helper()
	r, ok := h.receivers()[cc]
	return r, ok
}

// rowAt 은 3중키(기계 · 워크트리 · cc)의 원장 세션 행이다.
func (h *harness) rowAt(t *testing.T, worktree, cc string) model.Session {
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
	return sess
}

// regLine 은 받는 곳 파일 하나를 실패 문구로 옮긴다.
func regLine(r sessionReg, ok bool) string {
	if !ok {
		return "<없음>"
	}
	return fmt.Sprintf("{세션 %s · 워크트리 %s · 관측 %v · rel %s · att %s · 소켓 %q · 끝 %v}",
		r.FdSession, r.Worktree, r.LaunchObserved, relOf(r.LaunchRel), attOf(r.Attended), r.Socket, r.ended())
}

// wantReceiver 는 cc 의 로컬 받는 곳이 세션 행 row 에 묶이고, 소켓 s(경로와 그 소켓 객체)와 이 프로세스가 잰 관측(띄운 자리 rel ·
// 사람이 연 세션인가 att - relOf · attOf 꼴)을 한 기록에 싣는지 잰다. 관측 실패도 잰 것이라(LaunchObserved) 명시적 「모른다」다.
func (h *harness) wantReceiver(t *testing.T, step, cc string, row model.Session, rel, att string, s *fakeSock) {
	t.Helper()
	r, ok := h.receiver(cc)
	id, idOK := sockIDAt(s.path)
	if !idOK {
		t.Fatalf("%s: 전제가 깨졌다 - 소켓 객체를 못 잰다(%s)", step, s.path)
	}
	if !ok || r.ended() || r.FdSession != row.ID || r.Worktree != row.Worktree || !r.LaunchObserved || relOf(r.LaunchRel) != rel ||
		attOf(r.Attended) != att || r.Socket != s.path || r.SockID == nil || *r.SockID != id {
		t.Fatalf("%s: %s 의 받는 곳 = %s, {세션 %s · 워크트리 %s · 관측 true · rel %s · att %s · 소켓 %q(그 객체)} 여야 한다",
			step, cc, regLine(r, ok), row.ID, row.Worktree, rel, att, s.path)
	}
}

// filesContaining 은 dir 아래 정규 파일 가운데 needle 이 든 첫 파일의 상대 경로다(없으면 빈 글).
func filesContaining(t *testing.T, dir, needle string) string {
	t.Helper()
	hit := ""
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || hit != "" || !d.Type().IsRegular() {
			return err
		}
		b, rerr := os.ReadFile(p)
		if rerr != nil {
			return rerr
		}
		if bytes.Contains(b, []byte(needle)) {
			hit, _ = filepath.Rel(dir, p)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("%s 훑기 실패: %v", dir, err)
	}
	return hit
}

// 세션 시작이 로컬 받는 곳 파일에 소켓(경로 · 객체)과 짐작한 모드를 적고, 프롬프트가 페이로드의 모드로 고친다. 이어지는 SessionStart
// (clear)는 그 모드를 짐작으로 덮지 않는다. 메시징 토큰은 로컬 파일 · 원장 어디에도 없고, 훅은 옛 원장 받는 곳 경로(…/inbox)로 아무
// 요청도 안 보낸다 - 소켓 경로도 원장에 없다.
func TestHooksPutTheReceiverIntoTheLocalFile(t *testing.T) {
	h := newHarness(t)
	h.nameServer()
	px := newHookProxy(t, h)
	s := newFakeSock(t, filepath.Join(shortDir(t), "c.sock"))
	id, _ := sockIDAt(s.path)
	env := inboxEnv(h, map[string]string{EnvMessagingSocket: s.path, "FD_URL": px.srv.URL})
	const cc = "cc-session-uuid-1"

	startup := `{"session_id":"` + cc + `","cwd":"/tmp","hook_event_name":"SessionStart","source":"startup"}`
	if code, out := h.runEnv(env, startup, "hook", "session-start", "--harness", "claude"); code != 0 {
		t.Fatalf("session-start 종료코드 %d: %s", code, out)
	}
	regs := h.receivers()
	first, ok := regs[cc]
	if len(regs) != 1 || !ok || first.Socket != s.path || first.SockID == nil || *first.SockID != id || first.Mode != "default" {
		t.Fatalf("세션 시작 뒤 받는 곳 = %+v, %s 하나(소켓 · 그 객체 · default)여야 한다", regs, cc)
	}
	sess, err := h.st.GetSession(context.Background(), first.FdSession)
	if err != nil || sess.CCSessionID != cc {
		t.Fatalf("받는 곳의 원장 세션 %q = %+v (%v), %s 의 세션 행이어야 한다", first.FdSession, sess, err, cc)
	}

	prompt := `{"session_id":"` + cc + `","cwd":"/tmp","hook_event_name":"UserPromptSubmit","prompt":"x","permission_mode":"bypassPermissions"}`
	if code, out := h.runEnv(env, prompt, "hook", "user-prompt", "--harness", "claude"); code != 0 {
		t.Fatalf("user-prompt 종료코드 %d: %s", code, out)
	}
	if r, ok := h.receiver(cc); !ok || r.Mode != "bypassPermissions" || r.Socket != s.path || r.FdSession != first.FdSession {
		t.Fatalf("프롬프트 뒤 받는 곳 = %+v, 같은 세션 · 소켓에 모드가 bypassPermissions 로 고쳐져야 한다", r)
	}
	// 이어지는 SessionStart(clear · compact …)는 프롬프트가 고친 모드를 설정 파일 짐작(default)으로 덮지 않는다.
	if code, out := h.runEnv(env, sessionStartPayload(cc, "/tmp"), "hook", "session-start", "--harness", "claude"); code != 0 {
		t.Fatalf("session-start(clear) 종료코드 %d: %s", code, out)
	}
	if r, ok := h.receiver(cc); !ok || r.Mode != "bypassPermissions" || r.Socket != s.path || r.FdSession != first.FdSession {
		t.Fatalf("clear 뒤 받는 곳 = %+v, 같은 세션 · 소켓이고 모드가 bypassPermissions 로 남아야 한다(짐작으로 덮지도 · 비우지도 않는다)", r)
	}

	// 토큰은 읽지도 적지도 보내지도 않는다: 이 기기 상태 폴더의 어느 파일에도, 원장의 어느 표 어느 행에도 그 글자가 없다.
	if f := filesContaining(t, h.state, inboxTestToken); f != "" {
		t.Fatalf("상태 폴더의 %s 에 메시징 토큰이 들어갔다", f)
	}
	if table := h.ledgerTableContaining(inboxTestToken); table != "" {
		t.Fatalf("원장 표 %s 에 메시징 토큰이 들어갔다", table)
	}
	// 받는 곳은 이 기기 파일뿐이다: 훅은 옛 원장 받는 곳 경로로 아무것도 안 보내고, 소켓 경로는 원장 어디에도 없다.
	if n := px.retired.Load(); n != 0 {
		t.Fatalf("훅이 옛 원장 받는 곳 경로(/api/v1/sessions/{id}/inbox)로 %d 번 보냈다", n)
	}
	if table := h.ledgerTableContaining(s.path); table != "" {
		t.Fatalf("원장 표 %s 에 받는 곳 소켓이 들어갔다 - 받는 곳은 이 기기 파일뿐이어야 한다", table)
	}
}

// 사람이 안 연 세션(-p · SDK 작업자), 소켓이 없는 세션, Claude Code 가 아닌 하네스는 로컬 받는 곳을 적지 않는다. codex · 미상은 부모
// Claude Code 의 소켓 · ATTENDED 를 물려받은 환경 그대로 돈다(inbox.go 머리말). 대조(조정 세션)는 적는다. 옛 보드 설정 폴더가 남아
// 있든 없든 결과가 같다.
func TestHooksSkipTheReceiverWhenNobodyCanBeTold(t *testing.T) {
	for _, board := range []bool{true, false} {
		where := map[bool]string{true: "보드 설정 폴더 남음", false: "보드 설정 폴더 없음"}[board]
		for _, tc := range []struct {
			name    string
			extra   map[string]string
			harness string
			want    bool
		}{
			{"조정 세션(대조)", nil, "claude", true},
			{"작업자", map[string]string{"CLAUDE_CODE_SESSION_ATTENDED": "0"}, "claude", false},
			{"소켓 없음", map[string]string{EnvMessagingSocket: ""}, "claude", false},
			{"codex 가 물려받은 소켓", nil, "codex", false},
			{"하네스 미상", nil, "", false},
		} {
			t.Run(tc.name+" · "+where, func(t *testing.T) {
				h := newHarness(t)
				h.nameServer()
				s := newFakeSock(t, filepath.Join(shortDir(t), "c.sock"))
				extra := map[string]string{EnvMessagingSocket: s.path}
				for k, v := range tc.extra {
					extra[k] = v
				}
				env := inboxEnv(h, extra)
				if board {
					if err := os.MkdirAll(filepath.Join(h.home, retiredBoardDir), 0o700); err != nil {
						t.Fatal(err)
					}
				}
				args := []string{"hook", "session-start"}
				if tc.harness != "" {
					args = append(args, "--harness", tc.harness)
				}
				if code, out := h.runEnv(env, sessionStartPayload("cc-session-uuid-1", "/tmp"), args...); code != 0 {
					t.Fatalf("종료코드 %d: %s", code, out)
				}
				if r, ok := h.receiver("cc-session-uuid-1"); ok != tc.want || ok && r.Socket != s.path {
					t.Fatalf("받는 곳 = %s, 적힘 %v 여야 한다", regLine(r, ok), tc.want)
				}
			})
		}
	}
}
