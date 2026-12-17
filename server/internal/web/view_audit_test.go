package web

import (
	"go/ast"
	"go/token"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/kweiza/flightdeck/internal/authzaudit"
)

// TestScreenGetsReadNoLedger 는 화면 라우터(New)의 GET 이 원장을 읽지 않는다는 감사다 - 그래서 열람 관문(auth.CanView)이 필요 없다.
// 보드 데이터 읽기는 모두 api 의 /ui/*.json 이고 그쪽 감사(api 의 TestReadRoutesPassViewGate)가 GET 마다 관문을 잰다. 화면 GET 이
// 서비스(h.svc - 원장의 유일한 길)에 닿으면 빨갛다: 그 데이터는 /ui/*.json 으로 옮기거나 이 화면 라우터에 관문을 세운다.
func TestScreenGetsReadNoLedger(t *testing.T) {
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("이 시험 파일의 경로를 못 얻었다")
	}
	dir := filepath.Dir(file)
	st, err := authzaudit.LoadStore(authzaudit.Root(filepath.Join(dir, "web.go")))
	if err != nil {
		t.Fatal(err)
	}
	g, err := authzaudit.Load(st, authzaudit.Options{Dir: dir, Recv: "handler", StoreVia: []string{"st", "h.svc.Store()"}})
	if err != nil {
		t.Fatal(err)
	}
	usesService := func(f *authzaudit.Func) []token.Pos {
		var at []token.Pos
		ast.Inspect(f.Decl.Body, func(n ast.Node) bool {
			if sel, ok := n.(*ast.SelectorExpr); ok && sel.Sel.Name == "svc" {
				at = append(at, sel.Pos())
			}
			return true
		})
		return at
	}
	// 훑기가 닿는지 먼저 잰다 - 화면의 쓰기(표시 축)는 서비스를 부른다.
	if g.Reaches("s.projectView", usesService) == nil {
		t.Fatal("훑기가 무너졌다 - 화면의 표시 축 쓰기가 서비스에 안 닿는다고 나온다")
	}
	routes, err := g.RouteHandlers("New")
	if err != nil {
		t.Fatal(err)
	}
	gets := 0
	for pat, h := range routes {
		if !strings.HasPrefix(pat, "GET ") {
			continue
		}
		gets++
		if p := g.Reaches(h, usesService); p != nil {
			t.Errorf("화면 %s 가 원장(서비스)을 읽는다(%s) - 데이터는 /ui/*.json 으로 옮기거나 열람 관문을 세워라", pat, strings.Join(p, " → "))
		}
	}
	if gets < 3 {
		t.Fatalf("화면 GET 경로가 %d개다 - 훑기가 무너졌다", gets)
	}
}
