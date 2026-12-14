package store

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
)

// 대화 창의 증표 · 방문 세대 · 순번(증분 046)의 원장 시험이다. 띄움(EnterWindow) · 신호(Beat) · 넘겨받기 재료(TakeFacts)를 실제 Tx 로 돌린다.

const (
	winA = "w00000000000000aa"
	winB = "w00000000000000bb"
	winC = "w00000000000000cc"
)

var winT0 = time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)

// winFixture 는 계정 둘(acc-a · acc-b)과 기기 둘(m-a 는 acc-a, m-b 는 acc-b), 그 기기 토큰 주체다.
type winFixture struct {
	s          *Store
	devA, devB context.Context
}

func newWinFixture(t *testing.T) winFixture {
	t.Helper()
	return winFixtureOn(t, newStore(t))
}

func winFixtureOn(t *testing.T, s *Store) winFixture {
	t.Helper()
	if err := s.UpsertProject(context.Background(), model.Project{ID: "p", Path: "/repo/p", DefaultBranch: "main"}); err != nil {
		t.Fatal(err)
	}
	addAccount(t, s, "acc-a", auth.RoleAdmin)
	addAccount(t, s, "acc-b", auth.RoleAdmin)
	for m, acc := range map[string]string{"m-a": "acc-a", "m-b": "acc-b"} {
		pgExec(t, s, `INSERT INTO machine(id, hostname, first_seen, last_seen, account_id, name, token_hash) VALUES (?, ?, ?, ?, ?, ?, ?)`,
			m, m, fmtTime(authT0), fmtTime(authT0), acc, m, "th-"+m)
	}
	return winFixture{s: s, devA: devOf("acc-a", "m-a"), devB: devOf("acc-b", "m-b")}
}

// launch 는 주체 c 의 기기 machine 에서 대화 cc 를 띄운다(세션 열기 + 창 · 방문 적기, 한 Tx - service 의 OpenSession 과 같은 순서).
func (f winFixture) launch(t *testing.T, c context.Context, machine, cc string, w LaunchWindow, at time.Time) (WindowEntry, string) {
	t.Helper()
	var e WindowEntry
	var id string
	if err := f.s.Tx(c, func(tx *Tx) error {
		sess, _, err := tx.OpenSessionAs("p", machine, "/repo/p", cc, "", model.HarnessClaude, at)
		if err != nil {
			return err
		}
		id = sess.ID
		e, err = tx.EnterWindow(sess.ID, w, at)
		return err
	}); err != nil {
		t.Fatalf("띄움(%s %s): %v", machine, cc, err)
	}
	return e, id
}

// visits 는 기기 machine 의 방문 행이다(순번 순): "순번 창 cc 떠남 신호", 창이 없으면 「-」.
func (f winFixture) visits(t *testing.T, machine string) []string {
	t.Helper()
	rows, err := f.s.db.QueryContext(context.Background(), `SELECT entered_seq, COALESCE(window_id, '-'), cc_session_id,
		COALESCE(left_seq, 0), COALESCE(last_signal_seq, 0) FROM conversation_visit WHERE machine_id = ? ORDER BY entered_seq`, machine)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var seq, left, sig int64
		var w, cc string
		if err := rows.Scan(&seq, &w, &cc, &left, &sig); err != nil {
			t.Fatal(err)
		}
		out = append(out, fmt.Sprintf("%d %s %s %d %d", seq, w, cc, left, sig))
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func (f winFixture) clock(t *testing.T) int64 {
	t.Helper()
	return pgCount(t, f.s, `SELECT COALESCE((SELECT n FROM conversation_clock WHERE id = 1), 0)`)
}

// facts 는 넘겨받기 재료다. 요청이 방문 순번을 안 댔으면(in.Visit 0) 그 창의 지금 방문을 댄 요청으로 친다 - 이 파일의 시험 대부분은 창 ·
// 쥔 쪽 줄을 재고, 요청이 댄 방문(A7)은 그것을 명시한 시험이 따로 잰다(TestTakeRefusesStaleVisitAfterReturn).
func (f winFixture) facts(t *testing.T, c context.Context, in TakeInput) judge.TakeFacts {
	t.Helper()
	var out judge.TakeFacts
	if err := f.s.Tx(c, func(tx *Tx) error {
		var err error
		out, err = tx.TakeFacts(in)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if in.Visit == 0 && out.Current != nil {
		out.RequestVisit = out.Current.Seq
	}
	return out
}

func (f winFixture) verdict(t *testing.T, c context.Context, in TakeInput) string {
	t.Helper()
	ok, why := judge.TakeVerdict(f.facts(t, c, in))
	if ok {
		return "ok"
	}
	return why
}

func (f winFixture) beat(t *testing.T, c context.Context, session string, at time.Time) {
	t.Helper()
	if err := f.s.Tx(c, func(tx *Tx) error { return tx.Beat(session, model.SignalPrompt, at) }); err != nil {
		t.Fatal(err)
	}
}

// 첫 띄움만 증표를 발급하고 원장에는 지문만 남는다. 원값은 원장의 어느 글 칸(창 · 사건)에도 없다. 증명된 다음 띄움은 새 증표를 안 낸다.
func TestWindowCredIssuedOnceAndStoredAsDigest(t *testing.T) {
	f := newWinFixture(t)
	e, _ := f.launch(t, f.devA, "m-a", "cc-h", LaunchWindow{Window: winA}, winT0)
	if k, ok := auth.KindOf(e.Cred); !ok || k != auth.WindowCred || e.Visit == 0 {
		t.Fatalf("첫 띄움 = %+v - 창 증표(fdw_)와 방문 순번이 있어야 한다", e)
	}
	if got := pgString(t, f.s, `SELECT cred_sha FROM conversation_window WHERE machine_id = 'm-a'`); got != auth.Hash(e.Cred) {
		t.Fatalf("원장 지문 %q 이 증표의 sha256 이 아니다", got)
	}
	if n := pgCount(t, f.s, `SELECT count(*) FROM event WHERE payload LIKE ?`, "%"+e.Cred[4:]+"%"); n != 0 {
		t.Fatalf("증표 원값이 사건 %d 행에 남았다", n)
	}
	again, _ := f.launch(t, f.devA, "m-a", "cc-h", LaunchWindow{Window: winA, Cred: e.Cred}, winT0.Add(time.Minute))
	if again.Cred != "" || again.Visit != e.Visit {
		t.Fatalf("증명된 같은 대화의 다음 띄움 = %+v - 새 증표 없이 같은 방문(%d)이어야 한다", again, e.Visit)
	}
}

// 방문 세대: 같은 대화의 compact 는 방문을 잇고, 대화가 바뀌면(/clear) 앞 방문을 닫고 새 방문을 연다. H→R→H 의 두 번째 H 는 새 방문이다.
// 같은 대화가 다른 창에 더 늦게 열렸다 이 창으로 돌아와도 새 방문이다(그 창의 열린 방문이 그 대화여도).
func TestWindowVisitGenerations(t *testing.T) {
	f := newWinFixture(t)
	h, _ := f.launch(t, f.devA, "m-a", "cc-h", LaunchWindow{Window: winA}, winT0)
	cred := h.Cred
	w := LaunchWindow{Window: winA, Cred: cred}
	if c, _ := f.launch(t, f.devA, "m-a", "cc-h", w, winT0); c.Visit != h.Visit {
		t.Fatalf("compact 가 새 방문(%d)을 열었다", c.Visit)
	}
	r, _ := f.launch(t, f.devA, "m-a", "cc-r", w, winT0)
	h2, _ := f.launch(t, f.devA, "m-a", "cc-h", w, winT0)
	if !(h.Visit < r.Visit && r.Visit < h2.Visit) {
		t.Fatalf("방문 순번 H %d · R %d · H %d - 오름차순이어야 한다", h.Visit, r.Visit, h2.Visit)
	}
	want := []string{
		fmt.Sprintf("%d %s cc-h %d 0", h.Visit, winA, r.Visit),
		fmt.Sprintf("%d %s cc-r %d 0", r.Visit, winA, h2.Visit),
		fmt.Sprintf("%d %s cc-h 0 0", h2.Visit, winA),
	}
	if got := f.visits(t, "m-a"); !slices.Equal(got, want) {
		t.Fatalf("방문 %q(기대 %q)", got, want)
	}

	// cc-h 가 창 B 에 더 늦게 열렸다가(창 A 의 열린 방문은 그대로 cc-h) 창 A 로 돌아온다 - 새 방문이다.
	b, _ := f.launch(t, f.devA, "m-a", "cc-h", LaunchWindow{Window: winB}, winT0)
	back, _ := f.launch(t, f.devA, "m-a", "cc-h", w, winT0)
	if back.Visit <= b.Visit || back.Visit == h2.Visit {
		t.Fatalf("다른 창에 열렸다 돌아온 방문 %d(창 B %d · 앞 방문 %d) - 새 방문이어야 한다", back.Visit, b.Visit, h2.Visit)
	}
	// 창마다 열린 방문은 하나다 - 코드 밖 쓰기도 막는다.
	_, err := f.s.db.ExecContext(context.Background(), `INSERT INTO conversation_visit(machine_id, entered_seq, window_id, cc_session_id, entered_at)
		VALUES ('m-a', 999, ?, 'cc-x', ?)`, winA, fmtTime(winT0))
	if driverCodeOf(err).state != "23505" {
		t.Fatalf("같은 창의 둘째 열린 방문이 들어갔거나 다른 오류다: %v", err)
	}
}

// 창 행이 있는데 증표가 없거나 틀리면 그 창을 폐기하고 증명 안 된 방문을 적는다 - 새 증표는 없다. 폐기된 창을 다시 내도 발급 · 복구가 없다.
// 다른 기기(다른 계정)의 같은 창 글은 제 기기의 창 행일 뿐이고, 남의 증표로는 증명되지 않는다.
func TestWindowProofFailureRevokes(t *testing.T) {
	for _, c := range []struct {
		name string
		cred func(real string) string
	}{
		{"증표 없음", func(string) string { return "" }},
		{"틀린 증표", func(string) string { return mustWinCred(t) }},
		{"꼴이 틀린 증표", func(real string) string { return real[:20] }},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newWinFixture(t)
			h, _ := f.launch(t, f.devA, "m-a", "cc-h", LaunchWindow{Window: winA}, winT0)
			bad, _ := f.launch(t, f.devA, "m-a", "cc-r", LaunchWindow{Window: winA, Cred: c.cred(h.Cred)}, winT0)
			if bad != (WindowEntry{}) {
				t.Fatalf("증명 실패 띄움 = %+v - 증표 · 방문이 없어야 한다", bad)
			}
			if n := pgCount(t, f.s, `SELECT count(*) FROM conversation_window WHERE cred_sha IS NULL AND revoked_seq IS NOT NULL`); n != 1 {
				t.Fatalf("폐기된 창 %d 행", n)
			}
			// 폐기된 창은 원래 증표로도 다시 증명되지 않고 새로 발급되지도 않는다.
			again, _ := f.launch(t, f.devA, "m-a", "cc-h", LaunchWindow{Window: winA, Cred: h.Cred}, winT0)
			if again != (WindowEntry{}) {
				t.Fatalf("폐기된 창의 재제출 = %+v", again)
			}
			got := f.visits(t, "m-a")
			if len(got) != 3 || !strings.HasSuffix(got[1], " - cc-r 0 0") || !strings.HasSuffix(got[2], " - cc-h 0 0") {
				t.Fatalf("방문 %q - 증명 안 된 방문 둘이 이어야 한다", got)
			}
		})
	}

	f := newWinFixture(t)
	a, _ := f.launch(t, f.devA, "m-a", "cc-h", LaunchWindow{Window: winA}, winT0)
	// 다른 계정의 기기가 같은 창 글 · 그 증표를 내도 제 기기의 새 창일 뿐이다(m-a 의 창은 그대로 증명된 채다).
	b, bs := f.launch(t, f.devB, "m-b", "cc-h", LaunchWindow{Window: winA, Cred: a.Cred}, winT0)
	if b.Cred == "" || b.Cred == a.Cred {
		t.Fatalf("다른 기기의 같은 창 글 = %+v - 제 기기의 새 증표여야 한다", b)
	}
	if n := pgCount(t, f.s, `SELECT count(*) FROM conversation_window WHERE revoked_seq IS NOT NULL`); n != 0 {
		t.Fatalf("다른 기기의 띄움이 창 %d 개를 폐기했다", n)
	}
	if got := f.verdict(t, f.devB, TakeInput{Requester: bs, Window: LaunchWindow{Window: winA, Cred: a.Cred}}); got != judge.TakeWindowUnproven {
		t.Fatalf("남의 기기 증표로 잰 창 = %s", got)
	}
}

func mustDeviceToken(t *testing.T) string {
	t.Helper()
	v, err := auth.NewToken(auth.DeviceToken)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func mustWinCred(t *testing.T) string {
	t.Helper()
	v, err := auth.NewToken(auth.WindowCred)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

// 창을 증명하지 못한 띄움(창 없음 · 꼴 틀림)은 증명 안 된 방문 한 행이다. 기기 토큰이 아닌 주체(공용 토큰 · 무인증)의 띄움은 아무것도 안
// 적는다(카운터도 그대로).
func TestUnprovenAndNonDeviceLaunches(t *testing.T) {
	f := newWinFixture(t)
	for _, w := range []string{"", "W00000000000000AA", "w123", winA + "0"} {
		if e, _ := f.launch(t, f.devA, "m-a", "cc-"+w, LaunchWindow{Window: w}, winT0); e != (WindowEntry{}) {
			t.Fatalf("창 %q 띄움 = %+v", w, e)
		}
	}
	if got := f.visits(t, "m-a"); len(got) != 4 || slices.ContainsFunc(got, func(v string) bool { return !strings.Contains(v, " - ") }) {
		t.Fatalf("방문 %q - 증명 안 된 방문 넷이어야 한다", got)
	}
	before := f.clock(t)
	shared := auth.WithPrincipal(context.Background(), auth.Principal{Kind: auth.KindShared, Role: auth.RoleAdmin})
	for _, c := range []context.Context{shared, context.Background()} {
		if e, _ := f.launch(t, c, "m-a", "cc-s", LaunchWindow{Window: winB}, winT0); e != (WindowEntry{}) {
			t.Fatalf("기기 토큰이 아닌 주체의 띄움 = %+v", e)
		}
	}
	if n := pgCount(t, f.s, `SELECT count(*) FROM conversation_window`); n != 0 || f.clock(t) != before {
		t.Fatalf("기기 토큰이 아닌 주체가 창 %d 개 · 순번 %d→%d 를 남겼다", n, before, f.clock(t))
	}
	// 그 주체의 신호도 방문이 없으니 아무것도 안 쓴다.

	// 다른 기기의 토큰은 m-a 카드의 대화로 창을 적지 못한다 - 토큰의 기기(m-b)에도, 카드의 기기(m-a)에도.
	_, sa := f.launch(t, f.devA, "m-a", "cc-o", LaunchWindow{}, winT0)
	if err := f.s.Tx(f.devB, func(tx *Tx) error {
		e, err := tx.EnterWindow(sa, LaunchWindow{Window: winB}, winT0)
		if e != (WindowEntry{}) {
			t.Errorf("다른 기기의 창 적기 = %+v", e)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if n := pgCount(t, f.s, `SELECT count(*) FROM conversation_window`); n != 0 || len(f.visits(t, "m-b")) != 0 || len(f.visits(t, "m-a")) != 5 {
		t.Fatalf("다른 기기가 남의 카드로 창 %d 개 · m-b 방문 %q · m-a 방문 %q 를 남겼다", n, f.visits(t, "m-b"), f.visits(t, "m-a"))
	}
}

// 떠난 뒤 신호: 최신 방문이 닫힌 대화의 신호만 순번을 받는다. 열린 방문의 보통 신호는 카운터도 안 올린다.
func TestSignalAfterLeave(t *testing.T) {
	f := newWinFixture(t)
	h, hs := f.launch(t, f.devA, "m-a", "cc-h", LaunchWindow{Window: winA}, winT0)
	before := f.clock(t)
	f.beat(t, f.devA, hs, winT0.Add(time.Second))
	if f.clock(t) != before {
		t.Fatal("열린 방문의 보통 신호가 카운터를 올렸다")
	}
	r, rs := f.launch(t, f.devA, "m-a", "cc-r", LaunchWindow{Window: winA, Cred: h.Cred}, winT0.Add(2*time.Second))
	f.beat(t, f.devA, rs, winT0.Add(3*time.Second))
	f.beat(t, f.devA, hs, winT0.Add(4*time.Second)) // 옛 대화(늦은 훅 · 옛 MCP)의 신호
	got := f.visits(t, "m-a")
	if len(got) != 2 || !strings.HasPrefix(got[0], fmt.Sprintf("%d %s cc-h %d ", h.Visit, winA, r.Visit)) || strings.HasSuffix(got[0], " 0") ||
		got[1] != fmt.Sprintf("%d %s cc-r 0 0", r.Visit, winA) {
		t.Fatalf("방문 %q - 앞 방문에만 떠난 뒤 신호 순번이 있어야 한다", got)
	}
}

// 넘겨받기 재료는 커밋 순서(순번)로만 갈린다: 쥔 대화 H 의 신호가 R 의 진입보다 이른 시각을 실어도 뒤에 커밋되면 「떠난 뒤 신호」다. 같은
// 시각의 두 진입도 순번으로 갈린다.
func TestTakeFactsFollowCommitOrderNotTime(t *testing.T) {
	f := newWinFixture(t)
	h, hs := f.launch(t, f.devA, "m-a", "cc-h", LaunchWindow{Window: winA}, winT0)
	w := LaunchWindow{Window: winA, Cred: h.Cred}
	_, rs := f.launch(t, f.devA, "m-a", "cc-r", w, winT0) // 같은 시각
	in := TakeInput{Requester: rs, Holder: hs, Window: w}
	if got := f.verdict(t, f.devA, in); got != "ok" {
		t.Fatalf("같은 창의 앞 방문(조용함) = %s", got)
	}
	f.beat(t, f.devA, hs, winT0.Add(-time.Hour)) // 시각은 R 진입보다 이르지만 커밋은 뒤다
	if got := f.verdict(t, f.devA, in); got != judge.TakeHolderSignaled {
		t.Fatalf("R 진입 뒤에 커밋된 H 의 신호 = %s", got)
	}
	// 새 /clear 로 R2 가 들어오면 그 신호는 R2 의 진입보다 앞이다 - R2 는 적격이다.
	_, r2 := f.launch(t, f.devA, "m-a", "cc-r2", w, winT0)
	if got := f.verdict(t, f.devA, TakeInput{Requester: r2, Holder: hs, Window: w}); got != "ok" {
		t.Fatalf("옛 신호 뒤의 새 방문 = %s", got)
	}
	// R 은 이제 이 창의 지금 방문이 아니다.
	if got := f.verdict(t, f.devA, in); got != judge.TakeNotCurrent {
		t.Fatalf("지나간 방문의 요청 = %s", got)
	}
	// 다른 계정의 카드는 같은 대화 글(cc-h)을 실어도 쥔 쪽으로 읽히지 않는다 - 내 기기의 방문을 남의 카드에 비추지 않는다.
	_, bs := f.launch(t, f.devB, "m-b", "cc-h", LaunchWindow{Window: winA}, winT0)
	if got := f.verdict(t, f.devA, TakeInput{Requester: r2, Holder: bs, Window: w}); got != judge.TakeOtherDevice {
		t.Fatalf("다른 계정 카드를 쥔 쪽으로 = %s", got)
	}
	// 요청 카드도 마찬가지다: 다른 계정 카드가 이 창의 지금 대화 글(cc-r2)을 실어도 요청 쪽 대화로 읽히지 않는다.
	_, br := f.launch(t, f.devB, "m-b", "cc-r2", LaunchWindow{}, winT0)
	if got := f.verdict(t, f.devA, TakeInput{Requester: br, Holder: hs, Window: w}); got != judge.TakeOtherDevice {
		t.Fatalf("다른 계정 카드를 요청 쪽으로 = %s(기대 other_device)", got)
	}
	// 다른 계정의 기기 토큰은 같은 카드 id · 같은 창 글 · 진짜 증표로도 넘겨받지 못한다 - 남의 요청 카드는 창보다 먼저 거절이다.
	if got := f.verdict(t, f.devB, TakeInput{Requester: r2, Holder: hs, Window: w}); got != judge.TakeOtherDevice {
		t.Fatalf("다른 계정 기기 = %s", got)
	}
	// 제 카드로 와도 남의 기기의 증표로는 제 기기의 창(같은 창 글)을 증명하지 못한다.
	if got := f.verdict(t, f.devB, TakeInput{Requester: br, Holder: hs, Window: w}); got != judge.TakeWindowUnproven {
		t.Fatalf("다른 계정 기기 · 제 카드 = %s", got)
	}
}

// 정리: 30일 넘게 안 닿은 창 · 증명 안 된 방문은 그 대화의 그 순번 이하 방문과 함께 지워진다. 더 앞의 방문이 최신으로 되살아나지 않는다.
// 한 번에 16개까지다.
func TestWindowPruneDropsWholePrefixes(t *testing.T) {
	f := newWinFixture(t)
	old := winT0.Add(-40 * 24 * time.Hour)
	// cc-h: 창 B(살아 있음)에서 먼저, 그다음 오래된 창 A 에서 최신 방문.
	f.launch(t, f.devA, "m-a", "cc-h", LaunchWindow{Window: winB}, old)
	f.launch(t, f.devA, "m-a", "cc-h", LaunchWindow{Window: winA}, old)
	pgExec(t, f.s, `UPDATE conversation_window SET touched_at = ? WHERE window_id = ?`, fmtTime(winT0), winB)
	// cc-k: 살아 있는 창 C 에서 먼저, 그다음 오래된 증명 안 된 방문(최신). 그 방문이 지워지면 창 C 의 앞 방문도 함께 간다.
	f.launch(t, f.devA, "m-a", "cc-k", LaunchWindow{Window: winC}, old.Add(-2*time.Hour))
	f.launch(t, f.devA, "m-a", "cc-k", LaunchWindow{}, old.Add(-time.Hour))
	pgExec(t, f.s, `UPDATE conversation_window SET touched_at = ? WHERE window_id = ?`, fmtTime(winT0), winC)
	// 오래된 증명 안 된 방문 스물(다른 대화).
	for i := range 20 {
		f.launch(t, f.devA, "m-a", fmt.Sprintf("cc-u%02d", i), LaunchWindow{}, old)
	}
	f.launch(t, f.devA, "m-a", "cc-new", LaunchWindow{}, winT0) // 이 띄움이 정리를 부른다
	if n := pgCount(t, f.s, `SELECT count(*) FROM conversation_window WHERE window_id = ?`, winA); n != 0 {
		t.Fatal("오래된 창 A 가 남았다")
	}
	if n := pgCount(t, f.s, `SELECT count(*) FROM conversation_visit WHERE cc_session_id = 'cc-h'`); n != 0 {
		t.Fatalf("최신 방문을 지운 대화 cc-h 의 앞 방문 %d 행이 남았다(더 앞의 방문이 최신으로 되살아난다)", n)
	}
	if n := pgCount(t, f.s, `SELECT count(*) FROM conversation_visit WHERE cc_session_id = 'cc-k'`); n != 0 {
		t.Fatalf("최신 방문(증명 안 됨)을 지운 대화 cc-k 의 앞 방문 %d 행이 남았다", n)
	}
	if n := pgCount(t, f.s, `SELECT count(*) FROM conversation_visit WHERE window_id IS NULL AND cc_session_id LIKE 'cc-u%'`); n != 5 {
		t.Fatalf("오래된 증명 안 된 방문이 %d 행 남았다 - 한 번에 16개만(cc-k 하나 + 열다섯) 지워 5 행이어야 한다", n)
	}
}

// 창 · 방문 읽기와 살아 있는 선점 셈은 전역 쓰기 잠금 안의 질의다 - 쌓인 행에 비례해 훑지 않고 색인을 탄다(일반 계획).
func TestWindowQueriesUseIndexes(t *testing.T) {
	ctx := context.Background()
	f := newWinFixture(t)
	s := f.s
	const ts = `'2026-12-01T00:00:00.000000Z'`
	pgExec(t, s, `INSERT INTO conversation_window(machine_id, window_id, cred_sha, touched_at)
		SELECT 'm-a', 'w' || lpad(to_hex(i), 16, '0'), repeat('a', 64), `+ts+` FROM generate_series(1, 5000) AS i`)
	pgExec(t, s, `INSERT INTO conversation_window(machine_id, window_id, revoked_seq, revoked_at, touched_at)
		SELECT 'm-a', 'w' || lpad(to_hex(i), 16, '0'), i, `+ts+`, `+ts+` FROM generate_series(10001, 10050) AS i`)
	pgExec(t, s, `INSERT INTO conversation_visit(machine_id, entered_seq, window_id, cc_session_id, left_seq, left_at, entered_at)
		SELECT 'm-a', i, 'w' || lpad(to_hex(i), 16, '0'), 'cc-' || i, i + 100000, `+ts+`, `+ts+` FROM generate_series(1, 5000) AS i`)
	pgExec(t, s, `INSERT INTO conversation_visit(machine_id, entered_seq, cc_session_id, entered_at)
		SELECT 'm-a', 200000 + i, 'cc-u' || i, `+ts+` FROM generate_series(1, 5000) AS i`)
	pgExec(t, s, `INSERT INTO session(id, project, machine_id, worktree, cc_session_id, opened_at)
		SELECT 's' || i, 'p', 'm-a', '/w', 'cc-' || i, `+ts+` FROM generate_series(1, 200) AS i`)
	pgExec(t, s, `INSERT INTO item(project, id, title, body, created_at) SELECT 'p', 'i' || i, 't', 'b', `+ts+` FROM generate_series(1, 20000) AS i`)
	pgExec(t, s, `INSERT INTO claim(project, item_id, session_id, at, released_at) SELECT 'p', 'i' || i, 's' || (i % 200 + 1), `+ts+`, `+ts+`
		FROM generate_series(1, 20000) AS i`)
	pgExec(t, s, `INSERT INTO conversation_end(machine_id, entered_seq, how, seq, ended_at)
		SELECT 'm-a', i, 'session_end', i + 300000, `+ts+` FROM generate_series(1, 5000) AS i`)
	for _, tb := range []string{"conversation_window", "conversation_visit", "conversation_end", "claim"} {
		pgExec(t, s, `ANALYZE `+tb)
	}
	c, err := s.db.raw.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	simple := pgx.QueryExecModeSimpleProtocol
	if _, err := c.ExecContext(ctx, `SET plan_cache_mode = force_generic_plan`, simple); err != nil {
		t.Fatal(err)
	}
	for i, st := range []struct {
		name, sql, args, rel, index string
	}{
		{"창의 열린 방문", openVisitQuery, `('m-a', 'w0000000000000001')`, "conversation_visit", "conversation_visit_open"},
		{"대화의 최신 방문", latestVisitQuery, `('m-a', 'cc-1')`, "conversation_visit", "conversation_visit_by_cc"},
		{"창 행", `SELECT cred_sha FROM conversation_window WHERE machine_id = ? AND window_id = ?`, `('m-a', 'w0000000000000001')`,
			"conversation_window", "conversation_window_pkey"},
		{"오래된 창", staleWindowsQuery, `('2026-01-01T00:00:00.000000Z', '2026-01-01T00:00:00.000000Z', 16)`, "conversation_window",
			"conversation_window_by_touched"},
		{"오래전에 폐기된 창", revokedVisitWindowsQuery, `('2026-01-01T00:00:00.000000Z', '2026-01-01T00:00:00.000000Z', 16)`,
			"conversation_window", "conversation_window_revoked"},
		{"오래된 증명 안 된 방문", staleUnprovenQuery, `('2026-01-01T00:00:00.000000Z', '2026-01-01T00:00:00.000000Z', 16)`, "conversation_visit",
			"conversation_visit_unproven"},
		{"열린 방문 활동", touchOpenVisitsSQL, `('2026-01-01T00:00:00.000000Z', 'm-a', 'cc-1', '2026-01-01T00:00:00.000000Z')`,
			"conversation_visit", "conversation_visit_by_cc"},
		{"기계가 아는 대화", conversationOnMachineQuery, `('m-a', 'cc-1', 'm-a', 'cc-1', 'm-a', 'cc-1')`, "session", "session_by_conversation"},
		{"카드의 살아 있는 선점", cardClaimsQuery, `('s1')`, "claim", "claim_live_by_session"},
		{"다른 창에 열린 방문", openElsewhereQuery, `('m-a', 'cc-1', 1)`, "conversation_visit", "conversation_visit_by_cc"},
		{"끝 보고의 방문", visitByKeyQuery, `('m-a', 1)`, "conversation_visit", "conversation_visit_pkey"},
		{"방문의 끝 표지", visitEndsQuery, `('m-a', 1)`, "conversation_end", "conversation_end_pkey"},
		{"끝난 대화의 선점", conversationHeldQuery, `('m-a', 'cc-1')`, "session", "session_by_conversation"},
		{"끝난 대화의 카드 선점", conversationHeldQuery, `('m-a', 'cc-1')`, "claim", "claim_live_by_session"},
		{"다른 곳에 열린 방문의 끝", elsewhereEndedQuery, `('m-a', 'cc-1', 1)`, "conversation_visit", "conversation_visit_by_cc"},
		{"방문 떠남 시각", visitLeftAtQuery, `('m-a', 1)`, "conversation_visit", "conversation_visit_pkey"},
		{"기기의 최근 끝 계측 사건", endMeasureRecentQuery, `('2026-01-01T00:00:00.000000Z', 'm-a', 61)`, "event", "event_by_kind"},
		{"정리할 창의 대화", windowConversationsQuery, `('m-a', 'w0000000000000001', '2026-01-01T00:00:00.000000Z')`, "conversation_visit",
			"conversation_visit_by_window"},
	} {
		t.Run(st.name, func(t *testing.T) {
			bound, err := enginePG.bind(st.sql)
			if err != nil {
				t.Fatal(err)
			}
			name := fmt.Sprintf("win%d", i)
			if _, err := c.ExecContext(ctx, "PREPARE "+name+" AS "+bound, simple); err != nil {
				t.Fatalf("PREPARE: %v", err)
			}
			var raw string
			if err := c.QueryRowContext(ctx, "EXPLAIN (FORMAT JSON) EXECUTE "+name+st.args, simple).Scan(&raw); err != nil {
				t.Fatalf("EXPLAIN: %v", err)
			}
			var plans []struct {
				Plan planNode `json:"Plan"`
			}
			if err := json.Unmarshal([]byte(raw), &plans); err != nil || len(plans) != 1 {
				t.Fatalf("계획을 못 읽었다(%v): %s", err, raw)
			}
			uses := false
			plans[0].Plan.walk(func(n planNode) {
				// 정리 질의의 하위 질의(살아 있는 대화 - activeConvSQL)도 잰다: 창 · 방문 표는 어느 마디에서도 Seq Scan 이 아니다.
				if n.Type == "Seq Scan" && (n.Relation == st.rel || n.Relation == "conversation_visit" || n.Relation == "conversation_window") {
					t.Fatalf("%s 를 Seq Scan 으로 읽는다:\n%s", n.Relation, raw)
				}
				if n.Index == st.index {
					uses = true
				}
			})
			if !uses {
				t.Fatalf("%s 를 색인 %s 로 안 읽는다:\n%s", st.rel, st.index, raw)
			}
		})
	}
}

// 46 → 45 → 46 왕복: 행이 찬 46 원장(창 · 방문 · 끝 표지 · 카운터 + 선점 · 사건)을 45 로 내리면 네 표를 비우고 지워 갓 깐 판 45 와 같은
// 카탈로그가 되고(색인 claim_live_by_session 도 걷힌다), 다시 올리면 선점 · 사건은 그대로이고 네 표는 비었다. 새 방문 증거가 없으면 넘겨받기는
// 거절 쪽이고(no_window · holder_unseen), 새 띄움 둘(H · R) 뒤에야 선다. 옛 증표를 든 띄움은 행이 없으므로 새로 발급받는다.
// 내린 원장은 판 45 바이너리(이력에서 지은 것)가 실제로 띄워 세션을 열고 선점한다 - 카탈로그 맞댐은 그 필요조건일 뿐이다.
// 다시 세운 순번은 옛 순번 전부보다 크다 - 기기 파일 · 사건에 남은 옛 방문 번호가 새 방문을 가리키지 않는다.
func TestConversationWindowRoundTrip46To45(t *testing.T) {
	ctx := context.Background()
	_, fresh45 := ledgerAtVersion(t, 45)
	want45 := catalogSnapshot(t, fresh45)
	fd45 := buildFDAtSchema(t, 45)

	path, s := ledgerAtVersion(t, 46)
	f := winFixtureOn(t, s)
	h, hs := f.launch(t, f.devA, "m-a", "cc-h", LaunchWindow{Window: winA}, winT0)
	if err := s.AddItem(ctx, model.Item{Project: "p", ID: "x", Title: "x", Body: "x", CreatedAt: winT0}); err != nil {
		t.Fatal(err)
	}
	if err := s.Tx(f.devA, func(tx *Tx) error { _, err := tx.ClaimItemAs("p", "x", hs, "cc-h", winT0); return err }); err != nil {
		t.Fatal(err)
	}
	w := LaunchWindow{Window: winA, Cred: h.Cred}
	r, rs := f.launch(t, f.devA, "m-a", "cc-r", w, winT0)
	pgExec(t, s, `INSERT INTO conversation_end(machine_id, entered_seq, how, reason, seq, ended_at) VALUES ('m-a', ?, 'session_end', 'clear', ?, ?)`,
		h.Visit, r.Visit+1, fmtTime(winT0))
	in := TakeInput{Requester: rs, Holder: hs, Window: w}
	if got := f.verdict(t, f.devA, in); got != "ok" {
		t.Fatalf("내리기 전 넘겨받기 = %s", got)
	}
	if err := s.AddItem(ctx, model.Item{Project: "p", ID: "y", Title: "y", Body: "y", CreatedAt: winT0}); err != nil {
		t.Fatal(err)
	}
	oldMax := f.clock(t)
	events := pgCount(t, s, `SELECT count(*) FROM event`)

	if err := MigrateTo(ctx, path, 45, quietLog()); err != nil {
		t.Fatalf("46→45 내림: %v", err)
	}
	if got := catalogSnapshot(t, s); !slices.Equal(got, want45) {
		added, removed := catalogDiff(want45, got)
		t.Fatalf("46→45 내린 원장이 갓 깐 판 45 와 다르다: 더함 %q 지움 %q", added, removed)
	}
	// 판 45 바이너리가 내린 원장으로 뜨고, 기기 토큰으로 세션을 열고 항목 하나를 선점한다.
	// 등록 단계 전 서버는 소유자 계정의 기기만 세션을 연다 - 소유자 계정과 그 기기를 판 45 원장에 직접 넣는다.
	tok := mustDeviceToken(t)
	addAccount(t, s, OwnerAccountID, auth.RoleAdmin)
	pgExec(t, s, `INSERT INTO machine(id, hostname, first_seen, last_seen, account_id, name, token_hash, token_prefix) VALUES ('m-45', 'm-45', ?, ?, ?, 'm-45', ?, ?)`,
		fmtTime(authT0), fmtTime(authT0), OwnerAccountID, auth.Hash(tok), auth.Prefix(tok))
	old := serveOld(t, fd45, path)
	code, body := old.post(t, "/api/v1/sessions", tok, map[string]any{"project": "p", "project_path": "/repo/p", "machine_id": "m-45",
		"worktree": "/repo/p", "cc_session_id": "cc-45", "harness": "claude", "attended": true, "window": winA})
	sess, _ := body["session"].(map[string]any)
	sid, _ := sess["ID"].(string)
	if code != http.StatusOK && code != http.StatusCreated || sid == "" {
		t.Fatalf("판 45 서버의 세션 열기 = %d %v\n%s", code, body, old.logs.String())
	}
	if code, body := old.post(t, "/api/v1/items/y/claim", tok, map[string]any{"project": "p", "session_id": sid, "session_cc": "cc-45"}); code != http.StatusOK {
		t.Fatalf("판 45 서버의 선점 = %d %v\n%s", code, body, old.logs.String())
	}
	old.stop()
	if got := pgString(t, s, `SELECT session_id FROM claim WHERE project = 'p' AND item_id = 'y' AND released_at IS NULL`); got != sid {
		t.Fatalf("판 45 서버가 한 선점이 원장에 없다(%q, 기대 %q)", got, sid)
	}
	events = pgCount(t, s, `SELECT count(*) FROM event`)
	if err := raiseLedger(t, path, 46, nil); err != nil {
		t.Fatalf("45→46 다시 올림: %v", err)
	}
	for _, tb := range []string{"conversation_clock", "conversation_window", "conversation_visit", "conversation_end"} {
		if n := pgCount(t, s, `SELECT count(*) FROM `+tb); n != 0 {
			t.Fatalf("다시 올린 %s 에 %d 행", tb, n)
		}
	}
	if got := pgString(t, s, `SELECT session_id FROM claim WHERE project = 'p' AND item_id = 'x' AND released_at IS NULL`); got != hs {
		t.Fatalf("왕복 뒤 선점 주인 %q(기대 %q)", got, hs)
	}
	if n := pgCount(t, s, `SELECT count(*) FROM event`); n != events {
		t.Fatalf("왕복이 사건을 %d→%d 로 바꿨다", events, n)
	}
	if got := f.verdict(t, f.devA, in); got != judge.TakeNoWindow {
		t.Fatalf("왕복 뒤 옛 증표의 넘겨받기 = %s(기대 no_window)", got)
	}
	r2, _ := f.launch(t, f.devA, "m-a", "cc-r", w, winT0) // 옛 증표를 든 띄움 - 행이 없어 새로 발급한다
	if r2.Cred == "" || r2.Cred == h.Cred {
		t.Fatalf("왕복 뒤 첫 띄움 = %+v - 새 증표여야 한다", r2)
	}
	if r2.Visit <= oldMax {
		t.Fatalf("왕복 뒤 첫 방문 순번 %d 이 옛 순번의 최대 %d 보다 크지 않다 - 옛 방문 번호가 새 방문을 가리킨다", r2.Visit, oldMax)
	}
	w2 := LaunchWindow{Window: winA, Cred: r2.Cred}
	in2 := TakeInput{Requester: rs, Holder: hs, Window: w2}
	if got := f.verdict(t, f.devA, in2); got != judge.TakeHolderUnseen {
		t.Fatalf("H 의 새 방문 없이 = %s(기대 holder_unseen)", got)
	}
	f.launch(t, f.devA, "m-a", "cc-h", w2, winT0)
	f.launch(t, f.devA, "m-a", "cc-r", w2, winT0)
	if got := f.verdict(t, f.devA, in2); got != "ok" {
		t.Fatalf("새 띄움 둘(H · R) 뒤 = %s", got)
	}
}

// 쥔 대화 H 가 다른 창에 아직 열려 있으면 넘겨받기는 거절이다(holder_open_elsewhere) - 같은 대화가 두 창에 열린 것을 원장이 가를 수
// 없으므로 닫힌 쪽이다. 두 길을 실제 띄움으로 만든다:
//
//	A: H 가 창 A 에 열린 채 창 B 에서 재개됐다가 창 B 가 /clear(B) - H 의 최신 방문은 창 B 의 닫힌 방문이지만 창 A 에 열려 있다.
//	B: H 가 창 A · 창 B 에 열린 채 창 A 가 compact(창 A 의 새 방문이 H 의 최신) 뒤 창 A 가 /clear(R) - 창 B 에 열려 있다.
//
// 그 창이 다음 대화를 받아 H 의 방문이 닫히면 거절이 풀린다.
func TestTakeRefusesHolderOpenInAnotherWindow(t *testing.T) {
	t.Run("A 다른 창에서 재개된 뒤 그 창의 /clear", func(t *testing.T) {
		f := newWinFixture(t)
		a, hs := f.launch(t, f.devA, "m-a", "cc-h", LaunchWindow{Window: winA}, winT0)
		b, _ := f.launch(t, f.devA, "m-a", "cc-h", LaunchWindow{Window: winB}, winT0)
		wb := LaunchWindow{Window: winB, Cred: b.Cred}
		_, bs := f.launch(t, f.devA, "m-a", "cc-b", wb, winT0)
		in := TakeInput{Requester: bs, Holder: hs, Window: wb}
		if got := f.verdict(t, f.devA, in); got != judge.TakeHolderOpenElsewhere {
			t.Fatalf("창 A 에 열린 H = %s(기대 holder_open_elsewhere)", got)
		}
		// 창 A 가 다른 대화를 받으면 H 는 어디에도 열려 있지 않다.
		f.launch(t, f.devA, "m-a", "cc-x", LaunchWindow{Window: winA, Cred: a.Cred}, winT0)
		if got := f.verdict(t, f.devA, in); got != "ok" {
			t.Fatalf("창 A 가 넘어간 뒤 = %s", got)
		}
	})
	t.Run("B 다른 창에 열린 채 compact 뒤 /clear", func(t *testing.T) {
		f := newWinFixture(t)
		a, hs := f.launch(t, f.devA, "m-a", "cc-h", LaunchWindow{Window: winA}, winT0)
		b, _ := f.launch(t, f.devA, "m-a", "cc-h", LaunchWindow{Window: winB}, winT0)
		wa := LaunchWindow{Window: winA, Cred: a.Cred}
		if c, _ := f.launch(t, f.devA, "m-a", "cc-h", wa, winT0); c.Visit <= b.Visit {
			t.Fatalf("창 B 에 더 늦게 열린 뒤 창 A 의 compact = 방문 %d - 새 방문이어야 한다(창 B %d)", c.Visit, b.Visit)
		}
		_, rs := f.launch(t, f.devA, "m-a", "cc-r", wa, winT0)
		in := TakeInput{Requester: rs, Holder: hs, Window: wa}
		if got := f.verdict(t, f.devA, in); got != judge.TakeHolderOpenElsewhere {
			t.Fatalf("창 B 에 열린 H = %s(기대 holder_open_elsewhere)", got)
		}
		f.launch(t, f.devA, "m-a", "cc-y", LaunchWindow{Window: winB, Cred: b.Cred}, winT0)
		if got := f.verdict(t, f.devA, in); got != "ok" {
			t.Fatalf("창 B 가 넘어간 뒤 = %s", got)
		}
	})
}

// H→R→H: 같은 창으로 돌아온 H 는 새 방문이고, 이제 R 이 그 창의 앞 방문이라 H 가 R 의 선점을 넘겨받을 수 있다(R 은 지나간 방문이라
// 못 넘겨받는다). 증명 안 된 띄움 뒤 증명된 compact 는 새 방문을 연다 - 열린 방문이 같은 대화여도 그 대화의 최신 방문이 아니기 때문이다
// (그대로 두면 그 대화는 영영 증명 안 된 방문에 갇힌다). 그래도 앞의 증명 안 된 방문은 열린 채라 그 대화의 선점은 그 방문이 정리될 때까지
// 넘겨받지 못한다(holder_open_elsewhere) - 같은 창의 옛 훅 다시 띄움인지 다른 창에 함께 열린 것인지 원장이 가를 수 없다.
func TestVisitReturnAndProvenAfterUnproven(t *testing.T) {
	f := newWinFixture(t)
	h, hs := f.launch(t, f.devA, "m-a", "cc-h", LaunchWindow{Window: winA}, winT0)
	w := LaunchWindow{Window: winA, Cred: h.Cred}
	_, rs := f.launch(t, f.devA, "m-a", "cc-r", w, winT0)
	f.launch(t, f.devA, "m-a", "cc-h", w, winT0)
	if got := f.verdict(t, f.devA, TakeInput{Requester: hs, Holder: rs, Window: w}); got != "ok" {
		t.Fatalf("돌아온 H 가 R 의 선점을 = %s", got)
	}
	if got := f.verdict(t, f.devA, TakeInput{Requester: rs, Holder: hs, Window: w}); got != judge.TakeNotCurrent {
		t.Fatalf("지나간 R 이 H 의 선점을 = %s", got)
	}

	g := newWinFixture(t)
	first, gh := g.launch(t, g.devA, "m-a", "cc-h", LaunchWindow{Window: winA}, winT0)
	g.launch(t, g.devA, "m-a", "cc-h", LaunchWindow{}, winT0) // 옛 훅의 다시 띄움 - 증명 안 된 방문
	again, _ := g.launch(t, g.devA, "m-a", "cc-h", LaunchWindow{Window: winA, Cred: first.Cred}, winT0)
	got := g.visits(t, "m-a")
	if again.Visit == first.Visit || len(got) != 3 || got[2] != fmt.Sprintf("%d %s cc-h 0 0", again.Visit, winA) ||
		got[0] != fmt.Sprintf("%d %s cc-h %d 0", first.Visit, winA, again.Visit) {
		t.Fatalf("증명 안 된 방문 뒤 증명된 compact: 방문 %q(새 방문 %d)", got, again.Visit)
	}
	wa := LaunchWindow{Window: winA, Cred: first.Cred}
	_, gr := g.launch(t, g.devA, "m-a", "cc-r", wa, winT0)
	in := TakeInput{Requester: gr, Holder: gh, Window: wa}
	if v := g.verdict(t, g.devA, in); v != judge.TakeHolderOpenElsewhere {
		t.Fatalf("증명 안 된 앞 방문이 열린 H 의 선점을 같은 창의 /clear 가 = %s(기대 holder_open_elsewhere)", v)
	}
	// 그 방문이 30일 뒤 정리되면(창 A 는 그동안 쓰인다) 거절이 풀린다 - 정리는 그 대화의 그 순번 이하만 지운다.
	g.launch(t, g.devA, "m-a", "cc-r", wa, winT0.Add(20*24*time.Hour)) // 같은 대화 재개 - 창 A 를 닿는다
	if v := g.verdict(t, g.devA, in); v != judge.TakeHolderOpenElsewhere {
		t.Fatalf("증명 안 된 방문 20일 뒤 = %s(기대 holder_open_elsewhere)", v)
	}
	g.launch(t, g.devA, "m-a", "cc-r", wa, winT0.Add(31*24*time.Hour)) // 정리를 부른다
	if v := g.verdict(t, g.devA, in); v != "ok" {
		t.Fatalf("증명 안 된 방문이 정리된 뒤 = %s - 방문 %q", v, g.visits(t, "m-a"))
	}
}

// 떠난 뒤 신호는 대화의 신호(prompt · tool · mcp)만 적는다 - 옛 MCP 의 실제 길은 mcp 다. commit · push 는 워크트리의 일이라 안 적는다.
func TestSignalAfterLeaveKinds(t *testing.T) {
	for _, c := range []struct {
		kind  model.SignalKind
		marks bool
	}{{model.SignalPrompt, true}, {model.SignalTool, true}, {model.SignalMCP, true}, {model.SignalCommit, false}, {model.SignalPush, false}} {
		t.Run(string(c.kind), func(t *testing.T) {
			f := newWinFixture(t)
			h, hs := f.launch(t, f.devA, "m-a", "cc-h", LaunchWindow{Window: winA}, winT0)
			w := LaunchWindow{Window: winA, Cred: h.Cred}
			_, rs := f.launch(t, f.devA, "m-a", "cc-r", w, winT0)
			if err := f.s.Tx(f.devA, func(tx *Tx) error { return tx.Beat(hs, c.kind, winT0.Add(time.Second)) }); err != nil {
				t.Fatal(err)
			}
			want := "ok"
			if c.marks {
				want = judge.TakeHolderSignaled
			}
			if got := f.verdict(t, f.devA, TakeInput{Requester: rs, Holder: hs, Window: w}); got != want {
				t.Fatalf("%s 신호 뒤 = %s(기대 %s)", c.kind, got, want)
			}
		})
	}
}

// 순번은 요청이 시작한 차례가 아니라 커밋 차례다. 쓰기 잠금을 쥔 띄움 Tx 가 서 있는 동안 다른 요청을 별도 고루틴으로 띄우고, 그 요청이
// 잠금을 **기다리기 시작한 것**(권고 잠금 대기자)을 본 뒤에 놓는다 - 순차 실행으로 접히지 않게. 뒤에 커밋한 쪽은 이른 시각을 실었다.
//
//	신호: R 의 진입 Tx 가 커밋하기 전에 시작한 H 의 신호(시각은 R 보다 이르다)는 R 뒤에 커밋되므로 떠난 뒤 신호다(holder_signaled).
//	두 열기: R1 의 진입 Tx 가 서 있는 동안 시작한 R2 의 열기(시각은 R1 보다 이르다)가 뒤에 커밋되므로 그 창의 지금 방문은 R2 다.
func TestVisitSeqFollowsCommitOrderUnderContention(t *testing.T) {
	// hold 는 주체 c 로 대화 cc 를 창 w 에 띄우는 Tx 를 쥔 채 서 있다가, other 가 잠금을 기다리기 시작한 뒤 놓는다. 둘 다 끝날 때까지 기다린다.
	hold := func(t *testing.T, f winFixture, cc string, w LaunchWindow, at time.Time, other func() error) string {
		t.Helper()
		entered, release := make(chan struct{}), make(chan struct{})
		var once sync.Once
		rel := func() { once.Do(func() { close(release) }) }
		defer rel()
		var wg sync.WaitGroup
		errs := make([]error, 2)
		var sid string
		firstDone := make(chan struct{})
		wg.Add(2)
		go func() {
			defer wg.Done()
			defer close(firstDone)
			errs[0] = f.s.Tx(f.devA, func(tx *Tx) error {
				sess, _, err := tx.OpenSessionAs("p", "m-a", "/repo/p", cc, "", model.HarnessClaude, at)
				if err != nil {
					return err
				}
				sid = sess.ID
				if _, err := tx.EnterWindow(sess.ID, w, at); err != nil {
					return err
				}
				close(entered)
				<-release
				return nil
			})
		}()
		select {
		case <-entered:
		case <-firstDone:
			t.Fatalf("쥔 Tx 가 잠금을 쥐기 전에 끝났다: %v", errs[0])
		case <-time.After(30 * time.Second):
			t.Fatal("쥔 Tx 가 30초 안에 띄움을 적지 못했다")
		}
		if n := lockWaiters(t, f.s); n != 0 {
			t.Fatalf("다른 요청을 띄우기 전에 잠금 대기자 %d", n)
		}
		go func() {
			defer wg.Done()
			errs[1] = other()
		}()
		waitUntil(t, "다른 요청이 쓰기 잠금을 기다리기 시작한다(직렬화 안 됨이면 대기자가 0 으로 남는다)", func() bool { return lockWaiters(t, f.s) == 1 })
		rel()
		wg.Wait()
		if errs[0] != nil || errs[1] != nil {
			t.Fatal(errs)
		}
		return sid
	}

	t.Run("신호", func(t *testing.T) {
		f := newWinFixture(t)
		h, hs := f.launch(t, f.devA, "m-a", "cc-h", LaunchWindow{Window: winA}, winT0)
		w := LaunchWindow{Window: winA, Cred: h.Cred}
		rs := hold(t, f, "cc-r", w, winT0.Add(time.Hour), func() error {
			return f.s.Tx(f.devA, func(tx *Tx) error { return tx.Beat(hs, model.SignalMCP, winT0.Add(time.Minute)) })
		})
		if got := f.verdict(t, f.devA, TakeInput{Requester: rs, Holder: hs, Window: w}); got != judge.TakeHolderSignaled {
			t.Fatalf("R 진입 뒤 커밋된(시각은 앞선) H 의 신호 = %s(기대 holder_signaled)", got)
		}
	})
	t.Run("두 열기", func(t *testing.T) {
		f := newWinFixture(t)
		h, _ := f.launch(t, f.devA, "m-a", "cc-h", LaunchWindow{Window: winA}, winT0)
		w := LaunchWindow{Window: winA, Cred: h.Cred}
		var r2 string
		var e2 WindowEntry
		r1 := hold(t, f, "cc-r1", w, winT0.Add(2*time.Hour), func() error {
			return f.s.Tx(f.devA, func(tx *Tx) error {
				sess, _, err := tx.OpenSessionAs("p", "m-a", "/repo/p", "cc-r2", "", model.HarnessClaude, winT0.Add(time.Hour))
				if err != nil {
					return err
				}
				r2 = sess.ID
				e2, err = tx.EnterWindow(sess.ID, w, winT0.Add(time.Hour))
				return err
			})
		})
		cur := f.facts(t, f.devA, TakeInput{Requester: r2, Window: w}).Current
		if cur == nil || cur.CC != "cc-r2" || cur.Seq != e2.Visit {
			t.Fatalf("창의 지금 방문 = %+v - 뒤에 커밋한 R2(%d)여야 한다", cur, e2.Visit)
		}
		if got := f.verdict(t, f.devA, TakeInput{Requester: r2, Holder: r1, Window: w}); got != "ok" {
			t.Fatalf("R2 가 앞 방문 R1 의 선점을 = %s", got)
		}
		if got := f.verdict(t, f.devA, TakeInput{Requester: r1, Holder: r2, Window: w}); got != judge.TakeNotCurrent {
			t.Fatalf("R1 이 R2 의 선점을 = %s", got)
		}
	})
}

// 폐기된 창도 쓰이는 동안은 닿은 것으로 적힌다 - 폐기 30일 뒤에도 그 사이 띄움이 있었으면 정리되지 않아 다시 발급되지 않는다. 30일 동안
// 아무 띄움도 없던 폐기 창만 정리되고, 그 뒤의 띄움은 새 증표를 받는다(방문도 함께 지워져 앞 자격이 생기지 않는다).
func TestRevokedWindowStaysRevokedWhileUsed(t *testing.T) {
	f := newWinFixture(t)
	old := winT0.Add(-40 * 24 * time.Hour)
	f.launch(t, f.devA, "m-a", "cc-h", LaunchWindow{Window: winA}, old)
	f.launch(t, f.devA, "m-a", "cc-r", LaunchWindow{Window: winA}, old) // 증표 없음 - 폐기
	if e, _ := f.launch(t, f.devA, "m-a", "cc-r", LaunchWindow{Window: winA}, old.Add(20*24*time.Hour)); e != (WindowEntry{}) {
		t.Fatalf("폐기된 창의 띄움 = %+v", e)
	}
	if e, _ := f.launch(t, f.devA, "m-a", "cc-r", LaunchWindow{Window: winA}, winT0); e != (WindowEntry{}) {
		t.Fatalf("쓰이는 폐기 창이 정리돼 다시 발급됐다: %+v", e)
	}
	later := winT0.Add(31 * 24 * time.Hour)
	f.launch(t, f.devA, "m-a", "cc-z", LaunchWindow{}, later) // 정리를 부르는 띄움
	if e, _ := f.launch(t, f.devA, "m-a", "cc-r", LaunchWindow{Window: winA}, later); e.Cred == "" {
		t.Fatalf("30일 안 쓰인 폐기 창 뒤 띄움 = %+v - 새 증표여야 한다", e)
	}
}

// 폐기된 창의 방문은 폐기 시각에서 30일 뒤 지워진다 - 창 행은 쓰이는 동안 폐기 상태로 남는다. 폐기 직전에 그 창에 열려 있던 대화 H 가 다른
// 창에서 재개된 뒤 그 창의 /clear 는 holder_open_elsewhere 지만, 폐기된 창이 계속 쓰여도 거절이 기한 없이 이어지지 않는다.
func TestRevokedWindowVisitsPrunedFromRevocation(t *testing.T) {
	f := newWinFixture(t)
	_, hs := f.launch(t, f.devA, "m-a", "cc-h", LaunchWindow{Window: winA}, winT0)
	f.launch(t, f.devA, "m-a", "cc-x", LaunchWindow{Window: winA}, winT0.Add(time.Hour)) // 증표 없음 - 창 A 폐기(H 의 방문은 열린 채)
	b, _ := f.launch(t, f.devA, "m-a", "cc-h", LaunchWindow{Window: winB}, winT0.Add(2*time.Hour))
	wb := LaunchWindow{Window: winB, Cred: b.Cred}
	_, rs := f.launch(t, f.devA, "m-a", "cc-r", wb, winT0.Add(3*time.Hour))
	in := TakeInput{Requester: rs, Holder: hs, Window: wb}
	if got := f.verdict(t, f.devA, in); got != judge.TakeHolderOpenElsewhere {
		t.Fatalf("폐기된 창 A 에 열린 H = %s(기대 holder_open_elsewhere)", got)
	}
	// 폐기된 창 A 는 계속 쓰인다(20일 · 31일). 창 B 도 쓰인다.
	f.launch(t, f.devA, "m-a", "cc-x", LaunchWindow{Window: winA}, winT0.Add(20*24*time.Hour))
	f.launch(t, f.devA, "m-a", "cc-r", wb, winT0.Add(20*24*time.Hour))
	if got := f.verdict(t, f.devA, in); got != judge.TakeHolderOpenElsewhere {
		t.Fatalf("폐기 20일 뒤 = %s(기대 holder_open_elsewhere)", got)
	}
	later := winT0.Add(31 * 24 * time.Hour)
	f.launch(t, f.devA, "m-a", "cc-r", wb, later)
	if got := f.verdict(t, f.devA, in); got != "ok" {
		t.Fatalf("폐기 31일 뒤 = %s - 방문 %q", got, f.visits(t, "m-a"))
	}
	if n := pgCount(t, f.s, `SELECT count(*) FROM conversation_visit WHERE window_id = ?`, winA); n != 0 {
		t.Fatalf("폐기 31일 뒤 창 A 의 방문 %d 행이 남았다", n)
	}
	// 창 행은 폐기된 채 남아 다시 발급되지 않는다.
	if e, _ := f.launch(t, f.devA, "m-a", "cc-x", LaunchWindow{Window: winA}, later); e != (WindowEntry{}) {
		t.Fatalf("쓰이는 폐기 창이 다시 발급됐다: %+v", e)
	}
	if n := pgCount(t, f.s, `SELECT count(*) FROM conversation_window WHERE window_id = ? AND revoked_at IS NOT NULL`, winA); n != 1 {
		t.Fatalf("폐기된 창 A 행 %d", n)
	}
}

// 다른 창에 열린 방문 때문인 거절(holder_open_elsewhere)은 그 창이 30일 동안 아무 띄움도 없어 정리되면 풀린다 - 터미널을 닫고 새 창에서
// 재개한 뒤 /clear 하는 흔한 길의 대가가 30일에서 끝난다.
func TestTakeOpenElsewhereReleasedWhenWindowPruned(t *testing.T) {
	f := newWinFixture(t)
	_, hs := f.launch(t, f.devA, "m-a", "cc-h", LaunchWindow{Window: winA}, winT0) // 창 A - 이 뒤로 닫혀 다시 안 뜬다
	b, _ := f.launch(t, f.devA, "m-a", "cc-h", LaunchWindow{Window: winB}, winT0.Add(24*time.Hour))
	wb := LaunchWindow{Window: winB, Cred: b.Cred}
	_, rs := f.launch(t, f.devA, "m-a", "cc-r", wb, winT0.Add(25*time.Hour))
	in := TakeInput{Requester: rs, Holder: hs, Window: wb}
	if got := f.verdict(t, f.devA, in); got != judge.TakeHolderOpenElsewhere {
		t.Fatalf("닫은 창 A 에 열린 H = %s(기대 holder_open_elsewhere)", got)
	}
	f.launch(t, f.devA, "m-a", "cc-r", wb, winT0.Add(29*24*time.Hour)) // 30일 전 - 아직 거절
	if got := f.verdict(t, f.devA, in); got != judge.TakeHolderOpenElsewhere {
		t.Fatalf("창 A 의 마지막 띄움 29일 뒤 = %s(기대 holder_open_elsewhere)", got)
	}
	f.launch(t, f.devA, "m-a", "cc-r", wb, winT0.Add(31*24*time.Hour))
	if got := f.verdict(t, f.devA, in); got != "ok" {
		t.Fatalf("창 A 의 마지막 띄움 31일 뒤 = %s - 방문 %q", got, f.visits(t, "m-a"))
	}
}

// 순번 바닥은 늘 선다: 카운터 행이 옛 값으로 되돌아가도(백업 복원) 다음 순번은 옛 값 + 1 이 아니라 원장 시계의 마이크로초 이상이다 - 기기
// 파일 · 사건에 남은 번호가 새 방문을 가리키지 않는다. 바닥보다 큰 값에서는 + 1 이다(순번 순서 = 커밋 순서).
func TestClockFloorHoldsAfterRestore(t *testing.T) {
	f := newWinFixture(t)
	first, _ := f.launch(t, f.devA, "m-a", "cc-h", LaunchWindow{Window: winA}, winT0)
	pgExec(t, f.s, `UPDATE conversation_clock SET n = 5 WHERE id = 1`) // 옛 백업의 카운터
	// 바닥은 원장 시계로 잰다(clockNext 와 같은 시계) - 시험 프로세스의 시계와 PG 컨테이너의 시계는 어긋날 수 있다.
	ledgerMicros := func() int64 {
		return pgCount(t, f.s, `SELECT floor(extract(epoch FROM clock_timestamp()) * 1000000)::bigint`)
	}
	floor := ledgerMicros()
	e, _ := f.launch(t, f.devA, "m-a", "cc-r", LaunchWindow{Window: winA, Cred: first.Cred}, winT0)
	if e.Visit <= first.Visit || e.Visit < floor {
		t.Fatalf("되돌린 카운터 뒤 순번 = %d - 앞 방문 %d · 바닥 %d 보다 커야 한다", e.Visit, first.Visit, floor)
	}
	ahead := ledgerMicros() + (24 * time.Hour).Microseconds()
	pgExec(t, f.s, `UPDATE conversation_clock SET n = ? WHERE id = 1`, ahead)
	e2, _ := f.launch(t, f.devA, "m-a", "cc-h", LaunchWindow{Window: winA, Cred: first.Cred}, winT0)
	if e2.Visit != ahead+1 {
		t.Fatalf("바닥보다 큰 카운터 뒤 순번 = %d(기대 %d)", e2.Visit, ahead+1)
	}
}

// 요청 카드가 원장에 없으면 판정 재료는 「주체의 카드가 아님」이라 other_device 로 접힌다. 「없는 카드」(404)와 「남의 카드」를 가르는 것은
// 넘겨받기 쓰기 경로(서비스)의 앞 관문 몫이다 - 이 시험은 판정 재료가 없는 카드를 자격으로 접지 않는 것만 잠근다.
func TestTakeFactsMissingRequesterCard(t *testing.T) {
	f := newWinFixture(t)
	h, hs := f.launch(t, f.devA, "m-a", "cc-h", LaunchWindow{Window: winA}, winT0)
	in := TakeInput{Requester: "s-none", Holder: hs, Window: LaunchWindow{Window: winA, Cred: h.Cred}}
	if fa := f.facts(t, f.devA, in); fa.RequesterOwned || fa.RequesterCC != "" || fa.RequesterLatest != nil {
		t.Fatalf("없는 요청 카드의 재료 = %+v", fa)
	}
	if got := f.verdict(t, f.devA, in); got != judge.TakeOtherDevice {
		t.Fatalf("없는 요청 카드 = %s(기대 other_device)", got)
	}
}

// 신호를 낸 대화(BeatAs 의 cc)로 방문을 적는다: 빈 카드가 다른 대화로 옮겨진(rekey) 뒤 도착한 옛 대화의 늦은 MCP 신호는 그 옛 대화의 떠난 뒤
// 신호다 - 카드 행의 지금 cc(새 대화)로 적으면 옛 대화가 살아 있다는 증거를 잃는다. cc 를 안 댄 신호(옛 클라이언트 · 훅)는 카드 행의 cc 다.
func TestBeatAsRecordsTheSignallingConversation(t *testing.T) {
	f := newWinFixture(t)
	h, hs := f.launch(t, f.devA, "m-a", "cc-h", LaunchWindow{Window: winA}, winT0)
	f.launch(t, f.devA, "m-a", "cc-r", LaunchWindow{Window: winA, Cred: h.Cred}, winT0.Add(time.Second))
	pgExec(t, f.s, `UPDATE session SET cc_session_id = 'cc-n' WHERE id = ?`, hs) // 그 카드가 새 대화로 옮겨졌다
	hSig := func() int64 {
		return pgCount(t, f.s, `SELECT COALESCE(last_signal_seq, 0) FROM conversation_visit WHERE cc_session_id = 'cc-h'`)
	}
	if err := f.s.Tx(f.devA, func(tx *Tx) error { return tx.Beat(hs, model.SignalMCP, winT0.Add(2*time.Second)) }); err != nil {
		t.Fatal(err)
	}
	if n := hSig(); n != 0 {
		t.Fatalf("cc 없는 신호가 옛 대화의 떠난 뒤 신호 %d 로 적혔다 - 카드 행의 지금 대화 것이어야 한다", n)
	}
	beatAs := func(cc string, at time.Time) bool {
		t.Helper()
		var unknown bool
		if err := f.s.Tx(f.devA, func(tx *Tx) error {
			var err error
			unknown, err = tx.BeatAs(hs, cc, model.SignalMCP, at)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return unknown
	}
	if beatAs("cc-h", winT0.Add(3*time.Second)) {
		t.Fatal("그 기기가 아는 옛 대화(cc-h)를 모른다고 했다")
	}
	if n := hSig(); n == 0 {
		t.Fatal("옛 대화(cc-h)가 밝힌 늦은 신호가 그 대화의 떠난 뒤 신호로 안 섰다")
	}
	// 그 카드의 기기가 모르는 대화(지어낸 cc)면 신호 행만 적고 대화 관측 · 방문 쪽은 안 적는다 - 카드 행의 지금 대화로 접지도 않는다.
	seen := func() int64 {
		return pgCount(t, f.s, `SELECT count(*) FROM conversation_seen WHERE cc_session_id IN ('cc-x', 'cc-n')`)
	}
	before := seen()
	if !beatAs("cc-x", winT0.Add(4*time.Second)) {
		t.Fatal("모르는 대화(cc-x)의 신호를 아는 대화로 적었다")
	}
	if got := seen(); got != before {
		t.Fatalf("모르는 대화의 신호가 대화 관측을 %d → %d 로 바꿨다", before, got)
	}
	if n := pgCount(t, f.s, `SELECT count(*) FROM signal WHERE session_id = ? AND kind = 'mcp' AND at = ?`, hs, fmtTime(winT0.Add(4*time.Second))); n != 1 {
		t.Fatalf("모르는 대화의 신호도 카드의 신호 행은 적어야 한다(%d)", n)
	}
	// 남의 기기(m-b)에 있는 대화는 이 카드의 기기가 아는 대화가 아니다.
	f.launch(t, f.devB, "m-b", "cc-b", LaunchWindow{Window: winC}, winT0)
	if !beatAs("cc-b", winT0.Add(5*time.Second)) {
		t.Fatal("남의 기기의 대화(cc-b)를 이 카드의 기기가 아는 대화로 봤다")
	}
}

// 정리는 마지막 활동(띄움 · 신호 중 늦은 것) 기준이다: 다른 창에서 재개해 계속 신호를 내는 대화 H 는 앞 창의 열린 방문이 30일 넘게 다시
// 띄워지지 않아도 정리되지 않는다(holder_open_elsewhere 가 이어진다 - H 는 살아 있다). H 가 조용해지고 30일이 지나야 풀린다. 활동 시각은
// 한 시간 단위로만 다시 적는다(신호마다 방문 행을 고치지 않는다).
func TestPruneKeepsVisitsOfASignallingConversation(t *testing.T) {
	f := newWinFixture(t)
	_, hs := f.launch(t, f.devA, "m-a", "cc-h", LaunchWindow{Window: winA}, winT0) // 창 A - 이 뒤로 다시 안 뜬다
	b, _ := f.launch(t, f.devA, "m-a", "cc-h", LaunchWindow{Window: winB}, winT0.Add(24*time.Hour))
	wb := LaunchWindow{Window: winB, Cred: b.Cred}
	activeOf := func() string {
		var s string
		if err := f.s.db.QueryRowContext(context.Background(), `SELECT COALESCE(active_at, '-') FROM conversation_visit WHERE window_id = ? AND cc_session_id = 'cc-h'`,
			winA).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	f.beat(t, f.devA, hs, winT0.Add(29*24*time.Hour)) // H 는 창 B 에서 계속 일한다(창 A 의 방문도 열린 채)
	first := activeOf()
	f.beat(t, f.devA, hs, winT0.Add(29*24*time.Hour+30*time.Minute))
	if got := activeOf(); got != first || first == "-" {
		t.Fatalf("한 시간 안의 신호가 활동 시각을 다시 적었다: %s → %s", first, got)
	}
	_, rs := f.launch(t, f.devA, "m-a", "cc-r", wb, winT0.Add(29*24*time.Hour+time.Hour)) // 창 B 의 /clear - H 는 조용해진다
	in := TakeInput{Requester: rs, Holder: hs, Window: wb}
	f.launch(t, f.devA, "m-a", "cc-r", wb, winT0.Add(31*24*time.Hour)) // 창 A 의 띄움 31일 뒤 정리를 부른다
	if got := f.verdict(t, f.devA, in); got != judge.TakeHolderOpenElsewhere {
		t.Fatalf("신호를 내는 H 의 창 A 방문이 띄움 31일 뒤 = %s(기대 holder_open_elsewhere)", got)
	}
	f.launch(t, f.devA, "m-a", "cc-r", wb, winT0.Add(60*24*time.Hour)) // H 의 마지막 신호 31일 뒤
	if got := f.verdict(t, f.devA, in); got != "ok" {
		t.Fatalf("조용해진 H 의 마지막 신호 31일 뒤 = %s - 방문 %q", got, f.visits(t, "m-a"))
	}
}

// 떠난 뒤 신호는 활동으로 안 적는다: 증명 안 된 방문(닫히지 않는다)을 가진 대화 H 가 제 마지막 창을 떠난 뒤 어딘가에서 계속 신호를 내도
// 그 방문은 떠나기 전 마지막 활동부터 30일 뒤 정리된다 - 대화가 사는 동안 내내 남지 않는다. 그동안 넘겨받기는 거절이다(열린 방문 ·
// 떠난 뒤 신호 - 정리 뒤에도 살아 있는 H 는 떠난 뒤 신호가 잡는다). 제 마지막 창에 있는 동안의 신호는 열린 방문 전부를 활동으로 적는다.
func TestUnprovenVisitAgesOnceTheConversationLeaves(t *testing.T) {
	f := newWinFixture(t)
	first, hs := f.launch(t, f.devA, "m-a", "cc-h", LaunchWindow{Window: winA}, winT0)
	f.launch(t, f.devA, "m-a", "cc-h", LaunchWindow{}, winT0) // 옛 훅의 다시 띄움 - 증명 안 된 방문
	wa := LaunchWindow{Window: winA, Cred: first.Cred}
	f.launch(t, f.devA, "m-a", "cc-h", wa, winT0)
	unproven := func() string {
		var s string
		if err := f.s.db.QueryRowContext(context.Background(), `SELECT COALESCE(max(COALESCE(active_at, entered_at)), '-') FROM conversation_visit
			WHERE cc_session_id = 'cc-h' AND window_id IS NULL`).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	f.beat(t, f.devA, hs, winT0.Add(2*24*time.Hour)) // 제 마지막 창(A)에 있는 동안 - 열린 방문 전부가 활동한다
	inWindow := unproven()
	if inWindow != fmtTime(winT0.Add(2*24*time.Hour)) {
		t.Fatalf("창 안의 신호 뒤 증명 안 된 방문의 활동 %s", inWindow)
	}
	_, rs := f.launch(t, f.devA, "m-a", "cc-r", wa, winT0.Add(3*24*time.Hour)) // 창 A 의 /clear - H 가 제 마지막 창을 떠난다
	for _, d := range []int{10, 25, 32} {
		f.beat(t, f.devA, hs, winT0.Add(time.Duration(d)*24*time.Hour)) // 떠난 H 는 다른 곳에서 계속 신호를 낸다
	}
	if got := unproven(); got != inWindow {
		t.Fatalf("떠난 뒤 신호가 증명 안 된 방문의 활동을 %s → %s 로 올렸다", inWindow, got)
	}
	in := TakeInput{Requester: rs, Holder: hs, Window: wa}
	if got := f.verdict(t, f.devA, in); got == "ok" {
		t.Fatal("떠난 뒤 신호를 내는 H 의 선점을 넘겨받았다")
	}
	f.launch(t, f.devA, "m-a", "cc-r", wa, winT0.Add(33*24*time.Hour)) // 떠나기 전 마지막 활동 31일 뒤 - 정리를 부른다
	if got := unproven(); got != "-" {
		t.Fatalf("떠난 대화의 증명 안 된 방문이 정리되지 않았다(활동 %s) - 방문 %q", got, f.visits(t, "m-a"))
	}
	if got := f.verdict(t, f.devA, in); got != judge.TakeHolderSignaled {
		t.Fatalf("정리 뒤 떠난 뒤 신호를 낸 H 의 선점 = %s(기대 holder_signaled)", got)
	}
}
