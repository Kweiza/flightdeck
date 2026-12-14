package mcpsrv

import (
	"context"
	"testing"

	"github.com/kweiza/flightdeck/internal/service"
)

// newServerOwnCC 는 정체가 온전한 서버다(대화 비콘 읽기 없음 - WithConversation 을 안 준다).
func newServerOwnCC(t *testing.T, cc string) *Server {
	t.Helper()
	svc, _ := newSvc(t)
	repo := newRepo(t)
	envs := fullEnv(repo)
	envs[EnvSessionID] = cc
	return New(svc, discard(),
		WithEnv(env(envs)),
		WithCwd(repo, nil),
		WithHostname("testhost", nil),
	)
}

// ─────────────────────────────────────────────────────────────────────────────
// 대화를 따라가지 않을 때 ensureSession 이 여는 카드
// ─────────────────────────────────────────────────────────────────────────────

// callBoardOnce 는 도구를 한 번 부른다 — ensureSession 은 게을러서(mcpsrv.go:473 주석)
// 도구를 한 번도 안 부르면 세션 행도 안 생긴다. board 를 고른 이유는 세션 귀속을
// 요구하지 않는 도구 중 하나라 전제(성공)를 세우기 쉬워서다.
func callBoardOnce(t *testing.T, s *Server) {
	t.Helper()
	frames := serve(t, s, call("board", map[string]any{}))
	if len(frames) != 1 {
		t.Fatalf("board 응답이 %d개다, 1개여야 한다", len(frames))
	}
	if body, isErr := toolText(t, frames[0]); isErr {
		t.Fatalf("board 호출이 실패했다:\n%s", body)
	}
}

// lastOpenSessionCC 는 ensureSession 이 실제로 어떤 cc 로 카드를 열었는지 서비스에서
// 직접 확인한다. 응답 문자열을 파싱해서 대조하지 않는다 — 그 문자열을 만드는 경로가
// 바로 이 시험이 대조하려는 대상이면 순환이 된다(drift_test.go 의
// TestBoardShowsCCDriftInTheResponse 가 같은 이유로 svc 를 직접 친다).
//
// s.be 는 이 파일의 헬퍼가 실제 *service.Service 를 꽂아 만든 것이므로 캐스팅이 안전하다.
func lastOpenSessionCC(t *testing.T, s *Server) string {
	t.Helper()
	svc, ok := s.be.(*service.Service)
	if !ok {
		t.Fatalf("백엔드가 *service.Service 가 아니다: %T", s.be)
	}
	s.mu.Lock()
	sessionID := s.sessionID
	s.mu.Unlock()
	if sessionID == "" {
		t.Fatal("세션이 아직 안 열렸다 — callBoardOnce 를 먼저 불러야 한다")
	}
	view, err := svc.Board(context.Background(), s.id.ProjectID, service.BoardOptions{})
	if err != nil {
		t.Fatalf("보드 조회 실패: %v", err)
	}
	for _, c := range view.Sessions {
		if c.View.Session.ID == sessionID {
			return c.View.Session.CCSessionID
		}
	}
	t.Fatalf("세션 %q 이 보드에 없다", sessionID)
	return ""
}

// ★ 대화를 읽을 통로가 없으면 자기 env cc 로 연다. 새 실패 모드를 만들지 않는다.
func TestEnsureSessionFallsBackToItsOwnCC(t *testing.T) {
	s := newServerOwnCC(t, "cc-own")
	callBoardOnce(t, s)
	if got := lastOpenSessionCC(t, s); got != "cc-own" {
		t.Fatalf("폴백이 %q 로 열었다, %q 여야 한다", got, "cc-own")
	}
}
