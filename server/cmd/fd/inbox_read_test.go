package main

import (
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/service"
)

// ownerInbox 는 하네스 원장에 계정 owner · 그 기기 m-o(기기 토큰) · 카드 card 의 owner 몫 미확인 알림 하나를 심고, 그 기기 토큰의 환경과
// 알림 id 를 낸다(하네스 서버는 공용 토큰 shared 로 세운다).
func ownerInbox(t *testing.T, h *harness) (map[string]string, int64) {
	t.Helper()
	dev, err := auth.NewToken(auth.DeviceToken)
	if err != nil {
		t.Fatal(err)
	}
	at := time.Now().UTC().Format("2006-01-02T15:04:05.000000Z")
	for _, q := range []string{
		`INSERT INTO account(id, login, display_name, role, created_at) VALUES ('owner', 'owner', 'owner', 'admin', '` + at + `')`,
		`INSERT INTO machine(id, hostname, first_seen, last_seen, account_id, name, token_hash, token_prefix)
		 VALUES ('m-o', 'm-o', '` + at + `', '` + at + `', 'owner', 'm-o', '` + auth.Hash(dev) + `', '` + auth.Prefix(dev) + `')`,
	} {
		if _, err := h.st.DB().Exec(q); err != nil {
			t.Fatalf("준비 실패: %v", err)
		}
	}
	h.addItem("card")
	var id int64
	if err := h.st.DB().QueryRow(`INSERT INTO notification(project, item_id, kind, rule, ring_by, created_at)
		VALUES ($1, 'card', 'comment', 'creator', 'outside', $2) RETURNING id`, h.project, at).Scan(&id); err != nil {
		t.Fatal(err)
	}
	if _, err := h.st.DB().Exec(`INSERT INTO notification_target(notification_id, account_id, project, item_id) VALUES ($1, 'owner', $2, 'card')`,
		id, h.project); err != nil {
		t.Fatal(err)
	}
	asOwner := maps.Clone(h.env)
	asOwner["FD_TOKEN"] = dev
	return asOwner, id
}

// TestInboxSeam 은 `fd inbox` · `fd inbox ack` 가 실제 서버 조립(새 수신함 view · 손 확인 라우트 · 인가)을 끝까지 지나는지 잰다: 계정 기기
// 토큰이면 미확인 알림 줄이 나오고 손 확인 · 두 번째 손 확인이 갈리며, 공용 토큰은 403 한 줄(종료 1)이다 - 옛 서버로 오인하지 않는다.
// 하네스의 세션 변수가 단서라 fd inbox 는 그 대화를 for_cc 로 싣는다 - 계정 토큰은 그 대화의 세션을 연 뒤 읽고(없으면 서버 404), 공용 토큰은
// 세션을 열지 않는다(세션 행이 없어도 계정 없는 원장의 안내가 먼저 온다 - 읽기는 세션 행을 찾지 않는다).
func TestInboxSeam(t *testing.T) {
	const shared = "harness-shared-token"
	h := newHarnessAuth(t, shared)
	h.env["FD_TOKEN"] = shared
	asOwner, id := ownerInbox(t, h)
	if code, out := h.runEnv(asOwner, "", "open"); code != 0 {
		t.Fatalf("fd open rc=%d:\n%s", code, out)
	}

	code, out := h.runEnv(asOwner, "", "inbox")
	mustContain(t, "fd inbox", out, "수신함 · 프로젝트 "+h.project+" · 계정 owner", "미확인 알림 1건", fmt.Sprintf("#%d 댓글 · card 「제목」", id))
	if code != 0 {
		t.Fatalf("fd inbox rc=%d:\n%s", code, out)
	}
	code, out = h.runEnv(asOwner, "", "inbox", "--json")
	if code != 0 || !strings.Contains(out, `"version":2`) {
		t.Fatalf("fd inbox --json rc=%d:\n%s", code, out)
	}
	code, out = h.runEnv(asOwner, "", "inbox", "ack", fmt.Sprintf("#%d", id))
	if code != 0 || !strings.Contains(out, fmt.Sprintf("알림 #%d 을 확인으로 쳤다", id)) {
		t.Fatalf("fd inbox ack rc=%d:\n%s", code, out)
	}
	code, out = h.runEnv(asOwner, "", "inbox", "ack", fmt.Sprint(id))
	if code != 0 || !strings.Contains(out, fmt.Sprintf("알림 #%d 은 이미 확인됐다(손 확인 · ", id)) {
		t.Fatalf("두 번째 ack rc=%d:\n%s", code, out)
	}
	if code, out = h.runEnv(asOwner, "", "inbox"); code != 0 || !strings.Contains(out, "미확인 알림 없음") {
		t.Fatalf("확인 뒤 fd inbox rc=%d:\n%s", code, out)
	}
	if code, out = h.runEnv(asOwner, "", "inbox", "ack", "999999"); code != 1 || !strings.Contains(out, "404 not_found") {
		t.Fatalf("없는 알림 ack rc=%d:\n%s", code, out)
	}
	// 계정 없는 원장(공용 토큰): 알림 표면의 403 은 막다른 오류 줄이 아니라 보드 수신함을 대는 한 줄이다(종료 2 - P10).
	for _, args := range [][]string{{"inbox"}, {"inbox", "ack", fmt.Sprint(id)}} {
		if code, out = h.run("", args...); code != 2 || strings.TrimSpace(out) != accountlessInbox {
			t.Fatalf("공용 토큰 fd %v rc=%d:\n%s", args, code, out)
		}
	}
	for _, args := range [][]string{{"inbox", "ack"}, {"inbox", "ack", "x"}, {"inbox", "extra"}} {
		if code, out := h.runEnv(asOwner, "", args...); code != 2 {
			t.Fatalf("%v rc=%d:\n%s", args, code, out)
		}
	}
}

// TestInboxAgainstAnOldServer 는 옛 서버(view 를 모르고 버린다 · 알림 라우트가 없다)를 만나면 종료 2 와 옛 수신함 안내 한 줄인지 잰다.
// 옛 응답의 실제 꼴(inbox · legacy 배열)만 옛 서버로 친다 - `{}` 는 형식 오류(종료 1)다.
func TestInboxAgainstAnOldServer(t *testing.T) {
	for _, c := range []struct {
		name, body string
		status     int
		args       []string
		code       int
		want       string
	}{
		{"옛 수신함", `{"inbox":[],"legacy":[]}`, 200, []string{"inbox"}, 2, oldServerInbox},
		{"빈 객체", `{}`, 200, []string{"inbox"}, 1, "수신함 응답 형식 오류다"},
		{"라우트 없음", `{"error":{"code":"no_route","message":"그런 표면이 없다"}}`, 404, []string{"inbox", "ack", "3"}, 2, oldServerInbox},
		{"평문 404", `404 page not found`, 404, []string{"inbox", "ack", "3"}, 2, oldServerInbox},
		{"남의 알림", `{"error":{"code":"not_found","message":"그런 알림이 없다"}}`, 404, []string{"inbox", "ack", "3"}, 1, "404 not_found"},
		{"인증", `{"error":{"code":"unauthorized","message":"x"}}`, 401, []string{"inbox"}, 1, "401 unauthorized"},
	} {
		t.Run(c.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(c.status)
				fmt.Fprint(w, c.body)
			}))
			defer srv.Close()
			home := t.TempDir()
			env := map[string]string{"FD_URL": srv.URL, "FD_STATE_DIR": home + "/state", "FD_PROJECT": "p", "FD_LOG": "error", "HOME": home,
				"FD_TOKEN": "tok"}
			var out, errb strings.Builder
			code := run(c.args, envOf(env), strings.NewReader(""), &out, &errb)
			if code != c.code || !strings.Contains(out.String(), c.want) {
				t.Fatalf("rc=%d (기대 %d):\n%s", code, c.code, out.String())
			}
		})
	}
}

func TestParseInboxResponseVerdicts(t *testing.T) {
	full := `{"version":2,"project":"p","at":"2026-01-01T00:00:00Z","account":"kim","notifications":{"unacked":0,"items":[]},"returned":[],"human_notes":[]}`
	for _, c := range []struct {
		raw  string
		want inboxVerdict
	}{
		{full, inboxNew},
		{`{"inbox":[],"legacy":[]}`, inboxOld},
		{`{"inbox":[{"x":1}],"legacy":[],"machine":"m"}`, inboxOld},
		{`{}`, inboxMalformed},
		{`{"inbox":[]}`, inboxMalformed},
		{`{"inbox":{},"legacy":[]}`, inboxMalformed},
		{`[]`, inboxMalformed},
		{full[:40], inboxMalformed},
		{strings.Replace(full, `"version":2`, `"version":3`, 1), inboxMalformed},
		{strings.Replace(full, `,"returned":[]`, ``, 1), inboxMalformed},
		{strings.Replace(full, `"items":[]`, `"items":null`, 1), inboxMalformed},
		{strings.Replace(full, `,"human_notes":[]`, `,"human_notes":{}`, 1), inboxMalformed},
		// 판 2 의 필수 칸은 있고 꼴이 맞아야 한다(P8): 없는 칸 · 다른 타입 · 미확인 수가 실린 줄보다 작은 응답은 형식 오류다.
		{strings.Replace(full, `"project":"p",`, ``, 1), inboxMalformed},
		{strings.Replace(full, `"project":"p"`, `"project":7`, 1), inboxMalformed},
		{strings.Replace(full, `"at":"2026-01-01T00:00:00Z",`, ``, 1), inboxMalformed},
		{strings.Replace(full, `"account":"kim"`, `"account":null`, 1), inboxMalformed},
		{strings.Replace(full, `"version":2`, `"version":"2"`, 1), inboxMalformed},
		{strings.Replace(full, `"unacked":0,`, ``, 1), inboxMalformed},
		{strings.Replace(full, `"unacked":0`, `"unacked":"0"`, 1), inboxMalformed},
		{strings.Replace(full, `"notifications":{"unacked":0,"items":[]}`, `"notifications":null`, 1), inboxMalformed},
		{strings.Replace(full, `"unacked":0,"items":[]`, `"unacked":0,"items":[{"id":1,"item":"x"}]`, 1), inboxMalformed},
		{strings.Replace(full, `"unacked":0,"items":[]`, `"unacked":1,"items":[{"id":1,"item":"x"}]`, 1), inboxNew},
		{strings.Replace(full, `"unacked":0,"items":[]`, `"unacked":5,"items":[{"id":1,"item":"x"}]`, 1), inboxNew},
	} {
		if _, got := ParseInboxResponse([]byte(c.raw)); got != c.want {
			t.Errorf("%s → %v (기대 %v)", c.raw, got, c.want)
		}
	}
}

func TestOldServerStatus(t *testing.T) {
	for _, c := range []struct {
		status int
		code   string
		want   bool
	}{
		{404, "no_route", true}, {404, "", true}, {405, "", true},
		{404, "not_found", false}, {403, "notification_forbidden", false}, {400, "bad_view", false}, {500, "", false},
	} {
		if got := OldServerStatus(&APIError{Status: c.status, Code: c.code}); got != c.want {
			t.Errorf("%d %q → %v", c.status, c.code, got)
		}
	}
	if v := JudgeOffline(CmdInbox); v.Mode != OfflineRefuse || !strings.Contains(v.Reason, "지금 원장의 사실") {
		t.Errorf("미도달 처방 = %+v", v)
	}
}

// 수신함 글: 끼운 제목 · 노트는 제어 문자를 걷고 자른다(한 줄 - 터미널 탈출 문자를 그대로 안 낸다). 미확인 줄 · 돌아온 카드 · 사람 노트.
func TestRenderInboxAndAckLine(t *testing.T) {
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	in := service.InboxNotifications{Version: 2, Project: "p", Account: "kim",
		Notifications: service.InboxNotifyPart{Unacked: 3, Items: []model.Notification{
			{ID: 41, Project: "p", Item: "card-x", Title: "제목\x1b[31m빨강\n둘째 줄", Kind: "comment", CreatedAt: now.Add(-3 * time.Minute)},
			{ID: 40, Project: "p", Item: "card-y", Title: "맡김", Kind: "ask", CreatedAt: now.Add(-time.Hour)},
		}},
		Returned: []service.InboxReturned{{Project: "p", Item: "card-x", Title: "제목", HumanState: "status:human-done",
			Notes: []service.InboxHumanNote{{Body: "골랐다: A"}}}},
		HumanNotes: []service.InboxHumanNote{{Project: "p", Item: "card-x", Body: "골랐다: A", At: now.Add(-2 * time.Minute)}},
	}
	got := RenderInbox(in, now)
	for _, want := range []string{
		"수신함 · 프로젝트 p · 계정 kim\n",
		"미확인 알림 3건 - 처리 흔적(note · pick · amend · finish)을 남기면 저절로 확인된다(열린 물은 차례의 답은 pick · finish 만), 손 확인은 fd inbox ack <id>\n",
		"  #41 댓글 · card-x 「제목 [31m빨강 둘째 줄」 · ",
		"  #40 맡긴 일 · card-y 「맡김」 · ",
		"  … 1건 더 - ",
		"사람 차례에서 돌아온 카드 1장\n  card-x [했어] 「제목」 · 사람 노트: 「골랐다: A」\n",
		"최근 사람 노트 1건\n  card-x · ",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("수신함 글에 %q 가 없다:\n%s", want, got)
		}
	}
	if strings.ContainsAny(got, "\x1b") || strings.Contains(got, "—") || strings.Contains(got, "–") {
		t.Errorf("제어 문자 · 긴 대시가 남았다:\n%q", got)
	}
	if got := RenderInbox(service.InboxNotifications{Project: "p", Account: "kim"}, now); !strings.Contains(got, "미확인 알림 없음") {
		t.Errorf("빈 수신함:\n%s", got)
	}
	// 줄 하나라도 수신함 프로젝트 밖이면(루트에서 읽어 멤버 카드가 섞였다) 모든 카드를 project/item 으로 낸다(P14) - 같은 id 를 가른다.
	for name, mix := range map[string]func(*service.InboxNotifications){
		"알림 줄":   func(m *service.InboxNotifications) { m.Notifications.Items[1].Project = "p/sub" },
		"돌아온 카드": func(m *service.InboxNotifications) { m.Returned[0].Project = "p/sub" },
		"사람 노트":  func(m *service.InboxNotifications) { m.HumanNotes[0].Project = "p/sub" },
	} {
		m := in
		m.Notifications.Items = slices.Clone(in.Notifications.Items)
		m.Returned, m.HumanNotes = slices.Clone(in.Returned), slices.Clone(in.HumanNotes)
		mix(&m)
		got := RenderInbox(m, now)
		if !strings.Contains(got, "  #41 댓글 · p/card-x 「") || strings.Contains(got, " · card-x ") || strings.Contains(got, "  card-x ") {
			t.Errorf("%s 섞임 - 좌표가 project/item 이 아니다:\n%s", name, got)
		}
	}
	acked := now.Add(-2 * time.Minute)
	for _, c := range []struct {
		r    service.NotifyAckResult
		want string
	}{
		{service.NotifyAckResult{Notification: model.Notification{ID: 41}}, "알림 #41 을 확인으로 쳤다"},
		{service.NotifyAckResult{Notification: model.Notification{ID: 41, AckedAt: &acked, AckVia: "claim"}, Unchanged: true},
			"알림 #41 은 이미 확인됐다(pick · 2분 전)"},
		// 처리됨 이름은 단정하지 않는다(P14): 세션 없는 닫기(화면 폐기 · 서버 닫기)는 「닫힘」, 세션의 닫기는 그렇게, 선점은 다른 계정의 것.
		{service.NotifyAckResult{Notification: model.Notification{ID: 41, HandledAt: &acked, HandledVia: "close"}, Unchanged: true},
			"알림 #41 은 이미 처리됐다(닫힘 · 2분 전)"},
		{service.NotifyAckResult{Notification: model.Notification{ID: 41, HandledAt: &acked, HandledVia: "close", HandledSession: "s1"},
			Unchanged: true}, "알림 #41 은 이미 처리됐다(세션의 닫기 · 2분 전)"},
		{service.NotifyAckResult{Notification: model.Notification{ID: 41, HandledAt: &acked, HandledVia: "claim", HandledSession: "s1"},
			Unchanged: true}, "알림 #41 은 이미 처리됐다(다른 계정의 pick · 2분 전)"},
	} {
		if got := AckLine(c.r, now); got != c.want {
			t.Errorf("%q (기대 %q)", got, c.want)
		}
	}
}

// inboxSpy 는 수신함 읽기(GET /api/v1/inbox)의 질의를 받아 두고 응답 바이트를 남긴다. old 면 옛 서버처럼 for_cc 를 버린 질의로 실제 서버를
// 부른다(그 응답에는 scope 가 없다 - 옛 서버의 실제 꼴).
type inboxSpy struct {
	mu      sync.Mutex
	old     atomic.Bool
	queries []string
	last    []byte
}

func (s *inboxSpy) wrap(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/api/v1/inbox" {
			next.ServeHTTP(w, r)
			return
		}
		s.mu.Lock()
		s.queries = append(s.queries, r.URL.RawQuery)
		s.mu.Unlock()
		if s.old.Load() {
			q := r.URL.Query()
			q.Del("for_cc") // 옛 서버는 모르는 질의 인자(for_cc · queue)를 버린다
			q.Del("queue")
			r.URL.RawQuery = q.Encode()
		}
		rec := httptest.NewRecorder()
		next.ServeHTTP(rec, r)
		s.mu.Lock()
		s.last = slices.Clone(rec.Body.Bytes())
		s.mu.Unlock()
		maps.Copy(w.Header(), rec.Header())
		w.WriteHeader(rec.Code)
		_, _ = w.Write(rec.Body.Bytes())
	})
}

func (s *inboxSpy) take() ([]string, []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	q, b := s.queries, s.last
	s.queries, s.last = nil, nil
	return q, b
}

// fd inbox 는 세션 단서로 부른 대화를 정해 for_cc 와 대기열 숨김 표지(queue=hide)로 싣는다: 단서가 없으면 안 싣고 글 머리에 계정 전체
// 열람이라고 적는다(--json 은 stderr). 하네스의 cc 단서는 세션 행을 찾지 않고 그대로 싣는다(그 대화의 행이 원장에 없으면 서버 404 - 이
// 워크트리에 행이 없어도 읽는다). FD_SESSION 은 id 로 찾아 그 행의 cc 를 싣고, 못 찾거나 cc 단서와 다른 대화거나 행에 대화가 없으면 읽지
// 않는다(요청 0, rc 1 - 깨운 세션이 몫을 못 가르면 목록을 내지 않는다). 실었는데 응답에 scope 가 없으면(옛 서버) 「가르지 않는다」 한
// 줄이고, --json 은 stdout 이 서버 응답 바이트 그대로 · 그 줄은 stderr 다.
func TestInboxCarriesTheCallingConversation(t *testing.T) {
	const shared = "harness-shared-token"
	h := newHarnessAuth(t, shared)
	h.env["FD_TOKEN"] = shared
	spy := &inboxSpy{}
	h.down()
	h.wrap = spy.wrap
	h.up()
	asOwner, _ := ownerInbox(t, h)
	noCue := maps.Clone(asOwner)
	delete(noCue, "CLAUDE_CODE_SESSION_ID")

	code, out := h.runEnv(noCue, "", "inbox")
	if qs, _ := spy.take(); code != 0 || len(qs) != 1 || strings.Contains(qs[0], "for_cc") || strings.Contains(qs[0], "queue") ||
		strings.Contains(out, unsplitInbox) || !strings.HasPrefix(out, wholeInbox+"\n") {
		t.Fatalf("단서 없음 rc=%d 질의 %q:\n%s", code, qs, out)
	}
	var wholeOut, wholeErr strings.Builder
	code = run([]string{"inbox", "--json"}, envOf(noCue), strings.NewReader(""), &wholeOut, &wholeErr)
	if _, body := spy.take(); code != 0 || wholeOut.String() != strings.TrimSpace(string(body))+"\n" || !strings.Contains(wholeErr.String(), wholeInbox) {
		t.Fatalf("단서 없음 --json rc=%d\nstdout %q\nstderr %q", code, wholeOut.String(), wholeErr.String())
	}

	code, out = h.runEnv(asOwner, "", "inbox")
	if qs, _ := spy.take(); code != 1 || len(qs) != 1 || !strings.Contains(qs[0], "for_cc=cc-session-uuid-1") ||
		!strings.Contains(out, "수신함을 못 읽었다(부른 대화 cc-sessi…): 404 not_found") {
		t.Fatalf("원장에 행이 없는 대화 rc=%d 질의 %q:\n%s", code, qs, out)
	}

	if code, out := h.runEnv(asOwner, "", "open"); code != 0 {
		t.Fatalf("fd open rc=%d:\n%s", code, out)
	}
	code, out = h.runEnv(asOwner, "", "inbox")
	if qs, _ := spy.take(); code != 0 || len(qs) != 1 || !strings.Contains(qs[0], "for_cc=cc-session-uuid-1&queue=hide") || strings.Contains(out, unsplitInbox) ||
		strings.Contains(out, wholeInbox) {
		t.Fatalf("부른 대화 rc=%d 질의 %q:\n%s", code, qs, out)
	}

	var sid string
	if err := h.st.DB().QueryRow(`SELECT id FROM session WHERE cc_session_id = 'cc-session-uuid-1'`).Scan(&sid); err != nil {
		t.Fatal(err)
	}
	byID := maps.Clone(noCue)
	byID["FD_SESSION"] = sid
	code, out = h.runEnv(byID, "", "inbox")
	if qs, _ := spy.take(); code != 0 || len(qs) != 1 || !strings.Contains(qs[0], "for_cc=cc-session-uuid-1") || strings.Contains(out, inboxNoConversation) {
		t.Fatalf("FD_SESSION 만 rc=%d 질의 %q:\n%s", code, qs, out)
	}
	inherited := maps.Clone(asOwner)
	inherited["FD_SESSION"], inherited["CLAUDE_CODE_SESSION_ID"] = sid, "cc-other-conversation"
	ghost := maps.Clone(noCue)
	ghost["FD_SESSION"] = "s-ghost"
	for name, env := range map[string]map[string]string{"물려받은 FD_SESSION": inherited, "없는 FD_SESSION": ghost} {
		code, out = h.runEnv(env, "", "inbox")
		if qs, _ := spy.take(); code != 1 || len(qs) != 0 || !strings.Contains(out, "수신함을 읽지 않았다(부른 대화를 못 정했다)") {
			t.Fatalf("%s rc=%d 질의 %q:\n%s", name, code, qs, out)
		}
	}
	if _, err := h.st.DB().Exec(`UPDATE session SET cc_session_id = '' WHERE id = $1`, sid); err != nil {
		t.Fatal(err)
	}
	for _, asJSON := range []bool{false, true} {
		args := []string{"inbox"}
		if asJSON {
			args = append(args, "--json")
		}
		var stdout, stderr strings.Builder
		code = run(args, envOf(byID), strings.NewReader(""), &stdout, &stderr)
		if qs, _ := spy.take(); code != 1 || len(qs) != 0 || !strings.Contains(stdout.String(), inboxNoConversation) ||
			!strings.Contains(stdout.String(), inboxNoConversationWayOut) || strings.Contains(stdout.String(), "미확인") {
			t.Fatalf("대화 없는 세션(--json %v) rc=%d 질의 %q\nstdout %q", asJSON, code, qs, stdout.String())
		}
	}
	if _, err := h.st.DB().Exec(`UPDATE session SET cc_session_id = 'cc-session-uuid-1' WHERE id = $1`, sid); err != nil {
		t.Fatal(err)
	}

	spy.old.Store(true)
	code, out = h.runEnv(asOwner, "", "inbox")
	if code != 0 || !strings.HasPrefix(out, unsplitInbox+"\n") || !strings.Contains(out, "미확인 알림 1건") {
		t.Fatalf("옛 서버 rc=%d:\n%s", code, out)
	}
	spy.take()
	var stdout, stderr strings.Builder
	code = run([]string{"inbox", "--json"}, envOf(asOwner), strings.NewReader(""), &stdout, &stderr)
	_, body := spy.take()
	if code != 0 || stdout.String() != strings.TrimSpace(string(body))+"\n" || strings.Contains(stdout.String(), unsplitInbox) ||
		!strings.Contains(stderr.String(), unsplitInbox) {
		t.Fatalf("옛 서버 --json rc=%d\nstdout %q\nbody %q\nstderr %q", code, stdout.String(), body, stderr.String())
	}
}

// 가른 수신함의 글: 받을 세션 없음 카드는 따로 묶고(pick 하면 맡는다), 숨긴 남의 몫은 수 한 줄, 읽기 상한에 닿으면 그 한 줄을 낸다(다음
// 읽기에 보인다고 약속하지 않는다). 미확인 수는 이 대화 몫으로 세고 계정 전체 수는 따로 적는다. scope 가 없으면(가르지 않은 수신함) 그 줄들이
// 없다.
func TestRenderInboxSplitScope(t *testing.T) {
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	in := service.InboxNotifications{Version: 2, Project: "p", Account: "kim",
		Returned: []service.InboxReturned{
			{Project: "p", Item: "mine", Title: "내 답", HumanState: "status:human-done", Share: judge.ShareMine},
			{Project: "p", Item: "orphan", Title: "주인 없음", HumanState: "status:human-done", Share: judge.ShareNoReceiver},
		},
		Scope: &service.InboxScope{ForCC: "cc-1", Split: true, Hidden: 3, NoReceiver: 1, Truncated: true}}
	got := RenderInbox(in, now)
	for _, want := range []string{
		"사람 차례에서 돌아온 카드 1장\n  mine [했어] 「내 답」\n",
		"받을 세션 없음 - pick 하면 맡는다 1장(물은 세션이 없거나 조용해졌다)\n  orphan [했어] 「주인 없음」\n",
		"이 대화의 몫만 보인다 - 살아 있는 다른 대화가 물은 카드 3장은 숨겼다(그 대화가 처리한다)\n",
		"몫을 가를 후보가 읽기 상한에 닿았다",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("가른 수신함 글에 %q 가 없다:\n%s", want, got)
		}
	}
	if strings.Contains(got, "다음 읽기") {
		t.Errorf("가른 수신함이 다음 읽기에 보인다고 약속한다:\n%s", got)
	}

	// 알림 칸의 미확인 수는 계정 전체다 - 가른 글은 이 대화 몫(scope.unacked)으로 세고, 가르지 않는 길(/api/v1/notifications)로 보내지 않는다
	note := model.Notification{ID: 41, Project: "p", Item: "mine", Title: "내 답", Kind: "comment", CreatedAt: now.Add(-time.Minute)}
	split := service.InboxNotifications{Version: 2, Project: "p", Account: "kim",
		Notifications: service.InboxNotifyPart{Unacked: 2, Items: []model.Notification{note}},
		Scope:         &service.InboxScope{ForCC: "cc-1", Split: true, Hidden: 1, Unacked: 1, HiddenNotifications: 1}}
	got = RenderInbox(split, now)
	for _, want := range []string{
		"미확인 알림 1건(이 대화 몫 - 계정 전체 2건) - ",
		"  #41 댓글 · mine 「내 답」",
		"카드 1장(미확인 알림 1건 포함)은 숨겼다(그 대화가 처리한다)\n",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("가른 알림 글에 %q 가 없다:\n%s", want, got)
		}
	}
	if strings.Contains(got, "/api/v1/notifications") || strings.Contains(got, "건 더") {
		t.Errorf("숨긴 남의 몫을 「더 있다」로 세어 가르지 않는 길로 보낸다:\n%s", got)
	}
	split.Scope.Unacked, split.Notifications.Items = 0, []model.Notification{}
	if got := RenderInbox(split, now); !strings.Contains(got, "이 대화 몫의 미확인 알림 없음(계정 전체 2건 - 숨긴 다른 대화의 몫 포함)\n") {
		t.Errorf("이 대화 몫이 0 인 글:\n%s", got)
	}
	split.Scope.Unacked, split.Scope.HiddenNotifications, split.Notifications.Unacked = 3, 0, 3
	split.Notifications.Items = []model.Notification{note}
	if got := RenderInbox(split, now); !strings.Contains(got, "  … 2건 더(이 대화 몫 - 표시 상한 밖)\n") || strings.Contains(got, "/api/v1/notifications") ||
		strings.Contains(got, "계정 전체") {
		t.Errorf("표시 상한 밖의 이 대화 몫:\n%s", got)
	}

	in.Scope = nil
	in.Returned[1].Share = ""
	if got := RenderInbox(in, now); strings.Contains(got, "받을 세션 없음") || strings.Contains(got, "숨겼다") || strings.Contains(got, "읽기 상한") ||
		!strings.Contains(got, "사람 차례에서 돌아온 카드 2장") {
		t.Errorf("가르지 않은 수신함 글:\n%s", got)
	}
}

// 대기열 숨김(queue=hide)을 받은 수신함의 글: 숨긴 「받을 세션 없음」 카드는 목록 없이 수 한 줄(미확인 수가 있으면 함께)이고, 넘겨받은 카드의
// 돌아온 줄에는 앞 맥락이 없다는 꼬리가 붙는다(보드 넘기기 · 대기열에서 맡음). 숨긴 카드가 없으면 그 줄이 없다(옛 서버 - 표지를 버리고 묶음을
// 낸 응답도 같다).
func TestRenderInboxQueueAndHanded(t *testing.T) {
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	in := service.InboxNotifications{Version: 2, Project: "p", Account: "kim",
		Returned: []service.InboxReturned{
			{Project: "p", Item: "b", Title: "보드", HumanState: "status:human-done", Share: judge.ShareMine, Handed: judge.HandedBoard},
			{Project: "p", Item: "q", Title: "맡음", HumanState: "status:human-ask", Share: judge.ShareMine, Handed: judge.HandedPick},
			{Project: "p", Item: "o", Title: "그대로", HumanState: "status:human-done", Share: judge.ShareMine},
		},
		Scope: &service.InboxScope{ForCC: "cc-1", Split: true, Queued: 2, QueuedNotifications: 3}}
	got := RenderInbox(in, now)
	for _, want := range []string{
		"  b [했어] 「보드」 · 넘겨받음(보드) - 이 대화에는 앞 맥락이 없다, 카드 본문 · 판단부터 읽어라\n",
		"  q [맡긴 일] 「맡음」 · 넘겨받음(대기열에서 맡음) - 이 대화에는 앞 맥락이 없다, 카드 본문 · 판단부터 읽어라\n",
		"  o [했어] 「그대로」\n",
		"대기열(받을 세션 없음) 2장 · 미확인 3건 - 이 대화 몫이 아니다. 맡으려면 fd board 에서 보고 pick\n",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("대기열 · 넘겨받음 글에 %q 가 없다:\n%s", want, got)
		}
	}
	in.Scope.QueuedNotifications = 0
	if got := RenderInbox(in, now); !strings.Contains(got, "대기열(받을 세션 없음) 2장 - 이 대화 몫이 아니다. 맡으려면 fd board 에서 보고 pick\n") {
		t.Errorf("미확인 없는 대기열 줄:\n%s", got)
	}
	in.Scope.Queued = 0
	if got := RenderInbox(in, now); strings.Contains(got, "대기열(받을 세션 없음)") {
		t.Errorf("숨긴 대기열 카드가 없는데 대기열 줄이 있다:\n%s", got)
	}
}
