package service

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/lang"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/store"
)

// 쥔 대화의 끝 관측 표시(보드 카드 · 선점 거절 · 넘겨받기 거절 · 사람 회수 화면). 표시 전용이다: 보는 주체의 계정 · 기기 범위 안 카드만 칸이
// 있고, 대화의 최신 방문의 끝만 보이며, 끝이 보여도 거절 · 처방은 같다(D2 · I6).

const (
	endWinZ  = "w00000000000000c1" // 쥔 대화 cc-z 가 처음 띄운 창
	endWinZ2 = "w00000000000000c2" // cc-z 를 다시 띄운 다른 창
)

// endViewFix 는 newTakeFix 위에 대화 cc-z(기기 m-a, 창 endWinZ - 열린 방문)가 항목 z 를 쥔 원장이다. H(cc-h)는 항목 t 를 쥔 채 그 창을 떠났다
// (같은 창에 R 이 들어왔다 - 창 떠남).
type endViewFix struct {
	takeFix
	z     string             // cc-z 의 카드
	zWin  store.LaunchWindow // 그 창의 좌표 · 증표
	webA  context.Context    // 같은 계정(소유자)의 화면 세션
	share context.Context    // 공용 토큰
}

func newEndViewFix(t *testing.T) endViewFix {
	t.Helper()
	f := endViewFix{takeFix: newTakeFix(t),
		webA:  auth.WithPrincipal(context.Background(), auth.Principal{Kind: auth.KindWeb, AccountID: store.OwnerAccountID, Role: auth.RoleAdmin}),
		share: auth.WithPrincipal(context.Background(), auth.Principal{Kind: auth.KindShared, Role: auth.RoleAdmin})}
	addItem(t, f.s, "p", "z", nil, nil)
	z := f.launchIn(t, f.devA, endWinZ, "cc-z", "")
	f.z, f.zWin = z.Session.ID, store.LaunchWindow{Window: endWinZ, Cred: z.WindowCred}
	if res, err := f.s.Pick(f.devA, PickInput{Project: "p", SessionID: f.z, SessionCC: "cc-z", ItemID: "z"}); err != nil || res.Mode != PickClaimed {
		t.Fatalf("z 의 선점: %+v %v", res.Mode, err)
	}
	return f
}

// endZ 는 cc-z 의 지금 방문(창 endWinZ)에 종료 훅의 끝을 보고한다.
func (f endViewFix) endZ(t *testing.T) {
	t.Helper()
	if res, err := f.s.ConversationEnded(f.devA, endOf("cc-z", f.zWin.Window, f.zWin.Cred, f.visitNow(endWinZ))); err != nil || !res.Marked {
		t.Fatalf("cc-z 의 끝 보고 = %+v %v", res, err)
	}
}

func (f endViewFix) boardEnds(t *testing.T, c context.Context) map[string]judge.EndView {
	t.Helper()
	v, err := f.s.Board(c, "p", BoardOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for _, x := range v.Failures {
		if x.Axis == axisHolderEnd {
			t.Fatalf("끝 관측 축 실패: %s", x.Detail)
		}
	}
	return v.HolderEnds
}

// 보드 · 진행 화면의 끝 관측 칸은 보는 주체의 범위 안 카드에만 있다: 기기 토큰은 같은 계정 · 같은 기기, 화면 세션은 그 카드를 회수할 수 있는
// 주체(CanReclaim - 그 계정 · 서버 소유자 · 관리자)다. 같은 계정의 다른 기기 토큰 · 다른 계정 기기 토큰 · 공용 토큰 · 회수 권한 없는 다른 계정
// 화면은 칸이 없다. 창 떠남 · 종료 훅 · 끝 보고 없음 · 창 기록 없음(옛 클라이언트로 연 카드 a1)을 가른다.
func TestHolderEndShownOnlyInScope(t *testing.T) {
	f := newEndViewFix(t)
	want := map[string]string{f.h: judge.EndWindowLeft, f.z: judge.EndNone, f.a1: judge.EndNoRecord}
	for name, c := range map[string]context.Context{"같은 기기 토큰": f.devA, "같은 계정 화면": f.webA, "다른 계정의 관리자 화면": ownerWeb("acc-b")} {
		t.Run(name, func(t *testing.T) {
			ends := f.boardEnds(t, c)
			for card, how := range want {
				if e, ok := ends[card]; !ok || e.How != how {
					t.Fatalf("카드 %s = %+v %v, want %s (전부 %+v)", card, e, ok, how, ends)
				}
			}
			if e := ends[f.h]; e.At.IsZero() {
				t.Fatalf("창 떠남의 시각이 없다: %+v", e)
			}
		})
	}
	for name, c := range map[string]context.Context{"같은 계정의 다른 기기": f.devA2, "다른 계정": f.devB, "공용 토큰": f.share,
		"회수 권한 없는 다른 계정 화면": memberWeb("acc-b")} {
		t.Run(name, func(t *testing.T) {
			ends := f.boardEnds(t, c)
			for card := range want {
				if e, ok := ends[card]; ok {
					t.Fatalf("범위 밖 카드 %s 에 칸이 있다: %+v", card, e)
				}
			}
		})
	}
	f.endZ(t)
	if e := f.boardEnds(t, f.devA)[f.z]; e.How != judge.EndSessionEnd || e.At.IsZero() {
		t.Fatalf("종료 훅 뒤 = %+v", e)
	}
	// 다른 기기의 주체는 남의 기기 카드(m-a)의 끝을 못 보지만 제 기기 카드(a4 - 선점 없음이라 줄이 없다)는 본다 - 범위는 카드마다다.
	if e, ok := f.boardEnds(t, f.devA2)[f.z]; ok {
		t.Fatalf("다른 기기가 끝 표지를 본다: %+v", e)
	}
	// 사람 회수 화면(진행)의 선점 줄도 같은 칸이다 - 다른 계정이라도 회수할 수 있는 관리자 화면은 보고, 회수 권한이 없는 화면은 못 본다.
	progressEnds := func(c context.Context) map[string]string {
		t.Helper()
		pv, err := f.s.Progress(c, "p")
		if err != nil {
			t.Fatal(err)
		}
		got := map[string]string{}
		for _, c := range pv.Claims {
			if c.HolderEnd != nil {
				got[c.Holder] = c.HolderEnd.How
			}
		}
		return got
	}
	for _, c := range []context.Context{f.webA, ownerWeb("acc-b")} {
		if got := progressEnds(c); got[f.z] != judge.EndSessionEnd || got[f.h] != judge.EndWindowLeft || got[f.a1] != judge.EndNoRecord {
			t.Fatalf("진행 화면 = %+v", got)
		}
	}
	if got := progressEnds(memberWeb("acc-b")); len(got) != 0 {
		t.Fatalf("회수 권한 없는 다른 계정 화면에 끝 관측이 실렸다: %+v", got)
	}
}

// 하네스 프로세스 사라짐(fd agent 의 process_gone 보고)도 서비스 층에서 그 방문의 끝 표지가 되어 보드 · claim_held 에 그 갈래로 보인다.
func TestHolderEndShowsProcessGone(t *testing.T) {
	f := newEndViewFix(t)
	in := endOf("cc-z", f.zWin.Window, f.zWin.Cred, f.visitNow(endWinZ))
	in.How, in.Reason = judge.EndProcessGone, ""
	if res, err := f.s.ConversationEnded(f.devA, in); err != nil || !res.Marked {
		t.Fatalf("process_gone 보고 = %+v %v", res, err)
	}
	if e := f.boardEnds(t, f.devA)[f.z]; e.How != judge.EndProcessGone || e.At.IsZero() {
		t.Fatalf("보드 = %+v", e)
	}
	_, err := f.s.Pick(f.devA, PickInput{Project: "p", SessionID: f.r, SessionCC: "cc-r", ItemID: "z"})
	var held *store.ClaimHeldError
	if !errors.As(err, &held) || held.End == nil || held.End.How != judge.EndProcessGone || !strings.Contains(held.Message(), "(프로세스 사라짐)") {
		t.Fatalf("claim_held = %v", err)
	}
}

// 창 기록이 없는 쥔 대화(옛 클라이언트로 연 카드 a1 - 방문 행 0)의 claim_held 는 「끝 보고 없음」이 아니라 「창 기록이 없거나 창을 증명 못 해 끝을
// 알 수 없다」(no_record)다.
func TestClaimHeldOfAConversationWithoutAWindowRecord(t *testing.T) {
	f := newEndViewFix(t)
	if n := countRows(t, f.st, `SELECT count(*) FROM conversation_visit v JOIN session s ON s.cc_session_id = v.cc_session_id AND s.machine_id = v.machine_id
		WHERE s.id = $1`, f.a1); n != 0 {
		t.Fatalf("a1 의 방문 %d 행 - 창 기록 없는 카드여야 한다", n)
	}
	_, err := f.s.Pick(f.devA, PickInput{Project: "p", SessionID: f.r, SessionCC: "cc-r", ItemID: "x"})
	var held *store.ClaimHeldError
	if !errors.As(err, &held) || held.Holder != f.a1 || held.End == nil || held.End.How != judge.EndNoRecord ||
		!strings.Contains(held.Message(), "끝을 알 수 없다") || strings.Contains(held.Message(), "끝 보고 없음") {
		t.Fatalf("claim_held = %v", err)
	}
}

func ownerWeb(account string) context.Context {
	return auth.WithPrincipal(context.Background(), auth.Principal{Kind: auth.KindWeb, AccountID: account, Role: auth.RoleAdmin})
}

// memberWeb 은 관리자가 아닌 계정의 화면 세션이다(서버 소유자 계정이 아니면 다른 계정의 선점을 회수할 수 없다).
func memberWeb(account string) context.Context {
	return auth.WithPrincipal(context.Background(), auth.Principal{Kind: auth.KindWeb, AccountID: account, Role: auth.RoleMember})
}

// 끝 관측은 그 대화의 최신 방문의 것만이다: 끝을 보고한 방문 뒤에 같은 대화가 다른 창에서 다시 열리면(새 최신 방문 - 열림) 앞 방문의 끝 표지는
// 보이지 않는다(살아 있는 다음 방문을 끝으로 보이지 않는다).
func TestHolderEndShowsOnlyTheLatestVisit(t *testing.T) {
	f := newEndViewFix(t)
	f.endZ(t)
	if e := f.boardEnds(t, f.devA)[f.z]; e.How != judge.EndSessionEnd {
		t.Fatalf("끝 보고 뒤 = %+v", e)
	}
	if again := f.launchIn(t, f.devA, endWinZ2, "cc-z", ""); again.Session.ID != f.z {
		t.Fatalf("다시 연 대화가 다른 카드다: %s != %s", again.Session.ID, f.z)
	}
	if e := f.boardEnds(t, f.devA)[f.z]; e.How != judge.EndNone {
		t.Fatalf("다시 열린 뒤 = %+v, want none", e)
	}
	if n := countRows(t, f.st, `SELECT count(*) FROM conversation_end`); n != 1 {
		t.Fatalf("앞 방문의 끝 표지 %d 행 - 표지는 남고 보이지만 않아야 한다", n)
	}
}

// 같은 대화가 다른 창에서 다시 열린 뒤에 늦게 온 앞 방문의 끝(stale)은 그 앞 방문에 표지로 붙지만, 보드 · 진행 화면 · claim_held 는 최신
// 방문(열림 - 끝 없음)만 본다 - 옛 방문의 표지로 「끝났다」가 뜨지 않는다.
func TestHolderEndIgnoresALateEndOfAnEarlierVisit(t *testing.T) {
	f := newEndViewFix(t)
	before := f.visitNow(endWinZ)
	if again := f.launchIn(t, f.devA, endWinZ2, "cc-z", ""); again.Session.ID != f.z {
		t.Fatalf("다시 연 대화가 다른 카드다: %s != %s", again.Session.ID, f.z)
	}
	if res, err := f.s.ConversationEnded(f.devA, endOf("cc-z", f.zWin.Window, f.zWin.Cred, before)); err != nil || !res.Marked || !res.Stale {
		t.Fatalf("앞 방문의 늦은 끝 = %+v %v", res, err)
	}
	if n := countRows(t, f.st, `SELECT count(*) FROM conversation_end WHERE entered_seq = $1`, before); n != 1 {
		t.Fatalf("앞 방문의 표지 %d 행", n)
	}
	if e := f.boardEnds(t, f.devA)[f.z]; e.How != judge.EndNone {
		t.Fatalf("보드 = %+v, want none", e)
	}
	pv, err := f.s.Progress(f.webA, "p")
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range pv.Claims {
		if c.Holder == f.z && (c.HolderEnd == nil || c.HolderEnd.How != judge.EndNone) {
			t.Fatalf("진행 화면 = %+v", c.HolderEnd)
		}
	}
	_, err = f.s.Pick(f.devA, PickInput{Project: "p", SessionID: f.r, SessionCC: "cc-r", ItemID: "z"})
	var held *store.ClaimHeldError
	if !errors.As(err, &held) || held.End == nil || held.End.How != judge.EndNone || strings.Contains(held.Message(), "끝났다고 보고됐다") {
		t.Fatalf("claim_held = %v", err)
	}
}

// 일반 pick 의 남의 선점 거절(claim_held)은 쥔 대화의 끝 관측 한 줄을 응답 글에 싣는다(범위 안 카드만). 끝 표지가 있어도 거절 · 처방 · 쥔
// 선점은 같다(I6 - 끝은 자격이 아니다).
func TestClaimHeldCarriesTheHolderEnd(t *testing.T) {
	f := newEndViewFix(t)
	pickZ := func(c context.Context, sess, cc string) *store.ClaimHeldError {
		t.Helper()
		_, err := f.s.Pick(c, PickInput{Project: "p", SessionID: sess, SessionCC: cc, ItemID: "z"})
		var held *store.ClaimHeldError
		if !errors.As(err, &held) || held.Holder != f.z {
			t.Fatalf("pick z = %v", err)
		}
		return held
	}
	before := pickZ(f.devA, f.r, "cc-r")
	if before.End == nil || before.End.How != judge.EndNone || !strings.Contains(before.Message(), judge.EndLine(*before.End)) {
		t.Fatalf("끝 보고 전 = %+v %q", before.End, before.Message())
	}
	f.endZ(t)
	after := pickZ(f.devA, f.r, "cc-r")
	if after.End == nil || after.End.How != judge.EndSessionEnd || !strings.Contains(after.Message(), "끝났다고 보고됐다(SessionEnd)") {
		t.Fatalf("끝 보고 뒤 = %+v %q", after.End, after.Message())
	}
	if after.Guidance() != before.Guidance() || after.Error() != before.Error() || after.Takeable != before.Takeable {
		t.Fatalf("끝 표지가 거절 · 처방을 바꿨다:\n%q\n%q", before.Guidance(), after.Guidance())
	}
	if l := f.ledgerOf(t, "z"); l.holder != f.z || l.judgments != 0 {
		t.Fatalf("쥔 선점이 바뀌었다: %+v", l)
	}
	// 같은 계정의 다른 기기 · 다른 계정의 거절에는 끝 관측이 없다.
	for name, c := range map[string]struct {
		ctx      context.Context
		sess, cc string
	}{"같은 계정의 다른 기기": {f.devA2, f.a4, "cc-x"}, "다른 계정": {f.devB, f.b1, "cc-x"}} {
		t.Run(name, func(t *testing.T) {
			held := pickZ(c.ctx, c.sess, c.cc)
			if held.End != nil || strings.Contains(held.Message(), "쥔 대화") {
				t.Fatalf("범위 밖 거절에 끝 관측이 실렸다: %+v %q", held.End, held.Message())
			}
		})
	}
}

// 넘겨받기 거절(쥔 쪽 판정)의 응답 글도 쥔 대화의 끝 관측 한 줄을 싣는다. 끝 표지가 있어도 사유 코드 · 처방 · current 는 같다.
func TestTakeRefusalCarriesTheHolderEnd(t *testing.T) {
	f := newEndViewFix(t)
	takeZ := func() *TakeRefusedError {
		t.Helper()
		_, err := f.take(f.devA, f.r, "cc-r", "z", f.win)
		var r *TakeRefusedError
		if !errors.As(err, &r) {
			t.Fatalf("take z = %v", err)
		}
		return r
	}
	before := takeZ()
	if !strings.Contains(before.Message(), judge.EndLine(judge.EndView{How: judge.EndNone})) {
		t.Fatalf("끝 보고 전 = %q", before.Message())
	}
	f.endZ(t)
	after := takeZ()
	if !strings.Contains(after.Message(), "끝났다고 보고됐다(SessionEnd)") {
		t.Fatalf("끝 보고 뒤 = %q", after.Message())
	}
	if after.Why != before.Why || after.Guidance() != before.Guidance() || after.Code() != before.Code() || after.Error() != before.Error() {
		t.Fatalf("끝 표지가 넘겨받기 거절을 바꿨다: %s/%s\n%q\n%q", before.Why, after.Why, before.Guidance(), after.Guidance())
	}
	if strings.Contains(after.Error(), "쥔 대화") {
		t.Fatalf("실패 사건의 글에 끝 관측이 섞였다: %q", after.Error())
	}
	if l := f.ledgerOf(t, "z"); l.holder != f.z {
		t.Fatalf("쥔 선점이 바뀌었다: %+v", l)
	}
}

// 끝 관측을 못 읽으면(끝 표지 표를 숨겨 그 질의가 드라이버 오류를 낸다) 「끝 보고 없음」으로 접지 않는다: 보드 · 진행 화면은 칸 없이 파생 실패
// (holder-end) 한 줄을 남기고 화면은 그대로 서며, claim_held 는 「못 읽었다」 한 줄에 같은 거절 · 처방이다(곁 읽기 저장점 - 거절이 500 이 아니다).
func TestHolderEndReadFailureIsNotNone(t *testing.T) {
	f := newEndViewFix(t)
	_, err := f.s.Pick(f.devA, PickInput{Project: "p", SessionID: f.r, SessionCC: "cc-r", ItemID: "z"})
	var good *store.ClaimHeldError
	if !errors.As(err, &good) {
		t.Fatalf("pick z = %v", err)
	}
	rawExec(t, f.st, `ALTER TABLE conversation_end RENAME TO conversation_end_hidden`)
	v, err := f.s.Board(f.devA, "p", BoardOptions{})
	if err != nil {
		t.Fatalf("끝 관측 실패가 보드를 막았다: %v", err)
	}
	// 실패 줄은 축마다 하나다 - 진행 화면은 보드가 읽은 칸을 쓰고 다시 읽지 않는다(두 번 읽어 두 줄을 내지 않는다).
	failures := func(fs []DerivedFailure) int {
		n := 0
		for _, x := range fs {
			if x.Axis == axisHolderEnd {
				n++
			}
		}
		return n
	}
	failed := func(fs []DerivedFailure) bool { return failures(fs) == 1 }
	if v.HolderEnds != nil || !failed(v.Failures) {
		t.Fatalf("보드 = %+v, 실패 %+v", v.HolderEnds, v.Failures)
	}
	pv, err := f.s.Progress(f.webA, "p")
	if err != nil {
		t.Fatalf("끝 관측 실패가 진행 화면을 막았다: %v", err)
	}
	for _, c := range pv.Claims {
		if c.HolderEnd != nil {
			t.Fatalf("못 읽었는데 칸이 있다: %+v", c.HolderEnd)
		}
	}
	if !failed(pv.Failures) {
		t.Fatalf("진행 화면 실패(holder-end %d 줄) %+v", failures(pv.Failures), pv.Failures)
	}
	_, err = f.s.Pick(f.devA, PickInput{Project: "p", SessionID: f.r, SessionCC: "cc-r", ItemID: "z"})
	var held *store.ClaimHeldError
	if !errors.As(err, &held) || held.End == nil || held.End.How != judge.EndUnread || !strings.Contains(held.Message(), "끝 관측을 못 읽었다") {
		t.Fatalf("못 읽은 claim_held = %v", err)
	}
	if held.Guidance() != good.Guidance() || held.Error() != good.Error() {
		t.Fatalf("못 읽음이 거절 · 처방을 바꿨다:\n%q\n%q", good.Guidance(), held.Guidance())
	}
}

// 묶음 pick 의 구성원이 남의 선점에서 거절되면 그 탈락 상세는 오류 글 한 줄이다 - 응답 전용 칸(쥔 대화의 끝 관측)은 읽지도 싣지도 않는다(읽고
// 버리지 않는다). 끝 표지 표를 숨겨 읽으면 경고가 남게 하고, 단건 pick 은 읽어(경고 하나) 묶음 구성원은 안 읽음(경고 0)을 잰다.
func TestBundleMemberRefusalDoesNotReadTheHolderEnd(t *testing.T) {
	f := newEndViewFix(t)
	addItem(t, f.s, "p", "lead", nil, nil)
	var logs bytes.Buffer
	f.s.log = slog.New(slog.NewTextHandler(&logs, nil))
	rawExec(t, f.st, `ALTER TABLE conversation_end RENAME TO conversation_end_hidden`)
	const warn = "선점 거절의 끝 관측을 못 읽었다"
	res, err := f.s.Pick(f.devA, PickInput{Project: "p", SessionID: f.r, SessionCC: "cc-r", ItemIDs: []string{"lead", "z"}})
	if err != nil || res.Bundle == nil {
		t.Fatalf("묶음 pick = %+v %v", res.Bundle, err)
	}
	var rej *model.Rejection
	for _, m := range res.Bundle.Members {
		if m.Item.ID == "z" {
			rej = m.Rejection
		}
	}
	if rej == nil || rej.Reason != judge.RejectClaimed || strings.Contains(rej.Detail, "쥔 대화") {
		t.Fatalf("구성원 z 의 탈락 = %+v", rej)
	}
	if strings.Contains(logs.String(), warn) {
		t.Fatalf("묶음 구성원 거절이 끝 관측을 읽었다:\n%s", logs.String())
	}
	_, err = f.s.Pick(f.devA, PickInput{Project: "p", SessionID: f.r, SessionCC: "cc-r", ItemID: "z"})
	var held *store.ClaimHeldError
	if !errors.As(err, &held) || !strings.Contains(logs.String(), warn) {
		t.Fatalf("대조 - 단건 거절은 끝 관측을 읽는다: %v\n%s", err, logs.String())
	}
}

// 화면 세션의 끝 관측 범위는 회수 판정과 한 함수(reclaimVerdict)다 - 관리자 갈래만이 아니라 관리자 아닌 회원의 같은 계정 갈래 · 관리자 아닌
// 서버 소유자 계정 갈래도 회수 판정 그대로이고, 대상 계정은 회수와 같은 규칙(세션 행의 계정, 비면 그 기기의 계정)으로 읽는다.
func TestHolderEndScreenScopeIsTheReclaimVerdict(t *testing.T) {
	f := newEndViewFix(t)
	if res, err := f.s.Pick(f.devB, PickInput{Project: "p", SessionID: f.b1, SessionCC: "cc-x", ItemID: "y"}); err != nil || res.Mode != PickClaimed {
		t.Fatalf("b1 의 선점: %+v %v", res.Mode, err)
	}
	progressSees := func(c context.Context, card string) bool {
		t.Helper()
		pv, err := f.s.Progress(c, "p")
		if err != nil {
			t.Fatal(err)
		}
		for _, x := range pv.Claims {
			if x.Holder == card {
				return x.HolderEnd != nil
			}
		}
		t.Fatalf("진행 화면에 카드 %s 의 선점 줄이 없다", card)
		return false
	}
	check := func(t *testing.T, c context.Context, card string, want bool) {
		t.Helper()
		_, board := f.boardEnds(t, c)[card]
		reclaim := f.s.AuthorizeReclaim(c, card, "끝 관측 범위 시험") == nil
		if board != want || progressSees(c, card) != want || reclaim != want {
			t.Fatalf("카드 %s: 보드 %v · 진행 %v · 회수 %v, want %v", card, board, progressSees(c, card), reclaim, want)
		}
	}
	for _, tc := range []struct {
		name string
		ctx  context.Context
		card string
		want bool
	}{
		{"관리자 아닌 회원의 자기 계정 카드", memberWeb("acc-b"), f.b1, true},
		{"관리자 아닌 회원의 다른 계정 카드", memberWeb("acc-b"), f.z, false},
		{"관리자 아닌 서버 소유자 계정의 다른 계정 카드", memberWeb(store.OwnerAccountID), f.b1, true},
		{"관리자 아닌 제3 계정의 다른 계정 카드", memberWeb("acc-c"), f.b1, false},
	} {
		t.Run(tc.name, func(t *testing.T) { check(t, tc.ctx, tc.card, tc.want) })
	}
	// 세션 행의 계정이 빈 카드(전환 단계에 연 옛 카드 - 기기에만 계정이 있다)도 회수와 같이 그 기기의 계정 카드로 잰다: 같은 계정 회원은
	// 회수할 수 있고 끝도 본다.
	rawExec(t, f.st, `UPDATE session SET account_id = NULL WHERE id = '`+f.b1+`'`)
	if n := countRows(t, f.st, `SELECT count(*) FROM session WHERE id = $1 AND account_id IS NULL`, f.b1); n != 1 {
		t.Fatalf("b1 의 세션 계정이 비지 않았다(%d 행)", n)
	}
	t.Run("세션 계정이 빈 카드 - 기기 계정의 회원", func(t *testing.T) { check(t, memberWeb("acc-b"), f.b1, true) })
	t.Run("세션 계정이 빈 카드 - 제3 계정", func(t *testing.T) { check(t, memberWeb("acc-c"), f.b1, false) })
}

// 쥔 대화의 최신 방문이 창을 증명 못 한 띄움(틀린 증표로 다시 띄워 그 창이 폐기됐다 - 창 없는 방문)이면 그 대화는 끝을 알릴 수 없다: 보드 ·
// 진행 화면 · claim_held 가 「끝 보고 없음」이 아니라 「끝을 알 수 없다」(no_record)다.
func TestHolderEndOfAnUnprovenLatestVisitIsNoRecord(t *testing.T) {
	f := newEndViewFix(t)
	wrong, err := auth.NewToken(auth.WindowCred)
	if err != nil {
		t.Fatal(err)
	}
	if again := f.launchIn(t, f.devA, endWinZ, "cc-z", wrong); again.Session.ID != f.z || again.WindowCred != "" {
		t.Fatalf("틀린 증표로 다시 띄움 = 카드 %s 증표 %q", again.Session.ID, again.WindowCred)
	}
	if n := countRows(t, f.st, `SELECT count(*) FROM conversation_visit WHERE machine_id = 'm-a' AND cc_session_id = 'cc-z' AND window_id IS NULL
		AND entered_seq = (SELECT max(entered_seq) FROM conversation_visit WHERE machine_id = 'm-a' AND cc_session_id = 'cc-z')`); n != 1 {
		t.Fatalf("cc-z 의 최신 방문이 창 없는 방문이 아니다(%d 행)", n)
	}
	if e := f.boardEnds(t, f.devA)[f.z]; e.How != judge.EndNoRecord {
		t.Fatalf("보드 = %+v, want no_record", e)
	}
	pv, err := f.s.Progress(f.webA, "p")
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range pv.Claims {
		if c.Holder == f.z && (c.HolderEnd == nil || c.HolderEnd.How != judge.EndNoRecord) {
			t.Fatalf("진행 화면 = %+v", c.HolderEnd)
		}
	}
	_, err = f.s.Pick(f.devA, PickInput{Project: "p", SessionID: f.r, SessionCC: "cc-r", ItemID: "z"})
	var held *store.ClaimHeldError
	if !errors.As(err, &held) || held.End == nil || held.End.How != judge.EndNoRecord ||
		!strings.Contains(held.Message(), "끝을 알 수 없다") || strings.Contains(held.Message(), "끝 보고 없음") {
		t.Fatalf("claim_held = %v", err)
	}
}

// 넘겨받기 거절 사유가 이미 「그 대화의 창 기록이 없다」(holder_unseen - 창 기록 없는 카드 a1)면 끝 관측 한 줄(「창 기록이 없거나 … 끝을 알 수
// 없다」)을 잇지 않는다 - 같은 말을 두 번 하지 않는다. 다른 사유에는 끝 줄이 그대로 붙는다.
func TestHolderUnseenTakeRefusalDoesNotRepeatTheMissingRecord(t *testing.T) {
	f := newEndViewFix(t)
	_, err := f.take(f.devA, f.r, "cc-r", "x", f.win)
	var r *TakeRefusedError
	if !errors.As(err, &r) || r.Why != judge.TakeHolderUnseen || r.end == nil || r.end.Obs.End != judge.EndNoRecord {
		t.Fatalf("take x = %v (%+v)", err, r)
	}
	if m := r.Message(); m != r.reason() || strings.Contains(m, "끝을 알 수 없다") || strings.Count(m, "창 기록이 없") != 1 {
		t.Fatalf("holder_unseen 거절 글 = %q", m)
	}
	_, err = f.take(f.devA, f.r, "cc-r", "z", f.win)
	if !errors.As(err, &r) || r.Why == judge.TakeHolderUnseen || !strings.Contains(r.Message(), judge.EndLine(judge.EndView{How: judge.EndNone})) {
		t.Fatalf("다른 사유의 거절에는 끝 줄이 붙어야 한다: %v", err)
	}
	// holder_unseen 이라도 끝 관측이 「창 기록 없음」이 아니면(못 읽었다) 그 줄은 사유가 말하지 않는 것이라 붙는다.
	unread := &TakeRefusedError{Why: judge.TakeHolderUnseen, Project: "p", Item: "x", end: &takeEndMeasure{Obs: holderEndObs{End: judge.EndUnread}}}
	if m := unread.Message(); !strings.Contains(m, judge.EndLine(judge.EndView{How: judge.EndUnread})) {
		t.Fatalf("holder_unseen · 끝 못 읽음 거절이 「못 읽었다」 줄을 뗐다: %q", m)
	}
}

// 남의 선점 거절(claim_held) · 넘겨받기 거절의 409 message(끝 관측 줄을 이은 것)는 영어로 한글 없이 옮겨진다 - 머리 틀이 없으면 줄 전체가
// 원문으로 되돌아가 끝 관측 줄의 영어 규칙이 효력이 없다.
func TestRefusalMessagesWithTheHolderEndTranslateWithoutHangul(t *testing.T) {
	at := time.Date(2026, 12, 1, 3, 4, 0, 0, time.UTC)
	ends := []*judge.EndView{nil}
	for _, how := range []string{judge.EndSessionEnd, judge.EndProcessGone, judge.EndWindowLeft, judge.EndNone, judge.EndNoRecord, judge.EndUnread} {
		ends = append(ends, &judge.EndView{How: how}, &judge.EndView{How: how, At: at})
	}
	other := store.JudgeClaim(true, model.ItemOpen, "01HOLDERAAAAA", "01REQAAAAAAAA", store.ClaimOwnership{})
	sibling := store.JudgeClaim(true, model.ItemOpen, "01HOLDERAAAAA", "01REQAAAAAAAA",
		store.ClaimOwnership{ClaimOwner: judge.ClaimSibling, HolderWorktree: "wt-h"})
	for _, e := range ends {
		for _, held := range []*store.ClaimHeldError{
			{Reason: other.Reason},
			{Reason: judge.SameCardNotOwner, SameCard: true},
			{Reason: sibling.Reason, Sibling: true, HolderWorktree: sibling.HolderWorktree},
			// pick 밖(finish · leave · 대화를 안 밝힌 형제)의 사유도 같은 머리로 온다.
			{Reason: store.FinishHeldReason("01HOLDERAAAAA", "01REQAAAAAAAA")},
			{Reason: store.ReleaseHeldReason("01HOLDERAAAAA", "01REQAAAAAAAA")},
			{Reason: judge.UndisclosedSiblingReason("x", "01HOLDERAAAAA"), Undisclosed: true, HolderWorktree: "wt-h"},
		} {
			held.Project, held.ItemID, held.Holder, held.At, held.End = "p", "x", "01HOLDERAAAAA", at, e
			m := held.Message()
			en := lang.English.Text(m)
			if lang.HasHangul(en) || (e != nil && judge.EndObserved(e.How) && !strings.Contains(en, "the claim stays")) {
				t.Errorf("claim_held %+v: 영어 = %q (원문 %q)", e, en, m)
			}
		}
		for _, why := range []string{judge.TakeNothing, judge.TakeOtherWindow, judge.TakeHolderCurrent, judge.TakeHolderRelaunched,
			judge.TakeHolderSignaled, judge.TakeStaleVisit, judge.TakeNoWindow, judge.TakeWindowUnproven, judge.TakeNotCurrent,
			judge.TakeHolderOpenElsewhere, judge.TakeHolderUnseen, judge.TakeUndisclosed, judge.TakePast, judge.TakeNotDevice, judge.TakeOtherDevice, "zzz"} {
			r := &TakeRefusedError{Why: why, Project: "p", Item: "x"}
			if e != nil {
				r.end = &takeEndMeasure{Obs: holderEndObs{End: e.How, At: e.At}}
			}
			m := r.Message()
			en := lang.English.Text(m)
			if lang.HasHangul(en) || !strings.HasPrefix(en, "item x take-over refused: ") {
				t.Errorf("take %s %+v: 영어 = %q (원문 %q)", why, e, en, m)
			}
		}
	}
}
