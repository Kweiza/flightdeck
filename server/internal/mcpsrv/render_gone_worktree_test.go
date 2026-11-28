package mcpsrv

import (
	"strings"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/service"
)

// 워크트리가 서버에서 안 보이는 카드를 보드가 **말한다** - 그리고 서버가 닫지 않는다는 것과 할 일(fd close)을 함께 말한다.
// 간단 화면과 detail 둘 다 본다 - foot 은 두 갈래가 따로 조립된다.
func TestBoardSaysWhichCardsTheServerCannotSeeAndDoesNotClose(t *testing.T) {
	now := time.Date(2026, 9, 17, 3, 0, 0, 0, time.UTC)
	v := service.BoardView{
		At:     now,
		Window: 2 * time.Hour,
		Sessions: []service.SessionCard{
			{View: model.SessionView{Session: model.Session{ID: "01MAINCARD000"}}},
			{View: model.SessionView{Session: model.Session{ID: "01GHOSTCARD00", Worktree: "/r/.flightdeck/worktrees/fd-x"}},
				WorktreeGoneOnServer: "git worktree list 에 없고 서버 디스크에도 없다"},
		},
	}
	for _, detail := range []bool{false, true} {
		got := RenderBoard(v, BoardRenderOptions{Now: now, Detail: detail})
		if !strings.Contains(got, "서버에서 안 보이는 카드 1장") || !strings.Contains(got, ShortID("01GHOSTCARD00")) {
			t.Fatalf("detail=%v: 서버에서 안 보이는 카드를 안 말한다:\n%s", detail, got)
		}
		if strings.Contains(got, ShortID("01MAINCARD000")+")") || !strings.Contains(got, "서버는 닫지 않는다") || !strings.Contains(got, "fd close") {
			t.Fatalf("detail=%v: 서버가 닫지 않는다는 것과 할 일을 함께 말하지 않는다:\n%s", detail, got)
		}
		if strings.Contains(got, "죽") {
			t.Fatalf("detail=%v: 생존 판정 낱말이 들어갔다 - 설계 §4 위반:\n%s", detail, got)
		}
	}

	// 표시된 카드가 없으면 줄 자체가 없다(상시 점등은 판별력 0 - 설계 §4).
	v.Sessions[1].WorktreeGoneOnServer = ""
	if got := RenderBoard(v, BoardRenderOptions{Now: now}); strings.Contains(got, "서버에서 안 보이는 카드") {
		t.Fatalf("표시된 카드가 없는데 줄이 떴다:\n%s", got)
	}
}
