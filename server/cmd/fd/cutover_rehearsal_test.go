package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/model"
)

// TestCutoverRehearsalReplaysTheOldWriteExactlyOnce 는 README 「계정 단계로 옮기기」의 실패 리허설이다.
//
// 다시 열지 않은 세션(공용 토큰으로 도는 옛 MCP)이 서버가 내려간 사이 판단 한 건을 쌓는다. 서버가 accounts 로 다시 뜨면 그 줄의
// 재생은 401 이고, 줄은 횟수 · 격리 없이 남아 fd doctor 가 센다 - 전환은 여기서 멈춘다(아웃박스 0 이 아니다). 명시적
// FD_AUTH=transition 으로 되돌리면 같은 공용 토큰의 다음 재생이 그 줄을 보낸다. 재생을 두 번 돌려도 원장의 판단은 한 건이다
// (같은 주체 · 같은 멱등 키).
func TestCutoverRehearsalReplaysTheOldWriteExactlyOnce(t *testing.T) {
	withTimeBudget(t, degradeBudget)
	const shared = "shared-token-for-the-cutover-rehearsal"
	h := newHarnessAuth(t, shared)
	old := map[string]string{}
	for k, v := range h.env {
		old[k] = v
	}
	old["FD_TOKEN"] = shared
	run := func(what string, args ...string) string {
		t.Helper()
		code, out := h.runEnv(old, "", args...)
		if code != 0 {
			t.Fatalf("%s 가 실패했다(%d): %s", what, code, out)
		}
		return out
	}
	decisions := func() int { return len(h.judgments(model.JudgmentDecision)) }

	run("세션 열기", "open")
	h.down()
	mustContain(t, "내려간 사이의 note", run("내려간 사이의 note", "note", "--kind", "decision", "--body", "옛 세션이 남긴 판단"), "아웃박스에 쌓았다")

	h.mode = auth.ModeAccounts
	h.up()
	for i := 0; i < maxReplayTries+1; i++ {
		h.runEnv(old, "", "status") // 재생은 401 이다 - status 의 종료코드는 이 시험의 축이 아니다
	}
	if n := decisions(); n != 0 {
		t.Fatalf("accounts 서버가 공용 토큰의 줄을 받았다(판단 %d건)", n)
	}
	mustContain(t, "좁힌 뒤 doctor", run("좁힌 뒤 doctor", "doctor"), "아웃박스 대기 1건")
	if rej, err := newOutbox(envOf(old), h.home).Rejected(); err != nil || len(rej) != 0 {
		t.Fatalf("401 로 남아야 할 줄이 격리됐다: %d건 (err=%v)", len(rej), err)
	}

	// 되돌린 서버는 첫 재생을 **기록한 뒤 응답만 잃는다**(연결이 응답 전에 끊긴다 - 프록시 · 망). 줄은 아웃박스에 남고, 다음 재생이
	// 같은 멱등 키로 다시 보낸다 - 원장의 판단은 한 건이어야 한다. 첫 재생이 성공해 둘째가 빈 큐를 보는 길만 재면 멱등 처리를 빼도
	// 초록이다.
	h.down()
	h.mode = auth.ModeTransition
	lost := 0
	h.wrap = func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if lost == 0 && r.Method == http.MethodPost && strings.Contains(r.URL.Path, "judgment") {
				lost++
				next.ServeHTTP(httptest.NewRecorder(), r) // 서버는 기록한다
				if hj, ok := w.(http.Hijacker); ok {
					if c, _, err := hj.Hijack(); err == nil {
						_ = c.Close() // 응답 없이 끊는다
						return
					}
				}
				t.Fatal("응답을 잃게 할 수 없다(Hijacker 아님)")
			}
			next.ServeHTTP(w, r)
		})
	}
	h.up()
	h.runEnv(old, "", "status") // 첫 재생 - 기록됐지만 응답을 잃었다(status 의 종료코드는 이 시험의 축이 아니다)
	if lost != 1 || decisions() != 1 {
		t.Fatalf("응답만 잃는 길이 안 났다: 잃은 응답 %d · 판단 %d건 (1 · 1)", lost, decisions())
	}
	if out := run("응답을 잃은 뒤 doctor", "doctor"); !strings.Contains(out, "아웃박스 대기 1건") {
		t.Fatalf("응답을 잃은 줄이 아웃박스에 안 남았다:\n%s", out)
	}
	run("되돌린 뒤 둘째 재생", "status")
	run("되돌린 뒤 셋째 재생", "status")
	if n := decisions(); n != 1 {
		t.Fatalf("되돌린 뒤 판단이 %d건이다 - 응답을 잃고 다시 보낸 줄도 원장에는 정확히 한 건이어야 한다", n)
	}
	if out := run("되돌린 뒤 doctor", "doctor"); !strings.Contains(out, "아웃박스 대기 0건") {
		t.Fatalf("되돌린 뒤에도 아웃박스가 남았다:\n%s", out)
	}
}
