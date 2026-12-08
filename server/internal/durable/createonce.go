package durable

import (
	"fmt"
	"os"
	"path/filepath"
)

// CreateOnce 는 dir/name 을 body 로 한 번만 만든다: 임시 파일(.<name>-*)에 쓰고 굳힌 뒤 link(이름이 이미 있으면 실패) → 디렉토리
// fsync. 이름이 이미 있으면 fs.ErrExist 를 감싼 오류다(부른 쪽이 다시 읽어 맞댄다). 반쯤 쓴 파일이 그 이름으로 보이는 순간이 없다.
//
// ★ 신원 표지(첨부 볼륨 · 판단 원장 백업 자리의 LEDGER)가 이 한 벌을 쓴다. 표지는 자동으로 바꾸지 않는 값이라 덮어쓰기(rename)가
// 아니라 link 다 - 동시에 두 원장이 같은 빈 자리를 잡으면 하나만 이긴다.
func CreateOnce(dir, name string, body []byte) error {
	tmp, err := os.CreateTemp(dir, "."+name+"-*")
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
		return fmt.Errorf("%s 를 못 붙였다: %w", name, err)
	}
	return SyncDir(dir)
}
