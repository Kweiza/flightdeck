package main

import (
	"errors"
	"fmt"
	"io"
	"strings"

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
	if a.stdin == nil || !consentTerminal(a.stdin) {
		return plaintextAsk{}, &noPlaintextConsent{Reason: fmt.Sprintf("이 서버(%s)는 암호화 없는 평문 http 인데 이 기기의 평문 동의가 없다 - "+
			"비밀을 보내기 전에 선다. 터미널에서 다시 하면 주소를 보이고 묻는다(비대화형은 --%s %s). 서버를 https 로 열 수 있으면 그쪽이 낫다",
			key, AllowHTTPFlag, key)}
	}
	if !promptPlaintext(out, a.stdin, key) {
		return plaintextAsk{}, &noPlaintextConsent{Reason: fmt.Sprintf("평문 전송을 허락하지 않았다 - 이 주소(%s)로는 비밀을 보내지 않는다", key)}
	}
	return plaintextAsk{Consent: key, Record: true}, nil
}

// promptPlaintext 는 터미널에 그 주소를 보이고 허락을 묻는다. y · yes(대소문자 무관)만 허락이다 - 빈 줄 · EOF · 그 밖은 거절이다.
// 한 줄만 읽는다(그 뒤를 버퍼에 삼키지 않는다).
func promptPlaintext(out io.Writer, in io.Reader, key string) bool {
	fmt.Fprintf(out, "이 서버는 암호화 없는 평문 http 다: %s\n"+
		"허락하면 이 주소로 기기 토큰 · 로그인 코드 · 초대 토큰이 평문으로 간다. 같은 망에서 엿듣거나 끼어드는 쪽은 그것을 읽고 바꿀 수 있다.\n"+
		"연결마다 실제 상대 주소가 사설 범위(루프백 · 사설 IPv4 · 링크 로컬 · 100.64/10 · IPv6 ULA)일 때만 보내고, 환경 프록시는 안 탄다.\n"+
		"이 주소에만 평문 전송을 허락하나? 허락하면 이 기기의 설정에 이 주소를 적는다(주소가 바뀌면 다시 묻는다) [y/N]: ", key)
	var line []byte
	b := make([]byte, 1)
	for len(line) < 64 {
		n, err := in.Read(b)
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
		return true
	}
	return false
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
		lines = append(lines, fmt.Sprintf("  평문 동의 없음 · %s - 옛 탈출구 %s=1 로 싣는다(모든 주소 · 범위 판정 없음 · 환경 프록시를 탄다). "+
			"이 주소만 허락하려면 fd login %s 뒤 그 변수를 지워라", key, InsecureHTTPEnv, key))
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
	for _, code := range auth.TransportCodes {
		if n, ok := got[code]; ok {
			parts = append(parts, code+" "+clip(n, 20))
		}
	}
	if len(parts) == 0 {
		return "  전송 거절 수  서버가 안 낸다(옛 판)"
	}
	return "  전송 거절 수  " + strings.Join(parts, " · ") + "  (서버가 뜬 뒤 - peer_outside 가 0 이 아니면 범위 밖에서 이 포트에 닿았다)"
}

// transportModeLine 은 fd doctor 서버 절의 전송 모드 줄이다. 순수 함수다. 값은 서버가 /healthz 로 말한 것 그대로다(이 기기가 자격증명을
// 싣는 근거가 아니다 - 그것은 평문 동의다). 평문을 알리는 판정은 화면과 같은 하나(auth.PlaintextOnScreens)다. 옛 서버는 그 칸을 안 낸다.
func transportModeLine(tls string) string {
	switch {
	case strings.TrimSpace(tls) == "":
		return "전송 모드 미확인 (옛 서버는 이 칸을 안 낸다)"
	case auth.PlaintextOnScreens(auth.TLSPolicy{Mode: auth.TLSMode(tls)}):
		return "전송 모드 " + clip(tls, 40) + " (서버가 말한 값) - 평문 사설망이다: 토큰 · 쿠키 · 암호가 암호화 없이 지난다. 이 기기가 " +
			"자격증명을 싣는지는 이 값이 아니라 평문 동의가 정한다"
	}
	return "전송 모드 " + clip(tls, 40) + " (서버가 말한 값)"
}
