package blob

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
)

// 관리자 첨부 지우기의 바이트 몫(설계 「첨부」의 「관리자 지우기」). 한 sha 의 바이트가 있을 수 있는 세 자리 - 제자리(sha256/) · 격리본
// (orphan/<sha>-*) · 보관본(held/<sha>) - 를 함께 세고 함께 지운다. 원장 행을 지우는 Tx 가 커밋을 확정한 **뒤에만** 부른다(부른 쪽이 sha
// 잠금을 쥔다 - 그 사이 올리기 · HEAD · 쓸기가 같은 sha 를 못 만진다).

// Presence 는 sha 하나의 바이트가 볼륨 어디에 있나다.
type Presence struct {
	Placed  bool // 제자리(sha256/)에 일반 파일이 있다 - 열람이 닿는 바이트다
	Orphans int  // 격리본(orphan/) 수
	Held    bool // 비밀 꼴이라 열람에서 뺀 보관본(held/)이 있다
}

// Any 는 어느 자리에든 바이트가 있는가다.
func (p Presence) Any() bool { return p.Placed || p.Orphans > 0 || p.Held }

// Presence 는 sha 의 바이트가 어디에 있나를 잰다(읽기 - 아무것도 안 바꾼다). 이번 기동의 거부 집합에 든 sha 도 제자리 파일이 있으면
// Placed 다(열람은 막혀도 지울 바이트는 있다).
func (v *Volume) Presence(sha string) (Presence, error) {
	if !ValidSHA(sha) {
		return Presence{}, ErrBadSHA
	}
	var p Presence
	var err error
	if p.Placed, err = regularAt(v.path(sha)); err != nil {
		return Presence{}, err
	}
	if p.Held, err = regularAt(filepath.Join(v.root, heldDir, sha)); err != nil {
		return Presence{}, err
	}
	orphans, err := v.orphansOf(sha)
	if err != nil {
		return Presence{}, err
	}
	p.Orphans = len(orphans)
	return p, nil
}

// Purge 는 sha 의 바이트를 세 자리에서 모두 지우고 지운 디렉토리를 굳힌다(되돌릴 수 없다 - 실수로 올린 비밀을 지우는 길이다). 없는 자리는
// 건너뛴다(다시 불러도 된다). 하나라도 못 지우거나 못 굳혔으면 오류다 - 부른 쪽은 「행은 지웠고 바이트가 남았다」를 알리고, 같은 지우기를
// 다시 부르면 남은 자리만 지운다.
func (v *Volume) Purge(sha string) error {
	if !ValidSHA(sha) {
		return ErrBadSHA
	}
	if err := removeSynced(v.path(sha)); err != nil {
		return err
	}
	orphans, err := v.orphansOf(sha)
	if err != nil {
		return err
	}
	for _, p := range orphans {
		if err := removeSynced(p); err != nil {
			return err
		}
	}
	if err := removeSynced(filepath.Join(v.root, heldDir, sha)); err != nil {
		return err
	}
	v.denied.Delete(sha) // 지운 바이트는 거부할 것이 없다(다시 올라오면 그 올리기의 판정을 탄다)
	return nil
}

// orphansOf 는 sha 의 격리본 경로다(DropOrphans 와 같은 이름 꼴).
func (v *Volume) orphansOf(sha string) ([]string, error) {
	return filepath.Glob(filepath.Join(v.root, "orphan", sha+"-*"))
}

// regularAt 은 p 에 일반 파일이 있는가다(링크를 따라가지 않는다). 없음은 거짓, 그 밖의 읽기 실패는 오류다.
func regularAt(p string) (bool, error) {
	fi, err := os.Lstat(p)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return false, nil
	case err != nil:
		return false, err
	}
	return fi.Mode().IsRegular(), nil
}

// removeSynced 는 p 를 지우고 부모 디렉토리를 굳힌다. 없으면 아무것도 안 한다. 링크면 링크 이름만 지운다(가리키는 곳을 안 따라간다).
func removeSynced(p string) error {
	if err := os.Remove(p); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	return syncDir(filepath.Dir(p))
}
