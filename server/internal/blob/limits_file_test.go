package blob

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestLimitsFileRoundTrip 은 FormatLimitsFile · ParseLimitsFile 이 한 쌍인지 잰다.
func TestLimitsFileRoundTrip(t *testing.T) {
	for _, l := range []Limits{DefaultLimits, {Image: 1, Video: 2, File: 3, Total: 0}} {
		got, err := ParseLimitsFile(FormatLimitsFile(l))
		if err != nil || got != l {
			t.Fatalf("%+v 왕복이 %+v %v 다", l, got, err)
		}
	}
}

// TestParseLimitsFileRefusesPartialOrBad 는 빠진 열쇠 · 모르는 열쇠 · 두 번 · 정수 아님 · 범위 밖을 모두 거절하는지 잰다(반쯤 읽은 값을
// 쓰지 않는다).
func TestParseLimitsFileRefusesPartialOrBad(t *testing.T) {
	for name, body := range map[string]string{
		"빠짐":    "total=1\nimage=1\nvideo=1\n",
		"모름":    "total=1\nimage=1\nvideo=1\nfile=1\nextra=1\n",
		"두 번":   "total=1\nimage=1\nvideo=1\nfile=1\nfile=2\n",
		"정수 아님": "total=1G\nimage=1\nvideo=1\nfile=1\n",
		"종류 0":  "total=1\nimage=0\nvideo=1\nfile=1\n",
		"음수":    "total=-1\nimage=1\nvideo=1\nfile=1\n",
		"꼴":     "total 1\n",
		"빈":     "",
	} {
		if l, err := ParseLimitsFile(body); err == nil {
			t.Errorf("%s: %q 를 %+v 로 받았다", name, body, l)
		}
	}
}

// TestVolumeLimitsFile 은 볼륨의 LIMITS 쓰기 · 읽기 · 지우기와, 없음(ok 거짓) · 링크 · 너무 큼(오류)을 잰다. 쓰다 남은 임시 파일은 읽기가
// 치운다.
func TestVolumeLimitsFile(t *testing.T) {
	root := t.TempDir()
	v, err := OpenVolume(root, "ledger-1", func() (bool, error) { return false, nil })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(v.Close)
	if _, ok, err := v.ReadLimits(); ok || err != nil {
		t.Fatalf("없는 LIMITS 를 읽은 결과가 ok=%v err=%v 다", ok, err)
	}
	want := Limits{Image: 5, Video: 6, File: 7, Total: 8}
	if err := v.WriteLimits(want); err != nil {
		t.Fatal(err)
	}
	if err := v.WriteLimits(Limits{}); err == nil {
		t.Fatal("범위 밖 상한을 썼다")
	}
	stale := filepath.Join(root, ".LIMITS.tmp-123")
	if err := os.WriteFile(stale, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, ok, err := v.ReadLimits(); !ok || err != nil || got != want {
		t.Fatalf("쓴 LIMITS 를 읽은 결과가 %+v ok=%v err=%v 다", got, ok, err)
	}
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Error("쓰다 남은 임시 파일을 안 치웠다")
	}
	if err := v.RemoveLimits(); err != nil {
		t.Fatal(err)
	}
	if err := v.RemoveLimits(); err != nil {
		t.Fatalf("없는 LIMITS 지우기가 %v 다", err)
	}
	if err := os.WriteFile(filepath.Join(root, "LIMITS"), []byte(strings.Repeat("x", limitsFileMax+1)), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := v.ReadLimits(); err == nil {
		t.Error("너무 큰 LIMITS 를 받았다")
	}
	_ = os.Remove(filepath.Join(root, "LIMITS"))
	target := filepath.Join(t.TempDir(), "elsewhere")
	if err := os.WriteFile(target, []byte(FormatLimitsFile(want)), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(root, "LIMITS")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := v.ReadLimits(); err == nil {
		t.Error("링크인 LIMITS 를 따라 읽었다")
	}
}
