package main

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/service"
	"github.com/kweiza/flightdeck/internal/window"
)

// 대화의 끝 보고(POST /api/v1/conversations/ended)의 클라이언트 몫 - 이 창의 방문이 끝났다는 관측을 서버에 한 번 알린다(DESIGN 「끝은
// 표시다」). 표시 · 계측 전용이다: 선점 · 카드 · 넘겨받기 자격을 바꾸지 않는다.
//
// ★ 아웃박스에 안 넣는다. 늦게 재생된 끝 보고는 원장이 그 방문의 표지(stale)로 적을 뿐 표시에 안 쓰여 쌓아 둘 값이 없고, 결과 모름 ·
//   미도달은 그대로 끝이다.
// ★ 기기 토큰이고 이 창의 증표 파일(이 서버가 발급)이 있을 때만 보낸다 - 증표가 없는 창은 서버가 증명할 수 없다(보내 봐야 404). 그 대화의
//   방문이 파일에 없으면 방문 번호 없이 보낸다(원장은 표지 없이 계측만).
// ★ 증표 원값은 이 요청 본문에만 싣는다(로그 · 오류 글에 안 남는다 - 서버 기준 URL 밖 리다이렉트도 안 따라간다, Client.open).
// ★ 라우트 없음(옛 서버)과 conversation_unknown(서버가 그 창 · 방문을 증명 못 함)을 로그에서 가른다.

// conversationEndedPath 는 끝 보고의 경로다.
const conversationEndedPath = "/api/v1/conversations/ended"

// convEndBudget 은 끝 보고 한 번의 하위 기한의 상한이다. SessionEnd 훅의 기한을 표시 · 계측 전용 호출이 다 먹지 않게 짧게 둔다 - 못 닿으면
// 그대로 끝이다(아웃박스에 안 넣는다). sessionEndHookTimeout 은 hooks.json 의 SessionEnd 훅 기한이고(시험이 그 파일과 맞댄다),
// sessionEndTail 은 그 안에서 보고 뒤 프로세스가 끝나는 몫으로 남겨 두는 시간이다.
const (
	convEndBudget         = 1500 * time.Millisecond
	sessionEndHookTimeout = 5 * time.Second
	sessionEndTail        = 500 * time.Millisecond
)

// convEndBudgetAt 은 SessionEnd 훅이 elapsed 만큼 돈 뒤(/clear 카드 닫기가 먹은 몫) 끝 보고의 기한이다: convEndBudget 과 훅의 남은 몫 가운데
// 짧은 것, 남은 몫이 없으면 0(보내지 않는다 - 훅 기한을 넘겨 프로세스가 잘리는 대신). 순수 함수다.
func convEndBudgetAt(elapsed time.Duration) time.Duration {
	return budgetLeft(convEndBudget, sessionEndHookTimeout-sessionEndTail, elapsed)
}

// convEndReq 는 끝 보고 본문이다(api 의 conversationEndedRequest 와 같은 칸).
type convEndReq struct {
	SessionCC  string `json:"session_cc"`
	Window     string `json:"window"`
	WindowCred string `json:"window_cred"`
	Visit      int64  `json:"visit,omitempty"`
	How        string `json:"how"`
	Reason     string `json:"reason,omitempty"`
}

// endReason 은 종료 사유를 원장의 칸(64바이트 · 제어 문자 없음)에 맞춘다. 맞출 수 없으면 빈 글(사유 없음)이다. 순수 함수다.
func endReason(raw string) string {
	if r := strings.TrimSpace(raw); judge.EndReasonOK(r) {
		return r
	}
	return ""
}

// reportConversationEnd 는 좌표 k 의 창에서 대화 cc 의 방문이 how 갈래(사유 reason)로 끝났다고 기한 budget 안에 한 번 알린다(0 이하면 안
// 보낸다). 결과는 로그뿐이다(Debug · 실패는 Info) - 끝 보고는 훅을 막지 않는다. 보냈으면 sent 가 참이다.
func (a *App) reportConversationEnd(ctx context.Context, k window.Key, cc, how, reason string, budget time.Duration) (sent bool) {
	if budget <= 0 {
		a.log.Debug("끝 보고: 훅의 남은 기한이 없어 안 보낸다", "how", how)
		return false
	}
	if !ccShape.MatchString(cc) || !isDeviceToken(a.cli.Token) {
		a.log.Debug("끝 보고: 대화 id 꼴이 아니거나 기기 토큰이 아니라 안 보낸다", "how", how)
		return false
	}
	win, f := a.windowProofFile(k)
	if win == "" || f.Cred == "" {
		a.log.Debug("끝 보고: 이 창의 증표가 없어 안 보낸다", "how", how)
		return false
	}
	req := convEndReq{SessionCC: cc, Window: win, WindowCred: f.Cred, Visit: f.visitOf(cc), How: how, Reason: endReason(reason)}
	ctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	_, _, err := a.cli.do(ctx, http.MethodPost, conversationEndedPath, req, FreshKey(a.cli.Session))
	var ae *APIError
	switch {
	case err == nil:
		a.log.Debug("끝 보고를 보냈다", "how", how, "visit", req.Visit)
	case errors.As(err, &ae) && OldServerStatus(ae):
		a.log.Debug("끝 보고: 서버에 그 경로가 없다(옛 판) - 보내지 않은 것과 같다", "how", how, "shape", "no_route")
	case errors.As(err, &ae) && ae.Code == service.CodeConversationUnknown:
		a.log.Debug("끝 보고: 서버가 이 창 · 방문을 증명하지 못했다", "how", how, "code", ae.Code)
	default:
		a.log.Info("끝 보고 실패(아웃박스에 안 넣는다)", "how", how, "error", clip(err.Error(), 200))
	}
	return true
}
