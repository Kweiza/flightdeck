package attach

import (
	"errors"
	"fmt"
	"io"
	"os"
)

var errChanged = errors.New("사본을 뜨는 사이 파일이 바뀌었다")

// snapshot 은 허가한 핸들 f 에서 비공개 사본을 한 번 뜬다(설계 B2): dir 은 이 기기 상태 디렉토리 아래 0700 이고(아니면 거절), 사본은
// O_EXCL 0600 으로 만들어 곧바로 이름을 지운다(닫으면 사라진다). 종류 판정 · 해시 · 모든 PUT 재시도는 이 사본만 읽는다 - 원본이 그사이
// 바뀌어도 서버로 가는 바이트는 판정한 바이트다.
func snapshot(f *os.File, st fileInfo, dir string) (*os.File, error) {
	if dir == "" {
		return nil, errors.New("사본 자리가 없다")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	dst, err := lstatPath(dir)
	if err != nil || !dst.dir || dst.uid != euid() || dst.perm&0o077 != 0 {
		return nil, fmt.Errorf("사본 자리가 이 사용자만의 디렉토리가 아니다")
	}
	tmp, err := os.CreateTemp(dir, "snap-*")
	if err != nil {
		return nil, err
	}
	_ = os.Remove(tmp.Name())
	n, err := io.Copy(tmp, io.NewSectionReader(f, 0, st.size+1))
	if err != nil {
		_ = tmp.Close()
		return nil, err
	}
	if n != st.size {
		_ = tmp.Close()
		return nil, errChanged
	}
	return tmp, nil
}
