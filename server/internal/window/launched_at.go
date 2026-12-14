package window

import (
	"bufio"
	"bytes"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// 시작 시각 글(LaunchedOf 의 값)을 벽시계 시각으로 옮기는 순수 규칙이다 - 플랫폼마다의 LaunchedAt 이 쓴다. 판정 재료가 아니라 「이 프로세스가
// 산 동안 쓰인 파일인가」처럼 파일 수정 시각과 맞대는 자리에만 쓴다(그래서 초 단위 어긋남은 부르는 쪽이 여유로 받는다).

// userHZ 는 linux /proc/<pid>/stat 시작 틱의 단위(sysconf(_SC_CLK_TCK) = USER_HZ)다. 커널 설정 HZ 와 상관없이 사용자 공간에 내보이는 값은
// Go 가 도는 모든 linux 아키텍처에서 100 이다.
const userHZ = 100

// secUsecAt 은 「초.마이크로초」 글(darwin LaunchedOf)의 시각이다. 순수 함수다.
func secUsecAt(s string) (time.Time, error) {
	sec, usec, ok := strings.Cut(s, ".")
	if !ok || len(usec) != 6 {
		return time.Time{}, fmt.Errorf("시작 시각 %q 가 「초.마이크로초」 꼴이 아니다", s)
	}
	a, err1 := strconv.ParseInt(sec, 10, 64)
	b, err2 := strconv.ParseInt(usec, 10, 64)
	if err1 != nil || err2 != nil || a <= 0 || b < 0 {
		return time.Time{}, fmt.Errorf("시작 시각 %q 를 수로 못 읽었다", s)
	}
	return time.Unix(a, b*1000), nil
}

// bootTimeFrom 은 /proc/stat 내용에서 부팅 시각(btime 줄, 유닉스 초)이다. 순수 함수다.
func bootTimeFrom(procStat []byte) (time.Time, error) {
	sc := bufio.NewScanner(bytes.NewReader(procStat))
	for sc.Scan() {
		if v, ok := strings.CutPrefix(sc.Text(), "btime "); ok {
			n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
			if err != nil || n <= 0 {
				return time.Time{}, fmt.Errorf("/proc/stat 의 btime %q 를 못 읽었다", v)
			}
			return time.Unix(n, 0), nil
		}
	}
	return time.Time{}, fmt.Errorf("/proc/stat 에 btime 줄이 없다")
}

// ticksAt 은 부팅 시각 boot 에서 시작 틱 글 ticks(linux StartedOf)만큼 지난 시각이다. 순수 함수다.
func ticksAt(boot time.Time, ticks string) (time.Time, error) {
	n, err := strconv.ParseInt(strings.TrimSpace(ticks), 10, 64)
	if err != nil || n < 0 {
		return time.Time{}, fmt.Errorf("시작 틱 %q 를 수로 못 읽었다", ticks)
	}
	return boot.Add(time.Duration(n) * (time.Second / userHZ)), nil
}
