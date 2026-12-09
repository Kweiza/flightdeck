//go:build unix

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
)

// fd agent 의 울리기 · 보고 · 받는 곳 파일 시험(시도 처리 쪽). 받침은 agent_rig_test.go 다.

// settle 은 시도 루프가 지금 바퀴를 끝냈음을 신호로 잰다: plan 프레임으로 다음 바퀴를 깨우고 그 바퀴의 첫 회수가 닿을 때까지 기다린다(루프는
// 고루틴 하나라 다음 회수는 앞 바퀴의 울림 · 기록 · 보고가 다 끝난 뒤다). 시간으로 「없음」을 재지 않는다.
func (r *agentRig) settle(c *streamConn) {
	r.t.Helper()
	n := r.f.fetchCount()
	c.write(planText)
	waitFor(r.t, "시도 루프의 다음 바퀴", func() bool { return r.f.fetchCount() > n })
}

// 하나짜리 보고가 제품 404 인 뒤의 확인 조회는 제품 응답의 notification.id 가 요청 번호와 맞는 200(또는 제품 not_found)만 영구 소멸의
// 증거로 친다. 프록시 안내 HTML · 다른 알림의 본문 · 꼴 틀린 본문은 미보고로 남긴다.
func TestAgentGoneNeedsProductBody(t *testing.T) {
	for _, tc := range []struct {
		name  string
		reply *fakeReply
	}{
		{"proxyHTML", &fakeReply{status: http.StatusOK, ctype: "text/html", body: "<html>안내</html>"}},
		{"otherNote", jsonReply(http.StatusOK, map[string]any{"notification": map[string]any{"id": 999, "kind": "comment"}})},
		{"shape", jsonReply(http.StatusOK, map[string]any{"id": 100, "kind": "comment"})},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newAgentRig(t)
			s := r.sock("a.sock")
			r.register("cc-a", "sess-a", s)
			r.f.setAttempts(testAttempt(1, 100, "sess-a", "cc-a", "card-1"))
			r.f.set(func() {
				r.f.reportFn = func(int, fakeReport) *fakeReply { return fdErrReply(http.StatusNotFound, "not_found", nil) }
				r.f.noteFn = func(int64) *fakeReply { return tc.reply }
			})
			r.start()
			c := r.f.nextConn(t)
			waitFor(t, "확인 조회", func() bool {
				r.f.mu.Lock()
				defer r.f.mu.Unlock()
				return len(r.f.noteGets) >= 1
			})
			r.settle(c)
			if rec, ok := r.record(1); !ok || rec.Reported != reportedNo || rec.GoneAt != "" {
				t.Fatalf("확인 응답 %s 뒤 기록 = %+v (있음 %v), 미보고로 남아야 한다", tc.name, rec, ok)
			}
		})
	}
}

// reportLog 는 가짜 서버가 받은 보고를 받은 때와 함께 남긴다.
type reportLog struct {
	mu  sync.Mutex
	at  []time.Time
	rep []fakeReport
}

func (l *reportLog) add(rep fakeReport) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.at = append(l.at, time.Now())
	l.rep = append(l.rep, rep)
	return len(l.rep)
}

func (l *reportLog) times() []time.Time {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]time.Time(nil), l.at...)
}

func (l *reportLog) of(note int64) []fakeReport {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []fakeReport
	for _, r := range l.rep {
		if r.Note == note {
			out = append(out, r)
		}
	}
	return out
}

// before 는 note 의 보고가 other 의 첫 보고보다 앞서 몇 번 닿았는가다(other 가 아직이면 지금까지 전부).
func (l *reportLog) before(note, other int64) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	n := 0
	for _, r := range l.rep {
		if r.Note == other {
			break
		}
		if r.Note == note {
			n++
		}
	}
	return n
}

// 보고가 일시 실패(5xx · 끊김 · 429)하면 다음 깨움(plan · 5분)을 기다리지 않고 백오프 타이머로 시도 루프를 깨워 다시 보고한다. 429 의
// Retry-After 는 지킨다(그보다 이르게 다시 보내지 않는다).
//
// ★ 「곧」은 걸린 시간의 위 문턱으로 재지 않는다(부하에서 타이머 깨움이 늦은 것만으로 졌다). 받침의 다른 깨움(훑기 · 맞추기)을 한 시간으로
// 미뤄 두었으므로 다시 보고가 천장(agentWait) 안에 온 것 자체가 시도 루프의 다시 깨움이 깨웠다는 것이고, 그 깨움을 얼마 뒤로 걸었는지는
// 이음매(Rearm)로 받아 백오프 노브가 낸 값과 맞댄다 - 건 대기가 노브 값을 넘으면 「곧」이 아니다. 아래 문턱(백오프 · 기한 ·
// Retry-After 전에 안 보냈다)은 부하가 키우기만 하므로 남긴다.
func TestAgentReportRetrySoon(t *testing.T) {
	for _, tc := range []struct {
		name  string
		first *fakeReply
		min   time.Duration // 첫 보고가 닿은 때부터 둘째 보고까지의 아래 문턱
	}{
		{"5xx", &fakeReply{status: http.StatusServiceUnavailable, ctype: "text/plain", body: "down"}, 250 * time.Millisecond},
		{"cut", &fakeReply{status: http.StatusOK, ctype: "application/json", body: "{}", delay: 1500 * time.Millisecond}, 1200 * time.Millisecond},
		{"429", &fakeReply{status: http.StatusTooManyRequests, ctype: "text/plain", body: "slow", hdr: http.Header{"Retry-After": {"2"}}}, 1950 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newAgentRig(t)
			r.k.FirstRetry = 300 * time.Millisecond
			r.k.APITimeout = time.Second
			// 다시 보고를 깨우는 것은 보고 타이머 하나여야 한다 - 훑기(유효한 PUT 마다 회수를 깨운다)가 잦으면 그 깨움이 타이머를 가린다.
			r.k.Rescan = time.Hour
			var mu sync.Mutex
			var backoffs, rearms []time.Duration
			r.k.Backoff = func(in judge.BackoffIn) time.Duration {
				d := judge.Backoff(in, 0)
				mu.Lock()
				backoffs = append(backoffs, d)
				mu.Unlock()
				return d
			}
			r.k.Rearm = func(tm *time.Timer, d time.Duration) {
				mu.Lock()
				rearms = append(rearms, d)
				mu.Unlock()
				tm.Reset(d)
			}
			s := r.sock("a.sock")
			r.register("cc-a", "sess-a", s)
			r.f.setAttempts(testAttempt(1, 100, "sess-a", "cc-a", "card-1"))
			var log reportLog
			r.f.set(func() {
				r.f.reportFn = func(_ int, rep fakeReport) *fakeReply {
					if log.add(rep) == 1 {
						return tc.first
					}
					return nil
				}
			})
			r.start()
			waitFor(t, "일시 실패 뒤 다시 보고", func() bool { return len(log.times()) >= 2 })
			at := log.times()
			if d := at[1].Sub(at[0]); d < tc.min {
				t.Fatalf("일시 실패(%s) 뒤 %v 만에 다시 보고했다 - %v 뒤여야 한다", tc.name, d, tc.min)
			}
			mu.Lock()
			defer mu.Unlock()
			most := time.Duration(0)
			for _, b := range backoffs {
				most = max(most, b)
			}
			if len(rearms) == 0 {
				t.Fatalf("일시 실패(%s) 뒤 시도 루프가 다시 깨움을 안 걸었다(백오프 %v)", tc.name, backoffs)
			}
			for _, d := range rearms {
				if d <= 0 || d > most {
					t.Fatalf("일시 실패(%s) 뒤 다시 깨움을 %v 뒤로 걸었다 - 백오프 노브가 낸 %v 안이어야 한다(건 것 %v)", tc.name, d, most, rearms)
				}
			}
		})
	}
}

// 한 알림의 보고가 제품의 확정 거절(4xx 오류 본문)을 받아도 뒤 알림의 보고를 막지 않는다. 같은 기록이 reportRejectMax 번 거절되면 끝 표지
// (rejected)로 빼고 더 보내지 않는다.
func TestAgentReportSkipsRejected(t *testing.T) {
	r := newAgentRig(t)
	s := r.sock("a.sock")
	r.register("cc-a", "sess-a", s)
	r.f.setAttempts(testAttempt(1, 100, "sess-a", "cc-a", "card-1"), testAttempt(2, 200, "sess-a", "cc-a", "card-2"))
	var log reportLog
	r.f.set(func() {
		r.f.reportFn = func(_ int, rep fakeReport) *fakeReply {
			log.add(rep)
			if rep.Note == 100 {
				return fdErrReply(http.StatusBadRequest, model.CodeBadReport, nil)
			}
			return nil
		}
	})
	r.start()
	c := r.f.nextConn(t)
	waitFor(t, "거절된 알림 뒤 알림의 보고", func() bool { rec, _ := r.record(2); return rec.Reported == reportedYes })
	// 닿은 차례로 잰다 - 기록 파일의 보고함은 서버 답 뒤에 쓰여서, 그것을 본 때에는 다음 바퀴가 앞 알림을 이미 다시 보냈을 수 있다.
	if n := log.before(100, 200); n != 1 {
		t.Fatalf("뒤 알림의 보고보다 앞 알림의 보고가 %d 번 먼저 닿았다 - 첫 거절에서 다음 알림으로 넘어가야 한다", n)
	}
	waitFor(t, "거듭 거절된 기록의 끝 표지", func() bool { rec, _ := r.record(1); return rec.Reported == reportedRejected })
	r.settle(c)
	r.settle(c)
	if n := len(log.of(100)); n != reportRejectMax {
		t.Fatalf("거절된 알림의 보고 %d 번, %d 번이어야 한다(끝 표지 뒤에는 안 보낸다)", n, reportRejectMax)
	}
}

// 덤프 복원으로 같은 시도 번호 · 세대 · 임대가 다른 시도에 다시 쓰이고 첫 회수가 실패해도, 옛 미보고 결과는 옛 논리 키(created_at · 회차 ·
// 세션)를 실어 보낸다 - 서버가 지금 행과 맞대 stale 로 돌려주고(새 행을 닫지 않는다), 새 시도는 회수 뒤 울려 새 논리 키로 보고된다.
func TestAgentRestoreUnreportedStale(t *testing.T) {
	r := newAgentRig(t)
	s := r.sock("a.sock")
	r.register("cc-a", "sess-a", s)
	old := testAttempt(1, 100, "sess-a", "cc-a", "card-old")
	r.seedState(1, recordOf(old, model.OutcomeDelivered, "", reportedNo))
	now := testAttempt(1, 100, "sess-a", "cc-a", "card-new")
	now.CreatedAt = "2026-12-03T00:00:00.000000Z" // 복원 뒤 같은 번호 · 세대 · 임대의 다른 시도
	r.f.setAttempts(now)
	// 옛 기록의 stale 처리를 다 잴 때까지 시도 GET 은 실패한다 - 새 시도가 그 기록을 먼저 갈아 stale 처리를 가리지 않게.
	var open atomic.Bool
	// 울림은 agent 쪽 쓰기로 센다(소켓 재기의 connect 는 안 쓴다) - 가짜 소켓의 받은 줄(s.lines)은 읽는 고루틴이 EOF 뒤에 적어서, 울린
	// 뒤 나간 보고가 그보다 먼저 가짜 서버에 닿을 수 있다.
	var rung atomic.Int32
	r.setDial(func(ctx context.Context, path string) (net.Conn, error) {
		conn, err := dialUnix(ctx, path)
		if err != nil {
			return nil, err
		}
		return &hookConn{Conn: conn, onWrite: func() { rung.Add(1) }}, nil
	})
	type seen struct {
		item model.AttemptReportItem
		rung int32
		res  string
	}
	var mu sync.Mutex
	var items []seen
	r.f.set(func() {
		r.f.attemptsFn = func(url.Values) *fakeReply {
			if !open.Load() {
				return &fakeReply{status: http.StatusServiceUnavailable, ctype: "text/plain", body: "down"}
			}
			return nil
		}
		r.f.reportFn = func(_ int, rep fakeReport) *fakeReply {
			var res model.AttemptReportResults
			for _, it := range rep.Body.Attempts {
				result := model.ReportStale
				if it.ID == now.ID && it.CreatedAt == now.CreatedAt && it.Round == now.Round && it.Session == now.Session &&
					it.Gen == now.Gen && it.Lease == now.Lease {
					result = model.ReportSettled
					r.f.settled[it.ID] = true
				}
				mu.Lock()
				items = append(items, seen{it, rung.Load(), result})
				mu.Unlock()
				res.Results = append(res.Results, model.AttemptReportResult{ID: it.ID, Result: result})
			}
			return jsonReply(http.StatusOK, res)
		}
	})
	r.start()
	c := r.f.nextConn(t)
	waitFor(t, "옛 미보고 결과의 보고", func() bool { mu.Lock(); defer mu.Unlock(); return len(items) >= 1 })
	mu.Lock()
	first := items[0]
	mu.Unlock()
	if first.item.CreatedAt != old.CreatedAt || first.item.Round != old.Round || first.item.Session != old.Session || first.res != model.ReportStale {
		t.Fatalf("옛 미보고 결과의 보고 = %+v(%s), 옛 논리 키(%s · %d · %s)를 실어 stale 이어야 한다", first.item, first.res, old.CreatedAt, old.Round, old.Session)
	}
	waitFor(t, "stale 받은 옛 기록이 보고됨으로", func() bool {
		rec, _ := r.record(1)
		return rec.CreatedAt == old.CreatedAt && rec.Reported == reportedYes
	})
	open.Store(true)
	c.write(planText)
	waitFor(t, "새 시도의 울림 · 보고", func() bool {
		rec, _ := r.record(1)
		return rec.CreatedAt == now.CreatedAt && rec.Reported == reportedYes
	})
	if heads := s.heads(t); len(heads) != 1 || !strings.Contains(heads[0], "card-new") {
		t.Fatalf("받은 줄 = %q, 새 시도(card-new) 하나여야 한다", heads)
	}
	mu.Lock()
	defer mu.Unlock()
	for _, it := range items {
		if it.item.CreatedAt == now.CreatedAt && it.rung == 0 {
			t.Fatalf("새 논리 키의 보고 %+v 가 울리기 전에 나갔다 - 옛 결과를 새 키로 보고했다", it.item)
		}
	}
}

// 미보고 용량은 결과 종류와 관계없이 기록 전에 잰다 - 미보고 999 건에서 등록 없는 세션의 시도 다섯이 와도 하나만 기록해 상한(1,000)을 안
// 넘는다(나머지는 기록 없이 서버에 임대로 남는다).
func TestAgentCapReservedNotLocal(t *testing.T) {
	r := newAgentRig(t)
	var seed []rangRecord
	for i := int64(1); i <= 999; i++ {
		a := testAttempt(10000+i, 900, "sess-old", "cc-old", "card-old")
		seed = append(seed, recordOf(a, model.OutcomeDelivered, "", reportedNo))
	}
	r.seedState(1, seed...)
	var as []model.DeviceAttempt
	for i := int64(1); i <= 5; i++ {
		as = append(as, testAttempt(i, 100+i, "sess-missing", "cc-x", fmt.Sprintf("card-%d", i)))
	}
	r.f.setAttempts(as...)
	r.f.set(func() {
		r.f.reportFn = func(int, fakeReport) *fakeReply {
			return &fakeReply{status: http.StatusServiceUnavailable, ctype: "text/plain", body: "down"}
		}
	})
	r.start()
	c := r.f.nextConn(t)
	waitFor(t, "첫 회수", func() bool { return r.f.fetchCount() >= 1 })
	r.settle(c)
	unrep, local := 0, 0
	for _, rec := range r.state().Rang {
		if rec.Reported == reportedNo {
			unrep++
		}
		if rec.Session == "sess-missing" {
			local++
		}
	}
	if unrep > 1000 || local != 1 {
		t.Fatalf("미보고 %d · 등록 없는 시도의 기록 %d - 상한 1,000 안에서 하나만 기록해야 한다", unrep, local)
	}
}

// hookConn 은 울리기 연결에 끼우는 자리다 - 쓰기 직전(onWrite) · 닫은 뒤(onClose)에 시험이 바꿀 것을 바꾼다. 소켓 재기(probe)는 쓰지 않으므로
// onWrite 를 안 부른다.
type hookConn struct {
	net.Conn
	onWrite, onClose func()
}

func (c *hookConn) Write(b []byte) (int, error) {
	if c.onWrite != nil {
		c.onWrite()
	}
	return c.Conn.Write(b)
}

func (c *hookConn) Close() error {
	err := c.Conn.Close()
	if c.onClose != nil {
		c.onClose()
	}
	return err
}

// 기록을 상태 파일에 못 쓰면 그 기록은 보고하지 않는다(울린 줄 · 그 뒤 등록 없는 세션 둘 다). 쓰기가 되살아나면 보고한다. 쓰기 실패는 첫 줄을
// 쓰는 그 자리에서 건다(시도를 가른 뒤의 상태 쓰기는 성공한 다음).
func TestAgentSaveFailNoReport(t *testing.T) {
	r := newAgentRig(t)
	s := r.sock("a.sock")
	r.register("cc-a", "sess-a", s)
	var armed atomic.Bool
	armed.Store(true)
	r.setDial(func(ctx context.Context, path string) (net.Conn, error) {
		conn, err := dialUnix(ctx, path)
		if err != nil {
			return nil, err
		}
		return &hookConn{Conn: conn, onWrite: func() {
			if armed.CompareAndSwap(true, false) {
				if err := os.Chmod(r.stateDir(), 0o500); err != nil {
					t.Error(err)
				}
			}
		}}, nil
	})
	t.Cleanup(func() { os.Chmod(r.stateDir(), 0o700) })
	r.f.setAttempts(testAttempt(1, 100, "sess-a", "cc-a", "card-1"), testAttempt(2, 200, "sess-missing", "cc-x", "card-2"))
	r.start()
	c := r.f.nextConn(t)
	waitFor(t, "울림", func() bool { return len(s.lines()) == 1 })
	r.settle(c)
	if n := len(r.f.reportsCopy()); n != 0 {
		t.Fatalf("상태 파일을 못 쓴 채 보고 %d 번 - 기록을 못 쓰면 보고하지 않아야 한다", n)
	}
	if err := os.Chmod(r.stateDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	r.settle(c)
	waitFor(t, "쓰기가 되살아난 뒤 보고", func() bool {
		rep := r.f.reported()
		return rep[1].Outcome == model.OutcomeDelivered && rep[2].Outcome == model.OutcomeFailed
	})
	// 기록의 「보고함」은 서버 답을 받은 뒤에 쓴다 - 가짜 서버가 보고를 본 순간에는 아직 미보고일 수 있어 그 쓰기까지 기다린다.
	waitFor(t, "되살아난 뒤 기록의 보고함", func() bool {
		rec, ok := r.record(1)
		return ok && rec.Reported == reportedYes
	})
}

// lineSession 은 받은 줄(와이어 한 줄)의 session_id 다.
func lineSession(t *testing.T, line string) string {
	t.Helper()
	var w struct {
		SessionID string `json:"session_id"`
	}
	if err := json.Unmarshal([]byte(line), &w); err != nil {
		t.Fatalf("받은 줄이 JSON 이 아니다: %v (%q)", err, line)
	}
	return w.SessionID
}

// 받는 곳 등록이 묶음 도중에 바뀌면(같은 소켓 객체를 새 세션 B 가 차지 - 같은 프로세스의 새 세션) 옛 세션 A 몫의 다음 줄은 쓰지 않고
// failed(stale_registration)로 기록하며, B 의 자기 시도는 B 의 cc 로 한 줄 간다. 바꿈은 A 의 첫 줄 연결을 닫는 그 자리에서 건다(끼움 자리 -
// 둘째 줄의 연결 · 쓰기보다 반드시 앞).
func TestAgentRegSwapMidBatch(t *testing.T) {
	r := newAgentRig(t)
	s := r.sock("a.sock")
	r.register("cc-a", "sess-a", s)
	a1, a2 := testAttempt(1, 100, "sess-a", "cc-a", "card-1"), testAttempt(2, 101, "sess-a", "cc-a", "card-2")
	b1 := testAttempt(3, 102, "sess-b", "cc-b", "card-3")
	r.f.setAttempts(a1, a2)
	dir := r.regDir()
	id, ok := sockIDAt(s.path)
	if !ok {
		t.Fatal("소켓 객체를 못 쟀다")
	}
	var swapped atomic.Bool
	r.setDial(func(ctx context.Context, path string) (net.Conn, error) {
		conn, err := dialUnix(ctx, path)
		if err != nil {
			return nil, err
		}
		var wrote atomic.Bool
		return &hookConn{Conn: conn, onWrite: func() { wrote.Store(true) }, onClose: func() {
			if !wrote.Load() || !swapped.CompareAndSwap(false, true) {
				return
			}
			k, err := regTakeTick(dir)
			if err == nil {
				var res string
				res, err = regApply(dir, regEventStart, k, sessionReg{CC: "cc-b", FdSession: "sess-b", Socket: s.path, SockID: &id, Mode: "default"}, time.Now())
				if err == nil && res != regReplaced {
					err = fmt.Errorf("결과 %s", res)
				}
			}
			if err != nil {
				t.Errorf("B 의 등록이 A 를 갈음하지 못했다: %v", err)
			}
			r.f.set(func() { r.f.attempts = append(r.f.attempts, b1) })
		}}, nil
	})
	r.start()
	c := r.f.nextConn(t)
	waitFor(t, "A 둘째 시도의 보고", func() bool { _, ok := r.f.reported()[2]; return ok })
	if it := r.f.reported()[2]; it.Outcome != model.OutcomeFailed || it.Why != model.WhyStaleRegistration {
		t.Fatalf("등록이 B 로 넘어간 뒤 A 둘째 시도의 보고 = %+v, failed stale_registration 이어야 한다", it)
	}
	c.write(planText)
	waitFor(t, "B 시도의 보고", func() bool { return r.f.reported()[3].Outcome == model.OutcomeDelivered })
	r.sentLines(t, s) // 보고가 받는 쪽의 기록보다 먼저일 수 있다
	per := map[string][]string{}
	for _, l := range s.lines() {
		per[lineSession(t, l)] = append(per[lineSession(t, l)], doorbellHeadOf(t, l))
	}
	if len(per["cc-a"]) != 1 || !strings.Contains(per["cc-a"][0], "card-1") || len(per["cc-b"]) != 1 || !strings.Contains(per["cc-b"][0], "card-3") {
		t.Fatalf("받은 줄 = %q, A(cc-a) 는 card-1 한 줄 · B(cc-b) 는 card-3 한 줄이어야 한다", per)
	}
}

// 같은 세션의 근접 동작은 한 묶음으로 모은다: 한가한 세션(앞 묶음 끝 + BatchGap 이 지남)이 첫 울릴 시도를 손에 들면 모음 창(Collect) 동안
// 더 회수한 뒤 그때 든 것을 한 묶음으로 울린다(둘째 줄은 첫 줄 + LineGap 뒤, BatchGap 이 아니다). 묶음이 나간 뒤 온 것은 다음 묶음이라 앞
// 묶음 끝 + BatchGap 뒤, 한가하지 않으니 모음 창 없이 그 간격 끝의 다시 깨움에 간다.
//
// ★ 걸린 시간의 위 문턱(「둘째 줄은 LineGap 안팎」 · 「간격 끝에 곧」)은 부하에서 늦음만으로 졌다. 묶음의 때를 정하는 규칙(한가하면 창 끝,
// 아니면 앞 묶음 끝 + 간격 - 창을 더하지 않는다)은 순수 함수 ringDueAt 를 TestRingDueAt 가 상수로 재고, 여기는 아래 문턱과 천장만 둔다.
// 「한 묶음」은 묶음 간격을 천장(agentWait)으로 두어 잰다 - 둘째가 다음 묶음으로 갔으면 천장 안에 못 온다. 둘째는 첫째를 처음 낸 회수
// **다음** 회수부터 보이게 해(가짜 서버) 창 안에 온 것이 순서로 정해진다(잠자기 간격에 기대지 않는다).
func TestAgentCollectWindow(t *testing.T) {
	t.Run("창 안에 온 것은 한 묶음", func(t *testing.T) {
		r := newAgentRig(t)
		r.k.Collect = 600 * time.Millisecond
		r.k.LineGap = 250 * time.Millisecond
		r.k.BatchGap = agentWait
		s := r.sock("a.sock")
		r.register("cc-a", "sess-a", s)
		a1, a2 := testAttempt(1, 100, "sess-a", "cc-a", "card-1"), testAttempt(2, 101, "sess-a", "cc-a", "card-2")
		r.start()
		c := r.f.nextConn(t)
		waitFor(t, "첫 회수", func() bool { return r.f.fetchCount() >= 1 })
		shown := false // a1 을 낸 회수가 있었다 - 그 다음 회수부터 a2 를 싣는다
		t0 := time.Now()
		r.f.set(func() {
			r.f.attempts = []model.DeviceAttempt{a1}
			r.f.attemptsFn = func(url.Values) *fakeReply {
				r.f.mu.Lock()
				defer r.f.mu.Unlock()
				if shown && len(r.f.attempts) == 1 {
					r.f.attempts = append(r.f.attempts, a2)
				}
				shown = true
				return nil
			}
		})
		c.write(planText)
		waitFor(t, "둘의 보고", func() bool {
			rep := r.f.reported()
			return rep[1].Outcome == model.OutcomeDelivered && rep[2].Outcome == model.OutcomeDelivered
		})
		at := r.sentLines(t, s)
		if len(at) != 2 {
			t.Fatalf("받은 줄 %d, 둘이어야 한다: %q", len(at), s.heads(t))
		}
		if d := at[0].Sub(t0); d < r.k.Collect-50*time.Millisecond {
			t.Fatalf("한가한 세션의 첫 줄이 첫째를 둔 %v 뒤에 왔다 - 모음 창 %v 을 지나야 한다", d, r.k.Collect)
		}
		if d := at[1].Sub(at[0]); d < r.k.LineGap-50*time.Millisecond {
			t.Fatalf("창 안에 온 둘째의 줄이 첫 줄 %v 뒤에 왔다 - 한 묶음의 줄 사이 %v 뒤여야 한다", d, r.k.LineGap)
		}
	})
	t.Run("묶음 뒤에 온 것은 간격 끝", func(t *testing.T) {
		r := newAgentRig(t)
		r.k.Collect = 100 * time.Millisecond
		r.k.BatchGap = time.Second
		r.k.Rescan = time.Hour // 다음 묶음은 간격 끝의 다시 깨움이 회수한다 - 잦은 훑기의 회수가 그것을 가리지 않게
		s := r.sock("a.sock")
		r.register("cc-a", "sess-a", s)
		a1, a3 := testAttempt(1, 100, "sess-a", "cc-a", "card-1"), testAttempt(3, 102, "sess-a", "cc-a", "card-3")
		r.f.setAttempts(a1)
		r.start()
		c := r.f.nextConn(t)
		waitFor(t, "첫 묶음의 보고", func() bool { return r.f.reported()[1].Outcome == model.OutcomeDelivered })
		r.f.set(func() { r.f.attempts = append(r.f.attempts, a3) })
		c.write(planText)
		waitFor(t, "다음 묶음의 보고", func() bool { return r.f.reported()[3].Outcome == model.OutcomeDelivered })
		at := r.sentLines(t, s)
		if len(at) != 2 {
			t.Fatalf("받은 줄 %d, 둘이어야 한다: %q", len(at), s.heads(t))
		}
		if d := at[1].Sub(at[0]); d < r.k.BatchGap-50*time.Millisecond {
			t.Fatalf("묶음 뒤에 온 셋째가 앞 줄 %v 뒤에 왔다 - 간격 %v 뒤여야 한다", d, r.k.BatchGap)
		}
	})
}

// TestRingDueAt 은 다음 묶음의 때(ringDueAt)를 상수로 잰다: 한가하면(앞 묶음 없음 · 앞 묶음 끝 + 간격이 지났거나 바로 지금) 지금 + 모음 창,
// 아니면 앞 묶음 끝 + 간격 - 모음 창을 더하지도 · 창 끝과 견주지도 않는다.
func TestRingDueAt(t *testing.T) {
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	const gap, collect = 2 * time.Second, 600 * time.Millisecond
	for _, c := range []struct {
		name   string
		end    time.Time
		hasEnd bool
		want   time.Time
	}{
		{"앞 묶음 없음", time.Time{}, false, now.Add(collect)},
		{"앞 묶음 표지가 없다(끝 값은 안 본다)", now, false, now.Add(collect)},
		{"간격이 지났다", now.Add(-gap - time.Millisecond), true, now.Add(collect)},
		{"간격이 바로 지금 끝난다", now.Add(-gap), true, now.Add(collect)},
		{"간격이 창보다 먼저 끝난다", now.Add(-gap + 100*time.Millisecond), true, now.Add(100 * time.Millisecond)},
		{"간격이 창보다 늦게 끝난다", now.Add(-100 * time.Millisecond), true, now.Add(gap - 100*time.Millisecond)},
		{"방금 울렸다", now, true, now.Add(gap)},
	} {
		if got := ringDueAt(now, c.end, c.hasEnd, gap, collect); !got.Equal(c.want) {
			t.Errorf("%s: 다음 묶음의 때 = 지금%+v, 지금%+v 여야 한다", c.name, got.Sub(now), c.want.Sub(now))
		}
	}
	if got := ringDueAt(now, time.Time{}, false, gap, 0); !got.Equal(now) {
		t.Errorf("모음 창 0 의 한가한 세션 = 지금%+v, 지금이어야 한다", got.Sub(now))
	}
}

// 오래 도는 agent 는 처음 재고 연 상태 폴더 · 받는 곳 폴더에만 쓴다 - 도는 사이 그 경로가 다른 폴더로 바뀌어도(옛 폴더를 옮기고 같은
// 이름의 새 폴더를 둔다) 바뀐 경로를 따라 쓰지 않고, 울림도 처음 연 받는 곳 폴더의 등록을 따른다.
func TestAgentDirSwapNoFollow(t *testing.T) {
	r := newAgentRig(t)
	s := r.sock("a.sock")
	r.register("cc-a", "sess-a", s)
	r.f.setAttempts(testAttempt(1, 100, "sess-a", "cc-a", "card-1"))
	r.start()
	c := r.f.nextConn(t)
	waitFor(t, "첫 보고", func() bool { return r.f.reported()[1].Outcome == model.OutcomeDelivered })
	regPath := filepath.Join(r.root, sessionsDirName, agentTestServer)
	swapped := []string{r.stateDir(), regPath}
	for _, p := range swapped {
		if err := os.Rename(p, p+"-moved"); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(p, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	r.f.setAttempts(testAttempt(2, 200, "sess-a", "cc-a", "card-2"))
	r.settle(c)
	waitFor(t, "둘째 보고", func() bool { return r.f.reported()[2].Outcome != "" })
	for _, p := range swapped {
		ents, err := os.ReadDir(p)
		if err != nil {
			t.Fatal(err)
		}
		if len(ents) != 0 {
			names := []string{}
			for _, e := range ents {
				names = append(names, e.Name())
			}
			t.Fatalf("바뀐 경로 %s 에 %q 를 썼다 - 처음 연 폴더에만 써야 한다", filepath.Base(p), names)
		}
	}
	if got := r.f.reported()[2].Outcome; got != model.OutcomeDelivered {
		t.Fatalf("둘째 시도의 끝값 %q - 처음 연 받는 곳 폴더의 등록으로 울려야 한다", got)
	}
	if n := len(s.lines()); n != 2 {
		t.Fatalf("받은 줄 %d, 둘이어야 한다", n)
	}
	b, err := os.ReadFile(agentStatePath(r.stateDir()+"-moved", agentTestServer))
	if err != nil {
		t.Fatal(err)
	}
	var st agentState
	if err := json.Unmarshal(b, &st); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, rec := range st.Rang {
		found = found || rec.Attempt == 2 && rec.Outcome == model.OutcomeDelivered
	}
	if !found {
		t.Fatalf("처음 연 상태 폴더의 기록에 둘째 시도가 없다: %+v", st.Rang)
	}
}

// 소켓의 주인은 같은 경로의 산 등록 가운데 가장 늦은 차례 하나다 - 옛 주인의 등록이 남아 있어도(교체 중 · 지우기 전에 죽음) 그 등록으로는
// 안 울리고, 제 프롬프트의 갱신(차례 · 시각)은 소유 세대를 안 바꾼다.
func TestRegForOwner(t *testing.T) {
	id := &sockID{Dev: 1, Ino: 2}
	a := sessionReg{CC: "cc-a", FdSession: "sess-a", Socket: "/run/s", SockID: id, Tick: 3, StartTick: 3, WrittenAt: "2026-12-01T00:00:01Z"}
	b := sessionReg{CC: "cc-b", FdSession: "sess-b", Socket: "/run/s", SockID: id, Tick: 5, StartTick: 5, WrittenAt: "2026-12-01T00:00:02Z"}
	ended := sessionReg{CC: "cc-c", EndedTick: 9, WrittenAt: "2026-12-01T00:00:03Z"}
	regs := []sessionReg{a, b, ended}
	if _, why := regFor(regs, "sess-a", "cc-a"); why != model.WhyStaleRegistration {
		t.Fatalf("옛 주인의 등록 = %q, stale_registration 이어야 한다", why)
	}
	if got, why := regFor(regs, "sess-b", "cc-b"); why != "" || got.CC != "cc-b" {
		t.Fatalf("지금 주인의 등록 = %q %q", got.CC, why)
	}
	if got, why := regFor([]sessionReg{a, ended}, "sess-a", "cc-a"); why != "" || got.CC != "cc-a" {
		t.Fatalf("홀로 남은 등록 = %q %q, 끝 표지는 주인을 안 다툰다", got.CC, why)
	}
	refreshed := a
	refreshed.Tick, refreshed.WrittenAt, refreshed.Mode = 7, "2026-12-01T00:00:09Z", "plan"
	if refreshed.regOwner() != a.regOwner() {
		t.Fatal("제 프롬프트의 갱신이 소유 세대를 바꿨다")
	}
	moved := a
	moved.SockID, moved.StartTick = &sockID{Dev: 1, Ino: 3}, 7
	if moved.regOwner() == a.regOwner() {
		t.Fatal("새 소켓 객체로 다시 등록해도 소유 세대가 같다")
	}
}

// 같은 cc 가 같은 소켓으로 다시 시작해도(SessionStart - 처음 등록한 차례가 바뀐다) 소유 세대가 바뀐 것이다 - 묶음 가운데의 다음 줄은 쓰지
// 않고 stale_registration, 새 세대로 회수한 다음 시도는 운다.
func TestAgentRegRestartMidBatch(t *testing.T) {
	r := newAgentRig(t)
	s := r.sock("a.sock")
	r.register("cc-a", "sess-a", s)
	a1, a2 := testAttempt(1, 100, "sess-a", "cc-a", "card-1"), testAttempt(2, 101, "sess-a", "cc-a", "card-2")
	a3 := testAttempt(3, 102, "sess-a", "cc-a", "card-3")
	r.f.setAttempts(a1, a2)
	dir := r.regDir()
	id, ok := sockIDAt(s.path)
	if !ok {
		t.Fatal("소켓 객체를 못 쟀다")
	}
	var restarted atomic.Bool
	r.setDial(func(ctx context.Context, path string) (net.Conn, error) {
		conn, err := dialUnix(ctx, path)
		if err != nil {
			return nil, err
		}
		var wrote atomic.Bool
		return &hookConn{Conn: conn, onWrite: func() { wrote.Store(true) }, onClose: func() {
			if !wrote.Load() || !restarted.CompareAndSwap(false, true) {
				return
			}
			k, err := regTakeTick(dir)
			if err == nil {
				var res string
				res, err = regApply(dir, regEventStart, k, sessionReg{CC: "cc-a", FdSession: "sess-a", Socket: s.path, SockID: &id, Mode: "default"}, time.Now())
				if err == nil && res != regWritten {
					err = fmt.Errorf("결과 %s", res)
				}
			}
			if err != nil {
				t.Errorf("다시 시작한 등록을 못 적었다: %v", err)
			}
			r.f.set(func() { r.f.attempts = append(r.f.attempts, a3) })
		}}, nil
	})
	r.start()
	c := r.f.nextConn(t)
	waitFor(t, "둘째 시도의 보고", func() bool { _, ok := r.f.reported()[2]; return ok })
	if it := r.f.reported()[2]; it.Outcome != model.OutcomeFailed || it.Why != model.WhyStaleRegistration {
		t.Fatalf("다시 시작한 뒤 묶음 가운데 둘째 시도의 보고 = %+v, failed stale_registration 이어야 한다", it)
	}
	c.write(planText)
	waitFor(t, "새 세대 시도의 보고", func() bool { return r.f.reported()[3].Outcome == model.OutcomeDelivered })
	heads := s.heads(t)
	if len(heads) != 2 || !strings.Contains(heads[0], "card-1") || !strings.Contains(heads[1], "card-3") {
		t.Fatalf("받은 줄 = %q, card-1 · card-3 두 줄이어야 한다", heads)
	}
}
