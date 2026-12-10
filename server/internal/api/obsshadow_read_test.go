package api

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/service"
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
