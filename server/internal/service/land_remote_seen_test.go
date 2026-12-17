package service

import (
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/store"
	"github.com/kweiza/flightdeck/internal/store/storetest/freshstore"
)

// laneUnseen 은 보드 레인 절의 원격 랜딩 못 봄이다.
func laneUnseen(t *testing.T, s *Service) []LandUnseen {
	t.Helper()
	v, err := s.Board(ctx(), "p", BoardOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if v.Lane == nil {
		t.Fatal("보드가 레인을 안 읽었다")
	}
	return v.Lane.Unseen
}

// remoteObs 는 기본 브랜치 원격 끝이 remote 인 관측 본문이다(받은 때 = 시계 지금, fetched_at 도 그때).
func remoteObs(seq int, at time.Time, remote string) map[string]any {
	stamp := at.UTC().Format(time.RFC3339Nano)
	return map[string]any{"project": "p", "repo_fingerprint": []string{shSHA(1)}, "seq": seq, "observed_at": stamp, "age_ms": 0,
		"trigger": "agent:tick", "worktrees": []map[string]any{},
		"default_branch": map[string]any{"name": "main", "local_sha": remote, "remote": "origin", "remote_sha": remote, "fetched_at": stamp}}
}

// 설계 4.11 4단계: fd land --push 의 ok 보고(원격 랜딩 한 줄)는 관측이 원격 끝에서 그 sha 를 볼 때까지 보드 레인 절에 「못 봄」으로 남는다.
// 관측이 없으면 관측 없음, 보고 뒤 원격 끝이 다른 값이면 조상 답 대기(그 sha 를 끝에 대해 묻는 want 가 나간다), 원격 끝이 그 sha 면 사라진다.
// 로컬 절차의 ok(사유 없음 · 손으로 친 사유)는 대상이 아니다.
func TestRemoteLandingUnseenUntilObservedOnRemote(t *testing.T) {
	st, _ := freshstore.OpenOn(t, freshstore.Postgres, nil)
	clk := &shadowClock{}
	// 줄 행의 닫힌 때(left_at)는 원장 시계(벽시계)가 찍는다 - 서비스 시계를 벽시계에서 시작해 「보고 뒤 관측」을 민다.
	clk.at.Store(time.Now().UnixNano())
	s := New(st, nil, WithClock(clk.now))
	repo := newRepo(t)
	local := openSession(t, s, "p", repo, repo, "cc-0", "로컬").Session.ID
	remote := openSession(t, s, "p", repo, repo, "cc-1", "원격").Session.ID
	land := func(sid, detail string) {
		t.Helper()
		if r, err := s.Land(ctx(), LandInput{Project: "p", SessionID: sid}); err != nil || r.State != "turn" {
			t.Fatalf("land: %+v %v", r, err)
		}
		if _, err := s.LandReport(ctx(), LandReportInput{Project: "p", SessionID: sid, Kind: model.LandingLeftOK, Detail: detail}); err != nil {
			t.Fatal(err)
		}
	}
	land(local, "")
	landed := shSHA(2)
	land(remote, judge.LandPushDetail(judge.LandPushReport{Tip: "origin/main", SHA: landed, Confirmed: true}))

	us := laneUnseen(t, s)
	if len(us) != 1 || us[0].SessionID != remote || us[0].SHA != landed || us[0].State != judge.LandUnseenNoObs || !us[0].ClientConfirmed ||
		us[0].Observed != "" {
		t.Fatalf("관측 없음의 못 봄 = %+v", us)
	}

	dev := accountDevice(t, st, "m1", store.OwnerAccountID, auth.RoleAdmin) // 마운트 주인 길(소유자 계정의 첫 기기)
	clk.step(time.Minute)
	res := putObservationDoc(t, s, dev, remoteObs(1, clk.now(), shSHA(3)))
	us = laneUnseen(t, s)
	if len(us) != 1 || us[0].State != judge.LandUnseenPending || us[0].Observed != "origin/main" || us[0].ObservedSHA != shSHA(3) {
		t.Fatalf("보고 뒤 다른 원격 끝의 못 봄 = %+v", us)
	}
	asked := false
	for _, a := range res.Want.Ancestry {
		asked = asked || (a.SHA == landed && a.TipSHA == shSHA(3))
	}
	if !asked {
		t.Fatalf("보고한 sha 를 원격 끝에 대해 묻지 않았다: %+v", res.Want.Ancestry)
	}

	clk.step(time.Minute)
	putObservationDoc(t, s, dev, remoteObs(2, clk.now(), landed))
	if us = laneUnseen(t, s); len(us) != 0 {
		t.Fatalf("원격 끝이 그 sha 인데 못 봄이 남았다: %+v", us)
	}

	// 기한(store.RemoteLandingWindow)이 지난 보고는 다시 재지 않는다 - 원격 끝이 다시 달라져도 못 봄으로 안 돌아온다.
	clk.step(store.RemoteLandingWindow)
	putObservationDoc(t, s, dev, remoteObs(3, clk.now(), shSHA(4)))
	if us = laneUnseen(t, s); len(us) != 0 {
		t.Fatalf("기한 지난 보고가 다시 떴다: %+v", us)
	}
}

// 끝은 want 와 보드가 같은 한 규칙(store.ObsProjectTip - 소유자 계정 기기 · 계정 없는 옛 머신의 관측)으로 고른다: 소유자 밖 계정 기기가 원격 끝을 보고한 sha 로
// 실어도 「봤다」가 되지 않고(관측 없음 그대로), 그 기기의 want 는 프로젝트 끝에 대한 물음(보고 sha 포함)을 받지 않는다.
func TestRemoteLandingIgnoresNonOwnerDeviceTip(t *testing.T) {
	st, _ := freshstore.OpenOn(t, freshstore.Postgres, nil)
	clk := &shadowClock{}
	clk.at.Store(time.Now().UnixNano())
	s := New(st, nil, WithClock(clk.now))
	repo := newRepo(t)
	sid := openSession(t, s, "p", repo, repo, "cc-1", "원격").Session.ID
	if r, err := s.Land(ctx(), LandInput{Project: "p", SessionID: sid}); err != nil || r.State != "turn" {
		t.Fatalf("land: %+v %v", r, err)
	}
	landed := shSHA(2)
	if _, err := s.LandReport(ctx(), LandReportInput{Project: "p", SessionID: sid, Kind: model.LandingLeftOK,
		Detail: judge.LandPushDetail(judge.LandPushReport{Tip: "origin/main", SHA: landed, Confirmed: true})}); err != nil {
		t.Fatal(err)
	}
	accountDevice(t, st, "m1", store.OwnerAccountID, auth.RoleAdmin) // 소유자 계정의 마운트 기기 - 관측은 안 싣는다
	if err := st.UpsertMachine(ctx(), model.Machine{ID: "m9", Hostname: "other"}); err != nil {
		t.Fatal(err)
	}
	other := accountDevice(t, st, "m9", "kim", auth.RoleMember)
	clk.step(time.Minute)
	res := putObservationDoc(t, s, other, remoteObs(1, clk.now(), landed))
	if us := laneUnseen(t, s); len(us) != 1 || us[0].State != judge.LandUnseenNoObs {
		t.Fatalf("소유자 밖 기기의 원격 끝이 못 봄을 바꿨다: %+v", us)
	}
	if len(res.Want.Ancestry) != 0 || len(res.Want.Files) != 0 {
		t.Fatalf("소유자 밖 기기가 프로젝트 끝에 대한 물음을 받았다: %+v", res.Want)
	}
}
