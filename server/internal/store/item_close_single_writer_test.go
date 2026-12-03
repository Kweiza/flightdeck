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

// 항목을 닫는(done · dropped) UPDATE 는 SetItemState 의 종료 갈래 **하나**이고, 그 문장에 직전 상태 술어(open|claimed)가 있다. 닫힘
// 전이를 판정하는 쪽(finish · 웹 폐기 · 다음 커밋의 마지막 자식 판정)이 그 하나를 믿는다 - 술어 없는 다른 종료 쓰기가 생기면 이미 닫힌
// 항목의 첫 종료 사유 · 시각이 덮이고 전이가 두 번 선다. 개수는 소스에서 찾는다(손으로 쓴 표 없음): 살아 있는 .go 의 문자열 리터럴과
// .sql 문장을 하나씩 보고, SET 이 closed_at 을 NULL 아닌 값으로 쓰거나 state 를 'done' · 'dropped' 로 쓰는 것을 센다.

var (
	itemUpdateStmtRe = regexp.MustCompile(`(?is)UPDATE\s+item\s+SET\s+(.*?)\s+WHERE\s+(.*)`)
	closedAtSetRe    = regexp.MustCompile(`(?i)\bclosed_at\s*=\s*(\S+)`)
	stateClosedSetRe = regexp.MustCompile(`(?i)\bstate\s*=\s*'(done|dropped)'`)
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
	var closers, unguarded []string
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
				if !closing {
					continue
				}
				closers = append(closers, rels)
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
		t.Fatalf("항목을 닫는 UPDATE = %q (기대: store/item.go 의 SetItemState 하나), 직전 상태 술어 없음 = %q", closers, unguarded)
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
