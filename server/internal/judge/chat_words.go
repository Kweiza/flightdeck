package judge

import (
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
)

// 채팅 답의 낱말 표 - 정규화 · 어미 · 조사 · 순번 · 보기 이름 머리. 판정(chat_answer.go)이 읽는 순수 표와 함수만 둔다.

// ─── 정규화 ───────────────────────────────────────────────────────────────

// answerTailPunct 는 정규화가 끝에서 걷는 문장부호다. 물음표는 걷지 않는다 - 「A?」 · 「추천대로?」는 고름이 아니라 되물음이다(asksBack).
const answerTailPunct = ".!~。！…,·"

// normalizeAnswer 는 NFC → 공백 접기 → 끝 문장부호 걷기다. 둘째 값은 원문에서 앞뒤 공백을 뺀 범위다.
func normalizeAnswer(text string) (string, Span) {
	start := len(text) - len(strings.TrimLeftFunc(text, unicode.IsSpace))
	end := len(strings.TrimRightFunc(text, unicode.IsSpace))
	if end < start {
		end = start
	}
	s := foldSpaces(norm.NFC.String(text))
	for {
		t := strings.TrimRightFunc(strings.TrimRight(s, answerTailPunct), unicode.IsSpace)
		if t == s {
			break
		}
		s = t
	}
	return s, Span{Start: start, End: end}
}

// asksBack 는 정규화한 글이 물음표로 끝나나다 - 되묻는 글은 어느 보기의 답도 아니다.
func asksBack(n string) bool { return strings.HasSuffix(n, "?") || strings.HasSuffix(n, "？") }

// foldSpaces 는 공백 덩이를 공백 하나로 접고 앞뒤를 걷는다.
func foldSpaces(s string) string { return strings.Join(strings.Fields(s), " ") }

// nameKey 는 보기 이름을 프롬프트와 같은 꼴(NFC · 공백 접기)로 만든다.
func nameKey(s string) string { return foldSpaces(norm.NFC.String(s)) }

// intactText 는 원문이 온전한 UTF-8 이고 치환 문자를 품지 않았나다 - 치환 문자는 정체성 증거가 아니다.
func intactText(s string) bool {
	return utf8.ValidString(s) && !strings.ContainsRune(s, utf8.RuneError)
}

// ─── 어미 · 조사 ──────────────────────────────────────────────────────────

// answerEndings 는 지시어 뒤 어미다(긴 것 먼저). answerParticles 는 지시어 뒤 조사다. 어미를 먼저 걷고 조사를 걷는다 - 「A로 해」에서
// 「해」를 떼야 「A로」의 「로」가 조사로 남는다. roParticles 는 「~로 하다」 꼴의 조사다(동사 꼬리 · 한 글자 한글 순번이 요구한다).
var (
	answerEndings = []string{"대로 해", "해 주세요", "해주세요", "해 줘", "해줘", "해요", "하자", "할게", "할래", "합시다", "하죠",
		"진행해", "진행", "갑시다", "가자", "해", "가", "요"}
	answerParticles = []string{"으로", "대로", "로", "가", "이", "를", "을"}
	roParticles     = []string{"으로", "대로", "로"}
	// verbTailRE 는 「<지시어>로 <동사 한 덩이>」 꼴이다(「1번으로 만들어줘」 · 「A로 계속해」 · 「B로 짓자」). 앞은 반드시 로 · 으로 · 대로로
	// 끝나야 한다 - 「B를 빼줘」(목적어 + 동사)는 고름이 아니다. 동사는 choiceVerb 가 고른다.
	verbTailRE = regexp.MustCompile(`^(.+?(?:으로|대로|로)) (\S+(?: ?(?:줘|주세요|줘요|봐))?)$`)
	// choiceVerbStems 는 고르는 뜻이 분명한 동사 줄기다(「하다」 꼴 - 진행하다 · 결정하다 …). 가정 · 비교 · 검토 · 설명 · 생각처럼 고르지 않고
	// 다루기만 하는 동사는 넣지 않는다 - 「A로 가정해」가 「A로 해」와 같은 확정이 되면 안 된다.
	choiceVerbStems = []string{"", "진행", "선택", "결정", "확정", "계속", "채택", "적용", "정", "택"}
	// choiceVerbHaTails 는 「하다」 꼴 줄기 뒤 어미다.
	choiceVerbHaTails = []string{"해", "해요", "하자", "할게", "할게요", "할께", "할께요", "할래", "합시다", "하죠", "하겠습니다", "해줘", "해 줘",
		"해줘요", "해 줘요", "해주세요", "해 주세요"}
	// choiceVerbForms 는 「하다」 꼴이 아닌 고르는 동사의 꼴이다(가다 · 고르다 · 만들다 · 짓다 · 쓰다 · 적다 · 부탁하다)와, 동사 없이 끝낸
	// 고르는 명사(「A로 결정」 · 「A로 확정」).
	choiceVerbForms = []string{"가", "가요", "가자", "가죠", "갈게", "갑시다", "골라", "골라줘", "골라 줘", "골라요", "고를게", "만들어", "만들어줘",
		"만들어 줘", "만들자", "지어", "지어줘", "지어 줘", "짓자", "써", "써줘", "써 줘", "쓰자", "적어", "적어줘", "적어 줘", "적자", "부탁해",
		"부탁해요", "부탁합니다", "부탁드려요", "부탁드립니다", "결정", "확정", "선택", "채택"}
)

// choiceVerb 는 v 가 고르는 뜻이 분명한 동사 한 덩이인가다(허용 목록 - choiceVerbStems × choiceVerbHaTails, choiceVerbForms).
func choiceVerb(v string) bool {
	if slices.Contains(choiceVerbForms, v) {
		return true
	}
	for _, st := range choiceVerbStems {
		if tail, ok := strings.CutPrefix(v, st); ok && slices.Contains(choiceVerbHaTails, tail) {
			return true
		}
	}
	return false
}

// answerStem 은 지시 꼴 글에서 어미 · 조사를 뗀 줄기 하나다. bare 는 아무것도 안 뗐다, ro 는 조사 로 · 으로 · 대로를 뗐다.
type answerStem struct {
	text     string
	bare, ro bool
}

// answerStems 는 지시 꼴 글 s 의 줄기 후보다(안 뗀 것 포함, 빈 줄기 뺌). 어미 → 조사 순서이고, 같은 줄기가 여러 길로 나오면 표지를 합친다.
func answerStems(s string) []answerStem {
	var out []answerStem
	add := func(v string, bare, ro bool) {
		if v = strings.TrimSpace(v); v == "" {
			return
		}
		if i := slices.IndexFunc(out, func(x answerStem) bool { return x.text == v }); i >= 0 {
			out[i].bare, out[i].ro = out[i].bare || bare, out[i].ro || ro
			return
		}
		out = append(out, answerStem{text: v, bare: bare, ro: ro})
	}
	for _, e := range append([]string{""}, answerEndings...) {
		s1, ok := strings.CutSuffix(s, e)
		if !ok {
			continue
		}
		s1 = strings.TrimSpace(s1)
		for _, p := range append([]string{""}, answerParticles...) {
			if s2, ok := strings.CutSuffix(s1, p); ok {
				add(s2, e == "" && p == "", slices.Contains(roParticles, p))
			}
		}
	}
	if m := verbTailRE.FindStringSubmatch(s); m != nil && choiceVerb(m[2]) {
		for _, p := range roParticles {
			if s2, ok := strings.CutSuffix(m[1], p); ok {
				add(s2, false, true)
				break
			}
		}
	}
	return out
}

// ─── 일반 답 낱말 ─────────────────────────────────────────────────────────

var (
	// yesWords 는 「응」 류다(설계 3.4.3 의 넷 - 승격 조건 (3)이 이 넷만 받는다).
	yesWords     = []string{"예", "응", "ㅇㅇ", "그래"}
	deferWords   = []string{"나중에", "보류", "이따가", "다음에", "나중에 하자", "보류해", "보류하자", "나중에 봐", "일단 보류"}
	declineWords = []string{"버려", "버려줘", "버려 줘", "버리자", "버려요"}
	// correctPrefixes · correctSuffixes 는 정정 꼴이다(「아니 B」 · 「B로 바꿔」).
	correctPrefixes = []string{"아니 ", "아니야 ", "아니다 ", "아냐 ", "아니요 "}
	correctSuffixes = []string{"바꿔 주세요", "바꿔주세요", "바꿔 줘", "바꿔줘", "바꿔", "바꾸자", "정정해", "정정", "변경해", "변경", "고쳐 줘", "고쳐줘", "고쳐"}
	// condMarkers 는 지시 꼴 뒤에 조건 · 덧붙임을 잇는 말이다.
	condMarkers = []string{" 하되 ", "하되 ", " 하고 ", "하고 ", ",", " 그리고 ", " 근데 ", " 다만 ", " 단 ", " but ", " and ", "인데 ", "는데 ", "지만 "}
	echoRE      = regexp.MustCompile(`^결정 기록 ?[:：] ?(\S+) ?= ?(.+)$`)
	// quantityRE 는 묶음 꼴의 수량 머리다: 「넷 다」 · 「4장 다」 · 「전부」 · 「다」.
	quantityRE = regexp.MustCompile(`^(?:(둘|셋|넷|다섯|여섯|일곱|여덟|[2-8] ?(?:장|개)) ?(?:다|모두)|(전부 다|모두 다|전부|모두|다)) (.+)$`)
	quantityKo = map[string]int{"둘": 2, "셋": 3, "넷": 4, "다섯": 5, "여섯": 6, "일곱": 7, "여덟": 8}
	// numListRE 는 쉼표로 이은 번호 나열(「1,2,3 모두 해」)이다 - 여러 질문에 한꺼번에 답한 글이라 한 보기의 고름이 아니다.
	numListRE = regexp.MustCompile(`^\d{1,2}(?: ?[,，、] ?\d{1,2})+(?: |$)`)
)

func oneOf(s string, words []string) bool {
	for _, w := range words {
		if strings.EqualFold(s, w) {
			return true
		}
	}
	return false
}

// selfNameRunes 는 서술형 보기 이름이 자기 식별 지시어가 되는 최소 길이(공백 뺀 룬)다. 「진행」 · 「중단」 같은 짧은 이름은 대화의 다른
// 물음에 대한 흔한 답과 겹친다 - 그런 이름은 일반 지시어처럼 제시 근거가 있어야 exact 다.
const selfNameRunes = 4

// selfName 은 보기 이름 name 이 자기 식별 지시어가 될 만한가다: 공백 뺀 길이가 selfNameRunes 이상이고 일반 답 낱말(응 류 · 보류 · 버림 ·
// 어미 · 번호 · 글자 순번 · 추천)이 아니다.
func selfName(name string) bool {
	if utf8.RuneCountInString(strings.ReplaceAll(name, " ", "")) < selfNameRunes {
		return false
	}
	return !oneOf(name, deferWords) && !oneOf(name, declineWords) && !slices.Contains(answerEndings, name) && !generalToken(name)
}

// ─── 순번 ─────────────────────────────────────────────────────────────────

// ordinal 은 일반 지시어 번호 · 글자 순번이다. idx 는 순서(0부터, 순서로 맞추지 않으면 -1), head 는 보기 이름 머리로 맞출 글자(없으면 빈
// 글), ko 는 한 글자 한글 순번이다.
type ordinal struct {
	idx  int
	head string
	ko   bool
}

var (
	numOrdRE   = regexp.MustCompile(`^(\d{1,2}) ?(?:번째|번|안)?$`)
	latinOrdRE = regexp.MustCompile(`^([A-Za-z])안?$`)
	// koLetters 는 한 글자 한글 순번이다. 「다」는 뺀다 - 「다」 · 「다해」는 수량(전부)이다. 한 글자 한글은 순서로 맞추지 않고 보기 이름
	// 머리(「가.」 · 「가안」)로만 맞춘다 - 「가」 · 「나가」 · 「가요」 같은 일상어가 순서로 읽히면 안 된다.
	koLetters  = []rune("가나라마바사아자차카타파하")
	koOrdinals = map[string]int{"첫째": 0, "첫번째": 0, "첫 번째": 0, "하나": 0, "둘째": 1, "두번째": 1, "두 번째": 1, "셋째": 2, "세번째": 2,
		"세 번째": 2, "넷째": 3, "네번째": 3, "네 번째": 3, "다섯째": 4, "다섯번째": 4, "다섯 번째": 4}
)

// ordinalOf 는 s 가 번호 · 글자 순번이면 그 값이다.
func ordinalOf(s string) (ordinal, bool) {
	if m := numOrdRE.FindStringSubmatch(s); m != nil {
		n, _ := strconv.Atoi(m[1])
		if n >= 1 {
			return ordinal{idx: n - 1, head: m[1]}, true
		}
		return ordinal{}, false
	}
	if m := latinOrdRE.FindStringSubmatch(s); m != nil {
		u := strings.ToUpper(m[1])
		return ordinal{idx: int(u[0] - 'A'), head: u}, true
	}
	if i, ok := koOrdinals[s]; ok {
		return ordinal{idx: i}, true
	}
	rs := []rune(s)
	if len(rs) == 1 && rs[0] >= '①' && rs[0] <= '⑳' {
		return ordinal{idx: int(rs[0] - '①'), head: s}, true
	}
	if (len(rs) == 1 || len(rs) == 2 && rs[1] == '안') && slices.Contains(koLetters, rs[0]) {
		return ordinal{idx: -1, head: string(rs[0]), ko: true}, true
	}
	return ordinal{}, false
}

// OrdinalWithin 은 낱말 s 가 보기 n 개 안을 가리키는 번호 · 글자 순번(「1번」 · 「2안」 · 「A」 · 「A안」 · 「①」 · 「첫째」 · 「가안」)인가다.
// 한 글자 한글은 「안」이 붙은 꼴만 센다 - 맨 「가」 · 「나」는 일상어다. 순수 함수다.
func OrdinalWithin(s string, n int) bool {
	o, ok := ordinalOf(s)
	switch {
	case !ok:
		return false
	case o.ko:
		rs := []rune(s)
		i := strings.IndexRune("가나다라마바사아자차카타파하", rs[0]) / utf8.RuneLen(rs[0])
		return len(rs) == 2 && i < n
	}
	return o.idx < n
}

// koOrdinalStem 은 줄기 st 가 한 글자 한글 순번으로 읽혀도 되나다: 그 글자만 쳤거나(「나」) 조사 로 · 으로 · 대로가 붙었을 때(「나로 해」)만.
// 「나가」 · 「가요」 · 「나 해」는 일상어다.
func koOrdinalStem(st answerStem) bool {
	o, ok := ordinalOf(st.text)
	return !ok || !o.ko || st.bare || st.ro
}

// koBareStem 은 줄기 st 가 맨 한 글자 한글 순번인가다(「가」 · 「나」 그 글자만). 보기 머리가 「가.」 · 「나.」여도 맨 글자는 「가(go)」 ·
// 「나(I)」 같은 일상어와 겹쳐 후보까지만이다 - 조사 · 접미가 붙은 꼴(「나로 해」 · 「가안」)만 확정할 수 있다. 영어 한 글자(「A」)는 관사 ·
// 대명사 꼴을 따로 거르므로 여기 들지 않는다.
func koBareStem(st answerStem) bool {
	o, ok := ordinalOf(st.text)
	return ok && o.ko && st.bare && utf8.RuneCountInString(st.text) == 1
}

// numberStem 은 s 가 번호 지시어인가다: 숫자(「1」 · 「2번」 · 「3번째」) · 원 숫자(「①」) · 한글 서수 낱말(「첫째」 · 「두 번째」). 글자
// 순번(「A」 · 「가」)은 아니다 - 응답의 다른 번호 목록(보고 · 할 일)과 겹치는 것은 번호다.
func numberStem(s string) bool {
	if numOrdRE.MatchString(s) {
		return true
	}
	if _, ok := koOrdinals[s]; ok {
		return true
	}
	rs := []rune(s)
	return len(rs) == 1 && rs[0] >= '①' && rs[0] <= '⑳'
}

// recommendWord 는 「추천」 지시어다.
const recommendWord = "추천"

// generalToken 은 s 가 일반 지시어 꼴인가다(번호 · 글자 · 추천 · 응 류). 서술형 보기 이름은 이 꼴이 아닌 이름이다.
func generalToken(s string) bool {
	_, ord := ordinalOf(s)
	return ord || s == recommendWord || oneOf(s, yesWords)
}

// headMatch 는 보기 이름 name 이 글자 head 로 시작하고 그 뒤가 머리의 끝인가다. 글자 머리는 뒤가 끝 · 공백 · 문장부호 · 「안」 · 「번」
// (「A안: …」 · 「가. …」), 숫자 머리는 뒤가 숫자만 아니면(「1단계만」 · 「2. …」) 머리다.
func headMatch(name, head string) bool {
	if head == "" || len(name) < len(head) || !strings.EqualFold(name[:len(head)], head) {
		return false
	}
	rest := name[len(head):]
	if rest == "" {
		return true
	}
	r, _ := utf8.DecodeRuneInString(rest)
	if h, _ := utf8.DecodeRuneInString(head); unicode.IsDigit(h) {
		return !unicode.IsDigit(r)
	}
	return r == '안' || r == '번' || unicode.IsSpace(r) || unicode.IsPunct(r)
}

// 보기 고르기 결과의 특수 값이다.
const (
	optTie  = -1 // 두 해석 이상이 다른 보기를 가리킨다
	optNone = -2 // 가리킨 보기가 없다
)

// pickOrdinal 은 카드 c 에서 순번 o 의 보기다. 보기 이름이 그 글자로 시작하면 이름 머리로, 아니면 적힌 순서로 맞춘다. 두 해석이 다른
// 보기를 가리키면 동률이다. 숫자 머리는 순서가 없을 때도(「3」인데 보기 둘, 이름 「3만 원」) 동률이다 - 셋째를 말했을 수 있다.
func pickOrdinal(c ChatCard, o ordinal) int {
	order := optNone
	if o.idx >= 0 && o.idx < len(c.Options) {
		order = o.idx
	}
	heads := []int{}
	for i, op := range c.Options {
		if headMatch(op.Name, o.head) {
			heads = append(heads, i)
		}
	}
	numeric := o.head != "" && o.head[0] >= '0' && o.head[0] <= '9'
	switch {
	case len(heads) > 1:
		return optTie
	case len(heads) == 1 && order != heads[0] && (order >= 0 || numeric):
		return optTie
	case len(heads) == 1:
		return heads[0]
	}
	return order
}

// pickRecommend 는 카드 c 의 추천 보기다(둘 이상이면 동률, 없으면 없음).
func pickRecommend(c ChatCard) int {
	at := optNone
	for i, op := range c.Options {
		if op.Recommended {
			if at != optNone {
				return optTie
			}
			at = i
		}
	}
	return at
}

// pickGeneral 은 카드 c 에서 일반 지시어 sub(추천 · 순번)의 보기다.
func pickGeneral(c ChatCard, sub string) int {
	if sub == recommendWord {
		return pickRecommend(c)
	}
	if o, ok := ordinalOf(sub); ok {
		return pickOrdinal(c, o)
	}
	return optNone
}

// pickName 은 카드 c 에서 이름이 sub 인 보기다.
func pickName(c ChatCard, sub string) int {
	at := optNone
	for i, op := range c.Options {
		if strings.EqualFold(nameKey(op.Name), sub) {
			if at != optNone {
				return optTie
			}
			at = i
		}
	}
	return at
}

// correctionOf 는 정정 꼴이면 그 지시어 부분이다(「아니 B」 · 「B로 바꿔」 · 둘을 함께 쓴 「아니 B로 바꿔」).
func correctionOf(n string) (string, bool) {
	sub, found := n, false
	for _, p := range correctPrefixes {
		if rest, ok := strings.CutPrefix(sub, p); ok && strings.TrimSpace(rest) != "" {
			sub, found = strings.TrimSpace(rest), true
			break
		}
	}
	for _, s := range correctSuffixes {
		if rest, ok := strings.CutSuffix(sub, s); ok && strings.TrimSpace(rest) != "" {
			sub, found = strings.TrimSpace(rest), true
			break
		}
	}
	if !found {
		return "", false
	}
	return sub, true
}

// declineOf 는 버림 꼴인가다(수량 머리는 있어도 된다 - 「둘 다 버려」).
func declineOf(n string) bool {
	if q := quantityRE.FindStringSubmatch(n); q != nil {
		n = q[3]
	}
	return oneOf(n, declineWords)
}

// quantityOf 는 수량 머리의 수다(「전부 · 다」는 0).
func quantityOf(q []string) int {
	if q[1] == "" {
		return 0
	}
	if v, ok := quantityKo[q[1]]; ok {
		return v
	}
	v, _ := strconv.Atoi(q[1][:1])
	return v
}

// condHead 는 지시 꼴 뒤에 조건 · 덧붙임이 이어지면 그 앞부분이다(뒤가 비면 아니다).
func condHead(n string) (string, bool) {
	at := -1
	for _, mk := range condMarkers {
		if i := strings.Index(n, mk); i > 0 && (at < 0 || i < at) {
			if rest := strings.TrimSpace(n[i+len(mk):]); rest != "" {
				at = i
			}
		}
	}
	if at < 0 {
		return "", false
	}
	return strings.TrimSpace(n[:at]), true
}
