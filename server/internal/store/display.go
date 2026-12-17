package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
)

// 작업자 run 표시 원장이다(증분 049 의 worker_run).
//
// ★ 표시는 업무와 자원을 하나도 나눠 쓰지 않는다. 그래서 업무 Store 의 메서드로 붙이지 않고 따로 연 원장(Display)에만 붙인다:
//   - 연결 풀: OpenDisplay 가 같은 원장에 **다른 *sql.DB** 를 연다(displayPoolMax). 표시의 인증 조회 · 쓰기 · 읽기가 모두 이 풀이라 표시가
//     몰려도 업무 풀(pgPoolMax)의 자리를 쥐지 않는다. 문장마다 상한(displayStmtTimeout)을 걸어 표시 연결이 오래 붙들리지 않는다.
//   - 번호 공간: run 행 번호는 worker_run 의 IDENTITY 다. event 표 · 대화 순번 행 어디에도 쓰지 않으므로 업무 번호(event.id · 사람 차례)를
//     소비하지 않는다.
//   - 잠금: 전역 쓰기 잠금 · 관측 잠금을 안 잡는다(트랜잭션을 열지 않는 단문이다). 업무 표는 item 존재를 읽기만 하고 행 잠금을 걸지 않는다.
//     worker_run 에 FK 가 없어 업무 쓰기(카드 이동 · 지우기)가 run 행을 기다릴 길도 없다.
// ★ 업무 코드는 Display 를 받지 않는다 - api 의 표시 사슬(display.go)만 받는다.

// 표시 원장의 상한이다.
const (
	// displayPoolMax 는 표시 원장의 동시 연결 상한이다. 업무 풀과 따로라 이 수가 차도 업무는 모른다.
	displayPoolMax = 2
	// displayLockTimeout · displayStmtTimeout 은 표시 연결의 잠금 대기 · 문장 상한이다 - 넘으면 그 표시 요청만 실패한다.
	displayLockTimeout = time.Second
	displayStmtTimeout = 2 * time.Second
	// RunKeep 은 run 행을 두는 기간이다(시작 시각 기준). 지난 행은 시작 보고 때 runPruneBatch 개씩 지운다.
	RunKeep       = 14 * 24 * time.Hour
	runPruneBatch = 64
	// RunCardMax 는 시작 보고 하나가 싣는 카드 수의 상한이다.
	RunCardMax = 16
	// runReadMax 는 프로젝트 하나의 run 읽기 행 상한이다(최근 시작 순).
	runReadMax = 500
)

// runIDShape 는 run 의 호출 id(tool_use_id) · 작업자 id 의 꼴이다(049 의 CHECK 와 같다).
var runIDShape = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)

// RunIDValid 는 호출 id · 작업자 id 의 꼴인가다. 순수 함수다.
func RunIDValid(s string) bool { return runIDShape.MatchString(s) }

// Display 는 작업자 run 표시 원장이다. 업무 Store 와 다른 연결 풀이다(파일 머리의 ★).
type Display struct{ s *Store }

// OpenDisplay 는 표시 원장을 연다 - 업무 원장과 같은 자리(path)에 따로 붙는다. 판이 이 바이너리와 다르면 열지 않는다(worker_run 이 없거나
// 다른 꼴일 수 있다). 부르는 쪽(fd serve)은 실패해도 업무를 그대로 띄우고 표시만 끈다.
func OpenDisplay(path string, log *slog.Logger) (*Display, error) {
	if log == nil {
		log = slog.Default()
	}
	t := ParseTarget(path)
	if !t.Postgres() {
		return nil, SQLiteLedgerRefusal(path)
	}
	s, err := openPGWith(t, log, pgLimits{lock: displayLockTimeout, idleInTx: idleInTxTimeout, stmt: displayStmtTimeout, pool: displayPoolMax})
	if err != nil {
		return nil, err
	}
	plan, err := planOpen(context.Background(), s.db)
	if err == nil && plan.Action != MigrateNone {
		err = openRefusal(plan)
	}
	if err != nil {
		s.Close()
		return nil, fmt.Errorf("표시 원장을 열지 않는다: %w", err)
	}
	return &Display{s: s}, nil
}

// Close 는 표시 원장의 연결 풀을 닫는다.
func (d *Display) Close() error { return d.s.Close() }

// 표시 인증은 표시 풀로 묻는다(auth.Directory) - 업무 인증과 같은 질의 · 같은 판정이고 연결만 다르다.
var _ auth.Directory = (*Display)(nil)

// DeviceCredential 은 Store.DeviceCredential 을 표시 풀로 묻는다.
func (d *Display) DeviceCredential(ctx context.Context, tokenHash string) (auth.DeviceFact, error) {
	return d.s.DeviceCredential(ctx, tokenHash)
}

// WebSessionCredential 은 Store.WebSessionCredential 을 표시 풀로 묻는다.
func (d *Display) WebSessionCredential(ctx context.Context, idHash string) (auth.SessionFact, error) {
	return d.s.WebSessionCredential(ctx, idHash)
}

// AdminCount 는 Store.AdminCount 를 표시 풀로 묻는다.
func (d *Display) AdminCount(ctx context.Context) (int, error) { return d.s.AdminCount(ctx) }

// RunStart 는 시작 보고 하나다. Machine · Account 는 표시 인증이 잰 기기 토큰 주체에서만 온다(요청 본문이 정하지 않는다).
type RunStart struct {
	Machine, Account string
	ToolUse, CC      string
	Project          string
	Items            []string
	Now              time.Time
}

// 시작 보고의 카드별 결과다.
const (
	RunStarted   = "started"   // 새로 적었다
	RunDuplicate = "duplicate" // 같은 (기계, 호출, 카드)가 이미 있다
	RunUnknown   = "unknown"   // 원장에 그 카드가 없다 - 적지 않는다
)

// RunCardResult 는 시작 보고의 카드 하나의 결과다.
type RunCardResult struct {
	Item   string `json:"item"`
	Result string `json:"result"`
}

// ErrRunShape 는 꼴 밖 입력이다(api 가 400 으로 앞에서 거르므로 여기 오면 부르는 쪽 결함이다).
var ErrRunShape = errors.New("작업자 run 입력이 꼴 밖이다")

// RunStart 는 시작을 적는다. 카드마다 원장에 있는지 읽고 있는 것만 INSERT … ON CONFLICT DO NOTHING 이다(단문 - 트랜잭션 · 잠금 없음).
// 카드 하나의 실패는 그 카드에서 멈추고 오류로 올린다(앞 카드의 행은 남는다 - 표시라 부분 기록이 무해하다). 끝에 오래된 행을 조금 지운다.
func (d *Display) RunStart(ctx context.Context, in RunStart) ([]RunCardResult, error) {
	if in.Machine == "" || in.Account == "" || !RunIDValid(in.ToolUse) || in.CC == "" || in.Project == "" ||
		len(in.Items) == 0 || len(in.Items) > RunCardMax {
		return nil, ErrRunShape
	}
	now := fmtTime(in.Now)
	out := make([]RunCardResult, 0, len(in.Items))
	for _, item := range in.Items {
		var one int
		err := d.s.db.QueryRowContext(ctx, `SELECT 1 FROM item WHERE project = ? AND id = ?`, in.Project, item).Scan(&one)
		if errors.Is(err, sql.ErrNoRows) {
			out = append(out, RunCardResult{Item: item, Result: RunUnknown})
			continue
		}
		if err != nil {
			return out, fmt.Errorf("run 카드 읽기 실패: %w", err)
		}
		res, err := d.s.db.ExecContext(ctx, `INSERT INTO worker_run(machine_id, account_id, tool_use_id, project, item_id, cc_session_id, started_at)
			VALUES (?, ?, ?, ?, ?, ?, ?) ON CONFLICT (machine_id, tool_use_id, project, item_id) DO NOTHING`,
			in.Machine, in.Account, in.ToolUse, in.Project, item, in.CC, now)
		if err != nil {
			return out, fmt.Errorf("run 시작 쓰기 실패: %w", err)
		}
		r := RunDuplicate
		if n, _ := res.RowsAffected(); n > 0 {
			r = RunStarted
		}
		out = append(out, RunCardResult{Item: item, Result: r})
	}
	// 정리는 표시의 일이라 실패해도 시작 보고를 실패시키지 않는다
	_, _ = d.s.db.ExecContext(ctx, `DELETE FROM worker_run WHERE id IN (SELECT id FROM worker_run WHERE started_at < ? ORDER BY started_at LIMIT ?)`,
		fmtTime(in.Now.Add(-RunKeep)), runPruneBatch)
	return out, nil
}

// RunEnd 는 끝 보고 하나다. Machine 은 표시 인증의 기기 토큰 주체다 - 남의 기계 run 은 끝내지 못한다.
type RunEnd struct {
	Machine, ToolUse, AgentID string
	Now                       time.Time
}

// RunEnd 는 그 기계 · 그 호출의 열린 run 을 모두(카드마다) 끝낸다. 끝낸 행 수다 - 0 이면 없음과 남의 것과 이미 끝남이 같은 모양이다.
func (d *Display) RunEnd(ctx context.Context, in RunEnd) (int64, error) {
	if in.Machine == "" || !RunIDValid(in.ToolUse) || (in.AgentID != "" && !RunIDValid(in.AgentID)) {
		return 0, ErrRunShape
	}
	agent := sql.NullString{String: in.AgentID, Valid: in.AgentID != ""}
	res, err := d.s.db.ExecContext(ctx, `UPDATE worker_run SET ended_at = ?, agent_id = ?
		WHERE machine_id = ? AND tool_use_id = ? AND ended_at IS NULL`, fmtTime(in.Now), agent, in.Machine, in.ToolUse)
	if err != nil {
		return 0, fmt.Errorf("run 끝 쓰기 실패: %w", err)
	}
	n, _ := res.RowsAffected()
	return n, nil
}

// Run 은 run 행 하나의 표시 재료다. 기계 · 계정 · 대화는 싣지 않는다(보드는 카드의 run 수와 시각만 그린다).
type Run struct {
	Item      string
	ToolUse   string
	StartedAt time.Time
	EndedAt   time.Time // 영값이면 열림
}

// RunsOf 는 프로젝트의 run 을 최근 시작 순으로 runReadMax 개까지 읽는다(표시 풀 단문 - 업무 연결을 쓰지 않는다).
func (d *Display) RunsOf(ctx context.Context, project string) ([]Run, error) {
	rows, err := d.s.db.QueryContext(ctx, `SELECT item_id, tool_use_id, started_at, ended_at FROM worker_run
		WHERE project = ? ORDER BY started_at DESC, id DESC LIMIT ?`, project, runReadMax)
	if err != nil {
		return nil, fmt.Errorf("run 읽기 실패: %w", err)
	}
	defer rows.Close()
	var out []Run
	for rows.Next() {
		var r Run
		var started string
		var ended sql.NullString
		if err := rows.Scan(&r.Item, &r.ToolUse, &started, &ended); err != nil {
			return nil, fmt.Errorf("run 행 읽기 실패: %w", err)
		}
		if r.StartedAt, err = parseTime(started); err != nil {
			return nil, err
		}
		if ended.Valid {
			if r.EndedAt, err = parseTime(ended.String); err != nil {
				return nil, err
			}
		}
		out = append(out, r)
	}
	return out, rows.Err()
}
