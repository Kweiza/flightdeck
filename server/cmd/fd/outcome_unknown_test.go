package main

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// 쓰기의 미도달은 둘로 갈린다(Client.Write): 요청이 나가기 전 실패(연결 거절)는 확정 거절이고, 나간 뒤 응답을 잃은 것(요청을 다
// 읽은 서버가 응답 없이 끊음 · 게이트웨이 상태)은 「결과 모름」이다 - 서버가 이미 반영했을 수 있다. 거절 처방 동사는 모두 같은
// 갈래를 타고, 아웃박스 동사는 결과를 몰라도 그대로 쌓는다(같은 키로 재생된다).
func TestWriteSplitsSentFromNotSent(t *testing.T) {
	var cutHits atomic.Int32
	cut := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		cutHits.Add(1)
		conn, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Errorf("hijack: %v", err)
			return
		}
		_ = conn.Close()
	}))
	defer cut.Close()
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusGatewayTimeout)
	}))
	defer gateway.Close()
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

	for _, cmd := range []string{CmdProjectSub, "pick"} {
		if v := JudgeOffline(cmd); v.Mode != OfflineRefuse {
			t.Fatalf("전제가 깨졌다 - %s 는 거절 처방이 아니다(%s)", cmd, v.Mode)
		}
		for _, c := range []struct {
			name, url string
		}{{"응답 없이 끊음", cut.URL}, {"게이트웨이 504", gateway.URL}} {
			cli, _ := client(c.url)
			res, err := cli.Write(ctx, cmd, "/api/v1/x", body)
			if !errors.Is(err, ErrOutcomeUnknown) || !errors.Is(err, ErrUnreachable) || res.Sent || res.Mode != OfflineRefuse ||
				res.Reason != OutcomeUnknownReason(cmd) || !strings.Contains(err.Error(), "결과 모름 — ") {
				t.Fatalf("%s · %s: 결과 모름이어야 한다 - err=%v res=%+v", cmd, c.name, err, res)
			}
		}
		cli, _ := client(deadURL)
		res, err := cli.Write(ctx, cmd, "/api/v1/x", body)
		if errors.Is(err, ErrOutcomeUnknown) || !errors.Is(err, ErrUnreachable) || res.Reason != JudgeOffline(cmd).Reason {
			t.Fatalf("%s · 연결 거절: 보내기 전 실패라 확정 거절이어야 한다 - err=%v res=%+v", cmd, err, res)
		}
	}
	if n := cutHits.Load(); n != 2 {
		t.Fatalf("끊는 서버가 요청을 %d 번 받았다(동사 둘 · 한 번씩) - 요청이 정말 나갔는지가 이 시험의 전제다", n)
	}
	if got := OutcomeUnknownReason(CmdProjectSub); !strings.Contains(got, "결과 모름 — `fd project sub ls --history` 로 확인 뒤 다시") {
		t.Fatalf("서브 프로젝트 쓰기의 결과 모름 사유 %q", got)
	}

	cli, ob := client(cut.URL)
	res, err := cli.Write(ctx, "note", "/api/v1/judgments", map[string]string{"body": "판단"})
	if err != nil || res.Mode != OfflineOutbox {
		t.Fatalf("아웃박스 동사는 결과를 몰라도 쌓아야 한다 - err=%v res=%+v", err, res)
	}
	if pend, err := ob.List(); err != nil || len(pend) != 1 {
		t.Fatalf("아웃박스 %d 건(err=%v) - 1 건이어야 한다", len(pend), err)
	}
}
