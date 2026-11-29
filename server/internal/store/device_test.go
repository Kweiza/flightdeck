package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
)

// 기기 코드 흐름(store/device.go)의 시험. 두 엔진에서 같은 단정을 돈다.

func TestJudgeHintAdoption(t *testing.T) {
	// 기본 사실: 행이 있고, kim 의 것이고, 토큰이 달렸고, 그 토큰을 내밀었다.
	base := HintFacts{Hint: "m-1", RowExists: true, RowAccount: "kim", RowHasToken: true, ProofMatches: true, Approver: "kim", Owner: "owner"}
	with := func(f func(*HintFacts)) HintFacts { c := base; f(&c); return c }
	for _, c := range []struct {
		name                  string
		f                     HintFacts
		use, exists, replaces bool
	}{
		{"힌트 없음", with(func(f *HintFacts) { f.Hint = "" }), false, false, false},
		{"행 없음 · 구성원", with(func(f *HintFacts) { f.RowExists, f.RowAccount, f.RowHasToken, f.ProofMatches = false, "", false, false }), false, false, false},
		{"행 없음 · 소유자 · 관리자", with(func(f *HintFacts) {
			f.RowExists, f.RowAccount, f.RowHasToken, f.ProofMatches, f.ApproverPrivileged = false, "", false, false, true
		}), true, false, false},
		{"같은 계정 · 토큰 증명", base, true, true, true},
		{"같은 계정 · 토큰 없는 행", with(func(f *HintFacts) { f.RowHasToken, f.ProofMatches = false, false }), true, true, false},
		{"같은 계정 · 증명 없음", with(func(f *HintFacts) { f.ProofMatches = false }), false, false, false},
		{"철회된 행 · 증명 있음", with(func(f *HintFacts) { f.RowRevoked = true }), false, false, false},
		{"철회된 행 · 관리자", with(func(f *HintFacts) { f.RowRevoked, f.ApproverPrivileged = true, true }), false, false, false},
		{"주인 없는 행 · 소유자", with(func(f *HintFacts) {
			f.RowAccount, f.RowHasToken, f.ProofMatches, f.Approver = "", false, false, "owner"
		}), true, true, false},
		{"주인 없는 행 · 남", with(func(f *HintFacts) { f.RowAccount, f.RowHasToken, f.ProofMatches = "", false, false }), false, false, false},
		{"주인 없는 행 · 소유자 모름", with(func(f *HintFacts) {
			f.RowAccount, f.RowHasToken, f.ProofMatches, f.Approver, f.Owner = "", false, false, "", ""
		}), false, false, false},
		{"남의 행 · 증명 있음", with(func(f *HintFacts) { f.RowAccount = "lee" }), false, false, false},
		{"소유자 행을 남이", with(func(f *HintFacts) { f.RowAccount, f.RowHasToken, f.ProofMatches = "owner", false, false }), false, false, false},
	} {
		v := JudgeHintAdoption(c.f)
		if v.Use != c.use || v.Exists != c.exists || v.Replaces != c.replaces || v.Reason == "" {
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

		g, err := s.CreateDeviceCode(ctx, DeviceCodeRequest{Name: "laptop\x07", MachineHint: "m-local", IP: "192.0.2.1"}, At(authT0))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(g.DeviceCode, "fdc_") || len(g.UserCode) != 9 || !g.ExpiresAt.Equal(authT0.Add(DeviceCodeTTL)) {
			t.Fatalf("코드 %+v", g)
		}
		// 승인 전 교환은 대기다.
		if _, err := s.ExchangeDeviceCode(ctx, g.DeviceCode, "https://fd.example.invalid:443", "", At(authT0)); refusalCode(err) != RefuseDeviceCodePending {
			t.Fatalf("승인 전 교환: %v", err)
		}
		req, err := s.ApproveDeviceCode(ctx, strings.ToLower(g.UserCode), AccountActor("kim"), At(authT0.Add(time.Minute)))
		if err != nil || req.Name != "laptop" || req.IP != "192.0.2.1" || !req.RequestedAt.Equal(authT0) ||
			req.Target.MachineID != "m-local" || req.Target.Replaces {
			t.Fatalf("승인 %+v, %v", req, err)
		}
		if _, err := s.ApproveDeviceCode(ctx, g.UserCode, AccountActor("kim"), At(authT0.Add(time.Minute))); refusalCode(err) != RefuseDeviceCodeApproved {
			t.Fatalf("두 번째 승인: %v", err)
		}
		dl, err := s.ExchangeDeviceCode(ctx, g.DeviceCode, "https://fd.example.invalid:443", "", At(authT0.Add(2*time.Minute)))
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
		if _, err := s.ExchangeDeviceCode(ctx, g.DeviceCode, "", "", At(authT0.Add(2*time.Minute))); refusalCode(err) != RefuseDeviceCodeIssued {
			t.Fatalf("두 번째 교환: %v", err)
		}
		var origin, prefix string
		if err := s.db.QueryRow(`SELECT token_origin, token_prefix FROM machine WHERE id = 'm-local'`).Scan(&origin, &prefix); err != nil ||
			origin != "https://fd.example.invalid:443" || prefix != auth.Prefix(dl.Token) {
			t.Fatalf("기기 행 origin=%q prefix=%q, %v", origin, prefix, err)
		}
		assertNoRawSecret(t, s, dl.Token)
		assertNoRawSecret(t, s, g.DeviceCode)

		// 다시 로그인하면(그 머신이 지금 토큰을 내민다) 같은 행의 토큰이 갈린다 - 옛 토큰은 모른다. 승인 화면은 「기존 기기 대체」를 안다.
		g2, err := s.CreateDeviceCode(ctx, DeviceCodeRequest{Name: "laptop", MachineHint: "m-local", Proof: dl.Token}, At(authT0.Add(3*time.Minute)))
		if err != nil || g2.HintDropped {
			t.Fatalf("다시 로그인 코드 %+v, %v", g2, err)
		}
		if pv, err := s.PreviewDeviceCode(ctx, g2.UserCode, "kim", authT0.Add(3*time.Minute)); err != nil || pv.Target.MachineID != "m-local" || !pv.Target.Replaces || pv.Approved {
			t.Fatalf("승인 전 보기 %+v, %v", pv, err)
		}
		if _, err := s.ApproveDeviceCode(ctx, g2.UserCode, AccountActor("kim"), At(authT0.Add(3*time.Minute))); err != nil {
			t.Fatal(err)
		}
		dl2, err := s.ExchangeDeviceCode(ctx, g2.DeviceCode, "", dl.Token, At(authT0.Add(3*time.Minute)))
		if err != nil || dl2.MachineID != "m-local" {
			t.Fatalf("다시 로그인 %+v, %v", dl2, err)
		}
		if _, err := s.DeviceCredential(ctx, auth.Hash(dl.Token)); err == nil {
			t.Fatal("다시 로그인한 뒤에도 옛 토큰이 통한다")
		}
	})
}

// loginWith 는 코드 내기 · 승인 · 교환 한 바퀴다(코드 · 교환 모두 같은 proof).
func loginWith(t *testing.T, s *Store, hint, proof, account string) (DeviceCodeGrant, DeviceRequest, DeviceLogin) {
	t.Helper()
	ctx := context.Background()
	g, err := s.CreateDeviceCode(ctx, DeviceCodeRequest{Name: "x", MachineHint: hint, Proof: proof}, At(authT0))
	if err != nil {
		t.Fatal(err)
	}
	req, err := s.ApproveDeviceCode(ctx, g.UserCode, AccountActor(account), At(authT0))
	if err != nil {
		t.Fatal(err)
	}
	dl, err := s.ExchangeDeviceCode(ctx, g.DeviceCode, "", proof, At(authT0))
	if err != nil {
		t.Fatal(err)
	}
	return g, req, dl
}

// TestDeviceCodeHintNeedsTheRowsTokenToTakeItOver 는 남의 기기 id 를 hint 로 적어 그 기기 행을 빼앗는 길이다(중요: hint 는 요청이 스스로
// 적는 값이라 그 행의 주인이 승인하면 - 남이 보낸 코드를 속아 승인하면 - 그 기기의 살아 있는 토큰이 남의 머신 것으로 갈렸다).
// 토큰이 달린 행은 그 토큰을 내민 머신에게만 이어 주고, 철회된 행은 다시 로그인이 철회를 풀지 않는다.
func TestDeviceCodeHintNeedsTheRowsTokenToTakeItOver(t *testing.T) {
	bothEngines(t, func(t *testing.T, s *Store) {
		ctx := context.Background()
		addAccount(t, s, OwnerAccountID, auth.RoleAdmin)
		addAccount(t, s, "lee", auth.RoleMember)
		leeTok := addDevice(t, s, "m-lee", "lee", true)

		// 남의 머신이 m-lee 를 적고 증명 없이(또는 틀린 증명으로) 코드를 낸다 - lee 가 그 코드를 승인해도 새 id 다.
		for _, proof := range []string{"", "fdd_" + strings.Repeat("Z", 43)} {
			g, req, dl := loginWith(t, s, "m-lee", proof, "lee")
			if !g.HintDropped || req.Target.MachineID != "" || req.Target.Replaces {
				t.Fatalf("증명 없는 hint 를 승인 화면이 기존 기기로 보인다: %+v %+v", g, req.Target)
			}
			if dl.HintUsed || dl.MachineID == "m-lee" {
				t.Fatalf("증명 없이 남의 기기 행을 이어 썼다: %+v", dl)
			}
			if f, err := s.DeviceCredential(ctx, auth.Hash(leeTok)); err != nil || f.MachineID != "m-lee" {
				t.Fatalf("lee 기기의 토큰이 갈렸다: %+v, %v", f, err)
			}
		}

		// 코드를 낼 때는 토큰 없는 행이었는데 교환 전에 토큰이 달렸다 - 교환이 그 Tx 의 행으로 다시 재서 새 id 를 낸다.
		addDevice(t, s, "m-late", "lee", false)
		g, err := s.CreateDeviceCode(ctx, DeviceCodeRequest{Name: "x", MachineHint: "m-late"}, At(authT0))
		if err != nil || g.HintDropped {
			t.Fatalf("코드 %+v, %v", g, err)
		}
		if _, err := s.ApproveDeviceCode(ctx, g.UserCode, AccountActor("lee"), At(authT0)); err != nil {
			t.Fatal(err)
		}
		lateTok, _ := auth.NewToken(auth.DeviceToken)
		if _, err := s.db.Exec(`UPDATE machine SET token_hash = ? WHERE id = 'm-late'`, auth.Hash(lateTok)); err != nil {
			t.Fatal(err)
		}
		if dl, err := s.ExchangeDeviceCode(ctx, g.DeviceCode, "", "", At(authT0)); err != nil || dl.HintUsed || dl.MachineID == "m-late" {
			t.Fatalf("교환이 바뀐 행을 다시 재지 않았다: %+v, %v", dl, err)
		}

		// 철회된 행: 그 기기의 (철회된) 토큰을 내밀어도 새 id 이고, 철회 표지는 그대로다.
		if _, err := s.RevokeMachine(ctx, "m-lee", auth.Principal{}, func(auth.Principal, string) error { return nil }, At(authT0)); err != nil {
			t.Fatal(err)
		}
		g, req, dl := loginWith(t, s, "m-lee", leeTok, "lee")
		if !g.HintDropped || req.Target.MachineID != "" || dl.HintUsed || dl.MachineID == "m-lee" {
			t.Fatalf("철회된 행을 다시 로그인이 이어 썼다: %+v %+v %+v", g, req.Target, dl)
		}
		var revoked sql.NullString
		if err := s.db.QueryRow(`SELECT revoked_at FROM machine WHERE id = 'm-lee'`).Scan(&revoked); err != nil || !revoked.Valid {
			t.Fatalf("다시 로그인이 철회를 풀었다: %v, %v", revoked, err)
		}
		// 코드를 낸 뒤 · 승인한 뒤에 철회됐다 - 교환이 철회를 안 푼다.
		addDevice(t, s, "m-lee2", "lee", false)
		g2, err := s.CreateDeviceCode(ctx, DeviceCodeRequest{Name: "x", MachineHint: "m-lee2"}, At(authT0))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.ApproveDeviceCode(ctx, g2.UserCode, AccountActor("lee"), At(authT0)); err != nil {
			t.Fatal(err)
		}
		if _, err := s.db.Exec(`UPDATE machine SET revoked_at = ?, revoked_by = ? WHERE id = 'm-lee2'`, fmtTime(authT0), OwnerAccountID); err != nil {
			t.Fatal(err)
		}
		if dl, err := s.ExchangeDeviceCode(ctx, g2.DeviceCode, "", "", At(authT0)); err != nil || dl.HintUsed || dl.MachineID == "m-lee2" {
			t.Fatalf("승인 뒤 철회된 행을 교환이 이어 썼다: %+v, %v", dl, err)
		}
		if err := s.db.QueryRow(`SELECT revoked_at FROM machine WHERE id = 'm-lee2'`).Scan(&revoked); err != nil || !revoked.Valid {
			t.Fatalf("교환이 철회를 풀었다: %v, %v", revoked, err)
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
			_, _, dl := loginWith(t, s, hint, "", account)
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
		// 없는 행: 구성원 승인이면 서버가 id 를 짓는다(남의 머신이 쓸 id 를 미리 차지 못 하게), 소유자 · 관리자 승인이면 그 id 다.
		if dl := login("m-brand-new", "kim"); dl.HintUsed || dl.MachineID == "m-brand-new" {
			t.Fatalf("구성원 승인이 없는 행을 힌트 id 로 만들었다: %+v", dl)
		}
		addAccount(t, s, "admin2", auth.RoleAdmin)
		for _, approver := range []string{OwnerAccountID, "admin2"} {
			hint := "m-new-by-" + approver
			if dl := login(hint, approver); !dl.HintUsed || dl.MachineID != hint {
				t.Fatalf("%s 승인이 없는 행을 힌트 id 로 안 만들었다: %+v", approver, dl)
			}
		}
	})
}

func TestDeviceCodeRefusals(t *testing.T) {
	bothEngines(t, func(t *testing.T, s *Store) {
		ctx := context.Background()
		addAccount(t, s, "kim", auth.RoleMember)
		addAccount(t, s, "admin2", auth.RoleAdmin)
		if _, err := s.CreateDeviceCode(ctx, DeviceCodeRequest{MachineHint: "../etc"}, At(authT0)); refusalCode(err) != RefuseDeviceBadInput {
			t.Fatalf("나쁜 힌트: %v", err)
		}
		g, err := s.CreateDeviceCode(ctx, DeviceCodeRequest{Name: "x"}, At(authT0))
		if err != nil {
			t.Fatal(err)
		}
		late := authT0.Add(DeviceCodeTTL)
		if _, err := s.ApproveDeviceCode(ctx, g.UserCode, AccountActor("kim"), At(late)); refusalCode(err) != RefuseDeviceCodeExpired {
			t.Fatalf("만료된 승인: %v", err)
		}
		if _, err := s.ApproveDeviceCode(ctx, "ZZZZ-ZZZZ", AccountActor("kim"), At(authT0)); refusalCode(err) != RefuseDeviceCodeUnknown {
			t.Fatalf("없는 코드: %v", err)
		}
		if _, err := s.ExchangeDeviceCode(ctx, "fdd_not-a-device-code", "", "", At(authT0)); refusalCode(err) != RefuseDeviceCodeUnknown {
			t.Fatalf("기기 토큰을 교환에 내밀었다: %v", err)
		}
		if _, err := s.ApproveDeviceCode(ctx, g.UserCode, AccountActor("kim"), At(authT0)); err != nil {
			t.Fatal(err)
		}
		if _, err := s.ExchangeDeviceCode(ctx, g.DeviceCode, "", "", At(late)); refusalCode(err) != RefuseDeviceCodeExpired {
			t.Fatalf("만료된 교환: %v", err)
		}
		// 승인 뒤 계정이 꺼지면 교환은 거절이다.
		g2, _ := s.CreateDeviceCode(ctx, DeviceCodeRequest{Name: "x"}, At(authT0))
		if _, err := s.ApproveDeviceCode(ctx, g2.UserCode, AccountActor("kim"), At(authT0)); err != nil {
			t.Fatal(err)
		}
		if _, err := s.SetAccountDisabled(ctx, "kim", true, Actor{}, At(authT0)); err != nil {
			t.Fatal(err)
		}
		if _, err := s.ExchangeDeviceCode(ctx, g2.DeviceCode, "", "", At(authT0)); refusalCode(err) != RefuseAccountDisabled {
			t.Fatalf("꺼진 계정의 교환: %v", err)
		}
		if _, err := s.ApproveDeviceCode(ctx, "ABCD-EFGH", AccountActor("kim"), At(authT0)); refusalCode(err) != RefuseAccountDisabled {
			t.Fatalf("꺼진 계정의 승인: %v", err)
		}
		// 만료된 코드는 다음 코드 내기가 치운다.
		if _, err := s.CreateDeviceCode(ctx, DeviceCodeRequest{Name: "x"}, At(late.Add(time.Second))); err != nil {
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
		g, err := s.CreateDeviceCode(ctx, DeviceCodeRequest{Name: "x", MachineHint: "m-race"}, At(authT0))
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
			_, err := s.ApproveDeviceCode(ctx, g.UserCode, AccountActor([]string{"kim", "lee"}[i%2]), At(authT0))
			return err
		}, RefuseDeviceCodeApproved)
		tokens := make([]string, n)
		race(func(i int) error {
			dl, err := s.ExchangeDeviceCode(ctx, g.DeviceCode, "", "", At(authT0))
			tokens[i] = dl.Token
			return err
		}, RefuseDeviceCodeIssued)
		var issued int
		if err := s.db.QueryRow(`SELECT count(*) FROM machine WHERE token_hash IS NOT NULL`).Scan(&issued); err != nil || issued != 1 {
			t.Fatalf("토큰 단 기기 행 %d, %v", issued, err)
		}
	})
}

// pendingOf 는 그 요청자의 대기 코드 수다(빈 글이면 전체).
func pendingOf(t *testing.T, s *Store, requester string) int {
	t.Helper()
	var n int
	q, args := `SELECT count(*) FROM device_code WHERE approved_by IS NULL`, []any{}
	if requester != "" {
		q, args = q+` AND requested_ip = ?`, []any{requester}
	}
	if err := s.db.QueryRow(q, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// TestDeviceCodeRequesterCapEvictsOnlyItsOwn 은 요청자 상한을 넘으면 그 요청자의 가장 오래된 대기 코드만 밀린다는 것이다(막음: 앞선 판은
// 전역에서 가장 오래된 코드를 밀어내 쏟아붓는 쪽이 남의 대기 코드를 골라 지웠다). 생성 이벤트에는 user_code 원문이 없다.
func TestDeviceCodeRequesterCapEvictsOnlyItsOwn(t *testing.T) {
	bothEngines(t, func(t *testing.T, s *Store) {
		ctx := context.Background()
		addAccount(t, s, "kim", auth.RoleMember)
		honest, err := s.CreateDeviceCode(ctx, DeviceCodeRequest{Name: "honest", IP: "192.0.2.7"}, At(authT0))
		if err != nil {
			t.Fatal(err)
		}
		var first DeviceCodeGrant
		for i := 0; i < devicePendingPerRequester+3; i++ {
			g, err := s.CreateDeviceCode(ctx, DeviceCodeRequest{Name: fmt.Sprint("flood-", i), IP: "198.51.100.9"}, At(authT0.Add(time.Duration(i+1)*time.Millisecond)))
			if err != nil {
				t.Fatal(err)
			}
			if i == 0 {
				first = g
			}
		}
		if n := pendingOf(t, s, "198.51.100.9"); n != devicePendingPerRequester {
			t.Fatalf("쏟아부은 요청자의 대기 코드 %d 건(%d 건이어야 한다)", n, devicePendingPerRequester)
		}
		if _, err := s.ExchangeDeviceCode(ctx, first.DeviceCode, "", "", At(authT0.Add(time.Second))); refusalCode(err) != RefuseDeviceCodeUnknown {
			t.Fatalf("쏟아부은 요청자의 가장 오래된 코드가 안 밀려났다: %v", err)
		}
		if n := pendingOf(t, s, "192.0.2.7"); n != 1 {
			t.Fatalf("남의 대기 코드가 밀려났다: %d 건", n)
		}
		if _, err := s.PreviewDeviceCode(ctx, honest.UserCode, "kim", authT0.Add(time.Second)); refusalCode(err) == RefuseDeviceCodeUnknown {
			t.Fatalf("남의 대기 코드를 못 찾는다: %v", err)
		}
		rows, err := s.db.Query(`SELECT payload FROM event WHERE kind = 'device_code.create'`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		for rows.Next() {
			var p string
			if err := rows.Scan(&p); err != nil {
				t.Fatal(err)
			}
			if strings.Contains(p, honest.UserCode) || strings.Contains(p, first.UserCode) || strings.Contains(p, "user_code") {
				t.Fatalf("생성 이벤트에 user_code 가 실렸다: %s", p)
			}
		}
	})
}

// TestDeviceCodeGlobalCapEvictsOnlyTheHeaviest 는 전역 상한에서 밀리는 것이 남보다 둘 이상 더 쥔 요청자의 코드뿐이라는 것이다(막음:
// 공격자가 조종하는 밀어내기). 새 요청자는 가장 많이 쥔 요청자의 가장 오래된 코드를 밀고, 모두 하나씩 쥐었으면 아무것도 안 밀고 거절한다.
func TestDeviceCodeGlobalCapEvictsOnlyTheHeaviest(t *testing.T) {
	bothEngines(t, func(t *testing.T, s *Store) {
		ctx := context.Background()
		at := func(i int) time.Time { return authT0.Add(time.Duration(i) * time.Millisecond) }
		// 요청자마다 상한만큼 - 전역 상한이 찬다.
		i := 0
		for r := 0; r < devicePendingMax/devicePendingPerRequester; r++ {
			for k := 0; k < devicePendingPerRequester; k++ {
				if _, err := s.CreateDeviceCode(ctx, DeviceCodeRequest{Name: "flood", IP: fmt.Sprintf("2001:db8:0:%x::/64", r)}, At(at(i))); err != nil {
					t.Fatal(err)
				}
				i++
			}
		}
		if n := pendingOf(t, s, ""); n != devicePendingMax {
			t.Fatalf("전제: 대기 코드 %d 건", n)
		}
		if _, err := s.CreateDeviceCode(ctx, DeviceCodeRequest{Name: "honest", IP: "192.0.2.7"}, At(at(i))); err != nil {
			t.Fatalf("전역 상한에서 새 요청자를 거절했다(한도를 넘은 쪽이 있다): %v", err)
		}
		i++
		if n := pendingOf(t, s, "2001:db8:0:0::/64"); n != devicePendingPerRequester-1 {
			t.Fatalf("가장 많이 쥐고 가장 오래된 요청자의 코드가 하나 밀려야 한다: %d 건", n)
		}
		if n := pendingOf(t, s, ""); n != devicePendingMax {
			t.Fatalf("대기 코드 %d 건(%d 건이어야 한다)", n, devicePendingMax)
		}
	})
	bothEngines(t, func(t *testing.T, s *Store) {
		ctx := context.Background()
		// 모두 하나씩 쥐었다 - 새 요청자(0)도, 이미 하나 쥔 요청자도 남의 코드를 못 민다.
		var honest DeviceCodeGrant
		for r := 0; r < devicePendingMax; r++ {
			g, err := s.CreateDeviceCode(ctx, DeviceCodeRequest{Name: "one", IP: fmt.Sprintf("198.51.%d.%d", r/250, r%250)}, At(authT0.Add(time.Duration(r)*time.Millisecond)))
			if err != nil {
				t.Fatal(err)
			}
			if r == 0 {
				honest = g
			}
		}
		for _, ip := range []string{"203.0.113.1", "198.51.0.5"} {
			if _, err := s.CreateDeviceCode(ctx, DeviceCodeRequest{Name: "attacker", IP: ip}, At(authT0.Add(time.Second))); refusalCode(err) != RefuseDeviceCodeBusy {
				t.Fatalf("%s: 모두 하나씩 쥔 상한에서 남의 코드를 밀었거나 거절하지 않았다: %v", ip, err)
			}
		}
		if n := pendingOf(t, s, "198.51.0.0"); n != 1 {
			t.Fatalf("가장 오래된 하나짜리 요청자의 코드가 밀렸다: %d 건", n)
		}
		if _, err := s.ExchangeDeviceCode(ctx, honest.DeviceCode, "", "", At(authT0.Add(time.Second))); refusalCode(err) != RefuseDeviceCodePending {
			t.Fatalf("하나짜리 요청자의 코드가 살아 있지 않다: %v", err)
		}
		if n := pendingOf(t, s, ""); n != devicePendingMax {
			t.Fatalf("거절이 행을 지웠다: %d 건", n)
		}
	})
}

// TestDeviceCodePredicatesStandAlone 은 승인 · 교환의 한 번 술어를 **앞 검사 없이** 따로 잰다(사소: 두 겹 - 앞의 조회와 조건부 UPDATE
// - 중 앞 겹만 시험에 걸려, 술어를 지워도 초록이었다). 겹마다 따로 빨강이 나야 한다.
func TestDeviceCodePredicatesStandAlone(t *testing.T) {
	bothEngines(t, func(t *testing.T, s *Store) {
		ctx := context.Background()
		addAccount(t, s, "kim", auth.RoleMember)
		addAccount(t, s, "lee", auth.RoleMember)
		g, err := s.CreateDeviceCode(ctx, DeviceCodeRequest{Name: "x"}, At(authT0))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.ApproveDeviceCode(ctx, g.UserCode, AccountActor("kim"), At(authT0)); err != nil {
			t.Fatal(err)
		}
		// 이미 승인된 행에 승인 술어만 다시: 바꾼 행이 0 이라 거절이고, 승인한 계정은 그대로다.
		err = s.Tx(ctx, func(tx *Tx) error { return approveDeviceCodeRow(tx, g.UserCode, "lee", authT0) })
		if refusalCode(err) != RefuseDeviceCodeApproved {
			t.Fatalf("승인 술어가 이미 승인된 행을 다시 승인했다: %v", err)
		}
		var by string
		if err := s.db.QueryRow(`SELECT approved_by FROM device_code WHERE user_code = ?`, g.UserCode).Scan(&by); err != nil || by != "kim" {
			t.Fatalf("승인한 계정이 바뀌었다: %q, %v", by, err)
		}
		if _, err := s.ExchangeDeviceCode(ctx, g.DeviceCode, "", "", At(authT0)); err != nil {
			t.Fatal(err)
		}
		// 이미 바꾼 행에 교환 술어만 다시: 거절이고, 행의 기기는 그대로다.
		err = s.Tx(ctx, func(tx *Tx) error { return issueDeviceCodeRow(tx, auth.Hash(g.DeviceCode), "m-other") })
		if refusalCode(err) != RefuseDeviceCodeIssued {
			t.Fatalf("교환 술어가 이미 바꾼 행을 다시 바꿨다: %v", err)
		}
		var issued string
		if err := s.db.QueryRow(`SELECT issued_machine FROM device_code WHERE user_code = ?`, g.UserCode).Scan(&issued); err != nil || issued == "m-other" {
			t.Fatalf("교환한 기기가 바뀌었다: %q, %v", issued, err)
		}
		// 철회된 기기 행에 토큰 달기 술어만: 거절이고, 행의 토큰 · 철회 표지는 그대로다(`revoked_at IS NULL`).
		addDevice(t, s, "m-gone", "kim", true)
		if _, err := s.db.Exec(`UPDATE machine SET revoked_at = ?, revoked_by = 'kim' WHERE id = 'm-gone'`, fmtTime(authT0)); err != nil {
			t.Fatal(err)
		}
		var before string
		_ = s.db.QueryRow(`SELECT token_hash FROM machine WHERE id = 'm-gone'`).Scan(&before)
		tok, _ := auth.NewToken(auth.DeviceToken)
		err = s.Tx(ctx, func(tx *Tx) error { return attachDeviceToken(tx, "m-gone", "kim", "x", tok, "", fmtTime(authT0)) })
		if refusalCode(err) != RefuseDeviceRevoked {
			t.Fatalf("토큰 달기 술어가 철회된 행에 토큰을 달았다: %v", err)
		}
		var after string
		var revoked sql.NullString
		if err := s.db.QueryRow(`SELECT token_hash, revoked_at FROM machine WHERE id = 'm-gone'`).Scan(&after, &revoked); err != nil || after != before || !revoked.Valid {
			t.Fatalf("철회된 행이 바뀌었다: %q→%q revoked=%v, %v", before, after, revoked, err)
		}
		// 승인 전 행에 교환 술어만: 승인 전이라 거절이다(`approved_by IS NOT NULL`).
		g2, _ := s.CreateDeviceCode(ctx, DeviceCodeRequest{Name: "x"}, At(authT0))
		err = s.Tx(ctx, func(tx *Tx) error { return issueDeviceCodeRow(tx, auth.Hash(g2.DeviceCode), "m-other") })
		if refusalCode(err) != RefuseDeviceCodeIssued {
			t.Fatalf("교환 술어가 승인 전 행을 바꿨다: %v", err)
		}
	})
}

// TestApproveDeviceCodeRechecksTheApproverInTheTx 는 기기 승인의 읽기 먼저(judgeDeviceRow - 잠금 0)와 쓰기 Tx 사이에 승인하는 사람이
// 사라지면 승인이 안 서는지 본다(두 엔진). 그 사이 로그아웃: 읽기 먼저는 세션을 안 보므로 잠금 안의 RequireActor 만 잰다. 그 사이 계정
// 끄기: 읽기 먼저가 지난 뒤 잠금을 기다리는 동안 끄기가 커밋된다. 둘 다 ErrActorGone 이고 그 코드는 승인되지 않는다(approved_by NULL).
func TestApproveDeviceCodeRechecksTheApproverInTheTx(t *testing.T) {
	bothEngines(t, func(t *testing.T, s *Store) {
		ctx := context.Background()
		addAccount(t, s, "kim", auth.RoleMember)
		code := func(name string) DeviceCodeGrant {
			t.Helper()
			g, err := s.CreateDeviceCode(ctx, DeviceCodeRequest{Name: name}, At(authT0))
			if err != nil {
				t.Fatal(err)
			}
			return g
		}

		gone := webActor(t, s, "kim", auth.NeedAccount)
		if _, _, err := s.EndWebSession(ctx, gone.Principal.WebSession); err != nil {
			t.Fatal(err)
		}
		g := code("logout")
		if _, err := s.ApproveDeviceCode(ctx, g.UserCode, gone, At(authT0)); !errors.Is(err, auth.ErrActorGone) {
			t.Fatalf("로그아웃한 세션의 승인: %v - ErrActorGone 이어야 한다", err)
		}
		if by := approvedBy(t, s, g.UserCode); by != "" {
			t.Fatalf("로그아웃한 세션이 기기를 승인했다(%s)", by)
		}

		// 끄기는 쓰기 잠금을 쥔 Tx 안에서 걸어 두고, 승인이 읽기 먼저를 지나 잠금 앞에 선 뒤 커밋한다. 창을 못 맞춘 판(끄기가 읽기
		// 먼저보다 먼저 보였다 - 시계가 한 번만 불렸다)은 다시 돈다.
		live := webActor(t, s, "kim", auth.NeedAccount)
		hit := false
		for try := 0; try < 5 && !hit; try++ {
			if _, err := s.db.Exec(`UPDATE account SET disabled_at = NULL WHERE id = 'kim'`); err != nil {
				t.Fatal(err)
			}
			g := code(fmt.Sprintf("disable-%d", try))
			h := hold(t, s.Tx, func(x *Tx) error {
				_, err := x.tx.ExecContext(x.ctx, `UPDATE account SET disabled_at = ? WHERE id = 'kim'`, fmtTime(authT0))
				return err
			})
			var calls sync.Mutex
			n := 0
			started := make(chan struct{})
			clock := func() time.Time {
				calls.Lock()
				defer calls.Unlock()
				if n++; n == 1 {
					close(started)
				}
				return authT0
			}
			done := make(chan error, 1)
			go func() {
				_, err := s.ApproveDeviceCode(ctx, g.UserCode, live, clock)
				done <- err
			}()
			<-started
			time.Sleep(50 * time.Millisecond) // 읽기 먼저(질의 한 번)가 끝나고 쓰기 잠금 앞에 설 때까지
			h.finish(t)
			err := <-done
			calls.Lock()
			inTx := n >= 2
			calls.Unlock()
			if !inTx {
				continue
			}
			hit = true
			if !errors.Is(err, auth.ErrActorGone) {
				t.Fatalf("읽기 먼저 뒤에 꺼진 계정의 승인: %v - 잠금 안 재판정의 ErrActorGone 이어야 한다", err)
			}
			if by := approvedBy(t, s, g.UserCode); by != "" {
				t.Fatalf("읽기 먼저 뒤에 꺼진 계정이 기기를 승인했다(%s)", by)
			}
		}
		if !hit {
			t.Fatal("다섯 판 다 끄기가 읽기 먼저보다 먼저 보였다 - 경합 창을 못 맞췄다")
		}
	})
}
