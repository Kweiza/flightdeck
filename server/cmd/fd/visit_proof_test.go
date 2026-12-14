package main

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"

	"github.com/kweiza/flightdeck/internal/lang"
	"github.com/kweiza/flightdeck/internal/service"
)

// visitOf 는 그 대화의 마지막 방문 순번이다(목록 끝에서부터) - 다른 대화의 방문 · 빈 cc 는 0 이고, 0 이면 넘겨받기를 보내지 않는다.
func TestWcredVisitOfTakesTheConversationsLastVisit(t *testing.T) {
	f := wcredFile{Visits: []wcredVisit{{CC: "cc-a", Visit: 3}, {CC: "cc-b", Visit: 5}, {CC: "cc-a", Visit: 9}}}
	for cc, want := range map[string]int64{"cc-a": 9, "cc-b": 5, "cc-x": 0, "": 0} {
		if got := f.visitOf(cc); got != want {
			t.Errorf("visitOf(%q) = %d, want %d", cc, got, want)
		}
	}
}

// credScope 는 첨부 목적지(AttachDest)와 같은 정규형의 지문이다 - 사본 정규화가 없다. 대소문자 · 기본 포트 · 끝 / 는 같은 서버로, 경로
// 접두 · 스킴 · 포트가 다르면 다른 서버로 친다. 못 푸는 글은 공백만 뗀 원문이다.
func TestCredScopeFollowsAttachDest(t *testing.T) {
	fp := func(s string) string {
		sum := sha256.Sum256([]byte(s))
		return hex.EncodeToString(sum[:])[:16]
	}
	for _, raw := range []string{"https://h.example/fd", "http://h.example:7420", "https://H.example:443/fd/"} {
		dest, ok := AttachDest(raw)
		if !ok || credScope(raw) != fp(dest) {
			t.Errorf("credScope(%q) 가 AttachDest(%q, %v) 의 지문이 아니다", raw, dest, ok)
		}
	}
	same := [][2]string{{"https://h.example/fd", "https://H.EXAMPLE:443/fd/"}, {"http://h.example", "http://h.example:80/"}}
	for _, p := range same {
		if credScope(p[0]) != credScope(p[1]) {
			t.Errorf("%q · %q 는 같은 서버다", p[0], p[1])
		}
	}
	diff := [][2]string{{"https://h.example/a", "https://h.example/b"}, {"https://h.example", "http://h.example"},
		{"http://h.example:7420", "http://h.example:7421"}}
	for _, p := range diff {
		if credScope(p[0]) == credScope(p[1]) {
			t.Errorf("%q · %q 는 다른 서버다", p[0], p[1])
		}
	}
	if credScope(" not a url ") != fp("not a url") {
		t.Error("못 푸는 글은 공백만 뗀 원문의 지문이어야 한다")
	}
}

// 세션 열기 응답이 선점 목록을 못 읽었다고 하면(파생 실패 claims) 「없음」이 아니라 「못 읽었다」 한 줄이다. 영어 판도 한글이 없다.
func TestSessionStartSaysClaimsUnread(t *testing.T) {
	if !derivedFailed(service.Derived{Failures: []service.DerivedFailure{{Axis: "worktrees"}, {Axis: "claims"}}}, "claims") ||
		derivedFailed(service.Derived{Failures: []service.DerivedFailure{{Axis: "worktrees"}}}, "claims") {
		t.Fatal("derivedFailed 가 축 이름으로 안 가른다")
	}
	out := RenderSessionStart(SessionStartInput{SessionID: "s", Project: "p", ClaimsUnread: true, Claims: nil})
	if !strings.Contains(out, "내 선점: 못 읽었다") || strings.Contains(out, "내 선점: 없음") {
		t.Fatalf("선점 못 읽음 줄:\n%s", out)
	}
	en := lang.English.Text(strings.SplitN(out[strings.Index(out, "내 선점"):], "\n", 2)[0])
	if !strings.HasPrefix(en, "My claims: unread") || lang.HasHangul(en) {
		t.Errorf("영어 판 = %q", en)
	}
}
