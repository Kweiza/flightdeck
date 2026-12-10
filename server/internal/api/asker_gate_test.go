package api

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/service"
)

// 물은 차례 관문의 거절은 409 asker_only 이고 「아직 준비 안 됨」이다: 멱등 표에 안 남아 유예 뒤 같은 키의 재시도가 옛 409 · 옛
// current 를 재생하지 않는다. current 는 차례 · 물은 대화(앞 8자) · 살아 있는 끝이다. 다시 태우기가 읽는 표(IsNotReadyCode)도 같다.
func TestAskerOnlyIsANotReadyConflict(t *testing.T) {
	seen := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	err := fmt.Errorf("감쌈: %w", &service.AskerOnlyError{Project: "p", Item: "card", Op: judge.GatePick, Turn: 42,
		Asker:    judge.CardSession{ID: "01SESSIONIDXXXX", Machine: "machine-long-id", CC: "cc-abcdefghij"},
		LastSeen: &seen, AliveUntil: seen.Add(judge.AskerGrace)})
	c := ClassifyError(err)
	if c.Status != http.StatusConflict || c.Code != service.CodeAskerOnly || c.Internal {
		t.Fatalf("분류 = %+v", c)
	}
	if !strings.Contains(c.Message, "카드 card 는 물은 세션의 몫이다") || !strings.Contains(c.Message, "machine-/cc-abcde") ||
		!strings.Contains(c.Message, "2026-12-11T10:15:00Z") {
		t.Fatalf("message = %q", c.Message)
	}
	if !strings.Contains(c.Guidance, "fd pick --leave") || !strings.Contains(c.Guidance, "fd land --leave") {
		t.Fatalf("guidance 에 자원 놓기가 없다: %q", c.Guidance)
	}
	cur, ok := c.Current.(map[string]any)
	if !ok || cur["turn"] != int64(42) || cur["op"] != "pick" || cur["alive_until"] != "2026-12-11T10:15:00.000000Z" ||
		cur["last_seen"] != "2026-12-11T10:00:00.000000Z" {
		t.Fatalf("current = %#v", c.Current)
	}
	if a := cur["asker"].(map[string]string); a["session"] != "01SESSIO" || a["machine"] != "machine-" || a["cc"] != "cc-abcde" {
		t.Fatalf("current.asker = %#v", a)
	}
	if !IsNotReadyCode(service.CodeAskerOnly) || IsNotReadyCode("claim_held") {
		t.Fatal("IsNotReadyCode 가 표와 어긋난다")
	}
	if KeepIdemResponse(replayAsIs, http.StatusConflict, service.CodeAskerOnly) {
		t.Fatal("asker_only 409 를 멱등 표에 남긴다")
	}
}
