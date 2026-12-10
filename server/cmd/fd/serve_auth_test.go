package main

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/kweiza/flightdeck/internal/auth"
)

// fd doctor 는 인증 단계와 전송 정책을 함께 찍는다. 「토큰 설정됨」만으로는 그 토큰이 어디서나 통하는지(전환 단계) 부트스트랩에만
// 통하는지(계정 단계) 모른다.
func TestRenderHealthShowsAuthModeAndTransport(t *testing.T) {
	var h healthzResponse
	h.OK, h.APIVersion, h.DBOK = true, "1", true
	h.Auth.TokenSet = true
	h.AuthMode, h.TLS = "accounts", "proxy"
	got := RenderHealth(h, true, "http://x:7420")
	for _, want := range []string{"단계 accounts", "전송 모드 proxy (서버가 말한 값)", "토큰 설정 true"} {
		if !strings.Contains(got, want) {
			t.Fatalf("%q 가 화면에 없다:\n%s", want, got)
		}
	}
	if strings.Contains(got, "평문 사설망") {
		t.Fatalf("proxy 서버에 평문 경고가 붙었다:\n%s", got)
	}
	// 평문 사설망 서버는 그 값과 함께 평문 경고 · 「동의가 정한다」를 보인다 - 서버가 말한 값은 이 기기가 자격증명을 싣는 근거가 아니다.
	h.TLS = string(auth.TLSPlainPrivate)
	got = RenderHealth(h, true, "http://x:7420")
	for _, want := range []string{"전송 모드 plaintext-private (서버가 말한 값) - 평문 사설망이다", "평문 동의가 정한다"} {
		if !strings.Contains(got, want) {
			t.Fatalf("%q 가 화면에 없다:\n%s", want, got)
		}
	}
	// 이 축을 모르는 옛 서버는 두 칸을 안 낸다 - 빈 글을 「전환 단계」로, 빈 전송을 「평문 아님」으로 읽으면 안 된다.
	var old healthzResponse
	old.OK, old.APIVersion, old.DBOK = true, "1", true
	got = RenderHealth(old, true, "http://x:7420")
	for _, want := range []string{"단계 ? · 토큰 설정", "전송 모드 미확인"} {
		if !strings.Contains(got, want) {
			t.Fatalf("옛 서버의 빈 칸 %q 가 화면에 없다:\n%s", want, got)
		}
	}
}

// 사유 줄은 라벨과 **함께** 나와야 한다. 요약만 내면 "왜"가 사라진다.
func TestRenderHealthKeepsTheReasonLineBesideTheLabel(t *testing.T) {
	var h healthzResponse
	h.OK, h.APIVersion, h.DBOK = true, "1", true
	h.Auth.TokenSet = true
	h.Auth.Notice = "전환 단계다 — 기기마다 fd login 을 마치면 좁혀라"

	got := RenderHealth(h, true, "http://x:7420")
	if !strings.Contains(got, "fd login") {
		t.Fatalf("사유 줄이 화면에서 잘렸다:\n%s", got)
	}
}

// 클라이언트 미러가 새 축을 **읽어야** 화면이 그 값을 낼 수 있다 - 미러 타입은 조용히 낡는다.
func TestHealthzResponseReadsAuthModeAndTLS(t *testing.T) {
	raw := `{"ok":true,"api_version":"1","db_ok":true,"auth_mode":"accounts","tls":"files",
	         "auth":{"token_set":true,"notice":"x"}}`
	var h healthzResponse
	if err := json.Unmarshal([]byte(raw), &h); err != nil {
		t.Fatalf("역직렬화 실패: %v", err)
	}
	if h.AuthMode != "accounts" || h.TLS != "files" || !h.Auth.TokenSet {
		t.Fatalf("서버가 보낸 칸을 클라이언트가 버린다: %+v", h)
	}
}

// 인증 설정이 **api 표면까지 실제로 가는가.** 조립이 serve 본문 안에만 있으면 축 하나가 빠져도 아무 시험이 안 잡는다.
func TestServeAPIOptionsCarriesAuthConfig(t *testing.T) {
	tp := auth.TLSPolicy{Mode: auth.TLSProxy}
	opt := serveAPIOptions("tok", 60, quietLogger(), authConfig{Mode: auth.ModeAccounts, TLS: tp}, nil, nil, nil, testBoardMount)
	if opt.AuthMode != auth.ModeAccounts || opt.TLS.Mode != auth.TLSProxy {
		t.Fatalf("인증 단계 · 전송 정책이 api 옵션까지 안 간다: mode=%q tls=%q", opt.AuthMode, opt.TLS.Mode)
	}
	if opt.Token != "tok" || opt.RatePerMinute != 60 {
		t.Fatalf("기존 축이 조립에서 빠졌다: token=%q rate=%d", opt.Token, opt.RatePerMinute)
	}
}

// TestReadAuthConfigDefaultsToTransition 은 이 판의 전환 길을 잠근다: FD_AUTH 를 안 적은 지금 배포는 전환 단계로 뜬다. 기본값이
// accounts 면 갈아 끼우는 순간 FD_TOKEN 하나로 붙던 기기 · 훅 · 보드가 전부 401 이다(그 왕복은 harness 의 FD_TOKEN 시험들이 본다).
func TestReadAuthConfigDefaultsToTransition(t *testing.T) {
	ac, err := readAuthConfig(envMap(nil), loopbackAddr)
	if err != nil {
		t.Fatalf("빈 환경이 거절됐다: %v", err)
	}
	if ac.Mode != auth.ModeTransition || ac.TLS.Mode != auth.TLSOff {
		t.Fatalf("기본값이 전환 단계 · 평문이 아니다: %+v", ac)
	}
	ac, err = readAuthConfig(envMap(map[string]string{"FD_AUTH": "accounts", "FD_TLS": "proxy", "FD_TRUSTED_PROXY": "172.16.0.0/12"}), ":7420")
	if err != nil || ac.Mode != auth.ModeAccounts || ac.TLS.Mode != auth.TLSProxy || len(ac.TLS.Trusted) != 1 {
		t.Fatalf("좁힌 설정을 못 읽었다: %+v %v", ac, err)
	}
	// 오타는 기본값으로 접지 않는다 - 좁혔다고 믿는 서버가 FD_TOKEN 을 어디서나 받는다.
	for _, bad := range []map[string]string{{"FD_AUTH": "acounts"}, {"FD_TLS": "on"}, {"FD_TLS_CERT": "/x.pem"}} {
		if _, err := readAuthConfig(envMap(bad), loopbackAddr); err == nil {
			t.Fatalf("%v 가 통과했다", bad)
		}
	}
}

func envMap(m map[string]string) func(string) (string, bool) {
	return func(k string) (string, bool) {
		v, ok := m[k]
		return v, ok
	}
}

// TestReadAuthConfigRefusesAWhitespaceOnlyToken 은 공백뿐인 FD_TOKEN 으로는 서버가 안 뜬다는 것이다(막음: 읽는 자리가 다듬어 빈 값으로
// 읽어, 토큰을 줬다고 믿는 서버가 transition 단계에서 공용 토큰 없이 - 무인증 관리자로 - 떴다). 칸이 없거나 빈 글은 「토큰 없음」의
// 명시라 받는다(compose 의 `${FD_TOKEN:-}`).
func TestReadAuthConfigRefusesAWhitespaceOnlyToken(t *testing.T) {
	for _, v := range []string{" ", "\t", "  \n", "\r\n"} {
		if _, err := readAuthConfig(envMap(map[string]string{"FD_TOKEN": v}), loopbackAddr); err == nil || !strings.Contains(err.Error(), "FD_TOKEN") {
			t.Errorf("공백뿐인 FD_TOKEN %q 로 기동 설정이 통과했다: %v", v, err)
		}
	}
	for _, m := range []map[string]string{nil, {"FD_TOKEN": ""}, {"FD_TOKEN": "shared"}, {"FD_TOKEN": " shared "}} {
		if _, err := readAuthConfig(envMap(m), loopbackAddr); err != nil {
			t.Errorf("%v 가 거절됐다: %v", m, err)
		}
	}
}

// loopbackAddr 는 토큰 없는 transition 서버가 뜰 수 있는 듣는 주소다(로컬 개발 · 시험의 자리).
const loopbackAddr = "127.0.0.1:7420"

// TestReadAuthConfigRefusesAnAnonymousServerOffLoopback 은 고침 3 의 1 이다(막음: README 빠른 시작 · fd setup 의 기동 안내처럼 fdc 를
// 안 거치는 길이 transition + 빈 FD_TOKEN 으로 모든 인터페이스에서 듣는 무인증 관리자 서버를 띄웠다). 뿌리는 서버의 기동 판정 한
// 자리다: 루프백 밖이면 거절하고 무엇을 줄지 말한다. 겹마다 따로 잰다 - 루프백 · 토큰 · accounts 가 저마다 통과의 근거다.
func TestReadAuthConfigRefusesAnAnonymousServerOffLoopback(t *testing.T) {
	for _, addr := range []string{":7420", "0.0.0.0:7420", "[::]:7420", "10.0.0.5:7420", "fd.example.internal:7420", "no-port"} {
		for _, vars := range []map[string]string{nil, {"FD_TOKEN": ""}, {"FD_AUTH": "transition"}, {"FD_AUTH": ""}} {
			_, err := readAuthConfig(envMap(vars), addr)
			if err == nil {
				t.Errorf("%s · %v: 루프백 밖 무토큰 transition 서버가 통과했다", addr, vars)
				continue
			}
			for _, want := range []string{"FD_TOKEN", "FD_AUTH=accounts", "127.0.0.1"} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("%s · %v: 거절이 %q 를 안 말한다: %v", addr, vars, want, err)
				}
			}
		}
	}
	// 겹 하나씩: 루프백에 묶었다 · 토큰을 줬다 · accounts 다 - 저마다 혼자서 통과시킨다.
	pass := []struct {
		addr string
		vars map[string]string
	}{
		{"127.0.0.1:7420", nil}, {"localhost:7420", nil}, {"[::1]:7420", nil}, {"127.0.0.1:0", map[string]string{"FD_TOKEN": ""}},
		{":7420", map[string]string{"FD_TOKEN": "shared"}},
		{"0.0.0.0:7420", map[string]string{"FD_TOKEN": " shared "}},
		{":7420", map[string]string{"FD_AUTH": "accounts"}},
	}
	for _, c := range pass {
		if _, err := readAuthConfig(envMap(c.vars), c.addr); err != nil {
			t.Errorf("%s · %v 가 거절됐다: %v", c.addr, c.vars, err)
		}
	}
}

// TestComposeServerWithItsTokenStillStarts 는 운영 컨테이너 쪽이다: compose 가 렌더하는 env(FD_ADDR :7420 · FD_AUTH 빈 값 ·
// FD_TLS 빈 값)에 FD_TOKEN 이 있으면 지금처럼 뜬다 - 이 판으로 갈아 끼워도 토큰을 쥔 배포는 안 선다. 비면 선다.
func TestComposeServerWithItsTokenStillStarts(t *testing.T) {
	rendered := map[string]string{"FD_ADDR": ":7420", "FD_AUTH": "", "FD_TLS": "", "FD_TLS_CERT": "", "FD_TLS_KEY": "",
		"FD_TRUSTED_PROXY": "", "FD_ALLOWED_HOSTS": "", "FD_TOKEN": "the-running-servers-shared-token"}
	addr := envOr(envMap(rendered), "FD_ADDR", ":7420")
	if ac, err := readAuthConfig(envMap(rendered), addr); err != nil || ac.Mode != auth.ModeTransition {
		t.Fatalf("토큰을 쥔 컨테이너 설정이 거절됐다: %+v %v", ac, err)
	}
	rendered["FD_TOKEN"] = ""
	if _, err := readAuthConfig(envMap(rendered), addr); err == nil {
		t.Fatal("토큰 없는 컨테이너 설정(모든 인터페이스 · transition)이 통과했다")
	}
}

// TestReadAuthConfigRefusesAnAnonymousLoopbackServerBehindAProxy 는 기동 판정이 **해석한 전송 정책**을 판정에 넘긴다는 것이다(막음:
// 루프백에 묶고 FD_TLS=proxy · FD_TRUSTED_PROXY 로 프록시 뒤에 둔 무토큰 transition 서버가 bind 주소만 보는 판정을 통과했다). 토큰 ·
// accounts 는 저마다 혼자서 통과시킨다. 거절 이유에 신뢰 프록시 목록 · 인증서 경로를 싣지 않는다.
func TestReadAuthConfigRefusesAnAnonymousLoopbackServerBehindAProxy(t *testing.T) {
	proxy := map[string]string{"FD_TLS": "proxy", "FD_TRUSTED_PROXY": "192.0.2.0/24"}
	files := map[string]string{"FD_TLS": "files", "FD_TLS_CERT": "/srv/c.pem", "FD_TLS_KEY": "/srv/k.pem"}
	with := func(base map[string]string, k, v string) map[string]string {
		m := map[string]string{k: v}
		for bk, bv := range base {
			m[bk] = bv
		}
		return m
	}
	for _, addr := range []string{"127.0.0.1:7420", "localhost:7420", "[::1]:7420"} {
		for name, vars := range map[string]map[string]string{"proxy": proxy, "files": files} {
			_, err := readAuthConfig(envMap(vars), addr)
			if err == nil {
				t.Errorf("%s · %s: 프록시 · TLS 뒤 무토큰 transition 서버가 통과했다", addr, name)
				continue
			}
			for _, leak := range []string{"192.0.2", "/srv/"} {
				if strings.Contains(err.Error(), leak) {
					t.Errorf("%s · %s: 거절이 설정 값 %q 를 싣는다: %v", addr, name, leak, err)
				}
			}
			for _, want := range []string{"FD_TOKEN", "FD_AUTH=accounts"} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("%s · %s: 거절이 %q 를 안 말한다: %v", addr, name, want, err)
				}
			}
			if _, err := readAuthConfig(envMap(with(vars, "FD_TOKEN", "shared")), addr); err != nil {
				t.Errorf("%s · %s + 토큰이 거절됐다: %v", addr, name, err)
			}
			if _, err := readAuthConfig(envMap(with(vars, "FD_AUTH", "accounts")), addr); err != nil {
				t.Errorf("%s · %s + accounts 가 거절됐다: %v", addr, name, err)
			}
		}
		// 평문 · 프록시 없음 루프백은 지금처럼 뜬다.
		if _, err := readAuthConfig(envMap(map[string]string{"FD_TLS": ""}), addr); err != nil {
			t.Errorf("%s · 평문 루프백이 거절됐다: %v", addr, err)
		}
	}
}
