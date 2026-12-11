package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
)

// 받을 세션 읽기 - 카드의 받을 세션 상태(judge.Receiver) · 답 대기 · 넘길 후보의 원장 재료다(DESIGN 「넘기기와 대기열」). 조회만 한다 -
// 세션 · 항목 · 이벤트를 쓰지 않는다. 판정은 judge 의 순수 함수(Receiver · HandoffFit · OrderReceiverCandidates)가 한다.

// ReceiverRead 는 카드 하나의 받을 세션 읽기다: 판정(judge.Receiver - 관문과 같은 재료 · 같은 생존)과 표시 재료.
//   - MachineName: 물은 대화 기기의 이름(대화 표지 board.ConversationLabel 의 재료 - 비면 옛 기기).
//   - ClearedTo: 물은 세션 행의 지금 cc 가 기록의 cc 와 다르면(/clear) 그 지금 cc, 아니면 빈 글이다. 힌트이고 판정을 당기지 않는다.
type ReceiverRead struct {
	View        judge.ReceiverView
	MachineName string
	ClearedTo   string
}

// ReceiversIn 은 읽는 면 q(한 읽기 스냅숏)에서 카드 keys 가운데 열린 물은 차례 카드마다 받을 세션을 낸다(서버 지금 now). 차례 밖 · 없는
// 카드는 결과에 없다. 카드의 물은 차례는 관문 미리 보기와 같은 일괄 읽기(askedOpensIn)이고, 관측 · 기기 이름 · 세션 행은 대화 · 기계 ·
// 세션마다 한 번 읽는다. 읽기 오류는 오류다.
func ReceiversIn(ctx context.Context, q Reader, keys []model.ItemRef, now time.Time) (map[model.ItemRef]ReceiverRead, error) {
	opens, err := askedOpensIn(ctx, q, keys)
	if err != nil {
		return nil, err
	}
	seenOf := seenCache(ctx, q)
	names := map[string]string{}
	ccs := map[string]string{}
	out := make(map[model.ItemRef]ReceiverRead, len(opens))
	for k, open := range opens {
		a := open.Asked.Asker
		if a == nil || !open.Asked.Only {
			out[k] = ReceiverRead{View: judge.Receiver(open, nil, now)}
			continue
		}
		seen, err := seenOf(a.Machine, a.CC)
		if err != nil {
			return nil, err
		}
		r := ReceiverRead{View: judge.Receiver(open, seen, now)}
		name, ok := names[a.Machine]
		if !ok {
			if name, err = machineNameIn(ctx, q, a.Machine); err != nil {
				return nil, err
			}
			names[a.Machine] = name
		}
		r.MachineName = name
		if a.ID != "" {
			cc, ok := ccs[a.ID]
			if !ok {
				conv, found, err := sessionConversationIn(ctx, q, a.ID)
				if err != nil {
					return nil, err
				}
				if found && conv.Machine == a.Machine {
					cc = conv.CC
				}
				ccs[a.ID] = cc
			}
			if cc != "" && cc != a.CC {
				r.ClearedTo = cc
			}
		}
		out[k] = r
	}
	return out, nil
}

// machineNameIn 은 기기 machine 의 이름이다(없거나 옛 기기면 빈 글).
func machineNameIn(ctx context.Context, q Reader, machine string) (string, error) {
	var name sql.NullString
	err := q.QueryRowContext(ctx, `SELECT name FROM machine WHERE id = ?`, machine).Scan(&name)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("기기 이름 조회 실패(machine=%q): %w", clip(machine, 64), err)
	}
	return str(name), nil
}

// TurnWait 는 카드 하나의 답 대기다: 그 차례에 묶인 알림의 열린 대상(확인 · 처리됨 아님, 계정 무관) 수와 그 가운데 가장 이른 알림 시각.
type TurnWait struct {
	Count int
	Since time.Time
}

// turnWaitsChunk 는 TurnWaitsIn 이 한 질의로 읽는 카드 수다.
const turnWaitsChunk = 200

// TurnWaitsIn 은 읽는 면 q 에서 프로젝트 project 의 카드마다(turns - 항목 id → 그 카드의 열린 물은 차례의 처음 진입 id) 답 대기를 낸다. 열린
// 대상이 없는 카드는 결과에 없다. 묶음 규칙은 계획기 · 관문과 같은 judge.TurnBound 하나다: 알림의 차례가 그 차례와 같거나 NULL(차례 묶음 앞의
// 옛 알림 - 카드의 지금 차례를 따른다)이면 묶인 것이고, 0(차례 밖) · 다른 차례(끝난 차례)는 아니다. 질의는 프로젝트마다 묶음 하나다
// (notification_by_item).
func TurnWaitsIn(ctx context.Context, q Reader, project string, turns map[string]int64) (map[string]TurnWait, error) {
	ids := make([]string, 0, len(turns))
	for id, turn := range turns {
		if turn > 0 {
			ids = append(ids, id)
		}
	}
	out := map[string]TurnWait{}
	for len(ids) > 0 {
		n := min(len(ids), turnWaitsChunk)
		in, args := inList(ids[:n])
		err := eachRow(ctx, q, `SELECT n.item_id, n.turn, count(*), min(n.created_at)
			FROM notification n JOIN notification_target nt ON nt.notification_id = n.id
			WHERE n.project = ? AND n.item_id IN `+in+` AND nt.acked_at IS NULL AND nt.handled_at IS NULL
			GROUP BY n.item_id, n.turn`, append([]any{project}, args...), "답 대기", func(rs *rowSet) error {
			var item, since string
			var turn sql.NullInt64
			var count int
			if err := rs.Scan(&item, &turn, &count, &since); err != nil {
				return err
			}
			var bound *int64
			if turn.Valid {
				bound = &turn.Int64
			}
			if !judge.TurnBound(bound, judge.AskedOpen{Turn: turns[item]}) {
				return nil
			}
			at, err := parseTime(since)
			if err != nil {
				return fmt.Errorf("답 대기 알림 시각 해석 실패(project=%q item=%q): %w", clip(project, 64), clip(item, 64), err)
			}
			w := out[item]
			if w.Count == 0 || at.Before(w.Since) {
				w.Since = at
			}
			w.Count += count
			out[item] = w
			return nil
		})
		if err != nil {
			return nil, err
		}
		ids = ids[n:]
	}
	return out, nil
}

// ReceiverSessionQuery 는 넘길 후보 대화를 읽을 범위다(계획기 후보 범위와 같은 축 - DeviceCandidateQuery 의 범위 칸): Project(비면 프로젝트 ·
// 루트 범위를 안 읽는다), Sessions(카드 직접 세션 id), Pairs(그 열쇠의 (기계, cc)).
type ReceiverSessionQuery struct {
	Project  string
	Sessions []string
	Pairs    []MachineCC
}

// ReceiverSessionMax 는 넘길 후보 대화 읽기 한 번의 대화 상한이다(넘으면 Truncated - 화면은 「더 있다」를 알린다).
const ReceiverSessionMax = 64

// ReceiverSession 은 넘길 후보 대화 하나다: 그 대화(기계, cc)의 열린 세션 행 가운데 가장 새 것(세션 id 는 ULID 라 사전순이 시간순이다).
type ReceiverSession struct {
	Session string
	Machine string
	CC      string
}

// ReceiverSessionsIn 은 읽는 면 q 에서 범위 rq 안의 열린 세션 행을 대화(기계, cc)로 묶어 낸다(cc 가 빈 CLI 세션은 대화가 아니라 뺀다).
// 상한 앞에서 넘길 수 없는 대화를 거른다 - 경계 밖(세션 done · 기기 철회 - liveBoundsSQL, 받을 대상 판정의 InBounds 와 같은 술어)과 관측이
// 하나도 없는 대화(conversation_seen 행 없음 - judge.HandoffFit 이 늘 target_gone 으로 거른다)다. 대화 순서는 마지막 관측 늦은 순(signal_at ·
// device_at 가운데 늦은 것) · (기계, cc) 순이다 - 살아 있는 대화가 상한에 잘리지 않게. 상한을 넘으면 truncated 가 참이다(앞
// ReceiverSessionMax 개만). 기기 세션 관측(device_session) 없이 원장 행만 본다 - 닿음은 부른 쪽이 기기 관측(DeviceCandidatesIn)으로 따로 잰다.
func ReceiverSessionsIn(ctx context.Context, q Reader, rq ReceiverSessionQuery) ([]ReceiverSession, bool, error) {
	scope, args := sessionScopeSQL(rq.Project, rq.Sessions, rq.Pairs)
	out := []ReceiverSession{}
	if scope == "" {
		return out, false, nil
	}
	args = append([]any{string(model.SessionDone)}, args...)
	args = append(args, ReceiverSessionMax+1)
	err := eachRow(ctx, q, `SELECT max(s.id), s.machine_id, s.cc_session_id,
			max(greatest(coalesce(cs.signal_at, ''), coalesce(cs.device_at, ''))) AS last_seen
		FROM session s LEFT JOIN machine m ON m.id = s.machine_id
		JOIN conversation_seen cs ON cs.machine_id = s.machine_id AND cs.cc_session_id = s.cc_session_id
		WHERE `+liveBoundsSQL+` AND s.cc_session_id <> '' AND (`+scope+`)
		GROUP BY s.machine_id, s.cc_session_id ORDER BY last_seen DESC, s.machine_id, s.cc_session_id LIMIT ?`, args, "넘길 후보 대화",
		func(rs *rowSet) error {
			var r ReceiverSession
			var last string
			if err := rs.Scan(&r.Session, &r.Machine, &r.CC, &last); err != nil {
				return err
			}
			out = append(out, r)
			return nil
		})
	if err != nil {
		return nil, false, err
	}
	if len(out) > ReceiverSessionMax {
		return out[:ReceiverSessionMax], true, nil
	}
	return out, false, nil
}

// ConversationClaimsIn 은 읽는 면 q 에서 대화 convs 마다 그 대화의 세션 행이 쥔 살아 있는 선점(프로젝트 · 항목 순)이다. 쥔 것이 없는 대화는
// 결과에 없다.
func ConversationClaimsIn(ctx context.Context, q Reader, convs []MachineCC) (map[MachineCC][]model.ItemRef, error) {
	out := map[MachineCC][]model.ItemRef{}
	if len(convs) == 0 {
		return out, nil
	}
	var scope []string
	var args []any
	for _, c := range convs {
		scope = append(scope, `(s.machine_id = ? AND s.cc_session_id = ?)`)
		args = append(args, c.Machine, c.CC)
	}
	err := eachRow(ctx, q, `SELECT s.machine_id, s.cc_session_id, c.project, c.item_id FROM claim c JOIN session s ON s.id = c.session_id
		WHERE c.released_at IS NULL AND (`+strings.Join(scope, ` OR `)+`) ORDER BY c.project, c.item_id`, args, "후보 대화의 선점",
		func(rs *rowSet) error {
			var k MachineCC
			var ref model.ItemRef
			if err := rs.Scan(&k.Machine, &k.CC, &ref.Project, &ref.Item); err != nil {
				return err
			}
			out[k] = append(out[k], ref)
			return nil
		})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// AskedItem 은 열린 물은 차례 카드 하나와 그 물은 차례다.
type AskedItem struct {
	Item string
	Open judge.AskedOpen
}

// AskedByIn 은 읽는 면 q 에서 프로젝트 project 의 열린 카드 가운데 열린 물은 차례의 물은 대화가 conv 인 것이다(id 순). 같은 물은 대화의 카드
// 묶음(넘기기 「이 대화가 물은 n장 모두」)의 재료이고, 물은 차례는 관문 · 받을 세션 칸과 같은 일괄 읽기(askedOpensIn)다.
func AskedByIn(ctx context.Context, q Reader, project string, conv MachineCC) ([]AskedItem, error) {
	var keys []model.ItemRef
	err := eachRow(ctx, q, `SELECT id, labels, state FROM item WHERE project = ? AND state IN ('open', 'claimed') ORDER BY id`,
		[]any{project}, "물은 차례 카드 목록", func(rs *rowSet) error {
			var id, labels, state string
			if err := rs.Scan(&id, &labels, &state); err != nil {
				return err
			}
			if cardTurnOpen(labels, state) {
				keys = append(keys, model.ItemRef{Project: project, Item: id})
			}
			return nil
		})
	if err != nil {
		return nil, err
	}
	opens, err := askedOpensIn(ctx, q, keys)
	if err != nil {
		return nil, err
	}
	out := []AskedItem{}
	for _, k := range keys {
		open, ok := opens[k]
		if a := open.Asked.Asker; ok && a != nil && a.Machine == conv.Machine && a.CC == conv.CC {
			out = append(out, AskedItem{Item: k.Item, Open: open})
		}
	}
	return out, nil
}
