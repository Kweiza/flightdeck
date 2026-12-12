package store

import (
	"context"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/kweiza/flightdeck/internal/model"
)

// 항목을 닫는(done · dropped) UPDATE 는 CloseItem(SetItemState 의 종료 갈래가 부른다) **하나**이고, 그 문장에 직전 상태 술어(open|claimed)가 있다. 닫힘
// 전이를 판정하는 쪽(finish · 웹 폐기 · 다음 커밋의 마지막 자식 판정)이 그 하나를 믿는다 - 술어 없는 다른 종료 쓰기가 생기면 이미 닫힌
// 항목의 첫 종료 사유 · 시각이 덮이고 전이가 두 번 선다. 개수는 소스에서 찾는다(손으로 쓴 표 없음): 살아 있는 .go 의 문자열 리터럴과
// .sql 문장을 하나씩 보고, SET 이 closed_at 을 NULL 아닌 값으로 쓰거나 state 를 'done' · 'dropped' 로 쓰는 것을 센다. state 를 자리표시
// (`?` · `$n` · `:이름` · `@이름`)로 쓰는 문장도 값이 실행 때 정해져 닫는 쓰기일 수 있으니 같이 지켜본다 - 그런 문장도 술어를 실어야 한다.

var (
	itemUpdateStmtRe = regexp.MustCompile(`(?is)UPDATE\s+item\s+SET\s+(.*?)\s+WHERE\s+(.*)`)
	closedAtSetRe    = regexp.MustCompile(`(?i)\bclosed_at\s*=\s*(\S+)`)
	stateClosedSetRe = regexp.MustCompile(`(?i)\bstate\s*=\s*'(done|dropped)'`)
	stateParamSetRe  = regexp.MustCompile(`(?i)\bstate\s*=\s*(\?|\$\d+|[:@][A-Za-z_]\w*)`)
	closePredicateRe = regexp.MustCompile(`(?i)\bstate\s+IN\s*\(\s*'open'\s*,\s*'claimed'\s*\)`)
)

// executableStatements 는 파일 하나의 실행될 수 있는 SQL 조각들이다: .go 는 문자열 리터럴 하나하나(주석 제외), .sql 은 `--` 주석을
// 걷은 뒤 `;` 로 나눈 문장.
func executableStatements(t *testing.T, path, rel string, src []byte) []string {
	t.Helper()
	if strings.HasSuffix(rel, ".sql") {
		return strings.Split(itemBodyExecutableSQL(t, path, rel, src), ";")
	}
	f, err := parser.ParseFile(token.NewFileSet(), path, src, 0)
	if err != nil {
		t.Fatalf("%s 를 파싱 못 했다: %v", rel, err)
	}
	var out []string
	ast.Inspect(f, func(n ast.Node) bool {
		if lit, ok := n.(*ast.BasicLit); ok && lit.Kind == token.STRING {
			s, uerr := strconv.Unquote(lit.Value)
			if uerr != nil {
				s = lit.Value
			}
			out = append(out, s)
		}
		return true
	})
	return out
}

func TestItemCloseHasSingleGuardedWriter(t *testing.T) {
	root := itemBodyGuardRoot(t)
	var closers, watched, unguarded []string
	scanned := 0
	werr := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			switch d.Name() {
			case ".git", ".flightdeck", "node_modules":
				return fs.SkipDir
			}
			return nil
		}
		rel, rerr := filepath.Rel(root, p)
		if rerr != nil || !itemBodyGuardInScope(rel) {
			return rerr
		}
		b, rerr := os.ReadFile(p)
		if rerr != nil {
			return rerr
		}
		scanned++
		rels := filepath.ToSlash(rel)
		for _, stmt := range executableStatements(t, p, rels, b) {
			for _, m := range itemUpdateStmtRe.FindAllStringSubmatch(stmt, -1) {
				set, where := m[1], m[2]
				closing := stateClosedSetRe.MatchString(set)
				if c := closedAtSetRe.FindStringSubmatch(set); c != nil && !strings.EqualFold(strings.TrimRight(c[1], ","), "NULL") {
					closing = true
				}
				if closing {
					closers = append(closers, rels)
				}
				if !closing && !stateParamSetRe.MatchString(set) {
					continue
				}
				watched = append(watched, rels)
				if !closePredicateRe.MatchString(where) {
					unguarded = append(unguarded, rels+": "+strings.Join(strings.Fields(stmt), " "))
				}
			}
		}
		return nil
	})
	if werr != nil {
		t.Fatalf("전수 훑기 실패: %v", werr)
	}
	if scanned < 50 {
		t.Fatalf("훑은 파일이 %d 개뿐이다 - 좌표가 틀렸다", scanned)
	}
	if len(closers) != 1 || closers[0] != "server/internal/store/item.go" || len(unguarded) != 0 {
		t.Fatalf("항목을 닫는 UPDATE = %q (기대: store/item.go 의 CloseItem 하나), 직전 상태 술어 없음 = %q", closers, unguarded)
	}
	// 지켜본 문장(닫는 쓰기 + state 자리표시 쓰기)은 store/item.go 의 둘이다: CloseItem 과 SetItemState 의 여는 갈래(open · claimed).
	// 셋째가 생기면 그 문장이 술어를 실었는지와 함께 여기서 드러난다 - 술어 없는 자리표시 쓰기는 위 unguarded 로 이미 빨갛다.
	if fmt.Sprint(watched) != fmt.Sprint([]string{"server/internal/store/item.go", "server/internal/store/item.go"}) {
		t.Fatalf("state 를 닫힘 · 자리표시로 쓰는 UPDATE = %q (기대: store/item.go 의 둘)", watched)
	}
}

// SetItemState 의 종료 갈래는 이미 닫힌 항목을 다시 닫지 않는다: done → done · done → dropped · dropped → done 은 ItemClosedError
// (Reclose)이고 첫 상태 · 사유 · 닫힌 시각이 그대로다. 없는 항목은 NFItem 이다(이미 닫힘과 가른다).
func TestSetItemStateDoesNotRecloseAClosedItem(t *testing.T) {
	onLedger(t, func(t *testing.T, s *Store) {
		ctx := context.Background()
		seed(t, s, "p")
		mustItem(t, s, "p", "a")
		if err := s.SetItemState(ctx, "p", "a", model.ItemDone, ""); err != nil {
			t.Fatal(err)
		}
		row := func() string {
			var st, at string
			var reason *string
			if err := s.db.QueryRowContext(ctx, `SELECT state, close_reason, closed_at FROM item WHERE project = 'p' AND id = 'a'`).
				Scan(&st, &reason, &at); err != nil {
				t.Fatal(err)
			}
			return fmt.Sprintf("%s %v %s", st, reason, at)
		}
		first := row()
		for _, w := range []struct {
			state  model.ItemState
			reason string
		}{{model.ItemDone, ""}, {model.ItemDropped, "다시"}} {
			err := s.SetItemState(ctx, "p", "a", w.state, w.reason)
			var closed *ItemClosedError
			if !errors.As(err, &closed) || !closed.Reclose() || closed.State != model.ItemDone || closed.Want != w.state {
				t.Fatalf("done 을 %s 로 다시 닫기 = %v", w.state, err)
			}
			if got := row(); got != first {
				t.Fatalf("다시 닫기가 행을 바꿨다: %s → %s", first, got)
			}
		}
		if err := s.SetItemState(ctx, "p", "none", model.ItemDone, ""); !errors.Is(err, ErrNotFound) {
			t.Fatalf("없는 항목 = %v", err)
		}
	})
}

// 운영 코드(store 밖의 시험 아닌 .go)는 항목을 store 직접 입구(SetItemState 의 종료 · FinishItem - 입구 CloseViaDirect)로 닫지 않는다:
// 닫는 쪽이 자기 입구 · 주체를 싣는 CloseItem · FinishItemAs 만 부른다(마지막 자식 이벤트의 via · 행위자가 그것으로 갈린다). 그 호출은
// 화면 폐기(web) 하나 · 세션 마무리(service) 하나다. 개수는 소스의 호출 그래프(AST)에서 센다.
//
// ★ 직접 입구는 **인자 꼴과 무관하게** 전부 센다: SetItemState 의 상태 인자가 변수 · 함수 결과면 닫는 쓰기인지 소스로는 못 가른다. 그래서
// store 밖에서 SetItemState · FinishItem 을 이름으로 가리키는 자리(호출 · 메서드 값)는 하나도 없어야 한다 - 여는 상태(open · claimed)
// 쓰기가 store 밖에 필요해지면 그때 이 감사와 함께 입구를 연다.
func TestProductionClosersDeclareTheirEntrance(t *testing.T) {
	root := itemBodyGuardRoot(t)
	var direct, declared []string
	scanned := 0
	werr := filepath.WalkDir(filepath.Join(root, "server"), func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if d.Name() == ".git" || d.Name() == "testdata" {
				return fs.SkipDir
			}
			return nil
		}
		rel, _ := filepath.Rel(root, p)
		rel = filepath.ToSlash(rel)
		if !strings.HasSuffix(rel, ".go") || strings.HasSuffix(rel, "_test.go") || strings.HasPrefix(rel, "server/internal/store/") {
			return nil
		}
		f, perr := parser.ParseFile(token.NewFileSet(), p, nil, 0)
		if perr != nil {
			return perr
		}
		scanned++
		ast.Inspect(f, func(n ast.Node) bool {
			if sel, ok := n.(*ast.SelectorExpr); ok && (sel.Sel.Name == "FinishItem" || sel.Sel.Name == "SetItemState") {
				direct = append(direct, rel+": "+sel.Sel.Name) // 호출이든 메서드 값이든, 인자가 무엇이든
			}
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			if sel, ok := call.Fun.(*ast.SelectorExpr); ok && (sel.Sel.Name == "CloseItem" || sel.Sel.Name == "FinishItemAs") {
				declared = append(declared, rel+": "+sel.Sel.Name)
			}
			return true
		})
		return nil
	})
	if werr != nil {
		t.Fatal(werr)
	}
	if scanned < 50 {
		t.Fatalf("훑은 파일이 %d 개뿐이다 - 좌표가 틀렸다", scanned)
	}
	want := []string{"server/internal/service/finish.go: FinishItemAs", "server/internal/service/human_act.go: CloseItem",
		"server/internal/service/recover.go: CloseItem"} // 화면 폐기(DropItem)
	if len(direct) != 0 || fmt.Sprint(declared) != fmt.Sprint(want) {
		t.Fatalf("직접 입구로 닫는 운영 호출 = %q (원하는 것 0), 입구를 싣는 호출 = %q (원하는 것 %q)", direct, declared, want)
	}
}
