package board

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"
)

// 카드 규약을 코드가 짓고 지킨다 - 결정 카드(질문 · 배경 · 보기 · 추천 · 선택:)와 규약 줄(미리보기 · 링크 · 커밋 · 사람)을 구조화 칸으로 받아
// 정본 본문을 짓고(Compose), 지은 본문을 보드 파서(parse)로 다시 읽어 요청한 것이 보이는지 맞댄다(Verify). 손으로 쓴 본문은 CheckBody 가
// 판정한다. 순수 함수만 둔다.
//
// ★ 보장하는 것은 **결과 형식**이다(누가 썼는지가 아니다 - 같은 바이트면 구별할 수 없다). 새로 생기거나 바뀌는 결정 덩이는 모두 Compose
// 가 지은 것이고, 손 꼴 결정은 지금 저장된 덩이를 바이트 그대로 다시 보내는 개정만 받는다(부르는 쪽 - service 의 판정 한 자리).
//
// ★ 읽기 판정(directivesOf · decisionOf)은 바꾸지 않는다. 여기의 쓰기 판정이 그 읽기와 같은 줄 경계(lineSpans) · 코드 덩이 문맥
// (fencedLines) · 규약 줄 해석(scanLines)을 쓴다 - 판정한 것과 보드가 그리는 것이 한 해석에서 나온다.

// DecisionInput 은 결정 카드의 구조화 칸이다. Origin 은 결정의 출처 꼴이다: 빈 글(사람 · 모델이 지은 결정 - 추천 필수)이거나
// DecisionOriginTool(질문 도구 AskUserQuestion 이 물은 결정 - 추천 · 판정자 없음, CheckDecisionOrigin 이 그 꼴을 받는 쓰기를 좁힌다).
type DecisionInput struct {
	Question   string         `json:"question"`
	Background string         `json:"background"`
	Options    []OptionInput  `json:"options"`
	Recommend  RecommendInput `json:"recommend"`
	Judges     []JudgeInput   `json:"judges,omitempty"`
	Origin     string         `json:"origin,omitempty"`
}

// DecisionOriginTool 은 질문 도구가 물은 결정의 출처 꼴이다. 질문 도구에는 추천이 없다 - 추천을 지어내지 않고 추천 절에
// ToolNoRecommend 한 줄을 짓는다(composeDecision). 이 꼴은 질문 도구 카드(꼬리표 SrcAskTool 을 단 새 카드)의 쓰기만 받는다 - 다른 결정
// 카드의 추천 필수를 풀지 않는다(CheckDecisionOrigin).
const DecisionOriginTool = "tool"

// ToolNoRecommend 는 질문 도구 결정의 추천 절 글이다(이 글 한 줄 · 추천 표지 보기 없음 · 판정자 없음이 질문 도구 꼴이다 - looseDecision).
const ToolNoRecommend = "추천 없음(질문 도구)"

// OptionInput 은 보기 하나다.
type OptionInput struct {
	Name string `json:"name"`
	Body string `json:"body"`
}

// RecommendInput 은 추천이다. Name 은 보기 이름 하나와 같아야 한다.
type RecommendInput struct {
	Name string `json:"name"`
	Why  string `json:"why"`
}

// JudgeInput 은 판정자 줄 하나다(`<judge>: <pick> - <why>`). JSON 칸 이름은 judge 다 - who 는 도구 스키마 감사가 막는 행위자 낱말이고, 이
// 칸은 행위자가 아니라 의견을 낸 판정자의 이름(글)이다.
type JudgeInput struct {
	Who  string `json:"judge"`
	Pick string `json:"pick"`
	Why  string `json:"why"`
}

// LinkInput 은 `링크: 이름 | url` 한 줄이다.
type LinkInput struct {
	Name string `json:"name"`
	URL  string `json:"url"`
}

// LinesInput 은 규약 줄 칸이다. 칸은 포인터다: nil = 이 키는 안 건드림(보존), 빈 배열 = 이 키 줄을 모두 지움. omitempty 는 nil 포인터만
// 뺀다 - 빈 배열은 `[]` 로 실린다(전송 중 생략과 지움이 합쳐지지 않는다).
type LinesInput struct {
	Preview *[]string    `json:"preview,omitempty"`
	Link    *[]LinkInput `json:"link,omitempty"`
	Commit  *[]string    `json:"commit,omitempty"`
	Human   *[]string    `json:"human,omitempty"`
}

// Empty 는 어느 키도 안 준 것이다.
func (l LinesInput) Empty() bool {
	return l.Preview == nil && l.Link == nil && l.Commit == nil && l.Human == nil
}

// CardFields 는 카드 쓰기의 구조화 칸 묶음이다. 둘 다 nil 이면 칸 없는 쓰기다.
type CardFields struct {
	Decision *DecisionInput `json:"decision,omitempty"`
	Lines    *LinesInput    `json:"lines,omitempty"`
}

// Empty 는 칸이 하나도 없는 것이다.
// lines 칸이 있어도 키가 하나도 없으면(`lines: {}`) 칸이 없는 것이다 - 바꿀 것이 없는 개정이 본문을 다시 짓지 않는다.
func (c CardFields) Empty() bool { return c.Decision == nil && (c.Lines == nil || c.Lines.Empty()) }

// Problem 은 규약 어긋남 하나다. Where 는 자리(「본문」 · 「decision.options[2].name」 …), Line 은 그 자리 안 줄 번호(1부터, 없으면 0), Text 는
// 어긋난 줄 글(ProblemTextRunes 룬까지 - 메아리 가림은 응답을 짓는 쪽이 한다), Why · Fix 는 까닭과 고친 꼴이다.
type Problem struct {
	Code  string `json:"code"`
	Where string `json:"where"`
	Line  int    `json:"line,omitempty"`
	Text  string `json:"text,omitempty"`
	Why   string `json:"why"`
	Fix   string `json:"fix"`
}

// 한도.
const (
	OptionsMin       = 2
	OptionsMax       = 9
	JudgesMax        = 6
	LinesPerKeyMax   = 32
	OptionNameRunes  = 80
	ProblemTextRunes = 80
)

// 하위 코드. 표는 board/README 「카드 본문 규약」 의 하위 코드 표와 같다.
const (
	CodeDecisionMissing      = "decision_missing"
	CodeDecisionOptionsCount = "decision_options_count"
	CodeDecisionOptionName   = "decision_option_name"
	CodeDecisionOptionDup    = "decision_option_dup"
	CodeDecisionOptionPrefix = "decision_option_prefix"
	CodeDecisionRecommend    = "decision_recommend"
	CodeDecisionJudge        = "decision_judge"
	CodeDecisionContentLine  = "decision_content_line"
	CodeDecisionContentFence = "decision_content_fence"
	CodeDecisionContentJudge = "decision_content_judge"
	CodeDecisionHandwritten  = "decision_handwritten"
	CodeDecisionTwice        = "decision_twice"
	CodeDecisionOrigin       = "decision_origin"
	CodeChoiceWithout        = "choice_without_decision"
	CodeChoiceTwice          = "choice_twice"
	CodeLinePreview          = "line_preview"
	CodeLineMediaValue       = "line_media_value"
	CodeLineMediaExt         = "line_media_ext"
	CodeLineLink             = "line_link"
	CodeLineCommit           = "line_commit"
	CodeLineHumanEmpty       = "line_human_empty"
	CodeLineLegacyOwner      = "line_legacy_owner"
	CodeLineValueNextLine    = "line_value_next_line"
	CodeLineNearMiss         = "line_near_miss"
	CodeLinesValue           = "lines_value"
	CodeLinesCount           = "lines_count"
	CodeFreeFenceOpen        = "free_fence_open"
	CodeVerify               = "verify_mismatch"
)

// codeText 는 하위 코드마다 까닭과 고친 꼴이다(한 표 - 판정 자리마다 문구를 다시 적지 않는다).
var codeText = map[string][2]string{
	CodeDecisionMissing:      {"질문 · 배경 · 보기 설명 · 추천 까닭은 비울 수 없다", "그 칸에 한 줄 이상 써라"},
	CodeDecisionOptionsCount: {fmt.Sprintf("보기는 %d~%d개다", OptionsMin, OptionsMax), "보기 수를 맞춰라"},
	CodeDecisionOptionName:   {fmt.Sprintf("보기 이름은 한 줄 · 앞뒤 공백 없음 · `|` 없음 · %d룬 이하 · 끝 `(추천)` 없음이다", OptionNameRunes), "이름을 한 줄로 줄이고 `|` · `(추천)` 을 빼라 - 추천은 recommend.name 이 표시한다"},
	CodeDecisionOptionDup:    {"보기 이름이 겹친다(끝 `(추천)` 을 뗀 꼴로 잰다)", "이름을 서로 다르게 지어라"},
	CodeDecisionOptionPrefix: {"한 보기 이름이 다른 이름의 앞머리다 - 판정자 줄이 어느 보기를 댔는지 갈리지 않는다", "앞머리가 겹치지 않게 지어라"},
	CodeDecisionRecommend:    {"추천 이름이 보기 이름 하나와 같아야 한다", "recommend.name 에 보기 이름 하나를 그대로 써라"},
	CodeDecisionJudge:        {fmt.Sprintf("판정자는 %d명까지 · who 는 Claude · Codex · Fable · Opus · astra(+덧말 30자) 한 줄 · pick 은 보기 이름 · why 는 비지 않은 한 줄이다", JudgesMax), "judges 칸을 고쳐라"},
	CodeDecisionContentLine:  {"글 칸의 줄이 결정 머리 · `## ` · `### ` · 규약 줄 · 비슷한 꼴로 읽힌다 - 보드가 그 줄을 다른 칸으로 그린다", "그 줄을 코드 덩이(```)로 감싸거나 다른 말로 고쳐라. 그림 · 파일은 본문(body) 줄로"},
	CodeDecisionContentFence: {"글 칸 안 코드 울타리가 그 칸 안에서 안 닫혔다 - 뒤의 결정이 예시 글이 된다", "울타리를 그 칸 안에서 닫아라"},
	CodeDecisionContentJudge: {"추천 까닭의 줄이 판정자 줄(Claude: … 꼴)로 읽힌다", "판정자 의견은 judges 칸으로"},
	CodeDecisionHandwritten:  {"손으로 쓴 결정 꼴(질문 · 배경 · 보기 · 추천 머리 · 선택: 줄)이다 - 새 결정 · 결정 변경은 decision 칸으로만 받는다", "decision 칸으로 보내라(서버가 머리 · (추천) · 선택: 줄을 짓는다)"},
	CodeDecisionOrigin:       {"decision.origin 은 빈 글이거나 `tool`(질문 도구 꼴)이고, `tool` 은 질문 도구 카드(src:ask-tool 꼬리표를 단 새 카드)만 쓴다 - 다른 결정 카드는 추천이 있어야 한다", "origin 을 빼고 recommend 를 채워라"},
	CodeDecisionTwice:        {"decision 칸과 함께 보낸 본문(body)에 결정 꼴 줄이 있다 - 칸과 손 꼴을 섞지 않는다", "본문에서 결정 꼴 줄을 빼라"},
	CodeChoiceWithout:        {"결정 없이 `선택:` 줄을 썼다 - 보드가 고를 보기가 없다", "고를 일이면 decision 칸으로, 아니면 그 줄을 빼라"},
	CodeChoiceTwice:          {"결정 덩이 밖에 `선택:` 줄이 또 있다", "그 줄을 빼라 - 선택: 줄은 서버가 짓는다"},
	CodeLinePreview:          {"미리보기 값은 공백 없는 절대 http(s) 주소다(주소 뒤만 적은 `?` · `/` · `#` 꼴은 붙일 바탕 주소가 없어 받지 않는다)", "전체 주소로 고쳐라"},
	CodeLineMediaValue:       {"그림 · 영상 · 파일 줄 값은 첨부 참조 · http(s) 주소 · 로컬 경로다", "값을 파일 경로나 주소로 고쳐라"},
	CodeLineMediaExt:         {"로컬 경로의 확장자가 그 줄 종류가 받는 것이 아니다", "확장자에 맞는 줄 머리(그림 · 영상 · 파일)로 써라"},
	CodeLineLink:             {"링크 줄은 `이름 | 절대 http(s) 주소` 이고 주소에 공백 · `|` · 사용자 정보가 없다", "`링크: 이름 | https://…` 꼴로 써라"},
	CodeLineCommit:           {"커밋 줄 값은 sha(소문자 hex 7~40자)와 그 사이 공백 · 쉼표뿐이다", "sha 만 남겨라 - 덧말은 다른 줄로"},
	CodeLineHumanEmpty:       {"`사람:` 줄 값이 비었다", "사람이 할 일을 같은 줄에 써라"},
	CodeLineLegacyOwner:      {"`소유자:` 는 옛 줄 머리다", "`사람:` 으로 써라"},
	CodeLineValueNextLine:    {"규약 줄 값이 비었다 - 보드는 다음 줄을 값으로 삼킨다", "값을 같은 줄에 쓰거나 그 줄을 빼라"},
	CodeLineNearMiss:         {"규약 줄과 비슷하지만 규약 줄이 아니다(전각 콜론 · 목록 머리 · 굵게) - 보드가 그 줄을 안 그린다", "줄 맨 앞에 `키: 값` 꼴로 써라"},
	CodeLinesValue:           {"lines 값은 한 줄 · 앞뒤 공백 없음 · 비지 않음이다", "값을 한 줄로 고쳐라"},
	CodeLinesCount:           {fmt.Sprintf("lines 한 키에 %d개까지다", LinesPerKeyMax), "줄 수를 줄여라"},
	CodeFreeFenceOpen:        {"본문의 코드 울타리가 안 닫혔다 - 뒤에 붙는 결정 · 규약 줄이 모두 예시 글이 된다", "울타리를 닫아라"},
	CodeVerify:               {"지은 본문을 다시 읽은 결과가 요청과 다르다", "서버 결함이다 - 보고해 달라"},
}

func problem(code, where string, line int, text string) Problem {
	ct := codeText[code]
	return Problem{Code: code, Where: where, Line: line, Text: ClipRunes(text, ProblemTextRunes), Why: ct[0], Fix: ct[1]}
}

// directiveKeys 는 규약 줄 머리 낱말이다(directiveLineRE 와 비슷한 꼴 판정이 같은 목록을 쓴다).
const directiveKeys = `미리보기|그림|영상|파일|링크|커밋|사람|소유자|선택`

var (
	// decisionMarkRE 는 결정 표지 꼴이다(콜론 · 레벨 무관 머리, 줄 맨 앞 선택 콜론 - 전각 포함). 글 칸(구조화 입력) 판정만 쓴다 - 손으로 쓴
	// 본문의 「결정인가」는 표지가 아니라 보드 파서의 판정(decisionSpan)이다.
	decisionMarkRE = regexp.MustCompile(`^` + spaceClass + `*(#{1,6}` + spaceClass + `*(질문|배경|보기|추천)|선택` + spaceClass + `*[:：])`)
	// nearMissRE 는 규약 줄과 비슷한 꼴이다: 머리 뒤 전각 콜론, 목록 머리(`- ` · `* ` · `1. `), 굵게(`**키:**` · `**키**:`). 묶음 1 은 머리
	// 낱말, 묶음 2 는 콜론 뒤 값이다(nearMiss 가 값으로 한 번 더 가린다).
	nearMissRE = regexp.MustCompile(`^` + spaceClass + `*(?:(?:[-*]|[0-9]+\.)` + spaceClass + `+|\*\*` + spaceClass + `*)?(` + directiveKeys + `)` +
		spaceClass + `*(?:\*\*` + spaceClass + `*[:：]|[:：]` + spaceClass + `*\*\*|[:：])` + spaceClass + `*(.*?)` + spaceClass + `*$`)
	// headLineRE 는 결정 꼴 밖 머리(`## ` · `### `)다 - 그 줄에서 결정 절이 끝난다(sectionsOf).
	headLineRE = regexp.MustCompile(`^` + spaceClass + `*###?` + spaceClass)
	// whoRE 는 판정자 이름 한 줄이다(judgeRE 의 who 몫).
	whoRE = regexp.MustCompile(`(?i)^(?:Claude|Codex|Fable|Opus|astra)[^:：]{0,30}$`)
)

// isMarkLine 은 코드 덩이 밖 한 줄이 결정 표지 꼴인가다(글 칸 판정 몫).
func isMarkLine(line string) bool {
	return decisionMarkRE.MatchString(line) || colonHeadRE.MatchString(line)
}

// isSectionHead 는 한 줄을 보드 파서(sectionsOf)가 결정 절 머리로 읽는가다 - `### 질문` · `### 보기: 이름` 꼴과 줄 맨 앞 `질문:` 꼴.
// decision 칸과 함께 보낸 자유 본문은 이 줄이 있으면 지은 결정의 절을 가로챈다(자유 본문이 결정 앞에 놓인다).
func isSectionHead(line string) bool {
	return decisionHeadRE.MatchString(strip(line)) || colonHeadRE.MatchString(line)
}

// nearMiss 는 한 줄이 규약 줄과 비슷하지만 규약 줄이 아닌 꼴(전각 콜론 · 목록 머리 · 굵게)이고, 바로 쓴 규약 줄이었다면 받았을 값인가다 -
// 보드가 안 그리는 줄을 작성자가 규약 줄로 믿는 자리만 잡는다. 「- 파일: server/x.go」 같은 보통 목록(값이 그 줄 꼴이 아님)은 아니다.
// 사람 · 소유자 · 선택은 값과 무관하게 잡는다(값 꼴이 따로 없다).
func nearMiss(line string) bool {
	if directiveLineRE.MatchString(line) {
		return false // 반각 콜론 · 줄 맨 앞 - 진짜 규약 줄이다
	}
	m := nearMissRE.FindStringSubmatch(line)
	if m == nil {
		return false
	}
	switch m[1] {
	case "사람", "소유자", "선택":
		return true
	}
	return lineCode(m[1], m[2], nil) == ""
}

// isChoiceLine 은 한 줄이 선택 줄(콜론 · 전각 콜론)인가다.
func isChoiceLine(line string) bool {
	t := strings.TrimLeftFunc(line, isSpace)
	if !strings.HasPrefix(t, "선택") {
		return false
	}
	t = strings.TrimLeftFunc(strings.TrimPrefix(t, "선택"), isSpace)
	return strings.HasPrefix(t, ":") || strings.HasPrefix(t, "：")
}

// ─────────────────────────────────────────────────────────────────────────────
// 입력 판정
// ─────────────────────────────────────────────────────────────────────────────

// hasLineBreak 는 글에 줄 끝 글자(lineSpans 기준 - CR · U+2028 · U+0085 …)가 있는가다.
func hasLineBreak(s string) bool { return strings.ContainsFunc(s, isLineBreak) }

// oneLine 은 한 줄 값의 꼴이다: 비지 않음 · 줄 끝 글자 없음 · 앞뒤 공백 없음.
func oneLine(s string) bool { return strip(s) != "" && !hasLineBreak(s) && strip(s) == s }

// CheckDecision 은 decision 칸을 판정한다. 순수 함수다.
func CheckDecision(d DecisionInput) []Problem {
	var out []Problem
	content := func(where, text string, judgeLines bool) {
		if strip(text) == "" {
			out = append(out, problem(CodeDecisionMissing, where, 0, ""))
			return
		}
		out = append(out, checkContent(where, text, judgeLines)...)
	}
	content("decision.question", d.Question, false)
	content("decision.background", d.Background, false)
	if n := len(d.Options); n < OptionsMin || n > OptionsMax {
		out = append(out, problem(CodeDecisionOptionsCount, "decision.options", 0, fmt.Sprint(n)))
		if n > OptionsMax {
			// 상한을 넘으면 보기마다 · 쌍마다 재지 않고 여기서 끝낸다 - 거절할 입력 하나가 제곱 일과 그만큼의 문제 목록을 만들지 않는다.
			return capProblems(out)
		}
	}
	names := make([]string, 0, len(d.Options))
	for i, o := range d.Options {
		where := fmt.Sprintf("decision.options[%d]", i+1)
		if !validName(o.Name) {
			out = append(out, problem(CodeDecisionOptionName, where+".name", 0, o.Name))
		}
		content(where+".body", o.Body, false)
		names = append(names, o.Name)
	}
	for i, a := range names {
		for j, b := range names {
			switch {
			case j <= i:
			case BareChoice(a) == BareChoice(b):
				out = append(out, problem(CodeDecisionOptionDup, fmt.Sprintf("decision.options[%d].name", j+1), 0, b))
			case strings.HasPrefix(a, b) || strings.HasPrefix(b, a):
				out = append(out, problem(CodeDecisionOptionPrefix, fmt.Sprintf("decision.options[%d].name", j+1), 0, b))
			}
		}
	}
	switch d.Origin {
	case "":
	case DecisionOriginTool:
		// 질문 도구 꼴: 추천 · 판정자를 받지 않는다(추천을 지어내지 않는다 - 추천 절은 서버가 ToolNoRecommend 로 짓는다).
		if d.Recommend.Name != "" || d.Recommend.Why != "" {
			out = append(out, problem(CodeDecisionRecommend, "decision.recommend", 0, d.Recommend.Name))
		}
		if len(d.Judges) > 0 {
			out = append(out, problem(CodeDecisionJudge, "decision.judges", 0, fmt.Sprint(len(d.Judges))))
		}
		return capProblems(out)
	default:
		out = append(out, problem(CodeDecisionOrigin, "decision.origin", 0, d.Origin))
		return capProblems(out)
	}
	if !slices.Contains(names, d.Recommend.Name) {
		out = append(out, problem(CodeDecisionRecommend, "decision.recommend.name", 0, d.Recommend.Name))
	}
	content("decision.recommend.why", d.Recommend.Why, true)
	if len(d.Judges) > JudgesMax {
		out = append(out, problem(CodeDecisionJudge, "decision.judges", 0, fmt.Sprint(len(d.Judges))))
	}
	for i, j := range d.Judges {
		where := fmt.Sprintf("decision.judges[%d]", i+1)
		if !oneLine(j.Who) || !whoRE.MatchString(j.Who) || !slices.Contains(names, j.Pick) || !oneLine(j.Why) {
			out = append(out, problem(CodeDecisionJudge, where, 0, j.Who))
		}
	}
	return capProblems(out)
}

// CheckDecisionOrigin 은 결정 칸 d 의 출처 꼴을 이 쓰기가 받는가다. 순수 함수다. 질문 도구 꼴(DecisionOriginTool)은 allowTool 인 쓰기
// (꼬리표 SrcAskTool 을 단 새 카드 · 지금 본문의 질문 도구 결정을 그대로 둔 칸만 개정)만 받는다 - 그 밖의 쓰기(후속 · 결정을 바꾸는 개정 ·
// 꼬리표 없는 새 카드)가 이 꼴로 추천 필수를 건너뛰지 못한다. 모르는 출처 꼴은 CheckDecision 이 거절한다.
func CheckDecisionOrigin(d DecisionInput, allowTool bool) []Problem {
	if d.Origin == DecisionOriginTool && !allowTool {
		return []Problem{problem(CodeDecisionOrigin, "decision.origin", 0, d.Origin)}
	}
	return nil
}

// validName 은 보기 이름 꼴이다. 이름이 렌더되는 자리(보기 머리 · 선택: 줄 · 추천 첫 줄 · 판정자 줄)마다 줄 머리 앞에 고정 글이 서므로
// 이름이 줄 머리로 읽히는 길은 없다 - 남는 것은 줄 경계 · `|` · `(추천)` 이다.
func validName(n string) bool {
	return oneLine(n) && !strings.Contains(n, "|") && utf8.RuneCountInString(n) <= OptionNameRunes && BareChoice(n) == n
}

// checkContent 는 글 칸(질문 · 배경 · 보기 설명 · 추천 까닭)의 줄을 판정한다: 코드 덩이 밖 줄이 결정 머리 · `## ` · `### ` · 규약 줄 · 비슷한
// 꼴이면 안 되고, 울타리는 그 칸 안에서 닫혀야 한다. judgeLines 면(추천 까닭) 판정자 꼴 줄도 안 된다.
//
// ★ 판정은 지을 바이트(normText - 첫 줄 앞 공백 · 줄 끝 공백을 걷은 것)로 한다. 원문으로 재면 「  질문: x」 가 0열이 아니라 지나가고, 지은
// 본문에서는 0열 머리가 돼 다시 읽기가 어긋난다(입력 잘못이 서버 결함 500 으로 보인다).
func checkContent(where, text string, judgeLines bool) []Problem {
	var out []Problem
	text = normText(text)
	spans := lineSpans(text)
	fenced := fencedLines(text, spans)
	for i, sp := range spans {
		if fenced[i] {
			continue
		}
		line := text[sp[0]:sp[1]]
		switch {
		case isMarkLine(line) || headLineRE.MatchString(line) || directiveLineRE.MatchString(line) || nearMiss(line):
			out = append(out, problem(CodeDecisionContentLine, where, i+1, line))
		case judgeLines && judgeRE.MatchString(line):
			out = append(out, problem(CodeDecisionContentJudge, where, i+1, line))
		}
	}
	if at := openFence(text, spans, fenced); at >= 0 {
		out = append(out, problem(CodeDecisionContentFence, where, at+1, text[spans[at][0]:spans[at][1]]))
	}
	return out
}

// openFence 는 본문 끝에서 아직 열린 울타리의 여는 줄 번호다(닫혔으면 -1). fencedLines 와 같은 규칙으로 잰다.
func openFence(body string, spans [][2]int, fenced []bool) int {
	open := -1
	var ch byte
	n := 0
	for i, sp := range spans {
		if !fenced[i] {
			continue
		}
		t := strip(body[sp[0]:sp[1]])
		if open < 0 {
			ch, n = fenceRun(t)
			open = i
			continue
		}
		if c, k := fenceRun(t); c == ch && k >= n && k == len(t) {
			open = -1
		}
	}
	return open
}

// CheckLines 는 lines 칸을 판정한다. 순수 함수다. kept 는 개정 전 본문에 이미 적힌 미리보기 값이다(PreviewValues - add · 새 후속은 nil).
func CheckLines(l LinesInput, kept []string) []Problem {
	var out []Problem
	count := func(where string, n int) {
		if n > LinesPerKeyMax {
			out = append(out, problem(CodeLinesCount, where, 0, fmt.Sprint(n)))
		}
	}
	if l.Preview != nil {
		count("lines.preview", len(*l.Preview))
		for i, v := range *l.Preview {
			where := fmt.Sprintf("lines.preview[%d]", i+1)
			if !oneLine(v) {
				out = append(out, problem(CodeLinesValue, where, 0, v))
			} else if !previewValue(v, kept) {
				out = append(out, problem(CodeLinePreview, where, 0, v))
			}
		}
	}
	if l.Link != nil {
		count("lines.link", len(*l.Link))
		for i, v := range *l.Link {
			where := fmt.Sprintf("lines.link[%d]", i+1)
			switch {
			case !oneLine(v.Name) || !oneLine(v.URL):
				out = append(out, problem(CodeLinesValue, where, 0, v.Name))
			case strings.Contains(v.URL, "|") || !SafeLink(v.URL):
				out = append(out, problem(CodeLineLink, where+".url", 0, v.URL))
			}
		}
	}
	if l.Commit != nil {
		count("lines.commit", len(*l.Commit))
		for i, v := range *l.Commit {
			where := fmt.Sprintf("lines.commit[%d]", i+1)
			if !oneLine(v) {
				out = append(out, problem(CodeLinesValue, where, 0, v))
			} else if s := shasOf(v); len(s) != 1 || s[0] != v {
				out = append(out, problem(CodeLineCommit, where, 0, v))
			}
		}
	}
	if l.Human != nil {
		count("lines.human", len(*l.Human))
		for i, v := range *l.Human {
			if !oneLine(v) {
				out = append(out, problem(CodeLinesValue, fmt.Sprintf("lines.human[%d]", i+1), 0, v))
			}
		}
	}
	return capProblems(out)
}

// previewValue 는 미리보기 값 꼴이다: 공백 없는 절대 http(s)(SafeLink). 주소 뒤만 적은 꼴(`?` · `/` · `#` 머리)은 보드가 붙일 프로젝트
// 미리보기 주소가 원장에 없어 그리지 못한다(Directives 의 PreviewMissing) - 규약 밖이라 새로 적는 값은 받지 않는다.
//
// ★ kept(개정 전 본문에 이미 적힌 미리보기 값 - PreviewValues)에 든 값(같은 글)은 꼴을 재지 않는다: 개정은 새로 생긴 미리보기 값만 잰다.
// 0.103 까지 관문이 받던 주소 뒤만 적은 줄이 든 옛 카드도 그 줄을 둔 채(손 본문 · lines 칸 개정 모두) 개정된다 - 작업자는 걷은 보드의 바탕
// 주소를 몰라 전체 주소로 고칠 수 없다. 화면은 그 줄에 까닭만 띄운다(PreviewMissing).
func previewValue(v string, kept []string) bool {
	return SafeLink(v) || slices.Contains(kept, v)
}

// PreviewValues 는 본문 body 의 미리보기 줄 값이다(코드 덩이 밖 규약 줄 - 판정이 재는 값과 같은 스캔, 적힌 순서). 개정의 kept 재료다.
// 순수 함수다.
func PreviewValues(body string) []string {
	bl := scanLines(body)
	var out []string
	for _, d := range bl.dirs {
		if d.key == "미리보기" {
			out = append(out, d.val(body))
		}
	}
	return out
}

// mediaExts 는 로컬 경로 첨부 줄 종류마다 받는 확장자다.
var mediaExts = map[string][]string{
	"그림": {".png", ".jpg", ".jpeg", ".gif", ".webp"},
	"영상": {".mp4", ".m4v", ".webm", ".mov", ".ogg", ".wav", ".mp3"},
	"파일": {".md", ".markdown", ".log", ".txt", ".json", ".jsonl", ".csv", ".gd", ".py", ".sh", ".toml", ".yaml", ".yml", ".ts", ".tscn"},
}

// CheckBody 는 손으로 쓴 본문(칸 없는 쓰기의 본문)을 판정한다. 순수 함수다.
//
// ★ 「결정 카드인가」는 표지 꼴이 아니라 **보드가 실제로 쓰는 판정**(decisionSpan - 질문 절 + 보기 절 하나 이상, decisionOf)이다. 보드가
// 결정으로 읽는 본문만 손 꼴 결정(decision_handwritten)이고, 보드가 안 읽는 「## 배경」 · 「질문: 왜 느린가?」 · 「### 보기 좋게 다듬기」는
// 보통 글이라 지난다. 결정 없는 `선택:` 줄은 choice_without_decision 이다(보드가 고를 보기가 없다). 지금 저장된 결정 덩이를 그대로 다시
// 보내는 개정은 부르는 쪽이 그 덩이를 빼고 잰다(CheckBodyOutside).
func CheckBody(body string, kept []string) []Problem { return checkBody(body, -1, -1, false, kept) }

// CheckBodyOutside 는 바이트 범위 [start, end)(결정 덩이 - DecisionSpan)의 줄을 빼고 판정한다. 덩이 밖 `선택:` 줄은 choice_twice 다. 덩이
// 밖에서는 보드의 결정 묶음이 바뀌지 않는다(질문은 첫 절만, 보기 절은 모두 덩이 안이다 - decisionSpan).
func CheckBodyOutside(body string, start, end int, kept []string) []Problem {
	return checkBody(body, start, end, false, kept)
}

// CheckFree 는 칸 쓰기의 자유 본문 판정이다. withDecision 이면(decision 칸과 함께) 보드가 결정 절 머리로 읽는 줄(isSectionHead)과 `선택:`
// 줄이 decision_twice 다 - 자유 본문은 지은 결정 앞에 놓여 그 줄이 결정의 절을 가로챈다. 아니면(lines 칸만) CheckBody 와 같다.
func CheckFree(body string, withDecision bool, kept []string) []Problem {
	return checkBody(body, -1, -1, withDecision, kept)
}

// ProblemsMax 는 한 판정이 내는 문제 수의 상한이다(넘는 입력도 목록이 입력 크기만큼 자라지 않는다).
const ProblemsMax = 20

func capProblems(ps []Problem) []Problem {
	if len(ps) > ProblemsMax {
		return ps[:ProblemsMax]
	}
	return ps
}

func checkBody(body string, skipStart, skipEnd int, withDecision bool, kept []string) []Problem {
	bl := scanLines(body)
	dirAt := make(map[int]dirLine, len(bl.dirs))
	for _, d := range bl.dirs {
		dirAt[d.first] = d
	}
	skip := func(i int) bool { return skipStart >= 0 && bl.spans[i][0] >= skipStart && bl.spans[i][1] <= skipEnd }
	var out []Problem
	// 손 꼴 결정: 보드가 결정으로 읽는 덩이 하나를 그 첫 줄에 한 번 알린다(덩이 안 줄은 따로 안 센다).
	hand, handEnd := -1, -1
	if skipStart < 0 && !withDecision {
		if first, last, ok := decisionLines(bl); ok {
			hand, handEnd = first, last
			out = append(out, problem(CodeDecisionHandwritten, "본문", first+1, bl.text(first)))
		}
	}
	for i := range bl.spans {
		if bl.fenced[i] || skip(i) || (hand >= 0 && i >= hand && i <= handEnd) {
			continue
		}
		line := bl.text(i)
		if isChoiceLine(line) {
			code := CodeChoiceWithout
			switch {
			case withDecision:
				code = CodeDecisionTwice
			case skipStart >= 0 || hand >= 0:
				code = CodeChoiceTwice
			}
			out = append(out, problem(code, "본문", i+1, line))
			continue
		}
		if withDecision && isSectionHead(line) {
			out = append(out, problem(CodeDecisionTwice, "본문", i+1, line))
			continue
		}
		if m := directiveLineRE.FindStringSubmatchIndex(line); m != nil && m[4] == m[5] {
			out = append(out, problem(CodeLineValueNextLine, "본문", i+1, line))
			continue
		}
		if d, ok := dirAt[i]; ok {
			if code := lineCode(d.key, d.val(body), kept); code != "" {
				out = append(out, problem(code, "본문", i+1, line))
			}
			continue
		}
		if nearMiss(line) {
			out = append(out, problem(CodeLineNearMiss, "본문", i+1, line))
		}
	}
	if at := openFence(body, bl.spans, bl.fenced); at >= 0 && !skip(at) {
		out = append(out, problem(CodeFreeFenceOpen, "본문", at+1, bl.text(at)))
	}
	return capProblems(out)
}

// lineCode 는 규약 줄 하나(같은 줄 값)의 하위 코드다(맞으면 빈 글).
func lineCode(key, val string, kept []string) string {
	switch key {
	case "미리보기":
		if !previewValue(val, kept) {
			return CodeLinePreview
		}
	case "그림", "영상", "파일":
		switch m := MediaValue(key, val); m.State {
		case MediaText:
			return CodeLineMediaValue
		case MediaLegacy:
			p := strings.ToLower(Unquote(strip(val)))
			if !slices.ContainsFunc(mediaExts[key], func(e string) bool { return strings.HasSuffix(p, e) }) {
				return CodeLineMediaExt
			}
		}
	case "링크":
		u := val
		if i := strings.LastIndex(val, "|"); i >= 0 {
			u = val[i+1:]
		}
		if !SafeLink(strip(u)) {
			return CodeLineLink
		}
	case "커밋":
		if !onlyShas(val, len(shasOf(val))) {
			return CodeLineCommit
		}
	case "사람":
		if strip(val) == "" {
			return CodeLineHumanEmpty
		}
	case "소유자":
		return CodeLineLegacyOwner
	}
	return ""
}

// ─────────────────────────────────────────────────────────────────────────────
// 짓기
// ─────────────────────────────────────────────────────────────────────────────

// normText 는 글 칸을 지을 꼴로 다듬는다: 줄을 \n 으로 잇고 줄 끝 공백 · 앞뒤 빈 줄을 걷는다. Verify 가 같은 꼴과 맞댄다.
func normText(s string) string {
	lines := splitLines(s)
	for i, l := range lines {
		lines[i] = strings.TrimRightFunc(l, isSpace)
	}
	return strip(strings.Join(lines, "\n"))
}

// Compose 는 자유 본문과 칸으로 정본 본문을 짓는다. 순수 렌더다(판정은 부른 쪽이 먼저 - CheckDecision · CheckLines · 자유 본문 판정).
//
//	<자유 본문>
//
//	### 질문
//	…
//	### 보기: <이름> (추천)
//	…
//	### 추천
//	→ <추천 이름>
//	<까닭>
//	<who>: <pick> - <why>
//	선택: <이름1> | <이름2> (추천)
//
//	<미리보기 · 링크 · 커밋 · 사람 줄>
func Compose(free string, c CardFields) string {
	var blocks []string
	if f := strings.TrimRightFunc(free, isSpace); strip(f) != "" {
		blocks = append(blocks, f)
	}
	if c.Decision != nil {
		blocks = append(blocks, composeDecision(*c.Decision))
	}
	if c.Lines != nil {
		if s := composeLines(*c.Lines); s != "" {
			blocks = append(blocks, s)
		}
	}
	return strings.Join(blocks, "\n\n")
}

func composeDecision(d DecisionInput) string {
	var b strings.Builder
	line := func(s string) { b.WriteString(s); b.WriteByte('\n') }
	mark := func(n string) string {
		if n == d.Recommend.Name {
			return n + " " + RecommendMark
		}
		return n
	}
	line("### 질문")
	line(normText(d.Question))
	line("### 배경")
	line(normText(d.Background))
	choices := make([]string, 0, len(d.Options))
	for _, o := range d.Options {
		line("### 보기: " + mark(o.Name))
		line(normText(o.Body))
		choices = append(choices, mark(o.Name))
	}
	line("### 추천")
	if d.Origin == DecisionOriginTool {
		line(ToolNoRecommend)
	} else {
		line("→ " + d.Recommend.Name)
		line(normText(d.Recommend.Why))
	}
	for _, j := range d.Judges {
		line(j.Who + ": " + j.Pick + " - " + j.Why)
	}
	b.WriteString("선택: " + strings.Join(choices, " | "))
	return b.String()
}

func composeLines(l LinesInput) string {
	var out []string
	if l.Preview != nil {
		for _, v := range *l.Preview {
			out = append(out, "미리보기: "+v)
		}
	}
	if l.Link != nil {
		for _, v := range *l.Link {
			out = append(out, "링크: "+v.Name+" | "+v.URL)
		}
	}
	if l.Commit != nil {
		for _, v := range *l.Commit {
			out = append(out, "커밋: "+v)
		}
	}
	if l.Human != nil {
		for _, v := range *l.Human {
			out = append(out, "사람: "+v)
		}
	}
	return strings.Join(out, "\n")
}

// ─────────────────────────────────────────────────────────────────────────────
// 다시 읽기 · 가르기
// ─────────────────────────────────────────────────────────────────────────────

// DecisionSpan 은 결정 덩이의 바이트 범위다: 보드 파서가 결정으로 **그린** 절(질문 · 배경 · 추천은 첫 절, 보기는 모두 - decisionOf 의 at)과
// 그 뒤의 `선택:` 규약 줄을 모두 덮는 첫 줄부터 마지막 비지 않은 줄까지. 보드가 결정으로 안 읽으면 ok=false 다. 개정의 재제출 비교 · Parts ·
// Verify 가 쓴다.
//
// ★ 덩이 끝은 표지가 아니라 파서가 실제로 삼킨 줄이다: 정본 덩이 뒤에 붙인 판정자 줄 · 메모는 추천 절에, `- 이름: 설명` 은 보기 목록에
// 흡수돼 보드의 결정 묶음을 바꾼다 - 그 줄까지 덩이라야 「덩이 바이트가 같다 = 보드가 읽는 결정이 같다」가 선다.
func DecisionSpan(body string) (start, end int, ok bool) {
	bl := scanLines(body)
	first, last, ok := decisionLines(bl)
	if !ok {
		return 0, 0, false
	}
	return bl.spans[first][0], bl.spans[last][1], true
}

// decisionLines 는 DecisionSpan 의 줄 번호 판이다(첫 줄 · 마지막 줄, 둘 다 포함).
func decisionLines(bl *bodyLines) (first, last int, ok bool) {
	d, at, _ := decisionOf(bl, nil)
	if d == nil || len(at) == 0 {
		return 0, 0, false
	}
	first, last = slices.Min(at), slices.Max(at)
	for _, dl := range bl.dirs {
		if dl.key == "선택" && dl.first >= first && dl.last > last {
			last = dl.last
		}
	}
	for last > first && strip(bl.text(last)) == "" {
		last--
	}
	return first, last, true
}

// linesKeys 는 lines 칸이 소유하는 규약 줄 머리다(Compose 가 짓는 순서).
var linesKeys = []string{"미리보기", "링크", "커밋", "사람"}

// Parts 는 본문을 자유 본문 · 결정 · lines 로 가른다(소유 규칙). 순수 함수다. 역함수가 아니다.
//
//   - 결정 = DecisionSpan. 그 덩이를 다시 지은 바이트가 덩이와 같아야 정본이다 - 아니면 ok=false(손 꼴 · 옛 꼴 결정).
//   - lines = 본문 끝(결정이 있으면 그 뒤)에 빈 줄 없이 이어진 미리보기 · 링크 · 커밋 · 사람 줄(같은 줄 값 · 판정을 지나는 값)이다. 그 밖
//     자리의 같은 줄은 자유 본문이 소유한다.
//   - 결정 덩이와 lines 사이에 다른 글이 있으면 ok=false 다(다시 지으면 그 글의 자리가 없다).
func Parts(body string) (free string, dec *DecisionInput, lines LinesInput, ok bool) {
	bl := scanLines(body)
	dirAt := make(map[int]dirLine, len(bl.dirs))
	for _, d := range bl.dirs {
		dirAt[d.first] = d
	}
	floor := 0 // lines 가 시작할 수 있는 첫 줄
	ds, de, hasDec := DecisionSpan(body)
	if hasDec {
		for i, sp := range bl.spans {
			if sp[0] >= de {
				floor = i
				break
			}
			floor = i + 1
		}
	}
	// 끝에서부터 lines 줄을 모은다.
	end := len(bl.spans)
	for end > floor && strip(bl.text(end-1)) == "" && !bl.fenced[end-1] {
		end--
	}
	begin := end
	for begin > floor {
		i := begin - 1
		d, isDir := dirAt[i]
		if bl.fenced[i] || !isDir || d.first != d.last || !slices.Contains(linesKeys, d.key) || lineCode(d.key, d.val(body), nil) != "" ||
			strip(bl.text(i)) != strings.TrimRightFunc(bl.text(i), isSpace) || !ownedLinesValue(d.key, d.val(body)) {
			break
		}
		begin--
	}
	// 경계: lines 덩이는 Compose 가 짓는 꼴처럼 본문 첫머리 · 결정 덩이 바로 뒤에서 시작하거나 빈 줄 뒤에 온다. 자유 글 문단에 붙은 규약 줄
	// (「소개\n사람: 메모」)은 자유 본문의 것이다 - 그 줄을 lines 로 잡으면 lines 를 지운 개정의 재시도가 드러난 자유 글 줄까지 지운다.
	if begin < end && begin > floor && strip(bl.text(begin-1)) != "" {
		begin = end
	}
	for i := begin; i < end; i++ {
		d := dirAt[i]
		v := d.val(body)
		switch d.key {
		case "미리보기":
			lines.Preview = appendPtr(lines.Preview, v)
		case "링크":
			k := strings.LastIndex(v, "|")
			l := LinkInput{Name: strip(v[:k]), URL: strip(v[k+1:])}
			if lines.Link == nil {
				lines.Link = &[]LinkInput{}
			}
			*lines.Link = append(*lines.Link, l)
		case "커밋":
			// 옛 꼴 「커밋: a, b」 · 「커밋: a b」 는 sha 원소로 나눈다 - 한 원소로 옮기면 CheckLines(원소마다 sha 하나)가 보내지도 않은 줄로
			// 무관한 개정을 막는다. 다시 지으면 한 줄에 하나다(보드가 읽는 커밋 목록은 같다).
			for _, sha := range shasOf(v) {
				lines.Commit = appendPtr(lines.Commit, sha)
			}
		case "사람":
			lines.Human = appendPtr(lines.Human, v)
		}
	}
	linesStart := len(body)
	if begin < end {
		linesStart = bl.spans[begin][0]
	}
	if !hasDec {
		return strings.TrimRightFunc(body[:linesStart], isSpace), nil, lines, true
	}
	if mid := body[de:min(max(linesStart, de), len(body))]; strip(mid) != "" {
		return "", nil, LinesInput{}, false
	}
	d, canon := decisionFromSpan(body[ds:de])
	if !canon {
		return "", nil, LinesInput{}, false
	}
	return strings.TrimRightFunc(body[:ds], isSpace), d, lines, true
}

// ownedLinesValue 는 lines 칸으로 다시 지어도 같은 줄이 되는 값인가다(CheckLines 의 값 꼴 - 링크는 `이름 | url` 둘 다 있어야).
func ownedLinesValue(key, v string) bool {
	if key != "링크" {
		return true
	}
	k := strings.LastIndex(v, "|")
	return k >= 0 && oneLine(strip(v[:k])) && SafeLink(strip(v[k+1:]))
}

func appendPtr(p *[]string, v string) *[]string {
	if p == nil {
		p = &[]string{}
	}
	*p = append(*p, v)
	return p
}

// decisionFromSpan 은 결정 덩이를 다시 읽어 칸으로 옮기고, 그 칸을 다시 지은 바이트가 덩이와 같은가(정본인가)를 낸다.
func decisionFromSpan(span string) (*DecisionInput, bool) {
	d := looseDecision(span)
	if d == nil {
		return nil, false
	}
	return d, composeDecision(*d) == span
}

// looseDecision 은 보드 파서가 읽은 결정 묶음을 칸으로 옮긴다(정본 여부는 안 잰다). 추천 이름은 추천 절 첫 줄의 `→ ` 뒤, 없으면 (추천)
// 표지 보기다. 판정자 why 는 `<pick> - ` 뒤 글이다.
func looseDecision(body string) *DecisionInput {
	p := parse(body, Bases{})
	if p.dec == nil {
		return nil
	}
	d := &DecisionInput{Question: p.dec.Question, Background: p.dec.Background, Options: make([]OptionInput, 0, len(p.dec.Options))}
	for _, o := range p.dec.Options {
		d.Options = append(d.Options, OptionInput{Name: o.Name, Body: o.Body})
	}
	d.Recommend.Name, d.Recommend.Why = p.dec.Recommended, p.dec.Recommendation
	if first, rest, _ := strings.Cut(p.dec.Recommendation, "\n"); strings.HasPrefix(first, "→ ") {
		d.Recommend.Name, d.Recommend.Why = strings.TrimPrefix(first, "→ "), strip(rest)
	}
	if p.dec.Recommended == "" && p.dec.Recommendation == ToolNoRecommend && len(p.dec.Judges) == 0 {
		d.Origin, d.Recommend = DecisionOriginTool, RecommendInput{} // 질문 도구 꼴(composeDecision 이 짓는 추천 절 그대로)
	}
	for _, j := range p.dec.Judges {
		why := strings.TrimPrefix(j.Text, j.Pick+" - ")
		d.Judges = append(d.Judges, JudgeInput{Who: j.Who, Pick: j.Pick, Why: why})
	}
	return d
}

// Merge 는 지금 본문(cur) 위에 준 칸만 갈아 끼운 재료다(amend 의 칸만 쓰기): 지을 본문은 Compose(free, final) 이다. 결정은 주면 통째로,
// lines 는 nil 아닌 키만 바꾼다. 같은 요청을 두 번 부르면 같은 본문이다. 지금 결정이 정본이 아니면 ok=false(amend_needs_body).
func Merge(cur string, c CardFields) (free string, final CardFields, ok bool) {
	free, dec, lines, ok := Parts(cur)
	if !ok {
		return "", CardFields{}, false
	}
	if c.Decision != nil {
		dec = c.Decision
	}
	if c.Lines != nil {
		if c.Lines.Preview != nil {
			lines.Preview = c.Lines.Preview
		}
		if c.Lines.Link != nil {
			lines.Link = c.Lines.Link
		}
		if c.Lines.Commit != nil {
			lines.Commit = c.Lines.Commit
		}
		if c.Lines.Human != nil {
			lines.Human = c.Lines.Human
		}
	}
	return free, CardFields{Decision: dec, Lines: &lines}, true
}

// MergeStable 은 Merge 결과로 지을 본문이 다시 갈라도 같은 재료인가다(free · lines 가 그대로). 순수 함수다. 아니면 그 개정은 같은 요청을
// 두 번 보냈을 때 같은 바이트가 아니다 - 자유 본문 끝의 규약 줄이 lines 덩이로 드러나 다음 개정이 그 줄을 지운다. 부르는 쪽은 쓰기 전에
// 거절한다(lines_boundary).
func MergeStable(free string, final CardFields) bool {
	body := Compose(free, final)
	f2, _, l2, ok := Parts(body)
	var want LinesInput
	if final.Lines != nil {
		want = *final.Lines
	}
	return ok && f2 == strings.TrimRightFunc(free, isSpace) && sameLines(l2, want)
}

// sameLines 는 두 lines 가 지으면 같은 줄인가다(nil 과 빈 배열은 같다 - 둘 다 줄이 없다).
func sameLines(a, b LinesInput) bool {
	return slices.Equal(deref(a.Preview), deref(b.Preview)) && slices.Equal(deref(a.Link), deref(b.Link)) &&
		slices.Equal(deref(a.Commit), deref(b.Commit)) && slices.Equal(deref(a.Human), deref(b.Human))
}

func deref[T any](p *[]T) []T {
	if p == nil {
		return nil
	}
	return *p
}

// Verify 는 지은 본문을 보드 파서로 다시 읽어 요청한 결정 · 보기 · 규약 줄이 입력과 일치하는지 잰다. 순수 함수다. 쓰기 성공 조건이
// 「문제 없음」이 아니라 이것이다 - 자유 본문의 안 닫힌 울타리 · 빈 규약 머리가 결정을 삼키면 결정이 사라진 본문도 「문제 없음」이다. kept 는
// 입력 판정과 같은 개정 전 미리보기 값이다(CheckLines) - 입력이 지난 옛 줄을 지은 본문에서 다시 걸지 않는다.
func Verify(body string, want CardFields, kept []string) []Problem {
	var out []Problem
	bad := func(what string) { out = append(out, problem(CodeVerify, what, 0, "")) }
	p := parse(body, Bases{})
	ds, de, hasDec := DecisionSpan(body)
	if want.Decision != nil {
		w := *want.Decision
		d := p.dec
		switch {
		case d == nil || !hasDec:
			bad("decision")
		case d.Question != normText(w.Question):
			bad("decision.question")
		case d.Background != normText(w.Background):
			bad("decision.background")
		case len(d.Options) != len(w.Options):
			bad("decision.options")
		default:
			for i, o := range d.Options {
				if o.Name != w.Options[i].Name || o.Body != normText(w.Options[i].Body) || o.Choice == "" {
					bad(fmt.Sprintf("decision.options[%d]", i+1))
				}
			}
			wantRec, wantName := "→ "+w.Recommend.Name+"\n"+normText(w.Recommend.Why), w.Recommend.Name
			if w.Origin == DecisionOriginTool {
				wantRec, wantName = ToolNoRecommend, ""
			}
			if d.Recommended != wantName || d.Recommendation != wantRec {
				bad("decision.recommend")
			}
			if len(d.Judges) != len(w.Judges) {
				bad("decision.judges")
			} else {
				for i, j := range d.Judges {
					if j.Who != w.Judges[i].Who || j.Pick != w.Judges[i].Pick {
						bad(fmt.Sprintf("decision.judges[%d]", i+1))
					}
				}
			}
		}
	}
	if want.Lines != nil {
		l := *want.Lines
		var previews []string
		for _, dl := range p.lines.dirs {
			if dl.key == "미리보기" {
				previews = append(previews, dl.val(body))
			}
		}
		if l.Preview != nil && !hasTail(previews, *l.Preview) {
			bad("lines.preview")
		}
		if l.Link != nil {
			want := make([]Link, 0, len(*l.Link))
			for _, k := range *l.Link {
				want = append(want, Link(k))
			}
			if !hasTail(p.dirs.Links, want) {
				bad("lines.link")
			}
		}
		if l.Commit != nil {
			got := make([]string, 0, len(p.dirs.Commits))
			for _, c := range p.dirs.Commits {
				got = append(got, c.SHA)
			}
			if !hasTail(got, *l.Commit) {
				bad("lines.commit")
			}
		}
		if l.Human != nil && !hasTail(p.dirs.Owner, *l.Human) {
			bad("lines.human")
		}
	}
	if !hasDec {
		ds, de = -1, -1
	}
	return append(out, CheckBodyOutside(body, ds, de, kept)...)
}

func hasTail[T comparable](got, want []T) bool {
	return len(got) >= len(want) && slices.Equal(got[len(got)-len(want):], want)
}

// MediaOnlyRewrite 는 new 가 old 에서 첨부 줄 값만 바꾼 본문인가다(조건부 개정 - fd attach --backfill 전용 판정). 순수 함수다. 두 본문의
// 그림 · 영상 · 파일 줄 수 · 종류 · 순서가 같고, 그 줄 밖 바이트가 모두 같고, 바뀐 줄은 모두 이관 전 경로(isMigratable) → 첨부 참조 · 못 올림
// 꼴이어야 한다. 기기 쪽 바꾸기는 줄 머리부터 값 끝까지([Key, ValEnd))를 `<종류>: <값>` 으로 갈아 끼운다 - 그 범위를 단위로 잰다.
func MediaOnlyRewrite(old, new string) bool {
	od, nd := MediaDirectives(old), MediaDirectives(new)
	if len(od) != len(nd) {
		return false
	}
	op, np := 0, 0
	for i := range od {
		o, n := od[i], nd[i]
		if o.Kind != n.Kind || old[op:o.Key] != new[np:n.Key] {
			return false
		}
		if ov, nv := old[o.Key:o.ValEnd], new[n.Key:n.ValEnd]; ov != nv {
			oval, nval := old[o.ValStart:o.ValEnd], new[n.ValStart:n.ValEnd]
			om, nm := MediaValue(o.Kind, oval), MediaValue(n.Kind, nval)
			if om.State != MediaLegacy || !isMigratable(Unquote(strip(oval))) ||
				(nm.State != MediaAtt && nm.State != MediaFailed) || hasLineBreak(nv) {
				return false
			}
		}
		op, np = o.ValEnd, n.ValEnd
	}
	return old[op:] == new[np:]
}

// suggestHeadRE 는 거절 안내가 느슨히 주워 담을 머리 꼴이다: 콜론 없는 · 다른 레벨의 결정 머리(`### 보기`, `## 질문:` …).
var suggestHeadRE = regexp.MustCompile(`^` + spaceClass + `*#{1,6}` + spaceClass + `*(질문|배경|추천|보기)` + spaceClass + `*[:：]?` + spaceClass + `*(.*?)` + spaceClass + `*$`)

// SuggestDecision 은 손 꼴 결정 본문에서 decision 칸을 느슨히 주워 담는다 - 거절 응답이 「서버가 읽은 내용」으로 돌려준다. 판정에는 안 쓴다.
// 순수 함수다. 못 읽으면 nil 이다.
func SuggestDecision(body string) *DecisionInput {
	spans := lineSpans(body)
	fenced := fencedLines(body, spans)
	lines := make([]string, len(spans))
	for i, sp := range spans {
		l := body[sp[0]:sp[1]]
		if !fenced[i] {
			if m := suggestHeadRE.FindStringSubmatch(l); m != nil {
				switch {
				case m[1] != sectionOption:
					l = "### " + m[1]
				case m[2] == "":
					l = "보기:" // 아래 `- 이름: 설명` 목록이 보기다
				default:
					l = "### 보기: " + m[2]
				}
			}
		}
		lines[i] = l
	}
	d := looseDecision(strings.Join(lines, "\n"))
	if d == nil {
		return nil
	}
	if d.Recommend.Name == "" && len(d.Judges) > 0 {
		d.Recommend.Name = d.Judges[0].Pick
	}
	return d
}
