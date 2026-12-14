package service

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/store"
)

// 넘겨받기(pick --take, POST /api/v1/items/{id}/take) - 같은 창의 다음 대화가 앞 대화의 선점 하나를 명시적으로 넘겨받는다(DESIGN 「같은 창의
// 다음 대화는 옛 대화의 선점을 명시적으로만 넘겨받는다」). 「회수는 사람만」의 예외는 이것 하나다.
//
// ★ 한 쓰기 잠금 Tx 에서 순서대로 잰다: 요청 쪽(주체 · 요청 카드 · 대화 · 프로젝트 범위 · 창 · 지금 방문) → 쥔 선점(빈 항목 · 재개 · 형제) →
//   쥔 쪽(judge.TakeVerdict) → 회수 인가(CanReclaim - 사람 회수와 같은 함수) → 반납 · 판단 · 성공 사건 → 다시 판정 → 일반 새 선점 갈래
//   (claimUnderLock - 닫힌 카드 · 물은 차례 · 열린 자식 관문). 어디서 거절돼도 Tx 를 되감고 예약 사건을 버린다 - 선점 · 판단 · 성공 사건 ·
//   item.claim 이 모두 0 이다. 거절은 Tx 밖 item.claim.fail{take:true, why} 로만 센다(없는 카드 · 항목 · 프로젝트의 404 와 사라진 자격증명의
//   401 은 세지 않는다 - 명시했지만 없음 · 인증 실패는 시도가 아니다).
// ★ 요청 쪽을 쥔 선점보다 먼저 잰다 - 빈 항목을 먼저 가르면 주체 · 대화 · 범위 · 창 검사 없이 다른 길로 내려간다. 빈 항목은 거절이다
//   (nothing_to_take - 이 경로는 넘겨받기 한 뜻만 가진다, 일반 선점은 claim 경로 하나).

// TakeInput 은 넘겨받기 한 번이다. Window 는 요청이 댄 창 좌표 · 증표(기기 신고값 - 서버가 원장의 지문과 맞댄다)다. Visit 는 클라이언트가
// 호출을 시작할 때 그 창의 증표 파일에서 읽은 그 대화의 방문 순번이다(필수 - 잠금 안에서 그 창의 지금 방문과 맞댄다, judge.TakeRequester 의
// A7). 같은 대화가 창을 떠났다 돌아온 뒤 도착한 앞 방문의 늦은 요청을 가른다.
type TakeInput struct {
	Project   string
	SessionID string
	SessionCC string
	ItemID    string
	Window    store.LaunchWindow
	Visit     int64
}

// TakenFrom 은 넘겨받기가 선점을 넘겨받은 앞 카드다(응답 전용 - 워크트리 이름을 싣는다). 레인 · 랜딩 줄 행은 카드 단위라 옮기지 않는다 -
// 그 카드에 남은 레인(Lanes)과 살아 있는 줄 행(Queued)을 같은 Tx 에서 읽어 알린다(finish 의 holder_lanes · holder_queued 와 같은 읽기).
type TakenFrom struct {
	Card         string   `json:"card"`
	Worktree     string   `json:"worktree,omitempty"`
	HolderCCTail string   `json:"holder_cc_tail,omitempty"`
	Lanes        []string `json:"lanes,omitempty"`
	Queued       bool     `json:"queued,omitempty"`
}

// 넘겨받기 거절의 코드다(409). 둘 다 상태에 기댄 거절이라 멱등 표에 안 남긴다(TakeRefusalCodes - 상태가 바뀌면 같은 요청이 선다).
const (
	CodeTakeRefused   = "take_refused"
	CodeNothingToTake = "nothing_to_take"
)

// TakeRefusalCodes 는 넘겨받기 거절의 409 코드 전부다(api 의 KeepIdemResponse 가 재생에서 뺀다).
var TakeRefusalCodes = []string{CodeTakeRefused, CodeNothingToTake}

// takeReleaseReason 은 넘겨받기가 앞 선점을 강제 반납할 때 선점 행에 남기는 사유다.
const takeReleaseReason = "take: 같은 창의 다음 방문이 넘겨받았다"

// TakeRefusedError 는 넘겨받기 거절이다(409). Why 는 judge 의 사유 코드(nothing_to_take 포함)다. 아무것도 쓰기 전이다(Tx 가 되감긴다).
type TakeRefusedError struct {
	Why, Project, Item string
	// end 는 이 주체의 계정 · 기기 카드가 쥔 선점이 쥔 쪽 판정(judge.TakeVerdict)에서 거절됐을 때 그 순간 쥔 대화의 끝 관측이다(계측 전용 -
	// item.claim.fail 의 holder_end · holder_elsewhere_* · take_if_end_closed, 응답에는 끝 관측 한 줄만 - Message). 요청 쪽 · 빈 항목 거절과 남의 계정 · 기기
	// 카드의 거절(other_device)이면 nil 이다 - 쥔 대화를 보기 전이거나, 남의 기기 대화의 끝을 요청자의 사건에 싣지 않는다.
	end *takeEndMeasure
}

// takeEndMeasure 는 쥔 쪽 판정에서 거절된 넘겨받기의 계측이다: 쥔 대화의 끝 관측과, holder_open_elsewhere 거절이면 반사실 판정
// (judge.TakeIfEndClosed - 그 밖 거절이면 빈 글, 계측을 못 읽었으면 unknown).
type takeEndMeasure struct {
	Obs         holderEndObs
	IfEndClosed string
}

// measureTakeRefusal 은 쥔 쪽 판정에서 거절된(why) 넘겨받기 재료 f 의 계측을 이 Tx 에서 읽는다. 쥔 카드가 이 주체의 계정 · 기기 것이 아니면
// (other_device) 읽지 않는다(nil) - 남의 기기 대화의 방문 · 끝 · 창을 잠금 안에서 읽어 요청자의 실패 사건에 싣지 않는다. 계측 읽기 실패는
// unread 로 접는다(holderEndOf - 거절 409 와 why 는 그대로다).
func (s *Service) measureTakeRefusal(ctx context.Context, t *store.Tx, holder string, f judge.TakeFacts, why string) (*takeEndMeasure, error) {
	if !f.HolderOwned {
		return nil, nil
	}
	obs, err := s.holderEndOf(ctx, t, holder)
	if err != nil {
		return nil, err
	}
	m := &takeEndMeasure{Obs: obs}
	switch {
	case why != judge.TakeHolderOpenElsewhere:
	case obs.Unread:
		m.IfEndClosed = judge.EndClosedUnknown
	default:
		m.IfEndClosed = judge.TakeIfEndClosed(f, obs.ElsewhereOpen, obs.ElsewhereSessionEnd)
	}
	return m, nil
}

// Code 는 409 의 코드다(nothing_to_take 는 따로).
func (e *TakeRefusedError) Code() string {
	if e.Why == judge.TakeNothing {
		return CodeNothingToTake
	}
	return CodeTakeRefused
}

// Message 는 거절 한 줄이다. 이 주체의 계정 · 기기 카드가 쥔 선점이 쥔 쪽 판정에서 거절됐으면 쥔 대화의 끝 관측 한 줄을 덧붙인다(표시 전용 -
// judge.EndLine, 사유 · 처방 · current 는 그대로다). 사유가 이미 「그 대화의 창 기록이 없다」(holder_unseen)이고 끝 관측도 「창 기록이 없거나
// … 끝을 알 수 없다」(no_record)면 같은 말을 두 번 하지 않는다. 다른 끝 갈래(못 읽었다 등)는 holder_unseen 에도 붙인다 - 사유가 말하지 않는 것이다.
func (e *TakeRefusedError) Message() string {
	if e.end == nil || (e.Why == judge.TakeHolderUnseen && e.end.Obs.End == judge.EndNoRecord) {
		return e.reason()
	}
	return judge.WithEndLine(e.reason(), &judge.EndView{How: e.end.Obs.End, At: e.end.Obs.At})
}

// reason 은 끝 관측 없는 거절 글이다(Error - 실패 사건의 글은 이것이다).
func (e *TakeRefusedError) reason() string {
	reason, _ := judge.TakeRefusal(e.Why, e.Project, e.Item)
	return "항목 " + judge.ClipRunes(e.Item, 64) + " 넘겨받기 거절: " + reason
}

// Guidance 는 처방이다(사유마다 - judge.TakeRefusal).
func (e *TakeRefusedError) Guidance() string {
	_, g := judge.TakeRefusal(e.Why, e.Project, e.Item)
	return g
}

// Current 는 409 본문의 current 다.
func (e *TakeRefusedError) Current() any { return map[string]string{"why": e.Why} }

func (e *TakeRefusedError) Error() string { return "take 거절(" + e.Why + "): " + e.reason() }

func takeRefused(why string, in TakeInput) error {
	return &TakeRefusedError{Why: why, Project: in.Project, Item: in.ItemID}
}

// txScope 는 쓰기 Tx 위의 store.ScopeReader 다 - 워크스페이스 관문(gateTarget)을 잠금 안에서 그 Tx 의 값으로 잰다.
type txScope struct{ t *store.Tx }

func (r txScope) GetSession(_ context.Context, id string) (model.Session, error) {
	return r.t.GetSession(id)
}
func (r txScope) GetProject(_ context.Context, id string) (model.Project, error) {
	return r.t.GetProject(id)
}
func (r txScope) WorkspaceRoster(_ context.Context, project string) (string, []model.WorkspaceMember, error) {
	return r.t.WorkspaceRoster(project)
}

// takeShape 는 잠금 밖 꼴 관문이다(쓰기 0): 프로젝트 · 카드 · 항목이 비지 않고, 방문 순번이 있고, 창은 비었거나 정규형이고, 증표는
// 비었거나 창 증표 꼴이다. 꼴이 틀린 요청은 시도가 아니다(400 - 실패 계측도 없다). 빈 창 · 빈 증표는 꼴 오류가 아니라 「증명 못 함」이다
// (잠금 안 no_window · window_unproven). 방문 순번이 없는 요청은 거절이다 - 이 경로는 처음 나가는 판부터 방문을 실으므로 그것을 안 싣는
// 클라이언트가 없고, 빼고 받으면 앞 방문의 늦은 요청을 가를 재료가 없다.
func takeShape(in TakeInput) error {
	bad := func(reason string) error { return &RefusedError{What: "take", Reason: reason} }
	switch {
	case in.Project == "":
		return bad("project 가 비었다")
	case in.SessionID == "":
		return bad("session_id 가 비었다 - 넘겨받기는 그 창의 지금 대화 카드로만 한다")
	case in.ItemID == "":
		return bad("넘겨받을 항목 id 가 비었다")
	case in.Visit <= 0:
		return bad("visit 이 비었다 - 넘겨받기는 호출을 시작할 때 이 창의 증표 파일에서 읽은 지금 방문 순번을 싣는다")
	case in.Window.Window != "" && !judge.WindowIDShape.MatchString(in.Window.Window):
		return bad("window 꼴이 틀렸다")
	}
	if in.Window.Cred != "" {
		if k, ok := auth.KindOf(in.Window.Cred); !ok || k != auth.WindowCred {
			return bad("window_cred 꼴이 틀렸다")
		}
	}
	return nil
}

// Take 는 같은 창의 앞 방문 대화가 쥔 선점 하나를 넘겨받는다. 성공 응답은 지정 pick 과 같은 꼴(mode claimed · 재개면 resumed)에
// taken_from 을 싣는다.
func (s *Service) Take(ctx context.Context, in TakeInput) (PickResult, error) {
	// 세션 인가가 먼저다(다른 세션 쓰기와 같은 관문 - 남의 기기 카드는 403, 원장 변화 0). 잠금 안의 A1 · A2 가 같은 축을 다시 잰다.
	if err := s.actOnSession(ctx, in.SessionID, "take"); err != nil {
		return PickResult{}, err
	}
	in.Project = strings.TrimSpace(in.Project)
	if err := takeShape(in); err != nil {
		return PickResult{}, err
	}
	now := s.now()
	// 살아 있는 세션 목록은 지정 pick 처럼 잠금 밖에서 먼저 읽는다(item.claim 사건의 overlaps 계측 재료 - 길에 따라 값이 갈리지 않게). 못 읽으면
	// 계측만 0 이다(넘겨받기는 그대로 - 응답의 겹침은 커밋 뒤 다시 잰다). 잠금 밖 관문은 읽기뿐이고, 판정은 잠금 안에서 다시 한다.
	pre := s.takeLiveBefore(ctx, in, now)
	var got claimLocked
	var proj model.Project
	var from *TakenFrom
	err := s.st.Tx(ctx, func(t *store.Tx) (err error) {
		// 거절은 시도가 아니다 - 예약한 사건(item.claim 따위)도 버린다(실패 계측은 Tx 밖 한 줄). finish 와 같은 defer 꼴이다.
		defer func() {
			if err != nil {
				t.DiscardReserved()
			}
		}()
		return s.takeUnderLock(ctx, t, in, now, pre, &got, &proj, &from)
	})
	s.warnOutside(ctx, in.Project, in.SessionID, in.ItemID, got.outside)
	if err != nil {
		if !errors.Is(err, store.ErrNotFound) && !errors.Is(err, auth.ErrActorGone) {
			about := failAbout{Item: in.ItemID, Take: true}
			var refused *TakeRefusedError
			if errors.As(err, &refused) {
				about.Why, about.HolderEnd = refused.Why, refused.end
			}
			s.logFail(ctx, "item.claim", in.Project, in.SessionID, err, about)
		}
		s.log.InfoContext(ctx, "넘겨받기 실패", "project", clip(in.Project, 64), "session_id", clip(in.SessionID, 64),
			"item", clip(in.ItemID, 64), "error", err.Error())
		return PickResult{}, err
	}

	// ── 커밋 뒤 - 아래는 응답의 꼬리다(실패는 d 에 이름을 남길 뿐 넘겨받기를 실패시키지 않는다: pickExplicitTail 의 규율).
	d := &derive{}
	pin := PickInput{Project: proj.ID, SessionID: in.SessionID, SessionCC: in.SessionCC, ItemID: in.ItemID}
	if live, selfCC, lerr := s.liveOverlapSessions(ctx, proj, in.SessionID, now, d); lerr == nil {
		got.overlaps = judge.OverlapsWithLive(got.locked.Paths, live, in.SessionID, selfCC, []model.Item{got.locked})
	} else {
		d.note("overlaps", "살아 있는 세션 목록을 못 읽어 겹침을 재지 않았다")
	}
	res := s.pickExplicitTail(ctx, proj, pin, got, nil, d, now)
	if from != nil {
		res.TakenFrom = *from
		res.Reason = fmt.Sprintf("항목 %s 를 이 창의 앞 대화(카드 %s)에서 넘겨받았다", got.locked.ID, from.Card)
	}
	res.OpenChildrenJudged = true
	s.fillQueueOpen(ctx, proj.ID, &res)
	return res, nil
}

// takeUnderLock 은 넘겨받기 한 번의 잠금 안 전부다(Take 머리말의 순서). 성공이면 got(선점 · 다시 읽은 항목) · proj(관문이 판정한
// 프로젝트) · from(넘겨받은 카드 - 재개면 nil)을 채운다.
func (s *Service) takeUnderLock(ctx context.Context, t *store.Tx, in TakeInput, now time.Time, pre takeLive, got *claimLocked,
	proj *model.Project, from **TakenFrom) error {
	req, err := s.takeRequesterUnderLock(ctx, t, in, now)
	if err != nil {
		return err
	}
	*proj = req.proj
	pin := PickInput{Project: req.proj.ID, SessionID: in.SessionID, SessionCC: in.SessionCC, ItemID: in.ItemID}

	// B. 쥔 선점 - 항목이 없으면 404(시도가 아니다), 빈 항목은 거절, 재개 · 형제는 지정 pick 과 같은 갈래.
	if _, err := t.GetItem(req.proj.ID, in.ItemID); err != nil {
		return err
	}
	cw := store.ClaimWriter{Session: in.SessionID, CC: in.SessionCC, At: now}
	v, cur, fresh, err := claimVerdictUnderLock(t, req.proj.ID, in.ItemID, cw)
	if err != nil {
		return err
	}
	holder := cur.SessionID
	switch {
	case holder == "" && !v.OK, v.Resume || v.Sibling || v.SameCard:
		// 끝났거나 폐기된 항목(쥔 선점 없음 · 선점 불가)과 재개 · 형제 · 같은 카드는 지정 pick 과 같은 갈래 · 같은 거절이다(종료 거절은
		// claimUnderLock 의 ClaimItem 이 같은 판정으로 낸다 - 「그냥 집어라」는 집을 수 있을 때만의 처방이다).
		return s.claimUnderLock(ctx, t, req.proj, pin, pre.live, pre.selfCC, now, lockedVerdict{v: v, cur: cur, fresh: fresh}, got)
	case holder == "":
		return takeRefused(judge.TakeNothing, in)
	}

	// C. 쥔 쪽 - 같은 Tx 의 재료로 판정 하나(judge.TakeVerdict - 요청 쪽 줄도 다시 지난다).
	f, err := t.TakeFacts(store.TakeInput{Requester: in.SessionID, Holder: holder, Window: in.Window, Visit: in.Visit})
	if err != nil {
		return err
	}
	if ok, why := judge.TakeVerdict(f); !ok {
		// 거절 계측에 그 순간 쥔 대화의 끝 관측을 싣는다(판정은 이미 끝났다 - 끝은 판정 재료가 아니다).
		m, err := s.measureTakeRefusal(ctx, t, holder, f, why)
		if err != nil {
			return err
		}
		return &TakeRefusedError{Why: why, Project: in.Project, Item: in.ItemID, end: m}
	}
	// D. 회수 인가 - 사람 회수와 같은 함수(대체가 아니라 더한 관문이다).
	if err := s.authorizeReclaimTx(ctx, t, req.who, holder, "claim take"); err != nil {
		return err
	}

	// E. 반납 · 판단 · 성공 사건(업무 Tx 안 - 뒤에서 되감기면 함께 사라진다).
	stamps, err := t.VisitStamps(f.HolderLatest.Seq)
	if err != nil {
		return err
	}
	w := reclaimWrite{Project: req.proj.ID, Item: in.ItemID, Holder: holder, Reason: takeReleaseReason, Since: cur.At, Who: req.who, Now: now,
		Take: &takeEvidence{Requester: in.SessionID, VisitH: f.HolderLatest.Seq, VisitR: f.Current.Seq, LeftAt: stamps.LeftAt, SignalAt: stamps.SignalAt}}
	if _, err := reclaimTx(t, w); err != nil {
		return err
	}
	if err := t.LogClaimTake(store.ClaimTake{Project: req.proj.ID, Item: in.ItemID, Holder: holder, Requester: in.SessionID,
		Round: store.RoundOf(cur), VisitH: f.HolderLatest.Seq, VisitR: f.Current.Seq, Who: req.who}); err != nil {
		return err
	}

	// F · G. 다시 판정하면 새 선점이어야 한다 - 그 갈래를 일반 지정 pick 과 같은 함수로 탄다(관문 거절이면 위 쓰기까지 통째로 되감긴다).
	v, cur2, fresh, err := claimVerdictUnderLock(t, req.proj.ID, in.ItemID, cw)
	if err != nil {
		return err
	}
	if !v.OK || v.Resume {
		return fmt.Errorf("넘겨받기: 반납 뒤 선점 판정이 새 선점이 아니다(%s)", v.Reason)
	}
	if err := s.claimUnderLock(ctx, t, req.proj, pin, pre.live, pre.selfCC, now, lockedVerdict{v: v, cur: cur2, fresh: fresh}, got); err != nil {
		return err
	}
	tf, err := takenFrom(t, req.proj.ID, holder, f.HolderCC)
	if err != nil {
		return err
	}
	*from = tf
	return nil
}

// takeLive 는 잠금 밖에서 먼저 읽은 살아 있는 세션 목록 · 내 대화 id 다(item.claim 사건의 overlaps 계측 재료 - takeLiveBefore).
type takeLive struct {
	live   []judge.LiveSession
	selfCC string
}

// takeLiveBefore 는 넘겨받기의 잠금 밖 겹침 재료를 읽는다 - 지정 pick(pickExplicit)과 같은 읽기(관문이 판정한 프로젝트의
// liveOverlapSessions)다. 읽기뿐이고 실패하면 빈 값이다(관문 거절 · 없는 프로젝트는 잠금 안에서 같은 관문이 다시 낸다).
func (s *Service) takeLiveBefore(ctx context.Context, in TakeInput, now time.Time) takeLive {
	project, err := s.GateTargetProject(ctx, in.SessionID, in.Project)
	if err != nil {
		return takeLive{}
	}
	proj, err := s.st.GetProject(ctx, project)
	if err != nil {
		return takeLive{}
	}
	live, selfCC, err := s.liveOverlapSessions(ctx, proj, in.SessionID, now, &derive{})
	if err != nil {
		return takeLive{}
	}
	return takeLive{live: live, selfCC: selfCC}
}

// takeRequester 는 요청 쪽 관문을 지난 값이다: 다시 잰 주체 · 관문이 판정한 프로젝트.
type takeRequester struct {
	who  auth.Principal
	proj model.Project
}

// takeRequesterUnderLock 은 요청 쪽 관문(A1 ~ A6)이다 - 쥔 선점을 보기 전에 전부 잰다. 거절 사유는 TakeRefusedError, 없는 카드 · 프로젝트는
// 404, 사라진 자격증명은 401(auth.ErrActorGone), 범위 밖은 워크스페이스 관문의 거절 그대로다. 넘겨받기 쓰기(takeUnderLock)와 일반 pick 409 의
// 넘겨받기 한 줄(markTakeable)이 이 하나를 지난다.
func (s *Service) takeRequesterUnderLock(ctx context.Context, t *store.Tx, in TakeInput, now time.Time) (takeRequester, error) {
	// A1 주체: 기기 토큰이고 지금도 살아 있다(TakeFacts 앞에서 따로 - 기기 토큰이 아니면 재료가 「남의 카드」로 접혀 other_device 로 보인다).
	p := principalOf(ctx)
	if p.Kind != auth.KindDevice {
		return takeRequester{}, takeRefused(judge.TakeNotDevice, in)
	}
	who, err := t.ActorNow(p, now)
	if err != nil {
		return takeRequester{}, err
	}
	// 요청 카드가 원장에 있다(명시했지만 없음 = 404 - 「남의 카드」와 가른다).
	sess, err := t.GetSession(in.SessionID)
	if err != nil {
		return takeRequester{}, err
	}
	rf, err := t.TakeFacts(store.TakeInput{Requester: in.SessionID, Window: in.Window, Visit: in.Visit})
	if err != nil {
		return takeRequester{}, err
	}
	// A2 요청 카드가 이 주체의 계정 · 기기 것.
	if !rf.RequesterOwned {
		return takeRequester{}, takeRefused(judge.TakeOtherDevice, in)
	}
	// A3 대화를 밝혔고 그것이 요청 카드의 원장 대화다(D0 의 WriterOf).
	if why := judge.TakeWriter(true, judge.WriterOf(judge.CardSession{ID: sess.ID, Machine: sess.MachineID, CC: sess.CCSessionID}, true,
		in.SessionCC)); why != "" {
		return takeRequester{}, takeRefused(why, in)
	}
	// A4 프로젝트 범위 - 이 Tx 의 값으로(관문이 판정한 프로젝트로만 아래를 읽는다).
	if err := gateTarget(ctx, txScope{t}, in.SessionID, in.Project); err != nil {
		return takeRequester{}, err
	}
	proj, err := t.GetProject(in.Project)
	if err != nil {
		return takeRequester{}, err
	}
	// A5 · A6 · A7 창 증명 · 지금 방문 · 요청이 댄 방문.
	if why := judge.TakeRequester(rf); why != "" {
		return takeRequester{}, takeRefused(why, in)
	}
	return takeRequester{who: who, proj: proj}, nil
}

// takenFrom 은 넘겨준 카드의 응답 몫이다(워크트리 끝 이름 · 대화 꼬리 · 남은 레인 · 살아 있는 줄 행 - 같은 Tx).
func takenFrom(t *store.Tx, project, holder, holderCC string) (*TakenFrom, error) {
	out := &TakenFrom{Card: holder}
	if len(holderCC) > 8 {
		out.HolderCCTail = holderCC[len(holderCC)-8:]
	} else {
		out.HolderCCTail = holderCC
	}
	switch sess, err := t.GetSession(holder); {
	case err == nil:
		out.Worktree = store.WorktreeTail(sess.Worktree)
	case !errors.Is(err, store.ErrNotFound):
		return nil, err
	}
	holds, err := t.ListHeld(project)
	if err != nil {
		return nil, err
	}
	for _, h := range holds {
		if h.SessionID == holder {
			out.Lanes = append(out.Lanes, h.Resource)
		}
	}
	switch _, err := t.LiveLandingRow(project, holder); {
	case err == nil:
		out.Queued = true
	case !errors.Is(err, store.ErrNotFound):
		return nil, err
	}
	return out, nil
}

// markTakeable 은 일반 pick 의 남의 선점 거절(claim_held)에 넘겨받기 한 줄을 붙일지 잰다(표시 전용): 요청이 창 좌표 · 방문을 실었고, 넘겨받기와
// 같은 관문(takeRequesterUnderLock · judge.TakeVerdict)이 이 Tx 의 재료로 설 때만이다. 판정 재료를 못 읽으면 줄 없이 원래 거절 그대로다
// (표시가 거절을 바꾸지 않는다). 늘 받은 err 를 돌려준다.
func (s *Service) markTakeable(ctx context.Context, t *store.Tx, in PickInput, held *store.ClaimHeldError) error {
	err := error(held)
	if in.Window.Window == "" || in.Visit <= 0 || held.Sibling || held.SameCard || held.Undisclosed {
		return err
	}
	tin := TakeInput{Project: in.Project, SessionID: in.SessionID, SessionCC: in.SessionCC, ItemID: in.ItemID, Window: in.Window, Visit: in.Visit}
	if _, rerr := s.takeRequesterUnderLock(ctx, t, tin, s.now()); rerr != nil {
		return err
	}
	f, ferr := t.TakeFacts(store.TakeInput{Requester: in.SessionID, Holder: held.Holder, Window: in.Window, Visit: in.Visit})
	if ferr != nil {
		return err
	}
	held.Takeable, _ = judge.TakeVerdict(f)
	return err
}

// PredecessorClaim 은 이 창의 앞 방문 대화가 쥔 선점 하나와 그 넘겨받기 판정이다(SessionResult.PredecessorClaims). Refused 가 비면 이 카드로
// 넘겨받기가 선다(칠 명령 judge.TakeCommand). judge.TakeOutOfScope 면 판정은 서는데 그 프로젝트가 이 카드의 범위 밖이라 그 프로젝트
// 디렉토리에서 친다. 그 밖이면 넘겨받기 거절 사유 코드다(줄은 judge.TakeRefusal 의 사유만 - 묻지 않은 배너는 회수 명령을 싣지 않는다).
type PredecessorClaim struct {
	store.ConversationClaim
	Refused string `json:"refused,omitempty"`
}

// predecessorClaims 는 카드 sess 가 대화 cc 로 창 w 의 방문 visit 에 막 들어온 지금, 그 창의 앞 방문 대화들의 카드가 쥔 선점마다 넘겨받기
// 판정이다(표시 전용 - 읽기 스냅숏이라 쓰기 0, 넘겨받기 쓰기는 잠금 안에서 다시 잰다). 판정은 넘겨받기 쓰기(takeRequesterUnderLock ·
// takeUnderLock)와 같은 함수를 지난다: A1 · A3(judge.TakeWriter - 기기 토큰 · 이 열기가 밝힌 대화 cc 가 카드의 원장 대화. 이 열기가 방금
// 그 cc 로 카드를 열었으므로 A3 은 여기서 늘 서고 실제로 가르는 것은 A1 이다 - 쓰기 경로와 같은 입력을 넘겨 두 자리가 갈라지지 않게 한다),
// 재료 store.Tx.TakeFacts, A2 · A5 ~ A7(judge.TakeRequester), 쥔 쪽(judge.TakeVerdict), 그리고 A4 범위 관문(gateTarget - 대상 프로젝트마다
// 한 번, 같은 스냅숏). 요청 쪽이 서지 않으면 아무것도 내지 않는다(넘겨받을 길이 없다). 이 창의 앞 대화가 아닌 선점
// (judge.TakeNotPredecessor - 다른 기기 · 다른 계정 · 다른 곳에서 다시 열린 대화)은 말하지 않는다. 판정이 서도 범위 관문이 거절하면
// judge.TakeOutOfScope 다 - 이 카드로 친 넘겨받기는 그 관문에서 거절되므로 「여기서 친다」로 싣지 않는다.
func (s *Service) predecessorClaims(ctx context.Context, sess model.Session, cc string, w store.LaunchWindow, visit int64) ([]PredecessorClaim, error) {
	p := principalOf(ctx)
	card := judge.CardSession{ID: sess.ID, Machine: sess.MachineID, CC: sess.CCSessionID}
	if judge.TakeWriter(p.Kind == auth.KindDevice, judge.WriterOf(card, true, cc)) != "" {
		return nil, nil
	}
	var out []PredecessorClaim
	err := s.st.ReadSnapTx(ctx, func(t *store.Tx) error {
		cs, err := t.WindowPredecessorClaims(sess.ID, w.Window, visit)
		if err != nil || len(cs) == 0 {
			return err
		}
		why := map[string]string{} // 쥔 카드 → 판정(빈 글이면 선다) - 판정 재료는 카드마다 같다
		reach := map[string]bool{} // 대상 프로젝트 → 이 카드의 범위 안인가(A4) - 프로젝트마다 같다
		for _, c := range cs {
			v, seen := why[c.Card]
			if !seen {
				f, err := t.TakeFacts(store.TakeInput{Requester: sess.ID, Holder: c.Card, Window: w, Visit: visit})
				if err != nil {
					return err
				}
				if judge.TakeRequester(f) != "" {
					out = nil
					return nil
				}
				_, v = judge.TakeVerdict(f)
				why[c.Card] = v
			}
			if judge.TakeNotPredecessor(v) {
				continue
			}
			if v == "" {
				in, seen := reach[c.Project]
				if !seen {
					var rerr *RefusedError
					switch err := gateTarget(ctx, txScope{t}, sess.ID, c.Project); {
					case err == nil:
						in = true
					case errors.As(err, &rerr) && rerr.What == "project":
					default:
						return err
					}
					reach[c.Project] = in
				}
				if !in {
					v = judge.TakeOutOfScope
				}
			}
			out = append(out, PredecessorClaim{ConversationClaim: c, Refused: v})
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}
