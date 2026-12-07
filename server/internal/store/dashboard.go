package store

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"time"
)

// 대시보드 읽기(스펙 「서버 보드」 4.14.3 의 3 · 4.14.4 - 숫자는 쌓지 않고 읽을 때 센다).
//
// ★ 랜딩 · 판단은 타임라인과 같은 본체(readTimelineAxes)로 읽는다 - 「날마다 랜딩 수」의 정본(ok 로 닫힌 줄 행)과 그 랜딩을 카드에 잡는
//   접기가 두 벌이 되지 않게. 대시보드가 더 읽는 것은 사람 차례 진입 기록 하나다(지표 V1 의 시작).

// AxisDashboardTurns 는 대시보드의 사람 차례 진입 축 이름이다(실패하면 그 축만 빈다 - Derived 실패 한 줄).
const AxisDashboardTurns = "dashboard_turns"

// DashboardTurnRows 는 창 안 사람 차례 진입 기록을 읽는 상한이다. 넘으면 그 축은 실패다(일부만 센 응답 시간을 「전부」인 척 내지 않는다).
// 시험이 경계를 재려고 줄인다.
var DashboardTurnRows = 20_000

// humanTurnWindowSQL 은 프로젝트의 사람 차례 진입 기록 중 기간 [start, end) 안의 것이다. kind 는 글자 그대로 적는다(부분 인덱스 · 일반
// 계획 규칙 - humanTurnEntrySQL 의 ★). 항목은 Go 가 payload 에서 읽는다.
//
// ★ 차례를 SQL 에 묻지 않는다(ORDER BY 없음). id 순서를 받으려면 (project, kind, id) 색인을 타야 하는데, 그 범위는 그 프로젝트의 진입 이력
// 전부라 창 안 행이 0 이어도 옛 행을 다 훑는다. 차례가 없으면 계획이 event_by_kind 의 (kind, at) 창 범위를 탄다(TestEventPlanStatementsHoldTheirPlan
// · TestHumanTurnWindowSkipsOldRows). LIMIT 은 상한 + 1 이라 넘으면 축 실패다 - 일부만 읽은 순서를 쓰지 않는다. 차례는 서비스가
// (시각, id)로 다시 센다(service.HumanTurnWaits).
const humanTurnWindowSQL = `SELECT id, at, payload FROM event
	WHERE project = ? AND kind = 'item.human_turn' AND at >= ? AND at < ?
	LIMIT ?`

// HumanTurnEntry 는 카드 하나가 사람 차례에 들어간 기록 하나다(EventItemHumanTurn - 꼬리표 쓰기와 같은 Tx).
type HumanTurnEntry struct {
	ID   int64
	At   time.Time
	Item string
}

// DashboardRead 는 대시보드 한 장의 원장 재료를 **한 읽기 트랜잭션**에서 읽은 것이다: 타임라인 재료(Landings · Judgments 와 그 축 실패 -
// Sessions 는 안 읽는다)와 거른 카드의 사람 차례 진입(Turns, 차례 없음 - 못 읽으면 TurnsErr).
type DashboardRead struct {
	TimelineRead
	Turns    []HumanTurnEntry
	TurnsErr error
}

// Dashboard 는 대시보드 한 장의 원장 재료를 읽는다(기간 [Start, End), 거른 카드 Items). 기간 끝은 원장 표기로 정확해야 한다(PeriodBoundError).
func (s *Store) Dashboard(ctx context.Context, in TimelineQuery) (DashboardRead, error) {
	if err := in.checkBounds(); err != nil {
		return DashboardRead{}, err
	}
	keep := in.keep()
	var out DashboardRead
	err := s.readTx(ctx, func(q *txConn) error {
		aside := &Tx{tx: q, ctx: ctx, s: s}
		var err error
		if out.TimelineRead, err = s.readTimelineAxes(aside, q, in, keep); err != nil {
			return err
		}
		terr, err := s.readAside(aside, AxisDashboardTurns, func() (rerr error) {
			out.Turns, rerr = readHumanTurnEntries(ctx, q, in.Project, keep, fmtTime(in.Start), fmtTime(in.End))
			return rerr
		})
		if err != nil {
			return err
		}
		if terr != nil {
			out.Turns, out.TurnsErr = nil, fmt.Errorf("사람 차례 진입 읽기 실패: %w", terr)
		}
		return nil
	})
	if err != nil {
		return DashboardRead{}, err
	}
	return out, nil
}

// AxisHumanTurns 는 칸반 카드의 사람 차례 시각 축(마지막 진입 · 그 뒤 마지막 사람 동작) 이름이다(BoardAxes.HumanTurns - 실패하면 그 축만
// 빈다).
const AxisHumanTurns = "turn_at"

// LastHumanTurn 은 카드 하나의 사람 차례 시각이다: Entry 는 마지막 사람 차례 진입(item.human_turn), Act 는 그 진입 뒤(진입이 없으면
// 처음부터)의 마지막 사람 동작(item.human_act - 고르기 · 했어 노트). 사람 차례 세대(humanTurnOf)와 같은 두 기록 · 같은 범위다. 기록이
// 없으면 영(zero) 시각이다.
type LastHumanTurn struct {
	Entry time.Time
	Act   time.Time
}

// lastHumanTurnsSQL 은 카드 id 묶음(첫 자리표시) 각각의 **마지막** 사람 차례 진입 시각과 그 뒤 마지막 사람 동작 시각이다. 카드마다
// event_human_turn_by_item(증분 023)의 (project, kind, 항목) 범위 끝 한 행씩 읽는다 - 사람 차례 세대(humanTurnEntrySQL ·
// humanTurnActSQL)와 같은 범위 · 같은 「진입 id 뒤」 규칙을 묶음 한 문장으로 돈다(카드마다 문장이 아니다). 창(humanTurnWindowSQL)으로 읽지
// 않는 까닭: 마지막 진입이 언제인지 몰라 창의 하한이 없고, 창 문장의 상한은 그 프로젝트 진입 전부를 세어 오래 산 프로젝트에서 축이 실패한다.
// 두 기록이 다 없는 카드(배포 전 카드 · 보드에서 맡긴 새 일)는 행이 없다. 한쪽 기록이 없으면 그 칸은 SQL NULL 이다(기록 부재) - 있는
// 행의 빈 시각과 가른다(recordTime).
const lastHumanTurnsSQL = `SELECT t.item, e.at, a.at FROM unnest(?::text[]) AS t(item)
	LEFT JOIN LATERAL (SELECT id, at FROM event
		WHERE project = ? AND kind = 'item.human_turn' AND (payload::json ->> 'item') = t.item
		ORDER BY id DESC LIMIT 1) e ON true
	LEFT JOIN LATERAL (SELECT at FROM event
		WHERE project = ? AND kind = 'item.human_act' AND (payload::json ->> 'item') = t.item AND id > COALESCE(e.id, 0)
		ORDER BY id DESC LIMIT 1) a ON true
	WHERE e.at IS NOT NULL OR a.at IS NOT NULL`

// readLastHumanTurns 는 프로젝트 project 의 카드 ids 마다 사람 차례 시각(LastHumanTurn)이다(두 기록이 다 없는 카드는 키가 없다). 묶음
// (boardLinkBatch - 마지막 판단과 같은 묶음)마다 문장 하나다.
func readLastHumanTurns(ctx context.Context, q Reader, project string, ids []string) (map[string]LastHumanTurn, error) {
	out := map[string]LastHumanTurn{}
	ids = slices.Sorted(slices.Values(ids)) // 질의 순서를 고정한다(같은 입력에 같은 질의)
	for len(ids) > 0 {
		n := min(len(ids), boardLinkBatch)
		args := []any{ids[:n:n], project, project}
		ids = ids[n:]
		if err := eachRow(ctx, q, lastHumanTurnsSQL, args, "카드의 마지막 사람 차례 진입 · 동작", func(r *rowSet) error {
			var item string
			var entry, act sql.NullString
			if err := r.Scan(&item, &entry, &act); err != nil {
				return err
			}
			var lt LastHumanTurn
			var err error
			if lt.Entry, err = recordTime(entry); err != nil {
				return fmt.Errorf("카드 %s 의 사람 차례 진입 시각: %w", clip(item, 64), err)
			}
			if lt.Act, err = recordTime(act); err != nil {
				return fmt.Errorf("카드 %s 의 사람 동작 시각: %w", clip(item, 64), err)
			}
			out[item] = lt
			return nil
		}); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// recordTime 은 LEFT JOIN 한 기록 칸의 시각이다: SQL NULL 은 기록 부재(영 시각), 있는 기록의 빈 시각은 오류다(부재로 접지 않는다 -
// 그 카드의 순서를 지어 내지 않고 축을 실패시킨다). 순수 함수다.
func recordTime(ns sql.NullString) (time.Time, error) {
	if !ns.Valid {
		return time.Time{}, nil
	}
	if ns.String == "" {
		return time.Time{}, fmt.Errorf("기록이 있는데 시각이 비었다")
	}
	return parseTime(ns.String)
}

// readHumanTurnEntries 는 프로젝트 project 의 기간 [start, end) 안 사람 차례 진입 중 거른 카드(keep)의 것이다(차례 없음). 행이
// DashboardTurnRows 를 넘거나 payload 의 항목을 못 읽으면 오류다 - 어느 카드의 진입인지 모르는 행을 빼고 세면 「없음」으로 접는 것이다.
func readHumanTurnEntries(ctx context.Context, q Reader, project string, keep map[string]bool, start, end string) ([]HumanTurnEntry, error) {
	var out []HumanTurnEntry
	rows := 0
	err := eachRow(ctx, q, humanTurnWindowSQL, []any{project, start, end, DashboardTurnRows + 1}, "사람 차례 진입", func(r *rowSet) error {
		if rows++; rows > DashboardTurnRows {
			return fmt.Errorf("기간 안 사람 차례 진입이 상한(%d)을 넘었다 - 기간을 좁혀라", DashboardTurnRows)
		}
		var id int64
		var at, payload string
		if err := r.Scan(&id, &at, &payload); err != nil {
			return err
		}
		item, ok, err := payloadTopString(payload, "item")
		if err != nil || !ok || item == "" {
			return fmt.Errorf("사람 차례 진입 기록 %d 의 항목을 못 읽었다", id)
		}
		if !keep[item] {
			return nil
		}
		t, err := parseTime(at)
		if err != nil {
			return fmt.Errorf("사람 차례 진입 기록 %d 의 시각: %w", id, err)
		}
		out = append(out, HumanTurnEntry{ID: id, At: t, Item: item})
		return nil
	})
	return out, err
}
