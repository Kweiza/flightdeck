package main

import (
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/judge"
)

// 보드(board/board.py)는 Go 가 아니라 파이썬 한 파일이라 go test 가 안 본다. 그래서 그 시험
// (board/test_*.py: 선점 꼴 둘 · 파일 창구의 거부 · 사람 차례 쓰기, 그리고 test_card_table.py 가 카드 판정 표
// internal/board/testdata/cards.json 을 Go 판과 같은 기대값으로 맞대는 것)을 여기서 돌려 **같은 관문**에 물린다.
// 보드가 읽는 서버 응답 꼴은 api 패키지의 TestBoardReadsTheseFields 가 따로 잠근다.
//
// ★ 종료코드가 아니라 unittest 의 마지막 「OK」 줄과 돈 시험 수를 단언한다. 발견이 0건이면
// unittest 도 「OK」로 끝나므로 수가 0 이 아닌지를 함께 본다.
func TestBoardPythonSuite(t *testing.T) {
	py, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 가 없다, 보드 시험을 못 돌린다(보드는 python3 로만 돈다)")
	}
	root := pluginRoot(t)
	cmd := exec.Command(py, "-I", "-B", "-m", "unittest", "discover", "-s", filepath.Join(root, "board"), "-p", "test_*.py")
	cmd.Dir = root
	out, err := cmd.CombinedOutput()
	text := string(out)
	if err != nil {
		t.Fatalf("보드 파이썬 시험이 실패했다(%v):\n%s", err, text)
	}
	m := regexp.MustCompile(`(?m)^Ran (\d+) tests? in`).FindStringSubmatch(text)
	if m == nil || m[1] == "0" {
		t.Fatalf("보드 시험이 하나도 안 돌았다:\n%s", text)
	}
	if !strings.Contains(text, "\nOK") {
		t.Fatalf("보드 시험 출력에 OK 줄이 없다:\n%s", text)
	}
}

// TestBoardKnowsEveryPrincipalKind 는 보드가 fd 를 읽는 주체 이름(board.py 의 PRINCIPAL_KINDS)과 인증 단계 이름(AUTH_MODES)이
// 서버의 갈래(auth.Kinds · auth.Mode) 전부와 같은지 본다. 서버에 갈래가 늘었는데 보드가 모르면 보드는 그 주체를 unknown 으로
// 보고, install.sh 의 fd= 가 device 를 확인하지 못한 것으로 읽혀 설치가 멈춘다.
func TestBoardKnowsEveryPrincipalKind(t *testing.T) {
	src, err := os.ReadFile(filepath.Join(pluginRoot(t), "board", "board.py"))
	if err != nil {
		t.Fatal(err)
	}
	tuple := func(name string) []string {
		t.Helper()
		m := regexp.MustCompile(`(?m)^` + name + ` = \(([^)]*)\)`).FindSubmatch(src)
		if m == nil {
			t.Fatalf("board.py 에서 %s 를 못 찾았다", name)
		}
		var out []string
		for _, q := range regexp.MustCompile(`"([a-z]+)"`).FindAllSubmatch(m[1], -1) {
			out = append(out, string(q[1]))
		}
		slices.Sort(out)
		return out
	}
	var kinds []string
	for _, k := range auth.Kinds {
		kinds = append(kinds, string(k))
	}
	slices.Sort(kinds)
	if got := tuple("PRINCIPAL_KINDS"); !slices.Equal(got, kinds) {
		t.Fatalf("board.py PRINCIPAL_KINDS %v 가 auth.Kinds %v 와 다르다", got, kinds)
	}
	modes := []string{string(auth.ModeAccounts), string(auth.ModeTransition)}
	if got := tuple("AUTH_MODES"); !slices.Equal(got, modes) {
		t.Fatalf("board.py AUTH_MODES %v 가 서버 단계 %v 와 다르다", got, modes)
	}
}

// TestBoardKnowsHumanLabels 는 보드(board.py)의 사람 차례 이름 두 줄 - 새 이름(HUMAN_TODO · HUMAN_DONE · HUMAN_ASK · RUNNING)과
// 옛 이름 표(LEGACY_HUMAN) - 이 서버의 정본(judge.HumanStatuses · judge.StatusRunning · judge.LegacyHumanStatus)과 같은지 본다.
// 어긋나면 한쪽이 새 이름으로 쓴 카드를 다른 쪽이 사람 차례로 못 읽는다(보드의 「했어」가 409, 수신함이 돌아온 카드를 놓친다).
func TestBoardKnowsHumanLabels(t *testing.T) {
	src, err := os.ReadFile(filepath.Join(pluginRoot(t), "board", "board.py"))
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`(?m)^HUMAN_TODO, HUMAN_DONE, HUMAN_ASK, RUNNING = ("[^"]*"), ("[^"]*"), ("[^"]*"), ("[^"]*")$`).FindSubmatch(src)
	if m == nil {
		t.Fatal("board.py 에서 HUMAN_TODO, HUMAN_DONE, HUMAN_ASK, RUNNING 줄을 못 찾았다")
	}
	var got []string
	for _, q := range m[1:] {
		got = append(got, strings.Trim(string(q), `"`))
	}
	want := append(slices.Clone(judge.HumanStatuses), judge.StatusRunning)
	if !slices.Equal(got, want) {
		t.Fatalf("board.py 의 새 이름 %v 가 judge %v 와 다르다", got, want)
	}

	lm := regexp.MustCompile(`(?m)^LEGACY_HUMAN = \{([^}]*)\}`).FindSubmatch(src)
	if lm == nil {
		t.Fatal("board.py 에서 LEGACY_HUMAN 을 못 찾았다")
	}
	names := map[string]string{"HUMAN_TODO": got[0], "HUMAN_DONE": got[1], "HUMAN_ASK": got[2]}
	legacy := map[string]string{}
	for _, p := range regexp.MustCompile(`"([^"]+)"\s*:\s*([A-Z_]+)`).FindAllSubmatch(lm[1], -1) {
		n, ok := names[string(p[2])]
		if !ok {
			t.Fatalf("board.py LEGACY_HUMAN 의 %s 는 새 이름 상수가 아니다", p[2])
		}
		legacy[string(p[1])] = n
	}
	if !maps.Equal(legacy, judge.LegacyHumanStatus) {
		t.Fatalf("board.py LEGACY_HUMAN %v 가 judge.LegacyHumanStatus %v 와 다르다", legacy, judge.LegacyHumanStatus)
	}
}
