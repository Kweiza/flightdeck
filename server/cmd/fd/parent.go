package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"

	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/service"
	"github.com/kweiza/flightdeck/internal/store"
)

const parentHelp = "fd parent <항목> <부모> [--parent-project <p>] | <항목> --none  [--expect <부모> [--expect-project <p>] | --expect-none] [--project <p>]"

// itemParentPath 는 POST /api/v1/items/{id}/parent(카드 부모)의 경로다.
func itemParentPath(item string) string {
	return "/api/v1/items/" + urlPath(item) + "/parent"
}

// itemParentTarget 은 itemParentPath 의 거꿀이다 - 그 경로가 가리키는 항목 id(그 꼴이 아니면 빈 글). 순수 함수다.
func itemParentTarget(path string) string {
	return pathSegment(path, "/api/v1/items/", "/parent")
}

// itemParentReq 는 카드 부모 쓰기의 본문이다(internal/api 의 itemParentRequest 와 같은 꼴). parent 는 늘 싣는다 - nil 이면 null(떼기)이다.
// expected_parent 는 원문이다: 비면 칸째 빠지고(맞대지 않음), "null" 이면 「부모가 없었다」, 좌표면 「그 부모였다」.
type itemParentReq struct {
	Project        string          `json:"project"`
	Parent         *parentWire     `json:"parent"`
	ExpectedParent json.RawMessage `json:"expected_parent,omitempty"`
	SessionID      string          `json:"session_id,omitempty"`
}

// runParent 는 `fd parent <항목> <부모> | <항목> --none` 다. 부모가 다른 카드의 자식이면 서버가 그 뿌리 밑으로 편다(결과 줄이 말한다).
//
// ★ 쓰기 순서: 인자 확인(쓰기 0, 종료 2) → 서버의 능력 표지(add 의 parent 와 같은 관문 - 못 읽거나 없으면 POST 0) → 세션 탐지(읽기만 -
// 세션을 열지 않는다) → POST → 성공한 뒤에만 아웃박스 Flush. 라우트를 모르는 옛 서버(평문 404 · no_route)면 서버를 올리라고 말한다.
func (a *App) runParent(ctx context.Context, args []string, out io.Writer) int {
	fs := newFlagSet("parent")
	var f parentCmdFlags
	fs.BoolVar(&f.none, "none", false, "부모를 뗀다(닫힌 카드도)")
	fs.StringVar(&f.parentProject, "parent-project", "", "부모가 다른 프로젝트(워크스페이스 멤버)의 것일 때만. 비면 이 카드와 같은 프로젝트")
	fs.StringVar(&f.expect, "expect", "", "그 사이 남이 바꿨으면 거절한다 - 지금 부모가 이 카드일 때만 바꾼다")
	fs.StringVar(&f.expectProject, "expect-project", "", "--expect 의 카드가 다른 프로젝트의 것일 때만")
	fs.BoolVar(&f.expectNone, "expect-none", false, "그 사이 남이 붙였으면 거절한다 - 지금 부모가 없을 때만 바꾼다")
	project := fs.String("project", "", "카드의 프로젝트(비면 이 저장소의 것)")
	pos, rest := TakeLeadingPositionals(args)
	if err := fs.Parse(rest); err != nil {
		return 2
	}
	fs.Visit(func(fl *flag.Flag) { f.set = append(f.set, fl.Name) })
	req, item, why := parentArgs(append(pos, fs.Args()...), f)
	if why != "" {
		fmt.Fprintf(out, "parent: %s - 바꾸지 않았다(쓰기 0).\n  %s\n", why, parentHelp)
		return 2
	}
	req.Project = a.TargetProject(*project)
	if strings.TrimSpace(req.Project) == "" {
		fmt.Fprintln(out, "카드의 프로젝트를 정할 수 없다 - 프로젝트 저장소 안에서 부르거나 --project 를 줘라.")
		return 2
	}
	if err := a.itemParentGate(ctx, "부모를 바꾸지 않았다", "부모를 바꾸지 않았다(쓰기 0). /fd-update 로 서버를 올려라"); err != nil {
		fmt.Fprintln(out, err.Error())
		return 1
	}
	sess, err := a.humanWriteSession(ctx, "fd parent", parentFailure)
	if err != nil {
		fmt.Fprintf(out, "바꾸지 않았다(쓰기 0): %v\n", err)
		return 1
	}
	req.SessionID = sess
	if sess != "" {
		a.cli.Session = sess
	}
	res, err := a.cli.Write(ctx, CmdParent, itemParentPath(item), req)
	if err != nil {
		fmt.Fprintln(out, FailureLine("부모를 바꾸지 못했다", err, parentFailure))
		return 1
	}
	if !res.Sent {
		fmt.Fprintf(out, "%s: %s\n", res.Mode, res.Reason)
		return 1
	}
	a.cli.Flush(ctx)
	var got service.ItemParentResult
	if err := json.Unmarshal(res.Body, &got); err != nil {
		body, _ := json.Marshal(req)
		fmt.Fprintf(out, "부모 쓰기는 서버가 받았으나 응답을 못 읽었다(%v) - %s 확인해라\n", err, cardShowCheck(item, body))
		return 1
	}
	fmt.Fprintln(out, parentDone(got, res.Replayed))
	return 0
}

// parentCmdFlags 는 fd parent 의 깃발 값이다. set 은 실제로 준 깃발 이름이다(빈 값을 「안 줌」으로 접지 않으려고).
type parentCmdFlags struct {
	none, expectNone                     bool
	parentProject, expect, expectProject string
	set                                  []string
}

func (f parentCmdFlags) given(name string) bool { return slices.Contains(f.set, name) }

// parentArgs 는 fd parent 의 위치 인자 · 깃발을 본문과 항목으로 읽는다(아니면 사유 - 쓰기 0, 종료 2). 순수 함수다. 빈 인자를 지우고
// 앞당기지 않는다(blankPositional - 빈 항목이 부모를 항목으로 삼지 않게). 준 칸은 다듬지 않는다 - 공백 품은 id 는 서버가 거절한다.
func parentArgs(pos []string, f parentCmdFlags) (itemParentReq, string, string) {
	var req itemParentReq
	switch {
	case f.none && len(pos) == 1:
	case !f.none && len(pos) == 2:
		req.Parent = &parentWire{Item: pos[1], Project: f.parentProject}
	default:
		return req, "", "인자가 맞지 않는다(항목 하나와 부모 하나, 또는 항목 하나와 --none)"
	}
	if blank := blankPositional(pos, func(i int) string { return [...]string{"항목이 비었다", "부모가 비었다"}[i] }); blank != "" {
		return req, "", blank
	}
	switch {
	case f.given("parent-project") && f.none:
		return req, "", "--parent-project 는 --none 과 함께 쓰지 않는다"
	case f.given("parent-project") && strings.TrimSpace(f.parentProject) == "":
		return req, "", "--parent-project 가 비었다 - 같은 프로젝트의 부모면 빼라"
	case f.given("expect") && f.expectNone:
		return req, "", "--expect 와 --expect-none 은 둘 중 하나다"
	case f.given("expect-project") && !f.given("expect"):
		return req, "", "--expect-project 는 --expect 와 함께만 쓴다"
	case f.given("expect") && strings.TrimSpace(f.expect) == "":
		return req, "", "--expect 가 비었다 - 지금 부모가 없을 때만 바꾸려면 --expect-none 이다"
	case f.given("expect-project") && strings.TrimSpace(f.expectProject) == "":
		return req, "", "--expect-project 가 비었다 - 같은 프로젝트면 빼라"
	}
	switch {
	case f.expectNone:
		req.ExpectedParent = json.RawMessage("null")
	case f.given("expect"):
		req.ExpectedParent, _ = json.Marshal(parentWire{Item: f.expect, Project: f.expectProject}) // 글 칸뿐이라 실패하지 않는다
	}
	return req, pos[0], ""
}

// parentDone 은 부모 쓰기 결과 한 줄이다. 순수 함수다. 모두 응답(서버가 정한 실제 앞 → 뒤)에서 온다. 재생이면 응답이 첫 처리 때의
// 바이트라 「지금」이라고 쓰지 않는다(그 사이 남이 바꿨을 수 있다).
func parentDone(r service.ItemParentResult, replayed bool) string {
	var b strings.Builder
	if r.Unchanged {
		fmt.Fprintf(&b, "parent %s: 바뀐 것 없음(이미 %s)", r.Item, parentWord(r.Project, r.After))
	} else {
		fmt.Fprintf(&b, "parent %s: %s → %s", r.Item, parentWord(r.Project, r.Before), parentWord(r.Project, r.After))
	}
	if !r.Unchanged && r.Before == nil && r.After == nil {
		b.WriteString(" - 부모 id 없이 부모 프로젝트만 찬 칸을 비웠다")
	}
	if f := r.FlattenedFrom; f != nil {
		fmt.Fprintf(&b, " - 고른 부모 %s 가 다른 카드의 자식이라 그 뿌리 밑으로 폈다", parentWord(r.Project, f))
	}
	fmt.Fprintf(&b, " (via %s", r.Via)
	if r.SessionID != "" {
		b.WriteString(" " + r.SessionID)
	}
	b.WriteString(")")
	if replayed {
		b.WriteString(" - 같은 요청의 재시도라 처음 응답을 다시 냈다")
	}
	return b.String()
}

// parentWord 는 부모 좌표의 글이다: 없으면 「부모 없음」, 카드와 같은 프로젝트면 id, 아니면 프로젝트/id.
func parentWord(home string, r *model.ItemRef) string {
	switch {
	case r == nil:
		return "부모 없음"
	case r.Project == home:
		return r.Item
	}
	return r.Project + "/" + r.Item
}

// parentKnownCodes 는 부모 쓰기의 알려진 거절 코드다 - 서버가 지은 사유를 그대로 싣는다. 부모 판정 표(judge.ParentCodes)는 표에서
// 뽑는다(손 목록이 아니다).
var parentKnownCodes = append(judge.ParentCodes(), service.CodeParentMismatch, store.CodeParentForbidden, store.CodeSessionScope,
	service.CodeIdempotencyConflict, "refused", "session_not_yours")

// parentFailure 는 부모 쓰기의 실패 한 줄이다. 라우트를 모르는 서버(평문 404 · no_route)면 서버를 올리라고 말하고(routeFailure), 알려진
// 코드는 서버가 지은 사유를 싣고, 그 밖은 상태와 코드만 낸다(서버 본문 원문은 싣지 않는다). 진짜 404 들(없는 카드 item_missing ·
// 없는 부모 parent_missing · 없는 세션 not_found)은 라우트 없음과 다른 줄이다.
func parentFailure(err error) string {
	var ae *APIError
	if !errors.As(err, &ae) {
		return err.Error()
	}
	if s := routeFailure(ae, "카드 부모 바꾸기가"); s != "" {
		return s
	}
	head := strings.TrimSpace(strconv.Itoa(ae.Status) + " " + ae.Code)
	if slices.Contains(parentKnownCodes, ae.Code) {
		line := head + " - " + ae.Message
		if ae.Guidance != "" {
			line += " (" + ae.Guidance + ")"
		}
		return line
	}
	if ae.Code == "not_found" {
		return head + " - 그 프로젝트나 세션이 없다"
	}
	return head
}
