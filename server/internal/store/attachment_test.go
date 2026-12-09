package store

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/board"
	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/store/pg"
	"github.com/kweiza/flightdeck/internal/store/storetest"
)

// 첨부 원장(증분 032)의 쓰기 · 판정 재료 · 지우기 표시 · 올림 · 내림을 잠근다. 바이트(blob)는 여기 없다 - 행과 참조만이다.

func attSHA(i int) string { return fmt.Sprintf("%064x", 0xa0000+i) }

var (
	devA = auth.Principal{Kind: auth.KindDevice, AccountID: "a", MachineID: "m-a"}
	devB = auth.Principal{Kind: auth.KindDevice, AccountID: "b", MachineID: "m-b"}
)

// attLedger 는 프로젝트 p · q, 계정 a · b 와 그 기기 m-a · m-b 를 심는다.
func attLedger(t *testing.T, s *Store) {
	t.Helper()
	seed(t, s, "p")
	seed(t, s, "q")
	for _, acc := range []string{"a", "b"} {
		addAccount(t, s, acc, auth.RoleMember)
		addDevice(t, s, "m-"+acc, acc, true)
	}
}

func as(p auth.Principal) context.Context { return auth.WithPrincipal(context.Background(), p) }

// putAtt 는 p 가 sha 의 첨부 행을 넣게 한다(용량은 넉넉히).
func putAtt(t *testing.T, s *Store, p auth.Principal, sha string, size int64) bool {
	t.Helper()
	var first bool
	if err := s.Tx(as(p), func(x *Tx) error {
		var err error
		first, err = x.PutAttachment(AttachmentRow{SHA: sha, Size: size, Mime: "image/png"}, 0, 1<<40)
		return err
	}); err != nil {
		t.Fatalf("첨부 행(%s…): %v", sha[:8], err)
	}
	return first
}

func refLine(sha string) string { return "그림: att:sha256:" + sha + " 화면.png" }

func refCount(t *testing.T, s *Store, sha string) int64 {
	t.Helper()
	return pgCount(t, s, `SELECT count(*) FROM attachment_ref WHERE sha256 = ?`, sha)
}

// addItemAs 는 p 로 본문 body 인 카드를 넣고 그 요청의 참조 결과를 낸다.
func addItemAs(t *testing.T, s *Store, p auth.Principal, project, id, body string) (*AttachmentRefReport, error) {
	t.Helper()
	ctx, rep := WithAttachmentReport(as(p))
	err := s.AddItem(ctx, model.Item{Project: project, ID: id, Title: id, Body: body, Paths: []string{"x/"}})
	return rep, err
}

func TestFillAttachmentRefsJudgesEachLine(t *testing.T) {
	onLedger(t, func(t *testing.T, s *Store) {
		attLedger(t, s)
		othersUnref, mine := attSHA(1), attSHA(2)
		putAtt(t, s, devB, othersUnref, 10)
		putAtt(t, s, devA, mine, 10)

		// 남이 올린 참조 없는 sha 를 인용한 쓰기: 본문은 서고 참조는 0 - 결과는 「unavailable」 하나(없는 sha 와 같은 답).
		rep, err := addItemAs(t, s, devA, "p", "steal", refLine(othersUnref)+"\n"+refLine(attSHA(99)))
		if err != nil {
			t.Fatal(err)
		}
		if n := refCount(t, s, othersUnref); n != 0 {
			t.Fatalf("남의 미참조 sha 에 참조 %d 행", n)
		}
		seen, added, refused := rep.Snapshot()
		if !seen || added != 0 || !slices.Equal(refused, []AttachmentRefusal{{othersUnref, RefUnavailable}, {attSHA(99), RefUnavailable}}) {
			t.Fatalf("결과 = %v %d %+v", seen, added, refused)
		}
		if f, _ := s.AttachmentFacts(context.Background(), othersUnref, "a"); judge.AttachmentAccess(judge.UseGet, devA, f) {
			t.Fatal("인용만으로 남의 바이트를 열람하게 됐다")
		}

		// 내가 올린 것: 참조 1.
		rep, err = addItemAs(t, s, devA, "p", "mine", refLine(mine))
		if _, added, _ := rep.Snapshot(); err != nil || added != 1 || refCount(t, s, mine) != 1 {
			t.Fatalf("내 첨부 참조 = %d, %v (행 %d)", added, err, refCount(t, s, mine))
		}
		name := ""
		if err := s.db.QueryRow(`SELECT name FROM attachment_ref WHERE sha256 = $1`, mine).Scan(&name); err != nil || name != "화면.png" {
			t.Fatalf("참조 이름 %q %v", name, err)
		}
		// 남이 올렸지만 볼 수 있는 참조가 있는 것: 다른 프로젝트 카드에도 참조 1(열람 범위는 CanView - 지금은 활성 계정 전부).
		if rep, err = addItemAs(t, s, devB, "q", "reuse", refLine(mine)); err != nil || refCount(t, s, mine) != 2 {
			t.Fatalf("보이는 sha 재참조 = %v (행 %d)", err, refCount(t, s, mine))
		}
		// 계정 없는 주체(공용 토큰): 본문은 서고 참조는 0 - account_required.
		shared := auth.Principal{Kind: auth.KindShared, Role: auth.RoleAdmin}
		rep, err = addItemAs(t, s, shared, "p", "shared", refLine(mine))
		if _, added, refused := rep.Snapshot(); err != nil || added != 0 || len(refused) != 1 || refused[0].Code != RefAccountRequired {
			t.Fatalf("계정 없는 쓰기 = %d %+v %v", added, refused, err)
		}
		if _, err := s.GetItem(context.Background(), "p", "shared"); err != nil {
			t.Fatalf("계정 없는 쓰기의 본문이 안 섰다: %v", err)
		}
		// 본문 하나의 참조 상한: 65 번째 서로 다른 sha 는 over_limit.
		var lines []string
		for i := 0; i <= board.AttachmentRefsMax; i++ {
			lines = append(lines, refLine(attSHA(100+i)))
		}
		rep, _ = addItemAs(t, s, devA, "p", "many", strings.Join(lines, "\n"))
		_, _, refused = rep.Snapshot()
		over := 0
		for _, r := range refused {
			if r.Code == RefOverLimit {
				over++
				if r.SHA != attSHA(100+board.AttachmentRefsMax) {
					t.Fatalf("넘침이 %s…", r.SHA[:8])
				}
			}
		}
		if over != 1 || len(refused) != board.AttachmentRefsMax+1 {
			t.Fatalf("넘침 %d · 거절 %d", over, len(refused))
		}
		// att: 줄이 없는 본문은 결과를 안 낸다.
		if rep, _ = addItemAs(t, s, devA, "p", "plain", "그냥 본문"); func() bool { seen, _, _ := rep.Snapshot(); return seen }() {
			t.Fatal("att: 줄 없는 쓰기가 결과를 냈다")
		}
	})
}

// 세 작성자(AddItem · AmendItem · AddJudgment)가 모두 참조를 채운다 - MCP · REST · CLI · 훅 · 화면이 이 셋을 지난다.
func TestEveryBodyWriterFillsRefs(t *testing.T) {
	onLedger(t, func(t *testing.T, s *Store) {
		attLedger(t, s)
		a1, a2, a3 := attSHA(1), attSHA(2), attSHA(3)
		for _, sha := range []string{a1, a2, a3} {
			putAtt(t, s, devA, sha, 10)
		}
		if _, err := addItemAs(t, s, devA, "p", "it", refLine(a1)); err != nil {
			t.Fatal(err)
		}
		sess := mustSession(t, s, "p", "cc-1")
		ctx, rep := WithAttachmentReport(as(devA))
		if err := s.Tx(ctx, func(x *Tx) error {
			_, err := x.AmendItem("p", "it", AmendPatch{Body: strp(refLine(a2)), Reason: "고침"}, sess.ID)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if _, added, _ := rep.Snapshot(); added != 1 {
			t.Fatalf("고친 본문의 참조 %d", added)
		}
		// 고친 본문에서 빠진 옛 참조는 남는다(개정 이력이 옛 본문을 보인다).
		if refCount(t, s, a1) != 1 || refCount(t, s, a2) != 1 {
			t.Fatalf("개정 뒤 참조 a1 %d · a2 %d", refCount(t, s, a1), refCount(t, s, a2))
		}
		j, err := s.AddJudgment(as(devA), model.Judgment{Project: "p", SessionID: sess.ID, Kind: model.JudgmentDecision,
			Body: "판단\n" + refLine(a3)})
		if err != nil {
			t.Fatal(err)
		}
		var proj, item, jid *string
		if err := s.db.QueryRow(`SELECT project, item_id, judgment_id FROM attachment_ref WHERE sha256 = $1`, a3).Scan(&proj, &item, &jid); err != nil ||
			proj == nil || *proj != "p" || item != nil || jid == nil || *jid != j.ID {
			t.Fatalf("판단 참조 행 = %v %v %v %v", proj, item, jid, err)
		}
		// 같은 sha 를 같은 대상에 다시 써도 행이 안 는다.
		if err := s.Tx(as(devA), func(x *Tx) error { return x.RefillAttachmentRefs("", "", j.ID) }); err != nil || refCount(t, s, a3) != 1 {
			t.Fatalf("다시 채우기 = %v (행 %d)", err, refCount(t, s, a3))
		}
	})
}

// 받은 뒤 끈 계정 · 철회한 기기의 쓰기는 att: 줄이 있으면 통째로 거절된다(ErrActorGone - 롤백). 참조도 본문도 0.
func TestFillAttachmentRefsRefusesGoneActor(t *testing.T) {
	onLedger(t, func(t *testing.T, s *Store) {
		attLedger(t, s)
		sha := attSHA(1)
		putAtt(t, s, devA, sha, 10)
		pgExec(t, s, `UPDATE machine SET revoked_at = ? WHERE id = 'm-a'`, fmtTime(authT0))
		ctx, rep := WithAttachmentReport(as(devA))
		err := s.AddItem(ctx, model.Item{Project: "p", ID: "late", Title: "late", Body: refLine(sha), Paths: []string{"x/"}})
		if !errors.Is(err, auth.ErrActorGone) {
			t.Fatalf("철회된 기기의 쓰기 = %v", err)
		}
		if seen, _, _ := rep.Snapshot(); seen || refCount(t, s, sha) != 0 {
			t.Fatal("롤백된 쓰기의 참조 결과가 남았다")
		}
		if _, err := s.GetItem(context.Background(), "p", "late"); err == nil {
			t.Fatal("롤백된 쓰기의 본문이 섰다")
		}
	})
}

// 첨부 줄이 있는 본문의 개정은 본문이 그대로여도(제목만 바꿈) 지금 자격을 먼저 다시 읽는다 - 끊긴 자격이면 개정 전체가 롤백된다. 첨부 줄이
// 없는 본문의 개정은 이 재검사를 타지 않는다(옛 동작 그대로).
func TestAmendSameBodyRechecksActor(t *testing.T) {
	onLedger(t, func(t *testing.T, s *Store) {
		attLedger(t, s)
		sha := attSHA(1)
		putAtt(t, s, devA, sha, 10)
		if _, err := addItemAs(t, s, devA, "p", "it", refLine(sha)); err != nil {
			t.Fatal(err)
		}
		mustItem(t, s, "p", "plain")
		sess := mustSession(t, s, "p", "cc-1")
		pgExec(t, s, `UPDATE machine SET revoked_at = ? WHERE id = 'm-a'`, fmtTime(authT0))
		amend := func(id string) error {
			return s.Tx(as(devA), func(x *Tx) error {
				_, err := x.AmendItem("p", id, AmendPatch{Title: strp("새 제목"), Reason: "제목만"}, sess.ID)
				return err
			})
		}
		if err := amend("it"); !errors.Is(err, auth.ErrActorGone) {
			t.Fatalf("철회된 기기의 같은 본문 개정 = %v", err)
		}
		if it, err := s.GetItem(context.Background(), "p", "it"); err != nil || it.Title == "새 제목" {
			t.Fatalf("끊긴 자격의 개정이 섰다: %q %v", it.Title, err)
		}
		if n := pgCount(t, s, `SELECT count(*) FROM item_revision WHERE project = 'p' AND item_id = 'it'`); n != 0 {
			t.Fatalf("끊긴 자격의 개정 이력 %d 행", n)
		}
		if err := amend("plain"); err != nil {
			t.Fatalf("첨부 줄 없는 본문의 개정 = %v", err)
		}
	})
}

// 첨부 관문이 까닭 코드를 내는 동안(볼륨이 멈춘 서버) 본문은 그대로 서고 att: 줄은 참조가 안 된다 - store_unavailable 거절 결과다.
func TestAttachmentGateRefusesRefs(t *testing.T) {
	onLedger(t, func(t *testing.T, s *Store) {
		attLedger(t, s)
		sha := attSHA(1)
		putAtt(t, s, devA, sha, 10)
		stop := "attachment_store_mismatch"
		s.SetAttachmentGate(func() string { return stop })
		rep, err := addItemAs(t, s, devA, "p", "gated", refLine(sha))
		if err != nil {
			t.Fatalf("관문이 본문 쓰기를 세웠다: %v", err)
		}
		if _, added, refused := rep.Snapshot(); added != 0 || len(refused) != 1 || refused[0] != (AttachmentRefusal{SHA: sha, Code: RefStoreUnavailable}) ||
			refCount(t, s, sha) != 0 {
			t.Fatalf("멈춘 동안 참조 결과 %d %+v (행 %d)", added, refused, refCount(t, s, sha))
		}
		stop = ""
		if err := s.Tx(as(devA), func(x *Tx) error { return x.RefillAttachmentRefs("p", "gated", "") }); err != nil || refCount(t, s, sha) != 1 {
			t.Fatalf("관문이 열린 뒤 다시 채우기 = %v (행 %d)", err, refCount(t, s, sha))
		}
	})
}

// 롤백된 Tx 의 참조 결과는 요청의 모음에 안 들어간다.
func TestAttachmentReportOnlyOnCommit(t *testing.T) {
	onLedger(t, func(t *testing.T, s *Store) {
		attLedger(t, s)
		sha := attSHA(1)
		putAtt(t, s, devA, sha, 10)
		ctx, rep := WithAttachmentReport(as(devA))
		boom := errors.New("뒤 단계 실패")
		if err := s.Tx(ctx, func(x *Tx) error {
			if err := x.AddItem(model.Item{Project: "p", ID: "rb", Title: "rb", Body: refLine(sha), Paths: []string{"x/"}}); err != nil {
				return err
			}
			return boom
		}); !errors.Is(err, boom) {
			t.Fatal(err)
		}
		if seen, added, _ := rep.Snapshot(); seen || added != 0 || refCount(t, s, sha) != 0 {
			t.Fatalf("롤백된 결과 = %v %d (행 %d)", seen, added, refCount(t, s, sha))
		}
	})
}

func TestPutAttachmentQuotaCopyAndActor(t *testing.T) {
	onLedger(t, func(t *testing.T, s *Store) {
		attLedger(t, s)
		ctx := context.Background()
		sha := attSHA(1)
		put := func(p auth.Principal, size, used, quota int64, mime string) (bool, error) {
			var first bool
			err := s.Tx(as(p), func(x *Tx) error {
				var err error
				first, err = x.PutAttachment(AttachmentRow{SHA: sha, Size: size, Mime: mime}, used, quota)
				return err
			})
			return first, err
		}
		if _, err := put(devA, 100, 950, 1000, "image/png"); !errors.Is(err, ErrAttachmentQuota) {
			t.Fatalf("첫 행의 용량 넘침 = %v", err)
		}
		if n := pgCount(t, s, `SELECT count(*) FROM attachment`); n != 0 {
			t.Fatalf("용량 거절 뒤 행 %d", n)
		}
		if first, err := put(devA, 100, 900, 1000, "image/png"); err != nil || !first {
			t.Fatalf("경계(used + size == quota) = %v %v", first, err)
		}
		// 같은 바이트의 둘째 행은 첫 행의 크기 · 형식을 복사하고 용량을 안 센다.
		if first, err := put(devB, 7, 1000, 1000, "video/mp4"); err != nil || first {
			t.Fatalf("둘째 행 = %v %v", first, err)
		}
		if n := pgCount(t, s, `SELECT count(*) FROM attachment WHERE sha256 = ? AND size = 100 AND mime = 'image/png'`, sha); n != 2 {
			t.Fatalf("둘째 행이 첫 행 값을 안 따랐다(%d)", n)
		}
		if used, err := s.AttachmentUsed(ctx); err != nil || used != 100 {
			t.Fatalf("쓴 양 = %d %v (서로 다른 바이트의 합 100)", used, err)
		}
		putAtt(t, s, devB, attSHA(2), 30)
		if used, _ := s.AttachmentUsed(ctx); used != 130 {
			t.Fatalf("쓴 양 = %d (130)", used)
		}
		if _, err := put(auth.Principal{Kind: auth.KindShared, Role: auth.RoleAdmin}, 1, 0, 1000, "image/png"); !errors.Is(err, ErrAttachmentNoAccount) {
			t.Fatalf("계정 없는 행 = %v", err)
		}
		pgExec(t, s, `UPDATE account SET disabled_at = ? WHERE id = 'b'`, fmtTime(authT0))
		if _, err := put(devB, 100, 0, 1000, "image/png"); !errors.Is(err, auth.ErrActorGone) {
			t.Fatalf("끈 계정의 행 = %v", err)
		}
	})
}

// 지우기: 참조 없음 표시 → 7일 → 한 문장 지우기. 참조가 생기면 표시가 풀리고, 살아 있는 행 · 참조가 하나라도 있으면 0 행이다.
func TestAttachmentMarkReviveDelete(t *testing.T) {
	onLedger(t, func(t *testing.T, s *Store) {
		attLedger(t, s)
		ctx := context.Background()
		gone, revived, shared := attSHA(1), attSHA(2), attSHA(3)
		for _, sha := range []string{gone, revived, shared} {
			putAtt(t, s, devA, sha, 10)
		}
		t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		if n, err := s.MarkUnreferenced(ctx, t0, 100); err != nil || n != 3 {
			t.Fatalf("표시 = %d %v", n, err)
		}
		if n, _ := s.MarkUnreferenced(ctx, t0.Add(time.Hour), 100); n != 0 {
			t.Fatalf("이미 표시된 것을 다시 표시했다(%d)", n)
		}
		// 표시 뒤 참조가 생기면 같은 잠금 아래 표시가 풀린다.
		if _, err := addItemAs(t, s, devA, "p", "it", refLine(revived)); err != nil {
			t.Fatal(err)
		}
		if n := pgCount(t, s, `SELECT count(*) FROM attachment WHERE sha256 = ? AND unref_at IS NULL`, revived); n != 1 {
			t.Fatal("참조가 생겼는데 표시가 남았다")
		}
		// 같은 바이트를 b 가 표시 뒤에 올렸다 - 살아 있는 행이 있어 그 sha 는 안 지워진다.
		putAtt(t, s, devB, shared, 10)
		// 쓸기는 now - 7일 을 cutoff 로 준다: 그 시각 이전(포함)에 표시된 것만 만료다.
		cutoff := t0
		exp, err := s.ExpiredAttachments(ctx, cutoff.Add(-time.Second), 100)
		if err != nil || len(exp) != 0 {
			t.Fatalf("7일 전 후보 %v %v", exp, err)
		}
		exp, _ = s.ExpiredAttachments(ctx, cutoff, 100)
		if !slices.Equal(exp, []string{gone}) {
			t.Fatalf("후보 %v (gone 하나)", exp)
		}
		for sha, want := range map[string]int64{gone: 1, revived: 0, shared: 0} {
			n, unsure, err := s.DeleteUnreferenced(ctx, sha, cutoff)
			if err != nil || unsure || n != want {
				t.Fatalf("%s… 지우기 = %d %v %v (want %d)", sha[:8], n, unsure, err, want)
			}
		}
		// 지우기 문장은 참조를 스스로 다시 잰다 - 표시가 만료로 남은 채 참조가 선 상태(덤프 · 손 고침으로 불변이 깨진 원장)에서도 참조된
		// sha 는 안 지운다. 되살아남(표시 풀기)에만 기대면 이 상태에서 참조된 바이트를 지운다.
		pgExec(t, s, `UPDATE attachment SET unref_at = ? WHERE sha256 = ?`, fmtTime(t0), revived)
		if n, unsure, err := s.DeleteUnreferenced(ctx, revived, cutoff); err != nil || unsure || n != 0 || refCount(t, s, revived) != 1 {
			t.Fatalf("표시가 만료인 참조된 sha 지우기 = %d %v %v", n, unsure, err)
		}
		// 그런 깨진 행은 후보에서도 빠진다 - 매 회차 묶음을 다 차지해 진짜로 지울 것을 영영 밀지 않게.
		if exp, err := s.ExpiredAttachments(ctx, cutoff, 1); err != nil || slices.Contains(exp, revived) {
			t.Fatalf("참조된 sha 가 지우기 후보다: %v %v", exp, err)
		}
		// 결과 불명 커밋: 지운 행 수는 내되 uncertain 이라 부른 쪽이 바이트를 둔다.
		putAtt(t, s, devA, attSHA(4), 10)
		pgExec(t, s, `UPDATE attachment SET unref_at = ? WHERE sha256 = ?`, fmtTime(t0), attSHA(4))
		s.SetCommitFault(func() error { return errors.New("꾸민 커밋 왕복 실패") })
		_, unsure, err := s.DeleteUnreferenced(ctx, attSHA(4), cutoff)
		s.SetCommitFault(nil)
		if err == nil || !unsure {
			t.Fatalf("결과 불명 지우기 = %v %v", unsure, err)
		}
	})
}

// 깨진 참조(첨부 행 없는 참조 - 덤프 복원 등)는 판정 재료에서 Stored 거짓이라 GET 이 404 다.
func TestBrokenRefIsNotStored(t *testing.T) {
	onLedger(t, func(t *testing.T, s *Store) {
		attLedger(t, s)
		mustItem(t, s, "p", "it")
		sha := attSHA(1)
		pgExec(t, s, `INSERT INTO attachment_ref(sha256, project, item_id, name, created_at) VALUES (?, 'p', 'it', '', ?)`, sha, fmtTime(authT0))
		f, err := s.AttachmentFacts(context.Background(), sha, "a")
		if err != nil || f.Stored || !slices.Equal(f.Projects, []string{"p"}) {
			t.Fatalf("깨진 참조의 사실 = %+v %v", f, err)
		}
		if judge.AttachmentAccess(judge.UseGet, devA, f) {
			t.Fatal("행 없는 참조로 열었다")
		}
		// 카드를 지우면 그 참조도 간다(FK CASCADE).
		if err := s.DeleteItem(context.Background(), "p", "it"); err != nil || refCount(t, s, sha) != 0 {
			t.Fatalf("카드 지우기 뒤 참조 %d %v", refCount(t, s, sha), err)
		}
	})
}

func TestMigrate032(t *testing.T) {
	ctx := context.Background()
	_, fresh31 := ledgerAtVersion(t, 31)
	want31 := catalogSnapshot(t, fresh31)
	_, fresh32 := ledgerAtVersion(t, 32)
	want32 := catalogSnapshot(t, fresh32)
	same := func(t *testing.T, s *Store, want []string, what string) {
		t.Helper()
		if got := catalogSnapshot(t, s); !slices.Equal(got, want) {
			added, removed := catalogDiff(want, got)
			t.Fatalf("%s: 더함 %q 지움 %q", what, added, removed)
		}
	}
	path, s := ledgerAtVersion(t, 31)
	if err := raiseLedger(t, path, 32, nil); err != nil {
		t.Fatalf("31→32: %v", err)
	}
	same(t, s, want32, "올린 판 32 가 갓 깐 판 32 와 다르다")
	if err := MigrateTo(ctx, path, 31, quietLog()); err != nil {
		t.Fatalf("빈 표의 32→31: %v", err)
	}
	same(t, s, want31, "내린 판 31 이 갓 깐 판 31 과 다르다")
	if err := raiseLedger(t, path, 32, nil); err != nil {
		t.Fatalf("다시 올리기: %v", err)
	}
	attLedger(t, s)
	mustItem(t, s, "p", "it")
	t.Run("첨부 행이 있으면 거절", func(t *testing.T) {
		putAtt(t, s, devA, attSHA(1), 10)
		mustRefuseDown(t, path, s, 31, "증분 32", "attachment 1행", "첨부 · 첨부 참조 기록을", "fd migrate --rollback")
		pgExec(t, s, `DELETE FROM attachment`)
	})
	t.Run("참조 행만 있어도 거절", func(t *testing.T) {
		pgExec(t, s, `INSERT INTO attachment_ref(sha256, project, item_id, name, created_at) VALUES (?, 'p', 'it', '', ?)`, attSHA(1), fmtTime(authT0))
		mustRefuseDown(t, path, s, 31, "attachment_ref 1행", "첨부 · 첨부 참조 기록을")
	})
}

// 덤프 복원(클러스터 안 사본 - 같은 이름으로 되살림)은 행 · 참조와 원장 식별을 그대로 둔다 - 첨부 볼륨의 LEDGER 표지가 그 원장에 다시 맞는다.
// 다른 이름으로 되살린 원장은 다른 식별이다(표지가 안 맞아 첨부가 멈춘다 - README 의 고치는 절차).
func TestAttachmentDumpRestoreKeepsRowsAndIdentity(t *testing.T) {
	ctx := context.Background()
	path, s := ledgerAtVersion(t, SchemaVersion)
	attLedger(t, s)
	sha := attSHA(1)
	putAtt(t, s, devA, sha, 10)
	if _, err := addItemAs(t, s, devA, "p", "it", refLine(sha)); err != nil {
		t.Fatal(err)
	}
	id, err := s.LedgerID(ctx)
	if err != nil || id == "" {
		t.Fatalf("원장 식별 %q %v", id, err)
	}
	_ = s.Close()
	storetest.SettleClients(t, path, 0)
	u, err := url.Parse(path)
	if err != nil {
		t.Fatal(err)
	}
	name := strings.TrimPrefix(u.Path, "/")
	admin := pgOpen(t, os.Getenv(storetest.EnvDSN))
	for _, q := range []string{
		`CREATE DATABASE "` + name + `_dump" TEMPLATE "` + name + `"`,
		`DROP DATABASE "` + name + `" WITH (FORCE)`,
		`CREATE DATABASE "` + name + `" TEMPLATE "` + name + `_dump"`,
	} {
		if _, err := admin.db.ExecContext(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	t.Cleanup(func() {
		_, _ = admin.db.ExecContext(context.Background(), `DROP DATABASE IF EXISTS "`+name+`_dump" WITH (FORCE)`)
	})
	restored := pgOpen(t, path)
	if got, _ := restored.LedgerID(ctx); got != id {
		t.Fatalf("같은 이름으로 되살린 원장의 식별 %q (원래 %q)", got, id)
	}
	if f, err := restored.AttachmentFacts(ctx, sha, "a"); err != nil || !f.Stored || !f.Mine || !slices.Equal(f.Projects, []string{"p"}) {
		t.Fatalf("되살린 사실 %+v %v", f, err)
	}
	u.Path = "/" + name + "_dump"
	other := pgOpen(t, u.String())
	if got, _ := other.LedgerID(ctx); got == id || got == "" {
		t.Fatalf("다른 이름의 사본 식별 %q 이 원래와 같다", got)
	}
}

// 앱 역할(운영 서버의 접속 역할)이 첨부의 모든 쓰기 · 읽기와 원장 식별을 할 수 있고, 표를 비우거나 바꾸지는 못한다.
func TestAttachmentAppRole(t *testing.T) {
	ctx := context.Background()
	path, owner := ledgerAtVersion(t, SchemaVersion)
	attLedger(t, owner)
	dsn, _ := loginAs(t, owner, path, pg.AppRole)
	app, err := OpenWithLogger(dsn, quietLog())
	if err != nil {
		t.Fatalf("앱 역할로 열지 못했다: %v", err)
	}
	defer app.Close()
	if id, err := app.LedgerID(ctx); err != nil || id == "" {
		t.Fatalf("앱 역할의 원장 식별 %q %v", id, err)
	}
	sha := attSHA(1)
	putAtt(t, app, devA, sha, 10)
	if _, err := addItemAs(t, app, devA, "p", "it", refLine(sha)); err != nil || refCount(t, owner, sha) != 1 {
		t.Fatalf("앱 역할 참조 %v", err)
	}
	if _, err := app.AttachmentUsed(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := app.HasAttachments(ctx); err != nil {
		t.Fatal(err)
	}
	if err := app.DeleteItem(ctx, "p", "it"); err != nil {
		t.Fatal(err)
	}
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	if n, err := app.MarkUnreferenced(ctx, t0, 10); err != nil || n != 1 {
		t.Fatalf("앱 역할 표시 %d %v", n, err)
	}
	if n, _, err := app.DeleteUnreferenced(ctx, sha, t0); err != nil || n != 1 {
		t.Fatalf("앱 역할 지우기 %d %v", n, err)
	}
	for _, q := range []string{`TRUNCATE attachment`, `TRUNCATE attachment_ref`, `ALTER TABLE attachment ADD COLUMN x text`, `DROP TABLE attachment_ref`} {
		if _, err := app.db.ExecContext(ctx, q); err == nil {
			t.Errorf("앱 역할이 %q 를 했다", q)
		}
	}
}

// TestFillAttachmentRefsRefusesDeniedNames 는 참조 채우기가 이름 칸을 다시 재는지 잠근다: 올리기(PUT)는 이름을 안 받으므로 옛 기기가 숨김 ·
// 비밀 꼴 이름(ASCII · 켈빈 · 전각 · 분해 꼴)으로 지은 줄은 여기서만 걸린다. 한 쓰기에 섞인 정상 · 손글 이름 줄은 참조가 되고, 걸린 줄만
// denied_name 으로 빠지며 본문은 그대로 선다. 저장된 본문으로 다시 채워도 풀리지 않는다.
func TestFillAttachmentRefsRefusesDeniedNames(t *testing.T) {
	onLedger(t, func(t *testing.T, s *Store) {
		attLedger(t, s)
		lines := []struct {
			name   string
			denied bool
		}{
			{"화면.png", false},
			{"id_rsa.png", true},
			{"Key.png", true},            // 켈빈 기호 K
			{"ｓｅｃｒｅｔ.png", true},         // 전각
			{"\uff4bey\u0308.png", true}, // 분해 꼴(비ASCII k - fold 꼴로만 걸린다)
			{".env.png", true},           // 숨김
			{"같은 sha 는 한 번", false},      // 손으로 적은 이름(확장자 없음)
			{"", false},                  // 이름 없는 줄
		}
		var body []string
		var want []AttachmentRefusal
		for i, l := range lines {
			sha := attSHA(300 + i)
			putAtt(t, s, devA, sha, 10)
			line := "그림: att:sha256:" + sha
			if l.name != "" {
				line += " " + l.name
			}
			body = append(body, line)
			if l.denied {
				want = append(want, AttachmentRefusal{SHA: sha, Code: RefDeniedName})
			}
		}
		text := strings.Join(body, "\n")
		rep, err := addItemAs(t, s, devA, "p", "names", text)
		if err != nil {
			t.Fatal(err)
		}
		seen, added, refused := rep.Snapshot()
		if !seen || added != len(lines)-len(want) || !slices.Equal(refused, want) {
			t.Fatalf("결과 = %v %d %+v, 바람 거절 %+v", seen, added, refused, want)
		}
		for i, l := range lines {
			if n := refCount(t, s, attSHA(300+i)); (n == 0) != l.denied {
				t.Errorf("%q: 참조 %d 행", l.name, n)
			}
		}
		if it, err := s.GetItem(context.Background(), "p", "names"); err != nil || it.Body != text {
			t.Fatalf("본문이 그대로 서지 않았다: %v", err)
		}
		ctx, rep := WithAttachmentReport(as(devA))
		if err := s.Tx(ctx, func(x *Tx) error { return x.RefillAttachmentRefs("p", "names", "") }); err != nil {
			t.Fatal(err)
		}
		if _, added, refused := rep.Snapshot(); added != len(lines)-len(want) || !slices.Equal(refused, want) {
			t.Fatalf("다시 채우기 = %d %+v", added, refused)
		}
		for i, l := range lines {
			if l.denied && refCount(t, s, attSHA(300+i)) != 0 {
				t.Errorf("%q: 다시 채우기가 참조를 만들었다", l.name)
			}
		}
	})
}

// TestDeniedNameIsPerLineBeforeMerge 는 이름 판정이 줄마다, sha 합치기 · 볼륨 · 계정 종류보다 먼저인지 잠근다: 같은 sha 를 거절명 · 정상명
// 두 줄이 적으면 어느 순서든 정상 줄은 참조가 되고 거절도 알린다. 표시명 200 룬 뒤에 숨은 낱말 · 끝 구분자도 원문 밑이름으로 걸린다.
// 볼륨이 멈춘 서버 · 계정 없는 주체에서도 거절명 줄은 denied_name 이다(그 답이 첨부 존재 · 소유를 안 알린다).
func TestDeniedNameIsPerLineBeforeMerge(t *testing.T) {
	onLedger(t, func(t *testing.T, s *Store) {
		attLedger(t, s)
		ref := func(sha, name string) string { return "그림: att:sha256:" + sha + " " + name }
		for i, order := range [][2]string{{"id_rsa.png", "화면.png"}, {"화면.png", "id_rsa.png"}} {
			sha := attSHA(400 + i)
			putAtt(t, s, devA, sha, 10)
			rep, err := addItemAs(t, s, devA, "p", fmt.Sprintf("dup%d", i), ref(sha, order[0])+"\n"+ref(sha, order[1]))
			if err != nil {
				t.Fatal(err)
			}
			_, added, refused := rep.Snapshot()
			if added != 1 || !slices.Equal(refused, []AttachmentRefusal{{sha, RefDeniedName}}) || refCount(t, s, sha) != 1 {
				t.Fatalf("%v: 결과 %d %+v (행 %d)", order, added, refused, refCount(t, s, sha))
			}
			name := ""
			if err := s.db.QueryRow(`SELECT name FROM attachment_ref WHERE sha256 = $1`, sha).Scan(&name); err != nil || name != "화면.png" {
				t.Fatalf("%v: 참조 이름 %q %v", order, name, err)
			}
		}
		long, trail := attSHA(410), attSHA(411)
		putAtt(t, s, devA, long, 10)
		putAtt(t, s, devA, trail, 10)
		rep, _ := addItemAs(t, s, devA, "p", "edge", ref(long, strings.Repeat("가", board.AttachmentNameMax)+"id_rsa.png")+"\n"+ref(trail, "a/key.png/"))
		if _, added, refused := rep.Snapshot(); added != 0 || !slices.Equal(refused, []AttachmentRefusal{{long, RefDeniedName}, {trail, RefDeniedName}}) {
			t.Fatalf("경계 이름 결과 %d %+v", added, refused)
		}

		ok, bad := attSHA(420), attSHA(421)
		putAtt(t, s, devA, ok, 10)
		putAtt(t, s, devA, bad, 10)
		body := ref(ok, "화면.png") + "\n" + ref(bad, "id_rsa.png")
		shared := auth.Principal{Kind: auth.KindShared, Role: auth.RoleAdmin}
		rep, _ = addItemAs(t, s, shared, "p", "shared-names", body)
		if _, _, refused := rep.Snapshot(); !slices.Equal(refused, []AttachmentRefusal{{ok, RefAccountRequired}, {bad, RefDeniedName}}) {
			t.Fatalf("계정 없는 쓰기 결과 %+v", refused)
		}
		s.SetAttachmentGate(func() string { return "attachment_store_mismatch" })
		rep, _ = addItemAs(t, s, devA, "p", "gated-names", body)
		if _, _, refused := rep.Snapshot(); !slices.Equal(refused, []AttachmentRefusal{{ok, RefStoreUnavailable}, {bad, RefDeniedName}}) {
			t.Fatalf("멈춘 볼륨 결과 %+v", refused)
		}
	})
}
