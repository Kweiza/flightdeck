// Package attach 는 기기 쪽 첨부 올리기다(스펙 4.6.1 · 설계 mu-att-client). 쓰기 본문의 `그림|영상|파일: <로컬 경로>` 줄을 그 세션 몫 허용
// 뿌리 안 파일일 때만 같은 핸들로 판정 · 사본 · 해시 · 올리기 한 뒤 `att:sha256:<hex> <이름>` 참조로, 못 올리면 `(못 올림: <이름>, <사유>)`
// 로 바꾼다. 어느 쪽이든 로컬 경로는 본문에 안 남는다.
//
// 이 꾸러미는 전송을 모른다 - 서버 왕복은 Server 면(cmd/fd 의 Client 가 단다)으로, git 무시 판정은 Ignore 함수로 받는다.
package attach

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/kweiza/flightdeck/internal/blob"
	"github.com/kweiza/flightdeck/internal/board"
)

// DefaultCopyBudget 은 한 쓰기의 사본 바이트 합계 기본 상한이다(1 GiB).
const DefaultCopyBudget int64 = 1 << 30

// Server 는 첨부 서버 왕복이다. 오류는 아래 갈래(ErrOldServer · ErrUnreachable · ErrUnknown · ErrRefused · *ServerError)로 낸다.
type Server interface {
	// Limits 는 종류 상한이다(sha 를 안 보낸다). 첨부를 아는 서버인데 상한을 모르면(0.88.0) blob.DefaultLimits 와 nil.
	Limits(ctx context.Context) (blob.Limits, error)
	// Head 는 이 주체가 그 sha 를 이미 올렸거나 볼 수 있는가다(200 참 · 404 거짓).
	Head(ctx context.Context, sha string) (bool, error)
	// Put 은 본문 size 바이트를 올린다.
	Put(ctx context.Context, sha string, body io.Reader, size int64) error
}

// 서버 왕복 오류 갈래.
var (
	ErrOldServer   = errors.New("서버가 첨부를 모른다(능력 머리 없음)")
	ErrUnreachable = errors.New("서버에 닿지 않았다")
	ErrUnknown     = errors.New("보낸 뒤 응답을 잃었다")
	ErrRefused     = errors.New("이 서버로 보내지 않는다(전송 거절)")
)

// ServerError 는 첨부 서버의 상태 거절이다. Code 는 머리 Fd-Attachment-Error(또는 본문 code)의 값이다.
type ServerError struct {
	Status     int
	Code       string
	RetryAfter time.Duration
}

func (e *ServerError) Error() string { return fmt.Sprintf("첨부 서버 %d %s", e.Status, e.Code) }

// Outcome 은 줄 하나의 결과다.
type Outcome string

const (
	Uploaded Outcome = "새로 올림"
	Present  Outcome = "이미 있음"
	Failed   Outcome = "못 올림"
)

// Entry 는 바꾼 줄 하나다. Local 은 적힌 경로(편 꼴)이고 **이 기기 화면에만** 쓴다(본문 · 로그 · MCP 결과에는 안 싣는다).
type Entry struct {
	Kind    string
	Name    string
	Local   string
	SHA     string
	Class   blob.Class // 올린 바이트의 종류(못 올렸으면 빈 글)
	Outcome Outcome
	Reason  string
}

// KindOf 는 종류의 줄 머리다(그림 · 영상 · 그 밖은 파일).
func KindOf(c blob.Class) string {
	switch c {
	case blob.ClassImage:
		return "그림"
	case blob.ClassVideo:
		return "영상"
	}
	return "파일"
}

// Env 는 한 쓰기의 바꾸기 환경이다.
type Env struct {
	Scope  Scope
	Home   string
	TmpDir string // 비공개 사본 자리(이 기기 상태 디렉토리 아래, 0700)
	Server Server
	// Ignore 는 worktree 에서 리터럴 상대 경로 rel 이 git 무시 대상인가다. nil 이면 판정 못 함(닫힌 쪽 - 그 파일은 못 올림).
	Ignore func(ctx context.Context, worktree, rel string) (bool, error)
	// Deadline 은 이 쓰기의 올리기 전체 기한이다(영값이면 문맥 기한만).
	Deadline   time.Time
	OpenBudget time.Duration // 파일 하나 열기 예산(0 이면 2초)
	// CopyBudget 은 한 쓰기에서 비공개 사본으로 뜰 바이트 합계 상한이다(0 이면 DefaultCopyBudget). 넘는 파일은 사본 전에 못 올림.
	CopyBudget int64
	Log        *slog.Logger
}

// 시험 끼움 자리(바꿔치기 경합을 결정적으로 잰다). 운영에서는 nil 이다.
var (
	seamBeforeOpen func(path string)
	seamAfterJudge func(path string)
	seamAfterCopy  func(path string)
	seamBeforePut  func(sha string)
	// openFn 은 파일 열기다(시험이 실제 장치 핸들을 끼워 fstat 갈래에 닿게 바꾼다).
	openFn = openFile
)

// localResult 는 파일 하나의 로컬 판정 · 사본 결과다(적힌 경로마다 한 번).
type localResult struct {
	reason string
	sha    string
	class  blob.Class
	size   int64
	snap   *os.File
}

// serverResult 는 sha 하나의 서버 결과다(sha 마다 한 번).
type serverResult struct {
	outcome Outcome
	reason  string
}

// Run 은 한 쓰기(본문 칸 여럿)의 바꾸기다. 같은 경로 · 같은 sha 는 한 번만 판정 · 올린다. 쓴 뒤 Close 로 사본을 닫는다.
type Run struct {
	env     Env
	prep    *prepared
	local   map[string]*localResult
	server  map[string]*serverResult
	limits  *blob.Limits
	limErr  error
	stopped string // 이 쓰기의 남은 서버 왕복을 멈춘 사유
	copied  int64  // 이 쓰기에서 사본으로 뜬 바이트(CopyBudget)
	entries []Entry
}

// NewRun 은 바꾸기 하나를 연다.
func NewRun(env Env) *Run {
	if env.OpenBudget <= 0 {
		env.OpenBudget = 2 * time.Second
	}
	if env.CopyBudget <= 0 {
		env.CopyBudget = DefaultCopyBudget
	}
	if env.Log == nil {
		env.Log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	return &Run{env: env, local: map[string]*localResult{}, server: map[string]*serverResult{}}
}

// Entries 는 바꾼 줄들이다(적힌 순서).
func (r *Run) Entries() []Entry { return r.entries }

// Close 는 사본을 닫는다(사본은 만든 즉시 이름을 지웠다 - 닫으면 사라진다).
func (r *Run) Close() {
	for _, l := range r.local {
		if l.snap != nil {
			_ = l.snap.Close()
			l.snap = nil
		}
	}
}

// Candidates 는 본문에 바꿀 줄이 있는가다(경로 꼴 값이 하나라도). 순수 함수다 - 바꿀 것이 없으면 아무 일도 안 한다(GET · 열기 0).
func Candidates(body string) bool {
	for _, d := range board.MediaDirectives(body) {
		if k := classify(body[d.ValStart:d.ValEnd]); k == valuePath || k == valueFix {
			return true
		}
	}
	return false
}

// Body 는 본문 하나를 바꾼다. keep 은 지금 본문(amend 의 개정 전 본문)이다 - 그 본문에 있던 규약 줄 글자 그대로의 줄은 있던 횟수만큼
// 그대로 둔다(다중집합). 서로 다른 첨부 sha 는 본문 하나에 board.AttachmentRefsMax 개까지다(넘는 새 줄은 못 올림).
func (r *Run) Body(ctx context.Context, body, keep string) string {
	return r.body(ctx, body, keep, false)
}

// Backfill 은 이관 전 본문 하나를 바꾼다(fd attach --backfill): Body 와 같은 줄 찾기 · 판정 · 올리기인데 **경로 값 줄만** 다루고, 못 올린
// 경로 줄은 글자 그대로 둔다(못 올림 줄로 안 바꾼다 - 그 기기에 없는 파일 · 허용 밖은 다른 기기 · 다른 허용으로 다시 할 수 있게). 참조 ·
// 못 올림 · URL 줄과 머리-콜론 줄바꿈 꼴의 비경로 줄은 안 건드린다.
func (r *Run) Backfill(ctx context.Context, body string) string { return r.body(ctx, body, "", true) }

func (r *Run) body(ctx context.Context, body, keep string, backfill bool) string {
	ds := board.MediaDirectives(body)
	if len(ds) == 0 {
		return body
	}
	kept := map[string]int{}
	for _, d := range board.MediaDirectives(keep) {
		kept[keep[d.Key:d.ValEnd]]++
	}
	refs := map[string]bool{}
	for _, d := range ds {
		if sha, _, ok := board.AttachmentValue(body[d.ValStart:d.ValEnd]); ok {
			refs[sha] = true
		}
	}
	var b strings.Builder
	last := 0
	for _, d := range ds {
		span, val := body[d.Key:d.ValEnd], body[d.ValStart:d.ValEnd]
		line := ""
		switch {
		case kept[span] > 0:
			kept[span]--
			continue
		case backfill && classify(val) != valuePath:
			continue
		case classify(val) == valueFix:
			fixed, _ := Normalize(val)
			line = d.Kind + ": " + fixed // 받은 참조 · 못 올림 줄 속 이름 · 사유를 엄격 꼴로(P4)
		case classify(val) != valuePath:
			if !strings.ContainsAny(span, "\r\n") {
				continue
			}
			line = d.Kind + ": " + val // 머리-콜론 줄바꿈 꼴은 한 줄로 접는다(보드 · 서버가 한 줄 꼴만 참조로 읽는다)
		default:
			line = r.rewrite(ctx, d.Kind, val, refs)
			if backfill && r.entries[len(r.entries)-1].Outcome == Failed {
				continue
			}
		}
		b.WriteString(body[last:d.Key])
		b.WriteString(line)
		last = d.ValEnd
	}
	b.WriteString(body[last:])
	return b.String()
}

// rewrite 는 경로 값 줄 하나를 바꾼 줄이다.
func (r *Run) rewrite(ctx context.Context, kind, val string, refs map[string]bool) string {
	name := BaseName(unquote(strings.TrimSpace(val)))
	path, ok := expandPath(val, r.env.Home)
	if !ok {
		if !osSupported {
			return r.failed(kind, name, "", ReasonOS)
		}
		return r.failed(kind, name, "", ReasonNotAbsolute)
	}
	line, _ := r.upload(ctx, kind, name, path, refs)
	return line
}

// One 은 파일 하나를 올린 줄과 그 결과다(fd attach - 본문 파서를 거치지 않는다, P14). path 는 절대 경로 하나다(줄바꿈 든 값은 거절).
func (r *Run) One(ctx context.Context, kind, path string) (string, Entry) {
	name := BaseName(path)
	switch {
	case strings.ContainsAny(path, "\r\n"):
		r.failed(kind, name, "", ReasonNotAbsolute)
	case !strings.HasPrefix(path, "/"):
		r.failed(kind, name, "", ReasonNotAbsolute)
	default:
		r.upload(ctx, kind, name, cleanPath(path), map[string]bool{})
	}
	e := r.entries[len(r.entries)-1]
	if e.Outcome == Failed {
		return FailLine(kind, e.Name, e.Reason), e
	}
	return RefLine(kind, e.SHA, e.Name), e
}

func (r *Run) failed(kind, name, local, why string) string {
	r.entries = append(r.entries, Entry{Kind: kind, Name: name, Local: local, Outcome: Failed, Reason: why})
	return FailLine(kind, name, why)
}

// upload 는 절대 경로 path 하나를 판정 · 올린 줄이다. ★ 서로 다른 sha 64개 판정은 사본 **전에** 한다(아직 판정 안 한 경로는 열지도
// 않는다 - P13), 사본은 서버 결과가 나오면 곧바로 닫는다.
func (r *Run) upload(ctx context.Context, kind, name, path string, refs map[string]bool) (string, bool) {
	if !osSupported {
		return r.failed(kind, name, path, ReasonOS), false
	}
	if _, seen := r.local[path]; !seen && len(refs) >= board.AttachmentRefsMax {
		return r.failed(kind, name, path, ReasonOverCount), false
	}
	l := r.localOf(ctx, path)
	if l.reason != "" {
		return r.failed(kind, name, path, l.reason), false
	}
	if !refs[l.sha] && len(refs) >= board.AttachmentRefsMax {
		return r.failed(kind, name, path, ReasonOverCount), false
	}
	s := r.serverOf(ctx, l)
	if l.snap != nil {
		_ = l.snap.Close()
		l.snap = nil
	}
	if s.reason != "" {
		return r.failed(kind, name, path, s.reason), false
	}
	refs[l.sha] = true
	r.entries = append(r.entries, Entry{Kind: kind, Name: name, Local: path, SHA: l.sha, Class: l.class, Outcome: s.outcome})
	return RefLine(kind, l.sha, name), true
}

func (r *Run) localOf(ctx context.Context, path string) *localResult {
	if l, ok := r.local[path]; ok {
		return l
	}
	l := r.judgeLocal(ctx, path)
	r.local[path] = l
	return l
}

// judgeLocal 은 파일 하나의 로컬 판정이다: 어휘 거름 → 적힌 경로 거절 규칙 → O_NOFOLLOW 열기 → fstat(일반 파일 · nlink 1) → 핸들 실경로로
// 뿌리 판정 · 거절 규칙 → (스크래치 안 저장소면) git 무시 → 상한 → 비공개 사본 → 같은 핸들 다시 fstat → 사본 머리 비밀 꼴 → 종류 · 해시. 서버 왕복은 없다.
func (r *Run) judgeLocal(ctx context.Context, path string) *localResult {
	if r.prep == nil {
		r.prep = prepare(r.env.Scope, r.env.Home)
	}
	p := r.prep
	if ok, why := p.lexical(path); !ok {
		switch {
		case why != "":
			return &localResult{reason: why}
		case inRepo(path):
			return &localResult{reason: ReasonRepo}
		}
		return &localResult{reason: ReasonOutside}
	}
	if why := r.denied(path, false); why != "" {
		return &localResult{reason: why}
	}
	if seamBeforeOpen != nil {
		seamBeforeOpen(path)
	}
	f, err := r.open(ctx, path)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return &localResult{reason: ReasonTimeout}
		}
		return &localResult{reason: openErrReason(err)}
	}
	defer f.Close()
	st, err := statFile(f)
	switch {
	case err != nil:
		return &localResult{reason: statErrReason(err)}
	case !st.regular:
		return &localResult{reason: ReasonNotRegular}
	case st.nlink != 1:
		return &localResult{reason: ReasonHardLink}
	}
	real, err := realPath(f)
	if err != nil {
		return &localResult{reason: ReasonNoRealPath}
	}
	m, why := p.judge(real)
	if why != "" {
		return &localResult{reason: why}
	}
	if why := r.denied(real, true); why != "" {
		return &localResult{reason: why}
	}
	if m.kind != rootAttach {
		wt, werr := gitWorktree(real, m.base)
		if werr != nil {
			return &localResult{reason: ReasonIgnoreUnsure}
		}
		if wt != "" {
			if r.env.Ignore == nil {
				return &localResult{reason: ReasonIgnoreUnsure}
			}
			ign, err := r.env.Ignore(ctx, wt, strings.TrimPrefix(real, wt+"/"))
			switch {
			case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
				return &localResult{reason: ReasonTimeout} // 판정 못 함이 아니라 시간이 모자랐다 - 다시 할 사유
			case err != nil:
				return &localResult{reason: ReasonIgnoreUnsure}
			case ign:
				return &localResult{reason: ReasonIgnored}
			}
		}
	}
	if seamAfterJudge != nil {
		seamAfterJudge(path)
	}
	if st.size == 0 {
		return &localResult{reason: ReasonEmpty}
	}
	lim, lerr := r.limitsOf(ctx)
	if lerr != nil {
		return &localResult{reason: r.stopReason(lerr)}
	}
	if st.size > lim.Max() {
		return &localResult{reason: overReason(lim, "")}
	}
	if r.copied+st.size > r.env.CopyBudget {
		return &localResult{reason: ReasonCopyBudget}
	}
	r.copied += st.size
	cctx, cancel := r.localCtx(ctx)
	defer cancel()
	snap, err := snapshot(cctx, f, st, r.env.TmpDir)
	if err != nil {
		switch {
		case errors.Is(err, errChanged):
			return &localResult{reason: ReasonChanged}
		case cctx.Err() != nil:
			return &localResult{reason: ReasonTimeout}
		}
		return &localResult{reason: ReasonNoCopy}
	}
	if seamAfterCopy != nil {
		seamAfterCopy(path)
	}
	if st2, err := statFile(f); err != nil || st2.size != st.size || st2.mtimeNS != st.mtimeNS {
		_ = snap.Close()
		return &localResult{reason: ReasonChanged}
	}
	head, ok := readHead(snap, st.size)
	if !ok {
		_ = snap.Close()
		return &localResult{reason: ReasonNoCopy}
	}
	if blob.SecretHead(head) { // 이름을 바꾼 키 파일
		_ = snap.Close()
		return &localResult{reason: ReasonSecretContent}
	}
	class, _ := blob.Sniff(head)
	if st.size > lim.For(class) {
		_ = snap.Close()
		return &localResult{reason: overReason(lim, class)}
	}
	h := sha256.New()
	if _, err := io.Copy(h, ctxReader{cctx, io.NewSectionReader(snap, 0, st.size)}); err != nil {
		_ = snap.Close()
		if cctx.Err() != nil {
			return &localResult{reason: ReasonTimeout}
		}
		return &localResult{reason: ReasonNoCopy}
	}
	return &localResult{sha: hex.EncodeToString(h.Sum(nil)), class: class, size: st.size, snap: snap}
}

// readHead 는 올릴 바이트(사본)의 머리 min(size, blob.HeadScanLen) 을 **다** 읽는다 - 못 읽으면 false(못 읽은 머리로 비밀 꼴 · 종류를
// 재지 않는다).
func readHead(r io.ReaderAt, size int64) ([]byte, bool) {
	head := make([]byte, min(size, int64(blob.HeadScanLen)))
	if n, _ := r.ReadAt(head, 0); n != len(head) { // io.ReaderAt: n == len 이면 오류는 nil · EOF 뿐이다
		return nil, false
	}
	return head, true
}

// denied 는 경로 x(적힌 꼴 · 실경로)를 맞은 모든 뿌리 바탕으로 거절 규칙에 돌린 고정 사유다(빈 글 = 통과). 두 경로가 같은 바탕
// 짓기(prepared.bases)를 지난다(P3).
func (r *Run) denied(x string, real bool) string {
	bases, why := r.prep.bases(x, real)
	if why != "" {
		return why
	}
	if d := Denied(x, bases); d != "" { // 맞은 뿌리마다 따로 잰다(겹친 뿌리면 위 뿌리 기준도 - P3)
		return deniedReason(d)
	}
	return ""
}

// localCtx 는 로컬 복사 · 해시의 문맥이다: 쓰기 문맥 + 이 쓰기의 올리기 전체 기한(P13 - 큰 파일 복사가 닫기 훅 예산을 먹지 않게).
func (r *Run) localCtx(ctx context.Context) (context.Context, context.CancelFunc) {
	if r.env.Deadline.IsZero() {
		return context.WithCancel(ctx)
	}
	return context.WithDeadline(ctx, r.env.Deadline)
}

// ctxReader 는 읽을 때마다 문맥을 보는 reader 다(복사 · 해시가 기한 · 취소에 멈춘다).
type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c ctxReader) Read(b []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(b)
}

// open 은 열기를 예산 안에서 한다(망 자리 등에서 멈추면 시간 초과 - 늦게 열린 핸들은 닫는다).
func (r *Run) open(ctx context.Context, path string) (*os.File, error) {
	type res struct {
		f   *os.File
		err error
	}
	ch := make(chan res, 1)
	go func() {
		f, err := openFn(path)
		ch <- res{f, err}
	}()
	t := time.NewTimer(r.env.OpenBudget)
	defer t.Stop()
	select {
	case x := <-ch:
		return x.f, x.err
	case <-t.C:
	case <-ctx.Done():
	}
	go func() {
		if x := <-ch; x.f != nil {
			_ = x.f.Close()
		}
	}()
	return nil, context.DeadlineExceeded
}

// overReason 은 상한 사유다(종류를 모르면 가장 큰 상한).
func overReason(l blob.Limits, c blob.Class) string {
	n, what := l.Max(), "가장 큰 종류"
	switch c {
	case blob.ClassImage:
		n, what = l.Image, "그림"
	case blob.ClassVideo:
		n, what = l.Video, "영상"
	case blob.ClassFile:
		n, what = l.File, "파일"
	}
	return fmt.Sprintf("상한 초과(%s %s)", what, sizeText(n))
}

func sizeText(n int64) string {
	if n >= blob.MiB && n%blob.MiB == 0 {
		return fmt.Sprintf("%d MiB", n/blob.MiB)
	}
	return fmt.Sprintf("%d 바이트", n)
}

// limitsOf 는 서버 상한이다(이 쓰기에서 한 번 묻는다). 옛 서버 · 멈춤은 오류다.
func (r *Run) limitsOf(ctx context.Context) (blob.Limits, error) {
	if r.stopped != "" {
		return blob.Limits{}, errStopped
	}
	if r.limits == nil && r.limErr == nil {
		var l blob.Limits
		err := r.retry(ctx, func(ctx context.Context) error {
			var e error
			l, e = r.env.Server.Limits(ctx)
			return e
		})
		if err != nil {
			r.limErr = err
			r.stop(err)
		} else {
			r.limits = &l
		}
	}
	if r.limErr != nil {
		return blob.Limits{}, r.limErr
	}
	return *r.limits, nil
}

var errStopped = errors.New("이 쓰기의 서버 왕복을 멈췄다")

// stopReason 은 멈춘 사유(멈췄으면 그 사유, 아니면 오류의 사유)다.
func (r *Run) stopReason(err error) string {
	if r.stopped != "" {
		return r.stopped
	}
	return reasonOf(err)
}

// stop 은 이 쓰기의 남은 서버 왕복을 멈추는 오류면 멈춘다.
func (r *Run) stop(err error) {
	if r.stopped == "" && stops(err) {
		r.stopped = reasonOf(err)
	}
}

// serverOf 는 sha 하나를 서버에 둔다: HEAD 200 이면 건너뜀, 404 면 PUT(사본에서).
func (r *Run) serverOf(ctx context.Context, l *localResult) *serverResult {
	if s, ok := r.server[l.sha]; ok {
		return s
	}
	s := r.ensure(ctx, l)
	r.server[l.sha] = s
	return s
}

func (r *Run) ensure(ctx context.Context, l *localResult) *serverResult {
	if r.stopped != "" {
		return &serverResult{reason: r.stopped}
	}
	var present bool
	err := r.retry(ctx, func(ctx context.Context) error {
		var e error
		present, e = r.env.Server.Head(ctx, l.sha)
		return e
	})
	if err != nil {
		r.stop(err)
		return &serverResult{reason: r.stopReason(err)}
	}
	if present {
		return &serverResult{outcome: Present}
	}
	if seamBeforePut != nil {
		seamBeforePut(l.sha)
	}
	err = r.retry(ctx, func(ctx context.Context) error {
		return r.env.Server.Put(ctx, l.sha, io.NewSectionReader(l.snap, 0, l.size), l.size)
	})
	if err != nil {
		r.stop(err)
		if se := (*ServerError)(nil); errors.As(err, &se) && se.Status == http.StatusRequestEntityTooLarge {
			return &serverResult{reason: overReason(*r.limits, l.class)}
		}
		return &serverResult{reason: r.stopReason(err)}
	}
	return &serverResult{outcome: Uploaded}
}

// retry 는 일시 실패(미도달 · 결과 모름 · 429 · 일시 503 · 408)를 예산 안에서 두 번 더 한다(Retry-After 는 5초 상한). 결과 모름도 다시
// 해도 된다 - HEAD · PUT 은 내용 주소라 같은 바이트를 다시 보내도 한 자리다.
func (r *Run) retry(ctx context.Context, op func(context.Context) error) error {
	if !r.env.Deadline.IsZero() {
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, r.env.Deadline)
		defer cancel()
	}
	var err error
	for try := 0; try < 3; try++ {
		if ctx.Err() != nil {
			if err == nil {
				err = context.DeadlineExceeded // 예산을 다 썼다(시간 초과 - 닿지 않은 것이 아니다)
			}
			return err
		}
		if err = op(ctx); err == nil || !transient(err) {
			return err
		}
		wait := 200 * time.Millisecond << try
		if se := (*ServerError)(nil); errors.As(err, &se) && se.RetryAfter > 0 {
			wait = min(se.RetryAfter, 5*time.Second)
		}
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			return err
		case <-t.C:
		}
	}
	return err
}

// transient 는 다시 해 볼 오류인가다.
func transient(err error) bool {
	if errors.Is(err, ErrUnreachable) || errors.Is(err, ErrUnknown) {
		return true
	}
	var se *ServerError
	if !errors.As(err, &se) {
		return false
	}
	switch se.Status {
	case http.StatusTooManyRequests, http.StatusRequestTimeout:
		return true
	case http.StatusServiceUnavailable:
		return se.Code == "attachment_busy" || se.Code == "attachment_draining" || se.Code == "attachment_result_unknown"
	}
	return false
}

// stops 는 그 쓰기의 남은 서버 왕복을 멈출 오류인가다(재시도해도 같은 답 - 401 · 403 · 507 · 옛 서버 · 전송 거절, 그리고 예산을 다 쓴
// 미도달 · 일시 거절).
func stops(err error) bool {
	if errors.Is(err, ErrOldServer) || errors.Is(err, ErrRefused) || errors.Is(err, ErrUnreachable) || errors.Is(err, ErrUnknown) ||
		errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return true
	}
	var se *ServerError
	if !errors.As(err, &se) {
		return false
	}
	switch se.Status {
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusInsufficientStorage, http.StatusTooManyRequests:
		return true
	case http.StatusServiceUnavailable:
		return true
	}
	return false
}

// reasonOf 는 서버 왕복 오류의 고정 사유다(코드 허용 목록 - 서버 글을 안 싣는다).
func reasonOf(err error) string {
	switch {
	case errors.Is(err, ErrOldServer):
		return ReasonOldServer
	case errors.Is(err, ErrRefused):
		return ReasonRefused
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		return ReasonTimeout
	case errors.Is(err, ErrUnreachable), errors.Is(err, ErrUnknown):
		return ReasonUnreachable
	}
	var se *ServerError
	if !errors.As(err, &se) {
		return ReasonUnreachable
	}
	switch se.Status {
	case http.StatusUnauthorized:
		return ReasonAuth
	case http.StatusForbidden:
		return ReasonAccountOnly
	case http.StatusInsufficientStorage:
		return ReasonQuota
	case http.StatusTooManyRequests:
		return ReasonRateLimited
	case http.StatusRequestTimeout:
		return ReasonTimeout
	case http.StatusServiceUnavailable:
		switch se.Code {
		case "attachment_busy", "attachment_draining", "attachment_result_unknown":
			return ReasonBusy
		}
		return ReasonServerOff
	case http.StatusBadRequest:
		if se.Code == "attachment_hash_mismatch" || se.Code == "attachment_size_mismatch" {
			return ReasonChanged
		}
	case http.StatusUnprocessableEntity:
		if se.Code == "attachment_secret_content" { // 서버의 다시 재기 - 로컬 판정(SecretHead)과 같은 사유
			return ReasonSecretContent
		}
	}
	return fmt.Sprintf("서버 오류 %d", se.Status)
}
