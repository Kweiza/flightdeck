package attach

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// 정한 결정: 다시 할지(R) · 고친 뒤 같은 경로로 올리는 명령을 보일지(C - 다시 하지 않는 사유만). 판단 기준: 파일은 그대로 두고 같은
// 입력으로 다시 해 볼 만한가 - 일시 사정 · 이 기기 · 서버 쪽 사정은 R, 파일 · 자리 · 그 쓰기의 성질은 아니다. 표 nextOf 의 한 줄을
// 바꾸면 여기서 빨갛다.
const (
	fix  = 0 // 고칠 길만(옮기거나 사본을 떠야 해 경로가 바뀐다)
	fixC = 1 // 고칠 길 + 고친 뒤 같은 경로 명령
	rt   = 2 // 다시 한다
)

var wantNext = map[string]int{
	ReasonNotAbsolute: fix, ReasonOutside: fixC, ReasonRepo: fix, ReasonNoSession: fix, ReasonOtherSession: fix,
	ReasonScratchUnproven: fix, ReasonSymlink: fix, ReasonNotRegular: fix, ReasonHardLink: fix, ReasonMissing: fixC,
	ReasonUnreadable: fixC, ReasonNoRealPath: fixC, ReasonHidden: fix, ReasonSecret: fix, ReasonSecretContent: fix,
	ReasonExtension: fix, ReasonIgnored: fix, ReasonIgnoreUnsure: fixC, ReasonEmpty: fixC, ReasonOS: fix,
	ReasonOverCount: fixC, ReasonHandWritten: fix,
	ReasonChanged: rt, ReasonTimeout: rt, ReasonNoCopy: rt, ReasonCopyBudget: rt, ReasonUnreachable: rt, ReasonBusy: rt,
	ReasonRateLimited: rt, ReasonServerOff: rt, ReasonOldServer: rt, ReasonAuth: rt, ReasonAccountOnly: rt,
	ReasonQuota: rt, ReasonRefused: rt,
	"서버 오류 500": rt, "서버 오류 503": rt, "서버 오류 599": rt,
	"서버 오류 400": fixC, "서버 오류 413": fixC, "서버 오류 422": fixC,
	"상한 초과(그림 20 MiB)": fix, "상한 초과(가장 큰 종류 7 바이트)": fix,
}

// reasonConsts 는 이 패키지 소스의 `Reason…` 문자열 상수 값 전부다(시험 파일 제외) - 표 밖에서 새 사유가 생기면 잡으려고 소스에서 직접 센다.
// 이름 판정 사유(ReasonHidden · ReasonSecret)는 attachname 이 정본이라 여기서는 `attachname.같은이름` 으로 잇는다 - 그 값은 그 꾸러미
// 소스의 글자에서 센다.
func reasonConsts(t *testing.T) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, dir := range []string{".", filepath.Join("..", "attachname")} {
		reasonConstsIn(t, dir, out)
	}
	return out
}

func reasonConstsIn(t *testing.T, dir string, out map[string]string) {
	t.Helper()
	fset := token.NewFileSet()
	ents, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range ents {
		if !strings.HasSuffix(e.Name(), ".go") || strings.HasSuffix(e.Name(), "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, filepath.Join(dir, e.Name()), nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range f.Decls {
			g, ok := d.(*ast.GenDecl)
			if !ok || g.Tok != token.CONST {
				continue
			}
			for _, sp := range g.Specs {
				vs := sp.(*ast.ValueSpec)
				for i, n := range vs.Names {
					if !strings.HasPrefix(n.Name, "Reason") {
						continue
					}
					if i >= len(vs.Values) {
						t.Errorf("%s 에 값이 없다(iota 꼴) - 소스에서 셀 수 없다", n.Name)
						continue
					}
					if sel, ok := vs.Values[i].(*ast.SelectorExpr); ok && sel.Sel.Name == n.Name {
						if x, ok := sel.X.(*ast.Ident); ok && x.Name == "attachname" {
							continue // 정본(attachname 소스)에서 센다
						}
					}
					lit, ok := vs.Values[i].(*ast.BasicLit)
					if !ok || lit.Kind != token.STRING {
						t.Errorf("%s 의 값이 문자열 글자가 아니다 - 소스에서 셀 수 없다(표 시험이 그 사유를 놓친다)", n.Name)
						continue
					}
					v, _ := strconv.Unquote(lit.Value)
					out[n.Name] = v
				}
			}
		}
	}
}

// TestNextTableCoversEveryReason 은 사유 상수 집합 = 다음 할 일 표(nextOf)의 키 집합 = 시험의 결정 표(고정 꼴)인지 잰다. 새 사유가 표 없이
// 생기거나, 표에 상수 아닌 글이 끼면 빨갛다.
func TestNextTableCoversEveryReason(t *testing.T) {
	consts := reasonConsts(t)
	vals := map[string]bool{}
	for name, v := range consts {
		vals[v] = true
		if _, ok := nextOf[v]; !ok {
			t.Errorf("%s(%q) 가 다음 할 일 표에 없다", name, v)
		}
		if _, ok := wantNext[v]; !ok {
			t.Errorf("%s(%q) 의 결정이 시험 표에 없다", name, v)
		}
	}
	for v := range nextOf {
		if !vals[v] {
			t.Errorf("표의 %q 가 사유 상수가 아니다", v)
		}
	}
	if got := Reasons(); len(got) != len(nextOf) || !sort.StringsAreSorted(got) {
		t.Fatalf("Reasons() = %d 개(정렬 %v), 표 %d 개", len(got), sort.StringsAreSorted(got), len(nextOf))
	}
}

// TestNextDecisions 는 사유마다 다시 할지 · 고친 뒤 명령이 정한 대로인지 잰다: 다시 하지 않는 사유는 고칠 길이 늘 있고, 다시 할 사유는
// ThenCmd 를 쓰지 않으며(Retry 가 이미 명령을 낸다), 비밀 꼴 내용은 「옮겨라」가 아니다(옮겨도 같은 내용).
func TestNextDecisions(t *testing.T) {
	for r, want := range wantNext {
		n, ok := NextOf(r)
		if !ok || !KnownReason(r) {
			t.Errorf("%q 가 표에 없다", r)
			continue
		}
		got := fix
		switch {
		case n.Retry:
			got = rt
		case n.ThenCmd:
			got = fixC
		}
		if got != want || Retryable(r) != (want == rt) || n.Cmd() != (want != fix) {
			t.Errorf("%q: %+v(Retryable=%v Cmd=%v), 정한 값 %d", r, n, Retryable(r), n.Cmd(), want)
		}
		if !n.Retry && n.Fix == "" {
			t.Errorf("%q: 다시 하지 않는데 고칠 길이 없다", r)
		}
		if n.Retry && n.ThenCmd {
			t.Errorf("%q: 다시 할 사유에 ThenCmd 가 섰다", r)
		}
	}
	if n, _ := NextOf("서버 오류 413"); !strings.Contains(n.Fix, "프록시") {
		t.Errorf("413 의 고칠 길이 프록시 본문 상한을 말하지 않는다: %q", n.Fix)
	}
	if n, _ := NextOf(ReasonSecretContent); strings.Contains(n.Fix, "옮긴 뒤") {
		t.Errorf("비밀 꼴 내용의 고칠 길이 옮기기다: %q", n.Fix)
	}
	for _, r := range []string{"", "모르는 사유", "서버 오류 5000", "상한 초과(그림)"} {
		if n, ok := NextOf(r); ok || n != (Next{}) || Retryable(r) {
			t.Errorf("표 밖 %q 가 %+v(ok=%v) 로 읽힌다", r, n, ok)
		}
	}
}

// TestFixLinesGroups 는 같은 다음 할 일의 사유가 한 줄로 모이고(겹친 사유는 한 번), 글이 없는 사유는 줄이 없으며, 다시 할 사유의 앞일은
// 「다시 하기 전」 머리를 다는지 잰다.
func TestFixLinesGroups(t *testing.T) {
	var f FixLines
	for _, r := range []string{ReasonSymlink, ReasonHardLink, ReasonSymlink, ReasonMissing, ReasonTimeout, ReasonAuth} {
		f.Add(r)
	}
	got := f.Lines("  ")
	want := []string{
		"  고칠 길(" + ReasonSymlink + " · " + ReasonHardLink + "): " + fixPlace,
		"  고칠 길(" + ReasonMissing + "): " + nextOf[ReasonMissing].Fix,
		"  다시 하기 전(" + ReasonAuth + "): " + nextOf[ReasonAuth].Fix,
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("줄:\n%s\n바란 것:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	var zero FixLines
	if zero.Lines("") != nil {
		t.Fatal("빈 FixLines 가 줄을 낸다")
	}
}
