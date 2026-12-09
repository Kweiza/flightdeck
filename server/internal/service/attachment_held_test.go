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
	"testing"

	"github.com/kweiza/flightdeck/internal/blob"
)

// TestOpenHoldsStoredSecretsBeforeServing 는 올리기 판정(blob.SecretHead)이 생기기 전에 저장된 키 파일을 잰다: 볼륨을 다시 연 서버는 그
// 바이트를 내놓기 전에 열람에서 빼서 HEAD · 내려받기가 404 이고, 같은 주체의 다시 올리기는 본문 안 읽는 200 이 아니라 본문을 읽어 422 다.
// 보통 바이트는 그대로 보인다. 훑기는 판마다 한 번이고, 도중에 끝나면(내려감) 볼륨을 내놓지 않고 표지도 안 적는다. 운영자 기록은 수뿐이다.
func TestOpenHoldsStoredSecretsBeforeServing(t *testing.T) {
	f := newAttFix(t, blob.DefaultLimits)
	ctx := context.Background()
	key := secretBody("-----BEGIN OPENSSH PRIVATE KEY-----\n", 3000)
	ksha := shaHex(key)
	// 판정이 생기기 전 저장 흉내: 행 + 바이트(Volume.Put 은 머리를 안 잰다) + 보이는 참조.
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
	// 판정 전의 볼륨에는 훑기 표지가 없다(새 볼륨은 빈 채로 훑고 표지를 적었다).
	if err := os.Remove(filepath.Join(f.dir, "SECRETSCAN")); err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}

	var logBuf bytes.Buffer
	f.svc.log = slog.New(slog.NewTextHandler(&logBuf, nil))
	reopen := func(ctx context.Context) *Attachments {
		a := newAttachments(f.svc, blob.DefaultLimits)
		a.dir, a.ledgerID = f.dir, f.att.ledgerID
		a.open(ctx)
		t.Cleanup(a.Close)
		return a
	}

	// 도중 종료: 끝난 문맥으로 연 볼륨은 내놓지 않고(상태 그대로) 잠금을 돌려주며, 아무것도 옮기지 않고 표지도 안 적는다.
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if a := reopen(cctx); a.vol != nil || a.code != CodeAttachmentsOff {
		t.Fatalf("끝난 문맥으로 연 볼륨이 나왔다: vol %v · code %s", a.vol != nil, a.code)
	}
	if !f.onDisk(ksha) {
		t.Fatal("끝난 훑기가 바이트를 옮겼다")
	}

	a := reopen(ctx)
	if _, err := a.current(); err != nil {
		t.Fatalf("다시 연 첨부 = %+v", a.Health())
	}
	line := logBuf.String()
	if strings.Count(line, "\n") != 1 || !strings.Contains(line, "level=WARN") || !strings.Contains(line, "held=1 scanned=2") ||
		strings.Contains(line, ksha[:12]) || strings.Contains(line, "PRIVATE") {
		t.Fatalf("운영자 기록 %q", line)
	}
	logBuf.Reset()

	nf := func(err error) bool {
		st, code := codeOf(err)
		return st == http.StatusNotFound && code == CodeNotFound
	}
	for _, p := range []string{"HEAD", "GET"} {
		var err error
		if p == "HEAD" {
			err = a.Head(as(attA), ksha)
		} else {
			_, err = a.Open(as(attB), ksha)
		}
		if !nf(err) {
			t.Errorf("빼낸 키 파일 %s = %v (404)", p, err)
		}
	}
	if strings.Contains(logBuf.String(), "자리에 없다") || strings.Contains(logBuf.String(), ksha) {
		t.Errorf("빼낸 바이트의 내려받기 기록 %q", logBuf.String())
	}
	// 같은 주체의 다시 올리기: 본문 안 읽는 200 이 아니라 머리를 읽어 422 다.
	cr := &countReader{r: bytes.NewReader(key)}
	if _, err := a.Upload(as(attA), ksha, int64(len(key)), cr); func() bool {
		st, code := codeOf(err)
		return st != http.StatusUnprocessableEntity || code != CodeSecretContent
	}() || cr.n == 0 {
		t.Fatalf("빼낸 바이트의 다시 올리기 = %v (읽은 %d 바이트, 422)", err, cr.n)
	}
	if f.onDisk(ksha) {
		t.Fatal("다시 올리기가 빼낸 바이트를 제자리에 되놓았다")
	}
	// 보통 바이트는 그대로.
	if err := a.Head(as(attA), psha); err != nil {
		t.Fatalf("보통 바이트 HEAD = %v", err)
	}
	o, err := a.Open(as(attB), psha)
	if err != nil {
		t.Fatalf("보통 바이트 열기 = %v", err)
	}
	got, _ := io.ReadAll(o.File)
	_ = o.File.Close()
	if !bytes.Equal(got, png) {
		t.Fatal("보통 바이트가 다르다")
	}
	a.Close()

	// 같은 판이면 다시 훑지 않는다(기록 없음).
	logBuf.Reset()
	if b := reopen(ctx); b.vol == nil || logBuf.Len() != 0 {
		t.Fatalf("세 번째 열기: vol %v · 기록 %q", b.vol != nil, logBuf.String())
	}
}
