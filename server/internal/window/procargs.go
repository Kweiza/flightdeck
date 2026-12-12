package window

import (
	"bytes"
	"encoding/binary"
	"errors"
)

// procArgsMaxArgc 는 믿을 argc 의 상한이다. 깨진 버퍼의 큰 argc 로 슬라이스를 크게 잡지 않는다.
const procArgsMaxArgc = 1 << 16

// ParseProcArgs2 는 darwin sysctl kern.procargs2 버퍼를 실행 경로와 argv 로 푼다. 순수 함수다(플랫폼 꼬리표 없이 어디서나 시험한다).
//
// 꼴: int32 argc(darwin 은 amd64 · arm64 둘 다 little endian) · 실행 경로 NUL · NUL 채움 · argv 문자열 argc 개(각 NUL 끝) · 환경 ….
//
// ★ NUL 채움은 실행 경로 **뒤에서만** 건너뛴다. argv 안의 빈 문자열(claude "")은 NUL 하나로 나오는데 그것까지 건너뛰면 낱말이 밀려
// 프롬프트가 옵션 자리로 올라온다.
// ★ argc 개를 다 못 읽으면 오류다 - 반쯤 읽은 argv 로 「-p 없음」을 판정하지 않는다.
func ParseProcArgs2(b []byte) (exec string, argv []string, err error) {
	if len(b) < 4 {
		return "", nil, errors.New("procargs2 가 argc 보다 짧다")
	}
	argc := int(int32(binary.LittleEndian.Uint32(b[:4])))
	if argc < 0 || argc > procArgsMaxArgc {
		return "", nil, errors.New("procargs2 의 argc 가 믿을 범위 밖이다")
	}
	rest := b[4:]
	i := bytes.IndexByte(rest, 0)
	if i <= 0 {
		return "", nil, errors.New("procargs2 에 실행 경로가 없다")
	}
	exec, rest = string(rest[:i]), rest[i:]
	for len(rest) > 0 && rest[0] == 0 {
		rest = rest[1:]
	}
	argv = make([]string, 0, argc)
	for len(argv) < argc {
		j := bytes.IndexByte(rest, 0)
		if j < 0 {
			return "", nil, errors.New("procargs2 의 argv 가 argc 보다 적다")
		}
		argv = append(argv, string(rest[:j]))
		rest = rest[j+1:]
	}
	return exec, argv, nil
}
