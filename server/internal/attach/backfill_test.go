//go:build darwin || linux

package attach

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
)

// Backfill 은 경로 줄만 바꾼다: 허용 뿌리 안 파일은 att 줄로, 못 올린 경로 줄은 원문 그대로(못 올림 줄로 바꾸지 않는다), 받은 att ·
// 못 올림 줄은 엄격 꼴이 아니어도 손대지 않는다(Body 는 그것을 다시 짓는다).
func TestBackfillTouchesOnlyUploadedPathLines(t *testing.T) {
	r := newRig(t)
	img := png(120, 5)
	in := r.write(filepath.Join(r.root, "a.png"), img)
	out := r.write(filepath.Join(r.outside, "b.png"), png(90, 6))
	sha := strings.Repeat("e", 64)
	loose := "그림: att:sha256:" + sha + " /x/y/c.png"
	body := "앞\n그림: " + in + "\n그림: " + out + "\n" + loose + "\n끝"
	run := NewRun(r.env())
	defer run.Close()
	got := run.Backfill(context.Background(), body)
	want := "앞\n그림: att:sha256:" + hexSHA(img) + " a.png\n그림: " + out + "\n" + loose + "\n끝"
	if got != want {
		t.Fatalf("backfill 본문:\n%s\nwant:\n%s", got, want)
	}
	if es := run.Entries(); len(es) != 2 || es[0].Outcome == Failed || es[1].Outcome != Failed {
		t.Fatalf("결과 = %+v", es)
	}
	// 같은 받은 줄을 Body 는 엄격 꼴로 다시 짓는다(대조 - 위 단정이 갈래 차이를 잰다).
	run2 := NewRun(r.env())
	defer run2.Close()
	if b := run2.Body(context.Background(), loose, ""); b == loose {
		t.Fatalf("전제: Body 가 느슨한 받은 줄을 그대로 뒀다: %s", b)
	}
}

// Retryable 은 전송 · 서버 · 일시 사유만 참이다(backfill 의 비영 종료 갈래) - 허용 밖 · 파일 없음 · 거절 규칙 · 상한은 예상한 건너뜀이다.
func TestRetryableReasons(t *testing.T) {
	for _, r := range []string{ReasonAuth, ReasonQuota, ReasonUnreachable, ReasonOldServer, ReasonServerOff, ReasonBusy, ReasonTimeout,
		ReasonRateLimited, ReasonAccountOnly, ReasonRefused, ReasonChanged, ReasonNoCopy, ReasonCopyBudget, "서버 오류 500"} {
		if !KnownReason(r) || !Retryable(r) {
			t.Errorf("%q 는 다시 할 사유다", r)
		}
	}
	for _, r := range []string{ReasonOutside, ReasonMissing, ReasonHidden, ReasonSecret, ReasonSecretContent, ReasonExtension, ReasonSymlink, ReasonEmpty,
		ReasonUnreadable, ReasonOS, "상한 초과(그림 20 MiB)"} {
		if !KnownReason(r) || Retryable(r) {
			t.Errorf("%q 는 예상한 건너뜀이다", r)
		}
	}
}
