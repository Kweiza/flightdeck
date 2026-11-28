package api

import (
	"sync"
	"time"

	"github.com/kweiza/flightdeck/internal/store"
)

// 기기 코드 흐름의 자격증명 이전 한도(설계 「REST `/api/v1/` — 정본」 · 계정 단계).
//
// ★ 코드 내기 · 토큰 교환은 아무나 부르는 길이고 둘 다 원장 쓰기 Tx 를 연다. 그래서 둘 다 **Tx 를 열기 전에** 메모리에서 거른다:
//   - 코드 내기는 요청자(원격 주소)마다 발급 한도(deviceIssuePerMinute)를 둔다 - 운영자가 일반 한도(RatePerMinute)를 꺼도 늘 켜져 있다.
//     원장의 전역 대기 상한(store 의 devicePendingMax)은 거절하지 않고 오래된 코드를 밀어낸다 - 그래서 요청자 하나가 상한을 채워
//     남의 로그인을 막으려면 이 한도를 넘어야 한다.
//   - 교환은 코드마다 폴링 간격을 잰다. 간격보다 잦으면 slow_down 이다(RFC 8628) - CLI 는 간격을 늘린다.
//
// 원격 주소는 연결의 주소(RemoteAddr)다. 신뢰 프록시 뒤에 두면 모든 요청이 프록시 주소 하나로 보여 이 한도가 전역 한도가 된다 -
// 프록시 뒤 운영의 남은 일이다.

// deviceIssuePerMinute · deviceIssueBurst 는 요청자 하나의 코드 내기 한도다. 사람 하나가 fd login 을 몇 번 다시 하는 데는 넉넉하다.
const (
	deviceIssuePerMinute = 10
	deviceIssueBurst     = 5
)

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
