package store

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/board"
)

// TestJudgmentViaFollowsTheSurface 는 judgment.via 의 순수 규칙이다: 출처는 주체에서 온다(화면 · 세션 · cli). 제목 머리
// [fdboard] 는 계정이 없는 주체(전환 단계의 공용 토큰 · 무인증 · 게이트 밖)에서만 web 을 고른다 - 증분 020 의 옛 행 규칙과 같은
// 호환 갈래다. 계정이 정해진 주체는 제목으로 출처를 못 고른다(요청 본문이 출처를 영구히 정하는 길이 된다).
func TestJudgmentViaFollowsTheSurface(t *testing.T) {
	screen := auth.Principal{Kind: auth.KindWeb, AccountID: "a", Screen: true}
	device := auth.Principal{Kind: auth.KindDevice, AccountID: "a", MachineID: "m"}
	shared := auth.Principal{Kind: auth.KindShared, Role: auth.RoleAdmin}
	anon := auth.Principal{Kind: auth.KindAnonymous, Role: auth.RoleAdmin}
	for _, c := range []struct {
		p              auth.Principal
		session, title string
		want           string
	}{
		{screen, "", "선점 회수: x", "web"},
		{screen, "s1", "t", "web"},
		{device, "s1", "t", "session"},
		{device, "", "[fdboard] 소유자 선택: A", "cli"}, // 계정이 정해진 주체 - 제목은 출처가 아니다
		{device, "s1", "[fdboard] 소유자 선택: A", "session"},
		{device, "", "선점 회수: x", "cli"},
		{shared, "", "[fdboard] 소유자 선택: A", "web"}, // 전환 단계의 보드(FD_TOKEN) - 옛 행과 같은 규칙
		{anon, "", "[fdboard] 소유자 선택: A", "web"},
		{shared, "", "plain", "cli"},
		{auth.Principal{}, "", "[fdboard] x", "web"},
		{auth.Principal{}, "", "t", "cli"},
		{auth.Principal{}, "s1", "t", "session"},
	} {
		if got := JudgmentVia(c.p, c.session, c.title); got != c.want {
			t.Errorf("JudgmentVia(%+v, %q, %q) = %q, %q 여야 한다", c.p, c.session, c.title, got, c.want)
		}
	}
}

// TestJudgmentViaMarkIsTheMigrationMark 는 새 행의 출처 판정(JudgmentVia - board.NoteMark)과 증분 020 이 옛 행에 쓴 판정이 같은
// 제목 머리를 보는지 잰다. 020 은 고정본이라 머리를 글자와 길이(substr)로 박아 두었다 - NoteMark 가 바뀌면 같은 원장의 옛 행과
// 새 행이 다른 규칙으로 갈린다.
func TestJudgmentViaMarkIsTheMigrationMark(t *testing.T) {
	src, err := os.ReadFile(filepath.Join("pg", "020_accounts.sql"))
	if err != nil {
		t.Fatal(err)
	}
	want := fmt.Sprintf("substr(coalesce(title, ''), 1, %d) = '%s'", len(board.NoteMark), board.NoteMark)
	if !strings.Contains(string(src), want) {
		t.Fatalf("pg/020_accounts.sql 에 %s 가 없다 - 증분 020 의 옛 행 판정과 board.NoteMark 가 갈렸다", want)
	}
}
