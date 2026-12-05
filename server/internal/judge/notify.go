package judge

import (
	"slices"

	"github.com/kweiza/flightdeck/internal/model"
)

// 알림 원장의 순수 규칙(받는 계정). 재료는 store 가 쓰기 트랜잭션 안에서 그 동작의 쓰기 뒤에 다시 읽어 넘긴다(store 의 Tx.Notify) -
// 받는 계정은 쓸 때 정하고 끝까지 안 바뀐다. 어느 세션을 깨울지는 여기서 정하지 않는다(울릴 때마다 사다리가 고른다).

// 알림 종류(notification.kind). 사람 동작 넷(HumanAct) · 새 카드 둘 · 담당자 바꾸기 · 마지막 자식의 닫을 차례다.
const (
	NotifyComment        = "comment"
	NotifyChoose         = "choose"
	NotifyDone           = "done"
	NotifyMove           = "move"
	NotifyAdd            = "add"
	NotifyAsk            = "ask"
	NotifyAssign         = "assign"
	NotifyChildrenClosed = "children_closed"
)

// NotifyKinds 는 알림 종류 전부다(증분 029 의 CHECK 와 같은 목록 - 시험이 맞댄다).
var NotifyKinds = []string{NotifyComment, NotifyChoose, NotifyDone, NotifyMove, NotifyAdd, NotifyAsk, NotifyAssign, NotifyChildrenClosed}

// KnownNotifyKind 는 k 가 알림 종류인가다.
func KnownNotifyKind(k string) bool { return slices.Contains(NotifyKinds, k) }

// 받는 계정을 고른 줄(notification.rule).
const (
	RuleClaimer         = "claimer"          // 카드를 지금 쥔 세션의 계정
	RuleCreator         = "creator"          // 카드를 만든 계정(만든 세션의 계정)
	RuleCoordinatorsSub = "coordinators_sub" // 카드 갈래(서브 프로젝트)에서 24시간 안에 조정 세션을 띄운 계정 전원
	RuleCoordinators    = "coordinators"     // 프로젝트에서 24시간 안에 조정 세션을 띄운 계정 전원
)

// NotifyRules 는 받는 계정 줄 전부다(증분 029 의 CHECK 와 같은 목록).
var NotifyRules = []string{RuleClaimer, RuleCreator, RuleCoordinatorsSub, RuleCoordinators}

// LaunchedSession 은 띄움 기록(증분 030) 하나의 받는 계정 재료다: 그 세션의 계정, 띄운 자리(nil 은 모른다), 하네스, 사람이 연 세션인가.
type LaunchedSession struct {
	Account  string
	Rel      *string
	Harness  string
	Attended *bool
}

// LaunchedCoordinator 는 띄움 기록 하나가 받는 계정을 세울 조정 세션인가다. 순수 함수다.
//
// ★ 미상값 규칙은 이 한 줄이다: 하네스가 claude 이고 attended 가 **참으로 관측된** 것만 조정 세션이다. 미상(하네스 없음 · attended 없음)은
// 조정 세션이 아니다 - 받는 곳 소켓 분류의 호환 규칙(CoordinatorWhy 의 CoordRegistered - 미상을 통과시킨다)을 여기 쓰면 무인 세션의
// 계정까지 사람 일을 받는다. 띄운 자리를 모르는 것(rel nil)은 여기서 가르지 않는다 - 서브 프로젝트 줄에는 안 세고 프로젝트 줄에만
// 센다(NotifyRecipients).
func LaunchedCoordinator(harness string, attended *bool) bool {
	return harness == model.HarnessClaude && attended != nil && *attended
}

// NotifyInput 은 받는 계정 판정의 재료다.
type NotifyInput struct {
	Kind string
	// Claimer 는 카드를 지금 쥔 세션의 계정이다(세션 행의 계정, 없으면 그 기기의 계정 - 없으면 빈 글).
	Claimer string
	// Creator 는 카드를 만든 계정이다(item.created_by, 비면 만든 세션의 계정 - 없으면 빈 글).
	Creator string
	// Sub 는 ask 카드의 저장된 갈래가 서브 프로젝트면 그 이름이다(아니거나 모르면 빈 글). Scope 는 그 프로젝트의 판정 색인이다.
	Sub   string
	Scope SubprojectScope
	// Launched 는 그 프로젝트에서 24시간 안의 띄움 기록이다(ask 만 읽는다).
	Launched []LaunchedSession
}

// NotifyRecipients 는 알림 하나의 받는 계정과 그것을 고른 줄이다. 순수 함수다. 계정이 없으면 rule 도 빈 글이다(알림 행을 안 쓴다).
//
//   - ask(사람이 보드에서 맡긴 새 일): 카드 갈래가 서브 프로젝트 S 면 S 에서 띄운 조정 세션의 계정 전원 → 없으면 프로젝트 P 에서
//     띄운 조정 세션의 계정 전원(띄운 자리 무관 - 모르는 자리 포함) → 없으면 만든 계정. 워크스페이스 루트는 받는 계정을 더하지 않는다.
//   - 그 밖: 지금 쥔 세션의 계정 → 없으면 만든 계정.
//
// ★ 동작한 계정을 빼지 않는다: 세션 없는 사람 동작(보드 · CLI)은 동작한 사람 자신의 조정 세션을 깨우는 것이 목적이다(한 사람 원장도
// 알림을 받는다). 세션이 낸 알림은 그 세션만 울릴 때 뺀다(notification.actor_session - 울리는 쪽의 몫).
func NotifyRecipients(in NotifyInput) (rule string, accounts []string) {
	if in.Kind == NotifyAsk {
		var sub, all []string
		for _, l := range in.Launched {
			if l.Account == "" || !LaunchedCoordinator(l.Harness, l.Attended) {
				continue
			}
			all = append(all, l.Account)
			if in.Sub == "" {
				continue
			}
			if name, known := LaunchBranch(l.Rel, in.Scope); known && name == in.Sub {
				sub = append(sub, l.Account)
			}
		}
		if len(sub) > 0 {
			return RuleCoordinatorsSub, distinctSorted(sub)
		}
		if len(all) > 0 {
			return RuleCoordinators, distinctSorted(all)
		}
		if in.Creator != "" {
			return RuleCreator, []string{in.Creator}
		}
		return "", nil
	}
	if in.Claimer != "" {
		return RuleClaimer, []string{in.Claimer}
	}
	if in.Creator != "" {
		return RuleCreator, []string{in.Creator}
	}
	return "", nil
}

func distinctSorted(xs []string) []string {
	out := slices.Clone(xs)
	slices.Sort(out)
	return slices.Compact(out)
}
