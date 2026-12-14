package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"os"
	"slices"
	"strings"

	"github.com/kweiza/flightdeck/internal/board"
	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/service"
)

// 대화 표지 올리기 - 훅이 대화 폴더에 남긴 로컬 표지 셋을 보드 세션 줄로 올리는 **길 하나**다(서버: POST /sessions/{id}/signals 의 표지
// kind, service.RecordSessionMark).
//   - 질문 표지(ask.json - Stop 의 예/아니오 · 산문 질문, 질문 도구 Pre 의 예/아니오 질문). 대화마다 하나라 다른 표지로 덮이면 새것을 올리고,
//     파일이 없어지면(다음 사람 출처 프롬프트가 지움 · Post 가 제 표지를 지움) 지움(cleared)을 올린다.
//   - 연결할 카드 미확인(u-<번호>.json - 정산 · 만료가 남긴 것). 번호마다 한 번.
//   - 사람 손 판정(마지막 접수의 human · human_via). 바뀔 때만 - 멱등 키에 그 접수 번호를 싣는다(예 → 아니오 → 예로 돌아온 판정이 첫 「예」
//     요청의 재생으로 삼켜져 서버에 「아니오」가 남지 않게).
//
// ★ 새 훅 경로를 두지 않는다: 표지를 쓰는 자리(markAsk · writeUnlinked · intakePrompt)는 로컬 파일만 쓰고, 올리기는 그 대화의 정산 자식
//   (UPS · Stop · 질문 도구 - runSettle)이 끝에 이 함수 하나로 한다. 훅은 올릴 것이 있을 때 자식을 띄울지만 잰다(marksPending).
// ★ 올린 상태는 marks-sent.json 하나다(표지 잠금 아래 읽고-보내고-쓰기). 보낸 뒤 상태를 못 쓰면 다음 자식이 다시 보낸다 - 같은 표지의 사건이
//   둘이어도 화면은 마지막 것 · 접수 번호로 겹침 없이 세므로 무해하다. 요청은 표지마다 고정 멱등 키라 결과 모름 뒤 재시도는 첫 응답을 받는다.
// ★ 같은 지문(endpointPrint)의 실행만 올린다 - FD_URL · FD_TOKEN 을 덮은 셸의 자식이 남의 표지를 다른 서버로 보내지 않게. 지문이 없는 옛 판
//   표지는 올리지 않는다.
// ★ 대기 턴 · 재진입 Stop 의 질문 표지는 올리지 않는다(markShown - 정밀도 · 재현 합격선 전, 계측만). 사람 손이 「예」가 아닌 대화의 표지도
//   올리지 않는다 - 카드와 같은 문턱이다(모름 · 아니오 대화의 질문은 사람이 볼 물음인지 모르고, 그 대화의 프롬프트는 출처를 못 가려 로컬
//   표지를 거두지 못하며 서버의 뒤 지시도 남지 않는다 - 올리면 보드에 끝없이 남는다). 그런 표지가 덮어쓴 동안은 서버의 앞 표지를 그대로
//   둔다(지우지도 않는다).
// ★ 자식은 자기 대화를 올린다(세션은 그 대화로 연다 - settler.openSession). 끝난 대화에 남은 「연결할 카드 미확인」 표지(만료 · 써졌는지
//   모름 - 다음 자식이 영영 안 올 수 있다)는 기기 훑기가 같은 함수(uploadMarks 의 late)로 그 표지에 적힌 기록의 세션 행으로 올린다(sweepMarks -
//   세션을 새로 열지 않는다. 질문 표지 · 사람 손 판정은 그 대화의 지금 상태라 훑기가 올리지 않는다). 표지에 세션 행이 없으면 훑기는 못 올린다.

// marksSentFile 은 올린 상태 파일이다(대화 폴더 - turnKeepAge 뒤 가지치기).
const marksSentFile = "marks-sent.json"

// marksLock 은 표지 올리기 잠금 이름이다(<이름>.lock).
const marksLock = "marks"

// marksUnlinkedMax 는 한 번에 올리는 미확인 표지 수다(나머지는 다음 자식).
const marksUnlinkedMax = 8

// marksSent 는 올린 상태다. Ask 는 올린 질문 표지의 번호(빈 글 = 올린 표지 없음 · 지움을 올렸다), Unlinked 는 올린 미확인 표지 번호,
// Human 은 올린 사람 손 판정(verdict/via)이다(접수 번호는 싣지 않는다 - 판정이 바뀔 때만 올린다).
type marksSent struct {
	V        int      `json:"v"`
	Ask      string   `json:"ask,omitempty"`
	Unlinked []string `json:"unlinked,omitempty"`
	Human    string   `json:"human,omitempty"`
}

// markWork 는 이번에 올릴 것이다.
type markWork struct {
	ask      *askMark
	clear    bool
	unlinked []unlinkedMark
	human    string // verdict/via
	humanSeq string // 그 판정을 낸 접수 번호(멱등 키)
}

func (w markWork) empty() bool {
	return w.ask == nil && !w.clear && len(w.unlinked) == 0 && w.human == ""
}

// markShown 은 질문 표지를 보드에 올리는가다: 사람 손이 「예」인 대화의 보통 턴 Stop 과 질문 도구의 표지만(대기 턴 · 재진입 · 모름 · 아니오는
// 계측만).
func markShown(m askMark) bool {
	return (m.Turn == stopTurnNormal || m.Turn == askqTurn) && m.Human == judge.HumanYes
}

// markOrder 는 서버에 싣는 질문 표지의 순번이다(board.ConversationOf 가 뒤 지시의 접수 순번과 맞대 답이 왔나를 잰다): 번호가 접수 번호 꼴이면
// 그 시각 몫, 아니면(질문 도구 표지 - 번호 자리가 tool_use_id) 표지를 남긴 때의 나노초다. 둘 다 이 기기 시계의 나노초라 지시의 순번과 같은
// 축이다. 둘 다 없으면 0(서버가 사건 번호로 잰다).
func markOrder(m askMark) int64 {
	if n := turnSeqNum(m.Seq); n > 0 {
		return n
	}
	if n := m.At.UnixNano(); !m.At.IsZero() && n > 0 {
		return n
	}
	return 0
}

// humanKey 는 사람 손 판정의 올린 상태 열쇠다.
func humanKey(v judge.HumanVerdict, via string) string { return string(v) + "/" + via }

// readMarksSent 는 올린 상태다. 없으면 빈 상태, 못 읽으면(망가짐) 빈 상태다 - 다시 올린다(중복은 무해하다).
func readMarksSent(d *privDir) marksSent {
	var st marksSent
	if err := readTurnJSON(d, marksSentFile, &st); err != nil {
		return marksSent{}
	}
	return st
}

// planMarks 는 대화 폴더 d 의 로컬 표지와 올린 상태 st 를 맞대 올릴 것을 짓는다(지문 endpoint 의 표지만). late 면 기기 훑기의 몫이다: 세션 행이
// 적힌 미확인 표지만(질문 표지 · 사람 손 판정은 빼고). 로컬 파일만 읽는다.
func planMarks(d *privDir, st marksSent, endpoint string, late bool) markWork {
	var w markWork
	var m askMark
	switch err := readTurnJSON(d, askMarkFile, &m); {
	case late:
	case errors.Is(err, os.ErrNotExist):
		w.clear = st.Ask != ""
	case err == nil && m.Endpoint == endpoint && markShown(m) && m.Seq != "" && m.Seq != st.Ask:
		w.ask = &m
	}
	if names, err := d.names(); err == nil {
		for _, n := range names {
			seq, ok := strings.CutPrefix(n, unlinkedPrefix)
			if seq, ok = strings.CutSuffix(seq, ".json"); !ok || !turnSeqShape(seq) || slices.Contains(st.Unlinked, seq) {
				continue
			}
			var u unlinkedMark
			if readTurnJSON(d, n, &u) == nil && u.Seq == seq && u.Endpoint == endpoint && (!late || u.Session != "") &&
				len(w.unlinked) < marksUnlinkedMax {
				w.unlinked = append(w.unlinked, u)
			}
		}
	}
	if late {
		return w
	}
	if rec, ok := lastIntake(d); ok && rec.Endpoint == endpoint && rec.HumanVia != "" && rec.Human != "" {
		if k := humanKey(rec.Human, rec.HumanVia); k != st.Human {
			w.human, w.humanSeq = k, rec.Seq
		}
	}
	return w
}

// marksPending 는 훅이 자식을 띄울 까닭이 되는 올릴 표지가 있나다(아는 서버 표지가 session_marks 일 때만 - 옛 서버면 자식을 늘리지 않는다).
func marksPending(d *privDir, caps chatCaps, capsOK bool, endpoint string) bool {
	return capsOK && caps.SessionMarks && !planMarks(d, readMarksSent(d), endpoint, false).empty()
}

// lateMarksPending 는 기기 훑기가 대화 폴더 d 에서 올릴 미확인 표지(세션 행이 적힌 것)가 있나다(지문 endpoint 의 것만 - 로컬 파일만 읽는다).
func lateMarksPending(d *privDir, endpoint string) bool {
	return !planMarks(d, readMarksSent(d), endpoint, true).empty()
}

// markBody 는 표지 요청의 몸이다(api 의 signalRequest · markRequest 와 같은 칸 이름 - 이음매 시험이 잠근다).
type markBody struct {
	Kind string    `json:"kind"`
	Mark markField `json:"mark"`
}

type markField struct {
	CC      string `json:"cc"`
	Seq     int64  `json:"seq,omitempty"`
	Shape   string `json:"shape,omitempty"`
	Head    string `json:"text,omitempty"`
	Why     string `json:"why,omitempty"`
	Verdict string `json:"verdict,omitempty"`
	Via     string `json:"basis,omitempty"`
}

// 표지 요청의 결과 갈래다.
const (
	markSent  = iota // 적혔다(또는 이미 적힌 것의 재생)
	markDrop         // 다시 보내도 안 적힌다(꼴 거절 · 그 대화가 세션 행을 떠남 · 세션 행 없음 · 남의 기기 행 · 이미 다른 행에 적힘) - 올린 것으로 친다
	markRetry        // 결과 모름 · 서버 실패 - 다음 자식이 다시
	markStop         // 서버에 표지 경로가 없다(옛 판으로 내림) - 이번 실행은 그만
)

// reportMarks 는 대화 폴더 d(대화 cc - 이 자식의 대화)의 로컬 표지를 올린다(uploadMarks).
func (s *settler) reportMarks(ctx context.Context, d *privDir, cc string) {
	s.uploadMarks(ctx, d, cc, false)
}

// sweepMarks 는 기기 훑기의 몫이다: 대화 폴더 d(대화 cc - 이 자식의 대화가 아닌 것)에 남은 미확인 표지를 그 표지의 세션 행으로 올린다
// (uploadMarks 의 late). 이 자식의 대화는 끝의 reportMarks 가 한다. 표지 요청을 하나라도 보냈으면 참이다(훑기 예산에 든다).
func (s *settler) sweepMarks(ctx context.Context, d *privDir, cc string) bool {
	if cc == s.own {
		return false
	}
	return s.uploadMarks(ctx, d, cc, true)
}

// uploadMarks 는 대화 폴더 d(대화 cc)의 로컬 표지를 올리는 길 하나다(머리의 ★). late 가 아니면 이 자식의 대화다: 세션 행을 그 대화로 열고 표지
// 셋을 다 올린다. late 면 기기 훑기다: 세션을 열지 않고 미확인 표지마다 그 표지에 적힌 세션 행으로 올린다(planMarks 의 late). 서버 표지가
// 없거나, 잠금을 남이 쥐었거나, 올릴 것이 없으면 아무것도 안 한다. 표지 요청을 하나라도 보냈으면 참이다.
func (s *settler) uploadMarks(ctx context.Context, d *privDir, cc string, late bool) bool {
	if !s.caps.SessionMarks || ctx.Err() != nil {
		return false
	}
	l, ok := takeTurnLock(d, marksLock, s.now())
	if !ok {
		return false
	}
	defer l.release()
	st := readMarksSent(d)
	w := planMarks(d, st, s.endpoint, late)
	if w.empty() {
		return false
	}
	session := ""
	if !late {
		if session, ok = s.openSession(ctx, cc); !ok {
			return false
		}
	}
	save := func() bool {
		st.V = turnRecordV
		return l.held() && writeTurnJSON(d, marksSentFile, st) == nil
	}
	posted := false
	send := func(session, kind, ident string, f markField) bool {
		f.CC, posted = cc, true
		switch s.postMark(ctx, session, kind, ident, f) {
		case markSent, markDrop:
			return true
		}
		return false
	}
	switch {
	case w.ask != nil:
		if !send(session, service.MarkKindAsk, "ask-"+w.ask.Seq, markField{Seq: markOrder(*w.ask), Shape: string(w.ask.Shape), Head: w.ask.Head}) {
			return posted
		}
		st.Ask = w.ask.Seq
		if !save() {
			return posted
		}
	case w.clear:
		if !send(session, service.MarkKindAsk, "clear-"+st.Ask, markField{Shape: board.AskCleared}) {
			return posted
		}
		st.Ask = ""
		if !save() {
			return posted
		}
	}
	for _, u := range w.unlinked {
		to := session
		if late {
			to = u.Session
		}
		if !send(to, service.MarkKindUnlinked, "unlinked-"+u.Seq, markField{Seq: turnSeqNum(u.Seq), Head: u.Head, Why: u.Why}) {
			return posted
		}
		st.Unlinked = append(keepUnlinked(d, st.Unlinked), u.Seq)
		if !save() {
			return posted
		}
	}
	if w.human != "" {
		verdict, via, _ := strings.Cut(w.human, "/")
		if !send(session, service.MarkKindHuman, "human-"+w.humanSeq+"-"+w.human, markField{Verdict: verdict, Via: via}) {
			return posted
		}
		st.Human = w.human
		_ = save()
	}
	return posted
}

// keepUnlinked 는 올린 미확인 번호 가운데 표지 파일이 아직 있는 것이다(가지치기로 걷힌 번호를 상태에서 뺀다 - 상태가 끝없이 크지 않게).
func keepUnlinked(d *privDir, seqs []string) []string {
	out := seqs[:0:0]
	for _, seq := range seqs {
		if _, err := d.stat(unlinkedPrefix + seq + ".json"); err == nil {
			out = append(out, seq)
		}
	}
	return out
}

// postMark 는 표지 하나를 보낸다. 멱등 키는 (대화, 종류, 표지 이름)에서 짓는다 - 같은 표지의 재시도는 같은 키다. 세션 id 는 키에 넣지
// 않는다: 같은 표지가 세션 행 둘로 갈 수 있다(같은 대화가 다른 워크트리 · 기기에서 세션 행을 또 열었을 때 - 자식은 지금 대화로 연 행에,
// 기기 훑기는 표지에 적힌 행에 보낸다). 키가 같으면 먼저 닿은 행 하나에만 한 번 남고, 다른 행으로 간 같은 표지는 경로가 달라 409
// idempotency_conflict 로 거절된다 - 이미 적힌 표지라 버린다(markDrop). 같은 번호의 미확인 표지를 덮어쓴 뒤(까닭이 바뀜) 다시 보낸 것도 같다
// (먼저 적힌 것이 남는다).
func (s *settler) postMark(ctx context.Context, session, kind, ident string, f markField) int {
	sum := sha256.Sum256([]byte(f.CC + "\x00" + kind + "\x00" + ident))
	_, _, err := s.a.cli.doWith(ctx, http.MethodPost, "/api/v1/sessions/"+urlPath(session)+"/signals", markBody{Kind: kind, Mark: f},
		"fd-mark-"+hex.EncodeToString(sum[:])[:24], s.reporter())
	if err == nil {
		return markSent
	}
	var ae *APIError
	if !errors.As(err, &ae) {
		return markRetry
	}
	switch {
	case ae.Status == http.StatusBadRequest && ae.Code == service.CodeBadMark,
		ae.Status == http.StatusConflict && ae.Code == service.CodeCCChanged,
		ae.Status == http.StatusConflict && ae.Code == service.CodeIdempotencyConflict,
		// 세션 행이 없어졌거나(404 not_found) 이 기기 것이 아니다(403 session_not_yours) - 다시 보내도 안 적힌다. 기기 훑기는 표지에 적힌
		// 행으로만 보내므로 버리지 않으면 매 훑기가 같은 거절로 예산을 쓴다.
		ae.Status == http.StatusNotFound && ae.Code == "not_found",
		ae.Status == http.StatusForbidden && ae.Code == "session_not_yours":
		s.a.log.Info("settle: 대화 표지를 버렸다", "event", "session.mark", "shape", ae.Code)
		return markDrop
	case ae.Status == http.StatusNotFound && (ae.Code == judge.NoRouteCode || ae.Code == ""),
		ae.Status == http.StatusBadRequest && ae.Code == "refused":
		s.caps.SessionMarks = false // 표지를 모르는 서버(옛 판으로 내림) - 이번 실행은 더 안 보낸다
		return markStop
	}
	return markRetry
}
