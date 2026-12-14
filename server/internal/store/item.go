package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
)

// Q 계층 — 항목·의존·역인덱스·선점.

// ─────────────────────────────────────────────────────────────────────────────
// 선점 판정 — 순수 함수
// ─────────────────────────────────────────────────────────────────────────────

// ClaimVerdict 는 선점 요청의 판정이다.
//
// 불리언이 아니라 **사유**를 담는다. 사유가 없으면 "이미 남이 잡았다"와 "항목이 이미 끝났다"와
// "이 축을 아예 안 본다"가 전부 같은 false 로 접힌다.
// Reason 은 성공일 때도 채운다 — 왜 통과했는지가 없으면 통과가 검증 불가가 된다.
type ClaimVerdict struct {
	OK     bool
	Resume bool   // 이미 자기 것이다. 새로 잡는 것이 아니라 맥락 재출력 경로다
	Reason string // 항상 채운다
	// Sibling 은 거절의 점유자가 같은 대화의 다른 카드(judge.ClaimSibling)라는 것이고, SameCard 는 점유자가 요청 카드 자신인데 그 주인이
	// 아니라는 것이다(/clear 전 대화의 늦은 요청 · 그 카드를 연 계정 · 기기의 토큰이 아님). 둘 다 처방 문구만 가른다(ClaimHeldError).
	Sibling  bool
	SameCard bool
	// HolderWorktree 는 Sibling 거절의 쥔 카드 워크트리 끝 이름이다(표시 전용 - 응답에만 싣는다). 사유(Reason)에 넣지 않는다 - 사유는
	// ClaimHeldError 의 오류 글이 되어 공유 기록(item.claim.fail)에 남는다(judge.WorktreeNote 의 ★).
	HolderWorktree string
}

// JudgeClaim 은 선점 가능 여부를 판정한다. 순수 함수다.
//
//   - itemFound:  항목이 존재하는가
//   - itemState:  그 항목의 상태
//   - holder:     현재 점유자의 session_id. 빈 문자열이면 미선점
//   - requester:  잡으려는 세션
//   - own:        요청과 그 선점의 관계(Tx.ClaimOwned - judge.OwnerWriter.Owner). holder 가 비면 안 본다. 재개는 ClaimSelf 만이다 - 같은
//     대화의 다른 카드(ClaimSibling)의 선점은 그 대화가 주인이라 leave · finish 는 되지만 pick 재개는 카드마다다(한 조정 대화가 띄운 병렬
//     작업자끼리도 형제라, 재개를 열면 두 작업자가 한 항목을 쥔다)
//
// ★ holder 를 사유에 담는 것이 이 함수의 핵심이다. "실패"만 돌려주면
// 호출자는 누구에게 물어야 하는지 모르고, 그러면 결국 추측으로 남의 작업을 집는다.
func JudgeClaim(itemFound bool, itemState model.ItemState, holder, requester string, own ClaimOwnership) ClaimVerdict {
	switch {
	case requester == "":
		return ClaimVerdict{Reason: "선점 요청자 session_id 가 비었다"}

	case !itemFound:
		return ClaimVerdict{Reason: "그런 항목이 없다"}

	// ★ 종료 상태를 점유자 축보다 **먼저** 본다.
	//
	// 뒤에 두면 끝난 항목에 살아 있는 자기 선점이 붙어 있을 때 "재개해라"가 나간다 —
	// 실제 사실은 "이 항목은 끝났다"인데 정반대의 처방을 낸다.
	// 지금은 SetItemState 가 종료와 함께 선점을 반납하므로 그 상태가 잘 안 생기지만,
	// 그 반납이 회귀해도 이 순서가 오답을 막는다(방어는 두 겹이어야 한다).
	case itemState == model.ItemDone:
		return ClaimVerdict{Reason: "이미 끝난 항목이다"}

	case itemState == model.ItemDropped:
		return ClaimVerdict{Reason: "폐기된 항목이다"}

	case holder != "" && own.ClaimOwner == judge.ClaimSelf:
		// 재개 경로. 컨텍스트가 날아가 같은 워크트리로 돌아온 세션이 여기 온다 —
		// 거절하면 핸드오프가 가장 절실한 순간에 맥락을 되찾을 길이 없어진다.
		return ClaimVerdict{OK: true, Resume: true,
			Reason: "이미 이 세션의 선점이다 — 맥락을 다시 낸다"}

	case holder != "" && own.ClaimOwner == judge.ClaimSibling:
		return ClaimVerdict{Sibling: true, HolderWorktree: own.HolderWorktree, Reason: judge.SiblingClaimReason(holder)}

	case holder != "" && holder == requester:
		return ClaimVerdict{SameCard: true, Reason: judge.SameCardNotOwner}

	case holder != "":
		return ClaimVerdict{Reason: fmt.Sprintf("세션 %s 가 이미 선점하고 있다", holder)}

	case itemState == model.ItemClaimed:
		// 미선점인데 상태가 claimed = 반납이 상태를 못 되돌린 것. 조용히 통과시키면
		// 그 불일치가 영영 안 보인다. 잡게는 해 주되 사유에 남긴다.
		return ClaimVerdict{OK: true,
			Reason: "선점 가능하다(항목 상태가 claimed 인데 점유자가 없다 — 앞선 반납이 상태를 못 되돌린 흔적이다)"}

	default:
		return ClaimVerdict{OK: true, Reason: "선점 가능하다"}
	}
}

// ClaimHeldError 는 남이 잡고 있는 항목을 잡으려 했을 때의 오류다.
// **점유자를 담는다** — 불리언 실패로 접으면 누구에게 물어야 하는지 알 수 없다.
type ClaimHeldError struct {
	Project string
	ItemID  string
	Holder  string // 점유 중인 session_id
	At      time.Time
	Reason  string // JudgeClaim 이 낸 사유 전문
	// Sibling · SameCard 는 ClaimVerdict 의 같은 칸이다 - API 가 처방 문구를 가른다(남에게 묻기 · 그 카드에서 이어 하기 · 그 카드를 연
	// 계정 · 기기의 지금 대화 · 그 토큰으로 다시).
	Sibling  bool
	SameCard bool
	// Undisclosed 는 대화를 안 밝힌 요청의 finish 가 같은 대화의 형제 카드 선점에서 거절된 것이다(ClaimOwnership.Undisclosed - 표시 전용).
	// API 가 회수 대신 「그 카드에서 · 대화를 밝히는 클라이언트로 다시」(judge.UndisclosedSiblingGuidance)를 낸다.
	Undisclosed bool
	// HolderWorktree 는 Sibling · Undisclosed 거절의 쥔 카드 워크트리 끝 이름이다(표시 전용). **그 요청의 응답에만** 싣는다 - API 가
	// 메시지에 덧붙인다(judge.HeldWorktreeNote). Error()(실패 이벤트 item.*.fail 이 싣는 글)와 Reason 에는 넣지 않는다(judge.WorktreeNote 의 ★).
	HolderWorktree string
	// Takeable 은 이 거절을 받은 pick 이 창 증표를 실었고 넘겨받기 판정이 서는가다(표시 전용 - 처방에 `fd pick <id> --take` 한 줄을
	// 덧붙인다, judge.TakeAdvice). 판정은 넘겨받기 경로(POST …/take)가 잠금 안에서 다시 한다.
	Takeable bool
	// End 는 쥔 카드의 대화의 끝 관측이다(표시 전용 - 응답 글에만 한 줄 덧붙인다, judge.EndLine). 요청 주체의 계정 · 기기 범위 밖 카드면 nil
	// 이다(service.heldEndOf). 거절 · 처방(Guidance)은 이것과 무관하게 같다(D2 - 끝이 보여도 선점은 그대로다). Error() 에는 안 싣는다.
	End *judge.EndView
}

func (e *ClaimHeldError) Error() string {
	return fmt.Sprintf("항목 %s/%s 선점 거절: %s (점유 시각 %s)",
		e.Project, e.ItemID, e.Reason, e.At.Format(time.RFC3339))
}

// Message 는 이 거절을 받은 요청의 응답 글이다 - 쥔 세션 · 시각 · 사유에 응답 전용 칸(쥔 카드의 워크트리 - judge.HeldWorktreeNote)을
// 덧붙인다. 오류 글(Error - 실패 이벤트가 싣는다)에는 그 칸이 없다(judge.WorktreeNote 의 ★). API 의 claim_held 와 같은 프로세스 MCP 가
// 이 하나를 쓴다.
// ReleaseHeldReason 은 남의 선점을 반납하려는 요청(ReleaseClaim)의 claim_held 사유다. 순수 함수다. 영어 규칙은 lang 표에 같은 꼴로 있다.
func ReleaseHeldReason(holder, requester string) string {
	return fmt.Sprintf("세션 %s 의 선점이라 세션 %s 가 반납할 수 없다 — 강제 반납은 사유를 받는 ForceReleaseClaim 이다", holder, requester)
}

// FinishHeldReason 은 남의 선점을 끝내려는 요청(FinishItemAs)의 claim_held 사유다. 순수 함수다. 영어 규칙은 lang 표에 같은 꼴로 있다.
func FinishHeldReason(holder, requester string) string {
	return fmt.Sprintf("세션 %s 의 선점이라 세션 %s 가 끝낼 수 없다", holder, requester)
}

func (e *ClaimHeldError) Message() string {
	m := fmt.Sprintf("항목 %s 는 세션 %s 가 쥐고 있다(%s부터). %s", e.ItemID, e.Holder, e.At.UTC().Format("2006-01-02 15:04Z"), e.Reason)
	if note := judge.HeldWorktreeNote(e.HolderWorktree); note != "" {
		m += " " + note
	}
	return judge.WithEndLine(m, e.End)
}

// Guidance 는 이 거절의 처방이다: 남이면 그 세션에 묻기(회수는 사람), 같은 대화의 다른 카드면 그 카드에서 이어 하거나 이 카드에서 닫기,
// 이 카드 자신이면 그 카드를 연 계정 · 기기의 지금 대화 · 그 토큰으로 다시(회수가 아니다), 대화를 안 밝힌 형제 finish 면 그 카드에서 · 대화를
// 밝히는 클라이언트로 다시(글은 judge 한
// 자리). API 의 claim_held 와 같은 프로세스 MCP 가 이 하나를 쓴다.
func (e *ClaimHeldError) Guidance() string {
	switch {
	case e.Sibling:
		return judge.SiblingClaimGuidance(e.Project, e.ItemID)
	case e.SameCard:
		return judge.SameCardNotOwnerGuidance
	case e.Undisclosed:
		// 대화를 안 밝힌 형제 finish(같은 계정 · 같은 기기 · 같은 원장 cc 일 때만 선다) - leave 의 같은 거절과 한 처방이다(동작만 finish).
		return judge.UndisclosedSiblingGuidance(judge.CloseFinish, e.Project, e.ItemID)
	}
	g := "그 세션에 물어라 — 회수는 사람만 할 수 있고 사유가 필수다."
	if e.Takeable {
		if line := judge.TakeAdvice(e.Project, e.ItemID); line != "" {
			g += " " + line
		}
	}
	return g
}

// CodeSessionHoldsClaims 는 선점을 든 카드를 닫으려 한 거절 코드다(409, SessionHoldsClaimsError).
const CodeSessionHoldsClaims = "session_holds_claims"

// SessionHoldsClaimsError 는 살아 있는 선점을 든 카드를 닫으려 한 것이다(409). 닫힌 카드는 ListLive 에서 빠져 그 선점이 보드에서
// 사라진다 - 항목은 아무도 못 집는데 누가 잡았는지도 안 보인다. 선점을 먼저 반납(finish · pick leave)하거나 회수한 뒤 닫는다.
type SessionHoldsClaimsError struct {
	SessionID string
	Items     []string
}

func (e *SessionHoldsClaimsError) Error() string {
	return fmt.Sprintf("세션 %s 는 살아 있는 선점 %d건을 들고 있다(%s) - 닫으면 그 선점이 보드에서 사라진다",
		clip(e.SessionID, 64), len(e.Items), clip(fmt.Sprint(e.Items), 300))
}

// ClaimRefusedError 는 점유자 때문이 아닌 사유로 선점이 거절된 것이다
// (없는 항목·끝난 항목·폐기된 항목). Holder 축과 섞지 않는다 — 처방이 다르다.
type ClaimRefusedError struct {
	Project string
	ItemID  string
	Reason  string
}

func (e *ClaimRefusedError) Error() string {
	return fmt.Sprintf("항목 %s/%s 선점 거절: %s", e.Project, e.ItemID, e.Reason)
}

// ItemClosedError 는 이미 종료된 항목을 다시 열거나 다시 닫으려 했을 때의 오류다(SetItemState 의 두 갈래가 직전 상태 술어로 낸다).
//
// NotFound 로 접지 않는다. 그 항목은 **있다** — 없다고 말하면 조사하는 쪽이 항목 id 오타를
// 먼저 의심하고, 실제로 일어난 일(누군가 종료를 되돌리려 했다)은 어디에도 안 남는다.
// notfound.go 첫 주석이 고치려던 합류가 정확히 이것이다.
//
// 지금 상태와 되돌리려던 상태를 **둘 다** 담는다. 하나만으로는 무엇이 어긋났는지
// 재구성할 수 없다 — done 을 open 으로 되돌리려 한 것과 dropped 를 claimed 로
// 되돌리려 한 것은 처방이 다르다.
type ItemClosedError struct {
	Project string
	ItemID  string
	State   model.ItemState // 지금 상태(done 또는 dropped)
	Want    model.ItemState // 되돌리려던 상태
}

func (e *ItemClosedError) Error() string {
	if e.Reclose() {
		return fmt.Sprintf("항목 %s/%s 는 이미 %s 다 — %s 로 다시 닫지 않는다(첫 종료가 정본이다)",
			e.Project, e.ItemID, e.State, e.Want)
	}
	return fmt.Sprintf("항목 %s/%s 는 이미 %s 다 — %s 로 되돌리지 않는다(종료는 되돌리지 않는다)",
		e.Project, e.ItemID, e.State, e.Want)
}

// Reclose 는 이미 닫힌 항목을 다시 닫으려 한 것인가다(되돌리기가 아니라 두 번째 종료 - 다른 키의 finish · 웹 폐기 뒤 finish).
func (e *ItemClosedError) Reclose() bool { return e.Want.Closed() }

// ─────────────────────────────────────────────────────────────────────────────
// item
// ─────────────────────────────────────────────────────────────────────────────

// sessionIfKnown 은 id 가 원장의 세션이면 그 id, 아니면(빈 id 포함) NULL 인 칸 값이다.
func (t *Tx) sessionIfKnown(id string) (any, error) {
	if id == "" {
		return nil, nil
	}
	var n int
	if err := t.tx.QueryRowContext(t.ctx, `SELECT count(*) FROM session WHERE id = ?`, id).Scan(&n); err != nil {
		return nil, err
	}
	if n == 0 {
		return nil, nil
	}
	return id, nil
}

// AddItem 은 항목을 만들고 선행 조건을 함께 넣는다.
//
// ★ **역인덱스는 이제 없다.** "나에게 기대는 항목이 몇이나 되나"는 Store.Dependents 가
// item_after 에서 파생으로 답한다(그 함수 머리말). 옛 item_dependents 표는 그 질문이 아니라
// **간선 수**를 세고 있었고 — 실측 143행 전수에서 그랬다 — 읽는 곳이 0이 된 뒤로는
// 아무에게도 안 쓰였다. 쓰기 셋은 2026-08-22 에 걷었고 증분 010 이 남은 값을 비웠다.
func (t *Tx) AddItem(it model.Item) error {
	if it.Project == "" || it.ID == "" {
		return fmt.Errorf("항목의 project 와 id 는 필수다(project=%q id=%q)",
			clip(it.Project, 64), clip(it.ID, 64))
	}
	if it.State == "" {
		it.State = model.ItemOpen
	}
	if it.CreatedAt.IsZero() {
		it.CreatedAt = nowStamp()
	}
	pathsJSON, err := marshalStrings(it.Paths)
	if err != nil {
		return fmt.Errorf("항목 paths 직렬화 실패(id=%q): %w", clip(it.ID, 64), err)
	}
	labelsJSON, err := marshalStrings(it.Labels)
	if err != nil {
		return fmt.Errorf("항목 labels 직렬화 실패(id=%q): %w", clip(it.ID, 64), err)
	}

	// ★ created_session 은 원장에 있는 세션일 때만 잇는다(없으면 NULL). 전환 단계의 옛 클라이언트는 아직 원장에 없는 세션 id 로도
	//   항목을 등록하고(워크스페이스 관문 GateTargetProject 가 그 갈래를 일부러 통과시킨다), 그 id 를 그대로 실으면 출처 칸 하나가
	//   created_session → session(id) 외래 키로 등록 전체를 깬다. 출처는 칸이 비어도 event(item.add) 에 남는다. 읽기와 쓰기 사이는
	//   이 트랜잭션의 전역 쓰기 잠금이 닫는다(Tx 주석). 값을 식(부분 질의)으로 안 싣는 것은 원장 칸 관문이 칸마다 자리표시 하나를 요구해서다.
	createdSession, err := t.sessionIfKnown(it.CreatedSession)
	if err != nil {
		return fmt.Errorf("항목 출처 세션 확인 실패(id=%q): %w", clip(it.ID, 64), err)
	}
	if _, err := t.tx.ExecContext(t.ctx, `
		INSERT INTO item(project, id, title, body, paths, labels, state, close_reason, landed_ref, created_at, closed_at,
		                 created_by, created_session, assignee, dispatched_by)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		it.Project, it.ID, it.Title, it.Body, pathsJSON, labelsJSON,
		string(it.State), nullStr(it.CloseReason), nullStr(it.LandedRef),
		fmtTime(it.CreatedAt), nullTimePtr(it.ClosedAt),
		t.author(), createdSession, nullStr(it.Assignee), nullStr(it.DispatchedBy)); err != nil {
		// 중복 id 는 오타·재등록에서 흔한 **정상적인 거절**이다 — 타입 있는 오류로 올려야
		// 표면이 409 로 접고 처방을 낼 수 있다. 그대로 올리면 500 이 되고,
		// 500 은 멱등 표에 안 남아 재시도가 계속 하류로 들어간다.
		return writeErr(err, writeTarget{
			Target: TargetItem, Project: it.Project, ID: it.ID,
			RefHint: "프로젝트 " + clip(it.Project, 64),
		}, "항목 등록 실패(project=%q id=%q)", clip(it.Project, 64), clip(it.ID, 64))
	}

	if createdSession != nil {
		if err := t.markCreated(it.Project, it.ID, it.CreatedSession); err != nil {
			return err
		}
	}
	if it.DispatchedBy != "" {
		if err := t.markDispatched(it.Project, it.ID, it.DispatchedBy); err != nil {
			return err
		}
	}
	if it.InheritedBy != "" {
		if err := t.markInherited(it.Project, it.ID, judge.Dispatch{By: it.InheritedBy, CC: it.InheritedCC}); err != nil {
			return err
		}
	}
	if err := t.logHumanTurnEntry(it.Project, it.ID, nil, it.Labels, it.CreatedSession); err != nil {
		return err
	}
	for i, a := range it.After {
		if err := t.addAfter(it.Project, it.ID, a); err != nil {
			return fmt.Errorf("항목 %s/%s 의 %d번째 선행 조건: %w",
				clip(it.Project, 64), clip(it.ID, 64), i+1, err)
		}
	}
	return t.fillAttachmentRefs(attachTarget{Project: it.Project, ItemID: it.ID}, it.Body)
}

// AddItem 은 단발 트랜잭션으로 감싼 것이다.
func (s *Store) AddItem(ctx context.Context, it model.Item) error {
	return s.Tx(ctx, func(t *Tx) error { return t.AddItem(it) })
}

// ValidateAfter 는 선행 조건이 정확히 한 축만 채웠는지 본다.
//
// 스키마 CHECK 가 최후 방어이지 1차 방어가 아니다. 그리고 **브랜치 이름을 담을 자리가 없다** —
// 랜딩이 끝나면 규율대로 브랜치가 삭제돼 조건이 충족되는 바로 그 순간 판정이 해석 불가가 되기 때문이다.
func ValidateAfter(a model.After) error {
	n := 0
	for _, v := range []string{a.Item, a.Job, a.SHA} {
		if v != "" {
			n++
		}
	}
	switch n {
	case 1:
		return nil
	case 0:
		return errors.New("선행 조건이 비었다 — item·job·sha 중 정확히 하나를 채워야 한다")
	default:
		return fmt.Errorf("선행 조건에 %d개 축이 채워졌다(item=%q job=%q sha=%q) — 정확히 하나여야 한다",
			n, clip(a.Item, 64), clip(a.Job, 64), clip(a.SHA, 40))
	}
}

func (t *Tx) addAfter(project, itemID string, a model.After) error {
	if err := ValidateAfter(a); err != nil {
		return err
	}
	// ★ 선행 INSERT 자리 하나라 부모 판정도 여기서 한다 - 자식이 자기 부모(전체 좌표)를 선행으로 걸면 거절(judge.AfterHitsParent).
	if err := t.afterParentRefusal(project, itemID, a); err != nil {
		return err
	}
	// ★ dep_project 는 **자기 프로젝트면 NULL 이다**(증분 015). 값을 채워도 되지만
	//   그러면 같은 사실이 두 표현(NULL·자기이름)을 갖고, 읽는 쪽의 COALESCE 가 둘 다
	//   통과시켜서 어긋남이 안 드러난다 — 009(judgment_link.target_project)와 같은 관례다.
	depProject := a.Project
	if depProject == project {
		depProject = ""
	}
	if _, err := t.tx.ExecContext(t.ctx, `
		INSERT INTO item_after(project, item_id, dep_item, dep_job, dep_sha, dep_project)
		VALUES (?, ?, ?, ?, ?, ?)`,
		project, itemID, nullStr(a.Item), nullStr(a.Job), nullStr(a.SHA), nullStr(depProject)); err != nil {
		return writeErr(err, writeTarget{
			Target: TargetItemAfter, Project: project, ID: itemID,
			RefHint: fmt.Sprintf("항목 %s/%s", clip(project, 64), clip(itemID, 64)),
		}, "선행 조건 등록 실패(project=%q item=%q)", clip(project, 64), clip(itemID, 64))
	}
	return nil
}

// AddAfter 는 이미 있는 항목에 선행 조건을 추가한다.
func (t *Tx) AddAfter(project, itemID string, a model.After) error {
	return t.addAfter(project, itemID, a)
}

// RemoveAfter 는 선행 조건 하나를 끊는다.
//
// judge.AfterSatisfied 가 내는 영구 미충족(after-dropped-dep · after-bad-ref)의 처방은
// "선행을 고쳐라"인데, 그 명령을 집행할 쓰기가 여기 말고는 없다.
//
// ★ **역인덱스를 함께 줄이던 자리였다. 이제 없다** — Dependents 가 item_after 에서
// 파생으로 세므로 이 DELETE 하나가 곧 수의 갱신이고, 따로 맞출 두 번째 값이 없다.
// 그 대신 남는 계약은 **행을 전부 지운다**는 것이다: item_after 에 UNIQUE 가 없어 같은
// 선행이 여러 행일 수 있고, 하나만 지우면 남은 행이 그대로 미충족으로 읽힌다.
// LIMIT 없는 DELETE 가 그 계약이고, item_after_cut_test.go 가 행 수로 그것을 잰다.
func (t *Tx) RemoveAfter(project, itemID string, a model.After, sessionID string) error {
	if err := ValidateAfter(a); err != nil {
		return err
	}
	// `IS NOT DISTINCT FROM` 으로 비교한다 - 세 칸 중 둘은 NULL 이고 `=` 는 NULL 에 대해 NULL(거짓)을 낸다.
	// SQLite 의 짧은 꼴 `IS ?` 는 Postgres 에서 문법 오류다(그 엔진의 IS 뒤에는 NULL · TRUE 같은 낱말만 온다).
	// 표준 꼴은 두 엔진이 같은 뜻으로 받는다.
	// dep_project 도 대조에 넣는다 — 안 넣으면 같은 id 를 가진 **두 프로젝트의 선행**이
	// 한 번의 cut 으로 함께 사라진다. 그 손실은 조용하다(둘 다 지워도 RowsAffected 는 양수다).
	depProject := a.Project
	if depProject == project {
		depProject = ""
	}
	res, err := t.tx.ExecContext(t.ctx, `
		DELETE FROM item_after
		WHERE project = ? AND item_id = ? AND dep_item IS NOT DISTINCT FROM ?
		  AND dep_job IS NOT DISTINCT FROM ? AND dep_sha IS NOT DISTINCT FROM ?
		  AND dep_project IS NOT DISTINCT FROM ?`,
		project, itemID, nullStr(a.Item), nullStr(a.Job), nullStr(a.SHA), nullStr(depProject))
	if err != nil {
		return fmt.Errorf("선행 조건 절단 실패(project=%q item=%q): %w",
			clip(project, 64), clip(itemID, 64), err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("선행 조건 절단 결과 확인 실패(project=%q item=%q): %w",
			clip(project, 64), clip(itemID, 64), err)
	}
	if n == 0 {
		// 조용한 0건 성공은 최악이다 — 사람은 처방을 집행했다고 믿고 떠나는데 항목은 그대로 굶는다.
		return notFoundNote(NFItemAfter, fmt.Sprintf("항목 %s/%s 의 item=%q job=%q sha=%q 에 해당하는",
			clip(project, 64), clip(itemID, 64), clip(a.Item, 64), clip(a.Job, 64), clip(a.SHA, 40)))
	}
	// ★ 원장에 남긴다. 이 쓰기는 되돌리는 코드가 없고, **무엇이 걸려 있었는지를 담는 자리는
	// item_after 행 하나뿐인데 절단이 그 행을 지운다.** 항목 본문은 그 조건을 안 적는다 —
	// `amend` 가 본문을 열어도(2026-09-16) 달라지지 않는다. 본문은 선행의 사본이 아니다.
	// 안 남기면 "이 항목이 왜 지금 적격인가"에 답할 자리가 어디에도 없다 — 그리고 그것이
	// 원래 이 결함을 만든 공백과 같은 모양이다.
	// 축 이름을 값과 함께 싣는다(dep_item·dep_job·dep_sha 는 처방이 서로 다르다).
	axis, dep := "item", a.Item
	switch {
	case a.Job != "":
		axis, dep = "job", a.Job
	case a.SHA != "":
		axis, dep = "sha", a.SHA
	}
	t.LogEvent("item.after.cut", project, sessionID, map[string]any{
		"item": clip(itemID, 100), "axis": axis, "dep": clip(dep, 100), "rows": n,
	})
	return nil
}

// RemoveAfter 는 단발 트랜잭션으로 감싼 것이다.
func (s *Store) RemoveAfter(ctx context.Context, project, itemID string, a model.After, sessionID string) error {
	return s.Tx(ctx, func(t *Tx) error { return t.RemoveAfter(project, itemID, a, sessionID) })
}

// Dependents 는 이 항목에 기대는 **아직 살아 있는** 항목 수다. 없으면 0.
//
// ★ **파생이다 — item_dependents 역인덱스를 안 읽는다(2026-08-21 개정).**
// 앞선 판은 그 표의 n 을 그대로 냈는데, 그 수는 addAfter(+1) · RemoveAfter(-n) ·
// DeleteItem(-1) 에서만 움직이고 **기대던 항목이 done·dropped 로 닫혀도 안 줬다.**
// 그래서 아무도 안 기다리는 항목이 영영 "남이 기다린다"로 pick 순위의 1축
// (judge.lessBundle 의 첫 비교)에서 이겼다. 실측(원장, 열린 항목 중 n>0 인 14건):
// 3건 불일치 — contracts-inbox-surface n=3 / 살아있는 0 · repo-hostname-leak-sweep 1/0 ·
// docs-r208-connector-asset-owning-corpus 2/1. 그리고 그 틀림은 오류를 안 낸다.
//
// 닫을 때 -1 을 치는 길 대신 파생을 고른 이유(설계 §5): 그 길은 이미 부푼 기존 행에
// 마이그레이션이 필요하고, 다음에 상태 전이를 늘리는 사람이 같은 함정을 다시 밟는다.
// 여기서는 **DependentItems 와 같은 살아있음 정의**(open·claimed)를 쓴다 — 수와 이름이
// 갈리면 관문 문구와 순위가 서로 다른 세상을 본다.
//
// ★ 그 개정으로 item_dependents 는 읽는 곳이 없어졌고, **2026-08-22 에 쓰는 곳도 없앴다** —
// bumpDependents 와 그 호출 셋을 걷고 증분 010 이 남은 143행을 비웠다. 표는 **빈 채로 남아
// 있다**: DROP TABLE 은 migrate_guard_test.go 의 neverExempt 라 사유 예외로 못 열고,
// 그 길은 `fd migrate [--to N]` / `--rollback` 신설이 먼저다(store.go 마이그레이션 절).
// 그 표가 다시 채워지지 않는지는 TestItemDependentsStaysRetired 가 쓰기 경로를 태워 지킨다.
//
// ★ **교차 프로젝트 참조도 센다(증분 015).** 다른 프로젝트의 항목이 `dep_project` 로
// 이 항목을 가리킬 수 있고, 그 관계는 이 항목이 폐기되면 **똑같이 영구 미충족**이 된다.
// 안 세면 그 항목들이 폐기 관문에 안 걸려, 멤버 레포의 세부 항목을 닫는 순간 총괄 항목이
// 조용히 굶는다 — 관문이 지키려는 것이 정확히 그 침묵이다.
//
// 판정은 `COALESCE(a.dep_project, a.project) = ?` 하나다: NULL 이면 같은 프로젝트라는
// 증분 015 의 관례를 그대로 읽는다(009 가 target_project 에 쓴 것과 같은 어법).
func (s *Store) Dependents(ctx context.Context, project, itemID string) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM (SELECT DISTINCT a.project, a.item_id`+liveDependentsSQL+` AND a.dep_item = ?) d`,
		project, itemID).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("종속 수 조회 실패(project=%q item=%q): %w",
			clip(project, 64), clip(itemID, 64), err)
	}
	return n, nil
}

// DependentItems 는 이 항목을 선행으로 가리키는 **아직 살아 있는** 항목 id 들이다.
//
// Dependents(수)와 따로 있는 이유: 폐기 관문이 "3건이 막힌다"까지밖에 못 말하면 세션은
// 무엇을 손봐야 하는지 다시 조사해야 한다. 이 레포의 거절 문구는 전부 **이름을 내는** 쪽이다
// (service 의 refuseIneligibleFollowup · judgeMissingFollowups 가 같은 규율이다).
//
// ★ **done·dropped 는 안 센다.** 끝난 항목은 선행이 폐기돼도 잃을 것이 없다 —
// 그것까지 세면 오래된 프로젝트일수록 거짓 거절이 늘어 관문이 벽이 된다.
// open·claimed 는 둘 다 센다: judge.AfterSatisfied 가 그 둘을 똑같이 after-unmet-item
// ("기다리면 풀린다")으로 보므로, 선행이 폐기되면 둘 다 영구히 굶는다.
//
// 순서는 id 순이다 — 거절 문구에 그대로 실리므로 같은 상태에 같은 문장이어야 한다.
func (s *Store) DependentItems(ctx context.Context, project, itemID string) ([]string, error) {
	// ★ **교차 프로젝트 참조는 `프로젝트/항목` 으로 낸다.** 이 목록은 거절 문구에 그대로
	//   실리는데, id 만 내면 사람이 자기 큐에서 그 이름을 찾다가 못 찾는다 — 그 항목은
	//   다른 레포에 있다. 같은 프로젝트면 지금까지와 **글자 그대로 같은** 문자열이다.
	rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT CASE WHEN a.project = ? THEN a.item_id ELSE a.project || '/' || a.item_id END AS name`+
		liveDependentsSQL+` AND a.dep_item = ? ORDER BY name`, project, project, itemID)
	if err != nil {
		return nil, fmt.Errorf("종속 항목 조회 실패(project=%q item=%q): %w",
			clip(project, 64), clip(itemID, 64), err)
	}
	defer rows.Close()

	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("종속 항목 행 해석 실패: %w", err)
		}
		out = append(out, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("종속 항목 순회 실패: %w", err)
	}
	return out, nil
}

// DeleteItem 은 항목을 지운다.
//
// 일반 경로는 이걸 안 쓴다 — 끝난 항목은 state=done, 버린 항목은 state=dropped 다(사유 필수).
// 이 함수는 잘못 넣은 항목을 되무르는 자리다.
//
// ★ **역인덱스를 손으로 되돌리던 자리였다. 이제 없다** — 항목이 사라지면 그 항목의
// item_after 행이 FK CASCADE 로 함께 사라지고, Dependents 는 그 표에서 파생으로 세므로
// 수가 저절로 맞는다. 맞출 두 번째 값이 없다는 것이 이 삭제의 요점이다.
//
// ★ **개정 이력이 있는 항목은 이 삭제가 거절된다**(증분 016, 2026-09-16). `item_revision`
// 은 CASCADE **없이** `(project, item_id) → item(project, id)` 를 잡으므로 FK 위반이 난다.
// 이것은 `judgment_no_delete` + `judgment.project` FK 가 판단 있는 프로젝트의 삭제를 막는
// 것과 **같은 규율**이고, DESIGN §6 이 그 선례를 「② 판단이 있으면 원장이 거절한다」로
// 명문화했다. 여기 안 적으면 다음 사람이 FK 위반 원문을 보고 원인을 처음부터 찾는다.
//
// ★ **자식이 있는 항목은 지우지 않는다**(정책, 증분 027 - 닫힌 자식 포함). 부모 칸에는 FK 가 없어 지우면 자식이 원장에 없는 부모를
// 가리키는 고아가 된다. 자식의 부모를 먼저 떼거나 옮긴 뒤 지운다(judge.CodeItemHasChildren, 409).
func (t *Tx) DeleteItem(project, itemID string) error {
	if n, err := t.childCount(model.ItemRef{Project: project, Item: itemID}); err != nil {
		return err
	} else if n > 0 {
		return &judge.ParentRefusal{Code: judge.CodeItemHasChildren,
			Reason: fmt.Sprintf("항목 %s/%s 에게 자식이 %d 건 있다(닫힌 것 포함) - 지우면 자식이 고아가 된다",
				clip(project, 64), clip(itemID, 64), n),
			Guidance: "자식의 부모를 먼저 떼라(fd parent <자식> --none)."}
	}
	res, err := t.tx.ExecContext(t.ctx,
		`DELETE FROM item WHERE project = ? AND id = ?`, project, itemID)
	if err != nil {
		return fmt.Errorf("항목 삭제 실패(project=%q id=%q): %w",
			clip(project, 64), clip(itemID, 64), err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("항목 삭제 결과 확인 실패(project=%q id=%q): %w",
			clip(project, 64), clip(itemID, 64), err)
	}
	if n == 0 {
		return notFound(NFItem, project, itemID)
	}
	// item_after 는 FK ON DELETE CASCADE 로 함께 사라진다 — 이 항목이 **걸고 있던** 선행도,
	// 이 항목을 가리키던 남의 선행도 아니다(후자는 남의 행이라 안 지운다. 그 관계는
	// DependentItems 가 살아 있는 항목만 세므로 이 항목이 사라진 순간 저절로 빠진다).
	return nil
}

// DeleteItem 은 단발 트랜잭션으로 감싼 것이다.
func (s *Store) DeleteItem(ctx context.Context, project, itemID string) error {
	return s.Tx(ctx, func(t *Tx) error { return t.DeleteItem(project, itemID) })
}

// itemCols 는 model.Item 이 읽는 item 칸이다. scanItem 이 이 순서로 읽는다. subproject_pin 은 증분 025, parent_project · parent_id 는
// 증분 027 의 칸이다(서버는 이 바이너리의 판 원장에서만 뜬다).
const itemCols = `project, id, title, body, paths, labels, state, close_reason, landed_ref, created_at, closed_at, assignee, dispatched_by, ` +
	`subproject_pin, parent_project, parent_id`

func scanItem(sc interface{ Scan(...any) error }) (model.Item, error) {
	var it model.Item
	var pathsRaw, labelsRaw, state, created string
	var closeReason, landed, closed, assignee, dispatched, pin, parentProject, parentID sql.NullString
	if err := sc.Scan(&it.Project, &it.ID, &it.Title, &it.Body, &pathsRaw, &labelsRaw,
		&state, &closeReason, &landed, &created, &closed, &assignee, &dispatched, &pin, &parentProject, &parentID); err != nil {
		return it, err
	}
	it.State = model.ItemState(state)
	it.CloseReason, it.LandedRef = str(closeReason), str(landed)
	it.Assignee, it.DispatchedBy, it.SubprojectPin = str(assignee), str(dispatched), str(pin)
	it.Parent = decodeParent(it.Project, parentProject, parentID)
	if err := json.Unmarshal([]byte(pathsRaw), &it.Paths); err != nil {
		return it, fmt.Errorf("항목 paths 해석 실패(id=%q): %w", clip(it.ID, 64), err)
	}
	if err := json.Unmarshal([]byte(labelsRaw), &it.Labels); err != nil {
		return it, fmt.Errorf("항목 labels 해석 실패(id=%q): %w", clip(it.ID, 64), err)
	}
	var err error
	if it.CreatedAt, err = parseTime(created); err != nil {
		return it, err
	}
	if it.ClosedAt, err = parseNullTime(closed); err != nil {
		return it, err
	}
	return it, nil
}

func afterOf(ctx context.Context, q Reader, project, itemID string) ([]model.After, error) {
	// 삽입 순서(seq identity - 이관이 옛 SQLite 판의 rowid 값을 그대로 옮겼다)로 정렬한다. 정렬을 안 걸면 엔진이
	// 우연히 그 순서를 내주는 것에 기대게 되고, 그러면 되쓰기 산출물의 줄 순서가 판 바뀔 때 조용히 흔들린다 —
	// 원본과 diff 로 대조하는 것이 그 산출물의 존재 이유라 순서가 곧 계약이다.
	rows, err := q.QueryContext(ctx,
		`SELECT dep_item, dep_job, dep_sha, dep_project FROM item_after
		 WHERE project = ? AND item_id = ? ORDER BY seq`,
		project, itemID)
	if err != nil {
		return nil, fmt.Errorf("선행 조건 조회 실패(project=%q item=%q): %w",
			clip(project, 64), clip(itemID, 64), err)
	}
	defer rows.Close()

	var out []model.After
	for rows.Next() {
		var di, dj, ds, dp sql.NullString
		if err := rows.Scan(&di, &dj, &ds, &dp); err != nil {
			return nil, fmt.Errorf("선행 조건 행 해석 실패: %w", err)
		}
		// ★ NULL 을 **자기 프로젝트로 펴지 않는다.** 빈 값이 곧 「같은 프로젝트」이고
		//   (judge.AfterItemKey 가 그 계약을 읽는다), 여기서 채우면 증분 이전의 모든 행이
		//   갑자기 «명시된» 것이 되어 그 둘을 구분할 축이 사라진다.
		out = append(out, model.After{Item: str(di), Job: str(dj), SHA: str(ds), Project: str(dp)})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("선행 조건 순회 실패: %w", err)
	}
	return out, nil
}

func getItem(ctx context.Context, q Reader, project, itemID string) (model.Item, error) {
	row := q.QueryRowContext(ctx,
		`SELECT `+itemCols+` FROM item WHERE project = ? AND id = ?`, project, itemID)
	it, err := scanItem(row)
	if errors.Is(err, sql.ErrNoRows) {
		return it, notFound(NFItem, project, itemID)
	}
	if err != nil {
		return it, fmt.Errorf("항목 조회 실패(project=%q id=%q): %w",
			clip(project, 64), clip(itemID, 64), err)
	}
	if it.After, err = afterOf(ctx, q, project, itemID); err != nil {
		return it, err
	}
	return it, nil
}

// GetItem 은 항목 하나를 선행 조건까지 읽는다.
func (s *Store) GetItem(ctx context.Context, project, itemID string) (model.Item, error) {
	return getItem(ctx, s.db, project, itemID)
}

// GetItem 은 트랜잭션 안에서 읽는다.
func (t *Tx) GetItem(project, itemID string) (model.Item, error) {
	return getItem(t.ctx, t.tx, project, itemID)
}

// ItemProjects 는 이 id 를 가진 항목이 **어느 프로젝트들에** 있는지다(프로젝트 id 순).
//
// ★ 왜 필요한가. 항목 id 는 프로젝트마다 독립이라 같은 id 가 여러 프로젝트에 있을 수 있고,
// 접두 없는 동명 id 가 이 원장에 실제로 여럿 있다. Note 가 "내 프로젝트에 없는 id" 를
// 받았을 때 그것이 **오타**인지 **남의 항목**인지를 가르는 유일한 근거가 이 목록이다.
// 그 판정 없이 링크를 붙이면 판단이 어디서도 안 읽히는 채로 원장에 박히고, 판단은
// 추가 전용이라(judgment_no_delete) 되돌릴 수 없다.
//
// ★ 이 함수만 프로젝트 경계를 넘는다. 다른 항목 접근자는 전부 project 를 받는데, 여기는
// **경계를 넘는 것이 목적**이라 안 받는다 — 읽기 전용이고 id 하나만 보므로 누수가 아니다.
func (s *Store) ItemProjects(ctx context.Context, itemID string) ([]string, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT project FROM item WHERE id = ? ORDER BY project`, itemID)
	if err != nil {
		return nil, fmt.Errorf("항목 소속 프로젝트 조회 실패(item=%q): %w", clip(itemID, 64), err)
	}
	defer rows.Close()

	var out []string
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			return nil, fmt.Errorf("항목 소속 프로젝트 행 해석 실패(item=%q): %w", clip(itemID, 64), err)
		}
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("항목 소속 프로젝트 순회 실패(item=%q): %w", clip(itemID, 64), err)
	}
	return out, nil
}

// ListOpen 은 열린 항목을 오래된 순으로 낸다.
//
// ★ 큐의 정의(`state = 'open'`)는 여기와 CountOpen 두 곳에 있다. 한쪽만 고치지 마라 —
// board 는 이 함수의 길이를, pick 은 CountOpen 의 수를 `큐 열림 N건` 이라는 **같은 이름**으로
// 낸다. 술어가 갈리면 두 화면이 같은 이름으로 다른 수를 내고, 그 어긋남은
// 두 화면을 나란히 놓기 전에는 안 보인다.
func (s *Store) ListOpen(ctx context.Context, project string) ([]model.Item, error) {
	return listOpen(ctx, s.db, project)
}

// listOpen 은 ListOpen 의 몸이다. 읽는 면(q)을 받아 ReadTx 스냅숏(OpenSnapshot)도 같은 술어 · 같은 정렬로 읽는다.
func listOpen(ctx context.Context, q Reader, project string) ([]model.Item, error) {
	rows, err := q.QueryContext(ctx,
		`SELECT `+itemCols+` FROM item WHERE project = ? AND state = 'open' ORDER BY created_at, id`, project)
	if err != nil {
		return nil, fmt.Errorf("열린 항목 조회 실패(project=%q): %w", clip(project, 64), err)
	}
	defer rows.Close()

	var out []model.Item
	for rows.Next() {
		it, err := scanItem(rows)
		if err != nil {
			return nil, fmt.Errorf("항목 행 해석 실패: %w", err)
		}
		out = append(out, it)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("항목 목록 순회 실패: %w", err)
	}
	// 선행 조건은 행 순회가 끝난 뒤에 채운다 — 같은 커넥션에서 rows 를 열어 둔 채
	// 다른 질의를 던지면 드라이버에 따라 막힌다.
	for i := range out {
		if out[i].After, err = afterOf(ctx, q, out[i].Project, out[i].ID); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// CountOpen 은 열린 항목 수다.
//
// ListOpen 으로 대신하지 않는 이유는 소비자가 다르기 때문이다 — pick 의 선점 경로는
// 수 하나만 필요한데 ListOpen 은 항목 본문·경로·선행 조건까지 읽는다.
// ★ 술어는 ListOpen 과 **같아야 한다**(그쪽 주석을 보라).
//
// Tx 짝을 만들지 않는다 — 호출자가 없다. 선점 트랜잭션 밖에서 세는 것이 설계이고
// (표시용 숫자 하나 때문에 선점의 실패면을 넓히지 않는다), 호출자 없는 Tx 표면은
// 이 패키지가 만들지 않는다.
func (s *Store) CountOpen(ctx context.Context, project string) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM item WHERE project = ? AND state = 'open'`, project).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("열린 항목 수 조회 실패(project=%q): %w", clip(project, 64), err)
	}
	return n, nil
}

// ListItems 는 프로젝트의 **모든** 항목을 상태와 무관하게 낸다.
//
// ListOpen 과 나란히 두는 이유: 되쓰기(`fd export --to-legacy`)는 done·dropped 까지
// 옛 디렉토리(done/·dropped/)로 되돌려야 한다. ListOpen 으로 대신하면 종료된 항목이
// 통째로 안 나가고, 그 사실은 되쓴 트리를 원본과 대조하기 전에는 안 보인다.
func (s *Store) ListItems(ctx context.Context, project string) ([]model.Item, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+itemCols+` FROM item WHERE project = ? ORDER BY created_at, id`, project)
	if err != nil {
		return nil, fmt.Errorf("항목 전수 조회 실패(project=%q): %w", clip(project, 64), err)
	}
	defer rows.Close()

	var out []model.Item
	for rows.Next() {
		it, err := scanItem(rows)
		if err != nil {
			return nil, fmt.Errorf("항목 행 해석 실패: %w", err)
		}
		out = append(out, it)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("항목 목록 순회 실패: %w", err)
	}
	// 선행 조건은 행 순회가 끝난 뒤에 채운다(ListOpen 과 같은 이유 — 같은 커넥션에서
	// rows 를 열어 둔 채 다른 질의를 던지면 드라이버에 따라 막힌다).
	for i := range out {
		if out[i].After, err = afterOf(ctx, s.db, out[i].Project, out[i].ID); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// ListClosed 는 닫힌 항목을 **최근에 닫힌 순**으로 limit 개까지 내고, limit 에 안 잘린 전체 수를 함께 낸다.
//
// state 는 done · dropped 중 하나이거나 빈 문자열(둘 다)이다. 열린 항목은 여기서 안 낸다 —
// 그 정의는 ListOpen 한 곳에 있고(그쪽 주석의 술어 규율), 여기서 'open' 을 받으면 같은 이름의
// 목록이 두 곳에서 갈린다. 칸반 화면의 「끝남」 열이 이 함수의 유일한 소비자라 정렬을
// 오래된 순(ListItems)이 아니라 closed_at 최근순으로 둔다 — 끝난 것 중 볼 것은 최근 것이다.
// 전체 수는 그 열의 배지다(더 불러오기와 상관없이 끝난 것이 모두 몇 장인가). 목록과 같은 술어를 쓴다.
//
// ★ 닫힌 시각이 없는 행(closed_at NULL - 스키마가 막지 않는다)은 `NULLS LAST` 로 끝에 둔다. 적지 않으면 엔진마다
// 자리가 갈린다: SQLite 는 NULL 을 가장 작은 값으로 봐서 DESC 의 끝에, Postgres 는 가장 큰 값으로 봐서 DESC 의
// 처음에 둔다. 처음에 오면 시각 없는 옛 행이 「최근에 닫힌 것」 자리를 차지하고 limit 이 진짜 최근 것을 자른다.
//
// ★ limit 이 음수면 「전부」다(withLimit). 0 은 두 엔진 모두 빈 목록이다(전체 수는 그대로 낸다).
// HTTP 표면은 자기 기본값 · 상한으로 접은 양수만 넘긴다(handleListClosedItems) - 그것은 표면의 정책이고 이 계약과
// 겹치지 않는다.
func (s *Store) ListClosed(ctx context.Context, project string, state model.ItemState, limit int) ([]model.Item, int, error) {
	from, args := closedFrom(project, state)
	var total int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*)`+from, args...).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("닫힌 항목 수 조회 실패(project=%q): %w", clip(project, 64), err)
	}
	list, args := closedList(itemCols, project, state, limit)
	rows, err := s.db.QueryContext(ctx, list, args...)
	if err != nil {
		return nil, 0, fmt.Errorf("닫힌 항목 조회 실패(project=%q): %w", clip(project, 64), err)
	}
	defer rows.Close()

	var out []model.Item
	for rows.Next() {
		it, err := scanItem(rows)
		if err != nil {
			return nil, 0, fmt.Errorf("항목 행 해석 실패: %w", err)
		}
		out = append(out, it)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, fmt.Errorf("닫힌 항목 목록 순회 실패: %w", err)
	}
	return out, total, nil
}

// closedFrom 은 「닫힌 항목」의 거르기(FROM · WHERE)와 그 자리표시 값이다. ListClosed 의 전체 수와 closedList 가 같이 쓴다.
func closedFrom(project string, state model.ItemState) (string, []any) {
	if state != "" {
		return ` FROM item WHERE project = ? AND state = ?`, []any{project, string(state)}
	}
	return ` FROM item WHERE project = ? AND state IN ('done','dropped')`, []any{project}
}

// closedList 는 닫힌 항목을 cols 칸으로, **최근에 닫힌 순**으로 limit 개까지 읽는 질의다(정렬 · limit 의 뜻은 ListClosed 의 ★).
//
// ★ 거르기 · 정렬 · limit 은 이 한 곳에 있고 읽는 칸만 부르는 쪽이 고른다. ListClosed(항목 전부)와 ListClosedSummaries
// (보드의 표시 칸)가 같은 행을 같은 순서로 내야 한다 - 질의를 두 벌 두면 한쪽만 고친 날 「끝남」 열과 랜딩 이력이 갈린다.
func closedList(cols, project string, state model.ItemState, limit int) (string, []any) {
	from, args := closedFrom(project, state)
	return withLimit(`SELECT `+cols+from+` ORDER BY closed_at DESC NULLS LAST, id`, args, limit)
}

// ClosedSummary 는 닫힌 항목 한 장의 표시 칸이다(보드의 랜딩 이력 표). 본문 · 경로 · 꼬리표 · 선행 조건은 담지 않는다.
type ClosedSummary struct {
	ID          string
	Title       string
	State       model.ItemState
	CloseReason string
	LandedRef   string     // 러너가 실제로 fast-forward 한 sha. 없으면 빈 값
	ClosedAt    *time.Time // 닫힌 시각이 없는 행은 nil
}

// closedSummaryCols 는 ClosedSummary 의 칸이다. ListClosedSummaries 가 이 순서로 읽는다.
const closedSummaryCols = `id, title, state, close_reason, landed_ref, closed_at`

// ListClosedSummaries 는 ListClosed 와 같은 행(done · dropped 둘 다)을 같은 순서로 limit 개까지 내되 **표시 칸만** 읽는다
// (보드의 랜딩 이력). limit 의 뜻도 ListClosed 와 같다(closedList).
//
// ★ 왜 ListClosed 를 쓰지 않나. 그것은 항목 전부(본문 · paths · labels JSON)를 읽고 전체 수까지 센다. 보드는 그것을
// 다 버리는데, 한 행의 paths · labels JSON 이 깨지면 ListClosed 는 목록 전체를 오류로 내서 이력이 통째로 사라진다.
// 이 표가 찍는 칸은 그 JSON 과 무관하다. 닫힌 시각이 해석되지 않는 행은 여전히 오류다 - 그 칸은 이 표가 실제로
// 찍는 칸이고(지어내지 않는다), 옮기기 전 보드 질의도 그랬다.
func (s *Store) ListClosedSummaries(ctx context.Context, project string, limit int) ([]ClosedSummary, error) {
	q, args := closedList(closedSummaryCols, project, "", limit)
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("닫힌 항목 조회 실패(project=%q): %w", clip(project, 64), err)
	}
	defer rows.Close()

	var out []ClosedSummary
	for rows.Next() {
		var c ClosedSummary
		var state string
		var reason, landed, closed sql.NullString
		if err := rows.Scan(&c.ID, &c.Title, &state, &reason, &landed, &closed); err != nil {
			return nil, fmt.Errorf("닫힌 항목 행 해석 실패(project=%q): %w", clip(project, 64), err)
		}
		c.State, c.CloseReason, c.LandedRef = model.ItemState(state), str(reason), str(landed)
		if c.ClosedAt, err = parseNullTime(closed); err != nil {
			return nil, fmt.Errorf("닫힌 항목 시각 해석 실패(project=%q id=%q): %w", clip(project, 64), clip(c.ID, 64), err)
		}
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("닫힌 항목 목록 순회 실패(project=%q): %w", clip(project, 64), err)
	}
	return out, nil
}

// ValidateFinish 는 종료 인자가 성립하는지 본다.
// dropped 에 사유가 없으면 나중에 왜 버렸는지 되짚을 수 없다(스키마 CHECK 와 같은 규율,
// 다만 여기가 1차 방어다 — DB 제약 위반 문구는 무엇이 빠졌는지 말하지 않는다).
func ValidateFinish(outcome model.ItemState, closeReason string) error {
	switch outcome {
	case model.ItemDone:
		return nil
	case model.ItemDropped:
		if closeReason == "" {
			return errors.New("state=dropped 에는 사유가 필수다 — 사유 없는 폐기는 나중에 되짚을 수 없다")
		}
		return nil
	default:
		return fmt.Errorf("종료 상태는 done 또는 dropped 여야 한다(받은 값 %q)", clip(string(outcome), 32))
	}
}

// SetItemState 는 항목 상태를 바꾼다. 종료 상태(done/dropped)면 closed_at 을 함께 찍는다.
func (t *Tx) SetItemState(project, itemID string, state model.ItemState, closeReason string) error {
	switch state {
	case model.ItemOpen, model.ItemClaimed:
		// ★ 종료된 항목은 이 갈래로 다시 열리지 않는다.
		//
		// 술어가 없으면 이 UPDATE 가 done/dropped 행에도 그대로 닿아 상태를 되돌리고
		// close_reason·closed_at 을 NULL 로 지운다. 실측했다 — dropped 항목에
		// SetItemState(…, ItemOpen, "") 를 부르면 폐기 사유 "중복이라 접었다" 가 통째로
		// 사라지고 state=open 이 된다. 0행이 아니라 1행이라 affectedOne 도 통과한다.
		// 즉 원장이 조용히 거짓이 되고 되돌렸다는 자취조차 안 남는다.
		//
		// 이 갈래의 유일한 호출부는 ClaimItem 이고, 그 앞의 JudgeClaim 이 done/dropped 를
		// 먼저 거절한다(48-58줄). 그러나 그것은 상태에서 유추하는 **인프로세스 추론**이라
		// 회귀하면 그대로 뚫린다. JudgeClaim 이 종료 상태를 점유자 축보다 먼저 보는 이유와
		// 같은 규율이다 — 방어는 두 겹이어야 한다(53줄). 여기가 그 둘째 겹이고, 쓰기
		// 자리에 붙어 있어서 새 호출부가 생겨도 함께 따라간다.
		//
		// 같은 술어가 이미 반납 경로 둘에 있다(ReleaseClaim·ForceReleaseClaim 의
		// `AND state = 'claimed'`). item.state 를 쓰는 자리 중 여기만 술어가 없었다 —
		// affectedOne 주석과 같은 논법이다: 비대칭이 결함의 자리를 가리킨다.
		res, err := t.tx.ExecContext(t.ctx,
			`UPDATE item SET state = ?, close_reason = NULL, closed_at = NULL
			 WHERE project = ? AND id = ? AND state IN ('open', 'claimed')`,
			string(state), project, itemID)
		if err != nil {
			return fmt.Errorf("항목 상태 갱신 실패(project=%q id=%q state=%q): %w",
				clip(project, 64), clip(itemID, 64), state, err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return fmt.Errorf("항목 상태 갱신 결과 확인 실패(project=%q id=%q): %w",
				clip(project, 64), clip(itemID, 64), err)
		}
		if n == 0 {
			// affectedOne 을 그냥 쓰면 여기가 전부 NFItem 이 된다. 술어가 붙은 지금은
			// 0행의 사유가 둘이라(없는 항목 · 이미 끝난 항목) 가르지 않으면 그 둘이
			// 같은 화면이 된다.
			return t.closedOrMissing(project, itemID, state)
		}
		return nil
	case model.ItemDone, model.ItemDropped:
		// 운영 입구(finish · 웹 폐기)는 CloseItem 에 자기 입구 · 주체를 싣는다 - 이 갈래는 store 를 직접 부르는 자리(시험 · 도구)다.
		_, err := t.CloseItem(model.ItemRef{Project: project, Item: itemID}, state, closeReason, Closer{Via: CloseViaDirect})
		return err
	default:
		return fmt.Errorf("알 수 없는 항목 상태 %q", clip(string(state), 32))
	}
}

// CloseItem 은 항목을 닫는(open|claimed → done|dropped) 유일한 쓰기다: 종료 UPDATE · 선점 반납 · 마지막 자식 판정(closeTurn - 부모의
// 자식이 이 쓰기로 다 닫혔으면 item.children_closed 를 같은 트랜잭션에 넣는다)이 한 몸이다. 닫은 쓰기가 부모의 「닫을 차례」를 열었으면
// 그 전이(*CloseTurn)를 낸다 - 아니면 nil. 전이 판정 · 이벤트 INSERT 의 실패는 오류다(닫힘과 함께 롤백 - 저장점에 가두지 않는다:
// 닫힘만 커밋되면 그 전이는 다시 오지 않는다). by 는 닫는 입구 · 주체 · 세션이다(이벤트에 실린다).
func (t *Tx) CloseItem(ref model.ItemRef, state model.ItemState, closeReason string, by Closer) (*CloseTurn, error) {
	project, itemID := ref.Project, ref.Item
	if err := ValidateFinish(state, closeReason); err != nil {
		return nil, err
	}
	closedAt := by.At
	if closedAt.IsZero() {
		closedAt = time.Now()
	}
	now := fmtTime(atStamp(closedAt))
	// ★ 닫힘 전이는 open|claimed → done|dropped 하나다(직전 상태 술어). 술어가 없으면 이미 닫힌 항목을 다른 키의 finish · 웹 폐기
	//   뒤 finish 가 다시 닫아 첫 종료 사유 · 닫힌 시각을 덮고, 「마지막 자식이 닫혔다」 같은 전이 판정이 같은 자식에서 두 번 선다.
	//   0행은 없음과 이미 닫힘(ItemClosedError)으로 가른다(closedOrMissing - 여는 갈래와 같은 자리). 항목 종료를 쓰는 UPDATE 는 이것
	//   하나다(item_close_single_writer_test.go 가 소스에서 잰다).
	res, err := t.tx.ExecContext(t.ctx,
		`UPDATE item SET state = ?, close_reason = ?, closed_at = ?
		 WHERE project = ? AND id = ? AND state IN ('open', 'claimed')`,
		string(state), nullStr(closeReason), now, project, itemID)
	if err != nil {
		return nil, fmt.Errorf("항목 종료 실패(project=%q id=%q state=%q): %w",
			clip(project, 64), clip(itemID, 64), state, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return nil, fmt.Errorf("항목 종료 결과 확인 실패(project=%q id=%q): %w",
			clip(project, 64), clip(itemID, 64), err)
	}
	if n == 0 {
		return nil, t.closedOrMissing(project, itemID, state)
	}
	// ★ 종료하면 선점도 함께 반납한다.
	//
	// 앞선 판은 이 자리를 비워 뒀고, 그래서 끝난 항목의 선점이 영구히 살아남았다.
	// 증상이 셋으로 갈라졌다 — board 가 끝난 항목을 "이 세션이 쥐고 있다"로 계속 표시하고
	// (게시판의 신호 대 소음이 단조 악화하던 기존 결함의 재현이다),
	// pick 이 거절 대신 "맥락을 다시 낸다"를 실행하며,
	// 적격 판정이 그 항목을 claimed-by-self 로 분류해 **탈락 사유 분포가 거짓이 된다**.
	//
	// 반납은 여기 한 자리에 둔다. FinishItem 이 먼저 반납해도 아래는 멱등이다
	// (released_at IS NULL 조건이 이미 반납된 행을 건너뛴다).
	if _, err := t.tx.ExecContext(t.ctx,
		`UPDATE claim SET released_at = ? WHERE project = ? AND item_id = ? AND released_at IS NULL`,
		now, project, itemID); err != nil {
		return nil, fmt.Errorf("종료 시 선점 반납 실패(project=%q id=%q): %w",
			clip(project, 64), clip(itemID, 64), err)
	}
	// ★ 폐기(dropped)는 그 카드의 열린 보드 답 전달 줄을 이 Tx 로 덮는다(superseded - 받을 대화와 무관하게 전부). 닫는 길(보드 [폐기] ·
	//   finish(dropped) · 다시 물어 대체하는 닫기)이 모두 여기를 지나므로 한 자리다 - 버린 카드의 답이 물은 대화의 프롬프트에 계속 실리지
	//   않게. done 은 덮지 않는다: 닫힌 묻기 카드의 줄도 받으면 closed 로 끝난다(judge.DeliveryReceiveStep).
	if state == model.ItemDropped {
		if err := t.supersedeOpenDeliveries(project, itemID, 0, closedAt); err != nil {
			return nil, err
		}
	}
	// 닫기는 처리 흔적이다 - 묶인 세션의 계정 몫은 확인, 나머지는 처리됨(묶인 계정이 없으면 열린 대상 전부). 닫힌 카드의 몫을 먼저 치고
	// 부모의 닫을 차례 알림(closeTurn)을 그 뒤에 쓴다. by.HeldTurn(finish 의 관문 판정)이 있으면 그 차례의 답은 처리됨으로만 친다 - 이
	// UPDATE 뒤라 카드가 닫혀 지금 차례를 다시 읽을 수 없어 관문이 잰 값을 받는다.
	if err := t.NotifyTrace(TraceBy{Principal: by.Actor, At: closedAt, HeldTurn: by.HeldTurn}, project, itemID, by.SessionID, AckClose,
		HandledClose); err != nil {
		return nil, err
	}
	return t.closeTurn(ref, by)
}

// SetItemState 는 단발 트랜잭션으로 감싼 것이다.
func (s *Store) SetItemState(ctx context.Context, project, itemID string, state model.ItemState, closeReason string) error {
	return s.Tx(ctx, func(t *Tx) error { return t.SetItemState(project, itemID, state, closeReason) })
}

// SetLandedRef 는 랜딩된 sha 를 적는다.
//
// ★ 여기 들어가는 값은 **러너가 실제로 fast-forward 한 sha** 뿐이다.
// 기존 도구는 "메인 트리의 지금 HEAD"를 적어 남의 커밋이 이 항목의 랜딩 sha 로 박혔다(3회 관측).
// 그래서 이 함수는 sha 를 인자로만 받고, 어디서도 HEAD 를 읽지 않는다.
func (t *Tx) SetLandedRef(project, itemID, sha string) error {
	if sha == "" {
		return errors.New("랜딩 sha 가 비었다 — 파생 가능한 값을 여기서 지어내지 않는다")
	}
	res, err := t.tx.ExecContext(t.ctx,
		`UPDATE item SET landed_ref = ? WHERE project = ? AND id = ?`, sha, project, itemID)
	if err != nil {
		return fmt.Errorf("랜딩 sha 기록 실패(project=%q id=%q sha=%q): %w",
			clip(project, 64), clip(itemID, 64), clip(sha, 40), err)
	}
	// 없는 항목에 조용히 성공하면 이 함수를 만든 이유가 통째로 무너진다 —
	// "남의 커밋이 박히던 결함"을 고치려다 **아무 데도 안 박히면서 성공으로 보고**하게 된다.
	return affectedOne(res, NFItem, project, itemID)
}

// SetLandedRef 는 단발 트랜잭션으로 감싼 것이다.
//
// 이 래퍼가 없어서 SetItemState·FinishItem 만 Store 수준에 있고 이것만 Tx 전용이었다.
// 같은 성격의 함수 셋 중 하나만 표면이 다르면 호출부가 우회 경로를 만든다.
func (s *Store) SetLandedRef(ctx context.Context, project, itemID, sha string) error {
	return s.Tx(ctx, func(t *Tx) error { return t.SetLandedRef(project, itemID, sha) })
}

// SetLabels 는 항목의 꼬리표를 통째로 바꾼다.
//
// ★ **더하기·빼기 계산은 여기 없다.** 이 함수는 최종 집합을 받아 쓰기만 한다 —
// 계산은 judge.ApplyLabels 가 하고, 지금 값을 읽어 그 함수에 먹이는 것은 service 가
// 같은 트랜잭션 안에서 한다. 읽고-고쳐-쓰기를 호출자에게 맡기면 두 세션이 서로의
// 꼬리표를 지운다.
//
// ★ 원장을 **여기서** 남긴다. move 는 API 계층에서 남기지만(handlers_items.go 의
// s.publish) 이 쓰기는 그럴 수 없다 — before 를 아는 것은 같은 트랜잭션 안에서 읽은
// 쪽뿐이고, API 로 올려 보내면 원장의 정확성이 응답 왕복에 의존하게 된다.
// RemoveAfter 가 item.after.cut 을 store 에 둔 이유와 같다: 이 쓰기는 되돌리는 코드가
// 없고 **무엇이 붙어 있었는지가 바꾸는 순간 사라진다.**
//
// labels 는 표시 전용이고 배제 판정에 안 쓴다(설계 §5). 유일한 예외가 tickler 이고
// 그것도 배제가 아니라 굶김 축에서의 승격 부재다(judge/tickler.go).
// ★ **종료 상태는 여기서 안 본다.** 그 가드는 service 에 있다(`service.SetLabels`).
//
// 처음 판은 여기서 `ItemClosedError` 로 거절하려 했는데, 그 타입은 **상태 전이용**이다 —
// `State`(지금)와 `Want`(되돌리려던 것) 둘을 담고, api/errors.go 가 그것을
// "이미 %s 다 — %s 로 되돌릴 수 없다"로 찍는다. 꼬리표 수정은 상태 전이가 아니라
// `Want` 에 넣을 값이 없고, 현재 상태를 넣으면 **"이미 done 다 — done 로 되돌릴 수 없다"**
// 라는 틀린 문장이 사용자에게 나간다. 그래서 그 거절은 `service.RefusedError`(What·Reason·
// **Guidance**)로 service 에 두고, 이 함수는 쓰기만 한다.
func (t *Tx) SetLabels(project, itemID, sessionID string, w LabelWrite) error {
	before, err := t.GetItem(project, itemID)
	if err != nil {
		return err
	}

	labelsJSON, err := marshalStrings(w.Labels)
	if err != nil {
		return fmt.Errorf("항목 labels 직렬화 실패(id=%q): %w", clip(itemID, 64), err)
	}
	assignee, dispatched := before.Assignee, before.DispatchedBy
	if w.Assignee != nil {
		assignee = *w.Assignee
	}
	if w.DispatchedBy != nil {
		dispatched = *w.DispatchedBy
	}
	res, err := t.tx.ExecContext(t.ctx,
		`UPDATE item SET labels = ?, assignee = ?, dispatched_by = ? WHERE project = ? AND id = ?`,
		labelsJSON, nullStr(assignee), nullStr(dispatched), project, itemID)
	if err != nil {
		return fmt.Errorf("항목 labels 갱신 실패(project=%q id=%q): %w",
			clip(project, 64), clip(itemID, 64), err)
	}
	if err := affectedOne(res, NFItem, project, itemID); err != nil {
		return err
	}
	if w.DispatchedBy != nil && *w.DispatchedBy != "" {
		if err := t.markDispatched(project, itemID, *w.DispatchedBy); err != nil {
			return err
		}
	}
	if err := t.logHumanTurnEntry(project, itemID, before.Labels, w.Labels, sessionID); err != nil {
		return err
	}

	payload := map[string]any{
		"item":   clip(itemID, 100),
		"before": before.Labels,
		"after":  w.Labels,
	}
	for k, v := range w.Note {
		payload[k] = v
	}
	t.LogEvent("item.label", project, sessionID, payload)
	return nil
}

// LabelWrite 는 꼬리표 쓰기 한 번이다. 담당자 · 띄운 세션은 nil 이면 그대로 둔다 - 그 둘을 채울지는 service 가 같은 Tx 안에서
// 정한다(service 의 planLabelWrite). Note 는 item.label 이벤트에 더 실을 것(채운 담당자 · 띄운 세션)이다.
type LabelWrite struct {
	Labels       []string
	Assignee     *string
	DispatchedBy *string
	Note         map[string]any
}

// SetLabels 는 단발 트랜잭션으로 감싼 것이다(꼬리표만 쓴다).
func (s *Store) SetLabels(ctx context.Context, project, itemID string, labels []string, sessionID string) error {
	return s.Tx(ctx, func(t *Tx) error {
		return t.SetLabels(project, itemID, sessionID, LabelWrite{Labels: labels})
	})
}

// affectedOne 은 UPDATE 가 정확히 한 행을 건드렸는지 본다.
//
// 이 헬퍼를 둔 이유는 비대칭이 결함의 신호이기 때문이다 —
// SetSessionState·ForceReleaseClaim·ForceReleaseResource 는 RowsAffected 를 보는데
// SetItemState·SetLandedRef 는 안 봐서 **없는 항목 id 에 nil(성공)을 돌려주고 있었다.**
// 항목 id 오타 하나에 도구가 성공을 보고하고 원장에는 아무것도 안 남는다.
// 가드를 넣을 때는 같은 자원을 만지는 다른 명령을 반드시 함께 훑어야 한다.
func affectedOne(res sql.Result, what NotFoundKind, project, id string) error {
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("%s 갱신 결과 확인 실패(project=%q id=%q): %w",
			what, clip(project, 64), clip(id, 64), err)
	}
	if n == 0 {
		return notFound(what, project, id)
	}
	return nil
}

// closedOrMissing 은 0행이 "없는 항목"인지 "이미 끝난 항목"인지 가른다.
//
// 상태 가드가 붙은 UPDATE 는 0행의 사유가 둘이다. affectedOne 처럼 한 덩이로 접으면
// 항목 id 오타와 종료 되돌리기 시도가 글자 그대로 같은 오류가 되고, 그러면 조사가
// 다시 사용자 신고 충실도에 의존한다(notfound.go 가 고치려던 바로 그 합류다).
//
// 읽기를 한 번 더 하는 비용은 0행일 때만 든다 — 정상 갈래는 이 함수에 안 온다.
func (t *Tx) closedOrMissing(project, itemID string, want model.ItemState) error {
	cur, err := currentItemState(t.ctx, t.tx, project, itemID)
	if err != nil {
		return err
	}
	return itemClosed(project, itemID, cur, want)
}

// ClosedItemRefusal 은 항목 project/itemID 가 이미 닫혔으면 want 로 다시 닫기의 거절(ItemClosedError)을, 열려 있으면 nil 을 낸다. 상태 칸
// 하나만 읽는다(잠금 밖 - 마무리가 쓰기 트랜잭션 앞에서 끊는 관문이다. 닫힘의 정본은 CloseItem 의 직전 상태 술어다). 없는 항목은 NFItem 이다.
func (s *Store) ClosedItemRefusal(ctx context.Context, project, itemID string, want model.ItemState) error {
	cur, err := currentItemState(ctx, s.db, project, itemID)
	if err != nil || !cur.Closed() {
		return err
	}
	return itemClosed(project, itemID, cur, want)
}

// currentItemState 는 항목의 지금 상태 칸 하나다(없으면 NFItem).
func currentItemState(ctx context.Context, q dbtx, project, itemID string) (model.ItemState, error) {
	var cur string
	switch err := q.QueryRowContext(ctx, `SELECT state FROM item WHERE project = ? AND id = ?`, project, itemID).Scan(&cur); {
	case errors.Is(err, sql.ErrNoRows):
		return "", notFound(NFItem, project, itemID)
	case err != nil:
		return "", fmt.Errorf("항목 상태 재확인 실패(project=%q id=%q): %w", clip(project, 64), clip(itemID, 64), err)
	}
	return model.ItemState(cur), nil
}

// itemClosed 는 닫힌(cur) 항목을 want 로 바꾸려 한 거절이다. 좌표는 응답에 실린다(api.ClassifyError) - notFound 와 같은 규율로 원천에서
// 자른다.
func itemClosed(project, itemID string, cur, want model.ItemState) error {
	return &ItemClosedError{Project: clip(project, 64), ItemID: clip(itemID, 200), State: cur, Want: want}
}

// ─────────────────────────────────────────────────────────────────────────────
// claim — 원자적 선점
// ─────────────────────────────────────────────────────────────────────────────

// ClaimItem 은 항목을 선점한다.
//
// ★ 원자적이다. 이 트랜잭션은 BEGIN IMMEDIATE(Postgres 는 첫 문장의 전역 잠금)로 열리므로(store.go 의 Tx 주석 참조)
// "미선점 확인 → 삽입" 사이에 남이 끼어들 창이 없다.
// 이미 남의 것이면 **점유자를 담은 오류**(*ClaimHeldError)를 돌려준다 —
// 불리언 실패로 접으면 누구에게 물어야 하는지 알 수 없고, 그러면 다시 추측이 시작된다.
// at 은 **선점 시각**이다. 영값이면 지금이다(Beat·Touch 와 같은 문법).
//
// ★ 이 값도 화면 축이다 — ①의 회수 폼과 ③의 큐 표가 둘 다 `{{.Since}}부터` 로 찍는다.
// 그리고 이 함수는 그 시각을 **구조체에 담아 돌려주므로**(아래 return) 받은 값을 그대로
// 쓰면 안 된다: 서비스 시계는 나노초를 담는데 행은 마이크로초로 저장돼(timeLayout)
// "방금 만든 것"과 "다시 읽은 것"이 갈린다. atStamp 가 그 자리를 막는다.
func (t *Tx) ClaimItem(project, itemID, sessionID string, at time.Time) (model.Claim, error) {
	return t.ClaimItemAs(project, itemID, sessionID, "", at)
}

// ClaimItemAs 는 ClaimItem 에 요청이 밝힌 대화 cc(session_cc - 비면 밝히지 않음, judge.WriterOf)를 싣는다. 점유자가 있으면 그 선점의 주인
// 판정(Tx.ClaimOwned)이 이 cc 로 잰다 - 같은 카드의 지금 대화면 재개, 같은 대화의 다른 카드(형제)의 선점은 거절(재개는 카드마다다),
// 같은 카드라도 /clear 전 대화의 늦은 요청이면 거절이다.
func (t *Tx) ClaimItemAs(project, itemID, sessionID, cc string, at time.Time) (model.Claim, error) {
	found := true
	var state model.ItemState
	switch it, err := t.GetItem(project, itemID); {
	case err == nil:
		state = it.State
	case errors.Is(err, ErrNotFound):
		found = false
	default:
		return model.Claim{}, err
	}

	cur, curErr := t.claimRow(project, itemID)
	holder := ""
	if curErr == nil && cur.ReleasedAt == nil {
		holder = cur.SessionID
	} else if curErr != nil && !errors.Is(curErr, ErrNotFound) {
		return model.Claim{}, curErr
	}
	w := ClaimWriter{Session: sessionID, CC: cc, At: at}
	own, err := t.ClaimOwned(holder, w)
	if err != nil {
		return model.Claim{}, err
	}
	if c, done, err := claimAnswer(project, itemID, JudgeClaim(found, state, holder, sessionID, own), cur, holder); done {
		return c, err
	}

	if t.s.claimGap != nil { // 시험의 끼움 자리(Store.claimGap) - 운영은 nil 이다
		if err := t.s.claimGap(t); err != nil {
			return model.Claim{}, err
		}
	}
	now := atStamp(at)
	written, err := t.writeClaim(project, itemID, sessionID, now)
	if err != nil {
		return model.Claim{}, err
	}
	if !written {
		return t.claimTakenMeanwhile(project, itemID, w, state)
	}
	if err := t.SetItemState(project, itemID, model.ItemClaimed, ""); err != nil {
		return model.Claim{}, err
	}
	// 실제로 쓴 선점은 처리 흔적이다 - 그 세션의 계정 몫은 확인, 다른 계정 몫은 처리됨(먼저 집은 세션이 맡는다). 이어 쥐기는 쓰기 0 이라 여기 안 온다.
	if err := t.NotifyTrace(TraceBy{Principal: t.principal(), At: now}, project, itemID, sessionID, AckClaim, HandledClaim); err != nil {
		return model.Claim{}, err
	}
	return model.Claim{Project: project, ItemID: itemID, SessionID: sessionID, At: now}, nil
}

// ClaimItem 은 단발 트랜잭션으로 감싼 것이다.
func (s *Store) ClaimItem(ctx context.Context, project, itemID, sessionID string, at time.Time) (model.Claim, error) {
	var c model.Claim
	err := s.Tx(ctx, func(t *Tx) error {
		var e error
		c, e = t.ClaimItem(project, itemID, sessionID, at)
		return e
	})
	return c, err
}

// writeClaim 은 선점 행을 쓴다. 반납 안 된 행이 키 자리에 있어 안 썼으면 false 다(오류가 아니다).
func (t *Tx) writeClaim(project, itemID, sessionID string, now time.Time) (bool, error) {
	// PK 가 (project, item_id) 라 **반납된 선점 행이 그대로 남아 있다**.
	// 그래서 단순 INSERT 가 아니라 upsert 여야 한다 — 재선점이 PK 위반으로 죽으면
	// 한 번 반납한 항목을 아무도 다시 못 집는다.
	//
	// ★ 덮는 것은 **반납된 행만**이다(DO UPDATE … WHERE). ClaimItem 의 점유자 확인이 살아 있는 선점을 이미
	//   거절했으므로 쓰기가 한 줄로 서는 동안(SQLite 는 BEGIN IMMEDIATE, Postgres 는 전역 잠금)은 이 조건이 늘 참이다.
	//   그 직렬성이 어디서 깨져 확인 뒤에 남의 선점이 생기면, 조건 없는 upsert 는 SQLite 에서 그것을 말없이 덮고
	//   Postgres 에서는 트리거 claim_one_live_holder 의 23505 로 트랜잭션을 버린다 - 그 응답은 「선점 행 중복」이라
	//   점유자를 못 댄다. 조건을 걸면 두 엔진 모두 0행으로 끝나고 트랜잭션이 살아, ClaimItem 이 점유자를 다시 읽어
	//   낸다(claimTakenMeanwhile).
	res, err := t.tx.ExecContext(t.ctx, `
		INSERT INTO claim(project, item_id, session_id, at, released_at, force_reason)
		VALUES (?, ?, ?, ?, NULL, NULL)
		ON CONFLICT(project, item_id) DO UPDATE SET
		  session_id = excluded.session_id, at = excluded.at, released_at = NULL, force_reason = NULL
		WHERE claim.released_at IS NOT NULL`,
		project, itemID, sessionID, fmtTime(now))
	if err != nil {
		// 등록 안 된 session_id 로 선점하면 여기서 FK 위반이 난다 — 항목 id 중복과 같은 형태다.
		return false, writeErr(err, writeTarget{
			Target: TargetClaim, Project: project, ID: itemID,
			RefHint: fmt.Sprintf("항목 %s/%s · 세션 %s",
				clip(project, 64), clip(itemID, 64), clip(sessionID, 64)),
		}, "선점 기록 실패(project=%q item=%q session=%q)",
			clip(project, 64), clip(itemID, 64), clip(sessionID, 64))
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("선점 기록 결과 확인 실패(project=%q item=%q): %w",
			clip(project, 64), clip(itemID, 64), err)
	}
	return n > 0, nil
}

// claimTakenMeanwhile 은 선점 upsert 가 0행으로 끝났을 때의 답이다. 반납 안 된 행이 키 자리에 있어 안 덮었다는
// 뜻이고, 점유자 확인 뒤에 그 행이 생겼다는 뜻이라 쓰기 직렬성의 결함이다 - 경고로 남긴다. 답은 그 점유자로 같은
// 판정(JudgeClaim · claimAnswer)을 다시 돌려 낸다: 남이면 점유자를 담은 ClaimHeldError, 자기면 이어 쥐기다.
func (t *Tx) claimTakenMeanwhile(project, itemID string, w ClaimWriter, state model.ItemState) (model.Claim, error) {
	sessionID := w.Session
	live, err := t.LiveClaim(project, itemID)
	if err != nil {
		return model.Claim{}, fmt.Errorf("선점이 0행으로 끝났는데 살아 있는 점유자를 못 읽었다(project=%q item=%q): %w",
			clip(project, 64), clip(itemID, 64), err)
	}
	t.s.log.Warn("선점 확인 뒤에 살아 있는 선점이 생겼다 - 쓰기가 한 줄로 서지 않았다",
		"project", clip(project, 64), "item", clip(itemID, 64), "holder", clip(live.SessionID, 64),
		"requester", clip(sessionID, 64))
	own, err := t.ClaimOwned(live.SessionID, w)
	if err != nil {
		return model.Claim{}, err
	}
	if c, done, err := claimAnswer(project, itemID, JudgeClaim(true, state, live.SessionID, sessionID, own), live, live.SessionID); done {
		return c, err
	}
	// 점유자가 있는데 쓰라는 판정은 JudgeClaim 이 내지 않는다 - 나오면 판정 규칙이 바뀐 것이다.
	return model.Claim{}, fmt.Errorf("선점이 0행으로 끝났는데 판정이 쓰기를 허락했다(project=%q item=%q holder=%q)",
		clip(project, 64), clip(itemID, 64), clip(live.SessionID, 64))
}

// claimAnswer 는 선점 판정을 ClaimItem 의 답으로 접는다. 이어 쥐기면 지금 행, 남의 선점이면 점유자를 담은
// ClaimHeldError, 그 밖의 거절이면 ClaimRefusedError 이고, 셋 다 done 이다. 쓰기로 갈 차례면 done 이 false 다.
func claimAnswer(project, itemID string, v ClaimVerdict, cur model.Claim, holder string) (model.Claim, bool, error) {
	switch {
	case v.Resume:
		return cur, true, nil
	case !v.OK && holder != "":
		return model.Claim{}, true, &ClaimHeldError{
			Project: project, ItemID: itemID, Holder: holder, At: cur.At, Reason: v.Reason, Sibling: v.Sibling, SameCard: v.SameCard,
			HolderWorktree: v.HolderWorktree}
	case !v.OK:
		return model.Claim{}, true, &ClaimRefusedError{Project: project, ItemID: itemID, Reason: v.Reason}
	}
	return model.Claim{}, false, nil
}

func (t *Tx) claimRow(project, itemID string) (model.Claim, error) {
	return claimRow(t.ctx, t.tx, project, itemID)
}

// claimCols 는 선점 조회의 칼럼 목록이다. scanClaim 이 이 순서로 읽는다.
const claimCols = `project, item_id, session_id, at, released_at, force_reason`

// scanClaim 은 claimCols 순서의 한 행을 읽는다. claimRow(한 항목) 와 ListLiveClaims(프로젝트 전체)가 같이 쓴다.
func scanClaim(sc interface{ Scan(...any) error }) (model.Claim, error) {
	var c model.Claim
	var at string
	var released, force sql.NullString
	if err := sc.Scan(&c.Project, &c.ItemID, &c.SessionID, &at, &released, &force); err != nil {
		return model.Claim{}, err
	}
	c.ForceReason = str(force)
	var err error
	if c.At, err = parseTime(at); err != nil {
		return model.Claim{}, err
	}
	if c.ReleasedAt, err = parseNullTime(released); err != nil {
		return model.Claim{}, err
	}
	return c, nil
}

func claimRow(ctx context.Context, q Reader, project, itemID string) (model.Claim, error) {
	c, err := scanClaim(q.QueryRowContext(ctx, `
		SELECT `+claimCols+`
		FROM claim WHERE project = ? AND item_id = ?`, project, itemID))
	if errors.Is(err, sql.ErrNoRows) {
		return c, notFound(NFClaim, project, itemID)
	}
	if err != nil {
		return c, fmt.Errorf("선점 조회 실패(project=%q item=%q): %w",
			clip(project, 64), clip(itemID, 64), err)
	}
	return c, nil
}

// ListLiveClaims 는 프로젝트에서 반납되지 않은 선점 전부를 **쥔 시각 순**으로 낸다(보드의 큐 패널).
//
// ★ 살아 있는 세션 목록에서 뽑지 않는다. 창 밖 세션이 쥔 선점이야말로 회수가 필요한 경우인데,
// 세션에서 뽑으면 그것이 화면에서 통째로 사라진다.
//
// ★ 같은 시각의 선점은 항목 id 로 끝을 맺는다. 적지 않으면 같은 시각 행의 순서를 엔진이 고르고(정렬이 안정적이라는
// 보장이 어느 쪽에도 없다) 보드의 줄 순서가 새로고침마다 · 엔진마다 갈린다.
func (s *Store) ListLiveClaims(ctx context.Context, project string) ([]model.Claim, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT `+claimCols+` FROM claim
		WHERE project = ? AND released_at IS NULL ORDER BY at, item_id`, project)
	if err != nil {
		return nil, fmt.Errorf("살아 있는 선점 조회 실패(project=%q): %w", clip(project, 64), err)
	}
	defer rows.Close()
	var out []model.Claim
	for rows.Next() {
		c, err := scanClaim(rows)
		if err != nil {
			return nil, fmt.Errorf("살아 있는 선점 행 해석 실패(project=%q): %w", clip(project, 64), err)
		}
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("살아 있는 선점 순회 실패(project=%q): %w", clip(project, 64), err)
	}
	return out, nil
}

// GetClaim 은 항목의 선점 행을 읽는다(반납된 것도 낸다 — 이력이 자산이다).
func (s *Store) GetClaim(ctx context.Context, project, itemID string) (model.Claim, error) {
	return claimRow(ctx, s.db, project, itemID)
}

// LiveClaim 은 **지금 살아 있는** 선점을 낸다. 없거나 반납됐으면 NFLiveClaim 이다.
//
// GetClaim 과 갈라 둔 이유: claim 은 (project, item) 업서트 한 행이라 항목 id 가 선점
// 인스턴스를 고정하지 못한다 — 반납·재선점이 같은 행을 덮는다. 회수처럼 **정체를
// 트랜잭션 안에서 확정**해야 하는 자리는 이것을 쓴다. 밖에서 읽은 점유자는 커밋까지
// 낡을 수 있고, 그 낡은 정체로 회수하면 산 세션의 선점을 끊으면서 원장에는 옛
// 점유자가 영구히 남는다.
func (t *Tx) LiveClaim(project, itemID string) (model.Claim, error) {
	return liveClaim(t.ctx, t.tx, project, itemID)
}

// liveClaim 은 LiveClaim 의 몸이다(읽는 면 q 를 받아 ReadTx 스냅숏도 같은 판정으로 읽는다).
func liveClaim(ctx context.Context, q Reader, project, itemID string) (model.Claim, error) {
	c, err := claimRow(ctx, q, project, itemID)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return model.Claim{}, notFound(NFLiveClaim, project, itemID)
		}
		return model.Claim{}, err
	}
	if c.ReleasedAt != nil {
		return model.Claim{}, notFound(NFLiveClaim, project, itemID)
	}
	return c, nil
}

// liveClaimed 는 지금 살아 있는 선점이 있는가다(칸반 열의 선점 축, board.Column 의 claimed). 선점 행이 없거나 반납됐으면
// 거짓이고, 그 밖의 읽기 실패는 오류다 - 못 읽은 것을 「선점 없음」으로 접으면 열 판정이 조용히 틀린다.
func liveClaimed(ctx context.Context, q Reader, project, itemID string) (bool, error) {
	_, err := liveClaim(ctx, q, project, itemID)
	if errors.Is(err, ErrNotFound) {
		return false, nil
	}
	return err == nil, err
}

// Claimed 는 트랜잭션 안에서 읽은 살아 있는 선점 유무다(liveClaimed).
func (t *Tx) Claimed(project, itemID string) (bool, error) {
	return liveClaimed(t.ctx, t.tx, project, itemID)
}

// ReleaseClaim 은 자기 선점을 반납한다. 「자기」는 선점 주인 판정(Tx.ClaimOwned)이다. 이 길은 요청 대화(cc)를 받지 않아 형제 갈래가 없다
// (judge.WriterOf 의 Unproven) - 같은 카드만이고, 계정으로 연 카드면 그 계정 · 기기의 주체여야 한다. 형제 카드의 놓기는 cc 를 실은
// service 의 LeaveClaim 이다.
//
// **남의 선점은 반납할 수 없다.** 자동 회수 코드 경로가 존재하지 않고, 강제 회수는
// 사유를 필수로 받는 별도 함수(ForceReleaseClaim)다 — 생존 판정의 정본이 없어
// "만료 = 죽음"이 성립하지 않기 때문이다(실측으로 두 번 틀렸다).
func (t *Tx) ReleaseClaim(project, itemID, sessionID string) error {
	cur, err := t.claimRow(project, itemID)
	if err != nil {
		return err
	}
	if cur.ReleasedAt != nil {
		return nil // 이미 반납됐다. 멱등하게 통과시킨다
	}
	now := time.Now()
	own, err := t.ClaimOwned(cur.SessionID, ClaimWriter{Session: sessionID, At: now})
	if err != nil {
		return err
	}
	if !own.Owns() {
		return &ClaimHeldError{
			Project: project, ItemID: itemID, Holder: cur.SessionID, At: cur.At,
			Reason: ReleaseHeldReason(cur.SessionID, sessionID)}
	}
	if _, err := t.tx.ExecContext(t.ctx,
		`UPDATE claim SET released_at = ? WHERE project = ? AND item_id = ?`,
		fmtTime(now), project, itemID); err != nil {
		return fmt.Errorf("선점 반납 실패(project=%q item=%q): %w",
			clip(project, 64), clip(itemID, 64), err)
	}
	// 열린 항목으로 되돌린다. 종료된 항목이면 FinishItem 이 이미 상태를 바꿨다.
	if _, err := t.tx.ExecContext(t.ctx,
		`UPDATE item SET state = 'open' WHERE project = ? AND id = ? AND state = 'claimed'`,
		project, itemID); err != nil {
		return fmt.Errorf("항목 상태 되돌리기 실패(project=%q item=%q): %w",
			clip(project, 64), clip(itemID, 64), err)
	}
	return nil
}

// ReleaseClaim 은 단발 트랜잭션으로 감싼 것이다.
func (s *Store) ReleaseClaim(ctx context.Context, project, itemID, sessionID string) error {
	return s.Tx(ctx, func(t *Tx) error { return t.ReleaseClaim(project, itemID, sessionID) })
}

// ForceReleaseClaim 은 남의 선점을 회수한다. **사유가 필수다.**
//
// 회수는 사람만 한다. 자동 만료가 없는 이유는 스키마 주석에 있다 —
// 죽었다고 판정한 세션이 그 뒤 6커밋을 랜딩한 실측이 있다.
// 회수 행위 자체는 judgment(kind='decision') 으로 함께 남기는 것이 상위 계층의 몫이다.
func (t *Tx) ForceReleaseClaim(project, itemID, reason string) error {
	if reason == "" {
		return errors.New("강제 반납에는 사유가 필수다 — 사유 없는 회수는 나중에 되짚을 수 없다")
	}
	res, err := t.tx.ExecContext(t.ctx, `
		UPDATE claim SET released_at = ?, force_reason = ?
		WHERE project = ? AND item_id = ? AND released_at IS NULL`,
		fmtTime(time.Now()), reason, project, itemID)
	if err != nil {
		return fmt.Errorf("선점 강제 반납 실패(project=%q item=%q): %w",
			clip(project, 64), clip(itemID, 64), err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("선점 강제 반납 결과 확인 실패(project=%q item=%q): %w",
			clip(project, 64), clip(itemID, 64), err)
	}
	if n == 0 {
		return notFound(NFLiveClaim, project, itemID)
	}
	if _, err := t.tx.ExecContext(t.ctx,
		`UPDATE item SET state = 'open' WHERE project = ? AND id = ? AND state = 'claimed'`,
		project, itemID); err != nil {
		return fmt.Errorf("항목 상태 되돌리기 실패(project=%q item=%q): %w",
			clip(project, 64), clip(itemID, 64), err)
	}
	return nil
}

// ForceReleaseClaim 은 단발 트랜잭션으로 감싼 것이다.
func (s *Store) ForceReleaseClaim(ctx context.Context, project, itemID, reason string) error {
	return s.Tx(ctx, func(t *Tx) error { return t.ForceReleaseClaim(project, itemID, reason) })
}

// FinishItem 은 선점 반납과 항목 종료를 **한 트랜잭션에서** 처리한다.
//
// 기존 규율은 이 순서를 산문으로 강제했고(문서 → done → add → unregister),
// 순서를 어긴 세션이 실제로 있었다. 원자화하면 검산할 순서 자체가 사라진다.
//
// 이 꼴은 store 를 직접 부르는 자리(시험 · 도구)의 것이다(입구 CloseViaDirect). 운영 입구(service 의 finish)는 FinishItemAs 로 자기
// 입구 · 주체를 싣고 마지막 자식 전이를 받는다.
func (t *Tx) FinishItem(project, itemID, sessionID string, outcome model.ItemState, closeReason string) error {
	_, err := t.FinishItemAs(model.ItemRef{Project: project, Item: itemID}, outcome, closeReason,
		Closer{Via: CloseViaDirect, SessionID: sessionID})
	return err
}

// FinishItemAs 는 by.SessionID 세션이 항목 ref 를 끝낸다(FinishItem 과 같은 판정): 남의 살아 있는 선점이면 ClaimHeldError, 제 선점은
// 반납하고 CloseItem 으로 닫는다. 「제 선점」은 선점 주인 판정(Tx.ClaimOwned - by.SessionCC 가 요청이 밝힌 대화)이다: 같은 카드이거나
// 한 계정의 한 기기 안에서 같은 대화의 형제 카드. 닫은 쓰기가 부모의 「닫을 차례」를 열었으면 그 전이를 낸다(CloseItem).
func (t *Tx) FinishItemAs(ref model.ItemRef, outcome model.ItemState, closeReason string, by Closer) (*CloseTurn, error) {
	project, itemID, sessionID := ref.Project, ref.Item, by.SessionID
	if err := ValidateFinish(outcome, closeReason); err != nil {
		return nil, err
	}
	cur, err := t.claimRow(project, itemID)
	var own ClaimOwnership
	if err == nil && cur.ReleasedAt == nil {
		if own, err = t.ClaimOwned(cur.SessionID, ClaimWriter{Session: sessionID, CC: by.SessionCC, At: by.At}); err != nil {
			return nil, err
		}
	}
	switch {
	case err == nil && cur.ReleasedAt == nil && !own.Owns() && cur.SessionID == sessionID:
		return nil, &ClaimHeldError{Project: project, ItemID: itemID, Holder: cur.SessionID, At: cur.At, SameCard: true,
			Reason: judge.SameCardNotOwner}
	case err == nil && cur.ReleasedAt == nil && !own.Owns() && own.Undisclosed:
		// 같은 대화의 형제 카드가 쥔 선점인데 요청이 대화를 안 밝혔다(옛 클라이언트 · cc 를 못 읽은 fd) - 판정은 그대로 거절이지만 처방은
		// 회수가 아니다(leave 의 같은 경우와 한 글 - judge.UndisclosedSiblingReason · API 의 judge.UndisclosedSiblingGuidance). 워크트리 이름은
		// 응답 전용 칸에만 싣는다 - 이 오류의 글은 item.finish.fail 에 남는다.
		return nil, &ClaimHeldError{Project: project, ItemID: itemID, Holder: cur.SessionID, At: cur.At, Undisclosed: true,
			HolderWorktree: own.HolderWorktree, Reason: judge.UndisclosedSiblingReason(itemID, cur.SessionID)}
	case err == nil && cur.ReleasedAt == nil && !own.Owns():
		return nil, &ClaimHeldError{
			Project: project, ItemID: itemID, Holder: cur.SessionID, At: cur.At,
			Reason: FinishHeldReason(cur.SessionID, sessionID)}
	case err == nil && cur.ReleasedAt == nil:
		if _, err := t.tx.ExecContext(t.ctx,
			`UPDATE claim SET released_at = ? WHERE project = ? AND item_id = ?`,
			fmtTime(time.Now()), project, itemID); err != nil {
			return nil, fmt.Errorf("종료 시 선점 반납 실패(project=%q item=%q): %w",
				clip(project, 64), clip(itemID, 64), err)
		}
	case err != nil && !errors.Is(err, ErrNotFound):
		return nil, err
	}
	return t.CloseItem(ref, outcome, closeReason, by)
}

// FinishItem 은 단발 트랜잭션으로 감싼 것이다.
func (s *Store) FinishItem(ctx context.Context, project, itemID, sessionID string, outcome model.ItemState, closeReason string) error {
	return s.Tx(ctx, func(t *Tx) error {
		return t.FinishItem(project, itemID, sessionID, outcome, closeReason)
	})
}

// ClaimedItems 는 세션이 지금 쥐고 있는 항목 id 를 낸다.
// ReleasedItems 는 이 세션이 since 이후에 **반납한** 항목이다.
//
// ★ ClaimedItems 의 짝이다. 처방이 "선점 0건"만 보면 "한 번도 안 집었다"와
// "방금 finish 로 제대로 끝냈다"가 똑같이 보인다 — finish 가 선점을 반납하기 때문이다.
// 그 둘을 가르려면 반납 사실이 필요하고, 그 사실은 claim.released_at 에만 있다.
//
// 항목 상태(done/dropped)로 거르지 않는다. 이 질문은 "이 세션이 손을 뗐나"이지
// "항목이 어떻게 끝났나"가 아니다 — 남이 회수해 간 경우까지 여기 걸리는 편이 맞다.
// 그때도 이 세션은 더 이상 그 항목을 쥐고 있지 않다는 것이 참이기 때문이다.
func (s *Store) ReleasedItems(ctx context.Context, sessionID string, since time.Time) ([]string, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT item_id FROM claim
		 WHERE session_id = ? AND released_at IS NOT NULL AND released_at > ?
		 ORDER BY item_id`, sessionID, fmtTime(since))
	if err != nil {
		return nil, fmt.Errorf("반납 목록 조회 실패(session_id=%q): %w", clip(sessionID, 64), err)
	}
	defer rows.Close()

	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("반납 행 해석 실패: %w", err)
		}
		out = append(out, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("반납 목록 순회 실패: %w", err)
	}
	return out, nil
}

func (s *Store) ClaimedItems(ctx context.Context, sessionID string) ([]string, error) {
	return claimedItems(ctx, s.db, sessionID)
}

// ClaimedItems 는 트랜잭션 안에서 읽는 같은 목록이다 - 세션 닫기가 done 을 쓰는 트랜잭션에서 살아 있는 선점을 다시 잰다
// (service 의 SetState). 쓰기 잠금 안이라 읽은 뒤 쓰기 전에 남이 선점을 더할 틈이 없다.
func (t *Tx) ClaimedItems(sessionID string) ([]string, error) {
	return claimedItems(t.ctx, t.tx, sessionID)
}

// ClaimedItemsIn 은 카드 sessionID 가 프로젝트 project 에서 지금 쥔 항목 id 다(글자 순) - 이 Tx(쓰기 잠금) 안에서 읽는다. 항목 없는 일괄
// 놓기(service 의 LeaveClaim)의 대상이다: 행위 카드의 선점만, 그 놓기가 놓을 프로젝트의 것만(같은 대화의 다른 카드가 쥔 선점은 지목해서만
// 놓는다).
func (t *Tx) ClaimedItemsIn(project, sessionID string) ([]string, error) {
	var out []string
	err := eachRow(t.ctx, t.tx, `SELECT item_id FROM claim WHERE project = ? AND session_id = ? AND released_at IS NULL ORDER BY item_id`,
		[]any{project, sessionID}, "카드의 선점", func(rs *rowSet) error {
			var id string
			if err := rs.Scan(&id); err != nil {
				return err
			}
			out = append(out, id)
			return nil
		})
	return out, err
}

func claimedItems(ctx context.Context, q Reader, sessionID string) ([]string, error) {
	rows, err := q.QueryContext(ctx,
		`SELECT item_id FROM claim WHERE session_id = ? AND released_at IS NULL ORDER BY item_id`, sessionID)
	if err != nil {
		return nil, fmt.Errorf("선점 목록 조회 실패(session_id=%q): %w", clip(sessionID, 64), err)
	}
	defer rows.Close()

	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("선점 행 해석 실패: %w", err)
		}
		out = append(out, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("선점 목록 순회 실패: %w", err)
	}
	return out, nil
}

// ClaimedRefs 는 이 세션이 쥔 선점을 **프로젝트와 함께** 낸다.
//
// ★★ **이 함수가 없어서 교차 프로젝트 선점의 항목이 처방에서 통째로 빠졌다.**
// 선점 조회는 원래부터 프로젝트 무관인데(키가 session_id 하나다), 그 id 로 항목을 읽는
// 쪽은 **세션의 프로젝트**에서 찾았다. 루트 카드가 멤버 레포에 남긴 선점은 그 조회가
// 실패해 경고 로그 한 줄만 남기고 건너뛰어졌다 — 즉 「선점을 쥔 채 세션이 끝난다」는
// 처방이 그 선점에 대해서만 **원리적으로 안 났다**. fd 가 세운 원칙(죽은 선점은 사람이
// 판정해서 푼다)이 정확히 그 자리에서 안 섰다.
//
// 항목 id 순으로 정렬한다 — 처방 문면에 그대로 실리므로 같은 상태에 같은 문장이어야 한다.
// 같은 id 를 두 프로젝트에서 쥐면 id 만으로는 순서가 안 정해지고(PK 가 (project, item_id)다) 엔진마다 갈리므로
// project 로 끝을 맺는다.
func (s *Store) ClaimedRefs(ctx context.Context, sessionID string) ([]model.Claim, error) {
	return claimedRefs(ctx, s.db, sessionID)
}

// ClaimedRefs 는 이 Tx(쓰기 잠금) 안에서 읽는 같은 목록이다 - 선점 회수 · 넘겨받기가 반납 뒤 그 카드에 남은 선점을 다시 잰다
// (service 의 reclaimTx - 남은 선점이 선언한 발자국만 남긴다).
func (t *Tx) ClaimedRefs(sessionID string) ([]model.Claim, error) {
	return claimedRefs(t.ctx, t.tx, sessionID)
}

func claimedRefs(ctx context.Context, q Reader, sessionID string) ([]model.Claim, error) {
	rows, err := q.QueryContext(ctx,
		`SELECT project, item_id FROM claim
		 WHERE session_id = ? AND released_at IS NULL ORDER BY item_id, project`, sessionID)
	if err != nil {
		return nil, fmt.Errorf("선점 좌표 조회 실패(session_id=%q): %w", clip(sessionID, 64), err)
	}
	defer rows.Close()
	var out []model.Claim
	for rows.Next() {
		var c model.Claim
		if err := rows.Scan(&c.Project, &c.ItemID); err != nil {
			return nil, fmt.Errorf("선점 좌표 행 해석 실패: %w", err)
		}
		c.SessionID = sessionID
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("선점 좌표 순회 실패: %w", err)
	}
	return out, nil
}

// ClaimedItemsLabeled 는 이 세션이 쥔 선점을 **화면 표기**로 낸다.
//
// ★ **ClaimedItems 와 짝이지만 쓰임이 다르다.** 저쪽은 기계 축이다 — 반납(LeaveClaim)이
// 그 값을 항목 id 로 그대로 쓰므로 접두가 붙으면 «그런 항목이 없다»가 된다. 이쪽은
// 사람이 읽는 축이라, 다른 프로젝트의 선점이면 `프로젝트/항목` 으로 찍는다.
//
// ★ **왜 필요한가.** 선점 조회는 원래부터 프로젝트 무관이었다(키가 session_id 하나다).
// 그래서 루트 카드가 멤버 레포에 남긴 선점은 **세어지기는 했다** — 다만 이름만 나와서,
// 그 항목을 자기 큐에서 찾던 사람이 못 찾았다. 세는 것과 어디 있는지 말하는 것은 다르다.
//
// ★ 접두는 **갈릴 때만** 붙는다. 단일 레포에서는 지금까지와 글자 그대로 같은 문자열이라
// (Dependents·DependentItems 가 쓰는 것과 같은 어법) 옛 처방 문면이 안 바뀐다.
func (s *Store) ClaimedItemsLabeled(ctx context.Context, sessionID string) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT CASE WHEN c.project = se.project THEN c.item_id
		            ELSE c.project || '/' || c.item_id END AS name
		FROM claim c JOIN session se ON se.id = c.session_id
		WHERE c.session_id = ? AND c.released_at IS NULL
		ORDER BY name`, sessionID)
	if err != nil {
		return nil, fmt.Errorf("선점 표기 조회 실패(session_id=%q): %w", clip(sessionID, 64), err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("선점 표기 행 해석 실패: %w", err)
		}
		out = append(out, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("선점 표기 순회 실패: %w", err)
	}
	return out, nil
}

// ─────────────────────────────────────────────────────────────────────────────
// pick_eval
// ─────────────────────────────────────────────────────────────────────────────

// RecordPickEval 은 추천 1건과 **탈락 사유 전부**를 남긴다.
// 사유가 없으면 큐는 블랙박스가 되고, 블랙박스는 두 번째 세션부터 무시된다.
func (t *Tx) RecordPickEval(e model.PickEval) error {
	rejected := e.Rejected
	if rejected == nil {
		rejected = []model.Rejection{}
	}
	buf, err := json.Marshal(rejected)
	if err != nil {
		return fmt.Errorf("탈락 사유 직렬화 실패(project=%q session=%q): %w",
			clip(e.Project, 64), clip(e.SessionID, 64), err)
	}
	// 빈 목록은 NULL 로 간다. 빈 배열로 쓰면 "단독이었다"와
	// "묶음을 냈는데 구성원이 0이었다"가 저장에서 같아진다 — 후자는 상태가 아니다.
	var with any
	if len(e.PickedWith) > 0 {
		s, err := marshalStrings(e.PickedWith)
		if err != nil {
			return fmt.Errorf("묶음 구성원 직렬화 실패(project=%q): %w", clip(e.Project, 64), err)
		}
		with = s
	}
	if e.At.IsZero() {
		e.At = nowStamp()
	}
	if _, err := t.tx.ExecContext(t.ctx,
		`INSERT INTO pick_eval(project, session_id, at, picked, picked_with, rejected)
		 VALUES (?, ?, ?, ?, ?, ?)`,
		e.Project, e.SessionID, fmtTime(e.At), nullStr(e.Picked), with, string(buf)); err != nil {
		return fmt.Errorf("추천 판정 기록 실패(project=%q session=%q): %w",
			clip(e.Project, 64), clip(e.SessionID, 64), err)
	}
	return nil
}

// RecordPickEval 은 단발 트랜잭션으로 감싼 것이다.
func (s *Store) RecordPickEval(ctx context.Context, e model.PickEval) error {
	return s.Tx(ctx, func(t *Tx) error { return t.RecordPickEval(e) })
}

// ListPickEvals 는 프로젝트의 큐 판정 기록을 **최신순**(id 내림차순)으로 limit 개까지 낸다. 소비자는 보드의 탈락 사유
// 분포(web.RejectionDistribution) 하나다. limit 이 음수면 전부다(withLimit).
//
// ★ 분포가 쓰는 칸(session_id · at · picked · rejected)만 읽는다. 묶음 구성원(picked_with)은 읽지 않으므로 PickedWith 는
// 늘 비어 나온다 - 「단독이었다」는 뜻이 아니다. 분포가 안 쓰는 칸이 깨졌다고 분포 전체가 오류가 되면 안 된다.
// ★ rejected 가 빈 문자열인 행은 판정 1회 · 탈락 0줄로 센다. RecordPickEval 은 늘 JSON 배열을 쓰지만 스키마는 빈 값을
// 막지 않고, 옮기기 전 보드 질의도 그 행을 세고 사유만 비웠다. 빈 값은 「읽을 사유가 없다」는 사실 그대로다.
// ★ 비어 있지 않은데 JSON 이 깨진 행은 오류다(옮기기 전 보드 질의와 같다). 그 행을 빼거나 0줄로 세면 분포가 조용히
// 짧아져 「탈락이 없었다」와 「우리가 못 읽었다」가 같은 화면이 된다. 보드는 이 오류를 분포 자리에 그대로 찍는다.
func (s *Store) ListPickEvals(ctx context.Context, project string, limit int) ([]model.PickEval, error) {
	q, args := withLimit(`
		SELECT session_id, at, picked, rejected
		FROM pick_eval WHERE project = ? ORDER BY id DESC`, []any{project}, limit)
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("큐 판정 기록 조회 실패(project=%q): %w", clip(project, 64), err)
	}
	defer rows.Close()

	var out []model.PickEval
	for rows.Next() {
		e := model.PickEval{Project: project}
		var at, rejected string
		var picked sql.NullString
		if err := rows.Scan(&e.SessionID, &at, &picked, &rejected); err != nil {
			return nil, fmt.Errorf("큐 판정 행 해석 실패(project=%q): %w", clip(project, 64), err)
		}
		e.Picked = str(picked)
		if e.At, err = parseTime(at); err != nil {
			return nil, err
		}
		if rejected != "" {
			if err := json.Unmarshal([]byte(rejected), &e.Rejected); err != nil {
				return nil, fmt.Errorf("탈락 사유 해석 실패(project=%q session=%q): %w",
					clip(project, 64), clip(e.SessionID, 64), err)
			}
		}
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("큐 판정 목록 순회 실패(project=%q): %w", clip(project, 64), err)
	}
	return out, nil
}

// ─────────────────────────────────────────────────────────────────────────────

func marshalStrings(v []string) (string, error) {
	if v == nil {
		v = []string{}
	}
	b, err := json.Marshal(v)
	return string(b), err
}

func nullTimePtr(t *time.Time) any {
	if t == nil {
		return nil
	}
	return fmtTime(*t)
}

// ─────────────────────────────────────────────────────────────────────────────
// 칸반 표지의 스냅숏 읽기
// ─────────────────────────────────────────────────────────────────────────────
//
// ★ 화면이 사람 동작(/act)에 돌려보내는 기대값(개정 번호 · 열 · 차례 세대)은 **한 시점의** 값이어야 한다. 축마다 따로 읽으면
// 그 사이 개정 · 꼬리표 · 고르기가 끼어 「본 적 없는 조합」을 기대값으로 보내게 되고, 서버는 그것을 지금 값과 맞대 통과시킬
// 수 있다. 그래서 둘 다 ReadTx 하나(REPEATABLE READ READ ONLY)로 읽는다. 쓰지 않는다.

// ItemSnapshot 은 항목 하나를 한 스냅숏에서 읽은 것이다.
type ItemSnapshot struct {
	Item      model.Item
	Revisions []model.ItemRevision
	Judgments []model.Judgment
	Rev       int64           // itemRev - Revisions 의 마지막 번호와 같은 술어
	Claimed   bool            // liveClaimed
	Claim     *model.Claim    // 살아 있는 선점 행(없으면 nil) - Claimed 와 같은 읽기다. 화면 폐기의 본 선점(세션 · 시각)이 이 스냅숏에서 온다
	Turn      model.HumanTurn // humanTurnOf - 사람 동작(HumanAct)이 잠금 아래에서 같은 함수로 다시 잰다
	Branch    BranchRead      // 갈래 판정 재료(정의 · 명부, 카드 없음) - 못 읽으면 Branch.Err 만 찬다(그 축만 실패)
	Family    FamilyRead      // 가족 칸(부모 요약 · 자식 셈 · 자식 목록) - 못 읽으면 Family.Err 만 찬다(그 축만 실패)
}

// ItemSnapshot 은 항목 · 개정 이력 · 걸린 판단 · 개정 번호 · 살아 있는 선점 · 사람 차례 세대 · 가족 · 갈래 재료를 한 읽기 트랜잭션에서 읽는다. 항목이 없으면
// NFItem 이다.
//
// ★ 가족 · 갈래는 보조 축이다: 각각 저장점(readAside)에 가둬 읽어, 한 축의 질의 실패가 다른 축과 앞 축을 버리지 않는다(그 축만 Err).
// scope 는 가족 좌표의 읽기 범위 판정이다(FamilyScope - 같은 스냅숏에서 잰다, nil 이면 전부 범위 안).
func (s *Store) ItemSnapshot(ctx context.Context, project, itemID string, scope FamilyScope) (ItemSnapshot, error) {
	var out ItemSnapshot
	err := s.readTx(ctx, func(q *txConn) error {
		var err error
		if out.Item, err = getItem(ctx, q, project, itemID); err != nil {
			return err
		}
		if s.snapshotGap != nil { // 시험의 끼움 자리(Store.snapshotGap) - 운영은 nil 이다
			s.snapshotGap()
		}
		if out.Revisions, err = itemRevisions(ctx, q, project, itemID); err != nil {
			return err
		}
		if out.Judgments, err = judgmentsForItem(ctx, q, project, itemID); err != nil {
			return err
		}
		if out.Rev, err = itemRev(ctx, q, project, itemID); err != nil {
			return err
		}
		switch c, cerr := liveClaim(ctx, q, project, itemID); {
		case cerr == nil:
			out.Claim, out.Claimed = &c, true
		case !errors.Is(cerr, ErrNotFound):
			return cerr
		}
		if out.Turn, err = humanTurnOf(ctx, q, project, itemID); err != nil {
			return err
		}
		aside := &Tx{tx: q, ctx: ctx, s: s} // 보조 축의 저장점(Tx.Savepoint)을 이 읽기 트랜잭션에 건다
		if out.Family.Err, err = s.readAside(aside, AxisFamily, func() (ferr error) {
			out.Family.Family, ferr = readFamily(ctx, q, out.Item, scope)
			return ferr
		}); err != nil {
			return err
		}
		if out.Family.Err != nil {
			out.Family = FamilyRead{Err: fmt.Errorf("가족(부모 · 자식) 읽기 실패: %w", out.Family.Err)}
		}
		berr, err := s.readAside(aside, AxisSubproject, func() (ferr error) {
			out.Branch, ferr = branchRead(ctx, q, project, false)
			return ferr
		})
		if err != nil {
			return err
		}
		out.Branch = branchAxis(out.Branch, berr)
		return nil
	})
	if err != nil {
		return ItemSnapshot{}, err
	}
	return out, nil
}

// OpenSnapshot 은 열린 항목 목록과 그 표지 재료를 한 스냅숏에서 읽은 것이다.
type OpenSnapshot struct {
	Items   []model.Item     // listOpen 과 같은 술어 · 정렬
	Revs    map[string]int64 // 항목 id -> itemRev(한 번도 안 고친 항목은 없다 = 0)
	Claimed map[string]bool  // 항목 id -> 살아 있는 선점이 있다(없으면 없다 = 거짓)
	// Families 는 Items 중 자식이 있는 카드의 자식 셈이다(항목 id -> 셈, 자식 없는 카드는 없다). 보드의 「닫을 차례」 칩 재료다.
	// FamiliesErr 는 그 셈을 못 읽은 것이다(Families 는 nil - 「자식 없음」이 아니라 「모른다」). 칩은 부가 표시라 셈 실패가 목록 · 표지 ·
	// 갈래 · 건강 축을 죽이지 않는다(보조 축 저장점 - readAside).
	Families    map[string]model.ChildCount
	FamiliesErr error
	// Branch 는 갈래 판정 재료와 갈래 집계 카드(열린 · 진행 중 - Items 와 술어가 다르다)다. 못 읽으면 Branch.Err 만 찬다.
	Branch BranchRead
	// Health 는 서브 프로젝트 낡음의 원장 재료다(정의가 있을 때만 - 스냅숏의 마지막 질의들, 못 읽으면 Health.Stage · Err 만).
	Health *HealthRead
}

// OpenSnapshot 은 열린 항목 · 개정 번호 · 살아 있는 선점 · 갈래 축을 한 읽기 트랜잭션에서 읽는다(칸반 목록의 끌어 옮기기 표지).
// 개정 번호와 선점은 itemRev · liveClaimed 와 같은 술어를 프로젝트 전체로 묶어 읽는다.
// healthBy 는 건강 질의의 기한이다(readHealth - 0 이면 안 묶는다).
func (s *Store) OpenSnapshot(ctx context.Context, project string, healthBy time.Time) (OpenSnapshot, error) {
	out := OpenSnapshot{Revs: map[string]int64{}, Claimed: map[string]bool{}}
	err := s.readTx(ctx, func(q *txConn) error {
		var err error
		if out.Items, err = listOpen(ctx, q, project); err != nil {
			return err
		}
		args := []any{project}
		if out.Revs, err = readItemRevs(ctx, q, project); err != nil {
			return err
		}
		if err := eachRow(ctx, q, `SELECT item_id FROM claim WHERE project = ? AND released_at IS NULL`, args,
			"살아 있는 선점 묶음", func(r *rowSet) error {
				var id string
				if err := r.Scan(&id); err != nil {
					return err
				}
				out.Claimed[id] = true
				return nil
			}); err != nil {
			return err
		}
		var counts map[string]model.ChildCount
		ids := make([]string, 0, len(out.Items)) // 실을 열린 항목만 센다(닫힌 과거 부모의 자식까지 훑지 않는다)
		for _, it := range out.Items {
			ids = append(ids, it.ID)
		}
		aside := &Tx{tx: q, ctx: ctx, s: s} // 보조 축의 저장점(Tx.Savepoint)을 이 읽기 트랜잭션에 건다 - 실패해도 뒤 축이 이어 읽는다
		if out.FamiliesErr, err = s.readAside(aside, AxisFamily, func() (ferr error) {
			counts, ferr = readChildCountsOf(ctx, q, project, ids)
			return ferr
		}); err != nil {
			return err
		}
		if out.FamiliesErr != nil {
			out.FamiliesErr = fmt.Errorf("자식 셈 읽기 실패: %w", out.FamiliesErr)
		} else {
			out.Families = counts
		}
		if out.Branch, err = readBranch(ctx, q, project, true); err != nil || out.Branch.Err != nil || len(out.Branch.Source.Defs) == 0 {
			return err // 갈래 축 다음이 건강 축이다 - 정의가 없거나 갈래 재료를 못 읽었으면 더 묻지 않는다
		}
		h, err := s.readHealth(ctx, q, project, nil, false, healthBy) // 마지막 질의들이다(HealthRead)
		out.Health = &h
		return err
	})
	if err != nil {
		return OpenSnapshot{}, err
	}
	return out, nil
}
