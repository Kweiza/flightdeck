package service

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/store"
)

// 선점 회수 — 사람이 죽은 선점을 푸는 유일한 합법 경로.
//
// claim 에는 만료가 없다(schema.sql 의 claim 주석 — 생존 오판 실측 2회로 자동 회수를
// 의식적으로 기각했다). 그 트레이드오프의 비용이 2026-08-07 실측으로 드러났다:
// 무신호 9~24.5시간 세션 4곳이 claimed 12건(실질 잔량의 9~27%)을 쥔 채 침묵했고,
// 사람이 풀 표면은 대시보드 폼 하나뿐이었다. 이 파일은 그 로직을 service 로 올려
// 대시보드·REST·CLI 가 **같은 함수**를 부르게 한다 — web 과 CLI 가 ReleaseLaneRow
// 하나를 부르는 레인 회수와 같은 형태다.

// ClaimReclaimResult 는 사람이 한 선점 회수의 결과다.
type ClaimReclaimResult struct {
	Item       string `json:"item"`
	Holder     string `json:"holder"` // 회수된 선점의 점유 세션(트랜잭션 안에서 확정한 정체)
	JudgmentID string `json:"judgment_id"`
}

// judgeReclaimIdentity 는 "사람이 보고 판정한 그 선점이 지금도 그 선점인가"다. 순수 함수다.
//
// observed 는 회수 직전(트랜잭션 밖)에 관측한 점유자, live 는 트랜잭션 안에서 확정한
// 점유자다. 둘이 다르면 그 사이에 반납·재선점이 끼어든 것이고, 강행하면 **낡은 관측을
// 사유로 산 세션의 선점을 끊는다** — 항목 id 는 선점 인스턴스를 고정하지 못한다
// (claim 은 (project, item) 업서트 한 행이다). 레인 회수에서 줄 행 번호가 막는 창을
// 여기서는 이 대조가 막는다.
func judgeReclaimIdentity(observed, live string) *RefusedError {
	if observed == live {
		return nil
	}
	obs := observed
	if obs == "" {
		obs = "(관측 실패 또는 선점 없음)"
	}
	return &RefusedError{What: "claim release",
		Reason: fmt.Sprintf("점유자가 회수 직전에 바뀌었다 — 관측 %s, 지금 %s", obs, live),
		Guidance: "지금 점유자는 방금 선점한 산 세션일 수 있다. " +
			"보드를 다시 보고 판정해라 — 같은 판정이면 재실행이 통과한다."}
}

// signalObservation 은 판단 본문의 "마지막 신호" 문장이다. 순수 함수다.
//
// 셋을 **다른 문장으로** 적는다. 판단은 불변 기록이라, 못 읽은 것을 "없다"로 적으면
// 그 자리에 거짓 사실이 영구히 박힌다.
func signalObservation(at *time.Time, observed bool, now time.Time) string {
	switch {
	case !observed:
		return "마지막 신호: 읽지 못했다(신호 조회가 실패했다 — 원인은 서버 로그의 WARN 에 있다). " +
			"**이 회수는 신호 나이를 보지 않고 한 것이다.**"
	case at == nil:
		return "마지막 신호: 없음(이 세션은 신호를 한 번도 안 남겼다)"
	default:
		return fmt.Sprintf("마지막 신호: %s (나이 %s)",
			at.Format(time.RFC3339), now.Sub(*at).Round(time.Second))
	}
}

// ReclaimInput 은 선점 회수 하나다. ExpectedHolder · ExpectedSince 는 화면이 본 선점(점유 세션 · 선점 시각)이고 nil 은 「안 보냈다」
// (REST · CLI - 관측은 서버가 한다)다. Idem 은 업무 트랜잭션 멱등 몫이다(키가 비면 안 읽고 안 쓴다).
type ReclaimInput struct {
	Project, ItemID, Claimed, Reason string
	ExpectedHolder                   *string
	ExpectedSince                    *time.Time
	Idem                             TxIdem
}

// ClaimNow 는 선점 회수 409 의 지금 선점이다(살아 있는 선점이 없으면 Holder 가 비고 Since 가 nil).
type ClaimNow struct {
	Holder string     `json:"holder"`
	Since  *time.Time `json:"since"`
}

// ReclaimClaim 은 남의 선점을 회수한다(REST · CLI - 본 상태 · 멱등 키 없이 Reclaim 그대로).
func (s *Service) ReclaimClaim(ctx context.Context, project, itemID, claimed, reason string) (ClaimReclaimResult, error) {
	out, err := s.Reclaim(ctx, ReclaimInput{Project: project, ItemID: itemID, Claimed: claimed, Reason: reason})
	return out.Result, err
}

// Reclaim 은 남의 선점을 회수한다. **사유가 필수고, 회수 행위 자체가 judgment(kind='decision') 으로 남는다** — 사유가 원장에 안 남는
// 회수는 나중에 "왜 그 세션의 작업이 사라졌나"에 답할 수 없다.
//
// 세션을 요구하지 않는다(레인 회수와 같은 판정) — 회수하는 사람은 대개 그 세션이 아니고, 그 세션은 이미 죽었다. MCP 의 pick 이
// steal_reason 을 거절하는 것과 한 쌍이다: 회수는 세션의 도구가 아니라 사람의 표면이다.
//
// 행위자는 쓰기 Tx 에서 다시 읽은 지금 주체다(t.RequireActor). Claimed 는 요청 본문이 적은 이름(CLI 의 --actor)이고 자기 신고로만 남는다.
// 본 상태 · 판정 순서 · 멱등은 recover.go 머리말의 한 규칙이다.
func (s *Service) Reclaim(ctx context.Context, in ReclaimInput) (TxOutcome[ClaimReclaimResult], error) {
	project, itemID, claimed := in.Project, in.ItemID, in.Claimed
	if strings.TrimSpace(project) == "" {
		return TxOutcome[ClaimReclaimResult]{}, &RefusedError{What: "claim release", Reason: "project 가 비었다"}
	}
	if strings.TrimSpace(itemID) == "" {
		return TxOutcome[ClaimReclaimResult]{}, &RefusedError{What: "claim release",
			Reason:   "회수할 항목 id 가 비었다",
			Guidance: "잡힌 항목은 보드의 진행 화면(선점 · 회수 절)이 낸다."}
	}
	if (in.ExpectedHolder == nil) != (in.ExpectedSince == nil) {
		return TxOutcome[ClaimReclaimResult]{}, &RecoverBadRequestError{Code: CodeExpectedMissing,
			Reason: "본 선점은 점유 세션(expected_holder)과 선점 시각(expected_since)을 함께 싣는다"}
	}
	reason, err := normalizeRecoverReason(in.Reason)
	if err != nil {
		return TxOutcome[ClaimReclaimResult]{}, err
	}
	// 본 선점을 실은 요청이 화면이다 - 화면의 사유 규칙(4~2000 룬)을 잰다. REST · CLI 는 비지 않음만 잰다(옛 문면 그대로).
	screen := in.ExpectedHolder != nil
	switch {
	case screen:
		if err := CheckRecoverReason(reason); err != nil {
			return TxOutcome[ClaimReclaimResult]{}, err
		}
	case reason == "":
		return TxOutcome[ClaimReclaimResult]{}, &RefusedError{What: "claim release",
			Reason:   "회수 사유가 비었다",
			Guidance: "사유가 원장에 안 남는 회수는 나중에 되짚을 수 없다 — 신호 나이·발자국 등 무엇을 보고 회수하는지를 적어라."}
	}
	now := s.now()

	// 관측(트랜잭션 밖): 점유자와 그 신호. **정체의 권위가 아니다** — 권위는 아래
	// 트랜잭션 안의 LiveClaim 이다. 이 관측은 (a) 판단 본문에 적을 신호 나이와
	// (b) 정체 대조(judgeReclaimIdentity)의 관측 축으로만 쓴다. 신호 표를 트랜잭션
	// 안에서 읽지 않는 이유는 레인 회수와 같다 — 쓰기 잠금을 쥔 채 커넥션 풀을
	// 기다리면 그 대기가 다른 쓰기 전부를 세운다.
	//
	// 반납된 행은 관측으로 안 친다(GetClaim 은 이력도 내므로 ReleasedAt 을 가른다) —
	// 옛 점유자를 관측이라고 적으면 "아무도 안 쥔 항목"의 기록이 옛 세션의 것으로 읽힌다.
	obsHolder := ""
	obsSignal := ""
	if c, err := s.st.GetClaim(ctx, project, itemID); err == nil && c.ReleasedAt == nil {
		obsHolder = c.SessionID
		at, observed := s.lastSignal(ctx, obsHolder)
		obsSignal = signalObservation(at, observed, now)
	}
	// ★ 잠금 밖 빠른 판정은 요청이 댄 대상으로 한다(화면은 본 점유자, REST · CLI 는 관측한 점유자). 같은 키의 재시도는 본문이 같아 첫
	//   처리 때와 같은 대상으로 잰다 - 그 사이 남이 다시 잡았어도 여기서 403 이 되지 않는다(재생 판정은 아래 Tx 안 첫 응답의 점유자로).
	fast := obsHolder
	if screen {
		fast = *in.ExpectedHolder
	}
	if err := s.AuthorizeReclaim(ctx, fast, "claim release"); err != nil {
		return TxOutcome[ClaimReclaimResult]{}, err
	}
	if s.afterGate != nil {
		s.afterGate()
	}

	out, err := retakeTxIdem(func(attempt int) (TxOutcome[ClaimReclaimResult], error) {
		var out TxOutcome[ClaimReclaimResult]
		err := s.st.Tx(ctx, func(t *store.Tx) error {
			// 지금 주체 - 잠금을 기다리는 사이 꺼짐 · 철회 · 로그아웃 · 강등이 커밋됐으면 그것이 반영된 값이다.
			who, err := t.RequireActor(store.Actor{Principal: principalOf(ctx)}, s.now())
			if err != nil {
				return err
			}
			// 같은 키의 첫 응답이 있으면 그것이다 - 시도 예약보다 앞이라 재생은 원장 변화 0 이다. 판정 대상은 첫 처리가 회수한 점유자다.
			done, err := replayTxIdem(t, in.Idem, txIdemConflict(), &out)
			if err != nil {
				return err
			}
			if done {
				return s.authorizeReclaimTx(ctx, t, who, out.Result.Holder, "claim release")
			}
			// 정체는 **트랜잭션 안에서** 확정한다 - 쓰기 잠금 아래라 이 읽기와 아래 회수 사이에 다른 쓰기가 끼어들 수 없다.
			live, lerr := t.LiveClaim(project, itemID)
			holder := ""
			switch {
			case lerr == nil:
				holder = live.SessionID
			case !errors.Is(lerr, store.ErrNotFound):
				return lerr
			}
			// 화면이 본 선점과 지금이 다르면(그 사이 반납 · 재선점 · finish) 예약 앞에서 409 - 본 것으로 판정한 회수를 지금 것에 걸지 않는다.
			if screen && (holder != *in.ExpectedHolder || (lerr == nil && !live.At.Equal(*in.ExpectedSince))) {
				cur := ClaimNow{Holder: holder}
				if lerr == nil {
					at := live.At
					cur.Since = &at
				}
				return &RecoverConflictError{Code: CodeClaimChanged,
					Reason:   fmt.Sprintf("선점이 회수 직전에 바뀌었다(본 점유자 %q, 지금 %q)", clip(*in.ExpectedHolder, 64), clip(holder, 64)),
					Guidance: "보드를 다시 보고 판정해라 - 같은 판정이면 다시 누르면 된다.", Current: cur}
			}
			// 판정은 잠금 안의 실제 점유자로 - 거절은 예약 앞이라 원장 변화 0 이다.
			if err := s.authorizeReclaimTx(ctx, t, who, holder, "claim release"); err != nil {
				return err
			}
			w := reclaimWrite{Project: project, Item: itemID, Holder: holder, Reason: reason, Who: who, Claimed: claimed}
			// 계측(2주 뒤 넘겨받기 자격을 다시 정할 재료): 그 순간 쥔 대화의 끝 관측 · 그 창에 넘겨받을 수 있는 다음 방문이 있었나. 판정에는
			// 안 쓴다(회수는 이미 인가됐다). 못 읽으면 unread 로 적고 회수는 그대로 간다(holderEndOf).
			if holder != "" {
				obs, err := s.holderEndOf(ctx, t, holder)
				if err != nil {
					return err
				}
				w.Measure = obs.reclaimPayload()
			}
			reserveReclaim(t, w)
			if lerr != nil {
				return lerr
			}
			if refuse := judgeReclaimIdentity(obsHolder, holder); refuse != nil {
				return refuse
			}
			// 위 대조를 지나 obsSignal 의 신호 관측도 같은 세션의 것임이 확정된 상태다.
			w.Since, w.Signal, w.Now = live.At, obsSignal, now
			j, err := reclaimTx(t, w)
			if err != nil {
				return err
			}
			return sealTxIdem(s, t, in.Idem, attempt, http.StatusOK, ClaimReclaimResult{Item: itemID, Holder: holder, JudgmentID: j.ID}, &out)
		})
		return out, err
	})
	if err != nil {
		// 실패도 원장에 남긴다(레인 회수와 같은 결선) — claim.reclaim 시도 이벤트만으로는 "왜 안 됐나"가 원장에 없다. 아무것도 쓰기 전의
		// 거절(낡은 화면 · 키 충돌 · 판정 · 지금 주체 없음)은 남기지 않는다(quietRecoverRefusal).
		if !quietRecoverRefusal(err) {
			s.logFail(ctx, "claim.reclaim", project, "", err, failAbout{Item: itemID})
			s.log.ErrorContext(ctx, "선점 회수 실패",
				"project", clip(project, 64), "item", clip(itemID, 64), "error", err.Error())
		}
		return TxOutcome[ClaimReclaimResult]{}, err
	}
	s.log.InfoContext(ctx, "선점 회수",
		"project", clip(project, 64), "item", clip(itemID, 64),
		"holder", clip(out.Result.Holder, 64), "actor", clip(principalOf(ctx).Label(), 120), "replayed", out.Replayed)
	return out, nil
}

// reclaimWrite 는 선점 회수 하나의 쓰기 재료다(이 Tx 에서 확정한 정체 · 인가를 지난 값).
//   - Holder · Since: 트랜잭션 안의 점유 세션 · 선점 시각(살아 있는 선점이 없으면 Holder 가 빈 글 - 시도 예약만 한다).
//   - Signal: 판단 본문의 신호 관측 줄. Who · Claimed: 지금 주체와 자기 신고 이름. Now: 잠금 뒤 시계.
type reclaimWrite struct {
	Project, Item, Holder, Reason string
	Since                         time.Time
	Signal                        string
	Who                           auth.Principal
	Claimed                       string
	Now                           time.Time
	// Take 는 넘겨받기(pick --take)의 근거다 - nil 이면 사람의 회수다. 판단 제목 · 본문이 이것으로 갈린다(reclaimBody).
	Take *takeEvidence
	// Measure 는 사람 회수의 시도 사건(reserveReclaim)에 더할 계측 칸이다(holderEndObs.reclaimPayload - 비면 없음).
	Measure map[string]any
}

// takeEvidence 는 넘겨받기 판단 본문의 근거다: 넘겨받은 카드, 쥔 대화의 최신 방문 · 넘겨받은 창의 지금 방문 순번, 쥔 대화의 그 창 떠남 ·
// 마지막 떠난 뒤 신호 시각(원장 표기, 비면 없음 - 표시 전용).
type takeEvidence struct {
	Requester      string
	VisitH, VisitR int64
	LeftAt         string
	SignalAt       string
}

// reserveReclaim 은 회수 시도를 예약한다 - 롤백돼도 남는다(성공만 세면 "회수가 안 되는데 아무도 모른다"가 다음 조사에서 안 보인다).
// holder 는 트랜잭션 안 정체다: 살아 있는 선점이 없으면 **빈 값** — 반납된 옛 점유자를 실으면 실패 시도가 옛 세션의 것으로 읽힌다.
// 회수(Reclaim)와 넘기기(Handoff)가 같이 부른다.
func reserveReclaim(t *store.Tx, w reclaimWrite) {
	payload := map[string]any{"item": w.Item, "holder": clip(w.Holder, 64), "bytes": len(w.Reason)}
	for k, v := range w.Measure {
		payload[k] = v
	}
	t.LogEvent("claim.reclaim", w.Project, "", store.ActorPayload(w.Who, w.Claimed, payload))
}

// reclaimTx 는 선점 회수의 쓰기다: 강제 반납과 「선점 회수」 판단(kind decision) 한 줄. 회수(Reclaim)와 넘기기(Handoff - 쥔 카드를 넘기며
// 쥠을 푼다)가 이 하나를 부른다 - 회수가 남기는 기록이 길마다 갈리지 않게. 정체(점유자 · 선점 시각)는 트랜잭션 안 값으로 적는다.
func reclaimTx(t *store.Tx, w reclaimWrite) (model.Judgment, error) {
	if err := t.ForceReleaseClaim(w.Project, w.Item, w.Reason); err != nil {
		return model.Judgment{}, err
	}
	if err := keepClaimedFootprints(t, w.Holder); err != nil {
		return model.Judgment{}, err
	}
	title, body := reclaimBody(w)
	return t.AddJudgment(model.Judgment{
		Project: w.Project, Kind: model.JudgmentDecision, At: w.Now,
		Title: title, Body: body,
		Links: []model.JudgmentLink{{TargetKind: "item", TargetID: w.Item}},
	})
}

// keepClaimedFootprints 는 선점을 잃은 카드 holder 의 선언 발자국(origin=claimed)을 그 카드에 **남은** 선점이 선언한 경로로 줄인다(같은
// Tx - 반납 바로 뒤). 선언 발자국은 선점 소유권의 사본이라 소유권과 함께 옮긴다: 넘겨받은 카드는 claimUnderLock 이 새로 남기고, 잃은 카드에서는
// 여기서 지운다. 지우지 않으면 빈 앞 카드가 그 경로의 겹침 상대로 남아(유령 겹침) 넘겨받은 대화와 제3자가 떠난 대화와 조율하려 한다. 남은
// 선점이 같은 경로를 선언했으면 그 발자국은 남는다(그 카드는 그 경로를 아직 쥐었다). 남은 선점의 경로는 선점이 발자국을 남길 때와 같은
// 함수(claimFootprintPaths)로 가른다. 지우는 것은 그 카드의 선언 발자국뿐이다 - 실제로 만진 흔적(origin=observed · diff 따위)과 남의 카드
// 발자국은 그대로다(store.Tx.DropClaimedFootprints 가 카드 · origin 으로 좁힌다).
//
// ★ keep 은 **지금 선언** 기준이다: 남은 선점의 항목 경로를 지금 값으로 다시 짓는다. 그 항목의 경로가 선점 뒤에 개정됐으면 개정 전 경로의
// 선언 발자국은 함께 지워진다(지금 선언과 맞추는 쪽이다 - 표시 축).
func keepClaimedFootprints(t *store.Tx, holder string) error {
	sess, err := t.GetSession(holder)
	if err != nil {
		return err
	}
	refs, err := t.ClaimedRefs(holder)
	if err != nil {
		return err
	}
	keep := map[string]bool{}
	for _, ref := range refs {
		it, err := t.GetItem(ref.Project, ref.ItemID)
		if err != nil {
			return err
		}
		inside, _ := claimFootprintPaths(sess.Worktree, it.Paths)
		for _, p := range inside {
			keep[p] = true
		}
	}
	_, err = t.DropClaimedFootprints(holder, keep)
	return err
}

// reclaimBody 는 선점 회수 판단의 제목 · 본문이다 - 사람의 회수와 넘겨받기(w.Take)를 이 한 자리에서 가른다. 판단은 공유 기록이라 워크트리
// 이름을 싣지 않는다(카드 id 만). 순수 함수다.
func reclaimBody(w reclaimWrite) (title, body string) {
	since := fmt.Sprintf("%s (나이 %s)", w.Since.Format(time.RFC3339), w.Now.Sub(w.Since).Round(time.Second))
	if tk := w.Take; tk != nil {
		left, sig := tk.LeftAt, tk.SignalAt
		if left == "" {
			left = "없음"
		}
		if sig == "" {
			sig = "없음"
		}
		return "선점 인수(take): " + w.Item, fmt.Sprintf("선점 인수(take): 같은 창의 다음 방문이 넘겨받았다.\n항목: %s\n넘겨준 카드: %s\n넘겨받은 카드: %s\n"+
			"선점 시각: %s\n쥔 대화 방문 %d · 넘겨받은 방문 %d · 쥔 대화 떠남 %s · 마지막 떠난 뒤 신호 %s\n%s\n"+
			"★ 사람의 회수가 아니다 — 같은 계정 · 같은 기기에서 창 증표로 증명한 같은 창의 다음 대화가, 그 창을 떠난 뒤 다시 열리지 않았고 "+
			"요청자 방문 진입 뒤에는 신호 · 쓰기가 없었던 앞 대화의 선점을 명시적으로 넘겨받았다(위 떠난 뒤 신호 시각은 진입 앞의 것이다).",
			w.Item, w.Holder, tk.Requester, since, tk.VisitH, tk.VisitR, left, sig, ActorLine(w.Who, w.Claimed))
	}
	return "선점 회수: " + w.Item, fmt.Sprintf("사람이 선점을 회수했다.\n항목: %s\n점유자: %s\n선점 시각: %s\n%s\n사유: %s\n%s\n"+
		"★ 회수는 자동 만료가 아니다 — 사람이 위 관측을 보고 판정한 것이다.",
		w.Item, w.Holder, since, w.Signal, OneLine(w.Reason), ActorLine(w.Who, w.Claimed))
}

// LeaveInput 은 자기 선점 반납의 입력이다. Backend 이음매가 이 꼴을 요구한다
// (in-process 서비스와 cmd/fd 프록시가 같은 서명을 만족해야 한다).
//
// ItemID 는 **선택**이다 — 비면 이 세션이 쥔 전부가 대상이다. Reason 은 필수다.
type LeaveInput struct {
	Project   string `json:"project"`
	SessionID string `json:"session_id"`
	// SessionCC 는 이 요청을 만든 대화다(요청을 만들 때 본 그 세션 행의 cc - 비면 밝히지 않음, judge.WriterOf). 같은 대화의 다른 카드가 쥔
	// 선점을 지목해 놓는 갈래는 이것을 밝힌 요청에만 선다(밝히지 않은 옛 클라이언트는 카드 id 만 - store.Tx.ClaimOwned).
	SessionCC string `json:"session_cc,omitempty"`
	ItemID    string `json:"item_id"`
	Reason    string `json:"reason"`
}

// ClaimLeaveResult 는 **산 세션이 자기 선점을 놓은** 결과다. 회수(ClaimReclaimResult)와
// 다른 타입인 이유는 축이 다르기 때문이다 — 회수는 항목 하나에 점유자 하나이고,
// 반납은 이 세션이 쥔 것 **전부**가 대상일 수 있다(묶음 선점은 함께 집히므로 함께 놓인다).
type ClaimLeaveResult struct {
	Items      []string `json:"items"`
	Session    string   `json:"session"`
	JudgmentID string   `json:"judgment_id"`
	// HolderCard 는 이 leave 가 놓은 선점을 쥐었던 같은 대화의 다른 카드다(형제의 leave - judge.ClaimSibling, 비면 이 카드 자신의 선점이다).
	// 형제는 항목을 지목한 leave 에서만 나오므로(일괄 놓기는 이 카드의 것뿐이다) 한 장이다. HolderWorktree 는 그 카드의 워크트리 끝 이름이다
	// (표시 전용 - store.ClaimOwnership.HolderWorktree, 이 응답에만 싣고 판단 본문에는 안 싣는다). finish 의 같은 칸과 같은 뜻이다 - 한 조정
	// 대화가 띄운 병렬 작업자끼리도 형제라, 항목 id 를 잘못 넣은 leave 가 조용히 성공하지 않게 렌더가 말한다(서버 · 클라이언트가 둘 다 이 칸을
	// 아는 판일 때 - 옛 서버는 칸을 안 보내고 옛 클라이언트는 버린다. 놓기 자체는 어느 조합이든 같다).
	HolderCard     string `json:"holder_card,omitempty"`
	HolderWorktree string `json:"holder_worktree,omitempty"`
}

// LeaveClaim 은 살아 있는 세션이 **자기** 선점을 놓는다. 회수가 아니다.
//
// ★ **ReclaimClaim 과 섞지 않는 이유.** 겉보기에 둘 다 "선점을 푼다"이지만 판정이 반대다:
//
//	회수(ReclaimClaim)  3자가 **죽음을 판정하고** 한다. 그래서 세션을 요구하지 않고,
//	                    judgeReclaimIdentity 가 "관측한 점유자 == 지금 점유자"를 방벽으로 세우며,
//	                    판단 본문이 **무엇을 관측했나**(신호 나이)를 적는다.
//	반납(LeaveClaim)    본인이 한다. 판정할 것이 없다 — 본인이 안다. 방벽은 반대 방향이다:
//	                    **점유자 != 나면 거절**한다. 판단 본문이 적을 것은 **왜 안 했나**다.
//
// 두 뜻을 한 함수에 섞으면 "회수"라는 말이 무엇을 뜻하는지가 흐려지고, pick 이 steal_reason 을
// 거절해 좁게 잠가 둔 축(회수는 세션의 도구가 아니라 사람의 표면이다)이 함께 풀린다.
//
// itemID 가 비면 이 세션이 쥔 **전부**를 놓는다 — 묶음은 함께 집히므로 함께 놓이는 것이 대칭이다.
// 채우면 그 하나만 놓는다.
func (s *Service) LeaveClaim(ctx context.Context, in LeaveInput) (ClaimLeaveResult, error) {
	if err := s.actOnSession(ctx, in.SessionID, "claim leave"); err != nil {
		return ClaimLeaveResult{}, err
	}
	project, sessionID, itemID, reason := in.Project, in.SessionID, in.ItemID, in.Reason
	if strings.TrimSpace(project) == "" {
		return ClaimLeaveResult{}, &RefusedError{What: "claim leave", Reason: "project 가 비었다"}
	}
	if strings.TrimSpace(sessionID) == "" {
		// ★ 회수와 정반대다. 회수는 세션을 요구하면 탈출구가 막히지만, 반납은 **누구 것을
		//   놓는가**가 세션으로만 정해진다 — 세션이 없으면 이건 반납이 아니라 회수다.
		return ClaimLeaveResult{}, &RefusedError{What: "claim leave",
			Reason:   "세션이 비었다 — 반납은 자기 선점에만 쓴다",
			Guidance: "남의 선점을 푸는 것은 회수다(" + judge.ReclaimOnlyWhenGone + "): `" + judge.ReclaimCommand(project, itemID) + "`."}
	}
	if strings.TrimSpace(reason) == "" || judge.PlaceholderReason(reason) {
		// landing_queue 의 left_detail CHECK 와 같은 규율이다 — 사유 없는 이탈은 되짚을 수 없다. 안내 예시의 사유 자리표시(「…」 · <사유>)를
		// 그대로 붙여 넣은 것도 사유가 아니다(회수 입구와 같은 판정 - judge.PlaceholderReason).
		return ClaimLeaveResult{}, &RefusedError{What: "claim leave",
			Reason:   "반납 사유가 비었거나 안내의 자리표시 그대로다",
			Guidance: "왜 안 했는지를 적어라 — 기한 미충족·막힘·판정 변경 중 무엇인가. 이 문장이 다음 사람의 유일한 단서다."}
	}
	// ★ 워크스페이스 관문 — 대상 프로젝트가 이 세션이 쓸 수 있는 곳인가(service/workspace.go).
	//   반납은 «내 선점»에만 걸리므로 아래 LiveClaim 이 이미 남의 것을 막는다. 그래도 여기서
	//   보는 이유는 **명부 밖 이름의 거절 문면이 달라야** 해서다: 「그런 선점이 없다」와
	//   「그 프로젝트가 이 워크스페이스의 것이 아니다」는 사람이 할 일이 다르다.
	project, err := s.GateTargetProject(ctx, sessionID, project) // 그 뒤의 조회 · 쓰기는 관문이 판정한 값으로만 한다
	if err != nil {
		return ClaimLeaveResult{}, err
	}

	// ★ 대상은 트랜잭션 **안**에서 정한다. 항목을 지목하면 그 하나, 비면 이 카드가 이 프로젝트에서 쥔 전부다 - (project, session_id = 이
	//   카드)로 같은 잠금 안에서 읽는다. 밖에서 항목 id 만 모아 안에서 「주인이면 놓는다」로 재면, 형제 카드가 같은 id 를 쥔 다른
	//   프로젝트의 선점이나 그 사이 형제가 다시 집은 선점까지 일괄로 풀린다 - 일괄 놓기는 이 카드의 것만이다(형제의 선점은 지목해서만).
	item := strings.TrimSpace(itemID)
	now := s.now()
	var out ClaimLeaveResult
	var targets []string
	nothing := false
	err = s.st.Tx(ctx, func(t *store.Tx) error {
		out, targets = ClaimLeaveResult{}, []string{item}
		if item == "" {
			mine, err := t.ClaimedItemsIn(project, sessionID)
			if err != nil {
				return err
			}
			if len(mine) == 0 {
				nothing = true
				return &RefusedError{What: "claim leave",
					Reason:   "이 세션이 쥔 선점이 없다",
					Guidance: "이미 놓았거나 애초에 안 집은 것이다. 같은 대화의 다른 카드가 쥔 선점은 항목을 지목해 놓는다: `fd pick <id> --leave \"사유\"`. 보드가 지금 무엇을 쥐고 있는지 낸다."}
			}
			targets = mine
		}
		// 시도를 반납보다 먼저 예약한다 — 롤백돼도 남는다(회수와 같은 결선).
		// ★ holders 는 항목마다 놓은 선점의 회차(쥔 카드 · 취득 시각 - store.ClaimRound)다(행위 카드는 이벤트의 세션). 같은 대화의 형제
		//   카드가 집은 선점을 이 카드가 놓으면 둘이 갈리고, 늦게 기록된 놓기가 그 사이의 재취득 구간을 닫으면 안 된다 - 선점 이력
		//   접기(store 의 claimFold)는 이 칸으로 「제 구간」을 가린다. 아래 고리가 이 Tx 안에서 다시 읽은 점유자로 채운다(예약한 payload 는
		//   흘릴 때 직렬화한다 - 커밋 뒤 이 맵의 마지막 값이 실린다).
		holders := map[string]store.ClaimRound{}
		t.LogEvent("claim.leave", project, sessionID, map[string]any{
			"items": targets, "bytes": len(reason), store.LeaveHoldersKey: holders,
		})
		for _, id := range targets {
			live, lerr := t.LiveClaim(project, id)
			if lerr != nil {
				return lerr
			}
			// ★ 방벽이 회수와 **반대 방향**이다: 남의 것이면 거절하고 회수 표면으로 보낸다.
			//   이걸 빼면 반납이 조용한 회수가 되고, steal_reason 을 거절해 좁게 잠근 축이 함께 풀린다.
			//   「내 것」은 선점 주인 판정 하나다(store.Tx.ClaimOwned 의 Owns - 같은 카드의 지금 대화이거나, 대화를 밝힌 요청이 한 계정의 한
			//   기기 안에서 같은 원장 cc 의 형제 카드). 일괄이면 대상이 이 카드의 선점이라 Self 만 나온다.
			own, oerr := t.ClaimOwned(live.SessionID, store.ClaimWriter{Session: sessionID, CC: in.SessionCC, At: now})
			if oerr != nil {
				return oerr
			}
			// 같은 카드 · 대화를 안 밝힌 형제의 거절 글은 finish 의 같은 거절(store.FinishItemAs · API claim_held)과 한 글이다(judge 의
			// SameCardNotOwner* · UndisclosedSibling*). 앞 둘은 요청이 낸 카드 id 이거나 같은 계정 · 같은 기기 · 같은 원장 cc 일 때만 선다 - 남의
			// 선점은 회수로 간다(그 글은 이 자리의 것이다).
			switch {
			case !own.Owns() && live.SessionID == sessionID:
				// 이 카드 자신의 선점인데 이 요청이 주인이 아니다(/clear 전 대화의 늦은 요청 · 계정 카드에 그 계정 · 기기가 아닌 토큰 - 같은
				// 계정의 다른 기기 포함). 회수가 아니라 그 카드를 연 계정 · 기기의 지금 대화에서 그 토큰으로 다시다(judge.SameCardNotOwnerGuidance).
				return &RefusedError{What: "claim leave", Reason: id + " 는 " + judge.SameCardNotOwner,
					Guidance: judge.SameCardNotOwnerGuidance}
			case !own.Owns() && own.Undisclosed:
				// 같은 대화의 형제 카드가 쥔 선점인데 요청이 대화를 안 밝혔다(옛 클라이언트 · cc 를 못 읽은 fd) - 판정은 그대로 거절이지만 처방은
				// 회수가 아니다: 그 카드에서 닫거나 대화를 밝히는 클라이언트로 다시 부른다.
				// 워크트리 이름은 응답 전용 칸(Note)에만 - 사유 · 처방은 claim.leave.fail 에 남는다.
				return &RefusedError{What: "claim leave",
					Reason:   judge.UndisclosedSiblingReason(id, live.SessionID),
					Note:     judge.HeldWorktreeNote(own.HolderWorktree),
					Guidance: judge.UndisclosedSiblingGuidance(judge.CloseLeave, project, id)}
			case !own.Owns():
				return &RefusedError{What: "claim leave",
					Reason: fmt.Sprintf("%s 는 내 선점이 아니다 — 세션 %s 가 쥐고 있다", id, clip(live.SessionID, 64)),
					// 받는 쪽은 살아 있는 세션(작업자일 수 있다)이고 쥔 쪽도 살아 있을 수 있다 - 명령의 항목은 자리표시다(사람이 보드에서 고른다).
					// 사유 한 낱말만 바꿔 붙여 넣으면 남의 살아 있는 선점이 풀리는 틀을 내지 않는다.
					Guidance: "남의 선점을 푸는 것은 회수다. " + judge.ReclaimOnlyWhenGone + " - 사람이 신호 나이를 보고 판정해라: `" +
						judge.ReclaimCommand(project, "") + "`."}
			case own.ClaimOwner == judge.ClaimSibling:
				// 같은 대화의 다른 카드가 쥔 선점을 이 카드가 놓는다 - 응답 · 판단이 그 카드를 말한다(조용한 성공이 없다). 워크트리 이름은
				// 응답에만 싣는다(아래 판단 본문에는 카드 id 만 - judge.WorktreeNote 의 ★).
				out.HolderCard, out.HolderWorktree = live.SessionID, own.HolderWorktree
			}
			holders[id] = store.RoundOf(live)
			if err := t.ForceReleaseClaim(project, id, reason); err != nil {
				return err
			}
			// 자기 선점 놓기는 처리 흔적이다 - 그 세션의 계정 몫 알림을 확인으로 친다(아래 판단보다 먼저, 같은 Tx). 사람의 회수는 흔적이 아니다.
			if err := t.NotifyTrace(store.TraceBy{Principal: principalOf(ctx), At: now}, project, id, sessionID, store.AckRelease, ""); err != nil {
				return err
			}
		}

		// ★ kind 가 not-done 이다(회수의 decision 이 아니다). 이 판단이 답하는 질문은
		//   "왜 그 세션의 작업이 사라졌나"가 아니라 **"왜 안 했나"**다.
		body := fmt.Sprintf("세션이 자기 선점을 놓았다.\n항목: %s\n세션: %s\n시각: %s\n사유: %s\n"+
			"★ 항목은 open 으로 돌아갔다 — id·이력·`after` 참조가 그대로 산다. 다음 pick 이 집을 수 있다.\n"+
			"★ 이것은 회수가 아니다. 본인이 놓은 것이라 죽음을 판정한 사람이 없고, 신호 나이 관측도 없다.",
			strings.Join(targets, ", "), sessionID, now.Format(time.RFC3339), OneLine(reason))
		if out.HolderCard != "" {
			body += "\n" + judge.HolderCardLine(out.HolderCard, "", judge.CloseLeave) // 판단은 공유 기록이다 - 워크트리 이름은 싣지 않는다
		}

		links := make([]model.JudgmentLink, 0, len(targets))
		for _, id := range targets {
			links = append(links, model.JudgmentLink{TargetKind: "item", TargetID: id})
		}
		j, err := t.AddJudgment(model.Judgment{
			Project: project, SessionID: sessionID, Kind: model.JudgmentNotDone, At: now,
			Title: leaveTitle(targets), Body: body,
			Links: links,
		})
		if err != nil {
			return err
		}
		out.Items, out.Session, out.JudgmentID = targets, sessionID, j.ID
		// 대화를 밝힌 쓰기는 그 대화의 떠난 뒤 신호로도 센다(넘겨받기의 holder_signaled 재료 - store.Tx.NoteWriteAfterLeave).
		return t.NoteWriteAfterLeave(sessionID, in.SessionCC, now)
	})
	if err != nil && nothing {
		return ClaimLeaveResult{}, err // 놓을 것이 없다 - 쓰기 전의 거절이라 실패 계측도 안 남긴다(옛 길이 Tx 앞에서 거절하던 결말)
	}
	if err != nil {
		s.logFail(ctx, "claim.leave", project, sessionID, err, failAbout{Item: strings.Join(targets, ",")})
		s.log.ErrorContext(ctx, "선점 반납 실패",
			"project", clip(project, 64), "session", clip(sessionID, 64), "error", err.Error())
		return ClaimLeaveResult{}, err
	}
	s.log.InfoContext(ctx, "선점 반납",
		"project", clip(project, 64), "session", clip(sessionID, 64), "items", len(out.Items))
	return out, nil
}

// leaveTitle 은 반납 판단의 제목이다 — **개수를 앞에 둔다.**
//
// ★ 실물 관측이 만든 자리다(2026-08-21, 항목 `fd-leave-bundle-n2-observation-…`).
// 원장의 `claim.leave` 48건 중 n>=2 는 8건이고 그중 셋이 제목 128자에서 잘렸다
// (n=7 · n=7 · n=4). 잘린 제목은 앞 서넛만 보여서 **몇 개를 놓았는지가 사라진다** —
// 보드와 pick 의 「연결된 판단」은 이 한 줄만 보므로, 읽는 사람은 하나가 더 있는지 넷이
// 더 있는지를 못 가른다. 목록은 잘려도 되지만 수는 안 된다. 그래서 수가 clip 의
// **바깥**, 그것도 앞에 선다.
//
// ★ 단건은 모양을 안 바꾼다. 원장에 쌓인 41건과 갈리고, 하나뿐이라는 것은 목록이 이미 말한다.
func leaveTitle(targets []string) string {
	head := "선점 반납: "
	if len(targets) > 1 {
		head = fmt.Sprintf("선점 반납 %d건: ", len(targets))
	}
	return head + clip(strings.Join(targets, ", "), 120)
}
