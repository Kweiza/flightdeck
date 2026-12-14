package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/mcpsrv"
	"github.com/kweiza/flightdeck/internal/service"
	"github.com/kweiza/flightdeck/internal/window"
)

// 넘겨받기(`fd pick <id> --take` · MCP `pick(item_id, take: true)`)의 클라이언트 몫 - 같은 창의 다음 대화가 앞 대화의 선점 하나를 넘겨받는다
// (DESIGN 「창 증표와 방문」의 넘겨받기 쓰기). 판정은 서버가 한 Tx 에서 한다(service.Take). 여기는 그 요청에 이 창의 좌표 · 증표를 싣는 자리다.
//
// ★ 전용 경로(POST /items/{id}/take)로만 보낸다. 그 경로가 없는 옛 서버는 404(라우트 없음)로 끝나 아무것도 안 쓴다 - claim 경로에 칸을 얹으면
//   옛 서버가 칸을 버리고 빈 항목을 선점한다. 라우트 없음 404 는 「이 서버는 --take 를 모른다」로 옮기고(take_unsupported), fd 꼴 404(없는
//   항목 · 카드)는 서버 글 그대로 둔다 - 둘의 문구 · 로그가 다르다.
// ★ 증표가 없으면(창을 못 가림 · 증표 파일 없음 · 다른 서버나 토큰의 증표) 보내지 않는다(요청 0). 아웃박스를 비우기(Flush)보다도 먼저다.
// ★ 증표 원값은 이 요청 본문에만 싣는다 - 로그 · 오류 글 · 아웃박스(선점은 오프라인 거절이라 쌓이지 않는다)에 안 남는다.

// takeUnsupported 는 넘겨받기 경로가 없는 서버의 코드다(클라이언트가 짓는다 - 서버는 이 코드를 안 낸다).
const takeUnsupported = "take_unsupported"

// harnessWindow 는 이 프로세스를 띄운 하네스 창의 좌표다(harnessProcOf - 훅의 대화 비콘 · 증표 파일과 CLI 의 넘겨받기가 같은 하나로 잰다). 못
// 가리면 반쪽이다(Valid 가 거짓).
func (a *App) harnessWindow() window.Key {
	pid, started := harnessProcOf(a)
	return window.Key{MachineID: a.machine, ClaudePID: pid, Started: started}
}

// takeProof 는 좌표 k 의 창을 넘겨받기에서 증명할 창 식별과 증표다. 증표가 없으면 why 가 그 까닭이고 둘은 빈 글이다(요청하지 않는다).
// 증표를 고르는 규칙(이 창의 파일 · 이 서버 · 이 토큰이 발급한 것)은 띄움의 증명과 같은 windowProof 하나다.
func (a *App) takeProof(k window.Key) (win, cred, why string) {
	if !k.Valid() {
		return "", "", "이 창(하네스 프로세스)을 못 가렸다"
	}
	if win, cred = a.windowProof(k); cred == "" {
		return "", "", "이 창의 증표 파일이 없다(옛 fd 로 띄운 창 · 못 읽은 파일 · 다른 서버나 토큰이 발급한 증표)"
	}
	return win, cred, ""
}

// claimProof 는 일반 선점 요청(claimReq)에 실을 창 식별 · 증표다(표시 전용 - 증표가 있을 때만 둘 다, 아니면 둘 다 빈 글이라 칸이 빠진다).
func (a *App) claimProof(k window.Key) (win, cred string) {
	win, cred, _ = a.takeProof(k)
	return win, cred
}

// takeNoProof 는 증표가 없어 보내지 않은 넘겨받기의 거절 사유와 처방이다(CLI · MCP 가 같은 글). 순수 함수다.
func takeNoProof(why, project, item string) (reason, guidance string) {
	return "이 창을 증명할 증표가 없다(" + why + ") - 넘겨받기를 보내지 않았다", judge.ReclaimLine(project, item)
}

// takeRouteFailure 는 넘겨받기 쓰기의 실패를 옮긴다: 라우트가 없다는 거절(OldServerStatus - 평문 · no_route 404, 405)이면 「이 서버는 --take 를
// 모른다」(take_unsupported)로, 그 밖은 그대로다(fd 꼴 404 의 없는 항목 · 카드 포함). 옮겼으면 moved 가 참이다. 서버 오류 본문은 싣지 않는다.
// 순수 함수다.
func takeRouteFailure(err error, project, item string) (out error, moved bool) {
	var ae *APIError
	if !errors.As(err, &ae) || !OldServerStatus(ae) {
		return err, false
	}
	return &APIError{
		Status: ae.Status, Path: ae.Path, Code: takeUnsupported, RequestID: ae.RequestID,
		Message:  "이 서버는 --take 를 모른다(판이 낮아 넘겨받기 경로가 없다) - 넘겨받지 않았다(" + takeUnsupported + ")",
		Guidance: "서버를 올려라(/fd-update). 그 전에는 " + judge.ReclaimLine(project, item),
	}, true
}

// sendTake 는 넘겨받기 한 번을 보낸다(CLI · MCP 백엔드가 이 하나를 지난다). 명령 이름은 pick 이다 - 오프라인 거절 · 멱등 키 · 요청 전 관측이
// 선점과 같은 축이다.
func (a *App) sendTake(ctx context.Context, req takeReq) (WriteResult, error) {
	res, err := a.cli.Write(ctx, "pick", "/api/v1/items/"+urlPath(req.Item)+"/take", req)
	err, moved := takeRouteFailure(err, req.Project, req.Item)
	if moved {
		a.log.Info("넘겨받기: 서버에 그 경로가 없다(옛 판)", "event", "pick.take", "shape", "no_route")
	}
	return res, err
}

// takeClaim 은 `fd pick <id> --take` 다. 순서: 세션 단서 가드(--cc-session - 순수) → 이 창의 증표(없으면 요청 0) → 아웃박스 비우기 · 세션 →
// 넘겨받기 → 응답이 요청한 항목을 다뤘나 대조.
func (a *App) takeClaim(ctx context.Context, pa pickArgs, out io.Writer) int {
	project, item := a.TargetProject(pa.project), pa.ids[0]
	if _, why := a.sessionAxis(pa.session, "fd pick"); why != "" {
		fmt.Fprintln(out, "넘겨받지 못했다: "+why)
		return 1
	}
	win, cred, why := a.takeProof(a.harnessWindow())
	if why != "" {
		reason, guidance := takeNoProof(why, project, item)
		fmt.Fprintln(out, mcpsrv.RenderRefusal("pick --take", reason, guidance))
		return 1
	}
	a.cli.Flush(ctx)
	sess, err := a.requiredSession(ctx, pa.session, "pick")
	if err != nil {
		fmt.Fprintln(out, FailureLine("넘겨받지 못했다", err, nil))
		return 1
	}
	a.cli.Session = sess.ID
	res, err := a.sendTake(ctx, takeReq{Item: item, Project: project, SessionID: sess.ID, SessionCC: sess.CC, Window: win, WindowCred: cred})
	if err != nil {
		fmt.Fprintln(out, FailureLine("넘겨받지 못했다", err, nil))
		return 1
	}
	var pr service.PickResult
	if err := json.Unmarshal(res.Body, &pr); err != nil {
		fmt.Fprintf(out, "넘겨받기 응답 해석 실패: %v\n", err)
		return 1
	}
	fmt.Fprintln(out, mcpsrv.RenderPick(pr, a.now()))
	defer a.printTailWith(ctx, out, mcpsrv.PickOverlapTail(pr))
	// 보낸 것과 돌아온 것을 대조한다(runPick 과 같은 함수) - 응답이 그 항목을 말하지 않으면 성공으로 끝내지 않는다.
	if missing := judge.UnaccountedIDs(pa.ids, pr.AccountedIDs()); len(missing) > 0 {
		fmt.Fprint(out, mcpsrv.RenderBundleUnaccounted(missing))
		return 1
	}
	return 0
}
