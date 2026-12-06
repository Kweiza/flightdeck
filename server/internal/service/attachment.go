package service

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"sync"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/blob"
	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/store"
)

// 첨부 저장 · 열람(설계 「첨부」 - 스펙 4.6.2). 바이트는 볼륨(blob.Volume), 누가 올렸나 · 어디서 보이나는 원장(store 의 attachment ·
// attachment_ref)이다. 이 파일은 그 둘을 잇는 순서 · 잠금 · 한도를 쥔다:
//
//   - 자리(전체 AttachSlots · 계정당 AttachSlotsPerAccount)를 sha 잠금보다 **먼저** 잡는다 - 같은 sha 대기자도 자리를 센다.
//   - sha 잠금은 바이트 ↔ 행을 덮는다: 올리기는 Put 부터 행 커밋 · 정리까지, 지우기 쓸기는 행 지우기부터 바이트 지우기까지 쥔다. 쓸기는
//     TryLock 으로만 잡는다(바쁘면 다음 회차).
//   - 용량은 quotaMu 하나가 본문 전 예약과 끝 판정(첫 행이면 size)을 줄 세운다.
//   - 이 프로세스가 볼륨의 유일한 작성자다 - 볼륨 잠금(blob.OpenVolume)이 그것을 진다.

// 첨부 표면의 한도 · 시간.
const (
	AttachSlots           = 4                // 동시 올리기(본문을 읽는 중 + sha 잠금 대기) 전체
	AttachSlotsPerAccount = 2                // 그 가운데 계정 하나의 몫
	AttachLockWait        = 30 * time.Second // 같은 sha 의 앞 올리기를 기다리는 상한
	AttachTouchHold       = time.Hour        // HEAD 200 · PUT 이 짚은 sha 를 지우기에서 빼는 시간
	AttachUnrefHold       = 7 * 24 * time.Hour
	AttachTmpAge          = 2 * time.Hour // 이보다 오래된 tmp 는 죽은 올리기다(올리기 총기한 30분보다 길다)
	AttachSweepEvery      = time.Hour
	attachMarkBatch       = 500
	attachDeleteBatch     = 100
	attachOrphanBatch     = 2000
	attachOrphanEvery     = 24 * time.Hour
	attachSettleBudget    = 30 * time.Second // 본문 뒤 끝 판정 · 행 Tx · 정리의 기한(요청 문맥과 떨어져 돈다)
)

// 첨부 표면의 오류 코드(다음 카드 클라이언트의 실패 문구가 이 허용 목록으로만 짓는다).
const (
	CodeBadSHA           = "bad_sha256"
	CodeAccountOnly      = "attachment_account_only"
	CodeLoginRequired    = "attachment_login_required"
	CodeAttachmentsOff   = "attachments_off"
	CodeStoreUnavailable = "attachment_store_unavailable"
	CodeLengthRequired   = "attachment_length_required"
	CodeEmpty            = "attachment_empty"
	CodeTooLarge         = "attachment_too_large"
	CodeHashMismatch     = "attachment_hash_mismatch"
	CodeSizeMismatch     = "attachment_size_mismatch"
	CodeBusy             = "attachment_busy"
	CodeResultUnknown    = "attachment_result_unknown"
	CodeQuota            = "attachment_quota"
	CodeDiskFull         = "attachment_disk_full"
	CodeNotFound         = "attachment_not_found"
	CodeBadRefTarget     = "bad_attachment_target"
	CodeDraining         = "attachment_draining"
)

// AttachmentError 는 첨부 표면의 확정 거절이다. api 가 상태 · 코드 그대로 옮긴다(RetryAfter 가 있으면 머리로).
type AttachmentError struct {
	Status     int
	Code       string
	Message    string
	RetryAfter int
	Current    any
	// Reason 은 볼륨을 못 연 까닭 코드다(blob.Code*) - 503 attachment_store_unavailable 의 current 로 실린다.
	Reason string
}

func (e *AttachmentError) Error() string { return e.Code + ": " + e.Message }

func attErr(status int, code, msg string) *AttachmentError {
	return &AttachmentError{Status: status, Code: code, Message: msg}
}

// Attachments 는 첨부 저장 · 열람의 서비스다. vol 이 nil 이면 첨부가 멈춘 서버다(code 가 까닭) - 읽기 · 쓰기 · 쓸기가 모두 503 · 아무것도
// 안 한다. 본문의 att: 줄 참조 채우기는 원장 쓰기라 볼륨과 무관하게 돈다.
type Attachments struct {
	st   *store.Store
	vol  *blob.Volume
	code string
	lim  blob.Limits
	now  func() time.Time
	log  *slog.Logger

	slots    chan struct{}
	slotMu   sync.Mutex
	perAcct  map[string]int
	locks    keyedLock
	quotaMu  sync.Mutex
	reserved int64

	touchMu sync.Mutex
	touched map[string]time.Time

	lastOrphan time.Time

	// afterPut 은 시험의 끼움 자리다: 바이트가 제자리에 선 뒤 · 행 Tx 앞에서 불린다(운영은 nil). rename 직후 중단 · 그 틈의 철회를 재는 길이다.
	afterPut func(sha string)
}

// OpenAttachments 는 첨부 서비스를 연다. dir 이 비면 첨부가 꺼진 서버다. 볼륨을 못 열면 서버는 그대로 뜨고 첨부만 멈춘다(까닭 코드 하나 -
// /healthz 의 attachments.code). 표지를 자동으로 고치지 않는다.
func (s *Service) OpenAttachments(ctx context.Context, dir string, lim blob.Limits) *Attachments {
	a := newAttachments(s, lim)
	if dir == "" {
		return a
	}
	id, err := s.st.LedgerID(ctx)
	if err != nil {
		a.code = blob.CodeIO
		s.log.Error("원장 식별을 못 읽어 첨부를 멈춘다", "error", err.Error())
		return a
	}
	vol, err := blob.OpenVolume(dir, id, func() (bool, error) { return s.st.HasAttachments(ctx) })
	if err != nil {
		a.code = blob.CodeIO
		var oe *blob.OpenError
		if errors.As(err, &oe) {
			a.code = oe.Code
		}
		s.log.Error("첨부 자리를 못 열어 첨부를 멈춘다(서버는 뜬다)", "code", a.code, "error", err.Error())
		return a
	}
	a.vol, a.code = vol, ""
	return a
}

// OffAttachments 는 첨부 자리가 없는 서비스다(attachments_off) - 바이트 길은 모두 503 이고, 참조 채우기 복구는 원장으로 돈다.
func (s *Service) OffAttachments() *Attachments { return newAttachments(s, blob.DefaultLimits) }

// OffAttachments 는 서비스 없이 지은 꺼진 첨부다(원장 없는 조립) - 모든 길이 503 이다.
func OffAttachments(log *slog.Logger) *Attachments {
	if log == nil {
		log = slog.Default()
	}
	return newAttachments(&Service{log: log, now: time.Now}, blob.DefaultLimits)
}

func newAttachments(s *Service, lim blob.Limits) *Attachments {
	return &Attachments{st: s.st, lim: lim, now: s.now, log: s.log, code: CodeAttachmentsOff, slots: make(chan struct{}, AttachSlots),
		perAcct: map[string]int{}, touched: map[string]time.Time{}}
}

// Close 는 볼륨 잠금을 푼다 - 마지막 올리기 · 쓸기가 끝난 뒤에 부른다.
func (a *Attachments) Close() {
	if a != nil && a.vol != nil {
		a.vol.Close()
	}
}

// AttachmentHealth 는 /healthz 의 attachments 칸이다(수 · 경로는 안 싣는다 - 무인증 표면이다).
type AttachmentHealth struct {
	OK   bool   `json:"ok"`
	Code string `json:"code,omitempty"`
}

// Health 는 첨부가 도는가다.
func (a *Attachments) Health() AttachmentHealth {
	if a == nil {
		return AttachmentHealth{Code: CodeAttachmentsOff}
	}
	if a.vol == nil {
		return AttachmentHealth{Code: a.code}
	}
	if a.lim.Total == 0 {
		return AttachmentHealth{Code: CodeAttachmentsOff} // 열람은 돌지만 새 올리기는 503 이다(FD_ATTACH_QUOTA=0)
	}
	return AttachmentHealth{OK: true}
}

// Limits 는 첨부 상한이다(관리 화면 · 보드 머리).
func (a *Attachments) Limits() blob.Limits { return a.lim }

// unavailable 은 볼륨이 없는 서버의 거절이다.
func (a *Attachments) unavailable() error {
	if a.code == CodeAttachmentsOff {
		return attErr(http.StatusServiceUnavailable, CodeAttachmentsOff, "이 서버는 첨부 자리가 정해지지 않았다(FD_ATTACH_DIR)")
	}
	return &AttachmentError{Status: http.StatusServiceUnavailable, Code: CodeStoreUnavailable, Reason: a.code,
		Message: "첨부 자리를 못 열어 첨부가 멈췄다 - /healthz 의 attachments.code 가 까닭이다", Current: map[string]string{"reason": a.code}}
}

// UploadResult 는 받은 올리기다. Stored 는 이 요청이 본문을 읽어 저장했는가다(201) - 거짓이면 이 주체가 이미 올린 바이트라 본문을 안
// 읽었다(200). 남이 같은 바이트를 올렸는지는 어느 쪽에도 안 드러난다.
type UploadResult struct {
	SHA    string     `json:"sha256"`
	Size   int64      `json:"size"`
	Mime   string     `json:"mime"`
	Class  blob.Class `json:"class"`
	Stored bool       `json:"-"`
}

// JudgeUploadStart 는 본문을 읽기 전의 판정이다. 순수 함수다. 순서가 계약이다: 꼴(400) → 계정 주체(403) → 길이 있음(411) · 빈 본문(400) →
// 가장 큰 종류 상한(413).
func JudgeUploadStart(p auth.Principal, sha string, contentLength int64, lim blob.Limits) *AttachmentError {
	switch {
	case !blob.ValidSHA(sha):
		return attErr(http.StatusBadRequest, CodeBadSHA, "경로의 sha256 은 64 자 소문자 hex 여야 한다")
	case !auth.AccountPrincipal(p):
		return attErr(http.StatusForbidden, CodeAccountOnly, "첨부는 계정의 것이다 - 계정 기기 토큰으로 올려라(fd login)")
	case contentLength < 0:
		return attErr(http.StatusLengthRequired, CodeLengthRequired, "Content-Length 가 있어야 한다")
	case contentLength == 0:
		return attErr(http.StatusBadRequest, CodeEmpty, "빈 첨부는 올리지 않는다")
	case contentLength > lim.Max():
		return &AttachmentError{Status: http.StatusRequestEntityTooLarge, Code: CodeTooLarge, Message: "첨부가 상한을 넘는다",
			Current: map[string]any{"limit": lim.Max()}}
	}
	return nil
}

// Upload 는 PUT /api/v1/attachments/{sha} 다. body 는 정확히 size 바이트여야 하고, 그 sha256 이 sha 일 때만 저장한다.
func (a *Attachments) Upload(ctx context.Context, sha string, size int64, body io.Reader) (UploadResult, error) {
	p := principalOf(ctx)
	if e := JudgeUploadStart(p, sha, size, a.lim); e != nil {
		return UploadResult{}, e
	}
	if a.vol == nil {
		return UploadResult{}, a.unavailable()
	}
	if a.lim.Total == 0 {
		return UploadResult{}, attErr(http.StatusServiceUnavailable, CodeAttachmentsOff, "이 서버는 새 첨부를 받지 않는다(FD_ATTACH_QUOTA=0)")
	}
	release, ok := a.takeSlot(p.AccountID)
	if !ok {
		return UploadResult{}, &AttachmentError{Status: http.StatusServiceUnavailable, Code: CodeBusy, RetryAfter: 5,
			Message: "동시 올리기 자리가 찼다 - 잠시 뒤 HEAD 부터 다시"}
	}
	defer release()
	lockCtx, cancel := context.WithTimeout(ctx, AttachLockWait)
	unlock, err := a.locks.Lock(lockCtx, sha)
	cancel()
	if err != nil {
		return UploadResult{}, &AttachmentError{Status: http.StatusServiceUnavailable, Code: CodeBusy, RetryAfter: 5,
			Message: "같은 첨부의 앞 올리기를 기다리다 끝났다 - 잠시 뒤 HEAD 부터 다시"}
	}
	defer unlock()

	if r, ok, err := a.alreadyMine(ctx, p, sha, size); err != nil || ok {
		return r, err
	}
	reserved, err := a.reserve(ctx, size)
	if err != nil {
		return UploadResult{}, err
	}
	defer a.unreserve(reserved)

	head := make([]byte, min(int64(blob.SniffLen), size))
	if _, err := io.ReadFull(body, head); err != nil {
		if errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF) {
			return UploadResult{}, attErr(http.StatusBadRequest, CodeSizeMismatch, "본문이 Content-Length 보다 짧다")
		}
		return UploadResult{}, fmt.Errorf("첨부 본문 읽기 실패: %w", err)
	}
	class, mime := blob.Sniff(head)
	if lim := a.lim.For(class); size > lim {
		return UploadResult{}, &AttachmentError{Status: http.StatusRequestEntityTooLarge, Code: CodeTooLarge,
			Message: "이 종류의 첨부 상한을 넘는다", Current: map[string]any{"class": class, "limit": lim}}
	}
	// 앞 바이트를 다시 이어 Put 에 그대로 - 파일 · 해시 · 크기에 정확히 한 번 들어간다.
	if err := a.vol.Put(ctx, sha, io.MultiReader(bytes.NewReader(head), body), size); err != nil {
		return UploadResult{}, putErr(err)
	}
	if a.afterPut != nil {
		a.afterPut(sha)
	}
	// 본문 뒤의 일은 요청 문맥과 떼고 짧은 기한으로 돈다 - 연결 배경 읽기가 요청 문맥을 끊어도 행 Tx · 정리가 선다.
	sctx, scancel := context.WithTimeout(context.WithoutCancel(ctx), attachSettleBudget)
	defer scancel()
	if err := a.settle(sctx, store.AttachmentRow{SHA: sha, Size: size, Mime: mime}); err != nil {
		return UploadResult{}, err
	}
	a.touch(sha)
	got, gotMime, _, err := a.st.AttachmentInfo(sctx, sha)
	if err != nil || got == 0 {
		got, gotMime = size, mime
	}
	return UploadResult{SHA: sha, Size: got, Mime: gotMime, Class: blob.ClassOf(gotMime), Stored: true}, nil
}

// alreadyMine 은 이 주체가 이미 올렸고 바이트도 자리에 있으면 본문을 안 읽고 200 으로 끝낸다. 그 앞에 지금 자격을 다시 읽는다(대기 사이의
// 철회 · 끄기면 401).
func (a *Attachments) alreadyMine(ctx context.Context, p auth.Principal, sha string, size int64) (UploadResult, bool, error) {
	f, err := a.st.AttachmentFacts(ctx, sha, p.AccountID)
	if err != nil || !f.Mine {
		return UploadResult{}, false, err
	}
	stored, mime, ok, err := a.st.AttachmentInfo(ctx, sha)
	if err != nil || !ok || stored != size {
		return UploadResult{}, false, err
	}
	if n, err := a.vol.Stat(sha); err != nil || n != size {
		return UploadResult{}, false, nil
	}
	if _, err := a.st.ActorNow(ctx, p, a.now()); err != nil {
		return UploadResult{}, false, err
	}
	a.touch(sha)
	return UploadResult{SHA: sha, Size: stored, Mime: mime, Class: blob.ClassOf(mime)}, true, nil
}

// reserve 는 본문 전 용량 판정이다: 쓴 양 + 진행 중 예약 + size 가 상한을 넘으면 507. 바이트가 이미 있는지와 무관하게 잰다(있는 sha 만
// 통과시키면 꽉 찬 서버에서 남의 바이트 존재가 샌다).
func (a *Attachments) reserve(ctx context.Context, size int64) (int64, error) {
	a.quotaMu.Lock()
	defer a.quotaMu.Unlock()
	used, err := a.st.AttachmentUsed(ctx)
	if err != nil {
		return 0, err
	}
	if used+a.reserved+size > a.lim.Total {
		return 0, &AttachmentError{Status: http.StatusInsufficientStorage, Code: CodeQuota,
			Message: "서버 전체 첨부 용량을 넘는다", Current: map[string]any{"limit": a.lim.Total}}
	}
	a.reserved += size
	return size, nil
}

func (a *Attachments) unreserve(n int64) {
	a.quotaMu.Lock()
	a.reserved -= n
	a.quotaMu.Unlock()
}

// settle 은 제자리에 선 바이트의 행을 쓴다. quotaMu 를 쥔 채 쓴 양을 다시 읽고, 쓰기 Tx 가 「첫 행이면 size」로 끝 판정을 한다 - 커밋까지
// 줄을 선다. 행이 안 섰으면(용량 · 철회 · 확정 실패) 그 sha 에 행이 하나도 없을 때만 바이트를 지운다. 커밋 결과 불명이면 바이트를 둔다.
func (a *Attachments) settle(ctx context.Context, row store.AttachmentRow) error {
	a.quotaMu.Lock()
	defer a.quotaMu.Unlock()
	used, err := a.st.AttachmentUsed(ctx)
	if err != nil {
		return a.dropIfUnowned(ctx, row.SHA, err)
	}
	uncertain, err := a.st.TxSettled(ctx, func(t *store.Tx) error {
		_, err := t.PutAttachment(row, used, a.lim.Total)
		return err
	})
	switch {
	case err == nil:
		return nil
	case uncertain:
		a.log.WarnContext(ctx, "첨부 행 커밋 결과를 모른다 - 바이트를 둔다", "sha", row.SHA[:12])
		return &AttachmentError{Status: http.StatusServiceUnavailable, Code: CodeResultUnknown, RetryAfter: 1,
			Message: "저장 결과를 확인하지 못했다 - HEAD 부터 다시 확인해라"}
	case errors.Is(err, store.ErrAttachmentQuota):
		return a.dropIfUnowned(ctx, row.SHA, &AttachmentError{Status: http.StatusInsufficientStorage, Code: CodeQuota,
			Message: "서버 전체 첨부 용량을 넘는다", Current: map[string]any{"limit": a.lim.Total}})
	}
	return a.dropIfUnowned(ctx, row.SHA, err)
}

// dropIfUnowned 는 행이 안 선 올리기의 바이트를 정리한다: 그 sha 의 행이 하나도 없을 때만 지운다(남의 행이 가리키는 같은 바이트는 둔다).
// 정리를 못 하면 고아 쓸기가 거둔다. cause 를 그대로 낸다.
func (a *Attachments) dropIfUnowned(ctx context.Context, sha string, cause error) error {
	if stored, err := a.st.AttachmentStored(ctx, sha); err == nil && !stored {
		if derr := a.vol.Delete(sha); derr != nil {
			a.log.WarnContext(ctx, "행이 안 선 첨부 바이트를 못 지웠다 - 고아 쓸기가 거둔다", "sha", sha[:12], "error", derr.Error())
		}
	}
	return cause
}

// putErr 는 볼륨 쓰기 오류를 표면 거절로 옮긴다. 본문 읽기 오류(끊김 · 기한 · 드레인)는 그대로 낸다 - 응답을 받을 쪽이 없거나 처리기가 가른다.
func putErr(err error) error {
	switch {
	case errors.Is(err, blob.ErrSizeMismatch):
		return attErr(http.StatusBadRequest, CodeSizeMismatch, "본문 크기가 Content-Length 와 다르다")
	case errors.Is(err, blob.ErrHashMismatch):
		return attErr(http.StatusBadRequest, CodeHashMismatch, "본문의 sha256 이 경로와 다르다 - 저장하지 않았다")
	case errors.Is(err, blob.ErrNoSpace):
		return attErr(http.StatusInsufficientStorage, CodeDiskFull, "첨부 자리의 디스크가 찼다")
	}
	return fmt.Errorf("첨부 저장 실패: %w", err)
}

// Head 는 HEAD /api/v1/attachments/{sha} 다: 이 주체가 올렸거나 볼 수 있는 참조가 있고 바이트가 자리에 있으면 nil(200), 아니면 404 - 없음 ·
// 남의 것 · 행만 있고 바이트 없음이 한 답이다. 쓰지 않는다.
func (a *Attachments) Head(ctx context.Context, sha string) error {
	p := principalOf(ctx)
	switch {
	case !blob.ValidSHA(sha):
		return attErr(http.StatusBadRequest, CodeBadSHA, "경로의 sha256 은 64 자 소문자 hex 여야 한다")
	case !auth.AccountPrincipal(p):
		return attErr(http.StatusForbidden, CodeAccountOnly, "첨부는 계정의 것이다 - 계정 기기 토큰으로 물어라(fd login)")
	case a.vol == nil:
		return a.unavailable()
	}
	f, err := a.st.AttachmentFacts(ctx, sha, p.AccountID)
	if err != nil {
		return err
	}
	_, serr := a.vol.Stat(sha)
	f.Present = serr == nil
	if !judge.AttachmentAccess(judge.UseHead, p, f) {
		return attErr(http.StatusNotFound, CodeNotFound, "그런 첨부가 없다")
	}
	a.touch(sha)
	return nil
}

// Opened 는 내려받기로 연 바이트다. 부른 쪽이 File 을 닫는다.
type Opened struct {
	File *os.File
	Info os.FileInfo
	Mime string
}

// Open 은 GET /att/{sha} 다: 활성 계정이고 그 바이트를 참조하는 카드 · 판단이 있는 프로젝트를 볼 수 있을 때만 연다. 아니면 404(있는지도
// 말하지 않는다). 계정 없는 주체는 존재와 무관하게 401 이다. 쓰지 않는다.
func (a *Attachments) Open(ctx context.Context, sha string) (Opened, error) {
	p := principalOf(ctx)
	switch {
	case !auth.AccountPrincipal(p):
		return Opened{}, attErr(http.StatusUnauthorized, CodeLoginRequired, "첨부는 로그인한 계정만 본다")
	case !blob.ValidSHA(sha):
		return Opened{}, attErr(http.StatusNotFound, CodeNotFound, "그런 첨부가 없다")
	case a.vol == nil:
		return Opened{}, a.unavailable()
	}
	f, err := a.st.AttachmentFacts(ctx, sha, p.AccountID)
	if err != nil {
		return Opened{}, err
	}
	if !judge.AttachmentAccess(judge.UseGet, p, f) {
		return Opened{}, attErr(http.StatusNotFound, CodeNotFound, "그런 첨부가 없다")
	}
	_, mime, _, err := a.st.AttachmentInfo(ctx, sha)
	if err != nil {
		return Opened{}, err
	}
	file, info, err := a.vol.Open(sha)
	if err != nil {
		a.log.WarnContext(ctx, "참조된 첨부의 바이트가 자리에 없다", "sha", sha[:12], "error", err.Error())
		return Opened{}, attErr(http.StatusNotFound, CodeNotFound, "그런 첨부가 없다")
	}
	return Opened{File: file, Info: info, Mime: mime}, nil
}

// RefillResult 는 참조 채우기를 다시 돌린 결과다(쓰기 응답 머리 Fd-Attachment-Refs 와 같은 뜻).
type RefillResult struct {
	Added   int                       `json:"added"`
	Refused []store.AttachmentRefusal `json:"refused"`
}

// RefillRequest 는 복구 길의 대상이다: 항목(project · item_id) 또는 판단(judgment_id) 하나.
type RefillRequest struct {
	Project    string `json:"project"`
	ItemID     string `json:"item_id"`
	JudgmentID string `json:"judgment_id"`
}

// Refill 은 POST /api/v1/attachments/refs 다: 저장된 본문으로 참조 채우기만 다시 돌린다(본문 재전송 없는 복구 - 거절된 첨부를 다시 올린 뒤).
// 같은 결과를 되풀이해도 행이 늘지 않는다(ON CONFLICT).
func (a *Attachments) Refill(ctx context.Context, req RefillRequest) (RefillResult, error) {
	p := principalOf(ctx)
	if !auth.AccountPrincipal(p) {
		return RefillResult{}, attErr(http.StatusForbidden, CodeAccountOnly, "첨부 참조는 계정의 것이다(fd login)")
	}
	if a.st == nil {
		return RefillResult{}, a.unavailable()
	}
	item := req.Project != "" && req.ItemID != ""
	if item == (req.JudgmentID != "") || (!item && (req.Project != "" || req.ItemID != "")) {
		return RefillResult{}, attErr(http.StatusBadRequest, CodeBadRefTarget, "대상은 {project, item_id} 또는 {judgment_id} 하나다")
	}
	rctx, rep := store.WithAttachmentReport(ctx)
	if err := a.st.Tx(rctx, func(t *store.Tx) error {
		return t.RefillAttachmentRefs(req.Project, req.ItemID, req.JudgmentID)
	}); err != nil {
		return RefillResult{}, err
	}
	_, added, refused := rep.Snapshot()
	if refused == nil {
		refused = []store.AttachmentRefusal{}
	}
	return RefillResult{Added: added, Refused: refused}, nil
}

// takeSlot 은 올리기 자리 하나를 잡는다(전체 · 계정 몫). 못 잡으면 기다리지 않는다.
func (a *Attachments) takeSlot(account string) (func(), bool) {
	a.slotMu.Lock()
	if a.perAcct[account] >= AttachSlotsPerAccount {
		a.slotMu.Unlock()
		return nil, false
	}
	select {
	case a.slots <- struct{}{}:
	default:
		a.slotMu.Unlock()
		return nil, false
	}
	a.perAcct[account]++
	a.slotMu.Unlock()
	return func() {
		a.slotMu.Lock()
		if a.perAcct[account]--; a.perAcct[account] <= 0 {
			delete(a.perAcct, account)
		}
		<-a.slots
		a.slotMu.Unlock()
	}, true
}

// touch 는 HEAD 200 · PUT 이 짚은 sha 를 적는다 - 지우기 쓸기가 AttachTouchHold 동안 그 sha 를 건너뛴다(HEAD 200 을 보고 올리기를 건너뛴
// 클라이언트의 다음 쓰기가 참조를 만들기 전에 바이트가 지워지지 않게). 프로세스 안 기억이다 - 볼륨의 작성자는 이 프로세스 하나다.
func (a *Attachments) touch(sha string) {
	a.touchMu.Lock()
	a.touched[sha] = a.now()
	a.touchMu.Unlock()
}

func (a *Attachments) touchedRecently(sha string, now time.Time) bool {
	a.touchMu.Lock()
	defer a.touchMu.Unlock()
	at, ok := a.touched[sha]
	return ok && now.Sub(at) < AttachTouchHold
}

func (a *Attachments) pruneTouched(now time.Time) {
	a.touchMu.Lock()
	defer a.touchMu.Unlock()
	for sha, at := range a.touched {
		if now.Sub(at) >= AttachTouchHold {
			delete(a.touched, sha)
		}
	}
}

// SweepReport 는 쓸기 한 회차의 셈이다.
type SweepReport struct {
	Tmp, Marked, Deleted, Quarantined, Restored, Dropped int
}

// RunSweeper 는 서버 잠금 아래에서 지우기 쓸기를 돌린다(첫 회 1분 뒤, 그 뒤 every 마다). ctx 가 끝나면 돌아온다.
func (a *Attachments) RunSweeper(ctx context.Context, first, every time.Duration) {
	if a == nil || a.vol == nil {
		return
	}
	t := time.NewTimer(first)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		rep, err := a.SweepOnce(ctx)
		if err != nil {
			a.log.WarnContext(ctx, "첨부 쓸기 실패 - 다음 회차에 다시", "error", err.Error())
		} else if rep != (SweepReport{}) {
			a.log.InfoContext(ctx, "첨부 쓸기", "tmp", rep.Tmp, "marked", rep.Marked, "deleted", rep.Deleted,
				"quarantined", rep.Quarantined, "restored", rep.Restored, "dropped", rep.Dropped)
		}
		t.Reset(every)
	}
}

// SweepOnce 는 쓸기 한 회차다:
//  1. 죽은 올리기의 tmp(AttachTmpAge 넘음)를 지운다.
//  2. 참조 없는 첨부 행에 표시를 단다(전역 쓰기 잠금 아래 다시 재고).
//  3. 모든 행이 AttachUnrefHold 전에 표시된 sha 를 sha 잠금(TryLock) 아래 한 문장으로 지우고, 지운 행이 있고 커밋이 확정일 때만 바이트를
//     지운다. 최근에 짚인 sha 는 건너뛴다.
//  4. 하루 한 번: 행 없는 바이트를 격리하고(처음 본 시각을 이름에), 행이 다시 생긴 격리본은 해시를 재고 되돌리며, 격리 뒤 AttachUnrefHold 가
//     지난 것만 지운다.
func (a *Attachments) SweepOnce(ctx context.Context) (SweepReport, error) {
	var rep SweepReport
	if a == nil || a.vol == nil {
		return rep, nil
	}
	now := a.now()
	a.pruneTouched(now)
	var err error
	if rep.Tmp, err = a.vol.SweepTmp(now, AttachTmpAge); err != nil {
		return rep, err
	}
	if rep.Marked, err = a.st.MarkUnreferenced(ctx, now, attachMarkBatch); err != nil {
		return rep, err
	}
	cutoff := now.Add(-AttachUnrefHold)
	shas, err := a.st.ExpiredAttachments(ctx, cutoff, attachDeleteBatch)
	if err != nil {
		return rep, err
	}
	for _, sha := range shas {
		if a.touchedRecently(sha, now) {
			continue
		}
		unlock, ok := a.locks.TryLock(sha)
		if !ok {
			continue
		}
		// 커밋 결과 불명은 늘 오류와 함께 온다(store.TxSettled) - 오류면 바이트를 두므로 「확정일 때만」이 err == nil 하나로 선다.
		n, _, err := a.st.DeleteUnreferenced(ctx, sha, cutoff)
		if err == nil && n > 0 {
			if derr := a.vol.Delete(sha); derr != nil {
				err = derr
			} else {
				rep.Deleted++
			}
		}
		unlock()
		if err != nil {
			return rep, err
		}
	}
	if a.lastOrphan.IsZero() || now.Sub(a.lastOrphan) >= attachOrphanEvery {
		if err := a.sweepOrphans(ctx, now, &rep); err != nil {
			return rep, err
		}
		a.lastOrphan = now
	}
	return rep, nil
}

func (a *Attachments) sweepOrphans(ctx context.Context, now time.Time, rep *SweepReport) error {
	after := ""
	for {
		shas, err := a.vol.List(after, attachOrphanBatch)
		if err != nil {
			return err
		}
		for _, sha := range shas {
			if err := a.withTryLock(sha, func() error {
				stored, err := a.st.AttachmentStored(ctx, sha)
				if err != nil || stored {
					return err
				}
				rep.Quarantined++
				return a.vol.Quarantine(sha, now)
			}); err != nil {
				return err
			}
		}
		if len(shas) < attachOrphanBatch {
			break
		}
		after = shas[len(shas)-1]
	}
	orphans, err := a.vol.Orphans()
	if err != nil {
		return err
	}
	for _, o := range orphans {
		if err := a.withTryLock(o.SHA, func() error {
			stored, err := a.st.AttachmentStored(ctx, o.SHA)
			switch {
			case err != nil:
				return err
			case stored:
				ok, err := a.vol.RestoreOrphan(o)
				if ok {
					rep.Restored++
				}
				return err
			case now.Sub(o.Since) >= AttachUnrefHold:
				rep.Dropped++
				return a.vol.DropOrphan(o)
			}
			return nil
		}); err != nil {
			return err
		}
	}
	return nil
}

func (a *Attachments) withTryLock(sha string, fn func() error) error {
	unlock, ok := a.locks.TryLock(sha)
	if !ok {
		return nil
	}
	defer unlock()
	return fn()
}

// keyedLock 은 열쇠마다의 배타 잠금이다. Lock 은 문맥이 끝나면 기다림을 그만둔다.
type keyedLock struct {
	mu sync.Mutex
	m  map[string]*keyedEntry
}

type keyedEntry struct {
	ch   chan struct{}
	refs int
}

func (k *keyedLock) entry(key string) *keyedEntry {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.m == nil {
		k.m = map[string]*keyedEntry{}
	}
	e := k.m[key]
	if e == nil {
		e = &keyedEntry{ch: make(chan struct{}, 1)}
		k.m[key] = e
	}
	e.refs++
	return e
}

func (k *keyedLock) drop(key string, e *keyedEntry) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if e.refs--; e.refs == 0 {
		delete(k.m, key)
	}
}

// Lock 은 key 를 잡는다. 문맥이 끝나면 오류다.
func (k *keyedLock) Lock(ctx context.Context, key string) (func(), error) {
	e := k.entry(key)
	select {
	case e.ch <- struct{}{}:
		return func() { <-e.ch; k.drop(key, e) }, nil
	case <-ctx.Done():
		k.drop(key, e)
		return nil, ctx.Err()
	}
}

// TryLock 은 기다리지 않고 key 를 잡는다.
func (k *keyedLock) TryLock(key string) (func(), bool) {
	e := k.entry(key)
	select {
	case e.ch <- struct{}{}:
		return func() { <-e.ch; k.drop(key, e) }, true
	default:
		k.drop(key, e)
		return nil, false
	}
}
