package service

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/board"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/store"
)

// 서버 보드의 저장된 보기(스펙 「서버 보드」 4.14.3 의 4)와 사람마다의 탭 자리 · 숨김 - 읽기(Views) · 보기 쓰기(ReviseView) · 탭 쓰기
// (SetViewPrefs). 화면 경로 /ui/views.json · /ui/views · /ui/view-prefs 가 그대로 낸다.
//
// ★ 판정(행 재읽기 · 본 개정 번호 · 상한 · 지우기 권한 · 탭 지문 · 보이는 보기)과 쓰기 · 멱등 기록은 한 쓰기 트랜잭션(전역 잠금)이다. 시각도
//   트랜잭션 안에서 읽는다. 거절은 아무것도 안 남긴다(트랜잭션이 되감긴다 - 상태에 기댄 거절이 같은 키에 굳지 않는다).
// ★ 남의 개인 보기는 읽기 · 쓰기 · 탭 모두 「없음」(404)이다 - 관리자에게도 있음을 안 알린다.
// ★ 쓰기는 계정 주체(기기 토큰 · 화면 세션)만 한다(canWriteAsAccount). 계정 없는 주체(공용 토큰 · 무인증)는 공용 보기를 읽기만 한다. 쓰는 길은
//   화면 경로(/ui/*)뿐이라 응답의 쓰기 표시(can_write · can_delete)는 화면 쓰기 문까지 지나는 주체에만 참이다(viewScreenWriter).
// ★ 없는 프로젝트는 읽기 · 쓰기 모두 404 하나다(읽기는 그 읽기 트랜잭션, 쓰기는 그 쓰기 트랜잭션에서 프로젝트를 잰다).
// ★ 재생도 지금 주체로 다시 잰다: 첫 처리가 관리자 권한에만 기댄 지우기면 응답에 그 근거(authority)가 남고, 재생 앞에서 지금도 관리자인지 본다.

// 보기 상한 · 거절 코드다.
const (
	ViewPublicMax   = 100 // 프로젝트당 공용 보기
	ViewPersonalMax = 100 // 계정 · 프로젝트당 개인 보기

	CodeViewNotFound        = "view_not_found"
	CodeViewRevMismatch     = "view_rev_mismatch"
	CodeViewForbidden       = "view_forbidden"
	CodeViewDeleteForbidden = "view_delete_forbidden"
	CodeViewLimit           = "view_limit"
	CodeViewPrefsMismatch   = "view_prefs_mismatch"
)

// 보기 쓰기의 동작이다.
const (
	ViewCreate = "create"
	ViewUpdate = "update"
	ViewDelete = "delete"
)

// ViewError 는 보기 · 탭 쓰기의 거절이다(보기 꼴 400 은 board.ViewSpecError · FilterError, 탭 꼴 400 은 이것의 bad_view). 아무것도 쓰기 전이다. Current 는 낡은 기대값
// 거절(409)이 싣는 지금 값이다(인가를 지난 거절에만).
type ViewError struct {
	Status                 int
	Code, Reason, Guidance string
	Current                any
}

func (e *ViewError) Error() string { return "보기 거절: " + e.Reason }

// viewNotFound 는 없는 · 다른 프로젝트의 · 남의 개인 보기의 거절이다(셋을 가르지 않는다 - 남의 개인 보기가 있음을 안 알린다).
func viewNotFound(id string) error {
	return &ViewError{Status: http.StatusNotFound, Code: CodeViewNotFound,
		Reason:   fmt.Sprintf("보기 %q 가 없다(지워졌거나 이 프로젝트에서 내가 볼 수 있는 보기가 아니다)", clip(id, 32)),
		Guidance: "보기 목록을 다시 읽어라(GET /ui/views.json?project=)."}
}

// ViewRow 는 응답의 보기 하나다. Spec 은 원장의 정규 JSON 그대로, Query 는 그 거르기의 화면 주소 꼴(project 포함 - board.Filter.Query)이다.
// 원장의 spec 을 이 판이 못 읽으면(새 판이 쓴 키) Spec 은 원문, Query 는 빈 글이고 Unreadable 이 참이다. 계정은 id 만 싣는다.
type ViewRow struct {
	ID         string          `json:"id"`
	Project    string          `json:"project"`
	Name       string          `json:"name"`
	Kind       string          `json:"kind"`
	Personal   bool            `json:"personal"`
	Spec       json.RawMessage `json:"spec"`
	Query      string          `json:"query"`
	Unreadable bool            `json:"unreadable,omitempty"`
	Rev        int64           `json:"rev"`
	CreatedBy  string          `json:"created_by"`
	CreatedAt  time.Time       `json:"created_at"`
	UpdatedBy  string          `json:"updated_by"`
	UpdatedAt  time.Time       `json:"updated_at"`
	// CanDelete 는 이 주체가 화면에서 이 보기를 지울 수 있는가다(viewScreenWriter 와 CanDeleteView 둘 다).
	CanDelete bool `json:"can_delete"`
}

// viewRow 는 원장 행 v 를 주체 p 가 보는 응답 꼴로 옮긴다. 순수 함수다.
func viewRow(v model.BoardView, p auth.Principal) ViewRow {
	row := ViewRow{ID: v.ID, Project: v.Project, Name: v.Name, Kind: v.Kind, Personal: v.Owner != "", Spec: json.RawMessage("null"),
		Rev: v.Rev, CreatedBy: v.CreatedBy, CreatedAt: v.CreatedAt, UpdatedBy: v.UpdatedBy, UpdatedAt: v.UpdatedAt,
		CanDelete: viewScreenWriter(p) && CanDeleteView(p, v)}
	if json.Valid([]byte(v.Spec)) {
		row.Spec = json.RawMessage(v.Spec)
	}
	spec, _, err := board.ParseViewSpec([]byte(v.Spec))
	if err != nil {
		row.Unreadable = true
		return row
	}
	f := spec.Filter
	f.Project = v.Project
	row.Query = f.Query()
	return row
}

// CanDeleteView 는 주체 p 가 보기 v 를 지울 수 있는가다. 순수 함수다: 개인 보기는 주인만, 공용 보기는 만든 사람이나 관리자.
// 계정 없는 주체는 못 지운다(쓰기 관문이 먼저 거절한다).
func CanDeleteView(p auth.Principal, v model.BoardView) bool {
	if p.AccountID == "" || !canWriteAsAccount(p, "").OK {
		return false
	}
	if v.Owner != "" {
		return v.Owner == p.AccountID
	}
	return v.CreatedBy == p.AccountID || p.Admin()
}

// deleteByAdmin 은 주체 p 의 보기 v 지우기가 관리자 권한에만 기대는가다(공용 보기이고 만든 사람이 아니다). 순수 함수다. 그 지우기의 응답은
// 근거(ViewAuthorityAdmin)를 싣고, 같은 키의 재생은 지금도 관리자일 때만 한다(viewReplayGate).
func deleteByAdmin(p auth.Principal, v model.BoardView) bool {
	return v.Owner == "" && v.CreatedBy != p.AccountID && p.Admin()
}

// viewScreenWriter 는 주체 p 가 보기 · 탭 쓰기 화면 경로(/ui/views · /ui/view-prefs)를 실제로 지나는가다: 화면 쓰기 문(auth.JudgeScreenWriter
// - 기기 · 공용 Bearer 403)과 보기 쓰기 주체 판정(PermitView) 둘 다. 순수 함수다. 응답의 쓰기 표시(can_write · can_delete)가 이것을 쓴다 - 기기
// 토큰의 목록 읽기가 「쓸 수 있다」를 말하면 화면이 403 으로 갈 단추를 그린다.
func viewScreenWriter(p auth.Principal) bool {
	return auth.JudgeScreenWriter(p).OK && PermitView(p) == nil
}

// PermitView 는 보기 · 탭 쓰기의 주체 판정이다(403 view_forbidden). 잠금 밖 관문과 쓰기 트랜잭션 안의 주체 재판정(store.Actor.Permit)이
// 이것 하나를 쓴다.
func PermitView(p auth.Principal) error {
	if v := canWriteAsAccount(p, "보기를 쓸"); !v.OK {
		return &ViewError{Status: http.StatusForbidden, Code: CodeViewForbidden, Reason: v.Reason,
			Guidance: "계정으로 로그인한 화면에서 한다 - 공용 토큰 · 무인증은 공용 보기를 읽기만 한다."}
	}
	return nil
}

// ViewTab 은 보기 목록의 한 줄이다: 보기와 보는 사람의 탭 자리(Position - 없으면 null) · 숨김.
type ViewTab struct {
	ViewRow
	Position *int64 `json:"position"`
	Hidden   bool   `json:"hidden"`
}

// ViewsView 는 한 프로젝트에서 보는 사람이 볼 수 있는 보기 목록이다(공용 + 내 개인). 순서는 탭 자리가 있는 것(자리 순) 다음 나머지(만든
// 때 · id 순)다. PrefsRev 는 지금 탭 자리 · 숨김의 지문이다(SetViewPrefs 의 expected_prefs 로 그대로 보낸다).
type ViewsView struct {
	Project  string    `json:"project"`
	Views    []ViewTab `json:"views"`
	PrefsRev string    `json:"prefs_rev"`
	CanWrite bool      `json:"can_write"`
	Limits   struct {
		Public   int `json:"public"`
		Personal int `json:"personal"`
	} `json:"limits"`
}

// Views 는 프로젝트 하나의 보기 목록을 낸다(/ui/views.json). 열람 관문은 칸반과 같다(GateTargetProject - 세션 없음). 없는 프로젝트는 그 읽기
// 트랜잭션에서 404 다(store.BoardViews). 아무것도 쓰지 않는다.
func (s *Service) Views(ctx context.Context, project string) (ViewsView, error) {
	project, err := s.GateTargetProject(ctx, "", project)
	if err != nil {
		return ViewsView{}, err
	}
	p := principalOf(ctx)
	views, prefs, err := s.st.BoardViews(ctx, project, p.AccountID)
	if err != nil {
		return ViewsView{}, err
	}
	out := ViewsView{Project: project, Views: viewTabs(views, prefs, p), PrefsRev: ViewPrefsRev(prefs), CanWrite: viewScreenWriter(p)}
	out.Limits.Public, out.Limits.Personal = ViewPublicMax, ViewPersonalMax
	return out, nil
}

// viewTabs 는 보기 목록을 탭 순서로 늘어놓는다. 순수 함수다.
func viewTabs(views []model.BoardView, prefs []model.BoardViewPref, p auth.Principal) []ViewTab {
	at := map[string]model.BoardViewPref{}
	for _, pr := range prefs {
		at[pr.ViewID] = pr
	}
	out := make([]ViewTab, 0, len(views))
	for _, v := range views { // views 는 만든 때 · id 순이다(store) - 자리 없는 것의 순서가 이것이다
		t := ViewTab{ViewRow: viewRow(v, p)}
		if pr, ok := at[v.ID]; ok {
			pos := pr.Position
			t.Position, t.Hidden = &pos, pr.Hidden
		}
		out = append(out, t)
	}
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i].Position, out[j].Position
		switch {
		case a != nil && b != nil:
			return *a < *b
		case a != nil:
			return true
		}
		return false
	})
	return out
}

// ViewPrefsRev 는 탭 자리 · 숨김 목록의 지문이다(보기 id 순으로 「id · 자리 · 숨김」 줄의 sha256). 순수 함수다. 목록 읽기(Views)와 탭
// 쓰기의 맞대기(SetViewPrefs - 쓰기 트랜잭션 안)가 이 하나를 쓴다.
func ViewPrefsRev(prefs []model.BoardViewPref) string {
	lines := make([]string, 0, len(prefs))
	for _, p := range prefs {
		lines = append(lines, p.ViewID+"\t"+strconv.FormatInt(p.Position, 10)+"\t"+strconv.FormatBool(p.Hidden))
	}
	sort.Strings(lines)
	sum := sha256.Sum256([]byte(strings.Join(lines, "\n")))
	return hex.EncodeToString(sum[:16])
}

// ViewInput 은 보기 쓰기 한 건이다. 주체는 ctx 에서 읽는다.
//
//   - create: Name · Kind · Spec 필수, Personal 은 있으면 개인 보기(없으면 공용), ID · ExpectedRev 없음.
//   - update: ID · ExpectedRev · Name · Kind · Spec 필수(통째로 갈아 끼운다 - 같은 값이면 unchanged), Personal 없음(공용 · 개인은 못 바꾼다).
//   - delete: ID · ExpectedRev 필수, 그 밖 칸 없음.
type ViewInput struct {
	Op, Project, ID, Name, Kind string
	Spec                        json.RawMessage
	Personal                    *bool
	ExpectedRev                 *int64
	Idem                        TxIdem
}

// ViewResult 는 보기 쓰기 한 건의 결과이자 응답의 꼴이다. 지우면 View 가 null 이다. Authority 는 그 쓰기가 기댄 권한의 근거다 - 관리자
// 권한에만 기댄 지우기(남이 만든 공용 보기)면 ViewAuthorityAdmin 이다. 이 본문이 같은 트랜잭션의 멱등 기록(보드 이름 공간)이라, 같은 키의
// 재생은 그 근거를 지금 주체로 다시 잰다(viewReplayGate).
type ViewResult struct {
	Op        string   `json:"op"`
	View      *ViewRow `json:"view"`
	Unchanged bool     `json:"unchanged"`
	Authority string   `json:"authority,omitempty"`
}

// ViewAuthorityAdmin 은 관리자 권한에만 기댄 보기 쓰기의 근거다(ViewResult.Authority).
const ViewAuthorityAdmin = "admin"

// viewDeleteForbidden 은 공용 보기 지우기 권한이 없다는 거절이다(첫 처리 · 재생이 같은 글).
func viewDeleteForbidden() error {
	return &ViewError{Status: http.StatusForbidden, Code: CodeViewDeleteForbidden,
		Reason:   "공용 보기는 만든 사람이나 관리자가 지운다",
		Guidance: "만든 사람이나 관리자에게 부탁하거나, 내 개인 보기로 따로 만들어 써라."}
}

// viewReplayGate 는 보기 쓰기 재생의 재인가다: 첫 응답 first 가 관리자 권한에 기댔으면(Authority) 지금 주체 now 도 관리자여야 한다 - 강등 뒤
// 같은 키의 재시도가 관리자 권한의 결과를 다시 받지 않는다(403, 쓰기 0). 순수 함수다.
func viewReplayGate(now auth.Principal, first ViewResult) error {
	if first.Authority == ViewAuthorityAdmin && !now.Admin() {
		return viewDeleteForbidden()
	}
	return nil
}

var viewIDRE = regexp.MustCompile(`^v[0-9a-f]{16}$`)

// shapeView 는 보기 쓰기의 꼴이다(400, 원장을 읽기 전). 만들기 · 고치기면 spec 의 정규 바이트를 낸다.
func shapeView(in ViewInput) (canon string, err error) {
	bad := func(reason string) error { return &board.ViewSpecError{Reason: reason} }
	if strings.TrimSpace(in.Project) == "" {
		return "", bad("프로젝트가 비었다 - project 를 채워라")
	}
	writes := in.Op == ViewCreate || in.Op == ViewUpdate
	switch {
	case in.Op != ViewCreate && in.Op != ViewUpdate && in.Op != ViewDelete:
		return "", bad("op 는 create · update · delete 중 하나다")
	case in.Op == ViewCreate && (in.ID != "" || in.ExpectedRev != nil):
		return "", bad("만들기는 id · expected_rev 를 안 받는다 - id 는 서버가 짓는다")
	case in.Op != ViewCreate && !viewIDRE.MatchString(in.ID):
		return "", bad("id 가 보기 id 꼴(v + 16 hex)이 아니다")
	case in.Op != ViewCreate && (in.ExpectedRev == nil || *in.ExpectedRev < 1):
		return "", bad("expected_rev(화면이 본 보기 개정 번호, 1 이상)가 없다")
	case in.Op != ViewCreate && in.Personal != nil:
		return "", bad("personal 은 만들기에만 있다 - 공용 · 개인은 못 바꾼다(새로 만들고 지워라)")
	case in.Op == ViewDelete && (in.Name != "" || in.Kind != "" || board.ViewSpecGiven(in.Spec)):
		return "", bad("지우기는 name · kind · spec 을 안 받는다")
	case !writes:
		return "", nil
	}
	if err := board.CheckViewName(in.Name); err != nil {
		return "", err
	}
	if err := board.CheckViewKind(in.Kind); err != nil {
		return "", err
	}
	_, b, err := board.ParseViewSpec(in.Spec)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// ReviseView 는 보기 하나를 만들거나 고치거나 지운다.
//
// 잠금 밖(쓰기 0): 꼴(400 bad_view · 거르기 코드) → 주체(403 view_forbidden) → 열람 관문(404).
// 쓰기 트랜잭션 안(전역 잠금): 주체 재판정(RequireActor - 강등 · 끄기 뒤 403) → 프로젝트(404) → 같은 키면 재생(관리자 권한에 기댄 지우기면
// 지금도 관리자여야 - viewReplayGate) · 다른 요청이면 409 → 행 재읽기 → 판정(만들기 상한 409 view_limit · 없음 404 · 지우기 권한 403 · 본 개정
// 409 view_rev_mismatch) → 쓰기 → 응답 바이트를 멱등 기록으로.
func (s *Service) ReviseView(ctx context.Context, in ViewInput) (TxOutcome[ViewResult], error) {
	canon, err := shapeView(in)
	if err != nil {
		return TxOutcome[ViewResult]{}, err
	}
	p, project, err := s.viewGate(ctx, in.Project)
	if err != nil {
		return TxOutcome[ViewResult]{}, err
	}
	return viewTx(s, ctx, p, project, in.Idem, viewReplayGate, func(t *store.Tx, now auth.Principal) (ViewResult, int, error) {
		return reviseViewTx(t, now, project, in, canon, s.now())
	})
}

// viewGate 는 보기 · 탭 쓰기의 잠금 밖 관문이다(쓰기 0): 주체(403 view_forbidden) → 열람 관문(404 - 관문이 돌려준 프로젝트가 쓰는 값이다).
func (s *Service) viewGate(ctx context.Context, project string) (auth.Principal, string, error) {
	p := principalOf(ctx)
	if err := PermitView(p); err != nil {
		return p, "", err
	}
	project, err := s.GateTargetProject(ctx, "", project)
	return p, project, err
}

// viewTx 는 보기 · 탭 쓰기의 쓰기 트랜잭션이다(같은 키 동시 둘은 retakeTxIdem): 주체 재판정(RequireActor - 강등 · 끄기 뒤 403) → 프로젝트가
// 원장에 있나(404 - 관문 GateTargetProject 는 세션 없는 화면 요청에서 있음을 안 잰다) → 같은 키면 재생(regate 가 있으면 첫 응답의 근거를 지금
// 주체로 다시 잰다) · 다른 요청이면 409 → judge(행 재읽기 · 판정 · 쓰기 - 결과와 상태) → 응답 바이트를 같은 트랜잭션의 멱등 기록으로.
func viewTx[R any](s *Service, ctx context.Context, p auth.Principal, project string, idem TxIdem, regate func(now auth.Principal, first R) error,
	judge func(t *store.Tx, now auth.Principal) (R, int, error)) (TxOutcome[R], error) {
	return retakeTxIdem(func(attempt int) (TxOutcome[R], error) {
		var out TxOutcome[R]
		err := s.st.Tx(ctx, func(t *store.Tx) error {
			now, err := t.RequireActor(store.Actor{Principal: p, Permit: PermitView}, s.now())
			if err != nil {
				return err
			}
			if _, err := t.GetProject(project); err != nil {
				return err
			}
			if done, err := replayTxIdem(t, idem, txIdemConflict(), &out); done || err != nil {
				if err == nil && regate != nil {
					err = regate(now, out.Result)
				}
				return err
			}
			res, status, err := judge(t, now)
			if err != nil {
				return err
			}
			return sealTxIdem(s, t, idem, attempt, status, res, &out)
		})
		return out, err
	})
}

// reviseViewTx 는 ReviseView 의 쓰기 트랜잭션 안 판정 · 쓰기다(주체 now 는 재판정을 지났다). 응답과 상태(만들기 201, 그 밖 200)를 낸다.
func reviseViewTx(t *store.Tx, now auth.Principal, project string, in ViewInput, canon string, at time.Time) (ViewResult, int, error) {
	res := ViewResult{Op: in.Op}
	if in.Op == ViewCreate {
		owner, limit, which := "", ViewPublicMax, "공용"
		if in.Personal != nil && *in.Personal {
			owner, limit, which = now.AccountID, ViewPersonalMax, "내 개인"
		}
		n, err := t.CountBoardViews(project, owner)
		if err != nil {
			return res, 0, err
		}
		if n >= limit {
			return res, 0, &ViewError{Status: http.StatusConflict, Code: CodeViewLimit,
				Reason:   fmt.Sprintf("이 프로젝트의 %s 보기가 이미 %d개다", which, limit),
				Guidance: "안 쓰는 보기를 지운 뒤 만들어라."}
		}
		id, err := newViewID()
		if err != nil {
			return res, 0, err
		}
		v, err := t.InsertBoardView(model.BoardView{ID: id, Project: project, Owner: owner, Name: in.Name, Kind: in.Kind, Spec: canon, Rev: 1,
			CreatedBy: now.AccountID, CreatedAt: at, UpdatedBy: now.AccountID, UpdatedAt: at})
		if err != nil {
			return res, 0, err
		}
		row := viewRow(v, now)
		res.View = &row
		return res, http.StatusCreated, nil
	}
	v, found, err := t.BoardView(in.ID)
	if err != nil {
		return res, 0, err
	}
	if !found || v.Project != project || (v.Owner != "" && v.Owner != now.AccountID) {
		return res, 0, viewNotFound(in.ID)
	}
	if in.Op == ViewDelete && !CanDeleteView(now, v) {
		return res, 0, viewDeleteForbidden()
	}
	if *in.ExpectedRev != v.Rev {
		return res, 0, &ViewError{Status: http.StatusConflict, Code: CodeViewRevMismatch,
			Reason:   fmt.Sprintf("보기가 그사이 고쳐졌다(본 개정 %d, 지금 %d)", *in.ExpectedRev, v.Rev),
			Guidance: "보기 목록을 다시 읽고 지금 값을 본 뒤 다시 해라.", Current: map[string]int64{"rev": v.Rev}}
	}
	if in.Op == ViewDelete {
		if deleteByAdmin(now, v) {
			res.Authority = ViewAuthorityAdmin
		}
		return res, http.StatusOK, t.DeleteBoardView(v.ID, v.Rev)
	}
	if v.Name == in.Name && v.Kind == in.Kind && v.Spec == canon {
		row := viewRow(v, now)
		res.View, res.Unchanged = &row, true
		return res, http.StatusOK, nil
	}
	prev := v.Rev
	v.Name, v.Kind, v.Spec, v.Rev, v.UpdatedBy, v.UpdatedAt = in.Name, in.Kind, canon, prev+1, now.AccountID, at
	if v, err = t.UpdateBoardView(v, prev); err != nil {
		return res, 0, err
	}
	row := viewRow(v, now)
	res.View = &row
	return res, http.StatusOK, nil
}

// newViewID 는 새 보기 id 다(v + 16 hex, crypto/rand).
func newViewID() (string, error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("보기 id 짓기 실패: %w", err)
	}
	return "v" + hex.EncodeToString(b[:]), nil
}

// ViewPrefsInput 은 탭 쓰기 한 건이다: 보는 사람(ctx 의 계정)의 그 프로젝트 탭 자리 · 숨김을 통째로 갈아 끼운다. Order 의 자리가 Position
// 이고(없는 보기는 자리 행이 지워진다), Hidden 은 Order 안의 숨길 보기다. ExpectedPrefs 는 화면이 본 지문(ViewsView.PrefsRev)이다.
// Order · Hidden 은 둘 다 명시하는 칸이다: nil(안 보냄 · JSON null)은 거절이고, 빈 목록만 「모두 비움 · 숨김 없음」이다 - 통째로 갈아 끼우는
// 쓰기라 칸 하나를 빠뜨린 요청이 사람의 탭 순서 · 숨김을 말없이 지우지 않게.
type ViewPrefsInput struct {
	Project       string
	Order, Hidden *[]string
	ExpectedPrefs string
	Idem          TxIdem
}

// ViewPrefsResult 는 탭 쓰기의 결과이자 응답의 꼴이다.
type ViewPrefsResult struct {
	Project   string                `json:"project"`
	Prefs     []model.BoardViewPref `json:"prefs"`
	PrefsRev  string                `json:"prefs_rev"`
	Unchanged bool                  `json:"unchanged"`
}

// shapeViewPrefs 는 탭 쓰기의 꼴이다(400, 원장을 읽기 전). 지을 자리 목록을 낸다.
func shapeViewPrefs(in ViewPrefsInput) ([]model.BoardViewPref, error) {
	bad := func(reason string) error {
		return &ViewError{Status: http.StatusBadRequest, Code: board.CodeBadView, Reason: reason,
			Guidance: "탭 자리는 order(볼 수 있는 보기 id 의 차례, 겹침 없이) · hidden(order 안의 것) · expected_prefs(본 prefs_rev)다."}
	}
	switch {
	case strings.TrimSpace(in.Project) == "":
		return nil, bad("프로젝트가 비었다 - project 를 채워라")
	case in.ExpectedPrefs == "":
		return nil, bad("expected_prefs(화면이 본 탭 지문 prefs_rev)가 없다")
	case in.Order == nil || in.Hidden == nil:
		return nil, bad("order · hidden 은 둘 다 보내야 한다(빈 목록 [] 이 「모두 비움 · 숨김 없음」이다 - 안 보냄 · null 은 받지 않는다)")
	case len(*in.Order) > ViewPublicMax+ViewPersonalMax:
		return nil, bad(fmt.Sprintf("order 는 %d개까지다", ViewPublicMax+ViewPersonalMax))
	}
	order, hidden := *in.Order, *in.Hidden
	out := make([]model.BoardViewPref, 0, len(order))
	for i, id := range order {
		if !viewIDRE.MatchString(id) {
			return nil, bad(fmt.Sprintf("order 의 %q 가 보기 id 꼴이 아니다", clip(id, 32)))
		}
		if slices.Contains(order[:i], id) {
			return nil, bad(fmt.Sprintf("order 에 %q 가 두 번 있다", id))
		}
		out = append(out, model.BoardViewPref{ViewID: id, Position: int64(i)})
	}
	for i, id := range hidden {
		j := slices.Index(order, id)
		switch {
		case j < 0:
			return nil, bad(fmt.Sprintf("hidden 의 %q 가 order 에 없다 - 숨김은 자리가 있는 보기만", clip(id, 32)))
		case slices.Contains(hidden[:i], id):
			return nil, bad(fmt.Sprintf("hidden 에 %q 가 두 번 있다", id))
		}
		out[j].Hidden = true
	}
	return out, nil
}

// SetViewPrefs 는 보는 사람의 탭 자리 · 숨김을 갈아 끼운다.
//
// 잠금 밖(쓰기 0): 꼴(400) → 주체(403 view_forbidden) → 열람 관문(404). 쓰기 트랜잭션 안: 주체 재판정 → 프로젝트(404) → 재생 · 키 충돌 → 지금 자리의
// 지문을 expected_prefs 와 맞대(409 view_prefs_mismatch - 같은 사람의 두 탭 · 결과 모름 뒤 재전송이 남이 바꾼 값을 되돌리지 않게) →
// 자리의 보기가 모두 내가 볼 수 있는 보기인가(404) → 갈아 끼우기(같으면 unchanged) → 멱등 기록.
func (s *Service) SetViewPrefs(ctx context.Context, in ViewPrefsInput) (TxOutcome[ViewPrefsResult], error) {
	next, err := shapeViewPrefs(in)
	if err != nil {
		return TxOutcome[ViewPrefsResult]{}, err
	}
	p, project, err := s.viewGate(ctx, in.Project)
	if err != nil {
		return TxOutcome[ViewPrefsResult]{}, err
	}
	return viewTx(s, ctx, p, project, in.Idem, nil, func(t *store.Tx, now auth.Principal) (ViewPrefsResult, int, error) {
		res := ViewPrefsResult{Project: project, Prefs: next, PrefsRev: ViewPrefsRev(next)}
		cur, err := t.ViewPrefs(project, now.AccountID)
		if err != nil {
			return res, 0, err
		}
		if rev := ViewPrefsRev(cur); rev != in.ExpectedPrefs {
			return res, 0, &ViewError{Status: http.StatusConflict, Code: CodeViewPrefsMismatch,
				Reason:   "탭 순서 · 숨김이 그사이 바뀌었다(다른 탭 · 다른 화면)",
				Guidance: "보기 목록을 다시 읽고 다시 정해라.", Current: map[string]string{"prefs_rev": rev}}
		}
		views, err := t.BoardViews(project, now.AccountID)
		if err != nil {
			return res, 0, err
		}
		for _, pr := range next {
			if !slices.ContainsFunc(views, func(v model.BoardView) bool { return v.ID == pr.ViewID }) {
				return res, 0, viewNotFound(pr.ViewID)
			}
		}
		if res.Unchanged = res.PrefsRev == in.ExpectedPrefs; !res.Unchanged {
			if err := t.ReplaceViewPrefs(project, now.AccountID, next); err != nil {
				return res, 0, err
			}
		}
		return res, http.StatusOK, nil
	})
}
