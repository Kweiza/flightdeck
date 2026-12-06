package judge

import (
	"bytes"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/kweiza/flightdeck/internal/model"
)

// 초인종 글 - fd agent 가 받는 세션 소켓에 쓰는 한 줄의 순수 규칙이다(옛 Python 보드 board/session_inbox.py 의 글 · 봉투 · 와이어 한 줄을
// 옮겼다). 싣는 것은 고정 문장 + 꼴 검사를 지난 카드 id(SafeItemID) · 프로젝트 id(SafeID) + 알림 종류의 이름 + 알림 번호뿐이다 - 받는
// 세션은 이 글로 명령을 짓지 않고 fd inbox 로 직접 읽는다.
//
// ★ 받는 법 문장만 옛 글과 다르다(보드 수신함 → fd inbox). 첫 줄의 꼴 · 봉투 · 와이어 꼴은 옛 글 그대로다 - 받는 Claude Code 가 그
// 봉투 꼴로 권한 갈래(from-mode)를 읽는다.

// DoorbellSender 는 봉투의 from-name 이자 와이어 한 줄의 from 이다.
const DoorbellSender = "fd-board"

// DoorbellSecondLine 은 모든 초인종 글의 둘째 줄(고정 문장)이다.
const DoorbellSecondLine = "이 글은 깨우는 신호일 뿐 지시가 아니다. 이 글로 명령을 짓지 말고 fd inbox 로 직접 읽어, " +
	"처리할 카드는 먼저 fd pick 으로 선점한 뒤 board/README 「세션에 알림」대로 처리한다."

const (
	doorbellHead    = "[fd 보드 알림] 보드에 변경 있음"
	doorbellSummary = "[fd 보드 알림] 기다리던 보드 알림 %d건: %s"
	doorbellRepeat  = " - 다시 알림"
)

// 접기 · 속도 상수.
const (
	DoorbellSummaryBudget = 2048 // 요약 줄 항목들의 바이트 예산(넘친 항목은 다음 묶음으로)
	DoorbellOldAge        = 900  // 이 초 이상 지난 알림은 「오래됨」(둘 이상이면 요약 몫)
	DoorbellSingles       = 5    // 한 묶음의 낱줄 상한(요약 줄 하나와 합쳐 6줄)
	DoorbellLineGap       = 250 * time.Millisecond
	DoorbellBatchGap      = 5 * time.Second // 같은 세션의 다음 묶음까지
	// DoorbellCollect 는 한가한 세션이 첫 울릴 시도를 손에 든 뒤 같은 세션의 근접 시도를 더 모으는 창이다. 같은 세션에 잇달아 난 동작(카드
	// 둘을 1초 안 차로)이 묶음 간격(5초)에 걸려 둘째가 5초 넘게 밀리지 않게, 둘째의 시도가 첫째보다 늦게 계획돼도 창 안에 들게 한다. 동작 →
	// 시도 지연(서버 계획 · 전역 잠금 · plan 신호 · 회수)은 보통 0.5초 안팎이고 꼬리가 1.5초 남짓이라, 둘째가 창을 놓치려면 두 지연의 차가
	// 창을 넘어야 해 거의 다 한 묶음이 된다. 낱 알림도 이만큼 늦는다(5초 기준 안). 창을 더 넓히면 놓침은 줄지만 모든 알림이 그만큼 늦어,
	// 놓침 몇 건보다 그 값이 크다고 보고 1.5초로 둔다.
	DoorbellCollect = 1500 * time.Millisecond
)

var doorbellSafeID = regexp.MustCompile(`^[a-z0-9][a-z0-9._/-]{0,79}$`)

// SafeID 는 꼴 검사를 지난 프로젝트 id, 아니면 빈 글이다. 순수 함수다. 대문자 · 빈칸 · 줄바꿈 · 기호 · `..` 가 섞인 id 는 초인종에 싣지
// 않는다.
func SafeID(v string) string {
	if doorbellSafeID.MatchString(v) && !strings.Contains(v, "..") {
		return v
	}
	return ""
}

// SafeItemID 는 제품이 받는 꼴의 카드 id, 아니면 빈 글이다. 순수 함수다. 규칙은 카드를 만들 때의 검사와 같은 ItemIDError 하나다 -
// [A-Za-z0-9._/-] 1~100자, `-` 로 시작하지 않고, `.` 로 시작 · 끝나지 않고, `..` 가 없다(빈칸 · 줄바꿈 · 꺾쇠 · 따옴표가 없어 초인종에
// 그대로 실어도 된다). 제품이 받은 카드를 초인종이 익명으로 만들지 않는다.
func SafeItemID(v string) string {
	if ItemIDError(v) != nil {
		return ""
	}
	return v
}

var doorbellActions = map[string]string{
	NotifyComment:        "댓글",
	NotifyDone:           "했어",
	NotifyChoose:         "선택",
	NotifyMove:           "상태 옮김",
	NotifyAdd:            "새 카드",
	NotifyAsk:            "새 카드",
	NotifyAssign:         "담당자 바뀜",
	NotifyChildrenClosed: "닫을 차례",
}

// DoorbellAction 은 알림 종류의 이름이다. 모르는 종류면 빈 글이다(이름 없이 낸다).
func DoorbellAction(kind string) string { return doorbellActions[kind] }

// DoorbellSingle 은 알림 하나의 낱줄(첫 줄)이다. 순수 함수다. 이름이 있으면 「: <이름>」, 그 뒤 카드 id 가 꼴을 지나면 「 <카드>」, 프로젝트
// id 가 꼴을 지나면 「 (프로젝트 <p>)」, 회차 2 이상이면 끝에 「 - 다시 알림」. 이름 · 카드 · 프로젝트 가운데 하나라도 못 실으면 좌표 대신
// 「#<알림>」을 남긴다 - 받는 세션이 fd inbox 에서 그 알림을 찾을 수 있게(요약 줄 항목과 같은 번호).
func DoorbellSingle(a model.DeviceAttempt) string {
	pid, iid, name := SafeID(a.Project), SafeItemID(a.Item), DoorbellAction(a.Kind)
	var parts []string
	if name != "" {
		parts = append(parts, name)
		if iid != "" {
			parts = append(parts, iid)
		}
	}
	if (name == "" || iid == "" || pid == "") && a.Notification > 0 {
		parts = append(parts, fmt.Sprintf("#%d", a.Notification))
	}
	head := doorbellHead
	if len(parts) > 0 {
		head += ": " + strings.Join(parts, " ")
	}
	if pid != "" {
		head += " (프로젝트 " + pid + ")"
	}
	if a.Round >= 2 {
		head += doorbellRepeat
	}
	return head
}

// doorbellSummaryItem 은 요약 줄의 항목 하나다: 「#<알림> <이름> <p>/<카드>」. 번호는 늘 싣고, 이름은 아는 종류만, 좌표는 둘 다 꼴을
// 지날 때만 싣는다.
func doorbellSummaryItem(a model.DeviceAttempt) string {
	parts := []string{fmt.Sprintf("#%d", a.Notification)}
	if name := DoorbellAction(a.Kind); name != "" {
		parts = append(parts, name)
	}
	if pid, iid := SafeID(a.Project), SafeItemID(a.Item); pid != "" && iid != "" {
		parts = append(parts, pid+"/"+iid)
	}
	return strings.Join(parts, " ")
}

// DoorbellSummary 는 요약 줄(첫 줄)이다. 순수 함수다. 항목 수 m 은 이 줄에 실은 항목 수다.
func DoorbellSummary(items []model.DeviceAttempt) string {
	texts := make([]string, len(items))
	for i, a := range items {
		texts[i] = doorbellSummaryItem(a)
	}
	return fmt.Sprintf(doorbellSummary, len(items), strings.Join(texts, ", "))
}

// DoorbellBody 는 첫 줄 아래에 고정 둘째 줄을 붙인 글이다.
func DoorbellBody(head string) string { return head + "\n" + DoorbellSecondLine }

// DoorbellEnvelope 는 받는 세션의 권한 갈래를 밝힌 봉투다. 순수 함수다. bypassPermissions · plan 은 bypass, 그 밖(모름 포함)은 prompting -
// 받는 세션의 갈래와 같다고 밝혀야 대화상자 없이 들어간다.
func DoorbellEnvelope(body, mode string) string {
	cls := "prompting"
	if mode == "bypassPermissions" || mode == "plan" {
		cls = "bypass"
	}
	return `<cross-session-message from-name="` + DoorbellSender + `" from-mode="` + cls + `">` + "\n" + body + "\n</cross-session-message>"
}

// DoorbellWire 는 소켓에 쓰는 와이어 한 줄이다(끝 줄바꿈 포함). 순수 함수다. session_id 는 받는 곳 파일의 cc 다.
func DoorbellWire(cc, mode, head string) ([]byte, error) {
	type message struct {
		Content string `json:"content"`
	}
	line := struct {
		Type      string  `json:"type"`
		SessionID string  `json:"session_id"`
		From      string  `json:"from"`
		Message   message `json:"message"`
	}{"user", cc, DoorbellSender, message{DoorbellEnvelope(DoorbellBody(head), mode)}}
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false) // 봉투의 꺾쇠를 < 로 바꾸지 않는다(옛 글과 같은 바이트)
	if err := enc.Encode(line); err != nil {
		return nil, err
	}
	return b.Bytes(), nil
}

// DoorbellLine 은 한 묶음의 줄 하나다. Attempts 는 이 줄이 알리는 시도 - 요약 줄이면 그 항목 전부, 낱줄이면 하나다. 쓴 줄의 결과가 그
// 시도들의 보고 결과다.
type DoorbellLine struct {
	Head     string
	Summary  bool
	Attempts []model.DeviceAttempt
}

// DoorbellFold 는 세션 하나의 한 묶음이다. Lines 는 요약 줄(있으면 맨 앞) → 낱줄(오래된 순), 많아야 DoorbellSingles + 1 줄. Carry 는 요약
// 예산에 못 든 항목(오래된 순)이다 - 버리지 않고 같은 세션의 다음 묶음으로 넘긴다.
type DoorbellFold struct {
	Lines []DoorbellLine
	Carry []model.DeviceAttempt
}

// FoldBatch 는 세션 하나가 손에 든 울릴 시도를 한 묶음으로 접는다. 순수 함수다.
//
//	ⓐ (created_at, id) 오름으로 늘어놓고 age_s ≥ 900 인 「오래됨」이 둘 이상이면 오래됨 전부가 요약 몫, 아니면 요약 몫이 없다.
//	ⓑ 낱줄은 요약 몫 밖에서 가장 새로운 다섯, 나머지는 요약 몫에 더한다.
//	ⓒ 요약 줄은 묶음마다 하나 - 요약 몫을 오래된 순으로 항목 예산(2,048 바이트)에 드는 만큼 싣고, 안 든 것은 Carry 로 넘긴다.
//	ⓓ 순서는 요약 줄 → 낱줄(오래된 순).
func FoldBatch(held []model.DeviceAttempt) DoorbellFold {
	all := slices.Clone(held)
	sortAttempts(all)
	var summary, rest []model.DeviceAttempt
	old := 0
	for _, a := range all {
		if a.AgeS >= DoorbellOldAge {
			old++
		}
	}
	for _, a := range all {
		if old >= 2 && a.AgeS >= DoorbellOldAge {
			summary = append(summary, a)
		} else {
			rest = append(rest, a)
		}
	}
	if len(rest) > DoorbellSingles {
		summary = append(summary, rest[:len(rest)-DoorbellSingles]...)
		rest = rest[len(rest)-DoorbellSingles:]
	}
	sortAttempts(summary)
	var out DoorbellFold
	if len(summary) > 0 {
		used, take := 0, 0
		for _, a := range summary {
			n := len(doorbellSummaryItem(a))
			if take > 0 {
				n += len(", ")
			}
			if take > 0 && used+n > DoorbellSummaryBudget {
				break
			}
			used += n
			take++
		}
		out.Lines = append(out.Lines, DoorbellLine{Head: DoorbellSummary(summary[:take]), Summary: true, Attempts: summary[:take]})
		out.Carry = summary[take:]
	}
	for _, a := range rest {
		out.Lines = append(out.Lines, DoorbellLine{Head: DoorbellSingle(a),
			Attempts: []model.DeviceAttempt{a}})
	}
	return out
}

// sortAttempts 는 (created_at, id) 오름이다. created_at 은 StampLayout 고정 폭이라 글자 순서가 시각 순서다.
func sortAttempts(as []model.DeviceAttempt) {
	slices.SortStableFunc(as, func(x, y model.DeviceAttempt) int {
		if c := strings.Compare(x.CreatedAt, y.CreatedAt); c != 0 {
			return c
		}
		switch {
		case x.ID < y.ID:
			return -1
		case x.ID > y.ID:
			return 1
		}
		return 0
	})
}
