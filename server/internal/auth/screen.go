package auth

import (
	"errors"
	"time"
)

// 계정 화면의 주체 판정 - 가입 · 재설정 뒤의 화면(기기 승인 · 관리)이 누구에게 열리는가, 그리고 쓰기 Tx 안에서 그 주체를 지금 사실로
// 다시 재는 판정(설계 「계정 · 토큰 · 행위자」 · 관리자 화면).
//
// ★ 판정이 둘인 까닭. 게이트의 주체(Principal)는 요청이 들어올 때 읽은 것이다. 관리자 쓰기는 그 뒤 쓰기 잠금을 기다리는데, 그사이
// 다른 관리자의 강등 · 끄기 · 로그아웃 · 재설정이 먼저 커밋될 수 있다 - 요청을 받을 때 관리자였다는 사실이 쓸 때도 관리자라는
// 보장이 아니다. 그래서 (1) 표면 판정(JudgeAccountScreen)은 요청 앞에서 빨리 거르고, (2) 쓰기 Tx 안에서 그 주체의 지금 사실을 읽어
// (store 의 Tx.ActorNow → JudgeActorNow) **같은 표면 판정을 다시** 부른다. 판정 함수는 하나다 - 두 자리가 따로 규칙을 적지 않는다.

// ScreenNeed 는 계정 화면이 요구하는 주체다.
type ScreenNeed int

const (
	// NeedAccount 는 계정 세션(화면 로그인)이면 된다 - 기기 승인 화면.
	NeedAccount ScreenNeed = iota + 1
	// NeedAdmin 은 관리자 계정의 세션이어야 한다 - 관리 화면과 그 쓰기.
	NeedAdmin
)

// ScreenVerdict 는 계정 화면 판정이다. OK 가 거짓이면 Code · Reason 을 채운다.
type ScreenVerdict struct {
	OK bool
	// Login 이 참이면 로그인하면 풀린다(계정이 없는 화면 주체 - 무인증 · FD_TOKEN 쿠키). 표면은 401 과 로그인 폼을 낸다. 거짓이면 403 이다.
	Login  bool
	Code   string
	Reason string
}

// 계정 화면 거절 사유(ScreenVerdict.Code).
const (
	CodeAccountLoginRequired = "account_login_required"
	CodeAccountScreenOnly    = "account_screen_only"
	CodeAdminOnly            = "admin_only"
)

// JudgeAccountScreen 은 이 주체가 그 계정 화면을 쓸 수 있는가다. 순수 함수다.
//
// ★ **화면 세션(KindWeb)만 받는다.** 관리자 계정의 기기 토큰(KindDevice)도 거절한다: 기기 토큰은 훅 · MCP 가 쥐는 값이라, 그것을
// 훔친 쪽이 초대 · 재설정 링크를 찍어 내거나 남의 기기를 승인하는 길이 되면 안 된다. 초대 · 승인 · 재설정 · 역할의 「누가」 는
// 계정이어야 원장에 남는다(invite.created_by 는 NOT NULL 외래 키다) - 계정이 없는 주체(전환 단계의 FD_TOKEN · 무인증)도 거절한다.
// REST 표면(전환 주체는 옛 동작)은 이 판정을 안 탄다.
func JudgeAccountScreen(p Principal, need ScreenNeed) ScreenVerdict {
	if p.Kind != KindWeb || p.AccountID == "" {
		switch p.Kind {
		case "", KindShared, KindAnonymous:
			return ScreenVerdict{Login: true, Code: CodeAccountLoginRequired,
				Reason: "이 화면은 계정으로 로그인해야 쓴다 - 로그인 이름 · 암호로 들어와라"}
		}
		return ScreenVerdict{Code: CodeAccountScreenOnly,
			Reason: "이 화면은 브라우저의 계정 로그인으로만 쓴다 - 기기 토큰 · 부트스트랩 토큰으로는 못 쓴다"}
	}
	if need == NeedAdmin && p.Role != RoleAdmin {
		return ScreenVerdict{Code: CodeAdminOnly, Reason: "관리자만 한다"}
	}
	return ScreenVerdict{OK: true, Reason: "계정 세션이다"}
}

// JudgeScreenWriter 는 이 주체가 화면 쓰기(/actions/* · /ui/*)를 낼 수 있는가다. 순수 함수다. 화면 쓰기의 모든 경로가 이 한 판정을
// 지난다(api 의 withScreenWrite).
//
// ★ 화면 쓰기는 브라우저의 것이다. 받는 주체를 **꼽아 둔다**(허용 목록): 화면 세션(KindWeb)과, 계정이 없는 전환 단계의 화면
// 주체(FD_TOKEN 로그인 쿠키 - KindShared, 무인증 - KindAnonymous: 옛 동작 그대로). 기기 토큰(KindDevice)은 관리자 계정의 것이어도
// 거절한다 - 훅 · MCP 가 쥐는 값이고, 출처 머리(Origin · Sec-Fetch-Site)는 브라우저 밖에서 얼마든지 지어 보낼 수 있어 출처 대조로는
// Bearer 를 실은 자동화를 못 거른다. 부트스트랩 토큰과 모르는 꼴도 거절이다(새 주체 꼴이 생겨도 조용히 열리지 않게).
//
// ★ 종류만으로는 모자라다: 전환 단계의 FD_TOKEN 은 로그인 쿠키로도 Authorization 머리로도 같은 KindShared 다. 머리로 온 자격증명
// (Principal.Bearer)은 종류와 상관없이 거절한다 - 브라우저의 폼 · fetch 는 그 머리를 싣지 않고, 싣는 쪽은 자동화다. 받으면 그 쓰기가
// 화면 표면(via=web)의 사람 동작으로 원장에 남는다.
func JudgeScreenWriter(p Principal) ScreenVerdict {
	if p.Bearer {
		return ScreenVerdict{Code: CodeAccountScreenOnly,
			Reason: "화면 쓰기는 브라우저 로그인으로만 한다 - Authorization 머리(기기 토큰 · 공용 토큰)를 실은 요청은 받지 않는다"}
	}
	switch p.Kind {
	case KindWeb, KindShared, KindAnonymous:
		return ScreenVerdict{OK: true, Reason: "화면 주체다"}
	}
	return ScreenVerdict{Code: CodeAccountScreenOnly,
		Reason: "화면 쓰기는 브라우저 로그인으로만 한다 - 기기 토큰 · 부트스트랩 토큰으로는 못 쓴다"}
}

// ActorFact 는 쓰기 Tx 안에서 다시 읽은 주체의 지금 사실이다(store 의 Tx.ActorNow 가 채운다).
type ActorFact struct {
	// AccountFound 는 그 계정 행이 있는가다. Role · Disabled 는 있을 때만 뜻이 있다.
	AccountFound bool
	Role         string
	Disabled     bool
	// SessionFound · SessionExpires 는 주체가 화면 세션(Principal.WebSession)일 때의 그 행이다.
	SessionFound   bool
	SessionExpires time.Time
	// MachineLive 는 주체가 기기 토큰(Principal.MachineID)일 때 그 기기가 철회되지 않았는가다.
	MachineLive bool
}

// ErrActorGone 은 요청을 받은 뒤 그 주체의 자격증명이 사라졌다는 것이다(로그아웃 · 재설정으로 세션이 지워졌다 · 만료 · 기기 철회 ·
// 계정 끄기 · 계정 없음). 그 쓰기는 아무것도 안 바꾸고 거절된다.
var ErrActorGone = errors.New("요청을 받은 뒤 이 로그인이 끝났다(로그아웃 · 재설정 · 철회 · 계정 끄기) - 다시 로그인해라")

// JudgeActorNow 는 요청 때의 주체를 쓰기 Tx 안에서 읽은 지금 사실로 갈음한다. 순수 함수다.
//
// 계정이 없는 주체(전환 단계의 FD_TOKEN · 무인증 · 서버 안 명령)는 다시 읽을 원장 행이 없어 그대로다 - 그 주체의 힘은 원장이 아니라
// 서버 설정이 정한다. 계정 주체는 역할을 지금 값으로 바꾸고, 세션 · 기기가 사라졌거나 계정이 꺼졌으면 ErrActorGone 이다.
func JudgeActorNow(p Principal, f ActorFact, now time.Time) (Principal, error) {
	if p.AccountID == "" {
		return p, nil
	}
	if !f.AccountFound || f.Disabled {
		return Principal{}, ErrActorGone
	}
	if p.WebSession != "" && (!f.SessionFound || !now.Before(f.SessionExpires)) {
		return Principal{}, ErrActorGone
	}
	if p.MachineID != "" && !f.MachineLive {
		return Principal{}, ErrActorGone
	}
	p.Role = f.Role
	return p, nil
}

// ScreenRefusedError 는 계정 화면 · 관리자 쓰기 판정의 거절이다. 쓰기 Tx 안의 재판정(store.Actor.Permit)이 이것을 내고, 표면이 Verdict
// 로 상태 코드(Login 이면 401, 아니면 403)와 사유를 고른다.
type ScreenRefusedError struct{ Verdict ScreenVerdict }

func (e *ScreenRefusedError) Error() string { return e.Verdict.Reason }

// RequireScreen 은 JudgeAccountScreen 을 오류로 옮긴 판정이다 - store.Actor.Permit 에 그대로 꽂는다. 표면 앞의 판정과 쓰기 Tx 안의
// 재판정이 같은 함수를 부른다.
func RequireScreen(need ScreenNeed) func(Principal) error {
	return func(p Principal) error {
		if v := JudgeAccountScreen(p, need); !v.OK {
			return &ScreenRefusedError{Verdict: v}
		}
		return nil
	}
}

// RequireAdmin 은 REST 관리자 쓰기(전환 단계의 FD_TOKEN · 무인증도 관리자다 - Principal.Admin)의 재판정이다. 되돌릴 수 없는 프로젝트
// 쓰기는 이것이 아니라 RequireProjectAdmin 이다.
func RequireAdmin(p Principal) error {
	if !p.Admin() {
		return &ScreenRefusedError{Verdict: ScreenVerdict{Code: CodeAdminOnly, Reason: "관리자만 한다"}}
	}
	return nil
}

// 프로젝트 지우기 · 보관 거절 사유(JudgeProjectAdmin).
const (
	// CodeAdminBrowserOnly 는 관리자 계정이지만 브라우저 로그인이 아닌 주체(기기 토큰 · 머리로 온 자격증명)의 거절이다.
	CodeAdminBrowserOnly = "admin_browser_only"
	// CodeAdminAccountRequired 는 계정이 없는 전권 주체(전환 단계의 공용 토큰 FD_TOKEN · 무인증)의 거절이다 - 단계와 상관없이 관리자
	// 계정을 만들어 브라우저로 로그인해야 한다.
	CodeAdminAccountRequired = "admin_account_required"
)

// ProjectAdminHowTo 는 계정이 없는 서버에서 프로젝트 지우기 · 보관에 이르는 길이다(거절 사유 · fd project rm 안내 · README 「계정
// 화면(웹)」이 같은 절차를 말한다).
const ProjectAdminHowTo = "관리자 계정이 없으면 서버 호스트에서 FD_TOKEN 을 실어 fd admin bootstrap --login <이름> 으로 첫 관리자를 " +
	"만들고(FD_TOKEN 없이 뜬 무인증 서버는 FD_TOKEN 을 주고 다시 띄운 뒤), 이미 있으면 서버 컨테이너 안에서 fd admin recover <login> 으로 " +
	"로그인 코드를 받는다. 그 코드를 브라우저 <서버 주소>/login 에 넣고 관리 화면(/admin)의 「프로젝트 지우기」로 해라"

// JudgeProjectAdmin 은 이 주체가 모든 계정이 함께 보는 프로젝트 행을 지우거나(세기 포함) 그 표시 축(핀 · 보관)을 바꿀 수 있는가다. 순수
// 함수다. 그 쓰기의 모든 길(REST 지우기 · 관리 화면 지우기 · 보드와 옛 대시보드의 핀 · 보관)이 표면 앞 · 서비스 첫머리 · 쓰기 Tx 안 ·
// 멱등 재생에서 이 한 판정을 지난다(RequireProjectAdmin).
//
// ★ **인증 단계와 상관없이 브라우저의 관리자 로그인(화면 세션 KindWeb)만** 받는다 - 관리자 계정 화면의 판정(JudgeAccountScreen
// NeedAdmin)과 화면 쓰기의 판정(JudgeScreenWriter - 머리로 온 자격증명 거절)을 둘 다 지나야 한다.
//   - 관리자 계정의 기기 토큰은 403 admin_browser_only 다. 훅 · MCP 가 쥐는 값이라, 그것을 훔친 쪽이 되돌릴 수 없는 지우기를 내는 길이
//     되면 안 된다.
//   - 계정이 없는 전권 주체(전환 단계의 공용 토큰 - 머리로 와도 로그인 쿠키로 와도 KindShared, 무인증)는 전환 단계에서도 403
//     admin_account_required 다. 그 서버에서도 관리자 계정을 만들어 브라우저로 로그인하는 길이 있다(ProjectAdminHowTo - 전환 단계는
//     공용 토큰과 화면 로그인을 함께 받는다).
//   - 관리자가 아닌 계정 · 부트스트랩 · 모르는 꼴은 admin_only 다(새 주체 꼴이 생겨도 조용히 열리지 않게).
func JudgeProjectAdmin(p Principal) ScreenVerdict {
	switch {
	case p.Kind == KindShared || p.Kind == KindAnonymous:
		return ScreenVerdict{Code: CodeAdminAccountRequired,
			Reason: "프로젝트 지우기 · 보관은 관리자 계정의 브라우저 로그인에서만 한다 - 공용 토큰 · 무인증으로는 전환 단계에서도 못 한다. " +
				ProjectAdminHowTo}
	case !p.Admin():
		return ScreenVerdict{Code: CodeAdminOnly, Reason: "프로젝트 지우기 · 보관은 관리자만 한다"}
	case !JudgeAccountScreen(p, NeedAdmin).OK || !JudgeScreenWriter(p).OK:
		return ScreenVerdict{Code: CodeAdminBrowserOnly,
			Reason: "프로젝트 지우기 · 보관은 브라우저의 관리자 로그인에서만 한다 - 서버 보드의 관리 화면(/admin)에서 해라. " +
				"기기 토큰(훅 · MCP · fd 명령)으로는 관리자 계정이어도 못 한다"}
	}
	return ScreenVerdict{OK: true, Reason: "관리자의 브라우저 로그인이다"}
}

// RequireProjectAdmin 은 JudgeProjectAdmin 을 오류로 옮긴 판정이다 - 프로젝트 지우기 · 보관의 서비스 첫머리 · store.Actor.Permit · 멱등
// 재생에 그대로 꽂는다.
func RequireProjectAdmin(p Principal) error {
	if v := JudgeProjectAdmin(p); !v.OK {
		return &ScreenRefusedError{Verdict: v}
	}
	return nil
}
