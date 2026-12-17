package auth

import "testing"

// TestCanViewOnlyAccountPrincipals 는 계정 주체 · 열람 판정의 진리표다: 계정 주체는 계정이 정해진 기기 · 화면 주체만 참이다. 열람은
// 그에 더해 계정이 없는 단계의 전권 주체(공용 토큰 · 무인증)도 참이다 - 그 단계의 보드 · REST 읽기가 옛 동작 그대로 선다. 부트스트랩 ·
// 계정 없는 기기 · 화면 주체 · 영값은 프로젝트와 무관하게 둘 다 거짓이다.
func TestCanViewOnlyAccountPrincipals(t *testing.T) {
	for _, c := range []struct {
		p       Principal
		account bool
		view    bool
	}{
		{Principal{Kind: KindDevice, AccountID: "a", Role: RoleMember}, true, true},
		{Principal{Kind: KindWeb, AccountID: "a", Role: RoleAdmin}, true, true},
		{Principal{Kind: KindDevice}, false, false},
		{Principal{Kind: KindWeb}, false, false},
		{Principal{Kind: KindShared, Role: RoleAdmin}, false, true},
		{Principal{Kind: KindShared, AccountID: "a"}, false, true},
		{Principal{Kind: KindBootstrap}, false, false},
		{Principal{Kind: KindAnonymous, Role: RoleAdmin}, false, true},
		{Principal{}, false, false},
	} {
		if got := AccountPrincipal(c.p); got != c.account {
			t.Errorf("AccountPrincipal(%+v) = %v, want %v", c.p, got, c.account)
		}
		for _, project := range []string{"p", ""} {
			if got := CanView(c.p, project); got != c.view {
				t.Errorf("CanView(%+v, %q) = %v, want %v", c.p, project, got, c.view)
			}
		}
	}
}
