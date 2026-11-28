package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestOutboxBindingIsAnOriginAndAFingerprint 는 묶음이 출처를 정규화하고 토큰 원값을 남기지 않는다는 것이다.
func TestOutboxBindingIsAnOriginAndAFingerprint(t *testing.T) {
	tokA, tokB := strings.Repeat("a", 32), strings.Repeat("b", 32)
	s1, p1 := OutboxBinding("HTTPS://FD.example.internal/", tokA)
	s2, p2 := OutboxBinding("https://fd.example.internal:443", " "+tokA+" ")
	if s1 != "https://fd.example.internal:443" || s1 != s2 || p1 != p2 {
		t.Fatalf("같은 자격증명이 다른 묶음을 낸다: %q %q · %q %q", s1, s2, p1, p2)
	}
	if strings.Contains(p1, tokA) || !strings.HasPrefix(p1, "sha256:") {
		t.Fatalf("주체 칸이 지문이 아니다: %q", p1)
	}
	if _, pb := OutboxBinding(s1, tokB); pb == p1 {
		t.Fatal("다른 토큰이 같은 주체 지문을 낸다")
	}
	if _, pn := OutboxBinding(s1, ""); pn != "none" {
		t.Fatalf("토큰 없는 주체가 none 이 아니다: %q", pn)
	}
}

// TestJudgeReplayBinding 은 순수 판정표다.
func TestJudgeReplayBinding(t *testing.T) {
	srv, pa := OutboxBinding("https://fd.example.internal:7420", strings.Repeat("a", 32))
	_, pb := OutboxBinding(srv, strings.Repeat("b", 32))
	for _, c := range []struct {
		name        string
		e           OutboxEntry
		server, who string
		ok          bool
		want        string
	}{
		{"옛 줄", OutboxEntry{Key: "k"}, srv, pb, true, ""},
		{"같음", OutboxEntry{Key: "k", Server: srv, Principal: pa}, srv, pa, true, ""},
		{"토큰 다름", OutboxEntry{Key: "k", Server: srv, Principal: pa}, srv, pb, false, "토큰(주체) 가"},
		{"서버 다름", OutboxEntry{Key: "k", Server: srv, Principal: pa}, "https://other.example.internal:7420", pa, false, "서버 가"},
		{"둘 다 다름", OutboxEntry{Key: "k", Server: srv, Principal: pa}, "https://other.example.internal:7420", pb, false, "서버와 토큰(주체)"},
	} {
		ok, why := JudgeReplayBinding(c.e, c.server, c.who)
		if ok != c.ok || (c.want != "" && !strings.Contains(why, c.want)) {
			t.Errorf("%s: ok=%v why=%q", c.name, ok, why)
		}
		if !ok && !strings.Contains(why, entryFileName(c.e.Key)) {
			t.Errorf("%s: 사유가 고칠 파일을 안 짚는다: %q", c.name, why)
		}
	}
	if v := JudgeReplayFailure(&ReplayBindingMismatch{Reason: "r"}, maxReplayTries); v.Permanent || v.Counts || v.Reason != "r" {
		t.Fatalf("자격증명 불일치가 영구 · 횟수로 접힌다: %+v", v)
	}
}

// bindingClient 는 원격 https 서버(전송 거절이 없는 자리)에 token 으로 붙는 클라이언트다. 망 대신 rt 가 받는다.
func bindingClient(t *testing.T, h *harness, token string, rt *recordingTransport) *Client {
	t.Helper()
	env := map[string]string{}
	for k, v := range h.env {
		env[k] = v
	}
	env["FD_URL"], env["FD_TOKEN"] = "https://fd.example.internal:7420", token
	cli := newClient(ResolveStateDir(envOf(env), ""), envOf(env), h.home, quietLogger())
	cli.HTTP.Transport = rt
	return cli
}

// TestReplayHoldsEntriesQueuedUnderAnotherCredential 는 고침 1 의 항목 2 다: 토큰 A 로 쌓인 판단을 토큰 B 로 바꾼 뒤 재생해도
// 보내지 않는다(서버의 멱등 키는 주체마다 따로라, A 로 커밋되고 응답만 잃은 줄을 B 로 보내면 작성자 B 인 판단이 한 건 더 남는다).
// 큐에 남고 시도 횟수를 안 먹고 사유가 결과에 실리며, A 로 되돌리면 나간다. 고치기 전에는 B 의 재생이 그 줄을 B 로 보냈다.
func TestReplayHoldsEntriesQueuedUnderAnotherCredential(t *testing.T) {
	h := newHarness(t)
	tokA, tokB := strings.Repeat("a", 32), strings.Repeat("b", 32)
	rtA := &recordingTransport{}
	a := bindingClient(t, h, tokA, rtA)
	server, principal := OutboxBinding(a.URL, a.Token)
	body, _ := json.Marshal(map[string]any{"project": "p", "kind": "decision", "title": "t", "body": "b"})
	if err := a.Outbox.Append(OutboxEntry{Key: "s:1", At: time.Now().UTC(), Path: "/api/v1/judgments", Body: json.RawMessage(body),
		Server: server, Principal: principal}); err != nil {
		t.Fatal(err)
	}

	rtB := &recordingTransport{}
	b := bindingClient(t, h, tokB, rtB)
	var last ReplayResult
	for i := 0; i < maxReplayTries+1; i++ {
		last = b.Flush(context.Background())
	}
	if len(rtB.seen) != 0 {
		t.Fatalf("다른 자격증명으로 쌓인 줄을 B 로 %d번 보냈다", len(rtB.seen))
	}
	pending, err := b.Outbox.List()
	if err != nil {
		t.Fatal(err)
	}
	rejected, _ := b.Outbox.Rejected()
	if len(pending) != 1 || pending[0].Tries != 0 || len(rejected) != 0 {
		t.Fatalf("멈춘 줄이 큐에서 바뀌었다: 남은 %v · 격리 %d", pending, len(rejected))
	}
	if last.Remaining != 1 || !strings.Contains(last.Detail, "자동 재생하지 않는다") {
		t.Fatalf("재생 결과가 멈춘 까닭을 안 말한다: %+v", last)
	}

	if res := a.Flush(context.Background()); res.Remaining != 0 || len(rtA.seen) != 1 {
		t.Fatalf("쌓은 자격증명으로 되돌렸는데 안 나갔다: %+v · 요청 %d", res, len(rtA.seen))
	}
}

// TestReplaySendsLegacyUnboundEntries 는 묶음 칸이 생기기 전에 쌓인 줄이 지금 자격증명으로 나간다는 호환이다.
func TestReplaySendsLegacyUnboundEntries(t *testing.T) {
	h := newHarness(t)
	rt := &recordingTransport{}
	cli := bindingClient(t, h, strings.Repeat("b", 32), rt)
	if err := cli.Outbox.Append(OutboxEntry{Key: "s:1", At: time.Now().UTC(), Path: "/api/v1/judgments", Body: json.RawMessage(`{"title":"t"}`)}); err != nil {
		t.Fatal(err)
	}
	if res := cli.Flush(context.Background()); res.Remaining != 0 || len(rt.seen) != 1 {
		t.Fatalf("옛 줄이 안 나갔다: %+v · 요청 %d", res, len(rt.seen))
	}
}

// TestWriteQueuesTheCredentialBinding 은 미도달로 쌓이는 쓰기가 쌓은 자격증명을 함께 적는다는 것이다.
func TestWriteQueuesTheCredentialBinding(t *testing.T) {
	h := newHarness(t)
	env := map[string]string{}
	for k, v := range h.env {
		env[k] = v
	}
	h.srv.Close() // 미도달 - 쓰기는 큐에 쌓인다
	env["FD_TOKEN"] = strings.Repeat("a", 32)
	cli := newClient(ResolveStateDir(envOf(env), ""), envOf(env), h.home, quietLogger())
	_, _ = cli.Write(context.Background(), "note", "/api/v1/judgments", map[string]any{"project": "p", "title": "t"})
	pending, err := cli.Outbox.List()
	if err != nil {
		t.Fatal(err)
	}
	server, principal := OutboxBinding(cli.URL, cli.Token)
	if len(pending) != 1 || pending[0].Server != server || pending[0].Principal != principal {
		t.Fatalf("쌓인 줄에 자격증명 묶음이 없다: %+v (원하는 %s · %s)", pending, server, principal)
	}
	raw, _ := os.ReadFile(filepath.Join(cli.Outbox.dir, entryFileName(pending[0].Key)))
	if strings.Contains(string(raw), cli.Token) {
		t.Fatal("큐 파일에 토큰 원값이 남았다")
	}
}

// TestDoctorCountsEntriesHeldByAnotherCredential 는 멈춘 줄이 사람에게 보이는 자리(fd doctor)를 잰다. 세지 않으면 「대기 N건」 이
// 영영 안 줄어드는 까닭이 아무 데도 안 나온다.
func TestDoctorCountsEntriesHeldByAnotherCredential(t *testing.T) {
	h := newHarness(t)
	ob := newOutbox(envOf(h.env), h.home)
	server, principal := OutboxBinding(h.srv.URL, strings.Repeat("z", 32)) // 지금(토큰 없음)과 다른 주체
	if err := ob.Append(OutboxEntry{Key: "s:held", At: time.Now().UTC(), Path: "/api/v1/judgments", Body: json.RawMessage(`{"title":"t"}`),
		Server: server, Principal: principal}); err != nil {
		t.Fatal(err)
	}
	_, out := h.run("", "doctor")
	if !strings.Contains(out, "그중 1건은 다른 자격증명") || !strings.Contains(out, entryFileName("s:held")) {
		t.Fatalf("doctor 가 다른 자격증명에 묶인 줄을 안 센다:\n%s", out)
	}
}
