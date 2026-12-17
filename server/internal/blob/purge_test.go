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

// 세 보관 자리의 **부모 마디**가 링크(볼륨 밖 디렉토리를 가리킨다)면 세기 · 지우기 모두 ErrUnsafePlace 로 서고 아무것도 안 지운다 - 볼륨 밖
// 파일도, 같은 sha 의 다른 자리(제자리 일반 파일)도 그대로다. 열람 길(realDirs)이 같은 마디를 없는 것으로 보는 판정과 같다.
func TestPurgeRefusesLinkedParentDirs(t *testing.T) {
	body := []byte("leaked secret bytes")
	sha := shaOf(body)
	for _, tc := range []struct {
		name string
		link string // 링크로 바꿀 마디(뿌리 아래 상대)
		leaf string // 링크가 가리키는 바깥 디렉토리 안에 둘 파일 이름
	}{
		{"제자리 끝 디렉토리", filepath.Join("sha256", sha[0:2], sha[2:4]), sha},
		{"제자리 중간 디렉토리", filepath.Join("sha256", sha[0:2]), filepath.Join(sha[2:4], sha)},
		{"보관본 디렉토리", heldDir, sha},
		{"격리본 디렉토리", "orphan", sha + "-100"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v, dir := openTest(t)
			outside := t.TempDir()
			victim := filepath.Join(outside, tc.leaf)
			if err := os.MkdirAll(filepath.Dir(victim), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(victim, []byte("keep"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.RemoveAll(filepath.Join(dir, tc.link)); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, tc.link)), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(outside, filepath.Join(dir, tc.link)); err != nil {
				t.Skip("이 플랫폼은 링크를 못 만든다:", err)
			}
			// 링크가 아닌 다른 자리에는 진짜 바이트를 둔다 - 거절이면 그것도 그대로여야 한다(부분 지우기 없음).
			keep := filepath.Join(dir, heldDir, sha)
			if tc.link == heldDir {
				keep = filepath.Join(dir, "orphan", sha+"-200")
			}
			if err := os.MkdirAll(filepath.Dir(keep), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(keep, body, 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := v.Presence(sha); !errors.Is(err, ErrUnsafePlace) {
				t.Fatalf("Presence = %v (ErrUnsafePlace)", err)
			}
			if err := v.Purge(sha); !errors.Is(err, ErrUnsafePlace) {
				t.Fatalf("Purge = %v (ErrUnsafePlace)", err)
			}
			if b, err := os.ReadFile(victim); err != nil || string(b) != "keep" {
				t.Fatalf("볼륨 밖 파일이 다쳤다: %q %v", b, err)
			}
			if _, err := os.Stat(keep); err != nil {
				t.Fatalf("거절한 지우기가 다른 자리의 바이트를 지웠다: %v", err)
			}
		})
	}
}

// MarkPurged 는 자리 뿌리의 PURGED 에 sha 한 줄씩을 덧붙이고(같은 sha 를 다시 적어도 된다), 꼴 아닌 sha 와 링크인 PURGED 는 거절한다 -
// 링크가 가리키는 파일은 안 바뀐다.
func TestMarkPurgedAppendsOneLinePerSHA(t *testing.T) {
	v, dir := openTest(t)
	a, b := shaOf([]byte("a")), shaOf([]byte("b"))
	for _, sha := range []string{a, b, a} {
		if err := v.MarkPurged(sha); err != nil {
			t.Fatal(err)
		}
	}
	got, err := os.ReadFile(filepath.Join(dir, purgedFile))
	if err != nil || string(got) != a+"\n"+b+"\n"+a+"\n" {
		t.Fatalf("PURGED = %q %v", got, err)
	}
	if !errors.Is(v.MarkPurged("XYZ"), ErrBadSHA) {
		t.Fatal("꼴 아닌 sha 를 적었다")
	}

	v2, dir2 := openTest(t)
	outside := filepath.Join(t.TempDir(), "keep")
	if err := os.WriteFile(outside, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dir2, purgedFile)); err != nil {
		t.Skip("이 플랫폼은 링크를 못 만든다:", err)
	}
	if err := v2.MarkPurged(a); err == nil {
		t.Fatal("링크인 PURGED 에 적었다")
	}
	if b, _ := os.ReadFile(outside); string(b) != "keep" {
		t.Fatalf("링크가 가리키던 파일이 바뀌었다: %q", b)
	}
}
