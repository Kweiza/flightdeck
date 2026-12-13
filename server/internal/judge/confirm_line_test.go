package judge

import (
	"strings"
	"testing"
)

// 확인 줄 대조는 핵심 부분(표지 + (카드, 보기) + 「적을까요?」, 묶음은 쌍마다)으로 잰다: 꼬리 안내를 빼거나 줄이거나, 따옴표 꼴을 바꾸거나,
// 강조로 감싸거나, 조사 · 띄어쓰기를 바꿔 옮겨도(표지 뒤에서 꺼낸 카드 id · 따옴표 보기가 같으면) 보인 것이다. 토큰을 다른 보기 · 다른 카드로 옮긴 줄, 묶음의 한 쌍을 바꾼 줄, 다른 토큰은 보인 것이 아니다.
func TestConfirmShownMatchesTheCore(t *testing.T) {
	const tok = "c0000beef"
	one := []ChatTarget{{Item: "q1", Choice: "A안: 빠른 길"}}
	two := []ChatTarget{{Item: "q1", Choice: "A안"}, {Item: "q2", Choice: "가"}}
	l1, l2 := ConfirmLine(tok, one), ConfirmLine(tok, two)
	under := []ChatTarget{{Item: "_q1_", Choice: "A안"}} // 밑줄로 시작 · 끝나는 카드 id 는 짝 걷기 없이도 맞는다
	for _, c := range []struct {
		name    string
		text    string
		targets []ChatTarget
		want    bool
	}{
		{"그대로", l1, one, true},
		{"밑줄 카드 id 그대로", ConfirmLine(tok, under), under, true},
		{"밑줄 카드 id 를 걷은 줄", "[fd 확인 #" + tok + "] q1 를 'A안' 로 적을까요?", under, false},
		{"앞뒤 글", "정리하면 " + l1 + " 이렇게 묻는다.", one, true},
		{"꼬리 뺌", strings.TrimSuffix(l1, confirmTailOne), one, true},
		{"꼬리 다 뺌", strings.SplitAfter(l1, confirmAsk)[0], one, true},
		{"둥근 따옴표", strings.Replace(strings.Replace(l1, "'", "‘", 1), "'", "’", 1), one, true},
		{"강조 · 공백", "**[fd 확인 #" + tok + "]**  q1 를  'A안: 빠른 길' 로 적을까요?", one, true},
		{"조사 · 띄어쓰기 바꿈", "[fd 확인 #" + tok + "] q1을 'A안: 빠른 길'으로 적을까요?", one, true},
		{"조사 붙인 다른 카드", "[fd 확인 #" + tok + "] q2를 'A안: 빠른 길'로 적을까요?", one, false},
		{"보기 앞뒤에 덧붙임", "[fd 확인 #" + tok + "] q1 를 'A안: 빠른 길 말고 B안' 로 적을까요?", one, false},
		{"표지 뒤 다른 말", "[fd 확인 #" + tok + "] 그럼 q1 를 'A안: 빠른 길' 로 적을까요?", one, false},
		{"앞 카드 뒤 다른 카드", "[fd 확인 #" + tok + "] q1 말고 q2 를 'A안: 빠른 길' 로 적을까요?", one, false},
		{"보기 뒤 다른 말", "[fd 확인 #" + tok + "] q1 를 'A안: 빠른 길' 말고 다른 걸로 적을까요?", one, false},
		{"따옴표 둘 사이 다른 말", "[fd 확인 #" + tok + "] q1 를 'A안: 빠른 길' 또는 'A안: 빠른 길' 로 적을까요?", one, false},
		{"조사 없음 · 붙여 씀", "[fd 확인 #" + tok + "] q1 'A안: 빠른 길'로 적을까요?", one, true},
		{"별표 강조", "[fd 확인 #" + tok + "] *q1 를 'A안: 빠른 길' 로 적을까요?", one, true},
		{"이탤릭 보기", "[fd 확인 #" + tok + "] q1 를 *'A안: 빠른 길'* 로 적을까요?", one, true},
		{"이탤릭 카드", "[fd 확인 #" + tok + "] *q1* 를 'A안: 빠른 길' 로 적을까요?", one, true},
		{"이탤릭 둘레 전체", "[fd 확인 #" + tok + "] *q1 를 'A안: 빠른 길' 로* 적을까요?", one, true},
		{"밑줄 짝 카드", "[fd 확인 #" + tok + "] _q1_ 를 'A안: 빠른 길' 로 적을까요?", one, true},
		{"밑줄 짝 보기", "[fd 확인 #" + tok + "] q1 를 _'A안: 빠른 길'_ 로 적을까요?", one, true},
		{"밑줄 짝 둘레 전체", "[fd 확인 #" + tok + "] _q1 를 'A안: 빠른 길' 로_ 적을까요?", one, true},
		{"밑줄 홑 - 다른 카드 id", "[fd 확인 #" + tok + "] _q1 를 'A안: 빠른 길' 로 적을까요?", one, false},
		{"백틱 카드", "[fd 확인 #" + tok + "] `q1` 를 'A안: 빠른 길' 로 적을까요?", one, true},
		{"따옴표 카드", "[fd 확인 #" + tok + "] 'q1'을 'A안: 빠른 길'로 적을까요?", one, true},
		{"카드 따옴표 한쪽", "[fd 확인 #" + tok + "] 'q1 를 'A안: 빠른 길' 로 적을까요?", one, false},
		{"(으)로", "[fd 확인 #" + tok + "] q1 를 'A안: 빠른 길'(으)로 적을까요?", one, true},
		{"카드 낱말 끼임", "[fd 확인 #" + tok + "] q1 카드를 'A안: 빠른 길' 로 적을까요?", one, false},
		{"보기 따옴표 없음", "[fd 확인 #" + tok + "] q1 를 A안: 빠른 길 로 적을까요?", one, false},
		{"다른 보기", strings.Replace(l1, "A안: 빠른 길", "B안", 1), one, false},
		{"다른 카드", strings.Replace(l1, "q1", "q2", 1), one, false},
		{"다른 토큰", strings.Replace(l1, tok, "c0000bee1", 1), one, false},
		{"줄 나눔", strings.Replace(l1, " 로 적을까요?", "\n로 적을까요?", 1), one, false},
		{"묶음 그대로", l2, two, true},
		{"묶음 꼬리 뺌", strings.SplitAfter(l2, " - ")[0], two, true},
		{"묶음 한 쌍 바꿈", strings.Replace(l2, "q2=가", "q2=나", 1), two, false},
		{"묶음 쌍 빠짐", strings.Replace(l2, ", q2=가", "", 1), two, false},
		{"묶음 쌍 부분", strings.Replace(l2, "q1=A안", "q1=A안x", 1), two, false},
	} {
		if got := ConfirmShown(c.text, tok, c.targets); got != c.want {
			t.Errorf("%s: ConfirmShown = %v, want %v (%q)", c.name, got, c.want, c.text)
		}
	}
}

// 확인 줄 짓기와 fd 줄 걷기가 한 정의다: 지은 줄은 묻기 꼴이 아니고, 꼬리를 뺀 줄 · 강조로 감싼 줄 뒤에 모델이 이어 쓴 질문만 남는다.
func TestConfirmLineIsAnFdLine(t *testing.T) {
	l := ConfirmLine("c0000beef", []ChatTarget{{Item: "q1", Choice: "A안"}})
	for _, v := range []string{l, strings.TrimSuffix(l, confirmTailOne), "**" + l + "**", "`" + l + "`"} {
		if got := AskShape(v); got != ShapeNone {
			t.Errorf("확인 줄 %q: 묻기 꼴 %q", v, got)
		}
		if got := AskShape(v + " 이제 푸시할까요?"); got != ShapeYesNo {
			t.Errorf("확인 줄 %q 뒤 질문: 묻기 꼴 %q, want yesno", v, got)
		}
	}
}

// 한 장 확인 줄을 모델이 옮겨 적는 꼴(강조 · 백틱 · 조사 · 공백)마다 받는가다 - 고정 꼴로 좁힌 대조가 그 앞 판(첫 낱말 · 첫과 마지막 따옴표)이
// 받던 꼴을 잃지 않는다. 다른 낱말이 끼거나(「카드를」) 작은따옴표가 아닌 따옴표 · 표지 뒤 「:」는 앞 판도 안 받거나 설계상 거부다.
func TestConfirmShownKeepsTheRenderedShapes(t *testing.T) {
	const tok = "c0000abcd"
	one := []ChatTarget{{Item: "chat-ask-0123456789ab", Choice: "지금"}}
	h := "[fd 확인 #" + tok + "] "
	for _, c := range []struct {
		name, line string
		want       bool
	}{
		{"정본", ConfirmLine(tok, one), true},
		{"굵게 줄", "**" + ConfirmLine(tok, one) + "**", true},
		{"백틱 id", h + "`chat-ask-0123456789ab` 를 '지금' 로 적을까요?", true},
		{"이탤릭 보기", h + "chat-ask-0123456789ab 를 *'지금'* 로 적을까요?", true},
		{"굵게 보기", h + "chat-ask-0123456789ab 를 **'지금'** 로 적을까요?", true},
		{"굵게 id", h + "**chat-ask-0123456789ab** 를 '지금' 로 적을까요?", true},
		{"이탤릭 id", h + "*chat-ask-0123456789ab* 를 '지금' 로 적을까요?", true},
		{"(으)로", h + "chat-ask-0123456789ab 를 '지금'(으)로 적을까요?", true},
		{"굽은 따옴표", h + "chat-ask-0123456789ab 를 ‘지금’ 으로 적을까요?", true},
		{"nbsp", h + "chat-ask-0123456789ab 를 '지금' 로 적을까요?", true},
		{"적을까요 앞 공백 둘", h + "chat-ask-0123456789ab 를 '지금' 로   적을까요?", true},
		{"이탤릭 전체 seg", h + "*chat-ask-0123456789ab 를 '지금' 로* 적을까요?", true},
		{"큰따옴표", h + "chat-ask-0123456789ab 를 \"지금\" 로 적을까요?", false},
		{"낫표", h + "chat-ask-0123456789ab 를 「지금」 로 적을까요?", false},
		{"카드 낱말", h + "chat-ask-0123456789ab 카드를 '지금' 로 적을까요?", false},
		{"콜론", "[fd 확인 #" + tok + "]: chat-ask-0123456789ab 를 '지금' 로 적을까요?", false},
	} {
		if got := ConfirmShown(c.line, tok, one); got != c.want {
			t.Errorf("%s: ConfirmShown = %v, want %v (%q)", c.name, got, c.want, c.line)
		}
	}
}
