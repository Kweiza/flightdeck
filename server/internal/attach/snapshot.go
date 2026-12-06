package attach

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
)

// removeFn 은 사본 이름 지우기다(시험이 실패를 끼운다).
var removeFn = os.Remove

var errChanged = errors.New("사본을 뜨는 사이 파일이 바뀌었다")

// snapshot 은 허가한 핸들 f 에서 비공개 사본을 한 번 뜬다(설계 B2): dir 은 이 기기 상태 디렉토리 아래 0700 이고(아니면 거절), 사본은
// O_EXCL 0600 으로 만들어 곧바로 이름을 지운다(닫으면 사라진다). 종류 판정 · 해시 · 모든 PUT 재시도는 이 사본만 읽는다 - 원본이 그사이
// 바뀌어도 서버로 가는 바이트는 판정한 바이트다.
//
// ★ 이름 지우기가 실패하면 쓰지 않고 닫는다(P13 - 이름이 남은 사본은 상태 디렉토리에 바이트를 남긴다). 복사는 문맥(쓰기 기한)을 본다.
func snapshot(ctx context.Context, f *os.File, st fileInfo, dir string) (*os.File, error) {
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
	if err := removeFn(tmp.Name()); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmp.Name())
		return nil, fmt.Errorf("사본 이름을 못 지웠다: %w", err)
	}
	n, err := io.Copy(tmp, ctxReader{ctx, io.NewSectionReader(f, 0, st.size+1)})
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
