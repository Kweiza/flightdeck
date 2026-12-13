package main

import (
	"context"
	"strings"
	"testing"

	"github.com/kweiza/flightdeck/internal/mcpsrv"
)

// --cc-session 은 사람 · 모델이 친 값이다: 이 창의 하네스 세션 환경과 다르면 세션 축 어디로도(FD_SESSION 갈래 포함) 거절한다. 선점의 주인이
// 대화라(DESIGN 「선점의 주인은 대화다」) 같은 기기의 남의 대화 이름으로 그 대화의 선점을 끝내지 않게 하는 오입력 막이다.
func TestCCFlagThatDiffersFromTheSessionEnvIsRefused(t *testing.T) {
	ctx := context.Background()
	app := func(env map[string]string) *App {
		return newApp(envOf(env), quietLogger(), t.TempDir(), strings.NewReader(""))
	}

	a := app(map[string]string{mcpsrv.EnvSessionID: "cc-here"})
	if _, why := a.sessionAxis("cc-there", "이 명령"); !strings.Contains(why, "cc-there") || !strings.Contains(why, "다르다") {
		t.Fatalf("환경과 다른 --cc-session 이 세션 축으로 섰다: %q", why)
	}
	if cc, why := a.sessionAxis("cc-here", "이 명령"); cc != "cc-here" || why != "" {
		t.Fatalf("환경과 같은 --cc-session 이 거절됐다: %q %q", cc, why)
	}

	// FD_SESSION 갈래보다 먼저 잰다 - 그 갈래가 먼저 돌면 다른 대화의 이름이 거절 없이 지나간다(서버에 닿기 전에 끝나 요청이 없다).
	a = app(map[string]string{mcpsrv.EnvSessionID: "cc-here", "FD_SESSION": "card-1"})
	if _, err := a.sessionID(ctx, "cc-there"); err == nil || !strings.Contains(err.Error(), "다르다") {
		t.Fatalf("FD_SESSION 이 있으면 환경과 다른 --cc-session 이 지나갔다: %v", err)
	}
	if id, err := a.sessionID(ctx, "cc-here"); err != nil || id != "card-1" {
		t.Fatalf("환경과 같은 --cc-session 의 FD_SESSION 갈래: %q %v", id, err)
	}

	// 훅이 배달한 cc 는 정본이다(작업자 닫기의 다시 태우기가 같은 값을 다시 싣는다) - 환경과 달라도 잰 값으로 본다.
	a = app(map[string]string{mcpsrv.EnvSessionID: "cc-here"})
	if a.ccSessionID("cc-hook") != "cc-hook" {
		t.Fatal("훅이 배달한 cc 가 세션 축으로 안 섰다")
	}
	if cc, why := a.sessionAxis("cc-hook", "이 명령"); cc != "cc-hook" || why != "" {
		t.Fatalf("훅이 배달한 cc 를 다시 실은 값이 거절됐다: %q %q", cc, why)
	}

	// 잴 것이 없으면 받는다: 환경이 비었다 · 환경이 둘 이상 차 하나로 못 정한다.
	for name, env := range map[string]map[string]string{
		"환경 없음":  {},
		"환경 부딪힘": {mcpsrv.EnvSessionID: "cc-a", mcpsrv.EnvCodexSessionID: "cc-b"},
	} {
		if r := app(env).ccFlagRefusal("cc-there"); r != "" {
			t.Errorf("%s: 잴 것이 없는데 거절했다: %q", name, r)
		}
	}
}
