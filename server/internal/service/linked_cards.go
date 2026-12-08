package service

import (
	"cmp"

	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/store"
)

// 판단이 거는 카드 줄이다. 결정 기록(DecisionRow) · 판단 목록(JudgmentRow) · 진행 화면의 막힘 · 물음이 이 꼴 하나로 카드를 낸다 - 화면은
// cards 만 그린다(P.linkedCards).

// LinkedCard 는 판단 하나가 거는 카드다. Here 면 이 프로젝트의 카드이고 화면이 그 상세를 연다. Title 은 이 프로젝트 카드의 제목이다 - 빈
// 글이면 지워진 카드 · 부르는 쪽이 읽은 범위 밖 카드(진행 화면의 스냅숏 밖 카드)이고, 남의 프로젝트 카드는 늘 빈 글이다(남의 프로젝트 행은
// 읽지 않는다).
type LinkedCard struct {
	Project string `json:"project"`
	ID      string `json:"id"`
	Title   string `json:"title"`
	Here    bool   `json:"here"`
}

// LinkedCards 는 판단 링크 가운데 카드(item) 링크를 카드 줄로 옮긴다. 순수 함수다. 링크의 빈 프로젝트는 판단 자신의 프로젝트다
// (model.JudgmentLink.TargetProject). titles 는 부르는 쪽이 이미 읽은 이 프로젝트 항목 id → 제목이다(판단 목록은 store.JudgmentPage.Items,
// 진행 화면은 칸반 스냅숏 - snapshotTitles). 남의 프로젝트 카드는 titles 를 보지 않는다(같은 id 의 이 프로젝트 제목이 붙지 않게).
func LinkedCards(project string, links []model.JudgmentLink, titles map[string]string) []LinkedCard {
	out := []LinkedCard{}
	for _, l := range links {
		if l.TargetKind != "item" {
			continue
		}
		c := LinkedCard{Project: cmp.Or(l.TargetProject, project), ID: l.TargetID}
		if c.Here = c.Project == project; c.Here {
			c.Title = titles[l.TargetID]
		}
		out = append(out, c)
	}
	return out
}

// LinkedJudgment 는 판단 하나와 그것이 거는 카드 줄이다(LinkedCards). 건 카드가 없으면 [], 제목을 못 찾은 이 프로젝트 카드는 빈 제목이다.
type LinkedJudgment struct {
	model.Judgment
	Cards []LinkedCard `json:"cards"`
}

// linkJudgments 는 판단들에 건 카드를 붙인다. 순수 함수다(질의 없음 - titles 는 부르는 쪽이 이미 읽은 이 프로젝트 항목 id → 제목). 비어도
// [] 다(null 은 「못 읽음」 자리다).
func linkJudgments(project string, js []model.Judgment, titles map[string]string) []LinkedJudgment {
	out := make([]LinkedJudgment, 0, len(js))
	for _, j := range js {
		out = append(out, LinkedJudgment{Judgment: j, Cards: LinkedCards(project, j.Links, titles)})
	}
	return out
}

// snapshotTitles 는 스냅숏이 읽은 카드(열린 · 선점 · 닫힌 최근)의 id → 제목이다. 순수 함수다. 스냅숏은 한 프로젝트의 행만 읽는다. 「읽은 장」의
// 정의는 이 한 자리다(타임라인 · 대시보드의 boardReadSet 도 이것을 쓴다).
func snapshotTitles(snap store.BoardSnapshot) map[string]string {
	out := make(map[string]string, len(snap.Items)+len(snap.Closed))
	for _, list := range [][]model.Item{snap.Items, snap.Closed} {
		for _, it := range list {
			out[it.ID] = it.Title
		}
	}
	return out
}
