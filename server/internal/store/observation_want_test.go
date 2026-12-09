package store

import (
	"context"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/judge"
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
