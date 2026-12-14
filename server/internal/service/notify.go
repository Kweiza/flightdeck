package service

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/board"
	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/store"
)

// 알림 원장의 읽기 · 손 확인(GET/POST /api/v1/notifications · GET /api/v1/inbox?view=notifications · 꼬리의 notify 칸). 쓰기 자리
// (사람 동작 · 새 카드 · 담당자 · 닫을 차례)와 자동 확인(처리 흔적)은 그 쓰기의 트랜잭션 안이다(store 의 Tx.Notify · NotifyTrace).
//
// ★ 인가는 하나다(CanUseNotifications): 알림은 **계정**의 것이라 계정에 묶인 기기 토큰만 읽고 친다. 판정은 본문 · 대상 조회 **전**이다 -
// 거절된 주체는 알림이 있는지조차 모른다. 남의 알림과 없는 알림은 둘 다 404 다(받는 계정의 대상 범위에서만 찾는다).

// CodeNotificationForbidden 은 알림 표면 거절(403)의 코드다.
const CodeNotificationForbidden = "notification_forbidden"

// 목록 상한.
const (
	NotifyListDefault = 50
	NotifyListMax     = 200
	// InboxNotifyMax · InboxReturnedMax · InboxHumanNoteMax 는 새 수신함(view=notifications)의 칸별 상한이다.
	InboxNotifyMax    = 20
	InboxReturnedMax  = 50
	InboxHumanNoteMax = 30
	// inboxCardNoteMax 는 돌아온 카드 하나에 싣는 사람 노트 수다.
	inboxCardNoteMax = 5
)

// NotifyStateUnacked · NotifyStateAll 은 목록의 state 값이다(스펙의 재접속 이름 하나 - unacked 가 기본값).
const (
	NotifyStateUnacked = "unacked"
	NotifyStateAll     = "all"
)

// CanUseNotifications 는 주체 p 가 알림 표면(목록 · 하나 · 손 확인 · 새 수신함 · 꼬리 셈)을 써도 되는가다. 순수 함수다.
// 계정에 묶인 기기 토큰만이다: 전환 주체(공용 토큰 · 무인증) · 화면 세션 · 부트스트랩 · 서버 안 호출은 받을 계정이 없거나 이 표면의
// 주인이 아니다.
func CanUseNotifications(p auth.Principal) SessionAuthz {
	if p.Kind == auth.KindDevice && p.AccountID != "" {
		return SessionAuthz{OK: true, Reason: "계정에 묶인 기기 토큰이다"}
	}
	return SessionAuthz{Reason: fmt.Sprintf("알림은 계정의 것이다 - %s 주체는 받을 계정이 없다(계정 기기 토큰으로: fd login)",
		clip(string(p.Kind), 32))}
}

// NotificationForbiddenError 는 CanUseNotifications 의 거절이다(403 notification_forbidden). 아무것도 읽기 전에 난다.
type NotificationForbiddenError struct{ Reason string }

func (e *NotificationForbiddenError) Error() string { return "알림 거절: " + e.Reason }

// notifyAccount 는 알림 표면의 주체 계정이다(인가를 지나야 비지 않는다).
func notifyAccount(ctx context.Context) (string, error) {
	p := principalOf(ctx)
	if v := CanUseNotifications(p); !v.OK {
		return "", &NotificationForbiddenError{Reason: v.Reason}
	}
	return p.AccountID, nil
}

// NotifyListQuery 는 알림 목록 물음이다. Project 가 비면 모든 프로젝트, 루트면 멤버까지다(notifyProjects).
type NotifyListQuery struct {
	Project string
	State   string // unacked(기본) · all
	Limit   int    // 0 이면 기본값
	Before  int64  // 0 보다 크면 이 번호보다 작은 것만(배타 경계)
}

// NotifyList 는 알림 목록 한 쪽이다. Unacked 는 같은 범위의 미확인 수 전부, More 는 이 쪽 뒤에 더 있는가, Next 는 다음 쪽의 before
// 값(이 쪽 마지막 번호 - 더 없으면 0)이다. 재접속 맞추기는 More 가 거짓일 때까지 읽는다.
type NotifyList struct {
	Notifications []model.Notification `json:"notifications"`
	Unacked       int                  `json:"unacked"`
	More          bool                 `json:"more"`
	Next          int64                `json:"next"`
}

// NotifyQueryError 는 목록 물음의 잘못이다(400 bad_query).
type NotifyQueryError struct{ Reason string }

func (e *NotifyQueryError) Error() string { return "알림 목록 물음: " + e.Reason }

// normalized 는 물음을 다듬고 잰다.
func (q NotifyListQuery) normalized() (NotifyListQuery, error) {
	q.Project, q.State = strings.TrimSpace(q.Project), strings.TrimSpace(q.State)
	switch q.State {
	case "":
		q.State = NotifyStateUnacked
	case NotifyStateUnacked, NotifyStateAll:
	default:
		return q, &NotifyQueryError{Reason: fmt.Sprintf("state 는 %s · %s 중 하나다(받은 값 %q)", NotifyStateUnacked, NotifyStateAll,
			clip(q.State, 32))}
	}
	switch {
	case q.Limit == 0:
		q.Limit = NotifyListDefault
	case q.Limit < 0 || q.Limit > NotifyListMax:
		return q, &NotifyQueryError{Reason: fmt.Sprintf("limit 은 1 이상 %d 이하다", NotifyListMax)}
	}
	if q.Before < 0 {
		return q, &NotifyQueryError{Reason: "before 는 0 이상이다"}
	}
	return q, nil
}

// notifyProjects 는 프로젝트 project 의 알림 범위다: 그 프로젝트, 워크스페이스 루트면 멤버까지(받는 세션 사다리의 ④ 와 같은 범위).
// 비면 모든 프로젝트(nil)다.
func (s *Service) notifyProjects(ctx context.Context, project string) ([]string, error) {
	if project == "" {
		return nil, nil
	}
	r, err := s.Roster(ctx, project)
	if err != nil {
		return nil, err
	}
	out := []string{project}
	if r.Active() && r.Root == project {
		for m := range r.Members {
			out = append(out, m)
		}
		slices.Sort(out[1:])
	}
	return out, nil
}

// ListNotifications 는 주체 계정의 알림 목록 한 쪽이다. 쓰지 않는다.
func (s *Service) ListNotifications(ctx context.Context, q NotifyListQuery) (NotifyList, error) {
	account, err := notifyAccount(ctx)
	if err != nil {
		return NotifyList{}, err
	}
	if q, err = q.normalized(); err != nil {
		return NotifyList{}, err
	}
	projects, err := s.notifyProjects(ctx, q.Project)
	if err != nil {
		return NotifyList{}, err
	}
	var out NotifyList
	err = s.st.ReadTx(ctx, func(r store.Reader) error {
		ns, err := store.NotificationsIn(ctx, r, store.NotifyQuery{Account: account, Projects: projects,
			Unacked: q.State == NotifyStateUnacked, Before: q.Before, Limit: q.Limit})
		if err != nil {
			return err
		}
		if len(ns) > q.Limit {
			ns, out.More = ns[:q.Limit], true
		}
		if err := s.withDelivery(ctx, r, account, ns); err != nil {
			return err
		}
		out.Notifications = ns
		if out.More {
			out.Next = ns[len(ns)-1].ID
		}
		out.Unacked, err = store.UnackedCountIn(ctx, r, account, projects)
		return err
	})
	if err != nil {
		return NotifyList{}, err
	}
	return out, nil
}

// GetNotification 은 주체 계정의 알림 하나다. 남의 알림 · 없는 알림은 둘 다 store.ErrNotFound(404)다.
func (s *Service) GetNotification(ctx context.Context, id int64) (model.Notification, error) {
	account, err := notifyAccount(ctx)
	if err != nil {
		return model.Notification{}, err
	}
	var n model.Notification
	err = s.st.ReadTx(ctx, func(r store.Reader) error {
		var e error
		if n, e = store.NotificationIn(ctx, r, account, id); e != nil {
			return e
		}
		return s.withDeliveryOne(ctx, r, account, &n)
	})
	return n, err
}

// withDeliveryOne 은 알림 하나의 전달 칸을 제자리에서 채운다(withDelivery 의 하나짜리).
func (s *Service) withDeliveryOne(ctx context.Context, r store.Reader, account string, n *model.Notification) error {
	one := []model.Notification{*n}
	if err := s.withDelivery(ctx, r, account, one); err != nil {
		return err
	}
	*n = one[0]
	return nil
}

// withDelivery 는 받는 계정 account 몫 알림 ns 의 전달 칸(DeliveredAt · DeliveredRung · Delivery)을 같은 읽는 면 r 에서 그 계정 몫 시도로
// 채운다(judge.Delivery 하나 - 제자리에서 고친다). 시각은 서버 시계다.
func (s *Service) withDelivery(ctx context.Context, r store.Reader, account string, ns []model.Notification) error {
	if len(ns) == 0 {
		return nil
	}
	ids := make([]int64, len(ns))
	for i, n := range ns {
		ids[i] = n.ID
	}
	mat, err := store.NotificationAttemptsIn(ctx, r, account, ids)
	if err != nil {
		return err
	}
	now := s.now()
	for i := range ns {
		n := &ns[i]
		res := judge.Delivery(n.RingBy, judge.PlanTarget{CreatedAt: n.CreatedAt, Acked: n.AckedAt != nil, Handled: n.HandledAt != nil},
			store.PlanAttemptsOf(mat[n.ID].Attempts), now)
		n.DeliveredAt, n.DeliveredRung, n.Delivery = res.DeliveredAt, nil, res.Delivery
		if res.DeliveredAt != nil {
			rung := res.DeliveredRung
			n.DeliveredRung = &rung
		}
	}
	return nil
}

// NotifyAckResult 는 손 확인의 답이다. Unchanged 는 이미 확인 · 처리됨이라 안 바꿨다는 것이다(지금 값을 그대로 싣는다).
type NotifyAckResult struct {
	Notification model.Notification `json:"notification"`
	Unchanged    bool               `json:"unchanged"`
}

// NotifyAckInput 은 손 확인 하나다. SessionID 는 확인한 세션이다(비면 세션 없는 손 확인 - acked_session NULL, 관문을 안 잰다).
type NotifyAckInput struct {
	ID        int64
	SessionID string
	// SessionCC 는 이 요청을 만든 대화다(요청을 만들 때 본 그 세션 행의 cc - 비면 밝히지 않음, judge.WriterOf). 물은 차례 관문이 쓴 대화로 잰다.
	SessionCC string
}

// AckNotification 은 주체 계정 몫의 알림 id 를 손으로 확인한다(어느 기기에서든 - 계정의 것이다). 상태가 단조라 같은 요청의 재시도는
// 되돌릴 것이 없다(둘째부터 unchanged).
//
// 세션을 실었으면 세션 몫의 쓰기라 맨 앞에서 그 세션을 연 기기인가를 잰다(actOnSession - 없는 세션 404, 남의 기기 403). 그 뒤 한 Tx 안의
// 순서(DESIGN 「처리 확인의 차례」): ① 지금 주체 · 세션 재인가(잠금 안의 지금 주체로 같은 판정) → ② 계정 대상 확인(남의 알림 · 없는 알림
// 404 - 카드를 읽기 전이라 남의 알림 id 로 관문 재료를 엿보지 못한다) → ③ 관문(세션을 실었고, 그 알림이 카드의 지금 열린 물은 차례의 답
// (judge.TurnBound - 그 차례에 묶인 알림과 묶음 없는 옛 알림, 수신함 몫 · 계획기와 같은 집합)이며 아직 미확인일 때만 - 거절이면 409
// asker_only · handed_off, 아무것도 안 쓴다) → ④ 확인 쓰기.
func (s *Service) AckNotification(ctx context.Context, in NotifyAckInput) (NotifyAckResult, error) {
	if err := s.actOnSession(ctx, in.SessionID, "notification ack"); err != nil {
		return NotifyAckResult{}, err
	}
	if _, err := notifyAccount(ctx); err != nil {
		return NotifyAckResult{}, err
	}
	if s.afterGate != nil {
		s.afterGate() // 시험의 끼움 자리 - 잠금 밖 세션 인가를 지난 뒤 · 쓰기 Tx 앞
	}
	id := in.ID
	var out NotifyAckResult
	err := s.st.Tx(ctx, func(t *store.Tx) error {
		now, err := t.RequireActor(store.Actor{Principal: principalOf(ctx)}, s.now())
		if err != nil {
			return err
		}
		if v := CanUseNotifications(now); !v.OK { // 잠금 안의 지금 주체로 다시 잰다
			return &NotificationForbiddenError{Reason: v.Reason}
		}
		if in.SessionID != "" {
			sess, err := t.GetSession(in.SessionID)
			if err != nil {
				return err // 없음은 store 의 NotFound(404) 그대로다
			}
			if v := CanActOnSession(now, sess); !v.OK {
				return &SessionForbiddenError{What: "notification ack", SessionID: in.SessionID, Reason: v.Reason}
			}
		}
		ref, err := t.NotificationTargetOf(now.AccountID, id)
		if err != nil {
			return err
		}
		if in.SessionID != "" && ref.Open {
			asked, err := t.AskedTurn(ref.Project, ref.Item)
			if err != nil {
				return err
			}
			if judge.TurnBound(ref.Turn, asked) {
				if _, _, err := s.askerGate(ctx, t, judge.GateAck, ref.Project, ref.Item, in.SessionID, in.SessionCC, judge.GateWant{}); err != nil {
					return err
				}
			}
		}
		n, changed, err := t.AckNotification(now.AccountID, id, in.SessionID, s.now())
		if err != nil {
			return err
		}
		if err := s.withDeliveryOne(ctx, t.Reader(), now.AccountID, &n); err != nil {
			return err
		}
		out = NotifyAckResult{Notification: n, Unchanged: !changed}
		// 대화를 밝힌 쓰기는 그 대화의 떠난 뒤 신호로도 센다(넘겨받기의 holder_signaled 재료 - store.Tx.NoteWriteAfterLeave).
		if in.SessionID == "" {
			return nil
		}
		return t.NoteWriteAfterLeave(in.SessionID, in.SessionCC, s.now())
	})
	if err != nil {
		return NotifyAckResult{}, err
	}
	if !out.Unchanged {
		s.log.InfoContext(ctx, "알림 손 확인", "notification", id, "project", clip(out.Notification.Project, 64))
	}
	return out, nil
}

// InboxNotifyVersion 은 수신함 응답의 판이다(0.103 까지의 서버가 낸 옛 목록 꼴에는 version 칸이 없다 - 클라이언트가 둘을 가른다).
const InboxNotifyVersion = 2

// InboxNotifications 는 새 수신함(GET /api/v1/inbox?project=P&view=notifications)의 응답이다.
//   - Account: 주체 계정의 로그인 이름.
//   - Notifications: 주체 계정의 미확인 수 전부와 최근 미확인 InboxNotifyMax 개.
//   - Returned: 사람 차례에서 돌아온 열린 카드(사람 상태 human-done · human-ask, 옛 이름 포함)와 카드마다 최근 사람 노트.
//   - HumanNotes: 범위의 최근 사람 노트(board.IsHumanNote).
//   - Scope: 부른 대화(for_cc)로 가른 읽기의 범위(InboxScope). 가르지 않은 읽기에는 없다 - 옛 서버도 없다(새 fd 가 둘을 가른다).
type InboxNotifications struct {
	Version       int              `json:"version"`
	Project       string           `json:"project"`
	At            time.Time        `json:"at"`
	Account       string           `json:"account"`
	Notifications InboxNotifyPart  `json:"notifications"`
	Returned      []InboxReturned  `json:"returned"`
	HumanNotes    []InboxHumanNote `json:"human_notes"`
	Scope         *InboxScope      `json:"scope,omitempty"`
}

// InboxScope 는 부른 대화로 가른 수신함의 범위다(DESIGN 「처리 자격 관문」의 수신함 가르기).
//   - ForCC: 부른 대화의 cc 앞 8자(기계는 토큰의 기계다).
//   - Hidden: 살아 있는 다른 대화의 몫이라 숨긴 카드 수(읽은 범위 안 - 세 목록에서 겹치면 한 장).
//   - NoReceiver: 보인 카드 가운데 「받을 세션 없음 - pick 하면 맡는다」 카드 수(물은 세션 「없음」 · 유예 지남).
//   - Truncated: 몫을 가르려고 읽은 후보가 읽기 상한(InboxSplitReadMax)에 닿았다 - 안 보인 것이 없다는 뜻이 아니다.
//   - Unacked · HiddenNotifications: 읽은 범위의 미확인 알림 가운데 이 대화에 보이는 몫의 수와 숨긴(살아 있는 다른 대화 몫) 수다. 표시
//     상한 밖의 보이는 몫은 Unacked - len(items) 다. 알림 칸의 unacked 는 계정 전체 그대로다(다른 대화 몫 · 읽기 상한 밖 포함) - 둘을
//     섞어 「더 읽으라」고 하면 가르지 않는 길로 남의 몫을 집으러 간다.
//   - Queued · QueuedNotifications: 대기열 숨김(InboxQuery.HideQueue - 질의 queue=hide)으로 숨긴 「받을 세션 없음」 카드 수((project, item)
//     마다 한 번)와 그 카드의 몫을 따르는 미확인 알림 수다. 몫을 가른 뒤 · 표시 상한 앞에서 센다. 숨김을 안 실은 읽기에서는 0 이다(그 카드는
//     NoReceiver 묶음으로 보인다). Hidden · Unacked 와 겹치지 않는다.
type InboxScope struct {
	ForCC               string `json:"for_cc"`
	Split               bool   `json:"split"`
	Hidden              int    `json:"hidden"`
	NoReceiver          int    `json:"no_receiver"`
	Truncated           bool   `json:"truncated"`
	Unacked             int    `json:"unacked"`
	HiddenNotifications int    `json:"hidden_notifications"`
	Queued              int    `json:"queued"`
	QueuedNotifications int    `json:"queued_notifications"`
}

// InboxNotifyPart 는 새 수신함의 알림 칸이다.
type InboxNotifyPart struct {
	Unacked int                  `json:"unacked"`
	Items   []model.Notification `json:"items"`
}

// InboxReturned 는 사람 차례에서 돌아온 카드 하나다. Share 는 가른 읽기에서 부른 대화의 몫이다(mine · open · no_receiver -
// judge.InboxShare, 가르지 않은 읽기에는 없다).
type InboxReturned struct {
	Project    string           `json:"project"`
	Item       string           `json:"item"`
	Title      string           `json:"title"`
	HumanState string           `json:"human_state"`
	Notes      []InboxHumanNote `json:"notes"`
	Share      judge.Share      `json:"share,omitempty"`
	// Handed 는 그 카드의 열린 물은 차례가 넘기기로 정해졌다는 표지다(갈래 judge.HandedBoard · HandedPick - 빈 글이면 진입 기록의 물은 세션).
	// 넘겨받은 대화에는 그 차례의 앞 맥락이 없다 - 클라이언트가 「카드 본문 · 판단부터 읽어라」를 붙인다. 가르지 않는 열람은 비어 있다.
	Handed string `json:"handed,omitempty"`
}

// InboxHumanNote 는 사람 노트 하나다(보드가 세션 없이 남긴 고르기 · 했어 · 옮기기 · 댓글).
type InboxHumanNote struct {
	Project string    `json:"project"`
	Item    string    `json:"item"`
	Title   string    `json:"title"`
	Body    string    `json:"body"`
	At      time.Time `json:"at"`
}

// inboxNoteBodyMax 는 수신함에 싣는 노트 본문의 룬 상한이다.
const inboxNoteBodyMax = 400

// InboxSplitReadMax 는 가른 수신함이 목록마다 몫을 가르려고 읽는 후보의 상한이다(받는 세션 후보 읽기 store.DoorbellCandidateMax 와 같은
// 크기). 몫을 가른 **뒤에** 표시 상한(InboxNotifyMax · InboxReturnedMax · InboxHumanNoteMax)을 건다 - 최신 표시 상한만큼이 모두 남의 몫이어도
// 그 뒤의 내 답이 보인다.
const InboxSplitReadMax = 256

// InboxQuery 는 새 수신함 읽기 하나다. ForCC 는 부른 대화의 cc 다(비면 가르지 않는다 - 지금처럼 계정 · 프로젝트 전체). HideQueue 는
// 클라이언트가 대기열 숨김을 알아듣는다고 밝혔다는 표지다(질의 queue=hide - 가른 읽기에서만 뜻이 있다): 「받을 세션 없음」 몫의 카드 · 알림을
// 숨기고 수만 센다(InboxScope.Queued). 안 실은 요청(옛 CLI · 사람의 계정 열람)은 그 카드를 「pick 하면 맡는다」 묶음으로 그대로 받는다 -
// 숨김을 모르는 클라이언트에서 답이 말없이 빠지지 않게.
type InboxQuery struct {
	Project   string
	ForCC     string
	HideQueue bool
}

// InboxNotify 는 새 수신함을 읽는다. 쓰지 않는다.
//
// ★ 한 읽기 스냅숏이다(ReadTx 하나) - 알림 칸 · 돌아온 카드 · 사람 노트가 같은 시점의 원장을 말한다. 칸마다 필요한 행만 SQL 에서
// 상한까지 읽는다(카드 전체 · 선행 · 링크 전체는 안 읽는다).
//
// ★ ForCC 가 있으면 부른 대화(토큰의 기계, ForCC)의 몫으로 가른다: 카드마다 「그 대화가 지금 pick 하면」의 물은 차례 관문 판정
// (store.AskerGatesIn → judge.InboxShare)을 한 번 내고, 세 목록(돌아온 카드 · 지금 열린 물은 차례에 묶인 알림 · 그 카드의 사람 노트)에
// 같은 몫을 건다. 남의 몫은 숨기고 수만 센다. 차례 밖 · 옛 알림은 지금처럼 보인다. 몫을 먼저 가르고 표시 상한을 건다(InboxSplitReadMax).
// 그 (기계, cc)의 원장 세션 행이 하나도 없으면 404 다(「명시했지만 없음」 - 조회라 아무것도 안 쓴다).
func (s *Service) InboxNotify(ctx context.Context, q InboxQuery) (InboxNotifications, error) {
	account, err := notifyAccount(ctx)
	if err != nil {
		return InboxNotifications{}, err
	}
	project := strings.TrimSpace(q.Project)
	if project == "" {
		return InboxNotifications{}, &RefusedError{What: "inbox", Reason: "project 가 필요하다"}
	}
	projects, err := s.notifyProjects(ctx, project)
	if err != nil {
		return InboxNotifications{}, err
	}
	machine := principalOf(ctx).MachineID // 알림 표면은 계정의 기기 토큰만이다(CanUseNotifications) - 부른 대화의 기계는 그 토큰의 기계다
	out := InboxNotifications{Version: InboxNotifyVersion, Project: project, At: s.now(),
		Returned: []InboxReturned{}, HumanNotes: []InboxHumanNote{}}
	err = s.st.ReadTx(ctx, func(r store.Reader) error {
		var writer *judge.CardSession
		notifyRead, returnedRead, notesRead, more := InboxNotifyMax, InboxReturnedMax, InboxHumanNoteMax, 0
		if q.ForCC != "" {
			known, err := store.ConversationKnownIn(ctx, r, machine, q.ForCC)
			if err != nil {
				return err
			}
			if !known {
				return &store.NotFoundError{Kind: store.NFSession, ID: "for_cc=" + clip(q.ForCC, 64)}
			}
			writer = &judge.CardSession{Machine: machine, CC: q.ForCC}
			notifyRead, returnedRead, notesRead, more = InboxSplitReadMax, InboxSplitReadMax, InboxSplitReadMax, 1 // 하나 더 = 상한 닿음 표지
		}
		// 알림 읽기는 스스로 하나 더 읽는다(store.NotificationsIn - Limit+1) - 상한 닿음은 그 하나로 가른다.
		ns, err := store.NotificationsIn(ctx, r, store.NotifyQuery{Account: account, Projects: projects, Unacked: true, Limit: notifyRead})
		if err != nil {
			return err
		}
		cards, err := store.ReturnedCardsIn(ctx, r, projects, returnedLabels, returnedRead+more)
		if err != nil {
			return err
		}
		notes, err := store.RecentHumanNotesIn(ctx, r, projects, board.NoteMark, notesRead+more)
		if err != nil {
			return err
		}
		var split *inboxSplit
		if writer != nil {
			truncated := len(ns) > notifyRead || len(cards) > returnedRead || len(notes) > notesRead
			ns, cards, notes = ns[:min(len(ns), notifyRead)], cards[:min(len(cards), returnedRead)], notes[:min(len(notes), notesRead)]
			if split, err = s.splitInbox(ctx, r, writer, ns, cards, notes); err != nil {
				return err
			}
			split.hideQueue = q.HideQueue
			out.Scope = &InboxScope{ForCC: head8(q.ForCC), Split: true, Truncated: truncated}
		}
		// 몫을 먼저 가르고(남의 몫은 숨긴 카드로 센다 - 읽은 범위 전부를 잰다) 표시 상한은 보이는 줄에만 건다. 하나 더 읽은 것(더 있음
		// 표지) · 상한 밖은 버린다 - 알림의 수는 Unacked 가 말한다.
		shown := map[model.ItemRef]judge.Share{}
		visible := func(k model.ItemRef, sh judge.Share, room bool) bool {
			if !split.shows(sh) || !room {
				return false
			}
			if shown[k] != judge.ShareNoReceiver { // 카드의 「받을 세션 없음」 묶음은 그 카드의 어느 줄이 보여도 한 장이다
				shown[k] = sh
			}
			return true
		}
		for _, n := range ns {
			room := len(out.Notifications.Items) < InboxNotifyMax
			if split == nil {
				if room {
					out.Notifications.Items = append(out.Notifications.Items, n)
				}
				continue
			}
			sh := split.notification(n)
			switch {
			case sh == judge.ShareOthers:
				out.Scope.HiddenNotifications++
			case !split.shows(sh):
				out.Scope.QueuedNotifications++
			default:
				out.Scope.Unacked++
			}
			if visible(model.ItemRef{Project: n.Project, Item: n.Item}, sh, room) {
				out.Notifications.Items = append(out.Notifications.Items, n)
			}
		}
		if out.Notifications.Items == nil {
			out.Notifications.Items = []model.Notification{}
		}
		if err := s.withDelivery(ctx, r, account, out.Notifications.Items); err != nil {
			return err
		}
		if out.Notifications.Unacked, err = store.UnackedCountIn(ctx, r, account, projects); err != nil {
			return err
		}
		if out.Account, err = store.AccountLoginIn(ctx, r, account); err != nil {
			return err
		}
		for _, c := range cards {
			if board.HumanState(c.Labels) != board.HumanBack {
				continue
			}
			room := len(out.Returned) < InboxReturnedMax
			k := model.ItemRef{Project: c.Project, Item: c.Item}
			var sh judge.Share
			if split != nil {
				sh = split.card(k)
			}
			if split == nil && !room || split != nil && !visible(k, sh, room) {
				continue
			}
			card, err := inboxReturnedOf(ctx, r, c)
			if err != nil {
				return err
			}
			card.Share = sh
			if split != nil {
				card.Handed = split.gates[k].Open.Handed
			}
			out.Returned = append(out.Returned, card)
		}
		for _, n := range notes {
			room := len(out.HumanNotes) < InboxHumanNoteMax
			k := model.ItemRef{Project: n.Project, Item: n.Item}
			if split == nil && room || split != nil && visible(k, split.card(k), room) {
				out.HumanNotes = append(out.HumanNotes, humanNoteOf(n.Project, n.Item, n.Judgment))
			}
		}
		if split != nil {
			out.Scope.Hidden, out.Scope.Queued = len(split.hidden), len(split.queued)
			for _, sh := range shown {
				if sh == judge.ShareNoReceiver {
					out.Scope.NoReceiver++
				}
			}
		}
		return nil
	})
	if err != nil {
		return InboxNotifications{}, err
	}
	return out, nil
}

// inboxSplit 은 가른 수신함의 카드 몫이다(splitInbox): 카드마다의 관문 미리 보기와 알림마다의 차례 묶음. hidden 은 숨긴 남의 몫 카드,
// queued 는 대기열 숨김(hideQueue)으로 숨긴 「받을 세션 없음」 카드다.
type inboxSplit struct {
	gates     map[model.ItemRef]store.CardGate
	turns     map[int64]*int64
	hidden    map[model.ItemRef]bool
	hideQueue bool
	queued    map[model.ItemRef]bool
}

// card 는 카드 k 의 몫이다(judge.InboxShare). 남의 몫이면 숨긴 카드로, 대기열 숨김에서 「받을 세션 없음」이면 숨긴 대기열 카드로 센다 -
// 읽은 범위 전부에서 부르므로 표시 상한 앞에서 센다.
func (sp *inboxSplit) card(k model.ItemRef) judge.Share {
	sh := judge.InboxShare(sp.gates[k].Verdict)
	switch {
	case sh == judge.ShareOthers:
		sp.hidden[k] = true
	case !sp.shows(sh):
		sp.queued[k] = true
	}
	return sh
}

// shows 는 몫 sh 를 이 대화에 보이는가다: 남의 몫은 늘 숨기고, 「받을 세션 없음」은 대기열 숨김을 실은 읽기에서만 숨긴다.
func (sp *inboxSplit) shows(sh judge.Share) bool {
	return sh != judge.ShareOthers && !(sp.hideQueue && sh == judge.ShareNoReceiver)
}

// notification 은 알림 n 의 몫이다: 카드의 지금 열린 물은 차례에 묶인 알림과 묶음 없는 옛 알림(turn NULL - judge.TurnBound, 계획기가 카드의
// 지금 제한으로 울리는 것과 같은 집합)이 카드의 몫을 따르고, 차례 밖(0) · 끝난 차례의 알림은 지금처럼 보인다(ShareOpen). 차례 묶음을 못 읽은
// 알림(같은 스냅숏이라 없어야 한다)은 보인다 - 숨겨서 「없음」으로 만들지 않는다.
func (sp *inboxSplit) notification(n model.Notification) judge.Share {
	k := model.ItemRef{Project: n.Project, Item: n.Item}
	if bound, ok := sp.turns[n.ID]; !ok || !judge.TurnBound(bound, sp.gates[k].Open) {
		return judge.ShareOpen
	}
	return sp.card(k)
}

// splitInbox 는 세 목록의 카드 몫 재료를 같은 읽기 스냅숏에서 한 번에 읽는다: 카드 (project, item) 마다 부른 대화 writer 가 지금 pick
// 하면의 관문 판정(store.AskerGatesIn - 쓰기 관문과 같은 판정 · 같은 재료 규칙), 알림마다 차례 묶음. 시계는 서버 시계다.
func (s *Service) splitInbox(ctx context.Context, r store.Reader, writer *judge.CardSession, ns []model.Notification,
	cards []store.ReturnedCard, notes []store.HumanNoteRow) (*inboxSplit, error) {
	var keys []model.ItemRef
	ids := make([]int64, 0, len(ns))
	for _, n := range ns {
		keys = append(keys, model.ItemRef{Project: n.Project, Item: n.Item})
		ids = append(ids, n.ID)
	}
	for _, c := range cards {
		keys = append(keys, model.ItemRef{Project: c.Project, Item: c.Item})
	}
	for _, n := range notes {
		keys = append(keys, model.ItemRef{Project: n.Project, Item: n.Item})
	}
	gates, err := store.AskerGatesIn(ctx, r, judge.GatePick, keys, judge.GateWriter{Conv: writer}, writer.Machine, s.now())
	if err != nil {
		return nil, err
	}
	turns, err := store.NotificationTurnsIn(ctx, r, ids)
	if err != nil {
		return nil, err
	}
	return &inboxSplit{gates: gates, turns: turns, hidden: map[model.ItemRef]bool{}, queued: map[model.ItemRef]bool{}}, nil
}

// returnedLabels 는 돌아온 카드를 SQL 에서 고르는 사람 상태 꼬리표다(새 이름과 옛 철자 - board.HumanState 가 HumanBack 으로 읽는 것 전부).
var returnedLabels = statusSpellings(judge.StatusHumanDone, judge.StatusHumanAsk)

// statusSpellings 는 상태 꼬리표 names 와 그 옛 철자(judge.WireName - 다르면)를 SQL 거름용으로 늘어놓는다.
func statusSpellings(names ...string) []string {
	var out []string
	for _, n := range names {
		out = append(out, n)
		if old := judge.WireName(n); old != n {
			out = append(out, old)
		}
	}
	return out
}

// inboxReturnedOf 는 돌아온 카드 c(board.HumanState == HumanBack - 보드의 사람 상태 판정 한 벌)의 수신함 줄과 카드의 최근 사람 노트다.
func inboxReturnedOf(ctx context.Context, r store.Reader, c store.ReturnedCard) (InboxReturned, error) {
	js, err := store.HumanNotesOfCard(ctx, r, c.Project, c.Item, board.NoteMark, inboxCardNoteMax)
	if err != nil {
		return InboxReturned{}, err
	}
	card := InboxReturned{Project: c.Project, Item: c.Item, Title: c.Title, HumanState: backStateName(c.Labels), Notes: []InboxHumanNote{}}
	for _, j := range js {
		card.Notes = append(card.Notes, humanNoteOf(c.Project, c.Item, j))
	}
	return card, nil
}

// backStateName 은 돌아온 카드(board.HumanState == HumanBack)의 사람 상태 이름(새 이름)이다 - 했어가 맡긴 일보다 먼저다(HumanState 와 같은 순).
func backStateName(labels []string) string {
	for _, want := range []string{judge.StatusHumanDone, judge.StatusHumanAsk} {
		for _, l := range labels {
			if judge.CanonStatus(l) == want {
				return want
			}
		}
	}
	return ""
}

func humanNoteOf(project, item string, j model.Judgment) InboxHumanNote {
	return InboxHumanNote{Project: project, Item: item, Title: j.Title, Body: board.ClipRunes(j.Body, inboxNoteBodyMax), At: j.At}
}

// NotifyTail 은 꼬리 한 줄의 재료다(/notices · board 의 IncludeNotes 응답의 notify 칸): 미확인 수, 또는 못 셌다는 표지. 칸이 없으면
// (nil) 꼬리 줄도 없다.
type NotifyTail struct {
	Unacked int  `json:"unacked"`
	Unread  bool `json:"unread,omitempty"`
}

// NotifyTailOf 는 주체 계정의 프로젝트 project 범위 미확인 수다 - 부른 세션 session 이 띄움 기록상 사람이 띄운 조정 세션일 때만이다.
// 셈이 실패해도 오류를 올리지 않고 Unread 표지를 낸다 - 꼬리의 한 줄이 응답 전체를 실패로 만들면 안 된다(그 실패는 경고 로그로 남는다).
//
// ★ 받는 쪽을 좁힌다: 알림을 처리하는 것은 사람이 띄운 조정 세션이다(그 세션이 fd inbox 를 읽고 pick 뒤 처리한다). 같은 계정의 작업자
// 세션(무인 · 다른 하네스)에 줄을 실으면 맡은 카드 하나만 할 작업자가 수신함을 읽고 남의 카드를 집으러 간다. 그래서 칸은 셋이 다
// 맞을 때만 싣는다: 알림 표면을 쓰는 주체(CanUseNotifications), 그 세션이 이 기기의 세션, 띄움 기록이 조정 세션(judge.LaunchedCoordinator
// - 하네스 claude · launched_attended 참). 세션을 안 실은 부름(옛 fd · MCP)과 없는 세션은 칸이 없다.
func (s *Service) NotifyTailOf(ctx context.Context, project, session string) *NotifyTail {
	p := principalOf(ctx)
	session = strings.TrimSpace(session)
	if !CanUseNotifications(p).OK || session == "" {
		return nil
	}
	projects, err := s.notifyProjects(ctx, project)
	if err != nil {
		s.log.WarnContext(ctx, "꼬리의 미확인 알림을 못 셌다", "project", clip(project, 64), "error", err.Error())
		return &NotifyTail{Unread: true}
	}
	var out *NotifyTail
	err = s.st.ReadTx(ctx, func(r store.Reader) error {
		machine, harness, attended, found, err := store.LaunchedSessionIn(ctx, r, session)
		if err != nil || !found || machine != p.MachineID || !judge.LaunchedCoordinator(harness, attended) {
			return err
		}
		n, err := store.UnackedCountIn(ctx, r, p.AccountID, projects)
		if err != nil {
			return err
		}
		out = &NotifyTail{Unacked: n}
		return nil
	})
	if err != nil {
		s.log.WarnContext(ctx, "꼬리의 미확인 알림을 못 셌다", "project", clip(project, 64), "error", err.Error())
		return &NotifyTail{Unread: true}
	}
	return out
}
