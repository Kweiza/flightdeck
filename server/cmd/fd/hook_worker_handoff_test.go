package main

import (
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/kweiza/flightdeck/internal/service"
)

// 넘기기 뒤의 다시 태우기(Fable): 넘겨받은 물은 세션의 거절(handed_off) 묶음은 보내지 않고 인계한다 - 「아직 준비 안 됨」 재전송보다 먼저다.
// 세대(mark)가 실린 asker_only 묶음은 넘기기 표지가 있는 서버에 expect_turn · expect_mark 를 함께 싣고, 서버가 receiver_changed 면 인계한다.
// 세대 없는 asker_only 묶음(넘기기 앞 서버가 남긴 것)은 넘기기 표지가 있는 서버에서 인계하고(그 사이 넘겨졌는지 증명하지 못한다), 표지 없는
// 서버에는 차례 조건만으로 보낸다. 세대가 실린 묶음은 표지 없는 서버(내려간 판)에 보내지 않고 인계한다(조건을 낮추지 않는다).
func TestWorkerReplayCarriesTheMarkAndHandsOverAHandedCard(t *testing.T) {
	h := newHarness(t)
	spy := &replaySpy{}
	h.down()
	h.wrap = spy.wrap
	h.up()
	repo := fdRepo(t, true)
	spy.marker.Store(true)
	spy.handoff.Store(true)
	removeBundle := func(replay string) {
		t.Helper()
		for _, f := range []string{replay, strings.TrimSuffix(replay, ".replay.json") + ".bind.json", strings.TrimSuffix(replay, ".replay.json") + ".report.txt"} {
			if err := os.Remove(f); err != nil {
				t.Fatal(err)
			}
		}
	}

	h.addItem("wg-h1")
	tu := h.launch(repo, "fd:wg-h1 하라")
	spy.refuseWith("wg-h1/finish", service.CodeHandedOff, 5, 9)
	h.run(closePayload(t, repo, "agent-h1h1h1h1", tu, "FD_FINISH wg-h1\n본문\nFD_END\n"), "hook", "worker-close")
	replay := replayPath(t, h)
	report := strings.TrimSuffix(replay, ".replay.json") + ".report.txt"
	if _, b := readReplay(t, replay); b.Code != service.CodeHandedOff || b.Turn != 5 || b.Mark != 9 || !b.Definite {
		t.Fatalf("넘겨받은 거절의 묶음 code=%q turn=%d mark=%d", b.Code, b.Turn, b.Mark)
	}
	spy.mu.Lock()
	spy.refuse = nil // 서버는 지금 그 요청을 받을 수 있다(받는 대화가 조용해졌다) - 그래도 보내지 않는다
	spy.mu.Unlock()
	spy.take()
	code, o := h.run("", "hook", "worker-replay", replay)
	if code != 1 || spy.posts() != 0 || !strings.Contains(o, "소유자가 넘긴 카드다 - 자동으로 다시 보내지 않는다. 인계: 보고는 "+report) {
		t.Fatalf("handed_off 묶음 rc=%d 쓰기 POST %d:\n%s", code, spy.posts(), o)
	}
	removeBundle(replay)

	h.addItem("wg-h2")
	tu = h.launch(repo, "fd:wg-h2 하라")
	spy.refuseWith("wg-h2/finish", service.CodeAskerOnly, 6, 11)
	h.run(closePayload(t, repo, "agent-h2h2h2h2", tu, "FD_FINISH wg-h2\n본문\nFD_END\n"), "hook", "worker-close")
	replay = replayPath(t, h)
	report = strings.TrimSuffix(replay, ".replay.json") + ".report.txt"
	if _, b := readReplay(t, replay); b.Code != service.CodeAskerOnly || b.Turn != 6 || b.Mark != 11 {
		t.Fatalf("세대가 실린 asker_only 묶음 code=%q turn=%d mark=%d", b.Code, b.Turn, b.Mark)
	}
	spy.mu.Lock()
	spy.refuse = nil
	spy.mu.Unlock()
	spy.take()
	h.run("", "hook", "worker-replay", replay)
	if turns, marks := spy.takeBoth(); !slices.Equal(turns, []int64{6}) || !slices.Equal(marks, []int64{11}) {
		t.Fatalf("넘기기 표지 있는 서버의 finish 조건 차례 %v 세대 %v(want [6] · [11])", turns, marks)
	}
	spy.receiverChanged.Store(true)
	code, o = h.run("", "hook", "worker-replay", replay)
	if turns, _ := spy.takeBoth(); code != 1 || len(turns) != 1 || !strings.Contains(o, "받을 대화가 바뀌었다(소유자 넘김 · 이동) - 인계: 보고는 "+report) {
		t.Fatalf("receiver_changed rc=%d finish %v:\n%s", code, turns, o)
	}
	spy.receiverChanged.Store(false)

	rewriteBind(t, replay, func(b *workerBind) { b.Mark = 0 })
	code, o = h.run("", "hook", "worker-replay", replay)
	if posts := spy.posts(); code != 1 || posts != 0 || !strings.Contains(o, "넘기기 앞에 남긴 묶음이라") || !strings.Contains(o, report) {
		t.Fatalf("세대 없는 묶음을 넘기기 표지 있는 서버에 보냈다 rc=%d 쓰기 POST %d:\n%s", code, posts, o)
	}
	spy.take()
	spy.handoff.Store(false)
	h.run("", "hook", "worker-replay", replay)
	if turns, marks := spy.takeBoth(); !slices.Equal(turns, []int64{6}) || !slices.Equal(marks, []int64{0}) {
		t.Fatalf("넘기기 표지 없는 서버의 finish 조건 차례 %v 세대 %v(want [6] · [0])", turns, marks)
	}

	// 세대가 실린 묶음(넘기기 표지가 있던 서버가 남긴 것)을 표지 없는 서버(같은 주소가 넘기기 앞 판으로 내려갔다)에 다시 태우면 조건을 낮춰
	// 차례 조건만으로 보내지 않는다 - 쓰기 0, 인계.
	rewriteBind(t, replay, func(b *workerBind) { b.Mark = 11 })
	spy.take()
	code, o = h.run("", "hook", "worker-replay", replay)
	if posts := spy.posts(); code != 1 || posts != 0 || !strings.Contains(o, "조건을 낮춰 보내지 않는다. 인계: 보고는 "+report) {
		t.Fatalf("세대가 실린 묶음을 넘기기 표지 없는 서버에 보냈다 rc=%d 쓰기 POST %d:\n%s", code, posts, o)
	}
}

// fd finish --expect-mark 는 넘기기 표지(asker_handoff)가 있는 서버에만 보낸다 - 표지가 없으면 rc 1(쓰기 0), 음수는 인자 거절 rc 2, 있으면
// 실어 보내고 서버가 그 조건으로 판정한다(물은 차례 없는 카드에 세대 3 - receiver_changed).
func TestFinishExpectMarkNeedsTheHandoffMarker(t *testing.T) {
	h := newHarness(t)
	spy := &replaySpy{}
	h.down()
	h.wrap = spy.wrap
	h.up()
	h.addItem("wg-em")
	spy.take()
	if code, o := h.run("", "finish", "wg-em", "--body", "끝", "--expect-mark", "-1"); code != 2 || spy.posts() != 0 {
		t.Fatalf("음수 세대 rc=%d 쓰기 %d:\n%s", code, spy.posts(), o)
	}
	spy.marker.Store(true)
	code, o := h.run("", "finish", "wg-em", "--body", "끝", "--expect-mark", "3")
	if code != 1 || !strings.Contains(o, "마무리하지 않았다(쓰기 0)") || !strings.Contains(o, "넘기기 표지 없음") || spy.posts() != 0 {
		t.Fatalf("넘기기 표지 없는 서버 rc=%d 쓰기 %d:\n%s", code, spy.posts(), o)
	}
	spy.handoff.Store(true)
	if code, o := h.run("", "finish", "wg-em", "--body", "끝", "--expect-mark", "3"); code != 1 || !strings.Contains(o, "받을") {
		t.Fatalf("넘기기 표지 있는 서버 rc=%d:\n%s", code, o)
	}
	if _, marks := spy.takeBoth(); !slices.Equal(marks, []int64{3}) {
		t.Fatalf("넘기기 표지 있는 서버의 finish expect_mark %v(want [3])", marks)
	}
}
