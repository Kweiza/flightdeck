package mcpsrv

import (
	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/service"
)

// OverlapTail 은 꼬리의 겹침 몫이다(TailInput 의 겹침 칸 다섯과 같은 뜻). 0값은 「이 도구는 경로 축을 안 읽었다」다.
//
// pick · amend 응답에서 이 값을 짓는 자리는 PickOverlapTail · AmendOverlapTail 하나씩이고, MCP 도구와 CLI(fd pick · fd next · fd amend)가
// 같은 함수와 같은 렌더(RenderTail)를 쓴다 - 두 화면이 같은 겹침 · 같은 일의 갈래 표지 줄을 낸다.
type OverlapTail struct {
	Overlaps []judge.Overlap
	Observed bool   // 이 도구가 경로 축을 **실제로** 읽었나
	Note     string // 안 읽었으면 왜

	// Partial 은 **덜 쟀다** — Observed 는 참이지만(이 프로젝트 것은 실제로 읽었다) 명부(workspace 축) 조회가 실패해 형제 프로젝트
	// 세션이 빠졌다(TailInput.OverlapsPartial).
	Partial bool

	// Unread 는 판정에 넣은 카드 중 경로 축을 못 읽은 카드가 있다는 것이다(cardPathsUnread - TailInput.OverlapsUnread). 겹침을 실제로
	// 잰 셋(board · pick · amend)이 같은 판정 함수로 채운다.
	Unread bool

	// Basis 는 관측 리더가 답한 기기마다의 상태다(TailInput.OverlapsBasis).
	Basis []model.ObsFreshness
}

// Apply 는 겹침 몫을 꼬리 입력에 싣는다.
func (o OverlapTail) Apply(in *TailInput) {
	in.Overlaps, in.OverlapsObserved, in.OverlapsNote = o.Overlaps, o.Observed, o.Note
	in.OverlapsPartial, in.OverlapsUnread, in.OverlapsBasis = o.Partial, o.Unread, o.Basis
}

// PickOverlapTail 은 pick(선점 · 재개 · 추천) 응답의 겹침 몫이다.
//
// ★ liveOverlapSessions(service/board.go)를 AmendItem 과 공유한다 — 명부(workspace 축) 조회가 실패하면 이 프로젝트 것만 세고 형제는
// 놓친다(**덜 쟀다**). res.Overlaps 는 그 좁은 범위의 진짜 값이라 Observed 로 그대로 내고, Partial 로 범위가 좁았다는 사실만 얹는다 —
// AmendOverlapTail 의 같은 갈래와 같은 이유다.
func PickOverlapTail(res service.PickResult) OverlapTail {
	return OverlapTail{Overlaps: res.Overlaps, Observed: true, Partial: hasFailureAxis(res.Derived, "workspace"),
		Unread: cardPathsUnread(res.Derived.Failures), Basis: res.Derived.ObsDevices}
}

// AmendOverlapTail 은 amend 응답의 겹침 몫이다.
//
// ★ 꼬리는 본문과 **같은 사실**을 말해야 한다(리뷰 I-1). 다섯 상태를 가른다:
//
//  1. paths 를 안 고쳤다 — 이 도구는 정말 경로 축을 안 읽었다. 0값 그대로.
//  2. paths 를 고쳤고 새 경로가 **비었다** — service.AmendItem 이 이 상태에서는
//     겹침 계산 자체를 안 돌린다(재리뷰 4번째 상태, amend.go 의 가드 주석 참고).
//     그래서 hasFailureAxis 는 거짓이고 res.Overlaps 는 nil 이라 아래 default 로
//     떨어진다 — 그것이 옳다: 경로가 없으면 "읽었고 0건"이 맞는 말이다(읽을 게
//     없으니 0이다). 꼬리가 "겹침: 없음"을 내면 본문의 "경로가 없으면 겹침 축에
//     안 잡힌다"와 결론이 일치한다(부딪히지 않는다).
//  3. paths 를 고쳤고 새 경로가 있는데 겹침 계산이 실패했다(overlaps 축 파생
//     실패) — res.Overlaps 는 비어 있을 뿐 "0 건"이 아니다. Observed 로
//     넘기면 꼬리가 "겹침: 없음"을 내 본문(RenderAmend)의 "못 셌다"와 정면으로
//     부딪힌다. 그래서 Observed 를 거짓으로 두되 이유를 밝힌다 — board 무세션
//     갈래(Note: "내 세션이 없어…")와 같은 관용구다.
//  4. paths 를 고쳤고 새 경로가 있고 계산도 성공했다 — 있는 그대로 낸다.
//  5. paths 를 고쳤고 새 경로가 있고 이 프로젝트 계산은 성공했는데, 형제 프로젝트
//     명부(workspace 축) 조회가 실패했다 — **덜 쟀다**(2026-09-17 재리뷰). 3 과
//     다른 사실이다: res.Overlaps 는 진짜 값이지 빈 자리표가 아니다. Observed
//     로 그 값을 그대로 내고, Partial 로 범위가 좁았다는 사실만 얹는다.
func AmendOverlapTail(res service.AmendResult) OverlapTail {
	switch {
	case !containsAxis(res.Changed, "paths"):
		// ① 안 고쳤다.
		return OverlapTail{}
	case hasFailureAxis(res.Derived, "overlaps"):
		// ③ 새 경로가 있는데 못 셌다.
		return OverlapTail{Note: "이 수정으로 겹치게 된 세션을 못 셌다(overlaps 축 파생 실패) — 0 이라는 뜻이 아니다"}
	default:
		// ② 새 경로가 비어 계산을 안 돌린 경우(res.Overlaps == nil), ④ 계산이 성공한 경우, ⑤ 덜 쟀다(Partial) - 셋 다 "읽었다"가 참이다.
		return OverlapTail{Overlaps: res.Overlaps, Observed: true, Partial: hasFailureAxis(res.Derived, "workspace"),
			Unread: cardPathsUnread(res.Derived.Failures), Basis: res.Derived.ObsDevices}
	}
}

// CardsObsBasis 는 보드 카드들이 실은 기기 몫 상태다(부른 세션 자신의 카드는 겹침 판정 밖이라 뺀다). board 꼬리가 pick · amend 의
// Derived.ObsDevices 와 같은 칸을 이것으로 채운다.
func CardsObsBasis(cards []service.SessionCard) []model.ObsFreshness {
	var out []model.ObsFreshness
	at := map[string]int{}
	for _, c := range cards {
		if c.Obs == nil || c.IsSelf {
			continue
		}
		i, ok := at[c.Obs.Machine]
		if !ok {
			at[c.Obs.Machine] = len(out)
			out = append(out, *c.Obs)
			continue
		}
		// 같은 기기의 카드가 여럿이면 나쁜 쪽 하나(서버 derive.obsDevice 와 같은 접기).
		if st, why := judge.WorseDeviceState(out[i].State, out[i].Why, c.Obs.State, c.Obs.Why); st != out[i].State || why != out[i].Why {
			out[i] = *c.Obs
		}
	}
	return out
}
