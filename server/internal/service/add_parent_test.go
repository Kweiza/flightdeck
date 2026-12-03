package service

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/store"
)

// add 의 201 은 부모 · parent_flattened_from 을 **같은 쓰기 Tx** 의 결과에서 낸다. 커밋 뒤 · 되읽기 앞 틈에 다른 Tx 가 그 카드의 부모를
// 떼도 응답은 이 Tx 가 쓴 부모(펴진 뿌리)와 펴짐을 함께 말한다 - 되읽기의 Parent(뗀 뒤 nil)로 덮으면 「부모 없음 + 폈다」가 한 응답에
// 섞인다. 다른 칸은 되읽기 그대로다(뗀 뒤의 원장은 실제로 부모가 없다 - 경합이 실제로 났다).
func TestAddResponseParentComesFromTheWriteTx(t *testing.T) {
	s, st := newSvc(t)
	repo, wt := newRepoWithWorktree(t, "feat")
	openSession(t, s, "p", repo, wt, "cc-1", "트랙")
	addItem(t, s, "p", "root", nil, nil)
	if _, err := s.AddItem(ctx(), AddItemInput{Project: "p", ID: "mid", Title: "t", Body: "b", Parent: &model.ItemRef{Item: "root"}}); err != nil {
		t.Fatalf("mid: %v", err)
	}
	fired := false
	s.afterAddCommit = func() {
		fired = true
		// 두 번째 Tx: 막 만든 kid 의 부모를 뗀다(사람 명령과 같은 길 - SetParent).
		if err := st.Tx(ctx(), func(tx *store.Tx) error {
			_, err := tx.SetParent(store.ParentWrite{Child: ref("kid"), Via: "cli"})
			return err
		}); err != nil {
			t.Errorf("끼운 부모 떼기: %v", err)
		}
	}
	res, err := s.AddItem(ctx(), AddItemInput{Project: "p", ID: "kid", Title: "t", Body: "b", Parent: &model.ItemRef{Item: "mid"}})
	s.afterAddCommit = nil
	if err != nil || !fired {
		t.Fatalf("kid: %v fired=%v", err, fired)
	}
	if p := parentOf(t, st, "kid"); p != nil {
		t.Fatalf("전제: 끼운 Tx 가 부모를 뗐어야 한다(원장 부모 %+v)", p)
	}
	if res.Parent == nil || *res.Parent != ref("root") || res.ParentFlattenedFrom == nil || *res.ParentFlattenedFrom != ref("mid") {
		t.Fatalf("응답 부모 %+v · 폈다 %+v - 같은 Tx 의 p/root · p/mid 여야 한다", res.Parent, res.ParentFlattenedFrom)
	}
	if res.ID != "kid" || res.Title != "t" {
		t.Fatalf("다른 칸은 되읽기 그대로여야 한다: %+v", res.Item)
	}
}

// 잠금 밖 관문을 지난 뒤 세션이 다른 기기의 것이 되면(같은 창 - afterGate) add 의 Tx 안 재인가가 세션 몫 거절로 세우고, 그 문구의
// 동사는 add 다(label 이 아니다 - finish 의 TestFinishLinkedOnlySessionForbiddenSaysFinish 와 같은 규칙). 카드는 생기지 않는다.
func TestAddSessionForbiddenInTheTxSaysAdd(t *testing.T) {
	f := newHumanFixture(t, true)
	if err := f.st.UpsertMachine(context.Background(), model.Machine{ID: "m2", Hostname: "h2"}); err != nil {
		t.Fatal(err)
	}
	fired := false
	f.s.afterGate = func() {
		fired = true
		rawExec(t, f.st, `UPDATE session SET machine_id = 'm2' WHERE id = '`+f.sess+`'`)
	}
	_, err := f.s.AddItem(aliceDevice(), AddItemInput{Project: "p", SessionID: f.sess, ID: "spun", Title: "t", Body: "b"})
	f.s.afterGate = nil
	var forbidden *SessionForbiddenError
	if !fired || !errors.As(err, &forbidden) || forbidden.What != "add" || !strings.HasPrefix(err.Error(), "add 거절: ") {
		t.Fatalf("끼움 %v · err = %v, want add 의 세션 몫 거절", fired, err)
	}
	if _, err := f.st.GetItem(context.Background(), "p", "spun"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("거절된 add 가 항목을 만들었다: %v", err)
	}
}
