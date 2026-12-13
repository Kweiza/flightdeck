package store

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
)

// 물은 세션 넘기기의 기록 · 재료(DESIGN 「넘기기와 대기열」). 판정은 judge(HandoffFit · HandoffStep · PinnedElsewhere)이고 여기는 IO 만 한다.
// 기록은 item.asker_handoff 이벤트 한 줄이다 - 쓰는 자리는 HandAsker 하나이고, 부르는 자리(보드 넘기기 · pick 대기열 · 채팅 답의 대기열 인수)는 감사 시험이 잰다.

// 넘기기 기록 payload 의 칸이다(받을 대화는 진입 기록과 같은 asker 칸 - turnAskerOf 가 같은 규칙으로 읽는다).
//   - turn: 넘긴 차례의 처음 진입 id. 읽는 쪽은 지금 차례와 같을 때만 넘기기를 읽는다(askedTurnFrom).
//   - from: 넘기기 앞 물은 세션(진입 기록의 asker 와 같은 세 상태 - 칸 없음 · null · 세션). 감사 · 표시용이고 판정에 안 쓴다.
//   - via: 갈래(judge.HandedBoard · HandedPick). by: 넘긴 계정(없으면 빈 글).
const (
	handoffTurnKey = "turn"
	handoffFromKey = "from"
	handoffViaKey  = "via"
	handoffByKey   = "by"
)

// HandoffWrite 는 넘기기 하나의 쓰기 재료다.
//   - From: 넘기기 앞 지금 물은 차례(부른 쪽이 이 Tx 에서 읽은 값 - 판정의 재료와 같은 값). 열린 물은 차례여야 한다(Turn > 0).
//   - To: 받을 대화(세 칸이 다 차야 한다 - 「없음」으로 넘기는 길은 없다).
//   - Session: 이벤트의 세션 칸(pick 대기열이면 pick 한 세션, 보드면 빈 글). At: 잠금 뒤 읽은 서버 시계.
type HandoffWrite struct {
	Project, Item string
	From          judge.AskedOpen
	To            judge.CardSession
	Via, By       string
	Session       string
	At            time.Time
}

// HandAsker 는 카드의 열린 물은 차례를 받을 대화 w.To 로 넘긴다: 넘기기 기록 한 줄을 이 Tx 에 넣고(그 id 가 새 세대다), 같은 Tx 에서 그
// 차례의 답(turn = 그 차례 또는 묶음 없음 - judge.TurnBound, 계획기가 지금 카드 제한으로 울리는 것)의 planned 시도 가운데 받을 대화가
// 아닌 대화에 고정된 것을 끝내고(expired · reassigned), 그 알림의 열린 받는 계정에 계획 신호를 낸다 - 커밋 뒤 첫 기기 GET 부터 옛 대화의
// 임대는 0 건이고 계획이 곧 받을 대화로 고른다. 같은 Tx 에서 그 차례의 열린 보드 답 전달 줄도 받을 대화로 옮긴다(reassignDeliveries - 지난 차례의 줄은 덮는다).
// 판정은 부른 쪽의 몫이다(이 함수는 다시 재지 않는다).
func (t *Tx) HandAsker(w HandoffWrite) (int64, error) {
	switch {
	case w.From.Turn <= 0:
		return 0, fmt.Errorf("넘기기는 열린 물은 차례에만 쓴다(project=%q item=%q)", clip(w.Project, 64), clip(w.Item, 64))
	case w.Via != judge.HandedBoard && w.Via != judge.HandedPick:
		return 0, fmt.Errorf("모르는 넘기기 갈래 %q", clip(w.Via, 32))
	case w.To.ID == "" || w.To.Machine == "" || w.To.CC == "":
		return 0, fmt.Errorf("받을 대화의 열쇠(세션 · 기계 · cc)가 비었다(project=%q item=%q)", clip(w.Project, 64), clip(w.Item, 64))
	}
	at := w.At
	if at.IsZero() {
		at = time.Now()
	}
	// 그 순간 카드의 띄움 표지를 함께 싣는다(진입 기록과 같은 칸) - 넘긴 뒤의 정정이 그 사이 카드를 다시 띄웠는지 잰다(judge.PreviousStands).
	row, err := t.ladderRowOf(w.Project, w.Item)
	if err != nil {
		return 0, err
	}
	fields := map[string]any{handoffTurnKey: w.From.Turn, turnAskerKey: turnAskerOfSession(&w.To), handoffViaKey: w.Via, handoffByKey: w.By,
		turnDispatchKey: row.mark}
	if w.From.Asked.Only {
		fields[handoffFromKey] = turnAskerOfSession(w.From.Asked.Asker)
	}
	body, err := humanTurnPayload(w.Item, fields)
	if err != nil {
		return 0, err
	}
	id, err := t.insertEventID(at, w.Project, w.Session, EventItemAskerHandoff, body)
	if err != nil {
		return 0, fmt.Errorf("넘기기 기록 실패(project=%q item=%q): %w", clip(w.Project, 64), clip(w.Item, 64), err)
	}
	if err := t.expireReassigned(w.Project, w.Item, w.From.Turn, w.To, at); err != nil {
		return 0, err
	}
	// 그 차례의 아직 안 닿은 보드 답은 새 받을 대화로 옮긴다(옛 줄 superseded + 새 pending - 증분 043). 지난 차례의 줄은 옮기지 않고 덮는다.
	if err := t.reassignDeliveries(w.Project, w.Item, w.From.Turn, w.To, at); err != nil {
		return 0, err
	}
	return id, nil
}

// turnAskerOfSession 은 대화 열쇠의 기록 꼴이다(nil 이면 nil - 「물은 세션 없음」).
func turnAskerOfSession(c *judge.CardSession) *model.TurnAsker {
	if c == nil {
		return nil
	}
	return &model.TurnAsker{Session: c.ID, Machine: c.Machine, CC: c.CC}
}

// expireReassigned 는 HandAsker 의 옛 임대 끝내기다: 차례 turn 의 답(turnBoundSQL)의 planned 시도 가운데 받을 대화 to 가 아닌 대화에 고정된
// 것(judge.PinnedElsewhere)을 expired · reassigned 로 끝내고, 끝낸 시도의 계정과 그 알림의 열린 받는 계정에 계획 신호를 낸다. 행마다 planned
// 조건을 문장에 다시 건다(바뀐 행이 하나가 아니면 Tx 를 되감는다).
//
// ★ 남기는 시도 가운데 cc 를 안 적은 것(제한 없는 사다리의 임대 - AttemptRow.Pinned 거짓)은 같은 Tx 에서 받을 대화의 cc 로 박는다. 그 시도의
// cc 는 세션 행의 **지금** cc 로 읽히므로, 그대로 두면 받을 대화 B 의 행이 곧 /clear 로 C 가 될 때 다음 계획 전의 기기 GET 이 같은 임대를
// C 의 cc 로 내준다(넘긴 차례의 답이 넘겨받지 않은 대화에 울린다). 임대(lease)는 올리지 않는다 - 박기 전후 그 시도가 가리키는 대화가 B 로
// 같아, 진행 중인 전달 보고를 stale 로 만들 까닭이 없다.
func (t *Tx) expireReassigned(project, item string, turn int64, to judge.CardSession, at time.Time) error {
	var rows []AttemptRow
	if err := eachRow(t.ctx, t.tx, `SELECT `+attemptCols+` FROM notification_attempt a
		WHERE a.notification_id IN (`+turnBoundSQL+`) AND a.outcome IS NULL ORDER BY a.id`, []any{project, item, turn},
		"넘긴 차례의 planned 시도", func(rs *rowSet) error {
			r, err := scanAttempt(rs)
			if err != nil {
				return err
			}
			rows = append(rows, r)
			return nil
		}); err != nil {
		return err
	}
	stamp := fmtTime(atStamp(at))
	var accounts []string
	for _, r := range rows {
		if !judge.PinnedElsewhere(r.PlanAttempt, &to) {
			if !r.Pinned {
				if err := t.execOne(fmt.Sprintf("넘긴 차례의 시도 %d 를 받을 대화에 박기", r.ID), `UPDATE notification_attempt
					SET cc_session_id = ? WHERE id = ? AND outcome IS NULL AND cc_session_id IS NULL`, to.CC, r.ID); err != nil {
					return err
				}
			}
			continue
		}
		if err := t.execOne(fmt.Sprintf("넘긴 차례의 시도 %d 끝내기", r.ID), `UPDATE notification_attempt SET outcome = ?, why = ?, settled_at = ?
			WHERE id = ? AND outcome IS NULL`, model.OutcomeExpired, model.WhyReassigned, stamp, r.ID); err != nil {
			return err
		}
		accounts = append(accounts, r.Account)
	}
	if err := eachRow(t.ctx, t.tx, `SELECT DISTINCT account_id FROM notification_target
		WHERE notification_id IN (`+turnBoundSQL+`) AND acked_at IS NULL AND handled_at IS NULL`, []any{project, item, turn},
		"넘긴 차례의 열린 받는 계정", func(rs *rowSet) error {
			var a string
			if err := rs.Scan(&a); err != nil {
				return err
			}
			accounts = append(accounts, a)
			return nil
		}); err != nil {
		return err
	}
	t.planAccounts(accounts)
	return nil
}

// HandoffTargetRow 는 받을 대상 세션 행 하나의 재료다(같은 Tx 에서 한 번 읽는다).
//   - Target: 판정 재료(judge.HandoffTarget - 세션 행의 지금 대화 · 띄움 관측 · 계정 · 경계 · 대화 관측).
//   - Project: 세션 행의 프로젝트(pick 범위 판정의 자기 프로젝트). MachineName: 기기 이름(표지 - 비면 옛 기기).
type HandoffTargetRow struct {
	Target      judge.HandoffTarget
	Project     string
	MachineName string
}

// HandoffTargetOf 는 세션 행 sessionID 의 받을 대상 재료다. 원장에 없으면 ok 가 거짓이다(오류가 아니다 - 부른 쪽이 404 를 낸다). 경계
// (InBounds)는 계획기 후보 경계(candidateBoundsSQL)의 계정 밖 몫과 같은 술어다(liveBoundsSQL) - 계정 몫은 받는 계정 대조(HandoffFit)가 잰다.
func (t *Tx) HandoffTargetOf(sessionID string) (HandoffTargetRow, bool, error) {
	ts, err := t.turnSession(sessionID, "")
	if err != nil || ts == nil {
		return HandoffTargetRow{}, false, err
	}
	out, err := t.handoffTargetFor(ts)
	return out, err == nil, err
}

// QueueTarget 은 pick 대기열의 받을 대화 재료다: 쓴 세션 writer 가 카드 (project, item)를 대기열에서 집는다면의 받을 대화
// (judge.AskerSessionOf 의 대기열 사다리 - 쓴 대화 → 카드를 띄운 조정 대화, 무인 작업자는 띄운 대화로 접는다)와 그 재료. 정하지 못하면
// nil 이다. 받을 대화가 쓴 대화 자신이면 Target.Self 다(지금 쓰고 있다 - 경계 · 생존은 재지 않는다). 카드 하나의 길이다 - 여러 카드는
// QueueTargetBy 에 같은 QueueWriter 를 준다.
// ★ 진입 사다리의 앞 차례 · 만든 대화 칸은 안 쓴다(LadderQueue) - 그 칸이 새 차례의 배달 주소를 정해도, 이미 대기열에 있는 답을 누가
// 집을 수 있는지는 바뀌지 않는다.
func (t *Tx) QueueTarget(project, item, writer string) (*HandoffTargetRow, error) {
	return t.QueueTargetBy(project, item, NewQueueWriter(writer))
}

// QueueWriter 는 대기열 사다리에서 카드와 무관한 몫이다: 쓴 대화(쓴 세션 행 · 그 대화의 띄움 관측)와 토큰 기계, 그리고 받을 대화가 쓴
// 대화 자신일 때의 받을 대상 재료. 한 Tx 안에서 한 세션이 여러 카드의 받을 대화를 낼 때(notices 의 대기열 인수 후보 · 추천의 미리
// 보기) 이것들을 세션당 한 번만 읽는다. 처음 쓸 때 읽는다. 한 Tx 안에서만 쓴다(다른 스냅숏의 값을 섞지 않는다).
type QueueWriter struct {
	session string
	read    bool
	base    judge.AskerMaterial
	self    *HandoffTargetRow
}

// NewQueueWriter 는 쓴 세션 writer 의 대기열 몫이다(아직 읽지 않았다).
func NewQueueWriter(writer string) *QueueWriter { return &QueueWriter{session: writer} }

// QueueTargetBy 는 QueueTarget 의 몸이다(쓴 대화 몫 w). 쓴 대화가 사다리를 정하면(judge.AskerSettled) 카드 줄을 읽지 않는다 - 띄운 대화
// 칸은 쓴 대화가 조정 대화가 아닐 때만 카드마다 읽는다. 받을 대상이 쓴 대화 자신이면 그 재료는 w 에 한 번 읽어 두고 사본을 낸다.
func (t *Tx) QueueTargetBy(project, item string, w *QueueWriter) (*HandoffTargetRow, error) {
	if !w.read {
		base, err := t.writerMaterial(w.session)
		if err != nil {
			return nil, err
		}
		w.base, w.read = base, true
	}
	m := w.base
	if !judge.AskerSettled(m, judge.LadderQueue) {
		row, err := t.ladderRowOf(project, item)
		if err != nil {
			return nil, err
		}
		if err := t.fillDispatcher(&m, row, judge.LadderQueue); err != nil {
			return nil, err
		}
	}
	ts := judge.AskerSessionOf(m, judge.LadderQueue)
	switch {
	case ts == nil:
		return nil, nil
	case ts != m.Writer:
		out, err := t.handoffTargetFor(ts)
		if err != nil {
			return nil, err
		}
		return &out, nil
	}
	if w.self == nil {
		out, err := t.handoffTargetFor(ts)
		if err != nil {
			return nil, err
		}
		out.Target.Self = true
		w.self = &out
	}
	cp := *w.self
	return &cp, nil
}

// handoffTargetFor 는 받을 대화 ts(세션 행 · 그 대화의 cc · 띄움 관측)의 나머지 재료다: 세션 행의 프로젝트 · 계정 · 경계 · 기기 이름, 그 대화의
// 관측 행.
func (t *Tx) handoffTargetFor(ts *judge.TurnSession) (HandoffTargetRow, error) {
	var out HandoffTargetRow
	var account string
	var inBounds bool
	if err := t.tx.QueryRowContext(t.ctx, `SELECT s.project, coalesce(`+sessionAccountSQL+`, ''), coalesce(m.name, ''),
		coalesce(`+liveBoundsSQL+`, false)
		FROM session s LEFT JOIN machine m ON m.id = s.machine_id WHERE s.id = ?`, string(model.SessionDone), ts.ID).
		Scan(&out.Project, &account, &out.MachineName, &inBounds); err != nil {
		return out, fmt.Errorf("받을 대상 세션 조회 실패(session=%q): %w", clip(ts.ID, 64), err)
	}
	seen, err := conversationSeenIn(t.ctx, t.tx, ts.Machine, ts.CC)
	if err != nil {
		return out, err
	}
	out.Target = judge.HandoffTarget{Session: ts, Account: account, InBounds: inBounds, Seen: seen}
	return out, nil
}

// RecipientsAfter 는 넘기기 쓰기 뒤 카드 (project, item)의 댓글 알림이 갈 계정이다(judge.NotifyRecipients - Notify 와 같은 재료 · 같은
// 규칙). holder 는 쓰기 뒤에 그 카드를 쥘 세션이다(빈 글이면 쥠 없음 - 넘기기가 쥠을 풀었거나 아무도 안 쥐었다).
func (t *Tx) RecipientsAfter(project, item, holder string) ([]string, error) {
	var claimer string
	if holder != "" {
		var err error
		if claimer, err = t.SessionAccount(holder); err != nil {
			return nil, err
		}
	}
	_, accounts, err := cardRecipientsAs(t.ctx, t.tx, project, item, claimer)
	return accounts, err
}

// HandoffHoldOf 는 카드 (project, item)의 살아 있는 선점과 그 점유 세션 행의 지금 대화다(없으면 빈 값). 넘기기 판정(judge.HandoffStep)의
// 쥠 층 재료다.
func (t *Tx) HandoffHoldOf(project, item string) (judge.HandoffHold, error) {
	c, err := t.LiveClaim(project, item)
	switch {
	case errors.Is(err, ErrNotFound):
		return judge.HandoffHold{}, nil
	case err != nil:
		return judge.HandoffHold{}, err
	}
	conv, _, err := t.sessionConversation(c.SessionID)
	if err != nil {
		return judge.HandoffHold{}, err
	}
	return judge.HandoffHold{Holder: c.SessionID, HolderConv: conv, Since: c.At}, nil
}

// ConversationSeen 은 대화 (machine, cc)의 관측 행이다(없으면 nil - conversationSeenIn).
func (t *Tx) ConversationSeen(machine, cc string) (*judge.ConversationSeen, error) {
	return conversationSeenIn(t.ctx, t.tx, machine, cc)
}

// MachineName 은 기기 machine 의 이름이다(기기 로그인 때 정한 것 - 없거나 옛 기기면 빈 글). 대화 표지(board.ConversationLabel)의 재료다.
func (t *Tx) MachineName(machine string) (string, error) { return machineNameIn(t.ctx, t.tx, machine) }

// Scope 는 이 Tx(쓰기 잠금 안)의 읽기 범위 재료 면이다 - 워크스페이스 관문(service)이 잠금 안에서 다시 잰다(넘기기의 pick 범위).
func (t *Tx) Scope() ScopeReader { return snapScope{t.tx} }

// handoffDownListMax 는 넘기기 내림 관문의 거절 글이 대는 카드 수다(넘으면 수만 더한다).
const handoffDownListMax = 50

// handoffDownRefusal 은 증분 039(넘기기 기록의 인덱스)를 내리기 전의 관문이다: 38 은 넘기기를 읽지 않으므로, 열린 물은 차례 카드 가운데 넘기기를
// 읽는 꼴(askedTurnFrom - 넘기기 포함)과 안 읽는 꼴(넘기기 없음)의 물은 세션(Known · Asker)이 다른 카드가 있으면 내리면 그 카드의 받을 대화가
// 바뀐다 - 하나라도 있으면 목록(앞 handoffDownListMax 장 + 수)과 처방을 댄다. 빈 글이면 바뀌는 카드가 없다(닫힌 카드 · 끝난 차례 · 이동이
// 넘겨받은 물은 세션을 경계에 이은 카드 · 같은 대화로 되넘긴 카드). 판정은 읽기와 같은 함수(askedTurnFrom) 하나다 - 38 꼴을 따로 짓지 않는다.
// 내림 Tx(잠근 뒤) 안에서 돈다.
func handoffDownRefusal(ctx context.Context, q Reader) (string, error) {
	args := make([]any, 0, len(model.ClosedItemStates))
	for _, st := range model.ClosedItemStates {
		args = append(args, string(st))
	}
	born := map[string]map[string]time.Time{}
	var projects []string
	if err := eachRow(ctx, q, `SELECT project, id, labels, state, created_at FROM item WHERE state NOT IN `+familyClosedIn+
		` ORDER BY project, id`, args, "내림 관문의 열린 카드", func(rs *rowSet) error {
		var project, id, labels, state, created string
		if err := rs.Scan(&project, &id, &labels, &state, &created); err != nil {
			return err
		}
		if !cardTurnOpen(labels, state) {
			return nil
		}
		at, err := parseTime(created)
		if err != nil {
			return fmt.Errorf("카드 생성 시각 해석 실패(project=%q item=%q): %w", clip(project, 64), clip(id, 64), err)
		}
		if born[project] == nil {
			born[project] = map[string]time.Time{}
			projects = append(projects, project)
		}
		born[project][id] = at
		return nil
	}); err != nil {
		return "", err
	}
	var changed []string
	for _, p := range projects {
		var moved []string
		if err := eachAskedTurnRecords(ctx, q, p, born[p], func(item string, entry, boundary, handoff turnRecord) {
			with, without := askedTurnFrom(entry, boundary, handoff, born[p][item]), askedTurnFrom(entry, boundary, turnRecord{}, born[p][item])
			if with.Known != without.Known || !sameTurnAsker(with.Asker, without.Asker) {
				moved = append(moved, p+"/"+item)
			}
		}); err != nil {
			return "", err
		}
		slices.Sort(moved)
		changed = append(changed, moved...)
	}
	if len(changed) == 0 {
		return "", nil
	}
	list := changed[:min(len(changed), handoffDownListMax)]
	more := ""
	if n := len(changed) - len(list); n > 0 {
		more = fmt.Sprintf(" 외 %d장", n)
	}
	return fmt.Sprintf("넘긴 열린 물은 차례 %d장(%s%s)의 받을 대화가 38 에서는 넘기기 앞 대화로 되돌아간다 - 그 카드의 차례를 끝내거나(finish · "+
		"사람 옮기기) 판올림 전 덤프로 `fd migrate --rollback`(덤프 자리 FD_BACKUP_DIR · --backup-dir, 그 덤프 뒤의 쓰기를 잃는다)",
		len(changed), strings.Join(list, ", "), more), nil
}

// sameTurnAsker 는 두 물은 세션 기록이 같은가다(둘 다 nil 이면 같다).
func sameTurnAsker(a, b *model.TurnAsker) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}
