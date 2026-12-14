package service

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/model"
)

// 세션 열기의 창 증표 · 방문(증분 046): 띄움 관측을 실은 기기 토큰 열기만 창을 적는다. 응답은 첫 띄움에만 증표 원값을 싣고(JSON 칸
// window_cred), 원장 · 사건에는 지문만 남는다. 기기는 토큰에서 온다 - 요청이 댄 machine_id 와 무관하고, 같은 계정의 다른 기기 · 다른 계정의
// 기기는 같은 창 글 · 남의 증표로 그 창을 증명하지 못한다.
func TestOpenSessionIssuesWindowCredOnlyForDeviceLaunches(t *testing.T) {
	f := newOwnerSvc(t)
	yes := true
	const win = "w00000000000000aa"
	open := func(c context.Context, cc, cred string, attended *bool) SessionResult {
		t.Helper()
		res, err := f.s.OpenSession(c, OpenSessionInput{Project: "p", ProjectPath: f.repo, MachineID: "claimed", Hostname: "h", Worktree: f.repo,
			CCSessionID: cc, Harness: model.HarnessClaude, Attended: attended, Window: win, WindowCred: cred})
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	count := func(q string) int {
		t.Helper()
		var n int
		if err := f.st.DB().QueryRow(q).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	// 띄움 관측 없는 열기(MCP · CLI)는 창을 안 건드린다.
	if res := open(f.devA, "cc-h", "", nil); res.WindowCred != "" || res.Visit != 0 || count(`SELECT count(*) FROM conversation_window`) != 0 {
		t.Fatalf("띄움 관측 없는 열기 = %q %d", res.WindowCred, res.Visit)
	}
	h := open(f.devA, "cc-h", "", &yes)
	if k, ok := auth.KindOf(h.WindowCred); !ok || k != auth.WindowCred || h.Visit == 0 {
		t.Fatalf("첫 띄움 = %q %d", h.WindowCred, h.Visit)
	}
	raw, err := json.Marshal(h)
	if err != nil || !strings.Contains(string(raw), `"window_cred":"`+h.WindowCred+`"`) {
		t.Fatalf("응답 JSON 에 window_cred 가 없다: %v", err)
	}
	if n := count(`SELECT count(*) FROM conversation_window WHERE machine_id = 'm-a'`); n != 1 {
		t.Fatalf("토큰의 기기 m-a 의 창 %d 행 - 요청의 machine_id 로 적었다", n)
	}
	if n := count(`SELECT count(*) FROM event WHERE payload LIKE '%` + h.WindowCred[4:] + `%'`); n != 0 {
		t.Fatalf("증표 원값이 사건 %d 행에 남았다", n)
	}
	// 같은 계정의 다른 기기도 그 창을 증명하지 못한다 - 제 기기의 새 창이다.
	other := open(f.devA2, "cc-h", h.WindowCred, &yes)
	if other.WindowCred == "" || other.WindowCred == h.WindowCred {
		t.Fatalf("다른 기기의 띄움 = %q", other.WindowCred)
	}
	// 증명된 /clear 는 새 방문이고 새 증표가 없다.
	r := open(f.devA, "cc-r", h.WindowCred, &yes)
	if r.WindowCred != "" || r.Visit <= h.Visit {
		t.Fatalf("증명된 /clear = %q %d(앞 방문 %d)", r.WindowCred, r.Visit, h.Visit)
	}
	if n := count(`SELECT count(*) FROM conversation_window WHERE revoked_seq IS NOT NULL`); n != 0 {
		t.Fatalf("폐기된 창 %d", n)
	}
	// 옛 훅(0.111 이하)의 띄움: 띄움 관측은 싣고 창은 안 싣는다 - 증명 안 된 방문 한 행이고 증표 · 방문 번호가 없다.
	oldHook, err := f.s.OpenSession(f.devA, OpenSessionInput{Project: "p", ProjectPath: f.repo, MachineID: "claimed", Hostname: "h", Worktree: f.repo,
		CCSessionID: "cc-r", Harness: model.HarnessClaude, Attended: &yes})
	if err != nil {
		t.Fatal(err)
	}
	if oldHook.WindowCred != "" || oldHook.Visit != 0 {
		t.Fatalf("옛 훅 꼴 띄움 = %q %d", oldHook.WindowCred, oldHook.Visit)
	}
	if n := count(`SELECT count(*) FROM conversation_visit WHERE machine_id = 'm-a' AND cc_session_id = 'cc-r' AND window_id IS NULL`); n != 1 {
		t.Fatalf("옛 훅 꼴 띄움의 증명 안 된 방문 %d 행", n)
	}
}
