package mcpsrv

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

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
	// 옛 서버 응답: family 칸이 없는 JSON 바이트(가족 칸이 생기기 전 판의 응답 꼴 그대로)와 그 판이 낸 화면 바이트를 고정한다 - 둘 다
	// 이 렌더러로 만들지 않는다(가족 칸이 없을 때 공백 · 줄바꿈 하나가 늘면 여기서 갈린다). 항목 행에 부모 좌표가 있어도 같다.
	const oldServer = `{"item":{"Project":"p","ID":"it1","Title":"항목 제목","Body":"항목 본문","Paths":["internal/"],"Labels":null,` +
		`"State":"open","CloseReason":"","LandedRef":"","CreatedAt":"2026-08-01T09:00:00Z","ClosedAt":null,"After":null,"CreatedSession":"",` +
		`"Assignee":"","DispatchedBy":""%s},"revisions":null,"judgments":null,"freshness":{"Source":"","ObservedAt":"0001-01-01T00:00:00Z","Stale":false}}`
	const oldScreen = "show · it1 — open (2026-08-01 09:00 에 열렸다 · 2일 0시간 전)\n" +
		"제목: 항목 제목\n" +
		"경로 1: internal/\n" +
		"본문:\n" +
		"  항목 본문\n" +
		"\n" +
		"개정 이력: 없다 — 이 항목은 한 번도 안 고쳐졌다.\n" +
		"\n" +
		"걸린 판단: 없다 — 이 항목에 걸린 판단이 원장에 한 건도 없다.\n"
	for _, parent := range []string{"", `,"Parent":{"project":"q","item":"par"}`} {
		var old service.ShowResult
		if err := json.Unmarshal([]byte(fmt.Sprintf(oldServer, parent)), &old); err != nil {
			t.Fatal(err)
		}
		if got := RenderShow(old, ShowRenderOptions{Now: t0}); got != oldScreen {
			t.Fatalf("옛 서버 응답(부모 %q)의 show 가 그 판의 바이트와 다르다\n--- 그 판\n%q\n--- 지금\n%q", parent, oldScreen, got)
		}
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

	// 범위 밖: 부모는 좌표 없이 표지, 자식 셈 옆에 범위 밖 수 - 목록 · 「외 N」에는 범위 밖 수가 들지 않는다.
	scoped := showRes()
	scoped.Item.Parent = &model.ItemRef{Project: "b", Item: "bpar"}
	scoped.Family = &model.ItemFamily{ParentOutOfScope: true, Open: 2, Total: 3, OutOfScope: 2,
		Children: []model.ItemBrief{{ItemRef: model.ItemRef{Project: "p", Item: "k1"}, Title: "안", State: model.ItemDone}}}
	got = RenderShow(scoped, ShowRenderOptions{Now: t0})
	for _, want := range []string{"\n부모: 범위 밖 — 이 세션의 워크스페이스 밖 프로젝트라 좌표 · 제목 · 상태를 내지 않는다\n",
		"\n자식 2/3 열림 · 닫힘 1 · 범위 밖 2(이 세션의 워크스페이스 밖 - 좌표 · 제목을 내지 않는다)\n  - k1 (프로젝트 p) — done · 안\n본문:"} {
		if !strings.Contains(got, want) {
			t.Fatalf("범위 밖 줄에 %q 가 없다:\n%s", want, got)
		}
	}
	if strings.Contains(got, "bpar") || strings.Contains(got, "외 ") {
		t.Fatalf("범위 밖 부모 좌표가 가족 줄에 났거나 범위 밖 수가 「외」로 셌다:\n%s", got)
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

// 자식 줄은 고정분이 아니다: 한글 120자 제목 자식 50개와 판단 여럿이면 판단 전문이 먼저 예산을 쓰고, 자식 줄은 남은 몫만큼 실린 뒤 접힌 수가
// 「외 N」에 든다. 셈 줄은 늘 남는다. 출력은 예산을 넘지 않는다(초과 고백 없음).
func TestRenderShowFamilyFoldsWithinBudget(t *testing.T) {
	res := showRes()
	res.Judgments = []model.Judgment{bigJudgment(2, t0.Add(-time.Hour)), bigJudgment(1, t0.Add(-2*time.Hour))}
	alone := RenderShow(res, ShowRenderOptions{Now: t0})
	if !strings.Contains(alone, "전문 2건") {
		t.Fatalf("대조: 가족 없이도 판단 둘이 전문이 아니다 - 이 시험의 전제가 틀렸다:\n%s", alone)
	}
	fam := &model.ItemFamily{Open: 50, Total: 50}
	for i := 0; i < model.FamilyChildLimit; i++ {
		fam.Children = append(fam.Children, model.ItemBrief{ItemRef: model.ItemRef{Project: "p", Item: fmt.Sprintf("k%02d", i)},
			Title: strings.Repeat("긴", 120), State: model.ItemOpen})
	}
	res.Family = fam
	got := RenderShow(res, ShowRenderOptions{Now: t0})
	for _, want := range []string{"걸린 판단 2건 (최신 먼저 · 전문 2건):", "전문시작 판단 1", "전문시작 판단 2", "\n자식 50/50 열림 · 닫힘 0\n  - k00 (프로젝트 p)"} {
		if !strings.Contains(got, want) {
			t.Fatalf("%q 가 없다 - 자식 줄이 판단 절을 밀어냈다:\n%s", want, got)
		}
	}
	shown := strings.Count(got, "\n  - k")
	if shown == 0 || shown >= model.FamilyChildLimit {
		t.Fatalf("자식 줄 %d개 - 예산 안에서 일부만 실려야 한다:\n%s", shown, got)
	}
	more := fmt.Sprintf("\n  … 외 %d(줄은 앞 %d개 - 출력 예산 때문에 %d줄을 접었다, 셈은 전부다. 목록은 `GET %s` 의 family 가 낸다)\n",
		model.FamilyChildLimit-shown, shown, model.FamilyChildLimit-shown, ShowRESTPath("p", "it1"))
	if !strings.Contains(got, more) {
		t.Fatalf("접힌 수의 「외 N」 줄(%q)이 없다:\n%s", more, got)
	}
	if strings.Contains(got, "⚠") || EstimateTokens(got) > ShowTokenBudget {
		t.Fatalf("출력이 예산(%d)을 넘었다(어림 %d):\n%s", ShowTokenBudget, EstimateTokens(got), got)
	}

	// 서버가 안 실은 수(상한 밖)와 접은 수는 「외 N」 하나에 더해진다.
	fam.Total, fam.Open, fam.Truncated = 53, 53, true
	got = RenderShow(res, ShowRenderOptions{Now: t0})
	shown = strings.Count(got, "\n  - k")
	if !strings.Contains(got, fmt.Sprintf("\n  … 외 %d(줄은 앞 %d개 - 출력 예산 때문에 %d줄을 접었다", 53-shown, shown, model.FamilyChildLimit-shown)) {
		t.Fatalf("상한 밖 3 이 「외 N」에 안 더해졌다:\n%s", got)
	}
}
