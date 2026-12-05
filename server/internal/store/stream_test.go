package store

import (
	"context"
	"errors"
	"fmt"
	"io"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/judge"
)

// 커밋 뒤 신호와 기기 스트림의 읽기를 잠근다: 신호는 커밋(또는 결과 불명) 뒤에만 · 예약 이벤트 흘리기보다 먼저, 확정 롤백이면 없다. 스트림
// 읽기는 계정 자기 번호 공간이다.

// signalLog 는 듣는 이 하나가 받은 신호들이다. at 은 신호마다 그 순간 원장의 test.flush 이벤트 수다(흘리기 전인가를 잰다).
type signalLog struct {
	mu      sync.Mutex
	got     []CommitSignal
	flushed []int64
	cut     int
}

func listen(t *testing.T, s *Store) *signalLog {
	t.Helper()
	l := &signalLog{}
	s.OnCommit(func(sig CommitSignal) int {
		n := pgCount(t, s, `SELECT count(*) FROM event WHERE kind = 'test.flush'`)
		l.mu.Lock()
		defer l.mu.Unlock()
		l.got = append(l.got, sig)
		l.flushed = append(l.flushed, n)
		return l.cut
	})
	return l
}

func (l *signalLog) take() ([]CommitSignal, []int64) {
	l.mu.Lock()
	defer l.mu.Unlock()
	got, fl := l.got, l.flushed
	l.got, l.flushed = nil, nil
	return got, fl
}

// 클로저 안(Notify 뒤 · 커밋 앞)에서는 듣는 이가 안 불리고, 커밋 뒤 정확히 한 번 계정 집합으로 불린다 - 예약 이벤트가 원장에 들기 전에.
// 본문 오류 · 서버가 거절한 커밋(지연 제약 위반)은 신호 0, 커밋을 보냈는데 답을 못 받은 결말(꾸민 왕복 실패)은 불확실 표지를 단 신호다.
func TestCommitSignalOnlyAfterCommit(t *testing.T) {
	s := newStore(t)
	notifyAccounts(t, s, "p")
	mustItem(t, s, "p", "it")
	pgExec(t, s, `UPDATE item SET created_by = 'a' WHERE project = 'p' AND id = 'it'`)
	l := listen(t, s)
	ctx := context.Background()

	inside := -1
	err := s.Tx(ctx, func(x *Tx) error {
		if _, err := x.Notify(NotifyWrite{Project: "p", ItemID: "it", Kind: judge.NotifyComment, Actor: "b"}); err != nil {
			return err
		}
		x.LogEvent("test.flush", "p", "", map[string]any{})
		got, _ := l.take()
		inside = len(got)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	got, flushed := l.take()
	if inside != 0 {
		t.Fatalf("커밋 앞(클로저 안)에서 신호 %d 번", inside)
	}
	if len(got) != 1 || !slices.Equal(got[0].Wake, []string{"a"}) || got[0].Uncertain || len(got[0].Ends) != 0 || got[0].At.IsZero() {
		t.Fatalf("커밋 뒤 신호 = %+v (정확히 하나, 깨움 [a])", got)
	}
	if flushed[0] != 0 || pgCount(t, s, `SELECT count(*) FROM event WHERE kind = 'test.flush'`) != 1 {
		t.Fatalf("신호가 예약 이벤트 흘리기 뒤에 났다(신호 때 이벤트 %d)", flushed[0])
	}

	// 본문 오류 - 롤백, 신호 0.
	boom := errors.New("꾸민 본문 오류")
	if err := s.Tx(ctx, func(x *Tx) error {
		if _, err := x.Notify(NotifyWrite{Project: "p", ItemID: "it", Kind: judge.NotifyComment, Actor: "b"}); err != nil {
			return err
		}
		x.EndCredential(CredentialEnd{Kind: EndMachine, ID: "m-a", Reason: EndRevoked})
		return boom
	}); !errors.Is(err, boom) {
		t.Fatalf("본문 오류가 안 돌아왔다: %v", err)
	}
	if got, _ := l.take(); len(got) != 0 {
		t.Fatalf("롤백한 Tx 가 신호를 냈다: %+v", got)
	}

	// 서버가 거절한 커밋(지연 외래 키 위반) - 확정 롤백, 신호 0.
	err = s.Tx(ctx, func(x *Tx) error {
		rec, err := x.Notify(NotifyWrite{Project: "p", ItemID: "it", Kind: judge.NotifyComment, Actor: "b"})
		if err != nil {
			return err
		}
		x.EndCredential(CredentialEnd{Kind: EndMachine, ID: "m-a", Reason: EndRevoked})
		if _, err := x.tx.ExecContext(x.ctx, `SET CONSTRAINTS ALL DEFERRED`); err != nil {
			return err
		}
		_, err = x.tx.ExecContext(x.ctx, `INSERT INTO notification_target(notification_id, account_id, project, item_id)
			VALUES (?, 'nobody', 'p', 'it')`, rec.ID)
		return err
	})
	if err == nil || !strings.Contains(err.Error(), "커밋 실패") {
		t.Fatalf("지연 제약 위반이 커밋에서 안 났다: %v", err)
	}
	if got, _ := l.take(); len(got) != 0 {
		t.Fatalf("서버가 거절한 커밋이 신호를 냈다: %+v", got)
	}

	// 커밋 결과 불명(커밋은 됐는데 답을 못 받은 것처럼 꾸민다) - 끊기 · 깨움을 보수적으로 낸다.
	s.commitFault = func() error { return errors.New("꾸민 커밋 왕복 실패") }
	l.cut = 3
	rev, err := s.RevokeMachine(ctx, "m-b", auth.Principal{}, func(auth.Principal, string) error { return nil },
		At(authT0))
	s.commitFault = nil
	if err == nil {
		t.Fatalf("꾸민 왕복 실패가 안 돌아왔다: %+v", rev)
	}
	got, _ = l.take()
	if len(got) != 1 || !got[0].Uncertain || len(got[0].Ends) != 1 ||
		got[0].Ends[0] != (CredentialEnd{Kind: EndMachine, ID: "m-b", Reason: EndRevoked}) {
		t.Fatalf("결과 불명 커밋의 신호 = %+v (불확실 표지 · 기기 끝 하나)", got)
	}
	if n := pgCount(t, s, `SELECT count(*) FROM machine WHERE id = 'm-b' AND revoked_at IS NOT NULL`); n != 1 {
		t.Fatalf("꾸민 왕복 실패인데 철회가 원장에 없다(%d) - 시험 장치가 틀렸다", n)
	}

	// 철회 응답의 streams_cut 은 듣는 이가 돌려준 끊은 수다(셈의 자리는 신호 하나).
	rev, err = s.RevokeMachine(ctx, "m-a", auth.Principal{}, func(auth.Principal, string) error { return nil }, At(authT0))
	if err != nil || rev.StreamsCut != 3 {
		t.Fatalf("철회 %+v %v (streams_cut 3)", rev, err)
	}
	l.take()
}

// 커밋 결말 가르기(순수): 서버가 트랜잭션을 확실히 버렸다고 답한 SQLSTATE(무결성 · 직렬화 · 교착 · 문법 · 데이터 · 중단된 Tx)와 드라이버의
// ROLLBACK 답만 확정 롤백이다. 연결 예외(08xxx - 08007 「트랜잭션 결과 불명」 포함) · 서버 종료 · 내부 오류 · 문장 완료 불명 · 모르는 오류 ·
// 문맥 끝은 결과 불명이다 - 불명을 롤백으로 접으면 커밋된 철회의 끊기가 사라진다.
func TestCommitOutcomeClassifies(t *testing.T) {
	pg := func(code string) error { return fmt.Errorf("커밋 실패: %w", &pgconn.PgError{Code: code}) }
	for _, c := range []struct {
		err  error
		want txOutcome
	}{
		{pgx.ErrTxCommitRollback, outcomeRolledBack},
		{fmt.Errorf("감쌈: %w", pgx.ErrTxCommitRollback), outcomeRolledBack},
		{pg("23505"), outcomeRolledBack}, {pg("23503"), outcomeRolledBack}, {pg("40001"), outcomeRolledBack},
		{pg("40P01"), outcomeRolledBack}, {pg("40002"), outcomeRolledBack}, {pg("42601"), outcomeRolledBack},
		{pg("22012"), outcomeRolledBack}, {pg("25P02"), outcomeRolledBack}, {pg("2D000"), outcomeRolledBack},
		{pg("08007"), outcomeUnknown}, {pg("08006"), outcomeUnknown}, {pg("08000"), outcomeUnknown}, {pg("40003"), outcomeUnknown},
		{pg("57P01"), outcomeUnknown}, {pg("57P02"), outcomeUnknown}, {pg("XX000"), outcomeUnknown}, {pg("53100"), outcomeUnknown},
		{pg(""), outcomeUnknown}, {errors.New("모르는 오류"), outcomeUnknown}, {context.Canceled, outcomeUnknown}, {io.ErrUnexpectedEOF, outcomeUnknown},
	} {
		if got := commitOutcome(c.err); got != c.want {
			t.Errorf("commitOutcome(%v) = %d, 기대 %d", c.err, got, c.want)
		}
	}
}

// 트랜잭션 시작 기록은 실패한 시작(풀 대기 중 문맥 끝 등)도 그때까지 걸린 시간으로 센다 - 성공만 세면 가장 나쁜 꼬리가 분포에서 빠진다.
func TestBeginMeterCountsFailedBegins(t *testing.T) {
	s := newStore(t)
	before := s.DBStats().Begins["write"].Count
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := s.Tx(ctx, func(*Tx) error { return nil }); err == nil {
		t.Fatal("끝난 문맥의 Tx 가 섰다")
	}
	if n := s.DBStats().Begins["write"].Count - before; n != 1 {
		t.Fatalf("실패한 시작의 기록 %d (1)", n)
	}
}

// 끝 보류: 자격증명 끝을 실은 Tx 는 본문이 끝나고 COMMIT 을 보내기 **직전**에 보류 듣는 이를 부른다(그때 다른 연결은 아직 철회를 못 본다).
// 커밋이면 신호 **뒤**에 보류를 풀고, 서버가 거절한 커밋(확정 롤백)이면 신호 없이 푼다. 본문 오류 · 끝이 없는 Tx 는 보류를 안 건다.
func TestPrepareHoldsBeforeCommit(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()
	notifyAccounts(t, s, "p") // 계정 a · b 와 기기 m-a · m-b
	mustItem(t, s, "p", "it")
	pgExec(t, s, `UPDATE item SET created_by = 'a' WHERE project = 'p' AND id = 'it'`)
	var mu sync.Mutex
	var steps []string
	step := func(v string) { mu.Lock(); steps = append(steps, v); mu.Unlock() }
	take := func() []string { mu.Lock(); defer mu.Unlock(); out := steps; steps = nil; return out }
	s.OnPrepare(func(ends []CredentialEnd) func() {
		seen := pgCount(t, s, `SELECT count(*) FROM machine WHERE id = 'm-a' AND revoked_at IS NOT NULL`)
		step(fmt.Sprintf("prepare %d %s seen=%d", len(ends), ends[0].Kind, seen))
		return func() { step("settle") }
	})
	s.OnCommit(func(sig CommitSignal) int { step(fmt.Sprintf("signal %d", len(sig.Ends))); return 0 })
	permit := func(auth.Principal, string) error { return nil }

	if _, err := s.RevokeMachine(ctx, "m-a", auth.Principal{}, permit, At(authT0)); err != nil {
		t.Fatal(err)
	}
	if got := take(); !slices.Equal(got, []string{"prepare 1 machine seen=0", "signal 1", "settle"}) {
		t.Fatalf("커밋한 철회의 순서 = %q", got)
	}
	boom := errors.New("꾸민 본문 오류")
	if err := s.Tx(ctx, func(x *Tx) error {
		x.EndCredential(CredentialEnd{Kind: EndMachine, ID: "m-a", Reason: EndRevoked})
		return boom
	}); !errors.Is(err, boom) {
		t.Fatal(err)
	}
	if got := take(); len(got) != 0 {
		t.Fatalf("본문 오류가 보류 · 신호를 냈다: %q", got)
	}
	err := s.Tx(ctx, func(x *Tx) error {
		rec, err := x.Notify(NotifyWrite{Project: "p", ItemID: "it", Kind: judge.NotifyComment, Actor: "b"})
		if err != nil {
			return err
		}
		x.EndCredential(CredentialEnd{Kind: EndMachine, ID: "m-a", Reason: EndRevoked})
		if _, err := x.tx.ExecContext(x.ctx, `SET CONSTRAINTS ALL DEFERRED`); err != nil {
			return err
		}
		_, err = x.tx.ExecContext(x.ctx, `INSERT INTO notification_target(notification_id, account_id, project, item_id)
			VALUES (?, 'nobody', 'p', 'it')`, rec.ID)
		return err
	})
	if err == nil {
		t.Fatal("지연 제약 위반이 커밋에서 안 났다")
	}
	if got := take(); !slices.Equal(got, []string{"prepare 1 machine seen=1", "settle"}) {
		t.Fatalf("서버가 거절한 커밋의 순서 = %q (보류 뒤 신호 없이 풂)", got)
	}
	if err := s.Tx(ctx, func(x *Tx) error {
		_, err := x.Notify(NotifyWrite{Project: "p", ItemID: "it", Kind: judge.NotifyComment, Actor: "b"})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if got := take(); !slices.Equal(got, []string{"signal 0"}) {
		t.Fatalf("끝 없는 Tx 의 순서 = %q (보류 없음)", got)
	}
}

// 자격증명 끝의 갈래: 이미 철회된 기기 · 이미 꺼진 계정도 끊기를 낸다(앞 쓰기의 신호를 잃었어도 다음 시도가 메운다), 역할 바꾸기는 reauth,
// 기기 토큰 교체는 그 Tx 가 실제로 덮어쓴 옛 지문 하나다.
func TestCredentialEndsCarryWhatTheTxEnded(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()
	addAccount(t, s, "boss", auth.RoleAdmin)
	addAccount(t, s, "a", auth.RoleMember)
	addDevice(t, s, "m-a", "a", true)
	l := listen(t, s)
	admin := auth.Principal{}
	permit := func(auth.Principal, string) error { return nil }

	for i := range 2 {
		if _, err := s.RevokeMachine(ctx, "m-a", admin, permit, At(authT0)); err != nil {
			t.Fatal(err)
		}
		got, _ := l.take()
		if len(got) != 1 || len(got[0].Ends) != 1 || got[0].Ends[0] != (CredentialEnd{Kind: EndMachine, ID: "m-a", Reason: EndRevoked}) {
			t.Fatalf("철회 %d 번째의 신호 = %+v", i+1, got)
		}
	}
	for i := range 2 {
		if _, err := s.SetAccountDisabled(ctx, "a", true, AccountActor("boss"), At(authT0)); err != nil {
			t.Fatal(err)
		}
		got, _ := l.take()
		if len(got) != 1 || len(got[0].Ends) < 1 || got[0].Ends[0] != (CredentialEnd{Kind: EndAccount, ID: "a", Reason: EndRevoked}) {
			t.Fatalf("끄기 %d 번째의 신호 = %+v", i+1, got)
		}
	}
	if _, err := s.SetAccountDisabled(ctx, "a", false, AccountActor("boss"), At(authT0)); err != nil {
		t.Fatal(err)
	}
	if got, _ := l.take(); len(got) != 0 {
		t.Fatalf("켜기가 끊기를 냈다: %+v", got)
	}
	// 역할 바꾸기는 reauth 이고 세대(Gen)를 싣는다 - 커밋 순서로 오른다. 응답의 streams_cut 은 듣는 이가 돌려준 끊은 수다(셈의 자리는 신호 하나).
	l.cut = 2
	var gens []int64
	for _, role := range []string{auth.RoleAdmin, auth.RoleMember} {
		rev, err := s.SetAccountRole(ctx, "a", role, AccountActor("boss"), At(authT0))
		if err != nil {
			t.Fatal(err)
		}
		got, _ := l.take()
		if len(got) != 1 || len(got[0].Ends) != 1 || got[0].Ends[0].Kind != EndAccount || got[0].Ends[0].ID != "a" ||
			got[0].Ends[0].Reason != EndReauth || got[0].Ends[0].Gen <= 0 {
			t.Fatalf("역할 바꾸기(%s)의 신호 = %+v (계정 reauth · 세대)", role, got)
		}
		if rev.StreamsCut != 2 {
			t.Fatalf("역할 바꾸기(%s)의 streams_cut = %d (듣는 이가 돌려준 2)", role, rev.StreamsCut)
		}
		gens = append(gens, got[0].Ends[0].Gen)
	}
	if gens[1] <= gens[0] {
		t.Fatalf("역할 세대가 커밋 순서로 안 올랐다: %v", gens)
	}
	l.cut = 0

	// 행이 이미 없는 로그아웃도 그 세션 지문의 끝을 낸다 - 첫 삭제의 신호를 잃은 화면 스트림을 다시 누른 로그아웃이 끊는다(멱등).
	if _, ended, err := s.EndWebSession(ctx, "gone-session"); err != nil || ended {
		t.Fatalf("없는 세션 로그아웃 = %v %v", ended, err)
	}
	got, _ := l.take()
	if len(got) != 1 || !slices.Equal(got[0].Ends, []CredentialEnd{{Kind: EndWebSession, ID: "gone-session", Reason: EndRevoked}}) {
		t.Fatalf("없는 세션 로그아웃의 신호 = %+v (그 지문의 끝 하나)", got)
	}

	// 기기 토큰 교체: 같은 계정의 기기 코드 흐름이 hint 행(토큰을 내민 머신)에 새 토큰을 단다.
	oldTok := addDevice(t, s, "m-c", "a", true)
	login := exchangeOn(t, s, "m-c", "a", oldTok)
	got, _ = l.take()
	want := CredentialEnd{Kind: EndDeviceToken, ID: "m-c", Token: auth.Hash(oldTok), Reason: EndReplaced}
	if login.MachineID != "m-c" || len(got) != 1 || !slices.Contains(got[0].Ends, want) {
		t.Fatalf("토큰 교체(%s)의 신호 = %+v (옛 지문 하나)", login.MachineID, got)
	}
	if slices.ContainsFunc(got[0].Ends, func(e CredentialEnd) bool { return e.Token == auth.Hash(login.Token) }) {
		t.Fatalf("교체 신호가 새 토큰의 지문을 실었다: %+v", got[0].Ends)
	}
}

// exchangeOn 은 hint 기기(proof 를 쥔 머신)의 기기 코드 흐름 한 바퀴다 - 승인 · 교환.
func exchangeOn(t *testing.T, s *Store, hint, account, proof string) DeviceLogin {
	t.Helper()
	ctx := context.Background()
	at := authT0
	g, err := s.CreateDeviceCode(ctx, DeviceCodeRequest{Name: hint, MachineHint: hint, Proof: proof, IP: "192.0.2.10"}, At(at))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.ApproveDeviceCode(ctx, g.UserCode, AccountActor(account), At(at)); err != nil {
		t.Fatal(err)
	}
	login, err := s.ExchangeDeviceCode(ctx, g.DeviceCode, "", proof, At(at.Add(DeviceCodeInterval)))
	if err != nil {
		t.Fatal(err)
	}
	return login
}

// 스트림 읽기는 계정 자기 번호 공간이다: 머리는 그 계정 대상의 최대 번호(상태 무관), 쪽은 그 계정의 열린 것만 번호 오름으로 Upto · Limit
// 안에서. 알림 번호는 CACHE 1 시퀀스이고 알림 쓰기는 전역 잠금 Tx 의 것뿐이다(관측 Tx 에는 없다) - 커밋 순서가 번호 순서다.
func TestStreamReadsAreAccountScoped(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()
	notifyAccounts(t, s, "p")
	mustItem(t, s, "p", "it")
	a1 := plantNotification(t, s, "p", "it", "a")
	b1 := plantNotification(t, s, "p", "it", "b")
	a2 := plantNotification(t, s, "p", "it", "a", "b")
	a3 := plantNotification(t, s, "p", "it", "a")
	b2 := plantNotification(t, s, "p", "it", "b")
	pgExec(t, s, `UPDATE notification_target SET acked_at = '2026-01-01T00:00:00.000000Z', ack_via = 'manual'
		WHERE notification_id = ? AND account_id = 'a'`, a2)

	read := func(account string, q StreamPage) (h int64, ids []int64) {
		t.Helper()
		err := s.StreamRead(ctx, nil, func(r Reader) error {
			var err error
			if h, err = StreamHeadIn(ctx, r, account); err != nil {
				return err
			}
			rows, err := StreamPageIn(ctx, r, account, q)
			for _, n := range rows {
				if n.Project != "p" || n.Item != "it" || n.RingBy != "outside" {
					t.Errorf("쪽의 줄 %+v", n)
				}
				ids = append(ids, n.ID)
			}
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		return h, ids
	}
	if h, ids := read("a", StreamPage{Limit: 10}); h != a3 || !slices.Equal(ids, []int64{a1, a3}) {
		t.Fatalf("a: 머리 %d 쪽 %v (머리 %d, 쪽 [%d %d] - 확인한 %d · b 의 %d %d 빼고)", h, ids, a3, a1, a3, a2, b1, b2)
	}
	if h, ids := read("b", StreamPage{After: b1, Upto: a2, Limit: 10}); h != b2 || !slices.Equal(ids, []int64{a2}) {
		t.Fatalf("b: 머리 %d 쪽 %v", h, ids)
	}
	if _, ids := read("b", StreamPage{Limit: 1}); !slices.Equal(ids, []int64{b1}) {
		t.Fatalf("b Limit 1: %v", ids)
	}
	if h, ids := read("nobody", StreamPage{Limit: 10}); h != 0 || len(ids) != 0 {
		t.Fatalf("알림 없는 계정: 머리 %d 쪽 %v", h, ids)
	}

	if c := pgCount(t, s, `SELECT seqcache FROM pg_sequence WHERE seqrelid = pg_get_serial_sequence('notification', 'id')::regclass`); c != 1 {
		t.Fatalf("알림 번호 시퀀스 CACHE %d - 연결마다 번호를 미리 집으면 커밋 순서와 번호 순서가 갈린다", c)
	}
	if _, ok := reflect.TypeFor[*ObsTx]().MethodByName("Notify"); ok {
		t.Fatal("관측 Tx(전역 잠금 아님)가 알림을 쓸 수 있다 - 번호 순서 = 커밋 순서가 깨진다")
	}
	if _, ok := reflect.TypeFor[*Tx]().MethodByName("Notify"); !ok {
		t.Fatal("쓰기 Tx 에 Notify 가 없다 - 이 시험의 전제가 바뀌었다")
	}
}
