package auth

import "testing"

// TestJudgeLedgerMode 는 원장 표지 판정의 표다(결정 D2 - 한 번 accounts 로 좁힌 원장은 FD_AUTH 가 비면 뜨지 않고, 명시한 transition 만
// 되돌린다). 축(명시 여부 · 지금 단계 · 마지막 표지)을 하나씩 뒤집는다.
func TestJudgeLedgerMode(t *testing.T) {
	cases := []struct {
		name     string
		m        Mode
		explicit bool
		recorded string
		refuse   bool
		record   Mode
		warn     bool
	}{
		{"표지 전 · 빈 값은 지금 동작", ModeTransition, false, "", false, "", false},
		{"표지 전 · transition 명시는 적을 것이 없다", ModeTransition, true, "", false, "", false},
		{"표지 전 · accounts 명시는 표지를 세운다", ModeAccounts, true, "", false, ModeAccounts, false},
		{"accounts 표지 · 빈 값은 거절", ModeTransition, false, "accounts", true, "", false},
		{"accounts 표지 · accounts 명시는 그대로", ModeAccounts, true, "accounts", false, "", false},
		{"accounts 표지 · transition 명시는 되돌리기", ModeTransition, true, "accounts", false, ModeTransition, true},
		{"되돌린 뒤 · 빈 값은 지금 동작", ModeTransition, false, "transition", false, "", false},
		{"되돌린 뒤 · accounts 명시는 다시 세운다", ModeAccounts, true, "transition", false, ModeAccounts, false},
		{"못 읽은 표지 · 빈 값은 거절(닫힌 쪽)", ModeTransition, false, "?", true, "", false},
		{"못 읽은 표지 · accounts 명시는 표지를 고쳐 쓴다", ModeAccounts, true, "?", false, ModeAccounts, false},
		{"공백 표지는 표지 없음", ModeTransition, false, "  ", false, "", false},
	}
	for _, c := range cases {
		v := JudgeLedgerMode(c.m, c.explicit, c.recorded)
		if v.Refuse != c.refuse || v.Record != c.record || (v.Warn != "") != c.warn {
			t.Errorf("%s: %+v - refuse=%v record=%q warn=%v 여야 한다", c.name, v, c.refuse, c.record, c.warn)
		}
		if v.Refuse && v.Reason == "" {
			t.Errorf("%s: 거절인데 처방이 없다", c.name)
		}
	}
}
