package store

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
)

// 계정 판정 길(store/auth.go)의 시험. 두 엔진에서 같은 단정을 돈다 - 운영 원장이 Postgres 다.

var authT0 = time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC)

func refusalCode(err error) string {
	var re *AccountRefusedError
	if errors.As(err, &re) {
		return re.Code
	}
	return ""
}

func addAccount(t *testing.T, s *Store, id, role string) {
	t.Helper()
	if _, err := s.db.Exec(`INSERT INTO account(id, login, display_name, role, created_at) VALUES (?, ?, ?, ?, ?)`,
		id, id, id, role, fmtTime(authT0)); err != nil {
		t.Fatal(err)
	}
}

// addDevice 는 계정에 딸린 기기 하나를 넣고 그 기기 토큰 원값을 돌려준다. token=false 면 토큰 없는 옛 머신이다.
func addDevice(t *testing.T, s *Store, id, account string, token bool) string {
	t.Helper()
	var raw string
	var hash any
	if token {
		v, err := auth.NewToken(auth.DeviceToken)
		if err != nil {
			t.Fatal(err)
		}
		raw, hash = v, auth.Hash(v)
	}
	if _, err := s.db.Exec(`INSERT INTO machine(id, hostname, first_seen, last_seen, account_id, name, token_hash)
		VALUES (?, ?, ?, ?, ?, ?, ?)`, id, id, fmtTime(authT0), fmtTime(authT0), account, id, hash); err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestBootstrapAdminOpensOnceAndOnlyWithNoAdmins(t *testing.T) {
	bothEngines(t, func(t *testing.T, s *Store) {
		ctx := context.Background()
		if n, err := s.AdminCount(ctx); err != nil || n != 0 {
			t.Fatalf("빈 원장 관리자 수 = %d, %v", n, err)
		}
		if _, err := s.BootstrapAdmin(ctx, "Bad Login", "", "", authT0); refusalCode(err) != RefuseBadLogin {
			t.Fatalf("나쁜 로그인 이름: %v", err)
		}
		g, err := s.BootstrapAdmin(ctx, "admin", "", "a@example.invalid", authT0)
		if err != nil {
			t.Fatal(err)
		}
		if k, ok := auth.KindOf(g.Code); !ok || k != auth.LoginCode || !g.ExpiresAt.Equal(authT0.Add(auth.LoginCodeTTL)) {
			t.Fatalf("로그인 코드 %+v", g)
		}
		if n, _ := s.AdminCount(ctx); n != 1 {
			t.Fatalf("부트스트랩 뒤 관리자 수 = %d", n)
		}
		if _, err := s.BootstrapAdmin(ctx, "second", "", "", authT0); refusalCode(err) != RefuseBootstrapClosed {
			t.Fatalf("관리자가 생긴 뒤 부트스트랩이 또 섰다: %v", err)
		}
		// 꺼진 관리자도 센다 - 관리자를 끄고 부트스트랩을 다시 열어 FD_TOKEN 으로 새 관리자를 세우는 길을 안 만든다.
		addAccount(t, s, "other-admin", auth.RoleAdmin)
		if _, err := s.SetAccountDisabled(ctx, g.AccountID, true, Actor{}, At(authT0)); err != nil {
			t.Fatal(err)
		}
		if _, err := s.SetAccountDisabled(ctx, "other-admin", true, Actor{}, At(authT0)); refusalCode(err) != RefuseLastAdmin {
			t.Fatalf("마지막 관리자 끄기: %v", err)
		}
		if n, _ := s.AdminCount(ctx); n != 2 {
			t.Fatalf("꺼진 관리자를 안 셌다: %d", n)
		}
		// 원장에는 코드의 지문만 남는다.
		assertNoRawSecret(t, s, g.Code)
	})
}

func TestBootstrapAdminRaceStandsOne(t *testing.T) {
	bothEngines(t, func(t *testing.T, s *Store) {
		ctx := context.Background()
		const n = 6
		var wg sync.WaitGroup
		errs := make([]error, n)
		for i := 0; i < n; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				_, errs[i] = s.BootstrapAdmin(ctx, "admin"+string(rune('a'+i)), "", "", authT0)
			}(i)
		}
		wg.Wait()
		ok := 0
		for _, err := range errs {
			switch {
			case err == nil:
				ok++
			case refusalCode(err) != RefuseBootstrapClosed:
				t.Errorf("동시 부트스트랩의 거절이 bootstrap_closed 가 아니다: %v", err)
			}
		}
		if ok != 1 {
			t.Fatalf("동시 부트스트랩 %d 건 중 %d 건이 섰다 - 하나여야 한다", n, ok)
		}
		if c, _ := s.AdminCount(ctx); c != 1 {
			t.Fatalf("관리자 수 = %d", c)
		}
	})
}

func TestLoginCodeIsOneTimeAndBecomesASession(t *testing.T) {
	bothEngines(t, func(t *testing.T, s *Store) {
		ctx := context.Background()
		g, err := s.BootstrapAdmin(ctx, "admin", "", "", authT0)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.ExchangeLoginCode(ctx, "not-a-code", "ua", At(authT0)); !errors.Is(err, ErrLoginCodeRefused) {
			t.Fatalf("모양이 틀린 코드: %v", err)
		}
		// 로그인 코드는 그 자체로 화면 세션이 아니다(같은 표의 행이지만 쿠키 자리에서는 접두가 거른다 - auth.pick).
		w, err := s.ExchangeLoginCode(ctx, g.Code, "Mozilla/5.0\x00\x1b[31m", At(authT0.Add(time.Minute)))
		if err != nil {
			t.Fatal(err)
		}
		if k, ok := auth.KindOf(w.Cookie); !ok || k != auth.SessionToken || w.IDHash != auth.Hash(w.Cookie) || w.AccountID != g.AccountID {
			t.Fatalf("화면 세션 %+v", w)
		}
		f, err := s.WebSessionCredential(ctx, w.IDHash)
		if err != nil || f.Role != auth.RoleAdmin || f.AccountID != g.AccountID || !f.ExpiresAt.Equal(authT0.Add(time.Minute+auth.SessionTTL)) {
			t.Fatalf("세션 조회 %+v, %v", f, err)
		}
		if _, err := s.ExchangeLoginCode(ctx, g.Code, "ua", At(authT0.Add(2*time.Minute))); !errors.Is(err, ErrLoginCodeRefused) {
			t.Fatalf("같은 코드가 두 번 통했다: %v", err)
		}
		if _, err := s.WebSessionCredential(ctx, auth.Hash(g.Code)); !errors.Is(err, auth.ErrUnknown) {
			t.Fatalf("쓴 코드 행이 남았다: %v", err)
		}
		assertNoRawSecret(t, s, g.Code, w.Cookie)

		// 만료된 코드 · 꺼진 계정의 코드는 안 바뀐다.
		r, err := s.RecoverAdmin(ctx, "admin", authT0)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.ExchangeLoginCode(ctx, r.Code, "ua", At(authT0.Add(auth.LoginCodeTTL))); !errors.Is(err, ErrLoginCodeRefused) {
			t.Fatalf("만료 시각의 코드가 통했다: %v", err)
		}

		// 로그아웃은 그 세션 행만 지운다.
		acct, ended, err := s.EndWebSession(ctx, w.IDHash)
		if err != nil || !ended || acct != g.AccountID {
			t.Fatalf("로그아웃 %q %v %v", acct, ended, err)
		}
		if _, ended, _ := s.EndWebSession(ctx, w.IDHash); ended {
			t.Fatalf("지운 세션을 또 지웠다고 했다")
		}
		if _, err := s.WebSessionCredential(ctx, w.IDHash); !errors.Is(err, auth.ErrUnknown) {
			t.Fatalf("로그아웃한 세션이 남았다: %v", err)
		}
	})
}

func TestRecoverAdmin(t *testing.T) {
	bothEngines(t, func(t *testing.T, s *Store) {
		ctx := context.Background()
		var nf *NotFoundError
		if _, err := s.RecoverAdmin(ctx, "ghost", authT0); !errors.As(err, &nf) || nf.Kind != NFAccount {
			t.Fatalf("없는 계정: %v", err)
		}
		addAccount(t, s, "member", auth.RoleMember)
		if _, err := s.RecoverAdmin(ctx, "member", authT0); refusalCode(err) != RefuseNotAdmin {
			t.Fatalf("일반 계정 복구: %v", err)
		}
		addAccount(t, s, "boss", auth.RoleAdmin)
		addAccount(t, s, "boss2", auth.RoleAdmin)
		if _, err := s.SetAccountDisabled(ctx, "boss", true, Actor{}, At(authT0)); err != nil {
			t.Fatal(err)
		}
		g, err := s.RecoverAdmin(ctx, "boss", authT0)
		if err != nil || !g.Reenabled || g.AccountID != "boss" {
			t.Fatalf("꺼진 관리자 복구 %+v, %v", g, err)
		}
		w, err := s.ExchangeLoginCode(ctx, g.Code, "", At(authT0.Add(time.Minute)))
		if err != nil {
			t.Fatalf("복구 코드가 안 바뀐다: %v", err)
		}
		if f, err := s.WebSessionCredential(ctx, w.IDHash); err != nil || f.Disabled {
			t.Fatalf("복구한 계정이 아직 꺼져 있다: %+v %v", f, err)
		}
	})
}

func TestRevokeMachineAndDisableReachTheCredential(t *testing.T) {
	bothEngines(t, func(t *testing.T, s *Store) {
		ctx := context.Background()
		addAccount(t, s, "boss", auth.RoleAdmin)
		addAccount(t, s, "kim", auth.RoleMember)
		tok := addDevice(t, s, "m-kim", "kim", true)
		addDevice(t, s, "m-old", "kim", false)

		f, err := s.DeviceCredential(ctx, auth.Hash(tok))
		if err != nil || f.MachineID != "m-kim" || f.AccountID != "kim" || f.Role != auth.RoleMember || f.Revoked || f.Disabled {
			t.Fatalf("기기 조회 %+v, %v", f, err)
		}
		if _, err := s.DeviceCredential(ctx, auth.Hash("fdd_nope")); !errors.Is(err, auth.ErrUnknown) {
			t.Fatalf("모르는 지문: %v", err)
		}

		// permit 이 거절하면 아무것도 안 바뀐다(트랜잭션이 되감긴다).
		denied := errors.New("denied")
		var gotOwner string
		if _, err := s.RevokeMachine(ctx, "m-kim", auth.Principal{}, func(_ auth.Principal, owner string) error { gotOwner = owner; return denied }, At(authT0)); !errors.Is(err, denied) || gotOwner != "kim" {
			t.Fatalf("거절된 철회: %v (owner %q)", err, gotOwner)
		}
		if f, _ := s.DeviceCredential(ctx, auth.Hash(tok)); f.Revoked {
			t.Fatalf("거절된 철회가 기록됐다")
		}
		if _, err := s.RevokeMachine(ctx, "m-ghost", auth.Principal{}, func(_ auth.Principal, owner string) error { gotOwner = owner; return denied }, At(authT0)); !errors.Is(err, denied) || gotOwner != "" {
			t.Fatalf("없는 기기가 permit 보다 먼저 404 를 냈다(기기 id 를 캐 볼 수 있다): %v (owner %q)", err, gotOwner)
		}
		allow := func(auth.Principal, string) error { return nil }
		var nf *NotFoundError
		if _, err := s.RevokeMachine(ctx, "m-ghost", auth.Principal{AccountID: "boss"}, allow, At(authT0)); !errors.As(err, &nf) || nf.Kind != NFMachine {
			t.Fatalf("없는 기기: %v", err)
		}
		if _, err := s.RevokeMachine(ctx, "m-old", auth.Principal{AccountID: "boss"}, allow, At(authT0)); refusalCode(err) != RefuseNoDeviceToken {
			t.Fatalf("토큰 없는 기기: %v", err)
		}
		r, err := s.RevokeMachine(ctx, "m-kim", auth.Principal{AccountID: "boss"}, allow, At(authT0))
		if err != nil || !r.Changed || r.AccountID != "kim" {
			t.Fatalf("철회 %+v, %v", r, err)
		}
		if f, _ := s.DeviceCredential(ctx, auth.Hash(tok)); !f.Revoked {
			t.Fatalf("철회가 다음 조회에 안 보인다")
		}
		if r, err := s.RevokeMachine(ctx, "m-kim", auth.Principal{AccountID: "boss"}, allow, At(authT0)); err != nil || r.Changed {
			t.Fatalf("두 번째 철회는 쓰기 0 이어야 한다: %+v, %v", r, err)
		}

		// 계정 끄기 · 켜기.
		tok2 := addDevice(t, s, "m-kim2", "kim", true)
		if r, err := s.SetAccountDisabled(ctx, "kim", true, AccountActor("boss"), At(authT0)); err != nil || !r.Changed {
			t.Fatalf("끄기 %+v, %v", r, err)
		}
		if f, _ := s.DeviceCredential(ctx, auth.Hash(tok2)); !f.Disabled {
			t.Fatalf("계정 끄기가 기기 조회에 안 보인다")
		}
		if r, _ := s.SetAccountDisabled(ctx, "kim", true, AccountActor("boss"), At(authT0)); r.Changed {
			t.Fatalf("이미 꺼진 계정을 또 껐다고 했다")
		}
		if _, err := s.SetAccountDisabled(ctx, "boss", true, AccountActor("boss"), At(authT0)); refusalCode(err) != RefuseLastAdmin {
			t.Fatalf("마지막 관리자 끄기: %v", err)
		}
		if r, err := s.SetAccountDisabled(ctx, "kim", false, AccountActor("boss"), At(authT0)); err != nil || !r.Changed {
			t.Fatalf("켜기 %+v, %v", r, err)
		}
		if f, _ := s.DeviceCredential(ctx, auth.Hash(tok2)); f.Disabled {
			t.Fatalf("켜기가 안 보인다")
		}
		if _, err := s.SetAccountDisabled(ctx, "ghost", true, AccountActor("boss"), At(authT0)); !errors.As(err, &nf) || nf.Kind != NFAccount {
			t.Fatalf("없는 계정 끄기: %v", err)
		}
		assertNoRawSecret(t, s, tok, tok2)
	})
}

// assertNoRawSecret 은 원장의 비밀 칸 어디에도 원값이 없는가다(지문만 남는다). 계정 표와 이벤트 기록까지 본다.
func assertNoRawSecret(t *testing.T, s *Store, secrets ...string) {
	t.Helper()
	for _, q := range []string{
		`SELECT id_hash || ' ' || coalesce(user_agent, '') FROM web_session`,
		`SELECT id || ' ' || coalesce(token_hash, '') FROM machine`,
		`SELECT coalesce(payload, '') FROM event`,
	} {
		rows, err := s.db.Query(q)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		for rows.Next() {
			var v string
			if err := rows.Scan(&v); err != nil {
				t.Fatal(err)
			}
			for _, sec := range secrets {
				if sec != "" && strings.Contains(v, sec[4:]) {
					t.Errorf("원장에 비밀 원값이 남았다(%s)", q)
				}
			}
		}
		rows.Close()
	}
}

// TestOwnerAccountIsTheMigratedOwnerOrTheFirstBootstrap 은 소유자 계정 고르기다: 계정이 없으면 빈 글, 빈 원장에서 시작한 서버는 첫
// 부트스트랩이 확정한 계정, 이관된 원장은 OwnerAccountID 다. 정렬(created_at)로도 역할로도 고르지 않는다 - 시계가 역행해 더 이른
// 시각의 계정이 뒤에 생겨도, 관리자가 0명이 되어 두 번째 부트스트랩이 서도 소유자는 그대로다.
func TestOwnerAccountIsTheMigratedOwnerOrTheFirstBootstrap(t *testing.T) {
	bothEngines(t, func(t *testing.T, s *Store) {
		ctx := context.Background()
		if id, err := s.OwnerAccount(ctx); err != nil || id != "" {
			t.Fatalf("빈 원장의 소유자 = %q, %v", id, err)
		}
		g, err := s.BootstrapAdmin(ctx, "first", "", "", authT0)
		if err != nil {
			t.Fatal(err)
		}
		// 시계 역행 · 과거 시각으로 되살린 계정: created_at 이 첫 관리자보다 이르다.
		if _, err := s.db.Exec(`INSERT INTO account(id, login, display_name, role, created_at) VALUES (?, ?, ?, ?, ?)`,
			"earlier-admin", "earlier-admin", "earlier-admin", auth.RoleAdmin, fmtTime(authT0.Add(-24*time.Hour))); err != nil {
			t.Fatal(err)
		}
		if id, _ := s.OwnerAccount(ctx); id != g.AccountID {
			t.Fatalf("소유자 = %q - 첫 부트스트랩 %q 여야 한다(시각이 더 이른 계정이 소유자를 빼앗았다)", id, g.AccountID)
		}
		// 관리자가 0명이 되어 두 번째 부트스트랩이 선다 - 그것도 더 이른 시각이다.
		if _, err := s.db.Exec(`UPDATE account SET role = ?`, auth.RoleMember); err != nil {
			t.Fatal(err)
		}
		g2, err := s.BootstrapAdmin(ctx, "second", "", "", authT0.Add(-48*time.Hour))
		if err != nil {
			t.Fatal(err)
		}
		if id, _ := s.OwnerAccount(ctx); id != g.AccountID || id == g2.AccountID {
			t.Fatalf("소유자 = %q - 두 번째 부트스트랩(%q) 뒤에도 첫 %q 여야 한다", id, g2.AccountID, g.AccountID)
		}
		if _, err := s.db.Exec(`INSERT INTO account(id, login, display_name, role, created_at) VALUES (?, ?, ?, ?, ?)`,
			OwnerAccountID, OwnerAccountID, OwnerAccountID, auth.RoleAdmin, fmtTime(authT0.Add(2*time.Hour))); err != nil {
			t.Fatal(err)
		}
		if id, _ := s.OwnerAccount(ctx); id != OwnerAccountID {
			t.Fatalf("소유자 = %q - 이관된 %q 가 먼저여야 한다", id, OwnerAccountID)
		}
	})
}

// TestOwnerAccountWithoutBootstrapRecordIsUnknown 은 확정 기록이 없는 원장이다: 계정이 있어도(부트스트랩 없이 손으로 넣은 행) 소유자를
// 지어내지 않는다 - 가장 이른 계정으로 채우면 그 고르기가 정렬로 돌아간다.
func TestOwnerAccountWithoutBootstrapRecordIsUnknown(t *testing.T) {
	bothEngines(t, func(t *testing.T, s *Store) {
		if _, err := s.db.Exec(`INSERT INTO account(id, login, display_name, role, created_at) VALUES (?, ?, ?, ?, ?)`,
			"hand", "hand", "hand", auth.RoleAdmin, fmtTime(authT0)); err != nil {
			t.Fatal(err)
		}
		if id, err := s.OwnerAccount(context.Background()); err != nil || id != "" {
			t.Fatalf("확정 기록 없는 원장의 소유자 = %q, %v - 빈 글이어야 한다", id, err)
		}
	})
}

// TestBootstrapRecordIsAtomicWithTheAccount 은 고침 2 의 중요 7 이다: 소유자 확정 기록(account.bootstrap)은 첫 관리자 계정과 같은
// 트랜잭션에서 쓴다. 기록이 실패하면 계정도 없다 - 예약 이벤트로 커밋 뒤에 흘리던 판에서는 그 사이에 끝나면(여기서는 기록 INSERT 가
// 거절되면) 관리자는 있는데 소유자를 확정한 기록이 없는 원장이 됐다(OwnerAccount 가 빈 글이다).
// 그리고 결말 표시가 없는 기록은 소유자를 확정하지 않는다(표시 이전의 예약 이벤트는 롤백 뒤에도 흘렀다).
func TestBootstrapRecordIsAtomicWithTheAccount(t *testing.T) {
	bothEngines(t, func(t *testing.T, s *Store) {
		ctx := context.Background()
		if s.Postgres() {
			pgExec(t, s, `CREATE FUNCTION t_refuse_boot() RETURNS trigger LANGUAGE plpgsql AS
				$$ BEGIN IF NEW.kind = 'account.bootstrap' THEN RAISE EXCEPTION 'refused'; END IF; RETURN NEW; END $$`)
			pgExec(t, s, `CREATE TRIGGER t_refuse_boot BEFORE INSERT ON event FOR EACH ROW EXECUTE FUNCTION t_refuse_boot()`)
		} else if _, err := s.db.Exec(`CREATE TRIGGER t_refuse_boot BEFORE INSERT ON event
			WHEN NEW.kind = 'account.bootstrap' BEGIN SELECT RAISE(ABORT, 'refused'); END`); err != nil {
			t.Fatal(err)
		}
		if _, err := s.BootstrapAdmin(ctx, "first", "", "", authT0); err == nil {
			t.Fatal("소유자 확정 기록이 거절됐는데 부트스트랩이 섰다")
		}
		var n int
		if err := s.db.QueryRow(`SELECT count(*) FROM account`).Scan(&n); err != nil || n != 0 {
			t.Fatalf("기록 없이 계정 %d개가 남았다(%v) - 관리자만 있고 소유자는 없는 원장이다", n, err)
		}
		if s.Postgres() {
			pgExec(t, s, `DROP TRIGGER t_refuse_boot ON event`)
		} else if _, err := s.db.Exec(`DROP TRIGGER t_refuse_boot`); err != nil {
			t.Fatal(err)
		}

		// 결말 표시가 없는 기록(손으로 넣은 · 표시 이전 행)은 소유자를 확정하지 않는다 - 그 뒤의 커밋된 부트스트랩이 확정한다.
		if _, err := s.db.Exec(`INSERT INTO account(id, login, display_name, role, created_at) VALUES (?, ?, ?, ?, ?)`,
			"unmarked", "unmarked", "unmarked", auth.RoleMember, fmtTime(authT0)); err != nil {
			t.Fatal(err)
		}
		if err := s.TryLogEvent(ctx, EventAccountBootstrap, "", "", map[string]any{"account_id": "unmarked"}); err != nil {
			t.Fatal(err)
		}
		if id, err := s.OwnerAccount(ctx); err != nil || id != "" {
			t.Fatalf("결말 표시 없는 기록이 소유자 %q 를 확정했다(%v)", id, err)
		}
		g, err := s.BootstrapAdmin(ctx, "first", "", "", authT0)
		if err != nil {
			t.Fatal(err)
		}
		if id, err := s.OwnerAccount(ctx); err != nil || id != g.AccountID {
			t.Fatalf("소유자 = %q(%v) - 커밋된 첫 부트스트랩 %q 여야 한다", id, err, g.AccountID)
		}
	})
}
