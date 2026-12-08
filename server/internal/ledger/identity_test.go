package ledger

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/kweiza/flightdeck/internal/durable"
	"github.com/kweiza/flightdeck/internal/ledgermark"
	"github.com/kweiza/flightdeck/internal/store"
)

// testID 는 시험의 원장 식별이다 - 문구에 실리면 안 되는 값이라 눈에 띄게 짓는다.
const testID = "ID-MUST-NOT-LEAK-aaaa"

func dumpWith(ids ...string) store.LedgerDump {
	var d store.LedgerDump
	for _, id := range ids {
		d.Judgments = append(d.Judgments, store.LedgerJudgment{ID: id, At: "2026-01-01T00:00:00.000000Z", Kind: "decision", Body: id})
	}
	return d
}

func named(dir string) Spot    { return Spot{Dir: dir, Named: true} }
func implicit(dir string) Spot { return Spot{Dir: dir} }

// writeBackup 는 d 를 dir 에 백업 산출물로 쓴다(표지 없이 - 이 표지가 생기기 전 판의 자리 모양).
func writeBackup(t *testing.T, dir string, d store.LedgerDump) map[string][]byte {
	t.Helper()
	files, _, err := Encode(d, 1, "2026-01-01T00:00:00.000000Z")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Write(files, dir); err != nil {
		t.Fatal(err)
	}
	return files
}

func readMark(t *testing.T, dir string) (string, bool) {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, ledgermark.File))
	if errors.Is(err, os.ErrNotExist) {
		return "", false
	}
	if err != nil {
		t.Fatal(err)
	}
	return string(b), true
}

// 같은 파일이 바이트 그대로인가 - 거절은 자리를 한 바이트도 안 바꾼다.
func assertUntouched(t *testing.T, dir string, files map[string][]byte) {
	t.Helper()
	for name, want := range files {
		got, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil || !bytes.Equal(got, want) {
			t.Errorf("거절했는데 %s 가 바뀌었다(err=%v)", name, err)
		}
	}
}

// 거절 갈래마다 그 원인의 처방이 실리고, 원장 식별은 안 실린다.
func assertRefusal(t *testing.T, err, want error, remedy string) {
	t.Helper()
	if !errors.Is(err, want) {
		t.Fatalf("오류가 %v 다 - %v 여야 한다", err, want)
	}
	if !strings.Contains(err.Error(), remedy) {
		t.Errorf("처방이 원인과 다르다: %q", err)
	}
	if strings.Contains(err.Error(), testID) {
		t.Errorf("문구에 원장 식별이 실렸다: %q", err)
	}
}

// 처음 쓰는 자리(없음 · 표지 임시 파일 · 숨김 잡파일만)는 정한 자리든 기본 자리든 이 원장 것으로 표지를 적는다.
func TestClaimDirMarksFreshDir(t *testing.T) {
	preps := map[string]func(string){
		"없는 자리": func(string) {},
		"표지 임시 파일 · 숨김 잡파일만": func(dir string) {
			_ = os.MkdirAll(dir, 0o755)
			_ = os.WriteFile(filepath.Join(dir, "."+ledgermark.File+"-123"), []byte("x"), 0o600)
			_ = os.WriteFile(filepath.Join(dir, ".DS_Store"), []byte("x"), 0o600)
		},
	}
	for name, prep := range preps {
		for _, mk := range []func(string) Spot{named, implicit} {
			t.Run(name, func(t *testing.T) {
				dir := filepath.Join(t.TempDir(), "ledger")
				prep(dir)
				if err := ClaimDir(mk(dir), testID, store.LedgerDump{}); err != nil {
					t.Fatalf("빈 자리를 거절했다: %v", err)
				}
				if got, ok := readMark(t, dir); !ok || got != testID+"\n" {
					t.Fatalf("표지가 %q(있음=%v) 다", got, ok)
				}
				if err := ClaimDir(mk(dir), testID, store.LedgerDump{}); err != nil {
					t.Fatalf("제 표지를 거절했다: %v", err)
				}
			})
		}
	}
}

// 숨김 디렉토리는 잡파일이 아니다 - 그것만 있는 기본 자리는 비지 않았다.
func TestClaimDirHiddenDirIsNotEmpty(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, ".data"), 0o755); err != nil {
		t.Fatal(err)
	}
	assertRefusal(t, ClaimDir(implicit(dir), testID, store.LedgerDump{}), ErrImplicit, remedyImplicit)
}

// 표지가 다른 원장의 것이면(빈 표지 포함) 쓰지 않는다 - 판단이 겹쳐도, 정한 자리여도 표지가 이긴다.
func TestClaimDirRefusesForeignMark(t *testing.T) {
	for name, mark := range map[string]string{"다른 식별": "bbbb\n", "빈 표지": ""} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			files := writeBackup(t, dir, dumpWith("J1"))
			if err := os.WriteFile(filepath.Join(dir, ledgermark.File), []byte(mark), 0o600); err != nil {
				t.Fatal(err)
			}
			assertRefusal(t, ClaimDir(named(dir), testID, dumpWith("J1", "J2")), ErrForeign, remedyMismatch)
			if got, _ := readMark(t, dir); got != mark {
				t.Errorf("거절하며 표지를 고쳤다: %q", got)
			}
			assertUntouched(t, dir, files)
		})
	}
}

// 표지 없는 비어 있지 않은 자리: 정한 자리에서만, 판단이 하나 이상이고 전부 이 원장에 있을 때만 이어받는다.
func TestClaimDirAdoptsUnmarked(t *testing.T) {
	t.Run("정한 자리 · 전부 있다 - 이어받는다", func(t *testing.T) {
		dir := t.TempDir()
		writeBackup(t, dir, dumpWith("J1", "J2"))
		if err := ClaimDir(named(dir), testID, dumpWith("J1", "J2", "J3")); err != nil {
			t.Fatalf("제 앞선 백업을 거절했다: %v", err)
		}
		if got, ok := readMark(t, dir); !ok || got != testID+"\n" {
			t.Fatalf("이어받고 표지를 안 적었다: %q", got)
		}
	})
	refuse := func(t *testing.T, s Spot, d store.LedgerDump, want error, remedy string) {
		t.Helper()
		files := snapshot(t, s.Dir)
		assertRefusal(t, ClaimDir(s, testID, d), want, remedy)
		if _, ok := readMark(t, s.Dir); ok {
			t.Error("거절하며 표지를 적었다 - 그 자리의 주인이 다음 회차에 막힌다")
		}
		assertUntouched(t, s.Dir, files)
	}
	t.Run("기본 자리 · 전부 있어도 - 이어받지 않는다", func(t *testing.T) {
		dir := t.TempDir()
		writeBackup(t, dir, dumpWith("J1"))
		refuse(t, implicit(dir), dumpWith("J1"), ErrImplicit, remedyImplicit)
	})
	t.Run("정한 자리 · 하나가 없다 - 다른 원장", func(t *testing.T) {
		dir := t.TempDir()
		writeBackup(t, dir, dumpWith("J1", "PROD"))
		refuse(t, named(dir), dumpWith("J1"), ErrForeign, remedyForeign)
	})
	t.Run("정한 자리 · 판단 파일이 비었다 - 근거 없음", func(t *testing.T) {
		dir := t.TempDir()
		writeBackup(t, dir, store.LedgerDump{}) // 매니페스트 · 다른 데이터 파일은 있고 판단 파일은 0바이트
		refuse(t, named(dir), dumpWith("J1"), ErrUnproven, remedyUnproven)
	})
	t.Run("정한 자리 · 판단 파일이 없다 - 근거 없음", func(t *testing.T) {
		dir := t.TempDir()
		writeBackup(t, dir, dumpWith("J1"))
		if err := os.Remove(filepath.Join(dir, judgmentsFile)); err != nil {
			t.Fatal(err)
		}
		refuse(t, named(dir), dumpWith("J1"), ErrUnproven, remedyUnproven)
	})
}

func snapshot(t *testing.T, dir string) map[string][]byte {
	t.Helper()
	ents, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string][]byte{}
	for _, e := range ents {
		if b, err := os.ReadFile(filepath.Join(dir, e.Name())); err == nil {
			out[e.Name()] = b
		}
	}
	return out
}

// 처방은 원인마다 다르다 - 넷이 서로 다른 문구이고, 컨테이너 운영자에게는 FD_LEDGER_HOST 를, 표지를 지우라는 안내에는 서버를
// 먼저 멈추라는 말을 싣는다.
func TestClaimRemediesAreDistinct(t *testing.T) {
	all := []string{remedyMismatch, remedyForeign, remedyUnproven, remedyImplicit}
	seen := map[string]bool{}
	for _, r := range all {
		if seen[r] {
			t.Errorf("같은 처방이 두 원인에 쓰인다: %q", r)
		}
		seen[r] = true
	}
	for _, r := range []string{remedyMismatch, remedyForeign, remedyUnproven} {
		if !strings.Contains(r, "FD_LEDGER_HOST") {
			t.Errorf("컨테이너 운영자가 고칠 이름(FD_LEDGER_HOST)이 없다: %q", r)
		}
	}
	// 표지를 지우거나 자리를 비우라는 처방은 그 자리를 쓰는 서버를 먼저 멈추라고 말한다(문구 상수가 아니라 글자로 잰다).
	for _, r := range []string{remedyMismatch, remedyUnproven} {
		if !strings.Contains(r, "모든 서버를 먼저 멈춘 뒤") {
			t.Errorf("자리를 고치라면서 서버를 먼저 멈추라는 말이 없다: %q", r)
		}
	}
	if !strings.Contains(remedyMismatch, "journal.git") {
		t.Error("표지 불일치 처방이 덮인 자리의 이력(journal.git)을 말하지 않는다")
	}
}

// 표지가 맞는 회차마다 쓰기 전에 디렉토리를 굳히고, 못 굳히면 그 회차는 실패다.
func TestClaimDirSyncsDirBeforeWrites(t *testing.T) {
	dir := t.TempDir()
	if err := ClaimDir(named(dir), testID, store.LedgerDump{}); err != nil {
		t.Fatal(err)
	}
	var calls []string
	syncDir = func(p string) error {
		calls = append(calls, p)
		return errors.New("꾸민 fsync 실패")
	}
	t.Cleanup(func() { syncDir = durable.SyncDir })
	if err := ClaimDir(named(dir), testID, store.LedgerDump{}); err == nil {
		t.Fatal("디렉토리를 못 굳혔는데 회차를 통과시켰다")
	}
	if len(calls) != 1 || calls[0] != dir {
		t.Errorf("굳힌 자리가 %v 다", calls)
	}
}

// 빈 식별로는 아무것도 적지 않는다.
func TestClaimDirRefusesEmptyLedgerID(t *testing.T) {
	dir := t.TempDir()
	if err := ClaimDir(named(dir), "  ", store.LedgerDump{}); err == nil {
		t.Fatal("빈 식별을 받아들였다")
	}
	if _, ok := readMark(t, dir); ok {
		t.Error("빈 식별로 표지를 적었다")
	}
}

// 두 원장이 같은 빈 자리를 동시에 잡으면 하나만 이긴다.
func TestClaimDirRaceHasOneWinner(t *testing.T) {
	for range 20 {
		dir := filepath.Join(t.TempDir(), "ledger")
		ids := []string{"aaaa", "bbbb", "cccc", "dddd"}
		errs := make([]error, len(ids))
		var wg sync.WaitGroup
		for i, id := range ids {
			wg.Add(1)
			go func() {
				defer wg.Done()
				errs[i] = ClaimDir(implicit(dir), id, store.LedgerDump{})
			}()
		}
		wg.Wait()
		mark, _ := readMark(t, dir)
		won := 0
		for i, err := range errs {
			switch {
			case err == nil:
				won++
				if mark != ids[i]+"\n" {
					t.Fatalf("%s 가 이겼다는데 표지는 %q 다", ids[i], mark)
				}
			case !errors.Is(err, ErrForeign):
				t.Fatalf("진 쪽의 오류가 %v 다", err)
			}
		}
		if won != 1 {
			t.Fatalf("이긴 원장이 %d 개다: %v", won, errs)
		}
	}
}

// 표지를 못 본 뒤 · 자리를 읽기 전에 다른 원장이 표지를 붙이는 틈: 그 표지(와 임시 파일)는 빈 자리로 세고, 판정은 붙이기 뒤
// 다시 읽어 맞대기에 맡긴다. 그 틈을 「비어 있지 않음」으로 읽으면 진 쪽이 ErrForeign 대신 엉뚱한 사유로 선다.
func TestAdoptableCountsMarkerAsEmpty(t *testing.T) {
	dir := t.TempDir()
	for _, n := range []string{ledgermark.File, "." + ledgermark.File + "-9"} {
		if err := os.WriteFile(filepath.Join(dir, n), []byte("bbbb\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := adoptable(implicit(dir), store.LedgerDump{}); err != nil {
		t.Fatalf("표지만 있는 자리를 %v 로 봤다", err)
	}
}

func TestMissingJudgments(t *testing.T) {
	if n := missingJudgments(dumpWith("a", "b").Judgments, dumpWith("b", "a", "c").Judgments); n != 0 {
		t.Errorf("전부 있는데 %d 건이 없다고 셌다", n)
	}
	if n := missingJudgments(dumpWith("a", "x", "y").Judgments, dumpWith("a").Judgments); n != 2 {
		t.Errorf("없는 판단을 %d 건으로 셌다 - 2 건이다", n)
	}
}
