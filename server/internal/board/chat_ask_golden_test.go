package board

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"testing"
)

// TestChatAskOfGolden 은 ChatAskOf 를 금 표 testdata/chat_asks.json 과 맞댄다: 읽힌 결정(질문 · 보기 이름 · 추천)의 수와 칸, 쓰기 판정
// 걸림, 결정 밖 글의 묻기 꼴. 사례 수는 원문에서 "name" 키를 따로 세어 맞댄다.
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
			} `json:"decisions"`
			Problems bool    `json:"problems"`
			Other    *string `json:"other"`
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
		}
		if c.Other != nil && string(a.Other) != *c.Other {
			t.Errorf("%s: 다른 질문 %q, 금 표 %q", c.Name, a.Other, *c.Other)
		}
	}
}
