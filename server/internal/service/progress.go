package service

import (
	"context"
	"errors"
	"sort"
	"strings"
	"time"

	"github.com/kweiza/flightdeck/internal/board"
	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/store"
)

// 서버 보드의 진행 화면(스펙 「서버 보드」 화면 4 · 5 - 옛 대시보드의 여섯 절을 흡수했다) 읽기 데이터다. 화면 경로 /ui/progress.json ·
// /ui/judgments.json 이 그대로 낸다. 쓰지 않는다(GET - 업무 표 쓰기 0).
//
// ★ 열람: 세션 없는 화면 요청이라 GateTargetProject(세션 없음) - 칸반 · dashboard.json 과 같은 문턱이고, 질의는 관문이 돌려준 프로젝트만
//   읽는다.
// ★ 재료는 있는 읽기 그대로다: 세션 카드 · 창 밖 선점 · 막힘 · 레인(Board), 열린 · 선점 카드 · 선점 시각 · 세션 칸 · 계정(BoardSnapshot -
//   한 읽기 Tx), 창 안 세션의 칸(BoardSessions - 같은 readBoardSessions · sessionAccountSQL 한 벌), 조정 세션(받는 세션 사다리 그대로).
// ★ 안 보임 ≠ 없음: 부가 축(조정 세션 · 잡 · 판정 기록 · 스냅숏 · 종료 선언)은 못 읽으면 null 과 Failures 한 줄이고, 읽었는데 0 이면 [] 다.

// 옛 화면의 상한 그대로다.
const (
	progressNoteLimit   = 20  // 막힘 · 요청 판단
	progressJobLimit    = 50  // 미확인 결과(잡)
	progressEvalLimit   = 200 // 탈락 사유 분포의 판정 기록
	judgmentRecentLimit = 10  // 검색어 없는 판단 목록(handoff · decision 최근)
	judgmentSearchLimit = 30
)

// ProgressHealth 는 진행 화면 머리의 건강 줄이다.
type ProgressHealth struct {
	APIVersion string        `json:"api_version"`
	DBOK       bool          `json:"db_ok"`
	DBError    string        `json:"db_error,omitempty"`
	Disk       ResourceAlert `json:"disk"`
}

// ProgressCoordSession 은 조정 세션 줄의 세션 하나다.
type ProgressCoordSession struct {
	board.ProgressSessionFacts
	Project   string  `json:"project"`    // ④ 칸이면 워크스페이스 루트 프로젝트다
	LaunchRel *string `json:"launch_rel"` // 띄운 자리(저장소 뿌리 기준, "" = 뿌리, null = 모른다)
	// Account 는 그 세션의 계정이다(칸반 · 카드 상세의 줄 - 진행 화면은 사람 묶음이 계정이라 싣지 않는다). nil 이면 미확인이다.
	Account *board.Person `json:"account,omitempty"`
}

// ProgressCoordinator 는 「카드 하나의 알림이 가는 칸」이다(judge.DoorbellLadder 의 첫 칸 - ladderHead). 진행 화면은 프로젝트 몫 카드(카드
// 세션 없음 · 갈래 없음), 칸반 갈래 머리는 갈래마다의 빈 카드, 카드 상세는 그 카드다. Rung 이 0 이면 조정 세션이 한 곳도 없다(전달 대기).
// Subproject 는 ② 칸일 때만 그 서브 프로젝트 이름이다. Degraded 면 갈래 재료를 못 읽어 ② · ③ · ④ 를 판정하지 않았다(① · ⑤ 만). 후보는 모든
// 기계다 - 초인종은 U-NOTIFY 전까지 보드가 도는 기계의 후보만 본다.
type ProgressCoordinator struct {
	Rung       int                    `json:"rung"`
	Name       string                 `json:"name"`
	Subproject string                 `json:"subproject,omitempty"`
	Degraded   bool                   `json:"degraded"`
	Sessions   []ProgressCoordSession `json:"sessions"`
}

// ProgressClaim 은 살아 있는 선점 하나(회수 대상)다. Since 와 Holder 가 화면의 본 선점(회수 기대값)이다. CloseDeclared 가 nil 이면 종료
// 선언 축을 못 읽었다(읽었고 0 이면 빈 값).
type ProgressClaim struct {
	Item          string                     `json:"item"`
	Title         string                     `json:"title"`
	Holder        string                     `json:"holder"`
	Since         time.Time                  `json:"since"`
	Session       board.ProgressSessionFacts `json:"session"`
	CloseDeclared *model.CloseDeclaration    `json:"close_declared"`
}

// ProgressJob 은 미확인 결과(끝난 잡 중 확인 안 된 것) 한 줄이다 - Tier B(러너가 아직 없다).
type ProgressJob struct {
	ID       string     `json:"id"`
	Kind     string     `json:"kind"`
	ItemID   string     `json:"item_id"`
	State    string     `json:"state"`
	FailKind string     `json:"fail_kind"`
	EndedAt  *time.Time `json:"ended_at"`
	LogTail  string     `json:"log_tail"`
}

// ProgressSnapshot 은 보관된 수치 하나와 그 낡음 판정이다.
type ProgressSnapshot struct {
	Key        string          `json:"key"`
	Value      string          `json:"value"`
	Method     string          `json:"method"`
	Evidence   string          `json:"evidence"`
	ComputedAt time.Time       `json:"computed_at"`
	Verdict    SnapshotVerdict `json:"verdict"`
}

// ProgressSnapshots 는 스냅숏 절이다. Current 는 대조한 현재 입력(기본 브랜치 관측 sha - 비면 관측이 없다)이다.
type ProgressSnapshots struct {
	Branch  string             `json:"branch"`
	Current string             `json:"current"`
	At      *time.Time         `json:"at"`
	Rows    []ProgressSnapshot `json:"rows"`
}

// ProgressView 는 진행 화면 한 장이다.
type ProgressView struct {
	Project     string                 `json:"project"`
	At          time.Time              `json:"at"`
	Viewer      KanbanViewer           `json:"viewer"`
	Health      ProgressHealth         `json:"health"`
	Coordinator *ProgressCoordinator   `json:"coordinator"`
	People      []board.ProgressPerson `json:"people"`
	// WindowSec 는 세션 창이다(초). 창 밖 세션은 선점을 쥐었거나 작업자를 띄웠을 때만 줄에 나온다(OutOfWindow 는 그 밖의 창 밖 수).
	WindowSec     int64                `json:"window_sec"`
	OutOfWindow   int                  `json:"out_of_window"`
	OldestOutside *time.Time           `json:"oldest_outside"`
	Claims        []ProgressClaim      `json:"claims"`
	Lane          *LaneView            `json:"lane"`
	Held          []model.ResourceHold `json:"held"`
	Footless      []string             `json:"footless"` // 창 안인데 발자국이 없는 세션 id(경로 축에서 아무도 안 막는다)
	Blocked       []LinkedJudgment     `json:"blocked"`
	Asks          []LinkedJudgment     `json:"asks"`
	Jobs          []ProgressJob        `json:"jobs"`
	Rejections    *RejectionStats      `json:"rejections"`
	Snapshots     *ProgressSnapshots   `json:"snapshots"`
	Derived
}

// Progress 는 프로젝트 하나의 진행 화면을 낸다.
func (s *Service) Progress(ctx context.Context, project string) (ProgressView, error) {
	project, err := s.GateTargetProject(ctx, "", project)
	if err != nil {
		return ProgressView{}, err
	}
	// 큐(열린 항목 · 갈래)는 안 읽는다 - 진행 화면의 카드는 BoardSnapshot 한 읽기에서 온다(읽고 안 쓰는 축을 지어 내지 않는다).
	bv, err := s.Board(ctx, project, BoardOptions{IncludeNotes: true, NoteLimit: progressNoteLimit})
	if err != nil {
		return ProgressView{}, err
	}
	snap, err := s.st.BoardSnapshot(ctx, project, 1, store.BoardAxes{})
	if err != nil {
		return ProgressView{}, err
	}
	now := s.now()
	d := &derive{failures: append([]DerivedFailure{}, bv.Failures...)}
	accounts := boardPersons(snap.Accounts)
	_, viewer := kanbanViewer(ctx, accounts)
	hz := s.Health(ctx)
	view := ProgressView{Project: project, At: now, Viewer: viewer, WindowSec: int64(bv.Window / time.Second),
		Health:      ProgressHealth{APIVersion: hz.APIVersion, DBOK: hz.DBOK, DBError: hz.DBError, Disk: JudgeDisk(hz.DiskKnown, hz.DiskFreePct)},
		OutOfWindow: bv.OutOfWindow, Lane: bv.Lane, Held: orEmpty(bv.Held), Footless: []string{}}
	// 막힘 · 물음이 건 카드의 제목은 이미 읽은 스냅숏(이 프로젝트의 열린 · 선점 · 최근 닫힌 카드)에서만 찾는다 - 카드마다 묻지 않는다. 스냅숏 밖
	// 카드(오래전에 닫힌 것 · 지워진 것)는 빈 제목(화면 「미확인」)이고, 남의 프로젝트 카드는 제목을 찾지 않는다(DecisionCards).
	titles := snapshotTitles(snap)
	view.Blocked, view.Asks = linkJudgments(project, bv.Blocked, titles), linkJudgments(project, bv.Asks, titles)
	if !bv.OldestOutside.IsZero() {
		o := bv.OldestOutside
		view.OldestOutside = &o
	}

	coord, coordIDs := s.progressCoordinator(ctx, project, d)
	rows, err := s.progressRows(ctx, bv, snap, coordIDs)
	if err != nil {
		return ProgressView{}, err
	}
	list, facts, cards, footless := progressFacts(bv, snap, rows)
	view.Footless = footless
	view.People = board.ProgressTree(list, cards, accounts)
	view.Claims = s.progressClaims(ctx, project, snap, facts)
	if coord != nil {
		// 조정 세션 줄의 사실은 진행 묶음과 한 벌이다(창 안이면 그 줄의 파생 · 최근 판단까지) - 따로 지으면 창 안 세션이 여기서만
		// 「안 읽음(창 밖)」이 된다. 묶음에 없는 세션(창 밖 · 선점 없음)만 칸에서 짓는다.
		for i := range coord.Sessions {
			id := coord.Sessions[i].ID
			f, ok := facts[id]
			if !ok {
				f = sessionFacts(rows[id], id, spanOf(false))
			}
			coord.Sessions[i].ProgressSessionFacts = f
		}
	}
	view.Coordinator = coord
	s.progressRecords(ctx, project, &view, d)
	view.Derived = d.result(now)
	view.Derived.Freshness = bv.Freshness // 세션 줄의 git 파생 관측 시각 - 화면의 「관측 N초 전」
	return view, nil
}

// progressRows 는 진행 줄에 필요한 세션 칸(기기 · 계정 · 신호 · 상태)이다: 스냅숏에 든 것(선점 · 띄운 세션)에 창 안 세션 · 조정 세션을
// 더한다(addSessions - sessionAccountSQL 한 벌).
func (s *Service) progressRows(ctx context.Context, bv BoardView, snap store.BoardSnapshot, coordIDs []string) (map[string]store.BoardSession, error) {
	ids := make([]string, 0, len(bv.Sessions)+len(coordIDs))
	for _, c := range bv.Sessions {
		ids = append(ids, c.View.Session.ID)
	}
	if err := s.addSessions(ctx, snap.Sessions, append(ids, coordIDs...)); err != nil {
		return nil, err
	}
	return snap.Sessions, nil
}

// addSessions 는 세션 칸 rows 에 없는 id 만 더 읽어 채운다(store.BoardSessions - 칸반 스냅숏과 같은 질의). 진행 화면의 줄 · 칸반과 카드
// 상세의 조정 세션 줄이 같이 쓴다.
func (s *Service) addSessions(ctx context.Context, rows map[string]store.BoardSession, ids []string) error {
	var missing []string
	for _, id := range ids {
		if _, ok := rows[id]; !ok {
			missing = append(missing, id)
		}
	}
	if len(missing) == 0 {
		return nil
	}
	more, err := s.st.BoardSessions(ctx, missing)
	if err != nil {
		return err
	}
	for id, r := range more {
		rows[id] = r
	}
	return nil
}

// progressFacts 는 진행 묶음(board.ProgressTree)의 입력이다: 세션 줄(창 안 → 창 밖 선점 → 선점 · 띄운 세션 순으로 처음 본 것), 그 표,
// 열린 · 선점 카드, 창 안인데 발자국이 없는 세션 id. 순수 함수다.
func progressFacts(bv BoardView, snap store.BoardSnapshot, rows map[string]store.BoardSession) (
	[]board.ProgressSessionFacts, map[string]board.ProgressSessionFacts, []board.ProgressCardFacts, []string) {
	facts := map[string]board.ProgressSessionFacts{}
	order := []string{}
	footless := []string{}
	put := func(f board.ProgressSessionFacts) {
		if _, ok := facts[f.ID]; !ok {
			order = append(order, f.ID)
		}
		facts[f.ID] = f
	}
	for _, c := range bv.Sessions {
		f := sessionFacts(rows[c.View.Session.ID], c.View.Session.ID, spanOf(true))
		f.Label, f.State, f.BlockedWhy = c.View.Session.Label, string(c.View.Session.State), c.View.Session.BlockedWhy
		f.Derive, f.Note = deriveOf(c), noteOf(c.View.LastNote)
		put(f)
		if !c.View.HasFootprint && !c.Observing {
			footless = append(footless, c.View.Session.ID)
		}
	}
	for _, v := range bv.OutsideClaims {
		if _, ok := facts[v.Session.ID]; ok {
			continue
		}
		f := sessionFacts(rows[v.Session.ID], v.Session.ID, spanOf(false))
		f.Label, f.State, f.BlockedWhy = v.Session.Label, string(v.Session.State), v.Session.BlockedWhy
		put(f)
	}
	cards := make([]board.ProgressCardFacts, 0, len(snap.Items))
	for _, it := range snap.Items {
		cl, claimed := snap.Claims[it.ID]
		c := board.ProgressCardFacts{ID: it.ID, Title: it.Title, Column: board.CardOf(it, claimed, board.Bases{}).Column, DispatchedBy: it.DispatchedBy}
		if claimed {
			at := cl.At
			c.Holder, c.ClaimedAt = cl.SessionID, &at
		}
		for _, sid := range []string{c.Holder, c.DispatchedBy} { // 창 밖 · 끝난 세션도 줄을 갖는다(선점 · 띄움이 있으니까)
			if _, ok := facts[sid]; sid != "" && !ok {
				put(sessionFacts(rows[sid], sid, spanOf(false)))
			}
		}
		cards = append(cards, c)
	}
	list := make([]board.ProgressSessionFacts, 0, len(order))
	for _, id := range order {
		list = append(list, facts[id])
	}
	return list, facts, cards, footless
}

// sessionFacts 는 세션 칸(BoardSession) 하나를 진행 줄로 옮긴다. 원장에 없으면 Found 거짓 · 나머지 빈 값이다(지어 내지 않는다). span 은
// 창 판정이다(진행 화면은 참 · 거짓, 창을 재지 않는 칸반 · 상세 줄은 nil - 「관측 안 함」).
func sessionFacts(r store.BoardSession, id string, span *bool) board.ProgressSessionFacts {
	sig := make(map[string]time.Time, len(r.Signals)) // 행이 없어도 {} 다(null 과 「신호 0」을 화면이 따로 다루지 않게)
	for k, at := range r.Signals {
		sig[string(k)] = at
	}
	return board.ProgressSessionFacts{ID: id, Found: r.Found, Label: r.Label, State: r.State, AccountID: r.AccountID,
		MachineName: r.MachineName, Hostname: r.Hostname, LastSignal: r.LastSignal, Signals: sig, Window: span}
}

// spanOf 는 창 판정 값 하나의 포인터다(부를 때마다 새 값 - 줄끼리 포인터를 같이 쓰지 않는다).
func spanOf(in bool) *bool { return &in }

// deriveOf 는 창 안 세션 카드의 git 파생 축이다.
func deriveOf(c SessionCard) *board.ProgressDerive {
	d := &board.ProgressDerive{Paths: len(c.View.Paths), HasFootprint: c.View.HasFootprint, Observing: c.Observing, Error: c.DeriveError}
	if c.BranchKnown {
		b := c.View.Branch
		d.Branch = &b
	}
	if c.AheadKnown {
		a := c.View.AheadMain
		d.Ahead = &a
	}
	return d
}

func noteOf(j *model.Judgment) *board.ProgressNote {
	if j == nil {
		return nil
	}
	return &board.ProgressNote{ID: j.ID, Kind: string(j.Kind), Title: clip(j.Title, 200), At: j.At}
}

func orEmpty[T any](xs []T) []T {
	if xs == nil {
		return []T{}
	}
	return xs
}

// progressClaims 는 살아 있는 선점 전부(창 밖 포함)를 선점 시각 순으로 낸다 - 회수 대상이다. 종료 선언은 pick 과 같은 closeDeclarations
// (항목 생성 앞의 선언은 버린다)이고 못 읽으면 줄마다 nil 이다.
func (s *Service) progressClaims(ctx context.Context, project string, snap store.BoardSnapshot,
	facts map[string]board.ProgressSessionFacts) []ProgressClaim {
	cands := []judge.Candidate{}
	for _, it := range snap.Items {
		if _, ok := snap.Claims[it.ID]; ok {
			cands = append(cands, judge.Candidate{Item: it})
		}
	}
	decls, read := s.closeDeclarations(ctx, project, cands)
	out := make([]ProgressClaim, 0, len(cands))
	for _, c := range cands {
		cl := snap.Claims[c.Item.ID]
		out = append(out, ProgressClaim{Item: c.Item.ID, Title: c.Item.Title, Holder: cl.SessionID, Since: cl.At,
			Session: facts[cl.SessionID], CloseDeclared: closeDeclaredOf(decls, c.Item.ID, read)})
	}
	sort.SliceStable(out, func(i, j int) bool {
		if !out[i].Since.Equal(out[j].Since) {
			return out[i].Since.Before(out[j].Since)
		}
		return out[i].Item < out[j].Item
	})
	return out
}

// progressCoordinator 는 프로젝트 몫 카드의 받는 세션 첫 칸이다(ladderHead - 빈 카드). 못 읽으면 nil 과 실패 한 줄이다. 둘째 반환은 그 칸
// 세션 id 들이다(세션 칸을 함께 읽는다).
func (s *Service) progressCoordinator(ctx context.Context, project string, d *derive) (*ProgressCoordinator, []string) {
	var out *ProgressCoordinator
	err := s.st.ReadTx(ctx, func(r store.Reader) error {
		var err error
		if out, err = s.ladderHead(ctx, r, project, store.DoorbellCard{}, nil); err != nil {
			return err
		}
		return ctx.Err() // 마지막 질의 뒤에 기한이 끝났을 수 있다(Doorbell 과 같은 규칙)
	})
	if err != nil {
		d.fail("coordinator", err)
		return nil, nil
	}
	return out, out.sessionIDs()
}

// ladderHead 는 카드 하나(card · 그 세션 열쇠 keys)의 받는 세션 사다리 첫 칸을 읽는 면 r 에서 짓는다(ladderRead 한 번 + ladderTop).
// 진행 화면의 조정 세션 줄 · 칸반 갈래 머리 · 카드 상세의 「알림이 갈 칸」이 이 길을 지난다. 표시 전용이다(기대값으로 쓰지 않는다).
func (s *Service) ladderHead(ctx context.Context, r store.Reader, project string, card store.DoorbellCard,
	keys []judge.CardSession) (*ProgressCoordinator, error) {
	in, by, err := s.ladderRead(ctx, r, project, card, keys)
	if err != nil {
		return nil, err
	}
	return ladderTop(in, by), nil
}

// ladderRead 는 사다리 재료를 읽는다: 갈래 재료는 초인종과 같은 doorbellBranches, 후보는 모든 기계(CoordinatorCandidatesIn - 카드 세션의
// cc 를 보조 키로)다. 같은 프로젝트의 빈 카드 여럿(칸반 갈래 머리)은 한 번 읽은 재료를 갈래마다 바꿔 쓴다(branchLadder).
func (s *Service) ladderRead(ctx context.Context, r store.Reader, project string, card store.DoorbellCard,
	keys []judge.CardSession) (judge.LadderInput, map[string]model.Session, error) {
	in := judge.LadderInput{Project: project, CardSessions: keys}
	if _, err := s.doorbellBranches(ctx, r, card, &in); err != nil {
		return in, nil, err
	}
	var ccs []string
	for _, k := range keys {
		if k.CC != "" {
			ccs = append(ccs, k.CC)
		}
	}
	cands, err := store.CoordinatorCandidatesIn(ctx, r, project, ccs)
	if err != nil {
		return in, nil, err
	}
	in.Candidates = ladderCandidates(cands)
	bySession := map[string]model.Session{}
	for _, c := range cands {
		bySession[c.Session.ID] = c.Session
	}
	return in, bySession, nil
}

// ladderTop 은 사다리 재료 in 의 첫 칸이다(judge.DoorbellLadder 하나 - 순수). 결과에 소켓 · 받는 곳 행은 싣지 않는다(세션 id · 프로젝트 ·
// 띄운 자리만 - 사실은 부르는 쪽이 세션 칸에서 채운다). 갈래 재료를 못 읽었으면 Degraded 다(③ · ④ 를 판정하지 않았다).
func ladderTop(in judge.LadderInput, bySession map[string]model.Session) *ProgressCoordinator {
	out := &ProgressCoordinator{Degraded: !in.BranchesKnown, Sessions: []ProgressCoordSession{}}
	if rungs := judge.DoorbellLadder(in); len(rungs) > 0 {
		out.Rung, out.Name, out.Subproject = rungs[0].Rung, rungs[0].Name, rungs[0].Subproject
		for _, inbox := range rungs[0].Sessions {
			sess := bySession[inbox.SessionID]
			out.Sessions = append(out.Sessions, ProgressCoordSession{ProgressSessionFacts: board.ProgressSessionFacts{ID: inbox.SessionID},
				Project: sess.Project, LaunchRel: sess.LaunchRel})
		}
	}
	return out
}

// sessionIDs 는 칸의 세션 id 들이다(nil 이면 없다).
func (c *ProgressCoordinator) sessionIDs() []string {
	if c == nil {
		return nil
	}
	ids := make([]string, 0, len(c.Sessions))
	for _, x := range c.Sessions {
		ids = append(ids, x.ID)
	}
	return ids
}

// ladderCandidates 는 받는 곳 후보를 사다리 입력으로 옮긴다(초인종 · 진행 화면이 같이 쓴다).
func ladderCandidates(cands []store.DoorbellCandidate) []judge.LadderCandidate {
	out := make([]judge.LadderCandidate, 0, len(cands))
	for _, c := range cands {
		out = append(out, judge.LadderCandidate{Inbox: c.Inbox, Project: c.Session.Project,
			Machine: c.Session.MachineID, CC: c.Session.CCSessionID, Harness: c.Session.Harness,
			Attended: c.Session.Attended, LaunchRel: c.Session.LaunchRel})
	}
	return out
}

// progressRecords 는 기록 절(잡 · 탈락 사유 분포 · 스냅숏)을 채운다. 축마다 못 읽으면 nil 과 실패 한 줄이다.
func (s *Service) progressRecords(ctx context.Context, project string, view *ProgressView, d *derive) {
	if jobs, err := s.st.UnackedJobs(ctx, project, progressJobLimit); err != nil {
		d.fail("jobs", err)
	} else {
		view.Jobs = make([]ProgressJob, 0, len(jobs))
		for _, j := range jobs {
			row := ProgressJob{ID: j.ID, Kind: j.Kind, ItemID: j.ItemID, State: j.State, FailKind: j.FailKind, LogTail: clip(j.LogTail, 400)}
			if !j.EndedAt.IsZero() {
				at := j.EndedAt
				row.EndedAt = &at
			}
			view.Jobs = append(view.Jobs, row)
		}
	}
	if evals, err := s.st.ListPickEvals(ctx, project, progressEvalLimit); err != nil {
		d.fail("pick-evals", err)
	} else {
		st := RejectionDistribution(evals)
		view.Rejections = &st
	}
	proj, err := s.st.GetProject(ctx, project)
	if err != nil {
		d.fail("snapshots", err)
		return
	}
	sn := &ProgressSnapshots{Branch: proj.DefaultBranch, Rows: []ProgressSnapshot{}}
	switch ref, err := s.st.GetRefState(ctx, project, proj.DefaultBranch); {
	case err == nil:
		sn.Current = ref.SHA
		at := ref.At
		sn.At = &at
	case !errors.Is(err, store.ErrNotFound):
		d.fail("snapshot-ref", err) // 못 읽은 현재 입력은 지어 내지 않는다 - 판정이 unknown 으로 떨어진다
	}
	list, err := s.st.ListSnapshots(ctx, project)
	if err != nil {
		d.fail("snapshots", err)
		return
	}
	for _, x := range list {
		sn.Rows = append(sn.Rows, ProgressSnapshot{Key: x.Key, Value: x.Value, Method: string(x.Method), Evidence: clip(x.Evidence, 300),
			ComputedAt: x.ComputedAt, Verdict: JudgeSnapshot(x.InputDigest, sn.Current)})
	}
	view.Snapshots = sn
}

// LinkedJudgment 는 판단 하나와 그것이 거는 카드 줄이다(DecisionCards). 결정 기록 · 판단 목록(JudgmentRow) · 진행 화면의 막힘 · 물음이 이
// 꼴 하나로 카드를 낸다 - 화면은 cards 만 그린다(건 카드가 없으면 [], 제목을 못 찾은 이 프로젝트 카드는 빈 제목).
type LinkedJudgment struct {
	model.Judgment
	Cards []DecisionCard `json:"cards"`
}

// linkJudgments 는 판단들에 건 카드를 붙인다. 순수 함수다(질의 없음 - titles 는 부르는 쪽이 이미 읽은 이 프로젝트 항목 id → 제목). 비어도
// [] 다(null 은 「못 읽음」 자리다).
func linkJudgments(project string, js []model.Judgment, titles map[string]string) []LinkedJudgment {
	out := make([]LinkedJudgment, 0, len(js))
	for _, j := range js {
		out = append(out, LinkedJudgment{Judgment: j, Cards: DecisionCards(project, j.Links, titles)})
	}
	return out
}

// snapshotTitles 는 스냅숏이 읽은 카드(열린 · 선점 · 닫힌 최근)의 id → 제목이다. 순수 함수다. 스냅숏은 한 프로젝트의 행만 읽는다.
func snapshotTitles(snap store.BoardSnapshot) map[string]string {
	out := make(map[string]string, len(snap.Items)+len(snap.Closed))
	for _, list := range [][]model.Item{snap.Items, snap.Closed} {
		for _, it := range list {
			out[it.ID] = it.Title
		}
	}
	return out
}

// JudgmentRow 는 판단 목록 한 줄이다. SupersededBy 는 이 판단을 정정한 새 판단 id 다(없으면 빈 글 - 역참조를 못 읽었으면 Failures 한 줄).
// Author 는 judgment.author 의 계정(nil 이면 쓴 사람 칸이 빈 판단 - 계정 없는 주체가 썼다), Via 는 어느 표면이 썼나(KanbanJudgment 와 같은 꼴).
type JudgmentRow struct {
	LinkedJudgment
	SupersededBy string        `json:"superseded_by,omitempty"`
	Author       *board.Person `json:"author"`
	Via          string        `json:"via"`
}

// JudgmentsView 는 판단 목록이다. Query 가 비면 최근 handoff · decision, 있으면 검색 결과다.
type JudgmentsView struct {
	Project string        `json:"project"`
	Query   string        `json:"query"`
	Results []JudgmentRow `json:"results"`
	Derived
}

// Judgments 는 판단 최근 목록 · 검색이다(옛 대시보드 「판단 검색」 절 그대로). 정정된 판단을 거르지 않고 표식만 붙인다(이력 축이라 전수가
// 맞다). 질의는 결정 화면(Decisions)과 한 벌이다 - store.ListJudgments · judgmentRows.
func (s *Service) Judgments(ctx context.Context, project, q string) (JudgmentsView, error) {
	q = strings.TrimSpace(q) // 공백뿐인 검색어는 검색어 없음이다(검색 질의가 빈 낱말로 서지 않는다)
	project, err := s.GateTargetProject(ctx, "", project)
	if err != nil {
		return JudgmentsView{}, err
	}
	// 없는 프로젝트는 빈 목록이 아니라 404 다(진행 화면과 같다) - 오타 난 좌표가 「판단 0건」으로 읽히지 않게.
	if _, err := s.st.GetProject(ctx, project); err != nil {
		return JudgmentsView{}, err
	}
	query := store.JudgmentQuery{Project: project, Kinds: []model.JudgmentKind{model.JudgmentHandoff, model.JudgmentDecision},
		Limit: judgmentRecentLimit}
	if q != "" {
		query = store.JudgmentQuery{Project: project, Text: q, Limit: judgmentSearchLimit} // 검색은 모든 종류다
	}
	page, err := s.st.ListJudgments(ctx, query)
	if err != nil {
		return JudgmentsView{}, err
	}
	now := s.now()
	d := &derive{}
	out := JudgmentsView{Project: project, Query: q, Results: s.judgmentRows(ctx, project, page, boardPersons(page.Accounts), d)}
	out.Derived = d.result(now)
	return out, nil
}

// judgmentRows 는 판단 목록 한 쪽을 화면 줄로 옮긴다: 건 카드(제목은 그 쪽이 함께 읽은 page.Items) · 정정 표식 · 쓴 사람 · 표면. 진행 화면 판단 절(Judgments)과 결정 화면(Decisions)이
// 이 한 벌을 쓴다. 정정 표식(SupersededBy)을 못 읽으면 표식 없는 목록과 Failures 한 줄이다 - 표식 없는 목록이 목록 없는 것보다 낫다.
func (s *Service) judgmentRows(ctx context.Context, project string, page store.JudgmentPage, accounts map[string]board.Person, d *derive) []JudgmentRow {
	out := make([]JudgmentRow, 0, len(page.Judgments))
	var by map[string]string
	if len(page.Judgments) > 0 {
		var err error
		if by, err = s.st.SupersededBy(ctx, project); err != nil {
			d.fail("superseded", err)
		}
	}
	for _, j := range linkJudgments(project, page.Judgments, page.Items) {
		a := page.Authors[j.ID]
		out = append(out, JudgmentRow{LinkedJudgment: j, SupersededBy: by[j.ID], Author: board.PersonOf(accounts, a.Author), Via: a.Via})
	}
	return out
}
