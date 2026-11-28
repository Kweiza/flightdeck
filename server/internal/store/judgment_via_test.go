package store

import (
	"testing"

	"github.com/kweiza/flightdeck/internal/auth"
)

// TestJudgmentViaFollowsTheSurface 는 judgment.via 의 순수 규칙이다: 화면 표면이 가장 앞이고, 그다음은 증분 020 의 옛 행
// 귀속과 같은 규칙(세션 · [fdboard] · cli)이다.
func TestJudgmentViaFollowsTheSurface(t *testing.T) {
	screen := auth.Principal{Kind: auth.KindWeb, AccountID: "a", Screen: true}
	device := auth.Principal{Kind: auth.KindDevice, AccountID: "a", MachineID: "m"}
	for _, c := range []struct {
		p              auth.Principal
		session, title string
		want           string
	}{
		{screen, "", "선점 회수: x", "web"},
		{screen, "s1", "t", "web"},
		{device, "s1", "t", "session"},
		{device, "", "[fdboard] 소유자 선택: A", "web"},
		{device, "", "선점 회수: x", "cli"},
		{auth.Principal{}, "", "t", "cli"},
		{auth.Principal{}, "s1", "t", "session"},
	} {
		if got := JudgmentVia(c.p, c.session, c.title); got != c.want {
			t.Errorf("JudgmentVia(%+v, %q, %q) = %q, %q 여야 한다", c.p, c.session, c.title, got, c.want)
		}
	}
}
