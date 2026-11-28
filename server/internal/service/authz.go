package service

import (
	"context"
	"errors"
	"fmt"

	"github.com/kweiza/flightdeck/internal/auth"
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
// ★ 사람이 남의 세션 몫을 푸는 일(선점 회수 · 줄 행 회수)은 세션을 부르지 않는다 - 그 갈래(ReclaimClaim · ReleaseLaneRow)로만 간다.

// SessionAuthz 는 세션 하나에 대한 인가 판정이다. 사유를 늘 채운다.
type SessionAuthz struct {
	OK     bool
	Reason string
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

// actOnSession 은 세션을 부르는 쓰기가 맨 앞에서 부르는 유일한 자리다. 세션 id 가 비면(세션 없는 쓰기 - CLI · 서버 안 호출) 판정할
// 세션이 없어 통과한다. 원장에 없는 세션도 통과한다 - 남의 것일 수 없고, 없음의 처방(404)은 뒤의 쓰기가 제 자리에서 낸다.
//
// ★ 세션 행을 읽는 것은 기기 토큰 주체뿐이다 - 다른 갈래의 판정은 세션과 무관해(CanActOnSession), 훅마다 오는 신호에 읽기 한 번을
// 더하지 않는다.
func (s *Service) actOnSession(ctx context.Context, sessionID, what string) error {
	if sessionID == "" {
		return nil
	}
	p := principalOf(ctx)
	sess := model.Session{ID: sessionID}
	if p.Kind == auth.KindDevice {
		got, err := s.st.GetSession(ctx, sessionID)
		switch {
		case errors.Is(err, store.ErrNotFound):
			return nil
		case err != nil:
			return err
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

// OwnerDevicesOnlyError 는 등록 단계(U-REG) 전에 소유자 계정 밖 기기가 세션을 열려 한 것이다(409).
type OwnerDevicesOnlyError struct{ Reason string }

func (e *OwnerDevicesOnlyError) Error() string { return "session open 거절: " + e.Reason }

// JudgeOpenBeforeRegistration 은 등록 단계 전에 이 주체가 세션을 열어도 되는가다. 순수 함수다. owner 는 소유자 계정 id 다
// (store.OwnerAccount - 비면 계정이 하나도 없다).
//
// ★ 왜 막나: 등록 단계 전에는 세션 열기가 클라이언트가 준 project_path 로 처음 보는 프로젝트를 등록하고, 서버가 소유자 홈 마운트 안의
// 그 경로를 git 으로 읽어 파생 사실을 보드에 올린다(OpenSession). 소유자 아닌 계정의 기기가 그 길을 쓰면 남의 마운트를 읽힌다.
// 등록 단계의 서버 쪽(자동 등록을 빼는 일)이 이 막기를 푼다.
//
// 계정이 없는 주체(전환 단계의 공용 토큰 · 무인증 · 서버 안 호출)는 통과한다 - 지금 배포가 그 길로 돈다.
func JudgeOpenBeforeRegistration(p auth.Principal, owner string) SessionAuthz {
	switch {
	case p.AccountID == "":
		return SessionAuthz{OK: true, Reason: "계정이 없는 주체다(전환 단계 · 서버 안 호출) - 옛 동작"}
	case owner != "" && p.AccountID == owner:
		return SessionAuthz{OK: true, Reason: "소유자 계정의 기기다"}
	}
	return SessionAuthz{Reason: "등록 단계 전에는 소유자 기기만 세션을 연다 - 세션 열기가 아직 프로젝트를 자동 등록하고 서버 마운트의 " +
		"저장소를 읽기 때문이다(프로젝트 등록 단계가 이 막기를 푼다)"}
}

// openBeforeRegistration 은 OpenSession 이 맨 앞에서 부르는 등록 단계 전 막기다.
func (s *Service) openBeforeRegistration(ctx context.Context) error {
	p := principalOf(ctx)
	if v := JudgeOpenBeforeRegistration(p, ""); v.OK {
		return nil // 계정 없는 주체는 원장을 읽지 않는다
	}
	owner, err := s.st.OwnerAccount(ctx)
	if err != nil {
		return err
	}
	if v := JudgeOpenBeforeRegistration(p, owner); !v.OK {
		s.log.WarnContext(ctx, "소유자 밖 기기의 세션 열기를 거절했다(등록 단계 전)", "principal", p.Label())
		return &OwnerDevicesOnlyError{Reason: v.Reason}
	}
	return nil
}
