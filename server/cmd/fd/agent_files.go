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
// ★ 읽기는 심볼릭을 안 따라가고(O_NOFOLLOW) 연 뒤에 잰다(fstat): 정규 파일 · 내 uid · 남에게 안 열림 · 크기 상한. 폴더는 마디마다
// 심볼릭을 안 따라가고 연 뒤에 잰다: 디렉터리 · 내 uid · 0700 - 내 것이 넓으면 좁히고, 남의 것 · 심볼릭이면 거절한다. 잰 폴더는 핸들
// (privDir)로 쥐고, 그 안의 읽기 · 쓰기(호출마다 다른 임시 이름 → 같은 폴더 안 rename) · 지우기는 그 핸들 기준이다 - 오래 도는 agent 는
// 띄울 때 잰 폴더에만 쓰고, 그 사이 경로가 다른 폴더로 바뀌어도 바뀐 경로를 따라가지 않는다.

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

// privDir 는 잰 뒤 연 폴더 하나다. 그 안의 일(read · writeAtomic · remove · names)은 이 핸들 기준이다(유닉스는 openat 꼴 - 플랫폼 몫).
// path 는 연 때의 경로로, 알림 · 오류 문구에만 쓴다(이 경로로 다시 찾지 않는다).
type privDir struct {
	f    *os.File
	path string
}

// join 은 d 아래 name 의 경로다(문구용). d 가 nil 이면 name 이 경로다.
func (d *privDir) join(name string) string {
	if d == nil {
		return name
	}
	return filepath.Join(d.path, name)
}

func (d *privDir) close() {
	if d != nil {
		d.f.Close()
	}
}

// openPrivDir 는 root 를 재고(없으면 0700 으로 만들고) 연 뒤, 그 아래 parts 를 sub 로 내려가 마지막 폴더를 연다.
func openPrivDir(root string, parts ...string) (*privDir, error) {
	if err := os.MkdirAll(filepath.Dir(root), 0o700); err != nil {
		return nil, fmt.Errorf("상태 폴더의 부모를 못 만들었다: %w", err)
	}
	d, err := ensureDirAt(nil, root)
	if err != nil || len(parts) == 0 {
		return d, err
	}
	defer d.close()
	return d.sub(parts...)
}

// sub 는 d 아래 parts(하나 이상)를 마디마다 재고(없으면 0700 으로 만들고) 마지막 폴더를 연다. 다음 마디는 앞 마디의 핸들 기준으로 연다
// (재고 나서 경로가 바뀌어도 잰 폴더 안에서 내려간다). d 는 그대로 둔다.
func (d *privDir) sub(parts ...string) (*privDir, error) {
	cur := d
	for _, part := range parts {
		next, err := ensureDirAt(cur, part)
		if cur != d {
			cur.close()
		}
		if err != nil {
			return nil, err
		}
		cur = next
	}
	return cur, nil
}

// ensureDirAt 은 at 아래 폴더 name 하나를 재고(없으면 0700 으로 만든다) 연다. 심볼릭 · 디렉터리 아님 · 남의 uid 는 거절, 내 것이 넓으면
// (그룹 · 남에게 열림) 0700 으로 좁힌다(연 핸들에 - fchmod).
func ensureDirAt(at *privDir, name string) (*privDir, error) {
	if err := mkdirAt(at, name); err != nil && !errors.Is(err, os.ErrExist) {
		return nil, fmt.Errorf("폴더를 못 만들었다(%s): %w", clip(at.join(name), 200), err)
	}
	return checkDirAt(at, name)
}

// checkDirAt 은 at 아래 있는 폴더 name 을 만들지 않고 재어 연다(ensureDirAt 과 같은 잼). 없으면 os.ErrNotExist 로 풀린다.
func checkDirAt(at *privDir, name string) (*privDir, error) {
	path := at.join(name)
	f, err := openDirAt(at, name)
	if errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if err != nil {
		return nil, fmt.Errorf("%s 를 폴더로 못 열었다(심볼릭 · 파일은 따라가지 않는다): %w", clip(path, 200), err)
	}
	d := &privDir{f: f, path: path}
	fi, err := f.Stat()
	if err != nil {
		d.close()
		return nil, fmt.Errorf("폴더를 못 쟀다(%s): %w", clip(path, 200), err)
	}
	if !fi.IsDir() {
		d.close()
		return nil, fmt.Errorf("%s 가 폴더가 아니다 - 따라가지 않는다", clip(path, 200))
	}
	if _, uid, ok := statOwner(fi); ok && uid != myUID() {
		d.close()
		return nil, fmt.Errorf("%s 의 주인이 이 사용자가 아니다 - 쓰지 않는다", clip(path, 200))
	}
	if fi.Mode().Perm()&0o077 != 0 {
		if err := f.Chmod(0o700); err != nil {
			d.close()
			return nil, fmt.Errorf("%s 를 0700 으로 못 좁혔다: %w", clip(path, 200), err)
		}
	}
	return d, nil
}

// openPrivDirExisting 은 openPrivDir 의 만들지 않는 꼴이다 - root 와 parts 가 모두 있어야 하고(없으면 os.ErrNotExist 로 풀린다) 마디마다 같은
// 잼(심볼릭 · 폴더 아님 · 남의 uid 거절, 넓으면 좁힘)을 지난다. 훅이 agent 의 관측 넘기기 폴더를 읽을 때 쓴다(agent 가 없으면 아무것도
// 만들지 않는다).
func openPrivDirExisting(root string, parts ...string) (*privDir, error) {
	cur, err := checkDirAt(nil, root)
	if err != nil {
		return nil, err
	}
	for _, part := range parts {
		next, err := checkDirAt(cur, part)
		cur.close()
		if err != nil {
			return nil, err
		}
		cur = next
	}
	return cur, nil
}

// privateDir 는 root 아래 parts 를 재고(없으면 만들고) 마지막 폴더의 경로를 낸다(쥐지 않는 짧은 쓰임 - 잠금 파일 자리).
func privateDir(root string, parts ...string) (string, error) {
	d, err := openPrivDir(root, parts...)
	if err != nil {
		return "", err
	}
	d.close()
	return d.path, nil
}

// errNotPrivate 는 열었는데 쓸 만한 파일이 아닌 것이다(정규 파일 아님 · 남의 uid · 넓은 권한 · 상한 넘음).
var errNotPrivate = errors.New("쓸 만한 파일이 아니다")

// readPrivateFile 은 path 를 심볼릭을 안 따라가고 열어 잰 뒤 읽는다. 없으면 os.ErrNotExist 로 풀린다.
func readPrivateFile(path string, max int64) ([]byte, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|agentOpenFlags, 0)
	if err != nil {
		return nil, err
	}
	return readOpened(f, path, max)
}

// read 는 d 안의 name 을 심볼릭을 안 따라가고 열어 잰 뒤 읽는다(readPrivateFile 과 같은 잼). 없으면 os.ErrNotExist 로 풀린다.
func (d *privDir) read(name string, max int64) ([]byte, error) {
	f, err := d.open(name, os.O_RDONLY, 0)
	if err != nil {
		return nil, err
	}
	return readOpened(f, name, max)
}

// readOpened 는 연 파일 f 를 잰 뒤 읽고 닫는다: 정규 파일 · 내 uid · 남에게 안 열림 · 크기 상한.
func readOpened(f *os.File, path string, max int64) ([]byte, error) {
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

// dirLockPoll 은 withDirLock 이 남이 쥔 폴더 잠금을 다시 재는 간격이다. 기한 budget 의 기다림은 잠금 재기 budget/dirLockPoll + 2 번을
// 넘지 않는다(첫 재기 · 기한을 넘은 것을 안 마지막 재기 - 그 사이는 dirLockPoll 이상씩 떨어진다).
const dirLockPoll = 10 * time.Millisecond

// dirTryLock 은 withDirLock 의 잠금 재기 한 번이다(운영은 filelock.TryLock). 시험이 재기 횟수로 기다림의 기한을 잰다 - 걸린 시간의 위
// 문턱은 부하에서 늦음만으로 진다.
var dirTryLock = filelock.TryLock

// dirLockWait 는 시험의 관측 자리다: withDirLock 이 잠금 파일(path)을 연 뒤 받은 기한(budget)으로 불린다(운영은 nil). 부른 쪽이 기한으로
// 무엇을 넘겼는지를 시간 없이 잰다.
var dirLockWait func(path string, budget time.Duration)

func withDirLock(d *privDir, budget time.Duration, fn func() error) error {
	if !filelock.Supported {
		return errDirLockBusy
	}
	f, err := d.open(".lock", os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return fmt.Errorf("폴더 잠금 파일을 못 열었다: %w", err)
	}
	defer f.Close()
	if dirLockWait != nil {
		dirLockWait(f.Name(), budget)
	}
	ok, err := filelock.AcquireWith(dirTryLock, f, budget, dirLockPoll)
	if err != nil {
		return fmt.Errorf("폴더 잠금 실패: %w", err)
	}
	if !ok {
		return errDirLockBusy
	}
	defer filelock.Unlock(f)
	return fn()
}

// open 은 d 안의 name 을 연다(심볼릭을 안 따라가고, FIFO 에 막히지 않는다).
func (d *privDir) open(name string, flag int, perm os.FileMode) (*os.File, error) {
	return openAt(d, name, flag|agentOpenFlags, perm)
}

// writeAtomic 은 d 안의 name 을 data 로 바꾼다 - 같은 폴더에 호출마다 다른 임시 이름(0600, 없을 때만 만든다)으로 쓰고 rename 한다.
func (d *privDir) writeAtomic(name string, data []byte) error {
	return d.writeTemp(name, data, false, renameAt)
}

// writeDurable 은 writeAtomic 에 fsync 를 더한 것이다(내용을 디스크에 내린 뒤 rename) - 훅이 죽어도 남아야 할 기록(채팅 답 접수 · 보강)의 꼴.
func (d *privDir) writeDurable(name string, data []byte) error {
	return d.writeTemp(name, data, true, renameAt)
}

// writeExclusive 는 name 이 없을 때만 data 로 만든다(fsync 한 임시 파일을 link 로 잇는다 - 있으면 os.ErrExist 로 풀리고 아무것도 안
// 바꾼다). 같은 이름을 두 쓰기가 동시에 골라도 하나만 서고 진 쪽은 새 이름으로 다시 고른다(채팅 답 접수 번호의 O_EXCL).
func (d *privDir) writeExclusive(name string, data []byte) error {
	return d.writeTemp(name, data, true, linkAt)
}

// writeTemp 는 세 쓰기의 몸이다: 호출마다 다른 임시 이름(0600, O_EXCL)에 쓰고(durable 이면 fsync), place(rename · link)로 놓고, 임시 이름을
// 지운다(link 는 임시 이름이 남는다 - rename 은 이미 없다).
func (d *privDir) writeTemp(name string, data []byte, durable bool, place func(*privDir, string, string) error) error {
	var raw [8]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return err
	}
	tmp := "." + name + ".tmp-" + hex.EncodeToString(raw[:])
	f, err := d.open(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("임시 파일을 못 만들었다(%s): %w", clip(d.path, 200), err)
	}
	_, werr := f.Write(data)
	if werr == nil {
		werr = f.Chmod(0o600)
	}
	if werr == nil && durable {
		werr = f.Sync()
	}
	if cerr := f.Close(); werr == nil {
		werr = cerr
	}
	if werr == nil {
		werr = place(d, tmp, name)
	}
	_ = removeAt(d, tmp) // rename 뒤에는 이미 없다(없음은 무시)
	if werr != nil {
		if errors.Is(werr, os.ErrExist) {
			return fmt.Errorf("이미 있다(%s): %w", clip(d.join(name), 200), os.ErrExist)
		}
		return fmt.Errorf("못 썼다(%s): %w", clip(d.join(name), 200), werr)
	}
	return nil
}

// remove 는 d 안의 name 을 지운다. 없던 것은 오류가 아니다.
func (d *privDir) remove(name string) error {
	if err := removeAt(d, name); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// names 는 d 안의 이름 전부다(이름 순).
func (d *privDir) names() ([]string, error) {
	f, err := d.open(".", os.O_RDONLY, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	out, err := f.Readdirnames(-1)
	if err != nil {
		return nil, err
	}
	sort.Strings(out)
	return out, nil
}

// stat 은 d 안의 name 을 심볼릭을 안 따라가고 열어 잰 것이다(열 수 없는 소켓 따위는 오류).
func (d *privDir) stat(name string) (os.FileInfo, error) {
	f, err := d.open(name, os.O_RDONLY, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return f.Stat()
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

// regFolderIn 은 상태 폴더 top 아래 서버 하나의 받는 곳 폴더를 재고(없으면 만든다) 연다. 다 쓰면 close 한다.
func regFolderIn(top *privDir, server string) (*privDir, error) {
	if err := JudgeServerName(server); err != nil {
		return nil, err
	}
	return top.sub(sessionsDirName, server)
}

// regFolder 는 상태 폴더 경로 root 를 열어 regFolderIn 을 부른다(짧게 도는 훅의 자리).
func regFolder(root, server string) (*privDir, error) {
	top, err := openPrivDir(root)
	if err != nil {
		return nil, err
	}
	defer top.close()
	return regFolderIn(top, server)
}

// readReg 는 받는 곳 파일 하나를 읽는다. 이름이 cc 와 맞지 않거나 꼴이 틀리면 오류다.
func readReg(dir *privDir, cc string) (sessionReg, error) {
	var r sessionReg
	b, err := dir.read(cc+".json", regFileMax)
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

func writeReg(dir *privDir, r sessionReg) error {
	b, err := json.Marshal(r)
	if err != nil {
		return err
	}
	return dir.writeAtomic(r.CC+".json", b)
}

// listRegs 는 폴더의 받는 곳 파일 전부다(이름 순). 못 읽은 파일은 bad 에 이름만 싣는다.
func listRegs(dir *privDir) (regs []sessionReg, bad []string, err error) {
	names, err := dir.names()
	if err != nil {
		return nil, nil, err
	}
	for _, name := range names {
		cc, ok := strings.CutSuffix(name, ".json")
		if !ok || !ccShape.MatchString(cc) {
			continue
		}
		r, rerr := readReg(dir, cc)
		if rerr != nil {
			bad = append(bad, name)
			continue
		}
		regs = append(regs, r)
	}
	return regs, bad, nil
}

// regTakeTick 은 훅의 차례 k 를 받는다 - 폴더 잠금 아래 .tick 을 하나 올린다. stdin 을 읽은 직후 · 네트워크 전에 부른다.
func regTakeTick(dir *privDir) (int64, error) {
	var k int64
	err := withDirLock(dir, regLockBudget, func() error {
		b, err := dir.read(".tick", 64)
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
		return dir.writeAtomic(".tick", []byte(strconv.FormatInt(k, 10)))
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
//	   갱신이면 start_tick 은 같은 소켓 · 같은 객체면 그대로 아니면 k.
//	시작 · 프롬프트 모두 빈 모드는 내 파일 F 가 끝나지 않았고 같은 소켓 · 같은 객체면 F 의 모드다(시작의 start_tick 은 그래도 k).
//	④ 끝: F 를 끝 표지 {ended_tick: k} 로(없어도 쓴다 - 늦은 프롬프트가 되살리지 못하게).
//
// 남의 cc 파일은 ② · ③ 의 교체 말고는 건드리지 않는다.
func regApply(dir *privDir, event string, k int64, reg sessionReg, now time.Time) (string, error) {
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
		if hasOld && !old.ended() && old.Socket == reg.Socket && sameSockID(old.SockID, reg.SockID) {
			if event != regEventStart {
				reg.StartTick = old.StartTick
			}
			// 빈 모드는 「모른다」다(이어지는 SessionStart - clear · compact · resume, 모드 없는 프롬프트). 같은 소켓 객체의 산 등록이 적어 둔
			// 모드를 둔다 - 비우면 다음 프롬프트까지 권한 모드를 모르는 세션으로 울린다.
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
			if err := dir.remove(peer.CC + ".json"); err != nil {
				return err
			}
		}
		return nil
	})
	return out, err
}

// regPeer 는 폴더에서 같은 소켓 경로의 남의 등록이다(불변식상 많아야 하나 - 여럿이면 가장 늦은 차례). 끝 표지는 안 센다.
func regPeer(dir *privDir, cc, socket string) (*sessionReg, error) {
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

// regOwner 는 등록의 소유 세대다 - 같은 cc 가 같은 소켓 경로 · 같은 소켓 객체로 처음 등록한 차례(start_tick)까지. 제 프롬프트의 갱신(tick ·
// written_at · 모드)으로는 안 바뀌고, 다른 세션이 그 소켓을 차지하거나 같은 세션이 새 소켓 객체로 다시 등록하면 바뀐다.
func (r sessionReg) regOwner() string {
	s := ""
	if r.SockID != nil {
		s = fmt.Sprintf("%d:%d", r.SockID.Dev, r.SockID.Ino)
	}
	return fmt.Sprintf("%s|%s|%s|%d", r.CC, r.Socket, s, r.StartTick)
}

// regFor 는 시도의 세션 · cc 로 고른 받는 곳 등록이다. 순수 함수다. 같은 세션의 산 등록 가운데 cc 가 같은 것, 그 안에서 written_at 이
// 늦은 것을 고른다. 없으면 not_local, cc 가 다르면 cc_mismatch, 같은 소켓 경로에 더 늦은 차례의 남의 산 등록이 있으면(그 소켓의 지금 주인이
// 아니다) stale_registration 이다.
//
// ★ 소켓의 주인은 같은 경로의 산 등록 가운데 가장 늦은 차례(tick) 하나다. 차례는 폴더 잠금 아래 하나씩 오르고 교체(regApply ② · ③)는 늘
// 더 늦은 차례가 하므로, 새 주인 파일이 놓이는 rename 한 번이 주인 바뀜의 원자 단위다 - 옛 등록 지우기가 그 뒤에 오거나(같은 잠금 안)
// 중간에 죽어 둘 다 남아도 주인은 하나로 읽힌다.
func regFor(regs []sessionReg, session, cc string) (sessionReg, string) {
	var found *sessionReg
	for i := range regs {
		r := regs[i]
		if r.ended() || r.FdSession != session {
			continue
		}
		if found == nil || (r.CC == cc && found.CC != cc) || (r.CC == cc) == (found.CC == cc) && r.WrittenAt > found.WrittenAt {
			found = &r
		}
	}
	switch {
	case found == nil:
		return sessionReg{}, model.WhyNotLocal
	case found.CC != cc:
		return sessionReg{}, model.WhyCCMismatch
	}
	if socketTaken(regs, *found) {
		return sessionReg{}, model.WhyStaleRegistration
	}
	return *found, ""
}

// socketTaken 은 같은 소켓 경로에 reg 보다 늦은 차례의 남의 산 등록이 있는가다 - 그러면 reg 는 그 소켓의 지금 주인이 아니다(교체 도중
// 죽어 둘 다 남은 꼴). 순수 함수다. 울릴 등록 고르기(regFor)와 세션 목록 훑기가 이 하나로 주인을 가른다.
func socketTaken(regs []sessionReg, reg sessionReg) bool {
	for _, r := range regs {
		if !r.ended() && r.CC != reg.CC && r.Socket == reg.Socket && r.Tick > reg.Tick {
			return true
		}
	}
	return false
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
func regRemoveIf(dir *privDir, cc, fp string) (bool, error) {
	removed := false
	err := withDirLock(dir, regLockBudget, func() error {
		r, err := readReg(dir, cc)
		if err != nil || r.fingerprint() != fp {
			return nil
		}
		if err := dir.remove(cc + ".json"); err != nil {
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
func agentSecret(dir *privDir, name string) (string, error) {
	path := dir.join(name)
	b, err := dir.read(name, 256)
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
	if err := dir.writeAtomic(name, []byte(v)); err != nil {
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
	reportedRejected  = "rejected"  // 제품이 같은 기록의 보고를 거듭 확정 거절했다(reportRejectMax 번 - 4xx 오류 본문)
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
	Rejects      int    `json:"rejects,omitempty"` // 이 기록의 보고를 제품이 확정 거절한 수(reportRejectMax 에 닿으면 rejected)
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
	// Obs 는 이 서버 agent 의 관측 루프 모습이다(관측 루프가 없는 판은 비운다 - 옛 status 는 모르는 칸을 버린다).
	Obs *agentObsLive `json:"obs,omitempty"`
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
func loadAgentState(dir *privDir, server, origin, account, machine string) (agentState, string) {
	fresh := agentState{V: agentStateVersion, Origin: origin, Account: account, Machine: machine, Rang: []rangRecord{}}
	b, err := dir.read(server+".json", agentFileMax)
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

func saveAgentState(dir *privDir, server string, st agentState) error {
	b, err := json.Marshal(st)
	if err != nil {
		return err
	}
	return dir.writeAtomic(server+".json", b)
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
