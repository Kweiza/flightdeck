package judge

import (
	"strings"

	"github.com/kweiza/flightdeck/internal/model"

	"github.com/kweiza/flightdeck/internal/shellq"
)

// 회수(사람이 사유를 달아 남의 선점 · 줄 행을 푼다)의 칠 명령과 사유 자리표시의 한 자리다. 회수 안내를 내는 자리(앞 대화 카드 줄 · 창 밖
// 선점 줄 · 403 session_not_yours · 409 session_holds_claims · rekey_holds_work · 남의 선점 leave 거절)는 명령을 손으로 짓지 않고 여기서
// 받는다 - 손으로 지은 자리마다 --project 가 빠지거나 끼울 값 판정이 갈렸다.

// ReasonPlaceholder 는 안내의 칠 명령이 사유 자리에 싣는 자리표시다. 그대로 붙여 넣으면 서버(service.normalizeRecoverReason)와 CLI
// (parseClaimReleaseArgs)가 사유로 받지 않는다(PlaceholderReason) - 틀 명령은 붙여 넣어도 원장 변화가 0 이다. 영어 출력에서도 그대로
// 읽히게 한글을 쓰지 않는다.
const ReasonPlaceholder = `"…"`

// PlaceholderReason 은 사유 원문이 자리표시(점 · 말줄임표뿐인 글, 또는 <사유> · <reason> 꼴)인가다 - 안내의 틀 명령을 사유만 안 고치고 친
// 것이다. 그 사유로 회수하면 판단 본문이 「…」 하나인 기록이 원장에 영구히 남는다. 앞뒤 공백은 보지 않는다. 순수 함수다.
func PlaceholderReason(raw string) bool {
	s := strings.TrimSpace(raw)
	if s == "" {
		return false // 빈 사유는 자리표시가 아니라 「비었다」 - 그 거절은 부르는 자리의 몫이다
	}
	if strings.Trim(s, ".…") == "" {
		return true
	}
	switch strings.ToLower(s) {
	case "<사유>", "<reason>":
		return true
	}
	return false
}

// ReclaimCommand 는 선점 회수의 칠 명령(틀)이다: `fd claim release --item <항목> --project <프로젝트> --reason "…"`. 대상 프로젝트를 늘
// 싣는다 - `fd claim release` 는 생략하면 cwd · FD_PROJECT 의 프로젝트로 가서, 다른 셸에서 친 명령이 같은 id 의 다른 선점을 푼다.
//
// 끼울 값이 파서가 그 글자 그대로 못 읽는 꼴(PickArg 가 아님 - 빈 값 · `-` 로 시작 · 앞뒤 공백 · 제어 문자)이면 그 자리는 자리표시
// (<항목> · <프로젝트>)다 - 셸이 그 자리를 리다이렉트로 읽어 거기서 멈춘다. 사유는 늘 자리표시(ReasonPlaceholder)라 이 명령은 언제나 틀이다
// (사람이 사유를 적어야 돈다). 프로젝트를 모르는 자리(409 의 보유물 목록 · 여러 프로젝트의 선점을 세는 줄)는 project 를 비워 부른다.
// 순수 함수다.
func ReclaimCommand(project, item string) string {
	itemArg, projectArg := commandArgs(project, item)
	return "fd claim release --item " + itemArg + " --project " + projectArg + " --reason " + ReasonPlaceholder
}

// 칠 명령의 끼울 값 자리표시다. 셸은 리다이렉트로 읽어 거기서 멈추고, 항목 자리표시는 카드 id 규칙(ItemIDError - `<` 를 못 쓴다)에 안 맞아
// 어떤 카드도 가리키지 않는다(`fd pick` 파서도 거절한다 - 틀을 셸 밖에서 나눠 넣어도 원장 변화 0).
const (
	ItemPlaceholder    = "<항목>"
	ProjectPlaceholder = "<프로젝트>"
)

// PlaceholderArg 는 끼울 값 v 가 칠 명령 틀의 자리표시 꼴(`<…>` - 화살괄호로 감싼 한 낱말)인가다. 자리표시는 표시 언어를 따라 옮겨지므로
// (<항목> → <item>) 글자 하나와 맞대지 않고 꼴로 잰다 - 이 꼴은 카드 id 규칙(ItemIDError - `<` · `>` 를 못 쓴다)에 늘 어긋나 어떤 카드도
// 가리키지 않는다. 파서가 틀을 셸 밖에서 나눠 넣은 낱말을 망에 내기 전에 거절하는 데 쓴다. 순수 함수다.
func PlaceholderArg(v string) bool {
	return len(v) > 2 && strings.HasPrefix(v, "<") && strings.HasSuffix(v, ">") && !strings.ContainsAny(v[1:len(v)-1], "<> \t\n")
}

// commandArgs 는 칠 명령에 끼울 항목 · 프로젝트 낱말이다: 파서가 그 글자 그대로 읽는 꼴(PickArg)이면 셸 인용한 값, 아니면 자리표시다.
// 순수 함수다.
func commandArgs(project, item string) (itemArg, projectArg string) {
	itemArg, projectArg = ItemPlaceholder, ProjectPlaceholder
	if PickArg(item) {
		itemArg = shellq.Word(item)
	}
	if PickArg(project) {
		projectArg = shellq.Word(project)
	}
	return itemArg, projectArg
}

// TakeCommand 는 넘겨받기의 칠 명령이다: `fd pick <항목> --project <프로젝트> --take`(대상 프로젝트를 늘 싣는다). 끼울 값이 파서가 그대로
// 못 읽는 꼴이면 그 자리는 자리표시라 명령은 틀이다(ReclaimCommand 와 같은 판정). 순수 함수다.
func TakeCommand(project, item string) string {
	itemArg, projectArg := commandArgs(project, item)
	return "fd pick " + itemArg + " --project " + projectArg + " --take"
}

// ReclaimOnlyWhenGone 은 회수 안내가 회수 명령 앞에 다는 조건이다: 회수는 쥔 카드가 끝났거나 창 밖으로 오래 조용할 때의 사람 동작이고,
// 살아 있는 카드의 선점에 쓰는 길이 아니다. 받는 쪽이 같은 계정의 다른 기기여도 같다 - 서버는 같은 계정의 회수를 받으므로(CanReclaim)
// 조건 없이 회수를 권하면 그 기기가 첫 기기의 살아 있는 선점을 푼다.
const ReclaimOnlyWhenGone = "회수는 그 카드가 끝났거나 창 밖으로 오래 조용할 때만 사람이 한다 - 살아 있는 카드의 선점 · 줄을 회수로 풀지 않는다"

// ReclaimUnconditioned 는 처방 g 의 회수 명령(`fd claim release`)이 조건 없이 서는 까닭이다 - 괜찮으면(또는 회수 명령이 없으면) 빈 글이다.
// 조건은 회수의 조건(ReclaimOnlyWhenGone)이 명령보다 앞에 있는 것이고, first 가 비지 않으면 그 글(먼저 권할 길)도 명령보다 앞에 있어야
// 한다. 처방 글을 재는 시험 · 감사가 이 한 판정을 쓴다(문구가 바뀌면 여기 한 자리만 고친다). 순수 함수다.
func ReclaimUnconditioned(g, first string) string {
	at := strings.Index(g, "fd claim release")
	if at < 0 {
		return ""
	}
	if first != "" {
		if i := strings.Index(g, first); i < 0 || i > at {
			return "회수 명령보다 앞에 「" + first + "」가 없다"
		}
	}
	if !strings.Contains(g[:at], ReclaimOnlyWhenGone) {
		return "회수 명령 앞에 회수의 조건(그 카드가 끝났거나 오래 조용할 때만)이 없다"
	}
	return ""
}

// SessionNotYoursGuidance 는 403 session_not_yours(세션 몫의 쓰기를 그 카드를 연 기기가 아닌 토큰이 불렀다 - service.SessionForbiddenError)
// 의 처방이다. 받는 쪽은 다른 계정의 기기이거나 **같은 계정의 다른 기기**이고, 기기가 아닌 주체(화면 세션 · 부트스트랩)이거나 다른 계정의
// 카드 닫기 · 알림 확인일 수도 있다 - 그래서 첫 문장은 주체 종류에 기대지 않는다(무엇이 막혔는지는 사유가 말한다). 그 카드가 살아 있으면 그
// 카드를 연 기기의 대화가 주인이니 먼저 그 기기에서 이어 하라고 말하고, 회수는 그 카드가 끝났거나 오래 조용할 때의 사람 동작으로만
// 싣는다(ReclaimOnlyWhenGone). 남의 카드 닫기(같은 계정 · 관리자, 사유 필수)는 따로 말한다.
var SessionNotYoursGuidance = "세션 몫의 쓰기는 그 카드를 연 기기만 한다 - 그 카드를 연 기기에서 이어 한다(같은 계정의 다른 기기여도 그 기기에서). " +
	ReclaimOnlyWhenGone + ": 선점은 `" + ReclaimCommand("", "") + "`, 줄 행은 `fd lane release --row <행> --reason " + ReasonPlaceholder + "`. " +
	"끝난 남의 카드를 닫으려면 같은 계정의 기기나 관리자로 `fd close --session <카드 id> --why <사유>`."

// TakeAdvice 는 일반 pick 의 claim_held 409 에 덧붙이는 넘겨받기 한 줄이다: 요청이 창 증표를 실었고 넘겨받기 판정(TakeWriter ·
// TakeVerdict)이 설 때만 부른다(표시 전용 - 판정은 넘겨받기 경로가 잠금 안에서 다시 한다). 칠 명령은 원래 프로젝트를 싣고, 끼울 값이 파서가
// 그대로 못 읽는 꼴이면 빈 글이다(줄을 내지 않는다). 순수 함수다.
func TakeAdvice(project, item string) string {
	cmd, ok := PickCommand(model.ItemRef{Project: project, Item: item}, "--take")
	if !ok {
		return ""
	}
	return "이 창의 앞 대화가 쥔 선점이다 - 이어 맡으려면 `" + cmd + "`."
}
