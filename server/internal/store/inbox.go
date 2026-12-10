package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
)

// session_inbox: 세션이 받는 곳(Claude Code cross-session messaging 의 소켓)과 권한 모드.
//
// 보드가 소유자 동작을 세션에 초인종 한 줄로 알릴 때 이 표를 읽는다(board/README 「세션에 알림」).
// 세션 · 프로젝트 · 기계는 session 표가 정본이다: 이 표는 배달 주소만 갖고, 어느 프로젝트의 어느
// 기계 세션인지는 늘 session 과 이어 읽는다(둘째 판정을 두지 않는다).
//
// ★ 판정 축이 아니다. 「살아 있나」는 보드가 소켓에 붙어 보고 안다: 여기서 나이로 거르지 않는다
//   (signal 표 머리말의 규율과 같다: 나이를 불리언으로 만들지 않는다).

// LaunchObs 는 받는 곳을 적는 요청이 싣는 그 프로세스의 로컬 관측이다(띄운 자리 · 사람이 연 세션인가, 증분 026). 세 상태를 가른다:
//
//   - Observed 이고 칸에 값: 관측함.
//   - Observed 인데 칸이 nil: 관측 실패(명시적 「모른다」) - 그 칸은 NULL 로 적힌다.
//   - Observed 가 아님: 생략(옛 플러그인) - 같은 소켓 다시 적기면 있던 값을 두고, 소켓이 바뀌면 NULL 이다(PutInbox).
//
// Rel 은 부르는 쪽이 정규형 검사(judge.CanonicalLaunchRel)를 지난 값만 넘긴다(걸린 값은 관측 실패로 nil).
type LaunchObs struct {
	Observed bool
	Rel      *string
	Attended *bool
}

// NotCoordinatorError 는 받는 곳 적기 문(PutInbox)이 그 세션을 조정 세션으로 치지 않아 거절했다는 판정이다(judge.CoordinatorWhy).
// 아무것도 쓰지 않은 거절이다 - 그 세션 · 같은 소켓의 다른 세션의 받는 곳 행도 그대로 둔다. Why 는 judge 의 까닭 낱말이다.
// ★ 예상된 거절이라 실패 이벤트(session.inbox.fail)를 남기지 않는다(service.PutInbox). 세션의 관측이 바뀌면(다음 SessionStart)
// 같은 요청이 선다 - 멱등 표에 남기지 않는다(api 의 notReadyCodes).
type NotCoordinatorError struct {
	SessionID string
	Why       string
}

func (e *NotCoordinatorError) Error() string {
	return fmt.Sprintf("세션 %s 는 조정 세션이 아니다(%s) - 받는 곳을 적지 않았다", clip(e.SessionID, 64), e.Why)
}

// PutInbox 는 세션의 받는 곳을 적는다(있으면 고친다). mode 가 비면 있던 모드를 둔다(모르는 것으로 아는 것을 지우지 않는다).
//
// 한 기계에서 소켓 하나는 한 살아 있는 세션의 것이다. 같은 기계 · 같은 소켓의 **다른 세션** 행은
// 낡았다(소켓 경로는 프로세스 id 로 지어져 다시 쓰이고, rekey 가 실패한 /clear 는 새 카드를 연다).
// 그래서 같은 트랜잭션에서 지운다: 남겨 두면 보드가 한 소켓에 두 세션 id 로 두 번 보낸다.
//
// ★ 조정 세션 문: 같은 Tx 에서 읽은 세션 행과 **이 요청의 관측**으로 judge.CoordinatorWhy 를 재고, 아니면 *NotCoordinatorError 로
// **쓰기 전에** 거절한다. 출처는 그 세션에 받는 곳 행이 이미 있으면 기존 등록 행, 없으면 첫 등록 요청이다. attended 는 요청이 관측을
// 실었으면 그 값(관측 실패면 nil)이고, 생략이면 같은 소켓 다시 적기일 때만 행 값이다(소켓이 바뀌면 그 값은 다른 프로세스의 것이라
// nil). 갈음한 뒤의 값으로 재지 않는다 - 판정이 곧 이 요청을 받을지다. 이 문은 인가(service.CanActOnSession)를 대신하지 않는다 -
// 부르는 쪽이 먼저 잰다.
//
// ★ 관측(launch_rel · attended)을 **쓰는 자리는 여기 하나**다(세션 열기는 받아도 저장하지 않는다). 두 칸은 그 행의 소켓을 분류하는
// 관측이라 짝으로만 뜻이 있다: 소켓이 바뀌는 등록(받는 곳 행이 없거나 다른 소켓)이면 두 칸을 요청 것으로 통째 갈음하고(관측 실패 ·
// 생략은 NULL), 같은 소켓 다시 적기면 생략만 있던 값을 두고 관측 실패는 NULL 로 적는다. 그래서 같은 cc 의 다른 --resume 프로세스가
// 관측에 실패해도 앞 프로세스의 값이 새 소켓에 붙지 않고, 받는 곳을 안 적는 프로세스(무인 세션 · 열기만 한 세션)는 남의 짝을 못
// 건드린다 - 행의 소켓과 관측은 늘 한 요청(한 프로세스)이 한 Tx 에 같이 쓴 것이다.
func (t *Tx) PutInbox(sessionID, socket, mode string, obs LaunchObs, at time.Time) (model.SessionInbox, error) {
	sess, err := t.GetSession(sessionID)
	if err != nil {
		return model.SessionInbox{}, err
	}
	if strings.TrimSpace(socket) == "" {
		return model.SessionInbox{}, fmt.Errorf("세션 받는 곳의 소켓이 비었다(session_id=%q)", clip(sessionID, 64))
	}
	var cur, prev sql.NullString // 이 세션의 받는 곳 소켓 · 관측 세대(행이 없으면 NULL - session_id 가 키라 많아야 하나)
	if err := t.tx.QueryRowContext(t.ctx, `SELECT socket, seen_at FROM session_inbox WHERE session_id = ?`, sess.ID).Scan(&cur, &prev); err != nil &&
		!errors.Is(err, sql.ErrNoRows) {
		return model.SessionInbox{}, fmt.Errorf("세션 받는 곳 조회 실패(session_id=%q): %w", clip(sess.ID, 64), err)
	}
	rel, attended := obs.Rel, obs.Attended
	if !obs.Observed {
		rel, attended = nil, nil
		if cur.Valid && cur.String == socket { // 같은 소켓 다시 적기의 생략만 있던 짝을 둔다
			rel, attended = sess.LaunchRel, sess.Attended
		}
	}
	in := judge.CoordinatorInput{Source: judge.CoordFirstPut, Harness: sess.Harness, Attended: attended, HasSocket: true}
	if cur.Valid {
		in.Source = judge.CoordRegistered
	}
	if v := judge.CoordinatorWhy(in); !v.OK() {
		return model.SessionInbox{}, &NotCoordinatorError{SessionID: sess.ID, Why: v.Why}
	}
	if _, err := t.tx.ExecContext(t.ctx,
		`DELETE FROM session_inbox WHERE machine_id = ? AND socket = ? AND session_id <> ?`,
		sess.MachineID, socket, sess.ID); err != nil {
		return model.SessionInbox{}, fmt.Errorf("같은 소켓의 옛 받는 곳 지우기 실패(session_id=%q): %w", clip(sess.ID, 64), err)
	}
	seen, err := nextGeneration(atStamp(at), prev)
	if err != nil {
		return model.SessionInbox{}, err
	}
	if _, err := t.tx.ExecContext(t.ctx, `
		INSERT INTO session_inbox(session_id, machine_id, socket, mode, seen_at) VALUES (?, ?, ?, ?, ?)
		ON CONFLICT(session_id) DO UPDATE SET machine_id = excluded.machine_id, socket = excluded.socket,
		  mode = COALESCE(NULLIF(excluded.mode, ''), session_inbox.mode), seen_at = excluded.seen_at`,
		sess.ID, sess.MachineID, socket, mode, fmtTime(seen)); err != nil {
		return model.SessionInbox{}, writeErr(err, writeTarget{
			Target: TargetSession, Project: sess.Project, ID: sess.ID,
			RefHint: fmt.Sprintf("프로젝트 %s · 머신 %s", clip(sess.Project, 64), clip(sess.MachineID, 64)),
		}, "세션 받는 곳 적기 실패(session_id=%q)", clip(sess.ID, 64))
	}
	if _, err := t.setSessionLaunch(sess.ID, rel, attended); err != nil {
		return model.SessionInbox{}, err
	}
	return model.SessionInbox{SessionID: sess.ID, CCSessionID: sess.CCSessionID, Socket: socket, Mode: mode, SeenAt: seen}, nil
}

// nextGeneration 은 다시 적는 받는 곳의 관측 세대다: GREATEST(at, 이전 세대 + 1µs). 같은 세션의 두 등록이 같은 마이크로초로 잘려도
// 세대가 갈려야 옛 세대로 읽은 지우기(DropInbox)가 새 등록을 못 지운다 - 시계가 뒤로 가도 세대는 커진다. 이전 행이 없으면 at 그대로다.
// 같은 Tx(전역 쓰기 잠금) 안에서 읽은 이전 값이라 두 쓰기가 같은 세대를 못 잡는다.
func nextGeneration(at time.Time, prev sql.NullString) (time.Time, error) {
	if !prev.Valid {
		return at, nil
	}
	p, err := parseTime(prev.String)
	if err != nil {
		return time.Time{}, err
	}
	if floor := p.UTC().Truncate(time.Microsecond).Add(time.Microsecond); at.Before(floor) {
		return floor, nil
	}
	return at, nil
}

// ParseStamp 는 원장이 낸 시각 표기(model.StampLayout - 마이크로초 6자리 고정)를 정확히 그 꼴일 때만 읽는다. 고정 자리 레이아웃이라
// time.Parse 가 소수부가 정확히 6자리가 아니거나(더 길면 남은 글, 짧으면 자리 부족) 시간대가 Z 가 아니면 거절한다 - RFC3339Nano 로
// 읽으면 7자리 넘는 소수부를 받아 나노초로 들고, 저장 표기로 찍을 때 잘려 다른 세대를 지운다. 세대를 맞대는 지우기가 받은 값을 바꾸지
// 않고 쓰게 한다.
func ParseStamp(s string) (time.Time, bool) {
	t, err := time.Parse(timeLayout, s)
	return t, err == nil
}

// PutInbox 는 단발 트랜잭션이다.
func (s *Store) PutInbox(ctx context.Context, sessionID, socket, mode string, obs LaunchObs, at time.Time) (model.SessionInbox, error) {
	var out model.SessionInbox
	err := s.Tx(ctx, func(t *Tx) error {
		var e error
		out, e = t.PutInbox(sessionID, socket, mode, obs, at)
		return e
	})
	return out, err
}

// DropInbox 는 세션의 받는 곳을 지운다. **소켓이 같을 때만** 지운다: 보드가 죽은 소켓을 본 사이에
// 훅이 새 소켓을 적었으면 그 새 값은 산다. 지운 행 수(0 또는 1)를 낸다.
//
// seenAt 이 nil 이 아니면 **관측 세대**도 같을 때만 지운다(seen_at - 받는 곳을 적을 때마다 새로 찍힌다). 소켓 경로는 프로세스 id 로
// 지어져 다시 쓰이므로, 보드가 읽은 뒤 같은 세션이 같은 경로로 다시 적었으면(새 프로세스) 소켓만 맞대서는 그 새 등록을 지운다.
// 세대는 정확 일치다: 저장 해상도(마이크로초) 밖의 자리가 있는 값은 어느 행과도 같지 않다(0 행 - 받은 글의 꼴은 service 가 ParseStamp
// 로 먼저 거른다). nil 은 옛 보드(소켓만)다.
//
// ★ 단발 트랜잭션(전역 잠금)으로 지운다. 트랜잭션 밖에서 곧장 지우면, 같은 세션의 받는 곳을 적는 쓰기가
// 전역 잠금을 쥐고 아직 그 행을 안 만진 사이에 삭제가 먼저 커밋된다 - 쓰기를 한 줄로 세운 규칙의 구멍이다.
func (s *Store) DropInbox(ctx context.Context, sessionID, socket string, seenAt *time.Time) (int64, error) {
	q, args := `DELETE FROM session_inbox WHERE session_id = ? AND socket = ?`, []any{sessionID, socket}
	if seenAt != nil {
		if !seenAt.Equal(seenAt.Truncate(time.Microsecond)) {
			return 0, nil
		}
		q, args = q+` AND seen_at = ?`, append(args, fmtTime(*seenAt))
	}
	var n int64
	err := s.Tx(ctx, func(t *Tx) error {
		res, err := t.tx.ExecContext(t.ctx, q, args...)
		if err != nil {
			return fmt.Errorf("세션 받는 곳 지우기 실패(session_id=%q): %w", clip(sessionID, 64), err)
		}
		n, err = res.RowsAffected()
		return err
	})
	return n, err
}

// ListInbox 는 한 프로젝트 · 한 기계에서 받는 곳이 적힌 세션이다(닫힌 카드 done 은 뺀다).
// cc_session_id 는 session 의 **지금** 값이다: rekey 가 옮긴 뒤에도 받는 세션이 자기 id 로 알아본다.
func (s *Store) ListInbox(ctx context.Context, project, machineID string) ([]model.SessionInbox, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT i.session_id, s.cc_session_id, i.socket, i.mode, i.seen_at
		  FROM session_inbox i JOIN session s ON s.id = i.session_id
		 WHERE s.project = ? AND s.machine_id = ? AND s.state <> ?
		 ORDER BY i.session_id`, project, machineID, string(model.SessionDone))
	if err != nil {
		return nil, fmt.Errorf("세션 받는 곳 조회 실패(project=%q): %w", clip(project, 64), err)
	}
	defer rows.Close()
	out := []model.SessionInbox{}
	for rows.Next() {
		var e model.SessionInbox
		var seen string
		if err := rows.Scan(&e.SessionID, &e.CCSessionID, &e.Socket, &e.Mode, &seen); err != nil {
			return nil, fmt.Errorf("세션 받는 곳 해석 실패: %w", err)
		}
		if e.SeenAt, err = parseTime(seen); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// LegacyAsk 는 옛 등록 파일 하나의 물음이다: 그 세션의 cc 와 그 세션을 띄운 폴더(등록 파일의 project_dir).
type LegacyAsk struct {
	CC  string
	Dir string
}

// LiveSessionsOf 는 물은 옛 등록 중 그 프로젝트 · 그 기계에서 **그 폴더를 품은** 닫히지 않은 카드가 있는 cc 다.
//
// ★ 옮겨 가는 동안만 쓰는 길이다(board/README 「세션에 알림」의 「옛 등록 파일」). 옛 플러그인으로 뜬
// 세션은 받는 곳을 보드 폴더에만 적고 여기에는 안 적는다. 보드가 그 파일의 cc 와 폴더를 물으면 원장이
// 어느 것이 이 프로젝트 · 이 기계 것인지 답한다.
//
// ★ cc 만으로 답하지 않는다. 한 Claude Code 세션은 여러 프로젝트에 카드를 연다(조정 세션이 남의 프로젝트에
// MCP 로 쓰거나 작업자가 다른 저장소에서 훅을 쏜다). cc 만 보면 그 세션의 소켓이 카드를 가진 모든
// 프로젝트의 초인종을 받는다: 한 조정 세션이 남의 프로젝트 알림을 받고, 그 프로젝트 세션은 못 받았다.
// 소켓은 프로세스 하나의 것이고 그 프로세스가 뜬 폴더가 그 세션의 프로젝트다.
func (s *Store) LiveSessionsOf(ctx context.Context, project, machineID string, asks []LegacyAsk) ([]string, error) {
	return liveSessionsOf(ctx, s.db, project, machineID, asks)
}

func liveSessionsOf(ctx context.Context, q Reader, project, machineID string, asks []LegacyAsk) ([]string, error) {
	out := []string{}
	dirs := map[string][]string{}
	for _, a := range asks {
		if a.CC != "" && filepath.IsAbs(a.Dir) {
			dirs[a.CC] = append(dirs[a.CC], filepath.Clean(a.Dir))
		}
	}
	if len(dirs) == 0 {
		return out, nil
	}
	args := []any{project, machineID, string(model.SessionDone)}
	for c := range dirs {
		args = append(args, c)
	}
	marks := qmarks(len(dirs))
	rows, err := q.QueryContext(ctx, `
		SELECT DISTINCT cc_session_id, worktree FROM session
		 WHERE project = ? AND machine_id = ? AND state <> ? AND cc_session_id IN (`+marks+`)`, args...)
	if err != nil {
		return nil, fmt.Errorf("옛 등록 세션 조회 실패(project=%q): %w", clip(project, 64), err)
	}
	defer rows.Close()
	hit := map[string]bool{}
	for rows.Next() {
		var c, wt string
		if err := rows.Scan(&c, &wt); err != nil {
			return nil, fmt.Errorf("옛 등록 세션 해석 실패: %w", err)
		}
		for _, d := range dirs[c] {
			if dirWithin(d, wt) {
				hit[c] = true
			}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for c := range hit {
		out = append(out, c)
	}
	sort.Strings(out)
	return out, nil
}

// dirWithin 은 dir 가 root 와 같거나 그 아래인가다(둘 다 절대 경로, 경로 조각 단위). 순수 함수다.
func dirWithin(dir, root string) bool {
	root = filepath.Clean(root)
	if !filepath.IsAbs(root) {
		return false
	}
	return dir == root || strings.HasPrefix(dir, strings.TrimSuffix(root, string(filepath.Separator))+string(filepath.Separator))
}

// CardSessions 는 카드 하나에 직접 묶인 세션 id 다(받는 세션 사다리 ① 의 재료): 띄운 세션(item.dispatched_by) · 만든 세션
// (item.created_session) · 지금 선점한 세션. 없으면 빈 글이다.
type CardSessions struct {
	Dispatched string
	Created    string
	Claimer    string
}

// DoorbellCard 는 받는 세션 사다리가 카드 하나에서 읽는 재료다: 직접 묶인 세션(①)과 갈래 판정 재료(경로 · 고정, ②).
//
// ★ PathsErr 는 paths 칸을 해석하지 못했다는 것이다. 경로는 ② 의 갈래 재료라 그 실패는 갈래 재료 실패로 접힌다(① · ⑤ 만, degraded) -
// 손으로 고친 원장 한 행이 그 카드의 알림을 모두 막지 않게. 그때 Paths 는 nil 이고 판정에 쓰지 않는다.
//
// ★ Asker 는 열린 사람 차례(열린 카드 · judge.AskedTurnOpen)의 물은 세션이다(model.HumanTurn.Asker - 진입 기록에서). 차례 밖 카드 · 물은
// 세션 기록이 없는 차례는 nil 이고, 그 카드는 예전 사다리로 간다. 꼬리표 칸을 해석하지 못하면 차례를 모르므로 nil 이다(예전 사다리).
type DoorbellCard struct {
	Sessions CardSessions
	Paths    []string
	PathsErr error
	Pin      string
	Asker    *judge.CardSession
}

// DoorbellCardIn 은 읽는 면 q 에서 카드 (project, item) 의 DoorbellCard 를 읽는다. (project, item) 정확 일치다 - 다른 프로젝트의 같은
// 이름 카드는 다른 카드다.
//
// ★ 없음 두 가지를 가른다: 카드가 없으면 NotFoundError{NFItem}(공통 not_found 404 - 「항목 p/x 가 없다」), 선점이 없거나 반납됐으면
// 오류가 아니라 Claimer 가 빈 글이다. 선점 없음의 NFLiveClaim 을 그대로 올리면 같은 ErrNotFound 라 「카드 없음」 404 로 읽힌다.
// 그 밖의 읽기 실패는 오류다(못 읽은 것을 「없음」으로 접지 않는다).
func DoorbellCardIn(ctx context.Context, q Reader, project, itemID string) (DoorbellCard, error) {
	var out DoorbellCard
	var disp, created, pin sql.NullString
	var paths, labels, state string
	err := q.QueryRowContext(ctx, `SELECT dispatched_by, created_session, paths, subproject_pin, labels, state FROM item WHERE project = ? AND id = ?`,
		project, itemID).Scan(&disp, &created, &paths, &pin, &labels, &state)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return out, notFound(NFItem, project, itemID)
	case err != nil:
		return out, fmt.Errorf("카드 세션 조회 실패(project=%q item=%q): %w", clip(project, 64), clip(itemID, 64), err)
	}
	if err := json.Unmarshal([]byte(paths), &out.Paths); err != nil {
		out.Paths, out.PathsErr = nil, fmt.Errorf("항목 paths 해석 실패(id=%q): %w", clip(itemID, 64), err)
	}
	out.Sessions.Dispatched, out.Sessions.Created, out.Pin = str(disp), str(created), str(pin)
	var ls []string
	if state == string(model.ItemOpen) && json.Unmarshal([]byte(labels), &ls) == nil && judge.AskedTurnOpen(ls) {
		turn, err := humanTurnOf(ctx, q, project, itemID)
		if err != nil {
			return DoorbellCard{}, err
		}
		if a := turn.Asker; a != nil {
			out.Asker = &judge.CardSession{ID: a.Session, Machine: a.Machine, CC: a.CC}
		}
	}
	c, err := liveClaim(ctx, q, project, itemID)
	switch {
	case err == nil:
		out.Sessions.Claimer = c.SessionID
	case !errors.Is(err, ErrNotFound): // 선점 없음 · 반납됨은 NFClaim · NFLiveClaim - 카드 없음이 아니다
		return DoorbellCard{}, err
	}
	return out, nil
}

// CardSessionKeysIn 은 카드 세션 id 들의 원장 행 열쇠(id · 기계 · cc)다(세션 행의 상태 무관 - 닫힌 세션이 띄운 카드라도 같은 cc 의
// 지금 받는 곳은 ① 의 보조 키다). 빈 id 는 건너뛰고, 원장에 없는 id 는 결과에 없다(오류가 아니다). 결과는 id 순이다.
func CardSessionKeysIn(ctx context.Context, q Reader, ids []string) ([]judge.CardSession, error) {
	var args []any
	seen := map[string]bool{}
	for _, id := range ids {
		if id != "" && !seen[id] {
			seen[id] = true
			args = append(args, id)
		}
	}
	out := []judge.CardSession{}
	if len(args) == 0 {
		return out, nil
	}
	marks := qmarks(len(args))
	err := eachRow(ctx, q, `SELECT id, machine_id, cc_session_id FROM session WHERE id IN (`+marks+`) ORDER BY id`, args, "카드 세션 열쇠",
		func(r *rowSet) error {
			var k judge.CardSession
			if err := r.Scan(&k.ID, &k.Machine, &k.CC); err != nil {
				return err
			}
			out = append(out, k)
			return nil
		})
	return out, err
}

// sessionColsOf 는 세션 칸 목록(sessionColList)의 칸마다 표 별칭을 붙여 이은 목록이다(받는 곳 표와 이을 때 machine_id 가 겹친다).
func sessionColsOf(alias string) string {
	cols := make([]string, len(sessionColList))
	for i, c := range sessionColList {
		cols[i] = alias + "." + c
	}
	return strings.Join(cols, ", ")
}

// DoorbellCandidate 는 받는 세션 사다리의 후보 하나다: 받는 곳 행과 그 세션 행(지금 값).
type DoorbellCandidate struct {
	Inbox   model.SessionInbox
	Session model.Session
}

// DoorbellCandidateMax 는 받는 세션 후보 읽기 한 번의 행 상한이다. 후보는 한 기계 · 프로젝트 둘(P · 루트) · 카드 세션 cc 몇 개로 좁힌
// 범위라 소켓 수 만큼이고, 이 상한을 넘는 것은 정리 안 된 받는 곳이 쌓였다는 뜻이다.
const DoorbellCandidateMax = 256

// DoorbellCandidatesOverflowError 는 받는 세션 후보가 DoorbellCandidateMax 를 넘었다는 오류다. 잘라서 낸 사다리는 「안 보임」을
// 「없음」으로 접는 것이라(뒤 칸 후보가 잘려 빈 칸이 확정처럼 보인다) 빈 사다리 대신 이 오류를 낸다(API 500 too_many_candidates).
type DoorbellCandidatesOverflowError struct{ Max int }

func (e *DoorbellCandidatesOverflowError) Error() string {
	return fmt.Sprintf("받는 세션 후보가 %d 개를 넘는다 - 닫히지 않은 받는 곳이 쌓였다", e.Max)
}

// DoorbellCandidatesIn 은 기계 machineID 에서 받는 곳이 적힌 닫히지 않은(done 아님) 세션 가운데 사다리가 볼 수 있는 것만이다: 카드
// 프로젝트 project 의 것(②③⑤), project 가 멤버인 워크스페이스 루트의 것(④), 카드 세션의 cc(ccs, ① - 다른 프로젝트일 수 있다).
// 무관한 프로젝트의 받는 곳은 읽지 않는다 - 카드 하나를 읽는 비용이 그 기계에 쌓인 받는 곳 전체에 비례하지 않게. 세션 id 순이다.
// 조정 세션 거르기는 판정(judge.DoorbellLadder)이 한다. DoorbellCandidateMax 를 넘으면 *DoorbellCandidatesOverflowError 다.
func DoorbellCandidatesIn(ctx context.Context, q Reader, machineID, project string, ccs []string) ([]DoorbellCandidate, error) {
	return inboxCandidates(ctx, q, &machineID, project, ccs)
}

// CoordinatorCandidatesIn 은 DoorbellCandidatesIn 과 같은 후보를 **모든 기계**에서 읽는다(ccs 는 카드 세션의 cc - 기계를 안 가리므로
// 모든 카드 세션의 것, 프로젝트 몫 · 갈래 줄이면 없다). 서버 보드가 조정 세션 줄(진행 화면 · 칸반 갈래 머리)과 카드 상세의 「알림이
// 갈 칸」을 그릴 때만 쓴다 - 초인종(받는 세션 사다리)은 U-NOTIFY 전까지 보드가 도는 기계의 후보만 본다(DoorbellCandidatesIn). 상한 ·
// 순서 · 넘침 오류는 같다.
func CoordinatorCandidatesIn(ctx context.Context, q Reader, project string, ccs []string) ([]DoorbellCandidate, error) {
	return inboxCandidates(ctx, q, nil, project, ccs)
}

// inboxCandidates 는 두 후보 읽기의 한 질의다. machineID 가 nil 이면 기계로 거르지 않는다(부르는 자리 둘이 이름으로 가른다).
func inboxCandidates(ctx context.Context, q Reader, machineID *string, project string, ccs []string) ([]DoorbellCandidate, error) {
	where, args := `s.state <> ?`, []any{string(model.SessionDone)}
	if machineID != nil {
		where, args = `s.machine_id = ? AND `+where, append([]any{*machineID}, args...)
	}
	args = append(args, project, project)
	scope := sessionProjectScope
	if len(ccs) > 0 {
		scope += ` OR s.cc_session_id IN (` + qmarks(len(ccs)) + `)`
		for _, c := range ccs {
			args = append(args, c)
		}
	}
	args = append(args, DoorbellCandidateMax+1)
	out := []DoorbellCandidate{}
	err := eachRow(ctx, q, `
		SELECT i.socket, i.mode, i.seen_at, `+sessionColsOf("s")+`
		  FROM session_inbox i JOIN session s ON s.id = i.session_id
		 WHERE `+where+` AND (`+scope+`)
		 ORDER BY i.session_id
		 LIMIT ?`, args, "받는 세션 후보",
		func(r *rowSet) error {
			var c DoorbellCandidate
			var seen string
			sess, err := scanSession(prefixScan{r, []any{&c.Inbox.Socket, &c.Inbox.Mode, &seen}})
			if err != nil {
				return err
			}
			if c.Inbox.SeenAt, err = parseTime(seen); err != nil {
				return err
			}
			c.Session = sess
			c.Inbox.SessionID, c.Inbox.CCSessionID = sess.ID, sess.CCSessionID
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

// sessionProjectScope 는 세션 s 가 프로젝트(인자 둘 - 같은 프로젝트 이름)의 것이거나 그 프로젝트가 멤버인 워크스페이스 루트의 것인가다 -
// 받는 세션 후보(옛 등록 · 기기 세션)의 프로젝트 범위 하나.
const sessionProjectScope = `s.project = ? OR s.project IN (SELECT root_project FROM project_member WHERE member_project = ?)`

// prefixScan 은 앞 칸 몇 개를 먼저 받고 나머지를 scanSession 에 넘기는 Scan 이음매다.
type prefixScan struct {
	r    *rowSet
	head []any
}

func (p prefixScan) Scan(dest ...any) error { return p.r.Scan(append(p.head, dest...)...) }

// LiveSessionsIn 은 읽는 면 q(ReadTx 스냅숏)에서 읽는 LiveSessionsOf 다 - 받는 세션 사다리가 옛 등록 답을 같은 스냅숏으로 낸다.
func LiveSessionsIn(ctx context.Context, q Reader, project, machineID string, asks []LegacyAsk) ([]string, error) {
	return liveSessionsOf(ctx, q, project, machineID, asks)
}

// OwnerAccountIn 은 읽는 면 q 에서 읽은 소유자 계정이다(OwnerAccount 의 스냅숏 판).
func OwnerAccountIn(ctx context.Context, q Reader) (string, error) { return ownerAccount(ctx, q) }
