package gitreader

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
)

// 나무 사실을 **진짜 git 저장소**로 잰다. 파일 시스템이 못 담는 이름(깨진 UTF-8 · 개행 · 긴 이름)과 큰 나무는 배관(mktree ·
// fast-import)으로 짓는다. 설정은 TestMain 이 전역 · 시스템 설정을 끊는다.

// gitStdin 은 준비용 git 을 stdin 과 함께 부른다(피시험 코드가 아니다).
func gitStdin(t *testing.T, dir, stdin string, args ...string) string {
	t.Helper()
	full := append([]string{"-C", dir, "-c", "user.name=fd test", "-c", "user.email=fd@test.invalid", "-c", "commit.gpgsign=false"}, args...)
	cmd := exec.Command("git", full...)
	cmd.Stdin = strings.NewReader(stdin)
	out, err := cmd.Output()
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			t.Fatalf("준비용 git %v 실패: %v\n%s", args[:min(len(args), 3)], err, ee.Stderr)
		}
		t.Fatalf("준비용 git %v 실패: %v", args[:min(len(args), 3)], err)
	}
	return strings.TrimSpace(string(out))
}

// treeLine 은 mktree -z 입력 한 줄이다.
func treeLine(mode, typ, oid, name string) string {
	return mode + " " + typ + " " + oid + "\t" + name + "\x00"
}

// blobOf 는 내용 content 의 blob 을 쓰고 그 OID 를 낸다.
func blobOf(t *testing.T, repo, content string) string {
	t.Helper()
	return gitStdin(t, repo, content, "hash-object", "-w", "--stdin")
}

// commitTree 는 나무 tree 를 커밋하고(부모 parents) 그 OID 를 낸다.
func commitTree(t *testing.T, repo, tree string, parents ...string) string {
	t.Helper()
	args := []string{"commit-tree", tree, "-m", "t"}
	for _, p := range parents {
		args = append(args, "-p", p)
	}
	return gitStdin(t, repo, "", args...)
}

// wantTreeErr 는 err 가 code 사유의 나무 사실 실패인지 잰다.
func wantTreeErr(t *testing.T, err error, code, what string) {
	t.Helper()
	var te *model.TreeError
	if !errors.As(err, &te) || te.Code != code {
		t.Fatalf("%s: 사유 %q 여야 한다, %q(%v)", what, code, model.TreeErrCode(err), err)
	}
}

// 최상위 · 경로 있음을 진짜 저장소에서 잰다: 디렉토리 · 파일 · 심볼릭 링크(자리는 있음, 아래는 없음) · gitlink(자리는 있음, 아래는
// 없음, Top 에는 Gitlink 표시) · 깨진 UTF-8(Top 은 치환값 + Lossy, 그 치환값 경로는 없음) · 개행 이름(Top 에는 나오되 그 경로를 물으면
// 미확인) · 글롭 · 마술 · `-` 로 시작하는 이름(글자 그대로) · 조상과 자손을 함께 물음.
func TestTreeFactsReadsTopAndPresenceOnARealRepo(t *testing.T) {
	repo := newRepo(t)
	b := blobOf(t, repo, "x\n")
	link := blobOf(t, repo, "web")
	sub := strings.Repeat("c", 40) // 하위 저장소의 커밋 - 이 저장소에는 없다
	deep := gitStdin(t, repo, treeLine("100644", "blob", b, "f"), "mktree", "-z")
	dir := gitStdin(t, repo, treeLine("100644", "blob", b, "*")+treeLine("100644", "blob", b, ":(top)x")+
		treeLine("100644", "blob", b, "-x")+treeLine("040000", "tree", deep, "sub")+treeLine("100644", "blob", b, "new\nline"), "mktree", "-z")
	dir2 := gitStdin(t, repo, treeLine("100644", "blob", b, "x"), "mktree", "-z")
	root := gitStdin(t, repo, treeLine("040000", "tree", dir, "dir")+treeLine("040000", "tree", dir2, "dir2")+
		treeLine("100644", "blob", b, "a-b")+treeLine("120000", "blob", link, "link")+treeLine("160000", "commit", sub, "vendor")+
		treeLine("100644", "blob", b, "a\xffb")+treeLine("100644", "blob", b, "top\nline"), "mktree", "-z")
	c := commitTree(t, repo, root)

	asked := []string{"dir", "a-b", "nope", "link", "link/x", "vendor", "vendor/x", "a�b",
		"dir/*", "dir2/*", "dir/:(top)x", "dir2/:(top)x", "dir/-x", "dir/sub", "dir/sub/f", "dir/sub/g",
		"dir/new\nline", "top\nline", "..", "/dir", "dir/", "dir//sub", strings.Repeat("d", judge.SubprojectMaxPathBytes+1)}
	f, err := New(repo).TreeFacts(ctxT(t), c, asked)
	if err != nil {
		t.Fatal(err)
	}
	if f.Commit != c || f.Source != model.TreeSourceMount || f.TopTruncated || !f.Immutable() {
		t.Fatalf("머리 %+v", f)
	}
	// git 의 나무 순서다(이름순, 디렉토리는 뒤에 `/` 가 붙은 것처럼 잰다 - a-b 가 a\xffb 앞, dir 이 dir2 앞).
	wantTop := []model.TreeName{{Name: "a-b"}, {Name: "a�b", Lossy: true}, {Name: "dir"}, {Name: "dir2"}, {Name: "link"},
		{Name: "top\nline"}, {Name: "vendor", Gitlink: true}}
	if !slices.Equal(f.Top, wantTop) {
		t.Fatalf("최상위\n %+v\n기대\n %+v", f.Top, wantTop)
	}
	if want := []string{"a-b", "a�b", "dir", "dir2", "link", "top\nline", "vendor"}; !slices.Equal(f.TopNames(), want) {
		t.Fatalf("TopNames %q - gitlink 를 포함한 이름 전부여야 한다", f.TopNames())
	}
	want := map[string]bool{
		"dir": true, "a-b": true, "nope": false, "link": true, "link/x": false, "vendor": true, "vendor/x": false,
		"a�b":   false, // 치환값은 정체성이 아니다 - 원래 이름은 a\xffb 다
		"dir/*": true, "dir2/*": false, "dir/:(top)x": true, "dir2/:(top)x": false, "dir/-x": true,
		"dir/sub": true, "dir/sub/f": true, "dir/sub/g": false,
	}
	for p, w := range want {
		got, ok := f.Present[p]
		if !ok || got != w {
			t.Errorf("Present[%q] = %v(키 %v), 기대 %v", p, got, ok, w)
		}
	}
	for _, p := range []string{"dir/new\nline", "top\nline", "..", "/dir", "dir/", "dir//sub", strings.Repeat("d", judge.SubprojectMaxPathBytes+1)} {
		if v, ok := f.Present[p]; ok {
			t.Errorf("Present[%q] = %v - 경로 가드를 못 지나는 경로는 키가 없어야 한다(미확인)", p, v)
		}
	}
	if len(f.Present) != len(want) {
		t.Errorf("Present 키 %d 개, 기대 %d 개: %v", len(f.Present), len(want), f.Present)
	}
}

// 빈 나무의 최상위는 빈 목록이다(nil 이 아니다) - ack 는 nil 을 「못 읽었다」로 읽는다.
func TestTreeFactsOfAnEmptyTreeIsAnEmptyList(t *testing.T) {
	repo := newRepo(t)
	c := commitTree(t, repo, gitStdin(t, repo, "", "mktree", "-z"))
	f, err := New(repo).TreeFacts(ctxT(t), c, []string{"a", "a/b"})
	if err != nil {
		t.Fatal(err)
	}
	if f.Top == nil || len(f.Top) != 0 || f.TopNames() == nil || len(f.TopNames()) != 0 {
		t.Fatalf("빈 나무 Top %#v TopNames %#v", f.Top, f.TopNames())
	}
	if v, ok := f.Present["a"]; !ok || v {
		t.Fatalf("빈 나무의 a: %v %v", v, ok)
	}
	if v, ok := f.Present["a/b"]; !ok || v {
		t.Fatalf("빈 나무의 a/b: %v %v", v, ok)
	}
}

// 커밋은 이 저장소 개체 형식의 전체 OID 이고 정말 커밋이어야 한다. 짧은 sha · 브랜치 · 태그 이름 · 대문자는 꼴 거절, 없는 OID · 나무
// OID · 주석 태그 OID 는 not_commit 이다.
func TestTreeFactsRefusesWhatIsNotAFullCommitOID(t *testing.T) {
	repo, first, _ := twoCommitRepo(t)
	runGit(t, repo, "tag", "-a", "-m", "t", "ann", first)
	tagOID := strings.TrimSpace(runGit(t, repo, "rev-parse", "ann"))
	treeOID := strings.TrimSpace(runGit(t, repo, "rev-parse", first+"^{tree}"))
	r := New(repo)
	for _, c := range []string{first[:7], "main", "ann", "refs/heads/main", strings.ToUpper(first), first + "0", strings.Repeat("a", 64)} {
		_, err := r.TreeFacts(ctxT(t), c, nil)
		wantTreeErr(t, err, model.TreeErrInvalid, c)
	}
	for _, c := range []string{strings.Repeat("0", 40), treeOID, tagOID} {
		_, err := r.TreeFacts(ctxT(t), c, nil)
		wantTreeErr(t, err, model.TreeErrNotCommit, c)
	}
	if _, err := r.TreeFacts(ctxT(t), first, nil); err != nil {
		t.Fatalf("멀쩡한 커밋: %v", err)
	}
}

// sha256 저장소는 64 자 OID 를 받고 40 자를 거절한다(개체 형식에 맞춘 길이).
func TestTreeFactsFollowsTheRepoObjectFormat(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	repo := filepath.Join(base, "s256")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	runGit(t, repo, "init", "-q", "--object-format=sha256", "-b", "main", ".")
	write(t, repo, "a.txt", "a\n")
	c := commit(t, repo, "첫")
	if len(c) != 64 {
		t.Fatalf("전제가 깨졌다 - sha256 커밋이 %d 자다", len(c))
	}
	f, err := New(repo).TreeFacts(ctxT(t), c, []string{"a.txt"})
	if err != nil || !f.Present["a.txt"] {
		t.Fatalf("sha256 커밋: %+v %v", f, err)
	}
	_, err = New(repo).TreeFacts(ctxT(t), c[:40], nil)
	wantTreeErr(t, err, model.TreeErrInvalid, "sha256 저장소의 40 자")
}

// 바꿈 개체(refs/replace)를 안 따른다 - 같은 sha 의 나무가 그 ref 에 따라 달라지면 sha 로 기억한 답이 틀린다.
func TestTreeFactsIgnoresReplaceRefs(t *testing.T) {
	repo := newRepo(t)
	write(t, repo, "real.txt", "a\n")
	a := commit(t, repo, "진짜")
	runGit(t, repo, "rm", "-q", "real.txt")
	write(t, repo, "fake.txt", "b\n")
	b := commit(t, repo, "바꿈")
	runGit(t, repo, "replace", a, b)
	if out := runGit(t, repo, "ls-tree", "--name-only", a); !strings.Contains(out, "fake.txt") {
		t.Fatalf("전제가 깨졌다 - 바꿈 ref 가 안 걸렸다: %q", out)
	}
	f, err := New(repo).TreeFacts(ctxT(t), a, []string{"fake.txt"})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(f.TopNames(), []string{"real.txt"}) || f.Present["fake.txt"] {
		t.Fatalf("바꿈 개체를 따랐다: %q %v", f.TopNames(), f.Present)
	}
}

// bigTopTree 는 이름 n 개(이름마다 pad 바이트를 덧붙임)의 루트 나무 커밋을 짓는다.
func bigTopTree(t *testing.T, repo string, n, pad int) string {
	t.Helper()
	b := blobOf(t, repo, "x\n")
	var sb strings.Builder
	for i := 0; i < n; i++ {
		sb.WriteString(treeLine("100644", "blob", b, fmt.Sprintf("n%05d%s", i, strings.Repeat("p", pad))))
	}
	return commitTree(t, repo, gitStdin(t, repo, sb.String(), "mktree", "-z"))
}

// 최상위 항목은 model.TreeTopMaxNames 개까지 받고, 하나라도 넘으면 자르지 않고 too_large 다.
func TestTreeFactsRefusesTooManyTopNames(t *testing.T) {
	repo := newRepo(t)
	r := New(repo)
	f, err := r.TreeFacts(ctxT(t), bigTopTree(t, repo, model.TreeTopMaxNames, 0), nil)
	if err != nil || len(f.Top) != model.TreeTopMaxNames {
		t.Fatalf("상한 꼭(%d): %d %v", model.TreeTopMaxNames, len(f.Top), err)
	}
	_, err = r.TreeFacts(ctxT(t), bigTopTree(t, repo, model.TreeTopMaxNames+1, 0), nil)
	wantTreeErr(t, err, model.TreeErrTooLarge, "상한 + 1")
}

// 이름 수가 상한 안이어도 ls-tree 출력이 treeStdoutMax 를 넘으면 읽는 즉시 끊고 too_large 다(stdout 넘침). 긴 이름 하나는 그대로 받는다.
func TestTreeFactsCutsAnOversizedListing(t *testing.T) {
	repo := newRepo(t)
	r := New(repo)
	long := 4000
	f, err := r.TreeFacts(ctxT(t), bigTopTree(t, repo, 1, long), nil)
	if err != nil || len(f.Top) != 1 || len(f.Top[0].Name) != 6+long {
		t.Fatalf("긴 이름 하나: %v %v", len(f.Top), err)
	}
	pad := treeStdoutMax/model.TreeTopMaxNames + 1 // 이름마다 이만큼이면 출력 합이 상한을 넘는다
	_, err = r.TreeFacts(ctxT(t), bigTopTree(t, repo, model.TreeTopMaxNames-1, pad), nil)
	wantTreeErr(t, err, model.TreeErrTooLarge, "출력 넘침")
	if !errors.Is(err, ErrStdoutOverflow) {
		t.Fatalf("넘침이 stdout 상한에서 나지 않았다(파싱 뒤에 잰 것이다): %v", err)
	}
}

// 다성분 경로는 인자 바이트 묶음으로 나눠 묻고 모두 답한다(정상 최대 3200 경로가 macOS ARG_MAX 를 넘는다). 상한을 넘는 수는 거절이다.
func TestTreeFactsAnswersThousandsOfPathsInArgvChunks(t *testing.T) {
	repo := newRepo(t)
	b := blobOf(t, repo, "x\n")
	name := func(i int) string { return fmt.Sprintf("p%04d-%s", i, strings.Repeat("q", 180)) }
	var sb strings.Builder
	for i := 0; i < 3200; i += 2 { // 짝수만 있다
		sb.WriteString(treeLine("100644", "blob", b, name(i)))
	}
	d := gitStdin(t, repo, sb.String(), "mktree", "-z")
	c := commitTree(t, repo, gitStdin(t, repo, treeLine("040000", "tree", d, "d"), "mktree", "-z"))
	var asked []string
	for i := 0; i < 3200; i++ {
		asked = append(asked, "d/"+name(i))
	}
	if n := len(argvChunks(asked, argvChunkBytes)); n < 5 {
		t.Fatalf("전제가 깨졌다 - 묶음이 %d 개뿐이다", n)
	}
	f, err := New(repo).TreeFacts(ctxT(t), c, asked)
	if err != nil {
		t.Fatal(err)
	}
	for i, p := range asked {
		if got, ok := f.Present[p]; !ok || got != (i%2 == 0) {
			t.Fatalf("Present[%s] = %v(키 %v)", p[:7], got, ok)
		}
	}
	over := make([]string, 0, treePathsMax+1)
	for i := 0; i <= treePathsMax; i++ {
		over = append(over, fmt.Sprintf("d/x%05d", i))
	}
	_, err = New(repo).TreeFacts(ctxT(t), c, over)
	wantTreeErr(t, err, model.TreeErrInvalid, "경로 상한 + 1")
}

// gitdir · 개체 저장소가 저장소 경로 밖이면 repo_outside 다: 다른 저장소를 가리키는 alternates, 밖에 있는 .git 의 심볼릭 링크. 저장소
// 경로 자체가 심볼릭 링크인 것은 괜찮다(실경로끼리 잰다).
func TestTreeFactsRefusesObjectStoresOutsideTheRepo(t *testing.T) {
	other, oc, _ := twoCommitRepo(t)
	repo := newRepo(t)
	write(t, repo, "a.txt", "a\n")
	c := commit(t, repo, "첫")

	alt := filepath.Join(repo, ".git", "objects", "info", "alternates")
	if err := os.WriteFile(alt, []byte(filepath.Join(other, ".git", "objects")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := New(repo).TreeFacts(ctxT(t), oc, nil) // 다른 저장소의 커밋을 alternates 로 읽으려 한다
	wantTreeErr(t, err, model.TreeErrOutside, "밖을 가리키는 alternates")
	_, err = New(repo).TreeFacts(ctxT(t), c, nil)
	wantTreeErr(t, err, model.TreeErrOutside, "밖을 가리키는 alternates(제 커밋)")
	if err := os.WriteFile(alt, []byte("# 비었다\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := New(repo).TreeFacts(ctxT(t), c, nil); err != nil {
		t.Fatalf("주석만 남은 alternates: %v", err)
	}

	// .git 이 밖의 디렉토리를 가리키는 심볼릭 링크
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	linked := filepath.Join(base, "linked")
	if err := os.MkdirAll(linked, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(other, ".git"), filepath.Join(linked, ".git")); err != nil {
		t.Fatal(err)
	}
	_, err = New(linked).TreeFacts(ctxT(t), oc, nil)
	wantTreeErr(t, err, model.TreeErrOutside, "밖을 가리키는 .git 링크")

	// 저장소 경로가 심볼릭 링크다 - 실경로로 재면 안이다.
	via := filepath.Join(base, "via")
	if err := os.Symlink(repo, via); err != nil {
		t.Fatal(err)
	}
	if _, err := New(via).TreeFacts(ctxT(t), c, nil); err != nil {
		t.Fatalf("링크로 부른 저장소: %v", err)
	}
}

// BranchTip 은 refs/heads/<이름> 을 정확히 맞춘다: 같은 이름의 태그 · `refs/tags/refs/heads/<이름>` 태그 · 아래 ref 로 풀리지 않는다.
func TestBranchTipReadsExactlyTheBranchRef(t *testing.T) {
	repo, first, second := twoCommitRepo(t)
	runGit(t, repo, "tag", "main", first)            // refs/tags/main
	runGit(t, repo, "tag", "refs/heads/gone", first) // refs/tags/refs/heads/gone
	runGit(t, repo, "branch", "feat/x", first)       // refs/heads/feat/x
	r := New(repo)
	if got, err := r.BranchTip(ctxT(t), "main"); err != nil || got != second {
		t.Fatalf("main: %q %v - 브랜치 머리 %s 여야 한다(태그는 %s)", got, err, second, first)
	}
	if got, err := r.BranchTip(ctxT(t), "feat/x"); err != nil || got != first {
		t.Fatalf("feat/x: %q %v", got, err)
	}
	for _, name := range []string{"gone", "feat", "nope"} {
		_, err := r.BranchTip(ctxT(t), name)
		wantTreeErr(t, err, model.TreeErrNoRef, name)
	}
	for _, name := range []string{"", "-x", "feat/*", "a b", "../x"} {
		_, err := r.BranchTip(ctxT(t), name)
		wantTreeErr(t, err, model.TreeErrInvalid, name)
	}
	// ref 가 많아도 그 브랜치 ref 하나만 열거한다 - 전부를 열거하면 답 상한(smallStdoutMax)을 넘는다.
	var sb strings.Builder
	for i := range 2000 {
		fmt.Fprintf(&sb, "create refs/tags/many-%04d %s\n", i, first)
	}
	gitStdin(t, repo, sb.String(), "update-ref", "--stdin")
	if got, err := r.BranchTip(ctxT(t), "main"); err != nil || got != second {
		t.Fatalf("ref 2000 개 곁의 main: %q %v", got, err)
	}
}

// fastImport 는 fast-import 흐름으로 커밋들을 짓는다(파일 수천 개를 디스크에 안 쓰고). files 는 커밋마다 경로 → 내용이다. 마지막 커밋까지의
// OID 를 차례로 낸다.
func fastImport(t *testing.T, repo string, commits ...map[string]string) []string {
	t.Helper()
	var sb strings.Builder
	for i, files := range commits {
		fmt.Fprintf(&sb, "commit refs/heads/imp\nmark :%d\ncommitter t <t@t> 0 +0000\ndata 1\nx\n", i+1)
		if i > 0 {
			fmt.Fprintf(&sb, "from :%d\n", i)
		}
		sb.WriteString("deleteall\n")
		for _, p := range slices.Sorted(func(yield func(string) bool) {
			for k := range files {
				if !yield(k) {
					return
				}
			}
		}) {
			fmt.Fprintf(&sb, "M 100644 inline %s\ndata %d\n%s\n", p, len(files[p]), files[p])
		}
	}
	gitStdin(t, repo, sb.String(), "fast-import", "--quiet", "--force")
	var oids []string
	for i := range commits {
		oids = append(oids, strings.TrimSpace(runGit(t, repo, "rev-parse", fmt.Sprintf("imp~%d", len(commits)-1-i))))
	}
	return oids
}

// 폴더 옮김 · 지움을 쌍과 지움으로 낸다(경로 제한 없이).
func TestRenamedPathsReportsMovesAndDeletions(t *testing.T) {
	repo := newRepo(t)
	content := func(s string) string { return strings.Repeat(s+" 줄\n", 20) }
	oids := fastImport(t, repo,
		map[string]string{"board/a.go": content("a"), "board/b.go": content("b"), "board/sub/c.go": content("c"), "gone.txt": content("g"), "keep": content("k")},
		map[string]string{"web/board/a.go": content("a"), "web/board/b.go": content("b"), "web/board/sub/c.go": content("c"), "keep": content("k")},
	)
	got, err := New(repo).RenamedPaths(ctxT(t), oids[0], oids[1])
	if err != nil {
		t.Fatal(err)
	}
	wantPairs := []model.Rename{{From: "board/a.go", To: "web/board/a.go"}, {From: "board/b.go", To: "web/board/b.go"},
		{From: "board/sub/c.go", To: "web/board/sub/c.go"}}
	slices.SortFunc(got.Pairs, func(a, b model.Rename) int { return strings.Compare(a.From, b.From) })
	if !slices.Equal(got.Pairs, wantPairs) || !slices.Equal(got.Deleted, []string{"gone.txt"}) {
		t.Fatalf("쌍 %+v 지움 %q", got.Pairs, got.Deleted)
	}
	if got.From != oids[0] || got.To != oids[1] || !got.Immutable() {
		t.Fatalf("머리 %+v", got)
	}
	_, err = New(repo).RenamedPaths(ctxT(t), oids[0], "main")
	wantTreeErr(t, err, model.TreeErrInvalid, "이름을 커밋으로")
}

// git 이 옮김 탐지를 건너뛰면(renameLimit) 목록이 전부가 아니라 renames_incomplete 다. 레코드가 상한을 넘거나 출력이 넘쳐도 거절이다.
func TestRenamedPathsRefusesIncompleteOrOversizedAnswers(t *testing.T) {
	repo := newRepo(t)
	from, to := map[string]string{}, map[string]string{}
	for i := 0; i <= renameLimit; i++ { // 옮김 후보가 renameLimit 를 넘는다(내용이 조금씩 달라 정확한 옮김이 아니다)
		body := fmt.Sprintf("파일 %d\n%s", i, strings.Repeat("같은 줄\n", 8))
		from[fmt.Sprintf("a/f%04d", i)] = body
		to[fmt.Sprintf("b/g%04d", i)] = body + "덧붙인 줄\n"
	}
	oids := fastImport(t, repo, from, to)
	_, err := New(repo).RenamedPaths(ctxT(t), oids[0], oids[1])
	wantTreeErr(t, err, model.TreeErrIncomplete, "옮김 탐지 건너뜀")

	many := map[string]string{}
	for i := 0; i <= renameRecordsMax; i++ {
		many[fmt.Sprintf("d/f%05d", i)] = fmt.Sprintf("%d\n", i)
	}
	oids = fastImport(t, repo, many, map[string]string{"x": "x\n"})
	_, err = New(repo).RenamedPaths(ctxT(t), oids[0], oids[1])
	wantTreeErr(t, err, model.TreeErrTooLarge, "레코드 상한 + 1")

	wide := map[string]string{}
	for i := 0; i < renameRecordsMax-1; i++ {
		wide[fmt.Sprintf("d/f%05d-%s", i, strings.Repeat("w", treeStdoutMax/renameRecordsMax))] = fmt.Sprintf("%d\n", i)
	}
	oids = fastImport(t, repo, wide, map[string]string{"x": "x\n"})
	_, err = New(repo).RenamedPaths(ctxT(t), oids[0], oids[1])
	wantTreeErr(t, err, model.TreeErrTooLarge, "출력 넘침")
	if !errors.Is(err, ErrStdoutOverflow) {
		t.Fatalf("넘침이 stdout 상한에서 나지 않았다: %v", err)
	}
}

// 같은 내용의 목적지가 둘 이상이면(old/a 가 사라지고 같은 내용의 x/a · y/a 가 생겼다) git 이 고른 짝은 Ambiguous 다. 다른 내용의
// 추가만 있으면 아니다. 저장소 설정 diff.ignoreSubmodules=all 이 있어도 서브모듈 자리(gitlink)의 지움은 숨지 않는다.
func TestRenamedPathsMarksAmbiguousMovesAndKeepsGitlinkDeletions(t *testing.T) {
	repo := newRepo(t)
	body := strings.Repeat("같은 내용\n", 20)
	oids := fastImport(t, repo,
		map[string]string{"old/a": body, "keep": "k\n"},
		map[string]string{"x/a": body, "y/a": body, "keep": "k\n"},
	)
	got, err := New(repo).RenamedPaths(ctxT(t), oids[0], oids[1])
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Pairs) != 1 || got.Pairs[0].From != "old/a" || !got.Pairs[0].Ambiguous || len(got.Deleted) != 0 || got.Source != model.TreeSourceMount {
		t.Fatalf("모호한 옮김: %+v", got)
	}
	oids = fastImport(t, repo,
		map[string]string{"old/a": body, "keep": "k\n"},
		map[string]string{"x/a": body, "y/a": "다른 내용\n", "keep": "k\n"},
	)
	if got, err = New(repo).RenamedPaths(ctxT(t), oids[0], oids[1]); err != nil || len(got.Pairs) != 1 || got.Pairs[0].Ambiguous ||
		got.Pairs[0].To != "x/a" {
		t.Fatalf("하나뿐인 목적지: %+v %v", got, err)
	}

	// 원본을 조금 고친 같은 새 내용이 두 목적지에 생기면 git 은 하나를 유사도로 고른다 - 다른 후보는 옛 OID 와 blob 이 달라 목적지 셈에
	// 안 잡히므로, 유사도 옮김(R100 아래)은 그 자체로 모호하다.
	edited := body + "덧붙인 줄\n"
	oids = fastImport(t, repo,
		map[string]string{"old/a": body, "keep": "k\n"},
		map[string]string{"x/a": edited, "y/a": edited, "keep": "k\n"},
	)
	if got, err = New(repo).RenamedPaths(ctxT(t), oids[0], oids[1]); err != nil || len(got.Pairs) != 1 || !got.Pairs[0].Ambiguous {
		t.Fatalf("조금 고친 같은 새 내용 둘: %+v %v - 모호해야 한다", got, err)
	}

	// p/f 를 d/f 로 옮기고 서브모듈 자리 sub 는 지웠다.
	f := blobOf(t, repo, body)
	sub := gitStdin(t, repo, treeLine("100644", "blob", f, "f"), "mktree", "-z")
	from := commitTree(t, repo, gitStdin(t, repo, treeLine("040000", "tree", sub, "p")+treeLine("160000", "commit", oids[0], "sub"), "mktree", "-z"))
	to := commitTree(t, repo, gitStdin(t, repo, treeLine("040000", "tree", sub, "d"), "mktree", "-z"), from)
	runGit(t, repo, "config", "diff.ignoreSubmodules", "all")
	got, err = New(repo).RenamedPaths(ctxT(t), from, to)
	if err != nil || !slices.Equal(got.Deleted, []string{"sub"}) || len(got.Pairs) != 1 || got.Pairs[0].To != "d/f" {
		t.Fatalf("gitlink 지움: %+v %v - 지움 [sub] 여야 한다", got, err)
	}
}

// BoundedAncestry 는 Yes · No(로컬이든 원격이든 품은 브랜치가 있다) · Orphan(어느 브랜치도 안 품는다) 셋이고, 없는 커밋은 not_commit
// 오류다. BoundedMergeBase 는 갈래 지점을 내고 공통 조상이 없으면 no_merge_base 다.
func TestBoundedAncestryAndMergeBaseOnARealRepo(t *testing.T) {
	repo, first, second := twoCommitRepo(t)
	runGit(t, repo, "checkout", "-q", "-b", "side", first)
	write(t, repo, "s.txt", "s\n")
	side := commit(t, repo, "곁")
	runGit(t, repo, "checkout", "-q", "main")
	tree := strings.TrimSpace(runGit(t, repo, "rev-parse", first+"^{tree}"))
	orphan := commitTree(t, repo, tree, first) // 어느 ref 도 안 가리킨다
	remote := commitTree(t, repo, tree, first) // 원격 추적 ref 만 가리킨다
	if remote == orphan {
		remote = gitStdin(t, repo, "", "commit-tree", tree, "-p", first, "-m", "원격")
	}
	runGit(t, repo, "update-ref", "refs/remotes/origin/x", remote)
	root := commitTree(t, repo, tree) // 부모 없는 커밋 - main 과 공통 조상이 없다
	r := New(repo)
	for _, c := range []struct {
		sha  string
		want judge.AncestryResult
	}{
		{first, judge.AncestryYes}, {side, judge.AncestryNo}, {remote, judge.AncestryNo}, {orphan, judge.AncestryOrphan},
	} {
		if got, err := r.BoundedAncestry(ctxT(t), c.sha, second); err != nil || got != c.want {
			t.Errorf("%s → main: %v %v, 기대 %v", c.sha[:7], got, err, c.want)
		}
	}
	missing := strings.Repeat("e", 40)
	got, err := r.BoundedAncestry(ctxT(t), missing, second)
	wantTreeErr(t, err, model.TreeErrNotCommit, "없는 커밋")
	if got != judge.AncestryUnknown {
		t.Fatalf("없는 커밋이 %v 를 냈다", got)
	}
	_, err = r.BoundedAncestry(ctxT(t), "main", second)
	wantTreeErr(t, err, model.TreeErrInvalid, "이름을 커밋으로")

	if fork, err := r.BoundedMergeBase(ctxT(t), second, side); err != nil || fork != first {
		t.Fatalf("갈래 지점: %q %v - %s 여야 한다", fork, err, first)
	}
	_, err = r.BoundedMergeBase(ctxT(t), second, root)
	wantTreeErr(t, err, model.TreeErrNoMergeBase, "공통 조상 없음")
	_, err = r.BoundedMergeBase(ctxT(t), second, missing)
	wantTreeErr(t, err, model.TreeErrNotCommit, "없는 커밋")
}
