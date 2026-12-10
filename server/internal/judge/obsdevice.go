package judge

import "time"

// 기기 관측 장부의 기준(설계 「관측 그림자」 12.1 의 D1~D5). 장부를 읽어 합하는 것은 observe.LedgerAgg 이고, 그 합으로 줄마다 판정하는 것이
// 여기 한 자리다(기준 숫자 · 최솟값도 여기). 줄 꼴은 서버 그림자와 같은 ShadowRow 다.
//
// 범위: 기기 전체 비용(D1 분당 git · D5 agent CPU)은 기기 줄(scope device) 하나, 대상마다 갈리는 것(D2 대기 · D3 요청 전 빠짐 · D4 순번)은
// 운영(ops)과 실험실(lab)을 따로 판정한다(ShadowScope - 프로젝트로). 자동 관측 기본값(D1 규칙)의 근거는 기기 줄과 ops 줄뿐이다
// (DeviceOverall) - 실험실 부하가 운영 수치를 묽히거나 뒤집지 못한다.
//
// ★ 측정 불가(undecided)는 0 건이 아니다: 장부 · 상태 파일을 다 못 읽음 · 못 읽은 줄 · 하루 상한에 걸림 · 쓰기가 잃은 줄 · 옛 판 섞임(장부
// 줄이 없는 상태 기록 · 장부를 모르는 판의 기록 · 모르는 판의 줄) · 덮음 모자람 · 분모 0 · 최솟값 미달은 모두 판정 불가로 간다.
const (
	DeviceGitP95Max    = 60               // D1: 기기 분당 git 합 p95 상한(git 이 돈 분만 센다)
	DeviceGitHot       = 20               // D1: 이 수를 넘는 분의 비율을 함께 적는다(문턱 아님)
	DeviceWaitP95Max   = 60.0             // D2: 활동 대상 대기 p95 상한(초)
	DeviceWaitMinN     = 500              // D2: send(active) 최솟값
	DeviceSyncMissMax  = 0.05             // D3: 요청 전 관측이 예산 · 잠금 · busy · 기한으로 빠진 비율 상한
	DeviceSyncMinN     = 100              // D3: 요청 전 관측 최솟값
	DeviceCPUMax       = 0.01             // D5: agent 평균 CPU 상한(미만이어야 통과)
	DeviceCPUEvery     = 5 * time.Minute  // agent 가 cpu 줄을 적는 주기
	DeviceCPUGapMax    = 10 * time.Minute // cpu 표본의 벽 · 단조 경과가 이보다 길면(잠듦 · 멈춤 · 시계 뜀) 그 표본은 덮음에도 CPU 평균에도 안 든다
	DeviceLedgerSettle = time.Minute      // 상태 기록 대조에서 창 끝 이 안의 기록은 뺀다(장부 줄이 잠금 뒤에 붙는다)
	DeviceQuantile     = ShadowQuantile
)

// 기기 줄의 판정 까닭 코드(ShadowRow.Why - 서버 줄의 Crit* 와 함께 쓴다).
const (
	CritMixed      = "mixed"       // 옛 판 섞임: 장부 줄이 없는 상태 기록 · 장부를 모르는 판이 남긴 기록(mix) · 모르는 판의 줄
	CritLedgerCap  = "ledger_cap"  // 하루 상한에 걸려 그 뒤 줄이 빠졌다
	CritLedgerRead = "ledger_read" // 장부 · 상태 파일 일부를 못 읽었다(권한 · I/O · 해석 실패) - 읽은 몫만으로 판정하지 않는다
	CritLedgerLost = "ledger_lost" // 장부 쓰기가 줄을 잃었다(쓰기 대기열 넘침 · 쓰기 실패 - 다음 줄의 lost 칸)
)

// 기기 줄 범위.
const (
	DeviceScopeDevice = "device" // 기기 전체(D1 · D5)
	DeviceScopeOps    = "ops"
	DeviceScopeLab    = "lab"
)

// DeviceScopes 는 대상별 줄(D2 · D3 · D4)을 판정하는 범위다(ShadowScope 의 값).
var DeviceScopes = []string{DeviceScopeOps, DeviceScopeLab}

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
	CoverageS  int64 // cpu 표본이 덮은 초(덮음 문턱은 Covered - 서버 그림자와 같은 절대 6일)
	ReadFailed int64 // 못 읽은 장부 · 상태 파일
	Bad        int64 // 못 읽은 줄 · 꼴이 틀린 줄(음수 차분 · 범위 없는 대상 줄 포함)
	Foreign    int64 // 모르는 판의 줄
	Unledgered int64 // 장부 줄이 없는 상태 기록(창 끝에 남은 상태 대조)
	Mixed      int64 // 장부를 모르는 판이 남긴 상태 기록(다음 관측이 옆 파일과 맞대 장부에 적은 mix)
	Caps       int64 // 하루 상한에 걸린 날
	Lost       int64 // 쓰기가 잃은 줄

	GitMinutes, GitP95 int64 // git 이 돈 분 수 · 그 분당 합의 p95
	CPULines           int64 // 덮음에 든 cpu 표본 수
	CPUMS, CPUUpMS     int64 // 그 표본들의 agent 사용자 + 시스템 ms · 단조 경과 ms

	Scopes map[string]DeviceScopeIn // ops · lab
}

// DeviceScopeIn 은 범위 하나(ops · lab)의 대상별 칸이다.
type DeviceScopeIn struct {
	WaitN       int64 // send(active) 수
	WaitP95S    float64
	SyncN       int64 // 요청 전 관측(신선함 건너뜀 포함)
	SyncMissed  int64
	SeqChecked  int64 // 서버가 순번을 실제로 잰 답(200 적재 결과 · 409 obs_seq_reused)
	SeqConflict int64 // 그 가운데 stale_seq · obs_seq_reused
}

// DeviceCriteria 는 D1~D5 를 판정한다: 기기 줄 D1 · D5, 그다음 범위(ops · lab)마다 D2 · D3 · D4. 순수 함수다.
func DeviceCriteria(in DeviceIn) []ShadowRow {
	covered := Covered(in.CoverageS)
	// gate 는 판정 앞의 측정 불가 갈래다. 순서: 못 읽음 → 못 읽은 줄 → 하루 상한 → 잃은 줄 → 옛 판 섞임 → 덮음 → 분모 0 → 최솟값.
	// 상한 · 잃은 줄이 섞임 앞이다 - 상한 뒤 관측의 상태 기록은 장부 줄이 없어 섞임으로도 보이는데, 까닭은 상한이다.
	// D5(agent CPU)는 상한 · 잃은 줄 · 섞임과 무관하다(cpu 줄은 새 판 agent 만 쓰고, 잃은 표본은 덮음에서 빠진다).
	gate := func(r ShadowRow, needCover, ledgerOnly bool) (ShadowRow, bool) {
		switch {
		case in.ReadFailed > 0:
			r.Verdict, r.Why = VerdictUndecided, CritLedgerRead
		case in.Bad > 0:
			r.Verdict, r.Why = VerdictUndecided, CritBadLine
		case ledgerOnly && in.Caps > 0:
			r.Verdict, r.Why = VerdictUndecided, CritLedgerCap
		case ledgerOnly && in.Lost > 0:
			r.Verdict, r.Why = VerdictUndecided, CritLedgerLost
		case ledgerOnly && (in.Foreign > 0 || in.Unledgered > 0 || in.Mixed > 0):
			r.Verdict, r.Why = VerdictUndecided, CritMixed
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
	judged := func(r ShadowRow, needCover, ledgerOnly, pass bool) ShadowRow {
		if g, hit := gate(r, needCover, ledgerOnly); hit {
			return g
		}
		if pass {
			r.Verdict = VerdictPass
		} else {
			r.Verdict, r.Why = VerdictFail, CritBelow
		}
		return r
	}
	git := ShadowRow{ID: DevRowGit, Scope: DeviceScopeDevice, Kind: "count_p95", Den: in.GitMinutes, Value: float64(in.GitP95),
		Bound: DeviceGitP95Max, MinN: 1}
	cpu := ShadowRow{ID: DevRowCPU, Scope: DeviceScopeDevice, Kind: "cpu_max", Num: in.CPUMS, Den: in.CPULines, Bound: DeviceCPUMax, MinN: 1}
	if in.CPUUpMS > 0 {
		cpu.Value = float64(in.CPUMS) / float64(in.CPUUpMS)
	} else {
		cpu.Den = 0
	}
	rows := []ShadowRow{judged(git, true, true, in.GitP95 <= DeviceGitP95Max), judged(cpu, true, false, cpu.Value < DeviceCPUMax)}
	for _, sc := range DeviceScopes {
		s := in.Scopes[sc]
		wait := ShadowRow{ID: DevRowWait, Scope: sc, Kind: "p95", Den: s.WaitN, Value: s.WaitP95S, Bound: DeviceWaitP95Max, MinN: DeviceWaitMinN}
		sync := ShadowRow{ID: DevRowSync, Scope: sc, Kind: "rate_max", Num: s.SyncMissed, Den: s.SyncN, Bound: DeviceSyncMissMax,
			MinN: DeviceSyncMinN}
		if s.SyncN > 0 {
			sync.Value = float64(s.SyncMissed) / float64(s.SyncN)
		}
		stale := ShadowRow{ID: DevRowStale, Scope: sc, Kind: "zero", Num: s.SeqConflict, Den: s.SeqChecked, MinN: 1}
		rows = append(rows, judged(wait, false, true, s.WaitP95S <= DeviceWaitP95Max), judged(sync, false, true, sync.Value <= DeviceSyncMissMax),
			judged(stale, true, true, s.SeqConflict == 0))
	}
	return rows
}

// DeviceDecides 는 줄이 자동 관측 기본값(D1 규칙)의 근거인가다 - 기기 줄과 운영 줄뿐(실험실 줄은 보고만).
func DeviceDecides(r ShadowRow) bool { return r.Scope != DeviceScopeLab }

// DeviceOverall 은 기본값 근거 줄(DeviceDecides)만의 전체 판정이다. 순수 함수다.
func DeviceOverall(rows []ShadowRow) (verdict, why string) {
	var dec []ShadowRow
	for _, r := range rows {
		if DeviceDecides(r) {
			dec = append(dec, r)
		}
	}
	return ShadowOverall(dec)
}
