package api

import (
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/printer"
	"go/token"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/service"
	"github.com/kweiza/flightdeck/internal/store"
)

// 관측 그림자 읽기(GET /api/v1/observations/shadow)의 인가를 **실제 게이트**로 잰다(설계 T-B1): 두 인증 단계 × 주체. 계정에 묶인 관리자만
// 200 이고, 전환 단계의 루프백 무인증 · 공용 토큰(둘 다 역할 admin · 계정 없음)과 회원은 403, 계정 단계의 무자격은 게이트의 401 이다.
// 어느 갈래도 원장(이벤트)을 바꾸지 않는다.

const shadowPath = "/api/v1/observations/shadow?project=" + testProject + "&days=1"

// seedShadowLines 는 프로젝트 줄 · 서버 줄 하나씩을 원장에 직접 단다(두 계정 기기의 몫이 섞인 줄 - 행으로는 거를 수 없다).
func (e *env) seedShadowLines() {
	e.t.Helper()
	at := time.Now().UTC().Add(-time.Hour).Format("2006-01-02T15:04:05.000000Z")
	t := judge.NewShadowTally()
	t.Axis(judge.AxisHead).Planned, t.Axis(judge.AxisHead).Equal = 3, 3
	line, _ := json.Marshal(judge.ShadowTallyLine{V: 2, ShadowV: judge.ShadowVersion, Boot: "b1", Batch: 1, AliveS: 600, Scope: "ops",
		ShadowTally: t})
	srv, _ := json.Marshal(judge.ShadowServerLine{V: 2, ShadowV: judge.ShadowVersion, Boot: "b1", Batch: 1, AliveS: 600})
	e.rawExec("INSERT INTO event(at, project, kind, payload) VALUES (" + sqlLit(at, testProject, judge.EventObsShadowTally, string(line)) + ")")
	e.rawExec("INSERT INTO event(at, project, kind, payload) VALUES (" + sqlLit(at) + ", NULL, " + sqlLit(judge.EventObsShadowTally, string(srv)) + ")")
}

func TestObsShadowReadIsForAccountAdminsOnly(t *testing.T) {
	type probe struct {
		name string
		opt  []reqOpt
		code int
		ec   string
	}
	run := func(t *testing.T, e *env, probes []probe) {
		e.seedShadowLines()
		events := e.rawCell("SELECT count(*) FROM event")
		for _, p := range probes {
			w := e.do(http.MethodGet, shadowPath, nil, p.opt...)
			if w.Code != p.code {
				t.Errorf("%s: %d %s - %d 여야 한다", p.name, w.Code, w.Body.String(), p.code)
				continue
			}
			if p.ec != "" && errorOf(t, w)["code"] != p.ec {
				t.Errorf("%s: code %v - %s 여야 한다", p.name, errorOf(t, w)["code"], p.ec)
			}
			if w.Code == http.StatusOK {
				var s judge.ShadowSummary
				if err := json.Unmarshal(w.Body.Bytes(), &s); err != nil {
					t.Fatalf("%s: 응답 해석: %v", p.name, err)
				}
				if c := s.Tally.Pairs[judge.AxisHead]; c == nil || c.Equal != 3 || s.Batches != 1 || s.CoverageS != 600 {
					t.Errorf("%s: 합산이 원장과 다르다: %+v · 배치 %d · 덮음 %d", p.name, c, s.Batches, s.CoverageS)
				}
			} else if strings.Contains(w.Body.String(), `"tally"`) {
				t.Errorf("%s: 거절 응답에 합산이 실렸다: %s", p.name, w.Body.String())
			}
		}
		if got := e.rawCell("SELECT count(*) FROM event"); got != events {
			t.Errorf("읽기가 원장에 썼다: 이벤트 %s → %s", events, got)
		}
	}
	t.Run("전환 단계 무인증", func(t *testing.T) {
		e := newEnv(t, nil)
		run(t, e, []probe{{"루프백 무인증", []reqOpt{loopback()}, http.StatusForbidden, CodeObsShadowForbidden}})
	})
	t.Run("전환 단계 공용 토큰", func(t *testing.T) {
		e := newAccountEnv(t, func(o *Options) { o.AuthMode = auth.ModeTransition })
		e.member("kim")
		run(t, e.env, []probe{
			{"공용 토큰", []reqOpt{bearer(sharedToken)}, http.StatusForbidden, CodeObsShadowForbidden},
			{"회원 기기", []reqOpt{bearer(e.device("m-kim", "kim"))}, http.StatusForbidden, CodeObsShadowForbidden},
			{"관리자 기기", []reqOpt{bearer(e.device("m-admin", e.admin.AccountID))}, http.StatusOK, ""},
		})
	})
	t.Run("계정 단계", func(t *testing.T) {
		e := newAccountEnv(t)
		e.member("kim")
		run(t, e.env, []probe{
			{"무자격", nil, http.StatusUnauthorized, ""},
			{"공용 토큰", []reqOpt{bearer(sharedToken)}, http.StatusUnauthorized, ""},
			{"회원 기기", []reqOpt{bearer(e.device("m-kim", "kim"))}, http.StatusForbidden, CodeObsShadowForbidden},
			// 화면 세션 쿠키는 REST 에서 인정되지 않는다(머리 전용 - 게이트 401). 판정(CanReadObsShadow)은 화면 주체도 받지만 이 경로에 안 온다.
			{"관리자 화면 쿠키", []reqOpt{withCookie(SessionCookieName, e.adminCookie)}, http.StatusUnauthorized, ""},
			{"관리자 기기", []reqOpt{bearer(e.device("m-admin", e.admin.AccountID))}, http.StatusOK, ""},
		})
	})
}

// TestCanReadObsShadowTable 은 판정 함수의 갈래 전부다(주체 꼴 × 역할 × 계정).
func TestCanReadObsShadowTable(t *testing.T) {
	cases := []struct {
		p  auth.Principal
		ok bool
	}{
		{auth.Principal{Kind: auth.KindDevice, AccountID: "a", Role: auth.RoleAdmin, MachineID: "m"}, true},
		{auth.Principal{Kind: auth.KindWeb, AccountID: "a", Role: auth.RoleAdmin}, true},
		{auth.Principal{Kind: auth.KindDevice, AccountID: "a", Role: auth.RoleMember, MachineID: "m"}, false},
		{auth.Principal{Kind: auth.KindWeb, AccountID: "a", Role: auth.RoleMember}, false},
		{auth.Principal{Kind: auth.KindShared, Role: auth.RoleAdmin}, false},
		{auth.Principal{Kind: auth.KindShared, AccountID: "a", Role: auth.RoleAdmin}, false}, // 계정이 붙어도 기기 · 화면 주체가 아니면 아니다
		{auth.Principal{Kind: auth.KindAnonymous, Role: auth.RoleAdmin}, false},
		{auth.Principal{Kind: auth.KindBootstrap}, false},
		{auth.Principal{Kind: auth.KindDevice, Role: auth.RoleAdmin, MachineID: "m"}, false}, // 계정 없는 관리자 역할
		{auth.Principal{}, false},
	}
	for _, c := range cases {
		if got := canReadObsShadow(c.p); got != c.ok {
			t.Errorf("%+v: %v - %v 여야 한다", c.p, got, c.ok)
		}
	}
}

func TestObsShadowReadRefusesBadQueries(t *testing.T) {
	e := newAccountEnv(t)
	tok := e.device("m-admin", e.admin.AccountID)
	for _, q := range []string{"?days=1", "?project=" + testProject + "&days=0", "?project=" + testProject + "&days=15",
		"?project=" + testProject + "&days=x", "?project=" + testProject + "&until=어제"} {
		if w := e.do(http.MethodGet, "/api/v1/observations/shadow"+q, nil, bearer(tok)); w.Code != http.StatusBadRequest {
			t.Errorf("%s: %d %s - 400 이어야 한다", q, w.Code, w.Body.String())
		}
	}
}

func canReadObsShadow(p auth.Principal) bool { return service.CanReadObsShadow(p).OK }

// TestObsShadowReadGuardIsTheFirstStatement 는 GET 처리기의 **첫 문장**이 인가임을 소스로 잰다(설계 7.1 「처리기 첫 줄」): 질의 해석 ·
// 원장 확인보다 앞이어야 거절 전에 400 문구 · 상태가 새지 않는다. 꼴: `if v := service.CanReadObsShadow(principal(r)); !v.OK { …; return }`.
func TestObsShadowReadGuardIsTheFirstStatement(t *testing.T) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "handlers_observations.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	var fn *ast.FuncDecl
	for _, d := range f.Decls {
		if fd, ok := d.(*ast.FuncDecl); ok && fd.Name.Name == "handleGetObsShadow" {
			fn = fd
		}
	}
	if fn == nil || fn.Body == nil || len(fn.Body.List) == 0 {
		t.Fatal("handleGetObsShadow 를 못 찾았다 - 훑기가 무너졌다")
	}
	src := func(n ast.Node) string {
		var b strings.Builder
		if err := printer.Fprint(&b, fset, n); err != nil {
			t.Fatal(err)
		}
		return b.String()
	}
	first, ok := fn.Body.List[0].(*ast.IfStmt)
	if !ok || first.Init == nil {
		t.Fatalf("첫 문장이 인가 if 가 아니다: %s", src(fn.Body.List[0]))
	}
	init, cond := src(first.Init), src(first.Cond)
	last := first.Body.List[len(first.Body.List)-1]
	if init != "v := service.CanReadObsShadow(principal(r))" || cond != "!v.OK" {
		t.Fatalf("첫 문장이 인가가 아니다: if %s; %s", init, cond)
	}
	if _, ret := last.(*ast.ReturnStmt); !ret {
		t.Fatalf("인가 거절 갈래가 돌아가지 않는다: %s", src(last))
	}
}

// TestHubStreamSeen 은 관측 그림자의 「조용함」 확인 재료(Hub.StreamSnapshot 의 Seen)를 잰다: 허브가 since 뒤에 섰으면 모름(known 거짓),
// 기기 스트림이 since 뒤에 새로 붙었거나 지금 붙어 있으면 seen, since 때 붙어 있다 그 뒤 떨어진 것은 seen 이 아니다(그것이 조용함이다).
// 화면 구독 · 승격 전 후보는 기기 스트림이 아니다. 받은 시각은 관측 처리기처럼 허브 시계(Stamp)로 찍는다.
func TestHubStreamSeen(t *testing.T) {
	clk := &obsClock{}
	clk.set(time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC))
	beforeHub := clk.now().Add(-time.Second)
	h := NewHub(4, clk.now)
	tick := func() time.Time { clk.step(time.Second); return h.Stamp() }
	h.lim = hubLimits{devices: 3, candidates: 2, perDevice: 2}
	kim := StreamOwner{Account: "kim", Machine: "m-kim"}
	want := func(what string, since time.Time, seen, known bool) {
		t.Helper()
		if s, k := h.StreamSnapshot().Seen("m-kim", since); s != seen || k != known {
			t.Fatalf("%s: seen %v known %v - seen %v known %v 여야 한다", what, s, k, seen, known)
		}
	}
	want("허브 앞 시각", beforeHub, false, false)
	t0 := tick()
	h.Subscribe("", kim)
	cand, err := h.Candidate(kim)
	if err != nil {
		t.Fatal(err)
	}
	want("화면 구독 · 후보만", t0, false, true)
	tick()
	if _, err := h.Promote(cand); err != nil {
		t.Fatal(err)
	}
	want("since 뒤에 붙음", t0, true, true)
	r := tick() // 마지막 관측의 받은 시각 - 스트림은 이때 붙어 있다
	want("지금 붙어 있음", r, true, true)
	if seen, _ := h.StreamSnapshot().Seen("m-other", t0); seen {
		t.Fatal("다른 기기가 seen 이다")
	}
	tick()
	h.Unsubscribe(cand)
	want("since 때 붙어 있다 그 뒤 떨어짐", r, false, true)

	// since 뒤에 다시 붙으면 seen 이고, 다시 떨어져도 그 붙음이 남는다. 끝 표시(밀기 · 끊기)로 집합에서 빠진 스트림은 지금 붙어 있지 않다.
	tick()
	again, err := h.Candidate(kim)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.Promote(again); err != nil {
		t.Fatal(err)
	}
	r2 := tick()
	h.End(store.CredentialEnd{Kind: store.EndMachine, ID: "m-kim", Reason: store.EndRevoked})
	want("since 뒤 다시 붙음 → 끝 표시", r, true, true)
	want("붙어 있다 끝 표시(처리기 반환 전)", r2, false, true)
	h.Unsubscribe(again)
	want("since 뒤 다시 붙음 → 떨어짐", r, true, true)
	want("붙어 있다 떨어짐", r2, false, true)

	// 드레인은 스트림을 모두 끊는다 - 그 뒤의 「안 붙어 있음」은 기기의 조용함이 아니라 서버 탓이라 모른다(드레인 ~ 그림자 일꾼 정지 사이의 pick).
	third, err := h.Candidate(kim)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.Promote(third); err != nil {
		t.Fatal(err)
	}
	r3 := tick()
	want("드레인 전 붙어 있음", r3, true, true)
	h.Drain()
	want("드레인 뒤(처리기 반환 전)", r3, false, false)
	h.Unsubscribe(third)
	want("드레인 뒤(처리기 반환 뒤)", r3, false, false)
}

// TestHubStreamSeenClockBack 는 허브 시계가 뒤로 간 동안의 붙음이다: 받은 시각 R 을 찍은 뒤 시계가 R 앞으로 돌아가 기기가 다시 붙고(붙은 시각
// < R 이지만 실제로는 R 뒤다) 떨어지면, 시각만 견주면 「R 뒤 새 붙음 없음」→ 조용함이 된다. 허브는 역행을 보고 선후를 증명 못 하는 R 을
// 모름으로 낸다. 시계가 그 전 최대를 넘어 회복한 뒤 찍은 받은 시각은 다시 안다.
func TestHubStreamSeenClockBack(t *testing.T) {
	clk := &obsClock{}
	clk.set(time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC))
	h := NewHub(4, clk.now)
	kim := StreamOwner{Account: "kim", Machine: "m-kim"}
	attach := func() *Sub {
		t.Helper()
		c, err := h.Candidate(kim)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := h.Promote(c); err != nil {
			t.Fatal(err)
		}
		return c
	}
	clk.step(time.Minute)
	first := attach()
	clk.step(time.Minute)
	r := h.Stamp()
	h.Unsubscribe(first)
	if s, k := h.StreamSnapshot().Seen("m-kim", r); s || !k {
		t.Fatalf("역행 전 R 뒤 떨어짐: seen %v known %v - 조용함(seen 거짓 · known 참)이어야 한다", s, k)
	}
	clk.step(-30 * time.Second) // 시계가 R 앞으로 돌아간다
	again := attach()           // 실제로는 R 뒤의 붙음 - 붙은 시각은 R 앞이다
	h.Unsubscribe(again)
	if s, k := h.StreamSnapshot().Seen("m-kim", r); k {
		t.Fatalf("역행 중 R 뒤 붙음: seen %v known %v - 선후를 증명 못 하니 known 거짓이어야 한다", s, k)
	}
	clk.step(2 * time.Minute) // 그 전 최대(R)를 넘어 회복
	r2 := h.Stamp()
	if s, k := h.StreamSnapshot().Seen("m-kim", r2); s || !k {
		t.Fatalf("회복 뒤 받은 시각: seen %v known %v - 조용함(seen 거짓 · known 참)이어야 한다", s, k)
	}
}

// TestHubAttachedAtKeepsLatest 는 같은 기기의 승격 둘이 엇갈릴 때다: Promote 는 붙은 시각을 잠금 밖에서 먼저 찍으므로, 먼저 찍은 승격(t1)이
// 늦게 잠금을 얻으면 그사이 더 늦게 찍고 먼저 적은 승격(t2)의 붙은 시각을 덮을 수 있다 - 그 사이에 받은 시각 R(t1 < R < t2)이 찍혔으면 R 뒤의
// 붙음이 R 앞으로 보여 조용함이 거짓이 된다. 붙은 시각은 큰 값으로만 오른다.
//
// 엇갈림은 시간 대기 없이 만든다: 첫 승격을 별도 고루틴에서 부르고, 붙은 시각을 찍은 뒤 · 허브 잠금 앞에서 뜨는 단조 표본(mono)의 첫 호출에서
// 세운다. 찍기 시계 안에서 세우면 그 잠금을 쥔 채라 둘째 승격의 찍기도 함께 막힌다. 끼움 안에서 찍기가 이미 됐는지(찍기 시계의 최대)를 재서,
// Promote 가 단조 표본을 찍기 앞으로 옮기면(엇갈림을 못 만든다) 이 시험이 빨갛다. 역행 표시(Replayed)가 0 이라 이것은 시계 역행 길이 아니다.
func TestHubAttachedAtKeepsLatest(t *testing.T) {
	clk := &obsClock{}
	clk.set(time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC))
	h := NewHub(4, clk.now)
	kim := StreamOwner{Account: "kim", Machine: "m-kim"}
	first, err := h.Candidate(kim)
	if err != nil {
		t.Fatal(err)
	}
	second, err := h.Candidate(kim)
	if err != nil {
		t.Fatal(err)
	}
	gapHigh, release := make(chan time.Time, 1), make(chan struct{})
	var monoCalls atomic.Int32
	h.mono = func() time.Time {
		if monoCalls.Add(1) == 1 {
			h.clock.mu.Lock() // 찍기 시계의 잠금은 잎이다 - Promote 는 찍기를 마치고 이것을 놓은 뒤 단조 표본을 뜬다
			gapHigh <- h.clock.high
			h.clock.mu.Unlock()
			<-release
		}
		return monoBase
	}
	clk.step(time.Second)
	t1 := clk.now()
	firstDone := make(chan error, 1)
	go func() {
		_, err := h.Promote(first)
		firstDone <- err
	}()
	var high time.Time
	select {
	case high = <-gapHigh:
	case <-time.After(streamWait):
		close(release)
		t.Fatalf("첫 승격이 단조 표본 끼움에 %v 안에 안 왔다", streamWait)
	}
	if !high.Equal(t1) {
		close(release)
		t.Fatalf("끼움에서 찍기 시계의 최대 %v - 첫 승격이 붙은 시각(%v)을 찍은 뒤여야 엇갈림이 선다", high, t1)
	}
	clk.step(time.Second)
	t2 := clk.now()
	if _, err := h.Promote(second); err != nil {
		close(release)
		t.Fatal(err)
	}
	close(release)
	if err := <-firstDone; err != nil {
		t.Fatal(err)
	}
	snap := h.StreamSnapshot()
	if at := snap.Attached["m-kim"]; !at.Equal(t2) || !snap.Replayed.IsZero() {
		t.Fatalf("붙은 시각 %v · 역행 %v - 늦은 승격의 %v · 역행 없음이어야 한다(먼저 찍은 %v 로 되돌아가면 안 된다)", at, snap.Replayed, t2, t1)
	}
	// 둘 다 떨어진 뒤, t1 과 t2 사이의 받은 시각 R 에서 본 허브: t2 의 붙음은 R 뒤다 - 조용함이 아니다.
	h.Unsubscribe(first)
	h.Unsubscribe(second)
	if s, k := h.StreamSnapshot().Seen("m-kim", t1.Add(time.Millisecond)); !s || !k {
		t.Fatalf("R(t1 과 t2 사이) 뒤 붙었다 떨어짐: seen %v known %v - 둘 다 참이어야 한다", s, k)
	}
}

// TestHubAttachedAtIsTheConfirmMoment 는 승격 표본 → 받은 시각 R → 승격 확정 → 끊김 → pick 의 순서다. Promote 는 시계를 허브 잠금 밖에서
// 부르므로, 잠금 밖 찍기(t1)를 붙은 시각으로 적으면 그 뒤 · 확정 앞에 찍힌 R 이 붙은 시각보다 늦다 - R 뒤에 확정된 붙음이 R 앞으로 보여, 그
// 스트림이 안 들려 끊긴 뒤의 pick 은 거짓 quiet 다. 붙은 시각은 확정 순간의 찍기 시계 최대라 R 이상이고(여기서는 R 과 같다), 같은 시각은 선후를
// 증명 못 해 모름(unknown/unseen)이다. 엇갈림은 TestHubAttachedAtKeepsLatest 처럼 단조 표본 끼움(찍기 뒤 · 허브 잠금 앞)으로 시간 대기 없이
// 만든다 - 끼움에서 찍기가 이미 됐는지 재서, 엇갈림이 안 서면 빨갛다.
func TestHubAttachedAtIsTheConfirmMoment(t *testing.T) {
	clk := &obsClock{}
	clk.set(time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC))
	h := NewHub(4, clk.now)
	kim := StreamOwner{Account: "kim", Machine: "m-kim"}
	c, err := h.Candidate(kim)
	if err != nil {
		t.Fatal(err)
	}
	gapHigh, release := make(chan time.Time, 1), make(chan struct{})
	var monoCalls atomic.Int32
	h.mono = func() time.Time {
		if monoCalls.Add(1) == 1 {
			h.clock.mu.Lock()
			gapHigh <- h.clock.high
			h.clock.mu.Unlock()
			<-release
		}
		return monoBase
	}
	clk.step(time.Second)
	t1 := clk.now()
	promoted := make(chan error, 1)
	go func() {
		_, err := h.Promote(c)
		promoted <- err
	}()
	select {
	case high := <-gapHigh:
		if !high.Equal(t1) {
			close(release)
			t.Fatalf("끼움에서 찍기 시계의 최대 %v - 승격이 표본(%v)을 찍은 뒤여야 엇갈림이 선다", high, t1)
		}
	case <-time.After(streamWait):
		close(release)
		t.Fatalf("승격이 단조 표본 끼움에 %v 안에 안 왔다", streamWait)
	}
	clk.step(time.Second)
	r := h.Stamp() // 마지막 관측의 받은 시각 - 승격 표본 뒤 · 확정 앞
	close(release)
	if err := <-promoted; err != nil {
		t.Fatal(err)
	}
	h.mono = func() time.Time { return monoBase.Add(unheardT + time.Second) }
	if _, cut := h.endIfUnheard(c, unheardT); !cut {
		t.Fatal("전제: 승격 뒤 T 넘게 안 들린 스트림이 안 끊겼다")
	}
	h.Unsubscribe(c)
	snap := h.StreamSnapshot()
	if at := snap.Attached["m-kim"]; at.Before(r) || !snap.Replayed.IsZero() {
		t.Fatalf("붙은 시각 %v · 역행 %v - R(%v) 이상(확정 순간) · 역행 없음이어야 한다(표본 %v 는 R 앞이다)", at, snap.Replayed, r, t1)
	}
	seen, known := snap.Seen("m-kim", r)
	state, why := judge.ObsDeviceState(judge.ShadowDeviceIn{HasRow: true, Age: judge.ShadowFreshAge + time.Second, LastSeen: r.Add(-time.Minute),
		ReceivedAt: r, HubKnown: known, HubSeen: seen})
	if state != judge.DevUnknown || why != judge.WhyUnseen {
		t.Fatalf("R 뒤에 확정된 붙음이 끊긴 뒤의 pick: seen %v known %v → %s/%s - unknown/unseen 이어야 한다(quiet 는 거짓)", seen, known, state, why)
	}
}
