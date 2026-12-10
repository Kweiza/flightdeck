package observe

import (
	"bytes"
	"os"
	"strconv"
)

// 순번(seq). 자리는 obs/<origin 열쇠>/<프로젝트 열쇠>.seq, 10진수 한 줄(꼴 영구 고정). 열쇠가 서버 스냅숏 열쇠(기기 = 그 origin 의 토큰,
// 프로젝트)와 같다. send.lock 안에서만 읽고-쓴다.

// nextSeq 는 다음 순번이다. 순수 함수다: 마지막 값이 있으면 max(last+1, 지금 ms), 없거나 깨졌으면 지금 ms. 지금 ms 를 바닥으로 두는
// 까닭: 파일을 잃어도(지움 · 새 기기 상태) 서버의 마지막 값보다 커서 stale 로 막히지 않는다.
func nextSeq(last int64, ok bool, nowMS int64) int64 {
	if !ok || last+1 < nowMS {
		return max(nowMS, 1)
	}
	return last + 1
}

// readSeq 는 순번 파일을 읽는다. 없거나 꼴이 깨졌으면 ok 가 거짓이다(읽기 오류도 - 다음 값은 지금 ms 로 선다).
func readSeq(path string) (int64, bool) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return 0, false
	}
	n, err := strconv.ParseInt(string(bytes.TrimSpace(raw)), 10, 64)
	if err != nil || n < 1 {
		return 0, false
	}
	return n, true
}
