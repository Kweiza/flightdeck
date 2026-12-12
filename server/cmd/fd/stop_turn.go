package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"

	"github.com/kweiza/flightdeck/internal/board"
	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/service"
)

// Stop 의 채팅 답 몫 - 직전 응답(last_assistant_message)이 사람에게 내놓은 것을 적고(제시 기록), 묻기 꼴을 가른다(결정 꼴 → 카드, 예/아니오 ·
// 산문 → 질문 표지, 보통 사람 턴의 산문 → S4 막음 한 번). 원장 쓰기(남은 기록 정산 · 보드 답 수령 · 카드 열기 · 제시 기록의 카드 채우기)는
// 분리 자식(`fd hook settle --background --stop <번호>`)이 한다 - Stop 본체는 로컬 파일만 만진다.
//
// ★ 이 몫은 hookStop 의 재진입(stop_hook_active) · 대기(background_tasks · session_crons) 가드 **앞**에서 돈다: 대기 턴의 응답도 사람이 보는
//   글이고, 그 턴의 산문 질문은 막음 없이 표지로 남아야 한다(설계 「대기 턴」). 출력은 하지 않는다 - 그 갈래의 stdout 은 0바이트이고
//   /prescriptions 도 안 부른다. 막음(S4)은 보통 턴 갈래가 이 몫이 돌려준 까닭으로 낸다.
// ★ 대기 턴 질문 표지는 계측만이다(보드에 안 그린다 - 정밀도 · 재현 합격선 전). 표지는 대화마다 하나(ask.json)라 되풀이되면 덮어쓰고,
//   다음 사람 출처 프롬프트가 지운다(chat_turn.go intakePrompt). 하네스 출처 프롬프트(기상 턴)는 안 지운다.
// ★ S4 는 사람 출처 · 사람 손 「예」 접수 하나당 많아야 한 번이다(<접수 번호>.s4 를 O_EXCL 로 쥔 판만 막는다).

const (
	askMarkFile    = "ask.json" // 이 대화의 질문 표지(계측 - 덮어씀)
	stopJobTextMax = 256 << 10  // 자식에게 넘기는 응답 글의 상한(카드 id 를 찾는 재료)
	chatAskIDHex   = 12         // 결정 꼴 카드 id 의 해시 몫 길이
)

// stopDecision 은 Stop 이 응답에서 읽은 결정 하나와 그 카드 id 다(id 는 대화 · 질문 첫 줄에서 짓는다 - 같은 질문의 되풀이는 같은 카드).
type stopDecision struct {
	ID    string              `json:"id"`
	Input board.DecisionInput `json:"input"`
}

// stopJob 은 Stop 이 자식에게 넘기는 일이다(<상태>/turns/<서버>/<cc>/s-<번호>.json). Seq 는 제시 기록 번호, Project 는 카드를 열 프로젝트,
// Text 는 응답 글(응답 속 카드 id 찾기), Decisions 는 열 카드다. 자식이 끝나면 지운다.
type stopJob struct {
	V         int            `json:"v"`
	Seq       string         `json:"seq"`
	Project   string         `json:"project"`
	Text      string         `json:"text,omitempty"`
	Decisions []stopDecision `json:"decisions,omitempty"`
}

// askMark 는 질문 표지다(계측 - 보드에 안 그린다). Turn 은 어느 갈래의 Stop 이 남겼나(normal · wait · reentry), Head 는 가린 뒤 60자.
type askMark struct {
	V     int                `json:"v"`
	Seq   string             `json:"seq"`
	Shape judge.AskShapeKind `json:"shape"`
	Turn  string             `json:"turn"`
	Head  string             `json:"head"`
	At    time.Time          `json:"at"`
}

// Stop 갈래 이름(표지 · 로그).
const (
	stopTurnNormal  = "normal"
	stopTurnWait    = "wait"
	stopTurnReentry = "reentry"
)

// stopKind 는 Stop 페이로드의 갈래다.
func stopKind(p HookPayload) string {
	switch {
	case p.StopHookActive:
		return stopTurnReentry
	case len(p.BackgroundTasks)+len(p.SessionCrons) > 0:
		return stopTurnWait
	}
	return stopTurnNormal
}

// chatAskID 는 결정 꼴 카드의 id 다: chat-ask-<hash(cc, 정규화한 질문 첫 줄) 앞 12자>. 같은 대화의 같은 질문 첫 줄은 같은 id(카드 하나 -
// 서버가 같은 id 를 409 duplicate 로 거절한다), 보기 집합만 같은 다른 질문은 다른 id 다. 순수 함수다.
func chatAskID(cc, question string) string {
	first, _, _ := strings.Cut(strings.TrimSpace(question), "\n")
	key := strings.ToLower(strings.Join(strings.Fields(norm.NFC.String(first)), " "))
	sum := sha256.Sum256([]byte(cc + "\x00" + key))
	return "chat-ask-" + hex.EncodeToString(sum[:])[:chatAskIDHex]
}

// presentedOf 는 응답 글의 제시 기록 몫 가운데 로컬에서 정해지는 것이다: 응답에 글자 그대로 나온 확인 줄 토큰(내놓은 확인 줄의 것만), 결정
// 밖의 묻기 꼴(결정으로 읽혔는데 못 쓴 덩이가 있으면 산문 - 사람이 본 다른 질문이다), 결정 밖 번호 목록. 카드는 자식이 채운다. 순수 함수다.
func presentedOf(text string, ask board.ChatAsk, pending []judge.PendingCandidate) judge.Presented {
	pr := judge.Presented{Known: true, OtherAsk: ask.Other, OtherList: ask.OtherList}
	if pr.OtherAsk == judge.ShapeNone && len(ask.Problems) > 0 {
		pr.OtherAsk = judge.ShapeProse
	}
	for _, c := range pending {
		if c.Token != "" && markerIn(text, "#"+c.Token) {
			pr.Tokens = append(pr.Tokens, c.Token)
		}
	}
	return pr
}

// askHead 는 질문 표지에 실을 한 줄이다: 응답의 마지막 빈 아닌 줄을 가린 뒤 60자.
func askHead(text string) string {
	lines := strings.Split(strings.TrimSpace(text), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if l := strings.TrimSpace(lines[i]); l != "" {
			return judge.QuoteSnippet(l, judge.Span{}, judge.QuoteRunes)
		}
	}
	return ""
}

// lastIntake 는 이 대화의 마지막 접수 기록이다(없으면 거짓).
func lastIntake(d *privDir) (turnIntake, bool) {
	seqs, err := turnSeqs(d)
	if err != nil || len(seqs) == 0 {
		return turnIntake{}, false
	}
	var rec turnIntake
	seq := seqs[len(seqs)-1]
	if readTurnJSON(d, seq+".in.json", &rec) != nil || rec.Seq != seq {
		return turnIntake{}, false
	}
	return rec, true
}

// stopWork 는 대화 폴더에 자식이 할 일(보강 있는 미정산 기록 · 보고할 보드 답 출력 시도)이 있나다.
func stopWork(d *privDir) bool {
	names, err := d.names()
	if err != nil {
		return false
	}
	have := map[string]bool{}
	for _, n := range names {
		have[n] = true
	}
	for _, n := range names {
		if id, ok := strings.CutSuffix(n, ".emit"); ok && deliveryIDShape(id) {
			return true
		}
		if seq, ok := strings.CutSuffix(n, ".asks.json"); ok && turnSeqShape(seq) && have[seq+".in.json"] && !have[seq+".settled.json"] {
			return true
		}
	}
	return false
}

// mentionsAskCard 는 응답 글이 이 대화 몫 물음 카드 id 를 글자 그대로 담았나다: 마지막 보강 스냅숏의 열린 물음 · 대기열 카드, 또는 결정 꼴
// 카드 id 머리(chat-ask-). 스냅숏은 낡았을 수 있다 - 놓치면 제시 기록에 그 카드가 빠질 뿐이다(일반 지시어 확정 0 - 안전 쪽).
func mentionsAskCard(d *privDir, text string) bool {
	if text == "" {
		return false
	}
	if strings.Contains(text, "chat-ask-") {
		return true
	}
	seqs, err := turnSeqs(d)
	if err != nil {
		return false
	}
	for i := len(seqs) - 1; i >= 0; i-- {
		var en turnEnrich
		if readTurnJSON(d, seqs[i]+".asks.json", &en) != nil {
			continue
		}
		if en.Asks == nil {
			return false
		}
		for _, list := range [][]service.AskCard{en.Asks.Open, en.Asks.QueueTakeable} {
			for _, c := range list {
				if idIn(text, c.Item) {
					return true
				}
			}
		}
		return false
	}
	return false
}

// stopTurn 은 Stop 의 채팅 답 몫이다(로컬 파일 · 분리 자식뿐 - 출력 · 네트워크 없음). 보통 갈래에서 S4 로 막아야 하면 그 까닭을 돌려준다
// (빈 글이면 막지 않는다).
func (a *App) stopTurn(p HookPayload) string {
	cc := a.ccSessionID(p.SessionID)
	server := a.cli.Endpoint.Server
	if !agentSupported || a.harness != model.HarnessClaude || !ccShape.MatchString(cc) || JudgeServerName(server) != nil {
		return ""
	}
	if a.human().Verdict.Verdict == judge.HumanNo {
		return ""
	}
	state := agentRoot(a.env, homeDir(a.env))
	d, err := turnDir(state, server, cc)
	if err != nil {
		a.log.Warn("stop: 접수 폴더를 못 열었다", "reason", "turn_dir")
		return ""
	}
	defer d.close()
	now, kind := a.now(), stopKind(p)
	caps, capsOK := chatCaps{}, false
	if root, err := turnRoot(state, server); err == nil {
		caps, capsOK = readCaps(root, now)
		root.close()
	}
	job := stopJob{V: turnRecordV, Project: a.proj.ID}
	block := ""
	if text := strings.TrimSpace(p.LastAssistantMessage); text != "" {
		seq, err := newTurnSeq(now)
		if err != nil {
			return ""
		}
		job.Seq = seq
		ask := board.ChatAskOf(text)
		// 제시 기록은 지금 쓴다(카드는 자식이 채운다) - 자식보다 다음 프롬프트가 먼저 와도 그 판정은 「카드 0 · 다른 질문」을 본다(안전 쪽).
		if err := writePresented(d, seq, presentedOf(text, ask, readConfirm(d).Cands)); err != nil {
			a.log.Warn("stop: 제시 기록을 못 적었다", "reason", "presented_write")
		}
		job.Text = clipBytes(text, stopJobTextMax)
		switch shape := ask.Shape(); shape {
		case judge.ShapeChoose:
			for _, dec := range ask.Decisions {
				job.Decisions = append(job.Decisions, stopDecision{ID: chatAskID(cc, dec.Head), Input: dec.Input})
			}
		case judge.ShapeYesNo, judge.ShapeProse:
			if shape == judge.ShapeProse && kind == stopTurnNormal && capsOK && caps.chat() {
				block = a.s4Block(d, ask)
			}
			if block == "" {
				a.markAsk(d, askMark{V: turnRecordV, Seq: seq, Shape: shape, Turn: kind, Head: askHead(text), At: now.UTC()})
			}
		}
	}
	// 자식은 할 일이 있을 때만 띄운다(Stop 마다 프로세스를 늘리지 않는다): 남은 기록 · 출력 시도, 열 카드, 제시 기록에 채울 카드(응답이 이
	// 대화 몫 물음 카드를 가리킴).
	if !stopWork(d) && len(job.Decisions) == 0 && !mentionsAskCard(d, job.Text) {
		return block
	}
	if job.Seq == "" {
		seq, err := newTurnSeq(now)
		if err != nil {
			return block
		}
		job.Seq = seq
	}
	if err := writeTurnJSON(d, "s-"+job.Seq+".json", job); err != nil {
		a.log.Warn("stop: 자식에게 넘길 일을 못 적었다", "reason", "job_write")
		return block
	}
	a.spawnStopSettle(server, cc, job.Seq, p.CWD)
	return block
}

// s4Block 은 보통 사람 턴의 산문 질문을 한 번 막는 까닭이다. 마지막 접수가 사람 출처 · 사람 손 「예」이고 그 접수에서 아직 안 막았을 때만
// (<접수 번호>.s4 를 O_EXCL 로 쥔 판만) - 사람 턴당 많아야 한 번이다. 아니면 빈 글(그 질문은 표지로 남는다).
func (a *App) s4Block(d *privDir, ask board.ChatAsk) string {
	rec, ok := lastIntake(d)
	if !ok || rec.Origin != judge.OriginHuman || rec.Human != judge.HumanYes {
		return ""
	}
	if err := d.writeExclusive(rec.Seq+".s4", []byte("{}")); err != nil {
		return ""
	}
	a.log.Info("stop: 산문 고르는 질문을 한 번 막았다", "event", "chat.ask.block", "problems", len(ask.Problems))
	why := ""
	if len(ask.Problems) > 0 {
		why = " (" + clip(ask.Problems[0].Why, 120) + ")"
	}
	return "[fd 질문 꼴] 사람에게 고르는 질문을 했는데 보기를 읽을 수 없다" + why + ". 보드 카드로 열리도록 결정 꼴로 다시 써라: " +
		"고르는 물음 한 줄 뒤에 「1. 보기 이름 (추천): 설명」 · 「2. 보기 이름: 설명」처럼 번호 보기를 둘 이상, 추천 보기 이름 끝에 (추천) 하나. " +
		"예/아니오 질문이거나 고를 것이 없으면 그대로 끝내도 된다(다시 막지 않는다)."
}

// markAsk 는 질문 표지를 덮어쓴다(대화당 하나 - 계측).
func (a *App) markAsk(d *privDir, m askMark) {
	if err := writeTurnJSON(d, askMarkFile, m); err != nil {
		a.log.Warn("stop: 질문 표지를 못 적었다", "reason", "mark_write")
		return
	}
	a.log.Info("stop: 질문 표지", "event", "chat.ask.mark", "shape", string(m.Shape), "turn", m.Turn)
}

// clipBytes 는 s 를 n 바이트 안의 룬 경계에서 자른다.
func clipBytes(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// spawnStopSettle 은 Stop 의 정산 자식을 띄운다(기다리지 않는다).
func (a *App) spawnStopSettle(server, cc, seq, dir string) {
	a.spawnSettleArgs([]string{"--server", server, "--cc", cc, "--stop", seq}, dir)
}

// settleStop 은 Stop 자식의 몫이다(runSettle --stop): 이 대화의 남은 기록(보강 있음 · 미정산)을 접수 순서대로 정산하고(같은 카드 · 차례는
// 마지막만 - settleRecord), 보드 답 출력 시도 · 수령을 보고하고, 결정 꼴 카드를 열고, 제시 기록에 카드를 채운다. 일 파일은 끝에 지운다.
func (s *settler) settleStop(ctx context.Context, d *privDir, cc, seq string) {
	if seqs, err := turnSeqs(d); err == nil {
		for _, rs := range seqs {
			if ctx.Err() != nil {
				return
			}
			if _, err := d.stat(rs + ".settled.json"); err == nil {
				continue
			}
			s.settleRecord(ctx, d, rs)
		}
	}
	if s.caps.delivery() && !turnOff(d, "deliveries") {
		s.reportDeliveries(ctx, d)
	}
	var job stopJob
	if err := readTurnJSON(d, "s-"+seq+".json", &job); err != nil || job.Seq != seq {
		return
	}
	defer func() { _ = d.remove("s-" + seq + ".json") }()
	if job.Text == "" || !s.caps.chat() || turnOff(d, "chat") {
		return
	}
	session, ok := s.openSession(ctx, cc)
	if !ok {
		return
	}
	opened := s.openCards(ctx, session, job)
	s.fillPresented(ctx, d, cc, seq, job.Text, opened)
}

// openSession 은 자식이 쓸 세션 행 id 다(그 대화 cc 의 행 - 카드 열기 · 물음 조회).
func (s *settler) openSession(ctx context.Context, cc string) (string, bool) {
	res, stale, err := s.a.OpenSession(ctx, cc, "")
	if err != nil || stale || res.Session.ID == "" {
		s.a.log.Warn("settle: 세션 좌표를 못 얻었다", "reason", "session")
		return "", false
	}
	s.a.cli.Session = res.Session.ID
	return res.Session.ID, true
}

// openCards 는 결정 꼴 카드를 연다(POST /items/card, 꼬리표 src:chat-ask - 사람 차례는 서버가 들인다). 같은 id 가 이미 있으면(409 duplicate)
// 그 카드다(같은 질문의 되풀이). 연(또는 이미 있던) 카드 id 를 돌려준다.
func (s *settler) openCards(ctx context.Context, session string, job stopJob) []string {
	var out []string
	for _, dec := range job.Decisions {
		if ctx.Err() != nil || judge.ItemIDError(dec.ID) != nil {
			continue
		}
		in := dec.Input
		_, err := s.a.cli.Write(ctx, "add", "/api/v1/items", addReq{Project: job.Project, SessionID: session, ID: dec.ID,
			Title: clip(firstLine(in.Question, ""), 120), Labels: []string{board.SrcChatAsk}, Decision: &in})
		var ae *APIError
		switch {
		case err == nil:
			s.a.log.Info("settle: 결정 꼴 카드를 열었다", "event", "chat.ask.card", "shape", "chat")
		case errors.As(err, &ae) && ae.Status == http.StatusConflict && ae.Code == "duplicate":
		default:
			s.a.log.Warn("settle: 결정 꼴 카드를 못 열었다", "reason", diagCode(apiCode(err)))
			continue
		}
		out = append(out, dec.ID)
	}
	return out
}

// apiCode 는 오류의 서버 코드다(없으면 빈 글).
func apiCode(err error) string {
	var ae *APIError
	if errors.As(err, &ae) {
		return ae.Code
	}
	return ""
}

// fillPresented 는 제시 기록 p-<seq> 에 카드를 채운다: 이 Stop 이 연 카드와 응답 글에 글자 그대로 나온 카드 id 가운데, 이 대화 몫 물음
// (notices asks - 열린 물음 · 대기열 인수 후보)에 있는 것을 그 차례 · 세대 · 보기 지문과 함께. 물음을 못 읽으면 그대로 둔다(카드 0 - 안전 쪽).
func (s *settler) fillPresented(ctx context.Context, d *privDir, cc, seq, text string, opened []string) {
	notes, err := s.a.recentNotes(ctx, cc)
	if err != nil || notes.Asks == nil || notes.Asks.ForCC != service.AsksForCCOK {
		return
	}
	var cards []judge.PresentedCard
	seen := map[string]bool{}
	for _, list := range [][]service.AskCard{notes.Asks.Open, notes.Asks.QueueTakeable} {
		for _, c := range list {
			key := c.Project + "\x00" + c.Item
			if seen[key] || !(slices.Contains(opened, c.Item) || idIn(text, c.Item)) {
				continue
			}
			seen[key] = true
			cards = append(cards, judge.PresentedCard{Project: c.Project, Item: c.Item, AskedTurn: c.AskedTurn, AskedMark: c.AskedMark, OptsHash: c.OptsHash})
		}
	}
	if len(cards) == 0 {
		return
	}
	_ = withDirLock(d, turnLockWait, func() error {
		var p turnPresented
		if err := readTurnJSON(d, "p-"+seq+".json", &p); err != nil || p.Seq != seq {
			return err
		}
		p.Cards = cards
		return writePresented(d, seq, p.Presented)
	})
}

// idIn 은 글 text 에 항목 id 가 글자 경계까지 나오나다(앞뒤가 id 글자가 아님 - 「.」은 문장 끝일 수 있어 경계로 본다).
func idIn(text, id string) bool {
	if id == "" {
		return false
	}
	isID := func(b byte) bool {
		return b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= '0' && b <= '9' || b == '-' || b == '_' || b == '/'
	}
	for from := 0; ; {
		i := strings.Index(text[from:], id)
		if i < 0 {
			return false
		}
		i += from
		end := i + len(id)
		if (i == 0 || !isID(text[i-1])) && (end >= len(text) || !isID(text[end])) {
			return true
		}
		from = i + 1
	}
}
