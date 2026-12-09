package blob

import (
	"bytes"
	"regexp"
)

// 내용 머리 비밀 꼴 판정이다. board/board.py 의 SECRET_HEAD · secret_head 와 **한 벌**이다(대조 시험 secret_py_test.go 가 맞댄다 -
// 한쪽을 고치면 다른 쪽도 고친다). 클라이언트(올리기 전 사본 머리)와 서버가 같은 이 함수를 쓰도록 Sniff 곁에 둔다.

// HeadLen 은 표지가 **시작**할 수 있는 앞 바이트 수다(Sniff 와 같은 512).
const HeadLen = SniffLen

// HeadMarkerMax 는 가장 긴 표지의 바이트 수 상한이다(아래 식의 모든 갈래가 길이를 묶는다 - 가장 긴 것이 aws 갈래 128: 이름 21 ·
// 따옴표 1 · 공백 32 · 구분 1 · 공백 32 · 따옴표 1 · 값 40, 다음이 BEGIN 갈래 77).
const HeadMarkerMax = 128

// HeadScanLen 은 SecretHead 가 읽는 폭이다: 원본 HeadLen 안에서 시작한 표지를 끝까지 보도록 HeadLen + 2 × HeadMarkerMax. 두 배는
// UTF-16 꼴(글자마다 2 바이트) 몫이다 - 한 배만 읽으면 512 근처에서 시작한 UTF-16 긴 표지(aws 128 글자 = 256 바이트)의 끝이 잘린다.
const HeadScanLen = HeadLen + 2*HeadMarkerMax

// SecretScanRev 는 아래 판정(secretHeadRE · SecretHead)의 판이다. 판정을 바꾸면 올린다 - 볼륨이 기억한 판(Volume.ScanSecrets 의 표지)과
// 다르면 다음 기동이 저장된 바이트를 새 판정으로 다시 훑는다.
const SecretScanRev = "1"

// secretHeadRE 는 개인 키 · 비밀 값 표지다. 대소문자 무시는 ASCII 글자 묶음으로 적는다(정규식 엔진의 유니코드 접기 차이를 없앤다).
// aws 갈래는 이름 뒤 닫는 따옴표와 줄바꿈을 낀 공백을 받는다(JSON "AWS_SECRET_ACCESS_KEY": "…" · YAML · export 꼴, 따옴표에는 마크다운
// 백틱 \x60 도 든다 - 보드가 보이는 글은 대개 마크다운이다). 공백은 \s 가 아니라 글자 묶음으로 적고(\v 를 Go 는 \s 에 안 넣고 파이썬은
// 넣는다) 32 로 묶는다(읽는 폭 HeadMarkerMax). 값 40자가 붙을 때만 거절한다.
var secretHeadRE = regexp.MustCompile(`-----BEGIN (?:[A-Z0-9]{1,10} ){0,4}PRIVATE KEY(?: BLOCK)?-----` +
	`|---- BEGIN SSH2 ENCRYPTED PRIVATE KEY ----` +
	`|PuTTY-User-Key-File-[0-9]{1,3}:` +
	`|AGE-SECRET-KEY-1[0-9A-Z]{58}` +
	`|[Aa][Ww][Ss]_[Ss][Ee][Cc][Rr][Ee][Tt]_[Aa][Cc][Cc][Ee][Ss][Ss]_[Kk][Ee][Yy]["'\x60]?[ \t\r\n]{0,32}[=:][ \t\r\n]{0,32}["'\x60]?` +
	`[A-Za-z0-9/+]{40}`)

// SecretHead 는 내용 앞 바이트가 개인 키 · 비밀 값 꼴인가다. 순수 함수다. 앞 HeadScanLen 바이트만 보고, 표지가 HeadLen 안에서 시작해야
// 한다. UTF-16 꼴(글자마다 NUL - LE · BE 같다)을 잡으려고 NUL 을 뺀 머리로 한 번 더 잰다: 그 꼴에서는 시작 자리를 NUL 을 뺀 머리에서
// 재므로, 원본 HeadLen 안에서 시작한 표지는 반드시 잡고 NUL 이 앞에 있으면 원본 HeadLen 뒤에서 시작한 것도 잡는다(닫힌 쪽).
// 부르는 쪽은 min(크기, HeadScanLen) 을 다 읽어 넘긴다.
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
