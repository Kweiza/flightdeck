package api

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
)

// 자격증명 이전 표면의 시도 한도 - 화면 로그인(로그인 코드 · 암호 · 서버 토큰), 초대 가입, 암호 정하기, 기기 승인 화면의 코드
// 입력(설계 「관리자 화면」 · 시도 제한).
//
// ★ 한도가 셋 겹이다. 버킷 하나를 먼저 온 순서로 나눠 쓰면(FCFS) 요청을 쏟는 한 쪽이 모든 사람의 로그인을 막는다. 그래서:
//   - 요청자마다(requesterKey - 기기 코드 흐름과 같은 키): 한 주소가 쓸 수 있는 시도 수. 맨 먼저 잰다 - 한 요청자가 아래 두 겹을
//     비우지 못하게.
//   - 대상마다(로그인 이름 · 계정): 주소를 많이 가진 쪽이 한 계정의 암호를 주소마다 나눠 맞춰 보지 못하게.
//   - 서버 전체의 비용 예산: 원장 조회 속도와, argon2 를 동시에 도는 수(attemptHashSlots)와 그 자리를 기다리는 수
//     (attemptHashWaiters)의 상한. 조회 예산은 **선착순이 아니다** - 바닥나면 무거운 요청자부터 거절하고, 요청자마다 작은 몫
//     (attemptReservePerMinute)은 남긴다(allow 의 ★). 몫도 서버 전체 상한(attemptReserveTotalPerMinute) 안에서 나눈다 - 그래서
//     서버 전체의 조회는 두 예산의 합을 못 넘는다. argon2 는 몫과 상관없이 자리 수가 상한이다(CPU · 메모리).
//   - 버킷 수 상한(attemptBucketMax): 키를 바꿔 가며 부르는 쪽이 한도 기록으로 메모리를 무한히 쓰지 못하게(limiter.max). 넘치면
//     새 키를 거절하지 않고 가장 덜 쓴 버킷을 내보낸다 - 상한을 채운 쪽이 남의 첫 시도를 막지 못하게.
//
// ★ 거절은 한 문장 하나다(attemptRefusal). 어느 겹에서 막혔는지를 가르면 그 계정이 있는지 · 누가 시도 중인지가 샌다.

const (
	// 요청자 하나의 시도 한도다. 사람이 암호를 몇 번 틀리고 다시 치는 데는 넉넉하다.
	attemptPerMinute = 10
	attemptBurst     = 10
	// 대상(로그인 이름 · 계정) 하나의 시도 한도다.
	attemptTargetPerMinute = 10
	attemptTargetBurst     = 10
	// 서버 전체의 시도(원장 조회) 예산이다. 바닥나면 아래 몫 안의 요청자만 통과한다.
	attemptGlobalPerMinute = 600
	attemptGlobalBurst     = 120
	// 조회 예산이 바닥났을 때 요청자 하나에 남기는 몫이다. 사람이 로그인 한두 번 하는 데는 넉넉하고, 주소를 많이 가진 쪽의 몫은
	// 주소 하나에 분당 이만큼으로 준다(요청자 한도보다 작다).
	attemptReservePerMinute = 2
	attemptReserveBurst     = 2
	// 몫 전체의 서버 상한이다. 몫이 요청자마다 따로라 이것이 없으면 주소 수만큼 조회가 는다 - 서버 전체 조회는 분당
	// attemptGlobalPerMinute + 이것을 못 넘는다.
	attemptReserveTotalPerMinute = 600
	attemptReserveTotalBurst     = 120
	// 시도 한도 기록이 쥐는 버킷 수의 상한이다(겹마다).
	attemptBucketMax = 20000
	// argon2 를 동시에 도는 수와 그 자리를 기다리는 수의 상한, 기다리는 최대 시간이다. 한 번이 19 MiB 라 동시 수가 메모리 상한이다.
	attemptHashSlots   = 4
	attemptHashWaiters = 32
	attemptHashWait    = 2 * time.Second
)

// attemptRefusal 은 시도 한도에 막힌 요청의 한 문장이다.
const attemptRefusal = "시도가 너무 잦다 - 1분쯤 뒤에 다시 해라"

// attemptBusy 는 암호 해시 자리가 다 찬 요청의 한 문장이다(잠시 뒤 다시).
const attemptBusy = "서버가 지금 암호 확인으로 바쁘다 - 잠시 뒤에 다시 해라"

// errHashBusy 는 암호 해시 자리를 못 얻었다는 표지다.
var errHashBusy = errors.New(attemptBusy)

// attemptGate 는 세 겹의 시도 한도와 암호 해시 자리다.
type attemptGate struct {
	requester *limiter
	target    *limiter
	global    *limiter
	// reserve 는 조회 예산이 바닥났을 때 요청자마다 남기는 몫이고, reserveTotal 은 그 몫 전체의 서버 상한이다(allow 의 ★).
	reserve      *limiter
	reserveTotal *limiter
	slots        chan struct{}
	waiters      atomic.Int32
}

func newAttemptGate(now func() time.Time) *attemptGate {
	return &attemptGate{
		requester:    newLimiter(attemptPerMinute, attemptBurst, now).withMax(attemptBucketMax),
		target:       newLimiter(attemptTargetPerMinute, attemptTargetBurst, now).withMax(attemptBucketMax),
		global:       newLimiter(attemptGlobalPerMinute, attemptGlobalBurst, now),
		reserve:      newLimiter(attemptReservePerMinute, attemptReserveBurst, now).withMax(attemptBucketMax),
		reserveTotal: newLimiter(attemptReserveTotalPerMinute, attemptReserveTotalBurst, now),
		slots:        make(chan struct{}, attemptHashSlots),
	}
}

// AttemptTarget 은 시도 대상의 한도 키다. 순수 함수다. 로그인 이름은 대소문자 · 앞뒤 공백을 접고 잘라서 쓴다 - 같은 계정을 글꼴만
// 바꿔 가며 부르는 쪽이 대상 한도를 피하지 못하게. 계정 id 는 그대로다. 둘 다 비면 대상 한도를 안 잰다(빈 글).
func AttemptTarget(login, accountID string) string {
	if accountID != "" {
		return "account:" + accountID
	}
	l := strings.ToLower(strings.TrimSpace(login))
	if l == "" {
		return ""
	}
	if len(l) > 64 {
		l = l[:64]
	}
	return "login:" + l
}

// LinkTarget 은 초대 · 재설정 링크 하나의 시도 대상 키다. 순수 함수다. 토큰 원값이 아니라 그 지문의 앞부분이다(한도 기록에도 비밀을
// 안 둔다). 그 링크를 쥔 쪽이 주소를 바꿔 가며 같은 링크를 두드려도 링크마다 한도가 선다. 빈 토큰은 대상 한도를 안 잰다.
func LinkTarget(token string) string {
	if token == "" {
		return ""
	}
	return "link:" + auth.Hash(token)[:32]
}

// allow 는 이 시도를 받을지 본다. 요청자 → 대상(있으면) → 서버 전체 순이다.
//
// ★ 서버 전체의 조회 예산은 선착순 버킷 하나가 아니다. 예산이 남아 있으면 그것을 쓰고, 바닥났으면 요청자마다의 작은 몫(reserve)으로
// 통과한다 - 몫까지 쓴 요청자만 거절된다. 그래서 요청을 쏟는 쪽이 예산을 다 써도 남의 첫 로그인은 안 막히고, 쏟는 쪽은 주소마다 분당
// 몫만큼으로 준다. 예산이 남은 동안 쓴 시도는 몫을 안 깎는다(평소 쓰임이 위급할 때의 몫을 먹지 않게). 몫은 서버 상한(reserveTotal)
// 안에서만 나간다 - 주소를 아주 많이 가진 쪽도 서버 전체 조회를 두 예산의 합 위로 못 올린다(그만큼 가진 쪽이면 몫도 바닥난다).
func (g *attemptGate) allow(requester, target string) bool {
	if !g.requester.allow(requester) {
		return false
	}
	if target != "" && !g.target.allow(target) {
		return false
	}
	if g.global.allow("") {
		return true
	}
	return g.reserve.allow(requester) && g.reserveTotal.allow("")
}

// hash 는 암호 해시 자리 하나를 얻어 fn 을 돈다. 기다리는 수가 상한이면 곧장, 자리를 attemptHashWait 안에 못 얻으면 errHashBusy 다.
func (g *attemptGate) hash(ctx context.Context, fn func()) error {
	if g.waiters.Add(1) > attemptHashWaiters {
		g.waiters.Add(-1)
		return errHashBusy
	}
	t := time.NewTimer(attemptHashWait)
	defer t.Stop()
	select {
	case g.slots <- struct{}{}:
		g.waiters.Add(-1)
	case <-t.C:
		g.waiters.Add(-1)
		return errHashBusy
	case <-ctx.Done():
		g.waiters.Add(-1)
		return ctx.Err()
	}
	defer func() { <-g.slots }()
	fn()
	return nil
}

// attemptAllowed 는 이 요청의 시도를 재고, 막히면 429 를 쓰고 거짓을 돌려준다. 화면이면 render 로 그 화면을 429 로 그린다(nil 이면
// JSON). 원장 쓰기 · 조회 앞에서 부른다.
func (s *server) attemptAllowed(w http.ResponseWriter, r *http.Request, target string, render func(status int, why string)) bool {
	if s.attempts.allow(requesterKey(r, s.opt.TLS), target) {
		return true
	}
	s.met.incRateLimited()
	w.Header().Set("Retry-After", "60")
	if render != nil {
		render(http.StatusTooManyRequests, attemptRefusal)
		return false
	}
	s.writeError(w, r, Classified{Status: http.StatusTooManyRequests, Code: "attempt_rate_limited", Message: attemptRefusal})
	return false
}

// hashPassword 는 새 암호를 해시 자리 안에서 해시한다.
func (s *server) hashPassword(ctx context.Context, pw string) (string, error) {
	var out string
	var herr error
	if err := s.attempts.hash(ctx, func() { out, herr = auth.HashPassword(pw) }); err != nil {
		return "", err
	}
	return out, herr
}

// verifyPassword 는 암호를 해시 자리 안에서 잰다(빈 해시는 더미로 같은 비용 - auth.VerifyPasswordOrDummy).
func (s *server) verifyPassword(ctx context.Context, encoded, pw string) (bool, error) {
	ok := false
	if err := s.attempts.hash(ctx, func() { ok = auth.VerifyPasswordOrDummy(encoded, pw) }); err != nil {
		return false, err
	}
	return ok, nil
}
