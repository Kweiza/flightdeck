package store

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
)

func obsIssue(s *Store, p auth.Principal, keys []judge.ObsKey, now time.Time) (bool, error) {
	var ok bool
	err := s.ObsTx(context.Background(), p.MachineID, "p", func(o *ObsTx) error {
		var err error
		ok, err = o.IssueWants(p, keys, now, now.Add(10*time.Minute))
		return err
	})
	return ok, err
}

// 발급은 지금 세대(관측 행의 cred = 이 토큰)에만 적고 cred 를 함께 남긴다. 토큰이 갈렸으면 옛 토큰은 주체 재기에서, 행의 세대가 다르면
// 세대 대조에서 아무것도 안 쓴다. 적재는 지금 세대에 발급한 물음의 답만 받는다.
func TestObsIssueWantsOnlyForTheCurrentGeneration(t *testing.T) {
	s, pa, _ := obsLedger(t)
	k := ancestry(1)
	if ok, err := obsIssue(s, pa, []judge.ObsKey{k}, obsT0); ok || err != nil {
		t.Fatalf("관측 행 없이 발급 %v %v", ok, err)
	}
	mustObsLoad(t, s, pa, obsIn(1, ""))
	if ok, err := obsIssue(s, pa, []judge.ObsKey{k}, obsT0); !ok || err != nil {
		t.Fatalf("발급 %v %v", ok, err)
	}
	if got := pgCount(t, s, `SELECT count(*) FROM observation_want w JOIN machine m ON m.id = w.machine_id AND m.token_hash = w.cred`); got != 1 {
		t.Fatalf("지금 세대 물음 %d", got)
	}
	pb := rotateToken(t, s, "m-a")
	if _, err := obsIssue(s, pa, []judge.ObsKey{ancestry(2)}, obsT0); err == nil {
		t.Fatal("옛 토큰의 발급이 섰다")
	}
	if ok, err := obsIssue(s, pb, []judge.ObsKey{ancestry(2)}, obsT0); ok || err != nil {
		t.Fatalf("관측 행의 세대가 다른데 발급 %v %v", ok, err)
	}
	if got := obsRows(t, s); got[2] != 1 {
		t.Fatalf("세대가 다른 발급이 썼다 %v", got)
	}
	// 옛 세대에 발급한 물음 행이 남아 있어도(같은 세대 안 갈아 끼움 전) 새 세대의 같은 세대 적재는 그 물음을 안 읽는다.
	pgExec(t, s, `UPDATE observation_repo SET cred = ? WHERE machine_id = 'm-a'`, pb.DeviceToken)
	res := "ancestor"
	in := obsIn(2, "")
	in.Answers = []judge.ObsAnswer{{ObsKey: k, Result: &res}}
	if out := mustObsLoad(t, s, pb, in); out.Answers != 0 || out.Dropped[judge.ObsDropNotIssued] != 1 {
		t.Fatalf("다른 세대에 발급한 물음의 답 %+v", out)
	}
}

// 발급 때 지난 물음과 보존 기한이 지난 답을 지운다.
func TestObsIssueWantsPrunes(t *testing.T) {
	s, pa, _ := obsLedger(t)
	mustObsLoad(t, s, pa, obsIn(1, ""))
	now := obsT0.Add(2 * time.Minute)
	issueWant(t, s, "m-a", ancestry(1), obsT0.Add(time.Minute))
	issueWant(t, s, "m-a", ancestry(2), obsT0.Add(time.Hour))
	pgExec(t, s, `INSERT INTO observation_answer(machine_id, project, kind, a, b, result, cred, at) VALUES ('m-a', 'p', ?, ?, ?, 'ancestor', ?, ?)`,
		ancestry(3).Kind, ancestry(3).A, ancestry(3).B, pa.DeviceToken, fmtTime(now.Add(-obsAnswerKeep)))
	pgExec(t, s, `INSERT INTO observation_answer(machine_id, project, kind, a, b, result, cred, at) VALUES ('m-a', 'p', ?, ?, ?, 'ancestor', ?, ?)`,
		ancestry(4).Kind, ancestry(4).A, ancestry(4).B, pa.DeviceToken, fmtTime(now.Add(-obsAnswerKeep+time.Second)))
	if ok, err := obsIssue(s, pa, nil, now); !ok || err != nil {
		t.Fatalf("발급 %v %v", ok, err)
	}
	if got := obsRows(t, s); got[2] != 1 || got[3] != 1 {
		t.Fatalf("지운 뒤 물음 · 답 %v", got)
	}
}

// 잠금 대기 계측: 실행기의 스키마 키 대기는 schema, 관측 적재 · 지우기의 프로젝트 행 대기는 project_row 공간에 든다.
func TestObsLockWaitSpaces(t *testing.T) {
	ctx := context.Background()
	s := newPGStore(t, lockTimeout)
	addProjectRow(t, s, "p1")
	before := s.DBStats().Locks
	sess, err := s.openMigrateSession(ctx)
	if err != nil {
		t.Fatalf("실행기 세션: %v", err)
	}
	sess.release()
	if err := s.ObsTx(ctx, "d1", "p1", func(*ObsTx) error { return nil }); err != nil {
		t.Fatal(err)
	}
	after := s.DBStats().Locks
	if after[LockSchema].Count != before[LockSchema].Count+1 || after[LockProjectRow].Count != before[LockProjectRow].Count+1 {
		t.Fatalf("schema %d→%d · project_row %d→%d", before[LockSchema].Count, after[LockSchema].Count,
			before[LockProjectRow].Count, after[LockProjectRow].Count)
	}
}

// obsWantOf 는 기기 p 의 want 를 이 원장에서 짓고 발급한다(서비스의 커밋 뒤 단계와 같은 ObsTx.Want).
func obsWantOf(t *testing.T, s *Store, p auth.Principal) ObsWantResult {
	t.Helper()
	var res ObsWantResult
	err := s.ObsTx(context.Background(), p.MachineID, "p", func(o *ObsTx) error {
		var ok bool
		var err error
		res, ok, err = o.Want(p, nil, obsT0, obsT0.Add(model.ObsWantTTL))
		if err == nil && !ok {
			t.Fatal("발급하지 않았다")
		}
		return err
	})
	if err != nil {
		t.Fatalf("want: %v", err)
	}
	return res
}

// obsAt 은 기본 브랜치 로컬 끝이 tip 인 관측이다.
func obsAt(seq int64, tip string, wts ...judge.ObsWorktree) Observation {
	in := obsIn(seq, "", wts...)
	in.Repo.DefaultLocalSHA = &tip
	return in
}

// addDep 는 프로젝트 p 에 state 인 항목 id 와 그 선행 sha(depProject 가 비면 같은 프로젝트)를 심는다.
func addDep(t *testing.T, s *Store, id, state, sha, depProject string) {
	t.Helper()
	pgExec(t, s, `INSERT INTO item(project, id, title, body, state, close_reason, created_at) VALUES ('p', ?, 't', 'b', ?, ?, 't')`,
		id, state, map[bool]any{true: "x", false: nil}[state == "dropped"])
	pgExec(t, s, `INSERT INTO item_after(project, item_id, dep_sha, dep_project) VALUES ('p', ?, ?, ?)`, id, sha, nullStr(depProject))
}

func ancestryOf(res ObsWantResult) []string {
	var out []string
	for _, a := range res.Plan.Out.Ancestry {
		out = append(out, a.SHA+">"+a.TipSHA)
	}
	return out
}

// 열린 선행의 상한(obsDepsMax)은 이 기기가 이미 답한 선행을 거른 **뒤에** 건다 - 앞 256 개를 다 답해도 뒤 선행이 다음 회차에 실제로
// 발급된다. 회차마다 발급된 물음에 답하면 모든 선행이 한 번씩 물어진다.
func TestObsWantDepsCapAppliesAfterAnswered(t *testing.T) {
	s, pa, _ := obsLedger(t)
	tip := hex40(1)
	const n = obsDepsMax + 44
	all := map[string]bool{}
	for i := range n {
		sha := hex40(10_000 + i)
		addDep(t, s, fmt.Sprintf("i%03d", i), "open", sha, "")
		all[sha] = true
	}
	seq := int64(1)
	mustObsLoad(t, s, pa, obsAt(seq, tip))
	asked := map[string]bool{}
	for round := 0; round < 10; round++ {
		res := obsWantOf(t, s, pa)
		var ans []judge.ObsAnswer
		for _, a := range res.Plan.Out.Ancestry {
			if asked[a.SHA] {
				t.Fatalf("회차 %d: 이미 답한 선행 %s 를 다시 물었다", round, a.SHA)
			}
			asked[a.SHA] = true
			ans = append(ans, answer(judge.ObsKey{Kind: judge.ObsKindAncestry, A: a.SHA, B: a.TipSHA}, model.ObsAncestor))
		}
		if len(ans) == 0 {
			break
		}
		seq++
		in := obsAt(seq, tip)
		in.Answers = ans
		if out := mustObsLoad(t, s, pa, in); out.Answers != len(ans) {
			t.Fatalf("회차 %d: 답 %d/%d 만 적었다 %+v", round, out.Answers, len(ans), out)
		}
	}
	if len(asked) != n {
		t.Fatalf("선행 %d 개 가운데 %d 개만 물었다(상한을 거르기 앞에서 걸었다)", n, len(asked))
	}
	for sha := range asked {
		if !all[sha] {
			t.Fatalf("선행이 아닌 %s 를 물었다", sha)
		}
	}
}

// 선행 거름: 열린(open · claimed) 항목의 같은 프로젝트 선행만 묻는다 - 닫힌 항목 · 다른 프로젝트 선행은 안 묻는다. 자리 순서는 끝 비교 →
// 이 기기 주 아닌 워크트리 head → 선행이다. 다음 관측 간격은 이 기기에 이 프로젝트의 끝나지 않은 세션이 있을 때만 짧다.
func TestObsWantSourcesAndOrder(t *testing.T) {
	s, pa, pb := obsLedger(t)
	tipA, tipB := hex40(1), hex40(2)
	addDep(t, s, "open", "open", hex40(101), "")
	addDep(t, s, "claimed", "claimed", hex40(102), "p")
	addDep(t, s, "done", "done", hex40(103), "")
	addDep(t, s, "dropped", "dropped", hex40(104), "")
	addDep(t, s, "foreign", "open", hex40(105), "q")
	head := wt("/w/feat")
	h := hex40(50)
	head.HeadSHA = &h
	main := wt("/w/main")
	main.IsMain = true
	mh := hex40(51)
	main.HeadSHA = &mh
	mustObsLoad(t, s, pa, obsAt(1, tipA, main, head))
	mustObsLoad(t, s, pb, obsAt(1, tipB))

	res := obsWantOf(t, s, pa)
	tip := tipA // 받은 시각이 같은 로컬 후보 둘 - sha 사전순 앞이 잠정 끝이다
	want := []string{tipA + ">" + tipB, tipB + ">" + tipA, h + ">" + tip, hex40(101) + ">" + tip, hex40(102) + ">" + tip}
	if got := ancestryOf(res); !slices.Equal(got, want) {
		t.Fatalf("물음 %v\n기대 %v", got, want)
	}
	if res.LiveSession {
		t.Fatal("세션이 없는데 살아 있다고 한다")
	}
	open := func(id, machine, state string) {
		pgExec(t, s, `INSERT INTO session(id, project, machine_id, worktree, cc_session_id, state, opened_at) VALUES (?, 'p', ?, ?, ?, ?, 't')`,
			id, machine, "/w/"+id, "cc-"+id, state)
	}
	open("s-done", "m-a", "done")
	open("s-other", "m-b", "active")
	if obsWantOf(t, s, pa).LiveSession {
		t.Fatal("끝난 세션 · 다른 기기 세션을 살아 있는 세션으로 셌다")
	}
	open("s-live", "m-a", "active")
	if !obsWantOf(t, s, pa).LiveSession {
		t.Fatal("이 기기의 열린 세션을 못 셌다")
	}
}
