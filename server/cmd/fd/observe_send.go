package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/observe"
)

// 관측의 송신 어댑터(observe.Sender). 클라이언트는 **설정만으로** 짓는다: 이 저장소가 고른 서버 항목(SelectServer)의 주소와, 그 항목이
// 그 주소의 origin 에서 받은 저장 토큰(TokenFor). 환경 덮어쓰기(FD_URL · FD_TOKEN · FD_INSECURE_HTTP)는 쓰지 않는다 - 덮어쓰기가 있으면
// 관측은 대상 판정에서 건너뛴다(observe.SkipEnvOverride). 일반 요청의 서버 고르기(ResolveEndpointFor)는 FD_TOKEN 을 origin 대조 전에
// 돌려주고 FD_URL 이 다른 등록 서버의 토큰을 고를 수 있어, 그 길로 지으면 저장소 자료가 다른 서버로 간다.
//
// ★ 전송(HTTP)은 리다이렉트를 **전부** 거절하는 사본이다(refuseRedirect) - 같은 origin 의 다른 경로(같은 호스트의 다른 서비스)도 따라가지
// 않는다. healthz 는 자격 없이(withoutCredentials) 읽는다. 목적지는 origin 이 아니라 기준 경로까지(AttachDest) - 세션 단서 · 대상 ·
// 상태가 모두 같은 꼴이라, 설정의 주소가 같은 호스트의 다른 경로로 바뀌면 단서가 안 맞아 보내지 않는다.

const (
	obsPutTimeout  = 10 * time.Second // 송신 한 번의 HTTP 상한(부모 기한이 더 짧으면 그것)
	obsReplyErrMax = 64 << 10         // 오류 응답 본문을 이만큼까지만 읽는다(허용 목록 코드 하나를 꺼낼 뿐이다)
	// obsReplyOKMax 는 성공(200) 응답 본문의 읽기 상한이다 - 서버가 낼 수 있는 want 의 최대 크기에 맞춘다: tree_paths(정의 100 × 범위 경로
	// 32, 경로 하나 512 바이트, JSON 이 글자 하나를 \uXXXX 6 바이트로 낼 수 있다) + 조상 물음 64(sha 둘 · 끝 이름 255 바이트) + 파일 물음
	// 8 + 여유 64 KiB. 오류 상한(64 KiB)으로 자르면 서버가 적재를 끝낸 정상 응답을 「결과 모름」으로 읽고 다음 나무 경로도 못 받는다.
	obsReplyOKMax = judge.SubprojectMaxDefs*judge.SubprojectMaxPaths*(judge.SubprojectMaxPathBytes*6+3) +
		model.ObsAncestryMax*(2*(40+12)+model.ObsRefMax*6+32) + model.ObsFilesMax*(40+64*6+32) + 64<<10
)

// obsDest 는 관측이 갈 곳이다 - 설정에서 읽은 값만.
type obsDest struct {
	Server string // 서버 항목 이름
	URL    string // 그 항목의 주소
	Token  string // 그 항목이 그 origin 에서 받은 저장 기기 토큰
	// DeviceLogin 은 Token 이 기기 로그인 토큰 파일의 기기 토큰인가다(TokenFact.DeviceLogin - 평문 동의한 주소로는 참일 때만 싣는다).
	DeviceLogin bool
	Consent     string // 그 주소를 덮는 평문 동의(PlaintextKey 꼴 - 비면 없다)
	CfgPath     string
}

// obsSender 는 obsDest 하나로 지은 송신 어댑터다. consent 는 평문 동의를 읽는 자리다(nil 이면 c.liveConsent - 시험이 순서를 잰다).
type obsSender struct {
	c       *Client
	consent func() string
}

var _ observe.Sender = obsSender{}

// newObsSender 는 dest 로 송신 클라이언트를 짓는다(newServerClient - 평문 거절 · 동의 감시는 일반 요청과 같은 한 자리). 리다이렉트는
// 전부 거절한다.
func newObsSender(d obsDest, log *slog.Logger) obsSender {
	c, _ := newServerClient(d.URL, Credential{Token: d.Token, DeviceLogin: d.DeviceLogin}, d.Consent, "", d.CfgPath, false, obsPutTimeout, log) // 고정 인증서가 없어 경고도 없다
	hc := *c.HTTP
	hc.CheckRedirect = refuseRedirect
	c.HTTP = &hc
	return obsSender{c: c}
}

// close 는 관측 한 번이 연 keep-alive 연결을 닫는다(오래 사는 fd mcp 에 관측마다 연결 · 고루틴이 남지 않게).
func (s obsSender) close() { s.c.HTTP.CloseIdleConnections() }

// Capability 는 /healthz 를 자격 없이 읽는다. fd 서버의 healthz 가 아니면(판 칸 없음) 오류다 - 그 앞의 프록시 응답을 능력으로 읽지 않는다.
func (s obsSender) Capability(ctx context.Context) (observe.Capability, error) {
	h, err := s.c.withoutCredentials().Healthz(ctx)
	if err != nil {
		return observe.Capability{}, err
	}
	if strings.TrimSpace(h.APIVersion) == "" {
		return observe.Capability{}, errors.New("fd 서버의 healthz 가 아니다")
	}
	b := h.Build
	return observe.Capability{Observations: h.Observations,
		Build: fmt.Sprintf("%s|%t|%s|%s|%s|%t", h.APIVersion, b.Known, b.Source, b.Revision, b.Time, b.Modified)}, nil
}

// Bound 는 이 송신의 목적지(origin + 기준 경로 - AttachDest 꼴)와 자격 지문이다(Once 가 대상과 맞댄다). 같은 호스트의 다른 서비스
// 경로는 다른 목적지다.
func (s obsSender) Bound() (string, string) {
	d, _ := AttachDest(s.c.URL)
	return d, observe.CredFP(s.c.Token)
}

// Put 은 평문 동의를 먼저 읽고(설정 파일 - 마지막 로컬 I/O) 보내기 전 거절을 잰 뒤에 prepare(나이 판정 · 최종 바이트)를 부르고, 그
// 바이트를 그대로 PUT /api/v1/observations 로 보낸다(멱등 키 없음). 상태 · 머리 · 본문을 그대로 넘긴다 - 성공 본문은 obsReplyOKMax,
// 오류 본문은 64 KiB 까지 읽고 넘치면 TooLarge 다. doH 는 오류 때 머리를 버려 안 쓴다. 보내기 전 거절과 머리를 쓰기 전 실패는 「닿지
// 않음」, 머리를 쓴 뒤 잃은 응답 · 본문 읽기 실패는 결과 모름이다.
func (s obsSender) Put(ctx context.Context, prepare func() ([]byte, bool)) observe.Reply {
	read := s.consent
	if read == nil {
		read = s.c.liveConsent
	}
	consent := read()
	if why := CredentialTransportRefusal(s.c.URL, true, s.c.credential(), s.c.AllowInsecureHTTP, consent); why != "" {
		return observe.Reply{Err: &TransportRefusal{Reason: why}, Unreached: true}
	}
	body, ok := prepare()
	if !ok {
		return observe.Reply{NotSent: true}
	}
	resp, err := s.c.sendWith(ctx, s.c.HTTP, http.MethodPut, model.ObservationsPath, bytes.NewReader(body), int64(len(body)),
		"application/json", "", nil, func() string { return consent })
	if err != nil {
		var refused *TransportRefusal
		return observe.Reply{Err: err, Unreached: errors.As(err, &refused) || errors.Is(err, ErrUnreachable) && !errors.Is(err, ErrOutcomeUnknown)}
	}
	defer resp.Body.Close()
	limit := int64(obsReplyErrMax)
	if resp.StatusCode == http.StatusOK {
		limit = obsReplyOKMax
	}
	raw, rerr := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if rerr != nil && resp.StatusCode == http.StatusOK {
		return observe.Reply{Err: rerr} // 적재는 됐을 수 있다 - 결과 모름
	}
	r := observe.Reply{Status: resp.StatusCode, Header: resp.Header, Body: raw}
	if int64(len(raw)) > limit {
		r.Body, r.TooLarge = raw[:limit], true
	}
	return r
}
