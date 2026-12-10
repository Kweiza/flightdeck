package service

import (
	"context"
	"fmt"
	"slices"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/store"
)

// 받는 세션 사다리 읽기(GET /api/v1/inbox?project&item, board/README 「세션에 알림」). 보드가 소유자 동작을 카드 하나에 대해 알릴 때
// 어느 조정 세션부터 울릴지를 서버가 한 스냅숏에서 고른다(judge.DoorbellLadder). 쓰지 않는다 - 이벤트 · 세션 접촉 0.
//
// ★ 받을 주체는 셋이고 따로 잰다: 프로젝트를 열람할 주체 · 그 알림을 받을 계정 · 소켓을 돌려받을 기계. 알림 원장(U-NOTIFY)이 오기
// 전까지 accounts 단계의 카드별 조회는 **원장 소유자 계정의 기기**만 한다(CanReadDoorbellRoute) - 회원이 보드에서 모든 프로젝트를 보는
// 것과 모든 회원이 남의 알림 수신자가 되는 것은 다르다. 전환 단계는 item 없는 읽기와 같은 규칙이다(기기 토큰은 토큰의 기계 - 공용
// 토큰보다 좁아지지 않는다). 기계는 machineOf(기기 토큰이면 토큰의 기기)이고 후보는 그 기계의 받는 곳만이다.
// ★ 거절은 카드를 읽기 **전**이다: 카드가 있든 없든 같은 403 이라 카드 존재 · 갈래를 알려 주지 않는다. 거절 · 숨긴 404 를 받은 쪽은
// item 을 빼고 전체로 다시 묻지 않는다(보드 계약).
// ★ 한 스냅숏(ReadTx, PG 는 REPEATABLE READ READ ONLY): 소유자 → 카드 → 카드 세션 열쇠 → 후보 → 옛 등록 → 갈래 재료(P · 루트). 갈래
// 재료가 맨 뒤인 까닭: 그것만 실패를 사다리 안에 가둔다(①+⑤, degraded). PG 는 트랜잭션 안 질의가 실패하면 뒤 질의가 모두 실패하는데,
// 실패한 선택 읽기 뒤에 질의를 더 하지 않으므로 저장점이 필요 없다. 필수 읽기 · 인가 · 요청 기한 만료는 ⑤ 로 접지 않고 오류다 - 기한은
// 마지막 질의 뒤 반환 직전에도 본다(마지막 읽기가 기한 직전에 끝나면 그 뒤에 기한을 볼 질의가 없다).

// DoorbellDegradedBranches 는 갈래 재료(서브 프로젝트 정의 · 명부)를 못 읽어 ②③④ 를 판정하지 않았다는 표지다(Route.Degraded).
const DoorbellDegradedBranches = "branches_unread"

// DoorbellAttachUnread 는 갈래 재료를 못 읽어 카드의 갈래를 모른다는 Route.Attach 값이다.
const DoorbellAttachUnread = "unread"

// CodeRouteForbidden 은 카드별 받는 세션 조회 거절(403)의 코드다.
const CodeRouteForbidden = "route_forbidden"

// CodeTooManyCandidates 는 받는 세션 후보가 상한(store.DoorbellCandidateMax)을 넘은 읽기 실패(500)의 코드다.
const CodeTooManyCandidates = "too_many_candidates"

// DoorbellQuery 는 사다리 물음이다. Machine 은 요청이 적은 기계(machineOf 가 기기 토큰이면 버린다), Legacy 는 옛 등록 물음이다.
type DoorbellQuery struct {
	Project string
	Item    string
	Machine string
	Legacy  []store.LegacyAsk
}

// DoorbellRoute 는 카드 하나의 받는 세션 사다리다.
//   - Attach: 카드 갈래의 까닭(judge.Attach* · 고정이면 pinned), 갈래 재료를 못 읽었으면 unread.
//   - Rungs: 후보가 선 칸만 번호 순. 빈 배열은 「후보 없음」을 확정한 것이다.
//   - Degraded: 비지 않으면 ②③④ 를 판정하지 않았다(Rungs 는 ① · ⑤ 만).
//   - DeleteGeneration: 늘 참인 능력 표지다 - 이 서버의 DELETE 받는 곳은 seen_at 을 서버가 낸 꼴 그대로 정확히 맞대고(DropInbox), 같은
//     세션의 다시 적기는 세대를 늘 키운다(store.PutInbox). 보드는 이 표지와 줄의 seen_at 이 둘 다 있을 때만 죽은 주소를 지운다 - 옛 서버는
//     모르는 seen_at 을 조용히 버리고 소켓만으로 지운다.
type DoorbellRoute struct {
	Project          string       `json:"project"`
	Item             string       `json:"item"`
	Attach           string       `json:"attach"`
	Rungs            []judge.Rung `json:"rungs"`
	Degraded         string       `json:"degraded,omitempty"`
	DeleteGeneration bool         `json:"delete_generation"`
}

// InboxRoute 는 item 을 실은 수신함 읽기의 응답이다. Inbox 는 첫 칸의 세션(없으면 빈 배열), Legacy 는 item 없는 읽기와 같은 옛 등록
// 답(같은 스냅숏)이다. item 없는 읽기는 이 꼴이 아니라 InboxListing 그대로다(옛 보드의 응답 바이트가 안 바뀐다).
type InboxRoute struct {
	Inbox  []model.SessionInbox `json:"inbox"`
	Legacy []string             `json:"legacy"`
	Route  DoorbellRoute        `json:"route"`
}

// CanReadDoorbellRoute 는 주체 p 가 카드별 받는 세션을 읽어도 되는가다. 순수 함수다. owner 는 원장 소유자 계정이다(소유자를 견주는
// 갈래 - doorbellNeedsOwner - 일 때만 부른 쪽이 읽는다. 비면 소유자를 확정한 기록이 없다). 단계는 p.Mode(게이트가 채움)다.
//
//   - 기기 토큰 · accounts 단계(또는 단계 모름): 소유자 계정의 기기일 때만(알림을 받을 계정이 소유자 하나다 - U-NOTIFY 전).
//   - 기기 토큰 · 전환 단계: item 없는 읽기와 같은 규칙(기계는 토큰의 것) - 전환 서버의 회원 기기가 공용 토큰보다 좁아지지 않는다.
//   - 전환 단계 주체(공용 토큰 · 허용된 무인증): 지금 규칙(쿼리 machine) 그대로 통과.
//   - 게이트를 안 지난 서버 안 호출: 통과.
//   - 화면 세션 · 부트스트랩 · 모르는 갈래: 거절 - 기기가 없는 주체는 소켓을 돌려받을 기계가 아니다.
func CanReadDoorbellRoute(p auth.Principal, owner string) SessionAuthz {
	switch p.Kind {
	case auth.KindShared, auth.KindAnonymous:
		return SessionAuthz{OK: true, Reason: "전환 단계 주체다(공용 토큰 · 무인증) - 기계는 쿼리에서(지금 규칙)"}
	case "":
		return SessionAuthz{OK: true, Reason: "게이트를 안 지난 서버 안 호출이다"}
	case auth.KindDevice:
		if !doorbellNeedsOwner(p) {
			return SessionAuthz{OK: true, Reason: "전환 단계의 기기다 - item 없는 읽기와 같은 규칙(기계는 토큰의 것)"}
		}
		if owner != "" && p.AccountID == owner {
			return SessionAuthz{OK: true, Reason: "원장 소유자 계정의 기기다"}
		}
		return SessionAuthz{Reason: "accounts 단계의 카드별 받는 세션은 원장 소유자 계정의 기기만 읽는다(알림 받을 계정이 정해지기 전)"}
	}
	return SessionAuthz{Reason: fmt.Sprintf("%s 주체는 받는 세션을 읽을 수 없다 - 소켓을 돌려받을 기계가 없다", clip(string(p.Kind), 32))}
}

// doorbellNeedsOwner 는 이 주체의 카드별 조회 판정이 원장 소유자를 견주는가다: accounts 단계(또는 단계 모름)의 기기 토큰만.
func doorbellNeedsOwner(p auth.Principal) bool {
	return p.Kind == auth.KindDevice && p.Mode != auth.ModeTransition
}

// RouteForbiddenError 는 CanReadDoorbellRoute 의 거절이다(403 route_forbidden). 카드를 읽기 전에 나고 카드 좌표를 싣지 않는다.
type RouteForbiddenError struct{ Reason string }

func (e *RouteForbiddenError) Error() string { return "받는 세션 조회 거절: " + e.Reason }

// Doorbell 은 카드 하나의 받는 세션 사다리를 읽는다. 쓰지 않는다.
func (s *Service) Doorbell(ctx context.Context, q DoorbellQuery) (InboxRoute, error) {
	p := principalOf(ctx)
	machine, _ := machineOf(p, q.Machine)
	if q.Project == "" || q.Item == "" {
		return InboxRoute{}, inboxRefused("project 와 item 이 둘 다 필요하다")
	}
	if len(q.Legacy) > legacyAskMax {
		q.Legacy = nil // 거절하면 원장 쪽 초인종까지 막힌다(Inbox 와 같은 규칙)
	}
	var out InboxRoute
	err := s.st.ReadTx(ctx, func(r store.Reader) error {
		owner := ""
		if doorbellNeedsOwner(p) { // 소유자를 견주는 갈래만 원장을 읽는다
			var err error
			if owner, err = store.OwnerAccountIn(ctx, r); err != nil {
				return err
			}
		}
		if v := CanReadDoorbellRoute(p, owner); !v.OK {
			s.log.WarnContext(ctx, "카드별 받는 세션 조회를 거절했다", "principal", p.Label())
			return &RouteForbiddenError{Reason: v.Reason}
		}
		if machine == "" {
			return inboxRefused("machine 이 필요하다: 공용 토큰 · 무인증이면 machine 쿼리에 이 기계의 fd machine-id 를 적어라")
		}
		card, err := store.DoorbellCardIn(ctx, r, q.Project, q.Item)
		if err != nil {
			return err
		}
		s.doorbellStep("card")
		keys, err := store.CardSessionKeysIn(ctx, r, cardSessionIDs(card))
		if err != nil {
			return err
		}
		// 후보는 이 기계의 것뿐이라 이 기계 열쇠의 cc 만 좁힘에 쓴다. 범위가 비면(「물은 세션 없음」 · 다른 기계의 물은 대화) 후보도 없다.
		sc := ladderScopeOf(q.Project, card, keys)
		cands, err := store.DoorbellCandidatesIn(ctx, r, machine, sc.Project, sc.ccs(machine))
		if err != nil {
			return err
		}
		s.doorbellStep("candidates")
		legacy, err := store.LiveSessionsIn(ctx, r, q.Project, machine, q.Legacy)
		if err != nil {
			return err
		}
		legacy = askedLegacy(card.Asked, machine, legacy)
		s.doorbellStep("legacy")
		in := ladderInputOf(q.Project, card, keys)
		in.Candidates = ladderCandidates(cands)
		route := DoorbellRoute{Project: q.Project, Item: q.Item, Attach: DoorbellAttachUnread, DeleteGeneration: true}
		known, err := s.doorbellBranches(ctx, r, card, &in)
		if err != nil {
			return err
		}
		if known {
			route.Attach = in.Attach.Why
		} else {
			route.Degraded = DoorbellDegradedBranches
		}
		route.Rungs = judge.DoorbellLadder(in)
		out = InboxRoute{Inbox: []model.SessionInbox{}, Legacy: legacy, Route: route}
		if len(route.Rungs) > 0 {
			out.Inbox = route.Rungs[0].Sessions
		}
		// 마지막 질의 뒤에 기한이 끝났을 수 있다(그 뒤에는 기한을 볼 질의가 없다) - 만료된 요청의 사다리를 성공으로 내지 않는다.
		return ctx.Err()
	})
	if err != nil {
		return InboxRoute{}, err
	}
	return out, nil
}

// askedLegacy 는 옛 등록 답(legacy - 이 기계에서 그 프로젝트의 산 옛 등록 cc)을 물은 세션 제한으로 좁힌다. 순수 함수다. 제한이면 물은
// 대화(기계 · cc 가 같은 것) 하나만 남기고, 「없음」이거나 물은 대화가 다른 기계면 비운다 - 옛 보드는 옛 등록 답을 사다리 밖 ⑤ 에 덧붙여
// (사다리가 비면 ⑤ 를 새로 세워) 울리므로, 서버가 사다리만 좁히면 물은 세션 밖의 옛 등록 세션이 울린다. 제한이 없으면 그대로다.
func askedLegacy(asked judge.AskedLimit, machine string, legacy []string) []string {
	if !asked.Only {
		return legacy
	}
	out := []string{}
	if a := asked.Asker; a != nil && a.Machine == machine && slices.Contains(legacy, a.CC) {
		out = append(out, a.CC)
	}
	return out
}

// doorbellStep 은 시험 끼움 자리를 부른다(nil 이면 아무것도 안 한다).
func (s *Service) doorbellStep(step string) {
	if s.doorbellGap != nil {
		s.doorbellGap(step)
	}
}
