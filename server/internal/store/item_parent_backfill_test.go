package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
)

// 옛 후속 소급(BackfillParents)의 시험이다. 재료는 배포 전 원장의 꼴 그대로 SQL 로 심는다(마무리 판단과 그 링크, item.finish ·
// item.followup_created 기록, 부모 칸이 빈 항목) - 지금 서버의 finish 로 만들면 부모 결정 기록이 이미 있어 대상 밖이다(점검표: 새 기록
// 전 데이터는 옛 꼴을 직접 넣는다). 판 27 뒤 finish 의 후속이 대상 밖인 것은 진짜 finish 로 service 시험이 잰다.

var bfBase = time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)

// bfAt 은 시험 시계의 n 초다.
func bfAt(n int) time.Time { return bfBase.Add(time.Duration(n) * time.Second) }

// bfEv 는 순수 짝짓기 재료 한 줄이다. outcome 이 비면 결말 표지가 없다.
func bfEv(id int64, kind, project, session, item string, count int, outcome string) backfillEvent {
	p := map[string]any{"item": item}
	if kind == eventItemFinish && count >= 0 {
		p["count"] = count
	}
	if outcome != "" {
		p[TxOutcomeKey] = outcome
	}
	b, _ := json.Marshal(p)
	return backfillEvent{ID: id, Project: project, Session: session, Kind: kind, Payload: string(b)}
}

func fin(id int64, project, session, item string, count int, outcome string) backfillEvent {
	return bfEv(id, eventItemFinish, project, session, item, count, outcome)
}

func fcr(id int64, project, session, item, outcome string) backfillEvent {
	return bfEv(id, eventItemFollowupCreated, project, session, item, 0, outcome)
}

// bfLine 은 짝짓기 결과 한 줄의 비교 꼴이다.
func bfLine(c backfillCandidate) string {
	p := "-"
	if c.Parent != nil {
		p = c.Parent.Project + "/" + c.Parent.Item
	}
	return fmt.Sprintf("%s/%s<-%s d%d %s", c.Child.Project, c.Child.Item, p, c.Depth, c.Code)
}

// 짝짓기 표: 같은 세션의 바로 앞 마무리 · count 검산 · 결말 검산 · 커밋 증거만 · 후보 둘 · 짝 없음 · 못 읽음 · 깊이와 차례(위상).
func TestPairFollowupsTable(t *testing.T) {
	const c, r = TxCommitted, TxRolledBack
	for _, tc := range []struct {
		name string
		evs  []backfillEvent
		want []string
	}{
		{"기본 짝", []backfillEvent{fin(1, "a", "s1", "A", 1, c), fcr(2, "a", "s1", "B", c)},
			[]string{"a/B<-a/A d1 "}},
		{"다른 세션의 마무리가 끼어도 같은 세션의 앞 마무리", []backfillEvent{fin(1, "a", "s1", "A", 1, c), fin(2, "a", "s2", "X", 0, c),
			fcr(3, "a", "s1", "B", c)}, []string{"a/B<-a/A d1 "}},
		{"count 어긋남이면 그 마무리의 짝 전부", []backfillEvent{fin(1, "a", "s1", "A", 3, c), fcr(2, "a", "s1", "B", c),
			fcr(3, "a", "s1", "C", c)}, []string{"a/B<-- d0 pair_mismatch", "a/C<-- d0 pair_mismatch"}},
		{"count 없음", []backfillEvent{fin(1, "a", "s1", "A", -1, c), fcr(2, "a", "s1", "B", c)}, []string{"a/B<-- d0 pair_mismatch"}},
		{"결말 어긋남", []backfillEvent{fin(1, "a", "s1", "A", 1, r), fcr(2, "a", "s1", "B", c)}, []string{"a/B<-- d0 pair_mismatch"}},
		{"롤백된 시도뿐", []backfillEvent{fin(1, "a", "s1", "A", 1, r), fcr(2, "a", "s1", "B", r)}, []string{"a/B<-- d0 uncommitted"}},
		{"결말 표지 없음은 증거가 아니다", []backfillEvent{fin(1, "a", "s1", "A", 1, ""), fcr(2, "a", "s1", "B", "")},
			[]string{"a/B<-- d0 uncommitted"}},
		{"롤백 시도 + 커밋 마무리는 커밋 쪽 하나", []backfillEvent{fin(1, "a", "s1", "R", 1, r), fcr(2, "a", "s1", "B", r),
			fin(3, "a", "s1", "A", 1, c), fcr(4, "a", "s1", "B", c)}, []string{"a/B<-a/A d1 "}},
		{"커밋 증거가 부모 둘", []backfillEvent{fin(1, "a", "s1", "A", 1, c), fcr(2, "a", "s1", "B", c),
			fin(3, "a", "s2", "X", 1, c), fcr(4, "a", "s2", "B", c)}, []string{"a/B<-a/A d1 parent_ambiguous"}},
		{"같은 부모 두 증거는 하나", []backfillEvent{fin(1, "a", "s1", "A", 1, c), fcr(2, "a", "s1", "B", c),
			fin(3, "a", "s1", "A", 1, c), fcr(4, "a", "s1", "B", c)}, []string{"a/B<-a/A d1 "}},
		{"세션 없음 · 앞 마무리 없음", []backfillEvent{fcr(1, "a", "s1", "B", c), fin(2, "a", "", "A", 1, c), fcr(3, "a", "", "C", c)},
			[]string{"a/B<-- d0 pair_missing", "a/C<-- d0 pair_missing"}},
		{"못 읽은 후속 기록은 기록 하나가 한 줄", []backfillEvent{fin(1, "a", "s1", "A", 2, c), fcr(2, "a", "s1", "", c),
			fcr(3, "a", "s1", "", c)}, []string{"a/<-- d0 pair_mismatch", "a/<-- d0 pair_mismatch"}},
		{"프로젝트 넘는 짝", []backfillEvent{fin(1, "a", "s1", "A", 1, c), fcr(2, "b", "s1", "B", c)}, []string{"b/B<-a/A d1 "}},
		{"사슬 깊이 · 입력 순서 무관", []backfillEvent{fcr(6, "a", "s1", "D", c), fin(1, "a", "s1", "A", 1, c), fcr(2, "a", "s1", "B", c),
			fin(3, "a", "s1", "B", 1, c), fcr(4, "a", "s1", "C", c), fin(5, "a", "s1", "C", 1, c)},
			[]string{"a/B<-a/A d1 ", "a/C<-a/B d2 ", "a/D<-a/C d3 "}},
		// 부모의 생성 기록이 자식의 것보다 늦게 흘러간 경우(이론상 가능한 흘리기 순서)에도 부모가 먼저다 - 차례는 id 가 아니라 깊이다.
		{"차례는 깊이(위상) 먼저", []backfillEvent{fin(10, "a", "s1", "A", 1, c), fin(20, "a", "s2", "B", 1, c), fcr(21, "a", "s2", "C", c),
			fcr(30, "a", "s1", "B", c)}, []string{"a/B<-a/A d1 ", "a/C<-a/B d2 "}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := pairFollowups(tc.evs)
			var lines []string
			for _, g := range got {
				lines = append(lines, bfLine(g))
			}
			if fmt.Sprint(lines) != fmt.Sprint(tc.want) {
				t.Fatalf("짝짓기\n  얻음 %q\n  기대 %q", lines, tc.want)
			}
		})
	}
}

// 후보는 첫 커밋 후속 기록의 세션 · id 와 그 짝 마무리 기록의 id 를 지닌다(판단 쪽 증거의 세션 맞대기 · 이동 판정의 「그 기록 뒤」).
func TestPairFollowupsCarriesEvidenceCoordinates(t *testing.T) {
	got := pairFollowups([]backfillEvent{fin(1, "a", "s1", "R", 1, TxRolledBack), fcr(2, "a", "s1", "B", TxRolledBack),
		fin(5, "a", "s2", "A", 1, TxCommitted), fcr(7, "a", "s2", "B", TxCommitted)})
	if len(got) != 1 || got[0].Session != "s2" || got[0].ChildEv != 7 || got[0].ParentEv != 5 {
		t.Fatalf("증거 좌표 %+v", got)
	}
}

// bfLed 는 옛 꼴 원장을 심는 손이다(워크스페이스: 루트 a, 멤버 b · c, 밖 z).
type bfLed struct {
	t *testing.T
	s *Store
}

func newBfLed(t *testing.T) bfLed { return bfLed{t: t, s: parentLedger(t)} }

func (b bfLed) item(project, id string, at int) {
	b.t.Helper()
	pgExec(b.t, b.s, `INSERT INTO item(project, id, title, body, paths, labels, state, created_at) VALUES (?, ?, ?, 'b', '[]', '[]', 'done', ?)`,
		project, id, id, fmtTime(bfAt(at)))
}

func (b bfLed) ev(at int, project, session, kind string, payload map[string]any) {
	b.t.Helper()
	p, _ := json.Marshal(payload)
	pgExec(b.t, b.s, `INSERT INTO event(at, project, session_id, kind, payload) VALUES (?, ?, ?, ?, ?)`, fmtTime(bfAt(at)), project,
		nullStr(session), kind, string(p))
}

// finishEv · createdEv 는 옛 finish 의 예약 이벤트 두 종류다.
func (b bfLed) finishEv(at int, project, session, id string, count int, outcome string) {
	b.t.Helper()
	b.ev(at, project, session, eventItemFinish, map[string]any{"item": id, "mode": "done", "count": count, TxOutcomeKey: outcome})
}

func (b bfLed) createdEv(at int, project, session, id, outcome string) {
	b.t.Helper()
	b.ev(at, project, session, eventItemFollowupCreated, map[string]any{"item": id, "why": "w", TxOutcomeKey: outcome})
}

// moveEv 는 이동 기록이다(이벤트 프로젝트는 대상 - MoveItem 과 같다). 행 · 링크를 옮기는 것은 moveRow 다.
func (b bfLed) moveEv(at int, item, from, to string) {
	b.t.Helper()
	b.ev(at, to, "", eventItemMove, map[string]any{"item": item, "from": from, "to": to, TxOutcomeKey: TxCommitted})
}

// moveRow 는 MoveItem 이 업무 트랜잭션에서 하는 것 가운데 소급이 읽는 둘(항목 행의 프로젝트 · 그 카드를 가리키던 판단 링크의 좌표)을
// SQL 로 한다.
func (b bfLed) moveRow(item, from, to string) {
	b.t.Helper()
	pgExec(b.t, b.s, `UPDATE item SET project = ? WHERE project = ? AND id = ?`, to, from, item)
	pgExec(b.t, b.s, `UPDATE judgment_link SET target_project = ? WHERE target_kind = 'item' AND target_id = ?
		AND COALESCE(target_project, (SELECT j.project FROM judgment j WHERE j.id = judgment_link.judgment_id)) = ?`, to, item, from)
}

// judgment 는 handoff 판단(마무리 판단)과 item 링크다(다른 프로젝트 링크는 target_project 를 채운다 - finish 와 같다).
func (b bfLed) judgment(id, project, session string, at int, links ...model.ItemRef) {
	b.t.Helper()
	pgExec(b.t, b.s, `INSERT INTO session(id, project, machine_id, worktree, cc_session_id, state, opened_at) VALUES (?, 'a', 'm1', ?, ?, 'active', ?)
		ON CONFLICT (id) DO NOTHING`, session, "/w/"+session, session, fmtTime(bfBase))
	pgExec(b.t, b.s, `INSERT INTO judgment(id, project, session_id, at, kind, title, body) VALUES (?, ?, ?, ?, 'handoff', 't', 'b')`,
		id, project, session, fmtTime(bfAt(at)))
	for _, l := range links {
		var tp any
		if l.Project != project {
			tp = l.Project
		}
		pgExec(b.t, b.s, `INSERT INTO judgment_link(judgment_id, target_kind, target_id, target_project) VALUES (?, 'item', ?, ?)`, id, l.Item, tp)
	}
}

// oldFinish 는 판 27 전 finish 한 번의 행 · 기록이다: 후속 카드를 at 에 만들고, 같은 at 의 마무리 판단이 마무리 카드와 후속을 링크하며,
// 예약 이벤트(마무리 기록 → 후속 기록들)가 at+1 부터 흘러간다.
func (b bfLed) oldFinish(at int, session string, finished model.ItemRef, kids ...model.ItemRef) {
	b.t.Helper()
	for _, k := range kids {
		b.item(k.Project, k.Item, at)
	}
	b.judgment("j-"+session+"-"+finished.Item, finished.Project, session, at, append([]model.ItemRef{finished}, kids...)...)
	b.finishEv(at+1, finished.Project, session, finished.Item, len(kids), TxCommitted)
	for i, k := range kids {
		b.createdEv(at+2+i, k.Project, session, k.Item, TxCommitted)
	}
}

func ir(p, i string) model.ItemRef { return model.ItemRef{Project: p, Item: i} }

// bfLedger 는 옛 꼴의 마무리 열 번을 심은 원장이다(괄호는 기대 결말).
//
//	A → B(채움) · H → I(선행 H - child_after_parent) · J → K(사람이 이미 부모 A - 기록이 있어 그대로) · L → M(행 없음 - item_missing)
//	B → C · b/D(멤버, 둘 다 A 로 펴짐) · C → E(A 로 펴짐) · F → z/G(밖 - parent_outside_workspace)
//	N → P(그 좌표의 카드는 판단 뒤에 다시 만들어졌다 - evidence_missing) · Q 의 롤백된 마무리 → R(uncommitted)
//	O → T(O 는 그 마무리 뒤에 같은 좌표에 새로 만든 카드 - card_changed)
func bfLedger(t *testing.T) *Store {
	t.Helper()
	b := newBfLed(t)
	for _, id := range []string{"A", "H", "J", "L", "F", "N", "Q"} {
		b.item("a", id, 0)
	}
	b.item("a", "O", 995)
	b.oldFinish(10, "s1", ir("a", "A"), ir("a", "B"))
	b.oldFinish(12, "s2", ir("a", "H"), ir("a", "I"))
	pgExec(t, b.s, `INSERT INTO item_after(project, item_id, dep_item) VALUES ('a', 'I', 'H')`)
	b.oldFinish(14, "s3", ir("a", "J"), ir("a", "K"))
	b.judgment("j-s4-L", "a", "s4", 16, ir("a", "L"), ir("a", "M")) // M 의 행은 없다
	b.finishEv(17, "a", "s4", "L", 1, TxCommitted)
	b.createdEv(18, "a", "s4", "M", TxCommitted)
	b.oldFinish(30, "s1", ir("a", "B"), ir("a", "C"), ir("b", "D"))
	b.oldFinish(50, "s5", ir("a", "C"), ir("a", "E"))
	b.oldFinish(60, "s6", ir("a", "F"), ir("z", "G"))
	b.item("a", "P", 999)
	b.judgment("j-s7-N", "a", "s7", 70, ir("a", "N"), ir("a", "P"))
	b.finishEv(71, "a", "s7", "N", 1, TxCommitted)
	b.createdEv(72, "a", "s7", "P", TxCommitted)
	b.item("a", "R", 80)
	b.finishEv(81, "a", "s8", "Q", 1, TxRolledBack)
	b.createdEv(82, "a", "s8", "R", TxRolledBack)
	b.oldFinish(90, "s9", ir("a", "O"), ir("a", "T"))
	mustParent(t, b.s, iref("a", "K"), iref("a", "A")) // 이미 부모가 있다(사람이 붙였다 - 기록이 남는다) - 대상 밖
	return b.s
}

// bfCells 는 부모 칸 전부와 이벤트 수다(원장 변화 0 단정).
func bfCells(t *testing.T, s *Store) string {
	t.Helper()
	rows, err := s.db.Query(`SELECT project || '/' || id || '=' || COALESCE(parent_project, '~') || '/' || COALESCE(parent_id, '~')
		FROM item ORDER BY project, id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var l string
		if err := rows.Scan(&l); err != nil {
			t.Fatal(err)
		}
		out = append(out, l)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return fmt.Sprintf("%q events=%d", out, pgCount(t, s, `SELECT count(*) FROM event`))
}

func entryLines(es []BackfillEntry) []string {
	out := []string{}
	for _, e := range es {
		p, f := "-", ""
		if e.Parent != nil {
			p = e.Parent.Project + "/" + e.Parent.Item
		}
		if e.FlattenedFrom != nil {
			f = " from " + e.FlattenedFrom.Project + "/" + e.FlattenedFrom.Item
		}
		out = append(out, fmt.Sprintf("%s/%s<-%s%s d%d %s", e.Child.Project, e.Child.Item, p, f, e.Depth, e.Code))
	}
	return out
}

func wantLines(t *testing.T, what string, got []BackfillEntry, want ...string) {
	t.Helper()
	if fmt.Sprint(entryLines(got)) != fmt.Sprint(want) {
		t.Fatalf("%s\n  얻음 %q\n  기대 %q", what, entryLines(got), want)
	}
}

// wantReasons 는 목록의 사유마다 그 낱말이 드는지 잰다(같은 코드의 다른 갈래를 가른다).
func wantReasons(t *testing.T, what string, got []BackfillEntry, words ...string) {
	t.Helper()
	if len(got) != len(words) {
		t.Fatalf("%s: %d 건, 기대 %d", what, len(got), len(words))
	}
	for i, w := range words {
		if !strings.Contains(got[i].Reason, w) {
			t.Fatalf("%s[%d] 의 사유에 %q 가 없다: %s", what, i, w, got[i].Reason)
		}
	}
}

func backfill(s *Store, opt BackfillOptions) (BackfillReport, error) {
	return s.BackfillParents(context.Background(), opt)
}

// 소급: 마른 실행은 원장 변화 0 이고 지문이 본 실행과 같다. 기대 지문이 없거나 다르면 쓰기 0. 본 실행은 깊이 순으로 써서 사슬을 뿌리로
// 펴고(깊이 2 0), 부모 기록이 있는 카드는 그대로 두며, 판정 거절 · 짝 · 증거 · 좌표는 코드와 함께 비운다. 다시 돌리면 쓰기 0.
func TestBackfillParentsFillsFlattensAndRerunsToZero(t *testing.T) {
	s := bfLedger(t)
	before := bfCells(t, s)
	dry, err := backfill(s, BackfillOptions{DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	if got := bfCells(t, s); got != before {
		t.Fatalf("마른 실행이 원장을 바꿨다\n  전 %s\n  뒤 %s", before, got)
	}
	if dry.Committed || dry.Total() != 11 || !ValidBackfillFingerprint(dry.Fingerprint) || !ValidBackfillFingerprint(dry.Ledger) {
		t.Fatalf("마른 실행 보고 %+v", dry)
	}
	wantLines(t, "채움", dry.Filled, "a/B<-a/A d1 ", "a/C<-a/A from a/B d2 ", "b/D<-a/A from a/B d2 ", "a/E<-a/A from a/C d3 ")
	wantLines(t, "그대로", dry.Kept, "a/K<-a/A d1 has_parent_history")
	wantLines(t, "비움", dry.Emptied, "a/R<-- d0 uncommitted", "a/I<-a/H d1 child_after_parent", "a/M<-a/L d1 item_missing",
		"z/G<-a/F d1 parent_outside_workspace", "a/P<-a/N d1 evidence_missing", "a/T<-a/O d1 card_changed")
	if r := dry.Emptied[len(dry.Emptied)-1].Reason; !strings.Contains(r, "부모 좌표의 카드") {
		t.Fatalf("card_changed 의 사유가 부모 좌표를 대지 않는다: %s", r)
	}

	for _, opt := range []BackfillOptions{{}, {Expect: "0000000000000000"}} {
		rep, err := backfill(s, opt)
		var mismatch *BackfillExpectError
		switch {
		case opt.Expect == "" && !errors.Is(err, ErrBackfillNoExpect):
			t.Fatalf("기대 지문 없는 본 실행: %v", err)
		case opt.Expect != "" && (!errors.As(err, &mismatch) || mismatch.Got != dry.Fingerprint || rep.Committed):
			t.Fatalf("다른 지문의 본 실행: %v %+v", err, rep)
		}
		if got := bfCells(t, s); got != before {
			t.Fatalf("거절한 본 실행(%+v)이 원장을 바꿨다", opt)
		}
	}

	rep, err := backfill(s, BackfillOptions{Expect: dry.Fingerprint})
	if err != nil || !rep.Committed || rep.Fingerprint != dry.Fingerprint {
		t.Fatalf("본 실행: %v %+v", err, rep)
	}
	if n := pgCount(t, s, `SELECT count(*) FROM event WHERE kind = 'item.parent' AND payload::json->>'via' = ? AND payload::json->>'before' IS NULL`,
		ViaBackfill); n != 4 {
		t.Fatalf("via backfill 기록 %d, 기대 4(채움 수)", n)
	}
	for _, c := range []struct {
		ref model.ItemRef
		pp  any
	}{{ir("a", "B"), nil}, {ir("a", "C"), nil}, {ir("a", "E"), nil}, {ir("b", "D"), "a"}} {
		var pp, pid *string
		if err := s.db.QueryRow(`SELECT parent_project, parent_id FROM item WHERE project = ? AND id = ?`, c.ref.Project, c.ref.Item).
			Scan(&pp, &pid); err != nil {
			t.Fatal(err)
		}
		if pid == nil || *pid != "A" || (c.pp == nil) != (pp == nil) || (pp != nil && *pp != c.pp) {
			t.Fatalf("%v 의 부모 칸 %v/%v", c.ref, pp, pid)
		}
	}
	noFaults(t, s)

	again, err := backfill(s, BackfillOptions{DryRun: true})
	if err != nil || len(again.Filled) != 0 || len(again.Kept) != 5 || again.Total() != dry.Total() {
		t.Fatalf("다시 마른 실행: %v 채움 %d 그대로 %d 합 %d", err, len(again.Filled), len(again.Kept), again.Total())
	}
	for _, e := range again.Kept {
		if e.Code != BackfillHasParentHistory || !model.SameRef(e.Parent, iref("a", "A")) {
			t.Fatalf("다시 잰 그대로 %+v", e)
		}
	}
	after := bfCells(t, s)
	if rep, err := backfill(s, BackfillOptions{Expect: again.Fingerprint}); err != nil || !rep.Committed || len(rep.Filled) != 0 {
		t.Fatalf("다시 본 실행: %v %+v", err, rep)
	}
	if got := bfCells(t, s); got != after {
		t.Fatalf("다시 돌린 소급이 원장을 바꿨다")
	}
}

// 소급 뒤 사람이 부모를 뗀 카드(--none)는 부모 기록이 있어 대상 밖이다 - 다시 돌려도 되살리지 않는다(쓰기 0).
func TestBackfillParentsNeverRevivesAHumanDetach(t *testing.T) {
	s := bfLedger(t)
	dry, err := backfill(s, BackfillOptions{DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := backfill(s, BackfillOptions{Expect: dry.Fingerprint}); err != nil {
		t.Fatal(err)
	}
	mustParent(t, s, iref("a", "C"), nil)
	before := bfCells(t, s)
	again, err := backfill(s, BackfillOptions{DryRun: true})
	if err != nil || len(again.Filled) != 0 {
		t.Fatalf("사람이 뗀 뒤 마른 실행: %v %+v", err, again)
	}
	var detached []BackfillEntry
	for _, e := range again.Kept {
		if e.Child == ir("a", "C") {
			detached = append(detached, e)
		}
	}
	wantLines(t, "사람이 뗀 카드", detached, "a/C<-- d2 has_parent_history")
	if rep, err := backfill(s, BackfillOptions{Expect: again.Fingerprint}); err != nil || !rep.Committed {
		t.Fatalf("다시 본 실행: %v %+v", err, rep)
	}
	if got := bfCells(t, s); got != before {
		t.Fatalf("사람이 뗀 부모를 소급이 되살렸다\n  전 %s\n  뒤 %s", before, got)
	}
}

// 마른 실행 뒤 원장이 바뀌면(사람이 후보 하나에 부모를 붙였다 뗐다 - 칸은 처음과 같다) 그 기록으로 그 카드가 대상 밖이 되어 지문이
// 달라진다. 본 실행은 되감는다 - 쓰기 0, 지금 목록을 낸다.
func TestBackfillParentsRefusesWhenLedgerMovedSinceDryRun(t *testing.T) {
	s := bfLedger(t)
	dry, err := backfill(s, BackfillOptions{DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	mustParent(t, s, iref("a", "E"), iref("a", "A"))
	mustParent(t, s, iref("a", "E"), nil)
	before := bfCells(t, s)
	rep, err := backfill(s, BackfillOptions{Expect: dry.Fingerprint})
	var mismatch *BackfillExpectError
	if !errors.As(err, &mismatch) || mismatch.Got == dry.Fingerprint || rep.Committed {
		t.Fatalf("바뀐 원장의 본 실행: %v %+v", err, rep)
	}
	wantLines(t, "지금 원장의 그대로", rep.Kept, "a/K<-a/A d1 has_parent_history", "a/E<-- d3 has_parent_history")
	if got := bfCells(t, s); got != before {
		t.Fatalf("지문 거절이 원장을 바꿨다")
	}
}

// 증거 둘이 같은 마무리를 댈 때만 쓴다. 예약 이벤트만으로는 짝이 서는 꼴(같은 세션 두 마무리에서 앞 마무리의 후속 기록과 뒤 마무리의
// 마무리 기록을 잃었다 - 남은 count 가 맞는다)을 판단 쪽 증거가 가른다.
func TestBackfillParentsWritesOnlyWhenBothEvidencesAgree(t *testing.T) {
	b := newBfLed(t)
	for _, id := range []string{"A", "B", "D", "E2", "G2", "G3", "H2", "K2"} {
		b.item("a", id, 0)
	}
	// (1) 같은 세션 s1 의 A → CA, B → CB. CA 의 후속 기록과 B 의 마무리 기록이 없다: 이벤트로는 CB 가 A 의 후속(count 1 = 짝 1)이다.
	b.item("a", "CA", 10)
	b.judgment("j-s1-A", "a", "s1", 10, ir("a", "A"), ir("a", "CA"))
	b.finishEv(11, "a", "s1", "A", 1, TxCommitted)
	b.item("a", "CB", 20)
	b.judgment("j-s1-B", "a", "s1", 20, ir("a", "B"), ir("a", "CB"))
	b.createdEv(22, "a", "s1", "CB", TxCommitted)
	// (2) 판단이 없다(예약 이벤트뿐).
	b.item("a", "DK", 30)
	b.finishEv(31, "a", "s2", "D", 1, TxCommitted)
	b.createdEv(32, "a", "s2", "DK", TxCommitted)
	// (3) 판단의 세션이 후속 기록의 세션과 다르다.
	b.item("a", "EK", 40)
	b.judgment("j-s9-E2", "a", "s9", 40, ir("a", "E2"), ir("a", "EK"))
	b.finishEv(41, "a", "s3", "E2", 1, TxCommitted)
	b.createdEv(42, "a", "s3", "EK", TxCommitted)
	// (4) 판단이 마무리 카드 후보를 둘 댄다(G2 · G3 - 둘 다 그 시각에 만든 카드가 아니다).
	b.item("a", "GK", 50)
	b.judgment("j-s4-G2", "a", "s4", 50, ir("a", "G2"), ir("a", "G3"), ir("a", "GK"))
	b.finishEv(51, "a", "s4", "G2", 1, TxCommitted)
	b.createdEv(52, "a", "s4", "GK", TxCommitted)
	// (5) 그 카드를 만든 시각의 판단이 둘이다.
	b.item("a", "HK", 60)
	b.judgment("j-s5-H2", "a", "s5", 60, ir("a", "H2"), ir("a", "HK"))
	b.judgment("j-s5-H2b", "a", "s5", 60, ir("a", "H2"), ir("a", "HK"))
	b.finishEv(61, "a", "s5", "H2", 1, TxCommitted)
	b.createdEv(62, "a", "s5", "HK", TxCommitted)
	// (6) 둘이 같은 마무리를 댄다 - 쓴다.
	b.oldFinish(70, "s6", ir("a", "K2"), ir("a", "KK"))

	dry, err := backfill(b.s, BackfillOptions{DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	wantLines(t, "채움", dry.Filled, "a/KK<-a/K2 d1 ")
	wantLines(t, "비움", dry.Emptied, "a/CB<-a/A d1 evidence_mismatch", "a/DK<-a/D d1 evidence_missing", "a/EK<-a/E2 d1 evidence_mismatch",
		"a/GK<-a/G2 d1 evidence_mismatch", "a/HK<-a/H2 d1 evidence_mismatch")
	wantReasons(t, "비움", dry.Emptied, "마무리 카드는 a/B", "마무리 판단(", "세션", "후보", "판단이 2 개")
}

// 그 기록 뒤 자식 좌표나 부모 좌표에 이동이 들어오거나 나갔으면 비운다(moved_identity) - 옮겨 온 카드는 created_at 을 지니고 와 만든
// 시각으로는 못 가른다. 흘림 순서가 갈린 기록(id 는 앞, 시각은 마무리 판단 뒤)도 잡고, 마무리 전에 옮겨 온 마무리 카드는 쓴다.
func TestBackfillParentsEmptiesWhenAMoveTouchedEitherCoordinate(t *testing.T) {
	b := newBfLed(t)
	for _, id := range []string{"A", "P2", "A2", "A3"} {
		b.item("a", id, 0)
	}
	b.item("b", "A4", 0)
	// (1) 자식 좌표 교체: a/X 를 c 로 옮기고, 더 오래된 b/X 를 그 자리로 옮겨 왔다.
	b.oldFinish(10, "s1", ir("a", "A"), ir("a", "X"))
	b.moveRow("X", "a", "c")
	b.moveEv(100, "X", "a", "c")
	b.item("b", "X", 5)
	b.moveRow("X", "b", "a")
	b.moveEv(101, "X", "b", "a")
	// (2) 부모 좌표 교체: 마무리 카드 a/P2 를 c 로 옮기고, b/P2 를 그 자리로 옮겨 왔다.
	b.oldFinish(20, "s2", ir("a", "P2"), ir("a", "Y"))
	b.moveRow("P2", "a", "c")
	b.moveEv(102, "P2", "a", "c")
	b.item("b", "P2", 1)
	b.moveRow("P2", "b", "a")
	b.moveEv(103, "P2", "b", "a")
	// (3) a/Z 를 옮겼다 되돌린 기록이 후속 기록보다 먼저 흘러갔다(id 는 후속 기록 앞, 시각은 마무리 판단 뒤).
	b.item("a", "Z", 30)
	b.judgment("j-s3-A2", "a", "s3", 30, ir("a", "A2"), ir("a", "Z"))
	b.finishEv(31, "a", "s3", "A2", 1, TxCommitted)
	b.moveEv(32, "Z", "a", "c")
	b.moveEv(33, "Z", "c", "a")
	b.createdEv(34, "a", "s3", "Z", TxCommitted)
	// (4) 마무리 카드 a/A3 를 옮겼다 되돌린 기록이 마무리 기록보다 먼저 흘러갔다.
	b.item("a", "W", 40)
	b.judgment("j-s4-A3", "a", "s4", 40, ir("a", "A3"), ir("a", "W"))
	b.moveEv(41, "A3", "a", "c")
	b.moveEv(42, "A3", "c", "a")
	b.finishEv(43, "a", "s4", "A3", 1, TxCommitted)
	b.createdEv(44, "a", "s4", "W", TxCommitted)
	// (5) 마무리 전에 옮겨 온 마무리 카드(기록도 시각도 마무리 앞) - 그 카드가 마무리한 카드다.
	b.moveRow("A4", "b", "a")
	b.moveEv(45, "A4", "b", "a")
	b.oldFinish(50, "s5", ir("a", "A4"), ir("a", "V"))
	// (6)~(9) 한 방향만: 나가기만 해도(그 좌표가 비었다), 들어오기만 해도(마무리가 만든 · 마무리한 카드는 지워졌고 더 오래된 카드가 그
	// 자리로 왔다) 비운다 - 입출 둘 중 하나만 보는 판정은 남의 카드에 쓰거나 다른 코드로 샌다.
	b.oldFinish(60, "s6", ir("a", "A"), ir("a", "XO"))
	b.moveRow("XO", "a", "c")
	b.moveEv(104, "XO", "a", "c")
	b.judgment("j-s7-A", "a", "s7", 70, ir("a", "A"), ir("a", "XI"))
	b.finishEv(71, "a", "s7", "A", 1, TxCommitted)
	b.createdEv(72, "a", "s7", "XI", TxCommitted)
	b.item("b", "XI", 5)
	b.moveRow("XI", "b", "a")
	b.moveEv(105, "XI", "b", "a")
	b.item("a", "P8", 0)
	b.oldFinish(80, "s8", ir("a", "P8"), ir("a", "Y8"))
	b.moveRow("P8", "a", "c")
	b.moveEv(106, "P8", "a", "c")
	b.item("b", "P9", 1)
	b.oldFinish(90, "s9", ir("a", "P9"), ir("a", "Y9"))
	b.moveRow("P9", "b", "a")
	b.moveEv(107, "P9", "b", "a")

	dry, err := backfill(b.s, BackfillOptions{DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	wantLines(t, "채움", dry.Filled, "a/V<-a/A4 d1 ")
	wantLines(t, "비움", dry.Emptied, "a/X<-a/A d1 moved_identity", "a/Y<-a/P2 d1 moved_identity", "a/Z<-a/A2 d1 moved_identity",
		"a/W<-a/A3 d1 moved_identity", "a/XO<-a/A d1 moved_identity", "a/XI<-a/A d1 moved_identity", "a/Y8<-a/P8 d1 moved_identity",
		"a/Y9<-a/P9 d1 moved_identity")
	wantReasons(t, "비움", dry.Emptied, "자식 좌표 a/X", "부모 좌표 a/P2", "자식 좌표 a/Z", "부모 좌표 a/A3", "(a → c)", "(b → a)",
		"부모 좌표 a/P8", "부모 좌표 a/P9")
}

// 되돌리기: 마지막 부모 기록이 소급이고 지금 부모가 그 after 일 때만 뗀다(via backfill_restore). 소급 뒤 사람이 바꾼 항목은 건너뛰고,
// 소급하지 않은 항목(K)은 대상이 아니다. 다시 돌리면 이미 되돌린 것으로 그대로 - 쓰기 0.
func TestBackfillParentsRestoreDetachesOnlyUntouchedBackfills(t *testing.T) {
	s := bfLedger(t)
	dry, err := backfill(s, BackfillOptions{DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := backfill(s, BackfillOptions{Expect: dry.Fingerprint}); err != nil {
		t.Fatal(err)
	}
	if _, err := setParent(s, ParentWrite{Child: ir("a", "C")}); err != nil { // 사람이 C 를 뗐다
		t.Fatal(err)
	}
	rd, err := backfill(s, BackfillOptions{Restore: true, DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	wantLines(t, "뗌", rd.Filled, "a/B<-a/A d0 ", "b/D<-a/A d0 ", "a/E<-a/A d0 ")
	wantLines(t, "건너뜀", rd.Emptied, "a/C<-a/A d0 restore_skipped")
	if len(rd.Kept) != 0 || rd.Fingerprint == dry.Fingerprint {
		t.Fatalf("되돌리기 마른 실행 %+v", rd)
	}
	if _, err := backfill(s, BackfillOptions{Restore: true, Expect: dry.Fingerprint}); err == nil {
		t.Fatal("소급 지문으로 되돌리기가 돌았다(모드가 지문에 안 든다)")
	}
	rr, err := backfill(s, BackfillOptions{Restore: true, Expect: rd.Fingerprint})
	if err != nil || !rr.Committed {
		t.Fatalf("되돌리기: %v %+v", err, rr)
	}
	if n := pgCount(t, s, `SELECT count(*) FROM item WHERE parent_id IS NOT NULL`); n != 1 { // K(사람이 붙인 것)만 남는다
		t.Fatalf("되돌린 뒤 부모 있는 항목 %d, 기대 1", n)
	}
	if n := pgCount(t, s, `SELECT count(*) FROM event WHERE kind = 'item.parent' AND payload::json->>'via' = ?`, ViaBackfillRestore); n != 3 {
		t.Fatalf("via backfill_restore 기록 %d, 기대 3", n)
	}
	again, err := backfill(s, BackfillOptions{Restore: true, DryRun: true})
	if err != nil || len(again.Filled) != 0 || len(again.Kept) != 3 || len(again.Emptied) != 1 {
		t.Fatalf("다시 되돌리기: %v %+v", err, again)
	}
	before := bfCells(t, s)
	if _, err := backfill(s, BackfillOptions{Restore: true, Expect: again.Fingerprint}); err != nil {
		t.Fatal(err)
	}
	if got := bfCells(t, s); got != before {
		t.Fatalf("다시 돌린 되돌리기가 원장을 바꿨다")
	}
	// 되돌린 카드는 기록이 남아 소급의 대상 밖이다 - 다시 채우지 않는다(붙이려면 fd parent).
	if re, err := backfill(s, BackfillOptions{DryRun: true}); err != nil || len(re.Filled) != 0 {
		t.Fatalf("되돌린 뒤 소급 마른 실행: %v %+v", err, re)
	}
}

// 되돌리기는 두 조건을 다 본다: 마지막 부모 기록이 소급인가(사람이 뗐다가 같은 부모로 다시 붙인 C - 지금 부모는 소급 부모와 같지만 사람의
// 쓰기다), 지금 부모가 그 소급 부모인가(기록 없이 칸이 바뀐 E). 어느 하나라도 아니면 건너뛴다(restore_skipped, 쓰기 0).
func TestBackfillParentsRestoreNeedsTheLastRecordAndTheCurrentParent(t *testing.T) {
	s := bfLedger(t)
	dry, err := backfill(s, BackfillOptions{DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := backfill(s, BackfillOptions{Expect: dry.Fingerprint}); err != nil {
		t.Fatal(err)
	}
	c := iref("a", "C")
	mustParent(t, s, c, nil)
	mustParent(t, s, c, iref("a", "A"))
	pgExec(t, s, `UPDATE item SET parent_id = 'H' WHERE project = 'a' AND id = 'E'`)
	bfLed{t: t, s: s}.ev(950, "b", "", EventItemParent, map[string]any{"item": "D"}) // 소급 뒤 via · after 를 못 읽는 기록
	rd, err := backfill(s, BackfillOptions{Restore: true, DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	wantLines(t, "뗌", rd.Filled, "a/B<-a/A d0 ")
	wantLines(t, "건너뜀", rd.Emptied, "a/C<-a/A d0 restore_skipped", "b/D<-a/A d0 restore_skipped", "a/E<-a/A d0 restore_skipped")
	wantReasons(t, "건너뜀", rd.Emptied, "마지막 item.parent via cli", "마지막 item.parent (못 읽음)", "지금 부모")
}

// 되돌리기는 소급 기록 뒤 그 좌표에 이동이 들어오거나 나갔으면 건너뛴다: 소급한 a/E 를 c 로 옮기고, 사람이 이미 A 밑에 둔 b/E 를 a/E
// 자리로 옮겨 왔다 - 그 좌표의 마지막 부모 기록은 소급이고 지금 부모도 A 지만, 지금 카드는 소급한 카드가 아니다(남의 부모를 떼지 않는다).
func TestBackfillParentsRestoreSkipsACoordinateAMoveTouched(t *testing.T) {
	s := bfLedger(t)
	b := bfLed{t: t, s: s}
	dry, err := backfill(s, BackfillOptions{DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := backfill(s, BackfillOptions{Expect: dry.Fingerprint}); err != nil {
		t.Fatal(err)
	}
	b.moveRow("E", "a", "c")
	pgExec(t, s, `UPDATE item SET parent_project = 'a' WHERE project = 'c' AND id = 'E'`) // 옮긴 카드의 부모 칸은 새 자리의 표기로
	b.moveEv(900, "E", "a", "c")
	b.item("b", "E", 5)
	mustParent(t, s, iref("b", "E"), iref("a", "A"))
	b.moveRow("E", "b", "a")
	pgExec(t, s, `UPDATE item SET parent_project = NULL WHERE project = 'a' AND id = 'E'`)
	b.moveEv(901, "E", "b", "a")
	rd, err := backfill(s, BackfillOptions{Restore: true, DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	wantLines(t, "뗌", rd.Filled, "a/B<-a/A d0 ", "a/C<-a/A d0 ", "b/D<-a/A d0 ")
	wantLines(t, "건너뜀", rd.Emptied, "a/E<-a/A d0 restore_skipped")
	wantReasons(t, "건너뜀", rd.Emptied, "이동 기록")
}

// 소급 · 되돌리기는 항목 좌표를 못 읽는 부모 기록이 있으면 아무것도 안 하고 선다 - 그 기록이 어느 카드의 것인지 몰라 「기록 없음」을 말할
// 수 없다. 이동 기록도 같다.
func TestBackfillParentsRefusesUnreadableRecords(t *testing.T) {
	for _, bad := range []struct{ kind, payload string }{
		{EventItemParent, `{"via":"cli"}`},
		{EventItemFollowupParentSkipped, `{"code":"x"}`},
		{eventItemMove, `{"item":"X","from":"a"}`},
	} {
		s := bfLedger(t)
		pgExec(t, s, `INSERT INTO event(at, project, session_id, kind, payload) VALUES (?, 'a', NULL, ?, ?)`, fmtTime(bfAt(900)), bad.kind,
			bad.payload)
		before := bfCells(t, s)
		for _, opt := range []BackfillOptions{{DryRun: true}, {Restore: true, DryRun: true}, {Expect: "0123456789abcdef"},
			{Restore: true, Expect: "0123456789abcdef"}} {
			var unknown *BackfillCommitUnknownError
			_, err := backfill(s, opt)
			if err == nil {
				t.Fatalf("못 읽는 %s 기록을 두고 서지 않았다(%+v)", bad.kind, opt)
			}
			if errors.As(err, &unknown) { // 커밋 전의 실패는 결과 모름이 아니다 - 커밋하지 않았다
				t.Fatalf("못 읽는 %s 기록의 거절을 커밋 결과 미확인으로 접었다(%+v): %v", bad.kind, opt, err)
			}
		}
		if got := bfCells(t, s); got != before {
			t.Fatalf("거절이 원장을 바꿨다")
		}
	}
}

// 소급의 비움 · 그대로 코드는 판정 표의 코드이거나 소급의 짝 · 증거 · 좌표 코드다.
func TestBackfillEmptiedCodesAreKnown(t *testing.T) {
	s := bfLedger(t)
	dry, err := backfill(s, BackfillOptions{DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	own := map[string]bool{BackfillPairMissing: true, BackfillPairMismatch: true, BackfillParentAmbiguous: true, BackfillUncommitted: true,
		BackfillEvidenceMissing: true, BackfillEvidenceMismatch: true, BackfillMovedIdentity: true, BackfillCardChanged: true,
		BackfillHasParentHistory: true}
	for _, e := range append(dry.Emptied, dry.Kept...) {
		if !own[e.Code] && !judge.IsParentCode(e.Code) {
			t.Fatalf("모르는 코드 %q", e.Code)
		}
	}
}

// 지문은 원장에 묶인다: 같은 내용의 원장 둘(같은 클러스터 · 다른 데이터베이스)은 정체가 달라 지문이 다르고, 한쪽의 지문으로 다른 쪽에
// 본 실행을 돌리면 되감는다(사본에서 받은 지문을 운영에 대는 꼴).
func TestBackfillFingerprintIsBoundToTheLedger(t *testing.T) {
	copyOf, live := bfLedger(t), bfLedger(t)
	d1, err := backfill(copyOf, BackfillOptions{DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	d2, err := backfill(live, BackfillOptions{DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	if d1.Ledger == d2.Ledger || d1.Fingerprint == d2.Fingerprint || fmt.Sprint(entryLines(d1.Filled)) != fmt.Sprint(entryLines(d2.Filled)) {
		t.Fatalf("원장 둘의 정체 %s · %s, 지문 %s · %s", d1.Ledger, d2.Ledger, d1.Fingerprint, d2.Fingerprint)
	}
	before := bfCells(t, live)
	rep, err := backfill(live, BackfillOptions{Expect: d1.Fingerprint})
	var mismatch *BackfillExpectError
	if !errors.As(err, &mismatch) || rep.Committed || mismatch.Got != d2.Fingerprint {
		t.Fatalf("다른 원장의 지문으로 본 실행: %v %+v", err, rep)
	}
	if got := bfCells(t, live); got != before {
		t.Fatalf("다른 원장의 지문이 원장을 바꿨다")
	}
}

// 지문은 원장 정체 · 모드(= 쓰는 기록의 via) · 갈래 · 자식 · 최종 부모 · 펴진 부모 · 코드의 어느 칸이 바뀌어도 달라지고(칸 경계도 -
// 「a」+「B/C」 와 「a/B」+「C」, 같은 자식이 P 를 거쳐 R · Q 를 거쳐 R 로 펴진 두 계획), 깊이 · 사유는 안 든다.
func TestBackfillFingerprintCoversEveryWrittenCell(t *testing.T) {
	base := func() BackfillReport {
		return BackfillReport{
			Ledger:  "0123456789abcdef",
			Filled:  []BackfillEntry{{Child: ir("a", "B"), Parent: iref("a", "R"), FlattenedFrom: iref("a", "P"), Depth: 2}},
			Kept:    []BackfillEntry{{Child: ir("a", "K"), Parent: iref("a", "A"), Depth: 1, Code: BackfillHasParentHistory}},
			Emptied: []BackfillEntry{{Child: ir("a", "M"), Parent: iref("a", "L"), Code: "item_missing", Reason: "r"}},
		}
	}
	fp := base().fingerprint()
	if !ValidBackfillFingerprint(fp) {
		t.Fatalf("지문 꼴 %q", fp)
	}
	differ := map[string]func(r *BackfillReport){
		"원장":      func(r *BackfillReport) { r.Ledger = "fedcba9876543210" },
		"모드":      func(r *BackfillReport) { r.Restore = true },
		"갈래":      func(r *BackfillReport) { r.Kept, r.Filled = append(r.Kept, r.Filled...), nil },
		"자식 프로젝트": func(r *BackfillReport) { r.Filled[0].Child.Project = "b" },
		"자식 id":   func(r *BackfillReport) { r.Filled[0].Child.Item = "B2" },
		"부모 프로젝트": func(r *BackfillReport) { r.Filled[0].Parent = iref("b", "R") },
		"부모 id":   func(r *BackfillReport) { r.Filled[0].Parent = iref("a", "R2") },
		"펴진 부모":   func(r *BackfillReport) { r.Filled[0].FlattenedFrom = iref("a", "Q") },
		"펴짐 없음":   func(r *BackfillReport) { r.Filled[0].FlattenedFrom = nil },
		"부모 없음":   func(r *BackfillReport) { r.Emptied[0].Parent = nil },
		"코드":      func(r *BackfillReport) { r.Emptied[0].Code = "pair_missing" },
		"차례":      func(r *BackfillReport) { r.Emptied = append(r.Emptied, BackfillEntry{Child: ir("a", "N"), Code: "x"}) },
	}
	for name, mut := range differ {
		r := base()
		mut(&r)
		if r.fingerprint() == fp {
			t.Errorf("%s 이 바뀌었는데 지문이 같다", name)
		}
	}
	// 칸 경계: 「a」+「B/C」 와 「a/B」+「C」 는 이어 붙이면 같은 글이다.
	left, right := base(), base()
	left.Filled[0].Child, right.Filled[0].Child = ir("a", "B/C"), ir("a/B", "C")
	if left.fingerprint() == right.fingerprint() {
		t.Error("칸 경계만 옮긴 두 보고의 지문이 같다")
	}
	same := base()
	same.Filled[0].Depth, same.Emptied[0].Reason, same.Held, same.Committed = 7, "다른 사유", time.Hour, true
	if same.fingerprint() != fp {
		t.Error("깊이 · 사유 · 시간 · 결말만 바뀌었는데 지문이 다르다")
	}
}

// 커밋 오류의 갈래: 서버가 SQLSTATE 로 답한 거절(버려진 트랜잭션의 COMMIT → ROLLBACK 포함)은 확정이라 그대로, 답이 없는 실패(연결 ·
// 문맥 끝 · 드라이버 오류)는 결과 모름이다.
func TestClassifyBackfillCommitSeparatesARefusalFromNoAnswer(t *testing.T) {
	refused := &pgconn.PgError{Code: "40001"}
	for _, err := range []error{refused, fmt.Errorf("커밋 실패: %w", refused), pgx.ErrTxCommitRollback, &TxFault{Kind: FaultSerialization, Err: refused}} {
		if got := classifyBackfillCommit(err); got != err {
			t.Fatalf("확정 거절 %v 을 %v 로 바꿨다", err, got)
		}
	}
	for _, err := range []error{errors.New("연결이 끊겼다"), &connError{fault: "x"}, context.DeadlineExceeded,
		fmt.Errorf("커밋 실패: %w", context.Canceled)} {
		var unknown *BackfillCommitUnknownError
		if got := classifyBackfillCommit(err); !errors.As(got, &unknown) || unknown.Err != err {
			t.Fatalf("답 없는 실패 %v 가 결과 모름이 아니다: %v", err, got)
		}
	}
}

// slowOrFailingCommit 은 item 갱신의 커밋 때 도는 미룬 제약 트리거를 단다 - body 가 그 몸이다(본 실행의 쓰기는 커밋 때에야 걸린다).
func slowOrFailingCommit(t *testing.T, s *Store, body string) {
	t.Helper()
	pgExec(t, s, `CREATE FUNCTION fd_test_commit() RETURNS trigger LANGUAGE plpgsql AS $f$ BEGIN `+body+` RETURN NULL; END $f$`)
	pgExec(t, s, `CREATE CONSTRAINT TRIGGER fd_test_commit AFTER UPDATE ON item DEFERRABLE INITIALLY DEFERRED FOR EACH ROW
		EXECUTE FUNCTION fd_test_commit()`)
}

// 본체가 끝나고 지문이 맞은 뒤 커밋이 답 없이 끊기면(여기서는 커밋 중 문맥 시한) 결과 모름이다 - 성공으로도 무변경으로도 접지 않는다.
func TestBackfillParentsReportsAnUnansweredCommitAsUnknown(t *testing.T) {
	s := bfLedger(t)
	dry, err := backfill(s, BackfillOptions{DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	slowOrFailingCommit(t, s, `PERFORM pg_sleep(2);`)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	rep, err := s.BackfillParents(ctx, BackfillOptions{Expect: dry.Fingerprint})
	var unknown *BackfillCommitUnknownError
	if !errors.As(err, &unknown) || rep.Committed {
		t.Fatalf("답 없는 커밋: %v %+v", err, rep)
	}
	waitUntil(t, "커밋 중이던 백엔드가 끝난다", func() bool {
		return pgCount(t, s, `SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND pid <> pg_backend_pid()
			AND query LIKE '%COMMIT%'`) == 0
	})
}

// 커밋을 서버가 거절하면(미룬 제약이 커밋 때 오류) 확정 거절이다 - 결과 모름이 아니고, 행 변경이 없다.
func TestBackfillParentsReportsARefusedCommitAsRefused(t *testing.T) {
	s := bfLedger(t)
	dry, err := backfill(s, BackfillOptions{DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	slowOrFailingCommit(t, s, `RAISE EXCEPTION 'commit refused';`)
	before := bfCells(t, s)
	rep, err := backfill(s, BackfillOptions{Expect: dry.Fingerprint})
	var unknown *BackfillCommitUnknownError
	if err == nil || errors.As(err, &unknown) || rep.Committed {
		t.Fatalf("거절된 커밋: %v %+v", err, rep)
	}
	if got := bfCells(t, s); got != before {
		t.Fatalf("거절된 커밋이 원장을 바꿨다")
	}
}
