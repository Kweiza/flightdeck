package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"strconv"
	"strings"
	"time"

	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/service"
)

// UserPromptSubmit 의 채팅 답 몫 - 원문 접수(네트워크 전) → 능력 표지 → 프롬프트 앞부분(prompt 신호에) → notices 뒤 보강 · 판정 · 주입 줄
// (확인 줄 · 보드 답) → 분리 자식(정산 - 할 일이 있을 때만). 이 훅이 원장에 쓰는 것은 prompt 신호 하나다 - 답 확정 · 후보 · 전달 보고는
// 모두 자식이다. 로컬 정산(쓸 것 없음 none · 꺼짐 off)은 이 훅이 바로 적는다(자식을 안 띄운다).
//
// ★ 접수는 fd 프로젝트가 묶인 실행(turnScope)의 사람 손 「예」 · 「모름」 세션에서 한다(원문은 가려서 로컬에만). -p · SDK 작업자(사람 손
//   아니오) · claude 밖 하네스 · 프로젝트를 못 푼 실행은 접수하지 않는다.
// ★ 캐시된 능력 표지 · 꺼짐 표지가 채팅 답 꺼짐을 말하면 원문을 안 남긴다(접수는 번호 · 해시만 + settled off), 보드 답 전달까지 꺼졌으면
//   접수 자체를 안 한다. 캐시가 없어 /healthz 로 안 꺼짐은 그 뒤에 원문을 지우고 off 로 닫는다(stripIfOff).
// ★ 사람 출처에만 거는 것: 판정 · 확인 줄의 「다음 프롬프트」 셈(접수 때 거둔다 - 서버가 끊겨도) · 프롬프트 앞부분(사람 손 「예」만).
//   모든 출처에 거는 것: 보드 답 주입 · 내놓은 확인 줄 다시 싣기(기상 턴이 「한 번」을 먹지 않게).
// ★ 새 기능은 서버 능력 표지가 선 것만 켠다(chatCaps - 섞인 판). /act 의 403 으로 꺼진 대화(chat.off)는 turnOffTTL 동안 채팅 답을 안
//   켠다. 보드 답 전달은 대화마다 끄지 않는다(전달 보고의 403 은 그 기록만 지운다 - delivery.go reportDeliveries).

// chatTurn 은 이번 프롬프트의 접수와 그 재료다. nil 이면 접수하지 않은 훅이다(메서드는 nil 에서 아무것도 안 한다). confirm 은 접수 때
// 읽은 내놓은 확인 줄이다(사람 출처면 접수가 파일을 거두고, 판정은 이 값으로 「예」를 잰다).
type chatTurn struct {
	d       *privDir
	rec     turnIntake
	prompt  string
	caps    chatCaps
	capsOK  bool
	cached  bool // 능력 표지를 접수 전에 캐시에서 읽었다(꺼짐이면 접수가 이미 원문 없이 썼다)
	confirm turnConfirm
	now     time.Time // 접수 시각(꺼짐 표지의 수명을 잰다)
	indexed bool      // 접수가 이 기록을 정산 색인에 올렸다(로컬로 정산하면 뺀다)
}

// turnScope 는 채팅 답 로컬 기록(접수 · 제시 · 질문 표지)을 남길 훅인가와 그 대화 · 서버다: 유닉스 · claude 하네스 · 대화 id 꼴 · 이름
// 있는 서버 · **fd 프로젝트가 묶임**(프로젝트 좌표를 풀었고 저장소 묶기가 요청을 거절하지 않음 - 로컬 판정, 네트워크 전) · 사람 손
// 아니오가 아님. UPS(intakePrompt)와 Stop(stopTurn)이 이 한 판정을 쓴다.
func (a *App) turnScope(p HookPayload) (cc, server string, ok bool) {
	cc, server = a.ccSessionID(p.SessionID), a.cli.Endpoint.Server
	if !agentSupported || a.harness != model.HarnessClaude || !ccShape.MatchString(cc) || JudgeServerName(server) != nil {
		return "", "", false
	}
	if strings.TrimSpace(a.proj.ID) == "" || a.cli.Endpoint.Refuse != "" {
		return "", "", false
	}
	if a.human().Verdict.Verdict == judge.HumanNo {
		return "", "", false
	}
	return cc, server, true
}

// intakePrompt 는 이번 프롬프트를 접수한다(로컬 파일뿐 - 네트워크 전). 접수할 훅이 아니거나, 아는 표지로 두 기능이 다 꺼졌거나, 디스크가
// 실패하면 nil(로그 한 줄). 접수한 뒤 이 대화 폴더를 가지치기한다(pruneConv - 폴더 하나 · 지우기 상한).
func (a *App) intakePrompt(p HookPayload) *chatTurn {
	cc, server, ok := a.turnScope(p)
	if !ok {
		return nil
	}
	state, now := agentRoot(a.env, homeDir(a.env)), a.now()
	d, err := turnDir(state, server, cc)
	if err != nil {
		a.log.Warn("원문 접수 폴더를 못 열었다", "reason", "intake_dir")
		return nil
	}
	c := &chatTurn{d: d, prompt: p.Prompt, now: now}
	if root, err := turnRoot(state, server); err == nil {
		c.caps, c.capsOK = readCaps(root, now)
		c.cached = c.capsOK
		root.close()
	}
	chatKnownOff := (c.capsOK && !c.caps.chat()) || turnOff(d, "chat", now)
	if chatKnownOff && c.capsOK && !c.caps.delivery() {
		d.close()
		return nil
	}
	human := a.human().Verdict.Verdict
	origin := judge.PromptOrigin(p.Prompt, judge.OriginHint{Received: true, Human: human})
	c.rec = newIntake(p.Prompt, cc, server, now, origin, human, p.TranscriptPath)
	c.rec.Window, c.rec.Endpoint, c.rec.HumanVia = turnWindowOf(a), endpointPrint(a.cli.Endpoint), a.human().Verdict.Via
	if chatKnownOff {
		c.rec.Text, c.rec.Truncated, c.rec.NoText = "", false, true
	}
	// 사람 출처 원문은 정산 색인에 **먼저** 올리고 접수한다 - 이 훅이 보강 전에(접수 직후 포함) 죽어도(강제 종료 · 서버 끊김) 다른 대화의
	// 훑기 · 다음 SessionStart 가 이 기록을 찾는다(보강 없는 기록의 귀속, settle_bare.go). 색인을 못 쓰면 접수는 그대로 하고 줄은 없다(폴더
	// 다시 찾기 rescanFolders 가 잇는다). 로컬로 정산하면(none · off) 뺀다(settleHere).
	var reserve func(string) error
	if !chatKnownOff && origin == judge.OriginHuman {
		reserve = func(seq string) error {
			if err := openIndexAdd(state, server, cc, seq); err != nil {
				a.log.Warn("정산 색인에 못 올렸다", "reason", "index_write")
				return nil
			}
			c.indexed = true
			return nil
		}
	}
	if c.rec.Seq, err = writeIntakeAfter(d, c.rec, reserve); err != nil {
		d.close()
		a.log.Warn("원문을 접수하지 못했다", "reason", "intake_write")
		return nil
	}
	if chatKnownOff {
		settleLocal(d, c.rec.Seq, settledOff, now)
	}
	var confirmFile string
	c.confirm, confirmFile = readConfirm(d, c.rec.Window)
	// 질문 표지 · 확인 줄은 다음 사람 출처 프롬프트가 내용 · 서버 상태와 무관하게 거둔다(기상 턴 · 모르는 출처는 안 거둔다 - stop_turn.go).
	// 확인 줄은 그 줄을 받은 창의 프롬프트만 거둔다(같은 cc 를 재개한 다른 창의 사람은 그 줄을 못 봤다).
	if origin == judge.OriginHuman {
		_ = d.remove(askMarkFile)
		if confirmFile != "" {
			_ = d.remove(confirmFile)
		}
	}
	pruneConv(d, now)
	return c
}

// endpointPrint 는 이 실행이 요청을 보낼 서버 주소(허가 목적지 꼴 - origin + 경로)와 실을 토큰의 지문이다(토큰 원값은 남지 않는다 - 길이를
// 앞에 붙인 sha256 의 앞 16자). 접수 · 출력 시도 기록에 적고, 정산 · 보고는 같은 지문의 실행만 한다: FD_URL · FD_TOKEN 을 덮은 셸 · 작업자의
// 훑기가 남의 기록을 다른 서버 · 다른 주체로 보내 403(채팅 답 꺼짐) · 404(거절)로 닫지 않게. 토큰을 바꾸면(fd login) 그 전 기록은
// 지문이 달라 정산되지 않고 7일 뒤 「연결할 카드 미확인」으로 닫힌다(로컬). 순수 함수다.
func endpointPrint(e Endpoint) string {
	dest, ok := AttachDest(e.URL)
	if !ok {
		dest = strings.TrimSpace(e.URL)
	}
	h := sha256.New()
	for _, v := range []string{dest, e.Token} {
		h.Write([]byte(strconv.Itoa(len(v)) + ":" + v + "\x00"))
	}
	return hex.EncodeToString(h.Sum(nil))[:16]
}

func (c *chatTurn) close() {
	if c != nil {
		c.d.close()
	}
}

// loadCaps 는 서버 능력 표지다: 캐시(수명 capsTTL - 접수가 이미 읽었다) 또는 /healthz(하위 기한 capsProbe - prompt 신호의 몫을 남긴다).
// 못 읽으면 새 기능을 다 끈다.
func (c *chatTurn) loadCaps(ctx context.Context, a *App) {
	if c == nil || c.capsOK {
		return
	}
	root, err := turnRoot(agentRoot(a.env, homeDir(a.env)), c.rec.Server)
	if err != nil {
		return
	}
	defer root.close()
	pctx, cancel := context.WithTimeout(ctx, capsProbe)
	defer cancel()
	h, err := a.cli.Healthz(pctx)
	if err != nil {
		return
	}
	c.caps, c.capsOK = capsOf(h, a.now()), true
	_ = writeTurnJSON(root, "caps.json", c.caps)
}

// stripIfOff 는 /healthz 로 새로 읽은 표지가 채팅 답 꺼짐이면 이번 접수의 원문을 지우고 off 로 닫는다(정산할 일이 없는 기록에 원문 사본을
// 안 남긴다). 캐시로 이미 안 꺼짐은 접수가 처리했다(원문 없이 씀). 표지를 못 읽었으면(capsOK 거짓 - 서버 끊김) 그대로 둔다 - 꺼짐이
// 아니라 모름이다.
func (c *chatTurn) stripIfOff(a *App) {
	if c == nil || c.cached || !c.capsOK || c.chatOn() {
		return
	}
	c.rec.Text, c.rec.Truncated, c.rec.NoText = "", false, true
	release, ok := lockTurn(c.d, c.rec.Seq, a.now())
	if !ok {
		return
	}
	defer release()
	if err := writeTurnJSON(c.d, c.rec.Seq+".in.json", c.rec); err != nil {
		a.log.Warn("꺼진 대화의 원문을 지우지 못했다", "reason", "intake_strip")
		return
	}
	if writeSettled(c.d, c.rec.Seq, turnSettled{Result: settledOff}, a.now()) == nil {
		c.indexDrop(a)
	}
}

// settleHere 는 네트워크 없이 정해진 정산(쓸 것 없음 · 꺼짐)을 적고 정산 색인에서 뺀다.
func (c *chatTurn) settleHere(a *App, result string) {
	settleLocal(c.d, c.rec.Seq, result, a.now())
	c.indexDrop(a)
}

// indexDrop 은 접수가 올린 정산 색인 줄을 뺀다(못 빼도 훑기가 결과 파일을 보고 뺀다).
func (c *chatTurn) indexDrop(a *App) {
	if !c.indexed {
		return
	}
	if err := openIndexDrop(agentRoot(a.env, homeDir(a.env)), c.rec.Server, c.rec.CC, c.rec.Seq); err == nil {
		c.indexed = false
	}
}

// chatOn · deliveryOn 은 이 대화에서 채팅 답 정산 · 보드 답 전달을 켜는가다.
func (c *chatTurn) chatOn() bool {
	return c != nil && c.capsOK && c.caps.chat() && !c.rec.NoText && !turnOff(c.d, "chat", c.now)
}
func (c *chatTurn) deliveryOn() bool {
	return c != nil && c.capsOK && c.caps.delivery()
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

// plan 은 보강 · 판정 · 주입 줄을 짓는다. asks 가 없으면(캐시 응답 · 옛 서버 · 대화를 안 물음) 아무것도 안 한다 - 그 기록은 보강 없는
// 기록으로 남아 정산자가 귀속한다. 판정이 원장에 쓸 것이 없으면 그 자리에서 none 으로 닫고 색인에서 빼며(자식 없음), 있으면 색인에 둔다
// (훑기가 이것만 읽는다).
//
// ★ 직전 응답의 카드 연결(Stop 자식이 카드를 열고 제시 기록에 채움)이 아직 안 끝났으면(presentedPick.wait) 판정하지 않고 미룬다(Wait) -
//
//	사람이 그 응답의 질문에 답했는데 카드가 아직 없어 none 으로 닫으면 뒤늦게 열린 카드에 그 답이 영영 안 간다. 정산이 연결 뒤(또는
//	presentWaitMax 뒤 카드 0 으로) 다시 판정한다(settle.go resolveWait). 미룬 답에는 확인 줄을 싣지 않는다.
func (c *chatTurn) plan(a *App, session string, asks *service.NoticeAsks) chatPlan {
	pl := chatPlan{c: c}
	if c == nil || asks == nil {
		return pl
	}
	en := turnEnrich{V: turnRecordV, Seq: c.rec.Seq, Session: session, SessionCC: c.rec.CC, Asks: asks, Chat: c.chatOn(), ReadAt: a.now().UTC()}
	if en.Chat {
		pick := presentedFor(c.d, c.rec.Seq, c.rec.Window, a.now())
		en.Presented, en.Pending = pick.seq, c.confirm.Cands
		if pick.wait && c.rec.Origin == judge.OriginHuman {
			en.Wait = pick.seq
		} else {
			en.Match = judge.MatchChatAnswer(c.rec.chatPrompt(c.confirm.Cands), service.ChatAsksOf(asks), pick.pr)
			own := c.confirmStep(a, en.Match)
			pl.lines = append(append(pl.lines, own...), c.adoptDeferredConfirm(a, len(own) > 0)...)
		}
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
		switch {
		case !en.Chat:
			c.settleHere(a, settledOff)
		case en.Wait == "" && len(actsOf(en.Match)) == 0:
			c.settleHere(a, settledNone)
		case !c.indexed: // 접수 때 못 올렸다(사람 출처의 동작은 접수가 올린다)
			if err := openIndexAdd(agentRoot(a.env, homeDir(a.env)), c.rec.Server, c.rec.CC, c.rec.Seq); err != nil {
				a.log.Warn("정산 색인에 못 올렸다", "reason", "index_write")
			}
		}
	}
	pl.en = en
	return pl
}

// confirmStep 은 확인 줄의 몫이다: 사람 출처 프롬프트면(내놓았던 확인 줄은 접수가 이미 거뒀다 - 그 프롬프트가 「다음 프롬프트」다) 이번
// 판정이 후보일 때 새 확인 줄을 같은 UPS 에 싣는다. 하네스 · 모르는 출처면 내놓은 확인 줄을 그대로 다시 싣는다.
func (c *chatTurn) confirmStep(a *App, m judge.ChatMatch) []string {
	if c.rec.Origin != judge.OriginHuman {
		return c.confirm.Lines
	}
	if m.Kind != judge.MatchCandidate || m.Token == "" {
		return nil
	}
	next := turnConfirm{V: turnRecordV, Seq: c.rec.Seq, Window: c.rec.Window, Cands: []judge.PendingCandidate{{Token: m.Token, Targets: m.Targets}},
		Lines: []string{judge.ConfirmLine(m.Token, m.Targets)}}
	if err := writeConfirm(c.d, next); err != nil {
		a.log.Warn("확인 줄을 적지 못했다", "reason", "confirm_write")
	}
	return next.Lines
}

// deferredConfirmPrefix 는 미룬 답이 후보로 정산된 뒤 그 확인 줄을 다음 사람 프롬프트에 넘기는 표지의 머리다(nc-<접수 번호>.json - 정산
// 자식이 쓴다, settle.go noteDeferredConfirm).
const deferredConfirmPrefix = "nc-"

// adoptDeferredConfirm 은 사람 출처 프롬프트에서 이 창에 남은 미룬 답의 확인 줄(nc-)을 내놓는다: 이번 판정이 제 확인 줄을 냈으면(own)
// 남은 것은 버리고(새 답이 앞 후보를 덮는다), 아니면 가장 늦은 것 하나를 이 창의 확인 줄 자리에 이번 접수 번호로 적어(다음 사람 프롬프트가
// 거두고 Stop 이 보였나 잰다) 주입 줄로 싣는다. 이 창의 표지는 다 지운다. 다른 창의 표지는 그 창의 몫이라 그대로 둔다.
func (c *chatTurn) adoptDeferredConfirm(a *App, own bool) []string {
	if c.rec.Origin != judge.OriginHuman {
		return nil
	}
	names, err := c.d.names()
	if err != nil {
		return nil
	}
	var last turnConfirm
	var mine []string
	for _, n := range names { // 이름 순 = 접수 번호 순
		seq, ok := strings.CutPrefix(n, deferredConfirmPrefix)
		if seq, ok = strings.CutSuffix(seq, ".json"); !ok || !turnSeqShape(seq) {
			continue
		}
		var cf turnConfirm
		if readTurnJSON(c.d, n, &cf) != nil || cf.Seq != seq || cf.Window != c.rec.Window {
			continue
		}
		mine = append(mine, n)
		if len(cf.Cands) == 1 && len(cf.Lines) == 1 {
			last = cf
		}
	}
	defer func() {
		for _, n := range mine {
			_ = c.d.remove(n)
		}
	}()
	if own || last.Seq == "" {
		return nil
	}
	last.Seq = c.rec.Seq
	if err := writeConfirm(c.d, last); err != nil {
		a.log.Warn("미룬 답의 확인 줄을 적지 못했다", "reason", "confirm_write")
		return nil
	}
	return last.Lines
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

// commitEmits 는 주입을 낼 때만 부른다: 실은 보드 답을 출력 시도로 적어 정산 색인에 올리고(보고 자식이 죽고 창이 닫혀도 다른 대화의
// 훑기가 잇는다), 실은 정산 알림을 지운다.
func (pl chatPlan) commitEmits(a *App) {
	if pl.c == nil {
		return
	}
	if len(pl.emits) > 0 {
		if err := recordEmits(pl.c.d, pl.emits, pl.c.rec, pl.en); err != nil {
			a.log.Warn("보드 답 출력 시도를 적지 못했다", "reason", "emit_write")
		} else {
			for _, d := range pl.emits {
				if err := openIndexAddEmit(agentRoot(a.env, homeDir(a.env)), pl.c.rec.Server, pl.c.rec.CC, pl.c.rec.Seq, d.ID); err != nil {
					a.log.Warn("정산 색인에 못 올렸다", "reason", "index_write")
				}
			}
		}
	}
	for _, n := range pl.notes {
		_ = pl.c.d.remove(n)
	}
}

// spawn 은 할 일이 있을 때만 정산 자식을 띄운다: 이 대화에 정산할 기록 · 보고할 출력 시도가 있거나(convWork - 이번 접수 포함), 정산 색인에
// 훑을 때가 된 기록이 있을 때(openIndexDue). 할 것 없는 프롬프트마다 프로세스를 늘리지 않는다.
func (pl chatPlan) spawn(a *App, cwd string) {
	if pl.c == nil || !pl.enriched {
		return
	}
	if !convWork(pl.c.d) && !openIndexDue(agentRoot(a.env, homeDir(a.env)), pl.c.rec.Server, a.now()) &&
		!marksPending(pl.c.d, pl.c.caps, pl.c.capsOK, pl.c.rec.Endpoint) {
		return
	}
	a.spawnSettle(pl.c.rec.Server, pl.c.rec.CC, pl.c.rec.Seq, cwd)
}
