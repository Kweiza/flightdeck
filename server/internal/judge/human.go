package judge

import (
	"fmt"
	"strings"
)

// 사람 차례 꼬리표의 이름표 - 정본은 이 파일 하나다(순수).
//
// ★ 사람 셋(StatusHuman · StatusHumanDone · StatusHumanAsk)은 이름이 바뀌었다: 옛 이름 status:owner* 는 서버 소유자 한 사람만
// 뜻했고, 담당자 칸(item.assignee)이 생긴 뒤로는 「그 카드의 담당자」가 할 차례다. 쓰기는 새 이름만 남기고, 옛 이름은 읽기만
// 받는다 - 옛 훅 · 옛 보드 · 떠 있는 옛 MCP 가 옛 이름을 쓰면 그 쓰기에서 새 이름으로 바꿔 적는다(PlanHumanLabels). 읽는
// 자리에서 원장을 고쳐 쓰지 않는다 - 바꾸는 것은 그 꼬리표 이름을 부른 쓰기뿐이고, 남은 열린 옛 카드는 전용 이관
// (`fd admin board-convention`)이 옮긴다.
//
// ★ 꼬리표는 여전히 배제 판정에 안 쓴다(설계 §5). 서버가 이 이름을 읽는 것은 쓰기 규칙 둘뿐이다: 사람 차례(StatusHuman)에는
// 담당자가 늘 있다(V3, NeedsAssignee), status:running 을 단 세션이 그 카드를 띄운 세션이다(dispatched_by).
const (
	StatusHuman     = "status:human"      // 담당자가 할 차례
	StatusHumanDone = "status:human-done" // 사람이 했다 - 세션 차례
	StatusHumanAsk  = "status:human-ask"  // 사람이 보드에서 맡긴 새 일 - 세션 차례
	StatusRunning   = "status:running"    // 진행 중
)

// HumanStatuses 는 사람 셋이다(새 이름). 한 카드에는 이 가운데 하나만 남는다(PlanHumanLabels 의 배타).
var HumanStatuses = []string{StatusHuman, StatusHumanDone, StatusHumanAsk}

// LegacyHumanStatus 는 옛 이름 → 새 이름이다. 읽기만 받는다(원장에 남은 옛 꼬리표 - 서버 보드 · MCP 가 이 표 하나로 읽는다).
var LegacyHumanStatus = map[string]string{
	"status:owner":      StatusHuman,
	"status:owner-done": StatusHumanDone,
	"status:owner-ask":  StatusHumanAsk,
}

// CanonStatus 는 옛 이름이면 새 이름, 아니면 그대로다(앞뒤 공백을 걷은 값). 순수 함수다.
func CanonStatus(l string) string {
	k := LabelKey(l)
	if n, ok := LegacyHumanStatus[k]; ok {
		return n
	}
	return k
}

// WireName 은 클라이언트(훅 · 보드)가 서버에 **더하기로 보내는** 철자다. 순수 함수다. 사람 상태의 새 이름이면 옛 이름, 아니면 그대로다.
//
// ★ 섞인 판의 몫이다. 새 서버는 받은 옛 이름을 저장할 때 새 이름으로 바꿔 적어(PlanHumanLabels) 결과가 같고, 옛 서버(이름을 안
// 바꾼다)에는 다른 기기의 옛 보드가 읽는 철자로 남는다. 새 철자를 클라이언트가 직접 쓰는 것은 옛 이름 읽기를 걷는 판에서 바꾼다.
func WireName(n string) string {
	if old := legacyOf(n); old != "" {
		return old
	}
	return n
}

// legacyOf 는 새 이름 n 의 옛 이름이다(없으면 빈 글).
func legacyOf(n string) string {
	for old, nw := range LegacyHumanStatus {
		if nw == n {
			return old
		}
	}
	return ""
}

func isHuman(n string) bool {
	for _, h := range HumanStatuses {
		if h == n {
			return true
		}
	}
	return false
}

// HumanConflictError 는 서로 다른 사람 상태를 한 쓰기에서 함께 더하려 한 것이다. 한 카드에는 사람 상태가 하나라 어느 것을
// 남길지 정할 수 없다 - 거절한다(원장 변화 0).
type HumanConflictError struct{ States []string }

func (e *HumanConflictError) Error() string {
	return fmt.Sprintf("사람 상태는 한 카드에 하나다 - 한 쓰기에서 %v 를 함께 더할 수 없다", e.States)
}

// PlanHumanLabels 는 받은 더하기 · 빼기를 ApplyLabels 에 넣을 꼴로 옮긴다. 순수 함수다.
//
//  1. 같은 꼴이 더하기와 빼기에 함께 오면 더하기를 버린다 - ApplyLabels 의 「빼기가 더하기를 이긴다」를 이름을 바꾸기 **전의**
//     글자로 먼저 잰다(옛 이름 둘을 함께 보낸 옛 클라이언트의 요청이 바꾼 뒤 서로 다른 글자가 되어 더하기가 살아나지 않게).
//  2. 더하기의 옛 이름은 새 이름으로 바꾼다. 서로 다른 사람 상태가 둘 이상 남으면 HumanConflictError 다.
//  3. 빼기의 사람 상태는 두 철자를 다 뺀다(이관된 카드에 옛 보드가 `--rm status:owner` 를 보내도 status:human 이 빠지게). 단
//     그 상태를 이 쓰기가 더하면 그 상태의 철자는 늘리지 않는다 - `--rm status:owner --add status:human` 은 옛 철자를 새 철자
//     하나로 바꾸는 요청이고, 새 철자까지 빼면 빼기가 더하기를 이겨 사람 차례가 사라진다. 받은 빼기 글자 자체는 그대로 둔다.
//
// 이름을 바꾸지 않은 꼬리표는 받은 글자 그대로 넘긴다(공백 · NUL 표기를 원장 꼴로 맞대는 것은 ApplyLabels 의 일이다).
//  4. 사람 상태를 더하면 그 상태의 옛 철자와 나머지 사람 둘의 두 철자를 뺀다(배타). 옛 보드의 「선택」은 status:owner 가 있을 때만
//     그것을 빼고 owner-done 을 더한다 - 이관된 카드에서는 빼기가 비어 배타가 없으면 human 과 human-done 이 함께 남는다.
func PlanHumanLabels(add, rm []string) (add2, rm2 []string, err error) {
	rmKeys := make(map[string]bool, len(rm))
	for _, l := range rm {
		if k := LabelKey(l); k != "" {
			rmKeys[k] = true
		}
	}
	addSet := make(map[string]bool, len(add))
	var adding []string // 더하는 사람 상태(새 이름, 처음 나온 순서)
	add2 = make([]string, 0, len(add))
	for _, l := range add {
		k := LabelKey(l)
		if k == "" || rmKeys[k] {
			continue
		}
		c := CanonStatus(k)
		if addSet[c] {
			continue
		}
		addSet[c] = true
		if isHuman(c) {
			adding = append(adding, c)
		}
		if c == k {
			c = l // 이름을 안 바꾼 꼬리표는 받은 글자 그대로 넘긴다 - 원장 꼴 맞대기(NUL 표기 등)는 ApplyLabels 의 몫이다
		}
		add2 = append(add2, c)
	}
	if len(adding) > 1 {
		return nil, nil, &HumanConflictError{States: adding}
	}

	rm2 = make([]string, 0, len(rm)+4)
	seen := make(map[string]bool, len(rm)+4)
	push := func(l string) {
		if l != "" && !seen[l] {
			seen[l] = true
			rm2 = append(rm2, l)
		}
	}
	for _, l := range rm {
		k := LabelKey(l)
		if k == "" {
			continue
		}
		push(l) // 받은 글자 그대로 - 원장에 그대로 있는 값부터 지우는 것은 ApplyLabels 의 몫이다
		if c := CanonStatus(k); isHuman(c) && !addSet[c] {
			push(c)
			push(legacyOf(c))
		}
	}
	for _, c := range adding {
		push(legacyOf(c))
		for _, h := range HumanStatuses {
			if h != c {
				push(h)
				push(legacyOf(h))
			}
		}
	}
	return add2, rm2, nil
}

// HasLabel 은 labels 에 꼴이 want 인 꼬리표가 있는가다. 순수 함수다.
func HasLabel(labels []string, want string) bool {
	for _, l := range labels {
		if LabelKey(l) == want {
			return true
		}
	}
	return false
}

// InHumanTurn 은 꼬리표가 사람 차례(status:human, 옛 철자 status:owner 도)인가다. 순수 함수다. 두 철자를 CanonStatus 한 자리에서 접는다.
func InHumanTurn(labels []string) bool {
	for _, l := range labels {
		if CanonStatus(l) == StatusHuman {
			return true
		}
	}
	return false
}

// InRunning 은 꼬리표가 진행 중(status:running)인가다. 순수 함수다. 보드의 열(board.Column - 꼬리표나 선점)과 물은 차례(AskedTurnOpen)가
// 꼬리표 쪽 진행 중을 이 하나로 읽는다.
func InRunning(labels []string) bool {
	for _, l := range labels {
		if CanonStatus(l) == StatusRunning {
			return true
		}
	}
	return false
}

// AskedTurnOpen 은 닫히지 않은 카드의 꼬리표가 물은 차례 안인가다: 진행 중(InRunning)이 아니고, 사람이 할 차례(status:human)이거나 사람이
// 답해 조정자에게 돌아간 것(status:human-done)이다(옛 철자도). 사람이 보드에서 맡긴 새 일(status:human-ask) · 진행 중 카드(사람 상태가 남아
// 있어도 - 보드는 진행 중 열에 둔다)와 그 밖은 차례 밖이다 - 그 카드의 알림은 물은 세션이 아니라 예전 사다리로 간다. 순수 함수다.
// ★ 닫힘은 부른 쪽이 본다. 선점은 보지 않는다 - 선점은 보드에서 열을 진행 중으로 보일 뿐 사람 차례를 막지 않는다(쥔 채 묻고 답할 수 있다,
// board/README 「사람 동작」). 그래서 선점한 채 물은 카드도 물은 세션에만 간다.
func AskedTurnOpen(labels []string) bool {
	if InRunning(labels) {
		return false
	}
	for _, l := range labels {
		if c := CanonStatus(l); c == StatusHuman || c == StatusHumanDone {
			return true
		}
	}
	return false
}

// EntersHumanTurn 은 꼬리표가 before 에서 after 로 바뀌며 사람 차례에 들어가는가다(before 는 아니고 after 는 그렇다). 순수 함수다.
// 철자만 바꾸는 쓰기(status:owner → status:human)와 이미 사람 차례인 카드의 다른 꼬리표 쓰기는 들어감이 아니다. 차례 세대(store 의
// EventItemHumanTurn)가 이것으로 선다.
func EntersHumanTurn(before, after []string) bool {
	return !InHumanTurn(before) && InHumanTurn(after)
}

// DecisionTurnLabels 는 새 카드의 꼬리표에 결정 칸 몫의 사람 차례를 들인 것이다. 순수 함수다. 결정 칸이 있고(hasDecision) 꼬리표에 사람
// 상태(사람 셋, 옛 철자 포함)가 하나도 없으면 status:human 을 더한 사본, 그 밖은 받은 것 그대로다.
//
// ★ 결정 칸 = 「사람에게 고르게 하는 카드」의 정본이라 사람 차례는 그 칸에서 파생된다 - 모델이 꼬리표를 손으로 달지 않아도 보드 사람 차례에
// 든다. 이미 사람 상태가 있으면(status:human · human-done · human-ask, 옛 status:owner*) 덮지 않는다: 같은 차례를 두 번 들이지 않고(진입
// 기록 하나), 세션 차례로 돌려 둔 카드를 사람 차례로 되돌리지 않는다. status:running 은 보지 않는다 - 꼬리표만 더하고 보드의 열은
// board.Column 의 순서대로 진행 중이다. 부르는 자리는 새 항목의 꼬리표 계획(service 의 labelItem) **앞**이다 - 그래야 담당자 기본값 ·
// 띄운 세션이 같은 계획에서 정해진다.
func DecisionTurnLabels(labels []string, hasDecision bool) []string {
	if !hasDecision {
		return labels
	}
	for _, l := range labels {
		if isHuman(CanonStatus(l)) {
			return labels
		}
	}
	return append(append(make([]string, 0, len(labels)+1), labels...), StatusHuman)
}

// NeedsAssignee 는 이 꼬리표 · 담당자로 쓰면 V3(사람 차례에는 담당자가 있다)를 깨는가다. 순수 함수다. 새 이름 status:human 만
// 잰다 - 옛 이름 status:owner 는 쓰기에서 새 이름으로 바뀌므로 원장의 옛 철자는 이관 전의 행이다(스키마 트리거도 새 이름만 잰다).
func NeedsAssignee(labels []string, assignee string) bool {
	return assignee == "" && HasLabel(labels, StatusHuman)
}

// 더하는 status: 꼬리표의 판정 코드.
const (
	LabelStatusUnknown = "label_status"      // 정본 철자 일곱(새 넷 · 옛 셋) 밖의 status: 꼬리표
	LabelStatusCase    = "label_status_case" // 대소문자만 다른 정본 철자
)

// LabelProblem 은 더하려는 꼬리표 하나의 어긋남이다. Fix 는 고친 꼴(정본 철자 - 모르는 이름이면 빈 글)이다.
type LabelProblem struct {
	Code  string
	Label string
	Fix   string
}

// statusSpellings 는 더해도 되는 status: 꼬리표 철자다: 사람 셋 · status:running(새 이름) · 옛 이름 셋(훅 · 보드가 섞인 판 몫으로 일부러
// 옛 철자를 보낸다 - WireName). 세 표에서 짓는다.
func statusSpellings() []string {
	out := append(append([]string{}, HumanStatuses...), StatusRunning)
	for old := range LegacyHumanStatus {
		out = append(out, old)
	}
	return out
}

// CheckStatusLabels 는 **더하는** 꼬리표 가운데 예약 접두 status: 를 단 것(대소문자 무관하게 감지)이 정본 철자와 정확히 같은지 잰다. 순수
// 함수다. 빼기는 판정하지 않는다(어긋난 옛 꼬리표를 걷는 길을 막지 않는다). 정규화하지 않고 거절한다 - 저장값이 사람 차례 판정값과 언제나
// 같다(LabelKey 는 대소문자를 안 접는다).
func CheckStatusLabels(add []string) []LabelProblem {
	var out []LabelProblem
	spell := statusSpellings()
	for _, l := range add {
		t := strings.TrimSpace(l)
		if !strings.HasPrefix(strings.ToLower(t), "status:") {
			continue
		}
		k := LabelKey(l)
		exact := false
		fix := ""
		for _, s := range spell {
			exact = exact || k == s
			if strings.EqualFold(t, s) {
				fix = s
			}
		}
		switch {
		case exact:
		case fix != "":
			out = append(out, LabelProblem{Code: LabelStatusCase, Label: l, Fix: fix})
		default:
			out = append(out, LabelProblem{Code: LabelStatusUnknown, Label: l})
		}
	}
	return out
}
