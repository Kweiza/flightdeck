package main

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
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

// convEndReqOf 는 창 식별 win · 그 창의 증표 파일 f 로 대화 cc 의 방문이 how 갈래(사유 reason)로 끝났다는 보고 본문이다. 방문 번호는 그
// 파일에 적힌 그 대화의 마지막 방문이다(없으면 0 - 원장은 표지 없이 계측만). 종료 훅과 fd agent 가 이 하나로 짓는다. 순수 함수다.
func convEndReqOf(win string, f wcredFile, cc, how, reason string) convEndReq {
	return convEndReq{SessionCC: cc, Window: win, WindowCred: f.Cred, Visit: f.visitOf(cc), How: how, Reason: endReason(reason)}
}

// convEndOutcome 은 끝 보고 한 번의 결과 갈래다(convEndOutcomeOf).
type convEndOutcome int

const (
	convEndSent     convEndOutcome = iota // 서버가 받았다(표지 · 계측 - 되풀이 포함)
	convEndNoRoute                        // 서버에 그 경로가 없다(옛 판) - 보내지 않은 것과 같다
	convEndUnproven                       // 서버가 이 기기에서 그 창 · 방문을 증명하지 못했다(404 conversation_unknown)
	convEndRefused                        // 그 밖의 확정 거절(받은 4xx - 같은 본문을 다시 보내도 같다)
	convEndUnsure                         // 못 닿음 · 결과 모름 · 5xx · 429 - 같은 본문을 다시 보낼 수 있다
)

// convEndResultOf 는 끝 보고 요청의 응답 본문 raw · 오류 err 를 결과 갈래와 「fd 서버의 상태를 받았나」로 가른다. 종료 훅과 fd agent 가 이
// 하나로 가른다. 순수 함수다.
//   - 받음: 오류 없음 + 본문이 끝 보고 결과(convEndAccepted). 오류 없는 200 이라도 본문이 그 꼴이 아니면(같은 출처의 로그인 화면 · 프록시
//     대체 페이지의 HTML · 빈 본문 · {}) 받음이 아니다 - 결과 모름이고 닿지 않은 것으로 친다(fd 서버의 응답이라는 증거가 없다).
//   - 받은 4xx 는 확정(429 · 408 만 다시 보낼 수 있다)이고, 5xx 는 결과 모름이다(닿음).
//   - 못 닿음 · 결과 모름(ErrOutcomeUnknown) · 게이트웨이 상태(UpstreamError)는 결과 모름이고 닿지 않음이다 - 같은 훑기의 다른 창도 그 서버에
//     못 닿을 것이다.
func convEndResultOf(raw []byte, err error) (o convEndOutcome, reached bool) {
	var ae *APIError
	switch {
	case err == nil && convEndAccepted(raw):
		return convEndSent, true
	case err == nil:
		return convEndUnsure, false
	case !errors.As(err, &ae):
		return convEndUnsure, false
	case OldServerStatus(ae):
		return convEndNoRoute, true
	case ae.Code == service.CodeConversationUnknown:
		return convEndUnproven, true
	case ae.Status >= 400 && ae.Status < 500 && ae.Status != http.StatusTooManyRequests && ae.Status != http.StatusRequestTimeout:
		return convEndRefused, true
	}
	return convEndUnsure, true
}

// convEndAccepted 는 끝 보고에 성공 상태로 온 본문 raw 가 원장이 그 보고를 받은 결과인가다: 끝 보고 결과(service.ConversationEndResult)
// 꼴이고 marked · duplicate · no_visit 가운데 하나가 참이다(원장이 받은 결과는 늘 그 셋 가운데 하나다 - store.Tx.ReportEnd). 순수 함수다.
func convEndAccepted(raw []byte) bool {
	var r service.ConversationEndResult
	if json.Unmarshal(raw, &r) != nil {
		return false
	}
	return r.Marked || r.Duplicate || r.NoVisit
}

// logConvEnd 는 끝 보고 한 번의 결과 o(오류 err)를 로그 log 에 한 줄로 남긴다 - 받음 · 옛 서버 · 증명 못 함은 Debug, 그 밖은 Info 다. 증표는
// 싣지 않는다. 종료 훅과 fd agent 가 같은 줄을 낸다.
func logConvEnd(log *slog.Logger, o convEndOutcome, err error, req convEndReq) {
	switch o {
	case convEndSent:
		log.Debug("끝 보고를 보냈다", "how", req.How, "visit", req.Visit)
	case convEndNoRoute:
		log.Debug("끝 보고: 서버에 그 경로가 없다(옛 판) - 보내지 않은 것과 같다", "how", req.How, "shape", "no_route")
	case convEndUnproven:
		log.Debug("끝 보고: 서버가 이 창 · 방문을 증명하지 못했다", "how", req.How, "code", service.CodeConversationUnknown)
	default:
		why := "응답이 끝 보고 결과가 아니다(로그인 화면 · 프록시 대체 페이지 따위)"
		if err != nil {
			why = clip(err.Error(), 200)
		}
		log.Info("끝 보고 실패(아웃박스에 안 넣는다)", "how", req.How, "error", why)
	}
}

// conversationEndReq 는 좌표 k 의 창에서 대화 cc 의 방문이 how 갈래(사유 reason)로 끝났다는 보고 본문이다 - 증표 파일을 지금 한 번 읽어
// 방문 번호를 정한다. 종료 훅은 이것을 훅을 시작할 때(종료 사건 시점) 부르고, 보내기만 뒤로 미룬다(sendConversationEnd): 보낼 때 파일을
// 다시 읽으면 그 사이 같은 창이 A → B → A 로 돌아온 뒤의 새 A 방문 번호가 실려, 살아 있는 방문을 끝으로 적는다. 그 대화의 방문이 그때
// 파일에 없으면 방문 번호 없이 짓는다(원장은 표지 없이 계측만). 대화 id 꼴이 아니거나 · 기기 토큰이 아니거나 · 이 창의 증표가 없으면 ok 가
// 거짓이다(보내지 않는다).
func (a *App) conversationEndReq(k window.Key, cc, how, reason string) (req convEndReq, ok bool) {
	if !ccShape.MatchString(cc) || !isDeviceToken(a.cli.Token) {
		a.log.Debug("끝 보고: 대화 id 꼴이 아니거나 기기 토큰이 아니라 안 보낸다", "how", how)
		return convEndReq{}, false
	}
	win, f := a.windowProofFile(k)
	if win == "" || f.Cred == "" {
		a.log.Debug("끝 보고: 이 창의 증표가 없어 안 보낸다", "how", how)
		return convEndReq{}, false
	}
	return convEndReqOf(win, f, cc, how, reason), true
}

// sendConversationEnd 는 끝 보고 req 를 기한 budget 안에 한 번 보낸다(0 이하면 안 보낸다). 결과는 로그뿐이다(Debug · 실패는 Info) - 끝 보고는
// 훅을 막지 않는다. 결과 갈래는 fd agent 와 같은 convEndResultOf 다. 보냈으면 sent 가 참이다.
func (a *App) sendConversationEnd(ctx context.Context, req convEndReq, budget time.Duration) (sent bool) {
	if budget <= 0 {
		a.log.Debug("끝 보고: 훅의 남은 기한이 없어 안 보낸다", "how", req.How)
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	raw, _, err := a.cli.do(ctx, http.MethodPost, conversationEndedPath, req, FreshKey(a.cli.Session))
	o, _ := convEndResultOf(raw, err)
	logConvEnd(a.log, o, err, req)
	return true
}

// reportConversationEnd 는 좌표 k 의 창에서 대화 cc 의 방문이 how 갈래로 끝났다고 지금 짓고 기한 budget 안에 한 번 알린다
// (conversationEndReq + sendConversationEnd). 보냈으면 sent 가 참이다.
func (a *App) reportConversationEnd(ctx context.Context, k window.Key, cc, how, reason string, budget time.Duration) (sent bool) {
	if budget <= 0 {
		a.log.Debug("끝 보고: 훅의 남은 기한이 없어 안 보낸다", "how", how)
		return false
	}
	req, ok := a.conversationEndReq(k, cc, how, reason)
	return ok && a.sendConversationEnd(ctx, req, budget)
}
