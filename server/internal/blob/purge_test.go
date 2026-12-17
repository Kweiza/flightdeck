package blob

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
)

// Purge 는 한 sha 의 제자리 · 격리본(여럿) · held/ 보관본을 모두 지우고, 다른 sha 와 그 격리본은 건드리지 않는다. 다시 불러도 된다.
func TestPurgeRemovesEveryCopyOfOneSHA(t *testing.T) {
	v, dir := openTest(t)
	body, other := []byte("leaked secret bytes"), []byte("someone else")
	sha, osha := shaOf(body), shaOf(other)
	for _, b := range [][]byte{body, other} {
		if err := v.Put(context.Background(), shaOf(b), bytes.NewReader(b), int64(len(b))); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{sha + "-100", sha + "-200", osha + "-100"} {
		if err := os.WriteFile(filepath.Join(dir, "orphan", name), body, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(filepath.Join(dir, heldDir), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, heldDir, sha), body, 0o600); err != nil {
		t.Fatal(err)
	}
	v.denied.Store(sha, struct{}{})

	p, err := v.Presence(sha)
	if err != nil || p != (Presence{Placed: true, Orphans: 2, Held: true}) || !p.Any() {
		t.Fatalf("Presence = %+v %v", p, err)
	}
	if err := v.Purge(sha); err != nil {
		t.Fatal(err)
	}
	if p, err := v.Presence(sha); err != nil || p.Any() {
		t.Fatalf("지운 뒤 Presence = %+v %v", p, err)
	}
	if v.isDenied(sha) {
		t.Fatal("지운 sha 가 거부 집합에 남았다")
	}
	if p, _ := v.Presence(osha); !p.Placed || p.Orphans != 1 {
		t.Fatalf("다른 sha 가 다쳤다: %+v", p)
	}
	if err := v.Purge(sha); err != nil {
		t.Fatalf("다시 부른 Purge = %v", err)
	}
	if !errors.Is(v.Purge("XYZ"), ErrBadSHA) {
		t.Fatal("꼴 아닌 sha 를 지우려 했다")
	}
	if _, err := v.Presence("XYZ"); !errors.Is(err, ErrBadSHA) {
		t.Fatal("꼴 아닌 sha 를 쟀다")
	}
}

// held/ 자리의 링크는 가리키는 곳을 따라가지 않고 링크 이름만 지운다(보관 자리 밖 파일을 지우지 않는다) - Presence 는 일반 파일만 센다.
func TestPurgeDoesNotFollowLinks(t *testing.T) {
	v, dir := openTest(t)
	sha := shaOf([]byte("x"))
	outside := filepath.Join(t.TempDir(), "keep")
	if err := os.WriteFile(outside, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, heldDir), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dir, heldDir, sha)); err != nil {
		t.Skip("이 플랫폼은 링크를 못 만든다:", err)
	}
	if p, _ := v.Presence(sha); p.Held {
		t.Fatal("링크를 보관본으로 셌다")
	}
	if err := v.Purge(sha); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(dir, heldDir, sha)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatal("링크 이름이 남았다")
	}
	if _, err := os.Stat(outside); err != nil {
		t.Fatalf("링크가 가리키던 파일을 지웠다: %v", err)
	}
}
