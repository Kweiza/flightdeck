package api

import (
	"testing"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/screen"
)

// settingOf 는 설정 표에서 이름이 name 인 줄이다. 없거나 둘 이상이면 시험이 선다.
func settingOf(t *testing.T, rows []screen.AdminSetting, name string) screen.AdminSetting {
	t.Helper()
	var found []screen.AdminSetting
	for _, r := range rows {
		if r.Name == name {
			found = append(found, r)
		}
	}
	if len(found) != 1 {
		t.Fatalf("설정 표에 %q 줄이 %d 개다 - 하나여야 한다: %+v", name, len(found), rows)
	}
	return found[0]
}

// TestTransportSettings 는 관리 화면 설정 표의 전송 세 줄이다: 모드(빈 값은 off) · 받는 Host 이름(없으면 「적은 이름 없음」 - 「없음」은
// 「아무 Host 도 안 받는다」로 읽힌다) · 이유별 거절 수(다섯
// 이유를 /metrics 와 같은 순서로 늘 싣고 0 도 쓴다, 모르는 이유는 뒤에 이름 순).
func TestTransportSettings(t *testing.T) {
	const zeros = "peer_unreadable 0 · peer_outside 0 · relay_header 0 · host 0 · forwarded_proto 0"
	for _, c := range []struct {
		name               string
		p                  auth.TLSPolicy
		refused            map[string]uint64
		mode, hosts, count string
	}{
		{"빈 값", auth.TLSPolicy{}, nil, "off", "적은 이름 없음", zeros},
		{"proxy", auth.TLSPolicy{Mode: auth.TLSProxy}, map[string]uint64{auth.TransportForwardedProto: 2}, "proxy", "적은 이름 없음",
			"peer_unreadable 0 · peer_outside 0 · relay_header 0 · host 0 · forwarded_proto 2"},
		{"평문 사설망", auth.TLSPolicy{Mode: auth.TLSPlainPrivate, Hosts: []string{"nas.local", "fd.home.arpa"}},
			map[string]uint64{auth.TransportPeerOutside: 3, auth.TransportHost: 1, "zz_new": 4, "aa_new": 5}, "plaintext-private",
			"nas.local · fd.home.arpa",
			"peer_unreadable 0 · peer_outside 3 · relay_header 0 · host 1 · forwarded_proto 0 · aa_new 5 · zz_new 4"},
	} {
		rows := transportSettings(c.p, c.refused)
		if len(rows) != 3 {
			t.Fatalf("%s: 줄이 %d 개다", c.name, len(rows))
		}
		if r := settingOf(t, rows, "전송 모드"); r.Value != c.mode || r.Note != "FD_TLS" {
			t.Errorf("%s: 전송 모드 %+v", c.name, r)
		}
		if r := settingOf(t, rows, "받는 Host 이름"); r.Value != c.hosts {
			t.Errorf("%s: 받는 Host 이름 %q - %q 여야 한다", c.name, r.Value, c.hosts)
		}
		if r := settingOf(t, rows, "전송 거절"); r.Value != c.count {
			t.Errorf("%s: 전송 거절 %q - %q 여야 한다", c.name, r.Value, c.count)
		}
	}
}

// TestAdminSettingsCarryTransportCounts 는 관리 화면의 설정 표가 전송 세 줄을 싣고, 거절 수가 이 서버의 지표 계수(withTransport 가 세는 그
// 맵)에서 온다는 것이다 - 다른 줄(첨부 상한 등)은 그대로다.
func TestAdminSettingsCarryTransportCounts(t *testing.T) {
	e := newAccountEnv(t)
	e.srv.met.incTransportRefused(auth.TransportHost)
	e.srv.met.incTransportRefused(auth.TransportHost)
	e.srv.met.incTransportRefused(auth.TransportPeerOutside)
	adm := view[screen.Admin](t, e.page(AdminPath, e.adminCookie))
	if r := settingOf(t, adm.Settings, "전송 거절"); r.Value != "peer_unreadable 0 · peer_outside 1 · relay_header 0 · host 2 · forwarded_proto 0" {
		t.Errorf("전송 거절 줄 %q - 지표 계수가 아니다", r.Value)
	}
	if r := settingOf(t, adm.Settings, "전송 모드"); r.Value != "off" {
		t.Errorf("전송 모드 줄 %q", r.Value)
	}
	for _, name := range []string{"인증 단계", "가입", "받는 Host 이름", "링크 전하기", "첨부 상한", "요청 본문 상한", "시도 한도"} {
		settingOf(t, adm.Settings, name)
	}
}
