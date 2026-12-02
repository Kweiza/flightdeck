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
//
// ★ 파이썬 둘로 돈다(boardPythons): PATH 의 python3 와 보드가 실제로 도는 판. 새 판으로만 재면 옛 판에 없는 동작
// (3.9 의 fromisoformat 은 소수 3 · 6 자리만 읽는다)에 기대는 코드가 초록으로 지나간다.
func TestBoardPythonSuite(t *testing.T) {
	pys := boardPythons(t)
	if len(pys) == 0 {
		t.Skip("python3 가 없다, 보드 시험을 못 돌린다(보드는 python3 로만 돈다)")
	}
	root := pluginRoot(t)
	for _, py := range pys {
		t.Run(py, func(t *testing.T) {
			t.Parallel() // 시험은 임시 폴더 · 빈 포트(0)만 써서 두 판이 함께 돌아도 안 부딪힌다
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
		})
	}
}

// defaultBoardPython 은 보드가 도는 파이썬의 기본값이다 - board/install.sh 의 BOARD_PYTHON 기본과 같다(시험이 맞댄다).
const defaultBoardPython = "/usr/bin/python3"

// boardPythons 는 보드 시험을 돌릴 파이썬이다: PATH 의 python3, 그리고 보드가 실제로 도는 판(BOARD_PYTHON, 생략이면
// /usr/bin/python3 가 있을 때). 실경로가 같으면 한 번만 돈다. BOARD_PYTHON 을 **명시했는데** 없으면 실패다 - 생략과 가른다
// (잘못 적은 경로가 그 판의 시험을 조용히 건너뛰게 하지 않는다).
func boardPythons(t *testing.T) []string {
	t.Helper()
	var out []string
	seen := map[string]bool{}
	add := func(p string) {
		real, err := filepath.EvalSymlinks(p)
		if err != nil {
			real = p
		}
		if !seen[real] {
			seen[real] = true
			out = append(out, p)
		}
	}
	if p, err := exec.LookPath("python3"); err == nil {
		add(p)
	}
	if p := os.Getenv("BOARD_PYTHON"); p != "" {
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("BOARD_PYTHON=%s 를 못 찾았다(%v) - 보드가 도는 판으로 시험을 못 돌린다", p, err)
		}
		add(p)
	} else if _, err := os.Stat(defaultBoardPython); err == nil {
		add(defaultBoardPython)
	}
	return out
}

// TestBoardPythonsIncludeTheBoardRuntime 은 보드 시험이 보드가 실제로 도는 판을 꼭 돈다는 것을 잰다. 그 판이 목록에서 빠지면
// TestBoardPythonSuite 는 PATH 의 새 판만으로 초록이 된다.
func TestBoardPythonsIncludeTheBoardRuntime(t *testing.T) {
	want := os.Getenv("BOARD_PYTHON")
	if want == "" {
		want = defaultBoardPython
	}
	wantReal, err := filepath.EvalSymlinks(want)
	if err != nil {
		t.Skipf("보드가 도는 파이썬 %s 이 이 기계에 없다: %v", want, err)
	}
	for _, p := range boardPythons(t) {
		if real, err := filepath.EvalSymlinks(p); err == nil && real == wantReal {
			return
		}
	}
	t.Fatalf("보드 시험 목록 %v 에 보드가 도는 파이썬 %s 이 없다", boardPythons(t), want)
}

// TestBoardPythonDefaultMatchesInstall 은 시험이 고르는 보드 파이썬 기본값이 install.sh 가 보드를 띄우는 기본값과 같은지 본다.
// 둘이 갈리면 시험은 보드가 실제로 안 쓰는 판을 잰다.
func TestBoardPythonDefaultMatchesInstall(t *testing.T) {
	src, err := os.ReadFile(filepath.Join(pluginRoot(t), "board", "install.sh"))
	if err != nil {
		t.Fatal(err)
	}
	if want := `py="${BOARD_PYTHON:-` + defaultBoardPython + `}"`; !strings.Contains(string(src), want) {
		t.Fatalf("board/install.sh 에 %s 가 없다 - 보드를 띄우는 파이썬 기본값이 시험의 기본값과 다르다", want)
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
