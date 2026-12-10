package mcpsrv

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/service"
)

// 열린 자식 거절의 명령은 탈락 줄 예산(추천 120 · 묶음 160 룬)에 안 잘린다: 100자 id · 공백 든 프로젝트의 명령도 줄째로 남는다.
// 집은 fd 가 붙인 섞인 판 경고(ServerCaveat)는 맨 앞에 선다.
func TestRenderPickKeepsOpenChildrenCommandsWhole(t *testing.T) {
	long := strings.Repeat("c", 100)
	r, ok := judge.OpenChildrenRejection(judge.Candidate{Item: model.Item{ID: "P"},
		OpenChildren: model.OpenChildren{Total: 1, Listed: []model.ItemRef{{Project: "동 명 프로젝트", Item: long}}}})
	if !ok {
		t.Fatal("거절이 안 났다")
	}
	cmd := "fd pick " + long + " --project '동 명 프로젝트'"
	rec := RenderPick(service.PickResult{Mode: service.PickNone, Rejected: []model.Rejection{r}}, time.Now())
	bundle := RenderPick(service.PickResult{Mode: service.PickClaimed, Item: &model.Item{ID: "X"},
		Bundle: &service.BundleInfo{Members: []service.BundleMember{{Item: model.Item{ID: "P"}, Rejection: &r}}}}, time.Now())
	for name, out := range map[string]string{"추천": rec, "묶음": bundle} {
		if !strings.Contains(out, "칠 명령: `"+cmd+"`\n") {
			t.Fatalf("%s 렌더에 온전한 명령이 없다:\n%s", name, out)
		}
	}
	out := RenderPick(service.PickResult{Mode: service.PickClaimed, Item: &model.Item{ID: "X"}, ServerCaveat: "경고 한 줄"}, time.Now())
	if !strings.HasPrefix(out, "★ 경고 한 줄\n") {
		t.Fatalf("경고가 맨 앞이 아니다:\n%s", out)
	}
}

// 물은 차례 관문의 거절(같은 프로세스 백엔드)은 거절 꼴로 서버의 message · guidance 를 그대로 싣는다 - 아무것도 안 썼다는 처방(자원 놓기)이
// 빠지지 않는다.
func TestErrTextRendersAskerOnly(t *testing.T) {
	seen := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	e := &service.AskerOnlyError{Project: "p", Item: "card", Op: judge.GateFinish, Turn: 7,
		Asker: judge.CardSession{ID: "s-asker", Machine: "m", CC: "cc-asker"}, LastSeen: &seen, AliveUntil: seen.Add(judge.AskerGrace)}
	out := func() (out string) {
		defer func() { // 빈 Server 라 이 갈래를 놓치면 뒤 갈래가 패닉할 수 있다 - 단정으로 받는다
			if r := recover(); r != nil {
				out = fmt.Sprint("패닉: ", r)
			}
		}()
		return (&Server{}).errText("finish", e)
	}()
	if !strings.Contains(out, e.Message()) || !strings.Contains(out, "fd land --leave") {
		t.Fatalf("asker_only 렌더:\n%s", out)
	}
}
