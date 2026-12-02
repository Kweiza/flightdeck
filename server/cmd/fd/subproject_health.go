package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"

	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/service"
)

// 서브 프로젝트 낡음(기본 브랜치 몫)의 CLI 표면: ls 블록, set · rm · ack 뒤의 「남은 낡음」, doctor 줄, 조정 세션 배너 꼬리. 모두 기존
// GET /api/v1/projects/{id}/subprojects(또는 훅이 이미 부르는 보드)의 건강 칸을 읽는다 - 새 요청 · 라우트가 없다.
//
// ★ 안 받음 ≠ 깨끗함: 정의가 있는데 건강 칸이 없으면(옛 서버) 「재지 않았다」로 낸다. 캐시된 응답의 낡음은 지금 경고가 아니다.

// subWrite 는 set · rm · ack 의 해석된 인자다.
type subWrite struct {
	req     subprojectReq
	project string // --project(비면 이 저장소의 것)
}

// parseSubWrite 는 `fd project sub <op>` 의 인자를 실제 쓰기와 같은 파서로 푼다(칠 명령의 왕복 시험도 이것을 부른다). 문제가 있으면
// 사람에게 낼 글과 함께 거짓이다(글이 비었으면 깃발 해석 실패 - 그 글은 깃발 묶음이 이미 냈다). 순수하다(세션 · 서버를 안 본다).
func parseSubWrite(op string, args []string) (subWrite, string, bool) {
	fs := newFlagSet("project sub " + op)
	reason := fs.String("reason", "", "왜 고치나 - 필수. 개정에 남는다")
	project := fs.String("project", "", "고칠 프로젝트(비면 이 저장소의 것)")
	var rev *int
	if op != model.SubprojectAck {
		rev = fs.Int("rev", 0, "기대하는 지금 개정(fd project sub ls 의 「개정 N」). 주면 그 사이 다른 쓰기가 있을 때 거절된다")
	}
	pos, rest := TakeLeadingPositionals(args)
	if err := fs.Parse(rest); err != nil {
		return subWrite{}, "", false
	}
	pos = append(pos, fs.Args()...)
	w := subWrite{req: subprojectReq{Op: op, Reason: *reason}, project: *project}
	switch {
	case op == model.SubprojectSet && len(pos) >= 2:
		w.req.Name, w.req.Paths = pos[0], pos[1:]
	case op == model.SubprojectRm && len(pos) == 1:
		w.req.Name = pos[0]
	case op == model.SubprojectAck && len(pos) == 0:
	default:
		return subWrite{}, fmt.Sprintf("%s 의 인자가 맞지 않는다:\n  %s", op, projectSubHelp), false
	}
	if blank := blankSubprojectArg(pos); blank != "" {
		return subWrite{}, fmt.Sprintf("%s 의 %s - 고치지 않았다(쓰기 0).", op, blank), false
	}
	// 칠 명령 틀의 자리표시(`<사유>` · `<새 경로…>`)를 채우지 않고 쳤다 - 그대로 보내면 원장에 자리표시가 남는다.
	for _, v := range append([]string{*reason, *project}, pos...) {
		if judge.DriftHole(v) {
			return subWrite{}, fmt.Sprintf("%s 의 %s 는 칠 명령 틀의 자리표시다 - 채워서 다시 쳐라. 고치지 않았다(쓰기 0).", op, v), false
		}
	}
	set := flagsSet(fs)
	if !set["reason"] || strings.TrimSpace(*reason) == "" {
		return subWrite{}, "사유를 줘라(--reason) - 개정에 남는다.", false
	}
	if rev != nil && set["rev"] {
		n := int64(*rev)
		w.req.ExpectedRev = &n
	}
	return w, "", true
}

// renderSubprojectHealth 는 ls 의 낡음 블록이다. 순수 출력이다. 정의가 없으면 아무 줄도 안 낸다(잴 것이 없다).
func renderSubprojectHealth(out io.Writer, page service.SubprojectsPage, fresh bool) {
	if len(page.Subprojects) == 0 {
		return
	}
	h := page.Health
	if h == nil {
		fmt.Fprintln(out, "낡음: 이 서버는 안 낸다(재지 않았다 - /fd-update 로 서버를 올리면 낸다)")
		return
	}
	stale := ""
	if !fresh {
		stale = " - 캐시된 응답이라 지금 경고가 아니다"
	}
	if h.Warn+h.Pending+h.Unknown == 0 {
		fmt.Fprintf(out, "낡음 없음(%s)%s\n", h.Stamp(), stale)
		return
	}
	fmt.Fprintf(out, "낡음(%s): %s%s\n", h.Stamp(), h.Counts(), stale)
	for _, d := range h.Items {
		fmt.Fprintf(out, "  %s\n", service.DriftLine(d))
	}
	if h.More > 0 {
		fmt.Fprintf(out, "  외 %d건(응답 상한에서 잘렸다 - 위 건수는 자르기 전 수다)\n", h.More)
	}
}

// remainingDrift 는 set · rm · ack 가 끝난 뒤 지금 서버에서 다시 읽은 남은 낡음이다(줄들, 없으면 nil). 캐시를 안 쓴다(ReadFresh) - 쓰기
// 직후의 판정을 캐시로 내면 방금 고친 것이 남아 보인다. 읽기 실패는 쓰기 실패가 아니다: 쓰기는 확정 응답을 받았다.
//
// 「쓰기 개정 N · 지금 개정 M」을 따로 적는다 - 그 사이 남의 쓰기가 끼면 지금 판정은 내 쓰기만의 결과가 아니다.
func (a *App) remainingDrift(ctx context.Context, target string, written service.SubprojectResult) []string {
	raw, err := a.cli.ReadFresh(ctx, subprojectsPath(target))
	if err != nil {
		return []string{fmt.Sprintf("쓰기는 끝났다(개정 %d). 남은 낡음은 못 읽었다(%s)", written.Rev, diagOf(err))}
	}
	var page service.SubprojectsPage
	if err := json.Unmarshal(raw, &page); err != nil {
		return []string{fmt.Sprintf("쓰기는 끝났다(개정 %d). 남은 낡음은 못 읽었다(응답 해석 실패)", written.Rev)}
	}
	h := page.Health
	if h == nil {
		return nil // 정의가 없거나(지울 것이 남지 않았다) 옛 서버다 - 옛 서버면 ls 가 「재지 않았다」를 낸다
	}
	lines := []string{fmt.Sprintf("남은 낡음(쓰기 개정 %d · 지금 개정 %d): %s", written.Rev, h.Rev, h.Line())}
	if written.Change == nil {
		return lines
	}
	for _, d := range h.Items { // 방금 쓴 이름의 줄(새 범위 경로의 있음 · 없음)
		if d.Subproject == written.Change.Name {
			lines = append(lines, "  "+service.DriftLine(d))
		}
	}
	return lines
}

// subprojectDoctorLine 은 doctor 서버 절의 서브 프로젝트 낡음 줄이다. 캐시를 안 쓴다(ReadFresh) - 진단은 지금 값이다. 서버 오류 본문은
// 싣지 않는다(diagOf - 상태와 알려진 코드만).
func (a *App) subprojectDoctorLine(ctx context.Context) string {
	const head = "  서브 프로젝트 낡음  "
	target := strings.TrimSpace(a.TargetProject(""))
	if target == "" {
		return head + "프로젝트 좌표가 없어 안 쟀다"
	}
	raw, err := a.cli.ReadFresh(ctx, subprojectsPath(target))
	if err != nil {
		return head + "못 읽었다(" + diagOf(err) + ")"
	}
	var page service.SubprojectsPage
	if err := json.Unmarshal(raw, &page); err != nil {
		return head + "못 읽었다(응답 해석 실패)"
	}
	switch {
	case len(page.Subprojects) == 0:
		return head + "서브 프로젝트 없음"
	case page.Health == nil:
		return head + "이 서버는 서브 프로젝트 낡음을 안 낸다(재지 않았다)"
	}
	return head + page.Health.Line()
}

// subprojectBannerTail 은 조정 세션 배너 첫 줄의 꼬리다(경고가 있을 때만 - 아직 없음 · 미확인은 배너에 안 낸다). 순수 함수다. 부르는
// 쪽이 조정 세션인지 · 보드가 신선한지를 먼저 가린다.
func subprojectBannerTail(h *service.SubprojectHealth) string {
	if h == nil || h.Warn == 0 {
		return ""
	}
	return fmt.Sprintf(" · 서브 프로젝트 낡음 %d건(fd project sub ls)", h.Warn)
}
