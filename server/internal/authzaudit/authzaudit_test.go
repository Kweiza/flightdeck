package authzaudit

import (
	"os"
	"path/filepath"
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
