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
// ★ 질문별 갈래: 보기 둘이 긍정 · 부정이면(judge.YesNoOptions) 카드가 아니라 예/아니오 표지(R3 의 로컬 ask.json 길 - 서버 와이어 없음)이고
//   Post 의 답이 그 표지를 지운다. 보기 2~9 의 고르는 질문은 결정 카드다 - 추천을 지어내지 않는다(결정 칸의 출처 꼴 origin: tool, 서버가
//   추천 절을 「추천 없음(질문 도구)」으로 짓는다). 여럿 고름(multiSelect)은 본문 「여럿 고름」 줄 + /act 의 choices.
// ★ 카드 id 는 (대화, tool_use_id, 질문 순번)의 해시다(askToolID): Pre 자식과 Post 복구 자식이 같은 카드를 가리키고, 그 id 의 카드가 이미
//   있으면(409 duplicate) 이 호출의 카드다.
// ★ 답: 도구가 준 문자열이 보기 이름이면(여럿은 「, 」로 이은 것을 보기마다 가른다) 구조화된 답 - 제시 근거 없이 확정한다(질문 도구가 곧
//   사람이 본 것이다). 보기 이름이 아니면 「Other」 자유 글이다 - 채팅 답 규칙(judge.MatchChatAnswer)으로 재되 제시 근거는 이 질문
//   하나다(맞힐 카드도 이 카드 하나). 답 없이 끝났으면(Esc 취소 - Post 가 안 온다) 카드는 사람 차례로 남는다(보드 답은 전달 길로).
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

// askqItem 은 질문 기록의 질문 하나다(모두 가린 글). Answer 는 Post 가 준 답(nil 이면 아직 답 없음).
type askqItem struct {
	Question string       `json:"question"`
	Header   string       `json:"header,omitempty"`
	Options  []askqOption `json:"options"`
	Multi    bool         `json:"multi,omitempty"`
	Answer   *string      `json:"answer,omitempty"`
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

// askqItemState 는 질문 하나의 처리 상태다. Card 는 연 카드 id, Body 는 처음 보낸 /act 본문(재시도는 같은 바이트), Tries 는 /act 시도 수,
// Done 이면 끝(Result 는 까닭 - 로그 · 시험), Outcome 은 /act 의 결과.
type askqItemState struct {
	Card    string  `json:"card,omitempty"`
	Body    *actReq `json:"body,omitempty"`
	Key     string  `json:"key,omitempty"`
	Tries   int     `json:"tries,omitempty"`
	Done    bool    `json:"done,omitempty"`
	Result  string  `json:"result,omitempty"`
	Outcome string  `json:"outcome,omitempty"`
}

// askqState 는 처리 상태다(자식만 쓴다).
type askqState struct {
	V     int             `json:"v"`
	Items []askqItemState `json:"items"`
	Done  bool            `json:"done,omitempty"`
}

// 질문 하나의 끝 까닭(askqItemState.Result).
const (
	askqYesNo     = "yesno"     // 예/아니오 꼴 - 카드 아님(표지)
	askqInvalid   = "invalid"   // 결정 칸으로 못 옮김(보기 수 · 이름 꼴 · 글 칸 꼴) - 카드 아님
	askqRefused   = "refused"   // 서버가 카드 열기 · 답을 거절했다(4xx)
	askqWritten   = "written"   // 답을 적었다
	askqNone      = "none"      // Other 자유 글이 이 질문의 답으로 안 읽힌다(쓰기 0)
	askqGone      = "gone"      // 카드가 이 대화의 열린 물음에 없다(보드에서 먼저 답함 · 닫힘)
	askqStale     = "stale"     // 서버가 낡은 답으로 거절했다(409)
	askqForbidden = "forbidden" // 서버가 이 대화의 채팅 답을 거절했다(403 - 그 대화의 채팅 답을 끈다)
	askqUnknown   = "unknown"   // 써졌는지 모른다(한 번 보낸 같은 키 재시도의 403 · 시도 상한)
	askqEmpty     = "empty"     // 빈 답
)

// askToolID 는 질문 도구 카드 id 다: ask-tool-<hash(cc, tool_use_id, 질문 순번) 앞 12자>. 순수 함수다.
func askToolID(cc, toolUseID string, i int) string {
	sum := sha256.Sum256([]byte(cc + "\x00" + toolUseID + "\x00" + strconv.Itoa(i)))
	return askToolPrefix + hex.EncodeToString(sum[:])[:askToolIDHex]
}

// askqRedact 는 도구 입력의 질문을 가린 질문 기록 꼴로 옮긴다(원장 · 디스크에 원값을 안 남긴다 - 같은 글은 같게 가려진다).
func askqRedact(q askqQuestion) askqItem {
	it := askqItem{Question: auth.RedactSecrets(q.Question), Header: auth.RedactSecrets(q.Header), Multi: q.MultiSelect}
	for _, o := range q.Options {
		it.Options = append(it.Options, askqOption{Label: auth.RedactSecrets(o.Label), Description: auth.RedactSecrets(o.Description)})
	}
	return it
}

// optionNames 는 질문의 보기 이름이다(라벨 앞뒤 공백 · 끝 「(추천)」을 뗀 것 - 카드 보기 이름과 같은 값).
func (it askqItem) optionNames() []string {
	out := make([]string, 0, len(it.Options))
	for _, o := range it.Options {
		out = append(out, board.BareChoice(strings.TrimSpace(o.Label)))
	}
	return out
}

// yesNo 는 이 질문이 예/아니오 꼴인가다.
func (it askqItem) yesNo() bool { return judge.YesNoOptions(it.optionNames()) }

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
		if it.Multi && strings.Contains(name, board.ChoiceSep) {
			return board.DecisionInput{}, askqInvalid // 여럿 고른 답을 가를 수 없다(서버도 그 카드의 choices 를 거절한다)
		}
		in.Options = append(in.Options, board.OptionInput{Name: name, Body: body})
	}
	if len(board.CheckDecision(in)) > 0 {
		return board.DecisionInput{}, askqInvalid
	}
	return in, ""
}

// askqPicked 는 답 ans 가 고른 보기 이름이다(구조화된 답). 보기 이름이 아니면(하나라도) 거짓 - Other 자유 글이다. 여럿 고름은 「, 」로
// 이은 글을 보기마다 가른다(그 카드의 보기 이름에는 「, 」가 없다 - askqDecision). 순수 함수다.
func askqPicked(it askqItem, ans string) ([]string, bool) {
	names := it.optionNames()
	pieces := []string{ans}
	if it.Multi {
		pieces = strings.Split(ans, board.ChoiceSep)
	}
	var out []string
	for _, p := range pieces {
		n := board.BareChoice(strings.TrimSpace(p))
		if !slices.Contains(names, n) {
			return nil, false
		}
		if !slices.Contains(out, n) {
			out = append(out, n)
		}
	}
	return out, len(out) > 0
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
// 표지를 지운다(답이 났다 - 표지가 이 호출의 것일 때만).
func (a *App) askqAnswers(d *privDir, rec *askqRecord, in askqPayload, now time.Time) {
	answers := in.answers()
	got := false
	for i, q := range in.ToolInput.Questions {
		ans, ok := answers[q.Question]
		if !ok || i >= len(rec.Questions) {
			continue
		}
		v := auth.RedactSecrets(ans)
		rec.Questions[i].Answer = &v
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

// askqPending 는 이 대화에 남은 질문 도구 일(카드를 열 기록인데 처리가 안 끝남 - 기록이 turnScrapAge 안)의 tool_use_id 다(번호 순). Stop
// 자식이 잇는다(Pre · Post 자식이 결과 모름으로 놓은 일).
func askqPending(d *privDir, now time.Time) []string {
	names, err := d.names()
	if err != nil {
		return nil
	}
	var out []string
	for _, n := range names {
		id, ok := strings.CutPrefix(n, askqPrefix)
		if !ok || strings.HasSuffix(id, askqStateSuffix) {
			continue
		}
		if id, ok = strings.CutSuffix(id, ".json"); !ok || !askqIDShape.MatchString(id) {
			continue
		}
		fi, err := d.stat(n)
		if err != nil || now.Sub(fi.ModTime()) >= turnScrapAge {
			continue
		}
		var st askqState
		if readTurnJSON(d, askqPrefix+id+askqStateSuffix, &st) == nil && st.Done {
			continue
		}
		var rec askqRecord
		if readTurnJSON(d, n, &rec) != nil || rec.ID != id || !rec.Cards {
			continue
		}
		out = append(out, id)
	}
	sort.Strings(out)
	return out
}

// settleAskqs 는 Stop 자식의 몫이다: 이 대화의 남은 질문 도구 일을 잇는다(잠금을 남이 쥐었으면 그 일은 건너뛴다 - 쥔 쪽이 한다).
func (s *settler) settleAskqs(ctx context.Context, d *privDir, cc string) {
	for _, id := range askqPending(d, s.now()) {
		if ctx.Err() != nil {
			return
		}
		if l, ok := takeTurnLock(d, askqPrefix+id, s.now()); ok {
			s.runAskq(ctx, d, cc, id, l)
			l.release()
		}
	}
}

// settleAskq 는 Pre · Post 자식의 몫이다(runSettle --askq): 그 호출의 처리 잠금을 기다려 쥐고(Pre 자식이 카드를 여는 중에 Post 가 오면
// Post 자식이 그 뒤를 잇는다) 처리한다.
func (s *settler) settleAskq(ctx context.Context, d *privDir, cc, id string) {
	for {
		if l, ok := takeTurnLock(d, askqPrefix+id, s.now()); ok {
			s.runAskq(ctx, d, cc, id, l)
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

// runAskq 는 질문 기록 하나를 처리한다(잠금 l 안): 질문마다 카드를 열고(이미 열었으면 그대로), 답이 있으면 적는다. 상태는 단계마다 적는다
// (잠금을 잃었으면 적지 않고 멈춘다). 서버가 질문 도구 꼴을 모르면(옛 서버) 기록을 지운다.
func (s *settler) runAskq(ctx context.Context, d *privDir, cc, id string, l *turnLock) {
	var rec askqRecord
	if readTurnJSON(d, askqPrefix+id+".json", &rec) != nil || rec.ID != id || rec.CC != cc || rec.Endpoint != s.endpoint || !rec.Cards {
		return
	}
	if !s.caps.askTool() {
		_ = d.remove(askqPrefix + id + ".json") // 지금 서버가 질문 도구 꼴을 모른다(옛 서버로 내림) - 열 카드가 없다
		s.a.log.Info("settle: 서버가 질문 도구 꼴을 모른다 - 질문 기록을 걷었다", "event", "ask.tool", "shape", "nocap")
		return
	}
	if !s.chatOn(d) {
		return
	}
	var st askqState
	if err := readTurnJSON(d, askqPrefix+id+askqStateSuffix, &st); err != nil && !errors.Is(err, os.ErrNotExist) {
		return // 상태를 못 읽으면 보낸 본문을 모른다 - 같은 바이트로 못 보낸다
	}
	if st.Done {
		return
	}
	for len(st.Items) < len(rec.Questions) {
		st.Items = append(st.Items, askqItemState{})
	}
	save := func() bool {
		st.V = turnRecordV
		return l.held() && writeTurnJSON(d, askqPrefix+id+askqStateSuffix, st) == nil
	}
	session, ok := s.openSession(ctx, cc)
	if !ok {
		return
	}
	for i, it := range rec.Questions {
		if ctx.Err() != nil {
			return
		}
		is := &st.Items[i]
		if is.Done {
			continue
		}
		in, why := askqDecision(it)
		if why != "" {
			is.Done, is.Result = true, why
			continue
		}
		if is.Card == "" {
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
				return
			}
		}
		if is.Done || it.Answer == nil {
			continue
		}
		s.answerAskq(ctx, d, rec, i, it, is, session)
		if !save() {
			return
		}
	}
	st.Done = !slices.ContainsFunc(st.Items, func(is askqItemState) bool { return !is.Done })
	if save() && st.Done {
		s.a.log.Info("settle: 질문 도구 일을 끝냈다", "event", "ask.tool", "shape", "done", "targets", len(st.Items))
	}
}

// openAskCard 는 질문 i 의 결정 카드를 연다(POST /items/card, 꼬리표 src:ask-tool, 결정 칸 origin: tool - 사람 차례는 서버가 들인다).
// 카드 id 는 이 호출 · 질문의 것이라 그 id 의 카드가 이미 있으면(409 duplicate · 재생) 이 질문의 카드다(Pre 자식이 열었고 Post 복구가 다시
// 보냄). 결과는 openCard 와 같은 셋이다.
func (s *settler) openAskCard(ctx context.Context, session string, rec askqRecord, i int, it askqItem, in board.DecisionInput) (string, int) {
	id := askToolID(rec.CC, rec.ID, i)
	body := ""
	if it.Multi {
		body = board.MultiChoiceLine
	}
	res, err := s.a.cli.Write(ctx, "add", "/api/v1/items", addReq{Project: rec.Project, SessionID: session, ID: id,
		Title: clip(firstLine(in.Question, ""), 120), Body: body, Labels: []string{board.SrcAskTool}, Decision: &in})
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
		act, card, result := s.askqAct(ctx, rec, i, it, is.Card)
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
		body, built, status := s.actBodyOf(ctx, card, *act, actBinding{Quote: judge.QuoteSnippet(*it.Answer, judge.Span{}, judge.QuoteRunes),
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
		is.Body, is.Key = &body, askqKey(rec.CC, rec.ID, i, act.action)
		if !s.saveAskqBody(d, rec.ID, i, is) {
			is.Body, is.Key = nil, "" // 본문을 못 적으면 보내지 않는다(재시도가 같은 바이트를 못 낸다)
			return
		}
	} else if is.Tries > 0 && is.Tries >= settleTriesMax {
		is.Done, is.Result = true, askqUnknown
		return
	}
	sent := is.Tries > 0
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

// askqAct 는 질문 i 의 답으로 보낼 동작과 그 스냅숏 카드다. 결과는 셋: 동작(보낼 것), 동작 없음과 끝 까닭(쓰기 0), 빈 까닭(결과 모름 -
// 스냅숏을 못 읽음 · 열린 물음 상한에 잘려 안 보임).
//
//   - 구조화된 답(보기 이름 - 여럿은 보기마다): choose · interp tool. 제시 근거가 필요 없다 - 질문 도구가 곧 사람이 본 것이다.
//   - 「Other」 자유 글: 채팅 답 규칙(judge.MatchChatAnswer). 스냅숏 · 제시 기록을 이 카드 하나로 좁힌다 - 제시 근거는 이 질문 하나다.
func (s *settler) askqAct(ctx context.Context, rec askqRecord, i int, it askqItem, item string) (*chatAct, service.AskCard, string) {
	ans := strings.TrimSpace(*it.Answer)
	if ans == "" {
		return nil, service.AskCard{}, askqEmpty
	}
	asks := s.askSnapshot(ctx, rec.CC)
	if asks == nil {
		return nil, service.AskCard{}, ""
	}
	card, queue, found := askqCardIn(asks, rec.Project, item)
	switch {
	case !found && (asks.OpenTruncated || asks.QueueTruncated):
		return nil, service.AskCard{}, "" // 안 보임 ≠ 없음 - 다음에
	case !found:
		return nil, service.AskCard{}, askqGone
	}
	t := judge.ChatTarget{Project: card.Project, Item: card.Item, AskedTurn: card.AskedTurn, AskedMark: card.AskedMark, OptsHash: card.OptsHash,
		Queue: queue}
	if picked, ok := askqPicked(it, ans); ok {
		act := chatAct{t: t, action: board.ActChoose, interp: judge.InterpTool}
		if it.Multi {
			act.choices = picked
		} else {
			act.t.Choice = picked[0]
		}
		return &act, card, askqWritten
	}
	one := &service.NoticeAsks{ForCC: service.AsksForCCOK}
	if queue {
		one.QueueTakeable = []service.AskCard{card}
	} else {
		one.Open = []service.AskCard{card}
	}
	pr := judge.Presented{Known: true, Cards: []judge.PresentedCard{{Project: card.Project, Item: card.Item, AskedTurn: card.AskedTurn,
		AskedMark: card.AskedMark, OptsHash: card.OptsHash}}}
	m := judge.MatchChatAnswer(judge.ChatPrompt{Text: *it.Answer, Origin: judge.OriginHuman, Human: rec.Human, CC: rec.CC, Seq: rec.AnswerSeq},
		service.ChatAsksOf(one), pr)
	for _, a := range actsOf(m) {
		if a.t.Project == card.Project && a.t.Item == card.Item {
			return &a, card, askqWritten
		}
	}
	return nil, service.AskCard{}, askqNone
}

// askqCardIn 은 스냅숏 asks 에서 카드 (project, item) 이다(열린 물음 - 이 대화가 물은 차례, 아니면 대기열 인수 후보).
func askqCardIn(asks *service.NoticeAsks, project, item string) (service.AskCard, bool, bool) {
	for _, c := range asks.Open {
		if c.Project == project && c.Item == item {
			return c, false, true
		}
	}
	for _, c := range asks.QueueTakeable {
		if c.Project == project && c.Item == item {
			return c, true, true
		}
	}
	return service.AskCard{}, false, false
}
