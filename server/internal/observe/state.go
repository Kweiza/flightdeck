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
//
//	off                           끄기 스위치(있음 · 없음만 뜻한다)
//	<originKey>/send.lock         Once 의 잠금 - 아래 셋은 이 잠금 안에서만 읽고 쓴다
//	<originKey>/server-v1.json    능력 · 물러섬 · 자격 물러섬 · 예산 · 미도달 시각
//	<originKey>/<proj>.seq        순번(seq.go)
//	<originKey>/<proj>.state-v1.json  tree_paths · want · 답 캐시 · 마지막 결과 · 지문
//	<originKey>/hint-<cd>.json    세션 단서(원자 교체만)

const (
	offName        = "off"
	sendLockName   = "send.lock"
	serverName     = "server-v1.json"
	stateSuffix    = ".state-v1.json"
	seqSuffix      = ".seq"
	hintPrefix     = "hint-"
	answeredMax    = 512
	historyMax     = 10
	stateSchema    = 1
	hintSchema     = 1
	stateBytesMax  = 4 << 20
	hintBytesMax   = 64 << 10
	serverBytesMax = 64 << 10
)

// OffPath 는 끄기 스위치 파일이다.
func OffPath(root string) string { return filepath.Join(root, offName) }

// IsOff 는 자동 관측이 꺼졌는가다: 끄기 파일이 있거나 FD_OBSERVE=0.
func IsOff(root string, getenv func(string) string) bool {
	if getenv != nil && getenv("FD_OBSERVE") == "0" {
		return true
	}
	_, err := os.Lstat(OffPath(root))
	return err == nil
}

func originDir(root, originKey string) string { return filepath.Join(root, originKey) }
func projKey(project string) string           { return keyOf(project, 32) }
func seqPath(root string, t Target) string {
	return filepath.Join(originDir(root, t.OriginKey), projKey(t.Project)+seqSuffix)
}
func statePath(root string, t Target) string {
	return filepath.Join(originDir(root, t.OriginKey), projKey(t.Project)+stateSuffix)
}
func serverPath(root, originKey string) string {
	return filepath.Join(originDir(root, originKey), serverName)
}

// ServerState 는 origin 하나의 상태다.
type ServerState struct {
	Schema int    `json:"schema"`
	Origin string `json:"origin"`
	// 능력: Known 이면 Observations 가 CheckedAt 의 답이다(양성 1시간 · 음성 15분 기억).
	CapKnown     bool      `json:"cap_known"`
	Observations bool      `json:"observations"`
	CapBuild     string    `json:"cap_build"`
	CapAt        time.Time `json:"cap_at"`
	BackoffUntil time.Time `json:"backoff_until"` // 429 · 503 · 5xx · 불명
	BackoffWhy   string    `json:"backoff_why"`
	Cred         CredBack  `json:"cred"`
	Budget       Bucket    `json:"budget"`
	Unreachable  time.Time `json:"unreachable_at"`
}

// CredBack 은 자격 물러섬이다: 같은 자격(CredFP)의 401 · 403 은 1분부터 두 배씩 30분까지. 토큰이 바뀌면 곧바로 풀린다.
type CredBack struct {
	CredFP string        `json:"cred_fp"`
	Until  time.Time     `json:"until"`
	Step   time.Duration `json:"step"`
}

// StoredWant 는 서버가 이 대상에 물은 것이다 - 받은 (origin, project, 자격) 과 시각을 함께 둔다.
type StoredWant struct {
	Origin    string                  `json:"origin"`
	Project   string                  `json:"project"`
	CredFP    string                  `json:"cred_fp"`
	At        time.Time               `json:"at"`
	Ancestry  []model.ObsWantAncestry `json:"ancestry"`
	Files     []model.ObsWantFile     `json:"files"`
	TreePaths []string                `json:"tree_paths,omitempty"`
}

// Record 는 관측 한 번의 기록이다(상태 · --status · 로그가 같은 값).
type Record struct {
	At        time.Time `json:"at"`
	Outcome   string    `json:"outcome"`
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

// RepoState 는 (origin, project) 하나의 상태다. 대상의 정체(origin · project · 자격 · 저장소)가 지금과 다르면 통째로 모름이다.
type RepoState struct {
	Schema    int    `json:"schema"`
	Origin    string `json:"origin"`
	Project   string `json:"project"`
	CredFP    string `json:"cred_fp"`
	CommonDir string `json:"common_dir"`
	// TreePaths 의 세 상태: nil(모름 - 나무를 안 싣는다) · 빈 목록(서버에 정의가 없다 - 안 싣는다) · 목록(싣는다).
	TreePaths      *[]string         `json:"tree_paths"`
	Want           *StoredWant       `json:"want,omitempty"`
	Answered       map[string]string `json:"answered,omitempty"` // "sha tip" → ancestor | not-ancestor
	AnsweredOrder  []string          `json:"answered_order,omitempty"`
	Fingerprint    []string          `json:"fingerprint,omitempty"`
	NoProjectUntil time.Time         `json:"no_project_until"`
	NextAfterS     int               `json:"next_after_s"`
	Last           *Record           `json:"last,omitempty"`
	History        []Record          `json:"history,omitempty"`
}

// matches 는 이 상태가 지금 대상의 것인가다.
func (s RepoState) matches(t Target) bool {
	return s.Schema == stateSchema && s.Origin == t.Origin && s.Project == t.Project && s.CredFP == t.CredFP && s.CommonDir == t.CommonDir
}

func freshRepoState(t Target) RepoState {
	return RepoState{Schema: stateSchema, Origin: t.Origin, Project: t.Project, CredFP: t.CredFP, CommonDir: t.CommonDir}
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
	if !readJSON(serverPath(root, t.OriginKey), serverBytesMax, &s) || s.Schema != stateSchema || s.Origin != t.Origin {
		return ServerState{Schema: stateSchema, Origin: t.Origin}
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

// LoadServerState 는 origin 의 상태다(--status 용 읽기).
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

// lockFile 은 origin 의 send.lock 을 잡는다. wait 이 0 이면 한 번만 잰다. 못 잡으면 (nil, false, nil), 플랫폼에 기구가 없으면 SkipNoLock.
func lockFile(root, originKey string, wait time.Duration) (release func(), skip Skip, err error) {
	if !filelock.Supported {
		return nil, SkipNoLock, nil
	}
	dir, err := privateDir(originDir(root, originKey))
	if err != nil {
		return nil, "", err
	}
	f, err := os.OpenFile(filepath.Join(dir, sendLockName), os.O_CREATE|os.O_RDWR, 0o600)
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

// hintPath 는 저장소(실경로 commonDir)의 단서 파일이다.
func hintPath(root, origin, commonDir string) string {
	return filepath.Join(originDir(root, OriginKey(origin)), hintPrefix+keyOf(commonDir, 32)+".json")
}

// WriteHint 는 세션 단서를 원자 교체로 쓴다. h.CommonDir 는 실경로로 풀어 적는다(심볼릭 별칭이 다른 단서가 되지 않게). cmd/fd 의 세션
// 열기가 서버에서 새로 온 응답일 때만 부른다.
func WriteHint(root string, h Hint) error {
	real, err := filepath.EvalSymlinks(h.CommonDir)
	if err != nil {
		return err
	}
	h.CommonDir, h.Schema = real, hintSchema
	if _, err := privateDir(originDir(root, OriginKey(h.Origin))); err != nil {
		return err
	}
	return durable.ReplaceFile(hintPath(root, h.Origin, real), marshal(h))
}

// LoadHints 는 origin 아래 단서 전부를 읽는다. 저장된 공통 디렉토리를 **지금** 실경로로 다시 풀어 Real · DirExists 를 채운다 - 같은
// 저장소를 다른 별칭으로 적은 단서는 같은 Real 이 되어 하나로 센다.
func LoadHints(root, origin string) []Hint {
	dir := originDir(root, OriginKey(origin))
	ents, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var out []Hint
	for _, e := range ents {
		if !strings.HasPrefix(e.Name(), hintPrefix) || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		var h Hint
		if !readJSON(filepath.Join(dir, e.Name()), hintBytesMax, &h) || h.Schema != hintSchema || h.Origin != origin {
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
