package durable

import (
	"os"
	"path/filepath"
	"strings"
)

// CreateOnce 는 dir/name 을 body 로 한 번만 만든다: 임시 파일(IsCreateOnceTemp)에 쓰고 굳힌 뒤 link(이름이 이미 있으면 실패) →
// 디렉토리 fsync. 반쯤 쓴 파일이 그 이름으로 보이는 순간이 없다. link 오류는 감싸지 않고 그대로 낸다 - 이름이 이미 있으면
// fs.ErrExist 이고(부른 쪽이 다시 읽어 맞댄다), 하드링크가 안 되는 파일 시스템이면 그 오류다(부른 쪽이 원인을 말한다).
//
// ★ 표지는 자동으로 바꾸지 않는 값이라 덮어쓰기(rename)가 아니라 link 다 - 동시에 둘이 같은 빈 자리를 잡으면 하나만 이긴다.
func CreateOnce(dir, name string, body []byte) error {
	tmp, err := os.CreateTemp(dir, createOncePrefix(name)+"*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(body); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Link(tmp.Name(), filepath.Join(dir, name)); err != nil {
		return err
	}
	return SyncDir(dir)
}

// IsCreateOnceTemp 는 entry 가 CreateOnce(dir, name, …)의 임시 파일 이름인지 본다(급사가 남긴 것 포함). 순수 함수다.
func IsCreateOnceTemp(entry, name string) bool {
	return strings.HasPrefix(entry, createOncePrefix(name))
}

func createOncePrefix(name string) string { return "." + name + "-" }
