package blob

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/durable"
	"github.com/kweiza/flightdeck/internal/ledgermark"
)

func shaOf(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

func noRows() (bool, error) { return false, nil }

func openTest(t *testing.T) (*Volume, string) {
	t.Helper()
	dir := t.TempDir()
	v, err := OpenVolume(dir, "ledger-a", noRows)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(v.Close)
	return v, dir
}

func dirCount(t *testing.T, dir string) int {
	t.Helper()
	ents, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	return len(ents)
}

func codeOf(err error) string {
	var oe *OpenError
	if errors.As(err, &oe) {
		return oe.Code
	}
	return ""
}

func TestPutRoundTripAroundSniffBoundary(t *testing.T) {
	v, _ := openTest(t)
	for _, n := range []int{1, SniffLen - 1, SniffLen, SniffLen + 1, copyBuf + 7} {
		body := bytes.Repeat([]byte{byte(n)}, n)
		sha := shaOf(body)
		if err := v.Put(context.Background(), sha, bytes.NewReader(body), int64(n)); err != nil {
			t.Fatalf("%d 바이트 Put: %v", n, err)
		}
		f, fi, err := v.Open(sha)
		if err != nil {
			t.Fatal(err)
		}
		got, _ := io.ReadAll(f)
		_ = f.Close()
		if !bytes.Equal(got, body) || fi.Size() != int64(n) {
			t.Fatalf("%d 바이트가 바이트 그대로 안 돌아왔다(%d)", n, len(got))
		}
		if fi.Mode().Perm() != 0o600 {
			t.Fatalf("바이트 권한 %v, want 0600", fi.Mode().Perm())
		}
	}
}

func TestPutMismatchLeavesNothing(t *testing.T) {
	v, dir := openTest(t)
	body := []byte("hello attachment")
	sha := shaOf(body)
	for name, c := range map[string]struct {
		body []byte
		size int64
		want error
	}{
		"해시":    {[]byte("hello attachmenT"), int64(len(body)), ErrHashMismatch},
		"짧은 본문": {body[:5], int64(len(body)), ErrSizeMismatch},
		"긴 본문":  {append(body, 'x'), int64(len(body)), ErrSizeMismatch},
	} {
		if err := v.Put(context.Background(), sha, bytes.NewReader(c.body), c.size); !errors.Is(err, c.want) {
			t.Fatalf("%s: err = %v, want %v", name, err, c.want)
		}
		if _, err := v.Stat(sha); !errors.Is(err, ErrNotFound) {
			t.Fatalf("%s: 어긋난 본문이 제자리에 섰다: %v", name, err)
		}
		if n := dirCount(t, filepath.Join(dir, "tmp")); n != 0 {
			t.Fatalf("%s: tmp 에 %d 개가 남았다", name, n)
		}
	}
	if err := v.Put(context.Background(), "../../etc/passwd", bytes.NewReader(body), 1); !errors.Is(err, ErrBadSHA) {
		t.Fatalf("꼴이 아닌 sha: %v", err)
	}
}

func TestPutReplacesExistingWithVerifiedBytes(t *testing.T) {
	v, _ := openTest(t)
	body := []byte("the real bytes")
	sha := shaOf(body)
	if err := os.MkdirAll(filepath.Dir(v.path(sha)), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(v.path(sha), []byte("corrupt"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := v.Put(context.Background(), sha, bytes.NewReader(body), int64(len(body))); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(v.path(sha))
	if !bytes.Equal(got, body) {
		t.Fatalf("제자리의 깨진 파일을 믿었다: %q", got)
	}
}

// Put 은 격리본을 안 건드린다 - 행이 안 서는 올리기(철회 · 용량)가 복구본을 앗지 않게. 행 커밋이 확정된 뒤 DropOrphans 가 지운다.
func TestPutKeepsQuarantinedCopyUntilDropOrphans(t *testing.T) {
	v, dir := openTest(t)
	body := []byte("orphaned once")
	sha := shaOf(body)
	if err := os.WriteFile(filepath.Join(dir, "orphan", sha+"-100"), body, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := v.Put(context.Background(), sha, bytes.NewReader(body), int64(len(body))); err != nil {
		t.Fatal(err)
	}
	if n := dirCount(t, filepath.Join(dir, "orphan")); n != 1 {
		t.Fatalf("Put 이 격리본을 건드렸다(남은 %d 개)", n)
	}
	if err := v.DropOrphans(sha); err != nil {
		t.Fatal(err)
	}
	if n := dirCount(t, filepath.Join(dir, "orphan")); n != 0 {
		t.Fatalf("DropOrphans 뒤 격리본 %d 개가 남았다", n)
	}
}

// shaPair 는 sha 의 앞 두 글자(첫 디렉토리)가 같고 둘째 디렉토리가 다른 두 본문이다.
func shaPair(t *testing.T, tag string) ([]byte, []byte) {
	t.Helper()
	first := []byte(tag + "-0")
	for i := 1; i < 100000; i++ {
		b := []byte(fmt.Sprintf("%s-%d", tag, i))
		if s, f := shaOf(b), shaOf(first); s[:2] == f[:2] && s[2:4] != f[2:4] {
			return first, b
		}
	}
	t.Fatal("짝을 못 찾았다")
	return nil, nil
}

// 「디렉토리가 있다」는 「그 이름이 부모에 굳었다」가 아니다: 부모 fsync 가 실패한 디렉토리는 다음 올리기가 부모를 다시 굳힌 뒤에만 쓴다(남의
// 올리기가 막 만들고 아직 못 굳힌 디렉토리도 같은 갈래다 - 확인은 굳힘이 성공한 뒤에만 적는다).
func TestPutResyncsParentAfterFailedSync(t *testing.T) {
	v, _ := openTest(t)
	base := filepath.Join(v.Root(), "sha256")
	one, two := shaPair(t, "resync")
	var calls []string
	failed := false
	syncDir = func(p string) error {
		calls = append(calls, p)
		if p == base && !failed {
			failed = true
			return errors.New("꾸민 fsync 실패")
		}
		return durable.SyncDir(p)
	}
	t.Cleanup(func() { syncDir = durable.SyncDir })
	if err := v.Put(context.Background(), shaOf(one), bytes.NewReader(one), int64(len(one))); err == nil {
		t.Fatal("부모 fsync 실패를 삼켰다")
	}
	if _, err := v.Stat(shaOf(one)); !errors.Is(err, ErrNotFound) {
		t.Fatal("부모를 못 굳힌 디렉토리에 바이트를 놓았다")
	}
	calls = nil
	if err := v.Put(context.Background(), shaOf(two), bytes.NewReader(two), int64(len(two))); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(calls, base) {
		t.Fatalf("이미 보이는(굳힘 실패한) 디렉토리를 부모를 다시 굳히지 않고 썼다: %v", calls)
	}
	calls = nil
	if err := v.Put(context.Background(), shaOf(one), bytes.NewReader(one), int64(len(one))); err != nil {
		t.Fatal(err)
	}
	if slices.Contains(calls, base) {
		t.Fatalf("굳힘을 확인한 디렉토리의 부모를 또 굳혔다: %v", calls)
	}
}

// Walk 는 제자리를 한 번 훑는다: 디렉토리마다 한 번 읽고, 이름 차례로 많아야 batch 개씩 넘기며, 묶음 사이에 취소를 본다.
func TestWalkOnePassBatchesAndCancel(t *testing.T) {
	v, dir := openTest(t)
	var want []string
	dirs := map[string]bool{}
	for i := 0; i < 7; i++ {
		b := []byte(fmt.Sprintf("walk-%d", i))
		s := shaOf(b)
		if err := v.Put(context.Background(), s, bytes.NewReader(b), int64(len(b))); err != nil {
			t.Fatal(err)
		}
		want = append(want, s)
		dirs[s[:2]], dirs[s[:2]+"/"+s[2:4]] = true, true
	}
	slices.Sort(want)
	// 꼴이 아닌 이름 · 제자리가 아닌 파일은 건너뛴다.
	if err := writeFile(filepath.Join(dir, "sha256", want[0][:2], want[0][2:4], "README"), []byte("x")); err != nil {
		t.Fatal(err)
	}
	if err := writeFile(filepath.Join(dir, "sha256", want[0][:2], want[0][2:4], strings.Repeat("f", 64)), []byte("x")); err != nil {
		t.Fatal(err)
	}
	reads := 0
	readDir = func(p string) ([]os.DirEntry, error) { reads++; return os.ReadDir(p) }
	t.Cleanup(func() { readDir = os.ReadDir })
	var got []string
	err := v.Walk(context.Background(), 3, func(b []string) error {
		if len(b) > 3 {
			t.Errorf("묶음 %d 개(상한 3)", len(b))
		}
		got = append(got, b...)
		return nil
	})
	if err != nil || !slices.Equal(got, want) {
		t.Fatalf("Walk = %v, %v; want %v", got, err, want)
	}
	if reads != 1+len(dirs) {
		t.Fatalf("디렉토리 읽기 %d 번(한 번 훑기면 %d)", reads, 1+len(dirs))
	}
	ctx, cancel := context.WithCancel(context.Background())
	calls := 0
	err = v.Walk(ctx, 2, func([]string) error { calls++; cancel(); return nil })
	if !errors.Is(err, context.Canceled) || calls != 1 {
		t.Fatalf("묶음 사이 취소 = %v (묶음 %d 번)", err, calls)
	}
	// 묶음이 하나도 차지 않아도 디렉토리마다 취소를 본다 - 취소된 훑기는 남은 디렉토리를 읽지 않는다.
	reads, calls = 0, 0
	err = v.Walk(ctx, 100, func([]string) error { calls++; return nil })
	if !errors.Is(err, context.Canceled) || calls != 0 || reads > 2 {
		t.Fatalf("취소된 훑기 = %v (묶음 %d 번 · 디렉토리 읽기 %d 번)", err, calls, reads)
	}
	// 한 디렉토리 안에서도 묶음을 넘기기 전마다 취소를 본다.
	dense, ddir := openTest(t)
	leaf := filepath.Join(ddir, "sha256", "ab", "cd")
	if err := os.MkdirAll(leaf, 0o700); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 5; i++ {
		if err := writeFile(filepath.Join(leaf, fmt.Sprintf("abcd%060x", i)), []byte("x")); err != nil {
			t.Fatal(err)
		}
	}
	dctx, dcancel := context.WithCancel(context.Background())
	calls = 0
	err = dense.Walk(dctx, 2, func([]string) error { calls++; dcancel(); return nil })
	if !errors.Is(err, context.Canceled) || calls != 1 {
		t.Fatalf("한 디렉토리 안 묶음 사이 취소 = %v (묶음 %d 번)", err, calls)
	}
}

// 잠금 호출의 실제 오류(ENOLCK · ENOTSUP · EIO)는 「남이 쥐었다」가 아니다 - 처방이 「서버 하나를 멈춘다」로 엉뚱해진다.
func TestOpenVolumeLockErrorIsIO(t *testing.T) {
	tryLock = func(*os.File) (bool, error) { return false, errors.New("꾸민 잠금 오류") }
	t.Cleanup(func() { tryLock = filelockTryLock })
	if _, err := OpenVolume(t.TempDir(), "ledger-a", noRows); codeOf(err) != CodeIO {
		t.Fatalf("잠금 오류 = %v, want %s", err, CodeIO)
	}
}

func TestOpenVolumeMarker(t *testing.T) {
	t.Run("빈 자리는 이 원장 것으로 적는다", func(t *testing.T) {
		dir := t.TempDir()
		v, err := OpenVolume(dir, "ledger-a", noRows)
		if err != nil {
			t.Fatal(err)
		}
		v.Close()
		b, _ := os.ReadFile(filepath.Join(dir, ledgermark.File))
		if strings.TrimSpace(string(b)) != "ledger-a" {
			t.Fatalf("표지 = %q", b)
		}
		v, err = OpenVolume(dir, "ledger-a", noRows)
		if err != nil {
			t.Fatalf("같은 원장의 두 번째 열기: %v", err)
		}
		v.Close()
	})
	t.Run("다른 원장의 표지는 안 연다 · 안 고친다", func(t *testing.T) {
		dir := t.TempDir()
		v, _ := OpenVolume(dir, "ledger-a", noRows)
		v.Close()
		if _, err := OpenVolume(dir, "ledger-b", noRows); codeOf(err) != CodeMismatch {
			t.Fatalf("err = %v, want %s", err, CodeMismatch)
		}
		b, _ := os.ReadFile(filepath.Join(dir, ledgermark.File))
		if strings.TrimSpace(string(b)) != "ledger-a" {
			t.Fatalf("표지를 자동으로 바꿨다: %q", b)
		}
	})
	t.Run("표지 없이 비어 있지 않으면 안 연다", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.MkdirAll(filepath.Join(dir, "sha256", "ab"), 0o700); err != nil {
			t.Fatal(err)
		}
		if _, err := OpenVolume(dir, "ledger-a", noRows); codeOf(err) != CodeUnmarked || !strings.Contains(err.Error(), "이 원장은 ledger-a") {
			t.Fatalf("err = %v, want %s(고칠 때 적을 원장 식별을 싣는다)", err, CodeUnmarked)
		}
		if _, err := os.Stat(filepath.Join(dir, ledgermark.File)); err == nil {
			t.Fatal("남의 자리에 표지를 적었다")
		}
	})
	t.Run("원장에 행이 있는데 자리가 비면 안 연다", func(t *testing.T) {
		dir := t.TempDir()
		_, err := OpenVolume(dir, "ledger-a", func() (bool, error) { return true, nil })
		if codeOf(err) != CodeEmpty || !strings.Contains(err.Error(), "이 원장은 ledger-a") {
			t.Fatalf("err = %v, want %s(고칠 때 적을 원장 식별을 싣는다)", err, CodeEmpty)
		}
		if _, err := os.Stat(filepath.Join(dir, ledgermark.File)); err == nil {
			t.Fatal("볼륨이 안 붙은 자리를 이 원장 것으로 적었다")
		}
	})
	t.Run("행 수를 못 세면 안 연다", func(t *testing.T) {
		_, err := OpenVolume(t.TempDir(), "ledger-a", func() (bool, error) { return false, errors.New("db down") })
		if codeOf(err) != CodeIO {
			t.Fatalf("err = %v, want %s", err, CodeIO)
		}
	})
	t.Run("빈 원장 식별", func(t *testing.T) {
		if _, err := OpenVolume(t.TempDir(), " ", noRows); codeOf(err) != CodeIO {
			t.Fatalf("err = %v", err)
		}
	})
}

func TestOpenVolumeLockIsExclusive(t *testing.T) {
	dir := t.TempDir()
	v, err := OpenVolume(dir, "ledger-a", noRows)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := OpenVolume(dir, "ledger-a", noRows); codeOf(err) != CodeLocked {
		t.Fatalf("둘째 열기 = %v, want %s", err, CodeLocked)
	}
	link := filepath.Join(t.TempDir(), "via-link")
	if err := os.Symlink(dir, link); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenVolume(link, "ledger-a", noRows); codeOf(err) != CodeLocked {
		t.Fatalf("심볼릭 링크로 같은 자리 = %v, want %s", err, CodeLocked)
	}
	v.Close()
	v2, err := OpenVolume(link, "ledger-a", noRows)
	if err != nil {
		t.Fatalf("잠금을 푼 뒤: %v", err)
	}
	v2.Close()
}

func TestSweepTmpByAge(t *testing.T) {
	v, dir := openTest(t)
	tmp := filepath.Join(dir, "tmp")
	old, young := filepath.Join(tmp, "up-old"), filepath.Join(tmp, "up-young")
	for _, p := range []string{old, young, filepath.Join(tmp, "other")} {
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now()
	if err := os.Chtimes(old, now.Add(-3*time.Hour), now.Add(-3*time.Hour)); err != nil {
		t.Fatal(err)
	}
	n, err := v.SweepTmp(now, 2*time.Hour)
	if err != nil || n != 1 {
		t.Fatalf("SweepTmp = %d, %v; want 1", n, err)
	}
	if _, err := os.Stat(old); err == nil {
		t.Fatal("오래된 tmp 가 남았다")
	}
	if _, err := os.Stat(young); err != nil {
		t.Fatal("도는 올리기의 tmp 를 지웠다")
	}
}

func TestQuarantineRestoreDrop(t *testing.T) {
	v, dir := openTest(t)
	body := []byte("bytes without a row")
	sha := shaOf(body)
	if err := v.Put(context.Background(), sha, bytes.NewReader(body), int64(len(body))); err != nil {
		t.Fatal(err)
	}
	at := time.Unix(1_700_000_000, 0)
	if err := v.Quarantine(sha, at); err != nil {
		t.Fatal(err)
	}
	if _, err := v.Stat(sha); !errors.Is(err, ErrNotFound) {
		t.Fatal("격리 뒤에도 제자리에 있다")
	}
	os, err := v.Orphans()
	if err != nil || len(os) != 1 || os[0].SHA != sha || !os[0].Since.Equal(at) {
		t.Fatalf("Orphans = %+v, %v", os, err)
	}
	ok, err := v.RestoreOrphan(os[0])
	if err != nil || !ok {
		t.Fatalf("RestoreOrphan = %v, %v", ok, err)
	}
	if _, err := v.Stat(sha); err != nil {
		t.Fatal("되돌린 바이트가 제자리에 없다")
	}
	if n := dirCount(t, filepath.Join(dir, "orphan")); n != 0 {
		t.Fatalf("격리본 %d 개가 남았다", n)
	}
	var list []string
	if err := v.Walk(context.Background(), 10, func(b []string) error { list = append(list, b...); return nil }); err != nil ||
		len(list) != 1 || list[0] != sha {
		t.Fatalf("Walk = %v, %v", list, err)
	}
}

// 제자리 파일이 있어도 해시가 맞을 때만 격리본을 버린다 - 부분 복원으로 깨진 제자리는 검증된 격리본으로 바꾼다(정상본을 잃지 않는다).
func TestRestoreOrphanReplacesCorruptInPlace(t *testing.T) {
	v, dir := openTest(t)
	body := []byte("the good bytes")
	sha := shaOf(body)
	if err := v.Put(context.Background(), sha, bytes.NewReader(body), int64(len(body))); err != nil {
		t.Fatal(err)
	}
	if err := v.Quarantine(sha, time.Unix(100, 0)); err != nil {
		t.Fatal(err)
	}
	if err := writeFile(v.path(sha), []byte("partial")); err != nil {
		t.Fatal(err)
	}
	orph, _ := v.Orphans()
	if ok, err := v.RestoreOrphan(orph[0]); err != nil || !ok {
		t.Fatalf("깨진 제자리에서 RestoreOrphan = %v, %v; want 되돌림", ok, err)
	}
	if got, _ := os.ReadFile(v.path(sha)); !bytes.Equal(got, body) {
		t.Fatalf("깨진 제자리를 남기고 정상 격리본을 버렸다: %q", got)
	}
	if n := dirCount(t, filepath.Join(dir, "orphan")); n != 0 {
		t.Fatalf("격리본 %d 개가 남았다", n)
	}
	// 제자리가 맞으면 격리본만 버린다.
	if err := writeFile(filepath.Join(dir, "orphan", sha+"-200"), body); err != nil {
		t.Fatal(err)
	}
	orph, _ = v.Orphans()
	if ok, err := v.RestoreOrphan(orph[0]); err != nil || ok {
		t.Fatalf("맞는 제자리에서 RestoreOrphan = %v, %v; want 격리본만 버림", ok, err)
	}
	if n := dirCount(t, filepath.Join(dir, "orphan")); n != 0 {
		t.Fatal("맞는 제자리인데 격리본이 남았다")
	}
}

func TestRestoreOrphanDropsCorruptCopy(t *testing.T) {
	v, dir := openTest(t)
	sha := shaOf([]byte("the bytes the name promises"))
	if err := writeFile(filepath.Join(dir, "orphan", sha+"-5"), []byte("other bytes")); err != nil {
		t.Fatal(err)
	}
	orph, _ := v.Orphans()
	ok, err := v.RestoreOrphan(orph[0])
	if err != nil || ok {
		t.Fatalf("RestoreOrphan = %v, %v; want 안 되돌림", ok, err)
	}
	if _, err := v.Stat(sha); !errors.Is(err, ErrNotFound) {
		t.Fatal("해시가 틀린 격리본을 제자리로 되돌렸다")
	}
	if n := dirCount(t, filepath.Join(dir, "orphan")); n != 0 {
		t.Fatal("틀린 격리본이 남았다")
	}
}

func TestOrphansSkipsForeignNames(t *testing.T) {
	v, dir := openTest(t)
	for _, n := range []string{"notasha-1", strings.Repeat("a", 64) + "-x", "README"} {
		if err := writeFile(filepath.Join(dir, "orphan", n), []byte("x")); err != nil {
			t.Fatal(err)
		}
	}
	got, err := v.Orphans()
	if err != nil || len(got) != 0 {
		t.Fatalf("Orphans = %+v, %v", got, err)
	}
}

func TestDeleteAndOpenMissing(t *testing.T) {
	v, _ := openTest(t)
	body := []byte("short lived")
	sha := shaOf(body)
	if err := v.Put(context.Background(), sha, bytes.NewReader(body), int64(len(body))); err != nil {
		t.Fatal(err)
	}
	if err := v.Delete(sha); err != nil {
		t.Fatal(err)
	}
	if err := v.Delete(sha); err != nil {
		t.Fatalf("없는 것 지우기: %v", err)
	}
	if _, _, err := v.Open(sha); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Open = %v", err)
	}
}

func writeFile(p string, b []byte) error { return os.WriteFile(p, b, 0o600) }

// filelockTryLock 은 tryLock 의 운영 값이다(시험이 바꾼 뒤 되돌린다).
var filelockTryLock = tryLock
