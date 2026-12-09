package store

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
)

// 초대 가입 · 암호 정하기 · 관리자 쓰기의 원장 시험(설계 「관리자 화면」). Postgres 원장에서 돈다(onLedger).

// fakeHash 는 원장 시험의 암호 해시 자리다 - 원장은 해시를 맞춰 보지 않고 그대로 담는다(argon2 는 표면이 잠금 밖에서 돈다).
const fakeHash = "$argon2id$v=19$m=19456,t=2,p=1$c2FsdHNhbHRzYWx0c2FsdA$aGFzaGhhc2hoYXNoaGFzaGhhc2hoYXNoaGFzaGhhc2g"

// webActor 는 그 계정의 화면 세션 하나를 열고 그 세션을 주체로 하는 Actor 다(화면 판정 need 를 Permit 으로).
func webActor(t *testing.T, s *Store, account string, need auth.ScreenNeed) Actor {
	t.Helper()
	var login WebLogin
	if err := s.Tx(context.Background(), func(tx *Tx) error {
		var err error
		login, err = tx.openWebSession(account, "test", authT0)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	var role string
	if err := s.db.QueryRow(`SELECT role FROM account WHERE id = ?`, account).Scan(&role); err != nil {
		t.Fatal(err)
	}
	return Actor{
		Principal: auth.Principal{Kind: auth.KindWeb, AccountID: account, Role: role, WebSession: login.IDHash, Screen: true},
		Permit:    auth.RequireScreen(need),
	}
}

func newInvite(t *testing.T, s *Store, by, role string) InviteGrant {
	t.Helper()
	g, err := s.CreateInvite(context.Background(), AccountActor(by), role, "", At(authT0))
	if err != nil {
		t.Fatal(err)
	}
	return g
}

func approvedBy(t *testing.T, s *Store, userCode string) string {
	t.Helper()
	var by *string
	if err := s.db.QueryRow(`SELECT approved_by FROM device_code WHERE user_code = ?`, userCode).Scan(&by); err != nil {
		t.Fatal(err)
	}
	if by == nil {
		return ""
	}
	return *by
}

func countRows(t *testing.T, s *Store, q string, args ...any) int {
	t.Helper()
	var n int
	if err := s.db.QueryRow(q, args...).Scan(&n); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	return n
}

// TestInviteSignupApprovesOnlyThePickedDevice 는 초대 가입의 자동 승인이 사람이 가입 화면에서 고른 그 초대의 기기 한 건만 듣는지
// 본다. 화면을 본 뒤 그 초대에 묶인 코드 · 초대 밖의 코드 · 다른 초대의 코드는 0번 승인된다.
// TestDeviceEventsNeverCarryTheUserCode 는 기기 코드의 어느 이벤트(만들기 · /device 승인 · 가입 승인)에도 사람 코드 원값이 없다는
// 것이다. 지연 이벤트는 Tx 가 되감겨도 남으므로(flushDeferred), 승인 이벤트에 실으면 커밋이 실패해 아직 대기인 코드가 /events 로 읽힌다.
func TestDeviceEventsNeverCarryTheUserCode(t *testing.T) {
	onLedger(t, func(t *testing.T, s *Store) {
		ctx := context.Background()
		addAccount(t, s, "boss", auth.RoleAdmin)
		inv := newInvite(t, s, "boss", auth.RoleMember)
		direct, err := s.CreateDeviceCode(ctx, DeviceCodeRequest{Name: "desk"}, At(authT0))
		if err != nil {
			t.Fatal(err)
		}
		bound, err := s.CreateDeviceCode(ctx, DeviceCodeRequest{Name: "laptop", Invite: inv.Token}, At(authT0))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.ApproveDeviceCode(ctx, direct.UserCode, AccountActor("boss"), At(authT0)); err != nil {
			t.Fatal(err)
		}
		if got, err := s.AcceptInvite(ctx, SignupRequest{Token: inv.Token, Login: "park", PasswordHash: fakeHash, UserCode: bound.UserCode}, At(authT0)); err != nil || !got.Device.Approved {
			t.Fatalf("가입 %+v, %v", got, err)
		}
		rows, err := s.db.QueryContext(ctx, `SELECT kind, payload FROM event WHERE kind LIKE 'device_code.%'`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		kinds := map[string]int{}
		for rows.Next() {
			var kind, payload string
			if err := rows.Scan(&kind, &payload); err != nil {
				t.Fatal(err)
			}
			kinds[kind]++
			for _, uc := range []string{direct.UserCode, bound.UserCode} {
				if strings.Contains(payload, uc) || strings.Contains(payload, strings.ReplaceAll(uc, "-", "")) {
					t.Errorf("%s 이벤트에 사람 코드 %s 가 있다: %s", kind, uc, payload)
				}
			}
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		if kinds["device_code.create"] != 2 || kinds["device_code.approve"] != 2 {
			t.Fatalf("본 이벤트 %v - 만들기 2 · 승인 2 를 봐야 이 단정이 닿는다", kinds)
		}
	})
}

func TestInviteSignupApprovesOnlyThePickedDevice(t *testing.T) {
	onLedger(t, func(t *testing.T, s *Store) {
		ctx := context.Background()
		addAccount(t, s, "boss", auth.RoleAdmin)
		inv := newInvite(t, s, "boss", auth.RoleMember)
		other := newInvite(t, s, "boss", auth.RoleMember)

		a, err := s.CreateDeviceCode(ctx, DeviceCodeRequest{Name: "laptop", Invite: inv.Token}, At(authT0))
		if err != nil || !a.InviteBound {
			t.Fatalf("초대에 묶은 코드 %+v, %v", a, err)
		}
		view, err := s.InviteView(ctx, inv.Token, authT0)
		if err != nil || len(view.Devices) != 1 || view.Devices[0].UserCode != a.UserCode || view.Role != auth.RoleMember {
			t.Fatalf("가입 화면 %+v, %v", view, err)
		}
		// 화면을 본 뒤에 같은 초대에 묶인 코드, 초대 밖의 코드, 다른 초대의 코드.
		late, _ := s.CreateDeviceCode(ctx, DeviceCodeRequest{Name: "late", Invite: inv.Token}, At(authT0))
		loose, _ := s.CreateDeviceCode(ctx, DeviceCodeRequest{Name: "loose"}, At(authT0))
		foreign, _ := s.CreateDeviceCode(ctx, DeviceCodeRequest{Name: "foreign", Invite: other.Token}, At(authT0))

		got, err := s.AcceptInvite(ctx, SignupRequest{Token: inv.Token, Login: "park", PasswordHash: fakeHash, UserCode: a.UserCode}, At(authT0))
		if err != nil || !got.Device.Approved || got.Device.UserCode != a.UserCode || got.Login != "park" || got.Role != auth.RoleMember {
			t.Fatalf("가입 %+v, %v", got, err)
		}
		var park string
		if err := s.db.QueryRow(`SELECT id FROM account WHERE login = 'park'`).Scan(&park); err != nil {
			t.Fatal(err)
		}
		if approvedBy(t, s, a.UserCode) != park {
			t.Fatal("고른 기기가 새 계정으로 승인되지 않았다")
		}
		for _, c := range []DeviceCodeGrant{late, loose, foreign} {
			if by := approvedBy(t, s, c.UserCode); by != "" {
				t.Fatalf("고르지 않은 코드 %s 가 %s 로 승인됐다", c.UserCode, by)
			}
		}
		// 다른 초대의 코드를 고르면 가입은 서되 그 기기는 승인되지 않는다(사유가 남는다).
		got2, err := s.AcceptInvite(ctx, SignupRequest{Token: other.Token, Login: "choi", PasswordHash: fakeHash, UserCode: late.UserCode}, At(authT0))
		if err != nil || got2.Device.Approved || got2.DeviceRefusal == "" {
			t.Fatalf("남의 초대 코드를 고른 가입 %+v, %v", got2, err)
		}
		if approvedBy(t, s, late.UserCode) != "" {
			t.Fatal("다른 초대의 가입이 이 초대의 코드를 승인했다")
		}
		// 초대는 한 번이다.
		if _, err := s.AcceptInvite(ctx, SignupRequest{Token: inv.Token, Login: "park2", PasswordHash: fakeHash}, At(authT0)); !errors.Is(err, ErrInviteRefused) {
			t.Fatalf("쓴 초대로 두 번째 가입: %v", err)
		}
		if _, err := s.InviteView(ctx, inv.Token, authT0); !errors.Is(err, ErrInviteRefused) {
			t.Fatalf("쓴 초대의 가입 화면: %v", err)
		}
		assertNoRawSecret(t, s, inv.Token, other.Token, got.Cookie, got2.Cookie)
	})
}

// TestInviteAndResetRefuseWithoutAWriteLock 는 틀린 토큰 · 없는 초대 · 꼴이 다른 토큰이 읽기로 먼저 거절되는지 본다 - 쓰기 잠금을 한
// 번도 안 잡는다(전역 쓰기 잠금을 쥔 채로 불러도 막히지 않고 곧장 거절된다).
func TestInviteAndResetRefuseWithoutAWriteLock(t *testing.T) {
	onLedger(t, func(t *testing.T, s *Store) {
		ctx := context.Background()
		addAccount(t, s, "boss", auth.RoleAdmin)
		inv := newInvite(t, s, "boss", auth.RoleMember)
		reset, err := s.IssueResetLink(ctx, "boss", AccountActor("boss"), At(authT0))
		if err != nil {
			t.Fatal(err)
		}
		wrongInvite, _ := auth.NewToken(auth.InviteToken)
		wrongReset, _ := auth.NewToken(auth.ResetToken)
		wrongCode, _ := auth.NewToken(auth.LoginCode)
		pending, err := s.CreateDeviceCode(ctx, DeviceCodeRequest{Name: "pending"}, At(authT0))
		if err != nil {
			t.Fatal(err)
		}
		hold := make(chan struct{})
		held := make(chan struct{})
		go func() {
			_ = s.Tx(ctx, func(*Tx) error { close(held); <-hold; return nil })
		}()
		<-held
		done := make(chan struct{})
		go func() {
			defer close(done)
			for _, tok := range []string{wrongInvite, reset.Token, "", "fdi_short"} {
				if _, err := s.AcceptInvite(ctx, SignupRequest{Token: tok, Login: "x", PasswordHash: fakeHash}, At(authT0)); !errors.Is(err, ErrInviteRefused) {
					t.Errorf("틀린 초대 %q: %v", tok, err)
				}
			}
			for _, tok := range []string{wrongReset, inv.Token, ""} {
				if _, err := s.ConsumeReset(ctx, tok, fakeHash, "", At(authT0)); !errors.Is(err, ErrResetRefused) {
					t.Errorf("틀린 재설정 %q: %v", tok, err)
				}
			}
			if _, err := s.ExchangeLoginCode(ctx, wrongCode, "", At(authT0)); !errors.Is(err, ErrLoginCodeRefused) {
				t.Errorf("틀린 로그인 코드: %v", err)
			}
			// 기기 코드 교환(CLI 폴링): 모르는 코드 · 승인 전 코드도 잠금을 안 기다린다.
			if _, err := s.ExchangeDeviceCode(ctx, "fdc_unknown", "", "", At(authT0)); refusalCode(err) != RefuseDeviceCodeUnknown {
				t.Errorf("모르는 기기 코드: %v", err)
			}
			if _, err := s.ExchangeDeviceCode(ctx, pending.DeviceCode, "", "", At(authT0)); refusalCode(err) != RefuseDeviceCodePending {
				t.Errorf("승인 전 기기 코드: %v", err)
			}
		}()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("틀린 토큰이 쓰기 잠금을 기다렸다 - 읽기로 먼저 거절해야 한다")
		}
		close(hold)
		<-done
	})
}

// TestConsumeExpiringWhileWaitingForTheLockIsZero 는 읽기 먼저 단계에서는 살아 있었는데 잠금을 쥔 뒤에는 끝난 초대 · 재설정 링크 ·
// 로그인 코드 · 기기 코드가 0번 소비되는지 본다(잠금 안의 시계로 다시 잰다).
func TestConsumeExpiringWhileWaitingForTheLockIsZero(t *testing.T) {
	onLedger(t, func(t *testing.T, s *Store) {
		ctx := context.Background()
		addAccount(t, s, "boss", auth.RoleAdmin)
		addAccount(t, s, "kim", auth.RoleMember)
		// lockWait 는 첫 시각만 before 이고 그 뒤로는 after 다 - 읽기 먼저(첫 부름)와 잠금 안(그 뒤)을 가른다.
		lockWait := func(before, after time.Time) Clock {
			var n atomic.Int32
			return func() time.Time {
				if n.Add(1) == 1 {
					return before
				}
				return after
			}
		}
		inv := newInvite(t, s, "boss", auth.RoleMember)
		if _, err := s.AcceptInvite(ctx, SignupRequest{Token: inv.Token, Login: "late", PasswordHash: fakeHash},
			lockWait(inv.ExpiresAt.Add(-time.Second), inv.ExpiresAt.Add(time.Second))); !errors.Is(err, ErrInviteRefused) {
			t.Fatalf("잠금을 기다리다 끝난 초대: %v", err)
		}
		if n := countRows(t, s, `SELECT count(*) FROM account WHERE login = 'late'`); n != 0 {
			t.Fatalf("끝난 초대로 계정 %d 개가 섰다", n)
		}
		if n := countRows(t, s, `SELECT count(*) FROM invite WHERE used_at IS NOT NULL`); n != 0 {
			t.Fatalf("끝난 초대가 쓰였다: %d", n)
		}

		r, err := s.IssueResetLink(ctx, "kim", AccountActor("boss"), At(authT0))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.ConsumeReset(ctx, r.Token, fakeHash, "", lockWait(r.ExpiresAt.Add(-time.Second), r.ExpiresAt.Add(time.Second))); !errors.Is(err, ErrResetRefused) {
			t.Fatalf("잠금을 기다리다 끝난 재설정: %v", err)
		}
		if n := countRows(t, s, `SELECT count(*) FROM password_reset`); n != 1 {
			t.Fatalf("끝난 재설정 링크가 지워졌다: %d", n)
		}
		if n := countRows(t, s, `SELECT count(*) FROM account WHERE id = 'kim' AND password_hash IS NOT NULL`); n != 0 {
			t.Fatal("끝난 재설정 링크로 암호가 바뀌었다")
		}

		code, err := s.RecoverAdmin(ctx, "boss", authT0)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.ExchangeLoginCode(ctx, code.Code, "", lockWait(code.ExpiresAt.Add(-time.Second), code.ExpiresAt.Add(time.Second))); !errors.Is(err, ErrLoginCodeRefused) {
			t.Fatalf("잠금을 기다리다 끝난 로그인 코드: %v", err)
		}
		if n := countRows(t, s, `SELECT count(*) FROM web_session WHERE account_id = 'boss'`); n != 1 {
			t.Fatalf("끝난 로그인 코드가 세션으로 바뀌었다(행 %d)", n)
		}

		g, err := s.CreateDeviceCode(ctx, DeviceCodeRequest{Name: "x"}, At(authT0))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.ApproveDeviceCode(ctx, g.UserCode, AccountActor("kim"), lockWait(g.ExpiresAt.Add(-time.Second), g.ExpiresAt.Add(time.Second))); refusalCode(err) == "" {
			t.Fatalf("잠금을 기다리다 끝난 기기 코드가 승인됐다: %v", err)
		}
		if approvedBy(t, s, g.UserCode) != "" {
			t.Fatal("끝난 기기 코드가 승인됐다")
		}

		// 승인된 코드의 교환(폴링)도 같다 - 읽기 먼저는 만료 전, 잠금 안은 만료 뒤.
		g2, err := s.CreateDeviceCode(ctx, DeviceCodeRequest{Name: "y"}, At(authT0))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.ApproveDeviceCode(ctx, g2.UserCode, AccountActor("kim"), At(authT0)); err != nil {
			t.Fatal(err)
		}
		if _, err := s.ExchangeDeviceCode(ctx, g2.DeviceCode, "", "", lockWait(g2.ExpiresAt.Add(-time.Second), g2.ExpiresAt.Add(time.Second))); refusalCode(err) != RefuseDeviceCodeExpired {
			t.Fatalf("잠금을 기다리다 끝난 기기 코드가 토큰으로 바뀌었다(또는 다른 거절): %v", err)
		}
		if n := countRows(t, s, `SELECT count(*) FROM device_code WHERE code_hash = ? AND issued_machine IS NOT NULL`, auth.Hash(g2.DeviceCode)); n != 0 {
			t.Fatalf("끝난 기기 코드가 토큰을 냈다(%d)", n)
		}
		// 초대 묶음: 잠금을 기다리는 사이 끝난 초대에 기기 코드를 묶지 않는다(묶인 코드 0).
		inv3 := newInvite(t, s, "boss", auth.RoleMember)
		if _, err := s.CreateDeviceCode(ctx, DeviceCodeRequest{Name: "z", Invite: inv3.Token},
			lockWait(inv3.ExpiresAt.Add(-time.Second), inv3.ExpiresAt.Add(time.Second))); !errors.Is(err, ErrInviteRefused) {
			t.Fatalf("잠금을 기다리다 끝난 초대에 기기 코드를 묶었다(또는 다른 거절): %v", err)
		}
		if n := countRows(t, s, `SELECT count(*) FROM device_code WHERE invite_id IS NOT NULL AND invite_id = (SELECT id FROM invite WHERE token_hash = ?)`, auth.Hash(inv3.Token)); n != 0 {
			t.Fatalf("끝난 초대에 묶인 기기 코드 %d", n)
		}
	})
}

// raceN 은 f 를 n 번 동시에 돌려 성공 수와 오류들을 돌려준다.
func raceN(n int, f func(i int) error) (int, []error) {
	var wg sync.WaitGroup
	errs := make([]error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) { defer wg.Done(); errs[i] = f(i) }(i)
	}
	wg.Wait()
	ok := 0
	for _, err := range errs {
		if err == nil {
			ok++
		}
	}
	return ok, errs
}

// TestInviteAndResetRacesStandOne 는 같은 초대로 동시 가입, 가입 대 거두기, 같은 재설정 링크로 동시 소비가 하나만 서는지 본다.
func TestInviteAndResetRacesStandOne(t *testing.T) {
	onLedger(t, func(t *testing.T, s *Store) {
		ctx := context.Background()
		addAccount(t, s, "boss", auth.RoleAdmin)
		addAccount(t, s, "kim", auth.RoleMember)
		const n = 6
		inv := newInvite(t, s, "boss", auth.RoleMember)
		ok, errs := raceN(n, func(i int) error {
			_, err := s.AcceptInvite(ctx, SignupRequest{Token: inv.Token, Login: "racer" + string(rune('a'+i)), PasswordHash: fakeHash}, At(authT0))
			return err
		})
		if ok != 1 {
			t.Fatalf("같은 초대로 동시 가입 %d 건 중 %d 건이 섰다: %v", n, ok, errs)
		}
		for _, err := range errs {
			if err != nil && !errors.Is(err, ErrInviteRefused) {
				t.Fatalf("동시 가입의 거절이 ErrInviteRefused 가 아니다: %v", err)
			}
		}
		if c := countRows(t, s, `SELECT count(*) FROM account WHERE login LIKE 'racer%'`); c != 1 {
			t.Fatalf("동시 가입으로 계정 %d 개", c)
		}

		// 가입 대 거두기: 둘 중 하나만 바꾼다.
		for round := 0; round < 4; round++ {
			v := newInvite(t, s, "boss", auth.RoleMember)
			var revoked bool
			var acceptErr, revokeErr error
			var wg sync.WaitGroup
			wg.Add(2)
			go func() {
				defer wg.Done()
				_, acceptErr = s.AcceptInvite(ctx, SignupRequest{Token: v.Token, Login: "rv" + string(rune('a'+round)), PasswordHash: fakeHash}, At(authT0))
			}()
			go func() {
				defer wg.Done()
				revoked, revokeErr = s.RevokeInvite(ctx, v.ID, AccountActor("boss"), At(authT0))
			}()
			wg.Wait()
			switch {
			case acceptErr == nil && refusalCode(revokeErr) == RefuseInviteUsed && !revoked:
			case errors.Is(acceptErr, ErrInviteRefused) && revokeErr == nil && revoked:
			default:
				t.Fatalf("가입 대 거두기: accept=%v revoke=(%v, %v)", acceptErr, revoked, revokeErr)
			}
			if c := countRows(t, s, `SELECT count(*) FROM invite WHERE id = ? AND used_at IS NOT NULL AND revoked_at IS NOT NULL`, v.ID); c != 0 {
				t.Fatal("쓴 초대가 거둬졌다")
			}
		}

		r, err := s.IssueResetLink(ctx, "kim", AccountActor("boss"), At(authT0))
		if err != nil {
			t.Fatal(err)
		}
		ok, errs = raceN(n, func(int) error { _, err := s.ConsumeReset(ctx, r.Token, fakeHash, "", At(authT0)); return err })
		if ok != 1 {
			t.Fatalf("같은 재설정 링크로 동시 %d 건 중 %d 건이 섰다: %v", n, ok, errs)
		}
		for _, err := range errs {
			if err != nil && !errors.Is(err, ErrResetRefused) {
				t.Fatalf("동시 재설정의 거절: %v", err)
			}
		}
		if c := countRows(t, s, `SELECT count(*) FROM web_session WHERE account_id = 'kim'`); c != 1 {
			t.Fatalf("동시 재설정 뒤 세션 %d 개 - 하나여야 한다", c)
		}
	})
}

// TestPasswordLoginLosesToResetAndDisable 는 암호를 맞춘 뒤 잠금을 기다리는 사이 재설정 · 끄기가 먼저 커밋되면 옛 해시로는 세션이 안
// 서는지, 동시에 돌아도 옛 암호로 연 세션이 살아남지 않는지 본다.
func TestPasswordLoginLosesToResetAndDisable(t *testing.T) {
	onLedger(t, func(t *testing.T, s *Store) {
		ctx := context.Background()
		addAccount(t, s, "boss", auth.RoleAdmin)
		addAccount(t, s, "kim", auth.RoleMember)
		if _, err := s.db.Exec(`UPDATE account SET password_hash = ? WHERE id = 'kim'`, "old-hash"); err != nil {
			t.Fatal(err)
		}
		c, err := s.PasswordCandidate(ctx, "kim")
		if err != nil || c.Hash != "old-hash" || c.AccountID != "kim" {
			t.Fatalf("후보 %+v, %v", c, err)
		}
		r, err := s.IssueResetLink(ctx, "kim", AccountActor("boss"), At(authT0))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.ConsumeReset(ctx, r.Token, "new-hash", "", At(authT0)); err != nil {
			t.Fatal(err)
		}
		if _, err := s.PasswordLogin(ctx, c, "", At(authT0)); !errors.Is(err, ErrPasswordRefused) {
			t.Fatalf("재설정 뒤 옛 해시 로그인: %v", err)
		}

		// 동시: 로그인이 먼저면 재설정이 그 세션을 지우고, 재설정이 먼저면 로그인이 거절된다 - 어느 쪽이든 끝에 남는 세션은 재설정의 것
		// 하나다.
		for round := 0; round < 4; round++ {
			if _, err := s.db.Exec(`UPDATE account SET password_hash = 'old-hash' WHERE id = 'kim'`); err != nil {
				t.Fatal(err)
			}
			if _, err := s.db.Exec(`DELETE FROM web_session WHERE account_id = 'kim'`); err != nil {
				t.Fatal(err)
			}
			r, err := s.IssueResetLink(ctx, "kim", AccountActor("boss"), At(authT0))
			if err != nil {
				t.Fatal(err)
			}
			c, _ := s.PasswordCandidate(ctx, "kim")
			var wg sync.WaitGroup
			var resetErr error
			wg.Add(2)
			go func() { defer wg.Done(); _, _ = s.PasswordLogin(ctx, c, "", At(authT0)) }()
			go func() { defer wg.Done(); _, resetErr = s.ConsumeReset(ctx, r.Token, "new-hash", "", At(authT0)) }()
			wg.Wait()
			if resetErr != nil {
				t.Fatal(resetErr)
			}
			if n := countRows(t, s, `SELECT count(*) FROM web_session WHERE account_id = 'kim'`); n != 1 {
				t.Fatalf("재설정과 옛 암호 로그인이 겹친 뒤 세션 %d 개 - 재설정의 것 하나여야 한다", n)
			}
		}

		// 끄기가 먼저 커밋되면 옛 후보로는 안 열린다.
		c, _ = s.PasswordCandidate(ctx, "kim")
		if _, err := s.SetAccountDisabled(ctx, "kim", true, AccountActor("boss"), At(authT0)); err != nil {
			t.Fatal(err)
		}
		if _, err := s.PasswordLogin(ctx, c, "", At(authT0)); !errors.Is(err, ErrPasswordRefused) {
			t.Fatalf("끈 뒤 로그인: %v", err)
		}
		if got, _ := s.PasswordCandidate(ctx, "kim"); got.Hash != "" {
			t.Fatal("꺼진 계정의 후보가 해시를 냈다")
		}
		// 꺼진 계정에는 재설정 링크를 안 내고, 이미 낸 링크도 안 듣는다.
		if _, err := s.IssueResetLink(ctx, "kim", AccountActor("boss"), At(authT0)); refusalCode(err) != RefuseAccountDisabled {
			t.Fatalf("꺼진 계정의 재설정 링크: %v", err)
		}
	})
}

// TestAdminWritesAfterDemotionWriteNothing 은 요청을 받을 때는 관리자였는데 쓰기 Tx 에 들어설 때는 아닌 주체(강등 · 로그아웃 · 끄기가
// 먼저 커밋됐다)의 관리자 쓰기가 원장을 하나도 안 바꾸는지 본다 - 행 · 이벤트 수까지.
func TestAdminWritesAfterDemotionWriteNothing(t *testing.T) {
	onLedger(t, func(t *testing.T, s *Store) {
		ctx := context.Background()
		addAccount(t, s, "boss", auth.RoleAdmin)
		addAccount(t, s, "deputy", auth.RoleAdmin)
		addAccount(t, s, "kim", auth.RoleMember)
		addDevice(t, s, "m-kim", "kim", true)
		inv := newInvite(t, s, "deputy", auth.RoleMember)
		admin := webActor(t, s, "boss", auth.NeedAdmin)

		snapshot := func() [6]int {
			return [6]int{
				countRows(t, s, `SELECT count(*) FROM invite`),
				countRows(t, s, `SELECT count(*) FROM invite WHERE revoked_at IS NOT NULL`),
				countRows(t, s, `SELECT count(*) FROM password_reset`),
				countRows(t, s, `SELECT count(*) FROM account WHERE role = 'admin' AND disabled_at IS NULL`),
				countRows(t, s, `SELECT count(*) FROM machine WHERE revoked_at IS NOT NULL`),
				countRows(t, s, `SELECT count(*) FROM event`),
			}
		}
		writes := map[string]func(Actor) error{
			"초대":  func(a Actor) error { _, err := s.CreateInvite(ctx, a, auth.RoleMember, "", At(authT0)); return err },
			"거두기": func(a Actor) error { _, err := s.RevokeInvite(ctx, inv.ID, a, At(authT0)); return err },
			"재설정": func(a Actor) error { _, err := s.IssueResetLink(ctx, "kim", a, At(authT0)); return err },
			"역할":  func(a Actor) error { _, err := s.SetAccountRole(ctx, "kim", auth.RoleAdmin, a, At(authT0)); return err },
			"끄기":  func(a Actor) error { _, err := s.SetAccountDisabled(ctx, "kim", true, a, At(authT0)); return err },
			"기기": func(a Actor) error {
				_, err := s.RevokeMachine(ctx, "m-kim", a.Principal, func(now auth.Principal, _ string) error { return a.Permit(now) }, At(authT0))
				return err
			},
			"프로젝트": func(a Actor) error { _, err := s.RemoveProject(ctx, "nope", a, At(authT0)); return err },
		}
		// 강등이 먼저 커밋됐다.
		if _, err := s.SetAccountRole(ctx, "boss", auth.RoleMember, webActor(t, s, "deputy", auth.NeedAdmin), At(authT0)); err != nil {
			t.Fatal(err)
		}
		before := snapshot()
		for name, w := range writes {
			var sr *auth.ScreenRefusedError
			if err := w(admin); !errors.As(err, &sr) || sr.Verdict.Code != auth.CodeAdminOnly {
				t.Errorf("강등 뒤 %s: %v", name, err)
			}
		}
		if after := snapshot(); after != before {
			t.Fatalf("강등 뒤 관리자 쓰기가 원장을 바꿨다: %v → %v", before, after)
		}

		// 로그아웃(세션 지움)이 먼저 커밋됐다 - 관리자 역할이어도 그 세션은 없다.
		gone := webActor(t, s, "deputy", auth.NeedAdmin)
		if _, _, err := s.EndWebSession(ctx, gone.Principal.WebSession); err != nil {
			t.Fatal(err)
		}
		before = snapshot() // 로그아웃 자체가 이벤트 하나를 남긴다
		for name, w := range writes {
			if err := w(gone); !errors.Is(err, auth.ErrActorGone) {
				t.Errorf("로그아웃 뒤 %s: %v", name, err)
			}
		}
		// 관리자 계정의 기기 토큰은 관리자 화면 주체가 아니다.
		device := Actor{Principal: auth.Principal{Kind: auth.KindDevice, AccountID: "deputy", Role: auth.RoleAdmin, MachineID: "m-kim"},
			Permit: auth.RequireScreen(auth.NeedAdmin)}
		if _, err := s.db.Exec(`UPDATE machine SET account_id = 'deputy' WHERE id = 'm-kim'`); err != nil {
			t.Fatal(err)
		}
		for name, w := range writes {
			var sr *auth.ScreenRefusedError
			if err := w(device); !errors.As(err, &sr) || sr.Verdict.Code != auth.CodeAccountScreenOnly {
				t.Errorf("관리자 기기 토큰의 %s: %v", name, err)
			}
		}
		if after := snapshot(); after != before {
			t.Fatalf("거절된 쓰기가 원장을 바꿨다: %v → %v", before, after)
		}
	})
}

// TestMutualDemotionLeavesAnAdmin 은 두 관리자가 서로를 동시에 내리면 하나만 서는지 본다 - 뒤에 선 쪽은 잠금 안에서 이미 관리자가
// 아니다. 관리자가 셋이라 「마지막 관리자」 거절은 이 경합을 가리지 않는다(셋째가 남아 있어 둘 다 그 판정은 통과한다).
func TestMutualDemotionLeavesAnAdmin(t *testing.T) {
	onLedger(t, func(t *testing.T, s *Store) {
		ctx := context.Background()
		for round := 0; round < 4; round++ {
			r := string(rune('0' + round))
			a, b, c := "a"+r, "b"+r, "c"+r
			for _, id := range []string{a, b, c} {
				addAccount(t, s, id, auth.RoleAdmin)
			}
			// 앞 판의 관리자는 내려 둔다 - 이 판의 셋만 관리자다.
			if _, err := s.db.Exec(`UPDATE account SET role = 'member' WHERE id NOT IN (?, ?, ?)`, a, b, c); err != nil {
				t.Fatal(err)
			}
			actA, actB := webActor(t, s, a, auth.NeedAdmin), webActor(t, s, b, auth.NeedAdmin)
			ok, errs := raceN(2, func(i int) error {
				if i == 0 {
					_, err := s.SetAccountRole(ctx, b, auth.RoleMember, actA, At(authT0))
					return err
				}
				_, err := s.SetAccountRole(ctx, a, auth.RoleMember, actB, At(authT0))
				return err
			})
			if ok != 1 {
				t.Fatalf("서로 내리기 2 건 중 %d 건이 섰다: %v", ok, errs)
			}
			for _, err := range errs {
				var sr *auth.ScreenRefusedError
				if err != nil && (!errors.As(err, &sr) || sr.Verdict.Code != auth.CodeAdminOnly) {
					t.Fatalf("뒤에 선 내리기의 거절이 관리자 아님이 아니다: %v", err)
				}
			}
			if n := countRows(t, s, `SELECT count(*) FROM account WHERE role = 'admin' AND disabled_at IS NULL`); n != 2 {
				t.Fatalf("서로 내린 뒤 켜진 관리자 %d 명 - 둘이어야 한다", n)
			}
		}
	})
}

// TestInviteAndResetPredicatesStandAlone 은 앞 조회 없이 한 번 술어만 불러도 이미 쓴 · 끝난 행을 다시 쓰지 않는지 본다.
func TestInviteAndResetPredicatesStandAlone(t *testing.T) {
	onLedger(t, func(t *testing.T, s *Store) {
		ctx := context.Background()
		addAccount(t, s, "boss", auth.RoleAdmin)
		addAccount(t, s, "kim", auth.RoleMember)
		used := newInvite(t, s, "boss", auth.RoleMember)
		if _, err := s.AcceptInvite(ctx, SignupRequest{Token: used.Token, Login: "park", PasswordHash: fakeHash}, At(authT0)); err != nil {
			t.Fatal(err)
		}
		live := newInvite(t, s, "boss", auth.RoleMember)
		// 거둔 초대 - 안 썼고 안 끝났다. 술어의 `revoked_at IS NULL` 만 이 행을 거른다.
		revoked := newInvite(t, s, "boss", auth.RoleMember)
		if changed, err := s.RevokeInvite(ctx, revoked.ID, AccountActor("boss"), At(authT0)); err != nil || !changed {
			t.Fatalf("거두기 %v, %v", changed, err)
		}
		for name, call := range map[string]func(*Tx) error{
			"쓴 초대":  func(tx *Tx) error { return useInviteRow(tx, used.ID, "kim", authT0) },
			"끝난 초대": func(tx *Tx) error { return useInviteRow(tx, live.ID, "kim", live.ExpiresAt) },
			"거둔 초대": func(tx *Tx) error { return useInviteRow(tx, revoked.ID, "kim", authT0) },
		} {
			if err := s.Tx(ctx, call); !errors.Is(err, ErrInviteRefused) {
				t.Fatalf("%s 술어: %v", name, err)
			}
		}
		if n := countRows(t, s, `SELECT count(*) FROM invite WHERE used_by = 'kim'`); n != 0 {
			t.Fatal("초대 술어가 쓴 · 끝난 · 거둔 행을 다시 썼다")
		}
		r, err := s.IssueResetLink(ctx, "kim", AccountActor("boss"), At(authT0))
		if err != nil {
			t.Fatal(err)
		}
		if err := s.Tx(ctx, func(tx *Tx) error { return useResetRow(tx, r.Token, r.ExpiresAt) }); !errors.Is(err, ErrResetRefused) {
			t.Fatalf("끝난 재설정 술어: %v", err)
		}
		if n := countRows(t, s, `SELECT count(*) FROM password_reset`); n != 1 {
			t.Fatal("재설정 술어가 끝난 행을 지웠다")
		}
		// 새 링크를 내면 앞선 링크는 안 듣는다(살아 있는 링크는 하나).
		r2, err := s.IssueResetLink(ctx, "kim", AccountActor("boss"), At(authT0))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.ResetView(ctx, r.Token, authT0); !errors.Is(err, ErrResetRefused) {
			t.Fatalf("앞선 재설정 링크: %v", err)
		}
		if f, err := s.ResetView(ctx, r2.Token, authT0); err != nil || f.Login != "kim" {
			t.Fatalf("새 재설정 링크 %+v, %v", f, err)
		}
		assertNoRawSecret(t, s, used.Token, live.Token, revoked.Token, r.Token, r2.Token)
	})
}

// TestRevokeInviteMissingIsNotFoundAndRepeatIsNoop 는 없는 초대는 404, 두 번째 거두기는 아무것도 안 바꾸는 성공, 쓴 초대는 거절인지
// 본다.
func TestRevokeInviteMissingIsNotFoundAndRepeatIsNoop(t *testing.T) {
	onLedger(t, func(t *testing.T, s *Store) {
		ctx := context.Background()
		addAccount(t, s, "boss", auth.RoleAdmin)
		var nf *NotFoundError
		if _, err := s.RevokeInvite(ctx, "nope", AccountActor("boss"), At(authT0)); !errors.As(err, &nf) || nf.Kind != NFInvite {
			t.Fatalf("없는 초대: %v", err)
		}
		v := newInvite(t, s, "boss", auth.RoleMember)
		if changed, err := s.RevokeInvite(ctx, v.ID, AccountActor("boss"), At(authT0)); err != nil || !changed {
			t.Fatalf("첫 거두기 %v, %v", changed, err)
		}
		events := countRows(t, s, `SELECT count(*) FROM event`)
		if changed, err := s.RevokeInvite(ctx, v.ID, AccountActor("boss"), At(authT0)); err != nil || changed {
			t.Fatalf("두 번째 거두기 %v, %v", changed, err)
		}
		if n := countRows(t, s, `SELECT count(*) FROM event`); n != events {
			t.Fatal("두 번째 거두기가 이벤트를 남겼다")
		}
		if _, err := s.AcceptInvite(ctx, SignupRequest{Token: v.Token, Login: "x", PasswordHash: fakeHash}, At(authT0)); !errors.Is(err, ErrInviteRefused) {
			t.Fatalf("거둔 초대로 가입: %v", err)
		}
		u := newInvite(t, s, "boss", auth.RoleMember)
		if _, err := s.AcceptInvite(ctx, SignupRequest{Token: u.Token, Login: "y", PasswordHash: fakeHash}, At(authT0)); err != nil {
			t.Fatal(err)
		}
		if _, err := s.RevokeInvite(ctx, u.ID, AccountActor("boss"), At(authT0)); refusalCode(err) != RefuseInviteUsed {
			t.Fatalf("쓴 초대 거두기: %v", err)
		}
		list, err := s.ListInvites(ctx, authT0)
		if err != nil || len(list) != 2 {
			t.Fatalf("초대 목록 %+v, %v", list, err)
		}
		states := map[string]InviteState{}
		for _, i := range list {
			states[i.ID] = i.State
		}
		if states[v.ID] != InviteRevoked || states[u.ID] != InviteUsed {
			t.Fatalf("초대 상태 %v", states)
		}
	})
}

// TestLosingAdminEndsTheLinksItIssued 는 관리자 자격을 잃으면(강등 · 끄기) 그 사람이 낸 안 쓴 초대 · 재설정 링크가 같은 Tx 에서 끝나는지,
// 다시 올리거나 켜도 안 살아나는지, 끈 계정 앞으로 난 재설정 링크도 끝나는지 본다. 낸 사람은 결과 화면에서 링크를 봤다.
func TestLosingAdminEndsTheLinksItIssued(t *testing.T) {
	onLedger(t, func(t *testing.T, s *Store) {
		ctx := context.Background()
		addAccount(t, s, "boss", auth.RoleAdmin)
		addAccount(t, s, "kim", auth.RoleAdmin)
		addAccount(t, s, "lee", auth.RoleMember)
		inv := newInvite(t, s, "kim", auth.RoleAdmin)
		bossReset, err := s.IssueResetLink(ctx, "boss", AccountActor("kim"), At(authT0))
		if err != nil {
			t.Fatal(err)
		}
		leeReset, err := s.IssueResetLink(ctx, "lee", AccountActor("boss"), At(authT0))
		if err != nil {
			t.Fatal(err)
		}
		keep := newInvite(t, s, "boss", auth.RoleMember)

		// boss 가 kim 을 내린다 → kim 이 낸 초대 · 재설정은 끝나고, boss 가 낸 것은 남는다.
		if _, err := s.SetAccountRole(ctx, "kim", auth.RoleMember, AccountActor("boss"), At(authT0)); err != nil {
			t.Fatal(err)
		}
		if _, err := s.SetAccountRole(ctx, "kim", auth.RoleAdmin, AccountActor("boss"), At(authT0)); err != nil {
			t.Fatal(err)
		}
		if _, err := s.AcceptInvite(ctx, SignupRequest{Token: inv.Token, Login: "mallory", PasswordHash: fakeHash}, At(authT0)); !errors.Is(err, ErrInviteRefused) {
			t.Fatalf("강등된 관리자가 낸 초대로 가입했다: %v", err)
		}
		if _, err := s.ConsumeReset(ctx, bossReset.Token, fakeHash, "", At(authT0)); !errors.Is(err, ErrResetRefused) {
			t.Fatalf("강등된 관리자가 낸 재설정 링크로 남의 암호를 정했다: %v", err)
		}
		if n := countRows(t, s, `SELECT count(*) FROM invite WHERE id = ? AND revoked_at IS NULL`, keep.ID); n != 1 {
			t.Fatal("다른 관리자가 낸 초대까지 끝났다")
		}

		// lee 를 끄면 lee 앞으로 난 재설정 링크도 끝난다 - 다시 켜도 그 링크는 안 산다.
		if _, err := s.SetAccountDisabled(ctx, "lee", true, AccountActor("boss"), At(authT0)); err != nil {
			t.Fatal(err)
		}
		if _, err := s.SetAccountDisabled(ctx, "lee", false, AccountActor("boss"), At(authT0)); err != nil {
			t.Fatal(err)
		}
		if _, err := s.ConsumeReset(ctx, leeReset.Token, fakeHash, "", At(authT0)); !errors.Is(err, ErrResetRefused) {
			t.Fatalf("끈 뒤 다시 켠 계정의 옛 재설정 링크가 통했다: %v", err)
		}

		// 관리자를 끄면 그 관리자가 낸 초대도 끝난다.
		if _, err := s.SetAccountDisabled(ctx, "boss", true, AccountActor("kim"), At(authT0)); err != nil {
			t.Fatal(err)
		}
		if n := countRows(t, s, `SELECT count(*) FROM invite WHERE id = ? AND revoked_at IS NULL`, keep.ID); n != 0 {
			t.Fatal("꺼진 관리자가 낸 초대가 살아 있다")
		}
	})
}

// TestDeviceActorLosesItsWritesWhenTheTokenRotates 는 게이트가 지은 기기 주체(토큰 지문을 든다)가, 같은 기기 행의 토큰이 그사이 갈렸으면
// 쓰기 Tx 의 재검사에서 떨어지는지 본다. 새 토큰의 주체는 그대로 쓴다.
func TestDeviceActorLosesItsWritesWhenTheTokenRotates(t *testing.T) {
	onLedger(t, func(t *testing.T, s *Store) {
		ctx := context.Background()
		addAccount(t, s, "boss", auth.RoleAdmin)
		addAccount(t, s, "kim", auth.RoleAdmin)
		login := func(proof string) DeviceLogin {
			t.Helper()
			g, err := s.CreateDeviceCode(ctx, DeviceCodeRequest{Name: "laptop", MachineHint: "m-kim", Proof: proof}, At(authT0))
			if err != nil {
				t.Fatal(err)
			}
			if _, err := s.ApproveDeviceCode(ctx, g.UserCode, AccountActor("kim"), At(authT0)); err != nil {
				t.Fatal(err)
			}
			dl, err := s.ExchangeDeviceCode(ctx, g.DeviceCode, "", proof, At(authT0))
			if err != nil {
				t.Fatal(err)
			}
			return dl
		}
		actorOf := func(dl DeviceLogin) Actor {
			p := auth.Principal{Kind: auth.KindDevice, AccountID: "kim", Role: auth.RoleAdmin, MachineID: dl.MachineID,
				DeviceToken: auth.Hash(dl.Token)}
			return Actor{Principal: p, Permit: auth.RequireAdmin}
		}
		old := login("")
		fresh := login(old.Token)
		if fresh.MachineID != old.MachineID {
			t.Fatalf("다시 로그인이 같은 기기 행을 잇지 않았다: %q → %q", old.MachineID, fresh.MachineID)
		}
		if _, err := s.CreateInvite(ctx, actorOf(old), auth.RoleMember, "", At(authT0)); !errors.Is(err, auth.ErrActorGone) {
			t.Fatalf("갈린 옛 토큰의 주체가 썼다: %v", err)
		}
		if _, err := s.CreateInvite(ctx, actorOf(fresh), auth.RoleMember, "", At(authT0)); err != nil {
			t.Fatalf("지금 토큰의 주체가 못 썼다: %v", err)
		}
	})
}

// addApprovedCode 는 계정 account 로 승인됐지만 아직 토큰으로 안 바꾼 기기 코드 하나를 넣는다.
func addApprovedCode(t *testing.T, s *Store, hash, userCode, account string) {
	t.Helper()
	at, exp := fmtTime(authT0), fmtTime(authT0.Add(DeviceCodeTTL))
	if _, err := s.db.Exec(`INSERT INTO device_code(code_hash, user_code, requested_name, requested_ip, requested_at, expires_at, approved_by,
		approved_at) VALUES (?, ?, 'x', '192.0.2.1', ?, ?, ?, ?)`, hash, userCode, at, exp, account, at); err != nil {
		t.Fatal(err)
	}
}

// TestResetRevokesTheAccountsDeviceTokens 는 재설정이 그 계정의 살아 있는 기기 토큰을 모두 기기 철회와 같은 꼴(원장 표지 · 이벤트)로
// 끊고, 승인만 된 기기 코드를 지우며, 다른 계정의 기기 · 코드와 토큰 없는 옛 머신 · 이미 철회된 기기는 그대로 두는지 본다.
func TestResetRevokesTheAccountsDeviceTokens(t *testing.T) {
	onLedger(t, func(t *testing.T, s *Store) {
		ctx := context.Background()
		addAccount(t, s, "boss", auth.RoleAdmin)
		addAccount(t, s, "kim", auth.RoleMember)
		addAccount(t, s, "lee", auth.RoleMember)
		k1, k2 := addDevice(t, s, "m-kim1", "kim", true), addDevice(t, s, "m-kim2", "kim", true)
		addDevice(t, s, "m-kim-old", "kim", false)
		gone := addDevice(t, s, "m-kim-gone", "kim", true)
		if _, err := s.db.Exec(`UPDATE machine SET revoked_at = 'earlier', revoked_by = 'boss' WHERE id = 'm-kim-gone'`); err != nil {
			t.Fatal(err)
		}
		lee := addDevice(t, s, "m-lee", "lee", true)
		addApprovedCode(t, s, "h-kim", "KKKK-KKKK", "kim")
		addApprovedCode(t, s, "h-lee", "LLLL-LLLL", "lee")
		// 실제 코드 둘: 승인만 된 것(재설정 뒤 교환이 거절돼야 한다)과 이미 토큰으로 바꾼 것(재설정 뒤에도 「이미 썼다」여야 한다).
		code := func(name string) DeviceCodeGrant {
			g, err := s.CreateDeviceCode(ctx, DeviceCodeRequest{Name: name, IP: "192.0.2.9"}, At(authT0))
			if err != nil {
				t.Fatal(err)
			}
			if _, err := s.ApproveDeviceCode(ctx, g.UserCode, AccountActor("kim"), At(authT0)); err != nil {
				t.Fatal(err)
			}
			return g
		}
		pending, used := code("pending"), code("used")
		usedLogin, err := s.ExchangeDeviceCode(ctx, used.DeviceCode, "", "", At(authT0))
		if err != nil {
			t.Fatal(err)
		}
		usedHash := auth.Hash(used.DeviceCode)

		r, err := s.IssueResetLink(ctx, "kim", AccountActor("boss"), At(authT0))
		if err != nil {
			t.Fatal(err)
		}
		got, err := s.ConsumeReset(ctx, r.Token, fakeHash, "", At(authT0))
		if err != nil {
			t.Fatal(err)
		}
		if got.RevokedDevices != 3 || got.DroppedCodes != 2 {
			t.Fatalf("재설정이 철회한 기기 %d 대 · 지운 코드 %d 개 - 3 · 2 여야 한다", got.RevokedDevices, got.DroppedCodes)
		}
		for _, tok := range []string{k1, k2, usedLogin.Token} {
			if f, err := s.DeviceCredential(ctx, auth.Hash(tok)); err != nil || !f.Revoked {
				t.Fatalf("재설정 뒤 kim 의 기기 토큰이 살아 있다 %+v, %v", f, err)
			}
		}
		if f, err := s.DeviceCredential(ctx, auth.Hash(lee)); err != nil || f.Revoked || f.Disabled {
			t.Fatalf("kim 의 재설정이 lee 의 기기를 건드렸다 %+v, %v", f, err)
		}
		if n := countRows(t, s, `SELECT count(*) FROM machine WHERE id IN ('m-kim1', 'm-kim2', ?) AND revoked_at = ? AND revoked_by = 'kim'`,
			usedLogin.MachineID, fmtTime(authT0)); n != 3 {
			t.Fatalf("철회 표지(시각 · 누가)가 기기 철회와 다르다(%d 행)", n)
		}
		if n := countRows(t, s, `SELECT count(*) FROM machine WHERE id = 'm-kim-gone' AND revoked_at = 'earlier' AND revoked_by = 'boss'`); n != 1 {
			t.Fatal("이미 철회된 기기의 표지를 다시 썼다")
		}
		if n := countRows(t, s, `SELECT count(*) FROM machine WHERE id = 'm-kim-old' AND revoked_at IS NULL AND token_hash IS NULL`); n != 1 {
			t.Fatal("토큰 없는 옛 머신을 건드렸다")
		}
		// 이벤트는 기기 철회와 같은 꼴(machine.revoke 기기마다 하나)이고 via 로 재설정임을 가른다.
		if n := countRows(t, s, `SELECT count(*) FROM event WHERE kind = 'machine.revoke'`); n != 3 {
			t.Fatalf("machine.revoke %d 건 - 철회한 기기마다 하나여야 한다", n)
		}
		machines := []string{"m-kim1", "m-kim2", usedLogin.MachineID}
		slices.Sort(machines)
		for _, m := range machines {
			if n := countRows(t, s, `SELECT count(*) FROM event WHERE kind = 'machine.revoke' AND payload::jsonb @> jsonb_build_object(
				'machine_id', ?::text, 'account_id', 'kim', 'by', 'kim', 'via', 'reset_link')`, m); n != 1 {
				t.Fatalf("%s 의 machine.revoke 꼴이 다르다", m)
			}
		}
		if n := countRows(t, s, `SELECT count(*) FROM device_code WHERE code_hash IN ('h-kim', ?)`, auth.Hash(pending.DeviceCode)); n != 0 {
			t.Fatal("kim 으로 승인된 기기 코드가 재설정 뒤에도 남아 교환할 수 있다")
		}
		if n := countRows(t, s, `SELECT count(*) FROM device_code WHERE code_hash = 'h-lee'`); n != 1 {
			t.Fatal("kim 의 재설정이 lee 의 기기 코드를 지웠다")
		}
		// 이미 바꾼 코드는 남는다 - 그 재폴링은 「모르는 코드」가 아니라 계속 「이미 썼다」다.
		if n := countRows(t, s, `SELECT count(*) FROM device_code WHERE code_hash = ? AND issued_machine = ?`, usedHash,
			usedLogin.MachineID); n != 1 {
			t.Fatal("재설정이 이미 토큰으로 바꾼 기기 코드까지 지웠다")
		}
		if _, err := s.ExchangeDeviceCode(ctx, used.DeviceCode, "", "", At(authT0)); refusalCode(err) != RefuseDeviceCodeIssued {
			t.Fatalf("재설정 뒤 이미 쓴 코드의 재폴링: %v - %s 여야 한다", err, RefuseDeviceCodeIssued)
		}
		// 승인만 된 코드를 재설정 뒤에 실제로 교환하면 거절이고 기기 행이 하나도 안 생긴다.
		before := countRows(t, s, `SELECT count(*) FROM machine`)
		if _, err := s.ExchangeDeviceCode(ctx, pending.DeviceCode, "", "", At(authT0)); refusalCode(err) != RefuseDeviceCodeUnknown {
			t.Fatalf("재설정 뒤 승인만 된 코드의 교환: %v - %s 여야 한다", err, RefuseDeviceCodeUnknown)
		}
		if n := countRows(t, s, `SELECT count(*) FROM machine`); n != before {
			t.Fatalf("거절된 교환이 기기 행을 %d → %d 로 바꿨다", before, n)
		}
		if n := countRows(t, s, `SELECT count(*) FROM machine WHERE account_id = 'kim' AND `+liveDevice); n != 0 {
			t.Fatalf("재설정 뒤 kim 의 살아 있는 기기 토큰 %d 개", n)
		}
		// 재설정 기록은 업무와 같은 Tx 에 들어가(커밋 표시) 철회한 기기 id 를 모두 싣는다.
		ids, _ := json.Marshal(machines)
		if n := countRows(t, s, `SELECT count(*) FROM event WHERE kind = 'account.password_set' AND payload::jsonb @> jsonb_build_object(
			'devices_revoked', 3, 'device_codes_dropped', 2, 'via', 'reset_link', 'tx', 'committed', 'machine_ids', ?::jsonb)`,
			string(ids)); n != 1 {
			t.Fatal("password_set 이벤트에 철회 수 · 기기 id · 커밋 표시가 없다")
		}
		assertNoRawSecret(t, s, k1, k2, gone, lee, r.Token, pending.DeviceCode, used.DeviceCode, usedLogin.Token)
	})
}

// TestResetAndDeviceRevokeRaceStandOnce 는 같은 기기를 철회하는 관리자와 그 계정의 재설정이 동시에 돌아도 둘 다 서고, 기기는 한 번만
// 철회되며(표지 하나 · machine.revoke 하나), 어느 쪽이 먼저든 끝에 그 계정의 기기 토큰이 하나도 안 남는지 본다.
func TestResetAndDeviceRevokeRaceStandOnce(t *testing.T) {
	onLedger(t, func(t *testing.T, s *Store) {
		ctx := context.Background()
		addAccount(t, s, "boss", auth.RoleAdmin)
		addAccount(t, s, "kim", auth.RoleMember)
		allow := func(auth.Principal, string) error { return nil }
		for round := 0; round < 6; round++ {
			m := "m-race" + string(rune('a'+round))
			other := m + "-2"
			addDevice(t, s, m, "kim", true)
			addDevice(t, s, other, "kim", true)
			r, err := s.IssueResetLink(ctx, "kim", AccountActor("boss"), At(authT0))
			if err != nil {
				t.Fatal(err)
			}
			var wg sync.WaitGroup
			var resetErr, revokeErr error
			var res ResetResult
			var rev Revocation
			wg.Add(2)
			go func() { defer wg.Done(); res, resetErr = s.ConsumeReset(ctx, r.Token, fakeHash, "", At(authT0)) }()
			go func() {
				defer wg.Done()
				rev, revokeErr = s.RevokeMachine(ctx, m, auth.Principal{AccountID: "boss"}, allow, At(authT0))
			}()
			wg.Wait()
			if resetErr != nil || revokeErr != nil {
				t.Fatalf("재설정 대 철회: reset=%v revoke=%v", resetErr, revokeErr)
			}
			// 철회가 먼저면 재설정은 남은 하나만, 재설정이 먼저면 철회는 쓰기 0 이다.
			switch {
			case rev.Changed && res.RevokedDevices == 1:
			case !rev.Changed && res.RevokedDevices == 2:
			default:
				t.Fatalf("재설정 대 철회의 몫이 겹치거나 빠졌다: revoke.Changed=%v reset=%d", rev.Changed, res.RevokedDevices)
			}
			via := revokeViaReset
			if rev.Changed {
				via = revokeViaDevice
			}
			if n := countRows(t, s, `SELECT count(*) FROM event WHERE kind = 'machine.revoke' AND payload::jsonb ->> 'machine_id' = ?`, m); n != 1 {
				t.Fatalf("%s 의 machine.revoke %d 건 - 한 번이어야 한다", m, n)
			}
			if n := countRows(t, s, `SELECT count(*) FROM event WHERE kind = 'machine.revoke' AND payload::jsonb ->> 'machine_id' = ?
				AND payload::jsonb ->> 'via' = ?`, m, via); n != 1 {
				t.Fatalf("%s 의 machine.revoke 가 철회한 길(%s)을 안 싣는다", m, via)
			}
			if n := countRows(t, s, `SELECT count(*) FROM machine WHERE account_id = 'kim' AND token_hash IS NOT NULL AND revoked_at IS NULL`); n != 0 {
				t.Fatalf("재설정 대 철회 뒤 kim 의 기기 토큰 %d 개가 살아 있다", n)
			}
		}
	})
}

// TestRevokeMachineRowRefusesALockOnAnotherRow 는 철회의 한 자리가 받은 잠금이 그 기기 행도 그 계정 행도 아니면(다른 기기 · 다른 계정 ·
// 다른 표의 같은 id · 영값) 아무것도 안 쓰고 거절하는지, 그 기기 행이나 그 계정 행의 잠금이면 서는지 본다 - 소스 감사
// (TestCredentialWritesTakeTheCredRowLockFirst)가 못 보는 실행 길의 같은 약속이다.
func TestRevokeMachineRowRefusesALockOnAnotherRow(t *testing.T) {
	onLedger(t, func(t *testing.T, s *Store) {
		ctx := context.Background()
		addAccount(t, s, "kim", auth.RoleMember)
		addAccount(t, s, "lee", auth.RoleMember)
		addDevice(t, s, "m-kim", "kim", true)
		addDevice(t, s, "m-lee", "lee", true)
		revokeUnder := func(tbl credRow, id string) error {
			return s.Tx(ctx, func(tx *Tx) error {
				lk := credLock{}
				if tbl != "" {
					var err error
					if lk, err = lockCredRow(tx, tbl, id); err != nil {
						return err
					}
				}
				return revokeMachineRow(tx, lk, "m-kim", "kim", "kim", revokeViaReset, authT0)
			})
		}
		for _, c := range []struct {
			name string
			tbl  credRow
			id   string
		}{{"잠금 없음", "", ""}, {"다른 기기", credMachine, "m-lee"}, {"다른 계정", credAccount, "lee"},
			{"계정 표에 기기 id", credAccount, "m-kim"}, {"기기 표에 계정 id", credMachine, "kim"}} {
			if err := revokeUnder(c.tbl, c.id); err == nil {
				t.Fatalf("%s: 잠금 밖의 철회가 섰다", c.name)
			}
			if n := countRows(t, s, `SELECT count(*) FROM machine WHERE revoked_at IS NOT NULL`); n != 0 {
				t.Fatalf("%s: 거절된 철회가 %d 행을 바꿨다", c.name, n)
			}
		}
		for _, c := range []struct {
			tbl credRow
			id  string
		}{{credMachine, "m-kim"}, {credAccount, "kim"}} {
			if err := revokeUnder(c.tbl, c.id); err != nil {
				t.Fatalf("%s %s 잠금 아래 철회: %v", c.tbl, c.id, err)
			}
			if _, err := s.db.Exec(`UPDATE machine SET revoked_at = NULL, revoked_by = NULL WHERE id = 'm-kim'`); err != nil {
				t.Fatal(err)
			}
		}
	})
}
