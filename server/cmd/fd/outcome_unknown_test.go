package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/mcpsrv"
)

// cutAfter 는 상태 줄과 머리(본문 길이는 실제보다 길게)와 본문 앞부분만 보내고 연결을 끊는 핸들러다 - 상태는 받았는데 본문 읽기가
// 끊기는 꼴을 짓는다. status 가 0 이면 아무것도 안 쓰고 끊는다(요청을 다 읽은 뒤 응답 없이 끊음).
func cutAfter(t *testing.T, status int, head string, hits *atomic.Int32) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		hits.Add(1)
		if status != 0 {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Content-Length", strconv.Itoa(len(head)+4096))
			w.WriteHeader(status)
			_, _ = io.WriteString(w, head)
			w.(http.Flusher).Flush()
		}
		conn, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Errorf("hijack: %v", err)
			return
		}
		_ = conn.Close()
	}
}

// 쓰기의 미도달은 결과로 갈린다(client.do · Client.Write): 요청이 나가기 전 실패(연결 거절)는 확정 거절이다. 상태를 받았으면 상태로
// 판정한다 - 4xx 는 본문 읽기가 끊겨도 서버가 내린 확정 거절이고, 502 · 503 · 504 는 본문이 fd 오류 꼴(code 있음)이면 fd 서버가
// 쓰기 전에 낸 확정 거절, 아니면(게이트웨이 HTML · 빈 본문 · 끊긴 본문) 결과 모름이다. 요청이 나간 뒤 응답 없이 끊긴 것도 결과
// 모름이다 - 서버가 이미 반영했을 수 있다. 거절 처방 동사는 모두 같은 갈래를 타고(처방도 「거절」이 아니라 「결과 모름」), 아웃박스
// 동사는 결과를 몰라도 그대로 쌓는다(같은 키로 재생된다).
func TestWriteSplitsSentFromNotSent(t *testing.T) {
	var hits atomic.Int32
	serve := func(h http.Handler) string {
		s := httptest.NewServer(h)
		t.Cleanup(s.Close)
		return s.URL
	}
	cut := serve(cutAfter(t, 0, "", &hits))
	gateway := serve(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		hits.Add(1)
		w.WriteHeader(http.StatusGatewayTimeout)
	}))
	gatewayHTML := serve(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		hits.Add(1)
		w.Header().Set("Content-Type", "text/html")
		w.WriteHeader(http.StatusGatewayTimeout)
		_, _ = io.WriteString(w, "<html><body><h1>504 Gateway Time-out</h1></body></html>")
	}))
	fdUnavailable := `{"error":{"code":"auth_unavailable","message":"인증 원장을 못 읽었다","request_id":"r-1"}}`
	fd503 := serve(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = io.WriteString(w, fdUnavailable)
	}))
	cut503 := serve(cutAfter(t, http.StatusServiceUnavailable, fdUnavailable[:30], &hits))
	cut403 := serve(cutAfter(t, http.StatusForbidden, `{"error":{"code":"forbidden","mess`, &hits))
	dead := httptest.NewServer(http.NotFoundHandler())
	deadURL := dead.URL
	dead.Close()

	client := func(url string) (*Client, *Outbox) {
		ob := newOutboxAt(t.TempDir())
		return &Client{URL: url, HTTP: &http.Client{Timeout: 5 * time.Second}, Outbox: ob, Log: quietLogger(),
			Now: func() time.Time { return time.Now().UTC() }}, ob
	}
	ctx := context.Background()
	body := map[string]string{"op": "set"}
	const path = "/api/v1/x"

	for _, cmd := range []string{CmdProjectSub, "pick"} {
		if v := JudgeOffline(cmd); v.Mode != OfflineRefuse {
			t.Fatalf("전제가 깨졌다 - %s 는 거절 처방이 아니다(%s)", cmd, v.Mode)
		}
		for _, c := range []struct{ name, url string }{
			{"응답 없이 끊음", cut}, {"게이트웨이 504 빈 본문", gateway}, {"게이트웨이 504 HTML", gatewayHTML}, {"503 본문 끊김", cut503},
		} {
			cli, _ := client(c.url)
			res, err := cli.Write(ctx, cmd, path, body)
			if !errors.Is(err, ErrOutcomeUnknown) || !errors.Is(err, ErrUnreachable) || res.Sent || res.Mode != OfflineUnknown ||
				res.Reason != OutcomeUnknownReason(cmd, path, nil) || !strings.Contains(err.Error(), "결과 모름 — ") {
				t.Fatalf("%s · %s: 결과 모름이어야 한다 - err=%v res=%+v", cmd, c.name, err, res)
			}
		}
		for _, c := range []struct{ name, url string }{{"연결 거절", deadURL}, {"fd 꼴 503 auth_unavailable", fd503}} {
			cli, _ := client(c.url)
			res, err := cli.Write(ctx, cmd, path, body)
			if errors.Is(err, ErrOutcomeUnknown) || !errors.Is(err, ErrUnreachable) || res.Mode != OfflineRefuse ||
				res.Reason != JudgeOffline(cmd).Reason {
				t.Fatalf("%s · %s: 확정 거절이어야 한다 - err=%v res=%+v", cmd, c.name, err, res)
			}
		}
		cli, _ := client(cut403)
		_, err := cli.Write(ctx, cmd, path, body)
		var ae *APIError
		if !errors.As(err, &ae) || ae.Status != http.StatusForbidden || Unreachable(err, 0) || errors.Is(err, ErrOutcomeUnknown) {
			t.Fatalf("%s · 403 뒤 본문 끊김: 상태를 받았으니 확정 거절(403)이어야 한다 - err=%v", cmd, err)
		}
	}
	// 연결 거절을 뺀 서버 여섯이 동사 둘에서 한 번씩 받았다 - 요청이 정말 나갔는지가 이 시험의 전제다.
	if n := hits.Load(); n != 12 {
		t.Fatalf("서버들이 요청을 %d 번 받았다(12 여야 한다)", n)
	}

	cli, ob := client(cut)
	res, err := cli.Write(ctx, "note", "/api/v1/judgments", map[string]string{"body": "판단"})
	if err != nil || res.Mode != OfflineOutbox {
		t.Fatalf("아웃박스 동사는 결과를 몰라도 쌓아야 한다 - err=%v res=%+v", err, res)
	}
	if pend, err := ob.List(); err != nil || len(pend) != 1 {
		t.Fatalf("아웃박스 %d 건(err=%v) - 1 건이어야 한다", len(pend), err)
	}
}

// 결과 모름 문구는 한 자리(FailureLine → mcpsrv.OutcomeUnknownLine)에서 난다: CLI 의 실패 줄도 MCP 의 열화 렌더도 「못 했다」 ·
// 「하지 않았다」 · 「미도달」 머리 없이 결과 모름 줄 하나다. 서브 프로젝트의 확인 안내는 쓰기 대상 프로젝트를 --project 로 집는다.
func TestOutcomeUnknownSaysOnlyThatTheOutcomeIsUnknown(t *testing.T) {
	path := subprojectsPath("my proj's")
	if got, want := subprojectsTarget(path), "my proj's"; got != want {
		t.Fatalf("subprojectsTarget(%q)=%q, want %q", path, got, want)
	}
	reason := OutcomeUnknownReason(CmdProjectSub, path, nil)
	if !strings.Contains(reason, "결과 모름 — `fd project sub ls --history --project 'my proj'\\''s'` 로 확인 뒤 다시") {
		t.Fatalf("서브 프로젝트 쓰기의 결과 모름 사유 %q - 대상 프로젝트를 --project 로 집어야 한다", reason)
	}
	if got := OutcomeUnknownReason("pick", "/api/v1/items/x/claim", nil); !strings.Contains(got, "결과 모름 — `fd status` 로 확인 뒤 다시") {
		t.Fatalf("선점의 결과 모름 사유 %q", got)
	}

	unknown := &OutcomeUnknownError{Cmd: "pick", Reason: OutcomeUnknownReason("pick", "/api/v1/items/x/claim", nil)}
	line := FailureLine("선점하지 못했다", fmt.Errorf("감쌈: %w", unknown), nil)
	if line != mcpsrv.OutcomeUnknownLine("pick", unknown.Reason) {
		t.Fatalf("CLI 결과 모름 줄 %q - MCP 와 같은 한 자리의 글이어야 한다", line)
	}
	mcp := mcpsrv.RenderDegraded(degraded("pick", WriteResult{Mode: OfflineUnknown, Reason: unknown.Reason}, "⚠ 조정 서버 미도달(x)"))
	if mcp != line {
		t.Fatalf("MCP 결과 모름 렌더 %q - CLI 줄 %q 와 같아야 한다", mcp, line)
	}
	for _, s := range []string{line, mcp, degraded("pick", WriteResult{Mode: OfflineUnknown, Reason: unknown.Reason}, "").Error()} {
		if !strings.Contains(s, "결과 모름 — ") || strings.Contains(s, "못했다") || strings.Contains(s, "하지 않았다") ||
			strings.Contains(s, "미도달") {
			t.Fatalf("결과 모름 줄에 다른 머리가 붙었다: %q", s)
		}
	}
	if got := FailureLine("선점하지 못했다", fmt.Errorf("%w: http://x: EOF", ErrOutcomeUnknown), nil); strings.Contains(got, "못했다") {
		t.Fatalf("쓰기 길 밖의 결과 모름에 「못 했다」가 붙었다: %q", got)
	}
	plain := errors.New("서버가 409 로 거절했다")
	if got := FailureLine("선점하지 못했다", plain, nil); got != "선점하지 못했다: 서버가 409 로 거절했다" {
		t.Fatalf("확정 거절 줄 %q", got)
	}
	if got := FailureLine("담당자를 못 바꿨다", plain, func(error) string { return "상세" }); got != "담당자를 못 바꿨다: 상세" {
		t.Fatalf("상세를 편 확정 거절 줄 %q", got)
	}
}
