package main

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/kweiza/flightdeck/internal/auth"
)

// commands 는 단계 목록의 명령이다.
func commands(steps []SetupStep) []string {
	var out []string
	for _, s := range steps {
		out = append(out, s.Command)
	}
	return out
}

// TestPlanSetupAuthBranches 는 fd setup 의 인증 갈래 표다(설계 1.2 + 결정 D4 · 「Ready 오판」). 축(도달 · auth_mode · whoami 상태 ·
// 주체 · 기계 갈래 · 환경 FD_TOKEN · 기기 토큰 파일)을 하나씩 뒤집는다. Ready 를 막는 것은 거절 · 확인 불가뿐이고, 전환 단계에서 통한
// 공용 · 무인증의 로그인은 권고(Advice)로 따로 난다.
func TestPlanSetupAuthBranches(t *testing.T) {
	ok := func(kind string) WhoProbe {
		return WhoProbe{State: whoOK, Kind: kind, Login: "kim", Role: "admin", MachineName: "mac-1"}
	}
	rej := func(code string) WhoProbe { return WhoProbe{State: whoRejected, Code: code} }
	cases := []struct {
		name     string
		mut      func(*SetupState)
		ready    bool
		steps    []string // 필수 단계의 명령(부분 글)
		noStep   string   // 필수 단계에 없어야 할 명령(부분 글)
		advice   bool
		line     string // 인증 줄(부분 글)
		inReason string
		inWhy    string // 단계 · 권고의 왜(부분 글)
		warn     bool
	}{
		{"1 미도달 서버 · 기기 토큰 없음", func(s *SetupState) { s.Reachable = false }, false, []string{"up -d --build", "fd setup --token-file"}, "", false, "서버에 못 닿았다", "", "", false},
		{"2 미도달 서버 · 기기 토큰 있음", func(s *SetupState) { s.Reachable = false; s.HeldDevice = true }, false, []string{"up -d --build"}, "--token-file", false, "서버에 못 닿았다", "", "", false},
		{"3 auth_mode 없는 옛 서버", func(s *SetupState) {}, true, nil, "", false, "옛 판", "", "", false},
		{"4 whoami 없는 판", func(s *SetupState) { s.AuthMode = "transition"; s.Who = WhoProbe{State: whoAbsent} }, true, nil, "", false, "whoami 가 없다", "", "", false},
		{"5 기기 토큰", func(s *SetupState) { s.AuthMode = "accounts"; s.Who = ok("device"); s.HeldDevice = true }, true, nil, "", false, "기기 토큰 · 계정 kim(admin) · 기기 mac-1", "", "", false},
		{"6 철회된 기기 토큰", func(s *SetupState) {
			s.AuthMode = "accounts"
			s.Who = rej(auth.CodeCredentialRevoked)
			s.HeldDevice = true
		}, false, []string{"fd login"}, "", false, "거절(401 credential_revoked)", "", "철회됐거나", false},
		{"6 서버가 모르는 기기 토큰", func(s *SetupState) {
			s.AuthMode = "transition"
			s.Who = rej(auth.CodeCredentialUnknown)
			s.HeldDevice = true
		}, false, []string{"fd login"}, "", false, "거절", "", "철회됐거나", false},
		{"6b 꺼진 계정", func(s *SetupState) {
			s.AuthMode = "accounts"
			s.Who = rej(auth.CodeAccountDisabled)
			s.HeldDevice = true
		}, false, nil, "fd login", false, "거절", "계정이 꺼져", "", false},
		{"7 전환 · 공용 토큰", func(s *SetupState) { s.AuthMode = "transition"; s.Who = ok("shared") }, true, nil, "", true, "공용 토큰", "", "계정 단계", false},
		{"8 전환 · 무인증", func(s *SetupState) { s.AuthMode = "transition"; s.Who = ok("anonymous") }, true, nil, "", true, "무인증", "", "계정 단계", false},
		{"9 계정 단계 · 공용 토큰 거절", func(s *SetupState) { s.AuthMode = "accounts"; s.Who = rej("unauthorized") }, false, []string{"fd login"}, "", false, "거절", "", "--invite -", false},
		{"전환 · 틀린 공용 토큰", func(s *SetupState) { s.AuthMode = "transition"; s.Who = rej("unauthorized") }, false, []string{"fd login"}, "", false, "거절", "", "전환 단계", false},
		{"10 환경 FD_TOKEN 이 기기 토큰을 가림", func(s *SetupState) {
			s.AuthMode = "transition"
			s.Who = ok("shared")
			s.EnvToken, s.HeldDevice = true, true
		}, true, nil, "", false, "공용 토큰", "", "", true},
		{"10b 계정 단계 · 환경 FD_TOKEN 이 가려 거절", func(s *SetupState) {
			s.AuthMode = "accounts"
			s.Who = rej("unauthorized")
			s.EnvToken, s.HeldDevice = true, true
		}, false, nil, "fd login", false, "거절", "환경 FD_TOKEN 을 거절했다", "", true},
		{"11 환경 FD_TOKEN · 기기 토큰 없음(전환)", func(s *SetupState) { s.AuthMode = "transition"; s.Who = ok("shared"); s.EnvToken = true }, true, nil, "", true, "공용 토큰", "", "환경 FD_TOKEN 을 지운다", false},
		{"11 환경 FD_TOKEN · 기기 토큰 없음(계정)", func(s *SetupState) { s.AuthMode = "accounts"; s.Who = rej("unauthorized"); s.EnvToken = true }, false, []string{"fd login"}, "", false, "거절", "", "환경 FD_TOKEN 을 지운다", false},
		{"12 확인 불가(5xx · 전송 실패)", func(s *SetupState) { s.AuthMode = "transition"; s.Who = WhoProbe{State: whoFailed, Detail: "503"} }, false, nil, "", false, "확인 못 함 - 503", "확인하지 못했다", "", false},
		{"12 fd 가 안 싣는 주체", func(s *SetupState) { s.AuthMode = "transition"; s.Who = ok("web") }, false, nil, "", false, "확인 못 함", "", "", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p := PlanSetup(state(c.mut))
			if p.Ready != c.ready {
				t.Errorf("Ready = %v (%v)", p.Ready, c.ready)
			}
			got := strings.Join(commands(p.Steps), "\n")
			for _, w := range c.steps {
				if !strings.Contains(got, w) {
					t.Errorf("필수 단계에 %q 가 없다:\n%s", w, got)
				}
			}
			if len(c.steps) == 0 && len(p.Steps) != 0 {
				t.Errorf("필수 단계가 없어야 한다:\n%s", got)
			}
			if c.noStep != "" && strings.Contains(got, c.noStep) {
				t.Errorf("필수 단계에 %q 가 있다:\n%s", c.noStep, got)
			}
			if (len(p.Advice) > 0) != c.advice {
				t.Errorf("권고 = %v (%v)", p.Advice, c.advice)
			}
			if !strings.Contains(p.Auth, c.line) {
				t.Errorf("인증 줄 = %q (%q)", p.Auth, c.line)
			}
			if c.inReason != "" && !strings.Contains(p.Reason, c.inReason) {
				t.Errorf("사유 = %q (%q)", p.Reason, c.inReason)
			}
			if c.inWhy != "" {
				var whys []string
				for _, s := range append(append([]SetupStep(nil), p.Steps...), p.Advice...) {
					whys = append(whys, s.Why)
				}
				if !strings.Contains(strings.Join(whys, "\n"), c.inWhy) {
					t.Errorf("왜에 %q 가 없다: %v", c.inWhy, whys)
				}
			}
			if (p.AuthWarn != "") != c.warn {
				t.Errorf("경고 = %q (%v)", p.AuthWarn, c.warn)
			}
			for _, s := range append(append([]SetupStep(nil), p.Steps...), p.Advice...) {
				if s.Command == loginCmd && !s.ByHand {
					t.Errorf("fd login 이 [직접] 이 아니다: %+v", s)
				}
			}
		})
	}
}

// TestRenderSetupKeepsAdviceApartFromNothingToDo 는 전환 단계의 로그인 권고가 「할 일 없음」 을 깨지 않고 따로 난다는 것이다(결정 D4 -
// 로그인 권고와 지금 쓸 수 있음을 따로 낸다). 렌더에 토큰 꼴이 없다.
func TestRenderSetupKeepsAdviceApartFromNothingToDo(t *testing.T) {
	txt := RenderSetupPlan(PlanSetup(state(func(s *SetupState) {
		s.AuthMode = "transition"
		s.Who = WhoProbe{State: whoOK, Kind: "shared"}
	})))
	for _, want := range []string{"인증      공용 토큰", "■ 할 일 없음", "■ 계정 단계로 옮길 때", "$ fd login", "[직접]"} {
		if !strings.Contains(txt, want) {
			t.Errorf("%q 가 없다:\n%s", want, txt)
		}
	}
	if strings.Index(txt, "■ 할 일 없음") > strings.Index(txt, "■ 계정 단계로 옮길 때") {
		t.Errorf("권고가 할 일 없음보다 먼저 난다:\n%s", txt)
	}
	if strings.Contains(txt, string(auth.DeviceToken)) {
		t.Errorf("렌더에 토큰 접두가 나왔다:\n%s", txt)
	}
}

// TestProbeWhoSeparatesRejectedFromUnconfirmed 는 whoami 결과의 갈래다: 401 은 거절(기계 갈래와 함께), 404 는 whoami 없는 판, 전송
// 실패 · 5xx · 그 밖 상태는 확인 불가다(「Ready 오판」 - 전송 실패 · 5xx 를 통과로 읽지 않는다).
func TestProbeWhoSeparatesRejectedFromUnconfirmed(t *testing.T) {
	dev, _ := auth.NewToken(auth.DeviceToken)
	cases := []struct {
		err   error
		state string
		code  string
	}{
		{nil, whoOK, ""},
		{&APIError{Status: 401, Code: auth.CodeCredentialRevoked}, whoRejected, auth.CodeCredentialRevoked},
		{&APIError{Status: 404}, whoAbsent, ""},
		{&APIError{Status: 403, Code: "transport_refused"}, whoFailed, ""},
		{&APIError{Status: 429, Code: "rate_limited"}, whoFailed, ""},
		{&UpstreamError{Status: 502}, whoFailed, ""},
		{fmt.Errorf("%w: 연결 거부 %s", ErrUnreachable, dev), whoFailed, ""},
		{&TransportRefusal{Reason: "평문"}, whoFailed, ""},
	}
	for _, c := range cases {
		w := probeWho(whoAmIReply{Kind: "device"}, c.err)
		if w.State != c.state || w.Code != c.code {
			t.Errorf("%v: %+v - state=%s code=%s 여야 한다", c.err, w, c.state, c.code)
		}
		if strings.Contains(w.Detail, dev) {
			t.Errorf("사유에 토큰이 실렸다: %q", w.Detail)
		}
	}
	if w := probeWho(whoAmIReply{}, errors.New("x")); w.State != whoFailed {
		t.Errorf("모르는 오류 = %+v (failed)", w)
	}
}

// TestSetupReportReadsWhoTheServerSays 는 보고 갈래의 배선이다: fd setup 이 실제 서버의 healthz(auth_mode)와 whoami 를 읽어 인증 줄을
// 내고, 기기 토큰 파일(HeldDevice)을 FD_TOKEN 을 가린 같은 해석으로 잰다. 순수 판정만 재면 관측이 그 값을 안 채워도 초록이다.
func TestSetupReportReadsWhoTheServerSays(t *testing.T) {
	h := newHarnessAuth(t, "harness-shared-token")
	// 전환 단계 서버 + 맞는 공용 토큰(환경) - 통하고 권고가 난다.
	code, out := h.runEnv(h.unpinnedEnv(map[string]string{"FD_TOKEN": h.token}), "", "setup")
	if code != 0 || !strings.Contains(out, "인증      공용 토큰") || !strings.Contains(out, "■ 계정 단계로 옮길 때") {
		t.Fatalf("공용 토큰 갈래가 안 났다(%d):\n%s", code, out)
	}
	if strings.Contains(out, h.token) {
		t.Fatalf("출력에 토큰 값이 나왔다:\n%s", out)
	}
	// 틀린 공용 토큰 - 거절이고 Ready 가 아니다.
	_, out = h.runEnv(h.unpinnedEnv(map[string]string{"FD_TOKEN": "wrong-token"}), "", "setup")
	if !strings.Contains(out, "거절(401") || strings.Contains(out, "■ 할 일 없음") || !strings.Contains(out, "$ fd login") {
		t.Fatalf("틀린 토큰이 거절로 안 났다:\n%s", out)
	}
	// 이 기기가 그 서버에 로그인해 둔 기기 토큰 파일(서버는 모른다) - FD_TOKEN 을 가린 해석이 기기 토큰을 읽고, whoami 는 거절한다.
	env := h.unpinnedEnv(nil)
	delete(env, "FD_URL")
	delete(env, "FD_TOKEN")
	cfgPath, _ := ConfigPath(envOf(env), h.home)
	origin, _ := OriginOf(h.srv.URL)
	saveDeviceLogin(t, cfgPath, h.srv.URL, origin, newDeviceToken(t))
	_, out = h.runEnv(env, "", "setup")
	if !strings.Contains(out, "credential_unknown") || !strings.Contains(out, "철회됐거나 서버가 모른다") {
		t.Fatalf("기기 토큰 거절 갈래가 안 났다:\n%s", out)
	}
	// 같은 기기 토큰 파일 + 환경 FD_TOKEN(맞는 공용 토큰) - 공용 토큰이 먼저 실리고 경고가 난다.
	env["FD_TOKEN"] = h.token
	_, out = h.runEnv(env, "", "setup")
	if !strings.Contains(out, "인증      공용 토큰") || !strings.Contains(out, "FD_TOKEN 이 이 기기의 기기 토큰보다 먼저 실린다") {
		t.Fatalf("환경 FD_TOKEN 경고가 안 났다:\n%s", out)
	}
}
