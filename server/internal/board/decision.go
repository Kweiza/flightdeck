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

// AskHash 는 사람이 본 물음의 지문이다(카드 제목 title · 본문 body · 선택: 줄의 보기 choices): 판 표지(askHashVersion + 「:」) 뒤에 이 판의
// 지문(askHashV1)을 붙인다. 순수 함수다. 보기 지문(judge.OptsHash - 보기 이름만)이 못 가르는 바뀜 - 선택 이름 · 차례는 그대로인데 질문이나
// 보기 설명이 바뀐 카드 - 을 채팅 답 정산이 가르는 대조값이다(사람이 옛 물음에 한 답이 새 물음에 적히지 않게). 지문을 짓는 규칙을 바꾸면
// 판을 올리고 옛 판 함수를 askHashFuncs 에 남긴다 - 판올림 순간 옛 서버가 낸 지문을 싣고 정산하는 답이 「물음이 바뀌었다」로 떨어지지 않게
// 대조는 본 지문의 판으로 다시 짓는다(AskHashAs).
func AskHash(title, body string, choices []string) string {
	return askHashVersion + ":" + askHashV1(title, body, choices)
}

// askHashVersion 은 지금 서버가 내는 물음 지문의 판이다.
const askHashVersion = "a1"

// askHashFuncs 는 판 표지마다 그 판의 물음 지문 함수다(지금 판과, 판올림 뒤 받아들이는 옛 판).
var askHashFuncs = map[string]func(title, body string, choices []string) string{askHashVersion: askHashV1}

// AddAskHashVersionForTest 는 시험이 판 v 의 물음 지문 함수 f 를 더하는 자리다 - 판올림 창(옛 판 지문을 낸 서버 · 정산자와 새 판이 섞인)의
// 대조를 다른 꾸러미(service · cmd/fd)의 시험이 잰다. 되돌리는 함수를 낸다. 운영 코드는 부르지 않는다. 표를 잠그지 않으므로 병렬
// 시험(t.Parallel)에서 부르지 않는다.
func AddAskHashVersionForTest(v string, f func(title, body string, choices []string) string) (restore func()) {
	prev, had := askHashFuncs[v]
	askHashFuncs[v] = f
	return func() {
		if had {
			askHashFuncs[v] = prev
		} else {
			delete(askHashFuncs, v)
		}
	}
}

// AskHashAs 는 지금 물음(title · body · choices)의 지문을 본 지문 seen 의 판으로 짓는다 - 대조 쪽(/act 의 ask_hash)이 쓴다. 순수 함수다.
// seen 의 판을 모르면(표지 없음 · 모르는 판) 지금 판으로 짓는다 - 본 지문과 다르니 「물음이 바뀌었다」로 닫힌다.
func AskHashAs(seen, title, body string, choices []string) string {
	if v, _, ok := strings.Cut(seen, ":"); ok {
		if f := askHashFuncs[v]; f != nil {
			return v + ":" + f(title, body, choices)
		}
	}
	return AskHash(title, body, choices)
}

// askHashV1 은 물음 지문 판 a1 이다: 제목과, 결정 꼴이면 그 질문 · 배경 · 보기마다 이름 · 설명, 결정 꼴이 아니면 자유 본문(askFreeText -
// Parts 의 free 에서 첨부 줄을 뺀 것, 선택: 줄 포함). 결정 꼴 카드는 추천 절 · 결정 꼴 밖 본문(줄 칸 · 메모)을 넣지 않는다 - 물음을 바꾸지
// 않는 본문 고치기로 답이 낡지 않게. 결정 꼴이 아닌 카드는 물음이 자유 본문에 있다 - 제목만 넣으면 고친 질문에 옛 답이 적힌다. 끝의 규약
// 줄(사람 · 커밋 · 미리보기 · 링크 - 작업자 · 후속이 덧붙이는 줄)은 그 카드에서도 뺀다(가를 수 없는 본문은 통째로). 원소마다 길이를 앞에
// 붙인 같은 지문(judge.OptsHash)을 쓴다.
func askHashV1(title, body string, choices []string) string {
	parts := []string{title}
	if d := DecisionOf(body, choices); d != nil {
		parts = append(parts, d.Question, d.Background)
		for _, o := range d.Options {
			parts = append(parts, o.Name, o.Body)
		}
	} else if free, _, _, ok := Parts(body); ok {
		parts = append(parts, askFreeText(free))
	} else {
		parts = append(parts, body) // 가를 수 없는 본문(손 꼴 결정 덩이) - 통째로(낡음으로 거절하는 쪽이 옛 답을 적는 쪽보다 안전하다)
	}
	return judge.OptsHash(parts)
}

// askFreeText 는 결정 꼴이 아닌 카드의 물음 지문에 넣을 자유 본문이다: free 에서 코드 덩이 밖의 첨부 줄(그림 · 영상 · 파일 - att: 참조 ·
// 로컬 경로 · 주소 · 못 올림 줄 모두)을 자리와 무관하게 뺀다. 첨부는 채팅에서 답한 사람이 본 물음이 아니고(보드만 그린다), 기기 쪽 첨부
// 바꾸기 · backfill 이 물음을 안 바꾸고 그 줄을 고쳐 쓴다 - 넣으면 그사이 한 답이 「물음이 바뀌었다」로 떨어진다. 그 밖의 줄(빈 줄 경계 없이
// 자유 글에 붙은 사람 · 링크 줄 포함)은 그대로 둔다 - 물음 글일 수 있고, 모자라게 대조해 옛 답을 적는 쪽보다 낡음으로 거절하는 쪽이 안전하다.
func askFreeText(free string) string {
	bl := scanLines(free)
	drop := make([]bool, len(bl.spans))
	for _, d := range bl.dirs {
		if isMediaKey(d.key) {
			for i := d.first; i <= d.last; i++ {
				drop[i] = true
			}
		}
	}
	var b strings.Builder
	for i := range bl.spans {
		if !drop[i] {
			b.WriteString(bl.text(i))
			b.WriteByte('\n')
		}
	}
	return strings.TrimRightFunc(b.String(), isSpace)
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
	var opts []*section
	for _, s := range secs {
		if s.kind == sectionOption {
			opts = append(opts, s)
		}
	}
	return buildDecision(firstOf(secs, sectionQuestion), opts, firstOf(secs, sectionBackground), firstOf(secs, sectionRecommend), choices)
}

// buildDecision 은 질문 절 q · 보기 절 opts · 배경 bg · 추천 rec(둘은 없으면 nil)로 결정 묶음과 그린 줄 번호 · 요약 한 줄을 짓는다. 질문이
// 없거나 보기가 없으면 nil 이다. 카드 본문(decisionOf - 종류마다 첫 절)과 채팅 응답(질문 절마다 한 덩이)이 같은 짓기를 쓴다.
func buildDecision(q *section, opts []*section, bg, rec *section, choices []string) (*Decision, []int, string) {
	if q == nil || len(opts) == 0 {
		return nil, nil, ""
	}
	drawn := append([]*section{q}, opts...)
	byBare := make(map[string]string, len(choices))
	for _, c := range choices {
		byBare[BareChoice(c)] = c
	}
	d := &Decision{Question: q.text(), Options: make([]Option, 0, len(opts))}
	if bg != nil {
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
	if rec != nil {
		drawn = append(drawn, rec)
	}
	d.Judges, d.Split, d.Recommendation = judgesOf(rec, names)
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
