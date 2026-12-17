package store

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
)

// 부모 쓰기(Tx.SetParent) · 선행 추가 · 이동 · 항목 지우기 · 프로젝트 지우기의 부모 규칙 시험이다. 쓰는 시험은 끝에 parentPairFaults
// (item_parent_schema_test.go)로 실제 행의 짝 규칙을 잰다.

func iref(p, i string) *model.ItemRef { return &model.ItemRef{Project: p, Item: i} }

// parentLedger 는 워크스페이스(루트 a, 멤버 b · c)와 밖 프로젝트 z 를 깐 원장이다.
func parentLedger(t *testing.T) *Store {
	t.Helper()
	s := newStore(t)
	for _, p := range []string{"a", "b", "c", "z"} {
		seed(t, s, p)
	}
	if err := s.ReplaceWorkspaceMembers(context.Background(), "a",
		[]model.WorkspaceMember{{Project: "b", Path: "b"}, {Project: "c", Path: "c"}}, time.Now()); err != nil {
		t.Fatal(err)
	}
	return s
}

func setParent(s *Store, w ParentWrite) (ParentResult, error) {
	if w.Via == "" {
		w.Via = "cli"
	}
	var res ParentResult
	err := s.Tx(context.Background(), func(t *Tx) error {
		var err error
		res, err = t.SetParent(w)
		return err
	})
	return res, err
}

func mustParent(t *testing.T, s *Store, child, parent *model.ItemRef) ParentResult {
	t.Helper()
	res, err := setParent(s, ParentWrite{Child: *child, Parent: parent})
	if err != nil {
		t.Fatalf("부모 쓰기 %v → %v: %v", child, parent, err)
	}
	return res
}

func parentEvents(t *testing.T, s *Store) int64 {
	return pgCount(t, s, `SELECT count(*) FROM event WHERE kind = 'item.parent'`)
}

func closeItem(t *testing.T, s *Store, project, id string) {
	pgExec(t, s, `UPDATE item SET state = 'done', closed_at = ? WHERE project = ? AND id = ?`, fmtTime(time.Now()), project, id)
}

func noFaults(t *testing.T, s *Store) {
	t.Helper()
	if f := parentPairFaults(t, s); len(f) != 0 {
		t.Fatalf("짝 규칙 위반: %q", f)
	}
}

// 같은 프로젝트 부모는 부모 프로젝트 NULL, 멤버 부모는 명시, 같은 부모 다시 · 떼기 두 번은 쓰기 · 이벤트 0, 읽기(GetItem)는 늘 채운
// 좌표다. 이벤트는 바뀐 때마다 하나이고 before 를 그대로 싣는다.
func TestSetParentWritesCanonicalCellsAndOneEventPerChange(t *testing.T) {
	s := parentLedger(t)
	ctx := context.Background()
	for _, at := range [][2]string{{"a", "kid"}, {"a", "root"}, {"b", "far"}} {
		mustItem(t, s, at[0], at[1])
	}
	closeItem(t, s, "a", "kid") // 닫힌 자식도 받는다
	res := mustParent(t, s, iref("a", "kid"), iref("a", "root"))
	if res.Unchanged || res.Before != nil || !model.SameRef(res.After, iref("a", "root")) {
		t.Fatalf("첫 쓰기 결과 %+v", res)
	}
	if got := parentCells(t, s); !slices.Contains(got, "a/kid <null> root") {
		t.Fatalf("같은 프로젝트 부모의 칸: %q", got)
	}
	if n := parentEvents(t, s); n != 1 {
		t.Fatalf("이벤트 %d", n)
	}
	if res := mustParent(t, s, iref("a", "kid"), iref("a", "root")); !res.Unchanged || parentEvents(t, s) != 1 {
		t.Fatalf("같은 부모 다시: %+v 이벤트 %d", res, parentEvents(t, s))
	}
	res = mustParent(t, s, iref("a", "kid"), iref("b", "far"))
	if !model.SameRef(res.Before, iref("a", "root")) || !slices.Contains(parentCells(t, s), "a/kid b far") {
		t.Fatalf("멤버 부모: %+v %q", res, parentCells(t, s))
	}
	it, err := s.GetItem(ctx, "a", "kid")
	if err != nil || !model.SameRef(it.Parent, iref("b", "far")) {
		t.Fatalf("읽기 %v %v", it.Parent, err)
	}
	var payload string
	if err := s.db.QueryRow(`SELECT payload FROM event WHERE kind = 'item.parent' ORDER BY id DESC LIMIT 1`).Scan(&payload); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"before":{"project":"a","item":"root"}`, `"after":{"project":"b","item":"far"}`, `"via":"cli"`, `"item":"kid"`} {
		if !strings.Contains(payload, want) {
			t.Errorf("payload %s 에 %s 가 없다", payload, want)
		}
	}
	res = mustParent(t, s, iref("a", "kid"), nil)
	if res.Unchanged || res.After != nil || !slices.Contains(parentCells(t, s), "a/kid <null> <null>") {
		t.Fatalf("떼기 %+v %q", res, parentCells(t, s))
	}
	if res := mustParent(t, s, iref("a", "kid"), nil); !res.Unchanged || parentEvents(t, s) != 3 {
		t.Fatalf("떼기 두 번: %+v 이벤트 %d", res, parentEvents(t, s))
	}
	if it, _ := s.GetItem(ctx, "a", "root"); it.Parent != nil {
		t.Fatalf("부모 없는 항목의 Parent: %v", it.Parent)
	}
	noFaults(t, s)
}

// 판정 표의 거절은 원장 변화 0 이다(칸 · 이벤트). 거절은 *judge.ParentRefusal 이고 코드는 표 그대로다.
func TestSetParentRefusalsChangeNothing(t *testing.T) {
	s := parentLedger(t)
	for _, at := range [][2]string{{"a", "c1"}, {"a", "r"}, {"a", "sib"}, {"a", "lone"}, {"z", "out"}, {"a", "mid"}, {"a", "leaf"}, {"a", "top"}} {
		mustItem(t, s, at[0], at[1])
	}
	mustParent(t, s, iref("a", "sib"), iref("a", "r"))
	mustParent(t, s, iref("a", "leaf"), iref("a", "lone"))
	// 원장이 이미 깊이 2 인 사슬(배포 전 · 손 쓰기를 흉내 - SQL 로 직접): mid → top, top → r 이 아니라 mid 의 부모 top 에게 또 부모.
	pgExec(t, s, `UPDATE item SET parent_id = 'top' WHERE project = 'a' AND id = 'mid'`)
	pgExec(t, s, `UPDATE item SET parent_id = 'lone' WHERE project = 'a' AND id = 'top'`)
	if err := s.Tx(context.Background(), func(t *Tx) error { return t.AddAfter("a", "c1", model.After{Item: "r"}) }); err != nil {
		t.Fatal(err)
	}
	cells, events := parentCells(t, s), parentEvents(t, s)
	for _, c := range []struct {
		name          string
		child, parent *model.ItemRef
		code          string
	}{
		{"자식 없음", iref("a", "nope"), iref("a", "r"), judge.CodeItemMissing},
		{"부모 없음", iref("a", "c1"), iref("a", "nope"), judge.CodeParentMissing},
		{"밖 프로젝트", iref("a", "c1"), iref("z", "out"), judge.CodeParentOutside},
		{"자기 자신", iref("a", "c1"), iref("a", "c1"), judge.CodeParentSelf},
		{"자식 있는 항목을 자식으로", iref("a", "lone"), iref("a", "r"), judge.CodeChildHasChildren},
		{"열린 부모를 선행으로", iref("a", "c1"), iref("a", "r"), judge.CodeChildAfterParent},
		{"형제로 펴진 뿌리를 선행으로", iref("a", "c1"), iref("a", "sib"), judge.CodeChildAfterParent},
		{"깊이 2 사슬", iref("a", "lone"), iref("a", "mid"), judge.CodeParentNotRoot},
	} {
		_, err := setParent(s, ParentWrite{Child: *c.child, Parent: c.parent})
		var r *judge.ParentRefusal
		if !errors.As(err, &r) || r.Code != c.code {
			t.Errorf("%s: %v (기대 %s)", c.name, err, c.code)
		}
	}
	closeItem(t, s, "a", "r") // 닫힌 부모도 선행이면 거절(상태 무관)
	if _, err := setParent(s, ParentWrite{Child: *iref("a", "c1"), Parent: iref("a", "r")}); !isParentCode(err, judge.CodeChildAfterParent) {
		t.Errorf("닫힌 부모를 선행으로: %v", err)
	}
	if got := parentCells(t, s); !slices.Equal(got, cells) || parentEvents(t, s) != events {
		t.Fatalf("거절이 원장을 바꿨다: %q → %q", cells, got)
	}
}

func isParentCode(err error, code string) bool {
	var r *judge.ParentRefusal
	return errors.As(err, &r) && r.Code == code
}

// isParentRefusal 은 err 사슬에 *judge.ParentRefusal 이 하나라도 있나다(코드 무관 - 「업무 거절이 아니다」를 단정하는 자리가 쓴다).
func isParentRefusal(err error) bool {
	var r *judge.ParentRefusal
	return errors.As(err, &r)
}

// 순환 시도: A→B 뒤 B→A 는 parent_self(B 의 요청 부모 A 가 B 로 펴진다). 펴기는 flattened_from 을 결과 · 이벤트에 싣고, 형제 선행은 받는다.
func TestSetParentCycleAndFlatten(t *testing.T) {
	s := parentLedger(t)
	for _, id := range []string{"A", "B", "sib", "n"} {
		mustItem(t, s, "a", id)
	}
	mustParent(t, s, iref("a", "A"), iref("a", "B"))
	if _, err := setParent(s, ParentWrite{Child: *iref("a", "B"), Parent: iref("a", "A")}); !isParentCode(err, judge.CodeParentSelf) {
		t.Fatalf("B→A: %v", err)
	}
	mustParent(t, s, iref("a", "sib"), iref("a", "B"))
	if err := s.Tx(context.Background(), func(t *Tx) error { return t.AddAfter("a", "n", model.After{Item: "sib"}) }); err != nil {
		t.Fatal(err)
	}
	res := mustParent(t, s, iref("a", "n"), iref("a", "sib")) // 형제 sib 를 선행으로 건 채 sib 밑으로 → B 로 펴진다
	if !model.SameRef(res.After, iref("a", "B")) || !model.SameRef(res.FlattenedFrom, iref("a", "sib")) {
		t.Fatalf("펴기 %+v", res)
	}
	if n := pgCount(t, s, `SELECT count(*) FROM event WHERE kind = 'item.parent' AND payload LIKE '%"flattened_from":{"project":"a","item":"sib"}%'`); n != 1 {
		t.Fatalf("펴기 이벤트 %d", n)
	}
	noFaults(t, s)
}

// 반쪽 행(부모 id NULL 인데 부모 프로젝트만)과 자기 프로젝트 명시 행은 떼기 · 같은 부모 쓰기가 unchanged 가 아니라 정규 표기로 다시
// 쓴다 - 내림 거절이 안내하는 `fd parent <항목> --none` 이 반쪽 행에서도 길이 된다.
func TestSetParentNormalizesHalfAndSelfProjectRows(t *testing.T) {
	s := parentLedger(t)
	for _, id := range []string{"half", "selfp", "r"} {
		mustItem(t, s, "a", id)
	}
	pgExec(t, s, `UPDATE item SET parent_project = 'b' WHERE project = 'a' AND id = 'half'`)
	pgExec(t, s, `UPDATE item SET parent_project = 'a', parent_id = 'r' WHERE project = 'a' AND id = 'selfp'`)
	if res := mustParent(t, s, iref("a", "half"), nil); res.Unchanged {
		t.Fatal("반쪽 행 떼기가 unchanged")
	}
	if res := mustParent(t, s, iref("a", "selfp"), iref("a", "r")); res.Unchanged || res.Before == nil {
		t.Fatalf("자기 프로젝트 명시 행: %+v", res)
	}
	if got := parentCells(t, s); !slices.Contains(got, "a/half <null> <null>") || !slices.Contains(got, "a/selfp <null> r") {
		t.Fatalf("정규화 뒤 칸 %q", got)
	}
	noFaults(t, s)
}

// 쓰는 쪽 관문: 주체 철회는 auth.ErrActorGone 그대로(업무 거절로 안 바뀐다), 없는 세션 404, 세션 몫 인가 거절은 그 오류 그대로, 세션이
// 자식 프로젝트에 안 닿으면 ParentGateError, 인가 함수 없는 세션 쓰기는 오류. 모두 원장 변화 0.
func TestSetParentWriterGate(t *testing.T) {
	s := parentLedger(t)
	mustItem(t, s, "a", "kid")
	mustItem(t, s, "a", "root")
	inWS, outWS := mustSession(t, s, "b", "cc1"), mustSession(t, s, "z", "cc2")
	allow := func(auth.Principal, model.Session) error { return nil }
	deny := errors.New("세션 몫 아님")
	before := parentCells(t, s)
	w := ParentWrite{Child: *iref("a", "kid"), Parent: iref("a", "root")}

	gone := w
	gone.Actor = Actor{Principal: auth.Principal{Kind: auth.KindDevice, AccountID: "ghost", MachineID: "m1"}}
	if _, err := setParent(s, gone); !errors.Is(err, auth.ErrActorGone) || isParentRefusal(err) {
		t.Errorf("철회된 주체: %v", err)
	}
	missing := w
	missing.SessionID, missing.SessionPermit = "no-such", allow
	if _, err := setParent(s, missing); !errors.Is(err, ErrNotFound) {
		t.Errorf("없는 세션: %v", err)
	}
	notYours := w
	notYours.SessionID, notYours.SessionPermit = inWS.ID, func(auth.Principal, model.Session) error { return deny }
	if _, err := setParent(s, notYours); !errors.Is(err, deny) {
		t.Errorf("남의 세션: %v", err)
	}
	scope := w
	scope.SessionID, scope.SessionPermit = outWS.ID, allow
	var gate *ParentGateError
	if _, err := setParent(s, scope); !errors.As(err, &gate) || gate.Code != CodeSessionScope {
		t.Errorf("범위 밖 세션: %v", err)
	}
	noPermit := w
	noPermit.SessionID = inWS.ID
	if _, err := setParent(s, noPermit); err == nil {
		t.Error("인가 함수 없는 세션 쓰기가 통과했다")
	}
	if got := parentCells(t, s); !slices.Equal(got, before) || parentEvents(t, s) != 0 {
		t.Fatalf("관문 거절이 원장을 바꿨다: %q", got)
	}
	ok := w
	ok.SessionID, ok.SessionPermit, ok.Via = inWS.ID, allow, "session"
	if _, err := setParent(s, ok); err != nil {
		t.Fatalf("같은 워크스페이스 세션: %v", err)
	}
	if n := pgCount(t, s, `SELECT count(*) FROM event WHERE kind = 'item.parent' AND session_id = ?`, inWS.ID); n != 1 {
		t.Fatalf("세션 이벤트 %d", n)
	}
	noFaults(t, s)
}

// 경합: 첫 Tx 가 A→B 를 쓰고 잠금을 쥔 동안 둘째 Tx(B→A)는 잠금을 기다리고, 첫째가 커밋한 뒤 다시 읽어 parent_self 로 거절한다 -
// 깊이 2 · 순환 행 0.
func TestSetParentRaceRereadsUnderLock(t *testing.T) {
	s := parentLedger(t)
	mustItem(t, s, "a", "A")
	mustItem(t, s, "a", "B")
	h := hold(t, s.Tx, func(t *Tx) error {
		_, err := t.SetParent(ParentWrite{Child: *iref("a", "A"), Parent: iref("a", "B"), Via: "cli"})
		return err
	})
	done := make(chan error, 1)
	go func() {
		_, err := setParent(s, ParentWrite{Child: *iref("a", "B"), Parent: iref("a", "A")})
		done <- err
	}()
	if finished, err := finishedOr(t, "둘째 부모 쓰기가 잠금을 기다림", done, advisoryWaiter(t, s)); finished {
		t.Fatalf("첫째가 잠금을 쥔 동안 끝났다: %v", err)
	}
	h.finish(t)
	if err := <-done; !isParentCode(err, judge.CodeParentSelf) {
		t.Fatalf("둘째: %v", err)
	}
	noFaults(t, s)
}

// 선행 추가(INSERT 자리 하나)도 부모 판정을 지난다: 자식이 자기 부모(전체 좌표)를 선행으로 걸면 거절, 다른 프로젝트의 같은 id 와 형제는 받는다.
func TestAddAfterRefusesParentEdge(t *testing.T) {
	s := parentLedger(t)
	for _, at := range [][2]string{{"a", "kid"}, {"a", "root"}, {"a", "sib"}, {"b", "root"}} {
		mustItem(t, s, at[0], at[1])
	}
	mustParent(t, s, iref("a", "kid"), iref("a", "root"))
	mustParent(t, s, iref("a", "sib"), iref("a", "root"))
	add := func(a model.After) error {
		return s.Tx(context.Background(), func(t *Tx) error { return t.AddAfter("a", "kid", a) })
	}
	if err := add(model.After{Item: "root"}); !isParentCode(err, judge.CodeChildAfterParent) {
		t.Fatalf("부모 선행: %v", err)
	}
	if err := add(model.After{Item: "root", Project: "a"}); !isParentCode(err, judge.CodeChildAfterParent) {
		t.Fatalf("명시 프로젝트 부모 선행: %v", err)
	}
	if err := add(model.After{Item: "root", Project: "b"}); err != nil {
		t.Fatalf("다른 프로젝트 같은 id: %v", err)
	}
	if err := add(model.After{Item: "sib"}); err != nil {
		t.Fatalf("형제: %v", err)
	}
	if n := pgCount(t, s, `SELECT count(*) FROM item_after WHERE project = 'a' AND item_id = 'kid'`); n != 2 {
		t.Fatalf("선행 행 %d", n)
	}
}

func moveItem(s *Store, project, id, to string) error {
	_, err := s.MoveItem(context.Background(), MoveWrite{Project: project, ItemID: id, To: to})
	return err
}

// 이동은 전체 좌표를 지킨다: 옮긴 카드의 같은 프로젝트 부모는 명시로, 옛 프로젝트 자식(NULL)은 새 프로젝트 명시로, 셋째 프로젝트의
// 명시 자식은 새 프로젝트로, 대상 프로젝트의 명시 자식은 NULL 로 다시 적는다(RewriteDepProject 처럼 옛 프로젝트의 NULL 만 보지 않는다).
func TestMoveItemRewritesParentsBothWays(t *testing.T) {
	s := parentLedger(t)
	for _, at := range [][2]string{{"a", "x"}, {"a", "k1"}, {"b", "k2"}, {"c", "k3"}, {"a", "y"}, {"a", "r"}} {
		mustItem(t, s, at[0], at[1])
	}
	closeItem(t, s, "c", "k3") // 닫힌 자식도 따라온다
	for _, k := range []*model.ItemRef{iref("a", "k1"), iref("b", "k2"), iref("c", "k3")} {
		mustParent(t, s, k, iref("a", "x"))
	}
	mustParent(t, s, iref("a", "y"), iref("a", "r"))
	if err := moveItem(s, "a", "x", "b"); err != nil {
		t.Fatal(err)
	}
	if err := moveItem(s, "a", "y", "c"); err != nil {
		t.Fatal(err)
	}
	got := parentCells(t, s)
	for _, want := range []string{"a/k1 b x", "b/k2 <null> x", "c/k3 b x", "c/y a r"} {
		if !slices.Contains(got, want) {
			t.Errorf("이동 뒤 칸에 %s 가 없다: %q", want, got)
		}
	}
	if n := pgCount(t, s, `SELECT count(*) FROM event WHERE kind = 'item.move' AND payload LIKE '%"children_rewritten":3%'`); n != 1 {
		t.Errorf("이동 기록의 다시 쓴 자식 수: %d", n)
	}
	noFaults(t, s)
}

// 이동 거절은 원장 변화 0 이다: 부모가 대상 쪽 워크스페이스 밖 · 자식 쪽에서 대상이 밖 · 부모 있는 카드에 대상 쪽 낡은 참조가 붙음.
func TestMoveItemRefusesBrokenParents(t *testing.T) {
	s := parentLedger(t)
	seed(t, s, "y") // 워크스페이스 아닌 프로젝트 둘(z · y)
	for _, at := range [][2]string{{"a", "x"}, {"a", "r"}, {"z", "zk"}, {"a", "w"}, {"a", "v"}} {
		mustItem(t, s, at[0], at[1])
	}
	mustParent(t, s, iref("a", "x"), iref("a", "r"))
	// 워크스페이스 밖 프로젝트 z 의 자식이 a/w 를 가리키는 꼴(배포 전 손 쓰기 흉내 - 판정을 안 지난 행)
	pgExec(t, s, `UPDATE item SET parent_project = 'a', parent_id = 'w' WHERE project = 'z' AND id = 'zk'`)
	// 대상 b 에서 b/v 를 가리키던 낡은 참조(이미 고아)
	mustItem(t, s, "b", "old")
	pgExec(t, s, `UPDATE item SET parent_id = 'v' WHERE project = 'b' AND id = 'old'`)
	mustParent(t, s, iref("a", "v"), iref("a", "r"))
	cells := parentCells(t, s)
	for _, c := range []struct {
		name, id, to, code string
	}{
		{"부모가 밖", "x", "z", judge.CodeMoveParentScope},
		{"자식 쪽에서 밖", "w", "b", judge.CodeMoveChildScope},
		{"부모 있는 카드에 낡은 참조", "v", "b", judge.CodeMoveDepth},
	} {
		if err := moveItem(s, "a", c.id, c.to); !isParentCode(err, c.code) {
			t.Errorf("%s: %v", c.name, err)
		}
	}
	if got := parentCells(t, s); !slices.Equal(got, cells) {
		t.Fatalf("이동 거절이 원장을 바꿨다: %q → %q", cells, got)
	}
	if n := pgCount(t, s, `SELECT count(*) FROM item WHERE project = 'a' AND id IN ('x', 'w', 'v')`); n != 3 {
		t.Fatalf("거절된 항목이 옮겨졌다: a 에 %d", n)
	}
}

// moveLedger 는 이동 거절의 「원장 변화 0」을 재는 자리다: 항목 위치 · 부모 칸, 선행 행(dep_project 까지), 이벤트 수(item.parent ·
// item.move).
func moveLedger(t *testing.T, s *Store) []string {
	t.Helper()
	out := parentCells(t, s)
	rows, err := s.db.Query(`SELECT project || '/' || item_id || ' after ' || COALESCE(dep_project, '<null>') || '/' || COALESCE(dep_item, '')
		FROM item_after ORDER BY 1`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var r string
		if err := rows.Scan(&r); err != nil {
			t.Fatal(err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	n := pgCount(t, s, `SELECT count(*) FROM event WHERE kind IN ('item.parent', 'item.move')`)
	return append(out, fmt.Sprintf("events %d", n))
}

func moveAs(s *Store, w MoveWrite) error {
	_, err := s.MoveItem(context.Background(), w)
	return err
}

// 결정 3 을 이동 뒤 전체 좌표로 다시 잰다(동명 id 와 매달린 선행): 따라올 자식의 같은 프로젝트(아직 없는) 선행이 이동 뒤 새 부모 좌표가
// 되면 child_after_parent 409, 원장 변화 0. 옮길 카드 자신의 같은 프로젝트 선행은 이동 뒤에도 옛 좌표를 가리키므로(judge.OwnAfterOnMove)
// 대상 프로젝트의 동명 부모와 부딪히지 않는다 - 받는다.
func TestMoveItemRefusesChildWaitingOnParentAfterMove(t *testing.T) {
	s := parentLedger(t)
	for _, at := range [][2]string{{"a", "x"}, {"a", "r"}, {"b", "r"}, {"a", "y"}, {"b", "c"}} {
		mustItem(t, s, at[0], at[1])
	}
	// ① a/x 의 부모 b/r, 선행 r(같은 프로젝트 - a/r): 형제가 아닌 남이다.
	mustParent(t, s, iref("a", "x"), iref("b", "r"))
	if err := s.Tx(context.Background(), func(t *Tx) error { return t.AddAfter("a", "x", model.After{Item: "r"}) }); err != nil {
		t.Fatal(err)
	}
	// ② b/c 의 부모 a/y, 선행 y(같은 프로젝트 - 아직 없는 b/y, 매달린 선행).
	pgExec(t, s, `INSERT INTO item_after(project, item_id, dep_item) VALUES ('b', 'c', 'y')`)
	mustParent(t, s, iref("b", "c"), iref("a", "y"))
	before := moveLedger(t, s)
	if err := moveItem(s, "a", "y", "b"); !isParentCode(err, judge.CodeChildAfterParent) {
		t.Errorf("꼴 ②(따라올 자식의 선행): %v", err)
	}
	if got := moveLedger(t, s); !slices.Equal(got, before) {
		t.Fatalf("이동 거절이 원장을 바꿨다: %q → %q", before, got)
	}
	if err := moveItem(s, "a", "x", "b"); err != nil {
		t.Fatalf("꼴 ①(옮길 카드의 같은 프로젝트 선행)은 받아야 한다: %v", err)
	}
	if n := pgCount(t, s, `SELECT COUNT(*) FROM item_after WHERE project = 'b' AND item_id = 'x' AND dep_item = 'r' AND dep_project = 'a'`); n != 1 {
		t.Fatalf("옮긴 카드의 선행이 a/r 을 가리키는 행 %d건(1건)", n)
	}
	noFaults(t, s)
}

// 대상 좌표: 이미 있으면 부모 판정 전에 id 충돌(이동 거절 꼴, 부모 거절 아님), 없으면 그 좌표를 가리키던 낡은 참조가 따라오는 자식과
// 똑같이 범위를 받는다(워크스페이스 밖 z/k → b/x 이면 a/x 를 b 로 옮기지 않는다). 모두 원장 변화 0.
func TestMoveItemTargetCoordinate(t *testing.T) {
	s := parentLedger(t)
	mustItem(t, s, "a", "x")
	mustItem(t, s, "z", "k")
	pgExec(t, s, `UPDATE item SET parent_project = 'b', parent_id = 'x' WHERE project = 'z' AND id = 'k'`)
	before := moveLedger(t, s)
	if err := moveItem(s, "a", "x", "b"); !isParentCode(err, judge.CodeMoveChildScope) {
		t.Errorf("밖의 낡은 참조가 붙음: %v", err)
	}
	if got := moveLedger(t, s); !slices.Equal(got, before) {
		t.Fatalf("이동 거절이 원장을 바꿨다: %q → %q", before, got)
	}
	mustItem(t, s, "b", "x")
	before = moveLedger(t, s)
	err := moveItem(s, "a", "x", "b")
	var refused *MoveRefusedError
	var pr *judge.ParentRefusal
	if !errors.As(err, &refused) || errors.As(err, &pr) || refused.Code != MoveCodeIDTaken || !strings.Contains(refused.Reason, "id 충돌") {
		t.Errorf("대상에 같은 id: %v", err)
	}
	if got := moveLedger(t, s); !slices.Equal(got, before) {
		t.Fatalf("id 충돌 거절이 원장을 바꿨다: %q → %q", before, got)
	}
}

// 이동이 자식의 부모 좌표를 다시 쓰면 자식마다 item.parent(via move, 전체 좌표 before · after)를 같은 Tx 에 하나씩 남긴다 - 따라온
// 자식(옛 좌표 → 새 좌표)과 붙은 낡은 참조(대상 좌표 그대로, 살아난 관계). item.move 의 셈은 그대로다.
func TestMoveItemLogsParentEventPerChild(t *testing.T) {
	s := parentLedger(t)
	for _, at := range [][2]string{{"a", "x"}, {"c", "k"}, {"b", "o"}} {
		mustItem(t, s, at[0], at[1])
	}
	mustParent(t, s, iref("c", "k"), iref("a", "x"))
	pgExec(t, s, `UPDATE item SET parent_id = 'x' WHERE project = 'b' AND id = 'o'`) // b/x 를 가리키던 낡은 참조
	events := parentEvents(t, s)
	if err := moveItem(s, "a", "x", "b"); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ project, item, before string }{
		{"c", "k", `"before":{"project":"a","item":"x"}`},
		{"b", "o", `"before":{"project":"b","item":"x"}`},
	} {
		n := pgCount(t, s, `SELECT count(*) FROM event WHERE kind = 'item.parent' AND project = ? AND payload LIKE ? AND payload LIKE ?
			AND payload LIKE '%"via":"move"%' AND payload LIKE '%"after":{"project":"b","item":"x"}%'`,
			c.project, `%"item":"`+c.item+`"%`, "%"+c.before+"%")
		if n != 1 {
			t.Errorf("%s/%s 의 이동 부모 기록 %d", c.project, c.item, n)
		}
	}
	if got := parentEvents(t, s) - events; got != 2 {
		t.Errorf("이동이 남긴 부모 기록 %d(2 기대)", got)
	}
	if n := pgCount(t, s, `SELECT count(*) FROM event WHERE kind = 'item.move'
		AND payload LIKE '%"children_rewritten":1%' AND payload LIKE '%"children_adopted":1%'`); n != 1 {
		t.Errorf("이동 기록의 셈 %d", n)
	}
	got := parentCells(t, s)
	for _, want := range []string{"c/k b x", "b/o <null> x"} {
		if !slices.Contains(got, want) {
			t.Errorf("이동 뒤 칸에 %s 가 없다: %q", want, got)
		}
	}
	noFaults(t, s)
}

// 이동의 쓰는 쪽 관문은 SetParent 와 같은 함수(parentWriteGate)로 잠금 안에서 다시 잰다: 앞 검사 뒤 주체가 꺼지면(실제 두 Tx - 끄기가
// 잠금을 쥔 동안 이동이 기다린다) ErrActorGone, 세션 몫 인가 거절은 그 오류 그대로, 세션이 부모 칸을 다시 쓸 자식의 프로젝트에 안
// 닿으면 session_scope. 모두 원장 변화 0(항목 위치 · 부모 칸 · 선행 · 이벤트).
func TestMoveItemRechecksWriterGateInTx(t *testing.T) {
	s := parentLedger(t)
	addAccount(t, s, "kim", auth.RoleMember)
	mustItem(t, s, "a", "x")
	mustItem(t, s, "c", "k")
	mustParent(t, s, iref("c", "k"), iref("a", "x"))
	allow := func(auth.Principal, model.Session) error { return nil }
	deny := errors.New("세션 몫 아님")
	inWS, outWS := mustSession(t, s, "a", "cc1"), mustSession(t, s, "z", "cc2")
	w := MoveWrite{Project: "a", ItemID: "x", To: "b"}
	before := moveLedger(t, s)

	h := hold(t, s.Tx, func(x *Tx) error {
		_, err := x.tx.ExecContext(x.ctx, `UPDATE account SET disabled_at = ? WHERE id = 'kim'`, fmtTime(time.Now()))
		return err
	})
	done := make(chan error, 1)
	go func() {
		gone := w
		gone.Actor = AccountActor("kim")
		done <- moveAs(s, gone)
	}()
	if finished, err := finishedOr(t, "이동이 잠금을 기다림", done, advisoryWaiter(t, s)); finished {
		t.Fatalf("끄기가 잠금을 쥔 동안 끝났다: %v", err)
	}
	h.finish(t)
	if err := <-done; !errors.Is(err, auth.ErrActorGone) {
		t.Errorf("앞 검사 뒤 꺼진 주체: %v", err)
	}
	notYours := w
	notYours.SessionID, notYours.SessionPermit = inWS.ID, func(auth.Principal, model.Session) error { return deny }
	if err := moveAs(s, notYours); !errors.Is(err, deny) {
		t.Errorf("남의 세션: %v", err)
	}
	scope := w
	scope.SessionID, scope.SessionPermit = outWS.ID, allow
	var gate *ParentGateError
	if err := moveAs(s, scope); !errors.As(err, &gate) || gate.Code != CodeSessionScope || !strings.Contains(gate.Reason, "c/k") {
		t.Errorf("범위 밖 자식: %v", err)
	}
	missing := w
	missing.SessionID, missing.SessionPermit = "no-such", allow
	if err := moveAs(s, missing); !errors.Is(err, ErrNotFound) {
		t.Errorf("없는 세션: %v", err)
	}
	if got := moveLedger(t, s); !slices.Equal(got, before) {
		t.Fatalf("관문 거절이 원장을 바꿨다: %q → %q", before, got)
	}
	ok := w
	ok.SessionID, ok.SessionPermit = inWS.ID, allow
	if err := moveAs(s, ok); err != nil {
		t.Fatalf("같은 워크스페이스 세션: %v", err)
	}
	if n := pgCount(t, s, `SELECT count(*) FROM event WHERE kind = 'item.parent' AND session_id = ? AND payload LIKE '%"via":"move"%'`,
		inWS.ID); n != 1 {
		t.Fatalf("세션 이동 부모 기록 %d", n)
	}
	noFaults(t, s)
}

// 쓰는 쪽 관문의 범위 대상은 이번 이동이 부모 칸을 다시 쓸 행 **전부**다 - 옮길 카드 자신도: 자식 없는 a/C(부모 a/P)를 b 로
// 옮기면 b/C 의 parent_project 가 NULL 에서 a 로 쓰이므로, a · b 워크스페이스 밖 z 의 세션은 session_scope(403)이고 원장 변화 0
// (항목 위치 · 부모 칸 · 선행 · 이벤트). 같은 워크스페이스 세션은 옮긴다.
func TestMoveItemGateCoversMovedCardParentCells(t *testing.T) {
	s := parentLedger(t)
	mustItem(t, s, "a", "C")
	mustItem(t, s, "a", "P")
	mustParent(t, s, iref("a", "C"), iref("a", "P"))
	allow := func(auth.Principal, model.Session) error { return nil }
	inWS, outWS := mustSession(t, s, "a", "cc1"), mustSession(t, s, "z", "cc2")
	before := moveLedger(t, s)
	var gate *ParentGateError
	err := moveAs(s, MoveWrite{Project: "a", ItemID: "C", To: "b", SessionID: outWS.ID, SessionPermit: allow})
	if !errors.As(err, &gate) || gate.Code != CodeSessionScope || gate.Status() != http.StatusForbidden || !strings.Contains(gate.Reason, "b/C") {
		t.Fatalf("밖 세션이 옮길 카드의 부모 칸을 다시 씀: %v", err)
	}
	if got := moveLedger(t, s); !slices.Equal(got, before) {
		t.Fatalf("관문 거절이 원장을 바꿨다: %q → %q", before, got)
	}
	if err := moveAs(s, MoveWrite{Project: "a", ItemID: "C", To: "b", SessionID: inWS.ID, SessionPermit: allow}); err != nil {
		t.Fatalf("같은 워크스페이스 세션: %v", err)
	}
	if got := parentCells(t, s); !slices.Contains(got, "b/C a P") {
		t.Fatalf("옮긴 카드의 부모 칸: %q", got)
	}
	noFaults(t, s)
}

// 자식이 있는 항목(닫힌 자식뿐이어도)은 지우지 않는다. 자식을 떼면 지운다.
func TestDeleteItemRefusesParentWithChildren(t *testing.T) {
	s := parentLedger(t)
	ctx := context.Background()
	mustItem(t, s, "a", "p")
	mustItem(t, s, "b", "k")
	mustParent(t, s, iref("b", "k"), iref("a", "p"))
	closeItem(t, s, "b", "k")
	if err := s.DeleteItem(ctx, "a", "p"); !isParentCode(err, judge.CodeItemHasChildren) {
		t.Fatalf("자식 있는 항목 지우기: %v", err)
	}
	if !slices.Contains(parentCells(t, s), "a/p <null> <null>") {
		t.Fatal("거절된 지우기가 부모를 지웠다")
	}
	mustParent(t, s, iref("b", "k"), nil)
	if err := s.DeleteItem(ctx, "a", "p"); err != nil {
		t.Fatal(err)
	}
	noFaults(t, s)
}

// 프로젝트 지우기: 정상 관계(그 프로젝트에 부모 항목이 있음)는 지우기 거절 · 관계 보존. 이미 고아인 외부 참조(항목 0건 프로젝트를
// 부모 프로젝트로 명시한 남의 행)는 셈 = 비운 수 = item.parent(via project_remove) 수.
func TestRemoveProjectClearsOnlyOrphanParentRefs(t *testing.T) {
	s := parentLedger(t)
	ctx := context.Background()
	seed(t, s, "q")
	if err := s.ReplaceWorkspaceMembers(ctx, "a",
		[]model.WorkspaceMember{{Project: "b", Path: "b"}, {Project: "c", Path: "c"}, {Project: "q", Path: "q"}}, time.Now()); err != nil {
		t.Fatal(err)
	}
	mustItem(t, s, "q", "root")
	mustItem(t, s, "a", "k1")
	mustItem(t, s, "b", "k2")
	mustItem(t, s, "c", "keep")
	mustParent(t, s, iref("a", "k1"), iref("q", "root"))
	var refused *RemovalRefusedError
	if _, err := s.RemoveProject(ctx, "q", Actor{}, At(time.Now())); !errors.As(err, &refused) {
		t.Fatalf("항목 있는 프로젝트 지우기: %v", err)
	}
	if !slices.Contains(parentCells(t, s), "a/k1 q root") {
		t.Fatal("거절된 지우기가 관계를 바꿨다")
	}
	// 고아 셋을 만든다: q 의 항목을 지울 수 있게 손으로(자식 있는 지우기 거절을 지나지 않는 배포 전 꼴). c/half 는 부모 id 가 NULL 인
	// 반쪽 행이다 - 셈 · 비우기에 함께 든다(두 칸을 짝 인코더로 함께 비운다).
	mustItem(t, s, "c", "half")
	pgExec(t, s, `UPDATE item SET parent_project = 'q', parent_id = 'gone' WHERE project = 'b' AND id = 'k2'`)
	pgExec(t, s, `UPDATE item SET parent_project = 'q' WHERE project = 'c' AND id = 'half'`)
	pgExec(t, s, `DELETE FROM item WHERE project = 'q'`)
	counts, err := s.ProjectRefCounts(ctx, "q")
	if err != nil || counts[parentForeignKey] != 3 {
		t.Fatalf("셈 %v %v", counts, err)
	}
	if all, err := s.ProjectRefCountsAll(ctx); err != nil || all["q"][parentForeignKey] != 3 {
		t.Fatalf("전체 셈 %v %v", all["q"], err)
	}
	if p := PlanProjectRemoval(counts); p.Cleared[parentForeignKey] != 3 || len(p.Kept) != 0 && p.Kept[parentForeignKey] != 0 {
		t.Fatalf("나눔 %+v", p)
	}
	events := parentEvents(t, s)
	removed, err := s.RemoveProject(ctx, "q", Actor{}, At(time.Now()))
	if err != nil {
		t.Fatal(err)
	}
	if removed[parentForeignKey] != 3 {
		t.Fatalf("지우기가 낸 셈 %v", removed)
	}
	got := parentCells(t, s)
	for _, want := range []string{"a/k1 <null> <null>", "b/k2 <null> <null>", "c/half <null> <null>", "c/keep <null> <null>"} {
		if !slices.Contains(got, want) {
			t.Fatalf("비운 뒤 칸 %q 에 %s 가 없다", got, want)
		}
	}
	if n := pgCount(t, s, `SELECT count(*) FROM event WHERE kind = 'item.parent' AND payload LIKE '%"via":"project_remove"%'`); n != 3 || parentEvents(t, s)-events != 3 {
		t.Fatalf("비우기 이벤트 %d", n)
	}
	if n := pgCount(t, s, `SELECT count(*) FROM event WHERE kind = 'item.parent' AND project = 'c'
		AND payload LIKE '%"item":"half"%' AND payload LIKE '%"before":null%'`); n != 1 {
		t.Fatalf("반쪽 행의 비우기 기록 %d", n)
	}
	noFaults(t, s)
}

// 워크스페이스 루트(명부를 준다) 지우기: 항목 없는 루트 w 의 멤버 사이 관계 m/C → n/P 는 w 를 지우면 범위 밖이 되므로 지우기를
// project_remove_parent_scope(409)로 거절하고 관계 · 명부 · 프로젝트를 그대로 둔다. 같은 프로젝트 관계와 원장에 없는 부모를 가리키는
// 낡은 참조는 막지 않는다(살아 있는 프로젝트 간 관계만). 관계를 떼면 지운다.
func TestRemoveProjectRefusesRootWhoseRosterHoldsParents(t *testing.T) {
	s := parentLedger(t)
	ctx := context.Background()
	for _, p := range []string{"w", "m", "n"} {
		seed(t, s, p)
	}
	if err := s.ReplaceWorkspaceMembers(ctx, "w",
		[]model.WorkspaceMember{{Project: "m", Path: "m"}, {Project: "n", Path: "n"}}, time.Now()); err != nil {
		t.Fatal(err)
	}
	for _, at := range [][2]string{{"m", "C"}, {"n", "P"}, {"m", "D"}, {"m", "R"}, {"m", "S"}} {
		mustItem(t, s, at[0], at[1])
	}
	mustParent(t, s, iref("m", "C"), iref("n", "P"))
	mustParent(t, s, iref("m", "D"), iref("m", "R"))
	pgExec(t, s, `UPDATE item SET parent_project = 'n', parent_id = 'gone' WHERE project = 'm' AND id = 'S'`)
	cells, events := parentCells(t, s), parentEvents(t, s)
	_, err := s.RemoveProject(ctx, "w", Actor{}, At(time.Now()))
	var r *judge.ParentRefusal
	if !errors.As(err, &r) || r.Code != judge.CodeProjectRemoveScope || r.Status() != 409 || !strings.Contains(r.Reason, "m/C → n/P") ||
		strings.Contains(r.Reason, "m/D") || strings.Contains(r.Reason, "m/S") {
		t.Fatalf("명부를 주는 루트 지우기: %v", err)
	}
	if _, err := s.GetProject(ctx, "w"); err != nil {
		t.Fatalf("거절된 지우기가 프로젝트를 지웠다: %v", err)
	}
	if root, members, err := s.WorkspaceRoster(ctx, "m"); err != nil || root != "w" || len(members) != 2 {
		t.Fatalf("거절된 지우기가 명부를 바꿨다: %q %v %v", root, members, err)
	}
	if got := parentCells(t, s); !slices.Equal(got, cells) || parentEvents(t, s) != events {
		t.Fatalf("거절된 지우기가 관계를 바꿨다: %q → %q", cells, got)
	}
	mustParent(t, s, iref("m", "C"), nil)
	if _, err := s.RemoveProject(ctx, "w", Actor{}, At(time.Now())); err != nil {
		t.Fatalf("관계를 뗀 뒤 지우기: %v", err)
	}
	if got := parentCells(t, s); !slices.Contains(got, "m/D <null> R") {
		t.Fatalf("같은 프로젝트 관계가 바뀌었다: %q", got)
	}
}

// 지우기 전부터 범위 밖이던 관계는 루트 지우기를 막지 않는다: w 명부에서 n 이 먼저 빠져 m/C → n/P 가 이미 밖이면 빈 w 지우기는
// 서고 그 관계는 그대로 남는다(이 지우기가 잃게 하는 관계가 없다).
func TestRemoveProjectIgnoresRelationsAlreadyOutside(t *testing.T) {
	s := parentLedger(t)
	ctx := context.Background()
	for _, p := range []string{"w", "m", "n"} {
		seed(t, s, p)
	}
	if err := s.ReplaceWorkspaceMembers(ctx, "w",
		[]model.WorkspaceMember{{Project: "m", Path: "m"}, {Project: "n", Path: "n"}}, time.Now()); err != nil {
		t.Fatal(err)
	}
	mustItem(t, s, "m", "C")
	mustItem(t, s, "n", "P")
	mustParent(t, s, iref("m", "C"), iref("n", "P"))
	if err := s.ReplaceWorkspaceMembers(ctx, "w", []model.WorkspaceMember{{Project: "m", Path: "m"}}, time.Now()); err != nil {
		t.Fatal(err)
	}
	cells := parentCells(t, s)
	if !slices.Contains(cells, "m/C n P") {
		t.Fatalf("전제: 관계가 없다 %q", cells)
	}
	if _, err := s.RemoveProject(ctx, "w", Actor{}, At(time.Now())); err != nil {
		t.Fatalf("이미 밖이던 관계가 지우기를 막았다: %v", err)
	}
	if _, err := s.GetProject(ctx, "w"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("w 가 안 지워졌다: %v", err)
	}
	if got := parentCells(t, s); !slices.Equal(got, cells) {
		t.Fatalf("지우기가 관계를 바꿨다: %q → %q", cells, got)
	}
}

// 부모 칸 쓰기와 item.parent 는 한 Tx 다: 이벤트 INSERT 가 실패하면(시험 원장에 그 종류만 막는 CHECK) 부모 칸도 되감기고 오류가
// 그대로 올라온다(업무 거절로 바뀌지 않는다).
func TestSetParentRollsBackCellsWhenEventFails(t *testing.T) {
	s := parentLedger(t)
	mustItem(t, s, "a", "kid")
	mustItem(t, s, "a", "root")
	pgExec(t, s, `ALTER TABLE event ADD CONSTRAINT test_no_item_parent CHECK (kind <> 'item.parent')`)
	cells := parentCells(t, s)
	_, err := setParent(s, ParentWrite{Child: *iref("a", "kid"), Parent: iref("a", "root")})
	if err == nil || isParentRefusal(err) || !strings.Contains(err.Error(), "부모 기록 넣기 실패") {
		t.Fatalf("이벤트 실패: %v", err)
	}
	if got := parentCells(t, s); !slices.Equal(got, cells) {
		t.Fatalf("이벤트 실패가 부모 칸을 남겼다: %q → %q", cells, got)
	}
	pgExec(t, s, `ALTER TABLE event DROP CONSTRAINT test_no_item_parent`)
	mustParent(t, s, iref("a", "kid"), iref("a", "root"))
	noFaults(t, s)
}

// 전체 좌표가 아닌 자식 · 부모(프로젝트나 id 가 빔)는 판정 앞에서 parent_bad_ref(400, 쓰는 쪽 거절 - 업무 거절 아님)다. 부모 없음
// 404 로 숨지 않는다. 원장 변화 0.
func TestSetParentRefusesPartialCoordinates(t *testing.T) {
	s := parentLedger(t)
	mustItem(t, s, "a", "kid")
	mustItem(t, s, "a", "root")
	cells := parentCells(t, s)
	for name, w := range map[string]ParentWrite{
		"부모 프로젝트 빔":  {Child: *iref("a", "kid"), Parent: iref("", "root")},
		"부모 id 빔":    {Child: *iref("a", "kid"), Parent: iref("a", "")},
		"자식 프로젝트 빔":  {Child: *iref("", "kid"), Parent: iref("a", "root")},
		"자식 떼기 빈 id": {Child: *iref("a", "")},
	} {
		_, err := setParent(s, w)
		var gate *ParentGateError
		if !errors.As(err, &gate) || gate.Code != CodeParentBadRef || gate.Status() != 400 || isParentRefusal(err) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if got := parentCells(t, s); !slices.Equal(got, cells) || parentEvents(t, s) != 0 {
		t.Fatalf("좌표 거절이 원장을 바꿨다: %q", got)
	}
}

// 부모 칸을 쓰는 문장 · item.parent 리터럴은 store 소스에서 item_parent.go 하나뿐이다(짝 인코더를 우회하는 쓰기가 없다). 개수는 소스에서 센다.
func TestParentCellsHaveOneWriter(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	var writers, events []string
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		src := string(b)
		for _, line := range strings.Split(src, "\n") {
			if strings.Contains(line, "UPDATE") && (strings.Contains(line, "parent_project =") || strings.Contains(line, "parent_id =")) {
				writers = append(writers, f+": "+strings.TrimSpace(line))
			}
		}
		if strings.Count(src, `"item.parent"`) > 0 {
			events = append(events, f)
		}
	}
	if len(writers) != 1 || !strings.HasPrefix(writers[0], "item_parent.go:") {
		t.Fatalf("부모 칸을 쓰는 UPDATE: %q", writers)
	}
	if !slices.Equal(events, []string{"item_parent.go"}) {
		t.Fatalf("item.parent 리터럴: %q", events)
	}
}
