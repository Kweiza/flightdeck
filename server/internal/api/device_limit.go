package api

import (
	"net/http"
	"sync"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/store"
)

// 기기 코드 흐름의 자격증명 이전 한도(설계 「REST `/api/v1/` — 정본」 · 계정 단계).
//
// ★ 코드 내기 · 토큰 교환은 아무나 부르는 길이고 둘 다 원장 쓰기 Tx 를 연다. 그래서 둘 다 **Tx 를 열기 전에** 메모리에서 거른다:
//   - 코드 내기는 요청자(requesterKey)마다 발급 한도(deviceIssuePerMinute)를 두고, 그 위에 서버 전체의 발급 속도 상한
//     (deviceIssueGlobalPerMinute)을 둔다 - 운영자가 일반 한도(RatePerMinute)를 꺼도 늘 켜져 있다. 원장은 요청자마다 대기 코드 수를
//     자르고(store 의 devicePendingPerRequester - 넘으면 **그 요청자의** 오래된 코드를 밀어낸다), 전역 대기 상한(devicePendingMax)에
//     닿으면 남의 코드를 밀지 않고 거절한다. 요청자 하나가 남의 대기 코드를 밀어내는 길이 없다.
//   - 교환은 코드마다 폴링 간격을 잰다. 간격보다 잦으면 slow_down 이다(RFC 8628) - CLI 는 간격을 늘린다.
//
// ★ 요청자는 클라이언트 주소다(auth.ClientAddr): 연결이 신뢰 프록시(FD_TLS=proxy 의 FD_TRUSTED_PROXY)에서 왔을 때만 그 프록시가
// 덧붙인 X-Forwarded-For 를 믿는다 - 앞선 판은 연결 주소만 보아 프록시 뒤에서 모든 사용자가 프록시 주소 한 키를 나눠 썼다(한 사람이
// 한도를 다 쓰면 남의 첫 로그인도 429). 키는 IPv4 주소 하나, IPv6 /64 다(auth.RequesterKey) - 앞선 판은 IPv6 주소 하나를 키로 두어
// 주소를 바꿔 가며 한도를 피했다.

// deviceIssuePerMinute · deviceIssueBurst 는 요청자 하나의 코드 내기 한도다. 사람 하나가 fd login 을 몇 번 다시 하는 데는 넉넉하다.
const (
	deviceIssuePerMinute = 10
	deviceIssueBurst     = 5
)

// deviceIssueGlobalPerMinute · deviceIssueGlobalBurst 는 서버 전체의 코드 내기 속도 상한이다. 요청자 키를 많이 가진 쪽(주소가 많은
// 쪽)도 원장의 쓰기 Tx 를 이 속도 넘게는 못 연다. 한 원장의 사람들이 동시에 로그인하는 데는 넉넉하다.
const (
	deviceIssueGlobalPerMinute = 120
	deviceIssueGlobalBurst     = 30
)

// requesterKey 는 이 요청의 요청자 키다(한도의 키이자 원장의 requested_ip - 승인 화면이 보인다). 자격증명 이전 표면의 시도 한도
// (attemptGate)도 같은 키를 쓴다 - 요청자를 가르는 규칙이 표면마다 갈리지 않게.
func requesterKey(r *http.Request, p auth.TLSPolicy) string {
	return auth.RequesterKey(auth.ClientAddr(r.RemoteAddr, r.Header.Values("X-Forwarded-For"), p))
}

// devicePollMinGap 은 같은 코드의 교환 요청 사이 최소 간격이다. 알린 간격(store.DeviceCodeInterval)보다 조금 짧게 둔다 - CLI 는 간격만큼
// 자고 부르므로 그 사이가 늘 간격 이상이지만, 시계 · 전송 흔들림에 정직한 CLI 가 걸리지 않게.
const devicePollMinGap = store.DeviceCodeInterval - time.Second

// devicePollMax 는 폴링 기록이 쥐는 코드 수의 상한이다. 넘으면 수명(store.DeviceCodeTTL)이 지난 기록부터 걷고, 그래도 넘으면 통째로
// 비운다 - 이 기록은 Tx 앞의 거름일 뿐이라 비워도 정직한 CLI 의 결과는 같다(원장의 술어가 판정이다).
const devicePollMax = 10000

// JudgeDevicePoll 은 같은 코드의 교환 요청을 지금 받아도 되는가다. 순수 함수다. seen 이 거짓이면(처음 묻는다) 늘 받는다.
func JudgeDevicePoll(last time.Time, seen bool, now time.Time) bool {
	return !seen || now.Sub(last) >= devicePollMinGap
}

// devicePollGate 는 코드(code_hash)마다 마지막으로 받은 교환 요청의 때다.
type devicePollGate struct {
	mu   sync.Mutex
	last map[string]time.Time
}

func newDevicePollGate() *devicePollGate { return &devicePollGate{last: map[string]time.Time{}} }

// allow 는 그 코드의 교환 요청을 받을지 보고, 받으면 그 때를 적는다. 거절한 요청은 안 적는다 - 다음 요청이 간격을 지키면 받는다.
func (g *devicePollGate) allow(key string, now time.Time) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	last, seen := g.last[key]
	if !JudgeDevicePoll(last, seen, now) {
		return false
	}
	g.last[key] = now
	if len(g.last) > devicePollMax {
		for k, t := range g.last {
			if now.Sub(t) > store.DeviceCodeTTL {
				delete(g.last, k)
			}
		}
		if len(g.last) > devicePollMax {
			g.last = map[string]time.Time{key: now}
		}
	}
	return true
}
