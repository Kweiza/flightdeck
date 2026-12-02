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

func refs(kinds ...string) []judge.BranchRef {
	out := []judge.BranchRef{}
	for i := 0; i+1 < len(kinds); i += 2 {
		out = append(out, judge.BranchRef{Kind: kinds[i], Name: kinds[i+1]})
	}
	return out
}

// 갈래 판정마다 한 글이다. 갈래가 없는 프로젝트(none)는 빈 글이고, 모르는 까닭은 몫이라 단정하지 않고 원문을 싣는다.
func TestBranchTextTable(t *testing.T) {
	cases := []struct {
		name string
		a    judge.SubprojectAttach
		want string
	}{
		{"자동 안", judge.SubprojectAttach{Branch: subRef("board"), Why: judge.AttachInside}, "서브 프로젝트 board"},
		{"고정", judge.SubprojectAttach{Branch: subRef("hooks"), Pinned: true, Why: judge.AttachPinned}, "서브 프로젝트 hooks (사람이 고정)"},
		{"멤버", judge.SubprojectAttach{Branch: &judge.BranchRef{Kind: judge.BranchMember, Name: "m1"}, Why: judge.AttachInside}, "멤버 m1"},
		{"갈래 없음", judge.SubprojectAttach{Why: judge.AttachNone}, ""},
		{"경로 0", judge.SubprojectAttach{Why: judge.AttachNoPaths}, "프로젝트 몫 - 경로 0"},
		{"걸침", judge.SubprojectAttach{Why: judge.AttachSpan, Span: refs(judge.BranchSubproject, "board", judge.BranchMember, "m1")},
			"프로젝트 몫 - 걸침: board · m1"},
		{"걸침 상한", judge.SubprojectAttach{Why: judge.AttachSpan, Span: refs(judge.BranchSubproject, "a", judge.BranchSubproject, "b"), SpanMore: 3},
			"프로젝트 몫 - 걸침: a · b 외 3"},
		{"넓음", judge.SubprojectAttach{Why: judge.AttachWider, Span: refs(judge.BranchSubproject, "board")}, "프로젝트 몫 - 범위보다 넓다: board"},
		{"범위 밖", judge.SubprojectAttach{Why: judge.AttachOutside}, "프로젝트 몫 - 범위 밖 경로가 있다"},
		{"범위 밖 · 닿은 갈래", judge.SubprojectAttach{Why: judge.AttachOutside, Span: refs(judge.BranchSubproject, "board")},
			"프로젝트 몫 - 범위 밖 경로가 있다(닿은 갈래: board)"},
		{"모르는 까닭", judge.SubprojectAttach{Why: "future"}, "프로젝트 몫(future)"},
	}
	for _, c := range cases {
		if got := BranchText(c.a); got != c.want {
			t.Errorf("%s: %q, 원하는 것 %q", c.name, got, c.want)
		}
	}
}

func TestPinLostText(t *testing.T) {
	if got := PinLostText(judge.SubprojectAttach{Why: judge.AttachInside}); got != "" {
		t.Errorf("잃은 고정이 없는데 %q", got)
	}
	gone := judge.SubprojectAttach{Why: judge.AttachNone, PinLost: &judge.PinLost{Name: "old", Why: judge.PinGone}}
	if got := PinLostText(gone); got != "고정한 서브 프로젝트 old 가 정의에 없다(지웠다) - 자동으로 읽는다" {
		t.Errorf("지운 고정: %q", got)
	}
	shadow := judge.SubprojectAttach{Why: judge.AttachNone, PinLost: &judge.PinLost{Name: "m", Why: judge.PinShadowed}}
	if got := PinLostText(shadow); got != "고정한 서브 프로젝트 m 가 정의에 없다(명부와 겹쳐 가려졌다) - 자동으로 읽는다" {
		t.Errorf("가려진 고정: %q", got)
	}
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
