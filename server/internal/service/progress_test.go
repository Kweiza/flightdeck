package service

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/board"
	"github.com/kweiza/flightdeck/internal/judge"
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
// 조정 세션은 세션 열기가 띄움 관측을 실어 띄움 기록을 남기고(받는 계정), fd agent 가 그 세션을 관측해 맡긴다(받는 세션 후보).
func TestProgressCoordinatorSharesTheTreeFacts(t *testing.T) {
	now := time.Now().UTC()
	clock := now
	s, st := newSvcWithClock(t, func() time.Time { return clock })
	repo := newRepo(t)
	yes := true
	open, err := s.OpenSession(ctx(), OpenSessionInput{Project: "p", ProjectPath: repo, MachineID: "m1", Hostname: "testhost", Worktree: repo,
		CCSessionID: "cc-coord", Label: "조정", Harness: model.HarnessClaude, LaunchRel: strp(""), Attended: &yes})
	if err != nil {
		t.Fatal(err)
	}
	coord := open.Session
	bindDevice(t, st, "alice", "m1", "th-1")
	agent := newAgentObs(s, "alice", "m1", "th-1")
	agent.put(t, map[string]*string{coord.ID: strp("")})
	if _, err := s.Note(ctx(), NoteInput{Project: "p", SessionID: coord.ID, Kind: model.JudgmentDecision, Title: "조정 판단", Body: "본문"}); err != nil {
		t.Fatal(err)
	}
	line := func(v ProgressView) []ProgressCoordSession {
		t.Helper()
		c := v.Coordinator
		if c == nil || c.Rule != judge.RuleCoordinators || len(c.Accounts) != 1 || c.Accounts[0].AccountID != "alice" ||
			c.Accounts[0].Rung != judge.RungProject || len(c.Accounts[0].Sessions) != 1 || c.Accounts[0].Sessions[0].ID != coord.ID {
			t.Fatalf("조정 세션 줄 = %+v · 실패 %v - alice 한 계정의 프로젝트 칸(3)에 그 세션 하나여야 한다", c, v.Failures)
		}
		return c.Accounts[0].Sessions
	}
	v, err := s.Progress(ctx(), "p")
	if err != nil {
		t.Fatal(err)
	}
	f := line(v)[0].ProgressSessionFacts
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

	// 창(기본 2시간) 밖으로 - 띄움 기록(24시간)은 남고 fd agent 는 그 세션을 계속 관측한다(신호는 없다).
	clock = now.Add(3 * time.Hour)
	agent.put(t, map[string]*string{coord.ID: strp("")})
	v, err = s.Progress(ctx(), "p")
	if err != nil {
		t.Fatal(err)
	}
	if f := line(v)[0].ProgressSessionFacts; f.Window == nil || *f.Window || f.Derive != nil || !f.Found {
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

// TestProgressNotesCarryTheirCards - 막힘 · 물음 판단은 건 카드 줄(cards - 결정 기록과 같은 LinkedCard 꼴)을 싣는다. 제목은 이미 읽은
// 스냅숏(열린 · 선점 · 최근 닫힌 카드 한 장)에서만 오고, 카드마다 더 묻지 않는다 - 원장에 있지만 스냅숏 밖인 닫힌 카드는 빈 제목(화면
// 「미확인」)이다(질의를 하나라도 더하면 제목이 차서 빨개진다). 남의 프로젝트 카드는 같은 id 의 이 프로젝트 제목을 받지 않고 Here 거짓, 건
// 카드가 없는 판단은 [](null 이 아니다 - 없음 ≠ 모름).
func TestProgressNotesCarryTheirCards(t *testing.T) {
	s, st := newSvc(t)
	repo := newRepo(t)
	sess := openSession(t, s, "p", repo, repo, "cc-p", "트랙").Session
	repoQ := newRepo(t)
	openSession(t, s, "q", repoQ, repoQ, "cc-q", "트랙")
	for _, id := range []string{"k1", "c-old", "c-new"} {
		addItem(t, s, "p", id, nil, nil)
	}
	// q/k1 은 아래에서 판단을 쓴 뒤에 만든다(있을 때와 없을 때를 맞댄다).
	addItem(t, s, "q", "q-only", nil, nil)
	// 닫힌 카드 둘 - 스냅숏은 가장 최근 한 장(c-new)만 읽는다.
	rawExec(t, st,
		`UPDATE item SET state = 'done', closed_at = '2026-01-01T00:00:00.000000Z' WHERE project = 'p' AND id = 'c-old'`,
		`UPDATE item SET state = 'done', closed_at = '2026-01-02T00:00:00.000000Z' WHERE project = 'p' AND id = 'c-new'`)
	at := time.Now().UTC()
	for _, j := range []model.Judgment{
		{ID: "jb", Project: "p", SessionID: sess.ID, At: at, Kind: model.JudgmentBlocked, Title: "막혔다", Body: "키", Links: []model.JudgmentLink{
			{TargetKind: "item", TargetID: "k1"}, {TargetKind: "item", TargetID: "q-only", TargetProject: "q"}, {TargetKind: "item", TargetID: "c-old"},
			{TargetKind: "item", TargetID: "c-new", TargetProject: "p"}, {TargetKind: "session", TargetID: sess.ID}}},
		{ID: "ja", Project: "p", SessionID: sess.ID, At: at, Kind: model.JudgmentAsk, Title: "물음", Body: "무엇"},
		// 남의 프로젝트의 같은 id(q/k1) - p/k1 의 제목이 붙으면 안 된다(한 판단은 같은 id 를 두 프로젝트로 못 건다 - 링크 열쇠)
		{ID: "jq", Project: "p", SessionID: sess.ID, At: at.Add(-time.Second), Kind: model.JudgmentAsk, Title: "남의 카드 물음", Body: "q",
			Links: []model.JudgmentLink{{TargetKind: "item", TargetID: "k1", TargetProject: "q"}}},
	} {
		if _, err := st.AddJudgment(ctx(), j); err != nil {
			t.Fatal(err)
		}
	}
	// 남의 프로젝트 카드의 존재 여부가 새지 않는다: q/k1 이 없을 때와 생긴 뒤의 진행 응답(jq 의 cards)이 바이트로 같다.
	foreignCards := func() string {
		t.Helper()
		v, err := s.Progress(ctx(), "p")
		if err != nil {
			t.Fatal(err)
		}
		for _, a := range v.Asks {
			if a.ID == "jq" {
				raw, err := json.Marshal(a.Cards)
				if err != nil {
					t.Fatal(err)
				}
				return string(raw)
			}
		}
		t.Fatalf("물음에 jq 가 없다: %+v", v.Asks)
		return ""
	}
	before := foreignCards()
	addItem(t, s, "q", "k1", nil, nil)
	after := foreignCards()
	if before != after {
		t.Errorf("남의 프로젝트 카드가 생기자 cards 가 바뀌었다(존재 여부가 샌다):\n없을 때 %s\n있을 때 %s", before, after)
	}
	// 남의 프로젝트 카드는 빈 제목 · here 거짓을 칸으로 밝혀 싣는다(생략 아님 - 화면이 「미확인」 · 누르지 않음을 가른다).
	if want := `[{"project":"q","id":"k1","title":"","here":false}]`; after != want {
		t.Errorf("남의 프로젝트 카드 JSON %s, 기대 %s", after, want)
	}
	v, err := s.Progress(ctx(), "p")
	if err != nil {
		t.Fatal(err)
	}
	if len(v.Blocked) != 1 || v.Blocked[0].ID != "jb" || len(v.Asks) != 2 || v.Asks[0].ID != "ja" || v.Asks[1].ID != "jq" {
		t.Fatalf("막힘 %+v 물음 %+v - jb 하나 · ja jq 둘", v.Blocked, v.Asks)
	}
	if got := v.Asks[1].Cards; !slices.Equal(got, []LinkedCard{{Project: "q", ID: "k1"}}) {
		t.Errorf("남의 프로젝트 같은 id 카드 %+v - 제목 없이 Here 거짓", got)
	}
	want := []LinkedCard{{Project: "p", ID: "c-new", Title: "c-new 제목", Here: true}, {Project: "p", ID: "c-old", Here: true},
		{Project: "p", ID: "k1", Title: "k1 제목", Here: true}, {Project: "q", ID: "q-only", Here: false}} // 링크 순서(store 정렬) 그대로
	if got := v.Blocked[0].Cards; !slices.Equal(got, want) {
		t.Errorf("막힘의 카드 %+v\n기대 %+v", got, want)
	}
	if v.Asks[0].Cards == nil || len(v.Asks[0].Cards) != 0 {
		t.Errorf("건 카드 없는 물음의 카드 %#v - [] 여야 한다(null 은 못 읽음)", v.Asks[0].Cards)
	}
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	var shape struct {
		Blocked []map[string]json.RawMessage `json:"blocked"`
		Asks    []map[string]json.RawMessage `json:"asks"`
	}
	if err := json.Unmarshal(raw, &shape); err != nil {
		t.Fatal(err)
	}
	if c := string(shape.Asks[0]["cards"]); c != "[]" {
		t.Errorf("물음 응답의 cards = %s - [] 여야 한다", c)
	}
	var cards []map[string]any
	if err := json.Unmarshal(shape.Blocked[0]["cards"], &cards); err != nil || len(cards) != len(want) {
		t.Fatalf("막힘 응답의 cards = %s (%v)", shape.Blocked[0]["cards"], err)
	}
	for _, k := range []string{"project", "id", "title", "here"} {
		if _, ok := cards[0][k]; !ok {
			t.Errorf("막힘 응답의 카드에 %q 칸이 없다: %v", k, cards[0])
		}
	}
	for _, k := range []string{"ID", "Title", "Links"} { // 판단 원형 칸은 그대로다(화면 judgmentView 가 읽는다)
		if _, ok := shape.Blocked[0][k]; !ok {
			t.Errorf("막힘 응답에 판단 칸 %q 이 없다", k)
		}
	}
	// 막힘 · 물음이 없는 프로젝트는 [] 다 - null 은 화면에서 「못 읽었다」 줄이다.
	vq, err := s.Progress(ctx(), "q")
	if err != nil {
		t.Fatal(err)
	}
	if rq, err := json.Marshal(vq); err != nil || !strings.Contains(string(rq), `"blocked":[]`) || !strings.Contains(string(rq), `"asks":[]`) {
		t.Errorf("막힘 · 물음 없는 진행 응답의 blocked · asks 가 [] 가 아니다(%v)", err)
	}
}

// TestJudgmentsCarryTheirCards - 진행 화면 판단 목록(Judgments)도 같은 cards 를 싣는다(결정 기록과 한 벌 - judgmentRows). 제목은 그 쪽이 함께
// 읽은 항목 제목(닫힌 카드 포함)이고, 남의 프로젝트 카드는 제목 없이 Here 거짓이다.
func TestJudgmentsCarryTheirCards(t *testing.T) {
	s, st := decisionsFixture(t)
	rawExec(t, st, `UPDATE item SET state = 'done', closed_at = '2026-01-01T00:00:00.000000Z' WHERE project = 'p' AND id = 'c1'`)
	v, err := s.Judgments(ctx(), "p", "")
	if err != nil {
		t.Fatal(err)
	}
	got := map[string][]LinkedCard{}
	for _, r := range v.Results {
		got[r.ID] = r.Cards
	}
	if c := got["d-old"]; !slices.Equal(c, []LinkedCard{{Project: "p", ID: "c1", Title: "c1 제목", Here: true}}) {
		t.Errorf("d-old 의 카드 %+v - 닫힌 이 프로젝트 카드도 제목을 싣는다", c)
	}
	if c := got["d-new"]; !slices.Equal(c, []LinkedCard{{Project: "q", ID: "c1"}}) {
		t.Errorf("d-new 의 카드 %+v - 남의 프로젝트 c1 은 제목 없이 Here 거짓", c)
	}
	if c, ok := got["h-p"]; !ok || c == nil || len(c) != 0 {
		t.Errorf("건 카드 없는 넘김의 카드 %#v(있음 %v) - [] 여야 한다", c, ok)
	}
}

// TestProgressShowsEndedConversationsUnlinked - 끝난 대화(창 밖으로 나간 세션)의 「연결할 카드 미확인」 표지가 진행 화면 응답에 보인다: 그 세션은
// 창 밖 줄(in_span 거짓 · git 안 읽음 · 신호 그대로 - 표지는 활동이 아니다)이고 대화 표지는 미확인만이다(질문 대기는 그 대화의 지금 상태라
// 안 싣는다). 미확인 창(7일) 밖 · 세션 행의 지금 대화가 아닌 표지(/clear 뒤) · 남의 프로젝트의 표지는 안 싣고, 창 안 세션은 전과 같다.
func TestProgressShowsEndedConversationsUnlinked(t *testing.T) {
	now := time.Now().UTC()
	clock := now
	s, st := newSvcWithClock(t, func() time.Time { return clock })
	repo, other := newRepo(t), newRepo(t)
	ended := openSession(t, s, "p", repo, repo, "cc-ended", "끝남").Session
	cleared := openSession(t, s, "p", repo, repo, "cc-cleared", "지움").Session
	aged := openSession(t, s, "p", repo, repo, "cc-aged", "오래됨").Session
	live := openSession(t, s, "p", repo, repo, "cc-live", "창 안").Session
	foreign := openSession(t, s, "q", other, other, "cc-q", "남").Session
	moved := openSession(t, s, "p", repo, repo, "cc-moved", "옮김").Session
	mark := func(sess, cc string, seq int64) {
		t.Helper()
		if err := s.RecordSessionMark(ctx(), sess, SessionMarkInput{Kind: MarkKindUnlinked, CC: cc, Seq: seq, Head: "A로 해", Why: "bare_named"}); err != nil {
			t.Fatal(err)
		}
	}
	clock = now.Add(-board.ConvUnlinkedWindow - time.Hour)
	mark(aged.ID, "cc-aged", 1)
	clock = now
	if err := s.RecordSessionMark(ctx(), ended.ID, SessionMarkInput{Kind: MarkKindAsk, CC: "cc-ended", Seq: 2, Shape: board.AskShapeYesNo,
		Head: "배포할까?"}); err != nil {
		t.Fatal(err)
	}
	mark(ended.ID, "cc-ended", 3)
	mark(ended.ID, "cc-ended", 4)
	mark(cleared.ID, "cc-cleared", 5)
	mark(live.ID, "cc-live", 6)
	if err := s.RecordSessionMark(ctx(), live.ID, SessionMarkInput{Kind: MarkKindAsk, CC: "cc-live", Seq: 8, Shape: board.AskShapeYesNo,
		Head: "지금 할까?"}); err != nil {
		t.Fatal(err)
	}
	mark(foreign.ID, "cc-q", 7)
	mark(moved.ID, "cc-moved", 9)
	rawExec(t, st, `UPDATE session SET cc_session_id = 'cc-new' WHERE id = '`+cleared.ID+`'`, // /clear 뒤 새 대화
		`UPDATE session SET project = 'q' WHERE id = '`+moved.ID+`'`) // 세션 행이 지금은 남의 프로젝트 것
	signals := func(id string) *time.Time {
		t.Helper()
		rows := map[string]store.BoardSession{}
		if err := s.addSessions(ctx(), rows, []string{id}); err != nil {
			t.Fatal(err)
		}
		return rows[id].LastSignal
	}
	before := signals(ended.ID)

	clock = now.Add(3 * time.Hour) // 창(기본 2시간) 밖으로
	if err := s.Beat(ctx(), live.ID, model.SignalTool, nil); err != nil {
		t.Fatal(err)
	}
	v, err := s.Progress(ctx(), "p")
	if err != nil {
		t.Fatal(err)
	}
	lines := map[string]board.ProgressSessionFacts{}
	for _, p := range v.People {
		for _, ss := range p.Sessions {
			lines[ss.ID] = ss.ProgressSessionFacts
		}
	}
	f, ok := lines[ended.ID]
	switch {
	case !ok:
		t.Fatalf("끝난 대화의 세션 줄이 응답에 없다: %+v · 실패 %v", lines, v.Failures)
	case f.Window == nil || *f.Window || f.Derive != nil:
		t.Errorf("끝난 대화의 세션 = %+v - 창 밖 줄이어야 한다(표지는 활동이 아니다)", f)
	case f.Conversation == nil || f.Conversation.Unlinked == nil || f.Conversation.Unlinked.Count != 2 || f.Conversation.Unlinked.Head != "A로 해":
		t.Errorf("끝난 대화의 표지 = %+v - 미확인 2건이어야 한다", f.Conversation)
	case f.Conversation.AskMark != nil || f.Conversation.Human != nil || len(f.Conversation.Heads) != 0:
		t.Errorf("끝난 대화에 지금 상태 표지를 실었다: %+v", f.Conversation)
	}
	if after := signals(ended.ID); (before == nil) != (after == nil) || before != nil && !before.Equal(*after) {
		t.Errorf("표지가 신호 시각을 바꿨다: %v → %v", before, after)
	}
	for id, why := range map[string]string{cleared.ID: "/clear 뒤 앞 대화", aged.ID: "미확인 창 밖", foreign.ID: "남의 프로젝트", moved.ID: "남의 프로젝트 세션 행"} {
		if g, ok := lines[id]; ok && g.Conversation != nil {
			t.Errorf("%s 의 표지를 실었다: %+v", why, g.Conversation)
		}
	}
	if g := lines[live.ID]; g.Window == nil || !*g.Window || g.Conversation == nil || g.Conversation.Unlinked == nil || g.Conversation.Unlinked.Count != 1 ||
		g.Conversation.AskMark == nil {
		t.Errorf("창 안 세션 = %+v · %+v - 전과 같아야 한다", g, g.Conversation)
	}
	// 후보 읽기는 그 거름을 문장 안에서 한다 - 거른 뒤 남을 세션만 상한(늦은 순)을 차지한다(밖에서 다시 거르면 상한이 버릴 후보에 쓰인다).
	got, more, err := st.EndedUnlinkedSessions(ctx(), "p", []string{live.ID}, clock, 1)
	if err != nil || more || len(got) != 1 || got[0] != (store.SessionConv{Session: ended.ID, CC: "cc-ended"}) {
		t.Errorf("끝난 대화 후보 = %+v · 더 %v · %v - 끝난 대화 하나여야 한다", got, more, err)
	}
	if got, more, err := st.EndedUnlinkedSessions(ctx(), "p", nil, clock, 1); err != nil || !more || len(got) != 1 || got[0].Session != live.ID {
		t.Errorf("상한 1 · 창 안 세션을 안 뺀 후보 = %+v · 더 %v · %v - 늦은 표지의 세션 하나와 「더 있음」이어야 한다", got, more, err)
	}
	// 화면이 받는 꼴 그대로: 그 세션 줄은 in_span 거짓 · conversation.unlinked 를 싣는다.
	raw, err := json.Marshal(v.People)
	if err != nil {
		t.Fatal(err)
	}
	var wire []struct {
		Sessions []struct {
			ID           string `json:"id"`
			InSpan       *bool  `json:"in_span"`
			Conversation *struct {
				Unlinked *struct {
					Count int `json:"count"`
				} `json:"unlinked"`
			} `json:"conversation"`
		} `json:"sessions"`
	}
	if err := json.Unmarshal(raw, &wire); err != nil {
		t.Fatal(err)
	}
	seen := false
	for _, p := range wire {
		for _, ss := range p.Sessions {
			if ss.ID == ended.ID {
				seen = ss.InSpan != nil && !*ss.InSpan && ss.Conversation != nil && ss.Conversation.Unlinked != nil && ss.Conversation.Unlinked.Count == 2
			}
		}
	}
	if !seen {
		t.Errorf("응답 JSON 에 끝난 대화의 미확인이 없다: %s", raw)
	}
}
