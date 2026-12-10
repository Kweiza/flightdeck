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

// composeTableCases 는 cards.json 의 decision 표에 실은 정본 사례의 입력이다(이름이 표의 name 과 같다). 표의 body 가 Compose 의 바이트와 같고,
// 같은 표를 Python 판(board/test_card_table.py)이 board.py 로 읽어 같은 결정 묶음을 낸다 - 서버가 지은 본문을 두 파서가 같게 읽는다.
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
		{"lines 만", "본문", CardFields{Lines: &LinesInput{Preview: strs("?tab=1"), Commit: strs("abc1234", "def5678")}}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if c.c.Decision != nil {
				if ps := CheckDecision(*c.c.Decision); len(ps) > 0 {
					t.Fatalf("입력 판정이 문제를 냈다: %v", codesOf(ps))
				}
			}
			body := Compose(c.free, c.c)
			if ps := Verify(body, c.c); len(ps) > 0 {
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

// TestFreeBodyB1 은 자유 본문이 결정을 삼키는 두 꼴을 겹마다 따로 잰다: 입력 판정(자유 본문) 겹과 다시 읽기(Verify) 겹.
func TestFreeBodyB1(t *testing.T) {
	d := sampleDecision()
	c := CardFields{Decision: &d}
	for _, tc := range []struct{ name, free, code string }{
		{"안 닫힌 울타리", "예시:\n```\n코드", CodeFreeFenceOpen},
		{"끝의 빈 사람:", "할 일\n사람:", CodeLineValueNextLine},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := codesOf(CheckFree(tc.free)); !slices.Contains(got, tc.code) {
				t.Fatalf("자유 본문 판정 %v 에 %s 가 없다", got, tc.code)
			}
			// 입력 판정 겹을 지나쳤다 쳐도 다시 읽기가 결정 없음을 잡는다.
			got := Verify(Compose(tc.free, c), c)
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
			if ps := Verify(Compose("", c), c); len(ps) > 0 {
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
	ok := LinesInput{Preview: strs("https://a.example/x", "?q=1", "/p", "#h"), Link: &[]LinkInput{{Name: "a|b", URL: "https://a.example"}},
		Commit: strs("abc1234"), Human: strs("본다")}
	if ps := CheckLines(ok); len(ps) > 0 {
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
			if got := codesOf(CheckLines(c.l)); !slices.Contains(got, c.code) {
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
		{"미리보기 상대 받음", "미리보기: ?tab=2", ""},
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
		{"결정 머리", "### 질문\n무엇", CodeDecisionHandwritten},
		{"콜론 없는 보기", "#### 보기\n- a: b", CodeDecisionHandwritten},
		{"줄 맨 앞 배경:", "배경: 이렇다", CodeDecisionHandwritten},
		{"전각 선택", "선택： a | b", CodeChoiceWithout},
		{"울타리 열림", "```\n코드", CodeFreeFenceOpen},
		{"코드 덩이 안은 됨", "```\n### 질문\n선택: a\n사람:\n- 사람: x\n```", ""},
		{"할 일 줄은 규약 아님", "할 일: 본다", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := codesOf(CheckBody(c.body))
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

func TestIncidentFormRefusedWithSuggestion(t *testing.T) {
	if got := codesOf(CheckBody(incidentBody)); !slices.Contains(got, CodeDecisionHandwritten) {
		t.Fatalf("사건 꼴이 decision_handwritten 이 아니다: %v", got)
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
		if ps := Verify(got, final); len(ps) > 0 {
			t.Fatalf("Verify: %v", ps)
		}
	})
	t.Run("비정본 결정은 ok=false", func(t *testing.T) {
		if _, _, ok := Merge(incidentBody, CardFields{Lines: &LinesInput{Human: strs("x")}}); ok {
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
	if ps := CheckBodyOutside(body, s, e); len(ps) > 0 {
		t.Fatalf("덩이 밖 판정: %v", codesOf(ps))
	}
	extra := body + "\n선택: a | b"
	s, e, _ = DecisionSpan(extra)
	if got := codesOf(CheckBodyOutside(extra, s, e)); !slices.Contains(got, CodeChoiceTwice) {
		t.Fatalf("덩이 밖 둘째 선택 줄: %v", got)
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
		for _, p := range CheckBody(c.Body) {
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
