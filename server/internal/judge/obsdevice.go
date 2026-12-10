package judge

import "time"

// 기기 관측 장부의 기준(설계 「관측 그림자」 12.1 의 D1~D5). 장부를 읽어 합하는 것은 observe.LedgerAgg 이고, 그 합으로 줄마다 판정하는 것이
// 여기 한 자리다(기준 숫자 · 최솟값도 여기). 줄 꼴은 서버 그림자와 같은 ShadowRow 다(scope "device").
//
// ★ 측정 불가(undecided)는 0 건이 아니다: 장부 빈틈(덮음 모자람 · 하루 상한에 걸림) · 옛 판 섞임(장부 줄이 없는 상태 기록 · 모르는 판의 줄) ·
// 못 읽은 줄 · 분모 0 · 최솟값 미달은 모두 판정 불가로 간다.
const (
	DeviceCoverageMin  = 0.95             // D1 · D4 · D5: 장부 덮음 하한(창 비율)
	DeviceGitP95Max    = 60               // D1: 기기 분당 git 합 p95 상한(git 이 돈 분만 센다)
	DeviceGitHot       = 20               // D1: 이 수를 넘는 분의 비율을 함께 적는다(문턱 아님)
	DeviceWaitP95Max   = 60.0             // D2: 활동 대상 대기 p95 상한(초)
	DeviceWaitMinN     = 500              // D2: send(active) 최솟값
	DeviceSyncMissMax  = 0.05             // D3: 요청 전 관측이 예산 · 잠금 · busy 로 빠진 비율 상한
	DeviceSyncMinN     = 100              // D3: 요청 전 관측 최솟값
	DeviceCPUMax       = 0.01             // D5: agent 평균 CPU 상한(미만이어야 통과)
	DeviceCPUEvery     = 5 * time.Minute  // agent 가 cpu 줄을 적는 주기
	DeviceCPUGapMax    = 10 * time.Minute // cpu 줄 사이(벽 · 단조 둘 다)가 이보다 길면 그 사이는 덮음에 안 든다(잠듦 · 멈춤 · 시계 뜀)
	DeviceLedgerSettle = time.Minute      // 상태 기록 대조에서 창 끝 이 안의 기록은 뺀다(장부 줄이 잠금 뒤에 붙는다)
	DeviceQuantile     = ShadowQuantile
)

// 기기 줄의 판정 까닭 코드(ShadowRow.Why - 서버 줄의 Crit* 와 함께 쓴다).
const (
	CritMixed     = "mixed"      // 옛 판 섞임: 장부 줄이 없는 상태 기록 · 모르는 판의 줄
	CritLedgerCap = "ledger_cap" // 하루 상한에 걸려 그 뒤 줄이 빠졌다
)

// 기기 줄 id.
const (
	DevRowGit   = "D1/git_per_min_p95"
	DevRowWait  = "D2/active_wait_p95"
	DevRowSync  = "D3/sync_missed"
	DevRowStale = "D4/stale_or_reused"
	DevRowCPU   = "D5/agent_cpu"
)

// DeviceIn 은 장부 합 가운데 판정이 쓰는 칸이다.
type DeviceIn struct {
	WindowS, CoverageS int64
	Bad, Foreign       int64 // 못 읽은 줄 · 모르는 판의 줄
	Unledgered         int64 // 장부 줄이 없는 상태 기록(옛 판 · 장부 쓰기 실패)
	Caps               int64 // 하루 상한 줄
	GitMinutes, GitP95 int64 // git 이 돈 분 수 · 그 분당 합의 p95
	WaitN              int64 // send(active) 수
	WaitP95S           float64
	SyncN, SyncMissed  int64
	Reached, Stale     int64 // 서버 답을 받은 시도 수 · 그 가운데 stale_seq · obs_seq_reused
	CPULines           int64
	CPUMS, CPUUpMS     int64 // agent 사용자 + 시스템 ms · 그 표본들의 단조 경과 ms
}

// DeviceCriteria 는 D1~D5 를 판정한다(설계 12.1 순서). 순수 함수다.
func DeviceCriteria(in DeviceIn) []ShadowRow {
	covered := in.WindowS > 0 && float64(in.CoverageS) >= DeviceCoverageMin*float64(in.WindowS)
	gate := func(r ShadowRow, needCover, mixable bool) (ShadowRow, bool) {
		switch {
		case in.Bad > 0:
			r.Verdict, r.Why = VerdictUndecided, CritBadLine
		case mixable && (in.Foreign > 0 || in.Unledgered > 0):
			r.Verdict, r.Why = VerdictUndecided, CritMixed
		case mixable && in.Caps > 0:
			r.Verdict, r.Why = VerdictUndecided, CritLedgerCap
		case needCover && !covered:
			r.Verdict, r.Why = VerdictUndecided, CritCoverage
		case r.Den == 0:
			r.Verdict, r.Why = VerdictUndecided, CritZero
		case r.Den < r.MinN:
			r.Verdict, r.Why = VerdictUndecided, CritMin
		default:
			return r, false
		}
		return r, true
	}
	verdict := func(r ShadowRow, pass bool) ShadowRow {
		if pass {
			r.Verdict = VerdictPass
		} else {
			r.Verdict, r.Why = VerdictFail, CritBelow
		}
		return r
	}
	var rows []ShadowRow
	r := ShadowRow{ID: DevRowGit, Scope: "device", Kind: "count_p95", Den: in.GitMinutes, Value: float64(in.GitP95), Bound: DeviceGitP95Max, MinN: 1}
	if g, hit := gate(r, true, true); hit {
		rows = append(rows, g)
	} else {
		rows = append(rows, verdict(r, in.GitP95 <= DeviceGitP95Max))
	}
	r = ShadowRow{ID: DevRowWait, Scope: "device", Kind: "p95", Den: in.WaitN, Value: in.WaitP95S, Bound: DeviceWaitP95Max, MinN: DeviceWaitMinN}
	if g, hit := gate(r, false, true); hit {
		rows = append(rows, g)
	} else {
		rows = append(rows, verdict(r, in.WaitP95S <= DeviceWaitP95Max))
	}
	r = ShadowRow{ID: DevRowSync, Scope: "device", Kind: "rate_max", Num: in.SyncMissed, Den: in.SyncN, Bound: DeviceSyncMissMax, MinN: DeviceSyncMinN}
	if in.SyncN > 0 {
		r.Value = float64(in.SyncMissed) / float64(in.SyncN)
	}
	if g, hit := gate(r, false, true); hit {
		rows = append(rows, g)
	} else {
		rows = append(rows, verdict(r, r.Value <= DeviceSyncMissMax))
	}
	r = ShadowRow{ID: DevRowStale, Scope: "device", Kind: "zero", Num: in.Stale, Den: in.Reached, MinN: 1}
	if g, hit := gate(r, true, true); hit {
		rows = append(rows, g)
	} else {
		rows = append(rows, verdict(r, in.Stale == 0))
	}
	r = ShadowRow{ID: DevRowCPU, Scope: "device", Kind: "cpu_max", Num: in.CPUMS, Den: in.CPULines, Bound: DeviceCPUMax, MinN: 1}
	if in.CPUUpMS > 0 {
		r.Value = float64(in.CPUMS) / float64(in.CPUUpMS)
	}
	if in.CPUUpMS <= 0 {
		r.Den = 0
	}
	if g, hit := gate(r, true, false); hit {
		rows = append(rows, g)
	} else {
		rows = append(rows, verdict(r, r.Value < DeviceCPUMax))
	}
	return rows
}
