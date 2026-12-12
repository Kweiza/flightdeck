package api

import (
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/gitreader"
	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/service"
)

// 관측 그림자의 기기 몫 「조용함」을 **진짜 허브**와 이어서 잰다: 기기 스트림은 실제 HTTP 서버의 GET /api/v1/stream 으로 붙고 떨어지며(처리기의
// 승격 · 구독 해제 · 안 들리는 기기 끊기), 관측은 실제 PUT 처리기가 받고(받은 시각 = 서비스 시계), pick 은 실제 선점 처리기가 부른다 - 그림자의
// 배경 계산이 허브의 StreamSnapshot(T_cap 에 뜬 값)을 그대로 읽는다. judge 시험은 재료(HubSeen · HubKnown)를 손으로 넣고, 허브 시험은 그림자 없이
// 재므로 둘의 이음매(「관측 뒤 떨어진 스트림」 · 「안 들려 끊긴 스트림」이 seen 으로 가느냐)는 여기서만 보인다.

// quietFix 는 그림자를 켠 서비스(마운트 기기 m-mount, 손으로 미는 서비스 시계) 위의 스트림 서버다 - 허브의 단조 시계와 박자도 시험이 끼운다
// (unheardFix). 관측을 올리고 스트림을 붙였다 떼는 기기는 관리자 계정의 m-obs 이고, pick 은 관리자 기기 m-admin 의 세션(cc-reg)이 한다 - pick 이
// 보는 남의 카드는 m-obs 의 세션 하나다.
type quietFix struct {
	*unheardFix
	clk   *obsClock
	obs   string // m-obs 의 기기 토큰
	self  string // pick 하는 세션(cc-reg)
	picks int    // 지금까지 만든 pick 카드 수(카드 id q-<n>)
}

const quietMachine = "m-obs"

func newQuietFix(t *testing.T) *quietFix {
	t.Helper()
	clk := &obsClock{}
	// 실제 시계보다 **앞**(과거)에 둔다: 허브가 붙은 · 떨어진 시각을 실제 시계로 적는 결함은 그 값이 늘 받은 시각 R 뒤라 seen 으로 새고,
	// 「떨어짐」 장면이 빨갛게 된다(서비스 시계가 실제 시계 뒤면 그 결함이 R 앞이 되어 눈에 안 보인다). m-obs 의 last_seen 은 세션 열기
	// (TouchMachine)가 이 시계로 다시 찍는다 - pick 이 그 전제(관측 뒤 말 없음)를 원장에서 먼저 잰다.
	clk.set(time.Now().UTC().Add(-time.Hour).Truncate(time.Second))
	u := newUnheardFix(t, nil, func(e *env) {
		svc := service.New(e.st, slog.New(slog.NewJSONHandler(e.logs, nil)), service.WithClock(clk.now),
			service.WithObsShadow("m-mount", func(r string) service.ShadowReader { return gitreader.New(r) }, nil))
		t.Cleanup(func() { svc.Close(time.Minute) })
		e.svc = svc
		e.restart()
	})
	q := &quietFix{unheardFix: u, clk: clk, obs: u.e.device(quietMachine, u.adminID)}
	q.self = u.e.rawCell("SELECT id FROM session WHERE cc_session_id = 'cc-reg'")
	u.e.openSessionWith("cc-obs", map[string]any{"hostname": "host-obs"}, bearer(q.obs))
	return q
}

// attach 는 m-obs 의 기기 스트림을 붙이고(ready 까지 - 승격이 끝났다), detach 는 클라이언트가 끊고 처리기가 반환(구독 해제)하기를 기다린다.
func (q *quietFix) attach(t *testing.T) *devStream {
	t.Helper()
	d, _ := q.open(t, q.obs)
	return d
}

func (q *quietFix) detach(t *testing.T, d *devStream) {
	t.Helper()
	q.drainExits()
	d.cancel()
	q.exitOf(t, "/api/v1/stream", streamWait)
}

// put 은 m-obs 의 관측 하나를 실제 PUT 처리기로 올린다(받은 시각 = 지금 서비스 시계).
func (q *quietFix) put(t *testing.T) {
	t.Helper()
	doc := obsDoc(1, map[string]any{"worktrees": []any{map[string]any{"path": q.e.repo, "is_main": true, "head_sha": obsSHA(1),
		"changed": map[string]any{"paths": []string{}}, "uncommitted": map[string]any{"paths": []string{}}}}})
	if out := decodeResult(t, q.e.putObsRaw(strings.NewReader(jsonOf(t, doc)), bearer(q.obs))); !out.Accepted || out.Unchanged {
		t.Fatalf("관측이 새 행이 아니다: %+v", out)
	}
}

// observed 는 모든 장면의 머리다: 세션 열기(마지막 신호 - newQuietFix) → 스트림 붙음 → 관측 R. 붙은 스트림을 낸다.
func (q *quietFix) observed(t *testing.T) *devStream {
	t.Helper()
	q.clk.step(time.Second)
	d := q.attach(t)
	q.clk.step(time.Second)
	q.put(t)
	q.clk.step(time.Second)
	return d
}

// settle 은 스트림 d 에 박자 하나를 건네고 그 박자의 재인가가 끝나기를 기다린다: 스트림이 다음 박자를 받으면(재인가 뒤 select 로 돌아왔다)
// 빈 글, 스트림이 끝나면 그 작별 사유다. 끊김을 단정하지 않고 보고만 한다 - 이음매 장면의 빨강은 pick 의 단정에서 나야 끊기 · 맥박 변이가 그
// 단정을 움직이는지 잰다. 박자 보내기는 스트림 끝과 함께 기다린다: 앞 settle 의 둘째 박자 재인가가 시험이 단조를 민 뒤에 돌아 그 값으로
// 끊으면 다음 박자를 받을 스트림이 없다 - 그때도 결과(끊김 · 사유)는 같다.
func (q *quietFix) settle(t *testing.T, d *devStream) string {
	t.Helper()
	for range 2 {
		select {
		case q.beats <- time.Now():
		case <-d.fin:
			var rest []devFrame
			for fr := range d.frames {
				rest = append(rest, fr)
			}
			if bye := byeOf(rest); bye != "" {
				return bye
			}
			return "(작별 없이 끝)"
		case <-time.After(streamWait):
			t.Fatalf("박자를 받는 스트림도 스트림 끝도 %v 안에 없다", streamWait)
		}
	}
	return ""
}

// pick 은 m-admin 의 세션으로 새 카드 하나를 선점하고, 그림자의 배경 계산이 끝나기를 기다려 그 pick 의 남의 기기 몫(other/idle) 계수를 낸다
// (/metrics 누계의 이 pick 몫 - 한 시험에서 여러 번 불러도 된다).
func (q *quietFix) pick(t *testing.T) judge.ShadowPickCount {
	t.Helper()
	// 기기 몫의 재료가 조용함 쪽인지 원장에서 먼저 잰다: 행이 하나이고 기기가 관측 뒤 말이 없다(last_seen ≤ received_at). 아니면 아래 계수가
	// 허브가 아닌 다른 까닭으로 갈린다.
	if got := q.e.rawCell("SELECT count(*) || ':' || bool_and(m.last_seen <= o.received_at) FROM observation_repo o JOIN machine m ON m.id = o.machine_id WHERE o.machine_id = " +
		sqlLit(quietMachine)); got != "1:true" {
		t.Fatalf("전제: m-obs 관측 행 · 말 없음 %s - 1:true 여야 한다", got)
	}
	jobs := func(tl *judge.ShadowTally) (done, all int64) {
		if tl == nil {
			return 0, 0
		}
		return tl.PickJobs["done"], tl.PickJobs["done"] + tl.PickJobs["read_failed"] + tl.PickJobs["busy"]
	}
	before := q.e.svc.ObsShadowMetrics().ByScope["ops"]
	done0, all0 := jobs(before)
	q.picks++
	id, adm := "q-"+strconv.Itoa(q.picks), bearer(q.admin)
	q.e.okBody(t, q.e.write(http.MethodPost, "/api/v1/items", map[string]any{"project": testProject, "session_id": q.self, "id": id,
		"title": "t", "body": "b", "paths": []string{"a.go"}}, adm), "카드 "+id)
	q.e.okBody(t, q.e.write(http.MethodPost, "/api/v1/items/"+id+"/claim", map[string]any{"project": testProject, "session_id": q.self}, adm), "선점 "+id)
	deadline := time.Now().Add(streamWait)
	for {
		tl := q.e.svc.ObsShadowMetrics().ByScope["ops"]
		if done, all := jobs(tl); all > all0 {
			if done-done0 != 1 || all-all0 != 1 {
				t.Fatalf("pick 그림자 작업 %v(앞 done %d · 전체 %d) - 이 pick 의 done 1 이어야 한다", tl.PickJobs, done0, all0)
			}
			pc := otherIdleSince(tl, before)
			if pc.Devices != 1 {
				t.Fatalf("other/idle 기기 몫 %+v · 전체 %v - m-obs 하나여야 한다", pc, tl.Pick)
			}
			return pc
		}
		if time.Now().After(deadline) {
			t.Fatalf("pick 그림자 계산이 %v 안에 안 끝났다", streamWait)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// otherIdleSince 는 누계 before(없으면 0) 뒤 늘어난 other/idle 기기 몫이다.
func otherIdleSince(after, before *judge.ShadowTally) judge.ShadowPickCount {
	a, b := after.PickOf("other", "idle"), &judge.ShadowPickCount{}
	if before != nil {
		b = before.PickOf("other", "idle")
	}
	out := judge.ShadowPickCount{Devices: a.Devices - b.Devices, Superseded: a.Superseded - b.Superseded, Fresh: a.Fresh - b.Fresh,
		Quiet: a.Quiet - b.Quiet, Unknown: map[string]int64{}}
	for k, n := range a.Unknown {
		if d := n - b.Unknown[k]; d != 0 {
			out.Unknown[k] = d
		}
	}
	return out
}

// wantShare 는 pick 하나의 기기 몫이 quiet 면 quiet 1, 아니면 미확인 why 1 이고 fresh 0 인지다.
func wantShare(t *testing.T, what string, pc judge.ShadowPickCount, quiet int64, why string) {
	t.Helper()
	var unknown int64
	for _, n := range pc.Unknown {
		unknown += n
	}
	if pc.Quiet != quiet || why != "" && (unknown != 1 || pc.Unknown[why] != 1) || why == "" && unknown != 0 || pc.Fresh != 0 {
		t.Fatalf("%s: 기기 몫 %+v - quiet %d · 미확인 %q 여야 한다", what, pc, quiet, why)
	}
}

// TestObsShadowQuietThroughTheRealHub 는 장면마다 m-obs 의 기기 몫이 어디로 가는지다. 모든 장면이 같은 순서다: 세션 열기(마지막 신호) →
// 스트림 붙음 → 관측 R → (장면) → 시계를 11분 밀어 나이 > 120초 · 시간대 idle → pick. 장면은 서버가 스트림을 끊었으면 그 작별 사유를 내고,
// 그것은 pick 단정 **뒤에** 잰다(끊기 · 맥박 변이가 pick 단정에서 빨개지게).
//   - 떨어짐: R 때 붙어 있다 그 뒤 떨어졌다 → quiet(관측 뒤 사라진 기기).
//   - 붙어 있음(박자 전): 지금도 붙어 있다 → seen → slow_cadence.
//   - R 뒤 다시 붙음: 떨어졌다 R 뒤에 다시 붙고 또 떨어졌다 → 그 붙음이 seen → slow_cadence(지금 붙어 있지 않아도).
//   - 시계가 R 앞으로 간 동안 다시 붙음: 붙은 시각이 R 앞이지만 실제로는 R 뒤다 → 허브가 역행을 보고 선후를 모른다 → unseen(받은 시각을
//     허브 시계로 찍어야 그 역행이 보인다).
//   - 허브가 R 뒤에 섬: 떨어진 뒤 서버가 다시 섰다 → 허브가 R 뒤를 모른다 → unseen.
//   - T 안에 들림 + 박자: R 뒤 그 기기 토큰 GET 하나(세션 열기가 아니라 last_seen 은 그대로)가 맥박이라, 승격 뒤 T 를 넘긴 박자에도 안 끊긴다 →
//     지금 붙어 있음 → slow_cadence.
//   - R 뒤 다시 붙었다 잠듦 + 박자: R 뒤 다시 붙은 스트림이 T 넘게 안 들려 끊긴다 → 끊겨도 R 뒤의 붙음이 seen → slow_cadence. 「끊김 =
//     quiet」가 아니다.
func TestObsShadowQuietThroughTheRealHub(t *testing.T) {
	for _, c := range []struct {
		name  string
		scene func(t *testing.T, q *quietFix, d *devStream) string // 서버가 끊었으면 그 작별 사유(아니면 빈 글)
		bye   string
		quiet int64
		why   string
	}{
		{"떨어짐", func(t *testing.T, q *quietFix, d *devStream) string { q.detach(t, d); return "" }, "", 1, ""},
		{"붙어 있음(박자 전)", func(*testing.T, *quietFix, *devStream) string { return "" }, "", 0, judge.WhySlowCadence},
		{"R 뒤 다시 붙음", func(t *testing.T, q *quietFix, d *devStream) string {
			q.detach(t, d)
			q.clk.step(time.Second)
			again := q.attach(t)
			q.clk.step(time.Second)
			q.detach(t, again)
			return ""
		}, "", 0, judge.WhySlowCadence},
		{"시계가 R 앞으로 간 동안 다시 붙음", func(t *testing.T, q *quietFix, d *devStream) string {
			q.detach(t, d)
			q.clk.step(-30 * time.Second)
			again := q.attach(t)
			q.clk.step(time.Second)
			q.detach(t, again)
			return ""
		}, "", 0, judge.WhyUnseen},
		{"허브가 R 뒤에 섬", func(t *testing.T, q *quietFix, d *devStream) string {
			q.detach(t, d)
			q.clk.step(time.Second)
			q.e.restart()
			return ""
		}, "", 0, judge.WhyUnseen},
		{"T 안에 들림 + 박자", func(t *testing.T, q *quietFix, d *devStream) string {
			q.mono.step(unheardT - time.Second)
			if c := q.get("/api/v1/notifications?state=unacked", bearer(q.obs)); c != http.StatusOK {
				t.Fatalf("m-obs 기기 토큰 GET %d", c)
			}
			q.mono.step(2 * time.Second) // 승격 뒤 T + 1초, 맥박 뒤 2초
			return q.settle(t, d)
		}, "", 0, judge.WhySlowCadence},
		{"R 뒤 다시 붙었다 잠듦 + 박자", func(t *testing.T, q *quietFix, d *devStream) string {
			q.detach(t, d)
			q.clk.step(time.Second)
			again := q.attach(t)
			q.mono.step(unheardT + time.Second)
			return q.settle(t, again)
		}, "unheard", 0, judge.WhySlowCadence},
	} {
		t.Run(c.name, func(t *testing.T) {
			q := newQuietFix(t)
			d := q.observed(t)
			bye := c.scene(t, q, d)
			q.clk.step(11 * time.Minute)
			wantShare(t, c.name, q.pick(t), c.quiet, c.why)
			if bye != c.bye {
				t.Fatalf("%s: 서버가 끊은 작별 %q - %q 여야 한다", c.name, bye, c.bye)
			}
		})
	}
}

// TestObsShadowUnheardCutQuietUntilReattach 는 끊긴 뒤 다시 붙기 전의 순서다: R 뒤 그 기기에서 아무 요청도 없이 T 를 넘기면 박자의 재인가가
// 스트림을 끊고, 그 뒤 pick 은 quiet 다. 잠든 · 망이 끊긴 기기와 REST 만 인증 입구에 못 닿는 살아 있는 기기는 서버에 같은 모양이라, 뒤의 경우라면
// 이 quiet 는 거짓이다(서버는 못 가른다 - 알려진 비용). 그 사이의 박자(T/2)는 재인가가 성공해도 맥박이 아니다(스트림 자신의 재인가로 살아남지
// 않는다). 이어서 기기가 다시 붙으면 다시 붙은 스트림이 지금 붙어 있어 seen 이고 다음 pick 은 slow_cadence 다 - 거짓 quiet 는 다시 붙기
// 전까지다(둘째 pick 은 붙어 있음 갈래로 seen 이다 - 붙은 시각이 R 뒤라 seen 인 갈래는 「R 뒤 다시 붙었다 잠듦 + 박자」 장면이 잰다).
func TestObsShadowUnheardCutQuietUntilReattach(t *testing.T) {
	q := newQuietFix(t)
	d := q.observed(t)
	q.mono.step(unheardT / 2)
	mid := q.settle(t, d)
	q.mono.step(unheardT/2 + time.Second)
	bye := q.settle(t, d)
	q.clk.step(11 * time.Minute)
	wantShare(t, "끊긴 뒤 다시 붙기 전", q.pick(t), 1, "")
	if mid != "" || bye != "unheard" {
		t.Fatalf("서버가 끊은 작별: T/2 %q · T + 1초 %q - 빈 글 · unheard 여야 한다", mid, bye)
	}
	q.clk.step(time.Second)
	q.attach(t)
	q.clk.step(time.Second)
	wantShare(t, "다시 붙은 뒤", q.pick(t), 0, judge.WhySlowCadence)
}
