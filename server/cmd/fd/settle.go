package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"time"

	"github.com/kweiza/flightdeck/internal/board"
	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/service"
)

// 채팅 답 정산 - 접수 · 보강 기록(turnrec.go) 하나를 원장 쓰기(/act 의 고르기 · 정정 · 후보)로 옮긴다. 부르는 자리는 넷이고 함수는 하나다
// (settleRecord): UserPromptSubmit 의 분리 자식(이번 접수를 곧바로 - 그 턴에 모델이 카드를 고치기 전에), 그 자식의 기기 훑기, Stop 의
// 분리 자식(이 대화의 남은 기록 - stop_turn.go),
// SessionStart 의 분리 자식 훑기(C10).
//
// ★ UPS 는 원장에 답 · 후보 · 전달을 쓰지 않는다. 쓰기는 모두 이 자식이다(`fd hook settle --background` - 새 세션이라 훅 부모가 SIGKILL 로
//   죽어도 정산을 끝낸다, 한 기한 settleChildDeadline).
// ★ 같은 기록은 몇 번 돌아도 한 번만 적힌다: 기록마다 O_EXCL 잠금, 끝나면 정산 결과 파일, 쓰기는 (대화, 접수 번호, 카드, 차례, 동작)의 같은
//   멱등 키. 결과 모름(미도달 · 5xx)은 결과 파일 없이 두고 다음 정산자가 같은 키로 다시 보낸다.
// ★ /act 의 기대값: 차례(view.turn) · 세대 · 보기 지문 · 후보 토큰은 **보강 스냅숏**(사람이 답한 물음)의 값, 개정 · 열 · 사람 상태는 **정산
//   직전에 다시 읽은** 값이다 - 모델이 그 턴에 본문을 고치거나 열을 옮겨도 사람이 본 물음은 그대로다. 보기가 바뀌었으면 보기 지문이 거른다.
// ★ 403 이면 그 대화의 채팅 답을 끈다(chat.off - 공용 토큰 배포는 늘 403 이다). 단 같은 키를 이미 한 번 보낸 기록(.try)의 403 은 「안
//   써짐」이 아니다(첫 시도가 커밋된 뒤 /clear 로 대화 증명이 바뀐 재시도일 수 있다) - 결과 모름(unknown)으로 닫는다.

const (
	settleChildDeadline = 20 * time.Second // 분리 자식 한 번의 기한(프로세스 시작부터)
	sweepAge            = 30 * time.Second // 훑기가 집는 미정산 기록의 나이(진행 중인 대화의 몫을 안 빼앗는다)
	sweepMax            = 8                // 훑기 한 번에 정산하는 기록 수
	sweepBudget         = 5 * time.Second  // 훑기 한 번의 상한
)

// 정산 결과(turnSettled.Result)다.
const (
	settledWritten    = "written"    // 모든 대상의 쓰기가 받아들여졌다(결과는 대상마다 Outcome)
	settledNone       = "none"       // 쓸 것이 없다(답이 아님 · 보류 · 보기 없는 후보)
	settledSuperseded = "superseded" // 같은 카드 · 같은 차례에 이 대화의 더 늦은 답이 있다(마지막만 적는다)
	settledStale      = "stale"      // 서버가 낡은 답으로 거절했다(409 - 차례 · 세대 · 보기 · 후보가 바뀜)
	settledRefused    = "refused"    // 서버가 요청을 거절했다(400 · 404)
	settledForbidden  = "forbidden"  // 서버가 이 대화의 채팅 답을 거절했다(403) - 그 대화의 채팅 답을 끈다
	settledUnknown    = "unknown"    // 써졌는지 모른다(한 번 보낸 같은 키 재시도의 403)
	settledOff        = "off"        // 채팅 답이 꺼져 있다(UPS 때 표지가 없었거나 그 대화가 403 으로 꺼짐)
	settledNoCap      = "nocap"      // 지금 서버가 결박 · 서버 몫 표지를 안 낸다(옛 서버로 내림)
)

// settledTarget 은 대상 하나의 쓰기 결과다(Outcome 은 /act 의 outcome, 거절이면 Code).
type settledTarget struct {
	Project string `json:"project"`
	Item    string `json:"item"`
	Action  string `json:"action"`
	Outcome string `json:"outcome,omitempty"`
	Code    string `json:"code,omitempty"`
}

// turnSettled 는 정산 결과 기록이다.
type turnSettled struct {
	V       int             `json:"v"`
	Seq     string          `json:"seq"`
	Result  string          `json:"result"`
	Targets []settledTarget `json:"targets,omitempty"`
	At      time.Time       `json:"at"`
}

// settler 는 정산 한 벌의 재료다: 서버(그 이름의 접수 폴더 묶음)와 지금 능력 표지.
type settler struct {
	a      *App
	state  string
	server string
	caps   chatCaps
	now    func() time.Time
}

// settleSpawn 은 UPS 가 정산 자식을 띄우는 자리다(운영은 spawnDetached - 시험 바이너리는 TestMain 이 막고 시험마다 바꾼다).
var settleSpawn = spawnDetached

// runSettle 은 숨은 하위 명령 `fd hook settle --background --server <이름> --cc <cc> --seq <seq>` 다: 이번 접수를 정산하고, 이 대화의 보드
// 답 출력 시도를 보고하고, 이 기기의 밀린 기록을 훑는다. `--seq` 대신 `--stop <번호>` 면 Stop 의 몫이다(settleStop - 이 대화만). 늘 0
// 으로 끝난다(훅의 자식 - 사유는 로그).
func (a *App) runSettle(ctx context.Context, args []string) int {
	fs := flag.NewFlagSet("settle", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	bg := fs.Bool("background", false, "")
	server := fs.String("server", "", "")
	cc := fs.String("cc", "", "")
	seq := fs.String("seq", "", "")
	stop := fs.String("stop", "", "")
	if err := fs.Parse(args); err != nil || !*bg || !ccShape.MatchString(*cc) || (*seq == "") == (*stop == "") ||
		!turnSeqShape(*seq+*stop) || JudgeServerName(*server) != nil {
		a.log.Warn("settle: 인자가 틀렸다", "reason", "bad_args")
		return 0
	}
	if a.cli.Endpoint.Server != *server {
		a.log.Warn("settle: 이 실행이 고른 서버가 접수한 서버가 아니다 - 정산하지 않는다", "reason", "server_mismatch")
		return 0
	}
	ctx, cancel := context.WithTimeout(ctx, settleChildDeadline)
	defer cancel()
	s := &settler{a: a, state: agentRoot(a.env, homeDir(a.env)), server: *server, now: a.now}
	if !s.loadCaps(ctx) {
		return 0
	}
	d, err := turnDir(s.state, s.server, *cc)
	if err != nil {
		a.log.Warn("settle: 접수 폴더를 못 열었다", "error", err.Error())
		return 0
	}
	defer d.close()
	if *stop != "" {
		s.settleStop(ctx, d, *cc, *stop) // Stop 의 몫은 이 대화만 - 기기 훑기는 UPS · SessionStart 의 몫이다
		return 0
	}
	s.settleRecord(ctx, d, *seq)
	if s.caps.delivery() {
		s.reportDeliveries(ctx, d)
	}
	s.sweep(ctx, *cc+"/"+*seq)
	return 0
}

// loadCaps 는 지금 서버의 능력 표지를 읽어(/healthz) 캐시에 적는다. 못 읽으면 거짓(이번 자식은 아무것도 안 쓴다).
func (s *settler) loadCaps(ctx context.Context) bool {
	h, err := s.a.cli.Healthz(ctx)
	if err != nil {
		s.a.log.Warn("settle: 능력 표지를 못 읽었다", "reason", healthzFailure(err))
		return false
	}
	s.caps = capsOf(h, s.now())
	if root, err := turnRoot(s.state, s.server); err == nil {
		_ = writeTurnJSON(root, "caps.json", s.caps)
		root.close()
	}
	return true
}

// settleRecord 는 대화 폴더 d 의 접수 seq 하나를 정산한다(잠금 · 결과 파일 · 같은 멱등 키 - 몇 번 불러도 한 번만 적힌다). 결과를 돌려준다
// (빈 글이면 이번에 정산하지 않았다 - 남이 쥠 · 이미 끝남 · 보강 없음 · 결과 모름).
//
// 보강이 없는 기록(접수 뒤 notices 를 못 읽음)은 여기서 건드리지 않는다 - 연결할 카드를 정하는 규칙(카드 id 지목 · 미연결)은 SessionStart
// 훑기의 몫이다.
func (s *settler) settleRecord(ctx context.Context, d *privDir, seq string) string {
	release, ok := lockTurn(d, seq, s.now())
	if !ok {
		return ""
	}
	defer release()
	if _, err := d.stat(seq + ".settled.json"); err == nil {
		return ""
	}
	var rec turnIntake
	var en turnEnrich
	if readTurnJSON(d, seq+".in.json", &rec) != nil || rec.Seq != seq || readTurnJSON(d, seq+".asks.json", &en) != nil || en.Seq != seq {
		return ""
	}
	out := s.decide(ctx, d, rec, en)
	if out.Result == "" {
		return ""
	}
	out.V, out.Seq, out.At = turnRecordV, seq, s.now().UTC()
	if err := writeTurnJSON(d, seq+".settled.json", out); err != nil {
		s.a.log.Warn("settle: 정산 결과를 못 적었다", "error", err.Error())
	}
	s.noteConflicts(d, seq, out)
	return out.Result
}

// chatAct 는 대상 하나에 보낼 사람 동작이다.
type chatAct struct {
	t         judge.ChatTarget
	action    string
	interp    string
	candidate string
}

// actsOf 는 판정 m 이 원장에 쓸 동작들이다(none · defer · 보기 없는 후보는 없음).
func actsOf(m judge.ChatMatch) []chatAct {
	var out []chatAct
	for _, t := range m.Targets {
		if t.Choice == "" {
			continue
		}
		switch m.Kind {
		case judge.MatchExact:
			a := chatAct{t: t, action: board.ActChoose, interp: m.Interp}
			if m.Interp == judge.InterpConfirmed {
				a.candidate = m.Token
			}
			out = append(out, a)
		case judge.MatchCorrect:
			out = append(out, chatAct{t: t, action: board.ActCorrect, interp: m.Interp})
		case judge.MatchCandidate:
			if m.Token != "" {
				out = append(out, chatAct{t: t, action: board.ActCandidate, candidate: m.Token})
			}
		}
	}
	return out
}

// decide 는 기록 하나의 정산이다(잠금 안).
func (s *settler) decide(ctx context.Context, d *privDir, rec turnIntake, en turnEnrich) turnSettled {
	acts := actsOf(en.Match)
	switch {
	case len(acts) == 0:
		return turnSettled{Result: settledNone}
	case !en.Chat || turnOff(d, "chat"):
		return turnSettled{Result: settledOff}
	case !s.caps.chat():
		return turnSettled{Result: settledNoCap}
	case supersededBy(d, rec.Seq, en.Match) != "":
		return turnSettled{Result: settledSuperseded}
	}
	_, statErr := d.stat(rec.Seq + ".try")
	tried := statErr == nil
	if !tried {
		if err := writeTurnJSON(d, rec.Seq+".try", map[string]any{"at": s.now().UTC()}); err != nil {
			return turnSettled{} // 보냈다는 표지를 못 남기면 보내지 않는다(403 을 가를 근거가 없다)
		}
	}
	out := turnSettled{Result: settledWritten}
	for _, act := range acts {
		r, status := s.postAct(ctx, rec, en, act)
		out.Targets = append(out.Targets, r)
		switch {
		case status == 0 || status >= 500:
			return turnSettled{} // 결과 모름 - 같은 키로 다음 정산자가 다시 보낸다
		case status == http.StatusForbidden:
			if tried {
				out.Result = settledUnknown
				continue
			}
			out.Result = settledForbidden
			_ = setTurnOff(d, "chat", "403 "+diagCode(r.Code), s.now())
		case status == http.StatusConflict && out.Result == settledWritten:
			out.Result = settledStale
		case status >= 400 && out.Result == settledWritten:
			out.Result = settledRefused
		}
	}
	return out
}

// supersededBy 는 이 대화에 접수 seq 보다 늦은, 같은 카드 · 같은 차례를 가리킨 답(확정 · 정정 · 후보) 기록이 있으면 그 번호다(마지막만 적는다 -
// 「A로 해」 뒤 「아니 B로 해」면 B 만). 같은 대화 안의 순서는 접수 번호로 확실하다.
func supersededBy(d *privDir, seq string, m judge.ChatMatch) string {
	seqs, err := turnSeqs(d)
	if err != nil {
		return ""
	}
	for _, later := range seqs {
		if later <= seq {
			continue
		}
		var en turnEnrich
		if readTurnJSON(d, later+".asks.json", &en) != nil || len(actsOf(en.Match)) == 0 {
			continue
		}
		for _, a := range m.Targets {
			for _, b := range en.Match.Targets {
				if a.Project == b.Project && a.Item == b.Item && a.AskedTurn == b.AskedTurn {
					return later
				}
			}
		}
	}
	return ""
}

// actReq 는 사람 동작 요청의 본문이다(api 의 actRequest 와 같은 칸 이름 - 채팅 답 몫만).
type actReq struct {
	Project            string  `json:"project"`
	Action             string  `json:"action"`
	ExpectedRev        *int64  `json:"expected_rev"`
	ExpectedColumn     *string `json:"expected_column"`
	ExpectedTurn       *int64  `json:"expected_turn"`
	ExpectedHumanState *string `json:"expected_human_state"`
	Choice             string  `json:"choice"`
	Via                string  `json:"via"`
	Interp             string  `json:"interp,omitempty"`
	Quote              string  `json:"quote,omitempty"`
	Session            string  `json:"session"`
	SessionCC          string  `json:"session_cc"`
	Seq                int64   `json:"seq"`
	ExpectMark         *int64  `json:"expect_mark"`
	OptsHash           string  `json:"opts_hash"`
	Candidate          string  `json:"candidate,omitempty"`
	TakeQueue          bool    `json:"take_queue,omitempty"`
}

// snapshotCard 는 보강 스냅숏에서 카드 (project, item) 이다(열린 물음 · 대기열 · 최근 고름 순).
func snapshotCard(a *service.NoticeAsks, project, item string) (service.AskCard, bool) {
	if a == nil {
		return service.AskCard{}, false
	}
	for _, list := range [][]service.AskCard{a.Open, a.QueueTakeable} {
		for _, c := range list {
			if c.Project == project && c.Item == item {
				return c, true
			}
		}
	}
	for _, c := range a.RecentChosen {
		if c.Project == project && c.Item == item {
			return c.AskCard, true
		}
	}
	return service.AskCard{}, false
}

// actKey 는 사람 동작 하나의 멱등 키다: (대화, 접수 번호, 카드, 차례, 동작) - 같은 기록을 누가 몇 번 정산해도 같은 키다.
func actKey(cc, seq string, act chatAct) string {
	h := sha256.New()
	for _, v := range []string{cc, seq, act.t.Project, act.t.Item, strconv.FormatInt(act.t.AskedTurn, 10), act.action} {
		h.Write([]byte(strconv.Itoa(len(v)) + ":" + v + "\x00"))
	}
	return "fd-chat-" + hex.EncodeToString(h.Sum(nil))[:32]
}

// postAct 는 대상 하나의 사람 동작을 보낸다. status 0 은 결과 모름(미도달 · 응답을 못 읽음)이다.
func (s *settler) postAct(ctx context.Context, rec turnIntake, en turnEnrich, act chatAct) (settledTarget, int) {
	r := settledTarget{Project: act.t.Project, Item: act.t.Item, Action: act.action}
	card, ok := snapshotCard(en.Asks, act.t.Project, act.t.Item)
	if !ok {
		r.Code = "not_in_snapshot"
		return r, http.StatusBadRequest
	}
	view, status := s.itemView(ctx, act.t.Project, act.t.Item)
	if view == nil {
		r.Code = "view_unread"
		return r, status
	}
	turn, mark := card.View.Turn, act.t.AskedMark
	body := actReq{Project: act.t.Project, Action: act.action, ExpectedRev: &view.Rev, ExpectedColumn: &view.Column,
		ExpectedTurn: &turn, ExpectedHumanState: &view.HumanState, Choice: act.t.Choice, Via: model.HumanActViaChat,
		Interp: act.interp, Quote: judge.QuoteSnippet(rec.Text, en.Match.Span, judge.QuoteRunes), Session: en.Session,
		SessionCC: en.SessionCC, Seq: turnSeqNum(rec.Seq), ExpectMark: &mark, OptsHash: act.t.OptsHash, Candidate: act.candidate,
		TakeQueue: act.t.Queue && act.action != board.ActCandidate}
	raw, _, err := s.a.cli.do(ctx, http.MethodPost, "/api/v1/items/"+urlPath(act.t.Item)+"/act", body, actKey(rec.CC, rec.Seq, act))
	if err == nil {
		var res service.HumanActResult
		if json.Unmarshal(raw, &res) != nil {
			return r, 0
		}
		r.Outcome = res.Outcome
		return r, http.StatusOK
	}
	var ae *APIError
	if !errors.As(err, &ae) {
		return r, 0
	}
	r.Code = diagCode(ae.Code)
	return r, ae.Status
}

// itemView 는 정산 직전에 다시 읽은 카드 표지다(GET /api/v1/items/{id} 의 view - 개정 · 열 · 사람 상태의 기대값). 못 읽으면 nil 과 그 상태
// (0 이면 결과 모름 - 다시 정산한다).
func (s *settler) itemView(ctx context.Context, project, item string) (*board.View, int) {
	raw, err := s.a.cli.ReadFresh(ctx, "/api/v1/items/"+urlPath(item)+"?project="+url.QueryEscape(project))
	if err != nil {
		var ae *APIError
		if errors.As(err, &ae) && ae.Status < 500 {
			return nil, ae.Status
		}
		return nil, 0
	}
	var res struct {
		View *board.View `json:"view"`
	}
	if json.Unmarshal(raw, &res) != nil || res.View == nil {
		return nil, 0
	}
	return res.View, http.StatusOK
}

// noteConflicts 는 엇갈림(보드 · 다른 대화가 먼저 고른 카드)을 다음 UPS 가 대화에 한 번 알릴 줄로 남긴다.
func (s *settler) noteConflicts(d *privDir, seq string, out turnSettled) {
	var lines []string
	for _, t := range out.Targets {
		if t.Outcome == service.OutcomeConflict {
			lines = append(lines, "[fd 답 엇갈림] "+clip(t.Item, 80)+" 는 이미 다른 답으로 확정됐다 - 채팅 답은 엇갈림으로만 남겼다. 바꾸려면 보드 「정정」")
		}
	}
	if len(lines) > 0 {
		_ = writeTurnJSON(d, "n-"+seq+".json", lines)
	}
}

// sweep 은 이 기기 · 이 서버의 모든 대화 폴더에서 밀린 기록(보강 있음 · 미정산 · 접수 뒤 sweepAge 넘음)을 정산한다 - 대화를 가리지 않는다
// (답하고 창을 닫은 대화도 다음 사람 활동이 잇는다). 한 번에 sweepMax 개 · sweepBudget 안. skip 은 이미 정산한 「cc/seq」 다.
func (s *settler) sweep(ctx context.Context, skip string) {
	ctx, cancel := context.WithTimeout(ctx, sweepBudget)
	defer cancel()
	root, err := turnRoot(s.state, s.server)
	if err != nil {
		return
	}
	defer root.close()
	names, err := root.names()
	if err != nil {
		return
	}
	done := 0
	now := s.now()
	for _, cc := range names {
		if !ccShape.MatchString(cc) || done >= sweepMax || ctx.Err() != nil {
			continue
		}
		d, err := checkDirAt(root, cc)
		if err != nil {
			continue
		}
		seqs, _ := turnSeqs(d)
		for _, seq := range seqs {
			if done >= sweepMax || ctx.Err() != nil || cc+"/"+seq == skip || now.Sub(time.Unix(0, turnSeqNum(seq))) < sweepAge {
				continue
			}
			if _, err := d.stat(seq + ".settled.json"); err == nil {
				continue
			}
			if _, err := d.stat(seq + ".asks.json"); err != nil {
				continue
			}
			if s.settleRecord(ctx, d, seq) != "" {
				done++
			}
		}
		d.close()
	}
}

// spawnSettle 은 이번 접수의 정산 자식을 띄운다(기다리지 않는다). 자식은 같은 저장소 자리(dir)에서 떠 같은 서버를 고른다.
func (a *App) spawnSettle(server, cc, seq, dir string) {
	a.spawnSettleArgs([]string{"--server", server, "--cc", cc, "--seq", seq}, dir)
}

// spawnSettleArgs 는 정산 자식 하나를 띄운다(UPS · Stop 이 같은 한 자리 - 인자는 고르는 몫만).
func (a *App) spawnSettleArgs(pick []string, dir string) {
	if dir == "" {
		dir, _ = os.Getwd()
	}
	args := append([]string{"hook", "settle", "--background"}, pick...)
	if a.harness != "" {
		args = append(args, "--harness", a.harness)
	}
	if err := settleSpawn(args, dir); err != nil {
		a.log.Warn("정산 자식을 못 띄웠다", "reason", "spawn_failed")
	}
}
