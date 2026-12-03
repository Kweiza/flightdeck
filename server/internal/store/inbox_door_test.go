package store

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
)

// 받는 곳 적기 문(PutInbox 의 조정 세션 판정)과 관측 옮기기.

func doorBool(v bool) *bool    { return &v }
func doorStr(v string) *string { return &v }

// doorSession 은 하네스 harness 로 연 세션에 attended 관측을 직접 적은 행이다(nil 이면 NULL - 옛 행).
func doorSession(t *testing.T, s *Store, cc, harness string, attended *bool) model.Session {
	t.Helper()
	ctx := context.Background()
	sess, _, err := s.OpenSessionAs(ctx, "p", "m1", "/w/"+cc, cc, "", harness, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if attended != nil {
		if err := s.Tx(ctx, func(tx *Tx) error { _, e := tx.setSessionLaunch(sess.ID, nil, attended); return e }); err != nil {
			t.Fatal(err)
		}
	}
	return sess
}

func doorCounts(t *testing.T, s *Store) [3]int {
	t.Helper()
	return [3]int{
		countRows(t, s, `SELECT COUNT(*) FROM session_inbox`),
		countRows(t, s, `SELECT COUNT(*) FROM event`),
		countRows(t, s, `SELECT COUNT(*) FROM session WHERE launch_rel IS NOT NULL OR attended IS NOT NULL`),
	}
}

// 알려진 비-Claude · attended=false 는 첫 등록이든 기존 행이든 거절이고, 거절은 아무것도 안 쓴다(같은 소켓의 남의 행 · 자기 행 그대로).
// 미상(옛 행 · 옛 플러그인의 첫 PUT)은 호환 예외로 선다.
func TestPutInboxDoorRefusesNonCoordinatorsWithoutWriting(t *testing.T) {
	s := newStore(t)
	seed(t, s, "p")
	ctx := context.Background()

	legacy := doorSession(t, s, "cc-legacy", "", nil) // 하네스 · attended 모두 NULL
	if _, err := s.PutInbox(ctx, legacy.ID, "/s/shared", "default", LaunchObs{}, inboxAt); err != nil {
		t.Fatalf("옛 행의 첫 PUT 이 호환 예외로 서야 한다: %v", err)
	}
	claudeOld := doorSession(t, s, "cc-claude-old", model.HarnessClaude, nil) // 옛 플러그인: claude 선언, attended 없음
	if _, err := s.PutInbox(ctx, claudeOld.ID, "/s/own", "default", LaunchObs{}, inboxAt); err != nil {
		t.Fatalf("attended 없는 claude 행의 첫 PUT 이 서야 한다: %v", err)
	}

	codex := doorSession(t, s, "cc-codex", "codex", nil)
	worker := doorSession(t, s, "cc-worker", model.HarnessClaude, doorBool(false))
	for _, c := range []struct {
		name string
		id   string
		obs  LaunchObs
		why  string
	}{
		{"codex 첫 PUT", codex.ID, LaunchObs{}, judge.CoordNotClaude},
		{"작업자가 실은 attended=false", worker.ID, LaunchObs{Observed: true, Attended: doorBool(false)}, judge.CoordUnattended},
		{"요청이 실은 attended=false", claudeOld.ID, LaunchObs{Observed: true, Attended: doorBool(false), Rel: doorStr("x")}, judge.CoordUnattended},
		{"codex 가 attended=true 를 실어도", codex.ID, LaunchObs{Observed: true, Attended: doorBool(true)}, judge.CoordNotClaude},
	} {
		before := doorCounts(t, s)
		_, err := s.PutInbox(ctx, c.id, "/s/shared", "plan", c.obs, inboxAt.Add(time.Hour))
		var nc *NotCoordinatorError
		if !errors.As(err, &nc) || nc.Why != c.why || nc.SessionID != c.id {
			t.Fatalf("%s: 오류 = %v, NotCoordinatorError(%s) 여야 한다", c.name, err, c.why)
		}
		if after := doorCounts(t, s); after != before {
			t.Fatalf("%s: 거절 뒤 (받는 곳, 이벤트, 관측 행) %v → %v, 원장 변화 0 이어야 한다", c.name, before, after)
		}
	}
	// 같은 소켓의 옛 행 · 거절된 세션 자신의 행이 그대로다.
	got := inboxSockets(t, s, "p", "m1")
	if got["cc-legacy"] != "/s/shared|default" || got["cc-claude-old"] != "/s/own|default" || len(got) != 2 {
		t.Fatalf("거절 뒤 받는 곳 = %v, 처음 둘 그대로여야 한다", got)
	}
	if sess, _ := s.GetSession(ctx, claudeOld.ID); sess.Attended != nil || sess.LaunchRel != nil {
		t.Fatalf("거절된 요청의 관측이 적혔다: %+v", sess)
	}

	// 기존 등록 행의 판정: 같은 소켓 다시 적기의 생략은 행 값으로 잰다 - 그 행이 attended=false 면 거절이고, 있던 받는 곳은 지우지 않는다.
	if err := s.Tx(ctx, func(tx *Tx) error { _, e := tx.setSessionLaunch(claudeOld.ID, nil, doorBool(false)); return e }); err != nil {
		t.Fatal(err)
	}
	var nc *NotCoordinatorError
	if _, err := s.PutInbox(ctx, claudeOld.ID, "/s/own", "", LaunchObs{}, inboxAt); !errors.As(err, &nc) || nc.Why != judge.CoordUnattended {
		t.Fatalf("기존 행의 attended=false 다시 적기 = %v, 거절이어야 한다", err)
	}
	if got := inboxSockets(t, s, "p", "m1"); got["cc-claude-old"] != "/s/own|default" {
		t.Fatalf("거절이 기존 받는 곳을 지웠다: %v", got)
	}
}

// 관측은 소켓과 한 Tx 에 덮이고, 받는 곳이 다른 행으로 옮기면 그 행이 관측을 갖는다. 같은 소켓 다시 적기의 생략은 있던 관측을 안 지운다.
func TestPutInboxCarriesTheObservationWithTheSocket(t *testing.T) {
	s := newStore(t)
	seed(t, s, "p")
	ctx := context.Background()
	a := doorSession(t, s, "cc-a", model.HarnessClaude, nil)
	b, _, err := s.OpenSessionAs(ctx, "p", "m1", "/w/other-worktree", "cc-a", "", model.HarnessClaude, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.PutInbox(ctx, a.ID, "/s/1", "default", LaunchObs{Observed: true, Rel: doorStr("board"), Attended: doorBool(true)}, inboxAt); err != nil {
		t.Fatal(err)
	}
	if _, err := s.PutInbox(ctx, b.ID, "/s/1", "", LaunchObs{Observed: true, Rel: doorStr("board"), Attended: doorBool(true)}, inboxAt); err != nil {
		t.Fatal(err)
	}
	rows, err := s.ListInbox(ctx, "p", "m1")
	if err != nil || len(rows) != 1 || rows[0].SessionID != b.ID {
		t.Fatalf("옮긴 뒤 받는 곳 = %+v (%v), b 하나여야 한다", rows, err)
	}
	gb, _ := s.GetSession(ctx, b.ID)
	if gb.LaunchRel == nil || *gb.LaunchRel != "board" || gb.Attended == nil || !*gb.Attended {
		t.Fatalf("옮긴 행의 관측 = rel %v attended %v, board · true 여야 한다", gb.LaunchRel, gb.Attended)
	}
	// 옛 훅의 생략은 덮지 않는다.
	if _, err := s.PutInbox(ctx, b.ID, "/s/1", "", LaunchObs{}, inboxAt); err != nil {
		t.Fatal(err)
	}
	if gb, _ = s.GetSession(ctx, b.ID); gb.LaunchRel == nil || *gb.LaunchRel != "board" || gb.Attended == nil {
		t.Fatalf("생략이 관측을 지웠다: %+v", gb)
	}
}

// launchCell 은 세션 행의 (launch_rel, attended, 받는 곳 소켓)이다 - 단정의 좌표계는 원장 행이다.
func launchCell(t *testing.T, s *Store, id string) [3]string {
	t.Helper()
	sess, err := s.GetSession(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	out := [3]string{"NULL", "NULL", ""}
	if sess.LaunchRel != nil {
		out[0] = `"` + *sess.LaunchRel + `"`
	}
	if sess.Attended != nil {
		out[1] = "false"
		if *sess.Attended {
			out[1] = "true"
		}
	}
	for _, r := range inboxSocketsByID(t, s, sess) {
		out[2] = r
	}
	return out
}

func inboxSocketsByID(t *testing.T, s *Store, sess model.Session) []string {
	t.Helper()
	rows, err := s.ListInbox(context.Background(), sess.Project, sess.MachineID)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, r := range rows {
		if r.SessionID == sess.ID {
			out = append(out, r.Socket)
		}
	}
	return out
}

// 행의 소켓과 그 소켓을 분류하는 관측은 늘 한 요청이 같이 쓴 것이다(관측 · 관측 실패 · 생략의 세 상태):
// (a) 앞 프로세스가 적은 뒤 같은 cc 의 다른 프로세스가 관측 실패로 다른 소켓을 적으면 launch_rel 은 NULL 이다 - 앞 값이 안 남는다.
// 같은 소켓 다시 적기의 관측 실패도 NULL 이다.
// (c) attended=false 가 적힌 행에 늦게 온 true PUT 은 그 PUT 의 관측과 소켓이 짝이다(판정은 요청 값).
// (d) 옛 플러그인(생략)의 같은 소켓 다시 적기는 값을 두고, 다른 소켓 적기는 두 칸을 NULL 로 갈음한다(앞 값을 판정에도 안 쓴다).
func TestPutInboxPairsTheSocketWithItsOwnObservation(t *testing.T) {
	s := newStore(t)
	seed(t, s, "p")
	ctx := context.Background()
	a := doorSession(t, s, "cc-a", model.HarnessClaude, nil)
	put := func(sock string, obs LaunchObs) {
		t.Helper()
		if _, err := s.PutInbox(ctx, a.ID, sock, "default", obs, inboxAt); err != nil {
			t.Fatalf("PUT %s %+v: %v", sock, obs, err)
		}
	}
	want := func(label string, w [3]string) {
		t.Helper()
		if got := launchCell(t, s, a.ID); got != w {
			t.Fatalf("%s: (launch_rel, attended, 소켓) = %v, 기대 %v", label, got, w)
		}
	}
	seen := func(rel string) LaunchObs {
		return LaunchObs{Observed: true, Rel: doorStr(rel), Attended: doorBool(true)}
	}
	unknownRel := LaunchObs{Observed: true, Attended: doorBool(true)}

	put("/s/A", seen("board"))
	want("A 등록", [3]string{`"board"`, "true", "/s/A"})
	put("/s/B", unknownRel)
	want("(a) B 의 관측 실패 등록", [3]string{"NULL", "true", "/s/B"})
	put("/s/B", seen("docs"))
	put("/s/B", unknownRel)
	want("(a) 같은 소켓 다시 적기의 관측 실패", [3]string{"NULL", "true", "/s/B"})

	put("/s/B", seen("board"))
	put("/s/B", LaunchObs{})
	want("(d) 옛 플러그인의 같은 소켓 다시 적기", [3]string{`"board"`, "true", "/s/B"})
	put("/s/C", LaunchObs{})
	want("(d) 옛 플러그인의 다른 소켓 적기", [3]string{"NULL", "NULL", "/s/C"})

	if err := s.Tx(ctx, func(tx *Tx) error { _, e := tx.setSessionLaunch(a.ID, doorStr("old"), doorBool(false)); return e }); err != nil {
		t.Fatal(err)
	}
	put("/s/D", seen("board"))
	want("(c) false 뒤 늦은 true PUT", [3]string{`"board"`, "true", "/s/D"})

	if err := s.Tx(ctx, func(tx *Tx) error { _, e := tx.setSessionLaunch(a.ID, doorStr("old"), doorBool(false)); return e }); err != nil {
		t.Fatal(err)
	}
	put("/s/E", LaunchObs{}) // 행의 false 는 소켓 D 의 짝이다 - 소켓 E 의 판정 재료가 아니다(호환 예외로 선다)
	want("(d) 다른 소켓의 생략은 앞 짝을 판정에도 안 쓴다", [3]string{"NULL", "NULL", "/s/E"})
}

// 카드의 세션 재료: 카드 없음은 NFItem, 선점 없음 · 반납은 오류가 아니다(ErrNotFound 를 나눠 쓰지 않는다). paths 를 못 풀면 오류가
// 아니라 PathsErr 다(갈래 재료 실패 - 세션 몫은 그대로 읽힌다).
func TestDoorbellCardSeparatesMissingCardFromMissingClaim(t *testing.T) {
	s := newStore(t)
	seed(t, s, "p")
	ctx := context.Background()
	sess := mustSession(t, s, "p", "cc-1")
	card := func(item string) (DoorbellCard, error) {
		var out DoorbellCard
		err := s.ReadTx(ctx, func(q Reader) error {
			var e error
			out, e = DoorbellCardIn(ctx, q, "p", item)
			return e
		})
		return out, err
	}
	read := func(item string) (CardSessions, error) {
		c, err := card(item)
		if err == nil && c.PathsErr != nil {
			t.Fatalf("paths 해석 실패: %v", c.PathsErr)
		}
		return c.Sessions, err
	}
	_, err := read("nope")
	var nf *NotFoundError
	if !errors.As(err, &nf) || nf.Kind != NFItem {
		t.Fatalf("없는 카드 = %v, NFItem 이어야 한다", err)
	}
	if err := s.AddItem(ctx, model.Item{Project: "p", ID: "it", Title: "t", CreatedSession: sess.ID, DispatchedBy: sess.ID}); err != nil {
		t.Fatal(err)
	}
	if got, err := read("it"); err != nil || got != (CardSessions{Dispatched: sess.ID, Created: sess.ID}) {
		t.Fatalf("선점 없는 카드 = %+v, %v - 오류 없이 선점만 비어야 한다", got, err)
	}
	if _, err := s.ClaimItem(ctx, "p", "it", sess.ID, inboxAt); err != nil {
		t.Fatal(err)
	}
	if got, err := read("it"); err != nil || got.Claimer != sess.ID {
		t.Fatalf("선점한 카드 = %+v, %v", got, err)
	}
	if err := s.ReleaseClaim(ctx, "p", "it", sess.ID); err != nil {
		t.Fatal(err)
	}
	if got, err := read("it"); err != nil || got.Claimer != "" {
		t.Fatalf("반납한 카드 = %+v, %v - 선점이 비어야 한다", got, err)
	}
	pgExec(t, s, `UPDATE item SET paths = 'not json' WHERE project = 'p' AND id = 'it'`)
	if got, err := card("it"); err != nil || got.PathsErr == nil || got.Paths != nil || got.Sessions.Dispatched != sess.ID {
		t.Fatalf("깨진 paths = %+v, %v - 오류 없이 PathsErr 와 세션 몫이어야 한다", got, err)
	}
}

// queryCounter 는 읽는 면 하나의 질의 수를 센다(비용이 입력 크기에 비례하지 않는지 재는 자리).
type queryCounter struct {
	Reader
	n int
}

func (c *queryCounter) QueryContext(ctx context.Context, q string, args ...any) (*rowSet, error) {
	c.n++
	return c.Reader.QueryContext(ctx, q, args...)
}

func (c *queryCounter) QueryRowContext(ctx context.Context, q string, args ...any) *row {
	c.n++
	return c.Reader.QueryRowContext(ctx, q, args...)
}

// 받는 세션 후보는 카드 프로젝트 · 그 루트 · 카드 세션 cc 로 좁힌다: 같은 기계의 무관한 프로젝트에 받는 곳이 1000개 쌓여도 읽는 행 ·
// 질의 수가 그대로다. 상한을 넘으면 잘린 목록이 아니라 오류다.
func TestDoorbellCandidatesAreNarrowedAndBounded(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()
	for _, p := range []string{"p", "r", "q", "noise"} {
		seed(t, s, p)
	}
	pgExec(t, s, `INSERT INTO project_member(root_project, member_project, path, declared_at) VALUES ('r', 'p', 'apps/p', '2026-01-01T00:00:00.000000Z')`)
	at := "'2026-01-01T00:00:00.000000Z'"
	put := func(id, project, cc string) {
		pgExec(t, s, `INSERT INTO session(id, project, machine_id, worktree, cc_session_id, state, opened_at) VALUES ('`+id+`', '`+project+
			`', 'm1', '/w/`+id+`', '`+cc+`', 'active', `+at+`)`)
		pgExec(t, s, `INSERT INTO session_inbox(session_id, machine_id, socket, mode, seen_at) VALUES ('`+id+`', 'm1', '/s/`+id+`', 'default', `+at+`)`)
	}
	put("s-p", "p", "cc-p")
	put("s-r", "r", "cc-r")
	put("s-q", "q", "cc-card") // 다른 프로젝트지만 카드 세션의 cc(①)
	put("s-q2", "q", "cc-other")
	read := func(ccs []string) ([]string, int, error) {
		var ids []string
		qc := &queryCounter{}
		err := s.ReadTx(ctx, func(q Reader) error {
			qc.Reader = q
			got, e := DoorbellCandidatesIn(ctx, qc, "m1", "p", ccs)
			for _, c := range got {
				ids = append(ids, c.Inbox.SessionID)
			}
			return e
		})
		return ids, qc.n, err
	}
	want := "[s-p s-q s-r]"
	if got, n, err := read([]string{"cc-card"}); err != nil || fmt.Sprint(got) != want || n != 1 {
		t.Fatalf("후보 = %v (질의 %d), %v - %s 를 한 질의로", got, n, err, want)
	}
	pgExec(t, s, `INSERT INTO session(id, project, machine_id, worktree, cc_session_id, state, opened_at)
		SELECT 'n-' || lpad(g::text, 4, '0'), 'noise', 'm1', '/w/n' || g, 'cc-n' || g, 'active', `+at+` FROM generate_series(1, 1000) g`)
	pgExec(t, s, `INSERT INTO session_inbox(session_id, machine_id, socket, mode, seen_at)
		SELECT id, 'm1', '/s/' || id, 'default', `+at+` FROM session WHERE project = 'noise'`)
	if got, n, err := read([]string{"cc-card"}); err != nil || fmt.Sprint(got) != want || n != 1 {
		t.Fatalf("무관한 받는 곳 1000개 뒤 후보 = %d개 (질의 %d), %v - 그대로 %s 여야 한다", len(got), n, err, want)
	}
	// 상한: 카드 프로젝트의 받는 곳이 DoorbellCandidateMax 를 넘으면 빈 · 잘린 사다리가 아니라 오류다.
	pgExec(t, s, `UPDATE session SET project = 'p' WHERE id IN (SELECT id FROM session WHERE project = 'noise' ORDER BY id LIMIT `+
		fmt.Sprint(DoorbellCandidateMax)+`)`)
	var over *DoorbellCandidatesOverflowError
	if got, _, err := read(nil); !errors.As(err, &over) || got != nil {
		t.Fatalf("상한 넘은 후보 = %d개, %v - 오류여야 한다", len(got), err)
	}
	pgExec(t, s, `UPDATE session SET state = 'done' WHERE id = 's-p'`) // 딱 상한이면 선다(r 하나 + p 255)
	pgExec(t, s, `UPDATE session SET state = 'done' WHERE id = (SELECT min(id) FROM session WHERE project = 'p' AND state = 'active')`)
	if got, _, err := read(nil); err != nil || len(got) != DoorbellCandidateMax {
		t.Fatalf("상한 안 후보 = %d개, %v", len(got), err)
	}
}

// 소유자 읽기는 확정 기록이 쌓여도(계정 행이 사라진 앞 기록들) 질의 수가 고정이다 - 기록마다 계정을 묻지 않는다.
func TestOwnerAccountQueriesDoNotGrowWithRecords(t *testing.T) {
	ctx := context.Background()
	owner := func(gone int) (string, int) {
		t.Helper()
		s := newStore(t)
		for i := 0; i <= gone; i++ {
			acc := fmt.Sprintf("gone-%d", i)
			if i == gone {
				acc = "later"
				if _, err := s.db.ExecContext(ctx, `INSERT INTO account(id, login, display_name, role, created_at) VALUES ('later', 'later', 'later', 'admin', '2026-01-01T00:00:00.000000Z')`); err != nil {
					t.Fatal(err)
				}
			}
			if err := s.TryLogEvent(ctx, EventAccountBootstrap, "", "", map[string]any{"account_id": acc, TxOutcomeKey: TxCommitted}); err != nil {
				t.Fatal(err)
			}
		}
		var id string
		qc := &queryCounter{}
		if err := s.ReadTx(ctx, func(q Reader) error {
			qc.Reader = q
			var e error
			id, e = OwnerAccountIn(ctx, qc)
			return e
		}); err != nil {
			t.Fatal(err)
		}
		return id, qc.n
	}
	id1, n1 := owner(1)
	id2, n2 := owner(40)
	if id1 != "later" || id2 != "later" || n1 != n2 || n2 > 3 {
		t.Fatalf("소유자 %q · %q, 질의 %d → %d - 같은 소유자 · 같은 질의 수(≤3)여야 한다", id1, id2, n1, n2)
	}
}
