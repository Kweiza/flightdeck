package api

import (
	"encoding/json"
	"go/ast"
	"go/token"
	"net/http"
	"net/http/httptest"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/authzaudit"
	"github.com/kweiza/flightdeck/internal/store"
)

// viewExemptGets 는 열람 관문을 지나지 않는 GET 이다: 경로 → 왜 괜찮은가(원장의 프로젝트 내용을 안 낸다). **손으로 고르지 않는다** - 아래
// 감사가 routes() 의 GET 처리기마다 auth.CanView 를 부르는 관문(viewableAs · visibleOnly)에 닿는지를 호출 그래프로 재고 이 표와 맞댄다.
// 새 읽기 경로가 관문 없이 생기면 빨개지고, 표의 경로가 관문을 지나게 되면(또는 라우트가 없어지면) 표에서 지우라고 빨개진다.
var viewExemptGets = map[string]string{
	"GET /healthz":                      "운영 상태 - 원장 내용이 없다",
	"GET /metrics":                      "운영 지표 - 계수뿐이다",
	"GET /api/v1/whoami":                "주체 자기 자신",
	"GET /api/v1/devices":               "계정 · 기기 목록 - 계정 판정(관리자 · 자기 기기)이 고른다",
	"GET /api/v1/devices/self/attempts": "그 기기 자기 몫의 전달 시도",
	"GET /api/v1/attachments":           "첨부 한도 - 원장 내용이 없다",
	"GET /att/{sha}":                    "첨부 내려받기 - judge.AttachmentAccess 가 auth.CanView 를 부른다(judge 감사)",
	"GET /login":                        "세션 이전 화면",
	"GET /invite/{token}":               "세션 이전 화면(초대 토큰이 자격증명)",
	"GET /reset/{token}":                "세션 이전 화면(재설정 토큰이 자격증명)",
	"GET /device":                       "기기 승인 화면 - auth.JudgeAccountScreen",
	"GET /admin":                        "관리 화면 - auth.JudgeAccountScreen(관리자)",
}

// viewGateCalls 는 결과를 버리면 판정이 없는 것과 같은 관문 부름이다.
var viewGateCalls = []string{"s.viewable", "s.viewableAs", "s.viewQuery", "visibleOnly"}

// TestReadRoutesPassViewGate 는 호출 그래프 감사다(스펙 4.6.2 「판정은 CanView 한 함수」):
//   - api 에서 auth.CanView 를 부르는 자리는 관문 둘(viewableAs · visibleOnly)뿐이다.
//   - routes() 와 표시 경로 표(displayRoutes)의 GET 처리기는 viewExemptGets 에 사유와 함께 있지 않으면 관문에 닿는다.
//   - 관문 부름의 결과를 버리지 않는다(문장으로 부르거나 `_` 에만 담으면 빨강).
func TestReadRoutesPassViewGate(t *testing.T) {
	g := apiGraph(t)
	callsCanView := func(f *authzaudit.Func) []token.Pos {
		var at []token.Pos
		ast.Inspect(f.Decl.Body, func(n ast.Node) bool {
			if call, ok := n.(*ast.CallExpr); ok {
				if sel, ok := call.Fun.(*ast.SelectorExpr); ok {
					if id, ok := sel.X.(*ast.Ident); ok && id.Name == "auth" && sel.Sel.Name == "CanView" {
						at = append(at, call.Pos())
					}
				}
			}
			return true
		})
		return at
	}
	var gates []string
	for k, f := range g.Funcs {
		if len(callsCanView(f)) > 0 {
			gates = append(gates, k)
		}
	}
	sort.Strings(gates)
	if want := []string{"s.viewableAs", "visibleOnly"}; !slices.Equal(gates, want) {
		t.Errorf("api 에서 auth.CanView 를 부르는 자리 %v, want %v", gates, want)
	}

	routes, err := g.RouteHandlers("s.routes")
	if err != nil {
		t.Fatal(err)
	}
	// 표시 경로(display.go)는 mux 밖에서 갈라지므로 그 표(displayRoutes)를 합쳐 읽는다 - 표시 읽기도 같은 관문을 지나야 한다.
	disp, err := g.RouteHandlers("s.displayRoutes")
	if err != nil {
		t.Fatal(err)
	}
	if len(disp) != len(displayPatterns) {
		t.Fatalf("표시 경로 표 훑기가 %d 개를 읽었다(표 %d 개) - 무늬를 글자 그대로 적어라", len(disp), len(displayPatterns))
	}
	// 시작 보고(POST)도 카드마다의 started · unknown 을 내므로 같은 관문에 닿는다
	if h := disp["POST "+RunsStartPath]; h == "" || g.Reaches(h, callsCanView) == nil {
		t.Errorf("표시 시작(%q)이 열람 관문에 안 닿는다", h)
	}
	for pat, h := range disp {
		if prev, dup := routes[pat]; dup {
			t.Fatalf("표시 경로 %s 가 mux(%s)에도 있다", pat, prev)
		}
		routes[pat] = h
	}
	gets := 0
	for pat, h := range routes {
		if !strings.HasPrefix(pat, "GET ") {
			continue
		}
		gets++
		reaches := g.Reaches(h, callsCanView) != nil
		why, exempt := viewExemptGets[pat]
		switch {
		case !reaches && !exempt:
			t.Errorf("%s(%s) 가 열람 관문(viewable · viewQuery · visibleOnly)을 안 지난다 - 관문을 걸거나 사유와 함께 viewExemptGets 에 올려라", pat, h)
		case reaches && exempt:
			t.Errorf("viewExemptGets 의 %s 가 관문을 지난다(사유: %s) - 표에서 지워라", pat, why)
		}
	}
	for pat := range viewExemptGets {
		if _, ok := routes[pat]; !ok {
			t.Errorf("viewExemptGets 의 %s 가 라우트 표에 없다 - 표에서 지워라", pat)
		}
	}
	if gets < 40 {
		t.Fatalf("GET 라우트가 %d 개다 - 훑기가 무너졌다", gets)
	}
	t.Logf("GET 라우트 %d 개 중 관문 밖 %d 개", gets, len(viewExemptGets))

	// 결과를 버리는 관문 부름.
	calls := 0
	for k, f := range g.Funcs {
		var stack []ast.Node
		ast.Inspect(f.Decl.Body, func(n ast.Node) bool {
			if n == nil {
				stack = stack[:len(stack)-1]
				return true
			}
			if call, ok := n.(*ast.CallExpr); ok {
				name := ""
				switch fn := call.Fun.(type) {
				case *ast.SelectorExpr:
					if id, ok := fn.X.(*ast.Ident); ok && id.Name == "s" {
						name = "s." + fn.Sel.Name
					}
				case *ast.Ident:
					name = fn.Name
				}
				if slices.Contains(viewGateCalls, name) {
					calls++
					if viewResultDiscarded(stack) {
						t.Errorf("%s: %s 의 결과를 버린다(%s)", k, name, g.Fset.Position(call.Pos()))
					}
				}
			}
			stack = append(stack, n)
			return true
		})
	}
	if calls < 20 {
		t.Fatalf("관문 부름이 %d 개다 - 훑기가 무너졌다", calls)
	}
}

// viewResultDiscarded 는 부름이 결과를 버리는 자리에 있는가다: 문장 그 자체이거나 `_` 에만 담긴다.
func viewResultDiscarded(stack []ast.Node) bool {
	if len(stack) == 0 {
		return true
	}
	switch p := stack[len(stack)-1].(type) {
	case *ast.ExprStmt:
		return true
	case *ast.AssignStmt:
		for _, l := range p.Lhs {
			if id, ok := l.(*ast.Ident); !ok || id.Name != "_" {
				return false
			}
		}
		return true
	}
	return false
}

// TestViewGateAnswersAsMissing 은 관문의 거절이 「없음」과 같은 답이고, 통과는 아무것도 안 쓴다는 것이다: 볼 수 없는 주체(부트스트랩 ·
// 영값)는 프로젝트를 물으면 없는 프로젝트를 물은 답(같은 상태 · 같은 코드 · 같은 글)을, 프로젝트를 고르지 않은 읽기는 좌표 없는 404 를
// 받는다. 열람 주체(계정 · 공용 토큰 · 무인증)는 통과하고, 여러 프로젝트 줄 거르기도 같은 판정이다.
func TestViewGateAnswersAsMissing(t *testing.T) {
	s := &server{}
	for _, c := range []struct {
		p    auth.Principal
		view bool
	}{
		{auth.Principal{Kind: auth.KindDevice, AccountID: "a", Role: auth.RoleMember}, true},
		{auth.Principal{Kind: auth.KindWeb, AccountID: "a", Role: auth.RoleMember}, true},
		{auth.Principal{Kind: auth.KindShared, Role: auth.RoleAdmin}, true},
		{auth.Principal{Kind: auth.KindAnonymous, Role: auth.RoleAdmin}, true},
		{auth.Principal{Kind: auth.KindBootstrap}, false},
		{auth.Principal{}, false},
	} {
		for _, project := range []string{"p", ""} {
			req := httptest.NewRequest(http.MethodGet, "/x", nil).WithContext(auth.WithPrincipal(t.Context(), c.p))
			rec := httptest.NewRecorder()
			got := s.viewable(rec, req, project)
			if got != c.view {
				t.Errorf("viewable(%+v, %q) = %v, want %v", c.p, project, got, c.view)
			}
			if c.view {
				if rec.Body.Len() != 0 {
					t.Errorf("통과한 관문이 응답을 썼다(%+v, %q): %s", c.p, project, rec.Body)
				}
				continue
			}
			want := ClassifyError(projectNotFound(project))
			var body ErrorBody
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
				t.Fatalf("거절 본문을 못 읽었다: %v (%s)", err, rec.Body)
			}
			if rec.Code != http.StatusNotFound || want.Status != http.StatusNotFound || body.Error.Code != want.Code || body.Error.Message != want.Message {
				t.Errorf("거절(%+v, %q) = %d %s %q, want 404 %s %q", c.p, project, rec.Code, body.Error.Code, body.Error.Message, want.Code, want.Message)
			}
		}
		req := httptest.NewRequest(http.MethodGet, "/x", nil).WithContext(auth.WithPrincipal(t.Context(), c.p))
		rows := visibleOnly(req, []string{"p", "q"}, func(s string) string { return s })
		if want := map[bool]int{true: 2, false: 0}[c.view]; len(rows) != want {
			t.Errorf("visibleOnly(%+v) 가 %d 줄을 남겼다, want %d", c.p, len(rows), want)
		}
	}
	if _, ok := projectNotFound("p").(*store.NotFoundError); !ok {
		t.Error("프로젝트 거절이 없는 프로젝트의 오류 꼴이 아니다")
	}
}
