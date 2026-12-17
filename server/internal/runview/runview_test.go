package runview

import (
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/store"
)

func TestCheckStartAndEnd(t *testing.T) {
	ok := StartInput{ToolUse: "toolu_1", CC: "cc", Project: "p", Items: []string{"a", "b/c"}}
	if why := CheckStart(ok); why != "" {
		t.Fatalf("정상 입력 거절: %s", why)
	}
	many := make([]string, store.RunCardMax+1)
	for i := range many {
		many[i] = "c" + strings.Repeat("x", i+1)
	}
	for name, in := range map[string]StartInput{
		"호출 id 꼴":  {ToolUse: "a b", CC: "cc", Project: "p", Items: []string{"a"}},
		"대화 없음":    {ToolUse: "t", Project: "p", Items: []string{"a"}},
		"프로젝트 공백":  {ToolUse: "t", CC: "cc", Project: " p", Items: []string{"a"}},
		"카드 없음":    {ToolUse: "t", CC: "cc", Project: "p"},
		"카드 너무 많음": {ToolUse: "t", CC: "cc", Project: "p", Items: many},
		"카드 꼴":     {ToolUse: "t", CC: "cc", Project: "p", Items: []string{"-a"}},
		"카드 겹침":    {ToolUse: "t", CC: "cc", Project: "p", Items: []string{"a", "a"}},
	} {
		if CheckStart(in) == "" {
			t.Errorf("%s: 받았다", name)
		}
	}
	if CheckEnd(EndInput{ToolUse: "t", AgentID: "ag"}) != "" || CheckEnd(EndInput{ToolUse: "t", AgentID: "a/b"}) == "" || CheckEnd(EndInput{}) == "" {
		t.Error("끝 꼴 판정이 틀렸다")
	}
}

func TestViewOfFoldsRunsPerCard(t *testing.T) {
	now := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	runs := []store.Run{
		{Item: "b", ToolUse: "t1", StartedAt: now.Add(-time.Hour)},
		{Item: "b", ToolUse: "t2", StartedAt: now.Add(-2 * time.Hour), EndedAt: now.Add(-time.Hour)},
		{Item: "a", ToolUse: "t3", StartedAt: now.Add(-StaleAfter - time.Minute)},
	}
	got := ViewOf("p", runs, now)
	want := View{Project: "p", Cards: []Card{
		{Item: "a", Stale: 1, LastStart: "2026-02-28T11:59:00Z"},
		{Item: "b", Open: 1, LastStart: "2026-03-01T11:00:00Z", LastEnd: "2026-03-01T11:00:00Z"},
	}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("%+v\n기대 %+v", got, want)
	}
	if v := ViewOf("p", nil, now); v.Cards == nil || len(v.Cards) != 0 {
		t.Errorf("빈 요약은 빈 배열이어야 한다(null 아님): %+v", v)
	}
}
