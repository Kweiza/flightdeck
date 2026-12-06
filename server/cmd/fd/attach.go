package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/kweiza/flightdeck/internal/api"
	"github.com/kweiza/flightdeck/internal/attach"
	"github.com/kweiza/flightdeck/internal/blob"
	"github.com/kweiza/flightdeck/internal/board"
	"github.com/kweiza/flightdeck/internal/gitreader"
	"github.com/kweiza/flightdeck/internal/service"
	"github.com/kweiza/flightdeck/internal/shellq"
)

// 기기 쪽 첨부(스펙 4.6.1 · 설계 mu-att-client). 쓰기 감싸개(Client.Write)가 본문 칸의 그림 · 영상 · 파일 줄을 바꾸는 배선이다 - 판정 ·
// 올리기는 internal/attach 가, 전송은 Client.send 가, 허용 뿌리 재료(세션 cc · 서버 항목 attach_roots)는 App 이 댄다.

const (
	// attachSwitchEnv 는 자동 첨부 스위치다. "1" 일 때만 바꾼다 - 기본(꺼짐)은 오늘과 같은 바이트를 보낸다(옛 Python 보드가 로컬 경로를
	// 그리므로, 보드가 att: 를 읽는 판이 기본을 켠다).
	attachSwitchEnv = "FD_ATTACH"
	// attachTimeoutEnv 는 한 쓰기의 올리기 전체 예산이다(기본 120초 - 훅 기한 안에서는 그보다 짧아진다).
	attachTimeoutEnv = "FD_ATTACH_TIMEOUT"
	// attachPairTTL 은 논리 쓰기 쌍(멱등 키 · 바꾼 바이트)을 남기는 시간이다.
	attachPairTTL = 24 * time.Hour
	// attachStall 은 올리기 본문이 이만큼 한 바이트도 안 나가면 끊는다.
	attachStall = 30 * time.Second
	// attachLimitsPath 는 종류 상한 조회 길이다(sha 를 안 보낸다).
	attachLimitsPath = "/api/v1/attachments"
)

func attachOn(get func(string) (string, bool)) bool {
	v, _ := get(attachSwitchEnv)
	return strings.TrimSpace(v) == "1"
}

func attachBudget(get func(string) (string, bool)) time.Duration {
	if v, ok := get(attachTimeoutEnv); ok {
		if d, err := time.ParseDuration(strings.TrimSpace(v)); err == nil && d > 0 {
			return d
		}
	}
	return 120 * time.Second
}

// attachWiring 은 Client 에 꽂는 첨부 자리다. App.wireAttach 하나가 짓는다(newApp · bindProject 둘 다 그것을 지난다).
type attachWiring struct {
	on     bool
	home   string
	sd     StateDir
	budget time.Duration
	// scope 는 쓰기 때마다 그 쓰기를 하는 세션 몫 뿌리 재료를 낸다(세션 cc 를 그때 정한다). why 는 cc 를 못 정한 까닭이다.
	scope func() (attach.Scope, string)
	// pending 은 꼬리가 아직 안 가져간 결과들이다(CLI 명령 끝 · MCP 응답 꼬리 · 닫기 훅 결과 줄이 가져간다).
	pending []*AttachReport
}

// AttachReport 는 쓰기 하나의 첨부 결과다.
type AttachReport struct {
	Entries []attach.Entry
	// Target 은 다시 올리기 안내의 대상 항목 id 다(판단이면 빈 글).
	Target string
	// Reused 는 같은 논리 쓰기의 첫 바꾸기 결과를 그대로 보냈다는 것이다(다시 안 올렸다).
	Reused bool
	// Sent 는 쓰기가 서버에 닿았나, Replayed 는 서버가 첫 응답을 돌려줬나다.
	Sent, Replayed bool
	// Refs 는 응답 머리 Fd-Attachment-Refs 의 값이다(빈 글 = 모름).
	Refs string
	// ScopeWhy 는 세션 cc 를 못 정한 까닭이다(진단 - 스크래치 허용이 없던 까닭).
	ScopeWhy string
}

// attachBodied 는 본문 글 칸을 가진 쓰기 요청이다. 첨부 바꾸기는 이 칸만 고친다(값 사본을 낸다 - 받은 값을 안 고친다).
type attachBodied interface {
	// mapBodies 는 본문 칸마다 f 를 지난 사본이다.
	mapBodies(f func(string) string) any
	// bodyTexts 는 본문 칸들이다(바꿀 줄이 있나만 본다).
	bodyTexts() []string
	// attachTarget 은 다시 올리기 안내의 대상 항목 id 다(path 는 요청 경로).
	attachTarget(path string) string
}

func (r addReq) mapBodies(f func(string) string) any { r.Body = f(r.Body); return r }
func (r addReq) bodyTexts() []string                 { return []string{r.Body} }
func (r addReq) attachTarget(string) string          { return r.ID }

func (r noteReq) mapBodies(f func(string) string) any { r.Body = f(r.Body); return r }
func (r noteReq) bodyTexts() []string                 { return []string{r.Body} }
func (r noteReq) attachTarget(string) string          { return r.ItemID }

func (r finishReq) mapBodies(f func(string) string) any {
	r.Body = f(r.Body)
	if len(r.Followups) > 0 {
		fs := append([]followupReq(nil), r.Followups...)
		for i := range fs {
			fs[i].Body = f(fs[i].Body)
		}
		r.Followups = fs
	}
	return r
}
func (r finishReq) bodyTexts() []string {
	out := []string{r.Body}
	for _, f := range r.Followups {
		out = append(out, f.Body)
	}
	return out
}
func (r finishReq) attachTarget(path string) string { return itemOfPath(path, "/finish") }

func (r amendReq) mapBodies(f func(string) string) any {
	if r.Body != nil {
		b := f(*r.Body)
		r.Body = &b
	}
	return r
}
func (r amendReq) bodyTexts() []string {
	if r.Body == nil {
		return nil
	}
	return []string{*r.Body}
}
func (r amendReq) attachTarget(path string) string { return itemOfPath(path, "/amend") }

// itemOfPath 는 `/api/v1/items/<id><suffix>` 의 항목 id 다(못 읽으면 빈 글).
func itemOfPath(path, suffix string) string {
	rest, ok := strings.CutPrefix(path, "/api/v1/items/")
	if !ok {
		return ""
	}
	rest, ok = strings.CutSuffix(rest, suffix)
	if !ok {
		return ""
	}
	id, err := url.PathUnescape(rest)
	if err != nil {
		return ""
	}
	return id
}

// preparedWrite 는 바꾼 쓰기 하나의 상태다: 같은 논리 쓰기 쌍(있으면 그대로 보낸다)과 결과.
type preparedWrite struct {
	c       *Client
	pairDir string
	logical string
	raw     []byte // 쌍을 다시 쓸 때의 바이트(nil 이면 새로 직렬화)
	idem    string
	keep    bool // 쌍을 남기는 명령인가(멱등 키가 본문으로 고정되는 명령)
	report  *AttachReport
	refs    string
}

// attachPair 는 논리 쓰기 쌍의 파일 꼴이다.
type attachPair struct {
	Idem    string          `json:"idem"`
	Body    json.RawMessage `json:"body"`
	At      time.Time       `json:"at"`
	Entries []attach.Entry  `json:"entries"`
}

// attachPrepare 는 쓰기 본문의 첨부 줄을 바꾼다. 바꿀 것이 없거나 꺼졌으면 (body, nil, nil) 이다(바이트 · 요청 그대로).
//
// ★ 같은 논리 쓰기(명령 · 경로 · 세션 · 원문 바이트)가 다시 오면 다시 올리지 않고 첫 바꾸기의 (멱등 키, 바이트) 쌍을 그대로 쓴다(설계 B4)
// - 응답을 잃은 뒤의 재시도 · 훅 재호출이 다른 본문(다른 결과 줄)으로 두 번째 판단을 만들지 않게. 쌍은 POST 전에 남긴다.
// ★ amend 는 지금 본문을 ReadFresh 로 읽어 거기 있던 줄(다중집합)을 그대로 둔다. 못 읽으면 보내지 않는다(설계 Q3).
func (c *Client) attachPrepare(ctx context.Context, cmd, path string, body any) (any, *preparedWrite, error) {
	w := c.attach
	ab, ok := body.(attachBodied)
	if w == nil || !w.on || !ok {
		return body, nil, nil
	}
	cand := false
	for _, t := range ab.bodyTexts() {
		cand = cand || attach.Candidates(t)
	}
	if !cand {
		return body, nil, nil
	}
	orig, err := json.Marshal(body)
	if err != nil {
		return nil, nil, fmt.Errorf("요청 직렬화 실패: %w", err)
	}
	stable, _ := IdempotencyStable(cmd)
	sum := sha256.Sum256([]byte(cmd + "\n" + path + "\n" + c.Session + "\n" + string(orig)))
	pw := &preparedWrite{c: c, pairDir: w.sd.sub("attach-writes"), logical: hex.EncodeToString(sum[:]), keep: stable,
		report: &AttachReport{Target: ab.attachTarget(path)}}
	if stable {
		if p, ok := readAttachPair(pw.pairDir, pw.logical, c.Now()); ok {
			pw.raw, pw.idem = p.Body, p.Idem
			pw.report.Entries, pw.report.Reused = p.Entries, true
			return body, pw, nil
		}
	}
	keep := ""
	if _, isAmend := body.(amendReq); isAmend {
		cur, err := c.currentItemBody(ctx, body.(amendReq), path)
		if err != nil {
			return nil, nil, fmt.Errorf("고치기 전 지금 본문을 못 읽어 첨부 줄을 못 바꿨다 - 고치지 않았다(다시 해라): %w", err)
		}
		keep = cur
	}
	env, why := w.env(c, attachRunBudget(ctx, w.budget, c.HTTP.Timeout, c.Now()))
	pw.report.ScopeWhy = why
	run := attach.NewRun(env)
	defer run.Close()
	out := ab.mapBodies(func(s string) string { return run.Body(ctx, s, keep) })
	pw.report.Entries = run.Entries()
	return out, pw, nil
}

// env 는 이 클라이언트로 가는 쓰기 하나의 바꾸기 환경이다(자동 첨부 · fd attach 가 같은 하나를 쓴다). why 는 세션 cc 를 못 정한 까닭이다.
func (w *attachWiring) env(c *Client, budget time.Duration) (attach.Env, string) {
	sc, why := w.scope()
	return attach.Env{
		Scope: sc, Home: w.home, TmpDir: w.sd.sub("attach-tmp"), Server: &attachServer{c: c},
		Ignore: func(ctx context.Context, wt, rel string) (bool, error) {
			return gitreader.New(wt, gitreader.WithTimeout(10*time.Second)).CheckIgnore(ctx, wt, rel)
		},
		Deadline: c.Now().Add(budget), Log: c.Log,
	}, why
}

// attachRunBudget 은 한 쓰기의 올리기 예산이다: min(설정 예산, 문맥 남은 몫 - (HTTP 기한 + 5초)) - 쓰기 자체가 나갈 몫을 남긴다.
func attachRunBudget(ctx context.Context, budget, httpTimeout time.Duration, now time.Time) time.Duration {
	if dl, ok := ctx.Deadline(); ok {
		if left := dl.Sub(now) - httpTimeout - 5*time.Second; left < budget {
			budget = max(left, 0)
		}
	}
	return budget
}

// remember 는 보낼 바이트 · 키를 쌍으로 남긴다(POST 전 - 응답을 잃어도 다음 같은 논리 쓰기가 이것을 쓴다).
func (pw *preparedWrite) remember(buf []byte, key string) {
	if !pw.keep || pw.report.Reused {
		return
	}
	if err := writeAttachPair(pw.pairDir, pw.logical, attachPair{Idem: key, Body: buf, At: pw.c.Now(), Entries: pw.report.Entries}); err != nil {
		pw.c.Log.Warn("첨부 쓰기 쌍을 못 남겼다 - 이 쓰기를 다시 하면 다시 올린다", "error", err.Error())
	}
}

// finish 는 쓰기 결과를 첨부 결과에 싣고 꼬리 자리에 넘긴다.
func (pw *preparedWrite) finish(res WriteResult, err error) {
	pw.report.Sent, pw.report.Replayed, pw.report.Refs = err == nil && res.Sent, res.Replayed, pw.refs
	if w := pw.c.attach; w != nil {
		w.pending = append(w.pending, pw.report)
	}
}

func readAttachPair(dir, key string, now time.Time) (attachPair, bool) {
	raw, err := os.ReadFile(filepath.Join(dir, key+".json"))
	if err != nil {
		return attachPair{}, false
	}
	var p attachPair
	if json.Unmarshal(raw, &p) != nil || p.Idem == "" || !json.Valid(p.Body) || now.Sub(p.At) > attachPairTTL || now.Before(p.At.Add(-time.Hour)) {
		return attachPair{}, false
	}
	return p, true
}

// writeAttachPair 는 쌍을 0700 디렉토리 · 0600 파일로 바꿔 넣는다(임시 파일 + rename). 오래된 쌍은 이때 지운다.
func writeAttachPair(dir, key string, p attachPair) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if ents, err := os.ReadDir(dir); err == nil {
		for _, e := range ents {
			if info, err := e.Info(); err == nil && p.At.Sub(info.ModTime()) > attachPairTTL {
				_ = os.Remove(filepath.Join(dir, e.Name()))
			}
		}
	}
	raw, err := json.Marshal(p)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, key+".tmp-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(raw); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), filepath.Join(dir, key+".json"))
}

// currentItemBody 는 고칠 항목의 지금 본문이다(캐시 없이).
func (c *Client) currentItemBody(ctx context.Context, req amendReq, path string) (string, error) {
	id := itemOfPath(path, "/amend")
	if id == "" {
		return "", errors.New("고칠 항목 id 를 경로에서 못 읽었다")
	}
	raw, err := c.ReadFresh(ctx, showPath(id, req.Project, ""))
	if err != nil {
		return "", err
	}
	var sr service.ShowResult
	if err := json.Unmarshal(raw, &sr); err != nil {
		return "", fmt.Errorf("항목 응답 해석 실패: %w", err)
	}
	return sr.Item.Body, nil
}

// attachHoldsReplay 는 아웃박스 줄을 재생하지 않고 남길 까닭이다(빈 글이면 보낸다): 자동 첨부가 켜졌는데 줄의 본문 칸에 바꾸지 않은
// 첨부 줄(로컬 경로)이 있다.
func (c *Client) attachHoldsReplay(body []byte) string {
	if c.attach == nil || !c.attach.on {
		return ""
	}
	var probe struct {
		Body      *string `json:"body"`
		Followups []struct {
			Body string `json:"body"`
		} `json:"followups"`
	}
	if json.Unmarshal(body, &probe) != nil {
		return ""
	}
	texts := []string{}
	if probe.Body != nil {
		texts = append(texts, *probe.Body)
	}
	for _, f := range probe.Followups {
		texts = append(texts, f.Body)
	}
	for _, t := range texts {
		if attach.Candidates(t) {
			return "본문에 바꾸지 않은 첨부 줄(로컬 경로)이 있어 자동 첨부가 켜진 지금은 재생하지 않고 남긴다(옛 판 · 꺼짐 때 쌓인 줄). " +
				"그대로 보내려면 " + attachSwitchEnv + "=0 으로 fd status 를 한 번 돌려라"
		}
	}
	return ""
}

// ── 서버 왕복(attach.Server) ─────────────────────────────────────────────────

// attachServer 는 Client 의 전송(send - 자격증명 · 평문 거절 · 리다이렉트 판정이 같은 자리)으로 첨부 서버를 부른다.
type attachServer struct{ c *Client }

var _ attach.Server = (*attachServer)(nil)

// attachTransportErr 는 전송 실패를 attach 갈래로 옮긴다. 결과 모름을 미도달보다 먼저 본다(outcomeUnknown 은 ErrUnreachable 로도 읽힌다).
func attachTransportErr(err error) error {
	var refused *TransportRefusal
	switch {
	case errors.As(err, &refused):
		return fmt.Errorf("%w: %v", attach.ErrRefused, err)
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		return err
	case errors.Is(err, ErrOutcomeUnknown):
		return fmt.Errorf("%w: %v", attach.ErrUnknown, err)
	}
	return fmt.Errorf("%w: %v", attach.ErrUnreachable, err)
}

// attachStatusErr 는 상태 거절을 낸다(401 · 403 · 408 · 429 · 5xx 를 능력 머리보다 먼저 - 그 앞 층의 응답일 수 있다). nil 이면 상태로는
// 거절이 아니다.
func attachStatusErr(resp *http.Response) error {
	s := resp.StatusCode
	if s != http.StatusUnauthorized && s != http.StatusForbidden && s != http.StatusRequestTimeout && s != http.StatusTooManyRequests && s < 500 &&
		s != http.StatusRequestEntityTooLarge && s != http.StatusBadRequest {
		return nil
	}
	e := &attach.ServerError{Status: s, Code: strings.TrimSpace(resp.Header.Get(api.HeaderAttachmentError))}
	if ra, err := strconv.Atoi(strings.TrimSpace(resp.Header.Get("Retry-After"))); err == nil && ra > 0 {
		e.RetryAfter = time.Duration(ra) * time.Second
	}
	if e.Code == "" && resp.Body != nil && resp.Request != nil && resp.Request.Method != http.MethodHead {
		var b errBody
		if json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&b) == nil {
			e.Code = b.Error.Code
		}
	}
	return e
}

func capable(resp *http.Response) bool { return resp.Header.Get(api.HeaderAttachments) == "1" }

func drainClose(resp *http.Response) {
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	_ = resp.Body.Close()
}

// Limits 는 GET /api/v1/attachments 다. 클라이언트당 한 번 묻고 기억한다(성공만).
func (s *attachServer) Limits(ctx context.Context) (blob.Limits, error) {
	if l := s.c.attachLimits; l != nil {
		return *l, nil
	}
	resp, err := s.c.open(ctx, http.MethodGet, attachLimitsPath, nil, "", nil)
	if err != nil {
		return blob.Limits{}, attachTransportErr(err)
	}
	defer drainClose(resp)
	if e := attachStatusErr(resp); e != nil {
		return blob.Limits{}, e
	}
	if !capable(resp) {
		return blob.Limits{}, attach.ErrOldServer // 머리 없는 응답(200 화면 대체 포함)은 첨부를 모르는 서버다 - 기억하지는 않는다
	}
	l := blob.DefaultLimits // 첨부를 알지만 상한 조회가 없는 판(0.88.0)
	if resp.StatusCode == http.StatusOK {
		if got, ok := blob.ParseLimitsHeader(resp.Header.Get(blob.HeaderLimits)); ok {
			l = got
		}
	}
	s.c.attachLimits = &l
	return l, nil
}

// Head 는 HEAD /api/v1/attachments/{sha} 다: 200+능력 머리 = 있음, 404+능력 머리 = 없음. 머리 없는 200 은 「있음」이 아니다.
func (s *attachServer) Head(ctx context.Context, sha string) (bool, error) {
	resp, err := s.c.open(ctx, http.MethodHead, "/api/v1/attachments/"+sha, nil, "", nil)
	if err != nil {
		return false, attachTransportErr(err)
	}
	defer drainClose(resp)
	if e := attachStatusErr(resp); e != nil {
		return false, e
	}
	if !capable(resp) {
		return false, attach.ErrOldServer
	}
	switch resp.StatusCode {
	case http.StatusOK:
		return true, nil
	case http.StatusNotFound:
		return false, nil
	}
	return false, &attach.ServerError{Status: resp.StatusCode, Code: resp.Header.Get(api.HeaderAttachmentError)}
}

// Put 은 PUT /api/v1/attachments/{sha} 다: 기한 없는 전송 사본(본문이 길 수 있다) + 문맥 기한 + 무진척 감시, Expect: 100-continue(507 ·
// 413 · 401 이 본문 전에 오게), Content-Length 정확히.
func (s *attachServer) Put(ctx context.Context, sha string, body io.Reader, size int64) error {
	hc := *s.c.HTTP
	hc.Timeout = 0
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	pr := &progressReader{r: body}
	pr.touch()
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		t := time.NewTicker(time.Second)
		defer t.Stop()
		for {
			select {
			case <-stop:
				return
			case <-t.C:
				if time.Since(time.Unix(0, pr.last.Load())) > attachStall {
					cancel()
					return
				}
			}
		}
	}()
	resp, err := s.c.send(ctx, &hc, http.MethodPut, "/api/v1/attachments/"+sha, pr, size, "application/octet-stream", "",
		http.Header{"Expect": {"100-continue"}})
	if err != nil {
		return attachTransportErr(err)
	}
	defer drainClose(resp)
	if e := attachStatusErr(resp); e != nil {
		return e
	}
	if !capable(resp) {
		return attach.ErrOldServer
	}
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		return &attach.ServerError{Status: resp.StatusCode, Code: resp.Header.Get(api.HeaderAttachmentError)}
	}
	return nil
}

// progressReader 는 마지막으로 바이트가 나간 시각을 적는 본문이다(무진척 감시).
type progressReader struct {
	r    io.Reader
	last atomic.Int64
}

func (p *progressReader) touch() { p.last.Store(time.Now().UnixNano()) }

func (p *progressReader) Read(b []byte) (int, error) {
	n, err := p.r.Read(b)
	if n > 0 {
		p.touch()
	}
	return n, err
}

// ── 꼬리 ─────────────────────────────────────────────────────────────────────

// takeAttach 는 꼬리가 아직 안 가져간 결과들을 가져간다(비운다).
func (c *Client) takeAttach() []*AttachReport {
	if c == nil || c.attach == nil {
		return nil
	}
	out := c.attach.pending
	c.attach.pending = nil
	return out
}

// refusedOf 는 Fd-Attachment-Refs 의 refused 수다(없으면 0, 못 읽으면 -1).
func refusedOf(v string) int {
	for _, part := range strings.Split(v, ";") {
		k, val, ok := strings.Cut(strings.TrimSpace(part), "=")
		if ok && strings.TrimSpace(k) == "refused" {
			n, err := strconv.Atoi(strings.TrimSpace(val))
			if err != nil {
				return -1
			}
			return n
		}
	}
	return 0
}

// Tail 은 첨부 꼬리 줄이다. local 이면 이 기기 화면(사람 셸)이라 원경로로 다시 올리는 명령을 싣고, 아니면(MCP 결과 · 훅 결과 · 로그)
// 밑이름 · 사유만 싣는다. 바꾼 줄이 없으면 빈 글이다.
func (r *AttachReport) Tail(local bool) string {
	if r == nil || len(r.Entries) == 0 {
		return ""
	}
	var up, present, failed int
	for _, e := range r.Entries {
		switch e.Outcome {
		case attach.Uploaded:
			up++
		case attach.Present:
			present++
		default:
			failed++
		}
	}
	head := fmt.Sprintf("첨부: 새로 올림 %d · 이미 있음 %d · 못 올림 %d", up, present, failed)
	switch k := refusedOf(r.Refs); {
	case up+present == 0:
	case r.Replayed || r.Reused:
		head += " · 참조는 첫 요청 때 결과"
	case !r.Sent:
		head += " · 쓰기가 아직 서버에 없다(참조는 쓰기가 닿을 때 채워진다)"
	case r.Refs == "" || k < 0:
		head += " · 참조 모름"
	case k > 0:
		head += fmt.Sprintf(" · 참조 거절 %d(fd show 로 확인 - 저장된 본문으로 다시 채우는 길은 POST /api/v1/attachments/refs)", k)
	}
	if r.Reused {
		head += " (같은 요청의 첫 결과를 그대로 보냈다 - 다시 올리지 않았다)"
	}
	lines := []string{head}
	retry := false
	for _, e := range r.Entries {
		if e.Outcome != attach.Failed {
			continue
		}
		lines = append(lines, "  못 올림: "+e.Name+" - "+e.Reason)
		if e.Local == "" {
			continue
		}
		retry = true
		if local {
			cmd := "fd attach " + shellq.Word(e.Local)
			if r.Target != "" {
				cmd += " --item " + shellq.Word(r.Target)
			}
			lines = append(lines, "    다시: "+cmd)
		}
	}
	if retry && !local {
		hint := "다시 올리기: fd attach <경로>"
		if r.Target != "" {
			hint += " --item " + r.Target
		}
		lines = append(lines, "  "+hint)
	}
	if failed > 0 && r.ScopeWhy != "" {
		lines = append(lines, "  (세션 스크래치 허용 없음: "+clip(r.ScopeWhy, 160)+")")
	}
	return strings.Join(lines, "\n")
}

// attachTailOf 는 결과들의 꼬리를 잇는다.
func attachTailOf(rs []*AttachReport, local bool) string {
	var out []string
	for _, r := range rs {
		if t := r.Tail(local); t != "" {
			out = append(out, t)
		}
	}
	return strings.Join(out, "\n")
}

// printAttachTail 은 사람 셸 명령 끝에 이 실행의 첨부 꼬리를 찍는다(원경로 다시 올리기 명령 포함 - 이 기기 화면이다).
func (a *App) printAttachTail(out io.Writer) {
	if t := attachTailOf(a.cli.takeAttach(), true); t != "" {
		fmt.Fprintln(out, t)
	}
}

// AttachNote 는 MCP 응답 꼬리에 실을 첨부 줄이다(mcpsrv.AttachNoter - 밑이름 · 사유만).
func (b *mcpBackend) AttachNote() string { return attachTailOf(b.app.cli.takeAttach(), false) }

// ── 세션 몫 · 배선 ───────────────────────────────────────────────────────────

// wireAttach 는 클라이언트에 첨부 자리를 꽂는다. 클라이언트를 짓는 두 자리(newApp · bindProject)가 이 하나를 부른다.
func (a *App) wireAttach(c *Client) {
	c.attach = &attachWiring{
		on: attachOn(a.env), home: homeDir(a.env), sd: a.sd, budget: attachBudget(a.env),
		scope: func() (attach.Scope, string) {
			cc, why := a.attachCC()
			sc := attach.Scope{CC: cc, Roots: c.Endpoint.AttachRoots}
			if cc != "" {
				sc.TmpRoots = claudeTmpRootsFn()
			}
			return sc, why
		},
	}
}

// claudeTmpRootsFn 은 Claude 임시 뿌리를 내는 자리다(시험이 진짜 /tmp/claude-<uid> 대신 자기 임시 디렉토리를 끼운다).
var claudeTmpRootsFn = claudeTmpRoots

// claudeTmpRoots 는 Claude 임시 뿌리다(/tmp/claude-<euid> 하나 - CLAUDE_CODE_TMPDIR 아래 꼴은 재지 못해 안 더한다, 설계 Q1).
func claudeTmpRoots() []string {
	uid := os.Geteuid()
	if uid < 0 {
		return nil
	}
	return []string{"/tmp/claude-" + strconv.Itoa(uid)}
}

// attachCC 는 이 쓰기를 하는 세션의 Claude cc 다 - 훅 페이로드(hookCC) > --cc-session(flagCC) > Claude 세션 환경. 입증 못 하면 빈 글과
// 까닭이다(스크래치 허용 없음): 둘이 다르다 · FD_SESSION 으로 세션을 정했다(그 세션의 cc 를 모른다) · Claude 가 아닌 하네스 · 환경 부딪힘 ·
// cc 꼴이 아니다.
func (a *App) attachCC() (string, string) {
	if v, ok := a.env("FD_SESSION"); ok && strings.TrimSpace(v) != "" {
		return "", "FD_SESSION 으로 세션을 정해 그 세션의 cc 를 입증 못 한다"
	}
	given := a.hookCC
	if a.flagCC != "" {
		if given != "" && given != a.flagCC {
			return "", "훅 세션과 --cc-session 이 다르다"
		}
		given = a.flagCC
	}
	envCC := ""
	if name := sessionEnvFor(a.harness); name != "" {
		if name != claudeSessionEnv {
			return "", "Claude 가 아닌 하네스(" + a.harness + ")다"
		}
		v, _ := a.env(name)
		envCC = strings.TrimSpace(v)
	} else {
		sid, picked, why := probeSessionEnv(a.env)
		if why != "" {
			return "", why
		}
		if sid != "" && picked != claudeSessionEnv {
			return "", "Claude 가 아닌 하네스의 세션 환경(" + picked + ")이다"
		}
		envCC = sid
	}
	cc := given
	switch {
	case given != "" && envCC != "" && given != envCC:
		return "", "세션 환경과 이 쓰기의 세션이 다르다"
	case given == "":
		cc = envCC
	}
	if cc == "" {
		return "", "세션 밖의 실행이다"
	}
	if !attach.ValidCC(cc) {
		return "", "세션 id 가 cc 꼴이 아니다"
	}
	return cc, ""
}

// ── fd attach ────────────────────────────────────────────────────────────────

const attachHelp = "fd attach <경로> [--item <id>] [--kind 그림|영상|파일]  |  fd attach --allow <폴더> | --disallow <폴더> [--server <서버>]"

// runAttach 는 `fd attach` 다: 파일 하나를 자동 첨부와 같은 판정 · 올리기로 올리고 참조 줄을 낸다. --item 이면 그 항목 본문에서 바꿀 줄을
// 찾아 고칠 명령을 낸다 - amend 에 기대 본문 조건이 없어 자동으로 고쳐 쓰지 않는다(설계 B6). --allow · --disallow 는 서버 항목의 허용
// 폴더를 고친다.
func (a *App) runAttach(ctx context.Context, args []string, out io.Writer) int {
	fs := newFlagSet("attach")
	item := fs.String("item", "", "그 항목의 못 올림 줄을 바꿀 명령까지 낸다")
	kind := fs.String("kind", "", "그림|영상|파일(비면 파일 종류로 고른다)")
	project := fs.String("project", "", "항목의 프로젝트(비면 이 세션의 것)")
	allow := fs.String("allow", "", "이 서버 항목의 첨부 허용 폴더에 더한다")
	disallow := fs.String("disallow", "", "이 서버 항목의 첨부 허용 폴더에서 뺀다")
	server := fs.String("server", "", "허용 폴더를 고칠 서버 항목(비면 지금 요청이 가는 항목)")
	session := fs.String("cc-session", "", "Claude Code 세션 id")
	path, rest := TakeFirstPositional(args)
	if err := fs.Parse(rest); err != nil {
		return 2
	}
	if *allow != "" || *disallow != "" {
		return a.runAttachRoots(out, *allow, *disallow, *server)
	}
	if path == "" && fs.NArg() > 0 {
		path = fs.Arg(0)
	}
	if strings.TrimSpace(path) == "" {
		fmt.Fprintln(out, "올릴 파일 경로를 줘라:\n  "+attachHelp)
		return 2
	}
	k := strings.TrimSpace(*kind)
	if k != "" && k != "그림" && k != "영상" && k != "파일" {
		fmt.Fprintln(out, "--kind 는 그림 · 영상 · 파일 가운데 하나다")
		return 2
	}
	if *session != "" {
		a.flagCC = strings.TrimSpace(*session)
	}
	if a.cli.attach == nil {
		a.wireAttach(a.cli)
	}
	w := a.cli.attach
	abs := path
	if !strings.HasPrefix(abs, "/") && !strings.HasPrefix(abs, "~/") {
		if cwd, err := os.Getwd(); err == nil {
			abs = filepath.Join(cwd, abs)
		}
	}
	probe := k
	if probe == "" {
		probe = "파일"
	}
	env, why := w.env(a.cli, w.budget)
	run := attach.NewRun(env)
	defer run.Close()
	line := run.Body(ctx, probe+": "+abs, "")
	ents := run.Entries()
	if len(ents) != 1 || ents[0].Outcome == attach.Failed {
		rep := &AttachReport{Entries: ents, ScopeWhy: why}
		fmt.Fprintln(out, rep.Tail(true))
		return 1
	}
	e := ents[0]
	if k == "" {
		line = attach.RefLine(attach.KindOf(e.Class), e.SHA, e.Name)
	}
	fmt.Fprintf(out, "올렸다(%s): %s\n", e.Outcome, line)
	if strings.TrimSpace(*item) == "" {
		fmt.Fprintln(out, "이 줄을 판단 · 항목 본문에 넣어라(참조가 생기기 전 올리기는 7일 뒤 지워진다).")
		return 0
	}
	return a.attachGuide(ctx, out, strings.TrimSpace(*item), a.TargetProject(*project), line, e)
}

// attachGuide 는 항목 본문에서 바꿀 줄을 찾아 고칠 명령을 낸다(자동으로 안 고친다).
func (a *App) attachGuide(ctx context.Context, out io.Writer, item, project, line string, e attach.Entry) int {
	raw, err := a.cli.ReadFresh(ctx, showPath(item, project, ""))
	if err != nil {
		fmt.Fprintln(out, FailureLine("항목을 못 읽어 바꿀 줄을 못 찾았다(올리기는 됐다)", err, nil))
		return 1
	}
	var sr service.ShowResult
	if err := json.Unmarshal(raw, &sr); err != nil {
		fmt.Fprintf(out, "항목 응답 해석 실패: %v\n", err)
		return 1
	}
	body := sr.Item.Body
	var hits []board.MediaDirective
	for _, d := range board.MediaDirectives(body) {
		v := body[d.ValStart:d.ValEnd]
		if sha, _, ok := board.AttachmentValue(v); ok && sha == e.SHA {
			fmt.Fprintln(out, "그 항목 본문에 같은 참조가 이미 있다 - 바꿀 것이 없다.")
			return 0
		}
		if strings.HasPrefix(v, attach.FailPrefix) && strings.HasPrefix(v, attach.FailPrefix+" "+e.Name+",") {
			hits = append(hits, d)
		}
	}
	switch len(hits) {
	case 1:
		d := hits[0]
		fmt.Fprintln(out, "그 항목 본문의 이 줄을:\n  "+body[d.Key:d.ValEnd])
		fmt.Fprintln(out, "이 줄로 바꿔라(자동으로 고쳐 쓰지 않는다 - 그사이 남이 고친 본문을 덮지 않게):\n  "+d.Kind+line[strings.Index(line, ":"):])
	default:
		fmt.Fprintln(out, "그 항목 본문에서 바꿀 못 올림 줄을 하나로 못 골랐다(찾은 줄 "+strconv.Itoa(len(hits))+"개) - 이 줄을 넣어라:\n  "+line)
	}
	cmd := "fd show " + shellq.Word(item)
	if project != "" {
		cmd += " --project " + shellq.Word(project)
	}
	fmt.Fprintln(out, "본문 전체를 고치는 명령: "+cmd+" 로 지금 본문을 보고, fd amend "+shellq.Word(item)+" --body - --reason '첨부 다시 올림'")
	return 0
}

// runAttachRoots 는 서버 항목의 첨부 허용 폴더를 고친다. 더할 때는 허가 목적지(attach_roots_for)를 지금 그 항목 주소로 적는다 - 주소가
// 바뀌면 허가가 따라가지 않는다(설계 B1).
func (a *App) runAttachRoots(out io.Writer, allow, disallow, server string) int {
	path, _ := ConfigPath(a.env, homeDir(a.env))
	name := strings.TrimSpace(server)
	if name == "" {
		name = a.cli.Endpoint.Server
	}
	if name == "" {
		fmt.Fprintln(out, "허용 폴더를 고칠 서버 항목을 못 골랐다 - --server <이름> 을 줘라(fd login 이 서버 항목을 만든다)")
		return 2
	}
	dir := allow
	if dir == "" {
		dir = disallow
	}
	if strings.HasPrefix(dir, "~/") {
		dir = filepath.Join(homeDir(a.env), dir[2:])
	}
	if !filepath.IsAbs(dir) {
		fmt.Fprintln(out, "허용 폴더는 절대 경로로 줘라")
		return 2
	}
	dir = filepath.Clean(dir)
	var msg string
	_, err := UpdateConfig(path, func(cfg *Config) error {
		i := cfg.Server(name)
		if i < 0 {
			return fmt.Errorf("서버 항목 %q 가 설정에 없다", name)
		}
		e := cfg.Servers[i]
		dest, ok := AttachDest(serverURL(e))
		if !ok {
			return fmt.Errorf("서버 항목 %q 에 주소가 없어 허가 목적지를 못 적는다", name)
		}
		roots, dropped := []string{}, 0
		for _, r := range e.AttachRoots {
			switch {
			case filepath.Clean(r) == dir:
			case allow != "" && e.AttachFor != dest:
				dropped++ // 다른 목적지에 준 옛 허가는 새 목적지로 옮기지 않는다
			default:
				roots = append(roots, r)
			}
		}
		if allow != "" {
			roots = append(roots, dir)
			msg = "더했다: " + dir + " (허가 목적지 " + dest + ")"
			if dropped > 0 {
				msg += fmt.Sprintf(" - 다른 목적지에 준 옛 허가 %d개는 지웠다", dropped)
			}
			e.AttachFor = dest
		} else {
			msg = "뺐다: " + dir
		}
		e.AttachRoots = roots
		cfg.Servers = append([]ServerEntry(nil), cfg.Servers...)
		cfg.Servers[i] = e
		return nil
	})
	if err != nil {
		fmt.Fprintln(out, "허용 폴더를 못 고쳤다: "+err.Error())
		return 1
	}
	fmt.Fprintln(out, msg)
	if !attachOn(a.env) {
		fmt.Fprintln(out, "자동 첨부는 꺼져 있다("+attachSwitchEnv+"=1 일 때만 쓰기 본문의 줄을 올린다). fd attach <경로> 는 늘 된다.")
	}
	return 0
}

// attachDoctorLines 는 fd doctor 의 첨부 줄이다: 스위치, 이 세션 몫 허용 뿌리(쓸 수 있는 수 · 뺀 까닭), 서버 항목 attach_roots 를 안 쓴 까닭.
func (a *App) attachDoctorLines() []string {
	state := "꺼짐(" + attachSwitchEnv + "=1 일 때만 쓰기 본문의 그림 · 영상 · 파일 줄을 올린다)"
	if attachOn(a.env) {
		state = "켜짐"
	}
	lines := []string{"  자동 첨부 " + state}
	if a.cli.attach == nil {
		return lines
	}
	sc, why := a.cli.attach.scope()
	n, notes := attach.RootReport(sc, a.cli.attach.home)
	l := fmt.Sprintf("  첨부 허용 뿌리 %d개(세션 스크래치 · attach_roots %d개)", n, len(sc.Roots))
	if why != "" {
		l += " - 세션 스크래치 없음: " + clip(why, 160)
	}
	lines = append(lines, l)
	for _, nt := range notes {
		lines = append(lines, "  ! 첨부 뿌리: "+nt)
	}
	if w := a.cli.Endpoint.AttachWhy; w != "" {
		lines = append(lines, "  ! "+clip(w, 300))
	}
	return lines
}
