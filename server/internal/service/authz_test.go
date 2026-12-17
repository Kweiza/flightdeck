package service

import (
	"context"
	"errors"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/authzaudit"
	"github.com/kweiza/flightdeck/internal/board"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/store"
)

// 인가 시험 - 세션 몫의 쓰기는 그 세션을 연 기기만 하고(CanActOnSession), 세션을 받는 서비스 쓰기 전부가 맨 앞에서 그 판정 하나를
// 지난다(감사). HTTP 표면의 403 · 원장 변화 0 은 api 의 ownership_test.go 가 잰다.

func TestCanActOnSession(t *testing.T) {
	sess := model.Session{ID: "s1", MachineID: "m-a"}
	cases := []struct {
		name string
		p    auth.Principal
		ok   bool
	}{
		{"세션을 연 기기의 토큰", auth.Principal{Kind: auth.KindDevice, AccountID: "a", MachineID: "m-a"}, true},
		{"같은 계정 다른 기기", auth.Principal{Kind: auth.KindDevice, AccountID: "a", MachineID: "m-b"}, false},
		{"다른 계정 다른 기기", auth.Principal{Kind: auth.KindDevice, AccountID: "b", MachineID: "m-b"}, false},
		{"기기 없는 기기 토큰(꼴이 깨진 주체)", auth.Principal{Kind: auth.KindDevice, AccountID: "a"}, false},
		{"공용 토큰(전환 단계)", auth.Principal{Kind: auth.KindShared, Role: auth.RoleAdmin}, true},
		{"무인증(전환 단계)", auth.Principal{Kind: auth.KindAnonymous, Role: auth.RoleAdmin}, true},
		{"게이트를 안 지난 서버 안 호출", auth.Principal{}, true},
		{"화면 세션", auth.Principal{Kind: auth.KindWeb, AccountID: "a", WebSession: "h"}, false},
		{"부트스트랩", auth.Principal{Kind: auth.KindBootstrap}, false},
		{"모르는 갈래", auth.Principal{Kind: "oidc", AccountID: "a", MachineID: "m-a"}, false},
	}
	for _, c := range cases {
		v := CanActOnSession(c.p, sess)
		if v.OK != c.ok || v.Reason == "" {
			t.Errorf("%s: OK=%v 사유=%q - %v 여야 하고 사유가 있어야 한다", c.name, v.OK, v.Reason, c.ok)
		}
	}
	// 세션의 기기가 빈 행(손으로 만진 원장)은 기기 토큰의 빈 기기와 맞지 않는다.
	if v := CanActOnSession(auth.Principal{Kind: auth.KindDevice, AccountID: "a"}, model.Session{ID: "s0"}); v.OK {
		t.Fatalf("빈 기기끼리 맞았다: %+v", v)
	}
}

func TestJudgeSessionOpener(t *testing.T) {
	cases := []struct {
		name             string
		p                auth.Principal
		owner            string
		ok, owned, mount bool
	}{
		{"소유자 계정의 마운트 기기", auth.Principal{Kind: auth.KindDevice, AccountID: "owner", MachineID: "m"}, "owner", true, true, true},
		// 같은 소유자 계정의 다른 기기는 소유자 쪽이지만 마운트 기기가 아니다 - 같은 절대경로가 다른 체크아웃일 수 있다.
		{"소유자 계정의 다른 기기", auth.Principal{Kind: auth.KindDevice, AccountID: "owner", MachineID: "m2"}, "owner", true, true, false},
		{"소유자 계정 · 기기 빈 글", auth.Principal{Kind: auth.KindDevice, AccountID: "owner"}, "owner", true, true, false},
		// 등록 단계가 소유자 밖 기기의 세션 열기 막기를 풀었다 - 열되 마운트 주인 길이 아니다(경로 읽기 · 자동 등록 없음).
		{"다른 계정의 기기", auth.Principal{Kind: auth.KindDevice, AccountID: "kim", MachineID: "m"}, "owner", true, false, false},
		{"계정이 있는데 소유자를 모른다", auth.Principal{Kind: auth.KindDevice, AccountID: "kim", MachineID: "m"}, "", true, false, false},
		{"계정 빈 기기 · 소유자 모름", auth.Principal{Kind: auth.KindDevice, MachineID: "m"}, "", true, false, false},
		{"공용 토큰", auth.Principal{Kind: auth.KindShared, Role: auth.RoleAdmin}, "owner", true, true, true},
		{"무인증", auth.Principal{Kind: auth.KindAnonymous, Role: auth.RoleAdmin}, "", true, true, true},
		{"서버 안 호출", auth.Principal{}, "owner", true, true, true},
		// 세션은 기기가 연다: 소유자의 화면 세션 · 계정이 빈 부트스트랩 · 모르는 갈래는 거절이다.
		{"소유자의 화면 세션", auth.Principal{Kind: auth.KindWeb, AccountID: "owner", Role: auth.RoleAdmin, WebSession: "h"}, "owner", false, false, false},
		{"부트스트랩", auth.Principal{Kind: auth.KindBootstrap}, "owner", false, false, false},
		{"모르는 갈래(소유자 계정)", auth.Principal{Kind: "oidc", AccountID: "owner", MachineID: "m"}, "owner", false, false, false},
	}
	for _, c := range cases {
		if v := JudgeSessionOpener(c.p, c.owner, "m"); v.OK != c.ok || v.OwnerPath != c.owned || v.MountHost != c.mount || v.Reason == "" {
			t.Errorf("%s: %+v - OK=%v OwnerPath=%v MountHost=%v 여야 한다", c.name, v, c.ok, c.owned, c.mount)
		}
	}
}

func TestCanRegisterProject(t *testing.T) {
	cases := []struct {
		name string
		p    auth.Principal
		ok   bool
	}{
		{"계정의 기기", auth.Principal{Kind: auth.KindDevice, AccountID: "kim", MachineID: "m"}, true},
		{"공용 토큰", auth.Principal{Kind: auth.KindShared, Role: auth.RoleAdmin}, true},
		{"무인증", auth.Principal{Kind: auth.KindAnonymous, Role: auth.RoleAdmin}, true},
		{"서버 안 호출", auth.Principal{}, true},
		{"계정 빈 기기", auth.Principal{Kind: auth.KindDevice, MachineID: "m"}, false},
		{"화면 세션", auth.Principal{Kind: auth.KindWeb, AccountID: "owner", Role: auth.RoleAdmin, WebSession: "h", Screen: true}, false},
		{"부트스트랩", auth.Principal{Kind: auth.KindBootstrap}, false},
	}
	for _, c := range cases {
		if v := CanRegisterProject(c.p); v.OK != c.ok || v.Reason == "" {
			t.Errorf("%s: %+v - %v 여야 한다", c.name, v, c.ok)
		}
	}
}

func TestCanCloseCard(t *testing.T) {
	sess := model.Session{ID: "s1", MachineID: "m-a"}
	cases := []struct {
		name           string
		p              auth.Principal
		account, why   string
		ok, missingWhy bool
	}{
		{"그 세션을 연 기기(사유 없이)", auth.Principal{Kind: auth.KindDevice, AccountID: "a", MachineID: "m-a"}, "a", "", true, false},
		{"같은 계정 다른 기기 · 사유", auth.Principal{Kind: auth.KindDevice, AccountID: "a", MachineID: "m-b"}, "a", "은퇴한 기기", true, false},
		{"같은 계정 다른 기기 · 사유 없음", auth.Principal{Kind: auth.KindDevice, AccountID: "a", MachineID: "m-b"}, "a", " ", false, true},
		{"관리자 · 다른 계정 · 사유", auth.Principal{Kind: auth.KindDevice, AccountID: "adm", Role: auth.RoleAdmin, MachineID: "m-x"}, "a", "정리", true, false},
		{"같은 계정 화면 · 사유", auth.Principal{Kind: auth.KindWeb, AccountID: "a", WebSession: "h"}, "a", "정리", true, false},
		{"다른 계정 회원 · 사유", auth.Principal{Kind: auth.KindDevice, AccountID: "kim", Role: auth.RoleMember, MachineID: "m-k"}, "a", "정리", false, false},
		{"계정 빈 세션 · 계정 빈 기기", auth.Principal{Kind: auth.KindDevice, MachineID: "m-k"}, "", "정리", false, false},
		{"전환 단계 공용 토큰", auth.Principal{Kind: auth.KindShared, Role: auth.RoleAdmin}, "a", "", true, false},
		{"부트스트랩", auth.Principal{Kind: auth.KindBootstrap}, "a", "정리", false, false},
	}
	for _, c := range cases {
		v := CanCloseCard(c.p, sess, c.account, c.why)
		if v.OK != c.ok || v.MissingReason != c.missingWhy || v.Reason == "" {
			t.Errorf("%s: %+v - OK=%v MissingReason=%v 여야 한다", c.name, v, c.ok, c.missingWhy)
		}
	}
}

func TestCanReclaim(t *testing.T) {
	cases := []struct {
		name          string
		p             auth.Principal
		owner, target string
		ok            bool
	}{
		{"관리자", auth.Principal{Kind: auth.KindWeb, AccountID: "adm", Role: auth.RoleAdmin}, "owner", "kim", true},
		{"소유자 계정(역할이 회원이어도)", auth.Principal{Kind: auth.KindDevice, AccountID: "owner", Role: auth.RoleMember}, "owner", "kim", true},
		{"대상 세션과 같은 계정", auth.Principal{Kind: auth.KindDevice, AccountID: "kim", Role: auth.RoleMember}, "owner", "kim", true},
		{"다른 계정 회원", auth.Principal{Kind: auth.KindDevice, AccountID: "lee", Role: auth.RoleMember}, "owner", "kim", false},
		{"다른 계정 회원 화면", auth.Principal{Kind: auth.KindWeb, AccountID: "lee", Role: auth.RoleMember}, "owner", "kim", false},
		{"계정 빈 대상 · 회원", auth.Principal{Kind: auth.KindDevice, AccountID: "lee", Role: auth.RoleMember}, "owner", "", false},
		{"계정 빈 회원 · 계정 빈 대상", auth.Principal{Kind: auth.KindDevice}, "", "", false},
		{"공용 토큰", auth.Principal{Kind: auth.KindShared, Role: auth.RoleAdmin}, "owner", "kim", true},
		{"무인증", auth.Principal{Kind: auth.KindAnonymous, Role: auth.RoleAdmin}, "", "kim", true},
		{"서버 안 호출", auth.Principal{}, "", "kim", true},
		{"부트스트랩", auth.Principal{Kind: auth.KindBootstrap}, "owner", "kim", false},
	}
	for _, c := range cases {
		if v := CanReclaim(c.p, c.owner, c.target); v.OK != c.ok || v.Reason == "" {
			t.Errorf("%s: %+v - %v 여야 한다", c.name, v, c.ok)
		}
	}
}

// TestCanHumanAct 는 사람 동작의 인가 표다: 상태 동작(고르기 · 했어 · 옮기기)은 CanAssign 과 같은 축, 댓글은 계정 주체면 누구나,
// 전환 단계 주체 · 서버 안 호출은 옛 동작대로 통과, 부트스트랩 · 모르는 동작은 거절이다.
func TestCanHumanAct(t *testing.T) {
	member := func(kind auth.Kind, acct string) auth.Principal {
		return auth.Principal{Kind: kind, AccountID: acct, Role: auth.RoleMember}
	}
	states := []string{board.ActChoose, board.ActDone, board.ActMove}
	cases := []struct {
		name            string
		p               auth.Principal
		owner, assignee string
		state, note     bool // 상태 동작 셋 · 댓글
	}{
		{"관리자 화면", auth.Principal{Kind: auth.KindWeb, AccountID: "adm", Role: auth.RoleAdmin}, "owner", "kim", true, true},
		{"소유자 계정 기기", member(auth.KindDevice, "owner"), "owner", "kim", true, true},
		{"담당자 화면", member(auth.KindWeb, "kim"), "owner", "kim", true, true},
		{"담당자 기기", member(auth.KindDevice, "kim"), "owner", "kim", true, true},
		{"남 화면", member(auth.KindWeb, "lee"), "owner", "kim", false, true},
		{"남 기기", member(auth.KindDevice, "lee"), "owner", "kim", false, true},
		{"담당자 없는 카드의 회원", member(auth.KindWeb, "lee"), "owner", "", false, true},
		{"계정 없는 기기", auth.Principal{Kind: auth.KindDevice}, "owner", "", false, true},
		{"공용 토큰", auth.Principal{Kind: auth.KindShared, Role: auth.RoleAdmin}, "owner", "kim", true, true},
		{"무인증", auth.Principal{Kind: auth.KindAnonymous, Role: auth.RoleAdmin}, "", "kim", true, true},
		{"서버 안 호출", auth.Principal{}, "", "kim", true, true},
		{"부트스트랩", auth.Principal{Kind: auth.KindBootstrap}, "owner", "kim", false, false},
		{"모르는 갈래", auth.Principal{Kind: "robot", AccountID: "kim"}, "owner", "kim", false, false},
	}
	for _, c := range cases {
		for _, a := range states {
			if v := CanHumanAct(c.p, c.owner, c.assignee, a); v.OK != c.state || v.Reason == "" {
				t.Errorf("%s · %s: %+v - %v 여야 한다", c.name, a, v, c.state)
			}
		}
		if v := CanHumanAct(c.p, c.owner, c.assignee, board.ActNote); v.OK != c.note || v.Reason == "" {
			t.Errorf("%s · note: %+v - %v 여야 한다", c.name, v, c.note)
		}
		if v := CanHumanAct(c.p, c.owner, c.assignee, "close"); v.OK {
			t.Errorf("%s · 모르는 동작이 통과했다", c.name)
		}
	}
}

// TestOpenSessionRefusesNonDevicePrincipalsBeforeRegistration 은 중요 6 이다: 서비스를 직접 불러도(HTTP 게이트 없이) 소유자 계정의
// 화면 세션 · 부트스트랩 주체는 세션을 못 연다 - 계정 id 만 견주던 판에서는 둘 다 본문의 기기값으로 카드를 열거나 재개했다. 원장
// 변화는 0 이다.
func TestOpenSessionRefusesNonDevicePrincipalsBeforeRegistration(t *testing.T) {
	svc, st := newSvc(t)
	ctx := context.Background()
	if _, err := st.BootstrapAdmin(ctx, "owner-admin", "", "", time.Now()); err != nil {
		t.Fatal(err)
	}
	owner, err := st.OwnerAccount(ctx)
	if err != nil || owner == "" {
		t.Fatalf("소유자 %q, %v", owner, err)
	}
	var before int
	if err := st.DB().QueryRow(`SELECT count(*) FROM session`).Scan(&before); err != nil {
		t.Fatal(err)
	}
	in := OpenSessionInput{Project: "p", ProjectPath: t.TempDir(), MachineID: "m-a", Hostname: "h", Worktree: "/w/a", CCSessionID: "cc-a"}
	for name, p := range map[string]auth.Principal{
		"소유자의 화면 세션": {Kind: auth.KindWeb, AccountID: owner, Role: auth.RoleAdmin, WebSession: "h"},
		"부트스트랩":      {Kind: auth.KindBootstrap},
	} {
		_, err := svc.OpenSession(auth.WithPrincipal(ctx, p), in)
		var refused *SessionOpenerError
		if !errors.As(err, &refused) {
			t.Errorf("%s 의 세션 열기가 %v - SessionOpenerError 여야 한다", name, err)
		}
	}
	var after int
	if err := st.DB().QueryRow(`SELECT count(*) FROM session`).Scan(&after); err != nil || after != before {
		t.Fatalf("거절된 세션 열기가 세션 행을 남겼다(%d → %d, %v)", before, after, err)
	}
	// 대조: 전환 단계 주체는 같은 입력으로 연다(거절이 입력의 꼴이 아니라 주체에서 왔다). 소유자 기기의 통과는 HTTP 시험이 잰다.
	if _, err := svc.OpenSession(auth.WithPrincipal(ctx, auth.Principal{Kind: auth.KindShared, Role: auth.RoleAdmin}), in); err != nil {
		t.Fatalf("공용 토큰의 세션 열기가 거절됐다: %v", err)
	}
}

// TestActOnSessionRefusesBeforeAnyWrite 는 서비스 쓰기를 직접 불러도(표면 없이) 남의 기기 세션이면 거절되고 원장이 안 바뀌는지다.
func TestActOnSessionRefusesBeforeAnyWrite(t *testing.T) {
	svc, st := newSvc(t)
	ctx := context.Background()
	open, err := svc.OpenSession(ctx, OpenSessionInput{
		Project: "p", ProjectPath: t.TempDir(), MachineID: "m-a", Hostname: "h", Worktree: "/w/a", CCSessionID: "cc-a",
	})
	if err != nil {
		t.Fatal(err)
	}
	other := auth.WithPrincipal(ctx, auth.Principal{Kind: auth.KindDevice, AccountID: "x", MachineID: "m-b"})
	var before int
	if err := st.DB().QueryRow(`SELECT count(*) FROM event`).Scan(&before); err != nil {
		t.Fatal(err)
	}
	err = svc.Beat(other, open.Session.ID, model.SignalPrompt, nil)
	var f *SessionForbiddenError
	if !errors.As(err, &f) {
		t.Fatalf("남의 기기 세션의 신호가 거절되지 않았다: %v", err)
	}
	var after int
	if err := st.DB().QueryRow(`SELECT count(*) FROM event`).Scan(&after); err != nil {
		t.Fatal(err)
	}
	if after != before {
		t.Fatalf("거절된 신호가 이벤트를 %d건 남겼다", after-before)
	}
	own := auth.WithPrincipal(ctx, auth.Principal{Kind: auth.KindDevice, AccountID: "x", MachineID: "m-a"})
	if err := svc.Beat(own, open.Session.ID, model.SignalPrompt, nil); err != nil {
		t.Fatalf("자기 기기 세션의 신호가 거절됐다: %v", err)
	}
	// 명시했지만 원장에 없는 세션은 기기 토큰이면 인가에서 바로 404(NotFound) 다 - 생략(빈 id)만 통과한다.
	if err := svc.actOnSession(other, "no-such-session", "beat"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("없는 세션을 댄 기기 토큰이 %v - NotFound 여야 한다", err)
	}
	if err := svc.actOnSession(other, "", "beat"); err != nil {
		t.Fatalf("세션을 생략한 쓰기가 거절됐다: %v", err)
	}
	// 전환 단계 주체는 옛 동작 그대로 세션을 안 읽는다.
	if err := svc.actOnSession(auth.WithPrincipal(ctx, auth.Principal{Kind: auth.KindShared, Role: auth.RoleAdmin}), "no-such-session", "beat"); err != nil {
		t.Fatalf("공용 토큰의 없는 세션이 인가에서 거절됐다: %v", err)
	}
}

// authzGuards 는 인가 호출의 이름이다(authz.go). 감사는 원장 쓰기까지 가는 길이 이 중 하나를 앞서 지났는지 본다.
//
// accountWriteGate 는 사람이 치는 계정 쓰기(서브 프로젝트 정의 · 고정 · 카드 부모)가 함께 지나는 잠금 밖 관문 하나다 - 입구의 인가
// (permit)와 actOnSession 을 그 순서로 부르고 그 밖의 일을 안 한다(authz.go). subprojectWriteGate · setParentGate 는 그것에 입구의
// 거절 꼴만 실어 부르는 얇은 감싸개다. authorizeHumanActTx 는 사람 동작의 인가 진입점 하나다 - 계정 권한(authorizeHumanAct)과 채팅 답의 대화
// 증명(judge.AsksProof - 세션 행이 그 기기 토큰의 것 · 지금 cc) · 물은 대화 관문을 차례로 잰다(그 밖의 일을 안 한다). deliveryOfMine 은
// 보드 답 전달 보고의 인가 진입점 하나다 - 같은 대화 증명(proveConversation)과 그 대화가 그 전달 줄의 받을 대화인가(judge.DeliveryMine)를
// 잰다(그 밖의 일을 안 한다 - 판정의 대상인 전달 줄을 읽을 뿐이다).
var authzGuards = []string{"actOnSession", "authorizeSessionState", "sessionOpener", "AuthorizeReclaim", "CanActOnSession",
	"authorizeHumanAct", "authorizeHumanActTx", "accountWriteGate", "subprojectWriteGate", "setParentGate", "deliveryOfMine"}

// sessionWriteRoots 는 세션을 받는 store 쓰기에 닿는 서비스 공개 메서드 전부다 - 손으로 고른 것이 아니라 소스에서 낸 목록을 잠근
// 것이다(TestSessionWritesAuthorizeFirst). 늘거나 줄면 빨개진다: 새 메서드면 인가가 앞서는지와 api 의 ownership_test.go 표를 함께 본다.
var sessionWriteRoots = []string{
	"AckNotification", "AddAsk", "AddItem", "AddWorkspace", "AmendItem", "Beat", "BeatAs", "BeatPrompt", "CloseIdle", "CutAfter", "DeliveryEmitted", "DeliveryReceived", "DropItem", "Finish", "Handoff", "HumanAct", "Land",
	"LandLeave", "LandReport", "LeaveClaim", "MoveItem", "Note", "OpenSession", "Pick", "PinSubproject", "Prescriptions", "Reclaim", "ReclaimClaim",
	"RecordSessionMark", "Rekey", "ReleaseLane", "ReleaseLaneRow", "ReviseSubprojects", "SetItemParent", "SetLabels", "SetState", "Take",
}

// guardNotFirst 는 인가가 첫 문장이 아닌 공개 메서드다: 이름 → 왜. 그래도 인가보다 앞선 원장 쓰기는 0 이어야 한다(UnguardedWrite).
var guardNotFirst = map[string]string{
	"HumanAct": "사람 동작이다 - 판정의 대상(지금 주체 · 항목의 지금 담당자)을 쓰기 잠금 안에서 읽은 뒤에 판정하고, 그 앞은 읽기뿐이다(노트는 세션 없이 쓴다)",
	"Handoff": "사람 동작이다 - 카드마다 판정의 대상(지금 주체 · 항목의 지금 담당자, 풀 쥠의 지금 점유자)을 쓰기 잠금 안에서 읽은 뒤에 판정하고, " +
		"그 앞은 꼴 검증 · 점유 세션 신호 읽기뿐이다(넘기기는 세션 없이 쓴다)",
	"DeliveryReceived": "꼴(400)을 인가보다 먼저 잰다 - 그 앞은 요청 칸만 보는 순수 판정이다(읽기 · 쓰기 0). 쓰기 Tx 의 첫 일이 인가(deliveryOfMine - " +
		"대화 증명 · 받을 대화)이고, 그 뒤 묻기 카드 닫기가 보고하는 대화의 세션을 닫은 쪽으로 적는다",
	"DeliveryEmitted": "DeliveryReceived 와 같은 뼈대다 - 꼴(400)을 먼저 재고(요청 칸만 보는 순수 판정), 쓰기 Tx 의 첫 일이 인가(deliveryOfMine)다. " +
		"세션 몫의 쓰기는 출력 시도를 적은 뒤의 떠난 뒤 쓰기 표시(NoteWriteAfterLeave)다",
	"ReclaimClaim":   "REST · CLI 입구다 - 본체 Reclaim 을 기대값 · 키 없이 부르는 한 줄이고, 판정은 그 안에 있다",
	"ReleaseLaneRow": "REST · CLI 입구다 - 본체 ReleaseLane 을 기대값 · 키 없이 부르는 한 줄이고, 판정은 그 안에 있다",
	"Reclaim":        "사람 동작이다 - 판정의 대상(관측한 점유자)을 읽은 뒤에 판정하고, 그 앞은 검증 · 읽기뿐이다",
	"ReleaseLane":    "사람 동작이다 - 판정의 대상(관측한 줄 행의 세션)을 읽은 뒤에 판정하고, 그 앞은 검증 · 읽기뿐이다",
	"DropItem":       "사람 동작이다 - 판정의 대상(화면이 본 점유자)으로 판정하고, 그 앞은 꼴 검증(사유 · 본 상태)뿐이다",
	"PinSubproject": "꼴(400)을 인가보다 먼저 잰다 - 정의 쓰기(ReviseSubprojects)와 같은 까닭이고 같은 관문(subprojectWriteGate)을 " +
		"지난다. 그 앞은 본문만 보는 순수 판정이다(읽기 · 쓰기 0)",
	"SetItemParent": "꼴(400)을 인가보다 먼저 잰다 - 카드 고정(PinSubproject)과 같은 뼈대이고 그 관문과 같은 accountWriteGate 를 감싼 setParentGate 를 " +
		"지난다. 그 앞은 본문만 보는 순수 판정이다(읽기 · 쓰기 0)",
	"ReviseSubprojects": "꼴(400)을 인가보다 먼저 잰다 - 화면 주체가 session_id 를 대면 세션 인가의 403 이 아니라 꼴 거절 400 이어야 " +
		"하고(화면에는 세션이 없다), 그 앞은 본문만 보는 순수 판정이다(읽기 · 쓰기 0)",
}

// TestSessionWritesAuthorizeFirst 는 원칙의 잠금이다. 축은 인자 이름이 아니라 **원장 쓰기**다(authzaudit):
//   - store 에서 세션을 받는 쓰기 메서드를 찾고(Exec 에 닿는가 · 세션 인자), service 의 모든 함수(공개 · 비공개)의 호출 그래프를 만든다.
//   - 공개 메서드 어디서든 그 쓰기까지 인가 호출(authzGuards)을 앞서 지나지 않고 닿는 길이 있으면 빨갛다 - 비공개 함수 · 원장에
//     쓰는 읽기(세션 쓰기에 닿는 GET 이 생기면)도 여기 걸린다.
//   - 인가를 지나는 메서드는 인가보다 앞선 원장 쓰기(세션과 무관한 실패 이벤트 포함)가 0 이다 - 거절은 원장 변화 0 이다.
//   - 세션 쓰기에 닿는 메서드는 첫 문장이 인가다(guardNotFirst 의 사유가 있는 것만 빼고).
func TestSessionWritesAuthorizeFirst(t *testing.T) {
	_, self, _, _ := runtime.Caller(0)
	root := authzaudit.Root(self)
	st, err := authzaudit.LoadStore(root)
	if err != nil {
		t.Fatal(err)
	}
	g, err := authzaudit.Load(st, authzaudit.Options{Dir: filepath.Dir(self), Recv: "Service", StoreVia: []string{"s.st"}, Guards: authzGuards})
	if err != nil {
		t.Fatal(err)
	}
	sessWrites := 0
	for _, m := range st.Writes {
		if len(m.SessionArgs) > 0 {
			sessWrites++
		}
	}
	if len(st.Writes) < 40 || sessWrites < 15 {
		t.Fatalf("store 쓰기 %d개 · 세션을 받는 것 %d개 - 훑기가 무너졌다", len(st.Writes), sessWrites)
	}
	var touching []string
	usedNotFirst := map[string]bool{}
	for _, k := range g.Roots() {
		name := strings.TrimPrefix(k, "s.")
		if p := g.UnguardedPath(k); p != nil {
			t.Errorf("%s: 인가를 안 지나고 세션 몫의 원장 쓰기에 닿는다: %s", name, strings.Join(p, " → "))
		}
		if p := g.UnguardedWrite(k); p != nil {
			t.Errorf("%s: 인가보다 앞서 원장에 쓴다(거절이 원장 변화 0 이 아니다): %s", name, strings.Join(p, " → "))
		}
		if g.ReachesSession(k) == nil {
			continue
		}
		touching = append(touching, name)
		if _, ok := guardNotFirst[name]; ok {
			usedNotFirst[name] = true
			continue
		}
		if !g.Funcs[k].FirstIsGuard {
			t.Errorf("%s: 세션 몫의 쓰기에 닿는데 첫 문장이 `if err := s.<인가>(…); err != nil { return … }` 이 아니다", name)
		}
	}
	sort.Strings(touching)
	t.Logf("store 쓰기 %d개(세션을 받는 것 %d개) · 세션 쓰기에 닿는 서비스 공개 메서드 %d개:\n  %s",
		len(st.Writes), sessWrites, len(touching), strings.Join(touching, " · "))
	if got, want := strings.Join(touching, ","), strings.Join(sessionWriteRoots, ","); got != want {
		t.Errorf("세션 쓰기에 닿는 서비스 공개 메서드가 바뀌었다:\n  훑은 것 %s\n  잠근 것 %s\n"+
			"새 메서드면 인가가 앞서는지 보고 sessionWriteRoots 와 api 의 ownership_test.go 표에 함께 올려라", got, want)
	}
	for k := range guardNotFirst {
		if !usedNotFirst[k] {
			t.Errorf("guardNotFirst 의 %s 가 세션 쓰기에 닿는 메서드가 아니다 - 지워진 것이면 표에서도 지워라", k)
		}
	}
}

// browserAdmin 은 관리자 계정을 만들고 그 화면 세션의 주체를 실은 ctx 를 낸다 - 프로젝트 지우기 · 보관(auth.JudgeProjectAdmin)을 하는
// 유일한 주체다.
func browserAdmin(t *testing.T, st *store.Store) context.Context {
	t.Helper()
	ctx := context.Background()
	g, err := st.BootstrapAdmin(ctx, "adm", "", "", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	login, err := st.ExchangeLoginCode(ctx, g.Code, "", time.Now)
	if err != nil {
		t.Fatal(err)
	}
	return auth.WithPrincipal(ctx, auth.Principal{Kind: auth.KindWeb, AccountID: login.AccountID, Role: auth.RoleAdmin, WebSession: login.IDHash})
}

// TestProjectWritesJudgeFirstAndRecheckInTx 는 프로젝트 지우기 · 보관의 판정(auth.RequireProjectAdmin - 관리자의 브라우저 로그인만)이
// 서비스 첫머리와 쓰기 Tx 에서 따로 서는지 본다.
//   - 첫머리: 관리자 계정의 기기 토큰 · 공용 토큰 · 무인증 · 회원의 화면 세션은 세기(confirm=false) · 없는 프로젝트 · 지우기 막힘 · 빈
//     사유 · 모르는 축 어느 것에서도 셈 · 존재 여부 · 축 오류가 아니라 판정 거절을 받고 원장이 그대로다.
//   - Tx: 요청의 주체가 관리자 화면 세션이어도 원장이 그 뒤 회원으로 내렸으면(첫머리는 지난다) Tx 재판정이 거절하고 원장이 그대로다.
//   - 관리자의 화면 세션은 보관 · 지우기가 선다.
func TestProjectWritesJudgeFirstAndRecheckInTx(t *testing.T) {
	svc, st := newSvc(t)
	ctx := context.Background()
	g, err := st.BootstrapAdmin(ctx, "adm", "", "", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	login, err := st.ExchangeLoginCode(ctx, g.Code, "", time.Now)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"p", "q", "busy"} {
		if err := st.UpsertProject(ctx, model.Project{ID: id, Path: "/repo/" + id}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := svc.OpenSession(ctx, OpenSessionInput{Project: "busy", ProjectPath: "/repo/busy", MachineID: "m1", Hostname: "h",
		Worktree: "/repo/busy", CCSessionID: "cc-busy"}); err != nil {
		t.Fatal(err)
	}
	web := auth.Principal{Kind: auth.KindWeb, AccountID: login.AccountID, Role: auth.RoleAdmin, WebSession: login.IDHash}
	for _, c := range []struct {
		name string
		p    auth.Principal
		code string
	}{
		{"관리자 기기 토큰", auth.Principal{Kind: auth.KindDevice, AccountID: g.AccountID, Role: auth.RoleAdmin, MachineID: "m-adm", Bearer: true}, auth.CodeAdminBrowserOnly},
		{"공용 토큰(머리)", auth.Principal{Kind: auth.KindShared, Role: auth.RoleAdmin, Bearer: true}, auth.CodeAdminAccountRequired},
		{"공용 토큰(로그인 쿠키)", auth.Principal{Kind: auth.KindShared, Role: auth.RoleAdmin}, auth.CodeAdminAccountRequired},
		{"무인증", auth.Principal{Kind: auth.KindAnonymous, Role: auth.RoleAdmin}, auth.CodeAdminAccountRequired},
		{"회원 화면 세션", auth.Principal{Kind: auth.KindWeb, AccountID: g.AccountID, Role: auth.RoleMember, WebSession: login.IDHash}, auth.CodeAdminOnly},
	} {
		pc := auth.WithPrincipal(ctx, c.p)
		for _, call := range []struct {
			what string
			do   func() (any, error)
		}{
			{"세기", func() (any, error) { return svc.RemoveProject(pc, "p", "", "정리", false) }},
			{"지우기", func() (any, error) { return svc.RemoveProject(pc, "p", "", "정리", true) }},
			{"없는 프로젝트 세기", func() (any, error) { return svc.RemoveProject(pc, "없다", "", "정리", false) }},
			{"막힌 프로젝트 세기", func() (any, error) { return svc.RemoveProject(pc, "busy", "", "정리", false) }},
			{"빈 사유", func() (any, error) { return svc.RemoveProject(pc, "p", "", " ", false) }},
			{"보관", func() (any, error) { return svc.SetProjectView(pc, "p", ProjectArchive) }},
			{"모르는 축", func() (any, error) { return svc.SetProjectView(pc, "p", "nope") }},
		} {
			res, err := call.do()
			var sr *auth.ScreenRefusedError
			if !errors.As(err, &sr) || sr.Verdict.Code != c.code {
				t.Fatalf("%s 의 %s: %+v · %v - 첫머리 판정이 %s 로 거절해야 한다", c.name, call.what, res, err, c.code)
			}
			if r, ok := res.(ProjectRemoval); ok && (r.Counts != nil || r.Project != "") {
				t.Fatalf("%s 의 %s 가 셈을 실었다: %+v", c.name, call.what, r)
			}
		}
	}
	// Tx 재판정: 요청의 주체(관리자 화면 세션)는 첫머리를 지나지만 원장은 회원이다.
	if _, err := st.DB().Exec(`UPDATE account SET role = 'member' WHERE id = $1`, login.AccountID); err != nil {
		t.Fatal(err)
	}
	demoted := auth.WithPrincipal(ctx, web)
	var sr *auth.ScreenRefusedError
	if _, err := svc.RemoveProject(demoted, "p", "", "정리", true); !errors.As(err, &sr) || sr.Verdict.Code != auth.CodeAdminOnly {
		t.Fatalf("원장이 회원으로 내린 뒤 지우기 %v - Tx 재판정이 admin_only 로 거절해야 한다", err)
	}
	if _, err := svc.SetProjectView(demoted, "p", ProjectArchive); !errors.As(err, &sr) || sr.Verdict.Code != auth.CodeAdminOnly {
		t.Fatalf("원장이 회원으로 내린 뒤 보관 %v - Tx 재판정이 admin_only 로 거절해야 한다", err)
	}
	if got, err := st.GetProject(ctx, "p"); err != nil || !got.ArchivedAt.IsZero() {
		t.Fatalf("거절된 지우기 · 보관 뒤 프로젝트 %+v · %v - 그대로여야 한다", got, err)
	}
	if _, err := st.DB().Exec(`UPDATE account SET role = 'admin' WHERE id = $1`, login.AccountID); err != nil {
		t.Fatal(err)
	}
	admin := auth.WithPrincipal(ctx, web)
	if res, err := svc.SetProjectView(admin, "p", ProjectArchive); err != nil || !res.Archived {
		t.Fatalf("관리자 화면 세션의 보관: %+v · %v", res, err)
	}
	if res, err := svc.RemoveProject(admin, "q", "", "정리", true); err != nil || !res.Removed {
		t.Fatalf("관리자 화면 세션의 지우기: %+v · %v", res, err)
	}
}

// 회수 판정은 서버 소유자 계정이면 대상 세션의 계정을 읽지 않고 통과한다(통과 집합은 그대로 - CanReclaim 의 소유자 갈래). 소유자가 아니면 대상을
// 읽어 같은 계정일 때만 통과하고, 대상 읽기 오류는 그대로 오류다.
func TestReclaimVerdictSkipsTheTargetReadForTheOwnerAccount(t *testing.T) {
	owner := func() (string, error) { return "acc-owner", nil }
	errRead := errors.New("대상 읽기 실패")
	for _, c := range []struct {
		name     string
		p        auth.Principal
		target   string
		readErr  error
		wantOK   bool
		wantRead bool
		wantErr  error
	}{
		{"소유자 계정 회원", auth.Principal{Kind: auth.KindWeb, AccountID: "acc-owner", Role: auth.RoleMember}, "acc-x", errRead, true, false, nil},
		{"소유자 계정 기기", auth.Principal{Kind: auth.KindDevice, AccountID: "acc-owner", MachineID: "m"}, "acc-x", errRead, true, false, nil},
		{"대상과 같은 계정", auth.Principal{Kind: auth.KindWeb, AccountID: "acc-a", Role: auth.RoleMember}, "acc-a", nil, true, true, nil},
		{"남의 계정", auth.Principal{Kind: auth.KindWeb, AccountID: "acc-a", Role: auth.RoleMember}, "acc-b", nil, false, true, nil},
		{"대상 읽기 오류", auth.Principal{Kind: auth.KindWeb, AccountID: "acc-a", Role: auth.RoleMember}, "", errRead, false, true, errRead},
		{"대상 없음", auth.Principal{Kind: auth.KindWeb, AccountID: "acc-a", Role: auth.RoleMember}, "", store.ErrNotFound, false, true, nil},
	} {
		read := false
		v, err := reclaimVerdict(c.p, "s-1", owner, func(id string) (string, error) {
			read = true
			return c.target, c.readErr
		})
		if v.OK != c.wantOK || read != c.wantRead || !errors.Is(err, c.wantErr) || (c.wantErr == nil && err != nil) {
			t.Errorf("%s: ok=%v read=%v err=%v", c.name, v.OK, read, err)
		}
	}
}

// TestJudgeWorktreeSuggest 는 등록 제안이 읽을 기기의 판정이다: 기기 토큰은 자기 기기, 옛 id 는 주인 길만, 세션을 못 여는 주체는 거절.
func TestJudgeWorktreeSuggest(t *testing.T) {
	dev := auth.Principal{Kind: auth.KindDevice, AccountID: "kim", MachineID: "d1"}
	cases := map[string]struct {
		p      auth.Principal
		opener OpenerVerdict
		legacy string
		want   []string
	}{
		"소유자 밖 기기는 옛 id 를 안 더한다": {dev, OpenerVerdict{OK: true}, "old", []string{"d1"}},
		"소유자 기기는 옛 id 를 더한다":     {dev, OpenerVerdict{OK: true, OwnerPath: true}, "old", []string{"d1", "old"}},
		"같은 id 는 한 번":            {dev, OpenerVerdict{OK: true, OwnerPath: true}, "d1", []string{"d1"}},
		"공용 토큰은 옛 id 만":          {auth.Principal{Kind: auth.KindShared}, OpenerVerdict{OK: true, OwnerPath: true}, "old", []string{"old"}},
		"공용 토큰 · 옛 id 없음":        {auth.Principal{Kind: auth.KindShared}, OpenerVerdict{OK: true, OwnerPath: true}, " ", nil},
		"세션을 못 여는 주체":            {auth.Principal{Kind: auth.KindWeb, AccountID: "kim"}, OpenerVerdict{Reason: "x"}, "old", nil},
	}
	for name, c := range cases {
		v := JudgeWorktreeSuggest(c.p, c.opener, c.legacy)
		if v.OK != (c.want != nil) || !slices.Equal(v.Machines, c.want) {
			t.Errorf("%s: %+v - %v 여야 한다", name, v, c.want)
		}
	}
}
