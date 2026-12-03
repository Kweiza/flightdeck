package api

import (
	"testing"
	"time"
)

// 클라이언트 기한 머리는 10진 숫자(밀리초)만, 1 이상 상한 이하일 때만 읽는다 - 나머지는 없는 것과 같다(하위 기한 1초 규칙).
func TestParseClientTimeout(t *testing.T) {
	for _, c := range []struct {
		v    string
		want time.Duration
	}{
		{"500", 500 * time.Millisecond},
		{"1", time.Millisecond},
		{"3600000", time.Hour},
		{"0500", 500 * time.Millisecond},
		{"", 0},
		{"0", 0},
		{"3600001", 0},
		{"-500", 0},
		{"+500", 0},
		{" 500", 0},
		{"500ms", 0},
		{"5e2", 0},
		{"0x1f", 0},
		{"99999999999", 0},
		{"١٢٣", 0}, // 아라비아 숫자도 10진 숫자가 아니다
	} {
		got, ok := ParseClientTimeout(c.v)
		if ok != (c.want != 0) || got != c.want {
			t.Errorf("ParseClientTimeout(%q) = (%v, %v), 기대 %v", c.v, got, ok, c.want)
		}
	}
}
