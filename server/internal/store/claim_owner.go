package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/judge"
)

// 선점 주인 판정의 재료 읽기 - 판정은 judge.OwnerWriter.OwnsClaim 하나이고 여기는 IO 만 한다(DESIGN 「선점의 주인은 대화다」). 지목
// 연산(ClaimItem 의 재개 · ReleaseClaim · FinishItemAs · 부모 닫을 차례 ParentTurnOf)과 service 의 pick 재개 · leave 가 ClaimOwned 하나를
// 지나고, 물은 차례 관문은 같은 재료(ownerCardIn · OwnerAuthOf)로 GateInput 을 채운다.

// ClaimWriter 는 선점을 다루는 쓰기 쪽이다: 쓴 카드(세션 id), 요청이 밝힌 대화(session_cc - 비면 밝히지 않음, judge.WriterOf), 잠금 뒤
// 시각(주체를 다시 잴 때의 시각 - 영값이면 지금). 주체는 이 Tx 의 ctx 에서 읽는다(Tx.principal).
type ClaimWriter struct {
	Session string
	CC      string
	At      time.Time
}

// ownerCardIn 은 읽는 면 q 에서 세션 행 id 의 주인 판정 열쇠(id · 지금 기계 · 지금 cc · 연 계정)다. 원장에 없으면 ok 가 거짓이다(오류가
// 아니다). 대화 열쇠 읽기(sessionConversationIn)도 이 한 문장이다.
func ownerCardIn(ctx context.Context, q Reader, id string) (judge.OwnerCard, bool, error) {
	out := judge.OwnerCard{CardSession: judge.CardSession{ID: id}}
	var account sql.NullString
	switch err := q.QueryRowContext(ctx, `SELECT machine_id, cc_session_id, account_id FROM session WHERE id = ?`, id).
		Scan(&out.Machine, &out.CC, &account); {
	case errors.Is(err, sql.ErrNoRows):
		return judge.OwnerCard{}, false, nil
	case err != nil:
		return judge.OwnerCard{}, false, fmt.Errorf("세션의 대화 조회 실패(session=%q): %w", clip(id, 64), err)
	}
	out.Account = str(account)
	return out, true, nil
}

// OwnerAuthOf 는 주체 p 의 형제 갈래 몫이다: 기기 토큰이면 그 계정 · 기계, 그 밖 주체(공용 토큰 · 무인증 · 화면 세션 · 서버 안 호출)는
// 영값이다. 순수 함수다. p 는 쓰기 Tx 안에서 다시 잰 주체여야 한다(ownerAuth).
func OwnerAuthOf(p auth.Principal) judge.OwnerAuth {
	if p.Kind != auth.KindDevice {
		return judge.OwnerAuth{}
	}
	return judge.OwnerAuth{Account: p.AccountID, Machine: p.MachineID}
}

// ownerAuth 는 이 Tx 의 주체를 쓰기 잠금 안에서 다시 잰(ActorNow - 계정이 꺼졌거나 기기 토큰이 갈렸거나 철회됐으면 사라진 주체) 형제
// 갈래 몫이다. 기기 토큰이 아닌 주체는 읽지 않고 영값이다. 사라진 주체도 영값이다 - 형제 갈래만 닫고(같은 카드는 그대로) 거절은 그 쓰기의
// 재인가 자리가 낸다. 읽기 오류는 오류다.
func (t *Tx) ownerAuth(at time.Time) (judge.OwnerAuth, error) {
	p := t.principal()
	if p.Kind != auth.KindDevice {
		return judge.OwnerAuth{}, nil
	}
	if at.IsZero() {
		at = time.Now()
	}
	now, err := t.ActorNow(p, at)
	switch {
	case errors.Is(err, auth.ErrActorGone):
		return judge.OwnerAuth{}, nil
	case err != nil:
		return judge.OwnerAuth{}, err
	}
	return OwnerAuthOf(now), nil
}

// ClaimOwned 는 쓰기 w 가 카드 holder 가 쥔 선점의 주인인가다(judge.OwnerWriter.OwnsClaim). 재료(쓴 카드 행 · 쥔 카드 행 · 다시 잰 주체)는
// 이 Tx(쓰기 잠금) 안에서 읽는다 - 잠금 밖 값으로 판정하지 않는다. holder 가 비면(선점 없음) 거짓이다. 읽기 오류는 오류다(못 읽은 것을
// 「남의 것」으로 접지 않는다 - 부른 쓰기 전체가 되감긴다).
func (t *Tx) ClaimOwned(holder string, w ClaimWriter) (bool, error) {
	if holder == "" {
		return false, nil
	}
	row, ok, err := ownerCardIn(t.ctx, t.tx, w.Session)
	if err != nil {
		return false, err
	}
	held := row
	if holder != w.Session {
		if held, _, err = ownerCardIn(t.ctx, t.tx, holder); err != nil {
			return false, err
		}
	}
	by, err := t.ownerAuth(w.At)
	if err != nil {
		return false, err
	}
	writer := judge.OwnerWriter{GateWriter: judge.WriterOf(row.CardSession, ok, w.CC), Account: row.Account, Auth: by}
	return writer.OwnsClaim(held), nil
}

// ConversationClaim 은 같은 대화의 다른 카드가 쥔 선점 하나다 - 배너 · 보드의 「내 선점」 별도 칸이다(카드의 선점 목록 ClaimedItemsLabeled 는
// fd close · 종료 훅의 닫기 가드가 쓰므로 넓히지 않는다).
type ConversationClaim struct {
	Project string `json:"project"`
	Item    string `json:"item"`
	// Label 은 화면 표기다 - 부른 카드의 프로젝트와 다르면 project/item(ClaimedItemsLabeled 와 같은 어법).
	Label string `json:"label"`
	// Card 는 그 선점을 집은 카드(세션 id)다. 선점 행은 그 카드에 그대로 있다.
	Card string `json:"card"`
	// Worktree 는 집은 카드의 워크트리 끝 이름이다(표시 전용 - 같은 기기의 로컬 경로라 판정 재료가 아니다).
	Worktree string `json:"worktree,omitempty"`
}

// ConversationClaimsMax 는 ConversationClaims 가 한 번에 읽는 후보 행의 상한이다. 넘으면 오류다(잘린 목록을 「전부」로 내지 않는다).
var ConversationClaimsMax = 200

// conversationClaimsSQL 은 카드 me 와 같은 (기계, cc)의 다른 카드가 지금 쥔 선점 후보다(색인 session_by_conversation). 주인 판정은 Go 의
// judge.OwnerWriter.OwnsClaim 이 한다 - SQL 은 대화 열쇠로 후보를 좁힐 뿐이다.
const conversationClaimsSQL = `SELECT c.project, c.item_id,
	CASE WHEN c.project = ? THEN c.item_id ELSE c.project || '/' || c.item_id END AS name,
	s.id, s.machine_id, s.cc_session_id, s.account_id, s.worktree
	FROM session s JOIN claim c ON c.session_id = s.id AND c.released_at IS NULL
	WHERE s.machine_id = ? AND s.cc_session_id = ? AND s.id <> ?
	ORDER BY name, c.project LIMIT ?`

// ConversationClaims 는 카드 sessionID 를 부른 주체 by(OwnerAuthOf - 부른 쪽의 기기 토큰 주체)가 주인인, 같은 대화의 **다른** 카드가 쥔
// 선점이다(judge.OwnerWriter.OwnsClaim 의 형제 갈래 - 지목 연산의 판정과 같은 함수). 카드 자신의 선점은 안 낸다. 표시용 읽기다 - 쓰기는
// 그 Tx 안에서 다시 잰다. 기기 토큰이 아닌 주체 · 원장에 없는 카드는 빈 목록이다. 상한(ConversationClaimsMax)을 넘으면 오류다.
func (s *Store) ConversationClaims(ctx context.Context, sessionID string, by judge.OwnerAuth) ([]ConversationClaim, error) {
	me, ok, err := ownerCardIn(ctx, s.db, sessionID)
	if err != nil || !ok || by.Account == "" {
		return nil, err
	}
	var project string
	if err := s.db.QueryRowContext(ctx, `SELECT project FROM session WHERE id = ?`, sessionID).Scan(&project); err != nil {
		return nil, fmt.Errorf("카드의 프로젝트 조회 실패(session=%q): %w", clip(sessionID, 64), err)
	}
	writer := judge.OwnerWriter{GateWriter: judge.WriterOf(me.CardSession, true, ""), Account: me.Account, Auth: by}
	var out []ConversationClaim
	n := 0
	err = eachRow(ctx, s.db, conversationClaimsSQL, []any{project, me.Machine, me.CC, me.ID, ConversationClaimsMax + 1}, "같은 대화의 선점",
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
			if !writer.OwnsClaim(holder) {
				return nil
			}
			c.Card, c.Worktree = holder.ID, filepath.Base(filepath.Clean(worktree))
			out = append(out, c)
			return nil
		})
	if err != nil {
		return nil, err
	}
	return out, nil
}
