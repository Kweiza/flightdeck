package blob

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/durable"
	"github.com/kweiza/flightdeck/internal/ledgermark"
)

// putRaw 는 올리기 판정 없이 바이트를 제자리에 둔다(판정이 생기기 전에 저장된 바이트 흉내 - Put 은 머리로 거절하지 않는다).
func putRaw(t *testing.T, v *Volume, body []byte) string {
	t.Helper()
	sha := shaOf(body)
	if err := v.Put(context.Background(), sha, bytes.NewReader(body), int64(len(body))); err != nil {
		t.Fatal(err)
	}
	return sha
}

func keyBody(n int) []byte {
	b := bytes.Repeat([]byte("k"), n)
	copy(b, "-----BEGIN OPENSSH PRIVATE KEY-----\n")
	return b
}

func exists(p string) bool {
	_, err := os.Lstat(p)
	return err == nil
}

// scanAll 은 실패를 모으며 훑는다.
func scanAll(t *testing.T, v *Volume, ctx context.Context) (SecretScan, error, []string) {
	t.Helper()
	var fails []string
	r, err := v.ScanSecrets(ctx, func(sha string, kind FailKind) { fails = append(fails, sha+":"+string(kind)) })
	return r, err, fails
}

// gone 은 sha 가 열람(Open · Stat)에서 빠졌는가다.
func gone(v *Volume, sha string) bool {
	_, serr := v.Stat(sha)
	f, _, oerr := v.Open(sha)
	if oerr == nil {
		_ = f.Close()
	}
	return errors.Is(serr, ErrNotFound) && errors.Is(oerr, ErrNotFound)
}

func withHook[T any](t *testing.T, p *T, v T) {
	t.Helper()
	old := *p
	*p = v
	t.Cleanup(func() { *p = old })
}

// TestScanSecretsHoldsOnlySecretHeadsOnce 는 제자리 · 격리본의 비밀 꼴 머리만 held/ 로 옮기고(보통 바이트 · 머리 밖에서 시작한 표지는 그대로),
// 같은 sha 의 제자리 · 격리본을 하나로 세며 이미 있는 보관본을 덮지 않고, 표지를 적어 같은 판에서는 다시 훑지 않으며, 판이 다르거나 표지가
// 없으면(복원 · 표지 제외 백업) 다시 훑는 것을 잰다.
func TestScanSecretsHoldsOnlySecretHeadsOnce(t *testing.T) {
	v, _ := openTest(t)
	dir := v.Root()
	secret := putRaw(t, v, keyBody(5000))
	small := putRaw(t, v, []byte("-----BEGIN PRIVATE KEY-----\n")) // 머리 폭보다 작은 파일
	plain := putRaw(t, v, bytes.Repeat([]byte("p"), 5000))
	late := putRaw(t, v, append(bytes.Repeat([]byte("a"), HeadLen), "-----BEGIN PRIVATE KEY-----"...))
	orphan := putRaw(t, v, keyBody(700))
	if err := v.Quarantine(orphan, time.Unix(100, 0)); err != nil {
		t.Fatal(err)
	}
	// 같은 sha 의 격리본도 있다(제자리 + 격리본) - 보관본은 하나, 셈도 하나.
	// 내용이 다른(깨진) 사본이라, 보관본을 덮었으면 드러난다.
	if err := os.WriteFile(filepath.Join(dir, "orphan", secret+"-200"), keyBody(4999), 0o600); err != nil {
		t.Fatal(err)
	}
	// 표지를 쓰다 죽어 남은 임시 파일은 치운다.
	stale := filepath.Join(dir, ".SECRETSCAN.tmp-dead")
	if err := os.WriteFile(stale, []byte("1"), 0o600); err != nil {
		t.Fatal(err)
	}
	r, err, fails := scanAll(t, v, context.Background())
	if err != nil || r != (SecretScan{Scanned: 6, Held: 3}) || len(fails) != 0 {
		t.Fatalf("ScanSecrets = %+v, %v, %v", r, err, fails)
	}
	if exists(stale) {
		t.Error("표지 임시 파일이 남았다")
	}
	for _, sha := range []string{secret, small, orphan} {
		if !gone(v, sha) || !v.Held(sha) {
			t.Errorf("비밀 꼴 %s 가 열린다거나 held 에 없다", sha[:8])
		}
	}
	if b, _ := os.ReadFile(filepath.Join(dir, heldDir, secret)); !bytes.Equal(b, keyBody(5000)) {
		t.Error("이미 있던 보관본을 덮었다")
	}
	if o, _ := v.Orphans(); len(o) != 0 {
		t.Errorf("비밀 꼴 격리본이 orphan 에 남았다: %+v", o)
	}
	for _, sha := range []string{plain, late} {
		if _, err := v.Stat(sha); err != nil || v.Held(sha) {
			t.Errorf("보통 바이트 %s 가 옮겨졌다(%v)", sha[:8], err)
		}
	}
	if b, err := os.ReadFile(filepath.Join(dir, secretScanMark)); err != nil || strings.TrimSpace(string(b)) != SecretScanRev {
		t.Fatalf("표지 = %q, %v", b, err)
	}
	// 같은 판이면 다시 훑지 않는다.
	if r, err, _ := scanAll(t, v, context.Background()); err != nil || r != (SecretScan{Skipped: true}) {
		t.Fatalf("두 번째 ScanSecrets = %+v, %v", r, err)
	}
	// 판이 다르면 · 표지가 없으면(백업에서 표지를 빼고 되살렸다) 다시 훑는다 - 되살린 옛 키 파일을 다시 뺀다.
	n := 0
	for name, mark := range map[string]func() error{
		"판이 다름": func() error { return os.WriteFile(filepath.Join(dir, secretScanMark), []byte("0\n"), 0o600) },
		"표지 없음": func() error { return os.Remove(filepath.Join(dir, secretScanMark)) },
		"표지가 큼": func() error {
			return os.WriteFile(filepath.Join(dir, secretScanMark), []byte(SecretScanRev+strings.Repeat(" ", scanMarkMax)), 0o600)
		},
		"표지가 링크": func() error {
			_ = os.Remove(filepath.Join(dir, secretScanMark))
			good := filepath.Join(t.TempDir(), "mark")
			if err := os.WriteFile(good, []byte(SecretScanRev+"\n"), 0o600); err != nil {
				return err
			}
			return os.Symlink(good, filepath.Join(dir, secretScanMark))
		},
	} {
		n++
		restored := putRaw(t, v, keyBody(900+n))
		if err := mark(); err != nil {
			t.Fatal(err)
		}
		if r, err, _ := scanAll(t, v, context.Background()); err != nil || r.Held != 1 || !gone(v, restored) {
			t.Fatalf("%s: ScanSecrets = %+v, %v", name, r, err)
		}
	}
}

// TestScanSecretsFailuresDenyAndLeaveNoMark 는 머리를 못 읽은 sha · 판정했는데 못 옮긴 sha 가 이번 기동 동안 Open · Stat · RestoreOrphan 에
// 없는 것이고 표지가 안 적히는 것, 다시 올리기(Put)가 비밀 꼴이 아닌 바이트로만 거부를 푸는 것을 잰다(권한 대신 끼움 - root 에서도 돈다).
func TestScanSecretsFailuresDenyAndLeaveNoMark(t *testing.T) {
	v, _ := openTest(t)
	dir := v.Root()
	unread := putRaw(t, v, bytes.Repeat([]byte("u"), 3000))
	stuck := putRaw(t, v, keyBody(3000))
	stuckOrphan := putRaw(t, v, keyBody(3100))
	if err := v.Quarantine(stuckOrphan, time.Unix(100, 0)); err != nil {
		t.Fatal(err)
	}
	withHook(t, &scanHead, func(p string) (bool, error) {
		if filepath.Base(p) == unread {
			return false, &fs.PathError{Op: "open", Path: p, Err: fs.ErrPermission}
		}
		return headIsSecret(p)
	})
	withHook(t, &rename, func(src, dst string) error {
		if filepath.Dir(dst) == filepath.Join(dir, heldDir) {
			return &os.LinkError{Op: "rename", Old: src, New: dst, Err: syscall.EACCES}
		}
		return os.Rename(src, dst)
	})
	r, err, fails := scanAll(t, v, context.Background())
	if err != nil || r.Held != 0 || r.Failed != 3 || r.Scanned != 2 {
		t.Fatalf("ScanSecrets = %+v, %v", r, err)
	}
	want := map[string]bool{unread + ":" + string(FailPerm): true, stuck + ":" + string(FailMove): true, stuckOrphan + ":" + string(FailMove): true}
	for _, f := range fails {
		if !want[f] {
			t.Errorf("모르는 실패 %s", f)
		}
	}
	if exists(filepath.Join(dir, secretScanMark)) {
		t.Fatal("실패가 있는데 표지를 적었다")
	}
	for _, sha := range []string{unread, stuck} {
		if !gone(v, sha) || !v.Held(sha) {
			t.Errorf("%s 가 거부되지 않았다", sha[:8])
		}
	}
	// 격리본으로 남은 비밀 꼴은 행이 다시 생겨도 제자리로 안 돌아온다.
	orph, _ := v.Orphans()
	if len(orph) != 1 {
		t.Fatalf("격리본 %+v", orph)
	}
	if ok, err := v.RestoreOrphan(orph[0]); ok || err != nil || !gone(v, stuckOrphan) {
		t.Fatalf("거부된 격리본 RestoreOrphan = %v, %v", ok, err)
	}
	// 비밀 꼴을 다시 올려도(옛 클라이언트가 판정을 건너뛰고 Put 까지 왔다 해도) 거부는 그대로다.
	if err := v.Put(context.Background(), stuck, bytes.NewReader(keyBody(3000)), 3000); err != nil || !gone(v, stuck) {
		t.Fatalf("비밀 꼴 다시 올리기 뒤 %v · 열림", err)
	}
	// 머리를 못 읽었던 보통 바이트는 다시 올리면 열린다.
	if err := v.Put(context.Background(), unread, bytes.NewReader(bytes.Repeat([]byte("u"), 3000)), 3000); err != nil || gone(v, unread) {
		t.Fatalf("보통 바이트 다시 올리기 뒤 %v · 안 열림", err)
	}
}

// TestScanSecretsCancelMidway 는 훑는 도중의 취소가 그때까지 뺀 수를 남기고, 남은 파일은 안 건드리며, 표지를 안 적는 것을 잰다.
func TestScanSecretsCancelMidway(t *testing.T) {
	v, _ := openTest(t)
	dir := v.Root()
	for i := range 4 {
		putRaw(t, v, keyBody(2000+i))
	}
	ctx, cancel := context.WithCancel(context.Background())
	n := 0
	withHook(t, &scanSeam, func(string) {
		if n++; n == 3 {
			cancel()
		}
	})
	r, err, _ := scanAll(t, v, ctx)
	if !errors.Is(err, context.Canceled) || r.Held != 2 {
		t.Fatalf("도중 취소 = %+v, %v (2개 뺀 뒤 취소)", r, err)
	}
	if exists(filepath.Join(dir, secretScanMark)) {
		t.Fatal("취소됐는데 표지를 적었다")
	}
	withHook(t, &scanSeam, nil)
	if r, err, _ := scanAll(t, v, context.Background()); err != nil || r.Held != 2 || !exists(filepath.Join(dir, secretScanMark)) {
		t.Fatalf("취소 뒤 다시 = %+v, %v", r, err)
	}
}

// TestScanSecretsSyncAndMarkFailures 는 옮긴 뒤 디렉토리 fsync 가 실패하면 표지를 안 적고 다음 회차가 표지 전에 디렉토리를 다시 굳히는 것,
// 표지 쓰기만 실패하면 훑기는 성공(MarkErr - 경로 없음)이고 다음에 다시 훑는 것, 디렉토리를 못 읽으면 경로 없는 ScanError 인 것을 잰다.
func TestScanSecretsSyncAndMarkFailures(t *testing.T) {
	v, _ := openTest(t)
	dir := v.Root()
	key := putRaw(t, v, keyBody(3000))
	held := filepath.Join(dir, heldDir)
	var synced []string
	failHeld := true
	withHook(t, &syncDir, func(p string) error {
		synced = append(synced, p)
		if p == held && failHeld {
			return errors.New("꾸민 fsync 실패")
		}
		return durable.SyncDir(p)
	})
	r, err, fails := scanAll(t, v, context.Background())
	if err != nil || r.Held != 1 || r.Failed == 0 || !gone(v, key) || exists(filepath.Join(dir, secretScanMark)) {
		t.Fatalf("fsync 실패 = %+v, %v, %v", r, err, fails)
	}
	if fails[0] != key+":"+string(FailSync) {
		t.Fatalf("실패 종류 %v", fails)
	}
	failHeld, synced = false, nil
	if r, err, _ := scanAll(t, v, context.Background()); err != nil || r.Failed != 0 || !exists(filepath.Join(dir, secretScanMark)) {
		t.Fatalf("다음 회차 = %+v, %v", r, err)
	}
	for _, d := range []string{held, filepath.Join(dir, "orphan"), filepath.Join(dir, "sha256"), filepath.Join(dir, "sha256", key[:2], key[2:4])} {
		if !slicesContains(synced, d) {
			t.Errorf("표지 전에 %s 를 다시 굳히지 않았다", strings.TrimPrefix(d, dir))
		}
	}

	// 표지 쓰기만 실패: 오류가 아니고 MarkErr(경로 없음), 표지 없음 - 다음에 다시 훑는다.
	if err := os.Remove(filepath.Join(dir, secretScanMark)); err != nil {
		t.Fatal(err)
	}
	withHook(t, &replaceFile, func(p string, _ []byte) error {
		return &fs.PathError{Op: "open", Path: p, Err: syscall.ENOSPC}
	})
	r, err, _ = scanAll(t, v, context.Background())
	if err != nil || r.MarkErr == nil || strings.Contains(r.MarkErr.Error(), dir) || exists(filepath.Join(dir, secretScanMark)) {
		t.Fatalf("표지 실패 = %+v, %v", r, err)
	}

	// 디렉토리를 못 읽으면 단계만 남긴 ScanError.
	withHook(t, &readDir, func(p string) ([]os.DirEntry, error) {
		return nil, &fs.PathError{Op: "open", Path: p, Err: syscall.EIO}
	})
	_, err, _ = scanAll(t, v, context.Background())
	var se *ScanError
	if !errors.As(err, &se) || se.Stage != "sha256 읽기" || strings.Contains(err.Error(), dir) {
		t.Fatalf("디렉토리 실패 = %v", err)
	}
}

func slicesContains(s []string, x string) bool {
	for _, e := range s {
		if e == x {
			return true
		}
	}
	return false
}

// TestScanSecretsHardLinkedHeld 는 제자리와 held/<sha> 가 같은 inode(하드 링크)일 때 원래 이름이 남지 않는 것, moveSynced 가 같은 inode 의
// rename(두 이름이 다 남는 성공)을 「옮겼다」로 보지 않고 원래 이름을 지우는 것을 잰다.
func TestScanSecretsHardLinkedHeld(t *testing.T) {
	v, _ := openTest(t)
	dir := v.Root()
	key := putRaw(t, v, keyBody(3000))
	if err := os.Link(v.path(key), filepath.Join(dir, heldDir, key)); err != nil {
		t.Skipf("하드 링크를 못 만든다: %v", err)
	}
	if r, err, _ := scanAll(t, v, context.Background()); err != nil || r.Held != 1 || exists(v.path(key)) || !v.Held(key) {
		t.Fatalf("하드 링크 훑기 = %+v, %v · 제자리 %v", r, err, exists(v.path(key)))
	}
	a := filepath.Join(dir, "tmp", "a")
	b := filepath.Join(dir, "tmp", "b")
	if err := os.WriteFile(a, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(a, b); err != nil {
		t.Fatal(err)
	}
	if err := moveSynced(a, b); err != nil || exists(a) || !exists(b) {
		t.Fatalf("같은 inode moveSynced = %v · a %v · b %v", err, exists(a), exists(b))
	}
}

// TestLinksAreNeitherServedNorScanned 는 볼륨 아래 링크(파일 · 중간 디렉토리)를 열람도 훑기도 따라가지 않는 것, held/ 가 링크면 볼륨을
// 안 여는 것, 정규형이 아닌 철자(대문자 hex)의 파일도 훑기가 같은 기준으로 재는 것을 잰다.
func TestLinksAreNeitherServedNorScanned(t *testing.T) {
	v, _ := openTest(t)
	dir := v.Root()
	outside := t.TempDir()
	key := keyBody(3000)
	sha := shaOf(key)
	// 링크 파일
	target := filepath.Join(outside, "key")
	if err := os.WriteFile(target, key, 0o600); err != nil {
		t.Fatal(err)
	}
	leaf := filepath.Join(dir, "sha256", sha[:2], sha[2:4])
	if err := os.MkdirAll(leaf, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(leaf, sha)); err != nil {
		t.Fatal(err)
	}
	if !gone(v, sha) {
		t.Error("링크 파일을 열람이 따라갔다")
	}
	// 링크 중간 디렉토리
	key2 := keyBody(3001)
	sha2 := shaOf(key2)
	real2 := filepath.Join(outside, "cd")
	if err := os.MkdirAll(real2, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(real2, sha2), key2, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "sha256", sha2[:2]), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(real2, filepath.Join(dir, "sha256", sha2[:2], sha2[2:4])); err != nil {
		t.Fatal(err)
	}
	if !gone(v, sha2) {
		t.Error("링크 디렉토리를 열람이 따라갔다")
	}
	// 정규형이 아닌 철자
	key3 := keyBody(3002)
	sha3 := shaOf(key3)
	up := strings.ToUpper(sha3)
	if err := os.MkdirAll(filepath.Join(dir, "sha256", up[:2], up[2:4]), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "sha256", up[:2], up[2:4], up), key3, 0o600); err != nil {
		t.Fatal(err)
	}
	r, err, _ := scanAll(t, v, context.Background())
	if err != nil || r.Scanned != 1 || r.Held != 1 || !v.Held(sha3) || !gone(v, sha3) {
		t.Fatalf("훑기 = %+v, %v", r, err)
	}
	if !exists(target) || !exists(filepath.Join(real2, sha2)) {
		t.Error("볼륨 밖 파일을 옮겼다")
	}
	v.Close()
	// held/ 가 링크면 볼륨을 안 연다.
	d2 := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(d2, heldDir)); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenVolume(d2, "ledger-b", noRows); codeOf(err) != CodeUnmarked && codeOf(err) != CodeIO {
		t.Fatalf("held 링크 볼륨 = %v", err)
	}
	if err := ledgermark.Create(d2, "ledger-b"); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenVolume(d2, "ledger-b", noRows); codeOf(err) != CodeIO {
		t.Fatalf("held 링크 볼륨(표지 있음) = %v", err)
	}
}

// TestQuarantineReportsSyncNotFound 는 격리가 「이미 없다」(rename 의 없음)만 삼키고, 옮긴 뒤 디렉토리 fsync 의 없음 오류는 그대로 내는 것을
// 잰다(moveSynced 로 합치며 의미가 넓어지지 않게).
func TestQuarantineReportsSyncNotFound(t *testing.T) {
	v, _ := openTest(t)
	sha := putRaw(t, v, []byte("q"))
	if err := v.Quarantine(shaOf([]byte("없는 것")), time.Unix(1, 0)); err != nil {
		t.Fatalf("없는 바이트 격리 = %v", err)
	}
	withHook(t, &syncDir, func(p string) error { return &fs.PathError{Op: "fsync", Path: p, Err: fs.ErrNotExist} })
	if err := v.Quarantine(sha, time.Unix(1, 0)); err == nil {
		t.Fatal("fsync 의 없음 오류를 삼켰다")
	}
}
