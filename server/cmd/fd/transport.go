package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
)

// 자격증명의 전송 - 토큰이 평문으로 망을 건너지 않게 하는 클라이언트 쪽 절반이다. 서버 쪽 절반은 auth.JudgeTransport ·
// auth.JudgeBind 다. 서버가 평문 요청을 거절해도 그 요청의 Authorization 은 이미 망을 건넜으므로, 거절은 **보내기 전에**
// 클라이언트가 한다.

// TransportRefusal 은 클라이언트가 보내기 전에(또는 리다이렉트를 따라가기 전에) 거절한 것이다. **미도달이 아니다** -
// 아웃박스에 쌓지도 캐시로 답하지도 않는다. 설정을 고치기 전에는 몇 번을 다시 해도 같은 거절이라, 쌓으면 같은 거절만 재생된다.
//
// AtDial 은 평문 동의 연결(plaintextDial)이 연결 상대를 사설 범위 밖으로 재 잇지 않은 거절이다. 전송 층은 멱등 키를 실은 요청을 재사용
// 연결이 끊기면 새 연결로 다시 보내는데, 그 다이얼이 이 거절이면 첫 시도의 머리는 이미 망에 쓰였다 - Client.do 가 결과 모름으로 접는다.
type TransportRefusal struct {
	Reason string
	AtDial bool
}

func (e *TransportRefusal) Error() string { return "자격증명 전송 거절: " + e.Reason }

// ServerURLShapeRefusal 은 서버 기준 주소로 쓸 수 없는 꼴의 사유다(빈 글이면 쓸 수 있다). 순수 함수다. 사용자 정보(user:pass@) · 쿼리(?) ·
// 프래그먼트(#)는 받지 않는다 - 기준 주소는 체계 · 호스트 · 포트 · 기준 경로뿐이다.
//
// ★ 요청은 기준 주소 뒤에 API 경로를 글자로 이어 붙인다(Client.do 의 c.URL+path). 쿼리가 있으면 그 경로가 쿼리 값 뒤에 붙어 쿼리로
// 서비스를 고르는 앞단에서는 다른 서비스로 가는데, 평문 동의 · 토큰의 출처 · 아웃박스 묶음의 맞대기는 그 칸을 안 본다. 사용자 정보는
// Authorization 이 없는 요청(무자격증명 /healthz)에 net/http 가 Basic 으로 실어 평문 · 환경 프록시 너머로 보낸다. 저장할 때(fd setup
// --url · fd login 의 대상)와 보낼 때(Client.do - 설정 · FD_URL 어디서 왔든) 같은 이 판정을 지난다. 사유에는 출처만 싣는다(사용자
// 정보가 비밀이다). 꼴을 못 읽은 주소는 여기서 거절하지 않는다 - 체계 · 호스트 판정이 거절한다.
func ServerURLShapeRefusal(raw string) string {
	s := strings.TrimSpace(raw)
	u, err := url.Parse(s)
	if err != nil {
		return ""
	}
	if u.User == nil && !strings.ContainsAny(s, "?#") {
		return ""
	}
	where := "?"
	if o, ok := OriginOf(u.Scheme + "://" + u.Host); ok { // u.Host 에는 사용자 정보가 없다(url.Parse 가 u.User 로 뗀다)
		where = o
	}
	return fmt.Sprintf("서버 주소(%s)에 사용자 정보(…@) · 쿼리(?) · 프래그먼트(#)가 있다 - 서버 주소는 체계 · 호스트 · 포트 · 기준 경로만 "+
		"적는다. fd setup --url <주소> 로 고쳐라(FD_URL 이면 그 값을 고쳐라)", clip(where, 120))
}

// InsecureHTTPEnv 는 비루프백 평문 http 로도 토큰을 보내게 하는 옛 탈출구다(값 1). 프로세스 전체 · 모든 주소에 걸리고 범위 판정도
// 없다 - 호환으로만 남긴다. 새 길은 서버 주소별 평문 동의다(PlaintextKey · askPlaintext): fd login · fd setup 이 그 주소 하나를 묻고
// 설정에 적는다. 이 값은 동의 기록으로 바뀌지 않는다.
const InsecureHTTPEnv = "FD_INSECURE_HTTP"

// AllowHTTPFlag 는 fd login · fd setup 의 비대화형 평문 동의 플래그다(값은 그 서버 주소 그대로 - PlaintextKey 로 맞댄다).
const AllowHTTPFlag = "allow-http-to"

// PlaintextKey 는 평문 동의가 맞대는 서버 주소의 꼴이다: http · 소문자 호스트(IPv6 는 대괄호) · 늘 적는 포트 · 이스케이프된 기준
// 경로(끝 / 뗌). 순수 함수다. 동의가 필요 없는 주소(https · 루프백)와 못 읽는 주소는 거짓이다. 호스트가 ASCII 가 아니면 거짓이다 -
// 전송 층이 그 이름을 다른 꼴(IDNA)로 바꿔 잇는데, 사람이 본 글자와 다른 꼴에 동의를 적지 않는다(그런 주소는 동의 없이 거절된다).
// 영역 붙은 IPv6 도 거짓이다. 참인 꼴은 다시 넣어도 같은 꼴이다(설정 파일 왕복).
//
// ★ 경로는 정리(Clean · 디코드)하지 않고 이스케이프된 꼴 그대로 맞댄다(WithinBase 와 같은 까닭) - 정리하면 같아 보이는 두 경로가
// 서로 다른 서비스로 갈 수 있다. 꼴이 다르면 다른 주소로 보고 다시 묻는다(닫힌 쪽).
func PlaintextKey(raw string) (string, bool) {
	u, err := url.Parse(strings.TrimRight(strings.TrimSpace(raw), "/"))
	if err != nil || !strings.EqualFold(u.Scheme, "http") || ServerURLShapeRefusal(raw) != "" {
		return "", false
	}
	host := u.Hostname()
	if host == "" || IsLoopbackHost(host) {
		return "", false
	}
	for i := 0; i < len(host); i++ {
		if host[i] >= 0x80 || host[i] == '%' { // 영역 붙은 IPv6(%eth0)는 그 꼴로 다시 못 읽는다 - 적은 동의가 다음 실행에서 사라진다
			return "", false
		}
	}
	return "http://" + net.JoinHostPort(strings.ToLower(host), originPort(u)) + strings.TrimRight(u.EscapedPath(), "/"), true
}

// NeedsPlaintextConsent 는 이 주소로 비밀을 보내려면 평문 동의(또는 옛 탈출구)가 있어야 하는가다: http 이고 호스트가 루프백이
// 아니다. 순수 함수다. PlaintextKey 가 거짓이어도 참일 수 있다(ASCII 아닌 이름) - 그 주소는 동의를 적을 수 없어 늘 거절된다.
func NeedsPlaintextConsent(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	return err == nil && strings.EqualFold(u.Scheme, "http") && u.Hostname() != "" && !IsLoopbackHost(u.Hostname())
}

// PlaintextConsentCovers 는 동의(consent - PlaintextKey 꼴)가 이 주소를 덮는가다. 순수 함수다. 꼴이 글자 그대로 같을 때만이다 -
// 호스트(IP) · 포트 · 기준 경로 어느 하나라도 다르면 다른 주소다. 빈 동의는 아무것도 안 덮는다.
func PlaintextConsentCovers(consent, raw string) bool {
	k, ok := PlaintextKey(raw)
	return ok && consent != "" && k == consent
}

// IsLoopbackHost 는 주소의 호스트 칸이 이 머신 자신인가다. 순수 함수다. 이름은 localhost 하나만 믿는다 - 다른 이름은
// 해석해 봐야 알고, 해석 결과는 이 판정이 볼 수 없는 자리(DNS · hosts)가 정한다.
func IsLoopbackHost(host string) bool {
	h := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
	if h == "localhost" {
		return true
	}
	a, err := netip.ParseAddr(strings.Trim(h, "[]"))
	return err == nil && a.Unmap().IsLoopback()
}

// CredentialTransportRefusal 은 이 주소로 요청을 보내면 안 되는 사유다. 빈 글이면 보낸다. 순수 함수다. 클라이언트의 판정은 이 하나다
// (Client.do 가 모든 요청 앞에서 부른다).
//
// 축: 먼저 주소의 꼴(ServerURLShapeRefusal - 사용자 정보 · 쿼리 · 프래그먼트)은 무엇을 싣든 거절이다. 그다음 실을 것(carries - 토큰 ·
// 로그인 본문의 proof · 초대 · 폴링 코드, 그리고 작업 데이터: 판단 본문 · 경로의 프로젝트 · 항목 · 응답으로 받을 원장)이 있고 · 주소가
// https 가 아니고 · 호스트가 루프백이 아니면 거절이다. 실을 것이 없는 요청은 무자격증명 GET /healthz 하나다(Client.do). 루프백 http 는
// 망을 안 건넌다(컨테이너 안의 헬스체크 · 같은 머신의 서버). 평문 http 원격은 둘로만 지난다: 이 주소를 글자 그대로 덮는 이 기기의 평문
// 동의(consent - PlaintextConsentCovers), 또는 옛 탈출구(allowInsecure). 둘 다 사유를 바꾸지 않고 판정만 넘긴다.
//
// ★ 평문 동의는 계정 단계 자격증명만 싣는다: 실을 Authorization 토큰(bearer.Token - 비면 머리 없음)이 있으면 기기 로그인으로 받아 토큰
// 파일에 저장된 기기 토큰(bearer.DeviceLogin - TokenFact.DeviceLogin)이어야 한다. **값의 꼴(fdd_)로 재지 않는다** - 서버는 기기 토큰
// 꼴의 FD_TOKEN 도 공용 토큰으로 받으므로, 꼴로 재면 그런 공용 비밀이 평문으로 나간다. 전환 단계의 공용 토큰(FD_TOKEN 환경변수 ·
// config.json 의 token 칸)은 꼴과 무관하게 사람 · 기기별로 끝낼 수 없는 것으로 보아, 동의한 주소라도 평문으로 안 싣는다
// (plaintextSharedRefusal). 머리 없는 요청(로그인 폴링 · 초대 - 기기 토큰을 받는 길)은 그대로 지난다. 옛 탈출구는 이 좁힘 밖이다(모든
// 주소 · 모든 토큰 - 옛 동작).
//
// ★ 토큰이 없다고 판정을 건너뛰지 않는다. 앞선 판은 토큰 · 본문 비밀이 없는 요청(토큰 없는 기기의 fd note)을 재지 않아, 이름이 공인
// IP 로 풀리거나 환경 프록시가 잡히면 그쪽이 판단 본문을 먼저 받았다(서버의 401 은 그 뒤다).
func CredentialTransportRefusal(rawURL string, carries bool, bearer Credential, allowInsecure bool, consent string) string {
	if why := ServerURLShapeRefusal(rawURL); why != "" {
		return why
	}
	if !carries {
		return ""
	}
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u.Host == "" {
		return fmt.Sprintf("서버 주소 %q 를 읽지 못했다 - https://<호스트>:<포트> 꼴로 적어라", clip(rawURL, 120))
	}
	switch strings.ToLower(u.Scheme) {
	case "https":
		return ""
	case "http":
		switch {
		case IsLoopbackHost(u.Hostname()) || allowInsecure:
			return ""
		case PlaintextConsentCovers(consent, rawURL):
			if bearer.Token != "" && !bearer.DeviceLogin {
				return plaintextSharedRefusal(consent)
			}
			return ""
		}
		return plaintextRefusal(rawURL)
	}
	return fmt.Sprintf("모르는 주소 체계 %q - http(루프백) · https 만 쓴다", clip(u.Scheme, 20))
}

// plaintextSharedRefusal 은 평문 동의한 주소(key - PlaintextKey 꼴)로 기기 로그인 토큰 파일 밖에서 온 토큰을 실으려 할 때의 거절 글이다.
// 토큰 값은 싣지 않는다.
func plaintextSharedRefusal(key string) string {
	return fmt.Sprintf("평문 동의한 주소(%s)로는 fd login 이 받아 토큰 파일에 둔 계정 기기 토큰만 싣는다 - 이번 토큰은 그 자리에서 온 것이 "+
		"아니다(%s 환경변수 · config.json 의 token 칸 - 값의 꼴과 무관하게 전환 단계의 공용 토큰으로 본다). 공용 토큰은 사람 · 기기별로 "+
		"끝낼 수 없어 평문에 태우지 않는다. %s 를 비우고 fd login %s 로 기기 토큰을 받거나, 서버를 https 로 열고(FD_TLS=files · proxy) "+
		"주소를 https:// 로 바꿔라", clip(key, 160), "FD_TOKEN", "FD_TOKEN", clip(key, 160))
}

// Credential 은 Authorization 에 실을 토큰과 그 출처다. DeviceLogin 은 그 토큰이 기기 로그인(fd login)으로 받아 토큰 파일에 저장된 기기
// 토큰일 때만 참이다(TokenFact.DeviceLogin) - FD_TOKEN · config.json 공용 토큰 칸의 값은 꼴과 무관하게 거짓이다. 평문 동의한 주소로는
// 참인 것만 싣는다(CredentialTransportRefusal). 영값은 토큰 없음이다.
type Credential struct {
	Token       string
	DeviceLogin bool
}

// plaintextRefusal 은 동의 없는 평문 http 원격의 거절 글이다. 그 주소를 동의가 맞대는 꼴 그대로 보이고, 새 길(주소별 동의)과 옛
// 탈출구를 함께 가리킨다.
func plaintextRefusal(rawURL string) string {
	key, ok := PlaintextKey(rawURL)
	if !ok {
		host := "?"
		if u, err := url.Parse(strings.TrimSpace(rawURL)); err == nil {
			host = u.Host // 사용자 정보(user:pass@)는 싣지 않는다
		}
		return fmt.Sprintf("자격증명 · 작업 데이터를 평문 http 로 원격(%s)에 보내지 않는다 - 이 주소는 평문 동의를 적을 수 없다(호스트를 "+
			"ASCII 이름이나 IP 로 적어라). 서버를 https 로 열고(FD_TLS=files · proxy) 주소를 https:// 로 바꿔라", clip(host, 120))
	}
	return fmt.Sprintf("자격증명 · 작업 데이터를 평문 http 로 원격(%s)에 보내지 않는다 - 서버를 https 로 열고(FD_TLS=files · proxy) 주소를 https:// 로 "+
		"바꾸거나, 인증서 없는 사설망 서버(FD_TLS=plaintext-private)면 이 주소에만 평문 전송을 허락한다: fd login %s 가 터미널에서 묻는다"+
		"(비대화형은 fd login · fd setup 에 --%s %s). %s=1 은 모든 주소에 걸리는 옛 탈출구다",
		clip(key, 160), clip(key, 160), AllowHTTPFlag, clip(key, 160), InsecureHTTPEnv)
}

// SameOrigin 은 두 주소가 같은 출처(체계 · 호스트 · 포트)인가다. 순수 함수다. 포트를 빼면 체계의 기본 포트다.
func SameOrigin(a, b *url.URL) bool {
	return strings.EqualFold(a.Scheme, b.Scheme) && strings.EqualFold(a.Hostname(), b.Hostname()) &&
		originPort(a) == originPort(b)
}

func originPort(u *url.URL) string {
	if p := u.Port(); p != "" {
		return p
	}
	if strings.EqualFold(u.Scheme, "https") {
		return "443"
	}
	return "80"
}

// checkRedirect 는 출처가 바뀌는 리다이렉트를 따라가지 않는다. net/http 의 기본은 호스트 이름이 바뀔 때만 Authorization 을
// 떼고 포트 변경 · https→http 강등에는 그대로 싣는다. 이 API 에는 출처를 넘는 리다이렉트를 낼 이유가 없으므로, 헤더를 떼고
// 따라가는 대신(본문은 그대로 넘어간다) 거절한다.
func checkRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return errors.New("리다이렉트가 10번을 넘었다")
	}
	if from := via[0].URL; !SameOrigin(from, req.URL) {
		return &TransportRefusal{Reason: fmt.Sprintf("서버가 다른 출처로 리다이렉트했다(%s://%s → %s://%s) - 자격증명을 싣고 "+
			"따라가지 않는다. 서버 주소를 리다이렉트 대상으로 고쳐라",
			from.Scheme, clip(from.Host, 120), req.URL.Scheme, clip(req.URL.Host, 120))}
	}
	return nil
}

// WithinBase 는 target 이 서버 주소 base(출처 + 기준 경로) 안인가다. 순수 함수다. 출처가 같고(SameOrigin), target 의 경로가 이스케이프된
// 꼴 그대로 base 의 경로로 시작하며, 그 뒤가 평이한 마디뿐이어야 참이다 - 빈 마디 · `.` · `..` · 이스케이프(`%` - 역슬래시도 그 꼴로
// 온다)가 있으면 거짓이다.
//
// ★ 정리(path.Clean · 디코드)한 경로로 맞대지 않는다. 프록시마다 `%2F` · `..` 를 푸는 방식이 달라, 정리하면 같아 보이는 두 경로가 서로
// 다른 서비스로 갈 수 있다. 이스케이프된 꼴의 접두가 같고 그 뒤에 오를 길(`..` · 이스케이프)이 없으면 어느 쪽으로 풀어도 base 의 요청과
// 같은 자리다. base 자체의 꼴은 안 고친다(저장된 주소가 신뢰의 자리다).
func WithinBase(base, target *url.URL) bool {
	if !SameOrigin(base, target) {
		return false
	}
	bp, p := strings.TrimRight(base.EscapedPath(), "/"), target.EscapedPath()
	if p != bp && !strings.HasPrefix(p, bp+"/") {
		return false
	}
	rest := strings.TrimSuffix(strings.TrimPrefix(p[len(bp):], "/"), "/")
	if rest == "" {
		return true
	}
	if strings.Contains(rest, "%") {
		return false
	}
	for _, seg := range strings.Split(rest, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return false
		}
	}
	return true
}

// sameServerAddress 는 두 서버 주소가 같은 자리인가다: 출처가 같고(SameOrigin) 이스케이프된 기준 경로(끝 / 뗌)가 글자 그대로 같다. 순수
// 함수다. 경로를 정리(Clean · 디코드)하지 않는다(WithinBase 와 같은 까닭 - 정리하면 같아 보이는 두 경로가 다른 서비스로 갈 수 있다). 못
// 읽거나 호스트가 없으면 거짓이다. fd login 이 저장된 기기 토큰을 증명(proof)으로 실을지 이것으로 가른다(loginClaim).
func sameServerAddress(a, b string) bool {
	ua, errA := url.Parse(strings.TrimSpace(a))
	ub, errB := url.Parse(strings.TrimSpace(b))
	return errA == nil && errB == nil && ua.Host != "" && SameOrigin(ua, ub) &&
		strings.TrimRight(ua.EscapedPath(), "/") == strings.TrimRight(ub.EscapedPath(), "/")
}

// checkRedirectWithin 은 checkRedirect 에 더해 서버 주소 base 의 기준 경로 밖으로 가는 리다이렉트도 따라가지 않는다(WithinBase).
// 기존 자격증명을 본문에 실은 요청(fd login 의 proof)이 쓴다 - 307 · 308 은 본문을 그대로 다시 보내므로, 같은 출처의 다른 기준 경로(다른
// 서비스)로 따라가면 그 자격증명이 그 서비스로 간다. base 를 못 풀면 리다이렉트를 하나도 안 따라간다.
func checkRedirectWithin(base string) func(*http.Request, []*http.Request) error {
	return func(req *http.Request, via []*http.Request) error {
		if err := checkRedirect(req, via); err != nil {
			return err
		}
		if b, err := url.Parse(base); err != nil || !WithinBase(b, req.URL) {
			return &TransportRefusal{Reason: "서버가 기준 경로 밖으로 리다이렉트했다 - 기존 자격증명을 싣고 따라가지 않는다. " +
				"서버 주소(fd setup --url)를 리다이렉트 대상으로 고쳐라"}
		}
		return nil
	}
}

// LocalServerURL 은 이 머신에서 도는 서버를 가리키는 기본 주소다. 순수 함수다(env 를 받는다).
//
// ★ 주소는 서버 설정(FD_ADDR · FD_TLS)에서 고른다. 서버와 같은 환경을 받는 곳(컨테이너의 헬스체크 fd doctor)이 서버가 실제로
// 듣는 체계 · 포트를 치게 한다 - 따로 적어 둔 고정 주소(이미지의 FD_URL)는 FD_TLS=files 로 띄운 서버를 평문으로 쳐서
// unhealthy 를 낸다. FD_ADDR 이 모든 주소(빈 호스트 · 0.0.0.0 · ::)면 루프백을 친다.
//
// FD_TLS=files 면 pinCert 에 서버 인증서 경로를 낸다. 루프백 주소는 인증서 이름과 안 맞으므로 이름 대신 그 인증서 자체를
// 믿는다(pinnedTLS).
func LocalServerURL(get func(string) (string, bool)) (u, source, pinCert string) {
	addr := envGet(get, "FD_ADDR")
	scheme := "http"
	if strings.EqualFold(envGet(get, "FD_TLS"), "files") {
		scheme, pinCert = "https", envGet(get, "FD_TLS_CERT")
	}
	if addr == "" && scheme == "http" {
		return DefaultURL, "기본값 " + DefaultURL, ""
	}
	host, port, err := net.SplitHostPort(firstNonEmpty(addr, ":7420"))
	if err != nil {
		return DefaultURL, "기본값 " + DefaultURL + " (FD_ADDR " + clip(addr, 60) + " 을 읽지 못했다)", ""
	}
	if a, perr := netip.ParseAddr(host); host == "" || (perr == nil && a.IsUnspecified()) {
		host = "127.0.0.1"
	}
	u = scheme + "://" + net.JoinHostPort(host, port)
	return u, "이 머신의 서버 설정(FD_ADDR · FD_TLS)에서 고른 " + u, pinCert
}

func envGet(get func(string) (string, bool), k string) string {
	v, _ := get(k)
	return strings.TrimSpace(v)
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// pinnedTLS 는 인증서 파일의 첫 인증서를 신뢰 앵커로 삼고 그 인증서의 이름으로 검증하는 설정이다. 루프백으로 치는 자기 서버의
// 인증서는 주소(127.0.0.1)와 이름이 안 맞고 자체 서명일 수도 있다 - 그래서 신뢰 앵커와 맞댈 이름만 그 인증서에서 고르고,
// 체인 · 이름 · 기한 · 용도 검증은 그대로 돈다. 다른 인증서를 내는 상대는 거절된다.
func pinnedTLS(certFile string) (*tls.Config, error) {
	raw, err := os.ReadFile(certFile)
	if err != nil {
		return nil, fmt.Errorf("FD_TLS_CERT 를 읽지 못했다: %w", err)
	}
	blk, _ := pem.Decode(raw)
	if blk == nil || blk.Type != "CERTIFICATE" {
		return nil, errors.New("FD_TLS_CERT 에 PEM 인증서가 없다")
	}
	leaf, err := x509.ParseCertificate(blk.Bytes)
	if err != nil {
		return nil, fmt.Errorf("FD_TLS_CERT 의 인증서를 해석하지 못했다: %w", err)
	}
	name := ""
	switch {
	case len(leaf.DNSNames) > 0:
		name = leaf.DNSNames[0]
	case len(leaf.IPAddresses) > 0:
		name = leaf.IPAddresses[0].String()
	default:
		return nil, errors.New("FD_TLS_CERT 의 인증서에 이름(SAN)이 없다 - 이름 없는 인증서는 TLS 검증을 못 지난다")
	}
	roots := x509.NewCertPool()
	roots.AddCert(leaf)
	return &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: roots, ServerName: name}, nil
}

// newHTTPClient 는 클라이언트의 HTTP 한 벌이다. 셋을 늘 건다: 출처를 넘는 리다이렉트 거절(checkRedirect), 루프백 직결
// (proxyUnlessLoopback · loopbackDial), pinCert 가 있으면 그 인증서만 믿기(pinnedTLS).
//
// plainRoute 는 이 클라이언트가 평문 동의로 비밀을 싣는 서버 주소(PlaintextKey 꼴 - plaintextRoute)다. 비면 위 셋뿐이다. 있으면 이
// 클라이언트의 연결 전부가 그 동의의 몫이다(클라이언트는 주소 하나만 치고 다른 출처로 리다이렉트를 안 따라간다):
//   - 환경 프록시(HTTP_PROXY 등)를 아예 안 탄다 - 프록시를 타면 평문 토큰이 프록시까지 망을 건넌다. 출처를 맞대 고르지 않고 통째로
//     끈다 - 맞대기가 전송 층의 꼴(IDNA · 포트 채움)과 어긋나면 그 연결이 말없이 프록시로 가는 열린 쪽이 된다.
//   - 연결마다 실제 상대 주소를 서버와 같은 허용 범위(auth.PlaintextPeerAllowed)로 잰다(plaintextDial). 이름이 범위 밖으로 풀리면
//     잇지 않는다.
//   - 기준 경로 밖 리다이렉트를 안 따라간다(checkRedirectWithin) - 동의는 그 기준 경로까지의 주소에 했다.
//
// ★ 고정 인증서를 못 읽으면 **보내기 전에 거절하는 전송**을 단다(refusingTransport). 고정 없이 기본 신뢰로 돌면 그 주소에서
// 다른 공인 인증서를 내는 상대에도 붙고 토큰을 싣는다 - 사람이 고른 신뢰 앵커가 조용히 사라진다. 사유는 둘째 반환값으로도
// 내 fd doctor 가 주소 출처와 함께 찍는다.
func newHTTPClient(timeout time.Duration, pinCert, plainRoute string) (*http.Client, string) {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.Proxy = proxyUnlessLoopback(http.ProxyFromEnvironment)
	tr.DialContext = loopbackDial(tr.DialContext)
	c := &http.Client{Timeout: timeout, CheckRedirect: checkRedirect, Transport: tr}
	if plainRoute != "" {
		tr.Proxy = nil
		tr.DialContext = plaintextDial(tr.DialContext)
		c.CheckRedirect = checkRedirectWithin(plainRoute)
	}
	if pinCert == "" {
		return c, ""
	}
	cfg, err := pinnedTLS(pinCert)
	if err != nil {
		c.Transport = refusingTransport{reason: err.Error() + " - 지정한 인증서 없이 기본 신뢰로 붙지 않는다. 경로 · 권한을 고쳐라"}
		return c, err.Error()
	}
	tr.TLSClientConfig = cfg
	return c, ""
}

// refusingTransport 는 모든 요청을 망에 내기 전에 거절하는 전송이다. Client.do 가 *url.Error 를 풀어 TransportRefusal 로 낸다 -
// 미도달이 아니라 아웃박스에 안 쌓이고 재생 횟수도 안 먹는다.
type refusingTransport struct{ reason string }

func (t refusingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Body != nil {
		req.Body.Close() // RoundTripper 는 실패해도 본문을 닫는다(net/http 계약)
	}
	return nil, &TransportRefusal{Reason: t.reason}
}

// proxyUnlessLoopback 은 루프백 주소(IsLoopbackHost)로 가는 요청을 프록시에 안 태운다. 그 밖은 base(환경 프록시)가 고른다.
//
// ★ net/http 의 환경 프록시(HTTP_PROXY)는 `localhost` 와 루프백 IP 만 빼고 `localhost.` 같은 표기는 프록시로 보낸다. 이 판정은 그
// 표기도 루프백으로 믿고 토큰을 평문 http 로 싣게 두므로(CredentialTransportRefusal), 프록시를 타면 그 토큰이 프록시까지 망을 평문으로
// 건넌다. 루프백 판정을 두 규칙(net/http 의 것 · 이 파일의 것)에 나눠 두지 않는다 - 루프백이면 늘 곧장 잇는다. 루프백 목적지를 프록시에
// 맡기는 것은 애초에 뜻이 없다(프록시가 자기 머신의 루프백을 친다).
func proxyUnlessLoopback(base func(*http.Request) (*url.URL, error)) func(*http.Request) (*url.URL, error) {
	return func(req *http.Request) (*url.URL, error) {
		if IsLoopbackHost(req.URL.Hostname()) {
			return nil, nil
		}
		return base(req)
	}
}

// loopbackDial 은 이름(`localhost`)으로 적은 루프백 주소를 해석하지 않고 루프백 IP(127.0.0.1, 안 되면 ::1)로 곧장 잇는다. IP 로
// 적은 주소와 다른 이름은 그대로 잇는다.
//
// ★ IsLoopbackHost 는 이름을 보고 루프백이라 믿는다. 이름을 해석에 맡기면 hosts · DNS 가 그 이름을 다른 곳으로 돌릴 때 그 믿음이
// 거짓이 되고, 평문 http 로 실은 토큰이 망을 건넌다. 그래서 연결도 그 믿음대로 루프백 IP 로만 한다.
func loopbackDial(dial func(ctx context.Context, network, addr string) (net.Conn, error)) func(ctx context.Context, network, addr string) (net.Conn, error) {
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(addr)
		if err != nil || !IsLoopbackHost(host) {
			return dial(ctx, network, addr)
		}
		if _, perr := netip.ParseAddr(host); perr == nil {
			return dial(ctx, network, addr)
		}
		var errs []error
		for _, ip := range []string{"127.0.0.1", "::1"} {
			conn, derr := dial(ctx, network, net.JoinHostPort(ip, port))
			if derr == nil {
				return conn, nil
			}
			errs = append(errs, derr)
		}
		return nil, errors.Join(errs...)
	}
}

// plaintextRoute 는 주소 rawURL 의 클라이언트가 평문 동의로 이어야 하는가다 - 동의(consent)가 그 주소를 덮으면 그 동의, 아니면 빈
// 글이다(newHTTPClient 의 plainRoute). 순수 함수다. 동의가 다른 주소의 것이면 길을 안 낸다 - 그 클라이언트는 비밀을 못 싣는다
// (CredentialTransportRefusal 이 같은 맞대기로 거절한다).
func plaintextRoute(rawURL, consent string) string {
	if PlaintextConsentCovers(consent, rawURL) {
		return consent
	}
	return ""
}

// plaintextLookup 은 평문 동의 주소의 이름을 IP 로 푸는 자리다. 시험이 바꾼다(이름이 사설 · 공인 주소로 풀리는 갈래).
var plaintextLookup = func(ctx context.Context, host string) ([]netip.Addr, error) {
	return net.DefaultResolver.LookupNetIP(ctx, "ip", host)
}

// plaintextDial 은 평문 동의 클라이언트의 연결이다: 상대를 IP 로 정한 뒤 서버와 같은 허용 범위(auth.PlaintextPeerAllowed)에 드는 IP 로만
// 잇고, 이은 뒤 실제 상대 주소(RemoteAddr)를 한 번 더 잰다. 범위 밖이면 비밀을 한 바이트도 쓰기 전에 거절한다(TransportRefusal -
// 미도달이 아니다: 아웃박스에 쌓지 않고 재생 횟수도 안 먹는다).
//
// ★ 이름은 이 자리에서 푼다(plaintextLookup). 해석을 전송 층에 맡기면 어느 IP 로 이을지를 이 판정이 못 본다 - 이름이 공인 주소로
// 풀려도 평문 토큰이 그리로 간다(loopbackDial 과 같은 생각). 범위 안 IP 가 여럿이면 차례로 잇고, 범위 밖 IP 에는 연결도 안 연다.
// ★ 이은 뒤의 재기는 이은 상대가 고른 IP 와 다를 수 있는 전송(가로챈 다이얼러 등)을 막는 마지막 겹이다. 이 시점에는 요청 머리도
// 안 썼다.
func plaintextDial(dial func(ctx context.Context, network, addr string) (net.Conn, error)) func(ctx context.Context, network, addr string) (net.Conn, error) {
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, &TransportRefusal{Reason: fmt.Sprintf("평문 동의한 주소의 연결 대상 %q 를 읽지 못했다 - 잇지 않는다", clip(addr, 120)), AtDial: true}
		}
		ips := []netip.Addr{}
		if a, perr := netip.ParseAddr(host); perr == nil {
			ips = append(ips, a)
		} else if ips, err = plaintextLookup(ctx, host); err != nil {
			return nil, err // 이름을 못 풀었다 - 보내기 전의 미도달이다
		}
		var errs []error
		var outside []string
		for _, ip := range ips {
			if !auth.PlaintextPeerAllowed(ip) {
				outside = append(outside, ip.String())
				continue
			}
			conn, derr := dial(ctx, network, net.JoinHostPort(ip.String(), port))
			if derr != nil {
				errs = append(errs, derr)
				continue
			}
			if peer, ok := connPeer(conn); !ok || !auth.PlaintextPeerAllowed(peer) {
				conn.Close()
				return nil, &TransportRefusal{Reason: fmt.Sprintf("평문 동의한 주소(%s)의 실제 연결 상대가 사설 범위 밖이다(%s) - "+
					"자격증명을 싣지 않는다", clip(addr, 120), clip(peerText(peer, ok), 60)), AtDial: true}
			}
			return conn, nil
		}
		if len(errs) == 0 {
			return nil, &TransportRefusal{Reason: fmt.Sprintf("평문 동의한 주소(%s)가 사설 범위(루프백 · 사설 IPv4 · 링크 로컬 · 100.64/10 · "+
				"IPv6 ULA) 밖으로 풀렸다(%s) - 자격증명을 평문으로 그리로 보내지 않는다. 이름이 공인 주소로 풀리면 사설 IP 로 적거나 "+
				"서버를 https 로 열어라", clip(addr, 120), clip(strings.Join(outside, ", "), 120)), AtDial: true}
		}
		return nil, errors.Join(errs...)
	}
}

func peerText(a netip.Addr, ok bool) string {
	if !ok {
		return "못 읽음"
	}
	return a.String()
}

// connPeer 는 이은 연결의 상대 IP 다. 못 읽으면 거짓이다.
func connPeer(conn net.Conn) (netip.Addr, bool) {
	if conn.RemoteAddr() == nil {
		return netip.Addr{}, false
	}
	ap, err := netip.ParseAddrPort(conn.RemoteAddr().String())
	if err != nil {
		return netip.Addr{}, false
	}
	return ap.Addr(), true
}
