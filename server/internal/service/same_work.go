package service

import (
	"context"
	"strings"

	"github.com/kweiza/flightdeck/internal/store"
)

// 같은 일의 갈래 **표지**의 재료(카드의 ClaimRefs)를 싣는 자리다. 표지는 judge.SameWorkNote 가 달고 겹침은 바꾸지 않는다 - 여기는 카드마다
// 지금 쥔 선점의 항목 · 부모 좌표(store.LiveClaimRefs)를 요청 세션의 열람 범위(readScope)로 걸러 붙이기만 한다.

// AxisSameWork 는 표지 재료를 못 읽었을 때의 파생 실패 축이다. 그때 표지만 빠지고 겹침은 그대로다.
const AxisSameWork = "same-work"

// 파생 실패 상세는 고정 문구다 - 질의 · 열람 판정 오류의 원문(좌표 · 내부 문장)을 응답에 싣지 않는다. 원문은 서버 기록에만 남긴다.
const (
	sameWorkUnreadDetail = "선점 좌표를 못 읽어 같은 일의 갈래 표지를 안 달았다 - 겹침은 그대로 센다"
	sameWorkScopeDetail  = "열람 범위를 못 재 일부 선점 좌표를 싣지 않았다 - 그 카드의 같은 일의 갈래 표지가 빠질 수 있다(겹침은 그대로)"
)

// attachClaimRefs 는 cards 마다 ClaimRefs 를 붙인다. reader 는 좌표를 볼 요청 세션이다 - 선점 하나의 항목 · 부모 좌표 가운데 하나라도
// 그 세션의 열람 범위 밖이거나 범위를 못 재면 그 선점은 싣지 않는다(범위 안 선점만 싣는다). 세션 없는 요청(웹 보드 등)은 열람 확인이
// 아니라 아무것도 묻지도 싣지도 않는다.
func (s *Service) attachClaimRefs(ctx context.Context, reader string, cards []SessionCard, d *derive) {
	if len(cards) == 0 || strings.TrimSpace(reader) == "" {
		return
	}
	s.attachClaimRefsIn(ctx, reader, readScope(reader), cards, d)
}

// attachClaimRefsIn 은 attachClaimRefs 의 몸체다 - 열람 판정(scope)을 받는다(시험이 판정 실패 갈래를 세울 수 있게).
func (s *Service) attachClaimRefsIn(ctx context.Context, reader string, scope store.FamilyScope, cards []SessionCard, d *derive) {
	ids := make([]string, 0, len(cards))
	for _, c := range cards {
		ids = append(ids, c.View.Session.ID)
	}
	refs, err := s.st.LiveClaimRefs(ctx, ids)
	if err != nil {
		s.log.WarnContext(ctx, "같은 일의 갈래: 선점 좌표를 못 읽었다 - 표지 없이 낸다",
			"session_id", clip(reader, 64), "error", err.Error())
		d.note(AxisSameWork, sameWorkUnreadDetail)
		return
	}
	verdict := map[string]bool{}
	scopeFailed := false
	visible := func(project string) bool {
		if v, ok := verdict[project]; ok {
			return v
		}
		v, err := scope(ctx, s.st, project)
		if err != nil {
			s.log.WarnContext(ctx, "같은 일의 갈래: 열람 범위를 못 쟀다 - 그 좌표는 싣지 않는다",
				"session_id", clip(reader, 64), "project", clip(project, 64), "error", err.Error())
			scopeFailed, v = true, false
		}
		verdict[project] = v
		return v
	}
	for i := range cards {
		for _, c := range refs[cards[i].View.Session.ID] {
			if visible(c.Item.Project) && (c.Parent == nil || visible(c.Parent.Project)) {
				cards[i].ClaimRefs = append(cards[i].ClaimRefs, c)
			}
		}
	}
	if scopeFailed {
		d.note(AxisSameWork, sameWorkScopeDetail)
	}
}
