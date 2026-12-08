package board

import (
	"regexp"
	"strings"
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
	judgeRE = regexp.MustCompile(`(?i)^` + spaceClass + `*[-*]?` + spaceClass + `*(Claude|Codex|Fable|Opus|astra)[^:：]{0,30}[:：]` +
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

// section 은 결정 꼴 머리 하나와 그 절 글이다. name 은 보기 절만 쓴다.
type section struct {
	kind, name string
	lines      []string
}

func (s *section) text() string { return strip(strings.Join(s.lines, "\n")) }

// sectionsOf 는 본문을 결정 꼴 머리로 나눈다. 규약 줄은 절 글에서 뺀다. 각 절은 다음 `##` · `###` 머리까지다.
func sectionsOf(body string) []*section {
	secs, _ := sectionLines(body)
	return secs
}

// sectionLines 는 sectionsOf 에 더해 splitLines(body) 의 줄마다 결정 꼴(머리 · 「보기:」 목록 · 절 글)이 가져간 줄인가를 낸다(BodyRest 가
// 그 줄을 본문 나머지에서 뺀다 - 결정 묶음을 읽는 판정과 빼는 판정이 이 한 걸음이다). 절 안의 규약 줄도 가져간 줄이다.
func sectionLines(body string) ([]*section, []bool) {
	var out []*section
	var cur *section
	optionList := false // 「보기:」 줄 아래 「- 이름: 설명」 목록 안
	lines := splitLines(body)
	used := make([]bool, len(lines))
	for li, line := range lines {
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
			used[li] = true
			optionList = c != nil && kind == sectionOption && name == ""
			cur = nil
			if !optionList {
				cur = &section{kind: kind, name: name}
				if rest != "" {
					cur.lines = []string{rest}
				}
				out = append(out, cur)
			}
		case item != nil:
			used[li] = true
			cur = &section{kind: sectionOption, name: item[1], lines: []string{item[2]}}
			out = append(out, cur)
		case strings.HasPrefix(strip(line), "## ") || strings.HasPrefix(strip(line), "### "):
			cur, optionList = nil, false // 꼴 밖의 머리가 나오면 그 절은 끝난다
		case cur != nil:
			used[li] = true
			if !isDirectiveLine(line) {
				cur.lines = append(cur.lines, line)
			}
		}
	}
	return out, used
}

// firstText 는 kind 인 첫 절의 글이다. 없으면 ok 가 거짓이다.
func firstText(secs []*section, kind string) (string, bool) {
	for _, s := range secs {
		if s.kind == kind {
			return s.text(), true
		}
	}
	return "", false
}

// DecisionOf 는 결정 꼴이 있으면 그 묶음, 없으면 nil 이다. 순수 함수다. 질문 절과 보기 절 하나 이상이 있어야 결정 카드다.
//
// 보기 이름은 선택: 줄의 보기(choices)와 「(추천)」을 뗀 채로 맞대고, 버튼이 보낼 값(Choice)은 선택: 줄의 원문이다. 같은
// 이름의 선택: 보기가 둘이면 뒤의 것이다.
func DecisionOf(body string, choices []string) *Decision {
	secs := sectionsOf(body)
	question, opts, ok := decisionShape(secs)
	if !ok {
		return nil
	}
	byBare := make(map[string]string, len(choices))
	for _, c := range choices {
		byBare[BareChoice(c)] = c
	}
	d := &Decision{Question: question, Options: make([]Option, 0, len(opts))}
	d.Background, _ = firstText(secs, sectionBackground)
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
	rec, _ := firstText(secs, sectionRecommend)
	d.Judges, d.Split, d.Recommendation = judgesOf(rec, names)
	return d
}

// decisionShape 는 절들이 결정 카드 꼴인가다(질문 절과 보기 절 하나 이상) - DecisionOf 와 BodyRest 가 같은 판정을 쓴다.
func decisionShape(secs []*section) (question string, opts []*section, ok bool) {
	question, ok = firstText(secs, sectionQuestion)
	for _, s := range secs {
		if s.kind == sectionOption {
			opts = append(opts, s)
		}
	}
	return question, opts, ok && len(opts) > 0
}

// judgesOf 는 추천 절의 판정자 줄(Claude: … / Codex: …)과 그 줄이 처음 이름 댄 보기, 갈림, 판정자 줄을 뺀 나머지 글이다.
// 같은 자리에서 시작하는 이름이 둘이면(한 이름이 다른 이름의 앞머리) 글자 순서로 앞선 것이다.
func judgesOf(text string, names []string) ([]Judge, bool, string) {
	judges := []Judge{}
	var rest []string
	picks := map[string]bool{}
	for _, line := range splitLines(text) {
		m := judgeRE.FindStringSubmatch(line)
		if m == nil {
			rest = append(rest, line)
			continue
		}
		said, pick, at := m[2], "", -1
		for _, n := range names {
			if i := strings.Index(said, n); n != "" && i >= 0 && (at < 0 || i < at || i == at && n < pick) {
				pick, at = n, i
			}
		}
		judges = append(judges, Judge{Who: m[1], Text: said, Pick: pick})
		if pick != "" {
			picks[pick] = true
		}
	}
	split := len(picks) > 1
	for _, w := range splitWords {
		split = split || strings.Contains(text, w)
	}
	return judges, split, strip(strings.Join(rest, "\n"))
}
