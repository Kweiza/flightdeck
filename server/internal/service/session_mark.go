package service

import (
	"context"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/kweiza/flightdeck/internal/board"
	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/store"
)

// 세션 카드의 대화 표지 쓰기(POST /api/v1/sessions/{id}/signals 의 kind ask_mark · unlinked · human). 훅이 로컬에 남긴 표지(질문 표지 ask.json ·
// 연결할 카드 미확인 u-<번호>.json · 마지막 접수의 사람 손 판정)를 정산 자식이 그대로 올리는 길 하나다(cmd/fd 의 reportMarks).
//
// ★ 관문은 신호와 같다(actOnSession - 그 기기 토큰의 세션). 쓰기 Tx 안에서 지금 주체(RequireActor - 그사이 기기 토큰 철회 · 교체, 계정
//   끄기면 401)와 다시 읽은 세션 행의 세션 몫 인가(sessionPermit - CanActOnSession)를 한 번 더 잰다 - 잠금 밖 관문과 쓰기 사이에 철회가
//   먼저 커밋되면 철회된 자격으로 표지가 남는다. 그 위에 표지의 대화(cc)가 세션 행의 **지금** cc 여야 한다 - 다르면 409 cc_changed 이고
//   쓰기 0 이다(그 대화는 이 세션 행을 떠났다 - /clear 뒤의 옛 표지가 새 대화에 붙지 않는다).
// ★ 신호 시각(session.beat · Beat)은 안 건드린다 - 표지는 활동이 아니다(정산 자식이 늦게 올려도 그 세션이 일한 것처럼 보이지 않게).
// ★ 글(head - 와이어 이름 text)은 받은 것을 그대로 두지 않고 answerQuote(가린 뒤 자름)로 다시 태운다. 꼴 거절은 모두 쓰기 전이다.

// 표지 kind(신호 요청의 kind 값)다.
const (
	MarkKindAsk      = "ask_mark"
	MarkKindUnlinked = "unlinked"
	MarkKindHuman    = "human"
)

// markEventKind 는 표지 kind 의 원장 사건 종류다.
var markEventKind = map[string]string{
	MarkKindAsk:      store.EventSessionAskMark,
	MarkKindUnlinked: store.EventSessionUnlinked,
	MarkKindHuman:    store.EventSessionHuman,
}

// IsMarkKind 는 신호 kind 가 대화 표지인가다(api 가 신호 갈래를 고른다).
func IsMarkKind(kind string) bool { _, ok := markEventKind[kind]; return ok }

// 표지 거절 코드다.
const (
	CodeBadMark   = "bad_mark"
	CodeCCChanged = "cc_changed"
)

// SessionMarkRefusedError 는 대화 표지 쓰기의 거절이다(꼴 400 · 대화 바뀜 409). 모두 아무것도 쓰기 전이다.
type SessionMarkRefusedError struct {
	Status                 int
	Code, Reason, Guidance string
}

func (e *SessionMarkRefusedError) Error() string { return "대화 표지 거절: " + e.Reason }

// SessionMarkInput 은 표지 하나다. CC 는 표지를 남긴 대화, Seq 는 그 대화의 접수 번호(질문 도구 표지 · 모르면 0). 질문 표지는 Shape(yesno ·
// prose · cleared) · Head, 미확인은 Head · Why, 사람 손은 Verdict · Via 를 싣는다.
type SessionMarkInput struct {
	Kind         string
	CC           string
	Seq          int64
	Shape        string
	Head         string
	Why          string
	Verdict, Via string
	// Reporter 는 이 표지를 보낸 실행의 대화다(요청 머리 api.ReporterCCHeader - 비면 모름). CC 와 같을 때만 떠난 뒤 쓰기로 센다
	// (noteReportedWrite - 기기 훑기가 끝난 대화의 표지를 대신 올린 것은 안 센다).
	Reporter string
}

// markWhy 는 미확인 까닭 코드의 꼴이다(cmd/fd 의 unlinked* 코드 - 서버는 꼴만 잰다).
var markWhy = regexp.MustCompile(`^[a-z_]{1,32}$`)

// markCC 는 대화 id 의 꼴이다(훅 payload 의 session_id - 글자 · 숫자 · 붙임표). 길이 상한은 세션 행 cc 의 상한 store.SessionCCMaxBytes 하나다
// (ASCII 라 글자 수가 곧 바이트 수다) - 표지는 그 세션 행의 지금 cc 와 맞대므로 행이 받는 cc 는 표지도 받는다.
var markCC = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,` + strconv.Itoa(store.SessionCCMaxBytes-1) + `}$`)

// humanVias 는 사람 손 판정 근거의 낱말이다(judge.HumanVia*).
var humanVias = []string{judge.HumanViaEnv, judge.HumanViaPrint, judge.HumanViaArgvAmbig, judge.HumanViaUnobserved, judge.HumanViaWrapper,
	judge.HumanViaLegacy}

// checkSessionMark 는 원장을 읽기 전에 잴 수 있는 표지의 꼴이다. 순수 함수다.
func checkSessionMark(in SessionMarkInput) error {
	bad := func(reason string) error {
		return &SessionMarkRefusedError{Status: http.StatusBadRequest, Code: CodeBadMark, Reason: reason,
			Guidance: "kind 는 ask_mark · unlinked · human 이고, mark 에 그 대화의 cc 와 그 종류의 칸을 싣는다."}
	}
	if !IsMarkKind(in.Kind) {
		return bad(fmt.Sprintf("모르는 표지 %q 다", clip(in.Kind, 32)))
	}
	if !markCC.MatchString(in.CC) || in.Seq < 0 || len(in.Head) > answerQuoteMaxBytes {
		return bad("대화(cc) 꼴 · 접수 번호 · 글 길이가 틀렸다")
	}
	switch in.Kind {
	case MarkKindAsk:
		switch in.Shape {
		case board.AskShapeYesNo, board.AskShapeProse:
		case board.AskCleared:
			if in.Head != "" {
				return bad("지움 표지는 글을 싣지 않는다")
			}
		default:
			return bad(fmt.Sprintf("모르는 질문 꼴 %q 다(yesno · prose · cleared)", clip(in.Shape, 16)))
		}
		if in.Why != "" || in.Verdict != "" || in.Via != "" {
			return bad("질문 표지는 shape · head 만 싣는다")
		}
	case MarkKindUnlinked:
		if !markWhy.MatchString(in.Why) || in.Shape != "" || in.Verdict != "" || in.Via != "" {
			return bad("미확인 표지는 head · why(소문자 코드)만 싣는다")
		}
	case MarkKindHuman:
		switch judge.HumanVerdict(in.Verdict) {
		case judge.HumanYes, judge.HumanNo, judge.HumanUnknown:
		default:
			return bad(fmt.Sprintf("모르는 사람 손 판정 %q 다", clip(in.Verdict, 16)))
		}
		if !slices.Contains(humanVias, in.Via) || in.Shape != "" || in.Head != "" || in.Why != "" || in.Seq != 0 {
			return bad("사람 손 표지는 verdict · via(판정 근거 낱말)만 싣는다")
		}
	}
	return nil
}

// RecordSessionMark 는 대화 표지 하나를 그 세션의 지금 대화에 남긴다. 순서: 관문(actOnSession - 인가가 첫 문장) → 꼴 → 한 Tx 에서 지금 주체
// (RequireActor) · 세션 행을 다시 읽어 세션 몫 인가(sessionPermit) · cc 대조 → 사건 한 줄(insertEvent) → 그 대화가 보낸 표지면 떠난 뒤
// 쓰기 표시(noteReportedWrite). 글은 answerQuote 로 다시 가리고 자른다(가린 뒤 빈 질문 · 미확인 글이어도 표지는 남긴다 - 있다는
// 사실이 화면의 몫이다).
func (s *Service) RecordSessionMark(ctx context.Context, sessionID string, in SessionMarkInput) error {
	if err := s.actOnSession(ctx, sessionID, "mark"); err != nil {
		return err
	}
	in.Kind, in.CC = strings.TrimSpace(in.Kind), strings.TrimSpace(in.CC)
	if err := checkSessionMark(in); err != nil {
		return err
	}
	head := ""
	if in.Head != "" {
		head = answerQuote(in.Head)
	}
	if s.afterGate != nil {
		s.afterGate()
	}
	return s.st.Tx(ctx, func(t *store.Tx) error {
		now, err := t.RequireActor(store.Actor{Principal: principalOf(ctx)}, s.now())
		if err != nil {
			return err
		}
		sess, err := t.GetSession(sessionID)
		if err != nil {
			return err
		}
		if err := sessionPermit("mark")(now, sess); err != nil {
			return err
		}
		if sess.CCSessionID != in.CC {
			return &SessionMarkRefusedError{Status: http.StatusConflict, Code: CodeCCChanged,
				Reason:   "표지의 대화가 이 세션 행의 지금 대화가 아니다",
				Guidance: "그 대화는 이 세션 행을 떠났다(/clear · 다른 대화로 다시 엶) - 옛 대화의 표지는 올리지 않는다."}
		}
		at := s.now()
		if err := t.RecordSessionMark(sess.Project, sessionID, store.SessionMark{Kind: markEventKind[in.Kind], CC: in.CC, Seq: in.Seq,
			Shape: in.Shape, Head: head, Why: in.Why, Verdict: in.Verdict, Via: in.Via}, at); err != nil {
			return err
		}
		// 대화를 증명한 쓰기는 그 대화가 보낸 것일 때 떠난 뒤 신호로도 센다(전달 보고 · 채팅 답과 같은 기준 - noteReportedWrite).
		return noteReportedWrite(t, sessionID, in.CC, in.Reporter, at)
	})
}
