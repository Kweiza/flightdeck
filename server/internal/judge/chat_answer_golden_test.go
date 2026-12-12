package judge_test

import (
	"regexp"
	"strings"
	"testing"

	"github.com/kweiza/flightdeck/internal/board"
	"github.com/kweiza/flightdeck/internal/judge"
)

// 금 표 testdata/chat_answers.json 의 꼴이다(about 의 기본값 규칙).
type goldenCard struct {
	Project   string   `json:"project"`
	Item      string   `json:"item"`
	Options   []string `json:"options"`
	Candidate string   `json:"candidate"`
	Chosen    string   `json:"chosen"`
	Via       string   `json:"via"`
	ViaCC     string   `json:"via_cc"`
}

type goldenTarget struct {
	Item   string `json:"item"`
	Choice string `json:"choice"`
	Queue  bool   `json:"queue"`
	Prior  string `json:"prior"`
}

type goldenChat struct {
	Name   string `json:"name"`
	Prompt struct {
		Text      string `json:"text"`
		Truncated bool   `json:"truncated"`
		Origin    string `json:"origin"`
		Human     string `json:"human"`
		Pending   []struct {
			Token   string         `json:"token"`
			Targets []goldenTarget `json:"targets"`
		} `json:"pending"`
	} `json:"prompt"`
	Asks struct {
		Open            []goldenCard `json:"open"`
		Queue           []goldenCard `json:"queue_takeable"`
		Recent          []goldenCard `json:"recent_chosen"`
		OpenTruncated   bool         `json:"open_truncated"`
		QueueTruncated  bool         `json:"queue_takeable_truncated"`
		RecentTruncated bool         `json:"recent_chosen_truncated"`
		Unknown         bool         `json:"asks_unknown"`
		Cached          bool         `json:"asks_cached"`
	} `json:"asks"`
	Presented struct {
		Known  bool     `json:"known"`
		Cards  []string `json:"cards"`
		Tokens []string `json:"tokens"`
		Other  string   `json:"other"`
		List   bool     `json:"other_list"`
		Stale  []string `json:"stale"`
	} `json:"presented"`
	Want struct {
		Kind    string         `json:"kind"`
		Interp  string         `json:"interp"`
		Reason  string         `json:"reason"`
		Targets []goldenTarget `json:"targets"`
	} `json:"want"`
}

func (g goldenCard) card() judge.ChatCard {
	p := g.Project
	if p == "" {
		p = "p"
	}
	rec := ""
	for _, o := range g.Options {
		if strings.HasSuffix(o, board.RecommendMark) {
			rec = o
		}
	}
	return judge.ChatCard{Project: p, Item: g.Item, AskedTurn: 1, AskedMark: 1, OptsHash: judge.OptsHash(g.Options),
		Options: board.ChatOptions(g.Options, rec), Candidate: g.Candidate}
}

// loadChatGolden 은 금 표를 읽는다(사례 수는 원문에서 따로 센다 - judge.ReadGoldenCases).
func loadChatGolden(t *testing.T) []goldenChat {
	t.Helper()
	var cases []goldenChat
	judge.ReadGoldenCases(t, "chat_answers.json", &cases, func() int { return len(cases) }, 60)
	return cases
}

func (g goldenChat) inputs() (judge.ChatPrompt, judge.ChatAsks, judge.Presented) {
	s := judge.ChatAsks{OpenTruncated: g.Asks.OpenTruncated, QueueTruncated: g.Asks.QueueTruncated,
		RecentTruncated: g.Asks.RecentTruncated, Unknown: g.Asks.Unknown, Cached: g.Asks.Cached}
	byItem := map[string]judge.ChatCard{}
	for _, c := range g.Asks.Open {
		s.Open = append(s.Open, c.card())
		byItem[c.Item] = c.card()
	}
	for _, c := range g.Asks.Queue {
		s.Queue = append(s.Queue, c.card())
		byItem[c.Item] = c.card()
	}
	for _, c := range g.Asks.Recent {
		s.Recent = append(s.Recent, judge.ChatChosen{ChatCard: c.card(), Chosen: c.Chosen, Via: c.Via, ViaCC: c.ViaCC})
		byItem[c.Item] = c.card()
	}
	pr := judge.Presented{Known: g.Presented.Known, Tokens: g.Presented.Tokens, OtherAsk: judge.AskShapeKind(g.Presented.Other),
		OtherList: g.Presented.List}
	for _, it := range g.Presented.Cards {
		c := byItem[it]
		pc := judge.PresentedCard{Project: "p", Item: it, AskedTurn: c.AskedTurn, AskedMark: c.AskedMark, OptsHash: c.OptsHash}
		for _, st := range g.Presented.Stale {
			if st == it {
				pc.AskedMark++
			}
		}
		pr.Cards = append(pr.Cards, pc)
	}
	p := judge.ChatPrompt{Text: g.Prompt.Text, Truncated: g.Prompt.Truncated, Origin: judge.OriginHuman, Human: judge.HumanYes,
		CC: "cc1", Seq: "s1"}
	if g.Prompt.Origin != "" {
		p.Origin = judge.Origin(g.Prompt.Origin)
	}
	if g.Prompt.Human != "" {
		p.Human = judge.HumanVerdict(g.Prompt.Human)
	}
	for _, pc := range g.Prompt.Pending {
		cand := judge.PendingCandidate{Token: pc.Token}
		for _, gt := range pc.Targets {
			c := byItem[gt.Item]
			cand.Targets = append(cand.Targets, judge.ChatTarget{Project: c.Project, Item: gt.Item, Choice: gt.Choice,
				AskedTurn: c.AskedTurn, AskedMark: c.AskedMark, OptsHash: c.OptsHash})
		}
		p.Pending = append(p.Pending, cand)
	}
	return p, s, pr
}

// TestChatAnswersGolden 은 MatchChatAnswer 를 금 표와 맞댄다: 갈래 · 해석 · 까닭 · 대상(카드 · 보기 · 대기열 · 앞 고름). 후보의 토큰은
// 대상의 보기가 모두 정해졌을 때만 있다.
func TestChatAnswersGolden(t *testing.T) {
	for _, g := range loadChatGolden(t) {
		p, s, pr := g.inputs()
		got := judge.MatchChatAnswer(p, s, pr)
		if string(got.Kind) != g.Want.Kind || got.Interp != g.Want.Interp || got.Reason != g.Want.Reason {
			t.Errorf("%s: %q → kind=%s interp=%q reason=%q, 금 표 kind=%s interp=%q reason=%q", g.Name, p.Text, got.Kind, got.Interp,
				got.Reason, g.Want.Kind, g.Want.Interp, g.Want.Reason)
			continue
		}
		var tg []goldenTarget
		for _, x := range got.Targets {
			tg = append(tg, goldenTarget{Item: x.Item, Choice: x.Choice, Queue: x.Queue, Prior: x.Prior})
		}
		if len(tg) != len(g.Want.Targets) {
			t.Errorf("%s: 대상 %+v, 금 표 %+v", g.Name, tg, g.Want.Targets)
			continue
		}
		allChosen := len(tg) > 0
		for i := range tg {
			if tg[i] != g.Want.Targets[i] {
				t.Errorf("%s: 대상 %d %+v, 금 표 %+v", g.Name, i, tg[i], g.Want.Targets[i])
			}
			allChosen = allChosen && tg[i].Choice != ""
		}
		// 후보는 새 토큰을 내고, 승격 확정(confirmed)은 승격한 후보의 토큰을 돌려준다(/act choose 에 candidate 로 싣는다).
		wantToken := (got.Kind == judge.MatchCandidate || got.Interp == judge.InterpConfirmed) && allChosen
		if (got.Token != "") != wantToken || wantToken && !regexp.MustCompile(`^c[0-9a-f]{8}$`).MatchString(got.Token) {
			t.Errorf("%s: 토큰 %q (있어야 함 %v)", g.Name, got.Token, wantToken)
		}
	}
}
