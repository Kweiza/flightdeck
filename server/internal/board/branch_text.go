package board

import (
	"fmt"
	"strings"

	"github.com/kweiza/flightdeck/internal/judge"
)

// 카드 갈래(서브 프로젝트 붙이기)의 사람 글. show(MCP · `fd show`)의 갈래 줄, `fd project sub pin` 의 결과 줄, 서버 보드의 갈래 칩 ·
// 거르기가 이 하나를 쓴다 - 같은 판정은 같은 말로 읽혀야 한다(화면은 서버가 지은 글을 싣는다).

// BranchText 는 갈래 판정 하나의 글이다(「갈래: 」 같은 머리는 부르는 쪽이 붙인다). 갈래가 없는 프로젝트(why=none)는 빈 글이다 -
// 그 프로젝트의 화면에는 갈래 축 자체가 없다.
func BranchText(a judge.SubprojectAttach) string {
	if b := a.Branch; b != nil {
		s := BranchRefText(*b)
		if a.Pinned {
			s += " (사람이 고정)"
		}
		return s
	}
	switch a.Why {
	case judge.AttachNone:
		return ""
	case judge.AttachNoPaths:
		return "프로젝트 몫 - 경로 0"
	case judge.AttachSpan:
		return "프로젝트 몫 - 걸침: " + branchSpanText(a)
	case judge.AttachWider:
		return "프로젝트 몫 - 범위보다 넓다: " + branchSpanText(a)
	case judge.AttachOutside:
		if len(a.Span) > 0 {
			return "프로젝트 몫 - 범위 밖 경로가 있다(닿은 갈래: " + branchSpanText(a) + ")"
		}
		return "프로젝트 몫 - 범위 밖 경로가 있다"
	}
	// 모르는 까닭(새 서버의 새 값)은 원문 그대로 - 몫이라고 단정하지 않는다.
	return "프로젝트 몫(" + a.Why + ")"
}

// PinLostText 는 고정한 이름이 지금 정의에 살아 있지 않다는 한 줄이다. 없으면 빈 글이다.
func PinLostText(a judge.SubprojectAttach) string {
	l := a.PinLost
	if l == nil {
		return ""
	}
	why := "지웠다"
	if l.Why == judge.PinShadowed {
		why = "명부와 겹쳐 가려졌다"
	}
	return fmt.Sprintf("고정한 서브 프로젝트 %s 가 정의에 없다(%s) - 자동으로 읽는다", l.Name, why)
}

// BranchRefText 는 갈래 하나의 이름이다(멤버 · 서브 프로젝트).
func BranchRefText(r judge.BranchRef) string {
	if r.Kind == judge.BranchMember {
		return "멤버 " + r.Name
	}
	return "서브 프로젝트 " + r.Name
}

// branchSpanText 는 닿은 갈래 목록이다(서버가 정렬해 보낸 순서 그대로, 상한을 넘은 수는 「외 N」).
func branchSpanText(a judge.SubprojectAttach) string {
	names := make([]string, 0, len(a.Span))
	for _, r := range a.Span {
		names = append(names, r.Name)
	}
	s := strings.Join(names, " · ")
	if a.SpanMore > 0 {
		s += fmt.Sprintf(" 외 %d", a.SpanMore)
	}
	return s
}

// ShadowedText 는 명부와 겹쳐 가려진 정의 한 줄이다(그 정의는 갈래로 안 읽는다). `fd project sub ls` 와 서버 보드 갈래 머리가 쓴다.
func ShadowedText(sh judge.SubprojectShadow) string {
	why := "멤버 id 와 이름이 같다"
	if sh.Code == judge.SubprojectMemberOverlap {
		why = "멤버 " + sh.Member + " 의 자리와 겹친다"
	}
	return fmt.Sprintf("가려진 정의: %s - %s(갈래로 안 읽는다)", sh.Name, why)
}

// PinsLostCountText 는 정의에 없는(지웠거나 가려진) 이름 name 에 고정된 열린 카드 수 한 줄이다. 푸는 명령은 부르는 쪽이 붙인다.
func PinsLostCountText(name, why string, open int) string {
	w := "지웠다"
	if why == judge.PinShadowed {
		w = "가려졌다"
	}
	return fmt.Sprintf("고정한 이름 %s 가 정의에 없다(%s) - 열린 카드 %d 장을 자동으로 읽는다", name, w, open)
}
