package main

import (
	"errors"
	"strings"
	"testing"

	"github.com/kweiza/flightdeck/internal/api"
	"github.com/kweiza/flightdeck/internal/auth"
)

// TestDoctorReadsThePrincipalCountsTheServerWrites 는 fd doctor 의 주체별 요청 수 줄이 서버가 실제로 쓰는 /metrics 글자(api.RenderMetrics)
// 를 읽는다는 것이다 - 두 자리가 따로 글자를 정하면 한쪽이 바뀔 때 doctor 가 말없이 「옛 판」 을 낸다.
func TestDoctorReadsThePrincipalCountsTheServerWrites(t *testing.T) {
	body := api.RenderMetrics(api.MetricsSnapshot{Principals: map[auth.Kind]uint64{auth.KindShared: 7, auth.KindDevice: 3}})
	got := RenderPrincipalRequests(body, nil)
	for _, want := range []string{"device 3", "shared 7", "anonymous 0", "web 0", "bootstrap 0", "옛 MCP"} {
		if !strings.Contains(got, want) {
			t.Errorf("줄에 %q 가 없다: %s", want, got)
		}
	}
	if got := RenderPrincipalRequests("flightdeck_requests_total 1\n", nil); !strings.Contains(got, "옛 판") {
		t.Errorf("그 줄이 없는 서버를 옛 판으로 안 짚는다: %s", got)
	}
	if got := RenderPrincipalRequests("", errors.New("401 자격증명이 없다")); !strings.Contains(got, "못 읽었다") {
		t.Errorf("못 읽음을 안 짚는다: %s", got)
	}
}
