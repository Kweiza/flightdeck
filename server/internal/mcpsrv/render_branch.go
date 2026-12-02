package mcpsrv

import (
	"fmt"
	"strings"

	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/service"
)

// 카드 갈래(서브 프로젝트 붙이기)의 사람 글. show(MCP · `fd show`)의 갈래 줄과 `fd project sub pin` 의 결과 줄이 이 하나를 쓴다 -
// 같은 판정은 같은 말로 읽혀야 한다.

// BranchText 는 갈래 판정 하나의 글이다(「갈래: 」 같은 머리는 부르는 쪽이 붙인다). 갈래가 없는 프로젝트(why=none)는 빈 글이다 -
// 그 프로젝트의 화면에는 갈래 축 자체가 없다.
func BranchText(a judge.SubprojectAttach) string {
	if b := a.Branch; b != nil {
		s := branchRefText(*b)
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

// showBranchLines 는 show 머리의 갈래 줄이다: 갈래 한 줄과(있으면) 잃은 고정 한 줄. 갈래 축을 못 읽었으면(subproject 축의 파생
// 실패) 「못 읽었다」와 원인이다 - 빈 줄로 접으면 갈래 없는 프로젝트와 갈리지 않는다. 응답에 갈래 칸도 실패도 없으면(옛 서버) 줄이
// 없다 - 없는 것을 「프로젝트 몫」이라 단정하지 않는다. 갈래가 없는 프로젝트(why=none, 잃은 고정 없음)도 줄이 없어 그 프로젝트의
// show 는 이 축이 생기기 전과 바이트가 같다.
func showBranchLines(a *judge.SubprojectAttach, d service.Derived) string {
	if hasFailureAxis(d, "subproject") {
		return "갈래: **못 읽었다** — 프로젝트 몫이라는 뜻이 아니다. " + failureDetail(d, "subproject") + "\n"
	}
	if a == nil {
		return ""
	}
	var b strings.Builder
	if t := BranchText(*a); t != "" {
		b.WriteString("갈래: " + t + "\n")
	}
	if t := PinLostText(*a); t != "" {
		b.WriteString(t + "\n")
	}
	return b.String()
}

func branchRefText(r judge.BranchRef) string {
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
