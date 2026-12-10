package observe

import "time"

// Kind 는 관측을 부른 계기의 갈래다. 문턱이 계기마다 다르다.
type Kind int

const (
	KindManual Kind = iota // 사람이 부른 fd observe - 켜기 스위치 · 자동 물러섬과 무관하게 돈다
	KindHook               // 훅 자식 - 저장소당 60초에 한 번, 예산은 양보 문턱까지
	KindSync               // 요청 전 동기 관측 - 30초 안에 올렸으면 건너뛴다
	KindAgent              // fd agent 의 주기 · 깨움 · 새로 채집(시작 · 켜짐 · 시계 뜀) - 저장소당 10초에 한 번, git 입장 문턱 45
	KindResync             // fd agent 의 다시 붙음(스트림 ready - 도달 증거) - 미도달 · 결과 모름 물러섬만 넘는다
)

// Auto 는 자동 관측(켜기 스위치 · 자동 물러섬 · git 예산을 지키는 갈래)인가다.
func (k Kind) Auto() bool { return k != KindManual }

// yields 는 목적지 버킷이 양보 문턱(budgetHookFloor) 밑이면 물러서는 계기인가다 - 사람 · 요청 전 동기 관측의 몫을 남긴다.
func (k Kind) yields() bool { return k == KindHook || k == KindAgent || k == KindResync }

// agent 는 fd agent 의 계기인가다.
func (k Kind) agent() bool { return k == KindAgent || k == KindResync }

const (
	hookAttemptGap = time.Minute      // 훅: 마지막 시도(성공 · 실패 · 버림) 뒤 이만큼
	syncFreshFor   = 30 * time.Second // 요청 전 동기: 마지막 올림 뒤 이 안이면 건너뜀
	// AgentAttemptGap 은 agent 갈래의 최근 시도 문턱이다(누구의 시도든 그 저장소의 마지막 시도 뒤 이만큼).
	AgentAttemptGap = 10 * time.Second
	// agentGitFloor 는 agent 갈래의 git **입장** 문턱이다: 지난 1분의 끝난 실행 수가 이 이상이면 들어가지 않는다. 예약이 아니다 - 장부는
	// 끝난 채집만 세므로 44 에서 들어간 채집이 더 쓸 수 있고, 다른 목적지의 agent 가 같은 44 를 보고 함께 들어갈 수 있다. 나머지 15 는
	// 요청 전 관측의 여유이지 보장이 아니다.
	agentGitFloor = 45
)

// reachLifts 는 도달 증거(다시 붙음)가 푸는 저장소 물러섬인가다. 순수 함수다. 허용 목록이다 - 결과 모름만 연결 복구가 무효로 만든다.
// 경로 충돌 · 채집 실패 · 결함은 같은 본문 · 같은 저장소 문제가 되풀이되므로 지킨다.
func reachLifts(r Retry) bool { return r.Why == OutResultLost }

// gitFloor 는 계기의 git 입장 문턱이다.
func (k Kind) gitFloor() int64 {
	if k.agent() {
		return agentGitFloor
	}
	return GitPerMinute
}

// GateInput 은 「지금 시도해도 되나」의 재료다 - 모두 잠금 안(또는 훅의 읽기 전용)에서 읽은 상태다.
type GateInput struct {
	Server  ServerState
	Repo    RepoState
	GitLast int64 // 기기 전체의 지난 1분 git 실행 수(GitLedger.LastMinute)
	Kind    Kind
	DryRun  bool
	Now     time.Time
	// RecheckCap 은 음성 능력 기억을 넘어 healthz 를 다시 재는가다 - KindResync 의, 목적지 · 연결 세대당 첫 시도 하나만 참이다(agent 가
	// 정한다). 그래서 healthz 는 대상 수와 무관하게 연결 세대당 많아야 하나다.
	RecheckCap bool
}

// within 은 at 뒤 d 안인가다(at 이 영값이거나 미래면 아니다 - 시계가 뒤로 가도 영영 막지 않는다).
func within(at, now time.Time, d time.Duration) bool {
	return !at.IsZero() && !now.Before(at) && now.Sub(at) < d
}

// backoffSkip 은 Gate 의 물러섬 겹이다: 서버가 시킨 물러섬 · 자격 · 없는 프로젝트(모든 계기), 음성 능력 · 미도달 · 다시 시도(자동 계기).
// 그 물러섬이 풀리는 시각을 함께 낸다. 순수 함수다.
//
// 다시 붙음(KindResync)은 도달 증거다: 미도달 물러섬과 결과 모름의 다시 시도 물러섬(reachLifts)을 넘고, 음성 능력은 RecheckCap 일 때만
// 넘는다. 서버가 시킨 물러섬 · 자격 · 없는 프로젝트 · 그 밖 다시 시도 사유는 지킨다.
func backoffSkip(in GateInput) (Skip, time.Time) {
	sv, rs, now := in.Server, in.Repo, in.Now
	switch {
	case now.Before(sv.BackoffUntil):
		return SkipBackoff, sv.BackoffUntil
	case sv.Cred.CredFP == rs.CredFP && now.Before(sv.Cred.Until):
		return SkipCredBackoff, sv.Cred.Until
	case now.Before(rs.NoProjectUntil):
		return SkipNoProject, rs.NoProjectUntil
	}
	if !in.Kind.Auto() {
		return "", time.Time{}
	}
	resync := in.Kind == KindResync
	switch {
	case capFresh(sv, now) && !sv.Observations && !(resync && in.RecheckCap):
		return SkipNoCapability, sv.CapAt.Add(capNegativeTTL)
	case now.Before(sv.Unreach.Until) && !resync:
		return SkipUnreachable, sv.Unreach.Until
	case now.Before(rs.Retry.Until) && !(resync && reachLifts(rs.Retry)):
		return SkipRetry, rs.Retry.Until
	}
	return "", time.Time{}
}

// BackoffLift 는 in 의 계기를 지금 막는 물러섬이 풀리는 시각이다(막는 물러섬이 없으면 영값). 순수 함수다. agent 가 다음 시도 가능 시각을
// 정할 때 쓴다 - 판정은 Gate 와 같은 한 벌(backoffSkip)이다.
func BackoffLift(in GateInput) time.Time {
	_, at := backoffSkip(in)
	return at
}

// Gate 는 관측을 지금 시도해도 되는가다. 순수 함수다. 통과면 빈 글이다. 훅의 예약(ShouldPoke - 자식을 띄우기 전) · agent 의 미리 보기와
// Once 의 잠금 안 판정이 이 함수 하나를 지난다 - 「최근에 시도했나」 · 물러섬 · 예산을 계기별 문턱으로 한 자리에서 잰다.
//
// 서버가 시킨 물러섬(429 · 503 · 5xx · 불명 · 자격 · 없는 프로젝트)은 모든 계기가 지킨다. 음성 능력 기억 · 미도달 물러섬 · 다시 시도
// 물러섬 · 최근 시도 · 신선함 · git 예산은 자동 계기만 지킨다 - 사람이 부른 관측은 지금 닿는지 · 고쳐졌는지를 보려는 것이다.
func Gate(in GateInput) Skip {
	if s, _ := backoffSkip(in); s != "" {
		return s
	}
	rs, now := in.Repo, in.Now
	if in.Kind.Auto() {
		switch {
		case in.Kind == KindHook && within(rs.AttemptAt, now, hookAttemptGap):
			return SkipRecentAttempt
		case in.Kind.agent() && within(rs.AttemptAt, now, AgentAttemptGap):
			return SkipRecentAttempt
		case in.Kind == KindSync && within(rs.SentAt, now, syncFreshFor):
			return SkipFresh
		case in.GitLast >= in.Kind.gitFloor():
			return SkipGitBudget
		}
	}
	if !in.DryRun && !in.Server.Budget.Allow(now, in.Kind.yields()) {
		return SkipBudget
	}
	return ""
}
