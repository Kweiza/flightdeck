package board

import (
	"strings"
	"testing"
	"time"
)

// treeShape 는 묶음을 한 줄 글로 접는다 - 사람 / 세션[선점 카드 | 작업자 카드(작업자)].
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
			for i, w := range s.Workers {
				if i > 0 {
					b.WriteString(",")
				}
				b.WriteString(w.Card.ID + "(")
				if w.Worker != nil {
					b.WriteString(w.Worker.ID)
				}
				b.WriteString(")")
			}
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
			name:     "목록에 없는 세션이 쥔 카드는 어디에도 안 붙는다(부르는 쪽이 세션을 다 넣는다)",
			sessions: []ProgressSessionFacts{sess("coord", "a-kim", at(3))},
			cards:    []ProgressCardFacts{{ID: "lost", Holder: "nobody", ClaimedAt: at(1)}},
			want:     "kim: coord[|];",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := treeShape(ProgressTree(c.sessions, c.cards, accounts)); got != c.want {
				t.Errorf("\n got %s\nwant %s", got, c.want)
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
