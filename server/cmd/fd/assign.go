package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/kweiza/flightdeck/internal/service"
)

const assignHelp = "fd assign <item-id> <login> [--project <프로젝트>]"

// assignPath 는 POST /api/v1/items/{id}/assign 의 경로다.
func assignPath(itemID string) string {
	return "/api/v1/items/" + urlPath(itemID) + "/assign"
}

// assignReq 는 assign 의 본문이다. 필드 이름이 internal/api 의 assignRequest 와 어긋나면 서버가 조용히 0값을 받는다
// (assign_seam_test.go 가 잠근다). 행위자 칸은 없다 - 행위자는 서버가 토큰에서 읽는다.
type assignReq struct {
	Project string `json:"project"`
	Login   string `json:"login"`
}

// runAssign 은 `fd assign` 이다 - 항목의 담당자를 바꾼다. 해도 되는지(소유자 · 관리자 · 지금 담당자)는 서버가 정한다.
//
// ★ 오프라인에서 거절된다(JudgeOffline) - 누구에게 맡길지는 지금 담당자를 보고 하는 사람의 판단이라, 재생 시점의 담당자는 그때 본
// 값이 아니다.
func (a *App) runAssign(ctx context.Context, args []string, out io.Writer) int {
	fs := newFlagSet("assign")
	project := fs.String("project", "", "워크스페이스 멤버 프로젝트에 건다(비면 이 세션의 것)")
	itemID, rest := TakeFirstPositional(args)
	login, rest := TakeFirstPositional(rest)
	if err := fs.Parse(rest); err != nil {
		return 2
	}
	pos := fs.Args()
	if itemID == "" && len(pos) > 0 {
		itemID, pos = pos[0], pos[1:]
	}
	if login == "" && len(pos) > 0 {
		login = pos[0]
	}
	if strings.TrimSpace(itemID) == "" || strings.TrimSpace(login) == "" {
		fmt.Fprintln(out, "항목 id 와 새 담당자의 로그인 이름을 줘라:")
		fmt.Fprintln(out, "  "+assignHelp)
		return 2
	}
	res, err := a.cli.Write(ctx, CmdAssign, assignPath(itemID), assignReq{Project: a.TargetProject(*project), Login: login})
	if err != nil {
		fmt.Fprintln(out, FailureLine("담당자를 못 바꿨다", err, assignFailure))
		return 1
	}
	var got service.AssignResult
	if uerr := json.Unmarshal(res.Body, &got); uerr != nil {
		fmt.Fprintf(out, "바꿨으나 응답을 못 읽었다: %v\n", uerr)
		return 1
	}
	before := got.Before
	if before == "" {
		before = "(없음)"
	}
	fmt.Fprintf(out, "assign · %s 의 담당자: %s → %s\n", got.Item.ID, before, got.After)
	return 0
}

// assignFailure 는 실패 한 줄이다. 진단에 서버 본문을 싣지 않는다(점검표 10) - 상태 숫자와 알려진 코드만. 라우트가 없으면(옛 서버)
// 서버를 올리라고 말하고, 코드 없는 404 는 구조화된 없음(항목 · 계정)과 갈라 서버 판을 보라고 말한다.
func assignFailure(err error) string {
	var ae *APIError
	if !errors.As(err, &ae) {
		return err.Error()
	}
	if s := routeFailure(ae, "assign 이"); s != "" {
		return s
	}
	switch {
	case ae.Status == http.StatusForbidden && ae.Code == "assign_forbidden":
		return "403 assign_forbidden - 담당자는 소유자 · 관리자, 또는 그 카드의 지금 담당자가 바꾼다(공용 토큰이면 fd login)"
	case ae.Status == http.StatusNotFound:
		return "404 " + clip(ae.Code, 40) + " - 그 항목이나 로그인 이름이 없다"
	case ae.Status == http.StatusConflict && (ae.Code == "item_closed" || ae.Code == service.CodeAssigneeDisabled):
		return "409 " + ae.Code
	}
	return fmt.Sprintf("%d %s", ae.Status, clip(ae.Code, 40))
}

// routeFailure 는 그 라우트를 모르는 서버의 실패 한 줄이다(아니면 빈 글). 새 동사의 실패 줄(assign · project sub)이 같은 판정을
// 쓴다. what 은 그 동사의 이름과 조사다(「assign 이」). 라우트가 없다는 구조화된 404(no_route)는 서버를 올리라고, 코드 없는 404 는
// 이 서버의 구조화된 없음이 아니라 라우트 표가 다른 서버(옛 판 · 앞단 프록시)의 평문 404 라 서버 판을 보라고 말한다.
func routeFailure(ae *APIError, what string) string {
	switch {
	case ae.Status == http.StatusNotFound && ae.Code == "no_route":
		return "서버가 이 판보다 낮다 - " + what + " 없다(/fd-update 로 서버를 올려라)"
	case ae.Status == http.StatusNotFound && ae.Code == "":
		return "404 (코드 없음) - 서버 판이 이 판보다 낮을 수 있다(fd doctor 로 서버 판을 보고, 낮으면 /fd-update 로 서버를 올려라)"
	}
	return ""
}
