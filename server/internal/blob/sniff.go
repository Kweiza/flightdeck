package blob

import (
	"encoding/binary"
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
// ftyp 없이 시작하는 옛 꼴(moov · mdat · wide · free · skip · pnot 원자)을 여기서 직접 영상으로 판정한다. 원자 구조로 확정할 때만이다
// (quickTime) - 확정 못 하는 머리는 영상 상한 · 인라인을 받지 않고 일반 파일로 간다.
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

// qtTop 은 ftyp 뒤(또는 ftyp 없는 옛 꼴의 맨 앞)에 오는 QuickTime 맨 위 원자 이름이다.
var qtTop = map[string]bool{"moov": true, "mdat": true, "wide": true, "free": true, "skip": true, "pnot": true}

// quickTime 은 앞 바이트가 QuickTime 파일의 머리인가다 - **구조로 확정할 때만** 참이다. 앞 바이트 안에 보이는 원자(상자 - [크기 4][이름 4]
// [크기가 1 이면 64비트 크기 8])를 차례로 걸으며 잰다(QuickTime File Format 「Atoms」):
//   - 크기는 머리 길이 이상이다(0 은 「파일 끝까지」 - 마지막 원자). 64비트 크기 칸이 앞 바이트 밖이면 확정 못 한다.
//   - 맨 앞이 ftyp 면 그 상자 전체가 앞 바이트 안에 있고(브랜드를 다 읽는다) 주 브랜드가 `qt  ` 이거나, 주 브랜드가 mp4 가 아니고 호환 브랜드에
//     `qt  ` 가 있다(mp4 주 브랜드는 net/http 가 mp4 로 판정한다).
//   - ftyp 아닌 원자는 모두 qtTop 의 이름이다(ftyp 는 맨 앞에만).
//   - 보이는 원자를 다 걸었는데 앞 바이트가 원자 중간에서 끝났다면, 그것이 파일 끝(앞 바이트 < SniffLen)일 때는 깨진 파일이다.
//
// 하나라도 어긋나면 거짓이다 - 원자 이름만 맞는 다른 파일 · 깨진 머리는 일반 파일(내려받기 · 파일 상한)로 간다.
func quickTime(h []byte) bool {
	off := 0
	for off+8 <= len(h) {
		size := uint64(binary.BigEndian.Uint32(h[off:]))
		typ := string(h[off+4 : off+8])
		hdr := uint64(8)
		if size == 1 {
			if off+16 > len(h) {
				return false
			}
			size, hdr = binary.BigEndian.Uint64(h[off+8:]), 16
		}
		switch {
		case off == 0 && typ == "ftyp":
			if hdr != 8 || size < 16 || size > uint64(len(h)) || (size-8)%4 != 0 || !qtBrand(h[8:size]) {
				return false
			}
		case !qtTop[typ]:
			return false
		}
		if size == 0 { // 파일 끝까지 - 마지막 원자다
			return true
		}
		if size < hdr {
			return false
		}
		if size >= uint64(len(h)-off) {
			return true // 이 원자가 앞 바이트 밖까지 간다 - 보이는 원자는 다 맞다
		}
		off += int(size)
	}
	// 원자 경계에서 끝났거나(파일 끝 · 512 경계) 다음 원자 머리가 잘렸다 - 잘린 머리는 512 경계일 때만 「안 보임」이다.
	return off > 0 && (off == len(h) || len(h) >= SniffLen)
}

// qtBrand 는 ftyp 상자의 브랜드 칸(주 브랜드 4 · 판 4 · 호환 브랜드 4 …)이 QuickTime 인가다.
func qtBrand(b []byte) bool {
	major := string(b[0:4])
	switch {
	case major == "qt  ":
		return true
	case strings.HasPrefix(major, "mp4"):
		return false
	}
	for i := 8; i+4 <= len(b); i += 4 {
		if string(b[i:i+4]) == "qt  " {
			return true
		}
	}
	return false
}

// InlineType 은 내려받기(GET /att)가 실을 Content-Type 과 인라인 여부다. 순수 함수다. 닫힌 표다:
//   - 그림 png · jpeg · gif · webp, 영상 mp4 · webm · quicktime → 그 형식 그대로 인라인
//   - 글(text/plain 꼴) → `text/plain; charset=<utf-16le · utf-16be · 그 밖은 utf-8>` 이고 내려받기(앞 512 바이트로 글 전체가 안전한 글인지
//     확정 못 한다). 문자 집합도 닫힌 표다 - 잰 값이 UTF-16 BOM 이면 그것을 실어 보드 글 보기가 깨지지 않게 한다.
//   - 그 밖(SVG · HTML · XML · PDF · 이진 · 모르는 값) → `application/octet-stream` 내려받기
func InlineType(mime string) (contentType string, inline bool) {
	if _, ok := mediaTypes[mime]; ok {
		return mime, true
	}
	if strings.HasPrefix(mime, "text/plain") {
		for _, cs := range textCharsets {
			if strings.Contains(mime, "charset="+cs) {
				return "text/plain; charset=" + cs, false
			}
		}
		return "text/plain; charset=utf-8", false
	}
	return "application/octet-stream", false
}

// textCharsets 는 글 내려받기가 utf-8 밖으로 싣는 문자 집합이다(http.DetectContentType 이 BOM 으로 내는 값).
var textCharsets = []string{"utf-16le", "utf-16be"}

// downloadExts 는 내려받기 파일 이름에 붙이는 확장자의 닫힌 표다(잰 형식에서만 고른다 - 적힌 이름은 쓰지 않는다). 표 밖은 확장자가 없다.
// 문서로 열리는 꼴(html · svg · xml)은 표에 없다 - 내려받은 파일을 눌러도 브라우저 문서로 열리지 않게.
var downloadExts = map[string]string{"application/pdf": ".pdf", "application/zip": ".zip", "application/x-gzip": ".gz"}

// DownloadExt 는 저장된 형식 mime 으로 고른 내려받기 확장자다(글은 .txt). 순수 함수다.
func DownloadExt(mime string) string {
	if strings.HasPrefix(mime, "text/plain") {
		return ".txt"
	}
	return downloadExts[mime]
}
