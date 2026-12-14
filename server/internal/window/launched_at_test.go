package window

import (
	"errors"
	"os"
	"testing"
	"time"
)

func TestLaunchedAtRules(t *testing.T) {
	if at, err := secUsecAt("1700000000.250000"); err != nil || !at.Equal(time.Unix(1700000000, 250000000)) {
		t.Fatalf("초.마이크로초 = %v %v", at, err)
	}
	for _, bad := range []string{"", "1700000000", "1700000000.25", "x.000001", "-1.000000"} {
		if _, err := secUsecAt(bad); err == nil {
			t.Errorf("%q 를 읽었다", bad)
		}
	}
	boot, err := bootTimeFrom([]byte("cpu  1 2 3\nintr 5\nbtime 1700000000\nprocesses 9\n"))
	if err != nil || !boot.Equal(time.Unix(1700000000, 0)) {
		t.Fatalf("btime = %v %v", boot, err)
	}
	for _, bad := range []string{"cpu 1\n", "btime x\n", "btime 0\n"} {
		if _, err := bootTimeFrom([]byte(bad)); err == nil {
			t.Errorf("%q 에서 btime 을 읽었다", bad)
		}
	}
	if at, err := ticksAt(boot, "12345"); err != nil || !at.Equal(time.Unix(1700000123, 450000000)) {
		t.Fatalf("틱 = %v %v", at, err)
	}
	if _, err := ticksAt(boot, "-1"); err == nil {
		t.Fatal("음수 틱을 읽었다")
	}
}

// 이 시험 프로세스의 시작 시각은 지금보다 앞이고, 시험이 도는 시간보다 오래되지 않았다.
func TestLaunchedAtOfThisProcess(t *testing.T) {
	started, err := LaunchedOf(os.Getpid())
	if errors.Is(err, ErrUnsupported) {
		t.Skip("이 플랫폼은 시작 시각을 못 읽는다")
	}
	if err != nil {
		t.Fatal(err)
	}
	at, err := LaunchedAt(started)
	if err != nil {
		t.Fatal(err)
	}
	if now := time.Now(); at.After(now.Add(2*time.Second)) || now.Sub(at) > time.Hour {
		t.Fatalf("시작 시각 %v, 지금 %v", at, now)
	}
}
