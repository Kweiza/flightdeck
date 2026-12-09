package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/kweiza/flightdeck/internal/blob"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/service"
	"github.com/kweiza/flightdeck/internal/store"
)

// 첨부 표면(설계 「첨부」): PUT · HEAD /api/v1/attachments/{sha256} · POST /api/v1/attachments/refs · GET /att/{sha256}.
//
// ★ PUT 은 스트리밍이다 - 멱등 미들웨어의 본문 읽기(1 MiB 상한)를 건너뛰는 경로는 JudgeOwnBodyWrite 하나가 고른다. 다른 모든 경로 · 메서드의
// 1 MiB 상한은 그대로다.

// HeaderAttachments 는 첨부 표면의 능력 머리다. 사슬 맨 앞(withCapabilityMarks)이 첨부 경로 묶음의 모든 응답(게이트 401 · 한도 429 포함)에
// 단다. 클라이언트는 401 · 403 · 429 · 5xx 를 먼저 해석하고, 이 머리가 없는 404 만 「첨부를 모르는 옛 서버」로 읽는다.
const HeaderAttachments = "Fd-Attachments"

// HeaderAttachmentRefs 는 본문 쓰기의 참조 결과 머리다: `added=<n>` 뒤에 거절이 있으면 `; refused=<k>; first=<sha>:<code>,…`(first 는 앞
// AttachmentRefsHeaderSample 개). 크기가 유계다 - 거절 목록 전부는 POST /api/v1/attachments/refs 의 JSON 이 낸다(머리가 커지면 앞단 프록시가
// 이미 커밋된 쓰기의 응답을 버린다). att: 줄을 처리한 쓰기가 커밋됐을 때만 실린다. 멱등 재생 응답에는 없다(모름).
const HeaderAttachmentRefs = "Fd-Attachment-Refs"

// AttachmentRefsHeaderSample 은 결과 머리에 싣는 거절 표본의 최대 수다.
const AttachmentRefsHeaderSample = 4

// 본문 읽기 기한: 읽기마다 무진척 상한, 올리기 전체 상한. 시험이 줄인다(멈춘 송신 · 느린 송신을 끊는가).
var (
	uploadIdle  = 60 * time.Second
	uploadTotal = 30 * time.Minute
)

// uploadPrefix 는 올리기 경로의 앞이다(mux 의 `PUT /api/v1/attachments/{sha}` 와 같은 글).
const uploadPrefix = "/api/v1/attachments/"

// judgeAttachmentUpload 는 이 요청이 스트리밍 올리기인가다. 순수 함수다. mux 가 실제로 올리기 처리기로 보내는 꼴 - 이스케이프된 경로가
// 정확히 `/api/v1/attachments/<한 마디>` - 만 참이다: 빈 마디(`//`) · 꼬리 `/` · 깊은 마디 · `.` · `..`(mux 가 정리해 다른 곳으로 돌린다) ·
// 다른 메서드는 거짓이다(1 MiB 상한 그대로). 마디 꼴(64 소문자 hex)은 처리기가 본문을 읽기 전에 잰다(400 bad_sha256).
// ★ 빈 조각을 버리는 pathSegments 로 재지 않는다 - 그러면 꼬리 `/` · `//` 가 붙은, 처리기에 안 닿는 경로까지 면제된다.
// 부르는 자리는 JudgeOwnBodyWrite 하나다.
func judgeAttachmentUpload(method, escapedPath string) bool {
	if method != http.MethodPut || !strings.HasPrefix(escapedPath, uploadPrefix) {
		return false
	}
	seg := escapedPath[len(uploadPrefix):]
	return seg != "" && seg != "." && seg != ".." && !strings.Contains(seg, "/")
}

// AttachmentSurface 는 첨부 경로 묶음인가다(능력 머리를 다는 자리). 순수 함수다.
func AttachmentSurface(escapedPath string) bool {
	seg := pathSegments(escapedPath)
	return (len(seg) >= 3 && seg[0] == "api" && seg[1] == "v1" && seg[2] == "attachments") || (len(seg) >= 1 && seg[0] == "att")
}

// withCapabilityMarks 는 능력 머리가 있는 표면(첨부 경로 묶음 · 관측 경로)의 모든 응답에 그 머리를 단다 - 처리기 앞 층의 응답(401 · 403 ·
// 429 · 503)에도 실리게 사슬 맨 앞이다.
func (s *server) withCapabilityMarks(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if AttachmentSurface(r.URL.EscapedPath()) {
			w.Header().Set(HeaderAttachments, "1")
		}
		if r.URL.EscapedPath() == model.ObservationsPath || s.ownBody(r).Pattern == obsPattern {
			w.Header().Set(model.HeaderObservations, "1")
		}
		next.ServeHTTP(w, r)
	})
}

// withAttachmentRefs 는 쓰기 요청에 참조 결과 모음을 싣고, 응답 머리를 쓰는 순간 모인 결과를 Fd-Attachment-Refs 로 단다. 롤백된 쓰기의
// 결과는 모이지 않는다(store 가 커밋 뒤에만 옮긴다).
func (s *server) withAttachmentRefs(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !isWrite(r.Method) || s.ownBody(r).Own {
			next.ServeHTTP(w, r)
			return
		}
		ctx, rep := store.WithAttachmentReport(r.Context())
		next.ServeHTTP(&refsWriter{ResponseWriter: w, rep: rep}, r.WithContext(ctx))
	})
}

// AttachmentRefsHeader 는 참조 결과를 머리 값으로 옮긴다. 순수 함수다. 알릴 것이 없으면 빈 글이다. 거절은 개수와 앞 표본만 싣는다 - 값의
// 길이가 거절 수와 무관하게 유계다.
func AttachmentRefsHeader(seen bool, added int, refused []store.AttachmentRefusal) string {
	if !seen {
		return ""
	}
	v := "added=" + strconv.Itoa(added)
	if len(refused) > 0 {
		sample := refused[:min(len(refused), AttachmentRefsHeaderSample)]
		parts := make([]string, 0, len(sample))
		for _, x := range sample {
			parts = append(parts, x.SHA+":"+x.Code)
		}
		v += "; refused=" + strconv.Itoa(len(refused)) + "; first=" + strings.Join(parts, ",")
	}
	return v
}

type refsWriter struct {
	http.ResponseWriter
	rep  *store.AttachmentRefReport
	done bool
}

func (w *refsWriter) mark() {
	if w.done {
		return
	}
	w.done = true
	if v := AttachmentRefsHeader(w.rep.Snapshot()); v != "" {
		w.ResponseWriter.Header().Set(HeaderAttachmentRefs, v)
	}
}

func (w *refsWriter) WriteHeader(code int) { w.mark(); w.ResponseWriter.WriteHeader(code) }
func (w *refsWriter) Write(b []byte) (int, error) {
	w.mark()
	return w.ResponseWriter.Write(b)
}
func (w *refsWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// HeaderAttachmentError 는 첨부 거절의 오류 코드 머리다(attachFail). HEAD 응답에는 본문이 없어 코드를 머리로만 나른다 - 클라이언트는
// 코드 허용 목록으로만 문구를 짓는다(서버 글을 안 싣는다).
const HeaderAttachmentError = "Fd-Attachment-Error"

// attachFail 은 첨부 거절을 쓴다(Retry-After 가 있으면 머리로, 오류 코드는 늘 머리로).
func (s *server) attachFail(w http.ResponseWriter, r *http.Request, err error) {
	var ae *service.AttachmentError
	if errors.As(err, &ae) {
		if ae.RetryAfter > 0 {
			w.Header().Set("Retry-After", strconv.Itoa(ae.RetryAfter))
		}
		if ae.Code != "" {
			w.Header().Set(HeaderAttachmentError, ae.Code)
		}
	}
	s.fail(w, r, err)
}

// AttachmentLimits 는 GET /api/v1/attachments 의 응답이다: 종류 상한(머리 blob.HeaderLimits 와 같은 값).
type AttachmentLimits struct {
	Image int64 `json:"image"`
	Video int64 `json:"video"`
	File  int64 `json:"file"`
}

// handleAttachmentLimits 는 GET /api/v1/attachments 다: 종류 상한을 sha 없이 알린다(기기 쪽이 상한 초과 파일을 HEAD · PUT 없이 거른다).
// 존재 · 주체와 무관한 설정값만 싣는다. 첨부 자리가 꺼졌어도 상한은 알린다 - 올리기 거절은 HEAD · PUT 이 코드로 낸다.
func (s *server) handleAttachmentLimits(w http.ResponseWriter, r *http.Request) {
	l := s.attachments().Limits()
	if l.Max() <= 0 {
		l = blob.DefaultLimits
	}
	w.Header().Set(blob.HeaderLimits, blob.FormatLimits(l))
	s.writeJSON(w, r, http.StatusOK, AttachmentLimits{Image: l.Image, Video: l.Video, File: l.File})
}

// attachments 는 첨부 서비스다. 배선 안 된 조립은 첨부 자리가 없는 서비스다(attachments_off - 참조 채우기 복구는 원장만으로 돈다).
func (s *server) attachments() *service.Attachments {
	if s.opt.Attachments != nil {
		return s.opt.Attachments
	}
	if s.svc != nil {
		return s.svc.OffAttachments()
	}
	return service.OffAttachments(nil)
}

// errUploadDraining 은 드레인 통지로 끊은 올리기다.
var errUploadDraining = errors.New("서버가 내려가는 중이라 올리기를 끊었다")

// handlePutAttachment 는 PUT /api/v1/attachments/{sha256} 이다. 본문은 256 KiB 버퍼 하나로 흐르고(어디에도 모이지 않는다), 읽기마다
// 60초 무진척 · 전체 30분 기한이 걸리며, 드레인 통지면 곧바로 끊는다. 본문은 원시 바이트다 - identity 아닌 Content-Encoding 은 415 다
// (sha · 크기 · 머리 판정이 모두 받은 바이트 그대로를 잰다). 본문을 끝까지 안 읽고 답하는 모든 갈래(거절 · 본문 안 읽는 200)는 endUnread 를
// 거친다.
func (s *server) handlePutAttachment(w http.ResponseWriter, r *http.Request) {
	att := s.attachments()
	sha := r.PathValue("sha")
	rc := http.NewResponseController(w)
	if e := service.JudgeUploadStart(principal(r), sha, r.ContentLength, att.Limits()); e != nil {
		endUnread(w, rc, false)
		s.attachFail(w, r, e)
		return
	}
	if ce := strings.TrimSpace(r.Header.Get("Content-Encoding")); ce != "" && !strings.EqualFold(ce, "identity") {
		endUnread(w, rc, false)
		s.attachFail(w, r, &service.AttachmentError{Status: http.StatusUnsupportedMediaType, Code: service.CodeEncoding,
			Message: "첨부 본문은 원시 바이트다 - Content-Encoding 없이 보내라"})
		return
	}
	if err := rc.SetReadDeadline(time.Now().Add(uploadIdle)); err != nil {
		// 기한을 못 거는 연결로는 본문을 읽지 않는다(멈춘 송신이 자리를 영영 쥔다) - 닫힌 쪽이다.
		endUnread(w, rc, false)
		s.fail(w, r, fmt.Errorf("올리기 본문 읽기 기한을 못 걸었다: %w", err))
		return
	}
	body := &uploadBody{r: r.Body, rc: rc, end: time.Now().Add(uploadTotal)}
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		select {
		case <-s.draining:
			body.drained.Store(true)
			_ = rc.SetReadDeadline(time.Now())
		case <-stop:
		}
	}()
	res, err := att.Upload(r.Context(), sha, r.ContentLength, body)
	endUnread(w, rc, body.finished())
	if err != nil {
		if body.drained.Load() {
			s.attachFail(w, r, &service.AttachmentError{Status: http.StatusServiceUnavailable, Code: service.CodeDraining, RetryAfter: 2,
				Message: "서버가 내려가는 중이라 올리기를 끊었다 - 다시 올려라"})
			return
		}
		s.attachFail(w, r, err)
		return
	}
	status := http.StatusOK
	if res.Stored {
		status = http.StatusCreated
	}
	s.writeJSON(w, r, status, res)
}

// endUnread 는 본문을 끝까지(EOF) 안 읽고 답하는 올리기의 연결을 닫는 쪽으로 둔다: 읽기 기한을 지금으로 두고 Connection: close 를 단다.
// HTTP/1.1 서버는 처리기 뒤 응답 머리 앞에서 남은 본문(256 KiB 아래)을 버리려 읽는데, 그대로 두면 멈춘 · 느린 송신이 답을 무진척 기한(또는
// 기한을 걸기 전 거절이면 끝없이)만큼 늦춘다. 머리 판정 거절(422 · 413)도 머리 뒤 본문을 안 읽으므로 여기를 지난다. readToEOF 는 본문을
// 끝까지(EOF) 읽었는가다 - 그러면 연결을 그대로 쓴다. 관측 올리기의 본문 전 · 읽기 실패 거절도 이것을 지난다(obsRefuse).
func endUnread(w http.ResponseWriter, rc *http.ResponseController, readToEOF bool) {
	if readToEOF {
		return
	}
	w.Header().Set("Connection", "close")
	_ = rc.SetReadDeadline(time.Now())
}

// uploadBody 는 올리기 본문이다: 읽기마다 기한을 다시 걸고(멈춘 송신 끊기), 본문이 실제로 끝나면(EOF) 기한을 푼다(본문 뒤 연결 배경 읽기가
// 요청 문맥을 끊지 않게). 선언한 크기를 다 받았다고 풀지 않는다 - 저장기는 넘침을 재려 한 번 더 읽고, 끝 표시가 따로 오는 연결(HTTP/2 의
// END_STREAM)에서는 그 읽기가 기한 없이 자리를 쥔다. 읽기 오류(기한 · 끊김 · 드레인)로 끝나면 기한을 지금으로 둔다 - HTTP/1.1 서버는 처리기
// 뒤 응답 머리를 쓰기 전에 남은 본문(256 KiB 아래)을 버리려 읽는데, 기한을 풀면 멈춘 송신이 그 읽기에서 응답과 연결을 영영 쥔다(곧바로
// 실패하면 서버가 응답을 쓰고 연결을 닫는다). 드레인 표시가 서면 더 읽지 않는다.
type uploadBody struct {
	r       io.Reader
	rc      *http.ResponseController
	end     time.Time
	done    error // 본문을 끝낸 EOF · 오류(그 뒤로는 읽지 않고 같은 것을 낸다)
	drained atomic.Bool
}

// finished 는 본문을 끝까지(EOF) 읽었는가다(endUnread 의 판정).
func (b *uploadBody) finished() bool { return errors.Is(b.done, io.EOF) }

func (b *uploadBody) Read(p []byte) (int, error) {
	if b.drained.Load() {
		return 0, errUploadDraining
	}
	if b.done != nil {
		return 0, b.done
	}
	dl := time.Now().Add(uploadIdle)
	if dl.After(b.end) {
		dl = b.end
	}
	if err := b.rc.SetReadDeadline(dl); err != nil {
		return 0, err
	}
	n, err := b.r.Read(p)
	if err != nil {
		b.done = err
		end := time.Now() // 오류로 끝났다 - 연결을 다시 못 쓴다
		if errors.Is(err, io.EOF) {
			end = time.Time{}
		}
		_ = b.rc.SetReadDeadline(end)
	}
	return n, err
}

// handleHeadAttachment 는 HEAD /api/v1/attachments/{sha256} 이다: 200 = 다시 올릴 필요 없음, 404 = 올려라.
func (s *server) handleHeadAttachment(w http.ResponseWriter, r *http.Request) {
	if err := s.attachments().Head(r.Context(), r.PathValue("sha")); err != nil {
		s.attachFail(w, r, err)
		return
	}
	w.WriteHeader(http.StatusOK)
}

// handleRefillAttachments 는 POST /api/v1/attachments/refs 다: 저장된 본문으로 참조 채우기만 다시 돌린다.
func (s *server) handleRefillAttachments(w http.ResponseWriter, r *http.Request) {
	var req service.RefillRequest
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		s.writeError(w, r, badRequest(service.CodeBadRefTarget, "본문이 {project, item_id} 또는 {judgment_id} JSON 이 아니다", ""))
		return
	}
	res, err := s.attachments().Refill(r.Context(), req)
	if err != nil {
		s.attachFail(w, r, err)
		return
	}
	s.writeJSON(w, r, http.StatusOK, res)
}

// handleGetAtt 는 GET /att/{sha256} 이다(HEAD 도 같다). 권한(게이트 401 · 판정 404)이 ETag · Range 처리보다 먼저다 - 철회 뒤의 조건부
// 요청도 304 · 206 이 아니라 401 이다. 형식은 닫힌 표(blob.InlineType)로만 고르고, 표 밖은 내려받기다.
func (s *server) handleGetAtt(w http.ResponseWriter, r *http.Request) {
	sha := r.PathValue("sha")
	o, err := s.attachments().Open(r.Context(), sha)
	if err != nil {
		s.attachFail(w, r, err)
		return
	}
	defer o.File.Close()
	h := w.Header()
	for k, v := range AttachmentHeaders(sha, o.Mime) {
		h.Set(k, v)
	}
	http.ServeContent(w, r, "", time.Time{}, o.File)
}

// AttachmentHeaders 는 저장된 형식 mime 인 sha 의 내려받기 응답 머리다. 순수 함수다. 형식은 닫힌 표(blob.InlineType)로만 고르고, 모든 응답에
// nosniff · sandbox CSP · 같은 출처 CORP · no-referrer · 매번 다시 묻기(private, no-cache - 서버가 매번 권한을 잰다) · 내용 주소 ETag 를
// 싣는다. 인라인이 아니면 내려받기로만 열리고, 파일 이름은 `att-<sha 앞 12>` 에 잰 형식의 확장자(blob.DownloadExt - 닫힌 표)다.
func AttachmentHeaders(sha, mime string) map[string]string {
	contentType, inline := blob.InlineType(mime)
	disp := "inline"
	if !inline {
		disp = `attachment; filename="att-` + sha[:12] + blob.DownloadExt(mime) + `"`
	}
	return map[string]string{
		"Content-Type":                 contentType,
		"Content-Disposition":          disp,
		"X-Content-Type-Options":       "nosniff",
		"Content-Security-Policy":      "default-src 'none'; sandbox",
		"Cross-Origin-Resource-Policy": "same-origin",
		"Referrer-Policy":              "no-referrer",
		"Cache-Control":                "private, no-cache",
		"ETag":                         `"sha256-` + sha + `"`,
	}
}

// handleLegacyItems 는 GET /api/v1/attachments/legacy/items?project=&after= 다: 그 프로젝트의 열린 · 선점된 항목 가운데 본문에 이관 전
// 로컬 경로 줄이 남은 것의 한 쪽 - 본문 · 본문 해시(조건부 개정의 기대값) · 본문을 쓴 주체(fd attach --backfill 의 대상 고르기). after 는
// 앞 쪽의 next 다(안정 커서, 비면 처음부터). 읽기다. 마디 둘이라 HEAD /api/v1/attachments/{sha}(마디 하나)와 겹치지 않는다.
func (s *server) handleLegacyItems(w http.ResponseWriter, r *http.Request) {
	project, ok := s.requireQuery(w, r, "project", "어느 프로젝트의 항목인지 없이는 좌표가 없다.")
	if !ok {
		return
	}
	res, err := s.svc.LegacyAttachmentItems(r.Context(), project, r.URL.Query().Get("after"))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	s.writeJSON(w, r, http.StatusOK, res)
}
