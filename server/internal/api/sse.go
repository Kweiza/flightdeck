package api

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/store"
)

// SSE — 서버가 미는 변화 알림.
//
// ★ 이것은 **최적화이지 정본이 아니다**(설계 §13: monitors 가 안 되면 pull 폴백만으로 간다).
// 그래서 구독자가 느리면 이벤트를 **버리고 그 사실을 세는** 쪽을 택한다.
// 발행을 막으면 조정 경로(REST 쓰기)가 구독자 하나 때문에 멈추고,
// 그러면 최적화가 정본을 죽인다.

// Event 는 SSE 로 나가는 변화 하나다.
//
// 본문을 통째로 싣지 않는다 — 알림은 "무엇이 바뀌었으니 다시 읽어라"이고,
// 값의 정본은 REST 다. 여기에 본문을 실으면 두 벌이 되고 두 벌은 표류한다.
type Event struct {
	Kind      string         `json:"kind"`
	Project   string         `json:"project,omitempty"`
	SessionID string         `json:"session_id,omitempty"`
	At        time.Time      `json:"at"`
	Detail    map[string]any `json:"detail,omitempty"`
}

// EncodeSSE 는 값 하나를 SSE 한 덩어리로 만든다. 순수 함수다. 화면 SSE(Event)와 기기 스트림(ready · notify · resync)이 같은 이것을 쓴다.
//
// ★ data 는 **JSON 한 줄**이다. JSON 인코딩이 개행을 \n 으로 escape 하므로
// 본문에 개행이 있어도 프레임이 쪼개지지 않는다 — 이 성질이 없으면
// 사용자가 친 판단 본문 한 줄이 프로토콜을 깨뜨린다.
// id 와 event 이름은 이 계층이 만드는 값이라 개행이 들어올 수 없지만,
// 그래도 걷어낸다(주입 방지의 자리는 소비 계층이다).
func EncodeSSE(id string, v any) ([]byte, error) { return encodeFrame(0, id, v) }

// encodeFrame 은 EncodeSSE 이고 retry 줄(밀리초, 0 이면 없음)을 앞에 싣는다 - 기기 스트림의 첫 프레임(ready)만 쓴다.
func encodeFrame(retry time.Duration, id string, v any) ([]byte, error) {
	payload, err := json.Marshal(v)
	if err != nil {
		return nil, fmt.Errorf("이벤트 직렬화 실패: %w", err)
	}
	var b strings.Builder
	if retry > 0 {
		fmt.Fprintf(&b, "retry: %d\n", retry.Milliseconds())
	}
	if id != "" {
		fmt.Fprintf(&b, "id: %s\n", oneLine(id))
	}
	// ★ `event:` 줄을 찍지 않는다. kind 는 data 안에 이미 있다.
	//
	// SSE 규약상 `event:` 가 있으면 브라우저의 `onmessage` 는 **한 번도 발화하지 않는다**
	// (그 프레임의 type 이 `message` 가 아니게 되므로). 앞선 판은 여기서 이름을 찍고
	// 화면은 `onmessage` 만 걸어, 스트림은 정상으로 열리는데 **화면이 영원히 정지**했다.
	// 그리고 스트림이 열려 있으니 메타 리프레시 폴백도 안 켜졌고,
	// "(파생: … N초 전)" 배지가 렌더 시각으로 굳어 **낡은 값을 신선하다고 우겼다.**
	//
	// 두 시험이 각자 자기 절반(발행 쪽은 프레임 문자열, 구독 쪽은 HTML 문자열)을 고정해
	// 둘 다 초록인 채로 제품이 죽어 있었다. 이름을 안 찍으면 그 이음매 자체가 사라진다 —
	// 새 kind 를 서버가 더해도 화면이 자동으로 받으므로 조용한 표류도 안 생긴다.
	// 구독자가 종류로 거를 일이 생기면 data 의 kind 를 보면 된다.
	fmt.Fprintf(&b, "data: %s\n\n", payload)
	return []byte(b.String()), nil
}

// oneLine 은 SSE 필드 값에서 개행·캐리지리턴을 걷어낸다.
func oneLine(s string) string {
	return strings.NewReplacer("\r", " ", "\n", " ").Replace(s)
}

// ─────────────────────────────────────────────────────────────────────────────
// 프레임 관문 - 프레임 시작과 끝 표시의 순서를 잠금 하나에서 정한다
// ─────────────────────────────────────────────────────────────────────────────

// frameGate 는 열린 스트림 하나(화면 /events · 기기 /api/v1/stream)의 쓰기 관문이다.
//
// ★ 끝 표시(끊기 · 밀기 · 드레인 · 만료)와 프레임 시작이 **같은 잠금** 안에서 갈린다. 끝 표시 뒤에는 어떤 프레임도 시작하지 않는다 -
// 「끝 검사를 지난 직후 철회」의 틈이 없다(검사와 시작이 한 임계 구역이다). 이미 시작한 쓰기만 끝 표시가 그 자리에서 **기한을 지금으로
// 당겨** 중단한다(막힌 Write · Flush 도 깬다). 기한이 지난 연결은 처리기가 반환한 뒤 net/http 가 응답 끝맺음 쓰기에서 실패해 닫는다 - 읽는
// 쪽에는 EOF 다. 기한 뒤에도 커널 버퍼에 들어간 쓰기는 성공할 수 있으므로 「이미 시작한 프레임 하나는 나갈 수 있다」까지가 약속이다.
//
// ★ 끝 뒤에는 기한을 다시 걸거나 풀지 않는다(bye 의 ★ 하나만 예외). 끝 표시는 허브 잠금 안에서 동기로 부르고(지킴이 고루틴이 없다),
// 처리기는 반환 전에 허브에서 구독을 지운다(Unsubscribe) - 그 뒤로는 어떤 끝 표시도 이 응답의 ResponseController 를 만지지 않는다.
type frameGate struct {
	mu      sync.Mutex
	reason  string // 끝 사유. 비면 산다
	writing bool   // 프레임 하나를 쓰는 중이다(Write + Flush)
	pulled  bool   // 끝 표시가 진행 중 쓰기의 기한을 당겼다
	rc      *http.ResponseController
	cancel  context.CancelFunc // 끝에 취소할 스트림 문맥(DB 대기 · 재인가를 깨운다). 없으면 nil
	done    chan struct{}      // 끝 표시에 닫힌다(select 깨우기)
	// gap 은 시험의 끼움 자리다: 끝 검사를 지나 쓰기를 시작하기 직전에 불린다(운영은 nil).
	gap func()
}

func newFrameGate(gap func()) *frameGate { return &frameGate{done: make(chan struct{}), gap: gap} }

// attach 는 머리를 쓰기 전에 응답의 쓰기 기한 손잡이를 단다. 기한을 못 거는 사슬(감싸개가 Unwrap 을 안 함)이면 오류다 - 그 스트림은
// 열지 않는다(읽지 않는 피어가 처리기를 영원히 붙든다).
func (g *frameGate) attach(rc *http.ResponseController) error {
	if err := rc.SetWriteDeadline(time.Time{}); err != nil {
		return err
	}
	g.mu.Lock()
	g.rc = rc
	g.mu.Unlock()
	return nil
}

// setCancel 은 끝에 취소할 문맥을 단다. 이미 끝났으면 곧 취소한다.
func (g *frameGate) setCancel(cancel context.CancelFunc) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.reason != "" {
		cancel()
		return
	}
	g.cancel = cancel
}

// end 는 끝을 표시한다. 처음 사유만 남기고 새로 끝냈으면 참이다. 진행 중 쓰기가 있으면 그 기한을 지금으로 당긴다.
func (g *frameGate) end(reason string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.reason != "" {
		return false
	}
	g.reason = reason
	close(g.done)
	if g.cancel != nil {
		g.cancel()
	}
	if g.writing && g.rc != nil {
		_ = g.rc.SetWriteDeadline(time.Now()) // attach 가 걸 수 있음을 이미 쟀다
		g.pulled = true
	}
	return true
}

// ended 는 끝 사유다(살아 있으면 빈 글).
func (g *frameGate) ended() string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.reason
}

// write 는 프레임 하나를 한 기한(timeout) 안에 Write + Flush 한다 - 기한은 쓰기마다 새로 걸고, 성공하면 푼다(쉬는 연결에 지난 기한을
// 남기지 않는다). 끝났으면 쓰지 않고 그 사유를 낸다. 쓰는 사이 끝났으면 사유와 쓰기 결과를 함께 낸다(기한은 안 푼다).
func (g *frameGate) write(w io.Writer, frame []byte, timeout time.Duration) (string, error) {
	g.mu.Lock()
	if g.reason != "" {
		r := g.reason
		g.mu.Unlock()
		return r, nil
	}
	if err := g.rc.SetWriteDeadline(time.Now().Add(timeout)); err != nil {
		g.mu.Unlock()
		return "", err
	}
	g.writing = true
	g.mu.Unlock()
	if g.gap != nil {
		g.gap()
	}
	_, err := w.Write(frame)
	if err == nil {
		err = g.rc.Flush()
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.writing = false
	if g.reason == "" && err == nil {
		err = g.rc.SetWriteDeadline(time.Time{})
	}
	return g.reason, err
}

// byeTimeout 은 작별 줄 하나에 주는 쓰기 기한이다. 작별은 보장하지 않는다.
const byeTimeout = 200 * time.Millisecond

// bye 는 작별 줄을 한 번 시도한다. **보장하지 않는다**: 끝 표시가 진행 중 쓰기의 기한을 당겼으면(그 연결은 이미 닫히는 중이다) · 머리
// 전이면 안 쓴다. ★ 끝 뒤 기한을 거는 유일한 자리다 - 당긴 기한은 건드리지 않고(당겼으면 여기 안 온다), 짧은 기한을 걸고 풀지 않는다.
func (g *frameGate) bye(w io.Writer, line string) {
	g.mu.Lock()
	if g.pulled || g.writing || g.rc == nil || g.rc.SetWriteDeadline(time.Now().Add(byeTimeout)) != nil {
		g.mu.Unlock()
		return
	}
	g.writing = true
	g.mu.Unlock()
	if _, err := io.WriteString(w, line); err == nil {
		_ = g.rc.Flush()
	}
	g.mu.Lock()
	g.writing = false
	g.mu.Unlock()
}

// ─────────────────────────────────────────────────────────────────────────────
// 허브 - 주체별 열린 스트림 목록
// ─────────────────────────────────────────────────────────────────────────────

// subKind 는 구독의 종류다. Publish 는 화면만, Wake 는 기기만, 끊기(Cut)는 셋 다 받는다.
type subKind uint8

const (
	subScreen    subKind = iota // 화면 /events - Publish 를 받는다
	subCandidate                // 승격 전 기기 스트림 - 끊기만 받는다(기기 상한 셈 · 밀기 · 깨움에 안 든다)
	subDevice                   // 기기 /api/v1/stream - Wake 를 받는다
)

// Sub 는 구독자 하나다.
type Sub struct {
	ch      chan []byte    // 화면 구독의 프레임(Publish)
	wake    chan time.Time // 기기 구독의 깨움(크기 1 - 겹치면 하나로, 먼저 온 신호의 시각이 남는다)
	project string         // 빈 문자열이면 전 프로젝트
	owner   StreamOwner
	kind    subKind
	seq     uint64 // 들어온 순서(밀기는 가장 오래된 것부터)
	cand    bool   // 후보 자리를 센다
	slot    bool   // 기기 스트림 자리를 쥐었다(승격 ~ Unsubscribe)
	gate    *frameGate
}

// StreamOwner 는 스트림을 연 주체다 - 열린 스트림을 (계정, 기기 | 화면 세션)으로 묶은 목록의 열쇠다(설계: 철회는 다음 요청부터 듣는데
// 열린 스트림에는 다음 요청이 없다). 빈 칸은 어떤 끊기와도 안 맞는다 - FD_TOKEN · 무인증 스트림은 계정 쓰기로 끊을 것이 없다(FD_TOKEN 을
// 바꾸고 서버를 다시 띄우면 끊긴다). DeviceToken 은 기기 토큰의 원장 지문이다 - 토큰 교체는 덮어쓴 옛 지문이 정확히 맞는 것만 끊는다.
type StreamOwner struct {
	Account, Machine, DeviceToken, WebSession string
}

// OwnerOf 는 주체의 스트림 열쇠다.
func OwnerOf(p auth.Principal) StreamOwner {
	return StreamOwner{Account: p.AccountID, Machine: p.MachineID, DeviceToken: p.DeviceToken, WebSession: p.WebSession}
}

// EndMatch 는 끝난 자격증명 하나가 고르는 열린 스트림이다. 순수 함수다. 빈 id · 빈 지문은 아무것도 안 고른다.
func EndMatch(e store.CredentialEnd) func(StreamOwner) bool {
	if e.ID == "" {
		return func(StreamOwner) bool { return false }
	}
	switch e.Kind {
	case store.EndMachine:
		return func(o StreamOwner) bool { return o.Machine == e.ID }
	case store.EndAccount:
		return func(o StreamOwner) bool { return o.Account == e.ID }
	case store.EndDeviceToken:
		return func(o StreamOwner) bool { return e.Token != "" && o.Machine == e.ID && o.DeviceToken == e.Token }
	case store.EndWebSession:
		return func(o StreamOwner) bool { return o.WebSession == e.ID }
	}
	return func(StreamOwner) bool { return false }
}

// hubLimits 는 기기 스트림의 상한이다.
type hubLimits struct {
	devices    int // 서버 전체 - 반환 전 처리기까지 센다
	candidates int // 재인가를 기다리는 후보
	perDevice  int // 기기 하나의 살아 있는 스트림 - 넘으면 가장 오래된 것을 민다
}

// Hub 는 구독자 집합이다.
type Hub struct {
	mu      sync.Mutex
	subs    map[*Sub]struct{} // 끝 표시 전의 구독(화면 · 후보 · 기기)
	buf     int
	dropped uint64
	seq     uint64
	slots   int // 기기 스트림 자리(승격 ~ 처리기 반환 - 끊겨 집합에서 빠져도 처리기가 안 끝났으면 자리다)
	cands   int
	lim     hubLimits
	gap     func() // 시험의 끼움 자리(frameGate.gap)
}

// NewHub 는 구독자당 버퍼 크기를 정해 허브를 만든다.
func NewHub(buf int) *Hub {
	if buf <= 0 {
		buf = 32
	}
	return &Hub{subs: map[*Sub]struct{}{}, buf: buf,
		lim: hubLimits{devices: DeviceStreamMaxDefault, candidates: deviceStreamCandidates, perDevice: deviceStreamsPerDevice}}
}

// 허브의 거절.
var (
	errStreamFull   = errors.New("기기 스트림 자리가 찼다")
	errCandidateCut = errors.New("후보가 승격 전에 끊겼다")
)

func (h *Hub) add(s *Sub) *Sub {
	h.seq++
	s.seq = h.seq
	s.gate = newFrameGate(h.gap)
	h.subs[s] = struct{}{}
	return s
}

// Subscribe 는 화면 구독자를 등록한다. project 가 비면 전부 받는다. owner 는 철회 · 끄기가 이 스트림을 고르는 열쇠다.
func (h *Hub) Subscribe(project string, owner StreamOwner) *Sub {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.add(&Sub{ch: make(chan []byte, h.buf), project: strings.TrimSpace(project), owner: owner, kind: subScreen})
}

// Candidate 는 기기 스트림의 후보를 등록한다 - 끊기만 받는다. 후보 상한을 넘으면 errStreamFull 이다.
func (h *Hub) Candidate(owner StreamOwner) (*Sub, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.cands >= h.lim.candidates {
		return nil, errStreamFull
	}
	h.cands++
	return h.add(&Sub{wake: make(chan time.Time, 1), owner: owner, kind: subCandidate, cand: true}), nil
}

// Promote 는 재인가를 지난 후보를 기기 구독으로 올리고 민 수를 낸다. **잠금 안에서** 후보가 아직 살아 있는지(그사이 끊기면
// errCandidateCut)와 서버 전체 자리(차면 errStreamFull - 아무것도 안 민다)를 먼저 잰 뒤에만, 같은 계정 · 같은 기기의 살아 있는 스트림이
// 기기 상한 이상이면 가장 오래된 것부터 evicted 로 민다. 다른 기기 · 다른 계정은 절대 안 민다.
func (h *Hub) Promote(c *Sub) (int, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if _, ok := h.subs[c]; !ok || c.kind != subCandidate {
		return 0, errCandidateCut
	}
	if h.slots >= h.lim.devices {
		return 0, errStreamFull
	}
	var same []*Sub
	for s := range h.subs {
		if s.kind == subDevice && s.owner.Account == c.owner.Account && s.owner.Machine == c.owner.Machine {
			same = append(same, s)
		}
	}
	slices.SortFunc(same, func(a, b *Sub) int { return cmp.Compare(a.seq, b.seq) })
	evicted := 0
	for ; len(same)-evicted >= h.lim.perDevice; evicted++ {
		h.endLocked(same[evicted], reasonEvicted)
	}
	c.kind, c.cand, c.slot = subDevice, false, true
	h.cands--
	h.slots++
	return evicted, nil
}

// endLocked 는 구독 하나를 집합에서 빼고 끝을 표시한다(잠금 안). 지운 구독은 발행 · 깨움을 더 안 받는다.
func (h *Hub) endLocked(s *Sub, reason string) {
	delete(h.subs, s)
	s.gate.end(reason)
}

// Cut 은 고른 주체의 열린 스트림(화면 · 후보 · 기기)을 끊고 그 수를 돌려준다. 원장 쓰기의 커밋 뒤 신호(onCommit)만 부른다 - 앞에서
// 끊으면 롤백된 철회에도 스트림이 끊기고, 다시 붙은 스트림은 아직 철회 전 원장을 보고 통과한다.
func (h *Hub) Cut(match func(StreamOwner) bool, reason string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	n := 0
	for s := range h.subs {
		if match(s.owner) {
			h.endLocked(s, reason)
			n++
		}
	}
	return n
}

// EndAll 은 열린 스트림 전부에 끝을 표시한다(드레인 - 진행 중 쓰기도 기한을 당긴다).
func (h *Hub) EndAll(reason string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for s := range h.subs {
		h.endLocked(s, reason)
	}
}

// Wake 는 계정들의 기기 구독을 깨운다. 막지 않는다 - 이미 깨움이 있으면 하나로 접는다(먼저 온 신호의 시각이 남는다). 커밋 길에서
// 불리므로 잠금 안에서 O(구독 수) 순회와 막지 않는 보내기뿐이다.
func (h *Hub) Wake(accounts []string, at time.Time) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for s := range h.subs {
		if s.kind == subDevice && slices.Contains(accounts, s.owner.Account) {
			select {
			case s.wake <- at:
			default:
			}
		}
	}
}

// Done 은 이 구독에 끝이 표시됐다는 신호다(끊기 · 밀기 · 드레인 · 만료).
func (s *Sub) Done() <-chan struct{} { return s.gate.done }

// Unsubscribe 는 구독을 거둔다 - 처리기가 반환하기 전에 한 번 부른다(두 번 불러도 안전하다). 후보 · 기기 자리를 풀고, 집합에 아직 있으면
// 빼고 화면 채널을 닫는다.
//
// ★ 채널을 닫는 것이 잠금 안에서 일어나야 한다 — 발행은 같은 잠금 아래에서만
// 집합의 채널에 쓰므로, 여기서 지운 뒤에 닫으면 "닫힌 채널에 쓰기" 가 원리적으로 불가능하다.
// 끝 표시(endLocked)로 이미 빠진 구독은 채널을 닫지 않는다 - 처리기의 select 가 「채널 닫힘」과 「끝」 중 아무것이나 골라 작별 줄이 갈린다.
func (h *Hub) Unsubscribe(s *Sub) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if s.cand {
		s.cand = false
		h.cands--
	}
	if s.slot {
		s.slot = false
		h.slots--
	}
	if _, ok := h.subs[s]; !ok {
		return
	}
	delete(h.subs, s)
	if s.ch != nil {
		close(s.ch)
	}
}

// Count 는 지금 붙어 있는 화면 구독자 수다. /metrics 의 sse_subscribers 가 이 값을 그대로 낸다(기기 스트림은 따로 - DeviceStreams).
func (h *Hub) Count() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	n := 0
	for s := range h.subs {
		if s.kind == subScreen {
			n++
		}
	}
	return n
}

// DeviceStreams 는 기기 스트림 자리 수다(반환 전 처리기 - /metrics 의 device_streams).
func (h *Hub) DeviceStreams() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.slots
}

// Dropped 는 버퍼가 차서 버린 이벤트 수다.
//
// **버린 것을 세지 않으면 "조용한 이벤트"가 된다** — 화면이 안 바뀌는데
// 아무도 그 이유를 모르는 상태가 정확히 그 모양이다.
func (h *Hub) Dropped() uint64 {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.dropped
}

// Publish 는 이벤트를 화면 구독자들에게 민다. 한 번만 직렬화한다. 기기 · 후보 구독은 받지 않는다(기기 스트림의 정본은 원장의 알림 행이다).
//
// 직렬화가 실패하면 오류를 돌려준다 — 삼키면 "이벤트가 안 온다"의 원인이 사라진다.
func (h *Hub) Publish(id string, ev Event) error {
	frame, err := EncodeSSE(id, ev)
	if err != nil {
		return err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	for s := range h.subs {
		if s.kind != subScreen || s.project != "" && ev.Project != "" && s.project != ev.Project {
			continue
		}
		select {
		case s.ch <- frame:
		default:
			h.dropped++ // 느린 구독자가 발행을 막지 못하게 한다
		}
	}
	return nil
}
