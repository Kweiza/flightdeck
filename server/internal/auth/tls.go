package auth

import (
	"crypto/tls"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"strings"
)

// 전송 정책(FD_TLS) - 토큰 · 쿠키가 평문으로 망을 건너지 않게 한다.
//
//   - files: 서버가 직접 TLS 로 듣는다(FD_TLS_CERT · FD_TLS_KEY).
//   - proxy: TLS 는 앞의 리버스 프록시가 끝낸다. 서버는 FD_TRUSTED_PROXY 의 CIDR(과 루프백)에서 온 연결만 받는다 - 프록시를
//     건너뛰고 곧장 온 평문 요청을 막는 것이 이 모드의 몫이다.
//   - off(빈 값): 평문이다. 루프백에 묶을 때만 맞다.
//   - plaintext-private: 인증서 없이 평문으로 사설망에서 받는다(자체 구축). FD_AUTH=accounts 에서만 뜬다. 연결마다 피어 주소가
//     허용 범위(PlaintextPeerAllowed)이고 · 전달 머리가 없고 · Host 가 사설 IP 리터럴 · localhost · FD_ALLOWED_HOSTS 의 이름일 때만
//     받는다(JudgeTransport). 같은 망에서 엿듣거나 끼어드는 쪽은 못 막는다 - 막는 것은 「공인 길로 평문을 쓰는 것」이다.
//
// ★ 루프백 밖 평문 bind 는 off 의 accounts 단계에서 기동을 거절하고, transition 단계에서는 경고만 한다. 지금 배포(컨테이너 안
// :7420 평문, 호스트 앞에서 TLS)가 갱신하는 순간 못 뜨면 전환 길 자체가 끊긴다 - 좁히는 날(FD_AUTH=accounts)에 함께 정한다.

// TLSMode 는 FD_TLS 값이다.
type TLSMode string

const (
	TLSOff   TLSMode = "off"
	TLSFiles TLSMode = "files"
	TLSProxy TLSMode = "proxy"
	// TLSPlainPrivate 는 인증서 없는 사설망 평문이다(위 머리말). 이름이 평문과 범위를 둘 다 말한다 - insecure 단독은 「검증을 끈
	// TLS」로 읽히고, plain · http · none 은 off 와 헷갈린다.
	TLSPlainPrivate TLSMode = "plaintext-private"
)

// TLSPolicy 는 전송 정책 한 벌이다.
type TLSPolicy struct {
	Mode              TLSMode
	CertFile, KeyFile string
	Trusted           []netip.Prefix // proxy 에서만
	// Hosts 는 plaintext-private 에서 받는 Host 이름(FD_ALLOWED_HOSTS, 소문자 · 끝 점 뗀 꼴)이다. 사설 IP 리터럴과 localhost 는
	// 적지 않아도 받는다(JudgeHost).
	Hosts []string
}

// TLSEnv 는 전송 정책을 정하는 환경 값 한 벌의 원문이다(FD_TLS · FD_TLS_CERT · FD_TLS_KEY · FD_TRUSTED_PROXY · FD_ALLOWED_HOSTS).
type TLSEnv struct {
	Mode, Cert, Key, TrustedProxy, AllowedHosts string
}

// ParseTLS 는 전송 정책을 읽는다. m 은 이미 해석한 인증 단계다. 모드와 맞지 않는 값이 함께 오면 오류다 - FD_TLS_CERT 만 적고
// FD_TLS 를 빠뜨린 서버가 평문으로 뜨면서 "TLS 를 켰다"고 믿게 하지 않는다.
//
// ★ plaintext-private 는 accounts 에서만 뜬다. 전환 단계의 공용 토큰은 전권이고 사람 · 기기별로 끝낼 수 없다(교체는 재기동뿐) - 새는
// 것을 전제하는 모드에는 샌 뒤에 하나씩 끝낼 수 있는 자격증명(기기 철회 · 로그아웃 · 암호 재설정)만 태운다. 선택 파일에 그 줄을 둔 채
// FD_AUTH=transition 으로 되돌리면 여기서 선다(닫힌 쪽). 문구는 그 줄을 지우라고만 하지 않는다 - 줄만 지우면 빈 FD_TLS(off)라 루프백
// 밖에서는 피어 · Host 판정 없이 공용 토큰을 평문으로 받는다(경고만 난다). 이 모드를 둔 까닭과 반대쪽으로 이끌지 않게, 먼저 듣는 주소를
// 루프백에 묶거나 TLS 로 바꾸라고 말한다.
func ParseTLS(e TLSEnv, m Mode) (TLSPolicy, error) {
	p := TLSPolicy{CertFile: strings.TrimSpace(e.Cert), KeyFile: strings.TrimSpace(e.Key)}
	trusted, hosts := strings.TrimSpace(e.TrustedProxy), strings.TrimSpace(e.AllowedHosts)
	switch TLSMode(strings.TrimSpace(e.Mode)) {
	case "", TLSOff:
		p.Mode = TLSOff
		if p.CertFile != "" || p.KeyFile != "" || trusted != "" {
			return TLSPolicy{}, fmt.Errorf("FD_TLS 가 꺼져 있는데 FD_TLS_CERT · FD_TLS_KEY · FD_TRUSTED_PROXY 가 있다 - FD_TLS=files 나 proxy 를 켜라")
		}
	case TLSPlainPrivate:
		p.Mode = TLSPlainPrivate
		if p.CertFile != "" || p.KeyFile != "" || trusted != "" {
			return TLSPolicy{}, fmt.Errorf("FD_TLS=%s 는 인증서도 신뢰 프록시도 안 쓴다 - FD_TLS_CERT · FD_TLS_KEY · FD_TRUSTED_PROXY 를 "+
				"지우거나, 인증서가 있으면 FD_TLS=files, 앞에 TLS 프록시가 있으면 FD_TLS=proxy 를 써라", TLSPlainPrivate)
		}
		if m != ModeAccounts {
			return TLSPolicy{}, fmt.Errorf("FD_TLS=%s 는 FD_AUTH=accounts 에서만 뜬다(FD_AUTH 가 비면 transition 이다) - 전환 단계의 공용 토큰은 "+
				"사람 · 기기별로 끝낼 수 없어 평문에 태우지 않는다. FD_AUTH=accounts 로 띄워라. 전환 단계로 되돌린 것이면 선택 파일의 "+
				"FD_TLS=%s 줄(과 FD_ALLOWED_HOSTS 줄)을 지우기 전에 듣는 주소를 루프백에 묶거나(컨테이너는 FD_PUBLISH_ADDR=127.0.0.1:7420, "+
				"fd serve 는 --addr 127.0.0.1:7420) FD_TLS=files · proxy 로 바꿔라 - 줄만 지우면 빈 FD_TLS(평문)라 루프백 밖에서는 피어 · Host "+
				"판정 없이 공용 토큰을 평문으로 받는다(README 「자체 구축(인증서 없이)」)", TLSPlainPrivate, TLSPlainPrivate)
		}
		names, err := ParseAllowedHosts(hosts)
		if err != nil {
			return TLSPolicy{}, err
		}
		p.Hosts = names
	case TLSFiles:
		p.Mode = TLSFiles
		if p.CertFile == "" || p.KeyFile == "" {
			return TLSPolicy{}, fmt.Errorf("FD_TLS=files 는 FD_TLS_CERT 와 FD_TLS_KEY 가 둘 다 있어야 한다")
		}
		if trusted != "" {
			return TLSPolicy{}, fmt.Errorf("FD_TRUSTED_PROXY 는 FD_TLS=proxy 에서만 쓴다")
		}
	case TLSProxy:
		p.Mode = TLSProxy
		if p.CertFile != "" || p.KeyFile != "" {
			return TLSPolicy{}, fmt.Errorf("FD_TLS=proxy 는 인증서를 안 읽는다 - FD_TLS_CERT · FD_TLS_KEY 를 지우거나 FD_TLS=files 를 써라")
		}
		prefixes, err := ParseTrustedProxies(trusted)
		if err != nil {
			return TLSPolicy{}, err
		}
		if len(prefixes) == 0 {
			return TLSPolicy{}, fmt.Errorf("FD_TLS=proxy 는 FD_TRUSTED_PROXY(프록시의 CIDR, 쉼표로 여럿)가 있어야 한다")
		}
		p.Trusted = prefixes
	default:
		return TLSPolicy{}, fmt.Errorf("FD_TLS=%q 를 모른다 - files · proxy · %s 또는 빈 값(평문, 루프백 전용)이다", clip(e.Mode, 40), TLSPlainPrivate)
	}
	// 다른 모드의 FD_ALLOWED_HOSTS 는 오류다 - 그 모드의 Host 를 지켜 준다고 믿게 하지 않는다(FD_TRUSTED_PROXY 가 proxy 전용인 것과 같다).
	if hosts != "" && p.Mode != TLSPlainPrivate {
		return TLSPolicy{}, fmt.Errorf("FD_ALLOWED_HOSTS 는 FD_TLS=%s 에서만 쓴다 - 지우거나 FD_TLS=%s 로 띄워라", TLSPlainPrivate, TLSPlainPrivate)
	}
	return p, nil
}

// ParseAllowedHosts 는 FD_ALLOWED_HOSTS(쉼표 · 공백으로 가른 이름 목록)를 읽는다. 순수 함수다. 이름은 소문자 · 끝 점 뗀 꼴로 담는다.
//
// 거절: IP 리터럴(사설 IP 는 적지 않아도 받고, 공인 IP 는 이 모드가 받을 수 없다), 포트, 이름 문법 밖(라벨 1~63자 [a-z0-9_-] ·
// 하이픈으로 시작 · 끝 안 됨 · 전체 253자 이하), 마지막 라벨이 숫자뿐이거나 0x 로 시작하는 꼴(URL 해석기가 IPv4 로 읽는다 - 0x7f.1 ·
// 2130706433). 그런 이름을 적으면 Host 판정이 지어 낸 숫자 표기를 이름으로 받아 준다.
func ParseAllowedHosts(v string) ([]string, error) {
	var out []string
	for _, f := range strings.FieldsFunc(v, func(r rune) bool { return r == ',' || r == ' ' || r == '\t' }) {
		name, why := allowedHostName(f)
		if why != "" {
			return nil, fmt.Errorf("FD_ALLOWED_HOSTS 의 %q 를 못 받는다 - %s", clip(f, 60), why)
		}
		out = append(out, name)
	}
	return out, nil
}

// allowedHostName 은 이름 하나의 정규형과 못 받는 까닭(빈 글이면 받는다)이다.
func allowedHostName(raw string) (string, string) {
	if _, err := netip.ParseAddr(strings.Trim(raw, "[]")); err == nil {
		return "", "IP 는 적지 않는다(사설 IP 는 적지 않아도 받고, 공인 IP 는 이 모드가 받지 않는다)"
	}
	if strings.ContainsAny(raw, ":[]") {
		return "", "포트 · 대괄호 없이 이름만 적는다"
	}
	name := strings.TrimSuffix(strings.ToLower(raw), ".")
	if name == "" || len(name) > 253 {
		return "", "이름이 비었거나 253자를 넘는다"
	}
	labels := strings.Split(name, ".")
	for _, l := range labels {
		if len(l) == 0 || len(l) > 63 || l[0] == '-' || l[len(l)-1] == '-' {
			return "", "이름의 마디가 비었거나 63자를 넘거나 하이픈으로 시작 · 끝난다"
		}
		for _, r := range l {
			if !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-' || r == '_') {
				return "", "이름에 영문자 · 숫자 · 하이픈 · 밑줄 말고 다른 글자가 있다"
			}
		}
	}
	if last := labels[len(labels)-1]; strings.HasPrefix(last, "0x") || strings.Trim(last, "0123456789") == "" {
		return "", "마지막 마디가 숫자 꼴이다(브라우저가 IPv4 로 읽는다) - 이름의 끝은 글자여야 한다"
	}
	return name, ""
}

// KnownTLSMode 는 v 가 이 판이 아는 FD_TLS 값(빈 값 포함)인가다. 순수 함수다. 서버가 /healthz 로 말한 값을 진단에 찍기 전에 거른다
// (fd doctor - 평문이면 끼어든 쪽이 지어 낸 글일 수 있다).
func KnownTLSMode(v string) bool {
	switch TLSMode(v) {
	case "", TLSOff, TLSFiles, TLSProxy, TLSPlainPrivate:
		return true
	}
	return false
}

// PlaintextPrivateRanges 는 plaintext-private 가 받는 주소 범위 전부의 사본이다 - 피어 · bind 리터럴 · Host 리터럴 · 클라이언트 다이얼이 이
// 한 표를 쓴다(PlaintextPeerAllowed). 「공인이 아니면 받는다」가 아니라 「여기 있으면 받는다」다.
//
// 100.64.0.0/10 은 사설이 아니라 공유 주소 공간이다 - tailnet(WireGuard 로 이미 암호화된 망) 때문에 넣는다. 통신사 CGNAT 망에 직접
// 물린 호스트에 포트 포워딩까지 열면 같은 통신사 가입자가 지날 수 있다.
//
// ★ 표 자체를 공개 변수로 두지 않는다 - 다른 패키지가 append · 원소 대입으로 고치면 서버 전송 관문의 허용 범위가 프로세스 전체에서
// 말없이 넓어진다. 부르는 쪽은 사본을 받는다.
func PlaintextPrivateRanges() []netip.Prefix { return slices.Clone(plaintextPrivateRanges) }

var plaintextPrivateRanges = []netip.Prefix{
	netip.MustParsePrefix("127.0.0.0/8"),
	netip.MustParsePrefix("::1/128"),
	netip.MustParsePrefix("10.0.0.0/8"),
	netip.MustParsePrefix("172.16.0.0/12"),
	netip.MustParsePrefix("192.168.0.0/16"),
	netip.MustParsePrefix("169.254.0.0/16"),
	netip.MustParsePrefix("fe80::/10"),
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("fc00::/7"),
}

// PlaintextPeerAllowed 는 이 주소가 plaintext-private 의 허용 범위(PlaintextPrivateRanges)인가다. 순수 함수다. IPv4-mapped(::ffff:a.b.c.d)는
// 푼 뒤에, 영역(%eth0)은 뗀 뒤에 잰다 - netip.Prefix.Contains 는 영역 붙은 주소에 늘 거짓이고, 사상 주소를 IPv4 범위에 안 넣는다.
// 영값(못 읽은 주소)은 거짓이다.
func PlaintextPeerAllowed(a netip.Addr) bool {
	if !a.IsValid() {
		return false
	}
	a = a.Unmap().WithZone("")
	for _, r := range plaintextPrivateRanges {
		if r.Contains(a) {
			return true
		}
	}
	return false
}

// JudgeHost 는 plaintext-private 가 이 Host(r.Host - 포트 · 대괄호 포함 원문)로 온 요청을 받는가다. 순수 함수다. 받는 것은 셋이다:
// 허용 범위의 IP 리터럴, localhost, p.Hosts 의 이름(대소문자 · 끝 점 · 포트 무관).
//
// ★ DNS 리바인딩은 이름이 있어야 된다 - Host 가 IP 리터럴이면 이름이 없다. 공인 주소 · DDNS 이름으로 들어온 요청도 Host 가 그 주소 ·
// 이름이라 첫 요청에서 막힌다(NAT 가 피어 주소를 사설로 바꿔도 남는 신호다). 경계는 아니다: Host 는 요청자가 고르므로 일부러 사설
// 주소를 지어 보내는 쪽은 지난다 - 정직한 사용자가 공인 길로 쓰지 못하게 하는 장치다.
//
// 빈 Host · 대괄호 없는 IPv6 · 비정규 숫자 표기(0x7f.1 · 127.1 · 2130706433 · 010.0.0.1 - netip 은 정규 꼴만 읽는다)는 IP 리터럴이 아니라
// 이름으로 읽혀 목록에 없으니 거절이다(목록에는 그런 꼴이 못 든다 - ParseAllowedHosts).
func JudgeHost(host string, p TLSPolicy) bool {
	name := host
	if h, _, err := net.SplitHostPort(host); err == nil {
		name = h
	} else if strings.HasPrefix(host, "[") && strings.HasSuffix(host, "]") {
		name = host[1 : len(host)-1]
	} else if strings.Contains(host, ":") {
		return false // 대괄호 없는 IPv6 · 깨진 꼴
	}
	a, err := netip.ParseAddr(name)
	if err == nil {
		return PlaintextPeerAllowed(a)
	}
	if strings.HasPrefix(host, "[") {
		return false // 대괄호는 IPv6 리터럴만 싼다 - [이름] 은 깨진 꼴이다
	}
	name = strings.TrimSuffix(strings.ToLower(name), ".")
	if name == "" {
		return false
	}
	return name == "localhost" || slices.Contains(p.Hosts, name)
}

// ParseTrustedProxies 는 쉼표 · 공백으로 가른 CIDR 목록을 읽는다. 주소 하나는 그 주소만의 범위(/32 · /128)다.
func ParseTrustedProxies(v string) ([]netip.Prefix, error) {
	var out []netip.Prefix
	for _, f := range strings.FieldsFunc(v, func(r rune) bool { return r == ',' || r == ' ' || r == '\t' }) {
		if p, err := netip.ParsePrefix(f); err == nil {
			out = append(out, p.Masked())
			continue
		}
		a, err := netip.ParseAddr(f)
		if err != nil {
			return nil, fmt.Errorf("FD_TRUSTED_PROXY 의 %q 를 CIDR 로 못 읽었다", clip(f, 60))
		}
		a = a.Unmap()
		out = append(out, netip.PrefixFrom(a, a.BitLen()))
	}
	return out, nil
}

// BindVerdict 는 듣는 주소 판정이다.
type BindVerdict struct {
	Refuse bool
	// Warn 은 뜨되 알려야 할 사정이다(transition 단계의 루프백 밖 평문).
	Warn   string
	Reason string
}

// PlaintextWarning 은 plaintext-private 로 뜰 때 기동 로그에 내는 경고다(JudgeBind 의 Warn). 무엇이 평문으로 지나가는지와 이 모드가
// 못 막는 것을 먼저 말한다.
const PlaintextWarning = "인증서 없이 평문 HTTP 로 듣는다 - 기기 토큰 · 세션 쿠키 · 암호 · 로그인 코드가 망에 평문으로 실리고, 같은 망에서 " +
	"엿듣거나 끼어드는 쪽은 막지 못한다. 사설 주소(루프백 · 사설 IPv4 · 링크 로컬 · 100.64/10 · IPv6 ULA)에서 곧장 온 연결만, Host 가 " +
	"사설 IP · localhost · FD_ALLOWED_HOSTS 의 이름일 때만 받는다"

// PlaintextOnScreens 는 화면이 「평문 전송 중」을 알리는가다. 순수 함수다. 서버 보드 머리 표지 · 계정 화면 띠 · 비밀을 넣는 자리(암호 칸 ·
// 기기 승인 · 초대 · 재설정 링크)의 문장이 모두 이 하나로 켜진다 - 배선이 이 값을 보드와 계정 화면의 처리기 한 벌(web.WithPlaintextNotice)에 묶는다.
//
// ★ plaintext-private 만 참이다. off 도 평문이지만 그 뜻은 루프백 전용이고, 지금 배포(컨테이너 안 평문, 호스트 앞에서 TLS)는 브라우저까지
// TLS 라 띠를 달면 거짓 경고가 된다. files · proxy 는 브라우저까지 TLS 다.
func PlaintextOnScreens(p TLSPolicy) bool { return p.Mode == TLSPlainPrivate }

// JudgeBind 는 이 주소로 들어도 되는가다. 순수 함수다. runServe 는 --addr 의 글로 한 번, 실제로 묶인 리스너 주소로 한 번 더 잰다
// (refuseExposedListener) - 이름은 리스너가 다시 풀기 때문이다.
//
// plaintext-private 는 허용 범위 밖의 IP 리터럴(공인 주소 등)만 거절한다. 모든 인터페이스(빈 호스트 · 0.0.0.0 · ::)는 받는다 - 컨테이너가
// 늘 그 꼴이라 막으면 주 배포 길이 죽고, 그 배치의 바깥 연결은 연결마다의 판정(JudgeTransport)이 막는다. 이름은 받는다(묶인 주소로 다시
// 잰다).
func JudgeBind(addr string, p TLSPolicy, m Mode) BindVerdict {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return BindVerdict{Refuse: true, Reason: fmt.Sprintf("듣는 주소 %q 를 못 읽었다 - host:port 꼴이다", clip(addr, 80))}
	}
	if p.Mode == TLSFiles || p.Mode == TLSProxy {
		return BindVerdict{Reason: "FD_TLS=" + string(p.Mode)}
	}
	if p.Mode == TLSPlainPrivate {
		if a, err := netip.ParseAddr(strings.Trim(host, "[]")); err == nil && !a.Unmap().IsUnspecified() && !PlaintextPeerAllowed(a) {
			return BindVerdict{Refuse: true, Reason: "FD_TLS=" + string(TLSPlainPrivate) + " 는 사설 주소에서만 받는다 - 듣는 주소 " + clip(host, 60) +
				" 는 그 범위 밖이다. 사설 주소 · 루프백이나 모든 인터페이스(:7420)로 묶고, 공인 주소에서 받으려면 FD_TLS=files · proxy 를 써라"}
		}
		return BindVerdict{Warn: PlaintextWarning, Reason: "FD_TLS=" + string(TLSPlainPrivate)}
	}
	if IsLoopbackHost(host) {
		return BindVerdict{Reason: "루프백에만 묶는다(평문)"}
	}
	why := "루프백 밖(" + shownHost(host) + ")에 평문 HTTP 로 듣는다 - 토큰 · 쿠키가 망에 평문으로 실린다. " +
		"FD_TLS=files(FD_TLS_CERT · FD_TLS_KEY)나 FD_TLS=proxy(FD_TRUSTED_PROXY)를 켜거나 --addr 를 127.0.0.1 로 묶어라"
	if m == ModeAccounts {
		why += ". 인증서 없이 사설망에서만 쓰려면 FD_TLS=" + string(TLSPlainPrivate) + "(README 「자체 구축(인증서 없이)」)"
		return BindVerdict{Refuse: true, Reason: why}
	}
	return BindVerdict{Warn: why + " (FD_AUTH=accounts 에서는 기동을 거절한다)", Reason: "전환 단계라 경고만 한다"}
}

// JudgeAnonymousExposure 는 이 설정으로 뜨면 무인증 관리자 서버가 밖에 열리는가다. 순수 함수다. 참이면 기동을 거절한다. p 는 이미
// 해석한 전송 정책(ParseTLS)이다.
//
// transition 단계에서 FD_TOKEN 이 비면 게이트는 자격증명 없는 요청을 관리자 전권으로 통과시킨다(옛 동작 - Gate.authenticate 의
// anonymous). 그 서버를 띄워도 되는 자리는 **루프백에 묶고 · 평문(FD_TLS off)이며 · 신뢰 프록시가 없는** 로컬 개발 · 시험 하나다.
// 셋 중 하나라도 어긋나면 그 전권이 밖에 열리므로 띄우지 않는다:
//
//   - 루프백 밖(컨테이너의 :7420 처럼 모든 인터페이스도): 망 전체가 곧장 붙는다.
//   - FD_TLS=proxy 이거나 신뢰 프록시가 있다: 루프백에 묶어도 앞의 리버스 프록시 · tailscale serve 가 밖의 요청을 루프백으로
//     넘긴다 - bind 주소만 보면 바로 이 배치가 통과한다.
//   - FD_TLS=files: TLS 로 직접 듣는 것은 밖의 고객을 받으려는 배치다(포트 전달 · 터널이 루프백 앞에 선다).
//
// 사슬(fdc · fd-update) 밖의 기동 길(README 빠른 시작 · 손 compose up · fd setup 의 기동 안내)도 이 한 자리에서 막힌다. 듣는 주소를
// 못 읽었으면 루프백이 아닌 것으로 본다(JudgeBind 가 따로 거절한다). accounts 는 무인증 주체가 없다. 이유에 신뢰 프록시 목록 같은
// 설정 값은 싣지 않는다.
func JudgeAnonymousExposure(addr string, p TLSPolicy, m Mode, tokenSet bool) (refuse bool, reason string) {
	if m != ModeTransition || tokenSet {
		return false, ""
	}
	const give = "공용 토큰을 FD_TOKEN 으로 주거나(README 「빠른 시작」의 ~/.flightdeck/token), 관리자 계정을 만든 뒤 FD_AUTH=accounts 로 띄워라"
	const head = "FD_TOKEN 이 비었고 FD_AUTH 가 accounts 가 아니다(기본 transition) - "
	host, _, err := net.SplitHostPort(addr)
	if err != nil || !IsLoopbackHost(host) {
		where := clip(addr, 80)
		if err == nil {
			where = shownHost(host)
		}
		return true, head + "이대로 루프백 밖(" + where + ")에서 들으면 누구나 무인증 관리자로 붙는다. " + give +
			". 로컬 개발이면 --addr 를 127.0.0.1 로 묶고 FD_TLS 를 꺼라"
	}
	if p.Mode == TLSProxy || len(p.Trusted) > 0 {
		return true, head + "루프백에 묶었어도 FD_TLS=proxy(신뢰 프록시)면 앞의 프록시가 밖의 요청을 넘겨 누구나 무인증 관리자로 붙는다. " + give
	}
	if p.Mode != TLSOff {
		return true, head + "루프백에 묶었어도 FD_TLS=" + clip(string(p.Mode), 20) + " 는 밖의 고객을 받는 배치라 누구나 무인증 관리자로 붙는다. " + give
	}
	return false, ""
}

func shownHost(h string) string {
	if h == "" {
		return "모든 인터페이스"
	}
	return h
}

// IsLoopbackHost 는 듣는 주소의 host 가 루프백인가다. 빈 host(모든 인터페이스)는 아니다.
func IsLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	a, err := netip.ParseAddr(strings.Trim(host, "[]"))
	return err == nil && a.Unmap().IsLoopback()
}

// TransportVerdict 는 연결 하나가 이 전송 정책을 지켰는가다. Code 는 거절 이유의 고정 이름(TransportCodes - 계수 라벨 · 로그 칸)이고
// 응답에는 안 싣는다. Guidance 는 응답의 처방이다.
type TransportVerdict struct {
	OK       bool
	Code     string
	Reason   string
	Guidance string
}

// 전송 거절의 이유 코드. 응답의 code 는 모두 transport_refused 하나다 - 이 이름은 /metrics 의 flightdeck_transport_refused_total{reason}
// 과 거절 로그에만 간다.
const (
	TransportPeerUnreadable = "peer_unreadable" // 원격 주소를 못 읽었다
	TransportPeerOutside    = "peer_outside"    // 신뢰 프록시(proxy) · 허용 범위(plaintext-private) 밖에서 곧장 왔다
	TransportRelayHeader    = "relay_header"    // plaintext-private 인데 전달 머리가 있다
	TransportHost           = "host"            // plaintext-private 인데 Host 가 받는 이름이 아니다
	TransportForwardedProto = "forwarded_proto" // proxy 인데 X-Forwarded-Proto 가 https 가 아니다
)

// TransportCodes 는 이유 코드 전부의 사본이다(계수는 늘 이 다섯을 다 그린다 - 0 과 「안 잰다」를 섞지 않는다). 표를 공개 변수로 두지
// 않는 까닭은 PlaintextPrivateRanges 와 같다.
func TransportCodes() []string { return slices.Clone(transportCodes) }

var transportCodes = []string{TransportPeerUnreadable, TransportPeerOutside, TransportRelayHeader, TransportHost, TransportForwardedProto}

// TransportRequest 는 전송 판정이 보는 요청의 바깥 꼴이다. Header 는 요청 머리 전부(http.Header 그대로), Host 는 r.Host 다.
// HealthProbe 는 이 요청이 헬스체크(api.JudgeHealthProbe)인가다 - 경로의 뜻은 표면이 판정해 싣는다.
type TransportRequest struct {
	RemoteAddr  string
	Host        string
	Header      map[string][]string
	HealthProbe bool
}

// proxyGuidance 는 proxy 거절의 처방이다(옛 응답 그대로).
const proxyGuidance = "이 서버는 TLS 프록시 뒤에서만 받는다(FD_TLS=proxy) - 프록시의 https 주소로 붙어라."

// plaintextPeerRefusal 은 plaintext-private 의 피어 거절 문장이다. 못 읽은 주소와 범위 밖 주소가 **같은 문장**이고, 모드 이름 · 범위
// 목록 · 주소를 말하지 않는다 - 밖에서 이 서버의 정책을 읽는 오라클이 되지 않게.
const plaintextPeerRefusal = "이 연결의 출발 주소에서는 받지 않는다"

// JudgeTransport 는 연결 하나가 이 정책으로 받을 요청인가다. 순수 함수다.
//
// files 는 듣는 소켓이 TLS 라 평문이 여기까지 못 오고, off 는 bind 판정이 이미 정했다 - 둘은 언제나 통과다(Host · 전달 머리를 안 본다).
//
// proxy:
//  1. 루프백도 신뢰 프록시도 아닌 곳에서 곧장 온 연결은 TLS 를 건너뛴 평문이다 - 경로와 무관하게 거절한다. 못 읽은 주소도 거절한다.
//  2. 루프백 · 신뢰 프록시에서 왔어도 **프록시가 덮어쓴 X-Forwarded-Proto 가 https 여야 한다.** 원격 주소만 보면 프록시가
//     고객의 http:// 요청을 그대로 전달한 것(프록시의 평문 리스너)까지 통과해, 토큰이 평문으로 망을 건넌 요청을 받는다. 줄이
//     여럿이거나 쉼표로 사슬이 오면 전부 https 여야 한다 - 한 구간이라도 평문이면 그 구간에서 비밀이 샜다. 루프백도 같다(같은
//     호스트의 프록시가 루프백으로 붙는 배포가 정확히 그 모양이다).
//  3. 예외는 헬스체크 하나다: 컨테이너 안의 fd doctor 는 프록시를 안 거치고 루프백 평문으로 /healthz 를 친다. 그 경로는 자격증명을
//     요구하지 않는 읽기 하나다(게이트 앞). 신뢰 밖 연결에는 이 예외도 없다(1).
//
// plaintext-private(앞에서 걸리면 뒤는 안 본다 · 헬스체크 예외 없음 - 컨테이너 헬스체크는 루프백 · 루프백 Host 라 그대로 지난다):
//  1. 피어 주소가 허용 범위(PlaintextPeerAllowed)여야 한다. 못 읽은 주소는 거절이다.
//  2. 전달 머리(relayHeader - Forwarded · X-Forwarded-* · X-Real-IP · Tailscale-User-* · Via · 클라이언트 주소 머리)가 하나도 없어야
//     한다. 그 머리를 붙이는 중계만 가리는 추정이다(안 붙이는 중계는 못 가린다 - relayHeader 의 ★). 이 모드는 곧장 온
//     연결만 받는다 - 프록시가 있으면 TLS 를 끝낼 자리가 있는 것이니 proxy 가 맞다. 그래서 이 모드에서는 전달 머리가 피어 · 스킴 ·
//     Host 의 어느 판정에도 닿지 못한다.
//  3. Host 가 JudgeHost 를 지나야 한다(DNS 리바인딩 · 공인 이름으로 들어온 요청).
func JudgeTransport(req TransportRequest, p TLSPolicy) TransportVerdict {
	switch p.Mode {
	case TLSProxy:
		return judgeProxyTransport(req, p)
	case TLSPlainPrivate:
		return judgePlaintextTransport(req, p)
	}
	return TransportVerdict{OK: true}
}

// judgeProxyTransport 는 FD_TLS=proxy 의 판정이다: 신뢰 프록시(또는 루프백)에서 온 연결이고, 헬스 검사가 아니면 X-Forwarded-Proto 가
// https 여야 한다.
func judgeProxyTransport(req TransportRequest, p TLSPolicy) TransportVerdict {
	a, ok := remoteIP(req.RemoteAddr)
	if !ok {
		return TransportVerdict{Code: TransportPeerUnreadable, Guidance: proxyGuidance,
			Reason: "원격 주소를 못 읽었다 - FD_TLS=proxy 는 신뢰 프록시에서 온 연결만 받는다"}
	}
	if !ProxyPeerTrusted(a, p.Trusted) {
		return TransportVerdict{Code: TransportPeerOutside, Guidance: proxyGuidance,
			Reason: "신뢰 프록시(FD_TRUSTED_PROXY) 밖에서 곧장 온 연결이다 - TLS 프록시의 주소로 붙어라"}
	}
	if req.HealthProbe {
		return TransportVerdict{OK: true}
	}
	if !ForwardedHTTPS(headerValues(req.Header, "X-Forwarded-Proto")) {
		return TransportVerdict{Code: TransportForwardedProto, Guidance: proxyGuidance,
			Reason: "신뢰 프록시에서 왔지만 X-Forwarded-Proto 가 https 가 아니다 - 프록시가 평문(http://)으로 받은 " +
				"요청을 넘겼거나 그 머리를 안 덮어쓴다. 프록시의 https 주소로 붙고, 프록시가 X-Forwarded-Proto 를 덮어쓰게 해라"}
	}
	return TransportVerdict{OK: true}
}

// judgePlaintextTransport 는 FD_TLS=plaintext-private 의 판정이다: 피어 → 전달 머리 → Host 순으로, 헬스 검사도 면제가 없다.
func judgePlaintextTransport(req TransportRequest, p TLSPolicy) TransportVerdict {
	a, ok := remoteIP(req.RemoteAddr)
	if !ok || !PlaintextPeerAllowed(a) {
		code := TransportPeerOutside
		if !ok {
			code = TransportPeerUnreadable
		}
		return TransportVerdict{Code: code, Reason: plaintextPeerRefusal,
			Guidance: "서버와 같은 사설망 안의 주소로 붙어라 - 같은 망이라도 공인 IPv6 주소로 나가는 연결은 받지 않는다."}
	}
	for name := range req.Header {
		if relayHeader(name) {
			return TransportVerdict{Code: TransportRelayHeader,
				Reason:   "전달 머리(Forwarded · X-Forwarded-* · X-Real-IP · Via 따위)가 붙은 요청이다 - 이 서버는 곧장 온 연결만 받는다",
				Guidance: "프록시 · 중계를 빼고 서버 주소로 곧장 붙어라. 프록시를 거치려면 그 프록시에서 TLS 를 끝내고 FD_TLS=proxy 를 써라."}
		}
	}
	if !JudgeHost(req.Host, p) {
		return TransportVerdict{Code: TransportHost,
			Reason:   "이 Host 이름으로 온 요청은 받지 않는다",
			Guidance: "서버의 사설 IP 주소(http://<사설 IP>:<포트>)로 붙거나, 이름으로 붙으려면 서버의 FD_ALLOWED_HOSTS 에 그 이름을 적어라."}
	}
	return TransportVerdict{OK: true}
}

// headerValues 는 이름이 name 인(대소문자 무관) 머리 줄 전부다. http.Header 는 정규형이지만 손으로 만든 지도는 아닐 수 있다(relayHeader 와
// 같은 규율). 여러 키에 흩어져 있으면 키 이름 순으로 잇는다(지도 순회 순서에 기대지 않는다).
func headerValues(h map[string][]string, name string) []string {
	var keys []string
	for k := range h {
		if strings.EqualFold(k, name) {
			keys = append(keys, k)
		}
	}
	slices.Sort(keys)
	var out []string
	for _, k := range keys {
		out = append(out, h[k]...)
	}
	return out
}

// ProxyPeerTrusted 는 FD_TLS=proxy 가 이 주소에서 곧장 온 연결을 프록시의 연결로 믿는가(루프백 또는 신뢰 프록시 trustedList 의 CIDR)다.
// 순수 함수다. IPv4-mapped 는 푼 뒤에 잰다. 전송 관문(judgeProxyTransport) · 전달 주소 해석(ClientAddr)과 갱신 사슬의 다음 기동 피어
// 판정(fd deploy-diff)이 이 하나를 쓴다 - 사슬이 「다음 서버가 받을 피어」를 서버와 다른 술어로 재면 사슬은 지나고 서버는 거절한다.
func ProxyPeerTrusted(a netip.Addr, trustedList []netip.Prefix) bool {
	a = a.Unmap()
	return a.IsLoopback() || trusted(a, trustedList)
}

func trusted(a netip.Addr, ps []netip.Prefix) bool {
	for _, t := range ps {
		if t.Contains(a) {
			return true
		}
	}
	return false
}

// ForwardedHTTPS 는 X-Forwarded-Proto 줄 전부가 https 인가다. 순수 함수다. 줄이 없거나 빈 값 · 다른 값이 하나라도 섞이면 거짓이다.
func ForwardedHTTPS(lines []string) bool {
	seen := false
	for _, line := range lines {
		for _, v := range strings.Split(line, ",") {
			if !strings.EqualFold(strings.TrimSpace(v), "https") {
				return false
			}
			seen = true
		}
	}
	return seen
}

// ClientAddr 는 요청을 낸 클라이언트의 주소다. 순수 함수다. forwardedFor 는 X-Forwarded-For 줄 전부(r.Header.Values)다.
//
// ★ 전달된 주소는 **연결이 신뢰 프록시(FD_TLS=proxy 의 FD_TRUSTED_PROXY, 또는 루프백)에서 왔을 때만** 믿는다 - 그 밖에서는 아무나
// 그 머리를 적어 보낸다. 믿을 때는 사슬을 오른쪽(연결에 가장 가까운 쪽)부터 읽어 신뢰 프록시가 아닌 첫 주소를 고른다. 왼쪽 끝을
// 고르면 클라이언트가 스스로 적어 보낸 값(프록시는 그 뒤에 덧붙일 뿐이다)을 고르게 된다. 못 읽은 값을 만나면 거기서 멈추고 연결
// 주소로 간다 - 사슬이 깨진 자리 뒤는 누가 적었는지 모른다.
func ClientAddr(remoteAddr string, forwardedFor []string, p TLSPolicy) (netip.Addr, bool) {
	a, ok := remoteIP(remoteAddr)
	if !ok || p.Mode != TLSProxy || !ProxyPeerTrusted(a, p.Trusted) {
		return a, ok
	}
	var chain []string
	for _, line := range forwardedFor {
		for _, v := range strings.Split(line, ",") {
			chain = append(chain, strings.TrimSpace(v))
		}
	}
	for i := len(chain) - 1; i >= 0; i-- {
		c, err := netip.ParseAddr(strings.Trim(chain[i], "[]"))
		if err != nil {
			return a, true
		}
		c = c.Unmap()
		if ProxyPeerTrusted(c, p.Trusted) {
			continue
		}
		return c, true
	}
	return a, true
}

// RequesterKey 는 요청자 한도의 키다. 순수 함수다. IPv4 는 주소 하나, IPv6 는 /64 다 - IPv6 의 한 회선은 보통 /64 하나를 통째로
// 받으므로 주소 하나를 키로 두면 주소를 바꿔 가며 한도를 피한다. 못 읽은 주소는 한 키(빈 글이 아닌 "unknown")로 묶는다.
func RequesterKey(a netip.Addr, ok bool) string {
	if !ok || !a.IsValid() {
		return "unknown"
	}
	a = a.Unmap()
	if a.Is4() {
		return a.String()
	}
	return netip.PrefixFrom(a, 64).Masked().String()
}

// RequesterNet 은 요청자가 속한 망의 키다. 순수 함수다. IPv4 는 주소 하나(/32), IPv6 는 /48 이다 - 한 가정 · 한 사무실이 받는 IPv6 는
// 보통 /56 · /48 이라 /64(RequesterKey)를 수백 개 가진다. 요청자마다 한도는 /64 로 재되, 바닥난 예산의 몫을 나누는 축(fairPool)은 이
// 망으로 잰다 - /64 마다 몫을 주면 회선 하나가 몫 전체를 다 채워 서버 전체의 로그인을 막는다. IPv4 는 한 회선이 보통 주소 하나(NAT 뒤)라
// 주소가 곧 회선이다 - /24 로 묶으면 같은 /24 의 이웃(같은 클라우드 · 통신사 대역)이 남의 몫을 쓰고 남의 몫을 바닥낸다. 못 읽은 주소는
// RequesterKey 와 같은 "unknown" 한 키다.
func RequesterNet(a netip.Addr, ok bool) string {
	if !ok || !a.IsValid() {
		return "unknown"
	}
	a = a.Unmap()
	if a.Is4() {
		return a.String()
	}
	return netip.PrefixFrom(a, 48).Masked().String()
}

// remoteIP 는 RemoteAddr(host:port)의 IP 다.
func remoteIP(remoteAddr string) (netip.Addr, bool) {
	ap, err := netip.ParseAddrPort(remoteAddr)
	if err == nil {
		return ap.Addr().Unmap(), true
	}
	host, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		host = remoteAddr
	}
	a, err := netip.ParseAddr(strings.Trim(host, "[]"))
	if err != nil {
		return netip.Addr{}, false
	}
	return a.Unmap(), true
}

// CookieSecure 는 세션 쿠키에 Secure 를 다는가다. files · proxy 는 언제나 단다(브라우저 앞이 TLS 다). off 는 이 연결이 TLS
// 뒤라고 말할 때만 단다 - 평문 루프백에서 Secure 를 달면 브라우저가 쿠키를 저장조차 안 해 로그인이 원리적으로 안 된다.
// plaintext-private 는 언제나 안 단다 - 브라우저 앞이 평문이고, 전달 머리(X-Forwarded-Proto)로 「https 뒤」를 지어 낼 수 없게
// connTLS · forwardedProto 를 안 본다(그런 요청은 전송 관문이 이미 거절했다 - JudgeTransport 의 2).
func CookieSecure(p TLSPolicy, connTLS bool, forwardedProto string) bool {
	if p.Mode == TLSPlainPrivate {
		return false
	}
	if p.Mode == TLSFiles || p.Mode == TLSProxy || connTLS {
		return true
	}
	// 프록시 사슬은 "https, http" 처럼 쉼표로 온다. 첫째가 클라이언트에 가장 가깝다.
	first, _, _ := strings.Cut(forwardedProto, ",")
	return strings.EqualFold(strings.TrimSpace(first), "https")
}

// ExternalScheme 은 브라우저가 이 서버를 여는 스킴이다(화면 쓰기의 출처 대조 - api 의 JudgeScreenOrigin). 순수 함수다. 판정은 세션
// 쿠키의 Secure 와 **같은 함수**(CookieSecure)다: 쿠키가 Secure 면 브라우저는 https 로 연 화면에서만 그 쿠키를 싣고, 아니면 http 다 -
// 그래서 쿠키를 굽는 판정과 출처를 재는 판정이 갈리지 않는다(직접 http 배치 · FD_TLS=files · proxy · off 의 https 프록시 뒤가 각자 그대로 선다).
func ExternalScheme(p TLSPolicy, connTLS bool, forwardedProto string) string {
	if CookieSecure(p, connTLS, forwardedProto) {
		return "https"
	}
	return "http"
}

// ServerTLSConfig 는 files 모드의 듣는 소켓 설정이다. 다른 모드는 nil 이다(평문 소켓). 인증서는 기동 때 한 번 읽는다 - 못 읽으면
// 포트를 열기 전에 기동을 멈춘다. 오류에 인증서 경로는 싣지만 내용은 안 싣는다.
func ServerTLSConfig(p TLSPolicy) (*tls.Config, error) {
	if p.Mode != TLSFiles {
		return nil, nil
	}
	cert, err := tls.LoadX509KeyPair(p.CertFile, p.KeyFile)
	if err != nil {
		return nil, fmt.Errorf("FD_TLS_CERT · FD_TLS_KEY 를 읽지 못했다: %w", err)
	}
	return &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12}, nil
}
