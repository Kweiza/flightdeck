package service

import (
	"context"
	"time"

	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/store"
)

// 원격 랜딩 확인(설계 4.11 「머신 사이 랜딩」 4단계)의 읽기 몫. 판정은 judge.LandRemoteSeen 이 하고, 여기서는 랜딩 이력(ok 로 닫힌 줄 행)과
// 관측(끝 후보 · 조상 답)을 한 읽기 Tx 에서 읽어 넘긴다. 보드 레인 절(LaneView.Unseen)이 그 결과를 싣는다.

// LandUnseen 은 ok 로 보고했으나 관측으로는 원격에서 아직 못 본 원격 랜딩 한 건이다.
type LandUnseen struct {
	RowID      int64     `json:"row_id"`
	SessionID  string    `json:"session_id"`
	Tip        string    `json:"tip"` // 보고한 원격 끝(origin/main 꼴)
	SHA        string    `json:"sha"` // 보고한 push sha
	ReportedAt time.Time `json:"reported_at"`
	// ClientConfirmed 는 클라이언트의 ls-remote 가 원격에서 봤다고 했나다(자기 보고 - 서버 판정과 따로 싣는다).
	ClientConfirmed bool   `json:"client_confirmed"`
	State           string `json:"state"` // judge.LandUnseen* 하나
	// Observed 는 관측으로 고른 끝(origin/main 꼴)과 그 sha, ObservedAt 은 그 끝을 읽은 때(서버 시계)다. 끝 관측이 없으면 빈다.
	Observed    string     `json:"observed,omitempty"`
	ObservedSHA string     `json:"observed_sha,omitempty"`
	ObservedAt  *time.Time `json:"observed_at,omitempty"`
}

// remoteLandingsUnseen 은 프로젝트 proj 의 최근 원격 랜딩 보고 가운데 관측으로 원격에서 아직 못 본 것이다(늦은 보고 먼저). 원격 랜딩 보고가
// 없으면 관측을 안 읽는다.
//
// ★ 끝은 want 발급과 같은 한 규칙(store.ObsProjectTip - 소유자 계정 기기 · 계정 없는 옛 머신의 관측)으로 고른다. 그래서 여기서 「봤다」인 보고를 want 가
// 다시 묻지 않고, 소유자 밖 계정 기기가 remote_sha 를 꾸며 「봤다」를 만들거나 지우지 못한다.
func (s *Service) remoteLandingsUnseen(ctx context.Context, proj model.Project) ([]LandUnseen, error) {
	now := s.now()
	var lands []store.RemoteLanding
	var tip store.ObsTip
	err := s.st.ReadTx(ctx, func(q store.Reader) error {
		var err error
		if lands, err = store.RecentRemoteLandings(ctx, q, proj.ID, now); err != nil || len(lands) == 0 {
			return err
		}
		extra := make([]string, 0, len(lands))
		for _, l := range lands {
			extra = append(extra, l.Report.SHA)
		}
		tip, err = store.ObsProjectTip(ctx, q, proj.ID, extra)
		return err
	})
	if err != nil || len(lands) == 0 {
		return nil, err
	}
	return landUnseenOf(lands, tip.Pick, tip.Answers), nil
}

// landUnseenOf 는 원격 랜딩 보고마다 판정해(judge.LandRemoteSeen) 못 본 것만 낸다. 순수 함수다. 순서는 lands 그대로다.
func landUnseenOf(lands []store.RemoteLanding, tip judge.TipPick, answers []judge.TipAnswer) []LandUnseen {
	var out []LandUnseen
	for _, l := range lands {
		at := *l.Row.LeftAt
		st := judge.LandRemoteSeen(l.Report, at, tip, answers)
		if st == judge.LandSeen {
			continue
		}
		u := LandUnseen{RowID: l.Row.ID, SessionID: l.Row.SessionID, Tip: l.Report.Tip, SHA: l.Report.SHA, ReportedAt: at,
			ClientConfirmed: l.Report.Confirmed, State: st}
		if tip.Status != judge.TipNone && tip.From == judge.TipFromRemote {
			ot := tip.At
			u.Observed, u.ObservedSHA, u.ObservedAt = tip.Label(), tip.SHA, &ot
		}
		out = append(out, u)
	}
	return out
}
