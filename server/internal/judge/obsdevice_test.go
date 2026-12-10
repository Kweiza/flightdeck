package judge

import "testing"

// devGood 는 모든 기기 줄이 통과하는 입력이다(덮음 6.5일 · 각 분모가 최솟값 이상 · 기준 안).
func devGood() DeviceIn {
	sc := DeviceScopeIn{WaitN: DeviceWaitMinN, WaitP95S: 10, SyncN: DeviceSyncMinN, SyncMissed: 1, SeqChecked: 50}
	return DeviceIn{CoverageS: CoverageMinS + 12*3600, GitMinutes: 100, GitP95: 10, CPULines: 1800, CPUMS: 1000, CPUUpMS: 1000 * 1000,
		Scopes: map[string]DeviceScopeIn{DeviceScopeOps: sc, DeviceScopeLab: sc}}
}

func devRow(t *testing.T, rows []ShadowRow, id, scope string) ShadowRow {
	t.Helper()
	for _, r := range rows {
		if r.ID == id && r.Scope == scope {
			return r
		}
	}
	t.Fatalf("줄 %s/%s 없음 %+v", id, scope, rows)
	return ShadowRow{}
}

// 줄 순서 · 범위: 기기 줄 D1 · D5 다음 ops · lab 마다 D2 · D3 · D4, 좋은 입력은 모두 통과.
func TestDeviceCriteriaRowsAndPass(t *testing.T) {
	rows := DeviceCriteria(devGood())
	want := []struct{ id, scope string }{{DevRowGit, DeviceScopeDevice}, {DevRowCPU, DeviceScopeDevice},
		{DevRowWait, DeviceScopeOps}, {DevRowSync, DeviceScopeOps}, {DevRowStale, DeviceScopeOps},
		{DevRowWait, DeviceScopeLab}, {DevRowSync, DeviceScopeLab}, {DevRowStale, DeviceScopeLab}}
	if len(rows) != len(want) {
		t.Fatalf("줄 수 %d", len(rows))
	}
	for i, w := range want {
		if rows[i].ID != w.id || rows[i].Scope != w.scope || rows[i].Verdict != VerdictPass {
			t.Fatalf("줄 %d %+v, 기대 %s/%s 통과", i, rows[i], w.id, w.scope)
		}
	}
	if v, why := DeviceOverall(rows); v != VerdictPass || why != "" {
		t.Fatalf("전체 %s %s", v, why)
	}
}

// 덮음 문턱은 서버 그림자와 같은 절대 6일(Covered): 6.5일은 판정, 5.9일은 D1 · D4 · D5 가 coverage, D2 · D3 은 덮음과 무관.
func TestDeviceCoverageIsAbsoluteSixDays(t *testing.T) {
	in := devGood()
	in.CoverageS = 6*24*3600 + 12*3600
	for _, r := range DeviceCriteria(in) {
		if r.Verdict != VerdictPass {
			t.Fatalf("6.5일 %+v", r)
		}
	}
	in.CoverageS = 59 * 24 * 360 // 5.9일
	rows := DeviceCriteria(in)
	for _, r := range rows {
		needCover := r.ID == DevRowGit || r.ID == DevRowStale || r.ID == DevRowCPU
		if needCover && (r.Verdict != VerdictUndecided || r.Why != CritCoverage) {
			t.Fatalf("5.9일 덮음 필요 줄 %+v", r)
		}
		if !needCover && r.Verdict != VerdictPass {
			t.Fatalf("5.9일 덮음 무관 줄 %+v", r)
		}
	}
	if v, why := DeviceOverall(rows); v != VerdictUndecided || why == "" {
		t.Fatalf("5.9일 전체 %s %s", v, why)
	}
}

// 측정 불가 갈래의 순서: 못 읽음 > 못 읽은 줄 > 하루 상한 > 잃은 줄 > 옛 판 섞임 > 덮음 > 분모 0 > 최솟값.
// 한 겹씩 앞 까닭을 얹어, 늘 가장 앞 까닭이 이기는지 본다(D1 줄 - 모든 갈래를 탄다).
func TestDeviceGateOrder(t *testing.T) {
	steps := []struct {
		why string
		set func(*DeviceIn)
	}{
		{CritMin, func(in *DeviceIn) {}}, // 첫 단계는 ops D2 줄(대기 표본이 최솟값 하나 모자람)을 본다
		{CritZero, func(in *DeviceIn) { in.GitMinutes = 0 }},
		{CritCoverage, func(in *DeviceIn) { in.CoverageS = CoverageMinS - 1 }},
		{CritMixed, func(in *DeviceIn) { in.Mixed = 1 }},
		{CritLedgerLost, func(in *DeviceIn) { in.Lost = 1 }},
		{CritLedgerCap, func(in *DeviceIn) { in.Caps = 1 }},
		{CritBadLine, func(in *DeviceIn) { in.Bad = 1 }},
		{CritLedgerRead, func(in *DeviceIn) { in.ReadFailed = 1 }},
	}
	in := devGood()
	in.Scopes[DeviceScopeOps] = DeviceScopeIn{WaitN: DeviceWaitMinN - 1, WaitP95S: 10, SyncN: DeviceSyncMinN, SeqChecked: 1}
	for _, s := range steps {
		s.set(&in)
		rows := DeviceCriteria(in)
		r := devRow(t, rows, DevRowGit, DeviceScopeDevice)
		if s.why == CritMin {
			r = devRow(t, rows, DevRowWait, DeviceScopeOps)
		}
		if r.Verdict != VerdictUndecided || r.Why != s.why {
			t.Fatalf("%s 단계 %+v", s.why, r)
		}
	}
	// 옛 판 섞임의 세 증거는 모두 같은 까닭이다.
	for _, set := range []func(*DeviceIn){func(in *DeviceIn) { in.Foreign = 1 }, func(in *DeviceIn) { in.Unledgered = 1 },
		func(in *DeviceIn) { in.Mixed = 1 }} {
		in := devGood()
		set(&in)
		if r := devRow(t, DeviceCriteria(in), DevRowStale, DeviceScopeOps); r.Why != CritMixed {
			t.Fatalf("섞임 %+v", r)
		}
	}
}

// D5(agent CPU)는 하루 상한 · 잃은 줄 · 섞임과 무관하다(cpu 줄은 새 판 agent 만, 잃은 표본은 덮음에서 빠진다). 못 읽음 · 못 읽은 줄은 막는다.
func TestDeviceCPUIgnoresLedgerOnlyGates(t *testing.T) {
	in := devGood()
	in.Caps, in.Lost, in.Mixed, in.Foreign, in.Unledgered = 1, 1, 1, 1, 1
	rows := DeviceCriteria(in)
	if r := devRow(t, rows, DevRowCPU, DeviceScopeDevice); r.Verdict != VerdictPass {
		t.Fatalf("D5 가 장부 갈래에 막혔다 %+v", r)
	}
	if r := devRow(t, rows, DevRowGit, DeviceScopeDevice); r.Why != CritLedgerCap {
		t.Fatalf("D1 %+v", r)
	}
	in = devGood()
	in.ReadFailed = 1
	if r := devRow(t, DeviceCriteria(in), DevRowCPU, DeviceScopeDevice); r.Why != CritLedgerRead {
		t.Fatalf("못 읽음 D5 %+v", r)
	}
}

// 경계: D5 는 1% 미만이어야 통과(같으면 미달), 단조 경과 0 은 분모 0. D3 는 5% 까지 통과. D4 는 충돌 하나로 미달. D2 는 60초까지 통과.
func TestDeviceBounds(t *testing.T) {
	in := devGood()
	in.CPUMS, in.CPUUpMS = 10, 1000
	if r := devRow(t, DeviceCriteria(in), DevRowCPU, DeviceScopeDevice); r.Verdict != VerdictFail || r.Why != CritBelow {
		t.Fatalf("CPU 1%% %+v", r)
	}
	in.CPUMS = 9
	if r := devRow(t, DeviceCriteria(in), DevRowCPU, DeviceScopeDevice); r.Verdict != VerdictPass {
		t.Fatalf("CPU 0.9%% %+v", r)
	}
	in.CPUUpMS = 0
	if r := devRow(t, DeviceCriteria(in), DevRowCPU, DeviceScopeDevice); r.Why != CritZero {
		t.Fatalf("CPU 경과 0 %+v", r)
	}
	in = devGood()
	in.Scopes[DeviceScopeOps] = DeviceScopeIn{WaitN: DeviceWaitMinN, WaitP95S: DeviceWaitP95Max, SyncN: 100, SyncMissed: 5, SeqChecked: 10}
	rows := DeviceCriteria(in)
	for _, id := range []string{DevRowWait, DevRowSync, DevRowStale} {
		if r := devRow(t, rows, id, DeviceScopeOps); r.Verdict != VerdictPass {
			t.Fatalf("경계 안 %+v", r)
		}
	}
	in.Scopes[DeviceScopeOps] = DeviceScopeIn{WaitN: DeviceWaitMinN, WaitP95S: DeviceWaitP95Max + 0.1, SyncN: 100, SyncMissed: 6, SeqChecked: 10,
		SeqConflict: 1}
	rows = DeviceCriteria(in)
	for _, id := range []string{DevRowWait, DevRowSync, DevRowStale} {
		if r := devRow(t, rows, id, DeviceScopeOps); r.Verdict != VerdictFail || r.Why != CritBelow {
			t.Fatalf("경계 밖 %+v", r)
		}
	}
	in.GitP95 = DeviceGitP95Max + 1
	if r := devRow(t, DeviceCriteria(in), DevRowGit, DeviceScopeDevice); r.Verdict != VerdictFail {
		t.Fatalf("git %+v", r)
	}
}

// 실험실 줄은 보고만: lab 미달은 전체 판정에 안 들고, ops 미달은 든다. 순번 분모 0(인증 오류만 등)은 판정 불가.
func TestDeviceOverallIsOpsOnly(t *testing.T) {
	in := devGood()
	lab := in.Scopes[DeviceScopeLab]
	lab.SyncMissed = lab.SyncN
	in.Scopes[DeviceScopeLab] = lab
	rows := DeviceCriteria(in)
	if r := devRow(t, rows, DevRowSync, DeviceScopeLab); r.Verdict != VerdictFail {
		t.Fatalf("lab D3 %+v", r)
	}
	if v, why := DeviceOverall(rows); v != VerdictPass {
		t.Fatalf("lab 미달이 전체에 들었다 %s %s", v, why)
	}
	ops := in.Scopes[DeviceScopeOps]
	ops.SyncMissed = 10 // 100 중 10 - 5% 넘음
	in.Scopes[DeviceScopeOps] = ops
	if v, why := DeviceOverall(DeviceCriteria(in)); v != VerdictFail || why != DevRowSync {
		t.Fatalf("ops 미달 %s %s", v, why)
	}
	in = devGood()
	in.Scopes[DeviceScopeOps] = DeviceScopeIn{WaitN: DeviceWaitMinN, SyncN: DeviceSyncMinN}
	rows = DeviceCriteria(in)
	if r := devRow(t, rows, DevRowStale, DeviceScopeOps); r.Verdict != VerdictUndecided || r.Why != CritZero {
		t.Fatalf("순번 분모 0 %+v", r)
	}
	if v, _ := DeviceOverall(rows); v != VerdictUndecided {
		t.Fatalf("순번 분모 0 전체 %s", v)
	}
	if !DeviceDecides(ShadowRow{Scope: DeviceScopeDevice}) || !DeviceDecides(ShadowRow{Scope: DeviceScopeOps}) ||
		DeviceDecides(ShadowRow{Scope: DeviceScopeLab}) {
		t.Fatal("DeviceDecides")
	}
}
