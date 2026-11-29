//go:build unix

package main

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// TestReadTokenFileRefusesLinksFIFOsAndWidePerms 는 --token-file 의 세 거절이다(실물 파일). 재현: 4096 바이트 상한만 있어 남이 읽을
// 수 있는 파일 · 심볼릭 링크도 읽었고, FIFO 는 여는 자리에서 쓰는 쪽을 기다려 멈췄다.
func TestReadTokenFileRefusesLinksFIFOsAndWidePerms(t *testing.T) {
	dir := t.TempDir()
	good := filepath.Join(dir, "token")
	if err := os.WriteFile(good, []byte("tok\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if b, err := readTokenFile(good); err != nil || string(b) != "tok\n" {
		t.Fatalf("0600 일반 파일을 못 읽었다: %q %v", b, err)
	}

	link := filepath.Join(dir, "link")
	if err := os.Symlink(good, link); err != nil {
		t.Fatal(err)
	}
	if b, err := readTokenFile(link); err == nil || !strings.Contains(err.Error(), "심볼릭 링크") {
		t.Errorf("심볼릭 링크를 따랐다: %q %v", b, err)
	}

	wide := filepath.Join(dir, "wide")
	if err := os.WriteFile(wide, []byte("tok\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, m := range []os.FileMode{0o644, 0o640, 0o604} {
		if err := os.Chmod(wide, m); err != nil {
			t.Fatal(err)
		}
		if b, err := readTokenFile(wide); err == nil || !strings.Contains(err.Error(), "chmod 600") {
			t.Errorf("%04o 파일을 읽었다: %q %v", m, b, err)
		}
	}

	if _, err := readTokenFile(dir); err == nil || !strings.Contains(err.Error(), "일반 파일이 아니다") {
		t.Errorf("디렉토리가 거절되지 않았다: %v", err)
	}

	fifo := filepath.Join(dir, "fifo")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { _, err := readTokenFile(fifo); done <- err }()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "일반 파일이 아니다") {
			t.Errorf("FIFO 가 거절되지 않았다: %v", err)
		}
	case <-time.After(3 * time.Second):
		// 막힌 열기를 풀어 고루틴을 돌려보낸다(쓰는 쪽을 한 번 연다).
		if w, err := os.OpenFile(fifo, os.O_WRONLY|syscall.O_NONBLOCK, 0); err == nil {
			w.Close()
		}
		t.Error("FIFO 를 여는 자리에서 멈췄다 - 비차단으로 열어야 한다")
	}
}
