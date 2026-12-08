package blob

import (
	"bytes"
	"regexp"
)

// 내용 머리 비밀 꼴 판정이다. board/board.py 의 SECRET_HEAD · secret_head 와 **한 벌**이다(대조 시험 secret_py_test.go 가 맞댄다 -
// 한쪽을 고치면 다른 쪽도 고친다). 클라이언트(올리기 전 사본 머리)와 서버가 같은 이 함수를 쓰도록 Sniff 곁에 둔다.

// HeadLen 은 표지가 **시작**할 수 있는 앞 바이트 수다(Sniff 와 같은 512).
const HeadLen = SniffLen

// HeadMarkerMax 는 가장 긴 표지의 바이트 수 상한이다(아래 식의 모든 갈래가 길이를 묶는다 - 가장 긴 것이 BEGIN 갈래 77).
const HeadMarkerMax = 128

// HeadScanLen 은 SecretHead 가 읽는 폭이다: HeadLen 안에서 시작한 표지를 끝까지 보도록 HeadLen + HeadMarkerMax.
const HeadScanLen = HeadLen + HeadMarkerMax

// secretHeadRE 는 개인 키 · 비밀 값 표지다. 대소문자 무시는 ASCII 글자 묶음으로 적는다(정규식 엔진의 유니코드 접기 차이를 없앤다).
var secretHeadRE = regexp.MustCompile(`-----BEGIN (?:[A-Z0-9]{1,10} ){0,4}PRIVATE KEY(?: BLOCK)?-----` +
	`|---- BEGIN SSH2 ENCRYPTED PRIVATE KEY ----` +
	`|PuTTY-User-Key-File-[0-9]{1,3}:` +
	`|AGE-SECRET-KEY-1[0-9A-Z]{58}` +
	`|[Aa][Ww][Ss]_[Ss][Ee][Cc][Rr][Ee][Tt]_[Aa][Cc][Cc][Ee][Ss][Ss]_[Kk][Ee][Yy][ \t]{0,4}[=:][ \t]{0,4}["']?[A-Za-z0-9/+]{40}`)

// SecretHead 는 내용 앞 바이트가 개인 키 · 비밀 값 꼴인가다. 순수 함수다. 앞 HeadScanLen 바이트만 보고, 표지가 HeadLen 안에서 시작해야
// 한다. UTF-16 꼴(글자마다 NUL)을 잡으려고 NUL 을 뺀 머리로 한 번 더 잰다. 부르는 쪽은 min(크기, HeadScanLen) 을 다 읽어 넘긴다.
func SecretHead(head []byte) bool {
	if len(head) > HeadScanLen {
		head = head[:HeadScanLen]
	}
	for _, b := range [][]byte{head, bytes.ReplaceAll(head, []byte{0}, nil)} {
		if loc := secretHeadRE.FindIndex(b); loc != nil && loc[0] < HeadLen {
			return true
		}
	}
	return false
}
