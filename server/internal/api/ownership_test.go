package api

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/authzaudit"
	"github.com/kweiza/flightdeck/internal/judge"
)

// 소유권 - 기기 X 의 토큰으로 기기 Y 의 세션을 부르는 쓰기는 전부 403 에 원장 변화 0 이다(스펙 성공 기준). 판정은
// service.CanActOnSession 하나이고, 이 파일은 HTTP 표면의 전수를 잰다: 세션을 부르는 쓰기 경로를 소스에서 훑은 목록과 아래 표가
// 같아야 하고(새 경로가 표 없이 생기면 빨갛다), 표의 요청마다 남의 기기 토큰은 403 · 원장 그대로, 세션을 연 기기는 403 이 아니다.

// sessionWriteCase 는 세션을 부르는 요청 하나다. route 는 routes() 의 패턴 그대로다(감사가 그것으로 맞댄다).
type sessionWriteCase struct {
	route  string
	method string
	path   func(sess string) string
	body   func(sess string) map[string]any
}

// screen 은 이 요청이 화면 쓰기인가다 - 손 꼬리표가 아니라 운영 판정(JudgeScreenWrite)으로 잰다. 화면 쓰기는 쿠키 + 같은 출처만 받고(요청에
// 출처를 싣는다), 화면 주체에게 세션은 없다: 기기 토큰은 세션 판정 앞에서 화면 전용 403(account_screen_only)이고, 화면 세션이 실은
// session_id 는 누구의 것이든 400 subproject_session 이다. 그래서 「세션을 연 기기는 판정을 지난다」는 이 꼴에 없다(기기는 이 길을 못 쓴다).
func (c sessionWriteCase) screen() bool {
	_, path, _ := strings.Cut(c.route, " ")
	return JudgeScreenWrite(c.method, path).Screen
}

const ownItem = "own-1"

func sessionWriteCases() []sessionWriteCase {
	onSess := func(suffix string) func(string) string {
		return func(s string) string { return "/api/v1/sessions/" + s + suffix }
	}
	fixed := func(p string) func(string) string { return func(string) string { return p } }
	withSess := func(m map[string]any) func(string) map[string]any {
		return func(s string) map[string]any {
			out := map[string]any{"project": testProject, "session_id": s}
			for k, v := range m {
				out[k] = v
			}
			return out
		}
	}
	plain := func(m map[string]any) func(string) map[string]any { return func(string) map[string]any { return m } }
	item := "/api/v1/items/" + ownItem
	return []sessionWriteCase{
		{"PATCH /api/v1/sessions/{id}", http.MethodPatch, onSess(""), plain(map[string]any{"state": "blocked", "why": "남이 막았다"})},
		{"POST /api/v1/sessions/{id}/signals", http.MethodPost, onSess("/signals"), plain(map[string]any{"kind": "prompt"})},
		{"POST /api/v1/sessions/{id}/signals", http.MethodPost, onSess("/signals"), // 대화 표지 몸
			plain(map[string]any{"kind": "ask_mark", "mark": map[string]any{"cc": "cc-stolen", "shape": "yesno", "text": "남의 질문"}})},
		{"POST /api/v1/sessions/{id}/workspaces", http.MethodPost, onSess("/workspaces"), plain(map[string]any{"project": testProject, "path": "/srv/other", "is_primary": false})},
		{"POST /api/v1/sessions/{id}/rekey", http.MethodPost, onSess("/rekey"), plain(map[string]any{"cc_session_id": "cc-stolen"})},
		{"POST /api/v1/sessions/{id}/close-idle", http.MethodPost, onSess("/close-idle"), plain(map[string]any{"why": "남이 닫았다"})},
		{"POST /api/v1/sessions/{id}/prescriptions", http.MethodPost, onSess("/prescriptions"), plain(map[string]any{})},
		{"POST /api/v1/items", http.MethodPost, fixed("/api/v1/items"), withSess(map[string]any{"id": "x-1", "title": "t", "body": "b"})},
		{"POST /api/v1/items/{id}/claim", http.MethodPost, fixed(item + "/claim"), withSess(nil)},
		{"POST /api/v1/items/{id}/take", http.MethodPost, fixed(item + "/take"), withSess(map[string]any{"session_cc": "cc-stolen"})},
		{"POST /api/v1/claims/leave", http.MethodPost, fixed("/api/v1/claims/leave"), withSess(map[string]any{"item_id": ownItem, "reason": "남이 놓았다"})},
		{"POST /api/v1/items/{id}/move", http.MethodPost, fixed(item + "/move"), withSess(map[string]any{"to": "elsewhere"})},
		{"POST /api/v1/items/{id}/after/cut", http.MethodPost, fixed(item + "/after/cut"), withSess(map[string]any{"dep": map[string]any{"item": "dep-1"}})},
		{"POST /api/v1/items/{id}/label", http.MethodPost, fixed(item + "/label"), withSess(map[string]any{"add": []string{"stolen"}})},
		{"POST /api/v1/items/{id}/amend", http.MethodPost, fixed(item + "/amend"), withSess(map[string]any{"title": "남이 고친 제목", "reason": "남"})},
		{"POST /api/v1/items/{id}/amend/conditional", http.MethodPost, fixed(item + "/amend/conditional"), withSess(map[string]any{
			"body": "남이 고친 본문", "reason": "남", "expected_body_sha256": strings.Repeat("a", 64)})},
		{"POST /api/v1/items/card", http.MethodPost, fixed("/api/v1/items/card"), withSess(map[string]any{"id": "x-2", "title": "t", "body": "b",
			"lines": map[string]any{"human": []string{"남이 맡겼다"}}})},
		{"POST /api/v1/items/{id}/amend/card", http.MethodPost, fixed(item + "/amend/card"), withSess(map[string]any{
			"lines": map[string]any{"human": []string{"남이 고쳤다"}}, "reason": "남"})},
		{"POST /api/v1/items/{id}/finish/card", http.MethodPost, fixed(item + "/finish/card"), withSess(map[string]any{
			"outcome": "dropped", "title": "남의 마무리", "body": "b", "close_reason": "남이 닫았다",
			"followups": []map[string]any{{"id": "own-fu", "title": "남의 후속", "lines": map[string]any{"human": []string{"남"}}}}})},
		{"POST /api/v1/judgments", http.MethodPost, fixed("/api/v1/judgments"), withSess(map[string]any{"kind": "decision", "title": "남의 판단", "body": "b"})},
		{"POST /api/v1/landing", http.MethodPost, fixed("/api/v1/landing"), withSess(map[string]any{"mode": "acquire"})},
		{"POST /api/v1/landing", http.MethodPost, fixed("/api/v1/landing"), withSess(map[string]any{"mode": "report", "kind": "ok"})},
		{"POST /api/v1/landing", http.MethodPost, fixed("/api/v1/landing"), withSess(map[string]any{"mode": "leave", "detail": "남이 뺐다"})},
		{"POST /api/v1/items/{id}/finish", http.MethodPost, fixed(item + "/finish"), withSess(map[string]any{
			"outcome": "dropped", "title": "남의 마무리", "body": "b", "close_reason": "남이 닫았다"})},
		{"POST /api/v1/projects/{id}/subprojects", http.MethodPost, fixed("/api/v1/projects/" + testProject + "/subprojects"),
			func(s string) map[string]any {
				return map[string]any{"op": "set", "name": "web", "paths": []string{"web"}, "reason": "남이 정했다", "session_id": s}
			}},
		{"POST /api/v1/items/{id}/subproject", http.MethodPost, fixed(item + "/subproject"), withSess(map[string]any{"auto": true})},
		{"POST /api/v1/items/{id}/parent", http.MethodPost, fixed(item + "/parent"), withSess(map[string]any{"parent": nil})},
		// 손 확인은 확인한 세션을 싣는다 - 세션 재인가가 계정 대상 확인보다 먼저라 없는 알림 번호여도 남의 세션은 403 이다.
		{"POST /api/v1/notifications/{id}/ack", http.MethodPost, fixed("/api/v1/notifications/7/ack"), withSess(nil)},
		// 원장에 쓰는 GET 이다(추천은 pick 평가를 남긴다) - 같은 판정을 지난다.
		{"GET /api/v1/items/next", http.MethodGet, func(s string) string { return "/api/v1/items/next?project=" + testProject + "&session_id=" + s }, nil},
		// 갈래 관리 화면의 정의 쓰기 - 디코더가 session_id 를 받아(조용히 버리지 않는다) 공통 관문이 거절한다.
		{"POST /ui/subprojects", http.MethodPost, fixed("/ui/subprojects"), withSess(map[string]any{
			"op": "set", "name": "web", "paths": []string{"web"}, "reason": "남이 정했다", "expected_rev": 0})},
	}
}

// ledgerPrint 는 원장 전부(모든 표의 모든 행)의 지문이다: 표 → 행들을 정렬해 이은 sha256. 표 목록은 카탈로그에서 읽는다.
func (e *env) ledgerPrint() map[string]string {
	e.t.Helper()
	db := e.st.DB()
	rows, err := db.Query(`SELECT tablename FROM pg_tables WHERE schemaname = current_schema()`)
	if err != nil {
		e.t.Fatal(err)
	}
	var tables []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			e.t.Fatal(err)
		}
		tables = append(tables, n)
	}
	rows.Close()
	if len(tables) < 20 {
		e.t.Fatalf("원장 표가 %d개뿐이다 - 카탈로그 읽기가 무너졌다", len(tables))
	}
	out := map[string]string{}
	for _, tb := range tables {
		out[tb] = tableDigest(e.t, db, tb)
	}
	return out
}

func tableDigest(t *testing.T, db *sql.DB, table string) string {
	t.Helper()
	rows, err := db.Query(`SELECT * FROM "` + table + `"`)
	if err != nil {
		t.Fatalf("%s 읽기: %v", table, err)
	}
	defer rows.Close()
	cols, _ := rows.Columns()
	var lines []string
	for rows.Next() {
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			t.Fatal(err)
		}
		var b strings.Builder
		for _, v := range vals {
			if bs, ok := v.([]byte); ok {
				v = string(bs)
			}
			fmt.Fprintf(&b, "%q|", fmt.Sprint(v))
		}
		lines = append(lines, b.String())
	}
	sort.Strings(lines)
	sum := sha256.Sum256([]byte(strings.Join(lines, "\n")))
	return strconv.Itoa(len(lines)) + ":" + hex.EncodeToString(sum[:8])
}

func changedTables(before, after map[string]string) []string {
	var out []string
	for k, v := range after {
		if before[k] != v {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}

// TestSessionWritesRefuseAnotherDevicesToken 은 성공 기준 그대로다: 세션을 부르는 쓰기 전부를 남의 기기 토큰(같은 계정의 다른
// 기기 · 다른 계정의 기기)으로 부르면 403 session_not_yours 이고 원장의 어느 표도 안 바뀐다. 그 뒤 세션을 연 기기의 토큰으로 같은
// 요청을 보내면 403 이 아니다(판정이 막는 것이 요청의 꼴이 아니라 주체다).
func TestSessionWritesRefuseAnotherDevicesToken(t *testing.T) {
	e := newEnv(t, func(o *Options) { o.Token = sharedToken })
	grant := e.bootstrapOn("admin")
	owner := grant.AccountID
	victim := bearer(e.device("m-victim", owner))
	e.member("kim")
	// 공격자마다 거절의 꼴이 다르다: 기기 토큰은 인가의 403 이고, 화면 쿠키(소유자 계정 · 관리자)는 REST 가 헤더만 받아 인증의
	// 401 이다 - 어느 쪽이든 원장 변화는 0 이다.
	// 화면 쓰기(sessionWriteCase.screen)에서는 거절의 꼴이 바뀐다: 기기 토큰은 화면 전용 403, 화면 쿠키는 세션을 댄 것 자체가 400 이다.
	type refusal struct {
		want int
		code string
	}
	attackers := map[string]struct {
		tok          reqOpt
		rest, screen refusal
	}{
		"같은 계정 다른 기기": {bearer(e.device("m-other", owner)), refusal{http.StatusForbidden, "session_not_yours"},
			refusal{http.StatusForbidden, auth.CodeAccountScreenOnly}},
		"다른 계정의 기기": {bearer(e.device("m-kim", "kim")), refusal{http.StatusForbidden, "session_not_yours"},
			refusal{http.StatusForbidden, auth.CodeAccountScreenOnly}},
		"화면 세션 쿠키(소유자 · 관리자)": {withCookie(SessionCookieName, e.exchange(grant.LoginCode)), refusal{http.StatusUnauthorized, "unauthorized"},
			refusal{http.StatusBadRequest, "subproject_session"}},
	}
	sess := e.openSessionWith("cc-victim", nil, victim)
	e.openSessionWith("cc-elsewhere", map[string]any{"project": "elsewhere"}, victim) // move 의 대상 프로젝트
	e.okBody(t, e.write(http.MethodPost, "/api/v1/items", map[string]any{
		"project": testProject, "session_id": sess, "id": ownItem, "title": "t", "body": "b",
	}, victim), "항목")
	e.okBody(t, e.write(http.MethodPost, "/api/v1/items/"+ownItem+"/claim",
		map[string]any{"project": testProject, "session_id": sess}, victim), "선점")

	guidanceRead := 0 // 회수 명령을 실은 403 처방을 실제로 읽은 수 - 0 이면 아래 단정이 빈 단정이다
	send := func(c sessionWriteCase, tok reqOpt) (int, string) {
		var body any
		if c.body != nil {
			body = c.body(sess)
		}
		opts := []reqOpt{tok}
		if c.screen() {
			opts = append(opts, screenOrigin())
		}
		w := e.write(c.method, c.path(sess), body, opts...)
		code := ""
		if w.Code >= 400 {
			detail := errorOf(t, w)
			code, _ = detail["code"].(string)
			// ★ 403 session_not_yours 의 처방(실제 응답 - ClassifyError 를 거친 글)은 받는 쪽이 같은 계정의 다른 기기여도 회수를 단독 길로
			//   내지 않는다: 그 카드를 연 기기에서 이어 하라가 먼저이고, 회수 명령은 「그 카드가 끝났을 때만」 조건 뒤에만 선다.
			if code == "session_not_yours" {
				g, _ := detail["guidance"].(string)
				if strings.Contains(g, "fd claim release") {
					guidanceRead++
				}
				if why := judge.ReclaimUnconditioned(g, "그 카드를 연 기기에서 이어 한다"); why != "" {
					t.Errorf("%s 의 403 처방: %s\n%s", c.route, why, g)
				}
			}
		}
		return w.Code, code
	}
	cases := sessionWriteCases()
	for name, a := range attackers {
		for _, c := range cases {
			before := e.ledgerPrint()
			status, code := send(c, a.tok)
			want := a.rest
			if c.screen() {
				want = a.screen
			}
			if status != want.want || code != want.code {
				t.Errorf("%s · %s(%s): %d %s - %d %s 여야 한다", name, c.route, c.path(sess), status, code, want.want, want.code)
			}
			if ch := changedTables(before, e.ledgerPrint()); len(ch) > 0 {
				t.Errorf("%s · %s: 거절된 쓰기가 원장 표 %v 를 바꿨다", name, c.route, ch)
			}
		}
	}
	if guidanceRead == 0 {
		t.Error("403 session_not_yours 처방에서 회수 명령을 한 번도 못 읽었다 - 처방 단정이 빈 단정이다")
	}
	// 세션을 연 기기는 같은 요청들이 판정을 지난다(그 뒤의 업무 거절 4xx 는 이 시험의 축이 아니다).
	for _, c := range cases {
		if c.screen() {
			continue // 기기는 화면 쓰기를 못 쓴다 - 위 공격자 줄이 그 403 을 잰다
		}
		if status, code := send(c, victim); status == http.StatusForbidden || status >= 500 {
			t.Errorf("세션을 연 기기의 %s 가 %d %s 다 - 판정을 지나야 한다", c.route, status, code)
		}
	}
}

// TestSessionWriteRoutesAreAllInTheOwnershipTable 은 감사다: routes() 의 쓰기 경로 중 세션을 부르는 것(경로가
// /api/v1/sessions/{id} 아래이거나, 읽는 본문에 session_id 칸이 있다)이 위 표의 경로와 정확히 같다. 개수를 따로 찍는다.
func TestSessionWriteRoutesAreAllInTheOwnershipTable(t *testing.T) {
	dir := apiSourceDir(t)
	fset := token.NewFileSet()
	files, err := filepath.Glob(filepath.Join(dir, "*.go"))
	if err != nil {
		t.Fatal(err)
	}
	structs := bodyStructs(t, fset)
	funcs := map[string]*ast.FuncDecl{}
	var routesFn *ast.FuncDecl
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		af, err := parser.ParseFile(fset, f, src, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(af, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.FuncDecl:
				funcs[x.Name.Name] = x
				if x.Name.Name == "routes" {
					routesFn = x
				}
			}
			return true
		})
	}
	if routesFn == nil {
		t.Fatal("routes() 를 못 찾았다")
	}
	readsSessionID := func(handler string) bool {
		fn := funcs[handler]
		if fn == nil || fn.Body == nil {
			return false
		}
		found := false
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok || !bodyDecoder(sel.Sel.Name) || len(call.Args) != 3 {
				return true
			}
			if un, ok := call.Args[2].(*ast.UnaryExpr); ok {
				if id, ok := un.X.(*ast.Ident); ok {
					if owner, st := resolveDecodeTarget(fn, id.Name, structs); st != nil {
						for _, tag := range bodyTags(owner, st, structs) {
							found = found || tag == "session_id"
						}
					}
				}
			}
			return true
		})
		return found
	}
	writes, got := 0, map[string]bool{}
	ast.Inspect(routesFn.Body, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok || len(call.Args) != 2 {
			return true
		}
		if sel, ok := call.Fun.(*ast.SelectorExpr); !ok || sel.Sel.Name != "HandleFunc" {
			return true
		}
		lit, ok := call.Args[0].(*ast.BasicLit)
		h, ok2 := call.Args[1].(*ast.SelectorExpr)
		if !ok || !ok2 {
			return true
		}
		pat, _ := strconv.Unquote(lit.Value)
		method, path, ok := strings.Cut(pat, " ")
		if !ok || !isWrite(method) {
			return true
		}
		writes++
		if strings.HasPrefix(path, "/api/v1/sessions/{id}") || readsSessionID(h.Sel.Name) {
			got[pat] = true
		}
		return true
	})
	want := map[string]bool{}
	for _, c := range sessionWriteCases() {
		if isWrite(c.method) {
			want[c.route] = true
		}
	}
	var gotList, wantList []string
	for k := range got {
		gotList = append(gotList, k)
	}
	for k := range want {
		wantList = append(wantList, k)
	}
	sort.Strings(gotList)
	sort.Strings(wantList)
	t.Logf("쓰기 경로 %d개 중 세션을 부르는 것 %d개(표의 요청 %d개):\n  %s", writes, len(gotList), len(sessionWriteCases()),
		strings.Join(gotList, "\n  "))
	if writes < 25 {
		t.Fatalf("쓰기 경로가 %d개뿐이다 - 훑기가 무너졌다", writes)
	}
	if strings.Join(gotList, ",") != strings.Join(wantList, ",") {
		t.Fatalf("세션을 부르는 쓰기 경로와 소유권 표가 다르다:\n  훑은 것 %v\n  표 %v\n새 경로면 sessionWriteCases 에 올려라", gotList, wantList)
	}
}

// TestOpenSessionOfUnregisteredProjectIsOwnerPathOnly 는 등록 단계의 세션 열기다: 소유자 밖 계정 기기의 미등록 프로젝트 열기는 409
// project_unregistered 이고 원장이 안 바뀐다(자동 등록 · 기기 행 · 세션 행 · 실패 이벤트 0). 소유자 계정의 기기 · 공용 토큰(전환 단계)은
// 지금처럼 자동 등록으로 연다(깃발 기본 켬). 등록 뒤에는 같은 요청이 선다 - 「소유자 밖 세션 열기 막기」가 풀렸다.
func TestOpenSessionOfUnregisteredProjectIsOwnerPathOnly(t *testing.T) {
	e := newEnv(t, func(o *Options) { o.Token = sharedToken })
	owner := e.bootstrapOn("admin").AccountID
	e.member("kim")
	kim := bearer(e.device("m-kim", "kim"))
	before := e.ledgerPrint()
	open := map[string]any{"project": "kims-repo", "project_path": e.repo, "worktree": e.repo, "cc_session_id": "cc-kim",
		"fingerprint": []string{strings.Repeat("a", 40)}}
	w := e.write(http.MethodPost, "/api/v1/sessions", open, kim)
	if w.Code != http.StatusConflict || errorOf(t, w)["code"] != "project_unregistered" {
		t.Fatalf("다른 계정 기기의 미등록 프로젝트 열기가 %d %s 다 - 409 project_unregistered 여야 한다", w.Code, w.Body.String())
	}
	if ch := changedTables(before, e.ledgerPrint()); len(ch) > 0 {
		t.Fatalf("거절된 세션 열기가 원장 표 %v 를 바꿨다", ch)
	}
	// 같은 멱등 키의 재시도가 옛 409 를 재생하지 않는다(「아직 준비 안 됨」) - 등록 뒤 같은 키로 다시 연다.
	key := withKey("open-after-register")
	if w := e.do(http.MethodPost, "/api/v1/sessions", open, key, kim); w.Code != http.StatusConflict {
		t.Fatalf("등록 전 열기가 %d %s 다", w.Code, w.Body.String())
	}
	reg := e.write(http.MethodPost, "/api/v1/projects", map[string]any{"key": "kims-repo", "fingerprint": []string{strings.Repeat("a", 40)}}, kim)
	if reg.Code != http.StatusCreated {
		t.Fatalf("등록이 %d %s 다 - 201 이어야 한다", reg.Code, reg.Body.String())
	}
	if w := e.do(http.MethodPost, "/api/v1/sessions", open, key, kim); w.Code != http.StatusCreated && w.Code != http.StatusOK {
		t.Fatalf("등록 뒤 같은 키의 열기가 %d %s 다 - 옛 409 를 재생하면 안 된다", w.Code, w.Body.String())
	}
	var path string
	if err := e.st.DB().QueryRow(`SELECT path FROM project WHERE id = 'kims-repo'`).Scan(&path); err != nil {
		t.Fatal(err)
	}
	if path != "" {
		t.Fatalf("소유자 밖 기기의 열기가 그 기기의 경로 %q 를 프로젝트에 달았다", path)
	}
	e.openSessionWith("cc-owner", nil, bearer(e.device("m-owner", owner)))
	e.openSessionWith("cc-shared", map[string]any{"project": "shared-repo"}, bearer(sharedToken))
}

// TestTransitionPrincipalsStillActOnAnySession 은 기존 배포 비파괴다: 전환 단계의 공용 토큰과 무인증(FD_TOKEN 이 빈 서버)은 기기를
// 몰라 세션 몫을 가르지 않는다 - 지금처럼 어느 세션에나 신호 · 판단을 쓴다.
func TestTransitionPrincipalsStillActOnAnySession(t *testing.T) {
	shared := newEnv(t, func(o *Options) { o.Token = sharedToken })
	owner := shared.bootstrapOn("admin").AccountID
	sess := shared.openSessionWith("cc-dev", nil, bearer(shared.device("m-dev", owner)))
	shared.okBody(t, shared.write(http.MethodPost, "/api/v1/sessions/"+sess+"/signals", map[string]any{"kind": "prompt"},
		bearer(sharedToken)), "공용 토큰의 신호(기기 토큰이 연 세션)")
	shared.okBody(t, shared.write(http.MethodPost, "/api/v1/judgments", map[string]any{
		"project": testProject, "session_id": sess, "kind": "decision", "title": "공용", "body": "b",
	}, bearer(sharedToken)), "공용 토큰의 판단")

	anon := newEnv(t, nil)
	s2 := anon.openSession("cc-anon")
	anon.okBody(t, anon.write(http.MethodPost, "/api/v1/sessions/"+s2+"/signals", map[string]any{"kind": "prompt"}), "무인증 신호")
	if p := (auth.Principal{Kind: auth.KindAnonymous}); p.Label() != "anonymous" {
		t.Fatalf("무인증 주체 이름 %q", p.Label())
	}
}

// TestForbiddenResponsesAreNotReplayed 는 인가 거절이 멱등 표에 안 남는 것이다(KeepIdemResponse): 같은 키로 다시 보내도 재생이 아니라
// 다시 판정되고, 원장의 멱등 표에 그 거절의 행이 없다.
func TestForbiddenResponsesAreNotReplayed(t *testing.T) {
	e := newEnv(t, func(o *Options) { o.Token = sharedToken })
	owner := e.bootstrapOn("admin").AccountID
	sess := e.openSessionWith("cc-v", nil, bearer(e.device("m-v", owner)))
	other := bearer(e.device("m-o", owner))
	note := map[string]any{"project": testProject, "session_id": sess, "kind": "decision", "title": "t", "body": "b"}
	before := e.rawCount("idempotency")
	for i := 0; i < 2; i++ {
		w := e.do(http.MethodPost, "/api/v1/judgments", note, other, withKey("forb:1"))
		if w.Code != http.StatusForbidden || w.Header().Get("Idempotency-Replayed") != "" {
			t.Fatalf("%d번째: %d replayed=%q", i+1, w.Code, w.Header().Get("Idempotency-Replayed"))
		}
	}
	if after := e.rawCount("idempotency"); after != before {
		t.Fatalf("403 이 원장 멱등 표에 %d행을 남겼다", after-before)
	}
	for status, keep := range map[int]bool{200: true, 201: true, 400: true, 404: true, 409: true, 401: false, 403: false, 500: false, 503: false} {
		if KeepIdemResponse(replayAsIs, status, "") != keep {
			t.Errorf("KeepIdemResponse(%d) = %v", status, !keep)
		}
	}
}

// apiGraph 는 api 꾸러미의 함수 그래프다(service 그래프로 s.svc 호출을 잇는다) - 소스에서 라우트의 도달을 재는 감사들이 같이 쓴다.
// 쓰기 표적은 원장 쓰기 전체다.
func apiGraph(t *testing.T) *authzaudit.Graph {
	t.Helper()
	return apiGraphOver(t, authzaudit.LoadStore)
}

// apiGraphOver 는 apiGraph 의 한 몸이다 - 쓰기 표적(store 의 어느 메서드에 닿으면 「쓴다」로 칠지)을 load 가 정한다.
func apiGraphOver(t *testing.T, load func(root string) (*authzaudit.Store, error)) *authzaudit.Graph {
	t.Helper()
	dir := apiSourceDir(t)
	root := authzaudit.Root(filepath.Join(dir, "api.go"))
	st, err := load(root)
	if err != nil {
		t.Fatal(err)
	}
	svc, err := authzaudit.Load(st, authzaudit.Options{Dir: filepath.Join(root, "internal", "service"), Recv: "Service", StoreVia: []string{"s.st"}})
	if err != nil {
		t.Fatal(err)
	}
	g, err := authzaudit.Load(st, authzaudit.Options{Dir: dir, Recv: "server", StoreVia: []string{"s.st"},
		Via: map[string]*authzaudit.Graph{"s.svc": svc}})
	if err != nil {
		t.Fatal(err)
	}
	return g
}

// boardDeriveRemembers 는 세션 카드 파생을 타는 GET 이 원장에 쓰는 까닭이다.
const boardDeriveRemembers = "보드 파생이 관측(ref_state · 변경집합)을 기억한다(rememberRef · rememberChangeSet) - 세션 상태는 " +
	"안 바꾼다(워크트리가 서버에서 사라진 카드는 표시만 한다, service/gone_worktree.go)"

// ledgerWritingGets 는 원장에 쓰는 GET 이다: 경로 → 왜 괜찮은가. **손으로 고르지 않는다** - 아래 감사가 routes() 의 GET 처리기에서
// store 쓰기까지 가는 길(api · service 의 호출 그래프, authzaudit)을 찾아 이 표와 맞댄다. 새로 원장에 쓰는 GET 이 생기면 빨개진다.
var ledgerWritingGets = map[string]string{
	"GET /api/v1/items/next": "추천이 pick 평가를 남기고 카드 파생을 탄다 - 세션을 부르므로 소유권 표(sessionWriteCases)에 있고 " +
		"인가가 맨 앞이다(service 의 Pick)",
	"GET /api/v1/dashboard.json": boardDeriveRemembers,
	// 서버 보드의 칸반 · 카드 상세는 진행 중 카드의 브랜치를 같은 세션 카드 파생에서 읽는다(service 의 sessionBranches).
	"GET /ui/board.json": boardDeriveRemembers,
	"GET /ui/query.json": boardDeriveRemembers, // 칸반과 같은 질의 함수(buildBoardQuery)다
	// 타임라인도 같은 질의 함수다 - 타임라인 모양(shapeTimeline)은 브랜치 파생을 안 돌리지만, 호출 그래프는 모양 인자를 모른다(정적).
	"GET /ui/timeline.json": boardDeriveRemembers,
	// 대시보드도 같은 질의 함수다(shapeDashboard 도 브랜치 파생을 안 돌린다 - 위와 같은 까닭으로 표에 든다).
	"GET /ui/stats.json":    boardDeriveRemembers,
	"GET /ui/item.json":     boardDeriveRemembers,
	"GET /ui/progress.json": boardDeriveRemembers,
	"GET /login":            "로그인 코드를 화면 세션으로 바꾼다 - 세션 이전 경로이고 세션을 부르지 않는다",
}

// TestLedgerWritingGetsAreFoundFromSource 는 원장에 쓰는 GET 의 감사다. 세션을 부르는 GET(sessionWriteCases 의 GET)은 이 목록에
// 있어야 한다 - 쓰지 않는 GET 을 소유권 표에 올리면 403 을 재는 시험이 아무것도 안 잰다.
func TestLedgerWritingGetsAreFoundFromSource(t *testing.T) {
	gets, found, err := apiGraph(t).GetsReachingWrite("s.routes")
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("GET 경로 %d개 중 원장에 쓰는 것 %d개", gets, len(found))
	if gets < 10 {
		t.Fatalf("GET 경로가 %d개뿐이다 - 훑기가 무너졌다", gets)
	}
	for pat, path := range found {
		t.Logf("  %s: %s", pat, path)
		if _, ok := ledgerWritingGets[pat]; !ok {
			t.Errorf("%s 가 원장에 쓴다(%s) - 세션을 부르면 sessionWriteCases 에, 아니면 사유와 함께 ledgerWritingGets 에 올려라", pat, path)
		}
	}
	for pat := range ledgerWritingGets {
		if _, ok := found[pat]; !ok {
			t.Errorf("ledgerWritingGets 의 %s 가 원장에 안 쓴다 - 표에서 지워라", pat)
		}
	}
	for _, c := range sessionWriteCases() {
		if c.method == http.MethodGet {
			if _, ok := found[c.route]; !ok {
				t.Errorf("소유권 표의 GET %s 가 원장에 안 쓴다 - 403 을 재는 시험이 아무것도 안 잰다", c.route)
			}
		}
	}
}
