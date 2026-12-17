package blob

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
)

// 관리자 첨부 지우기의 바이트 몫(설계 「첨부」의 「관리자 지우기」). 한 sha 의 바이트가 있을 수 있는 세 자리 - 제자리(sha256/) · 격리본
// (orphan/<sha>-*) · 보관본(held/<sha>) - 를 함께 세고 함께 지운다. 차례는 셋이다(부른 쪽이 sha 잠금을 쥔다 - 그 사이 올리기 · HEAD ·
// 쓸기가 같은 sha 를 못 만진다):
//
//  1. Presence 로 센다 - 세 자리의 부모 마디를 열람 길(realDirs)과 같은 판정으로 재고, 링크 · 디렉토리 아닌 마디가 있으면 ErrUnsafePlace 다.
//     원장 행을 지우기 **전에** 서므로 행만 지워지고 바이트를 못 지우는 길이 그 까닭으로는 안 생긴다.
//  2. MarkPurged 로 자리의 PURGED 에 sha 를 덧붙인다(원장 행을 지우기 전 - 덤프 뒤 첨부 사본이 그 sha 를 사본에서도 지운다).
//  3. 원장 행을 지우는 Tx 가 커밋을 확정한 **뒤에만** Purge 로 바이트를 지운다 - 다시 부모를 재고, 지우기는 볼륨 뿌리에 묶인 열기(os.Root)
//     안에서만 한다(재고 난 뒤 마디가 링크로 바뀌어도 볼륨 밖으로 못 나간다).

// ErrUnsafePlace 는 보관 자리의 부모 마디가 링크이거나 디렉토리가 아니라 그 자리를 세지도 지우지도 않는다는 것이다. 운영자가 자리를 고친다.
var ErrUnsafePlace = errors.New("첨부 자리의 보관 경로에 링크이거나 디렉토리 아닌 마디가 있다")

// purgedFile 은 관리자 지우기가 지운 sha 를 한 줄씩 덧붙이는 자리 뿌리의 파일이다. 서버는 쓰기만 하고 읽지 않는다 - 덤프 뒤 첨부 사본
// (deploy/db-backup.sh)이 읽어, 원천 sha256/ 에 없는 그 sha 를 사본에서 지운다(같은 바이트를 다시 올리면 원천에 있으므로 사본도 남는다).
const purgedFile = "PURGED"

// Presence 는 sha 하나의 바이트가 볼륨 어디에 있나다.
type Presence struct {
	Placed  bool // 제자리(sha256/)에 일반 파일이 있다 - 열람이 닿는 바이트다
	Orphans int  // 격리본(orphan/) 수
	Held    bool // 비밀 꼴이라 열람에서 뺀 보관본(held/)이 있다
}

// Any 는 어느 자리에든 바이트가 있는가다.
func (p Presence) Any() bool { return p.Placed || p.Orphans > 0 || p.Held }

// purgePlaces 는 sha 의 세 보관 자리다: 부모 마디(뿌리 아래 상대)와 그 안의 이름 고르기.
func purgePlaces(sha string) (placed, orphan, held []string) {
	return []string{"sha256", sha[0:2], sha[2:4]}, []string{"orphan"}, []string{heldDir}
}

// Presence 는 sha 의 바이트가 어디에 있나를 잰다(읽기 - 아무것도 안 바꾼다). 이번 기동의 거부 집합에 든 sha 도 제자리 파일이 있으면
// Placed 다(열람은 막혀도 지울 바이트는 있다). 세 자리 중 하나라도 부모 마디가 링크 · 디렉토리 아님이면 ErrUnsafePlace 다.
func (v *Volume) Presence(sha string) (Presence, error) {
	names, err := v.purgeNames(sha)
	if err != nil {
		return Presence{}, err
	}
	var p Presence
	for _, rel := range names {
		ok, err := regularAt(filepath.Join(v.root, filepath.FromSlash(rel)))
		switch {
		case err != nil:
			return Presence{}, err
		case !ok:
		case strings.HasPrefix(rel, "sha256/"):
			p.Placed = true
		case strings.HasPrefix(rel, "orphan/"):
			p.Orphans++
		default:
			p.Held = true
		}
	}
	return p, nil
}

// MarkPurged 는 자리의 PURGED 에 sha 한 줄을 덧붙이고 굳힌다(줄 하나를 한 번의 쓰기로 - O_APPEND 라 동시 쓰기와 안 섞인다). 원장 행을 지우기
// 전에 부른다 - 실패하면 아무것도 안 지운다. 같은 sha 가 여러 번 적혀도 된다.
func (v *Volume) MarkPurged(sha string) error {
	if !ValidSHA(sha) {
		return ErrBadSHA
	}
	p := filepath.Join(v.root, purgedFile)
	_, statErr := os.Lstat(p)
	f, err := os.OpenFile(p, os.O_WRONLY|os.O_APPEND|os.O_CREATE|openNoFollow, 0o600)
	if err != nil {
		return err
	}
	if fi, err := f.Stat(); err != nil || !fi.Mode().IsRegular() {
		_ = f.Close()
		return fmt.Errorf("%s 가 일반 파일이 아니다: %w", purgedFile, ErrUnsafePlace)
	}
	if _, err := f.WriteString(sha + "\n"); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if errors.Is(statErr, fs.ErrNotExist) {
		return syncDir(v.root)
	}
	return nil
}

// Purge 는 sha 의 바이트를 세 자리에서 모두 지우고 지운 디렉토리를 굳힌다(되돌릴 수 없다 - 실수로 올린 비밀을 지우는 길이다). 없는 자리는
// 건너뛴다(다시 불러도 된다). 부모 마디가 링크 · 디렉토리 아님이면 아무것도 안 지우고 ErrUnsafePlace 다. 하나라도 못 지우거나 못 굳혔으면
// 오류다 - 부른 쪽은 「행은 지웠고 바이트가 남았다」를 알리고, 같은 지우기를 다시 부르면 남은 자리만 지운다.
func (v *Volume) Purge(sha string) error {
	names, err := v.purgeNames(sha)
	if err != nil {
		return err
	}
	root, err := os.OpenRoot(v.root)
	if err != nil {
		return err
	}
	defer root.Close()
	for _, rel := range names {
		// os.Root 는 마디가 링크여도 뿌리 밖으로 안 나가고, 끝 마디가 링크면 링크 이름만 지운다(가리키는 곳을 안 따라간다).
		if err := root.Remove(filepath.FromSlash(rel)); err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			return err
		}
		if err := syncDir(filepath.Join(v.root, filepath.FromSlash(path.Dir(rel)))); err != nil {
			return err
		}
	}
	v.denied.Delete(sha) // 지운 바이트는 거부할 것이 없다(다시 올라오면 그 올리기의 판정을 탄다)
	return nil
}

// purgeNames 는 sha 가 세 자리에 가질 수 있는 이름(뿌리 아래 상대, / 구분)이다 - 부모 마디를 먼저 잰다. 부모가 없는 자리는 이름이 없다.
// 격리본은 그 디렉토리를 읽어 고른다(DropOrphans 와 같은 이름 꼴 <sha>-*).
func (v *Volume) purgeNames(sha string) ([]string, error) {
	if !ValidSHA(sha) {
		return nil, ErrBadSHA
	}
	placed, orphan, held := purgePlaces(sha)
	var names []string
	for _, dir := range [][]string{placed, orphan, held} {
		ok, err := v.dirsUnder(dir...)
		if err != nil {
			return nil, err
		}
		if !ok {
			continue
		}
		base := strings.Join(dir, "/")
		switch dir[0] {
		case "sha256", heldDir:
			names = append(names, base+"/"+sha)
		default:
			ents, err := readDir(filepath.Join(v.root, base))
			if err != nil {
				return nil, err
			}
			for _, e := range ents {
				if strings.HasPrefix(e.Name(), sha+"-") {
					names = append(names, base+"/"+e.Name())
				}
			}
		}
	}
	return names, nil
}

// orphansOf 는 sha 의 격리본 경로다(DropOrphans 가 쓴다 - purgeNames 와 같은 이름 꼴).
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
