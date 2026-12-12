package api

import (
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/service"
	"github.com/kweiza/flightdeck/internal/store"
)

// 안 들리는 기기 끊기 시험: 앞단 프록시 뒤에서는 ping 쓰기가 늘 성공해 서버가 잠든 · 망이 끊긴 기기의 스트림을 쓰기 기한으로 못 끊는다. 서버는
// 그 기기 토큰으로 입구(withAuth)를 지난 마지막 요청을 단조 시각으로 적고(Hub.noteHeard), 스트림의 재인가 맨 앞(Hub.endIfUnheard)에서
// max(마지막 맥박, 승격) 뒤 DeviceUnheard 를 넘었으면 `bye unheard` 로 끊는다. 단조 시계는 허브 칸을 끼워 밀고, 박자는 beats 로 하나씩 일으킨다 -
// 실시간 대기가 없다.

// unheardT 는 기본 끊기 문턱이다(Options.DeviceUnheard 를 안 건드린 서버의 값).
const unheardT = model.DeviceUnheardSeconds * time.Second

// monoBase 는 시험의 단조 시계 출발점이다 - 서비스 시계 · 실제 시계와 일부러 먼 값이라 시계를 섞는 결함이 크게 드러난다.
var monoBase = time.Unix(1_000_000, 0)

// unheardFix 는 단조 시계를 끼우고 박자를 시험이 일으키는 스트림 서버다(Heartbeat 한 시간 - 데이터 프레임의 「인가가 낡았다」도 안 선다).
type unheardFix struct {
	*streamFixture
	mono  *obsClock
	beats chan time.Time
}

// newUnheardFix 는 prep(서버를 다시 세울 수 있다) 뒤에 허브의 단조 시계와 박자를 끼운다.
func newUnheardFix(t *testing.T, tune func(*Options), prep func(*env)) *unheardFix {
	t.Helper()
	mono, beats := &obsClock{}, make(chan time.Time)
	mono.set(monoBase)
	f := newStreamFixture(t, tune, func(e *env) {
		if prep != nil {
			prep(e)
		}
		e.srv.hub.mono = mono.now
		e.srv.ticker = sharedBeats(beats)
	})
	return &unheardFix{streamFixture: f, mono: mono, beats: beats}
}

// sharedBeats 는 모든 기기 스트림이 같은 채널 beats 에서 박자를 받게 하는 티커 만들개다(server.ticker) - 시험이 박자 하나를 보내면 받는 스트림
// 하나가 받는다. 박자는 시험이 보낼 때만 오고 주기는 없다.
func sharedBeats(beats chan time.Time) func(time.Duration) (<-chan time.Time, func()) {
	return func(time.Duration) (<-chan time.Time, func()) { return beats, func() {} }
}

// beat 는 열린 스트림 하나에 박자 하나를 건넨다(받을 때까지 기다린다 - 받는 스트림이 하나뿐인 시험만 쓴다).
func (u *unheardFix) beat(t *testing.T, what string) {
	t.Helper()
	select {
	case u.beats <- time.Now():
	case <-time.After(streamWait):
		t.Fatalf("%s: 박자를 받는 스트림이 없다", what)
	}
}

// survives 는 박자 둘을 건네고 ping 둘을 받는다: 둘째 박자를 받았다는 것은 첫 박자의 재인가가 스트림을 닫지 않고 select 로 돌아왔다는 것이다.
func (u *unheardFix) survives(t *testing.T, d *devStream, what string) {
	t.Helper()
	u.beat(t, what+" - 첫 박자")
	u.beat(t, what+" - 둘째 박자(첫 박자 뒤 산다)")
	for pings := 0; pings < 2; {
		select {
		case fr, ok := <-d.frames:
			if !ok {
				t.Fatalf("%s: 살아야 할 스트림이 끝났다", what)
			}
			if fr.comment != "ping" {
				t.Fatalf("%s: ping 이 아닌 프레임 %q", what, fr.raw)
			}
			pings++
		case <-time.After(streamWait):
			t.Fatalf("%s: ping %d 번뿐", what, pings)
		}
	}
}

// cut 은 박자 하나를 건네고 스트림이 `bye unheard` 로 정상 끝(EOF)나는 것을 본다 - 그 박자의 ping 하나 뒤 작별이다.
func (u *unheardFix) cut(t *testing.T, d *devStream, what string) {
	t.Helper()
	u.beat(t, what)
	rest, end := d.end(t, what, streamWait)
	pings := 0
	for _, fr := range rest {
		if fr.comment == "ping" {
			pings++
		}
	}
	if byeOf(rest) != "unheard" || pings != 1 || end.err != io.EOF {
		t.Fatalf("%s: 작별 %q ping %d 끝 %v - unheard · ping 하나 · 정상 EOF 여야 한다", what, byeOf(rest), pings, end.err)
	}
}

// unheardLogs 는 끊기 INFO 줄들(원문 · 파싱)이다.
func (u *unheardFix) unheardLogs(t *testing.T) (raw []string, recs []map[string]any) {
	t.Helper()
	const msg = "기기 스트림을 끊는다 - 그 기기가 안 들린다"
	for _, l := range strings.Split(u.e.logs.String(), "\n") {
		if strings.Contains(l, msg) {
			raw = append(raw, l)
		}
	}
	for _, r := range u.e.logs.records(t) {
		if r["msg"] == msg {
			recs = append(recs, r)
		}
	}
	return raw, recs
}

// get 은 tok 으로 진짜 처리기 사슬을 지나는 요청 하나를 보내고 그 상태 코드를 낸다.
func (u *unheardFix) get(path string, opt reqOpt) int {
	return u.e.do(http.MethodGet, path, nil, opt).Code
}

// U2: 다른 요청 없이 단조를 T 넘기고 박자 하나 → `: bye unheard` · 정상 EOF · 닫힘 지표 unheard 1 · 처리기 반환 뒤 자리 0 · INFO 줄 하나
// (바닥 promoted, 기기 id 는 앞 8자만, 토큰 · 지문 없음). 기본 문턱은 model.DeviceUnheardSeconds 다. 기기 id 는 8자보다 길어야 접두 자르기를 잰다.
func TestDeviceStreamUnheardCut(t *testing.T) {
	u := newUnheardFix(t, nil, nil)
	if u.e.srv.opt.DeviceUnheard != unheardT {
		t.Fatalf("기본 끊기 문턱 %v - %v 여야 한다", u.e.srv.opt.DeviceUnheard, unheardT)
	}
	const longID = "m-kim-laptop-0123456789"
	tok := u.e.device(longID, "kim")
	d, _ := u.open(t, tok)
	u.mono.step(unheardT + time.Second)
	u.drainExits()
	u.cut(t, d, "T 넘게 안 들린 기기의 박자")
	u.exitOf(t, "/api/v1/stream", streamWait)
	m := u.metrics(t)
	if l := metricLine(m, `flightdeck_device_stream_closes_total{reason="unheard"}`); !strings.HasSuffix(l, " 1") {
		t.Fatalf("닫힘 지표 %q - unheard 1 이어야 한다", l)
	}
	if l := metricLine(m, "flightdeck_device_streams"); l != "flightdeck_device_streams 0" {
		t.Fatalf("처리기 반환 뒤 자리 %q - 0 이어야 한다", l)
	}
	raw, recs := u.unheardLogs(t)
	if len(recs) != 1 || len(raw) != 1 {
		t.Fatalf("끊기 INFO 줄 %d(원문 %d) - 하나여야 한다", len(recs), len(raw))
	}
	r := recs[0]
	if r["level"] != "INFO" || r["machine"] != longID[:8] || r["floor"] != floorPromoted || r["silent_s"] != float64(241) || r["lived_s"] != float64(241) {
		t.Fatalf("끊기 INFO 줄 %v - INFO · %s · promoted · silent_s 241 · lived_s 241 이어야 한다", r, longID[:8])
	}
	for _, secret := range []string{longID, tok, auth.Hash(tok), auth.Prefix(tok)} {
		if strings.Contains(raw[0], secret) {
			t.Fatalf("끊기 INFO 줄에 기기 id 전체 · 토큰 · 지문이 실렸다: %s", raw[0])
		}
	}
}

// U3: T − 1초에 같은 기기 토큰으로 진짜 처리기 사슬 요청 하나 → T + 1초 박자에 안 끊긴다(ping 이 온다). 그 요청에서 다시 T 를 넘기면 끊긴다(바닥 heard).
func TestDeviceStreamHeardKeepsItAlive(t *testing.T) {
	u := newUnheardFix(t, nil, nil)
	d, _ := u.open(t, u.kim)
	u.mono.step(unheardT - time.Second)
	if c := u.get("/api/v1/notifications?state=unacked", bearer(u.kim)); c != http.StatusOK {
		t.Fatalf("같은 기기 토큰 GET %d", c)
	}
	u.mono.step(2 * time.Second) // 승격 뒤 T + 1초, 맥박 뒤 2초
	u.survives(t, d, "T 안에 들린 기기")
	u.mono.step(unheardT - time.Second) // 맥박 뒤 T + 1초
	u.cut(t, d, "맥박 뒤 T 넘게 안 들림")
	_, recs := u.unheardLogs(t)
	if len(recs) != 1 || recs[0]["floor"] != floorHeard || recs[0]["silent_s"] != float64(241) {
		t.Fatalf("끊기 INFO 줄 %v - 바닥 heard · silent_s 241 하나여야 한다", recs)
	}
}

// U4: 박자의 재인가는 매번 성공해도 맥박이 아니다 - 스트림 자신의 재인가로 안 들리는 기기의 스트림이 스스로를 살리지 않는다.
func TestDeviceStreamOwnReauthIsNotAHeartbeat(t *testing.T) {
	u := newUnheardFix(t, nil, nil)
	d, _ := u.open(t, u.kim)
	u.mono.step(unheardT / 2)
	u.survives(t, d, "T/2 - 재인가 성공")
	u.mono.step(unheardT / 2)
	u.survives(t, d, "정확히 T - 넘지 않았다")
	u.mono.step(time.Second)
	u.cut(t, d, "재인가만 거듭하다 T 넘김")
}

// U5: 남의 요청은 맥박이 아니다 - 같은 계정의 화면 세션, 공용 토큰(본문에 그 기기 id 를 댄 세션 열기), 같은 계정 다른 기기 토큰. 셋 다 입구를
// 지난 뒤에도 그 기기의 스트림은 T 를 넘으면 끊긴다(바닥 promoted).
func TestDeviceStreamOthersAreNotItsHeartbeat(t *testing.T) {
	u := newUnheardFix(t, nil, nil)
	d, _ := u.open(t, u.kim)
	u.mono.step(unheardT - time.Second)
	if c := u.get("/ui/board.json?project="+testProject, u.e.webSession("kim")); c == http.StatusUnauthorized || c >= 500 {
		t.Fatalf("같은 계정 화면 세션 GET %d - 입구를 지나야 한다", c)
	}
	if c := u.e.write(http.MethodPost, "/api/v1/sessions", map[string]any{"project": testProject, "project_path": u.e.repo,
		"machine_id": "m-kim", "hostname": "m-kim", "worktree": u.e.repo, "cc_session_id": "cc-shared", "label": "공용"},
		bearer(sharedToken)).Code; c == http.StatusUnauthorized || c >= 500 {
		t.Fatalf("공용 토큰 세션 열기 %d - 입구를 지나야 한다", c)
	}
	if c := u.get("/api/v1/notifications?state=unacked", bearer(u.kim2)); c != http.StatusOK {
		t.Fatalf("같은 계정 다른 기기 GET %d", c)
	}
	u.mono.step(2 * time.Second)
	u.cut(t, d, "남의 요청만 들린 기기")
	if _, recs := u.unheardLogs(t); len(recs) != 1 || recs[0]["floor"] != floorPromoted {
		t.Fatalf("끊기 INFO 줄 %v - 바닥 promoted 하나여야 한다", recs)
	}
}

// U5(허브): 맥박은 계정 기기 토큰 주체만 - 종류 · 계정 · 기기 · 토큰 지문 중 하나라도 어긋나면 안 적는다(겹마다 따로).
func TestHubHeardOnlyAccountDeviceTokens(t *testing.T) {
	full := auth.Principal{Kind: auth.KindDevice, AccountID: "kim", MachineID: "m-kim", DeviceToken: "fp-kim"}
	cases := map[string]func(p *auth.Principal){
		"화면 세션 종류": func(p *auth.Principal) { p.Kind = auth.KindWeb },
		"공용 토큰 종류": func(p *auth.Principal) { p.Kind = auth.KindShared },
		"계정 없음":    func(p *auth.Principal) { p.AccountID = "" },
		"기기 없음":    func(p *auth.Principal) { p.MachineID = "" },
		"토큰 지문 없음": func(p *auth.Principal) { p.DeviceToken = "" },
	}
	for name, spoil := range cases {
		h := NewHub(4, nil)
		p := full
		spoil(&p)
		h.noteHeard(p)
		if len(h.heard) != 0 {
			t.Fatalf("%s: 맥박이 적혔다 %v", name, h.heard)
		}
	}
	h := NewHub(4, nil)
	h.noteHeard(full)
	if _, ok := h.heard[heardKey{account: "kim", machine: "m-kim"}]; !ok || len(h.heard) != 1 {
		t.Fatalf("계정 기기 토큰의 맥박이 (계정, 기기) 열쇠로 안 적혔다: %v", h.heard)
	}
}

// U6: 벽시계(서비스 시계)가 한 시간 뛰어도 단조가 그대로면 안 끊긴다 - 판정은 단조 시계로만 한다.
func TestDeviceStreamUnheardIgnoresWallClockSteps(t *testing.T) {
	clk := &obsClock{}
	clk.set(time.Now().UTC().Truncate(time.Second))
	u := newUnheardFix(t, nil, func(e *env) {
		e.svc = service.New(e.st, slog.New(slog.NewJSONHandler(e.logs, nil)), service.WithClock(clk.now))
		e.restart()
	})
	d, _ := u.open(t, u.kim)
	clk.step(time.Hour)
	u.survives(t, d, "서비스 시계 +1시간")
	if _, recs := u.unheardLogs(t); len(recs) != 0 {
		t.Fatalf("벽시계 걸음에 끊기 줄 %v", recs)
	}
}

// U12: 끊는 재인가는 DB 자리를 안 쓴다 - 판정이 DB 재인가(slotAuth) 앞이다. 안 끊는 박자는 자리 얻기 시도를 하나 더한다(끼움이 닿는다).
func TestDeviceStreamUnheardCutUsesNoDBSlot(t *testing.T) {
	var waits atomic.Int32
	u := newUnheardFix(t, nil, func(e *env) { e.srv.slotWait = func() { waits.Add(1) } })
	d, _ := u.open(t, u.kim)
	w0 := waits.Load()
	u.survives(t, d, "안 끊는 박자 둘")
	if got := waits.Load() - w0; got != 2 {
		t.Fatalf("안 끊는 박자 둘의 자리 얻기 시도 %d - 2 여야 한다(끼움이 재인가에 닿는가)", got)
	}
	u.mono.step(unheardT + time.Second)
	w1 := waits.Load()
	u.cut(t, d, "끊는 박자")
	if got := waits.Load() - w1; got != 0 {
		t.Fatalf("끊는 박자의 자리 얻기 시도 %d - 0 이어야 한다", got)
	}
}

// U11: 바쁜 루프도 기한을 집행한다 - 초기 재생 · 깨움 하나의 잇단 쪽은 박자 select 로 안 돌아오지만, 인가가 Heartbeat 넘게 낡은 뒤 첫 프레임 앞의
// 재인가(emit)가 판정을 지난다. 박자 채널은 한 번도 안 울린다. 인가 낡음과 안 들림이 한 단조 시계(허브 mono)라 k 번째 notify 를 쓰는 끼움에서
// 단조를 T 넘기면 인가도 함께 낡는다(Heartbeat 는 운영 기본 20초 < T) - 실시간 대기가 없고, 그 전에는 인가가 낡지 않아 DB 재인가도 안 돈다.
// 그래서 k 번째까지 나가고 k+1 번째 앞에서 끊긴다. k 가 마지막 행이면 다음 데이터 프레임이 없다 - 루프 바퀴 앞의 판정 기한(judgeDue)이 박자를
// 기다리지 않고 곧 끊는다(박자가 안 오는 이 시험에서 그 판정이 없으면 스트림이 산 채 남는다).
func TestDeviceStreamUnheardCutsBusyLoops(t *testing.T) {
	for _, tc := range []struct {
		name     string
		rows, k  int
		lastSeen bool // 참이면 Last-Event-ID 0 으로 붙어 초기 재생, 거짓이면 붙은 뒤 깨움 하나로 잇단 쪽
	}{
		{name: "초기 재생", rows: streamReplayMax, k: 50, lastSeen: true},
		{name: "잇단 쪽", rows: 2*streamPage + streamPage/2, k: streamPage + streamPage/2},
		{name: "초기 재생 마지막 행", rows: streamReplayMax, k: streamReplayMax, lastSeen: true},
		{name: "잇단 쪽 마지막 행", rows: 2*streamPage + streamPage/2, k: 2*streamPage + streamPage/2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var writes, cutAt atomic.Int32
			var u *unheardFix
			u = newUnheardFix(t, func(o *Options) { o.Heartbeat = 20 * time.Second }, func(e *env) {
				e.srv.hub.gap = func() {
					if writes.Add(1) == cutAt.Load() {
						u.mono.step(unheardT + time.Second) // 안 들림 · 인가 낡음이 함께 - 이 프레임은 나가고 다음 데이터 프레임 앞에서 잰다
					}
				}
			})
			u.ring(t, u.admin, "bulk")
			var d *devStream
			if tc.lastSeen {
				u.plant("kim", "bulk", tc.rows)
				cutAt.Store(int32(1 + tc.k)) // ready 다음 k 번째
				d, _ = u.open(t, u.kim, "Last-Event-ID", "0")
			} else {
				d, _ = u.open(t, u.kim)
				u.plant("kim", "bulk", tc.rows)
				writes.Store(0)
				cutAt.Store(int32(tc.k))
				u.e.srv.hub.Wake([]string{"kim"}, time.Now())
			}
			rest, end := d.end(t, tc.name+" 중 T 넘김", streamWait)
			notify, pings := 0, 0
			for _, fr := range rest {
				switch {
				case fr.kind() == "notify":
					notify++
				case fr.comment == "ping":
					pings++
				}
			}
			if byeOf(rest) != "unheard" || end.err != io.EOF || pings != 0 || notify != tc.k {
				t.Fatalf("%s: 작별 %q 끝 %v ping %d notify %d - unheard · EOF · ping 0 · notify %d(전체 %d)", tc.name, byeOf(rest),
					end.err, pings, notify, tc.k, tc.rows)
			}
			if l := metricLine(u.metrics(t), `flightdeck_device_stream_closes_total{reason="unheard"}`); !strings.HasSuffix(l, " 1") {
				t.Fatalf("%s: 닫힘 지표 %q - unheard 1 이어야 한다", tc.name, l)
			}
		})
	}
}

// monoBeats 는 허브 단조 시계로 도는 박자 만들개다(server.ticker): time.Ticker 처럼 만든 때부터 주기마다 울리고 채널 칸이 하나라 처리기가 바쁜
// 동안 울린 박자는 하나만 남는다. 시험이 단조를 밀 때(step) 그때까지 지난 박자를 낸다 - 실시간 대기가 없다.
type monoBeats struct {
	mono *obsClock
	mu   sync.Mutex
	all  []*monoTick
}

type monoTick struct {
	next    time.Time
	period  time.Duration
	ch      chan time.Time
	stopped bool
}

func (m *monoBeats) make(period time.Duration) (<-chan time.Time, func()) {
	m.mu.Lock()
	defer m.mu.Unlock()
	tk := &monoTick{next: m.mono.now().Add(period), period: period, ch: make(chan time.Time, 1)}
	m.all = append(m.all, tk)
	return tk.ch, func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		tk.stopped = true
	}
}

// step 은 단조를 d 만큼 밀고 그사이 울렸을 박자를 낸다(칸이 차 있으면 버린다 - time.Ticker 와 같다).
func (m *monoBeats) step(d time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.mono.step(d)
	now := m.mono.now()
	for _, tk := range m.all {
		for ; !tk.stopped && !tk.next.After(now); tk.next = tk.next.Add(tk.period) {
			select {
			case tk.ch <- tk.next:
			default:
			}
		}
	}
}

// replayCut 은 Last-Event-ID 0 으로 붙어 rows 행을 재생하는 kim 의 스트림이 끝나기를 기다려 notify · ping 수와 끊기 INFO 줄의 silent_s 를 낸다 -
// 작별은 unheard · 정상 EOF 여야 한다.
func (u *unheardFix) replayCut(t *testing.T, rows int, what string) (notify, pings int, silentS float64) {
	t.Helper()
	u.ring(t, u.admin, "bulk")
	u.plant("kim", "bulk", rows)
	d, _ := u.open(t, u.kim, "Last-Event-ID", "0")
	rest, end := d.end(t, what, streamWait)
	for _, fr := range rest {
		switch {
		case fr.kind() == "notify":
			notify++
		case fr.comment == "ping":
			pings++
		}
	}
	if byeOf(rest) != "unheard" || end.err != io.EOF {
		t.Fatalf("%s: 작별 %q 끝 %v - unheard · 정상 EOF 여야 한다", what, byeOf(rest), end.err)
	}
	_, recs := u.unheardLogs(t)
	if len(recs) != 1 {
		t.Fatalf("%s: 끊기 INFO 줄 %v - 하나여야 한다", what, recs)
	}
	silentS, _ = recs[0]["silent_s"].(float64)
	return notify, pings, silentS
}

// U14: 재생에서 대기로 넘어갈 때 판정 사이가 늘지 않는다(설계의 275초 상한 - 240 + 박자 20 + 프레임 쓰기 기한 10 + 쪽 읽기 예산 5). 마지막
// 맥박(승격)을 0초로 두고 초기 재생 중 239초에 재인가(안 들림 판정 통과) → 258초에 마지막 행(인가 19초라 재지 않는다) → 대기. 박자가 루프에
// 들어설 때 새로 만들어지면 첫 박자가 278초라 상한을 넘는다. 박자는 승격 직후 하나라 재생 동안 울린 박자가 칸에 남아, 루프에 들어서자마자 받고
// 258초에 끊는다. 박자는 허브 단조로 돌고(monoBeats) 시험은 258초 뒤로 단조를 밀지 않는다 - 끊기의 silent_s 가 곧 끊은 때다.
func TestDeviceStreamUnheardReplayToIdleKeepsTheBeat(t *testing.T) {
	var writes atomic.Int32
	var beats *monoBeats
	u := newUnheardFix(t, func(o *Options) { o.Heartbeat = 20 * time.Second }, func(e *env) {
		e.srv.hub.gap = func() {
			switch writes.Add(1) { // 1 은 ready
			case 2: // 첫 행을 쓰는 끼움 - 둘째 행 앞에서 인가가 낡아 다시 잰다(239초 ≤ 240 이라 산다)
				beats.step(239 * time.Second)
			case 3: // 둘째 행 - 셋째(마지막) 행은 258초, 인가 19초라 재지 않고 나간다
				beats.step(19 * time.Second)
			}
		}
	})
	beats = &monoBeats{mono: u.mono}
	u.e.srv.ticker = beats.make
	notify, pings, silent := u.replayCut(t, 3, "재생 끝 뒤 대기")
	if notify != 3 || pings != 1 || silent != 258 {
		t.Fatalf("notify %d ping %d silent_s %v - 3 · 박자 하나 · 258(루프에 들자마자 판정) 이어야 한다", notify, pings, silent)
	}
}

// U15: 판정 기한은 인가 낡음과 따로 센다 - 재인가가 자리를 기다린 만큼(시작 시각 started 가 판정보다 늦다) 판정이 늦지 않는다. 225초에 둘째 행 앞
// 재인가가 판정을 지나고(225 ≤ 240) 자리를 5초 기다려 인가 시작은 230초다. 246초의 셋째 행은 인가로는 새롭지만(16초) 판정 기한(21초)이 지나
// 판정만 하고 끊는다 - 인가 낡음만 보면 셋째 행이 나가고 판정이 그 뒤로 밀린다.
func TestDeviceStreamUnheardJudgeDeadlineIgnoresSlotWait(t *testing.T) {
	var writes atomic.Int32
	var slow atomic.Bool
	var u *unheardFix
	u = newUnheardFix(t, func(o *Options) { o.Heartbeat = 20 * time.Second }, func(e *env) {
		e.srv.hub.gap = func() {
			switch writes.Add(1) { // 1 은 ready
			case 2:
				u.mono.step(225 * time.Second)
				slow.Store(true) // 다음 자리 얻기(둘째 행 앞 재인가)가 5초 기다린다
			case 3:
				u.mono.step(16 * time.Second)
			}
		}
		e.srv.slotWait = func() {
			if slow.CompareAndSwap(true, false) {
				u.mono.step(5 * time.Second)
			}
		}
	})
	notify, pings, silent := u.replayCut(t, 3, "자리를 기다린 재인가 뒤")
	if notify != 2 || pings != 0 || silent != 246 {
		t.Fatalf("notify %d ping %d silent_s %v - 2 · 0 · 246(셋째 행 앞 판정) 이어야 한다", notify, pings, silent)
	}
}

// unheardHub 는 단조 시계를 끼운 허브와 승격 손잡이다.
func unheardHub(t *testing.T) (*Hub, *obsClock, func(StreamOwner) *Sub) {
	t.Helper()
	h, mono := NewHub(4, nil), &obsClock{}
	mono.set(monoBase)
	h.mono = mono.now
	return h, mono, func(o StreamOwner) *Sub {
		t.Helper()
		c, err := h.Candidate(o)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := h.Promote(c); err != nil {
			t.Fatal(err)
		}
		return c
	}
}

var (
	kimOwner = StreamOwner{Account: "kim", Machine: "m-kim", DeviceToken: "fp-kim"}
	kimHeard = auth.Principal{Kind: auth.KindDevice, AccountID: "kim", MachineID: "m-kim", DeviceToken: "fp-kim"}
)

// U1: 판정은 순수 함수 하나 - 지금 − max(맥박, 승격) 이 문턱을 **넘어야** 끊고, 맥박이 없거나 승격보다 앞이면 바닥은 승격이다. 승격 시각이
// 없으면(0) 바닥을 모르므로 판정하지 않는다(안 보임 ≠ 없음 - 0 을 바닥으로 읽으면 곧장 끊는다).
func TestUnheardFor(t *testing.T) {
	p := monoBase
	for _, c := range []struct {
		name                 string
		heard, promoted, now time.Time
		silent               time.Duration
		floor                string
		cut                  bool
	}{
		{"맥박 없음 · 정확히 T", time.Time{}, p, p.Add(unheardT), unheardT, floorPromoted, false},
		{"맥박 없음 · T + 1ns", time.Time{}, p, p.Add(unheardT + 1), unheardT + 1, floorPromoted, true},
		{"맥박이 승격 앞", p.Add(-time.Second), p, p.Add(unheardT + 1), unheardT + 1, floorPromoted, true},
		{"맥박이 승격과 같음", p, p, p.Add(unheardT + 1), unheardT + 1, floorPromoted, true},
		{"맥박이 승격 뒤 · 맥박에서 T 안", p.Add(10 * time.Second), p, p.Add(unheardT + 1), unheardT - 10*time.Second + 1, floorHeard, false},
		{"맥박이 승격 뒤 · 맥박에서 T + 1ns", p.Add(10 * time.Second), p, p.Add(10*time.Second + unheardT + 1), unheardT + 1, floorHeard, true},
		{"승격 시각 없음 · 맥박 없음", time.Time{}, time.Time{}, p.Add(unheardT + 1), 0, "", false},
		{"승격 시각 없음 · 맥박은 T 넘게 앞", p, time.Time{}, p.Add(unheardT + 1), 0, "", false},
	} {
		silent, floor, cut := unheardFor(c.heard, c.promoted, c.now, unheardT)
		if silent != c.silent || floor != c.floor || cut != c.cut {
			t.Errorf("%s: (%v, %s, %v) - (%v, %s, %v) 여야 한다", c.name, silent, floor, cut, c.silent, c.floor, c.cut)
		}
	}
}

// U7: 첫 사유가 이긴다(허브 단위, 차례대로) - 철회 · 드레인 · 밀기로 이미 끝난 구독에는 endIfUnheard 가 아무것도 안 하고 거짓이다. 같은 단조에서
// 안 끝난 구독은 참이다(대조).
func TestHubEndIfUnheardFirstReasonWins(t *testing.T) {
	h, mono, promote := unheardHub(t)
	h.lim.perDevice = 1
	revoked, evicted, live := promote(kimOwner), promote(StreamOwner{Account: "kim", Machine: "m-kim2"}), promote(StreamOwner{Account: "lee", Machine: "m-lee"})
	promote(StreamOwner{Account: "kim", Machine: "m-kim2"}) // 기기 상한 1 - evicted 를 민다
	mono.step(unheardT + time.Second)
	h.End(store.CredentialEnd{Kind: store.EndMachine, ID: "m-kim", Reason: store.EndRevoked})
	for s, want := range map[*Sub]string{revoked: store.EndRevoked, evicted: reasonEvicted} {
		if _, cut := h.endIfUnheard(s, unheardT); cut || s.gate.ended() != want {
			t.Fatalf("이미 %s 로 끝난 구독: 끊음 %v 사유 %q", want, cut, s.gate.ended())
		}
	}
	if e, cut := h.endIfUnheard(live, unheardT); !cut || live.gate.ended() != reasonUnheard || e.Floor != floorPromoted || e.Silent != unheardT+time.Second {
		t.Fatalf("대조 - 안 끝난 구독: 끊음 %v 사유 %q %+v", cut, live.gate.ended(), e)
	}
	drained := promote(StreamOwner{Account: "lee", Machine: "m-lee2"})
	mono.step(unheardT + time.Second)
	h.Drain()
	if _, cut := h.endIfUnheard(drained, unheardT); cut || drained.gate.ended() != reasonDraining {
		t.Fatalf("드레인 뒤: 끊음 %v 사유 %q", cut, drained.gate.ended())
	}
}

// U7(종류): 후보(승격 전)와 화면 구독은 안 들림 판정의 대상이 아니다 - 거짓 · 끝 표시 없음. 두 구독에 승격 시각을 억지로 찍어 둔다: 0 바닥
// 겹(unheardFor 의 「승격 시각 없음」)과 따로 종류 겹(subDevice)만 잰다.
func TestHubEndIfUnheardOnlyDeviceStreams(t *testing.T) {
	h, mono, _ := unheardHub(t)
	cand, err := h.Candidate(kimOwner)
	if err != nil {
		t.Fatal(err)
	}
	screen := h.Subscribe("", StreamOwner{Account: "kim", WebSession: "web-kim"})
	h.mu.Lock()
	cand.promoted, screen.promoted = mono.now(), mono.now()
	h.mu.Unlock()
	mono.step(unheardT + time.Second)
	for name, s := range map[string]*Sub{"후보": cand, "화면": screen} {
		if _, cut := h.endIfUnheard(s, unheardT); cut || s.gate.ended() != "" {
			t.Fatalf("%s 구독: 끊음 %v 사유 %q - 거짓 · 끝 표시 없음이어야 한다", name, cut, s.gate.ended())
		}
	}
}

// U7(재인가 단위): 이미 철회로 끝난 스트림의 재인가는 단조가 T 를 넘었어도 첫 사유(revoked)로 닫고 안 들림 INFO 줄을 안 남긴다. 판정이 집합 밖
// 구독도 끊었다고 답하면(집합 확인 없이 참) 작별 · 지표는 첫 사유 그대로라 못 보고, 이 줄만 드러낸다.
func TestDeviceStreamReauthAfterEndLeavesNoUnheardLine(t *testing.T) {
	u := newUnheardFix(t, nil, nil)
	h := u.e.srv.hub
	c, err := h.Candidate(kimOwner)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Unsubscribe(c)
	if _, err := h.Promote(c); err != nil {
		t.Fatal(err)
	}
	u.mono.step(unheardT + time.Second)
	h.End(store.CredentialEnd{Kind: store.EndMachine, ID: kimOwner.Machine, Reason: store.EndRevoked})
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // 끝난 스트림의 문맥(끝 표시가 취소한다) - DB 재인가가 자리를 못 얻어도 끝 사유가 먼저다
	ds := &deviceStream{s: u.e.srv, w: io.Discard, sub: c, account: kimOwner.Account}
	if alive := ds.reauth(ctx); alive || ds.why != store.EndRevoked {
		t.Fatalf("철회로 끝난 스트림의 재인가: 산다 %v · 사유 %q - 거짓 · revoked 여야 한다", alive, ds.why)
	}
	if raw, _ := u.unheardLogs(t); len(raw) != 0 {
		t.Fatalf("이미 끝난 스트림에 안 들림 INFO 줄: %v", raw)
	}
}

// U13: 기록 순서 - 기준점은 endIfUnheard 의 허브 잠금 임계 구역 안의 맥박 읽기다.
// (가) 맥박 먼저: 허브 잠금을 쥔 뒤 · 맥박 읽기 앞(끼움)에 온 맥박은 스트림을 살린다.
// (나) 종료 먼저: 끊긴 뒤 온 맥박은 그 구독을 되살리지 않는다(다시 재도 거짓, 그림자의 「지금 붙어 있음」도 거짓).
// (다) 큰 값: 늦게 잠금을 얻은 앞 시각의 맥박이 뒤 시각을 덮지 않는다.
func TestHubUnheardRecordOrder(t *testing.T) {
	h, mono, promote := unheardHub(t)
	s := promote(kimOwner)
	mono.step(unheardT + time.Second)
	h.unheardGap = func() { h.noteHeard(kimHeard) }
	if _, cut := h.endIfUnheard(s, unheardT); cut {
		t.Fatal("(가) 허브 잠금 뒤 · 맥박 읽기 앞에 온 맥박이 스트림을 못 살렸다")
	}
	h.unheardGap = nil

	mono.step(unheardT + time.Second)
	if _, cut := h.endIfUnheard(s, unheardT); !cut {
		t.Fatal("(나) 전제: 맥박 뒤 T 넘게 안 들렸는데 안 끊겼다")
	}
	h.noteHeard(kimHeard)
	if _, cut := h.endIfUnheard(s, unheardT); cut || s.gate.ended() != reasonUnheard {
		t.Fatalf("(나) 끊긴 뒤 맥박: 다시 끊음 %v 사유 %q", cut, s.gate.ended())
	}
	if h.StreamSnapshot().Live["m-kim"] {
		t.Fatal("(나) 끊긴 뒤 맥박이 「지금 붙어 있음」을 되살렸다")
	}

	lee := auth.Principal{Kind: auth.KindDevice, AccountID: "lee", MachineID: "m-lee", DeviceToken: "fp-lee"}
	t2 := mono.now()
	h.noteHeard(lee)
	mono.step(-10 * time.Second)
	h.noteHeard(lee) // 앞 시각을 늦게 적는 요청
	if got := h.heard[heardKey{account: "lee", machine: "m-lee"}]; !got.Equal(t2) {
		t.Fatalf("(다) 맥박 %v - 큰 값 %v 여야 한다", got, t2)
	}
}

// U8: 감사(소스) - Hub.noteHeard 를 부르는 자리는 요청 입구(withAuth) 하나, endIfUnheard 를 부르는 자리는 스트림의 판정(deviceStream.stillHeard)
// 하나이고 그 판정을 부르는 자리는 재인가 · 데이터 프레임 관문(emit) · 루프 바퀴 셋이다. 맥박을 다른 자리(스트림 재인가 · 멱등 재생)에서 세거나
// 판정을 박자 갈래에만 두면 여기서 빨갛다. 모두 소문자라 꾸러미 밖에서는 컴파일러가 막고, 꾸러미 안은 호출만이 아니라 선택자 참조 전부(메서드 값
// `f := h.noteHeard` · 메서드 식 · 꾸러미 범위 선언)를 센다.
func TestUnheardCallSites(t *testing.T) {
	dir := apiSourceDir(t)
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	sites := map[string][]string{}
	files := 0
	for _, en := range entries {
		if !strings.HasSuffix(en.Name(), ".go") || strings.HasSuffix(en.Name(), "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, filepath.Join(dir, en.Name()), nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		files++
		for _, d := range f.Decls {
			name := "<꾸러미 범위>"
			if fn, ok := d.(*ast.FuncDecl); ok {
				name = fn.Name.Name
				if fn.Recv != nil && len(fn.Recv.List) == 1 {
					if star, ok := fn.Recv.List[0].Type.(*ast.StarExpr); ok {
						if id, ok := star.X.(*ast.Ident); ok {
							name = "(*" + id.Name + ")." + name
						}
					}
				}
			}
			ast.Inspect(d, func(n ast.Node) bool {
				if sel, ok := n.(*ast.SelectorExpr); ok && slices.Contains([]string{"noteHeard", "endIfUnheard", "stillHeard"}, sel.Sel.Name) {
					sites[sel.Sel.Name] = append(sites[sel.Sel.Name], name)
				}
				return true
			})
		}
	}
	if files < 10 {
		t.Fatalf("훑은 소스 %d 개 - 훑기가 무너졌다", files)
	}
	slices.Sort(sites["stillHeard"])
	if !slices.Equal(sites["noteHeard"], []string{"(*server).withAuth"}) || !slices.Equal(sites["endIfUnheard"], []string{"(*deviceStream).stillHeard"}) ||
		!slices.Equal(sites["stillHeard"], []string{"(*deviceStream).emit", "(*deviceStream).loop", "(*deviceStream).reauth"}) {
		t.Fatalf("참조 자리 %v - noteHeard 는 withAuth 하나, endIfUnheard 는 deviceStream.stillHeard 하나, stillHeard 는 emit · loop · reauth 여야 한다",
			sites)
	}
}
