package service

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/board"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/store"
)

// 진행 화면(Progress · Judgments)의 원장 축을 잰다 - 옛 대시보드의 「지금」 · 큐 표의 종료 선언 · 판단 검색 시험을 서비스 응답으로
// 옮겼다(화면은 이 값을 그대로 그린다).

// TestProgressClaimsKeepHoldersOutsideTheWindow - 선점 · 회수 절은 창 밖 세션의 선점도 싣는다(회수 대상은 오래 조용한 세션이다). 창 밖
// 세션은 git 을 안 읽었다(in_span 거짓 · derive 없음)이고, 사람 묶음에도 그 세션 줄이 나온다.
func TestProgressClaimsKeepHoldersOutsideTheWindow(t *testing.T) {
	now := time.Now().UTC()
	clock := now
	s, st := newSvcWithClock(t, func() time.Time { return clock })
	repo := newRepo(t)
	old := openSession(t, s, "p", repo, repo, "cc-old", "오래된").Session
	addItem(t, s, "p", "x-old", nil, nil)
	if _, err := st.ClaimItem(ctx(), "p", "x-old", old.ID, time.Time{}); err != nil {
		t.Fatal(err)
	}
	clock = now.Add(48 * time.Hour) // 창(기본 2시간)을 한참 넘긴다
	v, err := s.Progress(ctx(), "p")
	if err != nil {
		t.Fatal(err)
	}
	if len(v.Claims) != 1 || v.Claims[0].Item != "x-old" || v.Claims[0].Holder != old.ID {
		t.Fatalf("선점 절 = %+v - 창 밖 세션의 선점이 빠졌다", v.Claims)
	}
	if f := v.Claims[0].Session; !f.Found || f.Window == nil || *f.Window || f.Derive != nil { // 진행 화면은 창을 잰다 - 거짓(창 밖)이지 null 이 아니다
		t.Errorf("창 밖 점유 세션 = %+v - 행은 있고 · 창 밖이고 · git 은 안 읽었어야 한다", f)
	}
	if v.Claims[0].CloseDeclared == nil {
		t.Errorf("종료 선언 축이 nil(못 읽음)이다 - 읽었고 0 이면 빈 값이어야 한다")
	}
	var rows int
	for _, p := range v.People {
		for _, ss := range p.Sessions {
			if ss.ID == old.ID && len(ss.Claimed) == 1 && ss.Claimed[0].ID == "x-old" {
				rows++
			}
		}
	}
	if rows != 1 {
		t.Errorf("사람 묶음에 창 밖 점유 세션 줄이 %d 개다(바라는 것 1): %+v", rows, v.People)
	}
}

// TestProgressClaimNamesTheRolledBackFinish - 선점 줄은 닫으려다 롤백된 finish(종료 선언)를 싣는다. 사람이 「놀고 있는 선점」으로 읽고
// 회수하면 다음 pick 이 그것을 1순위로 낸다.
func TestProgressClaimNamesTheRolledBackFinish(t *testing.T) {
	s, st := newSvc(t)
	repo := newRepo(t)
	sess := openSession(t, s, "p", repo, repo, "cc-1", "트랙").Session
	addItem(t, s, "p", "x-1", nil, nil)
	if _, err := st.ClaimItem(ctx(), "p", "x-1", sess.ID, time.Time{}); err != nil {
		t.Fatal(err)
	}
	// payload 의 item · mode 키는 finish 가 실제로 싣는 것과 같다(어긋나면 store 가 그 행을 조용히 안 센다).
	if err := st.TryLogEvent(ctx(), "item.finish", "p", sess.ID, map[string]any{"item": "x-1", "mode": "done", "count": 0}); err != nil {
		t.Fatal(err)
	}
	v, err := s.Progress(ctx(), "p")
	if err != nil {
		t.Fatal(err)
	}
	if len(v.Claims) != 1 {
		t.Fatalf("선점 절 = %+v", v.Claims)
	}
	d := v.Claims[0].CloseDeclared
	if d == nil || d.Count() != 1 || d.LastMode != "done" || d.LastSession != sess.ID {
		t.Fatalf("종료 선언 = %+v - 롤백된 finish 한 번(done · 그 세션)이어야 한다", d)
	}
}

// TestJudgmentsMarkSupersededAndKeepThem - 판단 목록은 정정당한 판단을 거르지 않고(이력 축은 전수) 정정한 판단 id 를 붙인다. 검색어가
// 없으면 최근 handoff · decision 이고, 있으면 검색 결과다.
func TestJudgmentsMarkSupersededAndKeepThem(t *testing.T) {
	s, _ := newSvc(t)
	repo := newRepo(t)
	sess := openSession(t, s, "p", repo, repo, "cc-1", "트랙").Session
	first, err := s.Note(ctx(), NoteInput{Project: "p", SessionID: sess.ID, Kind: model.JudgmentHandoff, Title: "옛 좌표", Body: "세 자리"})
	if err != nil {
		t.Fatal(err)
	}
	second, err := s.Note(ctx(), NoteInput{Project: "p", SessionID: sess.ID, Kind: model.JudgmentHandoff, Title: "정정문", Body: "고친 자리",
		Supersedes: first.Judgment.ID})
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{"", "좌표"} {
		v, err := s.Judgments(ctx(), "p", q)
		if err != nil {
			t.Fatal(err)
		}
		got := map[string]string{}
		for _, r := range v.Results {
			got[r.ID] = r.SupersededBy
		}
		if by, ok := got[first.Judgment.ID]; !ok || by != second.Judgment.ID {
			t.Errorf("q=%q: 정정당한 판단 = %q(있음 %v) - 목록에 남고 정정한 판단 %s 를 가리켜야 한다", q, by, ok, second.Judgment.ID)
		}
		if q == "" && got[second.Judgment.ID] != "" {
			t.Errorf("정정한 판단에 정정 표식이 붙었다: %q", got[second.Judgment.ID])
		}
	}
	if _, err := s.Judgments(ctx(), "nope", ""); err == nil {
		t.Error("없는 프로젝트의 판단 목록이 오류가 아니다 - 빈 목록으로 읽히면 오타 난 좌표가 「0건」이 된다")
	}
}

// TestProgressCoordinatorSharesTheTreeFacts - 조정 세션 줄의 세션 사실은 진행 묶음과 같은 한 벌이다: 창 안 조정 세션은 창 안(in_span) ·
// git 파생 · 최근 판단을 싣고, 창 밖 조정 세션은 창 밖이다. 따로 지으면 창 안 세션이 조정 줄에서만 「안 읽음(창 밖)」으로 그려진다.
func TestProgressCoordinatorSharesTheTreeFacts(t *testing.T) {
	now := time.Now().UTC()
	clock := now
	s, st := newSvcWithClock(t, func() time.Time { return clock })
	repo := newRepo(t)
	yes := true
	coord := openSession(t, s, "p", repo, repo, "cc-coord", "조정").Session
	if _, err := st.PutInbox(ctx(), coord.ID, "/s/coord", "default", store.LaunchObs{Observed: true, Rel: strp(""), Attended: &yes}, now); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Note(ctx(), NoteInput{Project: "p", SessionID: coord.ID, Kind: model.JudgmentDecision, Title: "조정 판단", Body: "본문"}); err != nil {
		t.Fatal(err)
	}
	v, err := s.Progress(ctx(), "p")
	if err != nil {
		t.Fatal(err)
	}
	if v.Coordinator == nil || v.Coordinator.Rung != 3 || len(v.Coordinator.Sessions) != 1 {
		t.Fatalf("조정 세션 줄 = %+v - 프로젝트 칸(3)에 세션 하나여야 한다", v.Coordinator)
	}
	f := v.Coordinator.Sessions[0].ProgressSessionFacts
	if f.Window == nil || !*f.Window || f.Derive == nil || f.Note == nil || f.Note.Title != "조정 판단" {
		t.Errorf("창 안 조정 세션 = %+v - 진행 묶음과 같은 사실(창 안 · 파생 · 최근 판단)이어야 한다", f)
	}
	var tree *board.ProgressSessionFacts
	for _, p := range v.People {
		for i := range p.Sessions {
			if p.Sessions[i].ID == coord.ID {
				tree = &p.Sessions[i].ProgressSessionFacts
			}
		}
	}
	if tree == nil || tree.Window == nil || *tree.Window != *f.Window || (tree.LastSignal == nil) != (f.LastSignal == nil) {
		t.Errorf("묶음의 같은 세션 = %+v, 조정 줄 = %+v - 한 벌이어야 한다", tree, f)
	}

	clock = now.Add(48 * time.Hour) // 창 밖으로 - 받는 곳은 남아 있다
	v, err = s.Progress(ctx(), "p")
	if err != nil {
		t.Fatal(err)
	}
	if v.Coordinator == nil || len(v.Coordinator.Sessions) != 1 {
		t.Fatalf("창 밖 조정 세션 줄 = %+v", v.Coordinator)
	}
	if f := v.Coordinator.Sessions[0].ProgressSessionFacts; f.Window == nil || *f.Window || f.Derive != nil || !f.Found {
		t.Errorf("창 밖 조정 세션 = %+v - 행은 있고 창 밖 · git 안 읽음이어야 한다", f)
	}
}

// TestProgressSignalsKeepKindsApart - 세션 줄은 신호 종류마다의 시각을 싣는다(화면이 활동 prompt · tool · commit 과 mcp · push 를 가른다).
// 가장 늦은 하나로 접으면 읽기 전용 MCP 호출만 한 세션이 일하는 것처럼 보인다(설계 §4).
func TestProgressSignalsKeepKindsApart(t *testing.T) {
	s, st := newSvc(t)
	repo := newRepo(t)
	busy := openSession(t, s, "p", repo, repo, "cc-busy", "일함").Session
	idle := openSession(t, s, "p", repo, repo, "cc-idle", "읽기만").Session
	if err := s.Beat(ctx(), busy.ID, model.SignalTool, nil); err != nil {
		t.Fatal(err)
	}
	if err := s.Beat(ctx(), idle.ID, model.SignalMCP, nil); err != nil {
		t.Fatal(err)
	}
	addItem(t, s, "p", "x-1", nil, nil)
	if _, err := st.ClaimItem(ctx(), "p", "x-1", idle.ID, time.Time{}); err != nil {
		t.Fatal(err)
	}
	v, err := s.Progress(ctx(), "p")
	if err != nil {
		t.Fatal(err)
	}
	kinds := func(f board.ProgressSessionFacts) string {
		var ks []string
		for k := range f.Signals {
			ks = append(ks, k)
		}
		slices.Sort(ks)
		return strings.Join(ks, ",")
	}
	got := map[string]string{}
	for _, p := range v.People {
		for _, ss := range p.Sessions {
			got[ss.ID] = kinds(ss.ProgressSessionFacts)
			if ss.Signals == nil {
				t.Errorf("세션 %s 의 신호가 null 이다 - 읽었으면 {} 여야 한다", ss.ID)
			}
		}
	}
	if got[busy.ID] != "tool" || got[idle.ID] != "mcp" {
		t.Errorf("세션 줄의 신호 종류 = %v - 일함=tool · 읽기만=mcp 로 갈려야 한다", got)
	}
	if len(v.Claims) != 1 || kinds(v.Claims[0].Session) != "mcp" {
		t.Errorf("선점 줄의 점유 세션 신호 = %+v - mcp 하나여야 한다(회수 판정이 활동과 mcp 를 가른다)", v.Claims)
	}
}

// TestProgressSessionNoteStaysInItsProject - 세션 줄의 최근 판단은 그 프로젝트의 것이다. 같은 세션 id 가 다른 프로젝트에 남긴(더 늦은)
// 판단이 이 프로젝트 진행 화면에 실리지 않는다 - 프로젝트를 넘으면 남의 판단 제목이 새어 나온다.
func TestProgressSessionNoteStaysInItsProject(t *testing.T) {
	s, st := newSvc(t)
	repo := newRepo(t)
	sess := openSession(t, s, "p", repo, repo, "cc-1", "트랙").Session
	if _, err := s.Note(ctx(), NoteInput{Project: "p", SessionID: sess.ID, Kind: model.JudgmentHandoff, Title: "제 판단", Body: "b"}); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertProject(ctx(), model.Project{ID: "q", Path: "/q", DefaultBranch: "main"}); err != nil {
		t.Fatal(err)
	}
	rawExec(t, st, `INSERT INTO judgment(id, project, session_id, at, kind, title, body)
		VALUES ('j-q', 'q', '`+sess.ID+`', '2099-01-01T00:00:00.000000Z', 'handoff', '남의 판단', 'b')`)
	v, err := s.Progress(ctx(), "p")
	if err != nil {
		t.Fatal(err)
	}
	var note *board.ProgressNote
	for _, p := range v.People {
		for _, ss := range p.Sessions {
			if ss.ID == sess.ID {
				note = ss.Note
			}
		}
	}
	if note == nil || note.Title != "제 판단" {
		t.Fatalf("세션 줄의 최근 판단 = %+v, 바라는 것 이 프로젝트의 「제 판단」", note)
	}
}

// TestJudgmentsBlankQueryIsNoQuery - 공백뿐인 검색어는 검색어 없음이다(최근 handoff · decision - 오류가 아니다).
func TestJudgmentsBlankQueryIsNoQuery(t *testing.T) {
	s, _ := newSvc(t)
	repo := newRepo(t)
	sess := openSession(t, s, "p", repo, repo, "cc-1", "트랙").Session
	if _, err := s.Note(ctx(), NoteInput{Project: "p", SessionID: sess.ID, Kind: model.JudgmentHandoff, Title: "하나", Body: "b"}); err != nil {
		t.Fatal(err)
	}
	v, err := s.Judgments(ctx(), "p", " \t ")
	if err != nil || v.Query != "" || len(v.Results) != 1 {
		t.Fatalf("공백 검색어 = %+v %v, 바라는 것 검색어 없음 · 최근 1건", v, err)
	}
}

// TestCloseDeclarationStaysOnTheCardAfterReclaim - 종료 선언(닫으려다 롤백된 finish)은 선점이 아니라 항목에 붙는다: 사람이 그 선점을
// 회수해도 칸반 카드 · 카드 상세에 남는다(같은 일을 다시 하거나 끝난 일을 폐기할 근거). 선점 줄에만 실으면 회수와 함께 사라진다.
func TestCloseDeclarationStaysOnTheCardAfterReclaim(t *testing.T) {
	s, st := newSvc(t)
	repo := newRepo(t)
	sess := openSession(t, s, "p", repo, repo, "cc-1", "트랙").Session
	addItem(t, s, "p", "x-1", nil, nil)
	addItem(t, s, "p", "x-2", nil, nil)
	if _, err := st.ClaimItem(ctx(), "p", "x-1", sess.ID, time.Time{}); err != nil {
		t.Fatal(err)
	}
	if err := st.TryLogEvent(ctx(), "item.finish", "p", sess.ID, map[string]any{"item": "x-1", "mode": "done", "count": 0}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ReclaimClaim(ctx(), "p", "x-1", "사람", "무신호 20시간"); err != nil {
		t.Fatal(err)
	}
	k, err := s.Kanban(ctx(), "p", 90)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]*model.CloseDeclaration{}
	for _, c := range k.Cards {
		got[c.ID] = c.CloseDeclared
	}
	if d := got["x-1"]; d == nil || d.Count() != 1 || d.LastSession != sess.ID {
		t.Errorf("회수 뒤 칸반 카드 x-1 의 종료 선언 = %+v, 바라는 것 1건(그 세션)", d)
	}
	if d, ok := got["x-2"]; !ok || d == nil || d.Count() != 0 {
		t.Errorf("선언 없는 열린 카드 x-2 = %+v(있음 %v), 바라는 것 읽었고 0건(null 아님)", d, ok)
	}
	item, err := s.KanbanItem(ctx(), "p", "x-1")
	if err != nil {
		t.Fatal(err)
	}
	if d := item.Card.CloseDeclared; d == nil || d.Count() != 1 {
		t.Errorf("회수 뒤 카드 상세의 종료 선언 = %+v, 바라는 것 1건", d)
	}
}
