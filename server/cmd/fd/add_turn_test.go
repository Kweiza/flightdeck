package main

import (
	"testing"

	"github.com/kweiza/flightdeck/internal/service"
)

// TestDecodeAddResponseCarriesTheTurn 은 등록 응답의 turn 칸이 결과까지 오는지(그래야 `fd add` · MCP add 가 한 줄을 낸다), 옛 서버의
// 칸 없는 응답은 빈 값인지 잰다.
func TestDecodeAddResponseCarriesTheTurn(t *testing.T) {
	r, err := decodeAddResponse([]byte(`{"item":{"id":"dec","project":"p"},"notification":null,"turn":"entered"}`))
	if err != nil {
		t.Fatal(err)
	}
	if r.Turn != service.TurnEntered {
		t.Fatalf("turn = %q, want entered", r.Turn)
	}
	old, err := decodeAddResponse([]byte(`{"item":{"id":"dec","project":"p"},"notification":null}`))
	if err != nil {
		t.Fatal(err)
	}
	if old.Turn != "" {
		t.Fatalf("옛 응답의 turn = %q", old.Turn)
	}
}
