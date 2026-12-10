package store

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/kweiza/flightdeck/internal/judge"
)

// 관측 그림자(service/shadow.go)의 저장 계층: 좁은 읽기 하나(ObsShadowView)와 배치 쓰기 하나(LogEventBatch).

// ObsShadowRepo 는 그림자가 쓰는 관측 행 하나다(필요한 칸만 - 답 · 파일 내용 · 다른 기기는 안 읽는다).
type ObsShadowRepo struct {
	Machine          string
	Gen              string // judge.ShadowGen(cred) - cred 원문은 이 구조에 안 싣는다
	Seq              int64
	ReceivedAt       time.Time
	ObservedAt       time.Time
	LastSeen         time.Time // machine.last_seen
	DefaultName      string
	DefaultLocalSHA  *string
	DefaultRemoteSHA *string
	DefaultTree      *string
	Worktrees        []judge.ObsWorktree
}

// ObsShadowData 는 프로젝트 하나 · 기기 몇의 그림자 재료다.
type ObsShadowData struct {
	ProjectPath   string
	DefaultBranch string
	TreePaths     []string // 발급하는 tree_paths(서브 프로젝트 정의 경로의 합 - judge.ObsWants 와 같은 규칙)
	Repos         map[string]ObsShadowRepo
}

// ObsShadowView 는 프로젝트 project 의 기기 machines 몫 관측을 지금 자격으로만 읽는다(obsLiveJoin - 철회 · 토큰 교체 · 계정 끄기면 행이
// 없다). ReadTx 안에서 부른다 - 부른 쪽은 이 읽기가 끝나면 연결을 놓고 그 뒤에 git 을 부른다.
func ObsShadowView(ctx context.Context, q Reader, project string, machines []string) (ObsShadowData, error) {
	out := ObsShadowData{Repos: map[string]ObsShadowRepo{}}
	err := q.QueryRowContext(ctx, `SELECT path, default_branch FROM project WHERE id = ?`, project).Scan(&out.ProjectPath, &out.DefaultBranch)
	if err != nil && err != sql.ErrNoRows {
		return out, fmt.Errorf("그림자: 프로젝트 행 읽기 실패: %w", err)
	}
	defs, err := subprojectDefs(ctx, q, project)
	if err != nil {
		return out, err
	}
	var scopes [][]string
	for _, d := range defs {
		scopes = append(scopes, d.Paths)
	}
	out.TreePaths = judge.ObsTreePaths(scopes)
	if len(machines) == 0 {
		return out, nil
	}
	args := append([]any{project}, anys(machines)...)
	err = eachRow(ctx, q, `SELECT r.machine_id, r.cred, r.seq, r.received_at, r.observed_at, m.last_seen, r.default_name, r.default_local_sha,
			r.default_remote_sha, r.default_tree
		FROM observation_repo r`+obsLiveJoin+`WHERE r.project = ? AND r.machine_id IN (`+qmarks(len(machines))+`)`, args, "그림자 관측 행",
		func(rs *rowSet) error {
			var row ObsShadowRepo
			var cred, recv, obs, seen string
			var ls, rsha, tr sql.NullString
			if err := rs.Scan(&row.Machine, &cred, &row.Seq, &recv, &obs, &seen, &row.DefaultName, &ls, &rsha, &tr); err != nil {
				return err
			}
			row.Gen = judge.ShadowGen(cred)
			var err error
			if row.ReceivedAt, err = parseTime(recv); err != nil {
				return err
			}
			if row.ObservedAt, err = parseTime(obs); err != nil {
				return err
			}
			if row.LastSeen, err = parseTime(seen); err != nil {
				return err
			}
			row.DefaultLocalSHA, row.DefaultRemoteSHA, row.DefaultTree = ptrOf(ls), ptrOf(rsha), ptrOf(tr)
			out.Repos[row.Machine] = row
			return nil
		})
	if err != nil {
		return out, err
	}
	err = eachRow(ctx, q, `SELECT w.machine_id, w.path, w.is_main, w.detached, w.head_sha, w.branch, w.fork_sha, w.ahead, w.changed,
			w.uncommitted, w.tree, w.errors
		FROM observation_repo r`+obsLiveJoin+`JOIN observation_worktree w ON w.machine_id = r.machine_id AND w.project = r.project
		WHERE r.project = ? AND r.machine_id IN (`+qmarks(len(machines))+`) ORDER BY w.machine_id, w.path_sha`, args, "그림자 관측 워크트리",
		func(rs *rowSet) error {
			var m string
			var w judge.ObsWorktree
			var head, br, fork, ch, un, tr sql.NullString
			var ahead sql.NullInt64
			if err := rs.Scan(&m, &w.Path, &w.IsMain, &w.Detached, &head, &br, &fork, &ahead, &ch, &un, &tr, &w.Errors); err != nil {
				return err
			}
			w.HeadSHA, w.Branch, w.ForkSHA = ptrOf(head), ptrOf(br), ptrOf(fork)
			w.Changed, w.Uncommitted, w.Tree = ptrOf(ch), ptrOf(un), ptrOf(tr)
			if ahead.Valid {
				w.Ahead = &ahead.Int64
			}
			if r, ok := out.Repos[m]; ok {
				r.Worktrees = append(r.Worktrees, w)
				out.Repos[m] = r
			}
			return nil
		})
	return out, err
}

// EventLine 은 배치 쓰기의 한 줄이다.
type EventLine struct {
	Kind, Project string
	Payload       []byte
}

// LogEventBatch 는 줄 여러 개를 **한 트랜잭션**으로 넣는다(전역 잠금 - 짧게): 다 들어가거나 하나도 안 들어간다. 그림자 계수 배치의 프로젝트
// 줄 · 서버 줄이 이것으로 원자다(결과 모름 재시도는 같은 배치 열쇠로 다시 쓰고 읽는 쪽이 중복을 지운다).
func (s *Store) LogEventBatch(ctx context.Context, lines []EventLine) error {
	if len(lines) == 0 {
		return nil
	}
	return s.Tx(ctx, func(t *Tx) error {
		at := time.Now()
		for _, l := range lines {
			if l.Kind == "" {
				return fmt.Errorf("이벤트 kind 가 비었다")
			}
			if err := t.insertEvent(at, l.Project, "", l.Kind, string(l.Payload)); err != nil {
				return fmt.Errorf("배치 이벤트 기록 실패(kind=%q): %w", clip(l.Kind, 64), err)
			}
		}
		return nil
	})
}
