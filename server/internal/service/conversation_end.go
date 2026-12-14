package service

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/store"
)

// 대화의 끝 보고(POST /api/v1/conversations/ended) - 기기가 본 그 방문의 끝(종료 훅 · 하네스 프로세스 사라짐)을 원장에 적는다(DESIGN 「끝은
// 표시다」). 표시 · 계측 전용이다: 방문을 닫지 않고, 선점을 풀지 않고, 넘겨받을 자격을 만들지 않는다.
//
// ★ 기기 토큰 주체만이다(공용 토큰 · 무인증 · 화면은 403 - 쓰기 0). 기계는 토큰에서만 온다. 창은 그 기계의 창 행을 증표로 증명해야 하고, 방문은
//   그 창 · 그 대화의 것이어야 한다 - 아니면 404 conversation_unknown(없음과 남의 것을 가르지 않는다, 쓰기 0).
// ★ 아웃박스에 안 넣는다(클라이언트 몫) - 늦게 재생된 끝이 살아 있는 대화를 끝으로 보이지 않게 원장은 그 대화의 최신 방문에만 표지를 적고, 그
//   밖은 stale 계측만 남긴다. 같은 (기계, 방문, 갈래)는 한 행이다(재시도가 안전하다).

// 끝 보고 거절 코드다.
const (
	CodeConversationEndBad       = "bad_conversation_end"
	CodeConversationEndForbidden = "conversation_end_forbidden"
	CodeConversationUnknown      = "conversation_unknown"
)

// ConversationEndInput 은 끝 보고 하나다. Window · WindowCred 는 그 창의 식별 · 증표(기기 신고값 - 원장의 지문과 맞댄다), Visit 은 그 창의 증표
// 파일에 적힌 그 대화의 방문 순번(0 이면 없음 - 계측만), How 는 끝 갈래(judge.EndReportHow), Reason 은 종료 사유(선택)다.
type ConversationEndInput struct {
	SessionCC  string
	Window     string
	WindowCred string
	Visit      int64
	How        string
	Reason     string
}

// ConversationEndResult 는 끝 보고의 응답이다(store.EndResult 와 같은 뜻).
type ConversationEndResult struct {
	Marked    bool `json:"marked"`
	Duplicate bool `json:"duplicate,omitempty"`
	Stale     bool `json:"stale,omitempty"`
	NoVisit   bool `json:"no_visit,omitempty"`
}

// ConversationEndError 는 끝 보고의 거절이다(400 꼴 · 403 주체 · 404 모름). 늘 쓰기 0 이다.
type ConversationEndError struct {
	Status                 int
	Code, Reason, Guidance string
}

func (e *ConversationEndError) Error() string { return "끝 보고 거절: " + e.Reason }

// checkConversationEnd 는 원장을 읽기 전에 잴 수 있는 꼴이다. 순수 함수다. 창 · 증표가 빠진 보고는 꼴 오류다(끝 보고는 증표를 가진 창만
// 보낸다 - 틀린 증표는 꼴이 맞으면 원장에서 404 다).
func checkConversationEnd(in ConversationEndInput) error {
	bad := func(reason string) error {
		return &ConversationEndError{Status: http.StatusBadRequest, Code: CodeConversationEndBad, Reason: reason,
			Guidance: "끝 보고는 대화(session_cc) · 창(window) · 증표(window_cred) · 갈래(how)를 싣는다 - 이 창의 증표 파일에서 읽은 값이다."}
	}
	switch {
	case strings.TrimSpace(in.SessionCC) == "" || in.SessionCC != strings.TrimSpace(in.SessionCC) || len(in.SessionCC) > 128:
		return bad("session_cc 가 비었거나 꼴이 틀렸다")
	case !judge.WindowIDShape.MatchString(in.Window):
		return bad("window 꼴이 틀렸다")
	case in.Visit < 0:
		return bad("visit 이 음수다")
	case !judge.EndReportHow(in.How):
		return bad("how 는 " + judge.EndSessionEnd + " · " + judge.EndProcessGone + " 가운데 하나다")
	case !judge.EndReasonOK(in.Reason):
		return bad("reason 이 64바이트를 넘거나 깨진 글 · 제어 문자를 담았다")
	}
	if k, ok := auth.KindOf(in.WindowCred); !ok || k != auth.WindowCred {
		return bad("window_cred 꼴이 틀렸다")
	}
	return nil
}

// ConversationEnded 는 끝 보고 하나를 적는다(쓰기 잠금 Tx 하나 - store.Tx.ReportEnd).
func (s *Service) ConversationEnded(ctx context.Context, in ConversationEndInput) (ConversationEndResult, error) {
	if principalOf(ctx).Kind != auth.KindDevice {
		return ConversationEndResult{}, &ConversationEndError{Status: http.StatusForbidden, Code: CodeConversationEndForbidden,
			Reason:   "끝 보고는 기기 토큰으로만 한다",
			Guidance: "fd login 으로 기기 토큰을 받은 기기의 훅 · fd agent 가 보낸다."}
	}
	if err := checkConversationEnd(in); err != nil {
		return ConversationEndResult{}, err
	}
	var out store.EndResult
	err := s.st.Tx(ctx, func(t *store.Tx) (err error) {
		out, err = t.ReportEnd(store.EndReport{CC: in.SessionCC, Window: store.LaunchWindow{Window: in.Window, Cred: in.WindowCred},
			Visit: in.Visit, How: in.How, Reason: in.Reason}, s.now())
		return err
	})
	if errors.Is(err, store.ErrConversationUnknown) {
		return ConversationEndResult{}, &ConversationEndError{Status: http.StatusNotFound, Code: CodeConversationUnknown,
			Reason:   store.ErrConversationUnknown.Error(),
			Guidance: "그 창이 이 기기에서 증명되지 않거나(증표 없음 · 폐기 · 다른 서버) 그 방문이 그 창 · 그 대화의 것이 아니다. 끝은 표시 전용이라 다시 보낼 것은 없다."}
	}
	if err != nil {
		return ConversationEndResult{}, err
	}
	return ConversationEndResult{Marked: out.Marked, Duplicate: out.Duplicate, Stale: out.Stale, NoVisit: out.NoVisit}, nil
}

// holderEndObs 는 쥔 대화의 끝 관측 계측이다(판정 재료가 아니다). End 는 그 대화의 최신 방문의 끝 갈래(judge.ConversationEnded - 없으면
// "none", 계측 읽기가 실패했으면 "unread"), AgeS 는 그 관측의 나이(초 - 시각을 모르면 -1), Successor 는 그 창에 넘겨받을 수 있는 다음 방문이
// 있었나(judge.WindowSuccessor - 못 읽었으면 unknown), ElsewhereOpen · ElsewhereSessionEnd 는 최신 방문 말고 열린 방문의 수와 그 가운데 종료
// 훅의 끝 표지가 있는 수다(반사실 판정 judge.TakeIfEndClosed 의 재료). Unread 는 계측 읽기가 실패했다는 것이다.
type holderEndObs struct {
	End                                string
	AgeS                               int64
	Successor                          string
	ElsewhereOpen, ElsewhereSessionEnd int
	Unread                             bool
}

// 끝 관측의 End 값 가운데 끝 갈래가 아닌 둘이다: 끝이 관측되지 않음 · 계측 읽기 실패.
const (
	holderEndNone   = "none"
	holderEndUnread = "unread"
)

// holderEndUnreadObs 는 계측 읽기가 실패한 관측이다(「없음」으로 접지 않는다 - 원장에 unread 로 남는다).
var holderEndUnreadObs = holderEndObs{End: holderEndUnread, AgeS: -1, Successor: judge.SuccessorUnknown, Unread: true}

// holderEndOf 는 카드 holder 의 대화의 끝 관측을 이 Tx 에서 읽는다(store.Tx.HolderEndFacts → judge 의 순수 함수 둘). 나이의 기준은 이 쓰기 잠금
// 안의 지금(s.now)이다 - 잠금을 기다리는 사이 적힌 끝이 음수 나이가 되지 않게.
//
// 계측은 업무를 바꾸지 않는다(D2). 읽기는 저장점에 가둔다(store.AsideValue): 그 읽기만 실패하면(드라이버 오류 · 문장 시한 · 버그) 관측은
// unread 이고 부른 쪽(사람 회수 · 넘겨받기 거절)은 그대로 간다 - 계측이 회수라는 탈출구를 500 으로 막지 않게. 저장점 정리 실패 · ctx 끝은
// 트랜잭션 전체의 오류라 err 로 올린다.
func (s *Service) holderEndOf(ctx context.Context, t *store.Tx, holder string) (holderEndObs, error) {
	f, axisErr, err := store.AsideValue(t, "끝 관측", func(sp *store.Tx) (store.HolderEndFacts, error) { return sp.HolderEndFacts(holder) })
	if err != nil {
		return holderEndObs{}, err
	}
	if axisErr != nil {
		s.log.WarnContext(ctx, "끝 계측을 못 읽었다 - unread 로 적고 업무는 그대로 간다", "holder", clip(holder, 64), "error", axisErr.Error())
		return holderEndUnreadObs, nil
	}
	obs := holderEndObs{End: holderEndNone, AgeS: -1, Successor: judge.WindowSuccessor(f.Successor),
		ElsewhereOpen: f.ElsewhereOpen, ElsewhereSessionEnd: f.ElsewhereSessionEnd}
	if e, ok := judge.ConversationEnded(f.Latest, f.LeftAt, f.Marks); ok {
		obs.End = e.How
		if !e.At.IsZero() {
			obs.AgeS = max(0, int64(s.now().Sub(e.At)/time.Second))
		}
	}
	return obs, nil
}

// endPayload 는 두 계측 사건(claim.reclaim · item.claim.fail{take})이 같이 싣는 끝 관측 칸이다: holder_end(평평한 문자열 하나 - 끝 갈래 · none ·
// unread)와 holder_end_age_s(나이를 알 때만 키가 있다).
func (o holderEndObs) endPayload(m map[string]any) {
	m["holder_end"] = o.End
	if o.AgeS >= 0 {
		m["holder_end_age_s"] = o.AgeS
	}
}

// reclaimPayload 는 사람 회수 시도 사건(claim.reclaim)의 계측 칸이다: endPayload 와 holder_window_successor(yes · no · unknown).
func (o holderEndObs) reclaimPayload() map[string]any {
	m := map[string]any{"holder_window_successor": o.Successor}
	o.endPayload(m)
	return m
}
