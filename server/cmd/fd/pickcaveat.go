package main

import (
	"strconv"
	"strings"

	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/service"
	"github.com/kweiza/flightdeck/internal/shellq"
)

// 섞인 판의 부모 선점: 서버가 열린 자식 판정을 모르는 판이면 자식이 열린 부모를 그대로 집는다. 쓰기를 막지 않는다 - 배포 순서가 서버
// 먼저라 이 갈래는 서버를 올리기 전 짧은 창이고, 막으면 그 창의 모든 선점이 선다. 대신 집은 응답(CLI · MCP 백엔드가 같은 RenderPick)의
// 맨 앞에 한 줄을 붙인다.
//
// ★ 판정은 **그 선점 응답 자신**의 표지(pick_open_children - service.PickResult.OpenChildrenJudged)로 한다. 선점 뒤 따로 /healthz 를
//   읽으면, 두 요청 사이에 배포된 새 서버의 표지가 옛 서버가 승인한 선점을 가린다(/healthz 의 표지는 능력 확인용으로 그대로 둔다).
// ★ 반납 안내는 이 응답이 쥔 항목마다 그 하나만 놓는 명령이다(`fd pick <id> --project <p> --leave <사유>`) - 항목 없는 `--leave` 는 쥔
//   **전부**를 놓는다. 명령은 끼운 값이 파서에 그대로 설 때만 낸다(judge.PickCommand).

// pickCaveatLine 은 그 한 줄의 머리다.
const pickCaveatLine = "서버가 열린 자식 판정을 모른다(선점 응답에 pick_open_children 표지가 없다 - 옛 판, /fd-update 로 올려라) — " +
	"자식이 열린 부모가 집혔을 수 있다: fd show 로 자식을 보고, 그렇다면 그 항목만 놓아라"

// pickCaveatLeaveReason 은 반납 명령의 사유다(그대로 붙여 넣어도 서버가 받는 구체 사유 - 자리표시가 아니다).
const pickCaveatLeaveReason = "옛 서버가 자식이 열린 부모를 집었다 - 자식을 먼저 닫는다"

// pickCaveatMax 는 반납 명령을 내는 항목 수의 상한이다(나머지는 수로만).
const pickCaveatMax = 3

// pickServerCaveat 은 방금 받은 선점 응답 res 에 붙일 글이다: 무엇이든 쥔 응답인데 서버의 판정 표지가 없으면 경고와 쥔 항목마다의 반납
// 명령, 아니면 빈 글이다. project 는 이 선점을 건 대상 프로젝트다(항목 칸이 비었을 때 쓴다). 순수 함수다.
func pickServerCaveat(res service.PickResult, project string) string {
	if res.OpenChildrenJudged {
		return ""
	}
	held := pickHeld(res, project)
	if len(held) == 0 {
		return ""
	}
	lines := []string{pickCaveatLine}
	reason := "--leave " + shellq.Word(pickCaveatLeaveReason)
	for i, ref := range held {
		if i == pickCaveatMax {
			lines = append(lines, "  (그 밖에 쥔 항목 "+strconv.Itoa(len(held)-pickCaveatMax)+"건 - 같은 꼴로 하나씩)")
			break
		}
		if cmd, ok := judge.PickCommand(ref, reason); ok {
			lines = append(lines, "  "+cmd)
		} else {
			lines = append(lines, "  (항목 id 가 명령으로 그대로 서지 않아 반납 명령을 못 낸다 - fd show 로 확인해라)")
		}
	}
	return strings.Join(lines, "\n")
}

// pickHeld 는 선점 응답이 쥔 항목이다(선두를 새로 집었으면 선두, 쥔 구성원). 재개만인 응답과 추천은 비었다.
func pickHeld(res service.PickResult, project string) []model.ItemRef {
	ref := func(it model.Item) model.ItemRef {
		p := it.Project
		if p == "" {
			p = project
		}
		return model.ItemRef{Project: p, Item: it.ID}
	}
	var out []model.ItemRef
	if res.Mode == service.PickClaimed && res.Item != nil {
		out = append(out, ref(*res.Item))
	}
	if res.Bundle != nil {
		for _, m := range res.Bundle.Members {
			if m.Claimed {
				out = append(out, ref(m.Item))
			}
		}
	}
	return out
}
