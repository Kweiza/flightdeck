package service

import (
	"context"
	"fmt"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/store"
)

// 기기 관측 올리기(PUT /api/v1/observations)의 서비스. 순서가 약속이다:
//
//  1. 인가: CanPutObservation 하나(끝점이 본문을 읽기 전에 같은 함수로 이미 거른다 - 여기는 다른 입구가 생겨도 지나는 자리다).
//  2. 꼴: judge.CheckObservation(잠금 밖, 순수).
//  3. 적재: Store.ObsTx(스키마 키 공유 → (기기, 프로젝트) 키 → 판 확인 → 프로젝트 행) 안 ObsTx.Load - 주체 재기 · 번호 판정 · 쓰기.
//  4. want: 커밋 뒤 ReadTx 로 재료를 읽고(judge.ObsWants) 짧은 ObsTx 로 발급을 적는다. 여기 실패는 적재를 되돌리지 않는다 - 200 에
//     want:null · want_unknown:true 다.
//
// 기기 · 세대는 토큰에서만 온다(본문에 기기 칸이 없다). 공유 정본(change_set 등)에는 아무것도 안 쓴다.

// CanPutObservation 은 이 주체가 관측을 올려도 되는가다. 순수 함수다. 계정에 묶인 기기 토큰(Authorization 머리)만 - 기기 · 세대가
// 그 토큰에서 오기 때문이다. 공용 토큰 · 무인증 · 화면 세션은 기기가 없다.
func CanPutObservation(p auth.Principal) SessionAuthz {
	if p.Kind == auth.KindDevice && p.AccountID != "" && p.MachineID != "" && p.DeviceToken != "" && p.Bearer {
		return SessionAuthz{OK: true, Reason: "계정에 묶인 기기 토큰이다"}
	}
	return SessionAuthz{Reason: fmt.Sprintf("관측은 기기의 것이다 - %s 주체는 기기 토큰이 아니다(계정 기기 토큰으로: fd login)",
		clip(string(p.Kind), 32))}
}

// ObsForbiddenError 는 CanPutObservation 의 거절이다(403 observation_forbidden). 본문을 읽기 전에 난다.
type ObsForbiddenError struct{ Reason string }

func (e *ObsForbiddenError) Error() string { return "관측 거절: " + e.Reason }

// ObsSeqReusedError 는 같은 세대 · 같은 seq 에 다른 본문이 이미 적힌 것이다(409 obs_seq_reused). 아무것도 안 썼다.
type ObsSeqReusedError struct{}

func (e *ObsSeqReusedError) Error() string { return "같은 seq 에 다른 관측이 이미 적혔다" }

// ObsTrace 는 관측 한 건의 계측 재료다(응답에 안 싣는다).
type ObsTrace struct {
	Result    string        // accepted · stale · unchanged
	SendDelay time.Duration // 기기가 보고한 송신 전 대기(age_ms)
	// AgeAtLoad 는 잠금을 받아 적재를 시작한 서버 시각 − 서버 기준 채집 시각(받은 시각 − age_ms)이다. 송신 전 대기 · 본문 읽기 · 잠금
	// 대기가 모두 든다. 적재를 시작하지 않았으면 0.
	AgeAtLoad   time.Duration
	Dropped     map[string]int
	WantUnknown bool
}

// PutObservation 은 관측 한 건을 적재하고 want 를 낸다. received 는 처리기에 들어온(본문을 읽기 전) 서비스 시각이다.
func (s *Service) PutObservation(ctx context.Context, req model.ObservationPut, received time.Time) (model.ObservationResult, ObsTrace, error) {
	var out model.ObservationResult
	var tr ObsTrace
	p := principalOf(ctx)
	if v := CanPutObservation(p); !v.OK {
		return out, tr, &ObsForbiddenError{Reason: v.Reason}
	}
	chk, err := judge.CheckObservation(req)
	if err != nil {
		return out, tr, err
	}
	tr.SendDelay = time.Duration(chk.AgeMS) * time.Millisecond
	in := store.Observation{
		Repo: store.ObsRepo{Seq: chk.Seq, BodySHA: chk.BodySHA, AgeMS: chk.AgeMS, DeviceAt: chk.DeviceAt, Trigger: chk.Trigger,
			Fingerprint: chk.Fingerprint, DefaultName: chk.DefaultName, DefaultLocalSHA: chk.DefaultLocalSHA,
			DefaultRemote: chk.DefaultRemote, DefaultRemoteSHA: chk.DefaultRemoteSHA, DefaultFetchedAt: chk.FetchedAt,
			DefaultTree: chk.DefaultTree, Unasked: chk.Unasked},
		Worktrees: chk.Worktrees, Answers: chk.Answers, ReceivedAt: received,
	}
	observed := judge.ObsObservedAt(received, chk.AgeMS)
	var loaded store.ObsLoaded
	err = s.st.ObsTx(ctx, p.MachineID, chk.Project, func(o *store.ObsTx) error {
		at := s.now() // 잠금을 받은 뒤의 지금이다
		tr.AgeAtLoad = at.Sub(observed)
		var err error
		loaded, err = o.Load(p, in, func() time.Time { return at })
		return err
	})
	if err != nil {
		return out, tr, err
	}
	tr.Dropped = loaded.Dropped
	switch loaded.Verdict.Kind {
	case judge.SeqConflict:
		return out, tr, &ObsSeqReusedError{}
	case judge.SeqStale:
		out.StaleSeq, tr.Result = true, "stale"
	case judge.SeqUnchanged:
		out.Accepted, out.Unchanged, tr.Result = true, true, "unchanged"
	default:
		out.Accepted, out.ObservedAt, tr.Result = true, &observed, "accepted"
	}
	want, next, err := s.obsWant(ctx, p, chk)
	if err != nil {
		s.log.WarnContext(ctx, "관측 want 를 못 지었다(적재는 됐다)", "project", clip(chk.Project, 64), "error", err.Error())
		out.WantUnknown, tr.WantUnknown, out.NextAfterS = true, true, model.ObsNextActiveS
		return out, tr, nil
	}
	out.Want, out.NextAfterS = want, next
	return out, tr, nil
}

// obsWant 는 커밋 뒤 want 를 짓고 발급을 적는다. 읽기 · 발급 어느 쪽이 실패해도(표가 없는 판 · 기한 · 토큰 갈림) 오류다 - 부르는 쪽이
// want_unknown 으로 접는다. 기한은 부르는 쪽 ctx 의 남은 몫이다.
func (s *Service) obsWant(ctx context.Context, p auth.Principal, chk judge.ObsChecked) (*model.ObsWantOut, int, error) {
	var src store.ObsWantSource
	if err := s.st.ReadTx(ctx, func(q store.Reader) error {
		var err error
		src, err = store.ObsWantSourceOf(ctx, q, chk.Project, p.MachineID)
		return err
	}); err != nil {
		return nil, 0, err
	}
	in := judge.ObsWantInput{Machine: p.MachineID, Answered: map[judge.ObsKey]bool{}, Unstored: chk.Unstored, Deps: src.Deps,
		Scopes: src.Scopes}
	var cands []judge.TipCand
	for _, r := range src.View.Repos {
		cands = append(cands, judge.TipCand{Machine: r.Machine, Name: r.DefaultName, LocalSHA: r.DefaultLocalSHA, Remote: r.DefaultRemote,
			RemoteSHA: r.DefaultRemoteSHA, FetchedAt: r.DefaultFetchedAt, Received: r.ReceivedAt})
	}
	var answers []judge.TipAnswer
	for _, a := range src.View.Answers {
		if a.Result != nil {
			answers = append(answers, judge.TipAnswer{Machine: a.Machine, Key: a.ObsKey, Result: *a.Result})
		}
		if a.Machine == p.MachineID {
			in.Answered[a.ObsKey] = true
		}
	}
	for _, w := range src.View.Worktrees {
		if w.Machine == p.MachineID && !w.IsMain && w.HeadSHA != nil {
			in.Heads = append(in.Heads, *w.HeadSHA)
		}
	}
	in.Tip = judge.PickDefaultTip(cands, answers)
	plan := judge.ObsWants(in)
	now := s.now()
	var issued bool
	if err := s.st.ObsTx(ctx, p.MachineID, chk.Project, func(o *store.ObsTx) error {
		var err error
		issued, err = o.IssueWants(p, plan.Keys, now, now.Add(model.ObsWantTTL))
		return err
	}); err != nil {
		return nil, 0, err
	}
	if !issued {
		return nil, 0, fmt.Errorf("관측 행의 세대가 이 토큰이 아니라 물음을 발급하지 않았다")
	}
	return &plan.Out, judge.ObsNextAfter(src.LiveSession), nil
}

// Now 는 서비스 시계의 지금이다 - 관측의 받은 시각(received_at)을 처리기 진입에서, 적재 · 발급과 같은 시계로 재는 자리다.
func (s *Service) Now() time.Time { return s.now() }
