package judge

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/kweiza/flightdeck/internal/model"
)

// 관측 그림자(U-OBS 4/4)의 순수 판정 - 마운트 리더(서버가 저장소를 직접 읽음)와 기기 관측(기기가 올린 사실)을 같은 질문으로 견주는 규칙이
// 모두 여기 한 자리에 있다. 서비스(service/shadow.go)는 재료를 읽어 이 함수들을 부르고 수를 더할 뿐이다.
//
// ★ 그림자는 판정 · 응답을 바꾸지 않는다. 결과는 계수(obs.shadow.tally) · 불일치 이벤트(obs.disagree) · /metrics 로만 나간다.
// ★ 원문(경로 · 브랜치 · 워크트리)을 밖으로 내지 않는다. 내는 것은 개수 · 닫힌 사유 코드 · 불투명 지문(ShadowFP)뿐이다.

// 그림자의 판 · 간격 · 상한. 기준 숫자는 이 한 자리다.
const (
	// ShadowVersion 은 obs.shadow.tally · obs.disagree 의 shadow_v 다. 3: pick 버전 고르기가 시계 창이 아니라 커밋 번호다(ambiguous ·
	// no_version 칸이 없다), 순수 축 예정이 추출 때 선다, S4 분모가 git 몫이 있어야 양성인 쌍이다(발자국만 양성은 footprint_positive),
	// 서버 줄 batches 가 차분이다. 4: 기기 몫 quiet 의 허브 재료(HubSeen)가 「마지막 관측 뒤 새로 붙음 · 지금 붙어 있음」만 본다 - 3 은
	// 관측 뒤 떨어진 스트림도 봤음으로 세어 quiet 가 늘 0 이었다(정지 구간이 unknown 으로 갔다). 5: 허브가 240초 넘게 안 들린 기기의 스트림을
	// 끊어(api 「안 들리는 기기」) 「지금 붙어 있음」 재료가 바뀌었다 - 앞단 프록시 뒤에서 잠든 기기는 4 에서 연결이 닫힐 때까지 slow_cadence ·
	// stale 이던 것이 5 에서는 quiet 일 수 있고, REST 만 막힌 살아 있는 기기도 끊긴 뒤 다시 붙기 전에는 quiet 다. 허브의 붙은 시각은 승격을
	// 확정한 순간의 찍기 시계 최대(큰 값으로만 오른다)이고 받은 시각과 같으면 모름이다(HubStreams.Seen). 판정식(ObsDeviceState)은 그대로다.
	// pick 작업 결과에 cancelled(종료 때 접수했지만 안 돈 작업)가 있다. 6: 기기 몫 「마지막 관측 뒤 말했나」의 재료(machine.last_seen)가
	// 세션 열기 때만이 아니라 게이트를 지난 기기 토큰 요청마다(최대 service.SeenFlushEvery 늦게, 값은 인증 시각) 오른다 - 5 에서 스트림이 끊긴
	// 뒤 REST 만 치던 기기가 quiet 이던 것이 6 에서는 stale · slow_cadence 다. 판이 다른 줄은 합산 · 덮음에서 빠진다.
	ShadowVersion = 6

	ShadowSlot          = 120 * time.Second // 추출 칸: 열쇠마다 이 칸의 첫 커밋 관측이 예정이다
	ShadowJobDeadline   = 20 * time.Second  // 관측 쌍 · pick 작업 하나의 기한
	ShadowCallTimeout   = 5 * time.Second   // 그림자 마운트 리더 호출 하나의 상한
	ShadowStdoutMax     = 16 << 20          // 그림자 마운트 리더 stdout 상한(넘으면 fail_mount:too_large)
	ShadowQueueMax      = 32                // 관측 쌍 대기열(열쇠당 1)
	ShadowWaitMax       = 64                // moved 대기(상태 축 differ) 전체 상한
	ShadowKeysMax       = 256               // 커밋 고리 열쇠 수 상한
	ShadowRingMax       = 4                 // 열쇠당 커밋 고리 길이
	ShadowKeyIdle       = 15 * time.Minute  // 커밋 고리 열쇠 만료
	ShadowMemoMax       = 512               // 순수 축 기억 상한
	ShadowLateAfter     = 30 * time.Second  // 미커밋: 마운트 읽기 시각 − 관측 시각이 이보다 크면 late(미실행)
	ShadowFreshAge      = 120 * time.Second // 기기 몫 fresh 의 나이 상한
	ShadowWrongAge      = 5 * time.Second   // 놓침: 관측 나이가 이 이하면 wrong, 넘으면 aged
	ShadowMovedWait     = 11 * time.Minute  // moved 대기 상한(넘으면 unresolved)
	ShadowActiveSignal  = 10 * time.Minute  // 카드 세션의 마지막 신호가 이 안이면 active, 아니면 idle
	ShadowBatchEvery    = 10 * time.Minute  // 계수 배치 간격
	ShadowBeatEvery     = 30 * time.Second  // 덮음 맥박
	ShadowBeatGapMax    = 90 * time.Second  // 맥박 사이가 이보다 길면 배치를 끊는다(덮음에 안 든다)
	ShadowEventBurst    = 3                 // obs.disagree 예산: (프로젝트, 축) 순간
	ShadowEventRefill   = 10 * time.Minute  // 그 하나가 회복되는 간격
	ShadowEventHourMax  = 30                // 전체 시간당
	ShadowEventBytesMax = 2048              // obs.disagree payload 상한
	ShadowUntrackedMax  = 5000              // 정밀 표본(미추적 파일 목록) 상한
	ShadowFPHex         = 12                // 지문 hex 길이
	ShadowFPListMax     = 8                 // 이벤트에 싣는 지문 목록 상한

	// ShadowLabProject 는 실험실 프로젝트 이름이다(scope lab). 그 밖은 ops.
	ShadowLabProject = "fd-shadow-lab"
)

// 이벤트 종류.
const (
	EventObsDisagree    = "obs.disagree"
	EventObsShadowTally = "obs.shadow.tally"
)

// 축 이름(닫힌 목록 - 계수 · /metrics 의 axis 라벨). 앞 다섯은 상태 축(시각 차가 있다), 뒤는 순수 축(같은 sha · 같은 질문 - 기대 100%).
const (
	AxisWorktrees    = "worktrees"
	AxisHead         = "head"
	AxisBranch       = "branch"
	AxisDefaultTip   = "default_tip"
	AxisUncommitted  = "uncommitted"
	AxisFork         = "fork"
	AxisChanged      = "changed"
	AxisChangedDelta = "changed_delta"
	AxisAhead        = "ahead"
	AxisTree         = "tree"
)

// ShadowAxes 는 축 전부(순서 고정)다.
var ShadowAxes = []string{AxisWorktrees, AxisHead, AxisBranch, AxisDefaultTip, AxisUncommitted, AxisFork, AxisChanged, AxisChangedDelta,
	AxisAhead, AxisTree}

// ShadowStateAxis 는 시각 차가 있는 상태 축인가다(differ 를 moved · unresolved 로 가른다).
func ShadowStateAxis(axis string) bool {
	switch axis {
	case AxisWorktrees, AxisHead, AxisBranch, AxisDefaultTip, AxisUncommitted:
		return true
	}
	return false
}

// 비교 결과(닫힌 목록).
const (
	ShadowEqual     = "equal"
	ShadowDiffer    = "differ"
	ShadowFailObs   = "fail_obs"
	ShadowFailMount = "fail_mount"
)

// 미실행 사유(닫힌 목록 - 늘 전부 낸다).
const (
	NotRunQueueFull  = "queue_full"
	NotRunSuperseded = "superseded"
	NotRunNoRow      = "no_row"
	NotRunUnpaired   = "unpaired"
	NotRunLate       = "late"
	NotRunDeadline   = "deadline"
)

// ShadowNotRunReasons 는 미실행 사유 전부다.
var ShadowNotRunReasons = []string{NotRunQueueFull, NotRunSuperseded, NotRunNoRow, NotRunUnpaired, NotRunLate, NotRunDeadline}

// ShadowScope 는 프로젝트의 범위다: 실험실(lab) 또는 운영(ops).
func ShadowScope(project string) string {
	if project == ShadowLabProject {
		return "lab"
	}
	return "ops"
}

// ShadowGen 은 관측 세대의 불투명 지문이다: 적재 자격(cred - 기기 토큰의 원장 지문)의 sha256 앞 8 바이트. 메모리에만 두고 로그 · 이벤트에
// 안 낸다.
func ShadowGen(cred string) string {
	h := sha256.Sum256([]byte(cred))
	return hex.EncodeToString(h[:8])
}

// ShadowFP 는 원문 하나의 불투명 지문이다: sha256(project ‖ 0x00 ‖ 원문) 앞 12 hex. 되짚기는 그 기기의 저장소에서 같은 식으로 지문을 내
// 맞춘다(fd doctor --observations --resolve) - 서버는 원문을 내지 않는다.
func ShadowFP(project, raw string) string {
	h := sha256.New()
	h.Write([]byte(project))
	h.Write([]byte{0})
	h.Write([]byte(raw))
	return hex.EncodeToString(h.Sum(nil))[:ShadowFPHex]
}

// ─────────────────────────────────────────────────────────────────────────────
// 축 비교
// ─────────────────────────────────────────────────────────────────────────────

// ShadowFact 는 한쪽(관측 · 마운트)이 낸 축 하나의 값이다. Fail 이 비지 않으면 그 쪽이 값을 못 냈다(사유 코드). Vals 는 집합으로 견준다
// (스칼라는 원소 하나).
type ShadowFact struct {
	Fail string
	Vals []string
}

// ShadowCompare 는 축 하나의 결과다: 관측 실패(잘림 · errors · 칸 없음)가 먼저, 다음 마운트 실패(실패 · 시간 · 상한), 둘 다 값이면 집합이
// 같은가.
func ShadowCompare(obs, mount ShadowFact) string {
	switch {
	case obs.Fail != "":
		return ShadowFailObs
	case mount.Fail != "":
		return ShadowFailMount
	case sameSet(obs.Vals, mount.Vals):
		return ShadowEqual
	}
	return ShadowDiffer
}

func sameSet(a, b []string) bool {
	x, y := slices.Clone(a), slices.Clone(b)
	slices.Sort(x)
	slices.Sort(y)
	return slices.Equal(slices.Compact(x), slices.Compact(y))
}

// setDiff 는 a 에만 · b 에만 있는 원소다(정렬).
func setDiff(a, b []string) (onlyA, onlyB []string) {
	in := func(s []string) map[string]bool {
		m := make(map[string]bool, len(s))
		for _, v := range s {
			m[v] = true
		}
		return m
	}
	ma, mb := in(a), in(b)
	for v := range ma {
		if !mb[v] {
			onlyA = append(onlyA, v)
		}
	}
	for v := range mb {
		if !ma[v] {
			onlyB = append(onlyB, v)
		}
	}
	slices.Sort(onlyA)
	slices.Sort(onlyB)
	return onlyA, onlyB
}

// ShadowSetDiff 는 관측에만 · 마운트에만 있는 원소다(이벤트의 지문 목록 재료).
func ShadowSetDiff(obs, mount []string) (onlyObs, onlyMount []string) { return setDiff(obs, mount) }

// UncommittedAtMountResolution 은 미커밋 첫 층(마운트 해상도 일치)이다. 마운트 리더는 미추적 디렉토리를 `d/` 하나로 내고 기기는 그 안의
// 파일로 낸다(--untracked-files=all). 관측 경로 가운데 마운트의 `d/` 항목 아래 것을 `d/` 로 접은 뒤 집합을 견준다 - 마운트 `d/` 아래 관측이
// 0 개면 그 `d/` 는 마운트에만 있다(다름). 이 층은 `d/` 안 형제 파일 누락을 못 본다 - 그것은 둘째 층(UntrackedComplete)의 몫이다.
func UncommittedAtMountResolution(mount, obs []string) (equal bool, onlyMount, onlyObs int) {
	folded := FoldToMountDirs(mount, obs)
	oo, om := setDiff(folded, mount)
	return len(oo) == 0 && len(om) == 0, len(om), len(oo)
}

// FoldToMountDirs 는 관측 경로를 마운트의 `d/` 항목으로 접는다(가장 긴 `d/` 가 이긴다).
func FoldToMountDirs(mount, obs []string) []string {
	var dirs []string
	for _, m := range mount {
		if strings.HasSuffix(m, "/") {
			dirs = append(dirs, m)
		}
	}
	sort.Slice(dirs, func(i, j int) bool { return len(dirs[i]) > len(dirs[j]) })
	out := make([]string, 0, len(obs))
	for _, p := range obs {
		f := p
		for _, d := range dirs {
			if strings.HasPrefix(p, d) {
				f = d
				break
			}
		}
		out = append(out, f)
	}
	return out
}

// UntrackedComplete 는 미커밋 둘째 층(파일 단위 완전성)이다: 마운트가 디렉토리 dir(`d/`) 아래에서 실제로 본 미추적 파일 전부와 관측의 그 아래
// 경로를 견준다 - 형제 파일 누락(`d/a` 만 올리고 `d/b` 를 빠뜨림)을 잡는다.
func UntrackedComplete(mountFiles, obs []string, dir string) (equal bool, onlyMount, onlyObs int) {
	var under []string
	for _, p := range obs {
		if strings.HasPrefix(p, dir) {
			under = append(under, p)
		}
	}
	oo, om := setDiff(under, mountFiles)
	return len(oo) == 0 && len(om) == 0, len(om), len(oo)
}

// ObsTreeTop 은 나무 사실의 최상위 목록을 관측의 꼴로 거른다 - 수집기(observe/wire.go)와 그림자 비교가 이 한 벌을 쓴다: gitlink 는 빼고
// (새 최상위 판정 밖), 치환 이름 · 꼴을 못 지나는 이름은 빼고 잘림을 달고, model.ObsTopMax 를 넘으면 자른다.
func ObsTreeTop(names []model.TreeName, validUTF8 func(string) bool) (top []string, truncated bool) {
	top = []string{}
	for _, n := range names {
		switch {
		case n.Gitlink:
		case n.Lossy || !validUTF8(n.Name) || !ObsTopName(n.Name):
			truncated = true
		case len(top) >= model.ObsTopMax:
			truncated = true
		default:
			top = append(top, n.Name)
		}
	}
	return top, truncated
}

// ObsAxisRead 는 저장된 경로 축(observation_worktree.changed · uncommitted) 하나를 푼 것이다.
type ObsAxisRead struct {
	Paths     []string                  `json:"paths"`
	Delta     map[string]model.ObsDelta `json:"delta"`
	Truncated bool                      `json:"truncated"`
}

// DecodeObsAxis 는 저장된 축 JSON 을 푼다. nil 이거나 못 풀면 ok 거짓이다(칸 없음 - fail_obs).
func DecodeObsAxis(s *string) (ObsAxisRead, bool) {
	var a ObsAxisRead
	if s == nil || json.Unmarshal([]byte(*s), &a) != nil {
		return a, false
	}
	return a, true
}

// ObsTreeRead 는 저장된 나무 축 하나를 푼 것이다(obsTreeStored 와 같은 꼴).
type ObsTreeRead = obsTreeStored

// DecodeObsTree 는 저장된 나무 JSON 을 푼다.
func DecodeObsTree(s *string) (ObsTreeRead, bool) {
	var t ObsTreeRead
	if s == nil || json.Unmarshal([]byte(*s), &t) != nil {
		return t, false
	}
	return t, true
}

// DecodeObsErrors 는 저장된 오류 축 JSON(축 → 사유)을 푼다. 못 풀면 빈 지도다.
func DecodeObsErrors(s string) map[string]string {
	m := map[string]string{}
	_ = json.Unmarshal([]byte(s), &m)
	return m
}

// ShadowTreeVerdict 는 나무 축 비교다(I2): (가) 나무 커밋이 기대 커밋(워크트리는 그 head_sha, 기본 나무는 로컬 · 원격 끝 가운데)과 맞는가,
// (나) 발급한 경로 가운데 present 에 빠진 열쇠 수, (다) 마운트 top 을 수집기와 같은 거르기(ObsTreeTop)로 거른 뒤 top · 잘림 · present 가
// 같은가. Missing 은 결과와 따로 센다(빠진 열쇠는 「미확인」이라 다름이 아니다).
type ShadowTreeVerdict struct {
	Result  string
	Missing int
}

// ShadowTreeCompare 는 관측 나무 obs 를 마운트 나무 mount(obs.Commit 과 asked 로 물은 답)와 견준다. want 는 그 나무가 가리켜야 할 커밋들이다.
func ShadowTreeCompare(obs ObsTreeRead, want []string, asked []string, mount model.TreeFacts, mountErr string, validUTF8 func(string) bool) ShadowTreeVerdict {
	var v ShadowTreeVerdict
	for _, p := range asked {
		if _, ok := obs.Present[p]; !ok {
			v.Missing++
		}
	}
	if !slices.Contains(want, obs.Commit) {
		v.Result = ShadowDiffer
		return v
	}
	if mountErr != "" {
		v.Result = ShadowFailMount
		return v
	}
	top, trunc := ObsTreeTop(mount.Top, validUTF8)
	same := slices.Equal(top, obs.Top) && trunc == obs.TopTruncated
	for p, got := range obs.Present {
		if m, ok := mount.Present[p]; !ok || m != got {
			same = false
		}
	}
	v.Result = map[bool]string{true: ShadowEqual, false: ShadowDiffer}[same]
	return v
}

// ObsTreeAt 은 fork 나무 (A)다: 관측 나무들 가운데 커밋이 commit 이고 물은 경로 paths 를 다 품은 것을 낸다. 없으면 ok 거짓(미확인). git 을
// 부르지 않는다.
func ObsTreeAt(trees []ObsTreeRead, commit string, paths []string) (ObsTreeRead, bool) {
	for _, t := range trees {
		if t.Commit != commit {
			continue
		}
		all := true
		for _, p := range paths {
			if _, ok := t.Present[p]; !ok {
				all = false
				break
			}
		}
		if all {
			return t, true
		}
	}
	return ObsTreeRead{}, false
}

// ─────────────────────────────────────────────────────────────────────────────
// 관측 버전 · 추출 (B3)
// ─────────────────────────────────────────────────────────────────────────────

// ShadowVer 는 관측 버전이다: 세대(ShadowGen) · 번호. 번호는 같은 세대 안에서만 뜻이 있다 - 재발급 뒤 낮은 번호는 합법이므로 순서를
// 견주지 않고 같음만 본다.
type ShadowVer struct {
	Gen string
	Seq int64
}

// ShadowCommit 은 적재 커밋 하나의 기록이다(커밋 순번 Num, 커밋 확인 시각 At, 서버 기준 채집 시각, 워크트리 수). Num 은 커밋을 확인한 뒤
// 매기는 서버 안 원자 증가 번호다 - pick 이 본 관측을 시계가 아니라 이 번호로 가른다(ShadowPickSeen).
type ShadowCommit struct {
	Ver        ShadowVer
	Num        int64
	At         time.Time
	ObservedAt time.Time
	Worktrees  int
}

// ShadowPickSeen 은 pick 이 본 관측이 배경 읽기의 행(row)인가다(B3, 커밋 번호). capNum 은 pick 이 카드를 붙잡는 순간(T_cap) 읽은 커밋
// 번호이고, ring 은 배경 읽기 **뒤에** 찍은 그 열쇠의 커밋 고리(hasRing 은 고리가 있었나)다.
//
//   - 행 버전이 고리에 있고 번호 ≤ capNum: 그 커밋은 T_cap 앞에 확인됐다 - 본 것이다.
//   - 행 버전이 고리에 있고 번호 > capNum: pick 뒤에 들어온 관측이다 - superseded(pick 이 본 앞 버전은 이제 없다).
//   - 고리가 있는데 행 버전이 없다: 커밋됐지만 아직 고리에 안 닿은 새 관측이다(커밋 → 기록 사이) - superseded.
//   - 고리가 없다(15분 무활동 만료 · 재기동 · 열쇠 상한): 그 열쇠에 고리를 만들 커밋이 그 뒤로 없었다는 뜻이라 행은 고리보다 앞, 곧
//     T_cap 앞에 커밋됐다 - 본 것이다. 고리가 지워졌다고 유효한 행을 「버전 없음」으로 버리지 않는다(정상 정지가 S5 결함으로 세지 않게).
//
// 시각 창을 쓰지 않으므로 요청 전 관측이 pick 바로 앞에 커밋돼도 빠지지 않는다. 남는 틈: 고리가 없는 열쇠의 첫 커밋이 T_cap 과 배경 읽기
// 사이에 커밋되고 그 기록이 배경 읽기 뒤 고리 찍기보다도 늦으면 본 것으로 센다(커밋 확인과 기록 사이 마이크로초 - 계통 치우침이 아니다).
func ShadowPickSeen(ring []ShadowCommit, hasRing bool, capNum int64, row ShadowVer) bool {
	for _, c := range ring {
		if c.Ver == row {
			return c.Num <= capNum
		}
	}
	return !hasRing
}

// ShadowSlotOf 는 커밋 시각의 추출 칸 번호다.
func ShadowSlotOf(at time.Time, every time.Duration) int64 {
	if every <= 0 {
		every = ShadowSlot
	}
	return at.UnixNano() / int64(every)
}

// ─────────────────────────────────────────────────────────────────────────────
// pick 쌍 (4절)
// ─────────────────────────────────────────────────────────────────────────────

// 기기 몫 상태.
const (
	DevFresh   = "fresh"
	DevQuiet   = "quiet"
	DevUnknown = "unknown"
)

// 미확인 사유(닫힌 목록 - 나쁜 순).
const (
	WhyNone        = "none"
	WhyUnseen      = "unseen"
	WhyStale       = "stale"
	WhySlowCadence = "slow_cadence"
	WhyTruncated   = "truncated"
	WhyAxisError   = "axis_error"
)

// ShadowUnknownWhys 는 미확인 사유 전부(나쁜 순)다.
var ShadowUnknownWhys = []string{WhyNone, WhyUnseen, WhyStale, WhySlowCadence, WhyTruncated, WhyAxisError}

// ShadowDeviceIn 은 기기 몫 하나의 재료다.
type ShadowDeviceIn struct {
	HasRow     bool
	Age        time.Duration // T_cap − observed_at
	LastSeen   time.Time     // machine.last_seen
	ReceivedAt time.Time     // 그 관측의 받은 시각
	HubKnown   bool          // 허브가 received_at 뒤를 아는가(서버가 그 뒤에 떴으면 모른다)
	HubSeen    bool          // 허브가 received_at 뒤 그 기기 스트림이 새로 붙었거나 지금 붙어 있음을 봤다(그 뒤 떨어진 것은 아니다)
	Active     bool          // 그 기기 카드 세션의 마지막 신호가 ShadowActiveSignal 안
	Truncated  bool          // 쓰는 축이 잘렸다
	AxisError  bool          // 쓰는 축이 errors 다
}

// HubStreams 는 기기 스트림 허브에서 한 잠금으로 뜬 사실이다. pick 은 카드를 붙잡는 순간(T_cap) 이것을 떠서 배경 계산에 넘긴다 - 배경에서
// 허브를 다시 읽으면 T_cap 에 붙어 있다 그 뒤 떨어진 기기가 조용함으로 간다(판정은 T_cap 의 사실로만 한다).
type HubStreams struct {
	Born time.Time // 허브가 선 시각 - 그 앞은 모른다
	// Draining 은 드레인이 시작됐다는 것이다 - 드레인이 스트림을 모두 끊으므로 그 뒤의 「안 붙어 있음」은 기기의 조용함이 아니다.
	Draining bool
	// Replayed 는 허브 시계가 뒤로 간 것을 본 때의 그 전 최대 시각이다(영값이면 역행 없음). 이 시각 이하의 시각은 두 번 찍혔을 수 있어
	// 붙은 시각과의 선후를 증명할 수 없다.
	Replayed time.Time
	Attached map[string]time.Time // 기기 → 스트림이 마지막으로 붙은(승격한) 시각. 떨어진 시각은 없다.
	Live     map[string]bool      // 기기 → 지금 붙어 있음
}

// Seen 은 기기 machine 의 스트림이 since(마지막 관측의 받은 시각) 뒤에 **새로 붙었거나** 지금 붙어 있는가(seen)와 허브가 since 뒤를 아는가
// (known)다. since 뒤에 **떨어진** 것은 seen 이 아니다: agent 는 스트림을 붙인 채 관측을 올리므로 since 때 붙어 있다 그 뒤 떨어진 스트림이
// 곧 「관측 뒤 사라진 기기」이고, 그것이 조용함이다. known 은 허브가 since 앞에 섰고 · 드레인 전이고 · since 가 시계 역행으로 다시 찍혔을 수
// 있는 구간(Replayed 이하) 밖일 때만 참이다 - 선후를 증명 못 하면 모른다. 붙은 시각이 since 와 **같으면** 선후를 증명 못 한다(붙은 시각은
// 승격을 확정한 순간의 찍기 시계 최대라 바로 앞에 찍힌 받은 시각과 같을 수 있고, 같은 시계 읽기가 뒤에 찍힐 수도 있다) - 모름이다.
func (h HubStreams) Seen(machine string, since time.Time) (seen, known bool) {
	known = !h.Draining && !since.Before(h.Born) && since.After(h.Replayed)
	if h.Live[machine] {
		return true, known
	}
	at, ok := h.Attached[machine]
	if ok && at.Equal(since) {
		return false, false
	}
	return ok && at.After(since), known
}

// ObsDeviceState 는 기기 몫 하나의 상태다(T-A10): 행 없음 → unknown/none. 나이 ≤ 120초 → fresh(쓰는 축이 잘렸거나 errors 면 unknown/truncated ·
// axis_error). 넘으면: 기기가 그 뒤 말이 없고(last_seen ≤ received_at) 허브가 그 뒤 새로 붙은 스트림도 지금 붙은 스트림도 없음을 **확인**하면
// quiet(관측 때 붙어 있다 그 뒤 떨어진 스트림은 조용함의 근거다), 허브가 모르면 unknown/unseen. 기기가 말했으면(또는 허브가 연결을
// 봤으면) 활동 중이면 stale, 아니면 slow_cadence.
func ObsDeviceState(in ShadowDeviceIn) (state, why string) {
	switch {
	case !in.HasRow:
		return DevUnknown, WhyNone
	case in.Age <= ShadowFreshAge:
		switch {
		case in.Truncated:
			return DevUnknown, WhyTruncated
		case in.AxisError:
			return DevUnknown, WhyAxisError
		}
		return DevFresh, ""
	}
	silent := !in.LastSeen.After(in.ReceivedAt)
	switch {
	case silent && in.HubKnown && !in.HubSeen:
		return DevQuiet, ""
	case silent && !in.HubKnown:
		return DevUnknown, WhyUnseen
	case in.Active:
		return DevUnknown, WhyStale
	}
	return DevUnknown, WhySlowCadence
}

// shadowStateRank 는 「가장 나쁜 것」 순위다(클수록 나쁘다).
func shadowStateRank(state, why string) int {
	switch state {
	case DevFresh:
		return 0
	case DevQuiet:
		return 1
	}
	return 2 + len(ShadowUnknownWhys) - slices.Index(ShadowUnknownWhys, why)
}

// WorseDeviceState 는 둘 가운데 나쁜 것이다.
func WorseDeviceState(s1, w1, s2, w2 string) (string, string) {
	if shadowStateRank(s2, w2) > shadowStateRank(s1, w1) {
		return s2, w2
	}
	return s1, w1
}

// ShadowCardObs 는 카드 하나의 관측 git 몫이다. Known 이 거짓인 축은 그 축만 비운다(나머지로 판정).
type ShadowCardObs struct {
	Changed      []string
	ChangedKnown bool
	Unc          []string
	UncKnown     bool
}

// ShadowCardMount 는 pick 이 실제로 쓴 카드 하나의 git 몫이다(참조 - 조립 뒤 안 바뀐다).
type ShadowCardMount struct {
	Footprint   []string // 조립 전 View.Paths(발자국)
	BranchAdded bool     // 마운트가 브랜치 경로를 더했는가(branchOf: 기본 아님 · 앎, detached 아님)
}

// 관측 판정 결과.
const (
	ObsOverlap   = "overlap"
	ObsNone      = "none"
	ObsNoneQuiet = "none_quiet"
	ObsUnknown   = "unknown"
)

// ShadowPickRejudge 는 pick 의 실제 겹침 판정을 관측으로 다시 부른다(B2): 붙잡은 live 에서 cards 에 있는 세션의 Paths 를 「발자국 ∪ 관측 브랜치
// 경로(마운트가 더한 카드만) ∪ 관측 미커밋」으로 갈고 나머지 인자(paths · self · selfCC · inCall · 형제 프로젝트)는 그대로 OverlapsWithLive 를
// 부른다. 세션마다 overlap · none · unknown(관측 축이 모르는데 안 겹침 - 겹침이 보였으면 잘림이어도 겹침)을 낸다. git 을 부르지 않는다.
func ShadowPickRejudge(paths []string, live []LiveSession, self, selfCC string, inCall []model.Item,
	cards map[string]ShadowCardMount, obs map[string]ShadowCardObs) map[string]string {

	hit := overlapsWith(paths, live, self, selfCC, inCall, func(id string) ([]string, bool) {
		c, ok := cards[id]
		if !ok {
			return nil, false
		}
		o := obs[id]
		p := slices.Clone(c.Footprint)
		if c.BranchAdded && o.ChangedKnown {
			p = append(p, o.Changed...)
		}
		if o.UncKnown {
			p = append(p, o.Unc...)
		}
		return p, true
	})
	out := map[string]string{}
	for _, s := range live {
		c, ok := cards[s.ID]
		if !ok || s.ID == self || sameConversation(selfCC, s.CCSessionID) {
			continue
		}
		o := obs[s.ID]
		switch {
		case hit[s.ID]:
			out[s.ID] = ObsOverlap
		case o.UncKnown && (o.ChangedKnown || !c.BranchAdded):
			out[s.ID] = ObsNone
		default:
			out[s.ID] = ObsUnknown
		}
	}
	return out
}

// ShadowFootprintHits 는 붙잡은 live 의 카드 세션 Paths 를 **발자국만으로** 갈아 같은 판정을 다시 부른 겹침 세션들이다(I4). 여기서 이미
// 겹치는 세션은 git 몫 없이도 양성이라 관측 판정도 늘 겹침이다 - S4 분모(git 몫이 있어야 양성인 쌍)에서 뺀다. git 을 부르지 않는다.
func ShadowFootprintHits(paths []string, live []LiveSession, self, selfCC string, inCall []model.Item,
	cards map[string]ShadowCardMount) map[string]bool {

	return overlapsWith(paths, live, self, selfCC, inCall, func(id string) ([]string, bool) {
		c, ok := cards[id]
		return slices.Clone(c.Footprint), ok
	})
}

// overlapsWith 는 live 에서 paths 가 참을 낸 세션의 Paths 만 갈아 OverlapsWithLive 를 부르고 겹친 세션 id 집합을 낸다(나머지 인자 그대로 -
// 같은 질문). live 자체는 안 바꾼다(붙잡은 참조는 불변이다).
func overlapsWith(paths []string, live []LiveSession, self, selfCC string, inCall []model.Item,
	swap func(id string) ([]string, bool)) map[string]bool {

	live2 := make([]LiveSession, len(live))
	for i, s := range live {
		live2[i] = s
		if p, ok := swap(s.ID); ok {
			live2[i].Paths = p
		}
	}
	hit := map[string]bool{}
	for _, ov := range OverlapsWithLive(paths, live2, self, selfCC, inCall) {
		hit[ov.SessionID] = true
	}
	return hit
}

// 놓침 분류.
const (
	MissWrong       = "wrong"
	MissAged        = "aged"
	MissResolution  = "resolution_artifact"
	ShadowMissNever = ""
)

// ShadowMissClasses 는 놓침 분류 전부다.
var ShadowMissClasses = []string{MissWrong, MissAged, MissResolution}

// ShadowResolutionArtifact 는 마운트 양성이 `d/` 요약 때문인가다(I3): 겹침 쌍의 상대 경로가 모두 `d/` 이고, 그 디렉토리의 실제 미추적
// 파일(untracked - 마운트 정밀 표본)을 알며 그 어느 것도 대상 경로와 안 겹친다. 하나라도 모르면 거짓(놓침으로 센다).
func ShadowResolutionArtifact(pairs [][2]string, untracked map[string][]string) bool {
	if len(pairs) == 0 {
		return false
	}
	for _, p := range pairs {
		files, ok := untracked[p[1]]
		if !strings.HasSuffix(p[1], "/") || !ok {
			return false
		}
		if PathsOverlap([]string{p[0]}, files) {
			return false
		}
	}
	return true
}

// ShadowArtifactLagMax 는 해상도 산물 면제에 쓰는 증거(마운트 미추적 파일 목록)를 T_cap 뒤 이 안에 읽었어야 한다는 상한이다. 목록은
// pick 뒤에 읽으므로 그 사이 대상 파일이 지워지면 진짜 놓침도 산물로 보인다 - 같은 시점이라 부를 수 있는 폭(관측 나이의 wrong 문턱과
// 같다) 밖에서 읽은 목록으로는 면제하지 않는다.
const ShadowArtifactLagMax = ShadowWrongAge

// ShadowMissClass 는 놓침(마운트 overlap · 관측 none) 하나의 분류다: 해상도 산물이고 그 증거를 T_cap 뒤 ShadowArtifactLagMax 안에 읽었으면
// resolution_artifact, 아니면 그 기기 관측 나이로 ≤ 5초 wrong, 넘으면 aged.
func ShadowMissClass(artifact bool, evidenceLag, age time.Duration) string {
	switch {
	case artifact && evidenceLag <= ShadowArtifactLagMax:
		return MissResolution
	case age <= ShadowWrongAge:
		return MissWrong
	}
	return MissAged
}

// ShadowPhase 는 시간대다: 카드 세션의 마지막 신호가 tcap 에서 ShadowActiveSignal 안이면 active.
func ShadowPhase(lastSignal, tcap time.Time) string {
	if !lastSignal.IsZero() && tcap.Sub(lastSignal) <= ShadowActiveSignal {
		return "active"
	}
	return "idle"
}

// ShadowAgeBuckets 는 나이 히스토그램의 칸 상한(초)이다 - 기준값(5 · 30 · 120)이 칸 경계다.
var ShadowAgeBuckets = []float64{1, 2, 5, 10, 20, 30, 60, 120, 300, 1800, 3600}

// ShadowHist 는 칸별(누적 아님) 수 · 합 · 수다. 마지막 칸 밖은 Count 에만 있다.
type ShadowHist struct {
	Buckets []int64 `json:"b"`
	Count   int64   `json:"n"`
	Sum     float64 `json:"s"`
}

// Observe 는 표본 하나를 더한다.
func (h *ShadowHist) Observe(sec float64) {
	if len(h.Buckets) != len(ShadowAgeBuckets) {
		h.Buckets = make([]int64, len(ShadowAgeBuckets))
	}
	h.Count++
	h.Sum += sec
	for i, b := range ShadowAgeBuckets {
		if sec <= b {
			h.Buckets[i]++
			return
		}
	}
}

func (h *ShadowHist) merge(o ShadowHist) {
	if len(o.Buckets) == 0 && o.Count == 0 {
		return
	}
	if len(h.Buckets) != len(ShadowAgeBuckets) {
		h.Buckets = make([]int64, len(ShadowAgeBuckets))
	}
	for i := range o.Buckets {
		h.Buckets[i] += o.Buckets[i]
	}
	h.Count += o.Count
	h.Sum += o.Sum
}

// ─────────────────────────────────────────────────────────────────────────────
// 계수 (5.2)
// ─────────────────────────────────────────────────────────────────────────────

// ShadowAxisCount 는 축 하나의 계수다. 예정 = equal + differ + fail_obs + fail_mount + 미실행 합 + 유실(Balance). moved · unresolved 는 differ 의
// 하위 분류다(differ 에 이미 들었다).
type ShadowAxisCount struct {
	Planned    int64            `json:"planned"`
	Equal      int64            `json:"equal"`
	Differ     int64            `json:"differ"`
	Moved      int64            `json:"moved"`
	Unresolved int64            `json:"unresolved"`
	FailObs    int64            `json:"fail_obs"`
	FailMount  int64            `json:"fail_mount"`
	NotRun     map[string]int64 `json:"not_run"`
}

// Add 는 결과 하나를 더한다(ShadowEqual · ShadowDiffer · ShadowFailObs · ShadowFailMount).
func (c *ShadowAxisCount) Add(result string) {
	switch result {
	case ShadowEqual:
		c.Equal++
	case ShadowDiffer:
		c.Differ++
	case ShadowFailObs:
		c.FailObs++
	case ShadowFailMount:
		c.FailMount++
	}
}

// Skip 은 미실행 n 개를 더한다.
func (c *ShadowAxisCount) Skip(why string, n int64) {
	if n <= 0 {
		return
	}
	if c.NotRun == nil {
		c.NotRun = map[string]int64{}
	}
	c.NotRun[why] += n
}

// Done 은 결말이 난 수다(비교 + 실패 + 미실행).
func (c ShadowAxisCount) Done() int64 {
	n := c.Equal + c.Differ + c.FailObs + c.FailMount
	for _, v := range c.NotRun {
		n += v
	}
	return n
}

// Balance 는 예정 = 결말 + 유실이 성립하는가와 유실 수다. 결말이 예정보다 많으면(세는 자리의 결함) 성립하지 않는다 - 그 축은 판정 불가다.
func (c ShadowAxisCount) Balance() (lost int64, ok bool) {
	lost = c.Planned - c.Done()
	return lost, lost >= 0
}

func (c *ShadowAxisCount) merge(o ShadowAxisCount) {
	c.Planned += o.Planned
	c.Equal += o.Equal
	c.Differ += o.Differ
	c.Moved += o.Moved
	c.Unresolved += o.Unresolved
	c.FailObs += o.FailObs
	c.FailMount += o.FailMount
	for k, v := range o.NotRun {
		c.Skip(k, v)
	}
}

// ShadowPickCount 는 기기 몫 계수다(역할/시간대마다).
type ShadowPickCount struct {
	Devices    int64            `json:"devices"`
	Superseded int64            `json:"superseded"`
	Fresh      int64            `json:"fresh"`
	Quiet      int64            `json:"quiet"`
	Unknown    map[string]int64 `json:"unknown"`
	Age        ShadowHist       `json:"age_hist"`
}

// Merge 는 o 를 더한다.
func (c *ShadowPickCount) Merge(o ShadowPickCount) {
	c.Devices += o.Devices
	c.Superseded += o.Superseded
	c.Fresh += o.Fresh
	c.Quiet += o.Quiet
	for k, v := range o.Unknown {
		if c.Unknown == nil {
			c.Unknown = map[string]int64{}
		}
		c.Unknown[k] += v
	}
	c.Age.merge(o.Age)
}

// ShadowTally 는 프로젝트 하나(범위 하나)의 계수다 - 배치 한 줄의 몸이자 /metrics 누계의 단위다.
type ShadowTally struct {
	Pairs   map[string]*ShadowAxisCount `json:"pairs"`
	Precise ShadowAxisCount             `json:"precise"`
	// PickJobs 는 pick 작업 수(done · busy · read_failed · cancelled - 종료 때 접수했지만 안 돈 것).
	PickJobs map[string]int64            `json:"pick_jobs"`
	Pick     map[string]*ShadowPickCount `json:"pick"` // "<역할>/<시간대>"
	Overlap  map[string]int64            `json:"overlap"`
	Missed   map[string]int64            `json:"missed"`
	// MountPositiveComparable 는 S4 의 분모다: 관측이 알았던(none · none_quiet · overlap) 마운트 양성 가운데 **git 몫이 있어야 양성인** 쌍
	// (발자국만으로 다시 판정하면 안 겹치는 것). 발자국만으로 이미 겹치는 쌍은 관측 판정도 늘 겹침이라 두 판정이 어긋날 수 없다 -
	// 그 수는 FootprintPositive 로 따로 보인다(분모를 묽히지 않는다).
	MountPositiveComparable int64            `json:"mount_positive_comparable"`
	FootprintPositive       int64            `json:"footprint_positive"`
	ForkTree                map[string]int64 `json:"fork_tree"`
	TreeMissing             int64            `json:"tree_missing"`
	Suppressed              int64            `json:"suppressed"`
	ShadowGit               int64            `json:"shadow_git"`
}

// NewShadowTally 는 빈 계수다(축 · 사유 칸을 늘 다 만든다 - 0 과 「안 잼」을 섞지 않는다).
func NewShadowTally() *ShadowTally {
	t := &ShadowTally{Pairs: map[string]*ShadowAxisCount{}, PickJobs: map[string]int64{}, Pick: map[string]*ShadowPickCount{},
		Overlap: map[string]int64{}, Missed: map[string]int64{}, ForkTree: map[string]int64{}}
	for _, a := range ShadowAxes {
		t.Pairs[a] = &ShadowAxisCount{}
	}
	return t
}

// Axis 는 축 계수다(없으면 만든다).
func (t *ShadowTally) Axis(a string) *ShadowAxisCount {
	c, ok := t.Pairs[a]
	if !ok {
		c = &ShadowAxisCount{}
		t.Pairs[a] = c
	}
	return c
}

// PickOf 는 역할/시간대 계수다.
func (t *ShadowTally) PickOf(role, phase string) *ShadowPickCount {
	k := role + "/" + phase
	c, ok := t.Pick[k]
	if !ok {
		c = &ShadowPickCount{}
		t.Pick[k] = c
	}
	return c
}

// Empty 는 아무것도 안 셌는가다.
func (t *ShadowTally) Empty() bool {
	for _, c := range t.Pairs {
		if c.Planned != 0 || c.Done() != 0 || c.Moved != 0 || c.Unresolved != 0 {
			return false
		}
	}
	return t.Precise.Planned == 0 && t.Precise.Done() == 0 && len(t.PickJobs) == 0 && len(t.Pick) == 0 && t.Suppressed == 0 &&
		t.ShadowGit == 0 && len(t.Missed) == 0
}

// Merge 는 o 를 더한다.
func (t *ShadowTally) Merge(o *ShadowTally) {
	for a, c := range o.Pairs {
		t.Axis(a).merge(*c)
	}
	t.Precise.merge(o.Precise)
	for k, v := range o.PickJobs {
		t.PickJobs[k] += v
	}
	for k, c := range o.Pick {
		role, phase, _ := strings.Cut(k, "/")
		t.PickOf(role, phase).Merge(*c)
	}
	for k, v := range o.Overlap {
		t.Overlap[k] += v
	}
	for k, v := range o.Missed {
		t.Missed[k] += v
	}
	t.MountPositiveComparable += o.MountPositiveComparable
	t.FootprintPositive += o.FootprintPositive
	for k, v := range o.ForkTree {
		t.ForkTree[k] += v
	}
	t.TreeMissing += o.TreeMissing
	t.Suppressed += o.Suppressed
	t.ShadowGit += o.ShadowGit
}

// ShadowTallyLine 은 obs.shadow.tally 의 프로젝트 줄이다. (Boot, Batch, Scope) 가 중복 제거 열쇠다 - 결과 모름 재시도는 같은 열쇠로 다시 쓴다.
type ShadowTallyLine struct {
	V       int    `json:"v"`
	ShadowV int    `json:"shadow_v"`
	Boot    string `json:"boot"`
	Batch   int64  `json:"batch"`
	From    string `json:"from"`
	To      string `json:"to"`
	AliveS  int64  `json:"alive_s"`
	Server  string `json:"server"`
	Scope   string `json:"scope"`
	Project string `json:"-"`
	MountFP string `json:"machine_fp,omitempty"`
	*ShadowTally
}

// ShadowServerLine 은 obs.shadow.tally 의 서버 줄이다(scope 없음): 그 배치 동안의 차분.
type ShadowServerLine struct {
	V          int                   `json:"v"`
	ShadowV    int                   `json:"shadow_v"`
	Boot       string                `json:"boot"`
	Batch      int64                 `json:"batch"`
	From       string                `json:"from"`
	To         string                `json:"to"`
	AliveS     int64                 `json:"alive_s"`
	Server     string                `json:"server"`
	Locks      map[string]ShadowWait `json:"locks"`       // 잠금 공간마다(BEGIN 왕복 포함 - 상한으로 읽는다)
	PoolWaits  int64                 `json:"pool_waits"`  // 풀 대기 수(보고 전용)
	PoolWaitS  float64               `json:"pool_wait_s"` // 풀 대기 합
	ObsPut     map[string]int64      `json:"obs_put"`
	AgeAtLoad  map[string]ShadowHist `json:"age_at_load"` // 역할(mount · other)마다
	Batches    map[string]int64      `json:"batches"`
	EventsSent map[string]int64      `json:"events"`
}

// ShadowWait 는 잠금 대기 차분 하나다(칸은 store.LockWaitBuckets).
type ShadowWait struct {
	Buckets     []uint64 `json:"b"`
	Count       uint64   `json:"n"`
	Sum         float64  `json:"s"`
	NotAcquired uint64   `json:"not_acquired"`
}

// ShadowBeat 는 맥박 하나의 덮음이다(I5): 직전 맥박과 벽시계 차 dWall · 단조 시계 차 dMono 가 둘 다 0 이상 ShadowBeatGapMax 이하일 때만 그
// 단조 차를 덮음에 더한다. 넘거나 벽시계가 뒤로 갔으면 배치를 끊는다(그 사이는 덮음에 안 든다 - 잠든 시간 · 멈춘 프로세스).
func ShadowBeat(dWall, dMono time.Duration) (alive time.Duration, cut bool) {
	if dWall < 0 || dMono < 0 || dWall > ShadowBeatGapMax || dMono > ShadowBeatGapMax {
		return 0, true
	}
	return dMono, false
}

// ─────────────────────────────────────────────────────────────────────────────
// 불일치 이벤트 (5.1)
// ─────────────────────────────────────────────────────────────────────────────

// ShadowDisagree 는 obs.disagree payload 다. 원문(경로 · 브랜치 · 워크트리 · 오류 문구 · 자격)을 싣는 칸이 없다 - 개수 · 닫힌 코드 · 지문뿐이다.
type ShadowDisagree struct {
	V           int      `json:"v"`
	ShadowV     int      `json:"shadow_v"`
	Boot        string   `json:"boot"`
	MachineFP   string   `json:"machine_fp"`
	Role        string   `json:"role"`
	Scope       string   `json:"scope"`
	Axis        string   `json:"axis"`
	Class       string   `json:"class"`
	WorktreeFP  string   `json:"wt_fp,omitempty"`
	NObs        int      `json:"n_obs"`
	NMount      int      `json:"n_mount"`
	NOnlyObs    int      `json:"n_only_obs"`
	NOnlyMount  int      `json:"n_only_mount"`
	OnlyObsFP   []string `json:"only_obs_fp,omitempty"`
	OnlyMountFP []string `json:"only_mount_fp,omitempty"`
	ObsAgeMS    int64    `json:"obs_age_ms"`
	LagMS       int64    `json:"lag_ms"`
	Reason      string   `json:"reason,omitempty"`
}

// ShadowFPs 는 원문 목록의 지문을 ShadowFPListMax 개까지 낸다.
func ShadowFPs(project string, raws []string) []string {
	var out []string
	for i, r := range raws {
		if i >= ShadowFPListMax {
			break
		}
		out = append(out, ShadowFP(project, r))
	}
	return out
}

// ShadowDisagreeBody 는 payload 를 직렬화한다 - ShadowEventBytesMax 를 넘으면 지문 목록을 비운다(개수는 남는다).
func ShadowDisagreeBody(d ShadowDisagree) []byte {
	raw, _ := json.Marshal(d)
	if len(raw) > ShadowEventBytesMax {
		d.OnlyObsFP, d.OnlyMountFP = nil, nil
		raw, _ = json.Marshal(d)
	}
	return raw
}

// ShadowEventBudget 은 obs.disagree 의 예산이다: (프로젝트, 축)마다 순간 ShadowEventBurst · ShadowEventRefill 마다 하나 회복, 전체 시간당
// ShadowEventHourMax. 기동 때 원장에서 지난 1시간 수를 세어 시작한다(재기동해도 다시 차지 않는다). 순수 상태다 - 부르는 쪽이 잠금을 쥔다.
type ShadowEventBudget struct {
	cells map[string]*budgetCell
	hour  []time.Time
}

type budgetCell struct {
	tokens float64
	at     time.Time
}

// NewShadowEventBudget 은 지난 1시간에 이미 낸 수 pastHour 로 시작하는 예산이다(그 수만큼 지금 낸 것으로 친다 - 보수적).
func NewShadowEventBudget(now time.Time, pastHour int) *ShadowEventBudget {
	b := &ShadowEventBudget{cells: map[string]*budgetCell{}}
	for i := 0; i < pastHour; i++ {
		b.hour = append(b.hour, now)
	}
	return b
}

// Allow 는 열쇠 key 의 이벤트 하나를 now 에 내도 되는가다(된다면 예산을 쓴다).
func (b *ShadowEventBudget) Allow(key string, now time.Time) bool {
	cut := now.Add(-time.Hour)
	keep := b.hour[:0]
	for _, t := range b.hour {
		if t.After(cut) {
			keep = append(keep, t)
		}
	}
	b.hour = keep
	c, ok := b.cells[key]
	if !ok {
		c = &budgetCell{tokens: ShadowEventBurst, at: now}
		b.cells[key] = c
	}
	if el := now.Sub(c.at); el > 0 {
		c.tokens = min(ShadowEventBurst, c.tokens+float64(el)/float64(ShadowEventRefill))
		c.at = now
	}
	if len(b.hour) >= ShadowEventHourMax || c.tokens < 1 {
		return false
	}
	c.tokens--
	b.hour = append(b.hour, now)
	return true
}
