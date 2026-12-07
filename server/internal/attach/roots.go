package attach

import (
	"errors"
	"regexp"
	"strconv"
	"strings"
)

// Scope 는 쓰기 하나의 허용 뿌리 재료다 - **그 쓰기를 하는 세션 몫만**(스펙 4.6.1). 지어내지 않는다: 모르는 칸은 비워 둔다(그 뿌리 없음).
type Scope struct {
	// CC 는 그 세션의 Claude Code 세션 id 다(UUID 꼴만 받는다). 비면 (나) Claude 스크래치가 없다.
	CC string
	// TmpRoots 는 Claude 임시 뿌리 후보다(/tmp/claude-<euid>). ★ cc 를 몰라도 **늘** 넣는다 - 그 아래는 「지키는 구역」이라, cc · 뿌리
	// 신원(주인 · 권한)이 맞을 때 `<slug>/<CC>` 하위 트리만 (나)이고 그 밖은 어떤 attach_roots 로도 안 풀린다(설계 14절 P1).
	TmpRoots []string
	// Roots 는 (다) 요청이 가는 서버 항목의 attach_roots 다 - 허가 목적지 묶기(설정)를 지난 값만 온다. 허가 때 잰 신원(ID)이 지금 연
	// 디렉토리와 같을 때만 쓴다(P8 - 허가 뒤 뿌리 교체).
	Roots []Root
	// RepoRoots 는 (가) 그 세션이 묶인 저장소의 워크트리 자리다. U-REG 전이라 지금은 늘 비어 있다(자리만 둔다).
	RepoRoots []string
}

// Root 는 허가한 attach_roots 하나다: 적힌 경로와 허가 때 잰 신원(RootID - 「장치:inode」, 비면 신원 없음 - 쓰지 않는다).
type Root struct {
	Path string
	ID   string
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

// zone 은 Claude 임시 뿌리 하나의 지키는 구역이다. forms 는 그 구역의 어휘 꼴 전부(적힌 꼴 · /tmp 별칭 · 열었으면 실경로)이고, ok 는
// 그 뿌리를 열어 주인 · 권한을 확인했나다(아니면 구역 안 파일은 늘 거절).
type zone struct {
	forms []string
	ok    *root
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

// zoneForms 는 임시 뿌리의 어휘 꼴이다: formsOf 에 더해 `/tmp/…` 면 `/private/tmp/…` 도(뿌리를 못 열었을 때도 macOS 별칭 꼴을 지킨다).
func zoneForms(given, real string) []string {
	out := formsOf(given, real)
	for _, p := range []string{given, real} {
		if strings.HasPrefix(p, "/tmp/") || p == "/tmp" {
			out = append(out, "/private"+p)
		}
	}
	return SortPrefixes(dedup(out))
}

func dedup(ps []string) []string {
	seen := map[string]bool{}
	out := ps[:0:0]
	for _, p := range ps {
		if p != "" && !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	return out
}

// BroadRoot 는 attach_roots 로 받기에 너무 넓은 뿌리인가다: `/`, 마디 하나(`/Users` · `/tmp`), HOME 이나 그 위, `/Volumes/<이름>`,
// `/System/Volumes/Data`, `/private/<하나>`, `/mnt/<하나>` · `/media/<하나>` · `/run/media/<사용자>/<하나>`(Linux 마운트 뿌리),
// `/home` 아래 둘째 마디까지. 순수 함수다. 넓은 뿌리는 무시하고 doctor 가 한 줄 낸다.
func BroadRoot(real, homeReal string) bool {
	segs := segsUnder(real, "/")
	switch {
	case len(segs) <= 1:
		return true
	case homeReal != "" && within(homeReal, real):
		return true
	case len(segs) == 2 && (segs[0] == "Volumes" || segs[0] == "private" || segs[0] == "mnt" || segs[0] == "media" || segs[0] == "home"):
		return true
	case len(segs) <= 4 && segs[0] == "run" && len(segs) >= 2 && segs[1] == "media":
		return true
	case real == "/System/Volumes/Data" || within("/System/Volumes/Data", real):
		return true
	}
	return false
}

// HiddenHomeRoot 는 뿌리가 HOME 바로 밑 숨김 폴더(`~/.config` · `~/.ssh` · `~/.aws` 등 - 설정 · 열쇠 자리)이거나 그 아래인가다. 순수 함수다.
// 거절 규칙(deny.go)은 뿌리 **아래** 조각만 보므로 뿌리 자체가 그런 폴더면 그 안의 토큰 파일(`gh/hosts.yml` 등)이 숨김 조각 없이 통과한다 -
// 그래서 뿌리로 받지 않는다. 작업자 워크트리 · 스크린숏 자리(dotAllowed - `.claude` 등)는 거절 규칙과 같이 뺀다.
func HiddenHomeRoot(real, homeReal string) bool {
	if homeReal == "" || !within(real, homeReal) {
		return false
	}
	segs := segsUnder(real, homeReal)
	return len(segs) > 0 && strings.HasPrefix(segs[0], ".") && !dotAllowed[segs[0]]
}

// refusedRoot 는 사람이 고른 뿌리를 받지 않는 까닭이다: why 는 허가 때(IdentifyRoot)의 거절 글, note 는 쓸 때(prepare) 뺀 뿌리의 진단 줄이다.
type refusedRoot struct{ why, note string }

// rootRefusal 은 사람이 고른 뿌리(attach_roots · backfill 의 --root)로 받지 않는 까닭이다(받으면 nil). 허가 때(IdentifyRoot)와 쓸 때(prepare)가
// 이 한 판정을 지난다.
func rootRefusal(real, homeReal string) *refusedRoot {
	switch {
	case BroadRoot(real, homeReal):
		return &refusedRoot{"너무 넓은 폴더다(/ · 마디 하나 · HOME 이나 그 위 · 볼륨 뿌리)", "너무 넓은 attach_roots 를 뺐다"}
	case HiddenHomeRoot(real, homeReal):
		return &refusedRoot{"HOME 바로 밑 숨김 폴더(설정 · 열쇠 자리)이거나 그 아래다", "HOME 바로 밑 숨김 폴더인 attach_roots 를 뺐다"}
	}
	return nil
}

// RootID 는 디렉토리 신원 「장치:inode」다(허가 때 · 판정 때 같은 꼴).
func RootID(dev, ino uint64) string {
	return strconv.FormatUint(dev, 10) + ":" + strconv.FormatUint(ino, 10)
}

// IdentifyRoot 는 허가할 폴더를 열어(기호 링크를 따른다 - attach_roots 는 사람이 고른 폴더다) 신원(RootID)과 실경로를 낸다. 디렉토리가
// 아니거나 받지 않는 뿌리(rootRefusal - 너무 넓음 · HOME 밑 숨김 폴더)면 거절한다. fd attach --allow 가 이 값을 설정에 적고, 판정은 그 신원이 지금 연 디렉토리와 같을 때만
// 그 뿌리를 쓴다(허가 뒤 링크 대상 · 디렉토리 교체는 다시 허가해야 산다).
func IdentifyRoot(path, home string) (id, real string, err error) {
	g, ok := expandPath(path, home)
	if !ok {
		return "", "", errors.New("절대 경로가 아니다")
	}
	f, err := openDir(g, false)
	if err != nil {
		return "", "", err
	}
	defer f.Close()
	st, err := statFile(f)
	if err != nil || !st.dir {
		return "", "", errors.New("디렉토리가 아니다")
	}
	real, err = realPath(f)
	if err != nil {
		return "", "", err
	}
	if no := rootRefusal(real, homeRealOf(home)); no != nil {
		return "", "", errors.New(no.why)
	}
	return RootID(st.dev, st.ino), real, nil
}

func homeRealOf(home string) string {
	if home == "" {
		return ""
	}
	f, err := openDir(home, false)
	if err != nil {
		return ""
	}
	defer f.Close()
	r, _ := realPath(f)
	return r
}

// prepared 는 쓰기 하나 동안 쥐는 뿌리들이다.
type prepared struct {
	cc    string
	zones []zone   // Claude 임시 뿌리(지키는 구역)
	roots []root   // (다) · (가)
	notes []string // 못 쓴 뿌리의 까닭(진단 - 경로 없음)
}

// prepare 는 Scope 의 뿌리를 연다. 뿌리마다 핸들 실경로와 (장치, inode)를 쥐고, 못 열거나 조건에 안 맞는 뿌리는 빼고 까닭만 남긴다.
// 임시 뿌리는 기호 링크가 아니고(O_NOFOLLOW) 디렉토리이며 주인이 이 euid 이고 그룹 · 남 쓰기 비트가 없을 때만 (나)로 쓰고, 못 쓰는
// 임시 뿌리도 지키는 구역으로는 남긴다. attach_roots 는 허가 때 신원(Root.ID)이 지금 연 디렉토리와 같을 때만 쓴다.
func prepare(sc Scope, home string) *prepared {
	p := &prepared{}
	if ValidCC(sc.CC) {
		p.cc = sc.CC
	}
	homeReal := homeRealOf(home)
	open := func(kind rootKind, given string, nofollow bool, id string) (string, *root, string) {
		g, ok := expandPath(given, home)
		if !ok {
			return "", nil, "절대 경로가 아닌 뿌리를 뺐다"
		}
		f, err := openDir(g, nofollow)
		if err != nil {
			return g, nil, "못 여는 뿌리를 뺐다"
		}
		defer f.Close()
		st, err := statFile(f)
		if err != nil || !st.dir {
			return g, nil, "디렉토리가 아닌 뿌리를 뺐다"
		}
		real, err := realPath(f)
		if err != nil {
			return g, nil, "실제 경로를 못 읽은 뿌리를 뺐다"
		}
		r := &root{kind: kind, forms: formsOf(g, real), real: real, dev: st.dev, ino: st.ino}
		switch {
		case kind == rootTmp && (st.uid != euid() || st.perm&0o022 != 0):
			return g, r, "주인 · 권한이 안 맞는 임시 뿌리를 뺐다(그 아래는 지키는 구역으로만 남는다)"
		case kind == rootAttach && rootRefusal(real, homeReal) != nil:
			return g, nil, rootRefusal(real, homeReal).note
		case kind == rootAttach && id == "":
			return g, nil, "허가 신원이 없는 attach_roots 를 뺐다(fd attach --allow 로 다시 허가해라)"
		case kind == rootAttach && id != RootID(st.dev, st.ino):
			return g, nil, "허가 뒤 바뀐 attach_roots 를 뺐다(그 폴더 · 링크 대상이 허가 때와 다르다 - 맞으면 fd attach --allow 로 다시 허가해라)"
		}
		return g, r, ""
	}
	for _, t := range sc.TmpRoots {
		g, r, why := open(rootTmp, t, true, "")
		if g == "" {
			p.notes = append(p.notes, why)
			continue
		}
		z := zone{forms: zoneForms(g, "")}
		if r != nil {
			z.forms = SortPrefixes(dedup(append(z.forms, zoneForms(g, r.real)...)))
			if why == "" {
				z.ok = r
			}
		}
		if why != "" {
			p.notes = append(p.notes, why)
		}
		p.zones = append(p.zones, z)
	}
	add := func(kind rootKind, given, id string) {
		if _, r, why := open(kind, given, false, id); why != "" {
			p.notes = append(p.notes, why)
		} else {
			p.roots = append(p.roots, *r)
		}
	}
	for _, r := range sc.Roots {
		add(rootAttach, r.Path, r.ID)
	}
	for _, r := range sc.RepoRoots {
		add(rootRepo, r, "")
	}
	return p
}

// scratch 는 경로 x(적힌 꼴이든 실경로든)가 지키는 구역 안인가와, 안이면 그 판정이다: 거절 사유 또는 이 세션 하위 뿌리 바탕들
// (구역 꼴마다 `<꼴>/<slug>/<cc>`). 실경로(real)면 뿌리 신원이 연 때 그대로인지도 본다. ★ 적힌 경로와 실경로가 이 한 함수를 지난다 -
// 접두 짓기가 갈리지 않게(P3). cc 를 모르거나 · 뿌리를 입증 못 했거나 · 남의 cc 면 그 구역 안은 어떤 attach_roots 로도 안 풀린다(P1).
func (p *prepared) scratch(x string, real bool) (inside bool, bases []string, why string) {
	for _, z := range p.zones {
		for _, f := range z.forms {
			if !within(x, f) {
				continue
			}
			inside = true
			segs := segsUnder(x, f)
			switch {
			case z.ok == nil:
				return true, nil, ReasonScratchUnproven
			case p.cc == "":
				return true, nil, ReasonNoSession
			case len(segs) < 3 || segs[1] != p.cc:
				return true, nil, ReasonOtherSession
			case real && !z.ok.live():
				return true, nil, ReasonOutside
			}
			bases = append(bases, f+"/"+segs[0]+"/"+segs[1])
		}
	}
	return inside, bases, ""
}

// lexical 은 열기 전 어휘 거름이다(설계 I3 · m5): 적힌 경로가 이 세션 스크래치 하위 트리이거나 (다) · (가) 뿌리 꼴의 마디 안이 아니면
// 열지 않는다. 지키는 구역 안이면 그 판정(남의 cc · 세션 모름)이 열기 전에 끝난다.
func (p *prepared) lexical(written string) (bool, string) {
	if in, _, why := p.scratch(written, false); in {
		return why == "", why
	}
	for _, r := range p.roots {
		for _, f := range r.forms {
			if within(written, f) {
				return true, ""
			}
		}
	}
	return false, ""
}

// bases 는 경로 x 에 맞은 모든 뿌리의 바탕(거절 규칙이 뗄 접두)이다 - 스크래치면 `<꼴>/<slug>/<cc>`, 그 밖은 맞은 뿌리 꼴 전부(겹친
// 뿌리면 위 뿌리 기준도 함께 - P3). 지키는 구역 거절이면 사유다.
func (p *prepared) bases(x string, real bool) ([]string, string) {
	_, out, why := p.scratch(x, real)
	if why != "" {
		return nil, why
	}
	for _, r := range p.roots {
		for _, f := range r.forms {
			if within(x, f) {
				out = append(out, f)
			}
		}
	}
	return dedup(out), ""
}

// deniedUnder 는 경로 x 를 바탕마다 따로 거절 규칙에 돌린다 - 하나라도 거절이면 그 사유다(바탕이 없으면 전체 경로로 잰다 - 닫힌 쪽).
func deniedUnder(x string, bases []string) string {
	if len(bases) == 0 {
		return Denied(x, nil)
	}
	for _, b := range bases {
		if why := Denied(x, []string{b}); why != "" {
			return why
		}
	}
	return ""
}

// live 는 뿌리가 연 때의 그것인가다: 지금 실경로의 (장치, inode)가 연 핸들의 것과 같아야 한다.
func (r root) live() bool {
	st, err := lstatPath(r.real)
	return err == nil && st.dev == r.dev && st.ino == r.ino
}

// match 는 판정 결과다: 맞은 뿌리의 종류와 실경로 바탕(스크래치면 R/<slug>/<cc>).
type match struct {
	kind rootKind
	base string
}

// judge 는 실경로 real 이 이 세션 몫 뿌리 안인가를 정한다. 거절이면 고정 사유를 낸다. 지키는 구역(임시 뿌리)이 먼저다 - attach_roots
// 가 구역을 덮어도 남의 cc · 세션 모름 · 입증 못 한 뿌리는 안 푼다.
func (p *prepared) judge(real string) (match, string) {
	if in, _, why := p.scratch(real, true); in {
		if why != "" {
			return match{}, why
		}
		for _, z := range p.zones {
			if z.ok != nil && within(real, z.ok.real) {
				segs := segsUnder(real, z.ok.real)
				return match{kind: rootTmp, base: z.ok.real + "/" + segs[0] + "/" + segs[1]}, ""
			}
		}
		return match{}, ReasonScratchUnproven // 실경로가 어휘 꼴로만 맞았다(실경로 꼴이 아니다) - 닫힌 쪽
	}
	best := -1
	for i, r := range p.roots {
		if !within(real, r.real) || !r.live() {
			continue
		}
		if best < 0 || len(r.real) > len(p.roots[best].real) {
			best = i
		}
	}
	if best >= 0 {
		r := p.roots[best]
		return match{kind: r.kind, base: r.real}, ""
	}
	if inRepo(real) {
		return match{}, ReasonRepo
	}
	return match{}, ReasonOutside
}

// inRepo 는 p 위로 `.git` 이 있는가다(Lstat, `/` 까지). 못 볼 때(권한 등)는 없다고 본다 - 거절 사유 글만 가르는 자리다.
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

// gitWorktree 는 바탕 base 안에서 p 위로 가장 가까운 `.git` 의 디렉토리다(없으면 빈 글). ★ 「없음」(ENOENT · ENOTDIR)이 아닌 탐색
// 오류는 오류다 - 저장소 없음으로 접으면 무시 판정을 건너뛴다(P12, 부르는 쪽이 「판정 못 함」으로 닫는다).
func gitWorktree(p, base string) (string, error) {
	for d := parentDir(p); within(d, base); d = parentDir(d) {
		_, err := gitProbe(strings.TrimRight(d, "/") + "/.git")
		switch {
		case err == nil:
			return d, nil
		case !notExist(err):
			return "", err
		}
		if d == base || d == "/" {
			break
		}
	}
	return "", nil
}

// gitProbe 는 gitWorktree 의 `.git` 조회다(시험이 탐색 오류를 끼운다).
var gitProbe = lstatPath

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
	usable = len(p.roots)
	for _, z := range p.zones {
		if z.ok != nil {
			usable++
		}
	}
	return usable, p.notes
}
