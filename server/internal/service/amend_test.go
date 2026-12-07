package service

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/store"
)

// TestAmendRefusesEmptyPatch 는 축을 하나도 안 준 요청을 거절하는지 본다.
//
// MCP 에서 정상 도달 가능한 갈래다 — amend 도구의 필수 인자는 item_id·reason 뿐이라
// 셋을 다 안 준 호출이 그대로 여기까지 온다. RefusedError 가 아니면 500 으로 나가고
// 이 문구 대신 "서버 내부 오류다"만 사용자에게 간다.
func TestAmendRefusesEmptyPatch(t *testing.T) {
	s, st := newSvc(t)
	mustAddItem(t, st, model.Item{Project: "p1", ID: "i1", Title: "제목", Body: "본문"})

	_, err := s.AmendItem(ctx(), AmendInput{
		Project: "p1", ItemID: "i1", Reason: "r",
	})
	var re *RefusedError
	if !errors.As(err, &re) {
		t.Fatalf("RefusedError 가 아니다: %#v", err)
	}
	if !strings.Contains(re.Reason, "하나는") {
		t.Errorf("사유가 %q다 — 무엇을 줘야 하는지 말해야 한다", re.Reason)
	}
	if re.Guidance == "" {
		t.Error("Guidance 가 비었다 — 이 저장소는 거절에 처방을 함께 낸다")
	}
}

// TestAmendRefusesEmptyReason 은 사유 없는 수정을 거절하는지 본다.
func TestAmendRefusesEmptyReason(t *testing.T) {
	s, st := newSvc(t)
	mustAddItem(t, st, model.Item{Project: "p1", ID: "i1", Title: "제목", Body: "본문"})

	title := "새 제목"
	_, err := s.AmendItem(ctx(), AmendInput{
		Project: "p1", ItemID: "i1", Title: &title, Reason: "   ",
	})
	var re *RefusedError
	if !errors.As(err, &re) {
		t.Fatalf("RefusedError 가 아니다: %#v", err)
	}
	if !strings.Contains(re.Reason, "사유") {
		t.Errorf("사유가 %q다", re.Reason)
	}
}

// TestAmendReportsActualChange 는 응답이 요청이 아니라 실제 변화분을 내는지 본다.
func TestAmendReportsActualChange(t *testing.T) {
	s, st := newSvc(t)
	mustAddItem(t, st, model.Item{Project: "p1", ID: "i1", Title: "원래 제목", Body: "원래 본문"})

	same := "원래 제목"
	res, err := s.AmendItem(ctx(), AmendInput{
		Project: "p1", ItemID: "i1", Title: &same, Reason: "r",
	})
	if err != nil {
		t.Fatalf("고치지 못했다: %v", err)
	}
	if len(res.Changed) != 0 {
		t.Errorf("Changed 가 %v다 — 같은 값 재지정은 변화가 아니다", res.Changed)
	}
	if res.Rev != 1 {
		t.Errorf("rev 가 %d다 — 변화가 없어도 개정 행은 쌓인다(사유가 원장에 남아야 한다)", res.Rev)
	}
	// Before·Item 을 지워도(할당 자체를 빼도) 위 두 단정은 여전히 초록이다 —
	// 이 값들이 실제로 채워지는지는 따로 재야 한다.
	if res.Before.Title != "원래 제목" || res.Before.Body != "원래 본문" {
		t.Errorf("Before 가 %+v다 — 고치기 직전의 값이어야 한다", res.Before)
	}
	if res.Item.Title != "원래 제목" || res.Item.Body != "원래 본문" {
		t.Errorf("Item 이 %+v다 — 되읽은 값이어야 한다", res.Item)
	}
}

// TestAmendPathsReportsOverlaps 는 경로를 고쳤을 때 겹치게 된 세션이 응답에 오는지 본다.
//
// 이 축이 없으면 고친 사람이 남의 화면을 움직였다는 사실을 알 경로가 하나도 없다.
// 살아 있는 세션은 pick_test.go 의 TestPickReportsOverlapWithoutFilteringIt 과 같은
// 방식으로 만든다 — 세션을 열고 그 세션이 문제의 경로를 만졌다고 비트를 찍는다.
func TestAmendPathsReportsOverlaps(t *testing.T) {
	s, _ := newSvc(t)
	repo, wt := newRepoWithWorktree(t, "feat")

	me := openSession(t, s, "p1", repo, wt, "cc-1", "나")
	other := openSession(t, s, "p1", repo, repo, "cc-2", "다른세션")
	if err := s.Beat(ctx(), other.Session.ID, model.SignalTool,
		[]string{filepath.Join(repo, "server", "internal", "api", "x.go")}); err != nil {
		t.Fatalf("비트 실패: %v", err)
	}
	addItem(t, s, "p1", "i1", []string{"old/"}, nil)

	paths := []string{"server/internal/api/"}
	res, err := s.AmendItem(ctx(), AmendInput{
		Project: "p1", SessionID: me.Session.ID, ItemID: "i1", Paths: &paths, Reason: "리네임 추종",
	})
	if err != nil {
		t.Fatalf("고치지 못했다: %v", err)
	}
	if len(res.Overlaps) == 0 {
		t.Error("겹침이 비었다 — 방금 남의 경로로 옮겨 놓고 그 사실을 응답이 안 낸다")
	}
	if len(res.Overlaps) != 1 || res.Overlaps[0].SessionID != other.Session.ID {
		t.Fatalf("겹침 대상이 틀렸다: %+v", res.Overlaps)
	}
}

// TestAmendPathsUnchangedReportsNoOverlaps 는 paths 를 안 건드리면 겹침을 아예 안
// 내는지 본다 — 냈으면 그 겹침은 이 수정이 만든 것이 아니라 원래 있던 사실인데,
// 응답에 실으면 고친 사람이 자기가 방금 만든 겹침으로 잘못 읽는다.
func TestAmendPathsUnchangedReportsNoOverlaps(t *testing.T) {
	s, _ := newSvc(t)
	repo, wt := newRepoWithWorktree(t, "feat")

	me := openSession(t, s, "p1", repo, wt, "cc-1", "나")
	other := openSession(t, s, "p1", repo, repo, "cc-2", "다른세션")
	if err := s.Beat(ctx(), other.Session.ID, model.SignalTool,
		[]string{filepath.Join(repo, "shared", "x.go")}); err != nil {
		t.Fatalf("비트 실패: %v", err)
	}
	// 항목의 경로가 이미 겹친다 — 하지만 이번 amend 는 title 만 고친다.
	addItem(t, s, "p1", "i1", []string{"shared/"}, nil)

	title := "새 제목"
	res, err := s.AmendItem(ctx(), AmendInput{
		Project: "p1", SessionID: me.Session.ID, ItemID: "i1", Title: &title, Reason: "제목만 고친다",
	})
	if err != nil {
		t.Fatalf("고치지 못했다: %v", err)
	}
	if len(res.Overlaps) != 0 {
		t.Errorf("Overlaps 가 %+v다 — paths 를 안 건드렸으니 비어야 한다", res.Overlaps)
	}
}

// TestAmendPathsReportsSiblingProjectOverlap 은 **형제 프로젝트**의 살아 있는 세션도
// 겹침에 잡히는지 본다(board.go 의 liveOverlapSessions 안 siblingLive 블록).
//
// TestAmendPathsReportsOverlaps·TestAmendPathsUnchangedReportsNoOverlaps 둘 다 같은
// 프로젝트 안의 세션만 쓴다 — 그래서 siblingLive 블록을 통째로 지워도 그 둘은
// 초록으로 남는다(리뷰 I-2). 워크스페이스 명부(newWSFixture, workspace_behavior_test.go)
// 위에서 형제 프로젝트의 세션이 실제로 겹침에 실리는지를 이 시험이 잠근다.
func TestAmendPathsReportsSiblingProjectOverlap(t *testing.T) {
	f := newWSFixture(t)

	// 형제 프로젝트(search-api, 디렉토리는 member-a) 세션이 자기 좌표로 파일을 만진다.
	if err := f.svc.Beat(ctx(), f.memberASes, model.SignalTool,
		[]string{filepath.Join(f.root, "member-a", "server", "foo.go")}); err != nil {
		t.Fatalf("비트 실패: %v", err)
	}
	addItem(t, f.svc, "repo", "i1", []string{"old/"}, nil)

	// 루트 좌표계에서 형제 세션이 만진 자리로 옮긴다(PathAsSeenFrom 의 그 변환 —
	// TestOverlapCrossesTheWorkspace 가 같은 변환을 처방 경로에서 이미 확인했다).
	paths := []string{"member-a/"}
	res, err := f.svc.AmendItem(ctx(), AmendInput{
		Project: "repo", SessionID: f.rootSess, ItemID: "i1", Paths: &paths, Reason: "형제 겹침 시험",
	})
	if err != nil {
		t.Fatalf("고치지 못했다: %v", err)
	}
	found := false
	for _, ov := range res.Overlaps {
		if ov.SessionID == f.memberASes {
			found = true
		}
	}
	if !found {
		t.Fatalf("형제 프로젝트 세션(%s)과의 겹침이 안 잡혔다: %+v", f.memberASes, res.Overlaps)
	}
}

// TestAmendExcludesSiblingCardFromOverlap 은 **같은 대화(cc)의 다른 카드**를 겹침에서
// 빼는지 본다(board.go 의 liveOverlapSessions 안 selfCCOf(cards, self) 호출).
//
// TestAmendPathsReportsOverlaps 는 self 카드가 하나뿐이라 selfCC 를 `""` 로 되돌려도
// 초록이다(리뷰 I-3) — 그 mutant 를 실제로 잡으려면 같은 cc 로 카드 두 장을 만들어야
// 한다. 재현하는 모양은 pick_test.go 의 TestPickDoesNotReportSiblingCardAsOverlap 과
// 같다(cc 표류·워크트리 갈림으로 한 대화가 카드 두 장이 된 실측 상태).
func TestAmendExcludesSiblingCardFromOverlap(t *testing.T) {
	s, _ := newSvc(t)
	repo, wt := newRepoWithWorktree(t, "feat")

	me := openSession(t, s, "p1", repo, wt, "cc-1", "내 카드")
	sibling := openSession(t, s, "p1", repo, repo, "cc-1", "같은 대화의 다른 카드")
	other := openSession(t, s, "p1", repo, repo, "cc-2", "진짜 남")

	// 형제와 남이 같은 경로를 만진다 — selfCC 판정이 안 돌면 둘 다 겹침으로 나온다.
	for _, id := range []string{sibling.Session.ID, other.Session.ID} {
		if err := s.Beat(ctx(), id, model.SignalTool,
			[]string{filepath.Join(repo, "server", "internal", "api", "x.go")}); err != nil {
			t.Fatalf("비트 실패: %v", err)
		}
	}
	addItem(t, s, "p1", "i1", []string{"old/"}, nil)

	paths := []string{"server/internal/api/"}
	res, err := s.AmendItem(ctx(), AmendInput{
		Project: "p1", SessionID: me.Session.ID, ItemID: "i1", Paths: &paths, Reason: "겹침 재기",
	})
	if err != nil {
		t.Fatalf("고치지 못했다: %v", err)
	}
	for _, ov := range res.Overlaps {
		if ov.SessionID == sibling.Session.ID {
			t.Fatalf("형제 카드가 겹침으로 나왔다 — 세션이 자기 자신과 조율하라는 화면이다: %+v", res.Overlaps)
		}
	}
	// ★ 형제를 뺀 것과 축을 통째로 꺼서 아무도 안 걸린 것을 가른다 — 진짜 남은 남아야 한다.
	if len(res.Overlaps) != 1 || res.Overlaps[0].SessionID != other.Session.ID {
		t.Fatalf("진짜 남과의 겹침이 사라졌다 — 형제를 빼면서 축을 통째로 껐다: %+v", res.Overlaps)
	}
}

// TestAmendOverlapsDeriveFailureUsesTheOverlapsAxis 는 겹침 계산이 실패했을 때
// Derived.Failures 의 축 이름이 정확히 "overlaps" 인지 잠근다.
//
// 이 이름은 다음 태스크(렌더러)가 deriveFailed(res.Derived, "overlaps") 로 읽을
// 이름이다 — 이름이 조용히 바뀌면 렌더가 "못 셌다"를 "0건"으로 찍는데 아무도 안
// 잡는다(0 과 못 잼을 가르는 것이 이 축의 요점이다, 리뷰 M-3).
//
// 실패는 실물로 만든다: signal 표를 지운다. sessionCards→ListLive 가 그 표를
// 직접 질의문에 넣어 쓰므로 표가 없으면 하드 에러가 난다. item·item_revision·
// project 는 안 건드리므로 **쓰기와 되읽기는 그대로 성공한다** — 겹침 축만 골라
// 실패시키는 것이 이 시험의 핵심이다(item 축까지 같이 죽으면 재려던 것을 못 가른다).
func TestAmendOverlapsDeriveFailureUsesTheOverlapsAxis(t *testing.T) {
	s, st := newSvc(t)
	mustAddItem(t, st, model.Item{Project: "p1", ID: "i1", Title: "t", Body: "b", Paths: []string{"old/"}})

	if _, err := st.DB().ExecContext(ctx(), "DROP TABLE signal"); err != nil {
		t.Fatalf("signal 표 제거 실패: %v", err)
	}

	paths := []string{"new/"}
	res, err := s.AmendItem(ctx(), AmendInput{
		Project: "p1", ItemID: "i1", Paths: &paths, Reason: "파생 실패 축 이름 고정",
	})
	if err != nil {
		t.Fatalf("쓰기까지 실패했다 — 파생 실패가 결과를 죽이면 안 된다: %v", err)
	}
	if res.Rev != 1 {
		t.Fatalf("rev=%d — 쓰기 자체는 성공했어야 한다(signal 표는 item 과 무관하다)", res.Rev)
	}
	if res.Item.Title != "t" {
		t.Fatalf("되읽기(item 축)까지 실패한 것 같다 — 겹침 축만 죽였어야 한다: %+v", res.Item)
	}
	found := false
	for _, f := range res.Derived.Failures {
		if f.Axis == "overlaps" {
			found = true
		}
	}
	if !found {
		t.Fatalf("겹침 파생이 실패했는데 축 이름이 'overlaps' 로 안 잡혔다: %+v", res.Derived.Failures)
	}
}

// TestAmendOverlapsPartialWhenRosterFails 는 **셋째 상태**(덜 쟀다)의 전제를 잠근다:
// 명부(Roster) 조회만 실패시키면 — sessionCards 는 멀쩡하므로 — 이 프로젝트 안의
// 겹침 계산은 그대로 성공하고, Derived.Failures 에는 "workspace" 만 서고 "overlaps"는
// 안 선다. 이 전제가 깨지면(둘 다 서거나 둘 다 안 서면) 렌더 층이 "못 셌다"와
// "덜 쟀다"를 가를 신호 자체가 없어진다.
//
// 실패는 실물로 만든다: project_member 표를 지운다. Roster→WorkspaceMembers 가 그
// 표를 직접 질의해서 표가 없으면 하드 에러가 난다. signal 표는 안 건드리므로
// sessionCards(→ ListLive)는 그대로 성공하고, 이 프로젝트 안의 실제 겹침 하나를
// 미리 만들어 그 값이 안 사라지는지까지 함께 잰다.
func TestAmendOverlapsPartialWhenRosterFails(t *testing.T) {
	s, st := newSvc(t)
	repo := newRepo(t)
	openSession(t, s, "p1", repo, repo, "cc-seed", "")
	mustAddItem(t, st, model.Item{Project: "p1", ID: "i1", Title: "t", Body: "b", Paths: []string{"old/"}})

	// 이 프로젝트 안에 실제 겹침 하나를 만든다 — 형제를 못 봐도 이 프로젝트 것은
	// 그대로 세어야 한다는 것이 이 시험의 핵심이다.
	other := openSession(t, s, "p1", repo, repo, "cc-other", "")
	if err := s.Beat(ctx(), other.Session.ID, model.SignalTool, []string{"shared/x.go"}); err != nil {
		t.Fatalf("남 세션 신호 실패: %v", err)
	}

	if _, err := st.DB().ExecContext(ctx(), "DROP TABLE project_member"); err != nil {
		t.Fatalf("project_member 표 제거 실패: %v", err)
	}

	paths := []string{"shared/x.go"}
	res, err := s.AmendItem(ctx(), AmendInput{
		Project: "p1", ItemID: "i1", Paths: &paths, Reason: "명부 조회 실패 시연",
	})
	if err != nil {
		t.Fatalf("쓰기까지 실패했다 — 파생 실패가 결과를 죽이면 안 된다: %v", err)
	}
	if len(res.Overlaps) != 1 {
		t.Fatalf("이 프로젝트 안의 겹침 자체를 못 셌다 — 명부 실패는 형제만 놓쳐야 한다: %+v", res.Overlaps)
	}
	var haveWorkspace, haveOverlaps bool
	for _, f := range res.Derived.Failures {
		switch f.Axis {
		case "workspace":
			haveWorkspace = true
		case "overlaps":
			haveOverlaps = true
		}
	}
	if !haveWorkspace {
		t.Fatalf("명부 조회가 실패했는데 workspace 축이 안 잡혔다: %+v", res.Derived.Failures)
	}
	if haveOverlaps {
		t.Fatalf("이 프로젝트 계산은 성공했는데 overlaps 축까지 실패로 잡혔다 — "+
			"그러면 렌더가 '덜 쟀다'가 아니라 '완전히 못 셌다'로 읽는다: %+v", res.Derived.Failures)
	}
}

// TestAmendSkipsOverlapComputationWhenPathsAreEmptied 는 새 경로가 **빈 목록**이면
// 겹침 계산 자체를 안 돌리는지 본다(재리뷰 4번째 상태, 2026-09-16).
//
// 경로가 없는 항목은 겹칠 대상이 원리적으로 없다(RenderAdd 가 이미 그렇게 말한다).
// 그런데 liveOverlapSessions(board.go)는 paths 를 인자로 안 받는다 — 세션 카드·
// 로스터 조회일 뿐이라 그 실패는 **경로 개수와 무관하게** 일어난다. 계산을 안
// 막으면 "paths: []" 상태에서도 이 실패가 날 수 있고, 그러면 렌더 응답이 본문
// ("경로가 없으니 볼 것도 없다")과 꼬리("몰라서 못 봤다, 0이라고 넘겨짚지 마라")로
// 갈려 부딪힌다 — 이 시험은 그 갈래에 애초에 안 들어가는 것을 잠근다.
//
// signal 표를 지워 **계산을 실제로 시도하면 반드시 실패하는** 상태를 만든다
// (TestAmendOverlapsDeriveFailureUsesTheOverlapsAxis 와 같은 실패 실물) — 그런데도
// Derived.Failures 에 "overlaps" 가 없으면 계산이 아예 안 돈 것이 증명된다(축이
// 실패 없이 조용히 넘어간 것이 아니라, 시도조차 안 했다는 뜻이다).
func TestAmendSkipsOverlapComputationWhenPathsAreEmptied(t *testing.T) {
	s, st := newSvc(t)
	mustAddItem(t, st, model.Item{Project: "p1", ID: "i1", Title: "t", Body: "b", Paths: []string{"old/"}})

	if _, err := st.DB().ExecContext(ctx(), "DROP TABLE signal"); err != nil {
		t.Fatalf("signal 표 제거 실패: %v", err)
	}

	empty := []string{}
	res, err := s.AmendItem(ctx(), AmendInput{
		Project: "p1", ItemID: "i1", Paths: &empty, Reason: "경로를 비운다",
	})
	if err != nil {
		t.Fatalf("쓰기까지 실패했다 — signal 표 제거는 item 과 무관해야 한다: %v", err)
	}
	if len(res.Item.Paths) != 0 {
		t.Fatalf("경로가 실제로 안 비었다: %v", res.Item.Paths)
	}
	if !containsString(res.Changed, "paths") {
		t.Fatalf("paths 가 바뀐 축으로 안 잡혔다: %v", res.Changed)
	}
	if res.Overlaps != nil {
		t.Fatalf("경로가 없는데 Overlaps 가 nil 이 아니다 — 계산을 돌린 흔적이다: %+v", res.Overlaps)
	}
	for _, f := range res.Derived.Failures {
		if f.Axis == "overlaps" {
			t.Fatalf("경로가 없는데 overlaps 축 실패가 남았다 — 계산 자체를 안 돌렸어야 한다: %+v", f)
		}
	}
}

// ─────────────────────────────────────────────────────────────────────────────
// 좌표계 관문 — add 가 거절하는 것을 amend 도 거절한다
// ─────────────────────────────────────────────────────────────────────────────

// TestAmendRejectsNonSlashCoordinatePaths 는 `add` 가 막는 좌표계를 이 동사도 막는지 본다.
//
// ★ 입력 표는 `TestAddItemRejectsNonSlashCoordinatePaths`(pick_test.go)의 것과 **글자
// 그대로 같다.** 그래야 "두 표면이 같은 것을 거절한다"가 시험 코드에서 눈으로 드러난다.
// 갈리면 그것이 §11 이 경계한 실패 — 표면마다 무엇을 할 수 있나가 다른 것 — 이고,
// 이 동사는 **그 경계 위에서 열렸으므로** 갈리는 순간 자기가 막으려던 것을 자기가 만든다.
//
// ★ 왜 조용한가. paths 는 겹침 판정의 입력이라, 좌표계가 어긋나면 오류가 아니라
// **"겹침 없음"** 이 나온다 — 정상 응답과 구분되지 않는다. 이 저장소는 그 부류로 증분
// 005·006 백필까지 쳤다.
func TestAmendRejectsNonSlashCoordinatePaths(t *testing.T) {
	cases := []struct {
		name  string
		paths []string
		want  string
	}{
		{"드라이브 절대경로", []string{`C:\repo\x.go`}, "드라이브 절대경로"},
		{"UNC", []string{`\\host\share\x.go`}, "UNC"},
		{"상대 백슬래시", []string{`internal\api\x.go`}, "백슬래시"},
		{"정상 경로 뒤에 섞여 있어도", []string{"internal/api/x.go", `b\c.go`}, "백슬래시"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s, st := newSvc(t)
			mustAddItem(t, st, model.Item{Project: "p1", ID: "i1", Title: "제목", Body: "본문"})

			paths := c.paths
			_, err := s.AmendItem(ctx(), AmendInput{
				Project: "p1", ItemID: "i1", Paths: &paths, Reason: "경로 리네임 추종",
			})
			// RefusedError 여야 한다 — 이 갈래는 MCP 에서 정상 도달 가능하다(paths 는
			// 선택 인자다). 평범한 error 면 400 이 아니라 500 "서버 내부 오류다"가 나간다.
			var re *RefusedError
			if !errors.As(err, &re) {
				t.Fatalf("RefusedError 가 아니다: %#v", err)
			}
			if !strings.Contains(re.Reason, c.want) {
				t.Fatalf("사유 %q 가 원인(%q)을 안 짚는다", re.Reason, c.want)
			}
			if re.Guidance == "" {
				t.Error("Guidance 가 비었다 — 이 저장소는 거절에 처방을 함께 낸다")
			}

			// ★ 관문이 **쓰기 전에** 서야 한다. 거절 문구만 맞고 쓰기가 이미 났으면
			//   항목은 나쁜 좌표계를 가진 채 남고 개정 이력에 행 하나가 헛되이 쌓인다.
			it, gerr := st.GetItem(ctx(), "p1", "i1")
			if gerr != nil {
				t.Fatalf("항목 되읽기 실패: %v", gerr)
			}
			if len(it.Paths) != 0 {
				t.Fatalf("거절했는데 경로가 쓰였다 — 관문이 쓰기 뒤에 섰다: %v", it.Paths)
			}
		})
	}
}

// TestAmendWithoutPathsSkipsTheCoordinateGate 는 paths 를 **안 준** 호출이 이 관문에
// 안 걸리는지 본다.
//
// 항목이 이미 나쁜 좌표계의 경로를 갖고 있어도 그렇다 — 레거시 이관은 그런 경로를
// 거절하지 않고 **그 경로만 버리거나 남기므로**(legacy/plan.go) 실제로 있을 수 있는
// 상태다. 생략된 축까지 재면 그런 항목은 제목 하나도 영영 못 고친다: 고칠 축이 아닌 것이
// 거절 사유가 되는 순간 포인터로 받은 의미(nil = 안 건드린다)가 사라진다.
func TestAmendWithoutPathsSkipsTheCoordinateGate(t *testing.T) {
	s, st := newSvc(t)
	mustAddItem(t, st, model.Item{Project: "p1", ID: "i1", Title: "제목", Body: "본문",
		Paths: []string{`legacy\windows\x.go`}})

	title := "고친 제목"
	res, err := s.AmendItem(ctx(), AmendInput{
		Project: "p1", ItemID: "i1", Title: &title, Reason: "제목만 고친다",
	})
	if err != nil {
		t.Fatalf("paths 를 안 줬는데 좌표계 관문에 걸렸다: %v", err)
	}
	if res.Item.Title != title {
		t.Fatalf("제목이 안 고쳐졌다: %q", res.Item.Title)
	}
	// 안 준 축은 그대로 있어야 한다 — 나쁜 좌표계인 채로.
	if len(res.Item.Paths) != 1 || res.Item.Paths[0] != `legacy\windows\x.go` {
		t.Fatalf("생략한 paths 축이 움직였다: %v", res.Item.Paths)
	}
}

// TestConditionalAmendJudgesInsideTheWriteTx 는 조건부 개정의 판정이 쓰기 Tx 안(전역 쓰기 잠금 아래 다시 읽은 행)인지를 못박는다: 앞선 개정 A 가
// 잠금을 쥔 채 아직 커밋하지 않은 사이 B(같은 옛 본문 해시를 기대)가 들어오면, B 는 A 의 커밋을 기다렸다가 바뀐 본문으로 재고 409 다. 판정이
// Tx 밖(잠금 전 커밋된 값 읽기)이면 B 는 그 사이 옛 본문으로 판정을 마치고 A 를 덮는다.
func TestConditionalAmendJudgesInsideTheWriteTx(t *testing.T) {
	s, st := newSvc(t)
	mustAddItem(t, st, model.Item{Project: "p1", ID: "i1", Title: "제목", Body: "원래"})
	held, release, doneA := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	go func() {
		doneA <- st.Tx(ctx(), func(x *store.Tx) error {
			first := "앞선 개정"
			_, err := x.AmendItem("p1", "i1", store.AmendPatch{Body: &first, Reason: "a"}, "")
			close(held)
			<-release
			return err
		})
	}()
	<-held
	doneB := make(chan error, 1)
	go func() {
		body := "조건부"
		_, err := s.AmendItem(ctx(), AmendInput{Project: "p1", ItemID: "i1", Body: &body, Reason: "b",
			ExpectBodySHA256: store.BodyDigest("원래"), ExpectOpen: true})
		doneB <- err
	}()
	time.Sleep(300 * time.Millisecond) // 판정이 Tx 밖이면 B 가 이 사이 커밋된 옛 본문(원래)으로 판정을 마친다
	select {
	case err := <-doneB:
		t.Fatalf("B 가 A 의 쓰기 잠금을 안 기다렸다: %v", err)
	default:
	}
	close(release)
	if err := <-doneA; err != nil {
		t.Fatal(err)
	}
	var ce *store.AmendConditionError
	if err := <-doneB; !errors.As(err, &ce) || ce.Code != store.AmendBodyChanged {
		t.Fatalf("B = %v, want %s", err, store.AmendBodyChanged)
	}
	if it, err := st.GetItem(ctx(), "p1", "i1"); err != nil || it.Body != "앞선 개정" {
		t.Fatalf("본문 = %q %v - A 를 덮었다", it.Body, err)
	}
}
