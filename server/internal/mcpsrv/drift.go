package mcpsrv

import (
	"slices"
	"strings"
	"time"

	"github.com/kweiza/flightdeck/internal/judge"
)

// 같은 워크트리에 cc 가 다른 카드가 여러 장 — **합치지 않는다. 여기는 그 사실과 정리할 명령을 말한다.**
//
// ★ 밑에 깔린 사실은 실측이고 지금도 참이다(2026-08-04, drift_test.go 머리에 방법과 값이 있다):
// claude 는 세션 id 를 스스로 만들고 MCP 서버에 **기동 시 1회 주입**한다. 그 뒤
// /clear·compact·재개로 대화의 cc 가 갈려도 **이미 뜬 프로세스의 environ 은 안 바뀐다.**
// **이 문단을 지우지 마라.** 이것이 없으면 다음 사람이 "도구 호출마다 environ 을 다시 읽어
// 따라가면 되지 않나"로 단순화한다 — 앞선 판단이 그 처방을 실측으로 한 번 죽였다.
// MCP 가 지금 대화를 따라가는 통로는 훅이 적는 대화 비콘이다(WithConversation - 매 호출 읽는다).
//
// ★★ **/clear · 재개 뒤의 대화는 언제나 새 카드다**(설계 「/clear 는 새 카드」). 옛 판은 훅이 창 비콘으로 옛 카드를 새 cc 로 옮겼는데
// (rekey), 그러면 옛 대화가 든 선점 · 레인 · 줄 행이 통째로 새 대화의 것이 됐다. 지금은 옮기지 않고, 서버도 무언가 든 카드의 rekey 를
// 거절한다. 그래서 같은 (machine, worktree) 에 cc 가 다른 카드가 보이면 둘 중 하나다:
//
//  1. **이 창의 앞 대화** — 선점을 든 채 남은 카드(SessionEnd 가 선점 든 카드는 안 닫는다)이거나, 아직 닫히지 않은 카드.
//  2. **같은 워크트리에 열린 다른 창** — 다른 claude 프로세스의 대화다.
//
// 어느 쪽도 합쳐지지 않고 합쳐지면 안 된다. **이 프로세스가 대화를 따라 떠나 온 카드**(Server.prior)는 1 이 확실하다 - 그것은 쌍둥이에서
// 빼 ⚠ 없는 한 줄로 따로 말한다(SplitPrior · RenderPriorCards): /clear 뒤 선점을 든 채 남은 앞 카드는 설계상 정상이고, 닫기는 선점이
// 있으면 거절되므로 `fd close` 를 권하지 않는다. 나머지는 이 계층이 둘을 못 가른다 - 문구가 두 갈래를 그대로 말하고 사람이 가른다(RenderDrift).
// 기준점은 이 프로세스가 관측한 정체가 아니라 **실제로 연 카드**다(DriftedTwins) — 대화를 따라가면 그 둘은 정상적으로 갈린다.

// LiveIdentity 는 살아 있는 세션 하나의 좌표다. 표류 판정에 필요한 것만 담는다.
type LiveIdentity struct {
	SessionID   string
	MachineID   string
	Worktree    string
	CCSessionID string
	Claims      []string  // 그 카드가 쥔 선점 항목 id(보드 응답의 것 - 표시 전용)
	LastSignal  time.Time // 그 카드의 가장 최근 신호(서버 시각, 없으면 제로값) - 앞 대화 카드가 다른 창에서 되살아났는가를 가른다(SplitPrior)
}

// CoordinateTwin 은 나와 **같은 (machine, worktree)** 인데 cc 가 갈린 세션이다.
type CoordinateTwin struct {
	SessionID   string
	CCSessionID string
	Claims      []string
	LastSignal  time.Time
}

// PriorCard 는 이 프로세스가 앞서 열었다가 대화를 따라 떠나 온 카드 하나다: 카드 id 와 떠난 시각(서버 시각 - mcpsrv.leftAt).
type PriorCard struct {
	ID   string
	Left time.Time
}

// DriftedTwins 는 표류한 쌍둥이를 찾는다. 순수 함수다.
//
// mine 이 Identity 가 아니라 LiveIdentity 인 것이 요점이다 — 기준점은 **이 프로세스가
// 관측한 정체**가 아니라 **실제로 연 카드**여야 한다. 그 둘은 이 기능이 도는 동안 정상적으로
// 갈린다(ensureSession 이 매 호출 대화 비콘의 cc 로 카드를 연다).
//
// ★ 축을 (machine, worktree) 로 **고정**하고 cc 만 본다. 워크트리가 다르면 카드가 둘인 것이
// 옳으므로(워크트리로 일하는 것이 이 제품의 정상 흐름이다) 그것까지 표류로 부르면
// 경고가 상시가 되고, 상시 경고는 읽히지 않는다.
//
// ★★ **자기 카드는 session id 로도 뺀다.** cc 축만으로 빼면 자기 자신이 쌍둥이로 잡힌다:
// mine.CCSessionID 는 카드를 연 시점의 값인데, 옛 판의 훅(또는 옛 원장에 남은 rekey)이 같은
// 카드의 cc 를 바꿨으면 같은 id 의 카드가 "다른 cc" 로 보인다. id 는 cc 가 바뀌어도
// 보존되므로(설계 제약 ⑥) 그 축만이 안정적이다.
//
// ★ 어느 한쪽 cc 가 비면 세지 않는다. 빈 값을 "다르다"로 접으면 정체가 반쪽인 세션 하나가
// 살아 있는 세션 전부를 표류로 고발한다.
func DriftedTwins(mine LiveIdentity, live []LiveIdentity) []CoordinateTwin {
	if mine.CCSessionID == "" || mine.MachineID == "" || mine.Worktree == "" {
		return nil
	}
	var out []CoordinateTwin
	for _, l := range live {
		if mine.SessionID != "" && l.SessionID == mine.SessionID {
			continue
		}
		if l.CCSessionID == "" || l.CCSessionID == mine.CCSessionID {
			continue
		}
		if l.MachineID != mine.MachineID || l.Worktree != mine.Worktree {
			continue
		}
		out = append(out, CoordinateTwin{SessionID: l.SessionID, CCSessionID: l.CCSessionID, Claims: l.Claims, LastSignal: l.LastSignal})
	}
	return out
}

// driftTwinLimit 은 배너가 **이름까지 적는** 갈린 카드 수다. 수 자체는 첫 줄이 전부 센다.
//
// ★ 왜 상한이 필요한가. 이 배너는 board 의 **고정분**에 들어간다 — 예산이 자르는 것은
// 세션 카드뿐이므로(RenderBoard), 여기 한 줄이 늘면 카드가 한 장 밀려난다. 그런데 갈린
// 카드 수는 대화가 /clear·compact·재개를 겪을 때마다 자라고 상한이 없었다.
// 실측(2026-08-05): 쌍둥이 10건일 때 이 배너 혼자 533토큰 = 예산 1200 의 44%.
//
// 카드를 밀어내면서까지 id 를 전부 적을 값어치는 없다. 사람이 이 배너로 하는 일은
// "내 카드가 갈렸구나"를 아는 것이고 그것은 첫 줄로 끝난다 — 전부가 필요하면 detail 이 낸다.
const driftTwinLimit = 3

// RenderDrift 는 갈린 카드들을 사람이 읽는 문구로 만든다. 순수 함수다.
//
// 갈린 카드가 없으면 **빈 문자열**이다 — 매 board 마다 빈 절이 붙으면 예산이 토큰인 화면이 상한다.
//
// ★★ **합쳐진다고 말하지 않는다.** 자기 카드를 id 로 뺀 뒤(DriftedTwins) 여기 남는 것은 이 창의 앞 대화의 카드이거나 같은 워크트리의
// 다른 창이다(이 파일 머리). 어느 쪽도 합쳐지지 않는다 — 합쳐진다고 약속하면 그것을 믿고 기다리는 사람이 「왜 아직 두 장이냐」에 답을
// 못 얻는다. 두 갈래를 그대로 말하고, 어느 쪽인지는 사람이 가른다 — 이 함수는 못 가른다.
func RenderDrift(twins []CoordinateTwin, mineID, mineCC string) string {
	if len(twins) == 0 {
		return ""
	}
	// ★ **카드 id 를 먼저 낸다.** 사람이 카드를 지목할 수 있는 축은 id 다 - cc 로 `fd close -cc-session <그 값>` 을 치면 3중키 upsert 라
	// 카드를 하나 만들어서 그것을 닫은 실물 사고가 있었다. DriftedTwins 도 같은 축(id)으로 자기 카드를 뺀다.
	s := "⚠ 이 워크트리에 cc_session_id 가 갈린 세션이 " +
		itoa(len(twins)) + "건 더 있다 — 카드가 여러 장인 이유가 이것이다.\n" +
		"  이 MCP 프로세스의 카드: " + clip(mineID, 64) + " (열 때 쓴 cc=" + clip(mineCC, 64) + ")\n"
	for i, t := range twins {
		if i >= driftTwinLimit {
			s += "  갈린 카드 " + itoa(len(twins)-driftTwinLimit) +
				"건 더 — 수는 위 첫 줄이 전부 센 값이다\n"
			break
		}
		// ★ **id 옆에 그 id 로 할 일을 붙인다.** 안정 축을 인쇄하면서 그 축으로 일할 수단을
		// 안 주는 것이 이 저장소가 명문화한 결함이다(judge/prescribe.go 2026-08-06 개정 주석).
		// 자기 카드(위 첫 줄)에는 안 붙인다 — 이 대화가 쓰는 카드라 닫으면 발밑을 지운다.
		s += "  갈린 카드: " + clip(t.SessionID, 64) + " · cc=" + clip(t.CCSessionID, 64) +
			" — 닫으려면: fd close --session " + clip(t.SessionID, 64) + "\n"
	}
	s += "  /clear · 재개 뒤의 대화는 언제나 새 카드라 이 카드들은 합쳐지지 않는다 — " +
		"이 창의 앞 대화가 남긴 카드이거나 같은 워크트리에 열린 **다른 창**이다.\n" +
		// ★ 명령을 실은 이상 이 경고가 함께 가야 한다. 두 갈래는 사람만 가를 수 있는데, 명령만 보이면 둘 다 닫는 쪽으로 흐른다 - 그러면
		// 살아 있는 다른 창이 보드에서 사라진다. 선점을 든 앞 대화의 카드는 닫기가 거절된다(선점을 먼저 푼다).
		"  닫기 전에 어느 쪽인지 가려라 — 살아 있는 다른 창을 닫으면 그 창이 보드에서 사라지고, 선점을 든 카드는 선점을 먼저 풀어야 닫힌다."
	return s
}

// priorResumeSlack 은 앞 대화 카드의 신호가 떠난 시각보다 이만큼 넘게 늦어야 「다른 창이 그 대화를 되살렸다」로 보는 여유다. 떠나기 앞에
// 걸린 비동기 훅의 늦은 신호를 흡수한다. 두 시각 모두 서버 시각이라(Left 는 leftAt) 기계 사이 시계 차이는 여기 들지 않는다.
const priorResumeSlack = 2 * time.Minute

// SplitPrior 는 쌍둥이를 이 프로세스가 앞서 열었다가 대화를 따라 떠나 온 카드(prior)와 나머지로 가른다. 순수 함수다. 순서는 받은 순서
// 그대로다.
//
// ★ prior 에 있어도 **떠난 뒤 신호가 온 카드**는 나머지(⚠ 쌍둥이)로 돌린다 - 같은 기계 · 같은 워크트리의 다른 창이 `claude --resume <앞
// 대화>` 하면 3중키가 같아 같은 카드가 되살아나고, 그 창이 지금 쓰는 선점을 이 창의 앞 대화 카드로 말하면 회수를 권하게 된다. 쌍둥이 줄은
// 두 갈래(앞 대화 · 다른 창)를 그대로 말하고 사람이 가른다.
func SplitPrior(twins []CoordinateTwin, prior []PriorCard) (mine, others []CoordinateTwin) {
	for _, t := range twins {
		i := slices.IndexFunc(prior, func(p PriorCard) bool { return p.ID == t.SessionID })
		if i >= 0 && !t.LastSignal.After(prior[i].Left.Add(priorResumeSlack)) {
			mine = append(mine, t)
		} else {
			others = append(others, t)
		}
	}
	return mine, others
}

// priorClaimLimit 는 앞 대화 카드 줄이 이름까지 적는 선점 수다(수는 전부 센다). 고정분이라 짧게 둔다(driftTwinLimit 와 같은 까닭).
const priorClaimLimit = 3

// RenderPriorCards 는 이 창의 앞 대화 카드들의 줄이다(없으면 빈 글). project 는 그 보드의 프로젝트다 - 줄이 세는 선점이 그 프로젝트의
// 것이라 회수 명령이 그 프로젝트를 싣는다. 순수 함수다.
//
// ★ ⚠ 를 달지 않는다 - 결함이 아니라 /clear 뒤의 정상 상태다. `fd close` 도 권하지 않는다 - 선점을 든 카드는 닫기가 거절되고, 아무것도
// 안 든 카드는 SessionEnd(clear)가 닫는다(그 뒤의 보드에는 안 보인다). 레인 · 줄 행만 든 카드는 열린 채 남는다(close-idle 거절) - 선점
// 수(Claims)는 이 보드 프로젝트의 것만이라 「선점 없음」을 「아무것도 안 듦」으로 말하지 않는다. 앞 대화의 선점을 푸는 길은 사유를 단
// 회수(judge.PriorConversationClaimAdvice - 이 줄 전용, 같은 카드 거절의 처방과는 다르다)이고, 틀 명령으로만 싣는다 - 붙여 넣어도
// 자리표시(<항목>)에서 멈춘다.
func RenderPriorCards(prior []CoordinateTwin, project string) string {
	if len(prior) == 0 {
		return ""
	}
	var b strings.Builder
	for i, t := range prior {
		if i >= driftTwinLimit {
			b.WriteString("  앞 대화 카드 " + itoa(len(prior)-driftTwinLimit) + "장 더\n")
			break
		}
		b.WriteString("이 창의 앞 대화(/clear · 재개 전) 카드: " + clip(t.SessionID, 64))
		switch n := len(t.Claims); {
		case n == 0:
			b.WriteString(" - 이 프로젝트의 선점은 없다(레인 · 줄 행을 들었으면 그 카드는 그것을 풀 때까지 열려 있다)\n")
		default:
			ids := t.Claims
			if n > priorClaimLimit {
				ids = ids[:priorClaimLimit]
			}
			b.WriteString(" - 선점 " + itoa(n) + "건(" + clip(strings.Join(ids, ", "), 200))
			if n > priorClaimLimit {
				b.WriteString(" 외")
			}
			b.WriteString(")은 그 카드에 남았다\n")
		}
	}
	if slices.ContainsFunc(prior, func(t CoordinateTwin) bool { return len(t.Claims) > 0 }) {
		b.WriteString("  " + judge.PriorConversationClaimAdvice(project, "") + "\n")
	}
	return strings.TrimRight(b.String(), "\n")
}

// itoa 는 작은 수 하나를 적는다. strconv 를 위해 import 를 늘리지 않는다.
func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b []byte
	for n > 0 {
		b = append([]byte{byte('0' + n%10)}, b...)
		n /= 10
	}
	return string(b)
}
