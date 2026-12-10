package observe

import "time"

// Kind 는 관측을 부른 계기의 갈래다. 문턱이 계기마다 다르다.
type Kind int

const (
	KindManual Kind = iota // 사람이 부른 fd observe - 켜기 스위치 · 자동 물러섬과 무관하게 돈다
	KindHook               // 훅 자식 - 저장소당 60초에 한 번, 예산은 양보 문턱까지
	KindSync               // 요청 전 동기 관측 - 30초 안에 올렸으면 건너뛴다
)

// Auto 는 자동 관측(켜기 스위치 · 자동 물러섬 · git 예산을 지키는 갈래)인가다.
func (k Kind) Auto() bool { return k != KindManual }

const (
	hookAttemptGap = time.Minute      // 훅: 마지막 시도(성공 · 실패 · 버림) 뒤 이만큼
	syncFreshFor   = 30 * time.Second // 요청 전 동기: 마지막 올림 뒤 이 안이면 건너뜀
)

// GateInput 은 「지금 시도해도 되나」의 재료다 - 모두 잠금 안(또는 훅의 읽기 전용)에서 읽은 상태다.
type GateInput struct {
	Server  ServerState
	Repo    RepoState
	GitLast int64 // 기기 전체의 지난 1분 git 실행 수(GitLedger.LastMinute)
	Kind    Kind
	DryRun  bool
	Now     time.Time
}

// within 은 at 뒤 d 안인가다(at 이 영값이거나 미래면 아니다 - 시계가 뒤로 가도 영영 막지 않는다).
func within(at, now time.Time, d time.Duration) bool {
	return !at.IsZero() && !now.Before(at) && now.Sub(at) < d
}

// Gate 는 관측을 지금 시도해도 되는가다. 순수 함수다. 통과면 빈 글이다. 훅의 예약(ShouldPoke - 자식을 띄우기 전)과 Once 의 잠금 안
// 판정이 이 함수 하나를 지난다 - 「최근에 시도했나」 · 물러섬 · 예산을 계기별 문턱으로 한 자리에서 잰다.
//
// 서버가 시킨 물러섬(429 · 503 · 5xx · 불명 · 자격 · 없는 프로젝트)은 모든 계기가 지킨다. 음성 능력 기억 · 미도달 물러섬 · 다시 시도
// 물러섬 · 최근 시도 · 신선함 · git 예산은 자동 계기만 지킨다 - 사람이 부른 관측은 지금 닿는지 · 고쳐졌는지를 보려는 것이다.
func Gate(in GateInput) Skip {
	sv, rs, now := in.Server, in.Repo, in.Now
	switch {
	case now.Before(sv.BackoffUntil):
		return SkipBackoff
	case sv.Cred.CredFP == rs.CredFP && now.Before(sv.Cred.Until):
		return SkipCredBackoff
	case now.Before(rs.NoProjectUntil):
		return SkipNoProject
	}
	if in.Kind.Auto() {
		switch {
		case capFresh(sv, now) && !sv.Observations:
			return SkipNoCapability
		case now.Before(sv.Unreach.Until):
			return SkipUnreachable
		case now.Before(rs.Retry.Until):
			return SkipRetry
		case in.Kind == KindHook && within(rs.AttemptAt, now, hookAttemptGap):
			return SkipRecentAttempt
		case in.Kind == KindSync && within(rs.SentAt, now, syncFreshFor):
			return SkipFresh
		case in.GitLast >= GitPerMinute:
			return SkipGitBudget
		}
	}
	if !in.DryRun && !sv.Budget.Allow(now, in.Kind == KindHook) {
		return SkipBudget
	}
	return ""
}
