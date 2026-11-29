package store

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// TestActorWritesRecheckTheActorFirstInTheTx 는 소스 감사다: 쓰기 주체(Actor)를 받는 *Store 메서드는 쓰기 트랜잭션의 첫 문장(잠금 안
// 시각 읽기 뒤)에서 그 주체를 다시 잰다(t.RequireActor(by, …)). 그 뒤에 쓰면 요청 뒤 커밋된 강등 · 로그아웃 · 끄기를 못 본 채 쓴다.
// 기기 철회는 permit 을 따로 받는 꼴이라 t.ActorNow 를 본다. 개수를 따로 찍고 하한을 건다(훑기가 무너지면 0 이 된다).
func TestActorWritesRecheckTheActorFirstInTheTx(t *testing.T) {
	fset := token.NewFileSet()
	paths, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	var audited []string
	for _, p := range paths {
		if strings.HasSuffix(p, "_test.go") {
			continue
		}
		src, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		f, err := parser.ParseFile(fset, p, src, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range f.Decls {
			fn, ok := d.(*ast.FuncDecl)
			if !ok || fn.Recv == nil || fn.Body == nil || recvName(fn) != "Store" {
				continue
			}
			actor, want := actorParam(fn)
			if actor == "" {
				continue
			}
			audited = append(audited, fn.Name.Name)
			body := txClosure(fn)
			if body == nil {
				t.Errorf("%s: 주체를 받는데 쓰기 트랜잭션(s.Tx(ctx, func(t *Tx) error {…}))이 없다", fn.Name.Name)
				continue
			}
			first := firstNonClockStmt(body)
			if first == nil || !callsWith(first, want, actor) {
				t.Errorf("%s: 쓰기 트랜잭션의 첫 문장이 t.%s(%s, …) 가 아니다(%s)", fn.Name.Name, want, actor, fset.Position(body.Pos()))
			}
		}
	}
	sort.Strings(audited)
	t.Logf("주체를 다시 재는 쓰기 %d개: %s", len(audited), strings.Join(audited, " "))
	if len(audited) < 8 {
		t.Fatalf("감사한 쓰기가 %d개다 - 훑기가 무너졌거나 주체를 받는 쓰기가 줄었다", len(audited))
	}
}

func recvName(fn *ast.FuncDecl) string {
	if len(fn.Recv.List) == 0 {
		return ""
	}
	if st, ok := fn.Recv.List[0].Type.(*ast.StarExpr); ok {
		if id, ok := st.X.(*ast.Ident); ok {
			return id.Name
		}
	}
	return ""
}

// actorParam 은 주체 인자의 이름과 그것을 다시 재는 Tx 메서드다(Actor → RequireActor, auth.Principal 과 permit 을 함께 받으면 ActorNow).
func actorParam(fn *ast.FuncDecl) (string, string) {
	var principal string
	hasPermit := false
	for _, f := range fn.Type.Params.List {
		for _, n := range f.Names {
			switch ty := f.Type.(type) {
			case *ast.Ident:
				if ty.Name == "Actor" {
					return n.Name, "RequireActor"
				}
			case *ast.SelectorExpr:
				if ty.Sel.Name == "Principal" {
					principal = n.Name
				}
			case *ast.FuncType:
				if n.Name == "permit" {
					hasPermit = true
				}
			}
		}
	}
	if principal != "" && hasPermit {
		return principal, "ActorNow"
	}
	return "", ""
}

// txClosure 는 메서드 몸 안의 첫 s.Tx(ctx, func(t *Tx) error {…}) 의 함수 몸이다.
func txClosure(fn *ast.FuncDecl) *ast.BlockStmt {
	var out *ast.BlockStmt
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		if out != nil {
			return false
		}
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok || sel.Sel.Name != "Tx" || len(call.Args) != 2 {
			return true
		}
		if lit, ok := call.Args[1].(*ast.FuncLit); ok {
			out = lit.Body
			return false
		}
		return true
	})
	return out
}

// firstNonClockStmt 는 잠금 안 시각 읽기(now := atStamp(clock()) 꼴)를 건넌 첫 문장이다.
func firstNonClockStmt(body *ast.BlockStmt) ast.Stmt {
	for _, st := range body.List {
		if as, ok := st.(*ast.AssignStmt); ok && len(as.Rhs) == 1 && onlyClock(as.Rhs[0]) {
			continue
		}
		return st
	}
	return nil
}

func onlyClock(e ast.Expr) bool {
	call, ok := e.(*ast.CallExpr)
	if !ok {
		return false
	}
	if id, ok := call.Fun.(*ast.Ident); ok && (id.Name == "clock" || id.Name == "atStamp") {
		for _, a := range call.Args {
			if !onlyClock(a) {
				return false
			}
		}
		return true
	}
	return false
}

// callsWith 는 문장 안에 t.<method>(<arg>…) 호출이 있는가다.
func callsWith(st ast.Stmt, method, arg string) bool {
	found := false
	ast.Inspect(st, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok || found {
			return !found
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok || sel.Sel.Name != method || len(call.Args) == 0 {
			return true
		}
		if id, ok := call.Args[0].(*ast.Ident); ok && id.Name == arg {
			found = true
		}
		return !found
	})
	return found
}
