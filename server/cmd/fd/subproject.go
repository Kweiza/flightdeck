package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/mcpsrv"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/service"
)

const projectSubHelp = "fd project sub ls [--history [--limit N]] [--project <프로젝트>]  - 서브 프로젝트 정의 · 명부 · (개정 이력)을 낸다\n" +
	"  fd project sub set <이름> <경로>… --reason \"...\" [--rev N] [--project <프로젝트>]  - 이름 하나의 범위를 정한다\n" +
	"  fd project sub rm <이름> --reason \"...\" [--rev N] [--project <프로젝트>]  - 이름 하나를 지운다\n" +
	"  fd project sub ack --reason \"...\" [--project <프로젝트>]  - 지금 저장소 모양을 보고 정의를 그대로 둔다\n" +
	"  fd project sub pin <항목> <이름> | <항목> --auto [--project <프로젝트>]  - 카드를 서브 프로젝트 하나에 고정하거나 풀어 경로로 읽는다"

// subprojectsPath 는 GET · POST /api/v1/projects/{id}/subprojects 의 경로다.
func subprojectsPath(project string) string {
	return "/api/v1/projects/" + urlPath(project) + "/subprojects"
}

// subprojectsTarget 은 subprojectsPath 의 거꿀이다 - 그 경로가 가리키는 프로젝트 id(그 꼴이 아니거나 풀리지 않으면 빈 글). 순수
// 함수다.
func subprojectsTarget(path string) string {
	return pathSegment(path, "/api/v1/projects/", "/subprojects")
}

// subprojectPinPath 는 POST /api/v1/items/{id}/subproject(카드 고정)의 경로다.
func subprojectPinPath(item string) string {
	return "/api/v1/items/" + urlPath(item) + "/subproject"
}

// subprojectPinTarget 은 subprojectPinPath 의 거꿀이다 - 그 경로가 가리키는 항목 id(그 꼴이 아니면 빈 글). 순수 함수다.
func subprojectPinTarget(path string) string {
	return pathSegment(path, "/api/v1/items/", "/subproject")
}

// pathSegment 는 prefix + <마디 하나> + suffix 꼴의 경로에서 그 마디를 풀어 낸다(그 꼴이 아니거나 풀리지 않으면 빈 글). 순수
// 함수다. urlPath 의 이스케이프는 경로 풀기(url.PathUnescape)로 되돌아간다.
func pathSegment(path, prefix, suffix string) string {
	rest, ok := strings.CutPrefix(path, prefix)
	if !ok {
		return ""
	}
	esc, ok := strings.CutSuffix(rest, suffix)
	if !ok || esc == "" || strings.Contains(esc, "/") {
		return ""
	}
	id, err := url.PathUnescape(esc)
	if err != nil {
		return ""
	}
	return id
}

// subprojectReq 는 서브 프로젝트 쓰기의 본문이다. 필드 이름이 internal/api 의 subprojectRequest 와 어긋나면 서버가 조용히 0값을
// 받는다(subproject_cli_test.go 가 잠근다). 작성자 · 기기 · via 칸은 없다 - 서버가 토큰과 세션에서 정한다. expected_rev 는 --rev 를
// 줬을 때만 싣는다.
type subprojectReq struct {
	Op          string   `json:"op"`
	Name        string   `json:"name,omitempty"`
	Paths       []string `json:"paths,omitempty"`
	Reason      string   `json:"reason"`
	ExpectedRev *int64   `json:"expected_rev,omitempty"`
	SessionID   string   `json:"session_id,omitempty"`
}

// subprojectPinReq 는 카드 고정의 본문이다. 필드 이름이 internal/api 의 subprojectPinRequest 와 어긋나면 서버가 조용히 0값을 받는다
// (subproject_seam_test.go 가 잠근다). CLI 는 기대값(expected_pin · expected_def_rev)을 싣지 않는다 - 응답의 실제 앞 → 뒤가 남의
// 쓰기를 덮었는지 보인다(담당자 바꾸기와 같은 꼴).
type subprojectPinReq struct {
	Project   string `json:"project"`
	Name      string `json:"name,omitempty"`
	Auto      bool   `json:"auto,omitempty"`
	SessionID string `json:"session_id,omitempty"`
}

// runProjectSub 는 `fd project sub <ls|set|rm|ack|pin>` 다.
func (a *App) runProjectSub(ctx context.Context, args []string, out io.Writer) int {
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		fmt.Fprintln(out, "project sub 하위 명령을 줘라:")
		fmt.Fprintln(out, "  "+projectSubHelp)
		return 2
	}
	switch args[0] {
	case "ls":
		return a.runProjectSubLs(ctx, args[1:], out)
	case model.SubprojectSet, model.SubprojectRm, model.SubprojectAck:
		return a.runProjectSubWrite(ctx, args[0], args[1:], out)
	case "pin":
		return a.runProjectSubPin(ctx, args[1:], out)
	default:
		fmt.Fprintf(out, "모르는 project sub 하위 명령: %s\n  %s\n", clip(args[0], 40), projectSubHelp)
		return 2
	}
}

// runProjectSubLs 는 `fd project sub ls` 다 - 읽기만 한다(세션을 열지 않는다).
func (a *App) runProjectSubLs(ctx context.Context, args []string, out io.Writer) int {
	fs := newFlagSet("project sub ls")
	history := fs.Bool("history", false, "개정 이력(최근 것부터)을 함께 낸다")
	limit := fs.Int("limit", 0, "이력 줄 수(--history 와 함께 - 안 주면 서버 상한)")
	project := fs.String("project", "", "볼 프로젝트(비면 이 저장소의 것)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	withLimit := flagsSet(fs)["limit"]
	if withLimit && !*history {
		fmt.Fprintln(out, "--limit 은 --history 와 함께 준다(이력 줄 수다).")
		return 2
	}
	target := a.TargetProject(*project)
	if strings.TrimSpace(target) == "" {
		fmt.Fprintln(out, "볼 프로젝트를 정할 수 없다 - 프로젝트 저장소 안에서 부르거나 --project 를 줘라.")
		return 2
	}
	path := subprojectsPath(target)
	if *history {
		path += "?history=1"
		if withLimit {
			path += "&limit=" + strconv.Itoa(*limit) // 범위(1 부터 상한까지)는 서버가 잰다 - 상한을 두 곳에 두지 않는다
		}
	}
	rr, err := a.cli.Read(ctx, path)
	if err != nil {
		if rr.Banner != "" {
			fmt.Fprintln(out, rr.Banner)
		}
		fmt.Fprintf(out, "서브 프로젝트를 읽지 못했다: %s\n", subprojectFailure(err))
		return 1
	}
	if !rr.Fresh {
		fmt.Fprintln(out, rr.Banner)
		fmt.Fprintln(out, "아래는 캐시된 정의다.")
	}
	var page service.SubprojectsPage
	if err := json.Unmarshal(rr.Body, &page); err != nil {
		fmt.Fprintf(out, "응답 해석 실패: %v\n", err)
		return 1
	}
	renderSubprojects(out, page)
	return 0
}

// renderSubprojects 는 GET 한 장을 그린다. 순수 출력이다.
func renderSubprojects(out io.Writer, page service.SubprojectsPage) {
	fmt.Fprintf(out, "프로젝트 %s · 개정 %d\n", page.Project, page.Rev)
	if len(page.Subprojects) == 0 {
		fmt.Fprintln(out, "  (서브 프로젝트 정의 없음)")
	}
	for _, d := range page.Subprojects {
		fmt.Fprintf(out, "  %s %s\n", padDisplay(d.Name, 24), strings.Join(d.Paths, ", "))
	}
	if page.Root != "" {
		members := make([]string, 0, len(page.Members))
		for _, m := range page.Members {
			members = append(members, m.ID+"("+m.Path+")")
		}
		fmt.Fprintf(out, "워크스페이스 루트 %s · 멤버 %s\n", page.Root, orNone(strings.Join(members, ", ")))
	}
	renderSubprojectBranches(out, page.SubprojectBranches)
	if page.HistoryOpen != "" {
		fmt.Fprintf(out, "이력: %s\n", page.HistoryOpen)
	}
	for _, h := range page.History {
		who := h.AuthorLogin
		if who == "" {
			who = h.Author
		}
		what := h.Op
		if h.Op != model.SubprojectAck {
			what += " " + h.Name + ": " + scopeText(h.Before) + " → " + scopeText(h.After)
		} else if h.BaseSHA != "" {
			what += " " + clip(h.BaseSHA, 12)
		}
		fmt.Fprintf(out, "  개정 %d · %s · %s · %s · %s · %s\n",
			h.Rev, h.At.UTC().Format("2006-01-02 15:04Z"), what, who, h.Via, h.Reason)
	}
	if page.HistoryMore {
		fmt.Fprintln(out, "  (더 오래된 개정이 있다 - 위는 최근 것만이다)")
	}
}

// renderSubprojectBranches 는 갈래 집계 줄이다: 갈래마다 열린 카드(진행 중 포함) 수 · 프로젝트 몫, 가려진 정의, 정의에 없는 이름에
// 고정된 카드. 순수 출력이다. 집계 칸이 없는 응답(옛 서버 - Branches 가 nil)이면 아무 줄도 안 낸다 - 0 이라고 단정하지 않는다.
func renderSubprojectBranches(out io.Writer, b service.SubprojectBranches) {
	if b.Branches == nil {
		return
	}
	if len(b.Branches) > 0 {
		renderBranchCounts(out, b)
	}
	for _, sh := range b.Shadowed {
		why := "멤버 id 와 이름이 같다"
		if sh.Code == judge.SubprojectMemberOverlap {
			why = "멤버 " + sh.Member + " 의 자리와 겹친다"
		}
		fmt.Fprintf(out, "가려진 정의: %s - %s(갈래로 안 읽는다)\n", sh.Name, why)
	}
	for _, l := range b.PinsLost {
		why := "지웠다"
		if l.Why == judge.PinShadowed {
			why = "가려졌다"
		}
		fmt.Fprintf(out, "고정한 이름 %s 가 정의에 없다(%s) - 열린 카드 %d 장을 자동으로 읽는다(fd project sub pin <항목> --auto 로 푼다)\n",
			l.Name, why, l.Open)
	}
}

// renderBranchCounts 는 갈래마다 열린 카드(진행 중 포함) 수 · 프로젝트 몫 한 줄이다. 살아 있는 갈래가 하나라도 있을 때만 부른다 -
// 갈래가 없는 프로젝트(서브 프로젝트도 멤버 자리도 없다)의 카드는 모두 프로젝트 몫이라 그 줄이 말할 것이 없다.
func renderBranchCounts(out io.Writer, b service.SubprojectBranches) {
	parts := make([]string, 0, len(b.Branches)+1)
	for _, c := range b.Branches {
		name := c.Name
		if c.Kind == judge.BranchMember {
			name = "멤버 " + c.Name
		}
		part := fmt.Sprintf("%s %d", name, c.Open)
		if c.Pinned > 0 {
			part += fmt.Sprintf("(고정 %d)", c.Pinned)
		}
		parts = append(parts, part)
	}
	parts = append(parts, fmt.Sprintf("프로젝트 몫 %d", b.ProjectShareOpen))
	fmt.Fprintf(out, "열린 카드(진행 중 포함): %s\n", strings.Join(parts, " · "))
}

// runProjectSubWrite 는 `fd project sub set · rm · ack` 다.
//
// ★ 세션 몫은 이 실행의 세션 환경에서만 온다(subprojectSession) - 세션을 열지 않는다. 오프라인이면 거절된다(JudgeOffline).
func (a *App) runProjectSubWrite(ctx context.Context, op string, args []string, out io.Writer) int {
	fs := newFlagSet("project sub " + op)
	reason := fs.String("reason", "", "왜 고치나 - 필수. 개정에 남는다")
	project := fs.String("project", "", "고칠 프로젝트(비면 이 저장소의 것)")
	var rev *int
	if op != model.SubprojectAck {
		rev = fs.Int("rev", 0, "기대하는 지금 개정(fd project sub ls 의 「개정 N」). 주면 그 사이 다른 쓰기가 있을 때 거절된다")
	}
	pos, rest := TakeLeadingPositionals(args)
	if err := fs.Parse(rest); err != nil {
		return 2
	}
	pos = append(pos, fs.Args()...)
	req := subprojectReq{Op: op, Reason: *reason}
	switch {
	case op == model.SubprojectSet && len(pos) >= 2:
		req.Name, req.Paths = pos[0], pos[1:]
	case op == model.SubprojectRm && len(pos) == 1:
		req.Name = pos[0]
	case op == model.SubprojectAck && len(pos) == 0:
	default:
		fmt.Fprintf(out, "%s 의 인자가 맞지 않는다:\n  %s\n", op, projectSubHelp)
		return 2
	}
	if blank := blankSubprojectArg(pos); blank != "" {
		fmt.Fprintf(out, "%s 의 %s - 고치지 않았다(쓰기 0).\n", op, blank)
		return 2
	}
	set := flagsSet(fs)
	if !set["reason"] || strings.TrimSpace(*reason) == "" {
		fmt.Fprintln(out, "사유를 줘라(--reason) - 개정에 남는다.")
		return 2
	}
	if rev != nil && set["rev"] {
		n := int64(*rev)
		req.ExpectedRev = &n
	}
	target := a.TargetProject(*project)
	if strings.TrimSpace(target) == "" {
		fmt.Fprintln(out, "고칠 프로젝트를 정할 수 없다 - 프로젝트 저장소 안에서 부르거나 --project 를 줘라.")
		return 2
	}

	// ★ 「쓰기 0」 관문(세션 확인)이 아웃박스 Flush 보다 먼저다 - 세션 확인이 실패하면 쌓인 판단 POST 도 내지 않는다.
	sess, err := a.subprojectSession(ctx)
	if err != nil {
		fmt.Fprintf(out, "고치지 않았다(쓰기 0): %v\n", err)
		return 1
	}
	a.cli.Flush(ctx)
	req.SessionID = sess
	if sess != "" {
		a.cli.Session = sess
	}
	res, err := a.cli.Write(ctx, CmdProjectSub, subprojectsPath(target), req)
	if err != nil {
		fmt.Fprintln(out, FailureLine("고치지 못했다", err, subprojectFailure))
		return 1
	}
	if !res.Sent {
		fmt.Fprintf(out, "%s: %s\n", res.Mode, res.Reason)
		return 1
	}
	var got service.SubprojectResult
	if err := json.Unmarshal(res.Body, &got); err != nil {
		fmt.Fprintf(out, "고쳤으나 응답을 못 읽었다: %v\n", err)
		return 1
	}
	fmt.Fprintln(out, subprojectDone(got, res.Replayed))
	return 0
}

// blankSubprojectArg 는 set · rm 의 위치 인자(이름, 경로…) 중 빈 것을 그 자리 이름으로 낸다 - 없으면 빈 글이다. 순수 함수다.
func blankSubprojectArg(pos []string) string {
	return blankPositional(pos, func(i int) string {
		if i == 0 {
			return "이름이 비었다"
		}
		return fmt.Sprintf("경로 %d 번째가 비었다", i)
	})
}

// blankPinArg 는 pin 의 위치 인자(항목, 이름) 중 빈 것을 그 자리 이름으로 낸다 - 없으면 빈 글이다. 순수 함수다.
func blankPinArg(pos []string) string {
	return blankPositional(pos, func(i int) string {
		if i == 0 {
			return "항목이 비었다"
		}
		return "이름이 비었다"
	})
}

// blankPositional 은 위치 인자 중 처음 빈 것(다듬으면 빈 글)의 자리 이름(label)이다 - 없으면 빈 글이다. 순수 함수다.
//
// ★ 빈 인자를 지우고 앞당기지 않는다(nonBlankPositionals 를 안 쓴다): `set "" api src` 에서 빈 이름을 지우면 api 가 이름이 되어
// 다른 정의를 고치고, `pin "" board` 에서 빈 항목을 지우면 board 가 항목이 된다. 받은 자리 그대로 검증하고, 하나라도 비면 아무것도
// 안 쓴다.
func blankPositional(pos []string, label func(i int) string) string {
	for i, p := range pos {
		if strings.TrimSpace(p) == "" {
			return label(i)
		}
	}
	return ""
}

// runProjectSubPin 은 `fd project sub pin <항목> <이름> | <항목> --auto` 다. `auto` 라는 이름도 정의 꼴에 맞는 이름이라 풀기는
// 위치 인자가 아니라 --auto 깃발이다.
//
// ★ 쓰기 순서: 인자 · 세션 확인(쓰기 0) → 고정 POST → 성공한 뒤에만 아웃박스 Flush. 이 라우트를 모르는 옛 서버(404 no_route)면
// 쌓인 판단도 안 보내고 끝난다 - 이 실행이 낸 쓰기가 0 이다.
func (a *App) runProjectSubPin(ctx context.Context, args []string, out io.Writer) int {
	fs := newFlagSet("project sub pin")
	auto := fs.Bool("auto", false, "고정을 풀고 경로로 읽는다(자동)")
	project := fs.String("project", "", "카드의 프로젝트(비면 이 저장소의 것)")
	pos, rest := TakeLeadingPositionals(args)
	if err := fs.Parse(rest); err != nil {
		return 2
	}
	pos = append(pos, fs.Args()...)
	req := subprojectPinReq{Auto: *auto}
	switch {
	case *auto && len(pos) == 1:
	case !*auto && len(pos) == 2:
		req.Name = pos[1]
	default:
		fmt.Fprintf(out, "pin 의 인자가 맞지 않는다(항목 하나와 이름 하나, 또는 항목 하나와 --auto):\n  %s\n", projectSubHelp)
		return 2
	}
	if blank := blankPinArg(pos); blank != "" {
		fmt.Fprintf(out, "pin 의 %s - 고치지 않았다(쓰기 0).\n", blank)
		return 2
	}
	item := pos[0]
	req.Project = a.TargetProject(*project)
	if strings.TrimSpace(req.Project) == "" {
		fmt.Fprintln(out, "카드의 프로젝트를 정할 수 없다 - 프로젝트 저장소 안에서 부르거나 --project 를 줘라.")
		return 2
	}
	sess, err := a.subprojectSession(ctx)
	if err != nil {
		fmt.Fprintf(out, "고치지 않았다(쓰기 0): %v\n", err)
		return 1
	}
	req.SessionID = sess
	if sess != "" {
		a.cli.Session = sess
	}
	res, err := a.cli.Write(ctx, CmdProjectSubPin, subprojectPinPath(item), req)
	if err != nil {
		fmt.Fprintln(out, FailureLine("고정을 바꾸지 못했다", err, pinFailure))
		return 1
	}
	if !res.Sent {
		fmt.Fprintf(out, "%s: %s\n", res.Mode, res.Reason)
		return 1
	}
	a.cli.Flush(ctx)
	var got service.PinResult
	if err := json.Unmarshal(res.Body, &got); err != nil {
		fmt.Fprintf(out, "고정을 바꿨으나 응답을 못 읽었다: %v\n", err)
		return 1
	}
	fmt.Fprintln(out, pinDone(got, res.Replayed))
	return 0
}

// pinDone 은 고정 쓰기 결과 한 줄이다. 순수 함수다. 모두 응답(서버가 정한 실제 앞 → 뒤 · 그 처리의 갈래)에서 온다. 재생이면 응답이
// 첫 처리 때의 바이트라 갈래도 그때의 것이다 - 「지금」이라고 쓰지 않는다(그 사이 남이 고정을 바꿨을 수 있다).
func pinDone(r service.PinResult, replayed bool) string {
	var b strings.Builder
	after := pinWord(r.After)
	if r.Unchanged {
		fmt.Fprintf(&b, "pin %s: 바뀐 것 없음(이미 %s)", r.Item, after)
	} else {
		fmt.Fprintf(&b, "pin %s: %s → %s", r.Item, pinWord(r.Before), after)
	}
	branch := mcpsrv.BranchText(r.Subproject)
	if branch == "" {
		branch = "없음(서브 프로젝트 정의 · 멤버가 없다)"
	}
	when := "지금"
	if replayed {
		when = "첫 처리 당시"
	}
	fmt.Fprintf(&b, " · %s 갈래: %s (via %s", when, branch, r.Via)
	if r.SessionID != "" {
		b.WriteString(" " + r.SessionID)
	}
	b.WriteString(")")
	if lost := mcpsrv.PinLostText(r.Subproject); lost != "" {
		b.WriteString(" - " + lost)
	}
	if replayed {
		b.WriteString(" - 같은 요청의 재시도라 처음 응답을 다시 냈다")
	}
	return b.String()
}

// pinWord 는 고정 값의 글이다(nil · 빈 글이면 자동).
func pinWord(p *string) string {
	if p == nil || *p == "" {
		return "자동"
	}
	return *p
}

// subprojectDone 은 쓰기 결과 한 줄이다. 순수 함수다. 모두 응답(서버가 정한 값)에서 온다 - replayed 는 응답 헤더
// (Idempotency-Replayed)다.
func subprojectDone(r service.SubprojectResult, replayed bool) string {
	var b strings.Builder
	switch {
	case r.Change == nil:
		fmt.Fprintf(&b, "ack: 기준 %s · 최상위 %d개를 보고 정의를 그대로 둔다", orNone(clip(r.Base.SHA, 12)), len(r.Base.Top))
	case r.Unchanged:
		fmt.Fprintf(&b, "%s %s: 바뀐 것 없음 %s", r.Op, r.Change.Name, scopeText(r.Change.After))
	default:
		fmt.Fprintf(&b, "%s %s: %s → %s", r.Op, r.Change.Name, scopeText(r.Change.Before), scopeText(r.Change.After))
	}
	fmt.Fprintf(&b, " (개정 %d · via %s", r.Rev, r.Via)
	if r.SessionID != "" {
		b.WriteString(" " + r.SessionID)
	}
	b.WriteString(")")
	switch p := r.Pinned; {
	case p != nil && p.Open+p.Closed > 0:
		fmt.Fprintf(&b, " - 이 이름에 고정돼 있던 카드 열림 %d · 닫힘 %d 장은 이제 자동으로 읽힌다", p.Open, p.Closed)
	case r.Op == model.SubprojectRm:
		b.WriteString(" - 풀린 고정 0") // 셈 칸이 없다 = 이 rm 이 푼 유효 고정이 없다(가려진 정의의 고정은 이미 자동이다)
	}
	if replayed {
		b.WriteString(" - 같은 요청의 재시도라 처음 개정을 다시 냈다")
	}
	return b.String()
}

// scopeText 는 범위 하나의 표시다. nil 이면 그 이름이 없다.
func scopeText(paths []string) string {
	if paths == nil {
		return "(없음)"
	}
	return "[" + strings.Join(paths, ", ") + "]"
}

func orNone(s string) string {
	if strings.TrimSpace(s) == "" {
		return "(없음)"
	}
	return s
}

// subprojectSession 은 서브 프로젝트 쓰기의 세션 몫이다. 순서:
//
//   - 세션 환경(FD_SESSION · 하네스의 세션 변수)이 하나도 없으면 빈 글이다 - 세션 밖의 사람 쓰기(via=cli)다.
//   - 있으면 그 세션을 서버에서 **방금** 찾는다(readSession - 캐시 값은 안 쓴다). 못 찾거나 미도달 · 캐시뿐이거나, 둘 다 있는데
//     서로 다른 세션이면 오류다 - 부르는 쪽은 아무것도 안 쓰고 멈춘다. 세션 환경이 있는데 cli 로 떨어지면 그 세션의 쓰기가 사람의
//     쓰기로 남는다.
//
// ★ 세션을 열지 않는다(a.sessionID · OpenSession 을 안 쓴다) - 사람이 치는 명령이 세션 생성 쓰기를 내면 안 된다.
func (a *App) subprojectSession(ctx context.Context) (string, error) {
	fdSess := ""
	if v, ok := a.env("FD_SESSION"); ok {
		fdSess = strings.TrimSpace(v)
	}
	cc, why := a.sessionAxis("", "fd project sub")
	if why != "" {
		return "", errors.New(why)
	}
	if fdSess == "" && cc == "" {
		return "", nil
	}
	find := func(q url.Values, what string) (string, error) {
		sess, fresh, err := a.readSession(ctx, q)
		switch {
		case err != nil:
			return "", fmt.Errorf("세션 환경(%s)의 세션을 서버에서 못 찾았다: %s", what, subprojectFailure(err))
		case !fresh:
			return "", fmt.Errorf("세션 환경(%s)의 세션을 서버에서 확인하지 못했다(미도달 - 캐시 값은 안 쓴다)", what)
		case sess.ID == "":
			return "", fmt.Errorf("세션 환경(%s)의 세션이 서버에 없다", what)
		}
		return sess.ID, nil
	}
	byID, byCC := "", ""
	var err error
	if fdSess != "" {
		if byID, err = find(url.Values{"id": {fdSess}}, "FD_SESSION"); err != nil {
			return "", err
		}
	}
	if cc != "" {
		if byCC, err = find(a.sessionCoord(cc), a.sessionEnvName()); err != nil {
			return "", err
		}
	}
	if byID != "" && byCC != "" && byID != byCC {
		return "", fmt.Errorf("세션 환경 둘이 다른 세션을 가리킨다(FD_SESSION %s · %s %s) - 어느 세션의 쓰기인지 모른다",
			clip(byID, 40), a.sessionEnvName(), clip(byCC, 40))
	}
	if byID != "" {
		return byID, nil
	}
	return byCC, nil
}

// pinFailure 는 고정 쓰기의 실패 한 줄이다. 고정 라우트의 알려진 코드만 다듬고, 그 밖은 정의 쓰기의 실패 줄(subprojectFailure -
// 라우트를 모르는 옛 서버 · 인가 · 정의 거절)을 그대로 쓴다.
func pinFailure(err error) string {
	var ae *APIError
	if !errors.As(err, &ae) {
		return err.Error()
	}
	if s := routeFailure(ae, "서브 프로젝트 고정이"); s != "" {
		return s
	}
	head := strings.TrimSpace(strconv.Itoa(ae.Status) + " " + ae.Code)
	switch ae.Code {
	case service.CodeSubprojectShadowed, service.CodeSubprojectPinTarget, service.CodeSubprojectPinMismatch,
		service.CodeSubprojectPinExpected, "item_closed":
		return head + " - " + ae.Message
	case judge.SubprojectNotFound:
		return head + " - " + ae.Message + " (fd project sub ls 로 정의를 본다)"
	}
	if ae.Status == http.StatusNotFound && ae.Code == "not_found" {
		return head + " - 그 항목 · 프로젝트나 세션이 없다"
	}
	return subprojectFailure(err)
}

// subprojectFailure 는 실패 한 줄이다. 라우트를 모르는 서버면 서버를 올리라고 말하고(routeFailure), 이 동사의 알려진 코드는 다듬고,
// 그 밖은 상태와 코드를 받은 그대로 낸다(잘라 내지 않는다). 서버 본문 원문은 싣지 않는다 - 알려진 코드의 사유(서버가 지은 문장)만.
func subprojectFailure(err error) string {
	var ae *APIError
	if !errors.As(err, &ae) {
		return err.Error()
	}
	if s := routeFailure(ae, "서브 프로젝트가"); s != "" {
		return s
	}
	head := strings.TrimSpace(strconv.Itoa(ae.Status) + " " + ae.Code)
	switch ae.Code {
	case "subproject_forbidden":
		return head + " - 계정이 정해진 기기 토큰이나 화면에서만 고친다(공용 토큰이면 fd login)"
	case service.CodeSubprojectRevMismatch:
		var body struct {
			Error struct {
				Current *service.SubprojectCurrent `json:"current"`
			} `json:"error"`
		}
		now := ""
		if json.Unmarshal([]byte(ae.Raw), &body) == nil && body.Error.Current != nil {
			now = fmt.Sprintf(" 지금은 개정 %d 다.", body.Error.Current.Rev)
		}
		return head + " - 그 사이 다른 쓰기가 있었다." + now + " fd project sub ls 로 보고 --rev 를 지금 개정으로 다시 불러라"
	case judge.SubprojectNotFound, judge.SubprojectNameTaken, judge.SubprojectMemberOverlap, judge.SubprojectOverlap,
		judge.SubprojectLimit, service.CodeSubprojectBaseMoved, service.CodeSubprojectBaseUnknown, service.CodeSubprojectBaseTooLarge,
		service.CodeSubprojectOp, service.CodeSubprojectName, service.CodeSubprojectPaths, service.CodeEmptyReason,
		service.CodeSubprojectReason:
		return head + " - " + ae.Message
	}
	if ae.Status == http.StatusNotFound && ae.Code == "not_found" {
		return head + " - 그 프로젝트나 세션이 없다"
	}
	return head
}
