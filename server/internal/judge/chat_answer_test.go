package judge

import (
	"slices"
	"testing"
)

// chatBase 는 exact 가 서는 바탕이다: 열린 카드 q1(보기 「A안 (추천)」 · 「B안」), 직전 응답이 q1 을 내놓았고 다른 질문 없음, 사람 출처 ·
// 사람 손 「예」. 시험은 여기서 한 겹씩만 바꾼다.
func chatBase() (ChatPrompt, ChatAsks, Presented) {
	opts := []string{"A안 (추천)", "B안"}
	c := ChatCard{Project: "p", Item: "q1", AskedTurn: 7, AskedMark: 9, OptsHash: OptsHash(opts),
		Options: []ChatOption{{Name: "A안", Choice: opts[0], Recommended: true}, {Name: "B안", Choice: opts[1]}}}
	p := ChatPrompt{Text: "A로 해", Origin: OriginHuman, Human: HumanYes, CC: "cc1", Seq: "s1"}
	s := ChatAsks{Open: []ChatCard{c}}
	pr := Presented{Known: true, Cards: []PresentedCard{{Project: "p", Item: "q1", AskedTurn: 7, AskedMark: 9, OptsHash: c.OptsHash}}}
	return p, s, pr
}

// TestChatExactBase 는 바탕이 exact 인가다 - 아래 한 겹 시험들이 「그 한 겹 때문에」 빨강임을 보장한다.
func TestChatExactBase(t *testing.T) {
	p, s, pr := chatBase()
	got := MatchChatAnswer(p, s, pr)
	if got.Kind != MatchExact || got.Interp != InterpExact || len(got.Targets) != 1 || got.Targets[0].Choice != "A안 (추천)" ||
		got.Targets[0].AskedTurn != 7 || got.Targets[0].AskedMark != 9 || got.Targets[0].OptsHash != s.Open[0].OptsHash || got.Token != "" {
		t.Fatalf("바탕이 exact 가 아니다: %+v", got)
	}
}

// TestChatExactConditionsOneAtATime 은 exact 조건 여섯을 하나씩 어긴다. 어느 조건이든 판정에서 빼면 그 줄만 exact 가 되어 빨강이다.
func TestChatExactConditionsOneAtATime(t *testing.T) {
	cases := []struct {
		name   string
		mut    func(*ChatPrompt, *ChatAsks, *Presented)
		reason string
		kind   MatchKind
	}{
		{"1 남는 낱말", func(p *ChatPrompt, _ *ChatAsks, _ *Presented) { p.Text = "A로 하고 나머지는 내일" }, ReasonCond, MatchCandidate},
		{"1 잘린 원문", func(p *ChatPrompt, _ *ChatAsks, _ *Presented) { p.Truncated = true }, ReasonTruncated, MatchCandidate},
		{"1 치환 문자", func(p *ChatPrompt, s *ChatAsks, _ *Presented) {
			s.Open[0].Options[1].Name = "B\uFFFD 안"
			p.Text = "B\uFFFD 안으로 해"
		}, ReasonTruncated, MatchCandidate},
		{"1 비 UTF-8", func(p *ChatPrompt, s *ChatAsks, _ *Presented) {
			s.Open[0].Options[1].Name = "B\xff 안"
			p.Text = "B\xff 안으로 해"
		}, ReasonTruncated, MatchCandidate},
		{"2 제시 기록 없음", func(_ *ChatPrompt, _ *ChatAsks, pr *Presented) { *pr = Presented{} }, ReasonNoPrez, MatchCandidate},
		{"2 제시 카드 0", func(_ *ChatPrompt, _ *ChatAsks, pr *Presented) { pr.Cards = nil }, ReasonNoPrez, MatchCandidate},
		{"2 다른 질문", func(_ *ChatPrompt, _ *ChatAsks, pr *Presented) { pr.OtherAsk = ShapeYesNo }, ReasonOther, MatchNone},
		{"3 카드 둘", func(_ *ChatPrompt, s *ChatAsks, pr *Presented) {
			c := s.Open[0]
			c.Item = "q2"
			s.Open = append(s.Open, c)
			pr.Cards = append(pr.Cards, PresentedCard{Project: "p", Item: "q2", AskedTurn: 7, AskedMark: 9, OptsHash: c.OptsHash})
		}, ReasonMulti, MatchCandidate},
		{"3 보기 동률", func(_ *ChatPrompt, s *ChatAsks, _ *Presented) { s.Open[0].Options[1].Name = "A안 다른" }, ReasonMulti, MatchCandidate},
		{"4 차례 다름", func(_ *ChatPrompt, _ *ChatAsks, pr *Presented) { pr.Cards[0].AskedTurn = 6 }, ReasonStale, MatchCandidate},
		{"4 세대 다름", func(_ *ChatPrompt, _ *ChatAsks, pr *Presented) { pr.Cards[0].AskedMark = 8 }, ReasonStale, MatchCandidate},
		{"4 보기 지문 다름", func(_ *ChatPrompt, _ *ChatAsks, pr *Presented) { pr.Cards[0].OptsHash = "x" }, ReasonStale, MatchCandidate},
		{"5 open 잘림", func(_ *ChatPrompt, s *ChatAsks, _ *Presented) { s.OpenTruncated = true }, ReasonAsks, MatchCandidate},
		{"5 queue 잘림", func(_ *ChatPrompt, s *ChatAsks, _ *Presented) { s.QueueTruncated = true }, ReasonAsks, MatchCandidate},
		{"5 recent 잘림", func(_ *ChatPrompt, s *ChatAsks, _ *Presented) { s.RecentTruncated = true }, ReasonAsks, MatchCandidate},
		{"5 모름", func(_ *ChatPrompt, s *ChatAsks, _ *Presented) { s.Unknown = true }, ReasonAsks, MatchCandidate},
		{"5 캐시", func(_ *ChatPrompt, s *ChatAsks, _ *Presented) { s.Cached = true }, ReasonAsks, MatchCandidate},
		{"6 사람 손 모름", func(p *ChatPrompt, _ *ChatAsks, _ *Presented) { p.Human = HumanUnknown }, ReasonHand, MatchCandidate},
		{"6 사람 손 아님", func(p *ChatPrompt, _ *ChatAsks, _ *Presented) { p.Human = HumanNo }, ReasonHand, MatchCandidate},
		{"6 하네스 출처", func(p *ChatPrompt, _ *ChatAsks, _ *Presented) { p.Origin = OriginHarness }, ReasonOrigin, MatchNone},
		{"6 모르는 출처", func(p *ChatPrompt, _ *ChatAsks, _ *Presented) { p.Origin = OriginUnknown }, ReasonOrigin, MatchNone},
	}
	for _, c := range cases {
		p, s, pr := chatBase()
		c.mut(&p, &s, &pr)
		got := MatchChatAnswer(p, s, pr)
		if got.Kind != c.kind || got.Reason != c.reason {
			t.Errorf("%s: kind=%s reason=%q, 기대 %s %q", c.name, got.Kind, got.Reason, c.kind, c.reason)
		}
	}
}

// TestChatSelfIdentifyingSkipsPresentation 은 자기 식별 지시어(카드 id · 하나뿐인 서술형 이름)가 제시 근거 없이도 exact 이고, 일반 지시어는
// 같은 자리에서 exact 가 아닌가다 - 제시 근거 검사를 빼면 일반 지시어 줄이 빨강이다.
func TestChatSelfIdentifyingSkipsPresentation(t *testing.T) {
	for _, c := range []struct {
		text string
		want MatchKind
	}{{"q1 B", MatchExact}, {"q1 추천대로", MatchExact}, {"B로 해", MatchCandidate}, {"추천대로", MatchCandidate}, {"2번", MatchCandidate}} {
		p, s, _ := chatBase()
		p.Text = c.text
		if got := MatchChatAnswer(p, s, Presented{}); got.Kind != c.want {
			t.Errorf("%q (제시 기록 없음): %s, 기대 %s", c.text, got.Kind, c.want)
		}
	}
}

// TestAnswerStemsEndingBeforeParticle 은 어미를 먼저 걷고 조사를 걷는가다 - 순서를 바꾸면 「A로 해」의 줄기에 「A」가 없다.
func TestAnswerStemsEndingBeforeParticle(t *testing.T) {
	for in, want := range map[string]string{"A로 해": "A", "추천대로 해": "추천", "B안으로 가자": "B안", "2번으로 해줘": "2번",
		"1번으로 만들어줘": "1번", "A로 계속해": "A"} {
		got := answerStems(in)
		if !slices.ContainsFunc(got, func(st answerStem) bool { return st.text == want }) {
			t.Errorf("answerStems(%q) = %+v, %q 가 없다", in, got, want)
		}
	}
}

// TestCandidateTokenDeterministic 은 후보 토큰이 재료(대화 · 접수 번호 · 카드 · 차례 · 보기 지문)마다 갈리고, 대상 순서와 무관하며, 보기가
// 안 정해진 대상이 있으면 빈 글인가다.
func TestCandidateTokenDeterministic(t *testing.T) {
	a := ChatTarget{Project: "p", Item: "q1", Choice: "A", AskedTurn: 1, OptsHash: "h1"}
	b := ChatTarget{Project: "p", Item: "q2", Choice: "B", AskedTurn: 2, OptsHash: "h2"}
	base := CandidateToken("cc", "s", []ChatTarget{a, b})
	if len(base) != 9 || base[0] != 'c' || base != CandidateToken("cc", "s", []ChatTarget{b, a}) {
		t.Fatalf("토큰 %q 가 꼴이 아니거나 순서에 따라 갈린다", base)
	}
	vary := func(f func(*ChatTarget)) string { x := a; f(&x); return CandidateToken("cc", "s", []ChatTarget{x, b}) }
	for name, got := range map[string]string{
		"대화":    CandidateToken("cc2", "s", []ChatTarget{a, b}),
		"접수":    CandidateToken("cc", "s2", []ChatTarget{a, b}),
		"카드":    vary(func(x *ChatTarget) { x.Item = "q3" }),
		"프로젝트":  vary(func(x *ChatTarget) { x.Project = "p2" }),
		"차례":    vary(func(x *ChatTarget) { x.AskedTurn = 9 }),
		"보기 지문": vary(func(x *ChatTarget) { x.OptsHash = "h9" }),
	} {
		if got == base {
			t.Errorf("%s 가 바뀌어도 토큰이 같다", name)
		}
	}
	if CandidateToken("cc", "s", []ChatTarget{a, {Project: "p", Item: "q4"}}) != "" || CandidateToken("cc", "s", nil) != "" {
		t.Error("보기 없는 대상 · 빈 대상에 토큰이 생겼다")
	}
}

// TestChatPromotionNeedsEveryCondition 은 「예」 승격 조건을 하나씩 뺀다(FB 의 뿌리).
func TestChatPromotionNeedsEveryCondition(t *testing.T) {
	setup := func() (ChatPrompt, ChatAsks, Presented) {
		p, s, pr := chatBase()
		tok := "c0000beef"
		s.Open[0].Candidate = tok
		c := s.Open[0]
		p.Text = "응"
		p.Pending = []PendingCandidate{{Token: tok, Targets: []ChatTarget{{Project: "p", Item: "q1", Choice: "B안", AskedTurn: c.AskedTurn,
			AskedMark: c.AskedMark, OptsHash: c.OptsHash}}}}
		pr.Tokens = []string{tok}
		return p, s, pr
	}
	p, s, pr := setup()
	if got := MatchChatAnswer(p, s, pr); got.Kind != MatchExact || got.Interp != InterpConfirmed || got.Targets[0].Choice != "B안" {
		t.Fatalf("승격 바탕이 서지 않았다: %+v", got)
	}
	for name, mut := range map[string]func(*ChatPrompt, *ChatAsks, *Presented){
		"토큰 미제시":   func(_ *ChatPrompt, _ *ChatAsks, pr *Presented) { pr.Tokens = nil },
		"다른 질문":    func(_ *ChatPrompt, _ *ChatAsks, pr *Presented) { pr.OtherAsk = ShapeYesNo },
		"「예」 아님":   func(p *ChatPrompt, _ *ChatAsks, _ *Presented) { p.Text = "응 근데 잠깐" },
		"서버 후보 다름": func(_ *ChatPrompt, s *ChatAsks, _ *Presented) { s.Open[0].Candidate = "c0000cafe" },
		"차례 바뀜":    func(_ *ChatPrompt, s *ChatAsks, _ *Presented) { s.Open[0].AskedTurn++ },
		"세대 바뀜":    func(_ *ChatPrompt, s *ChatAsks, _ *Presented) { s.Open[0].AskedMark++ },
		"보기 지문 바뀜": func(_ *ChatPrompt, s *ChatAsks, _ *Presented) { s.Open[0].OptsHash = "x" },
		"잘린 원문":    func(p *ChatPrompt, _ *ChatAsks, _ *Presented) { p.Truncated = true },
		"캐시 스냅숏":   func(_ *ChatPrompt, s *ChatAsks, _ *Presented) { s.Cached = true },
		"제시 기록 없음": func(_ *ChatPrompt, _ *ChatAsks, pr *Presented) { pr.Known = false },
		"스냅숏 잘림":   func(_ *ChatPrompt, s *ChatAsks, _ *Presented) { s.OpenTruncated = true },
		"사람 손 모름":  func(p *ChatPrompt, _ *ChatAsks, _ *Presented) { p.Human = HumanUnknown },
		"보인 토큰이 둘": func(p *ChatPrompt, _ *ChatAsks, pr *Presented) {
			p.Pending = append(p.Pending, PendingCandidate{Token: "c1", Targets: p.Pending[0].Targets})
			pr.Tokens = append(pr.Tokens, "c1")
		},
	} {
		p, s, pr := setup()
		mut(&p, &s, &pr)
		if got := MatchChatAnswer(p, s, pr); got.Interp == InterpConfirmed || got.Kind == MatchExact {
			t.Errorf("%s: 승격됐다 %+v", name, got)
		}
	}
}

// TestPresentedAllNeedsEveryCard 는 제시 근거가 가리킨 카드 **모두**의 제시를 요구하는가다. 일반 지시어는 제시 카드에서만 맞추므로 지금 길에서는
// 늘 서지만, 그 맞춤(generalRefs)이 넓어져도 근거가 따로 막는다.
func TestPresentedAllNeedsEveryCard(t *testing.T) {
	_, s, pr := chatBase()
	c := s.Open[0]
	c.Item = "q2"
	s.Open = append(s.Open, c)
	m := matcher{s: s, pr: pr, refs: s.refs()}
	if !m.presentedAll([]int{0}) || m.presentedAll([]int{0, 1}) || m.presentedAll([]int{1}) || m.presentedAll(nil) {
		t.Error("제시 근거가 제시 안 된 카드를 받았거나 제시된 카드를 거절했다")
	}
}
