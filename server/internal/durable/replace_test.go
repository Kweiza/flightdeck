package durable

import (
	"os"
	"path/filepath"
	"testing"
)

// TestReplaceFileReplacesAtomically 는 ReplaceFile 이 0600 으로 쓰고, 있던 이름을 갈음하며, 임시 파일을 남기지 않는 것을 잰다. 실패(없는
// 디렉토리)도 임시 파일을 남기지 않는다.
func TestReplaceFileReplacesAtomically(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "MARK")
	for _, body := range []string{"1\n", "2\n"} {
		if err := ReplaceFile(p, []byte(body)); err != nil {
			t.Fatal(err)
		}
		b, err := os.ReadFile(p)
		fi, serr := os.Stat(p)
		if err != nil || string(b) != body || serr != nil || fi.Mode().Perm() != 0o600 {
			t.Fatalf("ReplaceFile(%q) 뒤 %q %v %v", body, b, err, fi.Mode())
		}
	}
	ents, _ := os.ReadDir(dir)
	if len(ents) != 1 {
		t.Fatalf("임시 파일이 남았다: %v", ents)
	}
	if err := ReplaceFile(filepath.Join(dir, "없음", "MARK"), []byte("x")); err == nil {
		t.Fatal("없는 디렉토리에 썼다")
	}
	if !IsReplaceTemp(".MARK.tmp-123", "MARK") || IsReplaceTemp(".MARK-123", "MARK") {
		t.Fatal("IsReplaceTemp")
	}
}
