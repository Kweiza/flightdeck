package board

import (
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/kweiza/flightdeck/internal/judge"
)

// 채팅 결정 읽기 - 모델 응답 글에서 사람에게 고르게 한 결정을 읽는다. 두 꼴을 읽는다:
//   - 결정 꼴 머리(README 「사람에게 고르게 할 때」의 ### 질문 / ### 보기 …): 카드 본문과 같은 절 읽기(sectionsOf), 질문 절마다 한 덩이.
//   - 표지 붙은 보기 목록: 글자 · 번호 · (가) · ① 머리가 첫째부터 차례로 둘 이상 이어지고, 바로 앞 문단(들여 쓴 목록이면 위 항목)이 고르는
//     물음 하나인 목록(「보기:」 줄로 밝힌 목록은 예/아니오 물음이어도 된다)(「- **A. 이름 (추천):** 설명」 · 「1. **이름:** 설명」 · 「- 가. 이름 (추천)」). 모델이 정해진 머리를 쓰지 않아도 읽는다.
//
// ★ 어느 꼴이든 읽은 덩이를 카드 쓰기 칸(DecisionInput)으로 옮겨 쓰기 판정(CheckDecision)을 지나야 결정이다 - 읽기와 쓰기가 한 판정이다.
//   추천 표지가 없으면 쓰기 판정(추천 필수)에 걸려 Problems 다.
// ★ 애매한 목록은 결정으로 읽지 않는다(Problems 도 아니다 - 그냥 글이다): 보기 하나뿐 · 머리 종류가 섞임 · 머리가 첫째부터 차례가 아님 ·
//   추천 표지 둘 이상 · 항목이 묻는 말(「~할까요?」 · 「~할지」 - 보기가 아니라 정할 거리 목록이다) · 앞 문단에 묻는 문장이 둘 이상 ·
//   앞 물음이 예/아니오 · 확인 요청(단계 · 변경 목록이다).

// ChatDecision 은 모델 응답 글에 쓴 결정 하나다. Input 은 결정 카드 쓰기(/items/card 의 decision 칸) 그대로의 칸, Head 는 질문의 요약 한
// 줄, Around 는 그 결정 덩이의 줄과 바로 위의 빈 아닌 줄 한 줄(적힌 순서)이다 - 덩이 안 · 바로 위에 적힌 기존 카드 id 를 찾는 재료다
// (「카드 X 에 대해:」 뒤에 옮겨 적은 결정은 그 카드다). Ground 는 무엇을 묻는지의 근거(askGround - 카드 제목 · 첫 카드 id 의 재료)이고,
// 빈 글이면 근거가 없다(일반 물음 줄뿐). 근거는 카드를 합치는 정체가 아니다 - 같은 근거라도 열린 카드로 합쳐 제시하지 않는다(카드
// 재사용은 덩이 둘레에 적힌 카드 id 뿐이다).
type ChatDecision struct {
	Input  DecisionInput
	Head   string
	Around string
	Ground string
}

// ChatAsk 는 응답 글 하나의 묻기 판정이다.
//   - Decisions: 읽히고 카드 쓰기 판정(CheckDecision)을 지나는 결정(덩이마다 하나, 적힌 순서).
//   - Problems: 결정으로 읽힌 덩이가 카드 쓰기 판정에 걸린 까닭 - 보기를 못 읽은 고르는 질문이다.
//   - Other: 결정 덩이(질문 · 보기 · 바로 뒤 되물은 고르는 물음)를 뺀 나머지 글의 묻기 꼴(judge.AskShape) - 제시 기록의 「다른 질문」이다.
//     결정의 질문이 다른 질문으로 세어지면 그 카드의 일반 지시어 답이 늘 막힌다.
//   - OtherList: 결정 덩이 밖에 번호 머리 목록 줄(「1.」 · 「2)」 · 「①」 - 코드 덩이 · 규약 줄 밖)이 있다 - 제시 기록의 「다른 번호 목록」이다.
//     있으면 맨 번호 지시어(「1번」)는 결정의 보기인지 그 목록의 항목인지 몰라 후보까지만이다(judge.Presented.OtherList).
type ChatAsk struct {
	Decisions []ChatDecision
	Problems  []Problem
	Other     judge.AskShapeKind
	OtherList bool
}

// Shape 는 응답의 묻기 꼴 하나다: 결정이 있으면 choose, 결정으로 읽혔는데 못 쓰면 prose, 아니면 나머지 글의 꼴.
func (a ChatAsk) Shape() judge.AskShapeKind {
	switch {
	case len(a.Decisions) > 0:
		return judge.ShapeChoose
	case len(a.Problems) > 0:
		return judge.ShapeProse
	}
	return a.Other
}

// ChatAskOf 는 모델 응답 글 text 의 묻기 판정이다. 순수 함수다.
func ChatAskOf(text string) ChatAsk {
	bl := scanLines(text)
	var a ChatAsk
	drawn := map[int]bool{}
	accept := func(in DecisionInput, head, ground string, lines []int) {
		if probs := CheckDecision(in); len(probs) > 0 {
			a.Problems = append(a.Problems, probs...)
			return
		}
		a.Decisions = append(a.Decisions, ChatDecision{Input: in, Head: head, Around: aroundText(bl, lines), Ground: ground})
		for _, li := range lines {
			drawn[li] = true
		}
	}
	for _, g := range questionGroups(sectionsOf(bl)) {
		if d, at, head := buildDecision(g.q, g.opts, g.bg, g.rec, nil); d != nil {
			in := decisionInput(d)
			accept(in, head, askGround(in, in.Background), at)
		}
	}
	lr := newListReader(bl, drawn)
	for li := range bl.spans {
		if ld, ok := lr.decisionAt(li); ok {
			accept(ld.in, ld.in.Question, ld.ground, ld.lines)
		}
	}
	var rest []string
	for li := range bl.spans {
		if !drawn[li] {
			rest = append(rest, bl.text(li))
			a.OtherList = a.OtherList || lr.usable(li) && numberedLine(lr.lines[li])
		}
	}
	a.Other = judge.AskShape(strings.Join(rest, "\n"))
	return a
}

// aroundText 는 결정 덩이 줄 lines 와 그 첫 줄 바로 위의 빈 아닌 줄을 적힌 순서로 이은 글이다.
func aroundText(bl *bodyLines, lines []int) string {
	if len(lines) == 0 {
		return ""
	}
	at := slices.Clone(lines)
	slices.Sort(at)
	at = slices.Compact(at)
	for k := at[0] - 1; k >= 0; k-- {
		if strip(bl.text(k)) != "" {
			at = append([]int{k}, at...)
			break
		}
	}
	parts := make([]string, len(at))
	for i, k := range at {
		parts[i] = bl.text(k)
	}
	return strings.Join(parts, "\n")
}

// decisionInput 은 읽은 결정 묶음을 카드 쓰기 칸으로 옮긴다.
func decisionInput(d *Decision) DecisionInput {
	in := DecisionInput{Question: d.Question, Background: d.Background, Options: make([]OptionInput, 0, len(d.Options)),
		Recommend: RecommendInput{Name: d.Recommended, Why: d.Recommendation}}
	for _, o := range d.Options {
		in.Options = append(in.Options, OptionInput{Name: o.Name, Body: o.Body})
	}
	return in
}

// questionGroup 은 질문 절 하나와 다음 질문 절 전까지의 보기 · 배경(첫 절) · 추천(첫 절)이다.
type questionGroup struct {
	q, bg, rec *section
	opts       []*section
}

// questionGroups 는 결정 꼴 절을 질문 절마다 덩이로 나눈다. 첫 질문 절 앞의 절은 어느 질문의 것도 아니라 버린다(그 줄은 나머지 글에 남는다).
func questionGroups(secs []*section) []questionGroup {
	var out []questionGroup
	for _, s := range secs {
		if s.kind == sectionQuestion {
			out = append(out, questionGroup{q: s})
			continue
		}
		if len(out) == 0 {
			continue
		}
		g := &out[len(out)-1]
		switch {
		case s.kind == sectionOption:
			g.opts = append(g.opts, s)
		case s.kind == sectionBackground && g.bg == nil:
			g.bg = s
		case s.kind == sectionRecommend && g.rec == nil:
			g.rec = s
		}
	}
	return out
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

// ─── 표지 붙은 보기 목록 ──────────────────────────────────────────────────

// 보기 머리 종류다.
const (
	labelNum      = iota // 1. · 1)
	labelLatin           // A. · A)
	labelKo              // 가. · 가)
	labelParenKo         // (가)
	labelParenLat        // (A)
	labelCircled         // ①
)

// koLabels 는 한글 글자 머리의 차례다.
const koLabels = "가나다라마바사아자차카타파하"

var (
	// labelLineRE 는 보기 머리 줄이다: 들여쓰기, 목록 표(있어도 없어도), 굵게 열기(머리 앞), 머리, 나머지.
	labelLineRE = regexp.MustCompile(`^([ \t]*)(?:[-*•][ \t]+)?(\*\*)?[ \t]*(?:(\d{1,2})[.)][ \t]|([A-Z])[.)][ \t]|([` + koLabels +
		`])[.)][ \t]|\(([` + koLabels + `])\)[ \t]?|\(([A-Z])\)[ \t]?|([①-⑳])[ \t]?)[ \t]*(.+)$`)
	// bulletLineRE 는 머리 없는 목록 줄이다(같은 들여쓰기에 끼면 머리가 섞인 목록이다).
	bulletLineRE = regexp.MustCompile(`^([ \t]*)(?:[-*•]|\d{1,2}[.)])[ \t]+`)
	// optionsLabelRE 는 「보기:」만인 줄이다(목록과 그 위 물음 사이에 끼어도 건너뛴다).
	optionsLabelRE = regexp.MustCompile(`^[ \t]*(?:[-*•][ \t]+)?(?:\*\*)?[ \t]*보기[ \t]*[:：]?[ \t]*(?:\*\*)?[ \t]*[:：]?[ \t]*$`)
	// recMarkRE 는 보기의 추천 표지다(「(추천)」 · 「(제 추천)」).
	recMarkRE = regexp.MustCompile(`\((?:제 )?추천\)`)
	// optionSepRE 는 굵게 없는 보기에서 이름과 설명을 가르는 첫 구분이다.
	optionSepRE = regexp.MustCompile(`[:：][ \t]|[ \t][—–-][ \t]`)
)

// listLine 은 줄 하나의 목록 해석이다.
type listLine struct {
	blank  bool
	indent int
	label  bool // 보기 머리 줄
	kind   int
	idx    int    // 머리 차례(0부터)
	head   string // 머리 글자(「A」 · 「가」 - 이름 앞에 남길 것, 번호 · 원 숫자는 빈 글)
	bold   bool   // 머리 앞에서 굵게가 열렸다
	rest   string // 머리 뒤 글
	bullet bool   // 머리 없는 목록 줄
}

// listReader 는 응답 줄의 목록 해석과, 이미 다른 결정이 가져간 줄(drawn)이다.
type listReader struct {
	bl    *bodyLines
	lines []listLine
	drawn map[int]bool
}

func newListReader(bl *bodyLines, drawn map[int]bool) *listReader {
	lr := &listReader{bl: bl, drawn: drawn, lines: make([]listLine, len(bl.spans))}
	for li := range bl.spans {
		lr.lines[li] = parseListLine(bl.text(li))
	}
	return lr
}

// usable 은 목록 · 물음 읽기에 쓸 수 있는 줄인가다(코드 덩이 · 규약 줄 · 다른 결정이 가져간 줄은 아니다).
func (lr *listReader) usable(li int) bool {
	return !lr.bl.fenced[li] && !lr.bl.owned[li] && !lr.drawn[li]
}

// parseListLine 은 줄 하나를 목록 줄로 읽는다.
func parseListLine(line string) listLine {
	if strip(line) == "" {
		return listLine{blank: true}
	}
	ind := indentOf(line)
	m := labelLineRE.FindStringSubmatch(line)
	if m == nil {
		return listLine{indent: ind, bullet: bulletLineRE.MatchString(line)}
	}
	l := listLine{indent: ind, label: true, bold: m[2] != "", rest: m[9]}
	switch {
	case m[3] != "":
		n, _ := strconv.Atoi(m[3])
		l.kind, l.idx = labelNum, n-1
	case m[4] != "":
		l.kind, l.idx, l.head = labelLatin, int(m[4][0]-'A'), m[4]
	case m[5] != "":
		l.kind, l.idx, l.head = labelKo, koLabelIndex(m[5]), m[5]
	case m[6] != "":
		l.kind, l.idx, l.head = labelParenKo, koLabelIndex(m[6]), m[6]
	case m[7] != "":
		l.kind, l.idx, l.head = labelParenLat, int(m[7][0]-'A'), m[7]
	default:
		r, _ := utf8.DecodeRuneInString(m[8])
		l.kind, l.idx = labelCircled, int(r-'①')
	}
	return l
}

// numberedLine 은 줄 l 이 번호 머리 목록 줄(숫자 · 원 숫자)인가다.
func numberedLine(l listLine) bool {
	return l.label && (l.kind == labelNum || l.kind == labelCircled)
}

func koLabelIndex(s string) int {
	r, _ := utf8.DecodeRuneInString(s)
	return strings.IndexRune(koLabels, r) / utf8.RuneLen(r)
}

// indentOf 는 줄 앞 공백 너비다(탭은 4).
func indentOf(line string) int {
	n := 0
	for _, r := range line {
		switch r {
		case ' ':
			n++
		case '\t':
			n += 4
		default:
			return n
		}
	}
	return n
}

// listOption 은 목록에서 읽은 보기 하나다.
type listOption struct {
	name, body string
	rec        bool
	ask        bool // 항목이 묻는 말이다(보기가 아니라 정할 거리)
}

// optionOf 는 보기 머리 줄 l 의 이름 · 설명 · 추천 표지다. 굵게 덩이가 있으면 그것이 이름, 없으면 첫 구분(「: 」 · 「 — 」) 앞이 이름이다.
func optionOf(l listLine) listOption {
	rest, bold := l.rest, l.bold
	if !bold && strings.HasPrefix(rest, "**") {
		rest, bold = rest[2:], true
	}
	var name, body string
	if i := strings.Index(rest, "**"); bold && i >= 0 {
		name, body = rest[:i], rest[i+2:]
	} else if loc := optionSepRE.FindStringIndex(rest); loc != nil {
		name, body = rest[:loc[0]], rest[loc[1]:]
	} else {
		name = rest
	}
	trimName := func(s string) string { return strings.TrimRight(strip(s), ":：.") }
	name, body = trimName(name), strip(body)
	var o listOption
	if mk := recMarkRE.FindStringIndex(name); mk != nil && (mk[0] == 0 || mk[1] == len(name)) {
		o.rec, name = true, trimName(name[:mk[0]]+name[mk[1]:])
	}
	body = strip(strings.TrimLeft(body, ":："))
	if mk := recMarkRE.FindStringIndex(body); mk != nil && mk[0] == 0 {
		o.rec, body = true, strip(strings.TrimLeft(strip(body[mk[1]:]), ":："))
	}
	o.ask = judge.IndirectAsk(name)
	for _, part := range []string{name, recMarkRE.ReplaceAllString(body, "")} {
		for _, s := range judge.Sentences(part) {
			o.ask = o.ask || judge.AskScore(s) > 0
		}
	}
	o.name, o.body = name, body
	if l.head != "" {
		o.name = l.head + ". " + name // 글자 머리는 보기 이름에 남긴다 - 「A」 · 「가」 답이 이름 머리로 맞는다
	}
	return o
}

// listDecision 은 목록에서 읽은 결정 덩이와 그것이 가져간 줄이다.
type listDecision struct {
	in     DecisionInput
	ground string
	lines  []int
}

// decisionAt 은 줄 li 에서 시작하는 표지 붙은 보기 목록이 결정이면 그 덩이다.
func (lr *listReader) decisionAt(li int) (listDecision, bool) {
	l := lr.lines[li]
	if !l.label || l.idx != 0 || !lr.usable(li) {
		return listDecision{}, false
	}
	var opts []listOption
	var lines []int
	var bodies [][]string
	end := li
	next := 0
	for j := li; j < len(lr.lines); j++ {
		x := lr.lines[j]
		switch {
		case x.blank:
			continue
		case !lr.usable(j):
		case x.indent > l.indent && len(opts) > 0: // 항목 이어짐(설명 · 아래 목록)
			bodies[len(bodies)-1] = append(bodies[len(bodies)-1], strip(lr.bl.text(j)))
			lines, end = append(lines, j), j
			continue
		case x.indent == l.indent && x.label && x.kind == l.kind && x.idx == next:
			o := optionOf(x)
			if o.ask {
				return listDecision{}, false
			}
			opts, bodies, next = append(opts, o), append(bodies, nil), next+1
			lines, end = append(lines, j), j
			continue
		case x.indent == l.indent && (x.label || x.bullet): // 머리가 섞였거나 차례가 아니다
			return listDecision{}, false
		}
		break
	}
	if len(opts) < OptionsMin {
		return listDecision{}, false
	}
	question, background, ctx, ok := lr.askContext(li, l.indent)
	if !ok {
		return listDecision{}, false
	}
	in := DecisionInput{Question: question, Background: background}
	recs := 0
	for i, o := range opts {
		body := strings.Join(append([]string{o.body}, bodies[i]...), "\n")
		if strip(body) == "" {
			body = o.name
		}
		in.Options = append(in.Options, OptionInput{Name: o.name, Body: strip(body)})
		if o.rec {
			recs++
			in.Recommend = RecommendInput{Name: o.name, Why: strip(body)}
		}
	}
	if recs > 1 { // 추천 표지 둘 이상 - 어느 것이 추천인지 모른다
		return listDecision{}, false
	}
	topic := lr.topicAbove(ctx, l.indent)
	ground := askGround(in, topic, background)
	if topic != "" { // 주제 문단은 카드 배경 앞머리에 싣는다 - 물음 줄이 「어느 쪽으로 할까요?」뿐이면 보드에서 무엇을 묻는지는 이 문단뿐이다
		in.Background = strings.TrimRightFunc(topic+"\n\n"+background, isSpace) // 배경이 비면 주제 문단만(끝 빈 줄 없이)
	}
	lines = append(append(lines, ctx...), lr.trailingAsk(end, question, opts)...)
	return listDecision{in: in, ground: ground, lines: lines}, true
}

// topicAbove 는 들여 쓰지 않은 목록의 물음 문단(ctx - 목록 위 줄들) 바로 위 문단, 곧 빈 줄 하나 위까지의 주제 문단 글이다(「배포 시점을
// 정해야 합니다.」 · 「## 백업 시점」). 물음 줄이 「어느 쪽으로 할까요?」뿐이면 무엇을 묻는지는 이 문단에 있다. 들여 쓴 목록(위 항목이
// 물음)은 그 항목이 둘레다(빈 글).
func (lr *listReader) topicAbove(ctx []int, ind int) string {
	if ind > 0 || len(ctx) == 0 {
		return ""
	}
	var parts []string
	for _, k := range lr.paragraphBefore(slices.Min(ctx)) {
		parts = append(parts, strings.TrimLeft(strip(lr.bl.text(k)), "# "))
	}
	return strings.Join(parts, "\n")
}

// askContext 는 목록(첫 항목 줄 li, 들여쓰기 ind) 바로 위의 묻는 말이다: 들여 쓴 목록이면 위 항목(「보기:」 줄은 건너뜀), 아니면 바로 앞
// 문단. 그 글의 질문은 contextAsk 가 고른다(굵게 제목이 묻는 말이면 그것). 질문 · 배경 · 가져갈 줄을 낸다.
func (lr *listReader) askContext(li, ind int) (string, string, []int, bool) {
	var ctx []int
	labeled := false
	if ind > 0 {
		k := lr.parentOf(li, ind)
		if k >= 0 && optionsLabelRE.MatchString(lr.bl.text(k)) {
			ctx, labeled = append(ctx, k), true
			k = lr.parentOf(k, lr.lines[k].indent)
		}
		if k < 0 {
			return "", "", nil, false
		}
		ctx = append(ctx, k)
		text := strip(lr.bl.text(k))
		if m := labelLineRE.FindStringSubmatch(lr.bl.text(k)); m != nil {
			text = strip(m[9])
		} else if loc := bulletLineRE.FindStringIndex(lr.bl.text(k)); loc != nil {
			text = strip(lr.bl.text(k)[loc[1]:])
		}
		q, ok := contextAsk(text, labeled)
		return q, cleanAsk(text), ctx, ok
	}
	para := lr.paragraphBefore(li)
	if len(para) > 0 && len(para) == 1 && optionsLabelRE.MatchString(lr.bl.text(para[0])) {
		ctx, labeled = append(ctx, para...), true
		para = lr.paragraphBefore(para[0])
	}
	if len(para) == 0 {
		return "", "", nil, false
	}
	parts := make([]string, len(para))
	for i, k := range para {
		parts[i] = strings.TrimLeft(strip(lr.bl.text(k)), "# ")
	}
	text := strings.Join(parts, "\n")
	q, ok := contextAsk(text, labeled)
	return q, cleanAsk(text), append(ctx, para...), ok
}

// contextAsk 는 목록 앞 글 text 의 질문이다. 질문은 마지막 문장이 묻는 말이면 그 문장, 아니면 굵게 제목(글 머리의 「**…**」)이 묻는
// 말일 때 그것이다. 그리고:
//   - 글에 묻는 문장이 둘 이상이면 아니다 - 어느 물음의 보기인지 모르고, 고르지 않은 물음이 「다른 질문」에서 사라진다.
//   - 목록이 「보기:」 줄로 보기임을 밝히지 않았으면 질문이 고르는 물음(judge.ChooseAsk)이어야 한다 - 예/아니오 · 확인 요청(「다음 순서로
//     진행할까요?」 · 「바뀐 것을 확인해 주시겠어요?」) 뒤 목록은 보기가 아니라 단계 · 변경 목록이다.
func contextAsk(text string, labeled bool) (string, bool) {
	sents := judge.Sentences(strings.ReplaceAll(text, "**", ""))
	asks := 0
	for _, x := range sents {
		if judge.AskScore(x) > 0 {
			asks++
		}
	}
	q := ""
	if len(sents) > 0 && judge.AskScore(sents[len(sents)-1]) > 0 {
		q = sents[len(sents)-1]
	} else if strings.HasPrefix(text, "**") {
		if i := strings.Index(text[2:], "**"); i >= 0 && judge.AskScore(text[2:2+i]) > 0 {
			q = text[2 : 2+i]
		}
	}
	if q == "" || asks != 1 || !labeled && !judge.ChooseAsk(q) {
		return "", false
	}
	return cleanAsk(q), true
}

// parentOf 는 줄 li 위에서 들여쓰기가 ind 보다 얕은 가장 가까운 비지 않은 줄이다(쓸 수 없는 줄을 만나면 -1).
func (lr *listReader) parentOf(li, ind int) int {
	for k := li - 1; k >= 0; k-- {
		switch x := lr.lines[k]; {
		case x.blank:
		case !lr.usable(k):
			return -1
		case x.indent < ind:
			return k
		}
	}
	return -1
}

// paragraphBefore 는 줄 li 바로 위의 문단(빈 줄을 건너뛴 뒤 이어진 비지 않은 줄들, 위에서 아래 순서)이다.
func (lr *listReader) paragraphBefore(li int) []int {
	k := li - 1
	for k >= 0 && lr.lines[k].blank {
		k--
	}
	var out []int
	for ; k >= 0 && !lr.lines[k].blank && lr.usable(k); k-- {
		out = append([]int{k}, out...)
	}
	return out
}

// trailingAsk 는 목록 끝 줄 end 바로 뒤 문단이 그 결정의 질문을 되묻는 한 문장짜리 고르는 물음(judge.ChooseAsk)이면 그 줄들이다 - 그
// 결정의 질문을 되물은 것이라 「다른 질문」으로 세지 않는다. 되묻는 문장은 reasks 가 가른다. 예/아니오 물음(「그리고 서버도 올릴까요?」)과
// 제 거리를 묻는 고르는 물음(「별도로 로그 보존은 7일 또는 30일 중 어느 쪽으로 할까요?」)은 다른 일을 묻는 것이라 나머지 글에 남긴다 -
// 삼키면 다른 질문이 있는데 일반 지시어가 이 결정으로 확정된다.
func (lr *listReader) trailingAsk(end int, question string, opts []listOption) []int {
	k := end + 1
	for k < len(lr.lines) && lr.lines[k].blank {
		k++
	}
	var para []string
	var out []int
	for ; k < len(lr.lines) && !lr.lines[k].blank && lr.usable(k); k++ {
		para, out = append(para, strip(lr.bl.text(k))), append(out, k)
	}
	if s := judge.Sentences(strings.Join(para, " ")); len(s) == 1 && judge.ChooseAsk(s[0]) && reasks(s[0], question, opts) {
		return out
	}
	return nil
}

// reaskWords 는 되묻는 문장에서 내용으로 세지 않는 낱말이다(이음 · 지시 대명 꼴 · 고르기를 청하는 동사 - 「그럼 둘 중 어느 쪽이
// 좋을까요?」 · 「둘 중 어떤 게 더 나을까요?」 · 「둘 중 하나를 골라 주세요」). 목록 뒤 되물음 흡수(reasks)와 「같은 질문」 근거에서 빼는
// 일반 물음(genericAsk)이 이 한 표를 쓴다.
var reaskWords = []string{"그럼", "그러면", "그래서", "자", "이제", "결국", "둘", "셋", "넷", "중", "중에", "중에서", "어느", "어떤", "어떻게",
	"무엇", "뭐", "뭘", "쪽", "것", "걸", "거", "게", "더", "위", "위의", "이", "보기", "안", "하나", "옵션", "방향", "방식", "선택지", "골라",
	"정해", "선택해", "결정해", "알려"}

// reaskParticles 는 낱말 끝에서 걷는 조사다(긴 것 먼저).
var reaskParticles = []string{"으로", "에서", "와", "과", "은", "는", "이", "가", "을", "를", "로", "에", "의", "도", "만"}

// reaskChoiceStems 는 「~할지」 고르기 서술(「어느 쪽으로 진행할지 알려 주세요」)의 앞 줄기다 - 고르는 뜻만 있고 새 거리가 아니다.
var reaskChoiceStems = []string{"", "진행", "선택", "결정", "적용", "채택"}

// reasks 는 목록 뒤 문장 sent 가 결정(질문 question · 보기 opts)을 되묻는가다: 서술어가 고르기 서술어이고 나머지가 지시 대명 꼴 · 질문 ·
// 보기 이름 · 보기 수 안의 순번 낱말뿐이다(reaskOnly). 새 거리(「로그 보존」 · 「7일」)를 들이는 낱말이 하나라도 있거나 서술어가 비교 ·
// 평가(「어느 쪽이 더 위험할까요?」)면 다른 질문이다. 순수 함수다.
func reasks(sent, question string, opts []listOption) bool {
	names := make([]string, 0, len(opts)+1)
	names = append(names, question)
	for _, o := range opts {
		names = append(names, o.name)
	}
	return reaskOnly(sent, names, len(opts))
}

// genericAsk 는 결정 in 의 묻는 문장 sent 가 일반 물음(「어느 쪽으로 할까요?」 · 「빠른 길과 느린 길 중 어떤 게 나을까요?」)인가다: 지시
// 대명 꼴 · 보기 이름 · 보기 수 안의 순번 낱말뿐이라 무엇을 묻는지 말하지 않는다. 보기가 같은 두 질문이 이 줄로 같은 질문이 되면 안 된다.
// 순수 함수다.
func genericAsk(sent string, in DecisionInput) bool {
	if judge.AskScore(sent) <= 0 {
		return false
	}
	names := make([]string, 0, len(in.Options))
	for _, o := range in.Options {
		names = append(names, o.Name)
	}
	return reaskOnly(sent, names, len(in.Options))
}

// reaskPredicates 는 고르기를 청하는 서술어의 머리다(「할까요」 · 「갈까요」 · 「진행할까요」 · 「고를까요」 · 「나을까요」 · 「좋으세요」 ·
// 「원하세요」 · 「알려 주세요」의 「알려」). 비교 · 평가 서술어(「위험할까요」 · 「빠를까요」 · 「안전할까요」)는 보기의 성질을 묻는 다른
// 질문이라 없다 - 그 물음 뒤 「1번」은 이 결정의 답이 아닐 수 있다.
var reaskPredicates = []string{"할", "하시", "하실", "해", "갈", "가실", "가시", "가요", "진행", "고르", "고를", "골라", "정할", "정하", "정해",
	"선택", "결정", "나을", "나으", "낫", "좋을", "좋으", "좋겠", "괜찮", "원하", "알려"}

// reaskAux 는 서술어 뒤에 붙는 보조 낱말이다(「알려 주세요」 · 「골라 주시겠어요」 - 서술어는 그 앞 낱말이다).
var reaskAux = []string{"주세요", "주시겠어요", "주실래요", "주시겠습니까", "줘", "줘요", "주십시오"}

// reaskOnly 는 문장 sent 가 서술어(마지막 낱말 - 보조 낱말이면 그 앞까지)가 고르기 서술어(reaskPredicates)이거나 지시 대명 꼴(「어느
// 쪽?」)이고, 서술어를 뺀 낱말마다 조사를 걷은 줄기가 지시 대명 꼴(reaskWords) · 「~할지」 고르기 서술 · 보기 n 개 안의 번호 · 글자
// 순번(「1번」 · 「2안」 · 「A안」 - judge.OrdinalWithin)이거나 hay 의 어느 글에 그대로 나오는 낱말뿐인가다. 순수 함수다.
func reaskOnly(sent string, hay []string, n int) bool {
	flat := make([]string, len(hay))
	for i, h := range hay {
		flat[i] = strings.ReplaceAll(h, " ", "")
	}
	words := strings.Fields(strings.TrimRight(strings.ReplaceAll(sent, "**", ""), "?？.!。 "))
	if len(words) > 1 && slices.Contains(reaskAux, words[len(words)-1]) {
		words = words[:len(words)-1]
	}
	if len(words) == 0 {
		return false
	}
	pred := words[len(words)-1]
	if !slices.ContainsFunc(reaskPredicates, func(p string) bool { return strings.HasPrefix(pred, p) }) && !slices.Contains(reaskWords, pred) {
		return false
	}
	for _, w := range words[:len(words)-1] {
		st := strings.Trim(w, ",.:;·「」\"'()")
		for _, p := range reaskParticles {
			if t, ok := strings.CutSuffix(st, p); ok && t != "" {
				st = t
				break
			}
		}
		if st == "" || slices.Contains(reaskWords, st) || judge.OrdinalWithin(st, n) {
			continue
		}
		if v, ok := strings.CutSuffix(st, "할지"); ok && slices.Contains(reaskChoiceStems, v) {
			continue
		}
		if !slices.ContainsFunc(flat, func(h string) bool { return strings.Contains(h, st) }) {
			return false
		}
	}
	return true
}

// askGround 는 결정 in 의 「같은 질문」 근거다: 둘레 글 around(목록 위 주제 문단 · 물음 문단 · 배경 절)와 질문의 문장 가운데 일반 물음
// (genericAsk)을 뺀 것을 적힌 순서로 겹침 없이 이은 한 줄(굵게 · 제목 표지 걷음). 「배포 시점을 정해야 합니다. / 어느 쪽으로 할까요?」의
// 근거는 「배포 시점을 정해야 합니다.」다 - 같은 「어느 쪽으로 할까요?」 줄의 백업 시점 질문과 갈린다. 일반 물음 줄뿐이면 빈 글(근거 없음)이다.
// 순수 함수다.
func askGround(in DecisionInput, around ...string) string {
	var out []string
	for _, text := range append(slices.Clone(around), in.Question) {
		for _, line := range strings.Split(strings.ReplaceAll(text, "**", ""), "\n") {
			for _, sent := range judge.Sentences(strings.TrimLeft(strip(line), "# ")) {
				if sent = strip(sent); sent != "" && !slices.Contains(out, sent) && !genericAsk(sent, in) {
					out = append(out, sent)
				}
			}
		}
	}
	return strings.Join(out, " ")
}

// cleanAsk 는 질문 · 배경 글에서 굵게 표지를 걷는다.
func cleanAsk(s string) string { return strip(strings.ReplaceAll(s, "**", "")) }
