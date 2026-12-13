package board

import (
	"testing"
	"time"
)

// TestConversationOfAskMarkClearsOnLaterHead 는 질문 표지가 마지막 표지이고 지움이 아니며 그 뒤 소유자 지시가 없을 때만 서는지 잠근다.
func TestConversationOfAskMarkClearsOnLaterHead(t *testing.T) {
	at := time.Unix(100, 0)
	ask := ConvEvent{ID: 5, Kind: ConvKindAskMark, At: at, Shape: AskShapeYesNo, Head: "할까?"}
	if c := ConversationOf(nil, false); c != nil {
		t.Fatalf("표지가 없으면 nil: %+v", c)
	}
	if c := ConversationOf([]ConvEvent{ask, {ID: 3, Kind: ConvKindHead, Head: "앞 지시"}}, false); c == nil || c.AskMark == nil || c.AskMark.Head != "할까?" {
		t.Fatalf("앞 지시는 질문을 안 지운다: %+v", c)
	}
	if c := ConversationOf([]ConvEvent{ask, {ID: 7, Kind: ConvKindHead, Head: "뒤 지시"}}, false); c == nil || c.AskMark != nil || len(c.Heads) != 1 {
		t.Fatalf("뒤 지시가 질문을 지운다: %+v", c)
	}
	if c := ConversationOf([]ConvEvent{ask, {ID: 6, Kind: ConvKindAskMark, Shape: AskCleared}}, false); c != nil {
		t.Fatalf("지움이 마지막이면 그릴 것이 없다: %+v", c)
	}
	if c := ConversationOf([]ConvEvent{{ID: 6, Kind: ConvKindAskMark, Shape: AskCleared}, ask}, false); c != nil {
		t.Fatalf("사건 번호로 마지막을 가린다(읽은 차례가 아니다): %+v", c)
	}
}

// TestConversationOfCountsUnlinkedOncePerSeq 는 미확인을 번호마다 한 번 세고, 상한까지 읽었으면 More, 지시 상한 · 빈 지시를 잠근다.
func TestConversationOfCountsUnlinkedOncePerSeq(t *testing.T) {
	evs := []ConvEvent{
		{ID: 9, Kind: ConvKindUnlinked, Seq: 2, Head: "마지막"},
		{ID: 8, Kind: ConvKindUnlinked, Seq: 2},
		{ID: 7, Kind: ConvKindUnlinked, Seq: 1},
		{ID: 6, Kind: ConvKindHuman, Verdict: "yes", Via: "env"},
		{ID: 5, Kind: ConvKindHuman, Verdict: "no", Via: "print"},
	}
	for i := 0; i < ConvHeadsMax+2; i++ {
		evs = append(evs, ConvEvent{ID: int64(20 - i), Kind: ConvKindHead, Head: "지시"})
	}
	evs = append(evs, ConvEvent{ID: 1, Kind: ConvKindHead, Head: ""})
	c := ConversationOf(evs, true)
	if c.Unlinked == nil || c.Unlinked.Count != 2 || !c.Unlinked.More || c.Unlinked.Head != "마지막" {
		t.Fatalf("미확인: %+v", c.Unlinked)
	}
	if c.Human == nil || c.Human.Verdict != "yes" {
		t.Fatalf("사람 손은 첫(늦은) 것: %+v", c.Human)
	}
	if len(c.Heads) != ConvHeadsMax {
		t.Fatalf("지시 상한: %d", len(c.Heads))
	}
}
