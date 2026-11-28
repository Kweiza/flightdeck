package store

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
)

// 기기 코드 흐름(store/device.go)의 시험. 두 엔진에서 같은 단정을 돈다.

func TestJudgeHintAdoption(t *testing.T) {
	for _, c := range []struct {
		name                   string
		hint                   string
		exists                 bool
		rowAcc, account, owner string
		use, existsOut         bool
	}{
		{"힌트 없음", "", false, "", "kim", "owner", false, false},
		{"행 없음", "m-1", false, "", "kim", "owner", true, false},
		{"같은 계정", "m-1", true, "kim", "kim", "owner", true, true},
		{"주인 없는 행 · 소유자", "m-1", true, "", "owner", "owner", true, true},
		{"주인 없는 행 · 남", "m-1", true, "", "kim", "owner", false, false},
		{"주인 없는 행 · 소유자 모름", "m-1", true, "", "", "", false, false},
		{"남의 행", "m-1", true, "lee", "kim", "owner", false, false},
		{"소유자 행을 남이", "m-1", true, "owner", "kim", "owner", false, false},
	} {
		v := JudgeHintAdoption(c.hint, c.exists, c.rowAcc, c.account, c.owner)
		if v.Use != c.use || v.Exists != c.existsOut || v.Reason == "" {
			t.Errorf("%s: %+v", c.name, v)
		}
	}
}

func TestNormalizeUserCode(t *testing.T) {
	for in, want := range map[string]string{"bcdf-ghjk": "BCDF-GHJK", " BCDF GHJK ": "BCDF-GHJK", "BCDFGHJK": "BCDF-GHJK", "x": "X"} {
		if got := NormalizeUserCode(in); got != want {
			t.Errorf("NormalizeUserCode(%q) = %q, want %q", in, got, want)
		}
	}
	for i := 0; i < 50; i++ {
		uc, err := newUserCode()
		if err != nil || len(uc) != 9 || NormalizeUserCode(uc) != uc {
			t.Fatalf("newUserCode = %q, %v", uc, err)
		}
	}
}

func TestDeviceCodeFlowIssuesOnceOnTheHintRow(t *testing.T) {
	bothEngines(t, func(t *testing.T, s *Store) {
		ctx := context.Background()
		addAccount(t, s, "kim", auth.RoleMember)
		// 로그인 전 그 머신이 공용 토큰으로 세션을 열던 행: 계정은 kim 이 이미 단 것으로 둔다(같은 계정 이어 붙이기).
		addDevice(t, s, "m-local", "kim", false)

		g, err := s.CreateDeviceCode(ctx, DeviceCodeRequest{Name: "laptop\x07", MachineHint: "m-local", IP: "192.0.2.1"}, authT0)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(g.DeviceCode, "fdc_") || len(g.UserCode) != 9 || !g.ExpiresAt.Equal(authT0.Add(DeviceCodeTTL)) {
			t.Fatalf("코드 %+v", g)
		}
		// 승인 전 교환은 대기다.
		if _, err := s.ExchangeDeviceCode(ctx, g.DeviceCode, "https://fd.example.invalid:443", authT0); refusalCode(err) != RefuseDeviceCodePending {
			t.Fatalf("승인 전 교환: %v", err)
		}
		req, err := s.ApproveDeviceCode(ctx, strings.ToLower(g.UserCode), "kim", authT0.Add(time.Minute))
		if err != nil || req.Name != "laptop" || req.IP != "192.0.2.1" || !req.RequestedAt.Equal(authT0) {
			t.Fatalf("승인 %+v, %v", req, err)
		}
		if _, err := s.ApproveDeviceCode(ctx, g.UserCode, "kim", authT0.Add(time.Minute)); refusalCode(err) != RefuseDeviceCodeApproved {
			t.Fatalf("두 번째 승인: %v", err)
		}
		dl, err := s.ExchangeDeviceCode(ctx, g.DeviceCode, "https://fd.example.invalid:443", authT0.Add(2*time.Minute))
		if err != nil {
			t.Fatal(err)
		}
		if dl.MachineID != "m-local" || !dl.HintUsed || dl.AccountID != "kim" || dl.Login != "kim" {
			t.Fatalf("교환 %+v", dl)
		}
		f, err := s.DeviceCredential(ctx, auth.Hash(dl.Token))
		if err != nil || f.MachineID != "m-local" || f.AccountID != "kim" {
			t.Fatalf("새 토큰의 기기 %+v, %v", f, err)
		}
		if _, err := s.ExchangeDeviceCode(ctx, g.DeviceCode, "", authT0.Add(2*time.Minute)); refusalCode(err) != RefuseDeviceCodeIssued {
			t.Fatalf("두 번째 교환: %v", err)
		}
		var origin, prefix string
		if err := s.db.QueryRow(`SELECT token_origin, token_prefix FROM machine WHERE id = 'm-local'`).Scan(&origin, &prefix); err != nil ||
			origin != "https://fd.example.invalid:443" || prefix != auth.Prefix(dl.Token) {
			t.Fatalf("기기 행 origin=%q prefix=%q, %v", origin, prefix, err)
		}
		assertNoRawSecret(t, s, dl.Token)
		assertNoRawSecret(t, s, g.DeviceCode)

		// 다시 로그인하면 같은 행의 토큰이 갈린다 - 옛 토큰은 모른다.
		g2, _ := s.CreateDeviceCode(ctx, DeviceCodeRequest{Name: "laptop", MachineHint: "m-local"}, authT0.Add(3*time.Minute))
		if _, err := s.ApproveDeviceCode(ctx, g2.UserCode, "kim", authT0.Add(3*time.Minute)); err != nil {
			t.Fatal(err)
		}
		dl2, err := s.ExchangeDeviceCode(ctx, g2.DeviceCode, "", authT0.Add(3*time.Minute))
		if err != nil || dl2.MachineID != "m-local" {
			t.Fatalf("다시 로그인 %+v, %v", dl2, err)
		}
		if _, err := s.DeviceCredential(ctx, auth.Hash(dl.Token)); err == nil {
			t.Fatal("다시 로그인한 뒤에도 옛 토큰이 통한다")
		}
	})
}

func TestDeviceCodeHintRespectsAccountsAndOwner(t *testing.T) {
	bothEngines(t, func(t *testing.T, s *Store) {
		ctx := context.Background()
		addAccount(t, s, OwnerAccountID, auth.RoleAdmin)
		addAccount(t, s, "kim", auth.RoleMember)
		addAccount(t, s, "lee", auth.RoleMember)
		addDevice(t, s, "m-lee", "lee", false)
		// 주인 없는 행: 전환 단계 공용 토큰의 세션이 만든 기기.
		if _, err := s.db.Exec(`INSERT INTO machine(id, hostname, first_seen, last_seen) VALUES ('m-orphan', 'h', ?, ?)`,
			fmtTime(authT0), fmtTime(authT0)); err != nil {
			t.Fatal(err)
		}
		login := func(hint, account string) DeviceLogin {
			t.Helper()
			g, err := s.CreateDeviceCode(ctx, DeviceCodeRequest{Name: "x", MachineHint: hint}, authT0)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := s.ApproveDeviceCode(ctx, g.UserCode, account, authT0); err != nil {
				t.Fatal(err)
			}
			dl, err := s.ExchangeDeviceCode(ctx, g.DeviceCode, "", authT0)
			if err != nil {
				t.Fatal(err)
			}
			return dl
		}
		if dl := login("m-lee", "kim"); dl.HintUsed || dl.MachineID == "m-lee" || !strings.HasPrefix(dl.MachineID, "m-") {
			t.Fatalf("남의 행에 붙었다: %+v", dl)
		}
		if dl := login("m-orphan", "kim"); dl.HintUsed {
			t.Fatalf("소유자 아닌 계정이 주인 없는 행을 이어받았다: %+v", dl)
		}
		dl := login("m-orphan", OwnerAccountID)
		if !dl.HintUsed || dl.MachineID != "m-orphan" {
			t.Fatalf("소유자가 주인 없는 행을 못 이어받았다: %+v", dl)
		}
		var acc string
		if err := s.db.QueryRow(`SELECT account_id FROM machine WHERE id = 'm-orphan'`).Scan(&acc); err != nil || acc != OwnerAccountID {
			t.Fatalf("이어받은 행의 계정 %q, %v", acc, err)
		}
		if owner, _ := s.OwnerAccount(ctx); owner != acc {
			t.Fatalf("이어받은 행의 계정(%q)이 소유자 판정(%q)과 다르다", acc, owner)
		}
		if dl := login("m-brand-new", "kim"); !dl.HintUsed || dl.MachineID != "m-brand-new" {
			t.Fatalf("없는 행은 힌트 id 로 만들어야 한다: %+v", dl)
		}
	})
}

func TestDeviceCodeRefusals(t *testing.T) {
	bothEngines(t, func(t *testing.T, s *Store) {
		ctx := context.Background()
		addAccount(t, s, "kim", auth.RoleMember)
		addAccount(t, s, "admin2", auth.RoleAdmin)
		if _, err := s.CreateDeviceCode(ctx, DeviceCodeRequest{MachineHint: "../etc"}, authT0); refusalCode(err) != RefuseDeviceBadInput {
			t.Fatalf("나쁜 힌트: %v", err)
		}
		g, err := s.CreateDeviceCode(ctx, DeviceCodeRequest{Name: "x"}, authT0)
		if err != nil {
			t.Fatal(err)
		}
		late := authT0.Add(DeviceCodeTTL)
		if _, err := s.ApproveDeviceCode(ctx, g.UserCode, "kim", late); refusalCode(err) != RefuseDeviceCodeExpired {
			t.Fatalf("만료된 승인: %v", err)
		}
		if _, err := s.ApproveDeviceCode(ctx, "ZZZZ-ZZZZ", "kim", authT0); refusalCode(err) != RefuseDeviceCodeUnknown {
			t.Fatalf("없는 코드: %v", err)
		}
		if _, err := s.ExchangeDeviceCode(ctx, "fdd_not-a-device-code", "", authT0); refusalCode(err) != RefuseDeviceCodeUnknown {
			t.Fatalf("기기 토큰을 교환에 내밀었다: %v", err)
		}
		if _, err := s.ApproveDeviceCode(ctx, g.UserCode, "kim", authT0); err != nil {
			t.Fatal(err)
		}
		if _, err := s.ExchangeDeviceCode(ctx, g.DeviceCode, "", late); refusalCode(err) != RefuseDeviceCodeExpired {
			t.Fatalf("만료된 교환: %v", err)
		}
		// 승인 뒤 계정이 꺼지면 교환은 거절이다.
		g2, _ := s.CreateDeviceCode(ctx, DeviceCodeRequest{Name: "x"}, authT0)
		if _, err := s.ApproveDeviceCode(ctx, g2.UserCode, "kim", authT0); err != nil {
			t.Fatal(err)
		}
		if _, err := s.SetAccountDisabled(ctx, "kim", true, "admin2", authT0); err != nil {
			t.Fatal(err)
		}
		if _, err := s.ExchangeDeviceCode(ctx, g2.DeviceCode, "", authT0); refusalCode(err) != RefuseAccountDisabled {
			t.Fatalf("꺼진 계정의 교환: %v", err)
		}
		if _, err := s.ApproveDeviceCode(ctx, "ABCD-EFGH", "kim", authT0); refusalCode(err) != RefuseAccountDisabled {
			t.Fatalf("꺼진 계정의 승인: %v", err)
		}
		// 만료된 코드는 다음 코드 내기가 치운다.
		if _, err := s.CreateDeviceCode(ctx, DeviceCodeRequest{Name: "x"}, late.Add(time.Second)); err != nil {
			t.Fatal(err)
		}
		var n int
		if err := s.db.QueryRow(`SELECT count(*) FROM device_code WHERE code_hash = ?`, auth.Hash(g.DeviceCode)).Scan(&n); err != nil || n != 0 {
			t.Fatalf("만료된 코드가 안 치워졌다: %d, %v", n, err)
		}
	})
}

// 승인 · 교환을 동시에 여럿 → 하나만 선다(설계 「표」 절의 한 번 술어).
func TestDeviceCodeApproveAndExchangeRaceStandOne(t *testing.T) {
	bothEngines(t, func(t *testing.T, s *Store) {
		ctx := context.Background()
		addAccount(t, s, "kim", auth.RoleMember)
		addAccount(t, s, "lee", auth.RoleMember)
		g, err := s.CreateDeviceCode(ctx, DeviceCodeRequest{Name: "x", MachineHint: "m-race"}, authT0)
		if err != nil {
			t.Fatal(err)
		}
		const n = 6
		race := func(f func(i int) error, okCode string) {
			t.Helper()
			var wg sync.WaitGroup
			errs := make([]error, n)
			for i := 0; i < n; i++ {
				wg.Add(1)
				go func(i int) { defer wg.Done(); errs[i] = f(i) }(i)
			}
			wg.Wait()
			ok := 0
			for _, err := range errs {
				switch {
				case err == nil:
					ok++
				case refusalCode(err) != okCode:
					t.Errorf("동시 거절이 %s 가 아니다: %v", okCode, err)
				}
			}
			if ok != 1 {
				t.Fatalf("동시 %d 건 중 %d 건이 섰다 - 하나여야 한다", n, ok)
			}
		}
		race(func(i int) error {
			_, err := s.ApproveDeviceCode(ctx, g.UserCode, []string{"kim", "lee"}[i%2], authT0)
			return err
		}, RefuseDeviceCodeApproved)
		tokens := make([]string, n)
		race(func(i int) error {
			dl, err := s.ExchangeDeviceCode(ctx, g.DeviceCode, "", authT0)
			tokens[i] = dl.Token
			return err
		}, RefuseDeviceCodeIssued)
		var issued int
		if err := s.db.QueryRow(`SELECT count(*) FROM machine WHERE token_hash IS NOT NULL`).Scan(&issued); err != nil || issued != 1 {
			t.Fatalf("토큰 단 기기 행 %d, %v", issued, err)
		}
	})
}
