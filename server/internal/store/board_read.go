package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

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
func (s *Store) BoardSnapshot(ctx context.Context, project string, doneLimit int) (BoardSnapshot, error) {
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
		out.Accounts, err = readBoardAccounts(ctx, q)
		return err
	})
	if err != nil {
		return BoardSnapshot{}, err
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
