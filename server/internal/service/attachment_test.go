package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"
	"unicode/utf16"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/blob"
	"github.com/kweiza/flightdeck/internal/ledgermark"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/store"
)

// 첨부 서비스(올리기 · 묻기 · 열기 · 쓸기)를 실물 원장 · 실물 볼륨으로 잰다. 끼움은 실물로 만들기 어려운 것(바이트가 선 뒤 · 행 Tx 앞의
// 틈 - afterPut, 커밋 결과 불명 - store.SetCommitFault)에만 쓴다.

var (
	attA = auth.Principal{Kind: auth.KindDevice, AccountID: "a", MachineID: "m-a"}
	attB = auth.Principal{Kind: auth.KindDevice, AccountID: "b", MachineID: "m-b"}
)

type attFix struct {
	svc   *Service
	st    *store.Store
	att   *Attachments
	dir   string
	clock *atomic.Pointer[time.Time]
}

// pngOf 는 PNG 서명으로 시작하는 n 바이트 본문이다(종류 그림).
func pngOf(n int, fill byte) []byte {
	b := bytes.Repeat([]byte{fill}, n)
	copy(b, "\x89PNG\r\n\x1a\n")
	return b
}

func shaHex(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

func newAttFix(t *testing.T, lim blob.Limits) *attFix {
	t.Helper()
	clock := &atomic.Pointer[time.Time]{}
	now := time.Now().UTC()
	clock.Store(&now)
	svc, st := newSvc(t, WithClock(func() time.Time { return *clock.Load() }))
	at := "'2026-01-01T00:00:00.000000Z'"
	rawExec(t, st,
		`INSERT INTO project(id, path, created_at) VALUES ('p', '/repo/p', `+at+`)`,
		`INSERT INTO account(id, login, display_name, role, created_at) VALUES ('a', 'a', 'a', 'member', `+at+`)`,
		`INSERT INTO account(id, login, display_name, role, created_at) VALUES ('b', 'b', 'b', 'member', `+at+`)`,
		`INSERT INTO machine(id, hostname, first_seen, last_seen, account_id, name, token_hash) VALUES ('m-a', 'm-a', `+at+`, `+at+`, 'a', 'm-a', 'h-a')`,
		`INSERT INTO machine(id, hostname, first_seen, last_seen, account_id, name, token_hash) VALUES ('m-b', 'm-b', `+at+`, `+at+`, 'b', 'm-b', 'h-b')`)
	dir := t.TempDir()
	att := svc.OpenAttachments(context.Background(), dir, lim)
	if _, err := att.current(); err != nil {
		t.Fatalf("첨부를 못 열었다: %+v", att.Health())
	}
	t.Cleanup(att.Close)
	return &attFix{svc: svc, st: st, att: att, dir: dir, clock: clock}
}

func (f *attFix) advance(d time.Duration) {
	n := f.clock.Load().Add(d)
	f.clock.Store(&n)
}

func as(p auth.Principal) context.Context { return auth.WithPrincipal(context.Background(), p) }

func (f *attFix) upload(p auth.Principal, body []byte) (UploadResult, error) {
	return f.att.Upload(as(p), shaHex(body), int64(len(body)), bytes.NewReader(body))
}

func (f *attFix) rows(t *testing.T, sha string) int {
	t.Helper()
	return countRows(t, f.st, `SELECT count(*) FROM attachment WHERE sha256 = $1`, sha)
}

func (f *attFix) onDisk(sha string) bool {
	_, err := os.Stat(filepath.Join(f.dir, "sha256", sha[:2], sha[2:4], sha))
	return err == nil
}

func (f *attFix) tmpCount(t *testing.T) int {
	t.Helper()
	ents, err := os.ReadDir(filepath.Join(f.dir, "tmp"))
	if err != nil {
		t.Fatal(err)
	}
	return len(ents)
}

func codeOf(err error) (int, string) {
	var ae *AttachmentError
	if errors.As(err, &ae) {
		return ae.Status, ae.Code
	}
	return 0, ""
}

// refIn 은 p 로 본문에 그 sha 를 인용한 카드를 만든다.
func (f *attFix) refIn(t *testing.T, p auth.Principal, id, sha string) {
	t.Helper()
	if err := f.st.AddItem(as(p), model.Item{Project: "p", ID: id, Title: id, Body: "그림: att:sha256:" + sha, Paths: []string{"x/"}}); err != nil {
		t.Fatal(err)
	}
}

// failReader 는 읽히면 시험을 세운다(본문을 안 읽어야 하는 갈래).
type failReader struct{ n atomic.Int64 }

func (r *failReader) Read(p []byte) (int, error) {
	r.n.Add(int64(len(p)))
	return 0, errors.New("본문을 읽었다")
}

func TestUploadStoresOnceAndSecondUploadReadsNothing(t *testing.T) {
	f := newAttFix(t, blob.DefaultLimits)
	body := pngOf(5000, 7)
	sha := shaHex(body)
	res, err := f.upload(attA, body)
	if err != nil || !res.Stored || res.Size != 5000 || res.Mime != "image/png" || res.Class != blob.ClassImage {
		t.Fatalf("첫 올리기 = %+v %v", res, err)
	}
	if !f.onDisk(sha) || f.rows(t, sha) != 1 || f.tmpCount(t) != 0 {
		t.Fatalf("자리 %v · 행 %d · tmp %d", f.onDisk(sha), f.rows(t, sha), f.tmpCount(t))
	}
	// 같은 주체의 둘째 올리기: 본문을 한 바이트도 안 읽고 200(Stored 거짓).
	r := &failReader{}
	res, err = f.att.Upload(as(attA), sha, int64(len(body)), r)
	if err != nil || res.Stored || res.Size != 5000 || r.n.Load() != 0 {
		t.Fatalf("둘째 올리기 = %+v %v (읽은 바이트 %d)", res, err, r.n.Load())
	}
	// 다른 주체는 같은 바이트여도 본문을 다 보내야 행이 선다(남이 올렸는지가 안 드러난다 - 201).
	if _, err := f.att.Upload(as(attB), sha, int64(len(body)), &failReader{}); err == nil {
		t.Fatal("남의 바이트를 본문 없이 제 것으로 만들었다")
	}
	res, err = f.upload(attB, body)
	if err != nil || !res.Stored || f.rows(t, sha) != 2 {
		t.Fatalf("다른 주체의 올리기 = %+v %v (행 %d)", res, err, f.rows(t, sha))
	}
	if used, _ := f.st.AttachmentUsed(context.Background()); used != 5000 {
		t.Fatalf("쓴 양 %d - 같은 바이트는 한 번만 센다", used)
	}
}

func TestUploadRejectsMismatchLeavingNothing(t *testing.T) {
	f := newAttFix(t, blob.DefaultLimits)
	body := pngOf(3000, 1)
	sha := shaHex(body)
	other := pngOf(3000, 2)
	_, err := f.att.Upload(as(attA), sha, int64(len(other)), bytes.NewReader(other))
	if st, code := codeOf(err); st != http.StatusBadRequest || code != CodeHashMismatch {
		t.Fatalf("해시 어긋남 = %v", err)
	}
	_, err = f.att.Upload(as(attA), sha, int64(len(body)), bytes.NewReader(body[:100]))
	if st, code := codeOf(err); st != http.StatusBadRequest || code != CodeSizeMismatch {
		t.Fatalf("짧은 본문(앞 512 안) = %v", err)
	}
	_, err = f.att.Upload(as(attA), sha, int64(len(body)), bytes.NewReader(body[:2000]))
	if st, code := codeOf(err); st != http.StatusBadRequest || code != CodeSizeMismatch {
		t.Fatalf("짧은 본문 = %v", err)
	}
	if f.onDisk(sha) || f.rows(t, sha) != 0 || f.tmpCount(t) != 0 || f.att.reserved != 0 {
		t.Fatalf("거절 뒤 자리 %v · 행 %d · tmp %d · 예약 %d", f.onDisk(sha), f.rows(t, sha), f.tmpCount(t), f.att.reserved)
	}
}

func TestUploadStartOrderAndClassLimits(t *testing.T) {
	lim := blob.Limits{Image: 1000, Video: 4000, File: 500, Total: blob.GiB}
	f := newAttFix(t, lim)
	shared := auth.Principal{Kind: auth.KindShared, Role: auth.RoleAdmin}
	for _, c := range []struct {
		p      auth.Principal
		sha    string
		cl     int64
		status int
		code   string
	}{
		{attA, "NOTASHA", 10, http.StatusBadRequest, CodeBadSHA},
		{shared, shaHex([]byte("x")), 10, http.StatusForbidden, CodeAccountOnly},
		{attA, shaHex([]byte("x")), -1, http.StatusLengthRequired, CodeLengthRequired},
		{attA, shaHex([]byte("x")), 0, http.StatusBadRequest, CodeEmpty},
		{attA, shaHex([]byte("x")), 4001, http.StatusRequestEntityTooLarge, CodeTooLarge},
	} {
		r := &failReader{}
		_, err := f.att.Upload(as(c.p), c.sha, c.cl, r)
		if st, code := codeOf(err); st != c.status || code != c.code || r.n.Load() != 0 {
			t.Errorf("%+v: %v (읽음 %d)", c, err, r.n.Load())
		}
	}
	// 종류 상한은 앞 512 바이트로 잰 종류의 것이다: 그림 1001 은 413(가장 큰 상한 4000 아래여도), 파일 501 도 413.
	big := pngOf(1001, 3)
	_, err := f.upload(attA, big)
	var ae *AttachmentError
	if !errors.As(err, &ae) || ae.Status != http.StatusRequestEntityTooLarge || ae.Current.(map[string]any)["class"] != blob.ClassImage {
		t.Fatalf("그림 상한 = %v", err)
	}
	if _, err := f.upload(attA, bytes.Repeat([]byte("a"), 501)); err == nil {
		t.Fatal("파일 상한을 넘었다")
	}
	if f.tmpCount(t) != 0 || f.att.reserved != 0 {
		t.Fatalf("상한 거절 뒤 tmp %d · 예약 %d", f.tmpCount(t), f.att.reserved)
	}
	if _, err := f.upload(attA, pngOf(1000, 3)); err != nil {
		t.Fatalf("경계의 그림: %v", err)
	}
}

// secretBody 는 머리 head 를 앞에 둔 n 바이트 본문이다(나머지는 글자 'a'). 진짜 키가 아니라 표지 꼴만 쓴다.
func secretBody(head string, n int) []byte {
	b := bytes.Repeat([]byte("a"), max(n, len(head)))
	copy(b, head)
	return b
}

// TestUploadRefusesSecretHead 는 이름을 바꾼 키 파일(이름은 서버에 안 온다 - 내용만)을 옛 클라이언트가 올린 경우다: 머리가 개인 키 · 비밀
// 값 꼴이면 422 attachment_secret_content 이고, 본문은 머리(blob.HeadScanLen)까지만 읽혀 tmp · 바이트 · 행 · 예약이 하나도 안 남는다.
// 본문이 한 바이트씩 와도(머리가 여러 읽기에 걸침) 같다. 머리 밖에서 시작하는 표지 · 보통 파일은 받는다.
func TestUploadRefusesSecretHead(t *testing.T) {
	f := newAttFix(t, blob.DefaultLimits)
	var logBuf bytes.Buffer
	f.att.log = slog.New(slog.NewTextHandler(&logBuf, nil))
	const aws = "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY" // 40자 base64 꼴(문서 예시 값)
	pad := strings.Repeat("a", blob.HeadLen-1)
	for name, c := range map[string]struct {
		head string
		size int
	}{
		"PEM RSA":               {"-----BEGIN RSA PRIVATE KEY-----\nMIIE", 4000},
		"OpenSSH":               {"-----BEGIN OPENSSH PRIVATE KEY-----\nb3Bl", 2 * blob.HeadScanLen},
		"PKCS8 작은 파일":           {"-----BEGIN PRIVATE KEY-----\n", 40},
		"PGP":                   {"-----BEGIN PGP PRIVATE KEY BLOCK-----\n", 3000},
		"SSH2":                  {"---- BEGIN SSH2 ENCRYPTED PRIVATE KEY ----\n", 3000},
		"PuTTY":                 {"PuTTY-User-Key-File-3: ssh-ed25519\n", 3000},
		"age":                   {"# created: x\nAGE-SECRET-KEY-1" + strings.Repeat("Q", 58) + "\n", 3000},
		"aws":                   {"[default]\naws_secret_access_key = " + aws + "\n", 3000},
		"512 경계에 걸친 표지":         {pad + "-----BEGIN OPENSSH PRIVATE KEY-----", 3000},
		"512 경계에 걸친 aws":        {pad + "aws_secret_access_key = " + aws, 3000},
		"머리 폭과 같은 크기":           {pad + "-----BEGIN PRIVATE KEY-----", blob.HeadScanLen},
		"UTF-16 OpenSSH 512 경계": {utf16le(strings.Repeat("a", 254) + "-----BEGIN OPENSSH PRIVATE KEY-----"), 3000},
		"UTF-16 aws 512 경계":     {utf16le(strings.Repeat("a", 254) + "aws_secret_access_key\"" + strings.Repeat(" ", 32) + "=" + strings.Repeat(" ", 32) + "\"" + aws), 3000},
	} {
		body := secretBody(c.head, c.size)
		sha := shaHex(body)
		for _, oneByte := range []bool{false, true} {
			var r io.Reader = bytes.NewReader(body)
			if oneByte {
				r = iotest.OneByteReader(r)
			}
			cr := &countReader{r: r}
			_, err := f.att.Upload(as(attA), sha, int64(len(body)), cr)
			if st, code := codeOf(err); st != http.StatusUnprocessableEntity || code != CodeSecretContent {
				t.Errorf("%s(한 바이트씩 %v): %v", name, oneByte, err)
			}
			if cr.n > int64(blob.HeadScanLen) {
				t.Errorf("%s: 거절 전에 머리 밖 본문을 읽었다(%d 바이트)", name, cr.n)
			}
			if f.onDisk(sha) || f.rows(t, sha) != 0 || f.tmpCount(t) != 0 || f.att.reserved != 0 {
				t.Errorf("%s: 거절 뒤 자리 %v · 행 %d · tmp %d · 예약 %d", name, f.onDisk(sha), f.rows(t, sha), f.tmpCount(t), f.att.reserved)
			}
			// 거절마다 Warn 한 줄: 계정 id 와 sha 앞 12자뿐(sha 전체 · 내용은 안 남긴다)
			line := logBuf.String()
			logBuf.Reset()
			if strings.Count(line, "\n") != 1 || !strings.Contains(line, "level=WARN") || !strings.Contains(line, "account=a ") ||
				!strings.Contains(line, "sha="+sha[:12]) || strings.Contains(line, sha) || strings.Contains(line, "PRIVATE") || strings.Contains(line, "aws_") {
				t.Errorf("%s: 거절 기록 %q", name, line)
			}
		}
	}
	if used, _ := f.st.AttachmentUsed(context.Background()); used != 0 {
		t.Fatalf("거절 뒤 쓴 양 %d", used)
	}
	for name, body := range map[string][]byte{
		"512 에서 시작하는 표지": secretBody(strings.Repeat("a", blob.HeadLen)+"-----BEGIN PRIVATE KEY-----", 3000),
		"공개 키":           secretBody("-----BEGIN PUBLIC KEY-----\n", 3000),
		"그림":             pngOf(3000, 9),
	} {
		if res, err := f.upload(attA, body); err != nil || !res.Stored {
			t.Errorf("%s 를 받아야 한다: %+v %v", name, res, err)
		}
	}
}

// utf16le 는 s 를 UTF-16 LE 바이트로 바꾼다(BOM 포함).
func utf16le(s string) string {
	out := []byte{0xff, 0xfe}
	for _, u := range utf16.Encode([]rune(s)) {
		out = append(out, byte(u), byte(u>>8))
	}
	return string(out)
}

// countReader 는 읽힌 바이트를 센다(한 고루틴).
type countReader struct {
	r io.Reader
	n int64
}

func (c *countReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}

func TestUploadQuotaBeforeAndAfterBody(t *testing.T) {
	f := newAttFix(t, blob.Limits{Image: 1000, Video: 1000, File: 1000, Total: 1000})
	if _, err := f.upload(attA, pngOf(600, 1)); err != nil {
		t.Fatal(err)
	}
	// 앞 판정: 쓴 600 + 500 > 1000 - 본문을 안 읽는다. 이미 있는 바이트여도 같은 답이다(존재를 안 알린다).
	r := &failReader{}
	_, err := f.att.Upload(as(attB), shaHex(pngOf(600, 1)), 600, r)
	if st, code := codeOf(err); st != http.StatusInsufficientStorage || code != CodeQuota || r.n.Load() != 0 {
		t.Fatalf("앞 용량 = %v (읽음 %d)", err, r.n.Load())
	}
	// 끝 판정: 본문 뒤 · 행 Tx 앞에 다른 바이트가 행을 차지하면 행 Tx 가 507 이고 이 바이트는 지운다.
	small, late := pngOf(300, 2), pngOf(200, 9)
	f.att.seam = onAt(seamAfterPut, func(sha string) {
		if sha == shaHex(small) {
			f.att.seam = nil
			if err := f.st.Tx(as(attB), func(x *store.Tx) error {
				_, err := x.PutAttachment(store.AttachmentRow{SHA: shaHex(late), Size: 200, Mime: "image/png"}, 600, 1000)
				return err
			}); err != nil {
				t.Error(err)
			}
		}
	})
	_, err = f.upload(attA, small)
	if st, code := codeOf(err); st != http.StatusInsufficientStorage || code != CodeQuota {
		t.Fatalf("끝 용량 = %v", err)
	}
	if f.onDisk(shaHex(small)) || f.rows(t, shaHex(small)) != 0 || f.att.reserved != 0 {
		t.Fatal("끝 용량 거절 뒤 바이트 · 행 · 예약이 남았다")
	}
}

// 서로 다른 두 바이트가 동시에 와도 합이 용량을 못 넘는다: 앞 판정의 예약이 진행 중인 올리기를 센다.
func TestUploadQuotaCountsInFlight(t *testing.T) {
	f := newAttFix(t, blob.Limits{Image: 1000, Video: 1000, File: 1000, Total: 1000})
	one, two := pngOf(600, 1), pngOf(600, 2)
	hold, release := make(chan struct{}), make(chan struct{})
	f.att.seam = onAt(seamAfterPut, func(string) { close(hold); <-release })
	var wg sync.WaitGroup
	var firstErr error
	wg.Add(1)
	go func() { defer wg.Done(); _, firstErr = f.upload(attA, one) }()
	<-hold
	_, err := f.upload(attB, two)
	close(release)
	wg.Wait()
	if firstErr != nil {
		t.Fatalf("먼저 온 올리기: %v", firstErr)
	}
	if st, _ := codeOf(err); st != http.StatusInsufficientStorage {
		t.Fatalf("동시 둘째 = %v (507)", err)
	}
	if used, _ := f.st.AttachmentUsed(context.Background()); used != 600 {
		t.Fatalf("쓴 양 %d", used)
	}
}

func TestUploadSlotsPerAccount(t *testing.T) {
	f := newAttFix(t, blob.DefaultLimits)
	var held sync.WaitGroup
	held.Add(AttachSlotsPerAccount)
	release := make(chan struct{})
	// 몫 안의 올리기만 붙잡는다 - 몫을 넘은 올리기가 자리를 얻으면(상한이 안 걸리면) 곧바로 끝나 아래 단정이 빨갛다.
	var entered atomic.Int32
	f.att.seam = onAt(seamAfterPut, func(string) {
		if entered.Add(1) <= AttachSlotsPerAccount {
			held.Done()
			<-release
		}
	})
	var wg sync.WaitGroup
	for i := 0; i < AttachSlotsPerAccount; i++ {
		wg.Add(1)
		go func(i int) { defer wg.Done(); _, _ = f.upload(attA, pngOf(1000, byte(i))) }(i)
	}
	held.Wait()
	_, err := f.upload(attA, pngOf(1000, 99))
	var ae *AttachmentError
	if !errors.As(err, &ae) || ae.Code != CodeBusy || ae.RetryAfter != 5 {
		t.Fatalf("계정 몫을 넘은 올리기 = %v", err)
	}
	f.att.seam = nil
	if _, err := f.upload(attB, pngOf(1000, 98)); err != nil {
		t.Fatalf("다른 계정은 자리가 있다: %v", err)
	}
	close(release)
	wg.Wait()
}

// 바이트가 선 뒤 행 Tx 앞에서 기기가 철회되면 행은 안 서고(401 갈래 - auth.ErrActorGone) 그 바이트는 지운다.
func TestUploadRevokedMidwayDropsBytes(t *testing.T) {
	f := newAttFix(t, blob.DefaultLimits)
	body := pngOf(2000, 4)
	f.att.seam = onAt(seamAfterPut, func(string) {
		rawExec(t, f.st, `UPDATE machine SET revoked_at = '2026-01-02T00:00:00.000000Z' WHERE id = 'm-a'`)
	})
	if _, err := f.upload(attA, body); !errors.Is(err, auth.ErrActorGone) {
		t.Fatalf("철회 뒤 = %v", err)
	}
	if f.onDisk(shaHex(body)) || f.rows(t, shaHex(body)) != 0 {
		t.Fatal("철회된 올리기의 바이트 · 행이 남았다")
	}
}

// 행 커밋의 결과를 모르면 바이트를 둔다(503 attachment_result_unknown) - 커밋됐을 수 있는 행이 가리키는 바이트를 지우지 않는다.
func TestUploadUnknownCommitKeepsBytes(t *testing.T) {
	f := newAttFix(t, blob.DefaultLimits)
	body := pngOf(2000, 5)
	f.st.SetCommitFault(func() error { return errors.New("꾸민 커밋 왕복 실패") })
	_, err := f.upload(attA, body)
	f.st.SetCommitFault(nil)
	var ae *AttachmentError
	if !errors.As(err, &ae) || ae.Code != CodeResultUnknown || ae.Status != http.StatusServiceUnavailable {
		t.Fatalf("결과 불명 = %v", err)
	}
	if !f.onDisk(shaHex(body)) || f.rows(t, shaHex(body)) != 1 {
		t.Fatalf("결과 불명인데 바이트 %v · 행 %d", f.onDisk(shaHex(body)), f.rows(t, shaHex(body)))
	}
}

func TestHeadAndOpenJudgeOnce(t *testing.T) {
	f := newAttFix(t, blob.DefaultLimits)
	body := pngOf(4000, 6)
	sha := shaHex(body)
	if _, err := f.upload(attA, body); err != nil {
		t.Fatal(err)
	}
	nf := func(err error) bool {
		st, code := codeOf(err)
		return st == http.StatusNotFound && code == CodeNotFound
	}
	if err := f.att.Head(as(attA), sha); err != nil {
		t.Fatalf("올린 사람의 HEAD = %v", err)
	}
	if err := f.att.Head(as(attB), sha); !nf(err) {
		t.Fatalf("남의 미참조 sha HEAD = %v (404)", err)
	}
	if err := f.att.Head(as(attB), shaHex([]byte("없는 것"))); !nf(err) {
		t.Fatalf("없는 sha HEAD = %v", err)
	}
	if st, code := codeOf(f.att.Head(as(auth.Principal{Kind: auth.KindShared, Role: auth.RoleAdmin}), sha)); st != http.StatusForbidden ||
		code != CodeAccountOnly {
		t.Fatalf("공용 토큰 HEAD = %d %s", st, code)
	}
	// 열기: 올린 사람이어도 참조가 없으면 404.
	if _, err := f.att.Open(as(attA), sha); !nf(err) {
		t.Fatalf("참조 없는 열기 = %v", err)
	}
	if st, _ := codeOf(func() error { _, err := f.att.Open(context.Background(), sha); return err }()); st != http.StatusUnauthorized {
		t.Fatalf("주체 없는 열기 = %d (401)", st)
	}
	f.refIn(t, attA, "it", sha)
	for _, p := range []auth.Principal{attA, attB} {
		o, err := f.att.Open(as(p), sha)
		if err != nil {
			t.Fatalf("참조된 열기(%s) = %v", p.AccountID, err)
		}
		got, _ := io.ReadAll(o.File)
		_ = o.File.Close()
		if !bytes.Equal(got, body) || o.Mime != "image/png" {
			t.Fatalf("열린 바이트가 다르다(%d · %s)", len(got), o.Mime)
		}
	}
	if err := f.att.Head(as(attB), sha); err != nil {
		t.Fatalf("보이는 참조가 생긴 뒤 남의 HEAD = %v", err)
	}
	// 행은 있는데 바이트가 없으면 HEAD · 열기 모두 404(다시 올리라는 뜻).
	if err := os.Remove(filepath.Join(f.dir, "sha256", sha[:2], sha[2:4], sha)); err != nil {
		t.Fatal(err)
	}
	if err := f.att.Head(as(attA), sha); !nf(err) {
		t.Fatalf("바이트 없는 HEAD = %v", err)
	}
	if _, err := f.att.Open(as(attA), sha); !nf(err) {
		t.Fatalf("바이트 없는 열기 = %v", err)
	}
	if _, err := f.upload(attA, body); err != nil {
		t.Fatalf("바이트 없는 행의 다시 올리기는 본문을 읽어 메운다: %v", err)
	}
	if !f.onDisk(sha) {
		t.Fatal("다시 올렸는데 바이트가 없다")
	}
}

func TestAttachmentsOffAndStopped(t *testing.T) {
	svc, _ := newSvc(t)
	off := svc.OffAttachments()
	if h := off.Health(); h.OK || h.Code != CodeAttachmentsOff {
		t.Fatalf("꺼짐 건강 %+v", h)
	}
	if _, err := off.Upload(as(attA), shaHex([]byte("x")), 1, bytes.NewReader([]byte("x"))); func() bool {
		st, code := codeOf(err)
		return st != http.StatusServiceUnavailable || code != CodeAttachmentsOff
	}() {
		t.Fatalf("꺼진 올리기 = %v", err)
	}
	// 다른 원장의 표지가 있는 자리는 안 연다 - 서버는 뜨고 첨부만 503 attachment_store_unavailable(까닭 코드).
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, ledgermark.File), []byte("other-ledger\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	stopped := svc.OpenAttachments(context.Background(), dir, blob.DefaultLimits)
	if h := stopped.Health(); h.OK || h.Code != blob.CodeMismatch {
		t.Fatalf("표지 어긋남 건강 %+v", h)
	}
	var ae *AttachmentError
	if err := stopped.Head(as(attA), shaHex([]byte("x"))); !errors.As(err, &ae) || ae.Code != CodeStoreUnavailable || ae.Reason != blob.CodeMismatch {
		t.Fatalf("멈춘 HEAD = %v", err)
	}
	if rep, err := stopped.SweepOnce(context.Background()); err != nil || rep != (SweepReport{}) {
		t.Fatalf("멈춘 쓸기 = %+v %v", rep, err)
	}
	// 용량 0 은 올리기만 끈다.
	f := newAttFix(t, blob.Limits{Image: 10, Video: 10, File: 10, Total: 0})
	if h := f.att.Health(); h.OK || h.Code != CodeAttachmentsOff {
		t.Fatalf("용량 0 건강 %+v", h)
	}
	if _, err := f.upload(attA, pngOf(10, 1)); err == nil {
		t.Fatal("용량 0 에 올렸다")
	}
}

func TestSweepMarksDeletesAndKeepsTouched(t *testing.T) {
	f := newAttFix(t, blob.DefaultLimits)
	ctx := context.Background()
	gone, kept, touched := pngOf(1000, 1), pngOf(1000, 2), pngOf(1000, 3)
	for _, b := range [][]byte{gone, kept, touched} {
		if _, err := f.upload(attA, b); err != nil {
			t.Fatal(err)
		}
	}
	f.refIn(t, attA, "it", shaHex(kept))
	f.advance(2 * time.Hour) // 올리기의 짚음(1시간)이 지났다
	rep, err := f.att.SweepOnce(ctx)
	if err != nil || rep.Marked != 2 {
		t.Fatalf("첫 쓸기 %+v %v (표시 2)", rep, err)
	}
	f.advance(AttachUnrefHold - time.Minute)
	if rep, _ := f.att.SweepOnce(ctx); rep.Deleted != 0 {
		t.Fatalf("7일 전에 지웠다 %+v", rep)
	}
	f.advance(2 * time.Minute)
	if err := f.att.Head(as(attA), shaHex(touched)); err != nil { // HEAD 200 은 그 sha 를 1시간 지킨다
		t.Fatal(err)
	}
	rep, err = f.att.SweepOnce(ctx)
	if err != nil || rep.Deleted != 1 {
		t.Fatalf("만료 쓸기 %+v %v (지움 1)", rep, err)
	}
	if f.onDisk(shaHex(gone)) || f.rows(t, shaHex(gone)) != 0 {
		t.Fatal("만료된 바이트 · 행이 남았다")
	}
	if !f.onDisk(shaHex(kept)) || !f.onDisk(shaHex(touched)) || f.rows(t, shaHex(touched)) != 1 {
		t.Fatal("참조된 것 · 짚인 것을 지웠다")
	}
	f.advance(2 * time.Hour)
	if rep, _ := f.att.SweepOnce(ctx); rep.Deleted != 1 || f.onDisk(shaHex(touched)) {
		t.Fatalf("짚음이 끝난 뒤 %+v", rep)
	}
}

// 결과를 모르는 지우기 커밋이면 바이트를 둔다(행이 남았을 수 있다).
func TestSweepUnknownDeleteKeepsBytes(t *testing.T) {
	f := newAttFix(t, blob.DefaultLimits)
	body := pngOf(1000, 1)
	if _, err := f.upload(attA, body); err != nil {
		t.Fatal(err)
	}
	f.advance(2 * time.Hour)
	if _, err := f.att.SweepOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	f.advance(AttachUnrefHold + time.Hour)
	f.st.SetCommitFault(func() error { return errors.New("꾸민 커밋 왕복 실패") })
	_, err := f.att.SweepOnce(context.Background())
	f.st.SetCommitFault(nil)
	if err == nil || !f.onDisk(shaHex(body)) {
		t.Fatalf("결과 불명 지우기 = %v, 바이트 %v", err, f.onDisk(shaHex(body)))
	}
}

func TestSweepTmpAndOrphans(t *testing.T) {
	f := newAttFix(t, blob.DefaultLimits)
	ctx := context.Background()
	// 죽은 올리기의 tmp.
	dead := filepath.Join(f.dir, "tmp", "up-dead")
	if err := os.WriteFile(dead, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	// 행 없는 바이트(덤프 복원 뒤 남은 것) 하나와, 행은 있는데 격리된 것 하나.
	lost, back := pngOf(700, 1), pngOf(700, 2)
	vol, _ := f.att.current()
	for _, b := range [][]byte{lost, back} {
		if err := vol.Put(ctx, shaHex(b), bytes.NewReader(b), int64(len(b))); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.st.Tx(as(attA), func(x *store.Tx) error {
		_, err := x.PutAttachment(store.AttachmentRow{SHA: shaHex(back), Size: 700, Mime: "image/png"}, 0, 1<<30)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := vol.Quarantine(shaHex(back), f.clock.Load().Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	f.advance(3 * time.Hour)
	rep, err := f.att.SweepOnce(ctx)
	if err != nil || rep.Tmp != 1 || rep.Quarantined != 1 || rep.Restored != 1 || rep.Dropped != 0 {
		t.Fatalf("첫 쓸기 %+v %v", rep, err)
	}
	if _, err := os.Stat(dead); err == nil {
		t.Fatal("죽은 tmp 가 남았다")
	}
	if f.onDisk(shaHex(lost)) || !f.onDisk(shaHex(back)) {
		t.Fatal("격리 · 되돌림이 어긋났다")
	}
	// 격리본은 하루 한 번만 다시 보고, 격리 뒤 7일이 지나야 지운다.
	f.advance(25 * time.Hour)
	if rep, _ := f.att.SweepOnce(ctx); rep.Dropped != 0 {
		t.Fatalf("7일 전에 격리본을 지웠다 %+v", rep)
	}
	f.advance(AttachUnrefHold)
	if rep, _ := f.att.SweepOnce(ctx); rep.Dropped != 1 {
		t.Fatalf("7일 뒤 격리본 %+v", rep)
	}
}

func TestRefillTargets(t *testing.T) {
	f := newAttFix(t, blob.DefaultLimits)
	body := pngOf(900, 1)
	sha := shaHex(body)
	// 올리기 전에 쓴 카드: 참조가 안 섰다(unavailable). 올린 뒤 다시 채우기로 1.
	f.refIn(t, attA, "early", sha)
	if _, err := f.upload(attA, body); err != nil {
		t.Fatal(err)
	}
	res, err := f.att.Refill(as(attA), RefillRequest{Project: "p", ItemID: "early"})
	if err != nil || res.Added != 1 || len(res.Refused) != 0 {
		t.Fatalf("다시 채우기 = %+v %v", res, err)
	}
	for _, req := range []RefillRequest{{}, {Project: "p"}, {ItemID: "early"}, {Project: "p", ItemID: "early", JudgmentID: "j"}, {Project: "p", JudgmentID: "j"}} {
		if st, code := codeOf(func() error { _, err := f.att.Refill(as(attA), req); return err }()); st != http.StatusBadRequest || code != CodeBadRefTarget {
			t.Errorf("대상 %+v = %d %s", req, st, code)
		}
	}
	if st, _ := codeOf(func() error {
		_, err := f.att.Refill(as(auth.Principal{Kind: auth.KindShared}), RefillRequest{Project: "p", ItemID: "early"})
		return err
	}()); st != http.StatusForbidden {
		t.Fatalf("공용 토큰 다시 채우기 = %d", st)
	}
}

// onAt 은 끼움 하나(p 틈에서만 fn)를 seam 꼴로 싼다.
func onAt(p seamPoint, fn func(sha string)) func(seamPoint, string) {
	return func(at seamPoint, sha string) {
		if at == p {
			fn(sha)
		}
	}
}
