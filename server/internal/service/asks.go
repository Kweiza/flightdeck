package service

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/kweiza/flightdeck/internal/board"
	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/store"
)

// 이 대화 몫 물음 - GET /api/v1/notices?…&session=S&session_cc=C 의 asks 칸. 채팅 답 정산이 「사람이 지금 답할 수 있는 카드」와 「이 대화가
// 고른 뒤 바꿀 수 있는 카드」를 스냅숏 하나로 받는 자리다.
//
// ★ 읽기다. 세션 · 항목 · 이벤트를 쓰지 않는다(읽기 스냅숏 하나 - ReadSnapTx).
// ★ 몫은 새 판정이 아니다: 카드마다 「그 대화가 지금 pick 하면」의 물은 차례 관문(store.AskerGatesIn - 쓰기 관문과 같은 함수 · 같은 재료)을
//   내고 judge.AskPlaceOf 가 수신함 몫(judge.InboxShare 의 mine)과 사람 상태로 가른다. 대기열 인수 후보는 pick 대기열 판정(queueJudge)
//   그대로다. 최근 고름은 카드의 마지막 물은 차례(store.LastTurnGatesIn - 닫힌 카드도)에 같은 관문 · 같은 몫을 묻는다. 수신함 가르기
//   (splitInbox) · 추천의 asker-only(askerPreview)와 같은 함수들이다(DESIGN 「처리 자격 관문」).
// ★ 경계는 원장 전체다(store.AskCardsIn · store.RecentChoiceCardsIn) - 한 대화가 여러 프로젝트에 카드를 만든다. 그래서 항목마다 프로젝트를
//   싣는다. 계정 전체와 같은 뜻이다: 증명이 선 부름은 기기 토큰이고, 지금 열람 판정(CanView)은 계정 주체에게 모든 프로젝트를 보인다.
//   프로젝트마다 열람을 가르게 되면 이 두 읽기에 그 범위를 건다.
// ★ 하위 기한(asksBudget)이 있다 - 넘으면 asks 만 모름(asks_unknown)이고 notices 의 다른 칸은 그대로 나간다.

// asks 의 대화 증명 표지(NoticeAsks.ForCC)다.
const (
	AsksForCCOK      = "ok"
	AsksForCCRefused = "refused"
	AsksForCCUnknown = "unknown" // 못 읽었다(읽기 실패 · 하위 기한) - 증명이 섰는지도 말하지 않는다
)

// asksBudget 은 asks 한 번의 하위 기한이다. notices 는 훅(UserPromptSubmit - 4초 예산)이 매 프롬프트에 부르는 꼬리라, 몫 계산이 길어지면
// 그 칸만 버린다(Service.asksBudget 이 0 이면 이 값).
const asksBudget = time.Second

// NoticeAsks 는 notices 의 asks 칸이다.
//   - ForCC: 대화 증명(for_cc)이 섰나(ok · refused · unknown). refused 면 목록은 늘 비고 Refused 가 까닭이다(judge.AsksRefusal).
//   - Open: 이 대화가 물은 열린 차례, 아직 답 없음. 카드 생성 내림차순.
//   - QueueTakeable: 받을 세션 없음 · 조용함으로 열린 차례 가운데 이 대화가 대기열에서 집을 수 있는 것(pick 대기열 판정이 선 것). 카드
//     생성 내림차순. 남이 선점 중인 카드도 실린다 - 실제 인수는 쓰기 Tx 의 판정(선점 · 대기열)이 다시 잰다.
//   - RecentChosen: 이 대화가 물은 차례(카드가 닫혔거나 그 차례가 끝났어도 그 마지막 차례)의 마지막 동작이 최근(judge.AskChosenWindow)
//     고르기인 것 - 정정 대상이다. 마지막 고르기 기록 내림차순.
//   - OpenTruncated · QueueTruncated · RecentTruncated: 그 목록이 상한(judge.AsksCap)에 닿았거나 그 목록의 후보 읽기가 상한
//     (judge.AskCandidateReadMax)에 닿았다 - 안 보인 것이 없다는 뜻이 아니다. 목록마다 따로라, 한 목록이 넘쳐도 다른 목록은 「다 보였다」를
//     말할 수 있다. 상한이 찬 목록은 남은 후보를 판정하기 전에 잘림으로 센다(안전 쪽 - 판정했으면 안 실렸을 후보도 잘림을 세운다).
//   - Unknown: 몫을 못 읽었다(서버 로그에 사유 · 하위 기한) - ForCC 가 unknown 이고 목록은 비어도 「없음」이 아니다.
type NoticeAsks struct {
	ForCC           string      `json:"for_cc"`
	Refused         string      `json:"refused,omitempty"`
	Open            []AskCard   `json:"open"`
	QueueTakeable   []AskCard   `json:"queue_takeable"`
	RecentChosen    []AskChosen `json:"recent_chosen"`
	OpenTruncated   bool        `json:"open_truncated"`
	QueueTruncated  bool        `json:"queue_takeable_truncated"`
	RecentTruncated bool        `json:"recent_chosen_truncated"`
	Unknown         bool        `json:"asks_unknown"`
	// Deliveries 는 이 대화가 받을 보드 답 가운데 아직 안 닿은 것(전달 줄 pending · emitted - store.OpenDeliveriesIn)이다. 만든 순서다.
	// DeliveriesTruncated 는 그 목록이 상한(judge.AsksCap)에 닿았다는 것이다(다른 목록과 같은 꼴 · 같은 상한 · 목록별 표지).
	Deliveries          []AskDelivery `json:"deliveries"`
	DeliveriesTruncated bool          `json:"deliveries_truncated"`
}

// AskDelivery 는 이 대화가 받을 보드 답 하나다(같은 읽기 스냅숏의 전달 줄 · 카드).
//   - ID: 수령 표지(#d<id>)와 전달 보고(POST /api/v1/deliveries/{id}/emitted · /received)의 열쇠. Choice: 고른 답(여럿이면 묶음 열쇠).
//   - State · EmitCount: 전달 상태(pending · emitted)와 출력 시도 수. ChosenAt: 그 답이 이 대화 몫이 된 때(고름 · 넘겨받음).
//   - Closes: 수령하면 서버가 같은 Tx 에서 그 카드를 닫는다(채팅 · 도구가 연 묻기 카드). 거짓이면 작업 카드라 받은 대화가 pick 해 처리한다.
type AskDelivery struct {
	ID        string    `json:"id"`
	Project   string    `json:"project"`
	Item      string    `json:"item"`
	Title     string    `json:"title"`
	Choice    string    `json:"choice"`
	State     string    `json:"state"`
	EmitCount int64     `json:"emit_count"`
	ChosenAt  time.Time `json:"chosen_at"`
	Closes    bool      `json:"closes"`
}

// AskCard 는 물음 카드 하나다. 모두 같은 읽기 스냅숏의 값이다.
//   - AskedTurn · AskedMark: 카드의 물은 차례(judge.AskedOpen) - 처음 진입 id(Origin: 넘기기 · 프로젝트 이동에도 그 차례면 그대로)와
//     물은 세션을 정한 기록 id(넘기기 · 이동 경계 · 진입 가운데 마지막). finish 의 expect_turn · expect_mark 에 그대로 싣는 값이다
//     (judge.GateWant - 넘겨진 · 다시 물은 차례의 낡은 답을 409 turn_changed · receiver_changed 로 가른다).
//   - Options · OptsHash · Recommend: 본문 선택: 줄의 보기(원문, 적힌 순서), 그 지문(judge.OptsHash), 추천 보기 원문(없으면 빈 글).
//   - AskHash: 물음의 지문(board.AskHash - 제목 · 결정 꼴의 질문 · 배경 · 보기 설명). 정산이 /act 의 ask_hash 로 그대로 돌려보낸다.
//   - View: 사람 동작(/act)의 기대값 표지(board.ViewOf - rev · column · 사람 차례 세대 · 사람 상태). View.Turn 은 AskedTurn 과 다른 값이다:
//     그 카드의 프로젝트에 남은 **마지막** 진입 기록 id(model.HumanTurn.Turn)라 이동하면 새 프로젝트의 이어 남긴 진입으로 바뀐다 - /act 의
//     view 대조값으로만 쓴다.
type AskCard struct {
	Project   string     `json:"project"`
	Item      string     `json:"item"`
	Title     string     `json:"title"`
	AskedTurn int64      `json:"asked_turn"`
	AskedMark int64      `json:"asked_mark"`
	OptsHash  string     `json:"opts_hash"`
	AskHash   string     `json:"ask_hash"`
	Options   []string   `json:"options"`
	Recommend string     `json:"recommend"`
	View      board.View `json:"view"`
	// Candidate 는 이 차례(View.Turn)의 지금 후보 토큰이다(채팅 답 후보 - store.CurrentCandidate, 없으면 빈 글). 확인 줄 「예」의 승격은 이
	// 값이 확인 줄의 토큰과 같을 때만 선다(judge.MatchChatAnswer) - 새 후보가 덮은 옛 확인 줄을 승인하지 않는다.
	Candidate string `json:"candidate,omitempty"`
}

// AskChosen 은 최근 고른 물음 카드다(고른 보기는 View.Chosen). ChosenAt 은 그 고르기 노트의 때, Via 는 고른 출처(model.HumanActVia -
// board · chat, 출처를 적지 않은 옛 기록은 board), ViaCC 는 채팅 출처일 때 그 답을 쓴 대화의 cc 다(같은 대화의 채팅끼리만 「나중 말이
// 이긴다」 - 그 밖은 엇갈림).
type AskChosen struct {
	AskCard
	ChosenAt time.Time `json:"chosen_at"`
	Via      string    `json:"via"`
	ViaCC    string    `json:"via_cc,omitempty"`
}

// askLabels 는 asks 의 열린 물음 후보를 SQL 에서 고르는 사람 상태 꼬리표다(물음, 새 이름과 옛 철자). 몫 판정은 judge.AskPlaceOf 가 다시 한다.
var askLabels = statusSpellings(judge.StatusHuman)

// emptyAsks 는 목록이 빈 asks 칸이다(JSON 에서 null 이 아니라 빈 배열).
func emptyAsks(forCC string) *NoticeAsks {
	return &NoticeAsks{ForCC: forCC, Open: []AskCard{}, QueueTakeable: []AskCard{}, RecentChosen: []AskChosen{}, Deliveries: []AskDelivery{}}
}

// NoticeAsks 는 대화 (session 행, cc) 몫의 물음이다. 쓰지 않는다. 증명이 안 서면 빈 목록 + 거절 표지, 읽기가 실패하거나 하위 기한을
// 넘으면 빈 목록 + Unknown(꼬리의 한 칸이 응답 전체를 실패로 만들지 않는다 - NotifyTailOf 와 같은 꼴, 사유는 경고 로그).
func (s *Service) NoticeAsks(ctx context.Context, session, cc string) *NoticeAsks {
	authMachine := store.AuthMachineOf(principalOf(ctx))
	budget := s.asksBudget
	if budget <= 0 {
		budget = asksBudget
	}
	actx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	now := s.now()
	var out *NoticeAsks
	err := s.st.ReadSnapTx(actx, func(t *store.Tx) error {
		var err error
		out, err = s.noticeAsksIn(actx, t, authMachine, session, cc, now)
		return err
	})
	if err == nil {
		err = actx.Err() // 마지막 질의 뒤에도 기한을 본다 - 기한을 넘긴 몫을 「다 읽었다」로 내지 않는다
	}
	if err != nil {
		s.log.WarnContext(ctx, "이 대화 몫 물음을 못 읽었다", "session", clip(session, 64), "error", err.Error())
		out = emptyAsks(AsksForCCUnknown)
		out.Unknown = true
	}
	return out
}

// noticeAsksIn 은 NoticeAsks 의 몸이다(한 읽기 스냅숏 t).
func (s *Service) noticeAsksIn(ctx context.Context, t *store.Tx, authMachine, session, cc string, now time.Time) (*NoticeAsks, error) {
	row, why, err := proveConversation(ctx, t.Reader(), authMachine, session, cc)
	if err != nil {
		return nil, err
	}
	if why != "" {
		out := emptyAsks(AsksForCCRefused)
		out.Refused = string(why)
		return out, nil
	}
	out := emptyAsks(AsksForCCOK)
	a := asksRead{s: s, t: t, out: out, writer: judge.GateWriter{Conv: &row}, authMachine: authMachine, session: session, now: now}
	if err := a.openAndQueue(ctx); err != nil {
		return nil, err
	}
	if err := a.recentChosen(ctx); err != nil {
		return nil, err
	}
	if err := a.deliveries(ctx, row.Machine, cc); err != nil {
		return nil, err
	}
	return out, nil
}

// deliveries 는 deliveries 를 채운다: 대화 (machine, cc) 몫의 열린 전달 줄을 상한 + 1 줄까지 읽어 넘치면 잘림 표지를 세우고, 줄마다 카드의
// 제목 · 묻기 카드 여부를 같은 스냅숏에서 읽는다(전달 줄은 카드 외래 키라 카드가 있다).
func (a *asksRead) deliveries(ctx context.Context, machine, cc string) error {
	rows, err := store.OpenDeliveriesIn(ctx, a.t.Reader(), machine, cc, judge.AsksCap+1)
	if err != nil {
		return err
	}
	if len(rows) > judge.AsksCap {
		a.out.DeliveriesTruncated, rows = true, rows[:judge.AsksCap]
	}
	for _, d := range rows {
		if err := ctx.Err(); err != nil {
			return err
		}
		it, err := a.t.GetItem(d.Project, d.Item)
		if err != nil {
			return err
		}
		a.out.Deliveries = append(a.out.Deliveries, AskDelivery{ID: d.ID, Project: d.Project, Item: d.Item,
			Title: board.ClipRunes(it.Title, store.NotifyTitleRunes), Choice: d.Choice, State: d.State, EmitCount: d.EmitCount,
			ChosenAt: d.CreatedAt, Closes: board.ClosesOnChatAnswer(it.Labels)})
	}
	return nil
}

// proveConversation 은 요청의 대화 증명이다(judge.AsksProof): 토큰의 기계 authMachine(store.AuthMachineOf - 기기 토큰이 아니면 빈 글)이면
// 요청의 세션 행을 r 에서 읽어, 그 행이 그 기계 것이고 그 행의 지금 cc 가 밝힌 cc 와 같을 때만 선다. 선 대화를 쓰는 세 자리 - notices 의
// asks(for_cc), 채팅 답(/act via chat), 보드 답 전달 보고(출력 시도 · 수령) - 가 이 하나를 지난다(같은 판정 · 같은 읽기). 기기 토큰이 아니면
// 세션 행을 읽지 않는다(남의 세션 행이 있는지를 묻지 않는다).
func proveConversation(ctx context.Context, r store.Reader, authMachine, session, cc string) (judge.CardSession, judge.AsksRefusal, error) {
	var row judge.CardSession
	var found bool
	if authMachine != "" {
		var err error
		if row, found, err = store.SessionConversationIn(ctx, r, session); err != nil {
			return judge.CardSession{}, "", err
		}
	}
	return row, judge.AsksProof(authMachine, row, found, cc), nil
}

// PastAsks 는 옛 대화 몫 물음이다 - GET /api/v1/asks?for_cc=<옛 cc>. SessionStart(clear) 의 배너 한 줄(「옛 대화가 물은 카드 n장에 답이
// 왔거나 기다린다」)이 이 하나를 읽는다.
// 배너는 수만 쓰므로 카드 내용(제목 · 보기 · 답)은 싣지 않는다 - 프로젝트마다 카드 수와 잘림뿐이다.
//   - ForCC · Refused: 증명(judge.PastAsksProof)이 섰나(ok · refused)와 거절 까닭. refused 면 목록은 늘 빈다.
//   - Projects: 프로젝트마다 그 대화 몫 카드 수 - 그 대화가 물은 열린 차례(아직 답 없음, notices asks 의 open 과 같은 판정 - 부른 대화만
//     옛 대화다)와 그 대화가 받을 보드 답 가운데 아직 안 닿은 것(asks 의 deliveries 와 같은 읽기)을 (프로젝트, 카드)마다 한 장으로 센다.
//     프로젝트 순으로 늘어놓는다.
//   - Truncated: 두 읽기 가운데 하나라도 상한에 닿았다 - 못 읽은 후보가 있다는 것이지 옛 대화 몫이 그 수보다 많다는 것이 아니다(못 읽은 후보는
//     다른 대화 몫일 수도 있다). 배너는 「확인된 N장 · 일부 미조회」로 둘을 나눠 말한다(cmd/fd 의 pastAsksBanner).
type PastAsks struct {
	ForCC     string           `json:"for_cc"`
	Refused   string           `json:"refused,omitempty"`
	Projects  []PastAskProject `json:"projects"`
	Truncated bool             `json:"truncated"`
}

// PastAskProject 는 옛 대화 몫의 프로젝트 하나와 그 카드 수다.
type PastAskProject struct {
	Project string `json:"project"`
	Cards   int    `json:"cards"`
}

// pastAsksOf 는 옛 대화 몫 asks 읽기 na 의 열린 물음과 안 닿은 보드 답을 프로젝트마다 (프로젝트, 카드) 한 장으로 센 수(프로젝트 순)와,
// 두 읽기 가운데 하나라도 잘렸나다. 순수 함수다.
func pastAsksOf(na *NoticeAsks) ([]PastAskProject, bool) {
	return pastAskProjects(na.Open, na.Deliveries), na.OpenTruncated || na.DeliveriesTruncated
}

// pastAskProjects 는 열린 물음 open 과 안 닿은 보드 답 deliv 를 프로젝트마다 (프로젝트, 카드) 한 장으로 센다(프로젝트 순). 순수 함수다.
func pastAskProjects(open []AskCard, deliv []AskDelivery) []PastAskProject {
	seen, per := map[[2]string]bool{}, map[string]int{}
	add := func(project, item string) {
		if k := [2]string{project, item}; !seen[k] {
			seen[k] = true
			per[project]++
		}
	}
	for _, c := range open {
		add(c.Project, c.Item)
	}
	for _, d := range deliv {
		add(d.Project, d.Item)
	}
	out := make([]PastAskProject, 0, len(per))
	for p, n := range per {
		out = append(out, PastAskProject{Project: p, Cards: n})
	}
	slices.SortFunc(out, func(a, b PastAskProject) int { return strings.Compare(a.Project, b.Project) })
	return out
}

// PastAsks 는 옛 대화 cc 몫의 물음이다. 쓰지 않는다(읽기 스냅숏 하나).
//
// ★ 몫은 새 판정이 아니다: 부른 대화를 (토큰의 기계, 옛 cc)로 둔 같은 관문(store.AskerGatesIn → judge.AskPlaceOf)과 같은 전달 줄 읽기다.
// 옛 대화 자신이 물은 차례는 관문 5층(PassAsker)이라 그 대화의 생존(AliveAt)과 무관하게 이 몫이다 - 대기열로 열렸어도 센다.
// ★ 증명은 기기 토큰 · 그 기계의 대화(judge.PastAsksProof)다. 기기 토큰이 아니면 원장을 읽지 않는다.
// ★ 읽기 실패 · 기한은 오류다(이 경로는 배너 하나만 위한 따로 된 부름이라 칸 하나를 버리고 나머지를 낼 것이 없다).
func (s *Service) PastAsks(ctx context.Context, cc string) (*PastAsks, error) {
	authMachine := store.AuthMachineOf(principalOf(ctx))
	now := s.now()
	out := &PastAsks{Projects: []PastAskProject{}}
	err := s.st.ReadSnapTx(ctx, func(t *store.Tx) error {
		mine := false
		if authMachine != "" && cc != "" {
			var err error
			if mine, err = store.MachineConversationIn(ctx, t.Reader(), authMachine, cc); err != nil {
				return err
			}
		}
		if why := judge.PastAsksProof(authMachine, mine, cc); why != "" {
			out.ForCC, out.Refused = AsksForCCRefused, string(why)
			return nil
		}
		na := emptyAsks(AsksForCCOK)
		a := asksRead{s: s, t: t, out: na, writer: judge.GateWriter{Conv: &judge.CardSession{Machine: authMachine, CC: cc}},
			authMachine: authMachine, now: now, past: true}
		if err := a.openAndQueue(ctx); err != nil {
			return err
		}
		if err := a.deliveries(ctx, authMachine, cc); err != nil {
			return err
		}
		out.Projects, out.Truncated = pastAsksOf(na)
		out.ForCC = AsksForCCOK
		return nil
	})
	if err == nil {
		err = ctx.Err() // 마지막 질의 뒤에도 기한을 본다
	}
	if err != nil {
		return nil, err
	}
	return out, nil
}

// asksRead 는 asks 한 번의 읽기 재료다(같은 스냅숏 t · 같은 부른 대화 · 같은 now).
type asksRead struct {
	s           *Service
	t           *store.Tx
	out         *NoticeAsks
	writer      judge.GateWriter
	authMachine string
	session     string
	now         time.Time
	// past 는 옛 대화 역조회(PastAsks)다 - 대기열 인수 후보를 가르지 않는다(끝난 대화는 대기열에서 집지 않는다).
	past bool
}

// openAndQueue 는 open 과 queue_takeable 을 채운다. 후보는 원장의 열린 물음 카드(사람 상태 human) 최근 AskCandidateReadMax 장이고, 두 목록이
// 이 한 읽기를 나눠 쓴다 - 읽기 상한에 닿으면 두 목록 다 잘림이다. 상한이 찬 목록은 그 뒤 후보를 판정 · 카드 읽기 없이 잘림으로 센다.
func (a *asksRead) openAndQueue(ctx context.Context) error {
	r := a.t.Reader()
	cands, err := store.AskCardsIn(ctx, r, askLabels, judge.AskCandidateReadMax+1)
	if err != nil {
		return err
	}
	if len(cands) > judge.AskCandidateReadMax {
		a.out.OpenTruncated, a.out.QueueTruncated, cands = true, true, cands[:judge.AskCandidateReadMax]
	}
	keys := make([]model.ItemRef, len(cands))
	for i, c := range cands {
		keys[i] = model.ItemRef{Project: c.Project, Item: c.Item}
	}
	gates, err := store.AskerGatesIn(ctx, r, judge.GatePick, keys, a.writer, a.authMachine, a.now)
	if err != nil {
		return err
	}
	queue := a.s.newQueueJudge(a.t, a.session, a.now)
	for i, c := range cands {
		if err := ctx.Err(); err != nil {
			return err
		}
		g := gates[keys[i]]
		switch judge.AskPlaceOf(g.Verdict, c.Labels) {
		case judge.AskOpen:
			if len(a.out.Open) >= judge.AsksCap {
				a.out.OpenTruncated = true
				continue
			}
			card, _, err := askCardOf(a.t, keys[i], g.Open)
			if err != nil {
				return err
			}
			a.out.Open = append(a.out.Open, card)
		case judge.AskQueue:
			if a.past {
				continue
			}
			if len(a.out.QueueTakeable) >= judge.AsksCap {
				a.out.QueueTruncated = true
				continue
			}
			qv, err := queue.of(ctx, c.Project, c.Item)
			if err != nil {
				return err
			}
			if qv.unfit() != "" {
				continue
			}
			card, _, err := askCardOf(a.t, keys[i], g.Open)
			if err != nil {
				return err
			}
			a.out.QueueTakeable = append(a.out.QueueTakeable, card)
		}
	}
	return nil
}

// recentChosen 은 recent_chosen 을 채운다. 후보는 창(judge.AskChosenWindow) 안에 고르기 기록이 남은 카드(열림 · 닫힘 무관 - 채팅으로 확정하며
// 같은 Tx 에 닫히는 카드도 정정 대상이다) 최근 AskCandidateReadMax 장이다. 몫은 카드의 마지막 물은 차례에 묻는 같은 관문(이 대화가 그 차례의
// 물은 대화인가 - InboxShare 의 mine)이고, 그 차례의 마지막 동작이 아직 그 고르기이며 그 노트가 창 안일 때만 싣는다. 창은 SQL 이, 몫은
// 카드 읽기 앞에서 거르고, 상한(judge.AsksCap)은 실릴 카드에만 잰다(잘림 표지가 실릴 카드가 넘쳤다는 뜻이게).
func (a *asksRead) recentChosen(ctx context.Context) error {
	r := a.t.Reader()
	keys, err := store.RecentChoiceCardsIn(ctx, r, a.now.Add(-judge.AskChosenWindow), judge.AskCandidateReadMax+1)
	if err != nil {
		return err
	}
	if len(keys) > judge.AskCandidateReadMax {
		a.out.RecentTruncated, keys = true, keys[:judge.AskCandidateReadMax]
	}
	gates, err := store.LastTurnGatesIn(ctx, r, judge.GatePick, keys, a.writer, a.authMachine, a.now)
	if err != nil {
		return err
	}
	for _, k := range keys {
		if err := ctx.Err(); err != nil {
			return err
		}
		g := gates[k]
		if judge.InboxShare(g.Verdict) != judge.ShareMine {
			continue
		}
		card, turn, err := askCardOf(a.t, k, g.Open)
		if err != nil {
			return err
		}
		var at time.Time
		if turn.Note != nil {
			at = turn.Note.At
		}
		if !judge.ChosenRecent(card.View.Chosen, at, a.now) {
			continue // 그 차례의 마지막 동작이 이제 그 고르기가 아니다(다시 묻기 · 했어) - 실릴 카드가 아니라 잘림도 아니다
		}
		if len(a.out.RecentChosen) >= judge.AsksCap {
			// 상한은 실릴 카드에만 잰다 - 창 밖 · 다시 물은 카드가 상한 뒤에 있다고 잘림을 세우면 다른 카드의 자동 확정을 헛되이 막는다.
			// 비용은 상한을 넘는 첫 카드 하나의 읽기다.
			a.out.RecentTruncated = true
			return nil
		}
		a.out.RecentChosen = append(a.out.RecentChosen, AskChosen{AskCard: card, ChosenAt: at, Via: turn.Via, ViaCC: turn.ViaCC})
	}
	return nil
}

// askCardOf 는 카드 k 의 물음 카드와 그 사람 차례 세대다(같은 Tx 의 항목 · 개정 · 선점 · 세대 - 사람 동작이 기대값을 다시 재는 것과 같은 함수
// board.ViewOf). open 은 관문 미리 보기가 읽은 카드의 물은 차례다. 제목은 알림 목록과 같은 룬 상한(store.NotifyTitleRunes)으로 자른다.
func askCardOf(t *store.Tx, k model.ItemRef, open judge.AskedOpen) (AskCard, model.HumanTurn, error) {
	it, err := t.GetItem(k.Project, k.Item)
	if err != nil {
		return AskCard{}, model.HumanTurn{}, err
	}
	view, turn, err := humanActView(t, it)
	if err != nil {
		return AskCard{}, model.HumanTurn{}, err
	}
	choices := board.ChoicesOf(it.Body)
	// ★ 지금 후보 토큰은 view.Turn(지금 사람 차례 - 카드 이동 · 다시 묻기로 바뀐다)으로 읽는다. 후보를 적은 뒤 카드가 옮겨져 차례가
	//   바뀌면 그 후보는 여기서 안 보이고, 채팅의 「예」 승격도 서지 않는다(확정 0 - 안전 쪽). 사람은 보드에서 다시 답한다.
	cand, err := t.CurrentCandidate(k.Project, k.Item, view.Turn)
	if err != nil {
		return AskCard{}, model.HumanTurn{}, err
	}
	return AskCard{Project: k.Project, Item: k.Item, Title: board.ClipRunes(it.Title, store.NotifyTitleRunes), AskedTurn: open.Turn,
		AskedMark: open.Mark, OptsHash: judge.OptsHash(choices), AskHash: board.AskHash(it.Title, it.Body, choices), Options: choices, Recommend: board.RecommendedChoice(it.Body, choices),
		View: view, Candidate: cand}, turn, nil
}
