package mcpsrv

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"unicode"

	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/service"
	"github.com/kweiza/flightdeck/internal/store"
)

// pick(take: true)는 다른 갈래보다 먼저 걸러진다: 항목 없는 take 는 추천으로, leave 와 함께 온 take 는 반납으로, steal_reason · item_ids 와
// 함께 온 take 는 회수 거절 · 묶음으로 내려가지 않고 백엔드 호출 0 으로 거절된다(문구 judge.TakeOneItem 하나). 항목 하나를 지목한 take 만
// 넘겨받기(Take)를 그 호출의 (카드, cc) 로 부른다 - 선점(Pick)은 부르지 않는다.
func TestPickTakeIsFilteredBeforeEveryOtherBranch(t *testing.T) {
	s, rb, svc, repo := newFollowServer(t, nil)
	addItems(t, svc, s, repo, "t1", "t2")
	if body, isErr := callTool(t, s, "pick", map[string]any{"item_id": "t1"}); isErr {
		t.Fatalf("pick: %s", body)
	}
	card := cardOfCC(t, svc, s, "cc-env")
	rb.take()
	for _, args := range []map[string]any{
		{"take": true},
		{"take": true, "leave": "놓는다"},
		{"take": true, "leave": "놓는다", "item_id": "t1"},
		{"take": true, "steal_reason": "가져온다", "item_id": "t2"},
		{"take": true, "item_ids": []string{"t2"}},
		{"take": true, "item_id": "t2", "item_ids": []string{"t2"}},
		{"take": true, "item_id": "t2", "workspace": true},
	} {
		body, isErr := callTool(t, s, "pick", args)
		if !isErr || !strings.Contains(body, judge.TakeOneItem) {
			t.Errorf("%v: take 거절이 아니다(isErr %v):\n%s", args, isErr, body)
		}
		if _, _, writes := rb.take(); len(writes) != 0 {
			t.Errorf("%v: 거절된 take 가 백엔드를 불렀다: %v", args, writes)
		}
	}
	_, _ = callTool(t, s, "pick", map[string]any{"take": true, "item_id": "t2"})
	if _, _, writes := rb.take(); len(writes) != 1 || writes[0] != "take "+card+" cc-env" {
		t.Fatalf("항목 하나의 take 가 넘겨받기 한 번이 아니다: %v", writes)
	}
	// 회수 사유 거절은 넘겨받기 길을 말한다.
	if body, _ := callTool(t, s, "pick", map[string]any{"steal_reason": "가져온다", "item_id": "t2"}); !strings.Contains(body, "take: true") {
		t.Fatalf("steal_reason 거절에 넘겨받기 한 줄이 없다:\n%s", body)
	}
}

// 넘겨받은 카드 줄은 기기가 신고한 글(워크트리 이름)의 제어 문자를 걷어 한 줄로 낸다 - 터미널 제어열(ESC · CR)이 그대로 나가지 않는다.
func TestRenderTakenFromDropsControlCharacters(t *testing.T) {
	out := renderTakenFrom(service.TakenFrom{Card: "c\r1", Worktree: "wt\x1b[31m\rred\x7f", HolderCCTail: "ab\tcd", Lanes: []string{"l\n1"}})
	for _, r := range out[:len(out)-1] {
		if r != '\n' && unicode.IsControl(r) {
			t.Fatalf("제어 문자 %U 가 남았다: %q", r, out)
		}
	}
	if !strings.Contains(out, "워크트리 wt [31m red") {
		t.Fatalf("워크트리 이름을 걷어 낸 꼴: %q", out)
	}
}

// proofBackend 는 이 창의 넘겨받기 증명을 읽는 백엔드 흉내다(TakeProver): 증명은 그 순간의 방문 번호(visit)를 싣는다. 신호(BeatAs) 왕복이
// 걸리는 사이 창이 다른 대화를 거쳐 돌아왔다(R₁ → H → R₂)는 것을 신호마다 방문 번호를 올려 흉내 낸다. Take 는 받은 증명을 적어 둔다.
type proofBackend struct {
	*recBackend
	mu     sync.Mutex
	visit  int64
	why    string
	reads  []string // TakeProof 가 읽힌 cc
	gotWin []string // Take 가 받은 창 증표
	gotVis []int64  // Take 가 받은 방문 번호
}

func (p *proofBackend) TakeProof(cc string) TakeProof {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.reads = append(p.reads, cc)
	if p.why != "" {
		return TakeProof{Why: p.why}
	}
	return TakeProof{Window: store.LaunchWindow{Window: "w-proof", Cred: "fdw_proof"}, Visit: p.visit}
}

func (p *proofBackend) BeatAs(ctx context.Context, sessionID, cc string, kind model.SignalKind, paths []string) error {
	p.mu.Lock()
	p.visit++ // 신호 왕복 사이에 창의 지금 방문이 바뀌었다
	p.mu.Unlock()
	return p.recBackend.BeatAs(ctx, sessionID, cc, kind, paths)
}

func (p *proofBackend) Take(ctx context.Context, in service.TakeInput) (service.PickResult, error) {
	p.mu.Lock()
	p.gotWin, p.gotVis = append(p.gotWin, in.Window.Cred), append(p.gotVis, in.Visit)
	p.mu.Unlock()
	return service.PickResult{}, errors.New("흉내 - 보내지 않는다")
}

// MCP 넘겨받기는 방문 번호를 호출이 대화를 정한 자리(ensureSession 바로 뒤)에서 읽는다 - 신호 왕복 · 인자 관문 뒤 Take 에서 읽으면 그 사이
// 창이 R₁ → H → R₂ 로 돈 호출이 R₂ 의 번호를 싣고 서버의 늦은 요청 대조(stale_visit)를 지난다. 증명이 없으면(Why) 백엔드 Take 를 부르지
// 않고 그 까닭으로 거절한다. pick 아닌 도구는 증명을 읽지 않는다.
func TestMCPTakeReadsTheVisitWhereTheCallFixedItsConversation(t *testing.T) {
	svc, _ := newSvc(t)
	repo := newRepo(t)
	envs := fullEnv(repo)
	envs[EnvSessionID] = "cc-env"
	pb := &proofBackend{recBackend: &recBackend{Backend: svc}, visit: 7}
	s := New(pb, discard(), WithEnv(env(envs)), WithCwd(repo, nil), WithHostname("testhost", nil))
	addItems(t, svc, s, repo, "t1")
	_, _ = callTool(t, s, "board", map[string]any{})
	if len(pb.reads) != 0 {
		t.Fatalf("pick 아닌 도구가 증명을 읽었다: %v", pb.reads)
	}
	_, _ = callTool(t, s, "pick", map[string]any{"take": true, "item_id": "t1"})
	if len(pb.reads) != 1 || pb.reads[0] != "cc-env" || len(pb.gotVis) != 1 {
		t.Fatalf("증명 읽기 %v · Take %v", pb.reads, pb.gotVis)
	}
	if pb.gotVis[0] != 8 || pb.gotWin[0] != "fdw_proof" {
		t.Fatalf("Take 가 받은 방문 %d(증표 %q) - 신호 왕복 전(호출 시작)의 번호를 실어야 한다", pb.gotVis[0], pb.gotWin[0])
	}
	pb.why = "증표 파일 없음"
	body, isErr := callTool(t, s, "pick", map[string]any{"take": true, "item_id": "t1"})
	if !isErr || !strings.Contains(body, "이 창을 증명할 증표가 없다(증표 파일 없음)") || len(pb.gotVis) != 1 {
		t.Fatalf("증명 없는 take(isErr %v, Take %v):\n%s", isErr, pb.gotVis, body)
	}
}
