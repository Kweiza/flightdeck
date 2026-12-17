package auth

import (
	"net/netip"
	"strings"
	"testing"
)

func TestParseTLSRefusesMismatchedCombinations(t *testing.T) {
	good := []struct {
		mode, cert, key, trusted string
		want                     TLSMode
	}{
		{"", "", "", "", TLSOff},
		{"off", "", "", "", TLSOff},
		{"files", "c.pem", "k.pem", "", TLSFiles},
		{"proxy", "", "", "10.0.0.0/8, 192.168.1.5", TLSProxy},
	}
	for _, c := range good {
		p, err := ParseTLS(TLSEnv{Mode: c.mode, Cert: c.cert, Key: c.key, TrustedProxy: c.trusted}, ModeAccounts)
		if err != nil || p.Mode != c.want {
			t.Errorf("ParseTLS(%q,%q,%q,%q) = %+v, %v", c.mode, c.cert, c.key, c.trusted, p, err)
		}
	}
	// "TLS 를 켰다"고 믿는 평문 서버를 안 만든다.
	bad := [][4]string{
		{"", "c.pem", "", ""},      // 인증서만 적고 FD_TLS 를 빠뜨렸다
		{"", "", "", "10.0.0.0/8"}, // 신뢰 프록시만
		{"files", "c.pem", "", ""}, // 키 없음
		{"files", "c.pem", "k.pem", "10.0.0.0/8"},
		{"proxy", "", "", ""}, // 신뢰 프록시 없음
		{"proxy", "c.pem", "", "10.0.0.0/8"},
		{"proxy", "", "", "not-a-cidr"},
		{"on", "", "", ""},
	}
	for _, c := range bad {
		if p, err := ParseTLS(TLSEnv{Mode: c[0], Cert: c[1], Key: c[2], TrustedProxy: c[3]}, ModeAccounts); err == nil {
			t.Errorf("ParseTLS(%q) 가 받았다: %+v", c, p)
		}
	}
	p, _ := ParseTLS(TLSEnv{Mode: "proxy", TrustedProxy: "192.168.1.5"}, ModeTransition)
	if len(p.Trusted) != 1 || p.Trusted[0] != netip.MustParsePrefix("192.168.1.5/32") {
		t.Errorf("주소 하나가 /32 가 아니다: %v", p.Trusted)
	}
}

// TestJudgeBindKeepsTransitionDeploymentUp 은 전환 길이다: 지금 배포(컨테이너 안 :7420 평문)가 transition 에서는 경고만 받고
// 뜬다. accounts 에서만 기동을 거절한다.
func TestJudgeBindKeepsTransitionDeploymentUp(t *testing.T) {
	off := TLSPolicy{Mode: TLSOff}
	for _, addr := range []string{":7420", "0.0.0.0:7420", "10.1.2.3:7420"} {
		if v := JudgeBind(addr, off, ModeTransition); v.Refuse || v.Warn == "" {
			t.Errorf("transition %s: 경고만 해야 한다: %+v", addr, v)
		}
		if v := JudgeBind(addr, off, ModeAccounts); !v.Refuse {
			t.Errorf("accounts %s: 루프백 밖 평문을 거절해야 한다: %+v", addr, v)
		}
	}
	for _, addr := range []string{"127.0.0.1:7420", "localhost:7420", "[::1]:7420"} {
		if v := JudgeBind(addr, off, ModeAccounts); v.Refuse || v.Warn != "" {
			t.Errorf("루프백 %s: %+v", addr, v)
		}
	}
	for _, p := range []TLSPolicy{{Mode: TLSFiles}, {Mode: TLSProxy}} {
		if v := JudgeBind(":7420", p, ModeAccounts); v.Refuse || v.Warn != "" {
			t.Errorf("%s: %+v", p.Mode, v)
		}
	}
	if v := JudgeBind("no-port", off, ModeTransition); !v.Refuse {
		t.Errorf("못 읽는 주소: %+v", v)
	}
}

func TestJudgeTransportOnlyRefusesInProxyMode(t *testing.T) {
	p := TLSPolicy{Mode: TLSProxy, Trusted: []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")}}
	https := []string{"https"}
	for _, ra := range []string{"10.2.3.4:5555", "127.0.0.1:1", "[::1]:1", "[::ffff:10.0.0.1]:1"} {
		if v := JudgeTransport(TransportRequest{RemoteAddr: ra, Header: xfpHeader(https)}, p); !v.OK {
			t.Errorf("%s: 받아야 한다: %+v", ra, v)
		}
	}
	for _, ra := range []string{"192.168.0.9:5555", "[2001:db8::1]:1", "garbage"} {
		// 신뢰 밖은 https 표지를 달아도 · 헬스체크여도 거절이다 - 표지는 프록시가 덮어쓴 것만 믿는다.
		for _, health := range []bool{false, true} {
			if v := JudgeTransport(TransportRequest{RemoteAddr: ra, Header: xfpHeader(https), HealthProbe: health}, p); v.OK || v.Reason == "" || v.Code != TransportPeerOutside && v.Code != TransportPeerUnreadable {
				t.Errorf("%s(헬스체크 %v): 거절해야 한다: %+v", ra, health, v)
			}
		}
	}
	for _, m := range []TLSMode{TLSOff, TLSFiles} {
		if v := JudgeTransport(TransportRequest{RemoteAddr: "192.168.0.9:5555"}, TLSPolicy{Mode: m}); !v.OK {
			t.Errorf("%s 는 전송 판정이 거절하지 않는다: %+v", m, v)
		}
	}
}

// TestJudgeTransportRequiresForwardedHTTPSFromTrustedProxy 는 신뢰 프록시가 평문으로 받아 넘긴 요청의 거절이다. 원격 주소만 보면
// 프록시의 http 리스너로 들어온 토큰(이미 평문으로 망을 건넜다)까지 받는다. 헬스체크 경로만 표지 없이 통한다.
func TestJudgeTransportRequiresForwardedHTTPSFromTrustedProxy(t *testing.T) {
	p := TLSPolicy{Mode: TLSProxy, Trusted: []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")}}
	for name, xfp := range map[string][]string{
		"없음":           nil,
		"빈 값":          {""},
		"http":         {"http"},
		"사슬의 한 구간이 평문": {"https, http"},
		"줄 둘 중 하나가 평문": {"https", "http"},
		"모르는 값":        {"wss"},
	} {
		for _, ra := range []string{"10.2.3.4:5555", "127.0.0.1:1"} {
			if v := JudgeTransport(TransportRequest{RemoteAddr: ra, Header: xfpHeader(xfp)}, p); v.OK || !strings.Contains(v.Reason, "X-Forwarded-Proto") || v.Code != TransportForwardedProto {
				t.Errorf("%s · %s: 거절해야 한다: %+v", name, ra, v)
			}
			if v := JudgeTransport(TransportRequest{RemoteAddr: ra, Header: xfpHeader(xfp), HealthProbe: true}, p); !v.OK {
				t.Errorf("%s · %s: 헬스체크는 표지 없이 통해야 한다: %+v", name, ra, v)
			}
		}
	}
	for name, xfp := range map[string][]string{"https": {"https"}, "대문자": {"HTTPS"}, "사슬 전부": {"https, https"}} {
		if v := JudgeTransport(TransportRequest{RemoteAddr: "10.2.3.4:5555", Header: xfpHeader(xfp)}, p); !v.OK {
			t.Errorf("%s: 받아야 한다: %+v", name, v)
		}
	}
}

// xfpHeader 는 X-Forwarded-Proto 줄들을 요청 머리로 만든다(nil 이면 그 머리가 없다).
func xfpHeader(lines []string) map[string][]string {
	if lines == nil {
		return nil
	}
	return map[string][]string{"X-Forwarded-Proto": lines}
}

func TestCookieSecure(t *testing.T) {
	off := TLSPolicy{Mode: TLSOff}
	cases := []struct {
		p       TLSPolicy
		connTLS bool
		xfp     string
		want    bool
	}{
		{off, false, "", false}, // 평문 루프백 - Secure 면 브라우저가 쿠키를 저장조차 안 한다
		{off, true, "", true},
		{off, false, "https", true},
		{off, false, "HTTPS, http", true},
		{off, false, "http, https", false},
		{TLSPolicy{Mode: TLSFiles}, false, "", true},
		{TLSPolicy{Mode: TLSProxy}, false, "http", true},
	}
	for _, c := range cases {
		if got := CookieSecure(c.p, c.connTLS, c.xfp); got != c.want {
			t.Errorf("CookieSecure(%s, %v, %q) = %v", c.p.Mode, c.connTLS, c.xfp, got)
		}
		// 화면 쓰기의 출처 대조가 맞댈 외부 스킴은 쿠키 굽기와 같은 판정이다 - 쿠키가 Secure 면 https 쪽에서만 실린다.
		want := map[bool]string{true: "https", false: "http"}[c.want]
		if got := ExternalScheme(c.p, c.connTLS, c.xfp); got != want {
			t.Errorf("ExternalScheme(%s, %v, %q) = %q, want %q", c.p.Mode, c.connTLS, c.xfp, got, want)
		}
	}
}

func TestServerTLSConfigReportsPathNotContent(t *testing.T) {
	if c, err := ServerTLSConfig(TLSPolicy{Mode: TLSOff}); c != nil || err != nil {
		t.Fatalf("off: %v %v", c, err)
	}
	_, err := ServerTLSConfig(TLSPolicy{Mode: TLSFiles, CertFile: t.TempDir() + "/none.pem", KeyFile: t.TempDir() + "/none.key"})
	if err == nil || !strings.Contains(err.Error(), "FD_TLS_CERT") {
		t.Fatalf("없는 인증서: %v", err)
	}
}

// TestProxyPeerTrustedIsTheTransportPredicate 는 신뢰 프록시 술어 하나(ProxyPeerTrusted - 루프백 또는 신뢰 CIDR, IPv4-mapped 는 푼 뒤)를
// 전송 관문(JudgeTransport)과 전달 주소 해석(ClientAddr)이 같이 쓰는지다. 갱신 사슬(fd deploy-diff)이 같은 함수로 「다음 서버가 받을
// 프록시 피어」를 잰다 - 술어가 갈리면 사슬은 지나고 서버는 거절한다. 주소마다 세 판정이 같은 답을 내야 한다.
func TestProxyPeerTrustedIsTheTransportPredicate(t *testing.T) {
	p := TLSPolicy{Mode: TLSProxy, Trusted: []netip.Prefix{netip.MustParsePrefix("192.0.2.1/32"), netip.MustParsePrefix("2001:db8::/64")}}
	for _, c := range []struct {
		addr string
		want bool
	}{
		{"192.0.2.1", true}, {"::ffff:192.0.2.1", true}, {"192.0.2.2", false}, {"127.0.0.1", true}, {"::1", true},
		{"2001:db8::7", true}, {"2001:db8:1::7", false}, {"198.51.100.1", false},
	} {
		a := netip.MustParseAddr(c.addr)
		if got := ProxyPeerTrusted(a, p.Trusted); got != c.want {
			t.Errorf("%s: ProxyPeerTrusted %v(기대 %v)", c.addr, got, c.want)
		}
		remote := netip.AddrPortFrom(a, 1).String()
		if v := JudgeTransport(TransportRequest{RemoteAddr: remote, Header: xfpHeader([]string{"https"})}, p); v.OK != c.want {
			t.Errorf("%s: 전송 관문이 술어와 다르다: %+v", c.addr, v)
		}
		if got, _ := ClientAddr(remote, []string{"203.0.113.9"}, p); (got.String() == "203.0.113.9") != c.want {
			t.Errorf("%s: 전달 주소 해석이 술어와 다르다: %v", c.addr, got)
		}
	}
}

// TestClientAddrTrustsForwardedOnlyBehindATrustedProxy 는 요청자 키의 주소다: 전달 머리(X-Forwarded-For)는 신뢰 프록시 설정(proxy)이
// 켜졌고 연결이 신뢰 프록시 · 루프백에서 왔을 때만 읽는다(막음: 프록시 뒤에서는 모두 한 주소로 묶이고, 프록시 밖에서는 머리를 적어 키를
// 바꿨다). 사슬은 오른쪽부터 읽어 신뢰 프록시가 아닌 첫 주소다 - 왼쪽 끝(클라이언트가 적은 값)을 고르지 않는다.
func TestClientAddrTrustsForwardedOnlyBehindATrustedProxy(t *testing.T) {
	proxy := TLSPolicy{Mode: TLSProxy, Trusted: []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")}}
	cases := []struct {
		name, remote string
		xff          []string
		p            TLSPolicy
		want         string
	}{
		{"평문 - 머리를 안 읽는다", "192.0.2.7:1", []string{"203.0.113.9"}, TLSPolicy{}, "192.0.2.7"},
		{"proxy 인데 신뢰 밖 연결 - 머리를 안 읽는다", "192.0.2.7:1", []string{"203.0.113.9"}, proxy, "192.0.2.7"},
		{"신뢰 프록시 - 전달 주소", "10.1.2.3:1", []string{"203.0.113.9"}, proxy, "203.0.113.9"},
		{"루프백 프록시 - 전달 주소", "127.0.0.1:1", []string{"203.0.113.9"}, proxy, "203.0.113.9"},
		{"왼쪽 끝은 클라이언트가 적은 값 - 오른쪽부터", "10.1.2.3:1", []string{"198.51.100.1, 203.0.113.9"}, proxy, "203.0.113.9"},
		{"사슬 안의 신뢰 프록시는 건너뛴다", "10.1.2.3:1", []string{"203.0.113.9", "10.4.4.4"}, proxy, "203.0.113.9"},
		{"깨진 사슬은 연결 주소", "10.1.2.3:1", []string{"203.0.113.9, not-an-ip"}, proxy, "10.1.2.3"},
		{"머리 없음은 연결 주소", "10.1.2.3:1", nil, proxy, "10.1.2.3"},
	}
	for _, c := range cases {
		a, ok := ClientAddr(c.remote, c.xff, c.p)
		if !ok || a.String() != c.want {
			t.Errorf("%s: %v %v (%s 이어야 한다)", c.name, a, ok, c.want)
		}
	}
}

// TestRequesterKeyGroupsIPv6By64 는 IPv6 가 /64 로 묶인다는 것이다(막음: 주소를 바꿔 가며 요청자 한도를 피했다).
func TestRequesterKeyGroupsIPv6By64(t *testing.T) {
	k := func(s string) string { return RequesterKey(netip.MustParseAddr(s), true) }
	if k("2001:db8:1:2::1") != k("2001:db8:1:2:ffff::9") || k("2001:db8:1:2::1") != "2001:db8:1:2::/64" {
		t.Fatalf("같은 /64 가 다른 키다: %s %s", k("2001:db8:1:2::1"), k("2001:db8:1:2:ffff::9"))
	}
	if k("2001:db8:1:2::1") == k("2001:db8:1:3::1") {
		t.Fatal("다른 /64 가 같은 키다")
	}
	if k("192.0.2.7") != "192.0.2.7" || k("::ffff:192.0.2.7") != "192.0.2.7" || k("192.0.2.7") == k("192.0.2.8") {
		t.Fatalf("IPv4 키 %s %s", k("192.0.2.7"), k("::ffff:192.0.2.7"))
	}
	if RequesterKey(netip.Addr{}, false) != "unknown" {
		t.Fatal("못 읽은 주소의 키")
	}
}

// TestRequesterNetGroupsIPv6By48AndIPv4By24 는 몫의 망 상한 축이 IPv6 /48 · IPv4 /24 로 묶이고, 요청자 키(IPv6 /64 · IPv4 주소)는 그
// 안에서 갈린다는 것이다(막음: IPv4 주소마다 몫이면 싼 주소 여럿이 몫 전체를 채웠다 · /64 마다 몫이면 회선 하나가 /64 수백 개로 채웠다).
func TestRequesterNetGroupsIPv6By48AndIPv4By24(t *testing.T) {
	n := func(s string) string { return RequesterNet(netip.MustParseAddr(s), true) }
	k := func(s string) string { return RequesterKey(netip.MustParseAddr(s), true) }
	if n("2001:db8:1:2::1") != n("2001:db8:1:ff00::9") || n("2001:db8:1:2::1") != "2001:db8:1::/48" {
		t.Fatalf("같은 /48 이 다른 망이다: %s %s", n("2001:db8:1:2::1"), n("2001:db8:1:ff00::9"))
	}
	if n("2001:db8:1::1") == n("2001:db8:2::1") {
		t.Fatal("다른 /48 이 같은 망이다")
	}
	if n("192.0.2.7") != "192.0.2.0/24" || n("::ffff:192.0.2.7") != "192.0.2.0/24" || n("192.0.2.200") != n("192.0.2.7") {
		t.Fatalf("IPv4 망 %s %s %s - 같은 /24 가 한 망이어야 한다", n("192.0.2.7"), n("::ffff:192.0.2.7"), n("192.0.2.200"))
	}
	if n("192.0.2.7") == n("192.0.3.7") {
		t.Fatal("다른 /24 가 같은 망이다")
	}
	if k("192.0.2.7") == k("192.0.2.8") || k("2001:db8:1:2::1") == k("2001:db8:1:3::1") {
		t.Fatal("같은 망 안의 요청자 키가 갈리지 않는다 - 이웃이 남의 몫을 쓴다")
	}
	if RequesterNet(netip.Addr{}, false) != "unknown" {
		t.Fatal("못 읽은 주소의 망")
	}
}

// TestJudgeAnonymousExposureOnlyAllowsPlainLoopbackWithoutProxy 는 무인증 transition 서버가 뜨는 자리를 잠근다: 루프백 bind ·
// FD_TLS off · 신뢰 프록시 없음 셋이 다 맞을 때만이다(막음: 루프백에 묶고 리버스 프록시 · tailscale serve 가 밖으로 내보내는 배치가
// bind 주소만 보는 판정을 통과해 무인증 관리자 서버가 밖에 열렸다). 표는 bind × TLS × 신뢰 프록시 × 토큰 × 단계 전부이고, 통과의
// 근거(토큰 · accounts)와 거절의 겹(bind · proxy 모드 · 신뢰 목록 · files)을 하나씩 따로 잰다.
func TestJudgeAnonymousExposureOnlyAllowsPlainLoopbackWithoutProxy(t *testing.T) {
	cidr := netip.MustParsePrefix("192.0.2.0/24")
	trusted := []netip.Prefix{cidr}
	policies := []struct {
		name  string
		p     TLSPolicy
		plain bool // off 이고 신뢰 프록시가 없다
	}{
		{"off", TLSPolicy{Mode: TLSOff}, true},
		{"off+신뢰", TLSPolicy{Mode: TLSOff, Trusted: trusted}, false}, // ParseTLS 는 안 만들지만 판정은 겹마다 따로 본다
		{"proxy", TLSPolicy{Mode: TLSProxy}, false},                  // 신뢰 목록 없이도 proxy 모드 하나로 거절
		{"proxy+신뢰", TLSPolicy{Mode: TLSProxy, Trusted: trusted}, false},
		{"files", TLSPolicy{Mode: TLSFiles, CertFile: "/c.pem", KeyFile: "/k.pem"}, false},
		{"모르는 모드", TLSPolicy{Mode: TLSMode("bogus")}, false},
	}
	binds := []struct {
		addr     string
		loopback bool
	}{
		{"127.0.0.1:7420", true}, {"localhost:7420", true}, {"[::1]:7420", true},
		{":7420", false}, {"0.0.0.0:7420", false}, {"[::]:7420", false}, {"10.0.0.5:7420", false}, {"no-port", false},
	}
	for _, b := range binds {
		for _, pc := range policies {
			for _, m := range []Mode{ModeTransition, ModeAccounts} {
				for _, tok := range []bool{false, true} {
					refuse, why := JudgeAnonymousExposure(b.addr, pc.p, m, tok)
					want := m == ModeTransition && !tok && !(b.loopback && pc.plain)
					if refuse != want {
						t.Errorf("%s · %s · %s · token=%v: refuse=%v, 기대 %v (%s)", b.addr, pc.name, m, tok, refuse, want, why)
						continue
					}
					if !refuse {
						if why != "" {
							t.Errorf("%s · %s: 통과에 이유가 붙었다: %q", b.addr, pc.name, why)
						}
						continue
					}
					for _, need := range []string{"FD_TOKEN", "FD_AUTH=accounts"} {
						if !strings.Contains(why, need) {
							t.Errorf("%s · %s: 거절이 %q 를 안 말한다: %s", b.addr, pc.name, need, why)
						}
					}
					if strings.Contains(why, "192.0.2") || strings.Contains(why, "/c.pem") || strings.Contains(why, "/k.pem") {
						t.Errorf("%s · %s: 거절 이유에 설정 값이 실렸다: %s", b.addr, pc.name, why)
					}
					// 루프백 거절은 왜 막는지를 그 배치로 말한다 - 프록시 뒤면 프록시를, files 면 그 모드를.
					if b.loopback && (pc.p.Mode == TLSProxy || len(pc.p.Trusted) > 0) && !strings.Contains(why, "신뢰 프록시") {
						t.Errorf("%s · %s: 프록시 뒤 거절이 프록시를 안 말한다: %s", b.addr, pc.name, why)
					}
					if b.loopback && pc.p.Mode == TLSFiles && !strings.Contains(why, "FD_TLS=files") {
						t.Errorf("%s · %s: files 거절이 그 모드를 안 말한다: %s", b.addr, pc.name, why)
					}
					if b.loopback && strings.Contains(why, "루프백 밖") {
						t.Errorf("%s · %s: 루프백 bind 를 루프백 밖이라 한다: %s", b.addr, pc.name, why)
					}
				}
			}
		}
	}
}
