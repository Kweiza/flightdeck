package service

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/blob"
	"github.com/kweiza/flightdeck/internal/store"
)

// 관리 화면의 상한 저장(SetLimits)과 자리를 열 때의 LIMITS 읽기(loadLimits)를 실물 원장 · 실물 볼륨으로 잰다.

// TestSetLimitsAppliesNowAndSurvivesReopen 은 저장한 상한이 곧바로 올리기 판정에 쓰이고, 서버가 자리를 다시 열어도(재기동) 기동 환경보다
// 먼저이며, 되돌리기가 파일을 지우고 환경값으로 돌아가는지 잰다.
func TestSetLimitsAppliesNowAndSurvivesReopen(t *testing.T) {
	f := newAttFix(t, blob.DefaultLimits)
	adm := purgeAdmin(t, f)
	tight := blob.Limits{Image: 100, Video: 100, File: 100, Total: 1000}
	if err := f.att.SetLimits(adm, &tight); err != nil {
		t.Fatal(err)
	}
	if got := f.att.Limits(); got != tight {
		t.Fatalf("저장 뒤 지금 상한이 %+v 다", got)
	}
	if _, err := f.upload(attA, pngOf(200, 1)); err == nil {
		t.Fatal("그림 상한 100 바이트를 넘는 올리기를 받았다 - 저장한 상한이 곧바로 쓰여야 한다")
	} else if st, code := codeOf(err); st != http.StatusRequestEntityTooLarge || code != CodeTooLarge {
		t.Fatalf("상한 초과가 %d %s 다", st, code)
	}
	st := f.att.LimitsState()
	if !st.Saved || st.Err != "" || !st.Editable || st.Env != blob.DefaultLimits {
		t.Fatalf("저장 뒤 상태가 %+v 다", st)
	}

	// 재기동: 같은 자리를 기본 환경으로 다시 연다 - LIMITS 가 이긴다.
	f.att.Close()
	again := f.svc.OpenAttachments(context.Background(), f.dir, blob.DefaultLimits)
	t.Cleanup(again.Close)
	if got := again.Limits(); got != tight {
		t.Fatalf("다시 연 자리의 상한이 %+v 다 - 저장한 %+v 여야 한다", got, tight)
	}
	if err := again.SetLimits(adm, nil); err != nil {
		t.Fatal(err)
	}
	if got := again.Limits(); got != blob.DefaultLimits || again.LimitsState().Saved {
		t.Fatalf("되돌린 뒤 상한이 %+v (saved=%v) 다", got, again.LimitsState().Saved)
	}
	if _, err := os.Stat(filepath.Join(f.dir, "LIMITS")); !os.IsNotExist(err) {
		t.Fatalf("되돌린 뒤 LIMITS 가 남았다: %v", err)
	}
}

// TestSetLimitsRefusesOutOfRangeWithoutWriting 은 범위 밖 값(종류 상한 0 · 음수)을 400 으로 거절하고 파일 · 지금 값을 안 바꾸는지 잰다.
func TestSetLimitsRefusesOutOfRangeWithoutWriting(t *testing.T) {
	f := newAttFix(t, blob.DefaultLimits)
	adm := purgeAdmin(t, f)
	for _, bad := range []blob.Limits{{Image: 0, Video: 1, File: 1, Total: 1}, {Image: 1, Video: 1, File: 1, Total: -1}} {
		err := f.att.SetLimits(adm, &bad)
		if st, code := codeOf(err); st != http.StatusBadRequest || code != CodeLimitsInvalid {
			t.Fatalf("%+v 저장이 %d %s (%v) 다", bad, st, code, err)
		}
	}
	if f.att.Limits() != blob.DefaultLimits {
		t.Fatal("거절한 저장이 지금 값을 바꿨다")
	}
	if _, err := os.Stat(filepath.Join(f.dir, "LIMITS")); !os.IsNotExist(err) {
		t.Fatal("거절한 저장이 LIMITS 를 남겼다")
	}
}

// TestUnreadableLimitsTurnsUploadsOff 는 못 읽는 LIMITS 가 기동 환경값으로 조용히 떨어지지 않고 새 올리기를 끄며(전체 0 · 까닭), 다시
// 저장하면 풀리는지 잰다.
func TestUnreadableLimitsTurnsUploadsOff(t *testing.T) {
	f := newAttFix(t, blob.DefaultLimits)
	adm := purgeAdmin(t, f)
	f.att.Close()
	if err := os.WriteFile(filepath.Join(f.dir, "LIMITS"), []byte("total=lots\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	a := f.svc.OpenAttachments(context.Background(), f.dir, blob.DefaultLimits)
	t.Cleanup(a.Close)
	st := a.LimitsState()
	if st.Err == "" || st.Effective.Total != 0 || st.Effective.Image != blob.DefaultLimits.Image {
		t.Fatalf("못 읽는 LIMITS 의 상태가 %+v 다 - 전체 0 · 종류는 환경값 · 까닭이 있어야 한다", st)
	}
	if h := a.Health(); h.Code != CodeAttachmentsOff {
		t.Fatalf("못 읽는 LIMITS 인데 health 가 %+v 다", h)
	}
	fixed := blob.DefaultLimits
	if err := a.SetLimits(adm, &fixed); err != nil {
		t.Fatal(err)
	}
	if st := a.LimitsState(); st.Err != "" || st.Effective != fixed || !a.Health().OK {
		t.Fatalf("다시 저장한 뒤 상태가 %+v · %+v 다", st, a.Health())
	}
}

// TestSetLimitsNeedsAnOpenStore 는 첨부 자리가 없는 서버에서 저장이 503 으로 거절되는지 잰다(볼륨 잠금을 쥔 서버만 쓴다).
func TestSetLimitsNeedsAnOpenStore(t *testing.T) {
	a := OffAttachments(nil)
	l := blob.DefaultLimits
	adm := as(auth.Principal{Kind: auth.KindWeb, AccountID: "adm", Role: auth.RoleAdmin, WebSession: "ws-adm"})
	if st, code := codeOf(a.SetLimits(adm, &l)); st != http.StatusServiceUnavailable || code != CodeAttachmentsOff {
		t.Fatalf("자리 없는 서버의 저장이 %d %s 다", st, code)
	}
	if a.LimitsState().Editable {
		t.Fatal("자리 없는 서버가 고칠 수 있다고 했다")
	}
}

// TestSetLimitsRechecksTheActorInTheWriteTx 는 상한 저장 · 되돌리기가 첨부 지우기와 같은 결로 주체를 두 번 재는지 잰다: 첫머리에서 관리자
// 화면 세션이 아니면 거절하고, 첫머리를 지난 뒤 세션이 끝났거나 강등됐으면 쓰기 Tx 의 재판정이 막아 파일 · 지금 값 · 감사 기록이 그대로다.
// 통과한 저장은 감사 기록(attachment.limits)을 하나씩 남긴다.
func TestSetLimitsRechecksTheActorInTheWriteTx(t *testing.T) {
	f := newAttFix(t, blob.DefaultLimits)
	adm := purgeAdmin(t, f)
	tight := blob.Limits{Image: 100, Video: 100, File: 100, Total: 1000}
	events := func() int {
		t.Helper()
		return countRows(t, f.st, `SELECT count(*) FROM event WHERE kind = $1`, store.EventAttachmentLimits)
	}
	limitsFile := filepath.Join(f.dir, "LIMITS")
	unchanged := func(what string, want blob.Limits, saved bool, n int) {
		t.Helper()
		_, err := os.Stat(limitsFile)
		if f.att.Limits() != want || f.att.LimitsState().Saved != saved || os.IsNotExist(err) == saved || events() != n {
			t.Fatalf("%s: 거절된 저장이 무언가를 바꿨다(상한 %+v · 파일 %v · 기록 %d)", what, f.att.Limits(), err, events())
		}
	}
	var refused *auth.ScreenRefusedError
	for name, p := range map[string]auth.Principal{
		"관리자 계정의 기기 토큰": {Kind: auth.KindDevice, AccountID: "adm", MachineID: "m-a", Role: auth.RoleAdmin},
		"관리자 아닌 화면 세션":  {Kind: auth.KindWeb, AccountID: "a", Role: auth.RoleMember, WebSession: "ws-a"},
		"공용 토큰":         {Kind: auth.KindShared, Role: auth.RoleAdmin},
	} {
		for _, l := range []*blob.Limits{&tight, nil} {
			if err := f.att.SetLimits(as(p), l); !errors.As(err, &refused) {
				t.Fatalf("%s(되돌리기 %v) = %v (거절)", name, l == nil, err)
			}
		}
		unchanged(name, blob.DefaultLimits, false, 0)
	}

	if err := f.att.SetLimits(adm, &tight); err != nil {
		t.Fatal(err)
	}
	unchanged("관리자 저장", tight, true, 1)

	// 첫머리의 주체(요청 때의 관리자)는 그대로인데 원장에서 강등됐다 - 저장도 되돌리기도 서지 않는다.
	rawExec(t, f.st, `UPDATE account SET role = 'member' WHERE id = 'adm'`)
	loose := blob.DefaultLimits
	for _, l := range []*blob.Limits{&loose, nil} {
		if err := f.att.SetLimits(adm, l); err == nil {
			t.Fatalf("강등된 관리자의 저장(되돌리기 %v)이 섰다", l == nil)
		}
	}
	unchanged("강등", tight, true, 1)

	// 역할은 돌려놓고 화면 세션을 끝낸다(로그아웃 · 철회) - 역시 서지 않는다.
	rawExec(t, f.st, `UPDATE account SET role = 'admin' WHERE id = 'adm'`, `DELETE FROM web_session WHERE id_hash = 'ws-adm'`)
	for _, l := range []*blob.Limits{&loose, nil} {
		if err := f.att.SetLimits(adm, l); err == nil {
			t.Fatalf("끝난 화면 세션의 저장(되돌리기 %v)이 섰다", l == nil)
		}
	}
	unchanged("끝난 세션", tight, true, 1)
}
