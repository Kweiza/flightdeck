package service

import (
	"context"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/store"
)

// /clear 뒤 배너의 재료(SessionResult.PredecessorClaims): 띄움이 그 창의 새 방문을 증명해 열었을 때만, 같은 창의 앞 방문 대화들의 카드(같은
// 계정 · 같은 기기)가 쥔 선점과 넘겨받기 판정(judge.TakeVerdict - 쓰기와 같은 함수)이다. 표시 전용이라 원장을 쓰지 않는다.

// predsOf 는 배너 칸을 항목 → 거절 사유(빈 글이면 넘겨받기가 선다)로 편다.
func predsOf(res SessionResult) map[string]string {
	out := map[string]string{}
	for _, c := range res.PredecessorClaims {
		out[c.Item] = c.Refused
	}
	return out
}

// derivedFailedAxis 는 res 의 파생 실패에 축 axis 가 있나다.
func derivedFailedAxis(res SessionResult, axis string) bool {
	for _, f := range res.Failures {
		if f.Axis == axis {
			return true
		}
	}
	return false
}

// launchIn 은 주체 c 의 기기로 대화 cc 를 창 win 에 띄운다(cred 가 비면 그 창의 첫 띄움).
func (f ownerSvc) launchIn(t *testing.T, c context.Context, win, cc, cred string) SessionResult {
	t.Helper()
	yes := true
	res, err := f.s.OpenSession(c, OpenSessionInput{Project: "p", ProjectPath: f.repo, MachineID: "claimed", Hostname: "h", Worktree: f.repo,
		CCSessionID: cc, Harness: model.HarnessClaude, Attended: &yes, Window: win, WindowCred: cred})
	if err != nil {
		t.Fatal(err)
	}
	return res
}

// 같은 창의 /clear: 앞 대화(H)가 쥔 선점마다 넘겨받기가 선다(카드 · 워크트리 · 대화 표기를 싣는다). 원장은 그대로다.
func TestClearBannerOffersTheTakeOfThePriorVisitsClaims(t *testing.T) {
	f := newTakeFix(t)
	addItem(t, f.s, "p", "u", nil, nil)
	if _, err := f.s.Pick(f.devA, PickInput{Project: "p", SessionID: f.h, SessionCC: "cc-h", ItemID: "u"}); err != nil {
		t.Fatal(err)
	}
	before := f.ledgerOf(t, "t")
	res := f.launch(t, f.devA, "cc-r2", f.win.Cred)
	got := predsOf(res)
	if len(got) != 2 || got["t"] != "" || got["u"] != "" {
		t.Fatalf("앞 대화 선점 = %+v", res.PredecessorClaims)
	}
	for _, c := range res.PredecessorClaims {
		if c.Card != f.h || c.Project != "p" || c.Label != c.Item {
			t.Fatalf("후보 표기 %+v", c)
		}
	}
	if derivedFailedAxis(res, "predecessor-claims") {
		t.Fatalf("파생 실패: %+v", res.Failures)
	}
	// 세션 열기 자체의 사건(others)만 늘고 선점 · 판단 · 넘겨받기 · 실패 계측은 그대로다.
	if got := f.ledgerOf(t, "t"); got.holder != f.h || got.judgments != before.judgments || got.takes != 0 || got.claims != before.claims ||
		got.takeFail != 0 {
		t.Fatalf("배너 읽기가 원장을 썼다 %+v → %+v", before, got)
	}
	// 앞 방문이 둘이면(H → R → R2) 두 대화의 선점이 다 나온다 - 여기서는 R 이 쥔 것이 없어 H 의 것뿐이다. R 이 쥐면 R 의 것도 나온다.
	addItem(t, f.s, "p", "v", nil, nil)
	if _, err := f.s.Pick(f.devA, PickInput{Project: "p", SessionID: res.Session.ID, SessionCC: "cc-r2", ItemID: "v"}); err != nil {
		t.Fatal(err)
	}
	res3 := f.launch(t, f.devA, "cc-r3", f.win.Cred)
	if got := predsOf(res3); len(got) != 3 || got["v"] != "" || got["t"] != "" {
		t.Fatalf("앞 방문 둘의 선점 = %+v", res3.PredecessorClaims)
	}
}

// 새 방문을 열지 않은 띄움은 칸이 없다: compact · 같은 대화 재개(방문을 잇는다), 창을 증명 못 한 띄움(옛 훅 - 창 좌표 없음 · 증표 틀림),
// 그 창의 첫 띄움(새 증표 - 앞 방문이 없다), 띄움이 아닌 열기(MCP · CLI).
func TestClearBannerOnlyOnAProvenNewVisit(t *testing.T) {
	cases := map[string]func(f takeFix) SessionResult{
		"compact": func(f takeFix) SessionResult { return f.launch(t, f.devA, "cc-r", f.win.Cred) },
		"창 좌표 없음": func(f takeFix) SessionResult {
			yes := true
			res, err := f.s.OpenSession(f.devA, OpenSessionInput{Project: "p", ProjectPath: f.repo, MachineID: "claimed", Hostname: "h",
				Worktree: f.repo, CCSessionID: "cc-r2", Harness: model.HarnessClaude, Attended: &yes})
			if err != nil {
				t.Fatal(err)
			}
			return res
		},
		"증표 틀림": func(f takeFix) SessionResult { return f.launch(t, f.devA, "cc-r2", "fdw_wrong") },
		"새 창":   func(f takeFix) SessionResult { return f.launchIn(t, f.devA, "w00000000000000cc", "cc-r2", "") },
		"띄움 아님": func(f takeFix) SessionResult {
			res, err := f.s.OpenSession(f.devA, OpenSessionInput{Project: "p", ProjectPath: f.repo, MachineID: "claimed", Hostname: "h",
				Worktree: f.repo, CCSessionID: "cc-r2", Harness: model.HarnessClaude, Window: takeWinID, WindowCred: f.win.Cred})
			if err != nil {
				t.Fatal(err)
			}
			return res
		},
	}
	for name, open := range cases {
		t.Run(name, func(t *testing.T) {
			f := newTakeFix(t)
			if res := open(f); res.PredecessorClaims != nil || derivedFailedAxis(res, "predecessor-claims") {
				t.Fatalf("칸 = %+v · 실패 %+v", res.PredecessorClaims, res.Failures)
			}
		})
	}
}

// 판정은 넘겨받기 쓰기와 같은 함수다: 떠난 뒤 신호를 낸 앞 대화 · 다른 곳(증명 못 한 띄움)에 아직 열린 앞 대화의 선점은 넘겨받기 대신 그
// 거절 사유로 실리고, 같은 판정으로 쓰기도 거절된다. 쓰기 술어가 서는 것만 넘겨받기로 실린다.
func TestClearBannerUsesTheTakeVerdict(t *testing.T) {
	t.Run("떠난 뒤 신호", func(t *testing.T) {
		f := newTakeFix(t)
		if err := f.st.Tx(context.Background(), func(x *store.Tx) error { return x.Beat(f.h, model.SignalPrompt, time.Now()) }); err != nil {
			t.Fatal(err)
		}
		r2 := f.launch(t, f.devA, "cc-r2", f.win.Cred)
		// R 의 방문 동안 낸 신호는 R2 의 진입보다 앞이다 - 새 방문에게는 선다(띄움 순간의 배너에는 이 거절이 나올 수 없다: 새 방문이 늘 뒤다).
		if got := predsOf(r2); len(got) != 1 || got["t"] != "" {
			t.Fatalf("새 방문 뒤 = %+v", r2.PredecessorClaims)
		}
		// R2 의 방문 동안 H 가 다시 신호를 내면 쓰기는 holder_signaled 로 거절된다.
		if err := f.st.Tx(context.Background(), func(x *store.Tx) error { return x.Beat(f.h, model.SignalPrompt, time.Now()) }); err != nil {
			t.Fatal(err)
		}
		if _, err := f.take(f.devA, r2.Session.ID, "cc-r2", "t", f.win); refusedWhy(err) != judge.TakeHolderSignaled {
			t.Fatalf("쓰기 = %v", err)
		}
		// 배너의 판정도 같은 자리(R2 의 방문)에서 같은 사유다 - 넘겨받기로 싣지 않는다.
		preds, err := f.s.predecessorClaims(f.devA, f.session(t, r2.Session.ID), f.win, r2.Visit)
		if err != nil || len(preds) != 1 || preds[0].Refused != judge.TakeHolderSignaled {
			t.Fatalf("배너 판정 = %+v %v", preds, err)
		}
	})
	t.Run("다른 곳에 열림", func(t *testing.T) {
		f := newTakeFix(t)
		yes := true
		if _, err := f.s.OpenSession(f.devA, OpenSessionInput{Project: "p", ProjectPath: f.repo, MachineID: "claimed", Hostname: "h",
			Worktree: f.repo, CCSessionID: "cc-h", Harness: model.HarnessClaude, Attended: &yes}); err != nil {
			t.Fatal(err)
		}
		f.launch(t, f.devA, "cc-h", f.win.Cred)
		r2 := f.launch(t, f.devA, "cc-r2", f.win.Cred)
		if got := predsOf(r2); len(got) != 1 || got["t"] != judge.TakeHolderOpenElsewhere {
			t.Fatalf("다른 곳에 열린 H = %+v", r2.PredecessorClaims)
		}
		if _, err := f.take(f.devA, r2.Session.ID, "cc-r2", "t", f.win); refusedWhy(err) != judge.TakeHolderOpenElsewhere {
			t.Fatalf("쓰기 = %v", err)
		}
	})
}

// 이 창의 앞 대화가 아닌 선점은 말하지 않는다: 다른 창으로 옮겨 열린 앞 대화(other_window), 같은 계정의 다른 기기가 쥔 선점(같은 창 글 · 같은
// 대화 id 여도), 다른 창에서만 산 대화의 선점.
func TestClearBannerStaysWithinThisWindowAndDevice(t *testing.T) {
	t.Run("다른 창으로 옮긴 앞 대화", func(t *testing.T) {
		f := newTakeFix(t)
		f.launchIn(t, f.devA, "w00000000000000cc", "cc-h", "")
		r2 := f.launch(t, f.devA, "cc-r2", f.win.Cred)
		if r2.PredecessorClaims != nil {
			t.Fatalf("다른 창에서 다시 열린 H 의 선점이 실렸다: %+v", r2.PredecessorClaims)
		}
	})
	t.Run("다른 기기", func(t *testing.T) {
		f := newTakeFix(t)
		// 같은 계정의 다른 기기 m-a2 에서: 같은 창 글 takeWinID 로 대화 cc-h(같은 대화 id) · cc-z 를 띄워 선점을 쥐고 /clear 한다.
		addItem(t, f.s, "p", "o", nil, nil)
		addItem(t, f.s, "p", "o2", nil, nil)
		h2 := f.launch(t, f.devA2, "cc-h", "")
		if _, err := f.s.Pick(f.devA2, PickInput{Project: "p", SessionID: h2.Session.ID, SessionCC: "cc-h", ItemID: "o"}); err != nil {
			t.Fatal(err)
		}
		z := f.launch(t, f.devA2, "cc-z", h2.WindowCred)
		if got := predsOf(z); len(got) != 1 || got["o"] != "" {
			t.Fatalf("다른 기기 자기 창의 배너 = %+v", z.PredecessorClaims)
		}
		if _, err := f.s.Pick(f.devA2, PickInput{Project: "p", SessionID: z.Session.ID, SessionCC: "cc-z", ItemID: "o2"}); err != nil {
			t.Fatal(err)
		}
		r2 := f.launch(t, f.devA, "cc-r2", f.win.Cred)
		if got := predsOf(r2); len(got) != 1 || got["t"] != "" {
			t.Fatalf("이 기기 창의 배너에 다른 기기 선점이 섞였다: %+v", r2.PredecessorClaims)
		}
		// 후보 읽기 자체도 이 기기만 본다(판정의 other_device 거름과 따로 - 두 겹을 따로 잰다).
		var cands []store.ConversationClaim
		if err := f.st.ReadSnapTx(f.devA, func(x *store.Tx) error {
			var err error
			cands, err = x.WindowPredecessorClaims(r2.Session.ID, takeWinID, r2.Visit)
			return err
		}); err != nil || len(cands) != 1 || cands[0].Item != "t" || cands[0].Card != f.h {
			t.Fatalf("후보 = %+v %v", cands, err)
		}
	})
	t.Run("다른 창의 대화", func(t *testing.T) {
		f := newTakeFix(t)
		addItem(t, f.s, "p", "q", nil, nil)
		q := f.launchIn(t, f.devA, "w00000000000000cc", "cc-q", "")
		if _, err := f.s.Pick(f.devA, PickInput{Project: "p", SessionID: q.Session.ID, SessionCC: "cc-q", ItemID: "q"}); err != nil {
			t.Fatal(err)
		}
		r2 := f.launch(t, f.devA, "cc-r2", f.win.Cred)
		if got := predsOf(r2); len(got) != 1 || got["t"] != "" {
			t.Fatalf("다른 창 대화의 선점이 섞였다: %+v", r2.PredecessorClaims)
		}
	})
}

// 후보가 상한을 넘으면 칸 없이 파생 실패 predecessor-claims 다(잘린 목록을 전부로 내지 않는다) - 세션은 그대로 열린다.
func TestClearBannerOverCapFailsTheAxis(t *testing.T) {
	f := newTakeFix(t)
	addItem(t, f.s, "p", "u", nil, nil)
	if _, err := f.s.Pick(f.devA, PickInput{Project: "p", SessionID: f.h, SessionCC: "cc-h", ItemID: "u"}); err != nil {
		t.Fatal(err)
	}
	old := store.ConversationClaimsMax
	store.ConversationClaimsMax = 1
	t.Cleanup(func() { store.ConversationClaimsMax = old })
	res := f.launch(t, f.devA, "cc-r2", f.win.Cred)
	if res.PredecessorClaims != nil || !derivedFailedAxis(res, "predecessor-claims") || res.Session.ID == "" || res.Visit == 0 {
		t.Fatalf("상한 넘음 = 칸 %+v · 실패 %+v · 세션 %q 방문 %d", res.PredecessorClaims, res.Failures, res.Session.ID, res.Visit)
	}
}

// session 은 카드 id 의 세션 행이다.
func (f ownerSvc) session(t *testing.T, id string) model.Session {
	t.Helper()
	var s model.Session
	if err := f.st.Tx(context.Background(), func(x *store.Tx) error {
		var err error
		s, err = x.GetSession(id)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return s
}
