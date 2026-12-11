package api

import (
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/gitreader"
	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/service"
)

// 관측 그림자의 기기 몫 「조용함」을 **진짜 허브**와 이어서 잰다: 기기 스트림은 실제 HTTP 서버의 GET /api/v1/stream 으로 붙고 떨어지며(처리기의
// 승격 · 구독 해제), 관측은 실제 PUT 처리기가 받고(받은 시각 = 서비스 시계), pick 은 실제 선점 처리기가 부른다 - 그림자의 배경 계산이
// 허브의 StreamSnapshot(T_cap 에 뜬 값)을 그대로 읽는다. judge 시험은 재료(HubSeen · HubKnown)를 손으로 넣고, 허브 시험은 그림자 없이 재므로 둘의 이음매
// (「관측 뒤 떨어진 스트림」이 seen 으로 가느냐)는 여기서만 보인다.

// quietFix 는 그림자를 켠 서비스(마운트 기기 m-mount, 손으로 미는 서비스 시계) 위의 스트림 서버다. 관측을 올리고 스트림을 붙였다 떼는
// 기기는 관리자 계정의 m-obs 이고, pick 은 관리자 기기 m-admin 의 세션(cc-reg)이 한다 - pick 이 보는 남의 카드는 m-obs 의 세션 하나다.
type quietFix struct {
	*streamFixture
	clk  *obsClock
	obs  string // m-obs 의 기기 토큰
	self string // pick 하는 세션(cc-reg)
}

const quietMachine = "m-obs"

func newQuietFix(t *testing.T) *quietFix {
	t.Helper()
	clk := &obsClock{}
	// 실제 시계보다 **앞**(과거)에 둔다: 허브가 붙은 · 떨어진 시각을 실제 시계로 적는 결함은 그 값이 늘 받은 시각 R 뒤라 seen 으로 새고,
	// 「떨어짐」 장면이 빨갛게 된다(서비스 시계가 실제 시계 뒤면 그 결함이 R 앞이 되어 눈에 안 보인다). m-obs 의 last_seen 은 세션 열기
	// (TouchMachine)가 이 시계로 다시 찍는다 - pick 이 그 전제(관측 뒤 말 없음)를 원장에서 먼저 잰다.
	clk.set(time.Now().UTC().Add(-time.Hour).Truncate(time.Second))
	f := newStreamFixture(t, nil, func(e *env) {
		svc := service.New(e.st, slog.New(slog.NewJSONHandler(e.logs, nil)), service.WithClock(clk.now),
			service.WithObsShadow("m-mount", func(r string) service.ShadowReader { return gitreader.New(r) }, nil))
		t.Cleanup(func() { svc.Close(time.Minute) })
		e.svc = svc
		e.restart()
	})
	q := &quietFix{streamFixture: f, clk: clk, obs: f.e.device(quietMachine, f.adminID)}
	q.self = f.e.rawCell("SELECT id FROM session WHERE cc_session_id = 'cc-reg'")
	f.e.openSessionWith("cc-obs", map[string]any{"hostname": "host-obs"}, bearer(q.obs))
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

// pick 은 m-admin 의 세션으로 새 카드 하나를 선점하고, 그림자의 배경 계산이 끝나기를 기다려 남의 기기 몫(other/idle) 계수를 낸다.
func (q *quietFix) pick(t *testing.T) *judge.ShadowPickCount {
	t.Helper()
	// 기기 몫의 재료가 조용함 쪽인지 원장에서 먼저 잰다: 행이 하나이고 기기가 관측 뒤 말이 없다(last_seen ≤ received_at). 아니면 아래 계수가
	// 허브가 아닌 다른 까닭으로 갈린다.
	if got := q.e.rawCell("SELECT count(*) || ':' || bool_and(m.last_seen <= o.received_at) FROM observation_repo o JOIN machine m ON m.id = o.machine_id WHERE o.machine_id = " +
		sqlLit(quietMachine)); got != "1:true" {
		t.Fatalf("전제: m-obs 관측 행 · 말 없음 %s - 1:true 여야 한다", got)
	}
	adm := bearer(q.admin)
	q.e.okBody(t, q.e.write(http.MethodPost, "/api/v1/items", map[string]any{"project": testProject, "session_id": q.self, "id": "q-1",
		"title": "t", "body": "b", "paths": []string{"a.go"}}, adm), "카드")
	q.e.okBody(t, q.e.write(http.MethodPost, "/api/v1/items/q-1/claim", map[string]any{"project": testProject, "session_id": q.self}, adm), "선점")
	deadline := time.Now().Add(streamWait)
	for {
		tl := q.e.svc.ObsShadowMetrics().ByScope["ops"]
		if tl != nil && tl.PickJobs["done"]+tl.PickJobs["read_failed"]+tl.PickJobs["busy"] > 0 {
			if tl.PickJobs["done"] != 1 {
				t.Fatalf("pick 그림자 작업 %v - done 1 이어야 한다", tl.PickJobs)
			}
			pc := tl.PickOf("other", "idle")
			if pc.Devices != 1 {
				t.Fatalf("other/idle 기기 몫 %+v · 전체 %v - m-obs 하나여야 한다", *pc, tl.Pick)
			}
			return pc
		}
		if time.Now().After(deadline) {
			t.Fatalf("pick 그림자 계산이 %v 안에 안 끝났다", streamWait)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestObsShadowQuietThroughTheRealHub 는 장면마다 m-obs 의 기기 몫이 어디로 가는지다. 모든 장면이 같은 순서다: 세션 열기(마지막 신호) →
// 스트림 붙음 → 관측 R → (장면) → 시계를 11분 밀어 나이 > 120초 · 시간대 idle → pick.
//   - 떨어짐: R 때 붙어 있다 그 뒤 떨어졌다 → quiet(관측 뒤 사라진 기기).
//   - 붙어 있음: 지금도 붙어 있다 → seen → slow_cadence.
//   - R 뒤 다시 붙음: 떨어졌다 R 뒤에 다시 붙고 또 떨어졌다 → 그 붙음이 seen → slow_cadence(지금 붙어 있지 않아도).
//   - 시계가 R 앞으로 간 동안 다시 붙음: 붙은 시각이 R 앞이지만 실제로는 R 뒤다 → 허브가 역행을 보고 선후를 모른다 → unseen(받은 시각을
//     허브 시계로 찍어야 그 역행이 보인다).
//   - 허브가 R 뒤에 섬: 떨어진 뒤 서버가 다시 섰다 → 허브가 R 뒤를 모른다 → unseen.
func TestObsShadowQuietThroughTheRealHub(t *testing.T) {
	for _, c := range []struct {
		name  string
		scene func(t *testing.T, q *quietFix, d *devStream)
		quiet int64
		why   string
	}{
		{"떨어짐", func(t *testing.T, q *quietFix, d *devStream) { q.detach(t, d) }, 1, ""},
		{"붙어 있음", func(*testing.T, *quietFix, *devStream) {}, 0, judge.WhySlowCadence},
		{"R 뒤 다시 붙음", func(t *testing.T, q *quietFix, d *devStream) {
			q.detach(t, d)
			q.clk.step(time.Second)
			again := q.attach(t)
			q.clk.step(time.Second)
			q.detach(t, again)
		}, 0, judge.WhySlowCadence},
		{"시계가 R 앞으로 간 동안 다시 붙음", func(t *testing.T, q *quietFix, d *devStream) {
			q.detach(t, d)
			q.clk.step(-30 * time.Second)
			again := q.attach(t)
			q.clk.step(time.Second)
			q.detach(t, again)
		}, 0, judge.WhyUnseen},
		{"허브가 R 뒤에 섬", func(t *testing.T, q *quietFix, d *devStream) {
			q.detach(t, d)
			q.clk.step(time.Second)
			q.e.restart()
		}, 0, judge.WhyUnseen},
	} {
		t.Run(c.name, func(t *testing.T) {
			q := newQuietFix(t)
			q.clk.step(time.Second)
			d := q.attach(t)
			q.clk.step(time.Second)
			q.put(t)
			q.clk.step(time.Second)
			c.scene(t, q, d)
			q.clk.step(11 * time.Minute)
			pc := q.pick(t)
			var unknown int64
			for _, n := range pc.Unknown {
				unknown += n
			}
			if pc.Quiet != c.quiet || c.why != "" && (unknown != 1 || pc.Unknown[c.why] != 1) || c.why == "" && unknown != 0 || pc.Fresh != 0 {
				t.Fatalf("기기 몫 %+v - quiet %d · 미확인 %q 여야 한다", *pc, c.quiet, c.why)
			}
		})
	}
}
