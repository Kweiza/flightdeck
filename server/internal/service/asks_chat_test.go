package service

import (
	"testing"

	"github.com/kweiza/flightdeck/internal/board"
)

// TestChatAsksOf 는 notices asks 칸을 채팅 답 스냅숏으로 옮길 때 목록 · 잘림 · 모름 · 캐시가 그대로 가는가다.
func TestChatAsksOf(t *testing.T) {
	if got := ChatAsksOf(nil); !got.Cached {
		t.Error("칸 없음이 캐시가 아니다")
	}
	card := AskCard{Project: "p", Item: "q1", AskedTurn: 3, AskedMark: 4, OptsHash: "h", Options: []string{"A (추천)", "B"}, Recommend: "A (추천)"}
	chosen := card
	chosen.View = board.View{Chosen: "B"}
	a := &NoticeAsks{ForCC: AsksForCCOK, Open: []AskCard{card}, QueueTakeable: []AskCard{card},
		RecentChosen:  []AskChosen{{AskCard: chosen, Via: "chat", ViaCC: "cc"}},
		OpenTruncated: true, QueueTruncated: true, RecentTruncated: true}
	got := ChatAsksOf(a)
	if len(got.Open) != 1 || len(got.Queue) != 1 || len(got.Recent) != 1 || !got.OpenTruncated || !got.QueueTruncated ||
		!got.RecentTruncated || got.Unknown || got.Cached {
		t.Fatalf("목록 · 표지가 다르다: %+v", got)
	}
	c := got.Open[0]
	if c.Item != "q1" || c.AskedTurn != 3 || c.AskedMark != 4 || c.OptsHash != "h" || !c.Options[0].Recommended || c.Options[0].Name != "A" {
		t.Errorf("카드가 다르다: %+v", c)
	}
	if r := got.Recent[0]; r.Chosen != "B" || r.Via != "chat" || r.ViaCC != "cc" {
		t.Errorf("최근 고름이 다르다: %+v", r)
	}
	for _, f := range []string{AsksForCCRefused, AsksForCCUnknown} {
		if !ChatAsksOf(&NoticeAsks{ForCC: f}).Unknown {
			t.Errorf("for_cc %s 가 모름이 아니다", f)
		}
	}
	if !ChatAsksOf(&NoticeAsks{ForCC: AsksForCCOK, Unknown: true}).Unknown {
		t.Error("asks_unknown 이 옮겨지지 않았다")
	}
}
