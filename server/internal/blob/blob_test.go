package blob

import (
	"strings"
	"testing"
)

func TestValidSHAOnlyLowerHex64(t *testing.T) {
	good := strings.Repeat("ab", 32)
	for _, c := range []struct {
		s    string
		want bool
	}{
		{good, true},
		{strings.ToUpper(good), false},
		{good[:63], false},
		{good + "a", false},
		{"../" + good[3:], false},
		{strings.Repeat("g", 64), false},
		{"", false},
	} {
		if got := ValidSHA(c.s); got != c.want {
			t.Errorf("ValidSHA(%q) = %v, want %v", c.s, got, c.want)
		}
	}
}

func TestParseSizeUnits(t *testing.T) {
	for _, c := range []struct {
		in   string
		want int64
	}{
		{"1048576", 1 << 20},
		{"20MiB", 20 << 20},
		{"20M", 20 << 20},
		{"20mb", 20 << 20},
		{"1.5G", 3 << 29},
		{"2T", 2 << 40},
		{"0", 0},
		{" 4 KiB ", 4 << 10},
	} {
		got, err := ParseSize(c.in)
		if err != nil || got != c.want {
			t.Errorf("ParseSize(%q) = %d, %v; want %d", c.in, got, err, c.want)
		}
	}
	// NaN · Inf · 16진 · 지수 꼴은 ParseFloat 가 받지만 크기가 아니다 - NaN 은 범위 비교를 모두 지나 정수 변환이 플랫폼마다 다르다.
	for _, bad := range []string{"", "-1", "+3", "abc", "12X", "M", "99999999999T", "nan", "NaN", "NaNG", "inf", "+Inf", "Infinity",
		"0x10", "1e3", "1.", ".5", "1_000"} {
		if _, err := ParseSize(bad); err == nil {
			t.Errorf("ParseSize(%q) 가 오류를 안 냈다", bad)
		}
	}
}

func TestParseLimitsDefaultsZeroAndRefusals(t *testing.T) {
	env := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }
	l, err := ParseLimits(env(nil))
	if err != nil || l != DefaultLimits {
		t.Fatalf("빈 환경 = %+v, %v; want 기본값", l, err)
	}
	if DefaultLimits != (Limits{Image: 20 * MiB, Video: 200 * MiB, File: 10 * MiB, Total: 20 * GiB}) {
		t.Fatalf("기본 상한이 스펙 값(그림 20 MiB · 영상 200 MiB · 파일 10 MiB · 전체 20 GiB)과 다르다: %+v", DefaultLimits)
	}
	l, err = ParseLimits(env(map[string]string{EnvQuota: "0", EnvImageMax: "1M"}))
	if err != nil || l.Total != 0 || l.Image != MiB || l.Video != DefaultLimits.Video {
		t.Fatalf("용량 0 · 그림 1M = %+v, %v", l, err)
	}
	for _, k := range []string{EnvImageMax, EnvVideoMax, EnvFileMax} {
		if _, err := ParseLimits(env(map[string]string{k: "0"})); err == nil {
			t.Errorf("%s=0 이 통과했다 - 종류 상한은 1 바이트 이상이다", k)
		}
	}
	if _, err := ParseLimits(env(map[string]string{EnvQuota: "lots"})); err == nil || !strings.Contains(err.Error(), EnvQuota) {
		t.Errorf("못 읽는 용량이 기본값으로 떨어졌다: %v", err)
	}
}

func TestLimitsForAndMax(t *testing.T) {
	l := Limits{Image: 3, Video: 9, File: 5}
	if l.For(ClassImage) != 3 || l.For(ClassVideo) != 9 || l.For(ClassFile) != 5 || l.For("other") != 5 {
		t.Fatalf("For 가 종류를 잘못 골랐다: %+v", l)
	}
	if l.Max() != 9 {
		t.Fatalf("Max = %d, want 9", l.Max())
	}
}

func TestLimitsHeaderRoundTrip(t *testing.T) {
	for _, l := range []Limits{DefaultLimits, {Image: 1, Video: 2, File: 3}, {Image: 5 * GiB, Video: 1 << 40, File: 7}} {
		got, ok := ParseLimitsHeader(FormatLimits(l))
		if !ok || got.Image != l.Image || got.Video != l.Video || got.File != l.File {
			t.Fatalf("왕복이 깨졌다: %+v → %q → %+v", l, FormatLimits(l), got)
		}
	}
	for _, bad := range []string{"", "image=1; video=2", "image=0; video=2; file=3", "image=x; video=2; file=3", "image=1;video=2;file=-3"} {
		if _, ok := ParseLimitsHeader(bad); ok {
			t.Fatalf("%q 를 받았다", bad)
		}
	}
}
