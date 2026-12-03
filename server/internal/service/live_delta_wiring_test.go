package service

import (
	"reflect"
	"testing"

	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
)

// TestLiveSessionsOfCarriesTheCardAxes 는 LiveSessionsOf 가 카드의 규모(View.PathDelta) · 대화 id · 같은 일의 갈래 표지 재료
// (ClaimRefs)를 judge.LiveSession 으로 옮기는지 잰다.
//
// ★ 이 변환은 pick · amend(liveOverlapSessions) · board 꼬리(mcpsrv.toolBoard) · 턴 끝 처방이 모두 쓰는 하나다. 앞 판은 같은 변환이 두
// 벌(service.liveFor · mcpsrv.liveOf)이라 한쪽만 고치면 board 와 pick 의 꼬리가 갈렸다. 한 칸이라도 빠지면 그 축이 모든 표면에서 함께
// 죽는다 - 이 시험이 칸마다 잠근다(규모의 「못 읽었다」는 0 이 아니라 키 부재다).
func TestLiveSessionsOfCarriesTheCardAxes(t *testing.T) {
	refs := []model.ClaimRef{{Item: model.ItemRef{Project: "p", Item: "C"}, Parent: &model.ItemRef{Project: "p", Item: "P"}}}
	c := SessionCard{
		View: model.SessionView{
			Session:   model.Session{ID: "s1", Label: "세션1", CCSessionID: "cc-1"},
			Paths:     []string{"a.go", "b.go"},
			PathDelta: map[string]model.LineDelta{"a.go": {Added: 47, Removed: 1}},
		},
		ClaimRefs: refs,
	}

	got := LiveSessionsOf([]SessionCard{c}, nil)
	if len(got) != 1 {
		t.Fatalf("%d건, 원하는 것 1건", len(got))
	}
	if d, ok := got[0].Delta["a.go"]; !ok || d.Added != 47 || d.Removed != 1 {
		t.Fatalf("규모가 안 옮겨졌다: %+v", got[0].Delta)
	}
	if _, ok := got[0].Delta["b.go"]; ok {
		t.Fatalf("못 잰 경로에 규모 키를 만들어 냈다 — 0 과 '못 읽었다'가 섞였다")
	}
	if got[0].CCSessionID != "cc-1" || got[0].Label != "세션1" {
		t.Fatalf("대화 id · 꼬리표가 안 옮겨졌다: %+v", got[0])
	}
	if !reflect.DeepEqual(got[0].Claims, refs) {
		t.Fatalf("표지 재료(ClaimRefs)가 안 옮겨졌다: %+v", got[0].Claims)
	}
}

// 형제 프로젝트의 세션이 겹침 목록에 **들어가고**, 자기 레포 카드 뒤에 선다.
//
// ★ 이것이 없으면 워크스페이스에서 같은 파일을 두 레포 좌표에서 만지는 겹침이 원리적으로 안 보인다 — 좌표계가 달라서지 안 겹쳐서가
// 아니다. 서버가 이미 이 프로젝트의 좌표로 옮겨 실으므로, 이 변환이 하는 일은 **버리지 않는 것** 하나다.
func TestLiveSessionsOfIncludesSiblingSessions(t *testing.T) {
	got := LiveSessionsOf(
		[]SessionCard{{View: model.SessionView{Session: model.Session{ID: "mine"}, Paths: []string{"a.go"}}}},
		[]judge.LiveSession{{ID: "sib", Label: "형제", Paths: []string{"b.go"}}})
	if len(got) != 2 || got[0].ID != "mine" || got[1].ID != "sib" {
		t.Fatalf("자기 1 + 형제 1, 자기 카드가 먼저여야 한다: %+v", got)
	}
}
