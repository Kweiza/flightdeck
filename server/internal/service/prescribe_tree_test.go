package service

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/store"
)

// 그 세션 기기의 관측이 주 트리 미커밋 · 선점 없는 브랜치 처방으로 가는 길(스펙 4.2.5).

func treeKeys(r PrescribeResult) []string {
	var out []string
	for _, p := range r.All {
		for _, k := range p.Keys() {
			if k == judge.PrescribeMainDirty || strings.HasPrefix(k, judge.PrescribeStrayBranch+":") {
				out = append(out, k)
			}
		}
	}
	return out
}

// putTreeObs 는 기기 ctx 로 프로젝트 p 의 관측 한 건을 올린다.
func putTreeObs(t *testing.T, s *Service, dev context.Context, seq int, wts ...map[string]any) {
	t.Helper()
	doc := map[string]any{"project": "p", "repo_fingerprint": []string{shSHA(1)}, "seq": seq, "observed_at": "2026-12-01T09:00:00Z",
		"age_ms": 0, "trigger": "agent:tick", "default_branch": map[string]any{"name": "main", "local_sha": shSHA(1)}, "worktrees": wts}
	raw, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	req, err := judge.DecodeObservation(raw)
	if err != nil {
		t.Fatalf("관측 본문 해석 실패: %v", err)
	}
	if res, _, err := s.PutObservation(dev, req, s.Now()); err != nil || !res.Accepted {
		t.Fatalf("관측 적재 실패: %+v err=%v", res, err)
	}
}

func treeWT(path, branch string, main bool, ahead int, unc ...string) map[string]any {
	w := shWT(path, shSHA(2), branch, unc...)
	w["is_main"], w["ahead"] = main, ahead
	return w
}

// registerFingerprint 는 프로젝트 p 에 지문(루트 하나)을 단다 - 등록된 프로젝트다.
func registerFingerprint(t *testing.T, st *store.Store, project string) {
	t.Helper()
	if err := st.Tx(context.Background(), func(tx *store.Tx) error {
		return tx.AddProjectFingerprint(project, model.RepoFingerprint{Roots: []string{shSHA(9)}}, time.Now())
	}); err != nil {
		t.Fatal(err)
	}
}

// TestTreeAxesNeedARegisteredProject 는 지문 없는 옛 프로젝트(등록 안 된 저장소)에는 더러운 주 트리 · 앞선 브랜치 관측이 있어도 트리 처방이
// 0 이라는 것이다 - 처방 글은 등록 저장소의 주 트리를 말하고, 관측은 등록 없이도 올라온다. 지문을 달면 같은 관측으로 뜬다.
func TestTreeAxesNeedARegisteredProject(t *testing.T) {
	svc, st := newSvc(t)
	sess := openSessionForPrescribeTest(t, svc)
	dev := shadowDevice(t, st, "m1")
	putTreeObs(t, svc, dev, 1, treeWT("/r", "main", true, 0, "a.go"), treeWT("/r/.wt/stray", "stray", false, 2))
	if got := treeKeys(mustPrescribe(t, svc, sess)); len(got) != 0 {
		t.Fatalf("지문 없는 옛 프로젝트에 트리 처방이 떴다: %v", got)
	}
	registerFingerprint(t, st, "p")
	if got := treeKeys(mustPrescribe(t, svc, sess)); !slices.Equal(got, []string{"main-dirty", "stray-branch:stray"}) {
		t.Fatalf("등록 뒤 트리 처방이 %v 다", got)
	}
}

func TestPrescriptionsReadTreeAxesFromTheSessionDevice(t *testing.T) {
	svc, st := newSvc(t)
	sess := openSessionForPrescribeTest(t, svc)
	registerFingerprint(t, st, "p")
	other := openSession(t, svc, "p", newRepo(t), newRepo(t), "cc-남", "남").Session.ID
	pickItemForHistoryTest(t, svc, other, "fd-claimed", []string{"x"})

	if got := treeKeys(mustPrescribe(t, svc, sess)); len(got) != 0 {
		t.Fatalf("관측이 없으면 트리 축이 안 뜬다: %v", got)
	}

	dev := shadowDevice(t, st, "m1")
	putTreeObs(t, svc, dev, 1,
		treeWT("/r", "main", true, 0, "a.go", "b.go"),
		treeWT("/r/.wt/fd-claimed", "fd-claimed", false, 2),
		treeWT("/r/.wt/stray-b", "stray-b", false, 1),
		treeWT("/r/.wt/stray-a", "stray-a", false, 3),
		treeWT("/r/.wt/even", "even", false, 0))
	first := mustPrescribe(t, svc, sess)
	got := treeKeys(first)
	if want := []string{"main-dirty", "stray-branch:stray-a", "stray-branch:stray-b"}; !slices.Equal(got, want) {
		t.Fatalf("got %v want %v (산 선점 · 앞서지 않은 브랜치는 빠진다)", got, want)
	}
	if got := treeKeys(mustPrescribe(t, svc, sess)); len(got) != 0 {
		t.Fatalf("같은 관측으로 다시 떴다(세션 × 키 1회): %v", got)
	}

	putTreeObs(t, svc, dev, 2,
		treeWT("/r", "main", true, 0, "a.go"),
		treeWT("/r/.wt/stray-a", "stray-a", false, 3),
		treeWT("/r/.wt/stray-c", "stray-c", false, 1))
	if got := treeKeys(mustPrescribe(t, svc, sess)); !slices.Equal(got, []string{"stray-branch:stray-c"}) {
		t.Fatalf("새 브랜치 하나만 떠야 한다: %v", got)
	}
}

func mustPrescribe(t *testing.T, s *Service, sess string) PrescribeResult {
	t.Helper()
	r, err := s.Prescriptions(ctx(), sess)
	if err != nil {
		t.Fatal(err)
	}
	return r
}
