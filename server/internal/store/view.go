package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/kweiza/flightdeck/internal/model"
)

// 서버 보드의 저장된 보기(board_view)와 사람마다의 탭 자리 · 숨김(board_view_pref) - 증분 028.
//
// ★ 판정(누가 · 본 개정 번호 · 지우기 권한 · 상한 · 보이는 보기)은 service.ReviseView · SetViewPrefs 의 몫이고 여기는 읽기 · 쓰기만 한다.
//   쓰기는 같은 쓰기 트랜잭션(전역 잠금)에서 다시 읽은 행으로 판정한 뒤에만 부른다.
// ★ 읽기는 Reader 하나 위의 함수로 두고 Store(읽기 스냅숏) · Tx(잠금 아래 재읽기)가 같은 함수를 지난다 - 두 벌이면 화면과 판정이 갈린다.
// ★ 「볼 수 있는 보기」는 그 프로젝트의 공용 + account 의 개인이다(account 가 비면 공용만 - 계정 없는 주체). 남의 개인 보기는 읽지 않는다.

const boardViewCols = `id, project, COALESCE(owner, ''), name, kind, spec, rev, created_by, created_at, updated_by, updated_at`

func scanBoardView(r interface{ Scan(...any) error }) (model.BoardView, error) {
	var v model.BoardView
	var created, updated string
	if err := r.Scan(&v.ID, &v.Project, &v.Owner, &v.Name, &v.Kind, &v.Spec, &v.Rev, &v.CreatedBy, &created, &v.UpdatedBy, &updated); err != nil {
		return v, err
	}
	var err error
	if v.CreatedAt, err = parseTime(created); err != nil {
		return v, err
	}
	v.UpdatedAt, err = parseTime(updated)
	return v, err
}

// boardViews 는 프로젝트 project 에서 account 가 볼 수 있는 보기다(만든 때 · id 순).
func boardViews(ctx context.Context, q Reader, project, account string) ([]model.BoardView, error) {
	out := []model.BoardView{}
	err := eachRow(ctx, q, `SELECT `+boardViewCols+` FROM board_view WHERE project = ? AND (owner IS NULL OR owner = ?)
		ORDER BY created_at, id`, []any{project, account}, "보드 보기", func(r *rowSet) error {
		v, err := scanBoardView(r)
		if err != nil {
			return err
		}
		out = append(out, v)
		return nil
	})
	return out, err
}

// viewPrefs 는 account 의 프로젝트 project 보기 탭 자리 · 숨김이다(view_id 순). account 가 비면 없다.
func viewPrefs(ctx context.Context, q Reader, project, account string) ([]model.BoardViewPref, error) {
	out := []model.BoardViewPref{}
	if account == "" {
		return out, nil
	}
	err := eachRow(ctx, q, `SELECT p.view_id, p.position, p.hidden FROM board_view_pref p JOIN board_view v ON v.id = p.view_id
		WHERE p.account = ? AND v.project = ? ORDER BY p.view_id`, []any{account, project}, "보드 보기 탭 자리", func(r *rowSet) error {
		var p model.BoardViewPref
		if err := r.Scan(&p.ViewID, &p.Position, &p.Hidden); err != nil {
			return err
		}
		out = append(out, p)
		return nil
	})
	return out, err
}

// BoardViews 는 프로젝트 project 에서 account 가 볼 수 있는 보기와 그 사람의 탭 자리 · 숨김을 한 읽기 트랜잭션(한 시점)에서 낸다. 프로젝트가
// 원장에 없으면 같은 트랜잭션에서 ErrNotFound(NFProject)다 - 「보기 0 개」로 접지 않는다(쓰기 쪽 404 와 같은 뜻).
func (s *Store) BoardViews(ctx context.Context, project, account string) (views []model.BoardView, prefs []model.BoardViewPref, err error) {
	err = s.readTx(ctx, func(tx *txConn) error {
		if _, err = getProject(ctx, tx, project); err != nil {
			return err
		}
		if views, err = boardViews(ctx, tx, project, account); err != nil {
			return err
		}
		prefs, err = viewPrefs(ctx, tx, project, account)
		return err
	})
	return views, prefs, err
}

// BoardViews 는 Store.BoardViews 의 잠금 아래 재읽기다.
func (t *Tx) BoardViews(project, account string) ([]model.BoardView, error) {
	return boardViews(t.ctx, t.tx, project, account)
}

// ViewPrefs 는 Store.BoardViews 의 탭 자리 몫의 잠금 아래 재읽기다.
func (t *Tx) ViewPrefs(project, account string) ([]model.BoardViewPref, error) {
	return viewPrefs(t.ctx, t.tx, project, account)
}

// BoardView 는 보기 하나다(없으면 found 거짓). 프로젝트 · 주인은 부르는 쪽이 잰다(남의 개인 · 다른 프로젝트는 「없음」으로 낸다).
func (t *Tx) BoardView(id string) (v model.BoardView, found bool, err error) {
	v, err = scanBoardView(t.tx.QueryRowContext(t.ctx, `SELECT `+boardViewCols+` FROM board_view WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return model.BoardView{}, false, nil
	}
	if err != nil {
		return model.BoardView{}, false, fmt.Errorf("보드 보기 %q 조회 실패: %w", clip(id, 32), err)
	}
	return v, true, nil
}

// CountBoardViews 는 프로젝트 project 의 보기 수다 - owner 가 비면 공용, 아니면 그 계정의 개인(만들기 상한 셈).
func (t *Tx) CountBoardViews(project, owner string) (int, error) {
	q, args := `SELECT COUNT(*) FROM board_view WHERE project = ? AND owner IS NULL`, []any{project}
	if owner != "" {
		q, args = `SELECT COUNT(*) FROM board_view WHERE project = ? AND owner = ?`, []any{project, owner}
	}
	var n int
	if err := t.tx.QueryRowContext(t.ctx, q, args...).Scan(&n); err != nil {
		return 0, fmt.Errorf("보드 보기 수 조회 실패(project=%q): %w", clip(project, 64), err)
	}
	return n, nil
}

// InsertBoardView 는 보기 하나를 넣고 원장에 남은 꼴(시각은 저장 해상도 - atStamp)로 돌려준다 - 응답 · 멱등 기록이 다시 읽은 값과 같은 바이트다.
func (t *Tx) InsertBoardView(v model.BoardView) (model.BoardView, error) {
	v.CreatedAt, v.UpdatedAt = atStamp(v.CreatedAt), atStamp(v.UpdatedAt)
	if _, err := t.tx.ExecContext(t.ctx, `
		INSERT INTO board_view(id, project, owner, name, kind, spec, rev, created_by, created_at, updated_by, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		v.ID, v.Project, nullStr(v.Owner), v.Name, v.Kind, v.Spec, v.Rev, v.CreatedBy, fmtTime(v.CreatedAt), v.UpdatedBy,
		fmtTime(v.UpdatedAt)); err != nil {
		return model.BoardView{}, fmt.Errorf("보드 보기 %q 넣기 실패: %w", clip(v.ID, 32), err)
	}
	return v, nil
}

// UpdateBoardView 는 보기 v 의 이름 · 종류 · spec · 개정 · 고친 사람 · 때를 쓰고 원장에 남은 꼴(시각은 저장 해상도)로 돌려준다. 지금 개정이
// prevRev 인 행 하나에만 닿아야 한다 - 같은 트랜잭션에서 그 개정을 봤다(불변식).
func (t *Tx) UpdateBoardView(v model.BoardView, prevRev int64) (model.BoardView, error) {
	v.UpdatedAt = atStamp(v.UpdatedAt)
	res, err := t.tx.ExecContext(t.ctx, `
		UPDATE board_view SET name = ?, kind = ?, spec = ?, rev = ?, updated_by = ?, updated_at = ? WHERE id = ? AND rev = ?`,
		v.Name, v.Kind, v.Spec, v.Rev, v.UpdatedBy, fmtTime(v.UpdatedAt), v.ID, prevRev)
	if err := oneRow(res, err, "보드 보기 "+clip(v.ID, 32)+" 고치기"); err != nil {
		return model.BoardView{}, err
	}
	return v, nil
}

// DeleteBoardView 는 개정 rev 인 보기 하나를 지운다(탭 자리는 FK CASCADE 로 함께 간다). 행 하나에만 닿아야 한다.
func (t *Tx) DeleteBoardView(id string, rev int64) error {
	res, err := t.tx.ExecContext(t.ctx, `DELETE FROM board_view WHERE id = ? AND rev = ?`, id, rev)
	return oneRow(res, err, "보드 보기 "+clip(id, 32)+" 지우기")
}

// ReplaceViewPrefs 는 account 의 프로젝트 project 보기 탭 자리 · 숨김을 prefs 로 통째로 갈아 끼운다(그 프로젝트 보기의 행만 지운다).
func (t *Tx) ReplaceViewPrefs(project, account string, prefs []model.BoardViewPref) error {
	if _, err := t.tx.ExecContext(t.ctx, `DELETE FROM board_view_pref WHERE account = ? AND view_id IN (SELECT id FROM board_view WHERE project = ?)`,
		account, project); err != nil {
		return fmt.Errorf("보드 보기 탭 자리 지우기 실패: %w", err)
	}
	for _, p := range prefs {
		if _, err := t.tx.ExecContext(t.ctx, `INSERT INTO board_view_pref(account, view_id, position, hidden) VALUES (?, ?, ?, ?)`,
			account, p.ViewID, p.Position, p.Hidden); err != nil {
			return fmt.Errorf("보드 보기 탭 자리 %q 넣기 실패: %w", clip(p.ViewID, 32), err)
		}
	}
	return nil
}

// oneRow 는 쓰기 하나가 행 하나에만 닿았는가다(같은 트랜잭션에서 그 행을 봤다 - 아니면 불변식이 깨졌다).
func oneRow(res sql.Result, err error, what string) error {
	if err != nil {
		return fmt.Errorf("%s 실패: %w", what, err)
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return errors.Join(err, fmt.Errorf("%s 가 %d 행에 닿았다(1 이어야 한다 - 같은 트랜잭션에서 그 행을 봤다)", what, n))
	}
	return nil
}
