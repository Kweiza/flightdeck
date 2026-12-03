package service

import (
	"context"
	"errors"
	"strings"

	"github.com/kweiza/flightdeck/internal/board"
	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/store"
)

// ─────────────────────────────────────────────────────────────────────────────
// show — 항목 하나의 이력을 **읽는다**
// ─────────────────────────────────────────────────────────────────────────────
//
// ★ 축이 pick 과 다르다. pick 은 **선점**이고 이 동사는 **읽기**다. 그래서 닫힌 항목도
// 준다 — 그것이 이 표면의 존재 이유다.
//
// 근거는 실측이다(운영 원장, 2026-09-17 읽기 전용 측정):
//
//	· 닫힌 항목(done·dropped)에 걸린 판단 **1,985건**(열린 항목은 125건뿐)
//	· 항목이 **닫힌 뒤에** 얹힌 판단 40건 — decision 23 · verified 8 · **ask 5** · handoff 3 · not-done 1
//	· 판단 3건 이상 걸린 항목 332개
//
// `judgment_link` 는 항목↔판단을 구조화된 링크로 잇는데 그 링크를 **역방향으로 읽는
// 경로가 pick 하나뿐**이었고, pick 은 `state='open'` 만 준다. `SearchJudgments` 에는
// 항목 필터가 없다(전문 검색뿐). 즉 저 1,985건은 도달 불가였고 그중 ask 5건은 누군가
// 답을 기다리며 남긴 것이다.
//
// 같은 회차에 `item_revision`(증분 016, 2026-09-16)도 **읽는 경로가 0건**이었다.
// `RenderAmend` 가 "개정 3 — 옛 값은 그대로 남는다"고 좌표를 약속하는데 그 좌표를 열
// 문이 없었다. 두 결함의 소비자가 같다 — **그 항목을 되짚는 사람**이라 한 동사로 묶는다.

// ShowInput 은 항목 하나를 읽는 요청이다.
//
// ★ 고칠 축이 없다. 이 동사는 원장에 아무것도 안 쓴다 — `state`·`close_reason` 을
// 안 건드리는 것이 닫힌 항목을 줄 수 있는 근거다.
type ShowInput struct {
	Project string
	// SessionID 는 **선택**이다. 이 축이 하는 일은 워크스페이스 관문 하나뿐이고
	// (GateTargetProject), 그 관문은 세션을 모르면 판정 근거가 없어 통과시킨다.
	// 읽기라 원장에 귀속할 행이 없어서, 없다고 거절하면 못 읽는 사람만 생긴다.
	SessionID string
	ItemID    string
}

// ShowResult 는 항목 하나의 지금 본문 + 개정 이력 + 걸린 판단이다.
//
// ★ **자르지 않는다.** 예산은 표시 계층(mcpsrv.RenderShow)이 건다 — board 가 같은
// 자리에서 같은 방식이다(BoardTokenBudget 은 렌더러의 상수다). 여기서 자르면 REST 가
// 정본이 아니게 되고, 잘린 사실을 아는 유일한 계층이 화면 하나로 줄어든다.
type ShowResult struct {
	Item model.Item `json:"item"`
	// Revisions 는 **rev 오름차순**이다(오래된 개정이 먼저). 각 행이 담은 title·body·paths 는
	// 고치기 직전의 값이고, Changed 는 그 사슬에서 복원한 "이 개정이 바꾼 축"이다.
	Revisions []model.ItemRevision `json:"revisions"`
	// Judgments 는 이 항목에 걸린 판단 **전문**이다. 최신 먼저, 동점이면 id 역순
	// (store.JudgmentsForItem 의 정렬 그대로).
	Judgments []model.Judgment `json:"judgments"`

	// View 는 칸반 상세의 표지다(개정 번호 · 열 · 사람 상태 · 차례 세대 · 고른 보기). 사람 동작(/act)이 기대값으로 그대로 돌려보낸다.
	//
	// ★ 항목 · 개정 · 판단 · 선점을 **한 스냅숏**(store.ItemSnapshot)으로 읽었을 때만 싣는다. 축마다 따로 읽은 값으로 지으면 그 사이의
	//   개정 · 고르기가 섞인 「본 적 없는 조합」이 기대값이 된다 - 스냅숏을 못 읽었으면 view 는 없고(nil), 그 까닭은 view 축의 파생
	//   실패로 남는다. 그때 화면은 기대값 없이 보내고, 고르기 · 했어는 /act 가 400 expected_missing 으로 거절한다(지금 값으로
	//   채워 넣지 않는다 - 사람이 본 적 없는 표지가 기대값이 된다).
	View *board.View `json:"view,omitempty"`

	// Subproject 는 이 카드의 갈래다(사람 고정이 살아 있으면 그것, 아니면 경로로 읽은 자동 판정). 항목 · 정의 · 명부를 **한 스냅숏**으로
	// 읽었을 때만 싣는다 - 못 읽었으면 없고(nil) 그 까닭은 subproject 축의 파생 실패로 남는다. 없는 것은 「모른다」지 「프로젝트 몫」이
	// 아니다(몫은 branch 칸이 없는 값이다).
	Subproject *judge.SubprojectAttach `json:"subproject,omitempty"`

	// Family 는 이 카드의 가족이다(부모 요약 · 자식 n/m · 자식 목록 앞 model.FamilyChildLimit 개). 부모 · 자식 좌표에도 요청 카드와 같은
	// 워크스페이스 관문을 같은 스냅숏에서 걸어 범위 밖은 수로만 낸다(showFamilyScope). 항목과 **한 스냅숏**으로 읽었을 때만
	// 싣는다 - 못 읽었으면(그 축의 질의 실패 · 스냅숏 전체 실패로 물러난 길) 없고(nil) 그 까닭은 family 축의 파생 실패로 남는다. 없는
	// 것은 「부모 · 자식이 없다」가 아니다(그것은 빈 값이다). 옛 서버 응답에도 이 칸이 없다.
	Family *model.ItemFamily `json:"family,omitempty"`

	// Derived 는 두 파생 축(revisions·judgments)의 신선도다.
	//
	// ★ **0 과 못 잼을 가르는 유일한 자리다.** 개정이 0건인 것과 개정 이력을 못 읽은
	// 것은 다른 사실이고, 판단 0건과 판단을 못 읽은 것도 다른 사실이다. 못 읽었을 때
	// 빈 목록만 내면 되짚는 사람은 "앞선 판단이 없다"고 믿고 이미 기각된 길을 다시
	// 간다 — 이 표면이 존재하는 이유가 정확히 그것을 막는 것이다(DESIGN §5).
	Derived
}

// ShowItem 은 항목 하나의 이력을 읽는다.
//
// ★ **종료 상태를 안 본다.** 닫힌 항목을 거절하면 이 동사는 존재할 이유가 없다 —
// 위 머리말의 1,985건이 전부 그쪽에 있다.
//
// ★ 파생 실패는 결과를 안 죽인다(DESIGN §5). 항목 본문은 이미 읽었고, 개정 이력이나
// 판단을 못 읽었다는 것은 그 자체로 화면에 낼 값이 있는 사실이다.
func (s *Service) ShowItem(ctx context.Context, in ShowInput) (ShowResult, error) {
	var res ShowResult
	in.Project = strings.TrimSpace(in.Project)
	in.ItemID = strings.TrimSpace(in.ItemID)

	// ★ errors.New 가 아니라 RefusedError 다 — api.ClassifyError 는 화이트리스트라
	//   errors.New 는 아무 갈래에도 안 걸리고 500 internal 로 나간다.
	//
	// ★ 도달 가능성은 **두 갈래가 다르다.** 빈 item_id 는 MCP 에서 그대로 온다(스키마가
	//   required 로 두어도 빈 문자열은 통과한다). 빈 project 는 MCP 에서 **도달 불가**다 —
	//   GateTool 의 둘째 갈래가 프로젝트 좌표 없는 호출을 먼저 막고, s.target() 은 빈 값을
	//   안 낸다. 그래도 거절을 두는 이유는 REST 가 무인증 루프백으로 열려 있고 이 계층이
	//   그 표면의 하류라서다 — 관문이 표면마다 서야 한다는 것이 §11 의 경고 그대로다.
	if in.Project == "" {
		return res, &RefusedError{
			What:     "show",
			Reason:   "프로젝트가 비었다",
			Guidance: "요청의 project 를 채워라. CLI 는 `.flightdeck.yaml` 의 프로젝트를 자동으로 싣는다.",
		}
	}
	// ★ 워크스페이스 관문 — 남의 프로젝트 항목은 `--project`(멤버 지정)로 간다.
	//   `item_project` 축은 안 만든다: amend 가 그렇게 정했고(tools.go 의 projectArg 주석),
	//   「어디에 걸까」와 「어디 있나 찾아줘」는 못 찾았을 때의 행동이 정반대다.
	if err := s.GateTargetProject(ctx, in.SessionID, in.Project); err != nil {
		return res, err
	}
	if in.ItemID == "" {
		return res, &RefusedError{
			What:     "show",
			Reason:   "읽을 항목 id 가 비었다",
			Guidance: "읽을 항목 id 를 줘라: `fd show <item-id>`. 닫힌 항목도 읽는다.",
		}
	}

	now := s.now()
	d := &derive{}

	// ★ 한 스냅숏으로 먼저 읽는다(View 머리말). 없는 항목은 store.ErrNotFound 를 단 채로 그대로 올라가 표준 not-found 가 된다.
	snap, serr := s.st.ItemSnapshot(ctx, in.Project, in.ItemID, showFamilyScope(in.SessionID))
	switch {
	case serr == nil:
		store.MarkItemRevisionChanges(snap.Revisions, snap.Item)
		v := board.ViewOf(snap.Item, snap.Claimed, snap.Rev, snap.Turn)
		res = ShowResult{Item: snap.Item, Revisions: snap.Revisions, Judgments: snap.Judgments, View: &v,
			Subproject: branchOfItem(snap.Item, snap.Branch), Family: familyOf(snap.Family, d)}
		if snap.Branch.Err != nil {
			d.fail(store.AxisSubproject, snap.Branch.Err)
		}
		res.Derived = d.result(now)
		return res, nil
	case errors.Is(serr, store.ErrNotFound):
		return res, serr
	}
	// 스냅숏을 못 읽었다 - 축마다 따로 읽는 길로 물러나 본문 · 이력은 내고, 쓰기용 표지는 안 낸다(못 읽은 축으로 고백한다).
	s.log.WarnContext(ctx, "항목 스냅숏을 못 읽었다 — 축마다 따로 읽고 표지는 안 낸다",
		"project", clip(in.Project, 64), "item", clip(in.ItemID, 64), "error", serr.Error())
	d.fail("view", serr)
	d.fail(store.AxisSubproject, serr) // 갈래는 스냅숏의 정의 · 명부로만 짓는다 - 축마다 따로 읽은 값으로 짓지 않는다
	d.fail(store.AxisFamily, serr)     // 가족도 스냅숏으로만 - 자식 셈과 목록이 다른 시점이면 n/m 과 목록이 어긋난다(가족 미확인)

	// ★ 항목 먼저다. 없는 항목은 여기서 store.ErrNotFound 를 단 채로 그대로 올라가
	//   표준 not-found 가 된다(errors.Is(err, store.ErrNotFound) 가 성립한다) — 이
	//   계층이 문구를 새로 지으면 좌표(NFItem + project/id)가 사라지고 404 처방표가
	//   무엇이 없었는지 말하지 못한다.
	it, err := s.st.GetItem(ctx, in.Project, in.ItemID)
	if err != nil {
		return res, err
	}
	res.Item = it

	// ★ 개정 이력. 실패해도 결과를 안 죽인다 — 항목 본문은 이미 참이다.
	if revs, rerr := s.st.ItemRevisions(ctx, in.Project, in.ItemID); rerr != nil {
		s.log.WarnContext(ctx, "개정 이력을 못 읽었다 — 항목 본문은 그대로 낸다",
			"project", clip(in.Project, 64), "item", clip(in.ItemID, 64), "error", rerr.Error())
		d.fail("revisions", rerr)
	} else {
		// 사슬의 마지막 칸은 **지금 값**이다(위에서 읽은 it). store 가 그 값을 또
		// 읽지 않게 여기서 넘긴다 — 두 벌을 두면 두 읽기 사이가 창이 된다.
		store.MarkItemRevisionChanges(revs, it)
		res.Revisions = revs
	}

	// ★ 걸린 판단. judgment_link 역방향이고, 이 한 줄이 이 표면의 존재 이유다.
	if js, jerr := s.st.JudgmentsForItem(ctx, in.Project, in.ItemID); jerr != nil {
		s.log.WarnContext(ctx, "걸린 판단을 못 읽었다 — 항목 본문은 그대로 낸다",
			"project", clip(in.Project, 64), "item", clip(in.ItemID, 64), "error", jerr.Error())
		d.fail("judgments", jerr)
	} else {
		res.Judgments = js
	}

	res.Derived = d.result(now)
	return res, nil
}

// showFamilyScope 는 show 의 가족 좌표(부모 · 자식의 프로젝트)에 거는 읽기 범위다: 요청 카드에 건 워크스페이스 관문(gateTarget - 같은
// 함수)을 그 좌표의 프로젝트에 스냅숏 안에서 다시 건다. 관문이 거절(RefusedError)하면 범위 밖이고(좌표 · 제목 · 상태를 안 싣는다), 그 밖의
// 오류는 판정을 못 한 것이라 가족 축의 실패가 된다. 관문을 돌아가는 길이 되지 않게 한다 - 명부에서 빠진 프로젝트의 카드는 직접 show
// 로 못 읽는데, 그 카드가 이 카드의 부모 · 자식이면 가족 줄로 읽힌다.
func showFamilyScope(sessionID string) store.FamilyScope {
	return func(ctx context.Context, r store.ScopeReader, project string) (bool, error) {
		return scopeVerdict(gateTarget(ctx, r, sessionID, project))
	}
}

// readScope 는 다른 카드의 좌표 · 제목 · 상태를 응답에 싣기 **전에**(직렬화 전) 거는 열람 범위다: 워크스페이스 관문의 세션 있는 갈래
// (gateSession - show 의 가족과 같은 관문)를 그 좌표의 프로젝트에 r(같은 스냅숏 · 같은 트랜잭션)에서 건다. showFamilyScope 와 달리
// 세션이 없거나 원장이 그 세션을 모르면 **범위 밖**이다 - 쓰기 관문의 「세션 없음은 통과」를 열람 확인으로 쓰지 않는다. 그 밖의 오류는
// 판정을 못 한 것이다(범위 안 · 밖 어느 쪽으로도 접지 않는다).
//
// 쓰는 자리: 부모 pick 거절의 열린 자식(pick.go). 다음 꼬리 줄(마지막 자식의 닫을 차례 · 같은 일의 갈래)과 보드 선점 칸도 이것을 쓴다.
func readScope(sessionID string) store.FamilyScope {
	return func(ctx context.Context, r store.ScopeReader, project string) (bool, error) {
		if strings.TrimSpace(sessionID) == "" {
			return false, nil
		}
		sess, err := r.GetSession(ctx, sessionID)
		if errors.Is(err, store.ErrNotFound) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		return scopeVerdict(gateSession(ctx, r, sess, project))
	}
}

// scopeVerdict 는 워크스페이스 관문의 답을 열람 범위로 옮긴다: 거절(RefusedError)은 범위 밖, nil 은 범위 안, 그 밖의 오류는 판정 실패다.
func scopeVerdict(err error) (bool, error) {
	var refused *RefusedError
	if errors.As(err, &refused) {
		return false, nil
	}
	return err == nil, err
}

// familyOf 는 스냅숏의 가족 축을 show 의 칸으로 옮긴다: 읽었으면 그 값, 못 읽었으면 nil 과 family 축의 파생 실패.
func familyOf(f store.FamilyRead, d *derive) *model.ItemFamily {
	if f.Err != nil {
		d.fail(store.AxisFamily, f.Err)
		return nil
	}
	fam := f.Family
	return &fam
}
