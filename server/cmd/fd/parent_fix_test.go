package main

import (
	"bufio"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kweiza/flightdeck/internal/mcpsrv"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/service"
)

// fdArgv 는 명령 글(`fd …`)을 실제 셸이 나눈 인자 목록이다(fd 는 빼고).
func fdArgv(t *testing.T, cmd string) []string {
	t.Helper()
	rest, ok := strings.CutPrefix(strings.Trim(strings.TrimSpace(cmd), "`"), "fd ")
	if !ok {
		t.Fatalf("fd 명령이 아니다: %q", cmd)
	}
	out, err := exec.Command("sh", "-c", "printf '%s\\0' "+rest).Output()
	if err != nil {
		t.Fatalf("셸이 %q 를 못 읽었다: %v", cmd, err)
	}
	return strings.Split(strings.TrimSuffix(string(out), "\x00"), "\x00")
}

// 마무리 화면이 건너뛴 후속에 내는 `fd parent …` 와 README 의 fd parent 예시가 실제 파서(parentCommandOf - runParent 가 쓰는 것)로
// 그대로 읽히는지 잰다: 위치 인자 · --parent-project · --project · --none · --expect* 이 모두 뜻대로 본문에 실린다. 끼운 값에 공백 ·
// 따옴표 · `;` 가 든 프로젝트 이름이어도 셸을 지나 같은 글이다.
func TestParentRecoveryCommandsParseWithTheRealParser(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("셸이 없다")
	}
	for _, other := range []string{"web", "my proj", "it's", "x; touch pwned"} {
		ref := func(p, id string) model.ItemRef { return model.ItemRef{Project: p, Item: id} }
		r := service.FinishResult{Item: model.Item{Project: "p", ID: "i1", State: model.ItemDone},
			FollowupParents: &service.FollowupParents{Skipped: []service.FollowupParentSkip{
				{Item: ref(other, "m"), Code: service.FollowupParentLinkTargetChanged, Reason: "바뀌었다"},
				{Item: ref("p", "z"), Code: "parent_outside_workspace", Reason: "밖이다"}}}}
		var cmds []string
		for _, line := range strings.Split(mcpsrv.RenderFinish(r), "\n") {
			if _, cmd, ok := strings.Cut(line, "붙이려면: "); ok {
				cmds = append(cmds, cmd)
			}
		}
		if len(cmds) != 2 {
			t.Fatalf("%q: 붙이는 명령 %d줄(2 여야 한다):\n%s", other, len(cmds), mcpsrv.RenderFinish(r))
		}
		for i, want := range []struct{ item, parent, parentProject, project string }{
			{"m", "i1", "p", other}, {"z", "i1", "", ""},
		} {
			argv := fdArgv(t, cmds[i])
			if argv[0] != "parent" {
				t.Fatalf("동사 %q", argv[0])
			}
			req, item, project, why, ok := parentCommandOf(argv[1:])
			if !ok || why != "" || item != want.item || project != want.project || req.Parent == nil ||
				req.Parent.Item != want.parent || req.Parent.Project != want.parentProject || req.ExpectedParent != nil {
				t.Errorf("%q 의 %q: 항목 %q · --project %q · 본문 %+v · 사유 %q(ok %v) - %+v 여야 한다", other, cmds[i], item, project,
					req.Parent, why, ok, want)
			}
		}
	}
	// README 두 판의 fd parent 예시 줄(코드 블록)도 같은 파서로 읽힌다.
	for _, name := range []string{"README.ko.md", "README.md"} {
		f, err := os.Open(filepath.Join("..", "..", "..", name))
		if err != nil {
			t.Fatal(err)
		}
		n := 0
		sc := bufio.NewScanner(f)
		for sc.Scan() {
			line := sc.Text()
			if !strings.HasPrefix(line, "fd parent ") {
				continue
			}
			cmd, _, _ := strings.Cut(line, "#")
			argv := fdArgv(t, cmd)
			_, item, _, why, ok := parentCommandOf(argv[1:])
			if !ok || why != "" || item != "kid" {
				t.Errorf("%s 의 %q: 항목 %q 사유 %q(ok %v)", name, cmd, item, why, ok)
			}
			n++
		}
		f.Close()
		if n != 5 {
			t.Errorf("%s 의 fd parent 예시 %d줄 - 5 여야 한다", name, n)
		}
	}
}

// 2xx 응답이라도 이 요청(project · item)의 결과 칸이 다 있을 때만 성공이다. `{}` · `null` · 다른 카드 · 다른 프로젝트 · JSON 아님은
// 「결과 미확인」이고, 그 까닭 글에 응답 본문이 실리지 않는다.
func TestParentResultOfNeedsThisRequestsResult(t *testing.T) {
	good, _ := json.Marshal(service.ItemParentResult{Project: "p", Item: "kid", After: &model.ItemRef{Project: "p", Item: "root"}, Via: "cli"})
	if got, why := parentResultOf(good, "p", "kid"); why != "" || got.After == nil || got.After.Item != "root" {
		t.Fatalf("맞는 응답: %+v %q", got, why)
	}
	for _, c := range []struct{ name, body string }{
		{"빈 객체", `{}`}, {"null", `null`}, {"배열", `[]`}, {"JSON 아님", "<html>proxy SECRET-TOKEN</html>"},
		{"after 없음", `{"project":"p","item":"kid","unchanged":false}`},
		{"unchanged 없음", `{"project":"p","item":"kid","after":null}`},
		{"다른 카드", `{"project":"p","item":"other","after":null,"unchanged":false}`},
		{"다른 프로젝트", `{"project":"q","item":"kid","after":null,"unchanged":false}`},
		{"칸 꼴이 틀림", `{"project":"p","item":"kid","after":"root","unchanged":false}`},
	} {
		_, why := parentResultOf([]byte(c.body), "p", "kid")
		if why == "" || strings.Contains(why, "SECRET") || strings.Contains(why, "other") {
			t.Errorf("%s: 까닭 %q - 미확인이어야 하고 본문을 싣지 않는다", c.name, why)
		}
	}
}

// 부모 쓰기의 실패 줄은 HTTP 상태와 허용 목록(diagCode)을 지난 코드, 그 코드의 로컬 한 마디만이다 - 모르는 코드 · 서버의 여러 줄
// message · guidance 는 출력에 없다. 라우트 없음(평문 404 · no_route)과 진짜 parent_missing 은 다른 줄이다. 로컬 한 마디가 있는
// 코드는 모두 허용 목록에 있다(안 그러면 그 마디는 죽은 글이다).
func TestParentFailureSaysOnlyStatusAndKnownCode(t *testing.T) {
	leak := "첫 줄\nAuthorization: Bearer fdd_leak\n셋째 줄"
	for _, c := range []struct {
		name string
		ae   *APIError
		want string
	}{
		{"모르는 코드", &APIError{Status: 409, Code: "evil\ncode", Message: leak, Guidance: leak}, "409"},
		{"알려진 코드", &APIError{Status: 404, Code: "parent_missing", Message: leak, Guidance: leak},
			"404 parent_missing - " + parentCodeWords["parent_missing"]},
		{"맞대기 어긋남", &APIError{Status: 409, Code: service.CodeParentMismatch, Message: leak},
			"409 parent_mismatch - " + parentCodeWords[service.CodeParentMismatch]},
		{"평문 404", &APIError{Status: 404, Message: leak}, "404 (코드 없음) - 서버 판이 이 판보다 낮을 수 있다"},
		{"no_route", &APIError{Status: 404, Code: "no_route", Message: leak}, "서버가 이 판보다 낮다 - 카드 부모 바꾸기가 없다"},
	} {
		got := parentFailure(c.ae)
		if !strings.HasPrefix(got, c.want) || strings.Contains(got, "fdd_leak") || strings.Contains(got, "\n") || strings.Contains(got, "evil") {
			t.Errorf("%s: %q - %q 로 시작하고 서버 글이 없어야 한다", c.name, got, c.want)
		}
	}
	for code := range parentCodeWords {
		if diagCode(code) != code {
			t.Errorf("로컬 마디가 있는 %q 가 허용 목록 밖이다", code)
		}
	}
}

// 결과 모름 · 결과 미확인의 확인 명령(cardShowCheck)도 끼운 값을 모두 인용한다 - 공백 · 따옴표 · `;` 가 든 프로젝트 이름이 셸을 지나
// 같은 글이고, 개행이 든 이름이면 명령 줄을 내지 않는다.
func TestCardShowCheckQuotesTheProject(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("셸이 없다")
	}
	for _, p := range []string{"my proj", "it's", "x; touch pwned", `"q"`} {
		body, _ := json.Marshal(map[string]any{"project": p, "parent": nil})
		check := cardShowCheck("kid", body)
		cmd, _, _ := strings.Cut(check, "` ")
		argv := fdArgv(t, cmd+"`")
		if len(argv) != 4 || argv[0] != "show" || argv[1] != "kid" || argv[2] != "--project" || argv[3] != p {
			t.Errorf("%q: %q → %q", p, check, argv)
		}
	}
	body, _ := json.Marshal(map[string]any{"project": "bad\nproj", "parent": nil})
	if got := cardShowCheck("kid", body); strings.Contains(got, "\n") || strings.Contains(got, "'kid'") || strings.Contains(got, "bad") {
		t.Errorf("개행 품은 프로젝트로 명령 줄을 냈다: %q", got)
	}
}
