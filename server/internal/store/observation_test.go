package store

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
)

// 기기 관측 저장 계층(증분 033 · observation.go)의 시험. 적재는 ObsTx 안 Load 하나, 읽기는 ObservationsOf 하나다.

var obsT0 = time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)

// obsLedger 는 프로젝트 p, 계정 a(원장의 소유자 - 첫 부트스트랩 기록), 기기 m-a · m-b(토큰 있음)를 심고 두 기기의 주체를 돌려준다. 두 기기
// 모두 소유자 계정이라 프로젝트의 기본 브랜치 끝을 정하는 데 든다(judge.TipMachine).
func obsLedger(t *testing.T) (*Store, auth.Principal, auth.Principal) {
	t.Helper()
	s := newStore(t)
	addProjectRow(t, s, "p")
	addAccount(t, s, "a", auth.RoleMember)
	obsOwner(t, s, "a")
	return s, obsPrincipal(addDevice(t, s, "m-a", "a", true), "m-a"), obsPrincipal(addDevice(t, s, "m-b", "a", true), "m-b")
}

func obsPrincipal(raw, machine string) auth.Principal {
	return auth.Principal{Kind: auth.KindDevice, AccountID: "a", MachineID: machine, DeviceToken: auth.Hash(raw), Bearer: true}
}

// obsOwner 는 계정 account 를 원장의 소유자로 적는다(첫 부트스트랩 기록 - ownerAccount). 그 계정의 기기 관측이 프로젝트의 기본 브랜치 끝을
// 정하는 데 든다(judge.TipMachine).
func obsOwner(t *testing.T, s *Store, account string) {
	t.Helper()
	pgExec(t, s, `INSERT INTO event(at, kind, payload) VALUES (?, ?, ?)`, fmtTime(obsT0), EventAccountBootstrap,
		`{"account_id":"`+account+`","tx":"committed"}`)
}

// rotateToken 은 기기의 토큰을 새로 갈고(fd login) 새 주체를 돌려준다.
func rotateToken(t *testing.T, s *Store, machine string) auth.Principal {
	t.Helper()
	raw, err := auth.NewToken(auth.DeviceToken)
	if err != nil {
		t.Fatal(err)
	}
	pgExec(t, s, `UPDATE machine SET token_hash = ? WHERE id = ?`, auth.Hash(raw), machine)
	return obsPrincipal(raw, machine)
}

func wt(path string) judge.ObsWorktree { return judge.ObsWorktree{Path: path, Errors: "{}"} }

// obsIn 은 번호 seq · 본문 지문 sha(빈 글이면 번호에서 짓는다)의 관측이다.
func obsIn(seq int64, sha string, wts ...judge.ObsWorktree) Observation {
	if sha == "" {
		sha = judge.ObsPathSHA(fmt.Sprint("body", seq))
	}
	return Observation{
		Repo: ObsRepo{Seq: seq, BodySHA: sha, AgeMS: 250, DeviceAt: obsT0, Trigger: "timer:periodic", Fingerprint: `["f"]`,
			DefaultName: "main"},
		Worktrees: append([]judge.ObsWorktree{}, wts...), ReceivedAt: obsT0,
	}
}

func obsLoad(s *Store, p auth.Principal, in Observation, at time.Time) (ObsLoaded, error) {
	return obsLoadIn(s, p, "p", in, at)
}

func obsLoadIn(s *Store, p auth.Principal, project string, in Observation, at time.Time) (ObsLoaded, error) {
	var out ObsLoaded
	err := s.ObsTx(context.Background(), p.MachineID, project, func(o *ObsTx) error {
		var err error
		out, err = o.Load(p, in, At(at))
		return err
	})
	return out, err
}

func mustObsLoad(t *testing.T, s *Store, p auth.Principal, in Observation) ObsLoaded {
	t.Helper()
	out, err := obsLoad(s, p, in, obsT0)
	if err != nil {
		t.Fatalf("적재: %v", err)
	}
	return out
}

func obsView(t *testing.T, s *Store) ObsView {
	t.Helper()
	var v ObsView
	if err := s.ReadTx(context.Background(), func(r Reader) error {
		var err error
		v, err = ObservationsOf(context.Background(), r, "p")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return v
}

// obsRows 는 네 표의 행 수다(repo, worktree, want, answer).
func obsRows(t *testing.T, s *Store) []int64 {
	t.Helper()
	var out []int64
	for _, tb := range []string{"observation_repo", "observation_worktree", "observation_want", "observation_answer"} {
		out = append(out, pgCount(t, s, `SELECT count(*) FROM `+tb))
	}
	return out
}

func issueWant(t *testing.T, s *Store, machine string, k judge.ObsKey, expires time.Time) {
	t.Helper()
	pgExec(t, s, `INSERT INTO observation_want(machine_id, project, kind, a, b, cred, issued_at, expires_at)
		SELECT ?, 'p', ?, ?, ?, token_hash, ?, ? FROM machine WHERE id = ?`,
		machine, k.Kind, k.A, k.B, fmtTime(obsT0.Add(-time.Minute)), fmtTime(expires), machine)
}

func hex40(n int) string { return fmt.Sprintf("%040x", n) }

func ancestry(n int) judge.ObsKey {
	return judge.ObsKey{Kind: judge.ObsKindAncestry, A: hex40(n), B: hex40(1000 + n)}
}

func answer(k judge.ObsKey, result string) judge.ObsAnswer {
	return judge.ObsAnswer{ObsKey: k, Result: &result}
}

// 빈 원장에 워크트리가 있는 첫 관측이 선다 - 부모(observation_repo)가 자식보다 먼저 쓰인다(자식 FK 는 문장마다 잰다).
func TestObsFirstLoadWithWorktreesOnEmptyLedger(t *testing.T) {
	s, pa, _ := obsLedger(t)
	out := mustObsLoad(t, s, pa, obsIn(1, "", wt("/w/main"), wt("/w/feat")))
	if out.Verdict != (judge.ObsSeqVerdict{Kind: judge.SeqApply, NewGen: true}) || out.Inserted != 2 {
		t.Fatalf("결과 %+v", out)
	}
	v := obsView(t, s)
	if len(v.Repos) != 1 || len(v.Worktrees) != 2 || v.Repos[0].Machine != "m-a" || v.Repos[0].Seq != 1 {
		t.Fatalf("읽기 %+v", v)
	}
	if r := v.Repos[0]; !r.ReceivedAt.Equal(obsT0) || !r.ObservedAt.Equal(obsT0.Add(-250*time.Millisecond)) {
		t.Fatalf("시각 %v · %v", r.ReceivedAt, r.ObservedAt)
	}
	// 지우기 셈이 관측 표를 보이고, 지우기가 그 행까지 지운다(막지 않는다).
	counts, err := s.ProjectRefCounts(context.Background(), "p")
	if err != nil || counts["observation_repo"] != 1 || counts["observation_worktree"] != 2 {
		t.Fatalf("셈 %v %v", counts, err)
	}
	// 전 프로젝트 셈(목록)은 관측 행만 세고 자식 표는 열쇠째 없다.
	all, err := s.ProjectRefCountsAll(context.Background())
	if err != nil || all["p"]["observation_repo"] != 1 {
		t.Fatalf("전 프로젝트 셈 %v %v", all["p"], err)
	}
	for _, tbl := range []string{"observation_worktree", "observation_want", "observation_answer"} {
		if _, ok := all["p"][tbl]; ok {
			t.Fatalf("전 프로젝트 셈이 %s 를 셌다", tbl)
		}
		if _, ok := RefCountsOf(all, "p")[tbl]; ok {
			t.Fatalf("목록 셈에 %s 열쇠가 있다(0 과 안 셈을 섞는다)", tbl)
		}
	}
	if _, err := s.RemoveProject(context.Background(), "p", Actor{}, At(obsT0)); err != nil {
		t.Fatalf("지우기: %v", err)
	}
	if got := obsRows(t, s); !slices.Equal(got, []int64{0, 0, 0, 0}) {
		t.Fatalf("지운 뒤 관측 행 %v", got)
	}
}

// 마지막 쓰기가 실패하면 부모까지 되감긴다: 빈 원장(마지막 워크트리)과 이어지는 관측(마지막 답) 둘 다.
func TestObsFailedLastWriteRollsBackTheParent(t *testing.T) {
	s, pa, _ := obsLedger(t)
	paths := []string{"/w/1", "/w/2", "/w/3"}
	last := slices.MaxFunc(paths, func(a, b string) int { return strings.Compare(judge.ObsPathSHA(a), judge.ObsPathSHA(b)) })
	pgExec(t, s, `ALTER TABLE observation_worktree ADD CONSTRAINT test_fail CHECK (path <> '`+last+`')`)
	var wts []judge.ObsWorktree
	for _, p := range paths {
		wts = append(wts, wt(p))
	}
	if _, err := obsLoad(s, pa, obsIn(1, "", wts...), obsT0); err == nil {
		t.Fatal("마지막 워크트리 쓰기가 실패해야 한다")
	}
	if got := obsRows(t, s); !slices.Equal(got, []int64{0, 0, 0, 0}) {
		t.Fatalf("되감긴 뒤 행 %v", got)
	}
	pgExec(t, s, `ALTER TABLE observation_worktree DROP CONSTRAINT test_fail`)

	mustObsLoad(t, s, pa, obsIn(1, "", wt("/w/1")))
	k := ancestry(1)
	issueWant(t, s, "m-a", k, obsT0.Add(time.Minute))
	pgExec(t, s, `ALTER TABLE observation_answer ADD CONSTRAINT test_fail CHECK (result <> 'not-ancestor')`)
	in := obsIn(2, "", wt("/w/1"), wt("/w/2"))
	in.Answers = []judge.ObsAnswer{answer(k, "not-ancestor")}
	if _, err := obsLoad(s, pa, in, obsT0); err == nil {
		t.Fatal("마지막 답 쓰기가 실패해야 한다")
	}
	if seq := pgCount(t, s, `SELECT seq FROM observation_repo`); seq != 1 {
		t.Fatalf("부모가 되감기지 않았다(seq %d)", seq)
	}
	if got := obsRows(t, s); !slices.Equal(got, []int64{1, 1, 1, 0}) {
		t.Fatalf("되감긴 뒤 행 %v", got)
	}
}

// 두 기기가 같은 물음 쌍을 역순으로 답해도 둘 다 커밋된다 - 한쪽이 트랜잭션을 연 채 있어도 다른 쪽이 기다리지 않는다(공유 키가 없다).
func TestObsTwoDevicesInReverseOrderBothCommit(t *testing.T) {
	s, pa, pb := obsLedger(t)
	x, y := ancestry(1), ancestry(2)
	for _, p := range []auth.Principal{pa, pb} {
		mustObsLoad(t, s, p, obsIn(1, ""))
		issueWant(t, s, p.MachineID, x, obsT0.Add(time.Minute))
		issueWant(t, s, p.MachineID, y, obsT0.Add(time.Minute))
	}
	inA := obsIn(2, "", wt("/w/a"))
	inA.Answers = []judge.ObsAnswer{answer(x, "ancestor"), answer(y, "not-ancestor")}
	inB := obsIn(2, "", wt("/w/a"))
	inB.Answers = []judge.ObsAnswer{answer(y, "not-ancestor"), answer(x, "ancestor")}

	written, release, done := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	go func() {
		done <- s.ObsTx(context.Background(), "m-a", "p", func(o *ObsTx) error {
			if _, err := o.Load(pa, inA, At(obsT0)); err != nil {
				return err
			}
			close(written)
			<-release
			return nil
		})
	}()
	<-written
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := s.ObsTx(ctx, "m-b", "p", func(o *ObsTx) error { _, err := o.Load(pb, inB, At(obsT0)); return err }); err != nil {
		close(release)
		t.Fatalf("다른 기기가 열린 적재를 기다렸다: %v", err)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if n := pgCount(t, s, `SELECT count(*) FROM observation_answer`); n != 4 {
		t.Fatalf("답 %d 행(기대 4)", n)
	}
	if n := pgCount(t, s, `SELECT count(*) FROM change_set`); n != 0 {
		t.Fatalf("공유 정본에 %d 행", n)
	}
	if v := obsView(t, s); len(v.Answers) != 4 || len(v.Worktrees) != 2 {
		t.Fatalf("읽기 %+v", v)
	}
}

// 번호: 같은 자격 안에서만 맞댄다. stale · same · conflict 는 쓰기 0, 다른 자격(지금 토큰)은 낮은 번호여도 새 세대로 갈아 끼운다.
func TestObsSeqVerdictsWriteNothingButApply(t *testing.T) {
	s, pa, _ := obsLedger(t)
	mustObsLoad(t, s, pa, obsIn(5, "", wt("/w/a")))
	before := scanStrings(t, s, `SELECT xmin::text || received_at || seq FROM observation_repo`)
	for _, c := range []struct {
		name string
		in   Observation
		at   time.Time
		want judge.SeqKind
	}{
		{"옛 번호", obsIn(4, "", wt("/w/x")), obsT0, judge.SeqStale},
		{"같은 번호 같은 지문(시계를 밀어도 나이 그대로)", obsIn(5, "", wt("/w/x")), obsT0.Add(time.Minute), judge.SeqUnchanged},
		{"같은 번호 다른 지문", obsIn(5, judge.ObsPathSHA("다른"), wt("/w/x")), obsT0, judge.SeqConflict},
	} {
		c.in.ReceivedAt = c.at
		out, err := obsLoad(s, pa, c.in, c.at)
		if err != nil || out.Verdict.Kind != c.want || out.Inserted+out.Deleted != 0 {
			t.Fatalf("%s: %+v %v", c.name, out, err)
		}
		if got := scanStrings(t, s, `SELECT xmin::text || received_at || seq FROM observation_repo`); !slices.Equal(got, before) {
			t.Fatalf("%s: 행이 바뀌었다 %v → %v", c.name, before, got)
		}
	}
	if out := mustObsLoad(t, s, pa, obsIn(6, "", wt("/w/a"))); out.Verdict.Kind != judge.SeqApply || out.Verdict.NewGen || out.Kept != 1 {
		t.Fatalf("새 번호 %+v", out)
	}
}

// 옛 토큰의 늦은 쓰기는 거절되고(쓰기 0), 옛 자격의 행은 읽기에서 안 보이며, 지금 토큰의 관측은 낮은 번호여도 새 세대로 갈아 끼운다.
// 철회 · 계정 끄기도 읽기에서 뺀다.
func TestObsLateWriteOfAnOldTokenIsRefused(t *testing.T) {
	s, pa, _ := obsLedger(t)
	mustObsLoad(t, s, pa, obsIn(90, "", wt("/w/a"), wt("/w/b")))
	issueWant(t, s, "m-a", ancestry(1), obsT0.Add(time.Minute))
	pgExec(t, s, `INSERT INTO observation_answer(machine_id, project, kind, a, b, result, cred, at) VALUES ('m-a', 'p', ?, ?, ?, 'ancestor', ?, ?)`,
		ancestry(1).Kind, ancestry(1).A, ancestry(1).B, pa.DeviceToken, fmtTime(obsT0))
	pa2 := rotateToken(t, s, "m-a")

	if _, err := obsLoad(s, pa, obsIn(91, "", wt("/w/late")), obsT0); !errors.Is(err, auth.ErrActorGone) {
		t.Fatalf("옛 토큰의 늦은 쓰기: %v", err)
	}
	if got := scanStrings(t, s, `SELECT cred || ' ' || seq FROM observation_repo`); !slices.Equal(got, []string{pa.DeviceToken + " 90"}) {
		t.Fatalf("옛 토큰이 행을 바꿨다: %v", got)
	}
	if v := obsView(t, s); len(v.Repos)+len(v.Worktrees) != 0 {
		t.Fatalf("옛 자격의 행이 읽힌다: %+v", v)
	}

	out := mustObsLoad(t, s, pa2, obsIn(1, "", wt("/w/a")))
	if !out.Verdict.NewGen || out.Inserted != 1 {
		t.Fatalf("새 세대 %+v", out)
	}
	if got := obsRows(t, s); !slices.Equal(got, []int64{1, 1, 0, 0}) {
		t.Fatalf("갈아 끼운 뒤 행 %v(옛 워크트리 · 물음 · 답이 남았다)", got)
	}
	if v := obsView(t, s); len(v.Repos) != 1 || len(v.Worktrees) != 1 {
		t.Fatalf("지금 자격의 행 %+v", v)
	}
	// 답은 자기 cred 도 지금 자격이어야 읽힌다(옛 세대의 답이 남아 있어도 - 손으로 심은 행).
	k := ancestry(1)
	pgExec(t, s, `INSERT INTO observation_answer(machine_id, project, kind, a, b, result, cred, at) VALUES ('m-a', 'p', ?, ?, ?, 'ancestor', ?, ?)`,
		k.Kind, k.A, k.B, pa.DeviceToken, fmtTime(obsT0))
	if v := obsView(t, s); len(v.Answers) != 0 {
		t.Fatalf("옛 자격의 답이 읽힌다: %+v", v.Answers)
	}
	pgExec(t, s, `UPDATE observation_answer SET cred = ?`, pa2.DeviceToken)
	if v := obsView(t, s); len(v.Answers) != 1 {
		t.Fatalf("지금 자격의 답이 안 읽힌다: %+v", v.Answers)
	}
	pgExec(t, s, `DELETE FROM observation_answer`)

	pgExec(t, s, `UPDATE account SET disabled_at = ? WHERE id = 'a'`, fmtTime(obsT0))
	if v := obsView(t, s); len(v.Repos)+len(v.Worktrees) != 0 {
		t.Fatalf("꺼진 계정의 행이 읽힌다: %+v", v)
	}
	pgExec(t, s, `UPDATE account SET disabled_at = NULL WHERE id = 'a'`)
	pgExec(t, s, `UPDATE machine SET revoked_at = ? WHERE id = 'm-a'`, fmtTime(obsT0))
	if v := obsView(t, s); len(v.Repos)+len(v.Worktrees) != 0 {
		t.Fatalf("철회한 기기의 행이 읽힌다: %+v", v)
	}
	if _, err := obsLoad(s, pa2, obsIn(2, ""), obsT0); !errors.Is(err, auth.ErrActorGone) {
		t.Fatalf("철회한 기기의 쓰기: %v", err)
	}
}

// 주체 꼴: 계정 · 기기 · 토큰 지문이 다 차고 잠근 기기와 같아야 한다.
func TestObsLoadRefusesOtherPrincipals(t *testing.T) {
	s, pa, pb := obsLedger(t)
	noTok := pa
	noTok.DeviceToken = ""
	noAcct := pa
	noAcct.AccountID = ""
	for _, p := range []auth.Principal{noTok, noAcct, {Kind: auth.KindDevice}} {
		if _, err := obsLoad(s, p, obsIn(1, ""), obsT0); !errors.Is(err, ErrObsPrincipal) {
			t.Fatalf("%+v: %v", p, err)
		}
	}
	err := s.ObsTx(context.Background(), "m-a", "p", func(o *ObsTx) error { _, err := o.Load(pb, obsIn(1, ""), At(obsT0)); return err })
	if !errors.Is(err, ErrObsPrincipal) {
		t.Fatalf("다른 기기 좌표: %v", err)
	}
	if got := obsRows(t, s); !slices.Equal(got, []int64{0, 0, 0, 0}) {
		t.Fatalf("행 %v", got)
	}
}

// 하나만 바뀐 두 번째 관측: 바뀐 행만 고치고 빠진 경로만 지우고 나머지는 손대지 않는다(xmin · since 그대로).
func TestObsSecondLoadTouchesOnlyChangedWorktrees(t *testing.T) {
	s, pa, _ := obsLedger(t)
	mustObsLoad(t, s, pa, obsIn(1, "", wt("/w/a"), wt("/w/b"), wt("/w/c")))
	keep := func() []string {
		return scanStrings(t, s, `SELECT path || ' ' || xmin::text || ' ' || since FROM observation_worktree WHERE path = '/w/a'`)
	}
	before := keep()
	b := wt("/w/b")
	b.Locked = true
	in := obsIn(2, "", wt("/w/a"), b, wt("/w/d"))
	in.ReceivedAt = obsT0.Add(time.Minute)
	out := mustObsLoad(t, s, pa, in)
	if out.Kept != 1 || out.Updated != 1 || out.Inserted != 1 || out.Deleted != 1 {
		t.Fatalf("결과 %+v", out)
	}
	if got := keep(); !slices.Equal(got, before) {
		t.Fatalf("그대로인 행을 고쳤다: %v → %v", before, got)
	}
	got := scanStrings(t, s, `SELECT path || ' ' || locked::text || ' ' || since FROM observation_worktree ORDER BY path`)
	want := []string{"/w/a false " + fmtTime(obsT0), "/w/b true " + fmtTime(in.ReceivedAt), "/w/d false " + fmtTime(in.ReceivedAt)}
	if !slices.Equal(got, want) {
		t.Fatalf("행 %v(기대 %v)", got, want)
	}
}

// 압축이 안 되는 4 KiB 경로도 실제로 넣고 그대로 읽는다 - 열쇠는 경로 지문이다(경로 원문을 열쇠로 두면 B-tree 한 항목 상한에 걸린다).
func TestObsLongIncompressiblePathIsInserted(t *testing.T) {
	s, pa, _ := obsLedger(t)
	buf := make([]byte, 2047)
	if _, err := rand.Read(buf); err != nil {
		t.Fatal(err)
	}
	long := "/" + hex.EncodeToString(buf) + "z"
	if len(long) != 4096 {
		t.Fatalf("경로 %d 바이트", len(long))
	}
	mustObsLoad(t, s, pa, obsIn(1, "", wt(long)))
	v := obsView(t, s)
	if len(v.Worktrees) != 1 || v.Worktrees[0].Path != long || v.Worktrees[0].PathSHA != judge.ObsPathSHA(long) {
		t.Fatalf("긴 경로를 그대로 못 읽었다")
	}
	// 원장의 CHECK 가 지문과 원문을 묶는다 - 다른 원문으로 지문을 쓰면 거절한다.
	if _, err := s.db.ExecContext(context.Background(), `UPDATE observation_worktree SET path = '/다른'`); err == nil {
		t.Fatal("지문과 다른 원문을 받았다")
	}
}

// 답: 발급한 유효 물음에 있는 것만 적고, 발급 안 된 · 만료된 물음의 답은 버린다. 한 요청 안 같은 물음의 다른 답은 거절(쓰기 0).
func TestObsAnswersOnlyForLiveIssuedWants(t *testing.T) {
	s, pa, _ := obsLedger(t)
	mustObsLoad(t, s, pa, obsIn(1, ""))
	live, old, none := ancestry(1), ancestry(2), ancestry(3)
	file := judge.ObsKey{Kind: judge.ObsKindFile, A: hex40(9), B: ".flightdeck.yaml"}
	issueWant(t, s, "m-a", live, obsT0.Add(time.Minute))
	issueWant(t, s, "m-a", file, obsT0.Add(time.Minute))
	issueWant(t, s, "m-a", old, obsT0)

	content := "a2V5OiB2"
	in := obsIn(2, "")
	in.Answers = []judge.ObsAnswer{answer(none, "ancestor"), answer(old, "ancestor"), answer(live, "ancestor"),
		{ObsKey: file, ContentB64: &content}}
	out := mustObsLoad(t, s, pa, in)
	if out.Answers != 2 || out.Dropped[judge.ObsDropExpired] != 1 || out.Dropped[judge.ObsDropNotIssued] != 1 {
		t.Fatalf("결과 %+v", out)
	}
	got := scanStrings(t, s, `SELECT kind || ' ' || a FROM observation_answer ORDER BY kind, a`)
	if !slices.Equal(got, []string{"ancestry " + live.A, "file " + file.A}) {
		t.Fatalf("답 행 %v", got)
	}

	clash := obsIn(3, "", wt("/w/x"))
	clash.Answers = []judge.ObsAnswer{answer(live, "ancestor"), answer(live, "not-ancestor")}
	var r *judge.ObsRefusal
	if _, err := obsLoad(s, pa, clash, obsT0); !errors.As(err, &r) || r.Code != judge.ObsAnswerConflict {
		t.Fatalf("같은 물음 다른 답: %v", err)
	}
	if seq := pgCount(t, s, `SELECT seq FROM observation_repo`); seq != 2 || pgCount(t, s, `SELECT count(*) FROM observation_worktree`) != 0 {
		t.Fatalf("거절한 관측이 썼다(seq %d)", seq)
	}
}

// 33→32→33: 행이 있어도 네 표를 비우고 내리고(생존 표), 다시 올리면 빈 표다. 내린 판 · 다시 올린 판은 갓 깐 판과 같다. 관측 적재는 지금
// 판(SchemaVersion)에서만 받으므로 33 을 잰 뒤 지금 판까지 올려 행을 심고, 내림은 그 판에서 32 로 내려간다(33 을 지난다).
func TestMigrate033WithData(t *testing.T) {
	ctx := context.Background()
	_, fresh32 := ledgerAtVersion(t, 32)
	want32 := catalogSnapshot(t, fresh32)
	_, fresh33 := ledgerAtVersion(t, 33)
	want33 := catalogSnapshot(t, fresh33)
	path, s := ledgerAtVersion(t, 32)
	if err := raiseLedger(t, path, 33, nil); err != nil {
		t.Fatalf("32→33: %v", err)
	}
	if !slices.Equal(catalogSnapshot(t, s), want33) {
		t.Fatal("올린 판 33 이 갓 깐 판 33 과 다르다")
	}
	if err := raiseLedger(t, path, SchemaVersion, nil); err != nil {
		t.Fatalf("33→%d: %v", SchemaVersion, err)
	}
	addProjectRow(t, s, "p")
	addAccount(t, s, "a", auth.RoleMember)
	pa := obsPrincipal(addDevice(t, s, "m-a", "a", true), "m-a")
	mustObsLoad(t, s, pa, obsIn(1, "", wt("/w/a")))
	issueWant(t, s, "m-a", ancestry(1), obsT0.Add(time.Minute))
	in := obsIn(2, "", wt("/w/a"))
	in.Answers = []judge.ObsAnswer{answer(ancestry(1), "ancestor")}
	mustObsLoad(t, s, pa, in)
	if got := obsRows(t, s); !slices.Equal(got, []int64{1, 1, 1, 1}) {
		t.Fatalf("전제: 행 %v", got)
	}
	if err := MigrateTo(ctx, path, 32, quietLog()); err != nil {
		t.Fatalf("행이 있는 %d→32: %v", SchemaVersion, err)
	}
	if !slices.Equal(catalogSnapshot(t, s), want32) {
		t.Fatal("내린 판 32 가 갓 깐 판 32 와 다르다")
	}
	if err := raiseLedger(t, path, SchemaVersion, nil); err != nil {
		t.Fatalf("다시 올리기: %v", err)
	}
	if got := obsRows(t, s); !slices.Equal(got, []int64{0, 0, 0, 0}) {
		t.Fatalf("다시 올린 표에 옛 행 %v", got)
	}
	if out := mustObsLoad(t, s, pa, obsIn(1, "", wt("/w/a"))); !out.Verdict.NewGen || out.Inserted != 1 {
		t.Fatalf("다시 올린 뒤 첫 관측 %+v", out)
	}
}

// plantObsMarkers 는 기기 machine · 프로젝트 project 의 관측 표 넷과 change_set 에 서로 다른 표식 행을 하나씩 바로 심는다(복원 · 되감기
// 시험의 재료 - 서버 길을 안 지나 옛 판 · 덤프 경계를 그대로 잰다).
func plantObsMarkers(t *testing.T, s *Store, machine, project string) {
	t.Helper()
	sha := strings.Repeat("e", 64)
	pgExec(t, s, `INSERT INTO observation_repo(machine_id, project, cred, seq, body_sha, received_at, observed_at, age_ms, device_at,
			trigger, fingerprint, default_name, default_local_sha)
		VALUES (?, ?, 'mark-cred', 7, ?, 'r-mark', 'o-mark', 9, 'd-mark', 'agent:mark', '["mark"]', 'mark-main', ?)`,
		machine, project, sha, hex40(77))
	pgExec(t, s, `INSERT INTO observation_worktree(machine_id, project, path_sha, path, is_main, detached, locked, prunable, errors,
			content_sha, since)
		VALUES (?, ?, ?, '/mark/wt', true, false, true, false, '{"mark":1}', ?, 'since-mark')`,
		machine, project, judge.ObsPathSHA("/mark/wt"), strings.Repeat("c", 64))
	pgExec(t, s, `INSERT INTO observation_want(machine_id, project, kind, a, b, cred, issued_at, expires_at)
		VALUES (?, ?, 'ancestry', ?, ?, 'mark-cred', 'i-mark', 'e-mark')`, machine, project, hex40(78), hex40(79))
	pgExec(t, s, `INSERT INTO observation_answer(machine_id, project, kind, a, b, result, cred, at)
		VALUES (?, ?, 'ancestry', ?, ?, 'not-ancestor', 'mark-cred', 'a-mark')`, machine, project, hex40(78), hex40(79))
	pgExec(t, s, `INSERT INTO change_set(project, base_sha, head_sha, paths, computed_at) VALUES (?, ?, ?, '["mark"]', 'c-mark')`,
		project, hex40(80), hex40(81))
}

// obsMarkers 는 관측 표 넷과 change_set 의 모든 행을 칸 그대로 적은 글이다(표마다 정렬).
func obsMarkers(t *testing.T, s *Store) []string {
	t.Helper()
	var out []string
	for _, tb := range []string{"observation_repo", "observation_worktree", "observation_want", "observation_answer", "change_set"} {
		out = append(out, tb+": "+strings.Join(scanStrings(t, s, `SELECT x::text FROM `+tb+` x ORDER BY x::text`), " | "))
	}
	return out
}

// 여러 판을 한 트랜잭션에 내리다 아래 단에서 서면(판 32 → 31 은 첨부가 있으면 거절) 위 단(33 → 32)이 먼저 비운 관측 표 넷도 되감긴다 -
// 표식 행이 칸 그대로 남고 판도 33 이다. change_set 은 어느 단도 건드리지 않는다.
func TestMigrate033FailedMultiStepDowngradeRestores(t *testing.T) {
	path, s := ledgerAtVersion(t, 33)
	addProjectRow(t, s, "p")
	addAccount(t, s, "a", auth.RoleMember)
	addDevice(t, s, "m-a", "a", true)
	plantObsMarkers(t, s, "m-a", "p")
	pgExec(t, s, `INSERT INTO attachment(sha256, uploaded_by, size, mime, created_at) VALUES (?, 'a', 1, 'text/plain', 't')`,
		strings.Repeat("f", 64))
	before := obsMarkers(t, s)
	for _, b := range before {
		if strings.HasSuffix(b, ": ") {
			t.Fatalf("전제: 빈 표 %s", b)
		}
	}
	if err := MigrateTo(context.Background(), path, 31, quietLog()); err == nil {
		t.Fatal("첨부가 있는데 32 → 31 이 섰다")
	}
	if v := pgVersion(t, s); v != 33 {
		t.Fatalf("실패한 내림 뒤 판 %d", v)
	}
	if got := obsMarkers(t, s); !slices.Equal(got, before) {
		t.Fatalf("실패한 내림이 관측 표를 비운 채 남겼다\n%v\n기대 %v", got, before)
	}
}

// 관측을 읽는 질의는 모두 자격 세대 대조(obsLiveJoin)를 지난다 - store 패키지의 시험 아닌 소스 **전부**에서, ObsTx 메서드 밖의 문장 글이
// 관측 표를 FROM · JOIN 으로 읽으면 그 글이 든 이어 붙이기에 obsLiveJoin 이 있어야 한다. ObsTx 의 메서드는 자기 좌표의 적재 재료를 읽는다
// (자격은 주체 재기로 잰다). 수는 소스에서 센다.
func TestObservationReadsAllPassTheLiveJoin(t *testing.T) {
	reads, bad := obsReadsWithoutLiveJoin(t, token.NewFileSet(), nil)
	if reads < 6 {
		t.Fatalf("관측 표를 읽는 문장을 %d 개만 찾았다 - 탐지가 죽었다", reads)
	}
	for _, b := range bad {
		t.Error(b)
	}
	// 탐지가 살아 있는지: 조인 없는 읽기 하나를 일부러 둔 조각.
	probe, err := parser.ParseFile(token.NewFileSet(), "probe.go", `package store
func leak() string { return "SELECT 1 FROM x JOIN observation_answer y ON true" }
func ok() string { return "SELECT 1 FROM observation_repo r" + obsLiveJoin }`, 0)
	if err != nil {
		t.Fatal(err)
	}
	if n, bad := obsReadsWithoutLiveJoin(t, token.NewFileSet(), probe); n != 2 || len(bad) != 1 {
		t.Fatalf("탐지가 죽었다: 읽기 %d · 걸림 %v", n, bad)
	}
}

// obsReadsWithoutLiveJoin 은 관측 표를 FROM · JOIN 으로 읽는 문장 글의 수와, 그 가운데 obsLiveJoin 을 잇지 않은 자리를 낸다. only 가
// 있으면 그 파일 하나만, 없으면 이 패키지의 시험 아닌 .go 전부를 잰다.
func obsReadsWithoutLiveJoin(t *testing.T, fset *token.FileSet, only *ast.File) (int, []string) {
	t.Helper()
	files := []*ast.File{only}
	if only == nil {
		names, err := filepath.Glob("*.go")
		if err != nil {
			t.Fatal(err)
		}
		files = nil
		for _, n := range names {
			if strings.HasSuffix(n, "_test.go") {
				continue
			}
			f, err := parser.ParseFile(fset, n, nil, 0)
			if err != nil {
				t.Fatal(err)
			}
			files = append(files, f)
		}
	}
	readRE := regexp.MustCompile(`(?i)\b(FROM|JOIN)\s+observation_`)
	var reads int
	var bad []string
	for _, f := range files {
		for _, d := range f.Decls {
			fn, ok := d.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			if fn.Recv != nil {
				if st, ok := fn.Recv.List[0].Type.(*ast.StarExpr); ok {
					if id, ok := st.X.(*ast.Ident); ok && id.Name == "ObsTx" {
						continue
					}
				}
			}
			// 이어 붙이기 덩이마다(바깥 + 식) 잎을 모은다. 덩이 밖 글 하나도 덩이 하나다.
			var visit func(n ast.Node) bool
			visit = func(n ast.Node) bool {
				var leaves []ast.Expr
				var flat func(e ast.Expr)
				flat = func(e ast.Expr) {
					if b, ok := e.(*ast.BinaryExpr); ok && b.Op == token.ADD {
						flat(b.X)
						flat(b.Y)
						return
					}
					if p, ok := e.(*ast.ParenExpr); ok {
						flat(p.X)
						return
					}
					leaves = append(leaves, e)
				}
				switch x := n.(type) {
				case *ast.BinaryExpr:
					if x.Op != token.ADD {
						return true
					}
					flat(x)
				case *ast.BasicLit:
					leaves = []ast.Expr{x}
				default:
					return true
				}
				joined, hit := false, token.NoPos
				for _, l := range leaves {
					if id, ok := l.(*ast.Ident); ok && id.Name == "obsLiveJoin" {
						joined = true
					}
					if lit, ok := l.(*ast.BasicLit); ok && lit.Kind == token.STRING {
						if v, err := strconv.Unquote(lit.Value); err == nil && readRE.MatchString(v) {
							reads += len(readRE.FindAllString(v, -1))
							hit = lit.Pos()
						}
					}
				}
				if hit != token.NoPos && !joined {
					bad = append(bad, fmt.Sprintf("%s %s: 관측 표를 읽는 글에 obsLiveJoin 이 없다", fset.Position(hit), fn.Name.Name))
				}
				// 잎 안쪽(호출 인자 등)은 따로 본다 - 덩이째 다시 세지 않게 잎의 자식만 내려간다.
				for _, l := range leaves {
					if _, ok := l.(*ast.BasicLit); ok {
						continue
					}
					if _, ok := l.(*ast.Ident); ok {
						continue
					}
					ast.Inspect(l, visit)
				}
				return false
			}
			ast.Inspect(fn.Body, visit)
		}
	}
	return reads, bad
}

// 받은 시각이 영값인 적재는 머리에서 거절한다(쓰기 0) - 0001 년에 받은 관측으로 적지 않는다.
func TestObsLoadRefusesAZeroReceivedAt(t *testing.T) {
	s, pa, _ := obsLedger(t)
	in := obsIn(1, "", wt("/w/a"))
	in.ReceivedAt = time.Time{}
	if _, err := obsLoad(s, pa, in, obsT0); !errors.Is(err, ErrObsNoReceivedAt) {
		t.Fatalf("받은 시각 없는 적재: %v", err)
	}
	if got := obsRows(t, s); !slices.Equal(got, []int64{0, 0, 0, 0}) {
		t.Fatalf("행 %v", got)
	}
}

// 프로젝트가 둘이면 서로의 행을 안 본다: 읽기 · 번호 판정 · 워크트리 계획 · 유효 물음 · 새 세대 지우기가 모두 이 프로젝트 것만이다.
func TestObsProjectsStayApart(t *testing.T) {
	s, pa, _ := obsLedger(t)
	addProjectRow(t, s, "q")
	load := func(p auth.Principal, project string, in Observation) ObsLoaded {
		t.Helper()
		out, err := obsLoadIn(s, p, project, in, obsT0)
		if err != nil {
			t.Fatalf("%s 적재: %v", project, err)
		}
		return out
	}
	load(pa, "q", obsIn(50, "", wt("/w/q1"), wt("/w/q2")))
	kq := ancestry(7)
	pgExec(t, s, `INSERT INTO observation_want(machine_id, project, kind, a, b, cred, issued_at, expires_at) VALUES ('m-a', 'q', ?, ?, ?, ?, ?, ?)`,
		kq.Kind, kq.A, kq.B, pa.DeviceToken, fmtTime(obsT0), fmtTime(obsT0.Add(time.Minute)))
	pgExec(t, s, `INSERT INTO observation_answer(machine_id, project, kind, a, b, result, cred, at) VALUES ('m-a', 'q', ?, ?, ?, 'ancestor', ?, ?)`,
		kq.Kind, kq.A, kq.B, pa.DeviceToken, fmtTime(obsT0))
	qRows := func() string {
		return strings.Join(scanStrings(t, s, `SELECT (SELECT count(*) FROM observation_repo WHERE project = 'q') || '/' ||
			COALESCE((SELECT string_agg(path || ':' || xmin::text, ',' ORDER BY path) FROM observation_worktree WHERE project = 'q'), '-') || '/' ||
			(SELECT count(*) FROM observation_want WHERE project = 'q') || '/' || (SELECT count(*) FROM observation_answer WHERE project = 'q') || '/' ||
			COALESCE((SELECT seq FROM observation_repo WHERE project = 'q')::text, '-')`), "")
	}
	before := qRows()

	if out := load(pa, "p", obsIn(1, "", wt("/w/p"))); out.Verdict != (judge.ObsSeqVerdict{Kind: judge.SeqApply, NewGen: true}) || out.Inserted != 1 {
		t.Fatalf("p 첫 관측(q 의 번호 50 을 안 본다) %+v", out)
	}
	in := obsIn(2, "", wt("/w/p2"))
	in.Answers = []judge.ObsAnswer{answer(kq, "ancestor")}
	out := load(pa, "p", in)
	if out.Inserted != 1 || out.Deleted != 1 || out.Kept != 0 || out.Answers != 0 || out.Dropped[judge.ObsDropNotIssued] != 1 {
		t.Fatalf("p 둘째 관측(q 의 워크트리 · 물음을 안 본다) %+v", out)
	}
	if v := obsView(t, s); len(v.Repos) != 1 || len(v.Worktrees) != 1 || v.Worktrees[0].Path != "/w/p2" || len(v.Answers) != 0 {
		t.Fatalf("p 읽기에 q 가 섞였다 %+v", v)
	}
	pa2 := rotateToken(t, s, "m-a")
	if out := load(pa2, "p", obsIn(1, "", wt("/w/p"))); !out.Verdict.NewGen {
		t.Fatalf("p 새 세대 %+v", out)
	}
	if got := qRows(); got != before {
		t.Fatalf("p 의 적재 · 새 세대 갈아 끼우기가 q 의 행을 바꿨다 %s → %s", before, got)
	}
}

// 같은 세대 안 같은 물음에 다시 답하면 새 답으로 덮는다(처음 답에 묶이지 않는다).
func TestObsSameGenerationReanswerOverwrites(t *testing.T) {
	s, pa, _ := obsLedger(t)
	mustObsLoad(t, s, pa, obsIn(1, ""))
	k := ancestry(1)
	issueWant(t, s, "m-a", k, obsT0.Add(time.Minute))
	for i, r := range []string{model.ObsAncestor, model.ObsNotAncestor} {
		in := obsIn(int64(2+i), "")
		in.Answers = []judge.ObsAnswer{answer(k, r)}
		if out := mustObsLoad(t, s, pa, in); out.Answers != 1 {
			t.Fatalf("%s 답 %+v", r, out)
		}
		if got := scanStrings(t, s, `SELECT result FROM observation_answer`); !slices.Equal(got, []string{r}) {
			t.Fatalf("다시 답한 뒤 %v(기대 %s)", got, r)
		}
	}
}
