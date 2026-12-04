package board

import (
	"strings"
	"testing"
	"time"
)

// workersShape 는 작업자 줄들을 글로 접는다 - 작업자 카드(작업자{그 작업자가 띄운 작업자 줄}). 하위가 없으면 {} 를 안 쓴다.
func workersShape(b *strings.Builder, ws []ProgressWorker) {
	for i, w := range ws {
		if i > 0 {
			b.WriteString(",")
		}
		b.WriteString(w.Card.ID + "(")
		if w.Worker != nil {
			b.WriteString(w.Worker.ID)
		}
		if len(w.Workers) > 0 {
			b.WriteString("{")
			workersShape(b, w.Workers)
			b.WriteString("}")
		}
		b.WriteString(")")
	}
}

// treeCardCounts 는 묶음 전체(선점 줄 · 작업자 줄 - 하위까지)에 카드 id 마다 몇 번 나왔는지다.
func treeCardCounts(ps []ProgressPerson) map[string]int {
	n := map[string]int{}
	var walk func(ws []ProgressWorker)
	walk = func(ws []ProgressWorker) {
		for _, w := range ws {
			n[w.Card.ID]++
			walk(w.Workers)
		}
	}
	for _, p := range ps {
		for _, s := range p.Sessions {
			for _, c := range s.Claimed {
				n[c.ID]++
			}
			walk(s.Workers)
		}
	}
	return n
}

// treeShape 는 묶음을 한 줄 글로 접는다 - 사람 / 세션[선점 카드 | 작업자 카드(작업자{하위})].
func treeShape(ps []ProgressPerson) string {
	var b strings.Builder
	for _, p := range ps {
		who := "?"
		if p.Account != nil {
			who = p.Account.Login
		}
		b.WriteString(who + ":")
		for _, s := range p.Sessions {
			b.WriteString(" " + s.ID + "[")
			for i, c := range s.Claimed {
				if i > 0 {
					b.WriteString(",")
				}
				b.WriteString(c.ID)
			}
			b.WriteString("|")
			workersShape(&b, s.Workers)
			b.WriteString("]")
		}
		b.WriteString("; ")
	}
	return strings.TrimSpace(b.String())
}

func TestProgressTree(t *testing.T) {
	at := func(m int) *time.Time { v := time.Date(2026, 12, 4, 1, m, 0, 0, time.UTC); return &v }
	accounts := map[string]Person{"a-kim": {ID: "a-kim", Login: "kim"}, "a-ahn": {ID: "a-ahn", Login: "ahn"}}
	sess := func(id, acct string, sig *time.Time) ProgressSessionFacts {
		return ProgressSessionFacts{ID: id, Found: true, AccountID: acct, LastSignal: sig}
	}
	cases := []struct {
		name     string
		sessions []ProgressSessionFacts
		cards    []ProgressCardFacts
		want     string
		once     bool // 카드마다 묶음 전체에 꼭 한 번(접기가 카드를 잃거나 두 번 그리지 않는다)
	}{
		{
			name: "사람은 로그인 순 · 계정 모름은 맨 뒤, 세션은 최신 신호 순(신호 없음 뒤 · 같으면 id)",
			sessions: []ProgressSessionFacts{sess("s1", "a-kim", at(1)), sess("s2", "a-kim", at(5)), sess("s3", "", nil),
				sess("s4", "a-ahn", nil), sess("s0", "a-ahn", nil), sess("s5", "a-gone", at(9))},
			want: "ahn: s0[|] s4[|]; kim: s2[|] s1[|]; ?: s5[|] s3[|];",
		},
		{
			name:     "선점이 전부 남이 띄운 카드인 작업자 세션은 띄운 세션 밑으로 접는다",
			sessions: []ProgressSessionFacts{sess("coord", "a-kim", at(3)), sess("w1", "a-kim", at(4)), sess("w2", "a-kim", at(2))},
			cards: []ProgressCardFacts{
				{ID: "x-2", DispatchedBy: "coord", Holder: "w1", ClaimedAt: at(2)},
				{ID: "x-1", DispatchedBy: "coord", Holder: "w2", ClaimedAt: at(1)},
				{ID: "x-3", DispatchedBy: "coord"}, // 아직 아무도 안 잡았다
			},
			want: "kim: coord[|x-1(w2),x-2(w1),x-3()];",
		},
		{
			name:     "자기 몫이 하나라도 있으면 맨 위 줄이고, 남이 띄운 카드는 띄운 세션의 작업자 줄에도 나온다",
			sessions: []ProgressSessionFacts{sess("coord", "a-kim", at(3)), sess("w1", "a-kim", at(4))},
			cards: []ProgressCardFacts{
				{ID: "own-b", Holder: "w1", ClaimedAt: at(2)},
				{ID: "own-a", Holder: "w1", ClaimedAt: at(2)}, // 같은 시각이면 id 순
				{ID: "x-1", DispatchedBy: "coord", Holder: "w1", ClaimedAt: at(1)},
			},
			want: "kim: w1[own-a,own-b|] coord[|x-1(w1)];",
		},
		{
			name:     "띄운 세션이 스스로 쥔 카드는 자기 선점 줄에만, 목록 밖 세션이 띄운 카드는 쥔 세션의 몫이다",
			sessions: []ProgressSessionFacts{sess("coord", "a-kim", at(3))},
			cards: []ProgressCardFacts{
				{ID: "self", DispatchedBy: "coord", Holder: "coord", ClaimedAt: at(1)},
				{ID: "away", DispatchedBy: "gone", Holder: "coord", ClaimedAt: at(2)},
			},
			want: "kim: coord[self,away|];",
		},
		{
			// 2단 사슬: 작업자가 다시 띄운 작업자. 옛 접기는 w2 를 접고 w1 줄 밑에 안 붙여 x-2 가 화면에서 사라졌다.
			name:     "작업자가 다시 띄운 작업자는 그 작업자 줄 밑에 재귀로 붙는다",
			sessions: []ProgressSessionFacts{sess("coord", "a-kim", at(3)), sess("w2", "a-kim", at(5)), sess("w1", "a-kim", at(4))},
			cards: []ProgressCardFacts{
				{ID: "x-2", DispatchedBy: "w1", Holder: "w2", ClaimedAt: at(2)},
				{ID: "x-1", DispatchedBy: "coord", Holder: "w1", ClaimedAt: at(1)},
			},
			want: "kim: coord[|x-1(w1{x-2(w2)})];",
			once: true,
		},
		{
			name: "A→B→C 사슬도 끝까지 편다",
			sessions: []ProgressSessionFacts{sess("w3", "a-kim", at(6)), sess("w2", "a-kim", at(5)), sess("w1", "a-kim", at(4)),
				sess("coord", "a-kim", at(3))},
			cards: []ProgressCardFacts{
				{ID: "x-3", DispatchedBy: "w2", Holder: "w3", ClaimedAt: at(3)},
				{ID: "x-2", DispatchedBy: "w1", Holder: "w2", ClaimedAt: at(2)},
				{ID: "x-1", DispatchedBy: "coord", Holder: "w1", ClaimedAt: at(1)},
			},
			want: "kim: coord[|x-1(w1{x-2(w2{x-3(w3)})})];",
			once: true,
		},
		{
			// 순환: 둘 다 접힘 후보라 뿌리가 없다 - 닿지 못한 접힘 후보는 입력 순으로 뿌리가 되고, 방문 표시가 되돌아오는 고리를 끊는다.
			name:     "서로 띄운 순환은 입력 순 첫 세션이 뿌리이고 고리는 한 번만 편다",
			sessions: []ProgressSessionFacts{sess("a", "a-kim", at(3)), sess("b", "a-kim", at(4))},
			cards: []ProgressCardFacts{
				{ID: "x-a", DispatchedBy: "a", Holder: "b", ClaimedAt: at(1)},
				{ID: "x-b", DispatchedBy: "b", Holder: "a", ClaimedAt: at(2)},
			},
			want: "kim: a[|x-a(b{x-b(a)})];",
			once: true,
		},
		{
			// 한 작업자가 두 세션이 띄운 카드를 쥐었다 - 하위는 처음 닿는 자리에 한 번만 펴고, 다른 자리에는 카드 줄만 낸다.
			name:     "두 자리에서 닿는 작업자의 하위는 처음 자리에만 편다",
			sessions: []ProgressSessionFacts{sess("c1", "a-kim", at(3)), sess("c2", "a-kim", at(2)), sess("w", "a-kim", at(4)), sess("v", "a-kim", at(5))},
			cards: []ProgressCardFacts{
				{ID: "x-1", DispatchedBy: "c1", Holder: "w", ClaimedAt: at(1)},
				{ID: "x-2", DispatchedBy: "c2", Holder: "w", ClaimedAt: at(1)},
				{ID: "x-3", DispatchedBy: "w", Holder: "v", ClaimedAt: at(1)},
			},
			want: "kim: c1[|x-1(w{x-3(v)})] c2[|x-2(w)];",
			once: true,
		},
		{
			name:     "목록에 없는 세션이 쥔 카드는 어디에도 안 붙는다(부르는 쪽이 세션을 다 넣는다)",
			sessions: []ProgressSessionFacts{sess("coord", "a-kim", at(3))},
			cards:    []ProgressCardFacts{{ID: "lost", Holder: "nobody", ClaimedAt: at(1)}},
			want:     "kim: coord[|];",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			tree := ProgressTree(c.sessions, c.cards, accounts)
			if got := treeShape(tree); got != c.want {
				t.Errorf("\n got %s\nwant %s", got, c.want)
			}
			if c.once {
				n := treeCardCounts(tree)
				for _, card := range c.cards {
					if n[card.ID] != 1 {
						t.Errorf("카드 %s 가 묶음에 %d 번 나왔다(바라는 것 1): %v", card.ID, n[card.ID], n)
					}
				}
			}
		})
	}
	// 빈 입력은 빈 목록이다(nil 이 아니라 [] - 화면이 「읽었고 0」으로 그린다). 세션 줄의 카드 목록도 [] 다.
	if got := ProgressTree(nil, nil, nil); got == nil || len(got) != 0 {
		t.Errorf("빈 입력 = %#v", got)
	}
	one := ProgressTree([]ProgressSessionFacts{sess("s", "", nil)}, nil, nil)
	if one[0].Sessions[0].Claimed == nil || one[0].Sessions[0].Workers == nil {
		t.Errorf("세션 줄의 카드 목록이 nil 이다: %#v", one[0].Sessions[0])
	}
}
