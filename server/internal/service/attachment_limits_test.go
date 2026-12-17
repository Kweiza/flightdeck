package service

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/kweiza/flightdeck/internal/blob"
)

// 관리 화면의 상한 저장(SetLimits)과 자리를 열 때의 LIMITS 읽기(loadLimits)를 실물 원장 · 실물 볼륨으로 잰다.

// TestSetLimitsAppliesNowAndSurvivesReopen 은 저장한 상한이 곧바로 올리기 판정에 쓰이고, 서버가 자리를 다시 열어도(재기동) 기동 환경보다
// 먼저이며, 되돌리기가 파일을 지우고 환경값으로 돌아가는지 잰다.
func TestSetLimitsAppliesNowAndSurvivesReopen(t *testing.T) {
	f := newAttFix(t, blob.DefaultLimits)
	tight := blob.Limits{Image: 100, Video: 100, File: 100, Total: 1000}
	if err := f.att.SetLimits(context.Background(), "admin", &tight); err != nil {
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
	if err := again.SetLimits(context.Background(), "admin", nil); err != nil {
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
	for _, bad := range []blob.Limits{{Image: 0, Video: 1, File: 1, Total: 1}, {Image: 1, Video: 1, File: 1, Total: -1}} {
		err := f.att.SetLimits(context.Background(), "admin", &bad)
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
	if err := a.SetLimits(context.Background(), "admin", &fixed); err != nil {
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
	if st, code := codeOf(a.SetLimits(context.Background(), "admin", &l)); st != http.StatusServiceUnavailable || code != CodeAttachmentsOff {
		t.Fatalf("자리 없는 서버의 저장이 %d %s 다", st, code)
	}
	if a.LimitsState().Editable {
		t.Fatal("자리 없는 서버가 고칠 수 있다고 했다")
	}
}
