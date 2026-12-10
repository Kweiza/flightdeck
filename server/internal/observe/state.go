package observe

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/kweiza/flightdeck/internal/durable"
	"github.com/kweiza/flightdeck/internal/filelock"
	"github.com/kweiza/flightdeck/internal/model"
)

// 로컬 파일(뿌리 = ~/.flightdeck/obs, 디렉토리 0700 · 파일 0600). 꼴 판은 파일 이름에 있다 - 옛 판 · 새 판이 서로의 파일을 덮지 않는다.
// 목적지 열쇠(destKey)는 서버 주소의 origin + 기준 경로(Target.Dest)의 해시다 - 같은 호스트의 두 서비스 경로가 상태를 나누지 않는다.
//
//	on                                켜기 스위치(있음 · 없음만 뜻한다) - 없으면 자동 관측이 꺼져 있다
//	git.lock · git-v1.json            기기 전체의 git 실행 장부(지난 1분 git 예산)
//	child.log                         훅 자식의 로그(크기 상한)
//	<destKey>/send.lock               Once 의 잠금 - 아래 셋은 이 잠금 안에서만 읽고 쓴다
//	<destKey>/server-v1.json          능력 · 물러섬 · 자격 물러섬 · 예산 · 미도달 물러섬
//	<destKey>/<proj>.seq              순번(seq.go)
//	<destKey>/<proj>.state-v1.json    tree_paths · want · 답 캐시 · 마지막 결과 · 시도 시각 · 다시 시도 물러섬 · 지문
//	<destKey>/hint-v1-<proj>-<cd>.json  세션 단서(원자 교체만) - 이름에 프로젝트 열쇠가 있어 같은 프로젝트의 단서만 골라 읽는다

const (
	onName         = "on"
	gitLockName    = "git.lock"
	gitLedgerName  = "git-v1.json"
	sendLockName   = "send.lock"
	serverName     = "server-v1.json"
	stateSuffix    = ".state-v1.json"
	seqSuffix      = ".seq"
	hintPrefix     = "hint-v1-"
	hintSuffix     = ".json"
	answeredMax    = 512
	historyMax     = 10
	stateSchema    = 1
	hintSchema     = 1
	gitSchema      = 1
	stateBytesMax  = 4 << 20
	hintBytesMax   = 64 << 10
	serverBytesMax = 64 << 10
	gitBytesMax    = 256 << 10
	gitEventsMax   = 2048 // 장부의 사건 수 상한(1분 창 밖은 늘 버린다)
)

// OnPath 는 자동 관측 켜기 스위치 파일이다.
func OnPath(root string) string { return filepath.Join(root, onName) }

// AutoOn 은 자동 관측(훅 자식 · 요청 전 동기 관측)이 켜졌는가다. 기본은 꺼짐이다: FD_OBSERVE=1 이거나 켜기 파일이 있어야 켜지고,
// FD_OBSERVE=0 은 켜기 파일이 있어도 끈다. 사람이 부르는 fd observe 는 이 스위치와 무관하게 돈다(Kind 가 KindManual).
func AutoOn(root string, getenv func(string) string) bool {
	on, _ := AutoSource(root, getenv)
	return on
}

// 자동 관측 스위치를 정한 자리(AutoSource).
const (
	AutoByEnv  = "env"  // 그 프로세스 환경의 FD_OBSERVE(0 · 1)
	AutoByFile = "file" // 켜기 파일(있음 · 없음)
)

// AutoSource 는 AutoOn 과 그것을 정한 자리다 - FD_OBSERVE 는 그 환경을 본 프로세스에서만 이긴다(서비스로 도는 fd agent 에는 셸의
// FD_OBSERVE 가 안 간다). 진단은 셸의 값과 agent 맥박이 실은 값을 맞대 차이를 말한다.
func AutoSource(root string, getenv func(string) string) (on bool, by string) {
	if getenv != nil {
		switch getenv("FD_OBSERVE") {
		case "0":
			return false, AutoByEnv
		case "1":
			return true, AutoByEnv
		}
	}
	_, err := os.Lstat(OnPath(root))
	return err == nil, AutoByFile
}

func destDir(root, destKey string) string { return filepath.Join(root, destKey) }
func projKey(project string) string       { return keyOf(project, 32) }
func seqPath(root string, t Target) string {
	return filepath.Join(destDir(root, t.DestKey), projKey(t.Project)+seqSuffix)
}
func statePath(root string, t Target) string {
	return filepath.Join(destDir(root, t.DestKey), projKey(t.Project)+stateSuffix)
}
func serverPath(root, destKey string) string {
	return filepath.Join(destDir(root, destKey), serverName)
}

// ServerState 는 목적지 하나의 상태다.
type ServerState struct {
	Schema int    `json:"schema"`
	Dest   string `json:"dest"`
	// 능력: Known 이면 Observations 가 CheckedAt 의 답이다(양성 1시간 · 음성 15분 기억 - 사람 관측은 음성 기억을 믿지 않고 다시 잰다).
	CapKnown     bool      `json:"cap_known"`
	Observations bool      `json:"observations"`
	CapBuild     string    `json:"cap_build"`
	CapAt        time.Time `json:"cap_at"`
	BackoffUntil time.Time `json:"backoff_until"` // 429 · 503 · 5xx · 불명
	BackoffWhy   string    `json:"backoff_why"`
	Cred         CredBack  `json:"cred"`
	Budget       Bucket    `json:"budget"`
	Unreach      Retry     `json:"unreach"` // 미도달 지수 물러섬(자동 관측만 지킨다)
}

// Retry 는 지수 물러섬이다: 첫 30초, 거듭할 때마다 두 배, 5분 상한. 자동 관측만 지킨다 - 사람이 부른 관측은 넘는다.
type Retry struct {
	Until time.Time     `json:"until"`
	Step  time.Duration `json:"step"`
	Why   string        `json:"why,omitempty"`
}

const (
	retryFirst = 30 * time.Second
	retryCap   = 5 * time.Minute
)

// bump 는 한 번 더 실패한 물러섬이다. 순수 함수다.
func (r Retry) bump(now time.Time, why string) Retry {
	step := retryFirst
	if r.Step > 0 {
		step = min(r.Step*2, retryCap)
	}
	return Retry{Until: now.Add(step), Step: step, Why: why}
}

// CredBack 은 자격 물러섬이다: 같은 자격(CredFP)의 401 · 403 은 1분부터 두 배씩 30분까지. 토큰이 바뀌면 곧바로 풀린다.
type CredBack struct {
	CredFP string        `json:"cred_fp"`
	Until  time.Time     `json:"until"`
	Step   time.Duration `json:"step"`
}

// StoredWant 는 서버가 이 대상에 물은 것이다 - 받은 (목적지, project, 자격) 과 시각을 함께 둔다.
type StoredWant struct {
	Dest      string                  `json:"dest"`
	Project   string                  `json:"project"`
	CredFP    string                  `json:"cred_fp"`
	At        time.Time               `json:"at"`
	Ancestry  []model.ObsWantAncestry `json:"ancestry"`
	Files     []model.ObsWantFile     `json:"files"`
	TreePaths []string                `json:"tree_paths,omitempty"`
}

// Record 는 관측 시도 한 번의 기록이다(상태 · --status · 로그가 같은 값). 오류 원문은 없다(Skip · Reason 은 사유 코드).
type Record struct {
	At        time.Time `json:"at"`
	Outcome   string    `json:"outcome"`
	Skip      string    `json:"skip,omitempty"`
	Reason    string    `json:"reason,omitempty"`
	Load      string    `json:"load,omitempty"`
	Code      string    `json:"code,omitempty"`
	Seq       int64     `json:"seq,omitempty"`
	AgeMS     int64     `json:"age_ms,omitempty"`
	Worktrees int       `json:"worktrees"`
	GitExecs  int64     `json:"git_execs"`
	Bytes     int       `json:"bytes"`
	CollectMS int64     `json:"collect_ms"`
	Trigger   string    `json:"trigger"`
}

// SkipRecord 는 잠금 안에서 시도 없이(git · 네트워크 0) 건너뛴 마지막 기록이다.
type SkipRecord struct {
	At      time.Time `json:"at"`
	Skip    string    `json:"skip"`
	Trigger string    `json:"trigger"`
}

// RepoState 는 (목적지, project) 하나의 상태다. 대상의 정체(목적지 · project · 자격 · 저장소 · 디렉토리 정체)가 지금과 다르면 통째로
// 모름이다.
type RepoState struct {
	Schema    int    `json:"schema"`
	Dest      string `json:"dest"`
	Project   string `json:"project"`
	CredFP    string `json:"cred_fp"`
	CommonDir string `json:"common_dir"`
	DirID     string `json:"dir_id"`
	// TreePaths 의 세 상태: nil(모름 - 나무를 안 싣는다) · 빈 목록(서버에 정의가 없다 - 안 싣는다) · 목록(싣는다).
	TreePaths      *[]string         `json:"tree_paths"`
	Want           *StoredWant       `json:"want,omitempty"`
	Answered       map[string]string `json:"answered,omitempty"` // "sha tip" → ancestor | not-ancestor
	AnsweredOrder  []string          `json:"answered_order,omitempty"`
	Fingerprint    []string          `json:"fingerprint,omitempty"`
	NoProjectUntil time.Time         `json:"no_project_until"`
	NextAfterS     int               `json:"next_after_s"`
	AttemptAt      time.Time         `json:"attempt_at"` // 마지막 시도(git · 네트워크를 쓴 관측 - 성공 · 실패 · 버림 모두)
	SentAt         time.Time         `json:"sent_at"`    // 마지막 올림(accepted · unchanged)
	Retry          Retry             `json:"retry"`      // 결과 모름 · 채집 실패 · 결함의 지수 물러섬(자동 관측만 지킨다)
	Last           *Record           `json:"last,omitempty"`
	LastSkip       *SkipRecord       `json:"last_skip,omitempty"`
	History        []Record          `json:"history,omitempty"`
}

// matches 는 이 상태가 지금 대상의 것인가다.
func (s RepoState) matches(t Target) bool {
	return s.Schema == stateSchema && s.Dest == t.Dest && s.Project == t.Project && s.CredFP == t.CredFP && s.CommonDir == t.CommonDir &&
		s.DirID == t.DirID
}

func freshRepoState(t Target) RepoState {
	return RepoState{Schema: stateSchema, Dest: t.Dest, Project: t.Project, CredFP: t.CredFP, CommonDir: t.CommonDir, DirID: t.DirID}
}

// readJSON 은 상한 안의 일반 파일을 푼다. 없으면 ok 거짓 · 오류 없음, 깨졌으면 ok 거짓(다음 성공이 덮는다).
func readJSON(path string, max int64, v any) bool {
	fi, err := os.Lstat(path)
	if err != nil || !fi.Mode().IsRegular() || fi.Size() > max {
		return false
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	return json.Unmarshal(raw, v) == nil
}

func loadServer(root string, t Target) ServerState {
	var s ServerState
	if !readJSON(serverPath(root, t.DestKey), serverBytesMax, &s) || s.Schema != stateSchema || s.Dest != t.Dest {
		return ServerState{Schema: stateSchema, Dest: t.Dest}
	}
	return s
}

// LoadRepoState 는 대상의 상태다(없음 · 깨짐 · 다른 정체면 새 상태). --status 도 읽는다.
func LoadRepoState(root string, t Target) RepoState {
	var s RepoState
	if !readJSON(statePath(root, t), stateBytesMax, &s) || !s.matches(t) {
		return freshRepoState(t)
	}
	return s
}

// LoadServerState 는 목적지의 상태다(--status 용 읽기).
func LoadServerState(root string, t Target) ServerState { return loadServer(root, t) }

func marshal(v any) []byte {
	raw, err := json.Marshal(v)
	if err != nil { // 글 · 수 · 시각 · 맵만 담은 값이다
		panic(err)
	}
	return raw
}

// privateDir 는 0700 디렉토리를 만들고 그 실경로를 낸다(잠금 · 파일은 실경로에서).
func privateDir(dir string) (string, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(dir)
}

// writeQuick 은 fsync 없는 원자 교체다(임시 파일 + rename). 잃어도 되는 값(훅 예약 · git 장부)만 쓴다 - 훅 지연에 fsync 를 더하지 않는다.
func writeQuick(path string, b []byte) error {
	dir, name := filepath.Split(path)
	f, err := os.CreateTemp(dir, "."+name+".tmp-")
	if err != nil {
		return err
	}
	tmp := f.Name()
	_, werr := f.Write(b)
	cerr := f.Close()
	if werr == nil {
		werr = cerr
	}
	if werr == nil {
		werr = os.Rename(tmp, path)
	}
	if werr != nil {
		os.Remove(tmp)
	}
	return werr
}

// lockAt 는 dir/name 을 잡는다. wait 이 0 이면 한 번만 잰다. 못 잡으면 SkipBusy, 플랫폼에 기구가 없으면 SkipNoLock.
func lockAt(dir, name string, wait time.Duration) (release func(), skip Skip, err error) {
	if !filelock.Supported {
		return nil, SkipNoLock, nil
	}
	dir, err = privateDir(dir)
	if err != nil {
		return nil, "", err
	}
	f, err := os.OpenFile(filepath.Join(dir, name), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, "", err
	}
	ok, err := filelock.Acquire(f, wait, 5*time.Millisecond)
	if err != nil || !ok {
		f.Close()
		if err != nil {
			return nil, "", err
		}
		return nil, SkipBusy, nil
	}
	return func() { filelock.Unlock(f); f.Close() }, "", nil
}

// lockFile 은 목적지의 send.lock 을 잡는다.
func lockFile(root, destKey string, wait time.Duration) (release func(), skip Skip, err error) {
	return lockAt(destDir(root, destKey), sendLockName, wait)
}

// ── git 장부(기기 전체) ──────────────────────────────────────────────────────────────────────────────────────────────

// GitPerMinute 는 자동 관측의 기기 전체 git 예산이다(지난 1분 git 실행 수가 이 이상이면 자동 관측은 건너뛴다).
const GitPerMinute = 60

// GitEvent 는 관측 한 번이 띄운 git 실행 수다(PUT 없이 끝난 채집 · 버림 포함).
type GitEvent struct {
	At time.Time `json:"at"`
	N  int64     `json:"n"`
}

// GitLedger 는 기기 전체의 git 실행 장부다(지난 1분만 남는다).
type GitLedger struct {
	Schema int        `json:"schema"`
	Events []GitEvent `json:"events"`
}

// LastMinute 는 now 앞 1분의 git 실행 합이다. 순수 함수다. 미래 시각(시계가 뒤로 간 기록)도 센다 - 시계를 뒤로 돌려 예산을 비우지 않게.
func (l GitLedger) LastMinute(now time.Time) int64 {
	var n int64
	for _, e := range l.Events {
		if now.Sub(e.At) < time.Minute {
			n += e.N
		}
	}
	return n
}

// LoadGitLedger 는 장부를 읽는다(없음 · 깨짐이면 빈 장부).
func LoadGitLedger(root string) GitLedger {
	var l GitLedger
	if !readJSON(filepath.Join(root, gitLedgerName), gitBytesMax, &l) || l.Schema != gitSchema {
		return GitLedger{Schema: gitSchema}
	}
	return l
}

// addGitExecs 는 장부에 n 을 더한다(git.lock 안에서 읽고-고쳐-쓰기, 1분 밖은 버린다).
func addGitExecs(root string, now time.Time, n int64) error {
	if n <= 0 {
		return nil
	}
	release, skip, err := lockAt(root, gitLockName, time.Second)
	if err != nil {
		return err
	}
	if skip == SkipBusy {
		return errors.New("git 장부 잠금을 못 잡았다")
	}
	if release != nil {
		defer release()
	}
	l := LoadGitLedger(root)
	keep := l.Events[:0]
	for _, e := range l.Events {
		if now.Sub(e.At) < time.Minute {
			keep = append(keep, e)
		}
	}
	keep = append(keep, GitEvent{At: now, N: n})
	if len(keep) > gitEventsMax {
		keep = keep[len(keep)-gitEventsMax:]
	}
	l.Events = keep
	return writeQuick(filepath.Join(root, gitLedgerName), marshal(l))
}

// ── 세션 단서 ────────────────────────────────────────────────────────────────────────────────────────────────────────

// hintName 은 저장소(실경로 commonDir)가 project 를 주장하는 단서 파일 이름이다.
func hintName(project, commonDir string) string {
	return hintPrefix + projKey(project) + "-" + keyOf(commonDir, 32) + hintSuffix
}

// WriteHint 는 세션 단서를 원자 교체로 쓴다. h.CommonDir 는 실경로로 풀어 적는다(심볼릭 별칭이 다른 단서가 되지 않게). 같은 저장소가
// 다른 프로젝트를 주장하던 옛 단서는 지운다. cmd/fd 의 세션 열기가 서버에서 새로 온 응답일 때만 부른다.
func WriteHint(root string, h Hint) error {
	real, err := filepath.EvalSymlinks(h.CommonDir)
	if err != nil {
		return err
	}
	h.CommonDir, h.Schema = real, hintSchema
	dir, err := privateDir(destDir(root, DestKey(h.Dest)))
	if err != nil {
		return err
	}
	name := hintName(h.Project, real)
	if err := durable.ReplaceFile(filepath.Join(dir, name), marshal(h)); err != nil {
		return err
	}
	ents, _ := os.ReadDir(dir)
	for _, e := range ents {
		if n := e.Name(); n != name && strings.HasPrefix(n, hintPrefix) && strings.HasSuffix(n, "-"+keyOf(real, 32)+hintSuffix) {
			os.Remove(filepath.Join(dir, n))
		}
	}
	return nil
}

// loadHintFiles 는 dest 아래 단서 가운데 이름이 match 를 지나는 것만 읽는다. 저장된 공통 디렉토리를 **지금** 실경로로 다시 풀어
// Real · DirExists 를 채운다 - 같은 저장소를 다른 별칭으로 적은 단서는 같은 Real 이 되어 하나로 센다.
func loadHintFiles(root, dest string, match func(name string) bool) []Hint {
	dir := destDir(root, DestKey(dest))
	ents, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var out []Hint
	for _, e := range ents {
		if n := e.Name(); !strings.HasPrefix(n, hintPrefix) || !strings.HasSuffix(n, hintSuffix) || !match(n) {
			continue
		}
		var h Hint
		if !readJSON(filepath.Join(dir, e.Name()), hintBytesMax, &h) || h.Schema != hintSchema || h.Dest != dest {
			continue
		}
		if real, err := filepath.EvalSymlinks(h.CommonDir); err == nil {
			if fi, err := os.Stat(real); err == nil && fi.IsDir() {
				h.Real, h.DirExists = real, true
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			h.Real = h.CommonDir
		}
		out = append(out, h)
	}
	return out
}

// LoadHints 는 dest 아래 단서 전부를 읽는다(--status 와 fd agent 의 대상 목록 다시 짓기 - 관측 한 번의 재료는 LoadTargetHints ·
// LoadRepoHints 만 쓴다).
func LoadHints(root, dest string) []Hint {
	return loadHintFiles(root, dest, func(string) bool { return true })
}

// LoadRepoHints 는 dest 에서 저장소 열쇠 repoKey(RepoKey - 단서 이름의 꼬리)의 단서만 읽는다 - fd agent 가 열쇠 하나를 다시 지을 때
// 다른 저장소 디렉토리를 재지 않게.
func LoadRepoHints(root, dest, repoKey string) []Hint {
	suffix := "-" + repoKey + hintSuffix
	return loadHintFiles(root, dest, func(n string) bool { return strings.HasSuffix(n, suffix) })
}

// LoadProjectHints 는 dest 에서 project 를 주장하는 단서만 읽는다(이름의 프로젝트 열쇠로 고른다 - 다른 저장소 단서를 열지 않는다).
func LoadProjectHints(root, dest, project string) []Hint {
	p := hintPrefix + projKey(project) + "-"
	return loadHintFiles(root, dest, func(n string) bool { return strings.HasPrefix(n, p) })
}

// LoadTargetHints 는 대상 판정의 단서다: 이 저장소(실경로 commonDir)의 단서와, 그것이 주장하는 프로젝트를 주장하는 단서. 다른 프로젝트의
// 단서는 읽지 않는다 - 요청 전 동기 관측이 이 기기의 모든 저장소 디렉토리를 재지 않게.
func LoadTargetHints(root, dest, commonDir string) []Hint {
	if commonDir == "" {
		return nil
	}
	suffix := "-" + keyOf(commonDir, 32) + hintSuffix
	own := loadHintFiles(root, dest, func(n string) bool { return strings.HasSuffix(n, suffix) })
	out := append([]Hint(nil), own...)
	for _, h := range own {
		if h.Project == "" {
			continue
		}
		for _, c := range LoadProjectHints(root, dest, h.Project) {
			if !strings.HasSuffix(hintName(c.Project, c.CommonDir), suffix) {
				out = append(out, c)
			}
		}
	}
	return out
}
