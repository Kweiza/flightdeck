package api

import (
	"bytes"
	"context"
	"encoding/json"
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

// JudgeOwnBodyWrite 는 이 요청이 「본문을 처리기가 스스로 읽는 쓰기」인가다 - 멱등 미들웨어(본문 1 MiB · Idempotency-Key)를 건너뛰는
// 경로를 고르는 판정 하나다. 순수 함수다. 정확히 둘이다: 첨부 올리기(PUT /api/v1/attachments/<한 마디>)와 관측 올리기(PUT 의 이스케이프된
// 경로가 글자 그대로 model.ObservationsPath). 꼬리 `/` · 깊은 마디 · 이스케이프한 글자 · 다른 메서드는 거짓이다.
func JudgeOwnBodyWrite(method, escapedPath string) bool {
	if method == http.MethodPut && escapedPath == model.ObservationsPath {
		return true
	}
	return judgeAttachmentUpload(method, escapedPath)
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
	received := s.svc.Now() // 본문을 읽기 전 - 본문 읽기 · 잠금 대기는 관측 나이에 든다(observed_at 을 늦추지 않는다)
	p := principal(r)
	if v := service.CanPutObservation(p); !v.OK {
		s.met.obsPut(obsForbidden)
		s.fail(w, r, &service.ObsForbiddenError{Reason: v.Reason})
		return
	}
	if !s.obs.rate.allow(p.MachineID) {
		s.met.obsPut(obsRateLimited)
		w.Header().Set("Retry-After", strconv.Itoa(obsRetryAfterS))
		s.writeError(w, r, Classified{Status: http.StatusTooManyRequests, Code: "obs_rate_limited",
			Message: "이 기기의 관측이 분당 한도를 넘었다", Guidance: "버리고 다음 계기에 새로 채집한다(아웃박스에 쌓지 않는다)."})
		return
	}
	release, ok := s.obs.take(p.MachineID)
	if !ok {
		s.met.obsPut(obsBusy)
		w.Header().Set("Retry-After", strconv.Itoa(obsRetryAfterS))
		s.writeError(w, r, Classified{Status: http.StatusTooManyRequests, Code: "obs_busy",
			Message: "관측 적재 자리가 다 찼다", Guidance: "Retry-After 뒤 새로 채집해 보낸다."})
		return
	}
	defer release()
	req, ok := s.readObservation(w, r)
	if !ok {
		s.met.obsPut(obsRefused)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), s.obs.loadBudget)
	defer cancel()
	out, tr, err := s.svc.PutObservation(ctx, req, received)
	s.met.obsTrace(tr, err)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	s.writeJSON(w, r, http.StatusOK, out)
}

// readObservation 은 본문을 기한 · 상한 안에서 읽고 엄격히 푼다. 실패하면 응답까지 내고 거짓이다. 읽기 기한은 다 읽은 뒤 풀어 둔다 - 남겨
// 두면 적재 중 연결의 배경 읽기가 기한에 걸려 요청 문맥을 끊는다.
func (s *server) readObservation(w http.ResponseWriter, r *http.Request) (model.ObservationPut, bool) {
	var req model.ObservationPut
	rc := http.NewResponseController(w)
	if err := rc.SetReadDeadline(time.Now().Add(s.obs.readBudget)); err != nil && !errors.Is(err, http.ErrNotSupported) {
		s.fail(w, r, err)
		return req, false
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, model.ObsBodyMax))
	if err := rc.SetReadDeadline(time.Time{}); err != nil && !errors.Is(err, http.ErrNotSupported) {
		s.log.WarnContext(r.Context(), "관측 본문 읽기 기한을 풀지 못했다", "error", err.Error())
	}
	var tooBig *http.MaxBytesError
	switch {
	case errors.As(err, &tooBig):
		s.writeError(w, r, Classified{Status: http.StatusRequestEntityTooLarge, Code: "body_too_large",
			Message: "관측 본문이 상한(8 MiB)을 넘었다", Guidance: "경로 축을 잘라 truncated 를 달고 보낸다."})
		return req, false
	case errors.Is(err, os.ErrDeadlineExceeded):
		s.writeError(w, r, Classified{Status: http.StatusRequestTimeout, Code: "body_timeout", Message: "관측 본문을 기한 안에 다 받지 못했다"})
		return req, false
	case err != nil:
		s.writeError(w, r, badRequest("body_read", "관측 본문을 끝까지 읽지 못했다", "다음 계기에 새로 채집해 보낸다."))
		return req, false
	}
	if c, ok := DecodeObservation(body, &req); !ok {
		s.writeError(w, r, c)
		return req, false
	}
	return req, s.checkInput(w, r, body, &req)
}

// DecodeObservation 은 관측 본문을 엄격히 푼다. 순수 함수다: JSON 객체 하나(첫 글자가 `{`), 모르는 칸 거절(중첩 포함 - model.Field 가 같은
// 규칙으로 푼다), 객체 뒤에는 공백만. 거절이면 응답 분류와 거짓이다.
func DecodeObservation(body []byte, dst *model.ObservationPut) (Classified, bool) {
	trimmed := bytes.TrimLeft(body, " \t\r\n")
	if len(trimmed) == 0 {
		return badRequest("empty_body", "요청 본문이 비었다", "JSON 객체 하나를 실어라."), false
	}
	if trimmed[0] != '{' {
		return badRequest("bad_json", "관측 본문은 JSON 객체 하나여야 한다", ""), false
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return badRequest("bad_json", "관측 본문을 읽을 수 없다(모르는 칸 · 타입 틀림 포함)", "칸 이름과 타입을 확인해라."), false
	}
	if len(bytes.TrimLeft(body[dec.InputOffset():], " \t\r\n")) > 0 {
		return badRequest("trailing_data", "관측 객체 뒤에 다른 글이 붙었다", "JSON 객체 하나만 싣는다."), false
	}
	return Classified{}, true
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
func (m *metrics) obsTrace(tr service.ObsTrace, err error) {
	result := tr.Result
	if err != nil {
		result = obsRefused
		if c := ClassifyError(err); c.Status == http.StatusForbidden {
			result = obsForbidden
		} else if c.Status >= 500 {
			result = obsFailed
		}
	}
	m.obsPut(result)
	m.mu.Lock()
	defer m.mu.Unlock()
	if err == nil {
		m.snap.Obs.SendDelay.Observe(tr.SendDelay.Seconds())
	}
	if tr.AgeAtLoad > 0 {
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
