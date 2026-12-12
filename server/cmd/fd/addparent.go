package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/kweiza/flightdeck/internal/mcpsrv"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/service"
)

// add 의 부모(parent)를 서버에 싣는 자리다. CLI(`fd add --parent`)와 MCP 백엔드(add 도구)가 같은 두 함수를 지난다.
//
// ★ 섞인 판: 옛 서버(item_parent 표지 없음)는 POST /api/v1/items 의 모르는 칸을 조용히 버리고 부모 없는 카드를 201 로 만든다. 그래서
// 부모를 실은 등록은 보내기 **전에** 서버의 능력 표지(/healthz 의 item_parent)를 읽고, 표지가 없거나(옛 서버) 못 읽었으면(미도달 ·
// 평문 404 · JSON no_route · 해석 실패) 보내지 않는다 - 결과 모름이 아니라 쓰기 0 이다. 표지를 본 뒤에도 응답 카드에 부모가 없으면
// (표지와 응답이 갈린 드문 경우 - 서버가 그사이 바뀌었다) 카드는 생겼고 부모는 모른다(재조회 안내 - ParentUnconfirmedLine).

// parentWire 는 add 의 parent 다(internal/api 의 parentInput 과 같은 이름 - after 원소와 같은 낱말). project 는 다른 프로젝트일 때만.
type parentWire struct {
	Item    string `json:"item"`
	Project string `json:"project,omitempty"`
}

func toParentWire(p *model.ItemRef) *parentWire {
	if p == nil {
		return nil
	}
	return &parentWire{Item: p.Item, Project: p.Project}
}

// ParentUnsupportedError 는 부모를 실은 등록을 **보내지 않은** 거절이다(서버가 부모를 모르거나 그것을 확인하지 못했다). 쓰기 0 이다.
type ParentUnsupportedError struct {
	Reason string
}

func (e *ParentUnsupportedError) Error() string { return e.Reason }

// requireItemParent 는 부모를 실은 등록 앞의 관문이다(등록 POST 0). CLI(fd add)는 세션 열기 **전**에 부른다 - 거절이면 그 실행의 쓰기가
// 0 이다. MCP 백엔드는 등록 POST **전**에 부른다 - MCP 는 어느 도구든 첫 호출에서 프로세스 공통 세션을 이미 열었다(부모와 무관하게
// 프로세스당 한 번). 판정은 itemParentGate 하나다.
func (a *App) requireItemParent(ctx context.Context) error {
	return a.itemParentGate(ctx, "카드를 보내지 않았다",
		"보내면 부모 없는 카드가 생기므로 보내지 않았다(쓰기 0). /fd-update 로 서버를 올리거나 parent 없이 다시 불러라")
}

// itemParentGate 는 부모를 싣는 쓰기(add 의 parent · fd parent) 앞의 관문 하나다: 서버의 능력 표지(/healthz 의 item_parent)를 읽어,
// 못 읽었으면 unsent(무엇을 안 보냈나), 표지가 없으면 oldServer(옛 서버일 때의 말 - 쓰기 0 과 처방)를 사유로 거절한다. 서버 오류
// 본문은 싣지 않는다(상태 · 알려진 코드만 - 앞단 프록시가 되비춘 임의 글을 화면에 옮기지 않는다).
func (a *App) itemParentGate(ctx context.Context, unsent, oldServer string) error {
	h, err := a.cli.Healthz(ctx)
	if err != nil {
		return &ParentUnsupportedError{Reason: "서버가 부모(parent)를 아는지 확인하지 못했다(" + healthzFailure(err) +
			") - " + unsent + "(쓰기 0). 서버에 닿는지 fd doctor 로 본 뒤 다시 불러라"}
	}
	if !h.ItemParent {
		return &ParentUnsupportedError{Reason: "서버가 부모(parent)를 모르는 판이다(/healthz 에 item_parent 표지가 없다) - " + oldServer}
	}
	return nil
}

// healthzFailure 는 능력 표지를 못 읽은 까닭 한 토막이다: 상태 · 알려진 코드만(평문 404 와 JSON no_route 를 가른다). 코드는 진단
// 출력의 허용 목록 한 자리(diagCode)를 지난다 - 목록 밖 code 는 앞단이 지은 글(되비친 자격증명)일 수 있어 싣지 않고 상태만 낸다.
func healthzFailure(err error) string {
	var ae *APIError
	switch {
	case errors.As(err, &ae) && diagCode(ae.Code) != "":
		return fmt.Sprintf("/healthz %d %s", ae.Status, diagCode(ae.Code))
	case errors.As(err, &ae):
		return fmt.Sprintf("/healthz %d (알려진 코드 없음)", ae.Status)
	case Unreachable(err, 0):
		return "서버에 못 닿았다"
	}
	return "/healthz 를 읽지 못했다"
}

// addResponse 는 등록 응답이다(internal/api 의 addItemResponse 와 같은 꼴).
type addResponse struct {
	Item                model.Item     `json:"item"`
	ParentFlattenedFrom *model.ItemRef `json:"parent_flattened_from"`
	Turn                string         `json:"turn"` // 결정 칸 카드가 사람 차례로 들었으면 "entered"(옛 서버는 칸이 없다)
}

// errAddUndecodable 은 등록 응답을 JSON 으로 못 읽었다는 표식이다(등록은 됐다 - 201). 항목을 못 찾은 응답(꼴이 바뀜)과 가른다.
var errAddUndecodable = errors.New("응답 해석 실패")

// decodeAddResponse 는 등록 응답을 결과로 읽는다. 응답은 항목을 `{"item": …}` 로 감싼다 - 감싸지 않은 것으로 읽으면 필드가 전부
// 0값이 되고 등록은 됐는데 화면이 빈 줄을 낸다.
func decodeAddResponse(raw []byte) (service.AddItemResult, error) {
	var wrap addResponse
	if err := json.Unmarshal(raw, &wrap); err != nil {
		return service.AddItemResult{}, fmt.Errorf("항목 %w: %v", errAddUndecodable, err)
	}
	if strings.TrimSpace(wrap.Item.ID) == "" {
		return service.AddItemResult{}, fmt.Errorf("응답에서 항목을 못 찾았다 — 응답 형식이 바뀌었다: %s",
			clip(string(raw), 300))
	}
	return service.AddItemResult{Item: wrap.Item, ParentFlattenedFrom: wrap.ParentFlattenedFrom, Turn: wrap.Turn}, nil
}

// undecodedAddLine 은 201 뒤 응답을 못 읽은 등록의 한 줄이다(CLI · MCP 가 같은 줄을 낸다). 등록은 됐다. 부모를 실었으면 그것을 확인할
// 길이 응답뿐이라 모른다고 말하고 재조회를 안내한다(성공으로 접지 않는다). 재조회 명령은 카드의 프로젝트(project - 보낸 대상)가 지금
// 프로젝트(home)와 다르면 --project 를 싣는다(mcpsrv.ShowItemCommand).
func undecodedAddLine(err error, parent *model.ItemRef, home, project, id string) string {
	line := "등록은 됐으나 " + err.Error()
	if parent != nil {
		line += fmt.Sprintf(" - 부모(%s)는 확인하지 못했다(%s 로 다시 읽어라)", parent.Item, mcpsrv.ShowItemCommand(home, project, id))
	}
	return line
}
