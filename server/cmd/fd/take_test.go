package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/lang"
	"github.com/kweiza/flightdeck/internal/mcpsrv"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/service"
	"github.com/kweiza/flightdeck/internal/store"
	"github.com/kweiza/flightdeck/internal/window"
)

// `fd pick --take` 의 파서: 항목 하나와만 선다. 반납 · 묶음과 섞이거나 항목이 없으면 거절하고(사유는 judge.TakeOneItem 하나), 항목 자리표시는
// 어떤 갈래에서도 서버로 가지 않는다.
func TestPickTakeParserTakesExactlyOneItem(t *testing.T) {
	if pa, msg, code := parsePickArgs([]string{"x-1", "--take"}); code != 0 || !pa.take || !slices.Equal(pa.ids, []string{"x-1"}) {
		t.Fatalf("항목 하나 + --take = %+v %q %d", pa, msg, code)
	}
	if pa, _, code := parsePickArgs([]string{"--take", "--project", "p", "x-1"}); code != 0 || !pa.take || pa.project != "p" {
		t.Fatalf("플래그 먼저 = %+v %d", pa, code)
	}
	for _, args := range [][]string{
		{"--take"},
		{"a", "b", "--take"},
		{"a", "--take", "--leave", "놓는다"},
		{"--take", "--leave", ""},
		{"--leave", "놓는다", "--take"},
	} {
		_, msg, code := parsePickArgs(args)
		if code != 2 || !strings.Contains(msg, judge.TakeOneItem) {
			t.Errorf("%q = %d %q - take 는 항목 하나와만", args, code, msg)
		}
	}
	// 영어로 옮긴 틀의 자리표시(<item>)도 같은 꼴이다 - 카탈로그가 옮긴 그대로를 잰다.
	en := strings.Fields(lang.English.Text(judge.TakeCommand("", "")))
	enItem := en[2]
	if enItem == judge.ItemPlaceholder || !judge.PlaceholderArg(enItem) {
		t.Fatalf("영어 틀의 항목 자리표시 %q", enItem)
	}
	for _, args := range [][]string{{judge.ItemPlaceholder, "--take"}, {judge.ItemPlaceholder}, {"a", judge.ItemPlaceholder}, {enItem, "--take"}, {"a", enItem}} {
		if _, msg, code := parsePickArgs(args); code != 2 || !strings.Contains(msg, "자리표시") {
			t.Errorf("%q = %d %q - 항목 자리표시는 서버로 가지 않는다", args, code, msg)
		}
	}
}

// 넘겨받기의 칠 명령(judge.TakeCommand)과 보드의 앞 대화 카드 줄(judge.PriorConversationClaimAdvice)이 싣는 넘겨받기 명령은 셸로 나눠 실제
// 파서에 넣으면 같은 항목 · 프로젝트의 --take 로 돌아온다(공백 · 작은따옴표 · 한글 프로젝트). 넘겨받기가 회수보다 먼저 실린다. 항목을 모르는
// 틀은 파서가 거절한다(셸은 자리표시를 리다이렉트로 읽어 거기서 멈춘다 - 틀은 셸을 거치지 않고 낱말로 나눠 잰다).
func TestTakeCommandRoundTripsThroughThePickParser(t *testing.T) {
	takeOf := func(adv string) string {
		t.Helper()
		_, rest, ok := strings.Cut(adv, "넘겨받는다: ")
		cmd, _, ok2 := strings.Cut(rest, " · ")
		if !ok || !ok2 || !strings.HasPrefix(cmd, "fd pick ") {
			t.Fatalf("안내에 넘겨받기 명령이 없다: %q", adv)
		}
		if strings.Index(adv, cmd) > strings.Index(adv, "fd claim release") {
			t.Fatalf("넘겨받기가 회수보다 뒤에 실렸다: %q", adv)
		}
		return cmd
	}
	for _, c := range []struct{ project, item string }{{"p q", "it-s"}, {"한글", "a/b"}, {"it's", "x-1"}} {
		banner := mcpsrv.PredecessorClaimsLines([]service.PredecessorClaim{{ConversationClaim: store.ConversationClaim{Project: c.project,
			Item: c.item, Label: c.item, Card: "card"}}})
		_, rest, _ := strings.Cut(banner, "`")
		bannerCmd, _, _ := strings.Cut(rest, "`")
		for _, cmd := range []string{judge.TakeCommand(c.project, c.item), takeOf(judge.PriorConversationClaimAdvice(c.project, c.item)), bannerCmd} {
			w := shellWords(t, cmd)
			if len(w) < 1 || w[0] != "pick" {
				t.Fatalf("머리가 다르다: %q", w)
			}
			pa, msg, code := parsePickArgs(w[1:])
			if code != 0 || !pa.take || pa.project != c.project || !slices.Equal(pa.ids, []string{c.item}) || pa.leaving {
				t.Fatalf("파서 왕복(%q) = %+v %q %d", cmd, pa, msg, code)
			}
		}
	}
	// 항목을 모르는 틀(보드 줄의 꼴 - 끼울 값이 파서가 못 읽는 꼴도 같다): 낱말로 나눠 넣으면 파서가 거절한다.
	for _, item := range []string{"", "-x", "a b\n"} {
		cmd := takeOf(judge.PriorConversationClaimAdvice("p", item))
		w := strings.Fields(strings.TrimPrefix(cmd, "fd "))
		if _, msg, code := parsePickArgs(w[1:]); code != 2 || !strings.Contains(msg, judge.ItemPlaceholder) {
			t.Fatalf("틀 %q = %d %q - 서버로 가면 안 된다", cmd, code, msg)
		}
	}
}

// 라우트가 없다는 거절(옛 서버의 평문 404 · no_route 404 · 405)만 「이 서버는 --take 를 모른다」로 옮긴다. fd 꼴 404(없는 항목 · 카드)와 넘겨받기
// 거절 409 는 서버 글 그대로다.
func TestTakeRouteFailureSeparatesTheOldServerFromAMissingItem(t *testing.T) {
	for _, c := range []struct {
		status int
		code   string
		moved  bool
	}{
		{404, "", true}, {404, judge.NoRouteCode, true}, {405, "", true},
		{404, "not_found", false}, {404, "item_not_found", false}, {409, "take_refused", false}, {409, "nothing_to_take", false},
	} {
		in := &APIError{Status: c.status, Code: c.code, Message: "서버 글"}
		out, moved := takeRouteFailure(in, "p", "x")
		var ae *APIError
		if moved != c.moved || !errorsAs(out, &ae) {
			t.Fatalf("%d %q: moved %v", c.status, c.code, moved)
		}
		if c.moved != (ae.Code == takeUnsupported) || c.moved == strings.Contains(ae.Message, "서버 글") {
			t.Errorf("%d %q → %+v", c.status, c.code, ae)
		}
		if c.moved && !strings.Contains(ae.Guidance, judge.ReclaimCommand("p", "x")) {
			t.Errorf("옛 서버 처방에 사람 회수 명령이 없다: %q", ae.Guidance)
		}
	}
	if out, moved := takeRouteFailure(nil, "p", "x"); out != nil || moved {
		t.Fatalf("오류 없음 = %v %v", out, moved)
	}
}

// newTakeRig 는 기기 토큰 계정 원장(PG) 위의 하네스와, 시험 프로세스를 하네스 창으로 삼은 좌표다(훅 · CLI 가 같은 창을 잰다).
func newTakeRig(t *testing.T) (*harness, map[string]string, window.Key) {
	t.Helper()
	h := newHarness(t)
	pid := os.Getpid()
	started, err := window.LaunchedOf(pid)
	if err != nil {
		t.Skipf("이 플랫폼은 프로세스 시작 시각을 못 읽는다: %v", err)
	}
	prev := harnessProcOf
	harnessProcOf = func(*App) (int, string) { return pid, started }
	t.Cleanup(func() { harnessProcOf = prev })
	at := time.Now().UTC().Format(model.StampLayout)
	tok, err := auth.NewToken(auth.DeviceToken)
	if err != nil {
		t.Fatal(err)
	}
	db := h.st.DB()
	if _, err := db.Exec(`INSERT INTO account(id, login, display_name, role, created_at) VALUES ('owner','owner','owner','admin',$1)`, at); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO machine(id, hostname, first_seen, last_seen, account_id, name, token_hash, token_prefix)
		VALUES ('m-a','m-a',$1,$1,'owner','m-a',$2,$3)`, at, auth.Hash(tok), auth.Prefix(tok)); err != nil {
		t.Fatal(err)
	}
	h.down()
	h.mode = auth.ModeAccounts
	h.up()
	cwd := t.TempDir()
	t.Chdir(cwd) // 훅 페이로드의 cwd 와 CLI 의 cwd 가 같은 워크트리 좌표다
	env := inboxEnv(h, map[string]string{"FD_TOKEN": tok})
	app := newApp(envOf(env), quietLogger(), cwd, nil)
	return h, env, spaced(window.Key{MachineID: app.machine, ClaudePID: pid, Started: started})
}

// launch 는 이 창의 SessionStart 훅 한 번이다(source: startup · clear).
func launch(t *testing.T, h *harness, env map[string]string, cc, source string) {
	t.Helper()
	cwd, _ := os.Getwd()
	payload, _ := json.Marshal(map[string]string{"session_id": cc, "cwd": cwd, "hook_event_name": "SessionStart", "source": source})
	if code, out := h.runEnv(env, string(payload), "hook", "session-start", "--harness", "claude"); code != 0 || strings.Contains(out, "세션 등록에 실패") {
		t.Fatalf("%s(%s): %d %s", source, cc, code, out)
	}
}

// as 는 그 대화(cc)의 CLI 환경이다(언어 lg - 빈 글이면 기본).
func as(env map[string]string, cc, lg string) map[string]string {
	e := map[string]string{}
	for k, v := range env {
		e[k] = v
	}
	e["CLAUDE_CODE_SESSION_ID"] = cc
	if lg != "" {
		e[lang.EnvKey] = lg
	}
	return e
}

// ★ 본체: 실제 CLI → 시험 PG 서버. 첫 대화가 집은 선점을 /clear 뒤의 다음 대화가 `fd pick <id> --take` 로 넘겨받는다 - 선점 행이 새 대화의
// 카드로 옮고, 성공 사건(claim.reclaim{via:take}) · 판단이 하나씩 남는다. 그 앞의 일반 pick 은 증표를 실어 409 에 넘겨받기 한 줄이 선다.
func TestPickTakeHandsTheClaimOverAfterClear(t *testing.T) {
	h, env, _ := newTakeRig(t)
	launch(t, h, env, "cc-first", "startup")
	if code, out := h.runEnv(as(env, "cc-first", ""), "", "add", "--id", "tk-1", "--title", "넘길 일", "--body", "본문"); code != 0 {
		t.Fatalf("add: %s", out)
	}
	if code, out := h.runEnv(as(env, "cc-first", ""), "", "pick", "tk-1"); code != 0 {
		t.Fatalf("첫 대화의 pick: %s", out)
	}
	launch(t, h, env, "cc-after-clear", "clear")
	db := h.st.DB()
	holderCC := func() string {
		t.Helper()
		var cc string
		if err := db.QueryRow(`SELECT s.cc_session_id FROM claim c JOIN session s ON s.id = c.session_id
			WHERE c.item_id = 'tk-1' AND c.released_at IS NULL`).Scan(&cc); err != nil {
			t.Fatal(err)
		}
		return cc
	}
	// 일반 pick 은 남의 선점으로 거절되고, 증표를 실었으니 처방에 넘겨받기 한 줄이 선다.
	code, out := h.runEnv(as(env, "cc-after-clear", ""), "", "pick", "tk-1")
	if code == 0 || !strings.Contains(out, judge.TakeAdvice(h.project, "tk-1")) {
		t.Fatalf("일반 pick 의 409 에 넘겨받기 한 줄이 없다(rc %d):\n%s", code, out)
	}
	if got := holderCC(); got != "cc-first" {
		t.Fatalf("거절된 pick 뒤 점유 대화 = %q", got)
	}
	code, out = h.runEnv(as(env, "cc-after-clear", ""), "", "pick", "tk-1", "--take")
	if code != 0 || !strings.Contains(out, "넘겨받음: 이 창의 앞 대화가 쥔 선점을 넘겨받았다") {
		t.Fatalf("넘겨받기 rc %d:\n%s", code, out)
	}
	if got := holderCC(); got != "cc-after-clear" {
		t.Fatalf("넘겨받기 뒤 점유 대화 = %q", got)
	}
	var takes, judgments int
	if err := db.QueryRow(`SELECT
		(SELECT count(*) FROM event WHERE kind = 'claim.reclaim' AND payload::jsonb->>'via' = 'take' AND payload::jsonb->>'item' = 'tk-1'),
		(SELECT count(*) FROM judgment j JOIN judgment_link l ON l.judgment_id = j.id WHERE l.target_id = 'tk-1' AND j.title LIKE '선점 인수(take)%')`).
		Scan(&takes, &judgments); err != nil {
		t.Fatal(err)
	}
	if takes != 1 || judgments != 1 {
		t.Fatalf("성공 사건 %d · 판단 %d, want 1 · 1", takes, judgments)
	}
	// 다시 치면 재개다(이미 이 대화의 선점) - 성공 사건이 늘지 않는다.
	if code, out := h.runEnv(as(env, "cc-after-clear", ""), "", "pick", "tk-1", "--take"); code != 0 || !strings.Contains(out, "재개") {
		t.Fatalf("두 번째 넘겨받기 rc %d:\n%s", code, out)
	}
}

// 영어(FD_LANG=en)의 넘겨받기 성공 출력은 한글이 0자다(넘겨받은 카드 줄 · 성공 사유 포함).
func TestPickTakeEnglishHasNoHangul(t *testing.T) {
	h, env, _ := newTakeRig(t)
	launch(t, h, env, "cc-first", "startup")
	if code, out := h.runEnv(as(env, "cc-first", ""), "", "add", "--id", "tk-en", "--title", "Hand over", "--body", "Body.", "--path", "src/x.go"); code != 0 {
		t.Fatalf("add: %s", out)
	}
	if code, out := h.runEnv(as(env, "cc-first", ""), "", "pick", "tk-en"); code != 0 {
		t.Fatalf("pick: %s", out)
	}
	launch(t, h, env, "cc-after-clear", "clear")
	code, out := h.runEnv(as(env, "cc-after-clear", "en"), "", "pick", "tk-en", "--take")
	if code != 0 || !strings.Contains(out, "Taken over:") {
		t.Fatalf("rc %d:\n%s", code, out)
	}
	// 넘겨받기가 낸 머리 묶음(머리줄 · 넘겨받은 카드 줄 · 사유 · 큐 - 첫 빈 줄까지)을 잰다. 그 뒤의 항목 본문 · 연결된 판단(원장 값) · 겹침
	// 줄은 일반 pick 과 같은 표면이다.
	head, _, _ := strings.Cut(out, "\n\n")
	if !strings.Contains(head, "Why: took item tk-en over") {
		t.Fatalf("머리 묶음에 성공 사유가 없다:\n%s", out)
	}
	for _, line := range strings.Split(head, "\n") {
		if lang.HasHangul(line) {
			t.Errorf("영어 출력에 한글: %q", line)
		}
	}
	if strings.Contains(out, "연결된 판단") {
		t.Errorf("연결된 판단 머리가 안 옮겨졌다:\n%s", out)
	}
}

// 증표가 없으면(창을 못 가림 · 증표 파일 없음 · 다른 서버가 발급한 증표) 요청을 하나도 보내지 않는다 - 세션 열기 · 아웃박스 비우기 포함.
// 처방은 사람 회수 명령이고 영어로도 한글 0자다.
func TestPickTakeWithoutProofSendsNothing(t *testing.T) {
	var hits atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		http.Error(w, "unexpected", http.StatusTeapot)
	}))
	t.Cleanup(srv.Close)
	state := t.TempDir()
	base := map[string]string{"FD_URL": srv.URL, "FD_STATE_DIR": state, "FD_PROJECT": "p", "FD_LOG": "error",
		"CLAUDE_CODE_SESSION_ID": "cc-x", "HOME": t.TempDir()}
	pid := os.Getpid()
	started, err := window.LaunchedOf(pid)
	if err != nil {
		t.Skipf("이 플랫폼은 프로세스 시작 시각을 못 읽는다: %v", err)
	}
	prev := harnessProcOf
	t.Cleanup(func() { harnessProcOf = prev })
	app := newApp(envOf(base), quietLogger(), t.TempDir(), nil)
	k := spaced(window.Key{MachineID: app.machine, ClaudePID: pid, Started: started})
	// 다른 서버가 발급한 증표 파일(범위가 이 서버 기준 URL 이 아니다).
	writeForeign := func() {
		t.Helper()
		f := wcredFile{V: wcredV, MachineID: k.MachineID, ClaudePID: k.ClaudePID, ClaudeStarted: k.Started,
			Window: windowIDOf(k), Scope: credScope("https://other.invalid"), Cred: "fdw_" + strings.Repeat("A", 43), Host: testBoot()}
		raw, _ := json.Marshal(f)
		dir := filepath.Join(state, wcredDirName)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, k.FileName()), raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []struct {
		name  string
		proc  func(*App) (int, string)
		setup func()
	}{
		{"창을 못 가림", func(*App) (int, string) { return 0, "" }, func() {}},
		{"증표 파일 없음", func(*App) (int, string) { return pid, started }, func() {}},
		{"다른 서버의 증표", func(*App) (int, string) { return pid, started }, writeForeign},
	} {
		harnessProcOf = c.proc
		c.setup()
		for _, lg := range []string{"", "en"} {
			e := map[string]string{}
			for k, v := range base {
				e[k] = v
			}
			if lg != "" {
				e[lang.EnvKey] = lg
			}
			var out strings.Builder
			code := run([]string{"pick", "tk-1", "--take"}, envOf(e), strings.NewReader(""), &out, io.Discard)
			if code == 0 || hits.Load() != 0 {
				t.Fatalf("%s(%q): rc %d · 요청 %d:\n%s", c.name, lg, code, hits.Load(), out.String())
			}
			if lg == "" && (!strings.Contains(out.String(), "이 창을 증명할 증표가 없다") || !strings.Contains(out.String(), judge.ReclaimCommand("p", "tk-1"))) {
				t.Fatalf("%s: 처방이 다르다:\n%s", c.name, out.String())
			}
			if lg == "en" {
				for _, line := range strings.Split(out.String(), "\n") {
					if lang.HasHangul(line) {
						t.Errorf("%s: 영어 출력에 한글 %q", c.name, line)
					}
				}
			}
		}
	}
}

// 섞인 판: 넘겨받기 경로가 없는 옛 서버(화면 Fallback 의 평문 404 - 실제 http.NotFound 응답)면 「이 서버는 --take 를 모른다」 한 줄이고
// 원장은 그대로다(옛 서버가 빈 항목을 선점하는 길이 없다). 같은 서버의 fd 꼴 404(없는 항목)는 다른 글이다.
func TestPickTakeOnAnOldServerSaysItDoesNotKnowTake(t *testing.T) {
	h, env, k := newTakeRig(t)
	launch(t, h, env, "cc-first", "startup")
	if code, out := h.runEnv(as(env, "cc-first", ""), "", "add", "--id", "tk-old", "--title", "t", "--body", "b"); code != 0 {
		t.Fatalf("add: %s", out)
	}
	if code, out := h.runEnv(as(env, "cc-first", ""), "", "pick", "tk-old"); code != 0 {
		t.Fatalf("pick: %s", out)
	}
	launch(t, h, env, "cc-after-clear", "clear")
	// 옛 서버 흉내: 넘겨받기 경로만 평문 404(그 밖은 같은 서버로 넘긴다).
	target, _ := url.Parse(h.srv.URL)
	proxy := httputil.NewSingleHostReverseProxy(target)
	var takeHits atomic.Int64
	old := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/take") {
			takeHits.Add(1)
			http.NotFound(w, r)
			return
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(old.Close)
	oldEnv := as(env, "cc-after-clear", "")
	oldEnv["FD_URL"] = old.URL
	// 증표 범위는 서버 주소에 묶인다 - 같은 증표를 그 주소의 범위로 옮겨 적는다(창 증명이 서는 요청이 옛 서버에 닿게).
	path := filepath.Join(h.state, wcredDirName, k.FileName())
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var f wcredFile
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatal(err)
	}
	f.Scope = credScope(old.URL)
	raw, _ = json.Marshal(f)
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	ledger := func() (string, int) {
		t.Helper()
		var cc string
		var n int
		if err := h.st.DB().QueryRow(`SELECT (SELECT s.cc_session_id FROM claim c JOIN session s ON s.id = c.session_id
			WHERE c.item_id = 'tk-old' AND c.released_at IS NULL),
			(SELECT count(*) FROM event WHERE kind LIKE 'item.%' OR kind LIKE 'claim.%' OR kind = 'judgment')`).Scan(&cc, &n); err != nil {
			t.Fatal(err)
		}
		return cc, n
	}
	holder, events := ledger()
	code, out := h.runEnv(oldEnv, "", "pick", "tk-old", "--take")
	if code == 0 || takeHits.Load() != 1 || !strings.Contains(out, "이 서버는 --take 를 모른다") ||
		!strings.Contains(out, judge.ReclaimCommand(h.project, "tk-old")) {
		t.Fatalf("옛 서버 rc %d · 경로 %d:\n%s", code, takeHits.Load(), out)
	}
	if got, n := ledger(); got != holder || got != "cc-first" || n != events {
		t.Fatalf("옛 서버의 넘겨받기가 원장을 바꿨다: 점유 %q(앞 %q) · 사건 %d(앞 %d)", got, holder, n, events)
	}
	// 영어로도 같은 갈래이고 한글이 0자다(옛 서버 처방이 사람 회수 한 줄을 삼켜 한국어 원문으로 되돌아가지 않는다).
	code, out = h.runEnv(as(oldEnv, "cc-after-clear", "en"), "", "pick", "tk-old", "--take")
	if code == 0 || takeHits.Load() != 2 || !strings.Contains(out, "does not know --take") || lang.HasHangul(out) {
		t.Fatalf("영어 옛 서버 rc %d · 경로 %d:\n%s", code, takeHits.Load(), out)
	}
	// 같은 새 서버의 fd 꼴 404(없는 항목)는 「모른다」가 아니다(증표 범위를 그 서버로 되돌린다).
	f.Scope = credScope(h.srv.URL)
	raw, _ = json.Marshal(f)
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	code, out = h.runEnv(as(env, "cc-after-clear", ""), "", "pick", "tk-none", "--take")
	if code == 0 || strings.Contains(out, "--take 를 모른다") || !strings.Contains(out, "404") {
		t.Fatalf("없는 항목 rc %d:\n%s", code, out)
	}
}

// 넘겨받기 거절(409 take_refused)은 서버의 사유 · 처방을 그대로 낸다: 앞 대화가 /clear 뒤 신호를 냈으면(옛 MCP 흉내) holder_signaled 와 그
// 처방, 사람 회수 명령.
func TestPickTakeRefusalCarriesTheServerGuidance(t *testing.T) {
	h, env, _ := newTakeRig(t)
	launch(t, h, env, "cc-first", "startup")
	if code, out := h.runEnv(as(env, "cc-first", ""), "", "add", "--id", "tk-sig", "--title", "t", "--body", "b"); code != 0 {
		t.Fatalf("add: %s", out)
	}
	if code, out := h.runEnv(as(env, "cc-first", ""), "", "pick", "tk-sig"); code != 0 {
		t.Fatalf("pick: %s", out)
	}
	launch(t, h, env, "cc-after-clear", "clear")
	var holder string
	if err := h.st.DB().QueryRow(`SELECT session_id FROM claim WHERE item_id = 'tk-sig' AND released_at IS NULL`).Scan(&holder); err != nil {
		t.Fatal(err)
	}
	// 옛 MCP 가 /clear 뒤 옛 대화의 카드로 신호를 낸다.
	if err := h.svc.Beat(t.Context(), holder, model.SignalMCP, nil); err != nil {
		t.Fatal(err)
	}
	code, out := h.runEnv(as(env, "cc-after-clear", ""), "", "pick", "tk-sig", "--take")
	reason, guidance := judge.TakeRefusal(judge.TakeHolderSignaled, h.project, "tk-sig")
	if code == 0 || !strings.Contains(out, reason) || !strings.Contains(out, guidance) || !strings.Contains(out, judge.ReclaimCommand(h.project, "tk-sig")) {
		t.Fatalf("거절 rc %d:\n%s", code, out)
	}
	// 쥔 쪽 거절이라 409 글에 쥔 대화의 끝 관측 한 줄이 실린다(같은 창에 다음 대화가 들어와 그 창을 떠났다).
	if !strings.Contains(out, "그 창을 떠났다(같은 창에 다음 대화)") {
		t.Fatalf("넘겨받기 거절에 끝 관측이 없다:\n%s", out)
	}
}

func errorsAs(err error, target **APIError) bool {
	ae, ok := err.(*APIError)
	if ok {
		*target = ae
	}
	return ok
}

// MCP(운영 REST 백엔드): 그 창의 좌표(mcpBackend.win - 기동 때 지은 것)의 증표를 실어 pick(item_id, take: true)가 넘겨받는다. 그 앞의 일반
// pick 은 증표를 실어 409 처방에 넘겨받기 한 줄이 선다. 창을 못 지은 MCP 는 보내기 전에 거절한다(원장 변화 0).
func TestMCPPickTakeHandsTheClaimOverAfterClear(t *testing.T) {
	h, env, k := newTakeRig(t)
	launch(t, h, env, "cc-first", "startup")
	if code, out := h.runEnv(as(env, "cc-first", ""), "", "add", "--id", "tk-mcp", "--title", "t", "--body", "b"); code != 0 {
		t.Fatalf("add: %s", out)
	}
	if code, out := h.runEnv(as(env, "cc-first", ""), "", "pick", "tk-mcp"); code != 0 {
		t.Fatalf("pick: %s", out)
	}
	launch(t, h, env, "cc-after-clear", "clear")
	dir := filepath.Join(t.TempDir(), h.project)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	menv := as(env, "cc-after-clear", "")
	menv["CLAUDE_PROJECT_DIR"] = dir
	rigOn := func(e map[string]string, win window.Key) *mcpRig {
		app := newApp(envOf(e), quietLogger(), dir, strings.NewReader(""))
		be := newMCPBackend(app)
		be.win = win
		return &mcpRig{srv: mcpsrv.New(be, quietLogger(), mcpsrv.WithEnv(envOf(e)), mcpsrv.WithCwd(dir, nil), mcpsrv.WithHostname("mcp-test-host", nil))}
	}
	rig := func(win window.Key) *mcpRig { return rigOn(menv, win) }
	holderCC := func() string {
		t.Helper()
		var cc string
		if err := h.st.DB().QueryRow(`SELECT s.cc_session_id FROM claim c JOIN session s ON s.id = c.session_id
			WHERE c.item_id = 'tk-mcp' AND c.released_at IS NULL`).Scan(&cc); err != nil {
			t.Fatal(err)
		}
		return cc
	}
	// 창을 못 지은 MCP: 보내기 전 거절.
	text, isErr := mcpText(t, mcpServe(t, rig(window.Key{}), mcpCall("pick", map[string]any{"item_id": "tk-mcp", "take": true}))[0])
	if !isErr || !strings.Contains(text, "이 창을 증명할 증표가 없다") || holderCC() != "cc-first" {
		t.Fatalf("창 없는 MCP take(isErr %v):\n%s", isErr, text)
	}
	// 섞인 판: 넘겨받기 경로가 없는 옛 서버(평문 404)면 MCP 도 「--take 를 모른다」 한 줄이고 원장은 그대로다(apiError 의 take_unsupported →
	// RefusedError 렌더). 증표 범위는 서버 주소에 묶이므로 그 주소의 범위로 옮겨 적었다가 되돌린다.
	target, _ := url.Parse(h.srv.URL)
	fwd := httputil.NewSingleHostReverseProxy(target)
	old := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		if strings.HasSuffix(q.URL.Path, "/take") {
			http.NotFound(w, q)
			return
		}
		fwd.ServeHTTP(w, q)
	}))
	t.Cleanup(old.Close)
	credPath := filepath.Join(h.state, wcredDirName, k.FileName())
	rescope := func(url string) {
		t.Helper()
		raw, err := os.ReadFile(credPath)
		if err != nil {
			t.Fatal(err)
		}
		var f wcredFile
		if err := json.Unmarshal(raw, &f); err != nil {
			t.Fatal(err)
		}
		f.Scope = credScope(url)
		raw, _ = json.Marshal(f)
		if err := os.WriteFile(credPath, raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	oldEnv := map[string]string{}
	for k, v := range menv {
		oldEnv[k] = v
	}
	oldEnv["FD_URL"] = old.URL
	rescope(old.URL)
	text, isErr = mcpText(t, mcpServe(t, rigOn(oldEnv, k), mcpCall("pick", map[string]any{"item_id": "tk-mcp", "take": true}))[0])
	if !isErr || !strings.Contains(text, "이 서버는 --take 를 모른다") || !strings.Contains(text, judge.ReclaimCommand(h.project, "tk-mcp")) ||
		holderCC() != "cc-first" {
		t.Fatalf("옛 서버의 MCP take(isErr %v):\n%s", isErr, text)
	}
	rescope(h.srv.URL)
	r := rig(k)
	frames := mcpServe(t, r, mcpCall("pick", map[string]any{"item_id": "tk-mcp"}), mcpCall("pick", map[string]any{"item_id": "tk-mcp", "take": true}))
	// 일반 pick 409(claim_held)는 MCP 응답에도 넘겨받기 한 줄과 쥔 대화의 끝 관측(그 창을 떠났다)을 싣는다.
	if text, isErr := mcpText(t, frames[0]); !isErr || !strings.Contains(text, judge.TakeAdvice(h.project, "tk-mcp")) ||
		!strings.Contains(text, "그 창을 떠났다(같은 창에 다음 대화)") {
		t.Fatalf("일반 pick 409 에 넘겨받기 한 줄이 없다(isErr %v):\n%s", isErr, text)
	}
	if text, isErr := mcpText(t, frames[1]); isErr || !strings.Contains(text, "넘겨받음: 이 창의 앞 대화가 쥔 선점을 넘겨받았다") {
		t.Fatalf("MCP take(isErr %v):\n%s", isErr, text)
	}
	if got := holderCC(); got != "cc-after-clear" {
		t.Fatalf("MCP take 뒤 점유 대화 = %q", got)
	}
}

// ★ 결과 모름의 재문의를 실제 서버의 멱등 재생과 맞물려 잰다(PG 왕복): 첫 세션 열기의 응답을 프록시가 머리 · 본문 앞 몫만 넘기고 끊으면 훅은
// 같은 키 · 같은 본문 바이트로 한 번 더 묻고, 서버는 재생으로 같은 증표를 준다 - 파일의 증표가 원장 지문과 맞고, 창은 하나 · 폐기 0 이며,
// 다음 띄움은 그 증표로 증명된다.
func TestSessionStartReplayKeepsTheWindowThroughACutResponse(t *testing.T) {
	h, env, k := newTakeRig(t)
	var mu sync.Mutex
	var bodies [][]byte
	var keys []string
	cut := true
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		body, _ := io.ReadAll(q.Body)
		req, _ := http.NewRequestWithContext(q.Context(), q.Method, h.srv.URL+q.URL.RequestURI(), bytes.NewReader(body))
		req.Header = q.Header.Clone()
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		out, _ := io.ReadAll(resp.Body)
		open := q.Method == http.MethodPost && q.URL.Path == "/api/v1/sessions"
		mu.Lock()
		drop := open && cut
		if open {
			bodies, keys = append(bodies, body), append(keys, q.Header.Get("Idempotency-Key"))
			cut = false
		}
		mu.Unlock()
		if drop { // 서버는 처리했다 - 응답의 머리와 본문 앞 몫만 넘기고 끊는다
			c, buf, err := w.(http.Hijacker).Hijack()
			if err != nil {
				return
			}
			fmt.Fprintf(buf, "HTTP/1.1 %d %s\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s", resp.StatusCode,
				http.StatusText(resp.StatusCode), len(out), out[:len(out)/2])
			_ = buf.Flush()
			c.Close()
			return
		}
		for name, vs := range resp.Header {
			w.Header()[name] = vs
		}
		w.WriteHeader(resp.StatusCode)
		_, _ = w.Write(out)
	}))
	t.Cleanup(proxy.Close)
	env["FD_URL"] = proxy.URL
	launch(t, h, env, "cc-first", "startup")
	mu.Lock()
	if len(keys) != 2 || keys[0] == "" || keys[0] != keys[1] || !bytes.Equal(bodies[0], bodies[1]) {
		mu.Unlock()
		t.Fatalf("재문의: 키 %v · 같은 본문 바이트 %v", keys, len(bodies) == 2 && bytes.Equal(bodies[0], bodies[1]))
	}
	mu.Unlock()
	raw, err := os.ReadFile(filepath.Join(env["FD_STATE_DIR"], wcredDirName, k.FileName()))
	if err != nil {
		t.Fatalf("증표 파일: %v", err)
	}
	var f wcredFile
	if err := json.Unmarshal(raw, &f); err != nil || !wcredShape(f.Cred) {
		t.Fatalf("증표 파일 꼴: %v %q", err, raw)
	}
	db := h.st.DB()
	count := func(q string, args ...any) int {
		t.Helper()
		var n int
		if err := db.QueryRow(q, args...).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if n := count(`SELECT count(*) FROM conversation_window WHERE cred_sha = $1 AND revoked_seq IS NULL`, auth.Hash(f.Cred)); n != 1 ||
		count(`SELECT count(*) FROM conversation_window`) != 1 {
		t.Fatalf("재생된 증표의 창 %d 행 · 창 %d 행", n, count(`SELECT count(*) FROM conversation_window`))
	}
	launch(t, h, env, "cc-next", "clear")
	if n := count(`SELECT count(*) FROM conversation_window WHERE revoked_seq IS NOT NULL`); n != 0 {
		t.Fatalf("다음 띄움 뒤 폐기 %d", n)
	}
	if n := count(`SELECT count(*) FROM conversation_visit WHERE cc_session_id = 'cc-next' AND window_id IS NOT NULL`); n != 1 {
		t.Fatalf("다음 띄움의 증명된 방문 %d 행", n)
	}
}

// ★ 증표 파일에 이 대화의 방문이 없으면(이 대화의 띄움 응답을 못 받았다) 넘겨받기를 보내지 않는다 - 서버는 방문 순번 없는 넘겨받기를 받지
// 않고, 다른 대화의 방문 번호를 실으면 그 대화의 방문으로 넘겨받는 꼴이 된다. 선점 · 사건은 그대로다. 같은 창의 일반 pick 도 방문이 없으면
// 증표 칸을 싣지 않는다(claimProof - 셋이 함께만 나간다).
func TestPickTakeWithoutThisConversationsVisitSendsNoTake(t *testing.T) {
	h, env, k := newTakeRig(t)
	launch(t, h, env, "cc-first", "startup")
	if code, out := h.runEnv(as(env, "cc-first", ""), "", "add", "--id", "tk-1", "--title", "넘길 일", "--body", "본문"); code != 0 {
		t.Fatalf("add: %s", out)
	}
	if code, out := h.runEnv(as(env, "cc-first", ""), "", "pick", "tk-1"); code != 0 {
		t.Fatalf("첫 대화의 pick: %s", out)
	}
	launch(t, h, env, "cc-after-clear", "clear")
	app := newApp(envOf(env), quietLogger(), t.TempDir(), nil)
	path := filepath.Join(agentRoot(app.env, homeDir(app.env)), wcredDirName, k.FileName())
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var f wcredFile
	if err := json.Unmarshal(raw, &f); err != nil || f.visitOf("cc-after-clear") == 0 {
		t.Fatalf("전제: 띄움이 이 대화의 방문을 파일에 적었어야 한다(%v): %+v", err, f.Visits)
	}
	f.Visits = slices.DeleteFunc(f.Visits, func(v wcredVisit) bool { return v.CC == "cc-after-clear" })
	raw, _ = json.Marshal(f)
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	db := h.st.DB()
	var before int
	_ = db.QueryRow(`SELECT count(*) FROM event WHERE kind LIKE 'item.claim%' OR kind = 'claim.reclaim'`).Scan(&before)
	code, out := h.runEnv(as(env, "cc-after-clear", ""), "", "pick", "tk-1", "--take")
	if code == 0 || !strings.Contains(out, takeNoVisit) {
		t.Fatalf("방문 없는 넘겨받기 rc %d:\n%s", code, out)
	}
	var after int
	_ = db.QueryRow(`SELECT count(*) FROM event WHERE kind LIKE 'item.claim%' OR kind = 'claim.reclaim'`).Scan(&after)
	var holder string
	if err := db.QueryRow(`SELECT s.cc_session_id FROM claim c JOIN session s ON s.id = c.session_id
		WHERE c.item_id = 'tk-1' AND c.released_at IS NULL`).Scan(&holder); err != nil || holder != "cc-first" || after != before {
		t.Fatalf("보내지 않은 넘겨받기 뒤 점유 %q(%v) · 사건 %d → %d", holder, err, before, after)
	}
	// 일반 pick 은 증표 칸 없이 나가 넘겨받기 한 줄이 안 선다.
	if code, out := h.runEnv(as(env, "cc-after-clear", ""), "", "pick", "tk-1"); code == 0 || strings.Contains(out, judge.TakeAdvice(h.project, "tk-1")) {
		t.Fatalf("방문 없는 일반 pick rc %d - 넘겨받기 한 줄이 서면 안 된다:\n%s", code, out)
	}
}
