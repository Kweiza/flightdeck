package api

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/judge"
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
//
// ★ 끝 보류(hold): 자격증명 쓰기가 COMMIT 을 보내기 직전에 그 쓰기가 고르는 스트림의 관문을 보류한다 - 보류 동안 새 프레임은 시작하지 않고
// 풀리거나 끝날 때까지 기다린다(이미 시작한 하나만 나갈 수 있다). 커밋이면 끝 표시가 기다리는 쓰기를 깨우고, 확정 롤백이면 풀려 이어 쓴다.
type frameGate struct {
	mu      sync.Mutex
	reason  string // 끝 사유. 비면 산다
	writing bool   // 프레임 하나를 쓰는 중이다(Write + Flush)
	pulled  bool   // 끝 표시가 진행 중 쓰기의 기한을 당겼다
	rc      *http.ResponseController
	cancel  context.CancelFunc // 끝에 취소할 스트림 문맥(DB 대기 · 재인가를 깨운다). 없으면 nil
	done    chan struct{}      // 끝 표시에 닫힌다(select 깨우기)
	held    int                // 걸린 끝 보류 수(겹친 자격증명 쓰기)
	unheld  chan struct{}      // held 가 0 이 될 때 닫힌다(held 가 0 에서 오를 때 새로 만든다)
	// gap 은 시험의 끼움 자리다: 끝 검사를 지나 쓰기를 시작하기 직전에 불린다(운영은 nil).
	gap func()
}

func newFrameGate(gap func()) *frameGate { return &frameGate{done: make(chan struct{}), gap: gap} }

// errNoDeadline 은 쓰기 기한 손잡이 없이 쓰려 한 것이다(attach 전 - 처리기의 순서 잘못).
var errNoDeadline = errors.New("SSE 관문에 쓰기 기한 손잡이가 없다")

// attach 는 응답의 쓰기 기한 손잡이를 단다. 기한을 걸 수 있는지는 처리기가 구독 **전에** 한 번 재고(머리 전 500), 여기서는 다시 걸지 않는다 -
// 두 번 재면 그 사이 연결이 닫혔을 때 둘째 오류를 어디서 낼지가 갈린다. 그 뒤 기한을 못 걸면 그 프레임의 쓰기 실패다(write).
func (g *frameGate) attach(rc *http.ResponseController) {
	g.mu.Lock()
	g.rc = rc
	g.mu.Unlock()
}

// hold 는 끝 보류 하나를 건다.
func (g *frameGate) hold() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.held == 0 {
		g.unheld = make(chan struct{})
	}
	g.held++
}

// unhold 는 끝 보류 하나를 푼다. 마지막이면 기다리는 쓰기 · 승격을 깨운다.
func (g *frameGate) unhold() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.held == 0 {
		return
	}
	if g.held--; g.held == 0 {
		close(g.unheld)
	}
}

// heldNow 는 끝 보류가 걸려 있는가다.
func (g *frameGate) heldNow() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.held > 0
}

// waitUnheld 는 끝 보류가 풀리기를 기다린다. 풀렸으면 참, 끝나거나 ctx 가 끝나면 거짓이다.
func (g *frameGate) waitUnheld(ctx context.Context) bool {
	g.mu.Lock()
	if g.held == 0 || g.reason != "" {
		ok := g.reason == ""
		g.mu.Unlock()
		return ok
	}
	ch := g.unheld
	g.mu.Unlock()
	select {
	case <-ch:
		return true
	case <-g.done:
		return false
	case <-ctx.Done():
		return false
	}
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
// 남기지 않는다 - HTTP/2 는 남은 기한의 타이머가 쉬는 스트림을 끊는다). 끝 보류 중이면 풀리거나 끝날 때까지 기다린다. 끝났으면 쓰지 않고
// 그 사유를 낸다. 쓰는 사이 끝났으면 사유와 쓰기 결과를 함께 낸다(기한은 안 푼다).
func (g *frameGate) write(w io.Writer, frame []byte, timeout time.Duration) (string, error) {
	g.mu.Lock()
	for g.reason == "" && g.held > 0 {
		ch := g.unheld
		g.mu.Unlock()
		select {
		case <-ch:
		case <-g.done:
		}
		g.mu.Lock()
	}
	if g.reason != "" {
		r := g.reason
		g.mu.Unlock()
		return r, nil
	}
	if g.rc == nil {
		g.mu.Unlock()
		return "", errNoDeadline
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

// subKind 는 구독의 종류다. Publish 는 화면만, Wake · WakePlan 은 기기만, 끊기(Cut)는 셋 다 받는다.
type subKind uint8

const (
	subScreen    subKind = iota // 화면 /events - Publish 를 받는다
	subCandidate                // 승격 전 기기 스트림 - 끊기만 받는다(기기 상한 셈 · 밀기 · 깨움에 안 든다)
	subDevice                   // 기기 /api/v1/stream - Wake · WakePlan 을 받는다
)

// Sub 는 구독자 하나다.
type Sub struct {
	ch      chan []byte    // 화면 구독의 프레임(Publish)
	wake    chan time.Time // 기기 구독의 깨움(크기 1 - 겹치면 하나로, 먼저 온 신호의 시각이 남는다)
	plan    chan struct{}  // 기기 구독의 계획 깨움(크기 1 - 깨움과 따로, 겹치면 하나로)
	project string         // 빈 문자열이면 전 프로젝트
	owner   StreamOwner
	kind    subKind
	seq     uint64 // 들어온 순서(밀기는 가장 오래된 것부터)
	cand    bool   // 후보 자리를 센다
	slot    bool   // 기기 스트림 자리를 쥐었다(승격 ~ Unsubscribe)
	// promoted 는 승격한 때의 단조 시각이다(허브 mono) - 안 들리는 기기 판정의 바닥이다(그 기기의 맥박이 이보다 앞이거나 없으면 이것부터 센다).
	// 허브 잠금 안에서만 쓰고 읽는다. Promote 가 subDevice 로 올리는 같은 대입에서 찍으므로 기기 구독이면 비지 않는다(비면 판정하지 않는다 -
	// unheardFor).
	promoted time.Time
	gate     *frameGate
}

// StreamOwner 는 스트림을 연 주체다 - 열린 스트림을 (계정, 기기 | 화면 세션)으로 묶은 목록의 열쇠다(설계: 철회는 다음 요청부터 듣는데
// 열린 스트림에는 다음 요청이 없다). 빈 칸은 어떤 끊기와도 안 맞는다 - FD_TOKEN · 무인증 스트림은 계정 쓰기로 끊을 것이 없다(FD_TOKEN 을
// 바꾸고 서버를 다시 띄우면 끊긴다). DeviceToken 은 기기 토큰의 원장 지문이다 - 토큰 교체는 덮어쓴 옛 지문이 정확히 맞는 것만 끊는다.
// RoleGen 은 허브가 등록 때 적는 그 계정의 역할 세대다(신호로 받은 것의 최대) - 역할 바꾸기 신호는 자기 세대보다 앞의 스트림만 고른다.
type StreamOwner struct {
	Account, Machine, DeviceToken, WebSession string
	RoleGen                                   int64
}

// OwnerOf 는 주체의 스트림 열쇠다.
func OwnerOf(p auth.Principal) StreamOwner {
	return StreamOwner{Account: p.AccountID, Machine: p.MachineID, DeviceToken: p.DeviceToken, WebSession: p.WebSession}
}

// EndMatch 는 끝난 자격증명 하나가 고르는 열린 스트림이다. 순수 함수다. 빈 id · 빈 지문은 아무것도 안 고른다. 세대(Gen)가 있는 계정 끝
// (역할 바꾸기)은 그 세대보다 앞서 등록된 스트림만 고른다 - 늦게 온 옛 신호가 그 뒤의 역할로 연 연결을 끊지 않는다.
func EndMatch(e store.CredentialEnd) func(StreamOwner) bool {
	if e.ID == "" {
		return func(StreamOwner) bool { return false }
	}
	switch e.Kind {
	case store.EndMachine:
		return func(o StreamOwner) bool { return o.Machine == e.ID }
	case store.EndAccount:
		return func(o StreamOwner) bool { return o.Account == e.ID && (e.Gen == 0 || o.RoleGen < e.Gen) }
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
	// draining 은 드레인이 시작됐다는 것이다 - 그 뒤의 등록 · 승격은 거절한다(Drain). 잠금 안에 두어 「드레인 뒤 들어온 후보」의 틈이 없다.
	draining bool
	// roleGen 은 계정마다 신호로 받은 역할 세대의 최대다(store.CredentialEnd.Gen) - 새 구독은 등록 때 이 값을 적는다.
	roleGen map[string]int64
	// holds 는 COMMIT 왕복 중인 자격증명 끝(끝 보류)이다 - 그사이 등록되는 맞는 구독도 보류한다.
	holds map[*endHold]struct{}
	// born 은 허브가 만들어진 시각, attachedAt 은 기기마다 스트림이 마지막으로 **붙은**(승격을 확정한) 시각이다(관측 그림자의 「조용함」 확인 -
	// StreamSnapshot). 확정 순간의 찍기 시계 최대라 큰 값으로만 오르고(Promote), 떨어진 시각은 적지 않는다. clock 은 두 시각과 관측의 받은
	// 시각(received_at - Stamp)을 함께 찍는 시계다.
	born       time.Time
	attachedAt map[string]time.Time
	clock      *stampClock
	// heard 는 (계정, 기기)마다 그 기기 토큰으로 인가를 지난 마지막 요청의 단조 시각이다(noteHeard - 큰 값으로만 오른다). 안 들리는 기기의
	// 스트림을 끊는 재료다(endIfUnheard). 지우지 않는다 - 크기는 기동 뒤 기기 토큰으로 인가를 지난 서로 다른 (계정, 기기) 수이고 재시작에 빈다.
	// heardMu 는 그 잎 잠금이다: 잡는 자리는 noteHeard · lastHeard 둘이고 둘 다 쥔 채 다른 잠금을 잡지 않는다. Hub.mu 아래에서도 잡힌다
	// (endIfUnheard 의 맥박 읽기 - 잠금 순서 Hub.mu → heardMu). noteHeard 는 heardMu 만 잡는다(요청 길이 커밋 길의 Hub.mu 를 안 기다린다).
	heardMu sync.Mutex
	heard   map[heardKey]time.Time
	// mono 는 기기 스트림의 단조 시계다 - 맥박 · 승격 시각과 인가 낡음(slotAuth 의 시작 시각 · deviceStream.fresh)을 이것 하나로 잰다(기본
	// time.Now 그대로 - 단조 읽기를 벗기는 .UTC() · Round(0) 를 걸지 않는다). 찍기 시계(clock - 서비스 시계)와 섞지 않는다: 벽시계 걸음이 살아
	// 있는 스트림을 한꺼번에 끊거나 끊기를 늦추지 않게. 시험이 끼운다 - 하나라서 단조를 밀면 맥박 · 인가가 함께 낡는다(운영과 같은 순서).
	mono func() time.Time
	// unheardGap 은 시험의 끼움 자리다: endIfUnheard 가 허브 잠금을 쥔 뒤 · 맥박 읽기 앞에서 불린다(운영은 nil). 그 안에서 허브 잠금을 잡는
	// 것(End · Drain · Promote)을 부르면 교착이다 - heardMu 만 잡는 noteHeard 만 부른다.
	unheardGap func()
}

// heardKey 는 맥박의 열쇠다 - 같은 기기 상한 밀기(Promote)의 열쇠와 같은 (계정, 기기)다.
type heardKey struct{ account, machine string }

// heardOf 는 스트림 주체의 맥박 열쇠다 - 적는 쪽(noteHeard - 요청 주체)과 읽는 쪽(endIfUnheard - 스트림 주인)이 이 하나로 짓는다.
func heardOf(o StreamOwner) heardKey { return heardKey{account: o.Account, machine: o.Machine} }

// stampClock 은 허브의 붙은 시각과 관측의 받은 시각을 한 줄로 찍는 시계다. 두 시각의 선후로 「관측 뒤 새로 붙음」을 가르므로, 찍기를 한
// 잠금 안에서 읽어 순서를 매기고 앞 찍기보다 이른 값이 나오면(벽시계가 뒤로 갔다) 그 전 최대를 replayed 에 남긴다 - 그 이하의 시각은
// 두 번 찍혔을 수 있어 선후를 증명할 수 없다(judge.HubStreams.Replayed). 잠금은 잎이다(그 안에서 다른 잠금을 잡지 않는다).
type stampClock struct {
	mu       sync.Mutex
	now      func() time.Time
	high     time.Time
	replayed time.Time
}

func (c *stampClock) stamp() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	t := c.now()
	if t.Before(c.high) {
		c.replayed = c.high
	} else {
		c.high = t
	}
	return t
}

// latest 는 지금까지 찍힌 가장 늦은 시각이다(시계를 부르지 않는다 - 허브 잠금 안에서 부른다).
func (c *stampClock) latest() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.high
}

func (c *stampClock) replayedTo() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.replayed
}

// endHold 는 자격증명 쓰기 하나의 끝 보류다: 고르는 열쇠와 보류를 건 구독들.
type endHold struct {
	match func(StreamOwner) bool
	subs  []*Sub
}

// NewHub 는 구독자당 버퍼 크기를 정해 허브를 만든다. now 는 탄생 · 붙은 시각 · 관측의 받은 시각(Stamp)의 시계다(nil 이면 time.Now) - 서버는
// 서비스 시계를 넘긴다(newServer).
func NewHub(buf int, now func() time.Time) *Hub {
	if buf <= 0 {
		buf = 32
	}
	if now == nil {
		now = time.Now
	}
	clock := &stampClock{now: now}
	return &Hub{subs: map[*Sub]struct{}{}, buf: buf, roleGen: map[string]int64{}, holds: map[*endHold]struct{}{},
		born: clock.stamp(), attachedAt: map[string]time.Time{}, clock: clock, heard: map[heardKey]time.Time{}, mono: time.Now,
		lim: hubLimits{devices: DeviceStreamMaxDefault, candidates: deviceStreamCandidates, perDevice: deviceStreamsPerDevice}}
}

// 허브의 거절.
var (
	errStreamFull   = errors.New("기기 스트림 자리가 찼다")
	errCandidateCut = errors.New("후보가 승격 전에 끊겼다")
	errDraining     = errors.New("서버가 드레인 중이다")
	errHeld         = errors.New("후보가 끝 보류 중이다")
)

// add 는 구독을 집합에 넣는다(잠금 안): 들어온 순서 · 역할 세대를 적고, 걸린 끝 보류 중 맞는 것을 건다. 드레인 뒤면 곧 끝 표시를 한다.
func (h *Hub) add(s *Sub) *Sub {
	h.seq++
	s.seq = h.seq
	s.owner.RoleGen = h.roleGen[s.owner.Account]
	s.gate = newFrameGate(h.gap)
	h.subs[s] = struct{}{}
	for e := range h.holds {
		if e.match(s.owner) {
			s.gate.hold()
			e.subs = append(e.subs, s)
		}
	}
	if h.draining {
		h.endLocked(s, reasonDraining)
	}
	return s
}

// Subscribe 는 화면 구독자를 등록한다. project 가 비면 전부 받는다. owner 는 철회 · 끄기가 이 스트림을 고르는 열쇠다. 드레인 뒤면 이미
// 끝난(draining) 구독을 낸다 - 처리기가 머리 전에 503 으로 거절한다.
func (h *Hub) Subscribe(project string, owner StreamOwner) *Sub {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.add(&Sub{ch: make(chan []byte, h.buf), project: strings.TrimSpace(project), owner: owner, kind: subScreen})
}

// Candidate 는 기기 스트림의 후보를 등록한다 - 끊기만 받는다. 드레인 뒤면 errDraining, 후보 상한을 넘으면 errStreamFull 이다.
func (h *Hub) Candidate(owner StreamOwner) (*Sub, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.draining {
		return nil, errDraining
	}
	if h.cands >= h.lim.candidates {
		return nil, errStreamFull
	}
	h.cands++
	return h.add(&Sub{wake: make(chan time.Time, 1), plan: make(chan struct{}, 1), owner: owner, kind: subCandidate, cand: true}), nil
}

// Promote 는 재인가를 지난 후보를 기기 구독으로 올리고 민 수를 낸다. **잠금 안에서** 후보가 아직 살아 있는지(그사이 끊기거나 드레인이 끝
// 표시를 했으면 errCandidateCut - 드레인 뒤의 후보는 Drain 이 모두 끝냈고 새 후보는 Candidate 가 거절한다) · 끝 보류(errHeld - 그 자격증명
// 쓰기의 결말을 기다려라) · 서버 전체 자리(차면 errStreamFull - 아무것도 안 민다)를 먼저 잰 뒤에만, 같은 계정 · 같은 기기의 살아 있는
// 스트림이 기기 상한 이상이면 가장 오래된 것부터 evicted 로 민다. 다른 기기 · 다른 계정은 절대 안 민다.
//
// 시계(찍기 · 단조)는 잠금 **밖에서** 부른다 - 허브 잠금은 커밋 길에서도 잡히므로 그 안에서 시계(시험 빌드는 파일을 읽는다)를 부르지 않는다.
// 거절되면 뜬 값은 버린다. 붙은 시각은 그래서 **확정하는 순간**(허브 잠금 안)의 찍기 시계 최대(stampClock.latest - 잎 잠금, 시계를 안
// 부른다)다: 잠금 밖에서 먼저 찍어 최대를 지금까지 민 뒤, 확정 때 그 최대를 적는다. 잠금 밖 찍기를 그대로 적으면 찍기 ~ 확정 사이에 찍힌 받은
// 시각 R(관측 처리기)이 붙은 시각보다 늦어, R 뒤에 확정된 붙음이 R 앞으로 보여 관측 그림자가 거짓 quiet 를 낸다(같은 기기의 엇갈린 승격 둘도
// 같은 꼴이다). 확정 시각은 그 순간까지 찍힌 모든 R 이상이고, 바로 앞에 찍힌 R 과는 같을 수 있다 - 같은 시각은 선후를 증명 못 하므로 판정
// (judge.HubStreams.Seen)이 모름으로 낸다. 최대는 줄지 않고 확정은 잠금 안이라 붙은 시각도 큰 값으로만 오른다. 시계가 뒤로 간 구간은 찍기
// 시계의 역행 표시(Replayed)가 따로 「모름」으로 가른다.
func (h *Hub) Promote(c *Sub) (int, error) {
	h.clock.stamp()
	mono := h.mono()
	h.mu.Lock()
	defer h.mu.Unlock()
	if _, ok := h.subs[c]; !ok || c.kind != subCandidate {
		return 0, errCandidateCut
	}
	if c.gate.heldNow() {
		return 0, errHeld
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
	c.kind, c.cand, c.slot, c.promoted = subDevice, false, true, mono
	h.cands--
	h.slots++
	h.attachedAt[c.owner.Machine] = h.clock.latest()
	return evicted, nil
}

// noteHeard 는 기기 하나가 서버에 닿았다는 것(맥박)을 적는다 - 부르는 자리는 요청 입구(withAuth)의 게이트 통과 하나다(소문자라 꾸러미 밖에서는
// 못 부른다 - 꾸러미 안의 자리는 TestUnheardCallSites 가 센다). 계정 기기 토큰 주체만 센다(화면 세션 · 공용 토큰 · 무인증은 아니다 - 남의 기기 id
// 로 그 기기의 스트림을 붙들 수 없게). 스트림 자신의 재인가(slotAuth)는 서버의 행동이라 맥박이 아니다 - 세면 안 들리는 기기의 스트림이 스스로를
// 살린다. 시각은 잠금 밖에서 뜨고 잠금 안에서 **큰 값만** 적는다(늦게 잠금을 얻은 요청이 앞 시각으로 되돌리지 않게).
func (h *Hub) noteHeard(p auth.Principal) {
	if p.Kind != auth.KindDevice || p.AccountID == "" || p.MachineID == "" || p.DeviceToken == "" {
		return
	}
	now, k := h.mono(), heardOf(OwnerOf(p))
	h.heardMu.Lock()
	defer h.heardMu.Unlock()
	if now.After(h.heard[k]) {
		h.heard[k] = now
	}
}

// lastHeard 는 열쇠 k 의 마지막 맥박이다(없으면 0). heardMu 를 쥔 채 아무 잠금도 잡지 않는다(잎).
func (h *Hub) lastHeard(k heardKey) time.Time {
	h.heardMu.Lock()
	defer h.heardMu.Unlock()
	return h.heard[k]
}

// unheardEnd 는 안 들리는 기기 끊기 하나의 로그 재료다(잠금 밖에서 쓴다).
type unheardEnd struct {
	Silent, Lived time.Duration // 기준(마지막 맥박 · 승격 중 늦은 것) · 승격에서 지금까지
	Floor         string        // 기준이 맥박이면 "heard", 승격이면 "promoted"
}

// 안 들리는 기기 판정의 기준 이름(로그 floor).
const (
	floorHeard    = "heard"
	floorPromoted = "promoted"
)

// unheardFor 는 안 들리는 기기 판정이다. 순수 함수다. 기준은 마지막 맥박과 승격 중 늦은 것이다 - 맥박이 없거나(재시작 뒤 빈 맵 · 안 보임 ≠
// 안 들림) 승격보다 앞이면 승격이다(같은 열쇠의 옛 맥박이 새 스트림의 나이를 정하지 않는다). 지금 − 기준이 limit 을 **넘으면** 끊는다. 승격
// 시각이 없으면(0) 이 스트림의 바닥을 모르므로 판정하지 않는다(끊지 않는다) - 0 을 바닥으로 읽으면 곧장 끊는다.
func unheardFor(heard, promoted, now time.Time, limit time.Duration) (silent time.Duration, floor string, cut bool) {
	if promoted.IsZero() {
		return 0, "", false
	}
	base, floor := promoted, floorPromoted
	if heard.After(promoted) {
		base, floor = heard, floorHeard
	}
	silent = now.Sub(base)
	return silent, floor, silent > limit
}

// endIfUnheard 는 기기 스트림 s 의 기기가 limit 넘게 안 들렸으면 끝(unheard)을 표시하고 참이다 - 부르는 자리는 그 스트림의 재인가 맨 앞
// (deviceStream.reauth) 하나다. 「지금」 표본만 잠금 밖에서 뜨고, 허브 잠금을 쥔 채 집합 확인 · 맥박 읽기(lastHeard - 잎) · 판정 · 끝 표시까지
// 한다: 그래서 이 임계 구역의 맥박 읽기가 기준점이다 - 그 앞에 적힌 맥박은 스트림을 살리고, 뒤에 온 맥박은 이미 끊기로 판정된 · 집합 밖인
// 스트림을 되살리지 않는다(되살림을 막는 것은 Hub.mu 아래의 집합 소속이다 - 맥박 기록은 집합을 안 본다). 이미 끝났거나(철회 · 밀기 · 드레인 -
// 첫 사유가 이긴다) 기기 스트림이 아니면 아무것도 안 하고 거짓이다.
func (h *Hub) endIfUnheard(s *Sub, limit time.Duration) (unheardEnd, bool) {
	now := h.mono()
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.unheardGap != nil {
		h.unheardGap()
	}
	if _, ok := h.subs[s]; !ok || s.kind != subDevice {
		return unheardEnd{}, false
	}
	silent, floor, cut := unheardFor(h.lastHeard(heardOf(s.owner)), s.promoted, now, limit)
	if !cut {
		return unheardEnd{}, false
	}
	h.endLocked(s, reasonUnheard)
	return unheardEnd{Silent: silent, Lived: now.Sub(s.promoted), Floor: floor}, true
}

// Stamp 는 허브 시계로 지금을 찍는다. 관측의 받은 시각은 이것으로 찍는다 - 붙은 시각과 한 줄로 순서가 매겨져야 시계 역행을 알아챈다.
func (h *Hub) Stamp() time.Time { return h.clock.stamp() }

// StreamSnapshot 은 관측 그림자의 「조용함」 확인 재료를 한 잠금으로 뜬다(judge.HubStreams - 판정은 그 Seen). pick 이 카드를 붙잡는
// 순간(T_cap) 부른다. 후보(승격 전)와 화면 구독은 기기 스트림이 아니다. 역행 표시는 사실을 뜬 **뒤에** 읽는다 - 뜬 붙은 시각을 찍은 찍기는
// 잠금 밖에서 먼저 끝났으므로 그것이 본 역행은 이미 적혀 있다(늦게 읽을수록 보수 쪽이다).
func (h *Hub) StreamSnapshot() judge.HubStreams {
	h.mu.Lock()
	out := judge.HubStreams{Born: h.born, Draining: h.draining, Attached: maps.Clone(h.attachedAt), Live: map[string]bool{}}
	for s := range h.subs {
		if s.kind == subDevice {
			out.Live[s.owner.Machine] = true
		}
	}
	h.mu.Unlock()
	out.Replayed = h.clock.replayedTo()
	return out
}

// endLocked 는 구독 하나를 집합에서 빼고 끝을 표시한다(잠금 안). 지운 구독은 발행 · 깨움을 더 안 받는다.
func (h *Hub) endLocked(s *Sub, reason string) {
	delete(h.subs, s)
	s.gate.end(reason)
}

// cutLocked 는 고른 주체의 열린 스트림(화면 · 후보 · 기기)을 끊고 그 수를 돌려준다(잠금 안). 부르는 자리는 커밋 뒤 신호의 End 하나다 -
// 앞에서 끊으면 롤백된 철회에도 스트림이 끊기고, 다시 붙은 스트림은 아직 철회 전 원장을 보고 통과한다.
func (h *Hub) cutLocked(match func(StreamOwner) bool, reason string) int {
	n := 0
	for s := range h.subs {
		if match(s.owner) {
			h.endLocked(s, reason)
			n++
		}
	}
	return n
}

// End 는 커밋된(또는 결과 불명인) 자격증명 끝 하나를 허브에 옮긴다: 역할 세대를 올리고(그 뒤 등록되는 구독은 새 세대다) 고르는 스트림을
// 끊는다. 두 일이 한 잠금 안이라 「세대를 올린 뒤 · 끊기 전」에 등록된 구독이 옛 세대로 남는 틈이 없다.
func (h *Hub) End(e store.CredentialEnd) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	if e.Kind == store.EndAccount && e.Gen > h.roleGen[e.ID] {
		h.roleGen[e.ID] = e.Gen
	}
	return h.cutLocked(EndMatch(e), e.Reason)
}

// Hold 는 자격증명 쓰기의 COMMIT 직전에 그 끝이 고르는 구독(그리고 보류 동안 등록되는 맞는 구독)의 새 프레임 · 승격을 멈춘다. Release 로 푼다.
func (h *Hub) Hold(match func(StreamOwner) bool) *endHold {
	h.mu.Lock()
	defer h.mu.Unlock()
	e := &endHold{match: match}
	for s := range h.subs {
		if match(s.owner) {
			s.gate.hold()
			e.subs = append(e.subs, s)
		}
	}
	h.holds[e] = struct{}{}
	return e
}

// Release 는 끝 보류를 푼다 - 커밋이면 끝 표시(End) 뒤에, 확정 롤백이면 그 자리에서 불린다.
func (h *Hub) Release(e *endHold) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.holds, e)
	for _, s := range e.subs {
		s.gate.unhold()
	}
}

// Drain 은 드레인을 표시하고 열린 스트림 전부에 끝을 표시한다(진행 중 쓰기도 기한을 당긴다). 그 뒤 등록 · 승격은 거절된다.
func (h *Hub) Drain() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.draining = true
	for s := range h.subs {
		h.endLocked(s, reasonDraining)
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

// WakePlan 은 기기들의 기기 구독에 「계획 다시 읽기」를 알린다(새 시도 · 재임대를 쓴 계획 Tx 의 커밋 뒤). 알림 깨움(Wake)과 따로 된
// 크기 1 채널이라 둘이 서로를 접지 않는다. 막지 않는다 - 커밋 길에서 불린다(Wake 와 같은 규칙).
func (h *Hub) WakePlan(machines []string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for s := range h.subs {
		if s.kind == subDevice && slices.Contains(machines, s.owner.Machine) {
			select {
			case s.plan <- struct{}{}:
			default:
			}
		}
	}
}

// Done 은 이 구독에 끝이 표시됐다는 신호다(끊기 · 밀기 · 드레인 · 만료 · 안 들림).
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
