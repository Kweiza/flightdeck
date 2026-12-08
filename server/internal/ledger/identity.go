package ledger

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/kweiza/flightdeck/internal/durable"
	"github.com/kweiza/flightdeck/internal/store"
)

// IdentityFile 은 백업 자리의 정체 표지다: 이 자리에 백업을 쓰는 원장의 식별 한 줄(store.LedgerID - 첨부 볼륨의 LEDGER 와 같은
// 값 · 같은 이름). 데이터 파일이 아니다 - Encode 가 내지 않으므로 Write 도 저널도 건드리지 않는다.
const IdentityFile = "LEDGER"

var (
	// ErrForeign 은 그 자리가 다른 원장의 백업이라는 뜻이다(표지가 다르거나, 표지 없는 자리에 이 원장에 없는 판단이 있다).
	ErrForeign = errors.New("이 자리는 다른 원장의 백업이다")
	// ErrUnmarked 는 표지 없이 비어 있지 않은데 어느 원장의 것인지 잴 판단 파일이 없다는 뜻이다.
	ErrUnmarked = errors.New("표지 없이 비어 있지 않아 어느 원장의 자리인지 모른다")
)

// claimRemedy 는 거절 문구의 처방이다. 식별 값은 싣지 않는다(/healthz 의 detail 로 나간다).
const claimRemedy = "쓰지 않았다. 이 서버의 백업은 FD_LEDGER 로 다른 자리에 두거나, 이 자리가 정말 이 원장의 것이면 " +
	IdentityFile + " 를 지워 다시 재게 하라"

// ClaimDir 는 dir 이 이 원장(ledgerID)의 백업 자리인지 판정하고, 처음 쓰는 자리면 표지를 적는다. 거절이면 dir 에 아무것도 안 쓴다
// (빈 디렉토리 만들기 말고는). d 는 이 회차가 읽은 원장이다 - 표지 없는 자리를 이어받을지 잴 때만 쓴다.
//
// ★ 왜. 컨테이너 밖 serve 의 기본 자리(홈 아래)는 운영 컨테이너가 묶은 자리와 같을 수 있다 - 시험 원장의 회차가 운영 백업을 덮고
// 저널에 커밋한다. 자리 이름이 아니라 「이 자리가 누구 것인가」를 쓰기 전에 잰다.
//
// ★ 표지는 자동으로 바꾸지 않는다. 다른 원장으로 되살린 판(다른 클러스터)은 사람이 표지를 지워야 이어 쓴다.
//
// ★ 표지 없는 자리(이 표지가 생기기 전의 백업)는 판단으로 잰다: 판단은 추가 전용이고(judgment_no_delete) id 는 ULID 라, 자리의
// 판단이 하나도 빠짐없이 이 원장에 있으면 같은 원장의 앞선 백업이다. 받아들인 예외: 그 원장의 덤프로 되살린 다른 원장도 이것을
// 지난다 - 그때는 원래 원장이 다음에 표지를 재며 ErrForeign 으로 드러난다.
func ClaimDir(dir, ledgerID string, d store.LedgerDump) error {
	if strings.TrimSpace(ledgerID) == "" {
		return errors.New("원장 식별이 비었다 - 백업 자리의 주인을 잴 수 없어 쓰지 않는다")
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("원장 디렉토리 생성 실패(%q): %w", clip(dir, 200), err)
	}
	have, err := readIdentity(dir)
	switch {
	case err == nil:
		return matchIdentity(have, ledgerID)
	case !errors.Is(err, fs.ErrNotExist):
		return err
	}
	if err := adoptable(dir, d); err != nil {
		return err
	}
	// 동시에 다른 원장이 먼저 붙였으면 link 가 실패한다 - 어느 쪽이든 다시 읽어 맞댄 값이 판정이다.
	if err := durable.CreateOnce(dir, IdentityFile, []byte(ledgerID+"\n")); err != nil && !errors.Is(err, fs.ErrExist) {
		return fmt.Errorf("백업 자리 표지를 못 적었다(%q): %w", clip(dir, 200), err)
	}
	have, err = readIdentity(dir)
	if err != nil {
		return err
	}
	return matchIdentity(have, ledgerID)
}

// readIdentity 는 표지 값이다. 없으면 fs.ErrNotExist 를 감싼 오류다.
func readIdentity(dir string) (string, error) {
	b, err := os.ReadFile(filepath.Join(dir, IdentityFile))
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return "", err
		}
		return "", fmt.Errorf("백업 자리 표지를 못 읽었다: %w", err)
	}
	return strings.TrimSpace(string(b)), nil
}

// matchIdentity 는 표지 값과 이 원장의 식별을 맞댄다. 순수 함수다.
func matchIdentity(have, want string) error {
	if have != want {
		return fmt.Errorf("%w(표지 %s) - %s", ErrForeign, IdentityFile, claimRemedy)
	}
	return nil
}

// adoptable 은 표지 없는 dir 을 이 원장 것으로 적어도 되는지 잰다: 비었거나(표지 · 그 임시 파일만), 자리의 판단이 전부 이 원장에 있다.
func adoptable(dir string, d store.LedgerDump) error {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return fmt.Errorf("원장 디렉토리를 못 읽었다(%q): %w", clip(dir, 200), err)
	}
	// 표지 자신 · 그 임시 파일은 빈 자리로 센다 - 동시에 붙이는 다른 원장의 것이 이 사이에 보일 수 있고, 그 판정은 붙이기 뒤
	// 다시 읽어 맞대기가 한다.
	empty := true
	for _, e := range ents {
		if n := e.Name(); n != IdentityFile && !strings.HasPrefix(n, "."+IdentityFile+"-") {
			empty = false
			break
		}
	}
	if empty {
		return nil
	}
	theirs, err := readLines[store.LedgerJudgment](dir, judgmentsFile)
	if err != nil {
		return fmt.Errorf("%w(%v) - %s", ErrUnmarked, err, claimRemedy)
	}
	if n := missingJudgments(theirs, d.Judgments); n > 0 {
		return fmt.Errorf("%w(이 원장에 없는 판단 %d건) - %s", ErrForeign, n, claimRemedy)
	}
	return nil
}

// missingJudgments 는 theirs 가운데 ours 에 id 가 없는 판단 수다. 순수 함수다.
func missingJudgments(theirs, ours []store.LedgerJudgment) int {
	have := make(map[string]struct{}, len(ours))
	for _, j := range ours {
		have[j.ID] = struct{}{}
	}
	n := 0
	for _, j := range theirs {
		if _, ok := have[j.ID]; !ok {
			n++
		}
	}
	return n
}
