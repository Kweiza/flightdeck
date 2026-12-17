package judge

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"
)

// TestAttachmentVisibilityHasOneJudge 는 호출 그래프 감사다(스펙 4.6.2 「판정은 CanView 한 함수」):
//   - auth.CanView 를 부르는 자리는 AttachmentAccess 와 REST · 보드 읽기의 관문 둘(api 의 viewableAs · visibleOnly - 그쪽 감사
//     TestReadRoutesPassViewGate 가 GET 마다 잰다)뿐이다 - 첨부 표면이 열람을 따로 재면 프로젝트별 열람이 생길 때 그 자리가 빠진다.
//   - AttachmentAccess 를 부르는 자리는 세 쓰임의 세 자리(참조 채우기 · HEAD · GET)이고, 그 결과를 버리지 않는다(문장으로 부르거나 `_` 에
//     담으면 판정이 없는 것과 같다).
func TestAttachmentVisibilityHasOneJudge(t *testing.T) {
	canView := map[string]bool{}
	access := map[string]bool{}
	fset := token.NewFileSet()
	files := 0
	for _, root := range []string{"..", "../../cmd"} {
		err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
				return err
			}
			f, err := parser.ParseFile(fset, p, nil, 0)
			if err != nil {
				return err
			}
			files++
			pkg := f.Name.Name
			for _, decl := range f.Decls {
				fn, ok := decl.(*ast.FuncDecl)
				if !ok || fn.Body == nil {
					continue
				}
				where := pkg + "." + auditFuncName(fn)
				var stack []ast.Node
				ast.Inspect(fn.Body, func(n ast.Node) bool {
					if n == nil {
						stack = stack[:len(stack)-1]
						return true
					}
					if call, ok := n.(*ast.CallExpr); ok {
						switch auditCallee(call, pkg) {
						case "auth.CanView":
							canView[where] = true
						case "judge.AttachmentAccess":
							access[where] = true
							if discardedAt(stack) {
								t.Errorf("%s: AttachmentAccess 의 결과를 버린다(%s)", where, fset.Position(call.Pos()))
							}
						}
					}
					stack = append(stack, n)
					return true
				})
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if files < 100 {
		t.Fatalf("훑은 파일이 %d 개다 - 훑기가 무너졌다", files)
	}
	if got, want := sortedNames(canView), []string{"api.(*server).viewableAs", "api.visibleOnly", "judge.AttachmentAccess"}; !slices.Equal(got, want) {
		t.Errorf("auth.CanView 를 부르는 자리 %v, want %v", got, want)
	}
	want := []string{"service.(*Attachments).Head", "service.(*Attachments).Open", "store.(*Tx).fillAttachmentRefs"}
	if got := sortedNames(access); !slices.Equal(got, want) {
		t.Errorf("AttachmentAccess 를 부르는 자리 %v, want %v", got, want)
	}
}

func auditFuncName(fn *ast.FuncDecl) string {
	if fn.Recv == nil || len(fn.Recv.List) == 0 {
		return fn.Name.Name
	}
	typ := fn.Recv.List[0].Type
	star := ""
	if s, ok := typ.(*ast.StarExpr); ok {
		typ, star = s.X, "*"
	}
	if id, ok := typ.(*ast.Ident); ok {
		return "(" + star + id.Name + ")." + fn.Name.Name
	}
	return fn.Name.Name
}

// calleeOf 는 부름의 「꾸러미.이름」이다(같은 꾸러미 안의 맨 이름은 그 꾸러미로 친다).
func auditCallee(call *ast.CallExpr, pkg string) string {
	switch f := call.Fun.(type) {
	case *ast.SelectorExpr:
		if id, ok := f.X.(*ast.Ident); ok {
			return id.Name + "." + f.Sel.Name
		}
	case *ast.Ident:
		return pkg + "." + f.Name
	}
	return ""
}

// discarded 는 부름이 결과를 버리는 자리에 있는가다: 문장 그 자체이거나 `_` 에만 담긴다.
func discardedAt(stack []ast.Node) bool {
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

func sortedNames(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
