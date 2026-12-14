package mcpsrv

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/lang"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/service"
)

// 이 파일은 MCP 가 매 도구 호출마다 이 창의 대화(WithConversation - 진입점이 대화 비콘을 읽어 준다)를 따라가, 그 호출의 (카드, cc) 한 쌍을
// 시작 때 확정하고 신호 · 쓰기가 그 쌍을 그대로 싣는지 잰다. 비콘 파일은 진입점(cmd/fd)의 일이라 여기서는 읽기 함수를 주입한다 - 그래서
// 모든 플랫폼에서 돈다.

// convProbe 는 이 창의 대화 읽기 흉내다. 읽힌 횟수를 센다(한 호출 = 한 번 읽기).
type convProbe struct {
	mu    sync.Mutex
	cc    string
	ok    bool
	reads int
}

func (c *convProbe) set(cc string, ok bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.cc, c.ok = cc, ok
}

func (c *convProbe) read() (string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.reads++
	return c.cc, c.ok
}

func (c *convProbe) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.reads
}

// recBackend 는 실제 서비스 앞에서 열기 · 신호 · 쓰기의 (카드, cc) 를 받아 두고, 정한 cc 의 열기를 실패시킨다.
type recBackend struct {
	Backend
	mu      sync.Mutex
	opens   []string // OpenSession 의 cc
	beats   []string // Beat 의 카드
	beatCCs []string // Beat 가 실은 대화(호출이 확정한 cc)
	writes  []string // "동사 카드 cc"
	failCC  string   // 이 cc 로 여는 것은 failErr 로 실패한다
	failErr error
	failRes *service.SessionResult // 실패와 함께 낼 값(캐시 흉내) - nil 이면 빈 값
}

func (r *recBackend) OpenSession(ctx context.Context, in service.OpenSessionInput) (service.SessionResult, error) {
	r.mu.Lock()
	r.opens = append(r.opens, in.CCSessionID)
	fail, ferr, fres := r.failCC != "" && in.CCSessionID == r.failCC, r.failErr, r.failRes
	r.mu.Unlock()
	if fail {
		if fres != nil {
			return *fres, ferr
		}
		return service.SessionResult{}, ferr
	}
	return r.Backend.OpenSession(ctx, in)
}

func (r *recBackend) BeatAs(ctx context.Context, sessionID, cc string, kind model.SignalKind, paths []string) error {
	r.mu.Lock()
	r.beats = append(r.beats, sessionID)
	r.beatCCs = append(r.beatCCs, cc)
	r.mu.Unlock()
	return r.Backend.BeatAs(ctx, sessionID, cc, kind, paths)
}

func (r *recBackend) wrote(verb, session, cc string) {
	r.mu.Lock()
	r.writes = append(r.writes, verb+" "+session+" "+cc)
	r.mu.Unlock()
}

func (r *recBackend) Pick(ctx context.Context, in service.PickInput) (service.PickResult, error) {
	r.wrote("pick", in.SessionID, in.SessionCC)
	return r.Backend.Pick(ctx, in)
}

func (r *recBackend) Finish(ctx context.Context, in service.FinishInput) (service.FinishResult, error) {
	r.wrote("finish", in.SessionID, in.SessionCC)
	return r.Backend.Finish(ctx, in)
}

func (r *recBackend) SetLabels(ctx context.Context, in service.LabelInput) (service.LabelResult, error) {
	r.wrote("label", in.SessionID, in.SessionCC)
	return r.Backend.SetLabels(ctx, in)
}

func (r *recBackend) LeaveClaim(ctx context.Context, in service.LeaveInput) (service.ClaimLeaveResult, error) {
	r.wrote("leave", in.SessionID, in.SessionCC)
	return r.Backend.LeaveClaim(ctx, in)
}

func (r *recBackend) Take(ctx context.Context, in service.TakeInput) (service.PickResult, error) {
	r.wrote("take", in.SessionID, in.SessionCC)
	return r.Backend.Take(ctx, in)
}

func (r *recBackend) take() (opens, beats, writes []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	opens, beats, writes = r.opens, r.beats, r.writes
	r.opens, r.beats, r.writes, r.beatCCs = nil, nil, nil, nil
	return
}

// newFollowServer 는 기동 환경 cc 가 cc-env 인 온전한 정체의 서버다. 대화 읽기는 conv 다.
// conv 가 nil 이면 따라가기 함수를 안 준다. opts 는 덧붙일 선택지다.
func newFollowServer(t *testing.T, conv *convProbe, opts ...Option) (*Server, *recBackend, *service.Service, string) {
	t.Helper()
	svc, _ := newSvc(t)
	repo := newRepo(t)
	envs := fullEnv(repo)
	envs[EnvSessionID] = "cc-env"
	rb := &recBackend{Backend: svc}
	all := []Option{WithEnv(env(envs)), WithCwd(repo, nil), WithHostname("testhost", nil)}
	if conv != nil {
		all = append(all, WithConversation(conv.read))
	}
	s := New(rb, discard(), append(all, opts...)...)
	if !s.canAttribute() {
		t.Fatalf("전제가 깨졌다 — 정체가 반쪽이다(%v)", s.id.MissingAxes())
	}
	return s, rb, svc, repo
}

// addItems 는 이 서버의 프로젝트에 항목을 등록한다(프로젝트 행은 씨앗 세션이 만든다).
func addItems(t *testing.T, svc *service.Service, s *Server, repo string, ids ...string) {
	t.Helper()
	ctx := context.Background()
	if _, err := svc.OpenSession(ctx, service.OpenSessionInput{
		Project: s.id.ProjectID, ProjectPath: repo, MachineID: "seed-machine", Hostname: "h",
		Worktree: repo, CCSessionID: "cc-seed",
	}); err != nil {
		t.Fatalf("씨앗 세션 열기 실패: %v", err)
	}
	for _, id := range ids {
		if _, err := svc.AddItem(ctx, service.AddItemInput{Project: s.id.ProjectID, ID: id, Title: id, Body: id + " 본문"}); err != nil {
			t.Fatalf("항목 %s 등록 실패: %v", id, err)
		}
	}
}

// cardOfCC 는 이 서버의 (기계 · 워크트리) 에서 cc 로 열린 카드 id 를 서비스에서 직접 읽는다(응답 문자열로 대조하면 순환이다).
func cardOfCC(t *testing.T, svc *service.Service, s *Server, cc string) string {
	t.Helper()
	view, err := svc.Board(context.Background(), s.id.ProjectID, service.BoardOptions{})
	if err != nil {
		t.Fatalf("보드 조회 실패: %v", err)
	}
	for _, c := range view.Sessions {
		v := c.View.Session
		if v.MachineID == s.id.MachineID && v.Worktree == s.id.Worktree && v.CCSessionID == cc {
			return v.ID
		}
	}
	t.Fatalf("cc %q 의 카드가 없다", cc)
	return ""
}

func callTool(t *testing.T, s *Server, name string, args map[string]any) (string, bool) {
	t.Helper()
	frames := serve(t, s, call(name, args))
	if len(frames) != 1 {
		t.Fatalf("%s 응답이 %d개다", name, len(frames))
	}
	return toolText(t, frames[0])
}

// ★ 본체: 비콘의 대화가 바뀌면 다음 호출이 새 대화의 카드를 열고, 그 호출의 신호와 쓰기가 새 (카드, cc) 를 싣는다. 같은 대화면 다시 열지
// 않는다. 비콘이 사라지면 지금 연 카드 그대로다(기동 cc 로 되돌아가지 않는다).
func TestEachCallFollowsTheConversation(t *testing.T) {
	conv := &convProbe{cc: "cc-a", ok: true}
	s, rb, svc, repo := newFollowServer(t, conv)
	addItems(t, svc, s, repo, "f1", "f2", "f3")

	// ① 첫 호출은 비콘의 대화로 연다 - 기동 환경 cc(cc-env)가 아니다.
	if body, isErr := callTool(t, s, "pick", map[string]any{"item_id": "f1"}); isErr {
		t.Fatalf("첫 pick 실패:\n%s", body)
	}
	cardA := cardOfCC(t, svc, s, "cc-a")
	opens, beats, writes := rb.take()
	if strings.Join(opens, ",") != "cc-a" || strings.Join(beats, ",") != cardA || strings.Join(writes, ",") != "pick "+cardA+" cc-a" {
		t.Fatalf("첫 호출: 열기 %v 신호 %v 쓰기 %v - 열기 [cc-a] · 신호 [%s] · 쓰기 [pick %s cc-a] 여야 한다", opens, beats, writes, cardA, cardA)
	}

	// ② 같은 대화면 열지 않는다(매 호출 git 파생을 다시 돌리지 않는다).
	if body, isErr := callTool(t, s, "label", map[string]any{"item_id": "f1", "add": []string{"x"}}); isErr {
		t.Fatalf("label 실패:\n%s", body)
	}
	opens, beats, writes = rb.take()
	if len(opens) != 0 || strings.Join(beats, ",") != cardA || strings.Join(writes, ",") != "label "+cardA+" cc-a" {
		t.Fatalf("같은 대화: 열기 %v 신호 %v 쓰기 %v - 열기 0 · 옛 쌍 그대로여야 한다", opens, beats, writes)
	}

	// ③ /clear 흉내: 비콘이 새 대화를 적었다. 다음 호출이 새 카드를 열고 신호 · 쓰기가 새 쌍이다.
	conv.set("cc-b", true)
	body, isErr := callTool(t, s, "pick", map[string]any{"item_id": "f2"})
	if isErr {
		t.Fatalf("대화가 바뀐 뒤 pick 실패:\n%s", body)
	}
	cardB := cardOfCC(t, svc, s, "cc-b")
	if cardB == cardA {
		t.Fatalf("새 대화가 옛 카드 %s 를 그대로 쓴다", cardA)
	}
	opens, beats, writes = rb.take()
	if strings.Join(opens, ",") != "cc-b" || strings.Join(beats, ",") != cardB || strings.Join(writes, ",") != "pick "+cardB+" cc-b" {
		t.Fatalf("바뀐 대화: 열기 %v 신호 %v 쓰기 %v - 열기 [cc-b] · 신호 [%s] · 쓰기 [pick %s cc-b] 여야 한다", opens, beats, writes, cardB, cardB)
	}
	if !strings.Contains(body, convMovedLine(cardA, cardB)) {
		t.Errorf("카드를 옮긴 첫 호출이 그 사실을 말하지 않는다:\n%s", body)
	}

	// ④ 비콘이 사라졌다(못 읽음). 지금 연 카드(cc-b) 그대로다 - 기동 cc 로 되돌아가지 않는다. 옮김 줄도 다시 안 낸다.
	conv.set("", false)
	body, isErr = callTool(t, s, "pick", map[string]any{"item_id": "f3"})
	if isErr {
		t.Fatalf("비콘 없는 pick 실패:\n%s", body)
	}
	opens, beats, writes = rb.take()
	if len(opens) != 0 || strings.Join(beats, ",") != cardB || strings.Join(writes, ",") != "pick "+cardB+" cc-b" {
		t.Fatalf("비콘 없음: 열기 %v 신호 %v 쓰기 %v - 열기 0 · 지금 쌍(cc-b) 그대로여야 한다", opens, beats, writes)
	}
	if strings.Contains(body, "MCP 도 새 대화의 카드") {
		t.Errorf("옮기지 않은 호출이 옮김 줄을 낸다:\n%s", body)
	}

	// ⑤ 옛 대화로 돌아가는 재개도 같은 규칙이다 - 비콘이 cc-a 면 cc-a 의 카드(같은 3중키라 같은 카드)로 옮긴다.
	conv.set("cc-a", true)
	if body, isErr := callTool(t, s, "pick", map[string]any{"leave": "놓는다", "item_id": "f1"}); isErr {
		t.Fatalf("재개 뒤 leave 실패:\n%s", body)
	}
	opens, beats, writes = rb.take()
	if strings.Join(opens, ",") != "cc-a" || strings.Join(beats, ",") != cardA || strings.Join(writes, ",") != "leave "+cardA+" cc-a" {
		t.Fatalf("재개: 열기 %v 신호 %v 쓰기 %v", opens, beats, writes)
	}
}

// ★ 한 호출은 대화를 **한 번** 읽는다 - 확정한 쌍을 쓰기까지 들고 간다(호출 도중 비콘이 바뀌어도 그 호출의 쓰기는 시작 때 쌍이다).
func TestOneCallReadsTheConversationOnce(t *testing.T) {
	conv := &convProbe{cc: "cc-a", ok: true}
	s, rb, svc, repo := newFollowServer(t, conv)
	addItems(t, svc, s, repo, "o1")
	for i, args := range []struct {
		name string
		args map[string]any
	}{{"board", map[string]any{}}, {"pick", map[string]any{"item_id": "o1"}}, {"finish", map[string]any{"item_id": "o1", "outcome": "dropped", "body": "끝", "close_reason": "시험"}}} {
		before := conv.count()
		_, _ = callTool(t, s, args.name, args.args)
		if got := conv.count() - before; got != 1 {
			t.Errorf("%d번째 호출(%s)이 대화를 %d번 읽었다 - 한 번이어야 한다", i+1, args.name, got)
		}
	}
	_, _, writes := rb.take()
	card := cardOfCC(t, svc, s, "cc-a")
	for _, w := range writes {
		if w != "pick "+card+" cc-a" && w != "finish "+card+" cc-a" {
			t.Errorf("쓰기 %q 가 시작 때 쌍(%s, cc-a)이 아니다", w, card)
		}
	}
	if len(writes) != 2 {
		t.Errorf("쓰기 %v - pick · finish 둘이어야 한다", writes)
	}
}

// ★ 대화가 바뀐 것을 확인했는데 새 카드 열기가 실패하면 그 호출은 **옛 카드로 쓰지 않는다** - 신호 0 · 쓰기 0. 미도달 캐시가 다른 대화의
// 카드면 그것도 실패다. 새 cc 의 캐시는 쓴다. 다음 호출(열기가 되면)이 새 카드로 간다.
func TestConversationSwitchFailureWritesNothing(t *testing.T) {
	conv := &convProbe{cc: "cc-a", ok: true}
	s, rb, svc, repo := newFollowServer(t, conv)
	addItems(t, svc, s, repo, "s1", "s2")
	if body, isErr := callTool(t, s, "board", map[string]any{}); isErr {
		t.Fatalf("첫 board 실패:\n%s", body)
	}
	cardA := cardOfCC(t, svc, s, "cc-a")
	rb.take()

	conv.set("cc-b", true)
	for _, tc := range []struct {
		name string
		err  error
		res  *service.SessionResult
	}{
		{"서버 거절", errors.New("서버가 열기를 거절했다"), nil},
		{"미도달 캐시 없음", &Degraded{What: "session open", Mode: DegradedRefuse, Reason: "캐시 없음"}, nil},
		{"옛 대화의 캐시", &Degraded{What: "session open", Mode: DegradedCache, Reason: "캐시"},
			&service.SessionResult{Session: model.Session{ID: cardA, CCSessionID: "cc-a", Worktree: s.id.Worktree, MachineID: s.id.MachineID}}},
		// 캐시 자리는 cc 하나로 열쇠를 지어 훅(페이로드의 워크트리)과 같이 쓴다 - 같은 대화라도 다른 워크트리 · 다른 기계 · cc 없는 캐시 카드는
		// 이 호출의 카드가 아니다.
		{"다른 워크트리의 같은 대화 캐시", &Degraded{What: "session open", Mode: DegradedCache, Reason: "캐시"},
			&service.SessionResult{Session: model.Session{ID: "cached-wt", CCSessionID: "cc-b", Worktree: s.id.Worktree + "-other", MachineID: s.id.MachineID}}},
		{"다른 기계의 같은 대화 캐시", &Degraded{What: "session open", Mode: DegradedCache, Reason: "캐시"},
			&service.SessionResult{Session: model.Session{ID: "cached-m", CCSessionID: "cc-b", Worktree: s.id.Worktree, MachineID: "other-machine"}}},
		{"cc 없는 캐시", &Degraded{What: "session open", Mode: DegradedCache, Reason: "캐시"},
			&service.SessionResult{Session: model.Session{ID: "cached-e", Worktree: s.id.Worktree, MachineID: s.id.MachineID}}},
	} {
		rb.mu.Lock()
		rb.failCC, rb.failErr, rb.failRes = "cc-b", tc.err, tc.res
		rb.mu.Unlock()
		body, isErr := callTool(t, s, "pick", map[string]any{"item_id": "s1"})
		opens, beats, writes := rb.take()
		if !isErr {
			t.Errorf("%s: 새 카드를 못 열었는데 성공으로 냈다:\n%s", tc.name, body)
		}
		if strings.Join(opens, ",") != "cc-b" || len(beats) != 0 || len(writes) != 0 {
			t.Errorf("%s: 열기 %v 신호 %v 쓰기 %v - 열기 [cc-b] · 신호 0 · 쓰기 0 이어야 한다(옛 카드 %s 로 쓰면 안 된다)", tc.name, opens, beats, writes, cardA)
		}
		if !strings.Contains(body, "옛 대화 cc-a 의 카드로는 쓰지 않는다") {
			t.Errorf("%s: 응답이 옛 카드로 안 썼다는 사실을 말하지 않는다:\n%s", tc.name, body)
		}
	}

	// 새 cc 의 캐시는 쓴다(열화 갈래) - 그 호출의 쌍은 캐시 카드와 새 cc 다.
	rb.mu.Lock()
	rb.failErr = &Degraded{What: "session open", Mode: DegradedCache, Reason: "캐시"}
	rb.failRes = &service.SessionResult{Session: model.Session{ID: "cached-b", CCSessionID: "cc-b", Worktree: s.id.Worktree, MachineID: s.id.MachineID}}
	rb.mu.Unlock()
	if body, isErr := callTool(t, s, "board", map[string]any{}); isErr {
		t.Fatalf("새 cc 캐시로 board 실패:\n%s", body)
	}
	opens, beats, _ := rb.take()
	if strings.Join(opens, ",") != "cc-b" || strings.Join(beats, ",") != "cached-b" {
		t.Fatalf("새 cc 캐시: 열기 %v 신호 %v - 열기 [cc-b] · 신호 [cached-b] 여야 한다", opens, beats)
	}
}

// ★ 확인한 새 대화의 열기가 실패한 뒤 다음 호출이 비콘을 못 읽어도(비콘 없음) 옛 카드로 돌아가지 않는다 - 그 새 대화를 다시 열려 하고, 또
// 실패하면 신호 0 · 쓰기 0 이다. 그 카드를 열면 풀린다. 유효한 비콘이 옛 대화를 다시 보여 주면(사람이 그 대화로 돌아왔다) 옛 카드로 간다.
func TestSwitchingConversationSurvivesAMissingBeacon(t *testing.T) {
	conv := &convProbe{cc: "cc-a", ok: true}
	s, rb, svc, repo := newFollowServer(t, conv)
	addItems(t, svc, s, repo, "s1")
	if body, isErr := callTool(t, s, "board", map[string]any{}); isErr {
		t.Fatalf("첫 board 실패:\n%s", body)
	}
	cardA := cardOfCC(t, svc, s, "cc-a")
	rb.take()
	rb.mu.Lock()
	rb.failCC, rb.failErr = "cc-b", errors.New("서버가 열기를 거절했다")
	rb.mu.Unlock()
	conv.set("cc-b", true)
	if _, isErr := callTool(t, s, "pick", map[string]any{"item_id": "s1"}); !isErr {
		t.Fatal("새 카드를 못 열었는데 성공으로 냈다")
	}
	rb.take()

	conv.set("", false) // 다음 호출은 비콘을 못 읽는다
	body, isErr := callTool(t, s, "pick", map[string]any{"item_id": "s1"})
	opens, beats, writes := rb.take()
	if !isErr || strings.Join(opens, ",") != "cc-b" || len(beats) != 0 || len(writes) != 0 {
		t.Fatalf("비콘 없는 다음 호출: 실패 %v 열기 %v 신호 %v 쓰기 %v - 새 대화 cc-b 를 다시 열려 하고 옛 카드 %s 로 쓰면 안 된다:\n%s",
			isErr, opens, beats, writes, cardA, body)
	}

	rb.mu.Lock()
	rb.failCC = "" // 이제 열린다
	rb.mu.Unlock()
	if body, isErr := callTool(t, s, "board", map[string]any{}); isErr {
		t.Fatalf("열기가 되는 호출 실패:\n%s", body)
	}
	rb.mu.Lock()
	beatCCs := rb.beatCCs
	rb.mu.Unlock()
	opens, beats, _ = rb.take()
	cardB := cardOfCC(t, svc, s, "cc-b")
	if strings.Join(opens, ",") != "cc-b" || strings.Join(beats, ",") != cardB || strings.Join(beatCCs, ",") != "cc-b" {
		t.Fatalf("열기가 된 호출: 열기 %v 신호 %v(대화 %v) - 새 카드 %s · 대화 cc-b 여야 한다", opens, beats, beatCCs, cardB)
	}
	if callTool(t, s, "board", map[string]any{}); len(rb.opens) != 0 {
		t.Fatalf("연 뒤의 비콘 없는 호출이 다시 열었다: %v", rb.opens)
	}
	rb.take()

	// 다시: 전환 실패 뒤 유효한 비콘이 옛 대화(cc-b)를 보여 주면 그 카드로 간다.
	rb.mu.Lock()
	rb.failCC, rb.failErr = "cc-c", errors.New("서버가 열기를 거절했다")
	rb.mu.Unlock()
	conv.set("cc-c", true)
	callTool(t, s, "board", map[string]any{})
	rb.take()
	conv.set("cc-b", true)
	if body, isErr := callTool(t, s, "board", map[string]any{}); isErr {
		t.Fatalf("옛 대화로 돌아온 호출 실패:\n%s", body)
	}
	if _, beats, _ := rb.take(); strings.Join(beats, ",") != cardB {
		t.Fatalf("옛 대화로 돌아온 호출의 신호 %v - 카드 %s 여야 한다", beats, cardB)
	}
	// 유효한 비콘이 전환을 풀었으니 다음 비콘 없는 호출은 cc-c 를 다시 열려 하지 않고 지금 카드로 간다.
	conv.set("", false)
	if body, isErr := callTool(t, s, "board", map[string]any{}); isErr {
		t.Fatalf("풀린 뒤 비콘 없는 호출 실패:\n%s", body)
	}
	if opens, beats, _ := rb.take(); len(opens) != 0 || strings.Join(beats, ",") != cardB {
		t.Fatalf("풀린 뒤 비콘 없는 호출: 열기 %v 신호 %v - 열기 0 · 카드 %s 여야 한다", opens, beats, cardB)
	}
}

// ── 대화를 따라간 뒤의 표류 판정(옛 창 비콘 cc 우선 시험을 대화 비콘으로 옮겼다 - 모든 플랫폼에서 돈다) ──

// ★★ 대화를 따라간 **뒤에는 보드가 조용해야 한다.** 비콘의 cc 와 기동 환경 cc 가 갈리는 것은 /clear 한 번이면 생기는 정상 상태다 - 표류
// 판정을 환경 cc 로 하면 방금 새 cc 로 연 자기 카드를 자기 쌍둥이로 고발한다.
func TestBoardIsSilentAfterFollowingTheConversation(t *testing.T) {
	conv := &convProbe{cc: "cc-fresh", ok: true}
	s, _, svc, repo := newFollowServer(t, conv)
	body, isErr := callTool(t, s, "board", map[string]any{})
	if isErr {
		t.Fatalf("board 실패:\n%s", body)
	}
	cardOfCC(t, svc, s, "cc-fresh") // 전제: 카드를 대화 비콘의 cc 로 열었다
	if n := len(cardsInWorktree(t, svc, s.id.ProjectID, repo)); n != 1 {
		t.Fatalf("전제가 깨졌다 — 카드가 %d장이다", n)
	}
	if strings.Contains(body, "cc_session_id 가 갈린") || strings.Contains(body, "cc-env") {
		t.Errorf("따라간 뒤 보드가 자기 카드를 표류로 고발한다 — 판정을 기동 환경 cc 로 하고 있다:\n%s", body)
	}
}

// ★ 그래도 **진짜 다른 창**은 계속 이름으로 말한다. 내가 든 값은 따라간 cc 다.
func TestBoardStillNamesAnotherWindowAfterFollowing(t *testing.T) {
	conv := &convProbe{cc: "cc-fresh", ok: true}
	s, _, svc, repo := newFollowServer(t, conv)
	if _, err := svc.OpenSession(context.Background(), service.OpenSessionInput{
		Project: s.id.ProjectID, ProjectPath: repo,
		MachineID: "testhost", Hostname: "testhost", Worktree: repo,
		CCSessionID: "cc-another-window",
	}); err != nil {
		t.Fatalf("전제 구성 실패 — 다른 창의 카드를 못 만들었다: %v", err)
	}
	body, isErr := callTool(t, s, "board", map[string]any{})
	if isErr {
		t.Fatalf("board 실패:\n%s", body)
	}
	if n := len(cardsInWorktree(t, svc, s.id.ProjectID, repo)); n != 2 {
		t.Fatalf("전제가 깨졌다 — 카드가 %d장이다, 2장이어야 한다", n)
	}
	if !strings.Contains(body, "cc-another-window") {
		t.Errorf("다른 창의 카드를 이름으로 말하지 않는다:\n%s", body)
	}
	if !strings.Contains(body, "cc-fresh") || strings.Contains(body, "cc-env") {
		t.Errorf("내가 든 값을 기동 환경 cc 로 말한다 — 따라간 cc(cc-fresh)여야 한다:\n%s", body)
	}
	if !strings.Contains(body, "1건 더 있다") {
		t.Errorf("표류 건수가 1건이 아니다 — 자기 카드까지 세고 있다:\n%s", body)
	}
}

// cardsInWorktree 는 이 워크트리의 카드를 **서비스에서 직접** 센다(응답 문자열로 세면 지금 시험하는 렌더가 전제까지 통과시킨다).
func cardsInWorktree(t *testing.T, svc *service.Service, project, worktree string) []string {
	t.Helper()
	view, err := svc.Board(context.Background(), project, service.BoardOptions{})
	if err != nil {
		t.Fatalf("보드 조회 실패: %v", err)
	}
	var out []string
	for _, c := range view.Sessions {
		if c.View.Session.Worktree == worktree {
			out = append(out, c.View.Session.ID+"/"+c.View.Session.CCSessionID)
		}
	}
	return out
}

// ★ /clear 뒤 선점을 든 채 남은 앞 대화의 카드는 정상 상태다 - 이 프로세스가 떠나 온 카드는 ⚠ 쌍둥이 배너에서 빼고 ⚠ 없는 한 줄로 따로
// 말한다(닫기가 거절될 `fd close` 를 권하지 않는다). 같은 워크트리의 진짜 다른 창은 그대로 ⚠ 로 센다.
func TestBoardNamesThePriorCardWithoutAWarning(t *testing.T) {
	conv := &convProbe{cc: "cc-a", ok: true}
	s, _, svc, repo := newFollowServer(t, conv)
	addItems(t, svc, s, repo, "q1")
	if body, isErr := callTool(t, s, "pick", map[string]any{"item_id": "q1"}); isErr {
		t.Fatalf("pick 실패:\n%s", body)
	}
	cardA := cardOfCC(t, svc, s, "cc-a")

	conv.set("cc-b", true) // /clear
	body, isErr := callTool(t, s, "board", map[string]any{})
	if isErr {
		t.Fatalf("board 실패:\n%s", body)
	}
	if cardB := cardOfCC(t, svc, s, "cc-b"); cardB == cardA {
		t.Fatalf("전제가 깨졌다 — 새 대화가 옛 카드 %s 를 쓴다", cardA)
	}
	if !strings.Contains(body, "이 창의 앞 대화(/clear · 재개 전) 카드: "+cardA+" - 선점 1건(q1)") {
		t.Errorf("앞 대화 카드를 따로 말하지 않는다:\n%s", body)
	}
	// 앞 대화 선점의 길은 사유를 단 회수이고, 칠 명령은 그 보드의 프로젝트를 싣는다(judge.PriorConversationClaimAdvice - 이 줄 전용).
	if !strings.Contains(body, judge.PriorConversationClaimAdvice(s.id.ProjectID, "")) || !strings.Contains(body, "--project "+s.id.ProjectID) {
		t.Errorf("앞 대화 카드 줄이 그 프로젝트를 실은 회수 글을 싣지 않는다:\n%s", body)
	}
	if strings.Contains(body, "cc_session_id 가 갈린") || strings.Contains(body, "fd close --session "+cardA) {
		t.Errorf("앞 대화 카드를 ⚠ 쌍둥이로 고발하거나 거절될 닫기를 권한다:\n%s", body)
	}

	// 진짜 다른 창은 그대로 ⚠ 로 센다(앞 카드는 그 수에 안 든다).
	if _, err := svc.OpenSession(context.Background(), service.OpenSessionInput{
		Project: s.id.ProjectID, ProjectPath: repo, MachineID: "testhost", Hostname: "testhost", Worktree: repo, CCSessionID: "cc-another-window",
	}); err != nil {
		t.Fatal(err)
	}
	body, _ = callTool(t, s, "board", map[string]any{})
	if !strings.Contains(body, "1건 더 있다") || !strings.Contains(body, "cc-another-window") || strings.Contains(body, "fd close --session "+cardA) {
		t.Errorf("다른 창 1건만 ⚠ 로 세야 한다(앞 카드 %s 제외):\n%s", cardA, body)
	}
}

// ★ 대화를 못 따라가는 것은 조용히 두지 않는다 - 기동 때부터 꺼졌으면(플랫폼 · 손잡이 · 좌표) 그 까닭을, 비콘을 못 읽었으면 진입점이 지은
// 까닭을 첫 호출 본문 끝에 **한 번만** 싣는다.
func TestFollowOffIsSaidOnce(t *testing.T) {
	t.Run("기동 때 꺼짐", func(t *testing.T) {
		s, _, _, _ := newFollowServer(t, nil, WithConversationOff("이 플랫폼은 못 잰다"))
		first, _ := callTool(t, s, "board", map[string]any{})
		if !strings.Contains(first, "이 MCP 는 이 창의 대화를 따라가지 못한다(이 플랫폼은 못 잰다)") {
			t.Errorf("첫 호출이 따라가기 없음을 말하지 않는다:\n%s", first)
		}
		if second, _ := callTool(t, s, "board", map[string]any{}); strings.Contains(second, "따라가지 못한다") {
			t.Errorf("둘째 호출이 또 말한다:\n%s", second)
		}
	})
	t.Run("비콘 못 읽음", func(t *testing.T) {
		// 한 번 못 읽은 것으로는 말하지 않는다(convMissQuorum) - 연달아 못 읽은 둘째 호출이 말하고, 그 뒤로는 말하지 않는다.
		conv := &convProbe{}
		asked := 0
		s, _, _, _ := newFollowServer(t, conv, WithConversationMiss(func() string { asked++; return "이 창 좌표의 비콘이 없다" }))
		if first, _ := callTool(t, s, "board", map[string]any{}); strings.Contains(first, "따라가지 못한다") {
			t.Errorf("한 번 못 읽은 첫 호출이 벌써 말한다:\n%s", first)
		}
		second, _ := callTool(t, s, "board", map[string]any{})
		if !strings.Contains(second, "따라가지 못한다(이 창 좌표의 비콘이 없다)") {
			t.Errorf("연달아 못 읽은 둘째 호출이 까닭을 말하지 않는다:\n%s", second)
		}
		third, _ := callTool(t, s, "board", map[string]any{})
		if strings.Contains(third, "따라가지 못한다") || asked != 1 {
			t.Errorf("까닭을 %d번 지었거나 셋째 호출이 또 말한다:\n%s", asked, third)
		}
	})
	t.Run("사이에 읽으면 셈이 처음부터다", func(t *testing.T) {
		conv := &convProbe{}
		s, _, _, _ := newFollowServer(t, conv, WithConversationMiss(func() string { return "이 창 좌표의 비콘이 없다" }))
		for i, ok := range []bool{false, true, false, true, false} {
			conv.set(map[bool]string{true: "cc-a"}[ok], ok)
			if body, _ := callTool(t, s, "board", map[string]any{}); strings.Contains(body, "따라가지 못한다") {
				t.Fatalf("%d번째 호출: 연달아 못 읽은 적이 없는데 말한다:\n%s", i+1, body)
			}
		}
	})
	t.Run("따라가면 말하지 않는다", func(t *testing.T) {
		s, _, _, _ := newFollowServer(t, &convProbe{cc: "cc-a", ok: true}, WithConversationMiss(func() string { return "말하면 안 된다" }))
		if body, _ := callTool(t, s, "board", map[string]any{}); strings.Contains(body, "따라가지 못한다") {
			t.Errorf("비콘을 읽었는데 따라가기 없음을 말한다:\n%s", body)
		}
	})
}

// ★ 응답 꼬리의 「다른 세션이 남긴 알림」은 이 호출이 시작 때 확정한 카드로 거른다(callSessionOf) - 내 카드가 남긴 물음은 내 꼬리에 안 뜬다.
func TestTailFiltersByTheCallsOwnCard(t *testing.T) {
	conv := &convProbe{cc: "cc-a", ok: true}
	s, _, _, _ := newFollowServer(t, conv)
	if body, isErr := callTool(t, s, "note", map[string]any{"kind": "ask", "title": "내가 남긴 물음 tq1", "body": "본문"}); isErr {
		t.Fatalf("note 실패:\n%s", body)
	}
	body, isErr := callTool(t, s, "note", map[string]any{"kind": "now", "title": "다른 기록", "body": "본문"})
	if isErr {
		t.Fatalf("둘째 note 실패:\n%s", body)
	}
	if strings.Contains(body, "내가 남긴 물음 tq1") {
		t.Errorf("내 카드가 남긴 물음이 내 꼬리에 미확인으로 뜬다:\n%s", body)
	}
}

// ★ 「대화를 못 따라간다」 한 줄은 **응답에 실은 때에만** 말한 것으로 친다 - 첫 호출의 세션 열기가 실패해도(기동 직후 서버 미도달은 흔하다)
// 그 오류 응답에 싣고, 그 뒤로는 다시 말하지 않는다. 열기 실패 갈래가 그 줄을 버리면 이 줄이 영영 사라진다.
func TestFollowNoteRidesAFailedFirstCall(t *testing.T) {
	s, rb, _, _ := newFollowServer(t, nil, WithConversationOff("이 플랫폼은 못 잰다"))
	rb.mu.Lock()
	rb.failCC, rb.failErr = "cc-env", errors.New("서버에 못 닿았다")
	rb.mu.Unlock()
	first, isErr := callTool(t, s, "board", map[string]any{})
	if !isErr || !strings.Contains(first, "따라가지 못한다(이 플랫폼은 못 잰다)") {
		t.Fatalf("열기가 실패한 첫 호출(오류 %v)이 따라가기 없음을 싣지 않는다:\n%s", isErr, first)
	}
	rb.mu.Lock()
	rb.failCC = ""
	rb.mu.Unlock()
	if second, _ := callTool(t, s, "board", map[string]any{}); strings.Contains(second, "따라가지 못한다") {
		t.Errorf("이미 실은 줄을 둘째 호출이 또 싣는다:\n%s", second)
	}
}

// deviceBackend 는 기기 토큰으로 붙은 서버 흉내다: 서버가 카드의 machine_id 를 요청의 값(로컬 machine-id - local)이 아니라 토큰의 기기
// id(device)로 적는다. 세션 열기 응답과 보드의 카드 좌표가 그 값을 싣는다(캐시 흉내 failRes 는 시험이 준 그대로).
type deviceBackend struct {
	*recBackend
	local, device string
}

func (d *deviceBackend) OpenSession(ctx context.Context, in service.OpenSessionInput) (service.SessionResult, error) {
	res, err := d.recBackend.OpenSession(ctx, in)
	if err == nil && res.Session.MachineID == d.local {
		res.Session.MachineID = d.device
	}
	return res, err
}

func (d *deviceBackend) Board(ctx context.Context, project string, opt service.BoardOptions) (service.BoardView, error) {
	v, err := d.recBackend.Board(ctx, project, opt)
	for i := range v.Sessions {
		if v.Sessions[i].View.Session.MachineID == d.local {
			v.Sessions[i].View.Session.MachineID = d.device
		}
	}
	return v, err
}

// ★ 기계 축은 서버가 확정한 기기 id 로 잰다 - 로그인 때 기기 id 가 로컬 machine-id 와 갈린 기기에서 로컬 값으로 재면 캐시 갈래가 늘 「다른
// 기계」로 막히고 앞 대화 카드 · 쌍둥이 판정이 늘 0건이다.
func TestMachineAxisIsTheServersDeviceID(t *testing.T) {
	conv := &convProbe{cc: "cc-a", ok: true}
	s0, rb, svc, repo := newFollowServer(t, conv)
	db := &deviceBackend{recBackend: rb, local: s0.id.MachineID, device: "device-1"}
	s := New(db, discard(), WithEnv(env(func() map[string]string { e := fullEnv(repo); e[EnvSessionID] = "cc-env"; return e }())),
		WithCwd(repo, nil), WithHostname("testhost", nil), WithConversation(conv.read))
	addItems(t, svc, s, repo, "d1")
	if body, isErr := callTool(t, s, "pick", map[string]any{"item_id": "d1"}); isErr {
		t.Fatalf("pick 실패:\n%s", body)
	}
	cardA := cardOfCC(t, svc, s, "cc-a")

	// /clear 뒤 보드: 앞 대화 카드 줄은 서버의 기기 id 로 잰 쌍둥이에서 선다.
	conv.set("cc-b", true)
	body, isErr := callTool(t, s, "board", map[string]any{})
	if isErr || !strings.Contains(body, "이 창의 앞 대화(/clear · 재개 전) 카드: "+cardA) {
		t.Fatalf("기기 id ≠ machine-id 인 기기에서 앞 대화 카드 줄이 안 선다:\n%s", body)
	}

	// 미도달 캐시: 서버가 확정한 기기 id 의 캐시 카드는 쓰고, 로컬 machine-id 로 적힌(= 서버가 확정한 값이 아닌) 캐시는 안 쓴다.
	// 경우마다 새 대화라 매번 열기(→ 캐시 갈래)를 탄다 - 앞 경우가 캐시 카드를 받아들였어도 다음 경우가 그 카드를 그대로 쓰지 않는다.
	rb.take()
	for _, tc := range []struct {
		cc, machine string
		use         bool
	}{{"cc-c", s.id.MachineID, false}, {"cc-d", "device-1", true}} {
		conv.set(tc.cc, true)
		rb.mu.Lock()
		rb.failCC, rb.failErr = tc.cc, &Degraded{What: "session open", Mode: DegradedCache, Reason: "캐시"}
		rb.failRes = &service.SessionResult{Session: model.Session{ID: "cached-" + tc.cc, CCSessionID: tc.cc, Worktree: s.id.Worktree, MachineID: tc.machine}}
		rb.mu.Unlock()
		body, isErr := callTool(t, s, "board", map[string]any{})
		_, beats, _ := rb.take()
		if used := !isErr && strings.Join(beats, ",") == "cached-"+tc.cc; used != tc.use {
			t.Errorf("기계 %q 의 캐시 카드: 썼다 %v (기대 %v) 신호 %v:\n%s", tc.machine, used, tc.use, beats, body)
		}
	}
}

// ★ 앞 대화 카드라도 **떠난 뒤 신호가 온 카드**(다른 창이 그 대화를 `--resume` 으로 되살렸다)는 이 창의 앞 대화 카드로 말하지 않는다 - 그
// 창이 쓰는 선점에 회수를 권하게 된다. 두 갈래를 말하는 ⚠ 쌍둥이 줄로 돌린다.
func TestSplitPriorReturnsAResumedCardToTheTwins(t *testing.T) {
	left := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	prior := []PriorCard{{ID: "old", Left: left}}
	for _, c := range []struct {
		name  string
		sig   time.Time
		prior bool
	}{
		{"신호 없음", time.Time{}, true},
		{"떠나기 전 신호", left.Add(-time.Minute), true},
		{"여유 안의 늦은 신호", left.Add(priorResumeSlack), true},
		{"여유를 넘긴 신호", left.Add(priorResumeSlack + time.Second), false},
	} {
		mine, others := SplitPrior([]CoordinateTwin{{SessionID: "old", CCSessionID: "cc-old", LastSignal: c.sig}}, prior)
		if (len(mine) == 1) != c.prior || len(mine)+len(others) != 1 {
			t.Errorf("%s: 앞 대화 %d · 쌍둥이 %d (앞 대화 기대 %v)", c.name, len(mine), len(others), c.prior)
		}
	}
	if mine, _ := SplitPrior([]CoordinateTwin{{SessionID: "other", CCSessionID: "cc-x"}}, prior); len(mine) != 0 {
		t.Errorf("prior 에 없는 카드가 앞 대화 카드다")
	}
}

// ★ 카드를 한 번도 안 연 프로세스의 캐시 대조도 기계 축을 잰다 - 처음 값은 서버가 이 기기의 카드에 적을 값(기기 토큰의 기기 id, 없으면
// machine-id)이다. 홈을 동기화한 다른 기기가 같은 대화 · 같은 경로로 남긴 캐시 카드를 첫 호출이 받으면 그 기기 id 가 이 창의 축이 된다.
func TestFirstCallCacheChecksTheMachineAxis(t *testing.T) {
	for _, c := range []struct {
		name, device, cached string
		unknown              bool
		use                  bool
	}{
		{"기기 토큰 · 이 기기의 캐시", "device-1", "device-1", false, true},
		{"기기 토큰 · 다른 기기의 캐시", "device-1", "device-2", false, false},
		{"기기 토큰 · machine-id 로 적힌 캐시", "device-1", "", false, false},
		{"공용 토큰 · machine-id 의 캐시", "", "", false, true},
		{"공용 토큰 · 다른 기기의 캐시", "", "device-2", false, false},
		// 기기 토큰인데 기기 id 를 모른다(FD_TOKEN · 옛 토큰 파일): 서버가 확정할 때까지 기계 축을 재지 않는다(옛 동작) - machine-id 로
		// 재면 기기 id ≠ machine-id 인 기기가 제 캐시 카드를 「다른 기계」로 거절한다.
		{"기기 id 모름 · 기기 id 로 적힌 캐시", "", "device-2", true, true},
		{"기기 id 모름 · machine-id 의 캐시", "", "", true, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			conv := &convProbe{cc: "cc-a", ok: true}
			s, rb, _, _ := newFollowServer(t, conv, WithDeviceAxis(c.device, !c.unknown))
			cached := c.cached
			if cached == "" {
				cached = s.id.MachineID
			}
			rb.mu.Lock()
			rb.failCC, rb.failErr = "cc-a", &Degraded{What: "session open", Mode: DegradedCache, Reason: "캐시"}
			rb.failRes = &service.SessionResult{Session: model.Session{ID: "cached-a", CCSessionID: "cc-a", Worktree: s.id.Worktree, MachineID: cached}}
			rb.mu.Unlock()
			// 쓴 것은 신호로 잰다(보드 읽기는 원장에 프로젝트가 없어 거절될 수 있다 - 캐시 갈래 판정과 무관하다).
			body, _ := callTool(t, s, "board", map[string]any{})
			_, beats, _ := rb.take()
			if used := strings.Join(beats, ",") == "cached-a"; used != c.use {
				t.Errorf("첫 호출이 기계 %q 의 캐시 카드를 썼다 %v (기대 %v) 신호 %v:\n%s", cached, used, c.use, beats, body)
			}
		})
	}
}

// ★ 앞 카드를 떠난 시각은 서버 시각이다(leftAt - 새 카드를 연 응답의 OpenedAt). 이 프로세스의 시계가 서버보다 한참 늦어도(다른 기계) 앞 카드의
// 마지막 신호(서버 시각)가 떠난 시각을 넘은 것으로 읽혀 ⚠ 쌍둥이로 가지 않는다.
func TestPriorCardLeftAtIsTheServersClock(t *testing.T) {
	conv := &convProbe{cc: "cc-a", ok: true}
	s, _, svc, repo := newFollowServer(t, conv, WithClock(func() time.Time { return time.Now().Add(-time.Hour) }))
	addItems(t, svc, s, repo, "k1")
	if body, isErr := callTool(t, s, "pick", map[string]any{"item_id": "k1"}); isErr {
		t.Fatalf("pick 실패:\n%s", body)
	}
	cardA := cardOfCC(t, svc, s, "cc-a")
	conv.set("cc-b", true)
	body, _ := callTool(t, s, "board", map[string]any{})
	if !strings.Contains(body, "이 창의 앞 대화(/clear · 재개 전) 카드: "+cardA) || strings.Contains(body, "cc_session_id 가 갈린") {
		t.Errorf("시계가 늦은 MCP 에서 앞 대화 카드가 쌍둥이로 갔다:\n%s", body)
	}
	at := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	now := at.Add(time.Hour)
	if got := leftAt(service.SessionResult{Session: model.Session{OpenedAt: at}}, now); !got.Equal(at) {
		t.Errorf("떠난 시각 = %v, want 응답의 OpenedAt %v", got, at)
	}
	if got := leftAt(service.SessionResult{}, now); !got.Equal(now) {
		t.Errorf("OpenedAt 없는 응답의 떠난 시각 = %v, want 이 프로세스의 시계 %v", got, now)
	}
}

// ★ 카드를 옮긴 첫 호출의 줄은 그 호출이 어느 갈래로 끝나든 실린다(withCallLines) - 인자 관문 거절 · 디스패치 오류 응답도. 실은 뒤의 호출에는
// 없다.
func TestMovedLineRidesRefusalsAndErrors(t *testing.T) {
	conv := &convProbe{cc: "cc-a", ok: true}
	s, _, svc, _ := newFollowServer(t, conv)
	if body, isErr := callTool(t, s, "board", map[string]any{}); isErr {
		t.Fatalf("board 실패:\n%s", body)
	}
	cardA := cardOfCC(t, svc, s, "cc-a")

	conv.set("cc-b", true) // /clear 뒤 첫 호출이 인자 삼킴 관문에서 거절된다
	res := s.callTool(context.Background(), "note", []byte(`{"kind":"ask","body":"본문.</body>\n<parameter name=\"item_id\">x"}`))
	cardB := cardOfCC(t, svc, s, "cc-b")
	if txt := resText(res); !res.IsError || !strings.Contains(txt, "아무것도 쓰지 않았다") || !strings.Contains(txt, convMovedLine(cardA, cardB)) {
		t.Fatalf("관문 거절(오류 %v)에 옮김 줄이 없다:\n%s", res.IsError, txt)
	}

	conv.set("cc-c", true) // 다음 /clear 뒤 첫 호출은 디스패치에서 오류로 끝난다(없는 항목)
	res = s.callTool(context.Background(), "pick", []byte(`{"item_id":"no-such-item"}`))
	cardC := cardOfCC(t, svc, s, "cc-c")
	if txt := resText(res); !res.IsError || !strings.Contains(txt, convMovedLine(cardB, cardC)) {
		t.Fatalf("오류 응답(오류 %v)에 옮김 줄이 없다:\n%s", res.IsError, txt)
	}
	if res := s.callTool(context.Background(), "board", []byte(`{}`)); strings.Contains(resText(res), "MCP 도 새 대화의 카드") {
		t.Errorf("이미 실은 옮김 줄을 다음 호출이 또 싣는다:\n%s", resText(res))
	}
}

// ★ 대화 따라가기의 새 줄(카드 옮김 · 따라가기 없음 · 앞 대화 카드와 그 회수 안내)과 같은 카드 처방은 FD_LANG=en 에서 한글 없이 옮겨진다.
func TestFollowLinesHaveEnglish(t *testing.T) {
	en := lang.English
	twin := func(claims ...string) CoordinateTwin {
		return CoordinateTwin{SessionID: "01CARD", CCSessionID: "cc-old", Claims: claims}
	}
	for name, ko := range map[string]string{
		"카드 옮김":        convMovedLine("01OLD", "01NEW"),
		"따라가기 없음":      followOffLine("no beacon for this window"),
		"앞 대화 카드 · 선점": RenderPriorCards([]CoordinateTwin{twin("a", "b")}, "proj"),
		"앞 대화 카드 · 외":  RenderPriorCards([]CoordinateTwin{twin("a", "b", "c", "d")}, "proj"),
		"앞 대화 카드 · 없음": RenderPriorCards([]CoordinateTwin{twin()}, "proj"),
		"앞 대화 카드 · 더": RenderPriorCards(func() []CoordinateTwin {
			out := make([]CoordinateTwin, driftTwinLimit+1)
			for i := range out {
				out[i] = twin()
			}
			return out
		}(), "proj"),
		"회수 안내 · 프로젝트 못 끼움": judge.PriorConversationClaimAdvice("-p", ""),
		"같은 카드 처방":          judge.SameCardNotOwnerGuidance,
	} {
		if got := en.Text(ko); lang.HasHangul(got) {
			t.Errorf("%s 의 영어에 한글이 남았다:\n%s", name, got)
		}
	}
}
