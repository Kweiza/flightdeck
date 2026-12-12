package service

import (
	"context"
	"time"

	"github.com/kweiza/flightdeck/internal/board"
	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/store"
)

// 이 대화 몫 물음 - GET /api/v1/notices?…&session=S&session_cc=C 의 asks 칸. 채팅 답 정산이 「사람이 지금 답할 수 있는 카드」를 스냅숏으로
// 받는 자리다(설계 「물은 대화 사다리」 · 「답 기록」).
//
// ★ 읽기다. 세션 · 항목 · 이벤트를 쓰지 않는다(읽기 스냅숏 하나 - ReadSnapTx).
// ★ 몫은 새 판정이 아니다: 카드마다 「그 대화가 지금 pick 하면」의 물은 차례 관문(store.AskerGatesIn - 쓰기 관문과 같은 함수 · 같은 재료)을
//   내고 judge.AskPlaceOf 가 수신함 몫(judge.InboxShare 의 mine)과 사람 상태로 가른다. 대기열 인수 후보는 pick 대기열 판정(judgeQueue)
//   그대로다. 수신함 가르기(splitInbox) · 추천의 asker-only(askerPreview)와 같은 함수들이다.
// ★ 경계는 원장 전체다(store.AskCardsIn) - 한 대화가 여러 프로젝트에 카드를 만든다. 그래서 항목마다 프로젝트를 싣는다.

// asks 의 대화 증명 표지(NoticeAsks.ForCC)다.
const (
	AsksForCCOK      = "ok"
	AsksForCCRefused = "refused"
)

// NoticeAsks 는 notices 의 asks 칸이다.
//   - ForCC: 대화 증명(for_cc)이 섰나(ok · refused). refused 면 목록은 늘 비고 Refused 가 까닭이다(judge.AsksRefusal).
//   - Open: 이 대화가 물은 열린 차례, 아직 답 없음.
//   - QueueTakeable: 받을 세션 없음 · 조용함으로 열린 차례 가운데 이 대화가 대기열에서 집을 수 있는 것(pick 대기열 판정이 선 것).
//   - RecentChosen: 이 대화가 물은 열린 차례 가운데 최근(judge.AskChosenWindow) 고른 보기가 남은 것.
//   - Truncated: 목록 상한(judge.AsksCap) 또는 후보 읽기 상한(judge.AskCandidateReadMax)에 닿았다 - 안 보인 것이 없다는 뜻이 아니다.
//   - Unread: 몫을 못 읽었다(서버 로그에 사유) - 목록이 비어도 「없음」이 아니다.
//
// 목록은 카드 생성 내림차순이다.
type NoticeAsks struct {
	ForCC         string      `json:"for_cc"`
	Refused       string      `json:"refused,omitempty"`
	Open          []AskCard   `json:"open"`
	QueueTakeable []AskCard   `json:"queue_takeable"`
	RecentChosen  []AskChosen `json:"recent_chosen"`
	Truncated     bool        `json:"asks_truncated"`
	Unread        bool        `json:"unread,omitempty"`
}

// AskCard 는 물음 카드 하나다. 모두 같은 읽기 스냅숏의 값이다.
//   - Turn · Mark: 카드의 열린 물은 차례(처음 진입 id)와 넘기기 세대(물은 세션을 정한 기록 id - judge.AskedOpen). 낡은 답을 가르는 값이다
//     (finish 의 expect_turn · expect_mark 와 같은 값).
//   - Options · OptsHash · Recommend: 본문 선택: 줄의 보기(원문, 적힌 순서), 그 지문(judge.OptsHash), 추천 보기 원문(없으면 빈 글).
//   - View: 사람 동작(/act)의 기대값 표지(board.ViewOf - rev · column · 사람 차례 세대 · 사람 상태).
type AskCard struct {
	Project   string     `json:"project"`
	Item      string     `json:"item"`
	Title     string     `json:"title"`
	Turn      int64      `json:"turn"`
	Mark      int64      `json:"mark"`
	OptsHash  string     `json:"opts_hash"`
	Options   []string   `json:"options"`
	Recommend string     `json:"recommend"`
	View      board.View `json:"view"`
}

// AskChosen 은 최근 고른 물음 카드다(고른 보기는 View.Chosen). ChosenAt 은 그 고르기 노트의 때다.
type AskChosen struct {
	AskCard
	ChosenAt time.Time `json:"chosen_at"`
}

// askLabels 는 asks 후보를 SQL 에서 고르는 사람 상태 꼬리표다(물음 · 답함, 새 이름과 옛 철자). 몫 판정은 judge.AskPlaceOf 가 다시 한다.
var askLabels = statusSpellings(judge.StatusHuman, judge.StatusHumanDone)

// emptyAsks 는 목록이 빈 asks 칸이다(JSON 에서 null 이 아니라 빈 배열).
func emptyAsks(forCC string) *NoticeAsks {
	return &NoticeAsks{ForCC: forCC, Open: []AskCard{}, QueueTakeable: []AskCard{}, RecentChosen: []AskChosen{}}
}

// NoticeAsks 는 대화 (session 행, cc) 몫의 물음이다. 쓰지 않는다. 증명이 안 서면 빈 목록 + 거절 표지, 읽기가 실패하면 빈 목록 + Unread
// (꼬리의 한 칸이 응답 전체를 실패로 만들지 않는다 - NotifyTailOf 와 같은 꼴, 사유는 경고 로그).
func (s *Service) NoticeAsks(ctx context.Context, session, cc string) *NoticeAsks {
	authMachine := store.AuthMachineOf(principalOf(ctx))
	now := s.now()
	var out *NoticeAsks
	err := s.st.ReadSnapTx(ctx, func(t *store.Tx) error {
		var err error
		out, err = s.noticeAsksIn(ctx, t, authMachine, session, cc, now)
		return err
	})
	if err != nil {
		s.log.WarnContext(ctx, "이 대화 몫 물음을 못 읽었다", "session", clip(session, 64), "error", err.Error())
		out = emptyAsks(AsksForCCOK)
		out.Unread = true
	}
	return out
}

// noticeAsksIn 은 NoticeAsks 의 몸이다(한 읽기 스냅숏 t).
func (s *Service) noticeAsksIn(ctx context.Context, t *store.Tx, authMachine, session, cc string, now time.Time) (*NoticeAsks, error) {
	r := t.Reader()
	var row judge.CardSession
	var found bool
	if authMachine != "" {
		var err error
		if row, found, err = store.SessionConversationIn(ctx, r, session); err != nil {
			return nil, err
		}
	}
	if why := judge.AsksProof(authMachine, row, found, cc); why != "" {
		out := emptyAsks(AsksForCCRefused)
		out.Refused = string(why)
		return out, nil
	}
	out := emptyAsks(AsksForCCOK)
	cands, err := store.AskCardsIn(ctx, r, askLabels, judge.AskCandidateReadMax+1)
	if err != nil {
		return nil, err
	}
	if len(cands) > judge.AskCandidateReadMax {
		out.Truncated, cands = true, cands[:judge.AskCandidateReadMax]
	}
	keys := make([]model.ItemRef, len(cands))
	for i, c := range cands {
		keys[i] = model.ItemRef{Project: c.Project, Item: c.Item}
	}
	gates, err := store.AskerGatesIn(ctx, r, judge.GatePick, keys, judge.GateWriter{Conv: &row}, authMachine, now)
	if err != nil {
		return nil, err
	}
	full := func(n int) bool { // 상한에 닿은 목록의 다음 후보는 싣지 않고 잘림으로 센다
		if n < judge.AsksCap {
			return false
		}
		out.Truncated = true
		return true
	}
	for i, c := range cands {
		g := gates[keys[i]]
		place := judge.AskPlaceOf(g.Verdict, c.Labels)
		switch place {
		case judge.AskOpen:
			if full(len(out.Open)) {
				continue
			}
			card, _, err := askCardOf(t, c, g.Open)
			if err != nil {
				return nil, err
			}
			out.Open = append(out.Open, card)
		case judge.AskQueue:
			if full(len(out.QueueTakeable)) {
				continue
			}
			qv, err := s.judgeQueue(ctx, t, c.Project, c.Item, session, now)
			if err != nil {
				return nil, err
			}
			if qv.unfit() != "" {
				continue
			}
			card, _, err := askCardOf(t, c, g.Open)
			if err != nil {
				return nil, err
			}
			out.QueueTakeable = append(out.QueueTakeable, card)
		case judge.AskAnswered:
			card, turn, err := askCardOf(t, c, g.Open)
			if err != nil {
				return nil, err
			}
			var at time.Time
			if turn.Note != nil {
				at = turn.Note.At
			}
			if !judge.ChosenRecent(card.View.Chosen, at, now) || full(len(out.RecentChosen)) {
				continue
			}
			out.RecentChosen = append(out.RecentChosen, AskChosen{AskCard: card, ChosenAt: at})
		}
	}
	return out, nil
}

// askCardOf 는 후보 c 의 물음 카드와 그 사람 차례 세대다(같은 Tx 의 항목 · 개정 · 선점 · 세대 - 사람 동작이 기대값을 다시 재는 것과 같은 함수
// board.ViewOf). open 은 관문 미리 보기가 읽은 카드의 물은 차례다.
func askCardOf(t *store.Tx, c store.ReturnedCard, open judge.AskedOpen) (AskCard, model.HumanTurn, error) {
	it, err := t.GetItem(c.Project, c.Item)
	if err != nil {
		return AskCard{}, model.HumanTurn{}, err
	}
	view, turn, err := humanActView(t, it)
	if err != nil {
		return AskCard{}, model.HumanTurn{}, err
	}
	choices := board.DirectivesOf(it.Body, board.Bases{}).Choices
	if choices == nil {
		choices = []string{}
	}
	return AskCard{Project: c.Project, Item: c.Item, Title: c.Title, Turn: open.Turn, Mark: open.Mark,
		OptsHash: judge.OptsHash(choices), Options: choices, Recommend: board.RecommendedChoice(it.Body, choices), View: view}, turn, nil
}
