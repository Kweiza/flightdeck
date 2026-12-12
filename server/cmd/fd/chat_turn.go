package main

import (
	"context"
	"fmt"
	"strings"

	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/service"
)

// UserPromptSubmit 의 채팅 답 몫 - 원문 접수(네트워크 전) → 능력 표지 → 프롬프트 앞부분(prompt 신호에) → notices 뒤 보강 · 판정 · 주입 줄
// (확인 줄 · 보드 답) → 분리 자식(정산). 이 훅이 원장에 쓰는 것은 prompt 신호 하나다 - 답 확정 · 후보 · 전달 보고는 모두 자식이다.
//
// ★ 접수는 사람 손 「예」 · 「모름」 세션 모두에서 한다(원문은 로컬에만). -p · SDK 작업자(사람 손 아니오) · claude 밖 하네스는 접수하지 않는다.
// ★ 사람 출처에만 거는 것: 판정 · 확인 줄의 「다음 프롬프트」 셈 · 프롬프트 앞부분(사람 손 「예」만). 모든 출처에 거는 것: 보드 답 주입 ·
//   내놓은 확인 줄 다시 싣기(기상 턴이 「한 번」을 먹지 않게).
// ★ 새 기능은 서버 능력 표지가 선 것만 켠다(chatCaps - 섞인 판). 403 으로 꺼진 대화(chat.off · deliveries.off)는 그 기능을 안 켠다.

// chatTurn 은 이번 프롬프트의 접수와 그 재료다. nil 이면 접수하지 않은 훅이다(메서드는 nil 에서 아무것도 안 한다).
type chatTurn struct {
	d      *privDir
	rec    turnIntake
	prompt string
	caps   chatCaps
	capsOK bool
}

// intakePrompt 는 이번 프롬프트를 접수한다(로컬 파일뿐 - 네트워크 전). 접수할 훅이 아니거나 디스크가 실패하면 nil(로그 한 줄).
func (a *App) intakePrompt(p HookPayload) *chatTurn {
	cc := a.ccSessionID(p.SessionID)
	server := a.cli.Endpoint.Server
	if !agentSupported || a.harness != model.HarnessClaude || !ccShape.MatchString(cc) || JudgeServerName(server) != nil {
		return nil
	}
	human := a.human().Verdict.Verdict
	if human == judge.HumanNo {
		return nil
	}
	origin := judge.PromptOrigin(p.Prompt, judge.OriginHint{Received: true, Human: human})
	d, err := turnDir(agentRoot(a.env, homeDir(a.env)), server, cc)
	if err != nil {
		a.log.Warn("원문 접수 폴더를 못 열었다", "reason", "intake_dir")
		return nil
	}
	rec := newIntake(p.Prompt, cc, server, a.now(), origin, human, p.TranscriptPath)
	if rec.Seq, err = writeIntake(d, rec); err != nil {
		d.close()
		a.log.Warn("원문을 접수하지 못했다", "reason", "intake_write")
		return nil
	}
	// 질문 표지는 다음 사람 출처 프롬프트가 내용과 무관하게 지운다(기상 턴 · 모르는 출처는 안 지운다 - stop_turn.go).
	if origin == judge.OriginHuman {
		_ = d.remove(askMarkFile)
	}
	return &chatTurn{d: d, rec: rec, prompt: p.Prompt}
}

func (c *chatTurn) close() {
	if c != nil {
		c.d.close()
	}
}

// loadCaps 는 서버 능력 표지다: 캐시(수명 capsTTL) 또는 /healthz(훅 예산 안). 못 읽으면 새 기능을 다 끈다.
func (c *chatTurn) loadCaps(ctx context.Context, a *App) {
	if c == nil {
		return
	}
	root, err := turnRoot(agentRoot(a.env, homeDir(a.env)), c.rec.Server)
	if err != nil {
		return
	}
	defer root.close()
	if c.caps, c.capsOK = readCaps(root, a.now()); c.capsOK {
		return
	}
	h, err := a.cli.Healthz(ctx)
	if err != nil {
		return
	}
	c.caps, c.capsOK = capsOf(h, a.now()), true
	_ = writeTurnJSON(root, "caps.json", c.caps)
}

// chatOn · deliveryOn 은 이 대화에서 채팅 답 정산 · 보드 답 전달을 켜는가다.
func (c *chatTurn) chatOn() bool {
	return c != nil && c.capsOK && c.caps.chat() && !turnOff(c.d, "chat")
}
func (c *chatTurn) deliveryOn() bool {
	return c != nil && c.capsOK && c.caps.delivery() && !turnOff(c.d, "deliveries")
}

// wantsAsks 는 notices 에 이 대화 몫 물음을 함께 물을 것인가다.
func (c *chatTurn) wantsAsks() bool { return c.chatOn() || c.deliveryOn() }

// promptHead 는 prompt 신호에 실을 프롬프트 앞부분이다: 사람 출처 · 사람 손 「예」 · 서버 표지 chat_answers 일 때만, 가린 뒤 60자.
func (c *chatTurn) promptHead() *beatReq {
	if c == nil || !c.capsOK || !c.caps.ChatAnswers || c.rec.Origin != judge.OriginHuman || c.rec.Human != judge.HumanYes {
		return nil
	}
	h := judge.QuoteSnippet(c.prompt, judge.Span{}, judge.QuoteRunes)
	if h == "" {
		return nil
	}
	return &beatReq{Head: h, Seq: turnSeqNum(c.rec.Seq)}
}

// chatPlan 은 notices 뒤의 몫이다: 주입 줄, 출력 시도로 적을 보드 답, 한 번 싣고 지울 정산 알림, 보강을 적었나.
type chatPlan struct {
	c        *chatTurn
	en       turnEnrich
	lines    []string
	emits    []service.AskDelivery
	notes    []string
	enriched bool
}

// plan 은 보강 · 판정 · 주입 줄을 짓는다. asks 가 없으면(캐시 응답 · 옛 서버 · 대화를 안 물음) 아무것도 안 한다.
func (c *chatTurn) plan(a *App, session string, asks *service.NoticeAsks) chatPlan {
	pl := chatPlan{c: c}
	if c == nil || asks == nil {
		return pl
	}
	en := turnEnrich{V: turnRecordV, Seq: c.rec.Seq, Session: session, SessionCC: c.rec.CC, Asks: asks, Chat: c.chatOn()}
	if en.Chat {
		confirm := readConfirm(c.d)
		pr, prSeq := presentedFor(c.d, c.rec.Seq)
		en.Presented, en.Pending = prSeq, confirm.Cands
		en.Match = judge.MatchChatAnswer(judge.ChatPrompt{Text: c.rec.Text, Truncated: c.rec.Truncated, Origin: c.rec.Origin,
			Human: c.rec.Human, CC: c.rec.CC, Seq: c.rec.Seq, Pending: confirm.Cands}, service.ChatAsksOf(asks), pr)
		pl.lines = append(pl.lines, c.confirmStep(a, en.Match, confirm)...)
	}
	if c.deliveryOn() {
		for _, d := range asks.Deliveries {
			if deliveryIDShape(d.ID) {
				pl.lines = append(pl.lines, deliveryLine(d, a.now()))
				pl.emits = append(pl.emits, d)
				en.Emits = append(en.Emits, d.ID)
			}
		}
	}
	notes, names := readSettleNotes(c.d)
	pl.lines, pl.notes = append(pl.lines, notes...), names
	if err := writeTurnJSON(c.d, c.rec.Seq+".asks.json", en); err != nil {
		a.log.Warn("접수를 보강하지 못했다", "reason", "enrich_write")
	} else {
		pl.enriched = true
	}
	pl.en = en
	return pl
}

// confirmStep 은 확인 줄의 몫이다: 사람 출처 프롬프트면 내놓았던 확인 줄을 거두고(그 프롬프트가 「다음 프롬프트」다), 이번 판정이 후보면
// 새 확인 줄을 같은 UPS 에 싣는다. 하네스 · 모르는 출처면 내놓은 확인 줄을 그대로 다시 싣는다.
func (c *chatTurn) confirmStep(a *App, m judge.ChatMatch, prev turnConfirm) []string {
	if c.rec.Origin != judge.OriginHuman {
		return prev.Lines
	}
	if m.Kind != judge.MatchCandidate || m.Token == "" {
		_ = c.d.remove("confirm.json")
		return nil
	}
	next := turnConfirm{V: turnRecordV, Seq: c.rec.Seq, Cands: []judge.PendingCandidate{{Token: m.Token, Targets: m.Targets}},
		Lines: []string{confirmLine(m)}}
	if err := writeTurnJSON(c.d, "confirm.json", next); err != nil {
		a.log.Warn("확인 줄을 적지 못했다", "reason", "confirm_write")
	}
	return next.Lines
}

// confirmLine 은 후보의 확인 줄이다(토큰 표지 #c… 를 싣는다 - 모델이 보인 응답에 그 표지가 있어야 「예」가 승격한다).
func confirmLine(m judge.ChatMatch) string {
	if len(m.Targets) == 1 {
		t := m.Targets[0]
		return fmt.Sprintf("[fd 확인 #%s] %s 를 '%s' 로 적을까요? 그대로면 「예」, 아니면 보기 이름", m.Token, clip(t.Item, 80), clip(t.Choice, 120))
	}
	pairs := make([]string, len(m.Targets))
	for i, t := range m.Targets {
		pairs[i] = clip(t.Item, 80) + "=" + clip(t.Choice, 60)
	}
	return fmt.Sprintf("[fd 확인 #%s] %d장을 이렇게 적을까요? %s - 그대로면 「예」, 아니면 카드별로", m.Token, len(m.Targets), strings.Join(pairs, ", "))
}

// readSettleNotes 는 정산이 남긴 알림 줄과 그 파일 이름이다(지우기는 출력할 때 - commitEmits).
func readSettleNotes(d *privDir) (lines, names []string) {
	all, err := d.names()
	if err != nil {
		return nil, nil
	}
	for _, n := range all {
		if !strings.HasPrefix(n, "n-") || !strings.HasSuffix(n, ".json") {
			continue
		}
		var ls []string
		if readTurnJSON(d, n, &ls) == nil {
			lines = append(lines, ls...)
		}
		names = append(names, n)
	}
	return lines, names
}

// commitEmits 는 주입을 낼 때만 부른다: 실은 보드 답을 출력 시도로 적고, 실은 정산 알림을 지운다.
func (pl chatPlan) commitEmits(a *App) {
	if pl.c == nil {
		return
	}
	if len(pl.emits) > 0 {
		if err := recordEmits(pl.c.d, pl.emits, pl.c.rec, pl.en); err != nil {
			a.log.Warn("보드 답 출력 시도를 적지 못했다", "reason", "emit_write")
		}
	}
	for _, n := range pl.notes {
		_ = pl.c.d.remove(n)
	}
}

// spawn 은 보강을 적었으면 정산 자식을 띄운다(이번 접수의 곧바른 정산 · 보드 답 보고 · 기기 훑기).
func (pl chatPlan) spawn(a *App, cwd string) {
	if pl.c == nil || !pl.enriched {
		return
	}
	a.spawnSettle(pl.c.rec.Server, pl.c.rec.CC, pl.c.rec.Seq, cwd)
}
