package board

import (
	"regexp"
	"strings"

	"github.com/kweiza/flightdeck/internal/judge"
)

// 결정 카드 본문 꼴(README 「사람에게 고르게 할 때」): ### 질문 / ### 배경 / ### 보기: 이름 / ### 추천.
// 줄 맨 앞의 `질문: 내용` · `배경:` · `추천: 내용` 줄도 같은 머리로 읽고, `보기:` 줄 아래 `- 이름: 설명` 목록은 보기 하나씩이다.

// Option 은 보기 하나다. Choice 는 버튼이 보낼 값(선택: 줄의 원문)이고, 맞는 선택: 보기가 없으면 빈다(「고를 수 없음」).
type Option struct {
	Name        string `json:"name"`
	Body        string `json:"body"`
	Choice      string `json:"choice"`
	Recommended bool   `json:"recommended"`
}

// Judge 는 추천 절의 판정자 줄 하나다. Pick 은 그 줄이 처음 이름 댄 보기다(없으면 빈 글).
type Judge struct {
	Who  string `json:"who"`
	Text string `json:"text"`
	Pick string `json:"pick"`
}

// Decision 은 결정 카드 묶음이다. Chosen 은 이 함수가 채우지 않는다(판단을 읽는 Chosen 의 몫이다).
type Decision struct {
	Question       string   `json:"question"`
	Background     string   `json:"background"`
	Options        []Option `json:"options"`
	Recommendation string   `json:"recommendation"` // 추천 절 글에서 판정자 줄을 뺀 것
	Judges         []Judge  `json:"judges"`
	Split          bool     `json:"split"` // 판정자들이 다른 보기를 댔거나 추천 절이 갈림을 말한다
	Recommended    string   `json:"recommended"`
	Chosen         string   `json:"chosen"`
}

// RecommendMark 는 추천 보기 이름 끝의 표지다. 머리나 선택: 줄 어느 쪽에 붙어도 추천이다.
const RecommendMark = "(추천)"

const (
	sectionQuestion   = "질문"
	sectionBackground = "배경"
	sectionRecommend  = "추천"
	sectionOption     = "보기"
)

var (
	decisionHeadRE = regexp.MustCompile(`^###` + spaceClass + `+(질문|배경|추천|보기` + spaceClass + `*[:：]` + spaceClass +
		`*(.+?))` + spaceClass + `*$`)
	colonHeadRE = regexp.MustCompile(`^(질문|배경|추천|보기)` + spaceClass + `*[:：]` + spaceClass + `*(.*?)` + spaceClass +
		`*$`) // 줄 맨 앞만(목록 · 들여쓰기 안은 내용)
	optionItemRE = regexp.MustCompile(`^[-*]` + spaceClass + `+(.+?)` + spaceClass + `*[:：]` + spaceClass + `+(.+?)` +
		spaceClass + `*$`) // 「보기:」 아래 「- 이름: 설명」
	judgeRE = regexp.MustCompile(`(?i)^` + spaceClass + `*[-*]?` + spaceClass + `*((?:Claude|Codex|Fable|Opus|astra)[^:：]{0,30}?)` + spaceClass + `*[:：]` +
		spaceClass + `*(.+?)` + spaceClass + `*$`)
)

// splitWords 는 추천 절에 있으면 판정자 의견이 갈렸다고 보는 낱말이다.
var splitWords = []string{"의견 갈림", "의견이 갈", "갈렸"}

// BareChoice 는 보기 이름에서 끝의 「(추천)」을 뗀 것이다. 본문 머리와 선택: 줄을 이것으로 맞댄다. 순수 함수다.
func BareChoice(name string) string {
	name = strip(name)
	if strings.HasSuffix(name, RecommendMark) {
		name = strings.TrimRightFunc(strings.TrimSuffix(name, RecommendMark), isSpace)
	}
	return name
}

// section 은 결정 꼴 머리 하나와 그 절 글이다. name 은 보기 절만 쓴다. at 은 이 절이 가져간 줄(splitLines(body) 의 번호 - 머리 · 절 글,
// 「보기:」 목록의 첫 보기는 그 「보기:」 줄까지)이다. 절 안의 규약 줄(값이 다음 줄인 꼴은 그 값 줄까지)은 절 글도 아니고 at 에도 없다(규약
// 줄은 제 판정 - directivesOf). lines 는 절 글의 줄마다 코드 덩이 안인가(scanLines 의 판정)를 함께 든다 - 판정자 줄 · 갈림 낱말 · 요약은
// 코드 덩이 밖 줄만 본다.
type section struct {
	kind, name string
	lines      []secLine
	at         []int
}

// secLine 은 절 글의 한 줄과 그 줄이 코드 덩이 안인가다.
type secLine struct {
	text   string
	fenced bool
}

func (s *section) add(line string, fenced bool) { s.lines = append(s.lines, secLine{line, fenced}) }

func (s *section) text() string {
	parts := make([]string, len(s.lines))
	for i, l := range s.lines {
		parts[i] = l.text
	}
	return strip(strings.Join(parts, "\n"))
}

// firstLine 은 절 글에서 코드 덩이 밖의 첫 비지 않은 줄(앞뒤 공백 걷음)이다 - 결정 카드의 요약 한 줄. 없으면 빈 글이다.
func (s *section) firstLine() string {
	for _, l := range s.lines {
		if t := strip(l.text); !l.fenced && t != "" {
			return t
		}
	}
	return ""
}

// sectionsOf 는 본문을 결정 꼴 머리로 나눈다. 각 절은 다음 `##` · `###` 머리까지다. 줄 해석은 bl(scanLines) 하나를 쓴다: 규약 줄이 차지한
// 줄(owned)은 건너뛰고 - 한 줄씩 다시 재지 않는다 - , 코드 덩이 안의 줄(fenced)은 머리 · 보기 목록 · 꼴 밖 머리로 안 읽고 그 절의 글이다.
func sectionsOf(bl *bodyLines) []*section {
	var out []*section
	var cur *section
	optionList, listHead := false, -1 // 「보기:」 줄 아래 「- 이름: 설명」 목록 안 · 그 「보기:」 줄(아직 보기에 안 붙었으면)
	for li := range bl.spans {
		if bl.owned[li] {
			continue
		}
		line := bl.text(li)
		if bl.fenced[li] {
			if cur != nil {
				cur.add(line, true)
				cur.at = append(cur.at, li)
			}
			continue
		}
		m, c := decisionHeadRE.FindStringSubmatch(strip(line)), colonHeadRE.FindStringSubmatch(line)
		var item []string
		if optionList {
			item = optionItemRE.FindStringSubmatch(line)
		}
		switch {
		case m != nil || c != nil:
			var kind, name, rest string
			if m != nil {
				kind, name = m[1], m[2]
			} else {
				kind, rest = c[1], c[2]
			}
			if strings.HasPrefix(kind, sectionOption) {
				kind = sectionOption
				if m == nil {
					name = rest // 「보기: 이름」 줄 - 이름이 비면 아래 목록이 보기다
				}
				rest = ""
			}
			optionList = c != nil && kind == sectionOption && name == ""
			cur, listHead = nil, -1
			if optionList {
				listHead = li
				continue
			}
			cur = &section{kind: kind, name: name, at: []int{li}}
			if rest != "" {
				cur.add(rest, false)
			}
			out = append(out, cur)
		case item != nil:
			cur = &section{kind: sectionOption, name: item[1], at: []int{li}}
			cur.add(item[2], false)
			if listHead >= 0 {
				cur.at = append([]int{listHead}, cur.at...)
				listHead = -1
			}
			out = append(out, cur)
		case strings.HasPrefix(strip(line), "## ") || strings.HasPrefix(strip(line), "### "):
			cur, optionList, listHead = nil, false, -1 // 꼴 밖의 머리가 나오면 그 절은 끝난다
		case cur != nil:
			cur.add(line, false)
			cur.at = append(cur.at, li)
		}
	}
	return out
}

// firstOf 는 kind 인 첫 절이다(없으면 nil). 결정 묶음은 종류마다 첫 절만 그린다(보기는 모두).
func firstOf(secs []*section, kind string) *section {
	for _, s := range secs {
		if s.kind == kind {
			return s
		}
	}
	return nil
}

// DecisionOf 는 결정 꼴이 있으면 그 묶음, 없으면 nil 이다. 순수 함수다. 질문 절과 보기 절 하나 이상이 있어야 결정 카드다.
//
// 보기 이름은 선택: 줄의 보기(choices)와 「(추천)」을 뗀 채로 맞대고, 버튼이 보낼 값(Choice)은 선택: 줄의 원문이다. 같은
// 이름의 선택: 보기가 둘이면 뒤의 것이다.
func DecisionOf(body string, choices []string) *Decision {
	d, _, _ := decisionOf(scanLines(body), choices)
	return d
}

// RecommendedChoice 는 보기 choices(본문 선택: 줄의 원문) 가운데 추천 보기의 원문이다. 순수 함수다. 결정 꼴이 있으면 그 묶음에서 추천으로
// 읽힌 첫 보기(머리나 선택: 줄의 「(추천)」 - DecisionOf 와 같은 판정)의 선택 값, 결정 꼴이 없거나 추천 보기에 맞는 선택 값이 없으면
// 「(추천)」으로 끝나는 첫 선택 보기다. 없으면 빈 글이다 - 추천을 지어내지 않는다.
func RecommendedChoice(body string, choices []string) string {
	if d := DecisionOf(body, choices); d != nil {
		for _, o := range d.Options {
			if o.Recommended && o.Choice != "" {
				return o.Choice
			}
		}
	}
	for _, c := range choices {
		if strings.HasSuffix(strip(c), RecommendMark) {
			return c
		}
	}
	return ""
}

// decisionOf 는 DecisionOf 에 더해 그 묶음이 **실제로 그린** 절(질문 · 배경 · 추천은 종류마다 첫 절, 보기는 모두)이 가져간 줄 번호를 낸다 -
// 본문 나머지(parse.rest)가 그 줄만 뺀다. 그린 것과 뺄 것이 한 판정에서 나온다(둘째 질문 · 배경 · 추천 절은 안 그려지니 본문에 남는다).
// 셋째 값은 카드 요약 한 줄이다(질문 절의 firstLine - 코드 덩이 밖).
func decisionOf(bl *bodyLines, choices []string) (*Decision, []int, string) {
	secs := sectionsOf(bl)
	q := firstOf(secs, sectionQuestion)
	var opts []*section
	for _, s := range secs {
		if s.kind == sectionOption {
			opts = append(opts, s)
		}
	}
	if q == nil || len(opts) == 0 {
		return nil, nil, ""
	}
	drawn := append([]*section{q}, opts...)
	byBare := make(map[string]string, len(choices))
	for _, c := range choices {
		byBare[BareChoice(c)] = c
	}
	d := &Decision{Question: q.text(), Options: make([]Option, 0, len(opts))}
	if bg := firstOf(secs, sectionBackground); bg != nil {
		d.Background = bg.text()
		drawn = append(drawn, bg)
	}
	names := make([]string, 0, len(opts))
	for _, o := range opts {
		raw := byBare[BareChoice(o.name)]
		opt := Option{Name: BareChoice(o.name), Body: o.text(), Choice: raw,
			Recommended: strings.HasSuffix(strip(o.name), RecommendMark) || strings.HasSuffix(raw, RecommendMark)}
		d.Options = append(d.Options, opt)
		names = append(names, opt.Name)
		if opt.Recommended && d.Recommended == "" {
			d.Recommended = opt.Name
		}
	}
	r := firstOf(secs, sectionRecommend)
	if r != nil {
		drawn = append(drawn, r)
	}
	d.Judges, d.Split, d.Recommendation = judgesOf(r, names)
	var at []int
	for _, s := range drawn {
		at = append(at, s.at...)
	}
	return d, at, q.firstLine()
}

// judgesOf 는 추천 절의 판정자 줄(Claude: … / Codex: …)과 그 줄이 처음 이름 댄 보기, 갈림, 판정자 줄을 뺀 나머지 글이다. 판정자(Who)는
// 콜론 앞 전체다(「Claude 1차」 · 「Claude 최종」이 표에서 한 이름으로 접히지 않는다) - Who 와 Text 가 그 줄(목록 머리 · 앞뒤 공백 밖)을 다 싣는다.
// 같은 자리에서 시작하는 이름이 둘이면(한 이름이 다른 이름의 앞머리) 글자 순서로 앞선 것이다. 코드 덩이 안의 줄(rec.fenced)은 판정자 꼴이어도
// 예시 글이라 나머지 글에 남고, 갈림 낱말도 코드 덩이 밖 줄에서만 센다. 추천 절이 없으면(rec 가 nil) 판정자도 나머지 글도 없다.
func judgesOf(rec *section, names []string) ([]Judge, bool, string) {
	judges := []Judge{}
	if rec == nil {
		return judges, false, ""
	}
	var rest []string
	picks := map[string]bool{}
	split := false
	for _, l := range rec.lines {
		var m []string
		if !l.fenced {
			m = judgeRE.FindStringSubmatch(l.text)
			for _, w := range splitWords {
				split = split || strings.Contains(l.text, w)
			}
		}
		if m == nil {
			rest = append(rest, l.text)
			continue
		}
		said, pick, at := m[2], "", -1
		for _, n := range names {
			if pos := strings.Index(said, n); n != "" && pos >= 0 && (at < 0 || pos < at || pos == at && n < pick) {
				pick, at = n, pos
			}
		}
		judges = append(judges, Judge{Who: m[1], Text: said, Pick: pick})
		if pick != "" {
			picks[pick] = true
		}
	}
	split = split || len(picks) > 1
	return judges, split, strip(strings.Join(rest, "\n"))
}

// ─── 채팅 결정 읽기 ───────────────────────────────────────────────────────

// ChatDecision 은 모델 응답 글에 쓴 결정 꼴 하나다. Input 은 결정 카드 쓰기(/items/card 의 decision 칸) 그대로의 칸, Head 는 질문 절의
// 요약 한 줄(카드 멱등 키 · amend 대조의 재료)이다.
type ChatDecision struct {
	Input DecisionInput
	Head  string
}

// ChatAsk 는 응답 글 하나의 묻기 판정이다.
//   - Decision: 읽히고 카드 쓰기 판정(CheckDecision)을 지나는 결정 꼴(없으면 nil).
//   - Problems: 결정 꼴(질문 절 + 보기 절)은 있는데 카드 쓰기 판정에 걸린 까닭 - 보기를 못 읽은 고르는 질문이다.
//   - Other: 결정 덩이를 뺀 나머지 글의 묻기 꼴(judge.AskShape) - 제시 기록의 「다른 질문」이다. 결정 꼴의 질문 절이 다른 질문으로
//     세어지면 그 카드의 일반 지시어 답이 늘 막힌다.
type ChatAsk struct {
	Decision *ChatDecision
	Problems []Problem
	Other    judge.AskShapeKind
}

// Shape 는 응답의 묻기 꼴 하나다: 결정 꼴이면 choose, 결정 꼴인데 못 읽으면 prose, 아니면 나머지 글의 꼴.
func (a ChatAsk) Shape() judge.AskShapeKind {
	switch {
	case a.Decision != nil:
		return judge.ShapeChoose
	case len(a.Problems) > 0:
		return judge.ShapeProse
	}
	return a.Other
}

// ChatAskOf 는 모델 응답 글 text 의 묻기 판정이다. 순수 함수다. 결정 꼴은 카드 본문과 같은 읽기(decisionOf - README 「사람에게 고르게
// 할 때」 꼴)로 읽고, 읽은 묶음을 카드 쓰기 칸으로 옮겨 쓰기 판정(CheckDecision)을 그대로 지나야 결정이다 - 읽기와 쓰기가 한 판정이다.
func ChatAskOf(text string) ChatAsk {
	bl := scanLines(text)
	d, at, head := decisionOf(bl, nil)
	if d == nil {
		return ChatAsk{Other: judge.AskShape(text)}
	}
	in := DecisionInput{Question: d.Question, Background: d.Background, Options: make([]OptionInput, 0, len(d.Options)),
		Recommend: RecommendInput{Name: d.Recommended, Why: d.Recommendation}}
	for _, o := range d.Options {
		in.Options = append(in.Options, OptionInput{Name: o.Name, Body: o.Body})
	}
	if probs := CheckDecision(in); len(probs) > 0 {
		return ChatAsk{Problems: probs, Other: judge.AskShape(text)}
	}
	drawn := make(map[int]bool, len(at))
	for _, li := range at {
		drawn[li] = true
	}
	var rest []string
	for li := range bl.spans {
		if !drawn[li] {
			rest = append(rest, bl.text(li))
		}
	}
	return ChatAsk{Decision: &ChatDecision{Input: in, Head: head}, Other: judge.AskShape(strings.Join(rest, "\n"))}
}

// ChatOptions 는 물음 카드의 보기(선택: 줄 원문, 적힌 순서)와 추천 원문을 채팅 답 판정의 보기로 옮긴다. 순수 함수다. 이름은 「(추천)」을
// 뗀 것(BareChoice - 본문 머리와 선택 줄을 맞대는 같은 함수)이다.
func ChatOptions(choices []string, recommend string) []judge.ChatOption {
	out := make([]judge.ChatOption, len(choices))
	for i, c := range choices {
		out[i] = judge.ChatOption{Name: BareChoice(c), Choice: c, Recommended: recommend != "" && c == recommend}
	}
	return out
}
