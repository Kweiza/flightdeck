package mcpsrv

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/lang"
	"github.com/kweiza/flightdeck/internal/service"
)

// 이 파일의 소비자 좌표계는 둘이다: **RenderLand 의 사람이 읽는 텍스트**(순수 함수라
// 값을 직접 넣어 본다)와 **land 도구 한 번의 tools/call 응답**(디스패치·게이트·거절이
// 실제로 얽히는 자리라 MCP 왕복으로 본다).

// ─────────────────────────────────────────────────────────────────────────────
// RenderLand — 다섯 갈래
// ─────────────────────────────────────────────────────────────────────────────

func TestRenderLandTurn(t *testing.T) {
	got := RenderLand(service.LandResult{State: "turn", RowID: 5}, t0)
	for _, want := range []string{"네 차례다", "줄 행 5", "result", "leave"} {
		if !strings.Contains(got, want) {
			t.Errorf("turn 응답에 %q 가 없다:\n%s", want, got)
		}
	}
}

// TestRenderLandWaitingWithHolder 는 대기 갈래가 앞사람 세션·획득 경과·마지막 신호 나이
// 셋을 나란히 낸다는 것을 본다 — 브리프가 못박은 표시 요건이다.
func TestRenderLandWaitingWithHolder(t *testing.T) {
	acquired := t0.Add(-10 * time.Minute)
	signal := t0.Add(-2 * time.Minute)
	got := RenderLand(service.LandResult{
		State: "waiting", RowID: 9, Position: 2,
		Holder: &service.LaneHolder{SessionID: "01ARZ3HOLDER", AcquiredAt: acquired, LastSignalAt: &signal},
	}, t0)
	for _, want := range []string{"2번째", "줄 행 9", "01ARZ3HO", "10분", "2분"} {
		if !strings.Contains(got, want) {
			t.Errorf("waiting 응답에 %q 가 없다:\n%s", want, got)
		}
	}
}

// TestRenderLandWaitingHolderWithoutSignal 은 신호가 아예 없던 점유자를 침묵하지 않고
// "없다"고 말한다는 것이다 — 못 읽음과 없음을 가르는 이 레포의 규율이 표시에도 이어진다.
func TestRenderLandWaitingHolderWithoutSignal(t *testing.T) {
	got := RenderLand(service.LandResult{
		State: "waiting", RowID: 3, Position: 2,
		Holder: &service.LaneHolder{SessionID: "s1", AcquiredAt: t0.Add(-1 * time.Minute)},
	}, t0)
	if !strings.Contains(got, "마지막 신호 없음") {
		t.Errorf("신호가 없는 점유자인데 그 사실이 안 보인다:\n%s", got)
	}
}

// TestRenderLandWaitingWithoutHolder 는 두 표가 어긋나 맨 앞인데 아무도 안 쥔 상태를
// 침묵하지 않는다 — service.Land 주석의 "점유자를 지어내지 않는다"가 표시에도 이어진다.
func TestRenderLandWaitingWithoutHolder(t *testing.T) {
	got := RenderLand(service.LandResult{State: "waiting", RowID: 1, Position: 1}, t0)
	if !strings.Contains(got, "쥔 사람이 없다") {
		t.Errorf("점유자 부재가 응답에 없다:\n%s", got)
	}
}

func TestRenderLandReclaimedCarriesReason(t *testing.T) {
	got := RenderLand(service.LandResult{State: "reclaimed", RowID: 7, Reason: "10분 넘게 신호가 없었다"}, t0)
	for _, want := range []string{"네 것이 아니다", "10분 넘게 신호가 없었다"} {
		if !strings.Contains(got, want) {
			t.Errorf("reclaimed 응답에 %q 가 없다:\n%s", want, got)
		}
	}
}

// TestRenderLandReclaimedHeaderNeverContradictsTheReason — reclaimed 는 "내가 점유자가
// 아니다" **전부**를 접는 낱말이라 도달 갈래가 셋이다(service.laneNotMine). 머리글이
// "회수됐다"를 단정하면 그중 둘("레인을 쥔 적이 없다" · "줄에 선 기록이 없다")에서
// 한 문장 안의 앞뒤가 정면 충돌한다 — 사용자에게 나가는 거짓 문장이다.
//
// 세 갈래의 실제 사유 문자열(service/landing.go 의 laneLeftReason·laneNotMine 이 만든다)을
// 그대로 넣고, 머리글이 사유와 싸우지 않는지를 본다.
func TestRenderLandReclaimedHeaderNeverContradictsTheReason(t *testing.T) {
	reasons := []string{
		"4시간째 무응답이라 사람이 회수한다",                          // 진짜 회수됨(left_detail)
		"레인을 쥔 적이 없다 — 줄 행은 아직 살아 있으니 land 로 차례를 확인해라", // 대기 중
		"이 프로젝트 줄에 선 기록이 없다 — 먼저 land 로 줄을 서라",         // 줄에 선 적 없음
	}
	for _, reason := range reasons {
		got := RenderLand(service.LandResult{State: "reclaimed", RowID: 3, Reason: reason}, t0)
		if !strings.Contains(got, reason) {
			t.Errorf("사유가 응답에서 사라졌다(%q):\n%s", reason, got)
		}
		// 머리글이 "회수됐다"를 단정하면 아래 둘에서 거짓이 된다. 사유 자체가 회수를
		// 말하는 것은 참이므로, 사유를 **뺀** 나머지에 그 낱말이 있는지를 본다.
		head := strings.Replace(got, reason, "", 1)
		if strings.Contains(head, "회수") {
			t.Errorf("사유가 %q 인데 머리글이 회수를 단정한다 — 한 문장 안에서 앞뒤가 충돌한다:\n%s",
				reason, got)
		}
	}
}

func TestRenderLandReleasedAndLeft(t *testing.T) {
	if got := RenderLand(service.LandResult{State: "released", RowID: 4}, t0); !strings.Contains(got, "반납했다") {
		t.Errorf("released 응답이 반납을 안 말한다:\n%s", got)
	}
	if got := RenderLand(service.LandResult{State: "left", RowID: 4}, t0); !strings.Contains(got, "빠졌다") {
		t.Errorf("left 응답이 이탈을 안 말한다:\n%s", got)
	}
}

// TestRenderLandWaitingPointsAtLaneTurn — **옛 단정이 만료돼 뒤집힌 시험이다.**
// 이 함수는 TestRenderLandNeverMentionsLaneTurn 이었고, 다섯 갈래 **전부**에서 리터럴
// "lane-turn" 이 없음을 단정했다. 근거는 "그 통로가 아직 없다(설계 단계 ③)"였는데,
// judge.PrescribeLaneTurn 이 들어오면서 근거가 사라졌다 — 그리고 그 순간 waiting 꼬리에
// 있던 "차례는 서버가 밀어주지 않는다"가 오히려 **거짓 문장**이 됐다. 그래서 금지를 통째로
// 버리는 대신 **갈림으로 바꾼다.**
//
// waiting 은 반드시 키를 가리킨다 — 세션이 실제로 받는 처방 키(lane-turn:<줄 행>)와 이
// 문장을 이어 읽을 수 있어야 한다. 한글 문장만 넣고 키 이름을 빼면 이 시험은 초록인 채
// 아무것도 안 잠근다.
//
// ★ 그리고 waiting 은 "**한 번뿐**"과 "기다림의 통로"를 함께 말해야 한다.
// 처방은 (세션 × 키) 1회라 흘리면 같은 줄 행에는 다시 안 오는데, 그 사실을 뺀 문장은
// "서버가 알려주니 가만히 있으면 된다"로 읽힌다 — 이 항목이 고치는 결함("산문이 사실보다
// 넓게 말한다")의 재발이고, 그렇게 서 있는 세션 뒤로 줄 전원이 선다.
//
// ★ 둘째 문장 갱신(2026-08-12, Task 13): 예전에는 "land 를 다시 불러 묻는 길은 그대로
// 열려 있다"였다 — 손으로 다시 물으라는(폴링) 안내였고, `fd lane wait` 가 서기 전에는
// 그게 유일한 길이었다. 지금은 그 안내가 낡았다: 기다림의 정본 통로는 `fd lane wait` 다
// (턴 안에서 차례까지 기다린다). land 가 취득의 정본이라는 사실은 그대로다 — wait 가
// 대신 부르는 것도 결국 land 고, 트랜잭션 안에서 다시 판정한다.
func TestRenderLandWaitingPointsAtLaneTurn(t *testing.T) {
	signal := t0.Add(-1 * time.Minute)
	waiting := []service.LandResult{
		{State: "waiting", RowID: 2, Position: 2, Holder: &service.LaneHolder{SessionID: "s", AcquiredAt: t0, LastSignalAt: &signal}},
		{State: "waiting", RowID: 3, Position: 1},
	}
	for _, c := range waiting {
		got := RenderLand(c, t0)
		if !strings.Contains(got, "lane-turn") {
			t.Errorf("대기 응답이 처방 키 lane-turn 을 안 가리킨다 — 세션이 받은 처방과 이 화면이 안 이어진다(줄 행 %d):\n%s",
				c.RowID, got)
		}
		// 밀어 온다는 사실(한 번뿐) · 기다림의 통로(fd lane wait) · 취득의 정본은
		// 여전히 land 라는 사실(다시 판정한다) 셋을 함께 말해야 한다.
		for _, want := range []string{"한 번", "fd lane wait", "다시 판정한다", "leave"} {
			if !strings.Contains(got, want) {
				t.Errorf("대기 응답에 %q 가 없다 — 기다림의 통로가 빠지면 화면이 다시 손 폴링 안내로 읽힌다(줄 행 %d):\n%s",
					want, c.RowID, got)
			}
		}
		if strings.Contains(got, "land 를 다시 불러") {
			t.Errorf("대기 응답이 여전히 손 폴링 문구를 낸다 — 통로가 fd lane wait 로 바뀌었다(줄 행 %d):\n%s",
				c.RowID, got)
		}
	}

	// 나머지 네 갈래는 금지 유지 — 근거가 "통로가 없다"에서 "그 자리에서 할 말이 아니다"로
	// 바뀌었을 뿐이다(RenderLand 독스트링의 개정 블록).
	silent := []service.LandResult{
		{State: "turn", RowID: 1},
		{State: "released", RowID: 4},
		{State: "left", RowID: 5},
		{State: "reclaimed", RowID: 6, Reason: "사유"},
	}
	for _, c := range silent {
		got := RenderLand(c, t0)
		if strings.Contains(got, "lane-turn") {
			t.Errorf("state=%s 응답이 lane-turn 을 가리킨다 — 차례를 기다리는 갈래가 아니다:\n%s", c.State, got)
		}
	}
}

// TestRenderLandUnknownStateStaysLoud 는 service.LandResult.State 가 이 레포의 다섯 낱말과
// 어긋나도 침묵하지 않는다는 것이다 — KnownTool/디스패치 어긋남과 같은 규율.
func TestRenderLandUnknownStateStaysLoud(t *testing.T) {
	got := RenderLand(service.LandResult{State: "bogus", RowID: 1}, t0)
	if !strings.Contains(got, "모르는 상태") || !strings.Contains(got, "bogus") {
		t.Errorf("모르는 상태를 침묵으로 접었다:\n%s", got)
	}
}

// TestRenderLandShowsPerResourceBlockers 는 waiting 이 옛 Holder 한 줄이 아니라
// **자원마다** 무엇이 막는지를 낸다는 것이다(Task 3 의 LandResult.Blockers 소비).
// 두 갈래를 함께 본다: 남이 쥔 자원(Holder)과, 점유는 없지만 내 앞에 줄 행이 있는 자원
// (FrontRowID) — service.Land 의 blockers 채움 갈래 둘 그대로다.
func TestRenderLandShowsPerResourceBlockers(t *testing.T) {
	acquired := t0.Add(-5 * time.Minute)
	signal := t0.Add(-1 * time.Minute)
	got := RenderLand(service.LandResult{
		State: "waiting", RowID: 9, Position: 2,
		Resources: []string{"r1", "r2"},
		Blockers: []service.LaneBlocker{
			{Resource: "r1", Position: 2,
				Holder: &service.LaneHolder{SessionID: "01ARZ3HOLDER", AcquiredAt: acquired, LastSignalAt: &signal}},
			{Resource: "r2", Position: 3, FrontRowID: 4, FrontSessionID: "01ARZ3FRONT"},
		},
	}, t0)
	for _, want := range []string{
		"r1 r2", // 머리의 자원 집합
		"r1: 점유 " + ShortID("01ARZ3HOLDER"), "5분", "1분",
		"r2: 3번째 · 앞 줄 행 4(" + ShortID("01ARZ3FRONT") + ")",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("자원별 blocker 응답에 %q 가 없다:\n%s", want, got)
		}
	}
}

// ─────────────────────────────────────────────────────────────────────────────
// land 도구 왕복 — 디스패치·게이트·거절
// ─────────────────────────────────────────────────────────────────────────────

// landSpyBackend 는 toolLand 가 만든 service.LandInput 을 캡처한다 — finishSpyBackend
// (followups_arrival_wiring_test.go)와 같은 이유다: 도구 인자가 서비스 인자까지 실제로
// 옮겨지는지는 배선 시험 하나가 없으면 필드 하나가 안 옮겨져도 전 패키지가 초록이다.
type landSpyBackend struct {
	Backend
	got service.LandInput
}

func (b *landSpyBackend) Land(ctx context.Context, in service.LandInput) (service.LandResult, error) {
	b.got = in
	return service.LandResult{State: "turn", RowID: 1}, nil
}

func (b *landSpyBackend) RecentNotes(context.Context, string, string, int) (service.Notices, error) {
	return service.Notices{}, nil
}

// TestToolLandForwardsResources 는 land(resources:["path:a.go"]) 가 서비스까지 그
// 집합으로 도착한다는 것이다.
func TestToolLandForwardsResources(t *testing.T) {
	spy := &landSpyBackend{}
	s := newSpyServer(spy)

	raw := json.RawMessage(`{"resources":["path:a.go"]}`)
	res := s.toolLand(context.Background(), "sess-1", raw)

	if res.IsError {
		t.Fatalf("land 가 실패했다:\n%s", resText(res))
	}
	if len(spy.got.Resources) != 1 || spy.got.Resources[0] != "path:a.go" {
		t.Fatalf("서비스까지 자원 집합이 안 왔다: %+v", spy.got.Resources)
	}
}

// TestLandNoArgsJoinsAndGetsTurn 은 빈 레인에 처음 서는 세션이 그 자리에서 차례를 받는다는
// 것이다. 세션 귀속(ensureSession)이 land 호출 하나로 일어난다는 것도 함께 본다.
func TestLandNoArgsJoinsAndGetsTurn(t *testing.T) {
	repo := newRepo(t)
	svc, _ := newSvc(t)
	srv := newServer(t, svc, repo, fullEnv(repo))

	frames := serve(t, srv, call("land", map[string]any{}))
	if len(frames) != 1 {
		t.Fatalf("응답이 %d개다", len(frames))
	}
	body, isErr := toolText(t, frames[0])
	if isErr {
		t.Fatalf("land 가 실패했다:\n%s", body)
	}
	if !strings.Contains(body, "네 차례다") {
		t.Errorf("빈 레인의 첫 세션이 차례를 못 받았다:\n%s", body)
	}
}

// TestLandReleaseArgIsRefused 는 pick 의 steal_reason 거절과 같은 판정이 land 에도
// 그대로 있다는 것이다 — 한 서버가 선점 회수는 거절하고 레인 회수는 허용하면
// 그 거절 문구가 화면에서 거짓이 된다.
func TestLandReleaseArgIsRefused(t *testing.T) {
	repo := newRepo(t)
	svc, _ := newSvc(t)
	srv := newServer(t, svc, repo, fullEnv(repo))

	frames := serve(t, srv, call("land", map[string]any{"release": "그만 좀 물려줘"}))
	body, isErr := toolText(t, frames[0])
	if !isErr {
		t.Fatalf("release 인자가 거절되지 않았다:\n%s", body)
	}
	for _, want := range []string{"거절", "회수하지 않는다", "fd lane release --row"} {
		if !strings.Contains(body, want) {
			t.Errorf("거절 응답에 %q 가 없다:\n%s", want, body)
		}
	}
}

// TestLandResultAndLeaveTogetherIsRefused 는 서버가 모호한 인자를 조용히 하나로 고르지
// 않는다는 것이다 — 보고와 이탈은 원장에 남는 결과가 다르다.
func TestLandResultAndLeaveTogetherIsRefused(t *testing.T) {
	repo := newRepo(t)
	svc, _ := newSvc(t)
	srv := newServer(t, svc, repo, fullEnv(repo))

	frames := serve(t, srv, call("land", map[string]any{"result": "ok", "leave": "그만둔다"}))
	body, isErr := toolText(t, frames[0])
	if !isErr {
		t.Fatalf("result 와 leave 동시 입력이 거절되지 않았다:\n%s", body)
	}
	if !strings.Contains(body, "다른 동작") {
		t.Errorf("모호함을 설명하지 않는다:\n%s", body)
	}
}

// TestLandReportWithResourcesIsRefused 는 result(보고)와 resources 를 함께 주면 조용히
// 버리지 않고 거절한다는 것이다 — 보고·이탈은 줄 행 전체에 걸리는 all-or-nothing 동작이라
// 자원 인자가 무의미하다. 조용히 버리면 세션이 "resources 로 준 자원만 반납했다"고 믿는데,
// 실제 원장은 행에 묶인 자원 집합 전부를 반납한다(service.LandReport 참고).
func TestLandReportWithResourcesIsRefused(t *testing.T) {
	repo := newRepo(t)
	svc, _ := newSvc(t)
	srv := newServer(t, svc, repo, fullEnv(repo))

	frames := serve(t, srv,
		call("land", map[string]any{}),
		call("land", map[string]any{"result": "ok", "resources": []string{"r1"}}),
	)
	body, isErr := toolText(t, frames[1])
	if !isErr {
		t.Fatalf("result 와 resources 동시 입력이 거절되지 않았다:\n%s", body)
	}
	for _, want := range []string{"resources 는 줄 서기(acquire)에만 성립한다", "all-or-nothing"} {
		if !strings.Contains(body, want) {
			t.Errorf("거절 응답에 %q 가 없다:\n%s", want, body)
		}
	}
}

// TestLandLeaveWithResourcesIsRefused 는 leave 와 resources 조합에도 같은 거절이 있다는
// 것이다 — 위 시험과 같은 판정, 다른 동작.
func TestLandLeaveWithResourcesIsRefused(t *testing.T) {
	repo := newRepo(t)
	svc, _ := newSvc(t)
	srv := newServer(t, svc, repo, fullEnv(repo))

	frames := serve(t, srv, call("land", map[string]any{"leave": "그만둔다", "resources": []string{"r1"}}))
	body, isErr := toolText(t, frames[0])
	if !isErr {
		t.Fatalf("leave 와 resources 동시 입력이 거절되지 않았다:\n%s", body)
	}
	if !strings.Contains(body, "resources 는 줄 서기(acquire)에만 성립한다") {
		t.Errorf("거절 응답에 사유가 없다:\n%s", body)
	}
}

// TestLandReportRoundTrip 은 줄을 서서 차례를 받은 세션이 result=ok 로 보고하면
// 레인을 반납한다는 것이다.
func TestLandReportRoundTrip(t *testing.T) {
	repo := newRepo(t)
	svc, _ := newSvc(t)
	srv := newServer(t, svc, repo, fullEnv(repo))

	frames := serve(t, srv,
		call("land", map[string]any{}),
		call("land", map[string]any{"result": "ok"}),
	)
	if len(frames) != 2 {
		t.Fatalf("응답이 %d개다", len(frames))
	}
	joined, isErr := toolText(t, frames[0])
	if isErr {
		t.Fatalf("줄 서기가 실패했다:\n%s", joined)
	}
	reported, isErr := toolText(t, frames[1])
	if isErr {
		t.Fatalf("보고가 실패했다:\n%s", reported)
	}
	if !strings.Contains(reported, "반납했다") {
		t.Errorf("보고 응답이 반납을 안 말한다:\n%s", reported)
	}
}

// TestLandLeaveIsIdempotent 는 줄에 선 적 없는 세션의 leave 도 실패가 아니라는 것이다 —
// service.LandLeave 의 멱등 규율이 도구 표면까지 그대로 온다.
func TestLandLeaveIsIdempotent(t *testing.T) {
	repo := newRepo(t)
	svc, _ := newSvc(t)
	srv := newServer(t, svc, repo, fullEnv(repo))

	frames := serve(t, srv, call("land", map[string]any{"leave": "줄에 선 적도 없이 그만둔다"}))
	body, isErr := toolText(t, frames[0])
	if isErr {
		t.Fatalf("선 적 없는 leave 가 실패로 났다:\n%s", body)
	}
	if !strings.Contains(body, "빠졌다") {
		t.Errorf("leave 응답이 이탈을 안 말한다:\n%s", body)
	}
}

// TestLandRefusesWithoutSessionIdentity 는 정체 게이트가 land 를 실제로 막는다는 것이다 —
// sessionBoundTools 표에 land 를 빼먹으면 이 시험 하나도 안 깨진다는 것이 브리프의 경고였다.
func TestLandRefusesWithoutSessionIdentity(t *testing.T) {
	repo := newRepo(t)
	svc, _ := newSvc(t)
	// CLAUDE_CODE_SESSION_ID 를 뺀다 — 프로젝트 좌표만 있고 세션 정체가 없다.
	srv := newServer(t, svc, repo, map[string]string{EnvProjectDir: repo})

	frames := serve(t, srv, call("land", map[string]any{}))
	body, isErr := toolText(t, frames[0])
	if !isErr {
		t.Fatalf("세션 정체 없이 land 가 통과했다 — 원장에 세션 좌표 없는 행이 남는다:\n%s", body)
	}
	// ★ **본문으로 좁힌다 — 실측된 거짓 초록이다.** 응답 전체로 재면 꼬리의 정체 배너
	// (Identity.Banner 가 결손 축 이름을 나열한다)가 이 단정을 대신 만족시킨다. 실측:
	// 거절 본문을 통째로 비우는 변이를 넣어도 이 시험은 **초록이었다** — 거절이 축 이름을
	// 한 글자도 안 말해도 통과한다는 뜻이다. 재려는 것은 거절 사유이지 배너가 아니다.
	if !strings.Contains(bodyOf(t, body), EnvSessionID) {
		t.Errorf("거절 사유가 결손 축을 안 말한다:\n%s", body)
	}
}

// TestLandWaitingShowsTheFrontRunner 는 레인을 이미 쥔 세션이 있을 때 뒤에 선 세션이
// "너는 N번째다" 와 함께 앞사람 좌표를 실제로 받는다는 것이다 — 왕복 하나로
// 디스패치(toolLand)·서비스(Land)·표시(RenderLand)가 다 맞물린 것을 본다.
//
// 앞사람은 서비스 계층을 직접 불러 세운다: MCP 서버 하나는 환경(worktree·cc_session)
// 하나에 묶여 있어 같은 서버로 "다른 세션"을 흉내 낼 수 없다(설계 §13).
func TestLandWaitingShowsTheFrontRunner(t *testing.T) {
	repo := newRepo(t)
	svc, _ := newSvc(t)
	project := filepath.Base(repo)

	other, err := svc.OpenSession(context.Background(), service.OpenSessionInput{
		Project: project, ProjectPath: repo, MachineID: "other-machine",
		Hostname: "other-machine", Worktree: repo, CCSessionID: "cc-other",
	})
	if err != nil {
		t.Fatalf("앞사람 세션을 못 열었다: %v", err)
	}
	if _, err := svc.Land(context.Background(), service.LandInput{
		Project: project, SessionID: other.Session.ID,
	}); err != nil {
		t.Fatalf("앞사람이 레인을 못 잡았다: %v", err)
	}

	srv := newServer(t, svc, repo, fullEnv(repo))
	frames := serve(t, srv, call("land", map[string]any{}))
	body, isErr := toolText(t, frames[0])
	if isErr {
		t.Fatalf("land 가 실패했다:\n%s", body)
	}
	for _, want := range []string{"2번째", ShortID(other.Session.ID)} {
		if !strings.Contains(body, want) {
			t.Errorf("대기 응답에 %q 가 없다:\n%s", want, body)
		}
	}
}

// TestMCPReportWithoutTheLaneNeverClaimsItReleasedIt — 대기 중인 세션이 result=ok 로
// 보고했을 때 **반납을 말하지 않는다.**
//
// ★ 이 조합(toolLand 의 report 디스패치 × reclaimed)은 왕복 시험이 0건이었다. 위 파일의
// RenderLand 시험들은 사유 문자열을 **손으로 넣어** 보는 것이라 service 가 실제로 무엇을
// 내는지는 못 지킨다. 여기서 "반납했다"가 나가면 에이전트는 레인을 놓았다고 믿고 그대로
// 랜딩한다 — 실제로는 앞사람이 쥔 채다.
//
// ★ isErr 는 **false** 여야 한다. 이 갈래는 오류가 아니라 사실이다(service.laneNotMine).
// 오류로 접으면 에이전트가 무엇이 잘못됐는지 모른 채 재시도 루프를 돈다.
//
// 앞사람을 세우는 수법은 바로 위 시험과 같다 — MCP 서버 하나는 환경 하나에 묶여 있어
// 같은 서버로 다른 세션을 흉내 낼 수 없다(설계 §13).
func TestMCPReportWithoutTheLaneNeverClaimsItReleasedIt(t *testing.T) {
	repo := newRepo(t)
	svc, _ := newSvc(t)
	project := filepath.Base(repo)

	other, err := svc.OpenSession(context.Background(), service.OpenSessionInput{
		Project: project, ProjectPath: repo, MachineID: "other-machine",
		Hostname: "other-machine", Worktree: repo, CCSessionID: "cc-other",
	})
	if err != nil {
		t.Fatalf("앞사람 세션을 못 열었다: %v", err)
	}
	if _, err := svc.Land(context.Background(), service.LandInput{
		Project: project, SessionID: other.Session.ID,
	}); err != nil {
		t.Fatalf("앞사람이 레인을 못 잡았다: %v", err)
	}

	srv := newServer(t, svc, repo, fullEnv(repo))
	frames := serve(t, srv,
		call("land", map[string]any{}),
		call("land", map[string]any{"result": "ok"}),
	)
	if len(frames) != 2 {
		t.Fatalf("응답이 %d개다", len(frames))
	}
	if joined, isErr := toolText(t, frames[0]); isErr || !strings.Contains(joined, "2번째") {
		t.Fatalf("전제가 깨졌다 — 줄을 안 섰다(isErr=%v):\n%s", isErr, joined)
	}

	body, isErr := toolText(t, frames[1])
	if isErr {
		t.Fatalf("남의 레인에 보고한 것이 오류로 났다 — 이 갈래는 오류가 아니라 사실이다:\n%s", body)
	}
	if !strings.Contains(body, "네 것이 아니다") {
		t.Errorf("보고 응답이 레인이 남의 것이라는 사실을 안 말한다:\n%s", body)
	}
	if strings.Contains(body, "반납했다") {
		t.Fatalf("쥔 적 없는 레인을 반납했다고 답했다 — 에이전트는 그대로 랜딩한다:\n%s", body)
	}
	// 처방 절반이 이 표면까지 온다. 없으면 에이전트가 할 수 있는 것은 폴링뿐이다.
	if !strings.Contains(body, "차례를 확인") {
		t.Errorf("무엇을 하면 되는지가 응답에 없다:\n%s", body)
	}

	// 원장 축 — 잘못된 보고가 앞사람의 점유도, 자기 줄 행도 안 건드렸다.
	//
	// ★ 2026-08-12 자원 개편(Task 6) 정정 각주 — 여기서 쓰는 land 는 자원 집합을 안 주므로
	// 기본 자원("landing" 하나)으로 정규화된다. LaneView.Holder·Entries 는 이제
	// LaneView.Resources[i](ResourceLane) 아래에 있다.
	lane, err := svc.LandingLane(context.Background(), project)
	if err != nil {
		t.Fatalf("레인 조회 실패: %v", err)
	}
	if len(lane.Resources) != 1 {
		t.Fatalf("레인 자원이 %d개다(기대 1 — 기본 자원): %+v", len(lane.Resources), lane.Resources)
	}
	rl := lane.Resources[0]
	if rl.Holder == nil || rl.Holder.SessionID != other.Session.ID {
		t.Fatalf("보고가 앞사람의 점유를 건드렸다: %+v", rl.Holder)
	}
	if len(rl.Entries) != 2 {
		t.Fatalf("보고 뒤 줄이 %d행이다(기대 2) — 오타 한 번이 순번을 날렸다: %+v",
			len(rl.Entries), rl.Entries)
	}
}

// TestRenderLandTurnProcedure 는 원격 절차 칸이 있을 때만 절차 네 단계와 셸 손잡이를 내고, 없으면(지금처럼 · 옛 서버) 한 글자도 안 더한다는 것이다.
func TestRenderLandTurnProcedure(t *testing.T) {
	plain := RenderLand(service.LandResult{State: "turn", RowID: 5}, t0)
	if strings.Contains(plain, "원격 랜딩 절차") || strings.Contains(plain, "--push") {
		t.Fatalf("절차 칸이 없는데 원격 절차를 냈다:\n%s", plain)
	}
	got := RenderLand(service.LandResult{State: "turn", RowID: 5,
		Procedure: &service.LandProcedure{Remote: "origin", Branch: "trunk", Why: "다른 기기"}}, t0)
	for _, want := range []string{"원격 랜딩 절차다 - 다른 기기", "git fetch origin", "git rebase origin/trunk",
		"git push origin HEAD:trunk", "merge --ff-only origin/trunk", "result: ok", "fd land --push"} {
		if !strings.Contains(got, want) {
			t.Errorf("원격 절차에 %q 가 없다:\n%s", want, got)
		}
	}
	if unknown := RenderLand(service.LandResult{State: "turn", Procedure: &service.LandProcedure{Remote: "origin"}}, t0); !strings.Contains(unknown, "HEAD:<기본 브랜치>") {
		t.Errorf("브랜치를 모르는데 자리표를 안 냈다:\n%s", unknown)
	}
}

// TestRenderLandTurnProcedureEnglish 는 원격 절차의 모든 줄이 영어 표에 있다는 것이다(까닭 넷 모두).
func TestRenderLandTurnProcedureEnglish(t *testing.T) {
	for _, why := range []string{judge.LandTreeUnseenWhy, "서버에 이 저장소의 마운트가 없다",
		"서버가 이 저장소의 마운트를 못 읽었다",
		"서버가 저장소 마운트를 안 읽는다(FD_GIT_READER=observed-only)"} {
		got := lang.English.Text(RenderLand(service.LandResult{State: "turn", RowID: 1, Resources: []string{"landing"},
			Procedure: &service.LandProcedure{Remote: "origin", Branch: "main", Why: why}}, t0))
		for _, line := range strings.Split(got, "\n") {
			if lang.HasHangul(line) {
				t.Errorf("영어 표에 없는 줄: %q", line)
			}
		}
	}
}

// TestRenderLandProcedureNeverPrintsUnsafeNames 는 사람이 붙여넣는 절차 명령에 셸이 달리 읽는 원격 · 브랜치 이름을 찍지 않는다는 것이다
// (judge.LandRefRefusal - 옛 서버 · 고친 서버 응답이라도 렌더가 한 번 더 잰다). 못 지나면 자리표다.
func TestRenderLandProcedureNeverPrintsUnsafeNames(t *testing.T) {
	got := RenderLand(service.LandResult{State: "turn", RowID: 1, Resources: []string{"landing"},
		Procedure: &service.LandProcedure{Remote: "--upload-pack=x", Branch: "main;rm${IFS}-rf${IFS}~", Why: "다른 기기"}}, t0)
	if strings.Contains(got, "rm${IFS}") || strings.Contains(got, "upload-pack") {
		t.Fatalf("위험한 이름이 절차에 찍혔다:\n%s", got)
	}
	if !strings.Contains(got, "HEAD:<기본 브랜치>") || !strings.Contains(got, "git fetch <원격>") {
		t.Fatalf("못 지난 이름은 자리표여야 한다:\n%s", got)
	}
}
