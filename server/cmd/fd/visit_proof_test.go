package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/kweiza/flightdeck/internal/judge"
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

// /clear 뒤 배너: 서버가 새로 준 응답의 predecessor_claims 만 줄로 낸다(넘겨받을 칠 명령). 칸 없는 응답(옛 서버 · 새 방문이 아닌 띄움)은 줄이
// 없고, 캐시 갈래(서버 미도달)는 캐시에 칸이 있어도 줄을 안 낸다 - 지금 띄움의 판정이 아니다.
func TestSessionStartBannerShowsPredecessorClaimsFromAFreshReply(t *testing.T) {
	r := newWcredRig(t)
	cred := newCred(t)
	withPreds := func(visit int) string {
		b, _ := json.Marshal(map[string]any{"session": map[string]any{"id": "s-1"}, "project": map[string]any{"id": "testproj"}, "visit": visit,
			"predecessor_claims": []map[string]any{{"project": "testproj", "item": "it-1", "label": "it-1", "card": "01HPREVCARD"}}})
		return string(b)
	}
	r.reply = func(n int, _ map[string]any) (int, string) {
		if n == 0 {
			return http.StatusCreated, credReply(cred, 1)
		}
		return http.StatusCreated, withPreds(1 + n)
	}
	out0, _ := r.launch("cc-a", "startup")
	if strings.Contains(out0, "이 창의 앞 대화") {
		t.Fatalf("칸 없는 응답에 줄이 섰다:\n%s", out0)
	}
	out, _ := r.launch("cc-b", "clear")
	want := "`" + judge.TakeCommand("testproj", "it-1") + "`"
	if !strings.Contains(out, "이 창의 앞 대화(/clear · 재개 전)가 쥔 선점 1건") || !strings.Contains(out, want) {
		t.Fatalf("/clear 뒤 배너에 넘겨받기 줄이 없다(%s):\n%s", want, out)
	}
	r.mu.Lock()
	r.down = true
	r.mu.Unlock()
	cached, _ := r.launch("cc-b", "resume")
	if !strings.Contains(cached, "캐시") || strings.Contains(cached, "이 창의 앞 대화") {
		t.Fatalf("캐시 갈래가 앞 대화 줄을 냈다:\n%s", cached)
	}
}

// 서버가 이 창의 앞 대화 선점을 못 읽었으면(파생 실패 predecessor-claims - 후보 상한 넘음 · 읽기 실패) 배너는 「없음」으로 접지 않고 「못
// 읽었다」 한 줄을 낸다(ClaimsUnread 와 같은 방식). 캐시 갈래는 그 줄도 안 낸다 - 지금 띄움의 판정이 아니다. 영어 판도 한글이 없다.
func TestSessionStartBannerSaysPredecessorClaimsUnread(t *testing.T) {
	r := newWcredRig(t)
	cred := newCred(t)
	failed := func(visit int) string {
		b, _ := json.Marshal(map[string]any{"session": map[string]any{"id": "s-1"}, "project": map[string]any{"id": "testproj"}, "visit": visit,
			"failures": []map[string]any{{"axis": "predecessor-claims", "detail": "상한"}}})
		return string(b)
	}
	r.reply = func(n int, _ map[string]any) (int, string) {
		if n == 0 {
			return http.StatusCreated, credReply(cred, 1)
		}
		return http.StatusCreated, failed(1 + n)
	}
	const unread = "이 창의 앞 대화가 쥔 선점: 못 읽었다"
	if out0, _ := r.launch("cc-a", "startup"); strings.Contains(out0, unread) {
		t.Fatalf("실패 축 없는 응답에 못 읽음 줄이 섰다:\n%s", out0)
	}
	out, _ := r.launch("cc-b", "clear")
	if !strings.Contains(out, unread) {
		t.Fatalf("/clear 뒤 배너에 앞 대화 선점 못 읽음 줄이 없다:\n%s", out)
	}
	r.mu.Lock()
	r.down = true
	r.mu.Unlock()
	if cached, _ := r.launch("cc-b", "resume"); !strings.Contains(cached, "캐시") || strings.Contains(cached, unread) {
		t.Fatalf("캐시 갈래가 못 읽음 줄을 냈다:\n%s", cached)
	}
	line := RenderSessionStart(SessionStartInput{SessionID: "s", Project: "p", PredecessorUnread: true,
		PredecessorClaims: "이 창의 앞 대화(/clear · 재개 전)가 쥔 선점 1건"})
	if !strings.Contains(line, unread) || strings.Contains(line, "선점 1건") {
		t.Fatalf("못 읽음이면 앞 대화 선점 줄 대신 그 한 줄이다:\n%s", line)
	}
	en := lang.English.Text(strings.SplitN(line[strings.Index(line, unread):], "\n", 2)[0])
	if lang.HasHangul(en) {
		t.Errorf("영어 판 = %q", en)
	}
}
