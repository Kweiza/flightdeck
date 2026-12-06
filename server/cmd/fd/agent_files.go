package main

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/kweiza/flightdeck/internal/filelock"
	"github.com/kweiza/flightdeck/internal/model"
)

// fd agent 와 훅이 같이 쓰는 로컬 파일 - 자리 · 권한 · 원자 쓰기 · 겹침 규칙의 한 벌이다.
//
//	<상태>/sessions/<서버 이름>/<cc>.json   받는 곳 등록(훅만 쓴다) 또는 끝 표지
//	<상태>/sessions/<서버 이름>/.tick        훅의 차례 번호(폴더 잠금 아래 하나씩 올린다)
//	<상태>/sessions/<서버 이름>/.lock        그 폴더의 잠금
//	<상태>/agent/lock · id · salt · <서버 이름>.json   agent 한 벌의 잠금 · 상태 폴더의 agent id · 등록 지문 소금 · 서버별 상태
//
// <상태> 는 FD_STATE_DIR, 없으면 ~/.flightdeck 다 - 설정 파일과 같은 자리(ConfigPath)다. 응답 캐시의 채널 사다리(CLAUDE_PLUGIN_DATA ·
// XDG_STATE_HOME)를 타면 훅(Claude Code 가 그 환경을 준다)과 사람이 띄운 agent 가 다른 폴더를 보게 된다.
//
// ★ 읽기는 심볼릭을 안 따라가고(O_NOFOLLOW) 연 뒤에 잰다(fstat): 정규 파일 · 내 uid · 남에게 안 열림 · 크기 상한. 부모 폴더는 Lstat 로
// 디렉터리 · 심볼릭 아님 · 내 uid · 0700 - 내 것이 넓으면 좁히고, 남의 것 · 심볼릭이면 거절한다. 쓰기(writeFileAtomic - 호출마다 다른 임시
// 이름 → rename) 앞에도 같은 폴더 검사를 한다.

// sockID 는 소켓 객체 하나의 (dev, ino)다. 같은 경로에 새로 만든 소켓은 다른 값이다.
type sockID struct {
	Dev uint64 `json:"dev"`
	Ino uint64 `json:"ino"`
}

const (
	agentDirName    = "agent"
	sessionsDirName = "sessions"
	regFileMax      = 16 << 10               // 받는 곳 파일 하나의 상한
	agentFileMax    = 4 << 20                // agent 상태 파일 하나의 상한(기록 2,000 줄을 넉넉히 덮는다)
	regLockBudget   = 200 * time.Millisecond // 훅이 폴더 잠금을 기다리는 상한(넘으면 그 훅은 받는 곳을 안 고친다)
	regVersion      = 2
)

// ccShape 는 받는 곳 파일 이름이 되는 Claude Code 세션 id 의 꼴이다.
var ccShape = regexp.MustCompile(`^[A-Za-z0-9_-]{1,80}$`)

// agentRoot 는 fd agent · 받는 곳 파일의 상태 폴더다(설정 파일 옆 - ConfigPath 와 같은 규칙).
func agentRoot(get func(string) (string, bool), home string) string {
	p, _ := ConfigPath(get, home)
	return filepath.Dir(p)
}

// ensurePrivateDir 는 dir 하나가 쓸 만한 폴더인가를 재고, 없으면 0700 으로 만든다. 심볼릭 · 디렉터리 아님 · 남의 uid 는 거절, 내 것이
// 넓으면(그룹 · 남에게 열림) 0700 으로 좁힌다.
func ensurePrivateDir(dir string) error {
	fi, err := os.Lstat(dir)
	if errors.Is(err, os.ErrNotExist) {
		if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
			return fmt.Errorf("폴더를 못 만들었다(%s): %w", clip(dir, 200), err)
		}
		if fi, err = os.Lstat(dir); err != nil {
			return fmt.Errorf("폴더를 못 쟀다(%s): %w", clip(dir, 200), err)
		}
	} else if err != nil {
		return fmt.Errorf("폴더를 못 쟀다(%s): %w", clip(dir, 200), err)
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
		return fmt.Errorf("%s 가 폴더가 아니다(심볼릭 · 파일) - 따라가지 않는다", clip(dir, 200))
	}
	if _, uid, ok := statOwner(fi); ok && uid != myUID() {
		return fmt.Errorf("%s 의 주인이 이 사용자가 아니다 - 쓰지 않는다", clip(dir, 200))
	}
	if fi.Mode().Perm()&0o077 != 0 {
		if err := os.Chmod(dir, 0o700); err != nil {
			return fmt.Errorf("%s 를 0700 으로 못 좁혔다: %w", clip(dir, 200), err)
		}
	}
	return nil
}

// privateDir 는 root 아래 parts 를 차례로 재고(없으면 만들고) 마지막 폴더를 낸다. root 자신도 잰다.
func privateDir(root string, parts ...string) (string, error) {
	if err := os.MkdirAll(filepath.Dir(root), 0o700); err != nil {
		return "", fmt.Errorf("상태 폴더의 부모를 못 만들었다: %w", err)
	}
	p := root
	if err := ensurePrivateDir(p); err != nil {
		return "", err
	}
	for _, part := range parts {
		p = filepath.Join(p, part)
		if err := ensurePrivateDir(p); err != nil {
			return "", err
		}
	}
	return p, nil
}

// errNotPrivate 는 열었는데 쓸 만한 파일이 아닌 것이다(정규 파일 아님 · 남의 uid · 넓은 권한 · 상한 넘음).
var errNotPrivate = errors.New("쓸 만한 파일이 아니다")

// readPrivateFile 은 path 를 심볼릭을 안 따라가고 열어 잰 뒤 읽는다. 없으면 os.ErrNotExist 로 풀린다.
func readPrivateFile(path string, max int64) ([]byte, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|agentOpenFlags, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() || fi.Mode().Perm()&0o077 != 0 || fi.Size() > max {
		return nil, fmt.Errorf("%w(%s)", errNotPrivate, filepath.Base(path))
	}
	if _, uid, ok := statOwner(fi); ok && uid != myUID() {
		return nil, fmt.Errorf("%w(%s - 주인이 다르다)", errNotPrivate, filepath.Base(path))
	}
	b, err := io.ReadAll(io.LimitReader(f, max+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > max {
		return nil, fmt.Errorf("%w(%s - 상한 넘음)", errNotPrivate, filepath.Base(path))
	}
	return b, nil
}

// withDirLock 은 dir 의 .lock 을 budget 안에 잡고 fn 을 부른다. 못 잡으면 errDirLockBusy 다(잠금 없이 덮지 않는다).
var errDirLockBusy = errors.New("폴더 잠금을 기한 안에 못 잡았다")

func withDirLock(dir string, budget time.Duration, fn func() error) error {
	if !filelock.Supported {
		return errDirLockBusy
	}
	f, err := os.OpenFile(filepath.Join(dir, ".lock"), os.O_RDWR|os.O_CREATE|agentOpenFlags, 0o600)
	if err != nil {
		return fmt.Errorf("폴더 잠금 파일을 못 열었다: %w", err)
	}
	defer f.Close()
	end := time.Now().Add(budget)
	for {
		ok, err := filelock.TryLock(f)
		if err != nil {
			return fmt.Errorf("폴더 잠금 실패: %w", err)
		}
		if ok {
			break
		}
		if time.Now().After(end) {
			return errDirLockBusy
		}
		time.Sleep(10 * time.Millisecond)
	}
	defer filelock.Unlock(f)
	return fn()
}

// ── 받는 곳 등록 ──

// sessionReg 는 받는 곳 파일 하나다. 등록(소켓 있음)이거나 끝 표지(EndedTick > 0, 소켓 없음 - agent 는 등록으로 안 본다)다.
// FdSession 은 원장 세션 id, SockID 는 쓸 때 잰 소켓 객체, Tick · StartTick 은 그 파일을 쓴 훅의 차례 · 그 소켓으로 처음 등록한 차례다.
type sessionReg struct {
	V              int     `json:"v"`
	CC             string  `json:"cc"`
	FdSession      string  `json:"fd_session,omitempty"`
	Socket         string  `json:"socket,omitempty"`
	SockID         *sockID `json:"sock_id,omitempty"`
	Mode           string  `json:"mode,omitempty"`
	Project        string  `json:"project,omitempty"`
	Worktree       string  `json:"worktree,omitempty"`
	LaunchObserved bool    `json:"launch_observed,omitempty"`
	LaunchRel      *string `json:"launch_rel,omitempty"`
	Attended       *bool   `json:"attended,omitempty"`
	Tick           int64   `json:"tick,omitempty"`
	StartTick      int64   `json:"start_tick,omitempty"`
	EndedTick      int64   `json:"ended_tick,omitempty"`
	WrittenAt      string  `json:"written_at"`
}

func (r sessionReg) ended() bool { return r.EndedTick > 0 }

// order 는 그 파일의 차례다(끝 표지면 ended_tick).
func (r sessionReg) order() int64 {
	if r.ended() {
		return r.EndedTick
	}
	return r.Tick
}

// fingerprint 는 청소가 「잰 때와 같은 내용인가」를 맞대는 열쇠다(tick · sock_id · written_at).
func (r sessionReg) fingerprint() string {
	s := ""
	if r.SockID != nil {
		s = fmt.Sprintf("%d:%d", r.SockID.Dev, r.SockID.Ino)
	}
	return fmt.Sprintf("%d|%d|%s|%s", r.Tick, r.EndedTick, s, r.WrittenAt)
}

// regFolder 는 서버 하나의 받는 곳 폴더다(없으면 만든다).
func regFolder(root, server string) (string, error) {
	if err := JudgeServerName(server); err != nil {
		return "", err
	}
	return privateDir(root, sessionsDirName, server)
}

// readReg 는 받는 곳 파일 하나를 읽는다. 이름이 cc 와 맞지 않거나 꼴이 틀리면 오류다.
func readReg(dir, cc string) (sessionReg, error) {
	var r sessionReg
	b, err := readPrivateFile(filepath.Join(dir, cc+".json"), regFileMax)
	if err != nil {
		return r, err
	}
	if err := json.Unmarshal(b, &r); err != nil {
		return r, fmt.Errorf("받는 곳 파일을 해석하지 못했다(%s): %w", cc, err)
	}
	if r.V != regVersion || r.CC != cc {
		return r, fmt.Errorf("받는 곳 파일의 꼴이 다르다(%s)", cc)
	}
	return r, nil
}

func writeReg(dir string, r sessionReg) error {
	b, err := json.Marshal(r)
	if err != nil {
		return err
	}
	return writeFileAtomic(filepath.Join(dir, r.CC+".json"), b)
}

// listRegs 는 폴더의 받는 곳 파일 전부다(이름 순). 못 읽은 파일은 bad 에 이름만 싣는다.
func listRegs(dir string) (regs []sessionReg, bad []string, err error) {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return nil, nil, err
	}
	for _, e := range ents {
		cc, ok := strings.CutSuffix(e.Name(), ".json")
		if !ok || !ccShape.MatchString(cc) {
			continue
		}
		r, rerr := readReg(dir, cc)
		if rerr != nil {
			bad = append(bad, e.Name())
			continue
		}
		regs = append(regs, r)
	}
	return regs, bad, nil
}

// regTakeTick 은 훅의 차례 k 를 받는다 - 폴더 잠금 아래 .tick 을 하나 올린다. stdin 을 읽은 직후 · 네트워크 전에 부른다.
func regTakeTick(dir string) (int64, error) {
	var k int64
	err := withDirLock(dir, regLockBudget, func() error {
		path := filepath.Join(dir, ".tick")
		b, err := readPrivateFile(path, 64)
		switch {
		case errors.Is(err, os.ErrNotExist):
		case err != nil:
			return err
		default:
			if n, perr := strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64); perr == nil && n > 0 {
				k = n
			}
		}
		k++
		return writeFileAtomic(path, []byte(strconv.FormatInt(k, 10)))
	})
	return k, err
}

// 받는 곳을 고친 훅 이벤트(regApply 의 event).
const (
	regEventStart  = "start"  // SessionStart
	regEventPrompt = "prompt" // UserPromptSubmit
	regEventEnd    = "end"    // SessionEnd
)

// regApply 의 결과.
const (
	regWritten  = "written"  // 등록 · 갱신을 썼다
	regReplaced = "replaced" // 같은 소켓의 남의 등록을 지우고 썼다
	regEnded    = "ended"    // 끝 표지를 썼다
	regLate     = "late"     // 내 파일이 이미 더 늦은 차례다 - 안 쓴다
	regYield    = "yield"    // 같은 소켓의 남의 등록을 못 민다 - 안 쓴다
)

// regApply 는 차례 k 의 훅이 받는 곳을 고친다(폴더 잠금 아래). reg 는 쓸 내용(Tick · StartTick 은 여기서 정한다)이다. 어느 등록의 이벤트인지
// 증명 못 하면 지금 등록을 둔다:
//
//	① 내 파일 F 가 있고 k ≤ F 의 차례(끝 표지면 ended_tick) → 건너뜀(늦은 훅).
//	② 시작: 같은 소켓의 남의 등록 P 가 k 보다 늦은 차례면 건너뜀, 아니면 F = 등록(tick = start_tick = k) · P 는 지운다(교체).
//	③ 프롬프트: P 가 있으면 P.tick < k 이고 P 의 소켓 객체가 지금 그 경로의 것과 다를 때만 교체, 아니면 건너뜀(산 등록을 못 민다).
//	   갱신이면 start_tick 은 같은 소켓 · 같은 객체면 그대로 아니면 k, 빈 모드는 같은 start_tick 일 때 있던 모드.
//	④ 끝: F 를 끝 표지 {ended_tick: k} 로(없어도 쓴다 - 늦은 프롬프트가 되살리지 못하게).
//
// 남의 cc 파일은 ② · ③ 의 교체 말고는 건드리지 않는다.
func regApply(dir, event string, k int64, reg sessionReg, now time.Time) (string, error) {
	var out string
	err := withDirLock(dir, regLockBudget, func() error {
		old, oerr := readReg(dir, reg.CC)
		hasOld := oerr == nil
		if oerr != nil && !errors.Is(oerr, os.ErrNotExist) {
			// 읽을 수 없는 내 파일(심볼릭 · 넓은 권한 · 깨짐)은 덮지 않는다 - 무엇이 있는지 모른다.
			return oerr
		}
		if hasOld && k <= old.order() {
			out = regLate
			return nil
		}
		stamp := now.UTC().Format(model.StampLayout)
		if event == regEventEnd {
			out = regEnded
			return writeReg(dir, sessionReg{V: regVersion, CC: reg.CC, EndedTick: k, WrittenAt: stamp})
		}
		peer, perr := regPeer(dir, reg.CC, reg.Socket)
		if perr != nil {
			return perr
		}
		replace := false
		if peer != nil {
			switch event {
			case regEventStart:
				if peer.Tick > k {
					out = regYield
					return nil
				}
			default:
				if !(peer.Tick < k && !sameSockID(peer.SockID, reg.SockID)) {
					out = regYield
					return nil
				}
			}
			replace = true
		}
		reg.V, reg.Tick, reg.StartTick, reg.EndedTick, reg.WrittenAt = regVersion, k, k, 0, stamp
		if event != regEventStart && hasOld && !old.ended() && old.Socket == reg.Socket && sameSockID(old.SockID, reg.SockID) {
			reg.StartTick = old.StartTick
			if reg.Mode == "" {
				reg.Mode = old.Mode
			}
		}
		if err := writeReg(dir, reg); err != nil {
			return err
		}
		out = regWritten
		if replace {
			out = regReplaced
			if err := os.Remove(filepath.Join(dir, peer.CC+".json")); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
		return nil
	})
	return out, err
}

// regPeer 는 폴더에서 같은 소켓 경로의 남의 등록이다(불변식상 많아야 하나 - 여럿이면 가장 늦은 차례). 끝 표지는 안 센다.
func regPeer(dir, cc, socket string) (*sessionReg, error) {
	regs, _, err := listRegs(dir)
	if err != nil {
		return nil, err
	}
	var peer *sessionReg
	for i := range regs {
		r := regs[i]
		if r.CC == cc || r.ended() || r.Socket != socket {
			continue
		}
		if peer == nil || r.Tick > peer.Tick {
			peer = &r
		}
	}
	return peer, nil
}

func sameSockID(a, b *sockID) bool {
	return a != nil && b != nil && *a == *b
}

// sockIDAt 은 경로의 소켓 객체다(심볼릭을 안 따라간다). 소켓이 아니거나 못 재면 ok 가 거짓이다.
func sockIDAt(path string) (sockID, bool) {
	fi, err := os.Lstat(path)
	if err != nil || fi.Mode()&os.ModeSocket == 0 {
		return sockID{}, false
	}
	id, _, ok := statOwner(fi)
	return id, ok
}

// regRemoveIf 는 cc 의 파일이 아직 fp 와 같은 내용일 때만 지운다(폴더 잠금 아래 - agent 의 청소).
func regRemoveIf(dir, cc, fp string) (bool, error) {
	removed := false
	err := withDirLock(dir, regLockBudget, func() error {
		r, err := readReg(dir, cc)
		if err != nil || r.fingerprint() != fp {
			return nil
		}
		if err := os.Remove(filepath.Join(dir, cc+".json")); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		removed = true
		return nil
	})
	return removed, err
}

// ── agent 한 벌의 파일 ──

// agentSecret 은 agent 폴더의 비밀 하나(id · salt - 16 바이트 무작위의 32 hex)다. 처음 한 번 만들고(0600) 그 뒤는 읽기만 한다. agent 잠금을
// 쥔 채 부른다.
func agentSecret(dir, name string) (string, error) {
	path := filepath.Join(dir, name)
	b, err := readPrivateFile(path, 256)
	if err == nil {
		v := strings.TrimSpace(string(b))
		if isHex32(v) {
			return v, nil
		}
		return "", fmt.Errorf("%s 의 꼴이 틀렸다(32 hex 가 아니다) - 지우고 다시 띄우면 새로 만든다", clip(path, 200))
	}
	if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	v := hex.EncodeToString(raw[:])
	if err := writeFileAtomic(path, []byte(v)); err != nil {
		return "", err
	}
	return v, nil
}

func isHex32(v string) bool {
	if len(v) != 32 {
		return false
	}
	_, err := hex.DecodeString(v)
	return err == nil && strings.ToLower(v) == v
}

// newRunID 는 이 실행의 차지 키다(128 비트 무작위, 파일에 안 쓴다).
func newRunID() (string, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(raw[:]), nil
}

// regFingerprint 는 기기 API 에 싣는 등록 지문이다 - cc 와 소켓 객체를 기기 소금으로 감은 16 hex(소켓 경로 · cc 원값은 안 나간다).
func regFingerprint(salt, cc string, id sockID) string {
	m := hmac.New(sha256.New, []byte(salt))
	fmt.Fprintf(m, "%s\n%d:%d", cc, id.Dev, id.Ino)
	return hex.EncodeToString(m.Sum(nil))[:16]
}

// agent 상태 파일의 보고 상태(rangRecord.Reported).
const (
	reportedNo        = "no"        // 아직 서버가 안 받았다(발송 용량에 센다)
	reportedYes       = "yes"       // 서버가 받았다(settled · unchanged · stale)
	reportedGone      = "gone"      // 알림 · 시도가 서버에서 사라졌다(확인함)
	reportedConflict  = "conflict"  // 같은 임대에 다른 끝값이 이미 있다(409 attempt_settled)
	reportedForbidden = "forbidden" // 이 기기의 시도가 아니다(403 attempt_forbidden)
)

// rangRecord 는 울린(또는 못 울린) 시도 하나의 로컬 기록이다. 열쇠는 Attempt, 대조는 논리 키(CreatedAt, Notification, Round, Session)와
// 임대(Gen, Lease)다 - 덤프 복원으로 같은 id 가 다른 시도를 가리키면 논리 키가 다르다.
type rangRecord struct {
	Attempt      int64  `json:"attempt"`
	CreatedAt    string `json:"created_at"`
	Notification int64  `json:"notification"`
	Round        int    `json:"round"`
	Session      string `json:"session"`
	Gen          int64  `json:"gen"`
	Lease        int64  `json:"lease"`
	Outcome      string `json:"outcome"`
	Why          string `json:"why,omitempty"`
	RangAt       string `json:"rang_at"`
	Reported     string `json:"reported"`
	GoneAt       string `json:"gone_at,omitempty"`
}

func (r rangRecord) sameKey(a model.DeviceAttempt) bool {
	return r.CreatedAt == a.CreatedAt && r.Notification == a.Notification && r.Round == a.Round && r.Session == a.Session
}

// unackedNote 는 미확인 맞추기가 본 알림 하나(최근 50 개까지)다.
type unackedNote struct {
	ID       int64           `json:"id"`
	Kind     string          `json:"kind"`
	RingBy   string          `json:"ring_by,omitempty"`
	Delivery *model.Delivery `json:"delivery,omitempty"`
}

type agentUnacked struct {
	Count  int           `json:"count"`
	Recent []unackedNote `json:"recent"`
	At     string        `json:"at,omitempty"`
}

// agentLive 는 fd agent status 가 읽는 지금 모습이다(쓰는 길은 상태 쓰기 하나).
type agentLive struct {
	PID       int    `json:"pid"`
	Connected bool   `json:"connected"`
	Since     string `json:"since,omitempty"`
	StreamV   int    `json:"stream_v,omitempty"`
	Stopped   string `json:"stopped,omitempty"`
	Sessions  int    `json:"sessions"`
	Excluded  int    `json:"excluded,omitempty"`
	Warn      string `json:"warn,omitempty"`
	At        string `json:"at"`
}

// agentState 는 <상태>/agent/<서버 이름>.json 이다. 실제 출처 · 계정 · 기기에 묶인다 - 어긋나면 gen · 커서 · 기록을 버린다.
type agentState struct {
	V       int          `json:"v"`
	Origin  string       `json:"origin"`
	Account string       `json:"account"`
	Machine string       `json:"machine"`
	Gen     int64        `json:"gen"`
	Cursor  *int64       `json:"cursor,omitempty"`
	Unacked agentUnacked `json:"unacked"`
	Rang    []rangRecord `json:"rang"`
	Live    agentLive    `json:"live"`
}

const agentStateVersion = 1

func agentStatePath(dir, server string) string { return filepath.Join(dir, server+".json") }

// loadAgentState 는 서버 하나의 상태를 읽는다. 없거나 · 못 읽거나 · 묶음(출처 · 계정 · 기기)이 다르면 새 상태(묶음만 채운)다.
func loadAgentState(dir, server, origin, account, machine string) (agentState, string) {
	fresh := agentState{V: agentStateVersion, Origin: origin, Account: account, Machine: machine, Rang: []rangRecord{}}
	b, err := readPrivateFile(agentStatePath(dir, server), agentFileMax)
	if errors.Is(err, os.ErrNotExist) {
		return fresh, ""
	}
	if err != nil {
		return fresh, "상태 파일을 못 읽어 새로 시작한다: " + err.Error()
	}
	var st agentState
	if err := json.Unmarshal(b, &st); err != nil || st.V != agentStateVersion {
		return fresh, "상태 파일의 꼴이 달라 새로 시작한다"
	}
	if st.Origin != origin || st.Account != account || st.Machine != machine {
		return fresh, "서버 주소 · 계정 · 기기가 바뀌어 세대 · 커서 · 기록을 버린다"
	}
	if st.Rang == nil {
		st.Rang = []rangRecord{}
	}
	return st, ""
}

func saveAgentState(dir, server string, st agentState) error {
	b, err := json.Marshal(st)
	if err != nil {
		return err
	}
	return writeFileAtomic(agentStatePath(dir, server), b)
}

// agentStateFiles 는 agent 폴더의 서버 상태 파일 이름(서버 이름) 전부다(이름 순).
func agentStateFiles(dir string) []string {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range ents {
		name, ok := strings.CutSuffix(e.Name(), ".json")
		if ok && JudgeServerName(name) == nil {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
}
