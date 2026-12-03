package mcpsrv

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/service"
	"github.com/kweiza/flightdeck/internal/store"
)

// show 의 가족 줄: 칸이 없으면(옛 서버 응답 · 실패 없음) 줄 0, 부모도 자식도 없는 빈 가족도 줄 0(이 칸 전과 바이트가 같다). 부모 줄 ·
// 원장에 없는 부모 · 자식 n/m(열림/전체 · 닫힘 = 전체-열림) · 목록 · 상한 밖 수 · 못 읽음(미확인)을 가른다.
func TestRenderShowFamilyLines(t *testing.T) {
	base := RenderShow(showRes(), ShowRenderOptions{Now: t0})
	if strings.Contains(base, "자식") || strings.Contains(base, "부모") || strings.Contains(base, "가족") {
		t.Fatalf("가족 칸이 없는데 가족 줄이 났다:\n%s", base)
	}
	// 옛 서버 응답: JSON 에 family 칸이 없다 - 해석한 결과도 줄 0.
	var old service.ShowResult
	raw, _ := json.Marshal(showRes())
	if strings.Contains(string(raw), `"family"`) {
		t.Fatalf("칸 없는 결과의 JSON 에 family 가 실렸다: %s", raw)
	}
	if err := json.Unmarshal(raw, &old); err != nil || RenderShow(old, ShowRenderOptions{Now: t0}) != base {
		t.Fatalf("옛 서버 응답의 show 가 바이트가 다르다: %v", err)
	}
	empty := showRes()
	empty.Family = &model.ItemFamily{}
	if got := RenderShow(empty, ShowRenderOptions{Now: t0}); got != base {
		t.Fatalf("빈 가족의 show 가 바이트가 다르다\n--- 칸 없음\n%s\n--- 빈 가족\n%s", base, got)
	}

	res := showRes()
	res.Item.Parent = &model.ItemRef{Project: "q", Item: "par"}
	res.Family = &model.ItemFamily{Parent: &model.ItemBrief{ItemRef: *res.Item.Parent, Title: "큐의 부모", State: model.ItemClaimed}}
	if got := RenderShow(res, ShowRenderOptions{Now: t0}); !strings.Contains(got, "\n부모: par (프로젝트 q) — claimed · 큐의 부모\n") {
		t.Fatalf("부모 줄이 없다:\n%s", got)
	}
	res.Family = &model.ItemFamily{Parent: &model.ItemBrief{ItemRef: *res.Item.Parent}, ParentMissing: true}
	if got := RenderShow(res, ShowRenderOptions{Now: t0}); !strings.Contains(got, "\n부모: par (프로젝트 q) — 원장에 없다(지워졌거나 옮겨졌다)\n") {
		t.Fatalf("원장에 없는 부모 줄이 없다:\n%s", got)
	}

	par := showRes()
	fam := &model.ItemFamily{Open: 49, Total: 53}
	for i := 0; i < model.FamilyChildLimit; i++ {
		fam.Children = append(fam.Children, model.ItemBrief{ItemRef: model.ItemRef{Project: "p", Item: fmt.Sprintf("k%02d", i)},
			Title: "자식", State: model.ItemOpen})
	}
	par.Family = fam
	got := RenderShow(par, ShowRenderOptions{Now: t0})
	for _, want := range []string{"\n자식 49/53 열림 · 닫힘 4\n", "\n  - k00 (프로젝트 p) — open · 자식\n", "\n  - k49 (프로젝트 p) — open · 자식\n",
		"\n  … 외 3(목록은 앞 50개 - 셈은 전부다)\n"} {
		if !strings.Contains(got, want) {
			t.Fatalf("자식 절에 %q 가 없다:\n%s", want, got)
		}
	}
	fam.Children, fam.Open, fam.Total = fam.Children[:2], 1, 2
	if got := RenderShow(par, ShowRenderOptions{Now: t0}); strings.Contains(got, "외 ") || !strings.Contains(got, "\n자식 1/2 열림 · 닫힘 1\n") {
		t.Fatalf("다 실린 목록에 「외」가 났다(또는 셈이 틀렸다):\n%s", got)
	}

	// 못 읽음: 칸 없음 + family 축 실패면 「미확인」과 원인, 항목 행의 부모 좌표는 낸다.
	bad := showRes()
	bad.Item.Parent = &model.ItemRef{Project: "p", Item: "par"}
	bad.Failures = append(bad.Failures, service.DerivedFailure{Axis: store.AxisFamily, Detail: "자식 셈 실패"})
	got = RenderShow(bad, ShowRenderOptions{Now: t0})
	if !strings.Contains(got, "\n부모: par (프로젝트 p) — 제목 · 상태 미확인\n가족: **미확인** — 부모 · 자식이 없다는 뜻이 아니다. 자식 셈 실패\n") {
		t.Fatalf("못 읽은 가족 줄:\n%s", got)
	}
}
