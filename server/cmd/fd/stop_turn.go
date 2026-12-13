package main

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"golang.org/x/text/unicode/norm"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/board"
	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/service"
)

// Stop 의 채팅 답 몫 - 직전 응답(last_assistant_message)이 사람에게 내놓은 것을 적고(제시 기록), 묻기 꼴을 가른다(결정 꼴 → 카드, 예/아니오 ·
// 산문 → 질문 표지, 보통 사람 턴의 산문 → 「[fd 질문 꼴]」 막음 한 번). 원장 쓰기(카드 열기 · 제시 기록의 카드 채우기 · 남은 기록 정산 · 보드 답 수령)는
// 분리 자식(`fd hook settle --background --stop <번호>`)이 한다 - Stop 본체는 로컬 파일만 만진다.
//
// ★ 이 몫은 hookStop 의 재진입(stop_hook_active) · 대기(background_tasks · session_crons) 가드 **앞**에서 돈다: 대기 턴의 응답도 사람이 보는
//   글이고, 그 턴의 산문 질문은 막음 없이 표지로 남아야 한다. 출력은 하지 않는다 - 그 갈래의 stdout 은 0바이트이고
//   /prescriptions 도 안 부른다. 「[fd 질문 꼴]」 막음은 보통 턴 갈래가 이 몫이 돌려준 까닭으로 낸다.
// ★ 대기 턴 질문 표지는 계측만이다(보드에 올리지 않는다 - 정밀도 · 재현 합격선 전, markShown). 표지는 대화마다 하나(ask.json)라 되풀이되면 덮어쓰고,
//   다음 사람 출처 프롬프트가 지운다(chat_turn.go intakePrompt). 하네스 출처 프롬프트(기상 턴)는 안 지운다.
// ★ 「[fd 질문 꼴]」 막음은 사람 출처 · 사람 손 「예」 접수 하나당 많아야 한 번이다(<접수 번호>.s4 를 O_EXCL 로 쥔 판만 막는다).
// ★ 자식에게 넘기는 일 파일(s-<번호>.json)에는 응답 원문이 없다: Stop 이 결정을 미리 읽어 칸마다 가린 값(카드 쓰기 칸)과, 가린 응답에서 뽑은
//   카드 id 꼴 낱말만 싣는다. 자식이 일찍 죽으면 남은 일 파일은 다음 Stop 자식이 이어받고(turnScrapAge 안), 그 뒤는 가지치기가 걷는다.

const (
	askMarkFile   = "ask.json"  // 이 대화의 질문 표지(계측 - 덮어씀)
	chatAskIDHex  = 12          // 결정 꼴 카드 id 의 해시 몫 길이
	chatAskTries  = 4           // 결정 하나에 맞대 보는 카드 id 수(첫 id + 이 Stop 범위의 이음 id)
	chatAskPrefix = "chat-ask-" // 결정 꼴 카드 id 머리
	stopRefsMax   = 256         // 일 파일에 싣는 카드 id 꼴 낱말 수
	stopRefPieces = 8           // 「.」으로 이어진 낱말 하나에서 보는 조각 수
	stopJobPrefix = "s-"        // Stop 이 자식에게 넘기는 일 파일 머리(s-<번호>.json)
)

// stopDecision 은 Stop 이 응답에서 읽은 결정 하나다. ID 는 첫 카드 id(chatAskID - 대화 · 근거), Title 은 카드 제목(가린 근거 - 비면 질문 첫
// 줄, 옛 판이 쓴 일 파일에도 없다), Input 은 칸마다 가린 카드 쓰기 칸, Refs 는 결정 덩이 안 · 바로 위의 카드 id 꼴 낱말이다. Opts 는 자식이
// Input 으로 짓는 카드의 보기 지문(추천 표지 포함 - 파일에 안 싣는다: 칸에서 늘 다시 지어 옛 판이 쓴 일 파일도 같은 값을 본다).
type stopDecision struct {
	ID    string              `json:"id"`
	Title string              `json:"title,omitempty"`
	Input board.DecisionInput `json:"input"`
	Refs  []string            `json:"refs,omitempty"`
	Opts  string              `json:"-"`
}

// stopJob 은 Stop 이 자식에게 넘기는 일이다(<상태>/turns/<서버>/<cc>/s-<번호>.json). Seq 는 제시 기록 번호(이 Stop 의 고유 번호 - 카드
// 열기의 멱등 범위다, openCard), Project 는 카드를 열 프로젝트, Refs 는 가린 응답의 카드 id 꼴 낱말(제시 기록에 채울 카드를 찾는 재료),
// Decisions 는 열 카드다. 자식이 끝내면 지운다. (옛 판이 적은 tried 칸은 읽지 않는다 - 재생은 멱등 범위로 가른다.)
type stopJob struct {
	V         int            `json:"v"`
	Seq       string         `json:"seq"`
	Project   string         `json:"project"`
	Refs      []string       `json:"refs,omitempty"`
	Decisions []stopDecision `json:"decisions,omitempty"`
}

// empty 는 자식이 이 일로 할 것(열 카드 · 찾을 카드)이 없나다.
func (j stopJob) empty() bool { return len(j.Refs) == 0 && len(j.Decisions) == 0 }

// askMark 는 질문 표지다(대화당 하나 - 정산 자식이 보드 세션 줄로 올린다, session_marks.go). Turn 은 어느 갈래의 Stop 이 남겼나(normal · wait · reentry), Head 는 가린 뒤 60자.
type askMark struct {
	V     int                `json:"v"`
	Seq   string             `json:"seq"`
	Shape judge.AskShapeKind `json:"shape"`
	Turn  string             `json:"turn"`
	Head  string             `json:"head"`
	At    time.Time          `json:"at"`
	// Endpoint 는 표지를 남긴 실행의 서버 · 토큰 지문이다(endpointPrint). 올리기(reportMarks)는 같은 지문의 실행만 한다. 옛 판의 표지에는
	// 없다(올리지 않는다).
	Endpoint string `json:"endpoint,omitempty"`
	// Human 은 표지를 남긴 실행의 사람 손 판정이다(markAsk 가 채운다). 올리기는 「예」만 한다(markShown). 옛 판의 표지에는 없다(올리지 않는다).
	Human judge.HumanVerdict `json:"human,omitempty"`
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

// chatAskID 는 결정 꼴 카드의 첫 id 다: chat-ask-<hash(cc, 정규화한 근거 ground) 앞 12자>. ground 는 근거(board.ChatDecision.Ground - 둘레
// 글과 질문에서 일반 물음 줄을 뺀 것)다. 이 id 는 이름일 뿐 「같은 질문」 판정이 아니다: 같은 id 의 카드가 이미 있으면(409 duplicate) 그
// 카드가 열려 있고 보기가 같아도 제시하지 않고 이 Stop 범위의 다음 id 로 새 카드를 연다(openCard) - 근거가 일반 머리 문단(「결정이 하나
// 필요합니다.」)뿐인 다른 질문이 옛 카드로 합쳐지면 새 질문을 보고 친 「추천대로」가 옛 카드를 확정한다. 순수 함수다.
func chatAskID(cc, ground string) string {
	key := strings.ToLower(strings.Join(strings.Fields(norm.NFC.String(ground)), " "))
	sum := sha256.Sum256([]byte(cc + "\x00" + key))
	return chatAskPrefix + hex.EncodeToString(sum[:])[:chatAskIDHex]
}

// askGroundKey 는 결정 dec 의 카드 id 재료다: 근거(Ground)가 있으면 그것, 없으면(일반 물음 줄뿐) 이 응답의 제시 기록 번호 seq 를 묶은 글 -
// 근거 없는 결정은 어느 카드와도 같은 질문이 아니라 응답마다 새 카드다(같은 일의 재시도는 일 파일의 id 를 그대로 쓴다). 순수 함수다.
func askGroundKey(seq string, dec board.ChatDecision) string {
	if dec.Ground != "" {
		return dec.Ground
	}
	return "\x00seq\x00" + seq + "\x00" + dec.Head
}

// chatAskIDNext 는 첫 id base 의 카드가 이미 있을 때 열어 볼 n 번째 id 다(n 이 0 이면 base): chat-ask-<hash(base, 보기 지문, 범위 scope, n)
// 앞 12자>. scope 는 이 Stop 의 번호(일 파일의 seq)라 같은 근거를 되풀이 물어도 Stop 마다 다른 id 이고(앞 회차 카드와 겹쳐 id 가 바닥나지
// 않는다), 같은 일의 재시도는 같은 id 다(카드 열기의 멱등 재생). 순수 함수다.
func chatAskIDNext(base, opts, scope string, n int) string {
	if n == 0 {
		return base
	}
	sum := sha256.Sum256([]byte(base + "\x00" + opts + "\x00" + scope + "\x00" + strconv.Itoa(n)))
	return chatAskPrefix + hex.EncodeToString(sum[:])[:chatAskIDHex]
}

// redactDecision 은 결정 칸마다 비밀을 가린다(auth.RedactSecrets - 카드 본문이 원장에 간다). 같은 글은 같게 가려지므로 추천 이름과 보기
// 이름의 짝은 그대로다. 순수 함수다.
func redactDecision(in board.DecisionInput) board.DecisionInput {
	out := board.DecisionInput{Question: auth.RedactSecrets(in.Question), Background: auth.RedactSecrets(in.Background),
		Recommend: board.RecommendInput{Name: auth.RedactSecrets(in.Recommend.Name), Why: auth.RedactSecrets(in.Recommend.Why)}}
	for _, o := range in.Options {
		out.Options = append(out.Options, board.OptionInput{Name: auth.RedactSecrets(o.Name), Body: auth.RedactSecrets(o.Body)})
	}
	for _, j := range in.Judges {
		out.Judges = append(out.Judges, board.JudgeInput{Who: auth.RedactSecrets(j.Who), Pick: auth.RedactSecrets(j.Pick), Why: auth.RedactSecrets(j.Why)})
	}
	return out
}

// stopDecisionOf 는 응답의 결정 하나를 일 파일 칸으로 옮긴다(가린 칸 · 가린 근거 제목 · 덩이 둘레의 카드 id 꼴 낱말).
func stopDecisionOf(cc, seq string, dec board.ChatDecision, known map[string]bool) stopDecision {
	return stopDecision{ID: chatAskID(cc, askGroundKey(seq, dec)), Title: auth.RedactSecrets(dec.Ground), Input: redactDecision(dec.Input),
		Refs: refsIn(auth.RedactSecrets(dec.Around), known)}
}

// isRefByte 는 카드 id 낱말을 이루는 바이트다(「.」은 id 글자이면서 문장 끝일 수 있어 refsIn 이 조각으로도 본다).
func isRefByte(b byte) bool {
	return b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= '0' && b <= '9' || b == '-' || b == '_' || b == '/' || b == '.'
}

// refsIn 은 글 text 의 카드 id 꼴 낱말이다: id 글자가 이어진 덩이마다 「.」으로 가른 조각의 이어진 묶음 가운데, 카드 id 규칙(judge.ItemIDError)
// 을 지나고 known(마지막 보강 스냅숏의 이 대화 몫 물음 카드)에 있거나 id 꼴(「-」 와 글자를 품음 - chat-ask-… · 케밥 꼴 카드 id)인 것. 앞뒤가
// id 글자(「.」 빼고)인 자리의 부분 글은 낱말이 아니다. 많아야 stopRefsMax 개. 순수 함수다. 일 파일에는 응답 원문 대신 이 낱말만 간다(가린
// 뒤). 스냅숏 밖이고 「-」 없는 카드 id(「q1」)를 이번 턴에 처음 말했으면 놓친다 - 제시 기록에 그 카드가 빠질 뿐이다(일반 지시어 확정 0 -
// 안전 쪽).
func refsIn(text string, known map[string]bool) []string {
	var out []string
	seen := map[string]bool{}
	for i := 0; i < len(text) && len(out) < stopRefsMax; {
		if !isRefByte(text[i]) {
			i++
			continue
		}
		j := i
		for j < len(text) && isRefByte(text[j]) {
			j++
		}
		pieces := strings.Split(text[i:j], ".")
		if len(pieces) > stopRefPieces {
			pieces = pieces[:stopRefPieces]
		}
		for a := range pieces {
			for b := a; b < len(pieces) && len(out) < stopRefsMax; b++ {
				w := strings.Join(pieces[a:b+1], ".")
				if seen[w] || judge.ItemIDError(w) != nil || !(known[w] || idLike(w)) {
					continue
				}
				seen[w] = true
				out = append(out, w)
			}
		}
		i = j
	}
	return out
}

// idLike 는 스냅숏 없이도 카드 id 로 볼 낱말인가다(「-」 와 글자를 품는다).
func idLike(w string) bool {
	return strings.Contains(w, "-") && strings.ContainsFunc(w, func(r rune) bool { return r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' })
}

// presentedOf 는 응답 글의 제시 기록 몫 가운데 로컬에서 정해지는 것이다: 사람에게 실제로 보인 확인 줄의 토큰(judge.ConfirmShown - 이 창에
// 내놓은 확인 줄의 핵심 부분 「#토큰] (카드, 보기) … 적을까요?」가 응답 한 줄에 있다), 결정 밖의 묻기 꼴(결정으로 읽혔는데 못 쓴 덩이가
// 있으면 산문 - 사람이 본 다른 질문이다), 결정 밖 번호 목록. 카드는 자식이 채운다. 순수 함수다.
func presentedOf(text string, ask board.ChatAsk, confirm turnConfirm) judge.Presented {
	pr := judge.Presented{Known: true, OtherAsk: ask.Other, OtherList: ask.OtherList}
	if pr.OtherAsk == judge.ShapeNone && len(ask.Problems) > 0 {
		pr.OtherAsk = judge.ShapeProse
	}
	for i, c := range confirm.Cands {
		if i < len(confirm.Lines) && confirm.Lines[i] != "" && judge.ConfirmShown(text, c.Token, c.Targets) {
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

// knownAskIDs 는 마지막 보강 스냅숏의 이 대화 몫 물음 카드 id(열린 물음 · 대기열 인수 후보)다. 스냅숏은 낡았을 수 있다 - 자식이 새 notices
// 로 다시 가른다.
func knownAskIDs(d *privDir) map[string]bool {
	out := map[string]bool{}
	seqs, err := turnSeqs(d)
	if err != nil {
		return out
	}
	for i := len(seqs) - 1; i >= 0; i-- {
		var en turnEnrich
		if readTurnJSON(d, seqs[i]+".asks.json", &en) != nil {
			continue
		}
		return askIDs(en.Asks)
	}
	return out
}

// stopTurn 은 Stop 의 채팅 답 몫이다(로컬 파일 · 분리 자식뿐 - 출력 · 네트워크 없음). 보통 갈래에서 「[fd 질문 꼴]」로 막아야 하면 그 까닭을 돌려준다
// (빈 글이면 막지 않는다).
func (a *App) stopTurn(p HookPayload) string {
	cc, server, ok := a.turnScope(p)
	if !ok {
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
		known := knownAskIDs(d)
		job.Refs = refsIn(auth.RedactSecrets(text), known)
		shape := ask.Shape()
		// 카드는 사람 손이 「예」인 세션만 연다 - 모름 · 아니오 세션의 결정 꼴은 사람이 볼 물음인지 모른다.
		if shape == judge.ShapeChoose && a.human().Verdict.Verdict == judge.HumanYes {
			for _, dec := range ask.Decisions {
				job.Decisions = append(job.Decisions, stopDecisionOf(cc, seq, dec, known))
			}
		}
		// 제시 기록은 지금 쓴다(카드는 자식이 채운다). 자식에게 카드 일을 넘기면(Await) 그 연결이 끝나기 전의 답은 미정산으로 기다린다
		// (presentWaitMax 까지 - 넘으면 카드 0). 응답을 보여 준 창(Window)에 묶는다 - 같은 cc 를 재개한 다른 창의 답은 이 기록을 안 읽는다.
		win := turnWindowOf(a)
		confirm, _ := readConfirm(d, win)
		if err := writePresented(d, turnPresented{Seq: seq, Window: win, Await: !job.empty(),
			Presented: presentedOf(text, ask, confirm)}); err != nil {
			a.log.Warn("stop: 제시 기록을 못 적었다", "reason", "presented_write")
		}
		switch shape {
		case judge.ShapeYesNo, judge.ShapeProse:
			if shape == judge.ShapeProse && kind == stopTurnNormal && capsOK && caps.chat() && !turnOff(d, "chat", now) {
				block = a.s4Block(d, ask)
			}
			if block == "" {
				a.markAsk(d, askMark{V: turnRecordV, Seq: seq, Shape: shape, Turn: kind, Head: askHead(text), At: now.UTC()})
			}
		}
	}
	// 자식은 할 일이 있을 때만 띄운다(Stop 마다 프로세스를 늘리지 않는다): 이번 일(열 카드 · 찾을 카드), 남은 일 파일(앞 자식이 못 끝냄),
	// 남은 기록 · 출력 시도, 남은 질문 도구 일, 올릴 대화 표지.
	endpoint := endpointPrint(a.cli.Endpoint)
	if job.empty() && len(stopJobSeqs(d, now)) == 0 && !convWork(d) && len(askqPending(d, cc, endpoint, now)) == 0 &&
		!marksPending(d, caps, capsOK, endpoint) {
		return block
	}
	if job.Seq == "" {
		seq, err := newTurnSeq(now)
		if err != nil {
			return block
		}
		job.Seq = seq
	}
	if !job.empty() {
		if err := writeTurnJSON(d, stopJobPrefix+job.Seq+".json", job); err != nil {
			a.log.Warn("stop: 자식에게 넘길 일을 못 적었다", "reason", "job_write")
		}
	}
	a.spawnStopSettle(server, cc, job.Seq, p.CWD)
	return block
}

// stopJobSeqs 는 대화 폴더의 남은 Stop 일 파일 번호다(번호 순, turnScrapAge 안의 것만 - 그 밖은 가지치기가 걷는다).
func stopJobSeqs(d *privDir, now time.Time) []string {
	names, err := d.names()
	if err != nil {
		return nil
	}
	var out []string
	for _, n := range names {
		if s, ok := strings.CutPrefix(n, stopJobPrefix); ok {
			if s, ok = strings.CutSuffix(s, ".json"); ok && turnSeqShape(s) && now.Sub(turnSeqTime(s)) < turnScrapAge {
				out = append(out, s)
			}
		}
	}
	sort.Strings(out)
	return out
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
		why = ask.Problems[0].Why
	}
	return s4Line(why)
}

// s4Line 은 산문 고르는 질문을 막는 줄이다(why 는 보기를 못 읽은 까닭 - 없으면 빈 글). 끝 문장은 judge 의 fd 줄 정형 꼬리와 짝이다.
func s4Line(why string) string {
	if why != "" {
		why = " (" + clip(why, 120) + ")"
	}
	return "[fd 질문 꼴] 사람에게 고르는 질문을 했는데 보기를 읽을 수 없다" + why + ". 보드 카드로 열리도록 결정 꼴로 다시 써라: " +
		"고르는 물음 한 줄 뒤에 「1. 보기 이름 (추천): 설명」 · 「2. 보기 이름: 설명」처럼 번호 보기를 둘 이상, 추천 보기 이름 끝에 (추천) 하나. " +
		"예/아니오 질문이거나 고를 것이 없으면 그대로 끝내도 된다(다시 막지 않는다)."
}

// markAsk 는 질문 표지를 덮어쓴다(대화당 하나). 보드 세션 줄로는 정산 자식이 올린다(reportMarks - 이 실행의 지문 · 사람 손 판정을 싣는다).
func (a *App) markAsk(d *privDir, m askMark) {
	m.Endpoint, m.Human = endpointPrint(a.cli.Endpoint), a.human().Verdict.Verdict
	if err := writeTurnJSON(d, askMarkFile, m); err != nil {
		a.log.Warn("stop: 질문 표지를 못 적었다", "reason", "mark_write")
		return
	}
	a.log.Info("stop: 질문 표지", "event", "chat.ask.mark", "shape", string(m.Shape), "turn", m.Turn)
}

// spawnStopSettle 은 Stop 의 정산 자식을 띄운다(기다리지 않는다).
func (a *App) spawnStopSettle(server, cc, seq, dir string) {
	a.spawnSettleArgs([]string{"--server", server, "--cc", cc, "--stop", seq}, dir)
}

// settleStop 은 Stop 자식의 몫이다(runSettle --stop): 결정 꼴 카드를 열고 제시 기록에 카드를 채운 **뒤에**(사람의 다음 답이 기다리는 몫이
// 기한 settleChildDeadline 을 정산 재시도보다 먼저 쓴다), 이 대화의 남은 기록(보강 있음 · 미정산)을 접수 순서대로 정산하고(같은 카드 · 차례는
// 마지막만 - settleRecord, 잠금으로 건너뛴 기록은 잠깐 뒤 한 번 더), 그 **뒤에** 되물어 대체된 앞 카드를 닫고(supersedeAsks - 앞 카드로 간
// 미정산 답이 먼저 닿아야 서버가 그 카드의 대체를 already_chosen 으로 거절한다), 보드 답 출력 시도 · 수령을 보고한다.
func (s *settler) settleStop(ctx context.Context, d *privDir, cc, seq string) {
	sup := s.runStopJobs(ctx, d, cc, seq)
	s.settleRest(ctx, d)
	s.supersedeAsks(ctx, cc, sup)
	if s.deliveryOn() {
		s.reportDeliveries(ctx, d)
	}
	s.settleAskqs(ctx, d, cc) // Pre · Post 자식이 결과 모름으로 놓은 질문 도구 일(hook_askq.go)
}

// settleRest 는 이 대화의 남은 기록(보강 있음 · 미정산)을 접수 순서대로 정산한다(잠금으로 건너뛴 기록은 잠깐 뒤 한 번 더).
func (s *settler) settleRest(ctx context.Context, d *privDir) {
	var busy []string
	if seqs, err := turnSeqs(d); err == nil {
		for _, rs := range seqs {
			if ctx.Err() != nil {
				return
			}
			if _, err := d.stat(rs + ".settled.json"); err == nil {
				continue
			}
			if _, held := s.settleTurn(ctx, d, rs); held {
				busy = append(busy, rs)
			}
		}
	}
	// 잠금으로 건너뛴 기록은 잠깐 뒤 한 번 더 본다: 연결이 끝나는 순간 그 기록을 쥔 다른 정산자(UPS 자식)는 연결 전이라 기다림으로 놓고
	// 나갔을 수 있다 - 여기서도 놓치면 다음 훑기 · 다음 Stop 까지 밀린다.
	if len(busy) > 0 && stopBusyWait(ctx) {
		for _, rs := range busy {
			if ctx.Err() != nil {
				return
			}
			s.settleRecord(ctx, d, rs)
		}
	}
}

// stopBusyRetry 는 Stop 자식이 잠금으로 건너뛴 기록을 다시 보기 전의 기다림이다(정산자 하나가 기록 하나를 쥐는 시간을 넉넉히 넘고, 자식 기한
// settleChildDeadline 안에 든다).
const stopBusyRetry = 1500 * time.Millisecond

// stopBusyWait 는 그 기다림이다(기한이 먼저 오면 거짓). 시험이 바꿔 끼운다(기다리는 동안 잠금을 푸는 끼움 - 시간으로 맞추지 않는다).
var stopBusyWait = func(ctx context.Context) bool {
	t := time.NewTimer(stopBusyRetry)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}

// runStopJobs 는 이 대화의 Stop 일 파일을 처리한다: 이번 일(seq)을 먼저, 앞 자식이 못 끝낸 남은 일은 그 뒤(카드만 연다 - 제시 기록은 이번
// 응답의 것만 채운다). 끝낸 일 파일은 지우고, 결과 모름(미도달 · 5xx · 기한)으로 못 끝낸 일은 다음 Stop 자식이 잇는다. 채팅 답이 꺼졌으면
// 할 것이 없어 지운다. 되물어 대체할 앞 카드는 닫지 않고 돌려준다 - 제시 기록 · 남은 기록 정산 뒤에 settleStop 이 닫는다.
func (s *settler) runStopJobs(ctx context.Context, d *privDir, cc, seq string) stopSupersede {
	seqs := stopJobSeqs(d, s.now())
	if len(seqs) == 0 {
		return stopSupersede{}
	}
	if !s.chatOn(d) {
		for _, js := range seqs {
			_ = d.remove(stopJobPrefix + js + ".json")
		}
		return stopSupersede{}
	}
	session, ok := s.openSession(ctx, cc)
	if !ok {
		return stopSupersede{}
	}
	slices.SortStableFunc(seqs, func(a, b string) int { // 이번 일이 맨 앞
		return cmp.Compare(boolInt(a != seq), boolInt(b != seq))
	})
	var jobs []stopJob
	for _, js := range seqs {
		name := stopJobPrefix + js + ".json"
		var job stopJob
		if err := readTurnJSON(d, name, &job); err != nil || job.Seq != js {
			if !errors.Is(err, os.ErrNotExist) {
				_ = d.remove(name) // 깨진 일 파일은 다시 읽어도 깨져 있다
			}
			continue
		}
		jobs = append(jobs, job)
	}
	before := s.askSnapshot(ctx, cc)
	sup := stopSupersede{session: session, keep: stopRefs(jobs)}
	for _, job := range jobs {
		if ctx.Err() != nil {
			return sup
		}
		opened, done := s.openCards(ctx, session, job, before, &sup)
		if job.Seq == seq && ctx.Err() == nil {
			s.fillPresented(ctx, d, cc, seq, job.Refs, opened, done)
		}
		if done && ctx.Err() == nil {
			_ = d.remove(stopJobPrefix + job.Seq + ".json")
		}
	}
	return sup
}

// stopSupersede 는 이 자식이 연 결정 꼴 카드가 대체할 앞 카드다(supersedeAsks 가 닫는다): 세션 행 id, 닫지 않을 카드 id(이 자식이 쓰는 카드 - stopRefs · openCards), 닫을
// 카드와 그것을 대체한 새 카드 id.
type stopSupersede struct {
	session string
	keep    map[string]bool
	cards   []supersededAsk
}

type supersededAsk struct {
	card service.AskCard
	by   string
}

// stopRefs 는 이 자식이 맡은 모든 일(jobs)의 응답 글에 적힌 카드 id 다 - 제시 기록이 그대로 싣는 카드라 대체로 닫지 않는 처음 값이다(이
// 자식이 열거나 재생하거나 기존 카드로 본 id 는 openCards 가 더한다). 순수 함수다.
func stopRefs(jobs []stopJob) map[string]bool {
	keep := map[string]bool{}
	for _, job := range jobs {
		for _, r := range job.Refs {
			keep[r] = true
		}
	}
	return keep
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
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

// askSnapshot 은 이 대화 몫 물음의 지금 스냅숏이다(notices asks - 못 읽었거나 이 대화 몫이 아니면 nil).
func (s *settler) askSnapshot(ctx context.Context, cc string) *service.NoticeAsks {
	notes, err := s.a.recentNotes(ctx, cc)
	if err != nil || notes.Asks == nil || notes.Asks.ForCC != service.AsksForCCOK {
		return nil
	}
	return notes.Asks
}

// reuseCard 는 결정 dec 를 새로 열지 않고 제시할 기존 카드다(asks 는 카드를 열기 전의 이 대화 몫 물음 - nil 이면 판정 없이 연다). 근거는
// 결정 덩이 안 · 바로 위에 적힌 카드 id(옮겨 적은 기존 카드의 결정)뿐이다 - 이 대화 몫 열린 물음 · 대기열 인수 후보 가운데 그 id 의 카드가
// 프로젝트까지 하나뿐이고 보기 지문(보기 원문 · 순서 · 추천 표지)이 이 결정과 같을 때. 보기 지문 · 근거 · 카드 id 가 같다는 추측으로는
// 합치지 않는다 - 보기가 「지금(추천) / 나중에」로 같은 두 질문을 합치면 새 질문을 보고 친 「추천대로」가 옛 카드를 확정한다. 같은 물음을 글자
// 그대로 다시 물었으면 새 카드를 열고 답 없는 앞 카드를 닫는다(supersedeAsks). 카드 본문은 고치지 않는다. 없으면 빈 글(연다).
func reuseCard(dec stopDecision, asks *service.NoticeAsks) string {
	if asks == nil {
		return ""
	}
	var named []service.AskCard // 적힌 id 의 카드(열린 물음 · 대기열에 같은 카드가 두 번 실려도 한 장)
	for _, list := range [][]service.AskCard{asks.Open, asks.QueueTakeable} {
		for _, c := range list {
			if slices.Contains(dec.Refs, c.Item) &&
				!slices.ContainsFunc(named, func(n service.AskCard) bool { return n.Project == c.Project && n.Item == c.Item }) {
				named = append(named, c)
			}
		}
	}
	if len(named) == 1 && named[0].OptsHash == dec.Opts {
		return named[0].Item
	}
	return ""
}

// cardTitle 은 결정 꼴 카드의 제목이다: 근거(가린 것 - 무엇을 묻는지)가 있으면 그것, 없으면 질문 첫 줄. 물음 줄이 「어느 쪽으로
// 할까요?」뿐인 두 카드가 보드에서 갈린다.
func cardTitle(dec stopDecision) string {
	if t := strings.TrimSpace(dec.Title); t != "" {
		return clip(firstLine(t, ""), 120)
	}
	return clip(firstLine(dec.Input.Question, ""), 120)
}

// openCards 는 일 job 의 결정 꼴 카드를 연다(또는 기존 카드로 본다 - reuseCard). 제시할 카드 id 와 그 카드에 기대하는 보기 지문, 그리고 다
// 끝냈나(거짓이면 결과 모름이 있어 다음 자식이 다시 한다)를 돌려준다. 새로 연 카드가 대체할 앞 카드는 sup 에 모은다(닫기는 뒤에).
func (s *settler) openCards(ctx context.Context, session string, job stopJob, asks *service.NoticeAsks, sup *stopSupersede) (map[string]string, bool) {
	opened, done := map[string]string{}, true
	for _, dec := range job.Decisions {
		if ctx.Err() != nil {
			return opened, false
		}
		if judge.ItemIDError(dec.ID) != nil {
			continue
		}
		dec.Opts = judge.OptsHash(board.DecisionChoices(dec.Input))
		if id := reuseCard(dec, asks); id != "" {
			opened[id] = dec.Opts
			sup.keep[id] = true // 이 응답이 제시하는 기존 카드 - 응답 글의 id(stopRefs)에 늘 들지만 낱말 상한을 넘어도 닫지 않게
			s.a.log.Info("settle: 결정 꼴을 기존 카드로 봤다", "event", "chat.ask.reuse")
			continue
		}
		id, out := s.openCard(ctx, session, job, dec)
		if id != "" {
			sup.keep[id] = true // 이 일의 멱등 키로 열었거나 열었을 수 있는 카드 - 재시도 · 남은 일이 제 카드로 쓰는 형제다
		}
		switch out {
		case cardOpened:
			opened[id] = dec.Opts
			sup.add(asks, job.Project, id, dec)
		case cardRetry:
			done = false
		}
	}
	return opened, done
}

// openCard 의 결과.
const (
	cardOpened  = iota // 열었다(이 일의 재시도로 연 카드가 아직 열려 있음 포함 - 제시한다)
	cardDropped        // 열지 않는다(서버 거절 · 맞는 id 를 못 찾음 · 재시도인데 그새 닫힘)
	cardRetry          // 결과 모름(미도달 · 5xx · 재생 대조를 못 읽음) - 제시하지 않고 다음 자식이 다시 한다
	// openCard 의 id 는 열었을 때뿐 아니라 이 일의 멱등 키로 그 id 를 열었을 수 있을 때(재생 · 결과 모름)도 낸다 - 대체에서 뺄 제 카드다.
)

// openCard 는 결정 하나의 카드를 연다(POST /items/card, 꼬리표 src:chat-ask - 사람 차례는 서버가 들인다). 같은 id 가 이미 있으면(409
// duplicate) 그 카드는 읽지도 제시하지도 않고 이 Stop 범위의 다음 id(chatAskIDNext)로 연다 - 열려 있고 보기가 같아도 같은 질문이라는
// 근거가 아니다(근거가 일반 머리 문단뿐인 다른 질문이 같은 id 를 짓는다). 글자 그대로 되물음이면 열린 앞 카드는 supersedeAsks 가 닫는다.
//
// ★ 카드 열기의 멱등 키는 본문 해시에 **이 Stop 의 번호(job.Seq)를 범위로** 섞는다(WriteScoped). 그래서 서버의 재생 응답(Replayed)은 늘
//
//	이 일의 재시도다(앞 자식이 보내고 응답을 잃음 - 일 파일은 Stop 마다 새 번호다). 재생은 지금 카드를 읽어 맞댄다: 열려 있고 보기가
//	같으면 제시, 아니면(내가 연 카드가 그새 답해져 닫혔다) 다시 묻지 않고 놓는다.
func (s *settler) openCard(ctx context.Context, session string, job stopJob, dec stopDecision) (string, int) {
	in := dec.Input
	for n := range chatAskTries {
		id := chatAskIDNext(dec.ID, dec.Opts, job.Seq, n)
		res, err := s.a.cli.WriteScoped(ctx, "add", "/api/v1/items", addReq{Project: job.Project, SessionID: session, ID: id,
			Title: cardTitle(dec), Labels: []string{board.SrcChatAsk}, Decision: &in}, stopJobPrefix+job.Seq)
		var ae *APIError
		switch {
		case err == nil && res.Sent && !res.Replayed:
			s.a.log.Info("settle: 결정 꼴 카드를 열었다", "event", "chat.ask.card", "shape", "chat")
			return id, cardOpened
		case err == nil && res.Sent: // 재생 - 이 일의 재시도다. 지금 카드를 맞댄다
			it, _, st := s.itemShow(ctx, job.Project, id)
			switch {
			case st == 0:
				return id, cardRetry
			case st == http.StatusOK && !it.State.Closed() && judge.OptsHash(board.ChoicesOf(it.Body)) == dec.Opts:
				return id, cardOpened
			}
			s.a.log.Info("settle: 이 일이 연 결정 꼴 카드가 그새 닫혔다 - 다시 묻지 않는다", "event", "chat.ask.card", "shape", "replay_closed")
			return id, cardDropped
		case err == nil, !errors.As(err, &ae), ae.Status >= 500:
			s.a.log.Warn("settle: 결정 꼴 카드 열기 결과를 모른다", "reason", diagCode(apiCode(err)))
			return id, cardRetry
		case ae.Status == http.StatusConflict && ae.Code == "duplicate":
			continue // 그 id 의 카드가 이미 있다 - 무엇이든 합치지 않고 다음 id
		default:
			s.a.log.Warn("settle: 결정 꼴 카드를 못 열었다", "reason", diagCode(ae.Code))
			return "", cardDropped
		}
	}
	s.a.log.Warn("settle: 결정 꼴 카드의 id 를 못 정했다", "reason", "id_exhausted")
	return "", cardDropped
}

// add 는 새로 연 결정 꼴 카드 id(결정 dec 로 지은 카드 - 물음 지문은 앞 카드마다 서버가 낸 그 지문의 판으로 짓는다: board.DecisionAskHashAs)가 대체할 앞
// 카드를 모은다: 카드를 열기 전 스냅숏 asks 의 이 대화가 물은 열린 차례(Open - 아직 답 없음) 가운데 같은 프로젝트의 결정 꼴 카드(chat-ask-
// id)이고 물음 지문이 **같고**(제목 · 질문 · 배경 · 보기 이름 · 설명 - 글자 그대로 되물음) 채팅 답 후보도 없는 것(닫지 않을 id keep 은 닫을
// 때 빼고, 닫기 직전 스냅숏을 다시 읽어 한 번 더 거른다 - supersedeAsks). 보기 지문만 같은 다른 질문(「지금(추천) / 나중에」로 묻는 배포 ·
// 백업)이나 근거만 같은 질문은 대체하지 않는다 - 사람 답 없이 다른 질문을 닫는다. 근거(dec.Title - 가린 근거)가 빈 결정(일반 물음 줄 · 보기뿐)
// 은 아무것도 대체하지 않는다: 제목이 질문 첫 줄(「어느 쪽으로 할까요?」)로 떨어져 서로 다른 응답 회차의 다른 질문이 같은 물음 지문을 짓는다
// (카드 id 도 응답마다 새것이다 - askGroundKey). 말을 바꿔 되물은 앞 카드는 열린 채 남는다(쌓이는 비용). asks 가 nil(못 읽음)이면 아무것도
// 모으지 않는다(물음 지문을 안 내는 옛 서버의 카드는 빈 지문이라 어느 새 카드와도 같지 않다).
func (sup *stopSupersede) add(asks *service.NoticeAsks, project, id string, dec stopDecision) {
	if strings.TrimSpace(dec.Title) == "" {
		return
	}
	title := cardTitle(dec)
	sup.collect(asks, project, chatAskPrefix, id, func(seen string) string { return board.DecisionAskHashAs(seen, title, dec.Input) })
}

// collect 는 새 카드 id 가 대체할 앞 카드를 모으는 한 자리다(채팅 결정 꼴 카드 add · 질문 도구 카드 askqSupersede): 스냅숏 asks 의 이 대화가
// 물은 열린 차례(Open - 아직 답 없음) 가운데 같은 프로젝트 · 같은 출처 머리(prefix - 카드 id 머리)이고, 채팅 답 후보가 없고, 서버가 낸 물음
// 지문이 새 카드의 지문(hashAs - 앞 카드 지문의 판으로 지은 것)과 글자 그대로 같은 카드. asks 가 nil 이면 아무것도 모으지 않는다. 닫지 않을
// id(keep)는 닫을 때 뺀다(supersedeAsks). 앞 카드의 물은 차례가 새 카드보다 앞인지는 닫기 직전 스냅숏에서 잰다(stillSuperseded) - 채팅 결정
// 꼴 카드는 여는 앞의 스냅숏으로 모으므로 여기서는 새 카드의 차례를 모른다.
func (sup *stopSupersede) collect(asks *service.NoticeAsks, project, prefix, id string, hashAs func(seen string) string) {
	if asks == nil {
		return
	}
	for _, c := range asks.Open {
		if c.Project != project || !strings.HasPrefix(c.Item, prefix) || c.Item == id || c.Candidate != "" || c.AskHash == "" ||
			c.AskHash != hashAs(c.AskHash) {
			continue
		}
		sup.cards = append(sup.cards, supersededAsk{card: c, by: id})
	}
}

// stillSuperseded 는 모은 앞 카드 c 가 닫기 직전 스냅숏 now 에서도 대체할 카드인가다: 이 대화 몫 열린 물음(Open)에 같은 카드(프로젝트 ·
// id)가 같은 물은 차례 · 세대 · 물음 지문으로 있고 채팅 답 후보가 없을 때. 남은 기록 정산(settleRest)이 그 카드에 후보를 적었거나(미룬
// 「응」) 골라 닫았으면 · 다시 물었으면 · 스냅숏을 못 읽었으면(now 가 nil) · 열린 물음 상한에 잘려 안 보이면 닫지 않는다(안 보임 ≠ 없음 -
// 열린 채 남을 뿐이다). 그리고 대체하는 새 카드 by 가 같은 스냅숏의 열린 물음에 보이고 그 물은 차례가 c 의 물은 차례보다 **뒤**일 때만이다
// (물은 차례는 원장의 진입 기록 id - 묻은 차례 순서다): 늦게 돈 옛 호출의 자식(앞서 연 카드의 정산 · 결과 모름 재시도)이 더 새로 물은 카드를
// 닫는 역순을 막는다. 새 카드가 안 보이면(상한 · 그새 닫힘) 순서를 모르니 닫지 않는다. 순수 함수다.
func stillSuperseded(now *service.NoticeAsks, c service.AskCard, by string) bool {
	if now == nil {
		return false
	}
	newer := slices.ContainsFunc(now.Open, func(n service.AskCard) bool {
		return n.Project == c.Project && n.Item == by && n.AskedTurn > c.AskedTurn
	})
	return newer && slices.ContainsFunc(now.Open, func(n service.AskCard) bool {
		return n.Project == c.Project && n.Item == c.Item && n.AskedTurn == c.AskedTurn && n.AskedMark == c.AskedMark &&
			n.AskHash == c.AskHash && n.Candidate == ""
	})
}

// supersedeAsks 는 모은 앞 카드(sup)를 닫는다 - 제시 기록 · 남은 기록 정산 **뒤에** 부른다(best-effort). 같은 대화가 글자 그대로 다시
// 물었으면 사람이 볼 물음은 새 카드 하나다 - 앞 카드가 열린 채 남으면 응답마다 새 카드가 쌓인다. 닫기는 기존 동사(finish dropped)이고,
// 스냅숏의 물은 차례 · 세대를 조건(expect_turn · expect_mark)으로 싣는다 - 그 사이 넘겼거나 옮겼으면 서버가 거절하고, 사람이 보드에서
// 골랐거나 앞서 정산한 채팅 답이 그 카드에 고르기 · 후보로 닿았으면 답 있는 물음 카드의 폐기 거절(서버 refuseDroppingAnsweredAsk - 409
// already_chosen)이 막는다(쓰기 0). 닫기 전에 스냅숏을 한 번 더 읽어(남은 기록 정산 뒤) 그 사이 후보 · 고르기 · 다시 묻기를 본 카드와 못 읽은
// 스냅숏은 보내지도 않는다(stillSuperseded - 정산이 실패해 서버에 닿지 않은 답은 어느 쪽도 못 막는다: 앞 카드는 닫히고 그 답은 늦게 닿아
// item_closed 로 접힌다). 대체된 카드로 늦게 온 채팅 답은 서버가 고름 없이 닫힌 카드로 거절한다(item_closed → stale). 실패는 로그만 남긴다(앞
// 카드가 열린 채 남을 뿐, 제시는 새 카드뿐이다 - 두 일이 같은 앞 카드를 모았으면 두 번째 닫기는 서버가 거절한다).
func (s *settler) supersedeAsks(ctx context.Context, cc string, sup stopSupersede) {
	if len(sup.cards) == 0 || ctx.Err() != nil {
		return
	}
	now := s.askSnapshot(ctx, cc) // 남은 기록 정산 뒤의 스냅숏 - 그 정산이 앞 카드에 적은 후보 · 고르기를 본다
	for _, x := range sup.cards {
		if ctx.Err() != nil {
			return
		}
		c := x.card
		if sup.keep[c.Item] { // 모은 뒤에 이 자식의 다른 결정이 제 카드로 쓴 id(재생한 형제)
			continue
		}
		if !stillSuperseded(now, c, x.by) {
			s.a.log.Info("settle: 대체할 앞 카드가 그새 답을 받았거나 안 보여 닫지 않는다", "event", "chat.ask.superseded", "shape", "kept")
			continue
		}
		_, err := s.a.cli.Write(ctx, "finish", "/api/v1/items/"+urlPath(c.Item)+"/finish", finishReq{Project: c.Project, SessionID: sup.session,
			SessionCC: cc, Outcome: "dropped", Title: "다시 물은 질문으로 대체",
			Body:        "같은 대화가 같은 물음을 다시 물어 " + x.by + " 로 대체했다 - 답은 새 카드에서 받는다.",
			CloseReason: "superseded by " + x.by, ExpectTurn: c.AskedTurn, ExpectMark: c.AskedMark})
		if err != nil {
			s.a.log.Warn("settle: 대체된 결정 꼴 카드를 못 닫았다", "reason", diagCode(apiCode(err)))
			continue
		}
		s.a.log.Info("settle: 대체된 결정 꼴 카드를 닫았다", "event", "chat.ask.superseded")
	}
}

// apiCode 는 오류의 서버 코드다(없으면 빈 글).
func apiCode(err error) string {
	var ae *APIError
	if errors.As(err, &ae) {
		return ae.Code
	}
	return ""
}

// fillPresented 는 제시 기록 p-<seq> 에 카드를 채운다: 이 대화 몫 물음(지금 notices asks - 열린 물음 · 대기열 인수 후보) 가운데, 이 응답의
// 결정이 연(또는 기존으로 본) 카드는 그 결정의 보기 지문과 지금 지문이 같을 때만, 응답 글에 적힌 카드 id(refs)는 그대로 - 그 차례 · 세대 ·
// 보기 지문과 함께, 물음을 읽은 때(FilledAt)와 함께. 결정을 다 끝냈으면(done) 연결 끝(Linked - 기다리던 답이 이 카드로 정산된다, 찾은
// 카드가 0 장이어도). 물음을 못 읽으면 그대로 둔다(연결 전 - presentWaitMax 뒤 카드 0, 안전 쪽).
func (s *settler) fillPresented(ctx context.Context, d *privDir, cc, seq string, refs []string, opened map[string]string, done bool) {
	asks := &service.NoticeAsks{}
	if len(refs) > 0 || len(opened) > 0 {
		if asks = s.askSnapshot(ctx, cc); asks == nil {
			return
		}
	}
	readAt := s.now().UTC()
	var cards []judge.PresentedCard
	seen := map[string]bool{}
	for _, list := range [][]service.AskCard{asks.Open, asks.QueueTakeable} {
		for _, c := range list {
			key := c.Project + "\x00" + c.Item
			want, mine := opened[c.Item]
			if seen[key] || mine && c.OptsHash != want || !mine && !slices.Contains(refs, c.Item) {
				continue
			}
			seen[key] = true
			cards = append(cards, judge.PresentedCard{Project: c.Project, Item: c.Item, AskedTurn: c.AskedTurn, AskedMark: c.AskedMark, OptsHash: c.OptsHash})
		}
	}
	if len(cards) == 0 && !done {
		return
	}
	_ = withDirLock(d, turnLockWait, func() error {
		var p turnPresented
		if err := readTurnJSON(d, "p-"+seq+".json", &p); err != nil || p.Seq != seq {
			return err
		}
		p.Cards, p.Linked = cards, done
		if len(cards) > 0 {
			p.FilledAt = readAt
		}
		return writePresented(d, p)
	})
}
