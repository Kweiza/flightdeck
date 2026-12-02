package main

import (
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
)

// TestAssignSeam 은 `fd assign` 이 실제 서버 조립(라우트 · 본문 해석 · 인가)을 끝까지 지나는지 잰다: 관리자 기기 토큰이면 담당자 칸이
// 바뀌고 전후값 한 줄이 나오며, 공용 토큰은 403 한 줄이다. 본문 필드 이름(assignReq)이 서버의 assignRequest 와 어긋나면 서버가
// 0값(빈 로그인)을 받아 400 이 나므로 첫 단정에서 빨갛다.
func TestAssignSeam(t *testing.T) {
	const shared = "harness-shared-token"
	h := newHarnessAuth(t, shared)
	h.env["FD_TOKEN"] = shared
	dev, err := auth.NewToken(auth.DeviceToken)
	if err != nil {
		t.Fatal(err)
	}
	at := time.Now().UTC().Format("2006-01-02T15:04:05.000000Z")
	for _, q := range []string{
		`INSERT INTO account(id, login, display_name, role, created_at) VALUES ('owner', 'owner', 'owner', 'admin', '` + at + `')`,
		`INSERT INTO account(id, login, display_name, role, created_at) VALUES ('bob', 'bob', 'bob', 'member', '` + at + `')`,
		`INSERT INTO machine(id, hostname, first_seen, last_seen, account_id, name, token_hash, token_prefix)
		 VALUES ('m-o', 'm-o', '` + at + `', '` + at + `', 'owner', 'm-o', '` + auth.Hash(dev) + `', '` + auth.Prefix(dev) + `')`,
	} {
		if _, err := h.st.DB().Exec(q); err != nil {
			t.Fatalf("준비 실패: %v", err)
		}
	}
	h.addItem("card")

	asOwner := maps.Clone(h.env)
	asOwner["FD_TOKEN"] = dev
	code, out := h.runEnv(asOwner, "", "assign", "card", "bob")
	if code != 0 || !strings.Contains(out, "card 의 담당자: (없음) → bob") {
		t.Fatalf("관리자 assign rc=%d:\n%s", code, out)
	}
	if got := h.item("card").Assignee; got != "bob" {
		t.Fatalf("담당자 칸 = %q", got)
	}

	code, out = h.run("", "assign", "card", "owner")
	if code != 1 || !strings.Contains(out, "403 assign_forbidden") {
		t.Fatalf("공용 토큰 assign rc=%d:\n%s", code, out)
	}
	if got := h.item("card").Assignee; got != "bob" {
		t.Fatalf("거절됐는데 담당자 칸 = %q", got)
	}

	if code, out := h.run("", "assign", "card"); code != 2 || !strings.Contains(out, assignHelp) {
		t.Fatalf("로그인 빠짐 rc=%d:\n%s", code, out)
	}
}

// TestAssignFailureSplitsCodelessNotFound 는 fd assign 의 실패 한 줄이 코드 없는 404(옛 판 · 앞단의 평문 404)를 서버 판 안내로,
// 구조화된 없음(항목 · 계정)을 「없다」로 가르는지 잰다. 서버 본문(Message)은 싣지 않는다.
func TestAssignFailureSplitsCodelessNotFound(t *testing.T) {
	for _, c := range []struct {
		err  *APIError
		want string
	}{
		{&APIError{Status: 404, Message: "404 page not found"}, "404 (코드 없음) - 서버 판이 이 판보다 낮을 수 있다(fd doctor 로 서버 판을 보고, 낮으면 /fd-update 로 서버를 올려라)"},
		{&APIError{Status: 404, Code: "not_found", Message: "m"}, "404 not_found - 그 항목이나 로그인 이름이 없다"},
		{&APIError{Status: 404, Code: "no_route"}, "서버가 이 판보다 낮다 - assign 이 없다(/fd-update 로 서버를 올려라)"},
	} {
		if got := assignFailure(c.err); got != c.want {
			t.Errorf("assignFailure(%+v) = %q, want %q", *c.err, got, c.want)
		}
	}
}
