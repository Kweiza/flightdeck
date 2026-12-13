package judge

import (
	"testing"
	"time"
)

// 대화 증명: 토큰의 기계 · 행이 있음 · 행의 기계 · 행의 지금 cc 가 밝힌 cc 와 같음 - 넷 중 하나라도 어긋나면 거절이다.
func TestAsksProofNeedsTheTokensRowAndItsCurrentConversation(t *testing.T) {
	row := CardSession{ID: "s", Machine: "m", CC: "c"}
	for _, tc := range []struct {
		name        string
		authMachine string
		row         CardSession
		found       bool
		cc          string
		want        AsksRefusal
	}{
		{"선다", "m", row, true, "c", ""},
		{"기기 토큰 아님", "", row, true, "c", AsksNoDevice},
		{"행 없음", "m", CardSession{}, false, "c", AsksUnproven},
		{"행 없음 표지가 이긴다(값이 남은 행)", "m", row, false, "c", AsksUnproven},
		{"다른 기계의 행", "m2", row, true, "c", AsksUnproven},
		{"지난 cc", "m", row, true, "c-old", AsksUnproven},
		{"빈 cc", "m", CardSession{ID: "s", Machine: "m"}, true, "", AsksUnproven},
	} {
		if got := AsksProof(tc.authMachine, tc.row, tc.found, tc.cc); got != tc.want {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
}

// 자리: 이 대화 몫(PassAsker)의 답 없는 차례만 open, 대기열로 열린 답 없는 차례는 queue, 그 밖(답한 카드 - 최근 고름은 따로 · 다른 대화 ·
// 차례 밖 · 사람 상태 밖)은 안 싣는다.
func TestAskPlaceOfKeepsTheConversationBoundary(t *testing.T) {
	human, done, back := []string{StatusHuman}, []string{StatusHumanDone}, []string{StatusHumanAsk}
	for _, tc := range []struct {
		name   string
		kind   GateKind
		labels []string
		want   AskPlace
	}{
		{"내 물음", PassAsker, human, AskOpen},
		{"내 물음의 옛 철자", PassAsker, []string{WireName(StatusHuman)}, AskOpen},
		{"내 답함(최근 고름은 따로 묻는다)", PassAsker, done, AskNone},
		{"내 돌아온 물음", PassAsker, back, AskNone},
		{"살아 있는 다른 대화", Refuse, human, AskNone},
		{"밝히지 않은 넘김", RefuseUnproven, human, AskNone},
		{"선점 행", PassHolder, human, AskNone},
		{"받을 세션 없음", OpenNoAsker, human, AskQueue},
		{"조용함", OpenAskerGone, human, AskQueue},
		{"받을 세션 없음 · 답함", OpenNoAsker, done, AskNone},
		{"차례 밖", OpenNoTurn, human, AskNone},
		{"세션 없음", OpenSessionless, human, AskNone},
	} {
		if got := AskPlaceOf(GateVerdict{Kind: tc.kind}, tc.labels); got != tc.want {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestChosenRecentWindow(t *testing.T) {
	now := time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name   string
		chosen string
		at     time.Time
		want   bool
	}{
		{"방금", "A", now.Add(-time.Minute), true},
		{"창 끝 바로 앞", "A", now.Add(-AskChosenWindow + time.Second), true},
		{"창 끝", "A", now.Add(-AskChosenWindow), false},
		{"시계 어긋남(지금 뒤)", "A", now.Add(time.Minute), true},
		{"고름 없음", "", now, false},
		{"때 없음", "A", time.Time{}, false},
	} {
		if got := ChosenRecent(tc.chosen, tc.at, now); got != tc.want {
			t.Errorf("%s: %v, want %v", tc.name, got, tc.want)
		}
	}
}

// 지문은 결정적이고 글자 · 순서 · 개수 · 경계에 따라 갈린다.
func TestOptsHashIsDeterministicAndSeparating(t *testing.T) {
	base := OptsHash([]string{"가", "나 (추천)"})
	if base != OptsHash([]string{"가", "나 (추천)"}) || len(base) != 16 {
		t.Fatalf("같은 보기의 지문이 다르거나 길이가 16 이 아니다: %q", base)
	}
	seen := map[string]string{base: "기준"}
	for name, opts := range map[string][]string{
		"순서":   {"나 (추천)", "가"},
		"글자":   {"가", "나"},
		"개수":   {"가", "나 (추천)", "다"},
		"경계":   {"가나 (추천)"},
		"빈 목록": {},
		"빈 보기": {""},
	} {
		h := OptsHash(opts)
		if other, dup := seen[h]; dup {
			t.Errorf("%s 의 지문이 %s 와 같다(%q)", name, other, h)
		}
		seen[h] = name
	}
}

// 옛 대화 역조회의 증명: 기기 토큰이고 그 기계의 대화일 때만 선다(겹마다 하나씩).
func TestPastAsksProof(t *testing.T) {
	for _, tc := range []struct {
		name    string
		machine string
		mine    bool
		cc      string
		want    AsksRefusal
	}{
		{"선다", "m", true, "cc", ""},
		{"기기 토큰 아님", "", true, "cc", AsksNoDevice},
		{"그 기계의 대화 아님", "m", false, "cc", AsksUnproven},
		{"빈 cc", "m", true, "", AsksUnproven},
	} {
		if got := PastAsksProof(tc.machine, tc.mine, tc.cc); got != tc.want {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
}
