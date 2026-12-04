package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/kweiza/flightdeck/internal/model"
)

// 서브 프로젝트 정의(project_subproject)와 그 개정 이력(project_subproject_revision) - 증분 024.
//
// ★ 현재값은 정의 표 하나에서만 읽는다(개정에서 다시 계산하지 않는다). 정의 행과 개정 행은 같은 쓰기 트랜잭션(전역 잠금)에서만
// 생긴다(Tx.ReviseSubproject) - 판정 · 순서는 service.ReviseSubprojects 의 몫이고 여기는 읽기 · 쓰기만 한다.
// ★ 읽기는 Reader 하나 위의 함수로 두고 Store(읽기 스냅숏) · Tx(잠금 아래 재읽기)가 같은 함수를 지난다 - 두 벌이면 화면과 판정이
// 갈린다(WorkspaceRoster 와 같은 까닭).

// SubprojectHistoryMax 는 이력 한 번에 읽는 개정 수의 상한이다(GET ?history). 그보다 많으면 HistoryMore 가 참이다.
const SubprojectHistoryMax = 200

// SubprojectSnapshot 은 서브 프로젝트 화면 한 장이다 - 한 읽기 트랜잭션(한 시점)에서 읽는다(Store.SubprojectSnapshot).
type SubprojectSnapshot struct {
	Project model.Project
	Rev     int64 // 개정 머리(없으면 0)
	Defs    []model.Subproject
	Root    string                  // 프로젝트가 속한 워크스페이스의 루트(없으면 빈 글 - WorkspaceRoster)
	Members []model.WorkspaceMember // 그 루트의 명부
	Cards   []BranchCard            // 갈래 집계 카드(열린 · 진행 중 - branchCards)
	// History 는 개정을 rev 내림차순으로 최근 것부터 HistoryLimit 개까지다(요청했을 때만). ack 의 BaseTop 은 baseTop 을 물었을
	// 때만 찬다(아니면 nil).
	History     []model.SubprojectRevision
	HistoryMore bool // 그보다 오래된 개정이 더 있다
	// Health 는 서브 프로젝트 낡음의 원장 재료다(정의가 있을 때만, 옮김 기준 포함 - 스냅숏의 마지막 질의들).
	Health *HealthRead
}

// SubprojectSnapshot 은 프로젝트 project 의 정의 · 개정 머리 · 명부 · 갈래 집계 카드 · (historyLimit > 0 이면) 최근 개정을 한 읽기
// 트랜잭션에서 읽는다.
// baseTop 이 거짓이면 개정의 base_top 칸을 SELECT 하지 않는다 - ack 하나가 이름 수천 개(쓰기 상한 1 MiB)일 수 있어, 안 물은 읽기가
// 그 바이트를 원장에서 끌어오지 않는다. 프로젝트가 없으면 NFProject 다. 쓰지 않는다.
//
// ★ 한 스냅숏이라 정의와 머리가 어긋나지 않는다 - 정의를 읽은 뒤 커밋된 쓰기는 머리에도 안 보인다(snapshotGap 시험).
// healthBy 는 건강 질의의 기한이다(readHealth - 0 이면 안 묶는다).
func (s *Store) SubprojectSnapshot(ctx context.Context, project string, historyLimit int, baseTop bool, healthBy time.Time) (SubprojectSnapshot, error) {
	var out SubprojectSnapshot
	err := s.readTx(ctx, func(tx *txConn) error {
		var err error
		if out.Project, err = getProject(ctx, tx, project); err != nil {
			return err
		}
		if out.Defs, err = subprojectDefs(ctx, tx, project); err != nil {
			return err
		}
		if s.snapshotGap != nil { // 시험의 끼움 자리(Store.snapshotGap) - 운영은 nil 이다
			s.snapshotGap()
		}
		if out.Rev, err = subprojectHead(ctx, tx, project); err != nil {
			return err
		}
		if out.Root, out.Members, err = workspaceRoster(ctx, tx, project); err != nil {
			return err
		}
		if out.Cards, err = branchCards(ctx, tx, project); err != nil {
			return err
		}
		if err := s.subprojectHistory(ctx, tx, project, historyLimit, baseTop, &out); err != nil {
			return err
		}
		if len(out.Defs) == 0 {
			return nil
		}
		h, err := s.readHealth(ctx, tx, project, &healthKnown{project: out.Project, rev: out.Rev}, true, healthBy) // 마지막 질의들이다(HealthRead)
		out.Health = &h
		return err
	})
	return out, err
}

// subprojectHistory 는 최근 개정을 historyLimit 개까지 out 에 싣는다(0 이하면 안 읽는다).
func (s *Store) subprojectHistory(ctx context.Context, tx *txConn, project string, historyLimit int, baseTop bool, out *SubprojectSnapshot) error {
	if historyLimit <= 0 {
		return nil
	}
	historyLimit = min(historyLimit, SubprojectHistoryMax)
	revs, err := subprojectRevisions(ctx, tx, baseTop, `r.project = ? ORDER BY r.rev DESC LIMIT ?`, project, historyLimit+1)
	if err != nil {
		return err
	}
	if len(revs) > historyLimit {
		revs, out.HistoryMore = revs[:historyLimit], true
	}
	out.History = revs
	return nil
}

// Subprojects 는 트랜잭션 안에서 읽는 프로젝트 project 의 정의(이름순)다.
func (t *Tx) Subprojects(project string) ([]model.Subproject, error) {
	return subprojectDefs(t.ctx, t.tx, project)
}

// SubprojectHead 는 트랜잭션 안에서 읽는 개정 머리(없으면 0)다.
func (t *Tx) SubprojectHead(project string) (int64, error) {
	return subprojectHead(t.ctx, t.tx, project)
}

// SubprojectRevision 은 트랜잭션 안에서 읽는 프로젝트 project 의 개정 rev 한 행이다(없으면 found 가 거짓). 되돌리기가 그 개정의 앞 값을
// 쓰기 잠금 안에서 원장 행으로 읽는다 - 화면이 보낸 앞 값을 믿지 않는다. PK (project, rev) 점 조회다. 기준 이름(base_top)은 안 싣는다.
func (t *Tx) SubprojectRevision(project string, rev int64) (model.SubprojectRevision, bool, error) {
	revs, err := subprojectRevisions(t.ctx, t.tx, false, `r.project = ? AND r.rev = ?`, project, rev)
	if err != nil || len(revs) == 0 {
		return model.SubprojectRevision{}, false, err
	}
	return revs[0], true, nil
}

// SubprojectRevisionByIdem 은 멱등 키 key(주체 범위 키의 sha256 hex)로 남은 개정과 그 프로젝트다. 없으면 found 가 거짓이다.
// 멱등 키 색인(project_subproject_revision_idem)을 탄다.
func (t *Tx) SubprojectRevisionByIdem(key string) (project string, rev model.SubprojectRevision, found bool, err error) {
	if key == "" {
		return "", model.SubprojectRevision{}, false, nil
	}
	if err := t.tx.QueryRowContext(t.ctx,
		`SELECT project FROM project_subproject_revision WHERE idem_key = ?`, key).Scan(&project); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", model.SubprojectRevision{}, false, nil
		}
		return "", model.SubprojectRevision{}, false, fmt.Errorf("서브 프로젝트 개정의 멱등 키 조회 실패: %w", err)
	}
	revs, err := subprojectRevisions(t.ctx, t.tx, true, `r.idem_key = ?`, key) // 재생은 처음 응답의 base.top 을 다시 낸다
	if err != nil || len(revs) != 1 {
		return "", model.SubprojectRevision{}, false, errors.Join(err, fmt.Errorf("멱등 키의 개정이 %d 건이다(1 이어야 한다)", len(revs)))
	}
	return project, revs[0], true, nil
}

// SubprojectIdemTaken 은 멱등 키 key(주체 범위 키의 sha256 hex)가 개정 원장에 남았는가다. 키 이름 공간을 공통 멱등 원장과 나눠
// 쓰므로 다른 라우트가 같은 키를 받으면 이것으로 충돌을 잰다(api 의 idemStore.begin). 쓰기 잠금 밖의 읽기다 - 부르는 쪽이 키를
// 이미 잡은 뒤라 그 사이 같은 키의 개정이 새로 생기지 않는다. 멱등 키 색인(project_subproject_revision_idem)을 탄다.
func (s *Store) SubprojectIdemTaken(ctx context.Context, key string) (bool, error) {
	if key == "" {
		return false, nil
	}
	var taken bool
	if err := s.db.QueryRowContext(ctx,
		`SELECT EXISTS (SELECT 1 FROM project_subproject_revision WHERE idem_key = ?)`, key).Scan(&taken); err != nil {
		return false, fmt.Errorf("서브 프로젝트 개정의 멱등 키 조회 실패: %w", err)
	}
	return taken, nil
}

// SubprojectAfter 는 개정 rev 직후의 이름 name 범위다(없으면 nil). 그 뒤로 그 이름을 고친 첫 개정의 앞 값이고, 그런 개정이 없으면
// 지금 정의다. 멱등 재생이 처음 응답의 「뒤」를 다시 내는 데 쓴다 - 개정 사슬 거꾸로 걷기(judge.SubprojectHistory)의 한 칸이다.
//
// 두 조회 모두 점 조회다: 다음 개정은 이름 색인(project_subproject_revision_by_name - (project, name, rev))의 한 칸, 지금 정의는 PK
// (project, name)다. 전역 쓰기 잠금 아래에서 부르므로 개정 수 · 정의 수에 비례하는 훑기를 두지 않는다.
func (t *Tx) SubprojectAfter(project string, rev int64, name string) ([]string, error) {
	var before sql.NullString
	err := t.tx.QueryRowContext(t.ctx, subprojectNextRevisionSQL, project, name, rev).Scan(&before)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		var now string
		err := t.tx.QueryRowContext(t.ctx, subprojectDefPathsSQL, project, name).Scan(&now)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		if err != nil {
			return nil, fmt.Errorf("서브 프로젝트 %q 의 지금 정의 조회 실패: %w", clip(name, 64), err)
		}
		return decodeOptionalPaths(sql.NullString{String: now, Valid: true}, "paths")
	case err != nil:
		return nil, fmt.Errorf("서브 프로젝트 %q 의 개정 %d 뒤 값 조회 실패: %w", clip(name, 64), rev, err)
	}
	return decodeOptionalPaths(before, "paths_before")
}

// subprojectNextRevisionSQL 은 개정 rev 뒤 이름 name 을 고친 첫 개정의 앞 값이다(SubprojectAfter). 시험이 이 글 그대로 계획을 잰다.
const subprojectNextRevisionSQL = `SELECT paths_before FROM project_subproject_revision
		WHERE project = ? AND name = ? AND rev > ? ORDER BY rev LIMIT 1`

// subprojectDefPathsSQL 은 이름 하나의 지금 범위다(PK 점 조회).
const subprojectDefPathsSQL = `SELECT paths FROM project_subproject WHERE project = ? AND name = ?`

// subprojectPinnedSQL 은 프로젝트 하나에서 이름 하나에 고정된 카드 수다(열림 · 닫힘). 고정 있는 행만 담는 부분 색인
// (item_by_subproject_pin)의 (project, subproject_pin) 범위 한 칸을 탄다 - 프로젝트의 항목 이력을 훑지 않는다. 시험이 이 글 그대로
// 계획을 잰다.
const subprojectPinnedSQL = `SELECT count(*) FILTER (WHERE state IN (?, ?)), count(*) FILTER (WHERE state NOT IN (?, ?))
		FROM item WHERE project = ? AND subproject_pin = ?`

// SubprojectPinned 는 프로젝트 project 에서 이름 name 에 고정된 카드 수다(열림 = open · claimed, 닫힘 = done · dropped). 같은
// 트랜잭션의 한 시점이다.
func (t *Tx) SubprojectPinned(project, name string) (model.SubprojectPinned, error) {
	return subprojectPinned(t.ctx, t.tx, project, name)
}

func subprojectPinned(ctx context.Context, q Reader, project, name string) (model.SubprojectPinned, error) {
	var p model.SubprojectPinned
	if err := q.QueryRowContext(ctx, subprojectPinnedSQL, model.ItemOpen, model.ItemClaimed, model.ItemOpen, model.ItemClaimed,
		project, name).Scan(&p.Open, &p.Closed); err != nil {
		return p, fmt.Errorf("서브 프로젝트 %q 의 고정 수 조회 실패(project=%q): %w", clip(name, 64), clip(project, 64), err)
	}
	return p, nil
}

// ReviseSubproject 는 개정 r 하나를 쓴다: set 이면 정의를 after 로 맞추고(바뀐 것이 없으면 정의는 그대로), rm 이면 그 이름의 고정
// 수를 세고(r.Pinned) 정의를 지우고, ack 는 정의를 안 건드린다. 그리고 개정 행을 넣는다. 판정(이름 · 범위 충돌 · expected_rev)은
// 부르는 쪽이 같은 트랜잭션에서 끝낸 뒤다 - 여기는 그 결과를 쓰기만 한다. 쓴 개정(rm 이면 센 고정 수가 든다)을 돌려준다 - 응답은
// 그것으로 만든다.
//
// live 는 rm 일 때 지우는 정의가 지금 명부 아래 **살아 있는가**(가려지지 않음 - 부르는 쪽이 같은 트랜잭션의 정의 · 명부로 판정한
// 값)다. 가려진 정의에 고정된 카드는 이미 자동으로 읽히므로 이 rm 이 푸는 고정이 없다 - 세지 않는다(0). 센 수가 열림 · 닫힘 모두
// 0 이면 셈을 남기지 않는다(r.Pinned = nil, 칸 둘 NULL) - 실제로 고정을 푼 rm 만 개정 행에 셈을 남기고, 그래야 고정 없는 원장의
// 25→24 내림이 rm 이력 때문에 막히지 않는다.
//
// ★ 개정 PK (project, rev) 충돌은 전역 잠금 아래에서 날 수 없다(머리를 같은 트랜잭션에서 읽었다). 나면 불변식이 깨진 것이라
// 중복(409)으로 접지 않는다 - 원인 그대로 500 이다(conflictOf 를 안 부른다).
// ★ rm 의 고정 수는 **정의를 지우기 직전, 같은 트랜잭션에서** 센다(subprojectPinned). 뒤에 GET 으로 세면 그 사이 다른 고정 · 해제가
// 섞이고, 같은 멱등 키의 재생은 개정 행에 남은 이 수를 그대로 낸다(없으면 0 이다). 부르는 쪽이 r.Pinned 에 넣은 값은 버린다 - 세는
// 자리가 여기 하나다(set · ack 는 늘 nil).
func (t *Tx) ReviseSubproject(project string, r model.SubprojectRevision, after []string, live bool) (model.SubprojectRevision, error) {
	stamp := fmtTime(r.At)
	r.Pinned = nil
	switch r.Op {
	case model.SubprojectSet:
		if !equalPaths(r.Before, after) {
			paths, err := json.Marshal(after)
			if err != nil {
				return r, fmt.Errorf("서브 프로젝트 범위 직렬화 실패: %w", err)
			}
			if _, err := t.tx.ExecContext(t.ctx, `
				INSERT INTO project_subproject(project, name, paths, created_at, updated_at)
				VALUES (?, ?, ?, ?, ?)
				ON CONFLICT(project, name) DO UPDATE SET
				  paths      = excluded.paths,
				  updated_at = excluded.updated_at`,
				project, r.Name, string(paths), stamp, stamp); err != nil {
				return r, fmt.Errorf("서브 프로젝트 %q 정의 쓰기 실패: %w", clip(r.Name, 64), err)
			}
		}
	case model.SubprojectRm:
		if live {
			pinned, err := t.SubprojectPinned(project, r.Name)
			if err != nil {
				return r, err
			}
			if pinned.Open+pinned.Closed > 0 {
				r.Pinned = &pinned
			}
		}
		res, err := t.tx.ExecContext(t.ctx,
			`DELETE FROM project_subproject WHERE project = ? AND name = ?`, project, r.Name)
		if err != nil {
			return r, fmt.Errorf("서브 프로젝트 %q 정의 지우기 실패: %w", clip(r.Name, 64), err)
		}
		if n, err := res.RowsAffected(); err != nil || n != 1 {
			return r, errors.Join(err, fmt.Errorf("서브 프로젝트 %q 정의 지우기가 %d 행에 닿았다(1 이어야 한다 - 같은 트랜잭션에서 있는 것을 봤다)",
				clip(r.Name, 64), n))
		}
	case model.SubprojectAck:
	default:
		return r, fmt.Errorf("서브 프로젝트 개정 종류 %q 를 모른다", clip(r.Op, 16))
	}
	before, err := encodeOptionalPaths(r.Before)
	if err != nil {
		return r, err
	}
	top, err := encodeOptionalPaths(r.BaseTop)
	if err != nil {
		return r, err
	}
	var pinnedOpen, pinnedClosed any
	if r.Pinned != nil {
		pinnedOpen, pinnedClosed = r.Pinned.Open, r.Pinned.Closed
	}
	if _, err := t.tx.ExecContext(t.ctx, `
		INSERT INTO project_subproject_revision(project, rev, at, op, name, paths_before, reason, author, machine, session_id, via,
		  base_sha, base_top, idem_key, idem_fp, pinned_open, pinned_closed)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		project, r.Rev, stamp, r.Op, nullStr(r.Name), before, r.Reason, r.Author, nullStr(r.Machine), nullStr(r.SessionID), r.Via,
		nullStr(r.BaseSHA), top, nullStr(r.IdemKey), nullStr(r.IdemFP), pinnedOpen, pinnedClosed); err != nil {
		return r, fmt.Errorf("서브 프로젝트 개정 %d 넣기 실패(불변식 - 머리를 같은 트랜잭션에서 읽었다): %w", r.Rev, err)
	}
	return r, nil
}

func subprojectDefs(ctx context.Context, q Reader, project string) ([]model.Subproject, error) {
	out := []model.Subproject{}
	err := eachRow(ctx, q, `SELECT name, paths, created_at, updated_at FROM project_subproject WHERE project = ? ORDER BY name`,
		[]any{project}, "서브 프로젝트 정의", func(r *rowSet) error {
			var d model.Subproject
			var paths, created, updated string
			if err := r.Scan(&d.Name, &paths, &created, &updated); err != nil {
				return err
			}
			if err := json.Unmarshal([]byte(paths), &d.Paths); err != nil {
				return fmt.Errorf("서브 프로젝트 %q 범위 해석 실패: %w", clip(d.Name, 64), err)
			}
			var err error
			if d.CreatedAt, err = parseTime(created); err != nil {
				return err
			}
			if d.UpdatedAt, err = parseTime(updated); err != nil {
				return err
			}
			out = append(out, d)
			return nil
		})
	return out, err
}

func subprojectHead(ctx context.Context, q Reader, project string) (int64, error) {
	var rev int64
	if err := q.QueryRowContext(ctx,
		`SELECT COALESCE(MAX(rev), 0) FROM project_subproject_revision WHERE project = ?`, project).Scan(&rev); err != nil {
		return 0, fmt.Errorf("서브 프로젝트 개정 머리 조회 실패(project=%q): %w", clip(project, 64), err)
	}
	return rev, nil
}

// subprojectRevisions 는 개정 행을 where(별칭 r) 조건으로 읽는다. 작성자 login 은 account 에서 붙인다(없으면 빈 글). baseTop 이
// 거짓이면 base_top 칸 대신 NULL 을 SELECT 한다(BaseTop 은 nil).
func subprojectRevisions(ctx context.Context, q Reader, baseTop bool, where string, args ...any) ([]model.SubprojectRevision, error) {
	topCol := "NULL"
	if baseTop {
		topCol = "r.base_top"
	}
	var out []model.SubprojectRevision
	err := eachRow(ctx, q, `
		SELECT r.rev, r.at, r.op, COALESCE(r.name, ''), r.paths_before, r.reason, r.author, COALESCE(a.login, ''),
		  COALESCE(r.machine, ''), COALESCE(r.session_id, ''), r.via, COALESCE(r.base_sha, ''), `+topCol+`,
		  COALESCE(r.idem_key, ''), COALESCE(r.idem_fp, ''), r.pinned_open, r.pinned_closed
		FROM project_subproject_revision r LEFT JOIN account a ON a.id = r.author
		WHERE `+where, args, "서브 프로젝트 개정", func(rs *rowSet) error {
		var r model.SubprojectRevision
		var at string
		var before, top sql.NullString
		var pinnedOpen, pinnedClosed sql.NullInt64
		if err := rs.Scan(&r.Rev, &at, &r.Op, &r.Name, &before, &r.Reason, &r.Author, &r.AuthorLogin, &r.Machine, &r.SessionID,
			&r.Via, &r.BaseSHA, &top, &r.IdemKey, &r.IdemFP, &pinnedOpen, &pinnedClosed); err != nil {
			return err
		}
		if pinnedOpen.Valid != pinnedClosed.Valid {
			return fmt.Errorf("서브 프로젝트 개정 %d 의 고정 수가 반쪽이다(열림 %v · 닫힘 %v) - 둘은 함께 찬다", r.Rev, pinnedOpen.Valid,
				pinnedClosed.Valid)
		}
		if pinnedOpen.Valid {
			r.Pinned = &model.SubprojectPinned{Open: pinnedOpen.Int64, Closed: pinnedClosed.Int64}
		}
		var err error
		if r.At, err = parseTime(at); err != nil {
			return err
		}
		if r.Before, err = decodeOptionalPaths(before, "paths_before"); err != nil {
			return err
		}
		if r.BaseTop, err = decodeOptionalPaths(top, "base_top"); err != nil {
			return err
		}
		out = append(out, r)
		return nil
	})
	return out, err
}

// encodeOptionalPaths 는 nil 이면 NULL, 아니면 JSON 배열이다(개정의 paths_before · base_top).
func encodeOptionalPaths(p []string) (any, error) {
	if p == nil {
		return nil, nil
	}
	b, err := json.Marshal(p)
	if err != nil {
		return nil, fmt.Errorf("경로 목록 직렬화 실패: %w", err)
	}
	return string(b), nil
}

// decodeOptionalPaths 는 encodeOptionalPaths 의 거꾸로다 - NULL 이면 nil, 아니면 비지 않은 슬라이스(빈 배열도 빈 슬라이스로).
func decodeOptionalPaths(v sql.NullString, col string) ([]string, error) {
	if !v.Valid {
		return nil, nil
	}
	out := []string{}
	if err := json.Unmarshal([]byte(v.String), &out); err != nil {
		return nil, fmt.Errorf("서브 프로젝트 개정 %s 해석 실패: %w", col, err)
	}
	return out, nil
}

// equalPaths 는 두 범위가 같은가다(nil 과 빈 슬라이스는 다르다 - nil 은 「없다」).
func equalPaths(a, b []string) bool { return (a == nil) == (b == nil) && slices.Equal(a, b) }
