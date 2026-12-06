package auth

import "testing"

// TestCanViewOnlyAccountPrincipals 는 계정 주체 · 열람 판정의 진리표다: 계정이 정해진 기기 · 화면 주체만 참이고, 공용 토큰 · 부트스트랩 · 무인증 ·
// 영값은 프로젝트와 무관하게 거짓이다.
func TestCanViewOnlyAccountPrincipals(t *testing.T) {
	for _, c := range []struct {
		p    Principal
		want bool
	}{
		{Principal{Kind: KindDevice, AccountID: "a", Role: RoleMember}, true},
		{Principal{Kind: KindWeb, AccountID: "a", Role: RoleAdmin}, true},
		{Principal{Kind: KindDevice}, false},
		{Principal{Kind: KindWeb}, false},
		{Principal{Kind: KindShared, Role: RoleAdmin}, false},
		{Principal{Kind: KindShared, AccountID: "a"}, false},
		{Principal{Kind: KindBootstrap}, false},
		{Principal{Kind: KindAnonymous, Role: RoleAdmin}, false},
		{Principal{}, false},
	} {
		if got := AccountPrincipal(c.p); got != c.want {
			t.Errorf("AccountPrincipal(%+v) = %v, want %v", c.p, got, c.want)
		}
		for _, project := range []string{"p", ""} {
			if got := CanView(c.p, project); got != c.want {
				t.Errorf("CanView(%+v, %q) = %v, want %v", c.p, project, got, c.want)
			}
		}
	}
}
