package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/gitreader"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/store"
)

// 서브 프로젝트 쓰기(ReviseSubprojects)의 서비스 몫을 잰다: 쓰기마다 개정 하나, 거절은 원장 변화 0, 판정은 잠금 아래에서 다시 읽은
// 값으로, 멱등은 개정 행으로.

// subFixture 는 humanFixture(계정 셋 · alice 의 기기 m · 세션 하나)에 진짜 저장소(README.md · server/)를 프로젝트 p 의 경로로 붙이고,
// alice 의 화면 세션(wh)을 더한다.
type subFixture struct {
	humanFixture
	repo string
}

func newSubprojectFixture(t *testing.T, opts ...Option) subFixture {
	t.Helper()
	f := newHumanFixture(t, true, opts...)
	repo := newRepo(t)
	writeFile(t, repo, "server/a.go", "package a\n")
	runGit(t, repo, "add", "-A")
	runGit(t, repo, "commit", "-q", "-m", "server")
	rawExec(t, f.st,
		fmt.Sprintf(`UPDATE project SET path = '%s' WHERE id = 'p'`, repo),
		`INSERT INTO web_session(id_hash, account_id, created_at, expires_at, last_seen_at)
		 VALUES ('wh', 'alice', '2026-01-01T00:00:00.000000Z', '2999-01-01T00:00:00.000000Z', '2026-01-01T00:00:00.000000Z')`)
	return subFixture{humanFixture: f, repo: repo}
}

func aliceScreen() context.Context {
	return auth.WithPrincipal(context.Background(), auth.Principal{Kind: auth.KindWeb, AccountID: "alice", Role: auth.RoleMember,
		WebSession: "wh", Screen: true})
}

// ledger 는 이 길이 건드릴 수 있는 행 수다: 정의 · 개정 · 멱등 기록 · 이벤트.
func (f subFixture) ledger(t *testing.T) string {
	t.Helper()
	return fmt.Sprintf("정의 %d · 개정 %d · 멱등 %d · 이벤트 %d",
		countRows(t, f.st, `SELECT count(*) FROM project_subproject`),
		countRows(t, f.st, `SELECT count(*) FROM project_subproject_revision`),
		countRows(t, f.st, `SELECT count(*) FROM idempotency`),
		countRows(t, f.st, `SELECT count(*) FROM event`))
}

func subSet(name string, paths ...string) SubprojectInput {
	return SubprojectInput{Project: "p", Op: model.SubprojectSet, Name: name, Paths: paths, Reason: "정한다"}
}

func subRm(name string) SubprojectInput {
	return SubprojectInput{Project: "p", Op: model.SubprojectRm, Name: name, Reason: "지운다"}
}

func subAck() SubprojectInput {
	return SubprojectInput{Project: "p", Op: model.SubprojectAck, Reason: "이대로 둔다"}
}

func (f subFixture) revise(t *testing.T, c context.Context, in SubprojectInput) SubprojectResult {
	t.Helper()
	res, err := f.s.ReviseSubprojects(c, in)
	if err != nil {
		t.Fatalf("%s %s: %v", in.Op, in.Name, err)
	}
	return res
}

// subprojectCode 는 거절을 한 낱말로 접는다(시험의 표가 맞대는 값).
func subprojectCode(err error) string {
	var bad *SubprojectBadRequestError
	var con *SubprojectConflictError
	var forb *SubprojectForbiddenError
	var sf *SessionForbiddenError
	var ref *RefusedError
	var nf *store.NotFoundError
	switch {
	case err == nil:
		return ""
	case errors.As(err, &bad):
		return bad.Code
	case errors.As(err, &con):
		return con.Code
	case errors.As(err, &forb):
		return "forbidden"
	case errors.As(err, &sf):
		return "session_forbidden"
	case errors.As(err, &ref):
		return "refused"
	case errors.Is(err, auth.ErrActorGone):
		return "actor_gone"
	case errors.As(err, &nf):
		return "not_found"
	}
	return "기타: " + err.Error()
}

// set · rm · ack 마다 개정이 정확히 하나이고 칸이 주체에서 찬다: 세션 없는 기기는 via=cli · 기기, 세션 몫은 via=session · 그 세션,
// 화면은 via=web · 기기 없음. set 인데 범위가 같아도 개정은 남는다(unchanged). ack 는 기준(머리 · 최상위 이름)을 남긴다. 이벤트는
// 안 쓴다. 다음 읽기(Subprojects)가 새 정의와 닫힌 이력을 보고, 그 읽기는 아무것도 안 쓴다.
func TestReviseSubprojectsRecordsOneRevisionPerWrite(t *testing.T) {
	f := newSubprojectFixture(t)
	head := strings.TrimSpace(runGit(t, f.repo, "rev-parse", "HEAD"))
	events := countRows(t, f.st, `SELECT count(*) FROM event`)
	zero := int64(0)

	in := subSet("board", "board/")
	in.ExpectedRev = &zero
	r := f.revise(t, aliceDevice(), in)
	if r.Rev != 1 || r.Via != "cli" || r.Unchanged || r.Change == nil || r.Change.Before != nil ||
		!slices.Equal(r.Change.After, []string{"board"}) || r.Base.SHA != head || r.Base.Top != nil || r.Replayed {
		t.Fatalf("첫 set: %+v", r)
	}
	sess := subSet("board", "board")
	sess.SessionID = f.sess
	if r = f.revise(t, aliceDevice(), sess); r.Rev != 2 || !r.Unchanged || r.Via != "session" || r.SessionID != f.sess {
		t.Fatalf("같은 범위 set(세션 몫): %+v", r)
	}
	if r = f.revise(t, aliceScreen(), subSet("web", "web")); r.Rev != 3 || r.Via != "web" {
		t.Fatalf("화면 set: %+v", r)
	}
	if r = f.revise(t, aliceDevice(), subRm("web")); r.Rev != 4 || !slices.Equal(r.Change.Before, []string{"web"}) || r.Change.After != nil {
		t.Fatalf("rm: %+v", r)
	}
	if r = f.revise(t, aliceDevice(), subAck()); r.Rev != 5 || r.Change != nil || r.Base.SHA != head ||
		!slices.Equal(r.Base.Top, []string{"README.md", "server"}) {
		t.Fatalf("ack: %+v", r)
	}

	for _, want := range []struct {
		rev                   int64
		via, machine, session string
	}{{1, "cli", "m", ""}, {2, "session", "m", f.sess}, {3, "web", "", ""}, {4, "cli", "m", ""}, {5, "cli", "m", ""}} {
		n := countRows(t, f.st, `SELECT count(*) FROM project_subproject_revision WHERE project = 'p' AND rev = $1 AND author = 'alice'
			AND via = $2 AND coalesce(machine, '') = $3 AND coalesce(session_id, '') = $4 AND reason <> ''`,
			want.rev, want.via, want.machine, want.session)
		if n != 1 {
			t.Errorf("개정 %d 의 칸이 주체와 다르다(via %s · 기기 %q · 세션 %q)", want.rev, want.via, want.machine, want.session)
		}
	}
	if n := countRows(t, f.st, `SELECT count(*) FROM project_subproject_revision`); n != 5 {
		t.Fatalf("개정이 %d 개다(5 여야 한다)", n)
	}
	if n := countRows(t, f.st, `SELECT count(*) FROM event`); n != events {
		t.Fatalf("이벤트가 %d → %d - 이 길은 이벤트를 안 쓴다", events, n)
	}

	before := f.ledger(t)
	page, err := f.s.Subprojects(ctx(), "p", SubprojectsQuery{HistoryLimit: 200, BaseTop: true})
	if err != nil {
		t.Fatal(err)
	}
	if page.Rev != 5 || len(page.Subprojects) != 1 || page.Subprojects[0].Name != "board" || len(page.History) != 5 ||
		page.HistoryOpen != "" || page.HistoryMore || page.Members == nil {
		t.Fatalf("읽기: %+v", page)
	}
	if h := page.History[1]; h.Op != model.SubprojectRm || !slices.Equal(h.Before, []string{"web"}) || h.After != nil {
		t.Fatalf("이력의 rm 줄: %+v", h)
	}
	if after := f.ledger(t); after != before {
		t.Fatalf("읽기가 원장을 바꿨다: %s → %s", before, after)
	}
	if page, err := f.s.Subprojects(ctx(), "p", SubprojectsQuery{}); err != nil || page.History != nil {
		t.Fatalf("이력을 안 물으면 안 싣는다: %+v, %v", page.History, err)
	}
}

// 거절 표 전체에 「원장 변화 0」을 건다: 정의 · 개정 · 멱등 기록 · 이벤트 행 수가 거절 전후로 같다. 꼴(400) · 인가(403) · 주체(401)
// · 세션(403 · 404) · 대상(404) · 지금 상태(409 · 404)를 한 장에 둔다.
func TestReviseSubprojectsRefusalsLeaveTheLedger(t *testing.T) {
	f := newSubprojectFixture(t)
	c := context.Background()
	for _, id := range []string{"svc", "q", "qx"} {
		if err := f.st.UpsertProject(c, model.Project{ID: id, Path: "/nope/" + id, DefaultBranch: "main"}); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.st.ReplaceWorkspaceMembers(c, "p", []model.WorkspaceMember{{Project: "svc", Path: "services/svc"}}, time.Now()); err != nil {
		t.Fatal(err)
	}
	// q 는 제 워크스페이스의 루트다 - 세션(p 쪽)의 명부로 재야 거절되고, 대상(q 쪽) 명부로 재면 q 자신을 알아 통과한다.
	if err := f.st.ReplaceWorkspaceMembers(c, "q", []model.WorkspaceMember{{Project: "qx", Path: "x"}}, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := f.st.UpsertMachine(c, model.Machine{ID: "m2", Hostname: "h2"}); err != nil {
		t.Fatal(err)
	}
	rawExec(t, f.st, `UPDATE machine SET account_id = 'bob', token_hash = 'th-b' WHERE id = 'm2'`)
	bobs, _, err := f.st.OpenSession(c, "p", "m2", "/wt2", "cc2", "", time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	keyed := subSet("board", "board")
	keyed.IdemKey, keyed.IdemFP = "k1", "f1"
	f.revise(t, aliceDevice(), keyed)

	device := aliceDevice()
	anon := auth.WithPrincipal(c, auth.Principal{Kind: auth.KindAnonymous, Role: auth.RoleAdmin})
	boot := auth.WithPrincipal(c, auth.Principal{Kind: auth.KindBootstrap})
	gone := auth.WithPrincipal(c, auth.Principal{Kind: auth.KindDevice, AccountID: "alice", Role: auth.RoleMember, MachineID: "m",
		DeviceToken: "th-gone"})
	stale := int64(0)
	for _, cs := range []struct {
		name string
		ctx  context.Context
		in   SubprojectInput
		code string
	}{
		{"모르는 op", device, edited(subAck(), func(in *SubprojectInput) { in.Op = "mv" }), CodeSubprojectOp},
		{"이름 꼴", device, subSet("Web", "web"), CodeSubprojectName},
		{"빈 범위", device, subSet("web"), CodeSubprojectPaths},
		{"절대경로", device, subSet("web", "/web"), CodeSubprojectPaths},
		{"점점", device, subSet("web", "a/../web"), CodeSubprojectPaths},
		{"글롭", device, subSet("web", "web/*"), CodeSubprojectPaths},
		{"저장소 전체", device, subSet("web", "."), CodeSubprojectPaths},
		{"범위 안 품음", device, subSet("web", "web", "web/ui"), CodeSubprojectPaths},
		{"rm 에 경로", device, edited(subRm("board"), func(in *SubprojectInput) { in.Paths = []string{"x"} }), CodeSubprojectPaths},
		{"ack 에 이름", device, edited(subAck(), func(in *SubprojectInput) { in.Name = "board" }), CodeSubprojectName},
		{"빈 사유", device, edited(subSet("web", "web"), func(in *SubprojectInput) { in.Reason = "  " }), CodeEmptyReason},
		{"긴 사유", device, edited(subSet("web", "web"), func(in *SubprojectInput) { in.Reason = strings.Repeat("가", SubprojectReasonMax+1) }),
			CodeSubprojectReason},
		{"화면 + 세션", aliceScreen(), edited(subSet("web", "web"), func(in *SubprojectInput) { in.SessionID = f.sess }), CodeSubprojectSession},
		{"공용 토큰", sharedCtx(), subSet("web", "web"), "forbidden"},
		{"무인증", anon, subSet("web", "web"), "forbidden"},
		{"부트스트랩", boot, subSet("web", "web"), "forbidden"},
		{"화면 아닌 웹 주체", asAccount("alice", auth.RoleMember), subSet("web", "web"), "forbidden"},
		{"자격증명이 사라졌다", gone, subSet("web", "web"), "actor_gone"},
		{"남의 기기 세션", device, edited(subSet("web", "web"), func(in *SubprojectInput) { in.SessionID = bobs.ID }), "session_forbidden"},
		{"없는 세션", device, edited(subSet("web", "web"), func(in *SubprojectInput) { in.SessionID = "no-such" }), "not_found"},
		{"없는 프로젝트", device, edited(subSet("web", "web"), func(in *SubprojectInput) { in.Project = "nope" }), "not_found"},
		{"세션 명부 밖 대상", device, edited(subAck(), func(in *SubprojectInput) { in.Project, in.SessionID = "q", f.sess }), "refused"},
		{"프로젝트 키와 같은 이름", device, subSet("p", "x"), "subproject_name_taken"},
		{"멤버 id 와 같은 이름", device, subSet("svc", "x"), "subproject_name_taken"},
		{"멤버 자리 품음", device, subSet("web", "services"), "subproject_member_overlap"},
		{"다른 범위와 겹침", device, subSet("web", "board/ui"), "subproject_overlap"},
		{"없는 이름 지우기", device, subRm("web"), "subproject_not_found"},
		{"낡은 개정", device, edited(subSet("web", "web"), func(in *SubprojectInput) { in.ExpectedRev = &stale }), CodeSubprojectRevMismatch},
		{"멱등 키를 다른 요청에", device, edited(subSet("web", "web"), func(in *SubprojectInput) { in.IdemKey, in.IdemFP = "k1", "f2" }),
			CodeIdempotencyConflict},
		{"기준을 못 읽는 ack", device, edited(subAck(), func(in *SubprojectInput) { in.Project = "q" }), CodeSubprojectBaseUnknown},
	} {
		before := f.ledger(t)
		_, err := f.s.ReviseSubprojects(cs.ctx, cs.in)
		if got := subprojectCode(err); got != cs.code {
			t.Errorf("%s: %q 여야 한다, %q(%v)", cs.name, cs.code, got, err)
		}
		if after := f.ledger(t); after != before {
			t.Errorf("%s: 거절했는데 원장이 바뀌었다 %s → %s", cs.name, before, after)
		}
		if cur, _ := subprojectCurrentOf(err); cs.code == CodeSubprojectRevMismatch && (cur == nil || cur.Rev != 1 ||
			len(cur.Subprojects) != 1) {
			t.Errorf("%s: current(지금 머리 1 · 정의 하나)를 실어야 한다: %+v", cs.name, err)
		}
	}
}

// 같은 expected_rev 로 동시에 온 둘은 하나만 서고 하나는 rev_mismatch 다. expected_rev 없이 겹치는 두 범위는 하나만 서고 하나는
// overlap 이다. 20 번 돈다 - 판정이 잠금 아래 재읽기가 아니면 둘 다 서는 판이 나온다.
func TestReviseSubprojectsConcurrentWritesOneWins(t *testing.T) {
	f := newSubprojectFixture(t)
	race := func(a, b SubprojectInput) []string {
		var wg sync.WaitGroup
		codes := make([]string, 2)
		for i, in := range []SubprojectInput{a, b} {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, err := f.s.ReviseSubprojects(aliceDevice(), in)
				codes[i] = subprojectCode(err)
			}()
		}
		wg.Wait()
		slices.Sort(codes)
		return codes
	}
	for i := 0; i < 20; i++ {
		page, err := f.s.Subprojects(ctx(), "p", SubprojectsQuery{})
		if err != nil {
			t.Fatal(err)
		}
		head := page.Rev
		a, b := subSet(fmt.Sprintf("a%d", i), fmt.Sprintf("a%d", i)), subSet(fmt.Sprintf("b%d", i), fmt.Sprintf("b%d", i))
		a.ExpectedRev, b.ExpectedRev = &head, &head
		if got := race(a, b); !slices.Equal(got, []string{"", CodeSubprojectRevMismatch}) {
			t.Fatalf("판 %d 같은 expected_rev: %v", i, got)
		}
		x, y := subSet(fmt.Sprintf("x%d", i), fmt.Sprintf("o%d", i)), subSet(fmt.Sprintf("y%d", i), fmt.Sprintf("o%d/sub", i))
		if got := race(x, y); !slices.Equal(got, []string{"", "subproject_overlap"}) {
			t.Fatalf("판 %d 겹치는 범위: %v", i, got)
		}
	}
	if n := countRows(t, f.st, `SELECT count(*) FROM project_subproject_revision`); n != 40 {
		t.Fatalf("개정이 %d 개다(40 이어야 한다)", n)
	}
}

// hookGit 은 기준 읽기(BranchTip - 전역 잠금 밖) 직전에 before 를 부른다. 잠금 밖 읽기와 쓰기 트랜잭션 사이에 남의 커밋을 결정론적으로
// 끼우는 자리다.
type hookGit struct {
	GitReader
	before func()
}

func (g hookGit) BranchTip(c context.Context, branch string) (string, error) {
	if g.before != nil {
		g.before()
	}
	return g.GitReader.BranchTip(c, branch)
}

// 판정은 잠금 아래에서 다시 읽은 값으로 한다: 잠금 밖 읽기 뒤 · 쓰기 트랜잭션 앞에 커밋된 명부 교체 · 세션 쪽 명부 교체 · 세션
// 지우기 · 다른 정의 · 기본 브랜치 바꾸기 · 계정 막기가 판정에 보인다. 끼움이 없었으면 서는 요청이라는 것도 함께 잰다(끼움이 거절의 원인이다).
func TestReviseSubprojectsJudgesWhatTheLockSees(t *testing.T) {
	var hook func()
	f := newSubprojectFixture(t, WithGitFactory(func(repo string) GitReader {
		return hookGit{GitReader: gitreader.New(repo), before: func() {
			if h := hook; h != nil {
				hook = nil
				h()
			}
		}}
	}))
	c := context.Background()
	if err := f.st.UpsertProject(c, model.Project{ID: "svc", Path: "/nope/svc", DefaultBranch: "main"}); err != nil {
		t.Fatal(err)
	}
	members := func(m ...model.WorkspaceMember) func() {
		return func() {
			if err := f.st.ReplaceWorkspaceMembers(c, "p", m, time.Now()); err != nil {
				t.Errorf("끼움(명부 교체): %v", err)
			}
		}
	}
	svc := model.WorkspaceMember{Project: "svc", Path: "services/svc"}
	rawExec(t, f.st, `INSERT INTO session(id, project, machine_id, worktree, cc_session_id, opened_at)
		VALUES ('s-raw', 'p', 'm', '/w-raw', 'cc-raw', '2026-01-01T00:00:00.000000Z')`)
	onSvc := edited(subSet("m2", "x"), func(in *SubprojectInput) { in.Project, in.SessionID = "svc", f.sess })
	raw := edited(subSet("raw", "raw"), func(in *SubprojectInput) { in.SessionID = "s-raw" })

	revisions := func() int { return countRows(t, f.st, `SELECT count(*) FROM project_subproject_revision`) }
	for _, cs := range []struct {
		name  string
		setup func()
		hook  func()
		in    SubprojectInput
		code  string
		added int    // 끼움이 남긴 개정 수(거절된 요청은 0 을 더한다)
		undo  func() // 다음 경우 앞에 끼움을 되돌린다
	}{
		{"명부가 멤버를 얻었다", members(), members(svc), subSet("m1", "services/svc/ui"), "subproject_member_overlap", 0, nil},
		{"세션 쪽 명부가 대상을 잃었다", members(svc), members(), onSvc, "refused", 0, nil},
		{"세션이 지워졌다", nil, func() { rawExec(t, f.st, `DELETE FROM session WHERE id = 's-raw'`) }, raw, "not_found", 0, nil},
		{"다른 정의가 먼저 섰다", nil, func() { f.revise(t, aliceDevice(), subSet("first", "shared")) },
			subSet("second", "shared/sub"), "subproject_overlap", 1, nil},
		{"기본 브랜치가 바뀌었다", nil, func() {
			rawExec(t, f.st, `UPDATE project SET default_branch = default_branch || '-moved' WHERE id = 'p'`)
		},
			subSet("moved", "moved"), CodeSubprojectBaseMoved, 0,
			func() {
				rawExec(t, f.st, `UPDATE project SET default_branch = replace(default_branch, '-moved', '') WHERE id = 'p'`)
			}},
		{"계정이 막혔다", nil, func() {
			rawExec(t, f.st, `UPDATE account SET disabled_at = '2026-01-01T00:00:00.000000Z' WHERE id = 'alice'`)
		},
			subSet("gone", "gone"), "actor_gone", 0,
			func() { rawExec(t, f.st, `UPDATE account SET disabled_at = NULL WHERE id = 'alice'`) }},
	} {
		if cs.setup != nil {
			cs.setup()
		}
		before, revs := f.ledger(t), revisions()
		hook = cs.hook
		_, err := f.s.ReviseSubprojects(aliceDevice(), cs.in)
		if hook != nil {
			t.Fatalf("%s: 끼움이 안 불렸다 - 기준 읽기가 잠금 밖에 없다", cs.name)
		}
		if got := subprojectCode(err); got != cs.code {
			t.Errorf("%s: %q 여야 한다, %q(%v)", cs.name, cs.code, got, err)
		}
		if got := revisions(); got != revs+cs.added {
			t.Errorf("%s: 개정이 %d → %d(끼움 %d 개만 더해야 한다)", cs.name, revs, got, cs.added)
		}
		if after := f.ledger(t); cs.added == 0 && after != before {
			t.Errorf("%s: 거절했는데 원장이 바뀌었다 %s → %s", cs.name, before, after)
		}
		if cs.undo != nil {
			cs.undo()
		}
	}
	// 끼움을 모두 되돌린 뒤에는 같은 꼴의 요청이 선다 - 위 거절은 끼움 탓이다.
	if r := f.revise(t, aliceDevice(), subSet("moved", "moved")); r.Via != "cli" {
		t.Fatalf("되돌린 뒤의 쓰기: %+v", r)
	}
}

// edited 는 입력 하나를 고친 사본이다.
func edited(in SubprojectInput, edit func(*SubprojectInput)) SubprojectInput { edit(&in); return in }

// 멱등은 개정 행이 정본이다: 같은 키 · 같은 요청은 개정을 더 만들지 않고 처음 성공 응답을 **그대로** 재생한다(Replayed) - 그 사이
// 정의 · 머리 · 저장소 모양이 바뀌어도 본문이 바이트까지 같다(「뒤」는 그 개정 직후 값, 기준은 그 개정의 것). 미들웨어 기록
// (idempotency 표)은 0 행이다. 재생도 처음부터 지나므로 지금 주체의 인가를 다시 잰다.
func TestReviseSubprojectsReplaysFromTheRevisionRow(t *testing.T) {
	f := newSubprojectFixture(t)
	keyed := func(in SubprojectInput, key string) SubprojectInput {
		in.IdemKey, in.IdemFP = key, "f-"+key
		return in
	}
	in := keyed(subSet("board", "board"), "k")
	inRm := keyed(subRm("board"), "k-rm")
	inAck := keyed(subAck(), "k-ack")
	first := f.revise(t, aliceDevice(), in)
	f.revise(t, aliceDevice(), subSet("board", "ui"))
	firstAck := f.revise(t, aliceDevice(), inAck)
	firstRm := f.revise(t, aliceDevice(), inRm)
	writeFile(t, f.repo, "web/x.md", "x\n")
	runGit(t, f.repo, "add", "-A")
	runGit(t, f.repo, "commit", "-q", "-m", "web")
	f.revise(t, aliceDevice(), subSet("board", "api"))
	f.revise(t, aliceDevice(), subAck())
	for _, c := range []struct {
		in    SubprojectInput
		first SubprojectResult
	}{{in, first}, {inAck, firstAck}, {inRm, firstRm}} {
		again := f.revise(t, aliceDevice(), c.in)
		want, _ := json.Marshal(c.first)
		got, _ := json.Marshal(again)
		if !again.Replayed || c.first.Replayed || string(got) != string(want) {
			t.Fatalf("%s 재생이 처음 성공 응답과 다르다(재생 %v):\n처음 %s\n재생 %s", c.in.Op, again.Replayed, want, got)
		}
	}
	if first.Change == nil || !slices.Equal(first.Change.After, []string{"board"}) ||
		!slices.Equal(firstAck.Base.Top, []string{"README.md", "server"}) || firstRm.Change == nil || firstRm.Change.After != nil {
		t.Fatalf("전제가 깨졌다 - 처음 응답 set %+v · ack %+v · rm %+v", first, firstAck, firstRm)
	}
	if n := countRows(t, f.st, `SELECT count(*) FROM project_subproject_revision`); n != 6 {
		t.Fatalf("재생이 개정을 더 만들었다: %d", n)
	}
	if n := countRows(t, f.st, `SELECT count(*) FROM idempotency`); n != 0 {
		t.Fatalf("멱등 표에 %d 행 - 이 길은 개정 행이 기록이다", n)
	}
	if _, err := f.s.ReviseSubprojects(sharedCtx(), in); subprojectCode(err) != "forbidden" {
		t.Fatalf("재생이 지금 주체의 인가를 안 거쳤다: %v", err)
	}
}

// ack 의 기준은 기본 브랜치(refs/heads/<기본 브랜치>)다 - 같은 이름의 태그가 다른 커밋을 가리켜도 그 태그를 읽지 않는다(git 은 짧은
// 이름에서 태그를 브랜치보다 먼저 고른다).
func TestSubprojectAckReadsTheBranchNotASameNamedTag(t *testing.T) {
	f := newSubprojectFixture(t)
	old := strings.TrimSpace(runGit(t, f.repo, "rev-parse", "HEAD~1"))
	runGit(t, f.repo, "tag", "main", old)
	head := strings.TrimSpace(runGit(t, f.repo, "rev-parse", "refs/heads/main"))
	if head == old {
		t.Fatal("전제가 깨졌다 - 태그와 브랜치가 같은 커밋이다")
	}
	r := f.revise(t, aliceDevice(), subAck())
	if r.Base.SHA != head || !slices.Equal(r.Base.Top, []string{"README.md", "server"}) {
		t.Fatalf("ack 기준 %s %q - 브랜치 머리 %s 와 그 최상위 이름이어야 한다(태그 %s 는 README.md 뿐이다)", r.Base.SHA, r.Base.Top, head, old)
	}
	if r = f.revise(t, aliceDevice(), subSet("board", "board")); r.Base.SHA != head {
		t.Fatalf("set 기준 %s - 브랜치 머리 %s 여야 한다", r.Base.SHA, head)
	}
}

// topNamesGit 은 진짜 저장소 위에서 최상위 이름만 *top 으로 바꿔 낸다 - 상한을 넘는 트리를 파일 시스템에 짓지 않고 ack 의 기준
// 크기를 정한다. 같은 커밋에 다른 답을 내므로 출처를 마운트로 달지 않는다(메모가 기억하지 않는다).
type topNamesGit struct {
	GitReader
	top *[]string
}

func (g topNamesGit) TreeFacts(_ context.Context, commit string, _ []string) (model.TreeFacts, error) {
	f := model.TreeFacts{Commit: commit, Source: model.TreeSourceMount, Top: []model.TreeName{}, Present: map[string]bool{}}
	for _, n := range *g.top {
		f.Top = append(f.Top, model.TreeName{Name: n})
	}
	return f, nil
}

// namesOfJSONSize 는 JSON 배열로 꼭 size 바이트가 되는 이름 목록이다(마지막 이름을 채워 맞춘다).
func namesOfJSONSize(t *testing.T, size int) []string {
	t.Helper()
	names, n := []string{}, 2 // []
	for {
		name := fmt.Sprintf("%04d-%s", len(names), strings.Repeat("n", 250))
		add := len(name) + 2 // 따옴표
		if len(names) > 0 {
			add++ // 쉼표
		}
		if n+add > size {
			break
		}
		names, n = append(names, name), n+add
	}
	names[len(names)-1] += strings.Repeat("p", size-n)
	if b, err := json.Marshal(names); err != nil || len(b) != size {
		t.Fatalf("전제가 깨졌다 - 이름 목록이 JSON 으로 %d 바이트다(%d 여야 한다, %v)", len(b), size, err)
	}
	return names
}

// ack 의 기준 최상위 이름은 저장 꼴(JSON 배열)로 SubprojectBaseTopMaxBytes 안이어야 남는다: 꼭 상한이면 남고, 한 바이트라도 넘으면
// 409 subproject_base_too_large 로 원장 변화 0 이며 사유에 그 크기와 상한을 댄다. 그래서 개정 행 하나가 이력의 바이트 상한을
// 혼자 넘지 못한다. set 은 base_top 을 안 남겨 상한과 무관하다.
func TestSubprojectAckRefusesABaseTopOverTheWriteCap(t *testing.T) {
	var top []string
	f := newSubprojectFixture(t, WithGitFactory(func(repo string) GitReader {
		return topNamesGit{GitReader: gitreader.New(repo), top: &top}
	}))
	if SubprojectBaseTopMaxBytes >= SubprojectHistoryMaxBytes {
		t.Fatalf("전제가 깨졌다 - ack 상한 %d 가 이력 상한 %d 보다 작지 않다", SubprojectBaseTopMaxBytes, SubprojectHistoryMaxBytes)
	}

	top = namesOfJSONSize(t, SubprojectBaseTopMaxBytes+1)
	before := f.ledger(t)
	_, err := f.s.ReviseSubprojects(aliceDevice(), subAck())
	if code := subprojectCode(err); code != CodeSubprojectBaseTooLarge ||
		!strings.Contains(err.Error(), strconv.Itoa(SubprojectBaseTopMaxBytes+1)) || !strings.Contains(err.Error(), strconv.Itoa(SubprojectBaseTopMaxBytes)) {
		t.Fatalf("상한을 한 바이트 넘는 ack: %s (%v) - 크기와 상한을 댄 409 여야 한다", code, err)
	}
	if after := f.ledger(t); after != before {
		t.Fatalf("상한 거절이 원장을 바꿨다: %s → %s", before, after)
	}
	if r := f.revise(t, aliceDevice(), subSet("board", "board")); r.Rev != 1 {
		t.Fatalf("set 은 기준 이름과 무관하게 남아야 한다: 개정 %d", r.Rev)
	}

	// 마운트 답은 커밋마다 기억된다(불변 답) - 다른 이름 목록은 다른 커밋에서 잰다.
	writeFile(t, f.repo, "next.txt", "x\n")
	runGit(t, f.repo, "add", "-A")
	runGit(t, f.repo, "commit", "-q", "-m", "next")
	top = namesOfJSONSize(t, SubprojectBaseTopMaxBytes)
	if r := f.revise(t, aliceDevice(), subAck()); r.Rev != 2 || len(r.Base.Top) != len(top) {
		t.Fatalf("꼭 상한인 ack 는 남아야 한다: 개정 %d · 이름 %d 개", r.Rev, len(r.Base.Top))
	}
}

// subprojectCurrentOf 는 거절 err 가 싣는 지금 정의(expected_rev 거절의 current)다. 없으면 nil 이다.
func subprojectCurrentOf(err error) (*SubprojectCurrent, bool) {
	var con *SubprojectConflictError
	if !errors.As(err, &con) {
		return nil, false
	}
	cur, ok := con.Current.(*SubprojectCurrent)
	return cur, ok
}

// obsFactsGit 은 끝의 나무 사실을 주어진 출처 · 잘림으로 내는 대역이다(관측 리더의 답 꼴).
type obsFactsGit struct {
	GitReader
	source    string
	truncated bool
}

func (g obsFactsGit) TreeFacts(ctx context.Context, commit string, paths []string) (model.TreeFacts, error) {
	f, err := g.GitReader.TreeFacts(ctx, commit, paths)
	f.Source, f.TopTruncated = g.source, g.truncated
	return f, err
}

// ack 의 기준은 완전한 불변 답(마운트 · 안 잘림)만이다: 관측 리더의 답 · 잘린 목록 · 출처 모름이면 409 subproject_base_unknown 으로
// 원장 변화 0 이다(잘린 목록을 기준으로 남기면 잘린 뒤 이름이 다음 읽기에서 모두 새 최상위가 된다). 마운트 답이면 남는다.
func TestSubprojectAckNeedsAnImmutableBase(t *testing.T) {
	g := &obsFactsGit{}
	f := newSubprojectFixture(t, WithGitFactory(func(repo string) GitReader {
		g.GitReader = gitreader.New(repo)
		return g
	}))
	for _, c := range []struct {
		source    string
		truncated bool
	}{{model.TreeSourceObserved, false}, {model.TreeSourceMount, true}, {"", false}} {
		g.source, g.truncated = c.source, c.truncated
		before := f.ledger(t)
		_, err := f.s.ReviseSubprojects(aliceDevice(), subAck())
		if code := subprojectCode(err); code != CodeSubprojectBaseUnknown {
			t.Fatalf("%+v: %s (%v) - 409 subproject_base_unknown 이어야 한다", c, code, err)
		}
		if after := f.ledger(t); after != before {
			t.Fatalf("%+v: 거절이 원장을 바꿨다: %s → %s", c, before, after)
		}
	}
	g.source, g.truncated = model.TreeSourceMount, false
	if r := f.revise(t, aliceDevice(), subAck()); r.Rev != 1 {
		t.Fatalf("마운트 답의 ack: 개정 %d", r.Rev)
	}
}
