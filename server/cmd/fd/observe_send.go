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

	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/observe"
)

// 관측의 송신 어댑터(observe.Sender). 클라이언트는 **설정만으로** 짓는다: 이 저장소가 고른 서버 항목(SelectServer)의 주소와, 그 항목이
// 그 주소의 origin 에서 받은 저장 토큰(TokenFor). 환경 덮어쓰기(FD_URL · FD_TOKEN · FD_INSECURE_HTTP)는 쓰지 않는다 - 덮어쓰기가 있으면
// 관측은 대상 판정에서 건너뛴다(observe.SkipEnvOverride). 일반 요청의 서버 고르기(ResolveEndpointFor)는 FD_TOKEN 을 origin 대조 전에
// 돌려주고 FD_URL 이 다른 등록 서버의 토큰을 고를 수 있어, 그 길로 지으면 저장소 자료가 다른 서버로 간다.
//
// ★ 전송(HTTP)은 리다이렉트를 **전부** 거절하는 사본이다(refuseRedirect) - 같은 origin 의 다른 경로(같은 호스트의 다른 서비스)도 따라가지
// 않는다. healthz 는 자격 없이(withoutCredentials) 읽는다.

const (
	obsPutTimeout  = 10 * time.Second // 송신 한 번의 HTTP 상한(부모 기한이 더 짧으면 그것)
	obsReplyMaxLen = 64 << 10         // 응답 본문을 이만큼까지만 읽는다
)

// obsDest 는 관측이 갈 곳이다 - 설정에서 읽은 값만.
type obsDest struct {
	Server  string // 서버 항목 이름
	URL     string // 그 항목의 주소
	Token   string // 그 항목이 그 origin 에서 받은 저장 토큰
	Consent string // 그 주소를 덮는 평문 동의(PlaintextKey 꼴 - 비면 없다)
	CfgPath string
}

// obsSender 는 obsDest 하나로 지은 송신 어댑터다.
type obsSender struct{ c *Client }

var _ observe.Sender = obsSender{}

// newObsSender 는 dest 로 송신 클라이언트를 짓는다(newServerClient - 평문 거절 · 동의 감시는 일반 요청과 같은 한 자리). 리다이렉트는
// 전부 거절한다.
func newObsSender(d obsDest, log *slog.Logger) obsSender {
	c, _ := newServerClient(d.URL, d.Token, d.Consent, "", d.CfgPath, false, obsPutTimeout, log) // 고정 인증서가 없어 경고도 없다
	hc := *c.HTTP
	hc.CheckRedirect = refuseRedirect
	c.HTTP = &hc
	return obsSender{c: c}
}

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

// Bound 는 이 송신의 목적지 origin 과 자격 지문이다(Once 가 대상과 맞댄다).
func (s obsSender) Bound() (string, string) {
	o, _ := OriginOf(s.c.URL)
	return o, observe.CredFP(s.c.Token)
}

// Put 은 body 를 그대로 PUT /api/v1/observations 로 보낸다(멱등 키 없음). 상태 · 머리 · 본문(64 KiB 까지)을 그대로 넘긴다 - doH 는
// 오류 때 머리를 버려 안 쓴다. 보내기 전 거절(평문 · 리다이렉트)과 머리를 쓰기 전 실패는 「닿지 않음」, 머리를 쓴 뒤 잃은 응답은 결과 모름이다.
func (s obsSender) Put(ctx context.Context, body []byte) observe.Reply {
	resp, err := s.c.send(ctx, s.c.HTTP, http.MethodPut, model.ObservationsPath, bytes.NewReader(body), int64(len(body)),
		"application/json", "", nil)
	if err != nil {
		var refused *TransportRefusal
		return observe.Reply{Err: err, Unreached: errors.As(err, &refused) || errors.Is(err, ErrUnreachable) && !errors.Is(err, ErrOutcomeUnknown)}
	}
	defer resp.Body.Close()
	raw, rerr := io.ReadAll(io.LimitReader(resp.Body, obsReplyMaxLen))
	r := observe.Reply{Status: resp.StatusCode, Header: resp.Header, Body: raw}
	if rerr != nil && resp.StatusCode == http.StatusOK {
		r.Body = nil // 잘린 성공 본문은 결과 모름으로 분류된다(observe.Classify - 해석 실패)
	}
	return r
}
