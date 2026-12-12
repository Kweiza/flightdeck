package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// 안 들리는 기기 끊기의 알려진 비용 - 설계 문구를 지키는 시험이다(변이를 죽이기보다 「살아 있는 agent 는 안 끊긴다」 · 「자리가 차도 자기 유령은
// 풀린다」 · 「다시 붙기 한 번이면 된다」가 무조건 문장으로 돌아가지 않게 지금 동작을 붙든다). 단조 시계 · 박자는 stream_unheard_test.go 의
// unheardFix 가 끼운다 - 실시간 대기가 없다.

// blockedREST 는 REST 만 인증 입구 앞(속도 제한)에서 돌아오는 기기의 원격 주소다. 앞단 뒤에서는 모든 기기가 프록시 주소 한 버킷을 나눠 쓰지만,
// 여기서는 그 기기 REST 의 버킷 하나만 바닥낸다 - 시험 조립 · 관리 요청 · 이미 열린 스트림은 다른 버킷이다.
const blockedREST = "192.0.2.80:4711"

// roomyBurst 는 막지 않는 버킷의 순간 허용치다 - 한도 시계를 멈춰 두므로 채워짐 없이 이것만으로 시험 조립과 관리 요청이 지난다.
const roomyBurst = 1000

// S1: REST 만 막힌 살아 있는 기기는 끊긴다(알려진 오탐). 스트림은 알림을 받는 중이고 그 기기의 REST 는 속도 제한 429 로만 돌아온다 - 429 는 인증
// 입구 앞이라 주체를 몰라 맥박이 아니고, 데이터 프레임도 맥박이 아니다. 잃는 것은 없다: 같은 Last-Event-ID 로 다시 붙으면 끊긴 사이 커밋된
// 알림이 재생되고, 미확인 전체에는 끊기 앞 · 뒤 알림이 모두 남아 있다. 다시 붙는 **때**는 이 시험이 재지 않는다 - 한도가 원인인 오탐이면 같은
// 기기의 스트림 GET 도 같은 버킷이라 429 이고(한도 429 에는 Retry-After 가 없어 agent 는 일반 백오프로 거듭 붙는다), 버킷이 다시 차야 붙는다.
// 여기서는 재생 성질만 보려고 막히지 않은 버킷에서 다시 붙는다.
//
// 잠그는 것: 「살아 있는 agent 는 안 끊긴다」는 무조건이 아니다(REST 가 인증 입구에 닿는 동안만). 한도를 인증 뒤로 옮기거나 429 를 맥박으로 세는
// 날 이 시험이 빨개진다 - 그때는 오탐 문구(DESIGN 「안 들리는 기기」 · README 의 기기 스트림 줄)도 같이 고친다.
func TestUnheardFalsePositiveWhenOnlyRESTIsRefused(t *testing.T) {
	frozen := &obsClock{}
	frozen.set(time.Now().UTC())
	u := newUnheardFix(t, nil, func(e *env) { e.srv.lim = newLimiter(1, roomyBurst, frozen.now) })
	for u.e.srv.lim.allow(hostOf(blockedREST)) { // 한도 시계가 멈춰 있어 바닥난 버킷은 다시 안 찬다
	}
	d, _ := u.open(t, u.kim)
	// 같은 계정 다른 기기(m-kim2)의 사람 동작이다 - 그 계정의 알림이라 이 스트림이 받지만, 남의 기기의 요청은 이 기기의 맥박이 아니다(U5).
	n1 := u.ring(t, u.kim2, "s1-a")
	wantNotify(t, d, n1, "막히기 전 알림")

	u.mono.step(unheardT - time.Second)
	key := heardKey{account: "kim", machine: "m-kim"}
	before := u.e.srv.hub.lastHeard(key) // 스트림을 연 GET 의 맥박 - 429 둘이 이것을 안 옮기는지만 잰다
	blocked := withRemote(blockedREST)
	for name, w := range map[string]int{
		"미확인 맞추기":   u.e.do(http.MethodGet, "/api/v1/notifications?state=unacked", nil, bearer(u.kim), blocked).Code,
		"세션 목록 PUT": u.e.write(http.MethodPut, "/api/v1/devices/self/sessions", map[string]any{}, bearer(u.kim), blocked).Code,
	} {
		if w != http.StatusTooManyRequests {
			t.Fatalf("%s %d - 인증 앞 속도 제한 429 여야 한다", name, w)
		}
	}
	if got := u.e.srv.hub.lastHeard(key); !got.Equal(before) {
		t.Fatalf("429 둘 뒤 마지막 맥박 %s - 앞 %s 그대로여야 한다(429 는 맥박이 아니다)", heardAt(got), heardAt(before))
	}
	n2 := u.ring(t, u.kim2, "s1-b")
	wantNotify(t, d, n2, "REST 가 막힌 동안의 알림")

	u.mono.step(2 * time.Second) // 승격 뒤 T + 1초
	u.cut(t, d, "REST 만 막힌 살아 있는 기기")
	if _, recs := u.unheardLogs(t); len(recs) != 1 || recs[0]["floor"] != floorPromoted || recs[0]["silent_s"] != float64(241) {
		t.Fatalf("끊기 INFO 줄 %v - 바닥 promoted · silent_s 241 하나여야 한다", recs)
	}
	n3 := u.ring(t, u.kim2, "s1-c") // 끊긴 사이 커밋

	d2, ready := u.open(t, u.kim, "Last-Event-ID", strconv.FormatInt(n2, 10))
	if ready.id != strconv.FormatInt(n2, 10) {
		t.Fatalf("다시 붙은 ready id %q - 받은 마지막 %d 여야 한다", ready.id, n2)
	}
	wantNotify(t, d2, n3, "끊긴 사이 커밋된 알림의 재생")
	if got := unackedIDs(t, u); !slices.Equal(got, []int64{n1, n2, n3}) {
		t.Fatalf("미확인 전체 %v - 끊기 앞 · 뒤 알림 %v 가 다 남아야 한다", got, []int64{n1, n2, n3})
	}
	m := u.metrics(t)
	for _, l := range []string{`flightdeck_device_stream_closes_total{reason="unheard"} 1`, "flightdeck_rate_limited_total 2"} {
		if !strings.Contains(m, "\n"+l+"\n") {
			t.Errorf("지표에 %q 가 없다", l)
		}
	}
}

// heardAt 은 마지막 맥박을 출발(monoBase)에서 잰 글로 낸다(없으면 「없음」).
func heardAt(at time.Time) string {
	if at.IsZero() {
		return "없음"
	}
	return "출발 + " + at.Sub(monoBase).String()
}

// wantNotify 는 d 의 다음 데이터 프레임이 알림 n 의 notify 라는 것이다.
func wantNotify(t *testing.T, d *devStream, n int64, what string) {
	t.Helper()
	if fr := d.next(t, what, streamWait); fr.kind() != "notify" || fr.id != strconv.FormatInt(n, 10) {
		t.Fatalf("%s: %q - notify %d 여야 한다", what, fr.raw, n)
	}
}

// unackedIDs 는 kim 의 미확인 전체(막히지 않은 주소)의 알림 번호를 오름차순으로 낸다.
func unackedIDs(t *testing.T, u *unheardFix) []int64 {
	t.Helper()
	w := u.e.do(http.MethodGet, "/api/v1/notifications?state=unacked&limit=200", nil, bearer(u.kim))
	var list struct {
		Notifications []struct {
			ID int64 `json:"id"`
		} `json:"notifications"`
		More bool `json:"more"`
	}
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &list) != nil || list.More {
		t.Fatalf("미확인 전체 %d %s", w.Code, w.Body.String())
	}
	ids := make([]int64, 0, len(list.Notifications))
	for _, n := range list.Notifications {
		ids = append(ids, n.ID)
	}
	slices.Sort(ids)
	return ids
}

// S3: 서버 전체 자리가 찼을 때 돌아온 기기는 자기 유령을 못 민다. 기기 X(m-kim)의 옛 연결(유령) 하나와 기기 Y(m-lee) 하나로 자리 2 가 찼다.
// X 가 다시 붙으면 503 stream_full 이다 - Promote 가 같은 기기 밀기보다 전체 자리를 먼저 재서 유령이 안 밀린다(거절된 후보는 후보 자리를
// 돌려준다). 그리고 그 거절된 다시 붙기 GET 은 인증 뒤라 맥박이어서, 유령은 승격 뒤 T 를 넘겨도 안 끊긴다. X 가 통째로 말이 없어진 뒤(다시 붙기도
// REST 도 멈춘 뒤 - 살아 있는 agent 는 세션 목록 PUT 이 1분마다 맥박이라, 자리가 찬 동안 그 유령은 풀리지 않는다) T 를 넘겨야 풀린다. 이 시험이
// 보이는 맥박은 다시 붙기 GET 하나다.
//
// 잠그는 것(알려진 한계 - 설계 I3): 「자리가 차도 자기 유령은 풀린다」는 지금 거짓이다. 포화 때 자기 유령 밀기를 넣는 날 이 시험을 뒤집는다.
func TestUnheardOwnGhostStaysWhenServerIsFull(t *testing.T) {
	u := newUnheardFix(t, func(o *Options) { o.DeviceStreamMax = 2 }, nil)
	ghost, _ := u.open(t, u.kim) // X 는 떠났지만(잠자기 · 망 끊김) 앞단 뒤라 서버는 모른다
	y, _ := u.open(t, u.lee)
	u.mono.step(unheardT - time.Second)

	tr := &http.Transport{}
	t.Cleanup(tr.CloseIdleConnections)
	d, rep, err := dialStream(context.Background(), &http.Client{Transport: tr}, u.ts.URL+"/api/v1/stream", "Authorization", "Bearer "+u.kim)
	if err != nil {
		t.Fatal(err)
	}
	if d != nil {
		d.cancel()
		t.Fatal("자리가 찼는데 X 의 다시 붙기가 섰다 - 포화 때 자기 유령을 미는가(그렇다면 이 시험을 뒤집는다)")
	}
	if rep.status != http.StatusServiceUnavailable || rep.code != "stream_full" || rep.retryAfter != "30" {
		t.Fatalf("X 의 다시 붙기 %+v - 503 stream_full · Retry-After 30 이어야 한다", rep)
	}
	// 거절은 후보 등록 → 재판정 → 승격(full) → 놓기 뒤에 쓴다 - 답을 받은 지금 후보 자리는 돌아와 있다.
	if c := u.cands(); c != 0 {
		t.Fatalf("거절된 다시 붙기 뒤 후보 %d - 0 이어야 한다(승격에서 거절된 후보가 자리를 돌려준다)", c)
	}
	m := u.metrics(t)
	for _, l := range []string{"flightdeck_device_stream_evictions_total 0", `flightdeck_device_stream_refused_total{reason="full"} 1`,
		"flightdeck_device_streams 2"} {
		if !strings.Contains(m, "\n"+l+"\n") {
			t.Fatalf("지표에 %q 가 없다(유령은 안 밀리고 자리는 그대로)", l)
		}
	}
	if live := u.e.srv.hub.StreamSnapshot().Live; !live["m-kim"] || !live["m-lee"] {
		t.Fatalf("붙어 있는 기기 %v - X 의 유령과 Y 가 그대로여야 한다", live)
	}
	if got, want := u.e.srv.hub.lastHeard(heardKey{account: "kim", machine: "m-kim"}), monoBase.Add(unheardT-time.Second); !got.Equal(want) {
		t.Fatalf("X 의 마지막 맥박 %s - 거절된 다시 붙기의 때(%s)여야 한다(인증 뒤라 맥박이다)", heardAt(got), heardAt(want))
	}

	// 자리 포화는 위에서 다 쟀다 - Y 를 내보내 박자를 유령 하나만 받게 한다.
	u.drainExits()
	y.cancel()
	u.exitOf(t, "/api/v1/stream", streamWait)
	u.mono.step(2 * time.Second) // 승격 뒤 T + 1초, 거절된 다시 붙기 뒤 2초
	u.survives(t, ghost, "다시 붙기 거절이 맥박이 된 유령")
	u.mono.step(unheardT - time.Second) // 거절된 다시 붙기 뒤 T + 1초
	u.cut(t, ghost, "통째로 말이 없어진 X 의 유령")
	if _, recs := u.unheardLogs(t); len(recs) != 1 || recs[0]["floor"] != floorHeard || recs[0]["silent_s"] != float64(241) {
		t.Fatalf("끊기 INFO 줄 %v - 바닥 heard · silent_s 241 하나여야 한다", recs)
	}
}

// fdCode 는 fd 오류 본문의 코드다.
func fdCode(r io.Reader) (string, error) {
	var eb ErrorBody
	if err := json.NewDecoder(io.LimitReader(r, 64<<10)).Decode(&eb); err != nil {
		return "", fmt.Errorf("fd 오류 본문이 아니다: %w", err)
	}
	return eb.Error.Code, nil
}

// herdReply 는 몰림 시험의 응답 하나다 - 고루틴이 적고 주 고루틴이 잰다(t.Fatal 은 주 고루틴만).
type herdReply struct {
	what string // 기기 · 판 · 요청
	streamReply
	took time.Duration
	err  error // 전송 실패 · 기한 넘김 · 꼴 틀림 - 결과 모름은 성공으로 접지 않는다
}

// herdDevice 는 몰림 시험의 기기 하나다(계정 herd).
type herdDevice struct {
	tok, agent, run string
	gen             int64
}

// herd 는 다시 붙는 기기들과 그 응답 장부 · 기기별 단계 성공 수다.
type herd struct {
	base          string
	streams, rest *http.Client
	devs          []herdDevice

	mu      sync.Mutex
	replies []herdReply
	opened  []*devStream
	done    map[int]map[string]int // 기기 → 단계(herdSteps) → 성공 수
}

// herdSteps 는 다시 붙기 한 번에서 스트림이 선 뒤의 단계다 - 기기마다 붙은 판에서 각각 한 번씩 성공해야 한다(restored).
var herdSteps = []string{"ready", "미확인", "세션 목록", "시도"}

func (h *herd) note(r herdReply) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.replies = append(h.replies, r)
}

// mark 는 기기 i 의 단계 step 하나가 성공했다는 것이다.
func (h *herd) mark(i int, step string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.done == nil {
		h.done = map[int]map[string]int{}
	}
	if h.done[i] == nil {
		h.done[i] = map[string]int{}
	}
	h.done[i][step]++
}

// restored 는 기기마다 ready 뒤 세 REST(미확인 GET · 세션 목록 PUT · 시도 GET)가 각각 정확히 한 번 성공했는가다 - 응답 장부(check)는 받은 응답만
// 재므로 다시 붙기에서 요청 하나를 통째로 빼도 통과한다. 기대 단계로 센다.
func (h *herd) restored(t *testing.T) {
	t.Helper()
	h.mu.Lock()
	defer h.mu.Unlock()
	for i := range h.devs {
		for _, step := range herdSteps {
			if n := h.done[i][step]; n != 1 {
				t.Errorf("기기 %d: %s 성공 %d 번 - 붙은 판에서 한 번이어야 한다", i, step, n)
			}
		}
	}
}

// attach 는 기기 i 의 agent 순서 다시 붙기 한 번이다: GET 스트림(Last-Event-ID 0) → ready → GET 미확인 · PUT 세션 목록(지금 gen · seq 2) →
// GET 시도. 스트림이 서면 참이다. 거절된 기기는 Retry-After 를 기다리지 않고 다음 판에 곧 다시 부른다(실시간 대기 없음). 성공한 단계는 mark 로
// 센다(restored).
func (h *herd) attach(i, round int, refused *atomic.Int32) bool {
	dev, what := h.devs[i], fmt.Sprintf("기기 %d · %d판", i, round)
	t0 := time.Now()
	d, rep, err := dialStream(context.Background(), h.streams, h.base+"/api/v1/stream", "Authorization", "Bearer "+dev.tok, "Last-Event-ID", "0")
	h.note(herdReply{what: what + " · 스트림", streamReply: rep, took: time.Since(t0), err: err})
	if d == nil {
		refused.Add(1)
		return false
	}
	h.mu.Lock()
	h.opened = append(h.opened, d)
	h.mu.Unlock()
	select {
	case fr, ok := <-d.frames:
		if !ok || fr.kind() != "ready" {
			h.note(herdReply{what: what + " · ready", err: fmt.Errorf("첫 프레임 %q", fr.raw)})
			return true
		}
	case <-time.After(streamWait):
		h.note(herdReply{what: what + " · ready", err: fmt.Errorf("%v 안에 ready 가 없다", streamWait)})
		return true
	}
	h.mark(i, "ready")
	h.step(i, what, "미확인", "", http.MethodGet, "/api/v1/notifications?state=unacked&limit=200", dev.tok, nil)
	h.step(i, what, "세션 목록", fmt.Sprintf("herd-%d-%d", i, round), http.MethodPut, "/api/v1/devices/self/sessions", dev.tok, map[string]any{
		"agent": dev.agent, "run": dev.run, "gen": dev.gen, "seq": round + 1, "sessions": []any{}})
	h.step(i, what, "시도", "", http.MethodGet, fmt.Sprintf("/api/v1/devices/self/attempts?agent=%s&gen=%d", dev.agent, dev.gen), dev.tok, nil)
	return true
}

// step 은 기기 i 의 REST 단계 하나(call)다 - 200 이면 그 단계를 센다.
func (h *herd) step(i int, what, step, key, method, path, tok string, body any) {
	if h.call(what+" · "+step, key, method, path, tok, body) {
		h.mark(i, step)
	}
}

// call 은 REST 요청 하나를 클라이언트 기한(streamWait) 안에 보내 장부에 적는다. key 가 있으면 멱등 키로 싣는다(쓰기). 기한 안의 200 이고 본문을 다
// 읽었으면 참이다.
func (h *herd) call(what, key, method, path, tok string, body any) bool {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			h.note(herdReply{what: what, err: err})
			return false
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, h.base+path, rd)
	if err != nil {
		h.note(herdReply{what: what, err: err})
		return false
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Type", contentTypeJSON)
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	t0 := time.Now()
	resp, err := h.rest.Do(req)
	r := herdReply{what: what, err: err}
	if err == nil {
		r.status, r.retryAfter = resp.StatusCode, resp.Header.Get("Retry-After")
		if resp.StatusCode != http.StatusOK {
			r.code, r.err = fdCode(resp.Body)
		} else {
			_, r.err = io.Copy(io.Discard, resp.Body)
		}
		resp.Body.Close()
	}
	r.took = time.Since(t0)
	h.note(r)
	return r.err == nil && r.status == http.StatusOK && r.took <= streamWait
}

// herdRefusals 는 몰림에서 받아도 되는 거절 코드(스트림 입장 관문의 503)다 - 모두 Retry-After 를 단다(check). 속도 제한 429 는 없다: 이
// 시험은 한도를 끄고 돈다. 설계(몰림 S4)는 「거절은 503 또는 429 이고 Retry-After 를 단다」를 기대했지만 지금 계약에서 인증 앞 일반 한도의
// 429(rate_limited)는 Retry-After 를 안 단다 - 한도를 켠 다시 붙기의 429 와 그 뒤 복구는 TestUnheardReattachAfterRateLimit 가 지금 계약
// 그대로 잰다. 자리 대기가 예산을 넘긴 입장의 503 auth_unavailable 도 Retry-After 를 달지만 여기서는 안 난다 - 예산을 천장 밖으로 미뤄
// 두었다(TestStreamAdmissionBudgetOverrunRetryAfter 가 잰다).
var herdRefusals = []string{"stream_full", "stream_retry", "stream_unavailable"}

// check 는 지금까지의 응답을 잰다: 모두 클라이언트 기한 안 · 결과 모름 없음 · 500 없음 · 거절은 503(입장 관문 코드)이고 Retry-After 를 단다.
// 거절 코드별 수를 낸다.
func (h *herd) check(t *testing.T) map[string]int {
	t.Helper()
	h.mu.Lock()
	defer h.mu.Unlock()
	codes := map[string]int{}
	for _, r := range h.replies {
		switch {
		case r.err != nil:
			t.Errorf("%s: 결과 모름 %v", r.what, r.err)
		case r.took > streamWait:
			t.Errorf("%s: %v 걸렸다 - 클라이언트 기한 %v 안이어야 한다", r.what, r.took, streamWait)
		case r.status == http.StatusOK:
		case r.status == http.StatusServiceUnavailable && slices.Contains(herdRefusals, r.code) && r.retryAfter != "":
			codes[r.code]++
		default:
			t.Errorf("%s: %d %q Retry-After %q - 몰림의 거절은 503(%v)이고 Retry-After 를 단다", r.what, r.status, r.code,
				r.retryAfter, herdRefusals)
		}
	}
	h.replies = nil
	return codes
}

// S4: 한꺼번에 다시 붙기(몰림). 후보 상한 + 16 기기가 붙어 있다가 단조가 T 를 넘고 박자마다 모두 unheard 로 끊긴다. 그 뒤 모두가 동시에 agent
// 순서로 다시 붙는다. 「동시」는 시간으로 맞추지 않는다: 스트림 DB 자리를 쥐어 두면 입장이 재판정 앞에서 줄을 서므로 후보 상한이 차고 나머지는 곧
// stream_full 이다(수로 확인한 뒤 자리를 푼다). 거절된 기기는 Retry-After 를 기다리지 않고 곧 한 번 더 붙는다. 스트림 DB 자리 대기의 기한
// (streamBudget)은 천장(streamWait) 밖으로 미뤄 둔다 - 시험이 자리를 쥔 시간 · 부하로 줄이 늦어져도 맞는 동작이 기한 넘김 거절로 갈리지
// 않고 줄만 잰다(기한을 넘긴 입장의 답은 TestStreamAdmissionBudgetOverrunRetryAfter 가 따로 잰다).
//
// 잠그는 것: 「다시 붙기 한 번」은 단일 기기의 비용이고, 몰림은 있는 입장 관문(후보 상한 · 스트림 DB 자리 · Retry-After)이 받는다 - 모든 응답이
// 클라이언트 기한 안 · 500 없음 · 거절은 Retry-After 를 단 관문 코드, 기기마다 붙은 판에서 ready 뒤 미확인 GET · 세션 목록 PUT · 시도 GET 이
// 각각 성공(뒤따르는 REST 까지 복구), 둘째 판 뒤 자리 전부 · 후보 0(승격 길에서 처리기 · 후보 자리가 새지 않는다 - 거절 길의 후보 반환은 S3 가
// 잰다). 걸린 시간은 기록만 한다(단정하지 않는다 - 부하에서 늦음만으로 지지 않게).
func TestUnheardHerdReconnect(t *testing.T) {
	const extra = 16
	n := deviceStreamCandidates + extra
	u := newUnheardFix(t, nil, func(e *env) { e.srv.streamBudget = time.Hour }) // 스트림을 열기 전이다
	u.e.member("herd")
	tr := &http.Transport{MaxIdleConnsPerHost: n} // 스트림의 머리 기한은 dialStream 이, REST 는 클라이언트 기한이 건다
	t.Cleanup(tr.CloseIdleConnections)
	h := &herd{base: u.ts.URL, streams: &http.Client{Transport: tr}, rest: &http.Client{Transport: tr, Timeout: streamWait}}
	// 다시 붙기 고루틴을 다 거둔 뒤에 연 스트림을 닫는다 - 중간에 진 회차에도 아직 도는 attach 가 h.opened 에 덧붙이는 것과 겹치지 않게(자리를
	// 쥔 채 지면 release 정리가 이것보다 먼저 돌아 줄이 풀린다 - 정리는 등록의 역순이다).
	var wg sync.WaitGroup
	t.Cleanup(func() {
		wg.Wait()
		h.mu.Lock()
		defer h.mu.Unlock()
		for _, d := range h.opened {
			d.cancel()
		}
	})

	first := make([]*devStream, n)
	for i := range n {
		dev := herdDevice{tok: u.e.device(fmt.Sprintf("m-h%02d", i), "herd"), agent: fmt.Sprintf("%032x", 0xa000+i), run: fmt.Sprintf("%032x", 0xb000+i)}
		first[i], _ = u.open(t, dev.tok)
		res := u.e.okBody(t, u.e.write(http.MethodPut, "/api/v1/devices/self/sessions", map[string]any{
			"agent": dev.agent, "run": dev.run, "gen": 0, "prev_gen": 0, "seq": 1, "sessions": []any{}}, bearer(dev.tok)), "차지")
		gen, ok := res["gen"].(float64)
		if !ok || gen < 1 {
			t.Fatalf("기기 %d 의 차지 %v", i, res)
		}
		dev.gen = int64(gen)
		h.devs = append(h.devs, dev)
	}

	u.mono.step(unheardT + time.Second)
	u.drainExits()
	for i := range n {
		u.beat(t, fmt.Sprintf("박자 %d", i)) // 받은 스트림은 끊겨 나가므로 박자마다 다른 스트림이 받는다
	}
	for i, d := range first {
		if rest, end := d.end(t, fmt.Sprintf("기기 %d", i), streamWait); byeOf(rest) != reasonUnheard || end.err != io.EOF {
			t.Fatalf("기기 %d: 작별 %q 끝 %v - unheard · 정상 EOF 여야 한다", i, byeOf(rest), end.err)
		}
	}
	for range n {
		u.exitOf(t, "/api/v1/stream", streamWait)
	}
	if got := u.e.srv.hub.DeviceStreams(); got != 0 {
		t.Fatalf("끊긴 뒤 자리 %d - 0 이어야 한다", got)
	}

	attached := make([]bool, n)
	var refused atomic.Int32
	release := u.fillStreamSlots()
	t.Cleanup(release)
	for i := range n {
		wg.Go(func() { attached[i] = h.attach(i, 1, &refused) })
	}
	waitFor(t, "후보 상한이 차고 나머지는 거절된다", streamWait, func() bool {
		return u.cands() == deviceStreamCandidates && refused.Load() == extra
	})
	t0 := time.Now()
	release()
	wg.Wait()
	took1 := time.Since(t0)
	codes1 := h.check(t)
	if codes1["stream_full"] != extra || len(codes1) != 1 {
		t.Fatalf("첫 판 거절 %v - stream_full %d 여야 한다", codes1, extra)
	}

	again := 0
	t0 = time.Now()
	for i := range n {
		if !attached[i] {
			again++
			wg.Go(func() { attached[i] = h.attach(i, 2, &refused) })
		}
	}
	wg.Wait()
	took2 := time.Since(t0)
	codes2 := h.check(t)
	t.Logf("몰림 %d 기기: 첫 판(자리를 푼 뒤) %v · 거절 %v, 둘째 판 %d 기기 %v · 거절 %v", n, took1, codes1, again, took2, codes2)
	if t.Failed() {
		t.FailNow()
	}
	for i, ok := range attached {
		if !ok {
			t.Fatalf("기기 %d 가 둘째 판에도 못 붙었다(거절 %v)", i, codes2)
		}
	}
	if h.restored(t); t.Failed() {
		t.FailNow()
	}
	if c := u.cands(); c != 0 {
		t.Fatalf("둘째 판 뒤 후보 %d - 0 이어야 한다", c)
	}
	m := u.metrics(t)
	for _, l := range []string{fmt.Sprintf("flightdeck_device_streams %d", n), fmt.Sprintf(`flightdeck_device_stream_closes_total{reason="unheard"} %d`, n),
		fmt.Sprintf(`flightdeck_device_stream_refused_total{reason="full"} %d`, extra)} {
		if !strings.Contains(m, "\n"+l+"\n") {
			t.Errorf("지표에 %q 가 없다", l)
		}
	}
}

// S5: 한도 429 뒤 복구. 몰림(S4)은 한도를 끄고 돈다 - 여기서는 한도를 켠 채 끊긴 기기가 다시 붙는다. 앞단 뒤처럼 모든 요청이 한 버킷이고(시험
// 서버로 오는 연결도 처리기 직접 호출도 루프백 한 주소다) 버킷이 바닥나 있으면 다시 붙기의 스트림 GET 도 429 다. 지금 계약: 그 429(rate_limited)는 인증 앞 일반 한도라 Retry-After 를 안 단다(설계 몰림 S4 의 「429 이고
// Retry-After 를 단다」 기대와 다르다 - agent 는 일반 백오프로 거듭 붙는다). 버킷이 다시 차면 같은 순서(스트림 → ready → 미확인 GET · 세션 목록
// PUT · 시도 GET)가 모두 성공한다. 한도 시계는 멈춰 두고 시험이 민다 - 실시간 대기가 없다.
func TestUnheardReattachAfterRateLimit(t *testing.T) {
	frozen := &obsClock{}
	frozen.set(time.Now().UTC())
	u := newUnheardFix(t, nil, func(e *env) { e.srv.lim = newLimiter(1, roomyBurst, frozen.now) })
	tr := &http.Transport{}
	t.Cleanup(tr.CloseIdleConnections)
	h := &herd{base: u.ts.URL, streams: &http.Client{Transport: tr}, rest: &http.Client{Transport: tr, Timeout: streamWait}}
	t.Cleanup(func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		for _, d := range h.opened {
			d.cancel()
		}
	})
	dev := herdDevice{tok: u.e.device("m-r00", "kim"), agent: fmt.Sprintf("%032x", 0xc000), run: fmt.Sprintf("%032x", 0xd000)}
	first, _ := u.open(t, dev.tok)
	res := u.e.okBody(t, u.e.write(http.MethodPut, "/api/v1/devices/self/sessions", map[string]any{
		"agent": dev.agent, "run": dev.run, "gen": 0, "prev_gen": 0, "seq": 1, "sessions": []any{}}, bearer(dev.tok)), "차지")
	gen, ok := res["gen"].(float64)
	if !ok || gen < 1 {
		t.Fatalf("차지 %v", res)
	}
	dev.gen = int64(gen)
	h.devs = []herdDevice{dev}
	u.mono.step(unheardT + time.Second)
	u.drainExits()
	u.cut(t, first, "다시 붙기 전")
	u.exitOf(t, "/api/v1/stream", streamWait)

	loop := hostOf(u.ts.Listener.Addr().String())
	for u.e.srv.lim.allow(loop) { // 한도 시계가 멈춰 있어 바닥난 버킷은 다시 안 찬다
	}
	var refused atomic.Int32
	if h.attach(0, 1, &refused) {
		t.Fatal("바닥난 버킷에서 다시 붙었다")
	}
	h.mu.Lock()
	replies := h.replies
	h.replies = nil
	h.mu.Unlock()
	if len(replies) != 1 || replies[0].err != nil || replies[0].status != http.StatusTooManyRequests || replies[0].code != "rate_limited" ||
		replies[0].retryAfter != "" {
		t.Fatalf("바닥난 버킷의 다시 붙기 %+v - 429 rate_limited 하나 · Retry-After 없음(지금 계약)이어야 한다", replies)
	}

	frozen.step(time.Duration(len(herdSteps)) * time.Minute) // 분당 하나 - 스트림 GET 과 REST 셋의 몫
	if !h.attach(0, 2, &refused) {
		t.Fatal("버킷이 다시 찬 뒤에도 못 붙었다")
	}
	if codes := h.check(t); len(codes) != 0 {
		t.Fatalf("복구 판 거절 %v - 없어야 한다", codes)
	}
	if h.restored(t); t.Failed() {
		t.FailNow()
	}
	frozen.step(time.Minute) // 지표 읽기의 몫 - 같은 버킷이다
	if m := u.metrics(t); !strings.Contains(m, "\nflightdeck_rate_limited_total 1\n") {
		t.Fatalf("한도 지표에 %q 가 없다 - 다시 붙기의 429 하나여야 한다", "flightdeck_rate_limited_total 1")
	}
}
