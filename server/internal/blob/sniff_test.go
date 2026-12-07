package blob

import (
	"bytes"
	"encoding/binary"
	"testing"
)

// 시험 머리는 QuickTime File Format(「Atoms」 · 「File Type Compatibility Atom」)의 규격대로 조립한다 - 실제 녹화 파일의 바이트를 싣지 않는다.

// atom 은 [크기 4][이름 4][본문] 원자다. size 가 0 이 아니면 그 값을 크기 칸에 그대로 적는다(본문보다 큰 원자 - 앞 바이트 밖까지 가는 mdat 꼴).
func atom(typ string, size uint32, body []byte) []byte {
	if size == 0 {
		size = uint32(8 + len(body))
	}
	b := binary.BigEndian.AppendUint32(nil, size)
	return append(append(b, typ...), body...)
}

// ftyp 은 [크기][ftyp][주 브랜드][판][호환 브랜드 …] 상자 뒤에 앞 바이트 밖까지 가는 mdat 를 붙인 머리다.
func ftyp(major string, compat ...string) []byte {
	var b bytes.Buffer
	b.WriteString(major)
	b.Write([]byte{0, 0, 0, 0})
	for _, c := range compat {
		b.WriteString(c)
	}
	return append(atom("ftyp", 0, b.Bytes()), atom("mdat", 1<<20, make([]byte, 32))...)
}

// screenRecordingHead 는 macOS 화면 녹화의 머리 꼴이다: ftyp(20 바이트 · 주 브랜드 `qt  ` · 판 0 · 호환 `qt  `) → wide(8) → 앞 바이트
// 밖까지 가는 mdat - 앞 512 바이트를 채운다.
func screenRecordingHead() []byte {
	h := append(atom("ftyp", 0, []byte("qt  \x00\x00\x00\x00qt  ")), atom("wide", 0, nil)...)
	h = append(h, atom("mdat", 50<<20, nil)...)
	return append(h, bytes.Repeat([]byte{0x11}, SniffLen-len(h))...)
}

func TestSniffClasses(t *testing.T) {
	png := append([]byte("\x89PNG\r\n\x1a\n"), make([]byte, 32)...)
	for _, c := range []struct {
		name  string
		head  []byte
		class Class
		mime  string
	}{
		{"png", png, ClassImage, "image/png"},
		{"jpeg", append([]byte{0xFF, 0xD8, 0xFF, 0xE0}, make([]byte, 16)...), ClassImage, "image/jpeg"},
		{"gif", []byte("GIF89a......"), ClassImage, "image/gif"},
		{"mp4", ftyp("mp42", "isom", "mp42"), ClassVideo, "video/mp4"},
		{"quicktime 주 브랜드", ftyp("qt  ", "qt  "), ClassVideo, "video/quicktime"},
		{"quicktime 호환 브랜드", ftyp("isom", "isom", "qt  "), ClassVideo, "video/quicktime"},
		{"mp4 주 브랜드에 qt 호환", ftyp("mp41", "qt  "), ClassVideo, "video/mp4"},
		{"ftyp 없는 옛 QuickTime", append(atom("wide", 0, nil), atom("mdat", 1<<20, make([]byte, 16))...), ClassVideo, "video/quicktime"},
		{"화면 녹화 머리", screenRecordingHead(), ClassVideo, "video/quicktime"},
		{"moov 로 시작하는 옛 꼴", atom("moov", 4096, make([]byte, 64)), ClassVideo, "video/quicktime"},
		{"64비트 크기 mdat", append(append(atom("wide", 0, nil), atom("mdat", 1, nil)...), binary.BigEndian.AppendUint64(nil, 1<<33)...), ClassVideo, "video/quicktime"},
		{"svg 는 글이다", []byte(`<svg xmlns="http://www.w3.org/2000/svg"><script>alert(1)</script></svg>`), ClassFile, "text/plain; charset=utf-8"},
		{"xml 머리 svg", []byte(`<?xml version="1.0"?><svg xmlns="http://www.w3.org/2000/svg"/>`), ClassFile, "text/xml; charset=utf-8"},
		{"html", []byte("<!DOCTYPE html><html><script>x</script>"), ClassFile, "text/html; charset=utf-8"},
		{"글", []byte("그냥 글이다\n"), ClassFile, "text/plain; charset=utf-8"},
		{"이진", []byte{0, 1, 2, 3, 4, 5}, ClassFile, "application/octet-stream"},
	} {
		class, mime := Sniff(c.head)
		if class != c.class || mime != c.mime {
			t.Errorf("%s: Sniff = (%s, %s), want (%s, %s)", c.name, class, mime, c.class, c.mime)
		}
	}
}

// 원자 이름만 맞고 구조가 깨진 머리는 영상으로 확정하지 않는다 - 영상 상한 · 인라인을 받지 않고 일반 파일(내려받기)로 간다.
func TestSniffRefusesBrokenQuickTime(t *testing.T) {
	html := []byte("<html><script>alert(1)</script></html>")
	qtBox := atom("ftyp", 0, []byte("qt  \x00\x00\x00\x00qt  "))
	for name, head := range map[string][]byte{
		"ftyp 크기 12":          append(atom("ftyp", 12, []byte("qt  ")), make([]byte, 40)...),
		"ftyp 이 앞 바이트 밖":      append(atom("ftyp", 4096, []byte("qt  \x00\x00\x00\x00")), make([]byte, 40)...),
		"ftyp 브랜드 칸이 4 배수 아님": append(atom("ftyp", 18, []byte("qt  \x00\x00\x00\x00qt")), atom("mdat", 1<<20, nil)...),
		"ftyp 뒤 모르는 원자":       append(qtBox, atom("html", 0, html)...),
		"ftyp 뒤 0 채움":         append(qtBox, make([]byte, 40)...),
		"ftyp 가 맨 앞이 아님":      append(atom("wide", 0, nil), qtBox...),
		"wide 크기 3":           append(atom("wide", 3, nil), make([]byte, 40)...),
		"원자 크기가 머리보다 작다":      append(append(qtBox, atom("wide", 4, nil)...), append([]byte("mdat"), make([]byte, 32)...)...),
		"64비트 크기가 머리보다 작다":    append(append(atom("mdat", 1, nil), binary.BigEndian.AppendUint64(nil, 8)...), make([]byte, 16)...),
		"64비트 크기 칸이 잘림":       append(atom("wide", 0, nil), atom("mdat", 1, []byte{0, 0})...),
		"free 뒤 html":         append(atom("free", 0, nil), html...),
		"파일 끝에서 잘린 원자 머리":     append(atom("wide", 0, nil), 0, 0, 0, 8),
	} {
		class, mime := Sniff(head)
		if class == ClassVideo || mime == "video/quicktime" {
			t.Errorf("%s: Sniff = (%s, %s) - 확정 못 하는 머리를 영상으로 받았다", name, class, mime)
		}
		if _, inline := InlineType(mime); inline {
			t.Errorf("%s: %s 가 인라인이다", name, mime)
		}
	}
}

func TestSniffReadsOnlyFirst512(t *testing.T) {
	head := append(bytes.Repeat([]byte("a"), SniffLen), []byte("\x89PNG\r\n\x1a\n")...)
	if class, _ := Sniff(head); class != ClassFile {
		t.Fatalf("512 바이트 뒤를 읽었다: %s", class)
	}
}

func TestInlineTypeClosedTable(t *testing.T) {
	for _, c := range []struct {
		mime, ct string
		inline   bool
	}{
		{"image/png", "image/png", true},
		{"image/webp", "image/webp", true},
		{"video/quicktime", "video/quicktime", true},
		{"video/webm", "video/webm", true},
		{"text/plain; charset=utf-8", "text/plain; charset=utf-8", false},
		{"text/plain; charset=utf-16le", "text/plain; charset=utf-16le", false},
		{"text/plain; charset=utf-16be", "text/plain; charset=utf-16be", false},
		{"text/plain; charset=koi8-r", "text/plain; charset=utf-8", false},
		{"text/html; charset=utf-8", "application/octet-stream", false},
		{"text/xml; charset=utf-8", "application/octet-stream", false},
		{"image/svg+xml", "application/octet-stream", false},
		{"application/pdf", "application/octet-stream", false},
		{"", "application/octet-stream", false},
	} {
		ct, inline := InlineType(c.mime)
		if ct != c.ct || inline != c.inline {
			t.Errorf("InlineType(%q) = (%q, %v), want (%q, %v)", c.mime, ct, inline, c.ct, c.inline)
		}
	}
}

func TestDownloadExtClosedTable(t *testing.T) {
	for mime, want := range map[string]string{
		"text/plain; charset=utf-8": ".txt", "text/plain; charset=utf-16le": ".txt", "application/pdf": ".pdf", "application/zip": ".zip",
		"application/x-gzip": ".gz", "text/html; charset=utf-8": "", "image/svg+xml": "", "text/xml; charset=utf-8": "", "": "",
		"application/octet-stream": "",
	} {
		if got := DownloadExt(mime); got != want {
			t.Errorf("DownloadExt(%q) = %q, want %q", mime, got, want)
		}
	}
}
