package judge

import (
	"regexp"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/text/unicode/norm"
)

// 확인 줄 - 채팅 답 후보를 사람에게 되묻는 fd 줄(「[fd 확인 #c…] q1 를 'A안' 로 적을까요? 그대로면 「예」, 아니면 보기 이름」)의 정형이다.
// 줄을 짓는 자리(cmd/fd 의 UPS 확인 줄), 응답에 그 줄이 보였나 맞대는 자리(cmd/fd 의 Stop 제시 기록), 묻기 꼴에서 fd 줄을 걷는 자리
// (askParagraphs 의 fdLines)가 이 한 정의를 쓴다 - 셋 가운데 하나만 바뀌어 「예」 승격이 조용히 죽지 않게.
//
// ★ 보였나는 **핵심 부분**으로 잰다: 표지(#토큰) + (카드, 보기) 쌍 + 「적을까요?」까지. 꼬리 안내(「그대로면 「예」, 아니면 보기 이름」)는
//   모델이 줄이거나 빼도 사람이 본 (카드, 보기)는 같다 - 맞대지 않는다. 묶음 줄은 「N장을 이렇게 적을까요?」 뒤에 쌍마다 「카드=보기」를 잰다.
//   토큰만 옮겨 적고 (카드, 보기)를 다르게 쓴 줄은 보인 것이 아니다 - 사람은 그 줄의 (카드, 보기)를 보고 「예」를 친다.
// ★ 맞대기 전에 두 쪽을 같은 꼴로 접는다(confirmFold): NFC, 마크다운 강조(**, __, `) 걷기, 작은따옴표 꼴(‘ ’ ‛ ′ ＇ ` 등)을 ' 로, 공백 접기.

const (
	confirmHead     = "[fd 확인 #"
	confirmAsk      = "적을까요?"
	confirmYes      = "그대로면 「예」"
	confirmTailOne  = ", 아니면 보기 이름"
	confirmTailMany = ", 아니면 카드별로"

	confirmItemRunes      = 80  // 확인 줄에 싣는 카드 id 길이
	confirmChoiceRunes    = 120 // 한 장 줄의 보기 길이
	confirmPairChoiceRune = 60  // 묶음 줄의 쌍마다 보기 길이
)

// confirmEnd 는 확인 줄의 fd 정형 몫 끝이다(그 뒤가 모델이 이어 쓴 글 - fdLines).
var confirmEnd = regexp.MustCompile(regexp.QuoteMeta(confirmAsk) + `(?:.*?` + regexp.QuoteMeta(confirmYes) +
	`(?:` + regexp.QuoteMeta(confirmTailOne) + `|` + regexp.QuoteMeta(confirmTailMany) + `)?)?`)

// ClipRunes 는 표시용으로 자른 글이다: 제어 문자(C0 · DEL · C1 - 0x9b 는 단말이 제어 순서로 읽는다)를 공백으로, n 룬을 넘으면 n 룬 뒤
// 「…」. 순수 함수다.
func ClipRunes(s string, n int) string {
	s = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f) {
			return ' '
		}
		return r
	}, s)
	rs := []rune(s)
	if len(rs) <= n {
		return s
	}
	return string(rs[:n]) + "…"
}

// confirmCore 는 후보 tok · 대상 targets 의 확인 줄 핵심이다: 표지부터 「적을까요?」까지(head)와, 묶음이면 그 뒤에 올 쌍마다의 「카드=보기」.
func confirmCore(tok string, targets []ChatTarget) (head string, pairs []string) {
	if len(targets) == 1 {
		t := targets[0]
		return confirmHead + tok + "] " + ClipRunes(t.Item, confirmItemRunes) + " 를 '" + ClipRunes(t.Choice, confirmChoiceRunes) + "' 로 " +
			confirmAsk, nil
	}
	for _, t := range targets {
		pairs = append(pairs, ClipRunes(t.Item, confirmItemRunes)+"="+ClipRunes(t.Choice, confirmPairChoiceRune))
	}
	return confirmHead + tok + "] " + strconv.Itoa(len(targets)) + "장을 이렇게 " + confirmAsk, pairs
}

// ConfirmLine 은 후보 tok · 대상 targets 의 확인 줄이다(대상이 없으면 빈 글). 순수 함수다.
func ConfirmLine(tok string, targets []ChatTarget) string {
	if tok == "" || len(targets) == 0 {
		return ""
	}
	head, pairs := confirmCore(tok, targets)
	if pairs == nil {
		return head + " " + confirmYes + confirmTailOne
	}
	return head + " " + strings.Join(pairs, ", ") + " - " + confirmYes + confirmTailMany
}

// ConfirmShown 은 응답 text 가 후보 tok · 대상 targets 의 확인 줄을 사람에게 보였나다: 한 줄이 접은 뒤 핵심 head 를 품고, 묶음이면 그 뒤
// 같은 줄에 쌍마다 「카드=보기」가 낱말 경계로 있다. 순수 함수다.
func ConfirmShown(text, tok string, targets []ChatTarget) bool {
	if tok == "" || len(targets) == 0 {
		return false
	}
	head, pairs := confirmCore(tok, targets)
	head = confirmFold(head)
	for i := range pairs {
		pairs[i] = confirmFold(pairs[i])
	}
	for _, l := range strings.Split(text, "\n") {
		f := confirmFold(l)
		i := strings.Index(f, head)
		if i < 0 {
			continue
		}
		rest := f[i+len(head):]
		if !slices.ContainsFunc(pairs, func(p string) bool { return !pairIn(rest, p) }) {
			return true
		}
	}
	return false
}

// pairIn 은 글 s 에 쌍 p(「카드=보기」)가 낱말 경계로 있나다: 앞은 글 처음 · 공백 · 「,」, 뒤는 글 끝 · 공백 · 「,」 · 「-」. 「q1=A」가
// 「xq1=A」 · 「q1=A안」의 부분으로 읽히지 않는다.
func pairIn(s, p string) bool {
	for from := 0; ; {
		j := strings.Index(s[from:], p)
		if j < 0 {
			return false
		}
		a := from + j
		b := a + len(p)
		before := a == 0 || s[a-1] == ' ' || s[a-1] == ','
		after := b == len(s) || s[b] == ' ' || s[b] == ',' || s[b] == '-'
		if before && after {
			return true
		}
		from = a + 1
	}
}

// confirmQuotes 는 작은따옴표로 접는 꼴이다(모델 · 렌더가 바꿔 쓰는 것).
var confirmQuotes = strings.NewReplacer("‘", "'", "’", "'", "‚", "'", "‛", "'", "′", "'", "＇", "'", "`", "'", "´", "'",
	"**", "", "__", "")

// confirmFold 는 확인 줄 맞대기의 접은 꼴이다: NFC, 강조 표지(**, __) 걷기, 작은따옴표 꼴 · 백틱을 ' 로, 공백 접기.
func confirmFold(s string) string {
	return strings.Join(strings.Fields(confirmQuotes.Replace(norm.NFC.String(s))), " ")
}

// FdLineText 는 응답 줄 t 가 fd 가 넣은 줄(「[fd 」 머리)이면 강조 표지를 걷은 그 줄과 참이다 - 모델이 줄을 굵게(**[fd …]**) · 코드
// (`[fd …]`)로 옮겨 적어도 fd 줄이다. 순수 함수다.
func FdLineText(t string) (string, bool) {
	s := strings.TrimSpace(t)
	for _, m := range []string{"**", "__", "`"} {
		s = strings.ReplaceAll(s, m, "")
	}
	s = strings.TrimSpace(s)
	return s, strings.HasPrefix(s, "[fd ")
}
