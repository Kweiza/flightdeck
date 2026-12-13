package store

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/kweiza/flightdeck/internal/board"
)

// 세션 카드의 대화 표지 - 질문 대기(session.ask_mark) · 연결할 카드 미확인(session.unlinked) · 사람 손 판정(session.human). 세션 신호 길
// (POST /sessions/{id}/signals 의 표지 kind)이 그 세션 행을 다시 읽은 같은 Tx 에서 insertEvent 로 남긴다. 신호 시각(session.beat · Beat)은
// 건드리지 않는다 - 표지는 활동이 아니다. 최근 소유자 지시(session.prompt_head)는 prompt 신호의 같은 Tx 다(answer_event.go).
//
// ★ 표지마다 그 순간 세션 행의 대화(cc)를 싣는다. 읽기는 세션 행의 **지금** cc 의 것만 본다 - 재개는 같은 cc 라 이어지고, /clear 뒤의 새
// 대화는 앞 대화의 표지를 안 물려받는다.
// ★ 읽기는 증분 045 의 부분 색인 event_session_mark_by_session 을 (세션, 종류) 범위의 끝 몇 행으로 탄다 - 세션 박동이 쌓인 세션 색인을
// 거꾸로 거르지 않는다.
const (
	EventSessionAskMark  = board.ConvKindAskMark
	EventSessionUnlinked = board.ConvKindUnlinked
	EventSessionHuman    = board.ConvKindHuman
)

// SessionMark 는 대화 표지 한 줄이다. Kind 는 EventSession* 셋 중 하나, CC 는 그 순간 세션 행의 대화다. 칸은 종류마다 쓰는 것만 싣는다 -
// 질문 표지(Seq · Shape · Head), 미확인(Seq · Head · Why), 사람 손(Verdict · Via). Head 는 부른 쪽이 가린 뒤 자른 조각이다.
type SessionMark struct {
	Kind         string
	CC           string
	Seq          int64
	Shape        string
	Head         string
	Why          string
	Verdict, Via string
}

// RecordSessionMark 는 대화 표지 한 줄을 이 Tx 에 넣는다.
func (t *Tx) RecordSessionMark(project, session string, m SessionMark, at time.Time) error {
	p := map[string]any{"cc": m.CC}
	switch m.Kind {
	case EventSessionAskMark:
		p["seq"], p["shape"], p["head"] = m.Seq, m.Shape, m.Head
	case EventSessionUnlinked:
		p["seq"], p["head"], p["why"] = m.Seq, m.Head, m.Why
	case EventSessionHuman:
		p["verdict"], p["via"] = m.Verdict, m.Via
	default:
		return fmt.Errorf("모르는 대화 표지 종류 %q", clip(m.Kind, 32))
	}
	body, err := json.Marshal(p)
	if err != nil {
		return fmt.Errorf("대화 표지 직렬화 실패: %w", err)
	}
	return t.insertEvent(at, project, session, m.Kind, string(body))
}

// sessionMarkSQL 은 세션 · 종류 · 대화의 끝 행들이다(event_session_mark_by_session 의 (session_id, kind) 범위를 id 거꾸로 - cc 는 범위 안
// 거름). sessionMarkSinceSQL 은 거기에 시각 하한을 더한 것이다(연결할 카드 미확인의 창).
const (
	sessionMarkSQL = `SELECT id, at, payload FROM event
	WHERE session_id = ? AND kind = ? AND (payload::json ->> 'cc') = ? ORDER BY id DESC LIMIT ?`
	sessionMarkSinceSQL = `SELECT id, at, payload FROM event
	WHERE session_id = ? AND kind = ? AND (payload::json ->> 'cc') = ? AND at >= ? ORDER BY id DESC LIMIT ?`
)

// SessionConv 는 대화 표지를 읽을 세션과 그 세션 행의 지금 대화다.
type SessionConv struct{ Session, CC string }

// SessionMarksOf 는 세션마다 지금 대화의 표지를 짓는다(board.ConversationOf). now 는 미확인 창의 끝이다. 표지가 없는 세션은 맵에 없다.
// 대화를 모르는(cc 빈) 세션은 읽지 않는다. 읽기 오류는 오류다(화면은 「못 읽음」 - 「표지 없음」이 아니다). 사건 payload 를 못 읽은 행은
// 그 행만 건너뛴다(한 줄의 망가짐이 줄 전체를 지우지 않게).
func (s *Store) SessionMarksOf(ctx context.Context, convs []SessionConv, now time.Time) (map[string]*board.ProgressConversation, error) {
	out := map[string]*board.ProgressConversation{}
	since := fmtTime(now.Add(-board.ConvUnlinkedWindow))
	for _, c := range convs {
		if c.Session == "" || c.CC == "" {
			continue
		}
		var evs []board.ConvEvent
		full := false
		for _, q := range []struct {
			kind  string
			limit int
		}{{EventSessionAskMark, 1}, {EventSessionHuman, 1}, {EventSessionPromptHead, board.ConvHeadsMax}, {EventSessionUnlinked, board.ConvUnlinkedMax}} {
			query, args := sessionMarkSQL, []any{c.Session, q.kind, c.CC, q.limit}
			if q.kind == EventSessionUnlinked {
				query, args = sessionMarkSinceSQL, []any{c.Session, q.kind, c.CC, since, q.limit}
			}
			n := 0
			err := eachRow(ctx, s.db, query, args, "대화 표지", func(rs *rowSet) error {
				var id int64
				var at, payload string
				if err := rs.Scan(&id, &at, &payload); err != nil {
					return err
				}
				n++
				if e, ok := convEventOf(id, q.kind, at, payload); ok {
					evs = append(evs, e)
				}
				return nil
			})
			if err != nil {
				return nil, err
			}
			if q.kind == EventSessionUnlinked && n >= q.limit {
				full = true
			}
		}
		if conv := board.ConversationOf(evs, full); conv != nil {
			out[c.Session] = conv
		}
	}
	return out, nil
}

// convEventOf 는 대화 표지 사건 한 행을 읽은 것이다. 시각 · payload 를 못 읽으면 거짓이다.
func convEventOf(id int64, kind, at, payload string) (board.ConvEvent, bool) {
	when, ok := parseStamp(at)
	if !ok {
		return board.ConvEvent{}, false
	}
	var p struct {
		Seq     int64  `json:"seq"`
		Shape   string `json:"shape"`
		Head    string `json:"head"`
		Why     string `json:"why"`
		Verdict string `json:"verdict"`
		Via     string `json:"via"`
	}
	if err := json.Unmarshal([]byte(payload), &p); err != nil {
		return board.ConvEvent{}, false
	}
	return board.ConvEvent{ID: id, Kind: kind, At: when, Seq: p.Seq, Shape: p.Shape, Head: p.Head, Why: p.Why, Verdict: p.Verdict, Via: p.Via}, true
}
