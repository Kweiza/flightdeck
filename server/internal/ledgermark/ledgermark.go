// Package ledgermark 는 자리의 신원 표지(LEDGER)다: 그 자리를 쓰는 원장의 식별 한 줄(store.LedgerID). 첨부 볼륨(blob)과 판단 원장
// 백업 자리(ledger)가 이 한 벌로 읽고 · 맞대고 · 적는다. 표지는 자동으로 바꾸지 않는다.
package ledgermark

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/kweiza/flightdeck/internal/durable"
)

// File 은 표지 파일 이름이다.
const File = "LEDGER"

// MismatchError 는 표지가 다른 원장의 것이라는 뜻이다. Found 는 읽은 값이다 - 어디에 실을지는 부른 쪽이 정한다.
type MismatchError struct{ Found string }

func (e *MismatchError) Error() string { return "표지가 다른 원장의 것이다" }

// Check 는 dir 의 표지를 읽어 id 와 맞댄다. 표지가 없으면 present 거짓 · 오류 없음이다. 다르면(빈 표지 포함) *MismatchError 다.
func Check(dir, id string) (present bool, err error) {
	b, err := os.ReadFile(filepath.Join(dir, File))
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return false, nil
	case err != nil:
		return false, fmt.Errorf("표지를 못 읽었다: %w", err)
	}
	if got := strings.TrimSpace(string(b)); got != id {
		return true, &MismatchError{Found: got}
	}
	return true, nil
}

// Create 는 표지를 원자적으로 한 번만 적는다(durable.CreateOnce). 이미 있으면 fs.ErrExist 를 감싼 오류다. 하드링크가 안 되는 파일
// 시스템이면 그 원인을 말한다.
func Create(dir, id string) error {
	return explainLink(durable.CreateOnce(dir, File, []byte(id+"\n")))
}

// explainLink 는 하드링크를 못 만드는 자리 탓인 실패에 그 원인을 붙인다. 그 밖의 오류는 그대로다. 순수 함수다.
func explainLink(err error) error {
	if err != nil && NoHardLink(err) {
		return fmt.Errorf("하드링크를 못 만들었다 - 이 자리의 파일 시스템이 하드링크를 지원하지 않거나(exFAT 등) 권한이 없다. "+
			"하드링크 되는 파일 시스템에 둔다: %w", err)
	}
	return err
}

// NoHardLink 는 표지 붙이기(link)의 실패가 하드링크를 못 만드는 자리 탓인지 본다. 순수 함수다.
func NoHardLink(err error) bool {
	var le *os.LinkError
	return errors.As(err, &le) && (errors.Is(err, errors.ErrUnsupported) || errors.Is(err, fs.ErrPermission))
}

// IsMarker 는 디렉토리 항목 이름이 표지이거나 표지를 적다 남은 임시 파일인지 본다. 순수 함수다.
func IsMarker(entry string) bool {
	return entry == File || durable.IsCreateOnceTemp(entry, File)
}

// IsTemp 는 디렉토리 항목 이름이 표지를 적다 남은 임시 파일인지 본다. 순수 함수다.
func IsTemp(entry string) bool { return durable.IsCreateOnceTemp(entry, File) }
