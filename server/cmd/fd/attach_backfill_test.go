package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/attach"
	"github.com/kweiza/flightdeck/internal/service"
	"github.com/kweiza/flightdeck/internal/store"
)

// fd attach --backfill 끝-끝: 열린 항목의 옛 경로 줄을 --root 안 파일만 올려 att 줄로 바꾸고, 마른 실행은 첨부 요청 · 쓰기가 0 이며, 닫힌 항목 ·
// --root 밖 줄은 그대로이고, 목록을 읽은 뒤 본문이 바뀐 항목은 덮지 않는다. 기본 대상은 이 계정 · 이 기기가 쓴 본문뿐이다.

// legacyItem 은 자동 첨부를 끈 채 옛 경로 줄 본문의 항목을 만든다(이관 전 본문 흉내).
func (r *attRig) legacyItem(t *testing.T, id, body string) {
	t.Helper()
	r.h.env[attachSwitchEnv] = "0"
	defer func() { r.h.env[attachSwitchEnv] = "1" }()
	if code, o := r.h.run(body, "add", "--id", id, "--title", id, "--body", "-"); code != 0 {
		t.Fatalf("add %s:\n%s", id, o)
	}
	if r.h.item(id).Body != body {
		t.Fatal("전제: 옛 본문이 그대로 들어가야 한다")
	}
}

func (r *attRig) amendPosts() int {
	r.cnt.mu.Lock()
	defer r.cnt.mu.Unlock()
	n := 0
	for _, b := range r.cnt.posts {
		if strings.Contains(b, "expected_body_sha256") {
			n++
		}
	}
	return n
}

func (r *attRig) postCount() int {
	r.cnt.mu.Lock()
	defer r.cnt.mu.Unlock()
	return len(r.cnt.posts)
}

func (r *attRig) exec(t *testing.T, q string, args ...any) {
	t.Helper()
	if _, err := r.h.st.DB().Exec(q, args...); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
}

// foreignWriter 는 계정 acc(없으면 만든다)의 기기 machine 세션으로 그 항목을 만든 것처럼 원장의 쓴 주체를 바꾼다.
func (r *attRig) foreignWriter(t *testing.T, id, acc, machine string) {
	t.Helper()
	at := time.Now().UTC().Format("2006-01-02T15:04:05.000000Z")
	r.exec(t, `INSERT INTO account(id, login, display_name, role, created_at) VALUES ($1,$1,$1,'member',$2) ON CONFLICT DO NOTHING`, acc, at)
	r.exec(t, `INSERT INTO machine(id, hostname, first_seen, last_seen, account_id, name) VALUES ($1,$1,$2,$2,$3,$1) ON CONFLICT DO NOTHING`, machine, at, acc)
	sess := "sess-" + id
	r.exec(t, `INSERT INTO session(id, project, machine_id, worktree, cc_session_id, opened_at, account_id) VALUES ($1,$2,$3,'/w/'||$1,$1,$4,$5)`,
		sess, r.h.project, machine, at, acc)
	r.exec(t, `UPDATE item SET created_by = $1, created_session = $2 WHERE project = $3 AND id = $4`, acc, sess, r.h.project, id)
}

func TestBackfillDryRunThenApply(t *testing.T) {
	r := newAttRig(t)
	img := pngBytes(3000, 9)
	p := r.file(t, r.root, "old/a.png", img)
	outside := filepath.Join(t.TempDir(), "b.png")
	if err := os.WriteFile(outside, pngBytes(100, 2), 0o600); err != nil {
		t.Fatal(err)
	}
	body := "옛 카드\n그림: " + p + "\n그림: " + outside
	r.legacyItem(t, "bf-open", body)
	r.legacyItem(t, "bf-shut", "그림: "+p)
	r.exec(t, `UPDATE item SET state = 'done' WHERE project = $1 AND id = 'bf-shut'`, r.h.project)
	h0, p0, _ := r.cnt.snap()
	posts0 := r.postCount()

	code, o := r.h.run("", "attach", "--backfill", "--root", r.root)
	if code != 0 {
		t.Fatalf("마른 실행 %d:\n%s", code, o)
	}
	mustContain(t, "마른 실행 머리", o, "마른 실행", "서버 "+r.h.srv.URL, "프로젝트 "+r.h.project)
	mustContain(t, "대상 수", o, "열린 항목 1개")
	mustContain(t, "올릴 것", o, "올릴 것: 그림 a.png")
	mustContain(t, "밖 줄", o, "그대로: 그림 "+outside)
	if h, pu, _ := r.cnt.snap(); h != h0 || pu != p0 || r.postCount() != posts0 {
		t.Fatalf("마른 실행이 요청했다: HEAD %d→%d PUT %d→%d POST %d→%d", h0, h, p0, pu, posts0, r.postCount())
	}
	if r.h.item("bf-open").Body != body {
		t.Fatal("마른 실행이 본문을 바꿨다")
	}

	code, o = r.h.run("", "attach", "--backfill", "--root", r.root, "--apply")
	if code != 0 {
		t.Fatalf("고침 %d:\n%s", code, o)
	}
	mustContain(t, "고침", o, "고쳤다(개정", "끝: 고침 1 · 건너뜀 0 · 실패 0")
	got := r.h.item("bf-open").Body
	want := "옛 카드\n그림: att:sha256:" + shaOf(img) + " a.png\n그림: " + outside
	if got != want {
		t.Fatalf("고친 본문:\n%s\nwant:\n%s", got, want)
	}
	if r.h.item("bf-shut").Body != "그림: "+p {
		t.Fatal("닫힌 항목을 고쳤다")
	}
	if b := r.fetch(t, shaOf(img)); string(b) != string(img) {
		t.Fatal("서버 바이트가 파일과 다르다")
	}
	// 다시 돌리면 남은 것은 --root 밖 줄뿐이라 바꿀 것이 없다(개정 0).
	before := r.amendPosts()
	if code, o = r.h.run("", "attach", "--backfill", "--root", r.root, "--apply"); code != 0 || r.amendPosts() != before {
		t.Fatalf("두 번째 고침이 또 개정했다(%d):\n%s", code, o)
	}
}

// 남이 쓴 본문(다른 계정 · 같은 계정의 다른 기기 · 남이 본문을 바꾼 개정)은 기본에서 건너뛰고(그 파일 HEAD · PUT 0), --item 으로 하나씩 보고
// --body-sha 로 본 본문을 확인할 때만 고친다.
func TestBackfillSkipsBodiesWrittenByOthers(t *testing.T) {
	r := newAttRig(t)
	mine := pngBytes(700, 1)
	theirs := pngBytes(800, 2)
	pm := r.file(t, r.root, "mine.png", mine)
	pt := r.file(t, r.root, "theirs.png", theirs)
	r.legacyItem(t, "bf-mine", "그림: "+pm)
	r.legacyItem(t, "bf-acct", "그림: "+pt)
	r.legacyItem(t, "bf-dev", "그림: "+pt)
	r.legacyItem(t, "bf-rev", "그림: "+pt)
	r.foreignWriter(t, "bf-acct", "acc-b", "m-b")
	r.foreignWriter(t, "bf-dev", store.OwnerAccountID, "m-other")
	r.exec(t, `INSERT INTO item_revision(project, item_id, rev, at, title, body, paths, reason, author)
		VALUES ($1, 'bf-rev', 1, '2026-01-01T00:00:00.000000Z', 'bf-rev', '그 전 본문', '[]', '남', 'acc-b')`, r.h.project)
	h0, p0, _ := r.cnt.snap()

	code, o := r.h.run("", "attach", "--backfill", "--root", r.root, "--apply")
	if code != 0 {
		t.Fatalf("기본 고침 %d:\n%s", code, o)
	}
	mustContain(t, "다른 계정", o, "bf-acct", "건너뜀 - 남이 쓴 본문(acc-b)")
	mustContain(t, "다른 기기", o, "건너뜀 - 남이 쓴 본문(acc-a · 다른 기기)")
	mustContain(t, "남의 개정", o, "건너뜀 - 남이 쓴 본문(acc-b)")
	mustContain(t, "요약", o, "끝: 고침 1 · 건너뜀 3 · 실패 0")
	if h, pu, _ := r.cnt.snap(); h != h0+1 || pu != p0+1 {
		t.Fatalf("남의 본문 파일도 보냈다: HEAD %d→%d PUT %d→%d", h0, h, p0, pu)
	}
	if !strings.HasPrefix(r.h.item("bf-mine").Body, "그림: att:sha256:"+shaOf(mine)) {
		t.Fatalf("내 본문을 안 고쳤다: %s", r.h.item("bf-mine").Body)
	}
	for _, id := range []string{"bf-acct", "bf-dev", "bf-rev"} {
		if r.h.item(id).Body != "그림: "+pt {
			t.Fatalf("%s 를 고쳤다", id)
		}
	}

	// 하나씩: 마른 실행은 계획과 본문 해시를 보이고, --apply 만으로는 거절(1, 요청 0), 본 해시를 주면 고친다.
	sha := store.BodyDigest("그림: " + pt)
	code, o = r.h.run("", "attach", "--backfill", "--root", r.root, "--item", "bf-acct")
	if code != 0 {
		t.Fatalf("--item 마른 실행 %d:\n%s", code, o)
	}
	mustContain(t, "--item 계획", o, "본문 "+sha[:12], "남이 쓴 본문(acc-b)", "올릴 것: 그림 theirs.png")
	h1, p1, _ := r.cnt.snap()
	if code, o = r.h.run("", "attach", "--backfill", "--root", r.root, "--item", "bf-acct", "--apply"); code != 1 ||
		!strings.Contains(o, "--body-sha "+sha[:12]) {
		t.Fatalf("해시 없이 남의 본문을 고치려 했다(%d):\n%s", code, o)
	}
	if code, o = r.h.run("", "attach", "--backfill", "--root", r.root, "--item", "bf-acct", "--body-sha", strings.Repeat("0", 12), "--apply"); code != 1 ||
		!strings.Contains(o, "본 뒤 바뀌었다") {
		t.Fatalf("다른 해시로 고치려 했다(%d):\n%s", code, o)
	}
	if h, pu, _ := r.cnt.snap(); h != h1 || pu != p1 || r.h.item("bf-acct").Body != "그림: "+pt {
		t.Fatal("거절했는데 요청 · 고침이 났다")
	}
	if code, o = r.h.run("", "attach", "--backfill", "--root", r.root, "--item", "bf-acct", "--body-sha", sha[:12], "--apply"); code != 0 {
		t.Fatalf("본 해시로 고침 %d:\n%s", code, o)
	}
	if !strings.HasPrefix(r.h.item("bf-acct").Body, "그림: att:sha256:"+shaOf(theirs)) || r.h.item("bf-dev").Body != "그림: "+pt {
		t.Fatal("--item 하나만 고쳐야 한다")
	}
	if code, o = r.h.run("", "attach", "--backfill", "--root", r.root, "--item", "없는-항목"); code != 1 || !strings.Contains(o, "대상이 아니다") {
		t.Fatalf("없는 항목 %d:\n%s", code, o)
	}
}

// 목록을 읽은 뒤 남이 본문을 고치면 backfill 은 409 를 받고 덮지 않는다. 보내는 본문은 자동 첨부를 다시 지나지 않아, 바뀐 본문과 안 맞는
// 남은 경로 줄(--root 밖 · 평소 허용 attach_roots 안)이 HEAD · PUT 되지 않는다.
func TestBackfillDoesNotOverwriteConcurrentEdit(t *testing.T) {
	r := newAttRig(t)
	only := filepath.Join(t.TempDir(), "only")
	in := r.file(t, only, "c.png", pngBytes(500, 6))
	out := r.file(t, r.root, "d.png", pngBytes(600, 7)) // --root 밖, 서버 항목 attach_roots 안
	r.legacyItem(t, "bf-race", "그림: "+in+"\n그림: "+out)
	r.h.down()
	inner := r.cnt.wrap
	r.h.wrap = func(next http.Handler) http.Handler {
		h := inner(next)
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			if req.Method == http.MethodPut && strings.HasPrefix(req.URL.Path, "/api/v1/attachments/") {
				r.exec(t, `UPDATE item SET body = '남이 고침' WHERE project = $1 AND id = 'bf-race'`, r.h.project)
			}
			h.ServeHTTP(w, req)
		})
	}
	r.h.up()
	h0, p0, _ := r.cnt.snap()
	code, o := r.h.run("", "attach", "--backfill", "--root", only, "--apply")
	if code != 1 {
		t.Fatalf("충돌인데 %d:\n%s", code, o)
	}
	mustContain(t, "덮지 않음", o, "덮지 않았다(amend_body_changed)")
	if r.h.item("bf-race").Body != "남이 고침" {
		t.Fatal("남이 고친 본문을 덮었다")
	}
	if h, pu, _ := r.cnt.snap(); h != h0+1 || pu != p0+1 {
		t.Fatalf("--root 밖 파일까지 보냈다: HEAD %d→%d PUT %d→%d", h0, h, p0, pu)
	}
}

// 목록 라우트를 모르는 서버(옛 판)면 쓰기 전에 멈추고, 목록 뒤 옛 판으로 되돌아가 조건부 개정 경로가 없으면 쓰기가 실패한다(덮지 않는다).
func TestBackfillStopsOnOldServer(t *testing.T) {
	r := newAttRig(t)
	p := r.file(t, r.root, "d.png", pngBytes(500, 8))
	r.legacyItem(t, "bf-old", "그림: "+p)
	gone := legacyItemsPath
	r.h.down()
	inner := r.cnt.wrap
	r.h.wrap = func(next http.Handler) http.Handler {
		h := inner(next)
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			if req.URL.Path == gone {
				http.NotFound(w, req)
				return
			}
			h.ServeHTTP(w, req)
		})
	}
	r.h.up()
	h0, p0, _ := r.cnt.snap()
	code, o := r.h.run("", "attach", "--backfill", "--root", r.root, "--apply")
	if code != 1 {
		t.Fatalf("옛 서버인데 %d:\n%s", code, o)
	}
	mustContain(t, "옛 판", o, "옛 판")
	if h, pu, _ := r.cnt.snap(); h != h0 || pu != p0 || r.amendPosts() != 0 || r.h.item("bf-old").Body != "그림: "+p {
		t.Fatal("옛 서버에 썼다")
	}

	gone = conditionalAmendPath("bf-old")
	code, o = r.h.run("", "attach", "--backfill", "--root", r.root, "--apply")
	if code != 1 || !strings.Contains(o, "조건부 개정을 모른다(옛 판)") || r.h.item("bf-old").Body != "그림: "+p {
		t.Fatalf("조건부 개정 경로가 없는데 %d:\n%s", code, o)
	}
}

// 올리기가 서버 · 전송 사유로 실패하면(507 용량) 항목별 사유와 비영 종료다(본문이 그대로라 예전에는 0 이었다).
func TestBackfillTransferFailureExitsNonZero(t *testing.T) {
	r := newAttRig(t)
	p := r.file(t, r.root, "q.png", pngBytes(500, 3))
	r.legacyItem(t, "bf-full", "그림: "+p)
	r.h.down()
	inner := r.cnt.wrap
	r.h.wrap = func(next http.Handler) http.Handler {
		h := inner(next)
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			if req.Method == http.MethodPut && strings.HasPrefix(req.URL.Path, "/api/v1/attachments/") {
				w.WriteHeader(http.StatusInsufficientStorage)
				return
			}
			h.ServeHTTP(w, req)
		})
	}
	r.h.up()
	code, o := r.h.run("", "attach", "--backfill", "--root", r.root, "--apply")
	if code != 1 {
		t.Fatalf("전송 실패인데 %d:\n%s", code, o)
	}
	mustContain(t, "다시 할 것", o, "못 올림(다시 할 것): 그림 "+p+" - "+attach.ReasonQuota, "실패 1")
	if r.h.item("bf-full").Body != "그림: "+p || r.amendPosts() != 0 {
		t.Fatal("못 올렸는데 고쳤다")
	}
}

// 목록이 여러 쪽이면 끝 쪽까지 after=Next 로 이어 읽고(빠진 항목 없음), 커서가 나아가지 않는 응답이면 멈춘다(끝없이 돌지 않는다).
func TestBackfillFollowsPages(t *testing.T) {
	r := newAttRig(t)
	p := r.file(t, r.root, "e.png", pngBytes(400, 5))
	r.legacyItem(t, "bf-p1", "그림: "+p)
	r.legacyItem(t, "bf-p2", "그림: "+p)
	var (
		mu     sync.Mutex
		afters []string
		stuck  bool
	)
	r.h.down()
	inner := r.cnt.wrap
	r.h.wrap = func(next http.Handler) http.Handler {
		h := inner(next)
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			if req.URL.Path != legacyItemsPath {
				h.ServeHTTP(w, req)
				return
			}
			after := req.URL.Query().Get("after")
			mu.Lock()
			afters = append(afters, after)
			st, n := stuck, len(afters)
			mu.Unlock()
			if n > 4 { // 커서 판정이 빠지면 끝없이 돈다 - 시험이 제한 시간까지 서 있지 않게 끊는다
				http.Error(w, "끝없이 이어 읽는다", http.StatusInternalServerError)
				return
			}
			whole := httptest.NewRecorder()
			q := req.Clone(req.Context())
			q.URL.RawQuery = "project=" + url.QueryEscape(req.URL.Query().Get("project"))
			h.ServeHTTP(whole, q)
			var all service.LegacyItems
			if err := json.Unmarshal(whole.Body.Bytes(), &all); err != nil || len(all.Items) != 2 {
				t.Errorf("전제: 한 쪽 목록이 두 항목이어야 한다(%v): %s", err, whole.Body.String())
				http.Error(w, "전제 실패", http.StatusInternalServerError)
				return
			}
			page := service.LegacyItems{Project: all.Project, Items: all.Items[1:]}
			if after == "" || st {
				page.Items, page.Next = all.Items[:1], all.Items[0].ID
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(page)
		})
	}
	r.h.up()
	code, o := r.h.run("", "attach", "--backfill", "--root", r.root)
	if code != 0 {
		t.Fatalf("두 쪽 마른 실행 %d:\n%s", code, o)
	}
	mustContain(t, "두 쪽을 다 읽음", o, "열린 항목 2개", "bf-p1 (", "bf-p2 (")
	mu.Lock()
	got := slices.Clone(afters)
	afters, stuck = nil, true
	mu.Unlock()
	if !slices.Equal(got, []string{"", "bf-p1"}) {
		t.Fatalf("이어 읽은 커서 = %q, want [\"\" \"bf-p1\"]", got)
	}
	code, o = r.h.run("", "attach", "--backfill", "--root", r.root)
	if code != 1 {
		t.Fatalf("커서가 안 나아가는데 %d:\n%s", code, o)
	}
	mustContain(t, "멈춤", o, "커서가 나아가지 않는다")
	mu.Lock()
	defer mu.Unlock()
	if len(afters) != 2 {
		t.Fatalf("커서가 안 나아가는데 %d 번 읽었다: %q", len(afters), afters)
	}
}

func TestBackfillArgs(t *testing.T) {
	r := newAttRig(t)
	home := r.h.env["HOME"]
	cfg := filepath.Join(home, ".config", "gh")
	if err := os.MkdirAll(cfg, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		args []string
		code int
		want string
	}{
		{[]string{"attach", "--backfill", "--root", home}, 2, "--root"},
		{[]string{"attach", "--backfill", "--root", "/"}, 2, "--root"},
		{[]string{"attach", "--backfill", "--root", cfg}, 2, "숨김"},
		{[]string{"attach", "--apply", "x.png"}, 2, ""},
		{[]string{"attach", "--body-sha", strings.Repeat("a", 12), "x.png"}, 2, "--backfill"},
		{[]string{"attach", "--backfill", "x.png"}, 2, "경로"},
		{[]string{"attach", "--backfill", "--root", r.root, "--server", "t"}, 2, "--server"},
		{[]string{"attach", "--backfill", "--root", r.root, "--kind", "그림"}, 2, "--kind"},
		{[]string{"attach", "--backfill", "--root", r.root, "--allow", r.root}, 2, "--allow"},
		{[]string{"attach", "--backfill", "--root", r.root, "--body-sha", strings.Repeat("a", 12)}, 2, "--item"},
		{[]string{"attach", "--backfill", "--root", r.root, "--item", "x", "--body-sha", "abc"}, 2, "앞자리"},
	} {
		code, o := r.h.run("", c.args...)
		if code != c.code || !strings.Contains(o, c.want) || strings.Contains(o, "backfill(") {
			t.Errorf("%v = %d:\n%s", c.args, code, o)
		}
	}
}

// planBackfill 은 목록 → 대상 계획이다(남의 본문 · --item · --body-sha).
func TestPlanBackfill(t *testing.T) {
	me := backfillWho{Account: "a", Machine: "m-a"}
	shaX, shaY := strings.Repeat("1", 64), strings.Repeat("2", 64)
	w := func(acc, login, m string) service.BodyWriter {
		return service.BodyWriter{Account: acc, Login: login, Machine: m}
	}
	items := []service.LegacyItem{
		{ID: "mine", BodySHA256: shaX, Writers: []service.BodyWriter{w("a", "acc-a", "m-a")}},
		{ID: "nodev", BodySHA256: shaX, Writers: []service.BodyWriter{w("a", "acc-a", "")}},
		{ID: "other", BodySHA256: shaY, Writers: []service.BodyWriter{w("a", "acc-a", "m-a"), w("b", "acc-b", "m-b")}},
		{ID: "dev", BodySHA256: shaY, Writers: []service.BodyWriter{w("a", "acc-a", "m-x")}},
		{ID: "anon", BodySHA256: shaY, Writers: []service.BodyWriter{w("", "", "")}},
		{ID: "none", BodySHA256: shaY},
	}
	type got struct {
		id, foreign string
		skip, ref   bool
	}
	run := func(me backfillWho, o backfillOpts) []got {
		var out []got
		for _, p := range planBackfill(items, me, o) {
			out = append(out, got{p.Item.ID, p.Foreign, p.Skip != "", p.Refused})
		}
		return out
	}
	eq := func(name string, a, b []got) {
		t.Helper()
		if len(a) != len(b) {
			t.Fatalf("%s: %+v, want %+v", name, a, b)
		}
		for i := range a {
			if a[i] != b[i] {
				t.Fatalf("%s[%d]: %+v, want %+v", name, i, a[i], b[i])
			}
		}
	}
	eq("기본", run(me, backfillOpts{apply: true}), []got{
		{"mine", "", false, false}, {"nodev", "", false, false}, {"other", "acc-b", true, false}, {"dev", "acc-a · 다른 기기", true, false},
		{"anon", "계정 모름", true, false}, {"none", "쓴 주체 모름", true, false},
	})
	eq("계정 아닌 자격증명", run(backfillWho{}, backfillOpts{})[:1], []got{{"mine", "acc-a", true, false}})
	eq("--item 마른 실행", run(me, backfillOpts{item: "other"}), []got{{"other", "acc-b", false, false}})
	eq("--item 고침 해시 없음", run(me, backfillOpts{item: "other", apply: true}), []got{{"other", "acc-b", true, true}})
	eq("--item 고침 다른 해시", run(me, backfillOpts{item: "other", apply: true, bodySHA: shaX[:12]}), []got{{"other", "acc-b", true, true}})
	eq("--item 고침 본 해시", run(me, backfillOpts{item: "other", apply: true, bodySHA: shaY[:12]}), []got{{"other", "acc-b", false, false}})
	eq("--item 내 것 해시 없음", run(me, backfillOpts{item: "mine", apply: true}), []got{{"mine", "", false, false}})
	eq("--item 없음", run(me, backfillOpts{item: "x"}), nil)
}

// 결과 줄은 경로 · 이름 · 사유의 제어 문자(C0 · DEL · C1)를 걷는다 - 남이 쓴 경로가 단말 순서로 앞 줄을 지우지 못한다.
func TestBackfillLinesStripControls(t *testing.T) {
	es := []attach.Entry{
		{Kind: "그림", Name: "a\x1b[2K.png", Local: "/x/\x1b[1A\x1b[2Ka.png", SHA: strings.Repeat("a", 64), Outcome: attach.Uploaded},
		{Kind: "파일", Local: "/y/\u009b2Kb.txt\x7f", Outcome: attach.Failed, Reason: attach.ReasonOutside},
	}
	out, retry := backfillItemLines("h", es, false)
	if strings.ContainsAny(out, "\x1b\x7f\u009b") || retry != 0 {
		t.Fatalf("제어 문자가 남았다(%d): %q", retry, out)
	}
	if clip("a\u0085b\u009fc", 10) != "a b c" {
		t.Fatalf("clip 이 C1 을 안 걷는다: %q", clip("a\u0085b\u009fc", 10))
	}
}

// TestBackfillLinesFollowAttachNextTable 은 backfill 결과 줄이 꼬리와 같은 attach.NextOf 한 표를 따르는지 표 전부를 돌며 잰다: 다시 할 사유는
// 「못 올림(다시 할 것)」으로 세고(비영 종료) 그 앞일을 「다시 하기 전」으로, 나머지는 「그대로」와 고칠 길을 싣는다.
func TestBackfillLinesFollowAttachNextTable(t *testing.T) {
	for _, reason := range append(attach.Reasons(), "서버 오류 503", "서버 오류 413", "상한 초과(그림 20 MiB)") {
		n, _ := attach.NextOf(reason)
		out, retry := backfillItemLines("h", []attach.Entry{{Kind: "파일", Local: "/r/x.txt", Outcome: attach.Failed, Reason: reason}}, false)
		if (retry == 1) != n.Retry || strings.Contains(out, "못 올림(다시 할 것)") != n.Retry || strings.Contains(out, "그대로: ") == n.Retry {
			t.Errorf("%q: 다시 할 수 %d, 표 %+v\n%s", reason, retry, n, out)
		}
		label := "고칠 길("
		if n.Retry {
			label = "다시 하기 전("
		}
		if got := strings.Contains(out, "  "+label+reason+"): "+n.Fix+"\n"); got != (n.Fix != "") {
			t.Errorf("%q: 「%s」 줄 %v, 표의 글 %q\n%s", reason, label, got, n.Fix, out)
		}
	}
}

// 조건부 개정 실패는 상태와 코드를 함께 본다 - 같은 코드의 500 은 덮지 않음이 아니라 일반 서버 오류다.
func TestBackfillWriteFailureNeedsStatusAndCode(t *testing.T) {
	for _, c := range []struct {
		err  *APIError
		want string
	}{
		{&APIError{Status: http.StatusConflict, Code: store.AmendBodyChanged}, "덮지 않았다(amend_body_changed)"},
		{&APIError{Status: http.StatusConflict, Code: store.AmendItemClosed}, "덮지 않았다(amend_item_closed)"},
		{&APIError{Status: http.StatusInternalServerError, Code: store.AmendBodyChanged, Message: "x"}, "못 고쳤다"},
		{&APIError{Status: http.StatusConflict, Code: "other", Message: "x"}, "못 고쳤다"},
		{&APIError{Status: http.StatusNotFound, Code: "no_route"}, "옛 판"},
		{&APIError{Status: http.StatusNotFound, Code: "not_found", Message: "x"}, "못 고쳤다"},
	} {
		if got := backfillWriteFailure(c.err); !strings.Contains(got, c.want) {
			t.Errorf("%+v → %q, want %q", c.err, got, c.want)
		}
	}
}

// FD_ATTACH 는 켜는 값(1 · true · on · yes)일 때만 켜짐이고 기본 · 끄는 값 · 모르는 값은 꺼짐이다(모르는 값은 known 거짓 - doctor 가 알린다).
func TestAttachSwitchValues(t *testing.T) {
	for v, want := range map[string][2]bool{
		"": {false, true}, "1": {true, true}, " TRUE ": {true, true}, "on": {true, true}, "Yes": {true, true},
		"0": {false, true}, "false": {false, true}, "OFF": {false, true}, "no": {false, true}, "켜": {false, false}, "2": {false, false},
	} {
		on, known := attachSwitch(func(string) (string, bool) { return v, v != "" })
		if on != want[0] || known != want[1] || attachOn(func(string) (string, bool) { return v, v != "" }) != want[0] {
			t.Errorf("FD_ATTACH=%q → (%v, %v), want %v", v, on, known, want)
		}
	}
	if attachOn(func(string) (string, bool) { return "", false }) {
		t.Error("없으면 꺼짐이어야 한다")
	}
}
