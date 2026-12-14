package service

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"
)

// 물은 차례 관문의 호출 그래프 감사: 관문이 거는 원장 쓰기 넷(store 의 Tx.ClaimItem(· 요청 대화를 싣는 Tx.ClaimItemAs) · Tx.FinishItemAs · Tx.SetLabels ·
// Tx.AckNotification)을 부르는 service 함수를 **소스에서** 찾아(이름 표가 아니라 호출), 그 함수가 관문을 지나는 자리이거나 관문 밖
// 허용 목록에 있는지 맞댄다. 관문을 지나는 자리는 셋을 더 잰다: 관문 호출(s.askerGate)의 거절을 버리지 않고 return 으로 나른다, 관문
// 앞에 주체 · 세션 재인가가 있다, 관문 뒤에 이벤트 예약 · 그 쓰기가 온다(DESIGN 「처리 자격 관문」의 순서).

// gatedWriteNames 는 관문이 거는 원장 쓰기(Tx 메서드)의 이름이다. 닫기는 finish 의 FinishItemAs 만이 아니라 그 밑의 닫기 원시(CloseItem ·
// 닫힌 상태로의 SetItemState)도 센다 - 세션 몫의 새 닫기 길이 원시를 바로 부르면 관문 없이 닫는다.
var gatedWriteNames = []string{"ClaimItem", "ClaimItemAs", "FinishItemAs", "SetLabels", "AckNotification", "CloseItem", "SetItemState"}

// gateSite 는 관문을 지나는 자리 하나의 순서 약속이다: before 의 호출이 모두 관문보다 앞, after 의 호출이 모두 관문보다 뒤다.
type gateSite struct {
	before []string
	after  []string
}

// gateSites 는 관문을 지나야 하는 함수다(함수 이름 → 순서 약속). after 의 「t.<쓰기>」 는 그 함수의 관문 쓰기다.
var gateSites = map[string]gateSite{
	// 지정 pick · 넘겨받기의 잠금 안 새 선점 갈래 하나다(선점 판정 claimVerdictUnderLock 은 두 부르는 쪽이 이 함수 앞에서 잰다).
	"claimUnderLock":  {before: []string{"requireWriterAs"}, after: []string{"LogEvent", "ClaimItemAs"}},
	"Finish":          {before: []string{"requireWriterAs"}, after: []string{"LogEvent", "FinishItemAs"}},
	"SetLabels":       {before: []string{"requireWriter"}, after: []string{"SetLabels"}},
	"AckNotification": {before: []string{"RequireActor", "NotificationTargetOf"}, after: []string{"AckNotification"}},
}

// gateExempt 는 관문 밖에서 관문 쓰기를 부르는 함수와 그 까닭이다(DESIGN 「처리 자격 관문」의 관문 밖 표).
var gateExempt = map[string]string{
	"humanActOnce": "보드의 사람 동작(HumanAct - /act, 세션 없는 쓰기)이다. 옮기기가 차례를 끝내면 관문이 풀린다(소유자의 탈출구)",
	"DropItem":     "화면의 폐기(웹 세션 · 사람 표면 - CloseViaWeb 과 같은 관문 밖)다. 선점이 있으면 회수 판정(CanReclaim)을 지난다",
	"humanActLabels": "사람 동작(humanActOnce · humanAnswerTx)의 꼬리표 쓰기다. 보드 동작은 humanActOnce 와 같은 관문 밖이고, 채팅 답은 " +
		"같은 Tx 앞의 authorizeChatAnswer 가 물은 대화(PassAsker · 대기열 인수)만 지나게 한 뒤다",
	"closeAnsweredAsk": "채팅 · 도구가 연 물음 카드를 답이 그 물은 대화에 닿은 쓰기와 같은 Tx 에서 닫는다 - 부르는 자리는 둘뿐이다" +
		"(gateExemptCallers): 채팅 답(humanAnswerTx - 같은 Tx 앞의 authorizeChatAnswer 가 물은 대화(PassAsker · 대기열 인수)만 지나게 한 뒤, " +
		"CloseViaChat)과 보드 답의 수령(deliveryReceiveTx - DeliveryReceived 의 같은 Tx 앞의 deliveryOfMine 이 그 줄의 받을 대화 증명을 세운 뒤, CloseViaDelivery)",
}

// gateExemptCallers 는 관문 밖 허용 함수 가운데 남이 부르는 조각(부르는 자리가 관문 밖 까닭의 일부인 것)의 호출자 목록이다. 허용의 까닭은
// 「누가 부르나」에 기대므로 호출자가 늘면 까닭을 다시 써야 한다 - 소스에서 찾은 호출자와 맞댄다(TestGateExemptCallersAreLocked).
var gateExemptCallers = map[string][]string{
	"closeAnsweredAsk": {"deliveryReceiveTx", "humanAnswerTx"},
}

// gateAuditFunc 는 함수 하나에서 본 것이다.
type gateAuditFunc struct {
	writes []token.Pos            // 관문 쓰기 호출 자리
	gates  []token.Pos            // 거절을 나르는 관문 호출 자리
	loose  []token.Pos            // 거절을 버리는 관문 호출 자리
	calls  map[string][]token.Pos // 이름 → 호출 자리(순서 약속용)
}

// auditGateCalls 는 디렉토리 dir 의 시험 아닌 Go 파일에서 함수마다 관문 쓰기 · 관문 호출을 모은다.
func auditGateCalls(t *testing.T, dir string) (*token.FileSet, map[string]*gateAuditFunc) {
	t.Helper()
	fset := token.NewFileSet()
	names, err := filepath.Glob(filepath.Join(dir, "*.go"))
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]*gateAuditFunc{}
	for _, name := range names {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range f.Decls {
			fn, ok := d.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			a := &gateAuditFunc{calls: map[string][]token.Pos{}}
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				switch n := n.(type) {
				case *ast.CallExpr:
					sel, ok := n.Fun.(*ast.SelectorExpr)
					if !ok {
						if id, ok := n.Fun.(*ast.Ident); ok {
							a.calls[id.Name] = append(a.calls[id.Name], n.Pos())
						}
						return true
					}
					a.calls[sel.Sel.Name] = append(a.calls[sel.Sel.Name], n.Pos())
					// 관문 쓰기는 Tx(또는 store)의 호출이다 - 수신자가 Service 자신(s.SetLabels)이면 관문을 지나는 서비스 메서드라 빼다.
					if slices.Contains(gatedWriteNames, sel.Sel.Name) {
						if id, ok := sel.X.(*ast.Ident); !ok || id.Name != "s" {
							a.writes = append(a.writes, n.Pos())
						}
					}
					if isGateCall(n) {
						a.loose = append(a.loose, n.Pos()) // 거절을 나르는 꼴이면 아래 Stmt 갈래가 gates 로 옮긴다
					}
				case *ast.BlockStmt:
					for i, st := range n.List {
						if pos, ok := gateCarried(st, n.List[i+1:]); ok {
							a.gates = append(a.gates, pos)
						}
					}
				}
				return true
			})
			a.loose = slices.DeleteFunc(a.loose, func(p token.Pos) bool { return slices.Contains(a.gates, p) })
			if len(a.writes)+len(a.gates)+len(a.loose) > 0 {
				out[fn.Name.Name] = a
			}
		}
	}
	return fset, out
}

// isGateCall 은 s.askerGate(...) 호출인가다.
func isGateCall(c *ast.CallExpr) bool {
	sel, ok := c.Fun.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != "askerGate" {
		return false
	}
	id, ok := sel.X.(*ast.Ident)
	return ok && id.Name == "s"
}

// gateCarried 는 문장 st 가 관문 호출의 거절을 나르는가와 그 호출 자리다. 두 꼴만 인정한다:
//
//	if _, _, err := s.askerGate(...); err != nil { ...; return ..., err, ... }
//	a, b, err := s.askerGate(...)   // 바로 다음 문장이 if err != nil { ...; return ..., err, ... }
func gateCarried(st ast.Stmt, rest []ast.Stmt) (token.Pos, bool) {
	errOf := func(as *ast.AssignStmt) (*ast.CallExpr, string) {
		if as == nil || len(as.Rhs) != 1 || len(as.Lhs) != 3 {
			return nil, ""
		}
		c, ok := as.Rhs[0].(*ast.CallExpr)
		if !ok || !isGateCall(c) {
			return nil, ""
		}
		id, ok := as.Lhs[2].(*ast.Ident)
		if !ok || id.Name == "_" {
			return nil, ""
		}
		return c, id.Name
	}
	switch st := st.(type) {
	case *ast.IfStmt:
		as, _ := st.Init.(*ast.AssignStmt)
		if c, e := errOf(as); c != nil && returnsOnErr(st, e) {
			return c.Pos(), true
		}
	case *ast.AssignStmt:
		if c, e := errOf(st); c != nil && len(rest) > 0 {
			if next, ok := rest[0].(*ast.IfStmt); ok && next.Init == nil && returnsOnErr(next, e) {
				return c.Pos(), true
			}
		}
	}
	return token.NoPos, false
}

// returnsOnErr 는 if 문이 「e != nil」 이고 else 가 없으며 본문의 마지막 문장이 e 를 나르는 return 인가다.
func returnsOnErr(st *ast.IfStmt, e string) bool {
	cond, ok := st.Cond.(*ast.BinaryExpr)
	if !ok || cond.Op != token.NEQ || st.Else != nil || len(st.Body.List) == 0 {
		return false
	}
	isNil := func(x ast.Expr) bool { id, ok := x.(*ast.Ident); return ok && id.Name == "nil" }
	isE := func(x ast.Expr) bool { id, ok := x.(*ast.Ident); return ok && id.Name == e }
	if !(isE(cond.X) && isNil(cond.Y) || isNil(cond.X) && isE(cond.Y)) {
		return false
	}
	ret, ok := st.Body.List[len(st.Body.List)-1].(*ast.ReturnStmt)
	return ok && slices.ContainsFunc(ret.Results, isE)
}

// checkGateAudit 는 모은 것을 약속과 맞대고 어긋남을 낸다.
func checkGateAudit(fset *token.FileSet, funcs map[string]*gateAuditFunc, sites map[string]gateSite, exempt map[string]string) []string {
	var bad []string
	at := func(p token.Pos) string {
		pos := fset.Position(p)
		return filepath.Base(pos.Filename) + ":" + itoa(pos.Line)
	}
	names := make([]string, 0, len(funcs))
	for n := range funcs {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, name := range names {
		a := funcs[name]
		for _, p := range a.loose {
			bad = append(bad, name+": 관문의 거절을 버린다(return 으로 나르지 않는다) @"+at(p))
		}
		site, gated := sites[name]
		_, out := exempt[name]
		switch {
		case len(a.writes) == 0:
			continue
		case !gated && !out:
			bad = append(bad, name+": 관문 쓰기를 부르는데 관문 자리도 관문 밖 허용 목록도 아니다 @"+at(a.writes[0]))
			continue
		case out:
			continue
		case len(a.gates) == 0:
			bad = append(bad, name+": 관문 쓰기 앞에 거절을 나르는 관문 호출이 없다 @"+at(a.writes[0]))
			continue
		}
		gate := a.gates[0]
		for _, w := range a.writes {
			if w < gate {
				bad = append(bad, name+": 관문 쓰기가 관문보다 앞이다 @"+at(w))
			}
		}
		for _, b := range site.before {
			ps := a.calls[b]
			if len(ps) == 0 || ps[0] > gate {
				bad = append(bad, name+": "+b+" 가 관문보다 앞에 없다(재인가 → 관문 순서)")
			}
		}
		for _, af := range site.after {
			for _, p := range a.calls[af] {
				if p < gate {
					bad = append(bad, name+": "+af+" 가 관문보다 앞이다 @"+at(p))
				}
			}
			if len(a.calls[af]) == 0 {
				bad = append(bad, name+": 관문 뒤의 "+af+" 가 없다")
			}
		}
	}
	for name := range sites {
		if a, ok := funcs[name]; !ok || len(a.writes) == 0 {
			bad = append(bad, name+": 관문 자리 표에 있는데 관문 쓰기를 안 부른다(표가 낡았다)")
		}
	}
	sort.Strings(bad)
	return bad
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var d []byte
	for ; n > 0; n /= 10 {
		d = append([]byte{byte('0' + n%10)}, d...)
	}
	return string(d)
}

// 관문 쓰기를 부르는 service 함수는 모두 관문 자리이거나 관문 밖 허용 목록에 있고, 관문 자리는 거절을 나르는 관문 호출을 재인가 뒤 ·
// 이벤트 예약 · 쓰기 앞에 둔다.
func TestAskerGateGuardsEveryGatedWrite(t *testing.T) {
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	fset, funcs := auditGateCalls(t, dir)
	if bad := checkGateAudit(fset, funcs, gateSites, gateExempt); len(bad) > 0 {
		t.Fatalf("물은 차례 관문 감사:\n%s", strings.Join(bad, "\n"))
	}
	var writers []string
	for n, a := range funcs {
		if len(a.writes) > 0 {
			writers = append(writers, n)
		}
	}
	sort.Strings(writers)
	if want := []string{"AckNotification", "DropItem", "Finish", "SetLabels", "claimUnderLock", "closeAnsweredAsk", "humanActLabels"}; !slices.Equal(writers, want) {
		t.Fatalf("관문 쓰기를 부르는 함수 %q, 소스에서 찾은 것이 %q 여야 한다(새 쓰기 길이면 관문 자리 · 관문 밖 표에 더하라)", writers, want)
	}
}

// 감사 자신: 관문 없는 새 쓰기 길 · 관문 거절을 버리는 꼴 · 쓰기 뒤의 관문 · 재인가 앞의 관문은 빨갛다.
func TestAskerGateAuditCatchesItsShapes(t *testing.T) {
	head := "package p\n\ntype Service struct{}\ntype Tx struct{}\n\nfunc (t *Tx) SetLabels() error { return nil }\n" +
		"func (s *Service) askerGate() (int, int, error) { return 0, 0, nil }\nfunc (s *Service) requireWriter() error { return nil }\n\n"
	cases := map[string]struct {
		body string
		want string
	}{
		"지난다":          {"func (s *Service) SetLabels(t *Tx) error {\n\tif err := s.requireWriter(); err != nil {\n\t\treturn err\n\t}\n\tif _, _, err := s.askerGate(); err != nil {\n\t\treturn err\n\t}\n\treturn t.SetLabels()\n}\n", ""},
		"관문 없는 새 길":    {"func (s *Service) Other(t *Tx) error {\n\treturn t.SetLabels()\n}\n", "관문 자리도 관문 밖 허용 목록도 아니다"},
		"거절을 버린다":      {"func (s *Service) SetLabels(t *Tx) error {\n\tif err := s.requireWriter(); err != nil {\n\t\treturn err\n\t}\n\ts.askerGate()\n\treturn t.SetLabels()\n}\n", "거절을 버린다"},
		"거절 분기가 안 나른다": {"func (s *Service) SetLabels(t *Tx) error {\n\tif err := s.requireWriter(); err != nil {\n\t\treturn err\n\t}\n\tif _, _, err := s.askerGate(); err != nil {\n\t\treturn nil\n\t}\n\treturn t.SetLabels()\n}\n", "거절을 버린다"},
		"쓰기 뒤의 관문":     {"func (s *Service) SetLabels(t *Tx) error {\n\tif err := s.requireWriter(); err != nil {\n\t\treturn err\n\t}\n\t_ = t.SetLabels()\n\tif _, _, err := s.askerGate(); err != nil {\n\t\treturn err\n\t}\n\treturn nil\n}\n", "관문보다 앞이다"},
		"재인가 앞의 관문":    {"func (s *Service) SetLabels(t *Tx) error {\n\tif _, _, err := s.askerGate(); err != nil {\n\t\treturn err\n\t}\n\tif err := s.requireWriter(); err != nil {\n\t\treturn err\n\t}\n\treturn t.SetLabels()\n}\n", "관문보다 앞에 없다"},
	}
	for name, c := range cases {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "p.go"), []byte(head+c.body), 0o600); err != nil {
			t.Fatal(err)
		}
		fset, funcs := auditGateCalls(t, dir)
		bad := checkGateAudit(fset, funcs, map[string]gateSite{"SetLabels": {before: []string{"requireWriter"}, after: []string{"SetLabels"}}},
			map[string]string{})
		got := strings.Join(bad, "\n")
		if c.want == "" && got != "" || c.want != "" && !strings.Contains(got, c.want) {
			t.Errorf("%s: 감사 %q, want %q", name, got, c.want)
		}
	}
}

// 관문 밖 허용 조각(gateExemptCallers)을 부르는 service 함수는 소스에서 찾은 것이 목록과 같다 - 새 호출자는 허용 까닭을 다시 쓰게 빨갛다.
func TestGateExemptCallersAreLocked(t *testing.T) {
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	names, err := filepath.Glob(filepath.Join(dir, "*.go"))
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	got := map[string][]string{}
	for _, name := range names {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range f.Decls {
			fn, ok := d.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				c, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				callee := ""
				switch f := c.Fun.(type) {
				case *ast.SelectorExpr:
					callee = f.Sel.Name
				case *ast.Ident:
					callee = f.Name
				}
				if _, watched := gateExemptCallers[callee]; watched && !slices.Contains(got[callee], fn.Name.Name) {
					got[callee] = append(got[callee], fn.Name.Name)
				}
				return true
			})
		}
	}
	for callee, want := range gateExemptCallers {
		if _, ok := gateExempt[callee]; !ok {
			t.Errorf("%s 가 관문 밖 허용 목록에 없다(표가 낡았다)", callee)
		}
		sort.Strings(got[callee])
		if !slices.Equal(got[callee], want) {
			t.Errorf("%s 를 부르는 함수 %q, 소스에서 찾은 것이 %q 여야 한다(새 호출자면 gateExempt 의 까닭과 이 목록을 다시 써라)", callee, got[callee], want)
		}
	}
}
