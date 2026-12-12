package judge

import (
	"regexp"
	"strings"
)

// 묻기 꼴 - 모델 응답 글이 사람에게 무엇을 묻고 끝났나를 가르는 순수 규칙이다. 결정 꼴(### 질문 / ### 보기 …)은 여기서 보지 않는다 -
// 그 판정은 보드의 결정 읽기(board.ChatAskOf)가 하고, 결정 덩이를 뺀 나머지 글을 이 함수에 넘겨 「다른 질문」을 잰다.
//
// ★ 응답 전체를 문단마다 점수 매기고 최댓값을 본다. 문턱(AskShapeThreshold)은 손 표본 실측 전의 잠정값이다 - 표지는 카드가 아니고
//   다음 사람 프롬프트에 저절로 지워지므로, 거짓 양성의 값은 「질문 대기」 한 줄과 일반 지시어 exact 한 번 막힘이다(안전 쪽).

// AskShapeKind 는 응답의 묻기 꼴이다.
type AskShapeKind string

const (
	ShapeNone   AskShapeKind = ""
	ShapeChoose AskShapeKind = "choose" // 읽히는 결정 꼴(보드 몫 - 이 파일은 내지 않는다)
	ShapeYesNo  AskShapeKind = "yesno"  // 예/아니오로 답할 질문
	ShapeProse  AskShapeKind = "prose"  // 보기를 못 읽은 고르는 질문 · 열린 질문
)

// AskShapeThreshold 는 문단 점수가 질문으로 서는 문턱이다(잠정).
const AskShapeThreshold = 2

var (
	// koAskEndRE 는 물음표 없이도 묻는 한국어 끝맺음이다(높임 · 반말).
	koAskEndRE = regexp.MustCompile(`(까요|습니까|ㅂ니까|나요|는지요|실래요|을까|ㄹ까|할까|될까|인가요|건가요|겠어요|어때요|어떨까)$`)
	// altRE 는 고르는 질문의 갈래 낱말이다 - 있으면 예/아니오가 아니라 산문 고르기다.
	altRE = regexp.MustCompile(`(?i)(아니면|또는|혹은|중에|중 어느|어느 쪽|어느 것|어떤 걸|어떤 것|어떤 쪽|할지|\bor\b|\bwhich\b|\bvs\b)`)
	// whRE 는 열린 질문 낱말이다 - 예/아니오로 답할 수 없다.
	whRE = regexp.MustCompile(`(?i)(무엇|어떤|어느|뭘|뭐가|뭐로|뭐를|어떻게|언제|어디|왜|누구|몇|얼마|\bwhat\b|\bhow\b|\bwhen\b|\bwhere\b|\bwhy\b|\bwho\b)`)
	// sentenceRE 는 문장 끝(마침표 · 느낌표 · 물음표 뒤 공백 또는 끝)으로 문장을 자른다.
	sentenceRE   = regexp.MustCompile(`[^.!?。！？]*[.!?。！？]+(\s+|$)|[^.!?。！？]+$`)
	inlineCodeRE = regexp.MustCompile("`[^`\n]*`")
	listItemRE   = regexp.MustCompile(`^\s*([-*•]|\d+[.)])\s+`)
)

// AskShape 는 응답 글 text 의 묻기 꼴이다(결정 꼴 밖). 순수 함수다. 문단마다 askParagraph 점수를 매겨 최댓값이 문턱 이상이면 그 문단의
// 꼴, 아니면 ShapeNone 이다. 같은 점수면 뒤 문단이다(끝에 남긴 질문이 기다리는 질문이다).
func AskShape(text string) AskShapeKind {
	paras := askParagraphs(text)
	best, kind := 0, ShapeNone
	for i, p := range paras {
		s, k := askParagraph(p, i == len(paras)-1)
		if s >= best && s >= AskShapeThreshold {
			best, kind = s, k
		}
	}
	return kind
}

// askParagraphs 는 응답을 문단(빈 줄 · 머리 줄로 나눔)으로 자른다. 코드 덩이 · 인용(>) 줄 · fd 가 넣은 줄([fd …] - 확인 줄을 모델이
// 그대로 옮긴 것)은 묻기가 아니라 뺀다.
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
		case strings.HasPrefix(t, ">") || strings.HasPrefix(t, "[fd "):
		default:
			cur = append(cur, t)
		}
	}
	flush()
	return out
}

// askParagraph 는 문단 하나의 점수와 꼴이다. 마지막 묻는 문장을 본다:
//   - 물음표로 끝나면 2, 묻는 끝맺음만이면 1
//   - 그 문장 뒤에 문단이 이어지면 -1(스스로 묻고 답하는 글), 응답의 마지막 문단의 마지막 문장이면 +1
//
// 꼴은 그 문장(과 문단에 목록 줄이 둘 이상이면 산문 고르기)으로 가른다: 갈래 낱말 · 열린 질문 낱말이면 산문, 아니면 예/아니오.
func askParagraph(lines []string, last bool) (int, AskShapeKind) {
	items := 0
	for _, l := range lines {
		if listItemRE.MatchString(l) {
			items++
		}
	}
	joined := inlineCodeRE.ReplaceAllString(strings.Join(lines, " "), "")
	sents := sentenceRE.FindAllString(joined, -1)
	for i := len(sents) - 1; i >= 0; i-- {
		s := strings.TrimSpace(sents[i])
		score := 0
		switch bare := strings.TrimRight(s, ".!。！ "); {
		case strings.HasSuffix(bare, "?") || strings.HasSuffix(bare, "？"):
			score = 2
		case koAskEndRE.MatchString(bare):
			score = 1
		default:
			continue
		}
		if i < len(sents)-1 {
			score--
		} else if last {
			score++
		}
		kind := ShapeYesNo
		if items >= 2 || altRE.MatchString(s) || whRE.MatchString(s) {
			kind = ShapeProse
		}
		return score, kind
	}
	return 0, ShapeNone
}
