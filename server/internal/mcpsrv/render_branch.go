package mcpsrv

import (
	"strings"

	"github.com/kweiza/flightdeck/internal/board"
	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/service"
)

// 카드 갈래의 사람 글은 board.BranchText · PinLostText 하나다(서버 보드 · CLI 와 같은 말).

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
	if t := board.BranchText(*a); t != "" {
		b.WriteString("갈래: " + t + "\n")
	}
	if t := board.PinLostText(*a); t != "" {
		b.WriteString(t + "\n")
	}
	return b.String()
}
