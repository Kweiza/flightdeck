package main

import (
	"go/ast"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"io/fs"
	"reflect"
	"strconv"
	"strings"
	"testing"
)

// TestWriteEntriesPassTheAttachWrapper 는 입구 감사다(P16 - 이름이 아니라 호출 자리로): cmd/fd 비시험 소스의 *Client 전송 호출을 타입으로
// 모두 찾아,
//
//	(a) Write 로 가는 본문 형은 글 본문 칸(`json:"body"`)이 있으면 첨부 바꾸기(attachBodied)를 지나거나, 판정을 마친 본문(attachSettled -
//	    backfill 의 조건부 개정)이다,
//	(b) Write 를 안 거치는 직행 호출(do · doH · open)의 본문은 글 본문 칸이 있는 형도 `"body"` 키를 가진 map 도 아니다 - 예외는 바꾼 뒤의
//	    바이트를 보내는 두 자리(post · flushBound)뿐이다,
//	(c) 원 바이트 전송(send)은 open 과 첨부 올리기(attachServer.Put · Limits · Head)뿐이다.
//
// 새 입구가 바꾸기 밖으로 본문을 보내면 빨강이다. 자리 수도 소스에서 센다(손으로 쓴 표가 아니다).
func TestWriteEntriesPassTheAttachWrapper(t *testing.T) {
	t.Parallel() // 소스를 읽어 타입만 잰다 - 프로세스 상태를 안 바꾼다. 소스 타입 검사가 무거워 직렬 사슬에서 뺀다
	fset := token.NewFileSet()
	pkgs, err := parser.ParseDir(fset, ".", func(fi fs.FileInfo) bool { return !strings.HasSuffix(fi.Name(), "_test.go") }, 0)
	if err != nil {
		t.Fatal(err)
	}
	var files []*ast.File
	for _, p := range pkgs {
		for _, f := range p.Files {
			files = append(files, f)
		}
	}
	info := &types.Info{Types: map[ast.Expr]types.TypeAndValue{}, Uses: map[*ast.Ident]types.Object{}, Selections: map[*ast.SelectorExpr]*types.Selection{}}
	conf := types.Config{Importer: importer.ForCompiler(fset, "source", nil), Error: func(error) {}}
	pkg, _ := conf.Check("main", fset, files, info)
	client := pkg.Scope().Lookup("Client").Type()
	bodied := pkg.Scope().Lookup("attachBodied").Type().Underlying().(*types.Interface)
	settled := pkg.Scope().Lookup("attachSettled").Type().Underlying().(*types.Interface)
	rawExempt := map[string]bool{"post": true, "flushBound": true}
	sendOK := map[string]bool{"open": true, "Put": true, "Limits": true, "Head": true}
	counts := map[string]int{}
	decls := map[string][]*ast.FuncDecl{}
	for _, f := range files {
		for _, d := range f.Decls {
			if fn, ok := d.(*ast.FuncDecl); ok && fn.Body != nil {
				decls[fn.Name.Name] = append(decls[fn.Name.Name], fn)
			}
		}
	}
	// check 는 본문 식 arg(fn 안)를 잰다. 인터페이스 형이고 fn 의 매개변수면 fn 을 부르는 자리들의 같은 자리 인자를 잰다(거쳐 가는 층 -
	// mcpBackend.write · serverAgent.call · do · doH). write 면 바꾸기를 지나야 하고, 직행이면 글 본문을 못 싣는다.
	var check func(fn *ast.FuncDecl, arg ast.Expr, write bool, where string, depth int)
	check = func(fn *ast.FuncDecl, arg ast.Expr, write bool, where string, depth int) {
		tv := info.Types[arg]
		if types.IsInterface(tv.Type) && !isNilExpr(arg) {
			idx := paramIndex(fn, arg)
			if idx < 0 || depth > 4 {
				t.Errorf("%s: 본문 정적 형이 인터페이스(%s)인데 어디서 오는지 못 따라간다", where, tv.Type)
				return
			}
			n := 0
			for _, caller := range decls {
				for _, cf := range caller {
					ast.Inspect(cf.Body, func(x ast.Node) bool {
						c, ok := x.(*ast.CallExpr)
						if !ok {
							return true
						}
						if sel, ok := c.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == fn.Name.Name && len(c.Args) > idx {
							if o := info.Uses[sel.Sel]; o != nil && o.Pos() == fn.Name.Pos() {
								n++
								check(cf, c.Args[idx], write, fset.Position(c.Pos()).String()+" → "+where, depth+1)
							}
						}
						return true
					})
				}
			}
			if n == 0 {
				t.Errorf("%s: 거쳐 가는 층 %s 를 부르는 자리를 못 찾았다", where, fn.Name.Name)
			}
			return
		}
		if write {
			if hasBodyField(tv.Type) && !types.Implements(tv.Type, bodied) && !types.Implements(tv.Type, settled) {
				t.Errorf("%s: Write 본문 %s 는 글 본문 칸이 있는데 첨부 바꾸기(attachBodied)를 안 지나고 판정을 마친 본문(attachSettled)도 아니다", where, tv.Type)
			}
			if mapHasBodyKey(arg) || mapVarHasBodyKey(fn, arg) {
				t.Errorf("%s: Write 본문이 \"body\" 키를 가진 map 이다(바꾸기가 못 본다)", where)
			}
			return
		}
		if hasBodyField(tv.Type) || mapHasBodyKey(arg) || mapVarHasBodyKey(fn, arg) || isRaw(tv.Type) {
			t.Errorf("%s: 직행 전송의 본문(%s)이 글 본문 칸을 실을 수 있다 - Write(첨부 바꾸기)로 보내라", where, tv.Type)
		}
	}
	for _, f := range files {
		for _, d := range f.Decls {
			fn, ok := d.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				sel, ok := call.Fun.(*ast.SelectorExpr)
				if !ok {
					return true
				}
				s := info.Selections[sel]
				if s == nil || !types.Identical(derefT(s.Recv()), client) {
					return true
				}
				where := fset.Position(call.Pos()).String()
				switch name := sel.Sel.Name; name {
				case "Write":
					counts[name]++
					check(fn, call.Args[3], true, where, 0)
				case "do", "doWith", "doH", "open":
					counts[name]++
					if rawExempt[fn.Name.Name] || fn.Name.Name == "do" || fn.Name.Name == "doWith" || fn.Name.Name == "doH" {
						return true // 바꾼 뒤 바이트(post · flushBound) · 전송 층 자신(do → doWith → doH → open, 그 부르는 자리를 따로 잰다)
					}
					check(fn, call.Args[3], false, where, 0)
				case "send":
					counts[name]++
					if !sendOK[fn.Name.Name] {
						t.Errorf("%s: 원 바이트 전송(send)을 %s 가 부른다 - open 이나 첨부 올리기만 쓴다", where, fn.Name.Name)
					}
				}
				return true
			})
		}
	}
	if counts["Write"] < 20 || counts["do"]+counts["open"] < 9 || counts["send"] < 2 {
		t.Fatalf("전송 호출을 덜 찾았다(%v) - 재는 쪽이 자리를 잃었다", counts)
	}
}

func isNilExpr(e ast.Expr) bool { id, ok := e.(*ast.Ident); return ok && id.Name == "nil" }

func derefT(t types.Type) types.Type {
	if p, ok := t.(*types.Pointer); ok {
		return p.Elem()
	}
	return t
}

// hasBodyField 는 형(포인터 · 구조체)이 `json:"body"` 글 칸을 갖는가다.
func hasBodyField(t types.Type) bool {
	if t == nil {
		return false
	}
	st, ok := derefT(t).Underlying().(*types.Struct)
	if !ok {
		return false
	}
	for i := 0; i < st.NumFields(); i++ {
		tag := reflect.StructTag(st.Tag(i)).Get("json")
		if strings.Split(tag, ",")[0] == "body" {
			return true
		}
	}
	return false
}

// paramIndex 는 식이 fn 의 매개변수 이름이면 그 자리(받는 쪽 제외)다(아니면 -1).
func paramIndex(fn *ast.FuncDecl, e ast.Expr) int {
	id, ok := e.(*ast.Ident)
	if !ok {
		return -1
	}
	i := 0
	for _, f := range fn.Type.Params.List {
		for _, n := range f.Names {
			if n.Name == id.Name {
				return i
			}
			i++
		}
		if len(f.Names) == 0 {
			i++
		}
	}
	return -1
}

// mapVarHasBodyKey 는 식이 fn 안의 map 변수이고 그 변수에 "body" 키를 넣는 자리(리터럴 · 첨자 대입)가 있는가다.
func mapVarHasBodyKey(fn *ast.FuncDecl, e ast.Expr) bool {
	id, ok := e.(*ast.Ident)
	if !ok {
		return false
	}
	found := false
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.AssignStmt:
			for i, l := range n.Lhs {
				if li, ok := l.(*ast.Ident); ok && li.Name == id.Name && i < len(n.Rhs) && mapHasBodyKey(n.Rhs[i]) {
					found = true
				}
				if ix, ok := l.(*ast.IndexExpr); ok {
					if xi, ok := ix.X.(*ast.Ident); ok && xi.Name == id.Name {
						if bl, ok := ix.Index.(*ast.BasicLit); ok {
							if k, _ := strconv.Unquote(bl.Value); k == "body" {
								found = true
							}
						}
					}
				}
			}
		}
		return true
	})
	return found
}

func isRaw(t types.Type) bool {
	return t != nil && (t.String() == "encoding/json.RawMessage" || t.String() == "[]byte")
}

// mapHasBodyKey 는 식이 `"body"` 키를 가진 map 합성 리터럴인가다.
func mapHasBodyKey(e ast.Expr) bool {
	cl, ok := e.(*ast.CompositeLit)
	if !ok {
		return false
	}
	for _, el := range cl.Elts {
		kv, ok := el.(*ast.KeyValueExpr)
		if !ok {
			continue
		}
		if bl, ok := kv.Key.(*ast.BasicLit); ok {
			if k, err := strconv.Unquote(bl.Value); err == nil && k == "body" {
				return true
			}
		}
	}
	return false
}
