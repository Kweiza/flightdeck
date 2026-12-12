package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"strings"
	"testing"
)

// TestNoticesReadersPassDecodeNotices 는 notices 캐시 감사다: 캐시(Client.Read · mcpBackend.read)는 성공한 GET 의 원문을 그대로 보관하므로
// 캐시에서 꺼낸 notices 의 낡은 칸(미확인 셈 · 이 대화 몫 물음 asks)을 걷는 자리는 해석 한 자리(decodeNotices)뿐이다. cmd/fd 비시험
// 소스에서 notices 경로(/api/v1/notices)를 짓는 함수를 모두 찾아, 그 함수가 decodeNotices 를 부르는지 잰다. 자리 수도 소스에서 센다 -
// 새 notices 읽기가 json.Unmarshal 로 바로 읽으면 빨강이다.
func TestNoticesReadersPassDecodeNotices(t *testing.T) {
	t.Parallel()
	fset := token.NewFileSet()
	pkgs, err := parser.ParseDir(fset, ".", func(fi fs.FileInfo) bool { return !strings.HasSuffix(fi.Name(), "_test.go") }, 0)
	if err != nil {
		t.Fatal(err)
	}
	found := 0
	for _, p := range pkgs {
		for _, f := range p.Files {
			for _, d := range f.Decls {
				fn, ok := d.(*ast.FuncDecl)
				if !ok || fn.Body == nil || fn.Name.Name == "decodeNotices" {
					continue
				}
				builds, decodes := false, false
				ast.Inspect(fn.Body, func(n ast.Node) bool {
					switch x := n.(type) {
					case *ast.BasicLit:
						if x.Kind == token.STRING && strings.Contains(x.Value, "/api/v1/notices") {
							builds = true
						}
					case *ast.CallExpr:
						if id, ok := x.Fun.(*ast.Ident); ok && id.Name == "decodeNotices" {
							decodes = true
						}
					}
					return true
				})
				if !builds {
					continue
				}
				found++
				if !decodes {
					t.Errorf("%s: notices 를 읽는데 decodeNotices 를 안 부른다(%s) - 캐시에서 꺼낸 낡은 asks · 미확인 셈을 못 걷는다", fn.Name.Name,
						fset.Position(fn.Pos()))
				}
			}
		}
	}
	if found == 0 {
		t.Fatal("notices 를 읽는 함수를 하나도 못 찾았다 - 감사가 아무것도 안 잰다")
	}
}
