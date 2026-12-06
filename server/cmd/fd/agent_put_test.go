//go:build unix

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
)

// fd agent 의 연결 · 세션 목록 PUT · 점유 쪽: 서버 agent 마다 새 run, stale 은 차지가 아니다, 확정 거절은 같은 본문을 되풀이하지 않고 짚인
// 세션만 빼며, 결과 불명만 같은 본문으로 재생하고, 충돌 대기 뒤에는 다시 훑는다. 유효한 PUT 마다 회수, 미확인 맞추기는 끝까지 읽었을 때만
// 완료, 연결이 없는 동안의 PUT 은 관측 번호를 안 올린다. 스트림의 머리 · 오류 본문 기한과 읽기 고루틴의 끝, 전송 직전 평문 동의.

// unitAgent 는 agent 실행(supervise) 없이 지은 서버 agent 하나다 - 전송 · 스트림 · 훑기 한 자리를 곧장 부르는 시험용이다.
func unitAgent(t *testing.T, env map[string]string, rawURL, consent string, k agentKnobs) *serverAgent {
	t.Helper()
	root := env["FD_STATE_DIR"]
	top, err := openPrivDir(root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(top.close)
	dir, err := top.sub(agentDirName)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(dir.close)
	r := &agentRunner{get: envOf(env), home: env["HOME"], root: root, top: top, dir: dir,
		id: strings.Repeat("a", 32), salt: strings.Repeat("5", 32), log: quietLogger(), k: k}
	origin, _ := OriginOf(rawURL)
	return newServerAgent(r, serverSpec{Name: agentTestServer, URL: rawURL, Origin: origin, Token: agentTestToken, Account: agentTestAccount,
		Machine: agentTestMachine, Consent: consent}, func() {})
}

// obsOf 는 PUT 하나에 실린 세션 id 의 관측 번호다(없으면 0).
func obsOf(p model.DeviceSessionsPut, id string) int64 {
	for _, o := range p.Sessions {
		if o.ID == id {
			return o.Obs
		}
	}
	return 0
}

func carries(p model.DeviceSessionsPut, id string) bool { return obsOf(p, id) > 0 }

// occupancy 는 서버의 점유 판정(judge.ChargeOccupancy · SessionsSeq)을 줄여 흉내 낸 것이다: 같은 run 의 차지는 재생(옛 번호면 stale),
// 다른 run 의 차지는 새 세대, 세대 > 0 은 지금 점유일 때만. stales 는 stale 로 답한 수다.
type occupancy struct {
	mu               sync.Mutex
	run              string
	gen, seq, stales int64
}

func (o *occupancy) staleCount() int64 {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.stales
}

func (o *occupancy) reply(p model.DeviceSessionsPut) *fakeReply {
	o.mu.Lock()
	defer o.mu.Unlock()
	res := model.DeviceSessionsResult{Unknown: []string{}, AliveS: model.DeviceAliveSeconds}
	switch {
	case p.Gen == 0 && p.Run != o.run:
		o.run, o.gen, o.seq = p.Run, o.gen+1, p.Seq
	case p.Gen != 0 && (p.Run != o.run || p.Gen != o.gen):
		return fdErrReply(http.StatusConflict, model.CodeAgentSuperseded, nil)
	case p.Seq < o.seq:
		res.Stale = true
		o.stales++
	case p.Seq == o.seq:
		res.Unchanged = true
	default:
		o.seq = p.Seq
	}
	res.Gen, res.Accepted = o.gen, len(p.Sessions)
	return jsonReply(http.StatusOK, res)
}

// 같은 기기의 토큰을 바꾸면 서버 agent 가 새로 서고, 그 첫 PUT 은 새 run 의 차지(gen 0 · prev_gen = 상태 파일의 gen)다 - 옛 run 을 그대로
// 쓰면 서버는 옛 실행의 재생으로 보고(옛 seq 가 더 크다) stale 만 준다.
func TestAgentTokenSwapNewRun(t *testing.T) {
	r := newAgentRig(t)
	occ := &occupancy{}
	r.f.set(func() { r.f.putFn = func(_ int, p model.DeviceSessionsPut) *fakeReply { return occ.reply(p) } })
	r.start()
	r.f.nextConn(t, 5*time.Second)
	waitFor(t, 5*time.Second, "차지 뒤 번호가 몇 번 오름", func() bool { return r.state().Gen == 1 && len(r.f.putsCopy()) >= 4 })
	oldRun := r.f.putsCopy()[0].Run
	const alt = "fdd_" + "AltTokenAltTokenAltTokenAltTokenAltTokenAlt"
	r.f.set(func() { r.f.altToken = alt })
	path, _ := ConfigPath(envOf(r.env), r.home)
	origin, _ := OriginOf(r.f.srv.URL)
	if err := SaveToken(path, agentTestServer, StoredToken{Origin: origin, Token: alt, DeviceID: agentTestMachine}); err != nil {
		t.Fatal(err)
	}
	var first model.DeviceSessionsPut
	waitFor(t, 5*time.Second, "토큰 교체 뒤 새 run 의 PUT", func() bool {
		for _, p := range r.f.putsCopy() {
			if p.Run != oldRun {
				first = p
				return true
			}
		}
		return false
	})
	if first.Gen != 0 || first.PrevGen == nil || *first.PrevGen != 1 {
		t.Fatalf("새 서버 agent 의 첫 PUT = %s, 새 run 의 차지(gen 0 · prev_gen 1)여야 한다", putJSON(first))
	}
	if n := occ.staleCount(); n != 0 {
		t.Fatalf("토큰 교체 뒤 새 서버 agent 가 옛 run 으로 보내 stale 을 %d 번 받았다 - 서버 agent 마다 새 run 이어야 한다", n)
	}
	waitFor(t, 5*time.Second, "새 run 의 차지 세대 저장", func() bool { return r.state().Gen == 2 })
	waitFor(t, 5*time.Second, "새 세대로 시도 회수", func() bool {
		for _, q := range r.f.fetchesCopy() {
			if q.Get("gen") == "2" {
				return true
			}
		}
		return false
	})
}

// 차지의 200 이 stale(옛 번호 - 서버는 쓰지 않았다)이면 차지 성공이 아니다: 세대를 상태 파일에 쓰지 않고 시도를 회수하지 않으며, 그 run 은
// 서버에서 앞서 있으니 새 run 으로 다시 차지한다.
func TestAgentStaleChargeNotCharged(t *testing.T) {
	r := newAgentRig(t)
	r.f.set(func() {
		r.f.putFn = func(_ int, p model.DeviceSessionsPut) *fakeReply {
			if p.Gen != 0 {
				return fdErrReply(http.StatusConflict, model.CodeAgentSuperseded, nil)
			}
			return jsonReply(http.StatusOK, model.DeviceSessionsResult{Gen: 7, Stale: true, Unknown: []string{}, AliveS: model.DeviceAliveSeconds})
		}
	})
	r.start()
	waitFor(t, 5*time.Second, "첫 차지 응답", func() bool { return len(r.f.putsCopy()) >= 1 })
	hold(t, 700*time.Millisecond, "stale 인 차지는 차지가 아니다(세대 저장 · 시도 회수 없음)", func() bool {
		return r.state().Gen == 0 && r.f.fetchCount() == 0
	})
	runs := map[string]bool{}
	for _, p := range r.f.putsCopy() {
		if p.Gen != 0 {
			t.Fatalf("stale 차지 뒤 세대 %d 로 PUT 했다: %s", p.Gen, putJSON(p))
		}
		runs[p.Run] = true
	}
	if len(runs) < 2 {
		t.Fatalf("stale 차지 뒤 run 이 %d 개뿐이다 - 서버에서 앞선 run 은 버리고 새 run 으로 다시 차지해야 한다", len(runs))
	}
}

// 확정 거절(403 session_forbidden)이 문제 세션을 짚어 주면 그 세션만 빼고 다음 훑기(60초)를 기다리지 않고 곧 다시 보낸다. 뺀 사실은 status
// 경고 칸에 오르고, 그 등록이 사라지면 걷히며, 같은 세션이 새로 등록하면 다시 싣는다.
func TestAgentPutRefusalExcludesNamed(t *testing.T) {
	r := newAgentRig(t)
	r.k.Rescan = time.Hour
	r.register("cc-a", "sess-a", r.sock("a.sock"))
	r.register("cc-b", "sess-b", r.sock("b.sock"))
	r.f.set(func() {
		r.f.putFn = func(_ int, p model.DeviceSessionsPut) *fakeReply {
			if carries(p, "sess-b") {
				return fdErrReply(http.StatusForbidden, model.CodeSessionForbidden, model.SessionsDetail{Sessions: []string{"sess-b"}})
			}
			return nil
		}
	})
	r.start()
	waitFor(t, 2*time.Second, "짚인 세션을 빼고 곧 다시 차지", func() bool { return r.state().Gen == 1 })
	puts := r.f.putsCopy()
	last := puts[len(puts)-1]
	if !carries(last, "sess-a") || carries(last, "sess-b") {
		t.Fatalf("받아들여진 PUT = %s, sess-a 만 실어야 한다", putJSON(last))
	}
	if putJSON(puts[0]) == putJSON(puts[1]) {
		t.Fatal("거절된 차지를 같은 본문으로 다시 보냈다")
	}
	warn := r.state().Live.Warn
	if warn == "" {
		t.Fatal("뺀 세션이 status 경고 칸에 없다")
	}
	if n := strings.Count(r.logs.String(), warn); n != 1 {
		t.Fatalf("뺀 세션의 경고 로그 %d 번, 한 번이어야 한다", n)
	}
	n := len(r.f.putsCopy())
	hold(t, 300*time.Millisecond, "뺀 뒤에는 더 보내지 않는다(다음 훑기까지)", func() bool { return len(r.f.putsCopy()) == n })
	r.register("cc-c", "sess-c", r.sock("c.sock"))
	waitFor(t, 3*time.Second, "다른 세션이 늘어 다시 훑기", func() bool { return carries(r.f.putsCopy()[len(r.f.putsCopy())-1], "sess-c") })
	for _, p := range r.f.putsCopy()[n:] {
		if carries(p, "sess-b") {
			t.Fatalf("뺀 세션을 그 등록이 남아 있는데 다시 실었다: %s", putJSON(p))
		}
	}

	if err := r.regDir().remove("cc-b.json"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 3*time.Second, "등록이 사라지면 경고가 걷힌다", func() bool { return r.state().Live.Warn == "" })
	n = len(r.f.putsCopy())
	r.register("cc-b2", "sess-b", r.sock("b2.sock"))
	waitFor(t, 3*time.Second, "새로 등록한 세션은 다시 싣는다", func() bool {
		for _, p := range r.f.putsCopy()[n:] {
			if carries(p, "sess-b") {
				return true
			}
		}
		return false
	})
}

// 문제 세션을 안 짚는 확정 거절(400 bad_sessions)은 같은 본문을 되풀이하지 않는다 - 다음 훑기가 새 번호 · 새 목록으로 보낸다. 같은 거절의
// 경고 로그는 한 번이고 status 경고 칸에 오른다.
func TestAgentPutRefusalNoRepeat(t *testing.T) {
	r := newAgentRig(t)
	r.noByteWait = time.Hour // 다시 붙기(ready 가 경고 칸을 비운다) 없이 받아들인 PUT 만이 거절 경고를 걷는지 잰다
	r.register("cc-a", "sess-a", r.sock("a.sock"))
	var accept atomic.Bool
	r.f.set(func() {
		r.f.putFn = func(int, model.DeviceSessionsPut) *fakeReply {
			if accept.Load() {
				return nil
			}
			return fdErrReply(http.StatusBadRequest, model.CodeBadSessions, nil)
		}
	})
	r.start()
	waitFor(t, 5*time.Second, "다음 훑기들", func() bool { return len(r.f.putsCopy()) >= 3 })
	puts := r.f.putsCopy()
	for i := 1; i < len(puts); i++ {
		if putJSON(puts[i]) == putJSON(puts[i-1]) {
			t.Fatalf("확정 거절된 본문을 다음 훑기가 되풀이했다(PUT %d):\n%s", i, putJSON(puts[i]))
		}
	}
	warn := r.state().Live.Warn
	if warn == "" {
		t.Fatal("확정 거절이 status 경고 칸에 없다")
	}
	if n := strings.Count(r.logs.String(), "세션 목록이 거절됐다"); n != 1 {
		t.Fatalf("같은 확정 거절의 경고 로그 %d 번, 한 번이어야 한다", n)
	}
	accept.Store(true)
	waitFor(t, 5*time.Second, "받아들여지면 거절 경고가 걷힌다", func() bool { st := r.state(); return st.Gen == 1 && st.Live.Warn == "" })
}

// 결과 불명(앞단의 5xx)만 같은 본문 · 같은 키로 곧 다시 보낸다. 명시적 409 agent_conflict 는 retry_after_s 를 기다린 뒤 다시 훑은 목록으로
// 차지한다(기다리는 사이 사라진 소켓은 싣지 않는다). fd 꼴 5xx 는 서버가 내린 확정 거절이라 새 본문이다.
func TestAgentPutReplayOnlyUnknown(t *testing.T) {
	t.Run("conflict", func(t *testing.T) {
		r := newAgentRig(t)
		r.k.Rescan = time.Hour
		a := r.sock("a.sock")
		r.register("cc-a", "sess-a", a)
		r.register("cc-b", "sess-b", r.sock("b.sock"))
		r.f.set(func() {
			r.f.putFn = func(n int, _ model.DeviceSessionsPut) *fakeReply {
				if n == 1 {
					a.ln.Close() // 기다리는 사이 소켓이 사라진다
					return fdErrReply(http.StatusConflict, model.CodeAgentConflict, model.AgentConflictDetail{RetryAfterS: 1})
				}
				return nil
			}
		})
		r.start()
		waitFor(t, 5*time.Second, "충돌 뒤 다시 차지", func() bool { return len(r.f.putsCopy()) >= 2 })
		p0, p1 := r.f.putsCopy()[0], r.f.putsCopy()[1]
		if !carries(p0, "sess-a") {
			t.Fatalf("첫 차지 = %s, sess-a 를 실어야 한다", putJSON(p0))
		}
		if p1.Gen != 0 || carries(p1, "sess-a") || !carries(p1, "sess-b") {
			t.Fatalf("충돌 대기 뒤 차지 = %s, 다시 훑은 목록(sess-b 만)이어야 한다", putJSON(p1))
		}
	})
	t.Run("gateway5xx", func(t *testing.T) {
		r := newAgentRig(t)
		r.k.Rescan = time.Hour
		r.k.FirstRetry = 300 * time.Millisecond
		r.register("cc-a", "sess-a", r.sock("a.sock"))
		r.f.set(func() {
			r.f.putFn = func(n int, _ model.DeviceSessionsPut) *fakeReply {
				if n == 1 {
					return &fakeReply{status: http.StatusBadGateway, ctype: "text/html", body: "<html>bad gateway</html>"}
				}
				return nil
			}
		})
		r.start()
		waitFor(t, 3*time.Second, "결과 불명 뒤 곧 다시", func() bool { return len(r.f.putsCopy()) >= 2 })
		puts, keys := r.f.putsCopy(), r.f.keysCopy("PUT /api/v1/devices/self/sessions")
		if putJSON(puts[0]) != putJSON(puts[1]) || keys[0] != keys[1] {
			t.Fatalf("결과 불명의 재전송이 같은 본문 · 같은 키가 아니다:\n%s %q\n%s %q", putJSON(puts[0]), keys[0], putJSON(puts[1]), keys[1])
		}
		waitFor(t, 3*time.Second, "재생한 차지의 세대 저장", func() bool { return r.state().Gen == 1 })
	})
	t.Run("fd5xx", func(t *testing.T) {
		r := newAgentRig(t)
		r.register("cc-a", "sess-a", r.sock("a.sock"))
		r.f.set(func() {
			r.f.putFn = func(n int, _ model.DeviceSessionsPut) *fakeReply {
				if n == 1 {
					return fdErrReply(http.StatusServiceUnavailable, "server_draining", nil)
				}
				return nil
			}
		})
		r.start()
		waitFor(t, 5*time.Second, "다음 훑기의 차지", func() bool { return len(r.f.putsCopy()) >= 2 })
		if p0, p1 := r.f.putsCopy()[0], r.f.putsCopy()[1]; p1.Gen != 0 || p1.Seq == p0.Seq {
			t.Fatalf("fd 꼴 503 뒤 차지 = %s, 새 번호의 차지여야 한다(앞 %s)", putJSON(p1), putJSON(p0))
		}
	})
}

// 같은 연결의 유효한 PUT(200 · stale 아님)마다 시도 회수를 깨운다 - plan 신호 하나를 잃어도 다음 PUT 이 회수한다. stale 은 깨우지 않는다.
func TestAgentEveryValidPutWakesFetch(t *testing.T) {
	r := newAgentRig(t)
	var stale atomic.Bool
	r.f.set(func() {
		r.f.putFn = func(_ int, p model.DeviceSessionsPut) *fakeReply {
			if p.Gen != 0 && stale.Load() {
				return jsonReply(http.StatusOK, model.DeviceSessionsResult{Gen: p.Gen, Stale: true, Unknown: []string{}, AliveS: model.DeviceAliveSeconds})
			}
			return nil
		}
	})
	rounds := func() int {
		n := 0
		for _, q := range r.f.fetchesCopy() {
			if q.Get("after") == "0" {
				n++
			}
		}
		return n
	}
	r.start()
	r.f.nextConn(t, 5*time.Second)
	waitFor(t, 5*time.Second, "유효한 PUT 마다 회수", func() bool { return rounds() >= 4 })
	stale.Store(true)
	mark := len(r.f.putsCopy())
	waitFor(t, 3*time.Second, "stale PUT 하나", func() bool { return len(r.f.putsCopy()) >= mark+2 })
	base := rounds()
	n := len(r.f.putsCopy())
	waitFor(t, 3*time.Second, "stale PUT 둘 더", func() bool { return len(r.f.putsCopy()) >= n+2 })
	if got := rounds(); got != base {
		t.Fatalf("stale PUT 뒤 회수가 %d → %d 로 늘었다 - stale 은 유효한 PUT 이 아니다", base, got)
	}
}

// 미확인 맞추기가 쪽 상한(1,000쪽)에 닿아 more = true 로 멈추면 끝까지 못 읽은 것이다 - 완료(수 · 잰 때)를 쓰지 않는다.
func TestAgentUnackedIncompleteNotDone(t *testing.T) {
	for _, tc := range []struct {
		name  string
		pages int
		next  func(n int64) int64
	}{
		{"pageCap", 1000, func(n int64) int64 { return 1_000_000 - n }},
		{"noNext", 1, func(int64) int64 { return 0 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newAgentRig(t)
			var page atomic.Int64
			r.f.set(func() {
				r.f.unackedFn = func(url.Values) *fakeReply {
					n := page.Add(1)
					return jsonReply(http.StatusOK, map[string]any{"notifications": []map[string]any{{"id": 1_000_000 - n, "kind": "comment"}},
						"unacked": 5000, "more": true, "next": tc.next(n)})
				}
			})
			r.start()
			waitFor(t, 30*time.Second, "끝까지 못 읽고 멈춤", func() bool { return r.f.unackedCount() >= tc.pages })
			hold(t, 300*time.Millisecond, "끝까지 못 읽은 맞추기는 완료가 아니다", func() bool {
				st := r.state()
				return st.Unacked.At == "" && st.Unacked.Count == 0
			})
		})
	}
}

// 스트림 연결 범위가 없는 동안의 PUT 은 관측 번호를 올리지 않는다(캐시 재전송 - 서버 생존이 120초에 저절로 끊긴다). 목록은 그대로 싣고,
// 다시 붙으면 오른다.
func TestAgentDisconnectedPutKeepsObs(t *testing.T) {
	r := newAgentRig(t)
	r.backoffWait = 100 * time.Millisecond
	r.register("cc-a", "sess-a", r.sock("a.sock"))
	var refuse atomic.Bool
	r.f.set(func() {
		r.f.streamFn = func(int, *http.Request) *fakeReply {
			if refuse.Load() {
				return &fakeReply{status: http.StatusBadGateway, ctype: "text/plain", body: "down"}
			}
			return nil
		}
	})
	r.start()
	c := r.f.nextConn(t, 5*time.Second)
	waitFor(t, 5*time.Second, "연결된 동안 관측 오름", func() bool {
		puts := r.f.putsCopy()
		return len(puts) >= 2 && obsOf(puts[len(puts)-1], "sess-a") >= 2
	})
	refuse.Store(true)
	c.close()
	waitFor(t, 3*time.Second, "끊김 반영", func() bool { return !r.state().Live.Connected })
	r.register("cc-b", "sess-b", r.sock("b.sock")) // 연결 범위 밖에서 처음 보는 세션 - 실을 관측 번호가 없다
	mark := len(r.f.putsCopy())
	waitFor(t, 5*time.Second, "끊긴 동안 PUT 셋", func() bool { return len(r.f.putsCopy()) >= mark+3 })
	puts := r.f.putsCopy()[mark:]
	base := obsOf(puts[0], "sess-a")
	for i, p := range puts {
		if !carries(p, "sess-a") {
			t.Fatalf("끊긴 동안 PUT %d 이 세션을 뺐다 - 목록은 그대로 싣는다: %s", i, putJSON(p))
		}
		if obsOf(p, "sess-a") != base {
			t.Fatalf("끊긴 동안 관측 번호가 %d → %d 로 올랐다(PUT %d)", base, obsOf(p, "sess-a"), i)
		}
		if carries(p, "sess-b") {
			t.Fatalf("끊긴 동안 처음 본 세션을 실었다(PUT %d): %s", i, putJSON(p))
		}
	}
	refuse.Store(false)
	r.f.nextConn(t, 5*time.Second)
	waitFor(t, 5*time.Second, "다시 붙으면 관측 오름 · 새 세션 실음", func() bool {
		ps := r.f.putsCopy()
		return obsOf(ps[len(ps)-1], "sess-a") > base && carries(ps[len(ps)-1], "sess-b")
	})
}

// 연결은 받고 응답 머리를 안 보내는 앞단: 머리 기한(ready 전 무바이트 기한) 뒤 끊고 다시 붙는다.
func TestAgentStreamHeadDeadline(t *testing.T) {
	r := newAgentRig(t)
	r.noByteWait = 300 * time.Millisecond
	r.f.set(func() {
		r.f.streamFn = func(n int, req *http.Request) *fakeReply {
			if n == 1 {
				<-req.Context().Done() // 머리를 끝내 안 쓴다
				return &fakeReply{status: http.StatusServiceUnavailable}
			}
			return nil
		}
	})
	t0 := time.Now()
	r.start()
	r.f.nextConn(t, 5*time.Second)
	if d := time.Since(t0); d < 250*time.Millisecond {
		t.Fatalf("머리 기한(300ms) 전(%s)에 다시 붙었다", d)
	}
}

// 오류 상태에 끝없는 본문(조금씩 바이트가 와 무바이트 기한에 안 걸린다)은 기한 뒤 끊는다. 정상 스트림(200)은 그 기한을 넘어도 산다 - 본문 전체
// 수명은 무제한이다.
func TestAgentStreamErrorBodyDeadline(t *testing.T) {
	trickle := func(w http.ResponseWriter, r *http.Request, first string) {
		fl := w.(http.Flusher)
		_, _ = io.WriteString(w, first)
		fl.Flush()
		for {
			select {
			case <-r.Context().Done():
				return
			case <-time.After(20 * time.Millisecond):
			}
			_, _ = io.WriteString(w, ": ping\n\n")
			fl.Flush()
		}
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Header.Get("Last-Event-ID") {
		case "7":
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			trickle(w, r, readyText(model.DeviceStreamV, 7, 20))
			return
		case "8": // 머리도 본문도 느리지만 각각은 기한 안이다(합은 기한을 넘는다)
			time.Sleep(400 * time.Millisecond)
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Retry-After", "3")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(w, `{"error":{"code":`)
			w.(http.Flusher).Flush()
			time.Sleep(400 * time.Millisecond)
			_, _ = io.WriteString(w, `"server_draining","message":"x"}}`)
			return
		}
		w.Header().Set("Content-Type", "text/plain")
		w.WriteHeader(http.StatusServiceUnavailable)
		trickle(w, r, "busy")
	}))
	t.Cleanup(srv.Close)
	k := defaultAgentKnobs()
	var limit atomic.Int64
	limit.Store(int64(300 * time.Millisecond))
	k.NoByte = func(int64) time.Duration { return time.Duration(limit.Load()) }
	env := map[string]string{"FD_STATE_DIR": t.TempDir(), "HOME": t.TempDir()}
	s := unitAgent(t, env, srv.URL, "", k)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	limit.Store(int64(600 * time.Millisecond))
	cur := int64(8)
	s.setCursor(&cur)
	if out := s.connectOnce(ctx); out.verdict != judge.AgentRetryAfter || out.code != "server_draining" || out.retryAfter != 3*time.Second {
		t.Fatalf("느린 머리 뒤 느린 오류 본문 = %+v - 오류 본문 기한은 머리를 받은 때부터라 본문을 끝까지 읽어야 한다", out)
	}
	limit.Store(int64(300 * time.Millisecond))
	s.setCursor(nil)

	done := make(chan connOutcome, 1)
	t0 := time.Now()
	go func() { done <- s.connectOnce(ctx) }()
	select {
	case out := <-done:
		if d := time.Since(t0); d < 250*time.Millisecond {
			t.Fatalf("오류 본문 기한(300ms) 전(%s)에 끝났다", d)
		}
		if out.verdict != judge.AgentBackoff {
			t.Fatalf("끝없는 503 본문의 갈래 = %s, 백오프여야 한다", out.verdict)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("오류 상태의 끝없는 본문을 기한 뒤에도 끊지 않았다 - 다시 붙기가 멈춘다")
	}

	cur = 7
	s.setCursor(&cur)
	go func() { done <- s.connectOnce(ctx) }()
	select {
	case out := <-done:
		t.Fatalf("정상 스트림이 머리 · 오류 본문 기한(300ms) 언저리에서 끝났다(ready %v)", out.ready)
	case <-time.After(time.Second):
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("정상 스트림이 끝 문맥에도 안 끝났다")
	}
}

// readerGoroutines 는 지금 도는 스트림 읽기 고루틴(readStream 이 띄운 것) 수다.
func readerGoroutines() int {
	buf := make([]byte, 8<<20)
	n := runtime.Stack(buf, true)
	return strings.Count(string(buf[:n]), "readStream.func1(")
}

// 스트림 읽기 고루틴은 그 연결의 문맥을 본다 - 메인 루프가 프레임을 남긴 채(시계 뜀) 끝나도 연결과 함께 끝난다(재접속마다 새지 않는다).
func TestAgentStreamReaderEndsWithConn(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		fl := w.(http.Flusher)
		_, _ = io.WriteString(w, readyText(model.DeviceStreamV, 0, 20))
		for r.Context().Err() == nil {
			if _, err := io.WriteString(w, ": ping\n\n"); err != nil {
				return
			}
			fl.Flush()
		}
	}))
	t.Cleanup(srv.Close)
	k := defaultAgentKnobs()
	k.Tick = 2 * time.Millisecond
	var calls atomic.Int64
	k.Wall = func() time.Time { return time.Now().Add(time.Duration(calls.Add(1)) * 10 * time.Second) } // 잴 때마다 10초씩 뛴다
	env := map[string]string{"FD_STATE_DIR": t.TempDir(), "HOME": t.TempDir()}
	s := unitAgent(t, env, srv.URL, "", k)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	before := readerGoroutines()
	for i := 0; i < 30; i++ {
		if out := s.connectOnce(ctx); !out.jump {
			t.Fatalf("연결 %d 이 시계 뜀이 아닌 까닭으로 끝났다: %+v", i, out)
		}
	}
	waitFor(t, 3*time.Second, fmt.Sprintf("읽기 고루틴이 연결과 함께 끝남(전 %d)", before), func() bool { return readerGoroutines() <= before })
}

// fd agent 의 클라이언트(기기 API · 스트림)도 전송 직전 평문 동의를 다시 잰다 - 일반 CLI 와 같은 길이다. 동의를 거두면 다음 요청이 안 나간다.
func TestAgentConsentRevokedStopsNext(t *testing.T) {
	srv := newWireServer(t, nil)
	lookupTo(t, map[string][]string{plainHost: {"127.0.0.1"}})
	plain := plainURLOf(t, srv.Server, plainHost)
	dir := t.TempDir()
	path := consentedConfig(t, dir, plain)
	key, ok := PlaintextKey(plain)
	if !ok {
		t.Fatalf("동의 열쇠를 못 지었다: %s", plain)
	}
	env := map[string]string{"FD_STATE_DIR": dir, "HOME": t.TempDir()}
	s := unitAgent(t, env, plain, key, defaultAgentKnobs())
	ctx := context.Background()
	if _, err := s.call(ctx, http.MethodGet, "/api/v1/devices/self/attempts", nil); err != nil {
		t.Fatalf("동의한 주소로 못 보냈다: %v", err)
	}
	if err := os.Remove(PlaintextConsentPath(path)); err != nil {
		t.Fatal(err)
	}
	var refused *TransportRefusal
	if _, err := s.call(ctx, http.MethodGet, "/api/v1/devices/self/attempts", nil); !errors.As(err, &refused) {
		t.Fatalf("동의를 거둔 뒤 기기 API 가 거절이 아니다: %v", err)
	}
	if out := s.connectOnce(ctx); out.verdict != judge.AgentBackoff {
		t.Fatalf("동의를 거둔 뒤 스트림 갈래 = %+v", out)
	}
	if got := srv.seen(); len(got) != 1 {
		t.Fatalf("동의를 거둔 뒤 요청이 나갔다: %+v", got)
	}
}

// 훑기는 끝난 세션 몫을 걷는다: 사라진 등록의 확정 죽음 표지(s.dead)는 훑기에서, 관측 번호(s.obs)는 그 세션을 뺀 목록이 서버에 적힌 뒤에
// (서버가 그 행을 지운 뒤 - 다시 나타나 1 부터 세어도 되감김이 아니다).
func TestAgentScanForgetsEndedSessions(t *testing.T) {
	r := newAgentRig(t)
	s := unitAgent(t, r.env, r.f.srv.URL, "", r.k)
	s.regDir = r.regDir()
	cctx, ccancel := context.WithCancel(context.Background())
	t.Cleanup(ccancel)
	s.conn = &connScope{id: 1, ctx: cctx, cancel: ccancel}
	s.gen, s.charged = 1, true
	r.register("cc-a", "sess-a", r.sock("a.sock"))
	r.register("cc-b", "sess-b", r.sock("b.sock"))
	c := r.sock("c.sock")
	r.register("cc-c", "sess-c", c)
	c.ln.Close()
	ctx := context.Background()
	out := s.scanSessions(ctx)
	if len(out) != 2 || len(s.obs) != 2 || len(s.dead) != 1 {
		t.Fatalf("첫 훑기: 목록 %d · 관측 %d · 죽음 %d, 2 · 2 · 1 이어야 한다", len(out), len(s.obs), len(s.dead))
	}
	for _, cc := range []string{"cc-b", "cc-c"} {
		if err := s.regDir.remove(cc + ".json"); err != nil {
			t.Fatal(err)
		}
	}
	out = s.scanSessions(ctx)
	if len(out) != 1 || out[0].ID != "sess-a" {
		t.Fatalf("둘째 훑기 목록 = %+v, sess-a 하나여야 한다", out)
	}
	if len(s.dead) != 0 {
		t.Fatalf("사라진 등록의 죽음 표지가 남았다: %v", s.dead)
	}
	s.putAccepted(&model.DeviceSessionsPut{Gen: 1, Seq: 2, Sessions: out}, model.DeviceSessionsResult{Gen: 1, Accepted: 1}, 1)
	if _, ok := s.obs["sess-b"]; ok || len(s.obs) != 1 {
		t.Fatalf("서버에 적힌 목록이 뺀 세션의 관측 번호가 남았다: %v", s.obs)
	}

	// 받는 곳 폴더를 못 읽으면 무엇이 사라졌는지 모른다 - 걷지 않는다.
	s.dead["cc-x"] = deadRec{fp: "x", since: time.Now()}
	s.excluded["sess-x"] = "0123456789abcdef"
	gone, err := regFolder(r.root, agentTestServer)
	if err != nil {
		t.Fatal(err)
	}
	gone.close() // 닫힌 핸들 - 목록을 못 읽는다
	s.regDir = gone
	s.scanSessions(ctx)
	if _, ok := s.dead["cc-x"]; !ok {
		t.Fatal("받는 곳 폴더를 못 읽었는데 죽음 표지를 걷었다")
	}
	if _, ok := s.excluded["sess-x"]; !ok {
		t.Fatal("받는 곳 폴더를 못 읽었는데 뺀 세션을 걷었다")
	}

	// 읽지 못한 등록 파일도 사라진 것이 아니다 - 그 cc 의 죽음 표지와 뺀 세션을 남기고, 그 파일이 사라지면 걷는다.
	s.regDir = r.regDir()
	unread := s.regDir.join("cc-x.json")
	if err := os.WriteFile(unread, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	s.scanSessions(ctx)
	if _, ok := s.dead["cc-x"]; !ok {
		t.Fatal("읽지 못한 등록 파일의 죽음 표지를 걷었다")
	}
	if _, ok := s.excluded["sess-x"]; !ok {
		t.Fatal("읽지 못한 등록 파일이 있는데 뺀 세션을 걷었다")
	}
	if err := os.Remove(unread); err != nil {
		t.Fatal(err)
	}
	s.scanSessions(ctx)
	if _, ok := s.dead["cc-x"]; ok {
		t.Fatal("사라진 등록 파일의 죽음 표지가 남았다")
	}
	if _, ok := s.excluded["sess-x"]; ok {
		t.Fatal("등록이 사라졌는데 뺀 세션이 남았다")
	}
}

// 같은 소켓 경로에 산 등록이 둘이면(교체 도중 죽은 흔적) 더 늦은 차례 하나만 그 소켓의 주인이다 - 옛 등록의 세션은 그 소켓의 무쓰기 연결이
// 살아도 세션 목록에 싣지 않는다(남의 듣는 이로 살아 있다고 알리지 않는다).
func TestAgentScanSkipsTakenSocket(t *testing.T) {
	r := newAgentRig(t)
	s := unitAgent(t, r.env, r.f.srv.URL, "", r.k)
	s.regDir = r.regDir()
	cctx, ccancel := context.WithCancel(context.Background())
	t.Cleanup(ccancel)
	s.conn = &connScope{id: 1, ctx: cctx, cancel: ccancel}
	s.gen, s.charged = 1, true
	r.register("cc-a", "sess-a", r.sock("a.sock"))
	regs, _, err := listRegs(s.regDir)
	if err != nil || len(regs) != 1 {
		t.Fatalf("등록 %d · %v, 하나여야 한다", len(regs), err)
	}
	b := regs[0]
	b.CC, b.FdSession, b.Tick, b.StartTick = "cc-b", "sess-b", regs[0].Tick+1, regs[0].Tick+1
	data, err := json.Marshal(b)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.regDir.writeAtomic("cc-b.json", data); err != nil {
		t.Fatal(err)
	}
	out := s.scanSessions(context.Background())
	if len(out) != 1 || out[0].ID != "sess-b" {
		t.Fatalf("목록 = %+v, 소켓의 지금 주인 sess-b 하나여야 한다", out)
	}
}

// 짚인 세션은 보낸 것만 뺀다(본문의 다른 id 는 버린다). 서버는 id 를 judge.SessionRef 꼴로 싣는다 - 상한을 넘는 id 도 보낸 id 에 같은 함수를
// 씌워 맞대면 짚인다.
func TestAgentExcludeNamedOnlySent(t *testing.T) {
	r := newAgentRig(t)
	s := unitAgent(t, r.env, r.f.srv.URL, "", r.k)
	long := "sess-" + strings.Repeat("x", judge.SessionRefMax)
	req := &model.DeviceSessionsPut{Sessions: []model.DeviceSessionObs{{ID: "sess-a", Reg: "0123456789abcdef"}, {ID: long, Reg: "fedcba9876543210"}}}
	cur, err := json.Marshal(model.SessionsDetail{Sessions: []string{"sess-zz", judge.SessionRef(long)}})
	if err != nil {
		t.Fatal(err)
	}
	named := s.excludeNamed(req, agentReply{Status: http.StatusForbidden, Kind: judge.BodyFdError, Code: model.CodeSessionForbidden, Current: cur})
	if len(named) != 1 || !named[long] {
		t.Fatalf("짚인 세션 = %v, 상한을 넘는 보낸 id 하나여야 한다", named)
	}
	if len(s.excluded) != 1 || s.excluded[long] != "fedcba9876543210" {
		t.Fatalf("뺀 세션 = %v, 보낸 것만 그 등록 지문과 함께여야 한다", s.excluded)
	}
}
