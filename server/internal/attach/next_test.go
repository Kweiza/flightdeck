package attach

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// wantRetry 는 사유마다 정한 「다시 할지」다(설계 결정 - 표 nextOf 의 한 줄을 바꾸면 여기서 빨갛다). 판단 기준: 파일은 그대로 두고 같은
// 입력으로 다시 해 볼 만한가 - 일시 사정 · 이 기기 · 서버 쪽 사정은 참, 파일 · 자리 · 그 쓰기의 성질은 거짓.
var wantRetry = map[string]bool{
	ReasonNotAbsolute: false, ReasonOutside: false, ReasonRepo: false, ReasonNoSession: false, ReasonOtherSession: false,
	ReasonScratchUnproven: false, ReasonSymlink: false, ReasonNotRegular: false, ReasonHardLink: false, ReasonMissing: false,
	ReasonUnreadable: false, ReasonNoRealPath: false, ReasonHidden: false, ReasonSecret: false, ReasonSecretContent: false,
	ReasonExtension: false, ReasonIgnored: false, ReasonIgnoreUnsure: false, ReasonEmpty: false, ReasonOS: false,
	ReasonOverCount: false, ReasonHandWritten: false,
	ReasonChanged: true, ReasonTimeout: true, ReasonNoCopy: true, ReasonCopyBudget: true, ReasonUnreachable: true, ReasonBusy: true,
	ReasonRateLimited: true, ReasonServerOff: true, ReasonOldServer: true, ReasonAuth: true, ReasonAccountOnly: true,
	ReasonQuota: true, ReasonRefused: true,
	"서버 오류 500": true, "서버 오류 503": true, "서버 오류 599": true,
	"서버 오류 400": false, "서버 오류 413": false, "서버 오류 422": false,
	"상한 초과(그림 20 MiB)": false, "상한 초과(가장 큰 종류 7 바이트)": false,
}

// reasonConsts 는 이 패키지 소스의 `Reason…` 문자열 상수 값 전부다(시험 파일 제외) - 표 밖에서 새 사유가 생기면 잡으려고 소스에서 직접 센다.
func reasonConsts(t *testing.T) map[string]string {
	t.Helper()
	fset := token.NewFileSet()
	ents, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, e := range ents {
		if !strings.HasSuffix(e.Name(), ".go") || strings.HasSuffix(e.Name(), "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, e.Name(), nil, 0)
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
					if !strings.HasPrefix(n.Name, "Reason") || i >= len(vs.Values) {
						continue
					}
					lit, ok := vs.Values[i].(*ast.BasicLit)
					if !ok || lit.Kind != token.STRING {
						continue
					}
					v, _ := strconv.Unquote(lit.Value)
					out[n.Name] = v
				}
			}
		}
	}
	return out
}

// TestNextTableCoversEveryReason 은 사유 상수 집합 = 다음 할 일 표(nextOf)의 키 집합 = 시험의 결정 표(고정 꼴)인지 잰다. 새 사유가 표 없이
// 생기거나, 표에 상수 아닌 글이 끼면 빨갛다.
func TestNextTableCoversEveryReason(t *testing.T) {
	consts := reasonConsts(t)
	if len(consts) < 35 {
		t.Fatalf("사유 상수를 %d 개만 찾았다 - 재는 쪽이 자리를 잃었다", len(consts))
	}
	vals := map[string]bool{}
	for name, v := range consts {
		vals[v] = true
		if _, ok := nextOf[v]; !ok {
			t.Errorf("%s(%q) 가 다음 할 일 표에 없다", name, v)
		}
		if _, ok := wantRetry[v]; !ok {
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

// TestNextDecisions 는 사유마다 다시 할지 · 고칠 길이 정한 대로인지 잰다: 다시 하지 않는 사유는 고칠 길이 늘 있고, 비밀 꼴 내용은 「옮겨라」가
// 아니다(옮겨도 같은 내용).
func TestNextDecisions(t *testing.T) {
	for r, want := range wantRetry {
		n, ok := NextOf(r)
		if !ok || !KnownReason(r) {
			t.Errorf("%q 가 표에 없다", r)
			continue
		}
		if n.Retry != want || Retryable(r) != want {
			t.Errorf("%q: Retry=%v Retryable=%v, 정한 값 %v", r, n.Retry, Retryable(r), want)
		}
		if !n.Retry && n.Fix == "" {
			t.Errorf("%q: 다시 하지 않는데 고칠 길이 없다", r)
		}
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
