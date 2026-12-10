//go:build unix

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/service"
)

// 표지 없는 쓰기의 끝-끝(옛 로컬 보드를 걷은 뒤의 울림): 실제 서버(계정 단계) · 원장 계획기 · 이 판 fd agent 를 한 줄로 잇고, 다른 계정이
// Fd-Ring 머리 없이 REST 로 단 댓글 하나가 원장 알림 한 줄(ring_by ledger)과 받는 세션 소켓의 초인종 한 줄(중복 0)이 되는지, 같은 멱등 키의
// 재생은 알림 · 줄 0 인지 잰다. 알림 행
// 수는 api 의 입구 행렬(TestRingEntryHandlers)이 입구마다 재고, 여기서는 그 행이 실제 소켓 줄 수로 이어지는지를 잰다 - 행은 하나인데 줄이
// 0(아무도 안 운다) · 2(두 길이 함께 운다)인 회귀를 잡는다.

const ringE2ECC = "5d1e8a20-1111-4222-8333-444455556666"

func TestHeaderlessWriteRingsTheSessionOnce(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	at := time.Now().UTC().Format(model.StampLayout)
	db := h.st.DB()
	tokA, tokB := newDeviceTokenT(t), newDeviceTokenT(t)
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO account(id, login, display_name, role, created_at) VALUES ('acc-alice','alice','alice','admin',$1), ('acc-bob','bob','bob','member',$1)`,
			[]any{at}},
		{`INSERT INTO machine(id, hostname, first_seen, last_seen, account_id, name, token_hash, token_prefix) VALUES
			('m-a','m-a',$1,$1,'acc-alice','m-a',$2,$3), ('m-b','m-b',$1,$1,'acc-bob','m-b',$4,$5)`,
			[]any{at, auth.Hash(tokA), auth.Prefix(tokA), auth.Hash(tokB), auth.Prefix(tokB)}},
	} {
		if _, err := db.Exec(q.sql, q.args...); err != nil {
			t.Fatalf("시험 준비: %v", err)
		}
	}
	h.down()
	h.mode = auth.ModeAccounts
	h.up()
	planner := service.NewPlanner(h.svc)
	h.st.OnCommit(planner.OnCommit)
	pctx, stop := context.WithCancel(ctx)
	t.Cleanup(stop)
	go planner.Run(pctx)

	// alice 의 세션 하나 - 이 기기(m-a)의 fd agent 가 맡는다. 카드는 그 세션이 만들었다(받는 세션 사다리 ①).
	if err := h.st.UpsertProject(ctx, model.Project{ID: h.project, Path: "/p", DefaultBranch: "main"}); err != nil {
		t.Fatal(err)
	}
	sess, _, err := h.st.OpenSession(ctx, h.project, "m-a", "/wt-a", ringE2ECC, "알림 받는 세션", time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.st.AddItem(ctx, model.Item{Project: h.project, ID: "ring-e2e", Title: "울림", Body: "b", CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE item SET created_by = 'acc-alice', created_session = $1 WHERE project = $2 AND id = 'ring-e2e'`, sess.ID,
		h.project); err != nil {
		t.Fatal(err)
	}

	r := newAgentRig(t)
	r.pointAt(h.srv.URL, "acc-alice", tokA, "m-a")
	sock := r.sock("s-a")
	r.register(ringE2ECC, sess.ID, sock)
	r.start()
	waitFor(t, 20*time.Second, "fd agent 가 세션 관측을 원장에 맡긴다", func() bool {
		var n int
		_ = db.QueryRow(`SELECT count(*) FROM device_session WHERE machine_id = 'm-a' AND session_id = $1`, sess.ID).Scan(&n)
		return n == 1
	})

	// bob 이 머리 없이(Fd-Ring 없음) REST 로 댓글 하나. 같은 멱등 키로 다시 보내면 재생이다(알림 · 줄 0).
	comment := func() string {
		t.Helper()
		body, _ := json.Marshal(map[string]any{"project": h.project, "action": "note", "text": "머리 없는 댓글"})
		req, _ := http.NewRequest(http.MethodPost, h.srv.URL+"/api/v1/items/ring-e2e/act", bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+tokB)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Idempotency-Key", "ring-e2e-1")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("머리 없는 댓글 = %d %s", resp.StatusCode, b)
		}
		return resp.Header.Get("Idempotency-Replayed")
	}
	if replayed := comment(); replayed != "" {
		t.Fatalf("첫 댓글이 재생(%q)이다", replayed)
	}

	waitFor(t, 20*time.Second, "받는 세션 소켓에 초인종 줄이 온다", func() bool { return len(sock.lines()) > 0 })
	hold(t, 1500*time.Millisecond, "받는 세션 소켓의 줄은 하나다(중복 0)", func() bool { return len(sock.lines()) == 1 })
	if replayed := comment(); replayed != "true" {
		t.Fatalf("같은 키의 다시 보냄이 재생이 아니다(%q)", replayed)
	}
	hold(t, 1500*time.Millisecond, "재생 뒤에도 소켓 줄은 하나다", func() bool { return len(sock.lines()) == 1 })
	if head := sock.heads(t)[0]; !strings.Contains(head, "ring-e2e") {
		t.Errorf("초인종 줄 %q 에 카드 id 가 없다", head)
	}
	var notes, ledger int
	if err := db.QueryRow(`SELECT count(*), count(*) FILTER (WHERE ring_by = 'ledger' AND kind = 'comment') FROM notification
		WHERE project = $1 AND item_id = 'ring-e2e'`, h.project).Scan(&notes, &ledger); err != nil {
		t.Fatal(err)
	}
	if notes != 1 || ledger != 1 {
		t.Errorf("알림 행 %d(그중 ledger 댓글 %d) - 머리 없는 쓰기 하나(재생 포함)는 ledger 알림 하나다", notes, ledger)
	}
	waitFor(t, 10*time.Second, "시도가 delivered 로 닫힌다", func() bool {
		var n int
		_ = db.QueryRow(`SELECT count(*) FROM notification_attempt a JOIN notification n ON n.id = a.notification_id
			WHERE n.item_id = 'ring-e2e' AND a.session_id = $1 AND a.outcome = 'delivered'`, sess.ID).Scan(&n)
		return n == 1
	})
	var attempts int
	if err := db.QueryRow(`SELECT count(*) FROM notification_attempt a JOIN notification n ON n.id = a.notification_id
		WHERE n.item_id = 'ring-e2e'`).Scan(&attempts); err != nil {
		t.Fatal(err)
	}
	if attempts != 1 {
		t.Errorf("시도 %d 개 - 받는 계정 하나 · 세션 하나에 1회차 하나여야 한다", attempts)
	}
}

// newDeviceTokenT 는 계정 기기 토큰 하나다.
func newDeviceTokenT(t *testing.T) string {
	t.Helper()
	tok, err := auth.NewToken(auth.DeviceToken)
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

// pointAt 은 agent 의 서버 항목을 가짜 서버 대신 실제 서버(url · 계정 account · 기기 토큰 tok · 기기 machine)로 바꾼다.
func (r *agentRig) pointAt(url, account, tok, machine string) {
	r.t.Helper()
	path, _ := ConfigPath(envOf(r.env), r.home)
	if err := SaveConfig(path, Config{Servers: []ServerEntry{{Name: agentTestServer, URL: url, Account: account}}}); err != nil {
		r.t.Fatalf("설정을 못 썼다: %v", err)
	}
	origin, ok := OriginOf(url)
	if !ok {
		r.t.Fatalf("origin 을 못 읽었다: %s", url)
	}
	if err := SaveToken(path, agentTestServer, StoredToken{Origin: origin, Token: tok, DeviceID: machine}); err != nil {
		r.t.Fatalf("토큰을 못 썼다: %v", err)
	}
}
