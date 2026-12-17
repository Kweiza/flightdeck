package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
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
	"github.com/kweiza/flightdeck/internal/store"
)

// 기기 쪽 첨부(스펙 4.6.1 · 설계 mu-att-client). 쓰기 감싸개(Client.Write)가 본문 칸의 그림 · 영상 · 파일 줄을 바꾸는 배선이다 - 판정 ·
// 올리기는 internal/attach 가, 전송은 Client.send 가, 허용 뿌리 재료(세션 cc · 서버 항목 attach_roots)는 App 이 댄다.

const (
	// attachSwitchEnv 는 자동 첨부 스위치다. 켜는 값(attachSwitch)일 때만 바꾼다 - 기본(꺼짐)은 오늘과 같은 바이트를 보낸다. 묶인
	// 저장소가 비어 저장소 파일 줄은 「못 올림」이 되어 경로가 본문에서 사라진다 - 그것이 풀린 뒤에 기본을 켠다.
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

// attachSwitch 는 FD_ATTACH 값의 뜻이다(앞뒤 공백 · 대소문자 무시): 1 · true · on · yes 면 켜짐, 0 · false · off · no · 없음 · 빈 값이면 꺼짐,
// 그 밖은 모르는 값이라 꺼짐이다(닫힌 쪽 - known 거짓, doctor 가 알린다). 순수 함수다.
func attachSwitch(get func(string) (string, bool)) (on, known bool) {
	v, _ := get(attachSwitchEnv)
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "1", "true", "on", "yes":
		return true, true
	case "", "0", "false", "off", "no":
		return false, true
	}
	return false, false
}

// attachOn 은 자동 첨부가 켜졌는가다(attachSwitch).
func attachOn(get func(string) (string, bool)) bool {
	on, _ := attachSwitch(get)
	return on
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
	// Target 은 다시 올리기 안내의 대상 항목 id 다(판단이면 빈 글). Project 는 그 대상의 프로젝트다.
	Target, Project string
	// Judgment 는 그 쓰기가 판단(note · finish)인가다 - 판단은 amend 로 못 고쳐 안내가 「새 note 로 참조 줄」이다.
	Judgment bool
	// Reused 는 같은 논리 쓰기의 첫 바꾸기 결과를 그대로 보냈다는 것이다(다시 안 올렸다).
	Reused bool
	// Sent 는 쓰기가 서버에 닿았나, Replayed 는 서버가 첫 응답을 돌려줬나다.
	Sent, Replayed bool
	// Refs 는 응답 머리 Fd-Attachment-Refs 의 값이다(빈 글 = 모름).
	Refs string
	// ScopeWhy 는 세션 cc 를 못 정한 까닭이다(진단 - 스크래치 허용이 없던 까닭).
	ScopeWhy string
}

// attachSettled 는 본문 글 칸이 이미 첨부 판정을 마친 쓰기 요청이다(fd attach --backfill 의 조건부 개정 - 그 실행의 --root 로만 판정했다).
// attachBodied 가 아니므로 Write 가 다시 바꾸지 않는다. 입구 감사(TestWriteEntriesPassTheAttachWrapper)가 본문 칸 있는 Write 본문에 둘 중
// 하나를 요구한다.
type attachSettled interface{ attachSettled() }

// attachBodied 는 본문 글 칸을 가진 쓰기 요청이다. 첨부 바꾸기는 이 칸만 고친다(값 사본을 낸다 - 받은 값을 안 고친다).
type attachBodied interface {
	// mapBodies 는 본문 칸마다 f 를 지난 사본이다.
	mapBodies(f func(string) string) any
	// bodyTexts 는 본문 칸들이다(바꿀 줄이 있나만 본다).
	bodyTexts() []string
	// attachTarget 은 다시 올리기 안내의 대상 항목 id 다(path 는 요청 경로).
	attachTarget(path string) string
	// attachProject 는 그 대상의 프로젝트다(다시 올리기 안내가 다른 프로젝트의 동명 항목을 고치지 않게 - P14).
	attachProject() string
}

func (r addReq) mapBodies(f func(string) string) any { r.Body = f(r.Body); return r }
func (r addReq) bodyTexts() []string                 { return []string{r.Body} }
func (r addReq) attachTarget(string) string          { return r.ID }
func (r addReq) attachProject() string               { return r.Project }

func (r noteReq) mapBodies(f func(string) string) any { r.Body = f(r.Body); return r }
func (r noteReq) bodyTexts() []string                 { return []string{r.Body} }
func (r noteReq) attachTarget(string) string          { return r.ItemID }
func (r noteReq) attachProject() string {
	if r.ItemProject != "" {
		return r.ItemProject
	}
	return r.Project
}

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
func (r finishReq) attachProject() string           { return r.Project }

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
func (r amendReq) attachProject() string           { return r.Project }

// isJudgmentWrite 는 쓰기가 판단을 남기는가다(note · finish).
func isJudgmentWrite(body any) bool {
	switch body.(type) {
	case noteReq, finishReq:
		return true
	}
	return false
}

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
	// server · principal 은 이 쓰기의 목적지 · 주체다(쌍의 키 · 레코드에 묶는다).
	server, principal string
	report            *AttachReport
	refs              string
}

// attachPair 는 논리 쓰기 쌍의 파일 꼴이다. Server · Principal 은 그 쓰기의 목적지 · 주체(OutboxBinding)다 - 읽을 때 지금 것과 같아야
// 쓴다(P5, 다른 서버 · 주체로 가는 같은 원문에 첫 서버의 참조를 싣지 않는다).
type attachPair struct {
	Idem      string          `json:"idem"`
	Body      json.RawMessage `json:"body"`
	At        time.Time       `json:"at"`
	Server    string          `json:"server"`
	Principal string          `json:"principal"`
	Entries   []attach.Entry  `json:"entries"`
}

// attachLogicalKey 는 논리 쓰기 하나의 키다: 명령 · 경로 · 세션 · 목적지(서버) · 주체 · 원문 바이트. 목적지 · 주체가 다르면 다른 키다 -
// 같은 원문을 다른 서버 · 토큰으로 보내는 쓰기가 서로의 쌍을 덮거나 쓰지 않게(P5). 순수 함수다.
func attachLogicalKey(cmd, path, session, server, principal string, orig []byte) string {
	sum := sha256.Sum256([]byte(cmd + "\n" + path + "\n" + session + "\n" + server + "\n" + principal + "\n" + string(orig)))
	return hex.EncodeToString(sum[:])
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
	server, principal := OutboxBinding(c.URL, c.Token)
	pw := &preparedWrite{c: c, pairDir: w.sd.sub("attach-writes"), logical: attachLogicalKey(cmd, path, c.Session, server, principal, orig), keep: stable,
		server: server, principal: principal,
		report: &AttachReport{Target: ab.attachTarget(path), Project: ab.attachProject(), Judgment: isJudgmentWrite(body)}}
	if stable {
		if p, ok := readAttachPair(pw.pairDir, pw.logical, c.Now(), server, principal); ok {
			pw.raw, pw.idem = p.Body, p.Idem
			pw.report.Entries, pw.report.Reused = p.Entries, true
			return body, pw, nil
		}
	}
	keep := ""
	if _, isAmend := body.(amendReq); isAmend {
		cur, err := c.currentItemBody(ctx, body.(amendReq), path)
		if err != nil {
			return nil, nil, fmt.Errorf("고치기 전 지금 본문을 몰라 어느 첨부 줄이 새 줄인지 판단 못 함 - 고치지 않았다(다시 해라): %w", err)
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

// commit 은 보낼 바이트 · 키를 논리 키의 **첫 쌍**으로 원자적으로 확정한다(POST 전 - P9). 같은 논리 쓰기가 동시에 둘이면 먼저 확정한
// 쪽의 쌍이 이기고, 진 쪽은 그 쌍(바이트 · 키 · 결과)을 그대로 보낸다 - 두 판단이 서지 않는다. 확정 · 저장에 실패하면 오류다(부르는
// 쪽은 그 쓰기를 보내지 않는다 - 다시 하면 다시 올려 다른 바이트로 두 번째 판단이 설 수 있다).
func (pw *preparedWrite) commit(buf []byte, key string) ([]byte, string, error) {
	if !pw.keep || pw.report.Reused {
		return buf, key, nil
	}
	p := attachPair{Idem: key, Body: buf, At: pw.c.Now(), Server: pw.server, Principal: pw.principal, Entries: pw.report.Entries}
	got, won, err := commitAttachPair(pw.pairDir, pw.logical, p, pw.c.Now())
	if err != nil {
		return nil, "", fmt.Errorf("첨부 쓰기 쌍을 못 남겨 보내지 않았다(다시 하면 다시 올린다): %w", err)
	}
	if !won {
		pw.report.Entries, pw.report.Reused = got.Entries, true
		return got.Body, got.Idem, nil
	}
	return buf, key, nil
}

// finish 는 쓰기 결과를 첨부 결과에 싣고 꼬리 자리에 넘긴다.
func (pw *preparedWrite) finish(res WriteResult, err error) {
	pw.report.Sent, pw.report.Replayed, pw.report.Refs = err == nil && res.Sent, res.Replayed, pw.refs
	if w := pw.c.attach; w != nil {
		w.pending = append(w.pending, pw.report)
	}
}

func readAttachPair(dir, key string, now time.Time, server, principal string) (attachPair, bool) {
	raw, err := os.ReadFile(filepath.Join(dir, key+".json"))
	if err != nil {
		return attachPair{}, false
	}
	var p attachPair
	if json.Unmarshal(raw, &p) != nil || p.Idem == "" || !json.Valid(p.Body) || now.Sub(p.At) > attachPairTTL || now.Before(p.At.Add(-time.Hour)) ||
		p.Server == "" || p.Server != server || p.Principal != principal {
		return attachPair{}, false
	}
	return p, true
}

// commitAttachPair 는 쌍을 0700 디렉토리 · 0600 파일로 **먼저 온 쪽만** 넣는다: 임시 파일을 다 쓰고 fsync 한 뒤 link(2) 로 이름을 건다
// (이미 있으면 실패 - O_EXCL 과 같은 원자성). 이미 있는 쌍이 쓸 수 있으면 그것을 낸다(won 거짓). 오래됐거나 깨진 쌍이면 지우고 한 번 더
// 건다. 오래된 쌍은 이때 지운다.
func commitAttachPair(dir, key string, p attachPair, now time.Time) (attachPair, bool, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return attachPair{}, false, err
	}
	if ents, err := os.ReadDir(dir); err == nil {
		for _, e := range ents {
			if info, err := e.Info(); err == nil && now.Sub(info.ModTime()) > attachPairTTL {
				_ = os.Remove(filepath.Join(dir, e.Name()))
			}
		}
	}
	raw, err := json.Marshal(p)
	if err != nil {
		return attachPair{}, false, err
	}
	tmp, err := os.CreateTemp(dir, key+".tmp-*")
	if err != nil {
		return attachPair{}, false, err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(raw); err != nil {
		_ = tmp.Close()
		return attachPair{}, false, err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return attachPair{}, false, err
	}
	if err := tmp.Close(); err != nil {
		return attachPair{}, false, err
	}
	final := filepath.Join(dir, key+".json")
	for try := 0; try < 2; try++ {
		err := linkFn(tmp.Name(), final)
		if err == nil {
			return p, true, nil
		}
		if !errors.Is(err, os.ErrExist) {
			return attachPair{}, false, err
		}
		if got, ok := readAttachPair(dir, key, now, p.Server, p.Principal); ok {
			return got, false, nil
		}
		if rerr := os.Remove(final); rerr != nil && !os.IsNotExist(rerr) {
			return attachPair{}, false, rerr
		}
	}
	return attachPair{}, false, errors.New("쌍 자리를 두 번 다 못 잡았다")
}

// linkFn 은 쌍 이름 걸기다(시험이 실패를 끼운다).
var linkFn = os.Link

// currentItemBody 는 고칠 항목의 지금 본문이다(캐시 없이). ★ amend 와 같은 프로젝트 · 항목 · 세션으로 읽고, 응답이 그 항목이며 body 칸이
// 있을 때만 쓴다 - 빈 응답 · 다른 항목을 빈 본문으로 읽으면 있던 줄이 모두 새 줄로 보여 이 기기의 동명 파일을 올린다(P10).
func (c *Client) currentItemBody(ctx context.Context, req amendReq, path string) (string, error) {
	id := itemOfPath(path, "/amend")
	if id == "" {
		return "", errors.New("고칠 항목 id 를 경로에서 못 읽었다")
	}
	raw, err := c.ReadFresh(ctx, showPath(id, req.Project, req.SessionID))
	if err != nil {
		return "", err
	}
	return currentBodyOf(raw, id, req.Project)
}

// currentBodyOf 는 항목 응답에서 그 항목의 본문이다. 순수 함수다. 대상 신원(id · 프로젝트)이 다르거나 item · body 칸이 없으면 오류다.
func currentBodyOf(raw []byte, id, project string) (string, error) {
	var sr struct {
		Item *struct {
			Project string  `json:"Project"`
			ID      string  `json:"ID"`
			Body    *string `json:"Body"`
		} `json:"item"`
	}
	switch err := json.Unmarshal(raw, &sr); {
	case err != nil:
		return "", fmt.Errorf("항목 응답 해석 실패: %w", err)
	case sr.Item == nil || sr.Item.Body == nil:
		return "", errors.New("항목 응답에 본문 칸이 없다")
	case sr.Item.ID != id:
		return "", fmt.Errorf("다른 항목(%s)의 응답이 왔다", clip(sr.Item.ID, 80))
	case project != "" && sr.Item.Project != project:
		return "", fmt.Errorf("다른 프로젝트(%s)의 항목이 왔다", clip(sr.Item.Project, 80))
	}
	return *sr.Item.Body, nil
}

// attachHoldsReplay 는 아웃박스 줄을 재생하지 않고 남길 까닭이다(빈 글이면 보낸다): 자동 첨부가 켜졌는데 줄의 본문 칸에 바꾸지 않은
// 첨부 줄(로컬 경로)이 있다. fd attach --send-held 로 고른 그 줄 하나는 보낸다.
func (c *Client) attachHoldsReplay(e OutboxEntry) string {
	if c.attach == nil || !c.attach.on || (c.sendHeld != "" && e.Key == c.sendHeld) {
		return ""
	}
	if !attachHeldBody(e.Body) {
		return ""
	}
	return "본문에 바꾸지 않은 첨부 줄(로컬 경로)이 있어 자동 첨부가 켜진 지금은 재생하지 않고 따로 남긴다(옛 판 · 꺼짐 때 쌓인 줄 - 같은 " +
		"서버의 다른 줄은 계속 나간다). 그대로 보내려면 fd attach --send-held " + clip(e.Key, 80)
}

// attachHeldBody 는 쓰기 본문(JSON)의 본문 칸에 바꾸지 않은 첨부 줄이 있는가다. 순수 함수다.
func attachHeldBody(body []byte) bool {
	var probe struct {
		Body      *string `json:"body"`
		Followups []struct {
			Body string `json:"body"`
		} `json:"followups"`
	}
	if json.Unmarshal(body, &probe) != nil {
		return false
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
			return true
		}
	}
	return false
}

// heldEntries 는 자동 첨부가 켜진 지금 첨부 줄 때문에 보류되는 아웃박스 줄들이다(fd doctor · fd attach --send-held).
func (c *Client) heldEntries() []OutboxEntry {
	if c.attach == nil || !c.attach.on {
		return nil
	}
	var out []OutboxEntry
	for _, ob := range c.queues() {
		es, err := ob.List()
		if err != nil {
			continue
		}
		for _, e := range es {
			if attachHeldBody(e.Body) {
				out = append(out, e)
			}
		}
	}
	return out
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
	if s >= 300 && s < 400 {
		// 따르지 않은 리다이렉트(본문을 되감을 수 없는 PUT 은 CheckRedirect 전에 3xx 가 그대로 온다) - 전송 거절이다(P8).
		return fmt.Errorf("%w: 서버가 리다이렉트(%d)로 답했다", attach.ErrRefused, s)
	}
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
	resp, err := s.c.send(ctx, s.httpClient(false), http.MethodGet, attachLimitsPath, nil, -1, "", "", nil)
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
	resp, err := s.c.send(ctx, s.httpClient(false), http.MethodHead, "/api/v1/attachments/"+sha, nil, -1, "", "", nil)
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
	hc := s.httpClient(true)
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
	resp, err := s.c.send(ctx, hc, http.MethodPut, "/api/v1/attachments/"+sha, pr, size, "application/octet-stream", "",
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

// httpClient 는 첨부 요청의 HTTP 클라이언트다: 이 클라이언트 전송의 사본이고 **리다이렉트를 하나도 따르지 않는다**(P8 - 같은 출처 안
// 다른 기준 경로로 sha · 바이트가 가지 않게, 전송 거절로 낸다). noTimeout 이면 전체 기한을 없앤다(올리기 본문 - 문맥 · 무진척 감시가 끊는다).
func (s *attachServer) httpClient(noTimeout bool) *http.Client {
	hc := *s.c.HTTP
	hc.CheckRedirect = refuseRedirect
	if noTimeout {
		hc.Timeout = 0
	}
	return &hc
}

// refuseRedirect 는 모든 리다이렉트를 전송 거절로 낸다.
func refuseRedirect(req *http.Request, _ []*http.Request) error {
	return &TransportRefusal{Reason: "첨부 요청은 리다이렉트를 따르지 않는다(" + clip(req.URL.Path, 120) + ") - 서버 주소를 고쳐라"}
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

// refusedSample 은 참조 결과 머리의 거절 표본(first=<sha>:<code>,…)에 이름 거절(store.RefDeniedName)과 그 밖의 거절이 있나다. 순수 함수다.
// 표본은 앞 몇 개뿐이라 「없음」은 단정이 아니다 - 이름 거절이 보이면 다시 채우기가 헛걸음인 줄이 있다는 것만 알린다.
func refusedSample(v string) (denied, other bool) {
	for _, part := range strings.Split(v, ";") {
		k, val, ok := strings.Cut(strings.TrimSpace(part), "=")
		if !ok || strings.TrimSpace(k) != "first" {
			continue
		}
		for _, x := range strings.Split(val, ",") {
			if _, code, ok := strings.Cut(strings.TrimSpace(x), ":"); ok && code == store.RefDeniedName {
				denied = true
			} else {
				other = true
			}
		}
	}
	return denied, other
}

// Tail 은 첨부 꼬리 줄이다: 머리(셈 · 참조 결과) + 파일마다 결과 한 줄 + 못 올린 파일의 다음 할 일. local 이면 이 기기 화면(사람 셸)이라
// 원경로로 다시 올리는 명령을 싣고, 아니면(MCP 결과 · 훅 결과 · 로그) 밑이름 · 사유만 싣는다. 바꾼 줄이 없으면 빈 글이다.
//
// ★ 참조 결과는 **이번 응답 머리**(Fd-Attachment-Refs)가 있으면 그것이 먼저다 - 짝을 다시 썼어도 이번 POST 가 처음 닿은 것일 수 있다.
// ★ 다시 할지 · 고칠 길은 attach.NextOf 한 표를 읽는다(backfill 과 같은 판정 · 같은 attach.FixLines): 「다시:」는 Retry 인 사유에,
// 「고친 뒤:」는 고친 뒤 같은 경로로 올리는 사유(ThenCmd)에 낸다 - 자동 첨부 줄은 원경로를 잃으니 꼬리가 유일한 복구 단서다. 판단(note ·
// finish)은 amend 로 못 고치므로 「새 note 로 참조 줄」을 낸다(minor).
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
	case !r.Sent:
		head += " · 쓰기가 아직 서버에 없다(참조는 쓰기가 닿을 때 채워진다)"
	case r.Refs != "" && k > 0:
		head += fmt.Sprintf(" · 참조 거절 %d(fd show 로 확인", k)
		denied, other := refusedSample(r.Refs)
		if denied {
			head += " - 이름이 숨김 · 비밀 꼴이라 참조가 안 된 줄이 있다: 다시 채우기로 안 풀린다, 이름을 고쳐 다시 적는다"
		}
		if other || !denied {
			head += " - 저장된 본문으로 다시 채우는 길은 POST /api/v1/attachments/refs"
		}
		head += ")"
	case r.Refs != "" && k == 0:
	case r.Replayed || r.Reused:
		head += " · 참조는 첫 요청 때 결과"
	default:
		head += " · 참조 모름"
	}
	if r.Reused {
		head += " (같은 요청의 첫 결과를 그대로 보냈다 - 다시 올리지 않았다)"
	}
	lines := []string{head}
	retry, then := false, false // 다시 할 실패 · 고친 뒤 같은 경로로 올릴 실패가 있나(이 기기 밖 화면의 명령 틀)
	var fixes attach.FixLines   // 사유마다의 고칠 길 · 다시 하기 전 할 일(attach.NextOf 한 표 - 같은 글은 한 줄로 모은다)
	for _, e := range r.Entries {
		switch e.Outcome {
		case attach.Uploaded, attach.Present:
			lines = append(lines, "  "+e.Name+": "+string(e.Outcome)+" ("+e.Kind+" "+clip(e.SHA, 12)+")")
			continue
		}
		lines = append(lines, "  "+e.Name+": 못 올림 - "+e.Reason)
		n := fixes.Add(e.Reason)
		if !n.Cmd() || e.Local == "" {
			continue
		}
		label := "다시"
		if n.Retry {
			retry = true
		} else {
			then, label = true, "고친 뒤"
		}
		if local {
			lines = append(lines, "    "+label+": "+r.retryCmd(e.Kind, shellq.Word(e.Local)))
		}
	}
	if retry && !local {
		lines = append(lines, "  다시 올리기: "+r.retryCmd("<종류>", "<경로>"))
	}
	if then && !local {
		lines = append(lines, "  고친 뒤 올리기: "+r.retryCmd("<종류>", "<경로>"))
	}
	if (retry || then) && r.Judgment {
		lines = append(lines, "  (판단은 고쳐 쓸 수 없다 - 올린 뒤 나온 참조 줄을 새 note 로 남겨라)")
	}
	lines = append(lines, fixes.Lines("  ")...)
	if failed > 0 && r.ScopeWhy != "" {
		lines = append(lines, "  (세션 스크래치 허용 없음: "+clip(r.ScopeWhy, 160)+")")
	}
	return strings.Join(lines, "\n")
}

// retryCmd 는 다시 올리기 명령이다 - 원래 대상 · 프로젝트 · 종류를 싣는다(P14). 판단이면 --item 없이 참조 줄만 낸다.
func (r *AttachReport) retryCmd(kind, path string) string {
	cmd := "fd attach " + path + " --kind " + kind
	if r.Target != "" && !r.Judgment {
		cmd += " --item " + shellq.Word(r.Target)
	}
	if r.Project != "" {
		cmd += " --project " + shellq.Word(r.Project)
	}
	return cmd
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
			// ★ 임시 뿌리는 cc 를 몰라도 늘 넣는다 - 지키는 구역이라 cc 없음이면 그 안은 어떤 attach_roots 로도 안 풀린다(P1).
			// attach_roots 는 쓰기마다 설정을 다시 읽어 그 항목의 지금 허가를 쓴다(철회 반영 - P7).
			roots, _ := AttachRootsNow(a.env, homeDir(a.env), c.Endpoint.AttachServer, c.URL)
			// (가) 이 세션이 묶인 저장소의 워크트리 - 이 클라이언트를 고른 저장소(cliRepo)가 요청이 가는 그 항목에 묶였을 때만.
			repo := RepoRootsNow(a.env, homeDir(a.env), a.cliRepo, c.Endpoint.AttachServer, a.proj.Worktree)
			return attach.Scope{CC: cc, TmpRoots: claudeTmpRootsFn(), Roots: roots, RepoRoots: repo}, why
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

const attachHelp = "fd attach <경로> [--item <id>] [--kind 그림|영상|파일] [--project p]  |  fd attach --allow <폴더> | --disallow <폴더> [--server <서버>]" +
	"  |  fd attach --send-held <키>  |  fd attach --backfill --root <폴더>… [--project p] [--item <id> [--body-sha <앞자리>]] [--apply]"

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
	sendHeld := fs.String("send-held", "", "첨부 줄 때문에 보류한 아웃박스 줄 하나(키)를 원문 그대로 보낸다")
	backfill := fs.Bool("backfill", false, "열린 항목 본문의 이관 전 로컬 경로 줄을 올려 att: 줄로 고친다(기본은 마른 실행)")
	var roots stringList
	fs.Var(&roots, "root", "--backfill 이 올려도 되는 폴더(반복 지정 가능 - 이 실행에 준 폴더만 쓴다)")
	apply := fs.Bool("apply", false, "--backfill 이 실제로 올리고 고친다(없으면 목록만)")
	bodySHA := fs.String("body-sha", "", "--backfill --item 의 남이 쓴 본문을 고칠 때 마른 실행이 찍은 본문 해시 앞자리(본 것을 올린다)")
	path, rest := TakeFirstPositional(args)
	if err := fs.Parse(rest); err != nil {
		return 2
	}
	var set []string
	fs.Visit(func(f *flag.Flag) { set = append(set, f.Name) })
	if *backfill {
		o := backfillOpts{project: *project, roots: roots, apply: *apply, session: *session, item: strings.TrimSpace(*item),
			bodySHA: strings.ToLower(strings.TrimSpace(*bodySHA))}
		if why := backfillArgsRefusal(set, path != "" || fs.NArg() > 0, o); why != "" {
			fmt.Fprintln(out, why)
			return 2
		}
		return a.runBackfill(ctx, out, o)
	}
	if *apply || len(roots) > 0 || *bodySHA != "" {
		fmt.Fprintln(out, "--apply · --root · --body-sha 는 --backfill 과만 쓴다:\n  "+attachHelp)
		return 2
	}
	if *allow != "" || *disallow != "" {
		return a.runAttachRoots(out, *allow, *disallow, *server)
	}
	if k := strings.TrimSpace(*sendHeld); k != "" {
		return a.runSendHeld(ctx, out, k)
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
	if strings.ContainsAny(path, "\r\n") {
		fmt.Fprintln(out, "경로에 줄바꿈이 있다 - 파일 하나의 경로만 줘라")
		return 2
	}
	abs := path
	if strings.HasPrefix(abs, "~/") {
		abs = filepath.Join(w.home, abs[2:])
	} else if !strings.HasPrefix(abs, "/") {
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
	// ★ 본문 파서를 거치지 않고 종류 + 경로 하나로 부른다(P14) - 경로 글자가 규약 줄 문법으로 읽혀 다른 파일을 건드리지 않게.
	line, e := run.One(ctx, probe, abs)
	if e.Outcome == attach.Failed {
		rep := &AttachReport{Entries: run.Entries(), ScopeWhy: why, Target: strings.TrimSpace(*item), Project: strings.TrimSpace(*project)}
		fmt.Fprintln(out, rep.Tail(true))
		return 1
	}
	if k == "" {
		k = attach.KindOf(e.Class)
		line = attach.RefLine(k, e.SHA, e.Name)
	}
	fmt.Fprintf(out, "올렸다(%s): %s\n", e.Outcome, line)
	if strings.TrimSpace(*item) == "" {
		fmt.Fprintln(out, "이 줄을 판단 · 항목 본문에 넣어라(판단은 고쳐 쓸 수 없으니 새 note 로 - 참조가 생기기 전 올리기는 7일 뒤 지워진다).")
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
	pf := ""
	if project != "" {
		pf = " --project " + shellq.Word(project)
	}
	fmt.Fprintln(out, "본문 전체를 고치는 명령: fd show "+shellq.Word(item)+pf+" 로 지금 본문을 보고, fd amend "+shellq.Word(item)+pf+
		" --body - --reason '첨부 다시 올림'")
	return 0
}

// runAttachRoots 는 서버 항목의 첨부 허용 폴더를 고친다. 더할 때는 허가 목적지(attach_roots_for)를 지금 그 항목 주소로, 그 폴더의 신원
// (attach_roots_id)을 지금 연 디렉토리로 적는다 - 주소가 바뀌거나 폴더 · 링크 대상이 바뀌면 허가가 따라가지 않는다(설계 B1 · P8).
// ★ 기본 대상은 이 실행의 요청이 실제로 토큰을 고른 항목이다(Endpoint.AttachServer - P7). 더하기 · 빼기는 같은 정규화(~ 펴기 · 정리)로
// 맞댄다 - `~/x` 로 적힌 뿌리도 `--disallow` 가 뺀다.
func (a *App) runAttachRoots(out io.Writer, allow, disallow, server string) int {
	home := homeDir(a.env)
	path, _ := ConfigPath(a.env, home)
	name := strings.TrimSpace(server)
	if name == "" {
		name = a.cli.Endpoint.AttachServer
	}
	if name == "" {
		fmt.Fprintln(out, "허용 폴더를 고칠 서버 항목을 못 골랐다(이 실행의 요청이 저장된 토큰의 서버 항목으로 안 간다 - FD_TOKEN · FD_URL 덮기) - "+
			"--server <이름> 을 줘라")
		return 2
	}
	dir := allow
	if dir == "" {
		dir = disallow
	}
	dir = normRootPath(dir, home)
	if !filepath.IsAbs(dir) {
		fmt.Fprintln(out, "허용 폴더는 절대 경로로 줘라")
		return 2
	}
	id := ""
	if allow != "" {
		var err error
		if id, _, err = attach.IdentifyRoot(dir, home); err != nil {
			fmt.Fprintln(out, "그 폴더를 허가하지 않았다: "+clip(err.Error(), 200))
			return 1
		}
	}
	var msg string
	removed := 0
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
		roots, ids, dropped := []string{}, map[string]string{}, 0
		for _, r := range e.AttachRoots {
			switch {
			case normRootPath(r, home) == dir:
				removed++
			case allow != "" && e.AttachFor != dest:
				dropped++ // 다른 목적지에 준 옛 허가는 새 목적지로 옮기지 않는다
			default:
				roots = append(roots, r)
				if v := e.AttachIDs[r]; v != "" {
					ids[r] = v
				}
			}
		}
		if allow != "" {
			roots = append(roots, dir)
			ids[dir] = id
			msg = "더했다: " + dir + " (허가 목적지 " + dest + ")"
			if dropped > 0 {
				msg += fmt.Sprintf(" - 다른 목적지에 준 옛 허가 %d개는 지웠다", dropped)
			}
			e.AttachFor = dest
		} else {
			if removed == 0 {
				return fmt.Errorf("서버 항목 %q 의 허용 폴더에 %s 가 없다", name, dir)
			}
			msg = "뺐다: " + dir
		}
		e.AttachRoots, e.AttachIDs = roots, ids
		if len(ids) == 0 {
			e.AttachIDs = nil
		}
		cfg.Servers = append([]ServerEntry(nil), cfg.Servers...)
		cfg.Servers[i] = e
		return nil
	})
	if err != nil {
		fmt.Fprintln(out, "허용 폴더를 못 고쳤다: "+err.Error())
		return 1
	}
	fmt.Fprintln(out, msg+" (서버 항목 "+name+")")
	if !attachOn(a.env) {
		fmt.Fprintln(out, "자동 첨부는 꺼져 있다("+attachSwitchEnv+"=1 일 때만 쓰기 본문의 줄을 올린다). fd attach <경로> 는 늘 된다.")
	}
	return 0
}

// normRootPath 는 허용 폴더 글자의 정규형이다: `~/` 를 home 으로 펴고 정리한다. 순수 함수다. 더하기 · 빼기 · 판정 맞대기가 이 하나를 쓴다.
func normRootPath(p, home string) string {
	p = strings.TrimSpace(p)
	if strings.HasPrefix(p, "~/") && home != "" {
		p = filepath.Join(home, p[2:])
	}
	if !filepath.IsAbs(p) {
		return p
	}
	return filepath.Clean(p)
}

// runSendHeld 는 첨부 줄 때문에 보류한 아웃박스 줄 **하나**(키)를 원문 그대로 보낸다(P15) - 그 줄의 로컬 경로가 서버로 간다는 것을 사람이
// 골랐을 때만. 다른 보류 줄은 그대로 남는다. 묶음(서버 · 주체) 판정 · 재생 규칙은 보통 재생과 같다.
func (a *App) runSendHeld(ctx context.Context, out io.Writer, key string) int {
	a.cli.sendHeld = key
	defer func() { a.cli.sendHeld = "" }()
	before := a.cli.heldEntries()
	found := false
	for _, e := range before {
		found = found || e.Key == key
	}
	if !found {
		fmt.Fprintln(out, "그 키의 보류 줄이 없다(fd doctor 가 보류 줄 키를 낸다)")
		return 1
	}
	res := a.cli.Flush(ctx)
	for _, e := range a.cli.heldEntries() {
		if e.Key == key {
			fmt.Fprintln(out, "보내지 못했다(줄은 남았다): "+clip(res.Detail, 300))
			return 1
		}
	}
	fmt.Fprintln(out, "보냈다: "+clip(key, 80)+" (원문 그대로 - 그 줄의 첨부는 로컬 경로 글로 남는다)")
	return 0
}

// attachDoctorLines 는 fd doctor 의 첨부 줄이다: 스위치, 이 세션 몫 허용 뿌리(쓸 수 있는 수 · 뺀 까닭), 서버 항목 attach_roots 를 안 쓴 까닭.
func (a *App) attachDoctorLines() []string {
	state := "꺼짐(" + attachSwitchEnv + "=1 일 때만 쓰기 본문의 그림 · 영상 · 파일 줄을 올린다)"
	on, known := attachSwitch(a.env)
	if on {
		state = "켜짐"
	}
	lines := []string{"  자동 첨부 " + state}
	if !known {
		v, _ := a.env(attachSwitchEnv)
		lines = append(lines, "  ! "+attachSwitchEnv+"="+clip(strings.TrimSpace(v), 40)+" 를 모른다 - 꺼짐으로 본다(켜려면 1 · true · on · yes)")
	}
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
	if _, w := AttachRootsNow(a.env, a.cli.attach.home, a.cli.Endpoint.AttachServer, a.cli.URL); w != "" {
		lines = append(lines, "  ! "+clip(w, 300))
	}
	if held := a.cli.heldEntries(); len(held) > 0 {
		lines = append(lines, fmt.Sprintf("  ! 첨부 줄(로컬 경로) 때문에 보류한 아웃박스 줄 %d건 - 같은 서버의 다른 줄은 나간다. 하나씩 원문 그대로 보내려면 "+
			"fd attach --send-held <키>(로컬 경로 글이 서버로 간다), 한꺼번에는 "+attachSwitchEnv+"=0 으로 한 번 재생:", len(held)))
		for _, e := range held {
			lines = append(lines, "    "+clip(e.Key, 80))
		}
	}
	return lines
}
