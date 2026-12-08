package ledger

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/kweiza/flightdeck/internal/store"
)

func dumpWith(ids ...string) store.LedgerDump {
	var d store.LedgerDump
	for _, id := range ids {
		d.Judgments = append(d.Judgments, store.LedgerJudgment{ID: id, At: "2026-01-01T00:00:00.000000Z", Kind: "decision", Body: id})
	}
	return d
}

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
	b, err := os.ReadFile(filepath.Join(dir, IdentityFile))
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

// 처음 쓰는 자리(없음 · 표지 임시 파일만 남은 빈 자리)는 이 원장 것으로 표지를 적는다.
func TestClaimDirMarksFreshDir(t *testing.T) {
	for name, prep := range map[string]func(string){
		"없는 자리": func(string) {},
		"표지 임시 파일만": func(dir string) {
			_ = os.MkdirAll(dir, 0o755)
			_ = os.WriteFile(filepath.Join(dir, "."+IdentityFile+"-123"), []byte("x"), 0o600)
		},
	} {
		t.Run(name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "ledger")
			prep(dir)
			if err := ClaimDir(dir, "aaaa", store.LedgerDump{}); err != nil {
				t.Fatalf("빈 자리를 거절했다: %v", err)
			}
			if got, ok := readMark(t, dir); !ok || got != "aaaa\n" {
				t.Fatalf("표지가 %q(있음=%v) 다", got, ok)
			}
			// 같은 원장의 다음 회차는 통과한다.
			if err := ClaimDir(dir, "aaaa", store.LedgerDump{}); err != nil {
				t.Fatalf("제 표지를 거절했다: %v", err)
			}
		})
	}
}

// 표지가 다른 원장의 것이면(빈 표지 포함) 쓰지 않는다 - 판단이 겹쳐도 표지가 이긴다.
func TestClaimDirRefusesForeignMark(t *testing.T) {
	for name, mark := range map[string]string{"다른 식별": "bbbb\n", "빈 표지": ""} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			files := writeBackup(t, dir, dumpWith("J1"))
			if err := os.WriteFile(filepath.Join(dir, IdentityFile), []byte(mark), 0o600); err != nil {
				t.Fatal(err)
			}
			err := ClaimDir(dir, "aaaa", dumpWith("J1", "J2"))
			if !errors.Is(err, ErrForeign) {
				t.Fatalf("다른 원장의 자리를 %v 로 봤다 - ErrForeign 이어야 한다", err)
			}
			if got, _ := readMark(t, dir); got != mark {
				t.Errorf("거절하며 표지를 고쳤다: %q", got)
			}
			assertUntouched(t, dir, files)
		})
	}
}

// 표지 없는 앞선 백업: 판단이 전부 이 원장에 있으면 이어받고, 하나라도 없으면 다른 원장이다.
func TestClaimDirAdoptsUnmarkedOnlyWhenJudgmentsAreOurs(t *testing.T) {
	t.Run("전부 있다 - 이어받는다", func(t *testing.T) {
		dir := t.TempDir()
		writeBackup(t, dir, dumpWith("J1", "J2"))
		if err := ClaimDir(dir, "aaaa", dumpWith("J1", "J2", "J3")); err != nil {
			t.Fatalf("제 앞선 백업을 거절했다: %v", err)
		}
		if got, ok := readMark(t, dir); !ok || got != "aaaa\n" {
			t.Fatalf("이어받고 표지를 안 적었다: %q", got)
		}
	})
	t.Run("하나가 없다 - 다른 원장", func(t *testing.T) {
		dir := t.TempDir()
		files := writeBackup(t, dir, dumpWith("J1", "PROD"))
		err := ClaimDir(dir, "aaaa", dumpWith("J1"))
		if !errors.Is(err, ErrForeign) {
			t.Fatalf("이 원장에 없는 판단이 든 자리를 %v 로 봤다", err)
		}
		if _, ok := readMark(t, dir); ok {
			t.Error("거절하며 표지를 적었다 - 그 자리의 주인이 다음 회차에 막힌다")
		}
		assertUntouched(t, dir, files)
	})
	t.Run("판단 파일이 없다 - 모른다", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "notes.txt"), []byte("남의 것"), 0o600); err != nil {
			t.Fatal(err)
		}
		err := ClaimDir(dir, "aaaa", dumpWith("J1"))
		if !errors.Is(err, ErrUnmarked) {
			t.Fatalf("정체를 못 재는 자리를 %v 로 봤다", err)
		}
		if _, ok := readMark(t, dir); ok {
			t.Error("모르는 자리에 표지를 적었다")
		}
	})
}

// 빈 식별로는 아무것도 적지 않는다.
func TestClaimDirRefusesEmptyLedgerID(t *testing.T) {
	dir := t.TempDir()
	if err := ClaimDir(dir, "  ", store.LedgerDump{}); err == nil {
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
				errs[i] = ClaimDir(dir, id, store.LedgerDump{})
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

func TestMissingJudgments(t *testing.T) {
	if n := missingJudgments(dumpWith("a", "b").Judgments, dumpWith("b", "a", "c").Judgments); n != 0 {
		t.Errorf("전부 있는데 %d 건이 없다고 셌다", n)
	}
	if n := missingJudgments(dumpWith("a", "x", "y").Judgments, dumpWith("a").Judgments); n != 2 {
		t.Errorf("없는 판단을 %d 건으로 셌다 - 2 건이다", n)
	}
	if n := missingJudgments(nil, nil); n != 0 {
		t.Errorf("빈 자리에서 %d 건", n)
	}
}

// 표지를 못 본 뒤 · 자리를 읽기 전에 다른 원장이 표지를 붙이는 틈: 그 표지(와 임시 파일)는 빈 자리로 세고, 판정은 붙이기 뒤
// 다시 읽어 맞대기에 맡긴다. 그 틈을 「모르는 자리」로 읽으면 진 쪽이 ErrForeign 대신 엉뚱한 사유로 선다.
func TestAdoptableCountsMarkerAsEmpty(t *testing.T) {
	dir := t.TempDir()
	for _, n := range []string{IdentityFile, "." + IdentityFile + "-9"} {
		if err := os.WriteFile(filepath.Join(dir, n), []byte("bbbb\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := adoptable(dir, store.LedgerDump{}); err != nil {
		t.Fatalf("표지만 있는 자리를 %v 로 봤다", err)
	}
}
