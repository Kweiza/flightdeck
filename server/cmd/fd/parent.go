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
// 세션을 열지 않는다) → POST → 응답이 이 요청의 결과인지 확인(parentResultOf) → 그때만 성공 줄 · 종료 0 · 아웃박스 Flush. 라우트를
// 모르는 옛 서버(평문 404 · no_route)면 서버를 올리라고 말한다. 2xx 인데 결과로 못 읽으면 성공도 실패도 아닌 「결과 미확인」이다.
func (a *App) runParent(ctx context.Context, args []string, out io.Writer) int {
	req, item, project, why, ok := parentCommandOf(args)
	if !ok {
		return 2
	}
	if why != "" {
		fmt.Fprintf(out, "parent: %s - 바꾸지 않았다(쓰기 0).\n  %s\n", why, parentHelp)
		return 2
	}
	req.Project = a.TargetProject(project)
	if strings.TrimSpace(req.Project) == "" {
		fmt.Fprintln(out, "카드의 프로젝트를 정할 수 없다 - 프로젝트 저장소 안에서 부르거나 --project 를 줘라.")
		return 2
	}
	if err := a.itemParentGate(ctx, "부모를 바꾸지 않았다", "부모를 바꾸지 않았다(쓰기 0). /fd-update 로 서버를 올려라"); err != nil {
		fmt.Fprintln(out, err.Error())
		return 1
	}
	sess, err := a.writeSession(ctx, "", "fd parent", false, parentFailure)
	if err != nil {
		fmt.Fprintf(out, "바꾸지 않았다(쓰기 0): %v\n", err)
		return 1
	}
	req.SessionID = sess.ID
	if sess.ID != "" {
		a.cli.Session = sess.ID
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
	got, unsure := parentResultOf(res.Body, req.Project, item)
	if unsure != "" {
		body, _ := json.Marshal(req)
		fmt.Fprintf(out, "부모 쓰기 결과 미확인: 서버가 받았으나 %s - 바뀌었을 수 있다. %s 지금 부모를 확인해라\n", unsure,
			cardShowCheck(item, body))
		return 1
	}
	a.cli.Flush(ctx)
	fmt.Fprintln(out, parentDone(got, res.Replayed))
	return 0
}

// parentCommandOf 는 fd parent 의 인자를 본문 · 항목 · --project 원값으로 읽는다. ok 가 거짓이면 깃발 파서가 이미 말했다(종료 2),
// why 가 차면 인자가 맞지 않는다(쓰기 0, 종료 2). runParent 와 복구 명령 꼴 시험(finish 화면 · README 의 fd parent 줄)이 이 파서
// 하나를 지난다 - 명령을 내는 쪽과 받는 쪽의 깃발이 갈리면 시험이 빨갛다.
func parentCommandOf(args []string) (req itemParentReq, item, project, why string, ok bool) {
	fs := newFlagSet("parent")
	var f parentCmdFlags
	fs.BoolVar(&f.none, "none", false, "부모를 뗀다(닫힌 카드도)")
	fs.StringVar(&f.parentProject, "parent-project", "", "부모가 다른 프로젝트(워크스페이스 멤버)의 것일 때만. 비면 이 카드와 같은 프로젝트")
	fs.StringVar(&f.expect, "expect", "", "그 사이 남이 바꿨으면 거절한다 - 지금 부모가 이 카드일 때만 바꾼다")
	fs.StringVar(&f.expectProject, "expect-project", "", "--expect 의 카드가 다른 프로젝트의 것일 때만")
	fs.BoolVar(&f.expectNone, "expect-none", false, "그 사이 남이 붙였으면 거절한다 - 지금 부모가 없을 때만 바꾼다")
	fs.StringVar(&project, "project", "", "카드의 프로젝트(비면 이 저장소의 것)")
	pos, rest := TakeLeadingPositionals(args)
	if err := fs.Parse(rest); err != nil {
		return req, "", "", "", false
	}
	fs.Visit(func(fl *flag.Flag) { f.set = append(f.set, fl.Name) })
	req, item, why = parentArgs(append(pos, fs.Args()...), f)
	return req, item, project, why, true
}

// parentResultOf 는 2xx 응답이 이 요청(project · item)의 부모 쓰기 결과인지 읽는다. 순수 함수다. 아니면 unsure 에 까닭(로컬 글 - 응답
// 본문은 싣지 않는다)이 찬다: JSON 이 아니다 · 결과 칸(item · after · unchanged)이 없다(`{}` · `null` 포함) · 다른 프로젝트나 카드의
// 결과다. 그때는 성공 줄 · 종료 0 · 아웃박스 Flush 가 없다 - 앞단이 지은 2xx 나 꼴이 바뀐 응답을 「바꿨다」로 접지 않는다.
func parentResultOf(raw []byte, project, item string) (service.ItemParentResult, string) {
	var cells map[string]json.RawMessage
	if json.Unmarshal(raw, &cells) != nil {
		return service.ItemParentResult{}, "응답을 JSON 객체로 읽지 못했다"
	}
	for _, k := range []string{"project", "item", "after", "unchanged"} {
		if _, has := cells[k]; !has {
			return service.ItemParentResult{}, "응답에 결과 칸(" + k + ")이 없다"
		}
	}
	var got service.ItemParentResult
	if json.Unmarshal(raw, &got) != nil {
		return service.ItemParentResult{}, "응답의 결과 칸을 읽지 못했다"
	}
	if got.Project != project || got.Item != item {
		return service.ItemParentResult{}, "응답이 이 요청의 카드 결과가 아니다"
	}
	return got, ""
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

// parentCodeWords 는 부모 쓰기 거절의 알려진 코드마다 로컬에서 정한 한 마디다. 코드는 진단 출력의 허용 목록(diagCode - setup.go 의
// diagKnownCodes) 하나를 지난 것만 싣고, 문구 · 안내는 서버의 message · guidance 가 아니라 여기서 정한다 - 앞단이 지은 여러 줄 본문 ·
// 되비친 자격증명이 터미널로 나가지 않는다.
var parentCodeWords = map[string]string{
	judge.CodeItemMissing:           "그 카드가 원장에 없다(항목 id 와 --project 를 확인해라)",
	judge.CodeParentMissing:         "부모(또는 그 부모를 편 뿌리)가 원장에 없다",
	judge.CodeParentOutside:         "부모가 이 카드 쪽 워크스페이스 밖이다",
	judge.CodeParentNotRoot:         "고른 부모를 펴면 그 뿌리에게 또 부모가 있다 - 그 사슬부터 고쳐라",
	judge.CodeParentSelf:            "부모가 이 카드 자신이 된다",
	judge.CodeChildHasChildren:      "이 카드에 자식이 있다 - 자식부터 옮겨라",
	judge.CodeChildAfterParent:      "이 카드의 선행이 그 부모를 가리킨다 - 선행을 끊거나(fd cut) 다른 부모를 골라라",
	service.CodeParentMismatch:      "그 사이 부모가 바뀌었다 - fd show 로 지금 부모를 보고 다시 정해라",
	store.CodeParentForbidden:       "이미 있는 카드의 부모는 계정 기기 토큰(fd login)으로만 바꾼다",
	store.CodeSessionScope:          "이 세션은 그 카드의 프로젝트에 쓰지 못한다(세션 밖에서 부르거나 그 프로젝트의 세션에서)",
	service.CodeIdempotencyConflict: "같은 멱등 키가 다른 요청에 쓰였다 - 다시 불러라",
	"refused":                       "요청 꼴이 맞지 않는다(항목 · 부모 id 와 프로젝트의 빈 값 · 앞뒤 공백)",
	"session_not_yours":             "그 세션은 이 기기의 것이 아니다",
	"not_found":                     "그 프로젝트나 세션이 없다",
}

// parentFailure 는 부모 쓰기의 실패 한 줄이다. 라우트를 모르는 서버(평문 404 · no_route)면 서버를 올리라고 말하고(routeFailure), 그
// 밖은 HTTP 상태와 허용 목록을 지난 코드(diagCode), 그 코드의 로컬 한 마디(parentCodeWords)만 낸다 - 서버 본문(message · guidance ·
// 원문)은 싣지 않는다. 진짜 404 들(없는 카드 item_missing · 없는 부모 parent_missing · 없는 세션 not_found)은 라우트 없음과 다른 줄이다.
func parentFailure(err error) string {
	var ae *APIError
	if !errors.As(err, &ae) {
		return err.Error()
	}
	if s := routeFailure(ae, "카드 부모 바꾸기가"); s != "" {
		return s
	}
	code := diagCode(ae.Code)
	head := strings.TrimSpace(strconv.Itoa(ae.Status) + " " + code)
	if w, ok := parentCodeWords[code]; ok {
		return head + " - " + w
	}
	return head
}
