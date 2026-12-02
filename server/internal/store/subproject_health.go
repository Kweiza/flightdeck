package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/kweiza/flightdeck/internal/model"
)

// 서브 프로젝트 낡음(건강)의 원장 재료 - 정의와 같은 읽기 스냅숏(T0)에서 읽는 프로젝트 경로 · 기본 브랜치, 살아 있는 선점의 워크트리,
// 정의마다 마지막 set 의 기준 커밋(옮김 제안), 마지막 ack 기준. 판정은 judge.SubprojectDrift, 순서는 service.subprojectHealth 다.
//
// ★ 건강 전용 질의는 스냅숏의 **마지막**이다(BranchRead 와 같은 까닭): PG 에서 트랜잭션 안 질의가 실패하면 그 뒤 질의가 모두 실패한다.
//   필수 자료 · 요청한 이력을 다 읽은 뒤 이것을 읽어야 그 실패가 건강 축(HealthRead.Err)에 갇힌다. 그 안에서도 단계 순서(프로젝트 →
//   선점 → 옮김 기준 → ack 기준)대로 읽고 처음 실패한 단계를 남긴다 - 기준만 못 읽으면 범위 · 가려짐은 남는다.
// ★ 정의가 없으면 부르지 않는다(평시 추가 질의 0).
// ★ 건강 질의는 부르는 쪽 예산(by - 보드 · GET 이 스냅숏 **앞**에서 잰 기한)의 남은 몫으로 묶는다: 건강 전용 문장 **각각** 앞에서
//   스냅숏 트랜잭션에 SET LOCAL statement_timeout · lock_timeout 을 **그때** 남은 몫으로 다시 걸고 묻는다(healthBudget). statement_timeout
//   은 문장마다 새로 재는 상한이라 한 번만 걸면 합계 예산이 아니다 - 문장 둘이 각각 상한 안에서 끝나도 합이 넘는다. 남은 몫은 SET 마다
//   보내기 직전에, 그리고 SET 들을 보낸 뒤 문장 직전에 다시 잰다(SET 응답을 기다리는 동안에도 기한이 지난다). 남은 몫이 없으면 그
//   문장을 안 부르고 timeout 이다. 넘기면(잠금 대기 포함) 그 단계의 실패로 건강 축에만 갇히고 앞 축(정의 · 이력 · 갈래 · 열린 항목)은
//   산다 - ctx 기한으로 끊지 않는다(드라이버가 연결을 닫아 스냅숏 전체가 실패한다).

// 건강 읽기의 단계다(HealthRead.Stage - 처음 실패한 단계).
const (
	HealthStageProject = "project"
	HealthStageHeads   = "heads"
	HealthStageMoves   = "moves"
	HealthStageBase    = "base"
)

// HealthHead 는 살아 있는 선점을 쥔 세션 하나와 그 워크트리다(서버 저장소의 워크트리 목록과 맞대 HEAD 를 찾는다).
type HealthHead struct {
	Session  string
	Worktree string
}

// HealthRead 는 건강 재료다. Stage 가 비었으면 다 읽었다. 아니면 그 단계부터 못 읽었고(Err), 앞 단계 칸은 그대로 쓴다.
type HealthRead struct {
	Project model.Project // T0 의 경로 · 기본 브랜치
	Rev     int64         // T0 의 정의 개정 머리(칠 명령의 --rev)
	Heads   []HealthHead  // 워크트리 · 세션 순
	// LastSet 은 정의 이름 → 그 이름의 마지막 개정(set)의 기준 커밋이다(물었을 때만, 기준을 못 읽고 쓴 set 은 빈 글).
	LastSet   map[string]string
	BaseKnown bool // 마지막 ack 가 있다
	BaseRev   int64
	BaseTop   []string
	Stage     string
	Err       error
}

// 건강 질의다. 기준(ack)은 이름 없는 개정(CHECK ack_unnamed)이라 이름 색인 (project, name, rev) 의 name IS NULL 범위를 뒤에서 한
// 칸 읽는다 - ack 없는 긴 이력에서도 비용이 고정이다(EXPLAIN 시험). ORDER BY 의 name DESC 는 뜻이 없는 상수 열이지만 계획을
// 그 색인의 역방향 훑기로 묶는다: rev 만으로 정렬하면 PK (project, rev) 역방향 훑기 + name 사후 거르기가 같은 순서를 내어, 작은 표의
// 일반 계획이 그쪽을 골라 ack 없는 이력을 다 읽는다. 마지막 set 은 정의마다 같은 색인의 한 칸(LATERAL)이다.
const (
	healthHeadsSQL = `SELECT DISTINCT s.worktree, s.id FROM claim c JOIN session s ON s.id = c.session_id
		WHERE c.project = ? AND c.released_at IS NULL ORDER BY s.worktree, s.id`
	healthLastSetSQL = `SELECT d.name, r.op, r.base_sha FROM project_subproject d CROSS JOIN LATERAL (
		SELECT op, base_sha FROM project_subproject_revision x WHERE x.project = d.project AND x.name = d.name
		ORDER BY x.rev DESC LIMIT 1) r WHERE d.project = ?`
	healthBaseSQL = `SELECT rev, base_top FROM project_subproject_revision WHERE project = ? AND name IS NULL
		ORDER BY name DESC, rev DESC LIMIT 1`
)

// readHealth 는 건강 재료를 스냅숏 q 에서 읽는다. known 이 nil 이면 프로젝트 행 · 개정 머리도 읽는다(보드 - 밖에서 읽은 프로젝트를
// T0 로 쓰지 않는다), 있으면 같은 스냅숏이 이미 읽은 그 값이다. moves 면 마지막 set 기준도 읽는다. 오류는 반환하지 않고 Stage · Err 에 싣는다 - ctx 가 끝났으면 그것은 스냅숏 전체의
// 오류라 그대로 낸다.
// healthKnown 은 같은 스냅숏이 이미 읽은 프로젝트 행과 개정 머리다.
type healthKnown struct {
	project model.Project
	rev     int64
}

func (s *Store) readHealth(ctx context.Context, q dbtx, project string, known *healthKnown, moves bool, by time.Time) (HealthRead, error) {
	var h HealthRead
	// armed 는 건강 전용 문장 하나다: 그 앞에서 남은 몫을 다시 건다.
	armed := func(stage string, run func() error) error {
		if err := s.healthBudget(ctx, q, by); err != nil {
			return err
		}
		if s.healthSlow != nil {
			if d := s.healthSlow(stage); d > 0 {
				// 시험의 끼움 자리 - 이 문장이 d 만큼 걸린 것처럼 같은 상한 아래에서 기다린다(운영은 nil).
				if _, err := q.ExecContext(ctx, fmt.Sprintf(`SELECT pg_sleep(%.3f)`, d.Seconds())); err != nil {
					return err
				}
			}
		}
		return run()
	}
	steps := []struct {
		stage string
		run   func() error
	}{
		{HealthStageProject, func() (err error) {
			if known != nil {
				// 문장이 없다 - 그래도 남은 몫부터 잰다(지난 기한이면 뒤 단계를 하나도 안 묻는다).
				if err := s.healthBudget(ctx, q, by); err != nil {
					return err
				}
				h.Project, h.Rev = known.project, known.rev
				return nil
			}
			if err := armed(HealthStageProject, func() (err error) { h.Project, err = getProject(ctx, q, project); return err }); err != nil {
				return err
			}
			return armed("", func() (err error) { h.Rev, err = subprojectHead(ctx, q, project); return err })
		}},
		{HealthStageHeads, func() error {
			return armed(HealthStageHeads, func() error {
				return eachRow(ctx, q, healthHeadsSQL, []any{project}, "선점 워크트리", func(r *rowSet) error {
					var hd HealthHead
					if err := r.Scan(&hd.Worktree, &hd.Session); err != nil {
						return err
					}
					h.Heads = append(h.Heads, hd)
					return nil
				})
			})
		}},
		{HealthStageMoves, func() error {
			if !moves {
				return nil
			}
			h.LastSet = map[string]string{}
			return armed(HealthStageMoves, func() error {
				return eachRow(ctx, q, healthLastSetSQL, []any{project}, "마지막 set 기준", func(r *rowSet) error {
					var name, op string
					var sha sql.NullString
					if err := r.Scan(&name, &op, &sha); err != nil {
						return err
					}
					if op == model.SubprojectSet { // 살아 있는 정의의 마지막 개정은 set 이다 - 손 원장이면 제안 재료를 안 싣는다
						h.LastSet[name] = str(sha)
					}
					return nil
				})
			})
		}},
		{HealthStageBase, func() error {
			var top sql.NullString
			err := armed(HealthStageBase, func() error { return q.QueryRowContext(ctx, healthBaseSQL, project).Scan(&h.BaseRev, &top) })
			switch {
			case errors.Is(err, sql.ErrNoRows):
				return nil
			case err != nil:
				return err
			}
			if err := json.Unmarshal([]byte(top.String), &h.BaseTop); err != nil || h.BaseTop == nil {
				return fmt.Errorf("ack 기준(개정 %d)의 base_top 해석 실패: %v", h.BaseRev, err)
			}
			h.BaseKnown = true
			return nil
		}},
	}
	for _, st := range steps {
		err := st.run()
		if err == nil && s.healthFault != nil && s.healthFault(st.stage) {
			_, err = q.ExecContext(ctx, `SELECT 1/0`) // 시험의 끼움 자리 - 진짜 질의 실패로 트랜잭션을 버린다(운영은 nil)
		}
		if err != nil {
			if cerr := ctx.Err(); cerr != nil {
				return HealthRead{}, cerr
			}
			h.Stage, h.Err = st.stage, fmt.Errorf("서브 프로젝트 건강 재료(%s) 읽기 실패: %w", st.stage, err)
			if st.stage == HealthStageBase {
				h.BaseKnown, h.BaseRev, h.BaseTop = false, 0, nil
			}
			return h, nil
		}
	}
	return h, nil
}

// errHealthBudget 은 건강 문장 앞에서 남은 몫이 없어 그 문장을 안 불렀다는 뜻이다(시간 초과).
var errHealthBudget = fmt.Errorf("건강 질의 예산이 지났다: %w", context.DeadlineExceeded)

// healthBudget 은 이 트랜잭션의 **다음** 문장에 by 까지의 남은 몫을 statement_timeout · lock_timeout 으로 건다(by 가 0 이면 안 건다 - 꼬리는
// 부르는 쪽 ctx 기한이 묶는다). 문장마다 앞에서 다시 부른다(readHealth 의 armed). 지났으면 묻지 않고 errHealthBudget 이다.
//
// ★ 남은 몫은 SET 마다 보내기 직전에 재고, 두 SET 을 보낸 **뒤** 한 번 더 잰다 - SET 의 응답을 기다리는 동안에도 시간이 가므로, 앞에서
// 잰 몫으로 문장을 부르면 지난 기한에 문장이 선다. 그때 지났으면 문장을 안 부른다.
func (s *Store) healthBudget(ctx context.Context, q dbtx, by time.Time) error {
	if by.IsZero() {
		return nil
	}
	left := func(at string) (int64, error) {
		now := time.Now()
		if s.healthClock != nil {
			now = s.healthClock(at)
		}
		ms := by.Sub(now).Milliseconds()
		if ms < 1 {
			return 0, errHealthBudget
		}
		return ms, nil
	}
	for _, knob := range []string{"statement_timeout", "lock_timeout"} {
		ms, err := left(knob)
		if err != nil {
			return err
		}
		if _, err := q.ExecContext(ctx, fmt.Sprintf(`SET LOCAL %s = %d`, knob, ms)); err != nil {
			return err
		}
	}
	_, err := left(healthClockStatement)
	return err
}

// healthClockStatement 는 healthClock 의 자리 이름이다: 두 SET 을 보낸 뒤 문장을 부르기 직전.
const healthClockStatement = "statement"

// DriftRead 는 land 차례 · finish 꼬리(브랜치 몫 낡음)의 원장 재료다. 한 읽기 스냅숏(T0)에서 읽는다(Store.DriftSnapshot).
type DriftRead struct {
	Branch BranchSource
	// Session 은 꼬리를 물은 세션 행이다(그 세션의 프로젝트 · 워크트리로 HEAD 를 찾는다). 정의가 없으면 안 읽는다.
	Session model.Session
	// Health 는 건강 재료다(정의가 있을 때만 - 없으면 nil 이고 그 뒤 질의를 안 한다). 옮김 기준은 안 읽는다 - 꼬리는 기본 브랜치
	// 몫의 옮김 제안을 짓지 않는다.
	Health *HealthRead
}

// DriftSnapshot 은 프로젝트 project 의 정의 → 명부 → 세션 sessionID → 건강 재료(마지막 질의들)를 한 읽기 트랜잭션에서 읽는다. 정의를
// **먼저** 읽고 없으면 끝낸다 - 서브 프로젝트가 없는 프로젝트의 land · finish 는 정의 질의 하나 말고 더 묻지 않는다. 쓰지 않는다.
// sawDefs 는 정의가 있음을 안 순간 한 번 불린다(nil 이면 안 부른다) - 꼬리가 기한에 끊길 때 「모른다」를 말할 근거(정의 있음)를
// 스냅숏이 끝나기 전에 알게 한다.
func (s *Store) DriftSnapshot(ctx context.Context, project, sessionID string, sawDefs func()) (DriftRead, error) {
	var out DriftRead
	err := s.readTx(ctx, func(q *txConn) error {
		var err error
		if out.Branch.Defs, err = subprojectDefs(ctx, q, project); err != nil || len(out.Branch.Defs) == 0 {
			return err
		}
		if sawDefs != nil {
			sawDefs()
		}
		if out.Branch.Root, out.Branch.Members, err = workspaceRoster(ctx, q, project); err != nil {
			return err
		}
		if out.Session, err = getSession(ctx, q, sessionID); err != nil {
			return err
		}
		h, err := s.readHealth(ctx, q, project, nil, false, time.Time{}) // 마지막 질의들이다(HealthRead) - 예산은 꼬리 ctx 기한이다
		out.Health = &h
		return err
	})
	if err != nil {
		return DriftRead{}, err
	}
	return out, nil
}
