package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
)

// 기기 점유와 기기 세션 관측(증분 031 의 device_report · device_session). 쓰는 자리는 세션 목록 PUT(PUT /api/v1/devices/self/sessions)의
// Tx.PutDeviceSessions 하나다 - 서비스가 쓰기 Tx 안에서 지금 주체(RequireActor)와 세션 소유권(CanActOnSession, 재료는
// Tx.DeviceSessionOwners)을 잰 뒤에 부른다. 순서는 꼴(judge.CheckSessionsPut) → 점유(judge.ChargeOccupancy) → 번호(judge.SessionsSeq) →
// 적용 전 검사(judge.ObsRewound) → 적용이고, 앞 단계가 거절하면 뒤를 안 보며 거절은 늘 쓰기 0 이다(*judge.DeviceRefusal).
//
// ★ 시각은 서버 시계 하나다(DevicePut.At - 잠금 안에서 읽은 지금). 기기 시계는 원장에 안 온다.
// ★ 소켓 · 모드는 원장에 없다 - 등록은 지문(reg)으로만 온다.

// DeviceReportIn 은 기기 machine 의 지금 점유다(없으면 nil).
func DeviceReportIn(ctx context.Context, r Reader, machine string) (*judge.DeviceReportRow, error) {
	var row judge.DeviceReportRow
	var at string
	err := r.QueryRowContext(ctx, `SELECT agent_id, run_id, gen, seq, body_sha, reported_at FROM device_report WHERE machine_id = ?`,
		machine).Scan(&row.Agent, &row.Run, &row.Gen, &row.Seq, &row.BodySHA, &at)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return nil, nil
	case err != nil:
		return nil, fmt.Errorf("기기 점유 조회 실패(machine=%q): %w", clip(machine, 64), err)
	}
	if row.ReportedAt, err = parseTime(at); err != nil {
		return nil, err
	}
	return &row, nil
}

// DeviceSessionOwner 는 세션 하나의 지금 행과 그 계정이다 - 서비스가 세션 목록 PUT 의 세션 소유권(CanActOnSession)을 잰다.
type DeviceSessionOwner struct {
	Session model.Session
	Account string
}

// DeviceSessionOwners 는 세션 id 들의 지금 행이다(원장에 없는 id 는 빠진다). 쓰기 Tx 안에서 부른다(소유권 판정과 쓰기가 같은 시점).
func (t *Tx) DeviceSessionOwners(ids []string) (map[string]DeviceSessionOwner, error) {
	out := make(map[string]DeviceSessionOwner, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	in, args := inList(ids)
	err := eachRow(t.ctx, t.tx, `SELECT `+sessionColsOf("s")+`, coalesce(`+sessionAccountSQL+`, '') FROM session s
		LEFT JOIN machine m ON m.id = s.machine_id WHERE s.id IN `+in, args, "세션 목록의 세션", func(r *rowSet) error {
		var o DeviceSessionOwner
		sess, err := scanSession(withExtra{rs: r, extra: []any{&o.Account}})
		if err != nil {
			return err
		}
		o.Session = sess
		out[sess.ID] = o
		return nil
	})
	return out, err
}

// DevicePut 은 세션 목록 PUT 하나의 쓰기 재료다. Machine · Account 는 쓰기 Tx 에서 다시 잰 지금 주체의 기기 · 계정, At 은 잠금 안의 지금이다.
type DevicePut struct {
	Machine, Account string
	Req              model.DeviceSessionsPut
	At               time.Time
}

// PutDeviceSessions 는 세션 목록 PUT 을 적용한다(세션 소유권은 부른 쪽이 먼저 쟀다). 응답의 Gen 은 지금 세대 G 다.
//   - 거절(쓰기 0): 꼴 bad_sessions · too_many_sessions, 점유 agent_conflict{retry_after_s} · agent_superseded, 번호 seq_conflict, 같은 세대의
//     관측 되감김 bad_sessions.
//   - 옛 번호 → Stale, 같은 번호 · 같은 본문 → Unchanged(둘 다 쓰기 0 - 점유 시각 · 관측 불변).
//   - 적용: 차지로 새 세대면 점유 행을 갈고 이 기기의 옛 세대 planned 를 expired(superseded)로 끝낸다. 아니면 번호 · 지문 · 시각만 바꾼다.
//     기기 집합은 요청 목록으로 통째 갈음한다(원장에 없는 세션 id 는 Unknown 으로 돌려주고 안 적는다). 세션마다 judge.ObserveSession.
//   - 커밋 뒤 계획 신호: 새 세대 ∨ 구성원 바뀜 ∨ 관측 오름 ≥ 1 이면 이 계정과 이 Tx 가 건드린 시도(끝낸 · 빠진 세션의 planned)의 계정.
func (t *Tx) PutDeviceSessions(w DevicePut) (model.DeviceSessionsResult, error) {
	req := w.Req
	if r := judge.CheckSessionsPut(req); r != nil {
		return model.DeviceSessionsResult{}, r
	}
	if w.Machine == "" || w.Account == "" {
		return model.DeviceSessionsResult{}, errors.New("세션 목록은 계정에 묶인 기기만 맡긴다 - 기기 · 계정이 없는 주체다")
	}
	now := atStamp(w.At)
	row, err := DeviceReportIn(t.ctx, t.tx, w.Machine)
	if err != nil {
		return model.DeviceSessionsResult{}, err
	}
	v := judge.ChargeOccupancy(row, req, now)
	switch v.Kind {
	case judge.ChargeConflict:
		return model.DeviceSessionsResult{}, judge.ConflictRefusal(v.RetryAfterS)
	case judge.ChargeSuperseded:
		return model.DeviceSessionsResult{}, judge.SupersededRefusal()
	}
	out := model.DeviceSessionsResult{Gen: v.Gen, Unknown: []string{}, AliveS: model.DeviceAliveSeconds}
	sha := judge.SessionsPutDigest(req)
	if v.Kind != judge.ChargeNew {
		switch judge.SessionsSeq(*row, req.Seq, sha) {
		case judge.SeqStale:
			out.Stale = true
			return out, nil
		case judge.SeqUnchanged:
			out.Unchanged = true
			return out, nil
		case judge.SeqConflict:
			return model.DeviceSessionsResult{}, &judge.DeviceRefusal{Code: model.CodeSeqConflict,
				Reason: fmt.Sprintf("같은 번호(seq %d)에 다른 목록이 이미 적혔다 - 번호를 올려 보낸다", req.Seq)}
		}
	}
	have, err := t.deviceSessionStates(w.Machine)
	if err != nil {
		return model.DeviceSessionsResult{}, err
	}
	for i, s := range req.Sessions {
		if prev, ok := have[s.ID]; ok && judge.ObsRewound(&prev, s, v.Gen) {
			return model.DeviceSessionsResult{}, &judge.DeviceRefusal{Code: model.CodeBadSessions,
				Reason: fmt.Sprintf("세션 목록의 꼴이 틀렸다: sessions[%d].obs 가 같은 세대의 앞 관측보다 작다(되감김)", i)}
		}
	}
	known, err := t.sessionMachines(req.Sessions)
	if err != nil {
		return model.DeviceSessionsResult{}, err
	}
	for _, s := range req.Sessions {
		m, ok := known[s.ID]
		if !ok {
			out.Unknown = append(out.Unknown, s.ID)
			continue
		}
		if m != w.Machine { // 세션 소유권은 부른 쪽이 먼저 잰다(CanActOnSession) - 여기 닿으면 그 관문을 안 지난 호출이다
			return model.DeviceSessionsResult{}, fmt.Errorf("세션 %s 는 이 기기의 것이 아니다 - 세션 소유권을 재지 않은 세션 목록 쓰기다",
				clip(s.ID, 64))
		}
	}

	touched, err := t.writeReport(w, v, sha, now)
	if err != nil {
		return model.DeviceSessionsResult{}, err
	}
	applied, err := t.replaceSessions(w.Machine, req.Sessions, have, known, v.Gen, now)
	if err != nil {
		return model.DeviceSessionsResult{}, err
	}
	out.Accepted = applied.accepted
	if v.Kind == judge.ChargeNew || applied.changed {
		t.planAccounts(append(append([]string{w.Account}, touched...), applied.touched...))
	}
	return out, nil
}

// writeReport 는 받아들인 목록의 점유 행을 적는다: 차지로 새 세대면 행을 갈고 이 기기의 옛 세대 planned 를 expired(superseded)로 끝내며 그
// 시도들의 계정을 돌려준다. 같은 세대면 번호 · 지문 · 시각만 바꾼다.
func (t *Tx) writeReport(w DevicePut, v judge.ChargeVerdict, sha string, now time.Time) ([]string, error) {
	stamp := fmtTime(now)
	if v.Kind != judge.ChargeNew {
		if _, err := t.tx.ExecContext(t.ctx, `UPDATE device_report SET seq = ?, body_sha = ?, reported_at = ? WHERE machine_id = ?`,
			w.Req.Seq, sha, stamp, w.Machine); err != nil {
			return nil, fmt.Errorf("기기 점유 갱신 실패(machine=%q): %w", clip(w.Machine, 64), err)
		}
		return nil, nil
	}
	if _, err := t.tx.ExecContext(t.ctx, `INSERT INTO device_report(machine_id, agent_id, run_id, gen, seq, body_sha, reported_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (machine_id) DO UPDATE SET agent_id = excluded.agent_id, run_id = excluded.run_id, gen = excluded.gen,
			seq = excluded.seq, body_sha = excluded.body_sha, reported_at = excluded.reported_at`,
		w.Machine, w.Req.Agent, w.Req.Run, v.Gen, w.Req.Seq, sha, stamp); err != nil {
		return nil, fmt.Errorf("기기 점유 쓰기 실패(machine=%q): %w", clip(w.Machine, 64), err)
	}
	return t.supersedeAttempts(w.Machine, v.Gen, stamp)
}

// sessionsApplied 는 기기 집합 갈음의 결과다: 받아들인 세션 수, 계획이 다시 볼 바뀜(구성원 바뀜 ∨ 관측 오름 ≥ 1)이 있었나, 빠진 세션의
// planned 시도의 계정.
type sessionsApplied struct {
	accepted int
	changed  bool
	touched  []string
}

// replaceSessions 는 기기 machine 의 관측 행 집합을 목록 obs 로 통째 갈음한다(have 는 지금 행, known 은 원장에 있는 세션 - 없는 세션은
// 건너뛴다). 빠진 세션의 행은 지우고, 남은 · 새 세션마다 judge.ObserveSession 으로 다음 행을 정해 바뀐 행만 쓴다.
func (t *Tx) replaceSessions(machine string, obs []model.DeviceSessionObs, have map[string]judge.DeviceSessionState,
	known map[string]string, gen int64, now time.Time) (sessionsApplied, error) {
	var out sessionsApplied
	var removed []string
	for id := range have {
		if _, ok := known[id]; !ok {
			removed = append(removed, id)
		}
	}
	slices.Sort(removed)
	if len(removed) > 0 {
		accts, err := t.withdrawSessions(machine, removed)
		if err != nil {
			return out, err
		}
		out.changed, out.touched = true, accts
	}
	for _, s := range obs {
		if _, ok := known[s.ID]; !ok {
			continue
		}
		out.accepted++
		prev, had := have[s.ID]
		var pp *judge.DeviceSessionState
		if had {
			pp = &prev
		}
		next, rose := judge.ObserveSession(pp, s, gen, now)
		out.changed = out.changed || !had || rose
		if had && sameDeviceSession(prev, next) {
			continue
		}
		if err := t.writeDeviceSession(machine, s.ID, next); err != nil {
			return out, err
		}
	}
	return out, nil
}

// deviceSessionStates 는 기기 machine 의 세션 관측 행 전부다(세션 id → 행). 한 기기의 행은 세션 목록 상한(64) 안이다.
func (t *Tx) deviceSessionStates(machine string) (map[string]judge.DeviceSessionState, error) {
	out := map[string]judge.DeviceSessionState{}
	err := eachRow(t.ctx, t.tx, `SELECT ds.session_id, `+deviceSessionStateCols+` FROM device_session ds WHERE ds.machine_id = ?`,
		[]any{machine}, "기기 세션 관측", func(r *rowSet) error {
			var id string
			var d deviceStateScan
			if err := r.Scan(append([]any{&id}, d.dest()...)...); err != nil {
				return err
			}
			st, err := d.state()
			out[id] = st
			return err
		})
	return out, err
}

// deviceSessionStateCols 는 관측 행의 칸이다(deviceStateScan.dest 의 차례 - 별칭 ds).
const deviceSessionStateCols = `ds.reg, ds.launch_rel, ds.attended, ds.obs_gen, ds.obs, ds.observed_at`

// deviceStateScan 은 관측 행 칸(deviceSessionStateCols)을 받을 자리와, 받은 뒤 행을 짓는 마무리다 - 앞뒤에 다른 칸을 붙여 읽는
// 자리(관측 행 전부 · 받는 세션 후보)가 같은 차례를 쓴다.
type deviceStateScan struct {
	st       judge.DeviceSessionState
	launch   sql.NullString
	attended sql.NullBool
	at       string
}

func (d *deviceStateScan) dest() []any {
	return []any{&d.st.Reg, &d.launch, &d.attended, &d.st.ObsGen, &d.st.Obs, &d.at}
}

func (d *deviceStateScan) state() (judge.DeviceSessionState, error) {
	st := d.st
	st.LaunchRel, st.Attended = ptrOf(d.launch), boolPtrOf(d.attended)
	var err error
	st.ObservedAt, err = parseTime(d.at)
	return st, err
}

// sameDeviceSession 은 두 관측 행이 칸마다 같은가다(같으면 쓰지 않는다).
func sameDeviceSession(a, b judge.DeviceSessionState) bool {
	return a.Reg == b.Reg && eqPtr(a.LaunchRel, b.LaunchRel) && eqPtr(a.Attended, b.Attended) && a.ObsGen == b.ObsGen && a.Obs == b.Obs &&
		a.ObservedAt.Equal(b.ObservedAt)
}

func eqPtr[T comparable](a, b *T) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// sessionMachines 는 목록의 세션 id 가운데 원장에 있는 것의 기기다(세션 id → 기기).
func (t *Tx) sessionMachines(obs []model.DeviceSessionObs) (map[string]string, error) {
	out := map[string]string{}
	if len(obs) == 0 {
		return out, nil
	}
	ids := make([]string, len(obs))
	for i, o := range obs {
		ids[i] = o.ID
	}
	in, args := inList(ids)
	err := eachRow(t.ctx, t.tx, `SELECT id, machine_id FROM session WHERE id IN `+in, args, "세션 목록의 세션", func(r *rowSet) error {
		var id, m string
		if err := r.Scan(&id, &m); err != nil {
			return err
		}
		out[id] = m
		return nil
	})
	return out, err
}

// supersedeAttempts 는 기기 machine 의 세대 gen 보다 앞선 임대(planned)를 expired(superseded)로 끝내고 그 시도들의 계정을 돌려준다.
func (t *Tx) supersedeAttempts(machine string, gen int64, stamp string) ([]string, error) {
	var accts []string
	if err := eachRow(t.ctx, t.tx, `SELECT DISTINCT account_id FROM notification_attempt WHERE machine_id = ? AND outcome IS NULL AND
		holder_gen < ?`, []any{machine, gen}, "옛 세대 시도", func(r *rowSet) error {
		var a string
		if err := r.Scan(&a); err != nil {
			return err
		}
		accts = append(accts, a)
		return nil
	}); err != nil {
		return nil, err
	}
	if _, err := t.tx.ExecContext(t.ctx, `UPDATE notification_attempt SET outcome = ?, why = ?, settled_at = ?
		WHERE machine_id = ? AND outcome IS NULL AND holder_gen < ?`, model.OutcomeExpired, model.WhySuperseded, stamp, machine, gen); err != nil {
		return nil, fmt.Errorf("옛 세대 시도 끝내기 실패(machine=%q): %w", clip(machine, 64), err)
	}
	return accts, nil
}

// withdrawSessions 는 기기 machine 의 목록에서 빠진 세션들의 관측 행을 지우고, 그 세션에 걸린 planned 시도의 계정을 돌려준다(그 시도를
// 끝내는 것은 계획이다 - 목록 철회).
func (t *Tx) withdrawSessions(machine string, sessions []string) ([]string, error) {
	in, args := inList(sessions)
	var accts []string
	if err := eachRow(t.ctx, t.tx, `SELECT DISTINCT account_id FROM notification_attempt WHERE machine_id = ? AND outcome IS NULL AND
		session_id IN `+in, append([]any{machine}, args...), "빠진 세션의 시도", func(r *rowSet) error {
		var a string
		if err := r.Scan(&a); err != nil {
			return err
		}
		accts = append(accts, a)
		return nil
	}); err != nil {
		return nil, err
	}
	if _, err := t.tx.ExecContext(t.ctx, `DELETE FROM device_session WHERE machine_id = ? AND session_id IN `+in,
		append([]any{machine}, args...)...); err != nil {
		return nil, fmt.Errorf("빠진 세션 관측 지우기 실패(machine=%q): %w", clip(machine, 64), err)
	}
	return accts, nil
}

// writeDeviceSession 은 관측 행 하나를 쓴다(있으면 갈아 끼운다).
func (t *Tx) writeDeviceSession(machine, session string, st judge.DeviceSessionState) error {
	if _, err := t.tx.ExecContext(t.ctx, `INSERT INTO device_session(machine_id, session_id, reg, launch_rel, attended, obs_gen, obs,
		observed_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (machine_id, session_id) DO UPDATE SET reg = excluded.reg, launch_rel = excluded.launch_rel,
			attended = excluded.attended, obs_gen = excluded.obs_gen, obs = excluded.obs, observed_at = excluded.observed_at`,
		machine, session, st.Reg, st.LaunchRel, st.Attended, st.ObsGen, st.Obs, fmtTime(st.ObservedAt)); err != nil {
		return fmt.Errorf("기기 세션 관측 쓰기 실패(machine=%q session=%q): %w", clip(machine, 64), clip(session, 64), err)
	}
	return nil
}

// MachineCC 는 카드 세션 하나의 정확한 (기기, cc) 다.
type MachineCC struct{ Machine, CC string }

// DeviceCandidateQuery 는 받는 세션 후보 읽기 하나다. Account 는 대상(받는) 계정이고, 범위는 카드 프로젝트 Project 와 그것이 멤버인
// 워크스페이스 루트의 세션, 카드 직접 키(Sessions - 띄운 · 만든 · 선점 세션 id), 카드 세션의 정확한 (기기, cc)(Pairs)의 합이다.
type DeviceCandidateQuery struct {
	Account  string
	Project  string
	Sessions []string
	Pairs    []MachineCC
}

// DeviceCandidate 는 받는 세션 후보 하나다: 세션 행(지금 값 - 프로젝트 · 기기 · cc · 하네스 · 상태), 그 세션의 계정, 기기 세션 관측(reg ·
// launch_rel · attended · 관측 열쇠 · observed_at).
type DeviceCandidate struct {
	Session model.Session
	Account string
	Obs     judge.DeviceSessionState
}

// DeviceCandidatesIn 은 계정 · 기기 경계 안의 받는 세션 후보다: 기기 세션 관측 행이 있고(그 세션의 기기 것), 세션 계정 = 대상 계정, 기기가
// 철회되지 않았고, 세션이 done 이 아니다. 그 가운데 범위(DeviceCandidateQuery)에 드는 것만 세션 id 순으로 낸다. 생존(관측 창) · 사다리
// 칸은 판정이 가른다. DoorbellCandidateMax 를 넘으면 자르지 않고 *DoorbellCandidatesOverflowError 다.
func DeviceCandidatesIn(ctx context.Context, r Reader, q DeviceCandidateQuery) ([]DeviceCandidate, error) {
	out := []DeviceCandidate{}
	if q.Account == "" {
		return out, nil
	}
	var scope []string
	var args []any
	if q.Project != "" {
		scope = append(scope, sessionProjectScope)
		args = append(args, q.Project, q.Project)
	}
	if len(q.Sessions) > 0 {
		in, a := inList(q.Sessions)
		scope = append(scope, `s.id IN `+in)
		args = append(args, a...)
	}
	for _, p := range q.Pairs {
		scope = append(scope, `(s.machine_id = ? AND s.cc_session_id = ?)`)
		args = append(args, p.Machine, p.CC)
	}
	if len(scope) == 0 {
		return out, nil
	}
	args = append([]any{q.Account, string(model.SessionDone)}, args...)
	args = append(args, DoorbellCandidateMax+1)
	err := eachRow(ctx, r, `SELECT coalesce(`+sessionAccountSQL+`, ''), `+deviceSessionStateCols+`, `+sessionColsOf("s")+`
		FROM device_session ds JOIN session s ON s.id = ds.session_id AND s.machine_id = ds.machine_id
		JOIN machine m ON m.id = ds.machine_id
		WHERE `+sessionAccountSQL+` = ? AND m.revoked_at IS NULL AND s.state <> ? AND (`+strings.Join(scope, ` OR `)+`)
		ORDER BY s.id LIMIT ?`, args, "받는 세션 후보(기기 세션)", func(rs *rowSet) error {
		var c DeviceCandidate
		var d deviceStateScan
		sess, err := scanSession(prefixScan{rs, append([]any{&c.Account}, d.dest()...)})
		if err != nil {
			return err
		}
		c.Session = sess
		if c.Obs, err = d.state(); err != nil {
			return err
		}
		out = append(out, c)
		return nil
	})
	if err != nil {
		return nil, err
	}
	if len(out) > DoorbellCandidateMax {
		return nil, &DoorbellCandidatesOverflowError{Max: DoorbellCandidateMax}
	}
	return out, nil
}

// PlanSessionsIn 은 세션 ids 가운데 세션 목록(device_session 행)에 있는 것의 생존 재료다(judge.PlanSession): 그 기기 · 관측이 오른 때 ·
// 받는 계정 account 의 후보 경계(DeviceCandidatesIn 과 같은 조건 - 세션 계정 = account · 기기 안 철회 · 세션 done 아님) 안인가. 목록에 없는
// id 는 결과에 없다(「목록에 없음」 - 판정이 withdrawn 으로 끝낸다). 계획이 후보 범위 밖으로 간 planned 시도의 세션을 잴 때 쓴다.
func PlanSessionsIn(ctx context.Context, r Reader, account string, ids []string) (map[string]judge.PlanSession, error) {
	out := map[string]judge.PlanSession{}
	if len(ids) == 0 {
		return out, nil
	}
	in, args := inList(ids)
	args = append([]any{account, string(model.SessionDone)}, args...)
	err := eachRow(ctx, r, `SELECT ds.session_id, ds.machine_id, ds.observed_at,
		coalesce(`+sessionAccountSQL+` = ?, false) AND m.revoked_at IS NULL AND s.state <> ?
		FROM device_session ds JOIN session s ON s.id = ds.session_id AND s.machine_id = ds.machine_id
		JOIN machine m ON m.id = ds.machine_id
		WHERE ds.session_id IN `+in, args, "planned 세션의 관측", func(rs *rowSet) error {
		var id, at string
		var ps judge.PlanSession
		if err := rs.Scan(&id, &ps.Machine, &at, &ps.InBounds); err != nil {
			return err
		}
		var err error
		if ps.ObservedAt, err = parseTime(at); err != nil {
			return err
		}
		out[id] = ps
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}
