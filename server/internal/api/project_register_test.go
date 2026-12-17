package api

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"slices"
	"strings"
	"testing"

	"github.com/kweiza/flightdeck/internal/service"
)

func rootSHA(c string) string { return strings.Repeat(c, 40) }

// repoRoots 는 디렉토리 dir 을 커밋 하나짜리 git 저장소로 만들고(이미 저장소면 그대로) 그 루트 커밋을 낸다 - 서버가 마운트에서 읽는 것과
// 같은 물음이다. 시험 환경의 e.repo 는 git 저장소가 아니라 지문 맞대기를 재는 시험만 이것으로 세운다.
func repoRoots(t *testing.T, dir string) []string {
	t.Helper()
	if exec.Command("git", "-C", dir, "rev-parse", "--verify", "HEAD").Run() != nil {
		for _, args := range [][]string{{"init", "-q"}, {"-c", "user.name=t", "-c", "user.email=t@example.invalid", "-c", "commit.gpgsign=false",
			"commit", "-q", "--allow-empty", "-m", "init"}} {
			if out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput(); err != nil {
				t.Fatalf("git %v: %v\n%s", args, err, out)
			}
		}
	}
	out, err := exec.Command("git", "-C", dir, "rev-list", "--max-parents=0", "HEAD").Output()
	if err != nil {
		t.Fatalf("루트 커밋 읽기 실패: %v", err)
	}
	return strings.Fields(string(out))
}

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
	admin := bearer(e.device("m-admin", e.bootstrapOn("admin").AccountID))
	e.member("kim")
	kim := bearer(e.device("m-kim", "kim"))
	reg := func(body map[string]any, who ...reqOpt) *httptest.ResponseRecorder {
		if len(who) == 0 {
			who = []reqOpt{kim}
		}
		return e.write(http.MethodPost, "/api/v1/projects", body, who...)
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

	// 루트가 하나 겹치면 같은 저장소다. 있는 키의 기본 브랜치는 안 바꾼다. 소유자 밖 · 관리자 아닌 기기의 일치 확인은 읽기 전용이다 - 받되
	// 검증 안 된 새 루트(c) · 원격은 공용 지문에 안 더한다.
	overlap := map[string]any{"key": "app", "fingerprint": []string{rootSHA("a"), rootSHA("c")},
		"remote_url": "https://git.example.com/team/other", "default_branch": "main"}
	r = reg(overlap)
	if r.Code != http.StatusOK {
		t.Fatalf("겹치는 등록이 %d %s 다 - 200 이어야 한다", r.Code, r.Body.String())
	}
	if b := decodeBody(t, r); b["matched_by"] != "root" || b["created"] != false || b["default_branch"] != "trunk" {
		t.Fatalf("겹치는 등록 응답이 %s 다", r.Body.String())
	}
	if roots, remotes := fingerprintOf(t, e, "app", kim); len(roots) != 2 || len(remotes) != 1 {
		t.Fatalf("소유자 밖 기기의 겹치는 등록 뒤 지문이 %v · %v 다 - 그대로(루트 둘 · 원격 하나)여야 한다", roots, remotes)
	}
	// 관리자(소유자 쪽) 기기의 같은 등록은 새 루트 · 원격을 더한다.
	if r = reg(overlap, admin); r.Code != http.StatusOK {
		t.Fatalf("관리자의 겹치는 등록이 %d %s 다", r.Code, r.Body.String())
	}
	if roots, remotes := fingerprintOf(t, e, "app", kim); len(roots) != 3 || len(remotes) != 2 {
		t.Fatalf("관리자의 겹치는 등록 뒤 지문이 %v · %v 다 - 루트 셋 · 원격 둘이어야 한다", roots, remotes)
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
// 등록 뒤 소유자 기기의 열기가 그 열기의 경로를 빈 프로젝트에 단다(마운트 리더가 도는 동안의 주인 길 - 그 경로의 루트가 등록 지문과 겹친다).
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
	if w := e.write(http.MethodPost, "/api/v1/projects", map[string]any{"key": testProject, "fingerprint": repoRoots(t, e.repo)}, owner); w.Code != http.StatusCreated {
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
	// 소유자 밖 기기는 지문 있는 프로젝트에 같은 루트로만 연다 - 소유자가 옛 프로젝트를 먼저 입양한다.
	if w := e.write(http.MethodPost, "/api/v1/projects", map[string]any{"key": testProject, "fingerprint": []string{rootSHA("a")}}, owner); w.Code != http.StatusOK {
		t.Fatalf("입양이 %d %s 다", w.Code, w.Body.String())
	}
	body := map[string]any{"project": testProject, "machine_id": "ignored", "worktree": wt("kim"), "cc_session_id": "cc-k",
		"fingerprint": []string{rootSHA("a")}}
	if w := e.write(http.MethodPost, "/api/v1/sessions", body, kim); w.Code >= 300 {
		t.Fatalf("소유자 밖 기기의 세션 열기가 %d %s 다", w.Code, w.Body.String())
	}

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

// TestOpenSessionAttachesOnlyTheRegisteredRepo 는 등록으로 만든 프로젝트(마운트 경로 빈 글)에 주인 길의 열기가 실어 온 경로를 달 때, 서버가
// 그 경로에서 읽은 루트가 등록 지문과 겹쳐야 한다는 것이다 - 다른 저장소의 경로를 그 프로젝트 마운트로 달지 않는다(열기는 그대로 선다).
func TestOpenSessionAttachesOnlyTheRegisteredRepo(t *testing.T) {
	e := newEnv(t, func(o *Options) { o.Token = sharedToken })
	owner := bearer(e.device("m-owner", e.bootstrapOn("admin").AccountID))
	if real := repoRoots(t, e.repo); slices.Contains(real, rootSHA("a")) {
		t.Fatal("시험 저장소의 루트가 우연히 등록 지문과 같다")
	}
	if w := e.write(http.MethodPost, "/api/v1/projects", map[string]any{"key": testProject, "fingerprint": []string{rootSHA("a")}}, owner); w.Code != http.StatusCreated {
		t.Fatalf("등록이 %d %s 다", w.Code, w.Body.String())
	}
	e.openSessionWith("cc-o", nil, owner)
	var path string
	if err := e.st.DB().QueryRow(`SELECT path FROM project WHERE id = '` + testProject + `'`).Scan(&path); err != nil || path != "" {
		t.Fatalf("등록 지문과 안 겹치는 저장소의 열기가 경로를 %q 로 달았다(%v) - 빈 글이어야 한다", path, err)
	}
}

// TestRegisterLegacyAdoptionNeedsOwnerOrServerRoots 는 지문 없는 옛 프로젝트(자동 등록으로 생긴 것)의 입양을 소유자 밖 계정 기기가 아무
// 지문으로나 하지 못한다는 것이다: 403 adopt_forbidden 이고 원장이 안 바뀐다. 루트가 서버가 그 프로젝트 마운트에서 읽은 것과 겹치면 받는다.
func TestRegisterLegacyAdoptionNeedsOwnerOrServerRoots(t *testing.T) {
	e := newEnv(t, func(o *Options) { o.Token = sharedToken })
	e.bootstrapOn("admin")
	roots := repoRoots(t, e.repo)
	e.openSessionWith("cc-legacy", nil, bearer(sharedToken)) // 공용 토큰의 자동 등록으로 옛 프로젝트(지문 0, 경로 e.repo)가 생긴다
	e.member("kim")
	kim := bearer(e.device("m-kim", "kim"))
	before := e.ledgerPrint()
	w := e.write(http.MethodPost, "/api/v1/projects", map[string]any{"key": testProject, "fingerprint": []string{rootSHA("e")}}, kim)
	if w.Code != http.StatusForbidden || errorOf(t, w)["code"] != "adopt_forbidden" {
		t.Fatalf("소유자 밖 기기의 옛 프로젝트 입양이 %d %s 다 - 403 adopt_forbidden 이어야 한다", w.Code, w.Body.String())
	}
	if ch := changedTables(before, e.ledgerPrint()); len(ch) > 0 {
		t.Fatalf("거절된 입양이 원장 표 %v 를 바꿨다", ch)
	}
	w = e.write(http.MethodPost, "/api/v1/projects", map[string]any{"key": testProject, "fingerprint": roots}, kim)
	if w.Code != http.StatusOK || decodeBody(t, w)["matched_by"] != "adopted" {
		t.Fatalf("서버가 읽은 루트와 겹치는 입양이 %d %s 다 - 200 adopted 여야 한다", w.Code, w.Body.String())
	}
}

// TestOpenSessionMatchesFingerprint 는 세션 열기의 지문 대조다(judge.JudgeSessionRepo): 지문 있는 프로젝트에는 루트가 겹치는 저장소만
// 들어가고(다르면 409 fingerprint_mismatch), 소유자 밖 기기는 루트를 안 실으면 못 들어가며, 지문 없는 옛 프로젝트는 등록부터다(409
// project_unregistered). 거절은 원장을 안 바꾼다. 루트를 안 싣는 소유자 쪽 열기(옛 클라이언트)는 지금처럼 연다.
func TestOpenSessionMatchesFingerprint(t *testing.T) {
	e := newEnv(t, func(o *Options) { o.Token = sharedToken })
	owner := bearer(e.device("m-owner", e.bootstrapOn("admin").AccountID))
	e.member("kim")
	kim := bearer(e.device("m-kim", "kim"))
	if w := e.write(http.MethodPost, "/api/v1/projects", map[string]any{"key": "app", "fingerprint": []string{rootSHA("a"), rootSHA("b")}}, owner); w.Code != http.StatusCreated {
		t.Fatalf("등록이 %d %s 다", w.Code, w.Body.String())
	}
	e.openSessionWith("cc-legacy", nil, bearer(sharedToken)) // 공용 토큰의 자동 등록으로 지문 없는 옛 프로젝트 testProject 가 생긴다
	open := func(project, cc string, roots []string, who reqOpt) *httptest.ResponseRecorder {
		body := map[string]any{"project": project, "machine_id": "ignored", "worktree": e.repo, "cc_session_id": cc}
		if roots != nil {
			body["fingerprint"] = roots
		}
		return e.write(http.MethodPost, "/api/v1/sessions", body, who)
	}
	refused := func(name string, w *httptest.ResponseRecorder, status int, code string, before map[string]string) {
		t.Helper()
		if w.Code != status || errorOf(t, w)["code"] != code {
			t.Fatalf("%s: %d %s - %d %s 여야 한다", name, w.Code, w.Body.String(), status, code)
		}
		if ch := changedTables(before, e.ledgerPrint()); len(ch) > 0 {
			t.Fatalf("%s: 거절된 세션 열기가 원장 표 %v 를 바꿨다", name, ch)
		}
	}

	if w := open("app", "cc-k1", []string{rootSHA("b")}, kim); w.Code != http.StatusCreated {
		t.Fatalf("루트가 겹치는 소유자 밖 기기의 열기가 %d %s 다 - 201 이어야 한다", w.Code, w.Body.String())
	}
	before := e.ledgerPrint()
	refused("다른 저장소 · 소유자 밖", open("app", "cc-k2", []string{rootSHA("c")}, kim), http.StatusConflict, "fingerprint_mismatch", before)
	refused("루트 없음 · 소유자 밖", open("app", "cc-k3", nil, kim), http.StatusConflict, "fingerprint_mismatch", before)
	refused("다른 저장소 · 소유자", open("app", "cc-o2", []string{rootSHA("c")}, owner), http.StatusConflict, "fingerprint_mismatch", before)
	refused("옛 프로젝트 · 소유자 밖", open(testProject, "cc-k4", []string{rootSHA("a")}, kim), http.StatusConflict, "project_unregistered", before)
	refused("루트 꼴", open("app", "cc-k5", []string{"abc"}, kim), http.StatusBadRequest, "refused", before)

	// 섞인 판: 루트를 안 싣는 소유자 쪽 열기(옛 클라이언트)는 지문 있는 프로젝트도 · 옛 프로젝트도 지금처럼 연다.
	for _, project := range []string{"app", testProject} {
		if w := open(project, "cc-o-"+project, nil, owner); w.Code != http.StatusCreated {
			t.Fatalf("루트 없는 소유자 기기의 %s 열기가 %d %s 다 - 201 이어야 한다", project, w.Code, w.Body.String())
		}
	}
}

// TestOwnerSecondDeviceIsNotTheMountHost 는 같은 소유자 계정이라도 마운트 기기(그 계정의 가장 이른 기기 - store.MountMachine)가 아닌 기기는
// 서버 마운트의 주인 길이 아니라는 것이다: 그 기기의 project_path 로 미등록 프로젝트를 자동 등록하지 않고(409 project_unregistered - 같은
// 절대경로가 다른 체크아웃일 수 있다), 마운트 기기는 지금처럼 자동 등록한다. 소유자 쪽이라 옛 프로젝트는 그대로 연다.
func TestOwnerSecondDeviceIsNotTheMountHost(t *testing.T) {
	e := newEnv(t, func(o *Options) { o.Token = sharedToken })
	acct := e.bootstrapOn("admin").AccountID
	host := bearer(e.device("m-host", acct))
	laptop := bearer(e.device("m-laptop", acct))
	before := e.ledgerPrint()
	w := e.write(http.MethodPost, "/api/v1/sessions", map[string]any{"project": "fresh", "project_path": e.repo, "machine_id": "x",
		"worktree": e.repo, "cc_session_id": "cc-laptop"}, laptop)
	if w.Code != http.StatusConflict || errorOf(t, w)["code"] != "project_unregistered" {
		t.Fatalf("소유자 계정의 다른 기기의 미등록 열기가 %d %s 다 - 409 project_unregistered 여야 한다", w.Code, w.Body.String())
	}
	if ch := changedTables(before, e.ledgerPrint()); len(ch) > 0 {
		t.Fatalf("거절된 세션 열기가 원장 표 %v 를 바꿨다", ch)
	}
	e.openSessionWith("cc-host", nil, host) // 마운트 기기는 자동 등록으로 연다(지금 운영)
	e.openSessionWith("cc-laptop", map[string]any{"project_path": ""}, laptop)
}
