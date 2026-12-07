package main

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// fd attach --backfill 끝-끝: 열린 항목의 옛 경로 줄을 --root 안 파일만 올려 att 줄로 바꾸고, 마른 실행은 첨부 요청 · 쓰기가 0 이며, 닫힌 항목 ·
// --root 밖 줄은 그대로이고, 목록을 읽은 뒤 본문이 바뀐 항목은 덮지 않는다.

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
	if _, err := r.h.st.DB().Exec(`UPDATE item SET state = 'done' WHERE project = $1 AND id = 'bf-shut'`, r.h.project); err != nil {
		t.Fatal(err)
	}
	h0, p0, _ := r.cnt.snap()

	code, o := r.h.run("", "attach", "--backfill", "--root", r.root)
	if code != 0 {
		t.Fatalf("마른 실행 %d:\n%s", code, o)
	}
	mustContain(t, "마른 실행 머리", o, "마른 실행")
	mustContain(t, "대상 수", o, "열린 항목 1개")
	mustContain(t, "올릴 것", o, "올릴 것: 그림 a.png")
	mustContain(t, "밖 줄", o, "그대로: 그림 "+outside)
	if h, pu, _ := r.cnt.snap(); h != h0 || pu != p0 || r.amendPosts() != 0 {
		t.Fatalf("마른 실행이 요청했다: HEAD %d→%d PUT %d→%d 개정 %d", h0, h, p0, pu, r.amendPosts())
	}
	if r.h.item("bf-open").Body != body {
		t.Fatal("마른 실행이 본문을 바꿨다")
	}

	code, o = r.h.run("", "attach", "--backfill", "--root", r.root, "--apply")
	if code != 0 {
		t.Fatalf("고침 %d:\n%s", code, o)
	}
	mustContain(t, "고침", o, "고쳤다(개정")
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

// 목록을 읽은 뒤 남이 본문을 고치면 backfill 은 409 를 받고 덮지 않는다.
func TestBackfillDoesNotOverwriteConcurrentEdit(t *testing.T) {
	r := newAttRig(t)
	p := r.file(t, r.root, "c.png", pngBytes(500, 6))
	r.legacyItem(t, "bf-race", "그림: "+p)
	r.h.down()
	inner := r.cnt.wrap
	r.h.wrap = func(next http.Handler) http.Handler {
		h := inner(next)
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			if req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/bf-race/amend") {
				if _, err := r.h.st.DB().Exec(`UPDATE item SET body = '남이 고침' WHERE project = $1 AND id = 'bf-race'`, r.h.project); err != nil {
					t.Error(err)
				}
			}
			h.ServeHTTP(w, req)
		})
	}
	r.h.up()
	code, o := r.h.run("", "attach", "--backfill", "--root", r.root, "--apply")
	if code != 1 {
		t.Fatalf("충돌인데 %d:\n%s", code, o)
	}
	mustContain(t, "덮지 않음", o, "덮지 않았다(amend_body_changed)")
	if r.h.item("bf-race").Body != "남이 고침" {
		t.Fatal("남이 고친 본문을 덮었다")
	}
}

// 목록 라우트를 모르는 서버(옛 판 - 조건부 개정을 모른다)면 쓰기 전에 멈춘다.
func TestBackfillStopsOnOldServer(t *testing.T) {
	r := newAttRig(t)
	p := r.file(t, r.root, "d.png", pngBytes(500, 8))
	r.legacyItem(t, "bf-old", "그림: "+p)
	r.h.down()
	inner := r.cnt.wrap
	r.h.wrap = func(next http.Handler) http.Handler {
		h := inner(next)
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			if req.URL.Path == legacyItemsPath {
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
}

func TestBackfillArgs(t *testing.T) {
	r := newAttRig(t)
	home := r.h.env["HOME"]
	for _, c := range []struct {
		args []string
		code int
		want string
	}{
		{[]string{"attach", "--backfill", "--root", home}, 2, "--root"},
		{[]string{"attach", "--backfill", "--root", "/"}, 2, "--root"},
		{[]string{"attach", "--apply", "x.png"}, 2, ""},
		{[]string{"attach", "--backfill", "x.png"}, 2, ""},
	} {
		if code, o := r.h.run("", c.args...); code != c.code || !strings.Contains(o, c.want) {
			t.Errorf("%v = %d:\n%s", c.args, code, o)
		}
	}
}

func TestAttachSwitchDefaultsOn(t *testing.T) {
	for v, want := range map[string]bool{"": true, "1": true, "0": false, " 0 ": false} {
		got := attachOn(func(string) (string, bool) { return v, v != "" })
		if got != want {
			t.Errorf("FD_ATTACH=%q → %v", v, got)
		}
	}
	if !attachOn(func(string) (string, bool) { return "", false }) {
		t.Error("없으면 켜짐이어야 한다")
	}
}
