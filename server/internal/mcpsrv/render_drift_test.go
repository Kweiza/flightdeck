package mcpsrv

import (
	"strings"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/service"
)

// land 차례 · finish 의 낡음 꼬리는 service.(*BranchDrift).Lines 그대로다(CLI · MCP · lane wait 가 같은 렌더를 지난다). 칸이 없으면(옛
// 서버 · 정의 없음) 아무 말도 안 하고, 차례가 아닌 land 는 꼬리를 안 붙인다.
func TestRenderLandFinishCarryTheDriftTail(t *testing.T) {
	d := &service.BranchDrift{Share: judge.DriftShareBranch, Unknown: 1, Items: []judge.Drift{{Share: judge.DriftShareBranch,
		Kind: judge.DriftTreeUnknown, Level: judge.DriftUnknown, Why: "timeout"}}}
	want := strings.Join(d.Lines(), "\n") + "\n"
	if want != "서브 프로젝트 낡음(이 브랜치 몫): 미확인(시간 초과)\n" {
		t.Fatalf("전제: %q", want)
	}
	now := time.Now()
	if got := RenderLand(service.LandResult{State: "turn", RowID: 1, SubprojectDrift: d}, now); !strings.HasSuffix(got, want) {
		t.Fatalf("land 차례:\n%s", got)
	}
	if got := RenderLand(service.LandResult{State: "waiting", RowID: 1, SubprojectDrift: d}, now); strings.Contains(got, "서브 프로젝트") {
		t.Fatalf("대기에는 꼬리가 없다:\n%s", got)
	}
	if got := RenderFinish(service.FinishResult{SubprojectDrift: d}); !strings.Contains(got, want) {
		t.Fatalf("finish:\n%s", got)
	}
	for _, got := range []string{RenderLand(service.LandResult{State: "turn", RowID: 1}, now), RenderFinish(service.FinishResult{})} {
		if strings.Contains(got, "서브 프로젝트") {
			t.Fatalf("칸이 없으면 말하지 않는다:\n%s", got)
		}
	}
}
