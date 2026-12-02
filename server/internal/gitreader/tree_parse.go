package gitreader

import (
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
)

// 나무 사실(tree.go)의 순수 함수다 - I/O 도 상태도 없다. 판정이 메서드 본문에 흩어지면 시험이 그 사본을 단정하게 된다(parse.go 머리말).

// 나무 사실의 상한이다(넘으면 자르지 않고 거절한다).
const (
	// treeStdoutMax 는 ls-tree · diff 한 번의 stdout 상한이다. 최상위 4096 항목에 이름이 길어도 정상 저장소는 한참 아래다.
	treeStdoutMax = 4 << 20
	// treePathsMax 는 TreeFacts 한 번에 물을 수 있는 경로 수다(정의 100 × 경로 32 = 3200 이 정상 최대).
	treePathsMax = 4096
	// argvChunkBytes 는 경로 묶음 ls-tree 한 번에 싣는 경로 바이트다. 최악(3200 × 512 B)은 macOS 의 ARG_MAX(1 MiB)를 넘는다.
	argvChunkBytes = 64 << 10
	// renameRecordsMax 는 RenamedPaths 가 받는 옮김 · 지움 레코드 수다.
	renameRecordsMax = 4096
	// renameLimit 는 diff 의 옮김 탐지 상한(diff.renameLimit)이다. 넘으면 git 이 탐지를 건너뛰고 경고를 낸다 - 그 답은 불완전으로 거절한다.
	renameLimit = 1000
	// alternatesMaxBytes · alternatesMaxDepth 는 objects/info/alternates 를 읽는 상한이다(깊이는 git 과 같은 5).
	alternatesMaxBytes = 64 << 10
	alternatesMaxDepth = 5
	// alternatesFilesMax · alternatesTotalMax 는 alternates 순회 한 번의 총량 상한이다(들르는 개체 저장소 수 · 읽은 바이트 합).
	alternatesFilesMax = 64
	alternatesTotalMax = 256 << 10
	// reftableEntriesMax 는 경계 검사가 재는 reftable/ 항목 수 상한이다(정상 저장소는 압축으로 몇 개다).
	reftableEntriesMax = 1024
	// worktreeListMax 는 BoundedWorktrees 의 stdout 상한이다(워크트리 하나가 경로 · HEAD · 브랜치 몇백 바이트 - 수천 개가 들어간다).
	worktreeListMax = 1 << 20
)

// lazyFetchSince 는 GIT_NO_LAZY_FETCH 를 듣는 첫 git 판이다(상류 v2.45.0 의 promisor-remote.c 가 처음 읽는다 - v2.44.0 에는 없다).
var lazyFetchSince = [2]int{2, 45}

// oidLen 은 저장소 개체 형식(rev-parse --show-object-format)의 전체 OID 길이다. 모르는 형식이면 false.
func oidLen(format string) (int, bool) {
	switch format {
	case "sha1":
		return 40, true
	case "sha256":
		return 64, true
	}
	return 0, false
}

// checkOIDShape 는 oid 가 전체 OID 꼴인가다: 40 또는 64 자의 소문자 16진수. 짧은 sha · ref 이름 · 태그 이름 · 대문자는 받지 않는다 -
// 메모 키가 불변이어야 하고, git 에 이름을 넘기지 않는다(이름은 같은 이름의 태그 · 다른 ref 로 풀린다).
func checkOIDShape(oid string) error {
	if len(oid) != 40 && len(oid) != 64 {
		return fmt.Errorf("커밋은 전체 OID(40 · 64 자)여야 한다: %q", sanitizeExcerpt([]byte(oid), 80))
	}
	for i := 0; i < len(oid); i++ {
		if c := oid[i]; !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return fmt.Errorf("커밋 OID 는 소문자 16진수여야 한다: %q", sanitizeExcerpt([]byte(oid), 80))
		}
	}
	return nil
}

// validBranchName 은 name 이 브랜치 이름 꼴인가다(git check-ref-format 의 규칙, 거기에 UTF-8 · 길이를 더한다). 이름은
// `refs/heads/<name>` 로만 쓰인다 - 글롭 문자가 있으면 for-each-ref 가 패턴으로 읽는다.
func validBranchName(name string) error {
	bad := func(why string) error {
		return fmt.Errorf("브랜치 이름 %q 는 %s", sanitizeExcerpt([]byte(name), 80), why)
	}
	switch {
	case name == "":
		return fmt.Errorf("브랜치 이름이 비었다")
	case len(name) > 1024:
		return bad("너무 길다")
	case !utf8.ValidString(name):
		return bad("UTF-8 이 아니다")
	case name == "@", strings.Contains(name, "@{"):
		return bad("`@` · `@{` 꼴이다")
	case strings.HasPrefix(name, "-"):
		return bad("`-` 로 시작한다(git 이 옵션으로 읽는다)")
	case strings.HasPrefix(name, "/"), strings.HasSuffix(name, "/"), strings.Contains(name, "//"):
		return bad("빈 성분이 있다")
	case strings.HasSuffix(name, "."), strings.Contains(name, ".."):
		return bad("`.` 으로 끝나거나 `..` 이 있다")
	case strings.ContainsAny(name, " ~^:?*[\\"):
		return bad("공백 · `~^:?*[\\` 가운데 하나가 있다")
	case strings.IndexFunc(name, unicode.IsControl) >= 0:
		return bad("제어 문자가 있다")
	}
	for _, c := range strings.Split(name, "/") {
		if strings.HasPrefix(c, ".") || strings.HasSuffix(c, ".lock") {
			return bad("성분이 `.` 으로 시작하거나 `.lock` 으로 끝난다")
		}
	}
	return nil
}

// treePathOK 는 경로 p 를 나무에 물어도 되는가다. 아니면 TreeFacts 가 그 경로의 키를 빼 미확인으로 둔다(「없음」이 아니다).
//
// 비었다 · UTF-8 이 아니다 · 제어 문자(NUL · 개행 포함)가 있다 · 절대경로다 · 끝이 `/` 다 · 빈 성분 · `.` · `..` 성분이 있다 ·
// judge.SubprojectMaxPathBytes 를 넘는다. 저장된 정의는 이미 judge.CanonicalScope 를 지났지만 리더는 들어오는 값을 다시 잰다
// (CanonicalScope 를 지난 경로는 늘 이것도 지난다 - 시험이 속성으로 잰다). 글롭 · 마술 문자는 거절하지 않는다: 글자 그대로 묻는다.
func treePathOK(p string) bool {
	if p == "" || len(p) > judge.SubprojectMaxPathBytes || !utf8.ValidString(p) || strings.IndexFunc(p, unicode.IsControl) >= 0 {
		return false
	}
	for _, c := range strings.Split(p, "/") {
		if c == "" || c == "." || c == ".." {
			return false // 앞 `/`(절대) · 끝 `/` · `//` 도 여기서 빈 성분이다
		}
	}
	return true
}

// treeQuery 는 물을 경로를 정렬 · 중복 제거한다. treePathsMax 를 넘으면 오류다(한 번에 그만큼 묻지 않는다).
func treeQuery(paths []string) ([]string, error) {
	q := slices.Clone(paths)
	slices.Sort(q)
	q = slices.Compact(q)
	if len(q) > treePathsMax {
		return nil, fmt.Errorf("경로가 %d 개다 - 한 번에 %d 개까지 묻는다", len(q), treePathsMax)
	}
	return q, nil
}

// utf8Name 은 git 이 낸 원바이트 이름을 UTF-8 로 정규화한다. 바꿨으면 lossy 다(치환값은 표시용만).
func utf8Name(raw string) (name string, lossy bool) {
	if utf8.ValidString(raw) {
		return raw, false
	}
	return strings.ToValidUTF8(raw, "�"), true
}

// lsTreeEntry 는 `ls-tree -z` 레코드 하나다. Name 은 git 이 낸 원바이트 그대로다(정체성 비교는 이 값으로 한다).
type lsTreeEntry struct {
	Mode, Type, OID, Name string
}

// parseLsTreeZ 는 `git ls-tree -z <commit> [-- 경로…]` 출력을 가른다. 레코드는 `<mode> SP <type> SP <oid> TAB <name> NUL` 이다.
// 꼴이 다른 레코드가 하나라도 있으면 오류다(조용히 버리면 목록이 짧아진 채 초록으로 지나간다). 빈 토큰은 마지막 NUL 뒤에만 온다.
func parseLsTreeZ(out []byte) ([]lsTreeEntry, error) {
	toks := strings.Split(string(out), "\x00")
	if last := len(toks) - 1; toks[last] != "" {
		return nil, fmt.Errorf("ls-tree 출력이 NUL 로 안 끝난다: %q", sanitizeExcerpt([]byte(toks[last]), 80))
	}
	entries := make([]lsTreeEntry, 0, len(toks)-1)
	for _, rec := range toks[:len(toks)-1] {
		meta, name, ok := strings.Cut(rec, "\t")
		f := strings.Split(meta, " ")
		if !ok || name == "" || len(f) != 3 {
			return nil, fmt.Errorf("ls-tree 레코드 꼴이 아니다: %q", sanitizeExcerpt([]byte(rec), 80))
		}
		switch f[1] {
		case "blob", "tree", "commit":
		default:
			return nil, fmt.Errorf("ls-tree 레코드의 종류 %q 를 모른다", sanitizeExcerpt([]byte(f[1]), 20))
		}
		entries = append(entries, lsTreeEntry{Mode: f[0], Type: f[1], OID: f[2], Name: name})
	}
	return entries, nil
}

// topNames 는 최상위 레코드를 TreeName 으로 옮긴다(gitlink 표시 · UTF-8 정규화, 순서는 git 의 나무 순서 그대로).
func topNames(entries []lsTreeEntry) []model.TreeName {
	out := make([]model.TreeName, 0, len(entries))
	for _, e := range entries {
		name, lossy := utf8Name(e.Name)
		out = append(out, model.TreeName{Name: name, Gitlink: e.Type == "commit", Lossy: lossy})
	}
	return out
}

// ancestryLayers 는 경로들을 한 묶음 안에 조상 · 자손이 같이 들지 않게 나눈다.
//
// ★ 왜 나누나. `ls-tree <c> -- a a/b` 는 a 아래로 내려가 a/b 를 찾으면서 a 자신의 행을 내지 않는다(실측). 한 묶음에 넣고 「안 나온
// 경로는 없음」으로 읽으면 있는 a 가 없어진다. 경로마다 「묻는 목록 안에 있는 자기 조상 수」를 층으로 삼는다 - a 가 b 의 조상이면 b 의
// 층은 a 의 층보다 적어도 하나 크므로 같은 층에 조상 · 자손이 없다. 층 안의 순서는 입력 순서다.
func ancestryLayers(paths []string) [][]string {
	set := make(map[string]bool, len(paths))
	for _, p := range paths {
		set[p] = true
	}
	var layers [][]string
	for _, p := range paths {
		depth := 0
		for i := 0; i < len(p); i++ {
			if p[i] == '/' && set[p[:i]] {
				depth++
			}
		}
		for len(layers) <= depth {
			layers = append(layers, nil)
		}
		layers[depth] = append(layers[depth], p)
	}
	return layers
}

// argvChunks 는 경로들을 경로 바이트 합이 max 를 안 넘는 묶음으로 나눈다(경로 하나는 늘 한 묶음에 들어간다).
func argvChunks(paths []string, max int) [][]string {
	var chunks [][]string
	var cur []string
	n := 0
	for _, p := range paths {
		if len(cur) > 0 && n+len(p)+1 > max {
			chunks = append(chunks, cur)
			cur, n = nil, 0
		}
		cur = append(cur, p)
		n += len(p) + 1
	}
	if len(cur) > 0 {
		chunks = append(chunks, cur)
	}
	return chunks
}

// matchAsked 는 경로 묶음 ls-tree 의 레코드를 물은 경로와 **원바이트로** 맞댄다. 나온 경로는 true, 안 나온 경로는 false 다. 묻지 않은
// 이름이 나오거나 같은 이름이 두 번 나오면 오류다 - 물은 경로가 아닌 행이 나왔다는 것은 묶음이 조상 · 자손을 섞었거나 git 이 다르게
// 맞췄다는 뜻이라, 그 묶음의 「안 나옴」을 없음으로 읽을 수 없다.
func matchAsked(entries []lsTreeEntry, asked []string) (map[string]bool, error) {
	got := make(map[string]bool, len(asked))
	for _, p := range asked {
		got[p] = false
	}
	for _, e := range entries {
		seen, ok := got[e.Name]
		if !ok {
			return nil, fmt.Errorf("묻지 않은 경로 %q 가 나왔다", sanitizeExcerpt([]byte(e.Name), 80))
		}
		if seen {
			return nil, fmt.Errorf("경로 %q 가 두 번 나왔다", sanitizeExcerpt([]byte(e.Name), 80))
		}
		got[e.Name] = true
	}
	return got, nil
}

// parseRawRenamesZ 는 `diff -z --raw --no-abbrev -M` 출력을 가른다. 레코드는 `:<옛 모드> <새 모드> <옛 OID> <새 OID> <상태> NUL 경로 NUL`
// 이고 옮김(`R<점수>`)만 `NUL 새 경로 NUL` 이 하나 더 붙는다. 상태는 A · D · M · T · R 만 받는다(다른 상태 · 모자란 토큰 · 빈 경로 · 꼴이
// 다른 머리는 오류다). 지움(D)은 deleted 로, 옮김은 쌍으로 내고, 추가 · 바뀜은 내지 않되 추가의 blob 은 모호함 판정에 센다.
//
// ★ 모호한 옮김: 옮긴 쪽(옛) blob 과 같은 blob 을 가진 목적지(추가된 경로 · 옮김의 새 경로)가 그 쌍의 목적지 말고도 하나라도 있으면,
// git 이 고른 짝은 같은 내용의 후보 가운데 하나일 뿐이다 - 그 쌍에 Ambiguous 를 단다(old/a 가 사라지고 같은 내용의 x/a · y/a 가 생긴 꼴).
// 유사도 옮김(R100 아래)도 Ambiguous 다: 조금 고친 같은 새 내용이 두 목적지에 생기면 git 은 하나를 유사도로 고르고, 다른 후보는 옛
// OID 와 blob 이 달라 위 셈에 안 잡힌다. R100 도 같은 내용이 아니다 - git 의 유사도는 줄 덩이의 모음으로 재서 줄 순서만 바꾼 복사본도
// R100 이다. 그래서 옛 OID == 새 OID 일 때만 같은 내용으로 보고, 그 OID 를 가진 목적지가 그 쌍 하나뿐일 때만 Ambiguous 를 뗀다.
// 이름은 UTF-8 로 정규화하고 바꾼 쌍은 Lossy 를 단다.
func parseRawRenamesZ(out []byte) (pairs []model.Rename, deleted []string, err error) {
	toks := strings.Split(string(out), "\x00")
	if last := len(toks) - 1; toks[last] != "" {
		return nil, nil, fmt.Errorf("diff 출력이 NUL 로 안 끝난다: %q", sanitizeExcerpt([]byte(toks[last]), 80))
	}
	toks = toks[:len(toks)-1]
	type pairAt struct {
		srcOID, dstOID, status string
		rename                 model.Rename
	}
	var raw []pairAt
	dests := map[string]int{} // 새 쪽 blob OID → 그 blob 을 가진 목적지(추가 · 옮김의 새 경로) 수
	deleted = []string{}
	for i := 0; i < len(toks); {
		h, err := parseRawHead(toks[i])
		if err != nil {
			return nil, nil, err
		}
		paths := 1
		if renameStatus(h.status) {
			paths = 2
		}
		if i+paths >= len(toks) || toks[i+1] == "" || toks[i+paths] == "" {
			return nil, nil, fmt.Errorf("diff 레코드의 경로가 모자라다(상태 %q)", sanitizeExcerpt([]byte(h.status), 20))
		}
		switch {
		case h.status == "D":
			name, _ := utf8Name(toks[i+1])
			deleted = append(deleted, name)
		case h.status == "A":
			dests[h.dstOID]++
		case renameStatus(h.status):
			from, lf := utf8Name(toks[i+1])
			to, lt := utf8Name(toks[i+2])
			raw = append(raw, pairAt{srcOID: h.srcOID, dstOID: h.dstOID, status: h.status,
				rename: model.Rename{From: from, To: to, Lossy: lf || lt}})
			dests[h.dstOID]++
		}
		i += 1 + paths
	}
	pairs = make([]model.Rename, 0, len(raw))
	for _, p := range raw {
		// 구체 옮김은 셋이 다 설 때만이다: 상태가 R100, 옛 OID == 새 OID(같은 내용), 그 OID 를 가진 목적지가 이 쌍 하나뿐.
		p.rename.Ambiguous = !(p.status == renameExact && p.srcOID == p.dstOID && dests[p.srcOID] == 1)
		pairs = append(pairs, p.rename)
	}
	return pairs, deleted, nil
}

// rawHead 는 --raw 레코드 머리(`:<옛 모드> <새 모드> <옛 OID> <새 OID> <상태>`)다.
type rawHead struct{ srcOID, dstOID, status string }

// parseRawHead 는 --raw 레코드 머리를 가른다. 모드는 6 자리 8진수, OID 는 전체 OID 꼴, 상태는 A · D · M · T · R<점수> 만 받는다.
func parseRawHead(tok string) (rawHead, error) {
	f := strings.Split(strings.TrimPrefix(tok, ":"), " ")
	if !strings.HasPrefix(tok, ":") || len(f) != 5 || !rawMode(f[0]) || !rawMode(f[1]) || checkOIDShape(f[2]) != nil ||
		checkOIDShape(f[3]) != nil || len(f[2]) != len(f[3]) {
		return rawHead{}, fmt.Errorf("diff --raw 레코드 머리 꼴이 아니다: %q", sanitizeExcerpt([]byte(tok), 120))
	}
	switch st := f[4]; {
	case st == "A", st == "D", st == "M", st == "T", renameStatus(st):
		return rawHead{srcOID: f[2], dstOID: f[3], status: st}, nil
	}
	return rawHead{}, fmt.Errorf("diff 레코드 상태 %q 를 받지 않는다", sanitizeExcerpt([]byte(f[4]), 20))
}

// rawMode 는 --raw 의 모드 칸(6 자리 8진수)인가다.
func rawMode(m string) bool {
	if len(m) != 6 {
		return false
	}
	for i := 0; i < len(m); i++ {
		if m[i] < '0' || m[i] > '7' {
			return false
		}
	}
	return true
}

// renameExact 는 유사도 100 의 옮김 상태 토큰이다. 같은 내용의 증거는 아니다(OID 를 맞댄다 - parseRawRenamesZ).
const renameExact = "R100"

// renameStatus 는 상태 토큰이 `R<0~100>` 인가다.
func renameStatus(st string) bool {
	if !strings.HasPrefix(st, "R") {
		return false
	}
	n, err := strconv.Atoi(st[1:])
	return err == nil && n >= 0 && n <= 100
}

// parseGitVersion 은 `git version 2.47.1` · `git version 2.54.0 (Apple Git-157)` · `git version 2.44.0.windows.1` 에서 주 · 부 판을 낸다.
func parseGitVersion(out string) (major, minor int, ok bool) {
	rest, found := strings.CutPrefix(strings.TrimSpace(out), "git version ")
	words := strings.Fields(rest)
	if !found || len(words) == 0 {
		return 0, 0, false
	}
	f := strings.SplitN(words[0], ".", 3)
	if len(f) < 2 {
		return 0, 0, false
	}
	major, err1 := strconv.Atoi(f[0])
	minor, err2 := strconv.Atoi(f[1])
	return major, minor, err1 == nil && err2 == nil
}

// lazyFetchGuarded 는 이 git 판이 GIT_NO_LAZY_FETCH 를 듣는가다. 판을 못 읽었으면 못 듣는다고 본다(닫힌 쪽).
func lazyFetchGuarded(major, minor int, ok bool) bool {
	return ok && (major > lazyFetchSince[0] || major == lazyFetchSince[0] && minor >= lazyFetchSince[1])
}

// repoLayout 은 `rev-parse --git-dir --git-common-dir --git-path objects --show-object-format` 의 답이다. 경로는 git 이 낸 그대로다
// (상대면 -C 자리 기준).
type repoLayout struct {
	GitDir, CommonDir, Objects, Format string
}

// parseRepoLayout 은 위 rev-parse 출력(네 줄)을 가른다. 줄 수가 다르거나 빈 줄 · 모르는 개체 형식이면 오류다.
func parseRepoLayout(out []byte) (repoLayout, error) {
	lines := strings.Split(strings.TrimSuffix(string(out), "\n"), "\n")
	if len(lines) != 4 || slices.Contains(lines, "") {
		return repoLayout{}, fmt.Errorf("rev-parse 출력이 네 줄이 아니다: %q", sanitizeExcerpt(out, 200))
	}
	l := repoLayout{GitDir: lines[0], CommonDir: lines[1], Objects: lines[2], Format: lines[3]}
	if _, ok := oidLen(l.Format); !ok {
		return repoLayout{}, fmt.Errorf("개체 형식 %q 를 모른다", sanitizeExcerpt([]byte(l.Format), 40))
	}
	return l, nil
}

// within 은 경로 p 가 root 이거나 그 아래인가다(둘 다 심볼릭 링크를 푼 절대경로로 부른다). 성분 경계로 잰다 - /repo-x 는 /repo 아래가 아니다.
func within(root, p string) bool {
	rel, err := filepath.Rel(root, p)
	if err != nil || filepath.IsAbs(rel) {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// parseAlternates 는 objects/info/alternates 의 경로 줄을 낸다(빈 줄 · `#` 줄은 건너뛴다). C 인용(`"` 로 시작)된 줄은 오류다 - 풀지 않은
// 경로로 담장을 재면 다른 자리를 잰다.
func parseAlternates(content []byte) ([]string, error) {
	var out []string
	for _, line := range strings.Split(string(content), "\n") {
		line = strings.TrimSuffix(line, "\r")
		switch {
		case line == "" || strings.HasPrefix(line, "#"):
			continue
		case strings.HasPrefix(line, `"`):
			return nil, fmt.Errorf("인용된 alternates 줄은 받지 않는다: %q", sanitizeExcerpt([]byte(line), 80))
		}
		out = append(out, line)
	}
	return out, nil
}

// errSymbolicRef 는 브랜치 ref 가 git 심볼릭 ref(`ref: …`)라는 뜻이다(parseBranchTip). 따라가지 않고 거절한다.
var errSymbolicRef = errors.New("브랜치 ref 가 심볼릭 ref 다")

// parseBranchTip 은 `for-each-ref --format=%(refname)%00%(symref)%00%(objectname)%00 refs/heads/<이름>` 출력에서 ref 가 **정확히** 그
// 이름인 레코드의 OID 를 낸다(패턴은 `refs/heads/<이름>/…` 도 맞춘다 - 그런 레코드는 건너뛴다). 없으면 found=false. 같은 ref 가 둘이거나
// 꼴이 다르면 오류다. 그 레코드의 symref 칸이 비지 않으면 errSymbolicRef 다 - git 은 심볼릭 ref 를 따라가 대상의 OID 를 내는데, 그 대상
// 파일은 경계 검사(refsWithin)가 잰 자리가 아니다.
func parseBranchTip(out []byte, ref string) (oid string, found bool, err error) {
	toks := strings.Split(string(out), "\x00")
	const fields = 3
	for i := 0; i+fields-1 < len(toks); i += fields {
		name := strings.TrimLeft(toks[i], "\n")
		if name != ref {
			continue
		}
		if found {
			return "", false, fmt.Errorf("ref %q 가 두 번 나왔다", ref)
		}
		if toks[i+1] != "" {
			return "", false, fmt.Errorf("%w(%s → %s)", errSymbolicRef, ref, sanitizeExcerpt([]byte(toks[i+1]), 120))
		}
		if err := checkOIDShape(toks[i+2]); err != nil {
			return "", false, fmt.Errorf("ref %q: %w", ref, err)
		}
		oid, found = toks[i+2], true
	}
	if rest := strings.TrimSpace(toks[len(toks)-1]); len(toks)%fields != 1 || rest != "" {
		return "", false, fmt.Errorf("for-each-ref 출력이 필드 %d 개로 안 떨어진다: %q", fields, sanitizeExcerpt(out, 120))
	}
	return oid, found, nil
}
