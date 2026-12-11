package service

import (
	"context"
	"slices"
	"time"

	"github.com/kweiza/flightdeck/internal/board"
	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/store"
)

// 계정 사다리 - 받는 계정마다의 받는 세션 사다리를 읽는 한 벌(4.12.6 「두 벌이 없다」). 원장 초인종의 계획기(Planner.material → deviceLadder)와
// 보드의 「알림이 갈 칸」(카드 상세 - cardRoute) · 조정 세션 줄(진행 화면 · 칸반 갈래 머리 - kanbanCoordinators)이 이 함수 하나(accountLadders)를
// 지난다. 화면이 보인 세션과 계획기가 실제로 고르는 세션이 같은 재료 · 같은 판정(judge.DoorbellLadder)에서 나온다.
//
// ★ 받는 계정마다 따로 잰다. 모든 계정의 후보를 합쳐 첫 칸 하나를 고르면 A 계정의 ① 이 B 계정의 ③ 을 가린다 - 알림은 받는 계정마다 사다리를
//   탄다(4.8.1). 받는 계정은 쓸 때와 같은 규칙(judge.NotifyRecipients)과 같은 재료 읽기(store.CardRecipientsIn · LaunchedCoordinatorsIn)로 정한다.
// ★ 후보는 받는 계정 기기의 살아 있는 세션 관측뿐이다(store.DeviceCandidatesIn - fd agent 가 맡긴 목록, 120초 생존). 띄운 자리 · attended 도 그
//   관측의 값이다 - 세션 행의 옛 값(옛 받는 곳 적기가 쓰던 칸)으로 메우지 않는다.
// ★ 한 스냅숏: (부르는 쪽의 카드 재료 · 받는 계정) → 계정마다 기기 세션 후보 → 갈래 재료(저장점 안 - doorbellBranches). PG 는 실패한 질의
//   뒤의 문장을 모두 거절하므로, 갈래 재료의 실패를 사다리 안(① · ⑤ 만, degraded)에 가두려면 저장점이어야 한다 - 계획기는 이 뒤에 같은
//   트랜잭션으로 시도를 쓴다.

// ladderBase 는 계정 사다리의 공통 재료다: In 은 갈래 재료까지 채운 입력(후보 없음 - 계정 몫은 accountLadder), Ask 는 지금 새로 맡길 일의
// 받는 계정 재료(askRecipients)다. 둘은 따로 안다 - 루트 갈래 재료만 못 읽으면 In 은 갈래를 모르고(degraded) Ask 는 안다(doorbellBranches).
type ladderBase struct {
	In  judge.LadderInput
	Ask askScope
}

// askScope 는 ask 의 받는 계정 재료다: 이 프로젝트(P)의 갈래 색인과 그것을 읽었는지. 쓰기의 askMaterial 이 읽는 몫(P 의 갈래 재료 하나)과
// 같다 - 못 읽었으면(Known 거짓) 쓰기처럼 프로젝트 줄로 간다.
type askScope struct {
	Known bool
	Scope judge.SubprojectScope
}

// accountLadder 는 받는 계정 하나의 사다리 재료다: 갈래 재료까지 채운 입력(In - 후보는 그 계정의 것)과 그 후보(Cands - 기기 세션 관측).
type accountLadder struct {
	Account string
	In      judge.LadderInput
	Cands   []store.DeviceCandidate
}

// accountLadders 는 읽는 면 r 에서 카드(card · 그 세션 열쇠 keys - 프로젝트 몫이면 빈 카드)의 받는 계정 accounts 마다 사다리 재료를 읽는다(지금
// now - 생존 창의 기준). 반환의 base 는 공통 재료(ladderBase - 갈래 재료까지 채운 입력 · ask 받는 계정 재료)이고, 계정 몫은 accounts 순서 그대로다. 후보 범위 · 물은 세션
// 제한은 card.Asked 를 따른다(ladderScopeOf · ladderInputOf - 계획기는 그 알림의 제한을, 화면은 카드의 지금 제한을 싣는다). 후보가 상한을
// 넘으면 오류다(자르지 않는다 - store.DoorbellCandidatesOverflowError).
func (s *Service) accountLadders(ctx context.Context, r store.Reader, project string, card store.DoorbellCard, keys []judge.CardSession,
	accounts []string, now time.Time) (ladderBase, []accountLadder, error) {
	base := ladderBase{In: ladderInputOf(project, card, keys)}
	sc := ladderScopeOf(project, card, keys)
	q := store.DeviceCandidateQuery{Project: sc.Project, Sessions: sc.Sessions, Now: now}
	for _, k := range sc.Keys {
		if k.CC != "" {
			q.Pairs = append(q.Pairs, store.MachineCC{Machine: k.Machine, CC: k.CC})
		}
	}
	per := make([]accountLadder, 0, len(accounts))
	for _, a := range accounts {
		q.Account = a
		cands, err := store.DeviceCandidatesIn(ctx, r, q)
		if err != nil {
			return base, nil, err
		}
		per = append(per, accountLadder{Account: a, Cands: cands})
	}
	ask, err := s.doorbellBranches(ctx, r, card, &base.In)
	if err != nil {
		return base, nil, err
	}
	base.Ask = ask
	for i := range per {
		per[i].In = base.In
		per[i].In.Candidates = deviceLadderCandidates(per[i].Cands)
	}
	return base, per, nil
}

// deviceLadderCandidates 는 기기 세션 후보를 사다리 입력으로 옮긴다. attended · launch_rel 은 그 기기가 관측해 맡긴 값이다(nil 이면 모른다 -
// 모르는 띄운 자리는 ② · ③ · ④ 에 안 선다).
func deviceLadderCandidates(cands []store.DeviceCandidate) []judge.LadderCandidate {
	out := make([]judge.LadderCandidate, 0, len(cands))
	for _, c := range cands {
		out = append(out, judge.LadderCandidate{Session: judge.RungSession{SessionID: c.Session.ID, CCSessionID: c.Session.CCSessionID},
			Project: c.Session.Project, Machine: c.Session.MachineID, CC: c.Session.CCSessionID, Harness: c.Session.Harness,
			Attended: c.Obs.Attended, LaunchRel: c.Obs.LaunchRel})
	}
	return out
}

// launchedAccounts 는 띄움 기록 가운데 받는 계정을 세울 조정 세션 띄움(judge.LaunchedCoordinator)의 계정들이다(정렬 · 겹침 없음). ask 의
// 받는 계정은 어느 줄(서브 프로젝트 · 프로젝트)이든 이 안이다 - 갈래 재료를 읽기 전에 후보를 읽을 계정의 합이다.
func launchedAccounts(launched []judge.LaunchedSession) []string {
	var out []string
	for _, l := range launched {
		if l.Account != "" && judge.LaunchedCoordinator(l.Harness, l.Attended) {
			out = append(out, l.Account)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// askRecipients 는 갈래 ref(nil 이면 프로젝트 몫)에 지금 새로 맡길 일(ask)이 받을 계정과 그 줄이다 - 쓰기의 askMaterial 과 같은 재료 · 같은
// 규칙: P 의 갈래 재료를 읽었고(ask.Known - 루트 재료와 따로다) 서브 프로젝트 갈래면 그 이름, 아니면 프로젝트 줄. 만든 계정 갈래는 화면에
// 없다(보는 사람이 곧 만든 사람이 된다).
func askRecipients(ask askScope, ref *judge.BranchRef, launched []judge.LaunchedSession) (string, []string) {
	sub := ""
	if ask.Known && ref != nil && ref.Kind == judge.BranchSubproject {
		sub = ref.Name
	}
	return judge.NotifyRecipients(judge.NotifyInput{Kind: judge.NotifyAsk, Sub: sub, Scope: ask.Scope, Launched: launched})
}

// coordLine 은 받는 계정 accounts(줄 rule)마다의 첫 칸으로 조정 세션 줄 하나를 짓는다. 순수 함수다. per 는 계정 사다리(accountLadders)이고
// adjust 가 있으면 계정마다 입력을 그것으로 바꾼다(칸반 갈래 머리 - branchLadder). 결과에 소켓은 없다(세션 id · 프로젝트 · 기기가 관측한 띄운
// 자리만 - 세션 사실은 부르는 쪽이 세션 칸에서 채운다).
//
// ★ 셋을 가른다: 받는 계정 없음(Accounts 빈 배열 · Rule 빈 글 - 알림 행이 안 생긴다), 계정은 있는데 살아 있는 후보 없음(그 계정 Rung 0 - 전달
// 대기), 조회 실패(줄 nil - 부르는 쪽의 실패 한 줄). 갈래 재료를 못 읽었으면 Degraded 다(② · ③ · ④ 를 판정하지 않았다).
func coordLine(rule string, accounts []string, known bool, per []accountLadder, adjust func(judge.LadderInput) judge.LadderInput) *ProgressCoordinator {
	out := &ProgressCoordinator{Rule: rule, Degraded: !known, Accounts: []ProgressCoordAccount{}}
	for _, a := range accounts {
		i := slices.IndexFunc(per, func(l accountLadder) bool { return l.Account == a })
		if i < 0 {
			continue // 부르는 쪽이 읽은 계정 밖이다 - 일어나지 않는다(읽은 계정의 합에서 고른다)
		}
		in := per[i].In
		if adjust != nil {
			in = adjust(in)
		}
		line := ProgressCoordAccount{AccountID: a, Sessions: []ProgressCoordSession{}}
		if rungs := judge.DoorbellLadder(in); len(rungs) > 0 {
			line.Rung, line.Name, line.Subproject = rungs[0].Rung, rungs[0].Name, rungs[0].Subproject
			for _, rs := range rungs[0].Sessions {
				row := ProgressCoordSession{ProgressSessionFacts: board.ProgressSessionFacts{ID: rs.SessionID}}
				if j := slices.IndexFunc(in.Candidates, func(c judge.LadderCandidate) bool { return c.Session.SessionID == rs.SessionID }); j >= 0 {
					row.Project, row.LaunchRel = in.Candidates[j].Project, in.Candidates[j].LaunchRel
				}
				line.Sessions = append(line.Sessions, row)
			}
		}
		out.Accounts = append(out.Accounts, line)
	}
	return out
}

// sessionIDs 는 줄의 모든 계정 첫 칸 세션 id 들이다(nil 이면 없다).
func (c *ProgressCoordinator) sessionIDs() []string {
	if c == nil {
		return nil
	}
	var ids []string
	for _, a := range c.Accounts {
		for _, x := range a.Sessions {
			ids = append(ids, x.ID)
		}
	}
	return ids
}
