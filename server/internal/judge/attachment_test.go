package judge

import (
	"testing"

	"github.com/kweiza/flightdeck/internal/auth"
)

// TestAttachmentAccessTruthTable 는 세 쓰임(HEAD · GET · 참조)의 판정을 사실 조합 전부에 맞댄다(스펙 4.6.2):
//   - GET 은 「보이는 참조가 있다」뿐이다 - 올린 사람이어도 참조가 없으면 404 다.
//   - HEAD 는 바이트가 있고 (올린 사람 ∨ 보이는 참조) 일 때만 참이다 - 남의 sha 를 아는 것만으로는 존재를 못 캔다.
//   - 참조는 (올린 사람 ∨ 보이는 참조) 다 - 남이 올린 참조 없는 sha 를 내 카드에 붙여 열람 권한을 얻는 길이 없다.
func TestAttachmentAccessTruthTable(t *testing.T) {
	member := auth.Principal{Kind: auth.KindDevice, AccountID: "a", Role: auth.RoleMember}
	for _, c := range []struct {
		name           string
		f              AttachmentFacts
		head, get, ref bool
	}{
		{"행 없음", AttachmentFacts{Present: true}, false, false, false},
		{"내 것 · 참조 없음", AttachmentFacts{Stored: true, Mine: true, Present: true}, true, false, true},
		{"내 것 · 참조 없음 · 바이트 없음", AttachmentFacts{Stored: true, Mine: true}, false, false, true},
		{"남의 것 · 참조 없음", AttachmentFacts{Stored: true, Present: true}, false, false, false},
		{"남의 것 · 참조 있음", AttachmentFacts{Stored: true, Projects: []string{"p"}, Present: true}, true, true, true},
		{"남의 것 · 프로젝트 없는 판단 참조", AttachmentFacts{Stored: true, Projects: []string{""}, Present: true}, true, true, true},
		{"남의 것 · 참조 있음 · 바이트 없음", AttachmentFacts{Stored: true, Projects: []string{"p", "q"}}, false, true, true},
	} {
		for use, want := range map[AttachmentUse]bool{UseHead: c.head, UseGet: c.get, UseRef: c.ref} {
			if got := AttachmentAccess(use, member, c.f); got != want {
				t.Errorf("%s · 쓰임 %d: %v, want %v", c.name, use, got, want)
			}
		}
	}
	all := AttachmentFacts{Stored: true, Mine: true, Projects: []string{"p"}, Present: true}
	for _, p := range []auth.Principal{
		{Kind: auth.KindShared, Role: auth.RoleAdmin},
		{Kind: auth.KindAnonymous, Role: auth.RoleAdmin},
		{Kind: auth.KindBootstrap},
		{},
	} {
		for _, use := range []AttachmentUse{UseHead, UseGet, UseRef} {
			if AttachmentAccess(use, p, all) {
				t.Errorf("계정 없는 주체 %+v 가 쓰임 %d 로 닿았다", p, use)
			}
		}
	}
}
