package judge

import (
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"
	"unicode"

	"github.com/kweiza/flightdeck/internal/model"
)

// 서브 프로젝트 정의: 프로젝트 하나 안의 이름 붙은 경로 범위(증분 024). 이 파일은 그 순수 규칙이다: 이름 꼴, 범위 정리, 지금
// 정의 · 명부와 부딪히는가, 고친 앞뒤, 개정 사슬을 거꾸로 걸은 이력. 읽고 쓰는 것은 store, 순서는 service.ReviseSubprojects 다.

// 서브 프로젝트의 상한이다. 정의 수는 **새 이름을 더할 때만** 잰다 - 상한에 닿은 프로젝트도 있는 이름을 고치거나 지울 수 있어야
// 한다(줄이는 길이 막히면 안 된다).
const (
	SubprojectMaxDefs      = 100 // 프로젝트 하나의 정의 수
	SubprojectMaxPaths     = 32  // 범위 하나의 경로 수
	SubprojectMaxPathBytes = 512 // 경로 하나의 바이트
)

// subprojectName 은 이름 꼴이다. 증분 024 의 CHECK 와 같은 정규식이다 - 스키마가 최후 방어이고 여기가 사유를 대는 1차 방어다.
var subprojectName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,39}$`)

// ValidSubprojectName 은 name 이 서브 프로젝트 이름 꼴인가다: 소문자 · 숫자로 시작하고 소문자 · 숫자 · `-` 로 40자까지.
func ValidSubprojectName(name string) bool { return subprojectName.MatchString(name) }

// CanonicalScope 는 범위 원문 raw 를 정리한다: 경로마다 성분으로 정리하고(`a/` · `a//./` 는 `a`) 정렬 · 중복 제거한다. 받을 수
// 없으면 사유를 담은 오류다. 순수 함수다.
//
// ★ 검사는 두 번이다(canonicalScopePath). **정리 전 원문**을 다듬지 않고 잰다: 앞뒤 공백(끝 탭 · 개행 포함), 바이트 상한, 좌표계
// (JudgePathCoordinate - 역슬래시 · Windows · NUL), 제어 문자, 절대경로(`/` 시작), `..` 성분, 글롭 문자(`* ? [`). 정리한 뒤에 재면
// `a/../b` 가 `b` 로 접혀 오류가 숨는다(components 의 원칙 - 조용한 정규화는 입력 오류를 감춘다). 그리고 **정리된 값**을 같은
// 검사로 다시 잰다: `./C:/src` 는 원문에선 드라이브 꼴이 아니지만 정리하면 `C:/src` 다 - 저장값은 늘 그대로 다시 받아지는 꼴이어야
// 한다(저장값 재제출이 거절되면 rm · set 으로 고칠 길이 꼬인다). 정리 뒤 성분이 0 인 경로(`.` · `./`)는 저장소 전체라 범위가 아니다.
// ★ 한 범위 안에서 서로 품는 경로(`a` 와 `a/b`)는 거절한다 - 「a 하나로 적어라」. 말없이 하나로 접으면 사람이 적은 것과 저장된
// 것이 달라진다. 대소문자는 가린다(git 경로와 같다).
func CanonicalScope(raw []string) ([]string, error) {
	if len(raw) == 0 {
		return nil, fmt.Errorf("경로가 없다 - 범위는 저장소 상대 경로 하나 이상이다")
	}
	if len(raw) > SubprojectMaxPaths {
		return nil, fmt.Errorf("경로가 %d 개다 - 범위 하나는 %d 개까지다(위 디렉토리 하나로 묶어라)", len(raw), SubprojectMaxPaths)
	}
	seen := map[string]bool{}
	var out []string
	for _, p := range raw {
		c, err := canonicalScopePath(p)
		if err != nil {
			return nil, err
		}
		if !seen[c] {
			seen[c] = true
			out = append(out, c)
		}
	}
	sort.Strings(out)
	for i := range out {
		for j := i + 1; j < len(out); j++ {
			if pathRelated(components(out[i]), components(out[j])) {
				return nil, fmt.Errorf("%q 와 %q 는 한쪽이 다른 쪽을 품는다 - 바깥 경로 하나로 적어라", out[i], out[j])
			}
		}
	}
	return out, nil
}

// canonicalScopePath 는 경로 하나를 원문에서 재고 성분으로 정리한 뒤, 정리된 값을 다시 잰다(CanonicalScope 의 ★).
func canonicalScopePath(raw string) (string, error) {
	if err := checkScopePathText(raw); err != nil {
		return "", err
	}
	c := strings.Join(components(raw), "/")
	if c == "" {
		return "", fmt.Errorf("%s 는 저장소 전체다 - 범위는 그 안의 디렉토리 · 파일이다", clipPath(raw))
	}
	if err := checkScopePathText(c); err != nil {
		return "", fmt.Errorf("%s 를 정리하면 %s 인데 그 꼴을 받을 수 없다: %w", clipPath(raw), clipPath(c), err)
	}
	return c, nil
}

// checkScopePathText 는 경로 글 하나를 **다듬지 않고** 잰다 - 원문과 정리된 값이 같은 검사를 지난다.
func checkScopePathText(p string) error {
	switch {
	case strings.TrimSpace(p) == "":
		return fmt.Errorf("빈 경로가 있다 - 저장소 상대 경로를 적어라")
	case len(p) > SubprojectMaxPathBytes:
		return fmt.Errorf("경로 %s 가 %d 바이트다 - 경로 하나는 %d 바이트까지다", clipPath(p), len(p), SubprojectMaxPathBytes)
	case strings.TrimSpace(p) != p:
		return fmt.Errorf("경로 %q 앞뒤에 공백(탭 · 개행 포함)이 있다 - 다듬어 받지 않는다", clipPath(p))
	}
	if v := JudgePathCoordinate(p); !v.OK {
		return fmt.Errorf("%s", v.Reason)
	}
	if strings.IndexFunc(p, unicode.IsControl) >= 0 {
		return fmt.Errorf("경로 %q 에 제어 문자가 있다", clipPath(p))
	}
	if strings.HasPrefix(p, "/") {
		return fmt.Errorf("%s 는 절대경로다 - 범위는 저장소 루트 상대 경로다", clipPath(p))
	}
	if strings.ContainsAny(p, "*?[") {
		return fmt.Errorf("%s 에 글롭 문자(* ? [)가 있다 - 범위는 디렉토리 · 파일 경로이지 패턴이 아니다", clipPath(p))
	}
	if slices.Contains(strings.Split(p, "/"), "..") {
		return fmt.Errorf("%s 에 `..` 성분이 있다 - 범위는 저장소 안 경로다", clipPath(p))
	}
	return nil
}

// SubprojectRefusal 은 지금 정의 · 명부와 부딪혀 쓰기가 설 수 없다는 판정이다(CheckSubprojectWrite). Code 는 API 의 오류 코드다.
type SubprojectRefusal struct {
	Code   string
	Reason string
	Member string // member_overlap 이면 겹친 멤버 id(그 밖은 빈 글)
}

// 지금 상태에 기대는 거절의 코드다(CheckSubprojectWrite).
const (
	SubprojectNotFound      = "subproject_not_found"      // rm 할 이름이 지금 없다(404)
	SubprojectNameTaken     = "subproject_name_taken"     // 이름이 프로젝트 키 · 명부의 루트 · 멤버 id 와 같다(409)
	SubprojectMemberOverlap = "subproject_member_overlap" // 범위가 명부의 멤버 자리와 겹친다(409)
	SubprojectOverlap       = "subproject_overlap"        // 범위가 다른 이름의 범위와 겹친다(409)
	SubprojectLimit         = "subproject_limit"          // 새 이름을 더하면 정의 수 상한을 넘는다(409)
)

// CheckSubprojectWrite 는 op 쓰기가 지금 정의 defs · 프로젝트 키 project · 그 프로젝트의 명부 roster 와 부딪히는가다. 받으면 nil
// 이다. scope 는 CanonicalScope 를 지난 범위다(set 만). 순수 함수다 - 서비스가 쓰기 트랜잭션 안에서 다시 읽은 값으로 부른다.
//
//   - set: 이름이 프로젝트 키나 명부의 루트 · 멤버 id 와 같으면 name_taken(카드 · 자원 이름 공간이 겹친다). 이 프로젝트가 명부의
//     루트일 때만 범위가 멤버 자리와 같거나 · 그 안이거나 · 그것을 품으면 member_overlap(멤버 path 는 루트 상대라 멤버 프로젝트의
//     범위와는 좌표가 다르다, 루트 밖 멤버 `../x` 는 루트 트리에 없어 안 잰다). 다른 이름의 범위와 겹치면 overlap(같은 이름의 옛
//     범위는 뺀다). 새 이름인데 정의가 상한이면 limit.
//   - rm: 이름이 지금 없으면 not_found. 충돌은 안 잰다(지우기는 겹침을 줄이기만 한다).
//   - ack: 아무것도 안 잰다 - 정의를 안 바꾼다.
func CheckSubprojectWrite(op, name string, scope []string, project string, roster Roster, defs []model.Subproject) *SubprojectRefusal {
	cur := slices.IndexFunc(defs, func(d model.Subproject) bool { return d.Name == name })
	switch op {
	case model.SubprojectRm:
		if cur < 0 {
			return &SubprojectRefusal{Code: SubprojectNotFound, Reason: fmt.Sprintf("서브 프로젝트 %q 가 지금 없다", name)}
		}
		return nil
	case model.SubprojectAck:
		return nil
	}
	if r := subprojectRosterClash(name, scope, project, roster); r != nil {
		return r
	}
	for _, d := range defs {
		if d.Name == name {
			continue
		}
		if pairs := OverlapPairs(scope, d.Paths); len(pairs) > 0 {
			return &SubprojectRefusal{Code: SubprojectOverlap,
				Reason: fmt.Sprintf("범위 %s 가 서브 프로젝트 %q 의 %s 와 겹친다 - 한 경로는 한 서브 프로젝트에만 든다",
					pairs[0][0], d.Name, pairs[0][1])}
		}
	}
	if cur < 0 && len(defs) >= SubprojectMaxDefs {
		return &SubprojectRefusal{Code: SubprojectLimit,
			Reason: fmt.Sprintf("서브 프로젝트가 이미 %d 개다 - 새 이름은 %d 개까지다(있는 이름은 고치거나 지울 수 있다)",
				len(defs), SubprojectMaxDefs)}
	}
	return nil
}

// subprojectRosterClash 는 이름 name · 범위 scope 의 정의가 프로젝트 키 project · 그 명부 roster 와 부딪히는가다(받으면 nil). 순수
// 함수다. 이름이 프로젝트 키나 명부의 루트 · 멤버 id 와 같으면 name_taken, 이 프로젝트가 명부의 루트일 때만 범위가 루트 안 멤버 자리와
// 같거나 · 그 안이거나 · 그것을 품으면 member_overlap(Member 에 그 멤버 id - 멤버는 id 순으로 잰다).
//
// ★ 쓸 때 거절(CheckSubprojectWrite 의 set)과 이미 있는 정의가 나중에 가려지는 것(SubprojectScopeOf)이 **이 하나**를 부른다 - 두 벌로
// 두면 명부가 바뀐 뒤 「쓰기는 막혔을 정의」가 갈래로 살아 있거나 그 반대가 된다.
func subprojectRosterClash(name string, scope []string, project string, roster Roster) *SubprojectRefusal {
	if name == project || roster.Knows(name) {
		return &SubprojectRefusal{Code: SubprojectNameTaken,
			Reason: fmt.Sprintf("이름 %q 가 프로젝트(또는 워크스페이스 멤버) 이름과 같다 - 다른 이름을 골라라", name)}
	}
	if roster.Root != project {
		return nil
	}
	for _, id := range roster.MemberIDs() {
		mp := roster.Members[id]
		if OutsideRoot(mp) {
			continue
		}
		at := slashClean(mp)
		if pairs := OverlapPairs(scope, []string{at}); len(pairs) > 0 {
			return &SubprojectRefusal{Code: SubprojectMemberOverlap, Member: id,
				Reason: fmt.Sprintf("범위 %s 가 워크스페이스 멤버 %q 의 자리(%s)와 겹친다 - 멤버 레포는 그 프로젝트의 것이다",
					pairs[0][0], id, at)}
		}
	}
	return nil
}

// SubprojectDelta 는 op 쓰기가 지금 정의 defs 에서 이름 name 을 어떻게 바꾸는가다: 앞(before, 없으면 nil) · 뒤(after, 없으면 nil) ·
// 바뀐 것 없음(unchanged - set 인데 범위가 같다). ack 는 정의를 안 바꾼다(앞뒤 nil). 순수 함수다.
//
// ★ before 는 요청이 본 값이 아니라 **지금**(쓰기 트랜잭션 안) 값이다 - expected_rev 없이 남의 쓰기를 덮었으면 응답에 보인다.
func SubprojectDelta(defs []model.Subproject, op, name string, scope []string) (before, after []string, unchanged bool) {
	if op == model.SubprojectAck {
		return nil, nil, false
	}
	if i := slices.IndexFunc(defs, func(d model.Subproject) bool { return d.Name == name }); i >= 0 {
		before = defs[i].Paths
	}
	if op == model.SubprojectSet {
		after = scope
	}
	return before, after, SubprojectUnchanged(op, before, after)
}

// SubprojectUnchanged 는 op 쓰기가 범위를 안 바꿨는가다: set 인데 앞 값이 있고 뒤 값과 같다. 처음 응답(SubprojectDelta)과 같은 키의
// 재생(개정의 앞 값 · 그 뒤 값)이 이 하나로 잰다.
func SubprojectUnchanged(op string, before, after []string) bool {
	return op == model.SubprojectSet && before != nil && slices.Equal(before, after)
}

// SubprojectStep 은 이력 한 줄이다: 개정 행과, 그 개정 뒤의 그 이름 범위(After - nil 이면 그 이름이 없다).
type SubprojectStep struct {
	model.SubprojectRevision
	After []string
}

// SubprojectHistory 는 지금 정의 current 와 개정 rev 내림차순 revs(head 부터 빈칸 없이)로 이력을 복원한다. complete 는 읽는 쪽이
// 개정을 **끝까지** 읽었는가다(거짓이면 상한에서 잘린 위쪽 일부다). open 은 사슬이 안 맞을 때의 사유다(맞으면 빈 글). 순수 함수다.
//
// 거꾸로 간다: state_N = 지금 정의, 개정 k 의 뒤 값은 state_k[name_k], state_{k-1} 은 state_k 에서 name_k 를 Before_k 로 되돌린
// 것(nil 이면 지운다). 잰다:
//   - 맨 위가 head 이고 rev 가 하나씩 내려간다.
//   - set 뒤에는 그 이름이 있고, rm 뒤에는 없고, rm 앞에는 있었다.
//   - 끝까지 읽었으면 맨 아래가 rev 1 이고(아니면 아래가 끊긴 것이다 - 맨 아래만 잃은 원장을 「위쪽 일부」로 읽어 넘기지 않는다)
//     state_0 이 비었다. 잘린 읽기는 맨 아래를 안 잰다.
//
// ★ 손으로 고친 원장을 다 잡는다고 약속하지 않는다 - 위 조건이 맞아떨어지게 고친 것은 못 본다. 어긋남을 숨기지 않고 사유로 낼
// 뿐이다(이력은 그대로 낸다).
func SubprojectHistory(current []model.Subproject, head int64, revs []model.SubprojectRevision, complete bool) ([]SubprojectStep, string) {
	state := map[string][]string{}
	for _, d := range current {
		state[d.Name] = d.Paths
	}
	var open []string
	out := make([]SubprojectStep, 0, len(revs))
	want := head
	for _, r := range revs {
		if r.Rev != want {
			open = append(open, fmt.Sprintf("개정 %d 자리에 %d 가 있다(빈칸)", want, r.Rev))
		}
		want = r.Rev - 1
		after, has := state[r.Name]
		switch r.Op {
		case model.SubprojectSet:
			if !has {
				open = append(open, fmt.Sprintf("개정 %d(set %s) 뒤에 그 이름이 없다", r.Rev, r.Name))
			}
		case model.SubprojectRm:
			if has {
				open = append(open, fmt.Sprintf("개정 %d(rm %s) 뒤에 그 이름이 남아 있다", r.Rev, r.Name))
			}
			if r.Before == nil {
				open = append(open, fmt.Sprintf("개정 %d(rm %s) 의 앞 값이 없다", r.Rev, r.Name))
			}
		case model.SubprojectAck:
			out = append(out, SubprojectStep{SubprojectRevision: r})
			continue
		default:
			open = append(open, fmt.Sprintf("개정 %d 의 종류 %q 를 모른다", r.Rev, r.Op))
		}
		out = append(out, SubprojectStep{SubprojectRevision: r, After: after})
		if r.Before == nil {
			delete(state, r.Name)
		} else {
			state[r.Name] = r.Before
		}
	}
	switch {
	case !complete:
	case len(revs) == 0 && head != 0:
		open = append(open, fmt.Sprintf("머리가 개정 %d 인데 개정 행이 없다", head))
	case len(revs) > 0 && revs[len(revs)-1].Rev != 1:
		open = append(open, fmt.Sprintf("끝까지 읽었는데 개정 %d 아래가 없다(개정 1 까지 안 이어진다)", revs[len(revs)-1].Rev))
	default:
		if len(state) > 0 {
			names := make([]string, 0, len(state))
			for n := range state {
				names = append(names, n)
			}
			sort.Strings(names)
			open = append(open, fmt.Sprintf("개정 1 앞 상태가 비지 않았다(%s) - 개정 없이 생긴 정의다", strings.Join(names, ", ")))
		}
	}
	if len(open) == 0 {
		return out, ""
	}
	return out, "사슬이 안 닫힌다(손으로 고친 원장): " + strings.Join(open, "; ")
}
