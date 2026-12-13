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
	for _, c := range []struct {
		name    string
		text    string
		targets []ChatTarget
		want    bool
	}{
		{"그대로", l1, one, true},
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
