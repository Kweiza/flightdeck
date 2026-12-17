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
	"github.com/kweiza/flightdeck/internal/model"
)

// 기기 관측의 저장 계층(증분 033 의 observation_repo · observation_worktree · observation_want · observation_answer).
//
// 쓰는 자리는 ObsTx.Load 하나다. 순서가 약속이다:
//
//  1. 주체 꼴: 계정 · 기기 · 토큰 지문이 다 찬 기기 주체이고 그 기기가 이 트랜잭션이 잠근 기기일 때만(아니면 ErrObsPrincipal). 받은
//     시각이 영값이면 ErrObsNoReceivedAt.
//  2. 순수 검사: 답 묶음(judge.ObsAnswerSet - 같은 물음의 다른 답은 거절).
//  3. 주체 재기(actorNow): 계정 · 기기 행을 FOR KEY SHARE 로 잡은 뒤 이 트랜잭션 안에서 그 토큰이 그 기기의 **지금** 토큰인지
//     (auth.JudgeActorNow). 옛 토큰 · 철회 · 계정 끄기면 auth.ErrActorGone. 자격 변경(lockCredRow)과 그 행에서 한 줄로 선다.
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
// 읽는 자리는 둘이다 - 전체 보기 ObservationsOf 와 발급 전용 투영 obsWantRead(Want 가 발급과 같은 ObsTx 안에서 부른다). 둘 다 자격 세대
// 대조(obsLiveJoin)를 늘 지난다.

// ErrObsPrincipal 은 관측 적재를 계정 기기 토큰 주체가 아닌 것(또는 다른 기기)이 부른 것이다. 끝점의 인가 판정이 앞에서 막아야 하는
// 결함이다 - 아무것도 안 쓴다.
var ErrObsPrincipal = errors.New("관측 적재는 계정 기기 토큰 주체가 자기 기기 좌표로만 한다")

// ErrObsNoReceivedAt 은 받은 시각(서버 시계) 없이 적재를 부른 것이다. 받은 시각은 나이 · 끝 순위의 기준이라 영값을 적으면 그 관측이
// 0001 년에 받은 것으로 읽힌다 - 부르는 쪽의 결함이고 아무것도 안 쓴다.
var ErrObsNoReceivedAt = errors.New("관측 적재에 받은 시각이 없다")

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
	if err := o.principalShape(p); err != nil {
		return out, err
	}
	if in.ReceivedAt.IsZero() {
		return out, ErrObsNoReceivedAt
	}
	answers, err := judge.ObsAnswerSet(in.Answers)
	if err != nil {
		return out, err
	}
	at := atStamp(clock())
	if err := o.actorNow(p, at); err != nil {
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

// principalShape 는 이 트랜잭션에 쓰려는 주체의 꼴이다: 계정 · 기기 · 토큰 지문이 다 찬 기기 주체이고 그 기기가 이 트랜잭션이 잠근 기기다.
func (o *ObsTx) principalShape(p auth.Principal) error {
	if p.AccountID == "" || p.MachineID == "" || p.DeviceToken == "" || p.MachineID != o.device {
		return ErrObsPrincipal
	}
	return nil
}

// actorNow 는 관측 쓰기(적재 · 발급) 앞의 주체 재기다. 순서가 약속이다(설계 「자격 잠금」): 계정 행 → 기기 행을 FOR KEY SHARE 로 잡은
// **뒤에** 그 토큰이 그 기기의 지금 토큰인지 잰다(auth.JudgeActorNow). 자격 변경(lockCredRow - FOR UPDATE)이 먼저 쥐었으면 여기서 그 커밋을
// 기다리고, 다음 문장(READ COMMITTED 의 새 스냅숏)이 바뀐 자격을 본다 - 옛 토큰 · 철회 · 계정 끄기면 auth.ErrActorGone, 쓰기 0 이다. 이
// 트랜잭션이 먼저 잡았으면 변경이 이 커밋을 기다린다. beat 의 last_seen 갱신(FOR NO KEY UPDATE)과는 안 부딪힌다.
func (o *ObsTx) actorNow(p auth.Principal, at time.Time) error {
	for _, r := range []struct {
		tbl credRow
		id  string
	}{{credAccount, p.AccountID}, {credMachine, p.MachineID}} {
		var got string
		err := o.tx.QueryRowContext(o.ctx, `SELECT id FROM `+string(r.tbl)+` WHERE id = ? FOR KEY SHARE`, r.id).Scan(&got)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("관측 주체의 자격 행(%s) 잠금 실패: %w", r.tbl, err)
		}
	}
	f, err := readActorFact(o.ctx, o.tx, p)
	if err != nil {
		return err
	}
	_, err = auth.JudgeActorNow(p, f, at)
	return err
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

// IssueWants 는 이 좌표에 물음 keys 를 now 에 발급하고 유효기간 끝을 expires 로 둔다(Want 의 발급 단계만 - 재료를 부른 쪽이 댄다).
func (o *ObsTx) IssueWants(p auth.Principal, keys []judge.ObsKey, now, expires time.Time) (bool, error) {
	return o.issue(p, now, expires, func() ([]judge.ObsKey, error) { return keys, nil })
}

// ObsWantResult 는 이 기기에 낸 want 와 다음 관측 간격의 재료다.
type ObsWantResult struct {
	Plan        judge.ObsWantPlan
	LiveSession bool
	// LandErr 는 원격 랜딩 보고(표시 재료)를 못 읽은 것이다 - 그 몫만 빼고 want 는 그대로 냈다(부른 쪽이 로그로 남긴다).
	LandErr error
}

// Want 는 이 좌표의 want 를 이 트랜잭션 안에서 읽고(obsWantRead) 지어(judge.PickDefaultTip · judge.ObsWants) 발급한다. 적재와 같은
// ObsTx 라 첫 문장이 스키마 키(공유)다 - 내림이 관측 표에 배타 잠금을 잡은 뒤 이 읽기가 표를 기다리는 고리가 없고, 기다렸다가 판이
// 바뀌었으면 관문(obsGate)이 닫힌다. unstored 는 이번 관측에서 bad-ref · orphan 이라 답한 물음이다(뒤로 민다). 발급하지 않았으면(세대가
// 이 토큰이 아니다) 거짓이다.
func (o *ObsTx) Want(p auth.Principal, unstored map[judge.ObsKey]bool, now, expires time.Time) (ObsWantResult, bool, error) {
	var res ObsWantResult
	ok, err := o.issue(p, now, expires, func() ([]judge.ObsKey, error) {
		var err error
		res, err = obsWantRead(o.ctx, o.tx, o.project, o.device, unstored, now)
		return res.Plan.Keys, err
	})
	return res, ok, err
}

// issue 는 발급의 본체다. 쓰기 앞에 주체를 다시 재고(Load 와 같은 actorNow - 자격 행 잠금 뒤) 관측 행의 세대가 그 토큰일 때만 keys 를
// 지어 쓴다 - 아니면 아무것도 안 쓰고 거짓이다(그 사이 토큰이 갈렸다. 새 세대의 적재는 옛 물음을 읽지 않는다).
func (o *ObsTx) issue(p auth.Principal, now, expires time.Time, keys func() ([]judge.ObsKey, error)) (bool, error) {
	if err := o.principalShape(p); err != nil {
		return false, err
	}
	if err := o.actorNow(p, atStamp(now)); err != nil {
		return false, err
	}
	prev, err := o.obsPrev()
	if err != nil {
		return false, err
	}
	if prev == nil || prev.Cred != p.DeviceToken {
		return false, nil
	}
	ks, err := keys()
	if err != nil {
		return false, err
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
	sorted := slices.Clone(ks)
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

// obsDepsMax 는 want 재료로 읽는 열린 선행 sha 의 상한이다. 이 기기가 지금 끝에 대해 **이미 답한** 선행을 거른 **뒤에** 건다 - 거르기 앞에서
// 자르면 앞 obsDepsMax 개를 다 답한 뒤로는 뒤 선행이 영영 안 나온다. 읽은 것 가운데 이번 요청에서 bad-ref 라 뒤로 밀리는 것은 많아야
// model.ObsAncestryMax 개(답 묶음 상한)라 남은 자리가 want.ancestry 상한보다 늘 많다.
const obsDepsMax = 256

// ObsTip 은 프로젝트 하나의 기본 브랜치 끝(한 규칙 - ObsProjectTip)이다: 고른 끝, 끝 후보 SHA 들(정렬), 조상 답(결과만 - a 는 후보 SHA 와
// extra, b 는 후보 SHA). 후보 · 답은 모두 끝을 정하는 데 드는 기기(TipHosts)의 것이다.
type ObsTip struct {
	Pick    judge.TipPick
	SHAs    []string
	Answers []judge.TipAnswer
}

// ObsProjectTip 은 프로젝트 project 의 기본 브랜치 끝이다 - want 발급(obsWantRead - 선행 · 원격 랜딩 sha 를 이 끝에 대해 묻는다)과 원격
// 랜딩 확인(service 의 보드 레인 절)이 **이 하나로** 같은 끝을 고른다. 여러 질의가 같은 시점을 보도록 읽기 · 쓰기 Tx 안에서 부른다.
//
// ★ 끝 후보와 조상 답은 소유자 계정의 기기 · 계정 없는 옛 머신(TipHosts - judge.TipMachine)의 관측만 센다. 소유자 밖 계정 기기가
// remote_sha · 조상 답을 꾸며 프로젝트 끝을 정하거나 원격 랜딩 「봤다」를 만들거나 지우지 못한다. 그런 기기의 관측이 없으면 끝이 없다
// (TipNone) - 그 프로젝트의 want 는 끝에 대한 물음(끝 비교 · 선행 · 명부 · 원격 랜딩)을 내지 않는다.
//
// extra 는 끝에 대해 조상 답을 함께 읽을 sha 다(원격 랜딩 확인 - 꼴이 틀린 값은 버린다).
func ObsProjectTip(ctx context.Context, q Reader, project string, extra []string) (ObsTip, error) {
	var res ObsTip
	var cands []judge.TipCand
	err := eachRow(ctx, q, `SELECT r.machine_id, r.default_name, r.default_local_sha, r.default_remote, r.default_remote_sha,
			r.default_fetched_at, r.received_at, r.observed_at, r.device_at
		FROM observation_repo r`+obsLiveJoin+`WHERE r.project = ? ORDER BY r.machine_id`, []any{project}, "관측 끝 후보", func(rs *rowSet) error {
		var c judge.TipCand
		var ls, rm, rsha, fa sql.NullString
		var recv, obs, dev string
		if err := rs.Scan(&c.Machine, &c.Name, &ls, &rm, &rsha, &fa, &recv, &obs, &dev); err != nil {
			return err
		}
		c.LocalSHA, c.Remote, c.RemoteSHA, c.FetchedAt = ptrOf(ls), ptrOf(rm), ptrOf(rsha), ptrOf(fa)
		var err error
		if c.Received, err = parseTime(recv); err != nil {
			return err
		}
		if c.Observed, err = parseTime(obs); err != nil {
			return err
		}
		if c.DeviceAt, err = parseTime(dev); err != nil {
			return err
		}
		cands = append(cands, c)
		return nil
	})
	if err != nil {
		return res, err
	}
	machines := make([]string, 0, len(cands))
	for _, c := range cands {
		machines = append(machines, c.Machine)
	}
	owned, err := TipHosts(ctx, q, machines)
	if err != nil {
		return res, err
	}
	var hosts []string
	var kept []judge.TipCand
	for _, c := range cands {
		if !owned[c.Machine] {
			continue
		}
		kept = append(kept, c)
		hosts = append(hosts, c.Machine)
		for _, v := range []*string{c.LocalSHA, c.RemoteSHA} {
			if v != nil && judge.ObsIsSHA(*v) && !slices.Contains(res.SHAs, *v) {
				res.SHAs = append(res.SHAs, *v)
			}
		}
	}
	slices.Sort(res.SHAs)
	as := slices.Clone(res.SHAs)
	for _, x := range extra {
		if judge.ObsIsSHA(x) && !slices.Contains(as, x) {
			as = append(as, x)
		}
	}
	if len(res.SHAs) > 0 && len(as) >= 2 {
		args := slices.Concat([]any{project, judge.ObsKindAncestry}, anys(hosts), anys(as), anys(res.SHAs))
		err = eachRow(ctx, q, `SELECT x.machine_id, x.a, x.b, x.result
			FROM observation_repo r`+obsLiveJoin+`JOIN observation_answer x ON x.machine_id = r.machine_id AND x.project = r.project
				AND x.cred = r.cred
			WHERE r.project = ? AND x.kind = ? AND x.result IS NOT NULL AND r.machine_id IN (`+qmarks(len(hosts))+`)
				AND x.a IN (`+qmarks(len(as))+`) AND x.b IN (`+qmarks(len(res.SHAs))+`)
			ORDER BY x.machine_id, x.a, x.b`, args, "관측 끝 비교 답", func(rs *rowSet) error {
			a := judge.TipAnswer{Key: judge.ObsKey{Kind: judge.ObsKindAncestry}}
			if err := rs.Scan(&a.Machine, &a.Key.A, &a.Key.B, &a.Result); err != nil {
				return err
			}
			res.Answers = append(res.Answers, a)
			return nil
		})
		if err != nil {
			return res, err
		}
	}
	res.Pick = judge.PickDefaultTip(kept, res.Answers)
	return res, nil
}

// obsWantRead 는 기기 machine · 프로젝트 project 의 want 를 짓는 데 **필요한 칸만** 읽어 짓는다 - 발급 전용 투영이다. 파일 본문(content_b64) ·
// 축(changed · uncommitted · tree)은 안 읽고, 읽는 행 수가 답 이력이 아니라 지금 상태(기기 수 · 이 기기 워크트리 · 열린 선행)로 묶인다:
//
//  1. 끝 후보: 지금 자격 관측 행마다 기본 브랜치 칸과 시계 차 재료(기기 하나에 한 행).
//  2. 끝 비교 답: 후보 SHA 끼리의 조상 답(결과만). 그 둘로 끝을 고른다(judge.PickDefaultTip).
//  3. 이 기기 주 아닌 워크트리 head, 열린 항목 선행(이 기기가 고른 끝에 대해 이미 답한 것을 뺀 뒤 상한 obsDepsMax). 원격 랜딩 보고의
//     sha(RecentRemoteLandings - 서버의 원격 확인 재료)는 「봤다」를 뺀 것만 선행과 따로(ObsWantInput.Landed - 업무 물음 뒤 남은 자리).
//  4. 이 기기가 이미 답한 물음: 이번에 물을 수 있는 열쇠(끝 후보 · head · 선행 × 끝 후보, 끝 커밋의 명부 파일)로 좁혀 열쇠만.
//
// 관측 표를 읽는 질의는 모두 자격 세대 대조(obsLiveJoin)를 지난다(observation_test.go 가 소스로 잰다).
func obsWantRead(ctx context.Context, q Reader, project, machine string, unstored map[judge.ObsKey]bool, now time.Time) (ObsWantResult, error) {
	var res ObsWantResult
	// 원격 랜딩 보고(표시 재료)는 저장점에 가둬 읽는다 - 그 읽기가 실패해도 업무 물음(끝 비교 · head · 선행 · 명부)은 그대로 낸다.
	var lands []RemoteLanding
	axisErr, err := ContainRead(ctx, q, "land-remote", func(q Reader) error {
		var err error
		lands, err = RecentRemoteLandings(ctx, q, project, now)
		return err
	})
	if err != nil {
		return res, err
	}
	if axisErr != nil {
		res.LandErr, lands = axisErr, nil
	}
	var landed []string
	for _, l := range lands {
		if !slices.Contains(landed, l.Report.SHA) {
			landed = append(landed, l.Report.SHA)
		}
	}
	tip, err := ObsProjectTip(ctx, q, project, landed)
	if err != nil {
		return res, err
	}
	shas := tip.SHAs
	in := judge.ObsWantInput{Machine: machine, Answered: map[judge.ObsKey]bool{}, Unstored: unstored, Tip: tip.Pick}
	// 원격 랜딩 보고는 보드가 「봤다」로 읽는 것(같은 끝 · 같은 판정)을 빼고, 그 판정이 세는 끝 무리 기기에만 묻는다(judge.LandAskSHAs).
	ats := make([]judge.LandReportAt, 0, len(lands))
	for _, l := range lands {
		ats = append(ats, judge.LandReportAt{Report: l.Report, At: *l.Row.LeftAt})
	}
	in.Landed = judge.LandAskSHAs(machine, ats, tip.Pick, tip.Answers)
	err = eachRow(ctx, q, `SELECT w.head_sha
		FROM observation_repo r`+obsLiveJoin+`JOIN observation_worktree w ON w.machine_id = r.machine_id AND w.project = r.project
		WHERE r.project = ? AND r.machine_id = ? AND NOT w.is_main AND w.head_sha IS NOT NULL ORDER BY w.path_sha`,
		[]any{project, machine}, "관측 워크트리 head", func(rs *rowSet) error {
			var h string
			if err := rs.Scan(&h); err != nil {
				return err
			}
			in.Heads = append(in.Heads, h)
			return nil
		})
	if err != nil {
		return res, err
	}
	if in.Tip.Status != judge.TipNone {
		// 선행은 끝에 대해서만 묻는다(ObsWants) - 끝이 없으면 읽을 까닭이 없다. 이 기기가 지금 자격으로 그 끝에 대해 이미 답한 선행은
		// 상한 **앞에서** 뺀다.
		// (obsLiveJoin 이 계정 별칭 a 를 쓰므로 선행 표는 af 다.)
		err = eachRow(ctx, q, `SELECT DISTINCT af.dep_sha FROM item_after af JOIN item i ON i.project = af.project AND i.id = af.item_id
			WHERE af.project = ? AND af.dep_sha IS NOT NULL AND (af.dep_project IS NULL OR af.dep_project = af.project)
				AND i.state IN ('open', 'claimed')
				AND NOT EXISTS (SELECT 1 FROM observation_repo r`+obsLiveJoin+`JOIN observation_answer x ON x.machine_id = r.machine_id
					AND x.project = r.project AND x.cred = r.cred
					WHERE r.project = af.project AND r.machine_id = ? AND x.kind = ? AND x.a = af.dep_sha AND x.b = ?)
			ORDER BY af.dep_sha LIMIT ?`, []any{project, machine, judge.ObsKindAncestry, in.Tip.SHA, obsDepsMax}, "열린 항목 선행",
			func(r *rowSet) error {
				var sha string
				if err := r.Scan(&sha); err != nil {
					return err
				}
				in.Deps = append(in.Deps, sha)
				return nil
			})
		if err != nil {
			return res, err
		}
	}
	if len(shas) > 0 {
		// 물을 수 있는 열쇠: ancestry (a, b) 의 b 는 늘 끝 후보 SHA(끝 · 끝 비교 쌍), a 는 끝 후보 · head · 선행. file 은 끝 커밋의 명부.
		as := slices.Concat(shas, in.Heads, in.Deps, in.Landed)
		args := slices.Concat([]any{project, machine, judge.ObsKindAncestry}, anys(shas), anys(as),
			[]any{judge.ObsKindFile, in.Tip.SHA, model.ObsWorkspaceDoc})
		err = eachRow(ctx, q, `SELECT x.kind, x.a, x.b
			FROM observation_repo r`+obsLiveJoin+`JOIN observation_answer x ON x.machine_id = r.machine_id AND x.project = r.project
				AND x.cred = r.cred
			WHERE r.project = ? AND r.machine_id = ?
				AND ((x.kind = ? AND x.b IN (`+qmarks(len(shas))+`) AND x.a IN (`+qmarks(len(as))+`)) OR (x.kind = ? AND x.a = ? AND x.b = ?))`,
			args, "이 기기가 답한 관측 물음", func(rs *rowSet) error {
				var k judge.ObsKey
				if err := rs.Scan(&k.Kind, &k.A, &k.B); err != nil {
					return err
				}
				in.Answered[k] = true
				return nil
			})
		if err != nil {
			return res, err
		}
	}
	defs, err := subprojectDefs(ctx, q, project)
	if err != nil {
		return res, err
	}
	for _, d := range defs {
		in.Scopes = append(in.Scopes, d.Paths)
	}
	var n int
	if err := q.QueryRowContext(ctx, `SELECT count(*) FROM session s WHERE `+openSessionCond+` AND s.machine_id = ?`,
		project, machine).Scan(&n); err != nil {
		return res, fmt.Errorf("관측 기기의 살아 있는 세션 셈 실패: %w", err)
	}
	res.LiveSession = n > 0
	res.Plan = judge.ObsWants(in)
	return res, nil
}

// anys 는 글 목록을 질의 인자 목록으로 옮긴다.
func anys(vs []string) []any {
	out := make([]any, len(vs))
	for i, v := range vs {
		out[i] = v
	}
	return out
}
