package api

import (
	"context"
	"go/ast"
	"go/printer"
	"go/token"
	"net/http"
	"net/url"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/authzaudit"
)

// 프로젝트 지우기 · 보관은 관리자의 브라우저 로그인(과 전환 단계의 전권 주체)만 한다 - auth.JudgeProjectAdmin 한 판정.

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

// TestProjectRemoveInTransitionModeKeepsTheSharedToken 은 전환 단계의 갈래다: 공용 토큰(머리)은 옛 동작 그대로 지우고(fd project rm 의
// 길), 같은 서버의 관리자 계정 기기 토큰은 403 admin_browser_only 다.
func TestProjectRemoveInTransitionModeKeepsTheSharedToken(t *testing.T) {
	e := newEnv(t, func(o *Options) { o.Token = sharedToken })
	adminTok := e.device("m-admin", e.bootstrapOn("admin").AccountID)
	for _, p := range []string{"one", "two"} {
		if w := e.write(http.MethodPost, "/api/v1/sessions", map[string]any{
			"project": p, "project_path": e.repo, "machine_id": "m1", "hostname": "h", "worktree": e.repo, "cc_session_id": "cc-" + p,
		}, bearer(sharedToken)); w.Code != http.StatusCreated && w.Code != http.StatusOK {
			t.Fatalf("세션 열기 %d %s", w.Code, w.Body.String())
		}
	}
	body := map[string]any{"reason": "정리", "confirm": true}
	if w := e.write(http.MethodPost, "/api/v1/projects/one/remove", body, bearer(adminTok)); w.Code != http.StatusForbidden ||
		errorOf(t, w)["code"] != auth.CodeAdminBrowserOnly {
		t.Fatalf("전환 단계의 관리자 기기 토큰 지우기 %d %s", w.Code, w.Body.String())
	}
	if gone := e.okBody(t, e.write(http.MethodPost, "/api/v1/projects/two/remove", body, bearer(sharedToken)), "공용 토큰 지우기"); gone["removed"] != true {
		t.Fatalf("공용 토큰이 못 지웠다: %v", gone)
	}
	if _, err := e.st.GetProject(context.Background(), "one"); err != nil {
		t.Fatalf("거절된 프로젝트가 없다: %v", err)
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

// projectRowWrite 는 프로젝트 행을 지우거나 그 보관 축을 바꾸는 SQL 글자인가다 - 되돌릴 수 없는(또는 모든 계정이 함께 보는 줄을 바꾸는)
// 프로젝트 쓰기를 이름이 아니라 SQL 로 찾는다. project_* 표(project_subproject …)는 아니다.
var projectRowWrite = regexp.MustCompile(`(?is)\bDELETE\s+FROM\s+project\b|\bUPDATE\s+project\s+SET\b[^;]*\barchived_at\b`)

// TestProjectWritesAllPassTheProjectAdminJudgment 는 감사다. 프로젝트 행 쓰기(projectRowWrite)에 닿는 store 메서드를 SQL 로 찾고:
//   - service · api · web 에서 그 메서드를 부르는 자리는 전부 auth.RequireProjectAdmin 을 Permit 으로 실은 store.Actor 를 그 호출에
//     넘기거나, 그 앞에서 같은 Actor 로 RequireActor 를 불러 거절이면 return 한다(판정을 빼거나 넓은 판정으로 바꾸거나 결과를 버리면 빨갛다).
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
					t.Errorf("%s(%s) 가 프로젝트 행 쓰기를 auth.RequireProjectAdmin 판정 없이 부른다", f.Key, g.Fset.Position(at))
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

// projectAdminPermitted 는 fn 안의 at 자리 store 호출이 프로젝트 판정을 지나는가다: 그 호출의 인자에 Permit: auth.RequireProjectAdmin 인
// store.Actor 합성 글자가 있거나(store 가 그 Tx 안에서 RequireActor 로 잰다), 그 앞에 `if _, err := X.RequireActor(그 Actor, …); err != nil
// { return …err… }` 가 있다.
func projectAdminPermitted(fset *token.FileSet, fn *ast.FuncDecl, at token.Pos) bool {
	ok := false
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.CallExpr:
			if x.Pos() == at {
				for _, a := range x.Args {
					ok = ok || projectAdminActor(fset, a)
				}
			}
		case *ast.IfStmt:
			if x.Pos() >= at {
				return true
			}
			as, isAssign := x.Init.(*ast.AssignStmt)
			if !isAssign || len(as.Lhs) != 2 || len(as.Rhs) != 1 {
				return true
			}
			call, isCall := as.Rhs[0].(*ast.CallExpr)
			errID, isIdent := as.Lhs[1].(*ast.Ident)
			if !isCall || !isIdent || len(call.Args) == 0 || !projectAdminActor(fset, call.Args[0]) {
				return true
			}
			if sel, isSel := call.Fun.(*ast.SelectorExpr); !isSel || sel.Sel.Name != "RequireActor" {
				return true
			}
			if bin, isBin := x.Cond.(*ast.BinaryExpr); !isBin || bin.Op != token.NEQ || render(fset, bin.X) != errID.Name || render(fset, bin.Y) != "nil" {
				return true
			}
			for _, s := range x.Body.List {
				if ret, isRet := s.(*ast.ReturnStmt); isRet {
					for _, r := range ret.Results {
						if render(fset, r) == errID.Name {
							ok = true
						}
					}
				}
			}
		}
		return true
	})
	return ok
}

// projectAdminActor 는 e 가 Permit 이 auth.RequireProjectAdmin 인 store.Actor 합성 글자인가다.
func projectAdminActor(fset *token.FileSet, e ast.Expr) bool {
	cl, isLit := e.(*ast.CompositeLit)
	if !isLit || (render(fset, cl.Type) != "store.Actor" && render(fset, cl.Type) != "Actor") {
		return false
	}
	for _, el := range cl.Elts {
		if kv, isKV := el.(*ast.KeyValueExpr); isKV && render(fset, kv.Key) == "Permit" && render(fset, kv.Value) == "auth.RequireProjectAdmin" {
			return true
		}
	}
	return false
}

func render(fset *token.FileSet, n ast.Node) string {
	var b strings.Builder
	_ = printer.Fprint(&b, fset, n)
	return b.String()
}
