package main

import (
	"errors"
	"fmt"
	"io"
	"net/netip"
	"net/url"
	"os"
	"strings"
	"sync"

	"github.com/kweiza/flightdeck/internal/auth"
)

// 평문 동의 - 루프백 밖 평문 http 서버(FD_TLS=plaintext-private)에 비밀을 싣기 전에 이 기기가 그 주소 하나에 한 허락이다.
//
// ★ 묻는 자리는 사람이 부르는 둘뿐이다(fd login · fd setup). 훅 · MCP · 아웃박스 재생은 묻지 않고 설정의 기록만 읽는다
// (ResolveEndpointFor → Client.PlaintextConsent). 서버가 /healthz 로 알리는 전송 모드는 근거로 쓰지 않는다 - 평문이면 그 응답도
// 끼어든 쪽이 지어 낼 수 있다(표시에만 쓴다 - RenderHealth).
// ★ 허락은 주소 하나(PlaintextKey - 호스트 · 포트 · 기준 경로)의 것이다. FD_URL · 초대 링크 · 리다이렉트가 다른 주소를 가리키면 그 주소의
// 허락이 없으니 다시 묻거나 거절한다. 옛 탈출구(FD_INSECURE_HTTP=1)는 묻지도 적지도 않는다(동작 그대로 - 영구 허락으로 바꾸지 않는다).

// allowHTTPUsage 는 fd login · fd setup 의 --allow-http-to 도움말이다.
const allowHTTPUsage = "루프백 밖 평문 http 서버에 이 주소로만 비밀을 보낸다고 미리 허락한다(비대화형 - 터미널이면 묻는다). 값은 그 서버 " +
	"주소 그대로다(예: http://192.168.1.10:7420). 허락은 그 서버 항목에 적힌다 - 호스트 · 포트 · 기준 경로가 바뀌면 다시 묻는다"

// consentTerminal 은 표준 입력이 사람이 답할 터미널인가다. 시험이 바꾼다(문자 장치에서 답을 읽는 갈래).
var consentTerminal = readerIsTerminal

// plaintextAsk 는 평문 동의 관문(askPlaintext)의 답이다.
type plaintextAsk struct {
	// Consent 는 이 실행이 그 주소로 비밀을 싣는 근거인 동의다(PlaintextKey 꼴). 비면 동의 없이 간다 - 동의가 필요 없는 주소(https ·
	// 루프백)이거나 옛 탈출구(FD_INSECURE_HTTP=1)다.
	Consent string
	// Record 는 이 실행에서 새로 받은 허락이라 설정에 적는가다.
	Record bool
}

// noPlaintextConsent 는 동의가 필요한 주소인데 허락을 못 받았다는 것이다(터미널이 아니다 · 사람이 거절했다 · 적을 수 없는 주소다).
// fd login 은 선다. fd setup 은 주소를 저장하되 동의는 안 적고 이 사유를 알린다(그 주소로는 자격증명이 안 실린다).
type noPlaintextConsent struct{ Reason string }

func (e *noPlaintextConsent) Error() string { return e.Reason }

// askPlaintext 는 target 으로 비밀을 처음 보내기 전의 평문 동의 관문이다. flag · flagGiven 은 --allow-http-to 의 값과 그 플래그를 명령줄에
// 적었는가다(빈 값이어도 참 - 「명시했지만 빈 값」은 거절이다). cfg 는 지금 설정이다(살아 있는 동의를 본다).
//
// 차례: --allow-http-to(글자 그대로 그 주소일 때만 받아 적는다) → 동의가 필요 없는 주소 → 설정의 살아 있는 동의 → 옛 탈출구 →
// 터미널이면 주소를 보이고 묻는다 → 아니면 거절. 묻는 화면 · 거절 글은 주소만 싣는다(비밀을 싣지 않는다).
func (a *App) askPlaintext(out io.Writer, cfg Config, target, flag string, flagGiven bool) (plaintextAsk, error) {
	need := NeedsPlaintextConsent(target)
	key, keyOK := PlaintextKey(target)
	outside := plaintextLiteralOutside(target)
	if flagGiven {
		fk, fok := PlaintextKey(flag)
		switch {
		case strings.TrimSpace(flag) == "":
			return plaintextAsk{}, fmt.Errorf("--%s 에 빈 값을 줬다 - 허락할 서버 주소를 그대로 준다", AllowHTTPFlag)
		case !need:
			return plaintextAsk{}, fmt.Errorf("--%s 를 줬지만 이 서버 주소(%s)는 루프백 밖 평문 http 가 아니다(https · 루프백은 허락이 "+
				"필요 없다) - 빼라", AllowHTTPFlag, clip(target, 160))
		case !keyOK:
			return plaintextAsk{}, errors.New(plaintextRefusal(target))
		case outside != "":
			return plaintextAsk{}, errors.New(outside)
		case !fok || fk != key:
			return plaintextAsk{}, fmt.Errorf("--%s 의 주소(%s)가 이 서버 주소(%s)와 다르다 - 호스트 · 포트 · 기준 경로까지 글자 그대로 "+
				"같은 주소만 허락한다", AllowHTTPFlag, clip(strings.TrimSpace(flag), 160), key)
		}
		return plaintextAsk{Consent: key, Record: true}, nil
	}
	if !need {
		return plaintextAsk{}, nil
	}
	if pc, ok := cfg.PlaintextConsentAt(target); ok {
		return plaintextAsk{Consent: pc.URL}, nil
	}
	if a.cli.AllowInsecureHTTP {
		return plaintextAsk{}, nil // 옛 탈출구 - 동작 그대로(묻지도 적지도 않는다)
	}
	if !keyOK {
		return plaintextAsk{}, &noPlaintextConsent{Reason: plaintextRefusal(target)}
	}
	if outside != "" {
		return plaintextAsk{}, &noPlaintextConsent{Reason: outside}
	}
	nonInteractive := &noPlaintextConsent{Reason: fmt.Sprintf("이 서버(%s)는 암호화 없는 평문 http 인데 이 기기의 평문 동의가 없다 - "+
		"비밀을 보내기 전에 선다. 터미널에서 다시 하면 주소를 보이고 묻는다(비대화형은 --%s %s). 서버를 https 로 열 수 있으면 그쪽이 낫다",
		key, AllowHTTPFlag, key)}
	if a.stdin == nil || !consentTerminal(a.stdin) {
		return plaintextAsk{}, nonInteractive
	}
	switch promptPlaintext(out, a.stdin, key) {
	case answerYes:
		return plaintextAsk{Consent: key, Record: true}, nil
	case answerNone:
		// 한 바이트도 못 읽고 입력이 끝났다 - 사람이 거절한 것이 아니라 답할 사람이 없다(/dev/null 같은 문자 장치). 비대화형 처방을 낸다.
		return plaintextAsk{}, nonInteractive
	}
	return plaintextAsk{}, &noPlaintextConsent{Reason: fmt.Sprintf("평문 전송을 허락하지 않았다 - 이 주소(%s)로는 비밀을 보내지 않는다", key)}
}

// plaintextLiteralOutside 는 주소의 호스트가 사설 범위(auth.PlaintextPeerAllowed) 밖 IP 리터럴이면 그 사유다(빈 글이면 이름이거나 범위 안
// IP). 순수 함수다. 그런 주소에는 동의를 묻지도 적지도 않는다 - 연결마다의 판정(plaintextDial)이 어차피 잇지 않으므로 적은 동의는 쓸 데가
// 없고, 사람에게 공인 주소로의 평문 전송을 허락하라고 묻는 꼴이 된다.
func plaintextLiteralOutside(target string) string {
	u, err := url.Parse(strings.TrimSpace(target))
	if err != nil {
		return ""
	}
	ip, err := netip.ParseAddr(u.Hostname())
	if err != nil || auth.PlaintextPeerAllowed(ip) {
		return ""
	}
	return fmt.Sprintf("이 서버 주소(%s)는 사설 범위(루프백 · 사설 IPv4 · 링크 로컬 · 100.64/10 · IPv6 ULA) 밖 IP 다 - 평문 전송을 허락할 수 "+
		"없다. 서버를 https 로 열고(FD_TLS=files · proxy) 주소를 https:// 로 바꿔라", clip(u.Host, 120))
}

// plaintextAnswer 는 묻는 화면의 답이다.
type plaintextAnswer int

const (
	answerNo   plaintextAnswer = iota // 거절 - 빈 줄 · y/yes 가 아닌 글
	answerYes                         // y · yes(대소문자 무관)
	answerNone                        // 한 바이트도 못 읽고 입력이 끝났다(EOF) - 답할 사람이 없다
)

// promptPlaintext 는 터미널에 그 주소를 보이고 허락을 묻는다. y · yes(대소문자 무관)만 허락이다 - 빈 줄 · 그 밖은 거절, 한 바이트도 못
// 읽은 EOF 는 답 없음이다. 한 줄만 읽는다(그 뒤를 버퍼에 삼키지 않는다).
//
// ★ 묻는 글을 다 쓴 뒤 out 을 비운다(Flush 가 있으면). 영어 모드의 출력은 줄 단위 번역 writer(lang.LineWriter)라 줄바꿈 없는 질문 줄
// `[y/N]:` 을 답이 올 때까지 쥐고 있다 - 사람은 질문 없이 멈춘 터미널을 본다.
func promptPlaintext(out io.Writer, in io.Reader, key string) plaintextAnswer {
	fmt.Fprintf(out, "이 서버는 암호화 없는 평문 http 다: %s\n"+
		"허락하면 이 주소로 기기 토큰 · 로그인 코드 · 초대 토큰이 평문으로 간다. 같은 망에서 엿듣거나 끼어드는 쪽은 그것을 읽고 바꿀 수 있다.\n"+
		"연결마다 실제 상대 주소가 사설 범위(루프백 · 사설 IPv4 · 링크 로컬 · 100.64/10 · IPv6 ULA)일 때만 보내고, 환경 프록시는 안 탄다.\n"+
		"이 주소에만 평문 전송을 허락하나? 허락하면 이 기기의 설정에 이 주소를 적는다(주소가 바뀌면 다시 묻는다) [y/N]: ", key)
	if f, ok := out.(interface{ Flush() error }); ok {
		_ = f.Flush()
	}
	var line []byte
	read := 0
	b := make([]byte, 1)
	for len(line) < 64 {
		n, err := in.Read(b)
		read += n
		if n == 1 {
			if b[0] == '\n' {
				break
			}
			line = append(line, b[0])
		}
		if err != nil {
			break
		}
	}
	fmt.Fprintln(out)
	switch strings.ToLower(strings.TrimSpace(string(line))) {
	case "y", "yes":
		return answerYes
	}
	if read == 0 {
		return answerNone
	}
	return answerNo
}

// PlaintextConsentLines 는 fd doctor 의 「이 기기의 평문 동의」 줄이다. 순수 함수다. rawURL 은 지금 요청이 가는 주소, pc 는 그 주소의 살아
// 있는 동의(영값이면 없다 - Endpoint.PlaintextConsent), insecureEnv 는 옛 탈출구가 켜졌는가다.
func PlaintextConsentLines(rawURL string, pc PlaintextConsent, insecureEnv bool) []string {
	var lines []string
	key, keyOK := PlaintextKey(rawURL)
	switch {
	case !NeedsPlaintextConsent(rawURL):
		lines = append(lines, "  평문 동의 필요 없음 (https · 루프백 주소)")
	case pc.URL != "" && PlaintextConsentCovers(pc.URL, rawURL):
		lines = append(lines, fmt.Sprintf("  평문 동의 있음 · %s (서버 항목 %s · %s 에 적음) - 연결마다 실제 상대 주소가 사설 범위일 때만 "+
			"자격증명을 싣고 환경 프록시를 안 탄다", pc.URL, clip(pc.Server, 64), pc.At.Local().Format("2006-01-02 15:04")))
	case !keyOK:
		lines = append(lines, "  평문 동의 없음 · 이 주소는 평문 동의를 적을 수 없다(호스트를 ASCII 이름이나 IP 로 적어라)")
	case insecureEnv:
		// ★ 처방은 변수가 켜진 채로도 동의가 적히는 길만 말한다 - 묻는 화면(fd login <주소>)은 탈출구가 켜져 있으면 묻지도 적지도 않는다.
		// --allow-http-to 갈래는 탈출구 판정보다 앞이라 적힌다(askPlaintext). 적은 뒤에 변수를 지운다.
		lines = append(lines, fmt.Sprintf("  평문 동의 없음 · %s - 옛 탈출구 %s=1 로 싣는다(모든 주소 · 범위 판정 없음 · 환경 프록시를 탄다). "+
			"이 주소만 허락하려면 fd setup --%s %s(첫 서버 항목이면 다시 로그인하지 않는다) 또는 fd login %s --%s %s 로 동의를 적은 뒤 그 "+
			"변수를 지워라", key, InsecureHTTPEnv, AllowHTTPFlag, key, key, AllowHTTPFlag, key))
	default:
		lines = append(lines, fmt.Sprintf("  평문 동의 없음 · %s - 이 주소로는 자격증명을 싣지 않는다. fd login %s 가 터미널에서 묻는다"+
			"(비대화형은 --%s %s)", key, key, AllowHTTPFlag, key))
	}
	if insecureEnv {
		lines = append(lines, fmt.Sprintf("  ! %s=1 이 켜져 있다 - 루프백 밖 평문 http 주소 어디로든 토큰을 싣는 옛 탈출구다(평문 동의로 "+
			"바뀌지 않는다). 쓰지 않으면 지워라", InsecureHTTPEnv))
	}
	return lines
}

// transportRefusedMetric 은 서버 /metrics 의 전송 거절 계수 줄의 머리다(api.RenderMetrics 와 같은 글자 - 시험이 맞댄다).
const transportRefusedMetric = `flightdeck_transport_refused_total{reason="`

// RenderTransportRefusals 는 서버 /metrics 본문에서 전송 거절 수를 이유 코드(auth.TransportCodes)마다 한 줄로 낸다. 순수 함수다. 이유
// 이름 · 차례는 서버의 표 하나를 그대로 쓴다(새로 짓지 않는다). 그 줄이 하나도 없으면 옛 판이다.
func RenderTransportRefusals(body string, err error) string {
	if err != nil {
		return "  전송 거절 수  못 읽었다 - " + diagOf(err)
	}
	got := map[string]string{}
	for _, lc := range labeledCounts(body, transportRefusedMetric) {
		got[lc[0]] = lc[1]
	}
	var parts []string
	for _, code := range auth.TransportCodes() {
		if n, ok := got[code]; ok {
			parts = append(parts, code+" "+digitsOr(n))
		}
	}
	if len(parts) == 0 {
		return "  전송 거절 수  서버가 안 낸다(옛 판)"
	}
	return "  전송 거절 수  " + strings.Join(parts, " · ") + "  (서버가 뜬 뒤 - peer_outside 가 0 이 아니면 범위 밖에서 이 포트에 닿았다)"
}

// transportModeLine 은 fd doctor 서버 절의 전송 모드 줄이다. 순수 함수다. 값은 서버가 /healthz 로 말한 것 그대로다(이 기기가 자격증명을
// 싣는 근거가 아니다 - 그것은 평문 동의다). 평문을 알리는 판정은 화면과 같은 하나(auth.PlaintextOnScreens)다. 옛 서버는 그 칸을 안 낸다.
//
// ★ 서버가 준 글을 그대로 찍지 않는다 - 평문이면 끼어든 쪽이 그 칸에 제어 문자 · 엉뚱한 글을 넣어 진단을 꾸밀 수 있다. auth 가 아는
// 전송 값(auth.KnownTLSMode)만 찍고, 나머지는 「알 수 없는 값」이다.
func transportModeLine(tls string) string {
	switch {
	case strings.TrimSpace(tls) == "":
		return "전송 모드 미확인 (옛 서버는 이 칸을 안 낸다)"
	case !auth.KnownTLSMode(tls):
		return "전송 모드 알 수 없는 값 (서버가 이 fd 가 모르는 값을 냈다 - 서버나 fd 의 판이 다르거나 응답이 바뀌었다)"
	case auth.PlaintextOnScreens(auth.TLSPolicy{Mode: auth.TLSMode(tls)}):
		return "전송 모드 " + tls + " (서버가 말한 값) - 평문 사설망이다: 토큰 · 쿠키 · 암호가 암호화 없이 지난다. 이 기기가 " +
			"자격증명을 싣는지는 이 값이 아니라 평문 동의가 정한다"
	}
	return "전송 모드 " + tls + " (서버가 말한 값)"
}

// digitsOr 는 서버가 준 수 칸이 ASCII 숫자뿐이면 그대로, 아니면 「?」다. 순수 함수다(진단에 서버 글을 싣지 않는다 - transportModeLine).
func digitsOr(n string) string {
	if n == "" || len(n) > 20 {
		return "?"
	}
	for i := 0; i < len(n); i++ {
		if n[i] < '0' || n[i] > '9' {
			return "?"
		}
	}
	return n
}

// consentWatch 는 설정 파일에서 읽은 평문 동의가 아직 살아 있는지를 보낼 때마다 다시 재는 자리다. 기동 때 읽은 동의를 끝까지 쓰면 오래
// 도는 프로세스(떠 있는 MCP)는 사람이 동의 파일을 지워 허락을 거둔 뒤에도 그 주소로 토큰을 싣는다.
//
// ★ 싼 길: 세 파일(config.json · servers.json · plaintext-consent.json - 동의가 살아 있는지를 정하는 전부, PlaintextConsentAt)의 지문(있음 ·
// 크기 · 수정 시각 · 권한)이 마지막으로 읽은 때와 같으면 그때 읽은 설정을 다시 쓰고, 다르면 다시 읽는다. 지문을 읽기 **전에** 떠서, 뜬
// 뒤 읽기 전에 바뀐 파일은 다음 요청의 지문이 달라 다시 읽힌다. 권한도 지문에 넣는다 - 그룹 · 남이 쓸 수 있게 바뀐 동의 파일은 근거가
// 아니다(readConfig).
type consentWatch struct {
	path string
	mu   sync.Mutex
	seen string // 마지막으로 읽은 때의 지문(빈 글이면 아직 안 읽었다)
	cfg  Config
}

func newConsentWatch(configPath string) *consentWatch { return &consentWatch{path: configPath} }

// Covers 는 지금 설정 파일에서 consent 가 rawURL 의 살아 있는 동의인가다.
func (w *consentWatch) Covers(rawURL, consent string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if fp := consentFilesStamp(w.path); w.seen == "" || fp != w.seen {
		w.cfg, _, _, _ = readConfig(w.path)
		w.seen = fp
	}
	pc, ok := w.cfg.PlaintextConsentAt(rawURL)
	return ok && pc.URL == consent
}

// consentFilesStamp 는 동의가 살아 있는지를 정하는 세 파일의 지문이다. 빈 글이 아니다(아직 안 읽음과 가른다).
func consentFilesStamp(configPath string) string {
	var b strings.Builder
	for _, p := range []string{configPath, ServersPath(configPath), PlaintextConsentPath(configPath)} {
		fi, err := os.Stat(p)
		switch {
		case os.IsNotExist(err):
			b.WriteString("-|")
		case err != nil:
			b.WriteString("?" + err.Error() + "|")
		default:
			fmt.Fprintf(&b, "%d:%d:%o|", fi.Size(), fi.ModTime().UnixNano(), fi.Mode())
		}
	}
	return b.String()
}

// liveConsent 는 이 요청이 근거로 쓸 평문 동의다. 설정 파일에서 읽은 동의(consentWatch 가 있다)로 이 주소에 보내려 하면 그 동의가 아직
// 살아 있는지 다시 잰다 - 거뒀으면 빈 글이라 판정(CredentialTransportRefusal)이 보내기 전에 거절한다. 동의가 이 주소를 덮지 않으면 잴
// 것이 없다(그대로 거절되거나 동의가 필요 없다).
func (c *Client) liveConsent() string {
	if c.PlaintextConsent == "" || c.consentWatch == nil || !PlaintextConsentCovers(c.PlaintextConsent, c.URL) {
		return c.PlaintextConsent
	}
	if !c.consentWatch.Covers(c.URL, c.PlaintextConsent) {
		return ""
	}
	return c.PlaintextConsent
}
