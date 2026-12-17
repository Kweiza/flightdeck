package api

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/kweiza/flightdeck/internal/service"
)

func rootSHA(c string) string { return strings.Repeat(c, 40) }

// fingerprintOf 는 GET /api/v1/projects/{key} 의 지문(roots · remotes)을 읽는다.
func fingerprintOf(t *testing.T, e *env, key string, opts ...reqOpt) (roots, remotes []string) {
	t.Helper()
	w := e.do(http.MethodGet, "/api/v1/projects/"+key, nil, opts...)
	if w.Code != http.StatusOK {
		t.Fatalf("프로젝트 읽기가 %d %s 다", w.Code, w.Body.String())
	}
	fp, _ := decodeBody(t, w)["fingerprint"].(map[string]any)
	for _, v := range asList(fp["roots"]) {
		roots = append(roots, v.(string))
	}
	for _, v := range asList(fp["remotes"]) {
		remotes = append(remotes, v.(string))
	}
	return roots, remotes
}

func asList(v any) []any {
	l, _ := v.([]any)
	return l
}

// TestRegisterProjectFingerprint 는 등록의 지문 대조다: 없는 키는 만들고(201), 루트가 겹치면 받고 새 루트를 더하며(root), 하나도 안
// 겹치면 409 fingerprint_mismatch 이고 원장이 안 바뀐다. 얕은 클론은 정규화한 원격 주소로 맞대고 그 사실을 응답에 적는다(remote).
// 원격 주소의 자격증명은 원장에 안 남는다.
func TestRegisterProjectFingerprint(t *testing.T) {
	e := newEnv(t, func(o *Options) { o.Token = sharedToken })
	e.bootstrapOn("admin")
	e.member("kim")
	kim := bearer(e.device("m-kim", "kim"))
	reg := func(body map[string]any) *httptest.ResponseRecorder {
		return e.write(http.MethodPost, "/api/v1/projects", body, kim)
	}

	r := reg(map[string]any{"key": "app", "fingerprint": []string{rootSHA("b"), rootSHA("a"), rootSHA("a")},
		"remote_url": "https://kim:secret-token@Git.Example.com/team/App.git", "default_branch": "trunk"})
	if r.Code != http.StatusCreated {
		t.Fatalf("새 키 등록이 %d %s 다 - 201 이어야 한다", r.Code, r.Body.String())
	}
	if b := decodeBody(t, r); b["matched_by"] != "new" || b["default_branch"] != "trunk" {
		t.Fatalf("새 키 등록 응답이 %s 다", r.Body.String())
	}
	if strings.Contains(r.Body.String(), "secret-token") {
		t.Fatalf("응답에 원격 주소의 자격증명이 실렸다: %s", r.Body.String())
	}
	roots, remotes := fingerprintOf(t, e, "app", kim)
	if !slices.Equal(roots, []string{rootSHA("a"), rootSHA("b")}) || !slices.Equal(remotes, []string{"git.example.com/team/app"}) {
		t.Fatalf("지문이 %v · %v 다", roots, remotes)
	}
	var leaked int
	if err := e.st.DB().QueryRow(`SELECT count(*) FROM project WHERE remote_url LIKE '%secret%'`).Scan(&leaked); err != nil || leaked != 0 {
		t.Fatalf("원장에 원격 주소의 자격증명이 남았다(%d, %v)", leaked, err)
	}

	// 루트가 하나 겹치면 같은 저장소다 - 새 루트 · 원격은 더한다. 있는 키의 기본 브랜치는 안 바꾼다.
	r = reg(map[string]any{"key": "app", "fingerprint": []string{rootSHA("a"), rootSHA("c")},
		"remote_url": "git@git.example.com:team/app.git", "default_branch": "main"})
	if r.Code != http.StatusOK {
		t.Fatalf("겹치는 등록이 %d %s 다 - 200 이어야 한다", r.Code, r.Body.String())
	}
	if b := decodeBody(t, r); b["matched_by"] != "root" || b["created"] != false || b["default_branch"] != "trunk" {
		t.Fatalf("겹치는 등록 응답이 %s 다", r.Body.String())
	}
	if roots, _ := fingerprintOf(t, e, "app", kim); len(roots) != 3 {
		t.Fatalf("겹치는 등록 뒤 루트가 %v 다 - 셋이어야 한다", roots)
	}

	// 다른 저장소(루트가 하나도 안 겹친다)는 원격 주소가 같아도 거절이고 원장이 안 바뀐다.
	before := e.ledgerPrint()
	r = reg(map[string]any{"key": "app", "fingerprint": []string{rootSHA("d")}, "remote_url": "https://git.example.com/team/app"})
	if r.Code != http.StatusConflict || errorOf(t, r)["code"] != "fingerprint_mismatch" {
		t.Fatalf("다른 저장소의 등록이 %d %s 다 - 409 fingerprint_mismatch 여야 한다", r.Code, r.Body.String())
	}
	if ch := changedTables(before, e.ledgerPrint()); len(ch) > 0 {
		t.Fatalf("거절된 등록이 원장 표 %v 를 바꿨다", ch)
	}

	// 얕은 클론(루트 없음)은 정규화한 원격 주소로 맞댄다 - 클론 방식(ssh)이 달라도 같은 주소다.
	r = reg(map[string]any{"key": "app", "remote_url": "ssh://git@git.example.com:22/team/app"})
	if r.Code != http.StatusOK || decodeBody(t, r)["matched_by"] != "remote" || decodeBody(t, r)["note"] == nil {
		t.Fatalf("얕은 클론 등록이 %d %s 다 - 200 matched_by remote 와 note 여야 한다", r.Code, r.Body.String())
	}
	r = reg(map[string]any{"key": "app", "remote_url": "https://git.example.com/other/app"})
	if r.Code != http.StatusConflict {
		t.Fatalf("원격 주소가 다른 얕은 클론 등록이 %d %s 다 - 409 여야 한다", r.Code, r.Body.String())
	}

	// 꼴 거절은 400 이다.
	for name, c := range map[string]struct {
		body map[string]any
		code string
	}{
		"지문 없음":    {map[string]any{"key": "x"}, "fingerprint_missing"},
		"경로 키":     {map[string]any{"key": "a/b", "fingerprint": []string{rootSHA("a")}}, "bad_project_key"},
		"짧은 루트":    {map[string]any{"key": "x", "fingerprint": []string{"abc"}}, "bad_fingerprint"},
		"질의 원격":    {map[string]any{"key": "x", "remote_url": "https://h/o/r?x=1"}, "bad_fingerprint"},
		"틀린 기본 가지": {map[string]any{"key": "x", "fingerprint": []string{rootSHA("a")}, "default_branch": "a..b"}, "bad_default_branch"},
	} {
		if r := reg(c.body); r.Code != http.StatusBadRequest || errorOf(t, r)["code"] != c.code {
			t.Errorf("%s: %d %s - 400 %s 여야 한다", name, r.Code, r.Body.String(), c.code)
		}
	}
	if w := e.do(http.MethodGet, "/api/v1/projects/nope", nil, kim); w.Code != http.StatusNotFound {
		t.Fatalf("없는 프로젝트 읽기가 %d %s 다 - 404 여야 한다", w.Code, w.Body.String())
	}
}

// TestRegisterAdoptsLegacyProject 는 세션 열기의 자동 등록으로 생긴 옛 프로젝트(지문 0)가 첫 등록의 지문을 받는지다(adopted).
func TestRegisterAdoptsLegacyProject(t *testing.T) {
	e := newEnv(t, nil)
	e.openSession("cc-legacy") // 무인증 전환 서버 - 자동 등록으로 testProject 가 생긴다
	w := e.write(http.MethodPost, "/api/v1/projects", map[string]any{"key": testProject, "fingerprint": []string{rootSHA("e")}})
	if w.Code != http.StatusOK || decodeBody(t, w)["matched_by"] != "adopted" {
		t.Fatalf("옛 프로젝트 등록이 %d %s 다 - 200 adopted 여야 한다", w.Code, w.Body.String())
	}
	w = e.write(http.MethodPost, "/api/v1/projects", map[string]any{"key": testProject, "fingerprint": []string{rootSHA("f")}})
	if w.Code != http.StatusConflict {
		t.Fatalf("지문을 받은 뒤 다른 루트의 등록이 %d %s 다 - 409 여야 한다", w.Code, w.Body.String())
	}
}

// TestAutoRegisterOff 는 깃발을 끈 서버다(FD_AUTO_REGISTER=off): 소유자 기기 · 공용 토큰도 미등록 키는 409 project_unregistered 이고,
// 등록 뒤 소유자 기기의 열기가 그 열기의 경로를 빈 프로젝트에 단다(마운트 리더가 도는 동안의 주인 길).
func TestAutoRegisterOff(t *testing.T) {
	e := newEnv(t, func(o *Options) { o.Token = sharedToken })
	e.svc = service.New(e.st, slog.New(slog.NewJSONHandler(e.logs, nil)), service.WithAutoRegister(false))
	e.restart()
	owner := bearer(e.device("m-owner", e.bootstrapOn("admin").AccountID))
	open := map[string]any{"project": testProject, "project_path": e.repo, "machine_id": "m-shared", "worktree": e.repo, "cc_session_id": "cc-o"}
	for name, who := range map[string]reqOpt{"소유자 기기": owner, "공용 토큰": bearer(sharedToken)} {
		if w := e.write(http.MethodPost, "/api/v1/sessions", open, who); w.Code != http.StatusConflict ||
			errorOf(t, w)["code"] != "project_unregistered" {
			t.Fatalf("%s 의 미등록 열기가 %d %s 다 - 409 project_unregistered 여야 한다", name, w.Code, w.Body.String())
		}
	}
	if w := e.write(http.MethodPost, "/api/v1/projects", map[string]any{"key": testProject, "fingerprint": []string{rootSHA("a")}}, owner); w.Code != http.StatusCreated {
		t.Fatalf("등록이 %d %s 다", w.Code, w.Body.String())
	}
	e.openSessionWith("cc-o", nil, owner)
	var path string
	if err := e.st.DB().QueryRow(`SELECT path FROM project WHERE id = '` + testProject + `'`).Scan(&path); err != nil || path != e.repo {
		t.Fatalf("등록 뒤 소유자 기기의 열기가 경로를 %q 로 남겼다(%v) - %q 여야 한다", path, err, e.repo)
	}
}

// TestWorktreesSeenReadsOnlyThisDevice 는 등록 제안의 읽기(GET /api/v1/worktrees/seen)가 기기 토큰의 자기 기기 세션만 내고, 클라이언트가
// 댄 옛 machine id 는 주인 길(소유자 기기 · 공용 토큰)일 때만 더한다는 것이다 - 소유자 밖 기기가 남의 옛 id 로 그 워크트리를 못 읽는다.
func TestWorktreesSeenReadsOnlyThisDevice(t *testing.T) {
	e := newEnv(t, func(o *Options) { o.Token = sharedToken })
	owner := bearer(e.device("m-owner", e.bootstrapOn("admin").AccountID))
	e.member("kim")
	kim := bearer(e.device("m-kim", "kim"))
	wt := func(name string) string { return e.repo + "/" + name }
	open := func(machine, worktree, cc string, who reqOpt) {
		t.Helper()
		body := map[string]any{"project": testProject, "project_path": e.repo, "machine_id": machine, "worktree": worktree, "cc_session_id": cc}
		if w := e.write(http.MethodPost, "/api/v1/sessions", body, who); w.Code >= 300 {
			t.Fatalf("세션 열기가 %d %s 다", w.Code, w.Body.String())
		}
	}
	open("legacy-1", wt("legacy"), "cc-l", bearer(sharedToken))
	open("ignored", wt("owner"), "cc-o", owner)
	open("ignored", wt("kim"), "cc-k", kim)

	seen := func(who reqOpt, machine string) (int, []string) {
		t.Helper()
		w := e.do(http.MethodGet, "/api/v1/worktrees/seen?machine="+machine, nil, who)
		if w.Code != http.StatusOK {
			return w.Code, nil
		}
		var out []string
		for _, v := range asList(decodeBody(t, w)["worktrees"]) {
			out = append(out, v.(map[string]any)["worktree"].(string))
		}
		slices.Sort(out)
		return w.Code, out
	}
	if _, got := seen(kim, "legacy-1"); !slices.Equal(got, []string{wt("kim")}) {
		t.Fatalf("소유자 밖 기기가 %v 를 읽었다 - 자기 기기 것만이어야 한다", got)
	}
	if _, got := seen(owner, "legacy-1"); !slices.Equal(got, []string{wt("legacy"), wt("owner")}) {
		t.Fatalf("소유자 기기가 %v 를 읽었다 - 자기 기기와 옛 id 의 것이어야 한다", got)
	}
	if _, got := seen(bearer(sharedToken), "legacy-1"); !slices.Equal(got, []string{wt("legacy")}) {
		t.Fatalf("공용 토큰이 %v 를 읽었다 - 옛 id 의 것이어야 한다", got)
	}
	if code, _ := seen(bearer(sharedToken), ""); code != http.StatusForbidden {
		t.Fatalf("읽을 기기 없는 읽기가 %d 다 - 403 이어야 한다", code)
	}
}
