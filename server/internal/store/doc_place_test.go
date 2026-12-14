package store

import (
	"go/ast"
	"go/parser"
	"go/token"
	"strings"
	"testing"
)

// item.go 의 함수 문서 주석은 그 함수 이름으로 시작한다 - 새 함수를 남의 주석과 func 사이에 끼워 넣으면 그 함수가 남의 설명을 갖고 원래
// 함수는 설명을 잃는다(godoc). 소스의 모든 함수 선언으로 잰다.
func TestItemDocCommentsSitOnTheirFunctions(t *testing.T) {
	file, err := parser.ParseFile(token.NewFileSet(), "item.go", nil, parser.ParseComments)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, d := range file.Decls {
		fn, ok := d.(*ast.FuncDecl)
		if !ok || fn.Doc == nil {
			continue
		}
		n++
		if first := strings.Fields(fn.Doc.Text()); len(first) == 0 || first[0] != fn.Name.Name {
			t.Errorf("%s 의 문서 주석이 %q 로 시작한다", fn.Name.Name, strings.Join(first[:min(len(first), 3)], " "))
		}
	}
	if n < 10 {
		t.Fatalf("문서 주석 있는 함수 %d개 - 소스를 못 잰 것이다", n)
	}
}
