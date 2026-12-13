package judge

import (
	"regexp"
	"slices"
	"strings"
	"unicode"
)

// 묻기 꼴 - 모델 응답 글이 사람에게 무엇을 묻고 끝났나를 가르는 순수 규칙이다. 결정(결정 꼴 머리 · 표지 붙은 보기 목록)은 여기서 보지
// 않는다 - 그 판정은 보드의 결정 읽기(board.ChatAskOf)가 하고, 결정 덩이를 뺀 나머지 글을 이 함수에 넘겨 「다른 질문」을 잰다. 보드의
// 목록 읽기도 이 파일의 문장 자르기 · 문장 점수(Sentences · AskScore · IndirectAsk)로 「묻는 말」을 잰다 - 한 판정이다.
//
// ★ 응답 전체를 문단마다 점수 매기고 최댓값을 본다. 표지는 카드가 아니고 다음 사람 프롬프트에 저절로 지워지므로, 거짓 양성의 값은
//   「질문 대기」 한 줄과 일반 지시어 exact 한 번 막힘이다(안전 쪽).

// AskShapeKind 는 응답의 묻기 꼴이다.
type AskShapeKind string

const (
	ShapeNone   AskShapeKind = ""
	ShapeChoose AskShapeKind = "choose" // 읽히는 결정 꼴(보드 몫 - 이 파일은 내지 않는다)
	ShapeYesNo  AskShapeKind = "yesno"  // 예/아니오로 답할 질문
	ShapeProse  AskShapeKind = "prose"  // 보기를 못 읽은 고르는 질문 · 열린 질문
)

// AskShapeThreshold 는 문단 점수가 질문으로 서는 문턱이다. 손 표본 실측에서 문턱 값만으로는 재현이 안 올라 문형(요청형 결정 · 끝 괄호 ·
// 뒤 문장 감점)을 고쳤고 문턱은 그대로 둔다. 대기 턴 표지는 겹치지 않는 표본으로 합격선을 넘기 전까지 계측만 한다(그리지 않는다).
const AskShapeThreshold = 2

var (
	// koAskEndRE 는 물음표 없이도 묻는 한국어 끝맺음이다(높임 · 반말). ㅂ 받침 + 니까(합니까) · ㄹ 받침 + 까(할까 · 둘까)는 음절로
	// 잰다(askEnding) - 완성형 글자에 낱자 「ㅂ」 · 「ㄹ」은 나오지 않는다.
	koAskEndRE = regexp.MustCompile(`(까요|나요|는지요|실래요|인가요|건가요|겠어요|어때요)$`)
	// askRequestRE 는 결정을 맡기는 요청형 문장이다(「~할지 정해 주세요」 · 「골라 주세요」 · 「정해 주셔야 합니다」). 행동 요청(「로그인해
	// 주세요」)은 동사가 정해 · 알려 · 말씀해 · 골라가 아니라 들지 않는다.
	askRequestRE = regexp.MustCompile(`((지|중에서|중 하나를?|쪽으로)\s*(정해|알려|말씀해|골라)\s*주(세요|시면|십시오)|(골라|정해)\s*주(세요|시면)|정해\s*주셔야\s*(합니다|해요))`)
	// altRE 는 고르는 질문의 갈래 낱말이다 - 있으면 예/아니오가 아니라 산문 고르기다.
	altRE = regexp.MustCompile(`(?i)(아니면|또는|혹은|중에|중 어느|어느 쪽|어느 것|어떤 걸|어떤 것|어떤 쪽|할지|\bor\b|\bwhich\b|\bvs\b)`)
	// whRE 는 열린 질문 낱말이다 - 예/아니오로 답할 수 없다. chooseWhRE 는 그중 고르는 물음이 될 수 있는 낱말이다(까닭을 묻는 「왜」 뺌).
	whRE       = regexp.MustCompile(`(?i)(왜|\bwhy\b|` + chooseWh + `)`)
	chooseWhRE = regexp.MustCompile(`(?i)(` + chooseWh + `)`)
	// sentenceRE 는 문장 끝(마침표 · 느낌표 · 물음표 뒤 공백 또는 끝)으로 문장을 자른다. 부호 뒤가 공백이 아니면(「1.1.0」 · 「v2.3」)
	// 문장 안이다 - 거기서 끊으면 앞 조각을 버린다.
	sentenceRE   = regexp.MustCompile(`(?s).*?[.!?。！？]+(?:\s+|$)|.+$`)
	inlineCodeRE = regexp.MustCompile("`[^`\n]*`")
	listItemRE   = regexp.MustCompile(`^\s*([-*•]|\d+[.)])\s+`)
	// tailParenRE 는 문장 끝 괄호 덧말(「확정할까요? (추천)」)이고, parenOnlyRE 는 괄호 덧말만인 문장이다 - 둘 다 묻기를 가리지 않게 걷는다.
	tailParenRE = regexp.MustCompile(`\s*[(（][^()（）]*[)）]\s*$`)
	parenOnlyRE = regexp.MustCompile(`^[(（][^()（）]*[)）][.!?。]?$`)
)

// chooseWh 는 고르는 물음이 될 수 있는 열린 질문 낱말이다(whRE · chooseWhRE 가 함께 쓴다).
const chooseWh = `무엇|어떤|어느|뭘|뭐가|뭐로|뭐를|어떻게|언제|어디|누구|몇|얼마|\bwhat\b|\bhow\b|\bwhen\b|\bwhere\b|\bwho\b`

// 한글 음절 받침 번호(유니코드 완성형 배열)다.
const (
	jongRieul = 8  // ㄹ
	jongBieup = 17 // ㅂ
)

// jong 은 한글 음절 r 의 받침 번호다(음절이 아니면 -1).
func jong(r rune) int {
	if r < 0xAC00 || r > 0xD7A3 {
		return -1
	}
	return int(r-0xAC00) % 28
}

// askEnding 은 s 가 묻는 끝맺음으로 끝나나다.
func askEnding(s string) bool {
	if koAskEndRE.MatchString(s) {
		return true
	}
	rs := []rune(s)
	n := len(rs)
	switch {
	case n >= 3 && rs[n-2] == '니' && rs[n-1] == '까' && jong(rs[n-3]) == jongBieup: // 합니까 · 있습니까
		return true
	case n >= 2 && rs[n-1] == '까' && jong(rs[n-2]) == jongRieul: // 할까 · 둘까 · 어떨까
		return true
	}
	return false
}

// IndirectAsk 는 s 가 간접 물음(「~할지」 · 「~인지」 · 「~하는지」)으로 끝나나다 - 보기가 아니라 정할 거리다. 순수 함수다.
func IndirectAsk(s string) bool {
	rs := []rune(strings.TrimRight(strings.TrimSpace(s), ".:：!"))
	n := len(rs)
	if n < 2 || rs[n-1] != '지' {
		return false
	}
	p := rs[n-2]
	return jong(p) == jongRieul || p == '는' || p == '은' || p == '인' || p == '던'
}

// AskScore 는 문장 하나의 묻기 점수다: 물음표 · 요청형 결정 문장 · 묻는 끝맺음(물음표 없는 「~할까요.」)이면 2, 아니면 0. 굵게 표지와 끝
// 괄호 덧말은 걷고 잰다. 순수 함수다. 묻는 끝맺음을 1점으로 두면 물음표 없는 중간 문단 질문이 문턱 밑으로 빠져 「다른 질문」을 놓친다
// (일반 지시어 exact 를 막지 못하는 쪽 - 안전하지 않은 쪽).
func AskScore(sentence string) int {
	trim := func(s string) string { return strings.TrimRight(s, ".!。！ ") }
	bare := trim(strings.TrimSpace(strings.ReplaceAll(sentence, "**", "")))
	bare = trim(tailParenRE.ReplaceAllString(bare, ""))
	switch {
	case strings.HasSuffix(bare, "?") || strings.HasSuffix(bare, "？"):
		return 2
	case askRequestRE.MatchString(bare):
		return 2
	case askEnding(bare):
		return 2
	}
	return 0
}

// ChooseAsk 는 문장 하나가 고르는 물음인가다: 묻는 문장(AskScore)이면서 요청형 결정 문장(「~할지 정해 주세요」 · 「골라 주세요」)이거나
// 갈래 낱말(어느 쪽 · 아니면 · 할지 …) · 고르는 열린 질문 낱말(어느 · 어떤 · 어떻게 · 언제 · 무엇 …)을 품는다. 예/아니오 물음(「배포할까요?」 ·
// 「확인해 주시겠어요?」)은 아니다. 순수 함수다. 보드의 목록 읽기가 목록 앞 · 뒤 물음을 이것으로 잰다 - AskShape 가 꼴을 가르는 낱말 표와
// 한 표다(사본을 두면 두 판정이 갈라진다).
func ChooseAsk(sentence string) bool {
	if AskScore(sentence) == 0 {
		return false
	}
	bare := strings.ReplaceAll(sentence, "**", "")
	return askRequestRE.MatchString(bare) || altRE.MatchString(bare) || chooseWhRE.MatchString(bare)
}

// Sentences 는 글을 문장으로 자른다(인라인 코드 · 괄호 덧말만인 문장 뺌). 순수 함수다.
func Sentences(text string) []string {
	var out []string
	for _, s := range sentenceRE.FindAllString(inlineCodeRE.ReplaceAllString(text, ""), -1) {
		if s = strings.TrimSpace(s); s != "" && !parenOnlyRE.MatchString(s) {
			out = append(out, s)
		}
	}
	return out
}

// AskShape 는 응답 글 text 의 묻기 꼴이다(결정 꼴 밖). 순수 함수다. 문단마다 askParagraph 점수를 매겨 최댓값이 문턱 이상이면 그 문단의
// 꼴, 아니면 ShapeNone 이다. 같은 점수면 뒤 문단이다(끝에 남긴 질문이 기다리는 질문이다).
func AskShape(text string) AskShapeKind {
	paras := askParagraphs(text)
	best, kind := 0, ShapeNone
	for _, p := range paras {
		s, k := askParagraph(p)
		if s >= best && s >= AskShapeThreshold {
			best, kind = s, k
		}
	}
	return kind
}

// askParagraphs 는 응답을 문단(빈 줄 · 머리 줄로 나눔)으로 자른다. 코드 덩이 · 인용(>) 줄 · fd 가 넣은 줄([fd …] - 확인 줄 · 보드 답 줄을
// 모델이 그대로 옮긴 것)은 묻기가 아니라 뺀다. 단 fd 줄 뒤에 모델이 제 글을 이어 쓴 몫은 남긴다(fdLineRest - 「[fd 확인 #…] 대로 적어
// 두겠다. 푸시할까요?」 · 「[fd 보드 답 #d…] … 푸시할까요?」의 질문이 fd 줄에 가려지면 「응」이 그 질문 대신 확인 줄을 승격한다).
func askParagraphs(text string) [][]string {
	var out [][]string
	var cur []string
	flush := func() {
		if len(cur) > 0 {
			out = append(out, cur)
			cur = nil
		}
	}
	fenced := false
	for _, line := range strings.Split(text, "\n") {
		t := strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(t, "```") || strings.HasPrefix(t, "~~~"):
			fenced = !fenced
			flush()
		case fenced:
		case t == "" || strings.HasPrefix(t, "#"):
			flush()
		case strings.HasPrefix(t, ">"):
		case isFdLine(t):
			if rest := fdLineRest(t); rest != "" {
				cur = append(cur, rest)
			}
		default:
			cur = append(cur, t)
		}
	}
	flush()
	return out
}

// fdLine 은 fd 가 응답 앞뒤에 넣는 줄 한 종류다: head 는 줄 머리, end 는 fd 정형 몫의 끝(그 뒤가 모델이 이어 쓴 글), open 은 end 를 못 찾으면
// 머리(「]」) 뒤 글 전부가 모델의 글인가다(확인 줄 표지만 옮기고 제 글을 쓴 꼴 - 「[fd 확인 #…] 대로 적어 두겠다」). 각 꼴은 그 줄을 짓는
// 자리(cmd/fd confirmLine · deliveryLine · 엇갈림 줄 · 질문 꼴 막음 줄)의 정형 꼬리와 짝이다.
type fdLine struct {
	head string
	end  *regexp.Regexp
	open bool
}

var fdLines = []fdLine{
	{confirmHead, confirmEnd, true}, // 확인 줄의 정형은 confirm_line.go 한 자리다
	{"[fd 보드 답 #", regexp.MustCompile(`\(보드, [^)]*전\)(?: - 처리: fd pick \S+)?`), false},
	{"[fd 답 엇갈림]", regexp.MustCompile(`바꾸려면 보드 「정정」`), false},
	{"[fd 질문 꼴]", regexp.MustCompile(`그대로 끝내도 된다\(다시 막지 않는다\)\.`), false},
}

// isFdLine 은 응답 줄 t 가 fd 가 넣은 줄인가다(강조 표지로 감싸 옮겨 적은 꼴 포함 - FdLineText).
func isFdLine(t string) bool {
	_, ok := FdLineText(t)
	return ok
}

// fdLineRest 는 fd 가 넣은 줄 t(「[fd 」 머리 - 강조 표지는 걷는다)에서 모델이 제 글로 이어 쓴 몫이다 - fd 줄마다 정형 몫(fdLines 의 end 까지)만 걷는다. 정형
// 끝을 못 찾은 줄과 모르는 fd 줄은 통째로 fd 의 것이다(빈 글) - 단 확인 줄은 표지 뒤 글 전부가 모델의 것이다. 순수 함수다.
func fdLineRest(t string) string {
	t, _ = FdLineText(t)
	for _, k := range fdLines {
		if !strings.HasPrefix(t, k.head) {
			continue
		}
		if loc := k.end.FindStringIndex(t); loc != nil {
			return strings.TrimSpace(t[loc[1]:])
		}
		if _, rest, ok := strings.Cut(t, "]"); ok && k.open {
			return strings.TrimSpace(rest)
		}
		return ""
	}
	return ""
}

// askParagraph 는 문단 하나의 점수와 꼴이다. 마지막 묻는 문장을 본다:
//   - 그 문장의 AskScore(묻는 문장은 모두 2 - 그래서 문단 자리 가점 없이도 문턱에 닿고, 같은 점수면 뒤 문단이 이긴다)
//   - 그 뒤에 문장이 둘 이상 이어지면 -1(스스로 묻고 답하는 글 - 한 줄 덧붙임은 감점하지 않는다)
//
// 꼴은 그 문장(과 문단에 목록 줄이 둘 이상이면 산문 고르기)으로 가른다: 갈래 낱말 · 열린 질문 낱말이면 산문, 아니면 예/아니오.
func askParagraph(lines []string) (int, AskShapeKind) {
	items := 0
	for _, l := range lines {
		if listItemRE.MatchString(l) {
			items++
		}
	}
	sents := Sentences(strings.Join(lines, " "))
	for i := len(sents) - 1; i >= 0; i-- {
		score := AskScore(sents[i])
		if score == 0 {
			continue
		}
		if len(sents)-1-i >= 2 {
			score--
		}
		kind := ShapeYesNo
		if items >= 2 || altRE.MatchString(sents[i]) || whRE.MatchString(sents[i]) {
			kind = ShapeProse
		}
		return score, kind
	}
	return 0, ShapeNone
}

// 예/아니오 보기 낱말이다(YesNoOptions - 보기 이름의 머리 낱말을 이 표와 맞댄다). 좁게 둔다: 이 표 밖의 보기는 고르는 질문(카드)이다 -
// 잘못 예/아니오로 읽으면 사람이 고른 답이 원장에 안 남고, 잘못 카드로 읽으면 카드 한 장이 더 생길 뿐이다(안전 쪽).
var (
	// 한 글자 낱말(y · n)은 두지 않는다 - 「Y axis / N axis」 같은 좌표 · 기호 보기를 예/아니오로 읽는다.
	yesOptionWords = []string{"예", "네", "응", "그래", "좋아", "좋아요", "맞아", "맞아요", "yes", "yeah", "yep", "ok", "okay", "sure"}
	noOptionWords  = []string{"아니오", "아니요", "아니", "아뇨", "노", "no", "nope"}
)

// optionHead 는 보기 이름의 머리 낱말이다: 소문자로 접고 첫 가름(공백 · 쉼표 · 콜론 · 세미콜론 · 여는 괄호 - 전각 포함) 앞, 끝 문장부호를 뗀
// 것(「Yes: proceed」 · 「네: 진행」 · 「아니오，중단」의 머리는 yes · 네 · 아니오). 가름을 좁게 둔다 - 빗금 · 줄표 · 마침표는 낱말 안의 글자다
// (「N/A」 · 「No-cache mode」 · 「Okay-ish」는 예/아니오 낱말이 아니다).
func optionHead(label string) string {
	l := strings.ToLower(strings.TrimSpace(label))
	if i := strings.IndexFunc(l, func(r rune) bool {
		return unicode.IsSpace(r) || strings.ContainsRune(",，:：;；(（", r)
	}); i >= 0 {
		l = l[:i]
	}
	return strings.TrimRight(l, ".!?。！？")
}

// YesNoOptions 는 보기 이름 labels 가 예/아니오 꼴인가다: 보기가 둘이고 하나의 머리 낱말이 긍정(예 · 네 · Yes …), 다른 하나가 부정(아니오 ·
// No …)이다(「Yes, proceed」 · 「No, cancel」 포함). 질문 도구의 이 꼴은 카드가 아니라 예/아니오 표지다(설계 3.4.1 · 3.4.5). 순수 함수다.
func YesNoOptions(labels []string) bool {
	if len(labels) != 2 {
		return false
	}
	a, b := optionHead(labels[0]), optionHead(labels[1])
	yes := func(s string) bool { return slices.Contains(yesOptionWords, s) }
	no := func(s string) bool { return slices.Contains(noOptionWords, s) }
	return yes(a) && no(b) || no(a) && yes(b)
}
