package window

import (
	"bytes"
	"encoding/binary"
	"errors"
	"strings"
)

// procArgsMaxArgc 는 믿을 argc 의 상한이다. 깨진 버퍼의 큰 argc 로 슬라이스를 크게 잡지 않는다.
const procArgsMaxArgc = 1 << 16

// procArgsAlign 은 실행 경로 뒤 NUL 채움의 정렬 단위다: argv 는 문자열 영역(argc 뒤) 첫머리에서 이 배수 자리부터 시작한다(darwin 64비트 실측 -
// 실행 경로 길이를 바꿔 가며 잰 채움이 늘 이 배수를 맞췄다).
const procArgsAlign = 8

// ParseProcArgs2 는 darwin sysctl kern.procargs2 버퍼를 실행 경로와 argv 로 푼다. 순수 함수다(플랫폼 꼬리표 없이 어디서나 시험한다).
//
// 꼴: int32 argc(darwin 은 amd64 · arm64 둘 다 little endian) · 실행 경로 NUL · NUL 채움 · argv 문자열 argc 개(각 NUL 끝) · 환경 ….
//
// ★ NUL 채움은 실행 경로 **뒤에서만** 건너뛴다. argv 안의 빈 문자열(claude "")은 NUL 하나로 나오는데 그것까지 건너뛰면 낱말이 밀려
// 프롬프트가 옵션 자리로 올라온다.
// ★ 빈 argv[0] 도 채움 바로 뒤의 NUL 하나라 채움과 붙는다. 실행 경로 끝 NUL 부터 이어진 NUL 이 정렬 자리(procArgsAlign)를 넘으면 빈
// argv[0] 인지 더 긴 채움인지 못 가르므로 오류다 - 다 건너뛰면 argv 가 한 칸씩 밀려 첫 옵션이 argv[0] 자리(판정이 안 보는 칸)로 간다.
// ★ argc 개를 다 못 읽으면 오류다 - 반쯤 읽은 argv 로 「-p 없음」을 판정하지 않는다.
func ParseProcArgs2(b []byte) (exec string, argv []string, err error) {
	exec, err = ProcArgs2Exec(b)
	if err != nil {
		return "", nil, err
	}
	argc := int(int32(binary.LittleEndian.Uint32(b[:4])))
	if argc < 0 || argc > procArgsMaxArgc {
		return "", nil, errors.New("procargs2 의 argc 가 믿을 범위 밖이다")
	}
	rest := b[4:]
	i := len(exec)
	run := i
	for run < len(rest) && rest[run] == 0 {
		run++
	}
	if aligned := (i + procArgsAlign) / procArgsAlign * procArgsAlign; run > aligned {
		return "", nil, errors.New("procargs2 의 실행 경로 뒤 NUL 이 정렬 채움보다 길다(빈 argv[0] 인지 못 가른다)")
	}
	rest = rest[run:]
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

// ProcArgs2Exec 는 procargs2 버퍼의 실행 경로만 푼다(argc 뒤 첫 NUL 까지). argv 꼴은 안 본다. 순수 함수다.
func ProcArgs2Exec(b []byte) (string, error) {
	if len(b) < 4 {
		return "", errors.New("procargs2 가 argc 보다 짧다")
	}
	i := bytes.IndexByte(b[4:], 0)
	if i <= 0 {
		return "", errors.New("procargs2 에 실행 경로가 없다")
	}
	return string(b[4 : 4+i]), nil
}

// ParseCmdline 은 리눅스 /proc/<pid>/cmdline 을 NUL 로 가른 argv 다. 순수 함수다(플랫폼 꼬리표 없이 어디서나 시험한다).
//
// ★ 끝 NUL 하나만 뗀다 - 빈 인자는 빈 문자열 한 칸으로 남는다.
// ★ 끝 NUL 이 없으면 오류다. 프로세스는 자기 argv 영역을 고쳐 쓸 수 있어 cmdline 꼴이 보장되지 않는다(proc_pid_cmdline(5)) - 잘린
// 「claude\0--prin」을 완전한 argv 로 받으면 -p 가 없다고 판정한다. 비었으면(좀비 · 커널 스레드) 역시 오류다.
func ParseCmdline(raw []byte) ([]string, error) {
	if len(raw) == 0 {
		return nil, errors.New("cmdline 이 비었다(좀비 · 커널 스레드)")
	}
	if raw[len(raw)-1] != 0 {
		return nil, errors.New("cmdline 이 NUL 로 안 끝난다(고쳐 쓴 argv 영역 - 낱말 경계를 못 믿는다)")
	}
	return strings.Split(string(raw[:len(raw)-1]), "\x00"), nil
}
