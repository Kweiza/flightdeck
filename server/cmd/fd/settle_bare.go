package main

import (
	"context"
	"encoding/json"
	"net/url"
	"strings"
	"time"

	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/service"
)

// 보강 없는 기록의 귀속 - 접수(.in.json)만 있고 보강(.asks.json)이 없는 기록이다: UPS 가 접수 뒤 죽었거나(강제 종료) 서버가 끊겨 notices 를
// 못 읽었다. 사람이 그때 무엇을 봤는지(물음 스냅숏)가 없으므로 「새로 열린 카드에 맞추지 않는다」가 바닥이다.
//
// ★ 그 카드로 정산하는 길은 하나다: 원문이 카드 id 를 **지목**하고, 그 카드의 지금 물은 차례가 **접수 전에** 열려 있었다. 「접수 전」의 근거는
//   이 대화의 앞 기록이 **접수 시각 전에 읽은** 물음에 같은 차례 · 세대 · 보기 지문으로 그 카드가 있었다는 것이다(bareEvidence): 앞 보강
//   스냅숏(그 물음을 받은 때 ReadAt 이 접수 전)과 제시 기록(자식이 카드를 채울 때 물음을 읽은 때 FilledAt 이 접수 전 - 직전 응답에서 모델이
//   연 카드). 접수 번호가 작다는 것만으로는 근거가 아니다 - 같은 cc 의 UPS 둘이 겹치면 앞 접수의 보강이 뒤 접수보다 늦게 끝나 그 뒤에 열린
//   카드를 담는다. 받은 때를 적지 않은 옛 기록 · 늦게 지은 보강(아래)은 근거가 아니다. 판정은 같은 MatchChatAnswer 다 - 제시 기록 대신 id
//   지목이라 일반 지시어(번호 · 「추천」)는 확정이 아니다.
// ★ 그 밖(id 없음 · 차례가 그 뒤 열림 · 대화 증명이 지금 안 섬)은 「연결할 카드 미확인」(u-<seq>.json + 정산 결과 unlinked)이다. 답 꼴이 아닌
//   글(앞 스냅숏 · 제시 기록으로도 물음의 답이 될 수 없는 글 - 「고마워」)은 표지 없이 none 이다(서버가 끊긴 동안 친 모든 프롬프트가 표지가
//   되지 않게).
// ★ 「연결할 카드 미확인」은 로컬 표지(u-<번호>.json) + 계측 로그(chat.answer unlinked)이고, 그 대화의 정산 자식이 표지 파일을 그대로 보드
//   세션 줄로 올린다(session_marks.go 의 reportMarks - 질문 표지와 같은 길).

// unlinkedPrefix 는 「연결할 카드 미확인」 표지 파일 머리다(u-<접수 번호>.json - 대화 폴더, turnKeepAge 뒤 가지치기).
const unlinkedPrefix = "u-"

// 「연결할 카드 미확인」의 까닭이다.
const (
	unlinkedNoCard  = "no_card"      // 원문이 앞 스냅숏의 카드 id 를 지목하지 않았다
	unlinkedTurn    = "turn_changed" // 지목한 카드의 차례가 접수 뒤에 열렸거나 바뀌었다(앞 스냅숏과 다르다)
	unlinkedProof   = "for_cc"       // 그 대화의 증명이 지금 서지 않는다(세션 행이 다른 대화로 바뀜 등)
	unlinkedExpired = "expired"      // 미정산인 채 turnKeepAge 를 넘었다(expireRecord · askqExpire)
	unlinkedUnknown = "unknown"      // 질문 도구 답이 카드에 써졌는지 모른다(askqUnknown - 정해지는 즉시)
)

// enrichLateByID 는 보강 없는 기록에 정산자가 늦게 지은 보강의 표지다(turnEnrich.Late).
const enrichLateByID = "bare_id"

// unlinkedMark 는 「연결할 카드 미확인」 표지다. Head 는 가린 원문 60자(judge.QuoteSnippet), Why 는 까닭 코드다.
type unlinkedMark struct {
	V    int       `json:"v"`
	Seq  string    `json:"seq"`
	Why  string    `json:"why"`
	Head string    `json:"head"`
	At   time.Time `json:"at"`
	// Endpoint 는 그 접수의 서버 · 토큰 지문이다(turnIntake.Endpoint). 올리기(reportMarks)는 같은 지문의 실행만 한다.
	Endpoint string `json:"endpoint,omitempty"`
	// Session 은 그 기록의 세션 행 id 다(채팅 답은 그 기록 · 앞 기록의 보강, 질문 도구는 자식이 얻어 둔 행 - recordSession · askqState.Session).
	// 대화가 끝난 뒤 기기 훑기가 이 행으로 올린다(sweepMarks - 세션을 새로 열지 않는다). 없으면(옛 판 표지 · 보강 없는 대화) 훑기는 못 올린다 -
	// 그 대화의 다음 자식만 올린다(받아들인 비용).
	Session string `json:"session,omitempty"`
}

// writeUnlinked 는 기록 rec 의 「연결할 카드 미확인」 표지를 쓴다(같은 번호는 덮어쓴다 - 몇 번 불러도 하나).
func writeUnlinked(d *privDir, rec turnIntake, why string, now time.Time) error {
	return writeUnlinkedMark(d, rec.Seq, why, rec.Text, rec.Endpoint, recordSession(d, rec.Seq), now)
}

// recordSession 은 접수 seq 의 세션 행 id 다: 그 기록의 보강이 있으면 그 행, 없으면 앞 보강(priorEnrich)의 행, 둘 다 없으면 빈 글.
func recordSession(d *privDir, seq string) string {
	var en turnEnrich
	if readTurnJSON(d, seq+".asks.json", &en) == nil && en.Seq == seq && en.Session != "" {
		return en.Session
	}
	prior, _ := priorEnrich(d, seq)
	return prior.Session
}

// writeUnlinkedMark 는 번호 seq 의 「연결할 카드 미확인」 표지다(가린 글 text 의 앞 60자, 그 실행의 서버 · 토큰 지문 endpoint, 그 기록의 세션
// 행 session) - 채팅 답 기록(writeUnlinked)과 질문 도구 답(askqWriteUnlinked)의 한 자리다.
func writeUnlinkedMark(d *privDir, seq, why, text, endpoint, session string, now time.Time) error {
	return writeTurnJSON(d, unlinkedPrefix+seq+".json", unlinkedMark{V: turnRecordV, Seq: seq, Why: why,
		Head: judge.QuoteSnippet(text, judge.Span{}, judge.QuoteRunes), At: now.UTC(), Endpoint: endpoint, Session: session})
}

// settleBare 는 보강 없는 기록 rec 의 정산이다(잠금 안, 접수 뒤 sweepAge 지남). 빈 결과면 이번에 정하지 않았다(결과 모름 - 다음 정산자).
func (s *settler) settleBare(ctx context.Context, d *privDir, rec turnIntake, l *turnLock) turnSettled {
	switch {
	case rec.NoText || rec.Origin != judge.OriginHuman:
		return turnSettled{Result: settledNone, Why: "bare_origin"} // 하네스 · 모르는 출처는 답이 아니다
	case turnOff(d, "chat", s.now()):
		return turnSettled{Result: settledOff}
	case !s.caps.chat():
		return turnSettled{Result: settledNoCap}
	}
	prompt := rec.chatPrompt(nil)
	prior, havePrior := priorEnrich(d, rec.Seq)
	why := unlinkedNoCard
	if named := namedCards(rec.Text, bareEvidence(d, rec)); havePrior && len(named) > 0 {
		en, verdict := s.bareByID(ctx, d, rec, prompt, prior, named)
		switch {
		case en != nil:
			return s.decide(ctx, d, rec, *en, l)
		case verdict == "":
			return s.countTry(d, rec.Seq, l) // 물음을 못 읽음 · 늦은 보강을 못 씀(결과 모름) - 시도 수에 넣고 다음 정산자(상한이면 unknown)
		case verdict == settledNone:
			return turnSettled{Result: settledNone, Why: "bare_named"}
		}
		why = verdict
	}
	if why == unlinkedNoCard && !bareAnswerShaped(d, rec, s.now()) {
		return turnSettled{Result: settledNone, Why: "bare_none"}
	}
	if err := writeUnlinked(d, rec, why, s.now()); err != nil {
		return turnSettled{} // 표지를 못 쓰면 닫지 않는다(다음에 다시)
	}
	return turnSettled{Result: settledUnlinked, Why: why}
}

// bareByID 는 카드 id 를 지목한 보강 없는 기록을 그 카드로 잇는다: 지금 이 대화 몫 물음을 다시 읽어(asksFor) 판정하고, 판정한 카드가 모두 앞
// 스냅숏에 같은 차례 · 세대 · 보기 지문으로 있었을 때만(접수 전에 열린 차례) 늦은 보강을 쓴다(O_EXCL - 그 사이 보강이 섰으면 다음 정산이
// 그것을 쓴다). 늦은 보강을 돌려주거나, 아니면 판정(빈 글 = 결과 모름 · none · unlinked 까닭)을 돌려준다.
func (s *settler) bareByID(ctx context.Context, d *privDir, rec turnIntake, prompt judge.ChatPrompt, prior turnEnrich,
	named []service.AskCard) (*turnEnrich, string) {
	cur := s.asksFor(ctx, prior.Session, rec.CC, named[0].Project)
	switch {
	case cur == nil:
		return nil, ""
	case cur.ForCC != service.AsksForCCOK:
		return nil, unlinkedProof
	}
	m := judge.MatchChatAnswer(prompt, service.ChatAsksOf(cur), judge.Presented{})
	if len(actsOf(m)) == 0 {
		return nil, settledNone // 지목했지만 답이 아니다(「q1 설명 더」) - 표지 없이 닫는다
	}
	for _, t := range m.Targets {
		if !openedBefore(t, named) {
			return nil, unlinkedTurn
		}
	}
	en := turnEnrich{V: turnRecordV, Seq: rec.Seq, Session: prior.Session, SessionCC: rec.CC, Asks: cur, Match: m, Chat: true, Late: enrichLateByID}
	buf, err := json.Marshal(en)
	if err != nil || d.writeExclusive(rec.Seq+".asks.json", buf) != nil {
		return nil, ""
	}
	return &en, ""
}

// openedBefore 는 판정 대상 t(지금 읽은 값)의 카드가 접수 전 근거 named(bareEvidence 가운데 지목된 것)에 같은 차례 · 세대 · 보기 지문으로
// 있었나다 - 그 차례가 접수 전에 열려 있었다는 근거다.
func openedBefore(t judge.ChatTarget, named []service.AskCard) bool {
	for _, c := range named {
		if c.Project == t.Project && c.Item == t.Item && c.AskedTurn == t.AskedTurn && c.AskedMark == t.AskedMark && c.OptsHash == t.OptsHash {
			return true
		}
	}
	return false
}

// priorEnrich 는 접수 seq 앞의 마지막 보강 가운데 이 대화 몫 물음이 증명과 함께 실린 것이다(정산자가 늦게 지은 보강은 빼고). 정산자가 물음을
// 다시 읽을 대화 좌표(세션 행)의 출처다 - 「접수 전에 열린 차례」의 근거는 bareEvidence 다. 최근 turnKeepSettled 개까지만 본다.
func priorEnrich(d *privDir, seq string) (turnEnrich, bool) {
	var out turnEnrich
	ok := false
	eachPriorEnrich(d, seq, func(en turnEnrich) bool {
		out, ok = en, true
		return false
	})
	return out, ok
}

// eachPriorEnrich 는 접수 seq 앞의 보강(정산자가 늦게 지은 것 빼고, 이 대화 몫 물음이 증명과 함께 실린 것)을 늦은 것부터 f 에 넘긴다(f 가
// 거짓이면 멈춘다). 최근 turnKeepSettled 개의 접수까지만 본다.
func eachPriorEnrich(d *privDir, seq string, f func(turnEnrich) bool) {
	seqs, err := turnSeqs(d)
	if err != nil {
		return
	}
	looked := 0
	for i := len(seqs) - 1; i >= 0 && looked < turnKeepSettled; i-- {
		if seqs[i] >= seq {
			continue
		}
		looked++
		var en turnEnrich
		if readTurnJSON(d, seqs[i]+".asks.json", &en) == nil && en.Seq == seqs[i] && en.Late == "" && en.Session != "" &&
			en.Asks != nil && en.Asks.ForCC == service.AsksForCCOK && !f(en) {
			return
		}
	}
}

// bareEvidence 는 접수 rec 의 「접수 전에 열려 있던 차례」 근거다: 앞 보강 가운데 그 물음을 받은 때(ReadAt)가 접수 시각 전인 것의 열린
// 물음 · 대기열 인수 후보, 그리고 앞 제시 기록 가운데 자식이 카드를 채울 때 물음을 읽은 때(FilledAt)가 접수 시각 전인 것의 카드. 받은 때가
// 없는(옛 판) 기록은 근거가 아니다.
func bareEvidence(d *privDir, rec turnIntake) []service.AskCard {
	var out []service.AskCard
	eachPriorEnrich(d, rec.Seq, func(en turnEnrich) bool {
		if !en.ReadAt.IsZero() && en.ReadAt.Before(rec.At) {
			out = append(append(out, en.Asks.Open...), en.Asks.QueueTakeable...)
		}
		return true
	})
	names, err := d.names()
	if err != nil {
		return out
	}
	for _, n := range names {
		s, ok := strings.CutPrefix(n, "p-")
		if s, ok = strings.CutSuffix(s, ".json"); !ok || !turnSeqShape(s) || s >= rec.Seq {
			continue
		}
		var p turnPresented
		if readTurnJSON(d, n, &p) != nil || p.Seq != s || p.FilledAt.IsZero() || !p.FilledAt.Before(rec.At) {
			continue
		}
		for _, c := range p.Cards {
			out = append(out, service.AskCard{Project: c.Project, Item: c.Item, AskedTurn: c.AskedTurn, AskedMark: c.AskedMark, OptsHash: c.OptsHash})
		}
	}
	return out
}

// namedCards 는 원문 text 가 글자 그대로 지목한 근거 카드(bareEvidence)다. 순수 함수다.
func namedCards(text string, evidence []service.AskCard) []service.AskCard {
	known := map[string]bool{}
	for _, c := range evidence {
		known[c.Item] = true
	}
	refs := map[string]bool{}
	for _, r := range refsIn(text, known) {
		refs[r] = known[r]
	}
	var out []service.AskCard
	for _, c := range evidence {
		if refs[c.Item] {
			out = append(out, c)
		}
	}
	return out
}

// askIDs 는 물음 스냅숏의 카드 id(열린 물음 · 대기열 인수 후보)다(nil 이면 빈 집합). 순수 함수다.
func askIDs(asks *service.NoticeAsks) map[string]bool {
	out := map[string]bool{}
	if asks == nil {
		return out
	}
	for _, list := range [][]service.AskCard{asks.Open, asks.QueueTakeable} {
		for _, c := range list {
			out[c.Item] = true
		}
	}
	return out
}

// bareAnswerShaped 는 카드를 못 정한 보강 없는 글이 물음의 답일 수 있었나다(「연결할 카드 미확인」 표지를 세울지 - 보강 없는 기록의 귀속과
// 7일 넘은 미정산의 닫기가 이 한 판정을 쓴다): 앞 보강 스냅숏(없으면 빈 것)과 그 창의 직전 제시 기록으로 판정해 답 꼴(none · defer 가
// 아님)이다. 직전 응답이 카드를 내놓았어도 답 꼴이 아닌 글(「고마워」)은 아니다.
func bareAnswerShaped(d *privDir, rec turnIntake, now time.Time) bool {
	if rec.NoText || rec.Origin != judge.OriginHuman {
		return false
	}
	prior, _ := priorEnrich(d, rec.Seq)
	m := judge.MatchChatAnswer(rec.chatPrompt(nil), service.ChatAsksOf(prior.Asks), presentedFor(d, rec.Seq, rec.Window, now).pr)
	return m.Kind != judge.MatchNone && m.Kind != judge.MatchDefer
}

// asksFor 는 대화 (session, cc) 몫 물음을 지금 원장에서 읽는다(캐시 아님). 못 읽었거나 몫을 모르면(옛 서버 · 하위 기한) nil 이다.
func (s *settler) asksFor(ctx context.Context, session, cc, project string) *service.NoticeAsks {
	if session == "" || project == "" {
		return nil
	}
	raw, err := s.a.cli.ReadFresh(ctx, "/api/v1/notices?project="+url.QueryEscape(project)+"&limit=1&session="+url.QueryEscape(session)+
		"&session_cc="+url.QueryEscape(cc))
	if err != nil {
		return nil
	}
	v, err := decodeNotices(raw, true)
	if err != nil || v.Asks == nil || v.Asks.Unknown || v.Asks.ForCC == service.AsksForCCUnknown {
		return nil
	}
	return v.Asks
}
