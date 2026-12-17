package service

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/board"
	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/store"
)

// 인가 - 누구인지(auth 의 주체)와 무엇을 해도 되는지를 따로 묻는다.
//
// ★ 세션을 이름으로 부르는 쓰기(세션 상태 · 신호 · 워크스페이스 · rekey · 처방 · 받는 곳 · pick · finish · land · 판단 · 항목 쓰기)는
// 경로 · 본문의 세션 id 만으로 움직였다. 기기 토큰이 생긴 뒤로는 그 id 가 남의 기기 세션이면 남의 카드에 신호를 박고, 남의 선점을
// 놓고, 남의 줄을 닫는다. 그래서 그 쓰기 전부가 **맨 앞에서** actOnSession 하나를 지나고, 판정은 순수 함수 CanActOnSession 하나다.
// 거절은 아무것도 쓰기 전이라 원장 변화가 0 이다(logFail 의 실패 이벤트도 안 남는다). 그 목록을 감사 시험이 잠근다
// (authz_audit_test.go: 세션을 받는 서비스 쓰기 전부의 첫 문장이 이 호출이다).
//
// ★ 사람이 남의 세션 몫을 푸는 일(선점 회수 · 줄 행 회수 · 화면의 폐기 · 남의 카드 닫기)은 세션 대행이 아니라 **사람 동작**이다. 축이
// 기기가 아니라 계정이다: 소유자 · 관리자, 또는 대상 세션과 같은 계정(CanReclaim · CanCloseCard). 세션 몫의 판정(기기 축)을 거기에
// 그대로 걸면 은퇴한 기기의 낡은 카드 · 선점을 아무도 못 풀고, 판정을 안 걸면 다른 계정이 403 의 안내대로 회수 표면으로 돌아가 남의
// 일을 푼다.
//
// ★ 보드 조회(GET)는 세션 · 항목 · 이벤트를 쓰지 않는다(파생 캐시 ref_state · change_set 만 채운다). 서버 디스크에서 사라진 워크트리의
// 카드도 닫지 않고 표시만 한다 - 서버 디스크에 없다는 것은 그 기기에서도 사라졌다는 증거가 아니다(gone_worktree.go).

// SessionAuthz 는 세션 하나에 대한 인가 판정이다. 사유를 늘 채운다.
type SessionAuthz struct {
	OK     bool
	Reason string
	// MissingReason 은 판정은 지나는데 사유가 빠졌다는 것이다(CanCloseCard). 거절(403)이 아니라 입력 부족(400)이다.
	MissingReason bool
}

// CanActOnSession 은 주체 p 가 세션 sess 의 몫으로 써도 되는가다. 순수 함수다.
//
//   - 기기 토큰: 세션의 기기 = 토큰의 기기일 때만. 계정이 같아도 기기가 다르면 거절한다 - 세션 정체가 (기기, 작업 트리, cc) 3중키라
//     다른 기기에서 그 세션 몫을 쓰는 것은 그 세션이 한 일이 아니다.
//   - 공용 토큰 · 무인증(전환 단계): 통과. 그 주체는 기기를 몰라 가를 축이 없고, 지금 배포(FD_TOKEN 하나로 붙는 기기 · 훅 · 보드)가
//     그 길로 돈다. 계정 단계(FD_AUTH=accounts)의 REST 에는 그 주체가 오지 않는다(게이트가 401).
//   - 게이트를 안 지난 ctx(서버 안 명령 · 시험의 직접 호출, 영값 주체): 통과. 요청이 아니다.
//   - 화면 세션 · 부트스트랩 · 모르는 갈래: 거절. 기기가 없는 주체는 세션 몫을 할 수 없다 - 새 주체 갈래가 생기면 열리는 쪽이 아니라
//     닫히는 쪽으로 넘어진다.
func CanActOnSession(p auth.Principal, sess model.Session) SessionAuthz {
	switch p.Kind {
	case auth.KindDevice:
		if p.MachineID != "" && p.MachineID == sess.MachineID {
			return SessionAuthz{OK: true, Reason: "세션의 기기가 이 토큰의 기기다"}
		}
		return SessionAuthz{Reason: fmt.Sprintf("세션 %s 는 이 토큰의 기기(%s)의 것이 아니다 - 세션 몫의 쓰기는 그 세션을 연 기기만 한다",
			clip(sess.ID, 64), clip(p.MachineID, 64))}
	case auth.KindShared, auth.KindAnonymous:
		return SessionAuthz{OK: true, Reason: "전환 단계 주체(공용 토큰 · 무인증)는 기기를 몰라 가르지 않는다(옛 동작)"}
	case "":
		return SessionAuthz{OK: true, Reason: "게이트를 안 지난 서버 안 호출이다"}
	}
	return SessionAuthz{Reason: fmt.Sprintf("%s 주체는 기기가 없어 세션 몫을 쓸 수 없다 - 남의 선점 · 줄을 푸는 일은 회수 표면으로 한다",
		clip(string(p.Kind), 32))}
}

// SessionForbiddenError 는 CanActOnSession 의 거절이다(403). 아무것도 쓰기 전에 난다.
type SessionForbiddenError struct {
	What      string // 무엇이 거절됐나(beat · finish …)
	SessionID string
	Reason    string
}

func (e *SessionForbiddenError) Error() string {
	return fmt.Sprintf("%s 거절: %s", e.What, e.Reason)
}

// Guidance 는 이 거절의 처방이다(API 의 403 session_not_yours 가 그대로 싣는다 - judge.SessionNotYoursGuidance). 받는 쪽이 같은 계정의 다른
// 기기여도 회수를 단독 길로 내지 않는다 - 그 카드를 연 기기에서 이어 하라고 먼저 말하고, 회수는 그 카드가 끝났을 때로 좁힌다.
func (e *SessionForbiddenError) Guidance() string { return judge.SessionNotYoursGuidance }

// actOnSession 은 세션을 부르는 쓰기가 맨 앞에서 부르는 유일한 자리다. 세션 id 가 비면(세션 없는 쓰기 - CLI · 서버 안 호출) 판정할
// 세션이 없어 통과한다.
//
// ★ **명시했지만 원장에 없는 세션은 여기서 404 다**(기기 토큰). 생략(빈 id)과 「없는 세션을 댔다」는 다른 입력이다 - 통과시키면
// 세션을 안 읽는 쓰기(꼬리표 · 선행 끊기)가 항목을 바꾸고 없는 세션 id 로 이벤트를 남긴다. 거절은 아무것도 쓰기 전이다.
//
// ★ 세션 행을 읽는 것은 기기 토큰 주체뿐이다 - 다른 갈래의 판정은 세션과 무관해(CanActOnSession), 훅마다 오는 신호에 읽기 한 번을
// 더하지 않는다. 전환 단계 주체의 「없는 세션」은 옛 동작 그대로 뒤의 쓰기가 제 자리에서 다룬다.
func (s *Service) actOnSession(ctx context.Context, sessionID, what string) error {
	if sessionID == "" {
		return nil
	}
	p := principalOf(ctx)
	sess := model.Session{ID: sessionID}
	if p.Kind == auth.KindDevice {
		got, err := s.st.GetSession(ctx, sessionID)
		if err != nil {
			return err // 없음은 store 의 NotFound(404) 그대로다
		}
		sess = got
	}
	if v := CanActOnSession(p, sess); !v.OK {
		s.log.WarnContext(ctx, "세션 몫의 쓰기를 거절했다(남의 기기 세션)",
			"what", what, "session_id", clip(sessionID, 64), "principal", p.Label())
		return &SessionForbiddenError{What: what, SessionID: sessionID, Reason: v.Reason}
	}
	return nil
}

// sessionPermit 은 저장 계층의 쓰기 트랜잭션이 다시 읽은 지금 주체 · 세션으로 세션 몫 인가(CanActOnSession)를 재는 함수다 - 부모 칸을
// 쓰는 쓰기(store.ParentWrite · store.MoveWrite)의 SessionPermit 에 꽂는다. 거절은 actOnSession 과 같은 *SessionForbiddenError 다.
func sessionPermit(what string) func(auth.Principal, model.Session) error {
	return func(p auth.Principal, sess model.Session) error {
		if v := CanActOnSession(p, sess); !v.OK {
			return &SessionForbiddenError{What: what, SessionID: sess.ID, Reason: v.Reason}
		}
		return nil
	}
}

// CanCloseCard 는 주체 p 가 세션 sess(계정 account) 의 카드를 닫아도 되는가다. 순수 함수다.
//
// 카드 닫기는 두 갈래다. 그 세션을 연 기기(또는 전환 단계 주체)의 닫기는 세션 몫이라 CanActOnSession 그대로다. 남의 카드 닫기는
// **사람 동작**이다 - 은퇴한 기기의 낡은 카드는 그 기기가 다시 오지 않으니 다른 기기에서 닫을 길이 있어야 한다:
//   - 같은 계정의 기기 · 화면 세션, 또는 관리자: 사유가 있으면 통과. 사유는 원장(session.state 이벤트)에 남는다 - 남의 카드를 사유 없이
//     닫으면 그 세션 쪽에서 왜 닫혔는지 되짚을 수 없다. 사유만 빠졌으면 MissingReason 이다(거절이 아니라 입력 부족).
//   - 다른 계정(관리자 아님) · 부트스트랩 · 모르는 갈래: 거절.
func CanCloseCard(p auth.Principal, sess model.Session, account, why string) SessionAuthz {
	if v := CanActOnSession(p, sess); v.OK {
		return v
	}
	switch p.Kind {
	case auth.KindDevice, auth.KindWeb:
		if !p.Admin() && (p.AccountID == "" || p.AccountID != account) {
			return SessionAuthz{Reason: fmt.Sprintf("세션 %s 는 다른 계정의 카드다 - 남의 카드 닫기는 같은 계정이나 관리자만 한다",
				clip(sess.ID, 64))}
		}
		if strings.TrimSpace(why) == "" {
			return SessionAuthz{MissingReason: true, Reason: "다른 기기의 카드를 닫으려면 사유가 필요하다 - 그 세션 쪽에서 왜 닫혔는지 원장에서 읽는다"}
		}
		return SessionAuthz{OK: true, Reason: "같은 계정이나 관리자가 사유를 달아 닫는 사람 동작이다"}
	}
	return SessionAuthz{Reason: fmt.Sprintf("%s 주체는 남의 카드를 닫을 수 없다", clip(string(p.Kind), 32))}
}

// authorizeSessionState 는 SetState 가 맨 앞에서 부르는 판정이다. 닫기(done)가 아니면 세션 몫의 쓰기 그대로(actOnSession)이고, 닫기면
// 그 기기의 닫기 또는 사람의 닫기(CanCloseCard)다.
func (s *Service) authorizeSessionState(ctx context.Context, sessionID string, st model.SessionState, why string) error {
	if st != model.SessionDone || sessionID == "" {
		return s.actOnSession(ctx, sessionID, "session state")
	}
	p := principalOf(ctx)
	sess := model.Session{ID: sessionID}
	account := ""
	if p.Kind == auth.KindDevice || p.Kind == auth.KindWeb {
		got, err := s.st.GetSession(ctx, sessionID)
		if err != nil {
			return err
		}
		sess = got
		if !CanActOnSession(p, sess).OK {
			if account, err = s.st.SessionAccount(ctx, sessionID); err != nil {
				return err
			}
		}
	}
	v := CanCloseCard(p, sess, account, why)
	switch {
	case v.OK:
		return nil
	case v.MissingReason:
		return &RefusedError{What: "session close", Reason: v.Reason,
			Guidance: "fd close --session <카드 id> --why <사유>"}
	}
	s.log.WarnContext(ctx, "남의 카드 닫기를 거절했다", "session_id", clip(sessionID, 64), "principal", p.Label())
	return &SessionForbiddenError{What: "session close", SessionID: sessionID, Reason: v.Reason}
}

// SessionWrite 는 멱등 재생 전에 다시 잴 세션 몫의 쓰기 하나다(api 의 withIdempotency). State 가 차면 세션 상태 쓰기다.
type SessionWrite struct {
	SessionID string
	State     model.SessionState
	Why       string
}

// AuthorizeSessionWrite 는 그 쓰기를 **지금** 해도 되는가다 - 저장된 응답을 재생하기 전에 지금의 인가를 다시 잰다. 처음 처리 때와
// 같은 판정 함수다(SetState 의 authorizeSessionState, 나머지는 actOnSession). 아무것도 쓰지 않는다.
//
// ★ 왜: 멱등 표의 성공 응답은 그 판의 인가로 받은 것이다. 판정이 좁아진 판으로 올린 뒤 같은 키를 다시 보내면, 재생은 쓰기를 다시 하지
// 않지만 지금이면 403 일 쓰기의 성공을 내준다.
func (s *Service) AuthorizeSessionWrite(ctx context.Context, w SessionWrite) error {
	if w.State != "" {
		return s.authorizeSessionState(ctx, w.SessionID, w.State, w.Why)
	}
	return s.actOnSession(ctx, w.SessionID, "replay")
}

// ReclaimForbiddenError 는 CanReclaim 의 거절이다(403). 아무것도 쓰기 전에 난다.
type ReclaimForbiddenError struct {
	What, SessionID, Reason string
}

func (e *ReclaimForbiddenError) Error() string { return fmt.Sprintf("%s 거절: %s", e.What, e.Reason) }

// CanReclaim 은 주체 p 가 남의 세션(계정 target) 몫 - 선점 · 줄 행 - 을 회수해도 되는가다. 순수 함수다. owner 는 서버 소유자 계정이다.
//
//   - 전환 단계 주체(공용 토큰 · 무인증) · 서버 안 호출: 통과(옛 동작 - 누구인지 몰라 가를 축이 없다).
//   - 기기 토큰 · 화면 세션: 소유자 계정, 관리자, 또는 대상 세션과 같은 계정일 때만. 다른 계정의 회원이 남의 선점을 풀면 그 계정의
//     작업이 사라진다 - 403 session_not_yours 의 안내가 회수 표면을 가리켜도 그 표면이 같은 축을 지킨다.
//   - 부트스트랩 · 모르는 갈래: 거절.
func CanReclaim(p auth.Principal, owner, target string) SessionAuthz {
	switch p.Kind {
	case auth.KindShared, auth.KindAnonymous:
		return SessionAuthz{OK: true, Reason: "전환 단계 주체는 누구인지 몰라 가르지 않는다(옛 동작)"}
	case "":
		return SessionAuthz{OK: true, Reason: "게이트를 안 지난 서버 안 호출이다"}
	case auth.KindDevice, auth.KindWeb:
		switch {
		case p.Admin():
			return SessionAuthz{OK: true, Reason: "관리자다"}
		case p.AccountID != "" && p.AccountID == owner:
			return SessionAuthz{OK: true, Reason: "서버 소유자 계정이다"}
		case p.AccountID != "" && p.AccountID == target:
			return SessionAuthz{OK: true, Reason: "대상 세션과 같은 계정이다"}
		}
		return SessionAuthz{Reason: "대상 세션은 다른 계정의 것이다 - 회수는 소유자 · 관리자, 또는 그 세션과 같은 계정만 한다"}
	}
	return SessionAuthz{Reason: fmt.Sprintf("%s 주체는 회수할 수 없다", clip(string(p.Kind), 32))}
}

// AuthorizeReclaim 은 회수 셋(Reclaim · ReleaseLane · DropItem)이 쓰기 잠금 **밖**에서 먼저 부르는 빠른 판정이다. holder 는 회수 대상 세션
// id 다(화면은 본문이 실은 본 대상, REST · CLI 는 서버가 관측한 대상) - 비면(풀 것이 없다) 판정할 대상이 없어 통과한다. 아무것도 쓰지
// 않는다. 권위는 잠금 안의 authorizeReclaimTx 다(지금 주체 · 실제 대상 - 이 판정 뒤 잠금을 기다리는 사이 강등 · 로그아웃이 끼어도 쓰지 않게).
func (s *Service) AuthorizeReclaim(ctx context.Context, holder, what string) error {
	return s.judgeReclaim(ctx, principalOf(ctx), holder, what,
		func() (string, error) { return s.st.OwnerAccount(ctx) },
		func(id string) (string, error) { return s.st.SessionAccount(ctx, id) })
}

// authorizeReclaimTx 는 쓰기 Tx 안의 회수 판정이다: p 는 그 Tx 에서 다시 읽은 지금 주체(t.RequireActor), holder 는 잠금 안에서 확정한 대상
// (첫 실행은 실제 대상, 재생은 저장된 첫 응답의 대상)이고, 소유자 · 대상 계정은 그 Tx 의 스냅숏으로 읽는다. AuthorizeReclaim 과 같은
// 판정(CanReclaim)이다.
func (s *Service) authorizeReclaimTx(ctx context.Context, t *store.Tx, p auth.Principal, holder, what string) error {
	return s.judgeReclaim(ctx, p, holder, what, t.OwnerAccount, t.SessionAccount)
}

// judgeReclaim 은 회수 판정의 본체다 - 판정은 reclaimVerdict 하나이고, 원장 읽기(소유자 · 대상 세션의 계정)만 부르는 쪽이 고른다(잠금 밖
// 풀 · 잠금 안 Tx).
func (s *Service) judgeReclaim(ctx context.Context, p auth.Principal, holder, what string,
	ownerOf func() (string, error), accountOf func(string) (string, error)) error {
	if holder == "" {
		return nil // 풀 대상이 없다
	}
	v, err := reclaimVerdict(p, holder, ownerOf, accountOf)
	if err != nil {
		return err
	}
	if !v.OK {
		s.log.WarnContext(ctx, "다른 계정 세션의 회수를 거절했다", "what", what,
			"session_id", clip(holder, 64), "principal", p.Label())
		return &ReclaimForbiddenError{What: what, SessionID: holder, Reason: v.Reason}
	}
	return nil
}

// reclaimVerdict 는 주체 p 가 카드 holder 의 몫을 회수할 수 있나다: 서버 소유자 계정(ownerOf)과 대상 세션의 계정(accountOf - 회수는
// store.SessionAccount: 세션 행의 계정, 비면 그 기기의 계정)을 읽어 CanReclaim 으로 잰다. 대상 세션이 원장에 없으면 계정 없음으로 잰다(소유자 ·
// 관리자만 통과). 원장을 읽을 것 없이 통과하는 주체(전환 단계 · 서버 안 호출 · 관리자)는 아무것도 읽지 않고, 서버 소유자 계정은 대상 계정을
// 읽지 않는다(대상과 무관한 통과라 통과 집합은 같다 - 대상 읽기 오류가 소유자 통과를 막지 않는 차이뿐이다). 회수 판정(judgeReclaim)과 화면의
// 끝 관측 범위(endSeesOf)가 이 하나를 부른다 - 회수할 수 있는 사람과 끝을 보는 사람이 대상 계정을 읽는 규칙에서 갈리지 않게.
func reclaimVerdict(p auth.Principal, holder string, ownerOf func() (string, error), accountOf func(string) (string, error)) (SessionAuthz, error) {
	if v := CanReclaim(p, "", ""); v.OK {
		return v, nil
	}
	owner, err := ownerOf()
	if err != nil {
		return SessionAuthz{}, err
	}
	if v := CanReclaim(p, owner, ""); v.OK {
		return v, nil // 서버 소유자 계정은 대상과 무관하게 통과다 - 대상 계정을 안 읽는다(화면 범위에서 카드마다 도는 읽기)
	}
	target, err := accountOf(holder)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return SessionAuthz{}, err
	}
	return CanReclaim(p, owner, target), nil
}

// SessionOpenerError 는 세션을 열 수 없는 주체(화면 세션 · 부트스트랩 · 모르는 갈래)가 세션을 열려 한 것이다(403).
type SessionOpenerError struct{ Reason string }

func (e *SessionOpenerError) Error() string { return "session open 거절: " + e.Reason }

// CodeProjectUnregistered 는 미등록 프로젝트의 세션 열기 거절(409)의 코드다 - 분류와 멱등 저장 판정(「아직 준비 안 됨」)이 이 하나를 쓴다.
const CodeProjectUnregistered = "project_unregistered"

// UnregisteredProjectError 는 원장에 없는 프로젝트 키로 세션을 열려 했는데 이 열기가 자동 등록할 수 없는 것이다(409). 등록
// (POST /api/v1/projects - `fd project register`)이 끝나면 같은 요청이 선다(멱등 저장에서 빠지는 「아직 준비 안 됨」 거절).
type UnregisteredProjectError struct{ Project string }

func (e *UnregisteredProjectError) Error() string {
	return fmt.Sprintf("session open 거절: 프로젝트 %q 가 등록되지 않았다", clip(e.Project, 64))
}

// OpenerVerdict 는 세션 열기 주체의 판정이다. OK 면 세션을 연다.
//   - OwnerPath 는 그 주체가 **소유자 쪽**인가다(계정 단위) - 지문 없는 옛 프로젝트 · 루트를 안 실은 열기를 지금처럼 열고
//     (judge.JudgeSessionRepo), 등록에서 지문을 맡긴다(judge.AdoptBasis.Trusted).
//   - MountHost 는 그 주체가 **서버 마운트를 제공하는 기기**인가다(기기 단위, OwnerPath 의 부분) - 클라이언트가 준 project_path 를 서버
//     git 이 읽어도 되고, 마운트 사실을 그 세션의 사실로 받고, 자동 등록(깃발이 켜졌을 때)을 해도 된다. 같은 소유자 계정의 다른 기기는
//     같은 절대경로가 다른 체크아웃일 수 있어 자기 관측만 쓴다(store.MountMachine).
type OpenerVerdict struct {
	OK        bool
	OwnerPath bool
	MountHost bool
	Reason    string
}

// JudgeSessionOpener 는 이 주체가 세션을 열어도 되는가와 소유자 쪽 · 마운트 기기인가다. 순수 함수다. owner 는 소유자 계정 id 다
// (store.OwnerAccount - 비면 소유자를 확정한 기록이 없다). mountMachine 은 소유자 계정의 마운트 기기 id 다(store.MountMachine - 비면 모른다).
//
// ★ 등록 단계(U-REG) 전에는 소유자 밖 계정의 기기가 세션을 아예 못 열었다 - 세션 열기가 클라이언트가 준 project_path 로 처음 보는
// 프로젝트를 등록하고 서버가 소유자 홈 마운트 안의 그 경로를 git 으로 읽었기 때문이다. 이제 그 길(경로 읽기 · 자동 등록)만 주인 길에 남기고
// 세션 열기 자체는 기기 누구에게나 연다. 소유자 밖 기기는 **등록된** 프로젝트에만 세션을 열고(미등록은 409 project_unregistered), 서버는
// 그 기기가 실어 온 경로를 읽지 않는다(OpenSession).
//   - 전환 단계 주체(공용 토큰 · 무인증)와 게이트를 안 지난 서버 안 호출: 열고, 주인 길이다 - 지금 배포가 그 길로 돈다.
//   - 기기 토큰: 연다. 소유자 계정의 기기일 때만 소유자 쪽이고, 그 가운데 마운트 기기일 때만 마운트 기기다.
//   - 그 밖(화면 세션 · 부트스트랩 · 모르는 갈래): 거절 - 세션은 기기가 연다. 계정 id 만 견주면 소유자의 화면 세션(기기가 없어 본문의
//     기기값으로 세션을 연다)과 계정이 빈 부트스트랩 주체까지 지난다.
func JudgeSessionOpener(p auth.Principal, owner, mountMachine string) OpenerVerdict {
	switch p.Kind {
	case auth.KindShared, auth.KindAnonymous:
		return OpenerVerdict{OK: true, OwnerPath: true, MountHost: true, Reason: "전환 단계 주체다(공용 토큰 · 무인증) - 옛 동작"}
	case "":
		return OpenerVerdict{OK: true, OwnerPath: true, MountHost: true, Reason: "게이트를 안 지난 서버 안 호출이다"}
	case auth.KindDevice:
		if owner != "" && p.AccountID == owner {
			if p.MachineID != "" && p.MachineID == mountMachine {
				return OpenerVerdict{OK: true, OwnerPath: true, MountHost: true, Reason: "소유자 계정의 마운트 기기다"}
			}
			return OpenerVerdict{OK: true, OwnerPath: true,
				Reason: "소유자 계정의 다른 기기다 - 서버 마운트를 이 기기의 경로로 읽지 않고 이 기기의 관측만 쓴다"}
		}
		return OpenerVerdict{OK: true, Reason: "소유자 밖 계정의 기기다 - 등록된 프로젝트에만 열고 서버 마운트를 이 기기의 경로로 읽지 않는다"}
	}
	return OpenerVerdict{Reason: fmt.Sprintf("%s 주체는 세션을 열 수 없다 - 세션은 기기 토큰으로 연다", clip(string(p.Kind), 32))}
}

// sessionOpener 는 OpenSession 이 맨 앞에서 부르는 인가다(거절이면 *SessionOpenerError). 주인 길인가는 openerVerdict 가 같은 판정으로
// 다시 낸다 - 인가 감사(authzaudit)가 첫 문장의 인가를 `if err := …; err != nil` 꼴로만 받기 때문이고, 소유자 계정은 한 번 확정한 기록이라
// 두 읽기 사이에 바뀌지 않는다.
func (s *Service) sessionOpener(ctx context.Context) error {
	v, err := s.openerVerdict(ctx)
	if err != nil {
		return err
	}
	if !v.OK {
		s.log.WarnContext(ctx, "세션을 열 수 없는 주체의 세션 열기를 거절했다", "principal", principalOf(ctx).Label())
		return &SessionOpenerError{Reason: v.Reason}
	}
	return nil
}

// openerVerdict 는 지금 주체의 JudgeSessionOpener 다 - 소유자를 견주는 갈래(기기 토큰)만 원장을 읽고, 마운트 기기는 소유자 계정의 기기일
// 때만 읽는다.
func (s *Service) openerVerdict(ctx context.Context) (OpenerVerdict, error) {
	p := principalOf(ctx)
	owner, mount := "", ""
	if p.Kind == auth.KindDevice {
		var err error
		if owner, err = s.st.OwnerAccount(ctx); err != nil {
			return OpenerVerdict{}, err
		}
		if owner != "" && p.AccountID == owner {
			if mount, err = s.st.MountMachine(ctx, owner); err != nil {
				return OpenerVerdict{}, err
			}
		}
	}
	return JudgeSessionOpener(p, owner, mount), nil
}

// SessionRepoMismatchError 는 세션 열기가 실은 저장소(루트 커밋)가 그 키의 프로젝트 지문과 맞지 않는 것이다(409 fingerprint_mismatch -
// judge.JudgeSessionRepo). 쓰기 전의 거절이라 원장 변화가 0 이다.
type SessionRepoMismatchError struct{ Project string }

func (e *SessionRepoMismatchError) Error() string {
	return fmt.Sprintf("session open 거절: 이 저장소는 프로젝트 %q 로 등록된 저장소와 루트 커밋이 맞지 않는다", clip(e.Project, 64))
}

// CanRegisterProject 는 주체 p 가 프로젝트를 등록해도 되는가다(POST /api/v1/projects). 순수 함수다. 만드는 권한은 구성원 누구나다
// (보관 · 지우기는 관리자 - JudgeProjectAdmin). 지문은 기기의 git 에서 오므로 등록은 기기가 한다:
//   - 계정의 기기 토큰: 통과.
//   - 전환 단계 주체(공용 토큰 · 무인증)와 서버 안 호출: 통과 - 그 주체는 지금도 세션 열기의 자동 등록으로 프로젝트를 만든다.
//   - 그 밖(화면 세션 · 부트스트랩 · 계정 빈 기기 · 모르는 갈래): 거절.
func CanRegisterProject(p auth.Principal) SessionAuthz {
	switch p.Kind {
	case auth.KindShared, auth.KindAnonymous:
		return SessionAuthz{OK: true, Reason: "전환 단계 주체다(공용 토큰 · 무인증) - 세션 열기의 자동 등록과 같은 문"}
	case "":
		return SessionAuthz{OK: true, Reason: "게이트를 안 지난 서버 안 호출이다"}
	case auth.KindDevice:
		if p.AccountID != "" && p.MachineID != "" {
			return SessionAuthz{OK: true, Reason: "계정의 기기 토큰이다"}
		}
	}
	return SessionAuthz{Reason: fmt.Sprintf("%s 주체는 프로젝트를 등록할 수 없다 - 등록은 저장소가 있는 기기의 토큰으로 한다(`fd project register`)",
		clip(p.Label(), 32))}
}

// RegisterForbiddenError 는 등록할 수 없는 주체의 등록이다(403).
type RegisterForbiddenError struct{ Reason string }

func (e *RegisterForbiddenError) Error() string { return "project register 거절: " + e.Reason }

// DefaultAssignee 는 담당자가 빈 카드를 사람 차례(status:human)로 만드는 주체 p 가 채울 담당자다. 순수 함수다. owner 는 서버
// 소유자 계정이다(없으면 빈 글).
//
// 빈 카드에 담당자를 채우는 것도 담당자 정하기라 판정은 CanAssign 하나다: CanAssign(p, owner, "") 가 통과하는 주체(관리자 · 소유자
// 계정)만 자기 계정이 되고, 그 밖 - 회원(남이 맡지 않은 카드라도 /assign 으로는 자기를 못 앉힌다), 전환 단계 주체(공용 토큰 ·
// 무인증), 서버 안 호출 - 은 소유자 계정이다. 꼬리표 쓰기가 /assign 의 판정을 돌아가는 길이 되지 않는다. 빈 글이면 정할 계정이
// 없다는 뜻이고, 부르는 자리가 거절한다(no_assignee_account).
func DefaultAssignee(p auth.Principal, owner string) string {
	if CanAssign(p, owner, "").OK {
		return p.AccountID
	}
	return owner
}

// CanAssign 은 주체 p 가 담당자가 current 인 카드의 담당자를 바꿔도 되는가다. 순수 함수다. owner 는 서버 소유자 계정이다.
//
// 규칙은 하나다: **계정이 정해진 주체**가 관리자이거나, 소유자 계정이거나, 그 카드의 지금 담당자(넘기기)일 때만. 남이 맡은 카드를
// 다른 회원이 가져가거나 넘기면 403 이다.
//   - 전환 단계 주체(공용 토큰 · 무인증)는 역할이 admin 이어도 통과하지 않는다 - assign 은 새 동사라 지킬 옛 동작이 없고, 누구인지
//     모르는 주체가 담당자를 정하면 원장의 행위자가 비어 그 결정을 누가 했는지 되짚을 수 없다. `fd login` 으로 기기 토큰을 받는다.
//   - 게이트를 안 지난 서버 안 호출(영값 주체) · 부트스트랩 · 모르는 갈래도 계정이 없어 거절이다(닫히는 쪽).
func CanAssign(p auth.Principal, owner, current string) SessionAuthz {
	if p.AccountID == "" {
		return SessionAuthz{Reason: fmt.Sprintf("%s 주체는 담당자를 정할 수 없다 - 계정이 정해진 주체(기기 토큰 · 화면 세션)만 한다",
			clip(p.Label(), 32))}
	}
	switch {
	case p.Admin():
		return SessionAuthz{OK: true, Reason: "관리자다"}
	case p.AccountID == owner:
		return SessionAuthz{OK: true, Reason: "서버 소유자 계정이다"}
	case p.AccountID == current:
		return SessionAuthz{OK: true, Reason: "이 카드의 지금 담당자다(넘기기)"}
	}
	return SessionAuthz{Reason: "이 카드는 다른 계정이 맡았다 - 담당자는 소유자 · 관리자, 또는 지금 담당자만 바꾼다"}
}

// CanReviseSubprojects 는 주체 p 가 서브 프로젝트 정의를 고쳐도 되는가다(set · rm · ack). 순수 함수다. 서비스(ReviseSubprojects -
// 같은 키의 재시도도 그 함수를 처음부터 다시 지난다)가 이 판정 하나만 거친다. 규칙은 canWriteAsAccount 다 - 정의는 구성원 누구나
// 고친다(관리자 전용이 아니다). 개정의 작성자 · 기기가 이 주체에서 나온다.
func CanReviseSubprojects(p auth.Principal) SessionAuthz {
	return canWriteAsAccount(p, "서브 프로젝트를 고칠")
}

// CanSetItemParent 는 주체 p 가 이미 있는 카드의 부모를 바꾸거나 떼도 되는가다(사람 라우트 POST /api/v1/items/{id}/parent). 순수
// 함수다. 카드 고정과 같은 규칙(canWriteAsAccount)이다 - 새 동사라 지킬 옛 동작이 없고, 누구인지 모르는 주체(공용 토큰 · 무인증)에게
// 새 권한을 주지 않는다. add 의 부모 · finish 후속의 기본 부모는 기존 부모를 덮지 않으므로(새 카드 · 빈 칸만) 이 판정의 우회로가 아니다.
func CanSetItemParent(p auth.Principal) SessionAuthz {
	return canWriteAsAccount(p, "카드의 부모를 바꿀")
}

// canWriteAsAccount 는 계정 주체만 하는 쓰기(서브 프로젝트 정의 · 카드 고정 · 카드 부모)의 판정 하나다. 순수 함수다. what 은 거절
// 문구의 동사구(「…할 수 없다」 앞)다.
//
//   - 통과: **계정이 정해진** 기기 토큰(그 기기가 있다)이나 화면 세션. 역할은 묻지 않는다.
//   - 거절: 전환 단계 주체(공용 토큰 · 무인증) - 새 동사라 지킬 옛 동작이 없고, 누구인지 모르면 기록의 작성자가 빈다(CanAssign 과 같은
//     까닭). 부트스트랩 · 게이트를 안 지난 영값 주체 · 모르는 갈래 · 화면 밖 경로의 화면 세션도 거절이다(닫히는 쪽).
func canWriteAsAccount(p auth.Principal, what string) SessionAuthz {
	if p.AccountID == "" {
		return SessionAuthz{Reason: fmt.Sprintf("%s 주체는 %s 수 없다 - 계정이 정해진 주체(기기 토큰 · 화면 세션)만 한다",
			clip(p.Label(), 32), what)}
	}
	switch {
	case p.Kind == auth.KindDevice && p.MachineID != "":
		return SessionAuthz{OK: true, Reason: "계정의 기기 토큰이다"}
	case p.Kind == auth.KindWeb && p.Screen:
		return SessionAuthz{OK: true, Reason: "계정의 화면 세션이다"}
	}
	return SessionAuthz{Reason: fmt.Sprintf("%s 주체는 %s 수 없다 - 기기 토큰이나 화면에서만 한다", clip(p.Label(), 32), what)}
}

// accountWriteGate 는 사람이 치는 계정 쓰기(서브 프로젝트 정의 · 카드 고정 · 카드 부모)의 잠금 밖 관문 하나다(쓰기 0): 화면 주체는
// 세션을 못 대고(screenSession - 400), 인가(permit, 403 - 세션 조회 전에 계정 없는 주체를 거른다), 세션이 그 기기의 것인가
// (actOnSession). 그 주체를 돌려준다. 입구마다 다른 것은 거절의 꼴(screenSession · permit)과 동사(what)뿐이다.
func (s *Service) accountWriteGate(ctx context.Context, sessionID, what string, screenSession error,
	permit func(auth.Principal) error) (auth.Principal, error) {
	p := principalOf(ctx)
	if p.Screen && sessionID != "" {
		return p, screenSession
	}
	if err := permit(p); err != nil {
		return p, err
	}
	return p, s.actOnSession(ctx, sessionID, what)
}

// subprojectWriteGate 는 서브 프로젝트 쓰기(정의 · 고정)의 accountWriteGate 다(CanReviseSubprojects 403 · 화면 세션 400 subproject_session).
func (s *Service) subprojectWriteGate(ctx context.Context, sessionID, what string) (auth.Principal, error) {
	return s.accountWriteGate(ctx, sessionID, what, &SubprojectBadRequestError{Code: CodeSubprojectSession,
		Reason: "화면 주체가 세션을 댔다 - 화면의 쓰기는 세션 몫이 아니다", Guidance: "session_id 를 빼라."},
		func(p auth.Principal) error {
			if v := CanReviseSubprojects(p); !v.OK {
				return &SubprojectForbiddenError{Reason: v.Reason}
			}
			return nil
		})
}

// SubprojectForbiddenError 는 CanReviseSubprojects 가 거절한 403 이다. 아무것도 쓰기 전이다.
type SubprojectForbiddenError struct{ Reason string }

func (e *SubprojectForbiddenError) Error() string {
	return "서브 프로젝트 고치기 거절: " + e.Reason
}

// CanHumanAct 는 주체 p 가 담당자가 assignee 인 카드에 사람 동작 action(board.Act*)을 해도 되는가다. 순수 함수다. owner 는 서버 소유자
// 계정이다. 사람 동작(HumanAct) · 넘기기(Handoff - 카드마다)와 그 멱등 재생(AuthorizeHumanAct · 넘기기 재생의 재인가)이 이 판정 하나만 거친다.
//
//   - 전환 단계 주체(공용 토큰 · 무인증) · 서버 안 호출: 통과(옛 동작 - 보드가 /label · /judgments 로 하던 것과 같다, 누구인지 몰라 가를
//     축이 없다).
//   - 기기 토큰 · 화면 세션: 댓글은 통과(조정자에게 말을 거는 것이라 남의 카드에도 남긴다 - 고른 보기 · 차례는 안 바꾼다,
//     board.HumanNoteAct). 고르기 · 했어 · 옮기기 · 넘기기는 CanAssign 과 같은 축이다 - 관리자 · 소유자 계정 · 그 카드의 지금 담당자만.
//     담당자를 정하는 사람과 그 차례를 끝내는 사람이 같은 규칙이어야 남이 맡은 결정을 다른 회원이 대신 고르지 못한다.
//   - 부트스트랩 · 모르는 갈래 · 모르는 동작: 거절(닫히는 쪽).
func CanHumanAct(p auth.Principal, owner, assignee, action string) SessionAuthz {
	switch action {
	case board.ActChoose, board.ActDone, board.ActMove, board.ActNote, board.ActHandoff, board.ActCorrect, board.ActCandidate:
	default:
		return SessionAuthz{Reason: fmt.Sprintf("모르는 사람 동작 %q 다", clip(action, 32))}
	}
	switch p.Kind {
	case auth.KindShared, auth.KindAnonymous:
		return SessionAuthz{OK: true, Reason: "전환 단계 주체는 누구인지 몰라 가르지 않는다(옛 동작)"}
	case "":
		return SessionAuthz{OK: true, Reason: "게이트를 안 지난 서버 안 호출이다"}
	case auth.KindDevice, auth.KindWeb:
		if action == board.ActNote {
			return SessionAuthz{OK: true, Reason: "댓글은 누구나 남긴다 - 고른 보기 · 차례를 안 바꾼다"}
		}
		return CanAssign(p, owner, assignee)
	}
	return SessionAuthz{Reason: fmt.Sprintf("%s 주체는 사람 동작을 할 수 없다", clip(string(p.Kind), 32))}
}

// HumanActForbiddenError 는 CanHumanAct 의 거절이다(403 human_act_forbidden). 아무것도 쓰기 전에 난다.
type HumanActForbiddenError struct{ Action, Reason string }

func (e *HumanActForbiddenError) Error() string {
	return fmt.Sprintf("사람 동작(%s) 거절: %s", clip(e.Action, 32), e.Reason)
}

// authorizeHumanAct 는 쓰기 Tx 안에서 다시 잰 지금 주체 p · 이 Tx 스냅숏의 소유자 owner · 지금 담당자 assignee 로 CanHumanAct 를 잰다.
func authorizeHumanAct(p auth.Principal, owner, assignee, action string) error {
	if v := CanHumanAct(p, owner, assignee, action); !v.OK {
		return &HumanActForbiddenError{Action: action, Reason: v.Reason}
	}
	return nil
}

// AuthorizeHumanAct 는 멱등 재생 전에 저장된 사람 동작의 성공을 **지금** 주체에게 내줘도 되는가다. 아무것도 쓰지 않는다. 항목이
// 없으면 그 없음을 그대로 낸다. 판정은 처음 처리와 같은 함수(authorizeHumanActTx)다 - 채팅 답이면 대화 증명 · 물은 대화 검사까지.
//
// ★ 담당자 재생 판정(authorizeAssignReplay)과 달리 담당자는 원장의 **지금** 값이다. 사람 동작은 담당자를 바꾸지 않으므로 처음 처리가 본 담당자와 지금
// 담당자가 갈리는 것은 그 사이 다른 쓰기(fd assign)가 넘긴 경우뿐이고, 그때는 넘겨받은 사람의 판정이 맞다 - 카드를 넘긴 사람이 옛
// 키로 다시 보내 자기가 더는 못 하는 동작의 성공을 받지 않게. 주체는 쓰기 Tx 안에서 다시 읽는다(RequireActor - 꺼짐 · 철회 · 강등).
//
// ★ 요청 칸은 처음 처리와 **같은 함수**(HumanActInput.normalized)로 다듬는다 - 한쪽만 다듬으면 「 choose 」로 선 요청의 같은 키
// 재시도가 모르는 동작으로 403 이 된다.
func (s *Service) AuthorizeHumanAct(ctx context.Context, in HumanActInput) error {
	in = in.normalized()
	return s.st.Tx(ctx, func(t *store.Tx) error {
		_, err := s.authorizeHumanActTx(ctx, t, in)
		return err
	})
}

// humanActAuthz 는 사람 동작 인가의 결과다: 쓰기 Tx 안에서 다시 읽은 지금 주체 · 항목과, 채팅 답이면 그 대화 판정(chatAuthz).
type humanActAuthz struct {
	actor auth.Principal
	item  model.Item
	chat  chatAuthz
}

// chatAuthz 는 채팅 답의 대화 판정이다: 쓴 대화(writer - 증명이 선 세션 행의 기계와 요청의 cc), 그 대화가 이 차례의 물은 대화인가(asker -
// 대기열로 맡는 길 포함, 참이면 그 답의 알림을 안 만든다), 대기열로 맡을 때의 넘기기 쓰기 재료(queue - 판정만 하고 쓰지 않는다).
type chatAuthz struct {
	writer judge.CardSession
	asker  bool
	queue  *store.HandoffWrite
}

// authorizeHumanActTx 는 사람 동작의 인가 진입점 하나다 - 처음 처리(humanActOnce)와 멱등 재생의 재인가(AuthorizeHumanAct)가 이 함수만
// 부른다. 지금 주체(RequireActor) · 항목(없으면 404) · 계정 권한(CanHumanAct - 403) · 채팅 답이면 대화 판정(authorizeChatAnswer - 403 ·
// 409 asker_only)을 이 Tx(쓰기 잠금) 안에서 잰다. 아무것도 쓰지 않는다.
func (s *Service) authorizeHumanActTx(ctx context.Context, t *store.Tx, in HumanActInput) (humanActAuthz, error) {
	now, err := t.RequireActor(store.Actor{Principal: principalOf(ctx)}, s.now())
	if err != nil {
		return humanActAuthz{}, err
	}
	cur, err := t.GetItem(in.Project, in.ItemID)
	if err != nil {
		return humanActAuthz{}, err
	}
	owner, err := t.OwnerAccount()
	if err != nil {
		return humanActAuthz{}, err
	}
	if err := authorizeHumanAct(now, owner, cur.Assignee, in.Action); err != nil {
		return humanActAuthz{}, err
	}
	out := humanActAuthz{actor: now, item: cur}
	if in.chat() {
		if out.chat, err = s.authorizeChatAnswer(ctx, t, now, in, cur); err != nil {
			return humanActAuthz{}, err
		}
	}
	return out, nil
}

// authorizeChatAnswer 는 채팅 답(via chat)이 그 카드의 답을 적어도 되는가다 - 계정 권한(CanHumanAct) 위에 대화 검사를 더한다. 아무것도 쓰지
// 않는다(대기열 인수는 판정과 쓰기 재료만 낸다).
//
//  1. 대화 증명(judge.AsksProof - notices 의 for_cc 와 같은 판정): 요청의 (session, session_cc) 가 그 기기 토큰의 세션 행이고 그 행의 지금
//     대화여야 한다. 아니면 403(없는 행 · 다른 기계 · 지난 cc 를 가르지 않는다).
//  2. 물은 차례 관문(judge.AskerGate - 쓰기 관문과 같은 함수 · 같은 재료)을 카드의 **마지막** 물은 차례(store 의 LastAskedTurn - 고른 ·
//     닫힌 카드의 같은 대화 정정도 그 차례의 물은 대화에 묶는다)에 잰다. 그 대화가 물은 대화면(PassAsker) 지난다.
//  3. 받을 세션 없음 · 조용함으로 열린 차례(Queued)이고 요청이 take_queue 면 pick 대기열 판정(queueJudge - pick 과 같은 함수)이 그 대화
//     자신을 받을 대화로 세울 때만 지나고, 넘기기 재료를 낸다(쓰기는 판정이 끝난 뒤 같은 Tx 의 HandAsker). 닫힌 카드 · 끝난 차례는 맡지 않는다.
//  4. 그 밖은 409 asker_only(넘겨받은 물은 세션이면 handed_off) - 다른 대화가 물은 카드에 이 대화가 답을 적지 않는다.
func (s *Service) authorizeChatAnswer(ctx context.Context, t *store.Tx, p auth.Principal, in HumanActInput, it model.Item) (chatAuthz, error) {
	row, why, err := proveConversation(ctx, t.Reader(), store.AuthMachineOf(p), in.Session, in.SessionCC)
	if err != nil {
		return chatAuthz{}, err
	}
	if why != "" {
		return chatAuthz{}, &HumanActForbiddenError{Action: in.Action,
			Reason: fmt.Sprintf("채팅 답은 그 기기 토큰의 세션 행 · 그 행의 지금 대화(session · session_cc)로만 적는다(%s)", why)}
	}
	out := chatAuthz{writer: judge.CardSession{ID: row.ID, Machine: row.Machine, CC: in.SessionCC}}
	open, err := t.LastAskedTurn(it.Project, it.ID)
	if err != nil {
		return chatAuthz{}, err
	}
	now := s.now()
	gin, err := t.AskerGateInputOn(judge.GateLabel, open, it.Project, it.ID, in.Session, in.SessionCC, p, now)
	if err != nil {
		return chatAuthz{}, err
	}
	v := judge.AskerGate(gin)
	switch {
	case v.Kind == judge.PassAsker:
		out.asker = true
		return out, nil
	case in.TakeQueue && v.Queued() && !it.State.Closed() && judge.AskedTurnOpen(it.Labels):
		qv, err := s.judgeQueue(ctx, t, it.Project, it.ID, in.Session, now)
		switch {
		case err != nil:
			return chatAuthz{}, err
		case qv.unfit() != "":
			return chatAuthz{}, &AskerUnfitError{Project: it.Project, Item: it.ID, Why: qv.unfit()}
		case qv.keep || !qv.row.Target.Session.SameLedgerConversation(out.writer):
			// 받을 대화가 이 대화가 아니거나(무인 작업자 → 띄운 조정 대화로 접힘) 기록 없이 집는 꼴이면 이 대화가 그 차례의 물은 대화가 되지 않는다.
			break
		default:
			out.asker = true
			out.queue = &store.HandoffWrite{Project: it.Project, Item: it.ID, From: gin.Open(), To: qv.row.Target.Session.CardSession,
				Via: judge.HandedPick, By: p.AccountID, Session: in.Session, At: now}
			return out, nil
		}
	}
	return chatAuthz{}, askerOnly(it.Project, it.ID, gin, v)
}

// CanReadObsShadow 는 이 주체가 관측 그림자 합산(GET /api/v1/observations/shadow)을 읽어도 되는가다. 순수 함수다. **계정에 묶인 관리자**만 -
// 기기 토큰 또는 화면 세션이다. 한 프로젝트의 배치 줄에 여러 계정 기기의 몫이 합쳐져 있어 줄을 계정마다 거를 수 없고, 서버 줄(잠금 대기 ·
// 수신 나이)은 서버 전체의 것이라 관리자의 것이다. 전환 단계의 공용 토큰 · 루프백 무인증은 역할이 admin 이어도 계정이 없어 거절한다
// (JudgeDeviceListScope 처럼 Admin() 만 보면 무계정 전권 주체가 지난다).
func CanReadObsShadow(p auth.Principal) SessionAuthz {
	if p.Admin() && auth.AccountPrincipal(p) {
		return SessionAuthz{OK: true, Reason: "계정에 묶인 관리자다"}
	}
	return SessionAuthz{Reason: fmt.Sprintf("관측 그림자는 계정에 묶인 관리자만 읽는다 - %s 주체(관리자 계정의 기기 토큰으로: fd login)",
		clip(string(p.Kind), 32))}
}
