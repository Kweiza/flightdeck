package store

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// TestBodyWritersFillAttachmentRefs 는 소스 감사다(설계 「첨부」의 참조 채우기 자리): 카드 · 판단 본문을 쓰는 store 의 함수 - 글 상수로
// `INSERT INTO item(` · `INSERT INTO judgment(` · 본문을 바꾸는 `UPDATE item SET … body` 를 치거나 ledgerInsert("item" | "judgment", …) 로
// 짓는 것 - 는 모두 같은 함수 안에서 fillAttachmentRefs 를 부른다. 그래야 MCP · REST · CLI · 훅 · 화면이 따로 할 일 없이 참조가 선다.
//
// 표 이름 축의 명시 예외(attachmentRefExempt)만 안 부른다. 예외가 더는 그 표를 안 쓰면 그 사실도 빨강이다(낡은 예외가 남아 새 작성자를
// 덮지 않게). 이관 import(importsqlite.go)는 표 이름을 이어 짓는 묶음 INSERT 라 글 상수에 안 잡힌다 - 옮기는 원장은 판 22 이하라 첨부가
// 없다(첨부는 32 부터).
func TestBodyWritersFillAttachmentRefs(t *testing.T) {
	writeRE := regexp.MustCompile(`(?is)INSERT\s+INTO\s+(item|judgment)\s*\(|UPDATE\s+item\s+SET\s[^;]*\bbody\s*=`)
	fset := token.NewFileSet()
	paths, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	writers := map[string]string{} // 함수 → 쓰는 표
	fills := map[string]bool{}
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
			if !ok || fn.Body == nil {
				continue
			}
			name := fn.Name.Name
			if fn.Recv != nil {
				name = recvName(fn) + "." + name
			}
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				switch x := n.(type) {
				case *ast.BasicLit:
					if x.Kind != token.STRING {
						return true
					}
					s, err := strconv.Unquote(x.Value)
					if err != nil {
						return true
					}
					if m := writeRE.FindStringSubmatch(s); m != nil {
						tbl := m[1]
						if tbl == "" {
							tbl = "item"
						}
						writers[name] = strings.ToLower(tbl)
					}
				case *ast.CallExpr:
					switch fun := x.Fun.(type) {
					case *ast.Ident:
						if fun.Name == "ledgerInsert" && len(x.Args) > 0 {
							if lit, ok := x.Args[0].(*ast.BasicLit); ok && (lit.Value == `"item"` || lit.Value == `"judgment"`) {
								writers[name] = strings.Trim(lit.Value, `"`)
							}
						}
					case *ast.SelectorExpr:
						if fun.Sel.Name == "fillAttachmentRefs" {
							fills[name] = true
						}
					}
				}
				return true
			})
		}
	}
	var audited []string
	for fn, tbl := range writers {
		audited = append(audited, fn+"("+tbl+")")
		if why, ok := attachmentRefExempt[fn]; ok {
			if why.table != tbl {
				t.Errorf("%s: 예외는 %s 표인데 %s 를 쓴다", fn, why.table, tbl)
			}
			continue
		}
		if !fills[fn] {
			t.Errorf("%s 가 %s 본문을 쓰는데 fillAttachmentRefs 를 안 부른다 - 그 본문의 att: 줄이 참조가 안 된다", fn, tbl)
		}
	}
	for fn := range attachmentRefExempt {
		if _, ok := writers[fn]; !ok {
			t.Errorf("예외 %s 가 더는 본문을 안 쓴다 - 예외에서 지워라", fn)
		}
	}
	sort.Strings(audited)
	t.Logf("본문 작성자 %d개: %s", len(audited), strings.Join(audited, " "))
	if len(writers) < 4 {
		t.Fatalf("본문 작성자가 %d개다 - 훑기가 무너졌다(AddItem · AmendItem · AddJudgment · ledgerRows 는 늘 있다)", len(writers))
	}
}

// attachmentRefExempt 는 참조 채우기를 안 부르는 본문 작성자와 그 까닭이다.
var attachmentRefExempt = map[string]struct{ table, why string }{
	"ledgerRows": {"judgment", "판단 원장 되쓰기(복원)다 - 그 시점에 첨부 행이 없을 수 있고 쓰는 주체도 없다. 복원 뒤 POST /api/v1/attachments/refs 로 다시 채운다"},
}
