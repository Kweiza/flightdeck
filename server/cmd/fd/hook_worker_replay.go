package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/service"
)

// 작업자 닫기의 finish 한 번과 그 복구다(hook_worker.go 의 FD_FINISH 갈래 · `fd hook worker-replay`).
//
// ★ 서버는 규약에 어긋난 finish 를 통째로 거절한다(판단 · 후속 · 닫힘 0). 그때 작업자의 보고가 결과 줄 한 토막으로만 남으면 일을 잃는다.
// 그래서 훅은 원보고(.report.txt)와 **실제로 보낸 요청**(.replay.json - 미룬 후속을 붙인 본문 · 나눈 뒤 후속 · 폐기 사유)을 따로 0600 으로
// 남기고, `fd hook worker-replay <파일>` 이 그 요청을 같은 함수(runWorkerFinish)로 그대로 다시 태운다. 사람이 셸 명령을 손으로 짜면
// (`--body @경로` 는 파일을 안 읽는다 · 사유 빠짐 · 후속을 다시 나눔) 같은 잘못이 되풀이된다 - 요청을 그대로 다시 태우는 것이 같은 결과를
// 보장하는 유일한 길이다.

// workerFinish 는 작업자 닫기의 finish 요청 하나다(= .replay.json). 훅이 보내는 값 그대로다.
type workerFinish struct {
	// Root 는 훅이 묶은 주 저장소다(다시 태울 때 같은 저장소 · 서버로 묶는다).
	Root      string `json:"root"`
	Project   string `json:"project"`
	CCSession string `json:"cc_session"`
	Item      string `json:"item"`
	Outcome   string `json:"outcome"`
	// CloseReason 은 dropped 의 사유다(훅은 「작업자 보고」).
	CloseReason string `json:"close_reason,omitempty"`
	// Body 는 실제로 보낸 판단 본문이다(미룬 후속 덩이를 붙인 뒤).
	Body string `json:"body"`
	// Followups 는 실제로 보낸 --followups 값이다(SplitWorkerFollowups 가 나눈 뒤 - 다시 나누지 않는다).
	Followups string `json:"followups,omitempty"`
	// CardRoute 는 후속에 카드 칸이 있어 전용 경로(…/finish/card)로 간 요청인가다(알림용 - 경로는 보낼 때 Client.Write 가 다시 고른다).
	CardRoute bool `json:"card_route,omitempty"`
}

// finishArgs 는 runFinish 의 인자다. 본문은 `--body -`(stdin)로 넘긴다 - 인자로 나르면 `@` · `-` 로 시작하는 본문이 다른 뜻이 된다.
func (w workerFinish) finishArgs() []string {
	args := []string{w.Item, "--body", "-", "--outcome", w.Outcome}
	if w.Project != "" {
		args = append(args, "--project", w.Project)
	}
	if w.CloseReason != "" {
		args = append(args, "--close-reason", w.CloseReason)
	}
	if w.Followups != "" {
		args = append(args, "--followups", w.Followups)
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
	// LabelNote 는 꼬리표 떼기 · 되달기의 덧말이다(없으면 빈 글).
	LabelNote string
}

// fdCallW 는 fdCall 에 그 호출의 마지막 쓰기 결과를 더한다(Client.lastWrite). 출력 글을 해석하지 않고 값으로 읽는다.
func (a *App) fdCallW(ctx context.Context, run func(*App, context.Context, []string, io.Writer) int, body string, args ...string) (int, string, *writeRecord) {
	a.cli.lastWrite = nil
	code, out := a.fdCall(ctx, run, body, args...)
	return code, out, a.cli.lastWrite
}

// runWorkerFinish 는 작업자 카드 하나를 닫는다: pick → status:running 떼기 → finish → (확정 거절이면) 실제로 뗀 running 만 되달기.
// 훅과 worker-replay 가 이 하나를 지난다. sess 는 `--cc-session` 인자다(비면 없음).
//
// ★ 되달기는 **실제로 뗀 경우**(label 응답의 removed 에 running 이 있었다)이고 **finish 가 확정 거절**일 때만이다. 결과 모름이면 서버가 이미
// 닫았을 수 있어(닫힌 항목의 꼬리표는 고치지 못하고, 닫지 않았다면 사람이 보드에서 본다) 건드리지 않고 그렇게 알린다. 되다는 쓰기도 같은
// 세션(--cc-session)이라 dispatched_by 가 같은 값으로 남는다.
func (a *App) runWorkerFinish(ctx context.Context, w workerFinish, sess []string) workerFinishResult {
	with := func(args ...string) []string { return append(args, sess...) }
	a.fdCall(ctx, (*App).runPick, "", with(w.Item)...) // 이미 쥐었으면 거절돼도 괜찮다, 닫힘 여부는 finish 결과가 정한다
	// 꼬리표는 finish 앞에서 뗀다: 서버는 끝난 항목의 꼬리표를 고치지 않는다(400)
	var r workerFinishResult
	removed := false
	code, o, rec := a.fdCallW(ctx, (*App).runLabel, "", with(w.Item, "--rm", judge.StatusRunning)...)
	if code != 0 {
		r.LabelNote = " (꼬리표 실패 " + runeHead(o, 120) + ")"
	} else {
		removed = labelRemoved(rec, judge.StatusRunning)
	}
	code, r.Out, r.Rec = a.fdCallW(ctx, (*App).runFinish, w.Body, with(w.finishArgs()...)...)
	if code == 0 {
		r.OK = true
		return r
	}
	// 아예 안 보냈으면(인자 거절 · 세션을 못 엶) 닫히지 않은 것이 확정이다
	r.Definite = r.Rec == nil || r.Rec.Cmd != "finish" || r.Rec.definitelyRefused()
	switch {
	case !removed:
	case !r.Definite:
		r.LabelNote += " (결과 모름 - status:running 을 뗀 채 두었다, 보드에서 닫혔는지 확인)"
	default:
		if c, ro := a.fdCall(ctx, (*App).runLabel, "", with(w.Item, "--add", judge.StatusRunning)...); c != 0 {
			r.LabelNote += " (status:running 되달기 실패 " + runeHead(ro, 120) + ")"
		} else {
			r.LabelNote += " (status:running 되담)"
		}
	}
	return r
}

// labelRemoved 는 그 label 쓰기가 꼬리표 l 을 실제로 뗐나다(응답의 removed).
func labelRemoved(rec *writeRecord, l string) bool {
	if rec == nil || rec.Cmd != CmdLabel || rec.Err != nil || !rec.Sent {
		return false
	}
	var res service.LabelResult
	if json.Unmarshal(rec.Body, &res) != nil {
		return false
	}
	return slices.Contains(res.Removed, l)
}

// workerRejectedDir 는 복구 파일 자리다(작업자 훅 폴더 아래, 0700).
const workerRejectedDir = "fd-worker-close.rejected"

// workerRecoveryBase 는 복구 파일의 밑이름이다: sha256(item) 앞 12 hex + UTC 시각. 항목 id 원문(`a/b`)은 이름에 넣지 않는다. 순수 함수다.
func workerRecoveryBase(item string, now time.Time) string {
	sum := sha256.Sum256([]byte(item))
	return hex.EncodeToString(sum[:])[:12] + "-" + now.UTC().Format("20060102T150405Z")
}

// saveWorkerRecovery 는 원보고와 다시 태울 요청을 따로 0600 으로 남긴다. .replay.json 의 경로를 낸다.
func (a *App) saveWorkerRecovery(report string, w workerFinish) (string, error) {
	dir := workerHooksDir(a.env)
	if dir == "" {
		return "", fmt.Errorf("작업자 훅 폴더가 없다(HOME · CLAUDE_CONFIG_DIR)")
	}
	dir = filepath.Join(dir, workerRejectedDir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	base := filepath.Join(dir, workerRecoveryBase(w.Item, a.now()))
	j, err := json.MarshalIndent(w, "", "  ")
	if err != nil {
		return "", err
	}
	if err := writeFileExcl(base+".report.txt", []byte(report)); err != nil {
		return "", err
	}
	if err := writeFileExcl(base+".replay.json", append(j, '\n')); err != nil {
		return "", err
	}
	return base + ".replay.json", nil
}

// writeFileExcl 은 새 파일을 0600 으로 쓴다(있으면 덮지 않고 오류 - 같은 초에 같은 항목이 두 번 거절되면 첫 기록을 지킨다).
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

const workerReplayHelp = "fd hook worker-replay <…/" + workerRejectedDir + "/<이름>.replay.json>  — 작업자 닫기 훅이 거절된 finish 를 그 요청 그대로 다시 보낸다(고치려면 그 파일을 고친다)"

// runWorkerReplay 는 `fd hook worker-replay <파일>` 이다. 사람이 부르는 명령이라 종료 코드가 결과다(훅의 「항상 0」이 아니다).
func (a *App) runWorkerReplay(ctx context.Context, args []string, out io.Writer) int {
	if len(args) != 1 || strings.TrimSpace(args[0]) == "" {
		fmt.Fprintln(out, workerReplayHelp)
		return 2
	}
	raw, err := os.ReadFile(args[0])
	if err != nil {
		fmt.Fprintf(out, "다시 태울 요청을 못 읽었다: %v\n", err)
		return 2
	}
	var w workerFinish
	if err := decodeStrict(string(raw), &w); err != nil {
		fmt.Fprintf(out, "다시 태울 요청을 해석하지 못했다(보내지 않았다): %v\n", err)
		return 2
	}
	switch {
	case !ValidWorkerCardID(w.Item):
		fmt.Fprintln(out, "요청의 item 이 카드 id 꼴이 아니다 - 보내지 않았다")
		return 2
	case w.Outcome != "done" && w.Outcome != "dropped":
		fmt.Fprintln(out, "요청의 outcome 은 done|dropped 여야 한다 - 보내지 않았다")
		return 2
	}
	if strings.TrimSpace(w.Root) != "" {
		a.bindProject(resolveProject(a.env, w.Root))
	}
	a.hookCC = strings.TrimSpace(w.CCSession)
	var sess []string
	if a.hookCC != "" {
		sess = []string{"--cc-session", a.hookCC}
	}
	r := a.runWorkerFinish(ctx, w, sess)
	fmt.Fprintln(out, r.Out)
	if !r.OK {
		fmt.Fprintln(out, "다시 보냈으나 닫지 못했다"+r.LabelNote)
		return 1
	}
	fmt.Fprintln(out, w.Item+": finish "+w.Outcome+" 완료"+r.LabelNote+" - 복구 파일은 지워도 된다")
	return 0
}

// workerFinishFailMax 는 finish 실패 결과 줄(systemMessage)에 싣는 서버 문구의 상한(룬)이다 - 규약 거절은 곳마다 한 줄이라 길다.
const workerFinishFailMax = 1500

// workerFinishFailure 는 닫기 훅의 finish 실패 결과다: 결과 줄(서버 문구 · 복구 명령)과 로그 줄(코드 · 개수 · 밑이름만)을 따로 낸다. 복구
// 파일(원보고 report · 다시 태울 요청 w)을 이때 남긴다.
func (a *App) workerFinishFailure(report string, w workerFinish, r workerFinishResult) (shown, logged string) {
	head := clip(w.Item, 80) + ": finish " + w.Outcome + " 실패"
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
	tail := ""
	if path, err := a.saveWorkerRecovery(report, w); err != nil {
		tail = " | 복구 파일을 못 남겼다(" + runeHead(err.Error(), 160) + ") - 작업자 보고를 조정 세션이 직접 옮겨라"
		logged += " recovery=실패"
	} else {
		tail = " | 원보고 · 요청을 남겼다(" + filepath.Base(strings.TrimSuffix(path, ".replay.json")) + "). 고친 뒤 다시: fd hook worker-replay " + path
		logged += " recovery=" + filepath.Base(strings.TrimSuffix(path, ".replay.json"))
	}
	if strings.Contains(r.LabelNote, "되담") {
		logged += " running=되담"
	}
	return head + " " + runeHead(r.Out, workerFinishFailMax) + r.LabelNote + tail, logged
}

// followupsCarryCard 는 --followups 값에 카드 칸 있는 후속이 있나다(알림용). 못 읽으면 거짓이다.
func followupsCarryCard(raw string) bool {
	if strings.TrimSpace(raw) == "" {
		return false
	}
	var fs []followupReq
	if json.Unmarshal([]byte(raw), &fs) != nil {
		return false
	}
	return finishReq{Followups: fs}.hasCardFields()
}
