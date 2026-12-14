package service

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"
)

// 넘기기의 호출 그래프 감사: 받을 대화를 바꾸는 원장 쓰기(store 의 Tx.HandAsker)는 두 입구만 부른다 - 보드 넘기기(writeHandoff)와
// pick 대기열(claimUnderLock - 지정 pick · 넘겨받기의 새 선점 갈래). 넘기기가 쥠을 풀 때는 회수와 같은 함수(reserveReclaim · reclaimTx)를 지나고, 선점을 닫는 원시
// (ForceReleaseClaim)를 바로 부르지 않는다 - 새 입구가 HandAsker 를 부르면 판정(judge.HandoffStep · HandoffFit) 없이 받을 대화가
// 바뀌고, 원시를 바로 부르면 회수 인가 · 알림 · 기록이 빠진다.
func TestHandAskerHasTwoEntrances(t *testing.T) {
	calls := callsByFunc(t, ".")
	var hand []string
	for fn, names := range calls {
		if names["HandAsker"] && !strings.Contains(fn, ":") {
			hand = append(hand, fn)
		}
	}
	sort.Strings(hand)
	// humanAnswerTx 는 채팅 답의 대기열 인수(take_queue)다 - pick 대기열과 같은 판정(queueJudge)이 그 대화 자신을 받을 대화로 세울 때만
	// authorizeChatAnswer 가 넘기기 재료를 내고, 답과 같은 Tx 에서 쓴다.
	if !slices.Equal(hand, []string{"claimUnderLock", "humanAnswerTx", "writeHandoff"}) {
		t.Fatalf("HandAsker 를 부르는 함수가 %v 다(기대 [claimUnderLock humanAnswerTx writeHandoff])", hand)
	}
	w := calls["writeHandoff"]
	if !w["reserveReclaim"] || !w["reclaimTx"] {
		t.Fatal("writeHandoff 가 회수와 같은 함수(reserveReclaim · reclaimTx)로 쥠을 풀지 않는다")
	}
	for fn, names := range calls {
		if strings.HasPrefix(fn, "handoff.go:") && names["ForceReleaseClaim"] {
			t.Errorf("%s 가 ForceReleaseClaim 을 바로 부른다 - 회수 길(reclaimTx)을 지나라", fn)
		}
	}
}

// callsByFunc 는 디렉토리 dir 의 시험 아닌 Go 파일에서 함수(이름)마다 부르는 이름(선택자 · 식별자) 집합이다. 같은 이름의 함수가 둘이면
// 합친다. 「파일:함수」 열쇠로도 한 벌 둔다(파일 단위 금지를 재려고).
func callsByFunc(t *testing.T, dir string) map[string]map[string]bool {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(dir, "*.go"))
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	out := map[string]map[string]bool{}
	for _, name := range files {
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
			keys := []string{fn.Name.Name, filepath.Base(name) + ":" + fn.Name.Name}
			for _, k := range keys {
				if out[k] == nil {
					out[k] = map[string]bool{}
				}
			}
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				c, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				var called string
				switch f := c.Fun.(type) {
				case *ast.SelectorExpr:
					called = f.Sel.Name
				case *ast.Ident:
					called = f.Name
				case *ast.IndexExpr: // 형 인자를 단 호출(replayTxIdem[R] 꼴)
					if id, ok := f.X.(*ast.Ident); ok {
						called = id.Name
					}
				}
				if called != "" {
					for _, k := range keys {
						out[k][called] = true
					}
				}
				return true
			})
		}
	}
	return out
}
