package store

import (
	"go/ast"
	"go/parser"
	"go/token"
	"testing"
)

// ★ 끝 보고 결과의 계약(EndResult): 오류 없이 끝나는 모든 갈래는 Marked · Duplicate · NoVisit 가운데 하나가 참이다. 클라이언트의 받음 판정
// (cmd/fd convEndResultOf)이 이 셋 가운데 하나로 「원장이 받았다」를 읽고 그때만 창 파일을 지운다 - 새 성공 갈래가 셋을 다 거짓으로 내면
// 클라이언트는 그것을 「못 닿음」으로 읽어 끝없이 다시 보낸다. 표로 손으로 적지 않고 ReportEnd 의 소스에서 모든 return 을 찾아 잰다:
// 결과 칸이 빈 return 은 오류(nil 이 아닌 식)와 함께여야 하고, 칸이 있는 return 은 세 칸 가운데 하나를 true 로 싣는다.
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
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		if _, ok := n.(*ast.FuncLit); ok {
			return false
		}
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
			if id, ok := ret.Results[1].(*ast.Ident); ok && id.Name == "nil" {
				t.Errorf("%s: 빈 결과를 오류 없이 낸다", pos)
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
