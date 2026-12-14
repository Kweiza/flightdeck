package service

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"sync"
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
// ★ 아웃박스에 안 넣는다(클라이언트 몫). 표지는 증명된 그 방문에 붙고, 그 방문이 그 대화의 최신 방문이 아니면(늦게 온 앞 방문의 끝) 사건에
//   stale 이 붙는다 - 표시는 최신 방문의 표지만 읽으므로 늦은 끝이 살아 있는 대화를 끝으로 보이지 못한다. 같은 (기계, 방문, 갈래)는 한
//   행이다(재시도가 안전하다).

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

// ConversationEndResult 는 끝 보고의 응답이다(store.EndResult 와 같은 뜻 - 성공 응답은 marked · duplicate · no_visit 가운데 하나가 늘 참이다,
// store.EndResult 의 계약. 클라이언트의 받음 판정이 그것에 기댄다).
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
	return endResultOf(out), nil
}

// endResultOf 는 원장의 끝 보고 결과를 응답 꼴로 옮긴다 - 칸마다 그대로다(원장의 계약 「성공이면 marked · duplicate · no_visit 가운데 하나가
// 참」이 응답까지 간다, TestEndResultCarriesEveryLedgerFlag). 순수 함수다.
func endResultOf(out store.EndResult) ConversationEndResult {
	return ConversationEndResult{Marked: out.Marked, Duplicate: out.Duplicate, Stale: out.Stale, NoVisit: out.NoVisit}
}

// holderEndObs 는 쥔 대화의 끝 관측 계측이다(판정 재료가 아니다). End 는 그 대화의 최신 방문의 끝 갈래(judge.EndViewOf - 관측이 없으면
// "none", 창 기록이 없거나 최신 방문이 창을 증명 못 했으면 "no_record", 계측 읽기가 실패했으면 "unread"), AgeS 는 그 관측의 나이(초 - 시각을 모르면 -1), Successor 는 그 창에 넘겨받을 수 있는 다음 방문이
// 있었나(judge.WindowSuccessor - 못 읽었으면 unknown), ElsewhereOpen · ElsewhereSessionEnd 는 최신 방문 말고 열린 방문의 수와 그 가운데 종료
// 훅의 끝 표지가 있는 수다(반사실 판정 judge.TakeIfEndClosed 의 재료). Unread 는 계측 읽기가 실패했다는 것이고, ErrClass 는 그 실패의 짧은
// 분류다(store.ReadFaultClass - SQLSTATE · conn · other).
type holderEndObs struct {
	End                                string
	At                                 time.Time // 끝 관측의 시각(모르면 영값 - 넘겨받기 거절의 표시 줄 judge.EndLine)
	AgeS                               int64
	Successor                          string
	ElsewhereOpen, ElsewhereSessionEnd int
	Unread                             bool
	ErrClass                           string
}

// holderEndUnread 는 계측 읽기가 axisErr 로 실패한 관측이다(「없음」으로 접지 않는다 - 원장에 unread 와 그 원인 분류로 남는다).
func holderEndUnread(axisErr error) holderEndObs {
	return holderEndObs{End: judge.EndUnread, AgeS: -1, Successor: judge.SuccessorUnknown, Unread: true, ErrClass: store.ReadFaultClass(axisErr)}
}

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
		return holderEndUnread(axisErr), nil
	}
	end := f.View()
	obs := holderEndObs{End: end.How, At: end.At, AgeS: -1, Successor: judge.WindowSuccessor(f.Successor),
		ElsewhereOpen: f.ElsewhereOpen, ElsewhereSessionEnd: f.ElsewhereSessionEnd}
	if !end.At.IsZero() {
		obs.AgeS = max(0, int64(s.now().Sub(end.At)/time.Second))
	}
	return obs, nil
}

// endPayload 는 두 계측 사건(claim.reclaim · item.claim.fail{take})이 같이 싣는 끝 관측 칸이다: holder_end(평평한 문자열 하나 - 끝 갈래 · none ·
// no_record · unread), holder_end_age_s(나이를 알 때만 키가 있다), holder_end_err(unread 일 때만 - 실패의 짧은 분류, 원인을 서버 로그 보존 기간에 기대지
// 않고 2주 질의에서 맞댄다).
func (o holderEndObs) endPayload(m map[string]any) {
	m["holder_end"] = o.End
	if o.AgeS >= 0 {
		m["holder_end_age_s"] = o.AgeS
	}
	if o.Unread {
		m["holder_end_err"] = o.ErrClass
	}
}

// reclaimPayload 는 사람 회수 시도 사건(claim.reclaim)의 계측 칸이다: endPayload 와 holder_window_successor(yes · no · unknown).
func (o holderEndObs) reclaimPayload() map[string]any {
	m := map[string]any{"holder_window_successor": o.Successor}
	o.endPayload(m)
	return m
}

// 쥔 대화의 끝 관측 표시(K7 - fd board · 선점 거절 · 사람 회수 화면). 표시 전용이다: 회수 · 넘겨받기 · 선점 판정은 이것을 안 읽고, 끝이
// 보여도 처방(명령)은 같다. 보는 주체의 범위(endSeesOf) 밖 카드는 방문 · 끝 표지를 읽지도 싣지도 않는다 - 칸이 없다.

// axisHolderEnd 는 끝 관측 표시의 파생 축이다(못 읽으면 칸이 통째로 없고 이 축이 실패로 남는다 - 「끝 보고 없음」이 아니다).
const axisHolderEnd = "holder-end"

// seesEnds 는 주체 p 가 끝 관측을 볼 수 있는 갈래(기기 토큰 · 화면 세션)인가다 - 아니면(공용 토큰 · 무인증 · 부트스트랩) 아무것도 읽지 않는다.
func seesEnds(p auth.Principal) bool { return p.Kind == auth.KindDevice || p.Kind == auth.KindWeb }

// reclaimReads 는 회수 판정(reclaimVerdict)이 읽는 원장 값이다 - 서버 소유자 계정 · 대상 세션의 계정(store.Tx 의 같은 이름 둘, 부르는 쪽의
// 스냅숏).
type reclaimReads interface {
	OwnerAccount() (string, error)
	SessionAccount(sessionID string) (string, error)
}

// endSeesOf 는 주체 p 가 카드를 쥔 대화의 끝 관측을 볼 수 있나의 판정이다(nil 이면 아무 카드도 못 본다 - 읽지 않는다).
//
//   - 기기 토큰: 같은 계정 · 같은 기기(judge.EndViewer - 카드 행의 계정 · 기계). 에이전트의 자동 자격증명이라 최소 권한이고, 넘겨받기와 같은
//     축이다.
//   - 화면 세션: 그 카드를 회수할 수 있는 주체 - 회수 판정과 **한 함수**(reclaimVerdict: 대상 계정은 store.SessionAccount 의 규칙 - 세션 행의
//     계정, 비면 그 기기의 계정 - 이고 판정은 CanReclaim). 끝 관측이 쓰이는 곳은 사람의 회수 판단 하나라, 볼 수 있는 사람은 회수할 수 있는
//     사람과 같다 - 다른 계정의 선점을 회수할 수 있는 소유자 · 관리자가 그 회수 화면에서 끝을 못 보는 일이 없게. 「계정 · 기기를 넘는 같은
//     주인은 없다」는 소유 · 넘겨받기(권한)의 원칙이고 보기 범위는 회수 권한을 따른다. 범위는 요청 주체로 잰다(표시 전용 - 회수는 쓰기
//     Tx 안에서 다시 읽은 주체로 잰다).
func endSeesOf(p auth.Principal, r reclaimReads) func(judge.OwnerCard) (bool, error) {
	switch p.Kind {
	case auth.KindDevice:
		if p.AccountID == "" || p.MachineID == "" {
			return nil
		}
		v := judge.EndViewer{Account: p.AccountID, Machine: p.MachineID}
		return func(c judge.OwnerCard) (bool, error) { return v.Sees(c), nil }
	case auth.KindWeb:
		owner := sync.OnceValues(r.OwnerAccount) // 소유자 계정은 카드마다 같다 - 한 번 읽는다
		return func(c judge.OwnerCard) (bool, error) {
			v, err := reclaimVerdict(p, c.ID, owner, r.SessionAccount)
			return v.OK, err
		}
	}
	return nil
}

// holderEnds 는 카드 holders 가 쥔 대화의 끝 관측 칸이다(읽기 스냅숏 하나 - 쓰기 0). 요청 주체의 범위 안 카드만 키가 있고, 범위 밖 · 원장에
// 없는 카드는 키가 없다. 볼 수 있는 주체가 아니면 아무것도 안 읽는다(nil). 못 읽으면 nil 과 파생 실패 한 줄(axisHolderEnd)이다.
func (s *Service) holderEnds(ctx context.Context, holders []string, d *derive) map[string]judge.EndView {
	p := principalOf(ctx)
	if !seesEnds(p) || len(holders) == 0 {
		return nil
	}
	ids := slices.Clone(holders)
	slices.Sort(ids)
	ids = slices.Compact(ids)
	out := make(map[string]judge.EndView, len(ids))
	err := s.st.ReadSnapTx(ctx, func(t *store.Tx) error {
		sees := endSeesOf(p, t)
		if sees == nil {
			return nil
		}
		for _, id := range ids {
			seen, err := t.HolderEndSeen(id, sees)
			if err != nil {
				return err
			}
			if seen.Shown {
				out[id] = seen.View()
			}
		}
		return nil
	})
	if err != nil {
		d.fail(axisHolderEnd, err)
		return nil
	}
	return out
}

// heldEndOf 는 남의 선점 거절(claim_held)에 붙일 쥔 카드 holder 의 끝 관측 칸이다(표시 전용 - 거절 · 처방은 그대로). 이 쓰기 Tx 의 곁 읽기라
// 저장점에 가둔다(store.AsideValue): 그 읽기만 실패하면 EndUnread 이고 거절은 그대로 간다. 요청 주체의 범위 밖 카드면 nil 이다(방문을 안
// 읽는다). 저장점 정리 실패 · ctx 끝은 err 다.
func (s *Service) heldEndOf(ctx context.Context, t *store.Tx, holder string) (*judge.EndView, error) {
	p := principalOf(ctx)
	if !seesEnds(p) {
		return nil, nil
	}
	seen, axisErr, err := store.AsideValue(t, "끝 관측", func(sp *store.Tx) (store.HolderEndSeen, error) {
		sees := endSeesOf(p, sp)
		if sees == nil {
			return store.HolderEndSeen{}, nil
		}
		return sp.HolderEndSeen(holder, sees)
	})
	switch {
	case err != nil:
		return nil, err
	case axisErr != nil:
		s.log.WarnContext(ctx, "선점 거절의 끝 관측을 못 읽었다 - 거절은 그대로 간다", "holder", clip(holder, 64), "error", axisErr.Error())
		return &judge.EndView{How: judge.EndUnread}, nil
	case !seen.Shown:
		return nil, nil
	}
	e := seen.View()
	return &e, nil
}
