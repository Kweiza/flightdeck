package store

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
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
	b, _ := f.launch(t, f.devB, "m-b", "cc-h", LaunchWindow{Window: winA, Cred: a.Cred}, winT0)
	if b.Cred == "" || b.Cred == a.Cred {
		t.Fatalf("다른 기기의 같은 창 글 = %+v - 제 기기의 새 증표여야 한다", b)
	}
	if n := pgCount(t, f.s, `SELECT count(*) FROM conversation_window WHERE revoked_seq IS NOT NULL`); n != 0 {
		t.Fatalf("다른 기기의 띄움이 창 %d 개를 폐기했다", n)
	}
	if got := f.verdict(t, f.devB, TakeInput{Window: LaunchWindow{Window: winA, Cred: a.Cred}}); got != judge.TakeWindowUnproven {
		t.Fatalf("남의 기기 증표로 잰 창 = %s", got)
	}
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
	if got := f.verdict(t, f.devA, TakeInput{Requester: br, Holder: hs, Window: w}); got == "ok" {
		t.Fatal("다른 계정 카드를 요청 쪽으로 읽었다")
	}
	// 다른 계정의 기기 토큰은 같은 카드 id · 같은 창 글 · 진짜 증표로도 넘겨받지 못한다.
	if got := f.verdict(t, f.devB, TakeInput{Requester: r2, Holder: hs, Window: w}); got != judge.TakeWindowUnproven && got != judge.TakeNoWindow {
		t.Fatalf("다른 계정 기기 = %s", got)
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
	pgExec(t, s, `INSERT INTO conversation_visit(machine_id, entered_seq, window_id, cc_session_id, left_seq, left_at, entered_at)
		SELECT 'm-a', i, 'w' || lpad(to_hex(i), 16, '0'), 'cc-' || i, i + 100000, `+ts+`, `+ts+` FROM generate_series(1, 5000) AS i`)
	pgExec(t, s, `INSERT INTO conversation_visit(machine_id, entered_seq, cc_session_id, entered_at)
		SELECT 'm-a', 200000 + i, 'cc-u' || i, `+ts+` FROM generate_series(1, 5000) AS i`)
	pgExec(t, s, `INSERT INTO session(id, project, machine_id, worktree, cc_session_id, opened_at)
		SELECT 's' || i, 'p', 'm-a', '/w', 'cc-' || i, `+ts+` FROM generate_series(1, 200) AS i`)
	pgExec(t, s, `INSERT INTO item(project, id, title, body, created_at) SELECT 'p', 'i' || i, 't', 'b', `+ts+` FROM generate_series(1, 20000) AS i`)
	pgExec(t, s, `INSERT INTO claim(project, item_id, session_id, at, released_at) SELECT 'p', 'i' || i, 's' || (i % 200 + 1), `+ts+`, `+ts+`
		FROM generate_series(1, 20000) AS i`)
	for _, tb := range []string{"conversation_window", "conversation_visit", "claim"} {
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
		{"오래된 창", `SELECT machine_id, window_id FROM conversation_window WHERE touched_at < ? ORDER BY touched_at, machine_id, window_id LIMIT ?`,
			`('2026-01-01T00:00:00.000000Z', 16)`, "conversation_window", "conversation_window_by_touched"},
		{"오래된 증명 안 된 방문", `SELECT machine_id, cc_session_id, entered_seq FROM conversation_visit WHERE window_id IS NULL AND entered_at < ?
			ORDER BY entered_at, machine_id, entered_seq LIMIT ?`, `('2026-01-01T00:00:00.000000Z', 16)`, "conversation_visit", "conversation_visit_unproven"},
		{"카드의 살아 있는 선점", cardClaimsQuery, `('s1')`, "claim", "claim_live_by_session"},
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
				if n.Type == "Seq Scan" && n.Relation == st.rel {
					t.Fatalf("%s 를 Seq Scan 으로 읽는다:\n%s", st.rel, raw)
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
// (판 45 바이너리로 그 원장을 실제로 여는 것은 이 시험 밖 - 작업 기록의 실기동이 잰다.)
func TestConversationWindowRoundTrip46To45(t *testing.T) {
	ctx := context.Background()
	_, fresh45 := ledgerAtVersion(t, 45)
	want45 := catalogSnapshot(t, fresh45)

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
	events := pgCount(t, s, `SELECT count(*) FROM event`)

	if err := MigrateTo(ctx, path, 45, quietLog()); err != nil {
		t.Fatalf("46→45 내림: %v", err)
	}
	if got := catalogSnapshot(t, s); !slices.Equal(got, want45) {
		added, removed := catalogDiff(want45, got)
		t.Fatalf("46→45 내린 원장이 갓 깐 판 45 와 다르다: 더함 %q 지움 %q", added, removed)
	}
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
