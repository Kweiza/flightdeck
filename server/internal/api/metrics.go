package api

import (
	"fmt"
	"maps"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/board"
	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/service"
	"github.com/kweiza/flightdeck/internal/store"
)

// /metrics — 프로메테우스 텍스트 포맷을 직접 쓴다(의존성 0).
//
// 라벨은 **패턴 문자열**만 쓴다. 실제 경로를 라벨에 넣으면 항목 id·세션 id 가
// 그대로 시계열 이름이 되어 카디널리티가 요청 수만큼 늘고, 동시에
// 인증 없이 열려 있는 표면으로 도메인 좌표가 새어 나간다.

// RequestKey 는 요청 카운터의 라벨 조합이다.
type RequestKey struct {
	Route  string
	Status int
}

// MetricsSnapshot 은 어느 시점의 계측 값 전부다.
//
// 렌더링을 **스냅숏의 순수 함수**로 두는 이유: 잠금을 쥔 채 문자열을 만들면
// 시험이 그 출력을 직접 만들 수 없고, 그러면 포맷 단정이 서버를 띄워야만 가능해진다.
type MetricsSnapshot struct {
	Requests      map[RequestKey]uint64
	DurationSum   map[string]float64
	DurationCount map[string]uint64
	Unauthorized  uint64
	RateLimited   uint64
	Panics        uint64
	IdemReplays   uint64
	IdemConflicts uint64
	SSEDropped    uint64
	SSESubs       int

	// TransportRefused 는 전송 관문(withTransport)이 거절한 요청 수를 이유 코드(auth.TransportCodes)별로 센 것이다. 401 · 429 처럼
	// 로그 줄이 없는 축이라 이것이 정본이다. 주소 · Host 는 라벨에 안 싣는다.
	TransportRefused map[string]uint64

	// Principals 는 게이트를 지난 요청 수를 그 주체 갈래(auth.Kind)별로 센 것이다. 계정 단계로 좁히기 전에 「아직 공용 토큰(shared) ·
	// 무인증(anonymous)으로 오는 요청이 있나」를 서버 쪽에서 보는 보조 축이다 - 이 프로세스가 뜬 뒤부터이고, 0 이 늘지 않는 것은 쉬고
	// 있는 옛 MCP(다음 호출에 공용 토큰을 실을 것)까지 증명하지 않는다. 숫자만이다(토큰 · 계정 · 기기는 라벨에 안 싣는다).
	Principals map[auth.Kind]uint64

	// 세션 카드 파생 — **요청 지표와 다른 축이다.** 그쪽은 라우트별 총 시간이고
	// 이쪽은 그중 git 저장소 전수 훑기가 먹은 몫이라, 둘을 겹쳐 봐야
	// "느린 것이 파생인가 다른 것인가"가 갈린다.
	//
	// 이 축이 없던 동안 MCP 꼬리가 도구 호출마다 이 파생을 한 번씩 더 돌렸는데
	// 그 사실이 **어느 화면에도 안 떴다.** 계측이 없으면 비용이 존재하지 않는 것처럼 보인다.
	DeriveRuns    uint64
	DeriveCards   uint64
	DeriveSeconds float64

	// BoardUnfilled 는 서버 보드의 사람 축 못 채움 게이지다(축 이름 -> 수, service.BoardUnfilled - 프로젝트마다 마지막 칸반의 열린 진행 중
	// 카드에서 원장 · 관측이 채웠어야 하는 작업 중 사용자 축, board.OwedUnfilled). V2 는 모든 축이 0 이다. 축은 board.OwedAxes 로 고정이라
	// 못 채운 적이 없는 축도 0 으로 그린다.
	BoardUnfilled map[string]int

	// DB 는 저장 계층의 잠금 대기 · 연결 풀 대기다. 쓰기가 전역 잠금 하나에서 한 줄로 서므로, 느려질 때
	// 「잠금 줄이 길다」와 「연결이 모자라다」를 가르는 축이 이것이다(SQLite 때 BUSY 횟수의 자리).
	// 영값이면(조립에 store 가 없는 시험) 0 으로 그린다.
	DB store.DBStats

	// Stream 은 기기 스트림(GET /api/v1/stream)의 계측이다.
	Stream StreamMetrics

	// Obs 는 관측 올리기(PUT /api/v1/observations)의 계측이다.
	Obs ObsMetrics

	// ObsShadow 는 관측 그림자의 기동 뒤 누계다(service.ObsShadowMetrics - 꺼져 있으면 영값). 라벨은 닫힌 목록뿐이다(프로젝트 · 기기 · 경로 없음).
	ObsShadow service.ObsShadowMetrics
}

// StreamMetrics 는 기기 스트림의 계측이다. 히스토그램은 잠금 대기와 같은 칸(store.LockWaitBuckets)이다.
type StreamMetrics struct {
	// Devices 는 기기 스트림 자리 수다(반환 전 처리기 - gauge).
	Devices int
	// Closes 는 닫힘 사유별 수다(streamCloseReasons).
	Closes map[string]uint64
	// Evictions 는 같은 기기의 상한을 넘어 민 수다(밀기 - 따로 센다).
	Evictions uint64
	// Refused 는 머리 전 503 거절 수다(streamRefusals).
	Refused map[string]uint64
	// Events 는 낸 프레임 수다(notify · resync).
	Events map[string]uint64
	// SignalFlush 는 커밋 뒤 신호 → 그 깨움이 낸 첫 프레임 flush 까지다(이름 그대로 - 행 커밋 → flush 가 아니다, 초기 재생은 표본 밖).
	SignalFlush store.LockWait
	// DBAcquire 는 스트림 DB 일의 자리 얻기(세마포어 대기 + 연결 획득)다.
	DBAcquire store.LockWait
}

// RenderMetrics 는 스냅숏을 프로메테우스 텍스트 포맷으로 옮긴다. 순수 함수다.
//
// 출력 순서를 정렬해 고정한다 — 맵 순회 순서가 그대로 나가면 같은 상태에서
// 매번 다른 문서가 나오고, 그러면 시험이 diff 로 단정할 수 없다.
func RenderMetrics(s MetricsSnapshot) string {
	var b strings.Builder

	b.WriteString("# HELP flightdeck_requests_total 게이트를 통과한 요청 수(라우트 패턴·상태코드별)\n")
	b.WriteString("# TYPE flightdeck_requests_total counter\n")
	keys := make([]RequestKey, 0, len(s.Requests))
	for k := range s.Requests {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].Route != keys[j].Route {
			return keys[i].Route < keys[j].Route
		}
		return keys[i].Status < keys[j].Status
	})
	for _, k := range keys {
		fmt.Fprintf(&b, "flightdeck_requests_total{route=\"%s\",status=\"%d\"} %d\n",
			escapeLabel(k.Route), k.Status, s.Requests[k])
	}

	b.WriteString("# HELP flightdeck_request_duration_seconds 처리 시간 합과 건수(라우트 패턴별)\n")
	b.WriteString("# TYPE flightdeck_request_duration_seconds summary\n")
	routes := make([]string, 0, len(s.DurationCount))
	for r := range s.DurationCount {
		routes = append(routes, r)
	}
	sort.Strings(routes)
	for _, r := range routes {
		fmt.Fprintf(&b, "flightdeck_request_duration_seconds_sum{route=\"%s\"} %.6f\n",
			escapeLabel(r), s.DurationSum[r])
		fmt.Fprintf(&b, "flightdeck_request_duration_seconds_count{route=\"%s\"} %d\n",
			escapeLabel(r), s.DurationCount[r])
	}

	// ★ 아래 넷은 액세스 로그에 줄이 안 남는 축이다.
	//   401·429 를 건별로 로그에 남기면 초과 트래픽이 그대로 로그 증폭이 되므로,
	//   그 축의 **유일한 원천**이 이 카운터다. 여기서 빠지면 관측이 통째로 사라진다.
	for _, m := range []struct {
		name, help string
		val        uint64
	}{
		{"flightdeck_unauthorized_total", "인증 게이트에서 거절된 요청 수(로그 줄 없음)", s.Unauthorized},
		{"flightdeck_rate_limited_total", "한도 초과로 거절된 요청 수(로그 줄 없음)", s.RateLimited},
		{"flightdeck_panics_total", "핸들러 패닉 수", s.Panics},
		{"flightdeck_idempotent_replays_total", "같은 Idempotency-Key 로 재생한 응답 수", s.IdemReplays},
		{"flightdeck_idempotent_conflicts_total", "같은 키에 다른 요청이 와서 거절한 수", s.IdemConflicts},
		{"flightdeck_sse_dropped_total", "구독자 버퍼가 차서 버린 이벤트 수", s.SSEDropped},
	} {
		fmt.Fprintf(&b, "# HELP %s %s\n# TYPE %s counter\n%s %d\n", m.name, m.help, m.name, m.name, m.val)
	}

	b.WriteString("# HELP flightdeck_transport_refused_total 전송 정책(FD_TLS)이 자격증명을 보기 전에 거절한 요청 수(이유별 - 로그 줄 없음)\n")
	b.WriteString("# TYPE flightdeck_transport_refused_total counter\n")
	for _, code := range transportCodesOf(s.TransportRefused) {
		fmt.Fprintf(&b, "flightdeck_transport_refused_total{reason=\"%s\"} %d\n", escapeLabel(code), s.TransportRefused[code])
	}

	b.WriteString("# HELP flightdeck_session_card_derives_total 세션 카드 파생을 돌린 횟수(git 저장소 전수 훑기)\n")
	b.WriteString("# TYPE flightdeck_session_card_derives_total counter\n")
	fmt.Fprintf(&b, "flightdeck_session_card_derives_total %d\n", s.DeriveRuns)
	b.WriteString("# HELP flightdeck_session_cards_total 그 파생이 훑은 세션 수 누계\n")
	b.WriteString("# TYPE flightdeck_session_cards_total counter\n")
	fmt.Fprintf(&b, "flightdeck_session_cards_total %d\n", s.DeriveCards)
	b.WriteString("# HELP flightdeck_session_card_derive_seconds_total 그 파생에 든 시간 합\n")
	b.WriteString("# TYPE flightdeck_session_card_derive_seconds_total counter\n")
	fmt.Fprintf(&b, "flightdeck_session_card_derive_seconds_total %.6f\n", s.DeriveSeconds)

	b.WriteString("# HELP flightdeck_board_people_unfilled 프로젝트마다 마지막 칸반의 열린 진행 중 카드에서 채웠어야 하는데 못 채운 작업 중 사용자 축의 수(축별 - 화면은 「미확인」)\n")
	b.WriteString("# TYPE flightdeck_board_people_unfilled gauge\n")
	for _, axis := range board.OwedAxes {
		fmt.Fprintf(&b, "flightdeck_board_people_unfilled{axis=%q} %d\n", axis, s.BoardUnfilled[axis])
	}

	b.WriteString("# HELP flightdeck_principal_requests_total 게이트를 지난 요청 수(주체 갈래별 - 이 프로세스가 뜬 뒤부터)\n")
	b.WriteString("# TYPE flightdeck_principal_requests_total counter\n")
	for _, k := range principalKindsOf(s.Principals) {
		fmt.Fprintf(&b, "flightdeck_principal_requests_total{kind=\"%s\"} %d\n", escapeLabel(string(k)), s.Principals[k])
	}

	renderDBStats(&b, s.DB)
	renderStream(&b, s.Stream)
	renderObs(&b, s.Obs)
	renderObsShadow(&b, s.ObsShadow)

	b.WriteString("# HELP flightdeck_sse_subscribers 지금 붙어 있는 SSE 구독자 수\n")
	b.WriteString("# TYPE flightdeck_sse_subscribers gauge\n")
	fmt.Fprintf(&b, "flightdeck_sse_subscribers %d\n", s.SSESubs)

	return b.String()
}

// principalKindsOf 는 쓸 갈래 순서다: auth.Kinds 전부(안 온 갈래가 빠지면 0 과 「안 잰다」가 섞인다), 그 밖에 센 갈래가 있으면 이름 순으로 뒤에.
func principalKindsOf(m map[auth.Kind]uint64) []auth.Kind {
	out := append([]auth.Kind(nil), auth.Kinds...)
	var extra []auth.Kind
	for k := range m {
		if !slices.Contains(auth.Kinds, k) {
			extra = append(extra, k)
		}
	}
	sort.Slice(extra, func(i, j int) bool { return extra[i] < extra[j] })
	return append(out, extra...)
}

// transportCodesOf 는 쓸 이유 순서다: auth.TransportCodes 전부(안 온 이유가 빠지면 0 과 「안 잰다」가 섞인다), 그 밖에 센 이유가 있으면
// 이름 순으로 뒤에(principalKindsOf 와 같은 규칙).
func transportCodesOf(m map[string]uint64) []string {
	out := auth.TransportCodes()
	var extra []string
	for k := range m {
		if !slices.Contains(auth.TransportCodes(), k) {
			extra = append(extra, k)
		}
	}
	sort.Strings(extra)
	return append(out, extra...)
}

// writeHistogram 은 칸(store.LockWaitBuckets) 히스토그램 하나의 줄들이다. label 은 `lock="global"` 꼴이고 비면 라벨이 없다.
func writeHistogram(b *strings.Builder, name, label string, w store.LockWait) {
	pre, suf := "{", "}"
	if label != "" {
		pre, suf = "{"+label+",", "{"+label+"}"
	} else {
		suf = ""
	}
	var cum uint64
	for i, le := range store.LockWaitBuckets {
		cum += w.Buckets[i]
		fmt.Fprintf(b, "%s_bucket%sle=\"%s\"} %d\n", name, pre, strconv.FormatFloat(le, 'g', -1, 64), cum)
	}
	fmt.Fprintf(b, "%s_bucket%sle=\"+Inf\"} %d\n", name, pre, w.Count)
	fmt.Fprintf(b, "%s_sum%s %.6f\n", name, suf, w.Sum)
	fmt.Fprintf(b, "%s_count%s %d\n", name, suf, w.Count)
}

// renderDBStats 는 잠금 대기 히스토그램(공간별) · 트랜잭션 시작 · 잠금 못 얻음 · 연결 풀 대기를 쓴다.
// 공간은 store.LockSpaces 전부를 늘 쓴다 - 안 쓴 공간이 빠지면 0 과 「안 잰다」가 섞인다.
func renderDBStats(b *strings.Builder, d store.DBStats) {
	spaces := store.LockSpaces()
	b.WriteString("# HELP flightdeck_tx_lock_wait_seconds 쓰기 트랜잭션이 잠금을 받기까지 기다린 시간(잠금 공간별)\n")
	b.WriteString("# TYPE flightdeck_tx_lock_wait_seconds histogram\n")
	for _, sp := range spaces {
		writeHistogram(b, "flightdeck_tx_lock_wait_seconds", `lock="`+escapeLabel(string(sp))+`"`, d.Locks[sp])
	}
	b.WriteString("# HELP flightdeck_db_begin_seconds 트랜잭션 시작(풀에서 연결 받기 + BEGIN 왕복)에 든 시간(종류별) - 풀 대기의 위 경계다\n")
	b.WriteString("# TYPE flightdeck_db_begin_seconds histogram\n")
	for _, k := range store.TxKinds() {
		writeHistogram(b, "flightdeck_db_begin_seconds", `tx="`+k+`"`, d.Begins[k])
	}
	b.WriteString("# HELP flightdeck_tx_lock_not_acquired_total 잠금을 못 얻고 실패한 쓰기 트랜잭션 수(잠금 공간별). " +
		"대기 상한 초과와 SQLite 의 교착 회피 즉시 반환을 함께 센다\n")
	b.WriteString("# TYPE flightdeck_tx_lock_not_acquired_total counter\n")
	for _, sp := range spaces {
		fmt.Fprintf(b, "flightdeck_tx_lock_not_acquired_total{lock=\"%s\"} %d\n", escapeLabel(string(sp)), d.Locks[sp].NotAcquired)
	}
	b.WriteString("# HELP flightdeck_db_pool_waits_total 연결 풀에서 연결을 기다린 횟수\n")
	b.WriteString("# TYPE flightdeck_db_pool_waits_total counter\n")
	fmt.Fprintf(b, "flightdeck_db_pool_waits_total %d\n", d.PoolWaits)
	b.WriteString("# HELP flightdeck_db_pool_wait_seconds_total 연결 풀에서 연결을 기다린 시간 합\n")
	b.WriteString("# TYPE flightdeck_db_pool_wait_seconds_total counter\n")
	fmt.Fprintf(b, "flightdeck_db_pool_wait_seconds_total %.6f\n", d.PoolWaitSeconds)
}

// renderStream 은 기기 스트림의 계측이다.
func renderStream(b *strings.Builder, s StreamMetrics) {
	b.WriteString("# HELP flightdeck_device_streams 지금 열린 기기 스트림 수(반환 전 처리기까지)\n")
	b.WriteString("# TYPE flightdeck_device_streams gauge\n")
	fmt.Fprintf(b, "flightdeck_device_streams %d\n", s.Devices)
	b.WriteString("# HELP flightdeck_device_stream_closes_total 닫힌 기기 스트림 수(사유별)\n")
	b.WriteString("# TYPE flightdeck_device_stream_closes_total counter\n")
	for _, r := range streamCloseReasons {
		fmt.Fprintf(b, "flightdeck_device_stream_closes_total{reason=%q} %d\n", r, s.Closes[r])
	}
	b.WriteString("# HELP flightdeck_device_stream_evictions_total 같은 기기의 상한을 넘어 민 기기 스트림 수\n")
	b.WriteString("# TYPE flightdeck_device_stream_evictions_total counter\n")
	fmt.Fprintf(b, "flightdeck_device_stream_evictions_total %d\n", s.Evictions)
	b.WriteString("# HELP flightdeck_device_stream_refused_total 머리 전에 503 으로 거절한 기기 스트림 수(사유별)\n")
	b.WriteString("# TYPE flightdeck_device_stream_refused_total counter\n")
	for _, r := range streamRefusals {
		fmt.Fprintf(b, "flightdeck_device_stream_refused_total{reason=%q} %d\n", r, s.Refused[r])
	}
	b.WriteString("# HELP flightdeck_device_stream_events_total 기기 스트림이 낸 프레임 수(종류별)\n")
	b.WriteString("# TYPE flightdeck_device_stream_events_total counter\n")
	for _, k := range streamEventKinds {
		fmt.Fprintf(b, "flightdeck_device_stream_events_total{kind=%q} %d\n", k, s.Events[k])
	}
	b.WriteString("# HELP flightdeck_device_stream_signal_flush_seconds 커밋 뒤 신호에서 그 깨움이 낸 첫 프레임 flush 까지(행 커밋 → flush 가 아니다)\n")
	b.WriteString("# TYPE flightdeck_device_stream_signal_flush_seconds histogram\n")
	writeHistogram(b, "flightdeck_device_stream_signal_flush_seconds", "", s.SignalFlush)
	b.WriteString("# HELP flightdeck_device_stream_db_acquire_seconds 기기 스트림 DB 일의 자리 얻기(세마포어 대기 + 연결 획득)\n")
	b.WriteString("# TYPE flightdeck_device_stream_db_acquire_seconds histogram\n")
	writeHistogram(b, "flightdeck_device_stream_db_acquire_seconds", "", s.DBAcquire)
}

// escapeLabel 은 라벨 값을 노출 포맷 규칙대로 이스케이프한다. 순수 함수다.
// 역슬래시·큰따옴표·개행 셋만 규칙에 있다.
func escapeLabel(v string) string {
	return strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`).Replace(v)
}

// metrics 는 잠금이 붙은 누산기다.
type metrics struct {
	mu   sync.Mutex
	snap MetricsSnapshot
}

func newMetrics() *metrics {
	return &metrics{snap: MetricsSnapshot{
		Requests:      map[RequestKey]uint64{},
		DurationSum:   map[string]float64{},
		DurationCount: map[string]uint64{},
		Principals:    map[auth.Kind]uint64{},

		TransportRefused: map[string]uint64{},
	}}
}

// observe 는 게이트를 통과한 요청 1건을 센다.
func (m *metrics) observe(route string, status int, seconds float64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.snap.Requests[RequestKey{Route: route, Status: status}]++
	m.snap.DurationSum[route] += seconds
	m.snap.DurationCount[route]++
}

func (m *metrics) incUnauthorized() { m.mu.Lock(); m.snap.Unauthorized++; m.mu.Unlock() }
func (m *metrics) incRateLimited()  { m.mu.Lock(); m.snap.RateLimited++; m.mu.Unlock() }
func (m *metrics) incPanic()        { m.mu.Lock(); m.snap.Panics++; m.mu.Unlock() }
func (m *metrics) incReplay()       { m.mu.Lock(); m.snap.IdemReplays++; m.mu.Unlock() }
func (m *metrics) incConflict()     { m.mu.Lock(); m.snap.IdemConflicts++; m.mu.Unlock() }

// incTransportRefused 는 전송 관문이 거절한 요청 1건을 그 이유 코드로 센다.
func (m *metrics) incTransportRefused(code string) {
	m.mu.Lock()
	m.snap.TransportRefused[code]++
	m.mu.Unlock()
}

// incPrincipal 은 게이트를 지난 요청 1건을 그 주체 갈래로 센다.
func (m *metrics) incPrincipal(k auth.Kind) { m.mu.Lock(); m.snap.Principals[k]++; m.mu.Unlock() }

// incIn 은 계수 지도의 k 를 하나 올린다(지도는 처음 쓸 때 만든다). 잠금은 부른 쪽이 쥔다.
func incIn(m *map[string]uint64, k string) {
	if *m == nil {
		*m = map[string]uint64{}
	}
	(*m)[k]++
}

// 기기 스트림 계측.
func (m *metrics) streamClosed(reason string) {
	m.mu.Lock()
	incIn(&m.snap.Stream.Closes, reason)
	m.mu.Unlock()
}

func (m *metrics) streamRefused(reason string) {
	m.mu.Lock()
	incIn(&m.snap.Stream.Refused, reason)
	m.mu.Unlock()
}

func (m *metrics) streamEvent(kind string) {
	m.mu.Lock()
	incIn(&m.snap.Stream.Events, kind)
	m.mu.Unlock()
}

func (m *metrics) streamEvicted(n int) {
	m.mu.Lock()
	m.snap.Stream.Evictions += uint64(n)
	m.mu.Unlock()
}

func (m *metrics) streamFlushed(d time.Duration) {
	m.mu.Lock()
	m.snap.Stream.SignalFlush.Observe(d.Seconds())
	m.mu.Unlock()
}

func (m *metrics) streamAcquired(d time.Duration) {
	m.mu.Lock()
	m.snap.Stream.DBAcquire.Observe(d.Seconds())
	m.mu.Unlock()
}

// transportRefused 는 전송 거절 계수(이유 코드 → 수)의 사본이다 - 관리 화면의 설정 표가 읽는다(transportSettings). /metrics 의 snapshot 과
// 같은 잠금 · 같은 맵이라 두 표면의 수가 갈리지 않는다.
func (m *metrics) transportRefused() map[string]uint64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return maps.Clone(m.snap.TransportRefused)
}

// snapshot 은 렌더링에 넘길 값 사본이다. 맵을 복사하지 않으면
// 렌더링 중에 다른 요청이 같은 맵을 쓴다.
func (m *metrics) snapshot(sseSubs int, sseDropped uint64) MetricsSnapshot {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := MetricsSnapshot{
		Requests:      make(map[RequestKey]uint64, len(m.snap.Requests)),
		DurationSum:   make(map[string]float64, len(m.snap.DurationSum)),
		DurationCount: make(map[string]uint64, len(m.snap.DurationCount)),
		Principals:    make(map[auth.Kind]uint64, len(m.snap.Principals)),

		TransportRefused: make(map[string]uint64, len(m.snap.TransportRefused)),
		Unauthorized:     m.snap.Unauthorized,
		RateLimited:      m.snap.RateLimited,
		Panics:           m.snap.Panics,
		IdemReplays:      m.snap.IdemReplays,
		IdemConflicts:    m.snap.IdemConflicts,
		SSEDropped:       sseDropped,
		SSESubs:          sseSubs,
		Stream: StreamMetrics{Closes: maps.Clone(m.snap.Stream.Closes), Evictions: m.snap.Stream.Evictions,
			Refused: maps.Clone(m.snap.Stream.Refused), Events: maps.Clone(m.snap.Stream.Events),
			SignalFlush: m.snap.Stream.SignalFlush, DBAcquire: m.snap.Stream.DBAcquire},
		Obs: ObsMetrics{Put: maps.Clone(m.snap.Obs.Put), Dropped: maps.Clone(m.snap.Obs.Dropped), WantUnknown: m.snap.Obs.WantUnknown,
			SendDelay: m.snap.Obs.SendDelay, AgeAtLoad: m.snap.Obs.AgeAtLoad},
	}
	for k, v := range m.snap.Requests {
		out.Requests[k] = v
	}
	for k, v := range m.snap.DurationSum {
		out.DurationSum[k] = v
	}
	for k, v := range m.snap.DurationCount {
		out.DurationCount[k] = v
	}
	for k, v := range m.snap.Principals {
		out.Principals[k] = v
	}
	for k, v := range m.snap.TransportRefused {
		out.TransportRefused[k] = v
	}
	return out
}

// renderObsShadow 는 관측 그림자 누계를 쓴다. 라벨은 닫힌 목록을 늘 전부 낸다(0 과 「안 잼」을 섞지 않는다) - 프로젝트 · 기기 · 경로는 라벨에
// 없다(무인증 표면). scope 는 ops · lab 두 값이다.
func renderObsShadow(b *strings.Builder, m service.ObsShadowMetrics) {
	enabled := 0
	if m.Enabled {
		enabled = 1
	}
	b.WriteString("# HELP flightdeck_obs_shadow_enabled 관측 그림자가 켜졌는가(FD_OBS_SHADOW)\n# TYPE flightdeck_obs_shadow_enabled gauge\n")
	fmt.Fprintf(b, "flightdeck_obs_shadow_enabled %d\n", enabled)
	all := judge.NewShadowTally()
	for _, sc := range shadowScopes {
		if t := m.ByScope[sc]; t != nil {
			all.Merge(t)
		}
	}
	b.WriteString("# HELP flightdeck_obs_shadow_pairs_total 관측 쌍 축 결과 수(축 · 결과별 - moved · unresolved 는 differ 의 하위 분류)\n" +
		"# TYPE flightdeck_obs_shadow_pairs_total counter\n")
	for _, axis := range append(slices.Clone(judge.ShadowAxes), "precise") {
		c := all.Precise
		if axis != "precise" {
			c = *all.Axis(axis)
		}
		var notRun int64
		for _, v := range c.NotRun {
			notRun += v
		}
		for _, r := range []struct {
			name string
			v    int64
		}{{"planned", c.Planned}, {"equal", c.Equal}, {"differ", c.Differ}, {"moved", c.Moved}, {"unresolved", c.Unresolved},
			{"fail_obs", c.FailObs}, {"fail_mount", c.FailMount}, {"not_run", notRun}} {
			fmt.Fprintf(b, "flightdeck_obs_shadow_pairs_total{axis=%q,result=%q} %d\n", axis, r.name, r.v)
		}
	}
	b.WriteString("# HELP flightdeck_obs_shadow_not_run_total 관측 쌍 미실행 수(사유별, 모든 축 합)\n# TYPE flightdeck_obs_shadow_not_run_total counter\n")
	for _, why := range judge.ShadowNotRunReasons {
		var n int64
		for _, c := range all.Pairs {
			n += c.NotRun[why]
		}
		fmt.Fprintf(b, "flightdeck_obs_shadow_not_run_total{why=%q} %d\n", why, n+all.Precise.NotRun[why])
	}
	b.WriteString("# HELP flightdeck_obs_pick_device_total pick 쌍 기기 몫 수(역할 · 범위 · 상태 · 사유별)\n# TYPE flightdeck_obs_pick_device_total counter\n")
	states := []struct{ state, why string }{{"fresh", ""}, {"quiet", ""}, {"superseded", ""}}
	for _, w := range judge.ShadowUnknownWhys {
		states = append(states, struct{ state, why string }{"unknown", w})
	}
	for _, role := range shadowRoles {
		for _, sc := range shadowScopes {
			pc := shadowPickSum(m.ByScope[sc], role)
			for _, st := range states {
				var v int64
				switch st.state {
				case "fresh":
					v = pc.Fresh
				case "quiet":
					v = pc.Quiet
				case "superseded":
					v = pc.Superseded
				default:
					v = pc.Unknown[st.why]
				}
				fmt.Fprintf(b, "flightdeck_obs_pick_device_total{role=%q,scope=%q,state=%q,why=%q} %d\n", role, sc, st.state, st.why, v)
			}
		}
	}
	b.WriteString("# HELP flightdeck_obs_pick_age_seconds pick 때 기기 몫 관측 나이(역할 · 범위 · 시간대별)\n# TYPE flightdeck_obs_pick_age_seconds histogram\n")
	for _, role := range shadowRoles {
		for _, sc := range shadowScopes {
			for _, phase := range []string{"active", "idle"} {
				var h judge.ShadowHist
				if t := m.ByScope[sc]; t != nil {
					if pc, ok := t.Pick[role+"/"+phase]; ok {
						h = pc.Age
					}
				}
				writeShadowHist(b, "flightdeck_obs_pick_age_seconds", fmt.Sprintf("role=%q,scope=%q,phase=%q", role, sc, phase), h)
			}
		}
	}
	b.WriteString("# HELP flightdeck_obs_pick_overlap_total pick 쌍 세션 수(마운트 판정 · 관측 판정별)\n# TYPE flightdeck_obs_pick_overlap_total counter\n")
	for _, mo := range []string{"overlap", "none", "mount_partial", "obs_only"} {
		for _, ob := range []string{judge.ObsOverlap, judge.ObsNone, judge.ObsNoneQuiet, judge.ObsUnknown} {
			fmt.Fprintf(b, "flightdeck_obs_pick_overlap_total{mount=%q,obs=%q} %d\n", mo, ob, all.Overlap[mo+"/"+ob])
		}
	}
	b.WriteString("# HELP flightdeck_obs_pick_missed_total pick 놓침(마운트 겹침 · 관측 없음) 수(분류별)\n# TYPE flightdeck_obs_pick_missed_total counter\n")
	for _, c := range judge.ShadowMissClasses {
		fmt.Fprintf(b, "flightdeck_obs_pick_missed_total{class=%q} %d\n", c, all.Missed[c])
	}
	b.WriteString("# HELP flightdeck_obs_pick_jobs_total pick 그림자 작업 수(결과별)\n# TYPE flightdeck_obs_pick_jobs_total counter\n")
	var sup int64
	for _, pc := range all.Pick {
		sup += pc.Superseded
	}
	for _, r := range []struct {
		name string
		v    int64
	}{{"done", all.PickJobs["done"]}, {"busy", all.PickJobs["busy"]}, {"read_failed", all.PickJobs["read_failed"]},
		{"cancelled", all.PickJobs["cancelled"]}, {"superseded", sup}} {
		fmt.Fprintf(b, "flightdeck_obs_pick_jobs_total{result=%q} %d\n", r.name, r.v)
	}
	b.WriteString("# HELP flightdeck_obs_pick_positive_total 관측이 알았던 마운트 양성 수(git 몫이 있어야 양성 = S4 분모 · 발자국만으로 양성)\n" +
		"# TYPE flightdeck_obs_pick_positive_total counter\n")
	fmt.Fprintf(b, "flightdeck_obs_pick_positive_total{kind=%q} %d\n", "git", all.MountPositiveComparable)
	fmt.Fprintf(b, "flightdeck_obs_pick_positive_total{kind=%q} %d\n", "footprint", all.FootprintPositive)
	b.WriteString("# HELP flightdeck_obs_age_at_load_by_role_seconds 적재를 시작할 때의 관측 나이(그림자 기기 mount · 그 밖 other)\n" +
		"# TYPE flightdeck_obs_age_at_load_by_role_seconds histogram\n")
	for _, role := range shadowRoles {
		writeShadowHist(b, "flightdeck_obs_age_at_load_by_role_seconds", fmt.Sprintf("role=%q", role), m.AgeByRole[role])
	}
	b.WriteString("# HELP flightdeck_obs_shadow_git_total 그림자가 마운트에 띄운 git 질문 수\n# TYPE flightdeck_obs_shadow_git_total counter\n")
	fmt.Fprintf(b, "flightdeck_obs_shadow_git_total %d\n", all.ShadowGit)
	b.WriteString("# HELP flightdeck_obs_shadow_events_total 불일치 이벤트 수(결과별)\n# TYPE flightdeck_obs_shadow_events_total counter\n")
	for _, r := range []string{"sent", "suppressed", "failed"} {
		fmt.Fprintf(b, "flightdeck_obs_shadow_events_total{result=%q} %d\n", r, m.Events[r])
	}
	b.WriteString("# HELP flightdeck_obs_shadow_batches_total 계수 배치 쓰기 수(결과별)\n# TYPE flightdeck_obs_shadow_batches_total counter\n")
	for _, r := range []string{"written", "failed", "dropped"} {
		fmt.Fprintf(b, "flightdeck_obs_shadow_batches_total{result=%q} %d\n", r, m.Batches[r])
	}
}

var (
	shadowScopes = []string{"ops", "lab"}
	shadowRoles  = []string{"mount", "other"}
)

// shadowPickSum 은 범위 하나 · 역할 하나의 기기 몫 계수를 시간대에 걸쳐 합친다.
func shadowPickSum(t *judge.ShadowTally, role string) judge.ShadowPickCount {
	var out judge.ShadowPickCount
	if t == nil {
		return out
	}
	for _, phase := range []string{"active", "idle"} {
		if pc, ok := t.Pick[role+"/"+phase]; ok {
			out.Merge(*pc)
		}
	}
	return out
}

// writeShadowHist 는 그림자 나이 히스토그램(칸 judge.ShadowAgeBuckets - 누적 아님)을 프로메테우스 누적 꼴로 쓴다.
func writeShadowHist(b *strings.Builder, name, labels string, h judge.ShadowHist) {
	var cum int64
	for i, le := range judge.ShadowAgeBuckets {
		if i < len(h.Buckets) {
			cum += h.Buckets[i]
		}
		fmt.Fprintf(b, "%s_bucket{%s,le=\"%s\"} %d\n", name, labels, strconv.FormatFloat(le, 'g', -1, 64), cum)
	}
	fmt.Fprintf(b, "%s_bucket{%s,le=\"+Inf\"} %d\n", name, labels, h.Count)
	fmt.Fprintf(b, "%s_sum{%s} %s\n", name, labels, strconv.FormatFloat(h.Sum, 'f', 6, 64))
	fmt.Fprintf(b, "%s_count{%s} %d\n", name, labels, h.Count)
}
