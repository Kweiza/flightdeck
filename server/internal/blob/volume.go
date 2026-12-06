package blob

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/kweiza/flightdeck/internal/durable"
	"github.com/kweiza/flightdeck/internal/filelock"
)

// Volume 은 디렉토리 하나에 바이트를 두는 Store 다. 꼴:
//
//	<root>/.lock                  볼륨 잠금(filelock) - 여는 동안 쥔다
//	<root>/LEDGER                 이 자리를 쓰는 원장의 식별(한 줄)
//	<root>/sha256/ab/cd/<sha>     바이트(0600)
//	<root>/tmp/up-*               올리는 중인 바이트(0600, O_EXCL)
//	<root>/orphan/<sha>-<unix초>  원장에 행이 없는 바이트의 격리본 - 이름의 시각부터 보존 기간을 잰다
//
// ★ 배타는 볼륨 잠금이 진다. 원장의 서버 잠금은 연결이 끊기면 다음 서버가 잡을 수 있는데 옛 서버는 몇 초 동안 그것을 모른다 - 그 틈에 두
// 서버가 같은 자리에서 쓸고 올리면 서로의 파일을 지운다. 그래서 표지를 보기 **전에** 이 잠금을 잡고, 마지막 올리기 · 쓸기가 끝난 뒤
// Close 가 푼다. LEDGER 는 신원(어느 원장의 자리인가)이지 잠금이 아니다.
type Volume struct {
	root string
	lock *os.File
}

// 볼륨을 못 연 갈래의 코드다(/healthz 의 attachments.code · 503 attachment_store_unavailable 의 까닭). 서버는 뜨고 첨부만 멈춘다.
const (
	CodeLocked      = "attachment_store_locked"      // 다른 프로세스가 같은 자리의 볼륨 잠금을 쥐었다
	CodeUnsupported = "attachment_store_unsupported" // 이 플랫폼은 파일 잠금이 없다 - 잠금 없는 볼륨은 안 연다
	CodeMismatch    = "attachment_store_mismatch"    // LEDGER 가 다른 원장의 것이다
	CodeUnmarked    = "attachment_store_unmarked"    // LEDGER 없이 비어 있지 않다
	CodeEmpty       = "attachment_store_empty"       // 원장에 첨부 행이 있는데 자리가 비었다(볼륨이 안 붙은 기동)
	CodeIO          = "attachment_store_io"          // 자리를 만들거나 읽지 못했다
)

// OpenError 는 볼륨을 못 연 까닭이다. Code 는 위 상수 가운데 하나다.
type OpenError struct {
	Code string
	Err  error
}

func (e *OpenError) Error() string { return e.Code + ": " + e.Err.Error() }
func (e *OpenError) Unwrap() error { return e.Err }

// LedgerFile 은 신원 표지의 이름이다.
const LedgerFile = "LEDGER"

// OpenVolume 은 root 를 첨부 자리로 연다. ledgerID 는 이 서버 원장의 식별이고, hasRows 는 원장에 첨부 행이 하나라도 있는가다(빈 자리를 첫
// 설치로 볼지 「볼륨이 안 붙은 기존 원장」으로 볼지 가른다). 실패는 *OpenError 다.
//
// 순서가 계약이다: 실경로 → 볼륨 잠금 → 표지 판정(없고 비었으면 이 원장 것으로 적는다) → 하위 자리. 표지는 자동으로 바꾸지 않는다.
func OpenVolume(root, ledgerID string, hasRows func() (bool, error)) (*Volume, error) {
	if strings.TrimSpace(ledgerID) == "" {
		return nil, &OpenError{Code: CodeIO, Err: errors.New("원장 식별이 비었다")}
	}
	if err := os.MkdirAll(root, 0o700); err != nil {
		return nil, &OpenError{Code: CodeIO, Err: fmt.Errorf("첨부 자리를 못 만들었다: %w", err)}
	}
	real, err := filepath.EvalSymlinks(root)
	if err != nil {
		return nil, &OpenError{Code: CodeIO, Err: fmt.Errorf("첨부 자리의 실경로를 못 풀었다: %w", err)}
	}
	if !filelock.Supported {
		return nil, &OpenError{Code: CodeUnsupported, Err: errors.New("이 플랫폼은 파일 잠금이 없다")}
	}
	lf, err := os.OpenFile(filepath.Join(real, ".lock"), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, &OpenError{Code: CodeIO, Err: fmt.Errorf("볼륨 잠금 파일을 못 열었다: %w", err)}
	}
	ok, err := filelock.TryLock(lf)
	if err != nil || !ok {
		_ = lf.Close()
		if err == nil {
			err = errors.New("다른 프로세스가 이 첨부 자리를 쥐고 있다")
		}
		return nil, &OpenError{Code: CodeLocked, Err: err}
	}
	v := &Volume{root: real, lock: lf}
	if err := v.claim(ledgerID, hasRows); err != nil {
		v.Close()
		return nil, err
	}
	for _, d := range []string{"sha256", "tmp", "orphan"} {
		if err := mkdirSynced(real, filepath.Join(real, d)); err != nil {
			v.Close()
			return nil, &OpenError{Code: CodeIO, Err: err}
		}
	}
	return v, nil
}

// claim 은 표지를 판정한다. 잠금을 쥔 뒤에만 부른다.
func (v *Volume) claim(ledgerID string, hasRows func() (bool, error)) error {
	b, err := os.ReadFile(filepath.Join(v.root, LedgerFile))
	switch {
	case err == nil:
		if got := strings.TrimSpace(string(b)); got != ledgerID {
			return &OpenError{Code: CodeMismatch, Err: fmt.Errorf("이 자리는 다른 원장(%s)의 것이다 - 이 원장은 %s", clip(got, 32), ledgerID)}
		}
		return nil
	case !errors.Is(err, fs.ErrNotExist):
		return &OpenError{Code: CodeIO, Err: fmt.Errorf("표지를 못 읽었다: %w", err)}
	}
	ents, err := os.ReadDir(v.root)
	if err != nil {
		return &OpenError{Code: CodeIO, Err: fmt.Errorf("첨부 자리를 못 읽었다: %w", err)}
	}
	for _, e := range ents {
		if e.Name() != ".lock" && !strings.HasPrefix(e.Name(), ".LEDGER-") {
			return &OpenError{Code: CodeUnmarked, Err: errors.New("표지 없이 비어 있지 않다 - 어느 원장의 바이트인지 모른다")}
		}
	}
	rows, err := hasRows()
	if err != nil {
		return &OpenError{Code: CodeIO, Err: fmt.Errorf("원장의 첨부 행을 못 셌다: %w", err)}
	}
	if rows {
		return &OpenError{Code: CodeEmpty, Err: errors.New("원장에 첨부 행이 있는데 자리가 비었다 - 볼륨이 안 붙었거나 다른 자리다")}
	}
	return writeMarker(v.root, ledgerID)
}

// writeMarker 는 표지를 원자적으로 만든다: 임시 파일에 쓰고 굳힌 뒤 link(있으면 실패) → 디렉토리 fsync.
func writeMarker(root, id string) error {
	tmp, err := os.CreateTemp(root, ".LEDGER-*")
	if err != nil {
		return &OpenError{Code: CodeIO, Err: err}
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.WriteString(id + "\n"); err != nil {
		_ = tmp.Close()
		return &OpenError{Code: CodeIO, Err: err}
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return &OpenError{Code: CodeIO, Err: err}
	}
	if err := tmp.Close(); err != nil {
		return &OpenError{Code: CodeIO, Err: err}
	}
	if err := os.Link(tmp.Name(), filepath.Join(root, LedgerFile)); err != nil {
		return &OpenError{Code: CodeIO, Err: fmt.Errorf("표지를 못 붙였다: %w", err)}
	}
	if err := durable.SyncDir(root); err != nil {
		return &OpenError{Code: CodeIO, Err: err}
	}
	return nil
}

// Close 는 볼륨 잠금을 푼다. 여러 번 불러도 된다.
func (v *Volume) Close() {
	if v == nil || v.lock == nil {
		return
	}
	filelock.Unlock(v.lock)
	_ = v.lock.Close()
	v.lock = nil
}

// Root 는 볼륨의 실경로다.
func (v *Volume) Root() string { return v.root }

func (v *Volume) path(sha string) string {
	return filepath.Join(v.root, "sha256", sha[0:2], sha[2:4], sha)
}

// copyBuf 는 본문을 흘리는 버퍼 크기다 - 본문이 어디에도 모이지 않으므로 메모리 증가는 요청마다 이 버퍼 하나다.
const copyBuf = 256 << 10

// Put 은 Store.Put 이다. 본문을 tmp 로 흘리며 크기 · 해시를 재고, 맞을 때만 fsync → 제자리 rename → 부모 디렉토리 fsync 를 한다. 이미 같은
// 자리에 파일이 있어도 믿지 않고 방금 검증한 tmp 로 갈음한다(같은 내용이라 열린 읽기는 옛 inode 로 끝까지 간다). 실패하면 tmp 를 지우고
// 자리 변화 0 이다. 끝나면 같은 sha 의 격리본을 지운다.
func (v *Volume) Put(ctx context.Context, sha string, r io.Reader, size int64) error {
	if !ValidSHA(sha) {
		return ErrBadSHA
	}
	f, err := os.CreateTemp(filepath.Join(v.root, "tmp"), "up-*")
	if err != nil {
		return spaceErr(err)
	}
	tmp := f.Name()
	placed := false
	defer func() {
		if !placed {
			_ = f.Close()
			_ = os.Remove(tmp)
		}
	}()
	h := sha256.New()
	n, err := io.CopyBuffer(io.MultiWriter(f, h), io.LimitReader(r, size+1), make([]byte, copyBuf))
	if err != nil {
		return spaceErr(err)
	}
	if n != size {
		return ErrSizeMismatch
	}
	if hex.EncodeToString(h.Sum(nil)) != sha {
		return ErrHashMismatch
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return spaceErr(err)
	}
	if err := f.Close(); err != nil {
		return spaceErr(err)
	}
	dst := v.path(sha)
	if err := mkdirSynced(filepath.Join(v.root, "sha256"), filepath.Dir(dst)); err != nil {
		return spaceErr(err)
	}
	if err := os.Rename(tmp, dst); err != nil {
		return spaceErr(err)
	}
	placed = true
	if err := durable.SyncDir(filepath.Dir(dst)); err != nil {
		return err
	}
	return v.dropOrphans(sha)
}

// spaceErr 는 디스크 참을 ErrNoSpace 로 옮긴다.
func spaceErr(err error) error {
	if errors.Is(err, syscall.ENOSPC) {
		return fmt.Errorf("%w: %v", ErrNoSpace, err)
	}
	return err
}

// mkdirSynced 는 dir 까지 없는 디렉토리를 만들고, 새로 만든 디렉토리마다 그 부모를 fsync 한다. base 는 이미 있는 위쪽이다.
func mkdirSynced(base, dir string) error {
	if _, err := os.Stat(dir); err == nil {
		return nil
	}
	parent := filepath.Dir(dir)
	if dir != base && parent != dir {
		if err := mkdirSynced(base, parent); err != nil {
			return err
		}
	}
	if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	return durable.SyncDir(parent)
}

// Open 은 Store.Open 이다. 일반 파일만 연다.
func (v *Volume) Open(sha string) (*os.File, os.FileInfo, error) {
	if !ValidSHA(sha) {
		return nil, nil, ErrBadSHA
	}
	f, err := os.Open(v.path(sha))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil, ErrNotFound
	}
	if err != nil {
		return nil, nil, err
	}
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() {
		_ = f.Close()
		if err == nil {
			err = ErrNotFound
		}
		return nil, nil, err
	}
	return f, fi, nil
}

// Stat 은 Store.Stat 이다.
func (v *Volume) Stat(sha string) (int64, error) {
	if !ValidSHA(sha) {
		return 0, ErrBadSHA
	}
	fi, err := os.Stat(v.path(sha))
	if errors.Is(err, fs.ErrNotExist) {
		return 0, ErrNotFound
	}
	if err != nil {
		return 0, err
	}
	if !fi.Mode().IsRegular() {
		return 0, ErrNotFound
	}
	return fi.Size(), nil
}

// Delete 는 Store.Delete 다.
func (v *Volume) Delete(sha string) error {
	if !ValidSHA(sha) {
		return ErrBadSHA
	}
	p := v.path(sha)
	if err := os.Remove(p); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	return durable.SyncDir(filepath.Dir(p))
}

// SweepTmp 는 tmp 에서 olderThan 보다 오래된 파일을 지운다(죽은 프로세스가 남긴 올리기). 나이로만 지운다 - 도는 올리기의 tmp 는 그
// 올리기의 총기한보다 젊다. 지운 수를 낸다.
func (v *Volume) SweepTmp(now time.Time, olderThan time.Duration) (int, error) {
	dir := filepath.Join(v.root, "tmp")
	ents, err := os.ReadDir(dir)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, e := range ents {
		fi, err := e.Info()
		if err != nil || !strings.HasPrefix(e.Name(), "up-") || now.Sub(fi.ModTime()) <= olderThan {
			continue
		}
		if os.Remove(filepath.Join(dir, e.Name())) == nil {
			n++
		}
	}
	return n, nil
}

// List 는 제자리의 바이트 sha 를 정렬해 많아야 limit 개 낸다(after 보다 큰 것부터 - 쪽 넘기기). 꼴이 아닌 이름은 건너뛴다.
func (v *Volume) List(after string, limit int) ([]string, error) {
	var out []string
	err := filepath.WalkDir(filepath.Join(v.root, "sha256"), func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		name := d.Name()
		if ValidSHA(name) && d.Type().IsRegular() && name > after && p == v.path(name) {
			out = append(out, name)
		}
		return nil
	})
	sort.Strings(out)
	if len(out) > limit {
		out = out[:limit]
	}
	return out, err
}

// Orphan 은 격리본 하나다.
type Orphan struct {
	SHA   string
	Since time.Time // 행이 없음을 처음 확인한 시각(이름에 박힌 값)
	name  string
}

// Quarantine 은 제자리 바이트를 격리한다(행이 없음을 처음 확인한 때). 이름에 그 시각을 박는다 - 보존 기간은 파일 나이가 아니라 이 시각에서
// 잰다(옛 덤프 복원 뒤 첫 쓸기가 한 달 된 바이트를 곧바로 지우지 않게).
func (v *Volume) Quarantine(sha string, at time.Time) error {
	if !ValidSHA(sha) {
		return ErrBadSHA
	}
	src := v.path(sha)
	dst := filepath.Join(v.root, "orphan", sha+"-"+strconv.FormatInt(at.Unix(), 10))
	if err := os.Rename(src, dst); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	if err := durable.SyncDir(filepath.Dir(dst)); err != nil {
		return err
	}
	return durable.SyncDir(filepath.Dir(src))
}

// Orphans 는 격리본 목록이다(꼴이 아닌 이름은 건너뛴다).
func (v *Volume) Orphans() ([]Orphan, error) {
	ents, err := os.ReadDir(filepath.Join(v.root, "orphan"))
	if err != nil {
		return nil, err
	}
	var out []Orphan
	for _, e := range ents {
		sha, ts, ok := strings.Cut(e.Name(), "-")
		sec, perr := strconv.ParseInt(ts, 10, 64)
		if !ok || perr != nil || !ValidSHA(sha) || !e.Type().IsRegular() {
			continue
		}
		out = append(out, Orphan{SHA: sha, Since: time.Unix(sec, 0).UTC(), name: e.Name()})
	}
	return out, nil
}

// DropOrphan 은 격리본을 지운다.
func (v *Volume) DropOrphan(o Orphan) error {
	err := os.Remove(filepath.Join(v.root, "orphan", o.name))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}

// RestoreOrphan 은 원장에 행이 다시 생긴 격리본을 제자리로 되돌린다. 해시를 다시 재고 맞을 때만이다 - 틀린 격리본은 지운다(그 sha 의 다음
// 올리기가 메운다). 제자리에 이미 파일이 있으면 격리본만 지운다. 되돌렸는가를 낸다.
func (v *Volume) RestoreOrphan(o Orphan) (bool, error) {
	src := filepath.Join(v.root, "orphan", o.name)
	if _, err := v.Stat(o.SHA); err == nil {
		return false, v.DropOrphan(o)
	}
	ok, err := fileHashIs(src, o.SHA)
	if err != nil {
		return false, err
	}
	if !ok {
		return false, v.DropOrphan(o)
	}
	dst := v.path(o.SHA)
	if err := mkdirSynced(filepath.Join(v.root, "sha256"), filepath.Dir(dst)); err != nil {
		return false, err
	}
	if err := os.Rename(src, dst); err != nil {
		return false, err
	}
	if err := durable.SyncDir(filepath.Dir(dst)); err != nil {
		return true, err
	}
	return true, durable.SyncDir(filepath.Dir(src))
}

// dropOrphans 는 sha 의 격리본을 모두 지운다(방금 검증한 바이트가 제자리에 섰다).
func (v *Volume) dropOrphans(sha string) error {
	matches, err := filepath.Glob(filepath.Join(v.root, "orphan", sha+"-*"))
	if err != nil {
		return err
	}
	for _, m := range matches {
		if err := os.Remove(m); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return nil
}

func fileHashIs(p, sha string) (bool, error) {
	f, err := os.Open(p)
	if err != nil {
		return false, err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.CopyBuffer(h, f, make([]byte, copyBuf)); err != nil {
		return false, err
	}
	return hex.EncodeToString(h.Sum(nil)) == sha, nil
}
