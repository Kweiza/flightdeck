package blob

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

// 볼륨 아래 이름 규칙 - 훑기(ScanSecrets) · 열람(Open · Stat) · 옮기기(moveSynced)가 이 한 벌을 쓴다:
//
//   - 볼륨 아래 링크는 따라가지 않는다. 링크 파일 · 링크 중간 디렉토리는 없는 것과 같다(Walk · 훑기가 건너뛰고, Open · Stat 은 ErrNotFound,
//     ensureDir 는 그 자리를 거절한다). 훑기가 보지 않은 바이트를 열람이 내주는 길이 없게 하는 것이 목적이다.
//   - 이번 기동 동안의 거부 집합(denied): 훑기가 머리를 못 읽었거나, 비밀 꼴로 판정했는데 held/ 로 못 옮긴 sha 다. 그 sha 는 Open · Stat ·
//     RestoreOrphan 에 없는 것이다. 다시 올리기(Put)는 본문을 읽고 판정을 지난 뒤 검증된 바이트를 놓으므로 그때 푼다.

// 시험의 끼움 자리다(운영은 그대로).
var rename = os.Rename

// realDirs 는 root 아래 rel 마디가 모두 링크 아닌 디렉토리인가다. 없거나 링크 · 디렉토리 아님이면 ErrNotFound(열람에는 없는 것과 같다).
func (v *Volume) realDirs(rel ...string) error {
	ok, err := v.dirsUnder(rel...)
	switch {
	case errors.Is(err, ErrUnsafePlace):
		return ErrNotFound
	case err != nil:
		return err
	case !ok:
		return ErrNotFound
	}
	return nil
}

// dirsUnder 는 realDirs 와 같은 판정을 셋으로 가른다: 마디가 모두 링크 아닌 디렉토리면 참, 어느 마디부터 없으면 거짓, 링크이거나 디렉토리
// 아닌 마디가 있으면 ErrUnsafePlace 다. 열람(realDirs)은 뒤 둘을 「없음」으로 묶고, 지우기(purgeNames)는 마지막을 거절로 가른다.
func (v *Volume) dirsUnder(rel ...string) (bool, error) {
	p := v.root
	for _, part := range rel {
		p = filepath.Join(p, part)
		fi, err := os.Lstat(p)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			return false, nil
		case err != nil:
			return false, err
		case !fi.IsDir(): // Lstat 이라 링크는 디렉토리가 아니다
			return false, ErrUnsafePlace
		}
	}
	return true, nil
}

// primary 는 sha 의 제자리 경로다 - 거부 집합에 있거나 중간 디렉토리가 링크면 ErrNotFound.
func (v *Volume) primary(sha string) (string, error) {
	if !ValidSHA(sha) {
		return "", ErrBadSHA
	}
	if v.isDenied(sha) {
		return "", ErrNotFound
	}
	if err := v.realDirs("sha256", sha[0:2], sha[2:4]); err != nil {
		return "", err
	}
	return v.path(sha), nil
}

// openRegular 는 p 를 링크를 따라가지 않고 일반 파일로만 연다. 연 파일이 Lstat 으로 본 그 파일인지 맞댄다(O_NOFOLLOW 가 없는 플랫폼 몫).
// 없음 · 링크 · 일반 파일 아님은 ErrNotFound.
func openRegular(p string) (*os.File, os.FileInfo, error) {
	li, err := os.Lstat(p)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil, nil, ErrNotFound
	case err != nil:
		return nil, nil, err
	case !li.Mode().IsRegular():
		return nil, nil, ErrNotFound
	}
	f, err := os.OpenFile(p, os.O_RDONLY|openNoFollow, 0)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil, ErrNotFound
	}
	if err != nil {
		return nil, nil, err
	}
	fi, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, nil, err
	}
	if !fi.Mode().IsRegular() || !os.SameFile(li, fi) {
		_ = f.Close()
		return nil, nil, ErrNotFound
	}
	return f, fi, nil
}

func (v *Volume) deny(sha string)          { v.denied.Store(sha, struct{}{}) }
func (v *Volume) undeny(sha string)        { v.denied.Delete(sha) }
func (v *Volume) isDenied(sha string) bool { _, ok := v.denied.Load(sha); return ok }

// moveStage 는 옮기기가 어느 단계에서 실패했나다: 이름이 안 옮겨졌다(moveRename - 바이트가 아직 원래 자리다) · 옮겼는데 디렉토리를 못
// 굳혔다(moveSync - 원래 이름은 없다, 정전에는 되돌아올 수 있다).
type moveStage int

const (
	moveRename moveStage = iota
	moveSync
)

func (s moveStage) String() string { return [...]string{"이동", "fsync"}[s] }

// moveError 는 moveSynced 의 실패다 - 단계를 가른다.
type moveError struct {
	stage moveStage
	err   error
}

func (e *moveError) Error() string { return e.stage.String() + ": " + e.err.Error() }
func (e *moveError) Unwrap() error { return e.err }

// stageOf 는 옮기기 실패의 단계다(moveError 가 아니면 moveRename - 바이트가 원래 자리에 있다고 본다).
func stageOf(err error) moveStage {
	var me *moveError
	if errors.As(err, &me) {
		return me.stage
	}
	return moveRename
}

// errStayed 는 rename 이 성공했는데 원래 이름이 남은 꼴이다(같은 inode 가 아닌데 남았다 - 다른 일이 다시 만들었다).
var errStayed = errors.New("옮긴 뒤에도 원래 이름이 남았다")

// moveSynced 는 볼륨 안에서 src 를 dst 로 옮기고 두 디렉토리를 굳힌다. 격리(Quarantine) · 되돌리기(RestoreOrphan) · 비밀 꼴 빼기(hold)가
// 함께 쓴다. 성공의 뜻은 「dst 가 있고 src 이름은 없다」다: src 와 dst 가 같은 inode(하드 링크)면 rename 이 두 이름을 다 남긴 채 성공하므로
// 그때는 src 이름만 지운다. 실패는 *moveError 로 단계를 가른다.
func moveSynced(src, dst string) error {
	if err := rename(src, dst); err != nil {
		return &moveError{moveRename, err}
	}
	if si, err := os.Lstat(src); err == nil {
		di, derr := os.Lstat(dst)
		if derr != nil || !os.SameFile(si, di) {
			return &moveError{moveRename, errStayed}
		}
		if err := os.Remove(src); err != nil {
			return &moveError{moveRename, err}
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return &moveError{moveRename, err}
	}
	if _, err := os.Lstat(dst); err != nil {
		return &moveError{moveRename, fmt.Errorf("옮긴 자리가 없다: %w", err)}
	}
	if err := syncDir(filepath.Dir(dst)); err != nil {
		return &moveError{moveSync, err}
	}
	if err := syncDir(filepath.Dir(src)); err != nil {
		return &moveError{moveSync, err}
	}
	return nil
}

// pathless 는 오류에서 경로를 뗀다(운영자 기록에 원문 경로를 싣지 않는다 - 단계와 까닭만).
func pathless(err error) error {
	var pe *fs.PathError
	var le *os.LinkError
	switch {
	case errors.As(err, &pe):
		return pe.Err
	case errors.As(err, &le):
		return le.Err
	}
	return err
}
