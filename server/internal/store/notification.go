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
	"github.com/kweiza/flightdeck/internal/board"
	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
)

// 알림 원장(증분 029 · 030). 쓰는 자리는 셋이고 모두 부르는 쪽의 쓰기 트랜잭션 안이다(전역 쓰기 잠금 뒤 - 번호 순 = 커밋 순):
//   - Notify: 사람 동작 · 사람의 새 카드 · 담당자 바꾸기 · 마지막 자식의 닫을 차례가 그 쓰기와 **같은 Tx** 에서 알림 하나와 받는
//     계정마다 대상 행을 넣는다. 동작이 되감기면 알림도 없다(409 · 끼운 실패 → 0, 성공 → 정확히 그 몫).
//   - NotifyTrace: 처리 흔적(판단 · 개정 · 선점 · 자기 선점 놓기 · 닫기)이 그 카드의 열린 대상을 확인 · 처리됨으로 친다.
//   - AckNotification: 받는 계정의 손 확인(`fd inbox ack <id>`).
// 어느 세션을 깨울지는 여기 없다. 누가 울리나(ring_by)는 알림을 쓸 때 정해 끝까지 안 바뀐다: 요청 문맥의 원장 발송 표지
// (model.RingOf - API 미들웨어 한 자리가 서버 보드 쓰기와 REST 쓰기에 ledger 를 싣는다)를 읽는 자리는 Notify 하나다.
// ledger 알림은 원장이 계획하고(시도 원장 - attempt.go) fd agent 가 울린다. outside 알림은 원장이 울리지 않는다(서버 안 호출, 그리고
// 0.104 전에 머리 없는 REST 쓰기로 적힌 행 - 옛 Python 보드가 자기 동작을 곧바로 울던 길).

// 확인 · 처리됨의 길(notification_target.ack_via · handled_via - 증분 029 의 CHECK 와 같은 목록).
const (
	AckJudgment = "judgment"
	AckRevision = "revision"
	AckClaim    = "claim"
	AckRelease  = "release"
	AckClose    = "close"
	AckManual   = "manual"

	HandledClaim = "claim"
	HandledClose = "close"
)

// NotifyLaunchWindow 는 사람이 맡긴 일(ask)의 받는 계정을 세우는 띄움 기록의 창이다(「24시간 안에 조정 세션을 띄운 계정」).
const NotifyLaunchWindow = 24 * time.Hour

// NotifyLaunchedMax 는 그 창의 조정 세션 띄움 기록 묶음(켜진 계정 · 띄운 자리의 서로 다른 조합 - 하네스 claude · 사람이 띄운 것만)
// 상한이다. 넘으면 오류로 동작째 되감는다 - 일부만 보고 받는 계정을 정하거나 만든 계정 하나로 접으면 받아야 할 사람이 말없이 빠진다.
const NotifyLaunchedMax = 1024

// NotifyLaunchedOverflowError 는 띄움 기록 묶음이 상한을 넘었다는 오류다(500).
type NotifyLaunchedOverflowError struct{ Project string }

func (e *NotifyLaunchedOverflowError) Error() string {
	return fmt.Sprintf("프로젝트 %s 의 24시간 띄움 기록이 %d 묶음을 넘었다 - 받는 계정을 정하지 못해 동작을 되감았다", clip(e.Project, 64),
		NotifyLaunchedMax)
}

// NotifyWrite 는 알림 하나의 쓰기 재료다. 받는 계정은 여기 없다 - Notify 가 같은 Tx 에서 다시 읽어 정한다.
type NotifyWrite struct {
	Project, ItemID, Kind string
	// Actor 는 동작한 계정이다(전환 주체 · 무계정이면 빈 글).
	Actor string
	// ActorSession 은 세션이 낸 알림(마지막 자식을 닫은 finish)의 그 세션이다 - 울릴 때 그 세션만 뺀다.
	ActorSession string
	// JudgmentID 는 그 동작이 남긴 노트다(없으면 빈 글).
	JudgmentID string
	At         time.Time
}

// NotifyRecord 는 쓴 알림 하나다(응답의 notification 칸). 받는 계정 목록은 싣지 않는다 - 누가 받는지는 받는 사람의 일이다.
type NotifyRecord struct {
	ID      int64 `json:"id"`
	Targets int   `json:"targets"`
}

// 시험의 끼움 자리(Store.notifyFault) 단계: 첫 대상 행을 넣은 뒤.
const notifyFaultTarget = "target"

// Notify 는 알림 하나를 쓴다. 받는 계정이 없으면 아무것도 안 쓰고 nil 이다(계정 없는 전환 원장 · 만든 계정을 모르는 카드).
//
// ★ 받는 계정의 재료(카드를 쥔 세션 · 만든 계정 · 갈래 · 띄움 기록)는 이 Tx 안에서 그 동작의 쓰기 **뒤**에 다시 읽은 값이다. 동작과
// 알림 사이에 남의 쓰기가 끼지 않는다(전역 쓰기 잠금).
func (t *Tx) Notify(w NotifyWrite) (*NotifyRecord, error) {
	if !judge.KnownNotifyKind(w.Kind) {
		return nil, fmt.Errorf("모르는 알림 종류 %q", clip(w.Kind, 32))
	}
	in := judge.NotifyInput{Kind: w.Kind}
	card, err := notifyCardIn(t.ctx, t.tx, w.Project, w.ItemID)
	if err != nil {
		return nil, err
	}
	in.Creator = card.creator
	if w.Kind == judge.NotifyAsk {
		if err := t.askMaterial(w, card.paths, card.pin, &in); err != nil {
			return nil, err
		}
	} else if in.Claimer, err = notifyClaimerIn(t.ctx, t.tx, w.Project, w.ItemID); err != nil {
		return nil, err
	}
	rule, accounts := judge.NotifyRecipients(in)
	if len(accounts) == 0 {
		return nil, nil
	}
	// 알림을 그 동작 뒤의 차례에 묶는다(증분 035 의 notification.turn): 닫히지 않은 물은 차례면 그 차례의 처음 진입 id, 아니면 0. 계획은
	// 이 값이 지금 차례와 다르면 그 알림의 초인종을 멈춘다(judge.NotificationAsked) - 다시 물은 뒤 낡은 답이 새 물은 세션에 울리지 않게.
	bornAt, err := parseTime(card.born)
	if err != nil {
		return nil, fmt.Errorf("알림 재료(카드 생성 시각) 해석 실패(project=%q id=%q): %w", clip(w.Project, 64), clip(w.ItemID, 64), err)
	}
	open, err := cardAsked(t.ctx, t.tx, w.Project, w.ItemID, card.labels, card.state, bornAt)
	if err != nil {
		return nil, err
	}
	turn := open.Turn
	at := w.At
	if at.IsZero() {
		at = time.Now()
	}
	ring := model.RingOf(t.ctx)
	var id int64
	if err := t.tx.QueryRowContext(t.ctx, `
		INSERT INTO notification(project, item_id, kind, rule, actor, actor_session, judgment_id, ring_by, created_at, turn)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		RETURNING id`,
		w.Project, w.ItemID, w.Kind, rule, nullStr(w.Actor), nullStr(w.ActorSession), nullStr(w.JudgmentID), ring,
		fmtTime(atStamp(at)), turn).Scan(&id); err != nil {
		return nil, fmt.Errorf("알림 쓰기 실패(project=%q item=%q kind=%s): %w", clip(w.Project, 64), clip(w.ItemID, 64), w.Kind, err)
	}
	for i, a := range accounts {
		if _, err := t.tx.ExecContext(t.ctx, `INSERT INTO notification_target(notification_id, account_id, project, item_id)
			VALUES (?, ?, ?, ?)`, id, a, w.Project, w.ItemID); err != nil {
			return nil, fmt.Errorf("알림 대상 쓰기 실패(notification=%d account=%q): %w", id, clip(a, 64), err)
		}
		if i == 0 {
			if err := t.s.faultAt(t, t.s.notifyFault, notifyFaultTarget); err != nil {
				return nil, err
			}
		}
	}
	// 받는 계정의 열린 기기 스트림을 커밋 뒤에 깨운다(stream.go) - 번호를 전역 잠금 안에서 냈으니 깨운 스트림이 읽는 「커서 뒤」에 이 행이 있다.
	// 원장이 울릴 알림이면 그 계정들의 계획도 커밋 뒤에 깨운다(첫 회차를 고른다).
	t.wakeAccounts(accounts)
	if ring == model.RingLedger {
		t.planAccounts(accounts)
	}
	return &NotifyRecord{ID: id, Targets: len(accounts)}, nil
}

// askMaterial 은 사람이 맡긴 일(ask)의 받는 계정 재료다: 카드의 저장된 갈래(서브 프로젝트 이름)와 그 프로젝트의 24시간 띄움 기록.
//
// ★ 갈래 재료(서브 프로젝트 정의 · 명부)를 못 읽으면 갈래를 모르는 것으로 보고 프로젝트 줄로 간다(S ⊂ P - 덜 가지 않는다). 그 읽기는
// 저장점 안이라 실패가 이 Tx 를 버리지 않는다. 띄움 기록 읽기 실패 · 상한 넘침은 오류다(받는 계정을 지어내지 않는다).
func (t *Tx) askMaterial(w NotifyWrite, paths, pin string, in *judge.NotifyInput) error {
	var ps []string
	if err := json.Unmarshal([]byte(paths), &ps); err != nil {
		return fmt.Errorf("항목 paths 해석 실패(id=%q): %w", clip(w.ItemID, 64), err)
	}
	var src BranchSource
	err := t.Savepoint(func(sp *Tx) error {
		var e error
		src, e = sp.BranchSource(w.Project)
		return e
	})
	switch {
	case Unabsorbable(err):
		return err
	case err != nil:
		if cerr := t.ctx.Err(); cerr != nil {
			return cerr
		}
		t.s.log.Warn("알림 받는 계정의 갈래 재료를 못 읽었다 - 프로젝트 줄로 간다", "project", clip(w.Project, 64), "error", err.Error())
	default:
		in.Scope = judge.SubprojectScopeOf(w.Project, judge.RosterOf(src.Root, src.Members), src.Defs)
		if a := judge.AttachOf(ps, pin, in.Scope); a.Branch != nil && a.Branch.Kind == judge.BranchSubproject {
			in.Sub = a.Branch.Name
		}
	}
	at := w.At
	if at.IsZero() {
		at = time.Now()
	}
	in.Launched, err = LaunchedCoordinatorsIn(t.ctx, t.tx, w.Project, at)
	return err
}

// notifyCard 는 받는 계정 판정이 카드에서 읽는 재료다: 경로 · 고정(ask 의 갈래) · 만든 계정.
type notifyCard struct{ paths, pin, creator, labels, state, born string }

// notifyCardIn 은 읽는 면 q 에서 카드 (project, item) 의 받는 계정 재료다(꼬리표 · 상태 · 생성 시각은 알림을 그 차례에 묶는 재료 -
// cardAsked). 카드가 없으면 NotFoundError{NFItem} 다. 알림 쓰기(Tx.Notify)와 화면의 받는 계정(CardRecipientsIn)이 이 한 읽기를 쓴다.
func notifyCardIn(ctx context.Context, q Reader, project, item string) (notifyCard, error) {
	var out notifyCard
	var pin, creator sql.NullString
	err := q.QueryRowContext(ctx, `SELECT i.paths, i.subproject_pin, coalesce(i.created_by, s.account_id, m.account_id),
		i.labels, i.state, i.created_at
		FROM item i LEFT JOIN session s ON s.id = i.created_session LEFT JOIN machine m ON m.id = s.machine_id
		WHERE i.project = ? AND i.id = ?`, project, item).Scan(&out.paths, &pin, &creator, &out.labels, &out.state, &out.born)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return out, notFound(NFItem, project, item)
	case err != nil:
		return out, fmt.Errorf("알림 재료(카드) 조회 실패(project=%q id=%q): %w", clip(project, 64), clip(item, 64), err)
	}
	out.pin, out.creator = str(pin), str(creator)
	return out, nil
}

// notifyClaimerIn 은 읽는 면 q 에서 카드 (project, item) 를 지금 쥔 세션의 계정이다(없으면 빈 글).
func notifyClaimerIn(ctx context.Context, q Reader, project, item string) (string, error) {
	var claimer sql.NullString
	err := q.QueryRowContext(ctx, `SELECT `+sessionAccountSQL+` FROM claim c JOIN session s ON s.id = c.session_id
		LEFT JOIN machine m ON m.id = s.machine_id WHERE c.project = ? AND c.item_id = ? AND c.released_at IS NULL`,
		project, item).Scan(&claimer)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("알림 재료(쥔 세션) 조회 실패(project=%q id=%q): %w", clip(project, 64), clip(item, 64), err)
	}
	return str(claimer), nil
}

// CardRecipientsIn 은 읽는 면 q 에서 카드 (project, item) 의 사람 동작(댓글 · 했어 · 고르기 · 옮기기 · 담당자 - ask 밖) 알림이 받을 계정과
// 그것을 고른 줄이다. 쓰기(Tx.Notify)와 같은 재료 읽기 · 같은 규칙(judge.NotifyRecipients)이다 - 보드의 「알림이 갈 칸」이 받는 계정마다
// 사다리를 그릴 때 쓴다. 카드가 없으면 NotFoundError{NFItem} 다.
func CardRecipientsIn(ctx context.Context, q Reader, project, item string) (string, []string, error) {
	claimer, err := notifyClaimerIn(ctx, q, project, item)
	if err != nil {
		return "", nil, err
	}
	return cardRecipientsAs(ctx, q, project, item, claimer)
}

// cardRecipientsAs 는 CardRecipientsIn 의 몸이되 쥔 세션의 계정을 부르는 쪽이 댄다(claimer - 빈 글이면 쥠 없음). 지금 쥠(CardRecipientsIn)과
// 넘기기 쓰기 뒤의 쥠(Tx.RecipientsAfter)이 같은 재료 읽기 · 같은 규칙을 지난다.
func cardRecipientsAs(ctx context.Context, q Reader, project, item, claimer string) (string, []string, error) {
	card, err := notifyCardIn(ctx, q, project, item)
	if err != nil {
		return "", nil, err
	}
	rule, accounts := judge.NotifyRecipients(judge.NotifyInput{Kind: judge.NotifyComment, Creator: card.creator, Claimer: claimer})
	return rule, accounts, nil
}

// LaunchedCoordinatorsIn 은 읽는 면 q 에서 프로젝트 project 의 띄움 기록 가운데 지금 at 까지 NotifyLaunchWindow 안의 조정 세션 띄움이다
// (사람이 맡긴 일 - ask - 의 받는 계정 재료). 알림 쓰기(askMaterial)와 화면의 갈래별 받는 계정이 이 한 읽기를 쓴다. NotifyLaunchedMax 를
// 넘으면 *NotifyLaunchedOverflowError 다.
//
// ★ 조정 세션 조건(하네스 claude · 사람이 띄움 · 켜진 계정)을 상한 **앞**에 SQL 로 건다 - 무인 세션 · 계정 없는 세션이 상한을 채워
// 받을 사람이 몇 안 되는 프로젝트의 새 카드를 넘침으로 되감지 않게. judge.LaunchedCoordinator 는 둘째 방어로 그대로 잰다.
func LaunchedCoordinatorsIn(ctx context.Context, q Reader, project string, at time.Time) ([]judge.LaunchedSession, error) {
	since := fmtTime(atStamp(at).Add(-NotifyLaunchWindow))
	var out []judge.LaunchedSession
	err := eachRow(ctx, q, `SELECT DISTINCT a.id, s.launched_rel, s.harness, s.launched_attended
		FROM session s LEFT JOIN machine m ON m.id = s.machine_id JOIN account a ON a.id = `+sessionAccountSQL+`
		WHERE s.project = ? AND s.launched_at IS NOT NULL AND s.launched_at >= ? AND s.harness = ? AND s.launched_attended
			AND a.disabled_at IS NULL
		LIMIT ?`, []any{project, since, model.HarnessClaude, NotifyLaunchedMax + 1}, "띄움 기록", func(r *rowSet) error {
		var acct, rel sql.NullString
		var harness string
		var attended sql.NullBool
		if err := r.Scan(&acct, &rel, &harness, &attended); err != nil {
			return err
		}
		if len(out) == NotifyLaunchedMax {
			return &NotifyLaunchedOverflowError{Project: project}
		}
		out = append(out, judge.LaunchedSession{Account: str(acct), Rel: ptrOf(rel), Harness: harness, Attended: boolPtrOf(attended)})
		return nil
	})
	return out, err
}

// TraceBy 는 처리 흔적을 쓴 주체와 그 쓰기의 시각이다. 부르는 쪽이 그 쓰기의 행위자 · 시각을 그대로 넘긴다 - store 는 흔적의 주체를
// ctx 에서 따로 읽지 않는다(한 쓰기에 주체 출처가 둘이면 갈린 쪽이 조용히 「묶이지 않음」이 되어 확인 대신 전부 처리됨이 된다).
type TraceBy struct {
	Principal auth.Principal
	At        time.Time
	// HeldTurn 은 이 흔적이 확인으로 적지 않을 열린 물은 차례(처음 진입 id)다 - 닫기(CloseItem)만 싣는다(finish 의 관문 판정이 정한
	// judge.CloseHeldTurn). 0 이면 거르지 않는다. 일반 활동(판단 · 개정 · 자기 선점 놓기)은 이 칸 없이 지금 열린 차례를 이 Tx 에서 읽어
	// 거른다(generalTrace).
	HeldTurn int64
}

// generalTrace 는 흔적의 길 ackVia 가 일반 활동(판단 · 개정 · 자기 선점 놓기)인가다. 일반 활동은 카드의 지금 열린 물은 차례의 답
// (judge.TurnBound - 그 차례에 묶인 알림과 묶음 없는 옛 알림)을 확인하지 않는다 - 그 답은 물은 대화가 pick · finish · 손 확인으로 처리한다(물은 세션 유무와 무관).
func generalTrace(ackVia string) bool {
	return ackVia == AckJudgment || ackVia == AckRevision || ackVia == AckRelease
}

// turnBoundSQL 은 카드 (project, item_id) 의 알림 가운데 열린 차례 held 의 답인 것의 id 다(인자: project, item_id, held). held 가 양수일 때만
// 쓴다 - 그때 「turn = held 또는 NULL」은 judge.TurnBound(알림 turn, 지금 차례 held)의 SQL 꼴이다(0 · 다른 차례는 안 맞는다). 일반 활동 ·
// 닫기의 흔적(NotifyTrace)과 넘기기의 옛 임대 끝내기(expireReassigned)가 이 하나를 쓴다. 알림 색인(notification_by_item)으로 그 카드의 행만
// 짚는다.
const turnBoundSQL = `SELECT id FROM notification WHERE project = ? AND item_id = ? AND (turn = ? OR turn IS NULL)`

// traceAccount 는 처리 흔적을 남긴 세션의 몫을 **확인**으로 칠 계정이다(빈 글이면 확인할 계정이 없다). 순수 함수다.
//
// ★ 세션 id 가 아니라 그 쓰기의 주체로 묶는다: 기기 토큰이고, 세션의 기기가 그 토큰의 기기이고, 세션의 계정이 그 토큰의 계정일 때만이다.
// 공용 토큰 · 무인증 · 화면 · 서버 안 호출은 세션 id 를 실어도 확인 0 이다 - 남의 세션 id 로 남의 알림을 확인하는 길을 막는다.
func traceAccount(p auth.Principal, sessMachine, sessAccount string) string {
	if p.Kind != auth.KindDevice || p.AccountID == "" || p.MachineID == "" {
		return ""
	}
	if sessMachine != p.MachineID || sessAccount != p.AccountID {
		return ""
	}
	return p.AccountID
}

// NotifyTrace 는 세션 sessionID 가 카드 (project, itemID) 에 남긴 처리 흔적을 그 카드의 열린 알림 대상에 건다. 부르는 쪽의 쓰기 Tx
// 안에서, 흔적을 쓴 바로 뒤에 부른다(같은 Tx 가 새로 넣는 알림보다 먼저). by 는 그 흔적을 쓴 주체 · 시각이다(TraceBy).
//   - ackVia(비지 않으면): 흔적을 쓴 세션의 계정 몫을 확인으로 친다 - 그 계정은 주체로 묶인 것이어야 한다(traceAccount).
//   - handledVia(선점 · 닫기만): 다른 계정 몫을 처리됨으로 친다. 묶인 계정이 없으면 닫기만 열린 대상 전부이고, 선점은 아무것도 안
//     바꾼다 - 누가 맡았는지를 계정으로 못 가리는 선점(공용 토큰 · 남의 주체가 실은 세션 id)이 남의 알림을 지우지 않게.
//   - 열린 물은 차례의 답(judge.TurnBound - 묶음 없는 옛 알림 포함): 일반 활동(generalTrace)은 확인하지 않는다 - 그 차례를 이 Tx 에서 다시 읽는다(열린
//     대상이 있고 묶인 계정이 있을 때만). 닫기는 by.HeldTurn 이 양수면 그 차례의 답을 확인하지 않고 어느 계정 몫이든 처리됨으로만
//     친다(선점 행의 마무리 · 세션 없는 닫기 - 답을 받은 것이 아니다). 그 밖의 답(turn NULL · 0 · 끝난 차례)은 지금처럼이다.
//
// ★ 묶인 계정이 나오면 같은 Tx 에서 그 주체의 자격을 다시 잰다(ActorNow) - 게이트가 본 토큰이 쓰기 잠금을 기다리는 사이 철회 · 교체됐으면
// auth.ErrActorGone 으로 흔적과 확인을 함께 되감는다(사라진 자격증명이 확인 기록을 남기지 않는다).
//
// 열린 대상이 없는 카드(대부분)는 색인 한 번으로 끝난다.
func (t *Tx) NotifyTrace(by TraceBy, project, itemID, sessionID, ackVia, handledVia string) error {
	if sessionID == "" && handledVia == "" {
		return nil
	}
	var open bool
	if err := t.tx.QueryRowContext(t.ctx, `SELECT EXISTS (SELECT 1 FROM notification_target
		WHERE project = ? AND item_id = ? AND acked_at IS NULL AND handled_at IS NULL)`, project, itemID).Scan(&open); err != nil {
		return fmt.Errorf("열린 알림 대상 조회 실패(project=%q id=%q): %w", clip(project, 64), clip(itemID, 64), err)
	}
	if !open {
		return nil
	}
	bound := ""
	if sessionID != "" {
		var machine string
		var acct sql.NullString
		err := t.tx.QueryRowContext(t.ctx, `SELECT s.machine_id, `+sessionAccountSQL+` FROM session s
			LEFT JOIN machine m ON m.id = s.machine_id WHERE s.id = ?`, sessionID).Scan(&machine, &acct)
		switch {
		case errors.Is(err, sql.ErrNoRows):
		case err != nil:
			return fmt.Errorf("흔적 세션 조회 실패(id=%q): %w", clip(sessionID, 64), err)
		default:
			bound = traceAccount(by.Principal, machine, str(acct))
		}
	}
	at := by.At
	if at.IsZero() {
		at = time.Now()
	}
	if bound != "" {
		if _, err := t.ActorNow(by.Principal, at); err != nil {
			return err
		}
	}
	held := by.HeldTurn
	if bound != "" && generalTrace(ackVia) {
		cur, err := t.AskedTurn(project, itemID)
		if err != nil {
			return err
		}
		held = cur.Turn
	}
	stamp := fmtTime(atStamp(at))
	if bound != "" && ackVia != "" {
		q := `UPDATE notification_target SET acked_at = ?, ack_via = ?, acked_session = ?
			WHERE project = ? AND item_id = ? AND account_id = ? AND acked_at IS NULL AND handled_at IS NULL`
		args := []any{stamp, ackVia, sessionID, project, itemID, bound}
		if held > 0 { // 열린 물은 차례의 답은 확인하지 않는다(위 「열린 물은 차례에 묶인 답」)
			q += ` AND notification_id NOT IN (` + turnBoundSQL + `)`
			args = append(args, project, itemID, held)
		}
		if _, err := t.tx.ExecContext(t.ctx, q, args...); err != nil {
			return fmt.Errorf("알림 확인 실패(project=%q id=%q): %w", clip(project, 64), clip(itemID, 64), err)
		}
	}
	if handledVia == "" || (bound == "" && handledVia != HandledClose) {
		return nil
	}
	q := `UPDATE notification_target SET handled_at = ?, handled_via = ?, handled_session = ?
		WHERE project = ? AND item_id = ? AND acked_at IS NULL AND handled_at IS NULL`
	args := []any{stamp, handledVia, nullStr(sessionID), project, itemID}
	switch {
	case bound == "": // 묶인 계정이 없으면(닫기만 여기 온다) 조건을 문장에서 뺀다 - `account_id <> NULL` 은 아무 행도 안 잡는다
	case held > 0: // 남긴 차례의 답은 묶인 계정 몫도 처리됨이다(확인은 위에서 안 했다)
		q += ` AND (account_id <> ? OR notification_id IN (` + turnBoundSQL + `))`
		args = append(args, bound, project, itemID, held)
	default:
		q += ` AND account_id <> ?`
		args = append(args, bound)
	}
	if _, err := t.tx.ExecContext(t.ctx, q, args...); err != nil {
		return fmt.Errorf("알림 처리됨 기록 실패(project=%q id=%q): %w", clip(project, 64), clip(itemID, 64), err)
	}
	return nil
}

// NotifyQuery 는 받는 계정 하나의 알림 목록 물음이다.
type NotifyQuery struct {
	Account  string
	Projects []string // 비면 모든 프로젝트
	Unacked  bool     // 참이면 미확인만(확인 · 처리됨 둘 다 빈 것)
	Before   int64    // 0 보다 크면 이 번호보다 작은 것만(배타 경계)
	Limit    int
}

// NotifyTitleRunes 는 알림 목록 · 하나에 싣는 카드 제목의 룬 상한이다 - 행 수 상한과 짝으로 응답 크기를 묶는다(긴 제목의 카드에 알림이
// 쌓여도 한 쪽이 클라이언트 읽기 한도를 안 넘게). 자르기는 조회 문장에서 한다(목록 · 하나 · 손 확인 응답이 같은 문장을 쓴다).
const NotifyTitleRunes = 120

var notificationCols = `n.id, n.project, n.item_id, coalesce(left(i.title, ` + fmt.Sprint(NotifyTitleRunes) + `), ''), n.kind, n.rule,
	coalesce(a.login, ''), n.created_at, coalesce(n.judgment_id, ''), n.ring_by, t.acked_at, coalesce(t.ack_via, ''), t.handled_at,
	coalesce(t.handled_via, ''), coalesce(t.handled_session, '')`

const notificationFrom = ` FROM notification_target t JOIN notification n ON n.id = t.notification_id
	LEFT JOIN item i ON i.project = n.project AND i.id = n.item_id LEFT JOIN account a ON a.id = n.actor`

func scanNotification(sc interface{ Scan(...any) error }) (model.Notification, error) {
	var n model.Notification
	var created string
	var acked, handled sql.NullString
	if err := sc.Scan(&n.ID, &n.Project, &n.Item, &n.Title, &n.Kind, &n.Rule, &n.Actor, &created, &n.JudgmentID, &n.RingBy,
		&acked, &n.AckVia, &handled, &n.HandledVia, &n.HandledSession); err != nil {
		return n, err
	}
	var err error
	if n.CreatedAt, err = parseTime(created); err != nil {
		return n, err
	}
	if n.AckedAt, err = timePtrOf(acked); err != nil {
		return n, err
	}
	n.HandledAt, err = timePtrOf(handled)
	return n, err
}

func timePtrOf(ns sql.NullString) (*time.Time, error) {
	if !ns.Valid {
		return nil, nil
	}
	v, err := parseTime(ns.String)
	if err != nil {
		return nil, err
	}
	return &v, nil
}

// notifyScope 는 계정 · 프로젝트 · 미확인 조건이다(목록 · 셈이 같은 조건을 쓴다).
func notifyScope(account string, projects []string, unacked bool) (string, []any) {
	where := ` WHERE t.account_id = ?`
	args := []any{account}
	if len(projects) > 0 {
		where += ` AND t.project IN (?` + strings.Repeat(`, ?`, len(projects)-1) + `)`
		for _, p := range projects {
			args = append(args, p)
		}
	}
	if unacked {
		where += ` AND t.acked_at IS NULL AND t.handled_at IS NULL`
	}
	return where, args
}

// NotificationsIn 은 받는 계정 하나의 알림을 번호 내림으로 q.Limit+1 개까지 읽는다(하나 더 읽어 「더 있다」를 가른다).
func NotificationsIn(ctx context.Context, r Reader, q NotifyQuery) ([]model.Notification, error) {
	where, args := notifyScope(q.Account, q.Projects, q.Unacked)
	if q.Before > 0 {
		where += ` AND t.notification_id < ?`
		args = append(args, q.Before)
	}
	args = append(args, q.Limit+1)
	out := []model.Notification{}
	err := eachRow(ctx, r, `SELECT `+notificationCols+notificationFrom+where+` ORDER BY t.notification_id DESC LIMIT ?`, args, "알림",
		func(rs *rowSet) error {
			n, err := scanNotification(rs)
			if err != nil {
				return err
			}
			out = append(out, n)
			return nil
		})
	return out, err
}

// NotificationTurnsIn 은 알림 id 마다 난 순간의 차례 묶음(notification.turn - nil 은 이 판 앞, 0 은 차례 밖, 양수는 처음 진입 id)이다.
// 없는 id 는 결과에 없다(그 알림은 부른 쪽이 이미 읽은 것이다). 열쇠(PK)로 읽는다.
func NotificationTurnsIn(ctx context.Context, r Reader, ids []int64) (map[int64]*int64, error) {
	out := make(map[int64]*int64, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	in, args := inList(ids)
	err := eachRow(ctx, r, `SELECT id, turn FROM notification WHERE id IN `+in, args, "알림의 차례 묶음", func(rs *rowSet) error {
		var id int64
		var turn sql.NullInt64
		if err := rs.Scan(&id, &turn); err != nil {
			return err
		}
		if turn.Valid {
			v := turn.Int64
			out[id] = &v
		} else {
			out[id] = nil
		}
		return nil
	})
	return out, err
}

// UnackedCountIn 은 받는 계정 하나의 미확인 알림 수다(열린 대상 부분 색인).
func UnackedCountIn(ctx context.Context, r Reader, account string, projects []string) (int, error) {
	where, args := notifyScope(account, projects, true)
	var n int
	if err := r.QueryRowContext(ctx, `SELECT count(*) FROM notification_target t`+where, args...).Scan(&n); err != nil {
		return 0, fmt.Errorf("미확인 알림 셈 실패: %w", err)
	}
	return n, nil
}

// NotificationIn 은 받는 계정 account 의 알림 id 하나다. 그 계정의 대상이 아니면(남의 알림 · 없는 알림) ErrNotFound 다 - 둘을 가르지 않는다.
func NotificationIn(ctx context.Context, r Reader, account string, id int64) (model.Notification, error) {
	n, err := scanNotification(r.QueryRowContext(ctx, `SELECT `+notificationCols+notificationFrom+
		` WHERE t.account_id = ? AND t.notification_id = ?`, account, id))
	if errors.Is(err, sql.ErrNoRows) {
		return model.Notification{}, notFound(NFNotification, "", fmt.Sprint(id))
	}
	if err != nil {
		return model.Notification{}, fmt.Errorf("알림 조회 실패(id=%d): %w", id, err)
	}
	return n, nil
}

// NotifyTargetRef 는 받는 계정 하나 몫의 알림 하나의 좌표다(손 확인이 관문 재료를 읽기 전에 잰다).
type NotifyTargetRef struct {
	Project, Item string
	// Turn 은 그 알림이 난 순간의 차례 묶음이다(notification.turn - nil 은 이 판 앞, 0 은 차례 밖, 양수는 처음 진입 id).
	Turn *int64
	// Open 은 그 계정 몫이 아직 미확인인가다(확인 · 처리됨 둘 다 빈 것).
	Open bool
}

// NotificationTargetOf 는 받는 계정 account 몫의 알림 id 의 좌표다. 그 계정의 대상이 아니면 ErrNotFound 다(NotificationIn 과 같은 규칙 -
// 남의 알림 · 없는 알림을 가르지 않는다). 카드를 읽지 않는다 - 남의 알림 id 로 카드 상태를 엿보지 못하게 손 확인이 관문보다 먼저 부른다.
func (t *Tx) NotificationTargetOf(account string, id int64) (NotifyTargetRef, error) {
	var out NotifyTargetRef
	var turn sql.NullInt64
	err := t.tx.QueryRowContext(t.ctx, `SELECT t.project, t.item_id, n.turn, (t.acked_at IS NULL AND t.handled_at IS NULL)
		FROM notification_target t JOIN notification n ON n.id = t.notification_id WHERE t.account_id = ? AND t.notification_id = ?`,
		account, id).Scan(&out.Project, &out.Item, &turn, &out.Open)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return NotifyTargetRef{}, notFound(NFNotification, "", fmt.Sprint(id))
	case err != nil:
		return NotifyTargetRef{}, fmt.Errorf("알림 대상 조회 실패(id=%d): %w", id, err)
	}
	if turn.Valid {
		out.Turn = &turn.Int64
	}
	return out, nil
}

// AckNotification 은 받는 계정 account 몫의 알림 id 를 손으로 확인한다(ack_via manual). session 은 확인한 세션이다(acked_session - 비면
// 세션 없는 손 확인이라 NULL). 세션의 인가 · 관문은 부른 쪽이 같은 Tx 에서 먼저 잰다. 이미 확인 · 처리됨이면 안 바꾸고 changed 가 거짓이다.
// 그 계정의 대상이 아니면 ErrNotFound 다(NotificationIn 과 같은 규칙).
func (t *Tx) AckNotification(account string, id int64, session string, at time.Time) (model.Notification, bool, error) {
	res, err := t.tx.ExecContext(t.ctx, `UPDATE notification_target SET acked_at = ?, ack_via = ?, acked_session = ?
		WHERE notification_id = ? AND account_id = ? AND acked_at IS NULL AND handled_at IS NULL`,
		fmtTime(atStamp(at)), AckManual, nullStr(session), id, account)
	if err != nil {
		return model.Notification{}, false, fmt.Errorf("알림 손 확인 실패(id=%d): %w", id, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return model.Notification{}, false, fmt.Errorf("알림 손 확인 결과 확인 실패(id=%d): %w", id, err)
	}
	cur, err := NotificationIn(t.ctx, t.tx, account, id)
	return cur, n > 0, err
}

// AccountLoginIn 은 계정 id 의 로그인 이름이다(없으면 ErrNotFound).
func AccountLoginIn(ctx context.Context, r Reader, id string) (string, error) {
	var login string
	err := r.QueryRowContext(ctx, `SELECT login FROM account WHERE id = ?`, id).Scan(&login)
	if errors.Is(err, sql.ErrNoRows) {
		return "", notFound(NFAccount, "", id)
	}
	if err != nil {
		return "", fmt.Errorf("계정 조회 실패(id=%q): %w", clip(id, 64), err)
	}
	return login, nil
}

// 새 수신함(view=notifications)의 사람 쪽 읽기. 셋 다 필요한 행만 SQL 에서 상한까지 읽는다(카드 전체 · 선행 · 링크 전체를 안 읽는다).
// 사람 노트는 board.IsHumanNote 와 같은 조건(세션 없음 · 제목 머리 mark)이고, 카드 좌표는 링크의 COALESCE(target_project,
// judgment.project) 다 - 옮긴 카드의 옛 노트가 옛 좌표에 다시 선 같은 id 카드의 노트로 읽히지 않는다(범위도 그 좌표로 건다).

// HumanNoteRow 는 카드 하나에 걸린 사람 노트 하나다(Project · Item 은 링크의 좌표).
type HumanNoteRow struct {
	Project, Item string
	Judgment      model.Judgment
}

// ReturnedCard 는 사람 차례에서 돌아왔을 수 있는 열린 카드 하나다(돌아왔는가의 판정은 부르는 쪽 - board.HumanState).
type ReturnedCard struct {
	Project, Item, Title string
	Labels               []string
}

const humanNoteCols = `j.id, j.project, j.session_id, j.at, j.kind, j.title, j.body, j.supersedes`

// withExtra 는 판단 칸(scanJudgment) 뒤에 더 읽을 칸을 붙이는 스캐너다.
type withExtra struct {
	rs    *rowSet
	extra []any
}

func (w withExtra) Scan(dst ...any) error { return w.rs.Scan(append(dst, w.extra...)...) }

// inList 는 `(?, ?, …)` 와 그 값이다(글 · 번호 목록이 같이 쓴다). vs 가 비면 안 된다 - 빈 IN 은 부르는 쪽이 먼저 거른다.
func inList[T string | int64](vs []T) (string, []any) {
	args := make([]any, len(vs))
	for i, v := range vs {
		args[i] = v
	}
	return `(?` + strings.Repeat(`, ?`, len(vs)-1) + `)`, args
}

// RecentHumanNotesIn 은 범위 projects 의 카드에 걸린 사람 노트의 최신 limit 개다(때 내림, 같으면 id 내림 - 원장 정렬). 노트가 범위 안
// 카드 여럿에 걸렸으면 좌표는 그 가운데 (프로젝트, id) 순 첫 카드다. projects 가 비면 빈 결과다.
func RecentHumanNotesIn(ctx context.Context, r Reader, projects []string, mark string, limit int) ([]HumanNoteRow, error) {
	out := []HumanNoteRow{}
	if len(projects) == 0 {
		return out, nil
	}
	in, args := inList(projects)
	q := `SELECT ` + humanNoteCols + `, c.project, c.item FROM judgment j
		JOIN LATERAL (SELECT COALESCE(l.target_project, j.project) AS project, l.target_id AS item FROM judgment_link l
			WHERE l.judgment_id = j.id AND l.target_kind = 'item' AND COALESCE(l.target_project, j.project) IN ` + in + `
			ORDER BY 1, 2 LIMIT 1) c ON true
		WHERE j.session_id IS NULL AND left(j.title, char_length(?)) = ?
		ORDER BY j.at DESC, j.id DESC LIMIT ?`
	args = append(args, mark, mark, limit)
	err := eachRow(ctx, r, q, args, "최근 사람 노트", func(rs *rowSet) error {
		var row HumanNoteRow
		j, err := scanJudgment(withExtra{rs: rs, extra: []any{&row.Project, &row.Item}})
		if err != nil {
			return err
		}
		row.Judgment = j
		out = append(out, row)
		return nil
	})
	return out, err
}

// HumanNotesOfCard 는 카드 (project, item) 에 걸린 사람 노트의 최신 limit 개다(같은 정렬).
func HumanNotesOfCard(ctx context.Context, r Reader, project, item, mark string, limit int) ([]model.Judgment, error) {
	out := []model.Judgment{}
	err := eachRow(ctx, r, `SELECT `+humanNoteCols+` FROM judgment j JOIN judgment_link jl ON jl.judgment_id = j.id
		WHERE `+itemJudgmentWhere+` AND jl.target_id = ? AND j.session_id IS NULL AND left(j.title, char_length(?)) = ?
		ORDER BY j.at DESC, j.id DESC LIMIT ?`, []any{project, item, mark, mark, limit}, "카드의 사람 노트", func(rs *rowSet) error {
		j, err := scanJudgment(rs)
		if err != nil {
			return err
		}
		out = append(out, j)
		return nil
	})
	return out, err
}

// ReturnedCardsIn 은 범위 projects 의 열린 카드 가운데 사람 상태 꼬리표(labels - 두 철자, 원소 비교 fd_labels_have)가 있는 것의 최근
// (만든 때 내림, 같으면 id 내림) limit 장이다. 제목은 NotifyTitleRunes 로 자른다. projects 가 비면 빈 결과다.
func ReturnedCardsIn(ctx context.Context, r Reader, projects, labels []string, limit int) ([]ReturnedCard, error) {
	if len(projects) == 0 {
		return []ReturnedCard{}, nil
	}
	return labeledOpenCardsIn(ctx, r, projects, labels, limit, "돌아온 카드")
}

// AskCardsIn 은 원장 **모든** 프로젝트의 열린 카드 가운데 사람 상태 꼬리표(labels - 두 철자)가 있는 것의 최근 limit 장이다(정렬 · 제목은
// ReturnedCardsIn 과 같다). notices 의 「이 대화 몫」 물음(service.NoticeAsks)이 후보로 읽는다 - 한 대화가 여러 프로젝트에 카드를 만들므로
// 경계는 프로젝트가 아니라 원장이고, 몫은 부르는 쪽이 카드마다 물은 차례 관문으로 가른다.
func AskCardsIn(ctx context.Context, r Reader, labels []string, limit int) ([]ReturnedCard, error) {
	return labeledOpenCardsIn(ctx, r, nil, labels, limit, "물음 후보 카드")
}

// RecentChoiceCardsIn 은 원장 **모든** 프로젝트에서 since 이후 고르기 동작 기록(item.human_act 의 mode 가 choose - 이동이 이어 남긴 기록
// 포함)이 남은 카드의 좌표다 - 카드 상태(열림 · 닫힘)와 꼬리표를 안 본다. 그 카드의 마지막 고르기 기록 id 내림차순(같은 기록 id 는 없다)으로
// 최근 limit 장이다. notices 의 최근 고름(service.NoticeAsks 의 recent_chosen - 닫힌 카드도 정정 대상)이 후보로 읽고, 「그 차례의 물은
// 대화 몫」 · 「그 차례의 마지막 동작이 아직 그 고르기」는 부르는 쪽이 카드마다 다시 잰다(LastTurnGatesIn · HumanTurn). 기록 시각은 고정
// 폭 글이라 글 비교가 시각 비교다(event_by_kind 의 범위).
func RecentChoiceCardsIn(ctx context.Context, r Reader, since time.Time, limit int) ([]model.ItemRef, error) {
	out := []model.ItemRef{}
	err := eachRow(ctx, r, `SELECT project, payload::json ->> 'item', max(id) FROM event
		WHERE kind = '`+EventItemHumanAct+`' AND at >= ? AND project IS NOT NULL AND (payload::json ->> 'mode') = ?
		AND (payload::json ->> 'item') IS NOT NULL
		GROUP BY project, payload::json ->> 'item' ORDER BY max(id) DESC LIMIT ?`, []any{fmtTime(since), board.ActChoose, limit},
		"최근 고름 후보 카드", func(rs *rowSet) error {
			var k model.ItemRef
			var last int64
			if err := rs.Scan(&k.Project, &k.Item, &last); err != nil {
				return err
			}
			out = append(out, k)
			return nil
		})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// labeledOpenCardsIn 은 ReturnedCardsIn · AskCardsIn 의 몸이다. projects 가 nil 이면 프로젝트를 거르지 않는다.
func labeledOpenCardsIn(ctx context.Context, r Reader, projects, labels []string, limit int, what string) ([]ReturnedCard, error) {
	out := []ReturnedCard{}
	if len(labels) == 0 {
		return out, nil
	}
	where, args := "", []any{}
	if projects != nil {
		var in string
		in, args = inList(projects)
		where = `i.project IN ` + in + ` AND `
	}
	has := make([]string, len(labels))
	for i, l := range labels {
		has[i] = `fd_labels_have(i.labels, ?)`
		args = append(args, l)
	}
	args = append(args, limit)
	err := eachRow(ctx, r, `SELECT i.project, i.id, left(i.title, `+fmt.Sprint(NotifyTitleRunes)+`), i.labels FROM item i
		WHERE `+where+`i.state IN ('open', 'claimed') AND (`+strings.Join(has, ` OR `)+`)
		ORDER BY i.created_at DESC, i.id DESC LIMIT ?`, args, what, func(rs *rowSet) error {
		var c ReturnedCard
		var raw string
		if err := rs.Scan(&c.Project, &c.Item, &c.Title, &raw); err != nil {
			return err
		}
		if err := json.Unmarshal([]byte(raw), &c.Labels); err != nil {
			return fmt.Errorf("항목 labels 해석 실패(project=%q id=%q): %w", clip(c.Project, 64), clip(c.Item, 64), err)
		}
		out = append(out, c)
		return nil
	})
	return out, err
}

// LaunchedSessionIn 은 세션 id 의 기기와 띄움 기록(하네스 · launched_attended)이다(꼬리 줄을 실을 세션인가 - judge.LaunchedCoordinator 의
// 재료). 없는 세션은 found 가 거짓이다.
func LaunchedSessionIn(ctx context.Context, r Reader, id string) (machine, harness string, attended *bool, found bool, err error) {
	var h sql.NullString
	var att sql.NullBool
	err = r.QueryRowContext(ctx, `SELECT machine_id, harness, launched_attended FROM session WHERE id = ?`, id).Scan(&machine, &h, &att)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return "", "", nil, false, nil
	case err != nil:
		return "", "", nil, false, fmt.Errorf("세션 띄움 기록 조회 실패(id=%q): %w", clip(id, 64), err)
	}
	return machine, str(h), boolPtrOf(att), true, nil
}
