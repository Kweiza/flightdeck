package main

import (
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/mcpsrv"
	"github.com/kweiza/flightdeck/internal/window"
)

// 넘겨받기(`fd pick <id> --take` · MCP `pick(item_id, take: true)`)의 클라이언트 몫 - 같은 창의 다음 대화가 앞 대화의 선점 하나를 넘겨받는다
// (DESIGN 「창 증표와 방문」의 넘겨받기 쓰기). 판정은 서버가 한 Tx 에서 한다(service.Take). 여기는 그 요청에 이 창의 좌표 · 증표를 싣는 자리다.
//
// ★ 전용 경로(POST /items/{id}/take)로만 보낸다. 그 경로가 없는 옛 서버는 404(라우트 없음)로 끝나 아무것도 안 쓴다 - claim 경로에 칸을 얹으면
//   옛 서버가 칸을 버리고 빈 항목을 선점한다. 라우트 없음 404 는 「이 서버는 --take 를 모른다」로 옮기고(take_unsupported), fd 꼴 404(없는
//   항목 · 카드)는 서버 글 그대로 둔다 - 둘의 문구 · 로그가 다르다.
// ★ 증표가 없으면(창을 못 가림 · 증표 파일 없음 · 다른 서버의 증표) 보내지 않는다(요청 0). 아웃박스를 비우기(Flush)보다도 먼저다. 증표 파일에
//   그 대화의 방문이 없어도 보내지 않는다 - 서버는 방문 순번 없는 넘겨받기를 받지 않는다.
// ★ 증표를 실은 요청은 서버 기준 URL 밖 리다이렉트를 따라가지 않는다(Client.open - checkRedirectWithin).
// ★ 증표 원값은 이 요청 본문에만 싣는다 - 로그 · 오류 글 · 아웃박스(선점은 오프라인 거절이라 쌓이지 않는다)에 안 남는다.

// takeUnsupported 는 넘겨받기 경로가 없는 서버의 코드다(클라이언트가 짓는다 - 서버는 이 코드를 안 낸다).
const takeUnsupported = "take_unsupported"

// harnessWindow 는 이 프로세스를 띄운 하네스 창의 좌표다(harnessProcOf - 훅의 대화 비콘 · 증표 파일 · 채팅 답의 창 식별과 CLI 의 넘겨받기가
// 같은 하나로 잰다). 넷째 축은 이 프로세스의 pid 표(부팅 · pid 이름공간 - window.Host.Space)다. 하네스 · 시작 시각 · 부팅 판별자 가운데
// 하나라도 못 가리면 반쪽이다(Valid 가 거짓 - 창 파일을 읽지도 쓰지도 않는다).
func (a *App) harnessWindow() window.Key {
	pid, started := harnessProcOf(a)
	boot, err := convBootOf()
	if pid <= 0 || err != nil || !boot.Marked() {
		return window.Key{MachineID: a.machine}
	}
	return window.Key{MachineID: a.machine, ClaudePID: pid, Started: started, Space: boot.Space()}
}

// takeProof 는 좌표 k 의 창을 넘겨받기에서 증명할 창 식별 · 증표와 그 증표 파일(방문 목록 - wcredFile.visitOf)이다. 호출을 시작할 때 한 번
// 읽는다 - 방문 번호는 그때의 것이어야 같은 대화가 창을 떠났다 돌아온 뒤 도착한 늦은 요청을 서버가 가른다. 증표가 없으면 why 가 그
// 까닭이다(요청하지 않는다). 증표를 고르는 규칙(이 창의 파일 · 이 서버 기준 URL 이 발급한 것)은 띄움의 증명과 같은 windowProofAt 하나이고,
// 읽기만 하는 이 자리는 이 창 이름의 파일이 없을 때 옛 판 훅이 적은 옛 이름 파일로 물러난다(windowProofReadAt - 배포 때 열려 있던 창, 이
// 창이 뜬 뒤 쓰인 파일만).
func (a *App) takeProof(k window.Key) (win string, f wcredFile, why string) {
	if !k.Valid() {
		return "", wcredFile{}, "이 창(하네스 프로세스)을 못 가렸다"
	}
	launched, _ := convLaunchedAt(k.Started) // 못 옮기면 영값 - 옛 이름으로 물러서지 않는다
	if win, f = windowProofReadAt(agentRoot(a.env, homeDir(a.env)), k, a.credScope(), launched); f.Cred == "" {
		return "", wcredFile{}, "이 창의 증표 파일이 없다(옛 fd 로 띄운 창 · 못 읽은 파일 · 다른 서버가 발급한 증표)"
	}
	return win, f, ""
}

// takeNoVisit 는 증표 파일에 그 대화의 방문이 없어 보내지 않은 넘겨받기의 까닭이다(takeNoProof 의 why).
const takeNoVisit = "이 창의 증표 파일에 이 대화의 방문이 없다(이 대화의 띄움 응답을 못 받았다)"

// claimProof 는 일반 선점 요청(claimReq)에 실을 창 식별 · 증표 · 대화 cc 의 방문 순번이다(표시 전용 - 셋 다 있을 때만 싣고, 아니면 모두 영값이라
// 칸이 빠진다).
func (a *App) claimProof(k window.Key, cc string) (win, cred string, visit int64) {
	win, f, why := a.takeProof(k)
	if visit = f.visitOf(cc); why != "" || visit == 0 {
		return "", "", 0
	}
	return win, f.Cred, visit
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

// takeClaim 은 `fd pick <id> --take` 다. 순서: 세션 단서 가드(--cc-session - 순수) → 이 창의 증표 · 방문 목록(호출 시작 때 한 번 - 없으면
// 요청 0) → 아웃박스 비우기 · 세션 → 그 대화의 방문 순번(없으면 요청 0) → 넘겨받기 → 응답이 요청한 항목을 다뤘나 대조.
func (a *App) takeClaim(ctx context.Context, pa pickArgs, out io.Writer) int {
	project, item := a.TargetProject(pa.project), pa.ids[0]
	if _, why := a.sessionAxis(pa.session, "fd pick"); why != "" {
		fmt.Fprintln(out, "넘겨받지 못했다: "+why)
		return 1
	}
	win, f, why := a.takeProof(a.harnessWindow())
	if why != "" {
		reason, guidance := judge.TakeNoProof(why, project, item)
		fmt.Fprintln(out, mcpsrv.RenderRefusal("pick --take", reason, guidance))
		return 1
	}
	a.cli.Flush(ctx)
	sess, err := a.requiredSession(ctx, pa.session, "pick")
	if err != nil {
		fmt.Fprintln(out, FailureLine("넘겨받지 못했다", err, nil))
		return 1
	}
	visit := f.visitOf(sess.CC)
	if visit == 0 {
		reason, guidance := judge.TakeNoProof(takeNoVisit, project, item)
		fmt.Fprintln(out, mcpsrv.RenderRefusal("pick --take", reason, guidance))
		return 1
	}
	a.cli.Session = sess.ID
	res, err := a.sendTake(ctx, takeReq{Item: item, Project: project, SessionID: sess.ID, SessionCC: sess.CC, Window: win, WindowCred: f.Cred,
		Visit: visit})
	if err != nil {
		fmt.Fprintln(out, FailureLine("넘겨받지 못했다", err, nil))
		return 1
	}
	return a.pickResultOut(ctx, out, res.Body, pa.ids, "넘겨받기", nil)
}
