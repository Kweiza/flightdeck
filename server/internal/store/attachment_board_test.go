package store

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/model"
)

// 조건부 개정(backfill): 기대 본문 해시가 다르면 amend_body_changed, 닫힌 항목이면 amend_item_closed 이고 둘 다 쓰기 0(본문 · 개정 행 그대로)이다.
// 맞으면 보통 개정과 같다.
func TestConditionalAmend(t *testing.T) {
	onLedger(t, func(t *testing.T, s *Store) {
		attLedger(t, s)
		mustItem(t, s, "p", "it")
		sess := mustSession(t, s, "p", "cc-1")
		amend := func(p AmendPatch) error {
			return s.Tx(as(devA), func(x *Tx) error { _, err := x.AmendItem("p", "it", p, sess.ID); return err })
		}
		revs := func() int64 {
			return pgCount(t, s, `SELECT count(*) FROM item_revision WHERE project='p' AND item_id='it'`)
		}
		code := func(err error) string {
			var ce *AmendConditionError
			if errors.As(err, &ce) {
				return ce.Code
			}
			return ""
		}
		if err := amend(AmendPatch{Body: strp("새 본문"), Reason: "r", ExpectBodySHA256: BodyDigest("다른 본문"), ExpectOpen: true}); code(err) != AmendBodyChanged || revs() != 0 {
			t.Fatalf("해시 다름 = %v (개정 행 %d)", err, revs())
		}
		if err := amend(AmendPatch{Body: strp("새 본문"), Reason: "r", ExpectBodySHA256: BodyDigest("본문"), ExpectOpen: true}); err != nil || revs() != 1 {
			t.Fatalf("조건 맞음 = %v (개정 행 %d)", err, revs())
		}
		pgExec(t, s, `UPDATE item SET state = 'done' WHERE project='p' AND id='it'`)
		if err := amend(AmendPatch{Body: strp("또"), Reason: "r", ExpectBodySHA256: BodyDigest("새 본문"), ExpectOpen: true}); code(err) != AmendItemClosed || revs() != 1 {
			t.Fatalf("닫힌 항목 = %v (개정 행 %d)", err, revs())
		}
		// 조건 없는 개정은 닫힌 항목도 예전처럼 고친다(조건은 고르는 이의 것).
		if err := amend(AmendPatch{Body: strp("또"), Reason: "r"}); err != nil || revs() != 2 {
			t.Fatalf("조건 없는 개정 = %v (개정 행 %d)", err, revs())
		}
	})
}

// AttachmentsOf 는 항목 · 판단 참조를 낸다. 첨부 행이 없는 참조는 Stored 거짓이다. ActiveItemsAfter 는 열린 · 선점된 항목만 id 순 커서로 낸다.
func TestAttachmentsOfAndActiveItems(t *testing.T) {
	onLedger(t, func(t *testing.T, s *Store) {
		attLedger(t, s)
		a1, a2, a3 := attSHA(1), attSHA(2), attSHA(3)
		putAtt(t, s, devA, a1, 10)
		putAtt(t, s, devA, a3, 30)
		if _, err := addItemAs(t, s, devA, "p", "it", refLine(a1)); err != nil {
			t.Fatal(err)
		}
		pgExec(t, s, `INSERT INTO attachment_ref(sha256, project, item_id, name, created_at) VALUES (?, 'p', 'it', '', ?)`, a2, fmtTime(authT0))
		sess := mustSession(t, s, "p", "cc-1")
		j, err := s.AddJudgment(as(devA), model.Judgment{Project: "p", SessionID: sess.ID, Kind: model.JudgmentDecision, Body: "판단\n" + refLine(a3)})
		if err != nil {
			t.Fatal(err)
		}
		rows, err := s.AttachmentsOf(context.Background(), "p", []string{"it"}, []string{j.ID})
		if err != nil || len(rows) != 3 {
			t.Fatalf("참조 = %+v %v", rows, err)
		}
		got := map[string]AttachmentRefRow{}
		for _, r := range rows {
			got[r.SHA] = r
		}
		if r := got[a1]; r.ItemID != "it" || !r.Stored || r.Size != 10 {
			t.Fatalf("항목 참조 = %+v", r)
		}
		if r := got[a2]; r.Stored {
			t.Fatalf("첨부 행 없는 참조가 저장됨 = %+v", r)
		}
		if r := got[a3]; r.JudgmentID != j.ID || r.ItemID != "" || !r.Stored || r.Size != 30 {
			t.Fatalf("판단 참조 = %+v", r)
		}
		if rows, err := s.AttachmentsOf(context.Background(), "q", []string{"it"}, nil); err != nil || len(rows) != 0 {
			t.Fatalf("다른 프로젝트 = %+v %v", rows, err)
		}
		mustItem(t, s, "p", "closed")
		pgExec(t, s, `UPDATE item SET state = 'done' WHERE project='p' AND id='closed'`)
		mustItem(t, s, "p", "it2")
		ids := func(after string, limit int) []string {
			its, err := s.ActiveItemsAfter(context.Background(), "p", after, limit)
			if err != nil {
				t.Fatal(err)
			}
			out := []string{}
			for _, it := range its {
				out = append(out, it.ID)
			}
			return out
		}
		if got := ids("", 10); !slices.Equal(got, []string{"it", "it2"}) {
			t.Fatalf("열린 항목 = %v", got)
		}
		if got := ids("", 1); !slices.Equal(got, []string{"it"}) {
			t.Fatalf("첫 쪽 = %v", got)
		}
		if got := ids("it", 1); !slices.Equal(got, []string{"it2"}) {
			t.Fatalf("커서 뒤 쪽 = %v", got)
		}
		if got := ids("it2", 10); len(got) != 0 {
			t.Fatalf("끝 뒤 = %v", got)
		}
	})
}

// BodyWriters 는 만든 쓰기와 본문을 바꾼 개정의 계정 · 기기다. 제목만 고친 개정은 본문을 쓴 주체가 아니고, 세션 없이 쓴 것은 기기가 빈다.
func TestBodyWriters(t *testing.T) {
	onLedger(t, func(t *testing.T, s *Store) {
		attLedger(t, s)
		open := func(p auth.Principal, cc string) string {
			sess, _, err := s.OpenSession(as(p), "p", p.MachineID, "/w/"+cc, cc, "", time.Time{})
			if err != nil {
				t.Fatal(err)
			}
			return sess.ID
		}
		sa, sb := open(devA, "cc-a"), open(devB, "cc-b")
		add := func(id, sess string) {
			if err := s.AddItem(as(devA), model.Item{Project: "p", ID: id, Title: id, Body: "본문 " + id, Paths: []string{"x/"}, CreatedSession: sess}); err != nil {
				t.Fatal(err)
			}
		}
		amend := func(p auth.Principal, id, sess string, patch AmendPatch) {
			patch.Reason = "r"
			if err := s.Tx(as(p), func(x *Tx) error { _, err := x.AmendItem("p", id, patch, sess); return err }); err != nil {
				t.Fatal(err)
			}
		}
		add("w1", sa)
		amend(devB, "w1", sb, AmendPatch{Body: strp("남이 고친 본문")})
		amend(devA, "w1", sa, AmendPatch{Title: strp("제목만")})
		add("w2", "")
		amend(devB, "w2", sb, AmendPatch{Title: strp("남이 제목만")})
		add("w3", sa)
		ws, err := s.BodyWriters(context.Background(), "p", []string{"w1", "w2", "w3", "없음"})
		if err != nil {
			t.Fatal(err)
		}
		got := map[string][]string{}
		for _, w := range ws {
			got[w.ItemID] = append(got[w.ItemID], w.Account+"@"+w.Machine)
		}
		want := map[string][]string{"w1": {"a@m-a", "b@m-b"}, "w2": {"a@"}, "w3": {"a@m-a"}}
		for id, w := range want {
			if !slices.Equal(got[id], w) {
				t.Errorf("%s 쓴 주체 = %v, want %v", id, got[id], w)
			}
		}
		if len(got) != len(want) {
			t.Errorf("쓴 주체 항목 = %v", got)
		}
		if ws, err := s.BodyWriters(context.Background(), "q", []string{"w1"}); err != nil || len(ws) != 0 {
			t.Fatalf("다른 프로젝트 = %+v %v", ws, err)
		}
	})
}
