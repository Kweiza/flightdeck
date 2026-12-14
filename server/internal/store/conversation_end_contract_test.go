package store

import (
	"go/ast"
	"go/parser"
	"go/token"
	"slices"
	"strings"
	"testing"
)

// ★ 끝 보고 결과의 계약(EndResult): 오류 없이 끝나는 모든 갈래는 Marked · Duplicate · NoVisit 가운데 하나가 참이다. 클라이언트의 받음 판정
// (cmd/fd convEndResultOf)이 이 셋 가운데 하나로 「원장이 받았다」를 읽고 그때만 창 파일을 지운다 - 새 성공 갈래가 셋을 다 거짓으로 내면
// 클라이언트는 그것을 「못 닿음」으로 읽어 끝없이 다시 보낸다. 표로 손으로 적지 않고 ReportEnd 의 소스에서 모든 return 을 찾아 잰다:
// 결과 칸이 빈 return 은 nil 일 수 없는 오류와 함께여야 하고(nonNilErr), 칸이 있는 return 은 세 칸 가운데 하나를 true 로 싣는다.
func TestReportEndSuccessAlwaysSaysWhichWay(t *testing.T) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "conversation_end.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	var fn *ast.FuncDecl
	for _, d := range file.Decls {
		if f, ok := d.(*ast.FuncDecl); ok && f.Name.Name == "ReportEnd" && f.Recv != nil {
			fn = f
		}
	}
	if fn == nil {
		t.Fatal("ReportEnd 를 못 찾았다")
	}
	successes := 0
	var stack []ast.Node // 지금 마디의 조상(가까운 것이 끝)
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		if n == nil {
			stack = stack[:len(stack)-1]
			return true
		}
		if _, ok := n.(*ast.FuncLit); ok {
			return false
		}
		stack = append(stack, n)
		ret, ok := n.(*ast.ReturnStmt)
		if !ok {
			return true
		}
		pos := fset.Position(ret.Pos())
		if len(ret.Results) != 2 {
			t.Errorf("%s: 결과 둘이 아닌 return", pos)
			return true
		}
		lit, ok := ret.Results[0].(*ast.CompositeLit)
		if !ok {
			t.Errorf("%s: 결과가 EndResult 꼴 그대로가 아니다(소스에서 잴 수 없다)", pos)
			return true
		}
		if len(lit.Elts) == 0 {
			if !nonNilErr(ret.Results[1], stack[:len(stack)-1]) {
				t.Errorf("%s: 빈 결과의 오류가 nil 일 수 있다(지킴 `if X != nil` 바로 안의 X · Err 센티널 · fmt.Errorf 가 아니다)", pos)
			}
			return true
		}
		successes++
		said := false
		for _, e := range lit.Elts {
			kv, ok := e.(*ast.KeyValueExpr)
			if !ok {
				continue
			}
			key, _ := kv.Key.(*ast.Ident)
			val, _ := kv.Value.(*ast.Ident)
			if key != nil && val != nil && val.Name == "true" && (key.Name == "Marked" || key.Name == "Duplicate" || key.Name == "NoVisit") {
				said = true
			}
		}
		if !said {
			t.Errorf("%s: 성공 결과에 marked · duplicate · no_visit 가운데 참이 없다", pos)
		}
		return true
	})
	if successes < 4 {
		t.Fatalf("성공 갈래 %d개 - 소스를 못 잰 것이다(표지 · 되풀이 · 늦은 방문 · 방문 없음은 있어야 한다)", successes)
	}
}

// nonNilErr 는 빈 결과 return 의 오류 식 e 가 nil 일 수 없는가다 - 소스 꼴로만 잰다(조심스러운 쪽): 패키지 센티널(Err 로 시작하는 이름),
// fmt.Errorf · errors.New 호출, 또는 바로 위 지킴이 `X != nil` 인 X(if 의 몸 바로 안 · switch case 바로 안 - anc 는 return 의 조상, 가까운 것이
// 끝). 그 밖(지킴 밖의 err 변수 · 다른 함수 호출)은 nil 일 수 있다고 본다.
func nonNilErr(e ast.Expr, anc []ast.Node) bool {
	switch v := e.(type) {
	case *ast.Ident:
		if strings.HasPrefix(v.Name, "Err") {
			return true
		}
		return guardedNonNil(v.Name, anc)
	case *ast.CallExpr:
		if sel, ok := v.Fun.(*ast.SelectorExpr); ok {
			if pkg, ok := sel.X.(*ast.Ident); ok {
				return (pkg.Name == "fmt" && sel.Sel.Name == "Errorf") || (pkg.Name == "errors" && sel.Sel.Name == "New")
			}
		}
	}
	return false
}

// guardedNonNil 은 return 의 바로 위 지킴이 `name != nil` 인가다: 가장 가까운 조상이 if 의 몸(블록)이고 그 if 의 조건이 그것이거나, case 절이고
// 그 식 가운데 하나가 그것이다.
func guardedNonNil(name string, anc []ast.Node) bool {
	isGuard := func(x ast.Expr) bool {
		b, ok := x.(*ast.BinaryExpr)
		if !ok || b.Op != token.NEQ {
			return false
		}
		l, lok := b.X.(*ast.Ident)
		r, rok := b.Y.(*ast.Ident)
		return lok && rok && l.Name == name && r.Name == "nil"
	}
	if len(anc) == 0 {
		return false
	}
	switch p := anc[len(anc)-1].(type) {
	case *ast.CaseClause:
		return slices.ContainsFunc(p.List, isGuard)
	case *ast.BlockStmt:
		if len(anc) < 2 {
			return false
		}
		if ifs, ok := anc[len(anc)-2].(*ast.IfStmt); ok && ifs.Body == p {
			return isGuard(ifs.Cond)
		}
	}
	return false
}

// 소스 검사 자체: 지킴 밖의 err 변수 · 다른 함수 호출 · nil 은 「nil 일 수 있음」으로 잡고, 지킴 안 · 센티널 · fmt.Errorf 는 통과한다.
func TestNonNilErrReadsTheGuard(t *testing.T) {
	src := `package p
func f() (R, error) {
	x, err := g()
	if err != nil {
		return R{}, err
	}
	switch y, err := g(); {
	case err != nil:
		return R{}, err
	}
	if err != nil {
		h()
		if x {
			return R{}, err
		}
	}
	if k, err := g(); err == nil {
		return R{}, err
	}
	return R{}, err
	return R{}, nil
	return R{}, ErrX
	return R{}, fmt.Errorf("x")
	return R{}, wrap(err)
}`
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "p.go", src, 0)
	if err != nil {
		t.Fatal(err)
	}
	var got []bool
	var stack []ast.Node
	ast.Inspect(file.Decls[0].(*ast.FuncDecl).Body, func(n ast.Node) bool {
		if n == nil {
			stack = stack[:len(stack)-1]
			return true
		}
		stack = append(stack, n)
		if ret, ok := n.(*ast.ReturnStmt); ok {
			got = append(got, nonNilErr(ret.Results[1], stack[:len(stack)-1]))
		}
		return true
	})
	want := []bool{true, true, false, false, false, false, true, true, false}
	if !slices.Equal(got, want) {
		t.Fatalf("판정 %v, want %v", got, want)
	}
}
