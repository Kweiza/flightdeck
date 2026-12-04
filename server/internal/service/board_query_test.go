package service

import (
	"testing"

	"github.com/kweiza/flightdeck/internal/board"
	"github.com/kweiza/flightdeck/internal/model"
)

// TestCardFactsWorkerKnown 은 작업 중 사용자 거르기 사실이 셋으로 갈리는가다: 작업 세션 참조가 없으면 「없음」(알려진 빈 값 - @none 이 든다),
// 참조한 세션 행과 그 계정을 읽었으면 그 계정, 그 밖(세션 행이 원장에 없다 · 계정 없는 세션)은 「모름」(어느 worker 값에도 안 든다 - 화면의
// 「미확인」과 같은 카드). 모름을 없음으로 접으면 worker=@none 이 작업 중인 카드를 「작업자 없음」으로 낸다.
func TestCardFactsWorkerKnown(t *testing.T) {
	kc := KanbanCard{Card: board.Card{ID: "c1", Column: board.ColumnRunning}}
	for _, c := range []struct {
		name   string
		worker *board.WorkerFacts
		known  bool
		want   string
	}{
		{"작업 세션 참조가 없다", nil, true, ""},
		{"세션 행 · 계정을 읽었다", &board.WorkerFacts{Found: true, AccountID: "a1"}, true, "a1"},
		{"참조한 세션 행이 원장에 없다", &board.WorkerFacts{Found: false, AccountID: "a1"}, false, ""},
		{"계정 없는 세션", &board.WorkerFacts{Found: true, MachineName: "m"}, false, ""},
	} {
		cf := cardFacts(kc, model.Item{ID: "c1"}, nil, board.PeopleFacts{Worker: c.worker})
		if cf.WorkerKnown != c.known || cf.Worker != c.want {
			t.Errorf("%s: 작업자 %q · 앎 %v, 기대 %q · %v", c.name, cf.Worker, cf.WorkerKnown, c.want, c.known)
		}
		none := board.Filter{Worker: []string{board.FilterNone}}
		if got := none.Match(cf, ""); got != (c.worker == nil) {
			t.Errorf("%s: worker=@none 이 %v - 작업 세션 참조가 없는 카드만 들어야 한다", c.name, got)
		}
	}
}
