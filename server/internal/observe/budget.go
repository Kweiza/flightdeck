package observe

import "time"

// 목적지 단위 공유 예산: 그 서버(목적지)로 가는 모든 관측(훅 자식 · 동기 · CLI · agent)이 한 버킷을 쓴다. 서버의 기기당 한도(분당 30 · 순간 10)
// 아래다. 훅 · agent 계기는 버킷이 반 넘게 비면 양보한다 - 사람이 부른 관측과 요청 전 동기 관측의 몫을 남긴다.
const (
	budgetPerMinute = 24
	budgetBurst     = 8
	budgetHookFloor = 4 // 훅은 남은 토큰이 이보다 적으면 양보한다
)

// Bucket 은 토큰 버킷 상태다(server-v1.json 에 남는다).
type Bucket struct {
	Tokens float64   `json:"tokens"`
	At     time.Time `json:"at"`
}

// refill 은 now 까지 채운 버킷이다. 순수 함수다. 처음(At 영값)이면 가득이다. 시계가 뒤로 가면 채우지 않는다.
func (b Bucket) refill(now time.Time) Bucket {
	if b.At.IsZero() {
		return Bucket{Tokens: budgetBurst, At: now}
	}
	if d := now.Sub(b.At); d > 0 {
		b.Tokens = min(budgetBurst, b.Tokens+d.Minutes()*budgetPerMinute)
		b.At = now
	}
	return b
}

// Allow 는 지금 하나를 쓸 수 있는가다(차감하지 않는다). yield(훅 · agent 계기)면 양보 문턱까지만.
func (b Bucket) Allow(now time.Time, yield bool) bool {
	b = b.refill(now)
	if yield {
		return b.Tokens >= budgetHookFloor
	}
	return b.Tokens >= 1
}

// Take 는 하나를 차감한 버킷이다(Allow 를 지난 뒤 부른다).
func (b Bucket) Take(now time.Time) Bucket {
	b = b.refill(now)
	b.Tokens = max(0, b.Tokens-1)
	return b
}
