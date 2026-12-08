package service

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/blob"
	"github.com/kweiza/flightdeck/internal/ledgermark"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/store"
)

// 첨부의 경합 · 정리 · 잠금 순서를 잰다(리뷰 처방). 맞추기는 시간 대기가 아니라 끼움(seam)과 잠금 추적(keyedLock.trace)으로 한다.

// revoke 는 기기 m 을 철회한다.
func (f *attFix) revoke(t *testing.T, machine string) {
	t.Helper()
	rawExec(t, f.st, `UPDATE machine SET revoked_at = '2026-01-02T00:00:00.000000Z' WHERE id = '`+machine+`'`)
}

// orphanCount 는 격리본 수다.
func (f *attFix) orphanCount(t *testing.T) int {
	t.Helper()
	ents, err := os.ReadDir(filepath.Join(f.dir, "orphan"))
	if err != nil {
		t.Fatal(err)
	}
	return len(ents)
}

// expire 는 올린 바이트(참조 없음)를 지우기 쓸기의 만료 대상으로 만든다: 짚음이 지나 표시가 서고, 그 뒤 보존 기간이 지난다.
func (f *attFix) expire(t *testing.T) {
	t.Helper()
	f.advance(2 * time.Hour)
	if _, err := f.att.SweepOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	f.advance(AttachUnrefHold + time.Hour)
}

// lockTrace 는 sha 의 잠금 사건(ev)이 오면 ch 로 한 번 알린다.
func (f *attFix) lockTrace(sha, ev string) <-chan struct{} {
	ch := make(chan struct{}, 1)
	f.att.locks.trace = func(e, key string) {
		if e == ev && key == sha {
			select {
			case ch <- struct{}{}:
			default:
			}
		}
	}
	return ch
}

// P1: 격리 7일 안에 같은 바이트를 다시 올렸는데 행 Tx 가 롤백되면(기기 철회) 격리본은 그대로 복구본으로 남고, 이 요청이 새로 만든 제자리
// 파일만 지운다.
func TestUploadRollbackKeepsQuarantinedCopy(t *testing.T) {
	f := newAttFix(t, blob.DefaultLimits)
	body := pngOf(1500, 2)
	sha := shaHex(body)
	vol, _ := f.att.current()
	if err := vol.Put(context.Background(), sha, bytes.NewReader(body), int64(len(body))); err != nil {
		t.Fatal(err)
	}
	if err := vol.Quarantine(sha, f.clock.Load().Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	f.att.seam = onAt(seamAfterPut, func(string) { f.revoke(t, "m-a") })
	if _, err := f.upload(attA, body); !errors.Is(err, auth.ErrActorGone) {
		t.Fatalf("철회 뒤 = %v", err)
	}
	if f.orphanCount(t) != 1 {
		t.Fatal("롤백된 올리기가 격리본(복구본)을 지웠다")
	}
	if f.onDisk(sha) || f.rows(t, sha) != 0 {
		t.Fatal("롤백된 올리기가 새로 만든 제자리 파일 · 행이 남았다")
	}
	// 행이 다시 생기면(옛 덤프를 되살림) 같은 날의 다음 쓸기가 격리본을 되돌린다(제자리 훑기만 하루 한 번이다).
	if _, err := f.att.SweepOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := f.st.Tx(as(attB), func(x *store.Tx) error {
		_, err := x.PutAttachment(store.AttachmentRow{SHA: sha, Size: int64(len(body)), Mime: "image/png"}, 0, 1<<30)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if rep, err := f.att.SweepOnce(context.Background()); err != nil || rep.Restored != 1 || !f.onDisk(sha) {
		t.Fatalf("격리본 되돌리기 %+v %v", rep, err)
	}
}

// P1: 아직 격리 안 된 고아(행 없는 제자리 바이트)를 같은 바이트로 덮은 올리기가 롤백되면 그 고아를 지우지 않는다 - 쓸기가 처음 본 때부터
// 격리해 보존 기간을 지킨다. 행 커밋이 확정된 올리기만 격리본을 버린다.
func TestUploadRollbackKeepsPreexistingOrphan(t *testing.T) {
	f := newAttFix(t, blob.DefaultLimits)
	body := pngOf(1500, 3)
	sha := shaHex(body)
	vol, _ := f.att.current()
	if err := vol.Put(context.Background(), sha, bytes.NewReader(body), int64(len(body))); err != nil {
		t.Fatal(err)
	}
	f.att.seam = onAt(seamAfterPut, func(string) { f.revoke(t, "m-a") })
	if _, err := f.upload(attA, body); !errors.Is(err, auth.ErrActorGone) {
		t.Fatalf("철회 뒤 = %v", err)
	}
	if !f.onDisk(sha) {
		t.Fatal("롤백된 올리기가 이미 있던 고아 바이트를 지웠다")
	}
	f.att.seam = nil
	if err := vol.Quarantine(sha, *f.clock.Load()); err != nil {
		t.Fatal(err)
	}
	if _, err := f.upload(attB, body); err != nil {
		t.Fatal(err)
	}
	if f.orphanCount(t) != 0 || !f.onDisk(sha) {
		t.Fatalf("커밋된 올리기 뒤 격리본 %d · 제자리 %v", f.orphanCount(t), f.onDisk(sha))
	}
}

// P2: 드레인 뒤 새 올리기는 본문을 안 읽고 503 attachment_draining 이다(이미 올린 바이트의 빠른 200 도 아니다).
func TestDrainRefusesNewUploads(t *testing.T) {
	f := newAttFix(t, blob.DefaultLimits)
	body := pngOf(1200, 4)
	if _, err := f.upload(attA, body); err != nil {
		t.Fatal(err)
	}
	f.att.Drain()
	for _, p := range []auth.Principal{attA, attB} {
		r := &failReader{}
		_, err := f.att.Upload(as(p), shaHex(body), int64(len(body)), r)
		if st, code := codeOf(err); st != http.StatusServiceUnavailable || code != CodeDraining || r.n.Load() != 0 {
			t.Fatalf("드레인 뒤 %s 의 올리기 = %v (읽음 %d)", p.AccountID, err, r.n.Load())
		}
	}
	if rep, err := f.att.SweepOnce(context.Background()); err != nil || rep != (SweepReport{}) {
		t.Fatalf("드레인 뒤 쓸기 = %+v %v", rep, err)
	}
}

// volumeHeld 는 dir 의 볼륨 잠금을 누가 쥐고 있는가다(같은 원장으로 열어 본다 - 열리면 곧바로 닫는다).
func volumeHeld(t *testing.T, f *attFix) bool {
	t.Helper()
	id, err := f.st.LedgerID(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	v, err := blob.OpenVolume(f.dir, id, func() (bool, error) { return true, nil })
	if err == nil {
		v.Close()
		return false
	}
	var oe *blob.OpenError
	if errors.As(err, &oe) && oe.Code == blob.CodeLocked {
		return true
	}
	t.Fatalf("볼륨 열기 = %v", err)
	return false
}

// P2: Close 는 진행 중인 올리기의 행 커밋 · 파일 정리가 끝난 뒤에만 볼륨 잠금을 푼다 - 그 전에 풀면 다음 서버가 같은 자리를 열어 아직 도는
// 옛 올리기와 섞인다.
func TestCloseWaitsForInflightUpload(t *testing.T) {
	f := newAttFix(t, blob.DefaultLimits)
	body := pngOf(3000, 5)
	hold, release := make(chan struct{}), make(chan struct{})
	f.att.seam = onAt(seamAfterPut, func(string) { close(hold); <-release })
	upErr := make(chan error, 1)
	go func() { _, err := f.upload(attA, body); upErr <- err }()
	<-hold
	closed := make(chan struct{})
	go func() { f.att.Close(); close(closed) }()
	select {
	case <-closed:
		t.Fatal("Close 가 진행 중인 올리기를 안 기다리고 돌아왔다")
	case <-time.After(300 * time.Millisecond):
	}
	if !volumeHeld(t, f) {
		t.Fatal("진행 중인 올리기가 있는데 볼륨 잠금을 풀었다")
	}
	close(release)
	if err := <-upErr; err != nil {
		t.Fatalf("진행 중이던 올리기 = %v", err)
	}
	<-closed
	if f.rows(t, shaHex(body)) != 1 || !f.onDisk(shaHex(body)) {
		t.Fatal("진행 중이던 올리기의 행 · 바이트가 안 섰다")
	}
	if volumeHeld(t, f) {
		t.Fatal("일이 다 끝났는데 볼륨 잠금을 안 풀었다")
	}
}

// P2: Close 는 진행 중인 쓸기(행 지우기 → 바이트 지우기)도 기다린다.
func TestCloseWaitsForInflightSweep(t *testing.T) {
	f := newAttFix(t, blob.DefaultLimits)
	body := pngOf(1000, 6)
	if _, err := f.upload(attA, body); err != nil {
		t.Fatal(err)
	}
	f.expire(t)
	hold, release := make(chan struct{}), make(chan struct{})
	f.att.seam = onAt(seamBeforeSweepDelete, func(string) { close(hold); <-release })
	swept := make(chan SweepReport, 1)
	go func() { rep, _ := f.att.SweepOnce(context.Background()); swept <- rep }()
	<-hold
	closed := make(chan struct{})
	go func() { f.att.Close(); close(closed) }()
	select {
	case <-closed:
		t.Fatal("Close 가 진행 중인 쓸기를 안 기다렸다")
	case <-time.After(300 * time.Millisecond):
	}
	if !volumeHeld(t, f) {
		t.Fatal("진행 중인 쓸기가 있는데 볼륨 잠금을 풀었다")
	}
	close(release)
	if rep := <-swept; rep.Deleted != 1 {
		t.Fatalf("쓸기 %+v", rep)
	}
	<-closed
}

// P2: 진행 중인 일이 기다림 상한 안에 안 끝나면 Close 는 볼륨 잠금을 쥔 채 돌아온다(프로세스 종료가 푼다) - 다음 서버가 반쯤 끝난 올리기와
// 같은 자리를 쓰지 않게. 일이 끝난 뒤 다시 부른 Close 가 푼다.
func TestCloseTimeoutKeepsTheLock(t *testing.T) {
	f := newAttFix(t, blob.DefaultLimits)
	body := pngOf(2000, 10)
	hold, release := make(chan struct{}), make(chan struct{})
	f.att.seam = onAt(seamAfterPut, func(string) { close(hold); <-release })
	upErr := make(chan error, 1)
	go func() { _, err := f.upload(attA, body); upErr <- err }()
	<-hold
	f.att.closeWait = 50 * time.Millisecond
	f.att.Close()
	if !volumeHeld(t, f) {
		t.Fatal("기다림 상한을 넘긴 Close 가 진행 중인 올리기를 두고 볼륨 잠금을 풀었다")
	}
	close(release)
	if err := <-upErr; err != nil {
		t.Fatalf("진행 중이던 올리기 = %v", err)
	}
	f.att.Close()
	if volumeHeld(t, f) {
		t.Fatal("일이 끝난 뒤 다시 부른 Close 가 볼륨 잠금을 안 풀었다")
	}
}

// P2: 볼륨 잠금을 남이 쥐어 못 연 서버(attachment_store_locked)는 주기적으로 다시 잡는다 - 옛 서버가 내려가면 재기동 없이 첨부가 켜진다.
// 그동안 본문의 att: 줄은 참조가 안 되고(store_unavailable), 복구 길은 503 이다.
func TestLockedVolumeIsRetaken(t *testing.T) {
	f := newAttFix(t, blob.DefaultLimits)
	body := pngOf(800, 7)
	if _, err := f.upload(attA, body); err != nil {
		t.Fatal(err)
	}
	second := f.svc.OpenAttachments(context.Background(), f.dir, blob.DefaultLimits)
	if h := second.Health(); h.OK || h.Code != blob.CodeLocked {
		t.Fatalf("둘째 열기 %+v", h)
	}
	ctx := as(attA)
	rctx, rep := store.WithAttachmentReport(ctx)
	if err := f.st.AddItem(rctx, model.Item{Project: "p", ID: "while-locked", Title: "t", Body: "그림: att:sha256:" + shaHex(body), Paths: []string{"x/"}}); err != nil {
		t.Fatal(err)
	}
	if _, _, refused := rep.Snapshot(); len(refused) != 1 || refused[0].Code != store.RefStoreUnavailable {
		t.Fatalf("멈춘 동안 참조 결과 %+v", refused)
	}
	if st, code := codeOf(func() error {
		_, err := second.Refill(ctx, RefillRequest{Project: "p", ItemID: "while-locked"})
		return err
	}()); st != http.StatusServiceUnavailable || code != CodeStoreUnavailable {
		t.Fatalf("멈춘 동안 다시 채우기 = %d %s", st, code)
	}
	second.lockRetry = 20 * time.Millisecond
	runCtx, stop := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); second.RunSweeper(runCtx, time.Hour, time.Hour) }()
	t.Cleanup(func() { stop(); <-done; second.Close() })
	f.att.Close()
	deadline := time.Now().Add(5 * time.Second)
	for !second.Health().OK {
		if time.Now().After(deadline) {
			t.Fatalf("옛 볼륨을 닫았는데 다시 못 잡았다: %+v", second.Health())
		}
		time.Sleep(10 * time.Millisecond)
	}
	if res, err := second.Refill(ctx, RefillRequest{Project: "p", ItemID: "while-locked"}); err != nil || res.Added != 1 {
		t.Fatalf("다시 잡은 뒤 다시 채우기 = %+v %v", res, err)
	}
}

// P9: 다른 원장의 표지로 멈춘 서버는 본문을 보존하되 참조는 거절 결과(store_unavailable)로 내고, 복구 길은 503 이다 - 읽을 수 없는 첨부를
// 더 잇지 않는다.
func TestStoppedVolumeRefusesRefs(t *testing.T) {
	f := newAttFix(t, blob.DefaultLimits)
	body := pngOf(900, 8)
	if _, err := f.upload(attA, body); err != nil {
		t.Fatal(err)
	}
	f.att.Close()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, ledgermark.File), []byte("other-ledger\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	stopped := f.svc.OpenAttachments(context.Background(), dir, blob.DefaultLimits)
	t.Cleanup(stopped.Close)
	if h := stopped.Health(); h.Code != blob.CodeMismatch {
		t.Fatalf("멈춤 %+v", h)
	}
	rctx, rep := store.WithAttachmentReport(as(attA))
	if err := f.st.AddItem(rctx, model.Item{Project: "p", ID: "kept", Title: "t", Body: "그림: att:sha256:" + shaHex(body), Paths: []string{"x/"}}); err != nil {
		t.Fatalf("본문 쓰기가 멈춘 첨부 때문에 섰다: %v", err)
	}
	if _, added, refused := rep.Snapshot(); added != 0 || len(refused) != 1 || refused[0].Code != store.RefStoreUnavailable {
		t.Fatalf("멈춘 자리의 참조 결과 added=%d %+v", added, refused)
	}
	if n := countRows(t, f.st, `SELECT count(*) FROM attachment_ref`); n != 0 {
		t.Fatalf("멈춘 자리에서 참조 %d 행", n)
	}
	var ae *AttachmentError
	_, err := stopped.Refill(as(attA), RefillRequest{Project: "p", ItemID: "kept"})
	if !errors.As(err, &ae) || ae.Status != http.StatusServiceUnavailable || ae.Code != CodeStoreUnavailable || ae.Reason != blob.CodeMismatch {
		t.Fatalf("멈춘 자리의 다시 채우기 = %v", err)
	}
}

// P6: HEAD 의 사실 읽기 · 짚음과 쓸기의 짚음 재검사 · 지우기가 같은 sha 잠금 아래다 - 「HEAD 200 을 낸 바이트를 곧바로 지우기」가 없다.
//   - 쓸기가 짚음을 다시 본 뒤 · 행을 지우기 전에 온 HEAD 는 잠금을 기다리고, 지운 뒤 404 를 본다.
//   - 쓸기가 sha 를 잡기 직전에 끝난 HEAD 200 은, 쓸기가 잠금 안에서 그 짚음을 보고 건너뛴다.
func TestHeadAndSweepShareTheSHALock(t *testing.T) {
	t.Run("지우는 중의 HEAD 는 기다렸다 404", func(t *testing.T) {
		f := newAttFix(t, blob.DefaultLimits)
		body := pngOf(1000, 9)
		sha := shaHex(body)
		if _, err := f.upload(attA, body); err != nil {
			t.Fatal(err)
		}
		f.expire(t)
		waiting := f.lockTrace(sha, "wait")
		headErr := make(chan error, 1)
		f.att.seam = onAt(seamBeforeSweepDelete, func(string) {
			go func() { headErr <- f.att.Head(as(attA), sha) }()
			select {
			case <-waiting: // 고친 길: HEAD 가 잠금을 기다린다
			case err := <-headErr: // 잠금 없는 HEAD: 지우기 전에 끝났다
				headErr <- err
			}
		})
		rep, err := f.att.SweepOnce(context.Background())
		if err != nil || rep.Deleted != 1 {
			t.Fatalf("쓸기 %+v %v", rep, err)
		}
		err = <-headErr
		if st, _ := codeOf(err); err == nil || st != http.StatusNotFound {
			t.Fatalf("지우는 중에 온 HEAD = %v - 200 을 낸 바이트가 지워졌다(바이트 %v)", err, f.onDisk(sha))
		}
	})
	t.Run("잡기 직전의 HEAD 200 은 지킨다", func(t *testing.T) {
		f := newAttFix(t, blob.DefaultLimits)
		body := pngOf(1000, 10)
		sha := shaHex(body)
		if _, err := f.upload(attA, body); err != nil {
			t.Fatal(err)
		}
		f.expire(t)
		var headErr error
		var once atomic.Bool
		f.att.locks.trace = func(ev, key string) {
			if ev == "try" && key == sha && once.CompareAndSwap(false, true) {
				headErr = f.att.Head(as(attA), sha)
			}
		}
		if _, err := f.att.SweepOnce(context.Background()); err != nil {
			t.Fatal(err)
		}
		if !once.Load() || headErr != nil {
			t.Fatalf("전제: 쓸기가 잡기 직전의 HEAD = %v (불림 %v)", headErr, once.Load())
		}
		if !f.onDisk(sha) || f.rows(t, sha) != 1 {
			t.Fatal("HEAD 200 을 낸 바이트를 같은 회차에 지웠다")
		}
	})
}

// P8: 예약은 행 커밋과 같은 잠금 안에서 돌려준다 - 커밋 뒤 · 응답 앞의 올리기가 쥔 예약을 다음 올리기가 쓴 양과 함께 두 번 세지 않는다. 두
// 파일의 합이 상한과 같으면 둘 다 선다.
func TestUploadReservationEndsAtCommit(t *testing.T) {
	f := newAttFix(t, blob.Limits{Image: 1000, Video: 1000, File: 1000, Total: 1000})
	one, two := pngOf(600, 1), pngOf(400, 2)
	hold, release := make(chan struct{}), make(chan struct{})
	f.att.seam = onAt(seamAfterSettle, func(sha string) {
		if sha == shaHex(one) {
			close(hold)
			<-release
		}
	})
	firstErr := make(chan error, 1)
	go func() { _, err := f.upload(attA, one); firstErr <- err }()
	<-hold
	_, err := f.upload(attB, two)
	close(release)
	if ferr := <-firstErr; ferr != nil || err != nil {
		t.Fatalf("합이 상한과 같은 두 올리기 = %v · %v", ferr, err)
	}
	if used, _ := f.st.AttachmentUsed(context.Background()); used != 1000 || f.att.reserved != 0 {
		t.Fatalf("쓴 양 %d · 예약 %d", used, f.att.reserved)
	}
}

// P8: 꽉 찬 서버에서도 올린 사람은 잃은 제 바이트를 메운다(그 행이 쓴 양에 이미 들었다 - 순증가 0). 남의 행만 있는 sha 에는 예외가 없다
// (남의 바이트 존재를 안 알린다).
func TestOwnLostBytesRefillOnFullQuota(t *testing.T) {
	f := newAttFix(t, blob.Limits{Image: 1000, Video: 1000, File: 1000, Total: 1000})
	body := pngOf(1000, 3)
	sha := shaHex(body)
	if _, err := f.upload(attA, body); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(f.dir, "sha256", sha[:2], sha[2:4], sha)); err != nil {
		t.Fatal(err)
	}
	r := &failReader{}
	_, err := f.att.Upload(as(attB), sha, int64(len(body)), r)
	if st, code := codeOf(err); st != http.StatusInsufficientStorage || code != CodeQuota || r.n.Load() != 0 {
		t.Fatalf("남의 sha 를 꽉 찬 서버에 = %v (읽음 %d)", err, r.n.Load())
	}
	res, err := f.upload(attA, body)
	if err != nil || !res.Stored || !f.onDisk(sha) {
		t.Fatalf("꽉 찬 서버에서 제 잃은 바이트 메우기 = %+v %v", res, err)
	}
	if used, _ := f.st.AttachmentUsed(context.Background()); used != 1000 || f.att.reserved != 0 {
		t.Fatalf("쓴 양 %d · 예약 %d", used, f.att.reserved)
	}
}

// P16: 다른 주체가 같은 sha 를 동시에 올리고 먼저 온 쪽이 철회되면, 뒤 올리기는 sha 잠금을 기다렸다 제 바이트 · 행을 세운다 - 먼저 온 쪽의
// 정리가 뒤 올리기의 바이트를 지우고 행만 남기지 않는다.
func TestSameSHARaceKeepsSurvivorBytes(t *testing.T) {
	f := newAttFix(t, blob.DefaultLimits)
	body := pngOf(2500, 11)
	sha := shaHex(body)
	waiting := f.lockTrace(sha, "wait")
	bPlaced, aDone := make(chan struct{}), make(chan struct{})
	bErr := make(chan error, 1)
	var calls atomic.Int32
	f.att.seam = onAt(seamAfterPut, func(string) {
		switch calls.Add(1) {
		case 1: // A: B 를 띄우고, B 가 잠금을 기다리기 시작했거나(고친 길) 제 바이트를 놓았으면(잠금이 없는 길) A 를 철회한다.
			go func() { _, err := f.upload(attB, body); bErr <- err }()
			select {
			case <-waiting:
			case <-bPlaced:
			}
			f.revoke(t, "m-a")
		case 2: // B: A 가 끝난 뒤에 행을 쓴다.
			close(bPlaced)
			<-aDone
		}
	})
	_, aErr := f.upload(attA, body)
	close(aDone)
	if !errors.Is(aErr, auth.ErrActorGone) {
		t.Fatalf("철회된 A = %v", aErr)
	}
	if err := <-bErr; err != nil {
		t.Fatalf("B = %v", err)
	}
	if f.rows(t, sha) != 1 || !f.onDisk(sha) {
		t.Fatalf("B 의 행 %d · 바이트 %v - 행만 있고 바이트가 없다", f.rows(t, sha), f.onDisk(sha))
	}
}

// P16: 올리기가 sha 잠금을 쥔 동안(바이트가 선 뒤 · 행 Tx 앞) 쓸기는 그 sha 를 건너뛴다 - 만료된 옛 행을 지우며 방금 놓인 바이트를 지우지 않는다.
func TestSweepSkipsSHAHeldByUpload(t *testing.T) {
	f := newAttFix(t, blob.DefaultLimits)
	body := pngOf(1700, 12)
	sha := shaHex(body)
	if _, err := f.upload(attA, body); err != nil {
		t.Fatal(err)
	}
	f.expire(t)
	var rep SweepReport
	var serr error
	f.att.seam = onAt(seamAfterPut, func(string) { rep, serr = f.att.SweepOnce(context.Background()) })
	if _, err := f.upload(attB, body); err != nil {
		t.Fatal(err)
	}
	if serr != nil || rep.Deleted != 0 {
		t.Fatalf("올리기가 쥔 sha 를 쓸었다 %+v %v", rep, serr)
	}
	if !f.onDisk(sha) || f.rows(t, sha) != 2 {
		t.Fatalf("바이트 %v · 행 %d", f.onDisk(sha), f.rows(t, sha))
	}
}

// P16: 같은 sha 의 앞 일을 lockWait 넘게 기다리면 503 attachment_busy · Retry-After 다(본문을 안 읽는다). HEAD 도 같은 잠금이다.
func TestSHALockWaitTimesOut(t *testing.T) {
	f := newAttFix(t, blob.DefaultLimits)
	body := pngOf(600, 13)
	sha := shaHex(body)
	if _, err := f.upload(attA, body); err != nil {
		t.Fatal(err)
	}
	f.att.lockWait = 50 * time.Millisecond
	unlock, err := f.att.locks.Lock(context.Background(), sha)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	type out struct {
		err error
		n   int64
	}
	got := make(chan out, 2)
	go func() {
		r := &failReader{}
		_, err := f.att.Upload(as(attB), sha, int64(len(body)), r)
		got <- out{err, r.n.Load()}
	}()
	go func() { got <- out{f.att.Head(as(attA), sha), 0} }()
	for i := 0; i < 2; i++ {
		select {
		case o := <-got:
			var ae *AttachmentError
			if !errors.As(o.err, &ae) || ae.Status != http.StatusServiceUnavailable || ae.Code != CodeBusy || ae.RetryAfter != 5 || o.n != 0 {
				t.Fatalf("잠금 대기 초과 = %v (읽음 %d)", o.err, o.n)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("잠금 대기가 상한에서 안 끊겼다")
		}
	}
}
