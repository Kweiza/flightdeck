package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// notOnTheCLIList 는 DESIGN 「CLI `bin/fd`」 목록 밖의 분기다: 사람이 직접 안 부르는 것(serve · mcp · hook · selfcheck ·
// deploy-diff)과 쓰는 법 · 판만 내는 것(help · version). 목록 밖에 두는 까닭은 그 절의 산문이 적는다.
var notOnTheCLIList = []string{"serve", "mcp", "hook", "selfcheck", "deploy-diff", "-h", "--help", "help", "version"}

// TestDesignCLIListMatchesMain 은 DESIGN 의 CLI 목록이 `cmd/fd/main.go` 의 `run` 이 받는 서브명령과 같은지 잰다.
// 손으로 맞춘 표는 새 명령이 들어올 때마다 조용히 낡는다(분기에 없는 watch 가 남아 있었고 setup · login 같은 명령이 빠져 있었다).
func TestDesignCLIListMatchesMain(t *testing.T) {
	root := pluginRoot(t)
	inMain := runSubcommands(t, filepath.Join(root, "server", "cmd", "fd", "main.go"))
	for _, n := range notOnTheCLIList {
		if !slices.Contains(inMain, n) {
			t.Errorf("목록 밖으로 둔 %q 가 main.go 의 분기에 없다 - 빼는 목록이 낡았다", n)
		}
	}
	var want []string
	for _, n := range inMain {
		if !slices.Contains(notOnTheCLIList, n) {
			want = append(want, n)
		}
	}
	if len(want) < 20 {
		t.Fatalf("main.go 에서 서브명령을 %d 개만 읽었다 - 재는 쪽이 자리를 잃었다", len(want))
	}

	design, err := os.ReadFile(filepath.Join(root, "DESIGN.md"))
	if err != nil {
		t.Fatalf("DESIGN.md 를 못 읽었다: %v", err)
	}
	m := regexp.MustCompile("(?m)^### CLI `bin/fd`\n\n`([^`\n]+)`$").FindSubmatch(design)
	if m == nil {
		t.Fatal("DESIGN.md 의 「CLI `bin/fd`」 절 첫 줄에서 명령 목록을 못 찾았다")
	}
	got := strings.Fields(string(m[1]))
	for _, n := range got {
		if slices.Contains(notOnTheCLIList, n) {
			t.Errorf("DESIGN 의 CLI 목록에 목록 밖 분기 %q 가 있다", n)
		}
	}
	slices.Sort(got)
	if d := slices.Compact(slices.Clone(got)); len(d) != len(got) {
		t.Errorf("DESIGN 의 CLI 목록에 같은 명령이 두 번 있다: %v", got)
	}
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("DESIGN 의 CLI 목록이 main.go 와 다르다\n  DESIGN: %v\n  main.go: %v", got, want)
	}
}

// runSubcommands 는 main.go 의 `run` 안에서 `switch args[0]` 의 case 문자열을 모두 읽는다(분기가 두 번 나뉘어 있다).
func runSubcommands(t *testing.T, path string) []string {
	t.Helper()
	f, err := parser.ParseFile(token.NewFileSet(), path, nil, 0)
	if err != nil {
		t.Fatalf("%s 를 못 읽었다: %v", path, err)
	}
	var out []string
	switches := 0
	for _, d := range f.Decls {
		fn, ok := d.(*ast.FuncDecl)
		if !ok || fn.Name.Name != "run" || fn.Body == nil {
			continue
		}
		for _, st := range fn.Body.List {
			sw, ok := st.(*ast.SwitchStmt)
			if !ok || !isArgsZero(sw.Tag) {
				continue
			}
			switches++
			for _, c := range sw.Body.List {
				for _, e := range c.(*ast.CaseClause).List {
					if lit, ok := e.(*ast.BasicLit); ok && lit.Kind == token.STRING {
						s, err := strconv.Unquote(lit.Value)
						if err != nil {
							t.Fatalf("case %s 를 못 풀었다: %v", lit.Value, err)
						}
						out = append(out, s)
					}
				}
			}
		}
	}
	if switches != 2 {
		t.Fatalf("run 에서 switch args[0] 를 %d 개 찾았다 - 2 개여야 한다(App 앞 · 뒤)", switches)
	}
	return out
}

func isArgsZero(e ast.Expr) bool {
	ix, ok := e.(*ast.IndexExpr)
	if !ok {
		return false
	}
	id, ok := ix.X.(*ast.Ident)
	lit, ok2 := ix.Index.(*ast.BasicLit)
	return ok && ok2 && id.Name == "args" && lit.Value == "0"
}
