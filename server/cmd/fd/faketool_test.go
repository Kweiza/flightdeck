package main

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

// linkTool 은 자리 at 을 본문 body 의 공용 대역 실행 파일(sharedTool)을 가리키는 링크로 둔다 - 이미 있으면 바꾼다.
func linkTool(t *testing.T, at, body string) {
	t.Helper()
	if err := os.Remove(at); err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
	if err := os.Symlink(sharedTool(t, body), at); err != nil {
		t.Fatal(err)
	}
}

// fakeTools 는 이 시험 프로세스가 쓴 대역 실행 파일의 자리다(본문 → 자리). TestMain 이 끝에 지운다(removeSharedTools).
var fakeTools struct {
	sync.Mutex
	dir   string
	paths map[string]string
}

// sharedTool 은 본문 body 의 대역 실행 파일을 이 시험 프로세스에서 한 번만 쓰고 그 자리를 낸다. 대역은 시험(판)을 env(FDT_LOG ·
// FDT_STATE …)와 부른 자리($0 - 링크의 자리다)로만 가르므로, 본문이 같으면 나눠 써도 된다. 시험마다 다른 값은 본문이 아니라 env 로
// 넘긴다 - 본문에 넣으면 그 값마다 새 파일이 생긴다.
// ★ 판마다 같은 대역을 새 파일로 쓰면, 처음 실행되는 실행 파일을 OS 가 검사하는 기계(macOS)에서 그 파일의 첫 exec 마다 검사를
// 기다린다. 그 기다림은 시험의 병렬과 상관없이 한 줄로 서서, 판을 수백 개 세우는 절차 시험이 패키지 시간의 큰 몫을 먹었다. 같은
// 실행 파일을 다시 부르면 기다리지 않는다.
func sharedTool(t *testing.T, body string) string {
	t.Helper()
	fakeTools.Lock()
	defer fakeTools.Unlock()
	if p, ok := fakeTools.paths[body]; ok {
		return p
	}
	if fakeTools.dir == "" {
		d, err := os.MkdirTemp("", "fd-fake-tools-")
		if err != nil {
			t.Fatal(err)
		}
		fakeTools.dir, fakeTools.paths = d, map[string]string{}
	}
	p := filepath.Join(fakeTools.dir, fmt.Sprintf("%x", sha256.Sum256([]byte(body))))
	if err := os.WriteFile(p, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	fakeTools.paths[body] = p
	return p
}

// removeSharedTools 는 sharedTool 이 쓴 자리를 지운다 - 시험이 다 끝난 뒤(TestMain)에만 부른다.
func removeSharedTools() {
	fakeTools.Lock()
	defer fakeTools.Unlock()
	if fakeTools.dir != "" {
		_ = os.RemoveAll(fakeTools.dir)
		fakeTools.dir, fakeTools.paths = "", nil
	}
}
