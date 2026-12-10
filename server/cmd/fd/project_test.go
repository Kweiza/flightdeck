package main

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/store"
)

// TestProjectLsPrintsAxisAndCounts 는 ls 의 출력 계약이다.
// 사람이 이 표를 보고 무엇을 보관하고 무엇을 지울지 정한다.
func TestProjectLsPrintsAxisAndCounts(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	// ★ 브리프 원안은 h.project(harness 의 기본 프로젝트 id) 를 등록하지 않고 출력에서
	// 그 id 를 찾았다 — harness 는 프로젝트를 자동 등록하지 않는다
	// (claim_release_seam_test.go 의 deadClaim 이 같은 이유로 매번 UpsertProject 를 부른다).
	// 등록 없이는 ListProjects 가 h.project 를 안 내서 이 단정이 항상 실패한다.
	if err := h.st.UpsertProject(ctx, model.Project{
		ID: h.project, Path: "/tmp/" + h.project, DefaultBranch: "main",
	}); err != nil {
		t.Fatalf("프로젝트 등록 실패: %v", err)
	}
	if err := h.st.UpsertProject(ctx, model.Project{
		ID: "junk", Path: "/tmp/junk", DefaultBranch: "main",
	}); err != nil {
		t.Fatalf("프로젝트 등록 실패: %v", err)
	}
	if _, err := h.st.SetProjectView(ctx, "junk", store.Actor{}, time.Now, store.ProjectViewTo(time.Time{}, time.Now().UTC())); err != nil {
		t.Fatalf("보관 실패: %v", err)
	}

	code, out := h.run("", "project", "ls")
	if code != 0 {
		t.Fatalf("종료코드 %d, 기대 0\n%s", code, out)
	}
	for _, want := range []string{h.project, "junk", "보관"} {
		if !strings.Contains(out, want) {
			t.Fatalf("출력에 %q 가 없다 — 사람이 이 표로 판단한다\n%s", want, out)
		}
	}
	// ★ 지울 수 있는지를 출력이 말해야 한다. 안 그러면 사람이 rm 을 쳐 보고서야 안다.
	//
	// "판단" 이 아니라 "지울 수 없다" 로 잰다 — "판단" 은 표 헤더(project.go:82 의 "판단"
	// 열 이름)에도 있어서, 이 삭제-한계 꼬리 문장(project.go:119-121, Fprintln 둘)을
	// 통째로 지워도 헤더의 "판단" 하나로 이 단정이 계속 통과했다(리뷰가 지적: 이 단정이
	// 공회전했다). "지울 수 없다" 는 꼬리 문장에만 있고 헤더·행 어디에도 안 나온다 —
	// 검출력을 실측으로 확인했다(아래 report 의 "돌린 명령" 절, project.go 의 119-121행을
	// 지우고 이 시험이 실제로 빨개지는지 봤다).
	//
	// ★ 좌표는 최종 리뷰 Important-2 로 "교차판단" 열과 한계 셋을 다 말하는 꼬리 문장이
	// 생기면서 다시 움직였다 — 이 주석을 고칠 때마다 실물을 열어 줄번호를 확인해라
	// (최종 리뷰 Minor-4, 이 저장소가 관문까지 세워 이미 두 번 청소한 부류다).
	if !strings.Contains(out, "지울 수 없다") {
		t.Fatalf("출력이 삭제의 한계를 안 말한다\n%s", out)
	}
	// ★ 최종 리뷰 Important-2: 교차 판단(judgment_foreign) 축도 이 표가 실제로 드러내는지
	// 잰다. h.project 의 세션을 "other" 프로젝트의 판단이 가리키게 만들어 ForeignJudgments
	// 를 1로 만든다 — internal/store/project_remove_test.go 의
	// TestRemoveProjectRefusesRaceViaInternalRejudge 픽스처(다른 프로젝트의 판단이 이
	// 프로젝트의 세션을 가리키게 만드는 것)와 같은 모양이다.
	if err := h.st.UpsertProject(ctx, model.Project{
		ID: "other", Path: "/tmp/other", DefaultBranch: "main",
	}); err != nil {
		t.Fatalf("프로젝트 등록 실패: %v", err)
	}
	if err := h.st.UpsertMachine(ctx, model.Machine{ID: "m1", Hostname: "h"}); err != nil {
		t.Fatalf("머신 등록 실패: %v", err)
	}
	sess, _, err := h.st.OpenSession(ctx, h.project, "m1", "/tmp/"+h.project, "cc1", "", time.Time{})
	if err != nil {
		t.Fatalf("세션 열기 실패: %v", err)
	}
	if _, err := h.st.AddJudgment(ctx, model.Judgment{
		Project: "other", SessionID: sess.ID, Kind: model.JudgmentDecision,
		Body: h.project + " 의 세션을 가리키는 남의 판단",
	}); err != nil {
		t.Fatalf("교차 판단 저장 실패: %v", err)
	}

	code, out = h.run("", "project", "ls")
	if code != 0 {
		t.Fatalf("종료코드 %d, 기대 0\n%s", code, out)
	}
	if !strings.Contains(out, "교차판단") {
		t.Fatalf("교차 판단 열 이름이 표에 없다\n%s", out)
	}
	// ★ 정규식으로 "1" 하나를 줄 어디서나 찾지 않는다 — 세션도 이미 1건이라(위에서 연 것)
	// 값만 보면 어느 열의 1인지 안 갈린다. 열 순서(project.go 의 join 순서: id·상태·항목·
	// 세션·판단·교차판단)대로 필드를 갈라 여섯째 칸을 직접 짚는다.
	found := false
	for _, line := range strings.Split(out, "\n") {
		if !strings.HasPrefix(line, h.project+" ") {
			continue // 접두만 같은 다른 id(예: "testproj2")를 피한다
		}
		f := strings.Fields(line)
		if len(f) < 6 {
			t.Fatalf("%s 행의 칸 수가 %d 다 — 6개(id·상태·항목·세션·판단·교차판단) 이상을 기대했다\n%s",
				h.project, len(f), line)
		}
		if f[5] != "1" {
			t.Fatalf("%s 행의 교차판단 칸이 %q 다 — 1을 기대했다(항목·판단은 0이어도 남의 판단이 "+
				"이 프로젝트의 세션을 가리키면 여전히 못 지운다)\n%s", h.project, f[5], line)
		}
		found = true
		break
	}
	if !found {
		t.Fatalf("%s 의 표 행을 못 찾았다\n%s", h.project, out)
	}
}

// TestProjectRmNeedsReason 은 사유 없는 삭제를 CLI 가 먼저 막는다는 단정이다.
func TestProjectRmNeedsReason(t *testing.T) {
	h := newHarness(t)
	code, out := h.run("", "project", "rm", "--project", "junk")
	if code != 2 {
		t.Fatalf("종료코드 %d, 기대 2\n%s", code, out)
	}
	if !strings.Contains(out, "사유") {
		t.Fatalf("무엇이 없어서 막혔는지를 안 말한다\n%s", out)
	}
}

// TestProjectRmRefusesUnknownProjectWithoutSuggestingYes 는 리뷰 #5 다: 등록되지 않은
// 프로젝트는 카운트가 전부 0이라 판정만 보면 통과하는데, 존재 확인이 없으면 "확인이
// 없다 … --yes 를 붙여라"가 그대로 나가 **없는 것을 지우라고 권하는** 꼴이 된다.
func TestProjectRmRefusesUnknownProjectWithoutSuggestingYes(t *testing.T) {
	h := newHarness(t)
	code, out := h.run("", "project", "rm", "--project", "no-such-project", "--reason", "오타 테스트")
	if code != 1 {
		t.Fatalf("종료코드 %d, 기대 1\n%s", code, out)
	}
	if strings.Contains(out, "--yes") {
		t.Fatalf("없는 프로젝트에 --yes 를 권했다\n%s", out)
	}
}

// TestProjectRmPointsAtTheAdminScreen 은 CLI → REST → 판정 이음매를 잰다: 프로젝트 지우기는 인증 단계와 상관없이 관리자의 브라우저
// 로그인만 하므로(auth.JudgeProjectAdmin), 이 하네스의 무인증 전환 서버에서 fd project rm 은 세기(--yes 없이)도 지우기도 거절되고, 서버
// 셈 대신 관리자 계정을 만들어 관리 화면에서 하는 길을 말하며, 원장은 그대로다. 셈 · 판단 막힘 · 참조 무결성 사유 · 실제 지우기는 관리
// 화면 길(api 의 TestProjectRemoveInTransitionModeIsBrowserAdminOnlyToo · store 의 지우기 시험)이 잰다.
func TestProjectRmPointsAtTheAdminScreen(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	if err := h.st.UpsertProject(ctx, model.Project{ID: "junk", Path: "/tmp/junk", DefaultBranch: "main"}); err != nil {
		t.Fatalf("등록 실패: %v", err)
	}
	for _, args := range [][]string{
		{"project", "rm", "--project", "junk", "--reason", "워크트리 잔해다"},
		{"project", "rm", "--project", "junk", "--reason", "워크트리 잔해다", "--yes"},
	} {
		code, out := h.run("", args...)
		if code != 1 || !strings.Contains(out, projectRmAccountRequired) {
			t.Fatalf("%v: 종료코드 %d - 1 과 관리 화면 안내여야 한다\n%s", args, code, out)
		}
		if strings.Contains(out, "event 는 안 지운다") || strings.Contains(out, "지웠다\n") {
			t.Fatalf("%v: 거절인데 셈 · 지운 결과를 찍었다\n%s", args, out)
		}
	}
	if _, err := h.st.GetProject(ctx, "junk"); err != nil {
		t.Fatalf("거절했는데 프로젝트가 없다: %v", err)
	}
}

// TestProjectRmRefusalPointsBrowserOnlyAtTheAdminScreen 은 관리자 기기 토큰의 지우기 거절(403 admin_browser_only)과 공용 토큰 · 무인증의
// 거절(403 admin_account_required)이 서버 글이 아니라 관리 화면으로 보내는(계정이 없으면 만드는 길까지) 고정 안내로 나오는지, 그 밖의
// 거절은 오류 글 그대로인지 잰다.
func TestProjectRmRefusalPointsBrowserOnlyAtTheAdminScreen(t *testing.T) {
	browser := &APIError{Status: 403, Code: auth.CodeAdminBrowserOnly, Message: "서버 글"}
	line := FailureLine("지우지 못했다", browser, projectRmRefusal)
	if line != "지우지 못했다: "+projectRmBrowserOnly || !strings.Contains(line, "/admin") || strings.Contains(line, "서버 글") {
		t.Fatalf("admin_browser_only 안내 = %q", line)
	}
	account := &APIError{Status: 403, Code: auth.CodeAdminAccountRequired, Message: "서버 글"}
	line = FailureLine("지우지 못했다", account, projectRmRefusal)
	if line != "지우지 못했다: "+projectRmAccountRequired || strings.Contains(line, "서버 글") {
		t.Fatalf("admin_account_required 안내 = %q", line)
	}
	for _, want := range []string{"fd admin bootstrap --login", "fd admin recover", "/login", "/admin"} {
		if !strings.Contains(line, want) {
			t.Errorf("admin_account_required 안내에 길(%s)이 없다: %q", want, line)
		}
	}
	other := &APIError{Status: 403, Code: auth.CodeAdminOnly, Message: "관리자만 한다"}
	if got := FailureLine("지우지 못했다", other, projectRmRefusal); got != "지우지 못했다: "+other.Error() {
		t.Fatalf("admin_only 는 오류 글 그대로여야 한다: %q", got)
	}
}
