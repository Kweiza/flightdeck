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
//   - 요청자마다(requesterOf 의 key - 기기 코드 흐름과 같은 키): 한 주소가 쓸 수 있는 시도 수. 맨 먼저, **본문을 읽기 전에** 잰다 - 한
//     요청자가 아래 두 겹을 비우지 못하게, 그리고 잘못된 본문(파싱 실패 · 상한 초과)도 시도로 세게(allowRequester).
//   - 대상마다(로그인 이름 · 계정 · 링크): 주소를 많이 가진 쪽이 한 계정의 암호를 주소마다 나눠 맞춰 보지 못하게. 대상 버킷도
//     **선착순이 아니다**(fairPool) - 한 주소가 남의 로그인 이름으로 버킷을 다 비워도 다른 요청자의 같은 대상 시도는 요청자마다의
//     작은 몫(attemptTargetSharePerMinute)으로 통과한다. 몫 전체도 대상마다 상한(attemptTargetShareTotalPerMinute)이라, 한 대상의 시도는
//     분당 두 예산의 합을 못 넘는다.
//   - 서버 전체의 비용 예산: 원장 조회 속도와, argon2 를 동시에 도는 수(attemptHashSlots)와 그 자리를 기다리는 수
//     (attemptHashWaiters)의 상한. 조회 예산도 대상 겹과 같은 꼴(fairPool)이다 - 바닥나면 무거운 요청자부터 거절하고, 요청자마다
//     작은 몫(attemptReservePerMinute)은 남긴다. 몫도 서버 전체 상한(attemptReserveTotalPerMinute) 안에서 나눈다 - 그래서 서버 전체의
//     조회는 두 예산의 합을 못 넘는다. argon2 는 몫과 상관없이 자리 수가 상한이다(CPU · 메모리).
//   - 몫은 두 단계다(fairPool): 망(requester.net - IPv4 /24 · IPv6 /48)마다의 상한(몫의 fairNetShares 배) 안에서 요청자(requester.key -
//     IPv4 주소 · IPv6 /64)마다. 몫 전체를 채우는 데 드는 망 수(몫 전체 / 망 상한)가 곧 그 겹을 1분 막는 값이다 - /64 마다 몫이면
//     /56 · /48 회선 하나(/64 수백 개)로, IPv4 주소마다 몫이면 싼 주소 여럿으로 서버 전체 로그인을 막고, 망마다 몫이면 같은 망의
//     이웃이 소유자 몫을 쓴다.
//   - 버킷 수 상한(attemptBucketMax): 키를 바꿔 가며 부르는 쪽이 한도 기록으로 메모리를 무한히 쓰지 못하게(limiter.max). 넘치면
//     새 키를 거절하지 않고 가장 덜 쓴 버킷을 내보낸다 - 상한을 채운 쪽이 남의 첫 시도를 막지 못하게.
//
// ★ 거절은 한 문장 하나다(attemptRefusal). 어느 겹에서 막혔는지를 가르면 그 계정이 있는지 · 누가 시도 중인지가 샌다.

const (
	// 요청자 하나의 시도 한도다. 사람이 암호를 몇 번 틀리고 다시 치는 데는 넉넉하다.
	attemptPerMinute = 10
	attemptBurst     = 10
	// 대상(로그인 이름 · 계정 · 링크) 하나의 시도 한도다(선착순 몫).
	attemptTargetPerMinute = 10
	attemptTargetBurst     = 10
	// 대상 버킷이 바닥났을 때 (요청자, 대상)마다 남기는 몫과, 그 대상의 몫 전체 상한이다. 남이 내 로그인 이름으로 버킷을 비워도 주인은
	// 분당 이만큼 더 시도할 수 있다. 몫 전체는 한 계정의 암호 추측 속도 상한이기도 해서 키우지 않는다 - 망(IPv4 /24 · IPv6 /48)을
	// 몫 전체 / 망 상한(10 / 6)보다 많이, 곧 둘 가진 쪽은 한 계정을 1분 막을 수 있다. 이 한도가 못 막는 자리다.
	attemptTargetSharePerMinute      = 2
	attemptTargetShareBurst          = 2
	attemptTargetShareTotalPerMinute = 10
	attemptTargetShareTotalBurst     = 10
	// 서버 전체의 시도(원장 조회) 예산이다. 바닥나면 아래 몫 안의 요청자만 통과한다.
	attemptGlobalPerMinute = 600
	attemptGlobalBurst     = 120
	// 조회 예산이 바닥났을 때 요청자(IPv4 주소 · IPv6 /64) 하나에 남기는 몫이다. 사람이 로그인 한두 번 하는 데는 넉넉하고, 주소를 많이
	// 가진 쪽의 몫은 망(IPv4 /24 · IPv6 /48) 하나에 분당 이것의 fairNetShares 배로 준다.
	attemptReservePerMinute = 2
	attemptReserveBurst     = 2
	// 몫 전체의 서버 상한이다. 망 상한이 망마다 따로라 이것이 없으면 망 수만큼 조회가 는다 - 서버 전체 조회는 분당
	// attemptGlobalPerMinute + 이것을 못 넘는다. 이 값 / 망 상한이 서버 전체 로그인을 1분 막는 데 드는 망 수라 조회 예산보다 크게 둔다
	// (원장 조회 분당 수천은 가볍고, 비싼 argon2 는 자리 수가 따로 자른다).
	attemptReserveTotalPerMinute = 6000
	attemptReserveTotalBurst     = 1200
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
	// target 은 대상마다, global 은 서버 전체(키 "")의 예산이다 - 둘 다 바닥나면 망 상한 안에서 요청자마다 몫을 남긴다(fairPool).
	target  *fairPool
	global  *fairPool
	slots   chan struct{}
	waiters atomic.Int32
}

func newAttemptGate(now func() time.Time) *attemptGate {
	return &attemptGate{
		requester: newLimiter(attemptPerMinute, attemptBurst, now).withMax(attemptBucketMax),
		target: newFairPool(fairRate{attemptTargetPerMinute, attemptTargetBurst},
			fairRate{attemptTargetSharePerMinute, attemptTargetShareBurst},
			fairRate{attemptTargetShareTotalPerMinute, attemptTargetShareTotalBurst}, attemptBucketMax, now),
		global: newFairPool(fairRate{attemptGlobalPerMinute, attemptGlobalBurst},
			fairRate{attemptReservePerMinute, attemptReserveBurst},
			fairRate{attemptReserveTotalPerMinute, attemptReserveTotalBurst}, attemptBucketMax, now),
		slots: make(chan struct{}, attemptHashSlots),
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

// allow 는 이 시도를 받을지 본다. 요청자 → 대상(있으면) → 서버 전체 순이다. 대상이 본문 밖(경로 · 주체)에서 정해지는 화면이 본문을
// 읽기 전에 한 번에 부른다.
func (g *attemptGate) allow(rq requester, target string) bool {
	return g.allowRequester(rq) && g.allowTarget(rq, target)
}

// allowRequester 는 요청자 겹만 잰다. 대상이 본문에서 정해지는 화면(로그인)이 **본문을 읽기 전에** 부른다 - 잘못된 본문을 쏟는 쪽도
// 이 한도에 걸린다.
func (g *attemptGate) allowRequester(rq requester) bool { return g.requester.allow(rq.key) }

// allowTarget 은 대상(있으면) · 서버 전체 겹을 잰다. 본문을 파싱해 대상을 안 뒤에 부른다. 두 겹 다 선착순이 아니고(fairPool 의 ★),
// 몫은 망(rq.net) 상한 안에서 요청자(rq.key)마다다.
func (g *attemptGate) allowTarget(rq requester, target string) bool {
	if target != "" && !g.target.allow(rq, target) {
		return false
	}
	return g.global.allow(rq, "")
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

// attemptAllowed 는 이 요청의 시도를 세 겹 모두 잰다(attemptGate.allow). 대상이 본문 밖에서 정해지는 화면이 **본문을 읽기 전에**
// 부른다. 막히면 429 를 쓰고 거짓을 돌려준다. 화면이면 render 로 그 화면을 429 로 그린다(nil 이면 JSON).
func (s *server) attemptAllowed(w http.ResponseWriter, r *http.Request, target string, render func(status int, why string)) bool {
	return s.attemptVerdict(w, r, render, s.attempts.allow(requesterOf(r, s.opt.TLS), target))
}

// requesterAllowed 는 요청자 겹만 잰다 - 대상이 본문에서 정해지는 화면이 본문을 읽기 전에 부른다(attemptGate.allowRequester).
func (s *server) requesterAllowed(w http.ResponseWriter, r *http.Request, render func(status int, why string)) bool {
	return s.attemptVerdict(w, r, render, s.attempts.allowRequester(requesterOf(r, s.opt.TLS)))
}

// targetAllowed 는 대상 · 서버 전체 겹을 잰다 - requesterAllowed 를 지난 요청이 본문을 파싱해 대상을 안 뒤에 부른다.
func (s *server) targetAllowed(w http.ResponseWriter, r *http.Request, target string, render func(status int, why string)) bool {
	return s.attemptVerdict(w, r, render, s.attempts.allowTarget(requesterOf(r, s.opt.TLS), target))
}

// attemptVerdict 는 시도 한도의 판정을 응답으로 낸다. ok 면 아무것도 안 쓴다.
func (s *server) attemptVerdict(w http.ResponseWriter, r *http.Request, render func(status int, why string), ok bool) bool {
	if ok {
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
