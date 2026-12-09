// Package authzaudit 는 인가 감사 시험(service · api 의 _test)이 함께 쓰는 소스 훑기다. 바이너리에는 안 들어간다 - 시험만 부른다.
//
// ★ 왜 소스를 훑나: 「세션을 부르는 쓰기는 맨 앞에서 인가를 지난다」는 원칙을 손으로 적은 목록으로 잠그면, 목록에 없는 길(비공개
// 함수 · 원장에 쓰는 읽기)이 생기는 날 감사가 그 길을 모른다. 그래서 축을 **원장 쓰기**에 둔다: 세션을 받는 store 쓰기를 store 소스에서
// 찾고(이름이 아니라 그 메서드가 원장에 쓰는가 - Exec 에 닿는가 - 와 세션을 받는 인자로), service 의 모든 함수(공개 · 비공개)에서 그
// 호출까지 가는 길을 따라가 인가 호출을 지났는지 본다. api 의 시험은 같은 그래프로 「원장에 쓰는 GET」을 소스에서 찾는다.
//
// 한계(정직하게): 타입 검사를 안 한다. 호출은 수신자 꼴(s.st.X · *store.Tx 인자 · s.X · 꾸러미 함수)로 푼다 - 함수 값으로 넘긴 호출 ·
// 다른 꾸러미를 거친 호출은 그래프에 없다. store 의 「세션 인자」는 그 서명에서 읽는다(인자 이름에 session 이 들거나, 세션 메서드의 id,
// 또는 SessionID 칸이 있는 구조체).
package authzaudit

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/printer"
	"go/token"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// StoreMethod 는 원장에 쓰는 store 메서드 하나다(이름으로 모은다 - *Store 와 *Tx 의 같은 이름은 한 몸으로 본다).
type StoreMethod struct {
	Name string
	// SessionArgs 는 세션을 받는 인자 자리다(ctx 를 뺀 자리 - *Store 와 *Tx 의 같은 이름이 같은 자리를 갖는다). 비면 세션을 안 받는 쓰기다.
	SessionArgs []int
	// StructArgs 는 그 자리 중 SessionID 칸이 있는 구조체 인자다(합성 글자에서 그 칸이 비었는지 본다).
	StructArgs map[int]bool
}

// Func 는 훑은 꾸러미의 함수 하나다.
type Func struct {
	Key      string // "s.Name"(수신자가 Recv 인 메서드) · "T.Name"(다른 수신자) · "Name"(꾸러미 함수)
	Decl     *ast.FuncDecl
	Exported bool // Recv 수신자의 공개 메서드인가
	// Touch 는 세션을 받는 store 쓰기 호출(세션 인자가 글자 "" 가 아닌 것)의 자리다.
	Touch []token.Pos
	// Write 는 store 쓰기 호출 전부의 자리다.
	Write []token.Pos
	// Edges 는 같은 꾸러미 함수 호출이다.
	Edges []Edge
	// Ext 는 다른 꾸러미 그래프의 함수 호출이다(Options.Via - api 의 s.svc.X 가 service 의 s.X 로).
	Ext []ExtEdge
	// Guard 는 인가 호출 중 가장 앞선 자리다(없으면 NoPos).
	Guard token.Pos
	// FirstIsGuard 는 첫 문장이 `if err := <인가 호출>; err != nil { return … }` 인가다.
	FirstIsGuard bool
}

// Edge 는 호출 하나다.
type Edge struct {
	To  string
	Pos token.Pos
}

// ExtEdge 는 다른 그래프로 가는 호출 하나다.
type ExtEdge struct {
	G   *Graph
	To  string
	Pos token.Pos
}

// Graph 는 꾸러미 하나의 함수 그래프다.
type Graph struct {
	Fset  *token.FileSet
	Funcs map[string]*Func
}

// Store 는 store 꾸러미에서 읽은 쓰기 메서드다.
type Store struct {
	Writes map[string]*StoreMethod
}

// Root 는 server 모듈 뿌리(internal 의 부모)다.
func Root(fromFile string) string {
	dir := filepath.Dir(fromFile)
	for i := 0; i < 6; i++ {
		if fi, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil && !fi.IsDir() {
			return dir
		}
		dir = filepath.Dir(dir)
	}
	return ""
}

func parseDir(fset *token.FileSet, dir string) ([]*ast.File, error) {
	files, err := filepath.Glob(filepath.Join(dir, "*.go"))
	if err != nil {
		return nil, err
	}
	var out []*ast.File
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		af, err := parser.ParseFile(fset, f, nil, 0)
		if err != nil {
			return nil, err
		}
		out = append(out, af)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("%s 에 소스가 없다", dir)
	}
	return out, nil
}

func render(fset *token.FileSet, e ast.Node) string {
	var b strings.Builder
	_ = printer.Fprint(&b, fset, e)
	return b.String()
}

// structsWithSessionID 는 dir 꾸러미의 구조체 중 SessionID 칸이 있는 것의 이름이다(prefix 를 붙여).
func structsWithSessionID(files []*ast.File, prefix string, out map[string]bool) {
	for _, af := range files {
		ast.Inspect(af, func(n ast.Node) bool {
			ts, ok := n.(*ast.TypeSpec)
			if !ok {
				return true
			}
			if st, ok := ts.Type.(*ast.StructType); ok {
				for _, fl := range st.Fields.List {
					for _, nm := range fl.Names {
						if nm.Name == "SessionID" {
							out[prefix+ts.Name.Name] = true
						}
					}
				}
			}
			return true
		})
	}
}

// LoadStore 는 store 꾸러미에서 원장에 쓰는 메서드와 그 세션 인자를 읽는다.
//
// 「쓴다」는 본문이 (같은 꾸러미 호출을 따라) 쓰는 SQL(INSERT · UPDATE · DELETE)에 닿는다는 것이다. 이름으로 고르지 않는다 - Exec
// 로 재면 읽기 트랜잭션을 여는 문장(SET TRANSACTION READ ONLY)까지 쓰기가 된다.
func LoadStore(root string) (*Store, error) {
	return loadStore(root, nil, nil)
}

// LoadStoreReaching 은 store 꾸러미에서 메서드 target 에 (같은 꾸러미 호출을 따라) 닿는 공개 메서드를 Writes 로 담은 Store 다. 원장 쓰기
// 전체 대신 특정 쓰기 자리(예: 알림 행을 쓰는 Notify)에 닿는 처리기를 api · service 그래프로 잴 때 Load 에 넘긴다 - store 안에서만 부르는
// 길(항목 닫기 → 닫을 차례 → Notify)도 잡힌다.
//
// except 의 메서드는 닿음을 잇지 않는다(그 자신도 Writes 에 안 든다). 이름으로 잇는 그래프는 인자를 안 보므로, 운영 호출부가 target 에
// 안 닿는 갈래로만 부르는 메서드(예: 여는 상태만 쓰는 호출부가 하나뿐인 상태 쓰기)가 그 호출부 전부를 target 에 닿는 것으로 부풀린다 - 부르는
// 쪽이 까닭과 함께 넘기고, 그 메서드를 부르는 처리기가 실제로 target 에 안 닿는지는 동작 시험이 잰다.
func LoadStoreReaching(root, target string, except ...string) (*Store, error) {
	block := map[string]bool{}
	for _, m := range except {
		block[m] = true
	}
	return loadStore(root, map[string]bool{target: true}, block)
}

// LoadStoreMatching 은 store 꾸러미에서 match 가 참인 SQL 글자(따옴표 포함)를 품은 함수에 (같은 꾸러미 호출을 따라) 닿는 공개 메서드를
// Writes 로 담은 Store 다. 특정 표의 특정 쓰기(프로젝트 행 지우기 · 표시 축)에 닿는 처리기를 이름이 아니라 SQL 로 찾을 때 Load 에 넘긴다 -
// 같은 SQL 을 품은 새 메서드가 생겨도 감사가 그것을 안다.
func LoadStoreMatching(root string, match func(lit string) bool) (*Store, error) {
	return loadStoreBy(root, match, nil, nil)
}

// loadStore 는 두 Load 의 한 몸이다. seed 가 nil 이면 쓰는 SQL 을 품은 함수가 씨앗이다. block 의 함수는 씨앗에서 번지지 않는다.
func loadStore(root string, seed, block map[string]bool) (*Store, error) {
	return loadStoreBy(root, writesSQL, seed, block)
}

// loadStoreBy 는 셋의 한 몸이다. seed 가 nil 이면 lit 이 참인 SQL 글자를 품은 함수가 씨앗이다.
func loadStoreBy(root string, lit func(string) bool, seed, block map[string]bool) (*Store, error) {
	fset := token.NewFileSet()
	files, err := parseDir(fset, filepath.Join(root, "internal", "store"))
	if err != nil {
		return nil, err
	}
	modelFiles, err := parseDir(fset, filepath.Join(root, "internal", "model"))
	if err != nil {
		return nil, err
	}
	withSess := map[string]bool{}
	structsWithSessionID(modelFiles, "model.", withSess)
	structsWithSessionID(files, "", withSess)

	direct := map[string]bool{}
	calls := map[string]map[string]bool{}
	decls := map[string][]*ast.FuncDecl{}
	for _, af := range files {
		for _, d := range af.Decls {
			fn, ok := d.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			name := fn.Name.Name
			decls[name] = append(decls[name], fn)
			if calls[name] == nil {
				calls[name] = map[string]bool{}
			}
			// 같은 꾸러미 메서드 호출은 수신자 꼴로만 잇는다(그 메서드의 수신자 · *Tx · *Store 를 든 이름). rows.Close() 같은 다른 타입의
			// 같은 이름을 store 메서드로 읽으면 읽기가 쓰기로 번진다.
			self := map[string]bool{}
			if fn.Recv != nil && len(fn.Recv.List) > 0 && len(fn.Recv.List[0].Names) > 0 {
				self[fn.Recv.List[0].Names[0].Name] = true
			}
			ast.Inspect(fn, func(n ast.Node) bool {
				var ft *ast.FuncType
				switch x := n.(type) {
				case *ast.FuncDecl:
					ft = x.Type
				case *ast.FuncLit:
					ft = x.Type
				default:
					return true
				}
				for _, fl := range ft.Params.List {
					if typ := render(fset, fl.Type); typ == "*Tx" || typ == "*Store" {
						for _, nm := range fl.Names {
							self[nm.Name] = true
						}
					}
				}
				return true
			})
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				if bl, ok := n.(*ast.BasicLit); ok && bl.Kind == token.STRING && lit(bl.Value) {
					direct[name] = true
				}
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				switch f := call.Fun.(type) {
				case *ast.SelectorExpr:
					if id, ok := f.X.(*ast.Ident); ok && self[id.Name] {
						calls[name][f.Sel.Name] = true
					}
				case *ast.Ident:
					calls[name][f.Name] = true
				}
				return true
			})
		}
	}
	if seed != nil {
		direct = seed
	}
	writes := map[string]bool{}
	for k := range direct {
		writes[k] = true
	}
	for changed := true; changed; {
		changed = false
		for name, cs := range calls {
			if writes[name] || block[name] {
				continue
			}
			for c := range cs {
				if writes[c] && decls[c] != nil {
					writes[name] = true
					changed = true
					break
				}
			}
		}
	}
	st := &Store{Writes: map[string]*StoreMethod{}}
	for name := range writes {
		if !ast.IsExported(name) {
			continue
		}
		m := &StoreMethod{Name: name, StructArgs: map[int]bool{}}
		seen := map[int]bool{}
		for _, fn := range decls[name] {
			if fn.Recv == nil {
				continue
			}
			i := 0 // ctx 를 뺀 자리다 - *Store 와 *Tx 의 같은 이름이 같은 자리를 갖게
			for _, fl := range fn.Type.Params.List {
				typ := render(fset, fl.Type)
				if typ == "context.Context" {
					continue
				}
				names := fl.Names
				if len(names) == 0 {
					names = []*ast.Ident{{Name: "_"}}
				}
				for _, nm := range names {
					low := strings.ToLower(nm.Name)
					isSess := strings.Contains(low, "session") ||
						(nm.Name == "id" && strings.Contains(name, "Session")) ||
						withSess[typ]
					if isSess && !seen[i] {
						seen[i] = true
						m.SessionArgs = append(m.SessionArgs, i)
						if withSess[typ] {
							m.StructArgs[i] = true
						}
					}
					i++
				}
			}
		}
		sort.Ints(m.SessionArgs)
		st.Writes[name] = m
	}
	return st, nil
}

// writesSQL 은 글자(따옴표 포함) 하나가 원장을 바꾸는 SQL 문장인가다: 공백 · 주석 줄을 건너 첫 낱말이 INSERT · UPDATE · DELETE ·
// REPLACE 이거나, WITH 로 시작해 그 낱말을 품는다.
func writesSQL(lit string) bool {
	body := strings.Trim(lit, "`\"")
	var words []string
	for _, line := range strings.Split(body, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "--") {
			continue
		}
		words = append(words, strings.Fields(strings.ToUpper(line))...)
	}
	if len(words) == 0 {
		return false
	}
	switch words[0] {
	case "INSERT", "UPDATE", "DELETE", "REPLACE":
		return true
	case "WITH":
		for _, w := range words {
			if w == "INSERT" || w == "UPDATE" || w == "DELETE" {
				return true
			}
		}
	}
	return false
}

// Options 는 꾸러미 하나를 훑는 규칙이다.
type Options struct {
	Dir      string   // 꾸러미 디렉토리
	Recv     string   // 공개 메서드를 뿌리로 보는 수신자 타입 이름(Service · server)
	StoreVia []string // store 를 부르는 수신자 꼴(예: "s.st")
	Guards   []string // 인가 호출의 이름(메서드 · 함수)
	// Via 는 다른 꾸러미 그래프를 부르는 수신자 꼴이다(예: "s.svc" → service 그래프). 그 그래프의 수신자 메서드 "s.X" 로 잇는다.
	Via map[string]*Graph
}

// Load 는 꾸러미 하나의 함수 그래프를 만든다. st 는 LoadStore 의 결과다.
func Load(st *Store, o Options) (*Graph, error) {
	fset := token.NewFileSet()
	files, err := parseDir(fset, o.Dir)
	if err != nil {
		return nil, err
	}
	g := &Graph{Fset: fset, Funcs: map[string]*Func{}}
	keyOf := func(fn *ast.FuncDecl) (string, string) {
		if fn.Recv == nil || len(fn.Recv.List) == 0 {
			return fn.Name.Name, ""
		}
		t := fn.Recv.List[0].Type
		if star, ok := t.(*ast.StarExpr); ok {
			t = star.X
		}
		recvName := ""
		if len(fn.Recv.List[0].Names) > 0 {
			recvName = fn.Recv.List[0].Names[0].Name
		}
		typ := render(fset, t)
		if typ == o.Recv {
			return "s." + fn.Name.Name, recvName
		}
		return typ + "." + fn.Name.Name, recvName
	}
	guard := map[string]bool{}
	for _, n := range o.Guards {
		guard[n] = true
	}
	var decls []*ast.FuncDecl
	for _, af := range files {
		for _, d := range af.Decls {
			if fn, ok := d.(*ast.FuncDecl); ok && fn.Body != nil {
				decls = append(decls, fn)
				k, _ := keyOf(fn)
				g.Funcs[k] = &Func{Key: k, Decl: fn,
					Exported: strings.HasPrefix(k, "s.") && fn.Name.IsExported()}
			}
		}
	}
	storeVia := map[string]bool{}
	for _, v := range o.StoreVia {
		storeVia[v] = true
	}
	for _, fn := range decls {
		k, recv := keyOf(fn)
		f := g.Funcs[k]
		txIdents := map[string]bool{}
		collectTx := func(ft *ast.FuncType) {
			for _, fl := range ft.Params.List {
				if render(fset, fl.Type) == "*store.Tx" || render(fset, fl.Type) == "*Tx" {
					for _, nm := range fl.Names {
						txIdents[nm.Name] = true
					}
				}
			}
		}
		collectTx(fn.Type)
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			if fl, ok := n.(*ast.FuncLit); ok {
				collectTx(fl.Type)
			}
			return true
		})
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			switch fun := call.Fun.(type) {
			case *ast.SelectorExpr:
				x := render(fset, fun.X)
				name := fun.Sel.Name
				id, isIdent := fun.X.(*ast.Ident)
				switch {
				case o.Via[x] != nil:
					if _, ok := o.Via[x].Funcs["s."+name]; ok {
						f.Ext = append(f.Ext, ExtEdge{G: o.Via[x], To: "s." + name, Pos: call.Pos()})
					}
				case storeVia[x] || (isIdent && txIdents[id.Name]):
					if m := st.Writes[name]; m != nil {
						f.Write = append(f.Write, call.Pos())
						if touchesSession(fset, m, call) {
							f.Touch = append(f.Touch, call.Pos())
						}
					}
				case recv != "" && x == recv:
					if guard[name] && (f.Guard == token.NoPos || call.Pos() < f.Guard) {
						f.Guard = call.Pos()
					}
					if _, ok := g.Funcs["s."+name]; ok && strings.HasPrefix(k, "s.") {
						f.Edges = append(f.Edges, Edge{To: "s." + name, Pos: call.Pos()})
					}
				}
			case *ast.Ident:
				if guard[fun.Name] && (f.Guard == token.NoPos || call.Pos() < f.Guard) {
					f.Guard = call.Pos()
				}
				if _, ok := g.Funcs[fun.Name]; ok {
					f.Edges = append(f.Edges, Edge{To: fun.Name, Pos: call.Pos()})
				}
			}
			return true
		})
		f.FirstIsGuard = firstIsGuard(fset, fn, recv, guard)
	}
	return g, nil
}

// touchesSession 은 세션을 받는 쓰기 호출이 실제로 세션을 대는가다: 세션 자리 중 하나라도 글자 "" 가 아니면(구조체 합성 글자는
// SessionID 칸이 있고 "" 가 아니면) 댄다. 자리가 없으면 안 댄다.
func touchesSession(fset *token.FileSet, m *StoreMethod, call *ast.CallExpr) bool {
	args := call.Args
	// 자리는 ctx 를 뺀 것이다(LoadStore). *Store 메서드의 호출은 ctx 를 첫 인자로 준다.
	if len(args) > 0 && strings.Contains(strings.ToLower(render(fset, args[0])), "ctx") {
		args = args[1:]
	}
	for _, i := range m.SessionArgs {
		if i >= len(args) {
			continue
		}
		a := args[i]
		if m.StructArgs[i] {
			if cl, ok := a.(*ast.CompositeLit); ok && compositeSessionEmpty(fset, cl) {
				continue
			}
			return true
		}
		if bl, ok := a.(*ast.BasicLit); ok && bl.Value == `""` {
			continue
		}
		return true
	}
	return false
}

func compositeSessionEmpty(fset *token.FileSet, cl *ast.CompositeLit) bool {
	for _, el := range cl.Elts {
		kv, ok := el.(*ast.KeyValueExpr)
		if !ok {
			return false // 자리로 채운 글자 - 모른다, 댄다고 본다
		}
		if render(fset, kv.Key) == "SessionID" {
			if bl, ok := kv.Value.(*ast.BasicLit); ok && bl.Value == `""` {
				return true
			}
			return false
		}
	}
	return true
}

// firstIsGuard 는 첫 문장이 `if err := <recv>.<인가>(…); err != nil { return …err… }` 인가다 - 인가를 **부르는 것**만이 아니라 그
// 거절이 **실제로 함수를 끝내는가**를 본다(고침 2 의 항목 8). 판정 결과를 `_` 로 버리거나, 조건이 거절이 아니거나(`err == nil`),
// 거절 분기가 return 하지 않거나(로그만 남기고 지나간다), return 이 그 거절을 안 나르면(`return nil`) 거짓이다.
func firstIsGuard(fset *token.FileSet, fn *ast.FuncDecl, recv string, guard map[string]bool) bool {
	if len(fn.Body.List) == 0 {
		return false
	}
	is, ok := fn.Body.List[0].(*ast.IfStmt)
	if !ok || is.Init == nil || is.Else != nil || len(is.Body.List) != 1 {
		return false
	}
	as, ok := is.Init.(*ast.AssignStmt)
	if !ok || len(as.Rhs) != 1 || len(as.Lhs) != 1 {
		return false
	}
	errID, ok := as.Lhs[0].(*ast.Ident)
	if !ok || errID.Name == "_" {
		return false
	}
	call, ok := as.Rhs[0].(*ast.CallExpr)
	if !ok {
		return false
	}
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok || render(fset, sel.X) != recv || !guard[sel.Sel.Name] {
		return false
	}
	return refusesOn(is.Cond, errID.Name) && returnsIdent(is.Body.List[0], errID.Name)
}

// refusesOn 은 조건이 `<name> != nil` 인가다(거절일 때 참인 조건).
func refusesOn(cond ast.Expr, name string) bool {
	be, ok := cond.(*ast.BinaryExpr)
	if !ok || be.Op != token.NEQ {
		return false
	}
	isName := func(e ast.Expr) bool { id, ok := e.(*ast.Ident); return ok && id.Name == name }
	isNil := func(e ast.Expr) bool { id, ok := e.(*ast.Ident); return ok && id.Name == "nil" }
	return (isName(be.X) && isNil(be.Y)) || (isNil(be.X) && isName(be.Y))
}

// returnsIdent 는 문장이 return 이고 그 결과 어딘가가 name 을 나르는가다(`return err` · `return nil, err` · `return x, fmt.Errorf(…, err)`).
func returnsIdent(st ast.Stmt, name string) bool {
	rs, ok := st.(*ast.ReturnStmt)
	if !ok {
		return false
	}
	found := false
	for _, r := range rs.Results {
		ast.Inspect(r, func(n ast.Node) bool {
			if id, ok := n.(*ast.Ident); ok && id.Name == name {
				found = true
			}
			return !found
		})
	}
	return found
}

// UnguardedPath 는 key 에서 세션을 받는 store 쓰기까지 인가 호출을 안 지나고 닿는 길이다(없으면 nil). 함수 안에서는 자리로 잰다 -
// 인가 호출보다 **앞선** 쓰기 · 호출만 길이 된다.
func (g *Graph) UnguardedPath(key string) []string {
	return g.walk(key, map[string]bool{}, func(f *Func) []token.Pos { return f.Touch })
}

// UnguardedWrite 는 key 에서 인가 호출보다 앞서 닿는 store 쓰기(세션과 무관하게)까지의 길이다 - 인가를 지나는 함수의 「거절은 원장
// 변화 0」을 잰다. 인가 호출이 없는 함수는 nil 이다(잴 판정이 없다).
func (g *Graph) UnguardedWrite(key string) []string {
	f := g.Funcs[key]
	if f == nil || f.Guard == token.NoPos {
		return nil
	}
	return g.walk(key, map[string]bool{}, func(f *Func) []token.Pos { return f.Write })
}

func (g *Graph) walk(key string, seen map[string]bool, hits func(*Func) []token.Pos) []string {
	f := g.Funcs[key]
	if f == nil || seen[key] {
		return nil
	}
	seen[key] = true
	before := func(p token.Pos) bool { return f.Guard == token.NoPos || p < f.Guard }
	for _, p := range hits(f) {
		if before(p) {
			return []string{fmt.Sprintf("%s(%s)", key, g.Fset.Position(p))}
		}
	}
	for _, e := range f.Edges {
		if !before(e.Pos) {
			continue
		}
		if sub := g.walk(e.To, seen, hits); sub != nil {
			return append([]string{key}, sub...)
		}
	}
	return nil
}

// ReachesWrite 는 key 에서 (인가와 무관하게) store 쓰기에 닿는가다. 닿으면 그 길이다.
func (g *Graph) ReachesWrite(key string) []string {
	return g.reach(key, map[string]bool{}, func(f *Func) []token.Pos { return f.Write })
}

// ReachesSession 은 key 에서 (인가와 무관하게) 세션을 받는 store 쓰기에 닿는가다 - 「세션을 부르는 쓰기」의 목록을 소스에서 낸다.
func (g *Graph) ReachesSession(key string) []string {
	return g.reach(key, map[string]bool{}, func(f *Func) []token.Pos { return f.Touch })
}

func (g *Graph) reach(key string, seen map[string]bool, hits func(*Func) []token.Pos) []string {
	f := g.Funcs[key]
	if f == nil || seen[fmt.Sprintf("%p %s", g, key)] {
		return nil
	}
	seen[fmt.Sprintf("%p %s", g, key)] = true
	if h := hits(f); len(h) > 0 {
		return []string{fmt.Sprintf("%s(%s)", key, g.Fset.Position(h[0]))}
	}
	for _, e := range f.Edges {
		if sub := g.reach(e.To, seen, hits); sub != nil {
			return append([]string{key}, sub...)
		}
	}
	for _, e := range f.Ext {
		if sub := e.G.reach(e.To, seen, hits); sub != nil {
			return append([]string{key}, sub...)
		}
	}
	return nil
}

// Roots 는 공개 메서드(수신자 Options.Recv)의 열쇠를 정렬해 낸다.
func (g *Graph) Roots() []string {
	var out []string
	for k, f := range g.Funcs {
		if f.Exported {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}

// Reaches 는 key 에서 (인가와 무관하게) hits 가 자리를 내는 함수에 닿는가다. 닿으면 그 길이다. 원장 쓰기 밖의 표적(응답에 비밀을
// 싣는 자리 같은 것)을 호출부가 정해 같은 길 찾기로 잰다.
func (g *Graph) Reaches(key string, hits func(*Func) []token.Pos) []string {
	return g.reach(key, map[string]bool{}, hits)
}

// RouteHandlers 는 라우터 함수(routesKey - "s.routes" · "New") 안의 `….HandleFunc("<메서드> <경로>", <수신자>.<처리기>)` 를 훑어 경로
// 패턴 → 처리기 열쇠("s.<처리기>")를 낸다. 처리기가 수신자의 메서드가 아닌 등록은 건너뛴다(호출부가 개수를 잰다).
func (g *Graph) RouteHandlers(routesKey string) (map[string]string, error) {
	routes := g.Funcs[routesKey]
	if routes == nil {
		return nil, fmt.Errorf("%s 를 못 찾았다", routesKey)
	}
	out := map[string]string{}
	ast.Inspect(routes.Decl.Body, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok || len(call.Args) != 2 {
			return true
		}
		lit, ok := call.Args[0].(*ast.BasicLit)
		h, ok2 := call.Args[1].(*ast.SelectorExpr)
		if !ok || !ok2 || lit.Kind != token.STRING {
			return true
		}
		if pat, err := strconv.Unquote(lit.Value); err == nil {
			out[pat] = "s." + h.Sel.Name
		}
		return true
	})
	return out, nil
}

// GetsReachingWrite 는 라우터 함수(routesKey)의 GET 처리기마다 원장 쓰기에 닿는 길을 낸다(경로 패턴 → 길). gets 는 훑은 GET 수다 -
// 훑기가 무너져 0 이 되면 「쓰는 GET 없음」 으로 초록이 나지 않게 호출부가 잰다. api 의 routes() 와 web 의 New() 가 이 한 함수로
// 감사한다.
func (g *Graph) GetsReachingWrite(routesKey string) (gets int, found map[string]string, err error) {
	routes, err := g.RouteHandlers(routesKey)
	if err != nil {
		return 0, nil, err
	}
	found = map[string]string{}
	for pat, h := range routes {
		if !strings.HasPrefix(pat, "GET ") {
			continue
		}
		gets++
		if p := g.ReachesWrite(h); p != nil {
			found[pat] = strings.Join(p, " → ")
		}
	}
	return gets, found, nil
}
