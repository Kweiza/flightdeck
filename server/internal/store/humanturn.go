package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/board"
	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
)

// 사람 차례의 세대(칸반 보드의 고르기 · 했어가 기대값으로 맞대는 값)를 원장의 이벤트 두 종류에서 파생한다 - 스키마 칸이 없다.
//
// ★ 왜 item.label 이 아니라 따로인가: item.label 은 예약 이벤트다(Tx.LogEvent) - 업무 트랜잭션이 커밋한 **뒤에** 별도 트랜잭션으로
// 흐르고, 그 쓰기가 실패하면 WARN 한 줄로 삼킨다(Store.LogEvent). 그러면 (1) 커밋과 이벤트 사이에 다른 쓰기 트랜잭션이 잠금을 잡아
// 「꼬리표는 사람 차례인데 진입 기록은 없는」 원장을 보고, (2) 기록이 영영 빠질 수 있다. 차례 판정은 쓰기 잠금 아래에서 확정돼야 하므로
// 두 종류는 그 꼬리표 · 노트를 쓰는 **같은 트랜잭션 안에** 넣는다(insertEvent - item.convention 과 같은 길). 그래서 행이 있으면
// 커밋된 것이고, 없으면 그 쓰기도 없다.
//
// ★ 순서의 축은 event.id 다. 이벤트 추가는 업무 쓰기와 같은 전역 잠금 아래에서만 일어나므로(event.go 의 ★) id 순서가 곧 커밋
// 순서다 - 시계(at)를 안 본다(판단의 at 은 잠금 밖에서 잰 값일 수 있다).
const (
	// EventItemHumanTurn 은 카드가 사람 차례(status:human, 옛 철자 status:owner 도)에 들어갔다는 것이다. 들어가게 한 꼬리표 쓰기
	// (fd label · /act 옮기기 · 등록 · 규약 이관 - 어느 길이든 store 의 꼬리표 쓰기 셋)와 같은 트랜잭션에 남는다.
	EventItemHumanTurn = "item.human_turn"
	// EventItemHumanAct 는 사람 동작(고르기 · 했어) 노트가 그 카드에 남았다는 것이다. 노트와 같은 트랜잭션에 남는다(새 길 /act 와
	// 옛 길 /judgments 둘 다 - service 가 노트 꼴로 가린다).
	EventItemHumanAct = "item.human_act"
	// EventItemAskerHandoff 는 열린 물은 차례의 받을 대화를 다른 대화로 넘겼다는 것이다(보드 넘기기 · pick 대기열 - HandAsker 하나가
	// 쓴다). 차례(처음 진입 id)는 그대로이고 물은 세션만 덮는다 - 진입 · 동작 기록으로 적지 않는다(진입이면 새 차례가 되어 알림 결박이
	// 끊기고, 동작이면 그 차례가 「답함」으로 읽힌다).
	EventItemAskerHandoff = "item.asker_handoff"
)

// humanTurnPayload 는 두 이벤트의 payload 다. item 은 자르지 않는다(맞대는 열쇠다). tx 는 같은 트랜잭션이라 늘 커밋이다.
func humanTurnPayload(itemID string, extra map[string]any) (string, error) {
	p := map[string]any{"item": itemID}
	for k, v := range extra {
		p[k] = v
	}
	buf, err := json.Marshal(markTxOutcome(p, true))
	if err != nil {
		return "", fmt.Errorf("사람 차례 기록 직렬화 실패: %w", err)
	}
	return string(buf), nil
}

// logHumanTurnEntry 는 꼬리표가 before 에서 after 로 바뀌며 사람 차례에 들어가면(judge.EntersHumanTurn) 같은 트랜잭션에 진입 기록을
// 넣는다. 들어가지 않으면 아무것도 안 한다. 꼬리표를 쓰는 store 의 자리(AddItem · SetLabels · WriteConvention)가 모두 부른다.
//
// writer 는 그 쓰기의 세션 id 다(세션 없는 쓰기면 빈 글). 진입 기록 payload 의 asker 칸에 그 차례의 물은 세션(judge.AskerOf 의 진입
// 사다리 - 쓴 대화 → 같은 카드 앞 차례의 물은 대화 → 띄운 대화(띄운 순간의 cc, item.dispatched_cc · 물려받은 쌍) → 만든 대화(만든 순간의
// cc, item.created_cc))을 **늘** 싣는다 - 정하지 못하면 null 이다(「물은 세션 없음」 - 빈 사다리). 칸이 없는 진입은 이 판 앞의 옛 차례뿐이라
// 셋(옛 · 없음 · 세션)이 원장에서 갈린다. dispatch_mark 칸에는 그 순간 카드의 띄움 표지(item.dispatched_mark)를 싣는다 - 다음 차례가 그 사이
// 카드를 다시 띄웠는지 잰다(judge.PreviousStands). 이벤트 세션 칸에는 원장에 있는 쓴 세션을 적는다. 세션 행 · 카드 칸 · 앞 차례는 이 Tx(전역 쓰기
// 잠금) 안에서 읽은 값이다(같은 쓰기가 띄운 것 포함). 원장에 없는 id 는 세션 없는 쓰기와 같다 - 클라이언트가 댄 id 로 물은 세션을 짓지
// 않는다. 기기 토큰 쓰기는 쓴 세션이 인증된 기계의 것이 아니면 사다리 전체가 없음이다(judge.AskerSessionOf 의 결박).
func (t *Tx) logHumanTurnEntry(project, itemID string, before, after []string, writer string) error {
	if !judge.EntersHumanTurn(before, after) {
		return nil
	}
	return t.EnterHumanTurn(project, itemID, writer)
}

// EnterHumanTurn 은 카드 (project, itemID)에 사람 차례 진입 기록 한 줄을 이 Tx 에 넣는다 - 꼬리표 쓰기의 진입(logHumanTurnEntry)과 꼬리표를
// 바꾸지 않는 진입(사람 동작의 정정 - 「새 차례 + 그 차례의 고르기」를 한 Tx 로)이 같은 사다리 · 같은 꼴로 쓴다. writer 는 그 쓰기의 세션
// id 다(세션 없는 쓰기면 빈 글 - 그러면 사다리 2 의 앞 차례 물은 대화가 이어진다). 같은 Tx 에서 지난 차례의 열린 보드 답 전달 줄을 덮는다
// (supersedeOffTurn - 새 차례에 옛 답이 배달되거나 옛 답의 수령이 새 물음을 닫지 않게).
func (t *Tx) EnterHumanTurn(project, itemID, writer string) error {
	m, mark, err := t.askerMaterial(project, itemID, writer, judge.LadderEntry)
	if err != nil {
		return err
	}
	sess := ""
	if m.Writer != nil {
		sess = m.Writer.ID
	}
	if err := t.insertHumanTurnEntry(project, itemID, sess, turnMark{known: true, asker: turnAskerOfSession(judge.AskerOf(m, judge.LadderEntry)),
		dispatch: &mark}); err != nil {
		return err
	}
	return t.supersedeOffTurn(project, itemID)
}

// ladderRow 는 사다리가 읽는 카드 한 줄이다(띄운 쌍 · 물려받은 쌍 · 띄움 표지 · 만든 세션과 그 cc · 생성 시각).
type ladderRow struct {
	own, inherited judge.Dispatch
	mark           string
	made, madeCC   string
	born           string
}

// ladderRowOf 는 카드 (project, itemID)의 사다리 줄을 이 Tx 에서 읽는다(기본 키 한 번).
func (t *Tx) ladderRowOf(project, itemID string) (ladderRow, error) {
	var disp, dispCC, inh, inhCC, mark, made, madeCC sql.NullString
	var out ladderRow
	if err := t.tx.QueryRowContext(t.ctx, `SELECT dispatched_by, dispatched_cc, inherited_by, inherited_cc, dispatched_mark, created_session,
		created_cc, created_at FROM item WHERE project = ? AND id = ?`, project, itemID).Scan(&disp, &dispCC, &inh, &inhCC, &mark, &made, &madeCC,
		&out.born); err != nil {
		return out, fmt.Errorf("사람 차례 사다리 재료 조회 실패(project=%q item=%q): %w", clip(project, 64), clip(itemID, 64), err)
	}
	out.own = judge.Dispatch{By: str(disp), CC: str(dispCC)}
	if out.own.By == "" {
		out.own.CC = "" // 짝으로만 뜻이 있다
	}
	out.inherited = judge.Dispatch{By: str(inh), CC: str(inhCC)}
	out.mark = str(mark)
	out.made, out.madeCC = str(made), str(madeCC)
	return out, nil
}

// askerMaterial 은 쓴 세션 writer 가 카드 (project, itemID)에 사람 차례 쓰기를 한다면의 물은 대화 사다리 재료(judge.AskerMaterial)와 그
// 카드의 지금 띄움 표지(item.dispatched_mark)를 이 Tx 에서 읽는다. 진입 기록(logHumanTurnEntry - LadderEntry)이 부른다. pick 대기열의
// 받을 대화(QueueTargetBy - LadderQueue)는 같은 조각(writerMaterial · fillDispatcher)으로 짓되 쓴 대화 몫을 세션당 한 번 읽는다.
//
// ★ 칸 순서대로 채우고 칸마다 judge.AskerSettled 로 멈춘다 - 적격 작성자가 있는 쓰기는 카드 줄(기본 키) 밖에 앞 차례 기록 · 다른 대화의
// 관측을 읽지 않는다(전역 쓰기 잠금 안의 비용). 카드 줄은 늘 읽는다 - 진입 기록이 싣는 띄움 표지다.
// ★ 대기열 사다리는 앞 차례 · 만든 대화 칸을 안 읽고, 띄운 대화 칸에 물려받은 쌍을 안 쓴다(judge.LadderDispatcher).
// ★ 앞 차례 칸은 judge.PreviousStands 가 서라고 할 때만 채운다.
func (t *Tx) askerMaterial(project, itemID, writer string, ladder judge.Ladder) (judge.AskerMaterial, string, error) {
	row, err := t.ladderRowOf(project, itemID)
	if err != nil {
		return judge.AskerMaterial{}, "", err
	}
	out, err := t.writerMaterial(writer)
	if err != nil {
		return out, row.mark, err
	}
	if judge.AskerSettled(out, ladder) {
		return out, row.mark, nil
	}
	if ladder == judge.LadderEntry {
		if out.Previous, err = t.previousAsker(project, itemID, row.born, out.Writer != nil, row.mark); err != nil {
			return out, row.mark, err
		}
		if judge.AskerSettled(out, ladder) {
			return out, row.mark, nil
		}
	}
	if err := t.fillDispatcher(&out, row, ladder); err != nil {
		return out, row.mark, err
	}
	if ladder != judge.LadderEntry || judge.AskerSettled(out, ladder) {
		return out, row.mark, nil
	}
	// 만든 대화: created_cc 가 없는 행(이 판 앞에 만든 카드)은 칸을 건너뛴다 - 지금 cc 로 짓지 않는다.
	if row.madeCC != "" {
		if out.Creator, err = t.turnSession(row.made, row.madeCC); err != nil {
			return out, row.mark, err
		}
	}
	return out, row.mark, nil
}

// writerMaterial 은 사다리 재료 가운데 카드와 무관한 칸이다: 쓴 대화(쓴 세션 행 writer - 그 행의 지금 cc 와 띄움 관측)와 토큰 기계.
func (t *Tx) writerMaterial(writer string) (judge.AskerMaterial, error) {
	var out judge.AskerMaterial
	var err error
	if out.Writer, err = t.turnSession(writer, ""); err != nil {
		return out, err
	}
	if p := t.principal(); p.Kind == auth.KindDevice {
		out.AuthMachine = p.MachineID
	}
	return out, nil
}

// fillDispatcher 는 사다리 재료 m 의 띄운 대화 칸을 카드 줄 row 에서 채운다(사다리 ladder 의 띄움 쌍 - judge.LadderDispatcher).
func (t *Tx) fillDispatcher(m *judge.AskerMaterial, row ladderRow, ladder judge.Ladder) error {
	disp := judge.LadderDispatcher(row.own, row.inherited, ladder)
	var err error
	m.Dispatcher, err = t.turnSession(disp.By, disp.CC)
	return err
}

// previousAsker 는 카드의 바로 앞 차례의 물은 대화 칸이다(judge.AskerMaterial.Previous). 앞 차례가 없거나 「없음」이거나 그 칸이 서지
// 않으면(judge.PreviousStands - 그 차례 뒤 카드를 다시 띄웠다) nil 이다. born 은 카드 생성 시각 글, mark 는 지금 띄움 표지다.
func (t *Tx) previousAsker(project, itemID, born string, sessionWrite bool, mark string) (*judge.TurnSession, error) {
	bornAt, err := parseTime(born)
	if err != nil {
		return nil, fmt.Errorf("사람 차례 카드 생성 시각 해석 실패(project=%q item=%q): %w", clip(project, 64), clip(itemID, 64), err)
	}
	prev, err := askedTurnOf(t.ctx, t.tx, project, itemID, bornAt)
	if err != nil || !prev.Known || prev.Asker == nil || !judge.PreviousStands(sessionWrite, prev.Dispatch, mark) {
		return nil, err
	}
	ps, err := t.turnSession(prev.Asker.Session, prev.Asker.CC)
	if err != nil || ps == nil || ps.Machine != prev.Asker.Machine { // 세션 행의 기계는 안 바뀐다 - 어긋나면 그 기록을 그 행으로 짓지 않는다
		return nil, err
	}
	return ps, nil
}

// insertHumanTurnEntry 는 진입 기록 한 줄이다(sess - 이벤트 세션 칸, mark - 물은 세션 칸).
func (t *Tx) insertHumanTurnEntry(project, itemID, sess string, mark turnMark) error {
	fields := map[string]any{}
	mark.put(fields)
	body, err := humanTurnPayload(itemID, fields)
	if err != nil {
		return err
	}
	return t.insertEvent(time.Now(), project, sess, EventItemHumanTurn, body)
}

// turnLaunchedQuery 는 한 대화(기계, cc)의 마지막 띄움 관측이다(증분 041 의 conversation_launch - 기본 키 한 번). 관측 순간의 하네스 ·
// attended 를 그대로 낸다 - 어느 세션 행이 남겼는지 · 그 행이 지금 어느 cc 인지 · 그 행의 지금 하네스와 무관하다
// (TestLaunchLookupReadsOnlyTheConversationRow).
const turnLaunchedQuery = `SELECT harness, attended FROM conversation_launch WHERE machine_id = ? AND cc_session_id = ?`

// turnSession 은 세션 id 의 물은 세션 판정 재료다(judge.TurnSession). 빈 id · 원장에 없는 id 는 nil 이다(오류가 아니다). cc 가 비지 않으면
// 물은 대화의 cc 를 그것으로 둔다(묶은 순간의 대화 - item.dispatched_cc · inherited_cc · created_cc · 앞 차례의 asker), 비면 그 행의 지금 cc 다.
// 조정 세션인가는 **그 대화(기계, cc)** 의 마지막 띄움 관측으로 잰다(turnLaunchedQuery). 그 대화의 관측이 없으면 Launched 가 nil 이다
// (부적격 - 추측하지 않는다). 이 판 앞의 띄움 칸(session.launched_*)은 안 읽는다: 칸은 행마다 마지막 하나라 rekey · 판 왕복 뒤 어느 cc 의
// 최신 관측인지 증명할 수 없다(DESIGN 「물은 세션」의 배포 노트 - 배포 때 떠 있던 조정 대화는 다음 SessionStart 까지 부적격이다).
func (t *Tx) turnSession(id, cc string) (*judge.TurnSession, error) {
	if id == "" {
		return nil, nil
	}
	conv, ok, err := t.sessionConversation(id)
	if err != nil || !ok {
		return nil, err
	}
	if cc == "" {
		cc = conv.CC
	}
	out := &judge.TurnSession{CardSession: judge.CardSession{ID: id, Machine: conv.Machine, CC: cc}}
	if cc == "" || conv.Machine == "" {
		return out, nil
	}
	var harness string
	var attended bool
	switch err := t.tx.QueryRowContext(t.ctx, turnLaunchedQuery, conv.Machine, cc).Scan(&harness, &attended); {
	case err == nil:
		out.Harness, out.Launched = harness, &attended
	case !errors.Is(err, sql.ErrNoRows):
		return nil, fmt.Errorf("사람 차례 세션의 띄움 관측 조회 실패(session=%q): %w", clip(id, 64), err)
	}
	return out, nil
}

// logLaunched 는 세션 행 id 의 띄움 관측을 그 순간의 대화(기계, cc)에 같은 Tx 로 고정한다(conversation_launch - 하네스 · attended · 시각을
// 함께, 같은 대화의 앞 관측을 덮는다). cc 가 빈 행(CLI)은 나중에 그 대화를 찾을 열쇠가 없어 남기지 않는다.
func (t *Tx) logLaunched(id string, attended bool, at time.Time) error {
	var machine, cc string
	var harness sql.NullString
	if err := t.tx.QueryRowContext(t.ctx, `SELECT machine_id, cc_session_id, harness FROM session WHERE id = ?`, id).
		Scan(&machine, &cc, &harness); err != nil {
		return fmt.Errorf("띄움 관측의 세션 조회 실패(id=%q): %w", clip(id, 64), err)
	}
	if machine == "" || cc == "" {
		return nil
	}
	if _, err := t.tx.ExecContext(t.ctx, `INSERT INTO conversation_launch(machine_id, cc_session_id, harness, attended, launched_at)
		VALUES (?, ?, ?, ?, ?) ON CONFLICT (machine_id, cc_session_id) DO UPDATE SET harness = excluded.harness,
		attended = excluded.attended, launched_at = excluded.launched_at`, machine, cc, str(harness), attended, fmtTime(at)); err != nil {
		return fmt.Errorf("띄움 관측 기록 실패(id=%q): %w", clip(id, 64), err)
	}
	return nil
}

// markDispatched 는 카드의 띄운 세션이 session 으로 정해진 쓰기와 같은 Tx 에서 그 세션 행의 지금 cc 를 item.dispatched_cc 에 남긴다(증분
// 035) - 그 카드의 작업자가 나중에 물으면 물은 대화는 띄운 순간의 이 대화다(부모가 그 사이 /clear 로 rekey 돼도 바뀌지 않는다). 같은 쓰기에서
// 띄움 표지(item.dispatched_mark - 증분 040)를 새로 정한다 - 같은 대화가 다시 띄워도 바뀐다(judge.PreviousStands).
func (t *Tx) markDispatched(project, itemID, session string) error {
	conv, _, err := t.sessionConversation(session)
	if err != nil {
		return err
	}
	if _, err := t.tx.ExecContext(t.ctx, `UPDATE item SET dispatched_cc = ?, dispatched_mark = ? WHERE project = ? AND id = ?`, nullStr(conv.CC),
		NewID(), project, itemID); err != nil {
		return fmt.Errorf("띄운 대화 기록 실패(project=%q item=%q): %w", clip(project, 64), clip(itemID, 64), err)
	}
	return nil
}

// markInherited 는 후속 카드가 원래 카드에서 물려받은 띄운 대화(세션 · 그 띄운 순간의 cc)를 같은 Tx 에서 item.inherited_by · inherited_cc
// 에 남긴다(증분 040). 받은 값 그대로다 - 지금 값으로 다시 짓지 않는다. 고정 주소(둘 다 있음)가 아니면 남기지 않는다(judge.Heritable 이 이미
// 거른 값이다 - 여기는 마지막 방어다).
func (t *Tx) markInherited(project, itemID string, d judge.Dispatch) error {
	if d.By == "" || d.CC == "" {
		return nil
	}
	if _, err := t.tx.ExecContext(t.ctx, `UPDATE item SET inherited_by = ?, inherited_cc = ? WHERE project = ? AND id = ?`, d.By, d.CC,
		project, itemID); err != nil {
		return fmt.Errorf("물려받은 띄운 대화 기록 실패(project=%q item=%q): %w", clip(project, 64), clip(itemID, 64), err)
	}
	return nil
}

// markCreated 는 카드를 만든 세션 session(원장에 있는 세션)의 지금 cc 를 같은 Tx 에서 item.created_cc 에 남긴다(증분 040) - 사람 차례 진입
// 사다리의 만든 대화 칸이다. 만든 순간의 대화로 고정한다(그 뒤 /clear 로 rekey 돼도 바뀌지 않는다). cc 가 빈 세션(CLI)은 칸을 비워 둔다.
func (t *Tx) markCreated(project, itemID, session string) error {
	conv, _, err := t.sessionConversation(session)
	if err != nil || conv.CC == "" {
		return err
	}
	if _, err := t.tx.ExecContext(t.ctx, `UPDATE item SET created_cc = ? WHERE project = ? AND id = ?`, conv.CC, project, itemID); err != nil {
		return fmt.Errorf("만든 대화 기록 실패(project=%q item=%q): %w", clip(project, 64), clip(itemID, 64), err)
	}
	return nil
}

// HeritableOf 는 카드 (project, itemID)를 마무리하며 만드는 후속이 물려받을 띄운 대화다(judge.Heritable - 카드 자신의 띄운 쌍, 없으면 그
// 카드가 물려받은 쌍, 고정 주소만). 원장에 없는 카드는 빈 값이다(오류가 아니다). 이 Tx 에서 읽는다.
func (t *Tx) HeritableOf(project, itemID string) (judge.Dispatch, error) {
	row, err := t.ladderRowOf(project, itemID)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return judge.Dispatch{}, nil
	case err != nil:
		return judge.Dispatch{}, err
	}
	return judge.Heritable(row.own, row.inherited), nil
}

// 진입 기록 · 이동이 이어 남긴 기록 payload 의 칸이다: 물은 세션(asker), 이동이 이어 남긴 경계 표지(carried_turn - 그 차례의 처음 진입 id),
// 이동이 이어 남긴 넘기기 갈래(asker_handed - 옛 프로젝트에서 넘겨받은 물은 세션이면 board · pick).
const (
	turnAskerKey    = "asker"
	turnCarriedKey  = "carried_turn"
	turnHandedKey   = "asker_handed"
	turnDispatchKey = "dispatch_mark"
)

// turnMark 는 진입 기록 · 이동이 이어 남긴 기록에 싣는 물은 세션 칸이다.
//   - known 거짓: asker 칸을 안 싣는다 - 물은 세션 기록이 없는 옛 차례를 이동이 이어 남길 때뿐이다(꼬리표 쓰기의 진입은 늘 싣는다).
//   - known 참: asker 칸에 물은 세션을 싣는다(nil 이면 null - 「물은 세션 없음」).
//   - dispatch: nil 이 아니면 dispatch_mark 칸에 카드의 띄움 표지(item.dispatched_mark, 띄운 적 없으면 빈 글)를 싣는다 - 다음 차례의 앞
//     차례 칸이 서는지(judge.PreviousStands)를 잰다. 진입 기록 · 넘기기 · 이동이 이어 남긴 기록이 싣는다(이동은 그 카드 행의 칸을 그대로 옮긴다).
//   - carried: 이동이 이어 남긴 기록이다 - carried_turn 칸(origin - 그 차례의 처음 진입 id, 모르면 0)을 싣는다. 이 칸이 있는 동작 기록이
//     새 프로젝트에서 물은 세션의 경계다(askedTurnOf). handed 가 비지 않으면 asker_handed 칸도 싣는다 - 넘겨받은 물은 세션이 이동 뒤에도
//     넘겨받은 것으로 읽힌다(관문의 handed_off 거절 꼴).
type turnMark struct {
	known    bool
	asker    *model.TurnAsker
	dispatch *string
	carried  bool
	origin   int64
	handed   string
}

func (m turnMark) put(fields map[string]any) {
	if m.known {
		fields[turnAskerKey] = m.asker
	}
	if m.dispatch != nil {
		fields[turnDispatchKey] = *m.dispatch
	}
	if m.carried {
		fields[turnCarriedKey] = m.origin
		if m.handed != "" {
			fields[turnHandedKey] = m.handed
		}
	}
}

// turnAskerOf 는 payload 의 물은 세션이다. known 은 그 차례가 물은 세션을 정했는가다: asker 칸이 없으면 거짓(옛 차례), null 이면 참 ·
// nil(없음), 온전한 열쇠면 참 · 그 세션이다. 꼴이 어긋나면(못 읽음 · 빈 열쇠) 거짓이다 - 못 읽은 것을 남의 세션이나 「없음」으로 짓지 않고
// 그 차례는 예전 사다리로 간다.
func turnAskerOf(payload string) (asker *model.TurnAsker, known bool) {
	raw, ok, err := payloadTopRaw(payload, turnAskerKey)
	if err != nil || !ok {
		return nil, false
	}
	if string(raw) == "null" {
		return nil, true
	}
	var a model.TurnAsker
	if json.Unmarshal(raw, &a) != nil || a.Session == "" || a.Machine == "" || a.CC == "" {
		return nil, false
	}
	return &a, true
}

// dispatchOf 는 기록 payload 의 dispatch_mark 칸(띄움 표지)이다: 칸이 없거나 글이 아니면 nil(모름), 빈 글이면 띄운 적 없음이다. 순수 함수다.
func dispatchOf(payload string) *string {
	raw, ok, err := payloadTopRaw(payload, turnDispatchKey)
	if err != nil || !ok {
		return nil
	}
	var m string
	if json.Unmarshal(raw, &m) != nil {
		return nil
	}
	return &m
}

// askedTurn 은 카드 하나의 지금 물은 차례 묶음이다(askedTurnOf).
//   - Origin: 그 차례의 처음 진입 기록 id(이동이 이어 남긴 기록은 carried_turn 으로 그 값을 잇는다 - 이동을 건너도 같은 차례). 0 이면 이
//     카드의 차례 기록이 없다. 알림이 난 차례와 지금 차례를 이 값으로 맞댄다(notification.turn).
//   - Known · Asker: 그 차례의 물은 세션(turnAskerOf - 넘기기가 있으면 그 받을 대화).
//   - Mark: 물은 세션을 정한 기록의 id(진입 · 이동 경계 · 넘기기 가운데 마지막) - 물은 세션의 세대다. 넘기기 · 이동이 바꾼다.
//   - Handed: 지금 물은 세션이 넘겨받은 것이면 그 갈래(judge.HandedBoard · HandedPick), 아니면 빈 글.
//   - Dispatch: 물은 세션을 정한 기록(Mark)이 실은 띄움 표지(dispatchOf - nil 이면 모름).
type askedTurn struct {
	Origin   int64
	Known    bool
	Asker    *model.TurnAsker
	Mark     int64
	Handed   string
	Dispatch *string
}

// askedTurnOf 는 읽는 면 q 에서 카드 (project, item) 의 물은 차례 묶음을 읽는다. born 은 지금 카드의 생성 시각이다. 고르기 노트 · 동작
// 이름은 읽지 않는다(humanTurnOf 보다 좁은 읽기 - 사다리를 짓는 자리마다 부르므로 노트 행 해석이 그 카드의 초인종을 막지 않게).
//
// ★ 경계: 마지막 진입 기록 뒤에 이동이 이어 남긴 동작 기록(carried_turn 칸)이 있으면 그 가운데 마지막 것, 없으면 마지막 진입 기록이다 - 마지막
// 동작 하나가 아니다. 이동 뒤 옛 길(/judgments)의 사람 동작이 더 붙어도 경계는 이어 남긴 기록에 남는다(새 프로젝트에 같은 id 로 살다 떠난
// 옛 카드의 진입이 되살아나지 않는다).
// ★ 경계 기록이 지금 카드보다 이르면(RecordOfCard) 같은 좌표에 살다 떠난 옛 카드의 것이라 기록 없음이다 - 같은 id 로 다시 만든 카드가 옛
// 카드의 물은 세션을 읽지 않는다. 시각을 못 읽어도 기록 없음이다(못 읽은 기록을 이 카드의 것으로 짓지 않는다).
// ★ 넘기기: 경계 기록 r 뒤의 마지막 넘기기가 같은 차례(turn == Origin)이면 물은 세션은 그 받을 대화다(askedTurnFrom).
// 경계 규칙은 askedTurnFrom 하나이고 일괄 읽기(askedTurnsIn)와 같이 쓴다. 문장은 따로다 - 이 읽기는 쓰기 Tx(전역 쓰기 잠금 안)에서도 돌고,
// 쓰기 Tx 의 칸 관문은 배열 인자(일괄 문장의 unnest)를 받지 않는다.
func askedTurnOf(ctx context.Context, q Reader, project, itemID string, born time.Time) (askedTurn, error) {
	fail := func(what string, err error) (askedTurn, error) {
		return askedTurn{}, fmt.Errorf("물은 차례 %s 조회 실패(project=%q item=%q): %w", what, clip(project, 64), clip(itemID, 64), err)
	}
	var entry, boundary, handoff turnRecord
	switch err := q.QueryRowContext(ctx, humanTurnEntrySQL, project, itemID).Scan(&entry.id, &entry.at, &entry.payload); {
	case errors.Is(err, sql.ErrNoRows):
	case err != nil:
		return fail("진입 기록", err)
	}
	switch err := q.QueryRowContext(ctx, humanTurnBoundarySQL, project, itemID, entry.id.Int64).
		Scan(&boundary.id, &boundary.at, &boundary.payload); {
	case errors.Is(err, sql.ErrNoRows):
	case err != nil:
		return fail("이동 경계", err)
	}
	switch err := q.QueryRowContext(ctx, humanTurnHandoffSQL, project, itemID, max(entry.id.Int64, boundary.id.Int64)).
		Scan(&handoff.id, &handoff.at, &handoff.payload); {
	case errors.Is(err, sql.ErrNoRows):
	case err != nil:
		return fail("넘기기", err)
	}
	return askedTurnFrom(entry, boundary, handoff, born), nil
}

// turnRecord 는 물은 차례 경계를 정하는 기록 한 줄(event 의 id · at · payload)이다. 기록이 없으면 id 가 NULL 이다.
type turnRecord struct {
	id      sql.NullInt64
	at      sql.NullString
	payload sql.NullString
}

// askedTurnFrom 은 마지막 진입 기록 entry, 그 뒤 이동이 이어 남긴 마지막 기록 boundary, 그 둘 뒤의 마지막 넘기기 handoff 에서 카드(생성 시각
// born)의 물은 차례 묶음을 짓는다(askedTurnOf 의 경계 규칙 - 한 카드 읽기 · 일괄 읽기 askedTurnsIn · 내림 관문이 이 하나를 지난다). 경계
// 기록 r(boundary, 없으면 entry)이 차례 · 물은 세션 · 세대를 정하고, 넘기기는 r 뒤 · 같은 차례 · 온전한 꼴일 때만 물은 세션과 세대를
// 덮는다 - 못 읽은 넘기기는 없는 것으로 본다(남의 대화로 짓지 않는다). r 이 이 카드의 것이 아니면(RecordOfCard) 넘기기도 안 본다.
// 순수 함수다.
func askedTurnFrom(entry, boundary, handoff turnRecord, born time.Time) askedTurn {
	r := entry
	if boundary.id.Valid {
		r = boundary
	}
	if !r.id.Valid || r.id.Int64 == 0 {
		return askedTurn{}
	}
	if stamp, err := recordTime(r.at); err != nil || stamp.IsZero() || !RecordOfCard(stamp, born) {
		return askedTurn{}
	}
	out := askedTurn{Origin: r.id.Int64, Mark: r.id.Int64}
	if raw, ok, err := payloadTopRaw(r.payload.String, turnCarriedKey); err == nil && ok {
		var origin int64
		if json.Unmarshal(raw, &origin) == nil && origin > 0 {
			out.Origin = origin
		}
	}
	out.Asker, out.Known = turnAskerOf(r.payload.String)
	out.Dispatch = dispatchOf(r.payload.String)
	if out.Known && out.Asker != nil {
		out.Handed = handedOf(r.payload.String, turnHandedKey)
	}
	if !handoff.id.Valid || handoff.id.Int64 <= r.id.Int64 {
		return out
	}
	if a, via, ok := handoffOf(handoff.payload.String, out.Origin); ok {
		out.Asker, out.Known, out.Mark, out.Handed = a, true, handoff.id.Int64, via
		out.Dispatch = dispatchOf(handoff.payload.String)
	}
	return out
}

// handoffOf 는 넘기기 기록 payload 가 차례 origin 의 온전한 넘기기면 그 받을 대화와 갈래다. 차례가 다르거나(다시 물은 뒤의 옛 넘기기는
// SQL 이 거르지만 경계를 이동이 다시 그은 경우) 꼴이 어긋나면(받을 대화 세 칸 · 갈래 중 하나라도 못 읽음) ok 가 거짓이다. 순수 함수다.
func handoffOf(payload string, origin int64) (asker *model.TurnAsker, via string, ok bool) {
	raw, found, err := payloadTopRaw(payload, handoffTurnKey)
	if err != nil || !found {
		return nil, "", false
	}
	var turn int64
	if json.Unmarshal(raw, &turn) != nil || turn != origin {
		return nil, "", false
	}
	a, known := turnAskerOf(payload)
	if !known || a == nil {
		return nil, "", false
	}
	via = handedOf(payload, handoffViaKey)
	if via == "" {
		return nil, "", false
	}
	return a, via, true
}

// handedOf 는 payload 의 갈래 칸 key 가 아는 갈래(judge.HandedBoard · HandedPick)면 그 값, 아니면 빈 글이다. 순수 함수다.
func handedOf(payload, key string) string {
	v, ok, err := payloadTopString(payload, key)
	if err != nil || !ok || (v != judge.HandedBoard && v != judge.HandedPick) {
		return ""
	}
	return v
}

// askedTurnsSQL 은 askedTurnOf 의 일괄판이다: 한 프로젝트의 카드 id 묶음마다 마지막 진입 기록, 그 뒤 이동이 이어 남긴 마지막 기록, 그 둘
// 뒤의 마지막 넘기기를 한 문장으로 읽는다(humanTurnEntrySQL · humanTurnBoundarySQL · humanTurnHandoffSQL 과 같은 세 범위 · 같은 「앞 기록
// id 뒤」 규칙 - lastHumanTurnsSQL 과 같은 꼴). 카드마다 문장 셋을 내면 수신함 · 추천이 물은 차례 카드 수에 비례해 질의한다. 읽기 스냅숏 ·
// 내림 Tx 전용이다(배열 인자).
const askedTurnsSQL = `SELECT t.item, e.id, e.at, e.payload, b.id, b.at, b.payload, h.id, h.at, h.payload FROM unnest(?::text[]) AS t(item)
	LEFT JOIN LATERAL (SELECT id, at, payload FROM event
		WHERE project = ? AND kind = 'item.human_turn' AND (payload::json ->> 'item') = t.item
		ORDER BY id DESC LIMIT 1) e ON true
	LEFT JOIN LATERAL (SELECT id, at, payload FROM event
		WHERE project = ? AND kind = 'item.human_act' AND (payload::json ->> 'item') = t.item AND id > COALESCE(e.id, 0)
		AND (payload::json ->> 'carried_turn') IS NOT NULL
		ORDER BY id DESC LIMIT 1) b ON true
	LEFT JOIN LATERAL (SELECT id, at, payload FROM event
		WHERE project = ? AND kind = 'item.asker_handoff' AND (payload::json ->> 'item') = t.item
		AND id > GREATEST(COALESCE(e.id, 0), COALESCE(b.id, 0))
		ORDER BY id DESC LIMIT 1) h ON true`

// askedTurnsBatch 는 askedTurnsIn 이 한 문장으로 읽는 카드 수다.
const askedTurnsBatch = 200

// askedTurnsIn 은 프로젝트 project 의 카드 born(id → 지금 카드의 생성 시각)마다 물은 차례 묶음을 읽는다(askedTurnOf 의 일괄판 - 경계 규칙은
// askedTurnFrom 하나). 묶음마다 문장 하나다(카드 수가 아니라 묶음 수만큼 질의한다). 읽기 오류는 오류다.
func askedTurnsIn(ctx context.Context, q Reader, project string, born map[string]time.Time) (map[string]askedTurn, error) {
	out := make(map[string]askedTurn, len(born))
	err := eachAskedTurnRecords(ctx, q, project, born, func(item string, entry, boundary, handoff turnRecord) {
		out[item] = askedTurnFrom(entry, boundary, handoff, born[item])
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// eachAskedTurnRecords 는 askedTurnsSQL 의 행 순회다: 카드 born 의 id 마다 세 기록(진입 · 이동 경계 · 넘기기)을 fn 에 준다. 일괄 읽기
// (askedTurnsIn)와 내림 관문(handoffDownRefusal - 넘기기를 읽는 꼴과 안 읽는 꼴을 맞댄다)이 같은 문장 · 같은 순서로 읽는다.
func eachAskedTurnRecords(ctx context.Context, q Reader, project string, born map[string]time.Time,
	fn func(item string, entry, boundary, handoff turnRecord)) error {
	ids := slices.Sorted(maps.Keys(born)) // 질의 순서를 고정한다(같은 입력에 같은 질의)
	for len(ids) > 0 {
		n := min(len(ids), askedTurnsBatch)
		args := []any{ids[:n:n], project, project, project}
		ids = ids[n:]
		if err := eachRow(ctx, q, askedTurnsSQL, args, "물은 차례 일괄", func(r *rowSet) error {
			var item string
			var entry, boundary, handoff turnRecord
			if err := r.Scan(&item, &entry.id, &entry.at, &entry.payload, &boundary.id, &boundary.at, &boundary.payload,
				&handoff.id, &handoff.at, &handoff.payload); err != nil {
				return err
			}
			fn(item, entry, boundary, handoff)
			return nil
		}); err != nil {
			return err
		}
	}
	return nil
}

// cardAsked 는 카드 상태(꼬리표 원문 labelsJSON · 상태 state · 생성 시각 born)에서 읽는 지금 물은 차례다: 닫히지 않은 물은 차례
// (judge.AskedTurnOpen - 선점은 안 본다)면 그 차례의 제한 · 처음 진입 id · 세대 · 넘기기 갈래, 아니면 빈 값(제한 없음 · 0)이다. 꼬리표
// 칸을 해석하지 못하면 차례를 모르므로 빈 값이다. 사다리 재료(DoorbellCardIn) · 알림의 차례 묶음(Tx.Notify) · 관문(AskedTurn)이 이
// 하나로 읽는다.
func cardAsked(ctx context.Context, q Reader, project, itemID, labelsJSON, state string, born time.Time) (judge.AskedOpen, error) {
	if !cardTurnOpen(labelsJSON, state) {
		return judge.AskedOpen{}, nil
	}
	at, err := askedTurnOf(ctx, q, project, itemID, born)
	if err != nil {
		return judge.AskedOpen{}, err
	}
	return at.open(), nil
}

// cardTurnOpen 은 카드 행 칸(꼬리표 원문 · 상태)이 닫히지 않은 물은 차례(judge.AskedTurnOpen)인가다. 꼬리표를 못 읽으면 거짓이다.
func cardTurnOpen(labelsJSON, state string) bool {
	var ls []string
	return !model.ItemState(state).Closed() && json.Unmarshal([]byte(labelsJSON), &ls) == nil && judge.AskedTurnOpen(ls)
}

// open 은 물은 차례 묶음의 판정 재료다(물은 세션 제한 · 처음 진입 id · 세대 · 넘기기 갈래 - cardAsked 의 값).
func (at askedTurn) open() judge.AskedOpen {
	lim := judge.AskedLimit{Only: at.Known}
	if a := at.Asker; a != nil {
		lim.Asker = &judge.CardSession{ID: a.Session, Machine: a.Machine, CC: a.CC}
	}
	return judge.AskedOpen{Turn: at.Origin, Asked: lim, Mark: at.Mark, Handed: at.Handed}
}

// RecordHumanAct 는 사람 동작(고르기 · 했어) 노트 judgmentID 가 항목에 남았다는 기록을 같은 트랜잭션에 넣는다. 어떤 노트가 사람
// 동작인지는 부른 쪽(service 의 board.HumanNoteAct)이 가린다.
func (t *Tx) RecordHumanAct(project, itemID, judgmentID, act string) error {
	_, err := t.RecordHumanActAs(project, itemID, judgmentID, act, HumanActMeta{})
	return err
}

// RecordHumanActAs 는 RecordHumanAct 에 출처(meta - 채팅이면 쓴 대화 · 순번 · 해석 · 가린 인용)를 싣는다. 출처 칸은 동작 기록 payload 에만
// 남는다 - 읽기는 humanActMetaOf 한 자리다(보드 · fd show · notices 의 최근 고름 · /act 의 「같은 대화의 나중 말」 판정). 그 기록의 id 를
// 낸다(보드 답 전달 줄이 어느 고르기인지 가리키는 값 - EnqueueAnswerDelivery).
func (t *Tx) RecordHumanActAs(project, itemID, judgmentID, act string, meta HumanActMeta) (int64, error) {
	return t.recordHumanActAt(time.Now(), false, project, itemID, judgmentID, act, meta, nil)
}

// HumanActMeta 는 사람 동작 기록의 출처 칸이다. Via 가 채팅(model.HumanActViaChat)이 아니면 다른 칸은 싣지 않는다(보드 동작은 지금 꼴 그대로).
//   - Machine · CC: 그 답을 쓴 대화(기계, cc) - 같은 대화의 채팅끼리만 「나중 말이 이긴다」를 가르는 열쇠다.
//   - Seq: 그 대화 안의 프롬프트 순번(클라이언트의 접수 순번) - 같은 대화의 두 답 가운데 나중 말을 가른다.
//   - Interp · Quote: 해석 갈래(exact · batch · confirmed · tool)와 가린 뒤 자른 인용(서버가 다시 가린 값).
type HumanActMeta struct {
	Via, Machine, CC, Interp, Quote string
	Seq                             int64
}

// put 은 출처 칸을 payload 칸 fields 에 싣는다. 보드 출처(빈 글 포함)는 아무것도 안 싣는다 - 출처 칸 없는 기록은 보드로 읽힌다(humanActMetaOf).
func (m HumanActMeta) put(fields map[string]any) {
	if model.HumanActVia(m.Via) != model.HumanActViaChat {
		return
	}
	fields[humanActViaKey] = model.HumanActViaChat
	fields[humanActCCKey] = m.CC
	fields[humanActMachineKey] = m.Machine
	fields[humanActSeqKey] = m.Seq
	if m.Interp != "" {
		fields[humanActInterpKey] = m.Interp
	}
	if m.Quote != "" {
		fields[humanActQuoteKey] = m.Quote
	}
}

// metaOfTurn 은 읽은 사람 차례의 출처를 기록 꼴로 되돌린다 - 이동의 잇기(carryHumanTurn)가 옛 동작의 출처를 새 프로젝트로 그대로 옮긴다.
func metaOfTurn(h model.HumanTurn) HumanActMeta {
	return HumanActMeta{Via: h.Via, Machine: h.ViaMachine, CC: h.ViaCC, Seq: h.ViaSeq}
}

// recordHumanActAt 은 RecordHumanAct 의 몸이다(기록 시각 at). 이동의 잇기(carryHumanTurn)가 옛 기록의 시각을 그대로 싣는다 - 차례의
// 순서는 event.id 이고 시각은 「그 동작이 언제였나」(back_at)만 말한다. atUnknown 이면 at 은 옛 시각을 못 읽어 대신 넣은 하한이다 -
// payload 의 at_unknown 이 그 사실을 행에 남긴다(「기록 없음」으로 넣은 하한과 가른다).
//
// carry 가 nil 이 아니면 이동이 이어 남기는 기록이다: 옛 차례의 물은 세션 칸과 경계 표지를 싣는다(turnMark).
func (t *Tx) recordHumanActAt(at time.Time, atUnknown bool, project, itemID, judgmentID, act string, meta HumanActMeta,
	carry *turnMark) (int64, error) {
	fields := map[string]any{"judgment": judgmentID, "mode": act}
	if atUnknown {
		fields["at_unknown"] = true
	}
	meta.put(fields)
	if carry != nil {
		carry.put(fields)
	}
	body, err := humanTurnPayload(itemID, fields)
	if err != nil {
		return 0, err
	}
	return t.insertEventID(at, project, "", EventItemHumanAct, body)
}

// HumanTurn 은 쓰기 트랜잭션 안에서 읽은 항목의 사람 차례 세대다(잠금 아래의 재판정).
func (t *Tx) HumanTurn(project, itemID string) (model.HumanTurn, error) {
	return humanTurnOf(t.ctx, t.tx, project, itemID)
}

// humanTurnOf 는 HumanTurn 의 몸이다(읽는 면 q - ReadTx 스냅숏도 같은 판정으로 읽는다). 그 항목의 마지막 진입 기록, 그 뒤의 마지막
// 동작 기록, 그 기록이 가리키는 노트(고른 보기 - model.HumanTurn.Note)를 읽는다.
//
// ★ 항목 키로 바로 찾는다(증분 023 의 event_human_turn_by_item - (project, kind, payload 의 item, id)). 문장마다 그 항목의 행 범위
// 끝 하나만 읽는다 - 프로젝트의 진입 · 동작 이력이 길어도 쓰기 잠금을 쥐는 시간이 그것에 비례하지 않는다.
//
// ★ 배포 전 카드(세대 0 - 진입 기록이 없다)에 동작 기록도 없으면 「기록 없음」을 「안 골랐다」로 확정하지 않는다: 세션 없는 고르기
// 노트가 하나라도 걸려 있으면 그 노트로 「이미 골랐다」고 본다(legacyChoiceNote). 그 노트가 이 차례의 것인지 지난 차례의 것인지
// 가를 기록이 없어서다 - 옛 보드가 노트만 쓰고 꼬리표에서 실패한 채 배포되면 같은 차례에 두 번째 고르기가 들어간다. 명시적으로
// 다시 물으면(진입 기록이 생긴다) 세대가 0 이 아니게 돼 고를 수 있다.
func humanTurnOf(ctx context.Context, q Reader, project, itemID string) (model.HumanTurn, error) {
	out, _, err := humanTurnRecords(ctx, q, project, itemID)
	return out, err
}

// HumanTurnStamps 는 카드 하나의 사람 차례 두 기록(마지막 진입 · 그 진입 뒤 마지막 동작)의 시각 원문이다(기록이 없으면 NULL) -
// 쓰는 쪽(carryHumanTurn)과 읽는 쪽(readLastHumanTurns → 칸반 turn_at · back_at)이 같은 두 문장 규칙으로 읽고, 해석은 둘 다 이 값의
// 사슬(TurnAt · BackAt - humanTurnChain) 하나로 한다. 세대 판정은 시각을 안 보므로 시각 칸이 망가져도 고르기 · 했어의 세대 판정은 선다.
// ActAtUnknown 은 동작 기록 payload 의 at_unknown 표지다(이동이 옛 시각을 못 읽어 하한을 싣고 남긴 기록 - atUnknownMarked).
type HumanTurnStamps struct {
	Entry, Act   sql.NullString
	ActAtUnknown bool
}

// found 는 두 기록 중 하나라도 있는가다.
func (s HumanTurnStamps) found() bool { return s.Entry.Valid || s.Act.Valid }

// TurnAt 은 할 일 카드가 마지막으로 사람 차례에 들어간 때다(칸반 turn_at): 마지막 진입 하나만 쓴다(동작은 안 본다 - 안 쓰는 고리는
// 해석하지 않는다). 없으면 영 시각이다. unknown 이면 진입 기록은 있는데 그 시각을 믿을 수 없다(못 읽음 · 지금 뒤) - 「기록 없음」과 가른다.
// born 은 지금 카드의 생성 시각, now 는 읽는 때다. 순수 함수다.
func (s HumanTurnStamps) TurnAt(born, now time.Time) (at time.Time, unknown bool) {
	return humanTurnChain(born, now, turnLink{s.Entry, false})
}

// BackAt 은 돌아간 카드가 조정자에게 돌아간 때다(칸반 back_at · 이동이 이어 남기는 동작의 시각): 마지막 동작, 못 쓰면 마지막 진입, 그것도
// 못 쓰면 born 이다. 앞 것은 뒤 것의 뒤에 오므로 사슬의 어느 고리든 돌아간 때의 하한이고, 늘 시각을 낸다. unknown 이면 고른 하한이
// 「기록 없음」이 아니라 「못 읽음」 때문이다(이어 받은 at_unknown 표지 포함). 순수 함수다.
func (s HumanTurnStamps) BackAt(born, now time.Time) (at time.Time, unknown bool) {
	at, unknown = humanTurnChain(born, now, turnLink{s.Act, s.ActAtUnknown}, turnLink{s.Entry, false})
	if at.IsZero() {
		at = born
	}
	return at, unknown
}

// turnLink 는 사슬의 고리 하나다: 기록 칸의 시각 원문과, 그 기록 자신이 「옛 시각을 못 읽고 넣은 하한」이라는 표지다.
type turnLink struct {
	stamp   sql.NullString
	unknown bool
}

// humanTurnChain 은 사람 차례 시각 사슬이다 - 고리를 앞에서부터 보고 처음으로 쓸 수 있는 고리의 시각을 낸다(없으면 영 시각). 고리마다:
//
//   - 기록 없음(SQL NULL): 다음 고리로 간다(unknown 을 세우지 않는다).
//   - 시각을 못 읽음(빈 글 · 망가진 글 - recordTime 오류): unknown 을 세우고 다음 고리로 간다.
//   - 지금(now) 뒤: 아직 오지 않은 때다(2099 같은 망가진 값) - unknown 을 세우고 다음 고리로 간다.
//   - 생성(born) 앞: 같은 좌표에 살다 떠난 옛 카드의 기록이다(RecordOfCard) - 이 카드의 기록이 아니니 「없음」으로 다음 고리로 간다.
//     옛 카드의 기록인지 망가진 이른 시각인지는 원장으로 가를 수 없어 「없음」 쪽으로 접는다 - 그래도 다음 고리가 하한이라 순서를 지어 내지 않는다.
//   - 그 밖: 그 시각을 쓴다. 그 고리의 표지(at_unknown)를 unknown 에 잇는다(이동이 하한을 싣고 남긴 기록은 다음 이동에서도 「모름」이다).
//
// 앞 고리를 못 써서 뒤 고리로 가더라도 그 뒤 고리는 해석한다 - 쓰지 않는 고리(앞에서 이미 시각을 고른 뒤)는 해석하지 않는다: 망가진
// 옛 기록이 그 뒤에 남은 성한 기록을 가리지 않는다. 경계(이동이 이어 남긴 기록)는 event.id 로 SQL 이 가른다(진입 뒤 동작만 - 경계 앞의
// 진입은 경계 동작이 성하면 안 읽힌다). 순수 함수다.
func humanTurnChain(born, now time.Time, links ...turnLink) (at time.Time, unknown bool) {
	for _, l := range links {
		t, err := recordTime(l.stamp)
		switch {
		case err != nil:
			unknown = true
		case t.IsZero():
		case t.After(now):
			unknown = true
		case !RecordOfCard(t, born):
		default:
			return t, unknown || l.unknown
		}
	}
	return time.Time{}, unknown
}

// RecordOfCard 는 시각 at 의 사람 차례 기록이 생성 시각 born 인 지금 카드의 것인가다 - 같은 좌표(project/id)의 옛 카드를 옮기고 다시
// 만들면 옛 카드의 기록이 그 프로젝트 원장에 남는데, 그것은 새 카드의 것이 아니다. 만들며 사람 차례로 든 카드의 진입은 생성과 같은 Tx
// 라 생성 시각과 같거나 늦다. 사슬(humanTurnChain)과 대시보드의 진입 창(service.turnEntries)이 이 하나로 가린다. 순수 함수다.
func RecordOfCard(at, born time.Time) bool { return !at.Before(born) }

// atUnknownMarked 는 동작 기록 payload 의 at_unknown 표지가 섰는가다(recordHumanActAt 이 JSON 불리언 true 로 쓴다). 키가 있는데 값이
// false 가 아니면(문자열 · null 같은 남이 쓴 꼴, payload 를 못 읽음 포함) 섰다고 본다 - 「모름」을 「앎」으로 접지 않는 쪽이다. 순수 함수다.
func atUnknownMarked(payload string) bool {
	raw, ok, err := payloadTopRaw(payload, "at_unknown")
	if err != nil {
		return true
	}
	return ok && string(raw) != "false"
}

// humanTurnRecords 는 humanTurnOf 의 몸이다 - 세대와 함께 그 두 기록의 시각 원문(HumanTurnStamps)을 낸다. 이동의 잇기(carryHumanTurn)가
// 옛 시각을 새 프로젝트로 옮기는 데 쓴다(쓰기 Tx 의 원장 칸 관문을 지나는 한 항목 문장 둘 - 묶음 문장이 아니다).
func humanTurnRecords(ctx context.Context, q Reader, project, itemID string) (model.HumanTurn, HumanTurnStamps, error) {
	var out model.HumanTurn
	var at HumanTurnStamps
	fail := func(what string, err error) (model.HumanTurn, HumanTurnStamps, error) {
		return model.HumanTurn{}, HumanTurnStamps{}, fmt.Errorf("사람 차례 %s 조회 실패(project=%q item=%q): %w", what, clip(project, 64), clip(itemID, 64), err)
	}
	var entry string // 진입 기록의 물은 세션은 askedTurnOf 가 읽는다
	if err := q.QueryRowContext(ctx, humanTurnEntrySQL, project, itemID).Scan(&out.Turn, &at.Entry, &entry); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return fail("진입 기록", err)
	}
	var payload string
	switch err := q.QueryRowContext(ctx, humanTurnActSQL, project, itemID, out.Turn).Scan(&payload, &at.Act); {
	case errors.Is(err, sql.ErrNoRows):
		if out.Turn != 0 {
			return out, at, nil
		}
		note, err := legacyChoiceNote(ctx, q, project, itemID)
		if err != nil || note == nil {
			return out, at, err
		}
		out.Acted, out.Note, out.Via = board.ActChoose, note, model.HumanActVia("") // 배포 전 고르기는 보드 노트다
		return out, at, nil
	case err != nil:
		return fail("동작 기록", err)
	}
	at.ActAtUnknown = atUnknownMarked(payload)
	out.Acted = model.HumanActCarried // 동작 이름을 못 읽은 기록도 「남았다」다 - 차례를 다시 열지 않는 쪽으로 접는다
	if mode, ok, _ := payloadTopString(payload, "mode"); ok && mode != "" {
		out.Acted = mode
	}
	m := humanActMetaOf(payload)
	out.Via, out.ViaCC, out.ViaMachine, out.ViaSeq = m.Via, m.CC, m.Machine, m.Seq
	id, ok, _ := payloadTopString(payload, "judgment")
	if !ok || id == "" {
		return out, at, nil // 노트 없이 이어 남긴 기록이다 - 고른 보기를 모른다
	}
	j, err := scanJudgment(q.QueryRowContext(ctx, `SELECT `+judgmentCols+` FROM judgment WHERE id = ?`, id))
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return out, at, nil
	case err != nil:
		return fail("동작 노트", err)
	}
	out.Note = &j
	return out, at, nil
}

// 사람 동작 기록 payload 의 출처 칸이다(HumanActMeta.put 이 쓰고 humanActMetaOf 가 읽는다): via 는 출처(model.HumanActVia), 채팅이면 cc ·
// machine 은 그 답을 쓴 대화, seq 는 그 대화 안의 순번, interp · quote 는 해석 갈래와 가린 인용.
const (
	humanActViaKey     = "via"
	humanActCCKey      = "cc"
	humanActMachineKey = "machine"
	humanActSeqKey     = "seq"
	humanActInterpKey  = "interp"
	humanActQuoteKey   = "quote"
)

// humanActMetaOf 는 사람 동작 기록 payload 의 출처다. 순수 함수다. 출처 읽기는 이 하나다 - 보드 · fd show · notices 의 최근 고름 · /act 의
// 「같은 대화의 나중 말」 판정이 같은 기록에서 같은 값을 읽는다(humanTurnRecords). 칸이 없거나 못 읽으면 보드다(채팅 칸은 비운다). 순번을
// 못 읽으면 0 이다 - 0 은 어느 순번보다도 앞이라 「나중 말」을 거짓으로 세우지 않는다.
func humanActMetaOf(payload string) HumanActMeta {
	raw, _, _ := payloadTopString(payload, humanActViaKey)
	m := HumanActMeta{Via: model.HumanActVia(raw)}
	if m.Via != model.HumanActViaChat {
		return m
	}
	m.CC, _, _ = payloadTopString(payload, humanActCCKey)
	m.Machine, _, _ = payloadTopString(payload, humanActMachineKey)
	if rawSeq, ok, err := payloadTopRaw(payload, humanActSeqKey); err == nil && ok {
		var seq int64
		if json.Unmarshal(rawSeq, &seq) == nil && seq > 0 {
			m.Seq = seq
		}
	}
	return m
}

// humanTurnEntrySQL · humanTurnActSQL 은 그 항목의 마지막 진입 기록(id · payload - 물은 세션)과, 진입 id 뒤의 마지막 동작 기록(payload)이다.
// humanTurnBoundarySQL 은 진입 id 뒤에 이동이 이어 남긴 마지막 동작 기록(carried_turn 칸 - 물은 세션의 경계, askedTurnOf)이다.
// event_human_turn_by_item 의 범위 끝 한 행을 읽는다(TestEventPlanStatementsHoldTheirPlan 이 일반 계획으로 잰다).
//
// ★ kind 는 글자 그대로 적는다 - 부분 인덱스(그 두 종류만)라 kind = $n 이면 일반 계획이 인덱스의 조건을 증명하지 못한다(023 의 ★).
// 항목 식(payload::json ->> 'item')도 인덱스의 식과 글자까지 같아야 그 인덱스를 탄다.
const (
	humanTurnEntrySQL = `SELECT id, at, payload FROM event
		WHERE project = ? AND kind = 'item.human_turn' AND (payload::json ->> 'item') = ?
		ORDER BY id DESC LIMIT 1`
	humanTurnActSQL = `SELECT payload, at FROM event
		WHERE project = ? AND kind = 'item.human_act' AND (payload::json ->> 'item') = ? AND id > ?
		ORDER BY id DESC LIMIT 1`
	humanTurnBoundarySQL = `SELECT id, at, payload FROM event
		WHERE project = ? AND kind = 'item.human_act' AND (payload::json ->> 'item') = ? AND id > ?
		AND (payload::json ->> 'carried_turn') IS NOT NULL
		ORDER BY id DESC LIMIT 1`
	// humanTurnHandoffSQL 은 경계 기록 id 뒤의 마지막 넘기기다(event_asker_handoff_by_item - 증분 039 의 범위 끝 한 행).
	humanTurnHandoffSQL = `SELECT id, at, payload FROM event
		WHERE project = ? AND kind = 'item.asker_handoff' AND (payload::json ->> 'item') = ? AND id > ?
		ORDER BY id DESC LIMIT 1`
)

// legacyChoiceNote 는 항목에 걸린 세션 없는 고르기 노트 가운데 가장 늦은 것이다(없으면 nil). 배포 전 카드의 접기(humanTurnOf)만
// 부른다. 꼴은 board.HumanNoteAct 의 고르기와 같다(제목 · 본문 머리 둘 다, 세션 없음). 항목 링크(judgment_link_by_target)로
// 그 항목의 판단만 읽는다.
func legacyChoiceNote(ctx context.Context, q Reader, project, itemID string) (*model.Judgment, error) {
	j, err := scanJudgment(q.QueryRowContext(ctx,
		`SELECT `+judgmentCols+`
		   FROM judgment j JOIN judgment_link jl ON jl.judgment_id = j.id
		  WHERE COALESCE(jl.target_project, j.project) = ?
		    AND jl.target_kind = 'item' AND jl.target_id = ?
		    AND j.session_id IS NULL AND starts_with(j.title, ?) AND starts_with(j.body, ?)
		  ORDER BY j.at DESC, j.id DESC LIMIT 1`,
		project, itemID, board.NoteTitle(board.ChoicePrefix), board.ChoicePrefix))
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return nil, nil
	case err != nil:
		return nil, fmt.Errorf("배포 전 고르기 노트 조회 실패(project=%q item=%q): %w", clip(project, 64), clip(itemID, 64), err)
	}
	return &j, nil
}

// carryHumanTurn 은 프로젝트를 옮긴 항목(이미 toProject 에 있다)의 사람 차례 기록을 새 프로젝트로 잇는다. 세대 기록은 이벤트의
// 프로젝트로 찾으므로(humanTurnOf · readLastHumanTurns) 옮긴 카드는 새 프로젝트에서 자기 기록이 없고, 새 프로젝트에 같은 id 로 살다
// 떠난 옛 카드의 기록이 남아 있을 수 있다. 그래서 이동이 남긴 기록이 새 프로젝트에서 이 카드 세대의 경계다(id 순 - 그 앞 기록은 이
// 카드의 것이 아니다):
//
//   - 사람 차례인 카드면 새 프로젝트에 진입을 새로 남긴다(세대가 바뀐다 - 옮기기 전에 본 표지는 낡는다). 물은 세션은 옛 차례의 것이다.
//   - 옛 차례에 이미 남은 사람 동작이 있으면 그 뒤에 이어 남긴다(옮겼다고 이 차례의 고르기가 다시 열리지 않게). 시각은 옛 동작의
//     시각이다(돌아간 때 back_at 을 잃지 않는다).
//   - 사람 차례가 아니고 옛 동작도 없는데 옛 프로젝트에 진입 기록이 있거나 새 프로젝트에 같은 id 의 옛 기록이 있으면, 이어 남긴
//     동작(이름 모름 - model.HumanActCarried) 하나로 경계를 긋는다. 시각은 옛 프로젝트에서 읽던 back_at 의 재료(마지막 진입, 없으면
//     카드 생성 시각 - 기록 없는 대체와 같은 하한)다 - 새 프로젝트의 남의 기록 시각을 채택하지 않는다.
//
// 이어 남기는 시각은 칸반 back_at 과 같은 사슬(HumanTurnStamps.BackAt - 이동 시각까지)이다. 옛 기록의 시각을 못 읽거나 범위 밖이어도
// 이동은 선다(다음 하한으로 가고 이어 남긴 기록에 at_unknown 을 단다). 옛 동작이 이미 at_unknown 이었으면 그 표지도 잇는다 - 두 번
// 옮겨도 「모름」이 「앎」이 되지 않는다. 경계는 이 기록의 id 이지 시각이 아니다. 이어 남긴 진입 · 동작 기록은 옛 차례의 물은 세션 칸과
// 경계 표지(carried_turn)를 싣는다 - 새 프로젝트에 같은 id 로 살다 떠난 옛 카드의 진입이 이 카드의 물은 세션으로 읽히지 않게(askedTurnOf).
// 이어 남긴 동작 기록은 옛 동작의 출처(채팅이면 쓴 대화 · 순번 - HumanActMeta)도 잇는다 - 옮긴 뒤에도 같은 대화의 나중 말이 정정으로 읽힌다.
// 기록을 이은 뒤 같은 Tx 에서 새 프로젝트의 마지막 물은 차례가 아닌 열린 보드 답 전달 줄을 덮는다(supersedeOffTurn - 처음 진입 id 를 이었으면
// 그 차례의 줄은 남는다).
func (t *Tx) carryHumanTurn(fromProject, itemID, toProject string) error {
	if err := t.carryHumanTurnRecords(fromProject, itemID, toProject); err != nil {
		return err
	}
	return t.supersedeOffTurn(toProject, itemID)
}

// carryHumanTurnRecords 는 carryHumanTurn 의 기록 잇기 몸이다(규칙은 carryHumanTurn 의 머리).
func (t *Tx) carryHumanTurnRecords(fromProject, itemID, toProject string) error {
	it, err := t.GetItem(toProject, itemID)
	if err != nil {
		return err
	}
	old, oldAt, err := humanTurnRecords(t.ctx, t.tx, fromProject, itemID)
	if err != nil {
		return err
	}
	_, stale, err := humanTurnRecords(t.ctx, t.tx, toProject, itemID)
	if err != nil {
		return err
	}
	asked, err := askedTurnOf(t.ctx, t.tx, fromProject, itemID, it.CreatedAt)
	if err != nil {
		return err
	}
	// 물은 세션은 옛 차례의 것을 그대로 잇는다(이동은 묻기가 아니다 - 옮긴 세션이 새 물은 세션이 되지 않는다). 옛 · 없음 · 세션 셋을 그대로
	// 잇고, 처음 진입 id 도 잇는다(그 차례에 난 알림이 이동 뒤에도 같은 차례로 읽힌다). 넘겨받은 물은 세션이면 그 갈래도 잇는다.
	mark := turnMark{known: asked.Known, asker: asked.Asker, dispatch: asked.Dispatch, carried: true, origin: asked.Origin, handed: asked.Handed}
	human := judge.InHumanTurn(it.Labels)
	if human {
		if err := t.insertHumanTurnEntry(toProject, itemID, "", mark); err != nil {
			return err
		}
	}
	if old.Acted == "" && (human || !oldAt.found() && !stale.found()) {
		return nil // 이을 동작이 없고, 진입이 경계이거나 끊을 옛 기록 · 옮길 옛 시각이 없다
	}
	act, note := old.Acted, ""
	if act == "" {
		act = model.HumanActCarried
	}
	if old.Note != nil {
		note = old.Note.ID // 이긴 노트를 그대로 가리킨다 - 옮긴 뒤에도 고른 보기가 같다
	}
	at, unknown := oldAt.BackAt(it.CreatedAt, time.Now().UTC())
	_, err = t.recordHumanActAt(at, unknown, toProject, itemID, note, act, metaOfTurn(old), &mark)
	return err
}
