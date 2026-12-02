package judge

import (
	"slices"
	"strings"

	"github.com/kweiza/flightdeck/internal/model"
)

// 카드에 서브 프로젝트 붙이기 - 카드의 경로로 갈래를 **읽을 때** 계산한다(저장하지 않는다). 사람이 고른 고정(item.subproject_pin)이
// 정의에 살아 있으면 그것이 이긴다. 순수 함수 셋이다: SubprojectScopeOf(정의 · 명부를 한 번 색인) · SubprojectOf(경로만으로 자동) ·
// AttachOf(고정을 얹은 최종). 읽는 쪽(service 의 show · board · 서브 프로젝트 목록 · 고정 쓰기 응답)은 모두 이 셋만 거친다.
//
// ★ 갈래는 겹침 · 선점 · 레인 · 추천 판정에 안 들어간다 - 그 함수들은 SubprojectScope 도 고정도 받지 않는다(감사 시험).

// 갈래의 종류다.
const (
	BranchSubproject = "subproject" // 이 저장소 안 서브 프로젝트 범위
	BranchMember     = "member"     // 루트를 볼 때 명부 멤버의 자리(4.12.2 의 한 갈래 목록)
)

// 갈래 판정의 까닭(SubprojectAttach.Why)이다.
const (
	AttachInside  = "inside"   // 경로가 모두 한 갈래 안이다
	AttachPinned  = "pinned"   // 사람이 고정한 서브 프로젝트다
	AttachNone    = "none"     // 살아 있는 정의가 없고 멤버 자리에도 안 닿았다(갈래가 없는 프로젝트의 화면)
	AttachNoPaths = "no_paths" // 경로가 없다(빈 paths · 공백뿐)
	AttachWider   = "wider"    // 어느 갈래보다 넓은 경로가 있다(저장소 전체 `.` 포함)
	AttachSpan    = "span"     // 두 갈래 이상에 걸친다
	AttachOutside = "outside"  // 어느 갈래에도 안 드는 경로가 있다(절대경로 · `..` 성분 포함)
)

// 고정이 정의에 없는 까닭(PinLost.Why)이다.
const (
	PinGone     = "gone"     // 그 이름의 정의가 없다(지웠다)
	PinShadowed = "shadowed" // 정의는 있으나 명부와 겹쳐 가려졌다
)

// SubprojectSpanMax 는 프로젝트 몫 카드가 싣는 닿은 갈래의 상한이다. 넘은 수는 SpanMore 다 - 보드 응답 한 카드의 크기를 묶는다.
const SubprojectSpanMax = 8

// BranchRef 는 갈래 하나다.
type BranchRef struct {
	Kind string `json:"kind"` // BranchSubproject · BranchMember
	Name string `json:"name"` // 서브 프로젝트 이름 · 멤버 프로젝트 id
}

// branchLess 는 갈래 목록의 순서다: 서브 프로젝트(이름순)가 먼저, 멤버(id 순)가 뒤. 걸침 목록 · 시험 · 화면이 이 하나를 쓴다.
func branchLess(a, b BranchRef) int {
	if a.Kind != b.Kind {
		if a.Kind == BranchSubproject {
			return -1
		}
		if b.Kind == BranchSubproject {
			return 1
		}
		return strings.Compare(a.Kind, b.Kind)
	}
	return strings.Compare(a.Name, b.Name)
}

// SubprojectShadow 는 명부와 겹쳐 가려진 정의 하나다. Code 는 쓰기 거절과 같은 코드(name_taken · member_overlap), Member 는
// member_overlap 이면 겹친 멤버 id 다.
type SubprojectShadow struct {
	Name   string `json:"name"`
	Code   string `json:"code"`
	Member string `json:"member,omitempty"`
}

// PinLost 는 고정한 이름이 지금 갈래로 살아 있지 않다는 표지다(그때 갈래는 자동 판정이다).
type PinLost struct {
	Name string `json:"name"`
	Why  string `json:"why"` // PinGone · PinShadowed
}

// SubprojectAttach 는 카드 하나의 갈래다(응답에 그대로 나간다). Branch 가 없으면 프로젝트 몫이다.
type SubprojectAttach struct {
	Branch   *BranchRef  `json:"branch,omitempty"`
	Pinned   bool        `json:"pinned,omitempty"`
	Why      string      `json:"why"`
	Span     []BranchRef `json:"span,omitempty"`      // 프로젝트 몫일 때 닿은 갈래(branchLess 순, SubprojectSpanMax 까지)
	SpanMore int         `json:"span_more,omitempty"` // 상한을 넘은 닿은 갈래 수
	PinLost  *PinLost    `json:"pin_lost,omitempty"`
}

// SubprojectScope 는 프로젝트 하나의 갈래 판정 재료다. 읽을 때마다 SubprojectScopeOf 로 한 번 짓고 카드마다 AttachOf 로 쓴다.
type SubprojectScope struct {
	Project  string
	Live     []model.Subproject // 가려지지 않은 정의, 이름순
	Shadowed []SubprojectShadow // 명부와 겹쳐 가려진 정의, 이름순
	seats    []memberSeat       // 멤버 자리(루트 프로젝트일 때만, memberSeats - 자리마다 주인 하나)
	tree     *scopeNode         // 살아 있는 범위와 멤버 자리의 성분 나무 - 경로 하나를 한 번 걸어 내린다
	live     map[string]bool
	shadow   map[string]bool
}

// scopeNode 는 범위 · 자리 성분 나무의 마디다. at 은 이 마디에서 끝나는 범위의 정의 이름(손으로 고친 원장이면 둘 이상일 수 있다),
// below 는 이 마디 **아래**(자신 제외)에서 끝나는 정의 이름(정렬 · 중복 없음)이다 - 「이 경로보다 좁은 범위」를 한 번에 낸다. seat 은
// 이 마디가 멤버 자리면 그 멤버 id(자리마다 하나 - memberSeats), seatsBelow 는 이 마디 아래(자신 제외)의 멤버 자리 id(정렬)다.
type scopeNode struct {
	kids       map[string]*scopeNode
	at         []string
	below      []string
	seat       string
	seatsBelow []string
}

// Branches 는 살아 있는 갈래(서브 프로젝트 · 멤버 자리) 수다. 0 이면 이 프로젝트에는 갈래가 없다(why none).
func (s SubprojectScope) Branches() int { return len(s.Live) + len(s.seats) }

// Members 는 갈래인 멤버 자리의 멤버 id 다(id 순, 자리마다 하나).
func (s SubprojectScope) Members() []string {
	out := make([]string, 0, len(s.seats))
	for _, m := range s.seats {
		out = append(out, m.id)
	}
	return out
}

// SubprojectScopeOf 는 프로젝트 project 의 정의 defs 를 그 명부 roster 로 「살아 있음 / 가려짐」으로 가르고 범위 · 멤버 자리를 한 번
// 색인한다. 순수 함수다.
//
// ★ 가려짐은 쓰기 거절과 **같은 술어**다(subprojectRosterClash): 이름이 프로젝트 키 · 명부 id 와 같거나(name_taken), 이 프로젝트가
// 루트일 때 범위가 멤버 자리와 겹친다(member_overlap). 정의끼리의 겹침 · 수 상한은 가려짐이 아니다(쓰기만 막는다).
// ★ 멤버 자리는 이 프로젝트가 명부의 루트일 때만 갈래다(멤버 path 는 루트 상대다).
func SubprojectScopeOf(project string, roster Roster, defs []model.Subproject) SubprojectScope {
	s := SubprojectScope{Project: project, tree: &scopeNode{}, live: map[string]bool{}, shadow: map[string]bool{}}
	sorted := slices.Clone(defs)
	slices.SortFunc(sorted, func(a, b model.Subproject) int { return strings.Compare(a.Name, b.Name) })
	for _, d := range sorted {
		if r := subprojectRosterClash(d.Name, d.Paths, project, roster); r != nil {
			s.Shadowed = append(s.Shadowed, SubprojectShadow{Name: d.Name, Code: r.Code, Member: r.Member})
			s.shadow[d.Name] = true
			continue
		}
		s.Live = append(s.Live, d)
		s.live[d.Name] = true
		for _, p := range d.Paths {
			s.tree.insert(components(p), d.Name)
		}
	}
	if roster.Root == project {
		s.seats = roster.memberSeats()
		for _, m := range s.seats {
			s.tree.node(m.comps).seat = m.id // 자리마다 주인 하나라 덮을 일이 없다(memberSeats)
		}
	}
	s.tree.seal()
	return s
}

func (n *scopeNode) insert(comps []string, name string) {
	if len(comps) == 0 {
		return // 저장소 전체는 범위가 아니다(CanonicalScope 가 막는다) - 손 원장의 빈 경로는 아무 데도 안 닿는다
	}
	if n = n.node(comps); !slices.Contains(n.at, name) {
		n.at = append(n.at, name)
	}
}

// node 는 성분 comps 의 마디다(없으면 만든다).
func (n *scopeNode) node(comps []string) *scopeNode {
	for _, c := range comps {
		if n.kids == nil {
			n.kids = map[string]*scopeNode{}
		}
		k := n.kids[c]
		if k == nil {
			k = &scopeNode{}
			n.kids[c] = k
		}
		n = k
	}
	return n
}

// seal 은 마디마다 below(아래에서 끝나는 정의 이름) · seatsBelow(아래의 멤버 자리)를 채우고 이 마디와 아래의 정의 이름 · 자리 전부를
// 낸다.
func (n *scopeNode) seal() (names, seats []string) {
	for _, k := range n.kids {
		kn, ks := k.seal()
		n.below = append(n.below, kn...)
		n.seatsBelow = append(n.seatsBelow, ks...)
	}
	slices.Sort(n.below)
	n.below = slices.Compact(n.below)
	slices.Sort(n.seatsBelow)
	slices.Sort(n.at)
	names = append(slices.Clone(n.below), n.at...)
	slices.Sort(names)
	seats = slices.Clone(n.seatsBelow)
	if n.seat != "" {
		seats = append(seats, n.seat)
	}
	return slices.Compact(names), seats
}

// pathFall 은 경로 하나가 갈래들과 어떤 관계인가다.
type pathFall struct {
	inside  []BranchRef // 이 경로를 품는 갈래
	wider   []BranchRef // 이 경로가 품는(더 좁은) 갈래
	outside bool        // 어느 갈래와도 안 닿는다
}

// fall 은 경로 p(항목 paths 의 원소, 저장된 글 그대로) 하나의 귀속이다. 빈 글이면 ok 가 거짓이다(세지 않는다).
//
// 순서: ① 원문의 절대경로(`/` 시작) · `..` 성분은 범위 밖이다 - 멤버 검사 **앞**이다(`other/../services/api/x` 가 정리돼 멤버로
// 들어가지 않게). ② 성분 나무를 한 번 걸어 내린다. 경로를 품는(같은 자리 포함) 멤버 자리 가운데 가장 긴 것이 있으면 「안」은 그
// 멤버 하나다(중첩 멤버는 안쪽 자리가 이긴다 - 발자국 귀속 AttributePath 와 같은 고르기). 없으면 경로를 품는 범위(같은 자리 포함)의
// 정의가 「안」이다. ③ 경로가 품는(더 좁은, 자신 제외) 범위 · 멤버 자리는 「넓음」이다 - 정의끼리와 멤버끼리가 같은 규칙이다(멤버
// a · a/b 에서 경로 `a` 는 a 안이면서 a/b 보다 넓어 프로젝트 몫 wider 다). 성분 0 인 `.` 은 모든 갈래보다 넓다. ④ 아무것과도 안 닿으면
// 범위 밖이다. 비교는 성분 단위 · 대소문자를 가린다(pathRelated 와 같다). 글롭 글자는 글자 그대로다.
// ★ 살아 있는 정의는 멤버 자리와 겹치지 않는다(겹치면 가려진다 - member_overlap) - 그래서 한 경로가 멤버 「안」이면서 정의 「안」일
// 수 없다.
func (s SubprojectScope) fall(p string) (pathFall, bool) {
	t := strings.TrimSpace(p)
	if t == "" {
		return pathFall{}, false
	}
	if strings.HasPrefix(t, "/") || hasDotDot(t) {
		return pathFall{outside: true}, true
	}
	comps := components(t)
	var f pathFall
	seat := ""
	n := s.tree
	for _, c := range comps {
		if n = n.kids[c]; n == nil {
			break
		}
		if n.seat != "" {
			seat = n.seat
		}
		for _, name := range n.at {
			f.inside = append(f.inside, BranchRef{Kind: BranchSubproject, Name: name})
		}
	}
	if seat != "" {
		f.inside = []BranchRef{{Kind: BranchMember, Name: seat}}
	}
	if n != nil {
		for _, name := range n.below {
			f.wider = append(f.wider, BranchRef{Kind: BranchSubproject, Name: name})
		}
		if len(comps) == 0 {
			for _, name := range n.at { // 뿌리 마디 - 손 원장에도 at 은 비지만 같은 규칙으로 둔다
				f.wider = append(f.wider, BranchRef{Kind: BranchSubproject, Name: name})
			}
		}
		for _, id := range n.seatsBelow {
			f.wider = append(f.wider, BranchRef{Kind: BranchMember, Name: id})
		}
	}
	f.outside = len(f.inside) == 0 && len(f.wider) == 0
	return f, true
}

// hasDotDot 은 빗금으로 나눈 성분에 `..` 가 있는가다(나누지 않고 훑는다 - 카드 1000 × 경로 100 을 한 읽기에서 잰다).
func hasDotDot(p string) bool {
	for p != "" {
		i := strings.IndexByte(p, '/')
		if i < 0 {
			return p == ".."
		}
		if p[:i] == ".." {
			return true
		}
		p = p[i+1:]
	}
	return false
}

// SubprojectOf 는 경로 paths 만으로 정한 자동 갈래다. 순수 함수다. 카드 규칙(순서대로 첫 참):
//
//  1. 살아 있는 정의가 없고 멤버 자리에도 안 닿았으면 프로젝트 몫 · none(경로 0 이어도 - 갈래가 없는 프로젝트 · 루트 파일만 고치는
//     카드의 화면은 그대로다).
//  2. 경로가 없으면(빈 paths · 공백뿐) 프로젝트 몫 · no_paths.
//  3. 넓음도 밖도 없고 닿은 갈래가 하나면 그 갈래 · inside.
//  4. 그 밖은 프로젝트 몫이고 까닭은 wider(넓은 경로가 있다) → span(닿은 갈래가 둘 이상) → outside 순이다. 닿은 갈래는 Span 에
//     싣는다(branchLess 순, SubprojectSpanMax 까지, 넘은 수는 SpanMore).
//
// 입력 순서를 바꿔도 결과가 같다(집합 · 정렬).
func SubprojectOf(paths []string, s SubprojectScope) SubprojectAttach {
	if s.Branches() == 0 {
		return SubprojectAttach{Why: AttachNone}
	}
	var touched []BranchRef
	n, wider, outside := 0, false, false
	for _, p := range paths {
		f, ok := s.fall(p)
		if !ok {
			continue
		}
		n++
		touched = append(touched, f.inside...)
		touched = append(touched, f.wider...)
		wider = wider || len(f.wider) > 0
		outside = outside || f.outside
	}
	slices.SortFunc(touched, branchLess)
	touched = slices.Compact(touched)
	if len(s.Live) == 0 && len(touched) == 0 {
		return SubprojectAttach{Why: AttachNone}
	}
	if n == 0 {
		return SubprojectAttach{Why: AttachNoPaths}
	}
	if !wider && !outside && len(touched) == 1 {
		b := touched[0]
		return SubprojectAttach{Branch: &b, Why: AttachInside}
	}
	out := SubprojectAttach{Why: AttachOutside}
	switch {
	case wider:
		out.Why = AttachWider
	case len(touched) >= 2:
		out.Why = AttachSpan
	}
	if len(touched) > SubprojectSpanMax {
		out.SpanMore = len(touched) - SubprojectSpanMax
		touched = touched[:SubprojectSpanMax]
	}
	if len(touched) > 0 {
		out.Span = touched
	}
	return out
}

// AttachOf 는 사람의 고정 pin(빈 글이면 자동)을 얹은 최종 갈래다. 순수 함수다.
//
//   - 고정이 없으면 SubprojectOf 그대로다.
//   - 고정한 이름이 살아 있는 정의면 그 서브 프로젝트 · pinned 다(경로와 무관 - 빈 경로 · 범위 밖이어도).
//   - 가려졌으면 PinLost{shadowed}, 정의에 없으면 PinLost{gone} 을 단 자동 판정이다(고정은 원장에 남는다 - 같은 이름을 다시 정의하면
//     다시 붙는다).
func AttachOf(paths []string, pin string, s SubprojectScope) SubprojectAttach {
	if pin == "" {
		return SubprojectOf(paths, s)
	}
	if s.live[pin] {
		return SubprojectAttach{Branch: &BranchRef{Kind: BranchSubproject, Name: pin}, Pinned: true, Why: AttachPinned}
	}
	out := SubprojectOf(paths, s)
	why := PinGone
	if s.shadow[pin] {
		why = PinShadowed
	}
	out.PinLost = &PinLost{Name: pin, Why: why}
	return out
}

// PinTarget 은 고정 쓰기가 이름 name 을 지금 받을 수 있는가다: 살아 있는 정의면 nil, 가려졌으면 그 가려짐, 없으면 not_found 거절이다.
// 순수 함수다. 고정 풀기(자동)는 이 판정을 안 거친다 - 복구 동작이라 늘 받는다.
func (s SubprojectScope) PinTarget(name string) (*SubprojectShadow, bool) {
	if s.live[name] {
		return nil, true
	}
	for i := range s.Shadowed {
		if s.Shadowed[i].Name == name {
			return &s.Shadowed[i], false
		}
	}
	return nil, false
}
