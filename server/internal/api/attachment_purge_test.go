package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/blob"
	"github.com/kweiza/flightdeck/internal/screen"
)

// TestAdminAttachmentPurgeTwoSteps 는 관리 화면의 첨부 지우기를 실제 사슬로 잰다: 관리자의 브라우저 로그인으로 세면 아무것도 안 바뀌고,
// 본 셈으로 확인하면 행 · 참조 · 바이트가 사라지고 관리 화면으로 돌아간다. 회원의 화면 세션 · 관리자 계정의 기기 토큰은 세기부터 막힌다.
func TestAdminAttachmentPurgeTwoSteps(t *testing.T) {
	e := newAccountEnv(t)
	dir := t.TempDir()
	att := e.svc.OpenAttachments(context.Background(), dir, blob.DefaultLimits)
	if !att.Health().OK {
		t.Fatalf("첨부를 못 열었다: %+v", att.Health())
	}
	t.Cleanup(att.Close)
	e.srv.opt.Attachments = att
	ts := httptest.NewServer(e.h)
	t.Cleanup(ts.Close)
	ae := &attEnv{env: e.env, ts: ts, att: att, dir: dir, tokA: e.device("m-admin", e.admin.AccountID), accA: e.admin.AccountID}
	e.openSessionWith("cc-purge", map[string]any{"machine_id": "m-admin"}, bearer(ae.tokA))
	body := pngBody(7000, 23)
	sha := hexSHA(body)
	if resp, out := ae.put(t, ae.tokA, body); resp.StatusCode != http.StatusCreated {
		t.Fatalf("PUT %d %s", resp.StatusCode, out)
	}
	ctx := auth.WithPrincipal(context.Background(), auth.Principal{Kind: auth.KindDevice, AccountID: e.admin.AccountID, MachineID: "m-admin"})
	ae.citeAs(t, ctx, "k1", sha)
	state := func() string {
		return e.rawCell("SELECT count(*) FROM attachment WHERE sha256 = "+sqlLit(sha)) + "/" +
			e.rawCell("SELECT count(*) FROM attachment_ref WHERE sha256 = "+sqlLit(sha))
	}
	count := url.Values{"sha256": {sha}, "reason": {"실수로 올린 키"}}

	memberCookie, _ := e.signup(e.invite(auth.RoleMember), "kim", "")
	if w := e.form(adminAttachmentPurgePath, count, memberCookie); w.Code != http.StatusForbidden {
		t.Fatalf("회원의 세기 %d %s", w.Code, w.Body.String())
	}
	if w := e.screenForm(adminAttachmentPurgePath, count, bearer(ae.tokA)); w.Code < 400 {
		t.Fatalf("관리자 기기 토큰의 세기 %d %s", w.Code, w.Body.String())
	}

	w := e.form(adminAttachmentPurgePath, count, e.adminCookie)
	if w.Code != http.StatusOK {
		t.Fatalf("세기 %d %s", w.Code, w.Body.String())
	}
	v := view[screen.PurgeAttachment](t, w)
	if v.SHA != sha || v.Rows != 1 || v.Refs != 1 || v.Items != 1 || !v.Placed || v.Changed != "" || v.Reason != "실수로 올린 키" ||
		!strings.Contains(v.Key, "-purge-") || v.Action == "" {
		t.Fatalf("확인 화면 = %+v", v)
	}
	if state() != "1/1" || ae.files(t, "sha256") != 1 {
		t.Fatalf("세기가 원장 · 바이트를 바꿨다: %s", state())
	}

	confirm := url.Values{"sha256": {sha}, "reason": {"실수로 올린 키"}, "rows": {"1"}, "refs": {"0"}, "confirm": {"1"}}
	if w := e.form(adminAttachmentPurgePath, confirm, e.adminCookie); w.Code != http.StatusOK ||
		view[screen.PurgeAttachment](t, w).Changed == "" {
		t.Fatalf("본 셈과 다른 확인 %d %s", w.Code, w.Body.String())
	}
	if state() != "1/1" {
		t.Fatalf("셈이 다른 확인이 지웠다: %s", state())
	}
	confirm.Set("refs", "1")
	w = e.form(adminAttachmentPurgePath, confirm, e.adminCookie)
	if w.Code != http.StatusSeeOther || !strings.Contains(w.Header().Get("Location"), "notice=attachment-purged") {
		t.Fatalf("확인 %d %s (%s)", w.Code, w.Body.String(), w.Header().Get("Location"))
	}
	if state() != "0/0" || ae.files(t, "sha256") != 0 {
		t.Fatalf("지운 뒤 %s · 바이트 %d", state(), ae.files(t, "sha256"))
	}
	if p := e.eventPayload("attachment.purged"); p["sha256"] != sha || p["reason"] != "실수로 올린 키" {
		t.Fatalf("감사 기록 = %v", p)
	}
	if AdminNotice("attachment-purged", sha[:12]) == "" {
		t.Fatal("지운 뒤의 알림 문장이 없다")
	}
	if got := ReplayRule(http.MethodPost, adminAttachmentPurgePattern, adminAttachmentPurgePath); got != replayNeedsProjectAdmin {
		t.Fatalf("첨부 지우기의 멱등 재생이 관리자 브라우저 판정을 다시 안 잰다(%d)", got)
	}
}
