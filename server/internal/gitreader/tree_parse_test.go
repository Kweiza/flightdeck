package gitreader

import (
	"context"
	"errors"
	"math/rand"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
)

// 나무 사실의 순수 함수 표 시험이다. 표가 실물 git 과 같은지는 tree_test.go 가 진짜 저장소로 보증한다.

func TestCheckOIDShape(t *testing.T) {
	sha1 := strings.Repeat("a", 40)
	sha256 := strings.Repeat("0", 64)
	for _, ok := range []string{sha1, sha256, "0123456789abcdef0123456789abcdef01234567"} {
		if err := checkOIDShape(ok); err != nil {
			t.Errorf("%q 를 거절했다: %v", ok, err)
		}
	}
	for _, bad := range []string{"", "abc1234", strings.Repeat("a", 39), strings.Repeat("a", 41), strings.Repeat("a", 63),
		strings.Repeat("a", 65), strings.ToUpper(sha1), "main", "refs/heads/main", strings.Repeat("g", 40), "-" + sha1[1:]} {
		if err := checkOIDShape(bad); err == nil {
			t.Errorf("%q 를 받았다 - 전체 소문자 OID 만 받아야 한다", bad)
		}
	}
}

func TestValidBranchName(t *testing.T) {
	for _, ok := range []string{"main", "feat/x", "mu-board-subproject-drift", "한글", "a.b", "v1.2"} {
		if err := validBranchName(ok); err != nil {
			t.Errorf("%q 를 거절했다: %v", ok, err)
		}
	}
	for _, bad := range []string{"", "-x", "/a", "a/", "a//b", "a..b", "a.", ".a", "a/.b", "a.lock", "a/b.lock", "@", "a@{1}",
		"a b", "a~1", "a^", "a:b", "a?", "a*", "a[", `a\b`, "a\x00b", "a\nb", "a\x7f", "a\xffb", strings.Repeat("a", 1025)} {
		if err := validBranchName(bad); err == nil {
			t.Errorf("%q 를 받았다", bad)
		}
	}
}

func TestTreePathOK(t *testing.T) {
	for _, ok := range []string{"a", "a/b", "-x", ":(top)x", "a/*", "a b/c", " lead", "trail ", "한글/경로", "a\\b",
		strings.Repeat("a", judge.SubprojectMaxPathBytes)} {
		if !treePathOK(ok) {
			t.Errorf("%q 를 거절했다 - 리더는 글자 그대로 묻는다", ok)
		}
	}
	for _, bad := range []string{"", "/abs", "a/", "a//b", ".", "./a", "a/./b", "..", "a/../b", "a\nb", "a\x00b", "a\tb",
		"a\xffb", strings.Repeat("a", judge.SubprojectMaxPathBytes+1)} {
		if treePathOK(bad) {
			t.Errorf("%q 를 받았다 - 키를 빼 미확인으로 둬야 한다", bad)
		}
	}
}

// judge.CanonicalScope 를 지난 경로는 늘 treePathOK 도 지난다 - 저장된 정의의 경로를 리더가 거절하면 그 정의는 영원히 미확인이다.
// 경로를 만드는 글자에 거절 쪽 글자(제어 · 깨진 UTF-8 · `.` · `..` · 빈 성분 · 역슬래시 · 글롭)를 섞어 무작위로 잰다.
func TestCanonicalScopePathsPassTheTreeGuard(t *testing.T) {
	alphabet := []string{"a", "b", "/", ".", "..", " ", "\t", "\n", "\x00", "\xff", "*", "-", ":", "(", "한", "\\", "C:", "x"}
	rng := rand.New(rand.NewSource(7))
	accepted := 0
	for i := 0; i < 20000; i++ {
		var sb strings.Builder
		for n := rng.Intn(12) + 1; n > 0; n-- {
			sb.WriteString(alphabet[rng.Intn(len(alphabet))])
		}
		scope, err := judge.CanonicalScope([]string{sb.String()})
		if err != nil {
			continue
		}
		accepted++
		for _, p := range scope {
			if !treePathOK(p) {
				t.Fatalf("CanonicalScope 가 받은 %q(원문 %q)를 treePathOK 가 거절한다", p, sb.String())
			}
		}
	}
	// 긴 경로 경계: CanonicalScope 의 상한과 같은 바이트.
	long := strings.Repeat("a/", judge.SubprojectMaxPathBytes/2-1) + "zz"
	if scope, err := judge.CanonicalScope([]string{long}); err != nil || !treePathOK(scope[0]) {
		t.Fatalf("상한 길이 경로(%d 바이트): CanonicalScope %v · treePathOK 가 갈린다", len(long), err)
	}
	if accepted < 100 {
		t.Fatalf("전제가 깨졌다 - CanonicalScope 를 지난 무작위 경로가 %d 개뿐이다", accepted)
	}
}

func TestTreeQuerySortsDedupsAndCaps(t *testing.T) {
	got, err := treeQuery([]string{"b", "a", "b", "a/x"})
	if err != nil || !slices.Equal(got, []string{"a", "a/x", "b"}) {
		t.Fatalf("정렬 · 중복 제거: %q %v", got, err)
	}
	many := make([]string, treePathsMax)
	for i := range many {
		many[i] = "p" + strings.Repeat("x", i%7) + string(rune('a'+i%26)) + "/" + strings.Repeat("y", i/26)
	}
	if q, err := treeQuery(many); err != nil || len(q) != treePathsMax {
		t.Fatalf("상한 %d 개 꼭: %d %v", treePathsMax, len(q), err)
	}
	if _, err := treeQuery(append(many, "zzz")); err == nil {
		t.Fatalf("상한을 넘는 %d 개를 받았다", treePathsMax+1)
	}
	// 중복은 상한에 세지 않는다.
	if _, err := treeQuery(append(slices.Clone(many), many[0])); err != nil {
		t.Fatalf("중복 하나 때문에 거절했다: %v", err)
	}
}

// 한 층 안에 조상 · 자손이 같이 들지 않는다(ls-tree 가 조상의 행을 안 낸다).
func TestAncestryLayersNeverMixAncestorAndDescendant(t *testing.T) {
	in := []string{"a/b", "a/b/c", "a/b/c/d", "a/bc", "x/y", "x/y/z", "q/r"}
	got := ancestryLayers(in)
	want := [][]string{{"a/b", "a/bc", "x/y", "q/r"}, {"a/b/c", "x/y/z"}, {"a/b/c/d"}}
	if len(got) != len(want) {
		t.Fatalf("층 %q, 기대 %q", got, want)
	}
	for i := range want {
		if !slices.Equal(got[i], want[i]) {
			t.Fatalf("층 %d: %q, 기대 %q", i, got[i], want[i])
		}
	}
	var all []string
	for _, layer := range got {
		for i, p := range layer {
			for _, q := range layer[i+1:] {
				if strings.HasPrefix(q, p+"/") || strings.HasPrefix(p, q+"/") {
					t.Fatalf("한 층에 %q 와 %q 가 같이 들었다", p, q)
				}
			}
		}
		all = append(all, layer...)
	}
	slices.Sort(all)
	sorted := slices.Sorted(slices.Values(in))
	if !slices.Equal(all, sorted) {
		t.Fatalf("층을 합치면 입력과 같아야 한다: %q", all)
	}
}

func TestArgvChunksStayUnderTheLimit(t *testing.T) {
	paths := []string{strings.Repeat("a", 10), strings.Repeat("b", 10), strings.Repeat("c", 10), strings.Repeat("d", 30)}
	got := argvChunks(paths, 22)
	want := [][]string{{paths[0], paths[1]}, {paths[2]}, {paths[3]}} // 넷째는 혼자 상한을 넘어도 제 묶음에 든다
	if len(got) != len(want) {
		t.Fatalf("묶음 %q", got)
	}
	for i := range want {
		if !slices.Equal(got[i], want[i]) {
			t.Fatalf("묶음 %d: %q, 기대 %q", i, got[i], want[i])
		}
	}
	if argvChunks(nil, 10) != nil {
		t.Fatal("빈 입력이 빈 묶음을 냈다")
	}
}

func TestParseLsTreeZ(t *testing.T) {
	sha := strings.Repeat("a", 40)
	out := "040000 tree " + sha + "\tweb\x00160000 commit " + sha + "\tsub\x00100644 blob " + sha + "\tna\tme\x00"
	got, err := parseLsTreeZ([]byte(out))
	if err != nil || len(got) != 3 || got[1].Type != "commit" || got[2].Name != "na\tme" {
		t.Fatalf("레코드 %+v %v", got, err)
	}
	if got, err := parseLsTreeZ(nil); err != nil || len(got) != 0 {
		t.Fatalf("빈 출력(빈 나무): %+v %v", got, err)
	}
	for _, bad := range []string{
		"100644 blob " + sha + "\tx",            // NUL 로 안 끝난다(잘렸다)
		"100644 blob " + sha + " x\x00",         // TAB 이 없다
		"100644 " + sha + "\tx\x00",             // 필드 둘
		"100644 blob " + sha + "\t\x00",         // 빈 이름
		"100644 link " + sha + "\tx\x00",        // 모르는 종류
		"\x00100644 blob " + sha + "\tx\x00",    // 앞에 빈 토큰
		"100644 blob " + sha + "\tx\x00\x00",    // 빈 토큰이 가운데
		"100644  blob " + sha + "\tx\x00",       // 공백 둘
		"100644 blob " + sha + " extra\tx\x00",  // 필드 넷
		"100644 blob " + sha + "\tx\x00garbage", // 꼬리
	} {
		if _, err := parseLsTreeZ([]byte(bad)); err == nil {
			t.Errorf("꼴이 아닌 출력 %q 를 받았다", bad)
		}
	}
}

func TestTopNamesMarksGitlinksAndLossyNames(t *testing.T) {
	got := topNames([]lsTreeEntry{{Type: "tree", Name: "web"}, {Type: "commit", Name: "vendor"}, {Type: "blob", Name: "a\xffb"}})
	want := []model.TreeName{{Name: "web"}, {Name: "vendor", Gitlink: true}, {Name: "a�b", Lossy: true}}
	if !slices.Equal(got, want) {
		t.Fatalf("%+v, 기대 %+v", got, want)
	}
	// 진짜 U+FFFD 가 든 이름은 치환이 아니다.
	if got := topNames([]lsTreeEntry{{Type: "blob", Name: "a�b"}}); got[0].Lossy {
		t.Fatal("진짜 U+FFFD 이름을 치환값으로 표시했다")
	}
}

func TestMatchAsked(t *testing.T) {
	got, err := matchAsked([]lsTreeEntry{{Name: "a/b"}}, []string{"a/b", "a/c"})
	if err != nil || !got["a/b"] || got["a/c"] || len(got) != 2 {
		t.Fatalf("나온 것 true · 안 나온 것 false: %v %v", got, err)
	}
	if _, err := matchAsked([]lsTreeEntry{{Name: "a/b/c"}}, []string{"a/b"}); err == nil {
		t.Fatal("묻지 않은 경로가 나왔는데 받았다 - 그 묶음의 안 나옴을 없음으로 읽게 된다")
	}
	if _, err := matchAsked([]lsTreeEntry{{Name: "a/b"}, {Name: "a/b"}}, []string{"a/b"}); err == nil {
		t.Fatal("같은 경로가 두 번 나왔는데 받았다")
	}
	if _, err := matchAsked([]lsTreeEntry{{Name: "A/b"}}, []string{"a/b"}); err == nil {
		t.Fatal("대소문자가 다른 이름을 물은 경로로 맞췄다 - 원바이트로 맞대야 한다")
	}
	if _, err := matchAsked([]lsTreeEntry{{Name: "a/x\xffy"}}, []string{"a/x\uFFFDy"}); err == nil {
		t.Fatal("깨진 바이트 이름을 그 치환값 경로로 맞췄다 - 치환값은 정체성이 아니다")
	}
}

func TestParseRawRenamesZ(t *testing.T) {
	o := func(c byte) string { return strings.Repeat(string(c), 40) }
	head := func(src, dst byte, st string) string {
		return ":100644 100644 " + o(src) + " " + o(dst) + " " + st + "\x00"
	}
	zero := strings.Repeat("0", 40)
	add := func(dst byte) string { return ":000000 100644 " + zero + " " + o(dst) + " A\x00" }
	del := func(src byte) string { return ":100644 000000 " + o(src) + " " + zero + " D\x00" }
	out := del('1') + "gone\x00" +
		head('2', '2', "R100") + "board/a\x00web/board/a\x00" +
		head('3', '4', "R050") + "x\xff\x00y\x00" +
		head('5', '6', "M") + "keep\x00" +
		add('7') + "new\x00" +
		":160000 000000 " + o('8') + " " + zero + " D\x00sub\x00"
	pairs, deleted, err := parseRawRenamesZ([]byte(out))
	if err != nil {
		t.Fatal(err)
	}
	wantPairs := []model.Rename{{From: "board/a", To: "web/board/a"}, {From: "x�", To: "y", Lossy: true, Ambiguous: true}}
	if !slices.Equal(pairs, wantPairs) || !slices.Equal(deleted, []string{"gone", "sub"}) {
		t.Fatalf("쌍 %+v 지움 %q", pairs, deleted)
	}
	if pairs, deleted, err := parseRawRenamesZ(nil); err != nil || pairs == nil || deleted == nil || len(pairs)+len(deleted) != 0 {
		t.Fatalf("빈 출력: %v %v %v - 빈 목록(nil 아님)이어야 한다", pairs, deleted, err)
	}

	// 모호함: 옛 blob 과 같은 blob 의 목적지가 그 쌍 말고도 있으면(추가 · 다른 옮김의 새 경로), 또는 R100 이 아니거나 옛 OID ≠ 새
	// OID 면 그 쌍은 Ambiguous 다.
	for _, c := range []struct {
		name string
		out  string
		want []bool
	}{
		{"같은 내용의 추가가 하나 더", head('a', 'a', "R100") + "old/a\x00x/a\x00" + add('a') + "y/a\x00", []bool{true}},
		{"정확하지 않은 옮김인데 옛 내용 그대로인 추가가 있다", head('a', 'b', "R090") + "old/a\x00x/a\x00" + add('a') + "y/a\x00", []bool{true}},
		{"같은 내용 둘이 각각 옮겨졌다", head('a', 'a', "R100") + "old/a\x00x/a\x00" + head('a', 'a', "R100") + "old2/a\x00y/a\x00",
			[]bool{true, true}},
		{"다른 내용의 추가만 있다", head('a', 'a', "R100") + "old/a\x00x/a\x00" + add('b') + "y/a\x00", []bool{false}},
		{"유사도 옮김 하나도 모호하다(같은 새 내용의 다른 후보를 옛 OID 로 못 센다)", head('a', 'b', "R090") + "old/a\x00x/a\x00", []bool{true}},
		{"유사도 옮김 + 같은 새 내용의 추가", head('a', 'b', "R099") + "old/a\x00x/a\x00" + add('b') + "y/a\x00", []bool{true}},
		// R100 은 같은 내용이 아니다(줄 순서만 바꾼 복사본도 R100) - 옛 OID == 새 OID 일 때만 같은 내용이다.
		{"줄 순서만 바꾼 같은 복사본 둘(R100 · OID 다름)", head('a', 'b', "R100") + "old/a\x00x/a\x00" + add('b') + "y/a\x00", []bool{true}},
		{"R100 인데 OID 가 다르고 옛 내용의 추가가 하나", head('a', 'b', "R100") + "old/a\x00x/a\x00" + add('a') + "y/a\x00", []bool{true}},
		{"OID 가 같아도 R100 이 아니면", head('a', 'a', "R090") + "old/a\x00x/a\x00", []bool{true}},
		{"바뀐 파일의 새 내용이 옛 내용과 같아도 목적지가 아니다", head('a', 'a', "R100") + "old/a\x00x/a\x00" + head('c', 'a', "M") + "keep\x00",
			[]bool{false}},
	} {
		pairs, _, err := parseRawRenamesZ([]byte(c.out))
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		var got []bool
		for _, p := range pairs {
			got = append(got, p.Ambiguous)
		}
		if !slices.Equal(got, c.want) {
			t.Errorf("%s: Ambiguous %v, 기대 %v", c.name, got, c.want)
		}
	}

	for _, bad := range []string{
		del('1') + "gone",                                             // NUL 로 안 끝난다
		del('1'),                                                      // 경로가 없다
		del('1') + "\x00",                                             // 빈 경로
		head('2', '2', "R100") + "a\x00",                              // 옮김의 새 경로가 없다
		head('2', '2', "R100") + "a\x00\x00",                          // 빈 새 경로
		head('2', '2', "R101") + "a\x00b\x00",                         // 점수 밖
		head('2', '2', "Rx") + "a\x00b\x00",                           // 점수 꼴
		head('2', '2', "C100") + "a\x00b\x00",                         // 받지 않는 상태
		head('2', '2', "U") + "a\x00",                                 // 받지 않는 상태
		"D\x00a\x00",                                                  // --raw 머리가 아니다(옛 name-status 꼴)
		":100644 100644 " + o('1') + " D\x00a\x00",                    // 칸이 모자라다
		":10064x 100644 " + o('1') + " " + o('2') + " M\x00a\x00",     // 모드 꼴
		":100644 100644 " + o('1')[:7] + " " + o('2') + " M\x00a\x00", // 짧은 OID
		":100644 100644 " + o('1') + " " + strings.Repeat("2", 64) + " M\x00a\x00", // 길이가 다른 OID
	} {
		if _, _, err := parseRawRenamesZ([]byte(bad)); err == nil {
			t.Errorf("꼴이 아닌 출력 %q 를 받았다", bad)
		}
	}
}

func TestParseGitVersionAndLazyFetchGuard(t *testing.T) {
	for _, c := range []struct {
		out          string
		major, minor int
		ok, guarded  bool
	}{
		{"git version 2.54.0 (Apple Git-157)\n", 2, 54, true, true},
		{"git version 2.45.0", 2, 45, true, true},
		{"git version 2.44.0", 2, 44, true, false}, // 2.44 는 GIT_NO_LAZY_FETCH 를 안 읽는다(상류 v2.45.0 부터)
		{"git version 2.43.7", 2, 43, true, false},
		{"git version 2.44.0.windows.1", 2, 44, true, false},
		{"git version 2.45.2.windows.1", 2, 45, true, true},
		{"git version 3.0.0", 3, 0, true, true},
		{"git version 1.99.0", 1, 99, true, false},
		{"git version", 0, 0, false, false},
		{"git version x.y", 0, 0, false, false},
		{"hub version 2.50", 0, 0, false, false},
		{"", 0, 0, false, false},
	} {
		major, minor, ok := parseGitVersion(c.out)
		if major != c.major || minor != c.minor || ok != c.ok {
			t.Errorf("%q: %d.%d %v", c.out, major, minor, ok)
		}
		if got := lazyFetchGuarded(major, minor, ok); got != c.guarded {
			t.Errorf("%q: 원격 가져오기를 끌 수 있나 %v, 기대 %v", c.out, got, c.guarded)
		}
	}
}

func TestParseRepoLayout(t *testing.T) {
	got, err := parseRepoLayout([]byte(".git\n.git\n.git/objects\nsha256\n"))
	if err != nil || got != (repoLayout{GitDir: ".git", CommonDir: ".git", Objects: ".git/objects", Format: "sha256"}) {
		t.Fatalf("%+v %v", got, err)
	}
	for _, bad := range []string{"", ".git\n.git\n.git/objects\n", ".git\n.git\n.git/objects\nsha1\nextra\n", ".git\n\n.git/objects\nsha1\n",
		".git\n.git\n.git/objects\nmd5\n", ".git\n.git\n.git/objects\n--show-object-format\n"} {
		if _, err := parseRepoLayout([]byte(bad)); err == nil {
			t.Errorf("꼴이 아닌 출력 %q 를 받았다", bad)
		}
	}
}

func TestWithin(t *testing.T) {
	root := filepath.FromSlash("/r/repo")
	for _, in := range []string{"/r/repo", "/r/repo/.git", "/r/repo/.git/objects", "/r/repo/..git"} {
		if !within(root, filepath.FromSlash(in)) {
			t.Errorf("%s 를 밖으로 봤다", in)
		}
	}
	for _, out := range []string{"/r", "/r/repo-x", "/r/repox/.git", "/other", "/r/repo/../x"} {
		if within(root, filepath.Clean(filepath.FromSlash(out))) {
			t.Errorf("%s 를 안으로 봤다", out)
		}
	}
}

func TestParseAlternates(t *testing.T) {
	got, err := parseAlternates([]byte("# 주석\n\n/abs/objects\r\n../rel/objects\n"))
	if err != nil || !slices.Equal(got, []string{"/abs/objects", "../rel/objects"}) {
		t.Fatalf("%q %v", got, err)
	}
	if got, err := parseAlternates(nil); err != nil || got != nil {
		t.Fatalf("빈 파일: %q %v", got, err)
	}
	if _, err := parseAlternates([]byte("\"/quoted\\npath\"\n")); err == nil {
		t.Fatal("인용된 줄을 받았다 - 풀지 않은 글로 담장을 재게 된다")
	}
}

func TestParseBranchTip(t *testing.T) {
	a, b := strings.Repeat("a", 40), strings.Repeat("b", 40)
	rec := func(ref, sym, oid string) string { return ref + "\x00" + sym + "\x00" + oid + "\x00\n" }
	out := rec("refs/heads/main", "", a) + rec("refs/heads/main-x", "", b)
	if oid, found, err := parseBranchTip([]byte(out), "refs/heads/main"); err != nil || !found || oid != a {
		t.Fatalf("정확한 ref: %q %v %v", oid, found, err)
	}
	// 패턴이 맞춘 아래 ref 만 있으면 없음이다(접두로 맞추지 않는다).
	if oid, found, err := parseBranchTip([]byte(rec("refs/heads/a/b", "", b)), "refs/heads/a"); err != nil || found || oid != "" {
		t.Fatalf("아래 ref 만 있을 때: %q %v %v", oid, found, err)
	}
	if _, found, err := parseBranchTip(nil, "refs/heads/main"); err != nil || found {
		t.Fatalf("빈 출력: %v %v", found, err)
	}
	// 심볼릭 ref 는 따라가지 않는다 - 그 ref 의 레코드만. 아래 ref 가 심볼릭이어도 물은 ref 는 읽는다.
	if _, _, err := parseBranchTip([]byte(rec("refs/heads/main", "refs/heads/x", a)), "refs/heads/main"); !errors.Is(err, errSymbolicRef) {
		t.Fatalf("심볼릭 ref: %v", err)
	}
	if oid, found, err := parseBranchTip([]byte(rec("refs/heads/main", "", a)+rec("refs/heads/main/x", "refs/heads/y", b)),
		"refs/heads/main"); err != nil || !found || oid != a {
		t.Fatalf("아래 ref 가 심볼릭: %q %v %v", oid, found, err)
	}
	for _, bad := range []string{
		rec("refs/heads/main", "", a) + rec("refs/heads/main", "", b), // 같은 ref 둘
		rec("refs/heads/main", "", "abc1234"),                         // 짧은 OID
		"refs/heads/main\x00\x00" + a,                                 // 잘렸다
		rec("refs/heads/main", "", a) + "junk",                        // 꼬리
		"refs/heads/main\x00" + a + "\x00\n",                          // symref 칸이 없는 옛 꼴
	} {
		if _, _, err := parseBranchTip([]byte(bad), "refs/heads/main"); err == nil {
			t.Errorf("꼴이 아닌 출력 %q 를 받았다", bad)
		}
	}
}

func TestCapWriterStopsAtTheLimit(t *testing.T) {
	killed := 0
	w := &capWriter{limit: 5, kill: func() { killed++ }}
	if n, err := w.Write([]byte("abc")); n != 3 || err != nil {
		t.Fatalf("상한 안 쓰기: %d %v", n, err)
	}
	if n, err := w.Write([]byte("de")); n != 2 || err != nil || w.over {
		t.Fatalf("꼭 상한까지는 받아야 한다: %d %v over=%v", n, err, w.over)
	}
	if _, err := w.Write([]byte("f")); err == nil || !w.over || killed != 1 || w.buf.String() != "abcde" {
		t.Fatalf("상한 + 1: err=%v over=%v killed=%d buf=%q", err, w.over, killed, w.buf.String())
	}
	if _, err := w.Write([]byte("g")); err == nil || killed != 1 {
		t.Fatalf("넘친 뒤 쓰기: %v killed=%d", err, killed)
	}
	free := &capWriter{kill: func() { t.Fatal("상한 0 은 다 받아야 한다") }}
	if _, err := free.Write(make([]byte, 1<<20)); err != nil || free.buf.Len() != 1<<20 {
		t.Fatalf("상한 0: %v %d", err, free.buf.Len())
	}
}

func TestTreeErrCodePrecedence(t *testing.T) {
	ce := func(err error) error { return &CommandError{Err: err} }
	for _, c := range []struct {
		err  error
		code string
		want string
	}{
		{ce(ErrStdoutOverflow), model.TreeErrGit, model.TreeErrTooLarge},
		{ce(ErrStderrOverflow), model.TreeErrGit, model.TreeErrNoisy},
		{ce(context.DeadlineExceeded), model.TreeErrGit, model.TreeErrTimeout},
		{ce(nil), model.TreeErrNotCommit, model.TreeErrNotCommit},
		{&model.TreeError{Code: model.TreeErrNoRef}, model.TreeErrGit, model.TreeErrNoRef},
	} {
		if got := model.TreeErrCode(treeErr(c.code, c.err)); got != c.want {
			t.Errorf("%v(부른 자리 %s): %s, 기대 %s", c.err, c.code, got, c.want)
		}
	}
}
