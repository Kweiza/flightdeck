package durable

import (
	"os"
	"path/filepath"
	"strings"
)

// ReplaceFile 은 path 를 data 로 원자적으로 바꾼다(0600): 같은 디렉토리의 호출마다 다른 임시 파일(IsReplaceTemp)에 쓰고 굳힌 뒤
// rename → 디렉토리 fsync. 반쯤 쓴 파일이 그 이름으로 보이는 순간이 없고, 여러 쓰기가 같은 순간 와도 한 임시 파일에서 섞이지 않는다.
// 실패하면 임시 파일을 지운다. 오류는 감싸지 않는다 - 경로를 말할지는 부른 쪽이 정한다(CreateOnce 와 같은 규율).
//
// ★ 표지(CreateOnce)와 달리 있던 이름을 갈음한다 - 설정 파일 · 판이 오르는 표지처럼 「마지막 값」인 것에 쓴다.
func ReplaceFile(path string, data []byte) error {
	dir, name := filepath.Split(path)
	if dir == "" {
		dir = "."
	}
	f, err := os.CreateTemp(dir, replacePrefix(name)+"*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	placed := false
	defer func() {
		if !placed {
			_ = os.Remove(tmp)
		}
	}()
	_, werr := f.Write(data)
	if werr == nil {
		werr = f.Chmod(0o600)
	}
	if werr == nil {
		werr = f.Sync()
	}
	if cerr := f.Close(); werr == nil {
		werr = cerr
	}
	if werr != nil {
		return werr
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	placed = true
	return SyncDir(dir)
}

// IsReplaceTemp 는 entry 가 ReplaceFile(…/name, …)의 임시 파일 이름인지 본다(급사가 남긴 것 포함). 순수 함수다.
func IsReplaceTemp(entry, name string) bool {
	return strings.HasPrefix(entry, replacePrefix(name))
}

func replacePrefix(name string) string { return "." + name + ".tmp-" }
