package mcpsrv

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/service"
)

func subRef(name string) *judge.BranchRef {
	return &judge.BranchRef{Kind: judge.BranchSubproject, Name: name}
}

// show 의 갈래 줄: 꼬리표 줄 아래 사람 축 앞에 나고, 응답에 갈래 칸이 없거나(nil - 옛 서버 · 파생 실패) 갈래가 없는 프로젝트(none,
// 잃은 고정 없음)면 줄이 없어 화면이 이 축이 생기기 전과 바이트가 같다.
func TestRenderShowBranchLine(t *testing.T) {
	base := RenderShow(showRes(), ShowRenderOptions{Now: t0})
	if strings.Contains(base, "갈래") {
		t.Fatalf("갈래 칸이 없는데 갈래 줄이 났다:\n%s", base)
	}
	none := showRes()
	none.Subproject = &judge.SubprojectAttach{Why: judge.AttachNone}
	if got := RenderShow(none, ShowRenderOptions{Now: t0}); got != base {
		t.Fatalf("갈래가 없는 프로젝트의 show 가 바이트가 다르다\n--- 칸 없음\n%s\n--- none\n%s", base, got)
	}

	res := showRes()
	res.Item.Labels = []string{"area:x"}
	res.Item.Assignee = "acct-1"
	res.Subproject = &judge.SubprojectAttach{Why: judge.AttachNone, PinLost: &judge.PinLost{Name: "old", Why: judge.PinGone}}
	lines := strings.Split(RenderShow(res, ShowRenderOptions{Now: t0}), "\n")
	at := lineIndex(lines, "꼬리표: ")
	if at < 0 {
		t.Fatalf("꼬리표 줄이 없다: %q", lines)
	}
	want := []string{"고정한 서브 프로젝트 old 가 정의에 없다(지웠다) - 자동으로 읽는다", "담당자: acct-1"}
	if got := lines[at+1 : at+3]; strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("꼬리표 아래 줄 = %q, 원하는 것 %q", got, want)
	}

	res.Subproject = &judge.SubprojectAttach{Branch: subRef("hooks"), Pinned: true, Why: judge.AttachPinned}
	lines = strings.Split(RenderShow(res, ShowRenderOptions{Now: t0}), "\n")
	if got := lines[at+1]; got != "갈래: 서브 프로젝트 hooks (사람이 고정)" {
		t.Fatalf("갈래 줄 = %q", got)
	}

	// 갈래 축을 못 읽었으면(칸 없음 + subproject 축 실패) 빈 줄로 접지 않는다 - 갈래 없는 프로젝트와 갈려야 한다.
	res.Subproject = nil
	res.Failures = append(res.Failures, service.DerivedFailure{Axis: "subproject", Detail: "relation \"project_subproject\" does not exist"})
	lines = strings.Split(RenderShow(res, ShowRenderOptions{Now: t0}), "\n")
	if got := lines[at+1]; got != `갈래: **못 읽었다** — 프로젝트 몫이라는 뜻이 아니다. relation "project_subproject" does not exist` {
		t.Fatalf("못 읽은 갈래 줄 = %q", got)
	}
}

// 갈래는 MCP 도구 인자가 아니다 - 고정 쓰기는 CLI · REST 만이고, 도구 수(10)와 세션 시작 예산을 안 늘린다. 도구 스키마 어디에도
// 서브 프로젝트 · 갈래 · 고정 이름의 인자가 없다.
func TestNoToolTakesASubprojectArgument(t *testing.T) {
	if got := len(Tools()); got != 10 {
		t.Fatalf("도구가 %d개다 - 갈래는 도구를 늘리지 않는다", got)
	}
	for _, tool := range Tools() {
		raw, err := json.Marshal(tool.InputSchema)
		if err != nil {
			t.Fatal(err)
		}
		var walk func(v any)
		walk = func(v any) {
			switch x := v.(type) {
			case map[string]any:
				if props, ok := x["properties"].(map[string]any); ok {
					for name := range props {
						low := strings.ToLower(name)
						if strings.Contains(low, "subproject") || strings.Contains(low, "branch") || strings.Contains(low, "pin") {
							t.Errorf("도구 %s 에 갈래 인자 %q 가 있다", tool.Name, name)
						}
					}
				}
				for _, c := range x {
					walk(c)
				}
			case []any:
				for _, c := range x {
					walk(c)
				}
			}
		}
		var v any
		if err := json.Unmarshal(raw, &v); err != nil {
			t.Fatal(err)
		}
		walk(v)
	}
}
