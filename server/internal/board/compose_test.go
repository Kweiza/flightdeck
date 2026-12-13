package board

import (
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
)

// 카드 규약 짓기 · 판정(compose.go)의 시험이다. 기대값은 이 파일의 표로 고정한다 - 시험 대상 함수에서 가져오지 않는다.

func sampleDecision() DecisionInput {
	return DecisionInput{
		Question:   "붉은 테두리를 쓸까?",
		Background: "지금은 회색이다.",
		Options:    []OptionInput{{Name: "붉은 테두리", Body: "눈에 띈다."}, {Name: "회색 그대로", Body: "일이 없다."}},
		Recommend:  RecommendInput{Name: "붉은 테두리", Why: "구매 버튼이 산다."},
		Judges:     []JudgeInput{{Who: "Claude", Pick: "붉은 테두리", Why: "눈에 띈다"}, {Who: "Codex", Pick: "회색 그대로", Why: "덜 시끄럽다"}},
	}
}

func strs(v ...string) *[]string { return &v }

func codesOf(ps []Problem) []string {
	out := make([]string, 0, len(ps))
	for _, p := range ps {
		out = append(out, p.Code)
	}
	return out
}

// composeTableCases 는 cards.json 의 decision 표에 실은 정본 사례의 입력이다(이름이 표의 name 과 같다). 표의 body 가 Compose 의 바이트와
// 같고, 같은 표를 보드의 결정 판정이 읽는다(TestHandDecisionFollowsBoardTable) - 서버가 지은 본문을 보드가 같게 읽는다.
var composeTableCases = map[string]func() (string, CardFields){
	"정본 Compose: 판정자 있음": func() (string, CardFields) {
		d := sampleDecision()
		return "", CardFields{Decision: &d}
	},
	"정본 Compose: 판정자 없음 · 자유 본문": func() (string, CardFields) {
		d := sampleDecision()
		d.Judges = nil
		return "맨 윗줄 요약", CardFields{Decision: &d}
	},
	"정본 Compose: lines 있음": func() (string, CardFields) {
		d := sampleDecision()
		d.Judges = d.Judges[:1]
		return "", CardFields{Decision: &d, Lines: &LinesInput{
			Preview: strs("https://example.com/p"), Link: &[]LinkInput{{Name: "설계", URL: "https://example.com/d"}},
			Commit: strs("abc1234"), Human: strs("보드에서 고른다"),
		}}
	},
}

func TestComposeMatchesCardTable(t *testing.T) {
	tb := loadTable(t)
	seen := 0
	for _, c := range tb.Decision {
		mk, ok := composeTableCases[c.Name]
		if !ok {
			continue
		}
		seen++
		free, cf := mk()
		if got := Compose(free, cf); got != c.Body.text() {
			t.Errorf("%s: Compose 가 표의 본문과 다르다\n got: %q\nwant: %q", c.Name, got, c.Body.text())
		}
	}
	if seen != len(composeTableCases) {
		t.Fatalf("표에서 찾은 정본 사례 %d 개 - %d 개여야 한다", seen, len(composeTableCases))
	}
}

// TestComposeCanonicalBytes 는 정본 꼴을 바이트로 못박는다(머리 · (추천) 두 곳 · `→ ` 첫 줄 · 판정자 줄 pick 이 맨 앞 · 선택 줄 · lines 순서).
func TestComposeCanonicalBytes(t *testing.T) {
	d := sampleDecision()
	got := Compose("앞 글\n\n", CardFields{Decision: &d, Lines: &LinesInput{Human: strs("고른다"), Commit: strs("abc1234")}})
	want := "앞 글\n\n### 질문\n붉은 테두리를 쓸까?\n### 배경\n지금은 회색이다.\n### 보기: 붉은 테두리 (추천)\n눈에 띈다.\n### 보기: 회색 그대로\n일이 없다.\n" +
		"### 추천\n→ 붉은 테두리\n구매 버튼이 산다.\nClaude: 붉은 테두리 - 눈에 띈다\nCodex: 회색 그대로 - 덜 시끄럽다\n선택: 붉은 테두리 (추천) | 회색 그대로\n\n커밋: abc1234\n사람: 고른다"
	if got != want {
		t.Fatalf("정본 바이트가 다르다\n got: %q\nwant: %q", got, want)
	}
}

func TestComposeRoundTrip(t *testing.T) {
	nine := sampleDecision()
	nine.Options = nil
	for i := 1; i <= 9; i++ {
		nine.Options = append(nine.Options, OptionInput{Name: fmt.Sprintf("안%d", i+10), Body: fmt.Sprintf("설명 %d", i)})
	}
	nine.Recommend.Name = "안15"
	nine.Judges = []JudgeInput{{Who: "Opus 최종", Pick: "안19", Why: "끝이 낫다"}}
	fenced := sampleDecision()
	fenced.Question = "이 꼴을 쓸까?\n```\n### 질문\n선택: a | b\n사람:\n```\n끝."
	noJudge := sampleDecision()
	noJudge.Judges = nil
	cases := []struct {
		name string
		free string
		c    CardFields
	}{
		{"보기 2 · 판정자 둘", "", CardFields{Decision: ptr(sampleDecision())}},
		{"보기 9 · 판정자 하나 · 자유 본문", "## 맥락\n\n여러 줄\n그림: /tmp/a.png", CardFields{Decision: &nine}},
		{"판정자 없음 · lines", "", CardFields{Decision: &noJudge, Lines: &LinesInput{Human: strs("본다"), Link: &[]LinkInput{{Name: "a | b", URL: "https://x.example/y"}}}}},
		{"글 칸에 코드 덩이", "", CardFields{Decision: &fenced}},
		{"lines 만", "본문", CardFields{Lines: &LinesInput{Preview: strs("https://a.example/?tab=1"), Commit: strs("abc1234", "def5678")}}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if c.c.Decision != nil {
				if ps := CheckDecision(*c.c.Decision); len(ps) > 0 {
					t.Fatalf("입력 판정이 문제를 냈다: %v", codesOf(ps))
				}
			}
			body := Compose(c.free, c.c)
			if ps := Verify(body, c.c, nil); len(ps) > 0 {
				t.Fatalf("Verify(Compose(x), x) 가 비어야 한다: %v\n%s", ps, body)
			}
			if c.c.Decision == nil {
				return
			}
			d := DecisionOf(body, DirectivesOf(body, Bases{}).Choices)
			w := c.c.Decision
			if d == nil || d.Recommended != w.Recommend.Name || len(d.Options) != len(w.Options) || len(d.Judges) != len(w.Judges) {
				t.Fatalf("다시 읽은 결정이 입력과 다르다: %+v", d)
			}
			for i, j := range w.Judges {
				if d.Judges[i].Pick != j.Pick || d.Judges[i].Who != j.Who {
					t.Fatalf("판정자 %d: %+v, want %+v", i, d.Judges[i], j)
				}
			}
		})
	}
}

func ptr[T any](v T) *T { return &v }

// TestFreeBodySwallowsDecision 은 자유 본문이 결정을 삼키는 두 꼴을 겹마다 따로 잰다: 입력 판정(자유 본문) 겹과 다시 읽기(Verify) 겹.
func TestFreeBodySwallowsDecision(t *testing.T) {
	d := sampleDecision()
	c := CardFields{Decision: &d}
	for _, tc := range []struct{ name, free, code string }{
		{"안 닫힌 울타리", "예시:\n```\n코드", CodeFreeFenceOpen},
		{"끝의 빈 사람:", "할 일\n사람:", CodeLineValueNextLine},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := codesOf(CheckFree(tc.free, true, nil)); !slices.Contains(got, tc.code) {
				t.Fatalf("자유 본문 판정 %v 에 %s 가 없다", got, tc.code)
			}
			// 입력 판정 겹을 지나쳤다 쳐도 다시 읽기가 결정 없음을 잡는다.
			got := Verify(Compose(tc.free, c), c, nil)
			found := false
			for _, p := range got {
				found = found || (p.Code == CodeVerify && p.Where == "decision")
			}
			if !found {
				t.Fatalf("Verify 가 결정 사라짐을 못 잡았다: %v", got)
			}
		})
	}
}

// decision 칸과 함께 보낸 자유 본문에서 보드가 결정 절 머리로 읽는 줄은 decision_twice 다(withDecision 일 때만).
func TestFreeBodySectionHeadsWithDecision(t *testing.T) {
	for _, tc := range []struct {
		free       string
		with, bare string // 기대 첫 코드(빈 글 = 문제 없음)
	}{
		{"배경 설명\n질문: 왜 느린가?", CodeDecisionTwice, ""},
		{"### 보기: 가\n설명", CodeDecisionTwice, ""},
		{"### 질문\n무엇?", CodeDecisionTwice, ""},
		{"메모\n선택: 가 / 나", CodeDecisionTwice, CodeChoiceWithout},
		{"## 배경\n그냥 글", "", ""},
		{"질문이 하나 있다", "", ""},
	} {
		first := func(ps []Problem) string {
			if len(ps) == 0 {
				return ""
			}
			return ps[0].Code
		}
		if got := first(CheckFree(tc.free, true, nil)); got != tc.with {
			t.Errorf("%q withDecision: %q, 기대 %q", tc.free, got, tc.with)
		}
		if got := first(CheckFree(tc.free, false, nil)); got != tc.bare {
			t.Errorf("%q lines 만: %q, 기대 %q", tc.free, got, tc.bare)
		}
	}
}

func TestCheckDecisionNames(t *testing.T) {
	bad := []struct{ name, opt, code string }{
		{"|", "A | B", CodeDecisionOptionName},
		{"끝 (추천)", "A (추천)", CodeDecisionOptionName},
		{"앞 공백", " A", CodeDecisionOptionName},
		{"뒤 공백", "A ", CodeDecisionOptionName},
		{"공백만", "   ", CodeDecisionOptionName},
		{"빈", "", CodeDecisionOptionName},
		{"CR", "A\rB", CodeDecisionOptionName},
		{"U+2028", "A B", CodeDecisionOptionName},
		{"U+0085", "A\u0085B", CodeDecisionOptionName},
		{"81룬", strings.Repeat("가", 81), CodeDecisionOptionName},
		{"앞머리", "붉은 테두리 굵게", CodeDecisionOptionPrefix},
	}
	for _, b := range bad {
		t.Run(b.name, func(t *testing.T) {
			d := sampleDecision()
			d.Options = append(d.Options, OptionInput{Name: b.opt, Body: "설명"})
			if got := codesOf(CheckDecision(d)); !slices.Contains(got, b.code) {
				t.Fatalf("이름 %q: %v 에 %s 가 없다", b.opt, got, b.code)
			}
		})
	}
	t.Run("걷으면 같은 둘", func(t *testing.T) {
		d := sampleDecision()
		d.Options[1].Name = "붉은 테두리"
		if got := codesOf(CheckDecision(d)); !slices.Contains(got, CodeDecisionOptionDup) {
			t.Fatalf("%v 에 dup 이 없다", got)
		}
	})
	// 줄 머리로 읽힐 이름도 렌더 자리마다 앞에 고정 글이 서므로 받는다 - 다시 읽기로 확인한다.
	for _, name := range []string{"Opus: B", "### 메모", "추천: x", "사람: x", "선택: y", "```"} {
		t.Run("받음 "+name, func(t *testing.T) {
			d := sampleDecision()
			d.Options[0].Name, d.Recommend.Name, d.Judges[0].Pick = name, name, name
			if ps := CheckDecision(d); len(ps) > 0 {
				t.Fatalf("이름 %q 판정: %v", name, codesOf(ps))
			}
			c := CardFields{Decision: &d}
			if ps := Verify(Compose("", c), c, nil); len(ps) > 0 {
				t.Fatalf("이름 %q 다시 읽기: %v\n%s", name, ps, Compose("", c))
			}
		})
	}
}

func TestCheckDecisionTable(t *testing.T) {
	cases := []struct {
		name string
		mod  func(*DecisionInput)
		code string
	}{
		{"질문 빔", func(d *DecisionInput) { d.Question = " \n " }, CodeDecisionMissing},
		{"보기 설명 빔", func(d *DecisionInput) { d.Options[1].Body = "" }, CodeDecisionMissing},
		{"보기 하나", func(d *DecisionInput) { d.Options = d.Options[:1]; d.Judges = nil }, CodeDecisionOptionsCount},
		{"추천이 보기 밖", func(d *DecisionInput) { d.Recommend.Name = "없는 보기" }, CodeDecisionRecommend},
		{"판정자 이름", func(d *DecisionInput) { d.Judges[0].Who = "Gemini" }, CodeDecisionJudge},
		{"판정자 pick 밖", func(d *DecisionInput) { d.Judges[0].Pick = "없는" }, CodeDecisionJudge},
		{"판정자 why 두 줄", func(d *DecisionInput) { d.Judges[0].Why = "a\nb" }, CodeDecisionJudge},
		{"판정자 7", func(d *DecisionInput) {
			for len(d.Judges) < 7 {
				d.Judges = append(d.Judges, d.Judges[0])
			}
		}, CodeDecisionJudge},
		{"글 칸 결정 머리", func(d *DecisionInput) { d.Background = "a\n### 보기: x" }, CodeDecisionContentLine},
		{"글 칸 ## 머리", func(d *DecisionInput) { d.Background = "## 메모" }, CodeDecisionContentLine},
		{"글 칸 줄 머리 질문:", func(d *DecisionInput) { d.Question = "질문: 무엇" }, CodeDecisionContentLine},
		{"글 칸 규약 줄", func(d *DecisionInput) { d.Options[0].Body = "그림: /a.png" }, CodeDecisionContentLine},
		{"글 칸 비슷한 꼴", func(d *DecisionInput) { d.Options[0].Body = "- 사람: 나" }, CodeDecisionContentLine},
		{"글 칸 울타리 열림", func(d *DecisionInput) { d.Question = "a\n```\nb" }, CodeDecisionContentFence},
		{"추천 까닭 판정자 꼴", func(d *DecisionInput) { d.Recommend.Why = "Claude: 붉은 테두리" }, CodeDecisionContentJudge},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			d := sampleDecision()
			c.mod(&d)
			if got := codesOf(CheckDecision(d)); !slices.Contains(got, c.code) {
				t.Fatalf("%v 에 %s 가 없다", got, c.code)
			}
		})
	}
	t.Run("코드 덩이 안 머리는 됨", func(t *testing.T) {
		d := sampleDecision()
		d.Background = "```\n### 질문\n선택: a | b\n```"
		if ps := CheckDecision(d); len(ps) > 0 {
			t.Fatalf("%v", codesOf(ps))
		}
	})
}

func TestCheckLines(t *testing.T) {
	ok := LinesInput{Preview: strs("https://a.example/x", "http://b.example/p?q=1#h"), Link: &[]LinkInput{{Name: "a|b", URL: "https://a.example"}},
		Commit: strs("abc1234"), Human: strs("본다")}
	if ps := CheckLines(ok, nil); len(ps) > 0 {
		t.Fatalf("받을 값: %v", codesOf(ps))
	}
	many := make([]string, LinesPerKeyMax+1)
	for i := range many {
		many[i] = "x"
	}
	for _, c := range []struct {
		name string
		l    LinesInput
		code string
	}{
		{"미리보기 상대 꼴 아님", LinesInput{Preview: strs("example.com")}, CodeLinePreview},
		{"미리보기 주소 뒤만(?)", LinesInput{Preview: strs("?q=1")}, CodeLinePreview},
		{"미리보기 주소 뒤만(/)", LinesInput{Preview: strs("/p")}, CodeLinePreview},
		{"미리보기 주소 뒤만(#)", LinesInput{Preview: strs("#h")}, CodeLinePreview},
		{"미리보기 공백", LinesInput{Preview: strs("https://a.example/x y")}, CodeLinePreview},
		{"링크 url |", LinesInput{Link: &[]LinkInput{{Name: "a", URL: "https://a.example/|b"}}}, CodeLineLink},
		{"링크 http 아님", LinesInput{Link: &[]LinkInput{{Name: "a", URL: "ftp://a.example"}}}, CodeLineLink},
		{"링크 사용자 정보", LinesInput{Link: &[]LinkInput{{Name: "a", URL: "https://u:p@a.example"}}}, CodeLineLink},
		{"커밋 덧말", LinesInput{Commit: strs("abc1234 (리버트)")}, CodeLineCommit},
		{"커밋 대문자", LinesInput{Commit: strs("ABC1234")}, CodeLineCommit},
		{"사람 빔", LinesInput{Human: strs("")}, CodeLinesValue},
		{"사람 두 줄", LinesInput{Human: strs("a b")}, CodeLinesValue},
		{"키당 상한", LinesInput{Human: &many}, CodeLinesCount},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := codesOf(CheckLines(c.l, nil)); !slices.Contains(got, c.code) {
				t.Fatalf("%v 에 %s 가 없다", got, c.code)
			}
		})
	}
}

// TestCheckBodyTable 은 1.1 · 1.2 표의 줄마다 받는 값과 거절 값 하나씩이다.
func TestCheckBodyTable(t *testing.T) {
	cases := []struct {
		name, body, code string // code 가 빈 글이면 문제 없음
	}{
		{"미리보기 받음", "미리보기: https://a.example/x", ""},
		{"미리보기 주소 뒤만 거절", "미리보기: ?tab=2", CodeLinePreview},
		{"미리보기 거절", "미리보기: 나중에", CodeLinePreview},
		{"그림 경로 받음", "그림: /x/a.png", ""},
		{"그림 참조 받음", "그림: att:sha256:" + strings.Repeat("a", 64) + " a.png", ""},
		{"그림 주소 받음", "그림: https://a.example/a.png", ""},
		{"그림 글 거절", "그림: 나중에 붙인다", CodeLineMediaValue},
		{"그림 확장자 거절", "그림: /x/a.mp4", CodeLineMediaExt},
		{"영상 확장자 받음", "영상: ~/v.webm", ""},
		{"파일 확장자 받음", "파일: /x/log.txt", ""},
		{"링크 받음", "링크: 설계 | https://a.example/d", ""},
		{"링크 거절", "링크: 설계 | a.example", CodeLineLink},
		{"커밋 받음", "커밋: abc1234, def5678", ""},
		{"커밋 거절", "커밋: abc1234 아직", CodeLineCommit},
		{"사람 받음", "사람: 본다", ""},
		{"소유자 거절", "소유자: 본다", CodeLineLegacyOwner},
		{"다음 줄 값", "사람:\n본다", CodeLineValueNextLine},
		{"끝 빈 머리", "할 일\n사람:", CodeLineValueNextLine},
		{"전각 콜론", "사람： 본다", CodeLineNearMiss},
		{"목록 머리", "- 사람: 본다", CodeLineNearMiss},
		{"번호 목록", "1. 그림: /a.png", CodeLineNearMiss},
		{"굵게 안 콜론", "**선택:** a", CodeLineNearMiss},
		{"굵게 밖 콜론", "**사람**: 본다", CodeLineNearMiss},
		{"선택 결정 없이", "선택: a | b", CodeChoiceWithout},
		// 결정인가는 보드 파서의 판정(질문 절 + 보기 절)이다 - 보드가 결정으로 안 읽는 머리 · 콜론 줄은 보통 글이다.
		{"결정 머리만", "### 질문\n무엇", ""},
		{"콜론 없는 보기", "#### 보기\n- a: b", ""},
		{"줄 맨 앞 배경:", "배경: 이렇다", ""},
		{"## 배경 머리", "## 배경\n지금 느리다.\n## 할 일\n고친다", ""},
		{"### 배경 머리", "### 배경\n지금 느리다.", ""},
		{"## 질문들", "## 질문들", ""},
		{"### 보기 좋게 다듬기", "### 보기 좋게 다듬기", ""},
		{"# 추천 순서", "# 추천 순서", ""},
		{"#추천도서", "#추천도서", ""},
		{"배경: 회색", "배경: 회색", ""},
		{"질문: 왜 느린가?", "질문: 왜 느린가?", ""},
		{"보드가 읽는 손 결정(### 꼴)", "### 질문\nq\n### 보기: A\nx\n### 보기: B\ny", CodeDecisionHandwritten},
		{"보드가 읽는 손 결정(콜론 꼴)", "질문: q\n보기:\n- A: x\n- B: y", CodeDecisionHandwritten},
		{"손 결정 앞 선택 줄", "선택: A | B\n질문: q\n보기:\n- A: x\n- B: y", CodeChoiceTwice},
		// 비슷한 꼴은 바로 쓴 규약 줄이었다면 받았을 값일 때만이다 - 보통 목록은 아니다.
		{"목록 파일 보통 글", "- 파일: server/x.go", ""},
		{"목록 링크 보통 글", "- 링크: 자료 폴더", ""},
		{"목록 링크 규약 값", "- 링크: 설계 | https://a.example/d", CodeLineNearMiss},
		{"목록 커밋 sha", "* 커밋: abc1234", CodeLineNearMiss},
		{"전각 선택", "선택： a | b", CodeChoiceWithout},
		{"울타리 열림", "```\n코드", CodeFreeFenceOpen},
		{"코드 덩이 안은 됨", "```\n### 질문\n선택: a\n사람:\n- 사람: x\n```", ""},
		{"할 일 줄은 규약 아님", "할 일: 본다", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := codesOf(CheckBody(c.body, nil))
			if c.code == "" {
				if len(got) > 0 {
					t.Fatalf("문제 없어야 한다: %v", got)
				}
				return
			}
			if !slices.Contains(got, c.code) {
				t.Fatalf("%v 에 %s 가 없다", got, c.code)
			}
		})
	}
}

// incidentBody 는 사건 꼴이다: 콜론 없는 `### 보기` 아래 `- 이름: 설명` 목록, `/` 로 가른 선택 줄.
const incidentBody = "### 질문\n띠를 어떻게 할까?\n### 배경\n지금 띠가 겹친다.\n### 보기\n- 위로 올림: 겹침이 없다\n- 그대로: 일이 없다\n" +
	"### 추천\n위로 올림\n선택: 위로 올림 / 그대로"

// 사건 꼴은 보드가 결정으로 읽지 않는다(콜론 없는 ### 보기) - 고를 보기 없는 선택 줄로 거절되고, 거절 안내는 그 본문에서 결정을 주워 담는다.
func TestIncidentFormRefusedWithSuggestion(t *testing.T) {
	if got := codesOf(CheckBody(incidentBody, nil)); !slices.Equal(got, []string{CodeChoiceWithout}) {
		t.Fatalf("사건 꼴이 choice_without_decision 하나가 아니다: %v", got)
	}
	s := SuggestDecision(incidentBody)
	if s == nil || len(s.Options) != 2 || s.Options[0].Name != "위로 올림" || s.Options[1].Name != "그대로" || s.Question != "띠를 어떻게 할까?" {
		t.Fatalf("제안이 보기 둘을 못 읽었다: %+v", s)
	}
}

func TestMerge(t *testing.T) {
	d := sampleDecision()
	base := Compose("자유 글\n사람: 자유가 가진 줄", CardFields{Decision: &d, Lines: &LinesInput{Human: strs("본다"), Commit: strs("abc1234")}})
	t.Run("한 키만 []", func(t *testing.T) {
		got, ok := mergeBody(base, CardFields{Lines: &LinesInput{Human: &[]string{}}})
		want := strings.Replace(base, "\n사람: 본다", "", 1)
		if !ok || got != want {
			t.Fatalf("ok=%v\n got: %q\nwant: %q", ok, got, want)
		}
	})
	t.Run("nil 키 보존 · 같은 요청 두 번 같은 바이트", func(t *testing.T) {
		req := CardFields{Lines: &LinesInput{Commit: strs("def5678")}}
		a, ok1 := mergeBody(base, req)
		b, ok2 := mergeBody(a, req)
		want := strings.Replace(base, "커밋: abc1234", "커밋: def5678", 1)
		if !ok1 || !ok2 || a != want || b != a {
			t.Fatalf("a=%q\nb=%q\nwant=%q", a, b, want)
		}
	})
	t.Run("결정만 교체 - 나머지 바이트 보존", func(t *testing.T) {
		d2 := sampleDecision()
		d2.Question = "파란 테두리는?"
		free, final, ok := Merge(base, CardFields{Decision: &d2})
		got := Compose(free, final)
		want := strings.Replace(base, "붉은 테두리를 쓸까?", "파란 테두리는?", 1)
		if !ok || got != want {
			t.Fatalf("got %q\nwant %q", got, want)
		}
		if ps := Verify(got, final, nil); len(ps) > 0 {
			t.Fatalf("Verify: %v", ps)
		}
	})
	t.Run("비정본 결정은 ok=false", func(t *testing.T) {
		if _, _, ok := Merge(colonDecisionBody, CardFields{Lines: &LinesInput{Human: strs("x")}}); ok {
			t.Fatal("사건 꼴 위에 칸만 개정이 지나갔다")
		}
	})
	t.Run("결정 없는 본문에 lines", func(t *testing.T) {
		got, ok := mergeBody("그냥 글", CardFields{Lines: &LinesInput{Human: strs("본다")}})
		if !ok || got != "그냥 글\n\n사람: 본다" {
			t.Fatalf("%q", got)
		}
	})
}

// colonDecisionBody 는 보드가 결정으로 읽지만 정본 꼴이 아닌 손 결정이다(콜론 꼴).
const colonDecisionBody = "질문: q\n보기:\n- A: x\n- B: y\n선택: A | B"

func mergeBody(cur string, c CardFields) (string, bool) {
	free, final, ok := Merge(cur, c)
	return Compose(free, final), ok
}

func TestMediaOnlyRewrite(t *testing.T) {
	att := "att:sha256:" + strings.Repeat("b", 64) + " a.png"
	old := "앞 글\n그림: /x/a.png\n사이\n파일: ~/l.txt\n끝"
	cases := []struct {
		name, new string
		want      bool
	}{
		{"정상 이관", "앞 글\n그림: " + att + "\n사이\n파일: ~/l.txt\n끝", true},
		{"못 올림 꼴", "앞 글\n그림: (못 올림: a.png, 허용 밖)\n사이\n파일: ~/l.txt\n끝", true},
		{"같은 수 위반 바꿔치기", "앞 글\n그림: " + att + "\n사이\n파일: ~/l.txt\n끝\n선택: a | b", false},
		{"글 바꿈", "앞 글!\n그림: " + att + "\n사이\n파일: ~/l.txt\n끝", false},
		{"그림 줄 수 변화", "앞 글\n그림: " + att + "\n그림: " + att + "\n사이\n파일: ~/l.txt\n끝", false},
		{"종류 바꿈", "앞 글\n파일: " + att + "\n사이\n파일: ~/l.txt\n끝", false},
		{"경로를 다른 경로로", "앞 글\n그림: /y/b.png\n사이\n파일: ~/l.txt\n끝", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := MediaOnlyRewrite(old, c.new); got != c.want {
				t.Fatalf("got %v want %v", got, c.want)
			}
		})
	}
	t.Run("att → 다른 att", func(t *testing.T) {
		o := "그림: " + att
		n := "그림: att:sha256:" + strings.Repeat("c", 64) + " a.png"
		if MediaOnlyRewrite(o, n) {
			t.Fatal("참조를 다른 참조로 바꾼 것이 지나갔다")
		}
	})
}

func TestDecisionSpanAndResubmit(t *testing.T) {
	d := sampleDecision()
	body := Compose("앞", CardFields{Decision: &d, Lines: &LinesInput{Human: strs("본다")}})
	s, e, ok := DecisionSpan(body)
	if !ok || !strings.HasPrefix(body[s:], "### 질문") || !strings.HasSuffix(body[:e], "회색 그대로") {
		t.Fatalf("덩이 [%d,%d) %q", s, e, body[s:e])
	}
	if ps := CheckBodyOutside(body, s, e, nil); len(ps) > 0 {
		t.Fatalf("덩이 밖 판정: %v", codesOf(ps))
	}
	before := "선택: a | b\n" + body
	s, e, _ = DecisionSpan(before)
	if got := codesOf(CheckBodyOutside(before, s, e, nil)); !slices.Contains(got, CodeChoiceTwice) {
		t.Fatalf("덩이 밖(앞) 둘째 선택 줄: %v", got)
	}
}

// TestDecisionSpanCoversParsedTail 은 덩이 끝이 파서가 실제로 삼킨 줄까지임을 잰다(재제출 비교의 단위). 정본 덩이 뒤에 붙인 꼬리 가운데
// 보드의 결정 묶음을 바꾸는 것은 덩이 안이라 바이트가 달라지고, 결정을 안 바꾸는 꼬리(빈 줄 뒤 lines)는 덩이 밖이다. 기대 끝은 표로 고정한다.
func TestDecisionSpanCoversParsedTail(t *testing.T) {
	d := sampleDecision()
	canon := Compose("", CardFields{Decision: &d})
	colonTail := "질문: q\n보기:\n- A: x\n- B: y"
	for _, c := range []struct{ name, body, wantTail string }{
		{"정본 그대로", canon, "선택: 붉은 테두리 (추천) | 회색 그대로"},
		{"꼬리 판정자 줄", canon + "\nCodex: 회색 그대로 - 사실 이쪽", "Codex: 회색 그대로 - 사실 이쪽"},
		{"빈 줄 뒤 메모", canon + "\n\n메모 한 줄", "메모 한 줄"},
		{"옛 콜론 꼴 꼬리 목록", colonTail + "\n- C: 새 보기", "- C: 새 보기"},
		{"빈 줄 뒤 lines 는 밖", canon + "\n\n사람: 본다", "선택: 붉은 테두리 (추천) | 회색 그대로"},
		{"선택 줄 뒤 추천 절(옛 꼴)", "### 질문\nq\n### 보기: A\nx\n### 보기: B\ny\n선택: A | B\n### 추천\nA 가 낫다", "A 가 낫다"},
	} {
		t.Run(c.name, func(t *testing.T) {
			_, e, ok := DecisionSpan(c.body)
			if !ok || !strings.HasSuffix(c.body[:e], c.wantTail) {
				t.Fatalf("ok=%v 덩이 끝 %q (기대 끝 %q)", ok, c.body[:e], c.wantTail)
			}
		})
	}
}

// TestCardAudit 은 운영 원장의 열린 카드 본문(FD_CARD_AUDIT 가 가리키는 JSON - [{project,id,body}])을 CheckBody 로 세어 코드별 카드 수와 id
// 만 찍는다(본문 · 줄 글 안 찍음). 변수가 없으면 건너뛴다.
func TestCardAudit(t *testing.T) {
	path := os.Getenv("FD_CARD_AUDIT")
	if path == "" {
		t.Skip("FD_CARD_AUDIT 가 없다")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var cards []struct{ Project, ID, Body string }
	if err := json.Unmarshal(raw, &cards); err != nil {
		t.Fatal(err)
	}
	by := map[string][]string{}
	for _, c := range cards {
		seen := map[string]bool{}
		for _, p := range CheckBody(c.Body, nil) {
			if !seen[p.Code] {
				seen[p.Code] = true
				by[p.Code] = append(by[p.Code], c.Project+"/"+c.ID)
			}
		}
	}
	keys := make([]string, 0, len(by))
	for k := range by {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	t.Logf("열린 카드 %d", len(cards))
	for _, k := range keys {
		t.Logf("%s %d %v", k, len(by[k]), by[k])
	}
}

// TestHandDecisionFollowsBoardTable 는 「손 꼴 결정인가」가 보드의 결정 판정과 같은지 공유 표(cards.json 의 decision)로 잰다:
// 표의 기대가 결정이면(want 가 null 아님) 손 본문 판정에 decision_handwritten 이 있고, 아니면 없다.
func TestHandDecisionFollowsBoardTable(t *testing.T) {
	tb := loadTable(t)
	nulls := 0
	for _, c := range tb.Decision {
		isDec := string(c.Want) != "null"
		if !isDec {
			nulls++
		}
		got := slices.Contains(codesOf(CheckBody(c.Body.text(), nil)), CodeDecisionHandwritten)
		if got != isDec {
			t.Errorf("%s: 보드 결정=%v 인데 손 결정 판정=%v", c.Name, isDec, got)
		}
	}
	if nulls < 5 {
		t.Fatalf("결정 아님 사례가 %d 건뿐이다 - 오탐 회귀 사례가 표에 있어야 한다", nulls)
	}
}

// TestCheckDecisionUsesComposedBytes 는 글 칸 판정이 지을 바이트(첫 줄 앞 공백을 걷은 것)로 재는지 본다 - 들여 쓴 머리가 판정을 지나
// 지은 본문에서 0열 머리가 되면 500 이 된다.
func TestCheckDecisionUsesComposedBytes(t *testing.T) {
	for _, c := range []struct {
		name string
		mod  func(*DecisionInput)
	}{
		{"질문 두 칸 들여", func(d *DecisionInput) { d.Question = "  질문: 무엇" }},
		{"질문 한 칸 들여", func(d *DecisionInput) { d.Question = " 질문: x" }},
		{"질문 U+001F", func(d *DecisionInput) { d.Question = "\x1f질문: x" }},
		{"배경 빈 줄 뒤 들여", func(d *DecisionInput) { d.Background = "\n 배경: x" }},
		{"보기 설명 들여 보기:", func(d *DecisionInput) { d.Options[0].Body = "  보기: Z" }},
		{"보기 설명 들여 보기 목록", func(d *DecisionInput) { d.Options[0].Body = " 보기:\n- X: y" }},
		{"추천 까닭 들여", func(d *DecisionInput) { d.Recommend.Why = " 추천: x" }},
	} {
		t.Run(c.name, func(t *testing.T) {
			d := sampleDecision()
			c.mod(&d)
			if got := codesOf(CheckDecision(d)); !slices.Contains(got, CodeDecisionContentLine) {
				t.Fatalf("%v 에 %s 가 없다", got, CodeDecisionContentLine)
			}
		})
	}
}

// TestInputCheckImpliesVerify 는 성질이다: 입력 판정(CheckDecision · CheckLines · CheckFree)이 비면 지은 본문의 다시 읽기(Verify)도 빈다.
// 까다로운 글을 글 칸마다 넣어 본다.
func TestInputCheckImpliesVerify(t *testing.T) {
	tricky := []string{"  질문: 무엇", "\x1f배경: x", " 보기:\n- X: y", "a\n  추천: b", "Claude: x", "### 메모", "## 메모", "선택: a | b",
		"사람:", "- 사람: x", "```\n### 질문\n```", "　질문: x", "줄\r질문: x", "줄 보기: y", "→ 다른 보기", "그림: /a.png",
		"  ", "끝 공백   \n\n\n", "\t\t탭", "**선택:** a"}
	frees := []string{"", "맨 윗줄", "## 배경\n지금", "질문: 왜?", "```\n코드\n```", "사람: 자유"}
	n := 0
	for _, tx := range tricky {
		for field := 0; field < 4; field++ {
			for _, free := range frees {
				d := sampleDecision()
				switch field {
				case 0:
					d.Question = "앞 " + tx
				case 1:
					d.Background = tx
				case 2:
					d.Options[1].Body = tx
				case 3:
					d.Recommend.Why = tx
				}
				c := CardFields{Decision: &d, Lines: &LinesInput{Human: strs("본다")}}
				if len(CheckDecision(d)) > 0 || len(CheckLines(*c.Lines, nil)) > 0 || len(CheckFree(free, true, nil)) > 0 {
					continue
				}
				n++
				if ps := Verify(Compose(free, c), c, nil); len(ps) > 0 {
					t.Errorf("글 %q 칸 %d 자유 %q: 입력 판정은 지났는데 다시 읽기가 어긋났다: %v", tx, field, free, ps)
				}
			}
		}
	}
	if n < 50 {
		t.Fatalf("판정을 지난 조합이 %d 건뿐이다 - 성질을 잰 것이 아니다", n)
	}
}

// TestMergeLinesRetryIdempotent 는 lines 의 `[]` 를 두 번 보내도 자유 본문이 안 줄어드는지 잰다(결정 없는 카드). 바이트 기대값은 표로 고정한다.
func TestMergeLinesRetryIdempotent(t *testing.T) {
	t.Run("자유 문단에 붙은 사람 줄은 lines 가 아니다", func(t *testing.T) {
		cur := "소개\n사람: 본문 메모\n\n사람: 지울 일"
		req := CardFields{Lines: &LinesInput{Human: &[]string{}}}
		free, final, ok := Merge(cur, req)
		if !ok || !MergeStable(free, final) {
			t.Fatalf("첫 개정이 막혔다: ok=%v", ok)
		}
		once := Compose(free, final)
		free2, final2, ok2 := Merge(once, req)
		twice := Compose(free2, final2)
		if !ok2 || once != "소개\n사람: 본문 메모" || twice != once {
			t.Fatalf("once=%q twice=%q", once, twice)
		}
	})
	t.Run("다시 가르면 자유 글이 lines 로 드러나는 개정은 불안정", func(t *testing.T) {
		cur := "A\n\n사람: x\n\n사람: y"
		free, final, ok := Merge(cur, CardFields{Lines: &LinesInput{Human: &[]string{}}})
		if !ok || MergeStable(free, final) {
			t.Fatalf("ok=%v - 드러난 「사람: x」 를 다음 재시도가 지운다", ok)
		}
		free, final, _ = Merge(cur, CardFields{Lines: &LinesInput{Human: strs("z")}})
		if !MergeStable(free, final) || Compose(free, final) != "A\n\n사람: x\n\n사람: z" {
			t.Fatalf("값 교체는 안정이어야 한다: %q", Compose(free, final))
		}
	})
}

// TestPartsSplitsLegacyCommitLine 은 옛 쉼표 · 공백 묶음 커밋 줄이 무관한 개정을 막지 않는지 잰다.
func TestPartsSplitsLegacyCommitLine(t *testing.T) {
	for _, cur := range []string{"할 일\n\n커밋: abc1234, def5678", "할 일\n\n커밋: abc1234 def5678"} {
		free, final, ok := Merge(cur, CardFields{Lines: &LinesInput{Human: strs("본다")}})
		if !ok || !slices.Equal(*final.Lines.Commit, []string{"abc1234", "def5678"}) {
			t.Fatalf("%q: ok=%v commit=%v", cur, ok, final.Lines.Commit)
		}
		if ps := CheckLines(*final.Lines, nil); len(ps) > 0 {
			t.Fatalf("%q: 보내지 않은 커밋 줄로 막혔다: %v", cur, codesOf(ps))
		}
		if got := Compose(free, final); got != "할 일\n\n커밋: abc1234\n커밋: def5678\n사람: 본다" || len(Verify(got, final, nil)) > 0 {
			t.Fatalf("%q → %q", cur, got)
		}
	}
}

// TestCheckDecisionBounded 는 상한을 넘는 입력이 쌍 비교 · 문제 목록을 입력 크기만큼 키우지 않는지 잰다.
func TestCheckDecisionBounded(t *testing.T) {
	d := sampleDecision()
	d.Options = nil
	for i := 0; i < 3000; i++ {
		d.Options = append(d.Options, OptionInput{Name: "같은 이름", Body: "설명"})
	}
	got := codesOf(CheckDecision(d))
	if !slices.Contains(got, CodeDecisionOptionsCount) || slices.Contains(got, CodeDecisionOptionDup) || len(got) > ProblemsMax {
		t.Fatalf("보기 상한 초과: %d 개 %v", len(got), got[:min(len(got), 5)])
	}
	j := sampleDecision()
	for len(j.Judges) < 40 {
		j.Judges = append(j.Judges, JudgeInput{Who: "Gemini", Pick: "x", Why: "y"})
	}
	if n := len(CheckDecision(j)); n != ProblemsMax {
		t.Fatalf("문제 목록 %d 개 - 상한 %d 이어야 한다", n, ProblemsMax)
	}
	var body strings.Builder
	for i := 0; i < 40; i++ {
		body.WriteString("소유자: x\n")
	}
	if n := len(CheckBody(body.String(), nil)); n != ProblemsMax {
		t.Fatalf("본문 문제 목록 %d 개", n)
	}
}

// 질문 도구 꼴(origin: tool): 추천 · 판정자 없이 서고, 추천 절은 「추천 없음(질문 도구)」 한 줄로 짓고, 다시 읽어도 같은 꼴(정본)이다.
// 추천 · 판정자를 실으면 거절, 모르는 출처 꼴도 거절, 보통 결정(origin 없음)은 여전히 추천이 있어야 한다.
func TestDecisionToolOrigin(t *testing.T) {
	tool := DecisionInput{Origin: DecisionOriginTool, Question: "고르세요", Background: "질문 도구로 물었다",
		Options: []OptionInput{{Name: "가", Body: "가 설명"}, {Name: "나", Body: "나 설명"}}}
	if ps := CheckDecision(tool); len(ps) != 0 {
		t.Fatalf("질문 도구 꼴이 거절됐다: %+v", ps)
	}
	body := Compose("", CardFields{Decision: &tool})
	want := "### 질문\n고르세요\n### 배경\n질문 도구로 물었다\n### 보기: 가\n가 설명\n### 보기: 나\n나 설명\n### 추천\n추천 없음(질문 도구)\n선택: 가 | 나"
	if body != want {
		t.Fatalf("질문 도구 꼴 본문 =\n%s\n기대\n%s", body, want)
	}
	if ps := Verify(body, CardFields{Decision: &tool}, nil); len(ps) != 0 {
		t.Fatalf("다시 읽기가 어긋났다: %+v", ps)
	}
	if _, d, _, ok := Parts(body); !ok || d == nil || d.Origin != DecisionOriginTool || d.Recommend != (RecommendInput{}) {
		t.Fatalf("Parts = %v %+v - 정본 질문 도구 꼴이어야 한다", ok, d)
	}
	if RecommendedChoice(body, ChoicesOf(body)) != "" {
		t.Fatal("질문 도구 카드에 추천이 생겼다")
	}
	codeOf := func(ps []Problem) []string {
		var out []string
		for _, p := range ps {
			out = append(out, p.Code)
		}
		return out
	}
	rec := tool
	rec.Recommend = RecommendInput{Name: "가", Why: "까닭"}
	judged := tool
	judged.Judges = []JudgeInput{{Who: "Claude", Pick: "가", Why: "까닭"}}
	odd := tool
	odd.Origin = "Tool"
	plain := tool
	plain.Origin = ""
	for _, c := range []struct {
		name string
		in   DecisionInput
		code string
	}{
		{"추천 실음", rec, CodeDecisionRecommend},
		{"판정자 실음", judged, CodeDecisionJudge},
		{"모르는 출처", odd, CodeDecisionOrigin},
		{"보통 결정은 추천 필수", plain, CodeDecisionRecommend},
	} {
		if got := codeOf(CheckDecision(c.in)); !slices.Contains(got, c.code) {
			t.Errorf("%s: %v, want %s", c.name, got, c.code)
		}
	}
	if got := codeOf(CheckDecisionOrigin(tool, false)); !slices.Equal(got, []string{CodeDecisionOrigin}) {
		t.Fatalf("허락 안 된 쓰기의 질문 도구 꼴 = %v", got)
	}
	if len(CheckDecisionOrigin(tool, true)) != 0 || len(CheckDecisionOrigin(plain, false)) != 0 {
		t.Fatal("CheckDecisionOrigin 이 허락된 쓰기 · 보통 결정을 막았다")
	}
}

// 손으로 쓴 같은 꼴의 보통 결정(추천 표지 보기가 있음)은 질문 도구 꼴로 안 읽힌다.
func TestToolOriginNeedsNoRecommendedOption(t *testing.T) {
	body := "### 질문\nq\n### 배경\nb\n### 보기: 가 (추천)\nx\n### 보기: 나\ny\n### 추천\n추천 없음(질문 도구)\n선택: 가 (추천) | 나"
	if d := looseDecision(body); d == nil || d.Origin != "" {
		t.Fatalf("추천 표지 보기가 있는 결정이 질문 도구 꼴로 읽혔다: %+v", d)
	}
}
