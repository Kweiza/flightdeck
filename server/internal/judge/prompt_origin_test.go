package judge

import (
	"strings"
	"testing"
)

// TestPromptOriginGolden 은 PromptOrigin 을 금 표 testdata/prompt_origin.json 과 맞댄다.
func TestPromptOriginGolden(t *testing.T) {
	var cases []struct {
		Name     string `json:"name"`
		Prompt   string `json:"prompt"`
		Human    string `json:"human"`
		Received *bool  `json:"received"`
		Want     string `json:"want"`
	}
	ReadGoldenCases(t, "prompt_origin.json", &cases, func() int { return len(cases) }, 19)
	for _, c := range cases {
		hint := OriginHint{Received: c.Received == nil || *c.Received, Human: HumanVerdict(c.Human)}
		if got := PromptOrigin(c.Prompt, hint); string(got) != c.Want {
			t.Errorf("%s: PromptOrigin(%q, %+v) = %s, 금 표 %s", c.Name, c.Prompt, hint, got, c.Want)
		}
	}
}

// TestPromptOriginDoorbellIsHarness 는 fd 가 실제로 내는 초인종 봉투(DoorbellEnvelope)가 하네스 출처로 읽히는가다 - 봉투 꼴이 바뀌면 빨강이다.
func TestPromptOriginDoorbellIsHarness(t *testing.T) {
	for _, mode := range []string{"bypassPermissions", "default"} {
		env := DoorbellEnvelope("깨움", mode)
		if got := PromptOrigin(env, OriginHint{Received: true, Human: HumanYes}); got != OriginHarness {
			t.Errorf("봉투 %q 가 %s 로 읽혔다", strings.SplitN(env, "\n", 2)[0], got)
		}
	}
}
