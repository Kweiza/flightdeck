package api

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/service"
	"github.com/kweiza/flightdeck/internal/store"
)

// 관측 표면(설계 「기기 관측」): PUT /api/v1/observations.
//
// 순서가 약속이다 - 비싼 것(본문 · DB)은 값싼 거르기를 다 지난 뒤다:
//
//	게이트(계정 단계 무자격은 거기서 401) → CanPutObservation(403) → 기기당 분당 한도(429) → 동시 자리(기기당 1 · 전체 2, 429)
//	→ 본문 읽기(8 MiB · 읽기 기한) → 엄격 해석(400) → 적재 · want(서비스, 적재 기한)
//
// ★ 본문은 이 처리기가 읽는다(JudgeOwnBodyWrite - 멱등 미들웨어 밖). 동시 자리가 본문 바이트의 예산이다: 자리 둘 × 8 MiB.

// 관측 예산(obsGuard 가 기동 때 옮겨 쥔다 - 시험은 그 서버의 칸을 줄인다).
const (
	obsPerMinute   = 30               // 기기당 분당 요청
	obsBurst       = 10               // 기기당 순간
	obsPerDevice   = 1                // 기기당 동시
	obsGlobal      = 2                // 서버 전체 동시 - DB 풀 8 에서 업무 · 흘리기 몫 6 을 남긴다
	obsReadBudget  = 15 * time.Second // 본문 읽기 기한(8 MiB 를 4.5 Mbit/s 에서 읽는 시간)
	obsLoadBudget  = 10 * time.Second // 적재 Tx + want 의 기한(lock_timeout 5초 두 번)
	obsRetryAfterS = 2
)

// JudgeOwnBodyWrite 는 이스케이프된 경로가 「본문을 처리기가 스스로 읽는 쓰기」의 **정규 철자**인가다. 순수 함수다. 정확히 둘이다: 첨부
// 올리기(PUT /api/v1/attachments/<한 마디>)와 관측 올리기(PUT 의 이스케이프된 경로가 글자 그대로 model.ObservationsPath). 꼬리 `/` · 깊은
// 마디 · 이스케이프한 글자 · 다른 메서드는 거짓이다. 라우트가 그 둘인지는 mux 가 고른 패턴으로 가른다(JudgeOwnBodyRoute).
func JudgeOwnBodyWrite(method, escapedPath string) bool {
	if method == http.MethodPut && escapedPath == model.ObservationsPath {
		return true
	}
	return judgeAttachmentUpload(method, escapedPath)
}

// 본문을 처리기가 스스로 읽는 라우트의 mux 패턴(routes 의 등록 글 그대로 - observations_test.go 가 맞댄다).
const (
	obsPattern    = http.MethodPut + " " + model.ObservationsPath
	uploadPattern = http.MethodPut + " " + uploadPrefix + "{sha}"
)

// OwnBodyRoute 는 요청 하나의 본문 정책 판정이다: Pattern 은 mux 가 고른 라우트가 본문을 처리기가 읽는 둘 가운데 하나면 그 패턴(아니면
// 빈 글), Own 은 그 패턴이 있는가, Canonical 은 그 경로가 정규 철자인가다.
type OwnBodyRoute struct {
	Pattern        string
	Own, Canonical bool
}

// Exempt 는 멱등 미들웨어(본문 1 MiB · Idempotency-Key)를 건너뛰고 처리기로 가는가다.
func (v OwnBodyRoute) Exempt() bool { return v.Own && v.Canonical }

// Refuse 는 본문을 읽기 전에 거절할 비정규 철자인가다 - mux 는 마디를 풀어(`%73` → `s`) 그 처리기로 보내지만 정규 철자가 아니다. 멱등
// 미들웨어로 보내면 본문을 그쪽 규칙으로 읽고 기록한 뒤 처리기에 닿으므로, 어느 쪽 규칙으로도 처리하지 않고 닫는다.
func (v OwnBodyRoute) Refuse() bool { return v.Own && !v.Canonical }

// JudgeOwnBodyRoute 는 mux 가 고른 패턴 pattern 과 요청의 메서드 · 이스케이프된 경로로 본문 정책을 판정한다. 순수 함수다. 라우트의 정체는
// 패턴이 정하고(경로 글자를 따로 쪼개 가르면 mux 와 어긋난다 - replay.go 의 routeRule 과 같은 길), 정규 철자는 JudgeOwnBodyWrite 가 정한다.
func JudgeOwnBodyRoute(pattern, method, escapedPath string) OwnBodyRoute {
	if pattern != obsPattern && pattern != uploadPattern {
		return OwnBodyRoute{}
	}
	return OwnBodyRoute{Pattern: pattern, Own: true, Canonical: JudgeOwnBodyWrite(method, escapedPath)}
}

// ownBody 는 이 요청의 본문 정책이다 - 멱등 면제 · 참조 모음 건너뛰기 · 관측 능력 머리가 모두 이 한 판정을 쓴다. mux.Handler 는 매칭만
// 하고 부작용이 없다.
func (s *server) ownBody(r *http.Request) OwnBodyRoute {
	pattern := ""
	if s.mux != nil {
		_, pattern = s.mux.Handler(r)
	}
	return JudgeOwnBodyRoute(pattern, r.Method, r.URL.EscapedPath())
}

// obsGuard 는 관측의 예산이다: 요청 수 · 동시 자리(둘 다 본문을 읽기 전에 잡는다)와 본문 읽기 · 적재 기한.
type obsGuard struct {
	rate                   *limiter
	perDevice, global      int
	readBudget, loadBudget time.Duration
	mu                     sync.Mutex
	busy                   map[string]int
	n                      int
}

func newObsGuard(now func() time.Time) *obsGuard {
	return &obsGuard{rate: newLimiter(obsPerMinute, obsBurst, now).withMax(deviceLimiterMax), perDevice: obsPerDevice, global: obsGlobal,
		readBudget: obsReadBudget, loadBudget: obsLoadBudget, busy: map[string]int{}}
}

// deviceLimiterMax 는 기기 한도가 쥘 버킷 수의 상한이다(기기 id 는 원장에 있는 것만 오지만 상한은 늘 둔다).
const deviceLimiterMax = 4096

// take 는 기기 machine 의 동시 자리를 잡는다. 못 잡으면 거짓이다. 놓기는 돌려준 함수다.
func (g *obsGuard) take(machine string) (func(), bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.busy[machine] >= g.perDevice || g.n >= g.global {
		return nil, false
	}
	g.busy[machine]++
	g.n++
	return func() {
		g.mu.Lock()
		defer g.mu.Unlock()
		g.n--
		if g.busy[machine]--; g.busy[machine] <= 0 {
			delete(g.busy, machine)
		}
	}, true
}

func (s *server) handlePutObservation(w http.ResponseWriter, r *http.Request) {
	// 본문을 읽기 전 - 본문 읽기 · 잠금 대기는 관측 나이에 든다(observed_at 을 늦추지 않는다). 허브의 붙은 시각과 한 줄로 찍는다(서비스
	// 시계 - 「관측 뒤 새로 붙음」의 선후와 시계 역행을 허브가 가른다).
	received := s.hub.Stamp()
	rc := http.NewResponseController(w)
	p := principal(r)
	if v := service.CanPutObservation(p); !v.OK {
		s.met.obsPut(obsForbidden)
		s.obsRefuse(w, r, rc, ClassifyObsError(&service.ObsForbiddenError{Reason: v.Reason}, false), false)
		return
	}
	if !s.obs.rate.allow(p.MachineID) {
		s.met.obsPut(obsRateLimited)
		s.obsRefuse(w, r, rc, obsReply{Classified: Classified{Status: http.StatusTooManyRequests, Code: "obs_rate_limited",
			Message: "이 기기의 관측이 분당 한도를 넘었다", Guidance: "버리고 다음 계기에 새로 채집한다(아웃박스에 쌓지 않는다)."},
			RetryAfter: obsRetryAfterS}, false)
		return
	}
	release, ok := s.obs.take(p.MachineID)
	if !ok {
		s.met.obsPut(obsBusy)
		s.obsRefuse(w, r, rc, obsReply{Classified: Classified{Status: http.StatusTooManyRequests, Code: "obs_busy",
			Message: "관측 적재 자리가 다 찼다", Guidance: "Retry-After 뒤 새로 채집해 보낸다."}, RetryAfter: obsRetryAfterS}, false)
		return
	}
	defer release()
	req, refused := s.readObservation(w, r, rc)
	if refused != 0 {
		s.met.obsPut(obsResultOf(refused))
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), s.obs.loadBudget)
	defer cancel()
	out, tr, err := s.svc.PutObservation(ctx, req, received)
	budgetOut := errors.Is(ctx.Err(), context.DeadlineExceeded) && r.Context().Err() == nil
	s.met.obsTrace(tr, err, budgetOut)
	if err != nil {
		c := ClassifyObsError(err, budgetOut)
		if c.Internal {
			s.logInternal(r, "관측 적재 실패", err)
		}
		s.obsRefuse(w, r, rc, c, true)
		return
	}
	s.obsWriteDeadline(r, rc)
	s.writeJSON(w, r, http.StatusOK, out)
}

// obsReply 는 관측 거절 하나다 - 응답 분류와 Retry-After(초, 0 이면 안 싣는다).
type obsReply struct {
	Classified
	RetryAfter int
}

// ClassifyObsError 는 관측 적재(서비스)의 오류를 응답으로 옮긴다. 순수 함수다. budgetOut 은 적재 기한(obsLoadBudget)이 다 됐는가다(요청 문맥은
// 살아 있다). 적재 전 확정 실패는 다시 보내면 설 수 있는 503 + Retry-After 다: 판이 다르다(판올림 · 내림 중) · 잠금 대기가 lock_timeout 을
// 넘었다(55P03) · 적재 기한을 넘었다. 교착(40P01)은 다시 보내라는 처방이 아니라 잠금 순서의 결함이다 - 따로 코드를 붙인 500(내부, 로그에
// 원문)이다. 그 밖은 공통 분류(ClassifyError) 그대로다. 커밋 뒤 want 실패는 여기 안 온다(서비스가 200 want_unknown 으로 접는다).
func ClassifyObsError(err error, budgetOut bool) obsReply {
	var schema *store.ObsSchemaError
	var fault *store.TxFault
	switch {
	case errors.As(err, &schema):
		return obsReply{Classified: Classified{Status: http.StatusServiceUnavailable, Code: "obs_schema_mismatch",
			Message: "원장 판이 이 서버의 판과 달라 관측을 적재하지 않았다(판올림 · 내림 중)", Guidance: "Retry-After 뒤 새로 채집해 보낸다."},
			RetryAfter: obsRetryAfterS}
	case errors.As(err, &fault) && fault.Kind == store.FaultDeadlock:
		return obsReply{Classified: Classified{Status: http.StatusInternalServerError, Code: "obs_deadlock",
			Message: "관측 적재가 교착으로 버려졌다 - 잠금 순서의 결함이다(아무것도 안 적었다)", Guidance: "request_id 로 서버 로그를 봐라.",
			Internal: true}}
	case errors.As(err, &fault) && fault.Kind == store.FaultLockUnavailable, budgetOut:
		return obsReply{Classified: Classified{Status: http.StatusServiceUnavailable, Code: "obs_ledger_busy",
			Message: "원장 잠금을 기한 안에 못 받아 관측을 적재하지 않았다", Guidance: "Retry-After 뒤 새로 채집해 보낸다."},
			RetryAfter: obsRetryAfterS}
	}
	return obsReply{Classified: ClassifyError(err)}
}

// obsWriteBudget 은 관측 응답 쓰기의 기한이다 - 읽지 않는 클라이언트가 응답 쓰기에서 동시 자리를 쥐지 못하게.
var obsWriteBudget = 10 * time.Second

// obsWriteDeadline 은 응답을 쓰기 직전에 쓰기 기한을 건다. 못 걸면 로그만 남긴다(응답은 이미 정해졌다).
func (s *server) obsWriteDeadline(r *http.Request, rc *http.ResponseController) {
	if err := rc.SetWriteDeadline(time.Now().Add(obsWriteBudget)); err != nil {
		s.log.WarnContext(r.Context(), "관측 응답 쓰기 기한을 못 걸었다", "error", err.Error())
	}
}

// obsRefuse 는 관측 거절을 쓴다(Retry-After 가 있으면 머리로, 쓰기 기한을 건 뒤). bodyDone 이 거짓이면 본문을 끝까지 안 읽고 답하는
// 것이다 - endUnread(첨부와 같은 처리)로 연결을 닫는 쪽에 둔다: 그러지 않으면 서버가 응답 앞에서 남은 본문을 버리려 읽어, 멈춘 · 느린
// 송신이 거절 응답과 연결을 붙든다.
func (s *server) obsRefuse(w http.ResponseWriter, r *http.Request, rc *http.ResponseController, c obsReply, bodyDone bool) {
	if !bodyDone {
		endUnread(w, rc, false)
	}
	if c.RetryAfter > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(c.RetryAfter))
	}
	s.obsWriteDeadline(r, rc)
	s.writeError(w, r, c.Classified)
}

// readObservation 은 본문을 기한 · 상한 안에서 읽고 엄격히 푼다. 실패하면 응답까지 내고 그 상태 숫자를 낸다(성공은 0 - 계측 라벨은
// obsResultOf 가 상태로 고른다: 기한을 못 건 연결은 서버 쪽 실패다). 순서가 약속이다:
//
//  1. 길이 머리가 상한을 넘으면 한 바이트도 안 읽고 413.
//  2. 읽기 기한을 못 걸면(그 연결이 기한을 모른다) 본문 전에 거절 - 멈춘 송신이 자리를 영영 쥔다.
//  3. 읽기. 끝까지(EOF) 읽은 성공에서만 기한을 푼다(남겨 두면 적재 중 연결의 배경 읽기가 기한에 걸려 요청 문맥을 끊는다). 넘침(413) ·
//     기한(408) · 읽기 오류는 endUnread 로 연결을 닫는다.
func (s *server) readObservation(w http.ResponseWriter, r *http.Request, rc *http.ResponseController) (model.ObservationPut, int) {
	var req model.ObservationPut
	tooBig := obsReply{Classified: Classified{Status: http.StatusRequestEntityTooLarge, Code: "body_too_large",
		Message: "관측 본문이 상한(8 MiB)을 넘었다", Guidance: "경로 축을 잘라 truncated 를 달고 보낸다."}}
	if r.ContentLength > model.ObsBodyMax {
		s.obsRefuse(w, r, rc, tooBig, false)
		return req, tooBig.Status
	}
	if err := rc.SetReadDeadline(time.Now().Add(s.obs.readBudget)); err != nil {
		c := ClassifyError(fmt.Errorf("관측 본문 읽기 기한을 못 걸었다: %w", err))
		s.obsRefuse(w, r, rc, obsReply{Classified: c}, false)
		s.logInternal(r, "관측 본문 읽기 기한을 못 걸었다", err)
		return req, c.Status
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, model.ObsBodyMax))
	var over *http.MaxBytesError
	var c obsReply
	switch {
	case errors.As(err, &over):
		c = tooBig
	case errors.Is(err, os.ErrDeadlineExceeded):
		c = obsReply{Classified: Classified{Status: http.StatusRequestTimeout, Code: "body_timeout", Message: "관측 본문을 기한 안에 다 받지 못했다"}}
	case err != nil:
		c = obsReply{Classified: badRequest("body_read", "관측 본문을 끝까지 읽지 못했다", "다음 계기에 새로 채집해 보낸다.")}
	}
	if err != nil {
		s.obsRefuse(w, r, rc, c, false)
		return req, c.Status
	}
	if err := rc.SetReadDeadline(time.Time{}); err != nil {
		s.log.WarnContext(r.Context(), "관측 본문 읽기 기한을 풀지 못했다", "error", err.Error())
	}
	// 해석 · 입력 글 규칙(nulesc - 다른 쓰기의 checkInput 과 같은 함수)의 거절도 관측의 응답 길(쓰기 기한)로 낸다.
	req, err = judge.DecodeObservation(body)
	if err != nil {
		c := classifyObsDecode(err)
		if c.Internal {
			s.logInternal(r, "관측 본문 입력 검사 실패", err)
		}
		s.obsRefuse(w, r, rc, obsReply{Classified: c}, true)
		return req, c.Status
	}
	return req, 0
}

// DecodeObservation 은 관측 본문을 엄격히 푼다 - judge.DecodeObservation(기기의 송신 인코더와 같은 함수)을 부르고 거절을 응답 분류로
// 옮긴다(classifyObsDecode).
func DecodeObservation(body []byte, dst *model.ObservationPut) (Classified, bool) {
	put, err := judge.DecodeObservation(body)
	if err != nil {
		return classifyObsDecode(err), false
	}
	*dst = put
	return Classified{}, true
}

// classifyObsDecode 는 해석 거절을 응답으로 옮긴다: 해석 거절(*judge.ObsDecodeError)은 400 그 코드, 입력 글 규칙(nulesc) 거절은 공통 분류다.
func classifyObsDecode(err error) Classified {
	var de *judge.ObsDecodeError
	if errors.As(err, &de) {
		return badRequest(de.Code, de.Message, de.Guidance)
	}
	return ClassifyError(err)
}

// 관측 결과 라벨(flightdeck_obs_put_total{result}). 늘 전부 낸다(0 과 「안 잰다」를 안 섞는다).
const (
	obsAccepted    = "accepted"
	obsStale       = "stale"
	obsUnchanged   = "unchanged"
	obsRefused     = "refused" // 4xx(꼴 · 없는 프로젝트 · 자격 사라짐 · seq 재사용)
	obsForbidden   = "forbidden"
	obsRateLimited = "rate_limited"
	obsBusy        = "busy"
	obsFailed      = "failed" // 5xx(판 다름 · 잠금 · 내부)
)

var obsResults = []string{obsAccepted, obsStale, obsUnchanged, obsRefused, obsForbidden, obsRateLimited, obsBusy, obsFailed}

// obsResultOf 는 거절 응답의 상태 숫자를 결과 라벨로 옮긴다 - 본문 읽기(readObservation)와 서비스(obsTrace)가 같은 규칙을 쓴다. 한도 ·
// 자리(429)는 처리기가 따로 이름 붙인다.
func obsResultOf(status int) string {
	switch {
	case status == http.StatusForbidden:
		return obsForbidden
	case status >= 500:
		return obsFailed
	}
	return obsRefused
}

// ObsMetrics 는 관측 표면의 계측이다. 두 나이를 이름으로 가른다: SendDelay 는 기기가 보고한 송신 전 대기(age_ms), AgeAtLoad 는 서버가 적재를
// 시작할 때의 관측 나이(송신 전 대기 + 본문 읽기 + 잠금 대기)다.
type ObsMetrics struct {
	Put         map[string]uint64
	Dropped     map[string]uint64 // 버린 답(까닭별 - judge.ObsDrop*)
	WantUnknown uint64
	SendDelay   store.LockWait
	AgeAtLoad   store.LockWait
}

func (m *metrics) obsPut(result string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.snap.Obs.Put == nil {
		m.snap.Obs.Put = map[string]uint64{}
	}
	m.snap.Obs.Put[result]++
}

// obsTrace 는 서비스까지 간 관측 한 건을 센다.
func (m *metrics) obsTrace(tr service.ObsTrace, err error, budgetOut bool) {
	result := tr.Result
	if err != nil {
		result = obsResultOf(ClassifyObsError(err, budgetOut).Status)
	}
	m.obsPut(result)
	m.mu.Lock()
	defer m.mu.Unlock()
	if err == nil {
		m.snap.Obs.SendDelay.Observe(tr.SendDelay.Seconds())
	}
	if tr.Loaded {
		m.snap.Obs.AgeAtLoad.Observe(tr.AgeAtLoad.Seconds())
	}
	if tr.WantUnknown {
		m.snap.Obs.WantUnknown++
	}
	for why, n := range tr.Dropped {
		if m.snap.Obs.Dropped == nil {
			m.snap.Obs.Dropped = map[string]uint64{}
		}
		m.snap.Obs.Dropped[why] += uint64(n)
	}
}

// renderObs 는 관측 계측을 쓴다.
func renderObs(b *strings.Builder, o ObsMetrics) {
	b.WriteString("# HELP flightdeck_obs_put_total 관측 올리기 결과 수(결과별)\n# TYPE flightdeck_obs_put_total counter\n")
	for _, r := range obsResults {
		fmt.Fprintf(b, "flightdeck_obs_put_total{result=%q} %d\n", r, o.Put[r])
	}
	b.WriteString("# HELP flightdeck_obs_answers_dropped_total 발급하지 않았거나 만료된 물음이라 버린 답 수(까닭별)\n" +
		"# TYPE flightdeck_obs_answers_dropped_total counter\n")
	for _, why := range []string{judge.ObsDropNotIssued, judge.ObsDropExpired} {
		fmt.Fprintf(b, "flightdeck_obs_answers_dropped_total{why=%q} %d\n", why, o.Dropped[why])
	}
	b.WriteString("# HELP flightdeck_obs_want_unknown_total 적재는 됐지만 want 를 못 지어 want_unknown 으로 답한 수\n" +
		"# TYPE flightdeck_obs_want_unknown_total counter\n")
	fmt.Fprintf(b, "flightdeck_obs_want_unknown_total %d\n", o.WantUnknown)
	b.WriteString("# HELP flightdeck_obs_send_delay_seconds 기기가 보고한 송신 전 대기(age_ms) - 서버가 판정할 때의 관측 나이가 아니다\n")
	b.WriteString("# TYPE flightdeck_obs_send_delay_seconds histogram\n")
	writeHistogram(b, "flightdeck_obs_send_delay_seconds", "", o.SendDelay)
	b.WriteString("# HELP flightdeck_obs_age_at_load_seconds 서버가 적재를 시작할 때의 관측 나이(송신 전 대기 + 본문 읽기 + 잠금 대기)\n")
	b.WriteString("# TYPE flightdeck_obs_age_at_load_seconds histogram\n")
	writeHistogram(b, "flightdeck_obs_age_at_load_seconds", "", o.AgeAtLoad)
}

// handleGetObsShadow 는 관측 그림자 합산 · 판정이다(GET /api/v1/observations/shadow?project=P&days=N&until=RFC3339). 첫 문장이 인가다
// (계정에 묶인 관리자만 - 전환 단계의 공용 토큰 · 무인증은 403). 원장을 쓰지 않는다. 응답은 지문 · 개수 · 닫힌 코드뿐이다(원문 없음).
func (s *server) handleGetObsShadow(w http.ResponseWriter, r *http.Request) {
	if v := service.CanReadObsShadow(principal(r)); !v.OK {
		s.writeError(w, r, forbidden(CodeObsShadowForbidden, v.Reason, "관리자 계정의 기기 토큰으로 읽는다(fd login 뒤 fd doctor --observations)."))
		return
	}
	q := r.URL.Query()
	in := service.ObsShadowQuery{Project: q.Get("project")}
	if d := q.Get("days"); d != "" {
		n, err := strconv.Atoi(d)
		if err != nil || n < 1 {
			s.writeError(w, r, badRequest("invalid_days", "days 는 1~"+strconv.Itoa(judge.ShadowReadDaysMax)+" 의 정수다", ""))
			return
		}
		in.Days = n
	}
	if u := q.Get("until"); u != "" {
		t, err := time.Parse(time.RFC3339, u)
		if err != nil {
			s.writeError(w, r, badRequest("invalid_until", "until 은 RFC3339 시각이다", ""))
			return
		}
		in.Until = t
	}
	if s.st == nil {
		s.writeError(w, r, noLedger)
		return
	}
	sum, err := s.svc.ObsShadowSummary(r.Context(), in)
	if errors.Is(err, service.ErrObsShadowQuery) {
		s.writeError(w, r, badRequest("invalid_query", clip(err.Error(), 200), "project 는 필수, days 는 1~14 다."))
		return
	}
	if err != nil {
		s.fail(w, r, err)
		return
	}
	s.writeJSON(w, r, http.StatusOK, sum)
}

// CodeObsShadowForbidden 은 관측 그림자 읽기 거절(403)의 기계 갈래다.
const CodeObsShadowForbidden = "obs_shadow_forbidden"
