package mcpsrv

import (
	"slices"
	"strings"
	"testing"

	"github.com/kweiza/flightdeck/internal/model"
)

// prevToolArgs 는 add.parent 앞 판(0.70.0)의 도구 최상위 인자 전부다. 이 카드가 더하는 MCP 파라미터는 정확히 하나(add.parent)다 -
// 지금 스키마에서 뽑은 집합이 이것 + add.parent 와 같아야 한다(새 인자가 몰래 늘거나 옛 인자가 빠지면 빨갛다).
var prevToolArgs = []string{"add.after", "add.body", "add.id", "add.labels", "add.paths", "add.project", "add.title",
	"alloc.counter_name", "amend.body", "amend.item_id", "amend.paths", "amend.project", "amend.reason", "amend.title",
	"board.detail", "board.project", "board.workspace", "finish.body", "finish.close_reason", "finish.followups",
	"finish.item_id", "finish.outcome", "finish.project", "finish.title", "label.add", "label.item_id", "label.project",
	"label.rm", "land.detail", "land.leave", "land.project", "land.release", "land.resources", "land.result", "note.body",
	"note.item_id", "note.item_project", "note.kind", "note.supersedes", "note.title", "pick.item_id", "pick.item_ids",
	"pick.leave", "pick.project", "pick.steal_reason", "pick.workspace", "show.item_id", "show.project"}

// cardToolArgs 는 카드 규약 판이 더한 최상위 인자다 - 결정 · 규약 줄 칸(finish 는 후속 객체 안이라 최상위에 없다).
var cardToolArgs = []string{"add.decision", "add.lines", "amend.decision", "amend.lines"}

// takeToolArgs 는 넘겨받기 판이 더한 최상위 인자다 - 새 도구 없이 pick 의 인자 하나(도구 수는 그대로).
var takeToolArgs = []string{"pick.take"}

func TestAddGainsExactlyOneParameterParent(t *testing.T) {
	var got []string
	var parent map[string]any
	for _, tl := range Tools() {
		props, _ := tl.InputSchema["properties"].(map[string]any)
		for k, v := range props {
			got = append(got, tl.Name+"."+k)
			if tl.Name == "add" && k == "parent" {
				parent, _ = v.(map[string]any)
			}
		}
	}
	slices.Sort(got)
	want := slices.Sorted(slices.Values(append(append(append(slices.Clone(prevToolArgs), "add.parent"), cardToolArgs...), takeToolArgs...)))
	if !slices.Equal(got, want) {
		t.Fatalf("도구 인자 집합이 앞 판 + add.parent 가 아니다:\n got %q\nwant %q", got, want)
	}
	// parent 는 after 원소와 같은 낱말의 닫힌 객체다: item 필수, project 선택, 그 밖 칸은 거절.
	props, _ := parent["properties"].(map[string]any)
	if parent["type"] != "object" || parent["additionalProperties"] != false || len(props) != 2 || props["item"] == nil ||
		props["project"] == nil || !slices.Equal(parent["required"].([]string), []string{"item"}) {
		t.Fatalf("add.parent 스키마: %#v", parent)
	}
}

// add(parent) 는 같은 서비스 판정을 지난다: 자식을 부모로 고르면 그 뿌리 밑으로 펴지고 응답이 그것을 말한다. 없는 부모는 코드를 실은
// 거절이고 카드를 만들지 않는다.
func TestAddParentOverMCPFlattensAndRefuses(t *testing.T) {
	repo := newRepo(t)
	svc, _ := newSvc(t)
	srv := newServer(t, svc, repo, fullEnv(repo))
	text := func(args map[string]any) (string, bool) {
		t.Helper()
		frames := serve(t, srv, call("add", args))
		return toolText(t, frames[0])
	}
	if body, isErr := text(map[string]any{"id": "root", "title": "t", "body": "b"}); isErr {
		t.Fatalf("root: %s", body)
	}
	if body, isErr := text(map[string]any{"id": "mid", "title": "t", "body": "b", "parent": map[string]any{"item": "root"}}); isErr ||
		!strings.Contains(body, "부모: root") || strings.Contains(body, "폈다") {
		t.Fatalf("mid: %s", body)
	}
	body, isErr := text(map[string]any{"id": "leaf", "title": "t", "body": "b", "parent": map[string]any{"item": "mid"}})
	if isErr || !strings.Contains(body, "부모: root") || !strings.Contains(body, "고른 부모 mid") || !strings.Contains(body, "폈다") {
		t.Fatalf("leaf(펴짐): %s", body)
	}
	body, isErr = text(map[string]any{"id": "orphan", "title": "t", "body": "b", "parent": map[string]any{"item": "nope"}})
	if !isErr || !strings.Contains(body, "parent_missing") {
		t.Fatalf("없는 부모: %v %s", isErr, body)
	}
	// 모르는 칸 · item 없는 parent 는 스키마가 막는다(옛 판처럼 조용히 무시하지 않는다).
	body, isErr = text(map[string]any{"id": "bad", "title": "t", "body": "b", "parent": map[string]any{"item": "root", "x": 1}})
	if !isErr {
		t.Fatalf("parent 의 모르는 칸을 받았다: %s", body)
	}
}

// 부모를 실어 보냈는데 응답 카드에 부모가 없으면(옛 서버가 칸을 버렸다) 「부모 미확인 · 카드는 생겼다 · 다시 부르지 마라 · 재조회」다.
// 재조회 명령은 카드가 지금 프로젝트(home)와 다른 프로젝트에 생겼을 때만 --project 를 싣는다. 부모를 안 실었거나 부모가 실렸으면 빈 글이다.
func TestParentUnconfirmedLine(t *testing.T) {
	req := &model.ItemRef{Project: "p", Item: "mom"}
	got := ParentUnconfirmedLine("p", req, model.Item{Project: "p", ID: "kid"})
	for _, want := range []string{"부모 미확인", "카드 kid 는 만들어졌다", "다시 부르지 마라", "부모(mom)는 확인하지 못했다", "`fd show 'kid'`"} {
		if !strings.Contains(got, want) {
			t.Fatalf("미확인 줄에 %q 가 없다: %q", want, got)
		}
	}
	if got := ParentUnconfirmedLine("p", req, model.Item{Project: "q", ID: "kid"}); !strings.Contains(got, "`fd show 'kid' --project 'q'`") {
		t.Fatalf("다른 프로젝트 카드의 재조회 명령: %q", got)
	}
	if got := ParentUnconfirmedLine("p", nil, model.Item{ID: "kid"}); got != "" {
		t.Fatalf("부모 없는 등록: %q", got)
	}
	if got := ParentUnconfirmedLine("p", req, model.Item{ID: "kid", Parent: req}); got != "" {
		t.Fatalf("부모 실린 응답: %q", got)
	}
}
