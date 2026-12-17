package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptrace"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/kweiza/flightdeck/internal/api"
	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/blob"
	"github.com/kweiza/flightdeck/internal/buildinfo"
	"github.com/kweiza/flightdeck/internal/mcpsrv"
	"github.com/kweiza/flightdeck/internal/model"
)

// REST 클라이언트 — **모든 서브명령이 이것만 쓴다.**
//
// 클라이언트가 서비스 계층을 직접 부르면 다른 머신에서 같은 바이너리가 못 돈다.
// 그래서 여기가 유일한 통로이고, 열화(L1)도 전부 이 한 자리에서 일어난다.

// DefaultURL 은 서버 주소의 기본값이다.
const DefaultURL = "http://127.0.0.1:7420"

// APIError 는 서버가 상태코드로 거절한 것이다. **미도달과 다른 축이다.**
//
// 서버의 오류 본문(code·message·guidance·request_id)을 해석해 나른다 —
// request_id 가 없으면 사용자 신고와 서버 로그를 이을 열쇠가 사라지고,
// guidance 가 없으면 호출자가 무엇을 고쳐야 하는지 모른 채 같은 호출을 반복한다.
type APIError struct {
	Status    int
	Path      string
	Code      string
	Message   string
	Guidance  string
	RequestID string
	Raw       string
}

// ErrOutcomeUnknown 은 요청이 서버 쪽으로 **나간 뒤** 응답을 잃었다는 표식이다(요청 머리를 쓴 뒤의 전송 실패 · 성공 상태의 본문
// 읽기 실패 · fd 오류 꼴이 아닌 게이트웨이 상태). 서버가 이미 반영했을 수 있다 - 보내기 전 실패(연결 거절 · 이름 풀기 실패)와
// 다르고, 상태를 받은 거절(4xx · fd 오류 꼴의 502 · 503 · 504)과도 다르다(client.do).
//
// ★ ErrUnreachable 이기도 하다(errors.Is) - 미도달 처방(JudgeOffline 의 아웃박스 · 캐시 · 버림)은 그대로 탄다. 거절 갈래만
// 「안 됐다」 대신 「결과 모름」을 낸다(Client.Write · OutcomeUnknownReason).
var ErrOutcomeUnknown error = outcomeUnknown{}

type outcomeUnknown struct{}

func (outcomeUnknown) Error() string {
	return "결과 모름(요청은 나갔는데 응답을 잃었다)"
}
func (outcomeUnknown) Is(target error) bool { return target == ErrUnreachable }

// OutcomeUnknownError 는 거절 처방 동사의 쓰기가 나간 뒤 응답을 잃은 것이다(Client.Write). 글은 동사와 사유(OutcomeUnknownReason)
// 그대로이고, ErrOutcomeUnknown(그래서 ErrUnreachable)으로 풀린다.
type OutcomeUnknownError struct{ Cmd, Reason string }

func (e *OutcomeUnknownError) Error() string { return e.Cmd + ": " + e.Reason }
func (e *OutcomeUnknownError) Unwrap() error { return ErrOutcomeUnknown }

// FailureLine 은 쓰기 실패 한 줄이다. 순수 함수다. 결과 모름이면 head(「선점하지 못했다」 류)를 붙이지 않는다 - 요청은 나갔고
// 서버가 이미 반영했을 수 있어 「못 했다」가 거짓일 수 있다. Client.Write 의 결과 모름(OutcomeUnknownError)은 결과 모름 줄
// (mcpsrv.OutcomeUnknownLine - MCP 와 같은 글) 하나, 쓰기 길 밖(do 를 바로 부른 쓰기)의 결과 모름은 그 오류 글 하나다. 그 밖은
// 「head: 상세」이고, 상세는 detail 이 있으면 그것이 편 글, 없으면 오류 글이다.
func FailureLine(head string, err error, detail func(error) string) string {
	var ou *OutcomeUnknownError
	switch {
	case errors.As(err, &ou):
		return mcpsrv.OutcomeUnknownLine(ou.Cmd, ou.Reason)
	case errors.Is(err, ErrOutcomeUnknown):
		return err.Error()
	}
	if detail != nil {
		return head + ": " + detail(err)
	}
	return head + ": " + err.Error()
}

// UpstreamError 는 서버 · 그 앞단이 미도달로 읽히는 상태(Unreachable - 502 · 503 · 504)를 돌려준 것이다. ErrUnreachable 로
// 풀린다(아웃박스 · 캐시 판정이 그대로 탄다). 상태를 값으로 두어, 서버 글을 실을 수 없는 자리(초대를 실은 요청,
// deviceCodeFailure)도 상태는 보인다.
//
// 결과는 본문 꼴로 가른다(upstreamError): fd 오류 꼴(code 있음)이면 fd 서버가 쓰기 전에 낸 거절(auth_unavailable ·
// idempotency_unavailable 류)이라 확정이고, 아니면(게이트웨이 HTML · 빈 본문 · 끊긴 본문) 상류가 처리한 뒤 응답만 잃었는지 가를 수
// 없어 결과 모름(ErrOutcomeUnknown)이다.
type UpstreamError struct {
	Status int
	Code   string // fd 오류 꼴 본문의 code - 비면 fd 서버의 거절인지 모른다
	Body   string // 가린 본문의 앞부분
}

// upstreamError 는 502 · 503 · 504 응답(본문은 가린 것)을 UpstreamError 로 옮긴다. 본문이 끊겼으면(읽기 실패) 해석이 실패해 결과
// 모름으로 남는다.
func upstreamError(status int, raw []byte) *UpstreamError {
	e := &UpstreamError{Status: status, Body: clip(string(raw), 300)}
	var body errBody
	if json.Unmarshal(raw, &body) == nil {
		e.Code = body.Error.Code
	}
	return e
}

func (e *UpstreamError) Error() string {
	return fmt.Sprintf("%v: 상태 %d: %s", ErrUnreachable, e.Status, e.Body)
}

func (e *UpstreamError) Unwrap() error {
	if e.Code != "" {
		return ErrUnreachable
	}
	return ErrOutcomeUnknown
}

func (e *APIError) Error() string {
	msg := e.Message
	if msg == "" {
		msg = clip(e.Raw, 400)
	}
	s := fmt.Sprintf("서버가 %d 로 거절했다: %s", e.Status, msg)
	if e.Guidance != "" {
		s += "\n" + e.Guidance
	}
	if e.RequestID != "" {
		s += fmt.Sprintf("\n(request_id=%s · 서버 로그의 같은 값이 원인 전문이다)", clip(e.RequestID, 64))
	}
	return s
}

// parseAPIError 는 오류 본문을 해석한다. 해석에 실패해도 **원문을 버리지 않는다** —
// 형식이 바뀐 날 응답이 통째로 사라지면 원인을 볼 자리가 없다.
func parseAPIError(status int, path string, raw []byte) *APIError {
	e := &APIError{Status: status, Path: path, Raw: string(raw)}
	var body errBody
	if err := json.Unmarshal(raw, &body); err == nil {
		// 풀어 낸 글도 다시 가린다 - JSON 이스케이프(`fdi\u005f…`)로 적힌 접두는 원문을 훑는 do 의 가림에 안 걸리고 여기서 원값이 된다.
		e.Code, e.Message = body.Error.Code, auth.RedactTokens(body.Error.Message)
		e.Guidance, e.RequestID = auth.RedactTokens(body.Error.Guidance), body.Error.RequestID
	}
	return e
}

// Client 는 서버 하나에 붙는 클라이언트다.
//
// ★ **축이 둘이고, 둘은 성질이 다르다. 뭉개면 틀린 처방이 나온다.**
//
// 이 주석은 오래 "호출자가 전부 순차라 안전하다"고 적어 뒀는데, 그 문장은
// **한 프로세스 안에서만** 참이었다. 파일로 공유되는 상태는 프로세스를 가로질러 다툰다.
//
// ── 프로세스 **내부** 축 — 오늘 안전하다
//
//	Session(아래 필드). mcpBackend 가 호출마다 갈아 쓰지만, `fd mcp` 는 한 프로세스가
//	한 세션이라 매번 같은 값이 들어간다. mcpsrv.Serve 의 프레임 루프도 순차다.
//	그 순차성을 TestServeNeverOverlapsBackend 가 붙들고 있다 — 프레임 루프를 병렬로
//	바꾸는 커밋은 거기서 빨강을 보고, 그때 이 필드를 인자로 내려야 한다.
//
// ── 프로세스 **간** 축 — 대부분 잠금으로 닫았다(outbox_lock.go). 남은 자리는 아래에 적는다
//
//	아웃박스 자리는 채널과 무관하게 머신당 하나로 일부러 고정돼 있다(설계 §7).
//	그래서 세션마다 뜨는 `fd mcp`, 세션 시작마다 뜨는 훅, 사람이 치는 셸 명령이
//	**같은 파일**을 다툰다. 재현으로 확인된 피해 셋:
//
//	 1. Outbox.Append 의 List→검사→쓰기 (outbox.go)
//	 2. Outbox.Replay 의 List→send→되쓰기 — **가장 무겁다.** 스냅숏을 되쓰면 그 사이
//	    들어온 판단이 격리에도 안 남고 삭제된다(실측 33/300). 이 항목이 처음 지목한
//	    셋에는 이것이 없었다.
//	 3. Cache.Put 의 tmp 경로 (cache.go)
//
//	★ **프로세스 내 sync.Mutex 로는 이 셋을 하나도 못 막는다.** 다른 fd 프로세스는
//	그 뮤텍스가 있는 줄도 모른다. 그리고 **잠금만 넣고 되쓰기를 병합으로 안 바꾸면
//	오히려 나빠진다**(실측: 유실 50/300 → 279/300). 잠금이 순서를 결정적으로 만들어
//	낡은 스냅숏이 거의 항상 이기기 때문이다.
//
//	★ **닫히지 않은 자리 둘을 명시한다** — "프로세스 간 축을 닫았다"로 읽히면 안 된다.
//	둘 다 **여전히 열려 있다.** 그 뒤로 바뀐 것은 각각에 대해 우리가 아는 것이다.
//	 · quarantine 의 rejected.jsonl O_APPEND 는 잠금 밖이다. 겹치면 같은 줄이 두 번
//	   들어간다(실측 199/200 — 다만 main 도 198/200 이라 이 커밋의 회귀는 아니다).
//	   추가 전용이라 **유실이 아니라 중복**이고, 피해는 doctor 집계가 부푸는 정도다.
//	   ★ 이 자리를 **잠금으로 닫으려 하지 마라 — 재현이 그 처방을 반증했다**(300라운드
//	   ×6판: 오늘 286~299/300, 잠금 안으로 넣어도 284~296/300 으로 분포가 겹친다).
//	   Replay 의 첫 List·send·JudgeReplayFailure 가 전부 잠금 밖이라 "쓰겠다"는 결정이
//	   두 번 내려지고, 그 뒤에 무엇을 잠가도 append 는 두 번 난다 — 직렬화는 순서를
//	   정하지 개수를 안 바꾼다. 세는 쪽을 고쳤다(TallyRejected — doctor 가 줄 수와 고유
//	   판단 수를 갈라 낸다). 개수를 실제로 닫으려면 rejected 를 키당 파일 + O_CREATE|O_EXCL
//	   로 바꿔 중복 판정을 커널의 원자 연산으로 만들어야 한다(후속).
//	 · 잠금을 예산 안에 못 잡으면 무잠금 병합으로 떨어진다(fail-open). 큐가 깊고 세션이
//	   몰리면 실제로 일어난다 — 수치는 outbox_lock.go 의 queueLockBudget 주석에 있다.
//	   ★ **이제 그 횟수를 물을 자리가 있다** — failopen.jsonl 에 남고 fd doctor 가 낸다.
//	   전에는 o.warn 이 stderr 로만 갔고 doctor 는 파일만 읽어서, 이 한계가 얼마나
//	   밟히는지를 아무도 못 봤다. 다만 NFS 처럼 flock 이 조용히 안 걸리는 자리는 "잡았다"로
//	   나오므로 그 계수기에 **원리적으로 안 잡힌다**(doctor 가 같은 자리에서 그 사각을 찍는다).
//
// ★ -race 는 이 축을 **원리적으로 못 본다.** 이유가 옛 주석과 다르다 — "동시 진입이
// 없어서"가 아니라, 동시 진입이 **있는데도** 공유 상태가 Go 메모리가 아니라 파일이라서다.
// 다섯 축을 재현하는 내내 DATA RACE 는 0건이었다. 이 축의 관문은 -race 가 아니라
// **큐 내용에 대한 바이트 단정**이다(outbox_concurrency_test.go).
type Client struct {
	URL   string
	Token string
	// DeviceLogin 은 Token 이 기기 로그인으로 받아 토큰 파일에 저장된 기기 토큰인가다(Credential - 평문 동의한 주소로는 참일 때만 싣는다).
	// Token 과 함께만 바꾼다(newServerClient · clientFor · withoutCredentials).
	DeviceLogin bool
	// AllowInsecureHTTP 는 비루프백 평문 http 로도 토큰을 싣는 옛 탈출구다(FD_INSECURE_HTTP=1 - 모든 주소 · 범위 판정 없음). 기본은 거절이다.
	AllowInsecureHTTP bool
	// PlaintextConsent 는 이 클라이언트의 주소(URL)에 대한 이 기기의 평문 동의다(PlaintextKey 꼴 - 비면 없다). URL 을 글자 그대로 덮을
	// 때만 원격 평문 http 로 보낸다(CredentialTransportRefusal). 전송(HTTP)은 같은 동의로 지었다(plaintextRoute) - 둘을 따로
	// 바꾸지 않는다(clientFor 가 함께 짓는다).
	PlaintextConsent string
	// consentWatch 는 PlaintextConsent 가 설정 파일에서 읽은 동의일 때 보낼 때마다 철회를 다시 재는 자리다(liveConsent). nil 이면 다시 재지
	// 않는다 - 이 실행에서 사람이 방금 한 허락(아직 파일에 없다)이거나 시험이 손으로 지은 클라이언트다.
	consentWatch *consentWatch
	HTTP         *http.Client
	Cache        *Cache
	Outbox       *Outbox
	// Legacy 는 아웃박스가 채널마다 갈려 있던 시절의 큐다. **옮기지 않는다** —
	// 재생이 제자리에서 돌려 전송으로 비우고, 마지막 줄까지 나가면 keep() 이 파일을 지운다.
	// (os.Rename 청구로 고정 자리에 흡수하려던 앞선 설계는 반증됐다 — 스펙 §4.)
	Legacy []*Outbox
	Log    *slog.Logger
	Now    func() time.Time

	// Endpoint 는 URL·Token 을 **어디서 읽었는지**다. 값은 위 두 필드가 들고 있고
	// 여기 있는 것은 그 출처와 경고다 — 값이 예상과 다를 때 "왜 저 주소인가"에 답할 자리다.
	Endpoint Endpoint

	// Session 은 멱등 키의 앞 절반이다. 없을 수 있다(세션 열기 전).
	//
	// ★ **공유 가변 상태다.** 실측(이 커밋 시점): 쓰는 자리 21(app.go 2 · cmds.go 9 ·
	// hook.go 3 · mcpbackend.go 7), 읽는 자리 5(client.go 의 KeyFor 둘 · app.go 셋).
	// 그중 mcpbackend.go 의 일곱(Pick 둘 · Note · AddItem · Finish · land · label)은
	// **호출마다** 갈아 쓴다. 옛 주석은 "읽는 자리는 KeyFor 하나뿐 · mcpbackend 의 넷"이라
	// 적었는데 둘 다 낡았었다 — 세는 문장은 늘 낡으므로 고칠 때 함께 다시 세라.
	//
	// ★ 이번에 늘어난 둘(cmds.go 의 `fd label`, mcpbackend.go 의 `SetLabels`)은
	// 항목 꼬리표 표면(2026-08-12)이 더한 것이다(실측: e11f6ce 전후 cmds.go 8→9,
	// 9d59276 전후 mcpbackend.go 6→7). 그 직전 값 17(cmds.go 6 · mcpbackend.go 6)은
	// 이 표면이 생기기 전부터 이미 낡아 있었다 — 그때도 cmds.go 실측은 6이 아니라
	// 8이었다(move·after/cut 등 이 표면과 무관한 명령들 때문에). 그 몫은 이 표면의
	// 책임이 아니라서 안 건드린다.
	//
	// 쓰기와 읽기 사이에 잠금이 없으므로 겹치면 그 자리에서 깨진다 —
	// 문자열은 (ptr,len) 둘이라 찢긴 값이 나올 수 있고, 그 값이 곧 멱등 키다.
	//
	// `fd mcp` 안에서는 한 프로세스가 한 세션이라(mcpsrv 의 ensureSession 이 한 번만 연다)
	// 갈아 쓰는 값이 매번 **같다** — 세션이 서로 섞이는 사고는 원리적으로 안 난다.
	// 그것이 이 자리를 지금 고치지 않기로 한 이유다. 다만 찢김은 그와 별개로 남는다.
	Session string

	// attach 는 첨부 바꾸기 자리다(App.wireAttach 가 꽂는다 - nil 이면 바꾸지 않는다). attachLimits 는 서버 종류 상한의 기억이다(한 번 묻는다).
	attach       *attachWiring
	attachLimits *blob.Limits
	// sendHeld 는 첨부 보류를 이번 재생에서 풀 아웃박스 줄 하나의 키다(fd attach --send-held).
	sendHeld string
	// observe 는 요청 전 동기 관측 자리다(App.wireClient 가 꽂는다 - nil 이면 없다). Write 맨 앞에서 부른다 - 아웃박스 재생(Flush)은 Write 를
	// 안 지나므로 관측하지 않는다.
	observe func(ctx context.Context, cmd, path string, body any)
	// lastWrite 는 이 클라이언트의 마지막 쓰기 결과다(Write 가 끝날 때 적는다). 작업자 닫기 훅이 CLI 동사를 프로세스 안에서 부른 뒤 그 쓰기의
	// 결과(뗀 꼬리표 · 확정 거절인가)를 출력 글이 아니라 값으로 읽는 자리다(fdCallW). 다른 소비자는 없다. Session 과 같이 순차 사용 전제다
	// (Client 는 값으로 복사되므로 잠금 · 원자 값을 두지 않는다).
	lastWrite *writeRecord
	// lastSent 는 이 쓰기가 전송에 실은 바이트다(첨부 바꾸기 뒤 - 서버에 간 그대로). 보내기 전에 멈췄으면 nil 이다.
	lastSent []byte
}

// newClient 는 클라이언트를 조립한다.
//
// ★ 주소·토큰의 우선순위는 **한 자리에서** 정한다(ResolveEndpoint). 여기서 다시 풀면
// CLI·훅·MCP 가 각자 다른 규칙을 갖게 되고, 이 레포는 "같은 판정을 두 자리에 두면
// 한쪽만 고칠 때 조용히 어긋난다"를 세 번 겪었다.
func newClient(sd StateDir, get func(string) (string, bool), home string, log *slog.Logger) *Client {
	return newClientFor(sd, get, home, "", "", log)
}

// newClientFor 는 저장소(git 공통 디렉토리 commonDir - 비면 묶기 없음)의 프로젝트 키 project 요청을 실을 클라이언트다. 서버 고르기는
// ResolveEndpointFor 다.
func newClientFor(sd StateDir, get func(string) (string, bool), home, commonDir, project string, log *slog.Logger) *Client {
	return newClientAt(sd, get, home, ResolveEndpointFor(get, home, commonDir, project), log)
}

// newClientAt 은 이미 정한 좌표 ep 로 클라이언트를 짓는다(저장소 묶기로 고른 것 - newClientFor, 서버 항목 이름으로 고른 것 -
// `fd project register --server`). 전송 · 거절 · 캐시 · 큐의 조립은 이 한 자리다.
func newClientAt(sd StateDir, get func(string) (string, bool), home string, ep Endpoint, log *slog.Logger) *Client {
	url, token := ep.URL, ep.Token
	timeout := 5 * time.Second
	if v, ok := get("FD_TIMEOUT"); ok {
		if d, err := time.ParseDuration(strings.TrimSpace(v)); err == nil && d > 0 {
			timeout = d
		}
	}
	// ★ 로거를 큐에 물린다. 큐 잠금을 못 잡아 무잠금으로 떨어지는 갈래가 있는데,
	// 그것이 조용하면 "잠금을 넣었다"가 거짓 안심이 된다 — 무잠금 갈래는 오늘과 같은
	// 동작이라 나빠지진 않지만, 얼마나 자주 일어나는지는 보여야 한다.
	ob := newOutbox(get, home).withLogger(log)
	var legacy []*Outbox
	for _, d := range LegacyOutboxDirs(get, home, ob.Dir()) {
		legacy = append(legacy, newOutboxAt(d).withLogger(log))
	}
	insecure, _ := get(InsecureHTTPEnv)
	cfgPath, _ := ConfigPath(get, home)
	c, pinWarn := newServerClient(url, Credential{Token: token, DeviceLogin: ep.DeviceLogin}, ep.PlaintextConsent.URL, ep.PinCert, cfgPath, strings.TrimSpace(insecure) == "1", timeout, log)
	if pinWarn != "" {
		ep.Warn = strings.TrimSpace(ep.Warn + " " + pinWarn)
	}
	if ep.Refuse != "" {
		// 저장소 묶기가 깨졌거나 이 저장소가 미등록 표지를 달았다(ResolveEndpointFor) - 아무 서버에도 안 보낸다. 미도달이 아니라 전송 거절이라 쓰기는 거절로 끝나고
		// 아웃박스 재생은 횟수를 안 먹고 남긴다(JudgeReplayFailure). 묶기를 고치면 다음 실행이 보낸다.
		c.HTTP.Transport = refusingTransport{reason: ep.Refuse}
		ep.Warn = joinWarn(ep.Warn, ep.Refuse)
	}
	c.Endpoint = ep // 출처를 들고 있는다 - fd doctor · fd setup 이 '왜 저 주소인가'를 찍는다
	c.Cache, c.Outbox, c.Legacy = newCache(sd).withLogger(log), ob, legacy
	return c
}

// newServerClient 는 서버 하나로 자격증명을 싣는 클라이언트의 전송 몫이다: 주소 · 토큰 · 평문 동의(설정 파일 cfgPath 에서 읽은 동의 - 보낼
// 때마다 철회를 다시 잰다, liveConsent) · 고정 인증서 · 기한(0 이면 없음)으로 짓는다. pinWarn 은 고정 인증서를 못 읽은 까닭이다(그때 전송은
// 거절로 지었다).
//
// ★ 일반 CLI(newClientFor)와 fd agent(기기 API · 스트림)가 이 한 자리로 짓는다 - 동의 감시를 한쪽만 빠뜨리면 오래 도는 agent 가 사람이 거둔
// 동의로 평문 요청을 계속 싣는다.
func newServerClient(url string, cred Credential, consent, pinCert, cfgPath string, insecure bool, timeout time.Duration, log *slog.Logger) (*Client, string) {
	hc, pinWarn := newHTTPClient(timeout, pinCert, plaintextRoute(url, consent))
	return &Client{
		URL:               url,
		Token:             cred.Token,
		DeviceLogin:       cred.DeviceLogin,
		AllowInsecureHTTP: insecure,
		PlaintextConsent:  consent,
		consentWatch:      newConsentWatch(cfgPath),
		HTTP:              hc,
		Log:               log,
		Now:               func() time.Time { return time.Now().UTC() },
	}, pinWarn
}

// requestTimeout 은 이 요청이 실제로 갖는 기한이다. 순수 함수다: HTTP 클라이언트 제한 httpTimeout(0 은 없음)과 ctx 기한의 남은 몫 중
// 짧은 것. 둘 다 없으면 0 이다.
func requestTimeout(ctx context.Context, httpTimeout time.Duration, now time.Time) time.Duration {
	d := httpTimeout
	if dl, ok := ctx.Deadline(); ok {
		if left := dl.Sub(now); d <= 0 || left < d {
			d = left
		}
	}
	return d
}

// open 은 요청 하나를 보내고 상태를 받은 응답을 그대로 낸다(본문은 부르는 쪽이 읽고 닫는다). **이 클라이언트의 모든 요청이 지나는
// 전송 한 자리다** - do(CLI · MCP 중계 · 훅)와 fd agent(기기 API · 스트림)가 같이 쓴다. 상태를 못 받은 실패는 셋으로 가른다: 보내기 전
// 거절(TransportRefusal), 머리를 쓰기 전 실패(ErrUnreachable), 머리를 쓴 뒤 응답을 잃음(ErrOutcomeUnknown).
//
// ★ 쓰기(GET · HEAD 밖)에는 늘 원장 발송 표지(model.HeaderRing: ledger)를 싣는다 - 새 fd 바이너리의 쓰기가 낸 알림은 원장이 계획하고
// fd agent 가 울린다. 0.104 부터 서버는 머리가 없어도 ledger 로 보지만, 옛 서버와 섞여도 울리게 늘 싣는다(옛 서버는 모르는 머리를 버린다).
// ★ hdr 은 이 요청에만 더할 머리다(스트림의 Last-Event-ID 등). 자격증명 · 멱등 키 · 표지는 덮지 못한다.
func (c *Client) open(ctx context.Context, method, path string, body any, idem string, hdr http.Header) (*http.Response, error) {
	var rdr io.Reader
	size, ctype := int64(-1), ""
	if body != nil {
		buf, err := json.Marshal(body)
		if err != nil {
			return nil, fmt.Errorf("요청 직렬화 실패: %w", err)
		}
		rdr, size, ctype = bytes.NewReader(buf), int64(len(buf)), "application/json"
		if carriesWindowCred(buf) {
			return c.send(ctx, withinBaseClient(c.HTTP, c.URL), method, path, rdr, size, ctype, idem, hdr)
		}
	}
	return c.send(ctx, c.HTTP, method, path, rdr, size, ctype, idem, hdr)
}

// windowCredField 는 창 증표를 실은 JSON 본문의 바이트 꼴이다(칸 이름 · 따옴표 · 증표 접두). JSON 글 값 안의 따옴표는 늘 이스케이프되므로 이
// 꼴은 실제 window_cred 칸에서만 나온다(남의 글이 같은 글자를 담아도 `\"` 꼴이라 안 맞는다 - 맞아도 더 엄격해질 뿐이다).
var windowCredField = []byte(`"window_cred":"` + string(auth.WindowCred))

// carriesWindowCred 는 요청 본문 buf 가 창 증표를 싣는가다(세션 열기 · 일반 선점 · 넘겨받기). 순수 함수다. 증표를 싣는 요청은 서버 기준 URL
// 밖으로 가는 리다이렉트를 따라가지 않는다(withinBaseClient) - 증표 범위가 기준 URL 이므로 전송도 그 안에서만이다. 본문의 꼴로 가르는
// 까닭: 증표를 싣는 요청 꼴(sessionReq · claimReq · takeReq)마다 부르는 자리에서 따로 고르면 새 자리가 빠질 때 조용히 샌다.
func carriesWindowCred(buf []byte) bool { return bytes.Contains(buf, windowCredField) }

// withinBaseClient 는 hc 에 기준 경로 밖 리다이렉트 거절(checkRedirectWithin - base 의 출처 + 기준 경로)을 **더한** 사본이다. hc 가 이미 건
// 리다이렉트 판정(첨부 · 관측의 전부 거절 refuseRedirect 등)을 먼저 지나야 한다 - 덮으면 더 엄격한 판정이 풀린다. 전송(연결 · 프록시 · TLS
// 고정)은 hc 의 것 그대로 함께 쓴다.
func withinBaseClient(hc *http.Client, base string) *http.Client {
	cp := *hc
	prev, within := hc.CheckRedirect, checkRedirectWithin(base)
	cp.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if prev != nil {
			if err := prev(req, via); err != nil {
				return err
			}
		}
		return within(req, via)
	}
	return &cp
}

// send 는 open 의 전송 몸통이다: 본문 rdr(size 바이트 - 음수면 모름)을 형식 ctype 으로 hc 에 실어 보낸다. 자격증명 · 평문 거절 · 리다이렉트 ·
// 결과 모름 판정이 이 한 자리다 - JSON 요청(open)과 첨부 올리기(attachServer.Put - 기한 없는 hc 사본 · 원 바이트)가 같이 쓴다.
func (c *Client) send(ctx context.Context, hc *http.Client, method, path string, rdr io.Reader, size int64, ctype, idem string,
	hdr http.Header) (*http.Response, error) {
	return c.sendWith(ctx, hc, method, path, rdr, size, ctype, idem, hdr, c.liveConsent)
}

// sendWith 는 send 의 몸통이다. consent 는 평문 동의를 읽는 자리다(send 는 보낼 때마다 다시 재는 liveConsent) - 관측 송신은 그 파일 읽기를
// 본문을 짓기(나이 판정) **전에** 끝내고 읽은 값을 넘긴다(observe_send.go).
func (c *Client) sendWith(ctx context.Context, hc *http.Client, method, path string, rdr io.Reader, size int64, ctype, idem string,
	hdr http.Header, consent func() string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, c.URL+path, rdr)
	if err != nil {
		return nil, fmt.Errorf("요청 생성 실패: %w", err)
	}
	if rdr != nil && size >= 0 {
		req.ContentLength = size
	}
	for k, vs := range hdr {
		for _, v := range vs {
			req.Header.Add(k, v)
		}
	}
	if ctype != "" {
		req.Header.Set("Content-Type", ctype)
	}
	// 보내기 전에 거절한다 - 서버가 평문 요청을 거절해도 이 헤더 · 본문은 이미 망을 건넌 뒤다(CredentialTransportRefusal). 실을 것이
	// 없는 요청은 무자격증명 GET /healthz 하나다(fd doctor 의 첫 조회 - 서버 상태 · 전송 모드만 읽는다). 그 밖은 토큰이 없어도 작업
	// 데이터(경로의 프로젝트 · 항목, 본문의 판단 · 로그인 비밀, 응답의 원장)를 싣는다.
	carries := !(c.Token == "" && method == http.MethodGet && path == healthzPath)
	if why := CredentialTransportRefusal(c.URL, carries, c.credential(), c.AllowInsecureHTTP, consent()); why != "" {
		return nil, &TransportRefusal{Reason: why}
	}
	if c.Token != "" {
		// ★ Bearer 를 실은 요청은 기준 경로 밖 리다이렉트를 따라가지 않는다(withinBaseClient). net/http 는 같은 호스트로 가는 리다이렉트에
		// Authorization 을 그대로 다시 싣는다 - 같은 출처의 다른 기준 경로(앞단 프록시 뒤 다른 서비스)로 토큰이 간다. 토큰은 그 기준 경로에
		// 묶였다(StoredToken.BoundTo).
		req.Header.Set("Authorization", "Bearer "+c.Token)
		hc = withinBaseClient(hc, c.URL)
	}
	if idem != "" {
		req.Header.Set("Idempotency-Key", idem)
	}
	if method != http.MethodGet && method != http.MethodHead {
		req.Header.Set(model.HeaderRing, model.RingLedger)
	}
	if d := requestTimeout(ctx, hc.Timeout, time.Now()); d >= time.Millisecond {
		// 서버가 부가 표시의 하위 기한을 이 기한 안으로 줄인다(세션 열기의 배너 갈래 - api.ClientTimeoutHeader).
		req.Header.Set(api.ClientTimeoutHeader, strconv.FormatInt(d.Milliseconds(), 10))
	}
	// 요청 머리가 한 번이라도 망에 쓰였는가 - 쓰인 뒤의 실패는 「결과 모름」이다(ErrOutcomeUnknown). 전송이 같은 요청을 다른
	// 연결로 다시 보내도(멱등 키가 있는 요청) 한 번 쓰였으면 참으로 남는다.
	var wrote atomic.Bool
	req = req.WithContext(httptrace.WithClientTrace(req.Context(), &httptrace.ClientTrace{WroteHeaders: func() { wrote.Store(true) }}))
	resp, err := hc.Do(req)
	if err != nil {
		// 리다이렉트 거절(checkRedirect)은 *url.Error 에 싸여 오는데 그 꼴은 미도달로 읽힌다(Unreachable). 풀어서 낸다 -
		// 미도달로 접으면 쓰기가 아웃박스에 쌓여 같은 거절만 재생된다.
		// ★ 다이얼 거절(평문 동의 연결의 범위 판정)이 머리를 쓴 뒤에 왔으면 전송 층이 멱등 키 요청을 새 연결로 다시 보내려던 것이다 - 첫
		// 시도는 서버에 닿아 반영됐을 수 있으니 결과 모름이다. 리다이렉트 거절은 서버가 답(3xx)을 낸 뒤라 그 요청을 안 했다는 확정이다.
		var refused *TransportRefusal
		if errors.As(err, &refused) && !(refused.AtDial && wrote.Load()) {
			return nil, refused
		}
		if wrote.Load() {
			return nil, fmt.Errorf("%w: %s: %v", ErrOutcomeUnknown, clip(c.URL+path, 200), err)
		}
		return nil, fmt.Errorf("%w: %s: %v", ErrUnreachable, clip(c.URL+path, 200), err)
	}
	return resp, nil
}

// do 는 요청 하나를 보낸다. 미도달은 ErrUnreachable 로, 상태코드 거절은 APIError 로 가른다.
// do 는 요청 하나를 보낸다. 세 번째 반환값은 **서버가 이 요청을 재생으로 접었는가**다.
//
// ★ 이 값을 버리면 안 된다. 쓰기 중 일부는 **내용 해시**로 멱등 키를 만들므로
// (같은 세션이 같은 본문을 두 번 쓰면 같은 키가 된다) 서버가 첫 응답을 그대로 돌려준다.
// 그 사실을 안 나르면 도구가 "저장했다"고 말하는데 원장에는 아무것도 안 늘어난다 —
// 판단은 파생 불가한 유일한 자산이고 추가 전용이라, 삼켜진 노트는 영영 안 보인다.
// 그리고 판별할 방법이 하나도 없다: 응답 문구도 판단 id 도 첫 호출과 글자 그대로 같다.
func (c *Client) do(ctx context.Context, method, path string, body any, idem string) ([]byte, bool, error) {
	return c.doWith(ctx, method, path, body, idem, nil)
}

// doWith 는 do 에 이 요청에만 더할 머리 hdr 을 실은 것이다(open 의 hdr - 정산 자식의 보낸 대화 머리 api.ReporterCCHeader).
func (c *Client) doWith(ctx context.Context, method, path string, body any, idem string, hdr http.Header) ([]byte, bool, error) {
	raw, replayed, _, err := c.doH(ctx, method, path, body, idem, hdr)
	return raw, replayed, err
}

// doH 는 do 에 응답 머리를 더해 낸다(쓰기의 첨부 참조 결과 머리 - Write). hdr 은 이 요청에만 더할 머리다(없으면 nil).
func (c *Client) doH(ctx context.Context, method, path string, body any, idem string, hdr http.Header) ([]byte, bool, http.Header, error) {
	resp, err := c.open(ctx, method, path, body, idem, hdr)
	if err != nil {
		return nil, false, nil, err
	}
	defer resp.Body.Close()
	raw, rerr := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	// ★ 상태를 받았으면 상태로 판정한다 - 본문 읽기가 끊겨도(rerr) 4xx · 그 밖 5xx 는 서버가 내린 거절이라 확정이다(읽은 만큼의
	// 본문을 싣는다). 502 · 503 · 504 는 본문 꼴로 가른다(upstreamError - 끊긴 본문은 결과 모름). 결과 모름은 성공 상태인데 본문을
	// 잃은 것뿐이다.
	if resp.StatusCode >= 400 {
		// ★ 서버(또는 그 앞의 프록시)가 받은 비밀을 오류 본문에 되비춰도 터미널 · 셸 기록에 원값을 남기지 않는다 - 표준 입력으로 받은
		// 초대 링크가 여기서 새면 `--invite -` 가 소용없다. 서버 글이 오류로 들어오는 자리는 여기 하나라 여기서 한 번 가린다(접두로
		// 알아보는 토큰 전부: 기기 · 세션 · 로그인 코드 · 초대 · 재설정).
		raw = []byte(auth.RedactTokens(string(raw)))
		if Unreachable(nil, resp.StatusCode) {
			return nil, false, nil, upstreamError(resp.StatusCode, raw)
		}
		return nil, false, nil, parseAPIError(resp.StatusCode, path, raw)
	}
	if rerr != nil {
		return nil, false, nil, fmt.Errorf("%w: 응답 본문 읽기 실패: %v", ErrOutcomeUnknown, rerr)
	}
	return raw, resp.Header.Get("Idempotency-Replayed") == "true", resp.Header, nil
}

// Read 는 읽기 요청이다. 성공하면 캐시하고, **미도달이면 캐시를 배너와 함께** 낸다.
//
// fresh=false 인 응답에는 반드시 Banner 가 붙는다 — 침묵하면 낡은 값이 현재 사실인 척한다.
//
// ★ **이 함수는 JudgeOffline 을 한 번도 안 본다.** 성공한 GET 을 조건 없이 캐시하고
// 미도달이면 조건 없이 꺼낸다. 그 무조건성이 이 함수의 계약이고, 그래서
// **어떤 표면을 GET 으로 만들 것인가가 곧 열화 정책의 결정**이다.
//
// ★ 그래서 land 는 세 갈래가 **전부 POST 다**(Write 를 탄다). "지금 내 차례인가"를
// GET 으로 만들면 서버가 죽은 뒤 30분 전의 "네 차례다"가 그대로 나오고, 세션은 레인을
// 안 쥔 채 랜딩을 시작한다. 배타가 깨지는 것이 아니라 **우회된다** — 서버는 내내 옳고
// 아무 로그도 안 남는다. Healthz 가 캐시를 안 타고 c.do 직행인 것과 **같은 판정이다**:
// "서버가 살아 있나"에 캐시로 답하면 그 질문 자체가 무의미해지듯,
// "지금 내 차례인가"에 캐시로 답하면 그 질문 자체가 무의미해진다.
// 레인을 GET 으로 **읽는** 표면은 보드 절이다 — 그것은 "누가 쥐었나"를 보여 주는 화면이지
// "내가 쥐었나"에 답하는 취득 경로가 아니다. 둘을 한 표면으로 합치면 이 구분이 사라진다.
type ReadResult struct {
	Body   []byte
	Fresh  bool
	At     time.Time // 이 값이 관측된 시각(신선하면 지금, 아니면 캐시된 시각)
	Banner string    // 낡았을 때만 채운다
}

// cache 는 이 클라이언트의 지금 자격증명(주소 · 토큰)의 캐시 칸이다(CacheScope). 캐시를 읽고 쓰는 자리는 모두 이것을 거친다 - 주소나 토큰이
// 바뀐 클라이언트(사본 포함)는 앞 자격증명의 칸을 못 읽는다.
func (c *Client) cache() ScopedCache { return c.Cache.For(c.URL, c.Token) }

func (c *Client) Read(ctx context.Context, path string) (ReadResult, error) {
	raw, _, err := c.do(ctx, http.MethodGet, path, nil, "")
	if err == nil {
		now := c.Now()
		if cerr := c.cache().Put(path, raw, now); cerr != nil {
			// 캐시 실패는 이 요청의 실패가 아니다. 다만 삼키지 않는다 —
			// 조용히 버리면 서버가 죽은 날 캐시가 왜 비었는지 아무도 모른다.
			c.Log.Warn("캐시 보관 실패", "route", clip(path, 120), "error", cerr.Error())
		}
		return ReadResult{Body: raw, Fresh: true, At: now}, nil
	}
	if !Unreachable(err, 0) {
		return ReadResult{}, err
	}
	now := c.Now()
	ent, cerr := c.cache().Get(path)
	if cerr != nil {
		c.Log.Error("미도달이고 캐시도 없다",
			"route", clip(path, 120), "error", err.Error(), "reason", cerr.Error())
		return ReadResult{Banner: StaleBanner(now, c.cache().LastContact(), c.URL)},
			fmt.Errorf("%w · 캐시도 없다: %v", err, cerr)
	}
	return ReadResult{
		Body:   ent.Body,
		Fresh:  false,
		At:     ent.At,
		Banner: StaleBanner(now, ent.At, c.URL),
	}, nil
}

// Write 는 쓰기 요청이다. 미도달일 때의 처방은 **JudgeOffline 이 정한다** —
// 이 함수가 직접 판정하면 그 표가 본문에 흩어지고 시험이 사본을 단정하게 된다.
type WriteResult struct {
	Body []byte
	Sent bool
	// Replayed 는 서버가 이 요청을 **재생으로 접었는가**다.
	// 참이면 **새로 만들어진 것이 없다** — 소비자는 반드시 문구를 갈라야 한다.
	// 쓰기 중 일부는 내용 해시로 멱등 키를 만들므로(같은 세션이 같은 본문을 두 번 쓰면 같은 키)
	// 이 축을 삼키면 도구가 "저장했다"고 말하는데 원장은 그대로다.
	Replayed bool
	Mode     OfflineMode
	Reason   string // Sent=false 일 때 무엇을 했고 왜인지. 항상 채운다
	// Attach 는 이 쓰기의 첨부 바꾸기 결과다(바꿀 줄이 없었거나 자동 첨부가 꺼졌으면 nil). 꼬리(CLI · MCP · 닫기 훅)가 이것으로 짓는다.
	Attach *AttachReport
}

// Write 는 쓰기 하나를 보낸다. ★ **첨부 바꾸기의 한 자리다**(스펙 4.6.1): 본문 칸을 가진 요청(attachBodied)은 직렬화 **전에** 그 칸의
// 그림 · 영상 · 파일 줄을 바꾸고(attachPrepare), 바꾼 바이트로 멱등 키 · POST · 아웃박스 적재를 한다. MCP 넷 · CLI · 닫기 훅이 모두
// 이 함수를 지난다.
func (c *Client) Write(ctx context.Context, cmd, path string, body any) (WriteResult, error) {
	return c.WriteScoped(ctx, cmd, path, body, "")
}

// WriteScoped 는 Write 에 멱등 범위 scope 를 더한 것이다: 고정 키 명령(IdempotencyStable)은 같은 본문이라도 scope 가 다르면 다른 키다 -
// 같은 본문을 다른 일(회차)이 다시 보내면 서버가 앞 일의 응답을 재생하지 않고 새로 판정한다. 빈 scope 는 Write 와 같은 키다.
func (c *Client) WriteScoped(ctx context.Context, cmd, path string, body any, scope string) (WriteResult, error) {
	if c.observe != nil {
		c.observe(ctx, cmd, path, body)
	}
	c.lastSent = nil
	body, pw, err := c.attachPrepare(ctx, cmd, path, body)
	if err != nil {
		c.lastWrite = &writeRecord{Cmd: cmd, Err: err}
		return WriteResult{}, err
	}
	// 카드 칸이 있는 쓰기는 전용 경로로만 간다(cardwire.go) - 칸을 모르는 옛 서버에서 404 = 쓰기 0 이다.
	route := cardRoute(path, body)
	res, err := c.post(ctx, cmd, route, body, pw, scope)
	if err != nil && route != path {
		err = c.cardRouteFailure(ctx, err)
	}
	if pw != nil {
		pw.finish(res, err)
		res.Attach = pw.report
	}
	c.lastWrite = &writeRecord{Cmd: cmd, Body: res.Body, Sent: res.Sent, Err: err, Req: c.lastSent}
	return res, err
}

func (c *Client) post(ctx context.Context, cmd, path string, body any, pw *preparedWrite, scope string) (WriteResult, error) {
	buf, err := json.Marshal(body)
	if err != nil {
		return WriteResult{}, fmt.Errorf("요청 직렬화 실패: %w", err)
	}
	var key string
	if pw != nil && pw.raw != nil {
		buf, key = pw.raw, pw.idem // 같은 논리 쓰기의 첫 바꾸기 결과를 그대로(설계 B4)
	} else {
		key = c.keyFor(cmd, path, buf, scope)
	}
	if pw != nil {
		if buf, key, err = pw.commit(buf, key); err != nil {
			return WriteResult{}, err
		}
	}

	c.lastSent = buf
	raw, replayed, hdr, err := c.doH(ctx, http.MethodPost, path, json.RawMessage(buf), key, nil)
	if pw != nil && err == nil {
		pw.refs = hdr.Get(api.HeaderAttachmentRefs)
	}
	if err == nil {
		if replayed {
			// 같은 키가 이미 있었다 = 이 호출은 아무것도 새로 만들지 않았다.
			// 문구를 가르는 것이 전부다 — 삼키면 "저장했다"가 거짓이 된다.
			return WriteResult{Body: raw, Sent: true, Replayed: true, Mode: "",
				Reason: "서버에 같은 요청이 이미 있었다 — 첫 응답을 그대로 돌려준다(새로 만든 것은 없다)"}, nil
		}
		return WriteResult{Body: raw, Sent: true, Mode: "", Reason: "서버가 받았다"}, nil
	}
	if !Unreachable(err, 0) {
		return WriteResult{}, err
	}

	v := JudgeOffline(cmd)
	res := WriteResult{Mode: v.Mode, Reason: v.Reason}
	switch v.Mode {
	case OfflineOutbox:
		// ★ 둘째 방어. JudgeOffline 이 "쌓아라"라고 해도 **적격 집합 밖이면 안 쌓는다.**
		//   두 정책이 어긋난 것 자체가 사고이므로 조용히 한쪽을 따르지 않는다 —
		//   따르는 쪽이 아웃박스면 재연결 때 남의 레인을 뺏는 요청이 재생된다.
		if ok, why := OutboxEligible(cmd, path); !ok {
			c.Log.Error("아웃박스 적격이 아니다 — 쌓지 않는다",
				"mode", clip(cmd, 40), "route", clip(path, 120), "reason", why)
			res.Mode, res.Reason = OfflineRefuse,
				"열화 표는 아웃박스라 했지만 적격 집합이 아니다("+why+") — "+
					"두 정책이 어긋났으므로 아무것도 쌓지 않는다"
			return res, fmt.Errorf("%w · %s: %s", ErrUnreachable, cmd, res.Reason)
		}
		// 쌓는 자격증명을 함께 적는다 - 재생은 같은 서버 · 같은 주체일 때만 자동으로 보낸다(JudgeReplayBinding).
		server, principal := OutboxBinding(c.URL, c.Token)
		e := OutboxEntry{Key: key, At: c.Now(), Path: path, Body: json.RawMessage(buf), Server: server, Principal: principal}
		if oerr := c.Outbox.Append(e); oerr != nil {
			c.Log.Error("아웃박스 적재 실패 — 이 판단은 사라진다",
				"route", clip(path, 120), "error", oerr.Error())
			return res, fmt.Errorf("아웃박스에도 못 쌓았다: %w", oerr)
		}
		c.Log.Info("아웃박스에 쌓았다", "route", clip(path, 120), "count", 1)
		return res, nil
	case OfflineDrop:
		c.Log.Info("미도달 — 버렸다", "route", clip(path, 120), "reason", v.Reason)
		return res, nil
	default: // OfflineRefuse · OfflineCache(쓰기에는 캐시 처방이 없다)
		// 보낸 뒤 응답을 잃었으면 「안 됐다」가 아니다 - 서버가 이미 반영했을 수 있다. 거절하는 동사 모두가 이 한 갈래를 타고, 처방도
		// 「거절」이 아니라 「결과 모름」이다(MCP 가 「하지 않았다」를 붙이지 않는다).
		if errors.Is(err, ErrOutcomeUnknown) {
			res.Mode, res.Reason = OfflineUnknown, OutcomeUnknownReason(cmd, path, buf)
			return res, &OutcomeUnknownError{Cmd: cmd, Reason: res.Reason}
		}
		return res, fmt.Errorf("%w · %s: %s", ErrUnreachable, cmd, v.Reason)
	}
}

// KeyFor 는 이 쓰기의 Idempotency-Key 다.
//
// 정책은 IdempotencyStable 이 정한다 — 본문에서 판정하면 시험이 그 표의 사본을
// 단정하게 되고, 그러면 alloc 이 고정되는 회귀가 조용히 샌다.
func (c *Client) KeyFor(cmd, path string, body []byte) string { return c.keyFor(cmd, path, body, "") }

// keyFor 는 멱등 범위 scope 를 섞은 키다(빈 scope 는 KeyFor 와 같은 바이트 - 옛 키 그대로).
func (c *Client) keyFor(cmd, path string, body []byte, scope string) string {
	stable, reason := IdempotencyStable(cmd)
	if !stable {
		c.Log.Debug("멱등 키를 새로 만든다", "mode", clip(cmd, 40), "reason", reason)
		return FreshKey(c.Session)
	}
	in := append([]byte(path+"\n"), body...)
	if scope != "" {
		in = append(append(in, "\n\x00scope\x00"...), scope...)
	}
	return IdempotencyKey(c.Session, in)
}

// Flush 는 쌓인 판단을 재생한다. **모든 명령의 앞에서 불린다** —
// 재연결을 감지하는 별도 기구를 만들지 않는다(감지 기구는 자기가 안 돌 때 조용하다).
//
// ★ 고정 큐를 돌고 **옛 채널 자리 큐도 함께 돈다.** 큐마다 독립이라 한쪽이 막혀도
// 다른 쪽은 나간다 — 한 큐의 정체가 다른 큐를 인질로 잡지 않는다.
//
// ★ 줄을 쌓은 자격증명(서버 · 주체)이 지금과 다르면 **보내지 않고 그 묶음만 세운다**(JudgeReplayBinding · Replay). 그 줄은 큐에
// 남고 사유가 결과의 Detail · 경고 로그 · fd doctor 로 사람에게 간다. 묶음이 빈 옛 줄은 보내기 전에 지금 자격증명을 찍는다
// (Outbox.adoptUnbound - 그 전제가 거기 적혀 있다).
func (c *Client) Flush(ctx context.Context) ReplayResult {
	server, principal := OutboxBinding(c.URL, c.Token)
	for _, ob := range c.queues() {
		if n, err := ob.adoptUnbound(server, principal); err != nil {
			// 못 찍은 줄은 보내지 않는다(JudgeReplayBinding) - 남고 사유가 재생 결과로 간다.
			c.Log.Warn("옛 아웃박스 줄에 자격증명을 다 찍지 못했다", "dir", ob.Dir(), "stamped", n, "error", err.Error())
		} else if n > 0 {
			c.Log.Info("옛 아웃박스 줄에 지금 자격증명을 찍었다", "dir", ob.Dir(), "count", n)
		}
	}
	return c.flushBound(ctx)
}

// flushBound 는 이 클라이언트의 자격증명에 묶인 줄만 재생한다 - 묶음이 빈 옛 줄에 자격증명을 찍지 않는다(그 찍기는 이 실행의 요청
// 자격증명인 Flush 만 한다 - Outbox.adoptUnbound 의 전제). 자격증명 관문(credentialSwitch)이 바꾸는 대상의 지금 자격증명으로 그 줄을
// 비울 때 쓴다.
func (c *Client) flushBound(ctx context.Context) ReplayResult {
	server, principal := OutboxBinding(c.URL, c.Token)
	return c.flushAll(ctx, func(_ *Outbox, e OutboxEntry) error {
		if ok, why := JudgeReplayBinding(e, server, principal); !ok {
			return &ReplayBindingMismatch{Reason: why}
		}
		if !json.Valid(e.Body) {
			// 해석 불가한 줄은 보낼 수 없다. 버리지 않고 남긴 채 사유를 올린다.
			return fmt.Errorf("본문 해석 실패: JSON 이 아니다")
		}
		// 자동 첨부가 켜졌는데 줄에 바꾸지 않은 첨부 줄(로컬 경로)이 있으면 보내지 않고 남긴다 - 재생은 다른 프로세스 · 세션이라 그 경로를
		// 판정할 뿌리가 없고, 그대로 보내면 로컬 경로가 서버로 간다(옛 판 · 꺼짐 때 쌓인 줄). ★ 그 줄만 따로 보류한다(묶음을 안 세운다 -
		// P15): 보낼 수 없는 줄이라 앞뒤 순서를 지킬 까닭이 없고, 세우면 같은 서버의 정상 줄까지 사람이 풀 때까지 멈춘다.
		if why := c.attachHoldsReplay(e); why != "" {
			return &ReplayAttachHeld{Reason: why}
		}
		// 원 바이트를 그대로 보낸다 - any 로 풀어 다시 직렬화하면 키를 지은 바이트와 달라질 수 있다(설계 B4).
		_, _, err := c.do(ctx, http.MethodPost, e.Path, json.RawMessage(e.Body), e.Key)
		return err
	})
}

// flushAll 은 큐 전부를 돌고 결과를 합산한다. 전송 함수를 인자로 받는 이유는
// 시험이 서버 없이 갈래를 볼 수 있어야 해서다(하네스를 띄우면 그 갈래가 안 보인다).
func (c *Client) flushAll(ctx context.Context, send func(*Outbox, OutboxEntry) error) ReplayResult {
	var total ReplayResult
	var details []string
	for _, ob := range c.queues() {
		res, err := ob.Replay(ctx, func(ctx context.Context, e OutboxEntry) error {
			return send(ob, e)
		})
		total.Sent += res.Sent
		total.Rejected += res.Rejected
		total.Remaining += res.Remaining
		switch {
		case err != nil:
			c.Log.Error("아웃박스 재생 실패", "dir", ob.Dir(), "error", err.Error(), "count", res.Sent)
			details = append(details, ob.Dir()+": "+err.Error())
		case res.Remaining > 0 || res.Rejected > 0:
			// ★ 이 가지가 없어서 **완전 침묵**이었다. 옛 코드는 err!=nil 이거나 Sent>0
			// 일 때만 로그를 냈는데, 남거나 격리만 된 경우가 정확히 err==nil·Sent==0 이다.
			// 큐가 여럿이 된 지금 그 침묵은 "어느 큐가 왜 안 나갔나"에 답할 자리를 없앤다(§9).
			c.Log.Warn("아웃박스가 안 비었다", "dir", ob.Dir(),
				"sent", res.Sent, "remaining", res.Remaining, "rejected", res.Rejected)
			details = append(details, ob.Dir()+": "+res.Detail)
		case res.Sent > 0:
			c.Log.Info("아웃박스 재생", "dir", ob.Dir(), "count", res.Sent)
		}
	}
	switch {
	case len(details) > 0:
		total.Detail = strings.Join(details, " · ")
	case total.Sent > 0:
		total.Detail = fmt.Sprintf("판단 %d건을 재생했다", total.Sent)
	default:
		total.Detail = "대기 중인 판단이 없다"
	}
	return total
}

// queues 는 이 클라이언트가 재생하는 큐 전부다 - 고정 자리가 먼저, 그다음 옛 채널 자리들.
func (c *Client) queues() []*Outbox { return append([]*Outbox{c.Outbox}, c.Legacy...) }

// PendingOwned 는 지금 자격증명이 보낼 줄이 몇 건 남았나다. **읽기만 한다.** owned 는 지금 묶음(OutboxBinding)에 묶인 줄,
// unboundLeft 는 묶음이 아직 안 찍힌 줄이다(다음에 읽는 자격증명이 찍으므로 자격증명을 바꾸면 새 주체의 것이 된다).
// 자격증명을 바꾸는 자리(fd setup)가 바꿔도 되는지를 이것으로 정한다.
func (c *Client) PendingOwned() (owned, unboundLeft int, err error) {
	server, principal := OutboxBinding(c.URL, c.Token)
	for _, ob := range c.queues() {
		es, lerr := ob.List()
		if lerr != nil && err == nil {
			err = fmt.Errorf("%s: %w", ob.Dir(), lerr)
		}
		for _, e := range es {
			switch {
			case unbound(e):
				unboundLeft++
			case e.Server == server && e.Principal == principal:
				owned++
			}
		}
	}
	return owned, unboundLeft, err
}

// LegacyLeftovers 는 옛 자리 큐에 아직 남아 있는 것이다. **읽기만 한다.**
//
// 빈 자리는 안 낸다 — 없는 것을 찍으면 사람이 헛것을 쫓는다.
func (c *Client) LegacyLeftovers() []Leftover {
	var out []Leftover
	for _, ob := range c.Legacy {
		lo := ob.leftover()
		if lo.Pending == 0 && lo.Rejected == 0 && lo.Err == "" {
			continue
		}
		out = append(out, lo)
	}
	return out
}

// healthzResponse 는 /healthz 본문이다(internal/api.HealthzBody 와 같은 모양).
//
// 미도달이면 오류를 낸다 — **캐시로 대신하지 않는다.**
// "서버가 살아 있나"에 캐시로 답하면 그 질문 자체가 무의미해진다.
type healthzResponse struct {
	OK          bool    `json:"ok"`
	APIVersion  string  `json:"api_version"`
	DBOK        bool    `json:"db_ok"`
	DBError     string  `json:"db_error"`
	DiskFreePct float64 `json:"disk_free_pct"`
	DiskKnown   bool    `json:"disk_known"`
	DiskError   string  `json:"disk_error"`
	// AuthMode · TLS 는 인증 단계 · 전송 정책이다(transition | accounts, off | files | proxy | plaintext-private). 옛 서버는 이 축을 안 내므로
	// 빈 글로 온다 - 그 침묵은 Build.Known 이 이미 알리는 "판이 낡았다"와 같은 갈래다.
	AuthMode string `json:"auth_mode"`
	TLS      string `json:"tls"`
	// GitReader 는 서버 git 읽기 방식이다(mount · observed · observed-only). 옛 서버는 칸이 없어 빈 글이다(gitReaderLine 이 「미확인」).
	GitReader string `json:"git_reader"`
	Auth      struct {
		TokenSet bool   `json:"token_set"`
		Notice   string `json:"notice"`
	} `json:"auth"`
	// Build 는 서버 **프로세스**의 빌드 좌표다. 이 축을 안 내는 옛 서버면 Known 이 거짓이고,
	// 그 부재 자체가 "판이 이 축을 알리기 전만큼 낡았다"는 신호다 — 0값으로 접히지 않는다.
	Build buildinfo.Coord `json:"build"`
	// ItemParent 는 서버가 등록의 parent 를 아는가다(능력 표지). 옛 서버는 칸이 없어 거짓으로 온다 - addparent.go 가 그때 보내지 않는다.
	ItemParent bool `json:"item_parent"`
	// CardFields 는 서버가 카드 칸(decision · lines)의 전용 경로를 받는가다(능력 표지). **안내 문구에만 쓴다** - 쓰기 여부는 전용 경로의
	// 응답 자신이 정한다(확인과 쓰기 사이에 서버가 바뀌어도 404 = 쓰기 0, cardwire.go).
	CardFields bool `json:"card_fields"`
	// PickOpenChildren 은 서버가 열린 자식이 있는 부모의 새 선점을 거절하는가다(능력 표지 - 진단용). 집은 응답의 경고는 이 칸이 아니라
	// 그 선점 응답 자신의 표지로 판정한다(pickcaveat.go - 따로 읽으면 두 요청 사이 배포로 다른 서버를 잰다).
	PickOpenChildren bool `json:"pick_open_children"`
	// Observations 는 서버가 기기 관측(PUT /api/v1/observations)을 받는가다(능력 표지). 옛 서버는 칸이 없어 거짓으로 온다 - 관측 송신
	// 어댑터(observe_send.go)가 그때 보내지 않는다.
	Observations bool `json:"observations"`
	// AskerGate 는 서버가 물은 차례 관문을 켰는가다(능력 표지 - 409 asker_only · finish 의 expect_turn 조건 · 409 turn_changed). 옛 서버는 칸이
	// 없어 거짓으로 온다 - 작업자 닫기의 다시 태우기가 그때 차례 조건(expect_turn)을 실은 finish 를 보내지 않는다(모르는 조건을 버리고 닫는다).
	AskerGate bool `json:"asker_gate"`
	// AskerHandoff 는 서버에 물은 세션 넘기기가 있는가다(능력 표지 - 409 handed_off · finish 의 expect_mark 조건 · 409 receiver_changed).
	// 옛 서버는 칸이 없어 거짓으로 온다 - 다시 태우기가 그때 세대 조건을 싣지 않고, 세대 없는 옛 묶음도 인계하지 않는다(넘기기가 없다).
	AskerHandoff bool `json:"asker_handoff"`
	// Asks · ActBinding · Deliveries · ChatAnswers 는 채팅 답 정산 · 보드 답 전달의 능력 표지다(notices 의 이 대화 몫 물음 · /act 결박 칸 ·
	// 전달 보고 · 프롬프트 앞부분과 후보 토큰). 옛 서버는 칸이 없어 거짓이다 - 훅은 표지가 선 기능만 켠다(chatCaps).
	Asks        bool `json:"asks"`
	ActBinding  bool `json:"act_binding"`
	Deliveries  bool `json:"deliveries"`
	ChatAnswers bool `json:"chat_answers"`
	ActAskHash  bool `json:"act_ask_hash"`
	// AskTool 은 질문 도구(AskUserQuestion) 결정 카드 꼴(origin: tool)의 능력 표지다 - 옛 서버는 거짓이다(훅이 질문 도구 카드를 안 연다).
	AskTool bool `json:"ask_tool"`
	// SessionMarks 는 세션 신호 길의 대화 표지 kind(ask_mark · unlinked · human)의 능력 표지다 - 옛 서버는 거짓이다(훅이 표지를 안 올린다).
	SessionMarks bool `json:"session_marks"`
	// WorkerRuns 는 작업자 run 표시 경로를 배선한 서버인가다(능력 표지) - 옛 서버는 칸이 없어 거짓이다(표시 훅이 보고를 안 보낸다).
	WorkerRuns bool `json:"worker_runs"`
	// SelfUpdate 는 서버의 자동 갱신 축이다(internal/api.SelfUpdateStatus 와 같은 모양).
	// 이 축을 안 내는 옛 서버면 전부 제로값이다 — Watching=false·Reason="" 이 되고,
	// 그 침묵은 "안 보고 있다"가 아니라 "이 축을 아직 모른다"다. 옛 서버 대조는
	// Build.Known 이 이미 그 사실을 알린다.
	// LedgerBackup 은 매시간 판단 원장 백업 축이다(internal/api.LedgerBackupStatus 와 같은 모양).
	// 이 축을 안 내는 옛 서버면 Running=false·Reason="" 이 되고, 그 침묵은 "안 돌고 있다"가
	// 아니라 "이 축을 아직 모른다"다 — SelfUpdate 와 같은 갈래이고 Build.Known 이 그것을 알린다.
	LedgerBackup struct {
		Running bool   `json:"running"`
		Reason  string `json:"reason"`
		LastAt  string `json:"last_at"`
		Outcome string `json:"outcome"`
		Detail  string `json:"detail"`
		Route   string `json:"route"`
		Journal string `json:"journal"`
		// ContendedAt · Skipped 는 백업 자리 경합 축이다(마지막 경합 시각 · 연속 건너뜀). 옛 서버는 칸이 없어 비어 온다.
		ContendedAt string `json:"contended_at"`
		Skipped     int    `json:"skipped"`
	} `json:"ledger_backup"`
	// Attachments 는 첨부 축이다(internal/service.AttachmentHealth 와 같은 모양). 옛 서버는 칸이 없어 OK=false · Code="" 로 온다.
	Attachments struct {
		OK   bool   `json:"ok"`
		Code string `json:"code"`
	} `json:"attachments"`
	SelfUpdate struct {
		Watching bool   `json:"watching"`
		Reason   string `json:"reason"`
		Stalled  string `json:"stalled"`
		// Uncovered 는 보고 있는데도 **구조적으로 못 덮는 갈래**다(감시 자리의 이름에 소스
		// 트리가 박혀 있어 버전이 오르는 갱신을 영영 못 본다). Stalled 와 다른 축이라 따로 받는다 —
		// 이 축을 안 내는 옛 서버면 빈 문자열이고, 그 침묵은 Build.Known 이 이미 설명한다.
		Uncovered string `json:"uncovered"`
		LastAt    string `json:"last_at"`
		From      string `json:"from"`
		To        string `json:"to"`
		Outcome   string `json:"outcome"`
		Detail    string `json:"detail"`
	} `json:"self_update"`
}

// withoutCredentials 는 토큰을 안 싣는 사본이다. 전송(HTTP) · 주소 · 동의는 그대로다. fd doctor 의 첫 /healthz 가 쓴다 - /healthz 는
// 인증 게이트 앞이라 토큰이 필요 없고, 원격 평문 http 처럼 자격증명을 못 싣는 주소에서도 서버 상태 · 전송 모드를 읽어야 진단이 선다.
// 그 밖의 요청은 토큰이 없어도 판정을 지난다(Client.do).
func (c *Client) withoutCredentials() *Client {
	d := *c
	d.Token, d.DeviceLogin = "", false
	return &d
}

// credential 은 이 클라이언트가 실을 자격증명(토큰과 그 출처)이다.
func (c *Client) credential() Credential {
	return Credential{Token: c.Token, DeviceLogin: c.DeviceLogin}
}

// healthzPath 는 서버 상태 조회의 경로다. 무자격증명 GET 이면 전송 판정이 실을 것이 없다고 보는 단 하나의 요청이다(Client.do).
const healthzPath = "/healthz"

func (c *Client) Healthz(ctx context.Context) (healthzResponse, error) {
	var h healthzResponse
	raw, _, err := c.do(ctx, http.MethodGet, healthzPath, nil, "")
	if err != nil {
		return h, err
	}
	if err := json.Unmarshal(raw, &h); err != nil {
		return h, fmt.Errorf("healthz 해석 실패: %w", err)
	}
	return h, nil
}

// ReadFresh 는 캐시를 전혀 안 거치는 GET 이다 — Healthz 와 같은 판정이다:
// "지금 줄이 어떤가"에 캐시로 답하면 그 질문 자체가 무의미해진다.
// fd lane wait 의 폴링과 fd doctor 의 /metrics(주체별 요청 수), fd inbox(캐시된 「미확인 0」은 받은 일을 놓치게 한다)처럼 지금 값만
// 뜻이 있는 읽기가 쓴다. 캐시된 줄 상태로
// "내 차례"를 판정하면 배타가 깨지는 게 아니라 우회된다(Client.Read 주석의 그 사고).
// 아웃박스와도 무관하다 — GET 이라 잃을 쓰기가 없다.
func (c *Client) ReadFresh(ctx context.Context, path string) ([]byte, error) {
	raw, _, err := c.do(ctx, http.MethodGet, path, nil, "")
	if err != nil {
		return nil, err
	}
	return raw, nil
}
