package ledgermark

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func TestCheckAndCreate(t *testing.T) {
	dir := t.TempDir()
	if present, err := Check(dir, "a"); present || err != nil {
		t.Fatalf("없는 표지: present=%v err=%v", present, err)
	}
	if err := Create(dir, "a"); err != nil {
		t.Fatal(err)
	}
	if present, err := Check(dir, "a"); !present || err != nil {
		t.Fatalf("제 표지: present=%v err=%v", present, err)
	}
	var mis *MismatchError
	if present, err := Check(dir, "b"); !present || !errors.As(err, &mis) || mis.Found != "a" {
		t.Fatalf("다른 원장: present=%v err=%v", present, err)
	}
	// 이미 있으면 덮지 않고 fs.ErrExist 다 - 문구는 link 오류 한 겹뿐이다.
	err := Create(dir, "b")
	if !errors.Is(err, fs.ErrExist) {
		t.Fatalf("두 번째 적기: %v", err)
	}
	var le *os.LinkError
	if !errors.As(err, &le) || err != error(le) || strings.Contains(err.Error(), "하드링크") {
		t.Errorf("문구가 두 겹이거나 원인을 잘못 말한다: %q", err)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, File)); string(b) != "a\n" {
		t.Fatalf("표지를 덮었다: %q", b)
	}
	ents, _ := os.ReadDir(dir)
	if len(ents) != 1 {
		t.Errorf("임시 파일이 남았다: %v", ents)
	}
}

// 하드링크를 못 만드는 자리(exFAT 등)의 link 실패는 그 원인을 말한다. 이미 있음은 그 갈래가 아니다.
func TestNoHardLink(t *testing.T) {
	link := func(e error) error { return &os.LinkError{Op: "link", Old: "a", New: "b", Err: e} }
	for _, e := range []error{fmt.Errorf("x: %w", errors.ErrUnsupported), syscall.EPERM} {
		if !NoHardLink(link(e)) {
			t.Errorf("%v 를 하드링크 불가로 안 봤다", e)
		}
	}
	for _, err := range []error{link(fs.ErrExist), errors.ErrUnsupported} {
		if NoHardLink(err) {
			t.Errorf("%v 를 하드링크 불가로 봤다", err)
		}
	}
}

func TestIsMarker(t *testing.T) {
	for name, want := range map[string]bool{File: true, "." + File + "-123": true, ".DS_Store": false, "judgments.jsonl": false, File + ".bak": false} {
		if IsMarker(name) != want {
			t.Errorf("IsMarker(%q) != %v", name, want)
		}
	}
	if IsTemp(File) || !IsTemp("."+File+"-1") {
		t.Error("IsTemp 가 표지 자신과 임시 파일을 못 가른다")
	}
}

// 하드링크 불가 실패만 원인을 붙이고(원래 오류는 그대로 풀린다), 그 밖의 오류 · nil 은 손대지 않는다.
func TestExplainLink(t *testing.T) {
	unsup := &os.LinkError{Op: "link", Old: "a", New: "b", Err: syscall.EPERM}
	got := explainLink(unsup)
	if !strings.Contains(got.Error(), "하드링크") || !errors.Is(got, fs.ErrPermission) {
		t.Errorf("하드링크 불가의 원인을 안 말한다: %v", got)
	}
	exist := &os.LinkError{Op: "link", Old: "a", New: "b", Err: fs.ErrExist}
	if got := explainLink(exist); got != error(exist) {
		t.Errorf("이미 있음을 바꿨다: %v", got)
	}
	if explainLink(nil) != nil {
		t.Error("nil 을 오류로 바꿨다")
	}
}
