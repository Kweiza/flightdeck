package blob

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/kweiza/flightdeck/internal/durable"
)

// 관리 화면이 정한 상한(설계 「첨부」의 상한 편집). 기동 환경(FD_ATTACH_*)이 기본이고, 관리자가 화면에서 고치면 첨부 자리의 LIMITS 에 네 값을
// 함께 적는다 - 그 파일이 있는 동안은 그것이 환경을 이긴다(「환경값으로 되돌리기」가 파일을 지운다).
//
// ★ 자리 안에 두는 까닭: 상한은 이 바이트 자리의 경계이고, 자리를 쓰는 서버는 볼륨 잠금을 쥔 하나뿐이다(두 서버가 서로의 값을 덮지 않는다).
//   원장 스키마를 올리지 않고, 매일 덤프 뒤 첨부 사본(deploy/db-backup.sh)이 LEDGER 와 함께 싣는다.
// ★ 못 읽는 파일은 조용히 환경값으로 떨어지지 않는다 - 부르는 쪽(service)이 새 올리기를 끄고 화면에 까닭을 보인다(사람이 좁힌 경계가 기본값
//   으로 넓어지지 않게). 관리자가 다시 저장하면 덮인다.

// limitsFile 은 자리 뿌리의 상한 파일 이름이다. limitsFileMax 는 읽는 크기 상한이다(네 줄 · 각 20자리 안팎).
const (
	limitsFile    = "LIMITS"
	limitsFileMax = 256
)

// CheckLimits 는 화면 · 파일이 낸 상한 한 벌을 잰다. 순수 함수다. 기동 판정(ParseLimits)과 같은 범위다: 종류 상한은 1 바이트 이상, 전체는
// 0(올리기 끔) 이상, 모두 ParseSize 의 범위(2^62 미만) 안.
func CheckLimits(l Limits) error {
	for _, f := range []struct {
		name string
		v    int64
		zero bool
	}{{"전체", l.Total, true}, {"그림", l.Image, false}, {"영상", l.Video, false}, {"파일", l.File, false}} {
		switch {
		case f.v < 0 || f.v >= 1<<62:
			return fmt.Errorf("%s 상한이 범위 밖이다", f.name)
		case f.v == 0 && !f.zero:
			return fmt.Errorf("%s 상한은 1 바이트 이상이어야 한다(0 은 전체에만 - 올리기 끔)", f.name)
		}
	}
	return nil
}

// FormatLimitsFile 은 LIMITS 의 본문이다. 순수 함수다. ParseLimitsFile 과 한 쌍이다(왕복 시험).
func FormatLimitsFile(l Limits) string {
	return "total=" + strconv.FormatInt(l.Total, 10) + "\nimage=" + strconv.FormatInt(l.Image, 10) +
		"\nvideo=" + strconv.FormatInt(l.Video, 10) + "\nfile=" + strconv.FormatInt(l.File, 10) + "\n"
}

// ParseLimitsFile 은 LIMITS 의 본문을 읽는다. 순수 함수다. 네 열쇠(total · image · video · file)가 한 번씩 십진 정수로 있어야 하고
// CheckLimits 를 지나야 한다 - 하나라도 빠지거나 모르는 줄이 있으면 오류다(반쯤 읽은 값을 쓰지 않는다).
func ParseLimitsFile(s string) (Limits, error) {
	var l Limits
	seen := map[string]bool{}
	for _, line := range strings.Split(strings.TrimRight(s, "\n"), "\n") {
		k, v, ok := strings.Cut(strings.TrimSpace(line), "=")
		if !ok {
			return Limits{}, fmt.Errorf("%s 의 줄 꼴이 아니다(열쇠=값)", limitsFile)
		}
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil {
			return Limits{}, fmt.Errorf("%s 의 %s 값이 정수가 아니다", limitsFile, clip(k, 16))
		}
		var dst *int64
		switch k {
		case "total":
			dst = &l.Total
		case "image":
			dst = &l.Image
		case "video":
			dst = &l.Video
		case "file":
			dst = &l.File
		default:
			return Limits{}, fmt.Errorf("%s 에 모르는 열쇠 %q 가 있다", limitsFile, clip(k, 16))
		}
		if seen[k] {
			return Limits{}, fmt.Errorf("%s 에 %s 가 두 번 있다", limitsFile, k)
		}
		seen[k] = true
		*dst = n
	}
	if len(seen) != 4 {
		return Limits{}, fmt.Errorf("%s 에 네 값(total · image · video · file)이 다 있어야 한다", limitsFile)
	}
	if err := CheckLimits(l); err != nil {
		return Limits{}, fmt.Errorf("%s: %w", limitsFile, err)
	}
	return l, nil
}

// ReadLimits 는 자리의 LIMITS 를 읽는다. 없으면 ok 거짓 · 오류 nil 이다. 링크 · 일반 파일 아님 · 너무 큼 · 꼴 틀림은 오류다. 쓰다 죽어
// 남은 임시 파일은 먼저 치운다(지우기 실패는 넘어간다).
func (v *Volume) ReadLimits() (Limits, bool, error) {
	if ents, err := os.ReadDir(v.root); err == nil {
		for _, e := range ents {
			if durable.IsReplaceTemp(e.Name(), limitsFile) {
				_ = os.Remove(filepath.Join(v.root, e.Name()))
			}
		}
	}
	p := filepath.Join(v.root, limitsFile)
	if _, err := os.Lstat(p); errors.Is(err, os.ErrNotExist) {
		return Limits{}, false, nil
	}
	f, _, err := openRegular(p)
	if errors.Is(err, ErrNotFound) {
		return Limits{}, false, fmt.Errorf("%s 가 일반 파일이 아니다", limitsFile)
	}
	if err != nil {
		return Limits{}, false, fmt.Errorf("%s 를 못 열었다: %w", limitsFile, err)
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, limitsFileMax+1))
	if err != nil {
		return Limits{}, false, fmt.Errorf("%s 를 못 읽었다: %w", limitsFile, err)
	}
	if len(b) > limitsFileMax {
		return Limits{}, false, fmt.Errorf("%s 가 너무 크다", limitsFile)
	}
	l, err := ParseLimitsFile(string(b))
	if err != nil {
		return Limits{}, false, err
	}
	return l, true, nil
}

// WriteLimits 는 l 을 LIMITS 로 원자적으로 쓴다(durable.ReplaceFile - 임시 파일 · fsync · 이름 바꾸기 · 부모 fsync). 잰 값만 쓴다.
func (v *Volume) WriteLimits(l Limits) error {
	if err := CheckLimits(l); err != nil {
		return err
	}
	return replaceFile(filepath.Join(v.root, limitsFile), []byte(FormatLimitsFile(l)))
}

// RemoveLimits 는 LIMITS 를 지운다(환경값으로 되돌리기). 없으면 nil 이다. 지운 뒤 부모를 굳힌다.
func (v *Volume) RemoveLimits() error {
	err := os.Remove(filepath.Join(v.root, limitsFile))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	return durable.SyncDir(v.root)
}
