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
	"strings"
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
//   - 용량은 quotaMu 하나가 본문 전 예약과 끝 판정(첫 행이면 size)을 줄 세운다. 예약은 끝 판정과 같은 잠금 안에서 돌려준다.
//   - 이 프로세스가 볼륨의 유일한 작성자다 - 볼륨 잠금(blob.OpenVolume)이 그것을 진다. 그 잠금은 진행 중인 올리기 · 쓸기가 모두 끝난 뒤에만
//     푼다(Close) - 먼저 풀면 다음 서버가 같은 자리를 열어 아직 도는 옛 올리기와 섞인다.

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
	// attachLockRetry 는 볼륨 잠금을 남이 쥐어(attachment_store_locked) 못 연 서버가 다시 잡아 보는 간격이다 - 옛 서버가 내려가면 재기동
	// 없이 첨부가 켜진다.
	attachLockRetry = 5 * time.Second
	// attachCloseWait 는 Close 가 진행 중인 올리기 · 쓸기를 기다리는 상한이다(끝 판정 기한 + 여유). 넘으면 볼륨 잠금을 풀지 않는다.
	attachCloseWait = attachSettleBudget + 15*time.Second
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
	CodeTimeout          = "attachment_timeout"
	// CodeSecretContent 는 본문 머리가 개인 키 · 비밀 값 꼴이라 받지 않은 올리기다(422). 기기 쪽이 같은 함수(blob.SecretHead)로 먼저
	// 거르므로 이것을 받는 것은 그 판정이 없는 옛 클라이언트다.
	CodeSecretContent = "attachment_secret_content"
	// CodeEncoding 은 identity 아닌 Content-Encoding 올리기다(415) - 본문은 원시 바이트다.
	CodeEncoding = "attachment_encoding"
	// CodePurgeReason 은 사유 없는 관리자 첨부 지우기다(400) - 되돌릴 수 없는 지우기라 사유가 감사 기록에 남는다.
	CodePurgeReason = "attachment_purge_reason"
	// CodePurgeBytesLeft 는 원장 행은 지웠는데 바이트를 다 못 지운 관리자 첨부 지우기다(500) - 같은 지우기를 다시 하면 남은 자리만 지운다.
	CodePurgeBytesLeft = "attachment_purge_bytes_left"
	// CodePurgeUnsafePlace 는 보관 자리의 부모 마디가 링크 · 디렉토리 아님이라 세지도 지우지도 않은 관리자 첨부 지우기다(409 -
	// blob.ErrUnsafePlace). 원장 행도 안 지운다 - 운영자가 자리를 고친 뒤 다시 센다.
	CodePurgeUnsafePlace = "attachment_purge_unsafe_place"
	// CodeLimitsInvalid 는 관리 화면의 상한 저장이 범위 밖 값을 낸 거절이다(400 - blob.CheckLimits). 기기 표면에는 안 나온다.
	CodeLimitsInvalid = "attachment_limits_invalid"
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
	st  *store.Store
	now func() time.Time
	log *slog.Logger

	// 볼륨 상태다. vol 이 nil 이면 code 가 까닭이다 - 잠김으로 못 연 서버는 RunSweeper 가 다시 잡아 vol 을 채우므로 mu 아래에서 읽는다.
	// draining 이면 새 올리기 · 쓸기를 받지 않고, inflight 가 진행 중인 올리기 · 쓸기다(Close 가 그것이 빈 뒤에만 볼륨 잠금을 푼다).
	mu       sync.Mutex
	vol      *blob.Volume
	code     string
	dir      string
	ledgerID string
	draining bool
	inflight sync.WaitGroup

	lockWait  time.Duration // 같은 sha 의 앞 일을 기다리는 상한(AttachLockWait - 시험이 줄인다)
	lockRetry time.Duration // 잠김 다시 잡기 간격(attachLockRetry)
	closeWait time.Duration // Close 의 기다림 상한(attachCloseWait)

	slots    chan struct{}
	slotMu   sync.Mutex
	perAcct  map[string]int
	locks    keyedLock
	quotaMu  sync.Mutex
	reserved int64

	touchMu sync.Mutex
	touched map[string]time.Time

	lastOrphan time.Time

	// 상한이다(attachment_limits.go). envLim 은 기동 환경이 정한 값, lim 은 지금 쓰는 값(자리의 LIMITS 가 있으면 그것)이다. limMu 아래에서만
	// 읽고 쓴다 - 관리 화면이 도는 서버에서 바꾼다.
	limMu    sync.Mutex
	limSetMu sync.Mutex // 상한 저장끼리 한 줄로 세운다(파일 쓰기 · 지금 값 바꾸기의 차례) - 올리기 판정이 쥐는 limMu 는 쓰기 Tx 동안 안 쥔다
	envLim   blob.Limits
	lim      blob.Limits
	limSaved bool
	limErr   string

	// scan 은 저장된 비밀 꼴 훑기다(운영은 blob.Volume.ScanSecrets - 시험이 디렉토리 실패 · 표지 실패를 넣는다).
	scan func(*blob.Volume, context.Context, func(string, blob.FailKind)) (blob.SecretScan, error)

	// seam 은 시험의 끼움 자리다(운영은 nil): 정해진 틈(seamPoint)마다 불린다 - rename 직후 중단 · 그 틈의 철회 · 경합을 재는 길이다.
	seam func(at seamPoint, sha string)
}

// seamPoint 는 시험이 끼어드는 틈이다.
type seamPoint int

const (
	seamAfterPut          seamPoint = iota // 바이트가 제자리에 선 뒤 · 행 Tx 앞(sha 잠금 안)
	seamAfterSettle                        // 행 Tx 가 끝난 뒤 · 응답 앞(sha 잠금 안)
	seamBeforeSweepDelete                  // 쓸기가 sha 잠금을 잡고 짚음을 다시 본 뒤 · 행 지우기 앞
	seamBeforePublish                      // 연 볼륨의 비밀 꼴 훑기가 끝난 뒤 · 내놓기 앞(sha 는 빈 글)
)

func (a *Attachments) at(p seamPoint, sha string) {
	if a.seam != nil {
		a.seam(p, sha)
	}
}

// OpenAttachments 는 첨부 서비스를 연다. dir 이 비면 첨부가 꺼진 서버다. 볼륨을 못 열면 서버는 그대로 뜨고 첨부만 멈춘다(까닭 코드 하나 -
// /healthz 의 attachments.code). 표지를 자동으로 고치지 않는다.
//
// 자리를 정한 서버는 원장의 첨부 관문(store.SetAttachmentGate)을 단다 - 볼륨이 멈춘 동안 본문의 att: 줄은 참조가 안 되고 거절 결과로 간다
// (읽을 수 없는 첨부가 더 연결되지 않게).
func (s *Service) OpenAttachments(ctx context.Context, dir string, lim blob.Limits) *Attachments {
	a := newAttachments(s, lim)
	if dir == "" {
		return a
	}
	a.dir = dir
	s.st.SetAttachmentGate(a.refStop)
	id, err := s.st.LedgerID(ctx)
	if err != nil {
		a.code = blob.CodeIO
		s.log.Error("원장 식별을 못 읽어 첨부를 멈춘다", "error", err.Error())
		return a
	}
	a.ledgerID = id
	a.open(ctx)
	return a
}

// open 은 볼륨을 연다(처음 · 잠김 뒤 다시). 못 열면 까닭 코드만 남긴다 - 바뀐 까닭만 로그에 싣는다(다시 잡기가 같은 줄을 되풀이하지 않게).
// 내려가는 중이면 연 볼륨을 곧바로 닫는다. 연 볼륨은 저장된 비밀 꼴을 뺀(holdSecrets) **뒤에만** 내놓는다 - 그 전에는 HEAD · 내려받기 ·
// 올리기가 볼륨을 못 보므로(첫 기동은 아직 안 듣고, 잠김 뒤 다시 잡기는 첨부만 503) 빼기 전의 키 파일이 한 번도 안 나간다. 빼기가 ctx 끝으로
// 멈추면(내려감) 상태를 안 바꾸고 볼륨만 닫는다.
func (a *Attachments) open(ctx context.Context) {
	vol, err := blob.OpenVolume(a.dir, a.ledgerID, func() (bool, error) { return a.st.HasAttachments(ctx) })
	if err == nil {
		err = a.holdSecrets(ctx, vol)
		a.at(seamBeforePublish, "")
		if err == nil {
			err = ctx.Err() // 내놓기 직전에 한 번 더 - 훑기 뒤 내려가기 시작했으면 내놓지 않는다
		}
		if err != nil {
			vol.Close()
			vol = nil
			if ctx.Err() != nil {
				return
			}
		}
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.draining {
		vol.Close()
		return
	}
	if err != nil {
		code := blob.CodeIO
		var oe *blob.OpenError
		if errors.As(err, &oe) {
			code = oe.Code
		}
		if code != a.code {
			a.log.Error("첨부 자리를 못 열어 첨부를 멈춘다(서버는 뜬다)", "code", code, "error", err.Error())
		}
		a.code = code
		return
	}
	if a.code != CodeAttachmentsOff {
		a.log.Info("첨부 자리를 다시 잡아 첨부가 켜졌다", "was", a.code)
	}
	a.loadLimits(vol)
	a.vol, a.code = vol, ""
}

// holdSecrets 는 막 연 볼륨(아직 아무도 못 본다 - sha 잠금이 필요 없다)에서 머리가 비밀 꼴인 저장된 바이트를 열람에서 뺀다
// (blob.Volume.ScanSecrets - 올리기 판정과 같은 blob.SecretHead, 파일마다 머리만 읽는다, 판마다 한 번). 0.95.5 전 옛 클라이언트가 올린
// 키 파일이다: 빠진 바이트는 HEAD · 내려받기가 404, 같은 주체의 다시 올리기는 본문을 읽어 422 attachment_secret_content 다.
//
// 운영자 기록: 뺀 수(도중에 멈춰도 그때까지 - 키를 바꿀지 알아야 한다), 파일마다 실패(sha 앞 12자 · 종류), 표지 실패. 내용 · 이름 · 원문
// 경로는 안 남긴다. 디렉토리를 못 읽으면 오류다 - 부른 쪽이 첨부를 멈춘다(훑지 못한 볼륨을 내놓지 않는다). 표지만 못 적었으면 내놓는다.
func (a *Attachments) holdSecrets(ctx context.Context, vol *blob.Volume) error {
	r, err := a.scan(vol, ctx, func(sha string, kind blob.FailKind) {
		if sha == "" {
			a.log.Warn("첨부 비밀 꼴 훑기: 디렉토리를 못 굳혔다 - 다음 기동에 다시 훑는다", "kind", string(kind))
			return
		}
		a.log.Warn("첨부 비밀 꼴 훑기: 파일 하나를 못 재거나 못 옮겼다 - 이번 기동 동안 열람에서 빼고 다음 기동에 다시 훑는다",
			"sha", sha[:12], "kind", string(kind))
	})
	if r.Skipped {
		return nil
	}
	if r.Held > 0 {
		a.log.Warn("저장돼 있던 첨부 가운데 머리가 개인 키 · 비밀 값 꼴인 것을 열람에서 뺐다(첨부 자리의 held/ - 지우지 않았다, 키를 바꿔라)",
			"held", r.Held, "scanned", r.Scanned)
	}
	if err != nil {
		return fmt.Errorf("저장된 첨부의 비밀 꼴 훑기 실패: %w", err)
	}
	if r.Held == 0 {
		a.log.Info("저장된 첨부의 비밀 꼴 훑기를 마쳤다", "scanned", r.Scanned)
	}
	if r.Failed > 0 {
		a.log.Warn("훑기에 실패가 있어 표지를 안 적었다 - 다음 기동에 다시 훑는다", "failed", r.Failed)
	}
	if r.MarkErr != nil {
		a.log.Warn("훑기 표지를 못 적었다 - 첨부는 켜고 다음 기동에 다시 훑는다", "error", r.MarkErr.Error())
	}
	return nil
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
	return &Attachments{st: s.st, envLim: lim, lim: lim, now: s.now, log: s.log, code: CodeAttachmentsOff, slots: make(chan struct{}, AttachSlots),
		perAcct: map[string]int{}, touched: map[string]time.Time{}, lockWait: AttachLockWait, lockRetry: attachLockRetry,
		closeWait: attachCloseWait, scan: (*blob.Volume).ScanSecrets}
}

// Drain 은 새 올리기 · 쓸기를 닫는다(올리기는 본문을 안 읽고 503 attachment_draining). 진행 중인 것은 그대로 끝난다. 여러 번 불러도 된다 -
// 서버의 드레인 통지(api 의 Drain)와 Close 가 부른다.
func (a *Attachments) Drain() {
	if a == nil {
		return
	}
	a.mu.Lock()
	a.draining = true
	a.mu.Unlock()
}

// Close 는 새 올리기 · 쓸기를 닫고(Drain), 진행 중인 올리기의 행 커밋 · 파일 정리와 쓸기가 끝난 **뒤에만** 볼륨 잠금을 푼다. closeWait 안에
// 안 끝나면 잠금을 쥔 채 돌아온다 - 프로세스가 끝날 때 커널이 풀고, 그때는 도는 고루틴도 함께 사라진다(풀린 자리를 옛 올리기가 만지는 틈이
// 없다). 여러 번 불러도 된다.
func (a *Attachments) Close() {
	if a == nil {
		return
	}
	a.Drain()
	done := make(chan struct{})
	go func() { a.inflight.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(a.closeWait):
		a.log.Error("진행 중인 첨부 올리기 · 쓸기가 끝나지 않아 볼륨 잠금을 쥔 채 내려간다 - 프로세스가 끝날 때 풀린다", "wait", a.closeWait.String())
		return
	}
	a.mu.Lock()
	vol := a.vol
	a.vol = nil
	if a.code == "" {
		a.code = CodeDraining
	}
	a.mu.Unlock()
	vol.Close()
}

// enter 는 볼륨을 쓰는 일(올리기 · 쓸기) 하나를 연다: 내려가는 중이면 503 attachment_draining, 볼륨이 없으면 그 까닭 거절이다. 끝나면 done
// 을 부른다(Close 가 그것을 기다린다).
func (a *Attachments) enter() (*blob.Volume, func(), error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	switch {
	case a.draining:
		return nil, nil, errDraining()
	case a.vol == nil:
		return nil, nil, unavailableFor(a.code)
	}
	a.inflight.Add(1)
	return a.vol, a.inflight.Done, nil
}

// current 는 읽기(HEAD · GET)가 쓸 볼륨이다 - 없으면 그 까닭 거절이다. 읽기는 파일을 안 바꾸므로 드레인 중에도 돈다.
func (a *Attachments) current() (*blob.Volume, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.vol == nil {
		return nil, unavailableFor(a.code)
	}
	return a.vol, nil
}

// refStop 은 원장의 첨부 관문이다(store.SetAttachmentGate): 자리를 정했는데 볼륨이 없으면(멈춤 · 잠김 · 내려감) 그 까닭 코드, 돌면 빈 글.
func (a *Attachments) refStop() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.vol != nil {
		return ""
	}
	return a.code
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
	a.mu.Lock()
	vol, code := a.vol, a.code
	a.mu.Unlock()
	if vol == nil {
		return AttachmentHealth{Code: code}
	}
	if a.Limits().Total == 0 {
		return AttachmentHealth{Code: CodeAttachmentsOff} // 열람은 돌지만 새 올리기는 503 이다(전체 상한 0)
	}
	return AttachmentHealth{OK: true}
}

// Usage 는 쓴 양(서로 다른 바이트의 합)이다 - 관리 화면의 첨부 줄. 원장이 없는 조립이면 0 이다.
func (a *Attachments) Usage(ctx context.Context) (int64, error) {
	if a == nil || a.st == nil {
		return 0, nil
	}
	return a.st.AttachmentUsed(ctx)
}

// unavailableFor 는 볼륨이 없는 서버의 거절이다(code 가 까닭).
func unavailableFor(code string) error {
	switch code {
	case CodeAttachmentsOff:
		return attErr(http.StatusServiceUnavailable, CodeAttachmentsOff, "이 서버는 첨부 자리가 정해지지 않았다(FD_ATTACH_DIR)")
	case CodeDraining:
		return errDraining()
	}
	return &AttachmentError{Status: http.StatusServiceUnavailable, Code: CodeStoreUnavailable, Reason: code,
		Message: "첨부 자리를 못 열어 첨부가 멈췄다 - /healthz 의 attachments.code 가 까닭이다", Current: map[string]string{"reason": code}}
}

// errDraining 은 내려가는 서버의 올리기 거절이다(클라이언트는 다시 올린다).
func errDraining() *AttachmentError {
	return &AttachmentError{Status: http.StatusServiceUnavailable, Code: CodeDraining, RetryAfter: 2,
		Message: "서버가 내려가는 중이라 올리기를 받지 않는다 - 다시 올려라"}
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
	lim := a.Limits() // 종류 판정은 이 요청이 시작한 때의 값 하나로 - 전체 용량은 예약 · 커밋이 그때의 값으로 다시 잰다
	if e := JudgeUploadStart(p, sha, size, lim); e != nil {
		return UploadResult{}, e
	}
	vol, done, err := a.enter()
	if err != nil {
		return UploadResult{}, err
	}
	defer done()
	if lim.Total == 0 {
		return UploadResult{}, attErr(http.StatusServiceUnavailable, CodeAttachmentsOff, "이 서버는 새 첨부를 받지 않는다(전체 상한 0)")
	}
	release, ok := a.takeSlot(p.AccountID)
	if !ok {
		return UploadResult{}, &AttachmentError{Status: http.StatusServiceUnavailable, Code: CodeBusy, RetryAfter: 5,
			Message: "동시 올리기 자리가 찼다 - 잠시 뒤 HEAD 부터 다시"}
	}
	defer release()
	unlock, err := a.lockSHA(ctx, sha)
	if err != nil {
		return UploadResult{}, err
	}
	defer unlock()

	f, err := a.st.AttachmentFacts(ctx, sha, p.AccountID)
	if err != nil {
		return UploadResult{}, err
	}
	if r, ok, err := a.alreadyMine(ctx, vol, p, f.Mine, sha, size); err != nil || ok {
		return r, err
	}
	res, err := a.reserve(ctx, f.Mine, size)
	if err != nil {
		return UploadResult{}, err
	}
	defer res.release()

	// 머리는 비밀 꼴 판정이 읽는 폭(blob.HeadScanLen - 종류 판정의 SniffLen 을 덮는다)만큼 다 읽는다. 두 판정이 모두 Put 앞이라 거절이면
	// tmp · 바이트 · 행이 하나도 안 생긴다.
	head := make([]byte, min(int64(blob.HeadScanLen), size))
	if _, err := io.ReadFull(body, head); err != nil {
		if errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF) {
			return UploadResult{}, attErr(http.StatusBadRequest, CodeSizeMismatch, "본문이 Content-Length 보다 짧다")
		}
		return UploadResult{}, putErr(fmt.Errorf("첨부 본문 읽기 실패: %w", err))
	}
	if blob.SecretHead(head) { // 이름을 바꾼 키 파일 - 기기 쪽 판정(attach)과 같은 함수다
		// 운영자가 옛 클라이언트를 짚도록 누가 · 무엇을만 남긴다(내용 · 이름은 남기지 않는다).
		a.log.WarnContext(ctx, "첨부 본문 머리가 비밀 꼴이라 거절했다", "account", p.AccountID, "sha", sha[:12])
		return UploadResult{}, attErr(http.StatusUnprocessableEntity, CodeSecretContent, "본문 앞이 개인 키 · 비밀 값 꼴이라 받지 않는다")
	}
	class, mime := blob.Sniff(head)
	if max := lim.For(class); size > max {
		return UploadResult{}, &AttachmentError{Status: http.StatusRequestEntityTooLarge, Code: CodeTooLarge,
			Message: "이 종류의 첨부 상한을 넘는다", Current: map[string]any{"class": class, "limit": max}}
	}
	// 제자리에 이미 바이트가 있었는가(sha 잠금 안 - 이 프로세스가 유일한 작성자다). 행이 안 서면 이 요청이 새로 만든 파일만 지운다.
	_, serr := vol.Stat(sha)
	existed := serr == nil
	// 앞 바이트를 다시 이어 Put 에 그대로 - 파일 · 해시 · 크기에 정확히 한 번 들어간다.
	if err := vol.Put(ctx, sha, io.MultiReader(bytes.NewReader(head), body), size); err != nil {
		return UploadResult{}, putErr(err)
	}
	a.at(seamAfterPut, sha)
	// 본문 뒤의 일은 요청 문맥과 떼고 짧은 기한으로 돈다 - 연결 배경 읽기가 요청 문맥을 끊어도 행 Tx · 정리가 선다.
	sctx, scancel := context.WithTimeout(context.WithoutCancel(ctx), attachSettleBudget)
	defer scancel()
	if err := a.settle(sctx, vol, res, existed, store.AttachmentRow{SHA: sha, Size: size, Mime: mime}); err != nil {
		return UploadResult{}, err
	}
	a.at(seamAfterSettle, sha)
	a.touch(sha)
	got, gotMime, _, err := a.st.AttachmentInfo(sctx, sha)
	if err != nil || got == 0 {
		got, gotMime = size, mime
	}
	return UploadResult{SHA: sha, Size: got, Mime: gotMime, Class: blob.ClassOf(gotMime), Stored: true}, nil
}

// lockSHA 는 sha 잠금을 잡는다 - 요청 문맥과 lockWait 가운데 먼저 끝나는 쪽까지 기다리고, 넘으면 503 attachment_busy 다.
func (a *Attachments) lockSHA(ctx context.Context, sha string) (func(), error) {
	lctx, cancel := context.WithTimeout(ctx, a.lockWait)
	defer cancel()
	unlock, err := a.locks.Lock(lctx, sha)
	if err != nil {
		return nil, &AttachmentError{Status: http.StatusServiceUnavailable, Code: CodeBusy, RetryAfter: 5,
			Message: "같은 첨부의 앞 일을 기다리다 끝났다 - 잠시 뒤 HEAD 부터 다시"}
	}
	return unlock, nil
}

// alreadyMine 은 이 주체가 이미 올렸고(mine) 바이트도 자리에 있으면 본문을 안 읽고 200 으로 끝낸다. 그 앞에 지금 자격을 다시 읽는다(대기
// 사이의 철회 · 끄기면 401).
func (a *Attachments) alreadyMine(ctx context.Context, vol *blob.Volume, p auth.Principal, mine bool, sha string, size int64) (UploadResult, bool, error) {
	if !mine {
		return UploadResult{}, false, nil
	}
	stored, mime, ok, err := a.st.AttachmentInfo(ctx, sha)
	if err != nil || !ok || stored != size {
		return UploadResult{}, false, err
	}
	if n, err := vol.Stat(sha); err != nil || n != size {
		return UploadResult{}, false, nil
	}
	if _, err := a.st.ActorNow(ctx, p, a.now()); err != nil {
		return UploadResult{}, false, err
	}
	a.touch(sha)
	return UploadResult{SHA: sha, Size: stored, Mime: mime, Class: blob.ClassOf(mime)}, true, nil
}

// reservation 은 본문 전 용량 예약 하나다. 한 번만 돌려준다.
type reservation struct {
	a    *Attachments
	n    int64
	done bool
}

// release 는 예약을 돌려준다(quotaMu 를 잡는다). 이미 돌려줬으면 아무것도 안 한다.
func (r *reservation) release() {
	r.a.quotaMu.Lock()
	defer r.a.quotaMu.Unlock()
	r.releaseLocked()
}

// releaseLocked 는 quotaMu 를 쥔 채 예약을 돌려준다.
func (r *reservation) releaseLocked() {
	if !r.done {
		r.a.reserved -= r.n
		r.done = true
	}
}

// reserve 는 본문 전 용량 판정이다: 쓴 양 + 진행 중 예약 + 이 올리기의 순증가가 상한을 넘으면 507. 순증가는 이 주체가 그 sha 의 행을 이미
// 가졌으면(mine - 그 행이 쓴 양에 이미 들었다: 잃은 바이트를 메우는 올리기) 0, 아니면 size 다. 남이 올린 sha 인지는 보지 않는다(있는 sha 만
// 통과시키면 꽉 찬 서버에서 남의 바이트 존재가 샌다).
func (a *Attachments) reserve(ctx context.Context, mine bool, size int64) (*reservation, error) {
	a.quotaMu.Lock()
	defer a.quotaMu.Unlock()
	used, err := a.st.AttachmentUsed(ctx)
	if err != nil {
		return nil, err
	}
	n := size
	if mine {
		n = 0
	}
	if total := a.Limits().Total; used+a.reserved+n > total {
		return nil, &AttachmentError{Status: http.StatusInsufficientStorage, Code: CodeQuota,
			Message: "서버 전체 첨부 용량을 넘는다", Current: map[string]any{"limit": total}}
	}
	a.reserved += n
	return &reservation{a: a, n: n}, nil
}

// settle 은 제자리에 선 바이트의 행을 쓴다. quotaMu 를 쥔 채 쓴 양을 다시 읽고, 쓰기 Tx 가 「첫 행이면 size」로 끝 판정을 한다 - 커밋까지
// 줄을 선다. 예약은 같은 잠금 안에서 돌려준다(커밋되면 행이 쓴 양에 들었다 - 잠금을 놓은 뒤까지 예약이 남으면 다음 올리기가 같은 바이트를
// 쓴 양과 예약으로 두 번 센다). 커밋이 확정되면 그 sha 의 격리본을 버린다. 행이 안 섰으면(용량 · 철회 · 확정 실패) dropIfUnowned 가
// 정리한다. 커밋 결과 불명이면 바이트 · 격리본을 둔다.
func (a *Attachments) settle(ctx context.Context, vol *blob.Volume, res *reservation, existed bool, row store.AttachmentRow) error {
	a.quotaMu.Lock()
	defer a.quotaMu.Unlock()
	defer res.releaseLocked()
	used, err := a.st.AttachmentUsed(ctx)
	if err != nil {
		return a.dropIfUnowned(ctx, vol, existed, row.SHA, err)
	}
	total := a.Limits().Total
	uncertain, err := a.st.TxSettled(ctx, func(t *store.Tx) error {
		_, err := t.PutAttachment(row, used, total)
		return err
	})
	switch {
	case err == nil:
		if derr := vol.DropOrphans(row.SHA); derr != nil {
			a.log.WarnContext(ctx, "첨부 격리본을 못 지웠다 - 쓸기가 거둔다", "sha", row.SHA[:12], "error", derr.Error())
		}
		return nil
	case uncertain:
		a.log.WarnContext(ctx, "첨부 행 커밋 결과를 모른다 - 바이트를 둔다", "sha", row.SHA[:12])
		return &AttachmentError{Status: http.StatusServiceUnavailable, Code: CodeResultUnknown, RetryAfter: 1,
			Message: "저장 결과를 확인하지 못했다 - HEAD 부터 다시 확인해라"}
	case errors.Is(err, store.ErrAttachmentQuota):
		return a.dropIfUnowned(ctx, vol, existed, row.SHA, &AttachmentError{Status: http.StatusInsufficientStorage, Code: CodeQuota,
			Message: "서버 전체 첨부 용량을 넘는다", Current: map[string]any{"limit": total}})
	}
	return a.dropIfUnowned(ctx, vol, existed, row.SHA, err)
}

// dropIfUnowned 는 행이 안 선 올리기의 바이트를 정리한다: 이 요청이 제자리를 새로 만들었고(existed 거짓) 그 sha 의 행이 하나도 없을 때만
// 지운다. 이미 있던 바이트(아직 격리 안 된 고아 · 남의 행이 가리키는 같은 바이트)는 둔다 - 고아면 쓸기가 처음 본 때부터 격리해 보존 기간을
// 지킨다. 격리본은 Put 이 안 건드렸으니 그대로 복구본이다. 정리를 못 하면 고아 쓸기가 거둔다. cause 를 그대로 낸다.
func (a *Attachments) dropIfUnowned(ctx context.Context, vol *blob.Volume, existed bool, sha string, cause error) error {
	if existed {
		return cause
	}
	if stored, err := a.st.AttachmentStored(ctx, sha); err == nil && !stored {
		if derr := vol.Delete(sha); derr != nil {
			a.log.WarnContext(ctx, "행이 안 선 첨부 바이트를 못 지웠다 - 고아 쓸기가 거둔다", "sha", sha[:12], "error", derr.Error())
		}
	}
	return cause
}

// putErr 는 볼륨 쓰기 오류를 표면 거절로 옮긴다. 본문 읽기 기한을 넘긴 송신(멈춤 · 끝 표시가 안 옴)은 408 이다. 그 밖의 본문 읽기 오류
// (끊김 · 드레인)는 그대로 낸다 - 응답을 받을 쪽이 없거나 처리기가 가른다.
func putErr(err error) error {
	switch {
	case errors.Is(err, os.ErrDeadlineExceeded):
		return attErr(http.StatusRequestTimeout, CodeTimeout, "올리기 본문이 기한 안에 끝나지 않았다 - 다시 올려라")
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
// 남의 것 · 행만 있고 바이트 없음이 한 답이다. 원장 · 볼륨에 쓰지 않는다(200 은 그 sha 를 프로세스 안에서 짚는다).
func (a *Attachments) Head(ctx context.Context, sha string) error {
	p := principalOf(ctx)
	switch {
	case !blob.ValidSHA(sha):
		return attErr(http.StatusBadRequest, CodeBadSHA, "경로의 sha256 은 64 자 소문자 hex 여야 한다")
	case !auth.AccountPrincipal(p):
		return attErr(http.StatusForbidden, CodeAccountOnly, "첨부는 계정의 것이다 - 계정 기기 토큰으로 물어라(fd login)")
	}
	vol, err := a.current()
	if err != nil {
		return err
	}
	// 사실 읽기 · 바이트 확인 · 짚음을 sha 잠금 안에서 한다 - 쓸기의 짚음 재검사 · 지우기도 같은 잠금 안이라, 이 200 뒤에 그 바이트를 곧바로
	// 지우는 틈이 없다.
	unlock, err := a.lockSHA(ctx, sha)
	if err != nil {
		return err
	}
	defer unlock()
	f, err := a.st.AttachmentFacts(ctx, sha, p.AccountID)
	if err != nil {
		return err
	}
	_, serr := vol.Stat(sha)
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
	}
	vol, err := a.current()
	if err != nil {
		return Opened{}, err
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
	file, info, err := vol.Open(sha)
	if err != nil {
		if vol.Held(sha) {
			a.log.InfoContext(ctx, "비밀 꼴 훑기가 열람에서 뺀 첨부는 내주지 않는다", "sha", sha[:12])
		} else {
			a.log.WarnContext(ctx, "참조된 첨부의 바이트가 자리에 없다", "sha", sha[:12], "error", err.Error())
		}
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
		return RefillResult{}, unavailableFor(CodeAttachmentsOff)
	}
	// 자리를 정했는데 볼륨이 멈췄으면 복구 길은 503 이다 - 읽을 수 없는 첨부를 더 잇지 않는다(본문 쓰기는 관문이 줄마다 거절한다).
	if code := a.refStop(); code != "" && code != CodeAttachmentsOff {
		return RefillResult{}, unavailableFor(code)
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

// RunSweeper 는 서버 잠금 아래에서 지우기 쓸기를 돌린다(첫 회 first 뒤, 그 뒤 every 마다). ctx 가 끝나면 돌아온다. 볼륨 잠금을 남이 쥐어
// 못 연 서버(attachment_store_locked)는 먼저 lockRetry 마다 다시 잡는다 - 옛 서버가 내려가면 재기동 없이 첨부가 켜진다. 다른 까닭으로 멈춘
// 서버는 고칠 것이 있으니(README 「첨부가 멈췄을 때」) 아무것도 안 한다. 다시 잡기도 서버 잠금 아래에서만 돈다(잠금을 잃은 서버가 볼륨을
// 잡지 않게).
func (a *Attachments) RunSweeper(ctx context.Context, first, every time.Duration) {
	if a == nil || !a.awaitVolume(ctx) {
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

// awaitVolume 은 볼륨이 열렸는가다. 잠김으로 못 열었으면 열릴 때까지(또는 ctx 가 끝날 때까지) lockRetry 마다 다시 잡는다.
func (a *Attachments) awaitVolume(ctx context.Context) bool {
	for {
		a.mu.Lock()
		vol, code, draining := a.vol, a.code, a.draining
		a.mu.Unlock()
		switch {
		case vol != nil:
			return true
		case code != blob.CodeLocked || draining || a.ledgerID == "":
			return false
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(a.lockRetry):
		}
		a.open(ctx)
	}
}

// SweepOnce 는 쓸기 한 회차다(진행 중인 일로 센다 - Close 가 끝나기를 기다린다. 멈춤 · 꺼짐 · 내려가는 중이면 아무것도 안 한다):
//  1. 죽은 올리기의 tmp(AttachTmpAge 넘음)를 지운다.
//  2. 참조 없는 첨부 행에 표시를 단다(전역 쓰기 잠금 아래 다시 재고).
//  3. 모든 행이 AttachUnrefHold 전에 표시된 sha 를 sha 잠금(TryLock) 아래 지운다(sweepExpired).
//  4. 하루 한 번: 행 없는 바이트를 격리한다(처음 본 시각을 이름에) - 제자리를 한 번 훑으며 묶음마다 취소를 본다.
//  5. 매 회차: 행이 다시 생긴 격리본은 해시를 재고 되돌리며, 격리 뒤 AttachUnrefHold 가 지난 것만 지운다(덤프를 되살린 뒤 GET 이 하루 동안
//     404 이지 않게).
func (a *Attachments) SweepOnce(ctx context.Context) (SweepReport, error) {
	var rep SweepReport
	if a == nil {
		return rep, nil
	}
	vol, done, err := a.enter()
	if err != nil {
		return rep, nil
	}
	defer done()
	now := a.now()
	a.pruneTouched(now)
	if rep.Tmp, err = vol.SweepTmp(now, AttachTmpAge); err != nil {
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
		if err := ctx.Err(); err != nil {
			return rep, err
		}
		deleted, err := a.sweepExpired(ctx, vol, sha, now, cutoff)
		if deleted {
			rep.Deleted++
		}
		if err != nil {
			return rep, err
		}
	}
	if a.lastOrphan.IsZero() || now.Sub(a.lastOrphan) >= attachOrphanEvery {
		if err := a.quarantineOrphans(ctx, vol, now, &rep); err != nil {
			return rep, err
		}
		a.lastOrphan = now
	}
	return rep, a.settleOrphans(ctx, vol, now, &rep)
}

// sweepExpired 는 만료된 sha 하나를 sha 잠금 아래에서 지운다. 짚음(HEAD 200 · PUT)은 잠금을 잡은 **뒤** 다시 본다 - HEAD 의 사실 읽기 · 짚음도
// 같은 잠금 안이라 「HEAD 200 을 낸 바이트를 곧바로 지우기」가 없다. 바쁘면(올리기 · HEAD 가 쥠) 다음 회차다. 지운 행이 있고 커밋이 확정일
// 때만 바이트를 지운다(커밋 결과 불명은 늘 오류와 함께 온다 - store.TxSettled).
func (a *Attachments) sweepExpired(ctx context.Context, vol *blob.Volume, sha string, now, cutoff time.Time) (bool, error) {
	unlock, ok := a.locks.TryLock(sha)
	if !ok {
		return false, nil
	}
	defer unlock()
	if a.touchedRecently(sha, now) {
		return false, nil
	}
	a.at(seamBeforeSweepDelete, sha)
	n, _, err := a.st.DeleteUnreferenced(ctx, sha, cutoff)
	if err != nil || n == 0 {
		return false, err
	}
	return true, vol.Delete(sha)
}

// quarantineOrphans 는 제자리에서 원장에 행이 없는 바이트를 격리한다. 제자리를 한 번 훑으며 유계 묶음으로 받는다(blob.Volume.Walk).
func (a *Attachments) quarantineOrphans(ctx context.Context, vol *blob.Volume, now time.Time, rep *SweepReport) error {
	return vol.Walk(ctx, attachOrphanBatch, func(shas []string) error {
		for _, sha := range shas {
			if err := a.withTryLock(sha, func() error {
				stored, err := a.st.AttachmentStored(ctx, sha)
				if err != nil || stored {
					return err
				}
				rep.Quarantined++
				return vol.Quarantine(sha, now)
			}); err != nil {
				return err
			}
		}
		return nil
	})
}

// settleOrphans 는 격리본마다 행이 다시 생겼으면 되돌리고(blob.Volume.RestoreOrphan - 해시를 잰다), 격리 뒤 AttachUnrefHold 가 지났으면 지운다.
func (a *Attachments) settleOrphans(ctx context.Context, vol *blob.Volume, now time.Time, rep *SweepReport) error {
	orphans, err := vol.Orphans()
	if err != nil {
		return err
	}
	for _, o := range orphans {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := a.withTryLock(o.SHA, func() error {
			stored, err := a.st.AttachmentStored(ctx, o.SHA)
			switch {
			case err != nil:
				return err
			case stored:
				ok, err := vol.RestoreOrphan(o)
				if ok {
					rep.Restored++
				}
				return err
			case now.Sub(o.Since) >= AttachUnrefHold:
				rep.Dropped++
				return vol.DropOrphan(o)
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
	// trace 는 시험의 끼움 자리다(운영은 nil): TryLock 이 잡아 보기 직전("try"), Lock 이 남이 쥔 열쇠를 기다리기 **시작할 때**("wait") 불린다 -
	// 경합 시험이 시간 대기 없이 그 순간에 맞춘다.
	trace func(ev, key string)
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
	default:
	}
	if k.trace != nil {
		k.trace("wait", key)
	}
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
	if k.trace != nil {
		k.trace("try", key)
	}
	e := k.entry(key)
	select {
	case e.ch <- struct{}{}:
		return func() { <-e.ch; k.drop(key, e) }, true
	default:
		k.drop(key, e)
		return nil, false
	}
}

// AttachmentPurgeResult 는 관리자 첨부 지우기 한 번의 결과다. Purged 가 거짓이면 세기만 했다(확인 화면) - Refusal 이 있으면 확인한 셈이
// 바뀌어 아무것도 안 지웠고 Counts 는 새 셈이다.
type AttachmentPurgeResult struct {
	SHA     string
	Counts  store.AttachmentPurgeCounts
	Bytes   blob.Presence
	Purged  bool
	Refusal string
}

// Purge 는 관리자 첨부 지우기다(설계 「첨부」의 「관리자 지우기」). seen 이 nil 이면 세기만 한다(확인 화면 - 아무것도 안 바꾼다). seen 이
// 있으면 그 셈(사람이 본 행 · 참조 수)으로 지운다:
//
//  1. 판정은 프로젝트 지우기와 같은 한 판정이다(auth.RequireProjectAdmin - 되돌릴 수 없는 지우기는 관리자의 브라우저 로그인만, 기기 토큰은
//     관리자 계정이어도 못 한다). 서비스 첫머리 · 쓰기 Tx 의 첫 일 · 멱등 재생이 같은 판정을 지난다.
//  2. 볼륨을 쓰는 일로 들어가(enter - 드레인이면 503) sha 잠금을 잡는다 - 그 sha 의 올리기 · HEAD · 쓸기가 행 지우기부터 바이트 지우기까지
//     못 끼어든다. 셈 · 바이트 자리도 그 잠금 아래에서 다시 잰다.
//  3. 원장 행(참조 · 첨부)과 감사 기록이 한 Tx 다(store.PurgeAttachment). Tx 안 셈이 본 셈과 다르면 아무것도 안 지우고 새 셈으로 확인을
//     다시 받는다.
//  4. 커밋이 확정된 **뒤에만** 바이트를 세 자리(제자리 · 격리본 · held/)에서 지운다. 결과 불명이면 바이트를 둔다(503 - 다시 세면 행 0 ·
//     바이트 있음으로 보이고, 그 지우기가 바이트를 마저 지운다).
//
// 본문의 att: 줄은 그대로 남는다(본문 · 개정 이력은 고치지 않는다) - 참조 · 첨부 행이 없으니 내려받기는 404 이고, 같은 바이트를 누군가 다시
// 올리기 전에는 참조가 다시 서지 않는다.
func (a *Attachments) Purge(ctx context.Context, sha, reason string, seen *store.AttachmentPurgeCounts) (AttachmentPurgeResult, error) {
	if err := auth.RequireProjectAdmin(principalOf(ctx)); err != nil {
		return AttachmentPurgeResult{}, err
	}
	switch {
	case !blob.ValidSHA(sha):
		return AttachmentPurgeResult{}, attErr(http.StatusBadRequest, CodeBadSHA, "sha256 은 64 자 소문자 hex 여야 한다")
	case strings.TrimSpace(reason) == "":
		return AttachmentPurgeResult{}, attErr(http.StatusBadRequest, CodePurgeReason, "되돌릴 수 없는 지우기다 - 왜 지우는지를 적어라. 감사 기록에 남는다")
	}
	if seen == nil {
		vol, err := a.current() // 세기는 읽기다 - 드레인 중에도 돈다
		if err != nil {
			return AttachmentPurgeResult{}, err
		}
		return a.purgeCount(ctx, vol, sha)
	}
	vol, done, err := a.enter()
	if err != nil {
		return AttachmentPurgeResult{}, err
	}
	defer done()
	unlock, err := a.lockSHA(ctx, sha)
	if err != nil {
		return AttachmentPurgeResult{}, err
	}
	defer unlock()
	out, err := a.purgeCount(ctx, vol, sha)
	if err != nil {
		return AttachmentPurgeResult{}, err
	}
	// 잠금을 잡은 뒤의 일은 요청 문맥과 뗀다 - 커밋한 뒤 연결이 끊겨도 바이트 지우기까지 간다.
	sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), attachSettleBudget)
	defer cancel()
	purged, uncertain, err := a.st.PurgeAttachment(sctx, store.AttachmentPurge{SHA: sha, Seen: *seen, Reason: strings.TrimSpace(reason),
		Bytes: map[string]any{"placed": out.Bytes.Placed, "orphans": out.Bytes.Orphans, "held": out.Bytes.Held}},
		store.Actor{Principal: principalOf(ctx), Permit: auth.RequireProjectAdmin},
		// PURGED 표지는 주체 재판정 · 셈 대조를 지난 뒤, 행을 지우기 직전에 같은 잠금 아래에서 적는다 - 덤프 뒤 첨부 사본이 이 sha 를
		// 사본에서도 지운다(blob 의 purge.go 머리말). 거절된 지우기는 표지를 남기지 않고, 못 적으면 아무것도 안 지운다. 적은 뒤 커밋이
		// 서지 않아도 해가 없다: 사본은 원천 sha256/ 에 바이트가 남아 있는 sha 를 지우지 않는다.
		func() error {
			if err := vol.MarkPurged(sha); err != nil {
				if errors.Is(err, blob.ErrUnsafePlace) {
					return unsafePlace()
				}
				return fmt.Errorf("첨부 지우기 표지(PURGED) 쓰기 실패: %w", err)
			}
			return nil
		})
	var changed *store.AttachmentPurgeChangedError
	switch {
	case errors.As(err, &changed):
		out.Counts, out.Refusal = changed.Counts, changed.Error()
		return out, nil
	case uncertain:
		a.log.WarnContext(ctx, "첨부 지우기 커밋 결과를 모른다 - 바이트를 둔다", "sha", sha[:12])
		return AttachmentPurgeResult{}, &AttachmentError{Status: http.StatusServiceUnavailable, Code: CodeResultUnknown, RetryAfter: 1,
			Message: "지우기 결과를 확인하지 못했다 - 바이트는 그대로 두었다. 다시 세어 확인해라"}
	case err != nil:
		return AttachmentPurgeResult{}, err
	}
	out.Counts, out.Purged = purged, true
	if err := vol.Purge(sha); errors.Is(err, blob.ErrUnsafePlace) {
		a.log.ErrorContext(ctx, "첨부 행은 지웠는데 보관 자리에 링크가 생겨 바이트를 안 지웠다 - 자리를 고친 뒤 같은 지우기를 다시 해라", "sha", sha[:12])
		return AttachmentPurgeResult{}, attErr(http.StatusInternalServerError, CodePurgeBytesLeft,
			"원장 행은 지웠는데 첨부 자리의 보관 경로에 링크가 있어 바이트를 지우지 않았다 - 자리를 고친 뒤 같은 sha 로 다시 지운다")
	} else if err != nil {
		a.log.ErrorContext(ctx, "첨부 행은 지웠는데 바이트를 다 못 지웠다 - 같은 지우기를 다시 해라", "sha", sha[:12], "error", err.Error())
		return AttachmentPurgeResult{}, attErr(http.StatusInternalServerError, CodePurgeBytesLeft,
			"원장 행은 지웠는데 첨부 바이트를 다 못 지웠다 - 같은 sha 로 다시 지우면 남은 바이트만 지운다(서버 로그에 까닭)")
	}
	a.log.InfoContext(ctx, "관리자가 첨부를 지웠다", "sha", sha[:12], "rows", purged.Rows, "refs", purged.Refs)
	return out, nil
}

// unsafePlace 는 보관 자리의 부모 마디가 링크 · 디렉토리 아님이라 세기 · 지우기를 안 하는 거절이다(원장 행도 안 지운다).
func unsafePlace() error {
	return attErr(http.StatusConflict, CodePurgeUnsafePlace,
		"첨부 자리의 보관 경로(sha256/ · orphan/ · held/)에 링크이거나 디렉토리 아닌 마디가 있어 세지도 지우지도 않았다 - 운영자가 자리를 고친 뒤 다시 센다")
}

// purgeCount 는 지울 원장 행과 바이트 자리를 센다. 둘 다 없으면 404 다(없는 sha 에 확인 단추를 내지 않는다).
func (a *Attachments) purgeCount(ctx context.Context, vol *blob.Volume, sha string) (AttachmentPurgeResult, error) {
	c, err := a.st.AttachmentPurgeCounts(ctx, sha)
	if err != nil {
		return AttachmentPurgeResult{}, err
	}
	b, err := vol.Presence(sha)
	switch {
	case errors.Is(err, blob.ErrUnsafePlace):
		return AttachmentPurgeResult{}, unsafePlace()
	case err != nil:
		return AttachmentPurgeResult{}, fmt.Errorf("첨부 바이트 자리 읽기 실패: %w", err)
	}
	if c.Empty() && !b.Any() {
		return AttachmentPurgeResult{}, attErr(http.StatusNotFound, CodeNotFound, "그런 첨부가 없다(원장 행도 바이트도 없다)")
	}
	return AttachmentPurgeResult{SHA: sha, Counts: c, Bytes: b}, nil
}
