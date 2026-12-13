package board

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"testing"

	"github.com/kweiza/flightdeck/internal/judge"
)

// TestChatAskOfGolden 은 ChatAskOf 를 금 표 testdata/chat_asks.json 과 맞댄다: 읽힌 결정(질문 · 보기 이름 · 추천 · 적었으면 근거)의 수와 칸, 쓰기 판정
// 걸림, 결정 밖 글의 묻기 꼴, 그 응답 뒤 프롬프트의 채팅 답 판정(chatAnswerOf). 사례 수는 원문에서 "name" 키를 따로 세어 맞댄다.
func TestChatAskOfGolden(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "chat_asks.json"))
	if err != nil {
		t.Fatalf("금 표를 못 읽었다: %v", err)
	}
	var tb struct {
		About string `json:"about"`
		Cases []struct {
			Name      string `json:"name"`
			Text      string `json:"text"`
			Decisions []struct {
				Question  string   `json:"question"`
				Options   []string `json:"options"`
				Recommend string   `json:"recommend"`
				Ground    *string  `json:"ground"`
			} `json:"decisions"`
			Problems bool    `json:"problems"`
			Other    *string `json:"other"`
			Answers  []struct {
				Prompt string `json:"prompt"`
				Kind   string `json:"kind"`
				Reason string `json:"reason"`
				Choice string `json:"choice"`
			} `json:"answers"`
		} `json:"cases"`
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&tb); err != nil {
		t.Fatalf("금 표를 못 풀었다: %v", err)
	}
	if n := len(regexp.MustCompile(`"name"\s*:`).FindAll(raw, -1)); n != len(tb.Cases) || n < 20 {
		t.Fatalf("금 표 사례 수: 원문 %d · 푼 것 %d (20 이상이어야 한다)", n, len(tb.Cases))
	}
	for _, c := range tb.Cases {
		a := ChatAskOf(c.Text)
		if len(a.Decisions) != len(c.Decisions) || (len(a.Problems) > 0) != c.Problems {
			t.Errorf("%s: 결정 %d · 걸림 %v(%+v), 금 표 결정 %d · 걸림 %v", c.Name, len(a.Decisions), len(a.Problems) > 0, a.Problems,
				len(c.Decisions), c.Problems)
			continue
		}
		for i, w := range c.Decisions {
			in := a.Decisions[i].Input
			var names []string
			for _, o := range in.Options {
				names = append(names, o.Name)
			}
			if in.Question != w.Question || !slices.Equal(names, w.Options) || in.Recommend.Name != w.Recommend || a.Decisions[i].Head == "" {
				t.Errorf("%s: 결정 %d = 질문 %q 보기 %q 추천 %q, 금 표 %q %q %q", c.Name, i, in.Question, names, in.Recommend.Name,
					w.Question, w.Options, w.Recommend)
			}
			if w.Ground != nil && a.Decisions[i].Ground != *w.Ground {
				t.Errorf("%s: 결정 %d 의 「같은 질문」 근거 %q, 금 표 %q", c.Name, i, a.Decisions[i].Ground, *w.Ground)
			}
		}
		if c.Other != nil && string(a.Other) != *c.Other {
			t.Errorf("%s: 다른 질문 %q, 금 표 %q", c.Name, a.Other, *c.Other)
		}
		for _, w := range c.Answers {
			m := chatAnswerOf(a, w.Prompt)
			choice := ""
			if m.Kind == judge.MatchExact && len(m.Targets) == 1 {
				choice = m.Targets[0].Choice
			}
			if string(m.Kind) != w.Kind || w.Reason != "" && m.Reason != w.Reason || w.Choice != choice {
				t.Errorf("%s: 답 %q → %s(%s) %q, 금 표 %s(%s) %q", c.Name, w.Prompt, m.Kind, m.Reason, choice, w.Kind, w.Reason, w.Choice)
			}
		}
	}
}

// chatAnswerOf 는 응답 판정 a 뒤 사람 프롬프트 prompt 의 채팅 답 판정이다: 읽힌 결정마다 카드(d1 · d2 …)를 열고, 제시 기록은 그 카드 전부와
// 다른 질문(a.Other)이다 - 응답을 읽은 그대로 사람에게 내놓은 경우다.
func chatAnswerOf(a ChatAsk, prompt string) judge.ChatMatch {
	var s judge.ChatAsks
	pr := judge.Presented{Known: true, OtherAsk: a.Other, OtherList: a.OtherList}
	for i, d := range a.Decisions {
		var choices []string
		rec := ""
		for _, o := range d.Input.Options {
			c := o.Name
			if o.Name == d.Input.Recommend.Name {
				c += " " + RecommendMark
				rec = c
			}
			choices = append(choices, c)
		}
		item := fmt.Sprintf("d%d", i+1)
		c := judge.ChatCard{Project: "p", Item: item, AskedTurn: 1, AskedMark: 1, OptsHash: judge.OptsHash(choices), Options: ChatOptions(choices, rec)}
		s.Open = append(s.Open, c)
		pr.Cards = append(pr.Cards, judge.PresentedCard{Project: "p", Item: item, AskedTurn: 1, AskedMark: 1, OptsHash: c.OptsHash})
	}
	return judge.MatchChatAnswer(judge.ChatPrompt{Text: prompt, Origin: judge.OriginHuman, Human: judge.HumanYes, CC: "cc1", Seq: "s1"}, s, pr)
}
