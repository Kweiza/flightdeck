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
