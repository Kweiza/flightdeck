package board

import (
	"slices"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/judge"
)

// TestAskCard 는 보드에서 맡기는 새 카드의 칸이다: id 는 UTC 시각 · nonce, 본문이 비면 제목, 꼬리표는 human-ask 하나.
func TestAskCard(t *testing.T) {
	at := time.Date(2026, 3, 4, 23, 5, 6, 0, time.FixedZone("x", 9*3600)) // 지역 시각이 아니라 UTC 로 적는다
	id, title, body, labels := AskCard("  할 일  ", "  ", at, "ab12cd")
	if id != "ask-20260304-140506-ab12cd" || title != "할 일" || body != "할 일" || !slices.Equal(labels, []string{judge.StatusHumanAsk}) {
		t.Fatalf("AskCard = %q %q %q %v", id, title, body, labels)
	}
	if _, _, body, _ := AskCard("제목", " 본문 ", at, "n"); body != "본문" {
		t.Fatalf("본문 = %q - 준 본문을 다듬어 써야 한다", body)
	}
}
