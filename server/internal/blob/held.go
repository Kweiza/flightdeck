package blob

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// 저장된 바이트의 비밀 꼴 훑기(설계 「첨부」의 「이미 저장된 비밀 꼴」). 올리기 판정(SecretHead)이 생기기 전에 저장된 키 파일을 열람에서
// 뺀다: 제자리 · 격리본의 머리만 읽어 **같은** SecretHead 로 재고, 걸린 바이트를 held/ 로 옮긴다. HEAD · 내려받기 · 본문 안 읽는 200 은
// 모두 제자리(sha256/)만 보므로 옮기는 것 하나로 세 길이 함께 닫힌다 - 원장에 상태를 두지 않는다(스키마 변경 없음). 격리본(orphan/)도
// 훑는다: 행이 다시 생기면(덤프 되살리기) RestoreOrphan 이 제자리로 되돌리는 길이 있어서다. 지우지 않는다 - 되돌릴 수 없는 일은 운영자가
// 한다(README 「첨부」).

const (
	heldDir         = "held"
	secretScanMark  = "SECRETSCAN"
	secretScanBatch = 500
)

// SecretScan 은 ScanSecrets 한 번의 셈이다(sha · 이름 · 내용은 싣지 않는다 - 운영자가 보는 것은 수뿐이다).
type SecretScan struct {
	Skipped bool // 볼륨의 표지가 이 판(SecretScanRev)이라 훑지 않았다
	Scanned int  // 머리를 잰 바이트 수(제자리 + 격리본)
	Held    int  // 머리가 비밀 꼴이라 held/ 로 옮긴 수
	Failed  int  // 머리를 못 읽었거나 못 옮긴 수 - 하나라도 있으면 표지를 안 적는다(다음 기동이 다시 훑는다)
}

// ScanSecrets 는 볼륨의 바이트를 한 번 훑어 머리가 비밀 꼴(SecretHead)인 것을 held/ 로 옮긴다. 볼륨 표지(SECRETSCAN)가 이 판이면 아무것도
// 안 한다 - 0.95.5 뒤의 올리기는 저장 전에 같은 판정을 지나므로 한 판에 한 번 다 훑으면 된다. 바이트마다 앞 HeadScanLen 만 읽는다(큰
// 볼륨도 파일 수에 비례한다). ctx 는 디렉토리 · 묶음(Walk) · 격리본마다 본다 - 취소되면 ctx.Err() 로 돌아오고 표지를 안 적는다(옮긴 것은 그대로다, 옮기기는
// 바이트마다 rename 하나라 반쯤 옮긴 꼴이 없다). 디렉토리를 못 읽으면 오류다. 바이트 하나의 실패는 Failed 로 세고 계속한다.
//
// 이 볼륨을 쓰는 다른 일(올리기 · 쓸기 · 열람)이 없을 때 부른다 - 서비스는 연 볼륨을 내놓기 전에 부른다.
func (v *Volume) ScanSecrets(ctx context.Context) (SecretScan, error) {
	var r SecretScan
	b, err := os.ReadFile(filepath.Join(v.root, secretScanMark))
	switch {
	case err == nil && strings.TrimSpace(string(b)) == SecretScanRev:
		r.Skipped = true
		return r, nil
	case err != nil && !errors.Is(err, fs.ErrNotExist):
		return r, err
	}
	if err := v.Walk(ctx, secretScanBatch, func(shas []string) error {
		for _, sha := range shas {
			v.scanOne(&r, v.path(sha), sha)
		}
		return nil
	}); err != nil {
		return r, err
	}
	orphans, err := v.Orphans()
	if err != nil {
		return r, err
	}
	for _, o := range orphans {
		if err := ctx.Err(); err != nil {
			return r, err
		}
		v.scanOne(&r, filepath.Join(v.root, "orphan", o.name), o.SHA)
	}
	if r.Failed > 0 {
		return r, nil
	}
	return r, v.writeScanMark()
}

// scanOne 은 p 의 머리를 재고 비밀 꼴이면 held/<sha> 로 옮긴다.
func (v *Volume) scanOne(r *SecretScan, p, sha string) {
	secret, err := headIsSecret(p)
	if err != nil {
		r.Failed++
		return
	}
	r.Scanned++
	if !secret {
		return
	}
	if err := v.hold(p, sha); err != nil {
		r.Failed++
		return
	}
	r.Held++
}

// headIsSecret 은 파일 p 의 앞 min(크기, HeadScanLen) 바이트를 다 읽어 SecretHead 로 잰다.
func headIsSecret(p string) (bool, error) {
	f, err := os.Open(p)
	if err != nil {
		return false, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return false, err
	}
	if !fi.Mode().IsRegular() {
		return false, ErrNotFound
	}
	head := make([]byte, min(fi.Size(), int64(HeadScanLen)))
	if _, err := io.ReadFull(f, head); err != nil {
		return false, err
	}
	return SecretHead(head), nil
}

// hold 는 p 를 held/<sha> 로 옮기고 두 디렉토리를 굳힌다. 같은 sha 가 이미 있으면 갈음한다(같은 sha 다).
func (v *Volume) hold(p, sha string) error {
	return moveSynced(p, filepath.Join(v.root, heldDir, sha))
}

// writeScanMark 는 이 판을 표지로 원자적으로 적는다(임시 파일 · fsync · rename · 디렉토리 fsync). 판이 오르면 갈음하므로 link 가 아니라
// rename 이다.
func (v *Volume) writeScanMark() error {
	f, err := os.CreateTemp(v.root, "."+secretScanMark+"-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	if _, err := f.WriteString(SecretScanRev + "\n"); err != nil {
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
	if err := os.Rename(tmp, filepath.Join(v.root, secretScanMark)); err != nil {
		return err
	}
	return syncDir(v.root)
}

// Held 는 sha 의 바이트가 비밀 꼴이라 열람에서 빠졌는가다(ScanSecrets 가 옮겼다). 내려받기의 404 기록을 가르는 데만 쓴다.
func (v *Volume) Held(sha string) bool {
	if !ValidSHA(sha) {
		return false
	}
	fi, err := os.Stat(filepath.Join(v.root, heldDir, sha))
	return err == nil && fi.Mode().IsRegular()
}
