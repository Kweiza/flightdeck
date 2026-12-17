package mcpsrv

import (
	"strings"
	"testing"

	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/service"
)

func ageOf(n int64) *int64 { return &n }

// 관측 리더가 답한 기기 몫 상태(설계 「겹침 미확인」): 모두 신선할 때만 기준 없는 「겹침: 없음」, 조용한 기기는 기준(관측 나이)을 붙이고,
// 미확인 기기는 「겹침 미확인(기기 X, …)」을 내며 0건을 「없음」으로 말하지 않는다.
func TestRenderTailObsBasis(t *testing.T) {
	render := func(basis []model.ObsFreshness, overlaps []judge.Overlap) string {
		return RenderTail(TailInput{OverlapsObserved: true, NotesObserved: true, Overlaps: overlaps, OverlapsBasis: basis})
	}
	fresh := model.ObsFreshness{Machine: "m-fresh", State: judge.DevFresh, AgeS: ageOf(12)}
	quiet := model.ObsFreshness{Machine: "m-quiet", State: judge.DevQuiet, AgeS: ageOf(6 * 3600)}
	stale := model.ObsFreshness{Machine: "m-stale", State: judge.DevUnknown, Why: judge.WhyStale, AgeS: ageOf(360)}
	none := model.ObsFreshness{Machine: "m-none", State: judge.DevUnknown, Why: judge.WhyNone}
	trunc := model.ObsFreshness{Machine: "m-trunc", State: judge.DevUnknown, Why: judge.WhyTruncated, AgeS: ageOf(3)}

	if out := render([]model.ObsFreshness{fresh}, nil); !strings.Contains(out, "겹침: 없음 — ") || strings.Contains(out, "미확인") {
		t.Fatalf("모두 신선: 기준 없는 없음이어야 한다\n%s", out)
	}
	out := render([]model.ObsFreshness{fresh, quiet}, nil)
	if !strings.Contains(out, "겹침: 없음(기기 m-quiet 는 6시간 0분 전 관측 기준, 그 뒤 활동 없음)") {
		t.Fatalf("조용한 기기: 없음에 기준을 붙여야 한다\n%s", out)
	}
	out = render([]model.ObsFreshness{quiet, stale, none, trunc}, nil)
	for _, want := range []string{"겹침: 0건이지만 없음이 아니다", "겹침 미확인(기기 m-stale, 관측 6분 전)", "겹침 미확인(기기 m-none, 관측 없음)",
		"겹침 미확인(기기 m-trunc, 경로 5000개에서 잘림)"} {
		if !strings.Contains(out, want) {
			t.Fatalf("미확인 기기: %q 가 없다\n%s", want, out)
		}
	}
	if strings.Contains(out, "겹침: 없음") {
		t.Fatalf("미확인이 있는데 「없음」을 냈다\n%s", out)
	}
	ov := []judge.Overlap{{SessionID: "s1", Pairs: [][2]string{{"a.go", "a.go"}}}}
	if out := render([]model.ObsFreshness{quiet}, ov); !strings.Contains(out, "겹침 기준: 기기 m-quiet 는 6시간 0분 전 관측 기준") {
		t.Fatalf("겹침이 있어도 조용한 기기의 기준을 말해야 한다\n%s", out)
	}
	if out := render(nil, nil); !strings.Contains(out, "겹침: 없음 — ") {
		t.Fatalf("관측 리더를 안 탄 판정은 그대로다\n%s", out)
	}
}

// 보드 꼬리: 카드의 기기 몫 상태를 기기마다 나쁜 쪽 하나로 접고, 부른 세션 자신의 카드는 뺀다.
func TestCardsObsBasisFoldsPerMachine(t *testing.T) {
	f := model.ObsFreshness{Machine: "m2", State: judge.DevFresh, AgeS: ageOf(1)}
	u := model.ObsFreshness{Machine: "m2", State: judge.DevUnknown, Why: judge.WhyTruncated, AgeS: ageOf(1)}
	self := model.ObsFreshness{Machine: "m1", State: judge.DevUnknown, Why: judge.WhyNone}
	got := CardsObsBasis([]service.SessionCard{{Obs: &f}, {Obs: &u}, {Obs: &self, IsSelf: true}, {}})
	if len(got) != 1 || got[0].Machine != "m2" || got[0].Why != judge.WhyTruncated {
		t.Fatalf("접기 %+v - m2 의 나쁜 쪽(truncated) 하나여야 한다", got)
	}
}
