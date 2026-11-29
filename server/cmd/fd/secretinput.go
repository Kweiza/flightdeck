package main

import (
	"fmt"
	"io"
	"os"
	"strings"
)

// 비밀 한 줄을 argv 밖에서 받는 자리 - `fd setup --token -` · `--token-file` 과 `fd login --invite -` 가 같은 판정을 쓴다.
//
// ★ argv 는 같은 머신의 다른 사용자도 ps 로 읽고 셸 이력에 남는다 - `--token "$(cat 파일)"` 도 셸이 펼친 뒤 argv 다. 그래서 비밀은
// 표준 입력이나 파일로 받고, 두 길의 판정(터미널 거절 · 상한 · 빈 값 · 여러 줄)은 여기 하나만 둔다. 명령마다 사본을 두면 한쪽만 고칠 때
// 조용히 어긋난다. 오류에 읽은 값을 싣지 않는다.

// maxTokenBytes 는 비밀 한 줄(--token-file · --token - · --invite -)을 읽는 상한이다. 엉뚱한 파일을 통째로 설정에 싣지 않는다.
const maxTokenBytes = 4096

// readStdinSecret 은 `<플래그> -` 의 비밀 한 줄을 표준 입력에서 읽는다. 순수 함수다(stdin · 터미널 판정을 받는다). flag 는 오류에 적는
// 그 플래그 꼴(`--token -`), example 은 터미널을 거절할 때 내는 바른 예다.
//
// ★ 표준 입력이 터미널이면 읽기 전에 거절한다. 터미널에서 읽으면 친 값이 화면에 그대로 보이고(반향), Enter 뒤에도 EOF(Ctrl-D)를
// 기다려 멈춘 것처럼 보인다. 파이프 · 파일만 받는다. 판정이 없으면(nil) 터미널로 본다 - 거절 쪽으로 넘친다.
func readStdinSecret(stdin io.Reader, isTerminal func(io.Reader) bool, flag, example string) (string, error) {
	if stdin == nil {
		return "", fmt.Errorf("%s 은 표준 입력에서 읽는데 표준 입력이 없다", flag)
	}
	if isTerminal == nil || isTerminal(stdin) {
		return "", fmt.Errorf("%s 의 표준 입력이 터미널이다 - 친 값이 화면에 보인다. 파이프나 파일로 넣어라(예: %s)", flag, example)
	}
	b, err := io.ReadAll(io.LimitReader(stdin, maxTokenBytes+1))
	if err != nil {
		return "", fmt.Errorf("%s : 표준 입력을 못 읽었다: %v", flag, err)
	}
	return secretLine(b, "표준 입력("+flag+")")
}

// secretLine 은 읽은 바이트에서 비밀 한 줄을 고른다. 순수 함수다. 상한을 넘거나 · 비었거나(공백뿐) · 줄이 여럿이면 거절한다 - 빈 값이
// 생략으로 접히면 넣었다고 믿는 사람이 아무것도 없이 남고, 여러 줄은 엉뚱한 파일이다. src 는 오류에 적는 출처다.
func secretLine(raw []byte, src string) (string, error) {
	if len(raw) > maxTokenBytes {
		return "", fmt.Errorf("%s 이 너무 길다(%d 바이트 넘음) - 한 줄만 둔다", src, maxTokenBytes)
	}
	v := strings.TrimSpace(string(raw))
	if v == "" {
		return "", fmt.Errorf("%s 이 비었다(공백뿐이다) - 아무것도 넣지 않았다", src)
	}
	if strings.ContainsAny(v, "\r\n") {
		return "", fmt.Errorf("%s 에 줄이 여럿이다 - 한 줄만 둔다", src)
	}
	return v, nil
}

// readerIsTerminal 은 r 이 터미널인가다. 문자 장치(char device)인 *os.File 을 터미널로 본다 - 터미널 · 콘솔(유닉스 · 윈도)이 그렇다.
// /dev/null 같은 다른 문자 장치도 참이지만 거기서 비밀을 읽을 일이 없으니 거절 쪽으로 넘친다. 파이프 · 일반 파일 · 메모리 리더는 거짓이다.
func readerIsTerminal(r io.Reader) bool {
	f, ok := r.(*os.File)
	if !ok {
		return false
	}
	fi, err := f.Stat()
	return err == nil && fi.Mode()&os.ModeCharDevice != 0
}
