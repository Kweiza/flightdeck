package blob

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// putRaw 는 올리기 판정 없이 바이트를 제자리에 둔다(판정이 생기기 전에 저장된 바이트 흉내 - Put 은 머리를 안 잰다).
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

func exists(p string) bool { _, err := os.Stat(p); return err == nil }

// TestScanSecretsHoldsOnlySecretHeadsOnce 는 제자리 · 격리본의 비밀 꼴 머리만 held/ 로 옮기고(보통 바이트 · 머리 밖에서 시작한 표지는 그대로),
// 표지를 적어 같은 판에서는 다시 훑지 않으며, 판이 다르면 다시 훑는 것을 잰다.
func TestScanSecretsHoldsOnlySecretHeadsOnce(t *testing.T) {
	v, dir := openTest(t)
	secret := putRaw(t, v, keyBody(5000))
	small := putRaw(t, v, []byte("-----BEGIN PRIVATE KEY-----\n")) // 머리 폭보다 작은 파일
	plain := putRaw(t, v, bytes.Repeat([]byte("p"), 5000))
	late := putRaw(t, v, append(bytes.Repeat([]byte("a"), HeadLen), "-----BEGIN PRIVATE KEY-----"...))
	orphan := putRaw(t, v, keyBody(700))
	if err := v.Quarantine(orphan, time.Unix(100, 0)); err != nil {
		t.Fatal(err)
	}
	r, err := v.ScanSecrets(context.Background())
	if err != nil || r != (SecretScan{Scanned: 5, Held: 3}) {
		t.Fatalf("ScanSecrets = %+v, %v", r, err)
	}
	for _, sha := range []string{secret, small, orphan} {
		if _, err := v.Stat(sha); !errors.Is(err, ErrNotFound) || !v.Held(sha) {
			t.Errorf("비밀 꼴 %s 가 제자리에 남았거나 held 에 없다(%v)", sha[:8], err)
		}
		if f, _, err := v.Open(sha); err == nil {
			_ = f.Close()
			t.Errorf("비밀 꼴 %s 가 열린다", sha[:8])
		}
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
	// 같은 판이면 다시 훑지 않는다 - 표지 뒤 제자리에 놓인 비밀 꼴(이 길로는 올 수 없다)도 그대로다.
	again := putRaw(t, v, keyBody(900))
	if r, err := v.ScanSecrets(context.Background()); err != nil || r != (SecretScan{Skipped: true}) {
		t.Fatalf("두 번째 ScanSecrets = %+v, %v", r, err)
	}
	if _, err := v.Stat(again); err != nil {
		t.Fatal("표지가 있는데 다시 훑었다")
	}
	// 판이 다르면 다시 훑는다.
	if err := os.WriteFile(filepath.Join(dir, secretScanMark), []byte("0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if r, err := v.ScanSecrets(context.Background()); err != nil || r != (SecretScan{Scanned: 3, Held: 1}) || !v.Held(again) {
		t.Fatalf("판이 바뀐 ScanSecrets = %+v, %v", r, err)
	}
	if ents, _ := os.ReadDir(dir); len(ents) != 0 {
		for _, e := range ents {
			if strings.HasPrefix(e.Name(), "."+secretScanMark) {
				t.Errorf("표지 임시 파일이 남았다: %s", e.Name())
			}
		}
	}
}

// TestScanSecretsFailureAndCancelLeaveNoMark 는 바이트 하나를 못 읽으면 나머지는 훑고 표지를 안 적으며(다음에 다시), 취소되면 오류로
// 돌아오고 표지를 안 적는 것을 잰다.
func TestScanSecretsFailureAndCancelLeaveNoMark(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root 는 권한 0 파일도 읽는다")
	}
	v, dir := openTest(t)
	secret := putRaw(t, v, keyBody(3000))
	bad := putRaw(t, v, bytes.Repeat([]byte("b"), 3000))
	if err := os.Chmod(v.path(bad), 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(v.path(bad), 0o600) })
	r, err := v.ScanSecrets(context.Background())
	if err != nil || r != (SecretScan{Scanned: 1, Held: 1, Failed: 1}) || !v.Held(secret) {
		t.Fatalf("한 바이트 실패 ScanSecrets = %+v, %v", r, err)
	}
	if exists(filepath.Join(dir, secretScanMark)) {
		t.Fatal("실패가 있는데 표지를 적었다")
	}
	_ = os.Chmod(v.path(bad), 0o600)
	putRaw(t, v, keyBody(4000))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := v.ScanSecrets(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("취소된 ScanSecrets = %v", err)
	}
	if exists(filepath.Join(dir, secretScanMark)) {
		t.Fatal("취소됐는데 표지를 적었다")
	}
	if r, err := v.ScanSecrets(context.Background()); err != nil || r != (SecretScan{Scanned: 2, Held: 1}) {
		t.Fatalf("취소 뒤 ScanSecrets = %+v, %v", r, err)
	}
	if !exists(filepath.Join(dir, secretScanMark)) {
		t.Fatal("다 훑었는데 표지가 없다")
	}
}
