package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// TestHookPathsDoNotRekey 는 「/clear 는 새 카드」(설계 「/clear 는 새 카드」)의 클라이언트 쪽을 **모든 플랫폼에서** 가르는 소스 감사다.
//
// ★ 왜 소스 감사인가. 옛 판의 rekey 갈래는 창 비콘이 있어야 탔고, 창 비콘의 시작 시각은 linux 에서만 읽혔다 - 그래서 그 갈래를 실물로 가르는
// 시험(hook_beacon_test.go)은 linux 전용이고, 이 맥(darwin)에서 도는 관문은 그것을 컴파일만 한다(GOOS=linux go vet). 실물 시험
// (hook_clear_test.go)은 하네스에 창 비콘이 없어 옛 판 훅으로도 초록이다. 이 감사는 빌드 꼬리표를 안 가리고 cmd/fd 의 모든 비시험 소스를
// 읽어, 카드를 다른 대화로 옮기는 길(서버 rekey 경로 · 창 비콘으로 옛 카드를 찾기 · 창 비콘에 정체를 심기)의 호출 자리가 0 인지 잰다.
func TestHookPathsDoNotRekey(t *testing.T) {
	t.Parallel() // 소스를 읽기만 한다
	fset := token.NewFileSet()
	pkgs, err := parser.ParseDir(fset, ".", func(fi fs.FileInfo) bool { return !strings.HasSuffix(fi.Name(), "_test.go") }, 0)
	if err != nil {
		t.Fatal(err)
	}
	// 창 비콘 패키지에서 카드를 옮기던 길의 함수들(찾기 · 읽기 · 심기 · 정체 적기 · 조상 사슬).
	banned := map[string]bool{"Find": true, "Load": true, "Plant": true, "SaveIdentity": true, "Ancestors": true}
	var hits []string
	windowCalls := 0
	for _, p := range pkgs {
		for name, f := range p.Files {
			// window 패키지를 가리키는 이 파일의 이름들 - 별칭 import(`win "…/internal/window"`)도 센다.
			windowNames := map[string]bool{}
			for _, im := range f.Imports {
				if path, err := strconv.Unquote(im.Path.Value); err == nil && strings.HasSuffix(path, "/internal/window") {
					local := "window"
					if im.Name != nil {
						local = im.Name.Name
					}
					windowNames[local] = true
				}
			}
			ast.Inspect(f, func(n ast.Node) bool {
				switch x := n.(type) {
				case *ast.BasicLit:
					if x.Kind == token.STRING {
						if v, err := strconv.Unquote(x.Value); err == nil && strings.Contains(v, "/rekey") {
							hits = append(hits, fset.Position(x.Pos()).String()+" 문자열 "+v)
						}
					}
				case *ast.CallExpr:
					sel, ok := x.Fun.(*ast.SelectorExpr)
					if !ok {
						return true
					}
					if id, ok := sel.X.(*ast.Ident); ok && windowNames[id.Name] {
						windowCalls++
						if banned[sel.Sel.Name] {
							hits = append(hits, fset.Position(x.Pos()).String()+" window."+sel.Sel.Name)
						}
					}
					if sel.Sel.Name == "Rekey" {
						hits = append(hits, fset.Position(x.Pos()).String()+" ."+sel.Sel.Name+" ("+name+")")
					}
				}
				return true
			})
		}
	}
	// 감사가 헛돌지 않는다는 근거: 같은 패키지의 다른 창 비콘 호출(가지치기 · 좌표)은 보인다.
	if windowCalls == 0 {
		t.Fatal("cmd/fd 에서 window 패키지 호출을 하나도 못 봤다 - 감사가 소스를 못 읽고 있다")
	}
	sort.Strings(hits)
	if len(hits) > 0 {
		t.Fatalf("카드를 다른 대화로 옮기는 길이 cmd/fd 에 남았다(/clear 는 언제나 새 카드다):\n  %s", strings.Join(hits, "\n  "))
	}
}
