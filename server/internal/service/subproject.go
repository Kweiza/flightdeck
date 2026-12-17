package service

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/store"
)

// 서브 프로젝트 정의(증분 024) - 프로젝트 하나 안의 이름 붙은 경로 범위와 그 추가 전용 개정 이력. 쓰는 길은 ReviseSubprojects
// 하나이고, 읽는 길은 Subprojects 하나다.
//
// ★ 이벤트 행을 쓰지 않는다. 개정 행이 곧 누가 · 언제 · 무엇을의 기록이다. 이 길이 보장하는 것은 다음 GET 이 새 정의를 본다는
// 것까지다 - 열린 보드에 갱신 신호를 보내는 것은 화면 쪽 몫이다.

// SubprojectReasonMax 는 개정 사유의 글자 수 상한이다(낡음의 구체 명령도 이 안에서 사유를 짓는다 - 한 값이다).
const SubprojectReasonMax = judge.SubprojectReasonMax

// 서브 프로젝트 쓰기의 꼴 거절 코드(400)다. 같은 본문이면 늘 같은 답이다.
const (
	CodeSubprojectOp      = "subproject_op"      // op 가 set · rm · ack 가 아니다
	CodeSubprojectName    = "subproject_name"    // 이름 꼴이 아니다(또는 ack 에 이름이 왔다)
	CodeSubprojectPaths   = "subproject_paths"   // 범위를 못 받는다(judge.CanonicalScope, 또는 rm · ack 에 경로가 왔다)
	CodeEmptyReason       = "empty_reason"       // 사유가 비었다
	CodeSubprojectReason  = "subproject_reason"  // 사유가 상한보다 길거나 칠 명령 틀의 자리표시(`<…>`)다
	CodeSubprojectSession = "subproject_session" // 화면 주체가 세션을 댔다(화면에는 세션이 없다)
	CodeSubprojectRevert  = "subproject_revert"  // revert 인데 개정 번호가 없거나 이름 · 경로가 왔다(또는 revert 밖 op 에 개정 번호가 왔다)
)

// SubprojectRevert 는 되돌리기 op 다(쓰기 입력에만 있다 - 개정 행에는 그 개정 앞 값으로 지은 set · rm 이 남는다, 스펙 4.12.3 「되돌리기」).
const SubprojectRevert = "revert"

// 서브 프로젝트 쓰기의 상태 거절 코드(409) 가운데 judge 밖의 것이다. 판정 코드는 judge.Subproject* 다.
const (
	CodeSubprojectRevMismatch  = "subproject_rev_mismatch"   // expected_rev 가 지금 머리와 다르다(current 를 싣는다)
	CodeSubprojectBaseMoved    = "subproject_base_moved"     // 기준을 읽은 뒤 프로젝트 경로 · 기본 브랜치가 바뀌었다
	CodeSubprojectBaseUnknown  = "subproject_base_unknown"   // ack 인데 기본 브랜치 머리 · 최상위 이름을 못 읽었다
	CodeSubprojectBaseTooLarge = "subproject_base_too_large" // ack 의 최상위 이름이 JSON 으로 SubprojectBaseTopMaxBytes 를 넘는다
	CodeIdempotencyConflict    = "idempotency_conflict"      // 같은 멱등 키가 다른 요청의 개정에 쓰였다
	CodeSubprojectRevertAck    = "subproject_revert_ack"     // 되돌릴 개정이 ack 다(범위를 안 바꿨다 - 되돌릴 앞 값이 없다)
	// CodeSubprojectRevertUnreadable 은 되돌릴 개정의 앞 값이 지금 범위 규칙(judge.CanonicalScope)을 못 지난다는 409 다 - 그 뒤 규칙이
	// 좁아졌다(경로 수 상한 · 경로 글 규칙). 되돌리지 않고, 지금 규칙의 범위로 새로 정하게 한다.
	CodeSubprojectRevertUnreadable = "subproject_revert_unreadable"
	// CodeSubprojectRevisionNotFound 는 되돌릴 개정이 그 프로젝트에 없다는 404 다.
	CodeSubprojectRevisionNotFound = "subproject_revision_not_found"
)

// SubprojectBaseTopMaxBytes 는 ack 기준 최상위 이름(base_top)의 JSON 바이트 상한이다. 넘으면 쓰기 0 으로 거절한다
// (CodeSubprojectBaseTooLarge). 그래서 개정 행 하나가 이력의 바이트 상한(SubprojectHistoryMaxBytes)을 혼자 넘지 못한다 - 상한은
// 첫 줄을 늘 싣기 때문이다. 이름 수 상한(gitreader 의 4096 개)만으로는 이름 길이 · JSON 이스케이프가 묶이지 않는다.
const SubprojectBaseTopMaxBytes = 1 << 20

// SubprojectBadRequestError 는 꼴 거절(400)이다. 아무것도 쓰기 전이다.
type SubprojectBadRequestError struct{ Code, Reason, Guidance string }

func (e *SubprojectBadRequestError) Error() string { return "서브 프로젝트 거절: " + e.Reason }

// SubprojectConflictError 는 지금 원장 · 저장소 상태 때문에 쓰기가 설 수 없다는 거절이다. 아무것도 쓰기 전이다. NotFound 면 404
// (rm 할 · 고정할 이름이 지금 없다), 아니면 409 다. Current 는 기대값이 어긋났을 때의 지금 값이다(인가를 지난 뒤에만 싣는다):
// expected_rev 면 *SubprojectCurrent(지금 정의), expected_pin 이면 *SubprojectPinCurrent(지금 고정). 없으면 nil 이다 - 형 있는 nil
// 포인터를 담지 않는다(응답에 "current": null 이 나간다).
type SubprojectConflictError struct {
	Code, Reason, Guidance string
	NotFound               bool
	Current                any
}

func (e *SubprojectConflictError) Error() string { return "서브 프로젝트 거절: " + e.Reason }

// SubprojectView 는 정의 한 줄의 응답 꼴이다.
type SubprojectView struct {
	Name      string    `json:"name"`
	Paths     []string  `json:"paths"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// SubprojectViews 는 정의를 응답 꼴로 옮긴다. 비어도 빈 배열이다(null 이 아니다).
func SubprojectViews(defs []model.Subproject) []SubprojectView {
	out := make([]SubprojectView, 0, len(defs))
	for _, d := range defs {
		out = append(out, SubprojectView{Name: d.Name, Paths: d.Paths, CreatedAt: d.CreatedAt, UpdatedAt: d.UpdatedAt})
	}
	return out
}

// SubprojectCurrent 는 expected_rev 거절(409)이 싣는 지금 표지다 - 화면 · CLI 가 그것으로 다시 그린 뒤 다시 묻는다.
type SubprojectCurrent struct {
	Rev         int64            `json:"rev"`
	Subprojects []SubprojectView `json:"subprojects"`
}

// SubprojectInput 은 서브 프로젝트 쓰기 한 건이다. 주체(작성자 · 기기 · via)는 인자가 아니라 ctx 에서 읽는다.
type SubprojectInput struct {
	Project     string
	Op          string // model.SubprojectSet · Rm · Ack
	Name        string
	Paths       []string
	Reason      string
	ExpectedRev *int64 // 있을 때만 지금 머리와 맞댄다
	SessionID   string // 세션 몫이면 그 세션(그 기기의 세션이어야 한다)
	// Revert 는 op revert 의 되돌릴 개정 번호다. 쓰기 트랜잭션 안에서 그 개정 행의 앞 값을 읽어 set(앞 값) · rm(없던 이름)으로 바꾼다.
	Revert int64
	// IdemKey · IdemFP 는 이 요청의 멱등 키(주체 범위 키의 sha256 hex)와 요청 지문이다(api 가 짓는다). 개정과 같은 트랜잭션에 남아,
	// 같은 키의 재시도가 그 개정을 찾아 같은 결과를 낸다. 서버 안 호출이면 빈 글이다.
	IdemKey, IdemFP string
}

// SubprojectChange 는 이름 하나가 어떻게 바뀌었나다. Before · After 가 null 이면 그 이름이 없었다 · 없어졌다.
type SubprojectChange struct {
	Name   string   `json:"name"`
	Before []string `json:"before"`
	After  []string `json:"after"`
}

// SubprojectBase 는 개정의 기준이다: 쓸 때의 기본 브랜치 머리(못 읽었으면 빈 글)와 ack 가 읽은 최상위 이름(그 밖은 null).
type SubprojectBase struct {
	SHA string   `json:"sha"`
	Top []string `json:"top"`
}

// SubprojectResult 는 쓰기 한 건의 결과이자 POST 응답의 꼴이다(api 가 내고 fd 가 같은 정의로 읽는다). Via · SessionID 는 서버가
// 주체 · 세션에서 정한 값이다.
//
// ★ 모든 칸이 그 요청의 개정 행과 「그 개정 직후 값」에서만 온다(subprojectResult) - 같은 키의 재시도(재생)가 처음 성공 응답과
// 바이트까지 같다. 지금 정의 · 머리는 싣지 않는다: 재생 때 그것을 섞으면 「같은 결과」가 아니고, 그것은 GET 의 몫이다.
type SubprojectResult struct {
	Project   string            `json:"project"`
	Op        string            `json:"op"`
	Unchanged bool              `json:"unchanged"` // set 인데 범위가 같았다(개정은 그래도 하나 남는다)
	Rev       int64             `json:"rev"`       // 이 요청의 개정
	Change    *SubprojectChange `json:"change"`    // ack 면 null
	Base      SubprojectBase    `json:"base"`
	Via       string            `json:"via"`
	SessionID string            `json:"session_id,omitempty"`
	// Pinned 는 rm 일 때만 싣는 「지운 이름에 고정돼 있던 카드 수」다(지우기 직전, 같은 트랜잭션 - 개정 행에 남아 재생도 같은 값이다).
	// 고정은 지우지 않는다 - 그 카드들은 이제 자동으로 읽히고 show 가 「고정한 서브 프로젝트가 정의에 없다」를 낸다.
	Pinned *SubprojectPinnedView `json:"pinned,omitempty"`
	// Replayed 는 같은 키의 재시도를 처음 개정으로 접었는가다. 본문에는 안 싣는다(본문이 처음과 같아야 한다) - api 가
	// Idempotency-Replayed 헤더로 낸다.
	Replayed bool `json:"-"`
}

// ReviseSubprojects 는 서브 프로젝트 정의를 고친다(set · rm · ack · revert). 개정 하나를 남긴다 - set 인데 범위가 같아도 남긴다(그 사유 ·
// 기준이 기록이다). revert 는 새 쓰기 길이 아니다: 트랜잭션 안에서 되돌릴 개정의 앞 값을 원장 행으로 읽어 set(앞 값) · rm(없던 이름)으로
// 바꾼 뒤 같은 판정 · 같은 쓰기를 지난다(subprojectRevertTarget) - 덮어쓰기 · 지우기 없이 새 개정 하나다(스펙 4.12.3).
//
// 잠금 밖(쓰기 0): 꼴(400) → 인가(403, git 을 읽기 전에 계정 없는 주체를 거른다) → 세션이 그 기기의 것인가(actOnSession) → 프로젝트
// (404) → 기준(기본 브랜치 머리, ack 면 최상위 이름 - git 읽기는 전역 잠금 밖이다).
// 쓰기 트랜잭션 안(전역 잠금): 주체(401 - 다시 읽은 주체로 인가를 다시 잰다, 403) → 프로젝트(404) → 세션이 아직 있고(404) 그 세션의 명부로 대상 자격이 서는가 → 같은 멱등
// 키의 개정이면 재생 → revert 면 그 개정의 앞 값(404 · 409) → 기준이 아직 맞는가(409) → 명부 · 정의 · 머리를 다시 읽어 expected_rev(409) · 충돌(409 · 404) → 쓰기.
//
// ★ 판정은 모두 트랜잭션 안에서 다시 읽은 값으로 한다. 잠금 밖 값으로 판정하면 그 사이 남의 커밋(명부 교체 · 세션 지우기 · 다른
// 정의)이 판정과 쓰기 사이에 낀다. 잠금 밖에서 쓰는 것은 꼴과 git 기준뿐이고, 기준은 프로젝트 경로 · 기본 브랜치가 같을 때만 쓴다.
// ★ 멱등은 개정 행이 정본이다(SubprojectInput.IdemKey). 미들웨어의 멱등 기록은 커밋 뒤에 따로 써서 그 사이 재기동이 끼면 기록이
// 없는데, 같은 키의 재시도가 개정을 하나 더 만들면 추가 전용 원장에서 못 지운다. 재생도 이 함수를 처음부터 지나므로 지금 인가 ·
// 세션 관문을 다시 잰다.
func (s *Service) ReviseSubprojects(ctx context.Context, in SubprojectInput) (SubprojectResult, error) {
	scope, err := shapeSubprojectInput(&in)
	if err != nil {
		return SubprojectResult{}, err
	}
	p, err := s.subprojectWriteGate(ctx, in.SessionID, "subproject")
	if err != nil {
		return SubprojectResult{}, err
	}
	proj, err := s.st.GetProject(ctx, in.Project)
	if err != nil {
		return SubprojectResult{}, err
	}
	baseSHA, baseTop := s.subprojectBase(ctx, proj, in.Op)

	var res SubprojectResult
	err = s.st.Tx(ctx, func(t *store.Tx) error {
		at := s.now()
		p, err := s.subprojectActor(t, p)
		if err != nil {
			return err
		}
		cur, err := t.GetProject(in.Project)
		if err != nil {
			return err
		}
		if err := subprojectSessionGate(t, in.SessionID, in.Project); err != nil {
			return err
		}
		if done, err := s.replaySubprojectRevision(t, in, &res); done || err != nil {
			return err
		}
		op, name, scope := in.Op, in.Name, scope // 되돌리기는 여기서 set · rm 이 된다(트랜잭션을 다시 돌아도 in 은 그대로다)
		if op == SubprojectRevert {
			if op, name, scope, err = subprojectRevertTarget(t, in.Project, in.Revert); err != nil {
				return err
			}
		}
		if cur.Path != proj.Path || cur.DefaultBranch != proj.DefaultBranch {
			return &SubprojectConflictError{Code: CodeSubprojectBaseMoved,
				Reason:   "기준을 읽은 뒤 프로젝트의 경로나 기본 브랜치가 바뀌었다 - 그 기준을 이 개정에 쓰지 않는다",
				Guidance: "같은 명령을 다시 불러라(새 키로)."}
		}
		if op == model.SubprojectAck && (baseSHA == "" || baseTop == nil) {
			return &SubprojectConflictError{Code: CodeSubprojectBaseUnknown,
				Reason:   fmt.Sprintf("프로젝트 %s 의 기본 브랜치(%s) 머리나 최상위 이름을 못 읽었다 - ack 는 기준이 있어야 남긴다", clip(cur.ID, 64), clip(cur.DefaultBranch, 64)),
				Guidance: "서버가 그 저장소를 읽는지 `fd doctor` 로 보고 다시 불러라."}
		}
		if err := subprojectBaseTopSize(op, baseTop); err != nil {
			return err
		}
		root, members, err := t.WorkspaceRoster(in.Project)
		if err != nil {
			return err
		}
		defs, err := t.Subprojects(in.Project)
		if err != nil {
			return err
		}
		head, err := t.SubprojectHead(in.Project)
		if err != nil {
			return err
		}
		if in.ExpectedRev != nil && *in.ExpectedRev != head {
			return &SubprojectConflictError{Code: CodeSubprojectRevMismatch,
				Reason:   fmt.Sprintf("기대한 개정은 %d 인데 지금은 %d 다 - 그 사이 다른 쓰기가 있었다", *in.ExpectedRev, head),
				Guidance: "current 의 정의를 보고 다시 정해 --rev 를 지금 개정으로 불러라.",
				Current:  &SubprojectCurrent{Rev: head, Subprojects: SubprojectViews(defs)}}
		}
		if r := judge.CheckSubprojectWrite(op, name, scope, in.Project, judge.RosterOf(root, members), defs); r != nil {
			return &SubprojectConflictError{Code: r.Code, Reason: r.Reason, NotFound: r.Code == judge.SubprojectNotFound,
				Guidance: "`fd project sub ls` 로 지금 정의를 보고 다시 정해라."}
		}
		before, after, unchanged := judge.SubprojectDelta(defs, op, name, scope)
		via := store.WriteVia(p, in.SessionID)
		rev := model.SubprojectRevision{
			Rev: head + 1, At: at, Op: op, Name: name, Before: before, Reason: in.Reason,
			Author: p.AccountID, SessionID: in.SessionID, Via: via, BaseSHA: baseSHA, BaseTop: baseTop,
			IdemKey: in.IdemKey, IdemFP: in.IdemFP,
		}
		if via != "web" {
			rev.Machine = p.MachineID
		}
		// rm 은 지우는 정의가 지금 명부 아래 살아 있을 때만 고정을 센다 - 가려진 정의의 고정은 이미 자동으로 읽혀 이 rm 이 푸는 것이
		// 없다(같은 트랜잭션의 정의 · 명부로 짓는 판정 색인 - 읽기의 갈래와 같은 술어다).
		_, live := branchScope(in.Project, store.BranchSource{Defs: defs, Root: root, Members: members}).PinTarget(name)
		wrote, err := t.ReviseSubproject(in.Project, rev, after, live)
		if err != nil {
			return err
		}
		res = subprojectResult(in.Project, wrote, after, unchanged)
		return nil
	})
	if err != nil {
		return SubprojectResult{}, err
	}
	return res, nil
}

// subprojectActor 는 쓰기 트랜잭션 안에서 주체를 다시 읽고(사라졌으면 401) 그 주체로 인가를 다시 잰다(403) - 잠금 밖 주체로 판정하면
// 그 사이의 철회 · 끄기를 못 본다.
func (s *Service) subprojectActor(t *store.Tx, p auth.Principal) (auth.Principal, error) {
	p, err := t.RequireActor(store.Actor{Principal: p}, s.now())
	if err != nil {
		return p, err
	}
	if v := CanReviseSubprojects(p); !v.OK {
		return p, &SubprojectForbiddenError{Reason: v.Reason}
	}
	return p, nil
}

// subprojectBaseTopSize 는 ack 의 기준 최상위 이름이 저장 꼴(JSON 배열)로 SubprojectBaseTopMaxBytes 안인가다(넘으면 409). 순수
// 함수다. set · rm 은 base_top 을 안 남겨 늘 통과다.
func subprojectBaseTopSize(op string, top []string) error {
	if op != model.SubprojectAck {
		return nil
	}
	b, err := json.Marshal(top)
	if err != nil {
		return fmt.Errorf("ack 기준 최상위 이름 직렬화 실패: %w", err)
	}
	if len(b) <= SubprojectBaseTopMaxBytes {
		return nil
	}
	return &SubprojectConflictError{Code: CodeSubprojectBaseTooLarge,
		Reason: fmt.Sprintf("기본 브랜치의 최상위 이름 %d 개가 JSON 으로 %d 바이트다 - ack 기준 상한 %d 바이트를 넘어 남기지 않는다",
			len(top), len(b), SubprojectBaseTopMaxBytes),
		Guidance: "저장소 최상위의 이름을 줄여(디렉토리로 묶어) 커밋한 뒤 다시 불러라."}
}

// subprojectSessionGate 는 세션 몫의 쓰기가 쓰기 트랜잭션 안에서도 서는가다: 세션이 아직 있고(지워졌으면 404 - FK 오류로 죽지
// 않는다), 대상 project 가 그 세션의 프로젝트 자신이거나 그 세션 쪽 명부의 구성원이다(workspaceTargetRefusal - 워크스페이스 쓰기
// 관문과 같은 판정). 명부는 이 트랜잭션에서 다시 읽는다 - 잠금 밖에서 읽은 명부는 그 사이의 교체를 못 본다. 세션이 없으면 nil 이다.
func subprojectSessionGate(t *store.Tx, sessionID, project string) error {
	if sessionID == "" {
		return nil
	}
	sess, err := t.GetSession(sessionID)
	if err != nil {
		return err
	}
	root, members, err := t.WorkspaceRoster(sess.Project)
	if err != nil {
		return err
	}
	return workspaceTargetRefusal(sess.Project, project, judge.RosterOf(root, members))
}

// replaySubprojectRevision 은 같은 멱등 키로 남은 개정이 있으면 그 결과를 res 에 채우고 참이다. 키는 같은데 요청(지문 · 프로젝트)이
// 다르면 409 다 - 키는 요청 하나에 하나다. 쓰기 트랜잭션 안에서 인가 · 세션 관문을 지난 뒤에만 부른다.
func (s *Service) replaySubprojectRevision(t *store.Tx, in SubprojectInput, res *SubprojectResult) (bool, error) {
	project, rev, found, err := t.SubprojectRevisionByIdem(in.IdemKey)
	if err != nil || !found {
		return false, err
	}
	if rev.IdemFP != in.IdemFP || project != in.Project {
		return true, &SubprojectConflictError{Code: CodeIdempotencyConflict,
			Reason:   fmt.Sprintf("이 멱등 키는 다른 요청(개정 %d)에 이미 쓰였다", rev.Rev),
			Guidance: "키는 요청 1건에 하나다 - 새 키로 불러라."}
	}
	// 그 개정 직후 값은 사슬로 복원한다(SubprojectAfter): 그 뒤 같은 이름을 고친 첫 개정의 앞 값, 없으면 지금 정의. 개정은 추가
	// 전용이고 앞 값은 쓸 때의 정의라, 이것이 처음 응답의 after 와 같다.
	var after []string
	if rev.Op != model.SubprojectAck {
		if after, err = t.SubprojectAfter(project, rev.Rev, rev.Name); err != nil {
			return true, err
		}
	}
	*res = subprojectResult(project, rev, after, judge.SubprojectUnchanged(rev.Op, rev.Before, after))
	res.Replayed = true
	return true, nil
}

// subprojectResult 는 개정 rev 와 그 직후 값 after 로 결과를 짓는다. 처음 응답과 재생이 이 하나를 지나고, 둘 다 개정 행에 남은
// 값만 쓴다 - 그래서 재생이 처음 응답과 같다.
func subprojectResult(project string, rev model.SubprojectRevision, after []string, unchanged bool) SubprojectResult {
	res := SubprojectResult{
		Project: project, Op: rev.Op, Unchanged: unchanged, Rev: rev.Rev,
		Base: SubprojectBase{SHA: rev.BaseSHA, Top: rev.BaseTop}, Via: rev.Via, SessionID: rev.SessionID,
	}
	if rev.Op != model.SubprojectAck {
		res.Change = &SubprojectChange{Name: rev.Name, Before: rev.Before, After: after}
	}
	if rev.Pinned != nil {
		res.Pinned = &SubprojectPinnedView{Open: rev.Pinned.Open, Closed: rev.Pinned.Closed}
	}
	return res
}

// SubprojectPinnedView 는 이름 하나에 고정된 카드 수의 응답 꼴이다(열림 = open · claimed, 닫힘 = done · dropped).
type SubprojectPinnedView struct {
	Open   int64 `json:"open"`
	Closed int64 `json:"closed"`
}

// subprojectBase 는 쓰기의 기준이다: 프로젝트 기본 브랜치(refs/heads/<기본 브랜치>, defaultTip)의 머리, ack 면 그 커밋의 최상위 이름
// (TreeFacts 의 TopNames - gitlink 를 포함한 이름 전부, git 의 나무 순서, 빈 나무면 빈 목록). 낡음 판정과 같은 열거 하나로 읽는다. 못
// 읽으면 빈 값이다(「모름」이지 오류가 아니다 - set · rm 은 기준 없이도 남고, ack 는 트랜잭션 안에서 409 로 거절한다). 전역 잠금 밖에서
// 부른다.
//
// ★ ack 의 기준은 완전한 불변 답(TreeFacts.Immutable - 마운트 리더 · 안 잘림)만이다. 관측 리더의 답 · 잘린 목록을 기준으로 남기면 잘린
// 뒤 이름이 다음 읽기에서 모두 「새 최상위」가 된다 - 그런 답이면 최상위를 모름(nil)으로 내어 409 subproject_base_unknown 이다.
func (s *Service) subprojectBase(ctx context.Context, proj model.Project, op string) (string, []string) {
	if proj.DefaultBranch == "" {
		return "", nil
	}
	g := s.projectGit(ctx, proj, readNow)
	if g == nil {
		return "", nil
	}
	sha, err := defaultTip(ctx, g, proj)
	if err != nil {
		s.log.WarnContext(ctx, "서브 프로젝트 기준(기본 브랜치 머리)을 못 읽었다", "project", clip(proj.ID, 64),
			"code", model.TreeErrCode(err), "error", err.Error())
		return "", nil
	}
	if op != model.SubprojectAck {
		return sha, nil
	}
	f, err := s.treeFacts(ctx, g, readNow, proj.Path, sha, nil)
	if err != nil {
		s.log.WarnContext(ctx, "서브 프로젝트 기준(최상위 이름)을 못 읽었다", "project", clip(proj.ID, 64),
			"code", model.TreeErrCode(err), "error", err.Error())
		return sha, nil
	}
	if !f.Immutable() {
		s.log.WarnContext(ctx, "서브 프로젝트 기준(최상위 이름)이 완전한 불변 답이 아니다 - ack 기준으로 안 쓴다", "project", clip(proj.ID, 64),
			"source", f.Source, "top_truncated", f.TopTruncated)
		return sha, nil
	}
	return sha, f.TopNames()
}

// shapeSubprojectInput 은 꼴을 잰다(400): op, 이름, 범위(set 만 - judge.CanonicalScope), 사유. 사유와 프로젝트는 앞뒤 공백을 걷어
// in 에 되쓴다. set 의 정리된 범위를 낸다. 지금 상태를 안 보는 판정이라 같은 본문이면 늘 같은 답이다.
func shapeSubprojectInput(in *SubprojectInput) ([]string, error) {
	in.Project, in.Reason = strings.TrimSpace(in.Project), strings.TrimSpace(in.Reason)
	bad := func(code, reason, guidance string) error {
		return &SubprojectBadRequestError{Code: code, Reason: reason, Guidance: guidance}
	}
	if in.Project == "" {
		return nil, &RefusedError{What: "subproject", Reason: "프로젝트가 비었다", Guidance: "경로의 프로젝트 id 를 채워라."}
	}
	if in.Revert != 0 && in.Op != SubprojectRevert {
		return nil, bad(CodeSubprojectRevert, "개정 번호(revert)는 op revert 에만 싣는다", "op 를 revert 로 하거나 revert 를 빼라.")
	}
	var scope []string
	switch in.Op {
	case model.SubprojectSet, model.SubprojectRm:
		if !judge.ValidSubprojectName(in.Name) {
			return nil, bad(CodeSubprojectName, fmt.Sprintf("이름 %q 는 서브 프로젝트 이름 꼴이 아니다", clip(in.Name, 64)),
				"소문자 · 숫자로 시작하고 소문자 · 숫자 · `-` 로 40자까지다.")
		}
		if in.Op == model.SubprojectRm {
			if len(in.Paths) > 0 {
				return nil, bad(CodeSubprojectPaths, "rm 에는 경로를 싣지 않는다", "fd project sub rm <이름> --reason <사유>")
			}
			break
		}
		for _, p := range in.Paths {
			if judge.DriftHole(p) {
				return nil, bad(CodeSubprojectPaths, fmt.Sprintf("경로 %q 는 칠 명령 틀의 자리표시다 - 채우지 않았다", clip(p, 64)),
					"자리표시를 실제 경로로 바꿔라(예: web/board).")
			}
		}
		var err error
		if scope, err = judge.CanonicalScope(in.Paths); err != nil {
			return nil, bad(CodeSubprojectPaths, err.Error(), "저장소 루트 상대의 디렉토리 · 파일 경로를 적어라(예: web/board).")
		}
	case model.SubprojectAck:
		if in.Name != "" || len(in.Paths) > 0 {
			return nil, bad(CodeSubprojectName, "ack 에는 이름 · 경로를 싣지 않는다", "fd project sub ack --reason <사유>")
		}
	case SubprojectRevert:
		if in.Revert <= 0 {
			return nil, bad(CodeSubprojectRevert, "되돌릴 개정 번호가 없다", "revert 에 이력의 개정 번호(양의 정수)를 실어라.")
		}
		if in.Name != "" || len(in.Paths) > 0 {
			return nil, bad(CodeSubprojectRevert, "revert 에는 이름 · 경로를 싣지 않는다 - 그 개정의 앞 값은 서버가 원장에서 읽는다",
				"개정 번호와 사유만 실어라.")
		}
	default:
		return nil, bad(CodeSubprojectOp, fmt.Sprintf("모르는 op %q 다", clip(in.Op, 16)), "op 는 set · rm · ack · revert 가운데 하나다.")
	}
	switch {
	case in.Reason == "":
		return nil, bad(CodeEmptyReason, "사유가 비었다 - 개정은 왜 바꿨는지와 함께 남는다", "--reason <사유> 를 실어라.")
	case judge.DriftHole(in.Reason):
		return nil, bad(CodeSubprojectReason, "사유가 칠 명령 틀의 자리표시다 - 채우지 않았다", "자리표시를 왜 고치나로 바꿔라.")
	}
	if in.Op == SubprojectRevert {
		in.Reason = SubprojectRevertReason(in.Revert, in.Reason) // 상한은 붙인 글로 잰다 - 개정 행에 남는 것이 이 글이다
	}
	if n := utf8.RuneCountInString(in.Reason); n > SubprojectReasonMax {
		return nil, bad(CodeSubprojectReason, fmt.Sprintf("사유가 %d 자다 - %d 자까지다", n, SubprojectReasonMax),
			"사유는 줄이고 자세한 것은 note 로 남겨라.")
	}
	return scope, nil
}

// SubprojectRevertReason 은 되돌리기 개정에 남는 사유다: 어느 개정을 되돌렸는지를 머리에 붙인다(개정 행의 op 는 set · rm 이라, 되돌리기였다는
// 기록은 이 머리가 진다). 순수 함수다.
func SubprojectRevertReason(rev int64, reason string) string {
	return fmt.Sprintf("개정 %d 되돌리기: %s", rev, reason)
}

// subprojectRevertTarget 은 되돌릴 개정 rev 를 쓰기 트랜잭션 안에서 원장 행으로 읽어, 그 앞 값으로 지을 쓰기(op · 이름 · 범위)를 낸다: 앞
// 값이 없던 이름이면 rm, 있으면 그 범위로 set. 없는 개정은 404, ack 개정은 409 다(범위를 안 바꿨다 - 되돌릴 앞 값이 없다). 앞 값이 지금
// 범위 규칙을 못 지나면(그 뒤 규칙이 좁아졌다) 409 subproject_revert_unreadable 다 - 원장이 깨진 것이 아니라 확정 거절이라, 500(화면의
// 결과 모름)으로 붙들지 않는다.
func subprojectRevertTarget(t *store.Tx, project string, rev int64) (op, name string, scope []string, err error) {
	r, found, err := t.SubprojectRevision(project, rev)
	switch {
	case err != nil:
		return "", "", nil, err
	case !found:
		return "", "", nil, &SubprojectConflictError{Code: CodeSubprojectRevisionNotFound, NotFound: true,
			Reason:   fmt.Sprintf("프로젝트 %s 에 개정 %d 가 없다", clip(project, 64), rev),
			Guidance: "이력을 다시 읽고 되돌릴 개정을 골라라."}
	case r.Op == model.SubprojectAck:
		return "", "", nil, &SubprojectConflictError{Code: CodeSubprojectRevertAck,
			Reason:   fmt.Sprintf("개정 %d 는 ack 다 - 범위를 바꾸지 않아 되돌릴 앞 값이 없다", rev),
			Guidance: "기준을 바꾸려면 지금 모양으로 다시 확인(ack)해라."}
	case r.Before == nil:
		return model.SubprojectRm, r.Name, nil, nil
	}
	scope, err = judge.CanonicalScope(r.Before)
	if err != nil {
		return "", "", nil, &SubprojectConflictError{Code: CodeSubprojectRevertUnreadable,
			Reason:   fmt.Sprintf("개정 %d 앞의 %s 범위가 지금 범위 규칙을 못 지난다: %s", rev, clip(r.Name, 64), clip(err.Error(), 200)),
			Guidance: "되돌리지 않았다 - 지금 규칙에 맞는 범위로 새로 정해라."}
	}
	return model.SubprojectSet, r.Name, scope, nil
}

// SubprojectsPage 는 서브 프로젝트 한 장(GET 응답의 꼴)이다. api 가 내고 fd 가 같은 정의로 읽는다. 한 읽기 스냅숏에서 지었다
// (store.SubprojectSnapshot) - 정의 · 머리 · 명부 · 이력이 서로 어긋나지 않는다.
type SubprojectsPage struct {
	Project     string             `json:"project"`
	Rev         int64              `json:"rev"` // 개정 머리(없으면 0). 쓰기의 expected_rev 로 그대로 싣는다
	Subprojects []SubprojectView   `json:"subprojects"`
	Root        string             `json:"root,omitempty"` // 이 프로젝트가 속한 워크스페이스의 루트(단일 저장소면 없다)
	Members     []SubprojectMember `json:"members"`        // 그 루트의 명부(단일 저장소면 빈 배열)
	// History 는 개정(요청했을 때만, rev 내림차순 최근 것부터)이다. HistoryMore 는 그보다 오래된 개정이 더 있다는 것이고(줄 수
	// 상한 · 바이트 상한 SubprojectHistoryMaxBytes 어느 쪽으로 잘렸든), HistoryOpen 은 사슬이 안 맞을 때의 사유다
	// (judge.SubprojectHistory - 맞으면 없다).
	History     []SubprojectHistoryRow `json:"history,omitempty"`
	HistoryMore bool                   `json:"history_more,omitempty"`
	HistoryOpen string                 `json:"history_open,omitempty"`
	// 갈래 집계(열린 · 진행 중 카드를 같은 스냅숏의 정의 · 명부로 판정한 지금 수) - branches · project_share_open · pins_lost · shadowed.
	SubprojectBranches
	// Health 는 서브 프로젝트 낡음의 기본 브랜치 몫이다(정의가 있을 때만, 옮김 제안의 칠 명령 포함). 칸이 없고 정의가 있으면 옛 서버다
	// - 「낡음 0」이 아니다.
	Health *SubprojectHealth `json:"health,omitempty"`
}

// SubprojectMember 는 명부 한 줄이다(멤버 저장소의 프로젝트 id 와 루트 기준 경로).
type SubprojectMember struct {
	ID   string `json:"id"`
	Path string `json:"path"`
}

// SubprojectHistoryRow 는 이력 한 줄이다: 개정 행과 그 개정 뒤의 그 이름 범위(after - null 이면 그 이름이 없다).
type SubprojectHistoryRow struct {
	Rev     int64     `json:"rev"`
	At      time.Time `json:"at"`
	Op      string    `json:"op"`
	Name    string    `json:"name,omitempty"`
	Before  []string  `json:"before"`
	After   []string  `json:"after"`
	BaseSHA string    `json:"base_sha,omitempty"`
	// BaseTop 은 요청했을 때만(SubprojectsQuery.BaseTop) ack 줄에 싣는다 - ack 하나가 이름 수천 개일 수 있다. 가리키는 꼴이라
	// 요청한 응답의 빈 트리는 `[]`(칸 있음)이고, 요청 안 했으면 칸이 없다.
	BaseTop     *[]string `json:"base_top,omitempty"`
	Author      string    `json:"author"`
	AuthorLogin string    `json:"author_login,omitempty"`
	Machine     string    `json:"machine,omitempty"`
	SessionID   string    `json:"session_id,omitempty"`
	Via         string    `json:"via"`
	Reason      string    `json:"reason"`
}

// SubprojectsQuery 는 GET 한 장에 무엇을 싣는가다.
type SubprojectsQuery struct {
	HistoryLimit int  // 이력 줄 수(0 이면 이력을 안 읽는다)
	BaseTop      bool // 이력의 ack 줄에 최상위 이름(base_top)을 싣는다 - 기본은 뺀다
	// Screen 은 화면 자리(갈래 관리 화면)다: 건강을 화면의 git 자리(readScreen) · 화면 예산(healthScreenBudget)으로 읽고 옮김 diff 를
	// 안 띄운다 - 칸반 머리의 건강과 같은 자리다. 거짓이면 진단 자리(readSession · healthReadBudget · 옮김 제안)다.
	Screen bool
}

// SubprojectHistoryMaxBytes 는 이력 줄들의 JSON 바이트 상한이다. 줄 수 상한(store.SubprojectHistoryMax)만으로는 크기가 묶이지
// 않는다(범위 하나가 경로 32 개 × 512 바이트, ack 의 최상위 이름이 수천 개) - 넘기 전 줄까지 싣고 HistoryMore 를 켠다. 정의 · 명부를
// 더해도 한 장이 클라이언트의 응답 상한(16 MiB)에 한참 못 미친다.
const SubprojectHistoryMaxBytes = 4 << 20

// Subprojects 는 프로젝트 project 의 서브 프로젝트 정의 · 개정 머리 · 명부 · 갈래 집계 · (q.HistoryLimit > 0 이면) 최근 이력을 한 읽기
// 스냅숏에서 읽는다. 쓰지 않는다(세션 · 이벤트도). 프로젝트가 없으면 404 다.
//
// 사슬 판정(judge.SubprojectHistory)은 읽은 개정 전부로 한다 - 끝까지 읽었는가(complete)는 줄 수 상한에서 잘렸는가다. 바이트 상한은
// 그 뒤 내보낼 줄만 자른다(판정을 바꾸지 않는다).
func (s *Service) Subprojects(ctx context.Context, project string, q SubprojectsQuery) (SubprojectsPage, error) {
	mode, budget, moves := readSession, healthReadBudget, true
	if q.Screen {
		mode, budget, moves = readScreen, healthScreenBudget, false
	}
	healthBy := time.Now().Add(budget) // 예산은 스냅숏 앞에서 센다 - 건강 SQL 의 잠금 대기도 그 안이다(실시계 - ctx 기한과 같은 시계)
	snap, err := s.st.SubprojectSnapshot(ctx, strings.TrimSpace(project), q.HistoryLimit, q.BaseTop, healthBy)
	if err != nil {
		return SubprojectsPage{}, err
	}
	page := SubprojectsPage{
		Project: snap.Project.ID, Rev: snap.Rev, Subprojects: SubprojectViews(snap.Defs), Root: snap.Root,
		Members: make([]SubprojectMember, 0, len(snap.Members)), HistoryMore: snap.HistoryMore,
	}
	for _, m := range snap.Members {
		page.Members = append(page.Members, SubprojectMember{ID: m.Project, Path: m.Path})
	}
	src := store.BranchSource{Defs: snap.Defs, Root: snap.Root, Members: snap.Members}
	page.SubprojectBranches, _ = tallyBranches(branchScope(snap.Project.ID, src), snap.Cards)
	if snap.Health != nil {
		page.Health = s.subprojectHealth(ctx, mode, healthBy,
			healthSource{Project: snap.Project.ID, Branch: src, Read: *snap.Health}, moves)
	}
	if q.HistoryLimit <= 0 {
		return page, nil
	}
	steps, open := judge.SubprojectHistory(snap.Defs, snap.Rev, snap.History, !snap.HistoryMore)
	page.HistoryOpen = open
	size := 0
	for _, st := range steps {
		row := SubprojectHistoryRow{
			Rev: st.Rev, At: st.At, Op: st.Op, Name: st.Name, Before: st.Before, After: st.After,
			BaseSHA: st.BaseSHA, Author: st.Author, AuthorLogin: st.AuthorLogin,
			Machine: st.Machine, SessionID: st.SessionID, Via: st.Via, Reason: st.Reason,
		}
		if q.BaseTop && st.BaseTop != nil { // ack 만 기준 이름이 있다 - 빈 트리는 빈 배열로 실린다
			top := st.BaseTop
			row.BaseTop = &top
		}
		b, err := json.Marshal(row)
		if err != nil {
			return SubprojectsPage{}, fmt.Errorf("서브 프로젝트 이력 개정 %d 직렬화 실패: %w", st.Rev, err)
		}
		if size += len(b); size > SubprojectHistoryMaxBytes && len(page.History) > 0 {
			page.HistoryMore = true
			break
		}
		page.History = append(page.History, row)
	}
	return page, nil
}
