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
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/kweiza/flightdeck/internal/durable"
	"github.com/kweiza/flightdeck/internal/filelock"
	"github.com/kweiza/flightdeck/internal/ledgermark"
)

// Volume 은 디렉토리 하나에 바이트를 두는 Store 다. 꼴:
//
//	<root>/.lock                  볼륨 잠금(filelock) - 여는 동안 쥔다
//	<root>/LEDGER                 이 자리를 쓰는 원장의 식별(한 줄)
//	<root>/sha256/ab/cd/<sha>     바이트(0600)
//	<root>/tmp/up-*               올리는 중인 바이트(0600, O_EXCL)
//	<root>/orphan/<sha>-<unix초>  원장에 행이 없는 바이트의 격리본 - 이름의 시각부터 보존 기간을 잰다
//	<root>/held/<sha>             머리가 비밀 꼴이라 열람에서 뺀 바이트(ScanSecrets - 지우지 않는다, 운영자가 정한다)
//	<root>/SECRETSCAN             마지막으로 다 훑은 비밀 꼴 판정의 판(SecretScanRev)
//
// ★ 배타는 볼륨 잠금이 진다. 원장의 서버 잠금은 연결이 끊기면 다음 서버가 잡을 수 있는데 옛 서버는 몇 초 동안 그것을 모른다 - 그 틈에 두
// 서버가 같은 자리에서 쓸고 올리면 서로의 파일을 지운다. 그래서 표지를 보기 **전에** 이 잠금을 잡고, 마지막 올리기 · 쓸기가 끝난 뒤
// Close 가 푼다. LEDGER 는 신원(어느 원장의 자리인가)이지 잠금이 아니다.
type Volume struct {
	root string
	lock *os.File
	// dirs 는 이름이 부모에 굳은 것(부모 fsync 성공)을 이 볼륨에서 확인한 디렉토리다 - 이미 보이는 디렉토리도 여기 없으면 부모를 다시
	// 굳힌 뒤에 쓴다(남의 올리기가 막 만들고 아직 못 굳힌 디렉토리 · 부모 fsync 가 실패한 디렉토리에 바이트를 놓고 201 을 내지 않게).
	dirs sync.Map
	// denied 는 이번 기동 동안의 거부 집합이다(place.go 머리말) - sha 마다 빈 값.
	denied sync.Map
}

// 시험의 끼움 자리다(운영은 그대로 - 같은 꾸러미 시험만 바꾼다): 디렉토리 굳히기 · 디렉토리 읽기 · 볼륨 잠금.
var (
	syncDir = durable.SyncDir
	readDir = os.ReadDir
	tryLock = filelock.TryLock
)

// 볼륨을 못 연 갈래의 코드다(/healthz 의 attachments.code · 503 attachment_store_unavailable 의 까닭). 서버는 뜨고 첨부만 멈춘다.
const (
	CodeLocked      = "attachment_store_locked"      // 다른 프로세스가 같은 자리의 볼륨 잠금을 쥐었다(잠금 호출의 실제 오류는 CodeIO)
	CodeUnsupported = "attachment_store_unsupported" // 이 플랫폼은 파일 잠금이 없다 - 잠금 없는 볼륨은 안 연다
	CodeMismatch    = "attachment_store_mismatch"    // LEDGER 가 다른 원장의 것이다
	CodeUnmarked    = "attachment_store_unmarked"    // LEDGER 없이 비어 있지 않다
	CodeEmpty       = "attachment_store_empty"       // 원장에 첨부 행이 있는데 자리가 비었다(볼륨이 안 붙은 기동)
	CodeIO          = "attachment_store_io"          // 자리를 만들거나 읽지 못했다 · 볼륨 잠금 호출이 실패했다
)

// OpenError 는 볼륨을 못 연 까닭이다. Code 는 위 상수 가운데 하나다.
type OpenError struct {
	Code string
	Err  error
}

func (e *OpenError) Error() string { return e.Code + ": " + e.Err.Error() }
func (e *OpenError) Unwrap() error { return e.Err }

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
	// 「남이 쥐었다」(ok 거짓)와 잠금 호출의 실제 오류(ENOLCK · ENOTSUP · EIO)를 가른다 - 앞은 서버가 둘이라는 뜻이고(기다리면 풀린다),
	// 뒤는 자리 · 파일 시스템을 고칠 일이다.
	ok, err := filelock.AcquireWith(tryLock, lf, 0, 0) // 기한 0 - 한 번만 잰다(서버 둘이면 기다리지 않고 CodeLocked)
	switch {
	case err != nil:
		_ = lf.Close()
		return nil, &OpenError{Code: CodeIO, Err: fmt.Errorf("볼륨 잠금을 못 걸었다: %w", err)}
	case !ok:
		_ = lf.Close()
		return nil, &OpenError{Code: CodeLocked, Err: errors.New("다른 프로세스가 이 첨부 자리를 쥐고 있다")}
	}
	v := &Volume{root: real, lock: lf}
	if err := v.claim(ledgerID, hasRows); err != nil {
		v.Close()
		return nil, err
	}
	for _, d := range []string{"sha256", "tmp", "orphan", heldDir} {
		if err := v.ensureDir(real, filepath.Join(real, d)); err != nil {
			v.Close()
			return nil, &OpenError{Code: CodeIO, Err: err}
		}
	}
	return v, nil
}

// claim 은 표지를 판정한다. 잠금을 쥔 뒤에만 부른다.
func (v *Volume) claim(ledgerID string, hasRows func() (bool, error)) error {
	present, err := ledgermark.Check(v.root, ledgerID)
	var mis *ledgermark.MismatchError
	switch {
	case errors.As(err, &mis):
		return &OpenError{Code: CodeMismatch, Err: fmt.Errorf("이 자리는 다른 원장(%s)의 것이다 - 이 원장은 %s", clip(mis.Found, 32), ledgerID)}
	case err != nil:
		return &OpenError{Code: CodeIO, Err: err}
	case present:
		return nil
	}
	ents, err := os.ReadDir(v.root)
	if err != nil {
		return &OpenError{Code: CodeIO, Err: fmt.Errorf("첨부 자리를 못 읽었다: %w", err)}
	}
	for _, e := range ents {
		if e.Name() != ".lock" && !ledgermark.IsTemp(e.Name()) {
			return &OpenError{Code: CodeUnmarked, Err: fmt.Errorf("표지 없이 비어 있지 않다 - 어느 원장의 바이트인지 모른다(이 원장은 %s)", ledgerID)}
		}
	}
	rows, err := hasRows()
	if err != nil {
		return &OpenError{Code: CodeIO, Err: fmt.Errorf("원장의 첨부 행을 못 셌다: %w", err)}
	}
	if rows {
		return &OpenError{Code: CodeEmpty, Err: fmt.Errorf("원장에 첨부 행이 있는데 자리가 비었다 - 볼륨이 안 붙었거나 다른 자리다(이 원장은 %s)", ledgerID)}
	}
	return writeMarker(v.root, ledgerID)
}

// writeMarker 는 표지를 원자적으로 만든다(ledgermark.Create - 판단 원장 백업 자리의 표지와 한 벌).
func writeMarker(root, id string) error {
	if err := ledgermark.Create(root, id); err != nil {
		return &OpenError{Code: CodeIO, Err: fmt.Errorf("표지를 못 붙였다: %w", err)}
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
// 자리 변화 0 이다. 같은 sha 의 격리본은 건드리지 않는다 - 행 커밋이 확정된 뒤에 부른 쪽이 DropOrphans 로 지운다(행이 안 서면 격리본이
// 그대로 복구본으로 남는다).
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
	head := &headWriter{max: HeadScanLen}
	n, err := io.CopyBuffer(io.MultiWriter(f, h, head), io.LimitReader(r, size+1), make([]byte, copyBuf))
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
	if err := v.ensureDir(filepath.Join(v.root, "sha256"), filepath.Dir(dst)); err != nil {
		return spaceErr(err)
	}
	if err := os.Rename(tmp, dst); err != nil {
		return spaceErr(err)
	}
	placed = true
	// 검증된 바이트가 섰고 그 머리가 비밀 꼴이 아니면 이번 기동의 거부를 푼다(머리를 못 읽었던 sha 를 다시 올린 경우). 비밀 꼴이면 그대로
	// 둔다 - 부른 쪽의 판정을 믿지 않고 여기서 다시 잰다.
	if !SecretHead(head.b) {
		v.undeny(sha)
	}
	return syncDir(filepath.Dir(dst))
}

// headWriter 는 흘러가는 본문의 앞 max 바이트를 모은다(Put 의 거부 풀기 판정).
type headWriter struct {
	b   []byte
	max int
}

func (w *headWriter) Write(p []byte) (int, error) {
	if n := w.max - len(w.b); n > 0 {
		w.b = append(w.b, p[:min(n, len(p))]...)
	}
	return len(p), nil
}

// spaceErr 는 디스크 참을 ErrNoSpace 로 옮긴다.
func spaceErr(err error) error {
	if errors.Is(err, syscall.ENOSPC) {
		return fmt.Errorf("%w: %v", ErrNoSpace, err)
	}
	return err
}

// ensureDir 는 base 아래 dir 까지 디렉토리를 만들고, 각 디렉토리의 이름이 부모에 굳었음(부모 fsync 성공)을 확인한 뒤에만 돌아온다. 이미
// 있는 디렉토리도 이 볼륨이 굳힘을 확인한 적이 없으면 부모를 다시 굳힌다 - 「있다」는 「굳었다」가 아니다(다른 올리기가 막 만들고 아직 못
// 굳혔거나, 그 fsync 가 실패했다). 확인은 디렉토리마다 한 번이고 성공한 뒤에만 적는다. base 는 이미 굳은 위쪽이다.
func (v *Volume) ensureDir(base, dir string) error {
	if dir == base {
		return nil
	}
	if _, ok := v.dirs.Load(dir); ok {
		return nil
	}
	parent := filepath.Dir(dir)
	if parent == dir {
		return fmt.Errorf("%s 는 첨부 자리 %s 아래가 아니다", dir, base)
	}
	if err := v.ensureDir(base, parent); err != nil {
		return err
	}
	if err := os.Mkdir(dir, 0o700); err != nil {
		if !errors.Is(err, fs.ErrExist) {
			return err
		}
		// 이미 있는 이름은 링크 아닌 디렉토리여야 한다 - 링크를 따라 볼륨 밖에 쓰거나 읽지 않는다(place.go).
		if fi, err := os.Lstat(dir); err != nil || !fi.IsDir() {
			return fmt.Errorf("%s 는 링크이거나 디렉토리가 아니다", filepath.Base(dir))
		}
	}
	if err := syncDir(parent); err != nil {
		return err
	}
	v.dirs.Store(dir, struct{}{})
	return nil
}

// Open 은 Store.Open 이다. 일반 파일만 연다 - 링크 · 거부 집합의 sha 는 ErrNotFound(place.go).
func (v *Volume) Open(sha string) (*os.File, os.FileInfo, error) {
	p, err := v.primary(sha)
	if err != nil {
		return nil, nil, err
	}
	return openRegular(p)
}

// Stat 은 Store.Stat 이다. Open 과 같은 규칙이다(링크 · 거부 집합은 ErrNotFound).
func (v *Volume) Stat(sha string) (int64, error) {
	p, err := v.primary(sha)
	if err != nil {
		return 0, err
	}
	fi, err := os.Lstat(p)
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
	return syncDir(filepath.Dir(p))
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

// Walk 는 제자리 바이트의 sha 를 이름 차례로 **한 번** 훑으며 많아야 batch 개씩 fn 에 넘긴다. 디렉토리마다 한 번만 읽으므로 메모리는
// 디렉토리 하나와 묶음 하나다. 묶음을 넘기기 전 · 디렉토리마다 ctx 를 본다 - 취소되면 ctx.Err() 로 돌아온다. fn 이 받은 조각은 다음 묶음에
// 다시 쓰인다(붙들지 않는다). 꼴이 아닌 이름 · 제자리가 아닌 파일은 건너뛴다.
func (v *Volume) Walk(ctx context.Context, batch int, fn func([]string) error) error {
	if batch < 1 {
		batch = 1
	}
	base := filepath.Join(v.root, "sha256")
	buf := make([]string, 0, batch)
	flush := func() error {
		if len(buf) == 0 {
			return nil
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		err := fn(buf)
		buf = buf[:0]
		return err
	}
	top, err := readDir(base)
	if err != nil {
		return err
	}
	for _, a := range top {
		if !a.IsDir() || len(a.Name()) != 2 {
			continue
		}
		mid, err := readDir(filepath.Join(base, a.Name()))
		if err != nil {
			return err
		}
		for _, b := range mid {
			if !b.IsDir() || len(b.Name()) != 2 {
				continue
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			leaf, err := readDir(filepath.Join(base, a.Name(), b.Name()))
			if err != nil {
				return err
			}
			for _, e := range leaf {
				name := e.Name()
				if !ValidSHA(name) || !e.Type().IsRegular() || name[0:2] != a.Name() || name[2:4] != b.Name() {
					continue
				}
				if buf = append(buf, name); len(buf) == batch {
					if err := flush(); err != nil {
						return err
					}
				}
			}
		}
	}
	return flush()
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
	err := moveSynced(v.path(sha), filepath.Join(v.root, "orphan", sha+"-"+strconv.FormatInt(at.Unix(), 10)))
	if err != nil && stageOf(err) == moveRename && errors.Is(err, fs.ErrNotExist) {
		return nil // 이미 없다 - fsync 의 없음은 삼키지 않는다
	}
	return err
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
// 올리기가 메운다). 제자리에 이미 파일이 있으면 그 해시가 맞을 때만 격리본을 버리고, 틀리면(부분 복원 · 손상) 검증된 격리본으로 바꾼다 -
// 정상본을 버리고 손상본을 남기지 않는다. 되돌렸는가(제자리를 격리본으로 채웠는가)를 낸다.
func (v *Volume) RestoreOrphan(o Orphan) (bool, error) {
	if v.isDenied(o.SHA) {
		return false, nil // 훑기가 못 재거나 못 뺀 sha 는 제자리로 안 되돌린다(격리본은 둔다)
	}
	src := filepath.Join(v.root, "orphan", o.name)
	dst := v.path(o.SHA)
	if _, err := v.Stat(o.SHA); err == nil {
		good, err := fileHashIs(dst, o.SHA)
		if err != nil {
			return false, err
		}
		if good {
			return false, v.DropOrphan(o)
		}
	}
	ok, err := fileHashIs(src, o.SHA)
	if err != nil {
		return false, err
	}
	if !ok {
		return false, v.DropOrphan(o)
	}
	if err := v.ensureDir(filepath.Join(v.root, "sha256"), filepath.Dir(dst)); err != nil {
		return false, err
	}
	if err := moveSynced(src, dst); err != nil {
		return stageOf(err) == moveSync, err
	}
	return true, nil
}

// DropOrphans 는 sha 의 격리본을 모두 지운다. 그 sha 의 행 커밋이 확정되고 검증된 바이트가 제자리에 선 뒤에만 부른다(Put 은 안 지운다 -
// 행이 안 서는 올리기가 복구본을 앗지 않게).
func (v *Volume) DropOrphans(sha string) error {
	if !ValidSHA(sha) {
		return ErrBadSHA
	}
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
	f, _, err := openRegular(p)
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
