package blob

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/kweiza/flightdeck/internal/durable"
)

// 저장된 바이트의 비밀 꼴 훑기(설계 「첨부」의 「이미 저장된 비밀 꼴」). 올리기 판정(SecretHead)이 생기기 전에 저장된 키 파일을 열람에서
// 뺀다: 제자리 · 격리본의 머리만 읽어 **같은** SecretHead 로 재고, 걸린 바이트를 held/ 로 옮긴다. HEAD · 내려받기 · 본문 안 읽는 200 은
// 모두 제자리(sha256/)만 보므로 옮기는 것 하나로 세 길이 함께 닫힌다 - 원장에 상태를 두지 않는다(스키마 변경 없음). 격리본(orphan/)도
// 훑는다: 행이 다시 생기면(덤프 되살리기) RestoreOrphan 이 제자리로 되돌리는 길이 있어서다. 지우지 않는다 - 되돌릴 수 없는 일은 운영자가
// 한다(README 「첨부」).
//
// 「한 번도 안 나간다」의 갈래: 옮겼으면 제자리에 없다. 머리를 못 읽었거나 판정했는데 못 옮겼으면 이번 기동의 거부 집합(place.go)에 넣어
// Open · Stat · RestoreOrphan 이 없는 것으로 본다. 이름 규칙(링크를 안 따라감)도 열람과 같다 - 열람이 닿는 바이트는 훑기도 닿는다.
// 대소문자를 가리지 않는 볼륨에서는 정규형이 아닌 철자(대문자 hex)도 Open 이 닿으므로 훑기는 철자를 접어 같은 기준으로 잰다.

const (
	heldDir         = "held"
	secretScanMark  = "SECRETSCAN"
	secretScanBatch = 500
	scanMarkMax     = 64 // 표지 파일을 읽는 상한(판 한 줄)
)

// FailKind 는 바이트 하나의 훑기 실패 종류다(운영자 기록의 kind).
type FailKind string

const (
	FailPerm FailKind = "권한"    // 머리를 못 읽었다(권한)
	FailIO   FailKind = "입출력"   // 머리를 못 읽었다(그 밖)
	FailMove FailKind = "이동"    // 비밀 꼴인데 held/ 로 못 옮겼다 - 거부 집합에 넣었다
	FailSync FailKind = "fsync" // 옮겼거나 훑은 디렉토리를 못 굳혔다
)

// SecretScan 은 ScanSecrets 한 번의 셈이다(sha · 이름 · 내용은 싣지 않는다).
type SecretScan struct {
	Skipped bool  // 볼륨의 표지가 이 판(SecretScanRev)이라 훑지 않았다
	Scanned int   // 머리를 잰 파일 수(제자리 + 격리본)
	Held    int   // 비밀 꼴이라 held/ 로 옮긴 sha 수(같은 sha 의 제자리 · 격리본은 하나로 센다) - 도중에 멈춰도 그때까지의 수다
	Failed  int   // 실패 수(FailKind) - 하나라도 있으면 표지를 안 적는다(다음 기동이 다시 훑는다)
	MarkErr error // 다 훑었는데 표지를 못 적었다(경로 없는 까닭) - 볼륨은 써도 되고, 다음 기동이 다시 훑는다
}

// ScanError 는 훑기를 끝까지 못 간 까닭이다(디렉토리를 못 읽었다 등). Error 에 원문 경로가 없다 - 단계와 까닭만.
type ScanError struct {
	Stage string
	Err   error
}

func (e *ScanError) Error() string {
	return "비밀 꼴 훑기 - " + e.Stage + ": " + pathless(e.Err).Error()
}
func (e *ScanError) Unwrap() error { return e.Err }

// 시험의 끼움 자리다(운영은 그대로): 파일 하나를 재기 직전 · 머리 판정 · 표지 쓰기.
var (
	scanSeam    func(sha string)
	scanHead    = headIsSecret
	replaceFile = durable.ReplaceFile
)

// ScanSecrets 는 볼륨의 바이트를 한 번 훑어 머리가 비밀 꼴(SecretHead)인 것을 held/ 로 옮긴다. 볼륨 표지(SECRETSCAN)가 이 판이면 아무것도
// 안 한다 - 0.95.5 뒤의 올리기는 저장 전에 같은 판정을 지나므로 한 판에 한 번 다 훑으면 된다. 파일마다 앞 HeadScanLen 만 읽고, 디렉토리는
// 하나씩(격리본은 묶음씩) 읽는다. 파일마다 ctx 를 본다 - 취소되면 ctx.Err() 로 돌아오고 표지를 안 적는다(옮긴 것은 그대로다). 디렉토리를
// 못 읽으면 *ScanError 다. 파일 하나의 실패는 onFail(sha, 종류)로 알리고 계속한다(디렉토리 fsync 실패는 sha 가 빈 글).
//
// 표지를 적기 전에 훑은 디렉토리 · orphan/ · held/ 를 모두 다시 굳힌다 - 앞 회차의 옮기기 뒤 fsync 가 실패했어도 표지가 그것을 덮지 않게.
// 이 볼륨을 쓰는 다른 일(올리기 · 쓸기 · 열람)이 없을 때 부른다 - 서비스는 연 볼륨을 내놓기 전에 부른다.
func (v *Volume) ScanSecrets(ctx context.Context, onFail func(sha string, kind FailKind)) (SecretScan, error) {
	s := &secretScanner{v: v, ctx: ctx, onFail: onFail, held: map[string]struct{}{}}
	err := s.run()
	s.r.Held = len(s.held)
	return s.r, err
}

type secretScanner struct {
	v      *Volume
	ctx    context.Context
	onFail func(string, FailKind)
	held   map[string]struct{}
	r      SecretScan
}

func (s *secretScanner) run() error {
	current, err := s.v.scanMarkCurrent()
	if err != nil {
		return &ScanError{"표지 읽기", err}
	}
	if current {
		s.r.Skipped = true
		return nil
	}
	if err := s.v.dropMarkTemps(); err != nil {
		return &ScanError{"표지 임시 파일 치우기", err}
	}
	if err := s.placed(); err != nil {
		return err
	}
	if err := s.orphans(); err != nil {
		return err
	}
	for _, d := range []string{heldDir, "orphan", "sha256"} {
		s.sync(filepath.Join(s.v.root, d))
	}
	if s.r.Failed > 0 {
		return nil
	}
	if err := s.ctx.Err(); err != nil {
		return err
	}
	if err := replaceFile(filepath.Join(s.v.root, secretScanMark), []byte(SecretScanRev+"\n")); err != nil {
		s.r.MarkErr = pathless(err)
	}
	return nil
}

// placed 는 sha256/ 아래를 훑는다. 갈래 이름 · 파일 이름은 철자를 접어 본다(대소문자를 가리지 않는 볼륨에서 Open 이 닿는 철자). 링크
// 디렉토리 · 링크 파일은 건너뛴다(Open 도 안 닿는다).
func (s *secretScanner) placed() error {
	base := filepath.Join(s.v.root, "sha256")
	top, err := readDir(base)
	if err != nil {
		return &ScanError{"sha256 읽기", err}
	}
	for _, a := range top {
		if !a.IsDir() || !isHex2(a.Name()) {
			continue
		}
		mid, err := readDir(filepath.Join(base, a.Name()))
		if err != nil {
			return &ScanError{"sha256 갈래 읽기", err}
		}
		for _, b := range mid {
			if !b.IsDir() || !isHex2(b.Name()) {
				continue
			}
			dir := filepath.Join(base, a.Name(), b.Name())
			leaf, err := readDir(dir)
			if err != nil {
				return &ScanError{"sha256 갈래 읽기", err}
			}
			pre := strings.ToLower(a.Name() + b.Name())
			for _, e := range leaf {
				sha := strings.ToLower(e.Name())
				if !ValidSHA(sha) || !e.Type().IsRegular() || sha[0:4] != pre {
					continue
				}
				if err := s.one(filepath.Join(dir, e.Name()), sha); err != nil {
					return err
				}
			}
			s.sync(dir)
		}
		s.sync(filepath.Join(base, a.Name()))
	}
	return nil
}

// orphans 는 orphan/ 을 묶음씩 읽어 훑는다(전체 목록을 메모리에 올리지 않는다).
func (s *secretScanner) orphans() error {
	d, err := os.Open(filepath.Join(s.v.root, "orphan"))
	if err != nil {
		return &ScanError{"orphan 읽기", err}
	}
	defer d.Close()
	for {
		ents, err := d.ReadDir(secretScanBatch)
		for _, e := range ents {
			sha, _, ok := strings.Cut(e.Name(), "-")
			if !ok || !ValidSHA(sha) || !e.Type().IsRegular() {
				continue
			}
			if err := s.one(filepath.Join(s.v.root, "orphan", e.Name()), sha); err != nil {
				return err
			}
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return &ScanError{"orphan 읽기", err}
		}
	}
}

// one 은 파일 p(sha)의 머리를 재고 비밀 꼴이면 held/<sha> 로 옮긴다. 못 재거나 못 옮기면 거부 집합에 넣는다. 취소만 오류로 낸다.
func (s *secretScanner) one(p, sha string) error {
	if scanSeam != nil {
		scanSeam(sha)
	}
	if err := s.ctx.Err(); err != nil {
		return err
	}
	secret, err := scanHead(p)
	if err != nil {
		s.v.deny(sha)
		kind := FailIO
		if errors.Is(err, fs.ErrPermission) {
			kind = FailPerm
		}
		s.fail(sha, kind)
		return nil
	}
	s.r.Scanned++
	if !secret {
		return nil
	}
	switch err := s.v.hold(p, sha); {
	case err == nil:
		s.held[sha] = struct{}{}
	case stageOf(err) == moveSync: // 옮겼다 - 원래 이름은 없다. 굳히기만 못 했다
		s.held[sha] = struct{}{}
		s.fail(sha, FailSync)
	default:
		s.v.deny(sha)
		s.fail(sha, FailMove)
	}
	return nil
}

func (s *secretScanner) sync(dir string) {
	if err := syncDir(dir); err != nil {
		s.fail("", FailSync)
	}
}

func (s *secretScanner) fail(sha string, kind FailKind) {
	s.r.Failed++
	if s.onFail != nil {
		s.onFail(sha, kind)
	}
}

// isHex2 는 두 글자 hex(대소문자 무관)인가다.
func isHex2(name string) bool {
	if len(name) != 2 {
		return false
	}
	for _, c := range strings.ToLower(name) {
		if !('0' <= c && c <= '9' || 'a' <= c && c <= 'f') {
			return false
		}
	}
	return true
}

// headIsSecret 은 파일 p 의 앞 min(크기, HeadScanLen) 바이트를 다 읽어 SecretHead 로 잰다(링크는 안 따라간다).
func headIsSecret(p string) (bool, error) {
	f, fi, err := openRegular(p)
	if err != nil {
		return false, err
	}
	defer f.Close()
	head := make([]byte, min(fi.Size(), int64(HeadScanLen)))
	if _, err := io.ReadFull(f, head); err != nil {
		return false, err
	}
	return SecretHead(head), nil
}

// hold 는 p 를 held/<sha> 로 옮긴다. held/<sha> 가 이미 있으면(같은 sha 의 제자리 · 격리본 · 하드 링크) 덮지 않고 p 이름만 지운다 - 보관본은
// 하나로 족하고, 지우는 것은 같은 sha 의 사본 이름이다. 보관 자리가 일반 파일이 아니면(디렉토리 · 링크) 못 옮긴 것이다.
func (v *Volume) hold(p, sha string) error {
	dst := filepath.Join(v.root, heldDir, sha)
	fi, err := os.Lstat(dst)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return moveSynced(p, dst)
	case err != nil:
		return &moveError{moveRename, err}
	case !fi.Mode().IsRegular():
		return &moveError{moveRename, errors.New("보관 자리가 일반 파일이 아니다")}
	}
	if err := os.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return &moveError{moveRename, err}
	}
	if err := syncDir(filepath.Dir(p)); err != nil {
		return &moveError{moveSync, err}
	}
	return nil
}

// scanMarkCurrent 는 표지가 이 판인가다. 표지는 크기를 묶은 일반 파일로만 읽는다 - 없음 · 링크 · 일반 파일 아님 · 너무 큼은 「아니다」
// (다시 훑는다).
func (v *Volume) scanMarkCurrent() (bool, error) {
	f, _, err := openRegular(filepath.Join(v.root, secretScanMark))
	if errors.Is(err, ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, scanMarkMax+1))
	if err != nil {
		return false, err
	}
	return len(b) <= scanMarkMax && strings.TrimSpace(string(b)) == SecretScanRev, nil
}

// dropMarkTemps 는 표지를 쓰다 죽어 남은 임시 파일(durable.IsReplaceTemp)을 치운다. 지우기 실패는 넘어간다(다음 훑기가 다시 치운다).
func (v *Volume) dropMarkTemps() error {
	ents, err := os.ReadDir(v.root)
	if err != nil {
		return err
	}
	for _, e := range ents {
		if durable.IsReplaceTemp(e.Name(), secretScanMark) {
			_ = os.Remove(filepath.Join(v.root, e.Name()))
		}
	}
	return nil
}

// Held 는 sha 의 바이트가 비밀 꼴이라 열람에서 빠졌는가다(held/ 에 있거나 이번 기동의 거부 집합에 있다). 내려받기의 404 기록을 가르는
// 데만 쓴다.
func (v *Volume) Held(sha string) bool {
	if !ValidSHA(sha) {
		return false
	}
	if v.isDenied(sha) {
		return true
	}
	fi, err := os.Lstat(filepath.Join(v.root, heldDir, sha))
	return err == nil && fi.Mode().IsRegular()
}
