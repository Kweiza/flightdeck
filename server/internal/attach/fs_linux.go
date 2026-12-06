//go:build linux

package attach

import (
	"errors"
	"os"
	"strconv"
	"strings"
)

// realPath 는 핸들이 가리키는 실제 경로다(/proc/self/fd/N). /proc 이 없거나 지워진 파일(「 (deleted)」 꼬리)이면 오류다 - 경로
// 문자열로 다시 풀지 않는다.
func realPath(f *os.File) (string, error) {
	p, err := os.Readlink("/proc/self/fd/" + strconv.Itoa(int(f.Fd())))
	if err != nil {
		return "", err
	}
	if strings.HasSuffix(p, " (deleted)") || !strings.HasPrefix(p, "/") {
		return "", errors.New("핸들 경로가 지워졌거나 경로 꼴이 아니다")
	}
	return p, nil
}
