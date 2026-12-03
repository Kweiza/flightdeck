package main

import (
	"context"

	"github.com/kweiza/flightdeck/internal/service"
)

// 섞인 판의 부모 선점: 서버가 열린 자식 판정을 모르는 판(/healthz 에 pick_open_children 표지가 없다)이면 자식이 열린 부모를 그대로
// 집는다. 쓰기를 막지 않는다 - 배포 순서가 서버 먼저라 이 갈래는 서버를 올리기 전 짧은 창이고, 막으면 그 창의 모든 선점이 선다. 대신
// 집은 응답(CLI · MCP 백엔드가 같은 RenderPick)의 맨 앞에 한 줄을 붙인다. 표지를 못 읽었을 때도 같은 줄이다(모르는 것을 안다고 접지
// 않는다). 표지를 본 서버는 거절을 409 open_children 으로 내므로 이 줄이 필요 없다.

// pickCaveatLine 은 그 한 줄이다(사유 토막은 healthzFailure - 상태 · 알려진 코드만, 서버 글을 싣지 않는다).
const pickCaveatLine = "서버가 열린 자식 판정을 모른다 — 자식이 열린 부모가 집혔을 수 있다(fd show 로 자식을 보고, 그렇다면 fd pick --leave 로 놓아라)"

// pickServerCaveat 은 방금 집은 응답 res 에 붙일 한 줄이다: 이 호출이 무엇이든 쥔 응답일 때만 /healthz 를 읽어, 표지가 있으면 빈
// 글이다.
func (a *App) pickServerCaveat(ctx context.Context, res service.PickResult) string {
	if !pickHeldSomething(res) {
		return ""
	}
	h, err := a.cli.Healthz(ctx)
	if err != nil {
		return pickCaveatLine + " - 표지를 확인하지 못했다(" + healthzFailure(err) + ")"
	}
	if !h.PickOpenChildren {
		return pickCaveatLine + " - 서버가 /healthz 에 pick_open_children 표지를 안 낸다(옛 판 - /fd-update 로 올려라)"
	}
	return ""
}

// pickHeldSomething 은 선점 응답이 무엇이든 쥐었나다(선두를 새로 집었거나 구성원 하나라도 쥐었다). 재개만인 응답과 추천은 아니다.
func pickHeldSomething(res service.PickResult) bool {
	if res.Mode == service.PickClaimed {
		return true
	}
	if res.Bundle != nil {
		for _, m := range res.Bundle.Members {
			if m.Claimed {
				return true
			}
		}
	}
	return false
}
