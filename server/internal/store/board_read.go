package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/kweiza/flightdeck/internal/board"
	"github.com/kweiza/flightdeck/internal/model"
)

// 서버 보드(칸반 · 카드 상세)가 읽는 원장 재료다. 읽기만 한다 - 세션 · 항목 · 이벤트 어디에도 쓰지 않는다.
//
// ★ 사람 축(작성자 · 담당자 · 작업 중 사용자)은 **원장 칸에서만** 온다: item.created_by · item.assignee · 세션의 계정(sessionAccountSQL -
//   session.account_id, 비면 machine.account_id) · judgment.author · item_revision.author. 요청이 대는 이름은 없다(행위자는 토큰에서 - 그 칸을 채운 것은 쓰기 때의 인증 주체다). 칸이 비었거나 가리키는 행이
//   없으면 빈 값으로 두고, 그리는 쪽(board.PeopleOf)이 「미확인」으로 말한다.

// BoardAccount 는 화면에 그릴 계정 칸이다. email · 암호 · 역할은 싣지 않는다 - 보드는 누구인지만 그린다.
type BoardAccount struct {
	ID          string `json:"id"`
	Login       string `json:"login"`
	DisplayName string `json:"display_name"`
	Disabled    bool   `json:"disabled"`
}

// BoardSession 은 작업 중 사용자 축의 원장 재료다: 세션 → 기기 → 계정과 그 세션의 마지막 신호. Found 가 거짓이면 세션 행이 없다(지워진
// 세션을 가리키는 선점 · dispatched_by) - 나머지 칸은 빈다.
type BoardSession struct {
	SessionID   string
	Found       bool
	MachineID   string
	MachineName string // machine.name(기기 로그인 때 정한 이름). 비면 옛 기기다
	Hostname    string // machine.hostname(세션 열기가 실은 관측)
	AccountID   string // 세션의 계정(sessionAccountSQL - 세션 행, 비면 기기의 계정). 비면 계정에 안 묶인 세션이다
	LastSignal  *time.Time
	// Signals 는 신호 종류마다의 마지막 시각이다(온 적 없는 종류는 키가 없다). 진행 화면은 종류를 접지 않고 나란히 그리고, 활동(prompt ·
	// tool · commit)과 활동 아닌 것(mcp · push)을 가른다(설계 §4) - LastSignal 은 그 가운데 가장 늦은 것이다(정렬 · 칸반의 나이).
	Signals map[model.SignalKind]time.Time
	State   string // 세션 행의 상태 · 표시 이름(진행 화면이 창 밖 · 띄운 세션 줄에 그린다)
	Label   string
}

// BoardClaim 은 살아 있는 선점 하나다(풀리지 않은 claim 행).
type BoardClaim struct {
	SessionID string
	At        time.Time
}

// BoardSnapshot 은 칸반 한 장의 원장 재료를 **한 읽기 트랜잭션**에서 읽은 것이다 - 목록 · 표지(개정 번호 · 선점) · 사람 축 칸이 같은 시점이다.
type BoardSnapshot struct {
	Items       []model.Item // 열린 · 선점된 항목(만든 순) - 선점된 항목도 진행 중 열에 그려야 하므로 state 'claimed' 를 함께 읽는다
	Closed      []model.Item // 닫힌 항목 최근 순 limit 장(ListClosed 와 같은 술어 · 정렬)
	ClosedTotal int          // limit 에 안 잘린 닫힌 항목 전체 수
	CreatedBy   map[string]string
	Revs        map[string]int64      // 항목 id -> 개정 번호(한 번도 안 고친 항목은 키가 없다 = 0)
	Claims      map[string]BoardClaim // 항목 id -> 살아 있는 선점
	Sessions    map[string]BoardSession
	Accounts    map[string]BoardAccount
	// Structure 는 구조 축(갈래 · 가족 · 낡음)이다 - BoardAxes.Structure 로 물었을 때만 찬다(안 물었으면 nil).
	Structure *BoardStructure
}

// BoardAxes 는 칸반 스냅숏이 목록과 같은 읽기 트랜잭션에서 함께 읽을 구조 축이다. Structure 가 거짓이면 아무 축도 안 읽는다(진행
// 화면 - 읽고 안 쓰는 축을 지어 내지 않는다).
type BoardAxes struct {
	Structure bool
	// Scope 는 부모 좌표의 읽기 범위다(show 의 가족과 같은 판정 - 범위 밖 부모는 제목 · 상태를 읽지도 않는다). nil 이면 전부 범위 안이다.
	Scope FamilyScope
	// Health 는 서브 프로젝트 낡음(건강) 축도 읽는가다(칸반 머리만 - 질의 한 장 /ui/query.json 은 머리가 없어 안 읽는다). HealthBy 는 그 질의의
	// 기한이다(readHealth - 0 이면 안 묶는다).
	Health   bool
	HealthBy time.Time
	// Links 는 표 전용 축(선행 좌표 · 선행 요약 · 막히는 카드 - board_links.go)도 읽는가다(질의 한 장 /ui/query.json 만 - 칸반 머리는 그 칸을
	// 그리지 않아 안 읽는다: 읽고 안 쓰는 축을 지어 내지 않고, 그 축의 실패를 칸반 알림에 싣지 않는다). LastJudgment 는 카드마다 가장 늦은
	// 판단(표의 「마지막 판단」 칸 · 칸반과 대시보드의 막힘 - 같은 읽기)을 읽는가다.
	Links        bool
	LastJudgment bool
	// HumanTurns 는 사람 차례 상태의 카드(열린 · 선점 항목 중 board.InHumanTurnState - 선점돼 진행 중 열에 있어도)마다 마지막 사람 차례 진입과 그 뒤 마지막 사람
	// 동작 시각을 읽는가다(칸반 카드의 turn_at · back_at - readLastHumanTurns). 칸반 머리만 읽는다.
	HumanTurns bool
}

// BoardBrief 는 카드들이 가리키는 다른 카드 좌표(부모 · 선행 · 막히는 카드) 하나의 요약이다: 범위 밖이면 OutOfScope, 원장에 없으면 Missing
// 이고, 둘 다 아니면 Brief 에 제목(model.FamilyTitleLimit 룬까지) · 상태가 찬다. Brief 의 좌표는 늘 그 좌표다(readBoardBriefs 하나가 짓는다).
type BoardBrief struct {
	Brief      model.ItemBrief
	Missing    bool
	OutOfScope bool
}

// BoardStructure 는 칸반 카드의 구조 축 재료다(BoardSnapshot 과 한 스냅숏). 축마다 그 축만 실패한다(보조 축 저장점 - readAside).
type BoardStructure struct {
	// Children 은 카드(열린 · 선점 · 실은 끝남 카드) 중 자식이 있는 것의 자식 셈이다(자식 없는 카드는 키가 없다). Parents 는 카드들이
	// 가리키는 부모 좌표마다의 요약이다. 둘 중 하나라도 못 읽으면 FamilyErr 만 찬다(둘 다 nil - 「자식 없음」이 아니라 「모른다」).
	Children  map[string]model.ChildCount
	Parents   map[model.ItemRef]BoardBrief
	FamilyErr error
	// Branch 는 갈래 판정 재료(정의 · 명부)다. 집계 카드(Branch.Cards)는 안 읽는다 - 열린 · 선점 목록(Items)이 같은 술어(branchCardsSQL)다.
	Branch BranchRead
	// BoardLinks 는 선행 · 막히는 카드 · 마지막 판단 축이다(board_links.go - 표의 선행 칩 · 마지막 판단 한 줄).
	BoardLinks
	// HumanTurns 는 사람 차례 상태의 카드 id → 사람 차례 두 기록의 원문(HumanTurnStamps - 해석은 그 사슬이 카드마다 한다)이다(BoardAxes.HumanTurns 로 물었을 때만 - 안 물었으면 nil, 진입 ·
	// 동작 기록이 다 없는 카드는 키가 없다). 못 읽으면 nil 이고 HumanTurnsErr 가 찬다(「기록 없음」이 아니라 「모른다」).
	HumanTurns    map[string]HumanTurnStamps
	HumanTurnsErr error
	// Health 는 서브 프로젝트 낡음의 원장 재료다(정의가 있고 갈래 재료를 읽었을 때만 - 스냅숏의 마지막 질의들).
	Health *HealthRead
}

// boardCols 는 보드가 읽는 항목 칸이다: model.Item 의 칸 뒤에 만든 계정. scanBoardItem 이 이 순서로 읽는다.
const boardCols = itemCols + `, created_by`

// scanBoardItem 은 boardCols 한 행을 읽는다 - 앞 칸은 scanItem 그대로(항목 해석을 두 벌로 두지 않는다).
func scanBoardItem(sc interface{ Scan(...any) error }) (model.Item, string, error) {
	var by sql.NullString
	it, err := scanItem(scanWithTail{sc, []any{&by}})
	return it, str(by), err
}

// scanWithTail 은 Scan 의 목적지 뒤에 칸 몇 개를 덧붙인다.
type scanWithTail struct {
	sc   interface{ Scan(...any) error }
	tail []any
}

func (s scanWithTail) Scan(dest ...any) error { return s.sc.Scan(append(dest, s.tail...)...) }

// BoardSnapshot 은 칸반 한 장의 재료를 한 읽기 트랜잭션에서 읽는다. doneLimit 은 끝남 열에 실을 장 수다(음수면 전부 - withLimit).
// axes 가 구조 축을 물으면 같은 트랜잭션의 끝에서 읽는다(readBoardStructure).
func (s *Store) BoardSnapshot(ctx context.Context, project string, doneLimit int, axes BoardAxes) (BoardSnapshot, error) {
	out := BoardSnapshot{CreatedBy: map[string]string{}, Claims: map[string]BoardClaim{}}
	err := s.readTx(ctx, func(q *txConn) error {
		args := []any{project}
		collect := func(dst *[]model.Item) func(*rowSet) error {
			return func(r *rowSet) error {
				it, by, err := scanBoardItem(r)
				if err != nil {
					return err
				}
				if by != "" {
					out.CreatedBy[it.ID] = by
				}
				*dst = append(*dst, it)
				return nil
			}
		}
		if err := eachRow(ctx, q, `SELECT `+boardCols+` FROM item WHERE project = ? AND state IN ('open','claimed') ORDER BY created_at, id`,
			args, "보드의 열린 항목", collect(&out.Items)); err != nil {
			return err
		}
		from, cargs := closedFrom(project, "")
		if err := q.QueryRowContext(ctx, `SELECT COUNT(*)`+from, cargs...).Scan(&out.ClosedTotal); err != nil {
			return fmt.Errorf("보드의 닫힌 항목 수 조회 실패(project=%q): %w", clip(project, 64), err)
		}
		list, largs := closedList(boardCols, project, "", doneLimit)
		if err := eachRow(ctx, q, list, largs, "보드의 닫힌 항목", collect(&out.Closed)); err != nil {
			return err
		}
		var err error
		if out.Revs, err = readItemRevs(ctx, q, project); err != nil {
			return err
		}
		if err := eachRow(ctx, q, `SELECT item_id, session_id, at FROM claim WHERE project = ? AND released_at IS NULL`, args,
			"보드의 살아 있는 선점", func(r *rowSet) error {
				var id, sid, at string
				if err := r.Scan(&id, &sid, &at); err != nil {
					return err
				}
				t, err := parseTime(at)
				if err != nil {
					return err
				}
				out.Claims[id] = BoardClaim{SessionID: sid, At: t}
				return nil
			}); err != nil {
			return err
		}
		ids := map[string]bool{}
		for _, c := range out.Claims {
			ids[c.SessionID] = true
		}
		for _, it := range out.Items {
			if it.DispatchedBy != "" {
				ids[it.DispatchedBy] = true
			}
		}
		if out.Sessions, err = readBoardSessions(ctx, q, ids); err != nil {
			return err
		}
		if out.Accounts, err = readBoardAccounts(ctx, q); err != nil || !axes.Structure {
			return err
		}
		var human []string // 사람 차례 상태의 카드(열과 무관 - board.InHumanTurnState, 닫힌 카드는 아니다 - 열린 · 선점 목록만 본다)
		for _, it := range out.Items {
			if _, claimed := out.Claims[it.ID]; axes.HumanTurns && board.InHumanTurnState(board.Column(it, claimed), board.HumanState(it.Labels)) {
				human = append(human, it.ID)
			}
		}
		out.Structure, err = s.readBoardStructure(ctx, q, project, append(append([]model.Item(nil), out.Items...), out.Closed...), human, axes)
		return err
	})
	if err != nil {
		return BoardSnapshot{}, err
	}
	return out, nil
}

// readBoardStructure 는 칸반 카드 cards 의 구조 축을 읽기 트랜잭션 q 의 끝에서 읽는다: 가족(자식 셈 · 부모 요약) → 갈래 재료 → 선행 ·
// 막히는 카드 → 마지막 판단 → 사람 차례 진입(human - 사람 차례 상태의 카드 id, board.InHumanTurnState) → (정의가 있으면) 건강. 가족 · 갈래 · 진입은 보조 축
// 저장점(readAside)이라 실패해도 뒤 축이 이어 읽고, 건강은 문장 기한(statement_timeout)을 거는 마지막 질의들이다(OpenSnapshot 과 같은
// 순서 규칙).
func (s *Store) readBoardStructure(ctx context.Context, q *txConn, project string, cards []model.Item, human []string,
	axes BoardAxes) (*BoardStructure, error) {
	out := &BoardStructure{}
	aside := &Tx{tx: q, ctx: ctx, s: s}
	ferr, err := s.readAside(aside, AxisFamily, func() (rerr error) {
		ids := make([]string, 0, len(cards)) // 이번 응답에 실을 카드만 센다(과거 부모의 자식까지 훑지 않는다)
		for _, it := range cards {
			ids = append(ids, it.ID)
		}
		if out.Children, rerr = readChildCountsOf(ctx, q, project, ids); rerr != nil {
			return rerr
		}
		out.Parents, rerr = readBoardParents(ctx, q, cards, axes.Scope)
		return rerr
	})
	if err != nil {
		return nil, err
	}
	if ferr != nil {
		out.Children, out.Parents, out.FamilyErr = nil, nil, fmt.Errorf("가족(자식 셈 · 부모 요약) 읽기 실패: %w", ferr)
	}
	berr, err := s.readAside(aside, AxisSubproject, func() (rerr error) {
		out.Branch, rerr = branchRead(ctx, q, project, false)
		return rerr
	})
	if err != nil {
		return nil, err
	}
	out.Branch = branchAxis(out.Branch, berr)
	if out.BoardLinks, err = s.readBoardLinks(aside, q, project, cards, axes); err != nil {
		return nil, err
	}
	if axes.HumanTurns {
		terr, err := s.readAside(aside, AxisHumanTurns, func() (rerr error) {
			out.HumanTurns, rerr = readLastHumanTurns(ctx, q, project, human)
			return rerr
		})
		if err != nil {
			return nil, err
		}
		if terr != nil {
			out.HumanTurns, out.HumanTurnsErr = nil, fmt.Errorf("사람 차례 진입 · 동작 시각 읽기 실패: %w", terr)
		}
	}
	if !axes.Health || out.Branch.Err != nil || len(out.Branch.Source.Defs) == 0 {
		return out, nil // 건강을 안 물었거나 정의가 없거나 갈래 재료를 못 읽었으면 건강을 묻지 않는다
	}
	h, err := s.readHealth(ctx, q, project, nil, false, axes.HealthBy) // 마지막 질의들이다(HealthRead)
	out.Health = &h
	return out, err
}

// boardParentBatch 는 카드 요약 질의 하나에 싣는 id 수다(자리표시 수 상한을 넉넉히 밑돈다).
const boardParentBatch = 500

// readBoardParents 는 카드들이 가리키는 부모 좌표마다의 요약이다(readBoardBriefs - 선행 · 막히는 카드와 같은 범위 판정 · 같은 읽기).
func readBoardParents(ctx context.Context, q dbtx, cards []model.Item, scope FamilyScope) (map[model.ItemRef]BoardBrief, error) {
	refs := make([]model.ItemRef, 0, len(cards))
	for _, it := range cards {
		if it.Parent != nil {
			refs = append(refs, *it.Parent)
		}
	}
	return readBoardBriefs(ctx, q, refs, scope)
}

// readBoardBriefs 는 카드 좌표 refs 마다의 요약을 q 에서 읽는다 - 보드가 다른 카드의 제목 · 상태를 싣는 자리(부모 · 선행 · 막히는 카드)가
// 모두 이 하나를 지난다. 좌표의 프로젝트마다 읽기 범위(scope)를 한 번 재고(show 의 readFamily 와 같은 judgeScope), 범위 밖 프로젝트의 좌표는
// 제목 · 상태를 읽지도 않는다. 질의는 범위 안 프로젝트마다 묶음이다(카드 수에 비례하지 않게). 범위 판정 · 읽기 실패는 오류다(「없음」으로
// 접지 않는다). 같은 좌표가 여러 번 와도 한 번만 읽는다.
func readBoardBriefs(ctx context.Context, q dbtx, refs []model.ItemRef, scope FamilyScope) (map[model.ItemRef]BoardBrief, error) {
	out := map[model.ItemRef]BoardBrief{}
	byProject := map[string][]string{}
	for _, ref := range refs {
		if _, ok := out[ref]; ok {
			continue
		}
		out[ref] = BoardBrief{Brief: model.ItemBrief{ItemRef: ref}, Missing: true} // 읽어서 찾으면 아래에서 고친다
		byProject[ref.Project] = append(byProject[ref.Project], ref.Item)
	}
	projects := make([]string, 0, len(byProject))
	for p := range byProject {
		projects = append(projects, p)
	}
	sort.Strings(projects) // 질의 순서를 고정한다(같은 입력에 같은 질의)
	for _, p := range projects {
		in, err := judgeScope(ctx, q, scope, p)
		if err != nil {
			return nil, err
		}
		ids := byProject[p]
		if !in {
			for _, id := range ids {
				out[model.ItemRef{Project: p, Item: id}] = BoardBrief{Brief: model.ItemBrief{ItemRef: model.ItemRef{Project: p, Item: id}}, OutOfScope: true}
			}
			continue
		}
		sort.Strings(ids)
		for len(ids) > 0 {
			n := min(len(ids), boardParentBatch)
			batch := ids[:n]
			ids = ids[n:]
			args := make([]any, 0, n+1)
			args = append(args, p)
			for _, id := range batch {
				args = append(args, id)
			}
			if err := eachRow(ctx, q, `SELECT id, `+familyTitleCol+`, state FROM item WHERE project = ? AND id IN (`+
				strings.TrimSuffix(strings.Repeat("?, ", n), ", ")+`)`, args, "카드 요약", func(r *rowSet) error {
				var id, title, state string
				if err := r.Scan(&id, &title, &state); err != nil {
					return err
				}
				b := model.ItemBrief{ItemRef: model.ItemRef{Project: p, Item: id}, State: model.ItemState(state)}
				b.Title, b.TitleTruncated = familyTitle(title)
				out[b.ItemRef] = BoardBrief{Brief: b}
				return nil
			}); err != nil {
				return nil, err
			}
		}
	}
	return out, nil
}

// JudgmentAuthor 는 판단 하나의 쓴 사람 칸이다(judgment.author · judgment.via). 비면 원장에 그 칸이 없다(옛 행).
type JudgmentAuthor struct {
	Author string
	Via    string
}

// ItemPeople 은 카드 상세의 사람 축 원장 재료다(한 읽기 트랜잭션). 표지(ShowItem 의 스냅숏)와 다른 시점일 수 있다 - 표시 전용이고 사람
// 동작의 기대값으로 쓰지 않는다.
type ItemPeople struct {
	CreatedBy       string
	Claim           *BoardClaim // 살아 있는 선점(없으면 nil)
	Sessions        map[string]BoardSession
	JudgmentAuthors map[string]JudgmentAuthor // 판단 id -> 쓴 사람
	RevisionAuthors map[int]string            // 개정 번호 -> 고친 계정(NULL 이면 키 없음)
	Accounts        map[string]BoardAccount
}

// ItemPeople 은 항목 하나의 사람 축 재료를 읽는다. 항목이 없으면 ErrNotFound 꼴(getItem 과 같은 오류)이다.
func (s *Store) ItemPeople(ctx context.Context, project, itemID string) (ItemPeople, error) {
	out := ItemPeople{JudgmentAuthors: map[string]JudgmentAuthor{}, RevisionAuthors: map[int]string{}}
	err := s.readTx(ctx, func(q *txConn) error {
		it, err := getItem(ctx, q, project, itemID)
		if err != nil {
			return err
		}
		var by sql.NullString
		if err := q.QueryRowContext(ctx, `SELECT created_by FROM item WHERE project = ? AND id = ?`, project, itemID).Scan(&by); err != nil {
			return fmt.Errorf("항목의 만든 계정 조회 실패(project=%q id=%q): %w", clip(project, 64), clip(itemID, 64), err)
		}
		out.CreatedBy = str(by)
		ids := map[string]bool{}
		if c, err := claimRow(ctx, q, project, itemID); err == nil && c.ReleasedAt == nil && c.SessionID != "" {
			out.Claim = &BoardClaim{SessionID: c.SessionID, At: c.At}
			ids[c.SessionID] = true
		} else if err != nil && !errors.Is(err, ErrNotFound) {
			return err
		}
		if it.DispatchedBy != "" {
			ids[it.DispatchedBy] = true
		}
		if out.Sessions, err = readBoardSessions(ctx, q, ids); err != nil {
			return err
		}
		if err := eachRow(ctx, q,
			`SELECT j.id, COALESCE(j.author, ''), COALESCE(j.via, '')
			   FROM judgment j JOIN judgment_link jl ON jl.judgment_id = j.id
			  WHERE COALESCE(jl.target_project, j.project) = ? AND jl.target_kind = 'item' AND jl.target_id = ?`,
			[]any{project, itemID}, "판단의 쓴 사람", func(r *rowSet) error {
				var id string
				var a JudgmentAuthor
				if err := r.Scan(&id, &a.Author, &a.Via); err != nil {
					return err
				}
				out.JudgmentAuthors[id] = a
				return nil
			}); err != nil {
			return err
		}
		if err := eachRow(ctx, q, `SELECT rev, COALESCE(author, '') FROM item_revision WHERE project = ? AND item_id = ?`,
			[]any{project, itemID}, "개정의 고친 사람", func(r *rowSet) error {
				var rev int
				var a string
				if err := r.Scan(&rev, &a); err != nil {
					return err
				}
				if a != "" {
					out.RevisionAuthors[rev] = a
				}
				return nil
			}); err != nil {
			return err
		}
		out.Accounts, err = readBoardAccounts(ctx, q)
		return err
	})
	if err != nil {
		return ItemPeople{}, err
	}
	return out, nil
}

// readItemRevs 는 프로젝트 항목마다의 개정 번호(itemRev 와 같은 술어를 프로젝트 전체로 묶음)다. OpenSnapshot 과 BoardSnapshot 이 같이 쓴다.
func readItemRevs(ctx context.Context, q Reader, project string) (map[string]int64, error) {
	revs := map[string]int64{}
	err := eachRow(ctx, q, `SELECT item_id, MAX(rev) FROM item_revision WHERE project = ? GROUP BY item_id`, []any{project},
		"개정 번호 묶음", func(r *rowSet) error {
			var id string
			var rev int64
			if err := r.Scan(&id, &rev); err != nil {
				return err
			}
			revs[id] = rev
			return nil
		})
	return revs, err
}

// boardSessionBatch 는 세션 칸 질의 하나에 싣는 id 수다(자리표 수 상한을 넉넉히 밑돈다).
const boardSessionBatch = 200

// readBoardSessions 는 세션 id 들의 기기 · 계정 · 마지막 신호다. 원장에 없는 세션은 Found 거짓인 빈 칸으로 둔다(지어 내지 않는다).
func readBoardSessions(ctx context.Context, q Reader, ids map[string]bool) (map[string]BoardSession, error) {
	out := make(map[string]BoardSession, len(ids))
	list := make([]string, 0, len(ids))
	for id := range ids {
		if id != "" {
			list = append(list, id)
			out[id] = BoardSession{SessionID: id}
		}
	}
	sort.Strings(list) // 질의 순서를 고정한다(같은 입력에 같은 질의)
	for len(list) > 0 {
		n := min(len(list), boardSessionBatch)
		batch := list[:n]
		list = list[n:]
		args := make([]any, len(batch))
		for i, id := range batch {
			args[i] = id
		}
		if err := eachRow(ctx, q,
			`SELECT s.id, s.machine_id, COALESCE(m.name, ''), COALESCE(m.hostname, ''), COALESCE(`+sessionAccountSQL+`, ''),
			        (SELECT MAX(g.at) FROM signal g WHERE g.session_id = s.id), s.state, COALESCE(s.label, '')
			   FROM session s LEFT JOIN machine m ON m.id = s.machine_id
			  WHERE s.id IN (`+strings.TrimSuffix(strings.Repeat("?, ", len(batch)), ", ")+`)`,
			args, "보드의 세션 칸", func(r *rowSet) error {
				var bs BoardSession
				var last sql.NullString
				if err := r.Scan(&bs.SessionID, &bs.MachineID, &bs.MachineName, &bs.Hostname, &bs.AccountID, &last, &bs.State, &bs.Label); err != nil {
					return err
				}
				t, err := parseNullTime(last)
				if err != nil {
					return err
				}
				bs.Found, bs.LastSignal, bs.Signals = true, t, map[model.SignalKind]time.Time{}
				out[bs.SessionID] = bs
				return nil
			}); err != nil {
			return nil, err
		}
		// 종류마다의 신호. q 가 읽기 Tx(칸반 스냅숏)면 위 MAX 와 같은 시점이고, 아니면(BoardSessions) 그사이 온 신호 하나만큼 어긋날 수
		// 있다 - LastSignal 은 정렬에만 쓰고 화면이 그리는 나이는 이 종류별 값이다.
		if err := eachRow(ctx, q,
			`SELECT session_id, kind, at FROM signal WHERE session_id IN (`+strings.TrimSuffix(strings.Repeat("?, ", len(batch)), ", ")+`)`,
			args, "보드의 세션 신호", func(r *rowSet) error {
				var id, kind, ts string
				if err := r.Scan(&id, &kind, &ts); err != nil {
					return err
				}
				t, err := parseTime(ts)
				if err != nil {
					return err
				}
				if bs, ok := out[id]; ok && bs.Signals != nil {
					bs.Signals[model.SignalKind(kind)] = t
				}
				return nil
			}); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// BoardSessions 는 세션 id 들의 기기 · 계정(sessionAccountSQL) · 마지막 신호다(readBoardSessions - 칸반 스냅숏과 같은 질의). 서버 보드의
// 진행 화면이 창 안 세션(선점 · 띄움이 없어 스냅숏에 안 든 것)의 사람 축을 채운다.
func (s *Store) BoardSessions(ctx context.Context, ids []string) (map[string]BoardSession, error) {
	set := make(map[string]bool, len(ids))
	for _, id := range ids {
		set[id] = true
	}
	return readBoardSessions(ctx, s.db, set)
}

// readBoardAccounts 는 계정 표 전부의 보드 칸이다(작은 표 - 서버 하나 = 팀 하나).
func readBoardAccounts(ctx context.Context, q Reader) (map[string]BoardAccount, error) {
	out := map[string]BoardAccount{}
	err := eachRow(ctx, q, `SELECT id, login, display_name, disabled_at IS NOT NULL FROM account`, nil, "보드의 계정 칸",
		func(r *rowSet) error {
			var a BoardAccount
			if err := r.Scan(&a.ID, &a.Login, &a.DisplayName, &a.Disabled); err != nil {
				return err
			}
			out[a.ID] = a
			return nil
		})
	return out, err
}

// BoardAccounts 는 계정 표 전부의 보드 칸이다(readBoardAccounts - 화면 머리의 보는 사람).
func (s *Store) BoardAccounts(ctx context.Context) (map[string]BoardAccount, error) {
	return readBoardAccounts(ctx, s.db)
}

// boardAfterBatch 는 선행 질의 하나에 싣는 항목 id 수다(자식 셈 · 부모 요약과 같은 묶음 - 자리표시 수 상한을 넉넉히 밑돈다). 시험이 묶음
// 경계를 재려고 줄인다.
var boardAfterBatch = 500

// readBoardAfter 는 카드 cards(같은 프로젝트 project)의 선행(model.Item.After 와 같은 꼴 · afterOf 와 같은 seq 순서)을 같은 읽기 트랜잭션에서
// 읽는다: 카드 id → 선행(선행 없는 카드는 키가 없다). 표의 선행 칸의 원래 좌표다(선행 축의 앞 저장점 - 못 읽으면 좌표도 「모름」이다). 질의는
// 이번 스냅숏에 실린 카드 id 만 묶어 읽는다(`project = ? AND item_id IN (…)` - item_after_by_item 색인, 묶음마다 하나) - 읽은 장 밖 닫힌 항목의
// 선행 이력까지 훑지 않는다. 다 읽은 뒤에만 낸다(묶음 하나가 실패하면 반쯤 찬 표를 내지 않는다 - 「선행 없음」으로 읽히지 않게).
func readBoardAfter(ctx context.Context, q Reader, project string, cards []model.Item) (map[string][]model.After, error) {
	out := map[string][]model.After{}
	ids := make([]string, 0, len(cards))
	for _, it := range cards {
		ids = append(ids, it.ID)
	}
	sort.Strings(ids) // 질의 순서를 고정한다(같은 입력에 같은 질의)
	for len(ids) > 0 {
		n := min(len(ids), boardAfterBatch)
		args := make([]any, 0, n+1)
		args = append(args, project)
		for _, id := range ids[:n] {
			args = append(args, id)
		}
		ids = ids[n:]
		if err := eachRow(ctx, q, `SELECT item_id, dep_item, dep_job, dep_sha, dep_project FROM item_after WHERE project = ? AND item_id IN (`+
			strings.TrimSuffix(strings.Repeat("?, ", n), ", ")+`) ORDER BY item_id, seq`, args, "보드의 선행 조건", func(r *rowSet) error {
			var id string
			var di, dj, ds, dp sql.NullString
			if err := r.Scan(&id, &di, &dj, &ds, &dp); err != nil {
				return err
			}
			out[id] = append(out[id], model.After{Item: str(di), Job: str(dj), SHA: str(ds), Project: str(dp)})
			return nil
		}); err != nil {
			return nil, err
		}
	}
	return out, nil
}
