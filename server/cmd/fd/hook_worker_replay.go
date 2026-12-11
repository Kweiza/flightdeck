package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/kweiza/flightdeck/internal/api"
	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/service"
)

// 작업자 닫기의 finish 한 번과 그 복구다(hook_worker.go 의 FD_FINISH 갈래 · `fd hook worker-replay`).
//
// ★ 서버는 규약에 어긋난 finish 를 통째로 거절한다(판단 · 후속 · 닫힘 0). 그때 작업자의 보고가 결과 줄 한 토막으로만 남으면 일을 잃는다.
// 그래서 훅은 세 파일을 0600 으로 남긴다:
//
//   - <밑이름>.report.txt  원보고(FD_FINISH … FD_END 원문).
//   - <밑이름>.replay.json **실제로 보낸 요청**(첨부 바꾸기 뒤 본문 · 나눈 뒤 후속 배열 · 결말 · 폐기 사유) - 사람이 고치는 몫은 이것뿐이다.
//   - <밑이름>.bind.json   묶음(서버 · 주체 지문 · 프로젝트 · 세션 · 항목 · 띄우기 기록 · 미룬 후속 · 수집 카드 · 보낸 요청의 지문 · 첫 결과).
//     고치는 파일과 따로 둔다 - 다시 태우기는 이 묶음과 지금 환경이 같을 때만 쓴다(이 작업자에게 맡긴 카드만, 그 서버 · 프로젝트 · 세션으로).
//
// `fd hook worker-replay <…replay.json>` 이 그 요청을 같은 함수(runWorkerFinish)로 다시 태우고, 성공하면 훅의 성공과 같은 꼬리
// (workerCloseDone - 띄우기 기록에서 빼기 · 미룬 후속 수집)를 지난다.
//
// ★ 같은 요청은 같은 멱등 키다(키는 요청 바이트에서 짓는다). 확정 거절(4xx)을 받은 요청을 고치지 않고 다시 부르면 서버는 첫 거절을 되돌려
// 줄 뿐이라, 보내지 않고 첫 결과를 보여 준 채 멈춘다 - 고치면(본문 · 후속 · 결말) 바이트가 달라져 새 키다. 결과 모름이었던 요청은 그대로
// 보낸다: 서버가 이미 닫았으면 첫 응답이 재생된다.

// finishCmd 는 runFinish 가 Client.Write 에 싣는 동사 이름이다(writeRecord.Cmd 와 맞댄다).
const finishCmd = "finish"

// workerFinish 는 작업자 닫기의 finish 요청 하나다(= .replay.json). 사람이 고치는 칸만 싣는다.
type workerFinish struct {
	Outcome string `json:"outcome"`
	// CloseReason 은 dropped 의 사유다(훅은 「작업자 보고」).
	CloseReason string `json:"close_reason,omitempty"`
	// Body 는 실제로 보낸 판단 본문이다(미룬 후속 덩이를 붙이고 첨부를 바꾼 뒤).
	Body string `json:"body"`
	// Followups 는 실제로 보낸 후속 배열이다(SplitWorkerFollowups 가 나눈 뒤 - 다시 나누지 않는다). JSON 배열 그대로라 손으로 고친다.
	Followups json.RawMessage `json:"followups,omitempty"`
}

// workerBind 는 다시 태우기의 묶음이다(= .bind.json). 고치는 칸이 아니다.
type workerBind struct {
	// Root 는 훅이 묶은 주 저장소다.
	Root string `json:"root"`
	// Server · Principal 은 그때의 서버 주소 · 자격 지문이다(OutboxBinding - 토큰 원값 없음).
	Server    string `json:"server"`
	Principal string `json:"principal"`
	Project   string `json:"project"`
	CCSession string `json:"cc_session"`
	// FDSession 은 그 finish 가 실린 fd 세션이다(비면 세션을 못 열어 보내지 않았다).
	FDSession string `json:"fd_session,omitempty"`
	Item      string `json:"item"`
	// LaunchToolUse 는 이 작업자를 띄운 호출이다(띄우기 기록에서 뺄 자리).
	LaunchToolUse string `json:"launch_tool_use,omitempty"`
	// Deferred · Sink 는 미룬 후속 줄과 그때의 수집 카드다(성공하면 그 카드에 모은다 - 훅의 성공과 같은 꼬리).
	Deferred []string `json:"deferred,omitempty"`
	Sink     string   `json:"sink,omitempty"`
	// SentSHA256 은 남긴 .replay.json 내용의 지문(requestDigest)이다. Definite 는 첫 결과가 확정 거절이었나, Result 는 그 결과 글이다.
	SentSHA256 string `json:"sent_sha256"`
	Definite   bool   `json:"definite"`
	Result     string `json:"result,omitempty"`
	// Step 은 처음 거절된 단계(workerStep*)다: finish 묶음이면 pick · unlabel · finish 가운데 처음 확정 거절된 것(앞 단계가 거절돼도 뒤
	// 단계는 이어 간다 - 진단용이다), 사람 차례 돌림 · 막힘 묶음이면 owner · blocked 다. Code · Turn 은 다시 태우기의 판단 재료다: finish
	// 묶음이면 **finish 의** 거절 코드와 그 current 의 차례(물은 차례 관문의 409 asker_only 가 싣는 처음 진입 id, 없으면 0)다 - Definite 가
	// finish 의 결과이므로 같은 축에서 읽는다(앞 단계의 선점 거절 코드로 「아직 준비 안 됨」인 finish 를 막거나 차례 조건을 빠뜨리지 않게).
	// 사람 차례 돌림 · 막힘 묶음이면 그 꼬리표 쓰기의 것이다. 이 칸이 없는 옛 묶음은 지금처럼 다룬다(고치지 않은 확정 거절은 막는다).
	Step string `json:"step,omitempty"`
	Code string `json:"code,omitempty"`
	Turn int64  `json:"turn,omitempty"`
	// Mark 는 그 거절 current 의 세대(물은 세션을 정한 기록 id - 넘기기 표지가 있는 서버의 409 가 싣는다, 없으면 0)다. 다시 태우기가
	// expect_mark 로 싣는다 - 그 사이 넘겨졌으면 receiver_changed 로 인계된다. 이 칸이 없는 asker_only 묶음은 넘기기 표지가 있는 서버에서
	// 인계한다(넘기기 앞 세대를 증명하지 못한다).
	Mark int64 `json:"mark,omitempty"`
}

// workerExpect 는 작업자 닫기의 finish 가 싣는 조건이다(다시 태우기만 - 첫 닫기는 빈 값): 차례(expect_turn) · 세대(expect_mark).
type workerExpect struct{ Turn, Mark int64 }

// 묶음의 단계(workerBind.Step)다.
const (
	workerStepPick    = "pick"
	workerStepUnlabel = "unlabel"
	workerStepFinish  = "finish"
	workerStepOwner   = "owner"
	workerStepBlocked = "blocked"
)

// requestDigest 는 요청의 지문이다(칸 순서 · 공백 · 후속 배열의 들여쓰기와 무관하게 - 다시 직렬화한 바이트로 잰다).
func requestDigest(w workerFinish) string {
	if len(w.Followups) > 0 {
		var v any
		if json.Unmarshal(w.Followups, &v) == nil {
			if b, err := json.Marshal(v); err == nil {
				w.Followups = b
			}
		}
	}
	b, _ := json.Marshal(w)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// finishArgs 는 runFinish 의 인자다. 본문은 `--body -`(stdin)로 넘긴다 - 인자로 나르면 `@` · `-` 로 시작하는 본문이 다른 뜻이 된다.
func (w workerFinish) finishArgs(item, project string) []string {
	args := []string{item, "--body", "-", "--outcome", w.Outcome}
	if project != "" {
		args = append(args, "--project", project)
	}
	if w.CloseReason != "" {
		args = append(args, "--close-reason", w.CloseReason)
	}
	if f := strings.TrimSpace(string(w.Followups)); f != "" && f != "null" {
		args = append(args, "--followups", f)
	}
	return args
}

// workerFinishResult 는 runWorkerFinish 의 결과다.
type workerFinishResult struct {
	OK  bool
	Out string // runFinish 의 출력
	Rec *writeRecord
	// Definite 는 실패가 확정(서버 4xx · 아예 안 보냄)인가다. 거짓이면 결과 모름(미도달 · 5xx · 응답 잃음)이다.
	Definite bool
	// Restored 는 뗀 status:running 을 되달았나다.
	Restored bool
	// LabelNote 는 꼬리표 떼기 · 되달기의 덧말이다(없으면 빈 글).
	LabelNote string
	// Step 은 pick · unlabel · finish 가운데 처음 확정 거절된 단계(진단용), Code · Turn 은 finish 거절의 코드 · current 의 차례다(보낸
	// finish 가 없으면 빈 값 - workerBind 의 같은 칸).
	Step string
	Code string
	Turn int64
	Mark int64
}

// refused 는 단계 step 의 쓰기 결과 rec 가 확정 거절이고 앞서 거절된 단계가 없으면 그 단계를 처음 거절로 남긴다(진단용 - 다시 태우기의
// 판단 재료는 finish 의 거절에서 따로 읽는다).
func (r *workerFinishResult) refused(step string, rec *writeRecord) {
	if r.Step == "" && rec.definitelyRefused() {
		r.Step = step
	}
}

// fdCallW 는 fdCall 에 그 호출의 마지막 쓰기 결과를 더한다(Client.lastWrite). 출력 글을 해석하지 않고 값으로 읽는다.
func (a *App) fdCallW(ctx context.Context, run func(*App, context.Context, []string, io.Writer) int, body string, args ...string) (int, string, *writeRecord) {
	a.cli.lastWrite = nil
	code, out := a.fdCall(ctx, run, body, args...)
	return code, out, a.cli.lastWrite
}

// runWorkerFinish 는 작업자 카드 하나를 닫는다: pick → status:running 떼기 → finish → (확정 거절이면) 되달기. 훅과 worker-replay 가 이
// 하나를 지난다. sess 는 `--cc-session` 인자다(비면 없음). 세 쓰기 모두 같은 프로젝트(project)로 간다. 셋 가운데 처음 확정 거절된 단계를
// 결과에 남긴다.
//
// ★ expectTurn 이 0 이 아니면(물은 차례 관문에 막혔던 보고의 다시 태우기 - 관문 표지를 확인한 뒤에만 준다) 차례 조건(--expect-turn)을 실은
// finish **하나만** 보낸다 - pick · 꼬리표 떼기를 먼저 보내지 않는다. 그 둘은 서버가 차례를 재기 전의 쓰기라, 물은 대화가 running 을 달아
// 차례를 끝낸 카드에서 pick 이 차례 밖이라 서고(선점 행 = 이 세션) running 떼기가 끝난 차례를 되살려, 뒤의 finish 가 같은 차례 · 선점 행
// 예외로 그 카드를 닫는다. finish 는 차례 확인과 닫기를 한 쓰기 Tx 에서 한다(열린 물은 차례면 running 이 없으므로 뗄 것도 없다).
//
// ★ 되달기는 셋이 모두 설 때만이다: (1) 실제로 뗐다(label 응답의 removed), (2) finish 가 확정 거절이다(결과 모름이면 서버가 이미 닫았을 수
// 있어 건드리지 않는다), (3) 이 세션이 그 카드를 쥐었고(처음 pick 성공) 지금 그 카드에 running 이 없다(되달기 직전 다시 읽음) - 그 사이 다른
// 세션이 다시 띄웠으면(running 을 달았으면) 되달아 띄운 세션(dispatched_by)을 덮지 않는다. (3) 은 서버 조건부가 아니라 직전 읽기다 - 남는
// 틈은 읽기와 쓰기 사이 한 왕복이다.
func (a *App) runWorkerFinish(ctx context.Context, item, project string, w workerFinish, sess []string, expect workerExpect) workerFinishResult {
	with := func(args ...string) []string {
		if project != "" {
			args = append(args, "--project", project)
		}
		return append(args, sess...)
	}
	var r workerFinishResult
	picked, removed := 1, false // 차례 조건이면 pick 을 안 보낸다 - 되달기 조건 (3)(이 세션이 쥐었다)이 서지 않는다
	args := w.finishArgs(item, "")
	if expect.Mark > 0 {
		args = append(args, "--expect-mark", strconv.FormatInt(expect.Mark, 10))
	}
	if expect.Turn > 0 {
		args = append(args, "--expect-turn", strconv.FormatInt(expect.Turn, 10))
	} else {
		// 이미 쥐었으면 재개로 성공한다. 남이 쥐었으면 실패 - 닫힘 여부는 finish 결과가 정한다
		var rec *writeRecord
		picked, _, rec = a.fdCallW(ctx, (*App).runPick, "", with(item)...)
		r.refused(workerStepPick, rec)
		// 꼬리표는 finish 앞에서 뗀다: 서버는 끝난 항목의 꼬리표를 고치지 않는다(400)
		code, o, rec := a.fdCallW(ctx, (*App).runLabel, "", with(item, "--rm", judge.StatusRunning)...)
		if code != 0 {
			r.LabelNote = " (꼬리표 실패 " + runeHead(o, 120) + ")"
			r.refused(workerStepUnlabel, rec)
		} else {
			removed = labelRemoved(rec, judge.StatusRunning)
		}
	}
	code, out, rec := a.fdCallW(ctx, (*App).runFinish, w.Body, with(args...)...)
	r.Out, r.Rec = out, rec
	if code == 0 {
		r.OK = true
		return r
	}
	r.refused(workerStepFinish, r.Rec)
	// 아예 안 보냈으면(인자 거절 · 세션을 못 엶 · 관문 표지 없음) 닫히지 않은 것이 확정이다
	r.Definite = r.Rec == nil || r.Rec.Cmd != finishCmd || r.Rec.definitelyRefused()
	if r.Rec != nil && r.Rec.Cmd == finishCmd { // 다시 태우기의 판단 재료는 finish 의 거절이다(workerBind.Code · Turn · Mark)
		_, r.Code, _ = r.Rec.refusalCodes()
		cur := r.Rec.refusalCurrent()
		r.Turn, r.Mark = cur.Turn, cur.Mark
	}
	switch {
	case !removed:
	case !r.Definite:
		r.LabelNote += " (결과 모름 - status:running 을 뗀 채 두었다, 보드에서 닫혔는지 확인)"
	case picked != 0:
		r.LabelNote += " (이 세션이 쥔 카드가 아니라 status:running 을 되달지 않았다)"
	default:
		if again, why := a.labelsNow(ctx, item, project, sess); why != "" {
			r.LabelNote += " (지금 꼬리표를 못 읽어 status:running 을 되달지 않았다 " + why + ")"
		} else if slices.Contains(again, judge.StatusRunning) {
			r.LabelNote += " (그 사이 다시 띄워져 status:running 을 되달지 않았다)"
		} else if c, ro := a.fdCall(ctx, (*App).runLabel, "", with(item, "--add", judge.StatusRunning)...); c != 0 {
			r.LabelNote += " (status:running 되달기 실패 " + runeHead(ro, 120) + ")"
		} else {
			r.Restored = true
			r.LabelNote += " (status:running 되담)"
		}
	}
	return r
}

// labelsNow 는 그 카드의 지금 꼬리표를 서버에서 새로 읽는다(캐시 아님). 못 읽으면 까닭을 낸다.
func (a *App) labelsNow(ctx context.Context, item, project string, sess []string) ([]string, string) {
	s := ""
	if len(sess) == 2 {
		s, _ = a.sessionID(ctx, sess[1])
	}
	raw, err := a.cli.ReadFresh(ctx, showPath(item, a.TargetProject(project), s))
	if err != nil {
		return nil, runeHead(err.Error(), 120)
	}
	var res service.ShowResult
	if err := json.Unmarshal(raw, &res); err != nil {
		return nil, "응답 해석 실패"
	}
	return res.Item.Labels, ""
}

// labelResult 는 그 label 쓰기의 응답이다. 보내서 성공한 쓰기만 ok 다.
func labelResult(rec *writeRecord) (service.LabelResult, bool) {
	var res service.LabelResult
	if rec == nil || rec.Cmd != CmdLabel || rec.Err != nil || !rec.Sent || json.Unmarshal(rec.Body, &res) != nil {
		return service.LabelResult{}, false
	}
	return res, true
}

// labelRemoved 는 그 label 쓰기가 꼬리표 l 을 실제로 뗐나다(응답의 removed).
func labelRemoved(rec *writeRecord, l string) bool {
	res, ok := labelResult(rec)
	return ok && slices.Contains(res.Removed, l)
}

// labelAdded 는 그 label 쓰기가 꼬리표 l 을 실제로 달았나다(응답의 added - 이미 있던 꼬리표는 없다).
func labelAdded(rec *writeRecord, l string) bool {
	res, ok := labelResult(rec)
	return ok && slices.Contains(res.Added, l)
}

// sentRequest 는 그 finish 가 전송에 실은 요청에서 고칠 칸을 옮긴다(첨부를 바꾼 뒤 본문 · 후속). 보내기 전에 멈췄으면 w 그대로다 -
// 첨부를 바꾼 요청이 남아야 작업자 임시 파일이 사라진 뒤에도 같은 첨부로 다시 태운다.
func sentRequest(w workerFinish, rec *writeRecord) workerFinish {
	if rec == nil || rec.Cmd != finishCmd || len(rec.Req) == 0 {
		return w
	}
	var req finishReq
	if json.Unmarshal(rec.Req, &req) != nil {
		return w
	}
	w.Body = req.Body
	w.Followups = nil
	if len(req.Followups) > 0 {
		if b, err := json.Marshal(req.Followups); err == nil {
			w.Followups = b
		}
	}
	return w
}

// workerCloseDone 은 작업자 카드 하나를 닫은 뒤의 공통 꼬리다(훅 · worker-replay 가 같은 결과를 남긴다): 띄우기 기록에서 빼고, 미룬 후속을
// 수집 카드에 모은다. 미룬 후속이 있으면 그 결과 줄과 성공 여부를 낸다(없으면 빈 글 · 참).
func (a *App) workerCloseDone(call workerCall, ccSession, launchToolUse, item string, deferred []string, sink string) (string, bool) {
	a.forgetWorkerCard(ccSession, launchToolUse, item)
	if len(deferred) == 0 {
		return "", true
	}
	return a.sinkDeferred(call, item, deferred, sink)
}

// workerCall 은 같은 세션 인자를 붙여 CLI 동사 하나를 부르는 꼴이다.
type workerCall = func(func(*App, context.Context, []string, io.Writer) int, string, ...string) (int, string)

// workerRejectedDir 는 복구 파일 자리다(작업자 훅 폴더 아래, 0700).
const workerRejectedDir = "fd-worker-close.rejected"

// workerRecoveryMaxAge 는 복구 파일을 두는 기한이다 - 새로 남길 때 이보다 묵은 것을 걷는다(fd doctor 가 남은 수를 낸다).
const workerRecoveryMaxAge = 30 * 24 * time.Hour

// workerRecoveryBase 는 복구 파일의 밑이름이다: sha256(item) 앞 12 hex + UTC 시각 + 난수 8 hex(같은 초 · 같은 항목의 두 보고도 갈린다).
// 항목 id 원문(`a/b`)은 이름에 넣지 않는다. 순수 함수다(난수는 부르는 쪽이 준다).
func workerRecoveryBase(item string, now time.Time, nonce string) string {
	sum := sha256.Sum256([]byte(item))
	return hex.EncodeToString(sum[:])[:12] + "-" + now.UTC().Format("20060102T150405Z") + "-" + nonce
}

// workerRecoveryDirPath 는 복구 폴더 경로다(비면 자리가 없다).
func workerRecoveryDirPath(env func(string) (string, bool)) string {
	dir := workerHooksDir(env)
	if dir == "" {
		return ""
	}
	return filepath.Join(dir, workerRejectedDir)
}

// workerRecoverySuffixes 는 한 벌의 파일 꼬리다.
var workerRecoverySuffixes = []string{".report.txt", ".replay.json", ".bind.json"}

// saveWorkerRecovery 는 원보고 · 다시 태울 요청 · 묶음을 한 벌로 0600 으로 남긴다. 셋이 다 써졌을 때만 .replay.json 의 경로를 낸다 - 하나라도
// 못 쓰면 쓴 것을 지우고 오류다(반쪽 벌의 경로를 알리지 않는다).
func (a *App) saveWorkerRecovery(report string, w workerFinish, b workerBind) (string, error) {
	dir := workerRecoveryDirPath(a.env)
	if dir == "" {
		return "", fmt.Errorf("작업자 훅 폴더가 없다(HOME · CLAUDE_CONFIG_DIR)")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	sweepWorkerRecovery(dir, a.now())
	nonce := make([]byte, 4)
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	base := filepath.Join(dir, workerRecoveryBase(b.Item, a.now(), hex.EncodeToString(nonce)))
	b.SentSHA256 = requestDigest(w)
	wj, err := json.MarshalIndent(w, "", "  ")
	if err != nil {
		return "", err
	}
	bj, err := json.MarshalIndent(b, "", "  ")
	if err != nil {
		return "", err
	}
	contents := [][]byte{[]byte(report), append(wj, '\n'), append(bj, '\n')}
	for i, suf := range workerRecoverySuffixes {
		if err := writeFileExcl(base+suf, contents[i]); err != nil {
			for _, done := range workerRecoverySuffixes[:i] {
				_ = os.Remove(base + done)
			}
			return "", err
		}
	}
	return base + ".replay.json", nil
}

// sweepWorkerRecovery 는 기한(workerRecoveryMaxAge)이 지난 복구 파일을 걷는다. 이 폴더의 이 꼴 파일만 본다(링크 · 폴더는 안 건드린다).
func sweepWorkerRecovery(dir string, now time.Time) {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range ents {
		if !e.Type().IsRegular() || !slices.ContainsFunc(workerRecoverySuffixes, func(s string) bool { return strings.HasSuffix(e.Name(), s) }) {
			continue
		}
		if info, err := e.Info(); err == nil && now.Sub(info.ModTime()) > workerRecoveryMaxAge {
			_ = os.Remove(filepath.Join(dir, e.Name()))
		}
	}
}

// workerRecoveryCount 는 남은 복구 벌 수다(fd doctor). 폴더가 없으면 0 이다.
func workerRecoveryCount(env func(string) (string, bool)) int {
	dir := workerRecoveryDirPath(env)
	if dir == "" {
		return 0
	}
	ents, err := os.ReadDir(dir)
	if err != nil {
		return 0
	}
	n := 0
	for _, e := range ents {
		if e.Type().IsRegular() && strings.HasSuffix(e.Name(), ".replay.json") {
			n++
		}
	}
	return n
}

// writeFileExcl 은 새 파일을 0600 으로 쓴다(있으면 덮지 않고 오류 - 있는 이름 · 링크를 따라가지 않는다).
func writeFileExcl(name string, b []byte) error {
	f, err := os.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(b); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

const workerReplayHelp = "fd hook worker-replay <…/" + workerRejectedDir + "/<이름>.replay.json>  — 작업자 닫기 훅이 거절된 finish 를 다시 보낸다. " +
	"확정 거절이었으면 그 .replay.json 을 고친 뒤 부른다(고치지 않으면 보내지 않고 첫 결과를 보인다)"

// readRecoveryFile 은 복구 폴더 안의 0600 정규 파일 하나를 읽는다. 폴더 밖 · 링크 · 그룹/남 권한이 있는 파일은 거절한다.
func readRecoveryFile(dir, path string) ([]byte, error) {
	realDir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return nil, fmt.Errorf("복구 폴더를 못 읽었다: %w", err)
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	st, err := os.Lstat(abs)
	if err != nil {
		return nil, err
	}
	if !st.Mode().IsRegular() {
		return nil, fmt.Errorf("%s 는 정규 파일이 아니다(링크 · 폴더는 안 읽는다)", filepath.Base(abs))
	}
	if st.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("%s 의 권한이 %v 다 - 0600 이어야 한다(남이 고칠 수 있는 요청은 안 보낸다)", filepath.Base(abs), st.Mode().Perm())
	}
	realParent, err := filepath.EvalSymlinks(filepath.Dir(abs))
	if err != nil || realParent != realDir {
		return nil, fmt.Errorf("복구 폴더(%s) 밖의 파일은 다시 태우지 않는다", workerRejectedDir)
	}
	return os.ReadFile(abs)
}

// runWorkerReplay 는 `fd hook worker-replay <파일>` 이다. 사람이 부르는 명령이라 종료 코드가 결과다(훅의 「항상 0」이 아니다).
//
// 첫 쓰기 전에 다 잰다: 파일 자리 · 권한, 묶음과 지금 서버 · 자격 지문 · 프로젝트 · 세션이 같은가. 하나라도 다르면 pick · label · finish 를
// 하나도 보내지 않는다.
func (a *App) runWorkerReplay(ctx context.Context, args []string, out io.Writer) int {
	if len(args) != 1 || strings.TrimSpace(args[0]) == "" || args[0] == "-h" || args[0] == "--help" {
		fmt.Fprintln(out, workerReplayHelp)
		return 2
	}
	refuse := func(format string, v ...any) int {
		fmt.Fprintf(out, "다시 보내지 않았다: "+format+"\n", v...)
		return 2
	}
	path := args[0]
	if !strings.HasSuffix(path, ".replay.json") {
		return refuse("<이름>.replay.json 을 줘라")
	}
	dir := workerRecoveryDirPath(a.env)
	if dir == "" {
		return refuse("작업자 훅 폴더가 없다(HOME · CLAUDE_CONFIG_DIR)")
	}
	raw, err := readRecoveryFile(dir, path)
	if err != nil {
		return refuse("%v", err)
	}
	braw, err := readRecoveryFile(dir, strings.TrimSuffix(path, ".replay.json")+".bind.json")
	if err != nil {
		return refuse("묶음 파일: %v", err)
	}
	var w workerFinish
	if err := decodeStrict(string(raw), &w); err != nil {
		return refuse("요청을 해석하지 못했다: %v", err)
	}
	var b workerBind
	if err := decodeStrict(string(braw), &b); err != nil {
		return refuse("묶음을 해석하지 못했다: %v", err)
	}
	report := strings.TrimSuffix(path, ".replay.json") + ".report.txt"
	if b.Step == workerStepOwner || b.Step == workerStepBlocked {
		fmt.Fprintln(out, b.Result)
		fmt.Fprintf(out, "작업자의 %s 꼬리표 쓰기가 거절된 묶음이라 자동으로 다시 보내지 않는다 - 그 답은 물은 세션이 정할 일이다. 인계: 보고는 %s\n",
			b.Step, report)
		return 1
	}
	switch {
	case !ValidWorkerCardID(b.Item):
		return refuse("묶음의 item 이 카드 id 꼴이 아니다")
	case w.Outcome != "done" && w.Outcome != "dropped":
		return refuse("요청의 outcome 은 done|dropped 여야 한다")
	case strings.TrimSpace(b.Root) == "":
		return refuse("묶음에 저장소(root)가 없다")
	}
	if len(w.Followups) > 0 {
		if _, err := parseFollowups(string(w.Followups)); err != nil {
			return refuse("followups 를 못 읽었다: %v", err)
		}
	}
	// ★ 넘겨받은 물은 세션의 거절(handed_off)은 다시 보내지 않는다 - 소유자가 이 카드를 다른 대화로 넘겼다(보드 · 대기열). 받는 대화가
	//   조용해져 관문이 열려도 이 대화의 옛 보고로 닫지 않는다. 「아직 준비 안 됨」 재전송(아래) 앞에서 가른다.
	if b.Code == service.CodeHandedOff {
		fmt.Fprintln(out, b.Result)
		fmt.Fprintln(out, "소유자가 넘긴 카드다 - 자동으로 다시 보내지 않는다. 인계: 보고는 "+report)
		return 1
	}
	// ★ 물은 차례 관문의 거절(asker_only)인데 차례 번호가 없는 묶음은 다시 보내지 않는다 - 어느 차례의 보고인지 증명할 수 없어 차례 조건
	//   (expect_turn)을 못 싣고, 조건 없이 보내면 그 사이 끝났거나 새로 물은 차례를 옛 보고로 닫는다. 원보고를 물은 세션에 넘긴다.
	if b.Code == service.CodeAskerOnly && b.Turn <= 0 {
		fmt.Fprintln(out, b.Result)
		fmt.Fprintln(out, "물은 차례 관문에 막혔는데 어느 차례의 보고인지 모르는 묶음이라 자동으로 다시 보내지 않는다 - 인계: 보고는 "+report)
		return 1
	}
	// ★ 「아직 준비 안 됨」 거절(api.IsNotReadyCode - 물은 차례 관문의 asker_only 등)은 고치지 않아도 다시 보낸다: 서버는 그 거절을 멱등 표에
	//   안 남겨 같은 요청이 지금 관문을 다시 지난다. 그 밖의 확정 거절은 첫 거절이 되돌아올 뿐이라 막는다(코드 없는 옛 묶음도).
	if b.Definite && requestDigest(w) == b.SentSHA256 && !api.IsNotReadyCode(b.Code) {
		fmt.Fprintln(out, b.Result)
		fmt.Fprintln(out, "고치지 않은 요청이다 - 서버는 같은 요청에 첫 거절을 되돌려 줄 뿐이라 보내지 않았다. 위 거절대로 "+filepath.Base(path)+
			" 를 고친 뒤 다시 불러라(한 번만 막는 관문이면 본문에 그대로 두는 까닭 한 줄을 더한다)")
		return 1
	}
	a.bindProject(resolveProject(a.env, b.Root))
	if server, principal := OutboxBinding(a.cli.URL, a.cli.Token); server != b.Server || principal != b.Principal {
		return refuse("지금 서버 · 자격이 훅이 보낸 곳과 다르다(%s → %s) - 같은 서버 · 같은 토큰에서 불러라", clip(b.Server, 80), clip(server, 80))
	}
	if p := a.TargetProject(""); p != b.Project {
		return refuse("지금 프로젝트(%s)가 훅의 프로젝트(%s)와 다르다 - FD_PROJECT 를 비우고 불러라", clip(p, 64), clip(b.Project, 64))
	}
	a.hookCC = strings.TrimSpace(b.CCSession)
	var sess []string
	if a.hookCC != "" {
		sess = []string{"--cc-session", a.hookCC}
	}
	if b.FDSession != "" {
		// 뒤의 pick · finish 가 실을 세션과 같은 정하기(writeSession - 단서 대조)로 견준다
		got, err := a.writeSession(ctx, a.hookCC, "fd hook worker-replay", true, nil)
		if err != nil {
			return refuse("지금 fd 세션을 못 정해 훅의 세션과 견주지 못했다: %v", err)
		}
		if got.ID != b.FDSession {
			return refuse("지금 fd 세션이 훅의 세션과 다르다 - FD_SESSION 을 비우고 불러라")
		}
	}
	// ★ 물은 차례에 막혔던 묶음(Turn)은 그 차례일 때만 닫는다(expect_turn - finish 하나만 보낸다, runWorkerFinish 의 ★). 그 조건을 아는
	//   서버(관문 표지)에만 보낸다 - 옛 서버는 모르는 조건을 버리고 닫아, 그 사이 새로 물은 차례를 옛 보고로 닫는다. fd finish --expect-turn
	//   도 같은 확인을 하지만 여기서 먼저 재 인계 글(보고 자리)을 낸다.
	// ★ 세대(Mark)는 넘기기 표지가 있는 서버에서만 싣는다(expect_mark). 그 서버에서 세대 없는 asker_only 묶음(넘기기 앞 서버가 남긴 것)은
	//   인계한다 - 그 사이 넘겨졌는지 증명하지 못한다. 세대 없는 묶음을 표지 없는 서버에 보내면 차례 조건만 싣는다(그 서버에는 넘기기가 없다).
	// ★ 세대가 실린 묶음(넘기기 표지가 있는 서버가 남긴 것)을 표지 없는 서버(같은 주소가 넘기기 앞 판으로 내려갔다)에 보낼 때는 조건을
	//   낮추지 않는다 - 차례 조건만으로 보내면 그 사이 넘겨졌다 되돌아온 차례를 세대를 잰 판이라면 거절했을 옛 보고로 닫는다. 인계한다.
	expect := workerExpect{Turn: b.Turn}
	if b.Turn > 0 {
		h, err := a.requireAskerGate(ctx)
		if err != nil {
			return refuse("%v - 인계: 보고는 %s", err, report)
		}
		switch {
		case h.AskerHandoff && b.Mark <= 0:
			fmt.Fprintln(out, b.Result)
			fmt.Fprintln(out, "넘기기 앞에 남긴 묶음이라 받을 대화가 그 사이 바뀌었는지 증명하지 못한다 - 자동으로 다시 보내지 않는다. 인계: 보고는 "+report)
			return 1
		case !h.AskerHandoff && b.Mark > 0:
			fmt.Fprintln(out, b.Result)
			fmt.Fprintln(out, "세대 조건(expect_mark)을 실어야 하는 묶음인데 지금 서버가 넘기기를 모른다(넘기기 표지 없음 - 내려간 판) - 조건을 낮춰 "+
				"보내지 않는다. 인계: 보고는 "+report)
			return 1
		}
		expect.Mark = b.Mark
	}
	r := a.runWorkerFinish(ctx, b.Item, b.Project, w, sess, expect)
	fmt.Fprintln(out, r.Out)
	if !r.OK {
		switch _, code, _ := r.Rec.refusalCodes(); code {
		case service.CodeTurnChanged:
			fmt.Fprintln(out, "차례가 바뀌었다 - 인계: 보고는 "+report)
			return 1
		case service.CodeReceiverChanged, service.CodeHandedOff:
			fmt.Fprintln(out, "받을 대화가 바뀌었다(소유자 넘김 · 이동) - 인계: 보고는 "+report)
			return 1
		}
		fmt.Fprintln(out, "다시 보냈으나 닫지 못했다"+r.LabelNote)
		return 1
	}
	call := func(run func(*App, context.Context, []string, io.Writer) int, body string, args ...string) (int, string) {
		return a.fdCall(ctx, run, body, append(args, sess...)...) // 프로젝트는 위에서 묶은 저장소 · 맞댄 프로젝트다(note 는 --project 가 없다)
	}
	sinkLine, sinkOK := a.workerCloseDone(call, b.CCSession, b.LaunchToolUse, b.Item, b.Deferred, b.Sink)
	fmt.Fprintln(out, b.Item+": finish "+w.Outcome+" 완료"+r.LabelNote+" - 복구 파일은 지워도 된다(30일 뒤 걷힌다)")
	if sinkLine != "" {
		fmt.Fprintln(out, b.Item+": "+sinkLine)
	}
	if !sinkOK {
		return 1
	}
	return 0
}

// workerFinishFailMax 는 finish 실패 결과 줄(systemMessage)에 싣는 서버 문구의 상한(룬)이다 - 규약 거절은 곳마다 한 줄이라 길다.
const workerFinishFailMax = 1500

// workerFinishFailure 는 닫기 훅의 finish 실패 결과다: 결과 줄(서버 문구 · 복구 명령)과 로그 줄(코드 · 개수 · 밑이름만)을 따로 낸다. 복구
// 파일(원보고 report · 실제로 보낸 요청 · 묶음)을 이때 남긴다.
func (a *App) workerFinishFailure(report string, w workerFinish, b workerBind, r workerFinishResult) (shown, logged string) {
	head := clip(b.Item, 80) + ": finish " + w.Outcome + " 실패"
	if !r.Definite {
		head += "(결과 모름 - 서버가 이미 닫았을 수 있다, 보드에서 확인)"
	}
	status, code, sub := r.Rec.refusalCodes()
	logged = head + fmt.Sprintf(" status=%d", status)
	if code != "" {
		logged += " code=" + code
	}
	if len(sub) > 0 {
		logged += fmt.Sprintf(" problems=%d [%s]", len(sub), strings.Join(slices.Compact(slices.Sorted(slices.Values(sub))), ","))
	}
	b.Definite, b.Result = r.Definite, runeHead(r.Out, workerFinishFailMax)
	b.Step, b.Code, b.Turn, b.Mark = r.Step, r.Code, r.Turn, r.Mark
	tail := ""
	if path, err := a.saveWorkerRecovery(report, sentRequest(w, r.Rec), b); err != nil {
		tail = " | 복구 파일을 못 남겼다(" + runeHead(err.Error(), 160) + ") - 작업자 보고를 조정 세션이 직접 옮겨라"
		logged += " recovery=실패"
	} else {
		again := "고친 뒤 다시"
		if !r.Definite {
			again = "그대로 다시(서버가 이미 닫았으면 첫 응답이 돌아온다)"
		}
		tail = " | 원보고 · 요청을 남겼다(" + filepath.Base(strings.TrimSuffix(path, ".replay.json")) + "). " + again + ": fd hook worker-replay " + path
		logged += " recovery=" + filepath.Base(strings.TrimSuffix(path, ".replay.json"))
	}
	if r.Restored {
		logged += " running=되담"
	}
	return head + " " + runeHead(r.Out, workerFinishFailMax) + r.LabelNote + tail, logged
}

// workerStepRecovery 는 작업자의 사람 차례 돌림(owner) · 막힘(blocked) 꼬리표 쓰기가 물은 차례 관문에 거절됐을 때(확정 409 asker_only)
// 원보고와 묶음을 남기고 결과 줄 꼬리를 낸다. 이 묶음은 다시 태우기가 자동으로 보내지 않는다 - 그 답(사람에게 돌릴지 · 막혔다고 적을지)은
// 물은 세션이 정할 일이라 인계 글만 낸다. 그 밖의 실패(닫힌 · 없는 카드, 미도달 …)는 빈 글이다 - 관문과 무관한 실패에 인계 묶음을 남기면
// 복구 파일 셈만 늘고 다시 할 일이 없다(결과 줄은 부른 쪽이 낸다). w 는 남길 요청 칸이다(막힘이면 그 사유를 본문으로 - 사람이 옮겨 적을 재료).
func (a *App) workerStepRecovery(report string, w workerFinish, b workerBind, step string, rec *writeRecord) string {
	if _, code, _ := rec.refusalCodes(); !rec.definitelyRefused() || (code != service.CodeAskerOnly && code != service.CodeHandedOff) {
		return ""
	}
	b.Step, b.Definite = step, true
	_, b.Code, _ = rec.refusalCodes()
	cur := rec.refusalCurrent()
	b.Turn, b.Mark = cur.Turn, cur.Mark
	if rec != nil && rec.Err != nil {
		b.Result = runeHead(rec.Err.Error(), workerFinishFailMax)
	}
	path, err := a.saveWorkerRecovery(report, w, b)
	if err != nil {
		return " | 원보고를 못 남겼다(" + runeHead(err.Error(), 160) + ") - 작업자 보고를 조정 세션이 직접 옮겨라"
	}
	return " | 원보고를 남겼다(" + filepath.Base(strings.TrimSuffix(path, ".replay.json")) + ") - 자동으로 다시 보내지 않는다, 인계: " +
		strings.TrimSuffix(path, ".replay.json") + ".report.txt"
}

// requireAskerGate 는 물은 차례 조건(expect_turn)을 실어도 되는 서버인가를 지금 잰다(/healthz 의 asker_gate 표지 - 캐시 없음). 표지가 없는
// 서버(옛 판)는 모르는 칸을 버리고 조건 없이 닫으므로, 못 읽었거나 표지가 없으면 오류다 - 부르는 쪽은 보내지 않는다. fd finish
// --expect-turn · --expect-mark 와 다시 태우기가 이 하나를 지난다. 읽은 표지를 돌려준다 - 세대 조건(expect_mark)은 넘기기 표지
// (asker_handoff)까지 본다.
func (a *App) requireAskerGate(ctx context.Context) (healthzResponse, error) {
	h, err := a.cli.Healthz(ctx)
	switch {
	case err != nil:
		return h, fmt.Errorf("서버의 물은 차례 관문 표지를 못 읽었다(%s)", runeHead(err.Error(), 120))
	case !h.AskerGate:
		return h, errors.New("서버가 물은 차례 조건(expect_turn)을 모른다(관문 표지 없음)")
	}
	return h, nil
}

// followupsCarryCard 는 --followups 값에 카드 칸 있는 후속이 있나다(알림용). 못 읽으면 거짓이다.
func followupsCarryCard(raw string) bool {
	fs, err := parseFollowups(raw)
	return err == nil && finishReq{Followups: fs}.hasCardFields()
}
