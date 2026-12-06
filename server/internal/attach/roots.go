package attach

import (
	"regexp"
	"strings"
)

// Scope 는 쓰기 하나의 허용 뿌리 재료다 - **그 쓰기를 하는 세션 몫만**(스펙 4.6.1). 지어내지 않는다: 모르는 칸은 비워 둔다(그 뿌리 없음).
type Scope struct {
	// CC 는 그 세션의 Claude Code 세션 id 다(UUID 꼴만 받는다). 비면 (나) Claude 스크래치가 없다.
	CC string
	// TmpRoots 는 Claude 임시 뿌리 후보다(/tmp/claude-<euid>). 그 아래 `<slug>/<CC>` 하위 트리만 (나)다.
	TmpRoots []string
	// Roots 는 (다) 요청이 가는 서버 항목의 attach_roots 다 - 허가 목적지 묶기(설정)를 지난 값만 온다.
	Roots []string
	// RepoRoots 는 (가) 그 세션이 묶인 저장소의 워크트리 자리다. U-REG 전이라 지금은 늘 비어 있다(자리만 둔다).
	RepoRoots []string
}

// uuidRE 는 cc id 꼴이다(빈 값 · `..` · 경로 조각을 막는다).
var uuidRE = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// ValidCC 는 s 가 cc id 꼴인가다.
func ValidCC(s string) bool { return uuidRE.MatchString(s) }

type rootKind int

const (
	rootTmp    rootKind = iota // Claude 임시 뿌리(그 아래 slug/cc 판정)
	rootAttach                 // (다)
	rootRepo                   // (가)
)

// root 는 연 뿌리 하나다: 적힌 꼴 · 핸들 실경로 · (장치, inode).
type root struct {
	kind     rootKind
	forms    []string // 어휘 꼴: 적힌 꼴(정리) · 실경로 · /private 뗀 실경로
	real     string
	dev, ino uint64
}

// formsOf 는 board.py roots_of 의 접두 꼴이다: 적힌 꼴 · 실경로 · `/private/` 로 시작하면 그것을 뗀 꼴.
func formsOf(given, real string) []string {
	set := map[string]bool{given: true, real: true}
	for _, p := range []string{given, real} {
		if strings.HasPrefix(p, "/private/") {
			set[p[len("/private"):]] = true
		}
	}
	out := make([]string, 0, len(set))
	for p := range set {
		if p != "" {
			out = append(out, p)
		}
	}
	return SortPrefixes(out)
}

// BroadRoot 는 attach_roots 로 받기에 너무 넓은 뿌리인가다: `/`, 마디 하나(`/Users` · `/tmp`), HOME 이나 그 위, `/Volumes/<이름>`,
// `/System/Volumes/Data`, `/private/<하나>`. 순수 함수다. 넓은 뿌리는 무시하고 doctor 가 한 줄 낸다.
func BroadRoot(real, homeReal string) bool {
	segs := segsUnder(real, "/")
	switch {
	case len(segs) <= 1:
		return true
	case homeReal != "" && within(homeReal, real):
		return true
	case len(segs) == 2 && (segs[0] == "Volumes" || segs[0] == "private"):
		return true
	case real == "/System/Volumes/Data" || within("/System/Volumes/Data", real):
		return true
	}
	return false
}

// prepared 는 쓰기 하나 동안 쥐는 뿌리들이다.
type prepared struct {
	cc    string
	roots []root
	notes []string // 못 쓴 뿌리의 까닭(진단 - 경로 없음)
}

// prepare 는 Scope 의 뿌리를 연다. 뿌리마다 핸들 실경로와 (장치, inode)를 쥐고, 못 열거나 조건에 안 맞는 뿌리는 빼고 까닭만 남긴다.
// 임시 뿌리는 기호 링크가 아니고(O_NOFOLLOW) 디렉토리이며 주인이 이 euid 이고 그룹 · 남 쓰기 비트가 없을 때만 쓴다.
func prepare(sc Scope, home string) *prepared {
	p := &prepared{}
	if ValidCC(sc.CC) {
		p.cc = sc.CC
	}
	homeReal := ""
	if home != "" {
		if f, err := openDir(home, false); err == nil {
			homeReal, _ = realPath(f)
			_ = f.Close()
		}
	}
	add := func(kind rootKind, given string, nofollow bool) {
		g, ok := expandPath(given, home)
		if !ok {
			p.notes = append(p.notes, "절대 경로가 아닌 뿌리를 뺐다")
			return
		}
		f, err := openDir(g, nofollow)
		if err != nil {
			p.notes = append(p.notes, "못 여는 뿌리를 뺐다")
			return
		}
		defer f.Close()
		st, err := statFile(f)
		if err != nil || !st.dir {
			p.notes = append(p.notes, "디렉토리가 아닌 뿌리를 뺐다")
			return
		}
		real, err := realPath(f)
		if err != nil {
			p.notes = append(p.notes, "실제 경로를 못 읽은 뿌리를 뺐다")
			return
		}
		if kind == rootTmp && (st.uid != euid() || st.perm&0o022 != 0) {
			p.notes = append(p.notes, "주인 · 권한이 안 맞는 임시 뿌리를 뺐다")
			return
		}
		if kind == rootAttach && BroadRoot(real, homeReal) {
			p.notes = append(p.notes, "너무 넓은 attach_roots 를 뺐다")
			return
		}
		p.roots = append(p.roots, root{kind: kind, forms: formsOf(g, real), real: real, dev: st.dev, ino: st.ino})
	}
	for _, r := range sc.TmpRoots {
		add(rootTmp, r, true)
	}
	for _, r := range sc.Roots {
		add(rootAttach, r, false)
	}
	for _, r := range sc.RepoRoots {
		add(rootRepo, r, false)
	}
	return p
}

// lexicallyInside 는 적힌 경로(정리한 꼴)가 어느 뿌리의 어휘 꼴 마디 안인가다 - 아니면 열지 않는다(설계 I3).
func (p *prepared) lexicallyInside(written string) bool {
	for _, r := range p.roots {
		for _, f := range r.forms {
			if within(written, f) {
				return true
			}
		}
	}
	return false
}

// live 는 뿌리가 연 때의 그것인가다: 지금 실경로의 (장치, inode)가 연 핸들의 것과 같아야 한다.
func (r root) live() bool {
	st, err := lstatPath(r.real)
	return err == nil && st.dev == r.dev && st.ino == r.ino
}

// match 는 판정 결과다: 맞은 뿌리의 실경로 바탕(스크래치면 R/<slug>/<cc>)과 거절 규칙의 접두 꼴.
type match struct {
	kind     rootKind
	base     string
	prefixes []string
}

// judge 는 실경로 real 이 이 세션 몫 뿌리 안인가를 정한다. 거절이면 고정 사유를 낸다. 다른 세션 스크래치는 (다)보다 먼저 거절한다 -
// attach_roots 가 임시 뿌리를 덮어도 남의 cc 하위 트리는 안 푼다.
func (p *prepared) judge(real string) (match, string) {
	for _, r := range p.roots {
		if r.kind != rootTmp || !within(real, r.real) {
			continue
		}
		if !r.live() {
			return match{}, ReasonOutside
		}
		segs := segsUnder(real, r.real)
		if p.cc == "" {
			return match{}, ReasonNoSession
		}
		if len(segs) < 3 || segs[1] != p.cc {
			return match{}, ReasonOtherSession
		}
		base := r.real + "/" + segs[0] + "/" + segs[1]
		var pre []string
		for _, f := range r.forms {
			pre = append(pre, f+"/"+segs[0]+"/"+segs[1])
		}
		return match{kind: rootTmp, base: base, prefixes: SortPrefixes(append(pre, p.allForms()...))}, ""
	}
	best := -1
	for i, r := range p.roots {
		if r.kind == rootTmp || !within(real, r.real) || !r.live() {
			continue
		}
		if best < 0 || len(r.real) > len(p.roots[best].real) {
			best = i
		}
	}
	if best >= 0 {
		r := p.roots[best]
		return match{kind: r.kind, base: r.real, prefixes: p.allForms()}, ""
	}
	if inRepo(real) {
		return match{}, ReasonRepo
	}
	return match{}, ReasonOutside
}

// allForms 는 모든 뿌리의 어휘 꼴이다(길이 내림차순) - board.py ROOT_PREFIXES 의 자리다.
func (p *prepared) allForms() []string {
	var out []string
	for _, r := range p.roots {
		out = append(out, r.forms...)
	}
	return SortPrefixes(out)
}

// inRepo 는 p 위로 `.git` 이 있는가다(Lstat, `/` 까지).
func inRepo(p string) bool {
	for d := parentDir(p); ; d = parentDir(d) {
		if _, err := lstatPath(strings.TrimRight(d, "/") + "/.git"); err == nil {
			return true
		}
		if d == "/" {
			return false
		}
	}
}

// gitWorktree 는 바탕 base 안에서 p 위로 가장 가까운 `.git` 의 디렉토리다(없으면 빈 글).
func gitWorktree(p, base string) string {
	for d := parentDir(p); within(d, base); d = parentDir(d) {
		if _, err := lstatPath(strings.TrimRight(d, "/") + "/.git"); err == nil {
			return d
		}
		if d == base || d == "/" {
			break
		}
	}
	return ""
}

func parentDir(p string) string {
	i := strings.LastIndex(p, "/")
	if i <= 0 {
		return "/"
	}
	return p[:i]
}

// RootReport 는 Scope 의 뿌리를 열어 쓸 수 있는 수와 뺀 까닭들이다(fd doctor - 경로를 안 싣는다).
func RootReport(sc Scope, home string) (usable int, notes []string) {
	p := prepare(sc, home)
	return len(p.roots), p.notes
}
