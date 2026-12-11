package board

import (
	"strings"
	"testing"
	"time"
)

// 넘김 노트 판정(Go 판만 - Python 보드는 넘김 노트를 모른다): 제목 · 본문 머리가 둘 다 맞아야 넘김이다. 본문만 흉내 낸 댓글이나 제목만 맞는
// 손 노트는 넘김이 아니다. 넘김은 차례를 끝내는 동작(TurnAct)이 아니다.
func TestHumanNoteActHandoff(t *testing.T) {
	t0 := time.Date(2026, 12, 11, 9, 0, 0, 0, time.UTC)
	label := "mac/cc-12345"
	for _, c := range []struct {
		name, title, body, want string
	}{
		{"정상", NoteTitle(HandoffPrefix + label), HandoffPrefix + label + "\n앞 물은 대화: 없음", ActHandoff},
		{"본문만 흉내 낸 댓글", NoteTitle(CommentTitle), HandoffPrefix + label, ActNote},
		{"제목만 맞음", NoteTitle(HandoffPrefix + label), "아무 글", ""},
	} {
		j := note("j", c.title, c.body, t0)
		if got := HumanNoteAct(j); got != c.want {
			t.Errorf("%s: HumanNoteAct = %q, want %q", c.name, got, c.want)
		}
		if got := TurnAct(j); got != "" {
			t.Errorf("%s: TurnAct = %q - 넘김은 차례를 끝내지 않는다", c.name, got)
		}
	}
}

// 대화 표지: 「기기 이름/cc 앞 8자」, 이름이 없으면 기계 id 앞 8자. 제어 문자는 걷고(노트 본문 줄을 끊지 못하게) 이름은 40룬에서 자른다.
func TestConversationLabel(t *testing.T) {
	long := strings.Repeat("가", 41)
	for _, c := range []struct {
		name, machineName, machine, cc, want string
	}{
		{"이름", "작업 맥", "m-0123456789", "cc-0123456789", "작업 맥/cc-01234"},
		{"이름 없음 → 기계 id 앞 8자", "", "m-0123456789", "abcdefghij", "m-012345/abcdefgh"},
		{"공백 이름 → 기계 id", "   ", "m1", "c1", "m1/c1"},
		{"제어 문자 걷기", "맥\n줄\x7f\u0085끝", "m", "c\r\nc", "맥줄끝/cc"},
		{"40룬에서 자름", long, "m", "c", strings.Repeat("가", 40) + "…/c"},
		{"40룬은 그대로", long[:len(long)-len("가")], "m", "c", strings.Repeat("가", 40) + "/c"},
	} {
		if got := ConversationLabel(c.machineName, c.machine, c.cc); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
}
