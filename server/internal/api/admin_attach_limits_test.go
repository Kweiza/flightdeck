package api

import (
	"context"
	"net/http"
	"net/url"
	"testing"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/blob"
	"github.com/kweiza/flightdeck/internal/screen"
	"github.com/kweiza/flightdeck/internal/service"
)

// TestAttachLimitsFormRoundTrip 은 폼 칸 값(limitFormValue)을 그대로 다시 보내면 같은 수로 읽히는지(ParseAttachLimitsForm), 빈 칸 · 못 읽는
// 칸 · 범위 밖을 거절하는지 잰다.
func TestAttachLimitsFormRoundTrip(t *testing.T) {
	for _, l := range []blob.Limits{blob.DefaultLimits, {Image: 1, Video: 1536, File: 3 * blob.MiB, Total: 0}} {
		v := AdminAttachLimitsView(service.LimitsState{Effective: l})
		got, err := ParseAttachLimitsForm(url.Values{"image": {v.Image}, "video": {v.Video}, "file": {v.File}, "total": {v.Total}}.Get)
		if err != nil || got != l {
			t.Fatalf("%+v → %+v → %+v %v", l, v, got, err)
		}
	}
	ok := url.Values{"image": {"20MiB"}, "video": {"200M"}, "file": {"10485760"}, "total": {"20 GiB"}}
	if got, err := ParseAttachLimitsForm(ok.Get); err != nil || got != blob.DefaultLimits {
		t.Fatalf("단위 섞인 폼이 %+v %v 다", got, err)
	}
	for name, mut := range map[string][2]string{"빈 칸": {"video", " "}, "못 읽음": {"file", "lots"}, "종류 0": {"image", "0"}} {
		bad := url.Values{}
		for k, v := range ok {
			bad[k] = v
		}
		bad.Set(mut[0], mut[1])
		if l, err := ParseAttachLimitsForm(bad.Get); err == nil {
			t.Errorf("%s: %+v 를 받았다", name, l)
		}
	}
}

// TestAdminEditsAttachmentLimits 는 관리자 화면 세션이 상한을 저장하고 되돌리는 한 바퀴(관리 화면 값 · 지금 상한 · 알림)와, 회원 세션 ·
// 범위 밖 값이 아무것도 안 바꾸는지 잰다.
func TestAdminEditsAttachmentLimits(t *testing.T) {
	e := newAccountEnv(t)
	att := e.svc.OpenAttachments(context.Background(), t.TempDir(), blob.DefaultLimits)
	if !att.Health().OK {
		t.Fatalf("첨부를 못 열었다: %+v", att.Health())
	}
	t.Cleanup(att.Close)
	e.srv.opt.Attachments = att
	limits := func() screen.AdminAttachLimits {
		t.Helper()
		return view[screen.Admin](t, e.page(AdminPath, e.adminCookie)).AttachLimits
	}
	if v := limits(); !v.Editable || v.Saved || v.Image != "20MiB" || v.Total != "20GiB" {
		t.Fatalf("처음 폼 값이 %+v 다", v)
	}
	form := url.Values{"image": {"1MiB"}, "video": {"2MiB"}, "file": {"3MiB"}, "total": {"1GiB"}}

	kim, _ := e.signup(e.invite(auth.RoleMember), "kim", "")
	if w := e.form(adminAttachLimitsPath, form, kim); w.Code == http.StatusSeeOther {
		t.Fatalf("회원 세션의 상한 저장이 통과했다: %d", w.Code)
	}
	bad := url.Values{"image": {"0"}, "video": {"2MiB"}, "file": {"3MiB"}, "total": {"1GiB"}}
	if w := e.form(adminAttachLimitsPath, bad, e.adminCookie); w.Code != http.StatusBadRequest {
		t.Fatalf("범위 밖 저장이 %d 다", w.Code)
	}
	if att.Limits() != blob.DefaultLimits {
		t.Fatalf("거절된 저장이 상한을 바꿨다: %+v", att.Limits())
	}

	w := e.form(adminAttachLimitsPath, form, e.adminCookie)
	if w.Code != http.StatusSeeOther {
		t.Fatalf("상한 저장이 %d %s", w.Code, w.Body.String())
	}
	if want := (blob.Limits{Image: blob.MiB, Video: 2 * blob.MiB, File: 3 * blob.MiB, Total: blob.GiB}); att.Limits() != want {
		t.Fatalf("저장 뒤 상한이 %+v 다", att.Limits())
	}
	if v := limits(); !v.Saved || v.Image != "1MiB" || v.Total != "1GiB" {
		t.Fatalf("저장 뒤 폼 값이 %+v 다", v)
	}
	if n := AdminNotice("attach-limits", ""); n == "" {
		t.Fatal("저장 알림 문장이 없다")
	}

	if w := e.form(adminAttachLimitsPath, url.Values{"reset": {"1"}}, e.adminCookie); w.Code != http.StatusSeeOther {
		t.Fatalf("되돌리기가 %d %s", w.Code, w.Body.String())
	}
	if att.Limits() != blob.DefaultLimits || limits().Saved {
		t.Fatalf("되돌린 뒤 상한이 %+v 다", att.Limits())
	}
}
