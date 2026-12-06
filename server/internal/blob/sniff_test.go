package blob

import (
	"bytes"
	"testing"
)

// ftyp 은 [크기][ftyp][주 브랜드][판][호환 브랜드 …] 상자 머리다.
func ftyp(major string, compat ...string) []byte {
	var b bytes.Buffer
	size := 16 + 4*len(compat)
	b.Write([]byte{0, 0, byte(size >> 8), byte(size)})
	b.WriteString("ftyp")
	b.WriteString(major)
	b.Write([]byte{0, 0, 0, 0})
	for _, c := range compat {
		b.WriteString(c)
	}
	b.Write(make([]byte, 32))
	return b.Bytes()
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
		{"ftyp 없는 옛 QuickTime", append([]byte{0, 0, 0, 8, 'w', 'i', 'd', 'e', 0, 0, 0, 0}, make([]byte, 16)...), ClassVideo, "video/quicktime"},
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
		{"text/plain; charset=utf-16le", "text/plain; charset=utf-8", false},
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
