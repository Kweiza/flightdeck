package main

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/store"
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
	t.Parallel()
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

// boardActDriver 는 보드의 사람 동작 한 번(board.perform - 소유자 화면이 POST 하는 그 함수)을 부르는 파이썬이다. 인자는 보드 폴더와
// 요청 JSON(path · project · 나머지는 화면이 보낸 본문) 이다. 보드를 가져온 뒤 「ready」 한 줄을 내고 표준 입력의 「go」 한 줄을 기다렸다가
// 동작을 보내고, 결과 {code, body} 를 한 줄로 낸다. go 없이 입력이 닫히면 아무것도 보내지 않고 끝난다.
const boardActDriver = `import json, sys
sys.path.insert(0, sys.argv[1])
import board
req = json.loads(sys.argv[2])
print("ready", flush=True)
if sys.stdin.readline() != "go\n":
    sys.exit(3)
code, body = board.perform(req.pop("path"), req.pop("project"), req, False)
print(json.dumps({"code": code, "body": body}, ensure_ascii=False))
`

// pyAct 는 파이썬 하나가 보드로 보낸 사람 동작과 그 결과다.
type pyAct struct {
	who, choice string
	cmd         *exec.Cmd
	stdin       io.WriteCloser
	stdout      *bufio.Reader
	stderr      strings.Builder // Wait 뒤에만 읽는다(exec 가 따로 채운다)
	code        int
	body        map[string]any
}

// TestBoardHumanActRaceThroughPython 은 실제 서버 조립 위에서 파이썬 보드(board.perform → /healthz → POST /act) 둘이 같은 표지로 다른
// 보기를 고르는 경합을 잰다. 인가된 두 계정(관리자 · 담당자)의 기기 토큰을 쓴다. 테스트가 전역 쓰기 잠금을 쥔 채 두 요청이 잠금에서
// 기다리는 것을 원장(pg_locks)으로 확인한 뒤 놓는다 - 겹침이 보장된다. 순서 고정판은 한 쪽이 기다리는 것을 본 뒤에 다른 쪽을 보내
// 잠금 줄의 순서(먼저 온 쪽이 먼저)로 이긴 쪽을 정한다. 결과는 늘 성공 하나 · 409 already_chosen 하나(current 에 이긴 보기) ·
// 고르기 노트 하나다. 파이썬 둘(boardPythons)로 돈다.
//
// ★ 파이썬은 잠금을 쥐기 **전에** 띄워 보드를 가져오게 하고(ready), 잠금을 쥔 뒤에는 동작만 보내게 한다(go). 잠금을 쥔 창은 위로
// 막혀 있다 - 먼저 줄 선 요청은 lock_timeout(store.LockTimeout)을 넘기면 55P03 으로 죽는다. 그런데 프로세스 기동 · 모듈 가져오기는
// 이 기계의 부하에 달려 있어(부하 걸린 macOS 에서 board 가져오기가 수 초) 그것까지 창 안에 두면 첫 요청이 잠금에 닿기 전에 대기
// 상한이 먼저 끝난다. 창 안에는 이 시험이 재는 길(board.perform → /healthz → POST /act)만 둔다.
func TestBoardHumanActRaceThroughPython(t *testing.T) {
	t.Parallel()
	pys := boardPythons(t)
	if len(pys) == 0 {
		t.Skip("python3 가 없다, 보드 경합 시험을 못 돌린다")
	}
	const shared = "harness-shared-token"
	h := newHarnessAuth(t, shared)
	h.env["FD_TOKEN"] = shared
	at := time.Now().UTC().Format("2006-01-02T15:04:05.000000Z")
	tokens := map[string]string{}
	for _, a := range []struct{ id, role string }{{"owner", "admin"}, {"alice", "member"}} {
		tok, err := auth.NewToken(auth.DeviceToken)
		if err != nil {
			t.Fatal(err)
		}
		tokens[a.id] = tok
		for _, q := range []string{
			`INSERT INTO account(id, login, display_name, role, created_at) VALUES ('` + a.id + `', '` + a.id + `', '` + a.id + `', '` + a.role + `', '` + at + `')`,
			`INSERT INTO machine(id, hostname, first_seen, last_seen, account_id, name, token_hash, token_prefix)
			 VALUES ('m-` + a.id + `', 'm', '` + at + `', '` + at + `', '` + a.id + `', 'm', '` + auth.Hash(tok) + `', '` + auth.Prefix(tok) + `')`,
		} {
			if _, err := h.st.DB().Exec(q); err != nil {
				t.Fatalf("준비 실패: %v", err)
			}
		}
	}
	boardDir := filepath.Join(pluginRoot(t), "board")
	watch := t.TempDir()
	const body = "### 질문\n무엇으로 할까?\n### 보기: A\n가\n### 보기: B\n나\n선택: A | B"
	n := 0
	card := func() (string, map[string]any) {
		t.Helper()
		n++
		id := "race-" + strconv.Itoa(n)
		h.addItem(id)
		if _, err := h.st.DB().Exec(`UPDATE item SET body = $1, labels = '["status:human"]', assignee = 'alice' WHERE project = $2 AND id = $3`,
			body, h.project, id); err != nil {
			t.Fatal(err)
		}
		req, _ := http.NewRequest(http.MethodGet, h.srv.URL+"/api/v1/items/"+id+"?project="+h.project, nil)
		req.Header.Set("Authorization", "Bearer "+tokens["owner"])
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		var d struct {
			View map[string]any `json:"view"`
		}
		if err := json.NewDecoder(res.Body).Decode(&d); err != nil || d.View == nil {
			t.Fatalf("상세의 view 를 못 읽었다: %v", err)
		}
		return id, d.View
	}
	// spawn 은 파이썬 하나를 띄워 보드를 가져오게 하고 ready 를 받을 때까지 기다린다. 아직 아무 요청도 안 보냈다(send 가 보내게 한다).
	spawn := func(py, who, id, choice string, v map[string]any) *pyAct {
		t.Helper()
		req, _ := json.Marshal(map[string]any{"path": "/api/choose", "project": h.project, "id": id, "choice": choice,
			"expected_rev": v["rev"], "expected_column": v["column"], "expected_turn": v["turn"], "expected_human_state": v["human_state"]})
		p := &pyAct{who: who, choice: choice, cmd: exec.Command(py, "-I", "-B", "-c", boardActDriver, boardDir, string(req))}
		p.cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + h.home, "FD_URL=" + h.srv.URL, "FD_TOKEN=" + tokens[who],
			"FD_CONFIG=/nonexistent/config.json", "BOARD_WATCH=" + filepath.Join(watch, who+".json"), "BOARD_AUTH=/nonexistent/auth.json",
			"BOARD_LINKS=/nonexistent/links.json", "BOARD_FILE_ROOTS=/nonexistent-root", "BOARD_PROJECT=", "BOARD_HOSTS=board.example:1"}
		p.cmd.Stderr = &p.stderr
		stdin, err := p.cmd.StdinPipe()
		if err != nil {
			t.Fatal(err)
		}
		stdout, err := p.cmd.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := p.cmd.Start(); err != nil {
			t.Fatal(err)
		}
		p.stdin, p.stdout = stdin, bufio.NewReader(stdout)
		t.Cleanup(func() { // 중간에 빠진 시험이 기다리는 파이썬을 남기지 않는다
			if p.cmd.ProcessState == nil {
				_ = p.stdin.Close()
				_ = p.cmd.Process.Kill()
				_ = p.cmd.Wait()
			}
		})
		if line, err := p.stdout.ReadString('\n'); err != nil || line != "ready\n" {
			_ = p.stdin.Close()
			werr := p.cmd.Wait()
			t.Fatalf("%s 의 파이썬이 보드를 못 가져왔다: %q %v %v (%s)", who, line, err, werr, p.stderr.String())
		}
		return p
	}
	// send 는 띄워 둔 파이썬이 동작을 보내게 한다(board.perform → /healthz → POST /act).
	send := func(p *pyAct) {
		t.Helper()
		if _, err := io.WriteString(p.stdin, "go\n"); err != nil {
			t.Fatalf("%s 의 파이썬에 go 를 못 보냈다: %v", p.who, err)
		}
		if err := p.stdin.Close(); err != nil {
			t.Fatal(err)
		}
	}
	finish := func(p *pyAct) {
		t.Helper()
		out, rerr := io.ReadAll(p.stdout) // Wait 가 파이프를 닫으므로 먼저 다 읽는다
		if err := p.cmd.Wait(); err != nil || rerr != nil {
			t.Fatalf("%s 의 파이썬이 실패했다: %v %v (%s / %s)", p.who, err, rerr, out, p.stderr.String())
		}
		var r struct {
			Code int            `json:"code"`
			Body map[string]any `json:"body"`
		}
		if err := json.Unmarshal(out, &r); err != nil {
			t.Fatalf("%s 의 결과를 못 읽었다: %v (%s)", p.who, err, out)
		}
		p.code, p.body = r.Code, r.Body
	}
	waiters := func(want int) {
		t.Helper()
		deadline := time.Now().Add(store.LockTimeout - time.Second) // 먼저 줄 선 요청의 잠금 대기 상한(lock_timeout) 안
		for {
			var got int
			if err := h.st.DB().QueryRow(`SELECT count(*) FROM pg_locks WHERE locktype = 'advisory' AND NOT granted
				AND database = (SELECT oid FROM pg_database WHERE datname = current_database())`).Scan(&got); err != nil {
				t.Fatal(err)
			}
			if got >= want {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("잠금에서 기다리는 요청이 %d 이다(기대 %d)", got, want)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	// race 는 두 파이썬을 띄워 둔 뒤 전역 쓰기 잠금을 쥐고 둘을 보내며(ordered 면 첫째가 기다리는 것을 본 뒤 둘째), 둘 다 기다리면 놓는다.
	race := func(py string, ordered bool, first, second [2]string) (string, []*pyAct) {
		t.Helper()
		id, v := card()
		a := spawn(py, first[0], id, first[1], v)
		b := spawn(py, second[0], id, second[1], v)
		held, release, done := make(chan struct{}), make(chan struct{}), make(chan error, 1)
		defer func() { // 중간에 빠지면 잠금을 놓는다 - 쥔 채 두면 다음 갈래의 쓰기가 전부 lock_timeout 으로 죽는다
			select {
			case <-release:
			default:
				close(release)
			}
		}()
		go func() {
			done <- h.st.Tx(context.Background(), func(*store.Tx) error { close(held); <-release; return nil })
		}()
		<-held
		send(a)
		if ordered {
			waiters(1)
		}
		send(b)
		waiters(2)
		close(release)
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		finish(a)
		finish(b)
		return id, []*pyAct{a, b}
	}
	judge := func(id string, ps []*pyAct) *pyAct {
		t.Helper()
		var win, lose *pyAct
		for _, p := range ps {
			if p.code == http.StatusOK {
				win = p
			} else {
				lose = p
			}
		}
		if win == nil || lose == nil {
			t.Fatalf("성공 하나 · 거절 하나가 아니다: %d %v / %d %v", ps[0].code, ps[0].body, ps[1].code, ps[1].body)
		}
		er, _ := lose.body["error"].(map[string]any)
		cur, _ := er["current"].(map[string]any)
		if lose.code != http.StatusConflict || er["code"] != "already_chosen" || cur["chosen"] != win.choice || cur["acted"] != true {
			t.Fatalf("진 쪽(%s) = %d %v", lose.who, lose.code, lose.body)
		}
		var notes int
		var author string
		if err := h.st.DB().QueryRow(`SELECT count(*), COALESCE(MIN(j.author), '') FROM judgment j JOIN judgment_link l ON l.judgment_id = j.id
			WHERE l.target_kind = 'item' AND l.target_id = $1 AND j.title LIKE '[fdboard] 소유자 선택%'`, id).Scan(&notes, &author); err != nil {
			t.Fatal(err)
		}
		if notes != 1 || author != win.who {
			t.Fatalf("고르기 노트 · 링크가 %d 이고 행위자가 %q 다(이긴 쪽 %s)", notes, author, win.who)
		}
		if got := h.item(id).Labels; !slices.Equal(got, []string{judge.StatusHumanDone}) {
			t.Fatalf("꼬리표 = %v", got)
		}
		return win
	}
	for _, py := range pys {
		t.Run(filepath.Base(py)+"@"+filepath.Dir(py), func(t *testing.T) {
			admin, alice := [2]string{"owner", "A"}, [2]string{"alice", "B"}
			if w := judge(race(py, true, admin, alice)); w.who != "owner" {
				t.Fatalf("관리자가 먼저 줄 섰는데 %s 가 이겼다", w.who)
			}
			if w := judge(race(py, true, alice, admin)); w.who != "alice" {
				t.Fatalf("담당자가 먼저 줄 섰는데 %s 가 이겼다", w.who)
			}
			wins := map[string]int{}
			for i := 0; i < 20; i++ {
				wins[judge(race(py, false, admin, alice)).who]++
			}
			t.Logf("이긴 쪽 %v", wins)
		})
	}
}
