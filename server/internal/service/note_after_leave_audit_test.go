package service

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"testing"
)

// 떠난 뒤 쓰기 표시(store.Tx.NoteWriteAfterLeave)의 소스 감사: 대화를 밝히는 쓰기 - 요청이 대화(convFields 칸을 가진 입력 꼴, 또는
// convParams 이름의 인자)를 싣고 세션 몫의 원장 쓰기에 닿는 서비스 공개 메서드(sessionWriteRoots) - 는 그 대화의 떠난 뒤 쓰기를 같은 Tx 에서
// 적거나, 왜 안 적는지 까닭을 단다. 이름 표가 아니라 소스의 호출에서 찾는다 - 대화를 싣는 새 쓰기 길이 생기면 빨개진다. 표시 호출의
// 결과(오류)를 버리는 꼴도 빨갛다 - 표시가 실패했는데 쓰기만 커밋되면 넘겨받기가 그 대화의 떠난 뒤 쓰기를 못 본다.
//
// 호출 그래프는 이름만으로 잇지 않는다: 간선은 메서드 안의 제 수신자 호출(`s.X` - 그 수신자 꼴의 메서드 X)과 꾸러미 안 맨 이름 호출(`x(...)`
// - 꾸러미 함수 x)뿐이다. 다른 값의 메서드(`t.Take` - store 의 같은 이름 메서드) · 다른 꾸러미 함수(`store.X`)는 간선이 아니다 - 이름이 같은
// 서비스 함수로 이어 거짓 통과하지 않게. 그 밖 값의 메서드로 표시에 닿는 길은 못 따라가므로 빨강 쪽(놓침이 아니라 거짓 경보)이다.

// notedWriteRoots 는 떠난 뒤 쓰기를 적는 공개 메서드다(소스에서 낸 목록을 잠근 것).
var notedWriteRoots = []string{
	"AckNotification", "DeliveryEmitted", "DeliveryReceived", "Finish", "HumanAct", "LeaveClaim", "Pick", "RecordSessionMark", "SetLabels", "Take",
}

// convFields 는 입력 꼴이 대화를 싣는 칸 이름, convParams 는 대화를 싣는 인자 이름이다.
var (
	convFields = []string{"SessionCC", "CC"}
	convParams = []string{"cc", "sessionCC"}
)

// unnotedConvWrites 는 대화를 싣고 세션 몫의 쓰기에 닿지만 떠난 뒤 쓰기를 적지 않는 공개 메서드와 그 까닭이다.
var unnotedConvWrites = map[string]string{
	"BeatAs":     "신호다 - BeatAs 의 cc 로 store 의 신호 기록(noteSignal)이 적는다",
	"BeatPrompt": "신호다 - 위와 같다",
	"CloseIdle":  "종료 훅의 닫기다 - cc 는 그 카드가 아직 그 대화의 것인지 대조할 뿐이고, 대화가 끝나는 쪽이라 살아 있다는 증거가 아니다",
}

// convAuditFunc 는 함수 하나에서 본 것이다: 부르는 함수 열쇠들(funcKey), 표시 호출, 그 결과를 버린 자리.
type convAuditFunc struct {
	calls     map[string]bool
	foreign   map[string]bool // 다른 값의 메서드 이름(`t.ForceReleaseClaim` - 간선이 아니다, 원시 쓰기를 부르는 자리 찾기에만)
	notes     int
	discarded []token.Pos
}

const noteWriteName = "NoteWriteAfterLeave"

// auditConvWrites 는 dir 의 시험 아닌 Go 파일을 훑어 함수마다 호출 · 표시를 모으고, 대화를 싣는 공개 메서드(뿌리)를 낸다.
func auditConvWrites(t *testing.T, dir string) (*token.FileSet, map[string]*convAuditFunc, []string) {
	t.Helper()
	fset := token.NewFileSet()
	names, err := filepath.Glob(filepath.Join(dir, "*.go"))
	if err != nil {
		t.Fatal(err)
	}
	var files []*ast.File
	for _, name := range names {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, f)
	}
	funcs, roots := convAuditFiles(files)
	return fset, funcs, roots
}

// convAuditFiles 는 파일들의 함수마다 호출 · 표시를 모으고(열쇠 funcKey), 대화를 싣는 Service 공개 메서드(뿌리 - 메서드 이름)를 낸다.
func convAuditFiles(files []*ast.File) (map[string]*convAuditFunc, []string) {
	ccTypes := structsWithField(files, convFields)
	funcs := map[string]*convAuditFunc{}
	var roots []string
	for _, f := range files {
		for _, d := range f.Decls {
			fn, ok := d.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			funcs[funcKey(fn)] = collectConvCalls(fn)
			if isServiceMethod(fn) && fn.Name.IsExported() && carriesConversation(fn, ccTypes) {
				roots = append(roots, fn.Name.Name)
			}
		}
	}
	return funcs, roots
}

// recvOf 는 메서드의 수신자 이름과 꼴 이름이다(함수면 둘 다 빈 글).
func recvOf(fn *ast.FuncDecl) (name, typ string) {
	if fn.Recv == nil || len(fn.Recv.List) != 1 {
		return "", ""
	}
	r := fn.Recv.List[0]
	t := r.Type
	if star, ok := t.(*ast.StarExpr); ok {
		t = star.X
	}
	if id, ok := t.(*ast.Ident); ok {
		typ = id.Name
	}
	if len(r.Names) == 1 {
		name = r.Names[0].Name
	}
	return name, typ
}

// funcKey 는 함수 열쇠다: 메서드는 「꼴.이름」, 꾸러미 함수는 이름.
func funcKey(fn *ast.FuncDecl) string {
	if _, typ := recvOf(fn); typ != "" {
		return typ + "." + fn.Name.Name
	}
	return fn.Name.Name
}

// structsWithField 는 칸 fields 가운데 하나를 가진 구조체 꼴 이름이다.
func structsWithField(files []*ast.File, fields []string) map[string]bool {
	out := map[string]bool{}
	for _, f := range files {
		ast.Inspect(f, func(n ast.Node) bool {
			ts, ok := n.(*ast.TypeSpec)
			if !ok {
				return true
			}
			st, ok := ts.Type.(*ast.StructType)
			if !ok {
				return true
			}
			for _, fl := range st.Fields.List {
				for _, nm := range fl.Names {
					if slices.Contains(fields, nm.Name) {
						out[ts.Name.Name] = true
					}
				}
			}
			return true
		})
	}
	return out
}

func isServiceMethod(fn *ast.FuncDecl) bool {
	if fn.Recv == nil || len(fn.Recv.List) != 1 {
		return false
	}
	star, ok := fn.Recv.List[0].Type.(*ast.StarExpr)
	if !ok {
		return false
	}
	id, ok := star.X.(*ast.Ident)
	return ok && id.Name == "Service"
}

// carriesConversation 은 메서드가 대화를 싣는가다: convFields 칸을 가진 입력 꼴(값 · 포인터)이나 convParams 이름의 인자.
func carriesConversation(fn *ast.FuncDecl, ccTypes map[string]bool) bool {
	for _, p := range fn.Type.Params.List {
		typ := p.Type
		if star, ok := typ.(*ast.StarExpr); ok {
			typ = star.X
		}
		if id, ok := typ.(*ast.Ident); ok && ccTypes[id.Name] {
			return true
		}
		for _, nm := range p.Names {
			if slices.Contains(convParams, nm.Name) {
				return true
			}
		}
	}
	return false
}

// collectConvCalls 는 함수 fn 몸의 간선(제 수신자의 메서드 · 꾸러미 맨 이름 함수 - 머리말)과 표시 호출 · 결과를 버린 표시 호출을 모은다
// (클로저 안 포함). 표시 호출은 다른 값의 메서드 NoteWriteAfterLeave(store.Tx 의 것)다 - 같은 이름의 꾸러미 함수 · 제 수신자 메서드는 아니다.
func collectConvCalls(fn *ast.FuncDecl) *convAuditFunc {
	recv, typ := recvOf(fn)
	a := &convAuditFunc{calls: map[string]bool{}, foreign: map[string]bool{}}
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.CallExpr:
			if k := edgeOf(n, recv, typ); k != "" {
				a.calls[k] = true
			} else if sel, ok := n.Fun.(*ast.SelectorExpr); ok {
				a.foreign[sel.Sel.Name] = true
			}
			if isNoteCall(n, recv) {
				a.notes++
			}
		case *ast.ExprStmt:
			if c, ok := n.X.(*ast.CallExpr); ok && isNoteCall(c, recv) {
				a.discarded = append(a.discarded, c.Pos())
			}
		case *ast.AssignStmt:
			for i, r := range n.Rhs {
				c, ok := r.(*ast.CallExpr)
				if !ok || !isNoteCall(c, recv) || i >= len(n.Lhs) {
					continue
				}
				if id, ok := n.Lhs[i].(*ast.Ident); ok && id.Name == "_" {
					a.discarded = append(a.discarded, c.Pos())
				}
			}
		case *ast.GoStmt:
			if isNoteCall(n.Call, recv) {
				a.discarded = append(a.discarded, n.Call.Pos())
			}
		case *ast.DeferStmt:
			if isNoteCall(n.Call, recv) {
				a.discarded = append(a.discarded, n.Call.Pos())
			}
		}
		return true
	})
	return a
}

// edgeOf 는 호출 c 의 간선 열쇠다(funcKey 꼴): 제 수신자 recv(꼴 typ)의 메서드면 「typ.이름」, 맨 이름이면 꾸러미 함수 이름, 그 밖(다른
// 값의 메서드 · 다른 꾸러미 함수)은 빈 글(간선 아님).
func edgeOf(c *ast.CallExpr, recv, typ string) string {
	switch f := c.Fun.(type) {
	case *ast.Ident:
		return f.Name
	case *ast.SelectorExpr:
		if x, ok := f.X.(*ast.Ident); ok && recv != "" && x.Name == recv {
			return typ + "." + f.Sel.Name
		}
	}
	return ""
}

// isNoteCall 은 호출 c 가 표시 호출(다른 값의 메서드 NoteWriteAfterLeave - store.Tx)인가다.
func isNoteCall(c *ast.CallExpr, recv string) bool {
	f, ok := c.Fun.(*ast.SelectorExpr)
	if !ok || f.Sel.Name != noteWriteName {
		return false
	}
	x, ok := f.X.(*ast.Ident)
	return ok && x.Name != recv
}

// reachesNote 는 함수 열쇠 name 에서 간선을 따라 표시 호출에 닿는가다.
func reachesNote(funcs map[string]*convAuditFunc, name string) bool {
	seen := map[string]bool{}
	queue := []string{name}
	for len(queue) > 0 {
		n := queue[0]
		queue = queue[1:]
		if seen[n] {
			continue
		}
		seen[n] = true
		f, ok := funcs[n]
		if !ok {
			continue
		}
		if f.notes > 0 {
			return true
		}
		for c := range f.calls {
			queue = append(queue, c)
		}
	}
	return false
}

// checkConvWrites 는 모은 것을 표(notedWriteRoots · unnotedConvWrites)와 맞대고 어긋남을 낸다. 뿌리는 세션 몫의 쓰기에 닿는 공개
// 메서드(sessionWriteRoots - TestSessionWritesAuthorizeFirst 가 소스에서 잠근다)로 좁힌다.
func checkConvWrites(fset *token.FileSet, funcs map[string]*convAuditFunc, roots []string) []string {
	var bad []string
	var noted []string
	for _, r := range roots {
		if !slices.Contains(sessionWriteRoots, r) {
			continue
		}
		_, exempt := unnotedConvWrites[r]
		switch reaches := reachesNote(funcs, "Service."+r); {
		case reaches && exempt:
			bad = append(bad, r+": 떠난 뒤 쓰기를 적는데 안 적는 표(unnotedConvWrites)에 있다")
		case reaches:
			noted = append(noted, r)
		case !exempt:
			bad = append(bad, r+": 대화를 싣고 세션 몫의 쓰기에 닿는데 떠난 뒤 쓰기(NoteWriteAfterLeave)를 안 적는다 - 적거나 까닭을 unnotedConvWrites 에 단다")
		}
	}
	sort.Strings(noted)
	if got, want := strings.Join(noted, ","), strings.Join(notedWriteRoots, ","); got != want {
		bad = append(bad, "떠난 뒤 쓰기를 적는 공개 메서드가 바뀌었다:\n  훑은 것 "+got+"\n  잠근 것 "+want)
	}
	for name := range unnotedConvWrites {
		if !slices.Contains(roots, name) || !slices.Contains(sessionWriteRoots, name) {
			bad = append(bad, name+": 안 적는 표에 있지만 대화를 싣는 세션 쓰기 메서드가 아니다 - 표를 줄인다")
		}
	}
	for name, f := range funcs {
		for _, p := range f.discarded {
			bad = append(bad, name+": "+fset.Position(p).String()+" 에서 떠난 뒤 쓰기 표시의 오류를 버린다 - 나르거나 Tx 를 되감는다")
		}
	}
	sort.Strings(bad)
	return bad
}

// 대화를 싣는 세션 쓰기는 모두 떠난 뒤 쓰기를 같은 Tx 에서 적거나 까닭이 있고, 표시의 오류를 버리는 자리는 없다.
func TestWritesProvingConversationNoteAfterLeave(t *testing.T) {
	_, self, _, _ := runtime.Caller(0)
	fset, funcs, roots := auditConvWrites(t, filepath.Dir(self))
	if len(roots) < 10 {
		t.Fatalf("대화를 싣는 공개 메서드 %d 개 - 훑기가 무너졌다", len(roots))
	}
	for _, b := range checkConvWrites(fset, funcs, roots) {
		t.Error(b)
	}
}

// 감사 자신: 표시 없는 새 대화 쓰기 길 · 표시 오류를 버리는 꼴은 빨갛다. 대화를 CC 칸으로 싣는 입력(SessionMarkInput 꼴)도 뿌리다. 다른
// 값의 같은 이름 메서드(`t.Pick` - store 의 것)는 이름이 같은 Service 메서드(표시함)로 잇지 않는다 - 그 뿌리는 닿지 않음이다. 같은 이름의
// 꾸러미 함수 NoteWriteAfterLeave 를 부르는 것도 표시가 아니다.
func TestNoteAfterLeaveAuditCatchesItsShapes(t *testing.T) {
	src := `package service
type WInput struct{ SessionCC string }
type MInput struct{ CC string }
func (s *Service) Pick(ctx int, in WInput) error { return s.tail(in) }
func (s *Service) tail(in WInput) error { t.NoteWriteAfterLeave(in.SessionID, in.SessionCC, now); return nil }
func (s *Service) Finish(ctx int, in WInput) error { _ = t.NoteWriteAfterLeave(in.SessionID, in.SessionCC, now); return nil }
func (s *Service) SetLabels(ctx int, in *WInput) error { return nil }
func (s *Service) RecordSessionMark(ctx int, sessionID string, in MInput) error { return nil }
func (s *Service) LeaveClaim(ctx int, in WInput) error { return t.Pick(ctx, in) }
func (s *Service) HumanAct(ctx int, in WInput) error { return NoteWriteAfterLeave(in) }
func NoteWriteAfterLeave(in WInput) error { return nil }
`
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "x.go", src, 0)
	if err != nil {
		t.Fatal(err)
	}
	funcs, roots := convAuditFiles([]*ast.File{f})
	got := strings.Join(checkConvWrites(fset, funcs, roots), "\n")
	for _, want := range []string{"SetLabels: 대화를 싣고", "tail: x.go:5", "Finish: x.go:6", "RecordSessionMark: 대화를 싣고",
		"LeaveClaim: 대화를 싣고", "HumanAct: 대화를 싣고"} {
		if !strings.Contains(got, want) {
			t.Errorf("감사가 %q 를 못 잡았다:\n%s", want, got)
		}
	}
	if strings.Contains(got, "Pick: 대화를 싣고") {
		t.Errorf("제 수신자 메서드로 표시에 닿는 Pick 을 못 잇는다:\n%s", got)
	}
}
