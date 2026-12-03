package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
)

// 옛 후속 소급(BackfillParents)의 시험이다. 재료는 배포 전 원장의 꼴 그대로 SQL 로 심는다(item.finish · item.followup_created 기록과
// 부모 칸이 빈 항목) - 지금 서버의 finish 로 만들면 부모가 이미 붙어 소급할 것이 없다(점검표: 새 기록 전 데이터는 옛 꼴을 직접 넣는다).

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
	return backfillEvent{ID: id, At: bfAt(int(id)), Project: project, Session: session, Kind: kind, Payload: string(b)}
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

// 후보의 시각: 자식은 첫 커밋 후속 기록, 부모는 그 짝 마무리 기록의 시각이다(좌표 낡음 판정의 기준).
func TestPairFollowupsCarriesEvidenceTimes(t *testing.T) {
	got := pairFollowups([]backfillEvent{fin(1, "a", "s1", "R", 1, TxRolledBack), fcr(2, "a", "s1", "B", TxRolledBack),
		fin(5, "a", "s1", "A", 1, TxCommitted), fcr(7, "a", "s1", "B", TxCommitted)})
	if len(got) != 1 || !got[0].ChildAt.Equal(bfAt(7)) || !got[0].ParentAt.Equal(bfAt(5)) {
		t.Fatalf("시각 %+v", got)
	}
}

// bfLedger 는 워크스페이스(루트 a, 멤버 b · c)와 밖 z 를 깔고, 부모 칸이 빈 옛 꼴의 항목 · 마무리 · 후속 기록을 SQL 로 심은 원장이다.
//
//	A 의 마무리 → B · H 의 마무리 → I(선행 H) · J 의 마무리 → K(이미 부모 A) · L 의 마무리 → M(행 없음)
//	B 의 마무리 → C · b/D(멤버) · C 의 마무리 → E · F 의 마무리 → z/G(밖) · N 의 마무리 → P(기록 뒤에 만든 카드) · Q 의 롤백된 마무리 → R
func bfLedger(t *testing.T) *Store {
	t.Helper()
	s := parentLedger(t)
	item := func(project, id string, at int) {
		pgExec(t, s, `INSERT INTO item(project, id, title, body, paths, labels, state, created_at) VALUES (?, ?, ?, 'b', '[]', '[]', 'done', ?)`,
			project, id, id, fmtTime(bfAt(at)))
	}
	ev := func(at int, project, session, kind string, payload map[string]any) {
		b, _ := json.Marshal(payload)
		pgExec(t, s, `INSERT INTO event(at, project, session_id, kind, payload) VALUES (?, ?, ?, ?, ?)`, fmtTime(bfAt(at)), project, session,
			kind, string(b))
	}
	finish := func(at int, project, session, id string, count int, outcome string) {
		ev(at, project, session, eventItemFinish, map[string]any{"item": id, "mode": "done", "count": count, TxOutcomeKey: outcome})
	}
	created := func(at int, project, session, id, outcome string) {
		ev(at, project, session, eventItemFollowupCreated, map[string]any{"item": id, "why": "w", TxOutcomeKey: outcome})
	}
	for _, it := range []struct {
		p, id string
		at    int
	}{{"a", "A", 0}, {"a", "H", 0}, {"a", "J", 0}, {"a", "L", 0}, {"a", "F", 0}, {"a", "N", 0}, {"a", "Q", 0},
		{"a", "B", 10}, {"a", "I", 10}, {"a", "K", 10}, {"a", "C", 30}, {"b", "D", 30}, {"a", "E", 50}, {"z", "G", 60},
		{"a", "R", 80}, {"a", "T", 90}, {"a", "P", 999}, {"a", "O", 995}} {
		item(it.p, it.id, it.at)
	}
	pgExec(t, s, `INSERT INTO item_after(project, item_id, dep_item) VALUES ('a', 'I', 'H')`)
	const c = TxCommitted
	finish(11, "a", "s1", "A", 1, c)
	created(12, "a", "s1", "B", c)
	finish(13, "a", "s2", "H", 1, c)
	created(14, "a", "s2", "I", c)
	finish(15, "a", "s3", "J", 1, c)
	created(16, "a", "s3", "K", c)
	finish(17, "a", "s4", "L", 1, c)
	created(18, "a", "s4", "M", c)
	finish(31, "a", "s1", "B", 2, c)
	created(32, "a", "s1", "C", c)
	created(33, "b", "s1", "D", c)
	finish(51, "a", "s5", "C", 1, c)
	created(52, "a", "s5", "E", c)
	finish(61, "a", "s6", "F", 1, c)
	created(62, "z", "s6", "G", c)
	finish(71, "a", "s7", "N", 1, c)
	created(72, "a", "s7", "P", c)
	finish(81, "a", "s8", "Q", 1, TxRolledBack)
	created(82, "a", "s8", "R", TxRolledBack)
	finish(91, "a", "s9", "O", 1, c) // O 는 그 마무리 기록 뒤에 새로 만들어졌다(같은 좌표의 다른 카드) - 부모 쪽 card_changed
	created(92, "a", "s9", "T", c)
	mustParent(t, s, iref("a", "K"), iref("a", "A")) // 이미 부모가 있다(사람이 붙였다) - 덮지 않는다
	return s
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

func backfill(s *Store, opt BackfillOptions) (BackfillReport, error) {
	return s.BackfillParents(context.Background(), opt)
}

// 소급: 마른 실행은 원장 변화 0 이고 지문이 본 실행과 같다. 기대 지문이 없거나 다르면 쓰기 0. 본 실행은 깊이 순으로 써서 사슬을 뿌리로
// 펴고(깊이 2 0), 이미 부모가 있으면 덮지 않으며, 판정 거절 · 짝 · 좌표 낡음은 코드와 함께 비운다. 다시 돌리면 쓰기 0.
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
	if dry.Committed || dry.Total() != 11 || !ValidBackfillFingerprint(dry.Fingerprint) {
		t.Fatalf("마른 실행 보고 %+v", dry)
	}
	wantLines(t, "채움", dry.Filled, "a/B<-a/A d1 ", "a/C<-a/A from a/B d2 ", "b/D<-a/A from a/B d2 ", "a/E<-a/A from a/C d3 ")
	wantLines(t, "그대로", dry.Kept, "a/K<-a/A d1 ")
	wantLines(t, "비움", dry.Emptied, "a/R<-- d0 uncommitted", "a/I<-a/H d1 child_after_parent", "a/M<-a/L d1 item_missing",
		"z/G<-a/F d1 parent_outside_workspace", "a/P<-a/N d1 card_changed", "a/T<-a/O d1 card_changed")
	if r := dry.Emptied[len(dry.Emptied)-1].Reason; !strings.Contains(r, "부모 좌표의 카드") {
		t.Fatalf("부모 쪽 card_changed 의 사유가 부모 좌표를 대지 않는다: %s", r)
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
	}{{model.ItemRef{Project: "a", Item: "B"}, nil}, {model.ItemRef{Project: "a", Item: "C"}, nil}, {model.ItemRef{Project: "a", Item: "E"}, nil},
		{model.ItemRef{Project: "b", Item: "D"}, "a"}} {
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
	after := bfCells(t, s)
	if rep, err := backfill(s, BackfillOptions{Expect: again.Fingerprint}); err != nil || !rep.Committed || len(rep.Filled) != 0 {
		t.Fatalf("다시 본 실행: %v %+v", err, rep)
	}
	if got := bfCells(t, s); got != after {
		t.Fatalf("다시 돌린 소급이 원장을 바꿨다")
	}
}

// 마른 실행 뒤 원장이 바뀌면(사람이 후보 하나에 부모를 붙였다) 본 실행이 잠금 안에서 다시 잰 지문이 달라 되감는다 - 쓰기 0, 지금 목록을 낸다.
func TestBackfillParentsRefusesWhenLedgerMovedSinceDryRun(t *testing.T) {
	s := bfLedger(t)
	dry, err := backfill(s, BackfillOptions{DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	mustParent(t, s, iref("a", "E"), iref("a", "A"))
	before := bfCells(t, s)
	rep, err := backfill(s, BackfillOptions{Expect: dry.Fingerprint})
	var mismatch *BackfillExpectError
	if !errors.As(err, &mismatch) || mismatch.Got == dry.Fingerprint || rep.Committed || len(rep.Kept) != 2 {
		t.Fatalf("바뀐 원장의 본 실행: %v %+v", err, rep)
	}
	if got := bfCells(t, s); got != before {
		t.Fatalf("지문 거절이 원장을 바꿨다")
	}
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
	if _, err := setParent(s, ParentWrite{Child: model.ItemRef{Project: "a", Item: "C"}}); err != nil { // 사람이 C 를 뗐다
		t.Fatal(err)
	}
	rd, err := backfill(s, BackfillOptions{Restore: true, DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	wantLines(t, "뗌", rd.Filled, "a/B<-a/A d0 ", "b/D<-a/A d0 ", "a/E<-a/A d0 ")
	wantLines(t, "건너뜀", rd.Emptied, "a/C<-a/A d0 changed_since")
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
}

// 되돌리기는 항목 좌표를 못 읽는 부모 기록이 있으면 아무것도 안 하고 선다 - 그 기록이 어느 항목의 마지막인지 모른다.
// 되돌리기는 두 조건을 다 본다: 마지막 부모 기록이 소급인가(사람이 뗐다가 같은 부모로 다시 붙인 C - 지금 부모는 소급 부모와 같지만 사람의
// 쓰기다), 지금 부모가 그 소급 부모인가(기록 없이 칸이 바뀐 E). 어느 하나라도 아니면 건너뛴다(changed_since, 쓰기 0).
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
	rd, err := backfill(s, BackfillOptions{Restore: true, DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	wantLines(t, "뗌", rd.Filled, "a/B<-a/A d0 ", "b/D<-a/A d0 ")
	wantLines(t, "건너뜀", rd.Emptied, "a/C<-a/A d0 changed_since", "a/E<-a/A d0 changed_since")
}

func TestBackfillParentsRestoreRefusesUnreadableParentRecord(t *testing.T) {
	s := bfLedger(t)
	pgExec(t, s, `INSERT INTO event(at, project, session_id, kind, payload) VALUES (?, 'a', NULL, ?, '{"via":"cli"}')`, fmtTime(bfAt(900)),
		EventItemParent)
	before := bfCells(t, s)
	if _, err := backfill(s, BackfillOptions{Restore: true, DryRun: true}); err == nil {
		t.Fatal("못 읽는 부모 기록을 두고 되돌리기가 섰다")
	}
	if got := bfCells(t, s); got != before {
		t.Fatalf("거절한 되돌리기가 원장을 바꿨다")
	}
}

// 소급의 비움은 판정 거절 코드를 그대로 싣는다 - 판정 표의 코드이거나 소급의 짝 · 좌표 코드다.
func TestBackfillEmptiedCodesAreKnown(t *testing.T) {
	s := bfLedger(t)
	dry, err := backfill(s, BackfillOptions{DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	own := map[string]bool{BackfillPairMissing: true, BackfillPairMismatch: true, BackfillParentAmbiguous: true, BackfillUncommitted: true,
		BackfillCardChanged: true}
	for _, e := range dry.Emptied {
		if !own[e.Code] && !judge.IsParentCode(e.Code) {
			t.Fatalf("모르는 비움 코드 %q", e.Code)
		}
	}
}

// 지문은 모드 · 갈래 · 자식 · 최종 부모 · 코드의 어느 칸이 바뀌어도 달라지고(칸 경계도 - 「a」+「B/C」 와 「a/B」+「C」), 사유 · 깊이 · 펴짐은
// 안 든다(쓰는 것은 최종 부모다).
func TestBackfillFingerprintCoversEveryWrittenCell(t *testing.T) {
	base := func() BackfillReport {
		return BackfillReport{
			Filled:  []BackfillEntry{{Child: model.ItemRef{Project: "a", Item: "B"}, Parent: iref("a", "A"), Depth: 1}},
			Kept:    []BackfillEntry{{Child: model.ItemRef{Project: "a", Item: "K"}, Parent: iref("a", "A"), Depth: 1}},
			Emptied: []BackfillEntry{{Child: model.ItemRef{Project: "a", Item: "M"}, Parent: iref("a", "L"), Code: "item_missing", Reason: "r"}},
		}
	}
	fp := base().fingerprint()
	if !ValidBackfillFingerprint(fp) {
		t.Fatalf("지문 꼴 %q", fp)
	}
	differ := map[string]func(r *BackfillReport){
		"모드":      func(r *BackfillReport) { r.Restore = true },
		"갈래":      func(r *BackfillReport) { r.Kept, r.Filled = append(r.Kept, r.Filled...), nil },
		"자식 프로젝트": func(r *BackfillReport) { r.Filled[0].Child.Project = "b" },
		"자식 id":   func(r *BackfillReport) { r.Filled[0].Child.Item = "B2" },
		"부모 프로젝트": func(r *BackfillReport) { r.Filled[0].Parent = iref("b", "A") },
		"부모 id":   func(r *BackfillReport) { r.Filled[0].Parent = iref("a", "A2") },
		"부모 없음":   func(r *BackfillReport) { r.Emptied[0].Parent = nil },
		"코드":      func(r *BackfillReport) { r.Emptied[0].Code = "pair_missing" },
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
	left.Filled[0].Child, right.Filled[0].Child = model.ItemRef{Project: "a", Item: "B/C"}, model.ItemRef{Project: "a/B", Item: "C"}
	if left.fingerprint() == right.fingerprint() {
		t.Error("칸 경계만 옮긴 두 보고의 지문이 같다")
	}
	same := base()
	same.Filled[0].Depth, same.Filled[0].FlattenedFrom, same.Emptied[0].Reason = 7, iref("a", "X"), "다른 사유"
	if same.fingerprint() != fp {
		t.Error("사유 · 깊이 · 펴짐만 바뀌었는데 지문이 다르다")
	}
}
