package gitreader

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// TestCheckIgnoreTakesLiteralNames 는 운영 CheckIgnore 를 그대로 부른다(P12): 이름 글자가 pathspec 마법 머리 · 패턴 문자 · 앞 `-` · 공백을
// 품어도 그 글자 그대로의 파일로 잰다. `:(top)ign.png` 를 마법으로 풀면 `ign.png` 가 돼 무시로 나온다(리터럴이 아니면 빨강).
func TestCheckIgnoreTakesLiteralNames(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Fatal("git 이 없다")
	}
	wt := t.TempDir()
	if out, err := exec.Command("git", "init", "-q", wt).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v %s", err, out)
	}
	if err := os.WriteFile(filepath.Join(wt, ".gitignore"), []byte("ign.png\nsub/*.log\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	r := New(wt)
	ctx := context.Background()
	for _, c := range []struct {
		rel  string
		want bool
	}{
		{"ign.png", true}, {"keep.png", false}, {":(top)ign.png", false}, {":(exclude)keep.png", false}, {"*.png", false},
		{"-n.png", false}, {"a b.png", false}, {"#x.png", false}, {"sub/x.log", true}, {"sub/[x].png", false}, {"d/ign.png", true},
	} {
		got, err := r.CheckIgnore(ctx, wt, c.rel)
		if err != nil {
			t.Fatalf("%q: %v", c.rel, err)
		}
		if got != c.want {
			t.Fatalf("%q: 무시=%v, 기대 %v", c.rel, got, c.want)
		}
	}
	if _, err := r.CheckIgnore(ctx, wt, "/abs.png"); err == nil {
		t.Fatal("절대 경로를 받았다")
	}
}
