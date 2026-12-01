package main

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/store"
)

var loginCodeRe = regexp.MustCompile(`fdl_[0-9A-Za-z]{43}`)

// TestAdminBootstrapThenRecover 는 관리자 손잡이 둘이다: bootstrap 은 서버를 거쳐 FD_TOKEN 으로 한 번만 서고, recover 는 원장을
// 직접 열어(서버 컨테이너 안의 길) 그 관리자의 새 로그인 코드를 낸다. 코드는 stdout 에 한 번만 보이고 로그에는 안 실린다.
func TestAdminBootstrapThenRecover(t *testing.T) {
	h := newHarnessAuth(t, "harness-token")
	h.env["FD_TOKEN"] = "harness-token"

	code, out := h.run("", "admin", "bootstrap", "--login", "admin")
	if code != 0 {
		t.Fatalf("bootstrap 종료코드 %d:\n%s", code, out)
	}
	first := loginCodeRe.FindString(out)
	if first == "" {
		t.Fatalf("bootstrap 이 로그인 코드를 안 보였다:\n%s", out)
	}
	if code, out := h.run("", "admin", "bootstrap", "--login", "admin2"); code != 1 || !strings.Contains(out, "fd admin recover") {
		t.Fatalf("두 번째 bootstrap 이 %d 다(복구 길을 말해야 한다):\n%s", code, out)
	}
	noToken := map[string]string{}
	for k, v := range h.env {
		noToken[k] = v
	}
	delete(noToken, "FD_TOKEN")
	if code, _ := h.runEnv(noToken, "", "admin", "bootstrap", "--login", "x"); code != 2 {
		t.Fatalf("FD_TOKEN 없는 bootstrap 이 %d 다", code)
	}

	var out2, errb bytes.Buffer
	rc := run([]string{"admin", "recover", "admin", "--db", h.db}, envOf(h.env), strings.NewReader(""), &out2, &errb)
	if rc != 0 {
		t.Fatalf("recover 종료코드 %d:\n%s\n%s", rc, out2.String(), errb.String())
	}
	second := loginCodeRe.FindString(out2.String())
	if second == "" || second == first {
		t.Fatalf("recover 가 새 로그인 코드를 안 냈다:\n%s", out2.String())
	}
	if strings.Contains(errb.String(), second) {
		t.Fatalf("로그(stderr)에 로그인 코드 원값이 실렸다")
	}
	if _, err := h.st.ExchangeLoginCode(context.Background(), second, "", store.At(time.Now())); err != nil {
		t.Fatalf("recover 가 낸 코드가 안 바뀐다: %v", err)
	}
	if code, out := h.run("", "admin", "recover", "nobody", "--db", h.db); code != 1 || !strings.Contains(out, "계정") {
		t.Fatalf("없는 계정 recover 가 %d 다:\n%s", code, out)
	}
	if code, _ := h.run("", "admin", "recover"); code != 2 {
		t.Fatalf("로그인 이름 없는 recover 가 %d 다", code)
	}
}

// TestAdminBoardConventionPrintsRefusalGuidanceAndCount 는 board-convention 이 담당자 거절로 설 때 **실제 명령 출력**에 거절 사유 ·
// 안내(AssignRefusedError.Guidance - 이 명령은 HTTP 를 안 타서 APIError 처럼 실려 오지 않는다)와 바꾸기 전 원장 수의 끝 줄(README 의
// Postgres 이관 전 확인이 보는 줄)이 함께 나오는지 잰다. 미리 보기 · 적용 둘 다 1 로 끝나고 원장은 그대로다.
//
//   - 꺼진 소유자: assignee_disabled - 소유자 계정을 되살리거나 관리자가 `fd assign` 으로 정하라는 안내.
//   - 관리자는 있는데 소유자 기록이 없다: no_assignee_account - 관리자가 `fd assign` 으로 정하라는 안내(부트스트랩은 거절되니 그 안내가 아니다).
//
// 거절 사유(Error)에는 `fd assign` 이 없다 - 출력에 그 글이 있으면 안내가 찍힌 것이다. 원장 수는 0 이 아닌 값(닫힌 카드 둘)으로 둬
// 「못 재서 0 으로 찍음」과 가른다.
func TestAdminBoardConventionPrintsRefusalGuidanceAndCount(t *testing.T) {
	h := newHarness(t)
	if err := h.st.UpsertProject(context.Background(), model.Project{ID: "p", Path: "/p", DefaultBranch: "main"}); err != nil {
		t.Fatal(err)
	}
	exec := func(qs ...string) {
		t.Helper()
		for _, q := range qs {
			if _, err := h.st.DB().Exec(q); err != nil {
				t.Fatalf("%s: %v", q, err)
			}
		}
	}
	// 022 이전에 닫힌 담당자 없는 사람 차례 둘 - 트리거를 내려 넣는다(원장 수 2)
	exec(`INSERT INTO account(id, login, display_name, role, created_at, disabled_at) VALUES
	      ('owner', 'owner', 'owner', 'admin', '2026-01-01T00:00:00.000000Z', '2026-01-02T00:00:00.000000Z')`,
		`DROP TRIGGER item_human_needs_assignee_insert ON item`,
		`INSERT INTO item(project, id, title, body, paths, labels, state, created_at) VALUES
		 ('p', 'x', 't', 'b', '[]', '["status:owner"]', 'open', '2026-01-01T00:00:00.000000Z'),
		 ('p', 'c1', 't', 'b', '[]', '["status:human"]', 'done', '2026-01-01T00:00:00.000000Z'),
		 ('p', 'c2', 't', 'b', '[]', '["status:human"]', 'done', '2026-01-01T00:00:00.000000Z')`)
	convention := func(args ...string) (int, string, string) {
		t.Helper()
		var out, errb bytes.Buffer
		rc := run(append([]string{"admin", "board-convention", "--db", h.db}, args...), envOf(h.env), strings.NewReader(""), &out, &errb)
		return rc, out.String(), errb.String()
	}
	unchanged := func(what string) {
		t.Helper()
		var labels string
		var assignee sql.NullString
		if err := h.st.DB().QueryRow(`SELECT labels, assignee FROM item WHERE id = 'x'`).Scan(&labels, &assignee); err != nil {
			t.Fatal(err)
		}
		if labels != `["status:owner"]` || assignee.Valid {
			t.Fatalf("%s: 거절됐는데 바뀌었다: %s / %v", what, labels, assignee)
		}
	}
	last := ledgerUnassignedHead + "2\n"
	for _, c := range []struct {
		name  string
		setup []string
		has   []string
		not   string
	}{
		{"꺼진 소유자", nil, []string{"꺼져 있다", "소유자 계정을 되살리거나", "fd assign <항목> <로그인>"}, ""},
		{"소유자 기록 없음", []string{
			`INSERT INTO account(id, login, display_name, role, created_at) VALUES ('adm', 'adm', 'adm', 'admin', '2026-01-01T00:00:00.000000Z')`,
			`DELETE FROM account WHERE id = 'owner'`,
		}, []string{"담당자로 정할 계정이 없다", "fd assign <항목> <로그인>"}, "fd admin bootstrap --login"},
	} {
		exec(c.setup...)
		for _, args := range [][]string{{"--dry-run"}, nil} {
			what := fmt.Sprintf("%s %v", c.name, args)
			rc, out, errb := convention(args...)
			if rc != 1 {
				t.Errorf("%s: 종료코드 %d, want 1\n%s%s", what, rc, out, errb)
			}
			for _, s := range c.has {
				if !strings.Contains(out, s) {
					t.Errorf("%s: 출력에 %q 가 없다\n%s%s", what, s, out, errb)
				}
			}
			if c.not != "" && strings.Contains(out, c.not) {
				t.Errorf("%s: 출력이 %q 를 안내한다\n%s", what, c.not, out)
			}
			if !strings.HasSuffix(out, last) {
				t.Errorf("%s: 끝 줄이 %q 가 아니다\n%s%s", what, last, out, errb)
			}
			unchanged(what)
		}
	}
	// 대조: 소유자 계정을 되살리면 같은 미리 보기가 서고(0) 끝 줄은 같은 수다 - 거절 갈래만의 줄이 아니다
	exec(`INSERT INTO account(id, login, display_name, role, created_at) VALUES ('owner', 'owner', 'owner', 'admin', '2026-01-01T00:00:00.000000Z')`)
	if rc, out, errb := convention("--dry-run"); rc != 0 || strings.Contains(out, "실패") || !strings.HasSuffix(out, last) {
		t.Errorf("소유자를 되살린 미리 보기 = %d\n%s%s", rc, out, errb)
	}
	unchanged("소유자를 되살린 미리 보기")
}
