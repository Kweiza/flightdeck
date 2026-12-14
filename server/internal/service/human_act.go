package service

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/board"
	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/store"
)

// 사람 동작(칸반 보드의 고르기 · 했어 · 옮기기 · 댓글)을 **한 요청 · 한 트랜잭션**으로 한다(POST /api/v1/items/{id}/act).
//
// ★ 왜 서버로 옮겼나: 보드가 꼬리표(/label)와 노트(/judgments)를 따로 보내면 둘 사이가 열려 있다 - 같은 카드에 두 사람이 동시에
// 고르면 고르기 노트가 둘 남고, 한쪽 요청이 꼬리표 뒤 노트에서 실패하면 차례는 넘어갔는데 자취가 없다. 여기서는 판정(기대값 ·
// 인가 · 차례)과 쓰기(꼬리표 · 노트)가 같은 쓰기 잠금 안이고, 거절은 모두 쓰기 앞이라 원장 변화가 0 이다(점검표 2).
//
// ★ 기대값: 화면은 상세(show 의 view) · 목록(board 의 open_marks)을 **한 스냅숏**으로 읽은 표지를 그대로 돌려보낸다. 서버는 같은
// 함수(board.ViewOf)로 잠금 아래에서 다시 재 맞댄다 - 개정 번호(본문 · 보기), 열(꼬리표 · 선점), 차례 세대, 사람 상태. 세대는
// 사람 차례에 **들어간** 기록이다(store 의 EventItemHumanTurn - 어느 길의 꼬리표 쓰기든 그 Tx 안에 남는다). 마지막 사람 동작 노트로
// 세대를 삼으면 다시 묻기(fd label 로 human → human-done → human)와 반쯤 쓴 옛 길(노트만 쓰고 꼬리표에서 실패)을 못 가른다. 「이
// 차례의 고르기 · 했어가 이미 남았나」는 그 진입 뒤의 사람 동작 기록(EventItemHumanAct - 노트와 같은 Tx)으로 따로 잰다.

// HumanActInput 은 사람 동작 하나다. Expected* 는 화면이 본 표지(board.View)이고, nil 은 「안 보냈다」다(세대 0 · 빈 사람 상태는 보낸 값이다).
type HumanActInput struct {
	Project string
	ItemID  string
	Action  string // board.ActChoose · ActDone · ActMove · ActNote

	ExpectedRev        *int64
	ExpectedColumn     *string
	ExpectedTurn       *int64
	ExpectedHumanState *string

	Choice string // choose · correct · candidate: 본문의 선택 보기 하나
	To     string // move: 옮길 열(board.ColumnWaiting · ColumnHuman · ColumnRunning)
	Text   string // note: 댓글
	// Choices 는 여럿 고름 카드(본문에 board.MultiChoiceLine)의 보기 묶음이다 - Choice 와 둘 중 하나만 싣는다.
	Choices []string

	// 채팅 답의 출처 · 결박 칸(Via 가 chat 일 때 - judgeChatBinding 이 꼴을, authorizeChatAnswer · judgeChoose 가 원장을 잰다).
	//   - Via: board(빈 글도) · chat. Interp: 해석 갈래(exact · batch · confirmed · tool). Quote: 원문 인용(서버가 가린 뒤 자른다 - answerQuote).
	//   - Session · SessionCC: 답을 쓴 대화 - 그 기기 토큰의 세션 행이고 그 행의 지금 cc 여야 한다(judge.AsksProof). Seq: 그 대화 안의 순번.
	//   - ExpectMark: 정산이 본 물은 차례의 세대(notices asks 의 asked_mark). 차례는 화면과 같은 ExpectedTurn(view.turn)이다 - 사람 차례
	//     진입 · 이동마다 바뀌는 값이라 asked_turn(처음 진입 id - 이동해도 그대로)이 가르는 것을 다 가르고, 넘기기는 세대가 가른다.
	//   - OptsHash: 정산이 본 보기 지문(judge.OptsHash). Candidate: 확인 줄의 후보 토큰(있으면 카드의 지금 후보와 같아야 한다).
	//   - AskHash: 정산이 본 물음 지문(board.AskHash - notices asks 의 ask_hash). 생략하면 대조하지 않는다(이 칸을 모르는 옛 훅 - 보기 지문 ·
	//     차례 · 세대 대조는 그대로다).
	//   - TakeQueue: 받을 세션 없음 · 조용한 차례면 이 대화가 같은 Tx 에서 대기열로 맡고 답한다.
	Via, Interp, Quote string
	Session, SessionCC string
	Seq                int64
	ExpectMark         *int64
	OptsHash           string
	AskHash            string
	Candidate          string
	TakeQueue          bool
	// Reporter 는 이 채팅 답을 보낸 실행의 대화다(요청 머리 api.ReporterCCHeader - 비면 모름). SessionCC 와 같을 때만 떠난 뒤 쓰기로 센다
	// (noteReportedWrite - 기기 훑기가 떠난 대화의 밀린 답을 대신 보낸 것은 안 센다).
	Reporter string

	// Idem 은 이 동작의 멱등 몫이다(api 가 미들웨어에서 받은 키 · 지문 - 카드 부모와 같은 업무 트랜잭션 멱등). 키가 비면(서버 안 호출)
	// 기록을 안 읽고 안 쓴다.
	Idem TxIdem
}

// HumanActLabels 는 꼬리표의 앞뒤와 실제로 바뀐 몫이다(LabelResult 와 같은 꼴 - 바뀌지 않았으면 Added · Removed 가 빈다).
type HumanActLabels struct {
	Before  []string `json:"before"`
	After   []string `json:"after"`
	Added   []string `json:"added"`
	Removed []string `json:"removed"`
}

// HumanActResult 는 사람 동작의 결과다. 모두 같은 쓰기 Tx 안에서 쓴 뒤 다시 읽은 값이다.
type HumanActResult struct {
	Action string `json:"action"`
	// Unchanged 는 바뀐 것이 없어 아무것도 안 썼다는 것이다(이미 그 열에 있는 카드를 옮김).
	Unchanged bool            `json:"unchanged"`
	Item      model.Item      `json:"item"`
	Judgment  *model.Judgment `json:"judgment"` // 남긴 노트(쓰지 않았으면 null)
	Labels    HumanActLabels  `json:"labels"`
	Assignee  string          `json:"assignee"`
	// Notification 은 이 동작이 같은 트랜잭션에 쓴 알림이다(받는 계정이 없으면 null). 재생은 첫 응답 그대로다.
	Notification *store.NotifyRecord `json:"notification"`
	View         board.View          `json:"view"` // 쓴 뒤의 표지 - 화면이 다음 동작의 기대값으로 쓴다
	// Outcome 은 고르기 · 정정 · 후보의 결과다(Outcome* - 다른 동작은 빈 글). CloseSkipped 는 답과 같은 Tx 에서 닫을 카드(채팅이 연 물음)를
	// 닫지 못한 까닭이다(남이 쥔 카드 - 답은 그대로 적는다).
	Outcome      string `json:"outcome,omitempty"`
	CloseSkipped string `json:"close_skipped,omitempty"`
	// ChosenVia 는 same · outran · conflict 일 때 이미 확정된 답(View.Chosen)의 출처다(board · chat) - 화면이 「이미 'A'(채팅)로 확정됨」을
	// 그린다. 다른 결과면 빈 글이다.
	ChosenVia string `json:"chosen_via,omitempty"`
}

// 고르기 · 정정 · 후보의 결과(HumanActResult.Outcome)다.
const (
	OutcomeChosen    = "chosen"    // 이 차례의 답을 적었다
	OutcomeSame      = "same"      // 이 차례에 이미 같은 답이 있다 - 쓰기 0(채팅의 늦은 재확인은 순번 기록만)
	OutcomeConflict  = "conflict"  // 이 차례에 이미 다른 답이 있다(보드 · 다른 대화) - 먼저 값을 두고 엇갈림 기록만 더했다
	OutcomeCorrected = "corrected" // 새 차례 진입 + 그 차례의 고르기로 답을 바꿨다(정정 · 같은 대화의 나중 말)
	OutcomeOutran    = "outran"    // 같은 대화의 더 늦은 답이 이미 적혀 있다 - 이 답은 그보다 앞의 말이라 쓰기 0
	OutcomeCandidate = "candidate" // 후보를 카드의 지금 후보로 적었다
)

// HumanActBadRequestError 는 요청 자체가 틀린 사람 동작이다(400). 원장을 읽기 전에(보기는 본문을 읽은 뒤) 난다.
type HumanActBadRequestError struct{ Code, Reason, Guidance string }

func (e *HumanActBadRequestError) Error() string { return "사람 동작 거절: " + e.Reason }

// HumanActConflictError 는 지금 원장이 그 동작을 받을 수 없다는 409 다. Current 는 지금 표지다 - 인가를 지난 뒤에만 싣는다(남의 카드
// 상태를 403 앞에서 알려 주지 않는다). 화면은 이것으로 상세를 다시 그린 뒤 사람에게 다시 묻는다.
type HumanActConflictError struct {
	Code, Reason, Guidance string
	Current                *board.View
	// Bare 면 거절 글에 「사람 동작 거절:」 머리를 안 붙인다 - 부모 쓰기의 본 것 어긋남(parent_mismatch · rev_mismatch)은 사람 동작이
	// 아니고, 화면 · CLI 가 그 글을 「부모를 못 바꿨다: …」 같은 제 머리 뒤에 싣는다.
	Bare bool
}

func (e *HumanActConflictError) Error() string {
	if e.Bare {
		return e.Reason
	}
	return "사람 동작 거절: " + e.Reason
}

// 사람 동작의 거절 코드다. 지금 표지(current)를 싣는 409(HumanActCurrentCodes)는 멱등 기록에 남기지 않는다(api 의 KeepIdemResponse).
const (
	CodeExpectedMissing   = "expected_missing"
	CodeBadAction         = "bad_action"
	CodeBadColumn         = "bad_column"
	CodeEmptyNote         = "empty"
	CodeBadChoice         = "bad_choice"
	CodeDoneByCoordinator = "done_by_coordinator"
	CodeItemClosed        = "item_closed"
	CodeRevMismatch       = "rev_mismatch"
	CodeColumnMismatch    = "column_mismatch"
	CodeTurnChanged       = "turn_changed"
	CodeAlreadyChosen     = "already_chosen"
	CodeNotHumanTurn      = "not_human_turn"
	CodeHumanStateChanged = "human_state_mismatch"
	CodeMarkChanged       = "mark_changed"    // 정산이 본 물은 차례 세대가 지금과 다르다(넘김 · 이동 · 다시 묻기)
	CodeOptsChanged       = "opts_changed"    // 정산이 본 보기 지문이 지금 본문과 다르다
	CodeAskChanged        = "ask_changed"     // 정산이 본 물음 지문(제목 · 질문 · 보기 설명)이 지금과 다르다
	CodeCandidateStale    = "candidate_stale" // 요청의 후보 토큰이 카드의 지금 후보가 아니다(덮어쓴 · 없는 후보)
	CodeBadVia            = "bad_via"
	CodeBadQuote          = "bad_quote" // 인용 원문이 받는 상한(answerQuoteMaxBytes)을 넘는다
	CodeBindingMissing    = "binding_missing"
	CodeBadCandidate      = "bad_candidate"
)

// answerQuoteMaxBytes 는 받는 인용 원문의 바이트 상한이다(넘으면 400 - 가리기 전 원문이 끝없이 크지 않게).
const answerQuoteMaxBytes = 8 << 10

// 채팅 답의 해석 갈래(HumanActInput.Interp)다.
var answerInterps = []string{"exact", "batch", "confirmed", "tool"}

// HumanActCurrentCodes 는 지금 표지(current)를 싣는 409 의 코드다 - 낡은 표지 넷 · 이미 끝난 차례 · 사람 차례 아님 · 닫힘. 멱등 기록에
// 남기지 않는다(api 의 KeepIdemResponse): 남기면 (1) 다시 묻기처럼 그 요청 밖의 동작으로 선 같은 요청이 옛 거절을 재생하고, (2) 재생은
// 2xx 가 아니면 카드 인가를 다시 재지 않으므로 그 사이 강등된 주체가 같은 키로 옛 current(고른 보기 · 세대)를 받는다. current 를 싣는
// 거절은 모두 humanActConflict 하나로 만들고, 그 함수가 이 목록 밖의 코드를 거절한다(시험이 잰다).
var HumanActCurrentCodes = []string{CodeRevMismatch, CodeColumnMismatch, CodeTurnChanged, CodeHumanStateChanged, CodeAlreadyChosen,
	CodeNotHumanTurn, CodeItemClosed, CodeMarkChanged, CodeOptsChanged, CodeAskChanged, CodeCandidateStale}

const staleGuidance = "화면이 본 뒤에 카드가 바뀌었다 - 상세를 다시 읽고 다시 골라라."

// normalized 는 요청 칸의 앞뒤 공백을 걷은 것이다. 순수 함수다. 처음 처리(HumanAct)와 멱등 재생의 재인가(AuthorizeHumanAct)가 같은
// 함수로 같은 동작 이름을 읽는다 - 한쪽만 다듬으면 「 choose 」로 성공한 요청이 같은 키 재시도에서 모르는 동작(403)이 된다.
func (in HumanActInput) normalized() HumanActInput {
	in.Project, in.ItemID, in.Action = strings.TrimSpace(in.Project), strings.TrimSpace(in.ItemID), strings.TrimSpace(in.Action)
	in.Choice, in.To = strings.TrimSpace(in.Choice), strings.TrimSpace(in.To)
	if len(in.Choices) > 0 {
		cs := make([]string, len(in.Choices))
		for i, c := range in.Choices {
			cs[i] = strings.TrimSpace(c)
		}
		in.Choices = cs
	}
	in.Via, in.Interp = strings.TrimSpace(in.Via), strings.TrimSpace(in.Interp)
	in.Session, in.SessionCC = strings.TrimSpace(in.Session), strings.TrimSpace(in.SessionCC)
	in.OptsHash, in.Candidate, in.AskHash = strings.TrimSpace(in.OptsHash), strings.TrimSpace(in.Candidate), strings.TrimSpace(in.AskHash)
	return in
}

// chat 은 채팅 답(Via chat)인가다.
func (in HumanActInput) chat() bool { return in.Via == model.HumanActViaChat }

// picked 는 고른 보기 묶음이다(Choices, 없으면 Choice 하나).
func (in HumanActInput) picked() []string {
	if len(in.Choices) > 0 {
		return in.Choices
	}
	return []string{in.Choice}
}

// answers 는 차례의 답을 다루는 동작(고르기 · 정정 · 후보)인가다.
func answers(action string) bool {
	return action == board.ActChoose || action == board.ActCorrect || action == board.ActCandidate
}

// checkHumanActInput 은 원장을 읽기 전에 잴 수 있는 요청 꼴이다. 순수 함수다.
func checkHumanActInput(in HumanActInput) error {
	if err := checkChatBinding(in); err != nil {
		return err
	}
	switch in.Action {
	case board.ActChoose, board.ActDone, board.ActCorrect, board.ActCandidate:
		if in.ExpectedRev == nil || in.ExpectedColumn == nil || in.ExpectedTurn == nil || in.ExpectedHumanState == nil {
			return &HumanActBadRequestError{Code: CodeExpectedMissing,
				Reason:   "고르기 · 했어 · 정정 · 후보는 화면이 본 표지(expected_rev · expected_column · expected_turn · expected_human_state)를 함께 보낸다",
				Guidance: "상세(GET /api/v1/items/{id})의 view 를 그대로 실어라 - 화면이 옛 판이면 새로 고친 뒤 다시 하라."}
		}
		if answers(in.Action) {
			return checkPicked(in)
		}
	case board.ActMove:
		if in.ExpectedRev == nil || in.ExpectedColumn == nil {
			return &HumanActBadRequestError{Code: CodeExpectedMissing,
				Reason:   "옮기기는 화면이 본 표지(expected_rev · expected_column)를 함께 보낸다",
				Guidance: "목록(board 의 open_marks)이나 상세의 view 를 그대로 실어라 - 화면이 옛 판이면 새로 고친 뒤 다시 하라."}
		}
		if in.To == board.ColumnDone {
			return &HumanActConflictError{Code: CodeDoneByCoordinator,
				Reason:   "끝남으로는 옮기지 않는다 - 닫기는 조정자가 커밋과 함께 한다",
				Guidance: "끝났다고 알리려면 「했어」나 댓글을 남겨라."}
		}
		if board.MoveLabels(in.To) == nil {
			return &HumanActBadRequestError{Code: CodeBadColumn, Reason: fmt.Sprintf("모르는 열 %q 다", clip(in.To, 32)),
				Guidance: "to 는 waiting · owner · running 중 하나다."}
		}
	case board.ActNote:
		if strings.TrimSpace(in.Text) == "" {
			return &HumanActBadRequestError{Code: CodeEmptyNote, Reason: "댓글이 비었다", Guidance: "text 에 남길 글을 실어라."}
		}
	default:
		return &HumanActBadRequestError{Code: CodeBadAction, Reason: fmt.Sprintf("모르는 동작 %q 다", clip(in.Action, 32)),
			Guidance: "action 은 choose · done · move · note · correct · candidate 중 하나다."}
	}
	return nil
}

// checkPicked 는 고른 보기 칸의 꼴이다(본문 대조는 원장을 읽은 뒤 - pickedKey). 순수 함수다. choice 와 choices 는 둘 중 하나만, choices 는
// 빈 보기 · 겹친 보기가 없어야 한다.
func checkPicked(in HumanActInput) error {
	bad := func(reason string) error {
		return &HumanActBadRequestError{Code: CodeBadChoice, Reason: reason,
			Guidance: "본문의 `선택:` 줄 보기 하나를 choice 에, 여럿 고름 카드면 보기들을 choices 에 실어라."}
	}
	switch {
	case in.Choice != "" && len(in.Choices) > 0:
		return bad("choice 와 choices 를 함께 실었다")
	case in.Choice == "" && len(in.Choices) == 0:
		return bad("고를 보기가 비었다")
	}
	for i, c := range in.Choices {
		if c == "" || slices.Contains(in.Choices[:i], c) {
			return bad("choices 에 빈 보기나 겹친 보기가 있다")
		}
	}
	return nil
}

// checkChatBinding 은 출처 · 결박 칸의 꼴이다. 순수 함수다. 채팅 답은 고르기 · 정정 · 후보만이고 결박 칸(세션 · 대화 · 순번 · 세대 · 보기
// 지문)이 다 있어야 한다 - 결박 없는 채팅 쓰기는 어느 대화가 어느 물음에 한 답인지 원장이 다시 잴 수 없다. 후보는 채팅 답만이고 토큰이
// 있어야 한다. 보드(빈 출처)에는 채팅 칸을 싣지 않는다.
func checkChatBinding(in HumanActInput) error {
	bad := func(code, reason, guidance string) error {
		return &HumanActBadRequestError{Code: code, Reason: reason, Guidance: guidance}
	}
	switch in.Via {
	case "", model.HumanActViaBoard, model.HumanActViaChat:
	default:
		return bad(CodeBadVia, fmt.Sprintf("모르는 출처 %q 다", clip(in.Via, 32)), "via 는 board · chat 중 하나다(비우면 board).")
	}
	if in.Candidate != "" && !judge.CandidateTokenOK(in.Candidate) {
		return bad(CodeBadCandidate, "후보 토큰 꼴이 아니다", "candidate 는 확인 줄의 토큰(c 뒤 16진 8자)을 그대로 싣는다.")
	}
	if !in.chat() {
		if in.Interp != "" || in.Quote != "" || in.Session != "" || in.SessionCC != "" || in.Seq != 0 || in.ExpectMark != nil ||
			in.OptsHash != "" || in.AskHash != "" || in.TakeQueue || in.Action == board.ActCandidate {
			return bad(CodeBadVia, "채팅 답 칸(interp · quote · session · session_cc · seq · expect_mark · opts_hash · ask_hash · take_queue)과 후보는 via chat 에만 싣는다",
				"채팅 답이면 via 를 chat 으로 실어라.")
		}
		return nil
	}
	if !answers(in.Action) {
		return bad(CodeBadVia, "채팅 답은 고르기 · 정정 · 후보만이다", "했어 · 옮기기 · 댓글은 보드 동작이다.")
	}
	if in.Interp != "" && !slices.Contains(answerInterps, in.Interp) {
		return bad(CodeBadVia, fmt.Sprintf("모르는 해석 갈래 %q 다", clip(in.Interp, 32)), "interp 는 exact · batch · confirmed · tool 중 하나다.")
	}
	if len(in.Quote) > answerQuoteMaxBytes {
		return bad(CodeBadQuote, fmt.Sprintf("인용이 너무 길다(%d 바이트 넘음)", answerQuoteMaxBytes),
			"quote 는 원문 앞부분만 싣는다(서버가 가린 뒤 60자로 자른다).")
	}
	if in.Session == "" || in.SessionCC == "" || in.Seq <= 0 || in.ExpectMark == nil || *in.ExpectMark <= 0 || in.OptsHash == "" {
		return bad(CodeBindingMissing, "채팅 답은 결박 칸(session · session_cc · seq · expect_mark · opts_hash)을 다 싣는다",
			"notices 의 asks 가 준 asked_mark · opts_hash 와 답을 쓴 대화의 session · session_cc · 접수 순번을 실어라.")
	}
	if in.Action == board.ActCandidate && in.Candidate == "" {
		return bad(CodeBadCandidate, "후보는 토큰을 싣는다", "candidate 에 확인 줄의 토큰을 실어라.")
	}
	if in.Action == board.ActCandidate && in.TakeQueue {
		// 후보는 답이 아니라 넘기기를 쓰지 않는다 - 대기열을 맡는 것은 확정(choose · correct)과 같은 Tx 에서만이다.
		return bad(CodeBadCandidate, "후보는 대기열을 맡지 않는다(take_queue)", "대기열 카드의 답은 확정할 때 take_queue 를 실어라.")
	}
	return nil
}

// answerQuote 는 원장에 남길 채팅 답 인용이다: 인용 조각(judge.QuoteSnippet - auth.RedactSecrets 로 전부 **가린 뒤** 제어 문자 · 공백을 한 줄로
// 접고 judge.QuoteRunes 로 자른다 - 자른 뒤 가리면 경계에 걸친 비밀의 앞부분이 남는다). 순수 함수다. 클라이언트가 가려 보내도 서버가 다시
// 태운다. 질문 표지 · 세션 카드 머리와 같은 함수라 가림을 넓힐 자리는 judge · auth 하나다.
func answerQuote(s string) string {
	return judge.QuoteSnippet(s, judge.Span{}, judge.QuoteRunes)
}

// humanActConflict 는 지금 표지 now 를 싣는 409 다. current 를 싣는 거절은 모두 이 함수로 만든다 - 코드가 HumanActCurrentCodes 밖이면
// 패닉한다(그 목록이 멱등 저장 제외의 근거라, 목록에 없는 코드로 current 를 실으면 재생이 재인가 없이 상태를 낸다).
func humanActConflict(code, reason, guidance string, now board.View) *HumanActConflictError {
	if !slices.Contains(HumanActCurrentCodes, code) {
		panic(fmt.Sprintf("current 를 싣는 409 의 코드 %q 가 HumanActCurrentCodes 에 없다", code))
	}
	return &HumanActConflictError{Code: code, Reason: reason, Guidance: guidance, Current: &now}
}

// judgeHumanAct 는 잠금 아래에서 다시 읽은 지금 표지 now 와 화면이 본 표지(in.Expected*)를 맞댄다. 순수 함수다. 대조 순서는 개정
// 번호(본문 · 보기) → 열(꼬리표 · 선점) → 차례 세대(사람 차례에 다시 들어감) → 이 세대에 이미 남은 고르기 · 했어(acted) → 사람
// 상태(본 값과 지금 값) → 사람 차례(todo)다. acted 는 이 세대의 가장 늦은 사람 동작 이름이다(model.HumanTurn.Acted) - 고르기면
// already_chosen(이긴 보기는 current.chosen), 했어면 turn_changed 다. 댓글은 표지를 맞대지 않으므로 부르지 않는다(HumanAct).
func judgeHumanAct(in HumanActInput, now board.View, acted string) error {
	conflict := func(code, reason string) error { return humanActConflict(code, reason, staleGuidance, now) }
	if *in.ExpectedRev != now.Rev {
		return conflict(CodeRevMismatch, fmt.Sprintf("카드 본문이 고쳐졌다(본 개정 %d, 지금 %d)", *in.ExpectedRev, now.Rev))
	}
	if *in.ExpectedColumn != now.Column {
		return conflict(CodeColumnMismatch, fmt.Sprintf("카드의 열이 바뀌었다(본 열 %s, 지금 %s)", clip(*in.ExpectedColumn, 32), now.Column))
	}
	if in.Action == board.ActMove {
		return nil
	}
	if *in.ExpectedTurn != now.Turn {
		return conflict(CodeTurnChanged, "그사이 이 카드가 사람 차례에 다시 들어갔다(다시 묻기 · 옮기기)")
	}
	switch acted {
	case "":
	case board.ActChoose:
		return conflict(CodeAlreadyChosen, "이 차례에 이미 고른 보기가 있다")
	default:
		return conflict(CodeTurnChanged, "이 차례는 이미 「했어」로 끝났다")
	}
	if *in.ExpectedHumanState != now.HumanState {
		return conflict(CodeHumanStateChanged, fmt.Sprintf("카드의 사람 상태가 바뀌었다(본 상태 %q, 지금 %q)",
			clip(*in.ExpectedHumanState, 16), now.HumanState))
	}
	if now.HumanState != board.HumanTodo {
		return conflict(CodeNotHumanTurn, "사람 차례(status:human) 카드가 아니다")
	}
	return nil
}

// answerNow 는 차례의 답을 다루는 동작(고르기 · 정정 · 후보)이 잠금 아래에서 다시 읽은 재료다. 모두 같은 Tx 의 값이다.
//   - View · Turn: 지금 표지와 그 세대(humanActView). Closed: 카드가 닫혔나.
//   - Mark: 카드의 마지막 물은 차례의 세대(store 의 LastAskedTurn - 닫힌 카드도). OptsHash: 지금 본문 보기의 지문. AskHash: 지금 물음의
//     지문을 요청이 본 지문의 판으로 지은 것(board.AskHashAs - notices asks 가 낸 판의 함수, 모르는 판이면 지금 판).
//   - Candidate: 그 차례의 지금 후보 토큰(요청이 토큰을 실었을 때만 읽는다 - 아니면 빈 글).
//   - Writer: 채팅 답을 쓴 대화(증명이 선 세션 행의 기계와 요청의 cc - 보드면 빈 값). Now: 잠금을 얻은 뒤의 지금(정정 창 대조).
//   - Reaffirmed: 이 차례에 Writer 가 같은 값을 다시 말한 재확인 기록의 가장 큰 순번(store 의 LastReaffirmSeq - 채팅 답이 고른 차례에 닿았을
//     때만 읽는다, 없으면 0).
type answerNow struct {
	View       board.View
	Turn       model.HumanTurn
	Closed     bool
	Mark       int64
	OptsHash   string
	AskHash    string
	Candidate  string
	Writer     judge.CardSession
	Reaffirmed int64
	Now        time.Time
}

// writerKnown 은 채팅 답을 쓴 대화(기계, cc)를 아는가다.
func (n answerNow) writerKnown() bool { return n.Writer.Machine != "" && n.Writer.CC != "" }

// chosenByWriter 는 이 차례의 고르기가 Writer 대화의 채팅 답인가다.
func (n answerNow) chosenByWriter() bool {
	return n.writerKnown() && n.Turn.Via == model.HumanActViaChat && n.Turn.ViaMachine == n.Writer.Machine && n.Turn.ViaCC == n.Writer.CC
}

// writerSeq 는 이 차례에서 Writer 대화가 남긴 마지막 답의 순번이다: 그 대화가 고른 답의 순번과 재확인 순번 가운데 큰 것(없으면 0).
func (n answerNow) writerSeq() int64 {
	seq := n.Reaffirmed
	if n.chosenByWriter() && n.Turn.ViaSeq > seq {
		seq = n.Turn.ViaSeq
	}
	return seq
}

// chosenAt 은 이 차례의 고르기 노트의 때다(노트가 없으면 0 - judge.ChosenRecent 가 창 밖으로 본다).
func (n answerNow) chosenAt() time.Time {
	if n.Turn.Note == nil {
		return time.Time{}
	}
	return n.Turn.Note.At
}

// answerVerdict 는 judgeAnswer 의 결과 갈래다(쓰기는 부르는 쪽이 한다).
type answerVerdict string

const (
	verdictChoose    answerVerdict = OutcomeChosen    // 아직 답 없는 열린 차례 - 지금 길(꼬리표 · 노트 · 동작 기록)
	verdictSame      answerVerdict = OutcomeSame      // 같은 답이 이미 있다 - 쓰기 0
	verdictConflict  answerVerdict = OutcomeConflict  // 다른 답이 이미 있다 - 엇갈림 기록만
	verdictCorrect   answerVerdict = OutcomeCorrected // 새 차례 + 그 차례의 고르기
	verdictOutran    answerVerdict = OutcomeOutran    // 같은 대화의 더 늦은 답이 이미 있다 - 쓰기 0
	verdictCandidate answerVerdict = OutcomeCandidate // 후보 기록만
)

// judgeAnswer 는 고르기 · 정정 · 후보 요청 in(고른 답의 열쇠 key - board.ChoiceKey)을 잠금 아래의 재료 now 와 맞대 갈래를 낸다. 순수 함수다.
// 판정 순서(앞에서 처음 맞는 것):
//
//  1. 낡은 요청: 화면 · 정산이 본 차례(expected_turn) · 세대(expect_mark) · 보기 지문(opts_hash) · 물음 지문(ask_hash - 실었을 때만) ·
//     후보 토큰이 지금과 다르면 409(쓰기 0).
//  2. 이 차례에 이미 고른 답이 있으면 - 카드가 **닫혔어도** 여기서 가른다(닫힘 검사는 그 뒤다. 채팅 답으로 확정돼 닫힌 카드를 이미 열려
//     있던 보드가 누르면 item_closed 가 아니라 엇갈림이다): 같은 답 → same, 후보 → 후보 기록, 채팅 답인데 고른 때가 정정 창
//     (judge.ChosenRecent - notices 의 recent_chosen 과 같은 함수) 밖 → conflict, 그 대화가 이 차례에 남긴 마지막 답(고른 답 · 같은 값
//     재확인 - writerSeq)보다 엄격히 앞선 순번 → outran(쓰기 0, 정정 꼴이어도 - 나중 말이 이긴다), 정정 → correct, 같은 대화(기계, cc)의
//     채팅끼리면 순번이 엄격히 더 늦은 답 → correct, 그 밖(같은 순번 · 보드 · 다른 대화가 끼면) → conflict(먼저 값 유지 + 엇갈림 기록).
//     같은 순번의 다른 답은 한 말을 두 번 다르게 읽은 것이라 조용히 버리지 않는다. 같은 답이 채팅이고 그 대화의 마지막 순번보다 늦으면
//     부르는 쪽이 재확인 기록을 남긴다(sameAdvances).
//  3. 이 차례가 「했어」로 끝났으면: 닫혔으면 item_closed, 아니면 turn_changed.
//  4. 고름 없이 닫힌 카드 → item_closed.
//  5. 지금 길의 표지 대조: 개정 · 열 · 사람 상태 · 사람 차례(todo).
//  6. 후보는 후보 기록, 고르기 · 정정은 지금 길(아직 고르지 않은 차례의 정정은 고르기와 같다).
func judgeAnswer(in HumanActInput, key string, now answerNow) (answerVerdict, error) {
	conflict := func(code, reason string) (answerVerdict, error) {
		return "", humanActConflict(code, reason, staleGuidance, now.View)
	}
	switch {
	case *in.ExpectedTurn != now.View.Turn:
		return conflict(CodeTurnChanged, "그사이 이 카드가 사람 차례에 다시 들어갔다(다시 묻기 · 옮기기 · 정정)")
	case in.ExpectMark != nil && *in.ExpectMark != now.Mark:
		return conflict(CodeMarkChanged, fmt.Sprintf("물은 차례의 세대가 바뀌었다(본 세대 %d, 지금 %d - 넘김 · 이동)", *in.ExpectMark, now.Mark))
	case in.OptsHash != "" && in.OptsHash != now.OptsHash:
		return conflict(CodeOptsChanged, "카드의 보기가 바뀌었다(본 지문과 지금 본문의 지문이 다르다)")
	case in.AskHash != "" && in.AskHash != now.AskHash:
		return conflict(CodeAskChanged, "카드의 물음이 바뀌었다(제목 · 질문 · 보기 설명 - 본 지문과 지금 지문이 다르다)")
	case in.Action != board.ActCandidate && in.Candidate != "" && in.Candidate != now.Candidate:
		return conflict(CodeCandidateStale, "확인한 후보가 카드의 지금 후보가 아니다(새 후보가 덮었거나 후보가 없다)")
	}
	switch now.Turn.Acted {
	case "":
	case board.ActChoose:
		sameConv := in.chat() && now.chosenByWriter()
		seen := now.writerSeq()
		switch chosen := board.ChosenOf(now.Turn); {
		case key == chosen:
			return verdictSame, nil
		case in.Action == board.ActCandidate:
			return verdictCandidate, nil
		case in.chat() && !judge.ChosenRecent(chosen, now.chosenAt(), now.Now):
			return verdictConflict, nil // 정정 창 밖의 고름은 채팅이 바꾸지 않는다 - 보드 정정만
		case in.chat() && now.writerKnown() && in.Seq < seen:
			return verdictOutran, nil
		case in.Action == board.ActCorrect:
			return verdictCorrect, nil
		case sameConv && in.Seq > seen:
			return verdictCorrect, nil
		}
		return verdictConflict, nil
	default:
		if now.Closed {
			return conflict(CodeItemClosed, "카드가 닫혔다 - 닫힌 카드의 차례는 안 바꾼다")
		}
		return conflict(CodeTurnChanged, "이 차례는 이미 「했어」로 끝났다")
	}
	if now.Closed {
		return conflict(CodeItemClosed, "고른 답 없이 닫힌 카드다 - 닫힌 카드의 차례는 안 바꾼다")
	}
	switch {
	case *in.ExpectedRev != now.View.Rev:
		return conflict(CodeRevMismatch, fmt.Sprintf("카드 본문이 고쳐졌다(본 개정 %d, 지금 %d)", *in.ExpectedRev, now.View.Rev))
	case *in.ExpectedColumn != now.View.Column:
		return conflict(CodeColumnMismatch, fmt.Sprintf("카드의 열이 바뀌었다(본 열 %s, 지금 %s)", clip(*in.ExpectedColumn, 32), now.View.Column))
	case *in.ExpectedHumanState != now.View.HumanState:
		return conflict(CodeHumanStateChanged, fmt.Sprintf("카드의 사람 상태가 바뀌었다(본 상태 %q, 지금 %q)",
			clip(*in.ExpectedHumanState, 16), now.View.HumanState))
	case now.View.HumanState != board.HumanTodo:
		return conflict(CodeNotHumanTurn, "사람 차례(status:human) 카드가 아니다")
	}
	if in.Action == board.ActCandidate {
		return verdictCandidate, nil
	}
	return verdictChoose, nil
}

// sameAdvances 는 같은 답(same)이 재확인 기록을 남기나다: 채팅 답이고, 쓴 대화를 알고, 그 대화가 이 차례에 남긴 마지막 답보다 순번이
// 늦다. 확정 값 · 동작 기록은 그대로이고 순번만 앞으로 간다 - 같은 순번 재전송 · 앞선 순번은 아무것도 안 쓴다. 순수 함수다.
func sameAdvances(in HumanActInput, verdict answerVerdict, now answerNow) bool {
	return verdict == verdictSame && in.chat() && now.writerKnown() && in.Seq > now.writerSeq()
}

// humanActNote 는 동작이 남길 노트의 제목 · 본문이다(board 꾸러미의 꼴 - 보드 · 서버 · HumanNoteAct 가 같은 꼴을 읽고 쓴다).
func humanActNote(in HumanActInput) (title, body string) {
	switch in.Action {
	case board.ActChoose, board.ActCorrect:
		return board.ChoiceTitle(in.Choice), board.ChoicePrefix + in.Choice
	case board.ActDone:
		return board.NoteTitle(board.DoneText), board.DoneText
	case board.ActMove:
		t := board.MovePrefix + board.ColumnNames[in.To]
		return board.NoteTitle(t), t
	}
	return board.NoteTitle(board.CommentTitle), strings.TrimSpace(in.Text)
}

// humanActNotifyKind 는 사람 동작의 알림 종류다(댓글은 comment).
func humanActNotifyKind(action string) string {
	switch action {
	case board.ActChoose, board.ActCorrect:
		return judge.NotifyChoose
	case board.ActDone:
		return judge.NotifyDone
	case board.ActMove:
		return judge.NotifyMove
	}
	return judge.NotifyComment
}

// humanActView 는 이 Tx 에서 읽은 항목의 지금 표지와 그 세대다(ItemSnapshot 과 같은 축 · 같은 함수). 판단은 이 세대의 동작
// 기록이 가리키는 노트 하나만 읽는다(store 의 humanTurnOf) - 지난 고르기 노트 · 링크 · 다른 판단은 안 읽는다.
func humanActView(t *store.Tx, it model.Item) (board.View, model.HumanTurn, error) {
	rev, err := t.ItemRev(it.Project, it.ID)
	if err != nil {
		return board.View{}, model.HumanTurn{}, err
	}
	claimed, err := t.Claimed(it.Project, it.ID)
	if err != nil {
		return board.View{}, model.HumanTurn{}, err
	}
	turn, err := t.HumanTurn(it.Project, it.ID)
	if err != nil {
		return board.View{}, model.HumanTurn{}, err
	}
	return board.ViewOf(it, claimed, rev, turn), turn, nil
}

// HumanAct 는 사람 동작 하나를 한 쓰기 Tx 에서 한다. 순서(모두 같은 잠금 아래, 거절은 쓰기 앞):
//
//  1. 요청 꼴(checkHumanActInput) - 잠금 밖, 원장을 안 읽는다.
//  2. 지금 주체(RequireActor) · 항목(없으면 404) · 인가(authorizeHumanAct - 지금 주체 · 지금 담당자, 403).
//  3. 같은 키의 기록이면 재생(첫 응답 바이트) · 다른 요청이면 409(replayTxIdem) - 재생도 2 의 지금 관문 뒤다.
//  4. 닫힘(상태 동작 셋만 409 item_closed - 댓글은 닫힌 카드에도 남는다) · 표지 대조(judgeHumanAct) · 보기(본문의 선택 줄).
//  5. 꼬리표(planLabelWrite - 이름 · 배타 · 담당자 기본값, add · label 과 같은 길) · 노트(addNoteTx, 세션 없음 - 고르기 · 했어면
//     사람 동작 기록도 같은 Tx 에 남는다).
//  6. 같은 Tx 에서 다시 읽은 항목 · 표지를 내고, 그 응답 바이트를 같은 Tx 의 멱등 기록으로 남긴다(sealTxIdem).
//
// ★ 멱등 정본은 이 업무 트랜잭션이다(카드 부모 · 고정과 같은 TxIdem). 미들웨어가 커밋 뒤에 남기면 그 틈에 재기동이 끼었을 때 같은 키의
// 재시도가 판단(추가 전용)을 하나 더 남긴다. 거절은 아무것도 안 남긴다(트랜잭션이 되감긴다) - 지금 표지를 싣는 409 도 같은 키에 굳지 않는다.
func (s *Service) HumanAct(ctx context.Context, in HumanActInput) (TxOutcome[HumanActResult], error) {
	in = in.normalized()
	if in.Project == "" || in.ItemID == "" {
		return TxOutcome[HumanActResult]{}, &RefusedError{What: "act", Reason: "프로젝트나 항목 id 가 비었다",
			Guidance: "요청 본문의 project 와 경로의 항목 id 를 채워라."}
	}
	if err := checkHumanActInput(in); err != nil {
		return TxOutcome[HumanActResult]{}, err
	}
	out, err := retakeTxIdem(func(attempt int) (TxOutcome[HumanActResult], error) { return s.humanActOnce(ctx, in, attempt) })
	if err != nil {
		return TxOutcome[HumanActResult]{}, err
	}
	s.log.InfoContext(ctx, "사람 동작", "project", in.Project, "item", clip(in.ItemID, 64), "mode", in.Action,
		"unchanged", out.Result.Unchanged, "replayed", out.Replayed)
	return out, nil
}

// humanActOnce 는 HumanAct 의 쓰기 트랜잭션 한 번이다(판정 순서는 HumanAct 의 주석).
func (s *Service) humanActOnce(ctx context.Context, in HumanActInput, attempt int) (TxOutcome[HumanActResult], error) {
	var out TxOutcome[HumanActResult]
	res := HumanActResult{Action: in.Action}
	err := s.st.Tx(ctx, func(t *store.Tx) error {
		az, err := s.authorizeHumanActTx(ctx, t, in)
		if err != nil {
			return err
		}
		now, cur := az.actor, az.item
		if done, err := replayTxIdem(t, in.Idem, txIdemConflict(), &out); done || err != nil {
			return err
		}
		seal := func() error { return sealTxIdem(s, t, in.Idem, attempt, http.StatusOK, res, &out) }
		if answers(in.Action) {
			if err := s.humanAnswerTx(t, in, az, &res); err != nil {
				return err
			}
			return seal()
		}
		// 댓글은 표지를 맞대지 않는다(닫힌 카드에도 남는다) - 쓰기 전 표지를 안 읽고, 쓴 뒤 한 번만 읽는다.
		var view board.View
		if in.Action != board.ActNote {
			var turn model.HumanTurn
			if view, turn, err = humanActView(t, cur); err != nil {
				return err
			}
			if cur.State == model.ItemDone || cur.State == model.ItemDropped {
				return humanActConflict(CodeItemClosed,
					fmt.Sprintf("항목 %s 는 이미 %s 다 - 닫힌 카드의 차례 · 열은 안 바꾼다", clip(in.ItemID, 64), cur.State),
					"남길 것이 있으면 댓글을 달아라 - 댓글은 닫힌 카드에도 남는다.", view)
			}
			if err := judgeHumanAct(in, view, turn.Acted); err != nil {
				return err
			}
		}

		res.Labels = HumanActLabels{Before: cur.Labels, After: cur.Labels, Added: []string{}, Removed: []string{}}
		var add, rm []string
		switch in.Action {
		case board.ActDone:
			add = []string{judge.StatusHumanDone} // 사람 상태 배타가 status:human(두 철자)을 뺀다(judge.PlanHumanLabels)
		case board.ActMove:
			d := board.MoveLabels(in.To).Delta(cur.Labels)
			if len(d.Add)+len(d.Rm) == 0 {
				res.Unchanged = true
				res.Item, res.Assignee, res.View = cur, cur.Assignee, view
				return seal() // 이미 그 열이다 - 꼬리표도 노트도 안 쓴다(응답은 같은 키의 재시도가 받도록 남긴다)
			}
			add, rm = d.Add, d.Rm
		}
		if err := s.humanActLabels(t, now, cur, add, rm, &res); err != nil {
			return err
		}
		if s.humanActGap != nil {
			if err := s.humanActGap(); err != nil {
				return err
			}
		}
		if err := s.humanActNoteTx(t, now.AccountID, in, store.HumanActMeta{}, false, &res); err != nil {
			return err
		}
		if err := s.humanActReread(t, in, &res); err != nil {
			return err
		}
		return seal()
	})
	if err != nil {
		return TxOutcome[HumanActResult]{}, err
	}
	return out, nil
}

// humanActLabels 는 사람 동작의 꼬리표 쓰기다(planLabelWrite - 이름 · 배타 · 담당자 기본값, add · label 과 같은 길). 쓸 것이 없거나 계획이
// 지금 꼬리표와 같으면 안 쓴다. res.Labels 에 앞뒤와 바뀐 몫을 싣는다.
func (s *Service) humanActLabels(t *store.Tx, p auth.Principal, cur model.Item, add, rm []string, res *HumanActResult) error {
	res.Labels = HumanActLabels{Before: cur.Labels, After: cur.Labels, Added: []string{}, Removed: []string{}}
	if len(add)+len(rm) == 0 {
		return nil
	}
	lw, err := planLabelWrite(t, writer{p: p}, cur.Labels, cur.Assignee, add, rm)
	if err != nil {
		return err
	}
	if slices.Equal(lw.Labels, cur.Labels) && (lw.Assignee == nil || *lw.Assignee == cur.Assignee) && lw.DispatchedBy == nil && len(lw.Note) == 0 {
		return nil // 이미 그 꼬리표다(정정 - 고른 카드는 이미 human-done) - 같은 값을 다시 쓰지 않는다
	}
	if err := t.SetLabels(cur.Project, cur.ID, "", lw); err != nil {
		return err
	}
	res.Labels.After, res.Labels.Added, res.Labels.Removed = lw.Labels, onlyIn(lw.Labels, cur.Labels), onlyIn(cur.Labels, lw.Labels)
	return nil
}

// humanActNoteTx 는 동작의 노트(addNoteTxAs, 세션 없음 - 고르기 · 했어면 사람 동작 기록도 같은 Tx 에 출처 meta 와 남는다)다. silent 면 알림을
// 만들지 않는다(물은 대화 자신의 채팅 답 - 그 대화가 이미 답을 안다).
func (s *Service) humanActNoteTx(t *store.Tx, actor string, in HumanActInput, meta store.HumanActMeta, silent bool, res *HumanActResult) error {
	title, body := humanActNote(in)
	j, rec, err := s.addNoteTxAs(t, actor, in.ItemID, model.Judgment{
		Project: in.Project, SessionID: "", At: s.now(), Kind: model.JudgmentDecision, Title: title, Body: body,
		Links: []model.JudgmentLink{{TargetKind: "item", TargetID: in.ItemID}},
	}, meta, silent)
	if err != nil {
		return err
	}
	res.Judgment, res.Notification = &j, rec
	return nil
}

// humanActReread 는 같은 Tx 에서 쓴 뒤의 항목 · 표지를 다시 읽어 res 에 싣는다.
func (s *Service) humanActReread(t *store.Tx, in HumanActInput, res *HumanActResult) error {
	after, err := t.GetItem(in.Project, in.ItemID)
	if err != nil {
		return err
	}
	if res.View, _, err = humanActView(t, after); err != nil {
		return err
	}
	res.Item, res.Assignee = after, after.Assignee
	return nil
}

// humanAnswerTx 는 차례의 답을 다루는 동작(고르기 · 정정 · 후보)의 판정과 쓰기다(같은 Tx, 거절은 쓰기 앞). 재료를 잠금 아래에서 다시 읽고
// (answerNow) judgeAnswer 의 갈래대로 쓴다:
//   - same · outran: 쓰기 0(같은 답이 그 대화의 더 늦은 순번이면 재확인 기록 하나만 - sameAdvances). conflict: 엇갈림 기록 하나(확정
//     값 · 사람 상태는 그대로). candidate: 후보 기록 하나.
//   - chosen · corrected: 대기열 인수(take_queue - 판정이 정한 넘기기) → 정정이면 새 차례 진입 → 꼬리표(human-done) → 노트 · 동작 기록(출처
//     meta) → 채팅이 연 물음 카드면 같은 Tx 에서 닫기.
func (s *Service) humanAnswerTx(t *store.Tx, in HumanActInput, az humanActAuthz, res *HumanActResult) error {
	cur := az.item
	view, turn, err := humanActView(t, cur)
	if err != nil {
		return err
	}
	options := board.ChoicesOf(cur.Body)
	key := board.ChoiceKey(in.picked(), options)
	an := answerNow{View: view, Turn: turn, Closed: cur.State.Closed(), OptsHash: judge.OptsHash(options),
		AskHash: board.AskHashAs(in.AskHash, cur.Title, cur.Body, options), Writer: az.chat.writer, Now: s.now()}
	if in.ExpectMark != nil || in.Action == board.ActCandidate {
		open, err := t.LastAskedTurn(cur.Project, cur.ID)
		if err != nil {
			return err
		}
		an.Mark = open.Mark
	}
	if in.Candidate != "" && in.Action != board.ActCandidate {
		if an.Candidate, err = t.CurrentCandidate(cur.Project, cur.ID, view.Turn); err != nil {
			return err
		}
	}
	if in.chat() && an.writerKnown() && turn.Acted == board.ActChoose {
		if an.Reaffirmed, err = t.LastReaffirmSeq(cur.Project, cur.ID, view.Turn, an.Writer.Machine, an.Writer.CC); err != nil {
			return err
		}
	}
	verdict, err := judgeAnswer(in, key, an)
	if err != nil {
		return err
	}
	if err := checkPickedIn(in, cur.Body, options); err != nil {
		return err
	}
	res.Outcome = string(verdict)
	res.Labels = HumanActLabels{Before: cur.Labels, After: cur.Labels, Added: []string{}, Removed: []string{}}
	quote := ""
	if in.chat() {
		quote = answerQuote(in.Quote)
	}
	at := an.Now
	// wrote 는 채팅 답이 실제로 원장에 무언가 적은 뒤 부른다 - 대화를 증명한 쓰기는 그 대화가 보낸 것일 때 떠난 뒤 신호로도 센다(넘겨받기의
	// holder_signaled 재료 - noteReportedWrite). 보드 답(세션 없음)과 아무것도 안 적은 같은 답은 안 센다.
	wrote := func() error {
		if !in.chat() {
			return nil
		}
		return noteReportedWrite(t, in.Session, in.SessionCC, in.Reporter, at)
	}
	switch verdict {
	case verdictSame, verdictOutran, verdictConflict:
		res.ChosenVia = model.HumanActVia(turn.Via)
	}
	switch verdict {
	case verdictSame, verdictOutran:
		if sameAdvances(in, verdict, an) {
			if err := t.RecordAnswerReaffirm(cur.Project, cur.ID, in.Session, store.AnswerReaffirm{Turn: view.Turn, Machine: an.Writer.Machine,
				CC: an.Writer.CC, Seq: in.Seq}, at); err != nil {
				return err
			}
			if err := wrote(); err != nil {
				return err
			}
		}
		res.Unchanged = true
		res.Item, res.Assignee, res.View = cur, cur.Assignee, view
		return nil
	case verdictConflict:
		late := store.AnswerConflict{Turn: view.Turn, Kept: board.ChosenOf(turn), KeptVia: turn.Via, KeptCC: turn.ViaCC, Late: key,
			LateVia: model.HumanActVia(in.Via), LateMachine: an.Writer.Machine, LateCC: an.Writer.CC, Quote: quote}
		if err := t.RecordAnswerConflict(cur.Project, cur.ID, in.Session, late, at); err != nil {
			return err
		}
		if err := wrote(); err != nil {
			return err
		}
		return s.humanActReread(t, in, res)
	case verdictCandidate:
		if err := t.RecordAnswerCandidate(cur.Project, cur.ID, in.Session, store.AnswerCandidate{Turn: view.Turn, Mark: an.Mark,
			ID: in.Candidate, Choice: key, Machine: an.Writer.Machine, CC: an.Writer.CC, Seq: in.Seq, Quote: quote}, at); err != nil {
			return err
		}
		if err := wrote(); err != nil {
			return err
		}
		return s.humanActReread(t, in, res)
	}
	if az.chat.queue != nil {
		if _, err := t.HandAsker(*az.chat.queue); err != nil {
			return err
		}
	}
	if verdict == verdictCorrect {
		writerSession := ""
		if in.chat() {
			writerSession = in.Session
		}
		if err := t.EnterHumanTurn(cur.Project, cur.ID, writerSession); err != nil {
			return err
		}
	}
	if !an.Closed {
		if err := s.humanActLabels(t, az.actor, cur, []string{judge.StatusHumanDone}, nil, res); err != nil {
			return err
		}
	}
	if s.humanActGap != nil {
		if err := s.humanActGap(); err != nil {
			return err
		}
	}
	w := in
	w.Choice = key
	meta := store.HumanActMeta{Via: model.HumanActVia(in.Via)}
	if in.chat() {
		meta = store.HumanActMeta{Via: model.HumanActViaChat, Machine: an.Writer.Machine, CC: an.Writer.CC, Seq: in.Seq, Interp: in.Interp,
			Quote: quote}
	}
	if err := s.humanActNoteTx(t, az.actor.AccountID, w, meta, in.chat() && az.chat.asker, res); err != nil {
		return err
	}
	if err := wrote(); err != nil {
		return err
	}
	if in.chat() && !an.Closed && board.ClosesOnChatAnswer(cur.Labels) {
		if res.CloseSkipped, err = s.closeAnsweredAsk(t, az.actor, cur, in.Session, store.CloseViaChat, at); err != nil {
			return err
		}
	}
	return s.humanActReread(t, in, res)
}

// checkPickedIn 은 고른 보기가 본문 보기 options 안에 있는가다(400 bad_choice). 여럿(choices)은 본문에 여럿 고름 줄이 있는 카드만 받는다.
//
// 여럿 고름 카드는 고른 보기 이름에 묶음 가름(board.ChoiceSep)이 들면 400 이다 - 고른 답의 열쇠(board.ChoiceKey)가 보기를 그 가름으로 이어,
// 보기 「a, b」 하나와 묶음 {a, b} 가 같은 답으로 읽힌다(same 이 다른 답을 삼키고, 고른 값이 바뀐다).
func checkPickedIn(in HumanActInput, body string, options []string) error {
	multi := board.MultiChoice(body)
	if len(in.Choices) > 0 && !multi {
		return &HumanActBadRequestError{Code: CodeBadChoice, Reason: "여럿 고름 카드가 아니다 - choices 는 본문에 「여럿 고름」 줄이 있는 카드만 받는다",
			Guidance: "보기 하나를 choice 에 실어라."}
	}
	if multi && slices.ContainsFunc(in.picked(), func(c string) bool { return strings.Contains(c, board.ChoiceSep) }) {
		return &HumanActBadRequestError{Code: CodeBadChoice,
			Reason:   fmt.Sprintf("여럿 고름 카드의 보기 이름에 묶음 가름 %q 이 들었다 - 묶음과 한 보기를 가를 수 없다", board.ChoiceSep),
			Guidance: "조정자가 보기 이름에서 가름을 빼고 다시 물어야 한다."}
	}
	for _, c := range in.picked() {
		if !slices.Contains(options, c) {
			return &HumanActBadRequestError{Code: CodeBadChoice, Reason: fmt.Sprintf("본문의 선택 보기에 없는 값 %q 다", clip(c, 80)),
				Guidance: "본문의 `선택:` 줄 보기 하나를 그대로 실어라."}
		}
	}
	return nil
}

// closeAnsweredAsk 는 채팅 · 도구가 연 물음 카드(board.ClosesOnChatAnswer)를 답이 그 물은 대화에 닿은 쓰기와 같은 Tx 에서 닫는다: 그 대화의
// 채팅 답(via store.CloseViaChat - 답을 친 대화가 곧 받는 쪽이라 전달 단계가 없다), 또는 보드 답의 수령(store.CloseViaDelivery -
// DeliveryReceived). 남이 쥔 카드면 닫지 않고 그 까닭을 낸다(부수 쓰기의 거절이 본체 - 답 · 수령 기록 - 를 되감지 않게).
func (s *Service) closeAnsweredAsk(t *store.Tx, p auth.Principal, cur model.Item, session, via string, at time.Time) (string, error) {
	held, err := t.Claimed(cur.Project, cur.ID)
	if err != nil {
		return "", err
	}
	if held {
		return "선점 중인 카드라 닫지 않았다 - 답은 적었다", nil
	}
	_, err = t.CloseItem(model.ItemRef{Project: cur.Project, Item: cur.ID}, model.ItemDone, "",
		store.Closer{Via: via, Actor: p, SessionID: session, At: at})
	return "", err
}
