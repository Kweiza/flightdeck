package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/board"
	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/service"
)

// 질문 도구(AskUserQuestion)의 기계 경로 - 모델이 질문 도구로 물은 고르는 질문을 결정 카드로 열고(src:ask-tool), 사람이 도구에서 고른 답을
// 그 카드에 적는다(/act choose · via chat · interp tool - 같은 Tx 에서 카드가 닫힌다, 서버 human_act.go). 보증은 「보이기 전에 반드시
// 등록」이 아니라 「답이 나면 질문과 답이 함께 남는다」다: 훅이 실패해도 질문은 그대로 떠야 하므로, PreToolUse 가 실패하면 PostToolUse 가
// 자기 payload 의 tool_input 으로 카드를 열고 답을 적는다.
//
//	<상태>/turns/<서버 이름>/<cc>/askq-<tool_use_id>.json        질문 기록(훅이 쓴다 - 가린 질문 · 보기 · 설명 · 여럿 고름, Post 가 답을 더한다)
//	<상태>/turns/<서버 이름>/<cc>/askq-<tool_use_id>.state.json  처리 상태(분리 자식이 쓴다 - 질문마다 연 카드 · 보낸 /act 본문 · 시도 · 끝)
//	<상태>/turns/<서버 이름>/<cc>/askq-<tool_use_id>.lock        처리 잠금(Pre 자식 · Post 자식 · Stop 자식이 하나씩 - 기다렸다가 잇는다)
//
// ★ 훅(Pre · Post)은 막지 않는다: stdout 은 늘 0바이트, 네트워크 0(로컬 기록 · 표지 · 분리 자식 띄우기뿐). 서버가 꺼져도, 디스크가
//   실패해도 질문은 그대로 뜨고 답은 그대로 모델에게 간다. 원장 쓰기는 모두 분리 자식(`fd hook settle --background --askq <id>`)이다.
// ★ 질문별 갈래: 단일 고름의 보기 둘이 긍정 · 부정이면(judge.YesNoOptions) 카드가 아니라 예/아니오 표지(R3 의 로컬 ask.json 길 - 서버 와이어 없음)이고
//   Post 의 답이 그 표지를 지운다. 보기 2~9 의 고르는 질문은 결정 카드다 - 추천을 지어내지 않는다(결정 칸의 출처 꼴 origin: tool, 서버가
//   추천 절을 「추천 없음(질문 도구)」으로 짓는다). 여럿 고름(multiSelect)은 본문 「여럿 고름」 줄 + /act 의 choices.
// ★ 카드 id 는 (대화, tool_use_id, 질문 순번)의 해시다(askToolID): Pre 자식과 Post 복구 자식이 같은 카드를 가리키고, 그 id 의 카드가 이미
//   있으면(409 duplicate) 이 호출의 카드다.
// ★ 답: Post 훅이 **가리기 전** 원문으로 도구가 준 문자열을 보기 원문과 맞대 고른 보기 순번을 정하고(여럿은 「, 」로 이은 것을 보기마다
//   가른다 - 라벨 원문 일치 먼저, 이름 꼴 일치는 하나뿐일 때만, askqOptionOf), 기록에는 순번과 가린 글만 남긴다 - 가린 뒤 맞대면 「token reset」 같은
//   보기가 가림 글로 바뀌어 안 맞는다. 어느 질문 · 보기의 답인지 가를 수 없으면 적지 않는다(Ambiguous). 고른 순번이 있으면
//   구조화된 답 - 제시 근거 없이 확정한다(질문 도구가 곧 사람이 본 것이다 - 그래서 지금 카드가 도구가 보여 준 물음일 때만, askqShown). 여럿 고름에 보기 아닌 조각이 섞이면 아는 보기는 고르고 나머지
//   글은 인용(quote)으로 싣는다. 고른 보기가 없으면 「Other」 자유 글이다 - 채팅 답 규칙(judge.MatchChatAnswer)으로 재되 제시 근거는 이
//   질문 하나이고(맞힐 카드도 이 카드 하나) 확정 · 정정만 적는다(후보는 확인 줄이 대화에 안 보여 매달린다). 답 없이 끝났으면(Esc 취소 -
//   Post 가 안 온다) 카드는 사람 차례로 남고(보드 답은 전달 길로), 같은 대화가 같은 질문을 다시 물으면 새 카드가 그 앞 카드를 대체로
//   닫는다(askqSupersede - 채팅 결정 꼴 카드와 같은 대체 규칙 · 서버 거절).
// ★ 서버 능력 표지 ask_tool(chat 표지 넷과 함께 - chatCaps.askTool)이 있을 때만 켠다. 캐시된 표지가 꺼짐을 말하면 훅은 기록도 안 남기고,
//   캐시가 없으면 기록을 남기고 자식이 새로 읽은 표지로 정한다(옛 서버면 기록을 지운다).
// ★ 카드는 사람 손 「예」 세션에서만 연다(stopTurn 의 결정 꼴 카드와 같은 문턱 - 모름 · 아니오 세션의 질문은 사람이 볼 물음인지 모른다).

const (
	askqPrefix       = "askq-"       // 질문 기록 · 상태 · 잠금 이름 머리
	askqStateSuffix  = ".state.json" // 처리 상태 꼬리
	askToolPrefix    = "ask-tool-"   // 질문 도구 카드 id 머리
	askToolIDHex     = 12            // 카드 id 의 해시 몫 길이
	askqQuestionsMax = 8             // 한 호출에서 보는 질문 수 상한(도구는 1~4)
	askqToolName     = "AskUserQuestion"
	askqTurn         = "tool" // 질문 표지의 갈래 이름(askMark.Turn)
	askqNoBody       = "(설명 없음)"
	askqLockPoll     = 200 * time.Millisecond
)

// askqIDShape 는 tool_use_id 꼴이다(파일 이름에 쓴다 - 꼴이 아니면 아무것도 안 한다).
var askqIDShape = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)

// askqOption · askqQuestion 은 도구 입력의 보기 · 질문이다(M0-B4 실측 꼴: questions[].{question, header, options[].{label, description},
// multiSelect}).
type askqOption struct {
	Label       string `json:"label"`
	Description string `json:"description"`
}

type askqQuestion struct {
	Question    string       `json:"question"`
	Header      string       `json:"header"`
	Options     []askqOption `json:"options"`
	MultiSelect bool         `json:"multiSelect"`
}

// askqPayload 는 Pre · Post 훅 payload 의 질문 도구 몫이다. 답은 tool_response.answers 와 tool_input.answers 둘 다 볼 수 있다(대화형은
// 둘 다, 래퍼 꼴은 tool_input 쪽 - 아무거나). 키는 질문 글이다(header 아님).
type askqPayload struct {
	ToolUseID string `json:"tool_use_id"`
	ToolInput struct {
		Questions []askqQuestion    `json:"questions"`
		Answers   map[string]string `json:"answers"`
	} `json:"tool_input"`
	ToolResponse json.RawMessage `json:"tool_response"`
}

// answers 는 Post 의 답이다(tool_response 가 객체가 아니면 tool_input 쪽만).
func (p askqPayload) answers() map[string]string {
	var resp struct {
		Answers map[string]string `json:"answers"`
	}
	if len(p.ToolResponse) > 0 && json.Unmarshal(p.ToolResponse, &resp) == nil && len(resp.Answers) > 0 {
		return resp.Answers
	}
	return p.ToolInput.Answers
}

// askqItem 은 질문 기록의 질문 하나다(모두 가린 글). Answer 는 Post 가 준 답(가린 글 - nil 이면 아직 답 없음), Picked 는 그 답이 고른 보기
// 순번(가리기 전 원문으로 맞댄 것 - 보기 순서대로가 아니라 답에 적힌 순서), Rest 는 여럿 고름 답에서 보기가 아닌 조각(가린 글, 「, 」로
// 이음). Masked 는 가림이 답 글을 바꿨나다(Other 자유 글을 가린 보기 이름과 맞대지 않는다). Unsplit 은 여럿 고름인데 보기 원문에
// 가름(「, 」)이 있어 답을 보기마다 가를 수 없다는 표지다(카드 아님). Redacted 는 가림이 물음 재료(질문 · 머리 · 보기 이름 · 설명)를
// 바꿨나다 - 가린 뒤 같아 보여도 원문은 다른 질문일 수 있어 앞 카드 대체(askqSupersede)의 재료로 안 쓴다. Ambiguous 는 답이 어느 질문 ·
// 어느 보기의 것인지 가를 수 없다는 표지다(한 호출에 같은 질문 글이 둘 · 정규화 뒤 둘 이상의 보기에 맞음) - 그 답은 적지 않고 카드를 사람
// 차례로 둔다.
type askqItem struct {
	Question  string       `json:"question"`
	Header    string       `json:"header,omitempty"`
	Options   []askqOption `json:"options"`
	Multi     bool         `json:"multi,omitempty"`
	Unsplit   bool         `json:"unsplit,omitempty"`
	Redacted  bool         `json:"redacted,omitempty"`
	Answer    *string      `json:"answer,omitempty"`
	Picked    []int        `json:"picked,omitempty"`
	Rest      string       `json:"rest,omitempty"`
	Masked    bool         `json:"masked,omitempty"`
	Ambiguous bool         `json:"ambiguous,omitempty"`
}

// askqRecord 는 질문 기록이다(훅만 쓴다). Seq 는 처음 적은 때의 번호, AnswerSeq 는 답을 적은 때의 번호(/act 의 순번),
// Human 은 사람 손 판정(Other 자유 글의 확정 조건), Cards 는 자식이 열 카드가 있나(사람 손 「예」 · 고르는 질문이 하나 이상 - 남은 일
// 판정이 이것만 본다), Endpoint 는 기록한 실행의 서버 · 토큰 지문이다(정산과 같은 규칙 - 그 지문의 실행만 쓴다).
type askqRecord struct {
	V         int                `json:"v"`
	ID        string             `json:"id"`
	CC        string             `json:"cc"`
	Project   string             `json:"project"`
	Endpoint  string             `json:"endpoint"`
	Human     judge.HumanVerdict `json:"human"`
	Seq       string             `json:"seq"`
	AnswerSeq string             `json:"answer_seq,omitempty"`
	Cards     bool               `json:"cards,omitempty"`
	Questions []askqItem         `json:"questions"`
}

// askqItemState 는 질문 하나의 처리 상태다. Card 는 연 카드 id, Body 는 처음 보낸 /act 본문(재시도는 같은 바이트), Tries 는 시도 수(스냅숏 ·
// 카드 읽기 실패 포함), Sent 는 그 본문을 한 번이라도 보내려 했나(보내기 전에 적는다 - 같은 키 재시도의 403 을 「써졌는지 모름」으로 읽는
// 근거, Tries 로 재면 보내기 전 실패도 센다), Done 이면 끝(Result 는 까닭 - 로그 · 시험), Outcome 은 /act 의 결과. Seen 은 카드를 처음
// 스냅숏에서 본 때의 차례 · 세대다(askqSeen - 답의 기대값).
type askqItemState struct {
	Card    string    `json:"card,omitempty"`
	Seen    *askqSeen `json:"seen,omitempty"`
	Body    *actReq   `json:"body,omitempty"`
	Key     string    `json:"key,omitempty"`
	Tries   int       `json:"tries,omitempty"`
	Sent    bool      `json:"sent,omitempty"`
	Done    bool      `json:"done,omitempty"`
	Result  string    `json:"result,omitempty"`
	Outcome string    `json:"outcome,omitempty"`
}

// askqSeen 은 질문 도구 카드를 처음 스냅숏에서 본 때의 차례(view.turn) · 물은 차례의 세대(asked_mark)다 - 도구 창이 떠 있는 동안의 카드다.
// 답을 적을 때 지금 스냅숏의 값이 이와 다르면(그사이 다시 묻기 · 넘김 · 이동) 사람이 도구에서 본 물음이 지금 카드의 물음이 아니다 - 자동
// 확정하지 않는다(askqChanged). 물음 지문은 저장하지 않고 질문 기록(도구가 보여 준 물음)에서 다시 짓는다(askqShown).
type askqSeen struct {
	Turn int64 `json:"turn"`
	Mark int64 `json:"mark"`
}

// askqState 는 처리 상태다(자식만 쓴다). Session 은 이 대화의 세션 행 id 다(자식이 처음 얻은 것 - 대화가 끝난 뒤 기기 훑기가 답을 이을 때
// 세션을 새로 열지 않고 이 값으로 잇는다, askqSweepRef). Swept 는 이 호출의 카드가 같은 질문을 물은 앞 카드의 대체를 해 봤나다(스냅숏을 읽고 닫기를 부름 -
// best-effort, 닫기 실패는 다시 안 한다). SweepMiss 는 대체 스냅숏을 못 읽은 횟수다 - askqSweepTries 에 닿기 전까지는 카드를 다 열었어도 할 일
// (askqWork)로 남아 다음 자식이 다시 한다.
//
// ★ 못 한 시도에는 대체까지 못 간 자식(서버에 못 닿음 - askqUnreached · 세션 좌표를 못 얻음)도 센다 - 안 세면 서버가 꺼진 동안 매 Stop 이 할 일
// 없는 자식을 띄운다. 이 대화의 채팅 답이 꺼진 동안은 셀 것도 없이 이 실행의 일이 아니다(askqOurs - 남은 일로 안 센다).
type askqState struct {
	V         int             `json:"v"`
	Items     []askqItemState `json:"items"`
	Session   string          `json:"session,omitempty"`
	Done      bool            `json:"done,omitempty"`
	Swept     bool            `json:"swept,omitempty"`
	SweepMiss int             `json:"sweep_miss,omitempty"`
}

// sweepDue 는 앞 카드 대체가 아직 할 일인가다: 이 호출이 카드를 하나라도 열었고, 대체를 해 보지 않았고, 못 한 시도가 askqSweepTries 에 안
// 닿았다. 순수 함수다.
func (st askqState) sweepDue() bool {
	return !st.Swept && st.SweepMiss < askqSweepTries && slices.ContainsFunc(st.Items, func(is askqItemState) bool { return is.Card != "" })
}

// missSweep 은 대체를 못 한 시도 하나를 센다(대체가 할 일일 때만 - 셌으면 참).
func (st *askqState) missSweep() bool {
	if !st.sweepDue() {
		return false
	}
	st.SweepMiss++
	return true
}

// askqSweepTries 는 대체 스냅숏을 못 읽었을 때 해 보는 횟수다(처음 한 번 + 다음 자식 한 번). 그 뒤는 놓는다 - 대체는 best-effort 이고, 끝없이
// 할 일로 남기면 매 Stop 이 자식을 띄운다.
const askqSweepTries = 2

// askqAnswerReserve 는 답이 기다리는 질문이 있을 때 대체 뒤에 남기는 답 쓰기 몫이다(자식 기한 settleChildDeadline 안). 대체는 답 **앞**이라
// (runAskq 의 순서) 대체가 기한을 다 먹으면 답을 못 적는다 - 대체는 best-effort 이고 답은 사람이 고른 것이다.
const askqAnswerReserve = 8 * time.Second

// askqSweepContext 는 앞 카드 대체의 기한이다: 답이 기다리면(answers) 자식 기한에서 답 몫(askqAnswerReserve)을 뺀 하위 기한, 아니면 자식 기한
// 그대로다. 하위 기한이 이미 지났으면 곧바로 끝난 ctx 다 - 대체는 스냅숏을 못 읽어 못 한 시도로 세고 답으로 넘어간다.
func askqSweepContext(ctx context.Context, answers bool) (context.Context, context.CancelFunc) {
	if dl, ok := ctx.Deadline(); answers && ok {
		return context.WithDeadline(ctx, dl.Add(-askqAnswerReserve))
	}
	return context.WithCancel(ctx)
}

// 질문 하나의 끝 까닭(askqItemState.Result).
const (
	askqYesNo     = "yesno"     // 예/아니오 꼴 - 카드 아님(표지)
	askqInvalid   = "invalid"   // 결정 칸으로 못 옮김(보기 수 · 이름 꼴 · 글 칸 꼴) - 카드 아님
	askqRefused   = "refused"   // 서버가 카드 열기 · 답을 거절했다(4xx)
	askqWritten   = "written"   // 답을 적었다
	askqNone      = "none"      // Other 자유 글이 이 질문의 답으로 안 읽힌다(쓰기 0)
	askqGone      = "gone"      // 카드가 이 대화의 열린 물음 · 대기열 · 최근 고름 어디에도 없다(고름 없이 닫힘 · 정정 창 밖)
	askqStale     = "stale"     // 서버가 낡은 답으로 거절했다(409)
	askqForbidden = "forbidden" // 서버가 이 대화의 채팅 답을 거절했다(403 - 그 대화의 채팅 답을 끈다)
	askqUnknown   = "unknown"   // 써졌는지 모른다(한 번 보낸 같은 키 재시도의 403 · 시도 상한 · 최근 고름 창이 지난 뒤의 안 보임) - 곧바로 미확인 표지
	askqEmpty     = "empty"     // 빈 답
	askqNoCap     = "nocap"     // 서버가 질문 도구 꼴을 모른다(옛 서버로 내림) - 연 카드는 그대로 두고 끝
	askqChanged   = "changed"   // 도구가 보여 준 물음 · 차례가 지금 카드와 다르다(그사이 고쳐짐 · 다시 물음) - 쓰기 0, 카드는 사람 차례
	askqAmbiguous = "ambiguous" // 답이 어느 질문 · 보기의 것인지 가를 수 없다(askqItem.Ambiguous) - 쓰기 0, 카드는 사람 차례
)

// askToolID 는 질문 도구 카드 id 다: ask-tool-<hash(cc, tool_use_id, 질문 순번) 앞 12자>. 순수 함수다.
func askToolID(cc, toolUseID string, i int) string {
	sum := sha256.Sum256([]byte(cc + "\x00" + toolUseID + "\x00" + strconv.Itoa(i)))
	return askToolPrefix + hex.EncodeToString(sum[:])[:askToolIDHex]
}

// askqRedact 는 도구 입력의 질문을 가린 질문 기록 꼴로 옮긴다(원장 · 디스크에 원값을 안 남긴다 - 같은 글은 같게 가려진다). 가림이 물음
// 재료를 하나라도 바꿨으면 Redacted 다.
func askqRedact(q askqQuestion) askqItem {
	it := askqItem{Multi: q.MultiSelect}
	red := func(v string) string {
		out := auth.RedactSecrets(v)
		it.Redacted = it.Redacted || out != v
		return out
	}
	it.Question, it.Header = red(q.Question), red(q.Header)
	for _, o := range q.Options {
		it.Options = append(it.Options, askqOption{Label: red(o.Label), Description: red(o.Description)})
		it.Unsplit = it.Unsplit || q.MultiSelect && strings.Contains(o.Label, board.ChoiceSep)
	}
	return it
}

// bareName 은 보기 라벨의 이름 꼴이다(앞뒤 공백 · 끝 「(추천)」을 뗀 것). 가리기 전 원문 · 가린 글 모두 이 한 규칙으로 잰다.
func bareName(label string) string { return board.BareChoice(strings.TrimSpace(label)) }

// bareNames 는 질문의 보기 이름(가린 글)이다 - 예/아니오 판정의 재료.
func (it askqItem) bareNames() []string {
	out := make([]string, 0, len(it.Options))
	for _, o := range it.Options {
		out = append(out, bareName(o.Label))
	}
	return out
}

// optionNames 는 카드 보기 이름이다: 가린 보기 이름(bareNames)이 서로 다르면 그대로, 가림으로 겹치거나 한 이름이 다른 이름의 머리가
// 되면(「token: alpha」 · 「token: beta」 → 둘 다 가림 글) 보기 순서의 서수를 앞에 붙인다(「1. …」) - 결정 칸은 같은 이름 · 머리 겹침을
// 거절한다(board.CheckDecision). 고른 답은 순번(Picked)으로 이 이름을 집으므로 서수가 붙어도 맞는다. 순수 함수다.
func (it askqItem) optionNames() []string {
	names := it.bareNames()
	if !namesClash(names) {
		return names
	}
	out := make([]string, len(names))
	for i, n := range names {
		out[i] = clipRunes(strconv.Itoa(i+1)+". "+n, board.OptionNameRunes)
	}
	return out
}

// namesClash 는 보기 이름 가운데 같은 이름(BareChoice) · 머리 겹침이 있나다(결정 칸 판정과 같은 두 규칙). 순수 함수다.
func namesClash(names []string) bool {
	for i, a := range names {
		for _, b := range names[i+1:] {
			if board.BareChoice(a) == board.BareChoice(b) || strings.HasPrefix(a, b) || strings.HasPrefix(b, a) {
				return true
			}
		}
	}
	return false
}

// clipRunes 는 s 를 n 글자(룬)까지 자른다(끝 공백은 뗀다).
func clipRunes(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return strings.TrimRightFunc(string(r[:n]), unicode.IsSpace)
	}
	return s
}

// yesNo 는 이 질문이 예/아니오 꼴인가다 - 단일 고름만이다(여럿 고름은 「예」 · 「아니오」를 함께 고를 수 있는 보기 목록이라 카드다).
func (it askqItem) yesNo() bool { return !it.Multi && judge.YesNoOptions(it.bareNames()) }

// askqDecision 은 질문 하나의 결정 칸이다(질문 도구 꼴 - 추천 · 판정자 없음). 카드가 아니면 빈 결정과 그 까닭(예/아니오 · 꼴 아님). 순수
// 함수다. 판정은 서버와 같은 함수(board.CheckDecision)로 미리 잰다 - 서버가 거절할 결정은 보내지 않는다.
func askqDecision(it askqItem) (board.DecisionInput, string) {
	if it.yesNo() {
		return board.DecisionInput{}, askqYesNo
	}
	bg := "질문 도구로 물었다"
	if h := strings.TrimSpace(it.Header); h != "" {
		bg += " - 머리: " + h
	}
	if it.Multi {
		bg += " (보기를 여럿 고를 수 있다)"
	}
	in := board.DecisionInput{Origin: board.DecisionOriginTool, Question: strings.TrimSpace(it.Question), Background: bg}
	for i, name := range it.optionNames() {
		body := strings.TrimSpace(it.Options[i].Description)
		if body == "" {
			body = askqNoBody
		}
		if it.Multi && (it.Unsplit || strings.Contains(name, board.ChoiceSep)) {
			return board.DecisionInput{}, askqInvalid // 여럿 고른 답을 가를 수 없다(서버도 그 카드의 choices 를 거절한다)
		}
		in.Options = append(in.Options, board.OptionInput{Name: name, Body: body})
	}
	if len(board.CheckDecision(in)) > 0 {
		return board.DecisionInput{}, askqInvalid
	}
	return in, ""
}

// askqPick 는 가리기 전 질문 q 의 답 ans(원문)가 고른 보기 순번과 보기가 아닌 조각이다(Post 훅이 가리기 전에 부른다). 단일 고름은 답
// 전체가 한 보기 이름일 때만 그 순번, 아니면 순번 없음(Other 자유 글 - 나머지 조각은 내지 않는다). 여럿 고름은 「, 」로 이은 글을 보기마다
// 가르고(Unsplit 이면 가르지 않는다), 보기 이름인 조각은 순번(겹치면 한 번), 아닌 조각은 rest 로 낸다. 조각이 어느 보기인지는
// askqOptionOf 다 - 가를 수 없는 조각이 하나라도 있으면 ambiguous(순번 · 조각 없음). 순수 함수다.
func askqPick(q askqQuestion, ans string) (picked []int, rest []string, ambiguous bool) {
	unsplit := false
	for _, o := range q.Options {
		unsplit = unsplit || strings.Contains(o.Label, board.ChoiceSep)
	}
	if !q.MultiSelect || unsplit {
		switch i, amb := askqOptionOf(q.Options, ans); {
		case amb:
			return nil, nil, true
		case i >= 0:
			return []int{i}, nil, false
		}
		return nil, nil, false
	}
	for _, p := range strings.Split(ans, board.ChoiceSep) {
		if strings.TrimSpace(p) == "" {
			continue
		}
		switch i, amb := askqOptionOf(q.Options, p); {
		case amb:
			return nil, nil, true
		case i < 0:
			rest = append(rest, strings.TrimSpace(p))
		case !slices.Contains(picked, i):
			picked = append(picked, i)
		}
	}
	return picked, rest, false
}

// askqOptionOf 는 답 조각 p(가리기 전 원문)가 가리키는 보기 순번이다: 보기 라벨 원문과 글자 그대로(앞뒤 공백만 뗀) 같은 보기가 하나면 그
// 보기, 없으면 이름 꼴(bareName - 끝 「(추천)」을 뗀 것)이 같은 보기가 하나일 때만 그 보기다. 같은 꼴이 둘 이상이면 ambiguous 다(「기본」 ·
// 「기본 (추천)」에 「기본 (추천)」은 둘째, 「기본」은 첫째 - 정규화가 둘을 한 이름으로 접기 전에 원문으로 가른다). 없으면 -1. 순수 함수다.
func askqOptionOf(opts []askqOption, p string) (int, bool) {
	if strings.TrimSpace(p) == "" {
		return -1, false
	}
	for _, same := range []func(label string) bool{
		func(label string) bool { return strings.TrimSpace(label) == strings.TrimSpace(p) },
		func(label string) bool { return bareName(label) == bareName(p) },
	} {
		hit := -1
		for i, o := range opts {
			if !same(o.Label) {
				continue
			}
			if hit >= 0 {
				return -1, true
			}
			hit = i
		}
		if hit >= 0 {
			return hit, false
		}
	}
	return -1, false
}

// pickedNames 는 기록된 고른 순번(Picked)의 카드 보기 이름이다(optionNames - 서수가 붙었으면 그 이름). 순번이 보기 밖이면 거짓.
func (it askqItem) pickedNames() ([]string, bool) {
	names := it.optionNames()
	out := make([]string, 0, len(it.Picked))
	for _, i := range it.Picked {
		if i < 0 || i >= len(names) {
			return nil, false
		}
		out = append(out, names[i])
	}
	return out, len(out) > 0
}

// quote 는 이 답의 /act 인용이다: 여럿 고름에 섞인 보기 아닌 조각이 있으면 그 글(고른 보기는 choices 로 남는다 - 나머지 글을 잃지 않게),
// 아니면 답 전체.
func (it askqItem) quote() string {
	q := *it.Answer
	if it.Rest != "" {
		q = it.Rest
	}
	return judge.QuoteSnippet(q, judge.Span{}, judge.QuoteRunes)
}

// hookAskTool 은 질문 도구의 Pre · Post 훅이다(`fd hook ask-tool` - hooks.json 의 PreToolUse · PostToolUse matcher AskUserQuestion). 출력은
// 없다. 로컬 기록 · 질문 표지를 적고 할 일이 있으면 분리 자식을 띄운다.
func (a *App) hookAskTool(raw []byte, p HookPayload) {
	if p.ToolName != askqToolName {
		return
	}
	post := p.HookEventName == "PostToolUse"
	if !post && p.HookEventName != "PreToolUse" {
		return
	}
	a.bindHookCWD(p)
	cc, server, ok := a.turnScope(p)
	if !ok {
		return
	}
	var in askqPayload
	if json.Unmarshal(raw, &in) != nil || !askqIDShape.MatchString(in.ToolUseID) || len(in.ToolInput.Questions) == 0 ||
		len(in.ToolInput.Questions) > askqQuestionsMax {
		a.log.Warn("질문 도구 훅: payload 꼴이 아니다", "reason", "askq_payload")
		return
	}
	state, now := agentRoot(a.env, homeDir(a.env)), a.now()
	d, err := turnDir(state, server, cc)
	if err != nil {
		a.log.Warn("질문 도구 훅: 접수 폴더를 못 열었다", "reason", "turn_dir")
		return
	}
	defer d.close()
	name := askqPrefix + in.ToolUseID + ".json"
	var rec askqRecord
	if readTurnJSON(d, name, &rec) != nil || rec.ID != in.ToolUseID || len(rec.Questions) != len(in.ToolInput.Questions) {
		seq, err := newTurnSeq(now)
		if err != nil {
			return
		}
		rec = askqRecord{V: turnRecordV, ID: in.ToolUseID, CC: cc, Project: a.proj.ID, Endpoint: endpointPrint(a.cli.Endpoint),
			Human: a.human().Verdict.Verdict, Seq: seq}
		for _, q := range in.ToolInput.Questions {
			rec.Questions = append(rec.Questions, askqRedact(q))
		}
	}
	if post {
		a.askqAnswers(d, &rec, in, now)
	} else {
		a.askqMark(d, rec, now)
	}
	caps, capsOK := chatCaps{}, false
	if root, err := turnRoot(state, server); err == nil {
		caps, capsOK = readCaps(root, now)
		root.close()
	}
	spawn := func() { a.spawnSettleArgs([]string{"--server", server, "--cc", cc, "--askq", in.ToolUseID}, p.CWD) }
	// 카드가 없어도 방금 적은 질문 표지는 서버로 올라가야 한다 - 같은 자식이 기록 없이 표지만 올린다(session_marks.go).
	marks := marksPending(d, caps, capsOK, rec.Endpoint)
	if capsOK && !caps.askTool() || turnOff(d, "chat", now) {
		if marks {
			spawn()
		}
		return // 아는 서버가 질문 도구 꼴을 모른다 · 이 대화의 채팅 답이 꺼졌다 - 카드도 기록도 없다(표지는 위에서 이미)
	}
	rec.Cards = rec.Human == judge.HumanYes && slices.ContainsFunc(rec.Questions, func(it askqItem) bool {
		_, why := askqDecision(it)
		return why == ""
	})
	if !rec.Cards {
		if marks {
			spawn()
		}
		return
	}
	if err := writeTurnJSON(d, name, rec); err != nil {
		a.log.Warn("질문 도구 훅: 질문 기록을 못 적었다", "reason", "askq_write")
		return
	}
	spawn()
}

// askqMark 는 Pre 의 예/아니오 질문 표지다(채팅 질문 표지와 같은 ask.json - 대화당 하나, 덮어씀, 정산 자식이 보드 세션 줄로 올린다). 번호 자리에 이 호출의 tool_use_id 를 적는다 -
// Post 가 제 표지만 지운다(카드 없는 호출은 질문 기록을 안 남기므로 기록의 번호로 맞대지 않는다).
func (a *App) askqMark(d *privDir, rec askqRecord, now time.Time) {
	for _, it := range rec.Questions {
		if it.yesNo() {
			a.markAsk(d, askMark{V: turnRecordV, Seq: rec.ID, Shape: judge.ShapeYesNo, Turn: askqTurn,
				Head: judge.QuoteSnippet(it.Question, judge.Span{}, judge.QuoteRunes), At: now.UTC()})
			return
		}
	}
}

// askqAnswers 는 Post 의 답을 질문 기록에 더하고(질문 글로 찾는다 - 가리기 전 글로 맞대고 가린 답을 적는다), 이 호출이 남긴 예/아니오
// 표지를 지운다(답이 났다 - 표지가 이 호출의 것일 때만). 답의 키는 질문 글이라, 한 호출에 같은 질문 글이 둘 이상이면(머리만 다름) 그
// 답이 어느 질문의 것인지 모른다 - 그 질문들은 Ambiguous 로 적는다(답은 남기되 카드에 적지 않는다).
func (a *App) askqAnswers(d *privDir, rec *askqRecord, in askqPayload, now time.Time) {
	answers := in.answers()
	keys := map[string]int{}
	for _, q := range in.ToolInput.Questions {
		keys[q.Question]++
	}
	got := false
	for i, q := range in.ToolInput.Questions {
		ans, ok := answers[q.Question]
		if !ok || i >= len(rec.Questions) {
			continue
		}
		it := &rec.Questions[i]
		v := auth.RedactSecrets(ans)
		it.Answer, it.Picked, it.Rest, it.Masked, it.Ambiguous = &v, nil, "", v != ans, keys[q.Question] > 1
		if len(q.Options) == len(it.Options) { // 고른 순번은 가리기 전 원문으로 정한다 - 가린 글끼리 맞대면 가림이 이름을 바꾼다
			picked, rest, amb := askqPick(q, ans)
			it.Picked, it.Ambiguous = picked, it.Ambiguous || amb
			if len(picked) > 0 && len(rest) > 0 {
				it.Rest = auth.RedactSecrets(strings.Join(rest, board.ChoiceSep))
			}
		}
		got = true
	}
	if got {
		if seq, err := newTurnSeq(now); err == nil {
			rec.AnswerSeq = seq
		}
	}
	var m askMark
	if readTurnJSON(d, askMarkFile, &m) == nil && m.Turn == askqTurn && m.Seq == rec.ID {
		_ = d.remove(askMarkFile)
	}
}

// askqPending 는 이 대화(cc)에 남은 이 실행(지문 endpoint)의 질문 도구 일의 tool_use_id 다(번호 순): 할 일이 남은 것(askqWork) 가운데 기록이
// turnScrapAge 안인 것, 그리고 답이 있는데 아직 못 적은 것(askqLate)은 turnKeepAge 안까지다 - 서버가 한 시간 넘게 꺼져 있어도 사람이 고른
// 답은 보존 기한 안에서 이어 적는다(대체는 그 창에 안 든다). Stop 자식이 잇는다(Pre · Post 자식이 결과 모름으로 놓은 일). 카드를 다 열었고 답이
// 없는 기록(Esc 취소)은 대체를 마쳤으면(또는 그 대체를 askqSweepTries 번 못 했으면) 할 일이 아니다 - 매 Stop 이 자식을 띄우지 않는다. 이
// 실행의 일이 아닌 기록(askqOurs - 다른 지문 · 채팅 답이 꺼진 대화)도 할 일이 아니다 - 자식이 처리하지 않을 기록으로 빈 자식을 띄우지 않는다.
func askqPending(d *privDir, cc, endpoint string, now time.Time) []string {
	var out []string
	askqEach(d, cc, endpoint, false, now, func(id string, rec askqRecord, st askqState, age time.Duration) {
		if age < turnScrapAge && askqWork(rec, st) || age < turnKeepAge && askqLate(rec, st) {
			out = append(out, id)
		}
	})
	return out
}

// askqOurs 는 질문 기록 rec(파일 이름의 id · 처리 상태 st)이 대화 cc 에서 이 실행(지문 endpoint)이 처리할 일인가다: 기록 꼴(id · cc)이 맞고,
// 같은 지문이고(정산과 같은 규칙 - FD_URL · FD_TOKEN 을 덮은 셸의 기록은 그 지문의 실행이), 카드를 열 기록이고(Cards), 그 대화의 채팅 답이
// 꺼지지 않았다(꺼진 동안은 쓰지 않는다). late(기기 훑기 - 세션을 새로 열지 않는다)면 자식이 얻어 둔 세션 행도 있어야 한다. 남은 일
// 판정(askqPending · askqSweepRef)과 처리(runAskq · askqUnreached)가 이 하나를 지난다 - 처리하지 않을 기록을 남은 일로 세면 매 Stop 이 빈
// 자식을 띄운다.
func askqOurs(d *privDir, id, cc, endpoint string, rec askqRecord, st askqState, late bool, now time.Time) bool {
	return rec.ID == id && rec.CC == cc && rec.Endpoint == endpoint && rec.Cards && !turnOff(d, "chat", now) && (!late || st.Session != "")
}

// askqEach 는 대화 폴더 d(대화 cc)의 질문 기록마다(이름 순) f 를 부른다: 이름 꼴이 맞고, 처리 상태를 읽었고(없음은 빈 상태) 끝나지 않았고,
// 이 실행의 일인 것(askqOurs - late 는 그 판정의 훑기 몫)만. age 는 기록 파일의 나이다(Post 가 답을 적으면 그때부터).
func askqEach(d *privDir, cc, endpoint string, late bool, now time.Time, f func(id string, rec askqRecord, st askqState, age time.Duration)) {
	names, err := d.names()
	if err != nil {
		return
	}
	sort.Strings(names)
	for _, n := range names {
		id, ok := strings.CutPrefix(n, askqPrefix)
		if !ok || strings.HasSuffix(id, askqStateSuffix) {
			continue
		}
		if id, ok = strings.CutSuffix(id, ".json"); !ok || !askqIDShape.MatchString(id) {
			continue
		}
		fi, err := d.stat(n)
		if err != nil || !fi.Mode().IsRegular() {
			continue
		}
		var st askqState
		if err := readTurnJSON(d, askqPrefix+id+askqStateSuffix, &st); err != nil && !errors.Is(err, os.ErrNotExist) || st.Done {
			continue
		}
		var rec askqRecord
		if readTurnJSON(d, n, &rec) != nil || !askqOurs(d, id, cc, endpoint, rec, st, late, now) {
			continue
		}
		f(id, rec, st, now.Sub(fi.ModTime()))
	}
}

// askqExpire 는 보존 기한을 넘은 질문 도구 파일 name 을 지워도 되나다: 질문 기록이고 사람이 고른 답을 끝내 못 적었으면(askqUnlinkedAnswer -
// 못 끝냄 · 써졌는지 모름) 지우기 전에 「연결할 카드 미확인」 표지(u-<답 번호>.json - 채팅 답의 expireRecord 와 같은 표지 · 같은 올리기)를
// 남긴다. 표지를 못 쓰면 거짓(지우지 않는다 - 다음 가지치기가 다시 한다). 상태 · 잠금 파일과 표지가 필요 없는 기록은 참이다.
func askqExpire(d *privDir, name string, now time.Time) bool {
	id, ok := strings.CutSuffix(strings.TrimPrefix(name, askqPrefix), ".json")
	if !ok || strings.HasSuffix(name, askqStateSuffix) || !askqIDShape.MatchString(id) {
		return true
	}
	var rec askqRecord
	if readTurnJSON(d, name, &rec) != nil || rec.ID != id || !turnSeqShape(rec.AnswerSeq) {
		return true
	}
	var st askqState
	if err := readTurnJSON(d, askqPrefix+id+askqStateSuffix, &st); err != nil && !errors.Is(err, os.ErrNotExist) {
		return true // 상태를 못 읽으면 못 적었는지도 모른다 - 표지 없이 걷는다(상태 파일이 깨진 기록을 끝없이 남기지 않는다)
	}
	return askqWriteUnlinked(d, rec, st, unlinkedExpired, now) == nil
}

// askqUnlinkedAnswer 는 기록 rec(처리 상태 st)에서 「연결할 카드 미확인」으로 남길 답이다: 카드 질문(askqDecision 이 결정 칸을 짓는 것 - 예/아니오
// 표지 · 꼴 아님은 카드가 없다)의 답 가운데 써졌는지 모르는 것(askqUnknown), expiring(보존 기한)이면 아직 못 끝낸 것까지 - 처음 것의 답 글이다.
// 없으면 거짓. 순수 함수다.
func askqUnlinkedAnswer(rec askqRecord, st askqState, expiring bool) (string, bool) {
	for i, it := range rec.Questions {
		if it.Answer == nil {
			continue
		}
		if _, why := askqDecision(it); why != "" {
			continue
		}
		var is askqItemState
		if i < len(st.Items) {
			is = st.Items[i]
		}
		if is.Done && is.Result == askqUnknown || expiring && !is.Done {
			return *it.Answer, true
		}
	}
	return "", false
}

// askqWriteUnlinked 는 기록 rec 의 「연결할 카드 미확인」 표지(답 번호 · 그 답 글 · 기록의 지문 · 자식이 얻어 둔 세션 행)를 남긴다(남길 답이
// 없으면 nil - askqUnlinkedAnswer, expired 면 못 끝낸 것까지). 써졌는지 모름이 정해지는 즉시(runAskq)와 보존 기한(askqExpire)의 한 자리다 -
// 같은 번호는 덮어써 하나이고, 끝난 대화의 표지는 기기 훑기가 그 세션 행으로 올린다(sweepMarks).
func askqWriteUnlinked(d *privDir, rec askqRecord, st askqState, why string, now time.Time) error {
	ans, ok := askqUnlinkedAnswer(rec, st, why == unlinkedExpired)
	if !ok {
		return nil
	}
	return writeUnlinkedMark(d, rec.AnswerSeq, why, ans, rec.Endpoint, st.Session, now)
}

// askqLate 는 기록 rec 에 답이 있는데 아직 끝내지 못한 질문이 있나다(상태 st) - 대체와 따로 보존 기한(turnKeepAge) 안에서 잇는 일이고,
// 그 기한에 지울 때는 「연결할 카드 미확인」 표지를 남긴다(askqExpire). 순수 함수다.
func askqLate(rec askqRecord, st askqState) bool {
	for i, it := range rec.Questions {
		if it.Answer != nil && (i >= len(st.Items) || !st.Items[i].Done) {
			return true
		}
	}
	return false
}

// askqWork 는 기록 rec 에 처리 상태 st 로 보아 할 일이 남았나다: 끝나지 않은 질문 가운데 카드를 아직 못 열었거나(결과 모름) 답이 있는
// 것, 또는 카드를 열었는데 앞 카드 대체를 아직 못 한 것(스냅숏을 못 읽음 - askqSweepTries 까지). 순수 함수다.
func askqWork(rec askqRecord, st askqState) bool {
	if st.sweepDue() {
		return true
	}
	for i, it := range rec.Questions {
		var is askqItemState
		if i < len(st.Items) {
			is = st.Items[i]
		}
		if !is.Done && (is.Card == "" || it.Answer != nil) {
			return true
		}
	}
	return false
}

// settleAskqs 는 Stop 자식의 몫이다: 이 대화의 남은 질문 도구 일을 잇는다(잠금을 남이 쥐었으면 그 일은 건너뛴다 - 쥔 쪽이 한다).
func (s *settler) settleAskqs(ctx context.Context, d *privDir, cc string) {
	for _, id := range askqPending(d, cc, s.endpoint, s.now()) {
		if ctx.Err() != nil {
			return
		}
		if l, ok := takeTurnLock(d, askqPrefix+id, s.now()); ok {
			s.runAskq(ctx, d, cc, id, l, false)
			l.release()
		}
	}
}

// sweepAskq 는 기기 훑기(sweep)의 몫이다: 끝난 대화에 남은 질문 도구 답(askqSweepRef 가 고른 기록)을 잇는다. 세션을 새로 열지 않고 그 기록의
// 자식이 얻어 둔 세션 행(askqState.Session)으로 잇고, 앞 카드 대체는 하지 않는다(답만 - 대화의 자식 몫이다). 잠금을 남이 쥐었으면 건너뛴다.
// 실제로 처리했으면(runAskq 가 이 실행의 일로 보고 서버 쪽 일을 했으면) 참이다 - 훑기 예산에 든다.
func (s *settler) sweepAskq(ctx context.Context, d *privDir, cc, id string) bool {
	l, ok := takeTurnLock(d, askqPrefix+id, s.now())
	if !ok {
		return false
	}
	defer l.release()
	return s.runAskq(ctx, d, cc, id, l, true)
}

// askqSweepRef 는 대화 폴더 d(대화 cc)에서 기기 훑기(지문 endpoint)가 이을 질문 도구 기록이다: 이 실행의 훑기 몫인 기록(askqOurs 의 late -
// 세션 행을 얻어 둔 것) 가운데 답이 있는데 못 적은 것(askqLate)이고 그 대화의 자식 창(turnScrapAge)을 지난 것 - 창 안은 그 대화의 Stop 자식
// 몫이다. 접수 번호는 없다(Seq 빈 글 - 나이는 기록 파일로 이미 쟀다).
func askqSweepRef(d *privDir, cc, endpoint string, now time.Time) []openRef {
	var out []openRef
	askqEach(d, cc, endpoint, true, now, func(id string, rec askqRecord, st askqState, age time.Duration) {
		if age >= turnScrapAge && age < turnKeepAge && askqLate(rec, st) {
			out = append(out, openRef{CC: cc, Askq: id})
		}
	})
	return out
}

// settleAskq 는 Pre · Post 자식의 몫이다(runSettle --askq): 그 호출의 처리 잠금을 기다려 쥐고(Pre 자식이 카드를 여는 중에 Post 가 오면
// Post 자식이 그 뒤를 잇는다) 처리한다.
func (s *settler) settleAskq(ctx context.Context, d *privDir, cc, id string) {
	for {
		if l, ok := takeTurnLock(d, askqPrefix+id, s.now()); ok {
			s.runAskq(ctx, d, cc, id, l, false)
			l.release()
			return
		}
		if !askqLockWait(ctx) {
			s.a.log.Info("settle: 질문 도구 일의 잠금을 못 쥐었다 - 쥔 쪽 · 다음 Stop 이 잇는다", "event", "ask.tool", "shape", "busy")
			return
		}
	}
}

// askqLockWait 는 처리 잠금을 다시 쥐기 전의 기다림이다(기한이 먼저 오면 거짓). 시험이 바꿔 끼운다.
var askqLockWait = func(ctx context.Context) bool {
	t := time.NewTimer(askqLockPoll)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}

// runAskq 는 질문 기록 하나를 처리한다(잠금 l 안): 질문마다 카드를 열고(이미 열었으면 그대로), 앞 카드를 대체하고(askqSupersede), 답이
// 있으면 적는다 - 이 순서다(아래 본문의 까닭). 상태는 단계마다 적는다(잠금을 잃었으면 적지 않고 멈춘다). 서버가 질문 도구 꼴을 모르면(옛
// 서버) 기록을 지운다. late 면 기기 훑기의 몫이다(sweepAskq - 세션은 적어 둔 행, 대체 없음). 이 실행의 일이 아니면(askqOurs) 아무것도 안
// 한다. 이 실행의 일로 처리했으면 참이다.
func (s *settler) runAskq(ctx context.Context, d *privDir, cc, id string, l *turnLock, late bool) bool {
	var rec askqRecord
	if readTurnJSON(d, askqPrefix+id+".json", &rec) != nil {
		return false
	}
	var st askqState
	if err := readTurnJSON(d, askqPrefix+id+askqStateSuffix, &st); err != nil && !errors.Is(err, os.ErrNotExist) {
		return false // 상태를 못 읽으면 보낸 본문을 모른다 - 같은 바이트로 못 보낸다
	}
	if st.Done || !askqOurs(d, id, cc, s.endpoint, rec, st, late, s.now()) {
		return false
	}
	for len(st.Items) < len(rec.Questions) {
		st.Items = append(st.Items, askqItemState{})
	}
	save := func() bool {
		st.V = turnRecordV
		return l.held() && writeTurnJSON(d, askqPrefix+id+askqStateSuffix, st) == nil
	}
	if !s.caps.askTool() { // 지금 서버가 질문 도구 꼴을 모른다(옛 서버로 내림)
		if !slices.ContainsFunc(st.Items, func(is askqItemState) bool { return is.Card != "" }) {
			_ = d.remove(askqPrefix + id + ".json") // 연 카드가 없다 - 기록을 걷는다
			s.a.log.Info("settle: 서버가 질문 도구 꼴을 모른다 - 질문 기록을 걷었다", "event", "ask.tool", "shape", "nocap")
			return true
		}
		// 앞서 연 카드가 있다 - 기록(카드와 답의 짝)을 지우지 않고 남은 질문을 표지 없음으로 끝낸다(카드는 사람 차례로 남는다).
		for i := range st.Items {
			if !st.Items[i].Done {
				st.Items[i].Done, st.Items[i].Result = true, askqNoCap
			}
		}
		st.Done = true
		if save() {
			s.a.log.Info("settle: 서버가 질문 도구 꼴을 모른다 - 연 카드를 두고 끝냈다", "event", "ask.tool", "shape", "nocap")
		}
		return true
	}
	var session string
	if late {
		session = st.Session // askqOurs 의 late 가 있음을 쟀다
		// 물음 스냅숏(askSnapshot)이 이 대화의 세션 행으로 읽는다(openSession 과 같은 자리) - 훑기는 여러 대화를 잇달아 하니 끝나면 되돌린다.
		prev := s.a.cli.Session
		s.a.cli.Session = session
		defer func() { s.a.cli.Session = prev }()
	} else {
		var ok bool
		if session, ok = s.openSession(ctx, cc); !ok {
			if st.missSweep() {
				_ = save()
			}
			return true
		}
		st.Session = session
	}
	// 카드를 먼저 다 열고 → 앞 카드를 대체하고 → 답을 적는다. 답(고르기)은 같은 Tx 에서 새 카드를 닫으므로, 답 뒤의 대체는 새 카드를 열린
	// 물음에서 못 봐(stillSuperseded) 앞 카드를 남긴다 - Pre 가 카드를 못 열어 Post 자식이 열고 바로 답하는 길 · Pre 의 대체 스냅숏이 실패해
	// Post 자식이 다시 하는 길이 그렇다.
	for i, it := range rec.Questions {
		if ctx.Err() != nil {
			return true
		}
		is := &st.Items[i]
		if is.Done || is.Card != "" {
			continue
		}
		in, why := askqDecision(it)
		if why != "" {
			is.Done, is.Result = true, why
			continue
		}
		card, out := s.openAskCard(ctx, session, rec, i, it, in)
		switch out {
		case cardRetry:
			continue
		case cardDropped:
			is.Done, is.Result = true, askqRefused
		default:
			is.Card = card
		}
		if !save() {
			return true
		}
	}
	if !late && st.sweepDue() && ctx.Err() == nil {
		// 답이 기다리는 질문이 있으면 대체는 하위 기한 안에서만 한다(askqAnswerReserve) - 넘으면 못 한 시도로 세고 답으로 넘어간다.
		answers := false
		for i, it := range rec.Questions {
			if is := st.Items[i]; !is.Done && is.Card != "" && it.Answer != nil {
				answers = true
			}
		}
		sctx, cancel := askqSweepContext(ctx, answers)
		swept := s.askqSupersede(sctx, d, cc, session, rec, &st)
		cancel()
		if !swept {
			// 스냅숏을 못 읽었거나 닫기가 (하위) 기한에 잘렸다 - 못 한 시도로 센다. askqSweepTries 에 안 닿았으면 할 일로 남아(askqWork) 다음
			// 자식이 다시 한다(닫힌 앞 카드는 다음 스냅숏에 안 보여 다시 닫지 않는다).
			st.missSweep()
		} else {
			st.Swept = true
		}
		if !save() {
			return true
		}
	}
	// 보드 · 다른 대화가 먼저 고른 카드면 서버가 엇갈림으로 남겼다 - 채팅 답 정산과 같은 한 줄을 다음 UPS 가 대화에 알린다(카드마다 줄 파일
	// 하나 - noteConflicts). 써졌는지 모름이 정해졌으면 그 즉시 「연결할 카드 미확인」 표지를 남긴다(askqWriteUnlinked -
	// 보존 기한까지 기다리지 않는다).
	var conflicts turnSettled
	defer func() {
		s.noteConflicts(d, rec.AnswerSeq, conflicts)
		if l.held() {
			_ = askqWriteUnlinked(d, rec, st, unlinkedUnknown, s.now())
		}
	}()
	for i, it := range rec.Questions {
		if ctx.Err() != nil {
			return true
		}
		is := &st.Items[i]
		if is.Done || is.Card == "" || it.Answer == nil {
			continue
		}
		s.answerAskq(ctx, d, rec, i, it, is, session)
		if is.Result == askqWritten && is.Outcome == service.OutcomeConflict {
			conflicts.Targets = append(conflicts.Targets, settledTarget{Project: rec.Project, Item: is.Card, Outcome: is.Outcome})
		}
		if !save() {
			return true
		}
	}
	st.Done = !slices.ContainsFunc(st.Items, func(is askqItemState) bool { return !is.Done })
	if save() && st.Done {
		s.a.log.Info("settle: 질문 도구 일을 끝냈다", "event", "ask.tool", "shape", "done", "targets", len(st.Items))
	}
	return true
}

// askqUnreached 는 서버에 못 닿은 자식(능력 표지를 못 읽음)의 몫이다: 대화 cc 의 질문 기록 ids 가운데 이 실행의 일(askqOurs)이고 앞 카드 대체가
// 할 일인 것을 못 한 시도로 센다(askqState 의 ★ - 원장에는 아무것도 안 쓴다). 처리 잠금을 남이 쥐었으면 그 기록은 건너뛴다(쥔 쪽이 한다).
func (s *settler) askqUnreached(d *privDir, cc string, ids []string) {
	for _, id := range ids {
		if !askqIDShape.MatchString(id) {
			continue
		}
		l, ok := takeTurnLock(d, askqPrefix+id, s.now())
		if !ok {
			continue
		}
		var rec askqRecord
		var st askqState
		if readTurnJSON(d, askqPrefix+id+".json", &rec) == nil && readTurnJSON(d, askqPrefix+id+askqStateSuffix, &st) == nil && !st.Done &&
			askqOurs(d, id, cc, s.endpoint, rec, st, false, s.now()) && st.missSweep() && l.held() {
			_ = writeTurnJSON(d, askqPrefix+id+askqStateSuffix, st)
		}
		l.release()
	}
}

// askqSupersede 는 이 호출이 연 질문 도구 카드가 대체할 앞 카드를 닫는다(채팅 결정 꼴 카드의 대체와 같은 규칙 · 같은 닫기 -
// stopSupersede.collect · supersedeAsks): 같은 대화가 같은 질문을 다시 물었는데(Esc 취소 · 거절 뒤 되물음) 앞 호출의 카드가 답 없이 열려
// 있으면 사람이 볼 물음은 새 카드 하나다 - 두지 않으면 되물을 때마다 카드가 쌓인다. 같은 질문은 서버가 낸 물음 지문(ask_hash - 제목 ·
// 질문 · 배경 · 보기)이 글자 그대로 같을 때만이다. 이 호출의 카드와, 이 기기 기록에 답이 적힌 앞 호출의 카드(Post 가 왔다 - 정산이 아직 안
// 닿았어도)는 닫지 않는다. 고른 답 · 후보가 서버에 닿은 카드는 서버가 거절한다(409 already_chosen). best-effort 다: 스냅숏을 읽었으면
// 해 본 것이다(참 - 닫기 실패는 다시 하지 않는다), 못 읽었거나 닫기가 기한에 잘렸으면 거짓(다음 자식이 다시 한다 - askqSweepTries 까지).
// 가림이 물음 재료를 바꾼 질문(Redacted)은 대체 재료가 아니다 - 메일 주소만 다른 두 질문이 가린 뒤 같은 지문이 된다. 같은 스냅숏으로 이
// 호출의 카드를 처음 본 차례 · 세대(askqSeen)를 st 에 적는다 - 도구 창이 떠 있는 동안의 값이다.
func (s *settler) askqSupersede(ctx context.Context, d *privDir, cc, session string, rec askqRecord, st *askqState) bool {
	asks := s.askSnapshot(ctx, cc)
	if asks == nil {
		return false
	}
	sup := stopSupersede{session: session, keep: askqAnswered(d, cc)}
	for i, it := range rec.Questions {
		sup.keep[askToolID(rec.CC, rec.ID, i)] = true
		if i >= len(st.Items) || st.Items[i].Card == "" {
			continue
		}
		st.Items[i].see(asks, rec.Project)
		in, why := askqDecision(it)
		if why != "" || it.Redacted {
			continue
		}
		// 물음 지문은 결정 칸 몫(제목 · 질문 · 배경 · 보기)으로 짓는다 - 「여럿 고름」 줄 같은 자유 본문은 지문 재료가 아니다(board.AskHash).
		title, _ := askqCardText(it, in)
		sup.collect(asks, rec.Project, askToolPrefix, st.Items[i].Card, func(seen string) string { return board.DecisionAskHashAs(seen, title, in) })
	}
	s.supersedeAsks(ctx, cc, sup)
	return ctx.Err() == nil
}

// see 는 카드를 처음 본 스냅숏 asks 의 차례 · 세대를 적는다(이미 적었거나 스냅숏에 안 보이면 그대로).
func (is *askqItemState) see(asks *service.NoticeAsks, project string) {
	if is.Seen != nil || is.Card == "" {
		return
	}
	if p, ok := askqCardIn(asks, project, is.Card); ok {
		is.Seen = &askqSeen{Turn: p.card.View.Turn, Mark: p.card.AskedMark}
	}
}

// askqAnswered 는 이 대화 폴더의 질문 기록 가운데 답이 적힌 질문의 카드 id 다(대체로 닫지 않는다 - 그 답이 정산을 기다린다).
func askqAnswered(d *privDir, cc string) map[string]bool {
	out := map[string]bool{}
	names, err := d.names()
	if err != nil {
		return out
	}
	for _, n := range names {
		id, ok := strings.CutPrefix(n, askqPrefix)
		if !ok || strings.HasSuffix(id, askqStateSuffix) {
			continue
		}
		if id, ok = strings.CutSuffix(id, ".json"); !ok || !askqIDShape.MatchString(id) {
			continue
		}
		var rec askqRecord
		if readTurnJSON(d, n, &rec) != nil || rec.ID != id {
			continue
		}
		for i, it := range rec.Questions {
			if it.Answer != nil {
				out[askToolID(cc, id, i)] = true
			}
		}
	}
	return out
}

// askqCardText 는 질문 하나의 카드 제목과 자유 본문이다(카드 열기 · 대체의 물음 지문이 같은 값을 쓴다): 제목은 질문 첫 줄, 본문은 여럿
// 고름이면 그 줄.
func askqCardText(it askqItem, in board.DecisionInput) (title, free string) {
	if it.Multi {
		free = board.MultiChoiceLine
	}
	return clip(firstLine(in.Question, ""), 120), free
}

// openAskCard 는 질문 i 의 결정 카드를 연다(POST /items/card, 꼬리표 src:ask-tool, 결정 칸 origin: tool - 사람 차례는 서버가 들인다).
// 카드 id 는 이 호출 · 질문의 것이라 그 id 의 카드가 이미 있으면(409 duplicate · 재생) 이 질문의 카드다(Pre 자식이 열었고 Post 복구가 다시
// 보냄). 결과는 openCard 와 같은 셋이다.
func (s *settler) openAskCard(ctx context.Context, session string, rec askqRecord, i int, it askqItem, in board.DecisionInput) (string, int) {
	id := askToolID(rec.CC, rec.ID, i)
	title, body := askqCardText(it, in)
	res, err := s.a.cli.Write(ctx, "add", "/api/v1/items", addReq{Project: rec.Project, SessionID: session, ID: id,
		Title: title, Body: body, Labels: []string{board.SrcAskTool}, Decision: &in})
	var ae *APIError
	switch {
	case err == nil && res.Sent:
		s.a.log.Info("settle: 질문 도구 카드를 열었다", "event", "ask.tool.card", "shape", "tool")
		return id, cardOpened
	case err == nil, !errors.As(err, &ae), ae.Status >= 500:
		s.a.log.Warn("settle: 질문 도구 카드 열기 결과를 모른다", "reason", diagCode(apiCode(err)))
		return id, cardRetry
	case ae.Status == http.StatusConflict && ae.Code == "duplicate":
		return id, cardOpened
	}
	s.a.log.Warn("settle: 질문 도구 카드를 못 열었다", "reason", diagCode(ae.Code))
	return "", cardDropped
}

// askqKey 는 질문 i 의 답 쓰기 멱등 키다: (대화, tool_use_id, 질문 순번, 동작) - 누가 몇 번 보내도 같은 키다.
func askqKey(cc, id string, i int, action string) string {
	h := sha256.New()
	for _, v := range []string{cc, id, strconv.Itoa(i), action} {
		h.Write([]byte(strconv.Itoa(len(v)) + ":" + v + "\x00"))
	}
	return "fd-askq-" + hex.EncodeToString(h.Sum(nil))[:32]
}

// answerAskq 는 질문 i 의 답을 그 카드에 적는다(is 를 고친다 - 저장은 부르는 쪽). 첫 본문은 상태에 적은 뒤 보내고, 재시도는 같은 키 ·
// 같은 바이트다(정산과 같은 규율). 결과 모름(미도달 · 5xx · 스냅숏 · 카드를 못 읽음)은 끝내지 않고 둔다 - 시도 settleTriesMax 번까지.
func (s *settler) answerAskq(ctx context.Context, d *privDir, rec askqRecord, i int, it askqItem, is *askqItemState, session string) {
	if is.Body == nil {
		act, card, result := s.askqAct(ctx, rec, i, it, is)
		switch {
		case result == "": // 결과 모름 - 다음 자식
			is.Tries++
			if is.Tries >= settleTriesMax {
				is.Done, is.Result = true, askqUnknown
			}
			return
		case act == nil:
			is.Done, is.Result = true, result
			return
		}
		r := settledTarget{Project: act.t.Project, Item: act.t.Item, Action: act.action}
		body, built, status := s.actBodyOf(ctx, card, *act, actBinding{Quote: it.quote(),
			Session: session, SessionCC: rec.CC, Seq: turnSeqNum(rec.AnswerSeq)}, &r)
		if !built {
			if status == 0 || status >= 500 {
				is.Tries++
				if is.Tries >= settleTriesMax {
					is.Done, is.Result = true, askqUnknown
				}
				return
			}
			is.Done, is.Result = true, askqRefused
			return
		}
		is.Body, is.Key, is.Sent = &body, askqKey(rec.CC, rec.ID, i, act.action), true
		if !s.saveAskqBody(d, rec.ID, i, is) {
			is.Body, is.Key, is.Sent = nil, "", false // 본문을 못 적으면 보내지 않는다(재시도가 같은 바이트를 못 낸다)
			return
		}
		is.Sent = false // 이번이 첫 보냄이다(디스크에는 보내기 전에 「보냄」으로 적었다 - 응답을 잃고 죽은 뒤의 재시도가 그것을 읽는다)
	} else if is.Tries > 0 && is.Tries >= settleTriesMax {
		is.Done, is.Result = true, askqUnknown
		return
	}
	sent := is.Sent // 앞서 이 본문을 보냈다(같은 키 재시도) - 그 뒤 403 은 써졌는지 모름이다
	is.Sent = true
	is.Tries++
	r := settledTarget{}
	status := s.postAct(ctx, is.Card, *is.Body, is.Key, &r)
	switch {
	case status == 0 || status >= 500:
		if is.Tries >= settleTriesMax {
			is.Done, is.Result = true, askqUnknown
		}
	case status == http.StatusOK:
		is.Done, is.Result, is.Outcome = true, askqWritten, r.Outcome
		s.a.log.Info("settle: 질문 도구 답을 적었다", "event", "ask.tool.answer", "result", r.Outcome)
	case status == http.StatusForbidden && sent:
		is.Done, is.Result = true, askqUnknown
	case status == http.StatusForbidden:
		is.Done, is.Result = true, askqForbidden
		_ = setTurnOff(d, "chat", "403 "+diagCode(r.Code), s.now())
	case status == http.StatusConflict:
		is.Done, is.Result = true, askqStale
	default:
		is.Done, is.Result = true, askqRefused
	}
}

// saveAskqBody 는 보내기 전에 첫 본문을 상태 파일에 적는다(다른 질문의 상태는 지금 디스크 값 그대로 두고 이 질문 몫만 - 부르는 쪽의
// 상태가 아직 안 적은 칸이 있어도 이 질문의 본문은 보내기 전에 남는다).
func (s *settler) saveAskqBody(d *privDir, id string, i int, is *askqItemState) bool {
	var st askqState
	if err := readTurnJSON(d, askqPrefix+id+askqStateSuffix, &st); err != nil && !errors.Is(err, os.ErrNotExist) {
		return false
	}
	for len(st.Items) <= i {
		st.Items = append(st.Items, askqItemState{})
	}
	st.V, st.Items[i] = turnRecordV, *is
	return writeTurnJSON(d, askqPrefix+id+askqStateSuffix, st) == nil
}

// askqAct 는 질문 i 의 답으로 보낼 동작과 그 스냅숏 카드다(is 는 그 질문의 처리 상태 - 처음 본 차례 · 세대를 적는다). 결과는 셋: 동작(보낼
// 것), 동작 없음과 끝 까닭(쓰기 0), 빈 까닭(결과 모름 - 스냅숏을 못 읽음 · 목록 상한에 잘려 안 보임).
//
//   - 카드는 열린 물음 · 대기열 인수 후보 · 최근 고름(보드 · 다른 대화가 먼저 골라 닫힌 카드)에서 찾는다 - 최근 고름의 카드에 보낸 답은
//     서버가 엇갈림(conflict)으로 남긴다(보드 [정정]의 재료). 세 목록 어디에도 없고 잘림도 없을 때만 gone 이다 - 그것도 기록의 처음 번호
//     (카드를 연 가장 이른 때) 뒤 최근 고름 창 안일 때만이고, 창을 넘었으면 unknown(써졌는지 모름 - 표지)이다.
//   - 도구가 보여 준 물음이 지금 카드의 물음이어야 한다(askqShown): 물음 지문은 질문 기록으로 다시 지은 값, 차례 · 세대는 처음 본 값
//     (askqSeen)과 같아야 한다. 다르면 changed(쓰기 0) - 도구 창이 떠 있는 동안 카드의 질문 · 설명이 고쳐졌거나 다시 물었다.
//   - 가를 수 없는 답(Ambiguous)은 ambiguous(쓰기 0).
//   - 구조화된 답(보기 이름 - 여럿은 보기마다): choose · interp tool. 제시 근거가 필요 없다 - 질문 도구가 곧 사람이 본 것이다.
//   - 「Other」 자유 글: 채팅 답 규칙(judge.MatchChatAnswer). 스냅숏 · 제시 기록을 이 카드 하나로 좁힌다 - 제시 근거는 이 질문 하나다.
func (s *settler) askqAct(ctx context.Context, rec askqRecord, i int, it askqItem, is *askqItemState) (*chatAct, service.AskCard, string) {
	ans := strings.TrimSpace(*it.Answer)
	switch {
	case ans == "":
		return nil, service.AskCard{}, askqEmpty
	case it.Ambiguous:
		return nil, service.AskCard{}, askqAmbiguous
	}
	asks := s.askSnapshot(ctx, rec.CC)
	if asks == nil {
		return nil, service.AskCard{}, ""
	}
	p, found := askqCardIn(asks, rec.Project, is.Card)
	switch {
	case !found && (asks.OpenTruncated || asks.QueueTruncated || asks.RecentTruncated):
		return nil, service.AskCard{}, "" // 안 보임 ≠ 없음 - 다음에
	case !found && s.now().Sub(turnSeqTime(rec.Seq)) >= judge.AskChosenWindow:
		// 카드를 연 가장 이른 때(기록의 처음 번호 - Pre) 뒤 최근 고름 창이 지났다 - 보드는 카드가 열린 순간부터 고를 수 있고, 그 고름은 그
		// 고른 때부터 창을 센다. 답 번호(도구가 답을 낸 때)로 재면 Pre 직후 보드가 고르고 도구 답이 하루 넘어 온 카드가 최근 고름에서 빠진
		// 것을 「닫힘」(gone)으로 조용히 끝낸다. 「없음」이 닫힘인지 창 밖인지 못 가른다(써졌는지 모름 → 표지).
		return nil, service.AskCard{}, askqUnknown
	case !found:
		return nil, service.AskCard{}, askqGone
	}
	card := p.card
	is.see(asks, rec.Project)
	if !askqShown(it, card, *is.Seen) {
		return nil, service.AskCard{}, askqChanged
	}
	t := judge.ChatTarget{Project: card.Project, Item: card.Item, AskedTurn: card.AskedTurn, AskedMark: card.AskedMark, OptsHash: card.OptsHash,
		Queue: p.queue}
	if picked, ok := it.pickedNames(); ok {
		act := chatAct{t: t, action: board.ActChoose, interp: judge.InterpTool}
		if it.Multi {
			act.choices = picked
		} else {
			act.t.Choice = picked[0]
		}
		return &act, card, askqWritten
	}
	if it.Masked {
		// 가림이 바꾼 자유 글은 보기와 맞대지 않는다 - 「token zzz」가 가려 「token •••」가 되면 가린 보기 「token reset」과 같아 보인다.
		return nil, service.AskCard{}, askqNone
	}
	one := &service.NoticeAsks{ForCC: service.AsksForCCOK}
	switch {
	case p.recent != nil:
		one.RecentChosen = []service.AskChosen{*p.recent}
	case p.queue:
		one.QueueTakeable = []service.AskCard{card}
	default:
		one.Open = []service.AskCard{card}
	}
	pr := judge.Presented{Known: true, Cards: []judge.PresentedCard{{Project: card.Project, Item: card.Item, AskedTurn: card.AskedTurn,
		AskedMark: card.AskedMark, OptsHash: card.OptsHash}}}
	m := judge.MatchChatAnswer(judge.ChatPrompt{Text: *it.Answer, Origin: judge.OriginHuman, Human: rec.Human, CC: rec.CC, Seq: rec.AnswerSeq},
		service.ChatAsksOf(one), pr)
	for _, a := range actsOf(m) {
		// 확정 · 정정만 적는다 - 후보는 확인 줄이 다음 응답에 실려야 굳는데 도구의 답은 그 줄이 대화에 안 보여 후보가 매달린다.
		if a.t.Project == card.Project && a.t.Item == card.Item && (a.action == board.ActChoose || a.action == board.ActCorrect) {
			return &a, card, askqWritten
		}
	}
	return nil, service.AskCard{}, askqNone
}

// askqShown 은 스냅숏 카드 card 의 물음이 도구가 보여 준 물음(질문 기록 it)이고 차례 · 세대가 처음 본 값 seen 인가다: 물음 지문을 기록의
// 결정 칸으로 서버와 같은 함수(board.DecisionAskHashAs - 대체의 물음 지문과 같은 재료, 제목 · 질문 · 배경 · 보기마다 이름 · 설명이라 보기
// 지문을 덮는다)로 다시 지어 맞댄다. 순수 함수다.
func askqShown(it askqItem, card service.AskCard, seen askqSeen) bool {
	in, why := askqDecision(it)
	if why != "" {
		return false
	}
	title, _ := askqCardText(it, in)
	return card.View.Turn == seen.Turn && card.AskedMark == seen.Mark && card.AskHash == board.DecisionAskHashAs(card.AskHash, title, in)
}

// askqPlace 는 스냅숏에서 찾은 질문 도구 카드와 그 자리다(대기열 인수 후보 · 최근 고름 - 둘 다 아니면 열린 물음).
type askqPlace struct {
	card   service.AskCard
	queue  bool
	recent *service.AskChosen
}

// askqCardIn 은 스냅숏 asks 에서 카드 (project, item) 이다(열린 물음 - 이 대화가 물은 차례, 대기열 인수 후보, 최근 고름 순).
func askqCardIn(asks *service.NoticeAsks, project, item string) (askqPlace, bool) {
	for _, c := range asks.Open {
		if c.Project == project && c.Item == item {
			return askqPlace{card: c}, true
		}
	}
	for _, c := range asks.QueueTakeable {
		if c.Project == project && c.Item == item {
			return askqPlace{card: c, queue: true}, true
		}
	}
	for _, c := range asks.RecentChosen {
		if c.Project == project && c.Item == item {
			return askqPlace{card: c.AskCard, recent: &c}, true
		}
	}
	return askqPlace{}, false
}
