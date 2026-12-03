package mcpsrv

import (
	"os/exec"
	"slices"
	"strings"
	"testing"

	"github.com/kweiza/flightdeck/internal/model"
)

// shellArgv 는 명령 글 cmd(`fd …` - 백틱은 벗긴다)를 실제 셸이 나눈 인자 목록이다(fd 는 빼고). 셸이 다른 명령 · 다른 인자로 읽으면
// 여기서 드러난다.
func shellArgv(t *testing.T, cmd string) []string {
	t.Helper()
	cmd = strings.Trim(cmd, "`")
	rest, ok := strings.CutPrefix(cmd, "fd ")
	if !ok {
		t.Fatalf("fd 명령이 아니다: %q", cmd)
	}
	out, err := exec.Command("sh", "-c", "printf '%s\\0' "+rest).Output()
	if err != nil {
		t.Fatalf("셸이 %q 를 못 읽었다: %v", cmd, err)
	}
	return strings.Split(strings.TrimSuffix(string(out), "\x00"), "\x00")
}

// 사람에게 내는 복구 명령(finish 가 건너뛴 후속의 fd parent · 카드를 다시 읽는 fd show)은 끼운 값을 모두 shellq.Quote 로 감싼다 -
// 공백 · 따옴표 · `;` 가 든 프로젝트 이름도 셸에서 그 글 그대로 한 인자다. 제어 문자(개행)가 든 값이면 명령 줄을 아예 내지 않는다.
func TestRecoveryCommandsQuoteEveryValue(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("셸이 없다")
	}
	for _, p := range []string{"my proj", "it's", "x; touch pwned", `say "hi"`, "$(id)"} {
		child, parent := model.ItemRef{Project: p, Item: "kid"}, model.ItemRef{Project: "home", Item: "root"}
		got := shellArgv(t, parentFixCommand("home", child, parent))
		want := []string{"parent", "kid", "root", "--parent-project", "home", "--project", p}
		if !slices.Equal(got, want) {
			t.Errorf("fd parent %q: 셸 인자 %q, want %q", p, got, want)
		}
		if got, want := shellArgv(t, ShowItemCommand("home", p, "kid")), []string{"show", "kid", "--project", p}; !slices.Equal(got, want) {
			t.Errorf("fd show %q: 셸 인자 %q, want %q", p, got, want)
		}
	}
	for _, p := range []string{"bad\nproj", "esc\x1b[2J", "tab\there"} {
		lines := []string{
			parentFixCommand("home", model.ItemRef{Project: p, Item: "kid"}, model.ItemRef{Project: "home", Item: "root"}),
			parentFixCommand("home", model.ItemRef{Project: "home", Item: "kid"}, model.ItemRef{Project: p, Item: "root"}),
			ShowItemCommand("home", p, "kid"),
		}
		for _, l := range lines {
			if strings.Contains(l, p) || strings.ContainsAny(l, "\n\t\x1b") || strings.Contains(l, "'kid'") {
				t.Errorf("제어 문자가 든 %q 로 명령 줄을 냈다: %q", p, l)
			}
		}
	}
}
