package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/nulesc"
)

// D 계층 — 세션·워크스페이스·신호·발자국·ref·변경집합.
//
// 이 계층에는 "죽었다"를 쓰는 함수가 없다. 신호의 나이를 숫자로 낼 뿐이다 —
// 불리언을 만드는 순간 그것이 회수·회피·탈락 셋의 상류가 되고, 그 판정은 실측에서 두 번 틀렸다.

// ─────────────────────────────────────────────────────────────────────────────
// session
// ─────────────────────────────────────────────────────────────────────────────

// OpenSession 은 3중키(machine_id, worktree, cc_session_id)로 세션을 upsert 한다.
//
// 같은 3중키면 **기존 행을 그대로 돌려준다**(재개 경로). 아니면 새 ULID 로 만든다.
// 워크트리 경로만 키로 쓰면 안 된다 — 경로는 규율상 재사용되고(지우고 다시 만든다),
// 그러면 옛 세션 행과 합쳐진다. 그리고 이 함수 어디에도 접두 일치가 없으므로
// 조상 트리의 등록을 물려받는 것이 원리적으로 불가능하다.
//
// 두 번째 반환값 created 는 "새로 만들었나"다. 재개와 신규를 호출부가 구분해야
// 배너 문구가 달라지는데, 세션 구조체만 보면 그 구분이 불가능하다.
//
// label 은 표시 전용이라 재개 때 최신 선언이 이긴다. 그리고 **state 가 done 이면 active 로
// 되살린다** — 여는 것은 관측이고, 사실이 앞선 판정을 이겨야 하기 때문이다(아래 ★ 참고).
// 그 둘 말고 다른 컬럼은 건드리지 않는다 — 재개는 관측이지 재선언이 아니다.
// at 은 **개시 시각**이다. 영값이면 지금이다(Beat·Touch 와 같은 문법).
//
// ★ 이 값이 화면 축이라 주입을 받는다. ①은 카드마다 `열림 N` 을 찍고, 창 판정
// (ListLive)도 이 컬럼 하나로 완결된다 — 저장층이 실시계를 찍으면 시험이 화면과 다른
// 좌표계를 재게 되어 그 두 축이 원리적으로 검증되지 않는다. 재개 경로는 이 값을
// 안 쓴다(재개는 관측이지 재선언이 아니다 — opened_at 을 갱신하면 "언제부터 열려
// 있었나"가 통째로 사라진다).
func (t *Tx) OpenSession(project, machineID, worktree, ccSessionID, label string, at time.Time) (model.Session, bool, error) {
	return t.OpenSessionAs(project, machineID, worktree, ccSessionID, label, "", at)
}

// OpenSessionAs 는 **선언된 하네스와 함께** 세션을 연다.
//
// OpenSession 이 이것의 얇은 껍데기인 이유는 mcpsrv 의 ResolveIdentity/ResolveIdentityAs
// 와 같다 — 같은 판정을 두 벌로 만들면 반드시 어긋나므로 본체는 하나다. 그래서 기존
// 호출부(legacy 적용·훅·CLI)가 하나도 안 깨진다.
//
// ★ harness 가 비면 「미상」이고, **그때 기존 값을 지우지 않는다**(아래 병합 규칙).
func (t *Tx) OpenSessionAs(project, machineID, worktree, ccSessionID, label, harness string, at time.Time) (model.Session, bool, error) {
	harness = strings.TrimSpace(harness)
	if project == "" || machineID == "" || worktree == "" || ccSessionID == "" {
		return model.Session{}, false, fmt.Errorf(
			"세션 3중키와 프로젝트는 전부 필요하다(project=%q machine=%q worktree=%q cc_session=%q)",
			clip(project, 64), clip(machineID, 64), clip(worktree, 200), clip(ccSessionID, 64))
	}
	existing, err := sessionByTriple(t.ctx, t.tx, machineID, worktree, ccSessionID)
	switch {
	case err == nil:
		if label != "" && !nulesc.Same(label, existing.Label) { // 원장의 꼴로 맞댄다(amendChanged 의 ★)
			if _, err := t.tx.ExecContext(t.ctx,
				`UPDATE session SET label = ? WHERE id = ?`, label, existing.ID); err != nil {
				return model.Session{}, false, fmt.Errorf("세션 label 갱신 실패(id=%q): %w", existing.ID, err)
			}
			existing.Label = label
		}
		// ★ 하네스 병합 — **선언은 덮어쓰고, 미선언은 기존 값을 안 지운다.**
		//
		// 미선언이 지우게 두면 codex 카드의 하네스가 다음 신호 한 번에 사라진다:
		// 지금 함대는 Claude 쪽 설치물이 --harness 를 아직 안 싣는 상태로 돌아가고,
		// 그 소실은 어느 화면에도 안 뜬다. 관측이 늘어난 것만 기록하고, 관측이
		// 없는 것으로 있던 관측을 지우지 않는다.
		if harness != "" && harness != existing.Harness {
			if _, err := t.tx.ExecContext(t.ctx,
				`UPDATE session SET harness = ? WHERE id = ?`, harness, existing.ID); err != nil {
				return model.Session{}, false, fmt.Errorf("세션 harness 갱신 실패(id=%q): %w", existing.ID, err)
			}
			existing.Harness = harness
		}
		// ★ 닫힌 카드를 다시 열면 **살아난다.** 이 자리가 없으면 닫기를 넣는 순간
		// 살아서 일하는 세션이 보드에서 사라진다 — 종료 훅이 닫은 카드를 같은 cc 로 다시
		// 열면(재개 - `--resume`) 그 카드를 이어 쓰는데, 그때 state 가 done 이면 ListLive 가
		// 그것을 통째로 뺀다. 이 도구가 이미 두 번 겪은 오판이다(board.go 머리말). /clear 는
		// 이 자리가 아니다 - /clear 뒤의 대화는 새 cc 라 새 카드로 연다.
		//
		// ★ **되살리기만 한다. 죽이지 않는다.** 그래서 done 일 때만 손댄다:
		// blocked 는 사람이 사유와 함께 남긴 판단이라 여는 것이 조용히 지우면 안 되고,
		// active 는 이미 맞다.
		if existing.State == model.SessionDone {
			if _, err := t.tx.ExecContext(t.ctx,
				`UPDATE session SET state = ? WHERE id = ?`,
				string(model.SessionActive), existing.ID); err != nil {
				return model.Session{}, false, fmt.Errorf("세션 되살리기 실패(id=%q): %w", existing.ID, err)
			}
			existing.State = model.SessionActive
		}
		return existing, false, nil
	case errors.Is(err, ErrNotFound):
		// 새 행이다 - cc 상한은 새로 쓰는 값에만 건다(이미 있는 행의 재개는 위에서 길이와 무관하게 이어진다 - keylimit.go 의 ★).
		if err := sessionCCRefusal(ccSessionID); err != nil {
			return model.Session{}, false, err
		}
	default:
		return model.Session{}, false, err
	}

	s := model.Session{
		ID:          NewID(),
		Project:     project,
		MachineID:   machineID,
		Worktree:    worktree,
		CCSessionID: ccSessionID,
		Label:       label,
		State:       model.SessionActive,
		OpenedAt:    atStamp(at),
		Harness:     harness,
	}
	// UNIQUE 위반은 그대로 올린다. 여기 오는 유일한 경로는 위 조회 이후 남이 같은
	// 3중키를 넣은 것인데, 이 트랜잭션은 BEGIN IMMEDIATE 라 그 창이 없다.
	if _, err := t.tx.ExecContext(t.ctx, `
		INSERT INTO session(id, project, machine_id, worktree, cc_session_id, label, state, blocked_why, opened_at, harness, account_id)
		VALUES (?, ?, ?, ?, ?, ?, ?, NULL, ?, ?, ?)`,
		s.ID, s.Project, s.MachineID, s.Worktree, s.CCSessionID, nullStr(s.Label),
		string(s.State), fmtTime(s.OpenedAt), nullStr(s.Harness), t.author()); err != nil {
		return model.Session{}, false, writeErr(err, writeTarget{
			Target: TargetSession, Project: project, ID: s.ID,
			RefHint: fmt.Sprintf("프로젝트 %s · 머신 %s", clip(project, 64), clip(machineID, 64)),
		}, "세션 등록 실패(project=%q machine=%q worktree=%q)",
			clip(project, 64), clip(machineID, 64), clip(worktree, 200))
	}
	return s, true, nil
}

// MarkLaunched 는 세션 id 의 띄움 기록(증분 030 - launched_at · launched_rel · launched_attended)을 덮는다. 없는 세션은 ErrNotFound 다.
//
// ★ 부르는 자리는 세션 열기(service 의 OpenSession) 하나이고, 그 요청이 띄움 관측(attended - claude 의 SessionStart 훅만 싣는다)을
// 실었을 때만이다. 열기와 같은 Tx 라 성공한 열기 · 재개만 남는다(열기가 되감기면 이 기록도 없다). 받는 곳 소켓 등록 · 신호 · 관측 없는
// 열기(MCP · CLI)는 띄움이 아니다 - 그 자리는 이 함수를 부르지 않는다.
// ★ rel 은 부르는 쪽이 정규형 검사(judge.CanonicalLaunchRel)를 지난 값만 넘긴다(아니면 nil - 「모른다」). 증분 030 의 CHECK 가 마지막 방어다.
// ★ 같은 Tx 에 그 순간 그 행의 대화(기계, cc)의 띄움 관측(하네스 · attended)을 고정한다(logLaunched - 증분 041 의 conversation_launch) - 칸은
// 행마다 마지막 하나라 rekey 뒤 어느 대화의 관측인지 잃는다. 물은 대화의 자격(turnSession)은 그 대화의 관측을 읽는다.
func (t *Tx) MarkLaunched(id string, rel *string, attended bool, at time.Time) error {
	res, err := t.tx.ExecContext(t.ctx, `UPDATE session SET launched_at = ?, launched_rel = ?, launched_attended = ? WHERE id = ?`,
		fmtTime(atStamp(at)), rel, attended, id)
	if err != nil {
		return fmt.Errorf("세션 띄움 기록 실패(id=%q): %w", clip(id, 64), err)
	}
	if err := affectedOne(res, NFSession, "", id); err != nil {
		return err
	}
	return t.logLaunched(id, attended, atStamp(at))
}

// boolPtrOf 는 NULL 을 nil 로, 값을 포인터로 낸다(ptrOf 의 boolean 짝).
func boolPtrOf(nb sql.NullBool) *bool {
	if !nb.Valid {
		return nil
	}
	v := nb.Bool
	return &v
}

// OpenSession 은 단발 트랜잭션으로 감싼 것이다.
func (s *Store) OpenSession(ctx context.Context, project, machineID, worktree, ccSessionID, label string, at time.Time) (model.Session, bool, error) {
	return s.OpenSessionAs(ctx, project, machineID, worktree, ccSessionID, label, "", at)
}

// OpenSessionAs 는 선언된 하네스와 함께 여는 단발 트랜잭션이다.
func (s *Store) OpenSessionAs(ctx context.Context, project, machineID, worktree, ccSessionID, label, harness string, at time.Time) (model.Session, bool, error) {
	var out model.Session
	var created bool
	err := s.Tx(ctx, func(t *Tx) error {
		var e error
		out, created, e = t.OpenSessionAs(project, machineID, worktree, ccSessionID, label, harness, at)
		return e
	})
	return out, created, err
}

// sessionCols 는 세션 행의 업무 칸 목록이다. 원장(backup.go 의 sessionLedgerCols)이 이 뒤에 계정 칸을 잇는다 - 칸을 더하면 Scan ·
// 원장 DTO · 되쓰기 인자가 같이 바뀐다(TestLedgerColumnListsMatchTheSchema 가 스키마와 맞댄다).
var sessionCols = strings.Join(sessionColList, ", ")

// sessionColList 는 sessionCols 의 칸 이름 하나하나다(정본) - 별칭을 붙여 이을 자리(sessionColsOf)가 글을 쪼개지 않고 이 목록을 쓴다.
var sessionColList = []string{"id", "project", "machine_id", "worktree", "cc_session_id", "label", "state", "blocked_why", "opened_at",
	"harness", "launch_rel", "attended"}

func scanSession(sc interface{ Scan(...any) error }) (model.Session, error) {
	var s model.Session
	var label, why, harness, launch sql.NullString
	var attended sql.NullBool
	var opened, state string
	if err := sc.Scan(&s.ID, &s.Project, &s.MachineID, &s.Worktree, &s.CCSessionID,
		&label, &state, &why, &opened, &harness, &launch, &attended); err != nil {
		return s, err
	}
	s.Label, s.BlockedWhy, s.Harness = str(label), str(why), str(harness)
	s.LaunchRel, s.Attended = ptrOf(launch), boolPtrOf(attended)
	s.State = model.SessionState(state)
	var err error
	if s.OpenedAt, err = parseTime(opened); err != nil {
		return s, err
	}
	return s, nil
}

// sessionByTriple 은 3중키 조회 **한 벌**이다 — getProject·getSession 과 같은 꼴이다.
//
// ★ 두 벌이면 안 되는 이유가 이 조회에는 특히 강하다. 이것을 부르는 자리는 둘인데
// 서로 반대 방향이다: OpenSession 은 "없으면 만든다"(upsert), FindSession 은
// "없어도 안 만든다"(훅 복구 갈래). **둘이 같은 질문에 다른 답을 하면** 복구가
// "없다"고 판단한 자리에 upsert 가 "있다"를 만들거나 그 반대가 된다 — 빈 카드가
// 다시 생기거나, 있는 카드를 못 찾는다.
//
// 3중키 의미가 바뀔 자리도 이미 예고돼 있다: worktree 표기 정규화(Windows),
// `AND project = ?` 추가(한 머신에서 워크트리가 겹칠 때). 그때 고칠 자리는 여기 하나다.
func sessionByTriple(ctx context.Context, q dbtx, machineID, worktree, ccSessionID string) (model.Session, error) {
	row := q.QueryRowContext(ctx,
		`SELECT `+sessionCols+` FROM session
		 WHERE machine_id = ? AND worktree = ? AND cc_session_id = ?`,
		machineID, worktree, ccSessionID)
	s, err := scanSession(row)
	if errors.Is(err, sql.ErrNoRows) {
		return s, notFoundNote(NFSession, "3중키(머신·워크트리·cc 세션)에 해당하는")
	}
	if err != nil {
		return s, fmt.Errorf("세션 3중키 조회 실패(machine=%q worktree=%q): %w",
			clip(machineID, 64), clip(worktree, 200), err)
	}
	return s, nil
}

// FindSession 은 3중키로 세션을 찾는다. **없으면 만들지 않는다.**
//
// OpenSession 과 이 함수의 차이가 이 항목의 전부다 — 저쪽은 upsert 라 행이 없으면
// 만든다. 훅의 복구 갈래가 "옛 cc 의 카드를 찾는" 용도로 그것을 부르고 있었고,
// 카드가 없고 rekey 가 거절되는 갈래에서 **빈 카드 한 장을 남겼다.**
func (s *Store) FindSession(ctx context.Context, machineID, worktree, ccSessionID string) (model.Session, error) {
	return sessionByTriple(ctx, s.db, machineID, worktree, ccSessionID)
}

// FindSession 은 트랜잭션 안에서 3중키로 찾는다. getProject/GetProject 와 같은 dbtx 짝이다.
//
// ★ 왜 Tx 판이 필요한가: service.OpenSession 이 **프로젝트 자동 등록을 하기 전에** 이 조회를
// 해야 하는데, 그 둘은 같은 트랜잭션이어야 한다. 밖에서 읽으면 읽은 뒤 등록 사이에 남이
// 세션을 만들 수 있고, 그러면 이 조회가 막으려던 고아 프로젝트가 그 창으로 다시 생긴다.
func (t *Tx) FindSession(machineID, worktree, ccSessionID string) (model.Session, error) {
	return sessionByTriple(t.ctx, t.tx, machineID, worktree, ccSessionID)
}

// SessionWorktreesOf 는 machine_id 가 machines 중 하나인 세션이 열렸던 워크트리마다 가장 최근 세션의 프로젝트와 시각이다(최근 먼저,
// 많아야 limit 개). 읽기만 한다. machines 가 비면 빈 목록이다 - 「아무 기기」로 넓히지 않는다.
func (s *Store) SessionWorktreesOf(ctx context.Context, machines []string, limit int) ([]model.SeenWorktree, error) {
	var ids []any
	for _, m := range machines {
		if m = strings.TrimSpace(m); m != "" {
			ids = append(ids, m)
		}
	}
	if len(ids) == 0 {
		return []model.SeenWorktree{}, nil
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT worktree, project, opened_at FROM session WHERE machine_id IN (`+qmarks(len(ids))+`) ORDER BY opened_at DESC, id`, ids...)
	if err != nil {
		return nil, fmt.Errorf("기기 워크트리 조회 실패: %w", err)
	}
	defer rows.Close()
	out := []model.SeenWorktree{}
	seen := map[string]bool{}
	for rows.Next() {
		var w model.SeenWorktree
		var opened string
		if err := rows.Scan(&w.Worktree, &w.Project, &opened); err != nil {
			return nil, fmt.Errorf("기기 워크트리 행 해석 실패: %w", err)
		}
		if seen[w.Worktree] || len(out) >= limit {
			continue
		}
		if w.LastOpened, err = parseTime(opened); err != nil {
			return nil, err
		}
		seen[w.Worktree] = true
		out = append(out, w)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("기기 워크트리 조회 순회 실패: %w", err)
	}
	return out, nil
}

// DivergentSessions 는 **같은 대화(cc_session_id)인데 project 나 machine 이 다른** 세션을 낸다.
//
// ★ 키를 바꾸지 않는다. 세션 정체는 (machine, worktree, cc) 3중키 그대로이고, 이 조회는
// 판정이 아니라 **관측**이다 — 갈렸다는 사실을 말할 자리를 만드는 것이 전부다.
// 갈렸을 때 조용히 합치면 워크트리 축의 보증(조상 트리 등록을 안 물려받는다)이 무너진다.
//
// ★ 이 조회를 받는 인덱스가 없다(session_by_project 는 (project,state), UNIQUE 는 machine 선두).
// 지금 이 표는 수십 행 규모라 전수 주사가 무해하고, 부르는 자리도 **세션이 새로 만들어질 때
// 한 번**뿐이다(재개 경로는 안 탄다). 표가 커지면 cc_session_id 인덱스를 먼저 봐라.
//
// 열린 순서로 내고 같은 시각이면 id 순이다 - 시각만으로는 순서가 안 정해지고 엔진마다 갈린다.
func (t *Tx) DivergentSessions(ccSessionID, project, machineID string) ([]model.Session, error) {
	rows, err := t.tx.QueryContext(t.ctx,
		`SELECT `+sessionCols+` FROM session
		 WHERE cc_session_id = ? AND (project <> ? OR machine_id <> ?)
		 ORDER BY opened_at, id`, ccSessionID, project, machineID)
	if err != nil {
		return nil, fmt.Errorf("정체 갈림 조회 실패(cc_session=%q): %w", clip(ccSessionID, 64), err)
	}
	defer rows.Close()
	var out []model.Session
	for rows.Next() {
		s, err := scanSession(rows)
		if err != nil {
			return nil, fmt.Errorf("정체 갈림 행 해석 실패: %w", err)
		}
		out = append(out, s)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("정체 갈림 조회 순회 실패: %w", err)
	}
	return out, nil
}

func getSession(ctx context.Context, q dbtx, id string) (model.Session, error) {
	row := q.QueryRowContext(ctx, `SELECT `+sessionCols+` FROM session WHERE id = ?`, id)
	s, err := scanSession(row)
	if errors.Is(err, sql.ErrNoRows) {
		return s, notFound(NFSession, "", id)
	}
	if err != nil {
		return s, fmt.Errorf("세션 조회 실패(session_id=%q): %w", clip(id, 64), err)
	}
	return s, nil
}

// GetSession 은 세션 하나를 읽는다.
func (s *Store) GetSession(ctx context.Context, id string) (model.Session, error) {
	return getSession(ctx, s.db, id)
}

// GetSession 은 트랜잭션 안에서 읽는다.
func (t *Tx) GetSession(id string) (model.Session, error) { return getSession(t.ctx, t.tx, id) }

// ValidateSessionState 는 상태 전이 인자가 성립하는지 본다.
//
// 스키마의 CHECK 가 최후 방어이지 1차 방어가 아니다. 여기서 거절해야
// 호출부가 "왜 안 됐나"를 그 자리에서 안다 — DB 제약 위반 문구는 사유를 말하지 않는다.
// 사유 문자열을 돌려주는 이유는 공허한 단정(막혔다고만 쓰고 왜인지 안 남기는 것)을 막기 위해서다.
func ValidateSessionState(state model.SessionState, why string) error {
	switch state {
	case model.SessionActive, model.SessionPaused, model.SessionDone:
		return nil
	case model.SessionBlocked:
		if why == "" {
			return errors.New("state=blocked 에는 사유가 필수다 — 막혔다고만 쓰고 왜인지 안 남기면 다음 세션이 같은 조사를 처음부터 다시 한다")
		}
		return nil
	default:
		return fmt.Errorf("알 수 없는 세션 상태 %q (active|paused|blocked|done 중 하나여야 한다)", clip(string(state), 32))
	}
}

// SetState 는 세션 상태를 바꾼다. blocked 면 사유가 필수다.
func (t *Tx) SetSessionState(id string, state model.SessionState, why string) error {
	if err := ValidateSessionState(state, why); err != nil {
		return err
	}
	res, err := t.tx.ExecContext(t.ctx,
		`UPDATE session SET state = ?, blocked_why = ? WHERE id = ?`,
		string(state), nullStr(why), id)
	if err != nil {
		return fmt.Errorf("세션 상태 갱신 실패(session_id=%q state=%q): %w", clip(id, 64), state, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("세션 상태 갱신 결과 확인 실패(session_id=%q): %w", clip(id, 64), err)
	}
	if n == 0 {
		return notFound(NFSession, "", id)
	}
	return nil
}

// SetSessionState 는 단발 트랜잭션으로 감싼 것이다.
func (s *Store) SetSessionState(ctx context.Context, id string, state model.SessionState, why string) error {
	return s.Tx(ctx, func(t *Tx) error { return t.SetSessionState(id, state, why) })
}

// EventSessionCloseWorktreeGone 은 워크트리가 사라진 카드를 서버가 닫을 때 남기는 event kind 다.
//
// ★ store 가 소유한다. 이 kind 의 행은 **CloseSessionWhoseWorktreeIsGone 이 같은 트랜잭션
// 안에서만** 쓴다 — 그래서 행이 있다는 것이 곧 그 닫기가 커밋됐다는 뜻이고, 같은 함수의
// UPDATE 가 그 존재를 한도(카드당 한 번)로 읽는다. `session.state`(fd close·SessionEnd 가
// PATCH 로 남기는 것)와 다른 kind 라 사람이 닫은 것과 서버가 닫은 것이 원장에서 갈린다.
const EventSessionCloseWorktreeGone = "session.close.worktree_gone"

// CloseSessionWhoseWorktreeIsGone 은 카드를 done 으로 내리고 **같은 트랜잭션 안에서** 원장 행을
// 쓴다. 내렸으면 true, 조건이 안 서서 안 내렸으면 false 다(오류가 아니다).
//
// 조건은 넷이고 **UPDATE 한 문장 안에** 둔다:
//
//	state = active                              — blocked·paused·done 은 안 건드린다
//	풀리지 않은 선점 0건                          — 닫힌 카드는 ListLive 에서 빠져 선점이 안 보인다
//	mcp 신호가 없다                              — MCP 카드는 되살릴 길이 없다(judge.MayCloseGoneCard 와 같은 조건)
//	이 kind 의 원장 행이 없다(카드당 한 번)        — 되살아난 카드는 다시 안 닫는다
//
// ★ 판정(judge.MayCloseGoneCard · PriorAutoCloseAllows)은 스냅숏을 보고, 그 읽기와 이 쓰기 사이에
// 사람이 blocked 를 걸거나 · 세션이 항목을 집거나 · **다른 파생이 먼저 닫고 늦게 온 훅이 되살릴**
// 수 있다. 마지막 모양이 워크트리를 지운 직후 여러 세션의 훅이 한꺼번에 보드를 치는 순간이고,
// 이 쓰기는 BEGIN IMMEDIATE 로 잠금을 기다리므로(최대 busy_timeout) 그 창이 실제로 열린다.
// 조건을 읽고 나서 쓰면 그 사이가 또 창이다 — 한 문장이면 창이 없다.
//
// ★★ mcp 신호 조건은 state·선점과 **같은 이유로** 여기 다시 선다(2026-09-18) — 그전에는 judge 쪽
// 스냅숏에만 있어 한 층이었다. 스냅숏을 읽는 시점과 이 UPDATE 사이에 그 세션의 **첫**
// `Beat(model.SignalMCP)` 가 끼면(`mcpsrv.callTool` 은 `ensureSession` 뒤에 별도로 신호를 찍는다),
// 판정은 "신호 없음"을 보고 OK 를 냈는데 쓰기 시점엔 이미 신호가 있는 카드가 된다. 이 조건이
// 없으면 그 늦은 UPDATE 가 신호를 무시하고 되살릴 수 없는 카드를 닫는다 — signal 표는
// PK(session_id, kind) 라 종류당 upsert 이므로(schema.sql) "신호가 한 번이라도 있었나"를
// EXISTS 하나로 묻는다.
//
// ★★ **원장 행을 Tx.LogEvent(예약)로 안 쓰는 이유 — 이 저장소의 관례에서 일부러 벗어난다.**
// 예약 이벤트는 커밋 **뒤에** 별도 커넥션으로 흐르고, 롤백돼도 흐르며, 그 INSERT 가 실패하면
// WARN 한 줄로 삼켜진다(store.go 의 flushDeferred · event.go 의 LogEvent). 감사 원장에는 그게
// 맞다 — "무엇을 시도했다 실패했나"가 남아야 하니까. 그런데 이 행은 감사 기록이면서 **상태
// 전이의 가드로 읽힌다.** 예약으로 쓰면 ① UPDATE 는 커밋됐는데 행이 없는 순간·경우가 생겨
// 한도가 풀리고 "원장에 남긴다"가 깨지며, ② 롤백된 시도도 행을 남겨 닫지 않은 카드가 이미
// 닫혔다고 읽힌다. **가드로 읽히는 행은 전이와 원자적이어야 한다.** 그래서 같은 트랜잭션에서
// 직접 INSERT 하고, 그 INSERT 가 실패하면 전이도 롤백된다.
//
// payload 의 `tx` 는 store 가 찍는다(TxOutcomeKey) — 이 행은 커밋될 때만 존재하므로 언제나
// committed 다. 호출자가 같은 키를 실어도 덮는다.
//
// ★ state 만 바꾼다. blocked_why 를 안 건드리는 이유: 되살리기(Tx.OpenSession)는 state 만
// active 로 돌리므로, 여기서 사유 칸에 무엇을 적으면 되살아난 카드에 옛 닫기 사유가 남는다.
func (t *Tx) CloseSessionWhoseWorktreeIsGone(id, project string, payload map[string]any) (bool, error) {
	res, err := t.tx.ExecContext(t.ctx, `
		UPDATE session SET state = ?
		WHERE id = ? AND state = ?
		  AND NOT EXISTS (SELECT 1 FROM claim c
		                  WHERE c.session_id = session.id AND c.released_at IS NULL)
		  AND NOT EXISTS (SELECT 1 FROM signal g
		                  WHERE g.session_id = session.id AND g.kind = ?)
		  AND NOT EXISTS (SELECT 1 FROM event e
		                  WHERE e.session_id = session.id AND e.kind = ?)`,
		string(model.SessionDone), id, string(model.SessionActive), string(model.SignalMCP), EventSessionCloseWorktreeGone)
	if err != nil {
		return false, fmt.Errorf("세션 조건부 닫기 실패(session_id=%q): %w", clip(id, 64), err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("세션 조건부 닫기 결과 확인 실패(session_id=%q): %w", clip(id, 64), err)
	}
	if n != 1 {
		return false, nil // 조건이 안 섰다 — 원장에도 아무것도 안 남긴다
	}
	body := make(map[string]any, len(payload)+1)
	for k, v := range payload {
		body[k] = v
	}
	body[TxOutcomeKey] = TxCommitted
	buf, err := json.Marshal(body)
	if err != nil {
		return false, fmt.Errorf("자동 닫기 원장 payload 직렬화 실패(session_id=%q): %w", clip(id, 64), err)
	}
	if err := t.insertEvent(time.Now(), project, id, EventSessionCloseWorktreeGone, string(buf)); err != nil {
		// ★ 돌려주면 호출부의 Tx 가 롤백되고 위 UPDATE 도 같이 사라진다 — 기록 없는 닫기를 안 남긴다.
		return false, fmt.Errorf("자동 닫기 원장 기록 실패(session_id=%q): %w", clip(id, 64), err)
	}
	return true, nil
}

// Rekey 는 카드의 cc_session_id 만 갈아끼운다 - **검사 없는 원시 쓰기**다. 서비스는 RekeyChecked(보유물 셈 · 인가가 같은 잠금 안)만 부른다.
//
// ★ 선점 · 판단 · 발자국 · 자원이 전부 session(id) 를 참조하므로 이 한 줄로 카드가 든 것이 통째로 새 cc 의 대화 것이 된다 - 그래서
// 무언가 든 카드는 옮기지 않는다(RekeyChecked). 지금 훅은 이 길을 부르지 않는다(/clear 는 언제나 새 카드다). 남은 호출자는 옛 linux 훅이다.
//
// 빈 cc 를 거절한다 — 정체가 사라진 카드는 3중키에서 다른 빈 카드와 충돌하고,
// 그 카드가 쥔 선점은 아무도 회수할 수 없다.
func (t *Tx) Rekey(id, ccSessionID string) (model.Session, error) {
	cc := strings.TrimSpace(ccSessionID)
	if cc == "" {
		return model.Session{}, fmt.Errorf("cc_session_id 가 비었다 — 정체 없는 카드를 만들 수 없다")
	}
	// cc 상한은 다른 값으로 바꿀 때만 건다 - 지금과 같은 cc 의 rekey 는 새 값이 아니다(keylimit.go 의 ★). 행이 없으면 아래 UPDATE 가 404 다.
	if len(cc) > SessionCCMaxBytes {
		var cur string
		switch err := t.tx.QueryRowContext(t.ctx, `SELECT cc_session_id FROM session WHERE id = ?`, id).Scan(&cur); {
		case errors.Is(err, sql.ErrNoRows):
		case err != nil:
			return model.Session{}, fmt.Errorf("세션 cc 조회 실패(session=%s): %w", clip(id, 64), err)
		}
		if cur != cc {
			if err := sessionCCRefusal(cc); err != nil {
				return model.Session{}, err
			}
		}
	}
	res, err := t.tx.ExecContext(t.ctx,
		`UPDATE session SET cc_session_id = ? WHERE id = ?`, cc, id)
	if err != nil {
		return model.Session{}, writeErr(err, writeTarget{Target: TargetSession, ID: id},
			"세션 cc 갈아끼우기 실패(session=%s cc=%s)", clip(id, 64), clip(cc, 64))
	}
	if err := affectedOne(res, NFSession, "", id); err != nil {
		return model.Session{}, err
	}
	s, err := t.GetSession(id)
	if err != nil {
		return model.Session{}, err
	}
	// ★ 이벤트를 남긴다. 카드의 cc 가 조용히 바뀌면 나중에 아무도 원인에 도달 못 한다 —
	// 이 기능을 만들기 위해 /proc 을 뒤져야 했던 것이 정확히 그 이유였다.
	// Tx 안에서는 Tx.LogEvent 다. Store.LogEvent 는 별도 연결이라 여기서 부르면 교착한다.
	t.LogEvent("session.rekey", s.Project, s.ID, map[string]any{"cc_session_id": cc})
	return s, nil
}

// CodeRekeyHoldsWork 는 무언가 든 카드의 rekey 거절 코드다(409, CardHoldsWorkError).
const CodeRekeyHoldsWork = "rekey_holds_work"

// CardHolds 는 카드 하나가 지금 든 보유물이다 - 살아 있는 선점 · 레인(자원 점유) · 랜딩 줄 행. **모든 프로젝트**의 것이다(멤버 ·
// 형제 프로젝트의 선점 · 레인도 그 카드의 것이다).
type CardHolds struct {
	Claims []model.ItemRef // 살아 있는 선점(released_at 없음)
	Lanes  []model.ItemRef // 살아 있는 자원 점유 - Item 칸이 자원 이름이다
	Queue  []string        // 살아 있는 랜딩 줄 행의 프로젝트
}

// Empty 는 아무것도 안 들었는가다.
func (h CardHolds) Empty() bool { return len(h.Claims) == 0 && len(h.Lanes) == 0 && len(h.Queue) == 0 }

// CardHoldsWorkError 는 보유물을 든 카드를 rekey 하려 한 것이다(409 rekey_holds_work). 아무것도 쓰기 전의 거절이다.
type CardHoldsWorkError struct {
	SessionID string
	Holds     CardHolds
}

func (e *CardHoldsWorkError) Error() string {
	return fmt.Sprintf("세션 %s 는 선점 %d건 · 레인 %d건 · 랜딩 줄 %d건을 들고 있어 다른 대화로 옮기지 않는다(선점 %s · 레인 %s · 줄 %s)",
		clip(e.SessionID, 64), len(e.Holds.Claims), len(e.Holds.Lanes), len(e.Holds.Queue),
		clip(fmt.Sprint(e.Holds.Claims), 200), clip(fmt.Sprint(e.Holds.Lanes), 200), clip(fmt.Sprint(e.Holds.Queue), 120))
}

// CodeSessionHoldsWork 는 무언가 든 카드를 「비었을 때만 닫기」(service.CloseIdle)로 닫으려 한 거절 코드다(409, SessionHoldsWorkError).
const CodeSessionHoldsWork = "session_holds_work"

// SessionHoldsWorkError 는 레인 · 줄 행(선점은 SessionHoldsClaimsError 가 먼저 낸다)을 든 카드를 비었을 때만 닫기로 닫으려 한 것이다. 아무것도
// 쓰기 전의 거절이다 - 그 카드는 열린 채 남아 보드에서 점유자로 보인다.
type SessionHoldsWorkError struct {
	SessionID string
	Holds     CardHolds
}

func (e *SessionHoldsWorkError) Error() string {
	return fmt.Sprintf("세션 %s 는 선점 %d건 · 레인 %d건 · 랜딩 줄 %d건을 들고 있어 닫지 않는다(레인 %s · 줄 %s)",
		clip(e.SessionID, 64), len(e.Holds.Claims), len(e.Holds.Lanes), len(e.Holds.Queue),
		clip(fmt.Sprint(e.Holds.Lanes), 200), clip(fmt.Sprint(e.Holds.Queue), 120))
}

// CardHolds 는 카드 sessionID 가 지금 든 보유물을 이 Tx(쓰기 잠금) 안에서 읽는다. 읽기 오류는 오류다(못 읽은 것을 「빈 카드」로 접지
// 않는다 - 부른 쓰기 전체가 되감긴다).
//
// ★ 레인 · 줄 행 질의는 살아 있는 행만 담는 부분 색인(resource_one_holder · landing_queue_one_live_per_session)을 훑어 세션으로 거른다 -
// 살아 있는 행 수에 비례하고 쌓인 이력에는 비례하지 않는다(session_rekey_plan_test.go). 선점 질의는 살아 있는 선점의 세션 색인
// (claim_live_by_session - 증분 046)을 탄다(conversation_visit_test.go 의 계획 시험). 부르는 쪽은 옛 훅의 rekey 와 /clear 의 비었을 때만 닫기(service.CloseIdle)다.
func (t *Tx) CardHolds(sessionID string) (CardHolds, error) {
	var h CardHolds
	if err := eachRow(t.ctx, t.tx, cardClaimsQuery, []any{sessionID}, "카드의 선점", func(rs *rowSet) error {
		var r model.ItemRef
		if err := rs.Scan(&r.Project, &r.Item); err != nil {
			return err
		}
		h.Claims = append(h.Claims, r)
		return nil
	}); err != nil {
		return CardHolds{}, err
	}
	if err := eachRow(t.ctx, t.tx, cardLanesQuery, []any{sessionID}, "카드의 레인", func(rs *rowSet) error {
		var r model.ItemRef
		if err := rs.Scan(&r.Project, &r.Item); err != nil {
			return err
		}
		h.Lanes = append(h.Lanes, r)
		return nil
	}); err != nil {
		return CardHolds{}, err
	}
	if err := eachRow(t.ctx, t.tx, cardQueueQuery, []any{sessionID}, "카드의 랜딩 줄", func(rs *rowSet) error {
		var p string
		if err := rs.Scan(&p); err != nil {
			return err
		}
		h.Queue = append(h.Queue, p)
		return nil
	}); err != nil {
		return CardHolds{}, err
	}
	return h, nil
}

// 카드 보유물 질의 셋이다(CardHolds). 시험이 같은 문장의 계획을 잰다.
const (
	cardClaimsQuery = `SELECT project, item_id FROM claim WHERE session_id = ? AND released_at IS NULL ORDER BY project, item_id`
	cardLanesQuery  = `SELECT project, resource FROM resource_hold WHERE session_id = ? AND released_at IS NULL ORDER BY project, resource`
	cardQueueQuery  = `SELECT project FROM landing_queue WHERE session_id = ? AND left_at IS NULL ORDER BY project`
)

// RekeyWrite 는 검사를 거치는 rekey 요청이다(RekeyChecked).
type RekeyWrite struct {
	SessionID string
	CC        string
	// Actor 는 요청 주체다 - 잠금 안에서 다시 잰다(RequireActor - 철회 · 끄기는 auth.ErrActorGone).
	Actor Actor
	// SessionPermit 은 카드 인가다(service 는 CanActOnSession 을 꽂는다). nil 이면 거절한다(닫힌 쪽).
	SessionPermit func(now auth.Principal, sess model.Session) error
	At            time.Time
}

// RekeyChecked 는 카드 하나의 cc 를 옮기되, 지금 주체 · 카드 인가 · 보유물 셈 · UPDATE 를 **이 Tx(쓰기 잠금) 하나에서** 한다.
//
// ★ 무언가 든 카드(선점 · 레인 · 줄 행 - 모든 프로젝트)는 옮기지 않는다(CardHoldsWorkError, 원장 변화 0). 카드의 cc 를 바꾸면 그 카드가
// 든 것이 통째로 다른 대화의 것이 된다 - 남의 대화의 선점을 푸는 길은 사람 회수뿐이다(설계 「/clear 는 새 카드」). 셈과 UPDATE 사이에
// pick · 줄 서기가 끼지 못하게 한 잠금 안에서 잰다 - 잠금 밖에서 센 값으로 옮기면 그 사이 생긴 선점이 함께 넘어간다.
//
// ★ rekey 는 대화 · 창의 다른 기록(띄움 · 신호 · 창 · 방문)을 쓰지 않는다 - 빈 카드를 옮겨도 새 cc 는 옛 cc 의 이력을 물려받지 않는다.
func (t *Tx) RekeyChecked(w RekeyWrite) (model.Session, error) {
	at := w.At
	if at.IsZero() {
		at = time.Now()
	}
	now, err := t.RequireActor(w.Actor, at)
	if err != nil {
		return model.Session{}, err
	}
	if w.SessionPermit == nil {
		return model.Session{}, errors.New("카드 인가(SessionPermit)가 없는 rekey 다")
	}
	sess, err := t.GetSession(w.SessionID)
	if err != nil {
		return model.Session{}, err
	}
	if err := w.SessionPermit(now, sess); err != nil {
		return model.Session{}, err
	}
	holds, err := t.CardHolds(sess.ID)
	if err != nil {
		return model.Session{}, err
	}
	if !holds.Empty() {
		return model.Session{}, &CardHoldsWorkError{SessionID: sess.ID, Holds: holds}
	}
	return t.Rekey(sess.ID, w.CC)
}

// Rekey 는 Tx.Rekey 의 단독 실행 짝이다.
//
// ★ 검사 없는 원시 쓰기다 - 서비스는 이것을 부르지 않는다(RekeyChecked). 시험이 옛 판(옛 훅의 rekey)이 남긴 원장 꼴을 만들 때 쓴다.
func (s *Store) Rekey(ctx context.Context, id, ccSessionID string) (model.Session, error) {
	var out model.Session
	err := s.Tx(ctx, func(t *Tx) error {
		var err error
		out, err = t.Rekey(id, ccSessionID)
		return err
	})
	return out, err
}

// ListLive 는 since 이후에 신호가 있거나 그 뒤에 열린 세션을 낸다.
//
// ★ 이 함수는 "죽었다"를 판정하지 않는다. 자르는 지점은 **호출자가 준 since** 이고,
// 결과에는 각 신호의 시각이 그대로 실린다. 나이를 숫자로만 내는 것이 §4 의 요구다.
//
// HasFootprint 를 함께 채우는 이유: 커밋도 편집도 안 하는 세션(조사·판정만)은
// 경로 축에서 아무도 안 막는데, **안 막는다는 사실이 화면에 있어야** 한다.
// 침묵하면 "겹침 없음"과 "이 축을 안 본다"가 구분되지 않는다.
//
// ★ **세션 수와 무관한 질의 수(4번)다(2026-11-23).** 앞 판은 세션마다 신호 · 발자국 · 선점을
// 따로 물었다(1+3N). 지금은 세션 목록 하나와 세 축을 같은 거름의 하위 질의로 한 번씩 묻는다
// (loadViews). 창 밖 세션은 이것으로 세지 않는다, SummarizeOutside 가 SQL 로 센다.
func (s *Store) ListLive(ctx context.Context, project string, since time.Time) ([]model.SessionView, error) {
	cut := fmtTime(since)
	// 네 질의를 읽기 트랜잭션 하나(ReadTx)에서 묻는다. 세 축의 하위 질의는 거름을 다시 평가하므로, 따로
	// 물으면 그 사이 끝난 세션이 목록에는 있고 축에는 없을 수 있다. 한 트랜잭션은 한 스냅숏을 본다.
	var out []model.SessionView
	err := s.ReadTx(ctx, func(q Reader) error {
		var err error
		out, err = loadViews(ctx, q, liveSessionFilter, []any{project, cut, cut})
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("살아 있는 세션 조회 실패(project=%q): %w", clip(project, 64), err)
	}
	return out, nil
}

// loadViews 는 거름(filter, 인자 args)에 걸린 세션을 신호 · 발자국 · 선점과 함께 opened_at 내림차순으로
// 낸다(같은 시각이면 id 내림차순 - 시각만으로는 순서가 안 정해지고 엔진마다 갈린다). 질의는 넷(세션 목록, 세 축)이고 세 축은 같은 거름의 하위 질의다. 결과가 없으면 빈 조각이다.
//
// ★ ListLive 와 SummarizeOutside 의 선점자가 **같은 적재**를 쓴다. 두 벌이면 한쪽 축만 고친 순간
// 창 안 카드와 창 밖 선점 줄이 다른 조건으로 갈린다.
func loadViews(ctx context.Context, tx Reader, filter string, args []any) ([]model.SessionView, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT `+sessionCols+` FROM session s
		WHERE `+filter+`
		ORDER BY s.opened_at DESC, s.id DESC`, args...)
	if err != nil {
		return nil, fmt.Errorf("세션 목록 조회 실패: %w", err)
	}
	defer rows.Close()

	var out []model.SessionView
	at := map[string]int{} // 세션 id → out 의 자리
	for rows.Next() {
		sess, err := scanSession(rows)
		if err != nil {
			return nil, fmt.Errorf("세션 행 해석 실패: %w", err)
		}
		at[sess.ID] = len(out)
		// 신호가 없는 세션도 빈 맵이다(Signals 와 같은 모양, nil 과 「없음」을 안 가른다).
		out = append(out, model.SessionView{Session: sess, Signals: map[model.SignalKind]time.Time{}})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("세션 목록 순회 실패: %w", err)
	}
	if len(out) == 0 {
		return out, nil
	}

	ids := `SELECT s.id FROM session s WHERE ` + filter
	if err := eachRow(ctx, tx, `SELECT session_id, kind, at FROM signal WHERE session_id IN (`+ids+`)`, args,
		"신호", func(r *rowSet) error {
			var id, kind, ts string
			if err := r.Scan(&id, &kind, &ts); err != nil {
				return err
			}
			t, err := parseTime(ts)
			if err != nil {
				return err
			}
			if i, ok := at[id]; ok {
				out[i].Signals[model.SignalKind(kind)] = t
			}
			return nil
		}); err != nil {
		return nil, err
	}
	if err := eachRow(ctx, tx, `SELECT DISTINCT session_id, path FROM footprint WHERE session_id IN (`+ids+`) ORDER BY session_id, path`, args,
		"발자국 경로", func(r *rowSet) error {
			var id, p string
			if err := r.Scan(&id, &p); err != nil {
				return err
			}
			if i, ok := at[id]; ok {
				out[i].Paths = append(out[i].Paths, p)
			}
			return nil
		}); err != nil {
		return nil, err
	}
	if err := eachRow(ctx, tx, `SELECT session_id, item_id FROM claim WHERE released_at IS NULL AND session_id IN (`+ids+`) ORDER BY session_id, item_id`, args,
		"선점 목록", func(r *rowSet) error {
			var id, item string
			if err := r.Scan(&id, &item); err != nil {
				return err
			}
			if i, ok := at[id]; ok {
				out[i].Claims = append(out[i].Claims, item)
			}
			return nil
		}); err != nil {
		return nil, err
	}
	// Branch·BranchSHA·AheadMain·LastNote 는 git 리더와 J 계층이 채우는 축이라
	// 여기서 비워 둔다. 0값과 "안 봤다"를 뭉개지 않으려면 채우는 쪽이 하나여야 한다.
	for i := range out {
		out[i].HasFootprint = len(out[i].Paths) > 0
	}
	return out, nil
}

// liveSessionFilter 는 ListLive 의 거름이다(인자: project, since, since). 세션 목록과 세 축의
// 하위 질의가 **같은 문장**을 쓴다, 두 벌이면 한쪽만 고친 순간 축이 다른 세션 집합을 본다.
//
// 두 조각(끝나지 않은 세션 · 창 안)으로 지어 창 밖 거름(outsideSessionFilter)과 나눠 쓴다.
// 창 밖은 「끝나지 않았고 창 안이 아니다」라서, 창 안 조건을 따로 적으면 보드의 카드와
// 창 밖 건수가 다른 판정으로 갈린다.
const liveSessionFilter = openSessionCond + ` AND ` + inWindowCond

// outsideSessionFilter 는 SummarizeOutside 의 거름이다(인자: project, since, since). 끝나지 않았는데
// since 뒤로 열리지도 신호를 내지도 않은 세션, 곧 같은 since 의 ListLive 에서 빠지는 세션이다.
// opened_at 은 NOT NULL 이고 EXISTS 는 0 · 1 이라 NOT 이 NULL 로 새지 않는다.
const outsideSessionFilter = openSessionCond + ` AND NOT ` + inWindowCond

// outsideClaimFilter 는 창 밖인데 풀리지 않은 선점을 든 세션이다(인자: outsideSessionFilter 와 같다).
//
// claim 에는 session_id 색인이 없다. 세션마다 EXISTS 로 물으면 claim 표를 세션 수만큼 훑는다
// (실측 1295 세션에 0.13초, 적재 질의 넷이 써서 0.5초). 풀리지 않은 선점 목록을 한 번 지어 IN 으로 건다.
const outsideClaimFilter = outsideSessionFilter +
	` AND s.id IN (SELECT session_id FROM claim WHERE released_at IS NULL)`

// openSessionCond 는 프로젝트의 끝나지 않은 세션이다(인자: project).
const openSessionCond = `s.project = ? AND s.state <> 'done'`

// inWindowCond 는 since 뒤로 열렸거나 신호를 낸 세션이다(인자: since, since).
const inWindowCond = `(s.opened_at >= ?
		       OR EXISTS (SELECT 1 FROM signal g WHERE g.session_id = s.id AND g.at >= ?))`

// OutsideSummary 는 창 밖 세션의 요약이다. 보드는 창 밖을 카드로 안 그리고 건수 · 가장 오래된
// 마지막 신호 · 선점을 든 세션만 말한다.
type OutsideSummary struct {
	// Count 는 창 밖 세션 수다.
	Count int
	// Oldest 는 창 밖 세션마다의 마지막 신호 중 가장 이른 것이다. 신호가 있는 창 밖 세션이
	// 없으면 0값이다(언제 봤는지 답할 재료가 없다).
	Oldest time.Time
	// Claimed 는 풀리지 않은 선점을 든 창 밖 세션이다. ListLive 와 같은 적재(loadViews)라
	// 신호 · 발자국 · 선점이 다 찬다. git 파생(브랜치 등)은 비어 있다.
	Claimed []model.SessionView
}

// SummarizeOutside 는 since 의 창 밖 세션을 센다.
//
// ★ 보드는 창 밖 건수를 세려고 ListLive(since=0) 로 끝나지 않은 세션 전부를 신호 · 발자국 ·
// 선점까지 실어 와 Go 에서 창 안 카드를 뺐다(큰 프로젝트는 1300개 가까이). 쓰는 것은 건수와
// 위 두 값뿐이라 여기서 SQL 로 센다, 행을 싣는 것은 선점자뿐이다.
// 질의는 건수 · 마지막 신호 한 문장에, 창 밖이 있으면 선점자 목록 하나, 선점자가 있으면 세 축이
// 더 붙어 많아야 다섯이다. 읽기 트랜잭션 하나에서 묻는다(ListLive 와 같은 까닭, 한 스냅숏).
func (s *Store) SummarizeOutside(ctx context.Context, project string, since time.Time) (OutsideSummary, error) {
	cut := fmtTime(since)
	args := []any{project, cut, cut}
	var out OutsideSummary
	err := s.ReadTx(ctx, func(tx Reader) error {
		var err error
		out, err = summarizeOutside(ctx, tx, project, args)
		return err
	})
	return out, err
}

// summarizeOutside 는 SummarizeOutside 의 본체다. 읽기 트랜잭션 하나(ReadTx) 안에서 돈다.
func summarizeOutside(ctx context.Context, tx Reader, project string, args []any) (OutsideSummary, error) {
	var out OutsideSummary
	var err error
	// 시각은 고정 폭 UTC 문자열이라(fmtTime) 글자 순서가 시간 순서다, 거름의 g.at >= ? 와 같은 전제.
	// 세션마다 마지막 신호(MAX)를 내고 그중 가장 이른 것(MIN)을 고른다. 신호 없는 세션은 NULL 이라 빠진다.
	var oldest sql.NullString
	if err := tx.QueryRowContext(ctx, `
		SELECT COUNT(*), MIN((SELECT MAX(g.at) FROM signal g WHERE g.session_id = s.id))
		FROM session s WHERE `+outsideSessionFilter, args...).Scan(&out.Count, &oldest); err != nil {
		return out, fmt.Errorf("창 밖 세션 수 조회 실패(project=%q): %w", clip(project, 64), err)
	}
	if out.Count == 0 {
		return out, nil
	}
	if oldest.Valid {
		if out.Oldest, err = parseTime(oldest.String); err != nil {
			return out, err
		}
	}
	if out.Claimed, err = loadViews(ctx, tx, outsideClaimFilter, args); err != nil {
		return out, fmt.Errorf("창 밖 선점 세션 조회 실패(project=%q): %w", clip(project, 64), err)
	}
	if len(out.Claimed) == 0 {
		out.Claimed = nil // 앞 판처럼 「없음」은 nil 이다(JSON omitempty)
	}
	return out, nil
}

// eachRow 는 질의 하나의 행마다 fn 을 부른다. what 은 오류 문구의 대상 이름이다.
func eachRow(ctx context.Context, db Reader, query string, args []any, what string, fn func(*rowSet) error) error {
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("%s 조회 실패: %w", what, err)
	}
	defer rows.Close()
	for rows.Next() {
		if err := fn(rows); err != nil {
			return fmt.Errorf("%s 행 처리 실패: %w", what, err)
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("%s 순회 실패: %w", what, err)
	}
	return nil
}

// ListSessions 는 프로젝트의 **모든** 세션을 상태와 무관하게 낸다.
//
// ListLive 와 나란히 두는 이유: 되쓰기는 끝난 세션 카드까지 되돌려야 한다.
// ListLive 는 `state <> 'done'` 이고 신호 나이로도 거르므로, 되쓰기가 그것을 쓰면
// 끝난 카드가 통째로 사라진다 — 게시판과 달리 이관 산출물은 이력이 자산이다.
func (s *Store) ListSessions(ctx context.Context, project string) ([]model.Session, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+sessionCols+` FROM session WHERE project = ? ORDER BY opened_at, id`, project)
	if err != nil {
		return nil, fmt.Errorf("세션 전수 조회 실패(project=%q): %w", clip(project, 64), err)
	}
	defer rows.Close()

	var out []model.Session
	for rows.Next() {
		sess, err := scanSession(rows)
		if err != nil {
			return nil, fmt.Errorf("세션 행 해석 실패: %w", err)
		}
		out = append(out, sess)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("세션 목록 순회 실패: %w", err)
	}
	return out, nil
}

// LastSessionAt 은 이 프로젝트에서 마지막으로 열린 세션의 시각이다. 없으면 제로값이다.
//
// ★ 이 조회의 유일한 소비자는 웹 화면의 보관된 프로젝트 줄이다(page.go 의
// archivedSessionAges) — 보관해 둔 것이 다시 돌기 시작하면 그 사실을 사람이 보고
// 풀어야 한다. 그래서 "마지막으로 세션이 **열린** 시각"이지 "마지막 신호 시각"이
// 아니다 — 신호(session_signal)는 세션 하나에 매인 값이라 프로젝트 단위로 묶으려면
// 조인이 하나 더 필요하고, 이 화면이 묻는 질문("다시 붙은 사람이 있나")에는
// 세션이 열린 사실 하나로 이미 충분하다.
func (s *Store) LastSessionAt(ctx context.Context, project string) (time.Time, error) {
	var at sql.NullString
	err := s.db.QueryRowContext(ctx,
		`SELECT max(opened_at) FROM session WHERE project = ?`, project).Scan(&at)
	if err != nil {
		return time.Time{}, fmt.Errorf("마지막 세션 조회 실패(project=%q): %w", clip(project, 64), err)
	}
	if !at.Valid || strings.TrimSpace(at.String) == "" {
		return time.Time{}, nil
	}
	return parseTime(at.String)
}

// ─────────────────────────────────────────────────────────────────────────────
// session_workspace
// ─────────────────────────────────────────────────────────────────────────────

// AddWorkspace 는 세션이 만지는 작업 트리 하나를 붙인다.
// 한 세션이 코드 레포와 문서 레포를 함께 만지는 실무를 담는다 — 단수 project 필드로는 못 담는다.
//
// ─── 이 표는 지금 **쓰기만 있다.** 왜 그런지, 그리고 무엇을 근거로 쓰면 안 되는지 ───
//
// 실측(2026-08-04, 전수 grep):
//
//   - ListWorkspaces 의 비시험 호출자가 **0건**이다. 아무도 안 읽는다.
//   - 실제로 도는 유일한 writer 는 OpenSession 이 넣는 primary 하나이고,
//     그 Path 는 in.Worktree — 즉 **session.worktree 와 같은 값**이다.
//   - 부(副) 워크스페이스를 넣는 표면(POST /api/v1/sessions/{id}/workspaces)은 있지만
//     **그것을 치는 클라이언트가 하나도 없다**(cmd/fd 에도 mcpsrv 에도 없다).
//
// 그래서 지금 이 표에는 **세션 행이 이미 갖고 있지 않은 값이 한 건도 들어 있지 않다.**
//
// ★ **여기서 나오는 오판 하나를 미리 막는다.** 조회 키(3중키)에서 worktree 축을 빼자는
// 안을 기각할 때 "워크트리 축은 session_workspace 가 이미 갖고 있다"가 근거로 쓰였다.
// 그 문장은 **저장에만 참이고 표시에는 거짓이다** — 읽는 코드가 없으므로 카드·보드·겹침
// 어디에도 그 축이 나타나지 않는다. 게다가 위에서 보듯 담긴 값도 새롭지 않다.
// 이 표를 근거로 세션 키에서 worktree 를 빼면 그 축은 **아무 데서도 복구되지 않는다.**
//
// 이 표를 안 지운 이유: 표면(POST …/workspaces)과 스키마가 이미 있고, 한 세션이 여러 트리를
// 만지는 실무가 실재한다. 지우면 그 표면이 갈 곳을 잃는다. 다만 **읽는 쪽이 생기기 전까지는
// 근거로 쓰지 마라.** 지금 참인 상태는 시험이 지킨다 —
// internal/service 의 TestWorkspaceTableHoldsNothingNewYet.
func (t *Tx) AddWorkspace(w model.Workspace) error {
	primary := 0
	if w.IsPrimary {
		primary = 1
	}
	_, err := t.tx.ExecContext(t.ctx, `
		INSERT INTO session_workspace(session_id, project, path, is_primary)
		VALUES (?, ?, ?, ?)
		ON CONFLICT(session_id, path) DO UPDATE SET
		  project = excluded.project, is_primary = excluded.is_primary`,
		w.SessionID, w.Project, w.Path, primary)
	if err != nil {
		return writeErr(err, writeTarget{
			Target: TargetSessionWorkspace, Project: w.Project, ID: w.SessionID,
			RefHint: fmt.Sprintf("세션 %s · 프로젝트 %s", clip(w.SessionID, 64), clip(w.Project, 64)),
		}, "워크스페이스 등록 실패(session_id=%q path=%q)",
			clip(w.SessionID, 64), clip(w.Path, 200))
	}
	return nil
}

// AddWorkspace 는 단발 트랜잭션으로 감싼 것이다.
func (s *Store) AddWorkspace(ctx context.Context, w model.Workspace) error {
	return s.Tx(ctx, func(t *Tx) error { return t.AddWorkspace(w) })
}

// ListWorkspaces 는 세션이 붙인 작업 트리를 낸다.
//
// ★ **비시험 호출자가 0건이다**(2026-08-04 실측). 지우지 않고 두는 이유와, 이 표를
// "워크트리 축은 이미 있다"의 근거로 쓰면 안 되는 이유는 AddWorkspace 주석에 있다.
func (s *Store) ListWorkspaces(ctx context.Context, sessionID string) ([]model.Workspace, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT session_id, project, path, is_primary FROM session_workspace
		 WHERE session_id = ? ORDER BY is_primary DESC, path`, sessionID)
	if err != nil {
		return nil, fmt.Errorf("워크스페이스 조회 실패(session_id=%q): %w", clip(sessionID, 64), err)
	}
	defer rows.Close()

	var out []model.Workspace
	for rows.Next() {
		var w model.Workspace
		var primary int
		if err := rows.Scan(&w.SessionID, &w.Project, &w.Path, &primary); err != nil {
			return nil, fmt.Errorf("워크스페이스 행 해석 실패: %w", err)
		}
		w.IsPrimary = primary != 0
		out = append(out, w)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("워크스페이스 목록 순회 실패: %w", err)
	}
	return out, nil
}

// ─────────────────────────────────────────────────────────────────────────────
// signal
// ─────────────────────────────────────────────────────────────────────────────

// Beat 는 kind 별 최신 시각을 upsert 한다.
//
// ★ 시각을 **뒤로 되돌리지 않는다**. 훅은 비동기라 순서가 뒤집혀 도착할 수 있고,
// 뒤늦게 온 옛 비트가 최신 시각을 덮으면 살아 있는 세션이 남에게 낡은 것으로 보인다.
// 기존 도구에서 정확히 그 모양의 사고가 났다(419분 무갱신으로 표시된 세션이 실제로는 17초 전).
//
// ★ prompt · tool · mcp 신호는 같은 Tx 에서 그 세션 행의 지금 대화(기계, cc)의 관측(conversation_seen.signal_at)에도 남는다
// (seeConversation - 물은 차례 관문의 생존 재료). commit · push 는 워크트리의 일이라 안 남긴다. 그 대화의 열린 방문에는 활동 시각을, 창을
// 떠난 뒤의 신호면 방문에 순번도 남긴다(noteSignal).
func (t *Tx) Beat(sessionID string, kind model.SignalKind, at time.Time) error {
	_, err := t.BeatAs(sessionID, "", kind, at)
	return err
}

// BeatAs 는 Beat 에 신호를 낸 대화 cc 를 댄 것이다(MCP 의 도구 호출 신호 - 그 호출이 시작 때 확정한 (카드, cc) 쌍의 cc). cc 가 비지 않으면
// 대화 관측 · 방문 쪽 기록(seeConversationAs · noteSignal)을 카드 행의 지금 cc 가 아니라 그 대화로 적는다 - 빈 카드가 다른 대화로 옮겨진(rekey)
// 뒤 도착한 옛 대화의 늦은 신호가 새 대화의 것으로 적히지 않게. 기계는 늘 카드 행의 것이고(인가는 부르는 쪽이 그 카드로 잰다), 비면 Beat 와
// 같다(옛 클라이언트 · 훅 신호는 지금대로 카드 행의 지금 cc).
//
// ★ 댄 cc 는 그 카드의 기계가 아는 대화여야 한다(conversationOnMachine - 그 기계의 세션 행 · 대화 관측 · 방문 어느 하나에 있음). 모르는
// 대화면(같은 기기 주체가 지어낸 값 · 고장 난 클라이언트) 신호 행만 적고 대화 쪽 기록은 건너뛴 뒤 unknown 이 참이다(부르는 쪽이 경고 로그를
// 남긴다). 카드 행의 지금 cc 로 접지 않는다 - 접으면 모르는 대화의 신호가 지금 대화의 생존 증거가 된다. 기계는 카드 행의 것이라 남의
// 기기 · 계정의 대화에는 닿지 못한다.
func (t *Tx) BeatAs(sessionID, cc string, kind model.SignalKind, at time.Time) (unknown bool, err error) {
	if at.IsZero() {
		at = nowStamp()
	}
	_, err = t.tx.ExecContext(t.ctx, `
		INSERT INTO signal(session_id, kind, at) VALUES (?, ?, ?)
		ON CONFLICT(session_id, kind) DO UPDATE SET at = excluded.at
		WHERE excluded.at > signal.at`,
		sessionID, string(kind), fmtTime(at))
	if err != nil {
		return false, writeErr(err, writeTarget{
			Target: TargetSignal, ID: sessionID,
			RefHint: "세션 " + clip(sessionID, 64),
		}, "신호 기록 실패(session_id=%q kind=%q)",
			clip(sessionID, 64), clip(string(kind), 32))
	}
	if !signalSeesConversation(kind) {
		return false, nil
	}
	if cc != "" {
		known, err := t.conversationOfCard(sessionID, cc)
		if err != nil || !known {
			return err == nil, err
		}
	}
	if err := t.seeConversationAs(sessionID, cc, seenSignal, at); err != nil {
		return false, err
	}
	// 같은 신호가 그 대화의 방문에도 비친다 - 열린 방문의 활동 시각(정리 기준)과, 창을 떠난 뒤 낸 신호면 순번(넘겨받기의 holder_signaled
	// 재료, 증분 046).
	return false, t.noteSignal(sessionID, cc, at)
}

// conversationOnMachineQuery 는 기계의 대화 하나를 원장이 아나다: 그 기계의 세션 행(지금 cc) · 대화 관측 · 방문 가운데 하나에 있다. 셋 다
// (machine_id, cc_session_id) 앞머리 색인을 탄다(session_by_conversation · conversation_seen 기본 열쇠 · conversation_visit_by_cc).
const conversationOnMachineQuery = `SELECT EXISTS (SELECT 1 FROM session WHERE machine_id = ? AND cc_session_id = ?)
	OR EXISTS (SELECT 1 FROM conversation_seen WHERE machine_id = ? AND cc_session_id = ?)
	OR EXISTS (SELECT 1 FROM conversation_visit WHERE machine_id = ? AND cc_session_id = ?)`

// conversationOfCard 는 대화 cc 가 세션 카드 sessionID 의 기계가 아는 대화인가다(BeatAs 의 댄 cc - 같은 계정 · 같은 기기 안). 카드 행의
// 지금 cc 면 읽지 않고 참이다. 카드가 원장에 없거나 기계가 비면 거짓이다.
func (t *Tx) conversationOfCard(sessionID, cc string) (bool, error) {
	conv, ok, err := t.sessionConversation(sessionID)
	if err != nil || !ok || conv.Machine == "" {
		return false, err
	}
	if conv.CC == cc {
		return true, nil
	}
	var known bool
	if err := t.tx.QueryRowContext(t.ctx, conversationOnMachineQuery, conv.Machine, cc, conv.Machine, cc, conv.Machine, cc).Scan(&known); err != nil {
		return false, fmt.Errorf("대화를 아는지 읽기 실패: %w", err)
	}
	return known, nil
}

// Beat 는 단발 트랜잭션으로 감싼 것이다.
func (s *Store) Beat(ctx context.Context, sessionID string, kind model.SignalKind, at time.Time) error {
	return s.Tx(ctx, func(t *Tx) error { return t.Beat(sessionID, kind, at) })
}

// Signals 는 세션의 신호를 종류별로 낸다.
// **없는 종류는 키가 없다** — 0값과 부재를 가른다. 0값으로 채우면 "한 번도 안 온 신호"가
// "1970년에 온 신호"로 둔갑하고, 그 둘은 나이 표시에서 구분되지 않는다.
func (s *Store) Signals(ctx context.Context, sessionID string) (map[model.SignalKind]time.Time, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT kind, at FROM signal WHERE session_id = ?`, sessionID)
	if err != nil {
		return nil, fmt.Errorf("신호 조회 실패(session_id=%q): %w", clip(sessionID, 64), err)
	}
	defer rows.Close()

	out := map[model.SignalKind]time.Time{}
	for rows.Next() {
		var kind, at string
		if err := rows.Scan(&kind, &at); err != nil {
			return nil, fmt.Errorf("신호 행 해석 실패: %w", err)
		}
		ts, err := parseTime(at)
		if err != nil {
			return nil, err
		}
		out[model.SignalKind(kind)] = ts
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("신호 목록 순회 실패: %w", err)
	}
	return out, nil
}

// LastSignal 은 세션의 가장 최근 신호 시각이다(종류 불문 MAX).
//
// ★ **생존 창으로 거르지 않는다.** 레인 점유자가 창 밖(무갱신)일 때가 정확히 그 나이를
// 알아야 하는 순간이다 — 여기서 창 밖 신호를 숨기면 "왜 안 비켜 주나"에 답할 수 없다.
// 신호가 하나도 없으면 두 번째 반환값이 false 다(0값과 부재를 가른다, Signals 와 같은 이유).
func (s *Store) LastSignal(ctx context.Context, sessionID string) (time.Time, bool, error) {
	var at sql.NullString
	err := s.db.QueryRowContext(ctx,
		`SELECT MAX(at) FROM signal WHERE session_id = ?`, sessionID).Scan(&at)
	if err != nil {
		return time.Time{}, false, fmt.Errorf("최근 신호 조회 실패(session_id=%q): %w",
			clip(sessionID, 64), err)
	}
	if !at.Valid {
		return time.Time{}, false, nil
	}
	ts, err := parseTime(at.String)
	if err != nil {
		return time.Time{}, false, err
	}
	return ts, true, nil
}

// ─────────────────────────────────────────────────────────────────────────────
// footprint
// ─────────────────────────────────────────────────────────────────────────────

// Touch 는 미커밋 발자국을 남긴다. first_at 은 보존하고 last_at 만 올린다.
//
// origin 을 뭉개지 않는다(스키마 PK 에 들어 있다) — 뭉개면 "선언했으나 안 건드림"과
// "선언 없이 건드림"이 구분되지 않는다.
// Beat 와 같은 이유로 last_at 도 뒤로 안 간다.
func (t *Tx) Touch(sessionID, path string, origin model.FootprintOrigin, at time.Time) error {
	if path == "" {
		return errors.New("발자국 경로가 비었다")
	}
	if at.IsZero() {
		at = nowStamp()
	}
	ts := fmtTime(at)
	_, err := t.tx.ExecContext(t.ctx, `
		INSERT INTO footprint(session_id, path, origin, first_at, last_at)
		VALUES (?, ?, ?, ?, ?)
		ON CONFLICT(session_id, path, origin) DO UPDATE SET last_at = excluded.last_at
		WHERE excluded.last_at > footprint.last_at`,
		sessionID, path, string(origin), ts, ts)
	if err != nil {
		return writeErr(err, writeTarget{
			Target: TargetFootprint, ID: sessionID,
			RefHint: "세션 " + clip(sessionID, 64),
		}, "발자국 기록 실패(session_id=%q path=%q origin=%q)",
			clip(sessionID, 64), clip(path, 200), clip(string(origin), 32))
	}
	return nil
}

// Touch 는 단발 트랜잭션으로 감싼 것이다.
func (s *Store) Touch(ctx context.Context, sessionID, path string, origin model.FootprintOrigin, at time.Time) error {
	return s.Tx(ctx, func(t *Tx) error { return t.Touch(sessionID, path, origin, at) })
}

// DropClaimedFootprints 는 카드 sessionID 의 선언 발자국(origin=claimed) 가운데 keep 에 없는 경로를 지우고 지운 수를 낸다.
//
// ★ 선언 발자국은 선점 소유권의 사본이다(service.Pick 이 선점과 같은 Tx 에서 남긴다). 그래서 소유권이 옮겨 갈 때(사람 회수 · 넘겨받기 -
// service 의 reclaimTx) 같은 Tx 에서 함께 옮긴다: 부르는 쪽이 그 카드에 **남은** 선점이 선언한 경로를 keep 으로 넘긴다. 옮기지 않으면 빈 앞
// 카드가 그 경로의 겹침 상대로 남는다(유령 겹침 - 겹침 판정에 거르기를 덧대는 것은 땜질이다). 다른 origin(diff · 신호)은 손대지 않는다 -
// 그것은 그 카드가 실제로 만진 흔적이다.
func (t *Tx) DropClaimedFootprints(sessionID string, keep map[string]bool) (int, error) {
	var drop []string
	if err := eachRow(t.ctx, t.tx, `SELECT path FROM footprint WHERE session_id = ? AND origin = ? ORDER BY path`,
		[]any{sessionID, string(model.OriginClaimed)}, "선언 발자국", func(r *rowSet) error {
			var p string
			if err := r.Scan(&p); err != nil {
				return err
			}
			if !keep[p] {
				drop = append(drop, p)
			}
			return nil
		}); err != nil {
		return 0, err
	}
	for _, p := range drop {
		if _, err := t.tx.ExecContext(t.ctx, `DELETE FROM footprint WHERE session_id = ? AND origin = ? AND path = ?`,
			sessionID, string(model.OriginClaimed), p); err != nil {
			return 0, fmt.Errorf("선언 발자국 지우기 실패(session_id=%q path=%q): %w", clip(sessionID, 64), clip(p, 200), err)
		}
	}
	return len(drop), nil
}

// Footprints 는 세션의 발자국 전부를 origin 째로 낸다.
func (s *Store) Footprints(ctx context.Context, sessionID string) ([]model.Footprint, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT session_id, path, origin, first_at, last_at FROM footprint
		WHERE session_id = ? ORDER BY path, origin`, sessionID)
	if err != nil {
		return nil, fmt.Errorf("발자국 조회 실패(session_id=%q): %w", clip(sessionID, 64), err)
	}
	defer rows.Close()

	var out []model.Footprint
	for rows.Next() {
		var f model.Footprint
		var origin, first, last string
		if err := rows.Scan(&f.SessionID, &f.Path, &origin, &first, &last); err != nil {
			return nil, fmt.Errorf("발자국 행 해석 실패: %w", err)
		}
		f.Origin = model.FootprintOrigin(origin)
		var err error
		if f.FirstAt, err = parseTime(first); err != nil {
			return nil, err
		}
		if f.LastAt, err = parseTime(last); err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("발자국 목록 순회 실패: %w", err)
	}
	return out, nil
}

// FootprintPaths 는 세션이 만진 경로를 중복 없이 낸다(origin 은 접는다).
// 경로 겹침 판정의 입력이라 origin 축이 필요 없다 — 필요한 자리는 Footprints 를 쓴다.
func (s *Store) FootprintPaths(ctx context.Context, sessionID string) ([]string, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT DISTINCT path FROM footprint WHERE session_id = ? ORDER BY path`, sessionID)
	if err != nil {
		return nil, fmt.Errorf("발자국 경로 조회 실패(session_id=%q): %w", clip(sessionID, 64), err)
	}
	defer rows.Close()

	var out []string
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			return nil, fmt.Errorf("발자국 경로 행 해석 실패: %w", err)
		}
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("발자국 경로 순회 실패: %w", err)
	}
	return out, nil
}

// ─────────────────────────────────────────────────────────────────────────────
// ref_state · change_set
// ─────────────────────────────────────────────────────────────────────────────

// UpsertRefState 는 관측한 ref 하나를 기록한다. at 은 **관측 시각**이고
// UI 가 신선도를 그 값으로 표시한다 — 커밋 시각이 아니다.
func (t *Tx) UpsertRefState(r model.RefState) error {
	if r.At.IsZero() {
		r.At = nowStamp()
	}
	_, err := t.tx.ExecContext(t.ctx, `
		INSERT INTO ref_state(project, ref, sha, subject, at) VALUES (?, ?, ?, ?, ?)
		ON CONFLICT(project, ref) DO UPDATE SET
		  sha = excluded.sha, subject = excluded.subject, at = excluded.at`,
		r.Project, r.Ref, r.SHA, nullStr(r.Subject), fmtTime(r.At))
	if err != nil {
		return writeErr(err, writeTarget{
			Target: TargetRefState, Project: r.Project, ID: r.Ref,
			RefHint: "프로젝트 " + clip(r.Project, 64),
		}, "ref 상태 기록 실패(project=%q ref=%q)", clip(r.Project, 64), clip(r.Ref, 200))
	}
	return nil
}

// UpsertRefState 는 단발 트랜잭션으로 감싼 것이다.
func (s *Store) UpsertRefState(ctx context.Context, r model.RefState) error {
	return s.Tx(ctx, func(t *Tx) error { return t.UpsertRefState(r) })
}

// GetRefState 는 ref 하나의 마지막 관측을 읽는다.
func (s *Store) GetRefState(ctx context.Context, project, ref string) (model.RefState, error) {
	var r model.RefState
	var subject sql.NullString
	var at string
	err := s.db.QueryRowContext(ctx,
		`SELECT project, ref, sha, subject, at FROM ref_state WHERE project = ? AND ref = ?`,
		project, ref).Scan(&r.Project, &r.Ref, &r.SHA, &subject, &at)
	if errors.Is(err, sql.ErrNoRows) {
		return r, notFound(NFRefState, project, ref)
	}
	if err != nil {
		return r, fmt.Errorf("ref 상태 조회 실패(project=%q ref=%q): %w", clip(project, 64), clip(ref, 200), err)
	}
	r.Subject = str(subject)
	if r.At, err = parseTime(at); err != nil {
		return r, err
	}
	return r, nil
}

// UpsertChangeSet 은 두 커밋 사이의 변경 경로를 **불변으로** 보관한다.
// 브랜치가 지워져도 이 행은 남는다 — 파생 우선 설계의 유일한 약점(원본이 사라지면 계산 불가)에 대한 답이다.
func (t *Tx) UpsertChangeSet(c model.ChangeSet) error {
	paths := c.Paths
	if paths == nil {
		paths = []string{}
	}
	buf, err := json.Marshal(paths)
	if err != nil {
		return fmt.Errorf("변경집합 경로 직렬화 실패(project=%q %s..%s): %w",
			clip(c.Project, 64), clip(c.BaseSHA, 12), clip(c.HeadSHA, 12), err)
	}
	if c.ComputedAt.IsZero() {
		c.ComputedAt = nowStamp()
	}
	_, err = t.tx.ExecContext(t.ctx, `
		INSERT INTO change_set(project, base_sha, head_sha, paths, computed_at) VALUES (?, ?, ?, ?, ?)
		ON CONFLICT(project, base_sha, head_sha) DO UPDATE SET
		  paths = excluded.paths, computed_at = excluded.computed_at`,
		c.Project, c.BaseSHA, c.HeadSHA, string(buf), fmtTime(c.ComputedAt))
	if err != nil {
		return writeErr(err, writeTarget{
			Target: TargetChangeSet, Project: c.Project, ID: c.BaseSHA + ".." + c.HeadSHA,
			RefHint: "프로젝트 " + clip(c.Project, 64),
		}, "변경집합 기록 실패(project=%q %s..%s)",
			clip(c.Project, 64), clip(c.BaseSHA, 12), clip(c.HeadSHA, 12))
	}
	return nil
}

// UpsertChangeSet 은 단발 트랜잭션으로 감싼 것이다.
func (s *Store) UpsertChangeSet(ctx context.Context, c model.ChangeSet) error {
	return s.Tx(ctx, func(t *Tx) error { return t.UpsertChangeSet(c) })
}

// GetChangeSet 은 보관된 변경집합을 읽는다.
func (s *Store) GetChangeSet(ctx context.Context, project, baseSHA, headSHA string) (model.ChangeSet, error) {
	var c model.ChangeSet
	var raw, at string
	err := s.db.QueryRowContext(ctx, `
		SELECT project, base_sha, head_sha, paths, computed_at FROM change_set
		WHERE project = ? AND base_sha = ? AND head_sha = ?`, project, baseSHA, headSHA).
		Scan(&c.Project, &c.BaseSHA, &c.HeadSHA, &raw, &at)
	if errors.Is(err, sql.ErrNoRows) {
		return c, notFound(NFChangeSet, project, clip(baseSHA, 12)+".."+clip(headSHA, 12))
	}
	if err != nil {
		return c, fmt.Errorf("변경집합 조회 실패(project=%q %s..%s): %w",
			clip(project, 64), clip(baseSHA, 12), clip(headSHA, 12), err)
	}
	if err := json.Unmarshal([]byte(raw), &c.Paths); err != nil {
		return c, fmt.Errorf("변경집합 경로 해석 실패(project=%q %s..%s): %w",
			clip(project, 64), clip(baseSHA, 12), clip(headSHA, 12), err)
	}
	if c.ComputedAt, err = parseTime(at); err != nil {
		return c, err
	}
	return c, nil
}
