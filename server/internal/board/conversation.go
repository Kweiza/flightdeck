package board

import "time"

// 세션 카드의 대화 표지 - 진행 화면 세션 줄이 그 세션의 **지금 대화**(세션 행의 cc)에 대해 그리는 넷이다. 모두 원장 사건(session.*)이고
// 훅의 로컬 기록을 정산 자식이 올린 것이다(질문 표지 · 연결할 카드 미확인 · 사람 손 판정) - 최근 소유자 지시만 prompt 신호와 같은 Tx 다.
//   - 질문 대기: 그 대화가 사람에게 던진 예/아니오 · 산문 질문(카드가 아니다). 대화마다 마지막 하나이고, 지움 표지(cleared)가 오거나
//     그 뒤에 사람 출처 프롬프트(최근 소유자 지시)가 오면 저절로 사라진다.
//   - 연결할 카드 미확인: 답 꼴의 사람 원문인데 어느 카드의 답인지 정하지 못한 것(최근 창 안, 접수 번호로 겹침 없이 센다).
//   - 최근 소유자 지시: 사람 출처 프롬프트의 앞부분(가린 뒤 자른 조각) 최근 몇 개.
//   - 사람 손: 그 대화를 사람이 치는가의 판정과 근거(via) - 오판을 사람이 본다.
// 글은 모두 서버가 가리고 자른 조각이다(service 의 answerQuote). 화면은 텍스트 노드로만 그리고 제어 문자를 한 번 더 걷는다.

// 대화 표지 사건 종류의 이름(store 의 Event* 와 같은 글 - 여기는 순수 판정의 열쇠다).
const (
	ConvKindAskMark  = "session.ask_mark"
	ConvKindUnlinked = "session.unlinked"
	ConvKindHuman    = "session.human"
	ConvKindHead     = "session.prompt_head"
)

// 질문 표지의 꼴(ConvAskMark.Shape)이다. AskCleared 는 표지를 거두는 사건의 꼴이다(그리지 않는다).
const (
	AskShapeYesNo = "yesno"
	AskShapeProse = "prose"
	AskCleared    = "cleared"
)

// ConvHeadsMax 는 세션 줄에 그리는 최근 소유자 지시 수다.
const ConvHeadsMax = 3

// ConvUnlinkedMax 는 연결할 카드 미확인을 세는 상한이다(넘으면 More - 「n건 넘게」).
const ConvUnlinkedMax = 32

// ConvUnlinkedWindow 는 연결할 카드 미확인을 세는 창이다(그 대화의 로컬 표지가 남는 기한과 같다).
const ConvUnlinkedWindow = 7 * 24 * time.Hour

// ProgressConversation 은 세션 줄의 대화 표지다(없는 칸은 null · 빈 목록). nil 이면 그릴 것이 없다.
type ProgressConversation struct {
	AskMark  *ConvAskMark  `json:"ask_mark"`
	Unlinked *ConvUnlinked `json:"unlinked"`
	Heads    []ConvHead    `json:"heads"`
	Human    *ConvHuman    `json:"human"`
}

// ConvAskMark 는 질문 대기 표지다. Shape 는 AskShapeYesNo · AskShapeProse, Head 는 질문 앞부분이다.
type ConvAskMark struct {
	Shape string    `json:"shape"`
	Head  string    `json:"head"`
	At    time.Time `json:"at"`
}

// ConvUnlinked 는 연결할 카드 미확인 표지다: 창 안 건수(접수 번호로 겹침 없이), 상한을 넘었나, 가장 늦은 것의 원문 앞부분 · 때.
type ConvUnlinked struct {
	Count int       `json:"count"`
	More  bool      `json:"more"`
	Head  string    `json:"head"`
	At    time.Time `json:"at"`
}

// ConvHead 는 최근 소유자 지시 한 줄이다.
type ConvHead struct {
	Head string    `json:"head"`
	At   time.Time `json:"at"`
}

// ConvHuman 은 사람 손 판정이다(judge.HumanVerdict 의 글 · judge 의 HumanVia* 글).
type ConvHuman struct {
	Verdict string    `json:"verdict"`
	Via     string    `json:"via"`
	At      time.Time `json:"at"`
}

// ConvEvent 는 대화 표지 사건 한 줄을 읽은 것이다(store 가 그 세션 · 그 대화의 종류마다 끝 몇 행을 읽어 넘긴다). ID 는 원장 사건 번호 -
// 같은 대화 안의 순서다(시계가 아니다).
type ConvEvent struct {
	ID      int64
	Kind    string
	At      time.Time
	Seq     int64
	Shape   string
	Head    string
	Why     string
	Verdict string
	Via     string
}

// ConversationOf 는 한 대화의 표지 사건들(종류마다 늦은 것 먼저 - 질문 표지 · 사람 손은 마지막 하나, 지시는 ConvHeadsMax 개, 미확인은 창 안
// 읽은 것 전부)로 세션 줄의 표지를 짓는다. unlinkedFull 은 미확인을 상한까지 꽉 채워 읽었나다(그러면 More). 순수 함수다. 그릴 것이 없으면
// nil 이다.
//
// ★ 질문 표지는 마지막 질문 표지 사건이 지움(cleared)이 아니고, 그 질문 **뒤에** 친 최근 소유자 지시가 없을 때만 그린다 - 다음 사람 출처
// 프롬프트가 오면 내용과 무관하게 저절로 지운다(지움 표지가 늦거나 빠져도). 하네스 출처 프롬프트(기상 턴)는 지시를 남기지 않으므로 안 지운다.
// 「뒤」는 그 대화의 접수 순번(Seq - 같은 기기 시계의 나노초)으로 잰다(askAnswered): 표지는 정산 자식이 늦게 올리므로 사건 번호는 올린 차례일 뿐
// 질문 · 지시의 차례가 아니다(질문 → 사람 답 → 표지 올림이면 표지의 사건 번호가 지시보다 크다). 순번을 모르는 옛 표지(Seq 0)만 사건 번호로 잰다.
func ConversationOf(evs []ConvEvent, unlinkedFull bool) *ProgressConversation {
	var out ProgressConversation
	var mark *ConvEvent
	var lastHead, headSeq int64
	seen := map[int64]bool{}
	for i := range evs {
		e := evs[i]
		switch e.Kind {
		case ConvKindAskMark:
			if mark == nil || e.ID > mark.ID {
				mark = &evs[i]
			}
		case ConvKindHead:
			lastHead, headSeq = max(lastHead, e.ID), max(headSeq, e.Seq)
			if len(out.Heads) < ConvHeadsMax && e.Head != "" {
				out.Heads = append(out.Heads, ConvHead{Head: e.Head, At: e.At})
			}
		case ConvKindUnlinked:
			if out.Unlinked == nil {
				out.Unlinked = &ConvUnlinked{Head: e.Head, At: e.At}
			}
			if !seen[e.Seq] || e.Seq == 0 {
				seen[e.Seq] = true
				out.Unlinked.Count++
			}
		case ConvKindHuman:
			if out.Human == nil && e.Verdict != "" {
				out.Human = &ConvHuman{Verdict: e.Verdict, Via: e.Via, At: e.At}
			}
		}
	}
	if out.Unlinked != nil {
		out.Unlinked.More = unlinkedFull
	}
	if mark != nil && mark.Shape != AskCleared && !askAnswered(*mark, lastHead, headSeq) {
		out.AskMark = &ConvAskMark{Shape: mark.Shape, Head: mark.Head, At: mark.At}
	}
	if out.AskMark == nil && out.Unlinked == nil && len(out.Heads) == 0 && out.Human == nil {
		return nil
	}
	if out.Heads == nil {
		out.Heads = []ConvHead{}
	}
	return &out
}

// askAnswered 는 질문 표지 mark 뒤에 최근 소유자 지시가 왔나다 - lastHead · headSeq 는 읽은 지시들의 가장 큰 사건 번호 · 접수 순번이다. 표지에
// 순번이 있으면 순번으로(지시의 순번이 더 크면 답이 온 것), 없으면(옛 표지 · Seq 0) 사건 번호로 잰다. 순수 함수다.
func askAnswered(mark ConvEvent, lastHead, headSeq int64) bool {
	if mark.Seq > 0 {
		return headSeq > mark.Seq
	}
	return lastHead > mark.ID
}
