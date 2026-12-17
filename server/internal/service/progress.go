package service

import (
	"context"
	"errors"
	"fmt"
	"slices"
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
	LaunchRel *string `json:"launch_rel"` // 띄운 자리(그 기기가 관측해 맡긴 값 - 저장소 뿌리 기준, "" = 뿌리, null = 모른다)
}

// ProgressCoordAccount 는 조정 세션 줄의 받는 계정 하나의 첫 칸이다(judge.DoorbellLadder 의 첫 칸 - 그 계정 기기의 살아 있는 세션에서).
// Rung 이 0 이면 그 계정에 살아 있는 조정 세션이 한 곳도 없다(전달 대기). Subproject 는 ② 칸일 때만 그 서브 프로젝트 이름이다. Account 는
// 받는 계정의 사람 칸이다(원장 계정 칸에서 채운다 - 없으면 nil 이고 AccountID 만).
type ProgressCoordAccount struct {
	AccountID  string                 `json:"account_id"`
	Account    *board.Person          `json:"account,omitempty"`
	Rung       int                    `json:"rung"`
	Name       string                 `json:"name"`
	Subproject string                 `json:"subproject,omitempty"`
	Sessions   []ProgressCoordSession `json:"sessions"`
}

// ProgressCoordinator 는 「알림이 가는 칸」이다 - 받는 계정마다 첫 칸(coordLine). 진행 화면은 프로젝트 몫에 새로 맡길 일(ask), 칸반 갈래 머리는
// 그 갈래에 새로 맡길 일, 카드 상세는 그 카드의 사람 동작(댓글 · 했어 · 고르기 · 옮기기 · 담당자)의 받는 계정이다. Rule 은 받는 계정을 고른 줄
// (judge.Rule*)이고 빈 글이면 받는 계정이 없다(Accounts 빈 배열). Degraded 면 갈래 재료를 못 읽어 ② · ③ · ④ 를 판정하지 않았다(① · ⑤ 만).
type ProgressCoordinator struct {
	Rule     string                 `json:"rule"`
	Degraded bool                   `json:"degraded"`
	Accounts []ProgressCoordAccount `json:"accounts"`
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
	// HolderEnd 는 쥔 대화의 끝 관측이다(표시 전용 - 회수 판정은 사람이 한다). 이 화면이 회수할 수 있는 카드일 때만 있고(endSeesOf - CanReclaim), 못 읽었으면
	// 없고 파생 실패(holder-end)가 남는다.
	HolderEnd *judge.EndView `json:"holder_end,omitempty"`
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
	// 카드(오래전에 닫힌 것 · 지워진 것)는 빈 제목(화면 「미확인」)이고, 남의 프로젝트 카드는 제목을 찾지 않는다(LinkedCards).
	titles := snapshotTitles(snap)
	view.Blocked, view.Asks = linkJudgments(project, bv.Blocked, titles), linkJudgments(project, bv.Asks, titles)
	if !bv.OldestOutside.IsZero() {
		o := bv.OldestOutside
		view.OldestOutside = &o
	}

	coord, coordIDs := s.progressCoordinator(ctx, project, d)
	convs, ended := s.progressConversations(ctx, project, bv, now, d)
	rows, err := s.progressRows(ctx, bv, snap, slices.Concat(coordIDs, ended))
	if err != nil {
		return ProgressView{}, err
	}
	list, facts, cards, footless := progressFacts(bv, snap, rows, convs, ended)
	view.Footless = footless
	view.People = board.ProgressTree(list, cards, accounts)
	view.Claims = s.progressClaims(ctx, project, snap, facts)
	attachHolderEnds(view.Claims, bv.HolderEnds)
	if coord != nil {
		// 조정 세션 줄의 사실은 진행 묶음과 한 벌이다(창 안이면 그 줄의 파생 · 최근 판단까지) - 따로 지으면 창 안 세션이 여기서만
		// 「안 읽음(창 밖)」이 된다. 묶음에 없는 세션(창 밖 · 선점 없음)만 칸에서 짓는다.
		for a := range coord.Accounts {
			line := &coord.Accounts[a]
			line.Account = board.PersonOf(accounts, line.AccountID)
			for i := range line.Sessions {
				id := line.Sessions[i].ID
				f, ok := facts[id]
				if !ok {
					f = sessionFacts(rows[id], id, spanOf(false))
				}
				line.Sessions[i].ProgressSessionFacts = f
			}
		}
	}
	view.Coordinator = coord
	s.progressRecords(ctx, project, &view, d)
	view.Derived = d.result(now)
	view.Derived.Freshness = bv.Freshness // 세션 줄의 git 파생 관측 시각 - 화면의 「관측 N초 전」
	return view, nil
}

// axisConversation 은 세션 줄 대화 표지의 파생 축이다(못 읽으면 표지를 모른다 - 「표지 없음」이 아니다).
const axisConversation = "conversation"

// progressConversations 는 진행 줄의 대화 표지다(store.SessionMarksOf): 창 안 세션마다 지금 대화(세션 행의 cc)의 표지, 그리고 창 밖 세션 가운데
// 미확인 창(board.ConvUnlinkedWindow) 안에 지금 대화의 「연결할 카드 미확인」 표지를 가진 것(ended - 늦은 표지 순)의 그 표지만
// (endedConversation). 끝난 대화의 미확인 표지는 정산 자식 · 기기 훑기가 늦게 올리므로 그 세션은 대개 창 밖이다 - 창 안 세션만 읽으면
// 보드에 끝내 안 보인다. 표지는 활동이 아니다: ended 세션도 창 판정은 그대로(창 밖 줄)다. 못 읽으면 실패 한 줄(conversation)이고 읽은
// 데까지만 싣는다. ended 가 상한을 넘으면 그 사실을 한 줄 남긴다(안 보임 ≠ 없음).
func (s *Service) progressConversations(ctx context.Context, project string, bv BoardView, now time.Time, d *derive) (
	map[string]*board.ProgressConversation, []string) {
	convs := make([]store.SessionConv, 0, len(bv.Sessions))
	inSpan := make([]string, 0, len(bv.Sessions))
	for _, c := range bv.Sessions {
		convs = append(convs, store.SessionConv{Session: c.View.Session.ID, CC: c.View.Session.CCSessionID})
		inSpan = append(inSpan, c.View.Session.ID)
	}
	out, err := s.st.SessionMarksOf(ctx, convs, now)
	if err != nil {
		d.fail(axisConversation, err)
		return nil, nil
	}
	late, more, err := s.st.EndedUnlinkedSessions(ctx, project, inSpan, now, progressEndedMax)
	if err != nil {
		d.fail(axisConversation, err)
		return out, nil
	}
	if more {
		d.note(axisConversation, fmt.Sprintf("끝난 대화의 연결할 카드 미확인이 세션 %d개를 넘는다 - 늦은 %d개만 싣는다", progressEndedMax, progressEndedMax))
	}
	marks, err := s.st.SessionMarksOf(ctx, late, now)
	if err != nil {
		d.fail(axisConversation, err)
		return out, nil
	}
	var ended []string
	for _, c := range late {
		if conv := endedConversation(marks[c.Session]); conv != nil {
			out[c.Session] = conv
			ended = append(ended, c.Session)
		}
	}
	return out, ended
}

// progressEndedMax 는 진행 화면에 싣는 「끝난 대화의 미확인」 세션 수다.
const progressEndedMax = 50

// endedConversation 은 창 밖 세션의 대화 표지에서 「연결할 카드 미확인」만 남긴 것이다(없으면 nil). 질문 대기 · 소유자 지시 · 사람 손은 그
// 대화의 **지금** 상태라 끝난 대화에는 그리지 않는다. 순수 함수다.
func endedConversation(c *board.ProgressConversation) *board.ProgressConversation {
	if c == nil || c.Unlinked == nil {
		return nil
	}
	return &board.ProgressConversation{Unlinked: c.Unlinked, Heads: []board.ConvHead{}}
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

// progressFacts 는 진행 묶음(board.ProgressTree)의 입력이다: 세션 줄(창 안 → 창 밖 선점 → 끝난 대화의 미확인(ended) → 선점 · 띄운 세션 순으로
// 처음 본 것), 그 표,
// 열린 · 선점 카드, 창 안인데 발자국이 없는 세션 id. 순수 함수다.
func progressFacts(bv BoardView, snap store.BoardSnapshot, rows map[string]store.BoardSession, convs map[string]*board.ProgressConversation,
	ended []string) (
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
		f.Derive, f.Note, f.Conversation = deriveOf(c), noteOf(c.View.LastNote), convs[c.View.Session.ID]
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
	for _, id := range ended { // 끝난 대화의 미확인 표지를 가진 창 밖 세션 - 창 밖 줄 그대로에 그 표지만 싣는다
		f, ok := facts[id]
		if !ok {
			f = sessionFacts(rows[id], id, spanOf(false))
		}
		f.Conversation = convs[id]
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
	d := &board.ProgressDerive{Paths: len(c.View.Paths), HasFootprint: c.View.HasFootprint, Observing: c.Observing, Error: c.DeriveError, Obs: c.Obs}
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

// attachHolderEnds 는 선점 줄마다 쥔 대화의 끝 관측을 단다(첫째 축 「마지막 신호」 옆 보조 줄의 재료). 칸은 진행 화면이 이미 부른 보드가 읽은
// 것(BoardView.HolderEnds - 보는 주체의 범위 안 선점 카드만)이다 - 다시 읽지 않는다. 보드가 못 읽었으면 칸이 없고 그 파생 실패(holder-end)
// 한 줄은 보드의 실패를 옮겨 받은 진행 화면에 이미 있다(두 번 읽어 두 줄을 내지 않는다). 보드 읽기 뒤에 생긴 선점은 칸이 없다(표시 전용 -
// 다음 새로 고침에 선다). 순수 함수다.
func attachHolderEnds(claims []ProgressClaim, ends map[string]judge.EndView) {
	for i := range claims {
		if e, ok := ends[claims[i].Holder]; ok {
			claims[i].HolderEnd = &e
		}
	}
}

// progressCoordinator 는 프로젝트 몫의 조정 세션 줄이다: 프로젝트 몫에 지금 새로 맡길 일(ask)이 받을 계정마다 첫 칸(accountLadders - 빈 카드).
// 못 읽으면 nil 과 실패 한 줄이다. 둘째 반환은 그 줄의 세션 id 들이다(세션 칸을 함께 읽는다).
func (s *Service) progressCoordinator(ctx context.Context, project string, d *derive) (*ProgressCoordinator, []string) {
	var out *ProgressCoordinator
	err := s.st.ReadTx(ctx, func(r store.Reader) error {
		now := s.now()
		launched, err := store.LaunchedCoordinatorsIn(ctx, r, project, now)
		if err != nil {
			return err
		}
		base, per, err := s.accountLadders(ctx, r, project, store.DoorbellCard{}, nil, launchedAccounts(launched), now)
		if err != nil {
			return err
		}
		rule, accounts := askRecipients(base.Ask, nil, launched)
		out = coordLine(rule, accounts, base.In.BranchesKnown, per, nil)
		return ctx.Err() // 마지막 질의 뒤에 기한이 끝났을 수 있다
	})
	if err != nil {
		d.fail("coordinator", err)
		return nil, nil
	}
	return out, out.sessionIDs()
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
