package main

import (
	"context"
	"encoding/json"
	"net/url"
	"time"

	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/service"
)

// 보강 없는 기록의 귀속 - 접수(.in.json)만 있고 보강(.asks.json)이 없는 기록이다: UPS 가 접수 뒤 죽었거나(강제 종료) 서버가 끊겨 notices 를
// 못 읽었다. 사람이 그때 무엇을 봤는지(물음 스냅숏)가 없으므로 「새로 열린 카드에 맞추지 않는다」가 바닥이다.
//
// ★ 그 카드로 정산하는 길은 하나다: 원문이 카드 id 를 **지목**하고, 그 카드의 지금 물은 차례가 **접수 전에** 열려 있었다. 「접수 전」의 근거는
//   이 대화의 앞 보강 스냅숏(접수 전에 읽은 notices)에 같은 차례 · 세대 · 보기 지문으로 그 카드가 있었다는 것이다(시각이 아니라 기록으로 -
//   차례 id 는 시각이 아니다). 늦게 지은 보강(아래)은 다음 기록의 근거가 아니다(접수 뒤에 읽었다). 판정은 같은 MatchChatAnswer 다 - 제시 기록
//   대신 id 지목이라 일반 지시어(번호 · 「추천」)는 확정이 아니다.
// ★ 그 밖(id 없음 · 차례가 그 뒤 열림 · 대화 증명이 지금 안 섬)은 「연결할 카드 미확인」(u-<seq>.json + 정산 결과 unlinked)이다. 답 꼴이 아닌
//   글(앞 스냅숏 · 제시 기록으로도 물음의 답이 될 수 없는 글 - 「고마워」)은 표지 없이 none 이다(서버가 끊긴 동안 친 모든 프롬프트가 표지가
//   되지 않게).
// ★ 「연결할 카드 미확인」은 이 판(R3)에서 로컬 표지 + 계측 로그(chat.answer unlinked)다. 원장 와이어(세션 신호 kind unlinked)는 같은 길의
//   질문 표지(session.ask_mark)와 함께 보드 판(R4)이 낸다 - 표지 파일이 그 재료다.

// unlinkedPrefix 는 「연결할 카드 미확인」 표지 파일 머리다(u-<접수 번호>.json - 대화 폴더, turnKeepAge 뒤 가지치기).
const unlinkedPrefix = "u-"

// 「연결할 카드 미확인」의 까닭이다.
const (
	unlinkedNoCard  = "no_card"      // 원문이 앞 스냅숏의 카드 id 를 지목하지 않았다
	unlinkedTurn    = "turn_changed" // 지목한 카드의 차례가 접수 뒤에 열렸거나 바뀌었다(앞 스냅숏과 다르다)
	unlinkedProof   = "for_cc"       // 그 대화의 증명이 지금 서지 않는다(세션 행이 다른 대화로 바뀜 등)
	unlinkedExpired = "expired"      // 미정산인 채 turnKeepAge 를 넘었다(expireRecord)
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
}

// writeUnlinked 는 기록 rec 의 「연결할 카드 미확인」 표지를 쓴다(같은 번호는 덮어쓴다 - 몇 번 불러도 하나).
func writeUnlinked(d *privDir, rec turnIntake, why string, now time.Time) error {
	return writeTurnJSON(d, unlinkedPrefix+rec.Seq+".json", unlinkedMark{V: turnRecordV, Seq: rec.Seq, Why: why,
		Head: judge.QuoteSnippet(rec.Text, judge.Span{}, judge.QuoteRunes), At: now.UTC()})
}

// settleBare 는 보강 없는 기록 rec 의 정산이다(잠금 안, 접수 뒤 sweepAge 지남). 빈 결과면 이번에 정하지 않았다(결과 모름 - 다음 정산자).
func (s *settler) settleBare(ctx context.Context, d *privDir, rec turnIntake) turnSettled {
	switch {
	case rec.NoText || rec.Origin != judge.OriginHuman:
		return turnSettled{Result: settledNone, Why: "bare_origin"} // 하네스 · 모르는 출처는 답이 아니다
	case turnOff(d, "chat", s.now()):
		return turnSettled{Result: settledOff}
	case !s.caps.chat():
		return turnSettled{Result: settledNoCap}
	}
	prompt := judge.ChatPrompt{Text: rec.Text, Truncated: rec.Truncated, Origin: rec.Origin, Human: rec.Human, CC: rec.CC, Seq: rec.Seq}
	prior, havePrior := priorEnrich(d, rec.Seq)
	why := unlinkedNoCard
	if named := namedCards(rec.Text, prior.Asks); havePrior && len(named) > 0 {
		en, verdict := s.bareByID(ctx, d, rec, prompt, prior, named)
		switch {
		case en != nil:
			return s.decide(ctx, d, rec, *en)
		case verdict == "":
			return turnSettled{}
		case verdict == settledNone:
			return turnSettled{Result: settledNone, Why: "bare_named"}
		}
		why = verdict
	}
	if why == unlinkedNoCard && !answerShaped(d, prompt, prior.Asks) {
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

// openedBefore 는 판정 대상 t(지금 읽은 값)의 카드가 앞 스냅숏 named 에 같은 차례 · 세대 · 보기 지문으로 있었나다 - 그 차례가 접수 전에
// 열려 있었다는 근거다.
func openedBefore(t judge.ChatTarget, named []service.AskCard) bool {
	for _, c := range named {
		if c.Project == t.Project && c.Item == t.Item && c.AskedTurn == t.AskedTurn && c.AskedMark == t.AskedMark && c.OptsHash == t.OptsHash {
			return true
		}
	}
	return false
}

// priorEnrich 는 접수 seq 앞의 마지막 보강 가운데 이 대화 몫 물음이 증명과 함께 실린 것이다(정산자가 늦게 지은 보강은 빼고 - 그것은 그
// 다음 접수 뒤에 읽었을 수 있다). 최근 turnKeepSettled 개까지만 본다.
func priorEnrich(d *privDir, seq string) (turnEnrich, bool) {
	seqs, err := turnSeqs(d)
	if err != nil {
		return turnEnrich{}, false
	}
	looked := 0
	for i := len(seqs) - 1; i >= 0 && looked < turnKeepSettled; i-- {
		if seqs[i] >= seq {
			continue
		}
		looked++
		var en turnEnrich
		if readTurnJSON(d, seqs[i]+".asks.json", &en) == nil && en.Seq == seqs[i] && en.Late == "" && en.Session != "" &&
			en.Asks != nil && en.Asks.ForCC == service.AsksForCCOK {
			return en, true
		}
	}
	return turnEnrich{}, false
}

// namedCards 는 원문 text 가 글자 그대로 지목한 앞 스냅숏 asks 의 카드(열린 물음 · 대기열 인수 후보)다. 순수 함수다.
func namedCards(text string, asks *service.NoticeAsks) []service.AskCard {
	if asks == nil {
		return nil
	}
	known := askIDs(asks)
	refs := map[string]bool{}
	for _, r := range refsIn(text, known) {
		refs[r] = known[r]
	}
	var out []service.AskCard
	for _, list := range [][]service.AskCard{asks.Open, asks.QueueTakeable} {
		for _, c := range list {
			if refs[c.Item] {
				out = append(out, c)
			}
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

// answerShaped 는 카드를 못 정한 보강 없는 글이 물음의 답일 수 있었나다: 앞 스냅숏(없으면 빈 것)과 직전 제시 기록으로 판정해 답 꼴이거나,
// 직전 응답이 카드를 내놓았다(사람이 물음을 막 봤다). 둘 다 아니면 「연결할 카드 미확인」을 세우지 않는다.
func answerShaped(d *privDir, p judge.ChatPrompt, prior *service.NoticeAsks) bool {
	pr, _ := presentedFor(d, p.Seq)
	if len(pr.Cards) > 0 {
		return true
	}
	m := judge.MatchChatAnswer(p, service.ChatAsksOf(prior), pr)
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
