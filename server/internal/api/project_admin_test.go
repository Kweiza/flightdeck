package api

import (
	"context"
	"go/ast"
	"go/parser"
	"go/printer"
	"go/token"
	"net/http"
	"net/url"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/authzaudit"
	"github.com/kweiza/flightdeck/internal/store"
)

// 프로젝트 지우기 · 보관은 인증 단계와 상관없이 관리자의 브라우저 로그인만 한다 - auth.JudgeProjectAdmin 한 판정.

// adminRemove 는 프로젝트를 관리 화면에서 지운다 - 지우기를 하는 유일한 주체(관리자의 화면 세션, auth.JudgeProjectAdmin)를 원장에 직접
// 달고(계정 · 세션 행) 그 쿠키로 /actions/admin/project-remove 를 낸다. 지우기 자체가 아니라 그 앞뒤(관측 · 출처 칸 · 이관 글)를 재는
// 시험이 쓴다.
func (e *env) adminRemove(id, reason string) {
	e.t.Helper()
	const remover = "a-project-remover"
	if e.rawCell("SELECT count(*) FROM account WHERE id = "+sqlLit(remover)) == "0" {
		e.rawExec("INSERT INTO account(id, login, display_name, role, created_at) VALUES (" +
			sqlLit(remover, "remover", "remover", auth.RoleAdmin, time.Now().UTC().Format("2006-01-02T15:04:05.000000Z")) + ")")
	}
	w := e.screenForm(adminProjectRemovePath, url.Values{"id": {id}, "reason": {reason}, "confirm": {"1"}},
		withHeader("Accept", "text/html"), e.webSession(remover))
	if w.Code != http.StatusSeeOther {
		e.t.Fatalf("관리 화면 지우기(%s) %d %s", id, w.Code, w.Body.String())
	}
	if _, err := e.st.GetProject(context.Background(), id); err == nil {
		e.t.Fatalf("관리 화면 지우기 뒤에도 %s 가 있다", id)
	}
}

// TestProjectRemoveInAccountsModeIsBrowserAdminOnly 는 계정 단계의 갈래를 잰다: 관리자 계정의 기기 토큰은 REST 지우기(세기 포함)가
// 403 admin_browser_only 이고 원장(프로젝트 · 이벤트)이 그대로다. 화면 세션 쿠키는 REST 경로에서 인정되지 않아 401 이다(머리 전용) -
// 관리자의 지우기는 관리 화면에서 선다. 회원의 화면 세션은 관리 화면에서 403 이다.
func TestProjectRemoveInAccountsModeIsBrowserAdminOnly(t *testing.T) {
	e := newAccountEnv(t)
	adminTok := e.device("m-admin", e.admin.AccountID)
	if w := e.write(http.MethodPost, "/api/v1/sessions", map[string]any{
		"project": "gone", "project_path": e.repo, "machine_id": "m-admin", "hostname": "h",
		"worktree": e.repo, "cc_session_id": "cc-gone",
	}, bearer(adminTok)); w.Code != http.StatusCreated && w.Code != http.StatusOK {
		t.Fatalf("세션 열기 %d %s", w.Code, w.Body.String())
	}
	memberCookie, _ := e.signup(e.invite(auth.RoleMember), "kim", "")
	events := e.rawCell("SELECT count(*) FROM event")
	for _, confirm := range []bool{false, true} {
		body := map[string]any{"reason": "정리", "confirm": confirm}
		w := e.write(http.MethodPost, "/api/v1/projects/gone/remove", body, bearer(adminTok))
		if w.Code != http.StatusForbidden || errorOf(t, w)["code"] != auth.CodeAdminBrowserOnly {
			t.Fatalf("관리자 기기 토큰의 REST 지우기(confirm=%v) %d %s - 403 admin_browser_only 여야 한다", confirm, w.Code, w.Body.String())
		}
		if !strings.Contains(w.Body.String(), "/admin") {
			t.Errorf("거절 문구가 관리 화면을 가리키지 않는다: %s", w.Body.String())
		}
		if w := e.write(http.MethodPost, "/api/v1/projects/gone/remove", body, withCookie(SessionCookieName, e.adminCookie)); w.Code != http.StatusUnauthorized {
			t.Fatalf("화면 세션 쿠키의 REST 지우기 %d %s - REST 는 머리 전용이라 401 이어야 한다", w.Code, w.Body.String())
		}
	}
	if w := e.form(adminProjectRemovePath, url.Values{"id": {"gone"}, "reason": {"정리"}, "confirm": {"1"}}, memberCookie); w.Code != http.StatusForbidden {
		t.Fatalf("회원의 관리 화면 지우기 %d", w.Code)
	}
	if _, err := e.st.GetProject(context.Background(), "gone"); err != nil {
		t.Fatalf("거절 뒤 프로젝트가 없다: %v", err)
	}
	if got := e.rawCell("SELECT count(*) FROM event"); got != events {
		t.Fatalf("거절된 지우기가 이벤트를 남겼다: %s → %s", events, got)
	}
	if w := e.form(adminProjectRemovePath, url.Values{"id": {"gone"}, "reason": {"정리"}, "confirm": {"1"}}, e.adminCookie); w.Code != http.StatusSeeOther {
		t.Fatalf("관리자의 관리 화면 지우기 %d %s", w.Code, w.Body.String())
	}
	if _, err := e.st.GetProject(context.Background(), "gone"); err == nil {
		t.Fatal("관리자가 관리 화면에서 못 지웠다")
	}
}

// TestProjectRemoveInTransitionModeIsBrowserAdminOnlyToo 는 전환 단계도 같은 판정인지 본다(인증 단계와 상관없이 관리자의 브라우저 로그인만):
// 공용 토큰은 머리로도(fd project rm) 로그인 쿠키로도(보드의 핀 · 보관) 403 admin_account_required 이고 그 사유가 관리자 계정을 만드는
// 길(fd admin bootstrap · /login · /admin)을 말한다. 관리자 계정의 기기 토큰은 403 admin_browser_only 다. 계정이 하나도 없던 서버에서
// 그 길 - 공용 토큰으로 부트스트랩(newAccountEnv) → 로그인 코드를 화면 세션으로 → 관리 화면 지우기 - 이 실제로 선다.
func TestProjectRemoveInTransitionModeIsBrowserAdminOnlyToo(t *testing.T) {
	e := newAccountEnv(t, func(o *Options) { o.AuthMode = auth.ModeTransition })
	adminTok := e.device("m-admin", e.admin.AccountID)
	for _, p := range []string{"one", "two"} {
		if w := e.write(http.MethodPost, "/api/v1/sessions", map[string]any{
			"project": p, "project_path": e.repo, "machine_id": "m1", "hostname": "h", "worktree": e.repo, "cc_session_id": "cc-" + p,
		}, bearer(sharedToken)); w.Code != http.StatusCreated && w.Code != http.StatusOK {
			t.Fatalf("세션 열기 %d %s", w.Code, w.Body.String())
		}
	}
	events := e.rawCell("SELECT count(*) FROM event")
	for _, confirm := range []bool{false, true} {
		body := map[string]any{"reason": "정리", "confirm": confirm}
		w := e.write(http.MethodPost, "/api/v1/projects/one/remove", body, bearer(sharedToken))
		if w.Code != http.StatusForbidden || errorOf(t, w)["code"] != auth.CodeAdminAccountRequired {
			t.Fatalf("전환 단계의 공용 토큰 지우기(confirm=%v) %d %s - 403 admin_account_required 여야 한다", confirm, w.Code, w.Body.String())
		}
		for _, want := range []string{"fd admin bootstrap", "/login", "/admin"} {
			if !strings.Contains(w.Body.String(), want) {
				t.Errorf("공용 토큰 거절이 길(%s)을 말하지 않는다: %s", want, w.Body.String())
			}
		}
		if w := e.write(http.MethodPost, "/api/v1/projects/one/remove", body, bearer(adminTok)); w.Code != http.StatusForbidden ||
			errorOf(t, w)["code"] != auth.CodeAdminBrowserOnly {
			t.Fatalf("전환 단계의 관리자 기기 토큰 지우기(confirm=%v) %d %s", confirm, w.Code, w.Body.String())
		}
	}
	shared := uiOpt(withCookie(LoginCookieName, sharedToken))
	if w := e.write(http.MethodPost, uiProjectViewPath, map[string]any{"project": "one", "axis": "archive"}, shared...); w.Code != http.StatusForbidden ||
		errorOf(t, w)["code"] != auth.CodeAdminAccountRequired {
		t.Fatalf("공용 토큰 로그인 쿠키의 보관 %d %s - 403 admin_account_required 여야 한다", w.Code, w.Body.String())
	}
	if got, err := e.st.GetProject(context.Background(), "one"); err != nil || !got.ArchivedAt.IsZero() {
		t.Fatalf("거절 뒤 프로젝트 %+v · %v - 그대로여야 한다", got, err)
	}
	if got := e.rawCell("SELECT count(*) FROM event"); got != events {
		t.Fatalf("거절된 지우기 · 보관이 이벤트를 남겼다: %s → %s", events, got)
	}
	if w := e.form(adminProjectRemovePath, url.Values{"id": {"two"}, "reason": {"정리"}, "confirm": {"1"}}, e.adminCookie); w.Code != http.StatusSeeOther {
		t.Fatalf("전환 단계에서 부트스트랩한 관리자의 관리 화면 지우기 %d %s", w.Code, w.Body.String())
	}
	if _, err := e.st.GetProject(context.Background(), "two"); err == nil {
		t.Fatal("전환 단계의 관리자가 관리 화면에서 못 지웠다")
	}
}

// TestProjectRemoveReplayOfADeviceRecordIsRefused 는 REST 지우기의 멱등 재생이 지금 주체로 프로젝트 판정(auth.RequireProjectAdmin)을
// 다시 재는지 본다: 관리자 계정의 기기 토큰 범위에 남은 옛 성공 기록(판정이 좁아지기 전의 판이 남긴 것)이 있어도, 같은 기기 · 같은 키 ·
// 같은 본문의 재시도는 403 admin_browser_only 이고 재생 표시가 없으며 원장(프로젝트 · 이벤트)이 그대로다. 옛 관리자 판정(RequireAdmin)
// 으로 재면 관리자 기기는 지나 옛 성공이 나간다 - 두 판정을 가르는 주체다.
func TestProjectRemoveReplayOfADeviceRecordIsRefused(t *testing.T) {
	e := newAccountEnv(t)
	adminTok := e.device("m-admin", e.admin.AccountID)
	if w := e.write(http.MethodPost, "/api/v1/sessions", map[string]any{
		"project": "gone", "project_path": e.repo, "machine_id": "m-admin", "hostname": "h",
		"worktree": e.repo, "cc_session_id": "cc-gone",
	}, bearer(adminTok)); w.Code != http.StatusCreated && w.Code != http.StatusOK {
		t.Fatalf("세션 열기 %d %s", w.Code, w.Body.String())
	}
	const path, key, body = "/api/v1/projects/gone/remove", "pr:replay-1", `{"reason":"정리","confirm":true}`
	device := auth.Principal{Kind: auth.KindDevice, AccountID: e.admin.AccountID, MachineID: "m-admin"}
	if err := e.st.PutIdemRecord(context.Background(), store.IdemRecord{
		Key: ScopeIdempotencyKey(device, key), Fingerprint: Fingerprint(http.MethodPost, path, []byte(body)),
		Status: http.StatusOK, ContentType: contentTypeJSON, Body: []byte(`{"project":"gone","removed":true}`),
	}, 0, 0); err != nil {
		t.Fatal(err)
	}
	events := e.rawCell("SELECT count(*) FROM event")
	w := e.do(http.MethodPost, path, body, withKey(key), bearer(adminTok))
	if w.Code != http.StatusForbidden || w.Header().Get("Idempotency-Replayed") == "true" || errorOf(t, w)["code"] != auth.CodeAdminBrowserOnly {
		t.Fatalf("관리자 기기의 옛 성공 재생 %d replayed=%q %s - 403 admin_browser_only 여야 한다", w.Code, w.Header().Get("Idempotency-Replayed"), w.Body.String())
	}
	if _, err := e.st.GetProject(context.Background(), "gone"); err != nil {
		t.Fatalf("거절된 재생 뒤 프로젝트가 없다: %v", err)
	}
	if got := e.rawCell("SELECT count(*) FROM event"); got != events {
		t.Fatalf("거절된 재생이 이벤트를 남겼다: %s → %s", events, got)
	}
}

// TestProjectViewReplayRechecksTheProjectAdminJudgment 는 보관의 멱등 재생이 지금 주체로 같은 판정을 다시 재는지 본다: 관리자 화면
// 세션이 낸 보관의 성공은 관리자인 동안 같은 키로 재생되고, 회원으로 내려간 뒤의 같은 키는 403 admin_only 이고 재생 표시가 없다.
func TestProjectViewReplayRechecksTheProjectAdminJudgment(t *testing.T) {
	u := newUIEnv(t)
	admWeb := u.webSession(u.adminID)
	body, key := map[string]any{"project": uiOther, "axis": "archive"}, withKey("pv:replay-1")
	u.okBody(t, u.write(http.MethodPost, "/ui/project-view", body, append(uiOpt(admWeb), key)...), "보관")
	if w := u.write(http.MethodPost, "/ui/project-view", body, append(uiOpt(admWeb), key)...); w.Code != http.StatusOK || w.Header().Get("Idempotency-Replayed") != "true" {
		t.Fatalf("관리자의 재생 %d replayed=%q - 대조군", w.Code, w.Header().Get("Idempotency-Replayed"))
	}
	u.rawExec("UPDATE account SET role = 'member' WHERE id = " + sqlLit(u.adminID))
	w := u.write(http.MethodPost, "/ui/project-view", body, append(uiOpt(admWeb), key)...)
	if w.Code != http.StatusForbidden || w.Header().Get("Idempotency-Replayed") == "true" || errorOf(t, w)["code"] != auth.CodeAdminOnly {
		t.Fatalf("강등 뒤 재생 %d replayed=%q %s - 403 admin_only 여야 한다", w.Code, w.Header().Get("Idempotency-Replayed"), w.Body.String())
	}
}

// TestUIProjectViewJudgesBeforeTheBody 는 보드의 핀 · 보관(/ui/project-view)이 본문을 풀기 전에 프로젝트 판정을 하는지 본다: 회원의 화면
// 세션은 깨진 본문 · 모르는 축 · 정상 축 어느 것이든 400 이 아니라 403 admin_only 이고, 원장이 그대로다.
func TestUIProjectViewJudgesBeforeTheBody(t *testing.T) {
	u := newUIEnv(t)
	for name, body := range map[string]any{
		"깨진 본문": `{"project":`,
		"모르는 축": map[string]any{"project": uiOther, "axis": "nope"},
		"정상 축":  map[string]any{"project": uiOther, "axis": "archive"},
	} {
		w := u.write(http.MethodPost, "/ui/project-view", body, uiOpt(u.aliceWeb)...)
		if w.Code != http.StatusForbidden || errorOf(t, w)["code"] != auth.CodeAdminOnly {
			t.Fatalf("회원의 %s %d %s - 본문을 풀기 전에 403 admin_only 여야 한다", name, w.Code, w.Body.String())
		}
	}
	if got, err := u.st.GetProject(context.Background(), uiOther); err != nil || !got.ArchivedAt.IsZero() {
		t.Fatalf("거절 뒤 프로젝트 %+v · %v", got, err)
	}
}

// projectRowWrite 는 프로젝트 행을 지우거나 그 표시 축(핀 · 보관)을 바꾸는 SQL 인가다 - 되돌릴 수 없는(또는 모든 계정이 함께 보는 줄을
// 바꾸는) 프로젝트 쓰기를 이름이 아니라 SQL 로 찾는다. 스키마를 붙인 이름(fd.project) · 따옴표 이름("project") · 별칭도 잡고,
// project_* 표(project_subproject …)는 아니다. 글은 authzaudit 가 따옴표를 풀고 글 상수 · 이어 붙이기를 접은 것이다(SqlTexts).
var projectRowWrite = regexp.MustCompile(`(?is)\bDELETE\s+FROM\s+(?:"?\w+"?\.)?"?project"?(?:[\s;)]|$)` +
	`|\bUPDATE\s+(?:ONLY\s+)?(?:"?\w+"?\.)?"?project"?(?:\s+(?:AS\s+)?\w+)?\s+SET\b[^;]*\b(?:archived_at|pinned_at)\b`)

// TestProjectRowWriteMatchesTheSpellings 는 SQL 판정(projectRowWrite)의 철자 표다 - 스키마 · 따옴표 · 별칭 · 핀 축이 빠지면 새 쓰기가
// 감사 밖으로 나간다.
func TestProjectRowWriteMatchesTheSpellings(t *testing.T) {
	for sql, want := range map[string]bool{
		`DELETE FROM project WHERE id = ?`:                           true,
		`DELETE FROM fd.project WHERE id = ?`:                        true,
		`delete from "project" where id = ?`:                         true,
		`DELETE FROM "fd"."project" WHERE id = ?`:                    true,
		`UPDATE project SET pinned_at = ? WHERE id = ?`:              true,
		`UPDATE project SET archived_at = ? WHERE id = ?`:            true,
		`UPDATE fd."project" p SET pinned_at = NULL WHERE p.id = ?`:  true,
		`UPDATE ONLY project AS p SET archived_at = now()`:           true,
		`DELETE FROM project_subproject WHERE project = ?`:           false,
		`UPDATE project SET path = ? WHERE id = ?`:                   false,
		`UPDATE project_subproject SET archived_at = ? WHERE id = ?`: false,
		`SELECT pinned_at, archived_at FROM project`:                 false,
	} {
		if got := projectRowWrite.MatchString(sql); got != want {
			t.Errorf("projectRowWrite(%q) = %v, %v 여야 한다", sql, got, want)
		}
	}
}

// TestProjectWritesAllPassTheProjectAdminJudgment 는 감사다. 프로젝트 행 쓰기(projectRowWrite)에 닿는 store 메서드를 SQL 로 찾고:
//   - store: 그 메서드는 모두 *Store 메서드이고, 그 SQL 에 닿는 일은 전부 Tx 의 첫 일로 store.Actor 인자를 RequireActor 로 재는 그 한 Tx
//     안의 판정 뒤다(authzaudit.TxFirstRequiresActor - 별도 Tx · Tx 앞 · 판정 앞 · 판정 없는 *Tx 메서드가 빨갛다).
//   - service · api · web 에서 그 메서드를 부르는 자리는 전부 그 호출의 인자에 Principal: principalOf(ctx) · Permit:
//     auth.RequireProjectAdmin 인 store.Actor 합성 글자를 싣는다(projectAdminPermitted - 꾸민 주체 · 넓은 판정 · 변수로 넘긴 Actor 가 빨갛다).
//   - 그 호출을 품은 service 함수는 첫 문장에서 auth.RequireProjectAdmin(principalOf(ctx)) 로 거른다(세기 · 모르는 축도 판정 뒤다).
//   - 라우트 표(api 의 routes · web 의 New)에서 그 쓰기에 닿는 처리기는 전부 멱등 재생에서 같은 판정을 다시 잰다(replayNeedsProjectAdmin).
func TestProjectWritesAllPassTheProjectAdminJudgment(t *testing.T) {
	dir := apiSourceDir(t)
	root := authzaudit.Root(filepath.Join(dir, "api.go"))
	st, err := authzaudit.LoadStoreMatching(root, projectRowWrite.MatchString)
	if err != nil {
		t.Fatal(err)
	}
	var sinks []string
	for name := range st.Writes {
		sinks = append(sinks, name)
	}
	sort.Strings(sinks)
	t.Logf("프로젝트 행 쓰기에 닿는 store 메서드 %d개: %v", len(sinks), sinks)
	for _, must := range []string{"RemoveProject", "SetProjectView"} {
		if st.Writes[must] == nil {
			t.Fatalf("store.%s 가 프로젝트 행 쓰기로 안 잡힌다 - 훑기가 무너졌다", must)
		}
	}
	for _, name := range sinks {
		for _, bad := range st.TxFirstRequiresActor(name) {
			t.Errorf("store.%s: %s", name, bad)
		}
	}
	svc, err := authzaudit.Load(st, authzaudit.Options{Dir: filepath.Join(root, "internal", "service"), Recv: "Service", StoreVia: []string{"s.st"}})
	if err != nil {
		t.Fatal(err)
	}
	api, err := authzaudit.Load(st, authzaudit.Options{Dir: dir, Recv: "server", StoreVia: []string{"s.st"},
		Via: map[string]*authzaudit.Graph{"s.svc": svc}})
	if err != nil {
		t.Fatal(err)
	}
	web, err := authzaudit.Load(st, authzaudit.Options{Dir: filepath.Join(root, "internal", "web"), Recv: "handler",
		StoreVia: []string{"st", "h.svc.Store()"}, Via: map[string]*authzaudit.Graph{"h.svc": svc}})
	if err != nil {
		t.Fatal(err)
	}

	calls := 0
	for _, g := range []*authzaudit.Graph{svc, api, web} {
		for _, f := range g.Funcs {
			for _, at := range f.Write {
				calls++
				if !projectAdminPermitted(g.Fset, f.Decl, at) {
					t.Errorf("%s(%s) 가 프로젝트 행 쓰기를 Principal: principalOf(ctx) · Permit: auth.RequireProjectAdmin 인 store.Actor 없이 부른다",
						f.Key, g.Fset.Position(at))
				}
				if g != svc || !authzaudit.FirstIsCallGuard(g.Fset, f.Decl, projectAdminFirst) {
					t.Errorf("%s(%s) 가 프로젝트 행 쓰기를 부르는데 첫 문장이 `if err := %s; err != nil { return …err… }` 가 아니다(service 만 부른다)",
						f.Key, g.Fset.Position(at), projectAdminFirst)
				}
			}
		}
	}
	if calls < 2 {
		t.Fatalf("프로젝트 행 쓰기 호출 자리 %d개 - 훑기가 무너졌다", calls)
	}

	reached := map[string]string{}
	for _, side := range []struct {
		g      *authzaudit.Graph
		routes string
		web    bool
	}{{api, "s.routes", false}, {web, "New", true}} {
		routes, err := side.g.RouteHandlers(side.routes)
		if err != nil {
			t.Fatal(err)
		}
		for pat, h := range routes {
			path := side.g.ReachesWrite(h)
			if path == nil {
				continue
			}
			method, p, _ := strings.Cut(pat, " ")
			concrete := regexp.MustCompile(`\{[^}]*\}`).ReplaceAllString(p, "x")
			pattern := pat
			if side.web {
				pattern = "/" // web 의 라우트는 api mux 의 Fallback 뒤라 mux 가 고르는 패턴이 "/" 다(ReplayRule)
			}
			reached[pat] = strings.Join(path, " → ")
			if got := ReplayRule(method, pattern, concrete); got != replayNeedsProjectAdmin {
				t.Errorf("%s 가 프로젝트 행 쓰기에 닿는데(%s) 멱등 재생이 같은 판정을 다시 안 잰다(ReplayRule=%d)", pat, reached[pat], got)
			}
		}
	}
	var got []string
	for pat, path := range reached {
		got = append(got, pat)
		t.Logf("  %s: %s", pat, path)
	}
	sort.Strings(got)
	for _, must := range []string{"POST /api/v1/projects/{id}/remove", "POST " + adminProjectRemovePath, "POST " + uiProjectViewPath, "POST /actions/project-view"} {
		if _, ok := reached[must]; !ok {
			t.Errorf("%s 가 프로젝트 행 쓰기에 닿는다고 안 나온다 - 훑기가 무너졌다(찾은 것 %v)", must, got)
		}
	}
}

// projectAdminFirst 는 프로젝트 행 쓰기를 부르는 service 함수의 첫 판정 호출이다.
const projectAdminFirst = "auth.RequireProjectAdmin(principalOf(ctx))"

// projectAdminPermitted 는 fn 안의 at 자리 store 호출이 프로젝트 판정을 지나는가다: 그 호출의 인자에 Principal: principalOf(ctx) 이고
// Permit: auth.RequireProjectAdmin 인 store.Actor 합성 글자가 있다(store 가 그 Tx 의 첫 일로 RequireActor 로 잰다 - TxFirstRequiresActor).
// 앞선 다른 문장의 RequireActor(다른 분기 · 별도 Tx 일 수 있다) · 변수로 넘긴 Actor 는 인정하지 않는다.
func projectAdminPermitted(fset *token.FileSet, fn *ast.FuncDecl, at token.Pos) bool {
	ok := false
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		if x, isCall := n.(*ast.CallExpr); isCall && x.Pos() == at {
			for _, a := range x.Args {
				ok = ok || projectAdminActor(fset, a)
			}
		}
		return !ok
	})
	return ok
}

// projectAdminActor 는 e 가 Principal 이 principalOf(ctx) 이고 Permit 이 auth.RequireProjectAdmin 인 store.Actor 합성 글자인가다.
func projectAdminActor(fset *token.FileSet, e ast.Expr) bool {
	cl, isLit := e.(*ast.CompositeLit)
	if !isLit || (render(fset, cl.Type) != "store.Actor" && render(fset, cl.Type) != "Actor") {
		return false
	}
	permit, who := false, false
	for _, el := range cl.Elts {
		kv, isKV := el.(*ast.KeyValueExpr)
		if !isKV {
			continue
		}
		switch render(fset, kv.Key) {
		case "Permit":
			permit = render(fset, kv.Value) == "auth.RequireProjectAdmin"
		case "Principal":
			who = render(fset, kv.Value) == "principalOf(ctx)"
		}
	}
	return permit && who
}

// TestProjectAdminPermittedRefusesLookalikes 는 호출 자리 판정(projectAdminPermitted)의 음성 표다 - 각 꼴이 감사를 거짓으로 지나면 안 된다.
func TestProjectAdminPermittedRefusesLookalikes(t *testing.T) {
	for name, c := range map[string]struct {
		body string
		want bool
	}{
		"인자에 지금 주체 · 판정": {`return s.st.RemoveProject(ctx, id, store.Actor{Principal: principalOf(ctx), Permit: auth.RequireProjectAdmin}, s.now)`, true},
		"꾸민 주체":          {`return s.st.RemoveProject(ctx, id, store.Actor{Principal: auth.Principal{Role: auth.RoleAdmin}, Permit: auth.RequireProjectAdmin}, s.now)`, false},
		"주체 없음":          {`return s.st.RemoveProject(ctx, id, store.Actor{Permit: auth.RequireProjectAdmin}, s.now)`, false},
		"넓은 판정":          {`return s.st.RemoveProject(ctx, id, store.Actor{Principal: principalOf(ctx), Permit: auth.RequireAdmin}, s.now)`, false},
		"변수로 넘긴 Actor":   {"a := store.Actor{Principal: principalOf(ctx), Permit: auth.RequireProjectAdmin}\n\treturn s.st.RemoveProject(ctx, id, a, s.now)", false},
		"다른 분기의 판정":      {"if id == \"x\" {\n\t\tif _, err := t.RequireActor(store.Actor{Principal: principalOf(ctx), Permit: auth.RequireProjectAdmin}, now); err != nil {\n\t\t\treturn err\n\t\t}\n\t}\n\treturn s.st.RemoveProject(ctx, id, store.Actor{Principal: principalOf(ctx)}, s.now)", false},
		"별도 Tx 의 판정":     {"_ = s.st.Tx(ctx, func(t *store.Tx) error {\n\t\t_, err := t.RequireActor(store.Actor{Principal: principalOf(ctx), Permit: auth.RequireProjectAdmin}, now)\n\t\treturn err\n\t})\n\treturn s.st.RemoveProject(ctx, id, store.Actor{}, s.now)", false},
	} {
		src := "package p\n\nfunc (s *Service) W(ctx context.Context, id string) error {\n\t" + c.body + "\n}\n"
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, "p.go", src, 0)
		if err != nil {
			t.Fatalf("%s: %v\n%s", name, err, src)
		}
		fn := f.Decls[0].(*ast.FuncDecl)
		var at token.Pos
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			if call, ok := n.(*ast.CallExpr); ok && render(fset, call.Fun) == "s.st.RemoveProject" {
				at = call.Pos()
			}
			return true
		})
		if got := projectAdminPermitted(fset, fn, at); got != c.want {
			t.Errorf("%s: projectAdminPermitted = %v, %v 여야 한다\n%s", name, got, c.want, src)
		}
	}
}

func render(fset *token.FileSet, n ast.Node) string {
	var b strings.Builder
	_ = printer.Fprint(&b, fset, n)
	return b.String()
}
