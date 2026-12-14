package mcpsrv

import (
	"strings"
	"testing"
	"unicode"

	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/service"
)

// pick(take: true)는 다른 갈래보다 먼저 걸러진다: 항목 없는 take 는 추천으로, leave 와 함께 온 take 는 반납으로, steal_reason · item_ids 와
// 함께 온 take 는 회수 거절 · 묶음으로 내려가지 않고 백엔드 호출 0 으로 거절된다(문구 judge.TakeOneItem 하나). 항목 하나를 지목한 take 만
// 넘겨받기(Take)를 그 호출의 (카드, cc) 로 부른다 - 선점(Pick)은 부르지 않는다.
func TestPickTakeIsFilteredBeforeEveryOtherBranch(t *testing.T) {
	s, rb, svc, repo := newFollowServer(t, nil)
	addItems(t, svc, s, repo, "t1", "t2")
	if body, isErr := callTool(t, s, "pick", map[string]any{"item_id": "t1"}); isErr {
		t.Fatalf("pick: %s", body)
	}
	card := cardOfCC(t, svc, s, "cc-env")
	rb.take()
	for _, args := range []map[string]any{
		{"take": true},
		{"take": true, "leave": "놓는다"},
		{"take": true, "leave": "놓는다", "item_id": "t1"},
		{"take": true, "steal_reason": "가져온다", "item_id": "t2"},
		{"take": true, "item_ids": []string{"t2"}},
		{"take": true, "item_id": "t2", "item_ids": []string{"t2"}},
		{"take": true, "item_id": "t2", "workspace": true},
	} {
		body, isErr := callTool(t, s, "pick", args)
		if !isErr || !strings.Contains(body, judge.TakeOneItem) {
			t.Errorf("%v: take 거절이 아니다(isErr %v):\n%s", args, isErr, body)
		}
		if _, _, writes := rb.take(); len(writes) != 0 {
			t.Errorf("%v: 거절된 take 가 백엔드를 불렀다: %v", args, writes)
		}
	}
	_, _ = callTool(t, s, "pick", map[string]any{"take": true, "item_id": "t2"})
	if _, _, writes := rb.take(); len(writes) != 1 || writes[0] != "take "+card+" cc-env" {
		t.Fatalf("항목 하나의 take 가 넘겨받기 한 번이 아니다: %v", writes)
	}
	// 회수 사유 거절은 넘겨받기 길을 말한다.
	if body, _ := callTool(t, s, "pick", map[string]any{"steal_reason": "가져온다", "item_id": "t2"}); !strings.Contains(body, "take: true") {
		t.Fatalf("steal_reason 거절에 넘겨받기 한 줄이 없다:\n%s", body)
	}
}

// 넘겨받은 카드 줄은 기기가 신고한 글(워크트리 이름)의 제어 문자를 걷어 한 줄로 낸다 - 터미널 제어열(ESC · CR)이 그대로 나가지 않는다.
func TestRenderTakenFromDropsControlCharacters(t *testing.T) {
	out := renderTakenFrom(service.TakenFrom{Card: "c\r1", Worktree: "wt\x1b[31m\rred\x7f", HolderCCTail: "ab\tcd", Lanes: []string{"l\n1"}})
	for _, r := range out[:len(out)-1] {
		if r != '\n' && unicode.IsControl(r) {
			t.Fatalf("제어 문자 %U 가 남았다: %q", r, out)
		}
	}
	if !strings.Contains(out, "워크트리 wt [31m red") {
		t.Fatalf("워크트리 이름을 걷어 낸 꼴: %q", out)
	}
}
