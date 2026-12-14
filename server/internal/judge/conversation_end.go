package judge

import (
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// 대화의 끝 관측(DESIGN 「끝은 표시다」) - 그 기기가 본 그 방문의 끝이다. 표시 · 계측 전용이고 넘겨받기 자격(TakeVerdict)의 재료가 아니다:
// 끝이 보여도 선점은 안 풀리고 넘겨받을 자격도 안 생긴다. 판정은 순번만 본다(시각은 표시 · 계측의 나이뿐).

// 끝 관측의 갈래다. 앞 둘은 기기가 보고하는 끝(원장 conversation_end.how), 셋째는 같은 창에 다음 방문이 들어와 앞 방문이 닫힌 것(보고 없음 -
// 방문의 left_seq)이다.
const (
	EndSessionEnd  = "session_end"  // 종료 훅(SessionEnd - 사유 무관)
	EndProcessGone = "process_gone" // 하네스 프로세스 사라짐(fd agent)
	EndWindowLeft  = "window_left"  // 같은 창에 다음 방문이 들어옴
)

// EndReportHow 는 기기가 보고할 수 있는 끝 갈래인가다(창 떠남은 보고하지 않는다 - 원장이 이미 안다).
func EndReportHow(how string) bool { return how == EndSessionEnd || how == EndProcessGone }

// EndReasonMax 는 종료 사유의 바이트 상한이다(원장 conversation_end.reason 의 CHECK 와 같다).
const EndReasonMax = 64

// EndReasonOK 는 종료 사유가 원장의 칸에 맞나다(64바이트 이하 · 깨지지 않은 UTF-8 · 제어 문자 없음 - 빈 글은 「없음」이라 맞다). 서버의
// 꼴 관문과 클라이언트의 다듬기가 이 하나를 쓴다. 순수 함수다.
func EndReasonOK(r string) bool {
	return len(r) <= EndReasonMax && utf8.ValidString(r) && !strings.ContainsFunc(r, unicode.IsControl)
}

// VisitEnd 는 방문 하나의 끝 관측 하나다. Seq 는 그 관측이 원장에 적힌 순번(끝 표지의 seq · 떠남의 left_seq), At 은 표시용 시각이다.
type VisitEnd struct {
	How string
	Seq int64
	At  time.Time
}

// ConversationEnded 는 대화의 최신 방문 hv 에 끝이 관측됐나와 그 관측(먼저 적힌 것 - 순번이 작은 쪽)이다. marks 는 hv 의 끝 표지, leftAt 은
// hv 가 닫혔을 때의 떠남 시각(표시용)이다. hv 가 없으면(창 기록 없음) 관측도 없다. 순수 함수다.
//
// ★ 최신 방문만 본다. 같은 대화가 다시 열린 뒤에 앞 방문의 끝이 적혀 있어도 그것은 그 대화의 끝이 아니다(살아 있는 다음 방문을 끝으로
// 보이지 않는다). 그래서 부르는 쪽은 hv 의 표지만 넘긴다.
func ConversationEnded(hv *Visit, leftAt time.Time, marks []VisitEnd) (VisitEnd, bool) {
	if hv == nil {
		return VisitEnd{}, false
	}
	var best VisitEnd
	found := false
	pick := func(e VisitEnd) {
		if !found || e.Seq < best.Seq {
			best, found = e, true
		}
	}
	for _, m := range marks {
		pick(m)
	}
	if !hv.Open() {
		pick(VisitEnd{How: EndWindowLeft, Seq: hv.LeftSeq, At: leftAt})
	}
	return best, found
}

// 쥔 대화의 창에 넘겨받을 수 있는 다음 방문이 있었나(사람 회수 계측 holder_window_successor)의 값이다.
const (
	SuccessorYes     = "yes"
	SuccessorNo      = "no"
	SuccessorUnknown = "unknown"
)

// WindowSuccessor 는 쥔 대화 H 의 창에 지금 열린 다음 방문이 있고, 그 방문이 요청했다면 넘겨받기가 섰나다. f 는 그 다음 방문을 요청 쪽으로
// 세운 재료다(store.Tx.HolderEndFacts - 요청 쪽 증명은 창이 폐기 안 됐다는 것으로 대신한다). nil 이면 H 의 창 기록이 없다(모름). 사람 회수에는
// 요청자 대화가 없으므로 「그 창의 지금 방문 기준으로 쥔 쪽 줄이 다 서나」로 잰다 - 판정은 넘겨받기와 같은 함수 하나(TakeVerdict)다. 순수
// 함수다.
func WindowSuccessor(f *TakeFacts) string {
	if f == nil {
		return SuccessorUnknown
	}
	if ok, _ := TakeVerdict(*f); ok {
		return SuccessorYes
	}
	return SuccessorNo
}

// 표지 없는 끝 계측 사건(conversation.ended 의 stale · no_visit)의 상한이다. 증명된 창이면 기기 하나가 이 사건을 끝없이 쓸 수 있어(자기 기기
// 자원이지만 전역 쓰기 잠금 안의 쓰기다) EndMeasureWindow 안에 기기마다 EndMeasureCap 줄까지만 받는다. 넘친 첫 보고는 넘침 표지(over_cap)
// 한 줄을 남기고 그 뒤는 버린다(버린 수를 세지는 않는다 - 넘침이 있었다는 것만 계측한다).
const (
	EndMeasureCap    = 60
	EndMeasureWindow = time.Hour
)

// EndMeasureKey 는 표지 없는 끝 계측 사건 하나의 열쇠다: 같은 기기 안에서 갈래 · 방문 순번(no_visit 이면 0) · 창 · 대화가 같으면 같은 끝이다
// (응답을 잃은 재시도 · 훅 재실행). OverCap 은 넘침 표지 줄이다.
type EndMeasureKey struct {
	How        string
	Visit      int64
	Window, CC string
	OverCap    bool
}

// EndMeasureAdmit 은 기기 하나가 EndMeasureWindow 안에 남긴 표지 없는 끝 계측 사건 prior(넘침 표지 포함) 뒤에 key 를 어떻게 적나다: 같은 열쇠가
// 이미 있으면 안 적고(write 거짓 - 재시도는 한 줄), prior 가 상한 아래면 그대로 적고, 상한에 막 닿았으면 넘침 표지 한 줄을(overCap), 그
// 너머면 안 적는다. 순수 함수다.
func EndMeasureAdmit(prior []EndMeasureKey, key EndMeasureKey) (write, overCap bool) {
	for _, p := range prior {
		if !p.OverCap && p == key {
			return false, false
		}
	}
	switch n := len(prior); {
	case n < EndMeasureCap:
		return true, false
	case n == EndMeasureCap:
		return true, true
	default:
		return false, false
	}
}

// 끝 보고가 다른 곳에 열린 방문을 닫았다면(반사실) 넘겨받기가 섰을까의 값이다(넘겨받기 거절 계측 take_if_end_closed).
const (
	EndClosedYes     = "yes"
	EndClosedNo      = "no"
	EndClosedUnknown = "unknown"
)

// TakeIfEndClosed 는 holder_open_elsewhere 로 거절된 넘겨받기 재료 f 에서, 다른 곳에 열린 방문(elsewhereOpen 개) 가운데 종료 훅의 끝 표지가 있는
// 것(elsewhereSessionEnd 개)을 닫힌 것으로 쳤다면 같은 판정(TakeVerdict)이 섰을까다 - D2 가 버린 「session_end 가 방문을 닫는다」의 몫을 잰다.
// 다른 곳 방문을 닫아도 뒤 줄(holder_current · holder_signaled)이 거절할 수 있으므로 판정 전체를 다시 돌린다. 판정 재료 자체는 바꾸지 않는다
// (f 는 값 복사다). 순수 함수다.
func TakeIfEndClosed(f TakeFacts, elsewhereOpen, elsewhereSessionEnd int) string {
	f.HolderOpenElsewhere = elsewhereOpen > elsewhereSessionEnd
	if ok, _ := TakeVerdict(f); ok {
		return EndClosedYes
	}
	return EndClosedNo
}
