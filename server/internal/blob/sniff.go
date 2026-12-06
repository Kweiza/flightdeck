package blob

import (
	"bytes"
	"net/http"
	"strings"
)

// SniffLen 은 종류를 재는 앞 바이트 수다(net/http 의 냄새 맡기와 같은 512).
const SniffLen = 512

// Sniff 는 앞 바이트(많아야 SniffLen)로 종류와 저장할 형식을 낸다. 순수 함수다. 클라이언트(올리기 전 미리 재기)와 서버(다시 재기)가 이 한
// 함수를 쓴다.
//
// ★ 형식은 정보다 - 내려받기의 Content-Type 은 저장한 형식을 닫힌 표(InlineType)로 다시 고른다. 여기서 「그림 · 영상」으로 보는 것은
// 브라우저가 실행하지 않는 형식뿐이다(SVG 는 XML 글이라 파일이다).
// ★ QuickTime(.mov - macOS 화면 녹화)은 net/http 가 못 알아본다(mp4 서명은 ftyp 브랜드가 mp4 로 시작할 때만) - ftyp 브랜드 `qt  ` 와
// ftyp 없이 시작하는 옛 꼴(moov · mdat · wide · free · skip · pnot 원자)을 여기서 직접 영상으로 판정한다.
func Sniff(head []byte) (Class, string) {
	if len(head) > SniffLen {
		head = head[:SniffLen]
	}
	if quickTime(head) {
		return ClassVideo, "video/quicktime"
	}
	ct := http.DetectContentType(head)
	return ClassOf(ct), ct
}

// mediaTypes 는 브라우저가 실행하지 않고 그리기만 하는 형식과 그 종류다 - 종류 판정(ClassOf)과 인라인 판정(InlineType)이 이 한 표를 쓴다.
var mediaTypes = map[string]Class{
	"image/png": ClassImage, "image/jpeg": ClassImage, "image/gif": ClassImage, "image/webp": ClassImage,
	"video/mp4": ClassVideo, "video/webm": ClassVideo, "video/quicktime": ClassVideo,
}

// ClassOf 는 저장된 형식의 종류다. 순수 함수다. 표(mediaTypes) 밖은 모두 파일이다.
func ClassOf(mime string) Class {
	if c, ok := mediaTypes[mime]; ok {
		return c
	}
	return ClassFile
}

// quickTime 은 앞 바이트가 QuickTime 파일의 머리인가다.
func quickTime(h []byte) bool {
	if len(h) < 12 {
		return false
	}
	switch string(h[4:8]) {
	case "moov", "mdat", "wide", "free", "skip", "pnot":
		return true
	case "ftyp":
	default:
		return false
	}
	// ftyp 상자: [크기 4][ftyp][주 브랜드 4][판 4][호환 브랜드 4 …]. 주 브랜드나 호환 브랜드에 `qt  ` 가 있고 mp4 브랜드가 주 브랜드가
	// 아니면 QuickTime 이다(mp4 주 브랜드에 qt 호환을 실은 파일은 net/http 가 mp4 로 판정한다).
	size := int(h[0])<<24 | int(h[1])<<16 | int(h[2])<<8 | int(h[3])
	if size < 16 || size > len(h) {
		size = len(h)
	}
	if bytes.Equal(h[8:12], []byte("qt  ")) {
		return true
	}
	if bytes.HasPrefix(h[8:12], []byte("mp4")) {
		return false
	}
	for i := 16; i+4 <= size; i += 4 {
		if bytes.Equal(h[i:i+4], []byte("qt  ")) {
			return true
		}
	}
	return false
}

// InlineType 은 내려받기(GET /att)가 실을 Content-Type 과 인라인 여부다. 순수 함수다. 닫힌 표다:
//   - 그림 png · jpeg · gif · webp, 영상 mp4 · webm · quicktime → 그 형식 그대로 인라인
//   - 글(text/plain 꼴) → `text/plain; charset=utf-8` 이고 내려받기(앞 512 바이트로 글 전체가 안전한 글인지 확정 못 한다)
//   - 그 밖(SVG · HTML · XML · PDF · 이진 · 모르는 값) → `application/octet-stream` 내려받기
func InlineType(mime string) (contentType string, inline bool) {
	if _, ok := mediaTypes[mime]; ok {
		return mime, true
	}
	if strings.HasPrefix(mime, "text/plain") {
		return "text/plain; charset=utf-8", false
	}
	return "application/octet-stream", false
}
