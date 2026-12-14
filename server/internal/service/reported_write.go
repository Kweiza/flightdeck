package service

import (
	"time"

	"github.com/kweiza/flightdeck/internal/store"
)

// 정산 자식이 보내는 대화 증명 쓰기(전달 보고 · 채팅 답 · 대화 표지)의 떠난 뒤 쓰기 표시다. 이 셋은 그 대화의 실행이 아니라 기기의 다른
// 실행(기기 훑기 - cmd/fd settle.go sweep)이 대신 늦게 보낼 수 있다: /clear 뒤 R 의 SessionStart 훑기가 떠난 H 의 밀린 수령 보고를 H 의
// (session, session_cc) 그대로 보낸다. 그것을 H 의 떠난 뒤 쓰기로 세면 R 의 넘겨받기가 거짓 holder_signaled 로 거절되고, 그 표시는 H 가
// 돌아오기 전까지 지워지지 않는다. 그래서 보낸 실행의 대화(reporter - 요청 머리 api.ReporterCCHeader)가 그 쓰기의 대화와 같을 때만 센다.

// reportedBySelf 는 대화 cc 의 쓰기를 보낸 실행이 그 대화 자신인가다. 순수 함수다. reporter 가 비면(그 머리를 모르는 옛 클라이언트 · 대화
// 없는 기기 훑기) 거짓이다 - 놓침 쪽이다: 살아 있는 대화는 같은 일(채팅 답 · 보드 답 출력)을 낳은 UserPromptSubmit 이 prompt 신호를 따로
// 내고 그 신호가 떠난 뒤 신호로 잡힌다(store.Tx.noteSignal). 거짓 거절(떠난 대화의 늦은 보고로 지금 대화의 넘겨받기를 막음)보다 낫다.
func reportedBySelf(reporter, cc string) bool { return reporter != "" && reporter == cc }

// noteReportedWrite 는 대화 cc 가 증명한 쓰기를, 보낸 실행이 그 대화일 때만 떠난 뒤 쓰기로 적는다(store.Tx.NoteWriteAfterLeave - 같은 Tx).
func noteReportedWrite(t *store.Tx, session, cc, reporter string, at time.Time) error {
	if !reportedBySelf(reporter, cc) {
		return nil
	}
	return t.NoteWriteAfterLeave(session, cc, at)
}
