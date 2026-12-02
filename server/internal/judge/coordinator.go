package judge

import (
	"slices"
	"strings"

	"github.com/kweiza/flightdeck/internal/model"
)

// 조정 세션 판정 하나 - 「이 세션이 보드 초인종을 받을 조정 세션인가」. 사람이 연 Claude Code 세션이고 받는 소켓이 있으면 조정
// 세션이다. 부르는 자리는 셋이고 모두 이 함수만 거친다: 훅의 받는 곳 적기 · 배너(cmd/fd coordinatorSkip, 로컬 관측), 서버의 받는 곳
// 적기 문(store.PutInbox, 첫 등록 요청 · 기존 등록 행), 받는 세션 사다리의 후보 거르기(기존 등록 행).
//
// ★ 입력의 **출처**를 가른다. 같은 「소켓이 있다」도 로컬 환경에서는 이 프로세스의 사실이고, 첫 등록 요청에서는 요청에 소켓 글이
// 실렸다는 것이고, 기존 등록 행에서는 이미 받는 곳 행이 있다는 것이다. 셋을 한 증거로 쓰면 새 미상 행이 자기 첫 요청으로 옛 행의
// 예외를 얻는다.
// ★ 서버 쪽의 미상(하네스 NULL · attended NULL)은 **인증이 아니라 명시적 호환 예외**로만 통과한다(Compat). 옛 플러그인은 attended 를
// 안 싣고(증분 026 전), 그 판의 훅은 받는 곳을 적기 전에 자기 환경으로 이미 걸렀다. 알려진 비-Claude 하네스 · attended=false 는
// 예외로 살리지 않는다. 두 칸은 같은 기기 자격을 나눠 쓰는 프로세스의 자기 신고라 권한 근거가 아니다 - 이 판정은 라우팅만 가른다
// (인가는 service.CanActOnSession 이 따로 한다).

// CoordinatorSource 는 판정 입력의 출처다.
type CoordinatorSource uint8

const (
	// CoordLocal 은 이 프로세스(훅을 쏜 Claude Code)의 로컬 관측이다: 선언 하네스 · 환경의 attended · 환경의 소켓.
	CoordLocal CoordinatorSource = iota + 1
	// CoordFirstPut 은 받는 곳이 아직 없는 세션에 받는 곳을 처음 적는 요청이다: 행의 하네스, 요청이 실은 attended(없으면 행 값),
	// 요청의 소켓.
	CoordFirstPut
	// CoordRegistered 는 이미 받는 곳이 적힌 세션 행이다(다시 적기 · 사다리 후보): 행의 하네스 · attended, 소켓은 그 행이 있다는 것.
	CoordRegistered
)

// 판정 까닭(CoordinatorVerdict.Why)이다. 빈 글이면 조정 세션이다. 낱말은 6/19 coordinatorSkip 의 것 그대로다.
const (
	CoordNotClaude  = "not_claude"     // Claude Code 하네스가 아니다(로컬: 선언이 claude 가 아님 · 미상, 서버: 알려진 비-Claude)
	CoordUnattended = "unattended"     // 사람이 연 세션이 아니다(-p · SDK 작업자, 로컬 관측이 없음)
	CoordNoSocket   = "no_socket"      // 받는 소켓이 없다
	CoordBadSource  = "unknown_source" // 출처가 없거나 모르는 값이다(부른 쪽 결함 - 닫힌 쪽으로 거절)
)

// 호환 예외의 이름(CoordinatorVerdict.Compat)이다. 통과는 했지만 근거가 관측이 아니라 옛 판 호환이라는 표지다.
const (
	CoordCompatFirstPut   = "legacy_first_put" // 첫 등록 요청의 미상 하네스 · attended(옛 플러그인의 첫 PUT)
	CoordCompatRegistered = "legacy_row"       // 기존 등록 행의 미상 하네스 · attended(옛 판이 적은 행)
)

// CoordinatorInput 은 판정 재료다. Attended 의 nil 은 「모른다」다(로컬 관측에서는 생기지 않는다 - 환경에서 늘 값이 나온다).
type CoordinatorInput struct {
	Source    CoordinatorSource
	Harness   string // 로컬: 선언 하네스, 서버: 세션 행의 하네스("" = 미상)
	Attended  *bool
	HasSocket bool
}

// CoordinatorVerdict 는 판정이다. Why 가 비면 조정 세션이고, 그때 Compat 이 비지 않으면 미상을 호환 예외로 통과시킨 것이다.
type CoordinatorVerdict struct {
	Why    string
	Compat string
}

// OK 는 조정 세션인가다.
func (v CoordinatorVerdict) OK() bool { return v.Why == "" }

// CoordinatorWhy 는 조정 세션 판정이다. 순수 함수다. 순서는 출처 → 하네스 → attended → 소켓(6/19 의 낱말 순서 그대로)이다.
func CoordinatorWhy(in CoordinatorInput) CoordinatorVerdict {
	compat := ""
	switch in.Source {
	case CoordLocal:
		if in.Harness != model.HarnessClaude { // 로컬의 미상은 거절이다 - 하네스는 환경으로 못 가른다(app.go 의 harness)
			return CoordinatorVerdict{Why: CoordNotClaude}
		}
		if in.Attended == nil || !*in.Attended {
			return CoordinatorVerdict{Why: CoordUnattended}
		}
	case CoordFirstPut, CoordRegistered:
		name := CoordCompatFirstPut
		if in.Source == CoordRegistered {
			name = CoordCompatRegistered
		}
		switch {
		case in.Harness == "":
			compat = name
		case in.Harness != model.HarnessClaude:
			return CoordinatorVerdict{Why: CoordNotClaude}
		}
		switch {
		case in.Attended == nil:
			compat = name
		case !*in.Attended:
			return CoordinatorVerdict{Why: CoordUnattended}
		}
	default:
		return CoordinatorVerdict{Why: CoordBadSource}
	}
	if !in.HasSocket {
		return CoordinatorVerdict{Why: CoordNoSocket}
	}
	return CoordinatorVerdict{Compat: compat}
}

// LaunchBranch 는 띄운 자리 rel(세션 행의 launch_rel, 그 폴더의 저장소 뿌리 기준)이 판정 색인 s 의 어느 서브 프로젝트 안인가다.
// 순수 함수다. known 이 거짓이면 「모른다」다 - rel 이 nil(관측 없음)이거나 저장할 수 없는 꼴이다. 모름은 위치의 증거가 아니다:
// 받는 세션 사다리의 ②③④ 에 세우지 않는다(확인된 "" 만 프로젝트 몫이다).
//
// 살아 있는 서브 프로젝트 정의 하나의 범위 **안**(같은 자리 포함)이고 그보다 넓지 않을 때만 그 이름이다. 뿌리(""), 어느 범위보다
// 넓음, 두 정의 안(손으로 고친 원장), 멤버 자리 안, 어느 범위에도 안 듦은 프로젝트 몫("")이다. 가려진 정의는 색인에 없어 프로젝트
// 몫이다.
// ★ 성분을 다듬지 않고 맞댄다. rel 은 CanonicalLaunchRel 을 지난 꼴이어야 하고(아니면 모름), 앞뒤 공백 · 빈 prefix 를 정리하지
// 않는다 - 범위 경로는 앞뒤 공백이 없어(CanonicalScope) ` board` 가 `board` 안으로 읽히지 않는다.
func LaunchBranch(rel *string, s SubprojectScope) (name string, known bool) {
	if rel == nil {
		return "", false
	}
	if _, err := CanonicalLaunchRel(*rel); err != nil {
		return "", false
	}
	if s.tree == nil || *rel == "" {
		return "", true
	}
	// 멤버 자리는 따로 안 본다: 살아 있는 정의는 멤버 자리와 겹치지 않아(겹치면 가려진다 - member_overlap) 멤버 자리 안에서는
	// 아래 inside 가 늘 비어 프로젝트 몫이 된다.
	var inside []string
	n := s.tree
	for _, c := range strings.Split(*rel, "/") {
		if n = n.kids[c]; n == nil {
			break
		}
		inside = append(inside, n.at...)
	}
	if n != nil && (len(n.below) > 0 || len(n.seatsBelow) > 0) {
		return "", true // 띄운 자리가 범위보다 넓다
	}
	slices.Sort(inside)
	if inside = slices.Compact(inside); len(inside) == 1 {
		return inside[0], true
	}
	return "", true
}
