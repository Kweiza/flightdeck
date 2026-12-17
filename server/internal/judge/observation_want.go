package judge

import (
	"cmp"
	"slices"
	"time"

	"github.com/kweiza/flightdeck/internal/model"
)

// 관측 응답의 want(서버가 그 기기에 묻는 것)와 기본 브랜치 끝 고르기. 둘 다 순수 함수다 - 재료는 store 의 obsWantRead 가 발급과 같은 ObsTx
// 안에서 읽는다.

// 끝 고르기의 결과 상태.
const (
	TipOK       = "ok"       // 후보가 한 값이거나, 한 값이 나머지 모두의 자손이다
	TipDiverged = "diverged" // 두 후보가 두 방향 모두 not-ancestor 다
	TipUnknown  = "unknown"  // 판단할 답이 모자라거나 엇갈린다 - Ask 를 묻는다
	TipNone     = "none"     // 후보가 없다
)

// 끝의 출처.
const (
	TipFromRemote = "remote"
	TipFromLocal  = "local"
)

// TipCand 는 기기 하나의 기본 브랜치 보고다(지금 자격의 관측 행). FetchedAt 은 기기 시계의 글이다 - Observed(서버 기준 채집 시각 = 받은 시각 −
// age_ms)와 DeviceAt(같은 채집의 기기 시계 시각)의 차로 서버 시계에 옮겨 순위를 잰다. DeviceAt 이 영값이면 옮기지 않는다.
type TipCand struct {
	Machine, Name                          string
	LocalSHA, Remote, RemoteSHA, FetchedAt *string
	Received, Observed, DeviceAt           time.Time
}

// serverClock 은 기기 시계의 시각 t 를 이 관측의 시계 차(서버 기준 채집 시각 − 기기 채집 시각)만큼 옮긴다.
func (c TipCand) serverClock(t time.Time) time.Time {
	if c.DeviceAt.IsZero() || c.Observed.IsZero() {
		return t
	}
	return t.Add(c.Observed.Sub(c.DeviceAt))
}

// TipAnswer 는 기기 하나의 조상 답이다(Key.Kind 는 ancestry).
type TipAnswer struct {
	Machine string
	Key     ObsKey
	Result  string
}

// TipPick 은 끝 고르기의 결과다. SHA 는 status 가 none 이 아니면 늘 찬다(갈렸거나 모르면 가장 늦은 후보의 값 - 잠정이다). At 은 고른 SHA 를
// 보고한 가장 늦은 시각(서버 시계)이다. Machines 는 비교한 무리의 기기, Ask 는 그 무리에 물을 조상 쌍(unknown 일 때만, 상한 없음 - 이 기기가
// 이미 답한 것을 거른 **뒤에** ObsWants 가 자리 상한을 건다)이다. Seen 은 고른 SHA 를 실은 관측 가운데 가장 늦은 채집 시각(서버 기준 -
// TipCand.Observed)이다 - At(그 값으로 바뀐 때)과 달리 「언제 그 끝을 읽었나」다(원격 랜딩 확인이 보고 뒤 관측인가를 이것으로 잰다).
type TipPick struct {
	SHA, Name, Remote, From, Status string
	At, Seen                        time.Time
	Machines                        []string
	Ask                             []ObsKey
}

// Label 은 끝의 사람 표지다(origin/main 꼴, 로컬이면 이름만).
func (p TipPick) Label() string {
	if p.Remote != "" {
		return p.Remote + "/" + p.Name
	}
	return p.Name
}

type tipPoint struct {
	machine, name, remote, sha string
	at, obs                    time.Time
}

// PickDefaultTip 은 기본 브랜치 끝을 고른다. 순수 함수다. 규칙(결정적):
//  1. 원격 후보 = remote · remote_sha · fetched_at 이 다 차고 fetched_at 을 읽을 수 있는 보고. 원격 후보가 **하나도 없을 때만** 로컬
//     후보(local_sha, 시각은 받은 시각)로 내린다 - 오늘의 로컬 끝과 어제 받은 원격 끝을 한 순위에 섞지 않는다.
//  2. fetched_at 은 그 관측의 시계 차로 서버 시계에 옮긴 뒤(TipCand.serverClock) 미래(받은 시각보다 늦다)면 받은 시각으로 묶는다 - 시계가
//     빠르거나 느린 기기가 순위를 쥐거나 잃지 않는다.
//  3. 후보 순서 = 시각 늦은 순, 동률은 sha · 기기 사전순. 맨 앞 후보의 (이름, 원격)과 같은 것끼리만 비교한다(같은 저장소의 기본 ref).
//  4. 값이 하나면 ok. 여럿이면 그 무리 기기들의 답으로: 한 값이 나머지 모두의 자손이면 ok(그 값, 순위 순서로 처음 것). 아니면 후보마다
//     「공통 자손일 수 있나」를 잰다 - 다른 후보 하나라도 그 값의 조상이 아니라고(not-ancestor) 답했으면 그 값은 아니다. 어느 값도 될 수
//     없으면 diverged, 하나라도 남으면 unknown 이고 남은 값마다 답이 없는 방향(다른 후보 → 그 값)을 묻는다(열쇠 순). 셋 이상에서 A · B 가
//     서로 조상이 아니어도 C 가 둘을 합친 커밋일 수 있다 - 그래서 두 값의 양방향 부정만으로 diverged 를 확정하지 않는다. 한 방향에
//     기기들의 답이 엇갈리면 그 방향은 모름이다(다시 묻지 않는다).
func PickDefaultTip(cands []TipCand, answers []TipAnswer) TipPick {
	out, pts := pickDefaultTip(cands, answers)
	for _, p := range pts {
		if out.Status != TipNone && p.sha == out.SHA && p.name == out.Name && p.remote == out.Remote && p.obs.After(out.Seen) {
			out.Seen = p.obs
		}
	}
	return out
}

// pickDefaultTip 은 PickDefaultTip 의 본체다 - 고른 끝과 순위에 든 점들(Seen 재료)을 낸다.
func pickDefaultTip(cands []TipCand, answers []TipAnswer) (TipPick, []tipPoint) {
	var remote, local []tipPoint
	for _, c := range cands {
		if c.Remote != nil && c.RemoteSHA != nil && c.FetchedAt != nil && ObsIsSHA(*c.RemoteSHA) {
			if t, err := time.Parse(time.RFC3339Nano, *c.FetchedAt); err == nil {
				t = c.serverClock(t)
				if t.After(c.Received) {
					t = c.Received
				}
				remote = append(remote, tipPoint{c.Machine, c.Name, *c.Remote, *c.RemoteSHA, t, c.Observed})
			}
		}
		if c.LocalSHA != nil && ObsIsSHA(*c.LocalSHA) {
			local = append(local, tipPoint{c.Machine, c.Name, "", *c.LocalSHA, c.Received, c.Observed})
		}
	}
	pts, from := remote, TipFromRemote
	if len(pts) == 0 {
		pts, from = local, TipFromLocal
	}
	if len(pts) == 0 {
		return TipPick{Status: TipNone}, nil
	}
	slices.SortFunc(pts, func(a, b tipPoint) int {
		return cmp.Or(b.at.Compare(a.at), cmp.Compare(a.sha, b.sha), cmp.Compare(a.machine, b.machine))
	})
	lead := pts[0]
	out := TipPick{SHA: lead.sha, Name: lead.name, Remote: lead.remote, From: from, At: lead.at, Status: TipOK}
	var shas []string
	latest := map[string]time.Time{} // sha 마다 가장 늦은 보고 시각(순위 순서라 처음 본 것)
	for _, p := range pts {
		if p.name != lead.name || p.remote != lead.remote {
			continue
		}
		if !slices.Contains(out.Machines, p.machine) {
			out.Machines = append(out.Machines, p.machine)
		}
		if !slices.Contains(shas, p.sha) {
			shas = append(shas, p.sha)
			latest[p.sha] = p.at
		}
	}
	slices.Sort(out.Machines)
	if len(shas) == 1 {
		return out, pts
	}
	rel := tipRelations(out.Machines, answers)
	for _, d := range shas { // 순위 순서 - 둘이 자손이라 답해도(거짓 답) 앞 후보가 이긴다
		all := true
		for _, s := range shas {
			if s != d && rel[ObsKey{ObsKindAncestry, s, d}] != model.ObsAncestor {
				all = false
				break
			}
		}
		if all {
			out.SHA, out.At = d, latest[d]
			return out, pts
		}
	}
	sorted := slices.Clone(shas)
	slices.Sort(sorted)
	var open []string // 아직 공통 자손일 수 있는 값
	for _, d := range sorted {
		if !slices.ContainsFunc(sorted, func(s string) bool {
			return s != d && rel[ObsKey{ObsKindAncestry, s, d}] == model.ObsNotAncestor
		}) {
			open = append(open, d)
		}
	}
	if len(open) == 0 {
		out.Status = TipDiverged
		return out, pts
	}
	out.Status = TipUnknown
	for _, d := range open {
		for _, s := range sorted {
			k := ObsKey{ObsKindAncestry, s, d}
			if _, known := rel[k]; !known && s != d {
				out.Ask = append(out.Ask, k)
			}
		}
	}
	slices.SortFunc(out.Ask, CompareObsKey)
	return out, pts
}

// TipMachine 은 계정 account 의 기기 관측이 프로젝트의 기본 브랜치 끝(store.ObsProjectTip)을 정하는 데 드는가다. 순수 함수다. 계정 없는 옛
// 머신(계정 단계 전)과 소유자 계정(owner - 확정한 기록이 없으면 빈 글)의 기기만 든다 - 소유자 밖 계정 기기는 remote_sha · 조상 답을 꾸며
// 프로젝트 끝을 정하거나 원격 랜딩 「봤다」를 만들거나 지우지 못한다(그 기기의 관측은 제 카드에만 쓰인다). 끝은 커밋 값이라 경로 규칙(마운트
// 기기 - service.machineMountHost)과 달리 소유자의 모든 기기가 든다: 같은 저장소의 기본 브랜치 sha 는 어느 체크아웃에서 읽어도 같은 뜻이다.
func TipMachine(account, owner string) bool {
	return account == "" || (owner != "" && account == owner)
}

// tipRelations 는 기기 무리 machines 의 조상 답을 물음마다 하나로 접는다: 모두 같으면 그 값, 엇갈리면 빈 글(있지만 모름).
func tipRelations(machines []string, answers []TipAnswer) map[ObsKey]string {
	rel := map[ObsKey]string{}
	for _, a := range answers {
		if a.Key.Kind != ObsKindAncestry || !slices.Contains(machines, a.Machine) {
			continue
		}
		if prev, ok := rel[a.Key]; ok && prev != a.Result {
			rel[a.Key] = ""
			continue
		}
		rel[a.Key] = a.Result
	}
	return rel
}

// ObsWantInput 은 기기 하나 · 프로젝트 하나의 want 재료다.
type ObsWantInput struct {
	Machine string
	Tip     TipPick
	// Heads 는 이 기기의 주 아닌 워크트리 head_sha, Deps 는 열린 항목의 선행 dep_sha 다(꼴이 틀린 값은 버린다).
	Heads, Deps []string
	// Landed 는 원격에서 아직 못 본 원격 랜딩 보고의 sha 다(표시 재료 - LandRemoteSeen). 업무 물음(①~③)이 자리를 다 쓴 **뒤에** 남은
	// 자리만 쓴다 - 표시용 물음이 선행 물음을 밀어내지 않는다.
	Landed []string
	// Answered 는 이 기기가 이미 답해 저장된 물음, Unstored 는 이번 관측에서 bad-ref · orphan 이라 답한 물음이다(뒤로 민다).
	Answered, Unstored map[ObsKey]bool
	// Scopes 는 서브 프로젝트 정의(가려진 것 포함)마다의 범위 경로다.
	Scopes [][]string
}

// ObsWantPlan 은 응답의 want 와 발급할 물음 열쇠(열쇠 순)다.
type ObsWantPlan struct {
	Out  model.ObsWantOut
	Keys []ObsKey
}

type wantSlot struct {
	key  ObsKey
	back bool // 이번에 bad-ref · orphan 이라 답했다
	slot int  // 1 끝 비교 · 2 이 기기 워크트리 · 3 열린 항목 선행 · 4 원격 랜딩 확인(표시)
}

// ObsWants 는 want 를 짓는다. 순수 함수다.
//   - ancestry ≤ model.ObsAncestryMax. 자리 ① 끝 비교 쌍(이 기기가 비교 무리에 들 때만, 많아야 model.ObsWantTipSlots - **먼저 넣는다**,
//     그래서 선행 sha 가 아무리 많아도 끝 비교가 굶지 않는다) ② 이 기기 주 아닌 워크트리 head × 끝 ③ 열린 항목 dep_sha × 끝. 이 기기가
//     이미 답한 물음은 안 묻고, 이번에 bad-ref · orphan 이라 답한 것은 뒤로 민다. 정렬은 (뒤로, 자리, sha, tip) 명시. ④ 원격 랜딩 보고
//     sha × 끝은 ①~③ 을 다 넣고 **남은 자리만** 쓴다(뒤로 민 업무 물음보다도 뒤) - 표시 재료가 업무 물음의 발급 순서를 바꾸지 않는다.
//   - files: 끝 커밋의 워크스페이스 명부를 이 기기가 아직 답하지 않았으면 하나.
//   - tree_paths: 정의 전부의 범위 합집합(정렬), 정의가 없으면 칸이 없다.
func ObsWants(in ObsWantInput) ObsWantPlan {
	var plan ObsWantPlan
	plan.Out.Ancestry, plan.Out.Files = []model.ObsWantAncestry{}, []model.ObsWantFile{}
	tip := in.Tip
	label := tip.Label()
	var tipSlots, rest, landed []wantSlot
	seen := map[ObsKey]bool{}
	push := func(list *[]wantSlot, k ObsKey, slot int) {
		if seen[k] || in.Answered[k] || k.A == k.B || !ObsIsSHA(k.A) || !ObsIsSHA(k.B) {
			return
		}
		seen[k] = true
		*list = append(*list, wantSlot{k, in.Unstored[k], slot})
	}
	if slices.Contains(tip.Machines, in.Machine) {
		for _, k := range tip.Ask {
			push(&tipSlots, k, 1)
		}
	}
	if tip.Status != TipNone {
		for _, h := range in.Heads {
			push(&rest, ObsKey{ObsKindAncestry, h, tip.SHA}, 2)
		}
		for _, d := range in.Deps {
			push(&rest, ObsKey{ObsKindAncestry, d, tip.SHA}, 3)
		}
		for _, l := range in.Landed {
			push(&landed, ObsKey{ObsKindAncestry, l, tip.SHA}, 4)
		}
	}
	order := func(x, y wantSlot) int {
		return cmp.Or(compareBool(x.back, y.back), cmp.Compare(x.slot, y.slot), cmp.Compare(x.key.A, y.key.A), cmp.Compare(x.key.B, y.key.B))
	}
	slices.SortFunc(tipSlots, order)
	slices.SortFunc(rest, order)
	slices.SortFunc(landed, order)
	tipSlots = tipSlots[:min(len(tipSlots), model.ObsWantTipSlots)]
	all := append(tipSlots, rest[:min(len(rest), model.ObsAncestryMax-len(tipSlots))]...)
	all = append(all, landed[:min(len(landed), model.ObsAncestryMax-len(all))]...)
	for _, w := range all {
		t := label
		if w.slot == 1 {
			t = "" // 끝 후보끼리의 비교 - 둘 다 이름이 아니라 값이다
		}
		plan.Out.Ancestry = append(plan.Out.Ancestry, model.ObsWantAncestry{SHA: w.key.A, TipSHA: w.key.B, Tip: t})
		plan.Keys = append(plan.Keys, w.key)
	}
	if tip.Status != TipNone {
		k := ObsKey{ObsKindFile, tip.SHA, model.ObsWorkspaceDoc}
		if !in.Answered[k] {
			plan.Out.Files = append(plan.Out.Files, model.ObsWantFile{Commit: k.A, Path: k.B})
			plan.Keys = append(plan.Keys, k)
		}
	}
	plan.Out.TreePaths = ObsTreePaths(in.Scopes)
	slices.SortFunc(plan.Keys, CompareObsKey)
	return plan
}

func compareBool(a, b bool) int {
	switch {
	case a == b:
		return 0
	case a:
		return 1
	}
	return -1
}

// ObsNextAfter 는 다음 관측까지의 초다: 이 기기에 이 프로젝트의 살아 있는 세션이 있으면 짧게.
func ObsNextAfter(liveSession bool) int {
	if liveSession {
		return model.ObsNextActiveS
	}
	return model.ObsNextIdleS
}

// ObsTreePaths 는 발급하는 나무 경로(tree_paths)다: 서브 프로젝트 정의 경로들의 합(정렬 · 중복 없음). want 발급과 관측 그림자가 이 한 규칙을 쓴다.
func ObsTreePaths(scopes [][]string) []string {
	var paths []string
	for _, sc := range scopes {
		for _, p := range sc {
			if !slices.Contains(paths, p) {
				paths = append(paths, p)
			}
		}
	}
	slices.Sort(paths)
	return paths
}
