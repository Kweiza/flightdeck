package main

import (
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/service"
)

// TestInboxSeam 은 `fd inbox` · `fd inbox ack` 가 실제 서버 조립(새 수신함 view · 손 확인 라우트 · 인가)을 끝까지 지나는지 잰다: 계정 기기
// 토큰이면 미확인 알림 줄이 나오고 손 확인 · 두 번째 손 확인이 갈리며, 공용 토큰은 403 한 줄(종료 1)이다 - 옛 서버로 오인하지 않는다.
func TestInboxSeam(t *testing.T) {
	const shared = "harness-shared-token"
	h := newHarnessAuth(t, shared)
	h.env["FD_TOKEN"] = shared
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
