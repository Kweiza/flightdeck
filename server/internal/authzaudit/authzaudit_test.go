package authzaudit

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestFirstIsGuardRequiresTheRefusalToReturn 은 고침 2 의 항목 8 이다: 첫 문장이 인가를 부르기만 하고 그 거절을 버리면(판정 결과를
// `_` 로 버린다 · 조건이 뒤집혔다 · 거절 분기가 return 하지 않는다 · return 이 거절을 안 나른다) 「인가가 앞선다」 가 아니다.
func TestFirstIsGuardRequiresTheRefusalToReturn(t *testing.T) {
	cases := map[string]struct {
		body string
		want bool
	}{
		"거절을 나르며 끝난다":        {"if err := s.guard(id); err != nil {\n\t\treturn err\n\t}\n\treturn nil", true},
		"여러 값 중 하나로 나른다":     {"if err := s.guard(id); err != nil {\n\t\treturn fmt.Errorf(\"x: %w\", err)\n\t}\n\treturn nil", true},
		"nil 이 왼쪽이어도 같다":     {"if err := s.guard(id); nil != err {\n\t\treturn err\n\t}\n\treturn nil", true},
		"판정을 버린다":            {"if _ = s.guard(id); true {\n\t\treturn nil\n\t}\n\treturn nil", false},
		"조건이 뒤집혔다":           {"if err := s.guard(id); err == nil {\n\t\treturn err\n\t}\n\treturn nil", false},
		"거절 분기가 끝나지 않는다":     {"if err := s.guard(id); err != nil {\n\t\t_ = err\n\t}\n\treturn nil", false},
		"거절 분기가 거절을 안 나른다":   {"if err := s.guard(id); err != nil {\n\t\treturn nil\n\t}\n\treturn nil", false},
		"다른 값을 잰다":           {"if err := s.guard(id); id != \"\" {\n\t\treturn err\n\t}\n\treturn nil", false},
		"인가가 아닌 것을 부른다":      {"if err := s.other(id); err != nil {\n\t\treturn err\n\t}\n\treturn nil", false},
		"else 로 거절 뒤를 이어 간다": {"if err := s.guard(id); err != nil {\n\t\treturn err\n\t} else {\n\t\t_ = err\n\t}\n\treturn nil", false},
	}
	for name, c := range cases {
		dir := t.TempDir()
		src := "package p\n\nimport \"fmt\"\n\nvar _ = fmt.Errorf\n\ntype Service struct{}\n\n" +
			"func (s *Service) guard(id string) error { return nil }\nfunc (s *Service) other(id string) error { return nil }\n\n" +
			"func (s *Service) Write(id string) error {\n\t" + c.body + "\n}\n"
		if err := os.WriteFile(filepath.Join(dir, "p.go"), []byte(src), 0o600); err != nil {
			t.Fatal(err)
		}
		g, err := Load(&Store{Writes: map[string]*StoreMethod{}}, Options{Dir: dir, Recv: "Service", Guards: []string{"guard"}})
		if err != nil {
			t.Fatalf("%s: %v\n%s", name, err, src)
		}
		if got := g.Funcs["s.Write"].FirstIsGuard; got != c.want {
			t.Errorf("%s: FirstIsGuard=%v, %v 여야 한다\n%s", name, got, c.want, src)
		}
	}
}

// storeFixture 는 store 꾸러미 소스 하나(와 빈 model 꾸러미)를 품은 뿌리다.
func storeFixture(t *testing.T, src string) string {
	t.Helper()
	root := t.TempDir()
	for dir, body := range map[string]string{
		filepath.Join("internal", "store"): "package store\n\n" + src,
		filepath.Join("internal", "model"): "package model\n\ntype Project struct{ ID string }\n",
	} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, dir, "x.go"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

// storeHead 는 시험 store 꾸러미의 뼈대다(Tx · Store · Actor · RequireActor).
const storeHead = `import "context"

type Actor struct{}
type Store struct{}
type Tx struct{}

func (t *Tx) RequireActor(a Actor, at int) (int, error) { return 0, nil }
func (t *Tx) exec(q string) error                       { return nil }
func (s *Store) Tx(ctx context.Context, f func(t *Tx) error) error { return f(&Tx{}) }

var _ = context.Background
`

func nukeSQL(lit string) bool { return strings.Contains(lit, `DELETE FROM fd."project"`) }

// TestLoadStoreMatchingReadsConstantsAndConcatenation 은 SQL 씨앗이 글자만이 아니라 꾸러미 글 상수 참조 · 이어 붙이기 · 따옴표를 푼 글로도
// 잡히는지 본다 - 새 쓰기의 SQL 을 상수로 빼거나 조각으로 나누면 감사 밖으로 나가면 안 된다.
func TestLoadStoreMatchingReadsConstantsAndConcatenation(t *testing.T) {
	root := storeFixture(t, storeHead+`
const nukeQ = "DELETE FROM fd.\"project\" WHERE id = ?"
const head = "DELETE FROM fd."
const tail = "\"project\" WHERE id = ?"

func (t *Tx) nuke(id string) error { return t.exec(nukeQ) }

// ByConst 는 상수 참조로 닿는다.
func (s *Store) ByConst(ctx context.Context, id string) error {
	return s.Tx(ctx, func(t *Tx) error { return t.nuke(id) })
}

// ByConcat 는 이어 붙이기로 닿는다.
func (s *Store) ByConcat(ctx context.Context, id string) error {
	return s.Tx(ctx, func(t *Tx) error { return t.exec(head + tail) })
}

// Other 는 닿지 않는다.
func (s *Store) Other(ctx context.Context) error {
	return s.Tx(ctx, func(t *Tx) error { return t.exec("DELETE FROM fd.project_x WHERE id = ?") })
}
`)
	st, err := LoadStoreMatching(root, nukeSQL)
	if err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]bool{"ByConst": true, "ByConcat": true, "Other": false} {
		if got := st.Writes[name] != nil; got != want {
			t.Errorf("%s 가 씨앗에 닿는가 = %v, %v 여야 한다", name, got, want)
		}
	}
}

// TestTxFirstRequiresActorRefusesLookalikes 는 store 쪽 판정(TxFirstRequiresActor)의 표다: 그 쓰기에 닿는 일이 모두 Tx 의 첫 일인 주체
// 판정 뒤에 있어야 하고, 별도 Tx · 다른 분기 · 판정 앞 쓰기 · 결과 버리기 · 다른 Actor · *Tx 메서드 · Actor 인자 없음은 빨갛다.
func TestTxFirstRequiresActorRefusesLookalikes(t *testing.T) {
	const del = `t.exec("DELETE FROM fd.\"project\" WHERE id = ?")`
	for name, c := range map[string]struct {
		decl string
		ok   bool
	}{
		"판정 뒤 같은 Tx":        {"func (s *Store) W(ctx context.Context, id string, by Actor) error {\n\treturn s.Tx(ctx, func(t *Tx) error {\n\t\tat := 1\n\t\tif _, err := t.RequireActor(by, at); err != nil {\n\t\t\treturn err\n\t\t}\n\t\treturn " + del + "\n\t})\n}", true},
		"대입 뒤 거절":           {"func (s *Store) W(ctx context.Context, id string, by Actor) error {\n\treturn s.Tx(ctx, func(t *Tx) error {\n\t\tnow, err := t.RequireActor(by, 1)\n\t\tif err != nil {\n\t\t\treturn err\n\t\t}\n\t\t_ = now\n\t\treturn " + del + "\n\t})\n}", true},
		"별도 Tx":             {"func (s *Store) W(ctx context.Context, id string, by Actor) error {\n\tif err := s.Tx(ctx, func(t *Tx) error {\n\t\t_, err := t.RequireActor(by, 1)\n\t\tif err != nil {\n\t\t\treturn err\n\t\t}\n\t\treturn nil\n\t}); err != nil {\n\t\treturn err\n\t}\n\treturn s.Tx(ctx, func(t *Tx) error { return " + del + " })\n}", false},
		"다른 분기의 판정":         {"func (s *Store) W(ctx context.Context, id string, by Actor) error {\n\treturn s.Tx(ctx, func(t *Tx) error {\n\t\tif id == \"x\" {\n\t\t\tif _, err := t.RequireActor(by, 1); err != nil {\n\t\t\t\treturn err\n\t\t\t}\n\t\t}\n\t\treturn " + del + "\n\t})\n}", false},
		"판정 앞 쓰기":           {"func (s *Store) W(ctx context.Context, id string, by Actor) error {\n\treturn s.Tx(ctx, func(t *Tx) error {\n\t\t_ = " + del + "\n\t\tif _, err := t.RequireActor(by, 1); err != nil {\n\t\t\treturn err\n\t\t}\n\t\treturn nil\n\t})\n}", false},
		"Tx 를 안 쓰는 판정 앞 쓰기": {"func nuke() error { return (&Tx{}).exec(\"DELETE FROM fd.\\\"project\\\" WHERE id = ?\") }\n\nfunc (s *Store) W(ctx context.Context, id string, by Actor) error {\n\treturn s.Tx(ctx, func(t *Tx) error {\n\t\t_ = nuke()\n\t\tif _, err := t.RequireActor(by, 1); err != nil {\n\t\t\treturn err\n\t\t}\n\t\treturn " + del + "\n\t})\n}", false},
		"결과 버리기":            {"func (s *Store) W(ctx context.Context, id string, by Actor) error {\n\treturn s.Tx(ctx, func(t *Tx) error {\n\t\t_, _ = t.RequireActor(by, 1)\n\t\treturn " + del + "\n\t})\n}", false},
		"거절을 안 나른다":         {"func (s *Store) W(ctx context.Context, id string, by Actor) error {\n\treturn s.Tx(ctx, func(t *Tx) error {\n\t\tif _, err := t.RequireActor(by, 1); err != nil {\n\t\t\treturn nil\n\t\t}\n\t\treturn " + del + "\n\t})\n}", false},
		"다른 Actor":          {"func (s *Store) W(ctx context.Context, id string, by Actor) error {\n\treturn s.Tx(ctx, func(t *Tx) error {\n\t\tif _, err := t.RequireActor(Actor{}, 1); err != nil {\n\t\t\treturn err\n\t\t}\n\t\treturn " + del + "\n\t})\n}", false},
		"Tx 메서드":            {"func (t *Tx) W(id string, by Actor) error {\n\tif _, err := t.RequireActor(by, 1); err != nil {\n\t\treturn err\n\t}\n\treturn " + del + "\n}", false},
		"Actor 인자 없음":       {"func (s *Store) W(ctx context.Context, id string) error {\n\treturn s.Tx(ctx, func(t *Tx) error { return " + del + " })\n}", false},
	} {
		root := storeFixture(t, storeHead+"\n"+c.decl+"\n")
		st, err := LoadStoreMatching(root, nukeSQL)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if st.Writes["W"] == nil {
			t.Fatalf("%s: W 가 씨앗에 안 닿는다\n%s", name, c.decl)
		}
		bad := st.TxFirstRequiresActor("W")
		if got := len(bad) == 0; got != c.ok {
			t.Errorf("%s: 통과 = %v, %v 여야 한다 %v\n%s", name, got, c.ok, bad, c.decl)
		}
	}
}

// TestFirstIsCallGuardMatchesTheCallText 는 FirstIsCallGuard 가 그 호출 글의 첫 문장 판정만 인정하는지 본다.
func TestFirstIsCallGuardMatchesTheCallText(t *testing.T) {
	const want = "auth.RequireProjectAdmin(principalOf(ctx))"
	for name, c := range map[string]struct {
		body string
		ok   bool
	}{
		"첫 문장 판정":   {"if err := auth.RequireProjectAdmin(principalOf(ctx)); err != nil {\n\t\treturn err\n\t}\n\treturn nil", true},
		"다른 주체":     {"if err := auth.RequireProjectAdmin(auth.Principal{}); err != nil {\n\t\treturn err\n\t}\n\treturn nil", false},
		"넓은 판정":     {"if err := auth.RequireAdmin(principalOf(ctx)); err != nil {\n\t\treturn err\n\t}\n\treturn nil", false},
		"둘째 문장":     {"_ = ctx\n\tif err := auth.RequireProjectAdmin(principalOf(ctx)); err != nil {\n\t\treturn err\n\t}\n\treturn nil", false},
		"결과를 안 나른다": {"if err := auth.RequireProjectAdmin(principalOf(ctx)); err != nil {\n\t\treturn nil\n\t}\n\treturn nil", false},
	} {
		src := "package p\n\nfunc W(ctx context.Context) error {\n\t" + c.body + "\n}\n"
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, "p.go", src, 0)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if got := FirstIsCallGuard(fset, f.Decls[0].(*ast.FuncDecl), want); got != c.ok {
			t.Errorf("%s: FirstIsCallGuard = %v, %v 여야 한다\n%s", name, got, c.ok, src)
		}
	}
}
