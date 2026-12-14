package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/judge"
)

// 선점 주인 판정의 재료 읽기 - 판정은 judge.OwnerWriter.Owner 하나이고 여기는 IO 만 한다(DESIGN 「선점의 주인은 대화다」). 지목
// 연산(ClaimItem 의 재개 · ReleaseClaim · FinishItemAs · 부모 닫을 차례 ParentTurnOf)과 service 의 pick 점유 판정 · leave 가 ClaimOwned 하나를
// 지나고, 물은 차례 관문은 같은 재료(ownerCardIn · OwnerAuthOf)로 GateInput 을 채운다. 같은 대화의 다른 카드가 쥔 선점을 보여 주는 읽기는
// siblingClaims 하나다(배너 · 보드 · finish 응답 · Stop 처방 · 추천 사유).

// ClaimWriter 는 선점을 다루는 쓰기 쪽이다: 쓴 카드(세션 id), 요청이 밝힌 대화(session_cc - 비면 밝히지 않음, judge.WriterOf), 잠금 뒤
// 시각(주체를 다시 잴 때의 시각 - 영값이면 지금). 주체는 이 Tx 의 ctx 에서 읽는다(Tx.principal).
type ClaimWriter struct {
	Session string
	CC      string
	At      time.Time
}

// ClaimOwnership 은 Tx.ClaimOwned 의 답이다: 쓰기와 선점의 관계(judge.ClaimOwner - Owns · ClaimSelf · ClaimSibling)와, 쥔 카드의 워크트리
// 끝 이름(표시 전용 - 형제 카드가 쥔 선점의 pick 거절 · 닫기 거절과 형제 leave 의 **응답에만** 싣는다: 사유 · 판단 본문 같은 공유 기록에는
// 안 넣는다(judge.WorktreeNote 의 ★). 판정 재료가 아니다), 그리고 Undisclosed(표시 전용 - 요청이 대화를
// 밝히지 않아 남으로 잰 선점이 밝혔다면 형제였다: judge.OwnerWriter.SiblingIfDisclosed. 닫기(leave · finish) 거절이 회수 대신 다른 길을
// 안내한다).
type ClaimOwnership struct {
	judge.ClaimOwner
	HolderWorktree string
	Undisclosed    bool
}

// ownerRow 는 주인 판정 열쇠 한 장과 그 카드의 워크트리(표시 전용)다.
type ownerRow struct {
	judge.OwnerCard
	Worktree string
}

// ownerRowIn 은 읽는 면 q 에서 세션 행 id 의 주인 판정 열쇠(id · 지금 기계 · 지금 cc · 연 계정)와 워크트리다. 원장에 없으면 ok 가 거짓이다
// (오류가 아니다).
func ownerRowIn(ctx context.Context, q Reader, id string) (ownerRow, bool, error) {
	out := ownerRow{OwnerCard: judge.OwnerCard{CardSession: judge.CardSession{ID: id}}}
	var account sql.NullString
	switch err := q.QueryRowContext(ctx, `SELECT machine_id, cc_session_id, account_id, worktree FROM session WHERE id = ?`, id).
		Scan(&out.Machine, &out.CC, &account, &out.Worktree); {
	case errors.Is(err, sql.ErrNoRows):
		return ownerRow{}, false, nil
	case err != nil:
		return ownerRow{}, false, fmt.Errorf("세션의 대화 조회 실패(session=%q): %w", clip(id, 64), err)
	}
	out.Account = str(account)
	return out, true, nil
}

// ownerCardIn 은 ownerRowIn 의 판정 열쇠만이다. 대화 열쇠 읽기(sessionConversationIn)도 이 한 문장이다.
func ownerCardIn(ctx context.Context, q Reader, id string) (judge.OwnerCard, bool, error) {
	row, ok, err := ownerRowIn(ctx, q, id)
	return row.OwnerCard, ok, err
}

// WorktreeTail 은 워크트리 경로의 끝 이름이다(표시 전용). 경로는 클라이언트 기기의 것이라 서버 OS 의 구분자로 자르지 않는다 - '/' 와 '\'
// 둘 다 끊는다(리눅스 서버가 윈도우 클라이언트의 `C:\…` 를 통째로 싣지 않게). 순수 함수다.
func WorktreeTail(p string) string {
	p = strings.TrimRight(p, `/\`)
	if i := strings.LastIndexAny(p, `/\`); i >= 0 {
		return p[i+1:]
	}
	return p
}

// OwnerAuthOf 는 주체 p 의 계정 소유 선점 몫이다: 기기 토큰이면 그 계정 · 기계, 그 밖 주체(공용 토큰 · 무인증 · 화면 세션 · 서버 안
// 호출)는 영값이다. 순수 함수다. 쓰기는 Tx 안에서 다시 잰 주체로 부른다(ownerAuth) - 표시 읽기는 요청 주체로 부른다.
func OwnerAuthOf(p auth.Principal) judge.OwnerAuth {
	if p.Kind != auth.KindDevice {
		return judge.OwnerAuth{}
	}
	return judge.OwnerAuth{Account: p.AccountID, Machine: p.MachineID}
}

// ownerAuth 는 이 Tx 의 주체를 쓰기 잠금 안에서 다시 잰(ActorNow) 몫이다. 기기 토큰이 아닌 주체는 읽지 않고 영값이다. 계정이 꺼졌거나 기기
// 토큰이 갈렸거나 철회됐으면 auth.ErrActorGone 을 **그대로** 낸다 - 빈 주체로 접으면 같은 카드 예외로 떨어져 사라진 자격증명의 놓기가
// 커밋된다. 읽기 오류도 오류다.
func (t *Tx) ownerAuth(at time.Time) (judge.OwnerAuth, error) {
	p := t.principal()
	if p.Kind != auth.KindDevice {
		return judge.OwnerAuth{}, nil
	}
	if at.IsZero() {
		at = time.Now()
	}
	now, err := t.ActorNow(p, at)
	if err != nil {
		return judge.OwnerAuth{}, err
	}
	return OwnerAuthOf(now), nil
}

// ClaimOwned 는 쓰기 w 와 카드 holder 가 쥔 선점의 관계다(judge.OwnerWriter.Owner). 재료(쓴 카드 행 · 쥔 카드 행 · 다시 잰 주체)는 이
// Tx(쓰기 잠금) 안에서 읽는다 - 잠금 밖 값으로 판정하지 않는다. holder 가 비면(선점 없음) ClaimOther 다. 읽기 오류 · 사라진 주체는
// 오류다(못 읽은 것을 「남의 것」으로 접지 않는다 - 부른 쓰기 전체가 되감긴다).
func (t *Tx) ClaimOwned(holder string, w ClaimWriter) (ClaimOwnership, error) {
	if holder == "" {
		return ClaimOwnership{}, nil
	}
	row, ok, err := ownerRowIn(t.ctx, t.tx, w.Session)
	if err != nil {
		return ClaimOwnership{}, err
	}
	held := row
	if holder != w.Session {
		if held, _, err = ownerRowIn(t.ctx, t.tx, holder); err != nil {
			return ClaimOwnership{}, err
		}
	}
	by, err := t.ownerAuth(w.At)
	if err != nil {
		return ClaimOwnership{}, err
	}
	writer := judge.OwnerWriter{GateWriter: judge.WriterOf(row.CardSession, ok, w.CC), Account: row.Account, Auth: by}
	return ClaimOwnership{ClaimOwner: writer.Owner(held.OwnerCard), HolderWorktree: WorktreeTail(held.Worktree),
		Undisclosed: writer.SiblingIfDisclosed(held.OwnerCard)}, nil
}

// ConversationClaim 은 같은 대화의 다른 카드가 쥔 선점 하나다 - 배너 · 보드 · finish 응답의 「같은 대화의 다른 카드가 쥔 선점」 별도 칸이다
// (카드의 선점 목록 ClaimedItemsLabeled 는 fd close · 종료 훅의 닫기 가드가 쓰므로 넓히지 않는다).
type ConversationClaim struct {
	Project string `json:"project"`
	Item    string `json:"item"`
	// Label 은 화면 표기다 - 부른 카드의 프로젝트와 다르면 project/item(ClaimedItemsLabeled 와 같은 어법).
	Label string `json:"label"`
	// Card 는 그 선점을 집은 카드(세션 id)다. 선점 행은 그 카드에 그대로 있다.
	Card string `json:"card"`
	// Worktree 는 집은 카드의 워크트리 끝 이름이다(표시 전용 - 그 기기의 로컬 경로라 판정 재료가 아니다).
	Worktree string `json:"worktree,omitempty"`
}

// OtherProject 는 그 선점이 부른 카드의 프로젝트 밖인가다(Label 이 project/item). 그 선점은 이 카드의 좌표로 finish · leave 하지 못할 수 있다
// (대상 프로젝트 관문 - 워크스페이스 명부) - 화면이 「여기서」를 붙이지 않는다.
func (c ConversationClaim) OtherProject() bool { return c.Label != c.Item }

// ConversationClaimsMax 는 같은 대화 선점 읽기(siblingClaims)가 한 번에 읽는 후보 행의 상한이다. 넘으면 오류다(잘린 목록을 「전부」로 내지
// 않는다).
var ConversationClaimsMax = 200

// siblingClaimsSQL 은 카드 me 와 같은 (기계, cc)의 다른 카드의 선점 후보다(색인 session_by_conversation). 첫 %s 는 반납 조건, 둘째는
// 프로젝트 조건(없으면 참)이다. 주인 판정은 Go 의 judge.OwnerWriter.Owner 가 한다 - SQL 은 대화 열쇠 · 프로젝트로 후보를 좁힐 뿐이다.
const siblingClaimsSQL = `SELECT c.project, c.item_id,
	CASE WHEN c.project = ? THEN c.item_id ELSE c.project || '/' || c.item_id END AS name,
	s.id, s.machine_id, s.cc_session_id, s.account_id, s.worktree
	FROM session s JOIN claim c ON c.session_id = s.id AND %s
	WHERE s.machine_id = ? AND s.cc_session_id = ? AND s.id <> ? AND %s
	ORDER BY name, c.project LIMIT ?`

// siblingClaims 는 카드 sessionID 와 같은 대화의 **다른** 카드가 쥔(released 가 nil 이 아니면 그 시각 뒤 반납한) 선점 가운데, 부른 주체
// by(OwnerAuthOf)에게 그 카드가 형제(judge.ClaimSibling - 지목 연산의 판정과 같은 함수)인 것이다. project 가 차면 그 프로젝트만이다. 카드
// 자신의 선점은 안 낸다. 표시용 읽기다 - 쓰기는 그 Tx 안에서 다시 잰다. 대화는 카드의 원장 cc 다(카드 행이 스스로의 증명이다). 기기 토큰이
// 아닌 주체 · 원장에 없는 카드는 빈 목록이다. 상한(ConversationClaimsMax)을 넘으면 오류다.
func (s *Store) siblingClaims(ctx context.Context, sessionID string, by judge.OwnerAuth, project string, released *time.Time) ([]ConversationClaim, error) {
	me, ok, err := ownerCardIn(ctx, s.db, sessionID)
	if err != nil || !ok || by.Account == "" {
		return nil, err
	}
	var home string
	if err := s.db.QueryRowContext(ctx, `SELECT project FROM session WHERE id = ?`, sessionID).Scan(&home); err != nil {
		return nil, fmt.Errorf("카드의 프로젝트 조회 실패(session=%q): %w", clip(sessionID, 64), err)
	}
	cond, args := `c.released_at IS NULL`, []any{home}
	if released != nil {
		cond, args = `c.released_at IS NOT NULL AND c.released_at > ?`, append(args, fmtTime(*released))
	}
	args = append(args, me.Machine, me.CC, me.ID)
	where := `TRUE`
	if project != "" {
		where, args = `c.project = ?`, append(args, project)
	}
	args = append(args, ConversationClaimsMax+1)
	writer := judge.OwnerWriter{GateWriter: judge.WriterOf(me.CardSession, true, me.CC), Account: me.Account, Auth: by}
	var out []ConversationClaim
	n := 0
	err = eachRow(ctx, s.db, fmt.Sprintf(siblingClaimsSQL, cond, where), args, "같은 대화의 선점",
		func(rs *rowSet) error {
			if n++; n > ConversationClaimsMax {
				return fmt.Errorf("같은 대화의 다른 카드가 쥔 선점이 상한(%d)을 넘었다", ConversationClaimsMax)
			}
			var c ConversationClaim
			var holder judge.OwnerCard
			var account sql.NullString
			var worktree string
			if err := rs.Scan(&c.Project, &c.Item, &c.Label, &holder.ID, &holder.Machine, &holder.CC, &account, &worktree); err != nil {
				return err
			}
			holder.Account = str(account)
			if writer.Owner(holder) != judge.ClaimSibling {
				return nil
			}
			c.Card, c.Worktree = holder.ID, WorktreeTail(worktree)
			out = append(out, c)
			return nil
		})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// ConversationClaims 는 같은 대화의 **다른** 카드가 지금 쥔 선점 가운데 부른 주체가 형제 주인인 것이다(프로젝트를 가로지른다 - 배너 ·
// 보드 · finish 응답). siblingClaims 를 보라.
func (s *Store) ConversationClaims(ctx context.Context, sessionID string, by judge.OwnerAuth) ([]ConversationClaim, error) {
	return s.siblingClaims(ctx, sessionID, by, "", nil)
}

// SiblingClaimedItems 는 같은 대화의 다른 카드가 프로젝트 project 에서 지금 쥔 항목 id 다(Stop 처방의 형제 축). 「같은 대화」는 배너 · 지목
// 연산과 같은 판정 하나다(siblingClaims) - 카드를 합치지 않고, 카드 3중키도 claim 의 소유 축(session_id)도 그대로다. 넓히는 것은 읽기뿐이다.
//
// ★ 생존 창을 안 건다. 보드가 OutsideClaims 에서 같은 판정을 이미 냈다 - 창을 함께 걸면 회수가 가장 필요한 카드가 먼저 사라진다.
func (s *Store) SiblingClaimedItems(ctx context.Context, project, sessionID string, by judge.OwnerAuth) ([]string, error) {
	cs, err := s.siblingClaims(ctx, sessionID, by, project, nil)
	return conversationItemIDs(cs), err
}

// SiblingReleasedItems 는 같은 대화의 다른 카드가 프로젝트 project 에서 since 뒤에 반납한 항목 id 다. since 는 짝인 ReleasedItems 와 같은
// 값을 써야 한다 - 두 창이 갈리면 "이번 턴에 끝낸 항목"이 카드마다 다른 구간을 가리키게 되고 그 어긋남은 화면에 안 뜬다.
func (s *Store) SiblingReleasedItems(ctx context.Context, project, sessionID string, by judge.OwnerAuth, since time.Time) ([]string, error) {
	cs, err := s.siblingClaims(ctx, sessionID, by, project, &since)
	return conversationItemIDs(cs), err
}

func conversationItemIDs(cs []ConversationClaim) []string {
	if len(cs) == 0 {
		return nil
	}
	out := make([]string, 0, len(cs))
	for _, c := range cs {
		out = append(out, c.Item)
	}
	return out
}

// windowPredecessorClaimsSQL 은 창 하나의 앞 방문 대화들의 카드가 지금 쥔 선점 후보다: 같은 기계 · 같은 계정의 카드 가운데, 그 창에 순번
// visit 보다 앞에 방문했고 그 기계의 최신 방문이 아직 그 창인 대화(부른 카드의 대화는 뺀다 - 그 대화의 다른 카드 몫은 siblingClaims 다)의
// 카드가 쥔 살아 있는 선점. 기계 · 계정 · 창으로 먼저 거르는 것은 상한(ConversationClaimsMax)을 이 창의 앞 대화 몫에만 세기 위해서다 - 다른
// 계정 카드 · 이 창을 거쳐 다른 창(또는 증명 못 한 띄움 - window_id 가 NULL 이라 같지 않다)으로 간 대화의 선점이 상한을 채워 축 전체를
// 실패시키지 않게. 거름은 판정이 아니다 - 자격은 service 가 후보마다 judge.TakeVerdict 로 잰다(넘겨받기 쓰기와 같은 함수 - 같은 계정 · 기기
// (C1) · 최신 방문의 창(C4)을 다시 잰다). 색인은 conversation_visit_by_window · conversation_visit_by_cc · session_by_conversation ·
// claim_live_by_session 이다. 인자: 부른 카드의 프로젝트(표기), 기계, 계정, 부른 대화, 기계, 창, 순번, 기계, 창, 상한.
const windowPredecessorClaimsSQL = `SELECT c.project, c.item_id,
	CASE WHEN c.project = ? THEN c.item_id ELSE c.project || '/' || c.item_id END AS name, s.id, s.worktree
	FROM session s JOIN claim c ON c.session_id = s.id AND c.released_at IS NULL
	WHERE s.machine_id = ? AND s.account_id = ? AND s.cc_session_id <> ? AND s.cc_session_id IN (SELECT v.cc_session_id FROM conversation_visit v
		WHERE v.machine_id = ? AND v.window_id = ? AND v.entered_seq < ?)
	AND (SELECT lv.window_id FROM conversation_visit lv WHERE lv.machine_id = ? AND lv.cc_session_id = s.cc_session_id
		ORDER BY lv.entered_seq DESC LIMIT 1) = ?
	ORDER BY name, c.project, s.id LIMIT ?`

// WindowPredecessorClaims 는 카드 sessionID 가 창 window 의 방문 visit 으로 들어온 지금, 그 창의 앞 방문 대화들의 카드가 쥔 선점 후보다
// (배너 「이 창의 앞 대화가 쥔 선점」의 재료 - 표시용 읽기, 쓰기 0). 범위는 이 Tx 주체(다시 잰 기기 토큰)의 기계 · 계정 하나다 - 기기 토큰이
// 아닌 주체 · 계정 없는 주체 · 원장에 없는 카드 · 다른 기계의 카드면 빈 목록이다(다른 기기 · 다른 계정의 창 · 선점을 말하지 않는다). 후보일
// 뿐이다: 넘겨받기 자격은 부르는 쪽이 후보마다 TakeFacts → judge.TakeVerdict 로 잰다. 후보 상한(ConversationClaimsMax - 기계 · 계정 · 창으로
// 거른 뒤의 수)을 넘으면 오류다(잘린 목록을 「전부」로 내지 않는다).
func (t *Tx) WindowPredecessorClaims(sessionID, window string, visit int64) ([]ConversationClaim, error) {
	oa, err := t.ownerAuth(time.Time{})
	if err != nil || oa.Machine == "" || oa.Account == "" || !judge.WindowIDShape.MatchString(window) || visit <= 0 {
		return nil, err
	}
	me, ok, err := ownerRowIn(t.ctx, t.tx, sessionID)
	if err != nil || !ok || me.Machine != oa.Machine || me.CC == "" {
		return nil, err
	}
	var home string
	if err := t.tx.QueryRowContext(t.ctx, `SELECT project FROM session WHERE id = ?`, sessionID).Scan(&home); err != nil {
		return nil, fmt.Errorf("카드의 프로젝트 조회 실패(session=%q): %w", clip(sessionID, 64), err)
	}
	var out []ConversationClaim
	err = eachRow(t.ctx, t.tx, windowPredecessorClaimsSQL,
		[]any{home, oa.Machine, oa.Account, me.CC, oa.Machine, window, visit, oa.Machine, window, ConversationClaimsMax + 1}, "창의 앞 대화 선점",
		func(rs *rowSet) error {
			if len(out) == ConversationClaimsMax {
				return fmt.Errorf("창의 앞 대화가 쥔 선점 후보가 상한(%d)을 넘었다", ConversationClaimsMax)
			}
			var c ConversationClaim
			var worktree string
			if err := rs.Scan(&c.Project, &c.Item, &c.Label, &c.Card, &worktree); err != nil {
				return err
			}
			c.Worktree = WorktreeTail(worktree)
			out = append(out, c)
			return nil
		})
	if err != nil {
		return nil, err
	}
	return out, nil
}
