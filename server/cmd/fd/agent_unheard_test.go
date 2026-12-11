package main

import (
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/model"
)

// 서버가 안 들리는 기기의 스트림을 끊는 문턱(model.DeviceUnheardSeconds)과 살아 있는 agent 의 맥박 주기의 짝이다. **보장이 아니라 정상 갈래
// 근삿값과의 짝**이다: 훑기의 예산 밖 로컬 I/O · 인증 입구 앞의 거절(속도 제한 · 앞단 장애)은 상한이 없어 살아 있는 agent 도 끊길 수 있다 -
// 그때는 다시 붙어 원장을 다시 읽는다. 이 시험은 문턱이 정상 PUT 주기(60초) 셋과 409 한 번의 대기(retry_after ≤ 차지 창) + 요청 기한 +
// 소켓 훑기 예산 + 틱보다 길다는 것만 붙든다 - 누가 문턱을 그 아래로 줄이면 살아 있는 agent 가 정상 갈래에서 끊긴다.
func TestUnheardThresholdOutlivesTheAgentPutCadence(t *testing.T) {
	k := defaultAgentKnobs()
	limit := time.Duration(model.DeviceUnheardSeconds) * time.Second
	conflict := time.Duration(model.ChargeHoldSeconds)*time.Second + k.APITimeout + k.ProbeBudget + k.Tick
	if limit <= conflict {
		t.Fatalf("끊기 문턱 %v 가 409 한 번 갈래의 PUT 간격 근삿값 %v 이하다", limit, conflict)
	}
	if limit < 3*k.Rescan {
		t.Fatalf("끊기 문턱 %v 가 세션 목록 PUT 주기 셋(%v)보다 짧다", limit, 3*k.Rescan)
	}
}
