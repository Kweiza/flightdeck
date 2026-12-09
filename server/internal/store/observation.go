package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/judge"
)

// 기기 관측의 저장 계층(증분 033 의 observation_repo · observation_worktree · observation_want · observation_answer).
//
// 쓰는 자리는 ObsTx.Load 하나다. 순서가 약속이다:
//
//  1. 주체 꼴: 계정 · 기기 · 토큰 지문이 다 찬 기기 주체이고 그 기기가 이 트랜잭션이 잠근 기기일 때만(아니면 ErrObsPrincipal).
//  2. 순수 검사: 답 묶음(judge.ObsAnswerSet - 같은 물음의 다른 답은 거절).
//  3. 주체 재기: 이 트랜잭션 안에서 그 토큰이 그 기기의 **지금** 토큰인지(auth.JudgeActorNow). 옛 토큰 · 철회 · 계정 끄기면 auth.ErrActorGone.
//  4. 판정 재료 읽기: 지금 행의 (cred, seq, body_sha) → judge.ObsSeq. same · stale · conflict 는 여기서 끝(쓰기 0). 같은 세대면 지금
//     워크트리 · 유효 물음을 읽는다(새 세대면 둘 다 없는 것으로 본다 - 옛 세대의 것이다).
//  5. 순수 계획: judge.ObsWorktreePlan(경로 중복 · 지문 충돌 거절) · judge.ObsAnswersIssued(발급 안 된 · 만료된 물음의 답은 버림).
//  6. 쓰기: 부모(observation_repo) UPSERT → (새 세대면 옛 워크트리 · 물음 · 답 지우기) → 워크트리(경로 지문 순) → 답(물음 열쇠 순).
//
// ★ 검사 · 판정은 다 첫 쓰기 **앞**이다 - 거절은 늘 쓰기 0 이다(실패한 쓰기는 트랜잭션째 되감긴다 - 부모까지).
// ★ 부모가 먼저다: 자식의 FK(observation_repo)는 문장마다 잰다(INITIALLY IMMEDIATE) - 빈 원장의 첫 관측에서 자식을 먼저 쓰면 실패한다.
// ★ 모든 열쇠가 기기 id 로 시작한다 - 서로 다른 기기의 적재는 같은 행을 쓰지 않아 서로를 기다리지 않는다. 같은 (기기, 프로젝트)는 관측
//   키(ObsTx 의 잠금)로 한 줄로 선다.
//
// 읽는 자리는 ObservationsOf 하나다 - 자격 세대 대조(obsLiveJoin)를 늘 지난다.

// ErrObsPrincipal 은 관측 적재를 계정 기기 토큰 주체가 아닌 것(또는 다른 기기)이 부른 것이다. 끝점의 인가 판정이 앞에서 막아야 하는
// 결함이다 - 아무것도 안 쓴다.
var ErrObsPrincipal = errors.New("관측 적재는 계정 기기 토큰 주체가 자기 기기 좌표로만 한다")

// ObsRepo 는 관측 한 건의 머리(observation_repo 행의 받은 값)다. 포인터 칸의 nil 은 NULL 이다. Fingerprint · DefaultTree · Unasked 는
// JSON 글이다(꼴 검사는 끝점 몫).
type ObsRepo struct {
	Seq         int64
	BodySHA     string
	AgeMS       int64
	DeviceAt    time.Time
	Trigger     string
	Fingerprint string
	DefaultName string

	DefaultLocalSHA, DefaultRemote, DefaultRemoteSHA, DefaultFetchedAt, DefaultTree, Unasked *string
}

// Observation 은 기기 하나가 저장소 하나를 채집한 전체 스냅숏이다. Worktrees 는 그 기기의 워크트리 **전부**다(빠진 경로의 행은
// 지운다). ReceivedAt 은 서버가 요청을 받은 시각이다.
type Observation struct {
	Repo       ObsRepo
	Worktrees  []judge.ObsWorktree
	Answers    []judge.ObsAnswer
	ReceivedAt time.Time
}

// ObsLoaded 는 적재 결과다. Verdict.Kind 가 SeqApply 가 아니면 아무것도 안 썼다.
type ObsLoaded struct {
	Verdict                          judge.ObsSeqVerdict
	Inserted, Updated, Deleted, Kept int
	Answers                          int
	Dropped                          map[string]int
}

// Load 는 관측 한 건을 이 트랜잭션의 (기기, 프로젝트)에 적재한다. p 는 게이트가 지은 기기 주체, clock 은 잠금 뒤 시각이다(물음의
// 유효기간 · 답의 at). 순서는 파일 머리의 주석이다.
func (o *ObsTx) Load(p auth.Principal, in Observation, clock Clock) (ObsLoaded, error) {
	var out ObsLoaded
	if p.AccountID == "" || p.MachineID == "" || p.DeviceToken == "" || p.MachineID != o.device {
		return out, ErrObsPrincipal
	}
	answers, err := judge.ObsAnswerSet(in.Answers)
	if err != nil {
		return out, err
	}
	at := atStamp(clock())
	f, err := readActorFact(o.ctx, o.tx, p)
	if err != nil {
		return out, err
	}
	if _, err := auth.JudgeActorNow(p, f, at); err != nil {
		return out, err
	}
	prev, err := o.obsPrev()
	if err != nil {
		return out, err
	}
	out.Verdict = judge.ObsSeq(prev, p.DeviceToken, in.Repo.Seq, in.Repo.BodySHA)
	if out.Verdict.Kind != judge.SeqApply {
		return out, nil
	}
	var have []judge.ObsWorktreeHave
	var wants []judge.ObsWant
	if !out.Verdict.NewGen {
		if have, err = o.worktreesHave(); err != nil {
			return out, err
		}
		if wants, err = o.wants(p.DeviceToken); err != nil {
			return out, err
		}
	}
	steps, kept, err := judge.ObsWorktreePlan(have, in.Worktrees)
	if err != nil {
		return out, err
	}
	answers, out.Dropped = judge.ObsAnswersIssued(answers, wants, at)

	// ── 여기부터 쓰기다. 위에서 거절이 없었다. ──
	received := fmtTime(in.ReceivedAt)
	if err := o.upsertRepo(p.DeviceToken, in, received); err != nil {
		return out, err
	}
	if prev != nil && out.Verdict.NewGen {
		// 옛 세대의 자식을 지운다(쓰기 순서와 같은 표 순서).
		for _, tbl := range []string{"observation_worktree", "observation_want", "observation_answer"} {
			if _, err := o.tx.ExecContext(o.ctx, `DELETE FROM `+tbl+` WHERE machine_id = ? AND project = ?`, o.device, o.project); err != nil {
				return out, fmt.Errorf("옛 세대 관측(%s) 지우기 실패: %w", tbl, err)
			}
		}
	}
	for _, st := range steps {
		if err := o.applyWorktree(st, received); err != nil {
			return out, err
		}
		switch st.Op {
		case judge.ObsInsert:
			out.Inserted++
		case judge.ObsUpdate:
			out.Updated++
		case judge.ObsDelete:
			out.Deleted++
		}
	}
	out.Kept = kept
	stamp := fmtTime(at)
	for _, a := range answers {
		if _, err := o.tx.ExecContext(o.ctx, `INSERT INTO observation_answer(machine_id, project, kind, a, b, result, content_b64, error, cred, at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT (machine_id, project, kind, a, b) DO UPDATE SET result = excluded.result, content_b64 = excluded.content_b64,
				error = excluded.error, cred = excluded.cred, at = excluded.at`,
			o.device, o.project, a.Kind, a.A, a.B, nullable(a.Result), nullable(a.ContentB64), nullable(a.Error), p.DeviceToken, stamp); err != nil {
			return out, fmt.Errorf("관측 답 쓰기 실패(%s): %w", a.Kind, err)
		}
		out.Answers++
	}
	return out, nil
}

// obsPrev 는 이 좌표의 지금 관측 행의 세대 · 번호 · 지문이다(없으면 nil).
func (o *ObsTx) obsPrev() (*judge.ObsSeqPrev, error) {
	var prev judge.ObsSeqPrev
	err := o.tx.QueryRowContext(o.ctx, `SELECT cred, seq, body_sha FROM observation_repo WHERE machine_id = ? AND project = ?`,
		o.device, o.project).Scan(&prev.Cred, &prev.Seq, &prev.BodySHA)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return nil, nil
	case err != nil:
		return nil, fmt.Errorf("관측 행 읽기 실패: %w", err)
	}
	return &prev, nil
}

// worktreesHave 는 이 좌표의 지금 워크트리 행의 열쇠 · 원문 · 내용 지문이다.
func (o *ObsTx) worktreesHave() ([]judge.ObsWorktreeHave, error) {
	var out []judge.ObsWorktreeHave
	err := eachRow(o.ctx, o.tx, `SELECT path_sha, path, content_sha FROM observation_worktree WHERE machine_id = ? AND project = ?
		ORDER BY path_sha`, []any{o.device, o.project}, "관측 워크트리", func(r *rowSet) error {
		var h judge.ObsWorktreeHave
		if err := r.Scan(&h.PathSHA, &h.Path, &h.ContentSHA); err != nil {
			return err
		}
		out = append(out, h)
		return nil
	})
	return out, err
}

// wants 는 이 좌표에 세대 cred 로 발급한 물음 전부와 그 유효기간 끝이다(만료 판정은 judge.ObsAnswersIssued). 다른 세대에 발급한 물음은
// 안 읽는다 - 그 답은 그 세대의 것이다.
func (o *ObsTx) wants(cred string) ([]judge.ObsWant, error) {
	var out []judge.ObsWant
	err := eachRow(o.ctx, o.tx, `SELECT kind, a, b, expires_at FROM observation_want WHERE machine_id = ? AND project = ? AND cred = ?`,
		[]any{o.device, o.project, cred}, "관측 물음", func(r *rowSet) error {
			var w judge.ObsWant
			var exp string
			if err := r.Scan(&w.Kind, &w.A, &w.B, &exp); err != nil {
				return err
			}
			t, err := parseTime(exp)
			if err != nil {
				return err
			}
			w.ExpiresAt = t
			out = append(out, w)
			return nil
		})
	return out, err
}

// upsertRepo 는 부모 행을 이 관측으로 적는다(새 세대면 cred 까지 갈아 끼운다).
func (o *ObsTx) upsertRepo(cred string, in Observation, received string) error {
	r := in.Repo
	observed := fmtTime(judge.ObsObservedAt(in.ReceivedAt, r.AgeMS))
	if _, err := o.tx.ExecContext(o.ctx, `INSERT INTO observation_repo(machine_id, project, cred, seq, body_sha, received_at, observed_at,
			age_ms, device_at, trigger, fingerprint, default_name, default_local_sha, default_remote, default_remote_sha, default_fetched_at,
			default_tree, unasked)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (machine_id, project) DO UPDATE SET cred = excluded.cred, seq = excluded.seq, body_sha = excluded.body_sha,
			received_at = excluded.received_at, observed_at = excluded.observed_at, age_ms = excluded.age_ms, device_at = excluded.device_at,
			trigger = excluded.trigger, fingerprint = excluded.fingerprint, default_name = excluded.default_name,
			default_local_sha = excluded.default_local_sha, default_remote = excluded.default_remote,
			default_remote_sha = excluded.default_remote_sha, default_fetched_at = excluded.default_fetched_at,
			default_tree = excluded.default_tree, unasked = excluded.unasked`,
		o.device, o.project, cred, r.Seq, r.BodySHA, received, observed, r.AgeMS, fmtTime(r.DeviceAt), r.Trigger, r.Fingerprint,
		r.DefaultName, nullable(r.DefaultLocalSHA), nullable(r.DefaultRemote), nullable(r.DefaultRemoteSHA), nullable(r.DefaultFetchedAt),
		nullable(r.DefaultTree), nullable(r.Unasked)); err != nil {
		return fmt.Errorf("관측 행 쓰기 실패: %w", err)
	}
	return nil
}

// applyWorktree 는 계획 한 줄을 적는다. 새로 넣거나 내용이 바뀐 행의 since 는 이번에 받은 시각이다.
func (o *ObsTx) applyWorktree(st judge.ObsWorktreeStep, received string) error {
	w := st.W
	var err error
	switch st.Op {
	case judge.ObsDelete:
		_, err = o.tx.ExecContext(o.ctx, `DELETE FROM observation_worktree WHERE machine_id = ? AND project = ? AND path_sha = ?`,
			o.device, o.project, st.PathSHA)
	case judge.ObsInsert:
		_, err = o.tx.ExecContext(o.ctx, `INSERT INTO observation_worktree(machine_id, project, path_sha, path, is_main, detached, locked,
				prunable, head_sha, branch, fork_sha, ahead, changed, uncommitted, tree, errors, content_sha, since)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			o.device, o.project, st.PathSHA, w.Path, w.IsMain, w.Detached, w.Locked, w.Prunable, nullable(w.HeadSHA), nullable(w.Branch),
			nullable(w.ForkSHA), nullable(w.Ahead), nullable(w.Changed), nullable(w.Uncommitted), nullable(w.Tree), w.Errors, st.ContentSHA, received)
	case judge.ObsUpdate:
		_, err = o.tx.ExecContext(o.ctx, `UPDATE observation_worktree SET is_main = ?, detached = ?, locked = ?, prunable = ?, head_sha = ?,
				branch = ?, fork_sha = ?, ahead = ?, changed = ?, uncommitted = ?, tree = ?, errors = ?, content_sha = ?, since = ?
			WHERE machine_id = ? AND project = ? AND path_sha = ?`,
			w.IsMain, w.Detached, w.Locked, w.Prunable, nullable(w.HeadSHA), nullable(w.Branch), nullable(w.ForkSHA), nullable(w.Ahead),
			nullable(w.Changed), nullable(w.Uncommitted), nullable(w.Tree), w.Errors, st.ContentSHA, received, o.device, o.project, st.PathSHA)
	}
	if err != nil {
		return fmt.Errorf("관측 워크트리 쓰기 실패(경로 지문 %s): %w", st.PathSHA[:12], err)
	}
	return nil
}

// ─────────────────────────────────────────────────────────────────────────────
// 읽기 - 자격 세대 대조
// ─────────────────────────────────────────────────────────────────────────────

// obsLiveJoin 은 관측 행 r 을 지금 자격의 것만 남기는 조인이다 - 관측을 읽는 모든 질의가 이것 하나를 지난다(observation_test.go 가 소스로
// 잰다). 행의 cred 가 그 기기의 **지금** token_hash 이고, 기기가 철회되지 않았고, 기기의 계정이 켜져 있을 때만 산다. 토큰을 갈면(fd
// login) · 철회하면 · 계정을 끄면 그 기기의 관측은 지우지 않아도 안 보인다.
const obsLiveJoin = ` JOIN machine m ON m.id = r.machine_id AND m.token_hash = r.cred AND m.revoked_at IS NULL
	JOIN account a ON a.id = m.account_id AND a.disabled_at IS NULL `

// ObsRepoRow 는 지금 자격의 관측 행 하나다.
type ObsRepoRow struct {
	Machine string
	ObsRepo
	ReceivedAt, ObservedAt time.Time
}

// ObsWorktreeRow 는 지금 자격의 관측 워크트리 행 하나다.
type ObsWorktreeRow struct {
	Machine string
	judge.ObsWorktree
	PathSHA, ContentSHA string
	Since               time.Time
}

// ObsAnswerRow 는 지금 자격의 답 하나다(답의 cred 도 지금 자격이어야 한다).
type ObsAnswerRow struct {
	Machine string
	judge.ObsAnswer
	At time.Time
}

// ObsView 는 프로젝트 하나의 지금 자격 관측 전부다(기기 · 열쇠 순서).
type ObsView struct {
	Repos     []ObsRepoRow
	Worktrees []ObsWorktreeRow
	Answers   []ObsAnswerRow
}

// ObservationsOf 는 프로젝트 project 의 지금 자격 관측을 읽는다. 여러 질의가 같은 시점을 보도록 ReadTx 안에서 부른다.
func ObservationsOf(ctx context.Context, q Reader, project string) (ObsView, error) {
	var v ObsView
	err := eachRow(ctx, q, `SELECT r.machine_id, r.seq, r.body_sha, r.received_at, r.observed_at, r.age_ms, r.device_at, r.trigger,
			r.fingerprint, r.default_name, r.default_local_sha, r.default_remote, r.default_remote_sha, r.default_fetched_at, r.default_tree,
			r.unasked
		FROM observation_repo r`+obsLiveJoin+`WHERE r.project = ? ORDER BY r.machine_id`, []any{project}, "관측 행", func(rs *rowSet) error {
		var row ObsRepoRow
		var recv, obs, dev string
		var ls, rm, rs2, fa, tr, un sql.NullString
		if err := rs.Scan(&row.Machine, &row.Seq, &row.BodySHA, &recv, &obs, &row.AgeMS, &dev, &row.Trigger, &row.Fingerprint,
			&row.DefaultName, &ls, &rm, &rs2, &fa, &tr, &un); err != nil {
			return err
		}
		var err error
		if row.ReceivedAt, err = parseTime(recv); err != nil {
			return err
		}
		if row.ObservedAt, err = parseTime(obs); err != nil {
			return err
		}
		if row.DeviceAt, err = parseTime(dev); err != nil {
			return err
		}
		row.DefaultLocalSHA, row.DefaultRemote, row.DefaultRemoteSHA = ptrOf(ls), ptrOf(rm), ptrOf(rs2)
		row.DefaultFetchedAt, row.DefaultTree, row.Unasked = ptrOf(fa), ptrOf(tr), ptrOf(un)
		v.Repos = append(v.Repos, row)
		return nil
	})
	if err != nil {
		return v, err
	}
	err = eachRow(ctx, q, `SELECT w.machine_id, w.path_sha, w.path, w.is_main, w.detached, w.locked, w.prunable, w.head_sha, w.branch,
			w.fork_sha, w.ahead, w.changed, w.uncommitted, w.tree, w.errors, w.content_sha, w.since
		FROM observation_repo r`+obsLiveJoin+`JOIN observation_worktree w ON w.machine_id = r.machine_id AND w.project = r.project
		WHERE r.project = ? ORDER BY w.machine_id, w.path_sha`, []any{project}, "관측 워크트리", func(rs *rowSet) error {
		var row ObsWorktreeRow
		var head, br, fork, ch, un, tr sql.NullString
		var ahead sql.NullInt64
		var since string
		if err := rs.Scan(&row.Machine, &row.PathSHA, &row.Path, &row.IsMain, &row.Detached, &row.Locked, &row.Prunable, &head, &br,
			&fork, &ahead, &ch, &un, &tr, &row.Errors, &row.ContentSHA, &since); err != nil {
			return err
		}
		row.HeadSHA, row.Branch, row.ForkSHA = ptrOf(head), ptrOf(br), ptrOf(fork)
		row.Changed, row.Uncommitted, row.Tree = ptrOf(ch), ptrOf(un), ptrOf(tr)
		if ahead.Valid {
			row.Ahead = &ahead.Int64
		}
		var err error
		row.Since, err = parseTime(since)
		v.Worktrees = append(v.Worktrees, row)
		return err
	})
	if err != nil {
		return v, err
	}
	err = eachRow(ctx, q, `SELECT x.machine_id, x.kind, x.a, x.b, x.result, x.content_b64, x.error, x.at
		FROM observation_repo r`+obsLiveJoin+`JOIN observation_answer x ON x.machine_id = r.machine_id AND x.project = r.project
			AND x.cred = r.cred
		WHERE r.project = ? ORDER BY x.machine_id, x.kind, x.a, x.b`, []any{project}, "관측 답", func(rs *rowSet) error {
		var row ObsAnswerRow
		var res, content, e sql.NullString
		var at string
		if err := rs.Scan(&row.Machine, &row.Kind, &row.A, &row.B, &res, &content, &e, &at); err != nil {
			return err
		}
		row.Result, row.ContentB64, row.Error = ptrOf(res), ptrOf(content), ptrOf(e)
		var err error
		row.At, err = parseTime(at)
		v.Answers = append(v.Answers, row)
		return err
	})
	return v, err
}

// nullable 은 nil 포인터를 NULL 인자로, 아니면 그 값으로 옮긴다.
func nullable[T any](p *T) any {
	if p == nil {
		return nil
	}
	return *p
}

// ─────────────────────────────────────────────────────────────────────────────
// want - 발급 기록과 재료 읽기
// ─────────────────────────────────────────────────────────────────────────────

// IssueWants 는 이 좌표에 물음 keys 를 now 에 발급하고 유효기간 끝을 expires 로 둔다(이미 있으면 늘린다). 지난 물음은 먼저 지운다. 쓰기
// 앞에 주체를 다시 재고(Load 와 같은 auth.JudgeActorNow) 관측 행의 세대가 그 토큰일 때만 쓴다 - 아니면 아무것도 안 쓰고 false 다(그 사이
// 토큰이 갈렸다. 새 세대의 적재는 옛 물음을 읽지 않는다).
func (o *ObsTx) IssueWants(p auth.Principal, keys []judge.ObsKey, now, expires time.Time) (bool, error) {
	if p.AccountID == "" || p.MachineID == "" || p.DeviceToken == "" || p.MachineID != o.device {
		return false, ErrObsPrincipal
	}
	f, err := readActorFact(o.ctx, o.tx, p)
	if err != nil {
		return false, err
	}
	if _, err := auth.JudgeActorNow(p, f, atStamp(now)); err != nil {
		return false, err
	}
	prev, err := o.obsPrev()
	if err != nil {
		return false, err
	}
	if prev == nil || prev.Cred != p.DeviceToken {
		return false, nil
	}
	stamp, until := fmtTime(now), fmtTime(expires)
	// 보존 기한: 지난 물음(세대를 가리지 않는다)과 obsAnswerKeep 보다 오래된 답을 먼저 지운다 - 같은 세대가 오래 이어져도 두 표가
	// 자라기만 하지 않는다. 지운 답은 다음 want 에 다시 나온다.
	if _, err := o.tx.ExecContext(o.ctx, `DELETE FROM observation_want WHERE machine_id = ? AND project = ? AND expires_at <= ?`,
		o.device, o.project, stamp); err != nil {
		return false, fmt.Errorf("지난 관측 물음 지우기 실패: %w", err)
	}
	if _, err := o.tx.ExecContext(o.ctx, `DELETE FROM observation_answer WHERE machine_id = ? AND project = ? AND at <= ?`,
		o.device, o.project, fmtTime(now.Add(-obsAnswerKeep))); err != nil {
		return false, fmt.Errorf("오래된 관측 답 지우기 실패: %w", err)
	}
	sorted := slices.Clone(keys)
	slices.SortFunc(sorted, judge.CompareObsKey)
	for _, k := range sorted {
		if _, err := o.tx.ExecContext(o.ctx, `INSERT INTO observation_want(machine_id, project, kind, a, b, cred, issued_at, expires_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT (machine_id, project, kind, a, b) DO UPDATE SET cred = excluded.cred, issued_at = excluded.issued_at,
				expires_at = excluded.expires_at`,
			o.device, o.project, k.Kind, k.A, k.B, p.DeviceToken, stamp, until); err != nil {
			return false, fmt.Errorf("관측 물음 발급 실패(%s): %w", k.Kind, err)
		}
	}
	return true, nil
}

// obsAnswerKeep 은 관측 답의 보존 기한이다(발급 때 이보다 오래된 답을 지운다).
const obsAnswerKeep = 30 * 24 * time.Hour

// ObsWantSource 는 want 를 짓는 재료다(한 스냅숏). View 는 지금 자격의 관측 전부(ObservationsOf), Deps 는 열린 항목(open · claimed)의 같은
// 프로젝트 선행 dep_sha(정렬, 상한 obsDepsMax), Scopes 는 서브 프로젝트 정의 전부의 범위, LiveSession 은 이 기기에 이 프로젝트의 닫히지
// 않은 세션이 있는가다.
type ObsWantSource struct {
	View        ObsView
	Deps        []string
	Scopes      [][]string
	LiveSession bool
}

// obsDepsMax 는 want 재료로 읽는 선행 sha 의 상한이다(want.ancestry 상한의 네 배 - 이미 답한 것을 걸러도 자리가 찬다).
const obsDepsMax = 256

// ObsWantSourceOf 는 기기 machine · 프로젝트 project 의 want 재료를 읽는다. ReadTx 안에서 부른다.
func ObsWantSourceOf(ctx context.Context, q Reader, project, machine string) (ObsWantSource, error) {
	var src ObsWantSource
	var err error
	if src.View, err = ObservationsOf(ctx, q, project); err != nil {
		return src, err
	}
	err = eachRow(ctx, q, `SELECT DISTINCT a.dep_sha FROM item_after a JOIN item i ON i.project = a.project AND i.id = a.item_id
		WHERE a.project = ? AND a.dep_sha IS NOT NULL AND (a.dep_project IS NULL OR a.dep_project = a.project) AND i.state IN ('open', 'claimed')
		ORDER BY a.dep_sha LIMIT ?`, []any{project, obsDepsMax}, "열린 항목 선행", func(r *rowSet) error {
		var sha string
		if err := r.Scan(&sha); err != nil {
			return err
		}
		src.Deps = append(src.Deps, sha)
		return nil
	})
	if err != nil {
		return src, err
	}
	defs, err := subprojectDefs(ctx, q, project)
	if err != nil {
		return src, err
	}
	for _, d := range defs {
		src.Scopes = append(src.Scopes, d.Paths)
	}
	var n int
	if err := q.QueryRowContext(ctx, `SELECT count(*) FROM session WHERE project = ? AND machine_id = ? AND state <> 'done'`,
		project, machine).Scan(&n); err != nil {
		return src, fmt.Errorf("관측 기기의 살아 있는 세션 셈 실패: %w", err)
	}
	src.LiveSession = n > 0
	return src, nil
}
