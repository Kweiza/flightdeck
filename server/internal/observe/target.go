package observe

import (
	"crypto/sha256"
	"encoding/hex"
	"slices"
	"time"

	"github.com/kweiza/flightdeck/internal/judge"
)

// Skip 은 관측을 시도하지 않은 까닭이다(git · 네트워크 전에 정해진다).
type Skip string

// 건너뜀 사유. 출력 · 상태 · --status 가 이 글을 그대로 쓴다.
const (
	SkipOff              Skip = "off"                      // 끄기 스위치
	SkipEnvOverride      Skip = "env_override"             // FD_URL · FD_TOKEN 덮어쓰기 - 관측은 따라가지 않는다
	SkipNoServer         Skip = "no_server"                // 이 저장소의 서버 항목이 없다
	SkipBindingBroken    Skip = "binding_broken"           // 묶기가 없는 서버를 가리킨다
	SkipNoDeviceToken    Skip = "no_device_token"          // 그 origin 의 저장 토큰이 없다(공유 토큰 · 무토큰 단계 포함)
	SkipNoSessionHint    Skip = "no_session_hint"          // 이 저장소에서 그 서버로 세션을 연 단서가 없다
	SkipBindingProject   Skip = "binding_project_mismatch" // 묶기의 project 가 단서와 다르다
	SkipClaimedTwice     Skip = "project_claimed_twice"    // 같은 (origin, project) 를 다른 저장소도 주장한다
	SkipBadBranch        Skip = "bad_default_branch"       // 단서의 기본 브랜치 이름이 꼴 밖이다
	SkipWorktreePath     Skip = "worktree_path"            // 워크트리 경로를 정체로 보낼 수 없다(비 UTF-8 · 꼴 밖) - 빼면 서버가 지운다
	SkipTooManyWorktrees Skip = "too_many_worktrees"       // 워크트리가 상한을 넘었다 - 일부만 보내면 서버가 나머지를 지운다
	SkipNoFingerprint    Skip = "no_fingerprint"           // 저장소 지문(뿌리 커밋)이 없다
	SkipNoLock           Skip = "no_lock"                  // 이 플랫폼은 파일 잠금을 못 건다
	SkipBusy             Skip = "busy"                     // 같은 origin 의 다른 관측이 잠금을 쥐었다
	SkipBackoff          Skip = "backoff"                  // 서버가 물러서라 했다(429 · 503 · 5xx) · 불명 물러섬
	SkipCredBackoff      Skip = "cred_backoff"             // 이 자격이 401 · 403 을 받았다
	SkipNoProject        Skip = "no_project"               // 서버에 이 프로젝트가 없다(404) - 10분
	SkipNoCapability     Skip = "no_capability"            // 서버가 관측을 받지 않는다
	SkipUnreachable      Skip = "unreachable"              // 방금 서버에 닿지 못했다(동기 관측만 건너뛴다)
	SkipBudget           Skip = "budget"                   // origin 예산이 모자라다
	SkipCollectFailed    Skip = "collect_failed"           // 워크트리 목록 · 기본 브랜치를 못 읽었다
	SkipSenderMismatch   Skip = "sender_mismatch"          // 송신의 목적지 · 자격이 대상과 다르다(배선 결함 - 보내지 않는다)
)

// hintMaxAge 는 같은 좌표 주장을 셀 때 쓰는 단서의 나이 상한이다.
const hintMaxAge = 7 * 24 * time.Hour

// Hint 는 세션 단서 - 이 저장소에서 연 세션의 응답이 채택한 좌표다(obs/<origin 열쇠>/hint-<저장소 열쇠>.json). cmd/fd 의 세션 열기가 서버에서
// 새로 온 응답일 때만 WriteHint 로 쓴다.
type Hint struct {
	Schema        int       `json:"schema"`
	Origin        string    `json:"origin"`
	CommonDir     string    `json:"common_dir"` // 쓸 때의 실경로
	Project       string    `json:"project"`
	DefaultBranch string    `json:"default_branch"`
	MainPath      string    `json:"main_path"` // 로컬 주 저장소 경로
	At            time.Time `json:"at"`

	// 읽을 때 채운다(파일에 없다): 지금 다시 푼 실경로와 그 디렉토리가 있는가.
	Real      string `json:"-"`
	DirExists bool   `json:"-"`
}

// Binding 은 설정의 저장소 묶기(있으면)다.
type Binding struct {
	Server      string
	Project     string
	Fingerprint []string
}

// ServerEntry 는 이 저장소가 고른 설정의 서버 항목이다.
type ServerEntry struct {
	Name, Origin string
}

// TargetInput 은 대상 판정의 재료다 - 모두 파일 · 환경에서 읽은 값이다(git · 네트워크 없음).
type TargetInput struct {
	Off         bool
	EnvOverride bool   // FD_URL · FD_TOKEN 이 있다
	CommonDir   string // 이 저장소의 공통 디렉토리(실경로)
	Binding     *Binding
	Server      *ServerEntry
	Token       string // 그 서버 항목 origin 의 저장 토큰(없으면 빈 글)
	Hints       []Hint // 그 origin 아래 단서 전부(LoadHints)
	Now         time.Time
}

// Target 은 관측 대상이다 - 세션이 증명한 (origin, project) 와 송신 자격의 지문.
type Target struct {
	Origin        string
	OriginKey     string // sha256(origin) 앞 16 hex - 디렉토리 이름
	ServerName    string
	CredFP        string // sha256(저장 토큰) 앞 16 hex - 원값은 어디에도 안 남긴다
	Project       string
	DefaultBranch string
	CommonDir     string // 실경로
	MainPath      string
	Fingerprint   []string // 묶기의 지문(있으면)
}

func keyOf(s string, n int) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])[:n]
}

// OriginKey 는 origin 의 디렉토리 열쇠다.
func OriginKey(origin string) string { return keyOf(origin, 16) }

// CredFP 는 저장 토큰의 지문이다.
func CredFP(token string) string { return keyOf(token, 16) }

// JudgeTarget 은 관측 대상을 판정한다. 순수 함수다. 통과면 Skip 이 빈 글이다. claimed 는 같은 좌표를 주장하는 실경로들(진단용)이다.
func JudgeTarget(in TargetInput) (t Target, skip Skip, claimed []string) {
	switch {
	case in.Off:
		return t, SkipOff, nil
	case in.EnvOverride:
		return t, SkipEnvOverride, nil
	case in.Binding != nil && in.Binding.Server != "" && (in.Server == nil || in.Server.Name != in.Binding.Server):
		return t, SkipBindingBroken, nil
	case in.Server == nil || in.Server.Origin == "":
		return t, SkipNoServer, nil
	case in.Token == "":
		return t, SkipNoDeviceToken, nil
	}
	own, ok := ownHint(in.Hints, in.Server.Origin, in.CommonDir)
	if !ok {
		return t, SkipNoSessionHint, nil
	}
	if in.Binding != nil && in.Binding.Project != "" && in.Binding.Project != own.Project {
		return t, SkipBindingProject, nil
	}
	if !judge.ObsRefName(own.DefaultBranch) {
		return t, SkipBadBranch, nil
	}
	if c := Claimants(in.Hints, in.Server.Origin, own.Project, in.Now); len(c) > 1 {
		return t, SkipClaimedTwice, c
	}
	t = Target{Origin: in.Server.Origin, OriginKey: OriginKey(in.Server.Origin), ServerName: in.Server.Name, CredFP: CredFP(in.Token),
		Project: own.Project, DefaultBranch: own.DefaultBranch, CommonDir: in.CommonDir, MainPath: own.MainPath}
	if in.Binding != nil {
		t.Fingerprint = slices.Clone(in.Binding.Fingerprint)
	}
	return t, "", nil
}

// ownHint 는 이 저장소(실경로 commonDir)의 단서다 - 그 origin 의 것만.
func ownHint(hints []Hint, origin, commonDir string) (Hint, bool) {
	for _, h := range hints {
		if h.Origin == origin && h.Real == commonDir && h.Project != "" {
			return h, true
		}
	}
	return Hint{}, false
}

// Claimants 는 같은 origin 에서 project 를 주장하는 저장소의 실경로(중복 없이, 정렬)다. 순수 함수다. 7일 안의 단서이고 디렉토리가
// 있는 것만 센다. 심볼릭 링크 별칭은 읽을 때 실경로로 풀려(Hint.Real) 하나로 센다.
func Claimants(hints []Hint, origin, project string, now time.Time) []string {
	var out []string
	for _, h := range hints {
		if h.Origin != origin || h.Project != project || !h.DirExists || h.Real == "" || now.Sub(h.At) > hintMaxAge {
			continue
		}
		if !slices.Contains(out, h.Real) {
			out = append(out, h.Real)
		}
	}
	slices.Sort(out)
	return out
}
