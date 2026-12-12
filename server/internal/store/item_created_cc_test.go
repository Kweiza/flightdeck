package store

import (
	"context"
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/model"
)

// 증분 040(카드를 만든 대화 · 후속이 물려받은 띄운 대화): 판 39 원장의 카드는 올린 뒤 만든 대화 칸이 NULL 이고(소급 없음), 올린 뒤의 등록은 만든 세션 행의 지금 cc 를
// 고정한다(세션 없는 등록 · 원장에 없는 세션은 NULL). 값이 있어도 40→39 는 그 칸을 비우고 내리며(쓸 때 정한 묶음 - 39 는 읽지 않는다), 내린
// 원장은 갓 깐 39 와 같고 다시 올리면 갓 깐 40 과 같다.
func TestMigrate040ItemCreatedCC(t *testing.T) {
	ctx := context.Background()
	want := map[int][]string{}
	for _, v := range []int{39, 40} {
		_, fresh := ledgerAtVersion(t, v)
		want[v] = catalogSnapshot(t, fresh)
	}
	path, s := ledgerAtVersion(t, 39)
	addProjectRow(t, s, "p")
	pgExec(t, s, `INSERT INTO machine(id, hostname, first_seen, last_seen) VALUES ('m', 'm', 't', 't')`)
	pgExec(t, s, `INSERT INTO item(project, id, title, body, paths, labels, state, created_at) VALUES ('p', 'old', 't', 'b', '[]', '[]', 'open', ?)`,
		fmtTime(time.Now()))
	if err := raiseLedger(t, path, 40, nil); err != nil {
		t.Fatalf("39→40: %v", err)
	}
	if got := catalogSnapshot(t, s); !slices.Equal(got, want[40]) {
		added, removed := catalogDiff(want[40], got)
		t.Fatalf("올린 판 40 이 갓 깐 판과 다르다: 더함 %q 지움 %q", added, removed)
	}
	sess, _, err := s.OpenSessionAs(ctx, "p", "m", "/w/a", "cc-a", "", model.HarnessClaude, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	for _, it := range []model.Item{
		{Project: "p", ID: "made", CreatedSession: sess.ID, InheritedBy: sess.ID, InheritedCC: "cc-up"},
		{Project: "p", ID: "none"},
		{Project: "p", ID: "unknown", CreatedSession: "01NOPE00000000000000000000"},
	} {
		it.Title, it.Body, it.CreatedAt = "t", "b", time.Now()
		if err := s.AddItem(ctx, it); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.Rekey(ctx, sess.ID, "cc-a2"); err != nil { // 만든 뒤 /clear - 칸은 만든 순간의 cc 다
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, id := range []string{"old", "made", "none", "unknown"} {
		var cc *string
		if err := s.db.QueryRowContext(ctx, `SELECT created_cc FROM item WHERE project = 'p' AND id = ?`, id).Scan(&cc); err != nil {
			t.Fatal(err)
		}
		if cc != nil {
			got[id] = *cc
		} else {
			got[id] = "NULL"
		}
	}
	if w := map[string]string{"old": "NULL", "made": "cc-a", "none": "NULL", "unknown": "NULL"}; !maps.Equal(got, w) {
		t.Fatalf("만든 대화 칸 %v, want %v", got, w)
	}
	if n := pgCount(t, s, `SELECT count(*) FROM item WHERE inherited_by = ? AND inherited_cc = 'cc-up'`, sess.ID); n != 1 {
		t.Fatalf("물려받은 띄운 대화가 받은 값 그대로가 아니다: %d", n)
	}
	if err := MigrateTo(ctx, path, 39, quietLog()); err != nil {
		t.Fatalf("값이 있는 40→39: %v", err)
	}
	if got := catalogSnapshot(t, s); !slices.Equal(got, want[39]) {
		added, removed := catalogDiff(want[39], got)
		t.Fatalf("내린 판 39 가 갓 깐 판과 다르다: 더함 %q 지움 %q", added, removed)
	}
	if n := pgCount(t, s, `SELECT count(*) FROM item WHERE project = 'p'`); n != 4 {
		t.Fatalf("내림이 카드를 잃었다: %d", n)
	}
	if err := raiseLedger(t, path, 40, nil); err != nil {
		t.Fatalf("다시 39→40: %v", err)
	}
	if got := catalogSnapshot(t, s); !slices.Equal(got, want[40]) {
		added, removed := catalogDiff(want[40], got)
		t.Fatalf("다시 올린 판 40 이 갓 깐 판과 다르다: 더함 %q 지움 %q", added, removed)
	}
}

// 물은 대화의 자격은 그 cc 의 띄움 관측 기록으로 잰다: 기록이 없는 이 판 앞의 띄움 칸은 그 행의 지금 cc 의 관측으로만 읽고(배포 뒤 다음
// SessionStart 전까지 떠 있는 조정 세션), 그 행에 기록이 하나라도 생기면 옛 칸은 안 읽는다. 기록은 남긴 순간의 cc 로 남아 rekey 뒤에도
// 옛 cc 를 그 관측으로 판정한다(새 cc 의 관측으로 판정하지 않는다).
func TestTurnSessionReadsTheObservationOfThatCC(t *testing.T) {
	ctx := context.Background()
	s := newPGStore(t, lockTimeout)
	addProjectRow(t, s, "p")
	pgExec(t, s, `INSERT INTO machine(id, hostname, first_seen, last_seen) VALUES ('m', 'm', 't', 't')`)
	r, _, err := s.OpenSessionAs(ctx, "p", "m", "/w/a", "cc-a", "", model.HarnessClaude, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	pgExec(t, s, `UPDATE session SET launched_at = ?, launched_attended = true WHERE id = ?`, fmtTime(time.Now()), r.ID) // 이 판 앞의 띄움
	launched := func(cc string) string {
		t.Helper()
		var out string
		if err := s.Tx(ctx, func(tx *Tx) error {
			ts, err := tx.turnSession(r.ID, cc)
			switch {
			case err != nil:
				return err
			case ts.Launched == nil:
				out = "모름"
			case *ts.Launched:
				out = "참"
			default:
				out = "거짓"
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		return out
	}
	steps := []struct {
		name string
		do   func()
		cc   map[string]string
	}{
		{"기록 없는 옛 칸은 지금 cc 로만", func() {}, map[string]string{"": "참", "cc-a": "참", "cc-x": "모름"}},
		{"rekey 뒤 새 cc 의 관측(거짓)", func() {
			if _, err := s.Rekey(ctx, r.ID, "cc-b"); err != nil {
				t.Fatal(err)
			}
			if err := s.Tx(ctx, func(tx *Tx) error { return tx.MarkLaunched(r.ID, nil, false, time.Now()) }); err != nil {
				t.Fatal(err)
			}
		}, map[string]string{"": "거짓", "cc-b": "거짓", "cc-a": "모름"}},
		{"다시 rekey 뒤 새 cc 의 관측(참) - 옛 cc 는 그 cc 의 기록으로", func() {
			if _, err := s.Rekey(ctx, r.ID, "cc-c"); err != nil {
				t.Fatal(err)
			}
			if err := s.Tx(ctx, func(tx *Tx) error { return tx.MarkLaunched(r.ID, nil, true, time.Now()) }); err != nil {
				t.Fatal(err)
			}
		}, map[string]string{"": "참", "cc-c": "참", "cc-b": "거짓", "cc-a": "모름"}},
		{"새 SessionStart 없는 rekey - 행의 칸(cc-c 의 관측)을 새 cc 의 것으로 짓지 않는다", func() {
			if _, err := s.Rekey(ctx, r.ID, "cc-d"); err != nil {
				t.Fatal(err)
			}
		}, map[string]string{"": "모름", "cc-d": "모름", "cc-c": "참"}},
	}
	for _, st := range steps {
		st.do()
		for cc, want := range st.cc {
			if got := launched(cc); got != want {
				t.Errorf("%s: cc %q 의 관측 = %s, want %s", st.name, cc, got, want)
			}
		}
	}
	if n := pgCount(t, s, `SELECT count(*) FROM event WHERE kind = 'session.launched' AND session_id = ?`, r.ID); n != 2 {
		t.Fatalf("띄움 관측 기록 %d 줄, want 2(같은 Tx 에 하나씩)", n)
	}
}
