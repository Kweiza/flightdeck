package ledger

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"

	"github.com/kweiza/flightdeck/internal/durable"
	"github.com/kweiza/flightdeck/internal/ledgermark"
	"github.com/kweiza/flightdeck/internal/store"
)

// Spot 은 백업 자리다. Named 는 사람이 FD_LEDGER 로 정한 자리인가다(운영 컨테이너는 compose 가 FD_LEDGER=/ledger 로 정한다).
// 표지 없는 옛 백업을 이어받는 것은 정한 자리에서만이다(ClaimDir).
type Spot struct {
	Dir   string
	Named bool
}

var (
	// ErrForeign 은 그 자리가 다른 원장의 백업이라는 뜻이다(표지가 다르거나, 표지 없는 자리에 이 원장에 없는 판단이 있다).
	ErrForeign = errors.New("이 자리는 다른 원장의 백업이다")
	// ErrUnproven 은 표지 없이 비어 있지 않은데 판단 파일이 없거나 비어 소유 근거가 없다는 뜻이다.
	ErrUnproven = errors.New("표지 없이 비어 있지 않고 판단 파일이 없거나 비어 이 원장의 자리라는 근거가 없다")
	// ErrImplicit 는 FD_LEDGER 로 정하지 않은 기본 자리가 표지 없이 비어 있지 않다는 뜻이다 - 이어받지 않는다.
	ErrImplicit = errors.New("FD_LEDGER 로 정하지 않은 기본 자리가 표지 없이 비어 있지 않아 이어받지 않는다")
)

// 처방 문구다. 원장 식별 · DB 이름 · 접속 URL 을 싣지 않는다(/healthz 의 detail 로 나간다). 운영 컨테이너는 호스트 쪽 이름
// FD_LEDGER_HOST 로, 컨테이너 밖 serve 는 FD_LEDGER 로 자리를 정한다.
const (
	moveAway  = "이 서버의 백업은 다른 자리에 둔다(운영 컨테이너는 FD_LEDGER_HOST, 컨테이너 밖 fd serve 는 FD_LEDGER)"
	stopFirst = "그 자리를 쓰는 모든 서버를 먼저 멈춘 뒤"

	remedyMismatch = "표지(" + ledgermark.File + ")가 다른 원장의 것이라 쓰지 않았다. " + moveAway + ". 이 원장을 다른 클러스터로 " +
		"되살렸거나, 표지가 생기기 전에 다른 원장이 이 자리를 먼저 잡아 파일을 덮은 경우(그 전 이력은 journal.git 에 남아 있다)라면 " +
		stopFirst + " 자리의 파일 · 저널을 점검하고 " + ledgermark.File + " 를 지워 다시 재게 한다"
	remedyForeign  = "표지 없는 이 자리에 이 원장에 없는 판단이 있어 다른 원장의 백업으로 보고 쓰지 않았다. " + moveAway
	remedyUnproven = "쓰지 않았다. " + moveAway + ". 이 원장의 자리가 맞으면 " + stopFirst + " 자리의 내용을 다른 곳으로 옮겨 " +
		"비운다(빈 자리는 이 원장 것으로 표지를 적는다)"
	remedyImplicit = "운영 컨테이너가 같은 자리를 묶었을 수 있어 쓰지 않았다. 컨테이너 밖 fd serve 는 FD_LEDGER 로 다른 자리를 " +
		"정한다. 이 자리가 정말 이 서버의 것이면 FD_LEDGER 에 이 경로를 적어 다시 띄운다(정한 자리는 판단이 전부 이 원장에 있을 때 이어받는다)"
)

// syncDir 는 디렉토리 굳히기다(시험이 실패를 넣는 자리).
var syncDir = durable.SyncDir

// ClaimDir 는 s.Dir 이 이 원장(ledgerID)의 백업 자리인지 판정하고, 처음 쓰는 자리면 표지를 적는다. 통과하면 디렉토리를 굳힌 뒤
// 돌아온다. 거절이면 자리에 아무것도 안 쓴다(빈 디렉토리 만들기 말고는). d 는 이 회차가 읽은 원장이다 - 표지 없는 자리를 이어받을지
// 잴 때만 쓴다.
//
// ★ 왜. 컨테이너 밖 serve 의 기본 자리(홈 아래)는 운영 컨테이너가 묶은 자리와 같을 수 있다 - 시험 원장의 회차가 운영 백업을 덮고
// 저널에 커밋한다. 자리 이름이 아니라 「이 자리가 누구 것인가」를 쓰기 전에 잰다. 표지는 자동으로 바꾸지 않는다.
//
// ★ 표지 없는 비어 있지 않은 자리(이 표지가 생기기 전의 백업)는 **정한 자리(Named)에서만** 이어받는다. 판단은 추가 전용이고
// (judgment_no_delete) id 는 ULID 라, 자리의 판단이 하나 이상이고 하나도 빠짐없이 이 원장에 있으면 같은 원장의 앞선 백업이다.
// 기본 자리는 이어받지 않는다 - 시험 serve 가 운영보다 먼저 떠도 운영 자리를 못 잡는다(운영 컨테이너는 FD_LEDGER 를 정한다).
// 남는 경우는 정한 자리끼리다: 사람이 FD_LEDGER 를 운영 자리로 겨눈 다른 원장은 판단 검사에서 서고, 그 원장의 덤프로 되살린 다른
// 원장은 그것도 지나 표지를 먼저 적을 수 있다. 그때 덮인 것은 파일이고 그 전 이력은 저널에 남으며, 원래 원장은 다음 회차에
// ErrForeign 으로 크게 선다(remedyMismatch 가 그 경우를 말한다).
func ClaimDir(s Spot, ledgerID string, d store.LedgerDump) error {
	if strings.TrimSpace(ledgerID) == "" {
		return errors.New("원장 식별이 비었다 - 백업 자리의 주인을 잴 수 없어 쓰지 않는다")
	}
	if err := os.MkdirAll(s.Dir, 0o755); err != nil {
		return fmt.Errorf("원장 디렉토리 생성 실패(%q): %w", clip(s.Dir, 200), err)
	}
	present, err := ledgermark.Check(s.Dir, ledgerID)
	if !present && err == nil {
		if err := adoptable(s, d); err != nil {
			return err
		}
		// 동시에 다른 원장이 먼저 붙였으면 link 가 실패한다 - 어느 쪽이든 다시 읽어 맞댄 값이 판정이다.
		if cerr := ledgermark.Create(s.Dir, ledgerID); cerr != nil && !errors.Is(cerr, fs.ErrExist) {
			return fmt.Errorf("백업 자리 표지를 못 적었다(%q): %w", clip(s.Dir, 200), cerr)
		}
		_, err = ledgermark.Check(s.Dir, ledgerID)
	}
	if mis := (*ledgermark.MismatchError)(nil); errors.As(err, &mis) {
		return fmt.Errorf("%w - %s", ErrForeign, remedyMismatch)
	}
	if err != nil {
		return fmt.Errorf("백업 자리(%q): %w", clip(s.Dir, 200), err)
	}
	// ★ 표지가 맞는 회차마다 쓰기 전에 디렉토리를 굳힌다 - 표지 이름이 아직 디스크에 안 굳은 채로 데이터 · 저널을 쌓지 않는다.
	if err := syncDir(s.Dir); err != nil {
		return fmt.Errorf("백업 자리를 굳히지 못했다(디렉토리 fsync, %q): %w", clip(s.Dir, 200), err)
	}
	return nil
}

// adoptable 은 표지 없는 자리를 이 원장 것으로 적어도 되는지 잰다: 비었거나(표지 · 그 임시 파일 · 숨김 잡파일만), 정한 자리이고
// 판단이 하나 이상이며 전부 이 원장에 있다.
func adoptable(s Spot, d store.LedgerDump) error {
	ents, err := os.ReadDir(s.Dir)
	if err != nil {
		return fmt.Errorf("원장 디렉토리를 못 읽었다(%q): %w", clip(s.Dir, 200), err)
	}
	if isEmptySpot(ents) {
		return nil
	}
	if !s.Named {
		return fmt.Errorf("%w - %s", ErrImplicit, remedyImplicit)
	}
	theirs, err := readLines[store.LedgerJudgment](s.Dir, judgmentsFile)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("백업 자리의 판단 파일을 못 읽었다(%q): %w", clip(s.Dir, 200), err)
	}
	if len(theirs) == 0 {
		return fmt.Errorf("%w - %s", ErrUnproven, remedyUnproven)
	}
	if missingJudgments(theirs, d.Judgments) > 0 {
		return fmt.Errorf("%w - %s", ErrForeign, remedyForeign)
	}
	return nil
}

// isEmptySpot 은 디렉토리 항목이 빈 자리인지 본다: 표지 · 그 임시 파일(동시에 붙이는 다른 원장의 것이 이 사이에 보일 수 있고,
// 그 판정은 붙이기 뒤 다시 읽어 맞대기가 한다)과 숨김 잡파일(.DS_Store 등 이름이 점으로 시작하는 파일 - 디렉토리는 아니다)만 있으면 비었다. 순수 함수다.
func isEmptySpot(ents []fs.DirEntry) bool {
	for _, e := range ents {
		if n := e.Name(); !ledgermark.IsMarker(n) && (!strings.HasPrefix(n, ".") || e.IsDir()) {
			return false
		}
	}
	return true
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
