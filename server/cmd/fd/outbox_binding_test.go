package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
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

// TestOutboxBindingKeepsTheBasePath 는 고침 2 의 항목 3 이다: 같은 호스트의 /a 와 /b 는 서로 다른 원장일 수 있어(요청은 주소 뒤에
// 경로를 그대로 붙인다) 묶음이 갈려야 한다. 고치기 전에는 출처만 묶어 둘이 같은 묶음이었다. 정리(끝 / · 중복 / · . )는 같은 묶음이다.
func TestOutboxBindingKeepsTheBasePath(t *testing.T) {
	a, _ := OutboxBinding("https://fd.example.internal/a", "")
	b, _ := OutboxBinding("https://fd.example.internal/b", "")
	root, _ := OutboxBinding("https://fd.example.internal", "")
	if a == b || a == root || b == root {
		t.Fatalf("기본 경로가 다른 원장이 같은 묶음이다: /a %q · /b %q · 루트 %q", a, b, root)
	}
	if a != "https://fd.example.internal:443/a" || root != "https://fd.example.internal:443" {
		t.Fatalf("묶음의 서버 칸이 체계 · 호스트 · 포트 · 기본 경로가 아니다: %q · %q", a, root)
	}
	for _, same := range []string{"https://FD.example.internal:443/a/", "https://fd.example.internal//a", "https://fd.example.internal/./a"} {
		if got, _ := OutboxBinding(same, ""); got != a {
			t.Errorf("%s 의 묶음이 %q 다 - %q 여야 한다", same, got, a)
		}
	}
	if up, _ := OutboxBinding("https://fd.example.internal/A", ""); up == a {
		t.Error("경로의 대소문자를 접었다 - 경로는 대소문자를 가린다")
	}
	if slash, _ := OutboxBinding("https://fd.example.internal/", ""); slash != root {
		t.Errorf("루트의 끝 / 가 다른 묶음을 낸다: %q · %q", slash, root)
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
		{"안 찍힌 옛 줄", OutboxEntry{Key: "k"}, srv, pb, false, "묶음이 안 찍힌"},
		{"같음", OutboxEntry{Key: "k", Server: srv, Principal: pa}, srv, pa, true, ""},
		{"토큰 다름", OutboxEntry{Key: "k", Server: srv, Principal: pa}, srv, pb, false, "토큰(주체) 가"},
		{"서버 다름", OutboxEntry{Key: "k", Server: srv, Principal: pa}, "https://other.example.internal:7420", pa, false, "서버 가"},
		{"둘 다 다름", OutboxEntry{Key: "k", Server: srv, Principal: pa}, "https://other.example.internal:7420", pb, false, "서버와 토큰(주체)"},
	} {
		ok, why := JudgeReplayBinding(c.e, c.server, c.who)
		if ok != c.ok || (c.want != "" && !strings.Contains(why, c.want)) {
			t.Errorf("%s: ok=%v why=%q", c.name, ok, why)
		}
		if !ok && !strings.Contains(why, entryFileName(c.e)) {
			t.Errorf("%s: 사유가 고칠 파일을 안 짚는다: %q", c.name, why)
		}
	}
	if v := JudgeReplayFailure(&ReplayBindingMismatch{Reason: "r"}, maxReplayTries); v.Permanent || v.Counts || v.Reason != "r" {
		t.Fatalf("자격증명 불일치가 영구 · 횟수로 접힌다: %+v", v)
	}
}

// bindingClient 는 원격 https 서버(전송 거절이 없는 자리)에 token 으로 붙는 클라이언트다. 망 대신 rt 가 받는다.
func bindingClient(t *testing.T, h *harness, token string, rt http.RoundTripper) *Client {
	t.Helper()
	return bindingClientAt(t, h, "https://fd.example.internal:7420", token, rt)
}

// bindingClientAt 은 bindingClient 의 주소를 고르는 판이다.
func bindingClientAt(t *testing.T, h *harness, serverURL, token string, rt http.RoundTripper) *Client {
	t.Helper()
	env := map[string]string{}
	for k, v := range h.env {
		env[k] = v
	}
	env["FD_URL"], env["FD_TOKEN"] = serverURL, token
	cli := newClient(ResolveStateDir(envOf(env), ""), envOf(env), h.home, quietLogger())
	cli.HTTP.Transport = rt
	return cli
}

// switchTransport 는 끊고 잇는 망이다. 끊긴 동안은 미도달(전송 오류), 이어진 동안은 받은 요청을 적고 200 을 낸다.
type switchTransport struct {
	mu   sync.Mutex
	down bool
	seen []*http.Request
}

func (s *switchTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.down {
		return nil, errors.New("망이 끊겼다")
	}
	s.seen = append(s.seen, req)
	return &http.Response{StatusCode: 200, Body: http.NoBody, Header: http.Header{}, Request: req}, nil
}

func (s *switchTransport) set(down bool) { s.mu.Lock(); s.down = down; s.mu.Unlock() }

func (s *switchTransport) count() int { s.mu.Lock(); defer s.mu.Unlock(); return len(s.seen) }

// authsSeen 은 받은 요청의 Authorization 들이다.
func (s *switchTransport) authsSeen() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, 0, len(s.seen))
	for _, r := range s.seen {
		out = append(out, r.Header.Get("Authorization"))
	}
	return out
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

// TestReplayStampsLegacyUnboundEntriesWithTheFirstCredential 는 고침 2 의 항목 1(가)다: 묶음 칸이 생기기 전에 쌓인 줄은 새 클라이언트가
// 처음 읽을 때 그때의 자격증명(A)을 찍어 파일에 남기고, 그 뒤로는 묶인 줄과 같다 - 서버에 못 닿아 남은 사이 B 로 바뀌어도 B 로
// 보내지 않는다. 고치기 전에는 묶음 없는 줄을 그때그때 지금 자격증명으로 보내서, A 로 커밋되고 응답만 잃은 옛 줄이 B 의 판단으로
// 한 번 더 남았다.
func TestReplayStampsLegacyUnboundEntriesWithTheFirstCredential(t *testing.T) {
	h := newHarness(t)
	tokA, tokB := strings.Repeat("a", 32), strings.Repeat("b", 32)
	net := &switchTransport{down: true}
	a := bindingClient(t, h, tokA, net)
	old := OutboxEntry{Key: "s:legacy", At: time.Now().UTC(), Path: "/api/v1/judgments", Body: json.RawMessage(`{"title":"t"}`)}
	if err := a.Outbox.Append(old); err != nil { // 판을 올리기 전의 줄 - 묶음 칸이 없다
		t.Fatal(err)
	}
	if _, err := os.Stat(a.Outbox.entryPath(old)); err != nil {
		t.Fatalf("전제가 깨졌다 - 옛 줄이 옛 이름(키만)의 파일에 없다: %v", err)
	}

	a.Flush(context.Background()) // 판을 올린 뒤의 첫 명령 - 미도달이라 못 보낸다
	server, principal := OutboxBinding(a.URL, a.Token)
	pend, err := a.Outbox.List()
	if err != nil || len(pend) != 1 || pend[0].Server != server || pend[0].Principal != principal {
		t.Fatalf("처음 읽은 자격증명이 줄에 안 찍혔다(err=%v): %+v", err, pend)
	}
	raw, err := os.ReadFile(filepath.Join(a.Outbox.pendingDir(), entryFileName(pend[0])))
	if err != nil || !strings.Contains(string(raw), principal) {
		t.Fatalf("찍은 묶음이 파일에 안 남았다(err=%v): %s", err, raw)
	}
	if _, err := os.Stat(a.Outbox.entryPath(old)); !os.IsNotExist(err) {
		t.Fatalf("찍기 전 파일이 남았다(err=%v) - 같은 판단이 두 파일이다", err)
	}

	net.set(false)
	b := bindingClient(t, h, tokB, net)
	if res := b.Flush(context.Background()); res.Remaining != 1 || net.count() != 0 {
		t.Fatalf("A 로 찍힌 옛 줄을 B 로 보냈다: %+v · 요청 %d", res, net.count())
	}
	if res := a.Flush(context.Background()); res.Remaining != 0 || net.count() != 1 || net.authsSeen()[0] != "Bearer "+tokA {
		t.Fatalf("찍은 자격증명으로 되돌렸는데 A 로 안 나갔다: %+v · %v", res, net.authsSeen())
	}
}

// TestReplayStampsLegacyJSONLLinesToo 는 옛 pending.jsonl 줄도 같은 규칙이라는 것이다 - 처음 읽은 자격증명을 찍어 되쓴다.
func TestReplayStampsLegacyJSONLLinesToo(t *testing.T) {
	h := newHarness(t)
	net := &switchTransport{down: true}
	a := bindingClient(t, h, strings.Repeat("a", 32), net)
	if err := os.MkdirAll(a.Outbox.Dir(), 0o755); err != nil {
		t.Fatal(err)
	}
	line, _ := json.Marshal(OutboxEntry{Key: "s:jsonl", At: time.Now().UTC(), Path: "/api/v1/judgments", Body: json.RawMessage(`{"title":"t"}`)})
	if err := os.WriteFile(a.Outbox.pendingPath(), append(line, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
	a.Flush(context.Background())
	server, principal := OutboxBinding(a.URL, a.Token)
	cur, err := readEntries(a.Outbox.pendingPath())
	if err != nil || len(cur) != 1 || cur[0].Server != server || cur[0].Principal != principal {
		t.Fatalf("옛 JSONL 줄에 처음 읽은 자격증명이 안 찍혔다(err=%v): %+v", err, cur)
	}
	net.set(false)
	if res := bindingClient(t, h, strings.Repeat("b", 32), net).Flush(context.Background()); net.count() != 0 || res.Remaining != 1 {
		t.Fatalf("A 로 찍힌 옛 JSONL 줄을 B 로 보냈다: %+v", res)
	}
	if res := a.Flush(context.Background()); res.Remaining != 0 || net.count() != 1 {
		t.Fatalf("A 로 안 나갔다: %+v", res)
	}
}

// TestSameBodyFromTwoPrincipalsQueuesTwoEntries 는 고침 2 의 항목 2 다: 오프라인에서 A 와 B 가 같은 세션 · 같은 경로 · 같은 본문으로
// 판단을 쓰면 멱등 키가 같다. 고치기 전에는 파일 이름 · 중복 판정이 키만 봐서 B 의 줄이 「이미 쌓였다」 로 사라졌고 B 는 적재 성공을
// 받았다. 지금은 두 줄이고 각자 자기 자격증명으로만 나간다.
func TestSameBodyFromTwoPrincipalsQueuesTwoEntries(t *testing.T) {
	h := newHarness(t)
	tokA, tokB := strings.Repeat("a", 32), strings.Repeat("b", 32)
	net := &switchTransport{down: true}
	a, b := bindingClient(t, h, tokA, net), bindingClient(t, h, tokB, net)
	a.Session, b.Session = "01SAMESESSION", "01SAMESESSION"
	body := map[string]any{"project": "p", "kind": "decision", "title": "같은 판단", "body": "같은 본문"}
	for _, c := range []*Client{a, b} {
		if _, err := c.Write(context.Background(), "note", "/api/v1/judgments", body); err != nil && !errors.Is(err, ErrUnreachable) {
			t.Fatal(err)
		}
	}
	pend, err := a.Outbox.List()
	if err != nil || len(pend) != 2 {
		t.Fatalf("두 주체의 같은 본문이 %d줄이다(err=%v) - 둘이어야 한다: %+v", len(pend), err, pend)
	}
	if pend[0].Key != pend[1].Key || pend[0].Principal == pend[1].Principal {
		t.Fatalf("전제가 깨졌다 - 같은 키 · 다른 주체여야 한다: %+v", pend)
	}
	if names := queueFileNames(t, a.Outbox.pendingDir()); len(names) != 2 {
		t.Fatalf("항목 파일이 %d개다(%v) - 둘이어야 한다", len(names), names)
	}

	net.set(false)
	if res := a.Flush(context.Background()); res.Sent != 1 || res.Remaining != 1 {
		t.Fatalf("A 의 재생이 자기 줄 하나만 보내지 않았다: %+v", res)
	}
	if res := b.Flush(context.Background()); res.Sent != 1 || res.Remaining != 0 {
		t.Fatalf("B 의 재생이 자기 줄을 안 보냈다 - A 의 완료 처리가 같은 키의 B 줄까지 지웠나: %+v", res)
	}
	if got := net.authsSeen(); len(got) != 2 || got[0] != "Bearer "+tokA || got[1] != "Bearer "+tokB {
		t.Fatalf("각자 자기 자격증명으로 한 번씩 나가지 않았다: %v", got)
	}
}

// TestReplayDoesNotSendAnEntryQueuedForAnotherBasePath 는 항목 3 의 재생 쪽이다: 같은 호스트의 /a 로 쌓인 판단을 /b 로 보내지 않는다.
func TestReplayDoesNotSendAnEntryQueuedForAnotherBasePath(t *testing.T) {
	h := newHarness(t)
	tok := strings.Repeat("a", 32)
	net := &switchTransport{down: true}
	onA := bindingClientAt(t, h, "https://fd.example.internal:7420/a", tok, net)
	if _, err := onA.Write(context.Background(), "note", "/api/v1/judgments", map[string]any{"title": "t"}); err != nil &&
		!errors.Is(err, ErrUnreachable) {
		t.Fatal(err)
	}
	net.set(false)
	if res := bindingClientAt(t, h, "https://fd.example.internal:7420/b", tok, net).Flush(context.Background()); net.count() != 0 ||
		res.Remaining != 1 {
		t.Fatalf("/a 로 쌓은 판단을 /b 로 보냈다: %+v · 요청 %d", res, net.count())
	}
	if res := onA.Flush(context.Background()); res.Remaining != 0 || net.count() != 1 || net.seen[0].URL.Path != "/a/api/v1/judgments" {
		t.Fatalf("/a 로 안 나갔다: %+v", res)
	}
}

// TestReplayKeepsOrderPerBindingAndSendsTheCurrentOne 는 고침 2 의 항목 4 다: 다른 자격증명에 묶인 줄이 큐 맨 앞에 있어도 지금
// 자격증명의 줄은 나간다. 고치기 전에는 보류 줄에서 재생이 통째로 멈춰 B 의 정상 줄이 매번 남았다. 같은 묶음 안의 순서는 그대로다 -
// 지금 묶음의 줄 하나가 미도달이면 그 묶음의 뒤엣것은 안 나간다.
func TestReplayKeepsOrderPerBindingAndSendsTheCurrentOne(t *testing.T) {
	h := newHarness(t)
	net := &switchTransport{}
	b := bindingClient(t, h, strings.Repeat("b", 32), net)
	sa, pa := OutboxBinding(b.URL, strings.Repeat("a", 32))
	sb, pb := OutboxBinding(b.URL, b.Token)
	t0 := time.Now().UTC()
	for i, e := range []OutboxEntry{
		{Key: "s:a-held", Server: sa, Principal: pa},
		{Key: "s:b-1", Server: sb, Principal: pb},
		{Key: "s:b-2", Server: sb, Principal: pb},
	} {
		e.At, e.Path, e.Body = t0.Add(time.Duration(i)*time.Second), "/api/v1/judgments", json.RawMessage(`{"title":"`+e.Key+`"}`)
		if err := b.Outbox.Append(e); err != nil {
			t.Fatal(err)
		}
	}
	res := b.Flush(context.Background())
	if res.Sent != 2 || res.Remaining != 1 || net.count() != 2 {
		t.Fatalf("맨 앞의 보류 줄이 지금 자격증명의 줄을 막았다: %+v · 요청 %d", res, net.count())
	}
	if !strings.Contains(res.Detail, "보류") || !strings.Contains(res.Detail, "자동 재생하지 않는다") {
		t.Errorf("보류한 까닭이 결과에 없다: %s", res.Detail)
	}
	if pend, _ := b.Outbox.List(); len(pend) != 1 || pend[0].Key != "s:a-held" {
		t.Fatalf("남은 것이 보류 줄 하나가 아니다: %+v", pend)
	}

	// 같은 묶음 안의 순서: B 의 첫 줄에서 멈추면 둘째 줄은 안 나간다.
	var sentKeys []string
	ob := newOutboxAt(t.TempDir())
	for i, k := range []string{"a-held", "b-1", "b-2"} {
		e := OutboxEntry{Key: k, At: t0.Add(time.Duration(i) * time.Second), Path: "/p", Body: json.RawMessage(`{}`), Server: sb, Principal: pb}
		if k == "a-held" {
			e.Server, e.Principal = sa, pa
		}
		if err := ob.Append(e); err != nil {
			t.Fatal(err)
		}
	}
	r, err := ob.Replay(context.Background(), func(_ context.Context, e OutboxEntry) error {
		switch {
		case e.Principal == pa:
			return &ReplayBindingMismatch{Reason: "보류"}
		case e.Key == "b-1":
			return ErrUnreachable
		}
		sentKeys = append(sentKeys, e.Key)
		return nil
	})
	if err != nil || r.Sent != 0 || r.Remaining != 3 || len(sentKeys) != 0 {
		t.Fatalf("같은 묶음의 앞 줄이 멈췄는데 뒷줄을 보냈다: %+v · %v · err=%v", r, sentKeys, err)
	}
}

// TestWriteQueuesTheCredentialBinding 은 미도달로 쌓이는 쓰기가 쌓은 자격증명을 함께 적는다는 것이다. 파일을 실제로 읽어(pending/
// 아래 그 줄 하나) 서버 칸 · 주체 지문의 정확한 값(토큰 sha256 앞 16바이트의 16진 32자리)과 토큰 원값이 없음을 단정한다.
func TestWriteQueuesTheCredentialBinding(t *testing.T) {
	h := newHarness(t)
	env := map[string]string{}
	for k, v := range h.env {
		env[k] = v
	}
	h.srv.Close() // 미도달 - 쓰기는 큐에 쌓인다
	tok := strings.Repeat("a", 32)
	env["FD_TOKEN"] = tok
	cli := newClient(ResolveStateDir(envOf(env), ""), envOf(env), h.home, quietLogger())
	if _, err := cli.Write(context.Background(), "note", "/api/v1/judgments", map[string]any{"project": "p", "title": "t"}); err != nil &&
		!errors.Is(err, ErrUnreachable) {
		t.Fatal(err)
	}
	names := queueFileNames(t, cli.Outbox.pendingDir())
	if len(names) != 1 {
		t.Fatalf("큐 파일이 %d개다(%v) - 하나여야 한다", len(names), names)
	}
	raw, err := os.ReadFile(filepath.Join(cli.Outbox.pendingDir(), names[0]))
	if err != nil {
		t.Fatalf("쌓인 줄의 파일을 못 읽었다: %v", err)
	}
	var got OutboxEntry
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("쌓인 줄을 해석하지 못했다: %v\n%s", err, raw)
	}
	sum := sha256.Sum256([]byte(tok))
	wantPrincipal := "sha256:" + hex.EncodeToString(sum[:16])
	if len(strings.TrimPrefix(wantPrincipal, "sha256:")) != 32 {
		t.Fatalf("시험의 지문 길이가 틀렸다: %q", wantPrincipal)
	}
	wantServer := h.srv.URL // httptest 는 http://127.0.0.1:<포트> 를 낸다 - 묶음의 꼴(체계 · 호스트 · 포트, 경로 없음) 그대로다
	if got.Principal != wantPrincipal || got.Server != wantServer {
		t.Fatalf("쌓인 줄의 묶음이 %q · %q 다 - %q · %q 여야 한다", got.Server, got.Principal, wantServer, wantPrincipal)
	}
	if strings.Contains(string(raw), tok) {
		t.Fatalf("큐 파일에 토큰 원값이 남았다:\n%s", raw)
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
	if !strings.Contains(out, "그중 1건은 다른 자격증명") || !strings.Contains(out, entryFileName(OutboxEntry{Key: "s:held", Server: server, Principal: principal})) {
		t.Fatalf("doctor 가 다른 자격증명에 묶인 줄을 안 센다:\n%s", out)
	}
}

// TestSameKeyFromTwoPrincipalsInTheLegacyJSONL 은 항목 2 의 옛 JSONL 쪽이다: 같은 키 · 다른 주체의 두 줄이 옛 파일에 있으면 중복
// 판정(Append 의 옛 형식 검사)과 완료 처리(settleLegacy)가 정체성으로 가른다 - A 의 재생이 B 의 줄을 지우지 않고, 옛 파일에 A 의 줄이
// 있어도 B 의 같은 키 줄은 쌓인다.
func TestSameKeyFromTwoPrincipalsInTheLegacyJSONL(t *testing.T) {
	h := newHarness(t)
	tokA, tokB := strings.Repeat("a", 32), strings.Repeat("b", 32)
	net := &switchTransport{}
	a, b := bindingClient(t, h, tokA, net), bindingClient(t, h, tokB, net)
	sa, pa := OutboxBinding(a.URL, tokA)
	sb, pb := OutboxBinding(b.URL, tokB)
	mk := func(s, p string) OutboxEntry {
		return OutboxEntry{Key: "s:same", At: time.Now().UTC(), Path: "/api/v1/judgments", Body: json.RawMessage(`{"title":"t"}`), Server: s, Principal: p}
	}
	line, _ := json.Marshal(mk(sa, pa))
	if err := os.MkdirAll(a.Outbox.Dir(), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(a.Outbox.pendingPath(), append(line, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := b.Outbox.Append(mk(sb, pb)); err != nil {
		t.Fatal(err)
	}
	if pend, _ := b.Outbox.List(); len(pend) != 2 {
		t.Fatalf("옛 파일의 A 줄 때문에 B 의 같은 키 줄이 안 쌓였다: %+v", pend)
	}
	// B 의 줄도 옛 파일로 옮겨 두 줄이 한 파일에 있게 한 뒤 재생한다.
	pend, _ := b.Outbox.List()
	if err := b.Outbox.keep(pend); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(b.Outbox.pendingDir()); err != nil {
		t.Fatal(err)
	}
	if res := a.Flush(context.Background()); res.Sent != 1 || res.Remaining != 1 {
		t.Fatalf("A 의 재생이 같은 키의 B 줄까지 지웠거나 안 보냈다: %+v", res)
	}
	if res := b.Flush(context.Background()); res.Sent != 1 || res.Remaining != 0 {
		t.Fatalf("B 의 줄이 안 남았거나 안 나갔다: %+v", res)
	}
}

// TestReplayDoesNotSendAnEntryItCouldNotStamp 는 찍기가 실패한 옛 줄이다(큐 자리에 못 쓴다): 찍지 않은 채 보내지 않는다. 보내면 그
// 줄은 묶음 없이 남아, 다음에 토큰이 바뀐 뒤의 재생이 새 자격증명을 찍어 새 주체로 다시 보낸다.
func TestReplayDoesNotSendAnEntryItCouldNotStamp(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root 는 쓰기 권한을 무시해 찍기 실패를 못 만든다")
	}
	h := newHarness(t)
	net := &switchTransport{}
	cli := bindingClient(t, h, strings.Repeat("a", 32), net)
	if err := cli.Outbox.Append(OutboxEntry{Key: "s:old", At: time.Now().UTC(), Path: "/api/v1/judgments", Body: json.RawMessage(`{}`)}); err != nil {
		t.Fatal(err)
	}
	dir := cli.Outbox.pendingDir()
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(dir, 0o755) })
	res := cli.Flush(context.Background())
	if net.count() != 0 || res.Remaining != 1 || !strings.Contains(res.Detail, "묶음이 안 찍힌") {
		t.Fatalf("찍지 못한 옛 줄을 보냈거나 까닭을 안 말한다: %+v · 요청 %d", res, net.count())
	}
}

// TestDoctorAndStatusShowTheRecoveryWait 는 복구 대기가 사람에게 보이는 두 자리(fd doctor · fd status)를 잰다.
func TestDoctorAndStatusShowTheRecoveryWait(t *testing.T) {
	h := newHarness(t)
	ob := newOutbox(envOf(h.env), h.home)
	server, principal := OutboxBinding(h.srv.URL, strings.Repeat("z", 32))
	e := OutboxEntry{Key: "s:revoked", At: time.Now().UTC(), Path: "/api/v1/judgments", Body: json.RawMessage(`{"title":"t"}`),
		Server: server, Principal: principal}
	if err := ob.Append(e); err != nil {
		t.Fatal(err)
	}
	if err := ob.markRecovery(e, "복구 대기: 시험 사유"); err != nil {
		t.Fatal(err)
	}
	for _, verb := range []string{"doctor", "status"} {
		if _, out := h.run("", verb); !strings.Contains(out, "아웃박스 복구 대기 1건") || !strings.Contains(out, "시험 사유") {
			t.Errorf("fd %s 가 복구 대기를 안 낸다:\n%s", verb, out)
		}
	}
}
