package model

import (
	"bytes"
	"encoding/json"
	"time"
)

// 기기 관측 올리기(PUT /api/v1/observations)의 꼴과 상한. 꼴 검사는 judge.CheckObservation 하나, 적재는 store 의 ObsTx.Load 하나다.

// ObservationsPath 는 관측 올리기 경로다. 처리기가 본문을 스스로 읽는 쓰기(멱등 미들웨어 밖)라 mux 등록과 판정(JudgeOwnBodyWrite)이 이
// 글을 함께 쓴다.
const ObservationsPath = "/api/v1/observations"

// HeaderObservations 는 관측 표면의 능력 머리다. 이 경로의 모든 응답(게이트 401 · 한도 429 포함)에 실린다. 능력 확인은 /healthz 의
// observations 칸이 정본이다 - 옛 서버는 키 없는 PUT 에 404 보다 400 idempotency_key_required 를 먼저 낸다.
const HeaderObservations = "Fd-Observations"

// 관측 한 건의 상한. 넘으면 자르지 않고 거절한다(400) - 잘린 스냅숏을 전체로 읽으면 빠진 워크트리를 지운다.
const (
	ObsBodyMax         = 8 << 20 // 요청 하나의 본문 바이트
	ObsFingerprintsMax = 16
	ObsAgeMSMax        = 5000 // 기기가 보고한 송신 전 대기(age_ms) 상한 - 넘으면 기기가 버리고 다시 채집한다
	ObsWorktreesMax    = 256
	ObsPathBytesMax    = 4096 // 워크트리 경로(기기의 절대 경로) · 축 경로
	ObsAxisPathsMax    = 5000 // 축(changed · uncommitted) 하나의 경로 수 - 넘는 채집은 잘라 truncated 를 단다
	ObsTopMax          = 200
	ObsPresentMax      = 3200
	ObsErrorRunesMax   = 200
	ObsAncestryMax     = 64 // 답 묶음의 조상 답 수 · 응답 want.ancestry 의 수
	ObsFilesMax        = 8
	ObsFileBytesMax    = 256 << 10 // 파일 답 하나를 풀었을 때
	ObsFilePathMax     = 1024
	ObsRefMax          = 255 // 브랜치 · 원격 이름
)

// 응답의 want 와 다음 관측 간격.
const (
	ObsWantTTL      = 10 * time.Minute // 발급한 물음의 유효기간
	ObsWantTipSlots = 8                // want.ancestry 앞에 끝 비교 쌍 몫으로 예약한 자리
	ObsNextActiveS  = 30               // 이 기기에 이 프로젝트의 살아 있는 세션이 있을 때
	ObsNextIdleS    = 300
	ObsWorkspaceDoc = ".flightdeck.yaml" // 기본 브랜치 끝 커밋에서 물어보는 워크스페이스 명부
)

// Field 는 JSON 칸 하나의 세 상태 - 누락(Set 거짓) · null(Null) · 값(V) - 를 가른다. 관측은 전체 스냅숏이라 「누락」과 「빈 배열」을 같게
// 읽으면 기존 워크트리를 다 지우고, 「null 축」을 「빈 성공」으로 읽으면 바뀐 것이 없다고 적는다. 값은 모르는 칸을 거절하며 푼다.
type Field[T any] struct {
	Set, Null bool
	V         T
}

// UnmarshalJSON 은 칸이 있을 때만 불린다(누락이면 Set 이 거짓으로 남는다).
func (f *Field[T]) UnmarshalJSON(b []byte) error {
	f.Set = true
	if bytes.Equal(bytes.TrimSpace(b), []byte("null")) {
		f.Null = true
		return nil
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	return dec.Decode(&f.V)
}

// MarshalJSON 은 누락 · null 을 null 로 낸다.
func (f Field[T]) MarshalJSON() ([]byte, error) {
	if !f.Set || f.Null {
		return []byte("null"), nil
	}
	return json.Marshal(f.V)
}

// Has 는 값이 실렸는가(누락도 null 도 아니다)다.
func (f Field[T]) Has() bool { return f.Set && !f.Null }

// ObservationPut 은 관측 한 건이다 - 기기 하나가 저장소 하나를 채집한 전체 스냅숏(차분이 아니다).
type ObservationPut struct {
	Project         string                  `json:"project"`
	RepoFingerprint []string                `json:"repo_fingerprint"`
	Seq             int64                   `json:"seq"`
	ObservedAt      string                  `json:"observed_at"` // 기기 시계의 채집 시각 - 기록만 한다(device_at)
	AgeMS           Field[int64]            `json:"age_ms"`
	Trigger         string                  `json:"trigger"`
	DefaultBranch   Field[ObsBranch]        `json:"default_branch"`
	Worktrees       Field[[]ObsWorktreePut] `json:"worktrees"` // 필수 - 빈 배열은 「워크트리 없음」, 누락 · null 은 400
	Answers         Field[ObsAnswersPut]    `json:"answers"`   // 누락은 답 없음, null 은 400
}

// ObsBranch 는 기본 브랜치의 이름 · 로컬 끝 · 원격 끝(받은 시각과 함께) · 나무다.
type ObsBranch struct {
	Name      string         `json:"name"`
	LocalSHA  *string        `json:"local_sha"`
	Remote    *string        `json:"remote"`
	RemoteSHA *string        `json:"remote_sha"`
	FetchedAt *string        `json:"fetched_at"`
	Tree      Field[ObsTree] `json:"tree"`
}

// ObsWorktreePut 은 워크트리 하나다. 축(changed · uncommitted)은 객체이거나, 없으면 errors 에 그 축의 사유가 있어야 한다.
type ObsWorktreePut struct {
	Path        string            `json:"path"`
	IsMain      bool              `json:"is_main"`
	Detached    bool              `json:"detached"`
	Locked      bool              `json:"locked"`
	Prunable    bool              `json:"prunable"`
	HeadSHA     *string           `json:"head_sha"`
	Branch      *string           `json:"branch"`
	ForkSHA     *string           `json:"fork_sha"`
	Ahead       *int64            `json:"ahead"`
	Changed     Field[ObsAxis]    `json:"changed"`
	Uncommitted Field[ObsAxis]    `json:"uncommitted"`
	Tree        Field[ObsTree]    `json:"tree"`
	Errors      map[string]string `json:"errors"`
}

// ObsAxis 는 경로 축 하나다. paths 는 필수(누락 · null 은 400), delta 키는 paths 의 부분집합이다.
type ObsAxis struct {
	Paths     Field[[]string]     `json:"paths"`
	Delta     map[string]ObsDelta `json:"delta"`
	Truncated bool                `json:"truncated"`
}

// ObsDelta 는 경로 하나의 더한 줄 · 뺀 줄이다.
type ObsDelta struct {
	Add int64 `json:"add"`
	Del int64 `json:"del"`
}

// ObsTree 는 커밋 하나의 나무 축이다: 최상위 항목(받은 순서, 200 개에서 잘림 표지)과 서버가 준 범위 경로마다 있는가. 세 상태를 가른다:
//   - top 은 필수다 - 누락 · null 은 400(「모름」을 빈 나무로 읽지 않는다), 빈 배열은 「최상위가 비었다」.
//   - present 의 값은 명시적 true · false 만 - null 값은 400(Go 의 bool 로 풀면 null 이 조용히 false 가 된다). present 에 없는 경로는
//     「미확인」이고 false 와 다르다(present 칸을 빼면 모든 경로가 미확인이다).
type ObsTree struct {
	Commit       string           `json:"commit"`
	Top          Field[[]string]  `json:"top"`
	TopTruncated bool             `json:"top_truncated"`
	Present      map[string]*bool `json:"present"`
}

// ObsAnswersPut 은 서버가 앞서 발급한 물음(want)의 답이다.
type ObsAnswersPut struct {
	Ancestry []ObsAncestryAnswer `json:"ancestry"`
	Files    []ObsFileAnswer     `json:"files"`
}

// ObsAncestryAnswer 는 「sha 가 tip_sha 의 조상인가」의 답이다. bad-ref · orphan 은 저장하지 않는다(다음 want 에 다시 나온다).
type ObsAncestryAnswer struct {
	SHA    string `json:"sha"`
	TipSHA string `json:"tip_sha"`
	Result string `json:"result"`
}

// ObsFileAnswer 는 커밋 commit 의 path 내용(base64) 또는 오류다 - 둘 가운데 정확히 하나.
type ObsFileAnswer struct {
	Commit     string  `json:"commit"`
	Path       string  `json:"path"`
	ContentB64 *string `json:"content_b64"`
	Error      *string `json:"error"`
}

// 조상 답 · 파일 답의 값.
const (
	ObsAncestor    = "ancestor"
	ObsNotAncestor = "not-ancestor"
	ObsBadRef      = "bad-ref" // 그 기기가 그 sha 를 아직 못 받았다 - 저장하지 않는다
	ObsOrphan      = "orphan"  // 브랜치에 따라 바뀌는 진단 - 저장하지 않는다
	ObsNotInRef    = "not_in_ref"
	ObsTooLarge    = "too_large"
)

// ObservationResult 는 PUT 의 200 응답이다. Want 를 못 읽었거나 못 발급했으면 Want 는 null 이고 WantUnknown 이 참이다(적재는 됐다).
type ObservationResult struct {
	Accepted    bool        `json:"accepted"`
	StaleSeq    bool        `json:"stale_seq"`
	Unchanged   bool        `json:"unchanged"`
	ObservedAt  *time.Time  `json:"observed_at,omitempty"` // 이번에 적은 서버 기준 채집 시각(받은 시각 − age_ms). 적지 않았으면 없다
	Want        *ObsWantOut `json:"want"`
	WantUnknown bool        `json:"want_unknown"`
	NextAfterS  int         `json:"next_after_s"`
}

// ObsWantOut 은 서버가 이 기기에 묻는 것이다. TreePaths 는 서브 프로젝트 정의가 없으면 칸이 없다.
type ObsWantOut struct {
	Ancestry  []ObsWantAncestry `json:"ancestry"`
	Files     []ObsWantFile     `json:"files"`
	TreePaths []string          `json:"tree_paths,omitempty"`
}

// ObsWantAncestry 는 「sha 가 tip_sha 의 조상인가」 물음이다. Tip 은 그 끝의 이름(origin/main 꼴 - 사람이 읽는 표지)이다.
type ObsWantAncestry struct {
	SHA    string `json:"sha"`
	TipSHA string `json:"tip_sha"`
	Tip    string `json:"tip"`
}

// ObsWantFile 은 커밋 commit 의 path 내용 물음이다.
type ObsWantFile struct {
	Commit string `json:"commit"`
	Path   string `json:"path"`
}

// ObsFreshness 는 기기 하나의 관측이 판정 · 화면에 쓰인 상태다(설계 「관측 리더」 - 신선 · 조용함 · 미확인). 관측 리더가 답한 카드와 그
// 파생(Derived.ObsDevices)에만 실린다 - 마운트 리더가 답한 카드에는 없다(omitempty, 옛 클라이언트는 칸을 모르고 지나간다).
type ObsFreshness struct {
	Machine string `json:"machine"`
	// State 는 fresh(관측 120초 안) · quiet(낡았지만 그 뒤 그 기기 활동 0 - 마지막 관측을 기준으로 쓴다) · unknown(그 밖) 하나다.
	State string `json:"state"`
	// Why 는 unknown 의 사유 코드다(none 관측 없음 · unseen · stale · slow_cadence · truncated 잘림 · axis_error 축 오류).
	Why string `json:"why,omitempty"`
	// AgeS 는 마지막 관측의 나이(초, 서버 시계 기준)다. nil 이면 관측이 없다 - 0 과 가른다.
	AgeS *int64 `json:"age_s"`
}
