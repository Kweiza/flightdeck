package mcpsrv

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/lang"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/service"
	"github.com/kweiza/flightdeck/internal/store"
)

func convCard(id, cc, wt string, paths ...string) service.SessionCard {
	return service.SessionCard{
		View: model.SessionView{
			Session: model.Session{ID: id, CCSessionID: cc, Worktree: wt, State: "active"},
			Paths:   paths,
		},
	}
}

func TestRenderBoardShowsSplitBanner(t *testing.T) {
	now := time.Now()
	v := service.BoardView{
		Project: model.Project{ID: "p"}, At: now, Window: 2 * time.Hour,
		Splits: []judge.SplitReport{{
			CCSessionID: "cc-a", MachineID: "m", Root: "/repo",
			Recorded: []string{"/repo", "/repo/sub"}, SessionIDs: []string{"s1", "s2"},
		}},
	}
	out := RenderBoard(v, BoardRenderOptions{Now: now})
	if !strings.Contains(out, "상하위 경로로 갈렸다") {
		t.Fatalf("갈림 배너가 없다:\n%s", out)
	}
	if !strings.Contains(out, "정규화") {
		t.Fatalf("배너가 원인을 안 말한다 — 증상만 내면 다음 사람이 또 조사한다:\n%s", out)
	}
}

// 대조 단정 — 갈림이 없으면 배너가 **없어야** 한다.
// 항상 찍으면 배너가 배경이 되고, 배경은 아무도 안 읽는다.
func TestRenderBoardSilentWhenNoSplit(t *testing.T) {
	now := time.Now()
	v := service.BoardView{Project: model.Project{ID: "p"}, At: now, Window: 2 * time.Hour}
	out := RenderBoard(v, BoardRenderOptions{Now: now})
	if strings.Contains(out, "상하위 경로로 갈렸다") {
		t.Fatalf("갈림이 없는데 배너가 떴다:\n%s", out)
	}
}

// splitBanner 는 보고 수가 아니라 **서로 다른 cc 수**를 센다.
// 픽스처가 보고를 늘 1건만 넣으면 두 수가 같아서 이 로직이 무시험이 된다
// (검토가 뮤테이션으로 확인 — len(reports) 로 바꿔도 초록이었다).
func TestSplitBannerCountsConversationsNotReports(t *testing.T) {
	now := time.Now()
	v := service.BoardView{
		Project: model.Project{ID: "p"}, At: now, Window: 2 * time.Hour,
		// 같은 대화(cc-a)가 트리 둘에서 각각 안 접힌 모양 — 보고는 2건, 대화는 1개다.
		Splits: []judge.SplitReport{
			{CCSessionID: "cc-a", MachineID: "m", Root: "/repo",
				Recorded: []string{"/repo", "/repo/sub"}, SessionIDs: []string{"s1", "s2"}},
			{CCSessionID: "cc-a", MachineID: "m", Root: "/other",
				Recorded: []string{"/other", "/other/sub"}, SessionIDs: []string{"s3", "s4"}},
		},
	}
	out := RenderBoard(v, BoardRenderOptions{Now: now})
	if !strings.Contains(out, "대화 1개") {
		t.Fatalf("보고 2건이 전부 같은 cc 인데 배너가 대화 1개라고 안 한다 — "+
			"보고 수를 그대로 세면 이 배너가 고치려던 부풀림을 스스로 저지른다:\n%s", out)
	}
	if strings.Contains(out, "대화 2개의 카드가 상하위") {
		t.Fatalf("배너가 보고 수(2)를 대화 수로 냈다:\n%s", out)
	}
}

// TestRenderBoardDetailShowsAckReach 는 boardDetailFoot 이 v.AckReach 를 detail
// 꼬리에 내는지 잠근다(§10, prescribe_reach.go). 이 한 줄이 없어도 store·service
// 시험은 전부 초록이다 — 값이 정확히 계산되고 BoardView 까지 배선돼도, 화면에 내는
// 마지막 한 줄이 없으면 이 지표는 아무에게도 안 보인다.
//
// ★ 문장을 **통째로** 대조한다("26"·"4" 가 어딘가에 있는지만 보던 앞선 판은
// `printf` 인자 순서를 뒤바꿔도(예: `r.Reachable, r.Emitted, r.Acked`) 숫자 집합이
// 같아 안 잡혔다 — 검토가 뮤테이션으로 확인한 결함이다. 여섯 필드도 26/4/3 · 9/5/2 로
// 서로 다르게 둬 순서가 바뀌거나 두 구간이 뒤집히면 문장 자체가 달라지게 한다.
//
// ★ Window 를 일부러 **24시간이 아닌** 30시간으로 둔다. 운영값과 같은 값을 쓰면
// 렌더러가 구간을 문자열로 박아 넣어도(즉 v.AckReach.Window 를 안 읽어도) 초록이라,
// 상수를 바꾸는 날 문구만 조용히 낡는다 — render.go 의 창 문구 규율이 막으려는 것이 그것이다.
func TestRenderBoardDetailShowsAckReach(t *testing.T) {
	now := time.Now()
	cards := []service.SessionCard{convCard("s1", "cc-a", "/repo", "a.go")}
	v := service.BoardView{
		Project: model.Project{ID: "p"}, At: now, Window: 2 * time.Hour,
		Sessions: cards,
		AckReach: &service.AckReach{
			AllTime: service.AckCounts{Emitted: 26, Reachable: 4, Acked: 3},
			Recent:  service.AckCounts{Emitted: 9, Reachable: 5, Acked: 2},
			Window:  30 * time.Hour,
		},
	}
	got := RenderBoard(v, BoardRenderOptions{Now: now, Detail: true})
	// 최근 벌이 먼저다 — "지금 규율"을 묻는 쪽이 이것이고, 전 역사는 배경이다.
	wantRecent := "확인율 최근 1일 6시간 — 발화 대화 9 · 그중 ack 이 닿을 수 있는 대화 5 · 실제 ack 2 " +
		"(앞 두 수가 크게 다르면 처방을 받고 판단을 안 남긴 대화가 그만큼이다)"
	if !strings.Contains(got, wantRecent) {
		t.Fatalf("최근 구간 확인율 줄이 기대 문장과 다르다.\nwant 포함: %q\ngot:\n%s", wantRecent, got)
	}
	// ★ 전 역사 줄은 **자기가 무엇인지 말해야 한다.** 구간 라벨 없이 세 수만 있으면
	// 다음 사람이 그것을 "지금 값"으로 읽는다 — 이 항목이 고치려던 결함 자체다.
	wantAll := "확인율 전 역사 — 발화 대화 26 · 그중 ack 이 닿을 수 있는 대화 4 · 실제 ack 3 " +
		"(분모가 단조 증가한다 — 추세로만 읽어라)"
	if !strings.Contains(got, wantAll) {
		t.Fatalf("전 역사 확인율 줄이 기대 문장과 다르다.\nwant 포함: %q\ngot:\n%s", wantAll, got)
	}

	// 대조 ② — 전 역사 Emitted==0 이면(처방이 아예 안 떴으면) 지표 자체가 의미 없으므로
	// 아무것도 안 찍는다(`r.AllTime.Emitted > 0` 가드). "want: 0" 이 "안 나왔다"가 아니라
	// "판정을 못 했다"로 새는 것을 막는 자리라 반드시 함께 잠근다.
	// 최근만 0인 경우는 침묵하지 않는다 — 그것은 "이 구간에 처방이 없었다"는 사실이다.
	v.AckReach = &service.AckReach{Window: 30 * time.Hour}
	zeroGot := RenderBoard(v, BoardRenderOptions{Now: now, Detail: true})
	if strings.Contains(zeroGot, "확인율") {
		t.Fatalf("발화 0건(AllTime.Emitted==0)인데 확인율 줄이 찍혔다:\n%s", zeroGot)
	}

	// 대조 ③ — 전 역사는 있는데 **최근만 0**이면 침묵하지 않는다. 그 0 은 "이 구간에 처방이
	// 없었다"는 사실이고, 접으면 "안 나왔다"와 "못 쟀다"가 화면에서 같아진다.
	//
	// ★ 이 갈래가 없으면 게이트를 AllTime→Recent 로 바꾸는 변이가 살아남는다. 그 변이가
	// 들어가면 주말이나 배포 직후처럼 최근 처방이 0인 프로젝트에서 확인율 **두 줄이 통째로
	// 사라져**, 전 역사 수치조차 안 보인다 — 대조 ②가 잠근 것과 정반대 방향의 침묵이다.
	v.AckReach = &service.AckReach{
		AllTime: service.AckCounts{Emitted: 26, Reachable: 4, Acked: 3},
		Recent:  service.AckCounts{},
		Window:  30 * time.Hour,
	}
	quietGot := RenderBoard(v, BoardRenderOptions{Now: now, Detail: true})
	wantQuiet := "확인율 최근 1일 6시간 — 발화 대화 0 · 그중 ack 이 닿을 수 있는 대화 0 · 실제 ack 0 " +
		"(앞 두 수가 크게 다르면 처방을 받고 판단을 안 남긴 대화가 그만큼이다)"
	if !strings.Contains(quietGot, wantQuiet) {
		t.Fatalf("최근 구간 처방이 0인데 그 줄이 안 찍혔다 — 0(안 나왔다)이 침묵(못 쟀다)으로 샜다.\n"+
			"want 포함: %q\ngot:\n%s", wantQuiet, quietGot)
	}
	if !strings.Contains(quietGot, "확인율 전 역사 — 발화 대화 26") {
		t.Fatalf("최근이 0이라고 전 역사 줄까지 사라졌다:\n%s", quietGot)
	}
}

// 같은 대화의 다른 카드가 쥔 선점은 배너 한 줄(없으면 빈 글)이고, 보드는 부른 카드 `*` 와 같은 주인 카드 `+` 를 가른다(DESIGN 「선점의 주인은 대화다」).
func TestConversationClaimsLineAndSameOwnerMark(t *testing.T) {
	if got := ConversationClaimsLine(nil); got != "" {
		t.Fatalf("선점이 없는데 줄을 냈다: %q", got)
	}
	got := ConversationClaimsLine([]store.ConversationClaim{{Project: "p", Item: "x", Label: "x", Card: "01ABCDEFGHJK", Worktree: "main"}})
	if !strings.HasPrefix(got, "같은 대화의 다른 카드가 쥔 선점") || !strings.Contains(got, "x(01ABCDEF… · main)") {
		t.Fatalf("같은 대화 선점 줄 = %q", got)
	}

	now := time.Now()
	self, sib, other := convCard("s-self", "cc-a", "/w/x"), convCard("s-sib", "cc-a", "/w"), convCard("s-other", "cc-b", "/w")
	self.IsSelf, sib.SameOwner = true, true
	for i, c := range []*service.SessionCard{&self, &sib, &other} {
		c.View.Claims = []string{"item-" + string(rune('a'+i))} // 선점 없는 카드는 보드가 안 낸다
	}
	out := RenderBoard(service.BoardView{Project: model.Project{ID: "p"}, At: now, Window: 2 * time.Hour,
		Sessions: []service.SessionCard{self, sib, other}}, BoardRenderOptions{Now: now})
	for id, mark := range map[string]string{"s-self": "*", "s-sib": "+", "s-other": " "} {
		if !strings.Contains(out, mark+ShortID(id)) {
			t.Errorf("%s 카드의 표지가 %q 가 아니다:\n%s", id, mark, out)
		}
	}
}

// 다른 프로젝트에서 쥔 선점에는 「여기서 finish · leave」를 안 붙이고 따로 낸다 - 이 카드의 프로젝트에서 그 id 를 부르면 다른 항목이다.
func TestConversationClaimsLineSplitsOtherProjects(t *testing.T) {
	got := ConversationClaimsLine([]store.ConversationClaim{
		{Project: "p", Item: "x", Label: "x", Card: "01ABCDEFGHJK", Worktree: "main"},
		{Project: "q", Item: "y", Label: "q/y", Card: "01ZYXWVUTSRQ", Worktree: "wt"},
	})
	lines := strings.Split(got, "\n")
	if len(lines) != 2 {
		t.Fatalf("같은 프로젝트 · 다른 프로젝트 두 줄이어야 한다: %q", got)
	}
	if !strings.Contains(lines[0], "여기서 finish · leave") || !strings.Contains(lines[0], "x(01ABCDEF… · main)") || strings.Contains(lines[0], "q/y") {
		t.Fatalf("같은 프로젝트 줄 = %q", lines[0])
	}
	if !strings.Contains(lines[1], "다른 프로젝트") || !strings.Contains(lines[1], "q/y(01ZYXWVU… · wt)") || strings.Contains(lines[1], "여기서 finish") {
		t.Fatalf("다른 프로젝트 줄 = %q", lines[1])
	}
	if only := ConversationClaimsLine([]store.ConversationClaim{{Project: "q", Item: "y", Label: "q/y", Card: "01ZYXWVUTSRQ"}}); strings.Contains(only, "여기서 finish") {
		t.Fatalf("다른 프로젝트 선점만 있는데 「여기서 finish」가 붙었다: %q", only)
	}
}

// finish 의 「남은 선점이 없다」는 이 카드 것(StillHeld)과 같은 대화의 다른 카드 것(ConversationHeld)이 둘 다 빈 목록일 때만이다. 다른 카드
// 것을 못 읽었으면(nil) 그렇다고 말하고, 남았으면 이름을 부른다. 형제가 끝낸 선점의 쥔 카드에 남은 레인 · 줄 행도 알린다.
func TestFinishSaysNoClaimsLeftOnlyWhenTheConversationHasNone(t *testing.T) {
	none := []string{}
	empty := []store.ConversationClaim{}
	left := []store.ConversationClaim{{Project: "p", Item: "y", Label: "y", Card: "01ABCDEFGHJK", Worktree: "repo"}}
	for name, c := range map[string]struct {
		conv     *[]store.ConversationClaim
		want     string
		mustNot  string
		wantList bool
	}{
		"둘 다 없음":     {&empty, "남은 선점이 없다", "", false},
		"다른 카드 못 읽음": {nil, "이 응답이 못 읽었다", "남은 선점이 없다", false},
		"다른 카드에 남았다": {&left, "이 카드가 쥔 항목은 이제 0건이다", "남은 선점이 없다", true},
	} {
		out := RenderFinish(service.FinishResult{StillHeld: &none, ConversationHeld: c.conv})
		if !strings.Contains(out, c.want) || (c.mustNot != "" && strings.Contains(out, c.mustNot)) {
			t.Errorf("%s: %q 가 있고 %q 가 없어야 한다:\n%s", name, c.want, c.mustNot, out)
		}
		if got := strings.Contains(out, "y(01ABCDEF… · repo)"); got != c.wantList {
			t.Errorf("%s: 같은 대화의 남은 선점 이름 = %v:\n%s", name, got, out)
		}
	}
	out := RenderFinish(service.FinishResult{StillHeld: &none, ConversationHeld: &empty, HolderCard: "01ZYXWVUTSRQ", HolderWorktree: "wt-x",
		HolderLanes: []string{"lane"}, HolderQueued: true})
	if !strings.Contains(out, "다른 카드 01ZYXWVU…(워크트리 wt-x) 가 쥔 선점을 이 카드에서 닫았다") ||
		!strings.Contains(out, "그 카드에 레인 lane · 랜딩 줄 행이 남았다") || !strings.Contains(out, "fd land --leave") {
		t.Fatalf("쥔 카드에 남은 레인 · 줄 행을 안 알렸다:\n%s", out)
	}
	// 형제의 finish 는 쥔 카드에 레인 · 줄 행이 없어도 그 카드의 선점을 닫았다고 말한다 - 조용한 성공이 없다. 형제가 아니면(HolderCard 빔)
	// 그 줄이 없다.
	quiet := RenderFinish(service.FinishResult{StillHeld: &none, ConversationHeld: &empty, HolderCard: "01ZYXWVUTSRQ", HolderWorktree: "wt-x"})
	if !strings.Contains(quiet, "다른 카드 01ZYXWVU…(워크트리 wt-x) 가 쥔 선점을 이 카드에서 닫았다") || strings.Contains(quiet, "그 카드에") {
		t.Fatalf("레인 · 줄 없는 형제 finish 가 쥔 카드를 안 말했다(또는 없는 남은 것을 말했다):\n%s", quiet)
	}
	if own := RenderFinish(service.FinishResult{StillHeld: &none, ConversationHeld: &empty}); strings.Contains(own, "이 카드에서 닫았다") {
		t.Fatalf("제 선점의 finish 에 형제 줄이 섰다:\n%s", own)
	}
	// 새 줄은 영어 표가 줄 전체를 옮긴다(쥔 카드 줄 두 꼴 · 남은 것 꼴 셋 · 대화 선점 줄 · 못 읽음 줄).
	for _, r := range []service.FinishResult{
		{StillHeld: &none, ConversationHeld: &left, HolderCard: "01ZYXWVUTSRQ", HolderWorktree: "wt-x", HolderLanes: []string{"lane"}, HolderQueued: true},
		{StillHeld: &none, HolderCard: "01ZYXWVUTSRQ", HolderLanes: []string{"lane", "env:db"}},
		{StillHeld: &none, HolderCard: "01ZYXWVUTSRQ", HolderWorktree: "wt x", HolderQueued: true},
		{StillHeld: &none, HolderCard: "01ZYXWVUTSRQ"},
	} {
		for _, ln := range strings.Split(RenderFinish(r), "\n") {
			if strings.Contains(ln, "01ZYXWVU") || strings.Contains(ln, "그 카드에") || strings.Contains(ln, "0건이다") || strings.Contains(ln, "같은 대화") ||
				strings.Contains(ln, "주인은 이 대화다") {
				if en := lang.English.Text(ln); lang.HasHangul(en) {
					t.Errorf("영어 표가 못 옮긴 줄: %q", en)
				}
			}
		}
	}
}

// 형제의 leave(HolderCard)도 finish 와 같은 꼴로 쥔 카드를 말한다 - 항목 id 를 잘못 넣은 병렬 작업자의 leave 가 조용히 성공하지 않게.
// 제 선점의 leave 에는 그 줄이 없고, 새 줄은 영어 표가 줄 전체를 옮긴다(워크트리 있음 · 없음 두 꼴). 줄은 꼴마다 정확히 한 번 서는지 먼저
// 잰다 - 못 찾았을 때 번역 검사를 건너뛰면 줄이 사라져도 지난다.
func TestSiblingLeaveNamesTheHolderCard(t *testing.T) {
	if own := RenderLeave(service.ClaimLeaveResult{Items: []string{"x"}}); strings.Contains(own, "다른 카드") {
		t.Fatalf("제 선점의 leave 에 형제 줄이 섰다:\n%s", own)
	}
	for _, c := range []struct {
		res  service.ClaimLeaveResult
		want string
	}{
		{service.ClaimLeaveResult{Items: []string{"x"}, HolderCard: "01ZYXWVUTSRQ", HolderWorktree: "wt-x"},
			"★ 같은 대화의 다른 카드 01ZYXWVU…(워크트리 wt-x) 가 쥔 선점을 이 카드에서 놓았다."},
		{service.ClaimLeaveResult{Items: []string{"x"}, HolderCard: "01ZYXWVUTSRQ", HolderWorktree: "wt x"},
			"★ 같은 대화의 다른 카드 01ZYXWVU…(워크트리 wt x) 가 쥔 선점을 이 카드에서 놓았다."},
		{service.ClaimLeaveResult{Items: []string{"x"}, HolderCard: "01ZYXWVUTSRQ"},
			"★ 같은 대화의 다른 카드 01ZYXWVU… 가 쥔 선점을 이 카드에서 놓았다."},
	} {
		var lines []string
		for _, ln := range strings.Split(RenderLeave(c.res), "\n") {
			if strings.Contains(ln, "01ZYXWVU") {
				lines = append(lines, ln)
			}
		}
		if len(lines) != 1 || lines[0] != c.want {
			t.Errorf("형제 leave 의 쥔 카드 줄 = %q (기대 정확히 한 번 %q)", lines, c.want)
			continue
		}
		if en := lang.English.Text(lines[0]); lang.HasHangul(en) || !strings.Contains(en, "released a claim held by") {
			t.Errorf("영어 표가 못 옮긴 줄: %q", en)
		}
	}
}

// 섞인 판의 leave 응답: 형제 leave 의 쥔 카드 칸(holder_card · holder_worktree)은 서버 · 클라이언트가 둘 다 이 칸을 아는 판일 때만 줄이 된다.
// 옛 서버(칸 없음)의 응답을 새 클라이언트가 읽으면 놓은 항목 · 판단은 그대로 내고 형제 줄만 안 선다(서버가 안 보냈다 - 지어내지 않는다).
// 새 서버의 응답을 옛 클라이언트(칸을 모르는 꼴)가 읽어도 해석이 깨지지 않고 놓은 항목 · 세션 · 판단이 그대로다(칸은 버려진다). 클라이언트의
// 해석은 json.Unmarshal 이라 모르는 칸을 거절하지 않는다(cmd/fd 의 leave · mcpbackend). 아래 「옛 클라이언트」는 이미 깔린 0.110.0 판의
// 해석(cmd/fd leaveClaim 의 비엄격 json.Unmarshal, 칸 · 태그가 이 판과 같은 세 칸 구조체)을 손으로 옮긴 꼴이다 - 이 판의 클라이언트 경로를
// 지나지 않으므로, 그 판의 해석이 엄격(decodeStrict)이었다면 이 시험은 그 깨짐을 못 잰다(전제는 그 판의 코드로 확인한 사실이다).
func TestLeaveHolderCardAcrossMixedVersions(t *testing.T) {
	var fromOld service.ClaimLeaveResult
	if err := json.Unmarshal([]byte(`{"items":["x"],"session":"S1","judgment_id":"J1"}`), &fromOld); err != nil {
		t.Fatal(err)
	}
	if out := RenderLeave(fromOld); !strings.Contains(out, "· x — **open 으로 돌아갔다**") || !strings.Contains(out, "판단 J1 에 남겼다") ||
		strings.Contains(out, "다른 카드") {
		t.Fatalf("옛 서버 응답의 새 클라이언트 렌더:\n%s", out)
	}

	raw, err := json.Marshal(service.ClaimLeaveResult{Items: []string{"x"}, Session: "S2", JudgmentID: "J2", HolderCard: "S1", HolderWorktree: "wt-x"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"holder_card":"S1"`) || !strings.Contains(string(raw), `"holder_worktree":"wt-x"`) {
		t.Fatalf("새 서버 응답에 쥔 카드 칸이 없다: %s", raw)
	}
	// 옛 클라이언트(0.110.0)의 ClaimLeaveResult 꼴 그대로다.
	var oldClient struct {
		Items      []string `json:"items"`
		Session    string   `json:"session"`
		JudgmentID string   `json:"judgment_id"`
	}
	if err := json.Unmarshal(raw, &oldClient); err != nil || strings.Join(oldClient.Items, ",") != "x" || oldClient.Session != "S2" || oldClient.JudgmentID != "J2" {
		t.Fatalf("새 서버 응답의 옛 클라이언트 해석: %+v %v", oldClient, err)
	}
	// 자기 선점의 leave(칸이 빈 응답)는 새 서버도 칸을 안 싣는다 - 옛 서버 응답과 같은 꼴이다.
	if own, err := json.Marshal(service.ClaimLeaveResult{Items: []string{"x"}, Session: "S2", JudgmentID: "J2"}); err != nil || strings.Contains(string(own), "holder_") {
		t.Fatalf("자기 선점 leave 응답에 쥔 카드 칸이 섰다: %s %v", own, err)
	}
}

// 같은 프로세스 MCP 의 거절 렌더도 응답 전용 덧말(RefusedError.Note)을 사유 뒤에 싣는다 - REST 의 refused 메시지와 같은 글이다.
func TestRefusalRenderCarriesTheResponseOnlyNote(t *testing.T) {
	out := (&Server{}).errText("pick", &service.RefusedError{What: "claim leave", Reason: "r", Note: judge.HeldWorktreeNote("wt-x"), Guidance: "g"})
	if !strings.Contains(out, "r 쥔 카드의 워크트리: wt-x.") {
		t.Fatalf("같은 프로세스 MCP 의 거절이 응답 전용 덧말을 안 실었다:\n%s", out)
	}
	// 선점 거절(claim_held)도 REST 와 같은 글(Message - 쥔 카드의 워크트리까지) · 같은 처방(Guidance)이다.
	held := &store.ClaimHeldError{Project: "p", ItemID: "x", Holder: "S1", Reason: "r", Sibling: true, HolderWorktree: "wt-x"}
	if out := (&Server{}).errText("pick", held); out != RenderRefusal("pick", held.Message(), held.Guidance()) ||
		!strings.Contains(out, judge.HeldWorktreeNote("wt-x")) || !strings.Contains(out, judge.SiblingClaimGuidance("p", "x")) {
		t.Fatalf("같은 프로세스 MCP 의 선점 거절:\n%s", out)
	}
}

// /clear 뒤 배너의 앞 대화 선점 줄: 넘겨받기가 이 카드로 선 것은 칠 명령(judge.TakeCommand - 대상 프로젝트를 싣는다)을, 판정은 서는데 이
// 카드의 프로젝트 범위 밖인 것은 「그 프로젝트 디렉토리에서」 갈래의 칠 명령을, 거절될 것은 넘겨받기 · 회수 명령 없이 넘겨받기 거절(409)과
// 같은 글의 사유와 회수 앞 처방(judge.TakeRefusalOf 의 Lead - holder_signaled 의 /mcp 재연결 같은 그 사유의 길)을 낸다(묻지 않은 배너는 회수
// 명령을 싣지 않는다). 회수 앞 처방이 없는 사유는 사유만이다. 칸이 없으면 줄이 없다. 갈래마다 상한을 넘으면 「외 n건」이다. 머리줄은 영어로
// 옮겨진다.
func TestPredecessorClaimsLines(t *testing.T) {
	if got := PredecessorClaimsLines(nil); got != "" {
		t.Fatalf("칸 없음 = %q", got)
	}
	c := func(project, item, label, refused string) service.PredecessorClaim {
		return service.PredecessorClaim{ConversationClaim: store.ConversationClaim{Project: project, Item: item, Label: label,
			Card: "01HCARDAAAAAA", Worktree: "wt-h"}, Refused: refused}
	}
	out := PredecessorClaimsLines([]service.PredecessorClaim{c("p", "a", "a", ""), c("q", "b", "q/b", ""),
		c("r", "d", "r/d", judge.TakeOutOfScope), c("p", "e", "e", judge.TakeHolderOpenElsewhere),
		c("r", "f", "r/f", judge.TakeHolderSignaled), c("p", "g", "g", judge.TakeHolderUnseen)})
	lines := strings.Split(out, "\n")
	if len(lines) != 9 || !strings.Contains(lines[0], "2건") || !strings.Contains(lines[3], "1건") || !strings.Contains(lines[3], "그 프로젝트 디렉토리에서") ||
		!strings.Contains(lines[5], "넘겨받을 수 없는 것 3건") {
		t.Fatalf("줄 꼴:\n%s", out)
	}
	for i, it := range []struct {
		at                   int
		project, item, label string
	}{{1, "p", "a", "a"}, {2, "q", "b", "q/b"}, {4, "r", "d", "r/d"}} {
		want := "`" + judge.TakeCommand(it.project, it.item) + "`"
		if l := lines[it.at]; !strings.Contains(l, want) || !strings.HasPrefix(l, "  "+it.label+"(01HCARDA… · wt-h): ") {
			t.Fatalf("넘겨받기 줄 %d %q - %s 가 없다", i, l, want)
		}
	}
	for i, r := range []struct {
		line, why, project, item, must string
	}{{lines[6], judge.TakeHolderOpenElsewhere, "p", "e", "그 창에서 이어 하거나"}, {lines[7], judge.TakeHolderSignaled, "r", "f", "/mcp 로 다시 연결"},
		{lines[8], judge.TakeHolderUnseen, "p", "g", ""}} {
		rt := judge.TakeRefusalOf(r.why, r.project, r.item)
		want := rt.Reason
		if r.must != "" {
			want += " - " + rt.Lead
			// 409 의 처방(Guidance)은 같은 회수 앞 처방에 회수 줄을 잇는다 - 배너와 거절 답이 같은 글에서 나온다.
			if g := rt.Guidance(); !strings.Contains(rt.Lead, r.must) || !strings.HasPrefix(g, rt.Lead+". 아니면 ") || !strings.HasSuffix(g, rt.Reclaim) ||
				!strings.Contains(g, judge.ReclaimCommand(r.project, r.item)) {
				t.Fatalf("거절 글 %d: Lead %q · Guidance %q", i, rt.Lead, g)
			}
		}
		if !strings.HasSuffix(r.line, want) || strings.Contains(r.line, "--take") ||
			strings.Contains(r.line, judge.ReclaimCommand(r.project, r.item)) || strings.Contains(r.line, "claim release") || strings.Contains(r.line, "회수") {
			t.Fatalf("거절 줄 %d %q - 사유와 회수 앞 처방만 싣고 회수 명령은 없어야 한다(want 꼬리 %q)", i, r.line, want)
		}
	}
	var many []service.PredecessorClaim
	for i := 0; i < PredecessorClaimsMax+3; i++ {
		many = append(many, c("p", "x", "x", ""))
	}
	ls := strings.Split(PredecessorClaimsLines(many), "\n")
	if len(ls) != PredecessorClaimsMax+2 || !strings.Contains(ls[len(ls)-1], "외 3건") {
		t.Fatalf("상한 줄 %q", ls)
	}
	for _, l := range []string{lines[0], lines[3], lines[5], lines[6], lines[7], lines[8], ls[len(ls)-1]} {
		if en := lang.English.Text(l); lang.HasHangul(en) {
			t.Errorf("영어에 한글이 남았다: %q", en)
		}
	}
}

// 넘겨받기 거절의 사유 · 회수 앞 처방(judge.TakeRefusalOf 의 Reason · Lead)은 사유 코드마다 영어로 한글 없이 옮겨진다 - /clear 뒤 배너의 거절
// 줄(사유 - 처방)과 409 처방이 같은 글이다.
func TestTakeRefusalLinesTranslateWithoutHangul(t *testing.T) {
	for _, why := range []string{judge.TakeNothing, judge.TakeOtherWindow, judge.TakeHolderCurrent, judge.TakeHolderRelaunched, judge.TakeHolderSignaled,
		judge.TakeStaleVisit, judge.TakeNoWindow, judge.TakeWindowUnproven, judge.TakeNotCurrent, judge.TakeHolderOpenElsewhere, judge.TakeHolderUnseen,
		judge.TakeUndisclosed, judge.TakePast, judge.TakeNotDevice, judge.TakeOtherDevice, "zzz"} {
		r := judge.TakeRefusalOf(why, "p", "x")
		line := PredecessorClaimsLines([]service.PredecessorClaim{{ConversationClaim: store.ConversationClaim{Project: "p", Item: "x", Label: "x",
			Card: "01HCARDAAAAAA", Worktree: "wt-h"}, Refused: why}})
		for _, s := range []string{line, r.Reason, r.Lead, r.Guidance()} {
			if en := lang.English.Text(s); lang.HasHangul(en) {
				t.Errorf("%s: 영어에 한글이 남았다: %q", why, en)
			}
		}
	}
}
