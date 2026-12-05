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
// 부르기만 하고 오류를 버리면(`who, _ := t.RequireActor(…)`) 재판정이 없는 것과 같다 - 그 오류를 곧바로 재고 돌려주는지까지 본다
// (errReturnedFirst).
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
			rest := afterClock(body)
			if len(rest) == 0 || !callsWith(rest[0], want, actor) {
				t.Errorf("%s: 쓰기 트랜잭션의 첫 문장이 t.%s(%s, …) 가 아니다(%s)", fn.Name.Name, want, actor, fset.Position(body.Pos()))
				continue
			}
			if !errReturnedFirst(rest) {
				t.Errorf("%s: t.%s 의 오류를 곧바로 재고 돌려주지 않는다(%s) - 버린 재판정은 없는 재판정이다",
					fn.Name.Name, want, fset.Position(rest[0].Pos()))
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
		// Tx 와 txRun(끝난 Tx 를 함께 돌려주는 Tx - 커밋 뒤 신호의 끊은 수를 읽는 쓰기)이 쓰기 트랜잭션의 입구다.
		if !ok || (sel.Sel.Name != "Tx" && sel.Sel.Name != "txRun") || len(call.Args) != 2 {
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

// afterClock 는 잠금 안 시각 읽기(now := atStamp(clock()) 꼴)를 건넌 문장들이다.
func afterClock(body *ast.BlockStmt) []ast.Stmt {
	for i, st := range body.List {
		if as, ok := st.(*ast.AssignStmt); ok && len(as.Rhs) == 1 && onlyClock(as.Rhs[0]) {
			continue
		}
		return body.List[i:]
	}
	return nil
}

// errReturnedFirst 는 재판정 문장(stmts[0])의 오류가 곧바로 재여지고 돌려지는가다. 꼴은 둘이다:
// `if _, err := t.RequireActor(…); err != nil { return …err… }` 와 `who, err := t.RequireActor(…)` 다음 문장
// `if err != nil { return …err… }`. 오류 자리가 `_` 이거나, 재는 문장이 없거나, 재고도 돌려주지 않으면 거짓이다.
func errReturnedFirst(stmts []ast.Stmt) bool {
	errName := func(as *ast.AssignStmt) string {
		if as == nil || len(as.Lhs) == 0 {
			return ""
		}
		if id, ok := as.Lhs[len(as.Lhs)-1].(*ast.Ident); ok && id.Name != "_" {
			return id.Name
		}
		return ""
	}
	if ifs, ok := stmts[0].(*ast.IfStmt); ok {
		init, _ := ifs.Init.(*ast.AssignStmt)
		name := errName(init)
		return name != "" && checksAndReturns(ifs, name)
	}
	as, ok := stmts[0].(*ast.AssignStmt)
	if !ok || len(stmts) < 2 {
		return false
	}
	name := errName(as)
	ifs, ok := stmts[1].(*ast.IfStmt)
	return name != "" && ok && ifs.Init == nil && checksAndReturns(ifs, name)
}

// checksAndReturns 는 if 문의 조건이 `<name> != nil` 이고 몸에 <name> 을 싣는 return 이 있는가다.
func checksAndReturns(ifs *ast.IfStmt, name string) bool {
	cond, ok := ifs.Cond.(*ast.BinaryExpr)
	if !ok || cond.Op != token.NEQ {
		return false
	}
	x, ok := cond.X.(*ast.Ident)
	y, okY := cond.Y.(*ast.Ident)
	if !ok || !okY || x.Name != name || y.Name != "nil" {
		return false
	}
	for _, st := range ifs.Body.List {
		ret, ok := st.(*ast.ReturnStmt)
		if !ok {
			continue
		}
		for _, r := range ret.Results {
			carries := false
			ast.Inspect(r, func(n ast.Node) bool {
				if id, ok := n.(*ast.Ident); ok && id.Name == name {
					carries = true
				}
				return !carries
			})
			if carries {
				return true
			}
		}
	}
	return false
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
