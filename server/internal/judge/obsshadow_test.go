package judge

import (
	"crypto/sha256"
	"encoding/hex"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/kweiza/flightdeck/internal/model"
)

// 관측 그림자의 순수 판정 시험(그림자 설계 13절 T-A1 · A2 · A10 · A11 · A12 · A14 · A15 · A18 의 순수 몫). 기대값은 표로 고정한다.

// T-A1: 축 하나의 결과 - 관측 실패가 먼저, 다음 마운트 실패, 둘 다 값이면 집합 비교.
func TestShadowCompareTable(t *testing.T) {
	for _, c := range []struct {
		name       string
		obs, mount ShadowFact
		want       string
	}{
		{"같은 집합(순서 · 중복 무관)", ShadowFact{Vals: []string{"b", "a"}}, ShadowFact{Vals: []string{"a", "b", "a"}}, ShadowEqual},
		{"빈 것 둘", ShadowFact{}, ShadowFact{}, ShadowEqual},
		{"다름", ShadowFact{Vals: []string{"a"}}, ShadowFact{Vals: []string{"b"}}, ShadowDiffer},
		{"관측 잘림", ShadowFact{Fail: "truncated"}, ShadowFact{Vals: []string{"a"}}, ShadowFailObs},
		{"관측 errors", ShadowFact{Fail: "axis_error"}, ShadowFact{Fail: "timeout"}, ShadowFailObs},
		{"관측 칸 없음", ShadowFact{Fail: "missing"}, ShadowFact{}, ShadowFailObs},
		{"마운트 실패", ShadowFact{Vals: []string{"a"}}, ShadowFact{Fail: "exit_status"}, ShadowFailMount},
		{"마운트 시간", ShadowFact{}, ShadowFact{Fail: "timeout"}, ShadowFailMount},
		{"마운트 16 MiB", ShadowFact{}, ShadowFact{Fail: "too_large"}, ShadowFailMount},
	} {
		if got := ShadowCompare(c.obs, c.mount); got != c.want {
			t.Errorf("%s: %s, 기대 %s", c.name, got, c.want)
		}
	}
}

// T-A2: 미커밋 두 층. 해상도 층은 `d/` 로 접어 견주고, 파일 단위 층이 형제 누락을 잡는다.
func TestUncommittedTwoLayers(t *testing.T) {
	for _, c := range []struct {
		name         string
		mount, obs   []string
		eq           bool
		onlyM, onlyO int
	}{
		{"새/ ↔ 새/a 같음(해상도)", []string{"새/"}, []string{"새/a"}, true, 0, 0},
		{"새/ ↔ 빈 것 다름", []string{"새/"}, nil, false, 1, 0},
		{"형제 누락은 해상도로는 같다", []string{"새/"}, []string{"새/a"}, true, 0, 0},
		{"관측에만", []string{"a.go"}, []string{"a.go", "b.go"}, false, 0, 1},
		{"마운트에만", []string{"a.go", "c.go"}, []string{"a.go"}, false, 1, 0},
		{"이름 변경 원본까지", []string{"old.go", "new.go"}, []string{"new.go", "old.go"}, true, 0, 0},
		{"가장 긴 d/ 가 이긴다", []string{"a/", "a/b/"}, []string{"a/x", "a/b/y"}, true, 0, 0},
	} {
		eq, m, o := UncommittedAtMountResolution(c.mount, c.obs)
		if eq != c.eq || m != c.onlyM || o != c.onlyO {
			t.Errorf("%s: (%v %d %d), 기대 (%v %d %d)", c.name, eq, m, o, c.eq, c.onlyM, c.onlyO)
		}
	}
	// 둘째 층: `새/` 실제 a · b, 관측 a 만 → 다름(마운트에만 1).
	if eq, m, o := UntrackedComplete([]string{"새/a", "새/b"}, []string{"새/a", "x.go"}, "새/"); eq || m != 1 || o != 0 {
		t.Errorf("형제 누락을 못 잡았다: (%v %d %d)", eq, m, o)
	}
	if eq, _, _ := UntrackedComplete([]string{"새/a", "새/b"}, []string{"새/b", "새/a"}, "새/"); !eq {
		t.Error("같은 파일 집합을 다르다고 했다")
	}
}

// T-A10: 기기 몫 상태 표.
func TestObsDeviceStateTable(t *testing.T) {
	recv := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	old := 10 * time.Minute
	for _, c := range []struct {
		name       string
		in         ShadowDeviceIn
		state, why string
	}{
		{"행 없음", ShadowDeviceIn{}, DevUnknown, WhyNone},
		{"신선", ShadowDeviceIn{HasRow: true, Age: 3 * time.Second}, DevFresh, ""},
		{"신선 · 120초 경계", ShadowDeviceIn{HasRow: true, Age: ShadowFreshAge}, DevFresh, ""},
		{"신선인데 잘림", ShadowDeviceIn{HasRow: true, Age: time.Second, Truncated: true}, DevUnknown, WhyTruncated},
		{"신선인데 errors", ShadowDeviceIn{HasRow: true, Age: time.Second, AxisError: true}, DevUnknown, WhyAxisError},
		{"조용함(말 없음 + 허브 무연결 확인)", ShadowDeviceIn{HasRow: true, Age: old, LastSeen: recv, ReceivedAt: recv, HubKnown: true}, DevQuiet, ""},
		{"허브 모름 → unseen", ShadowDeviceIn{HasRow: true, Age: old, LastSeen: recv, ReceivedAt: recv}, DevUnknown, WhyUnseen},
		{"허브가 연결을 봤다 · 활동 → stale", ShadowDeviceIn{HasRow: true, Age: old, LastSeen: recv, ReceivedAt: recv, HubKnown: true,
			HubSeen: true, Active: true}, DevUnknown, WhyStale},
		{"말했다 · 활동 → stale", ShadowDeviceIn{HasRow: true, Age: old, LastSeen: recv.Add(time.Minute), ReceivedAt: recv, HubKnown: true,
			Active: true}, DevUnknown, WhyStale},
		{"말했다 · 쉼 → slow_cadence", ShadowDeviceIn{HasRow: true, Age: old, LastSeen: recv.Add(time.Minute), ReceivedAt: recv, HubKnown: true},
			DevUnknown, WhySlowCadence},
	} {
		st, why := ObsDeviceState(c.in)
		if st != c.state || why != c.why {
			t.Errorf("%s: %s/%s, 기대 %s/%s", c.name, st, why, c.state, c.why)
		}
	}
	// 가장 나쁜 것.
	if s, w := WorseDeviceState(DevFresh, "", DevQuiet, ""); s != DevQuiet || w != "" {
		t.Errorf("fresh < quiet: %s/%s", s, w)
	}
	if s, w := WorseDeviceState(DevUnknown, WhyAxisError, DevUnknown, WhyNone); s != DevUnknown || w != WhyNone {
		t.Errorf("none 이 가장 나쁘다: %s/%s", s, w)
	}
	if s, _ := WorseDeviceState(DevUnknown, WhySlowCadence, DevQuiet, ""); s != DevUnknown {
		t.Errorf("unknown > quiet: %s", s)
	}
}

// T-A11(순수 몫): pick 재판정은 실제 인자를 쓰고 git 몫만 관측으로 간다.
func TestShadowPickRejudge(t *testing.T) {
	live := []LiveSession{
		{ID: "me", CCSessionID: "cc-me", Paths: []string{"x.go"}},
		{ID: "twin", CCSessionID: "cc-me", Paths: []string{"a.go"}},       // 같은 대화 카드
		{ID: "foot", CCSessionID: "cc-f", Paths: []string{"a.go"}},        // 발자국으로 겹침
		{ID: "brn", CCSessionID: "cc-b", Paths: []string{"z.go"}},         // 브랜치 경로로만 겹친다
		{ID: "det", CCSessionID: "cc-d", Paths: []string{"z.go"}},         // detached - 브랜치 경로 안 더함
		{ID: "rej", CCSessionID: "cc-r", Paths: []string{"q.go"}},         // 거절 구성원 경로만 겹친다
		{ID: "sib", CCSessionID: "cc-s", Paths: []string{"a.go"}},         // 형제 프로젝트 - 그대로
		{ID: "mnt", CCSessionID: "cc-m", Paths: []string{"b.go", "a.go"}}, // 마운트 미커밋(a.go)으로만 겹친다 - 관측은 깨끗하다
	}
	cards := map[string]ShadowCardMount{
		"me": {}, "twin": {Footprint: []string{"a.go"}}, "foot": {Footprint: []string{"a.go"}},
		"brn": {Footprint: nil, BranchAdded: true}, "det": {Footprint: nil, BranchAdded: false}, "rej": {Footprint: []string{"q.go"}},
		"mnt": {Footprint: []string{"b.go"}},
	}
	obs := map[string]ShadowCardObs{
		"twin": {UncKnown: true, ChangedKnown: true},
		"foot": {UncKnown: false}, // 미커밋 축만 실패 - 발자국으로 겹친 것은 그대로 overlap
		"brn":  {UncKnown: true, ChangedKnown: true, Changed: []string{"a.go"}},
		"det":  {UncKnown: true, ChangedKnown: true, Changed: []string{"a.go"}},
		"rej":  {UncKnown: true, ChangedKnown: true},
		"mnt":  {UncKnown: true, ChangedKnown: true},
	}
	// 대상 경로는 성공 구성원 합집합(a.go)뿐이다 - 거절 구성원의 q.go 는 안 든다.
	got := ShadowPickRejudge([]string{"a.go"}, live, "me", "cc-me", nil, cards, obs)
	want := map[string]string{"foot": ObsOverlap, "brn": ObsOverlap, "det": ObsNone, "rej": ObsNone, "mnt": ObsNone}
	if len(got) != len(want) {
		t.Fatalf("세션 수 %d: %v", len(got), got)
	}
	for id, w := range want {
		if got[id] != w {
			t.Errorf("%s: %s, 기대 %s", id, got[id], w)
		}
	}
	if _, ok := got["twin"]; ok {
		t.Error("같은 대화 카드를 판정에 넣었다")
	}
	// 축 하나만 모르고 안 겹치면 unknown(none 이 아니다).
	got = ShadowPickRejudge([]string{"k.go"}, live, "me", "cc-me", nil, cards, obs)
	if got["foot"] != ObsUnknown || got["brn"] != ObsNone {
		t.Errorf("모르는 축: foot=%s brn=%s", got["foot"], got["brn"])
	}
	// 발자국만으로 다시 부르면 발자국으로 겹친 세션만 남는다(S4 분모에서 뺄 쌍 - I4). 같은 대화 · 요청 세션은 빠지고, 카드가 아닌 형제
	// 프로젝트 세션은 원래 경로 그대로다. 붙잡은 live 는 안 바뀐다.
	fp := ShadowFootprintHits([]string{"a.go"}, live, "me", "cc-me", nil, cards)
	if !fp["foot"] || !fp["sib"] || fp["mnt"] || fp["brn"] || fp["twin"] || fp["me"] || len(fp) != 2 {
		t.Errorf("발자국만 겹침: %v - foot · sib 만이어야 한다", fp)
	}
	if !slices.Equal(live[7].Paths, []string{"b.go", "a.go"}) {
		t.Errorf("붙잡은 live 를 바꿨다: %v", live[7].Paths)
	}
}

// T-A11 (마) · (바): 놓침 분류와 해상도 산물.
func TestShadowMissClassAndArtifact(t *testing.T) {
	for _, c := range []struct {
		age  time.Duration
		want string
	}{{3 * time.Second, MissWrong}, {ShadowWrongAge, MissWrong}, {40 * time.Second, MissAged}} {
		if got := ShadowMissClass(false, 0, c.age); got != c.want {
			t.Errorf("나이 %s: %s, 기대 %s", c.age, got, c.want)
		}
	}
	// 해상도 산물 면제는 증거(미추적 목록)를 T_cap 뒤 ShadowArtifactLagMax 안에 읽었을 때만이다 - 늦게 읽은 목록은 그 사이 지워진 대상
	// 파일을 못 본다(진짜 놓침이 산물로 숨지 않게).
	for _, c := range []struct {
		lag, age time.Duration
		want     string
	}{
		{time.Second, time.Second, MissResolution},
		{ShadowArtifactLagMax, 40 * time.Second, MissResolution},
		{ShadowArtifactLagMax + time.Millisecond, time.Second, MissWrong},
		{time.Minute, 40 * time.Second, MissAged},
	} {
		if got := ShadowMissClass(true, c.lag, c.age); got != c.want {
			t.Errorf("해상도 산물 · 증거 시차 %s · 나이 %s: %s, 기대 %s", c.lag, c.age, got, c.want)
		}
	}
	pairs := [][2]string{{"d/b", "d/"}}
	for _, c := range []struct {
		name string
		u    map[string][]string
		want bool
	}{
		{"대상 파일이 실제로 없다", map[string][]string{"d/": {"d/a"}}, true},
		{"대상 파일이 실제로 있다", map[string][]string{"d/": {"d/a", "d/b"}}, false},
		{"표본 없음", map[string][]string{}, false},
	} {
		if got := ShadowResolutionArtifact(pairs, c.u); got != c.want {
			t.Errorf("%s: %v", c.name, got)
		}
	}
	if ShadowResolutionArtifact([][2]string{{"d/b", "d/b"}}, map[string][]string{"d/b": nil}) {
		t.Error("`d/` 가 아닌 쌍을 해상도 산물로 봤다")
	}
}

// T-A12(순수 몫): pick 이 본 버전은 커밋 번호로 가른다(시계 창 없음) - T_cap 의 번호 이하에 확인된 커밋은 본 것, 넘으면 superseded,
// 고리가 있는데 행 버전이 없으면(기록이 아직 안 닿은 새 커밋) superseded, 고리가 없으면(만료 · 재기동) 행은 T_cap 앞이라 본 것.
func TestShadowPickSeen(t *testing.T) {
	a := ShadowCommit{Ver: ShadowVer{"ga", 100}, Num: 7}
	b := ShadowCommit{Ver: ShadowVer{"gb", 1}, Num: 9} // 재발급 뒤 seq 1
	ring := []ShadowCommit{a, b}
	for _, c := range []struct {
		name    string
		ring    []ShadowCommit
		hasRing bool
		capNum  int64
		row     ShadowVer
		want    bool
	}{
		{"T_cap 바로 앞 커밋(번호 = cap) - 본 것", ring, true, 9, b.Ver, true},
		{"새 세대 seq 1 이 옛 seq 100 뒤를 잇는다", ring, true, 12, b.Ver, true},
		{"pick 뒤 커밋(번호 > cap) - superseded", ring, true, 8, b.Ver, false},
		{"앞 것을 본 pick 의 행이 그대로", ring, true, 8, a.Ver, true},
		{"고리에 안 닿은 새 커밋 - superseded", ring, true, 12, ShadowVer{"gb", 2}, false},
		{"고리 만료 · 재기동 - 행은 T_cap 앞", nil, false, 3, ShadowVer{"gb", 5}, true},
	} {
		if got := ShadowPickSeen(c.ring, c.hasRing, c.capNum, c.row); got != c.want {
			t.Errorf("%s: %v, 기대 %v", c.name, got, c.want)
		}
	}
	// 세대가 다르면 seq 가 같아도 다른 버전이다.
	if (ShadowVer{"ga", 1}) == (ShadowVer{"gb", 1}) {
		t.Fatal("세대를 무시했다")
	}
	if ShadowGen("cred-a") == ShadowGen("cred-b") || len(ShadowGen("x")) != 16 {
		t.Error("세대 지문")
	}
}

// T-A14(순수 몫): 예산 · 지문 · 꼴 상한 · 원문 0.
func TestShadowEventBudget(t *testing.T) {
	t0 := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	b := NewShadowEventBudget(t0, 0)
	n := 0
	for i := 0; i < 10; i++ {
		if b.Allow("p\x00head", t0) {
			n++
		}
	}
	if n != ShadowEventBurst {
		t.Fatalf("순간 %d, 기대 %d", n, ShadowEventBurst)
	}
	if b.Allow("p\x00head", t0.Add(ShadowEventRefill-time.Second)) {
		t.Error("회복 전에 냈다")
	}
	if !b.Allow("p\x00head", t0.Add(ShadowEventRefill)) {
		t.Error("10분 뒤 회복이 없다")
	}
	// 전체 시간당 30 - 기동 때 원장에서 센 수로 시작한다(재기동해도 다시 차지 않는다).
	b = NewShadowEventBudget(t0, ShadowEventHourMax-1)
	if !b.Allow("p\x00a", t0) || b.Allow("p\x00b", t0) {
		t.Error("시간당 상한이 기동 셈을 안 이었다")
	}
	if !b.Allow("p\x00c", t0.Add(time.Hour+time.Second)) {
		t.Error("한 시간 뒤에도 막혔다")
	}
	// 지문 = sha256(project ‖ 0 ‖ 원문) 앞 12 hex.
	h := sha256.Sum256([]byte("proj\x00src/a.go"))
	if got := ShadowFP("proj", "src/a.go"); got != hex.EncodeToString(h[:])[:12] {
		t.Errorf("지문 %s", got)
	}
	// 꼴 상한 2 KiB - 넘으면 지문 목록을 비운다. 원문은 실을 칸이 없다.
	raws := []string{`/Users/someone/secret/a.go`, `C:\work\b.go`, `\\srv\share\c.go`, "feature/비밀-브랜치"}
	d := ShadowDisagree{V: 2, ShadowV: ShadowVersion, Axis: AxisChanged, Class: "differ", OnlyObsFP: ShadowFPs("p", raws),
		Reason: strings.Repeat("x", 3000)}
	body := string(ShadowDisagreeBody(d))
	if len(body) > ShadowEventBytesMax+3100 {
		t.Errorf("payload %d", len(body))
	}
	for _, r := range raws {
		if strings.Contains(body, r) {
			t.Errorf("원문 %q 가 실렸다", r)
		}
	}
	if len(ShadowFPs("p", make([]string, 20))) != ShadowFPListMax {
		t.Error("지문 목록 상한")
	}
}

// T-A15(순수 몫): 덮음은 맥박이 실제로 뛴 초만 - 90초 넘는 틈 · 벽시계 역행은 끊는다.
func TestShadowBeat(t *testing.T) {
	for _, c := range []struct {
		name       string
		wall, mono time.Duration
		alive      time.Duration
		cut        bool
	}{
		{"정상 30초", 30 * time.Second, 30 * time.Second, 30 * time.Second, false},
		{"경계 90초", ShadowBeatGapMax, ShadowBeatGapMax, ShadowBeatGapMax, false},
		{"6시간 잠", 6 * time.Hour, 6 * time.Hour, 0, true},
		{"단조만 멈춤(일시 정지)", 30 * time.Second, 2 * time.Hour, 0, true},
		{"벽시계 역행", -time.Minute, 30 * time.Second, 0, true},
	} {
		a, cut := ShadowBeat(c.wall, c.mono)
		if a != c.alive || cut != c.cut {
			t.Errorf("%s: (%s %v)", c.name, a, cut)
		}
	}
}

// T-A6(순수 몫): 예정 = 결말 + 유실. 결말이 예정보다 많으면 판정 불가.
func TestShadowAxisBalance(t *testing.T) {
	c := ShadowAxisCount{Planned: 60}
	for i := 0; i < 8; i++ {
		c.Add(ShadowEqual)
	}
	c.Skip(NotRunDeadline, 52)
	if lost, ok := c.Balance(); !ok || lost != 0 {
		t.Errorf("비교 8 · 미실행 52 · 예정 60: lost=%d ok=%v", lost, ok)
	}
	c.Planned = 61
	if lost, ok := c.Balance(); !ok || lost != 1 {
		t.Errorf("유실 1: %d %v", lost, ok)
	}
	c.Planned = 59
	if _, ok := c.Balance(); ok {
		t.Error("결말 > 예정을 맞다고 했다")
	}
}

// T-A18: 나무 - 커밋 대응, 빠진 열쇠 셈, 수집기와 같은 거르기.
func TestShadowTreeCompare(t *testing.T) {
	head := strings.Repeat("a", 40)
	other := strings.Repeat("b", 40)
	obs := ObsTreeRead{Commit: head, Top: []string{"server", "web"}, Present: map[string]bool{"server/x": true}}
	mount := model.TreeFacts{Commit: head, Top: []model.TreeName{{Name: "server"}, {Name: "sub", Gitlink: true}, {Name: "web"},
		{Name: "\uFFFD", Lossy: true}}, Present: map[string]bool{"server/x": true, "web/y": false}}
	// 마운트 top 에 gitlink · 치환 이름이 있다 - 거른 뒤는 같은데 잘림 표지가 선다. 관측도 잘림을 달았으면 같다.
	obs.TopTruncated = true
	v := ShadowTreeCompare(obs, []string{head}, []string{"server/x", "web/y"}, mount, "", utf8.ValidString)
	if v.Result != ShadowEqual || v.Missing != 1 {
		t.Errorf("거르기 뒤 같음 + 빠진 열쇠 1: %+v", v)
	}
	// 나무 커밋이 head 가 아니면 다름 - 그 커밋을 마운트에 되물어 일치시키지 않는다.
	bad := obs
	bad.Commit = other
	if v := ShadowTreeCompare(bad, []string{head}, nil, mount, "", utf8.ValidString); v.Result != ShadowDiffer {
		t.Errorf("틀린 나무 커밋: %+v", v)
	}
	// present 값이 다르면 다름.
	diff := obs
	diff.Present = map[string]bool{"server/x": false}
	if v := ShadowTreeCompare(diff, []string{head}, nil, mount, "", utf8.ValidString); v.Result != ShadowDiffer {
		t.Errorf("present 다름: %+v", v)
	}
	if v := ShadowTreeCompare(obs, []string{head}, nil, mount, "timeout", utf8.ValidString); v.Result != ShadowFailMount {
		t.Errorf("마운트 실패: %+v", v)
	}
	// fork 나무 (A): 같은 커밋 · 물은 경로를 다 품은 나무만.
	if _, ok := ObsTreeAt([]ObsTreeRead{obs}, head, []string{"server/x"}); !ok {
		t.Error("품은 나무를 못 찾았다")
	}
	if _, ok := ObsTreeAt([]ObsTreeRead{obs}, head, []string{"server/x", "web/y"}); ok {
		t.Error("다 안 품은 나무를 냈다")
	}
	if _, ok := ObsTreeAt([]ObsTreeRead{obs}, other, nil); ok {
		t.Error("다른 커밋의 나무를 냈다")
	}
}

// 수집기와 그림자가 같은 거르기 한 벌을 쓴다(gitlink 빼기 · 치환 이름 잘림 · 200 자르기).
func TestObsTreeTop(t *testing.T) {
	var names []model.TreeName
	for i := 0; i < model.ObsTopMax+5; i++ {
		names = append(names, model.TreeName{Name: "n" + strings.Repeat("x", i%3) + string(rune('a'+i%26)) + itoa(i)})
	}
	top, trunc := ObsTreeTop(names, utf8.ValidString)
	if len(top) != model.ObsTopMax || !trunc {
		t.Errorf("200 자르기: %d %v", len(top), trunc)
	}
	top, trunc = ObsTreeTop([]model.TreeName{{Name: "a"}, {Name: "s", Gitlink: true}}, utf8.ValidString)
	if len(top) != 1 || trunc {
		t.Errorf("gitlink 는 빼고 잘림이 아니다: %v %v", top, trunc)
	}
}

func itoa(i int) string {
	const d = "0123456789"
	if i < 10 {
		return d[i : i+1]
	}
	return itoa(i/10) + d[i%10:i%10+1]
}

// 계수 칸은 늘 전부 있다(0 과 「안 잼」을 섞지 않는다), 합치기는 더한다.
func TestShadowTallyMerge(t *testing.T) {
	a, b := NewShadowTally(), NewShadowTally()
	if len(a.Pairs) != len(ShadowAxes) || !a.Empty() {
		t.Fatal("빈 계수")
	}
	b.Axis(AxisHead).Planned = 2
	b.Axis(AxisHead).Add(ShadowEqual)
	b.Axis(AxisHead).Skip(NotRunLate, 1)
	b.PickOf("mount", "active").Fresh = 3
	b.PickOf("mount", "active").Age.Observe(4)
	a.Merge(b)
	a.Merge(b)
	if c := a.Axis(AxisHead); c.Planned != 4 || c.Equal != 2 || c.NotRun[NotRunLate] != 2 {
		t.Errorf("축 합: %+v", c)
	}
	if p := a.Pick["mount/active"]; p.Fresh != 6 || p.Age.Count != 2 || p.Age.Buckets[2] != 2 {
		t.Errorf("기기 몫 합: %+v", p)
	}
	if a.Empty() {
		t.Error("빈 것으로 봤다")
	}
}
