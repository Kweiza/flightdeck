package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/kweiza/flightdeck/internal/judge"
)

// 받는 세션 사다리의 카드 재료 읽기 - 카드에 직접 묶인 세션(①)과 갈래 재료(②)를 읽고, 기기 세션 후보 읽기(device_session.go)가 쓰는 공용
// 조각(세션 칸 목록 · 프로젝트 범위 · 후보 상한)을 둔다. 원장 초인종의 계획기와 보드의 「알림이 갈 칸」 · 조정 세션 줄이 같은 읽기를 쓴다.
//
// ★ 옛 Python 보드용 받는 곳 표(session_inbox)와 그 적기 · 지우기 · 조회 길은 걷혔다(증분 038). 소켓은 그 기기의 로컬 등록에만 있고 원장에
//   오지 않는다 - fd agent 가 그 기기의 세션 관측만 맡긴다(device_session).

// ParseStamp 는 원장이 낸 시각 표기(model.StampLayout - 마이크로초 6자리 고정)를 정확히 그 꼴일 때만 읽는다. 고정 자리 레이아웃이라
// time.Parse 가 소수부가 정확히 6자리가 아니거나(더 길면 남은 글, 짧으면 자리 부족) 시간대가 Z 가 아니면 거절한다 - RFC3339Nano 로
// 읽으면 7자리 넘는 소수부를 받아 나노초로 들고, 저장 표기로 찍을 때 잘려 다른 세대를 지운다. 세대를 맞대는 지우기가 받은 값을 바꾸지
// 않고 쓰게 한다.
func ParseStamp(s string) (time.Time, bool) {
	t, err := time.Parse(timeLayout, s)
	return t, err == nil
}

// CardSessions 는 카드 하나에 직접 묶인 세션 id 다(받는 세션 사다리 ① 의 재료): 띄운 세션(item.dispatched_by) · 만든 세션
// (item.created_session) · 지금 선점한 세션. 없으면 빈 글이다.
type CardSessions struct {
	Dispatched string
	Created    string
	Claimer    string
}

// DoorbellCard 는 받는 세션 사다리가 카드 하나에서 읽는 재료다: 직접 묶인 세션(①)과 갈래 판정 재료(경로 · 고정, ②).
//
// ★ PathsErr 는 paths 칸을 해석하지 못했다는 것이다. 경로는 ② 의 갈래 재료라 그 실패는 갈래 재료 실패로 접힌다(① · ⑤ 만, degraded) -
// 손으로 고친 원장 한 행이 그 카드의 알림을 모두 막지 않게. 그때 Paths 는 nil 이고 판정에 쓰지 않는다.
//
// ★ Asked 는 물은 세션 제한이고 Turn 은 그 차례의 처음 진입 기록 id 다(cardAsked - 닫히지 않은 물은 차례만, 아니면 제한 없음 · 0).
// 알림의 계획은 Turn 을 그 알림이 난 차례(notification.turn)와 맞댄다(judge.NotificationAsked).
type DoorbellCard struct {
	Sessions CardSessions
	Paths    []string
	PathsErr error
	Pin      string
	Asked    judge.AskedLimit
	Turn     int64
}

// DoorbellCardIn 은 읽는 면 q 에서 카드 (project, item) 의 DoorbellCard 를 읽는다. (project, item) 정확 일치다 - 다른 프로젝트의 같은
// 이름 카드는 다른 카드다.
//
// ★ 없음 두 가지를 가른다: 카드가 없으면 NotFoundError{NFItem}(공통 not_found 404 - 「항목 p/x 가 없다」), 선점이 없거나 반납됐으면
// 오류가 아니라 Claimer 가 빈 글이다. 선점 없음의 NFLiveClaim 을 그대로 올리면 같은 ErrNotFound 라 「카드 없음」 404 로 읽힌다.
// 그 밖의 읽기 실패는 오류다(못 읽은 것을 「없음」으로 접지 않는다).
func DoorbellCardIn(ctx context.Context, q Reader, project, itemID string) (DoorbellCard, error) {
	var out DoorbellCard
	var disp, created, pin sql.NullString
	var paths, labels, state, born string
	err := q.QueryRowContext(ctx, `SELECT dispatched_by, created_session, paths, subproject_pin, labels, state, created_at FROM item
		WHERE project = ? AND id = ?`, project, itemID).Scan(&disp, &created, &paths, &pin, &labels, &state, &born)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return out, notFound(NFItem, project, itemID)
	case err != nil:
		return out, fmt.Errorf("카드 세션 조회 실패(project=%q item=%q): %w", clip(project, 64), clip(itemID, 64), err)
	}
	if err := json.Unmarshal([]byte(paths), &out.Paths); err != nil {
		out.Paths, out.PathsErr = nil, fmt.Errorf("항목 paths 해석 실패(id=%q): %w", clip(itemID, 64), err)
	}
	out.Sessions.Dispatched, out.Sessions.Created, out.Pin = str(disp), str(created), str(pin)
	bornAt, err := parseTime(born)
	if err != nil {
		return DoorbellCard{}, fmt.Errorf("카드 생성 시각 해석 실패(project=%q item=%q): %w", clip(project, 64), clip(itemID, 64), err)
	}
	if out.Asked, out.Turn, err = cardAsked(ctx, q, project, itemID, labels, state, bornAt); err != nil {
		return DoorbellCard{}, err
	}
	c, err := liveClaim(ctx, q, project, itemID)
	switch {
	case err == nil:
		out.Sessions.Claimer = c.SessionID
	case !errors.Is(err, ErrNotFound): // 선점 없음 · 반납됨은 NFClaim · NFLiveClaim - 카드 없음이 아니다
		return DoorbellCard{}, err
	}
	return out, nil
}

// CardSessionKeysIn 은 카드 세션 id 들의 원장 행 열쇠(id · 기계 · cc)다(세션 행의 상태 무관 - 닫힌 세션이 띄운 카드라도 같은 기계 · cc 의
// 지금 살아 있는 세션은 ① 의 보조 키다). 빈 id 는 건너뛰고, 원장에 없는 id 는 결과에 없다(오류가 아니다). 결과는 id 순이다.
func CardSessionKeysIn(ctx context.Context, q Reader, ids []string) ([]judge.CardSession, error) {
	var args []any
	seen := map[string]bool{}
	for _, id := range ids {
		if id != "" && !seen[id] {
			seen[id] = true
			args = append(args, id)
		}
	}
	out := []judge.CardSession{}
	if len(args) == 0 {
		return out, nil
	}
	marks := qmarks(len(args))
	err := eachRow(ctx, q, `SELECT id, machine_id, cc_session_id FROM session WHERE id IN (`+marks+`) ORDER BY id`, args, "카드 세션 열쇠",
		func(r *rowSet) error {
			var k judge.CardSession
			if err := r.Scan(&k.ID, &k.Machine, &k.CC); err != nil {
				return err
			}
			out = append(out, k)
			return nil
		})
	return out, err
}

// sessionColsOf 는 세션 칸 목록(sessionColList)의 칸마다 표 별칭을 붙여 이은 목록이다(기기 세션 관측 · 기기 표와 이을 때 machine_id 가 겹친다).
func sessionColsOf(alias string) string {
	cols := make([]string, len(sessionColList))
	for i, c := range sessionColList {
		cols[i] = alias + "." + c
	}
	return strings.Join(cols, ", ")
}

// DoorbellCandidateMax 는 받는 세션 후보 읽기 한 번의 행 상한이다(DeviceCandidatesIn). 후보는 한 계정 · 프로젝트 둘(P · 루트) · 카드 직접
// 키 몇 개로 좁힌 범위의 살아 있는 기기 세션이라 그 계정이 띄운 조정 세션 수 만큼이고, 이 상한을 넘는 것은 관측이 비정상으로 쌓였다는 뜻이다.
const DoorbellCandidateMax = 256

// DoorbellCandidatesOverflowError 는 받는 세션 후보가 DoorbellCandidateMax 를 넘었다는 오류다. 잘라서 낸 사다리는 「안 보임」을
// 「없음」으로 접는 것이라(뒤 칸 후보가 잘려 빈 칸이 확정처럼 보인다) 빈 사다리 대신 이 오류를 낸다(계획 실패 · 화면의 실패 한 줄).
type DoorbellCandidatesOverflowError struct{ Max int }

func (e *DoorbellCandidatesOverflowError) Error() string {
	return fmt.Sprintf("받는 세션 후보가 %d 개를 넘는다 - 닫히지 않은 받는 곳이 쌓였다", e.Max)
}

// sessionProjectScope 는 세션 s 가 프로젝트(인자 둘 - 같은 프로젝트 이름)의 것이거나 그 프로젝트가 멤버인 워크스페이스 루트의 것인가다 -
// 받는 세션 후보(기기 세션 관측)의 프로젝트 범위 하나.
const sessionProjectScope = `s.project = ? OR s.project IN (SELECT root_project FROM project_member WHERE member_project = ?)`

// prefixScan 은 앞 칸 몇 개를 먼저 받고 나머지를 scanSession 에 넘기는 Scan 이음매다.
type prefixScan struct {
	r    *rowSet
	head []any
}

func (p prefixScan) Scan(dest ...any) error { return p.r.Scan(append(p.head, dest...)...) }

// OwnerAccountIn 은 읽는 면 q 에서 읽은 소유자 계정이다(OwnerAccount 의 스냅숏 판).
func OwnerAccountIn(ctx context.Context, q Reader) (string, error) { return ownerAccount(ctx, q) }
