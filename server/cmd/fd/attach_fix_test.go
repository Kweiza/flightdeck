package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/attach"
	"github.com/kweiza/flightdeck/internal/model"
)

// 리뷰 처방 고침(설계 14절)의 cmd/fd 몫 시험.

// TestAttachE2ENoSessionScratchZone 은 P1 을 운영 배선(wireAttach)으로 잰다: 세션을 모르는 실행에서 attach_roots 가 임시 뿌리를 품어도
// 그 안 스크래치 파일은 못 올림이고 서버에 HEAD · PUT 이 0 이다.
func TestAttachE2ENoSessionScratchZone(t *testing.T) {
	r := newAttRig(t)
	if code, o := r.h.run("", "attach", "--allow", r.tmpRoot); code != 0 {
		t.Fatalf("허가 실패:\n%s", o)
	}
	if code, o := r.h.run("등록", "add", "--id", "att-reg", "--title", "등록", "--body", "-"); code != 0 { // 세션이 프로젝트를 등록한다
		t.Fatalf("등록:\n%s", o)
	}
	delete(r.h.env, "CLAUDE_CODE_SESSION_ID")
	other := filepath.Join(r.tmpRoot, "-proj", "99999999-1111-4222-8333-444455556666", "scratchpad")
	p := r.file(t, other, "o.png", pngBytes(900, 3))
	code, o := r.h.run("그림: "+p, "add", "--id", "att-nos", "--title", "t", "--body", "-")
	if code != 0 {
		t.Fatalf("add 실패:\n%s", o)
	}
	if body := r.h.item("att-nos").Body; body != "그림: (못 올림: o.png, "+attach.ReasonNoSession+")" {
		t.Fatalf("본문 %q", body)
	}
	if heads, puts, n := r.cnt.snap(); heads+puts != 0 || n != 0 {
		t.Fatalf("세션 모름 스크래치가 서버에 갔다: HEAD %d PUT %d", heads, puts)
	}
	r.assertNoLocalPaths(t)
}

// TestAttachE2ESlugSecretWordUploads 는 P3 재현 꼴이다: 작업 폴더 slug 에 private 이 든 이 세션 스크래치 파일은 올라간다.
func TestAttachE2ESlugSecretWordUploads(t *testing.T) {
	r := newAttRig(t)
	dir := filepath.Join(r.tmpRoot, "-home-x-work-private-proj", attCC, "scratchpad")
	img := pngBytes(1100, 6)
	p := r.file(t, dir, "s.png", img)
	if code, o := r.h.run("그림: "+p, "add", "--id", "att-slug", "--title", "t", "--body", "-"); code != 0 || !strings.Contains(o, "새로 올림 1") {
		t.Fatalf("slug 비밀 낱말 스크래치(%d):\n%s", code, o)
	}
	if !strings.Contains(r.h.item("att-slug").Body, "att:sha256:"+shaOf(img)+" s.png") {
		t.Fatalf("본문 %q", r.h.item("att-slug").Body)
	}
}

// TestAttachE2EReceivedLinesCarryNoPath 는 P4 를 실제 POST 바이트로 잰다: 받은 att 줄 이름 칸 · 손으로 적은 못 올림 줄의 경로가 서버로 안 간다.
func TestAttachE2EReceivedLinesCarryNoPath(t *testing.T) {
	r := newAttRig(t)
	sha := strings.Repeat("c", 64)
	in := "그림: att:sha256:" + sha + " " + r.root + "/x.png\n파일: (못 올림: " + r.root + "/y.txt, 아무 글)"
	if code, o := r.h.run(in, "note", "--kind", "decision", "--body", "-"); code != 0 {
		t.Fatalf("note 실패:\n%s", o)
	}
	r.assertNoLocalPaths(t)
	found := false
	for _, j := range r.h.judgments(model.JudgmentDecision) {
		if strings.Contains(j.Body, "att:sha256:"+sha+" x.png") && strings.Contains(j.Body, "(못 올림: y.txt, "+attach.ReasonHandWritten+")") {
			found = true
		}
	}
	if !found {
		t.Fatal("다시 지은 줄이 판단에 없다")
	}
}

// TestAttachPairBoundToDestination 은 P5 다: 쌍은 목적지 · 주체가 같을 때만 쓴다(논리 키에도 묶인다).
func TestAttachPairBoundToDestination(t *testing.T) {
	dir := t.TempDir()
	now := time.Now().UTC()
	p := attachPair{Idem: "k1", Body: json.RawMessage(`{"body":"x"}`), At: now, Server: "https://a/fd", Principal: "sha256:aa"}
	if _, won, err := commitAttachPair(dir, "L", p, now); err != nil || !won {
		t.Fatalf("첫 확정: %v %v", won, err)
	}
	if _, ok := readAttachPair(dir, "L", now, "https://b/fd", "sha256:aa"); ok {
		t.Fatal("다른 서버로 가는 쓰기에 쌍을 썼다")
	}
	if _, ok := readAttachPair(dir, "L", now, "https://a/fd", "sha256:bb"); ok {
		t.Fatal("다른 주체의 쓰기에 쌍을 썼다")
	}
	if got, ok := readAttachPair(dir, "L", now, "https://a/fd", "sha256:aa"); !ok || got.Idem != "k1" {
		t.Fatal("같은 목적지 · 주체인데 쌍을 못 읽었다")
	}
	// 키도 목적지 · 주체에 묶인다 - 같은 원문을 두 서버로 보내면 쌍이 둘이고 서로를 지우지 않는다.
	orig := []byte(`{"body":"x"}`)
	base := attachLogicalKey("note", "/api/v1/judgments", "s1", "https://a/fd", "sha256:aa", orig)
	if base == attachLogicalKey("note", "/api/v1/judgments", "s1", "https://b/fd", "sha256:aa", orig) ||
		base == attachLogicalKey("note", "/api/v1/judgments", "s1", "https://a/fd", "sha256:bb", orig) {
		t.Fatal("목적지 · 주체가 다른 쓰기가 같은 논리 키다")
	}
	if base != attachLogicalKey("note", "/api/v1/judgments", "s1", "https://a/fd", "sha256:aa", orig) {
		t.Fatal("같은 쓰기의 논리 키가 흔들린다")
	}
}

// TestAttachPairFirstCommitWins 는 P9 다: 같은 논리 키의 두 확정은 먼저 건 쪽이 이기고, 진 쪽은 이긴 쌍(키 · 바이트)을 받는다.
func TestAttachPairFirstCommitWins(t *testing.T) {
	dir := t.TempDir()
	now := time.Now().UTC()
	a := attachPair{Idem: "ka", Body: json.RawMessage(`{"body":"a"}`), At: now, Server: "s", Principal: "p"}
	b := attachPair{Idem: "kb", Body: json.RawMessage(`{"body":"b"}`), At: now, Server: "s", Principal: "p"}
	if _, won, err := commitAttachPair(dir, "L", a, now); err != nil || !won {
		t.Fatal(err)
	}
	got, won, err := commitAttachPair(dir, "L", b, now)
	if err != nil || won || got.Idem != "ka" || string(got.Body) != `{"body":"a"}` {
		t.Fatalf("둘째 확정: %+v won=%v %v", got, won, err)
	}
}

// TestAttachE2EPairCommitFailureSendsNothing 은 P9 다: 쌍 확정이 실패하면 그 쓰기를 보내지 않고 오류다(판단 0).
func TestAttachE2EPairCommitFailureSendsNothing(t *testing.T) {
	r := newAttRig(t)
	p := r.file(t, r.root, "a.png", pngBytes(500, 1))
	linkFn = func(string, string) error { return errors.New("끼운 실패") }
	t.Cleanup(func() { linkFn = os.Link })
	before := len(r.h.judgments(model.JudgmentDecision))
	code, o := r.h.run("그림: "+p, "note", "--kind", "decision", "--body", "-")
	if code == 0 || !strings.Contains(o, "쌍을 못 남겨 보내지 않았다") {
		t.Fatalf("확정 실패인데 성공했다(%d):\n%s", code, o)
	}
	if n := len(r.h.judgments(model.JudgmentDecision)) - before; n != 0 {
		t.Fatalf("확정 실패인데 판단이 %d건 섰다", n)
	}
}

// TestAttachAllowRevokeFollowsLiveConfig 는 P7 이다: --allow 기본 대상은 토큰을 고른 항목이고, `~/` 로 적은 뿌리도 --disallow 가 빼며,
// 이미 떠 있는 실행(MCP 처럼 한 App)도 다음 쓰기에서 철회를 따른다.
func TestAttachAllowRevokeFollowsLiveConfig(t *testing.T) {
	r := newAttRig(t)
	app := newApp(envOf(r.h.env), quietLogger(), r.h.state, strings.NewReader(""))
	if app.cli.Endpoint.AttachServer != "t" {
		t.Fatalf("허가 대상 항목 %q", app.cli.Endpoint.AttachServer)
	}
	if sc, _ := app.cli.attach.scope(); len(sc.Roots) != 1 {
		t.Fatalf("처음 허가 %d", len(sc.Roots))
	}
	home := filepath.Join(r.h.home, "shots")
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatal(err)
	}
	if code, o := r.h.run("", "attach", "--allow", "~/shots"); code != 0 || !strings.Contains(o, "서버 항목 t") {
		t.Fatalf("~ 허가(%d):\n%s", code, o)
	}
	if sc, _ := app.cli.attach.scope(); len(sc.Roots) != 2 {
		t.Fatalf("도는 실행이 새 허가를 못 봤다: %d", len(sc.Roots))
	}
	if code, o := r.h.run("", "attach", "--disallow", home); code != 0 {
		t.Fatalf("절대 경로로 ~ 뿌리 빼기(%d):\n%s", code, o)
	}
	if code, o := r.h.run("", "attach", "--disallow", r.root); code != 0 {
		t.Fatalf("빼기(%d):\n%s", code, o)
	}
	if sc, _ := app.cli.attach.scope(); len(sc.Roots) != 0 {
		t.Fatalf("도는 실행이 철회를 못 따랐다: %v", sc.Roots)
	}
	if code, _ := r.h.run("", "attach", "--disallow", r.root); code == 0 {
		t.Fatal("없는 뿌리를 「뺐다」고 했다")
	}
}

// TestAttachConfigWritableByOthersDropsRoots 는 P2 다: servers.json 을 남이 쓸 수 있으면 첨부 허가만 비운다(토큰 · 주소는 그대로).
func TestAttachConfigWritableByOthersDropsRoots(t *testing.T) {
	r := newAttRig(t)
	path, _ := ConfigPath(envOf(r.h.env), r.h.home)
	sp := ServersPath(path)
	if err := os.Chmod(sp, 0o666); err != nil {
		t.Fatal(err)
	}
	ep := ResolveEndpointFor(envOf(r.h.env), r.h.home, "", "")
	if len(ep.AttachRoots) != 0 || !strings.Contains(ep.AttachWhy, "그룹 · 남이 쓸 수 있다") || ep.Token == "" {
		t.Fatalf("남이 쓸 수 있는 설정: roots %v why %q 토큰 있음 %v", ep.AttachRoots, ep.AttachWhy, ep.Token != "")
	}
	if roots, why := AttachRootsNow(envOf(r.h.env), r.h.home, "t", r.h.srv.URL); len(roots) != 0 || why == "" {
		t.Fatal("다시 읽기도 허가를 비워야 한다")
	}
	if err := os.Chmod(sp, 0o600); err != nil {
		t.Fatal(err)
	}
	if ep := ResolveEndpointFor(envOf(r.h.env), r.h.home, "", ""); len(ep.AttachRoots) != 1 {
		t.Fatalf("되돌린 뒤 허가: %q", ep.AttachWhy)
	}
}

// TestAttachRequestsDoNotFollowRedirects 는 P8 이다: 상한 · HEAD · PUT 은 같은 출처 안 리다이렉트도 따르지 않는다(전송 거절).
func TestAttachRequestsDoNotFollowRedirects(t *testing.T) {
	hits := 0
	c := attachTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if strings.HasPrefix(req.URL.Path, "/elsewhere") {
			hits++
			w.Header().Set("Fd-Attachments", "1")
			w.WriteHeader(http.StatusNotFound)
			return
		}
		http.Redirect(w, req, "/elsewhere"+req.URL.Path, http.StatusTemporaryRedirect)
	}))
	s := &attachServer{c: c}
	ctx := context.Background()
	if _, err := s.Limits(ctx); !errors.Is(err, attach.ErrRefused) {
		t.Fatalf("상한 리다이렉트: %v", err)
	}
	if _, err := s.Head(ctx, strings.Repeat("a", 64)); !errors.Is(err, attach.ErrRefused) {
		t.Fatalf("HEAD 리다이렉트: %v", err)
	}
	if err := s.Put(ctx, strings.Repeat("a", 64), strings.NewReader("x"), 1); !errors.Is(err, attach.ErrRefused) {
		t.Fatalf("PUT 리다이렉트: %v", err)
	}
	if hits != 0 {
		t.Fatalf("리다이렉트 대상에 %d번 갔다", hits)
	}
}

// TestAmendCurrentBodyNeedsTheItem 은 P10 이다: 지금 본문 응답은 그 항목 · 그 프로젝트이고 body 칸이 있어야 한다.
func TestAmendCurrentBodyNeedsTheItem(t *testing.T) {
	for _, c := range []struct {
		raw  string
		ok   bool
		body string
	}{
		{`{}`, false, ""},
		{`{"item":{"ID":"x","Project":"p"}}`, false, ""},
		{`{"item":{"ID":"y","Project":"p","Body":"b"}}`, false, ""},
		{`{"item":{"ID":"x","Project":"q","Body":"b"}}`, false, ""},
		{`{"item":{"ID":"x","Project":"p","Body":""}}`, true, ""},
		{`{"item":{"ID":"x","Project":"p","Body":"그림: /a.png"}}`, true, "그림: /a.png"},
	} {
		got, err := currentBodyOf([]byte(c.raw), "x", "p")
		if (err == nil) != c.ok || got != c.body {
			t.Fatalf("%s: %q %v", c.raw, got, err)
		}
	}
}

// TestWorkerCloseOffSwitchKeepsBaseBytes 는 P11 이다: 자동 첨부가 꺼졌으면 닫기 훅의 후속 합치기 · 목록 머리 · 200자 절단이 기준 판
// (0.88.0)과 같은 바이트다. 기대값은 기준 커밋의 SplitWorkerFollowups · deferredFollowupBody 를 같은 입력에 돌려 뽑은 것이다. 끝-끝으로
// 서버가 받은 finish POST 원문의 본문이 그 바이트를 품고, 원문이 같은 직렬화(compact JSON - 멱등 키를 짓는 바이트)인지도 잰다.
func TestWorkerCloseOffSwitchKeepsBaseBytes(t *testing.T) {
	long := strings.Repeat("가나다라마 ", 40) + `\n그림: /x/z.png`
	raw := `["그림: /x/q.png 첫 후속", "그림 둘째 줄\n그림: /x/y.png", {"title":"제목 하나","body":"첫 줄\n그림: /x/a.png\n끝"}, {"title":"긴 것","body":"` + long + `"}]`
	want := "미룬 후속(카드 안 만듦, w-1):\n- 그림: /x/q.png 첫 후속\n- 그림 둘째 줄\n그림: /x/y.png\n- 제목 하나: 첫 줄\n그림: /x/a.png\n끝\n- 긴 것: " +
		strings.Repeat("가나다라마 ", 32) + "가나다"
	_, d := SplitWorkerFollowups("w-1", raw, false)
	if got := deferredFollowupBody("w-1", d, false); got != want {
		t.Fatalf("꺼짐 바이트가 기준과 다르다:\n%q\n%q", got, want)
	}

	r := newAttRig(t)
	r.h.env[attachSwitchEnv] = "0"
	repo := fdRepo(t, true)
	r.h.addItem("w-1")
	tu := r.h.launch(repo, "fd:w-1 하라")
	msg := "보고\nFD_FINISH w-1\n무엇을 했나\nFD_FOLLOWUPS " + raw + "\nFD_END\n"
	if _, out := r.h.run(closePayload(t, repo, "agent-off12345", tu, msg), "hook", "worker-close"); !strings.Contains(out, "w-1: finish done 완료") {
		t.Fatalf("닫기:\n%s", out)
	}
	if h, p, _ := r.cnt.snap(); h+p != 0 {
		t.Fatal("꺼짐인데 첨부 요청을 했다")
	}
	r.cnt.mu.Lock()
	defer r.cnt.mu.Unlock()
	seen := false
	for _, b := range r.cnt.posts {
		var fr finishReq
		if json.Unmarshal([]byte(b), &fr) != nil || fr.Outcome != "done" {
			continue
		}
		seen = true
		if fr.Body != "무엇을 했나\n\n"+want {
			t.Fatalf("finish 본문이 기준과 다르다:\n%q", fr.Body)
		}
		again, _ := json.Marshal(fr)
		if string(again) != b {
			t.Fatalf("POST 원문이 기준 직렬화와 다르다(멱등 키가 갈린다):\n%s\n%s", b, again)
		}
	}
	if !seen {
		t.Fatal("finish POST 를 못 봤다")
	}
}

// TestOutboxAttachHoldDoesNotStopBinding 은 P15 다: 원경로 첨부 줄 보류는 그 줄만 남기고(횟수 안 셈) 같은 묶음의 뒤 att 줄은 같은 재생에서
// 나가며, fd attach --send-held 가 고른 줄 하나만 원문 그대로 보낸다.
func TestOutboxAttachHoldDoesNotStopBinding(t *testing.T) {
	r := newAttRig(t)
	if code, o := r.h.run("등록", "add", "--id", "att-reg", "--title", "등록", "--body", "-"); code != 0 { // 세션이 프로젝트를 등록한다
		t.Fatalf("등록:\n%s", o)
	}
	app := newApp(envOf(r.h.env), quietLogger(), r.h.state, strings.NewReader(""))
	c := app.cli
	server, principal := OutboxBinding(c.URL, c.Token)
	put := func(key, body string) {
		t.Helper()
		if err := c.Outbox.Append(OutboxEntry{Key: key, At: time.Now().UTC(), Path: "/api/v1/judgments", Body: json.RawMessage(body),
			Server: server, Principal: principal}); err != nil {
			t.Fatal(err)
		}
	}
	put("s:held", `{"project":"testproj","kind":"decision","body":"그림: /x/raw.png"}`)
	put("s:next", `{"project":"testproj","kind":"decision","body":"그림: att:sha256:`+strings.Repeat("d", 64)+` n.png"}`)
	put("s:held2", `{"project":"testproj","kind":"decision","body":"파일: /x/raw2.txt"}`)
	before := len(r.h.judgments(model.JudgmentDecision))
	res := c.Flush(context.Background())
	if n := len(r.h.judgments(model.JudgmentDecision)) - before; n != 1 {
		t.Fatalf("보류 줄 뒤 att 줄이 같은 재생에서 안 나갔다(판단 %d): %s", n, res.Detail)
	}
	es, _ := c.Outbox.List()
	if len(es) != 2 || es[0].Tries != 0 {
		t.Fatalf("보류 줄이 남지 않았거나 횟수를 셌다: %+v", es)
	}
	if _, o := r.h.run("", "doctor"); !strings.Contains(o, "보류한 아웃박스 줄 2건") {
		t.Fatalf("doctor 가 보류 줄을 안 짚는다:\n%s", o)
	}
	if code, o := r.h.run("", "attach", "--send-held", "s:held"); code != 0 {
		t.Fatalf("send-held(%d):\n%s", code, o)
	}
	es, _ = c.Outbox.List()
	if len(es) != 1 || es[0].Key != "s:held2" {
		t.Fatalf("고른 줄 하나만 나가야 한다: %+v", es)
	}
}
