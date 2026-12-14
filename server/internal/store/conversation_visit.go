package store

import (
	"crypto/subtle"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/judge"
)

// 대화 창의 증표 · 방문 세대 · 순번(증분 046)이다. 넘겨받기(pick --take)의 재료를 쓰는 자리(띄움 · 신호)와 읽는 자리(TakeFacts)가 이
// 파일 하나다. 표 뜻은 046_conversation_window.sql 이 정본이다.
//
// ★ 모든 쓰기는 전역 쓰기 잠금 안(Tx)이다 - 순번(clockNext)이 커밋 순서와 같아야 판정이 선다. 관측 Tx(ObsTx)는 이 파일을 부르지 않는다.
// ★ 범위는 서버가 인증한 기기 토큰의 기계 하나다. 창 · 방문 행의 machine_id 는 다시 잰 주체(ownerAuth)의 기계에서만 오고, 요청이 댄 창 ·
//   cc 는 그 기계 안의 좌표일 뿐이다 - 다른 기기 · 다른 계정의 창 행을 증명하거나 폐기하지 못한다.

// LaunchWindow 는 띄움(SessionStart)이 실은 창 좌표와 증표다. 둘 다 기기 신고값이다.
type LaunchWindow struct {
	Window string // 정규형 judge.WindowIDShape. 비거나 꼴이 틀리면 창을 증명하지 못한 띄움이다
	Cred   string // 앞서 그 창에 발급된 증표 원값(없으면 빈 글)
}

// WindowEntry 는 띄움 하나를 창 · 방문에 적은 결과다. Cred 는 이번에 새로 발급한 증표 원값(응답에 한 번만 싣는다 - 원장에는 지문만), Visit 은
// 증명된 이번 방문의 순번이다(증명 못 한 띄움 · 적지 않은 열기는 둘 다 영값). Fresh 는 이 띄움이 그 창의 새 방문을 열었나다(/clear · 다른
// 대화의 재개 · 떠났다 돌아옴 - compact · 같은 대화 재개는 방문을 이으므로 거짓). 앞 방문 대화의 선점 배너(service 의 predecessorClaims)가 이것을 본다.
type WindowEntry struct {
	Cred  string
	Visit int64
	Fresh bool
}

// windowPruneAge 는 창 · 폐기된 창의 방문 · 증명 안 된 방문을 지우는 나이(touched_at · revoked_at · entered_at 기준 - 정리 전용 시각)다.
// windowPruneMax 는 갈래마다 한 번에 지우는 상한이다.
const (
	windowPruneAge = 30 * 24 * time.Hour
	windowPruneMax = 16
)

// clockNext 는 순번 카운터를 올린 값이다: 옛 값 + 1 과 원장 시계의 마이크로초(clockFloorSQL) 가운데 큰 쪽. 전역 쓰기 잠금 안에서만 부른다 -
// 그래서 순번 순서가 커밋 순서다(늘 옛 값보다 크다).
//
// ★ 바닥은 늘 건다 - 카운터 행이 없을 때(갓 올린 046 · 내림 왕복으로 비운 뒤)만이 아니라 행이 옛 값으로 되돌아갔을 때(백업 복원 · 다시
// 올림)도 같은 규칙 하나로 선다. 대가는 순번의 틈뿐이고 판정은 순번끼리의 크기 비교뿐이다 - 시계는 바닥만 정한다.
//
// ★ 바닥은 원장 시계라 그 시계가 뒤로 가면(내림 왕복 사이 시계 조정) 옛 번호보다 작아질 수 있다. 그래서 원장 밖으로 나가 다시 들어오는
// 방문 번호의 정체는 번호 하나가 아니라 **(그 창의 증표, 번호)** 다 - 창 증표가 원장 세대 구실을 한다(내림 고점을 따로 남기지 않은 까닭:
// 내림 왕복 · 정리는 창 행을 통째로 지우고, 다시 선 창 행은 늘 새 증표를 받는다). 기기 파일은 증표가 바뀌면 방문 목록을 비우고
// (cmd/fd 의 nextWcred), 서버는 요청이 댄 방문 번호를 그 창의 증표를 맞댄 **뒤에만** 그 창의 지금 방문과 맞댄다(judge.TakeRequester 의
// A5 → A7). 옛 세대의 번호는 옛 증표와만 함께 있으니 새 창 행에 닿지 못한다. 넘겨받기 사건 · 판단 본문의 번호는 감사 표시일 뿐 판정에 다시
// 들어가지 않는다.
func (t *Tx) clockNext() (int64, error) {
	var n int64
	if err := t.tx.QueryRowContext(t.ctx, `INSERT INTO conversation_clock(id, n) VALUES (1, `+clockFloorSQL+`)
		ON CONFLICT (id) DO UPDATE SET n = GREATEST(conversation_clock.n + 1, `+clockFloorSQL+`) RETURNING n`).Scan(&n); err != nil {
		return 0, fmt.Errorf("대화 순번 발급 실패: %w", err)
	}
	return n, nil
}

// clockFloorSQL 은 순번의 바닥이다: 원장 시계(clock_timestamp - 트랜잭션 시작이 아니라 지금)의 유닉스 마이크로초, 적어도 1.
const clockFloorSQL = `GREATEST(1, floor(extract(epoch FROM clock_timestamp()) * 1000000)::bigint)`

// EnterWindow 는 세션 카드 sessionID 를 띄운 열기(띄움 관측을 실은 SessionStart)를 그 창 · 방문에 적는다. 세션 열기와 같은 Tx 에서 부른다
// (service 의 OpenSession - 띄움 기록 MarkLaunched 옆).
//
//   - 주체가 기기 토큰이 아니면(공용 토큰 · 무인증 · 화면) 아무것도 안 적는다 - 그 대화는 넘겨받을 자격이 없다.
//   - 창이 없거나 꼴이 틀리면 증명 안 된 방문 한 행.
//   - 그 (기계, 창) 행이 없으면 창 행을 만들고 증표를 새로 발급한다(원장엔 지문만). 이어서 증명된 방문을 적는다.
//   - 창 행이 폐기됐으면 증명 안 된 방문 한 행(창 행은 닿은 것으로 적는다).
//   - 창 행이 살아 있는데 증표가 없거나 틀리면 그 창을 폐기하고(revoked_seq · revoked_at) 증명 안 된 방문 한 행. 새 증표는 안 낸다. 그 창의
//     열린 방문은 닫지 않는다(증명 못 한 띄움이 그 창의 것인지 모른다) - 폐기 30일 뒤 정리가 지운다(pruneWindows).
//   - 증명됐으면: 그 창의 열린 방문이 이 대화이고 그것이 이 대화의 최신 방문이면 그대로(compact · 같은 대화 재개), 아니면 새 순번으로 열린
//     방문을 닫고 이 대화의 새 방문을 연다(떠났다 돌아오면 새 방문이다 - 다른 창에 더 늦게 열렸다 돌아온 것도).
//
// ★ 같은 창 글을 다시 내는 것만으로는 발급도 복구도 안 된다: 행이 있으면 증표를 증명해야 하고, 못 하면 폐기다. 행이 없는 창은 방문 이력도
//
//	없으므로(방문은 창과 함께 지워진다) 새로 발급해도 앞 대화의 자격이 생기지 않는다.
//
// ★ 증명 안 된 방문은 닫히지 않고 순번을 가진다 - 그 대화의 이전 자격(쥔 쪽 · 요청 쪽)을 무효화한다.
func (t *Tx) EnterWindow(sessionID string, w LaunchWindow, at time.Time) (WindowEntry, error) {
	at = atStamp(at)
	oa, err := t.ownerAuth(at)
	if err != nil || oa.Machine == "" {
		return WindowEntry{}, err
	}
	conv, ok, err := t.sessionConversation(sessionID)
	if err != nil || !ok || conv.CC == "" || conv.Machine != oa.Machine {
		return WindowEntry{}, err
	}
	if err := t.pruneWindows(at); err != nil {
		return WindowEntry{}, err
	}
	machine, cc := oa.Machine, conv.CC
	if !judge.WindowIDShape.MatchString(w.Window) {
		return WindowEntry{}, t.unprovenVisit(machine, cc, 0, at)
	}
	proof, err := t.proveWindow(machine, w)
	if err != nil {
		return WindowEntry{}, err
	}
	var out WindowEntry
	switch proof {
	case judge.WindowUnknown:
		cred, cerr := auth.NewToken(auth.WindowCred)
		if cerr != nil {
			return WindowEntry{}, fmt.Errorf("창 증표를 짓지 못했다: %w", cerr)
		}
		if _, err := t.tx.ExecContext(t.ctx, `INSERT INTO conversation_window(machine_id, window_id, cred_sha, touched_at) VALUES (?, ?, ?, ?)`,
			machine, w.Window, auth.Hash(cred), fmtTime(at)); err != nil {
			return WindowEntry{}, fmt.Errorf("창 행 만들기 실패: %w", err)
		}
		out.Cred = cred
	case judge.WindowRevoked:
		// 폐기된 창도 쓰이는 동안은 닿은 것으로 적는다 - 안 그러면 폐기 30일 뒤 정리가 그 창 행을 지우고, 아직 살아 있는 그 창의 다음
		// 띄움이 「행 없는 창」으로 새 증표를 받는다. 창 행은 30일 동안 아무 띄움도 없을 때만 지운다. 그 창의 방문은 따로 폐기 시각
		// (revoked_at)에서 30일 뒤 지운다 - 닿음이 폐기 직전의 열린 방문을 기한 없이 살리지 않게.
		if _, err := t.tx.ExecContext(t.ctx, `UPDATE conversation_window SET touched_at = ? WHERE machine_id = ? AND window_id = ?`,
			fmtTime(at), machine, w.Window); err != nil {
			return WindowEntry{}, fmt.Errorf("폐기된 창 행 고치기 실패: %w", err)
		}
		return WindowEntry{}, t.unprovenVisit(machine, cc, 0, at)
	case judge.WindowMismatch:
		n, err := t.clockNext()
		if err != nil {
			return WindowEntry{}, err
		}
		if _, err := t.tx.ExecContext(t.ctx, `UPDATE conversation_window SET cred_sha = NULL, revoked_seq = ?, revoked_at = ?, touched_at = ?
			WHERE machine_id = ? AND window_id = ?`, n, fmtTime(at), fmtTime(at), machine, w.Window); err != nil {
			return WindowEntry{}, fmt.Errorf("창 폐기 실패: %w", err)
		}
		return WindowEntry{}, t.unprovenVisit(machine, cc, n, at)
	default:
		if _, err := t.tx.ExecContext(t.ctx, `UPDATE conversation_window SET touched_at = ? WHERE machine_id = ? AND window_id = ?`,
			fmtTime(at), machine, w.Window); err != nil {
			return WindowEntry{}, fmt.Errorf("창 행 고치기 실패: %w", err)
		}
	}
	visit, fresh, err := t.enterProven(machine, w.Window, cc, at)
	if err != nil {
		return WindowEntry{}, err
	}
	out.Visit, out.Fresh = visit, fresh
	return out, nil
}

// credMatches 는 증표 원값 cred 가 원장의 지문 sha 와 맞나다(상수 시간). 빈 증표는 언제나 아니다.
func credMatches(sha, cred string) bool {
	if cred == "" {
		return false
	}
	got := auth.Hash(cred)
	return len(got) == len(sha) && subtle.ConstantTimeCompare([]byte(got), []byte(sha)) == 1
}

// unprovenVisit 는 창을 증명하지 못한 띄움의 방문 한 행이다(window_id NULL - 닫히지 않는다). seq 가 0 이면 새 순번을 받는다.
func (t *Tx) unprovenVisit(machine, cc string, seq int64, at time.Time) error {
	if seq == 0 {
		n, err := t.clockNext()
		if err != nil {
			return err
		}
		seq = n
	}
	if _, err := t.tx.ExecContext(t.ctx, `INSERT INTO conversation_visit(machine_id, entered_seq, cc_session_id, entered_at) VALUES (?, ?, ?, ?)`,
		machine, seq, cc, fmtTime(at)); err != nil {
		return fmt.Errorf("증명 안 된 방문 기록 실패: %w", err)
	}
	return nil
}

// enterProven 은 증명된 창 window 의 방문을 대화 cc 로 잇거나 새로 연다(EnterWindow 의 마지막 갈래). 돌려주는 것은 그 방문의 순번과 새로
// 열었나(fresh)다.
func (t *Tx) enterProven(machine, window, cc string, at time.Time) (seq int64, fresh bool, err error) {
	cur, err := t.openVisit(machine, window)
	if err != nil {
		return 0, false, err
	}
	latest, err := t.latestVisit(machine, cc)
	if err != nil {
		return 0, false, err
	}
	if cur != nil && cur.CC == cc && latest != nil && latest.Seq == cur.Seq {
		return cur.Seq, false, nil
	}
	n, err := t.clockNext()
	if err != nil {
		return 0, false, err
	}
	if cur != nil {
		if _, err := t.tx.ExecContext(t.ctx, `UPDATE conversation_visit SET left_seq = ?, left_at = ? WHERE machine_id = ? AND entered_seq = ?`,
			n, fmtTime(at), machine, cur.Seq); err != nil {
			return 0, false, fmt.Errorf("앞 방문 닫기 실패: %w", err)
		}
	}
	if _, err := t.tx.ExecContext(t.ctx, `INSERT INTO conversation_visit(machine_id, entered_seq, window_id, cc_session_id, entered_at)
		VALUES (?, ?, ?, ?, ?)`, machine, n, window, cc, fmtTime(at)); err != nil {
		return 0, false, fmt.Errorf("방문 기록 실패: %w", err)
	}
	return n, true, nil
}

// 방문 읽기 문장이다. 모두 색인을 탄다(conversation_visit_open · conversation_visit_by_cc · conversation_visit_by_window) - 전역 쓰기
// 잠금 안의 질의다(TestWindowQueriesUseIndexes).
const (
	visitCols        = `entered_seq, COALESCE(window_id, ''), cc_session_id, COALESCE(left_seq, 0), COALESCE(last_signal_seq, 0)`
	openVisitQuery   = `SELECT ` + visitCols + ` FROM conversation_visit WHERE machine_id = ? AND window_id = ? AND left_seq IS NULL`
	latestVisitQuery = `SELECT ` + visitCols + ` FROM conversation_visit WHERE machine_id = ? AND cc_session_id = ? ORDER BY entered_seq DESC LIMIT 1`
	// openElsewhereQuery 는 대화 cc 에게 순번 seq 의 방문 말고 열린 방문이 있나다(TakeFacts 의 HolderOpenElsewhere). 증명 안 된 방문도
	// 센다 - 닫히지 않으므로 「어느 창인지 모르는 곳에 아직 열림」이다.
	openElsewhereQuery = `SELECT EXISTS (SELECT 1 FROM conversation_visit WHERE machine_id = ? AND cc_session_id = ? AND entered_seq <> ?
		AND left_seq IS NULL)`
	// windowConversationsQuery 는 창 window 에 방문한 대화마다 그 창의 마지막 방문 순번이다(정리의 지울 단위). 살아 있는 대화(idleConvSQL 이 아닌
	// 것)는 뺀다. 인자: 기계, 창, 나이 기준.
	windowConversationsQuery = `SELECT cc_session_id, max(entered_seq) AS upto FROM conversation_visit v WHERE machine_id = ? AND window_id = ?
		AND ` + idleConvSQL + ` GROUP BY cc_session_id`
	// staleWindowsQuery 는 30일 넘게 아무 띄움도 없고 살아 있는 대화의 방문도 없는 창이다(창 행과 방문을 함께 지운다 - 창 행을 지우면 그 창의
	// 방문이 함께 지워지므로 살아 있는 대화가 든 창은 행째 남긴다). 인자: 나이 기준 둘, 상한.
	staleWindowsQuery = `SELECT w.machine_id, w.window_id FROM conversation_window w WHERE w.touched_at < ? AND (SELECT 1
		FROM conversation_visit v WHERE v.machine_id = w.machine_id AND v.window_id = w.window_id AND ` + activeConvSQL + ` LIMIT 1) IS NULL
		ORDER BY w.touched_at, w.machine_id, w.window_id LIMIT ?`
	// revokedVisitWindowsQuery 는 폐기된 지 30일 넘었는데 살아 있지 않은 대화의 방문이 남은 창이다(그 방문만 지운다 - 창 행은 쓰이는 동안 폐기
	// 상태로 남는다). 인자: 나이 기준 둘, 상한.
	revokedVisitWindowsQuery = `SELECT w.machine_id, w.window_id FROM conversation_window w WHERE w.revoked_at < ? AND (SELECT 1
		FROM conversation_visit v WHERE v.machine_id = w.machine_id AND v.window_id = w.window_id AND ` + idleConvSQL + ` LIMIT 1) IS NOT NULL
		ORDER BY w.revoked_at, w.machine_id, w.window_id LIMIT ?`
	// staleUnprovenQuery 는 띄운 지 30일 넘은 증명 안 된 방문 가운데 살아 있지 않은 대화의 것이다. 인자: 나이 기준 둘, 상한.
	staleUnprovenQuery = `SELECT machine_id, cc_session_id, entered_seq FROM conversation_visit v WHERE window_id IS NULL AND entered_at < ?
		AND ` + idleConvSQL + ` ORDER BY entered_at, machine_id, entered_seq LIMIT ?`
	// liveConvProbe 는 방문 행 v 의 대화의 열린 방문(증명 안 된 방문 포함) 가운데 마지막 활동(visitActivitySQL - 띄움 · 신호 중 늦은 것)이 나이
	// 기준 이후인 것 하나다. 정리는 살아 있는 대화(activeConvSQL)의 방문을 하나도 지우지 않는다. 스칼라 하위 질의로 둔다 - EXISTS 는 플래너가
	// 표 전체의 해시 조인으로 펴서(방문 표를 통째로 훑는다) 전역 쓰기 잠금 안에서 이력에 비례한다. 스칼라 하위 질의는 바깥 행마다
	// conversation_visit_by_cc 색인으로 한 번 찾는다(TestWindowQueriesUseIndexes). 자리표시 하나(나이 기준)를 쓴다.
	liveConvProbe = `(SELECT 1 FROM conversation_visit a WHERE a.machine_id = v.machine_id AND a.cc_session_id = v.cc_session_id
		AND a.left_seq IS NULL AND ` + visitActivityOfA + ` >= ? LIMIT 1)`
	activeConvSQL    = liveConvProbe + ` IS NOT NULL`
	idleConvSQL      = liveConvProbe + ` IS NULL`
	visitActivityOfA = `COALESCE(a.active_at, a.entered_at)`
)

// openVisit 은 창 window 의 열린 방문이다(없으면 nil).
func (t *Tx) openVisit(machine, window string) (*judge.Visit, error) {
	return visitRow(t, openVisitQuery, "창의 열린 방문", machine, window)
}

// latestVisit 은 대화 cc 의 최신 방문(순번 최대 - 창 무관, 증명 안 된 방문 포함)이다(없으면 nil).
func (t *Tx) latestVisit(machine, cc string) (*judge.Visit, error) {
	return visitRow(t, latestVisitQuery, "대화의 최신 방문", machine, cc)
}

func visitRow(t *Tx, q, what string, args ...any) (*judge.Visit, error) {
	var v judge.Visit
	switch err := t.tx.QueryRowContext(t.ctx, q, args...).Scan(&v.Seq, &v.Window, &v.CC, &v.LeftSeq, &v.LastSignalSeq); {
	case errors.Is(err, sql.ErrNoRows):
		return nil, nil
	case err != nil:
		return nil, fmt.Errorf("%s 읽기 실패: %w", what, err)
	}
	return &v, nil
}

// noteSignal 은 세션 카드 sessionID 로 대화가 낸 신호(prompt · tool · mcp)를 그 대화의 방문에 비춘다. 대화는 신호가 댄 cc(비면 카드 행의 지금
// cc), 기계는 카드 행의 것이다. 그 대화의 최신 방문(순번 최대 - 창 무관, 증명 안 된 방문 포함)이
//   - **열렸으면**(대화가 제 마지막 창에 있다) 그 대화의 열린 방문 전부(증명 안 된 방문 포함)에 활동 시각(active_at)을 적는다 - 정리
//     (pruneWindows)가 마지막 띄움이 아니라 마지막 활동으로 그 대화를 살아 있다고 보게. 다른 창에서 계속 일하며 신호를 내는 대화의 앞 창 열린
//     방문(holder_open_elsewhere 의 증거)이 단순 만료로 사라져 넘겨받기 자격이 되지 않는다. 쓰기는 활동 시각이 visitActiveStep 넘게
//     낡았을 때만이다(보통 신호는 아무것도 안 쓴다).
//   - **닫혔으면**(대화가 제 마지막 창을 떠났다) 활동은 안 적고 새 순번을 그 방문의 last_signal_seq 에 적는다(떠난 뒤 신호 - markAfterLeave).
//     방문이 없으면 아무것도 안 쓴다.
//
// Beat 와 같은 Tx 에서 부른다.
//
// ★ 떠난 뒤 신호는 활동으로 안 적는다. 적으면 닫히지 않는 앞쪽 열린 방문(증명 안 된 띄움 · 끝난 터미널에 남은 방문)이 그 대화가 어딘가에서
//
//	사는 동안 내내 새로 살아나 영영 정리되지 않는다. 떠난 대화의 살아 있음은 떠난 뒤 신호(holder_signaled)가 따로 잡으므로, 앞쪽 방문은
//	대화가 마지막 창을 떠나기 전의 마지막 활동부터 30일로 늙는다(DESIGN 「창 증표와 방문」).
//
// ★ 떠난 뒤 신호는 최신 방문 하나만 본다. 다른 창에 더 앞의 방문이 아직 열려 있어도(그 창은 다른 대화를 안 받았다) 최신 방문이 닫혔으면
//
//	적는다 - 그 대화가 이 창을 떠난 뒤에도 어딘가에서 살아 있다는 증거이고, 넘겨받기는 그것을 보고 거절해야 한다(안전 쪽).
//
// ★ 늦은 비동기 훅 · /clear 를 넘어 살아 있는 옛 MCP 가 옛 대화로 낸 신호가 여기 잡힌다. 신호 요청이 다음 방문의 띄움보다 먼저 시작해도
//
//	뒤에 커밋되면 순번이 뒤다(커밋 순서) - 시각 비교는 없다.
//
// ★ 시각(last_signal_at · active_at)은 표시 · 계측 · 정리 전용이다(넘겨받기 판단 본문 · 거짓 막힘 계측 · 30일 정리). 판정은 순번만 본다.
func (t *Tx) noteSignal(sessionID, cc string, at time.Time) error {
	conv, ok, err := t.sessionConversation(sessionID)
	if err != nil || !ok {
		return err
	}
	if cc != "" {
		conv.CC = cc
	}
	if conv.Machine == "" || conv.CC == "" {
		return nil
	}
	hv, err := t.latestVisit(conv.Machine, conv.CC)
	if err != nil || hv == nil {
		return err
	}
	if hv.Open() {
		return t.touchOpenVisits(conv.Machine, conv.CC, at)
	}
	return t.markAfterLeave(conv.Machine, hv.Seq, at)
}

// visitActiveStep 은 열린 방문의 활동 시각(active_at)을 다시 적는 주기다. 그 칸이 이보다 최근이면 방문 행을 고치지 않는다(정리 기준이
// 30일이라 한 시간 오차는 뜻이 없다).
const visitActiveStep = time.Hour

// touchOpenVisitsSQL 은 대화의 열린 방문 전부의 활동 시각을 at 으로 올린다(그 활동이 visitActiveStep 넘게 낡은 행만). conversation_visit_by_cc
// 색인을 탄다.
const touchOpenVisitsSQL = `UPDATE conversation_visit SET active_at = ? WHERE machine_id = ? AND cc_session_id = ? AND left_seq IS NULL
	AND ` + visitActivitySQL + ` < ?`

// visitActivitySQL 은 방문 하나의 마지막 활동 시각이다(활동 시각이 없으면 진입 시각 - 띄움). 정리의 나이 기준 하나다.
const visitActivitySQL = `COALESCE(active_at, entered_at)`

// touchOpenVisits 는 기계 machine 의 대화 cc(최신 방문이 열린 대화)가 낸 신호를 그 대화의 열린 방문 전부에 활동으로 적는다(noteSignal).
func (t *Tx) touchOpenVisits(machine, cc string, at time.Time) error {
	at = atStamp(at)
	if _, err := t.tx.ExecContext(t.ctx, touchOpenVisitsSQL, fmtTime(at), machine, cc, fmtTime(at.Add(-visitActiveStep))); err != nil {
		return fmt.Errorf("열린 방문 활동 기록 실패: %w", err)
	}
	return nil
}

// NoteWriteAfterLeave 는 카드 sessionID 로 대화 cc 가 밝히고 한 쓰기를 그 대화의 방문에 비춘다: 떠난 뒤 신호와 같은 칸(last_signal_seq)이다.
// 대화를 밝힌 쓰기는 그 대화가 어딘가에서 살아 있다는 증거라, 그 대화가 이 창을 떠난 뒤의 쓰기면 넘겨받기는 holder_signaled 로 거절한다(안전
// 쪽 - 신호만 세면 훅 신호를 안 내는 길의 살아 있는 대화를 놓친다). 부르는 자리는 대화를 밝히는 쓰기 전부다(pick · take · finish · leave ·
// label · ack · 전달 보고 · 채팅 답 · 대화 표지 - TestWritesProvingConversationNoteAfterLeave 가 소스에서 찾아 맞댄다. 정산 자식이 보내는
// 뒤의 셋은 보낸 실행이 그 대화일 때만 부른다 - service.noteReportedWrite). 실제로 바뀐 것이 있을 때만
// 부르고(재생 · 아무것도 안 바꾼 되풀이는 안 부른다), 쓰기와 같은 Tx 라 쓰기가 되감기면 함께 사라진다.
//
// 대화는 카드 행의 기계 · 요청의 session_cc 다(카드 행의 지금 cc 가 아니다 - 쓴 대화를 센다). 단 CLI 가 FD_SESSION 하나로 카드를 가리키고
// 하네스 세션 변수가 없으면(사람 셸 · 오래 산 셸) 요청의 session_cc 는 그 카드 행의 지금 cc 다 - 그 셸의 쓰기가 카드의 대화로 세어진다(거짓
// 막힘은 사람 회수 · FD_SESSION 정리가 푼다, judge.TakeRefusal 의 holder_signaled 처방). cc 가 비면(밝히지 않은 옛 클라이언트) 아무것도 안
// 쓴다.
func (t *Tx) NoteWriteAfterLeave(sessionID, cc string, at time.Time) error {
	if cc == "" {
		return nil
	}
	conv, ok, err := t.sessionConversation(sessionID)
	if err != nil || !ok {
		return err
	}
	return t.noteAfterLeave(conv.Machine, cc, at)
}

// noteAfterLeave 는 기계 machine 의 대화 cc 가 한 쓰기를 그 대화의 최신 방문에 비춘다(최신 방문이 닫혔을 때만 - 떠난 뒤 쓰기,
// NoteWriteAfterLeave).
func (t *Tx) noteAfterLeave(machine, cc string, at time.Time) error {
	if machine == "" || cc == "" {
		return nil
	}
	hv, err := t.latestVisit(machine, cc)
	if err != nil || hv == nil || hv.Open() {
		return err
	}
	return t.markAfterLeave(machine, hv.Seq, at)
}

// markAfterLeave 는 기계 machine 의 닫힌 방문 seq 에 떠난 뒤 신호 · 쓰기의 새 순번을 적는다(noteSignal · noteAfterLeave 의 한 자리).
func (t *Tx) markAfterLeave(machine string, seq int64, at time.Time) error {
	n, err := t.clockNext()
	if err != nil {
		return err
	}
	if _, err := t.tx.ExecContext(t.ctx, `UPDATE conversation_visit SET last_signal_seq = ?, last_signal_at = ? WHERE machine_id = ? AND entered_seq = ?`,
		n, fmtTime(atStamp(at)), machine, seq); err != nil {
		return fmt.Errorf("떠난 뒤 신호 기록 실패: %w", err)
	}
	return nil
}

// pruneWindows 는 오래된 창 · 방문을 지운다(갈래마다 한 번에 windowPruneMax 개). 띄움 Tx 에서 부른다(EnterWindow). 갈래는 셋이다:
//
//	30일 동안 아무 띄움도 없던 창(touched_at): 그 창의 방문과 창 행을 지운다.
//	폐기된 지 30일 넘은 창(revoked_at): 그 창의 방문만 지운다. 창 행은 쓰이는 동안 폐기 상태로 남는다(다시 발급되지 않게) - 폐기 직전의 열린
//	  방문은 다시 증명된 띄움이 오지 않아 닫히지 않으므로, 창 행 보존을 따르면 그 창이 쓰이는 동안 내내 남아 넘겨받기를 막는다.
//	30일 넘은 증명 안 된 방문(entered_at).
//
// ★ 살아 있는 대화의 방문은 어느 갈래로도 안 지운다(activeConvSQL): 그 대화의 열린 방문 가운데 마지막 활동(띄움 · 신호 중 늦은 것 - 신호는
// noteSignal 이 열린 방문의 active_at 에 적는다)이 30일 안인 것이 있으면 그 대화의 방문은 남는다. 다른 창에서 계속 일하며 신호를 내는
// 대화가 다시 띄우지 않았다는 까닭만으로 「다른 창에 열림」 증거를 잃어 넘겨받기 자격이 되지 않게. 살아 있는 대화의 방문이 든 창은 창 행째
// 남긴다(창 행을 지우면 방문이 함께 지워진다). 끝 관측으로는 닫지 않는다 - 조용해진 대화만 30일 뒤 정리된다.
//
// ★ 지우기가 자격을 새로 만들면 안 된다. 그래서 지우는 단위는 「대화 하나의 앞쪽 방문 전부」다: 지울 창 · 방문에 든 대화마다 그 순번 이하의
// 그 대화 방문을 다 지운다(창 무관). 대화의 최신 방문이 지워지면 그 대화는 방문이 하나도 없다(넘겨받기는 holder_unseen · not_current -
// 거절 쪽). 최신 방문이 더 뒤에 남으면 최신 방문은 그대로다. 앞쪽 방문 하나만 지워 「더 앞의 방문이 최신으로 되살아나는」 길이 없다.
// ★ 시각은 정리에만 쓴다(판정은 순번뿐이다).
func (t *Tx) pruneWindows(at time.Time) error {
	cut := fmtTime(at.Add(-windowPruneAge))
	stale, err := t.windowsAt(staleWindowsQuery, cut, "오래된 창")
	if err != nil {
		return err
	}
	for _, w := range stale {
		if err := t.dropWindowVisits(w.machine, w.window, cut); err != nil {
			return err
		}
		if _, err := t.tx.ExecContext(t.ctx, `DELETE FROM conversation_window WHERE machine_id = ? AND window_id = ?`, w.machine, w.window); err != nil {
			return fmt.Errorf("오래된 창 지우기 실패: %w", err)
		}
	}
	revoked, err := t.windowsAt(revokedVisitWindowsQuery, cut, "오래전에 폐기된 창")
	if err != nil {
		return err
	}
	for _, w := range revoked {
		if err := t.dropWindowVisits(w.machine, w.window, cut); err != nil {
			return err
		}
	}
	type old struct {
		machine, cc string
		seq         int64
	}
	var unproven []old
	if err := eachRow(t.ctx, t.tx, staleUnprovenQuery, []any{cut, cut, windowPruneMax}, "오래된 증명 안 된 방문", func(r *rowSet) error {
		var o old
		if err := r.Scan(&o.machine, &o.cc, &o.seq); err != nil {
			return err
		}
		unproven = append(unproven, o)
		return nil
	}); err != nil {
		return err
	}
	for _, o := range unproven {
		if _, err := t.tx.ExecContext(t.ctx, `DELETE FROM conversation_visit WHERE machine_id = ? AND cc_session_id = ? AND entered_seq <= ?`,
			o.machine, o.cc, o.seq); err != nil {
			return fmt.Errorf("오래된 증명 안 된 방문 지우기 실패: %w", err)
		}
	}
	return nil
}

// windowKey 는 창 한 행의 좌표다.
type windowKey struct{ machine, window string }

// windowsAt 은 정리 갈래 하나(staleWindowsQuery · revokedVisitWindowsQuery)가 고른 창이다(나이 기준 cut - 갈래의 나이와 살아 있는 대화의
// 기준 둘 다, 상한 windowPruneMax).
func (t *Tx) windowsAt(q, cut, what string) ([]windowKey, error) {
	var out []windowKey
	err := eachRow(t.ctx, t.tx, q, []any{cut, cut, windowPruneMax}, what, func(r *rowSet) error {
		var w windowKey
		if err := r.Scan(&w.machine, &w.window); err != nil {
			return err
		}
		out = append(out, w)
		return nil
	})
	return out, err
}

// dropWindowVisits 는 창 window 에 방문한 대화마다(살아 있는 대화는 빼고 - 나이 기준 cut) 그 창의 마지막 방문 순번 이하의 그 대화 방문을
// 지운다(창 무관 - 정리의 지울 단위).
func (t *Tx) dropWindowVisits(machine, window, cut string) error {
	if _, err := t.tx.ExecContext(t.ctx, `DELETE FROM conversation_visit d USING (`+windowConversationsQuery+`) s
		WHERE d.machine_id = ? AND d.cc_session_id = s.cc_session_id AND d.entered_seq <= s.upto`,
		machine, window, cut, machine); err != nil {
		return fmt.Errorf("창의 방문 지우기 실패: %w", err)
	}
	return nil
}

// TakeInput 은 넘겨받기 재료를 읽을 좌표다: 요청 카드 · 쥔 카드(세션 id)와 요청이 댄 창 · 증표 · 방문 순번(judge.TakeFacts.RequestVisit).
type TakeInput struct {
	Requester, Holder string
	Window            LaunchWindow
	Visit             int64
}

// TakeFacts 는 넘겨받기 판정(judge.TakeVerdict)의 재료를 이 Tx(쓰기 잠금) 안에서 읽는다. 기계는 다시 잰 주체(기기 토큰)의 것이다 - 기기
// 토큰이 아니면 창은 모름이고 쥔 카드는 남의 것이다(판정이 거절한다). 읽기만 한다(증명에 실패해도 창을 폐기하지 않는다 - 폐기는 띄움만
// 한다). 읽기 오류는 오류다(「모름」을 자격으로 접지 않는다).
func (t *Tx) TakeFacts(in TakeInput) (judge.TakeFacts, error) {
	oa, err := t.ownerAuth(time.Time{})
	if err != nil {
		return judge.TakeFacts{}, err
	}
	f := judge.TakeFacts{RequestVisit: in.Visit}
	req, ok, err := ownerCardIn(t.ctx, t.tx, in.Requester)
	if err != nil {
		return judge.TakeFacts{}, err
	}
	if ok && oa.Owns(req) {
		f.RequesterOwned, f.RequesterCC = true, req.CC
	}
	hold, ok, err := ownerCardIn(t.ctx, t.tx, in.Holder)
	if err != nil {
		return judge.TakeFacts{}, err
	}
	if ok && oa.Owns(hold) {
		f.HolderOwned, f.HolderCC = true, hold.CC
	}
	if oa.Machine == "" {
		return f, nil
	}
	if f.Window, err = t.proveWindow(oa.Machine, in.Window); err != nil {
		return judge.TakeFacts{}, err
	}
	if f.Window == judge.WindowProven {
		f.WindowID = in.Window.Window
		if f.Current, err = t.openVisit(oa.Machine, in.Window.Window); err != nil {
			return judge.TakeFacts{}, err
		}
	}
	if f.RequesterCC != "" {
		if f.RequesterLatest, err = t.latestVisit(oa.Machine, f.RequesterCC); err != nil {
			return judge.TakeFacts{}, err
		}
	}
	if f.HolderCC != "" {
		if f.HolderLatest, err = t.latestVisit(oa.Machine, f.HolderCC); err != nil {
			return judge.TakeFacts{}, err
		}
	}
	if f.HolderLatest != nil {
		if err := t.tx.QueryRowContext(t.ctx, openElsewhereQuery, oa.Machine, f.HolderCC, f.HolderLatest.Seq).Scan(&f.HolderOpenElsewhere); err != nil {
			return judge.TakeFacts{}, fmt.Errorf("쥔 대화의 다른 창 방문 읽기 실패: %w", err)
		}
	}
	return f, nil
}

// proveWindow 는 기계 machine 의 창 w 를 증표로 맞댄 결과다(쓰기 없음).
func (t *Tx) proveWindow(machine string, w LaunchWindow) (judge.WindowProof, error) {
	if !judge.WindowIDShape.MatchString(w.Window) {
		return judge.WindowUnknown, nil
	}
	credSHA, found, err := t.windowCred(machine, w.Window)
	switch {
	case err != nil:
		return 0, err
	case !found:
		return judge.WindowUnknown, nil
	case !credSHA.Valid:
		return judge.WindowRevoked, nil
	case !credMatches(credSHA.String, w.Cred):
		return judge.WindowMismatch, nil
	}
	return judge.WindowProven, nil
}

// windowCred 는 기계 machine 의 창 window 행의 증표 지문이다(found 가 거짓이면 행이 없다, 지문이 NULL 이면 폐기된 창이다).
func (t *Tx) windowCred(machine, window string) (sha sql.NullString, found bool, err error) {
	switch err := t.tx.QueryRowContext(t.ctx, `SELECT cred_sha FROM conversation_window WHERE machine_id = ? AND window_id = ?`,
		machine, window).Scan(&sha); {
	case errors.Is(err, sql.ErrNoRows):
		return sha, false, nil
	case err != nil:
		return sha, false, fmt.Errorf("창 행 읽기 실패: %w", err)
	}
	return sha, true, nil
}
