package judge

import "github.com/kweiza/flightdeck/internal/model"

// 서버 보드의 보낸 쪽 칩 - 내가 사람으로 보낸 원장 알림의 받는 쪽 전달 상태(Delivery)를 카드 하나에 칩 하나로 접는다. 한 카드에 대상이
// 여럿이면 나쁜 쪽 하나다: 전달 대기 > 전달 불명 > 안 읽힘. 그 밖 상태(울리는 중 · 전달됨 · 확인 · 처리됨 · 없음 · 밖 발송)는 칩이 아니다.

var sentRank = map[string]int{model.DeliveryUnread: 1, model.DeliveryUnknown: 2, model.DeliveryWaiting: 3}

// SentChip 은 카드의 지금 칩 cur 에 대상 하나의 상태 next 를 더한 칩이다(둘 다 칩이 아니면 빈 글). 순수 함수다.
func SentChip(cur, next string) string {
	switch {
	case sentRank[next] > sentRank[cur]:
		return next
	case sentRank[cur] > 0:
		return cur
	}
	return ""
}
