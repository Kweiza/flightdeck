package service

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/blob"
)

// heldFix 는 올리기 판정(blob.SecretHead)이 생기기 전에 저장된 키 파일 하나(ksha - 행 · 바이트 · 보이는 참조)와 보통 그림 하나(psha)를 둔
// 볼륨이다. 첫 서비스는 닫혔고 훑기 표지는 없다(판정 전 볼륨).
type heldFix struct {
	*attFix
	key, png   []byte
	ksha, psha string
	log        *bytes.Buffer
}

func newHeldFix(t *testing.T) *heldFix {
	t.Helper()
	f := newAttFix(t, blob.DefaultLimits)
	ctx := context.Background()
	key := secretBody("-----BEGIN OPENSSH PRIVATE KEY-----\n", 3000)
	ksha := shaHex(key)
	rawExec(t, f.st, `INSERT INTO attachment(sha256, uploaded_by, uploaded_machine, size, mime, created_at) VALUES ('`+ksha+
		`', 'a', 'm-a', 3000, 'application/octet-stream', '2026-01-01T00:00:00.000000Z')`)
	if err := f.att.vol.Put(ctx, ksha, bytes.NewReader(key), int64(len(key))); err != nil {
		t.Fatal(err)
	}
	f.refIn(t, attA, "k", ksha)
	png := pngOf(4000, 3)
	psha := shaHex(png)
	if _, err := f.upload(attA, png); err != nil {
		t.Fatal(err)
	}
	f.refIn(t, attA, "p", psha)
	if err := f.att.Head(as(attA), ksha); err != nil {
		t.Fatalf("훑기 전 HEAD = %v (흉내가 안 섰다)", err)
	}
	f.att.Close()
	h := &heldFix{attFix: f, key: key, png: png, ksha: ksha, psha: psha, log: &bytes.Buffer{}}
	h.dropMark(t)
	f.svc.log = slog.New(slog.NewTextHandler(h.log, nil))
	return h
}

// dropMark 는 훑기 표지를 지운다(판정 전 볼륨 · README 의 복원 절차).
func (h *heldFix) dropMark(t *testing.T) {
	t.Helper()
	if err := os.Remove(filepath.Join(h.dir, "SECRETSCAN")); err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
}

// fresh 는 같은 자리의 새 첨부 서비스다(열기 전). 닫기는 시험 끝에.
func (h *heldFix) fresh(t *testing.T) *Attachments {
	a := newAttachments(h.svc, blob.DefaultLimits)
	a.dir, a.ledgerID = h.dir, h.att.ledgerID
	t.Cleanup(a.Close)
	return a
}

func (h *heldFix) reopen(t *testing.T, ctx context.Context) *Attachments {
	a := h.fresh(t)
	a.open(ctx)
	return a
}

func notFound(err error) bool {
	st, code := codeOf(err)
	return st == http.StatusNotFound && code == CodeNotFound
}

// closedForKey 는 키 파일이 HEAD · 내려받기에서 404 이고 같은 주체의 다시 올리기가 본문을 읽어 422 인가다.
func (h *heldFix) closedForKey(t *testing.T, a *Attachments) {
	t.Helper()
	if err := a.Head(as(attA), h.ksha); !notFound(err) {
		t.Errorf("키 파일 HEAD = %v (404)", err)
	}
	if _, err := a.Open(as(attB), h.ksha); !notFound(err) {
		t.Errorf("키 파일 GET = %v (404)", err)
	}
	cr := &countReader{r: bytes.NewReader(h.key)}
	_, err := a.Upload(as(attA), h.ksha, int64(len(h.key)), cr)
	if st, code := codeOf(err); st != http.StatusUnprocessableEntity || code != CodeSecretContent || cr.n == 0 {
		t.Errorf("키 파일 다시 올리기 = %v (읽은 %d 바이트, 422)", err, cr.n)
	}
}

// TestOpenHoldsStoredSecretsBeforeServing 는 볼륨을 다시 연 서버가 저장된 키 파일을 내놓기 전에 열람에서 빼서 HEAD · 내려받기가 404 이고, 같은
// 주체의 다시 올리기는 본문 안 읽는 200 이 아니라 본문을 읽어 422 인 것, 보통 바이트는 그대로인 것, 판마다 한 번인 것, 도중 종료면 볼륨을
// 내놓지 않는 것, 백업을 되살리고 표지를 지우면(README 의 복원 절차) 다시 훑는 것을 잰다. 운영자 기록은 수뿐이다.
func TestOpenHoldsStoredSecretsBeforeServing(t *testing.T) {
	h := newHeldFix(t)
	ctx := context.Background()

	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if a := h.reopen(t, cctx); a.vol != nil || a.code != CodeAttachmentsOff {
		t.Fatalf("끝난 문맥으로 연 볼륨이 나왔다: vol %v · code %s", a.vol != nil, a.code)
	}
	if !h.onDisk(h.ksha) {
		t.Fatal("끝난 훑기가 바이트를 옮겼다")
	}

	a := h.reopen(t, ctx)
	if _, err := a.current(); err != nil {
		t.Fatalf("다시 연 첨부 = %+v", a.Health())
	}
	line := h.log.String()
	if strings.Count(line, "\n") != 1 || !strings.Contains(line, "level=WARN") || !strings.Contains(line, "held=1 scanned=2") ||
		strings.Contains(line, h.ksha[:12]) || strings.Contains(line, "PRIVATE") {
		t.Fatalf("운영자 기록 %q", line)
	}
	h.log.Reset()
	h.closedForKey(t, a)
	if got := h.log.String(); strings.Contains(got, "자리에 없다") || strings.Contains(got, h.ksha) || !strings.Contains(got, "sha="+h.ksha[:12]) {
		t.Errorf("빼낸 바이트의 내려받기 기록 %q (sha 앞 12자 INFO)", got)
	}
	if h.onDisk(h.ksha) {
		t.Fatal("다시 올리기가 빼낸 바이트를 제자리에 되놓았다")
	}
	if err := a.Head(as(attA), h.psha); err != nil {
		t.Fatalf("보통 바이트 HEAD = %v", err)
	}
	o, err := a.Open(as(attB), h.psha)
	if err != nil {
		t.Fatalf("보통 바이트 열기 = %v", err)
	}
	got, _ := io.ReadAll(o.File)
	_ = o.File.Close()
	if !bytes.Equal(got, h.png) {
		t.Fatal("보통 바이트가 다르다")
	}
	a.Close()

	// 같은 판이면 다시 훑지 않는다(기록 없음).
	h.log.Reset()
	if b := h.reopen(t, ctx); b.vol == nil || h.log.Len() != 0 {
		t.Fatalf("세 번째 열기: vol %v · 기록 %q", b.vol != nil, h.log.String())
	} else {
		b.Close()
	}

	// 격리 전 백업(sha256/ 사본)을 되살리고 README 대로 표지를 지우면 다시 훑어 뺀다.
	p := filepath.Join(h.dir, "sha256", h.ksha[:2], h.ksha[2:4], h.ksha)
	if err := os.WriteFile(p, h.key, 0o600); err != nil {
		t.Fatal(err)
	}
	h.dropMark(t)
	h.log.Reset()
	c := h.reopen(t, ctx)
	if !strings.Contains(h.log.String(), "held=1") {
		t.Fatalf("복원 뒤 다시 훑지 않았다: %q", h.log.String())
	}
	h.closedForKey(t, c)
}

// TestOpenDeniesSecretItCannotHold 는 비밀 꼴로 판정했는데 held/ 로 못 옮긴 키 파일(보관 자리가 디렉토리 - root 에서도 실패한다)이 그래도
// HEAD · 내려받기 404, 다시 올리기 422 이고, 파일마다 sha 앞 12자와 실패 종류가 WARN 으로 남는 것을 잰다.
func TestOpenDeniesSecretItCannotHold(t *testing.T) {
	h := newHeldFix(t)
	if err := os.MkdirAll(filepath.Join(h.dir, "held", h.ksha, "x"), 0o700); err != nil {
		t.Fatal(err)
	}
	a := h.reopen(t, context.Background())
	if _, err := a.current(); err != nil {
		t.Fatalf("다시 연 첨부 = %+v", a.Health())
	}
	line := h.log.String()
	if !strings.Contains(line, "sha="+h.ksha[:12]+" kind=이동") || strings.Contains(line, h.ksha) || strings.Contains(line, h.dir) {
		t.Fatalf("실패 기록 %q", line)
	}
	if !h.onDisk(h.ksha) {
		t.Fatal("못 옮겼다는데 제자리에 없다")
	}
	h.closedForKey(t, a)
	if err := a.Head(as(attA), h.psha); err != nil {
		t.Fatalf("보통 바이트 HEAD = %v", err)
	}
}

// TestOpenScanFailures 는 디렉토리를 못 읽은 훑기가 첨부를 attachment_store_io 로 멈추고(그때까지 뺀 수는 남긴다, 원문 경로는 없다), 표지만
// 못 적은 훑기는 볼륨을 내놓고 WARN 한 줄을 남기는 것을 잰다.
func TestOpenScanFailures(t *testing.T) {
	h := newHeldFix(t)
	a := h.fresh(t)
	a.scan = func(*blob.Volume, context.Context, func(string, blob.FailKind)) (blob.SecretScan, error) {
		return blob.SecretScan{Held: 2, Scanned: 5}, &blob.ScanError{Stage: "sha256 읽기", Err: &fs.PathError{Op: "open", Path: h.dir, Err: syscall.EIO}}
	}
	a.open(context.Background())
	if hl := a.Health(); hl.OK || hl.Code != blob.CodeIO {
		t.Fatalf("디렉토리 실패 건강 %+v", hl)
	}
	if err := a.Head(as(attA), h.psha); func() bool { st, _ := codeOf(err); return st != http.StatusServiceUnavailable }() {
		t.Fatalf("멈춘 HEAD = %v", err)
	}
	if line := h.log.String(); !strings.Contains(line, "held=2") || !strings.Contains(line, "sha256 읽기") || strings.Contains(line, h.dir) {
		t.Fatalf("디렉토리 실패 기록 %q", line)
	}
	a.Close()

	h.log.Reset()
	b := h.fresh(t)
	b.scan = func(*blob.Volume, context.Context, func(string, blob.FailKind)) (blob.SecretScan, error) {
		return blob.SecretScan{Scanned: 2, MarkErr: syscall.ENOSPC}, nil
	}
	b.open(context.Background())
	if _, err := b.current(); err != nil {
		t.Fatalf("표지만 실패한 첨부가 멈췄다: %+v", b.Health())
	}
	if line := h.log.String(); !strings.Contains(line, "level=WARN") || !strings.Contains(line, "표지를 못 적었다") {
		t.Fatalf("표지 실패 기록 %q", line)
	}
}

// TestAwaitVolumeScansBeforeServing 은 잠김으로 못 연 서버가 다시 잡는 길(awaitVolume)에서 훑는 동안 요청이 503 이고(볼륨을 아직 안
// 내놓았다), 훑기가 끝난 뒤에야 열리며 키 파일은 이미 빠져 있는 것을 잰다.
func TestAwaitVolumeScansBeforeServing(t *testing.T) {
	h := newHeldFix(t)
	other, err := blob.OpenVolume(h.dir, h.att.ledgerID, func() (bool, error) { return true, nil })
	if err != nil {
		t.Fatal(err)
	}
	a := h.fresh(t)
	a.lockRetry = 10 * time.Millisecond
	a.open(context.Background())
	if a.code != blob.CodeLocked {
		other.Close()
		t.Fatalf("잠김 = %s", a.code)
	}
	reached, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	a.seam = onAt(seamBeforePublish, func(string) { once.Do(func() { close(reached) }); <-release })
	done := make(chan bool)
	go func() { done <- a.awaitVolume(context.Background()) }()
	other.Close()
	select {
	case <-reached:
	case <-time.After(10 * time.Second):
		t.Fatal("다시 잡기가 훑기에 닿지 않았다")
	}
	for _, err := range []error{a.Head(as(attA), h.ksha), a.Head(as(attA), h.psha)} {
		if st, code := codeOf(err); st != http.StatusServiceUnavailable || code != CodeStoreUnavailable {
			t.Errorf("훑는 동안 HEAD = %v (503)", err)
		}
	}
	close(release)
	if !<-done {
		t.Fatal("다시 잡기가 볼륨을 못 열었다")
	}
	h.closedForKey(t, a)
	if err := a.Head(as(attA), h.psha); err != nil {
		t.Fatalf("보통 바이트 HEAD = %v", err)
	}
}
