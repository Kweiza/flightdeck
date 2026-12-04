package auth

import (
	"net/netip"
	"slices"
	"strings"
	"testing"
)

// plain 은 시험의 plaintext-private 정책이다(적어 둔 이름 하나).
var plain = TLSPolicy{Mode: TLSPlainPrivate, Hosts: []string{"nas.local"}}

// TestPlaintextPeerAllowedBoundaries 는 허용 범위의 경계다: 대역마다 안쪽 끝 둘과 바깥 바로 옆 둘을 잰다. 사상 주소는 푼 뒤에, 영역은 뗀
// 뒤에 잰다. 못 읽은 주소 · 모든 인터페이스 · NAT64 · 6to4 · IPv4-compatible 은 범위에 없다.
func TestPlaintextPeerAllowedBoundaries(t *testing.T) {
	cases := map[string]bool{
		// RFC1918
		"9.255.255.255": false, "10.0.0.0": true, "10.255.255.255": true, "11.0.0.0": false,
		"172.15.255.255": false, "172.16.0.0": true, "172.31.255.255": true, "172.32.0.0": false,
		"192.167.255.255": false, "192.168.0.0": true, "192.168.255.255": true, "192.169.0.0": false,
		// 공유 주소 공간(tailnet)
		"100.63.255.255": false, "100.64.0.0": true, "100.127.255.255": true, "100.128.0.0": false,
		// 링크 로컬
		"169.253.255.255": false, "169.254.0.0": true, "169.254.255.255": true, "169.255.0.0": false,
		"fe7f:ffff:ffff:ffff:ffff:ffff:ffff:ffff": false, "fe80::": true, "febf:ffff:ffff:ffff:ffff:ffff:ffff:ffff": true, "fec0::": false,
		// 루프백
		"126.255.255.255": false, "127.0.0.0": true, "127.255.255.255": true, "128.0.0.0": false,
		"::1": true, "::2": false, "::": false,
		// ULA
		"fbff:ffff:ffff:ffff:ffff:ffff:ffff:ffff": false, "fc00::": true, "fdff:ffff:ffff:ffff:ffff:ffff:ffff:ffff": true, "fe00::": false,
		// 사상 · 영역
		"::ffff:10.0.0.1": true, "::ffff:127.0.0.1": true, "::ffff:8.8.8.8": false, "::ffff:100.128.0.1": false,
		"fe80::1%eth0": true, "fd00::1%eth0": true, "2001:db8::1%eth0": false,
		// 범위 밖 꼴들
		"0.0.0.0": false, "255.255.255.255": false, "8.8.8.8": false, "203.0.113.9": false, "224.0.0.1": false,
		"2001:db8::1": false, "64:ff9b::a00:1": false, "2002:c0a8:101::": false, "::a00:1": false, "ff02::1": false,
	}
	for s, want := range cases {
		if got := PlaintextPeerAllowed(netip.MustParseAddr(s)); got != want {
			t.Errorf("PlaintextPeerAllowed(%s) = %v, 기대 %v", s, got, want)
		}
	}
	if PlaintextPeerAllowed(netip.Addr{}) {
		t.Error("못 읽은 주소(영값)를 받았다")
	}
}

// TestPlaintextPrivateRangesIsExactlyTheDecidedTable 은 범위 표가 정한 아홉 개 그대로인가다 - 경계표가 안 짚는 대역(예: 0.0.0.0/0)이
// 끼면 여기서 빨갛다.
func TestPlaintextPrivateRangesIsExactlyTheDecidedTable(t *testing.T) {
	want := []string{"127.0.0.0/8", "::1/128", "10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16", "169.254.0.0/16", "fe80::/10",
		"100.64.0.0/10", "fc00::/7"}
	var got []string
	for _, p := range PlaintextPrivateRanges() {
		got = append(got, p.String())
	}
	if !slices.Equal(got, want) {
		t.Fatalf("범위 표 %v, 기대 %v", got, want)
	}
	// 돌려준 표는 사본이다 - 부르는 쪽이 고쳐도 판정 표는 그대로다(1/4 m7).
	PlaintextPrivateRanges()[0] = netip.MustParsePrefix("0.0.0.0/0")
	if PlaintextPeerAllowed(netip.MustParseAddr("8.8.8.8")) || PlaintextPrivateRanges()[0].String() != want[0] {
		t.Fatal("돌려준 범위 표를 고치자 판정 표가 바뀌었다")
	}
	codes := TransportCodes()
	first := codes[0]
	codes[0] = "changed"
	if TransportCodes()[0] != first {
		t.Fatal("돌려준 이유 코드 표를 고치자 원래 표가 바뀌었다")
	}
}

// TestParseTLSPlaintextPrivate 는 새 값의 켜짐이다: 정확한 글자 하나 · accounts 에서만 켜지고, 짝 변수(인증서 · 키 · 신뢰 프록시)와 함께면
// 기동 오류다. 전환 단계(빈 FD_AUTH 포함)와 함께면 그 줄을 지우라고 말하며 선다. FD_ALLOWED_HOSTS 는 이 모드에서만 쓴다.
func TestParseTLSPlaintextPrivate(t *testing.T) {
	p, err := ParseTLS(TLSEnv{Mode: " plaintext-private ", AllowedHosts: "NAS.Local., fd-box"}, ModeAccounts)
	if err != nil || p.Mode != TLSPlainPrivate || !slices.Equal(p.Hosts, []string{"nas.local", "fd-box"}) {
		t.Fatalf("새 값 + accounts: %+v %v", p, err)
	}
	if p, err := ParseTLS(TLSEnv{Mode: "plaintext-private", AllowedHosts: "  "}, ModeAccounts); err != nil || len(p.Hosts) != 0 {
		t.Fatalf("공백뿐인 FD_ALLOWED_HOSTS 는 이름 없음이다: %+v %v", p, err)
	}
	_, err = ParseTLS(TLSEnv{Mode: "plaintext-private"}, ModeTransition)
	if err == nil {
		t.Fatal("새 값 + transition 이 통과했다")
	}
	// 줄을 지우라고만 하면 판정 없는 평문(off + transition)으로 이끈다 - 지우기 전에 루프백에 묶거나 TLS 로 바꾸라는 것과, 줄만 지우면
	// 피어 · Host 판정이 없어진다는 것을 함께 말한다.
	for _, need := range []string{"FD_AUTH=accounts", "FD_TLS=plaintext-private 줄", "지우기 전에", "FD_PUBLISH_ADDR=127.0.0.1:7420",
		"--addr 127.0.0.1:7420", "FD_TLS=files · proxy", "피어 · Host 판정 없이"} {
		if !strings.Contains(err.Error(), need) {
			t.Errorf("transition 거절이 %q 를 안 말한다: %v", need, err)
		}
	}
	for name, e := range map[string]TLSEnv{
		"인증서":    {Mode: "plaintext-private", Cert: "c.pem"},
		"키":      {Mode: "plaintext-private", Key: "k.pem"},
		"신뢰 프록시": {Mode: "plaintext-private", TrustedProxy: "10.0.0.0/8"},
	} {
		if p, err := ParseTLS(e, ModeAccounts); err == nil {
			t.Errorf("새 값 + %s 가 통과했다: %+v", name, p)
		}
	}
	// 켜는 글자는 하나다 - 대소문자 변형 · 불리언 꼴 · 비슷한 낱말은 모르는 값(기동 오류)이다.
	for _, m := range []string{"Plaintext-Private", "PLAINTEXT-PRIVATE", "plaintext", "plaintext_private", "insecure", "insecure-lan", "1", "true", "yes"} {
		if p, err := ParseTLS(TLSEnv{Mode: m}, ModeAccounts); err == nil {
			t.Errorf("FD_TLS=%q 가 켜졌다: %+v", m, p)
		}
	}
	// FD_ALLOWED_HOSTS 는 다른 모드에서 기동 오류다 - 그 모드를 지켜 준다고 믿게 하지 않는다.
	for _, e := range []TLSEnv{
		{Mode: "", AllowedHosts: "nas.local"},
		{Mode: "off", AllowedHosts: "nas.local"},
		{Mode: "files", Cert: "c.pem", Key: "k.pem", AllowedHosts: "nas.local"},
		{Mode: "proxy", TrustedProxy: "10.0.0.0/8", AllowedHosts: "nas.local"},
	} {
		if p, err := ParseTLS(e, ModeAccounts); err == nil || !strings.Contains(err.Error(), "FD_ALLOWED_HOSTS") {
			t.Errorf("%+v: FD_ALLOWED_HOSTS 를 받았다: %+v %v", e, p, err)
		}
	}
}

// TestParseTLSOldModesUnchangedByAuthMode 는 옛 세 모드가 인증 단계와 무관하게 지금처럼 읽힌다는 것이다(새 인자가 옛 판정을 바꾸지 않는다).
func TestParseTLSOldModesUnchangedByAuthMode(t *testing.T) {
	for _, m := range []Mode{ModeTransition, ModeAccounts} {
		for _, c := range []struct {
			e    TLSEnv
			want TLSMode
		}{
			{TLSEnv{}, TLSOff}, {TLSEnv{Mode: "off"}, TLSOff},
			{TLSEnv{Mode: "files", Cert: "c", Key: "k"}, TLSFiles},
			{TLSEnv{Mode: "proxy", TrustedProxy: "10.0.0.0/8"}, TLSProxy},
		} {
			if p, err := ParseTLS(c.e, m); err != nil || p.Mode != c.want || len(p.Hosts) != 0 {
				t.Errorf("%s · %+v: %+v %v", m, c.e, p, err)
			}
		}
	}
}

// TestParseAllowedHostsGrammar 는 적어 둘 수 있는 이름의 꼴이다. IP · 포트 · 숫자 꼴 이름을 받으면 Host 판정이 그 표기를 이름으로 받아 준다.
func TestParseAllowedHostsGrammar(t *testing.T) {
	good := map[string][]string{
		"nas.local":               {"nas.local"},
		"NAS.LOCAL.":              {"nas.local"},
		"a,b c\tdocker_svc":       {"a", "b", "c", "docker_svc"},
		"x-1.example":             {"x-1.example"},
		strings.Repeat("a", 63):   {strings.Repeat("a", 63)},
		"host1.lan, , ,host2.lan": {"host1.lan", "host2.lan"},
	}
	for in, want := range good {
		if got, err := ParseAllowedHosts(in); err != nil || !slices.Equal(got, want) {
			t.Errorf("ParseAllowedHosts(%q) = %v %v, 기대 %v", in, got, err, want)
		}
	}
	for _, bad := range []string{
		"192.168.1.10", "8.8.8.8", "[fd00::1]", "fd00::1", "nas.local:7420", "[nas]",
		"0x7f.1", "2130706433", "127.1", "nas.123", "nas.0xab",
		"-nas.local", "nas-.local", "nas..local", ".", "na$.local", "nás.local", "*.local",
		strings.Repeat("a", 64) + ".local", strings.Repeat("abcdefghi.", 26) + "x",
	} {
		if got, err := ParseAllowedHosts(bad); err == nil {
			t.Errorf("ParseAllowedHosts(%q) 가 받았다: %v", bad, got)
		} else if strings.Contains(err.Error(), strings.Repeat("abcdefghi.", 10)) {
			t.Errorf("오류가 긴 입력을 자르지 않았다: %v", err)
		}
	}
	// IP 를 적은 사람에게는 꼴 오류가 아니라 「IP 는 안 적는다(사설은 그냥 받는다)」를 말한다 - 숫자 끝 마디 · 대괄호 거절이 먼저 잡으면 왜 안
	// 되는지 모른다.
	for _, ip := range []string{"192.168.1.10", "8.8.8.8", "[fd00::1]", "fd00::1"} {
		if _, err := ParseAllowedHosts(ip); err == nil || !strings.Contains(err.Error(), "IP 는 적지 않는다") {
			t.Errorf("ParseAllowedHosts(%q) 가 IP 라고 말하지 않는다: %v", ip, err)
		}
	}
}

// TestJudgeHost 는 Host 판정이다: 허용 범위 리터럴(포트 · 대괄호 · 영역) · localhost · 적어 둔 이름(대소문자 · 끝 점 · 포트 무관)만 받는다.
func TestJudgeHost(t *testing.T) {
	for _, h := range []string{
		"192.168.1.10", "192.168.1.10:7420", "10.0.0.1:80", "100.64.0.1:7420", "127.0.0.1:7420",
		"[fd00::1]:7420", "[fd00::1]", "[::1]:7420", "[fe80::1%25eth0]:7420", "[::ffff:192.168.1.10]:7420",
		"localhost", "LOCALHOST:7420", "localhost.:7420",
		"nas.local", "NAS.Local:7420", "nas.local.", "nas.local.:7420",
	} {
		if !JudgeHost(h, plain) {
			t.Errorf("JudgeHost(%q) 가 거절했다", h)
		}
	}
	for _, h := range []string{
		"", ":7420", "8.8.8.8", "8.8.8.8:7420", "[2001:db8::1]:7420", "[::ffff:8.8.8.8]",
		"example.com", "evil.example:7420", "nas.local.evil", "sub.nas.local", "localhost.evil",
		"fd00::1", "fd00::1:7420", // 대괄호 없는 IPv6
		"0x7f.1", "127.1", "2130706433", "010.0.0.1", "0177.0.0.1:7420",
		"[nas.local]", "[nas.local]:7420", "[localhost]", "0.0.0.0:7420", "[::]:7420",
	} {
		if JudgeHost(h, plain) {
			t.Errorf("JudgeHost(%q) 가 받았다", h)
		}
	}
	// 적어 둔 이름이 없으면 이름은 localhost 하나다.
	if JudgeHost("nas.local", TLSPolicy{Mode: TLSPlainPrivate}) {
		t.Error("적지 않은 이름을 받았다")
	}
}

// TestJudgeBindPlaintextPrivate 는 새 값의 bind 판정이다: 허용 범위 밖 IP 리터럴만 거절하고, 모든 인터페이스 · 사설 · 루프백 · 이름은
// 경고와 함께 받는다(경고는 평문이 무엇을 싣는지 말한다). 단계는 이미 ParseTLS 가 accounts 로 좁혔다.
func TestJudgeBindPlaintextPrivate(t *testing.T) {
	for _, addr := range []string{":7420", "0.0.0.0:7420", "[::]:7420", "[::ffff:0.0.0.0]:7420", "192.168.1.10:7420", "10.1.2.3:7420",
		"127.0.0.1:7420", "[::1]:7420", "[fe80::1%eth0]:7420", "[fd00::1]:7420", "100.64.0.1:7420", "localhost:7420", "nas.local:7420"} {
		v := JudgeBind(addr, plain, ModeAccounts)
		if v.Refuse || v.Warn != PlaintextWarning {
			t.Errorf("%s: 경고와 함께 받아야 한다: %+v", addr, v)
		}
	}
	for _, addr := range []string{"8.8.8.8:7420", "203.0.113.9:7420", "[2001:db8::1]:7420", "[::ffff:8.8.8.8]:7420", "192.0.2.1:7420"} {
		v := JudgeBind(addr, plain, ModeAccounts)
		if !v.Refuse || !strings.Contains(v.Reason, "사설 주소에서만") {
			t.Errorf("%s: 허용 범위 밖 리터럴을 거절해야 한다: %+v", addr, v)
		}
	}
	for _, w := range []string{"평문", "기기 토큰", "암호", "막지 못한다", "FD_ALLOWED_HOSTS"} {
		if !strings.Contains(PlaintextWarning, w) {
			t.Errorf("기동 경고가 %q 를 안 말한다", w)
		}
	}
	// off 의 accounts 거절은 새 값을 알린다(못 찾으면 사람들은 전환 단계에 남는다).
	if v := JudgeBind(":7420", TLSPolicy{Mode: TLSOff}, ModeAccounts); !v.Refuse || !strings.Contains(v.Reason, "FD_TLS=plaintext-private") {
		t.Errorf("off · accounts 거절이 새 값을 안 알린다: %+v", v)
	}
	if v := JudgeBind(":7420", TLSPolicy{Mode: TLSOff}, ModeTransition); strings.Contains(v.Warn, "plaintext-private") {
		t.Errorf("transition 경고가 accounts 전용 값을 권한다: %+v", v)
	}
}

// TestJudgeTransportPlaintextPrivate 는 연결마다의 세 판정과 그 순서다(피어 → 전달 머리 → Host). 앞에서 걸리면 그 코드이고, 헬스체크
// 예외가 없다. 피어 거절은 못 읽음 · 범위 밖이 같은 문장이고 모드 · 범위 · 주소를 말하지 않는다.
func TestJudgeTransportPlaintextPrivate(t *testing.T) {
	good := TransportRequest{RemoteAddr: "192.168.1.20:5555", Host: "192.168.1.10:7420"}
	if v := JudgeTransport(good, plain); !v.OK {
		t.Fatalf("사설 피어 + 사설 Host 를 거절했다: %+v", v)
	}
	with := func(f func(*TransportRequest)) TransportRequest {
		r := good
		r.Header = map[string][]string{}
		f(&r)
		return r
	}
	for _, ra := range []string{"127.0.0.1:1", "[::1]:1", "[fe80::1%eth0]:1", "[::ffff:10.0.0.1]:1", "100.64.0.1:1", "[fd00::5]:1"} {
		if v := JudgeTransport(with(func(r *TransportRequest) { r.RemoteAddr = ra }), plain); !v.OK {
			t.Errorf("피어 %s 를 거절했다: %+v", ra, v)
		}
	}
	for ra, code := range map[string]string{
		"8.8.8.8:1": TransportPeerOutside, "[2001:db8::1]:1": TransportPeerOutside, "[::ffff:8.8.8.8]:1": TransportPeerOutside,
		"[64:ff9b::a00:1]:1": TransportPeerOutside, "0.0.0.0:1": TransportPeerOutside, "garbage": TransportPeerUnreadable, "": TransportPeerUnreadable,
	} {
		for _, health := range []bool{false, true} {
			v := JudgeTransport(with(func(r *TransportRequest) { r.RemoteAddr = ra; r.HealthProbe = health }), plain)
			if v.OK || v.Code != code || v.Reason != plaintextPeerRefusal {
				t.Errorf("피어 %q(헬스체크 %v): %+v, 기대 %s", ra, health, v, code)
			}
			for _, leak := range []string{"plaintext", "FD_TLS", "192.168", "10.0.0.0", "100.64", ra} {
				if leak != "" && (strings.Contains(v.Reason, leak) || strings.Contains(v.Guidance, leak)) {
					t.Errorf("피어 거절이 %q 를 말한다: %+v", leak, v)
				}
			}
		}
	}
	for _, name := range []string{"X-Forwarded-For", "x-forwarded-for", "X-FORWARDED-PROTO", "X-Forwarded-Host", "Forwarded", "forwarded",
		"X-Real-IP", "x-real-ip", "Tailscale-User-Login", "tailscale-user-name", "Via", "via", "X-Client-IP", "True-Client-IP", "CF-Connecting-IP",
		"Fastly-Client-IP", "X-Cluster-Client-IP", "X-Original-Forwarded-For", "X-Original-Host", "X-Host"} {
		for _, health := range []bool{false, true} {
			v := JudgeTransport(with(func(r *TransportRequest) { r.Header[name] = []string{"https"}; r.HealthProbe = health }), plain)
			if v.OK || v.Code != TransportRelayHeader {
				t.Errorf("전달 머리 %s(헬스체크 %v): %+v", name, health, v)
			}
		}
	}
	for _, h := range []string{"", "8.8.8.8:7420", "evil.example", "rebind.attacker.example:7420", "0x7f.1:7420", "fd00::1"} {
		for _, health := range []bool{false, true} {
			v := JudgeTransport(with(func(r *TransportRequest) { r.Host = h; r.HealthProbe = health }), plain)
			if v.OK || v.Code != TransportHost || !strings.Contains(v.Guidance, "FD_ALLOWED_HOSTS") || (h != "" && strings.Contains(v.Reason+v.Guidance, h)) {
				t.Errorf("Host %q(헬스체크 %v): %+v", h, health, v)
			}
		}
	}
	// 순서: 범위 밖 피어는 전달 머리 · 나쁜 Host 가 함께 와도 피어 코드다. 사설 피어의 전달 머리는 나쁜 Host 보다 먼저다.
	all := with(func(r *TransportRequest) {
		r.RemoteAddr = "8.8.8.8:1"
		r.Header["X-Forwarded-For"] = []string{"10.0.0.1"}
		r.Host = "evil.example"
	})
	if v := JudgeTransport(all, plain); v.Code != TransportPeerOutside {
		t.Errorf("순서: %+v", v)
	}
	all.RemoteAddr = "10.0.0.9:1"
	if v := JudgeTransport(all, plain); v.Code != TransportRelayHeader {
		t.Errorf("순서: %+v", v)
	}
}

// TestJudgeTransportOldModesIgnoreHostAndRelay 는 옛 모드가 Host · 전달 머리를 새로 보지 않는다는 것이다: off · files 는 언제나 통과,
// proxy 는 나쁜 Host 와 전달 머리가 있어도 지금 판정(신뢰 프록시 + https 표지) 그대로다.
func TestJudgeTransportOldModesIgnoreHostAndRelay(t *testing.T) {
	odd := TransportRequest{RemoteAddr: "203.0.113.9:1", Host: "evil.example",
		Header: map[string][]string{"X-Forwarded-For": {"198.51.100.1"}, "Forwarded": {"for=x"}}}
	for _, m := range []TLSMode{TLSOff, TLSFiles} {
		if v := JudgeTransport(odd, TLSPolicy{Mode: m}); !v.OK || v.Code != "" {
			t.Errorf("%s 가 거절했다: %+v", m, v)
		}
	}
	proxy := TLSPolicy{Mode: TLSProxy, Trusted: []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")}}
	viaProxy := odd
	viaProxy.RemoteAddr = "10.1.1.1:1"
	viaProxy.Header = map[string][]string{"X-Forwarded-For": {"198.51.100.1"}, "X-Forwarded-Proto": {"https"}}
	if v := JudgeTransport(viaProxy, proxy); !v.OK {
		t.Errorf("proxy 가 Host · 전달 머리로 거절했다: %+v", v)
	}
	if v := JudgeTransport(odd, proxy); v.OK || v.Code != TransportPeerOutside || v.Guidance != proxyGuidance {
		t.Errorf("proxy 의 신뢰 밖 거절: %+v", v)
	}
	// 손으로 만든 지도의 소문자 이름도 정규형과 같게 읽는다.
	lower := viaProxy
	lower.Header = map[string][]string{"x-forwarded-proto": {"https"}}
	if v := JudgeTransport(lower, proxy); !v.OK {
		t.Errorf("소문자 x-forwarded-proto 를 못 읽었다: %+v", v)
	}
	lower.Header = map[string][]string{"x-forwarded-proto": {"https"}, "X-Forwarded-Proto": {"http"}}
	if v := JudgeTransport(lower, proxy); v.OK || v.Code != TransportForwardedProto {
		t.Errorf("두 키로 흩어진 표지 중 평문을 놓쳤다: %+v", v)
	}
}

// TestCookieSecurePlaintextNeverTakesTheTLSBranch 는 새 값이 files · proxy 갈래(언제나 Secure)로도, off 의 「TLS 뒤라고 말하면 Secure」
// 갈래로도 안 들어간다는 것이다 - 쿠키는 Secure 없이 굽고 출처 스킴은 http 다. 전달 머리로 https 를 지어 내도 같다.
func TestCookieSecurePlaintextNeverTakesTheTLSBranch(t *testing.T) {
	for _, connTLS := range []bool{false, true} {
		for _, xfp := range []string{"", "https", "HTTPS, http", "http"} {
			if CookieSecure(plain, connTLS, xfp) {
				t.Errorf("CookieSecure(plaintext-private, %v, %q) 가 참이다", connTLS, xfp)
			}
			if s := ExternalScheme(plain, connTLS, xfp); s != "http" {
				t.Errorf("ExternalScheme(plaintext-private, %v, %q) = %q", connTLS, xfp, s)
			}
		}
	}
	if c, err := ServerTLSConfig(plain); c != nil || err != nil {
		t.Fatalf("새 값이 TLS 소켓을 만든다: %v %v", c, err)
	}
	// 요청자 키 · 무인증 노출도 전달 머리를 안 읽는다(proxy 만 읽는다).
	if a, ok := ClientAddr("10.0.0.5:1", []string{"203.0.113.9"}, plain); !ok || a.String() != "10.0.0.5" {
		t.Errorf("ClientAddr 가 전달 주소를 골랐다: %v", a)
	}
	if refuse, why := JudgeAnonymousExposure("127.0.0.1:7420", plain, ModeTransition, false); !refuse || why == "" {
		t.Errorf("새 값의 무토큰 transition 이 무인증 노출 판정을 지났다(ParseTLS 가 막지만 판정은 겹마다): %v %q", refuse, why)
	}
}

// TestPlaintextOnScreens 는 화면 평문 알림의 판정이다: plaintext-private 만 참이고(허용 이름 유무와 무관), off(빈 값 포함) · files · proxy 는
// 거짓이다 - off 의 평문은 루프백 전용 뜻이고, 지금 배포는 그 앞에서 TLS 를 끝낸다.
func TestPlaintextOnScreens(t *testing.T) {
	for _, c := range []struct {
		p    TLSPolicy
		want bool
	}{
		{TLSPolicy{Mode: TLSPlainPrivate}, true},
		{TLSPolicy{Mode: TLSPlainPrivate, Hosts: []string{"nas.local"}}, true},
		{TLSPolicy{}, false},
		{TLSPolicy{Mode: TLSOff}, false},
		{TLSPolicy{Mode: TLSFiles, CertFile: "c", KeyFile: "k"}, false},
		{TLSPolicy{Mode: TLSProxy, Trusted: []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")}}, false},
	} {
		if got := PlaintextOnScreens(c.p); got != c.want {
			t.Errorf("PlaintextOnScreens(%+v) = %v - %v 여야 한다", c.p, got, c.want)
		}
	}
}
