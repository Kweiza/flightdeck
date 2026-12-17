// Package runview 는 작업자 run 표시의 순수 규칙이다 - 시작 · 끝 보고의 꼴 검사와 보드에 얹을 카드별 run 요약.
//
// ★ 표시 전용이다. 업무 판정(꼬리표 · 선점 · 물은 차례 · finish · 닫기)은 이 패키지를 부르지 않고, 이 패키지는 업무 패키지(service ·
// judge)를 부르지 않는다. 원장 · 망 · 시계를 만지지 않는다(시각은 인자로 받는다).
package runview

import (
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/kweiza/flightdeck/internal/store"
)

// StartInput 은 시작 보고의 본문이다(POST /api/v1/runs/start). 기계 · 계정은 본문에 없다 - 표시 인증의 기기 토큰 주체에서만 온다.
type StartInput struct {
	ToolUse string   `json:"tool_use_id"`
	CC      string   `json:"session_cc"`
	Project string   `json:"project"`
	Items   []string `json:"items"`
}

// EndInput 은 끝 보고의 본문이다(POST /api/v1/runs/end).
type EndInput struct {
	ToolUse string `json:"tool_use_id"`
	AgentID string `json:"agent_id,omitempty"`
}

// itemShape 는 카드 id 의 꼴이다(작업자 지시문의 `fd:<id>` 와 같은 꼴).
var itemShape = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]*$`)

// textOK 는 원장에 담는 짧은 글인가다: 비지 않고, 앞뒤 공백 · 제어 문자가 없고, UTF-8 이며 200 바이트 이하다.
func textOK(s string) bool {
	if s == "" || s != strings.TrimSpace(s) || len(s) > 200 || !utf8.ValidString(s) {
		return false
	}
	return !strings.ContainsFunc(s, unicode.IsControl)
}

// CheckStart 는 시작 보고의 꼴 문제다. 문제가 없으면 빈 글이다. 순수 함수다.
func CheckStart(in StartInput) string {
	switch {
	case !store.RunIDValid(in.ToolUse):
		return "tool_use_id 가 꼴(영숫자 · _ · - 1~128자)이 아니다"
	case !textOK(in.CC):
		return "session_cc 가 비었거나 꼴 밖이다"
	case !textOK(in.Project):
		return "project 가 비었거나 꼴 밖이다"
	case len(in.Items) == 0 || len(in.Items) > store.RunCardMax:
		return "items 는 카드 1~16장이다"
	}
	seen := map[string]bool{}
	for _, it := range in.Items {
		if !textOK(it) || !itemShape.MatchString(it) {
			return "items 의 카드 id 가 꼴 밖이다"
		}
		if seen[it] {
			return "items 에 같은 카드가 두 번 있다"
		}
		seen[it] = true
	}
	return ""
}

// CheckEnd 는 끝 보고의 꼴 문제다. 순수 함수다.
func CheckEnd(in EndInput) string {
	switch {
	case !store.RunIDValid(in.ToolUse):
		return "tool_use_id 가 꼴(영숫자 · _ · - 1~128자)이 아니다"
	case in.AgentID != "" && !store.RunIDValid(in.AgentID):
		return "agent_id 가 꼴(영숫자 · _ · - 1~128자)이 아니다"
	}
	return ""
}

// StaleAfter 는 끝 소식 없이 이만큼 지난 열린 run 을 「끝 소식 없음」으로 따로 세는 문턱이다. 띄우기가 업무 훅에서 거절됐거나 끝 훅이
// 돌지 못한 run 이 「도는 중」으로 영영 남지 않게 한다(표시의 정직한 한계 - 표시는 업무 결과를 모른다).
const StaleAfter = 24 * time.Hour

// Card 는 카드 하나의 run 요약이다.
type Card struct {
	Item string `json:"item"`
	// Open 은 끝 소식 없이 StaleAfter 안에 시작한 run 수, Stale 은 그보다 오래된 열린 run 수다.
	Open  int `json:"open"`
	Stale int `json:"stale"`
	// LastStart · LastEnd 는 가장 늦은 시작 · 끝 시각이다(RFC 3339, 없으면 빈 글).
	LastStart string `json:"last_start,omitempty"`
	LastEnd   string `json:"last_end,omitempty"`
}

// View 는 프로젝트 하나의 run 요약이다(GET /api/v1/runs · /ui/runs.json). 카드는 id 순이다.
type View struct {
	Project string `json:"project"`
	Cards   []Card `json:"cards"`
}

// ViewOf 는 run 행들을 카드별 요약으로 접는다. 순수 함수다.
func ViewOf(project string, runs []store.Run, now time.Time) View {
	by := map[string]*Card{}
	last := map[string][2]time.Time{}
	for _, r := range runs {
		c := by[r.Item]
		if c == nil {
			c = &Card{Item: r.Item}
			by[r.Item] = c
		}
		l := last[r.Item]
		if r.StartedAt.After(l[0]) {
			l[0] = r.StartedAt
		}
		switch {
		case !r.EndedAt.IsZero():
			if r.EndedAt.After(l[1]) {
				l[1] = r.EndedAt
			}
		case now.Sub(r.StartedAt) > StaleAfter:
			c.Stale++
		default:
			c.Open++
		}
		last[r.Item] = l
	}
	v := View{Project: project, Cards: []Card{}}
	for item, c := range by {
		l := last[item]
		c.LastStart = stamp(l[0])
		c.LastEnd = stamp(l[1])
		v.Cards = append(v.Cards, *c)
	}
	sort.Slice(v.Cards, func(i, j int) bool { return v.Cards[i].Item < v.Cards[j].Item })
	return v
}

func stamp(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}
