package service

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/store"
)

// 관측 그림자 읽기(설계 「관측 그림자」 - 읽는 도구). 원장의 배치 줄을 한 읽기 Tx 에서 흘려 읽어(store.ObsShadowRead) 중복을 지우며
// 합산하고(judge.ShadowAgg) 기준을 판정한다. 쓰지 않는다. 인가(CanReadObsShadow)는 부르는 쪽(api 처리기의 첫 문장)이 한다.

// ObsShadowQuery 는 읽기 하나의 질의다. Days 0 은 기본(7), Until 영값은 지금이다.
type ObsShadowQuery struct {
	Project string
	Days    int
	Until   time.Time
}

// ErrObsShadowQuery 는 질의 꼴이 틀린 것이다(400).
var ErrObsShadowQuery = errors.New("관측 그림자 질의가 틀렸다")

// obsShadowLinesMax 는 읽는 줄 상한이다(시험이 줄인다).
var obsShadowLinesMax = judge.ShadowReadLinesMax

// ObsShadowSummary 는 프로젝트 하나의 창 안 그림자 합산 · 판정이다.
func (s *Service) ObsShadowSummary(ctx context.Context, q ObsShadowQuery) (judge.ShadowSummary, error) {
	if q.Project == "" {
		return judge.ShadowSummary{}, errors.Join(ErrObsShadowQuery, errors.New("project 가 비었다"))
	}
	from, until, err := judge.ShadowReadWindow(q.Days, q.Until, s.now())
	if err != nil {
		return judge.ShadowSummary{}, errors.Join(ErrObsShadowQuery, err)
	}
	days := q.Days
	if days == 0 {
		days = judge.ShadowReadDaysDefault
	}
	agg := judge.NewShadowAgg(q.Project)
	rec, truncated, err := s.st.ObsShadowRead(ctx, q.Project, from, until, obsShadowLinesMax, judge.ShadowReadRecentMax, agg.Add)
	if err != nil {
		return judge.ShadowSummary{}, err
	}
	// 최근 불일치는 지금 판(judge.ShadowVersion)만 싣는다 - 합산이 다른 판 줄을 빼듯(OtherV), 배포 직후 옛 판의 사례를 지금 판의 사례로 읽지
	// 않게. 원장의 최근 몇 건(ShadowReadRecentMax)을 읽은 뒤 거르므로 옛 판이 섞인 동안은 그보다 적게 실린다.
	recent := make([]judge.ShadowRecent, 0, len(rec))
	for _, r := range rec {
		var d judge.ShadowDisagree
		if json.Unmarshal([]byte(r.Payload), &d) != nil || d.ShadowV != judge.ShadowVersion {
			continue
		}
		recent = append(recent, judge.ShadowRecent{At: r.At, ShadowDisagree: d})
	}
	return agg.Finish(from, until, days, s.shadow != nil, truncated, store.LockWaitBuckets[:], recent), nil
}
