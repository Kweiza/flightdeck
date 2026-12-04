package board

import (
	"strings"
	"time"

	"github.com/kweiza/flightdeck/internal/judge"
)

// AskCard 는 사람이 보드에서 맡기는 새 카드의 칸이다(Python 보드의 act_add 와 같은 규칙): 제목 · 본문은 앞뒤 공백을 걷고 본문이 비면
// 제목을 본문으로 쓰며, 꼬리표는 status:human-ask(사람이 맡긴 새 일 - 조정 세션 차례) 하나, id 는 `ask-<UTC 날짜>-<시각>-<nonce>` 다.
// 순수 함수다 - 시각과 nonce(무작위 글자)는 부르는 쪽이 준다. 제목이 비었는지는 등록(service.AddItem)이 잰다(한 자리).
//
// ★ id 를 서버가 짓는다. 화면이 지으면 같은 id 를 다른 카드에 대는 길(남의 카드 좌표 선점)이 생기고, 같은 키의 재전송은 멱등 기록이
// 첫 응답(같은 id)을 재생한다.
func AskCard(title, body string, at time.Time, nonce string) (id, outTitle, outBody string, labels []string) {
	title, body = strings.TrimSpace(title), strings.TrimSpace(body)
	if body == "" {
		body = title
	}
	return "ask-" + at.UTC().Format("20060102-150405") + "-" + nonce, title, body, []string{judge.StatusHumanAsk}
}
