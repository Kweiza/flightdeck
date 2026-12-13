package store

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"time"

	"github.com/kweiza/flightdeck/internal/board"
)

// 세션 카드의 대화 표지 - 질문 대기(session.ask_mark) · 연결할 카드 미확인(session.unlinked) · 사람 손 판정(session.human). 세션 신호 길
// (POST /sessions/{id}/signals 의 표지 kind)이 그 세션 행을 다시 읽은 같은 Tx 에서 insertEvent 로 남긴다. 신호 시각(session.beat · Beat)은
// 건드리지 않는다 - 표지는 활동이 아니다. 최근 소유자 지시(session.prompt_head)는 prompt 신호의 같은 Tx 다(answer_event.go).
//
// ★ 표지마다 그 순간 세션 행의 대화(cc)를 싣는다. 읽기는 세션 행의 **지금** cc 의 것만 본다 - 재개는 같은 cc 라 이어지고, /clear 뒤의 새
// 대화는 앞 대화의 표지를 안 물려받는다.
// ★ 읽기는 증분 045 의 부분 색인 event_session_mark_by_session 을 (세션, 종류, 대화 지문) 범위의 끝 몇 행으로 탄다 - 세션 박동이 쌓인 세션
// 색인을 거꾸로 거르지 않는다. 종류는 문장에 글자로 박는다(sessionMarksSQL).
// ★ 그 색인의 대화 키는 payload 식이라 이 네 종류의 쓰기마다 payload 를 JSON 으로 푼다 - 글 값에 \u0000 이 남으면 그 쓰기(같은 Tx 의
// 신호까지)가 실패한다. payload 는 json.Marshal 로 짓고, 원장 칸 관문(cellgate)이 글 값의 \u0000 을 바꿔 넣은 뒤에 닿는다.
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

// sessionMarksSQL 은 세션 묶음(첫 둘째 자리표시 - 세션 id 와 그 세션 행의 지금 대화를 같은 순서로) 각각의 대화 표지 끝 행들이다: 질문 표지 ·
// 사람 손은 마지막 하나, 최근 소유자 지시는 셋째 자리표시 개, 연결할 카드 미확인은 시각 하한(넷째) 뒤 다섯째 자리표시 개. 묶음 전체가 문장
// 하나다(세션 × 종류마다 문장을 내지 않는다).
//
// ★ 종류는 갈래마다 **글자 그대로** 박는다(kind = $n 이 아니다). 일반 계획(서버가 prepared 문을 여섯 번째 실행부터 바꿀 수 있는 계획)은
// 매개변수의 값을 모르니 kind = $n 으로는 부분 색인 event_session_mark_by_session(증분 045)의 조건을 증명하지 못해 그 색인을 못 탄다 - 023 과
// 같은 까닭이다. 갈래마다 (session_id, kind, cc 지문) 범위를 id 거꾸로 읽고 LIMIT 에서 멈춘다(시각 · 원문 cc 만 범위 안 거름). 지문 조건의 식
// `md5(payload::json ->> 'cc')` 는 색인의 셋째 키와 글자 그대로 같아야 Index Cond 에 든다 - 다르면 cc 가 사후 거름으로 밀려, 한 세션 행에
// 쌓인 앞 대화들의 행을 지금 대화의 행이 나올 때까지 다 훑는다. 원문 동등 조건 `(payload::json ->> 'cc') = c.cc` 은 지문 충돌을 거르는
// 몫이라 함께 둔다(빼면 지문이 같은 다른 대화의 표지가 섞인다). 계획 시험이 planSessionMarkBySession 으로 잠근다.
const sessionMarksSQL = `SELECT c.sid, m.id, m.kind, m.at, m.payload FROM unnest(?::text[], ?::text[]) AS c(sid, cc)
	CROSS JOIN LATERAL (
		(SELECT id, kind, at, payload FROM event WHERE session_id = c.sid AND kind = 'session.ask_mark' AND md5(payload::json ->> 'cc') = md5(c.cc) AND (payload::json ->> 'cc') = c.cc
			ORDER BY id DESC LIMIT 1)
		UNION ALL
		(SELECT id, kind, at, payload FROM event WHERE session_id = c.sid AND kind = 'session.human' AND md5(payload::json ->> 'cc') = md5(c.cc) AND (payload::json ->> 'cc') = c.cc
			ORDER BY id DESC LIMIT 1)
		UNION ALL
		(SELECT id, kind, at, payload FROM event WHERE session_id = c.sid AND kind = 'session.prompt_head' AND md5(payload::json ->> 'cc') = md5(c.cc) AND (payload::json ->> 'cc') = c.cc
			ORDER BY id DESC LIMIT ?)
		UNION ALL
		(SELECT id, kind, at, payload FROM event WHERE session_id = c.sid AND kind = 'session.unlinked' AND md5(payload::json ->> 'cc') = md5(c.cc) AND (payload::json ->> 'cc') = c.cc
			AND at >= ? ORDER BY id DESC LIMIT ?)
	) m`

// sessionMarkBatch 는 sessionMarksSQL 한 번에 싣는 세션 수다(배열 자리표시라 문장 길이와 무관하다 - 한 응답의 행 수를 묶는다).
const sessionMarkBatch = 200

// SessionConv 는 대화 표지를 읽을 세션과 그 세션 행의 지금 대화다.
type SessionConv struct{ Session, CC string }

// SessionMarksOf 는 세션마다 지금 대화의 표지를 짓는다(board.ConversationOf). now 는 미확인 창의 끝이다. 표지가 없는 세션은 맵에 없다.
// 대화를 모르는(cc 빈) 세션은 읽지 않는다. 읽기 오류는 오류다(화면은 「못 읽음」 - 「표지 없음」이 아니다). 사건 payload 를 못 읽은 행은
// 그 행만 건너뛴다(한 줄의 망가짐이 줄 전체를 지우지 않게). 같은 세션이 두 번 오면 한 번만 읽는다.
func (s *Store) SessionMarksOf(ctx context.Context, convs []SessionConv, now time.Time) (map[string]*board.ProgressConversation, error) {
	since := fmtTime(now.Add(-board.ConvUnlinkedWindow))
	var sids, ccs []string
	seen := map[string]bool{}
	for _, c := range convs {
		if c.Session == "" || c.CC == "" || seen[c.Session] {
			continue
		}
		seen[c.Session] = true
		sids, ccs = append(sids, c.Session), append(ccs, c.CC)
	}
	evs := map[string][]board.ConvEvent{}
	unlinked := map[string]int{}
	for len(sids) > 0 {
		n := min(len(sids), sessionMarkBatch)
		args := []any{sids[:n:n], ccs[:n:n], board.ConvHeadsMax, since, board.ConvUnlinkedMax}
		sids, ccs = sids[n:], ccs[n:]
		err := eachRow(ctx, s.db, sessionMarksSQL, args, "대화 표지", func(rs *rowSet) error {
			var id int64
			var sid, kind, at, payload string
			if err := rs.Scan(&sid, &id, &kind, &at, &payload); err != nil {
				return err
			}
			if kind == EventSessionUnlinked {
				unlinked[sid]++
			}
			if e, ok := convEventOf(id, kind, at, payload); ok {
				evs[sid] = append(evs[sid], e)
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	out := map[string]*board.ProgressConversation{}
	for sid := range seen {
		// 갈래 순서 · 갈래 안 순서를 행 순서에 기대지 않는다(UNION ALL 의 출력 순서는 약속이 아니다) - 사건 번호 거꾸로 늘어놓는다.
		slices.SortFunc(evs[sid], func(a, b board.ConvEvent) int { return cmp.Compare(b.ID, a.ID) })
		if conv := board.ConversationOf(evs[sid], unlinked[sid] >= board.ConvUnlinkedMax); conv != nil {
			out[sid] = conv
		}
	}
	return out, nil
}

// endedUnlinkedSQL 은 프로젝트(첫째 자리표시)의 미확인 창(둘째 - 시각 하한) 안 「연결할 카드 미확인」 표지를 가진 세션과 그 세션 행의 지금
// 대화다 - 표지의 대화가 세션 행의 지금 cc 인 것만(SessionMarksOf 와 같은 규칙 - /clear 뒤 새 대화는 앞 대화의 표지를 안 물려받는다), 셋째
// 자리표시의 세션(창 안 세션 - 이미 읽었다)은 빼고, 가장 늦은 표지 순으로 넷째 자리표시 개.
//
// ★ 종류는 글자 그대로 박는다(sessionMarksSQL 과 같은 까닭 - 일반 계획이 부분 색인 조건을 증명하게). event 는 증분 045 의 부분 색인
// event_unlinked_by_project 의 (project, at 하한) 범위로만 읽는다 - 창 안 행만 닿고, 그 프로젝트의 미확인 이력 전부나 남의 프로젝트 창은
// 안 훑는다. 계획 시험이 planUnlinkedByProject 로 잠근다.
// ★ 창 안 표지를 먼저 모으고(MATERIALIZED) 세션 행을 그 표지마다 찾는다 - 세션 쪽에서 시작하는 계획(그 프로젝트의 세션 이력 전부를 돌며
// 표지를 찾기)을 막는다. 모은 행은 모두 session.unlinked 라 payload 를 JSON 으로 푸는 식이 다른 종류의 행(JSON 이 아닌 payload)에 닿지
// 않는다(거름 식의 평가 순서는 약속이 아니다).
const endedUnlinkedSQL = `WITH m AS MATERIALIZED (
		SELECT id, project, session_id, payload FROM event
		WHERE kind = 'session.unlinked' AND project = ? AND at >= ? AND session_id <> ALL (?::text[]))
	SELECT m.session_id, s.cc_session_id FROM m JOIN session s ON s.id = m.session_id
	WHERE s.project = m.project AND (m.payload::json ->> 'cc') = s.cc_session_id
	GROUP BY m.session_id, s.cc_session_id ORDER BY max(m.id) DESC, m.session_id LIMIT ?`

// EndedUnlinkedSessions 는 프로젝트 project 에서 skip(창 안 세션 - 부른 쪽이 이미 표지를 읽었다) 밖의, 미확인 창(now 앞 board.ConvUnlinkedWindow)
// 안에 지금 대화의 「연결할 카드 미확인」 표지를 가진 세션들이다 - 대화가 끝나 창(2시간) 밖으로 나간 세션의 표지를 보드에 싣는 재료다
// (SessionMarksOf 에 그대로 넘긴다). 가장 늦은 표지 순으로 max 개, 그보다 많으면 more 가 참이다(안 보임 ≠ 없음 - 부른 쪽이 말한다).
// 읽기만 한다 - 세션 행 · 신호 시각을 안 건드린다(표지는 활동이 아니다).
func (s *Store) EndedUnlinkedSessions(ctx context.Context, project string, skip []string, now time.Time, max int) (convs []SessionConv, more bool, err error) {
	if skip == nil {
		skip = []string{}
	}
	args := []any{project, fmtTime(now.Add(-board.ConvUnlinkedWindow)), skip, max + 1}
	err = eachRow(ctx, s.db, endedUnlinkedSQL, args, "끝난 대화의 미확인 표지", func(rs *rowSet) error {
		var c SessionConv
		if err := rs.Scan(&c.Session, &c.CC); err != nil {
			return err
		}
		convs = append(convs, c)
		return nil
	})
	if err != nil {
		return nil, false, err
	}
	if len(convs) > max {
		return convs[:max], true, nil
	}
	return convs, false, nil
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
