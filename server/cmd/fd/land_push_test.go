package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/service"
)

// fd land --push(원격 랜딩, 설계 4.11)를 **로컬 bare 저장소**를 원격으로 세워 잰다 - 실제 원격에는 안 닿는다. 단정의 좌표계는 셋이다:
// 원격(bare)의 기본 브랜치 끝 · 원장의 줄 행(닫힌 종류 · 사유) · 종료코드.

// pushRig 는 원격(bare) 하나, 그 클론(주 트리), 클론의 연결 워크트리(세션 자리)다.
type pushRig struct{ bare, main, wt string }

func pgit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@example.invalid", "-c", "commit.gpgsign=false",
		"-c", "init.defaultBranch=main"}, args...)...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func newPushRig(t *testing.T) pushRig {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	r := pushRig{bare: filepath.Join(base, "origin.git"), main: filepath.Join(base, "main"), wt: filepath.Join(base, "wt")}
	pgit(t, base, "init", "-q", "--bare", r.bare)
	pgit(t, base, "clone", "-q", r.bare, r.main)
	pgit(t, r.main, "commit", "-q", "--allow-empty", "-m", "init")
	pgit(t, r.main, "push", "-q", "origin", "HEAD:refs/heads/main")
	pgit(t, r.main, "remote", "set-head", "origin", "main")
	pgit(t, r.main, "worktree", "add", "-q", "-b", "feat", r.wt)
	pgit(t, r.wt, "commit", "-q", "--allow-empty", "-m", "feat")
	return r
}

func (r pushRig) remoteTip(t *testing.T) string {
	t.Helper()
	return pgit(t, r.bare, "rev-parse", "refs/heads/main")
}

// advanceRemote 는 남이 원격 main 에 먼저 올린 것을 흉내 낸다(다른 클론에서 push).
func (r pushRig) advanceRemote(t *testing.T) {
	t.Helper()
	other := filepath.Join(filepath.Dir(r.bare), "other")
	pgit(t, filepath.Dir(r.bare), "clone", "-q", r.bare, other)
	pgit(t, other, "commit", "-q", "--allow-empty", "-m", "outside")
	pgit(t, other, "push", "-q", "origin", "HEAD:refs/heads/main")
}

func TestLandPushPushesConfirmsAndFastForwardsMainTree(t *testing.T) {
	r := newPushRig(t)
	head := pgit(t, r.wt, "rev-parse", "HEAD")
	res, err := landPush(context.Background(), r.wt, "origin", "main")
	if err != nil {
		t.Fatalf("landPush 오류: %v", err)
	}
	if res.Outcome != pushPushed || !res.Confirmed || res.Remote != head {
		t.Fatalf("결과 %+v - 원격이 HEAD %s 를 받고 확인돼야 한다", res, head)
	}
	if got := r.remoteTip(t); got != head {
		t.Fatalf("원격 main = %s, HEAD = %s", got, head)
	}
	if got := pgit(t, r.main, "rev-parse", "HEAD"); got != head || res.MainTree != "주 트리를 ff 했다" {
		t.Fatalf("주 트리 %s (%q) - HEAD %s 로 ff 돼야 한다", got, res.MainTree, head)
	}
}

func TestLandPushRefusesWhenRemoteIsNotAnAncestor(t *testing.T) {
	r := newPushRig(t)
	r.advanceRemote(t)
	before := r.remoteTip(t)
	res, err := landPush(context.Background(), r.wt, "origin", "main")
	if err != nil || res.Outcome != pushNeedRebase {
		t.Fatalf("결과 %+v, 오류 %v - rebase 하라야 한다", res, err)
	}
	if r.remoteTip(t) != before {
		t.Fatal("rebase 앞인데 원격이 움직였다")
	}
}

func TestLandPushNothingWhenRemoteAlreadyHead(t *testing.T) {
	r := newPushRig(t)
	pgit(t, r.wt, "push", "-q", "origin", "HEAD:refs/heads/main")
	res, err := landPush(context.Background(), r.wt, "origin", "main")
	if err != nil || res.Outcome != pushNothing {
		t.Fatalf("결과 %+v, 오류 %v - 이미 올라 있다야 한다", res, err)
	}
}

// rejectPushes 는 원격이 모든 push 를 거절하게 한다(pre-receive) - fetch 와 ff 확인을 지난 뒤 원격에서 막히는 갈래(fd 밖에서 먼저 올린
// 사람과의 경합)를 결정적으로 세운다.
func (r pushRig) rejectPushes(t *testing.T) {
	t.Helper()
	hook := filepath.Join(r.bare, "hooks", "pre-receive")
	if err := os.WriteFile(hook, []byte("#!/bin/sh\necho 'not a fast-forward https://kim:leak-token-123@git.example.invalid/o/r' >&2\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
}

func TestLandPushRejectedWhenRemoteRefuses(t *testing.T) {
	r := newPushRig(t)
	r.rejectPushes(t)
	before := r.remoteTip(t)
	res, err := landPush(context.Background(), r.wt, "origin", "main")
	if err != nil || res.Outcome != pushRejected || res.Detail == "" {
		t.Fatalf("결과 %+v, 오류 %v - 거절이어야 한다", res, err)
	}
	if r.remoteTip(t) != before {
		t.Fatal("거절됐는데 원격이 움직였다")
	}
}

func TestLandPushRefusesBadRefNames(t *testing.T) {
	r := newPushRig(t)
	before := r.remoteTip(t)
	for _, c := range []struct{ remote, branch string }{
		{"origin", "main; rm -rf /"}, {"origin", "main;rm${IFS}x"}, {"origin", "--force"}, {"--upload-pack=touch /tmp/x", "main"},
		{"https://h.invalid/o/r", "main"}, {"origin", "a..b"},
	} {
		if _, err := landPush(context.Background(), r.wt, c.remote, c.branch); err == nil {
			t.Errorf("원격 %q · 브랜치 %q 를 받았다", c.remote, c.branch)
		}
	}
	if r.remoteTip(t) != before {
		t.Fatal("거절해야 할 이름으로 원격이 움직였다")
	}
}

// 서버가 준 원격 이름이라도 이 저장소의 git remote 에 없으면 쓰지 않는다 - 모르는 곳에 push 하지 않는다.
func TestLandPushRefusesRemoteNotInRepo(t *testing.T) {
	r := newPushRig(t)
	for _, name := range []string{"upstream", "origin2", "orig"} {
		_, err := landPush(context.Background(), r.wt, name, "main")
		if err == nil || !strings.Contains(err.Error(), "git remote 에 없다") {
			t.Errorf("모르는 원격 %q 의 오류 %v - git remote 에 없다는 거절이어야 한다", name, err)
		}
	}
}

func TestLandRejectDetailCarriesNoGitText(t *testing.T) {
	if got := landRejectDetail("origin/main", 1); got != "원격 랜딩 push 거절(origin/main) - ff 아님 또는 원격 거절(git 종료 코드 1)" {
		t.Fatalf("고정 사유 %q", got)
	}
}

func TestLandPushTargetPrefersServerProcedure(t *testing.T) {
	if rm, br, err := landPushTarget(&service.LandProcedure{Remote: "origin", Branch: "trunk"}); err != nil || rm != "origin" || br != "trunk" {
		t.Fatalf("(%q, %q, %v) - 서버가 낸 브랜치여야 한다", rm, br, err)
	}
	if _, _, err := landPushTarget(&service.LandProcedure{Remote: "origin"}); err == nil {
		t.Fatal("서버가 브랜치를 모르는데 push 대상을 지었다")
	}
}

// ── CLI → REST → 원장 ──

func TestFdLandPushReportsOkWithRemoteConfirmation(t *testing.T) {
	r := newPushRig(t)
	t.Chdir(r.wt)
	h := newHarness(t)
	head := pgit(t, r.wt, "rev-parse", "HEAD")
	code, out := h.runAs("cc-push", "land", "--push")
	if code != 0 {
		t.Fatalf("fd land --push 가 %d 로 끝났다:\n%s", code, out)
	}
	mustContain(t, "push stdout", out, "네 차례다", "원격 확인: origin/main", "반납했다")
	if got := r.remoteTip(t); got != head {
		t.Fatalf("원격 main = %s, HEAD = %s", got, head)
	}
	if rows := laneLive(t, h); len(rows) != 0 {
		t.Fatalf("보고했는데 줄에 %d행이 남았다", len(rows))
	}
	kind, detail := lastLandingRow(t, h)
	if kind != string(model.LandingLeftOK) || !strings.Contains(detail, head) || !strings.Contains(detail, "원격 확인") {
		t.Fatalf("줄 행 (%q, %q) - ok 와 push 한 sha · 원격 확인이어야 한다", kind, detail)
	}
}

func TestFdLandPushRejectedReportsFail(t *testing.T) {
	r := newPushRig(t)
	r.rejectPushes(t)
	t.Chdir(r.wt)
	h := newHarness(t)
	code, out := h.runAs("cc-push", "land", "--push")
	if code == 0 {
		t.Fatalf("거절됐는데 0 으로 끝났다:\n%s", out)
	}
	mustContain(t, "push stdout", out, "원격이 push 를 거절했다", "다시 줄 서라", "leak-token-123")
	kind, detail := lastLandingRow(t, h)
	if kind != string(model.LandingLeftFail) || !strings.Contains(detail, "push 거절") || !strings.Contains(detail, "종료 코드") {
		t.Fatalf("줄 행 (%q, %q) - fail 과 고정 사유 · 종료 코드여야 한다", kind, detail)
	}
	// git 오류 원문(원격 주소의 사용자 정보 · 토큰)은 단말에만 찍고 서버 원장에는 안 보낸다.
	if strings.Contains(detail, "leak-token") || strings.Contains(detail, "fast-forward") {
		t.Fatalf("줄 행 사유 %q 에 git 오류 원문이 실렸다", detail)
	}
}

func TestFdLandPushNeedRebaseKeepsTheLane(t *testing.T) {
	r := newPushRig(t)
	r.advanceRemote(t)
	t.Chdir(r.wt)
	h := newHarness(t)
	code, out := h.runAs("cc-push", "land", "--push")
	if code == 0 {
		t.Fatalf("rebase 앞인데 0 으로 끝났다:\n%s", out)
	}
	mustContain(t, "push stdout", out, "git rebase origin/main")
	if rows := laneLive(t, h); len(rows) != 1 {
		t.Fatalf("rebase 를 시켰는데 줄 행이 %d 다 - 레인은 쥔 채여야 한다", len(rows))
	}
	if _, held := laneHolder(t, h); !held {
		t.Fatal("rebase 를 시켰는데 레인을 놓았다")
	}
}

func TestFdLandPushRefusesWithOtherModes(t *testing.T) {
	h := newHarness(t)
	if code, out := h.runAs("cc-push", "land", "--push", "--ok"); code != 2 {
		t.Fatalf("--push --ok 가 %d 로 끝났다 - 2 여야 한다:\n%s", code, out)
	}
	if code, out := h.runAs("cc-push", "land", "--push", "--resource", "env:db"); code != 2 {
		t.Fatalf("--push --resource 가 %d 로 끝났다 - 2 여야 한다:\n%s", code, out)
	}
}

// lastLandingRow 는 이 프로젝트에서 마지막으로 닫힌 줄 행의 종류 · 사유다.
func lastLandingRow(t *testing.T, h *harness) (kind, detail string) {
	t.Helper()
	row := h.st.DB().QueryRowContext(context.Background(),
		`SELECT coalesce(left_kind,''), coalesce(left_detail,'') FROM landing_queue WHERE project = $1 AND left_at IS NOT NULL ORDER BY id DESC LIMIT 1`, h.project)
	if err := row.Scan(&kind, &detail); err != nil {
		t.Fatalf("닫힌 줄 행을 못 읽었다: %v", err)
	}
	return kind, detail
}
