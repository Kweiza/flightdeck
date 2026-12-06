package blob

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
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

func TestPutDropsQuarantinedCopy(t *testing.T) {
	v, dir := openTest(t)
	body := []byte("orphaned once")
	sha := shaOf(body)
	if err := os.WriteFile(filepath.Join(dir, "orphan", sha+"-100"), body, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := v.Put(context.Background(), sha, bytes.NewReader(body), int64(len(body))); err != nil {
		t.Fatal(err)
	}
	if n := dirCount(t, filepath.Join(dir, "orphan")); n != 0 {
		t.Fatalf("격리본 %d 개가 남았다", n)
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
		b, _ := os.ReadFile(filepath.Join(dir, LedgerFile))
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
		b, _ := os.ReadFile(filepath.Join(dir, LedgerFile))
		if strings.TrimSpace(string(b)) != "ledger-a" {
			t.Fatalf("표지를 자동으로 바꿨다: %q", b)
		}
	})
	t.Run("표지 없이 비어 있지 않으면 안 연다", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.MkdirAll(filepath.Join(dir, "sha256", "ab"), 0o700); err != nil {
			t.Fatal(err)
		}
		if _, err := OpenVolume(dir, "ledger-a", noRows); codeOf(err) != CodeUnmarked {
			t.Fatalf("err = %v, want %s", err, CodeUnmarked)
		}
		if _, err := os.Stat(filepath.Join(dir, LedgerFile)); err == nil {
			t.Fatal("남의 자리에 표지를 적었다")
		}
	})
	t.Run("원장에 행이 있는데 자리가 비면 안 연다", func(t *testing.T) {
		dir := t.TempDir()
		_, err := OpenVolume(dir, "ledger-a", func() (bool, error) { return true, nil })
		if codeOf(err) != CodeEmpty {
			t.Fatalf("err = %v, want %s", err, CodeEmpty)
		}
		if _, err := os.Stat(filepath.Join(dir, LedgerFile)); err == nil {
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
	list, err := v.List("", 10)
	if err != nil || len(list) != 1 || list[0] != sha {
		t.Fatalf("List = %v, %v", list, err)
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
