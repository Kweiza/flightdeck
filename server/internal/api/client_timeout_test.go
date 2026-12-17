package api

import (
	"net/http"
	"net/http/httptest"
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

// clientDeadlineOf 는 머리를 받은 순간부터 기한을 재고, 없거나 꼴이 틀린 머리는 0값(모름)이다 - pick 의 판정 git 기한이 이것을 쓴다.
func TestClientDeadlineOf(t *testing.T) {
	r := httptest.NewRequest(http.MethodPost, "/api/v1/items/x/claim", nil)
	if got := clientDeadlineOf(r); !got.IsZero() {
		t.Errorf("머리 없음: %v, 기대 0값", got)
	}
	r.Header.Set(ClientTimeoutHeader, "5s")
	if got := clientDeadlineOf(r); !got.IsZero() {
		t.Errorf("꼴이 틀린 머리: %v, 기대 0값", got)
	}
	r.Header.Set(ClientTimeoutHeader, "5000")
	before := time.Now()
	got := clientDeadlineOf(r)
	if got.Before(before.Add(5*time.Second)) || got.After(time.Now().Add(5*time.Second)) {
		t.Errorf("5000ms 머리: %v, 기대 받은 순간 + 5초", got)
	}
}
