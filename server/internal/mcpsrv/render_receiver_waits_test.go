package mcpsrv

import (
	"strings"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/board"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/service"
)

// 답 대기열 줄(fd board): 받을 세션 없는 카드에 열린 답이 묶였으면 장 수 · 가장 오래 · 처방 한 줄, 상한에 잘린 0 장은 「앞 N장에 없음」(침묵이
// 아니다), 0 장 · 칸 없음(옛 서버 · 안 물음)은 침묵,
// 못 읽었으면(파생 실패 receiver) 「못 읽음」이다 - 칸 없음을 「대기열 없음」으로 접지 않는다. 간단 · 자세히 둘 다 같은 줄이다.
func TestReceiverWaitsLine(t *testing.T) {
	at := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	oldest := at.Add(-90 * time.Minute)
	base := service.BoardView{At: at, Project: model.Project{ID: "p"}}
	for _, c := range []struct {
		name string
		mod  func(*service.BoardView)
		want string
	}{
		{"대기열 두 장", func(v *service.BoardView) {
			v.ReceiverWaits = &service.ReceiverWaits{Cards: 2, Count: 3, Oldest: &oldest}
		}, "답 대기열 2장(받을 세션 없음) · 가장 오래 1시간 30분 - fd-pickup 으로 맡는다"},
		{"상한 넘음", func(v *service.BoardView) {
			v.ReceiverWaits = &service.ReceiverWaits{Cards: 1, Count: 1, Oldest: &oldest, Clipped: true}
		}, "답 대기열 1장(받을 세션 없음) · 가장 오래 1시간 30분 · 앞 500장만 셌다 - fd-pickup 으로 맡는다"},
		{"0 장", func(v *service.BoardView) { v.ReceiverWaits = &service.ReceiverWaits{} }, ""},
		{"상한 앞 0 장 · 뒤는 안 셈(실제 0 장과 다르다)", func(v *service.BoardView) { v.ReceiverWaits = &service.ReceiverWaits{Clipped: true} },
			"답 대기열(받을 세션 없음) 앞 500장에 없음 · 뒤 카드는 안 셌다 - 보드에서 본다"},
		{"칸 없음", func(*service.BoardView) {}, ""},
		{"못 읽음", func(v *service.BoardView) {
			v.Failures = []service.DerivedFailure{{Axis: service.AxisReceiver, Detail: "x"}}
		}, "답 대기열(받을 세션 없음) 못 읽음 - fd board 를 다시 읽거나 보드에서 본다"},
	} {
		v := base
		c.mod(&v)
		if got := receiverWaitsLine(v); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
		for name, foot := range map[string][]string{"간단": boardBriefFoot(v), "자세히": boardDetailFoot(v)} {
			if has := slicesContain(foot, c.want); (c.want != "") != has {
				t.Errorf("%s · %s 꼬리에 줄 %v: %q", c.name, name, has, foot)
			}
		}
	}
}

func slicesContain(lines []string, want string) bool {
	for _, l := range lines {
		if want != "" && l == want {
			return true
		}
	}
	return false
}

// 추천의 대기열 표지: 선두에 queued_answer 가 있으면 「답 옴 · 받을 세션 없음 t」 한 줄, 없으면 그 글이 없다.
func TestRenderPickQueuedAnswer(t *testing.T) {
	now := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	it := model.Item{ID: "q1", Title: "t", State: model.ItemOpen}
	r := service.PickResult{Mode: service.PickRecommended, Reason: "r", Item: &it}
	if out := RenderPick(r, now); strings.Contains(out, "답 옴") {
		t.Fatalf("표지 없는 추천에 대기열 줄: %s", out)
	}
	r.QueuedAnswer = board.Waiting{Count: 2, Since: now.Add(-5 * time.Minute)}
	if out := RenderPick(r, now); !strings.Contains(out, "답 옴 · 받을 세션 없음 5분 - 집으면 이 세션이 그 답을 맡는다") {
		t.Fatalf("대기열 표지 줄이 없다: %s", out)
	}
}
