package mcpsrv

import (
	"strings"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/service"
)

// 꼬리의 보드 알림 줄: 칸이 없으면(옛 서버 · 무계정 · 캐시 응답) 줄도 없고, 미확인 0 도 줄이 없으며(침묵이 「없음」이다 - 꼬리가 줄마다
// 자라지 않게), 1 이상이면 수와 `fd inbox`, 못 셌으면 직접 읽으라는 줄이다. 꼬리 머리 바로 밑에 온다.
func TestNotifyTailLine(t *testing.T) {
	for _, c := range []struct {
		in   *service.NotifyTail
		want string
	}{
		{nil, ""},
		{&service.NotifyTail{}, ""},
		{&service.NotifyTail{Unacked: 3}, "보드 알림 미확인 3건, `fd inbox`"},
		{&service.NotifyTail{Unread: true}, "보드 알림: 못 읽었다 - `fd inbox` 로 직접 읽어라"},
	} {
		if got := NotifyTailLine(c.in); got != c.want {
			t.Errorf("%+v → %q (%q)", c.in, got, c.want)
		}
	}
	tail := RenderTail(TailInput{Now: time.Now(), Notify: &service.NotifyTail{Unacked: 2}})
	if !strings.HasPrefix(tail, "── 꼬리 ──\n보드 알림 미확인 2건, `fd inbox`\n") {
		t.Errorf("꼬리 머리 밑에 알림 줄이 없다:\n%s", tail)
	}
	if strings.Contains(RenderTail(TailInput{Now: time.Now()}), "보드 알림") {
		t.Error("칸이 없는데 알림 줄을 냈다")
	}
}
