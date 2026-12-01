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
