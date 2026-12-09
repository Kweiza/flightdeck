package service

import (
	"testing"

	"github.com/kweiza/flightdeck/internal/auth"
)

// 관측은 계정에 묶인 기기 토큰이 Authorization 머리로 왔을 때만이다 - 칸 하나라도 비면 거절이다(칸마다 따로 잰다).
func TestCanPutObservation(t *testing.T) {
	ok := auth.Principal{Kind: auth.KindDevice, AccountID: "a", MachineID: "m", DeviceToken: "h", Bearer: true}
	if !CanPutObservation(ok).OK {
		t.Fatal("계정 기기 토큰을 거절했다")
	}
	for name, mut := range map[string]func(*auth.Principal){
		"화면 세션":    func(p *auth.Principal) { p.Kind = auth.KindWeb },
		"공용 토큰":    func(p *auth.Principal) { p.Kind = auth.KindShared },
		"무인증":      func(p *auth.Principal) { p.Kind = auth.KindAnonymous },
		"계정 없음":    func(p *auth.Principal) { p.AccountID = "" },
		"기기 없음":    func(p *auth.Principal) { p.MachineID = "" },
		"토큰 지문 없음": func(p *auth.Principal) { p.DeviceToken = "" },
		"머리 아님":    func(p *auth.Principal) { p.Bearer = false },
	} {
		p := ok
		mut(&p)
		if v := CanPutObservation(p); v.OK || v.Reason == "" {
			t.Errorf("%s: %+v", name, v)
		}
	}
}
