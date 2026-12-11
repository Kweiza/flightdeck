package judge

import (
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/model"
)

// 입구 표지 표: 경로 갈래(화면 · API · 그 밖) × 메서드(조회 · 쓰기) × 머리 값 전수. 기대는 갈래 표에서 손으로 적는다(함수 몸을 되풀지 않는다).
func TestRingByEntry(t *testing.T) {
	const (
		ui    = "ui"
		api   = "api"
		other = "other"
	)
	paths := []struct{ path, cls string }{
		{"/ui/drop", ui}, {"/ui/act", ui}, {"/ui/items/p/x/close", ui}, {"/ui/", ui}, {"/api/v1/handoffs", api},
		{"/api/v1", api}, {"/api/v1/", api}, {"/api/v1/items", api}, {"/api/v1/projects/p/items/x/act", api},
		{"/api/v1x", other}, {"/api/v2/items", other}, {"/ui", other}, {"/healthz", other}, {"/", other}, {"", other},
		{"/board/ui/drop", other},
	}
	methods := []struct {
		m     string
		write bool
	}{
		{http.MethodGet, false}, {http.MethodHead, false}, {http.MethodOptions, false},
		{http.MethodPost, true}, {http.MethodPut, true}, {http.MethodPatch, true}, {http.MethodDelete, true}, {"PROPFIND", true},
	}
	headers := []struct {
		h  string
		ok bool // 쓰기 API 에서 받는 값인가(ledger · 빈 글)
	}{
		{"", true}, {"ledger", true}, {"outside", false}, {"Ledger", false}, {" ledger", false}, {"ledger ", false},
		{"ledger,ledger", false}, {"1", false},
	}
	n := 0
	for _, p := range paths {
		for _, m := range methods {
			for _, h := range headers {
				n++
				got, err := RingByEntry(m.m, p.path, h.h)
				want, wantErr := model.RingOutside, false
				switch {
				case p.cls == ui:
					want = model.RingLedger
				case p.cls == api && m.write && !h.ok:
					want, wantErr = "", true
				case p.cls == api && m.write: // 표지 없는 쓰기도 ledger 다(Python 보드를 걷은 판부터 - 「울리지 않음」 표지는 없다)
					want = model.RingLedger
				}
				if got != want || (err != nil) != wantErr {
					t.Errorf("%s %q 머리 %q: (%q, %v), 기대 (%q, 오류 %v)", m.m, p.path, h.h, got, err, want, wantErr)
				}
				if wantErr {
					var r *DeviceRefusal
					if !errors.As(err, &r) || r.Code != model.CodeBadRing || r.Status() != http.StatusBadRequest {
						t.Errorf("%s %q 머리 %q: 거절이 bad_ring 400 이 아니다: %#v", m.m, p.path, h.h, err)
					}
				}
			}
		}
	}
	if want := len(paths) * len(methods) * len(headers); n != want {
		t.Fatalf("잰 칸 %d, 기대 %d", n, want)
	}
}

func TestRingWhy(t *testing.T) {
	for _, c := range []struct {
		outcome, why string
		ok           bool
	}{
		{model.OutcomeDelivered, "", true}, {model.OutcomeDelivered, model.WhyTimeout, false},
		{model.OutcomeUnknown, model.WhyWriteTimeout, true}, {model.OutcomeUnknown, model.WhyWriteBroken, true},
		{model.OutcomeUnknown, "", false}, {model.OutcomeUnknown, model.WhyTimeout, false},
		{model.OutcomeFailed, model.WhyDeadNoSocket, true}, {model.OutcomeFailed, model.WhyDeadRefused, true},
		{model.OutcomeFailed, model.WhyTimeout, true}, {model.OutcomeFailed, model.WhyStaleRegistration, true},
		{model.OutcomeFailed, model.WhyNotLocal, true}, {model.OutcomeFailed, model.WhyCCMismatch, true},
		{model.OutcomeFailed, "", false}, {model.OutcomeFailed, model.WhyWriteBroken, false},
		{model.OutcomeExpired, model.WhyLease, true}, {model.OutcomeExpired, model.WhyWithdrawn, true},
		{model.OutcomeExpired, model.WhyLapsed, true}, {model.OutcomeExpired, model.WhySuperseded, true},
		{model.OutcomeExpired, model.WhyClosed, true}, {model.OutcomeExpired, model.WhyActor, false},
		{model.OutcomeSkipped, model.WhyActor, true}, {model.OutcomeSkipped, "", false},
		{"planned", "", false}, {"", "", false},
	} {
		if got := RingWhy(c.outcome, c.why); got != c.ok {
			t.Errorf("RingWhy(%q, %q) = %v, 기대 %v", c.outcome, c.why, got, c.ok)
		}
	}
}

func TestDeviceStatus(t *testing.T) {
	want := map[string]int{
		model.CodeBadRing: 400, model.CodeTooManySessions: 400, model.CodeBadSessions: 400, model.CodeDupAttempt: 400,
		model.CodeBadWhy: 400, model.CodeBadReport: 400, model.CodeSessionForbidden: 403, model.CodeAttemptForbidden: 403,
		model.CodeAgentConflict: 409, model.CodeAgentSuperseded: 409, model.CodeSeqConflict: 409, model.CodeAttemptSettled: 409,
	}
	var codes []string
	for c, s := range want {
		codes = append(codes, c)
		if got := DeviceStatus(c); got != s {
			t.Errorf("DeviceStatus(%q) = %d, 기대 %d", c, got, s)
		}
	}
	slices.Sort(codes)
	if !slices.Equal(DeviceCodes(), codes) {
		t.Errorf("DeviceCodes() = %v, 기대 %v", DeviceCodes(), codes)
	}
	if got := DeviceStatus("nope"); got != 500 {
		t.Errorf("모르는 코드 = %d, 기대 500", got)
	}
}

const (
	agentA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	agentB = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	run1   = "11111111111111111111111111111111"
	run2   = "22222222222222222222222222222222"
)

func TestChargeOccupancy(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	row := func(agent, run string, gen int64, ago time.Duration) *DeviceReportRow {
		return &DeviceReportRow{Agent: agent, Run: run, Gen: gen, Seq: 7, BodySHA: "x", ReportedAt: now.Add(-ago)}
	}
	charge := func(agent, run string, prev int64) model.DeviceSessionsPut {
		return model.DeviceSessionsPut{Agent: agent, Run: run, Gen: 0, PrevGen: &prev, Seq: 1}
	}
	hold := func(agent, run string, gen int64) model.DeviceSessionsPut {
		return model.DeviceSessionsPut{Agent: agent, Run: run, Gen: gen, Seq: 8}
	}
	for _, c := range []struct {
		name string
		row  *DeviceReportRow
		req  model.DeviceSessionsPut
		want ChargeVerdict
	}{
		{"재생-같은 실행의 다시 보낸 차지", row(agentA, run1, 3, time.Second), charge(agentA, run1, 2), ChargeVerdict{Kind: ChargeReplay, Gen: 3}},
		{"재생-prev 가 어긋나도 같은 실행", row(agentA, run1, 3, time.Hour), charge(agentA, run1, 9), ChargeVerdict{Kind: ChargeReplay, Gen: 3}},
		{"새 행-prev + 1", nil, charge(agentA, run1, 4), ChargeVerdict{Kind: ChargeNew, Gen: 5}},
		{"새 행-prev 0", nil, charge(agentA, run1, 0), ChargeVerdict{Kind: ChargeNew, Gen: 1}},
		{"뒤 실행-같은 agent prev = 행", row(agentA, run1, 3, time.Second), charge(agentA, run2, 3), ChargeVerdict{Kind: ChargeNew, Gen: 4}},
		{"옛 실행 늦은 차지-120초 안 409", row(agentA, run2, 4, 10*time.Second), charge(agentA, run1, 3),
			ChargeVerdict{Kind: ChargeConflict, Gen: 4, RetryAfterS: 110}},
		{"다른 agent-120초 안 409 올림", row(agentB, run2, 4, 119*time.Second+500*time.Millisecond), charge(agentA, run1, 0),
			ChargeVerdict{Kind: ChargeConflict, Gen: 4, RetryAfterS: 1}},
		{"다른 agent-120초 경계에서 넘김", row(agentB, run2, 4, 120*time.Second), charge(agentA, run1, 0), ChargeVerdict{Kind: ChargeNew, Gen: 5}},
		{"다른 agent-넘김", row(agentB, run2, 4, time.Hour), charge(agentA, run1, 0), ChargeVerdict{Kind: ChargeNew, Gen: 5}},
		{"행 시각이 앞-창 전부", row(agentB, run2, 4, -30*time.Second), charge(agentA, run1, 0),
			ChargeVerdict{Kind: ChargeConflict, Gen: 4, RetryAfterS: 120}},
		{"유지-같은 점유", row(agentA, run1, 3, time.Hour), hold(agentA, run1, 3), ChargeVerdict{Kind: ChargeHold, Gen: 3}},
		{"유지-행 없음", nil, hold(agentA, run1, 3), ChargeVerdict{Kind: ChargeSuperseded}},
		{"유지-다른 agent", row(agentB, run1, 3, 0), hold(agentA, run1, 3), ChargeVerdict{Kind: ChargeSuperseded}},
		{"유지-다른 실행", row(agentA, run2, 3, 0), hold(agentA, run1, 3), ChargeVerdict{Kind: ChargeSuperseded}},
		{"유지-옛 세대", row(agentA, run1, 4, 0), hold(agentA, run1, 3), ChargeVerdict{Kind: ChargeSuperseded}},
	} {
		if got := ChargeOccupancy(c.row, c.req, now); got != c.want {
			t.Errorf("%s: %+v, 기대 %+v", c.name, got, c.want)
		}
	}
}

func TestSessionsSeq(t *testing.T) {
	row := DeviceReportRow{Seq: 5, BodySHA: "s"}
	for _, c := range []struct {
		seq  int64
		sha  string
		want SeqKind
	}{{4, "s", SeqStale}, {4, "t", SeqStale}, {5, "s", SeqUnchanged}, {5, "t", SeqConflict}, {6, "s", SeqApply}, {6, "t", SeqApply}} {
		if got := SessionsSeq(row, c.seq, c.sha); got != c.want {
			t.Errorf("seq %d sha %q: %v, 기대 %v", c.seq, c.sha, got, c.want)
		}
	}
}

func TestObserveSession(t *testing.T) {
	t0 := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	now := t0.Add(time.Minute)
	rel, on := "apps/p", true
	prev := &DeviceSessionState{Reg: "0123456789abcdef", LaunchRel: &rel, Attended: &on, ObsGen: 3, Obs: 5, ObservedAt: t0}
	obs := func(reg string, n int64, mods ...func(*model.DeviceSessionObs)) model.DeviceSessionObs {
		o := model.DeviceSessionObs{ID: "s1", Reg: reg, Obs: n}
		for _, m := range mods {
			m(&o)
		}
		return o
	}
	nullRel := func(o *model.DeviceSessionObs) { o.LaunchRel = model.OptString{Set: true, Null: true} }
	newRel := func(o *model.DeviceSessionObs) { o.LaunchRel = model.OptString{Set: true, V: "docs"} }
	for _, c := range []struct {
		name       string
		prev       *DeviceSessionState
		o          model.DeviceSessionObs
		gen        int64
		rose       bool
		obsGen     int64
		obsN       int64
		at         time.Time
		rel        *string
		attendedOn bool // 기대 Attended 가 &true 인가(아니면 nil)
	}{
		{"새 행-요청 값", nil, obs("0123456789abcdef", 1), 3, true, 3, 1, now, nil, false},
		{"오름", prev, obs("0123456789abcdef", 6), 3, true, 3, 6, now, &rel, true},
		{"캐시 재전송-그대로", prev, obs("0123456789abcdef", 5), 3, false, 3, 5, t0, &rel, true},
		{"새 세대-작은 obs 도 오름", prev, obs("0123456789abcdef", 1), 4, true, 4, 1, now, &rel, true},
		{"같은 reg-null 은 비운다", prev, obs("0123456789abcdef", 6, nullRel), 3, true, 3, 6, now, nil, true},
		{"같은 reg-값은 값", prev, obs("0123456789abcdef", 6, newRel), 3, true, 3, 6, now, ptr("docs"), true},
		{"reg 바뀜-생략은 비운다", prev, obs("fedcba9876543210", 6), 3, true, 3, 6, now, nil, false},
	} {
		got, rose := ObserveSession(c.prev, c.o, c.gen, now)
		if rose != c.rose || got.ObsGen != c.obsGen || got.Obs != c.obsN || !got.ObservedAt.Equal(c.at) || got.Reg != c.o.Reg {
			t.Errorf("%s: %+v 오름 %v", c.name, got, rose)
		}
		if (got.LaunchRel == nil) != (c.rel == nil) || (got.LaunchRel != nil && *got.LaunchRel != *c.rel) {
			t.Errorf("%s: launch_rel %v, 기대 %v", c.name, got.LaunchRel, c.rel)
		}
		if (got.Attended != nil && *got.Attended) != c.attendedOn || (got.Attended == nil) == c.attendedOn {
			t.Errorf("%s: attended %v, 기대 켜짐 %v", c.name, got.Attended, c.attendedOn)
		}
	}
	if !ObsRewound(prev, obs("0123456789abcdef", 4), 3) || ObsRewound(prev, obs("0123456789abcdef", 4), 4) ||
		ObsRewound(prev, obs("0123456789abcdef", 5), 3) || ObsRewound(nil, obs("0123456789abcdef", 1), 3) {
		t.Error("되감김은 같은 세대에서 작은 obs 일 때만이다")
	}
}

func ptr[T any](v T) *T { return &v }

func TestCheckSessionsPut(t *testing.T) {
	ok := func() model.DeviceSessionsPut {
		return model.DeviceSessionsPut{Agent: agentA, Run: run1, Gen: 0, PrevGen: ptr(int64(0)), Seq: 1,
			Sessions: []model.DeviceSessionObs{{ID: "s1", Reg: "0123456789abcdef", Obs: 1}}}
	}
	if r := CheckSessionsPut(ok()); r != nil {
		t.Fatalf("맞는 꼴을 거절했다: %v", r)
	}
	many := ok()
	many.Sessions = nil
	for i := range model.DeviceSessionsMax + 1 {
		many.Sessions = append(many.Sessions, model.DeviceSessionObs{ID: "s" + strings.Repeat("x", i), Reg: "0123456789abcdef", Obs: 1})
	}
	full := ok()
	full.Sessions = many.Sessions[:model.DeviceSessionsMax]
	if r := CheckSessionsPut(full); r != nil {
		t.Errorf("상한 %d 개를 거절했다: %v", model.DeviceSessionsMax, r)
	}
	// 세션 하나가 까닭인 거절은 error.current 에 그 세션들(요청 순서 · 겹침 없이)을 짚고, 목록 전체의 꼴은 짚지 않는다(아래 표의 named).
	two := func(r *model.DeviceSessionsPut) {
		r.Sessions = append(r.Sessions, model.DeviceSessionObs{ID: "s2", Reg: "0123456789abcdef", Obs: 1},
			model.DeviceSessionObs{ID: "s3", Reg: "0123456789abcdef", Obs: 1})
	}
	for _, c := range []struct {
		name  string
		mod   func(*model.DeviceSessionsPut)
		code  string
		named []string
	}{
		{"agent 꼴", func(r *model.DeviceSessionsPut) { r.Agent = "A" + agentA[1:] }, model.CodeBadSessions, nil},
		{"세션 둘의 꼴 - 둘 다 짚는다", func(r *model.DeviceSessionsPut) {
			two(r)
			r.Sessions[1].Obs, r.Sessions[2].Reg = 0, "x"
		}, model.CodeBadSessions, []string{"s2", "s3"}},
		{"겹친 id 는 한 번", func(r *model.DeviceSessionsPut) {
			two(r)
			r.Sessions[2].ID = "s2"
		}, model.CodeBadSessions, []string{"s2"}},
		{"긴 id 는 잘라 짚는다", func(r *model.DeviceSessionsPut) { r.Sessions[0].ID = strings.Repeat("가", 200) }, model.CodeBadSessions,
			[]string{SessionRef(strings.Repeat("가", 200))}},
		{"run 꼴", func(r *model.DeviceSessionsPut) { r.Run = run1[:31] }, model.CodeBadSessions, nil},
		{"gen 음수", func(r *model.DeviceSessionsPut) { r.Gen = -1 }, model.CodeBadSessions, nil},
		{"차지에 prev 없음", func(r *model.DeviceSessionsPut) { r.PrevGen = nil }, model.CodeBadSessions, nil},
		{"차지에 prev 음수", func(r *model.DeviceSessionsPut) { r.PrevGen = ptr(int64(-1)) }, model.CodeBadSessions, nil},
		{"유지에 prev", func(r *model.DeviceSessionsPut) { r.Gen = 2 }, model.CodeBadSessions, nil},
		{"seq 0", func(r *model.DeviceSessionsPut) { r.Seq = 0 }, model.CodeBadSessions, nil},
		{"sessions null", func(r *model.DeviceSessionsPut) { r.Sessions = nil }, model.CodeBadSessions, nil},
		{"65개", func(r *model.DeviceSessionsPut) { r.Sessions = many.Sessions }, model.CodeTooManySessions, nil},
		{"id 꼴", func(r *model.DeviceSessionsPut) { r.Sessions[0].ID = "-s" }, model.CodeBadSessions, []string{"-s"}},
		{"id 겹침", func(r *model.DeviceSessionsPut) { r.Sessions = append(r.Sessions, r.Sessions[0]) }, model.CodeBadSessions, []string{"s1"}},
		{"reg 꼴", func(r *model.DeviceSessionsPut) { r.Sessions[0].Reg = "0123" }, model.CodeBadSessions, []string{"s1"}},
		{"obs 0", func(r *model.DeviceSessionsPut) { r.Sessions[0].Obs = 0 }, model.CodeBadSessions, []string{"s1"}},
		{"launch_rel 꼴", func(r *model.DeviceSessionsPut) { r.Sessions[0].LaunchRel = model.OptString{Set: true, V: "../x"} },
			model.CodeBadSessions, []string{"s1"}},
	} {
		req := ok()
		c.mod(&req)
		r := CheckSessionsPut(req)
		if r == nil || r.Code != c.code {
			t.Errorf("%s: %v, 기대 %s", c.name, r, c.code)
			continue
		}
		switch d, ok := r.Current.(model.SessionsDetail); {
		case c.named == nil && r.Current != nil:
			t.Errorf("%s: 목록 전체의 거절이 세션을 짚었다 %v", c.name, r.Current)
		case c.named != nil && (!ok || !slices.Equal(d.Sessions, c.named)):
			t.Errorf("%s: 짚은 세션 %v, 기대 %q", c.name, r.Current, c.named)
		}
	}
}

// 세션 권한 거절(403 session_forbidden)은 짚은 세션을 요청 순서대로 한 번씩, SessionRef 꼴로 싣는다.
func TestSessionForbiddenRefusal(t *testing.T) {
	long := strings.Repeat("s", SessionRefMax+10)
	r := SessionForbiddenRefusal([]string{"s2", "s1", "s2", long})
	if r == nil || r.Code != model.CodeSessionForbidden {
		t.Fatalf("거절 %v", r)
	}
	d, ok := r.Current.(model.SessionsDetail)
	if want := []string{"s2", "s1", SessionRef(long)}; !ok || !slices.Equal(d.Sessions, want) {
		t.Fatalf("짚은 세션 %v, 기대 %q", r.Current, want)
	}
}

// reportStamp 는 보고 시험의 알림 난 때다(원장 표기 model.StampLayout 그대로).
const reportStamp = "2026-12-01T12:00:00.000000Z"

// SessionRef 는 세션 id 를 거절 본문에 실을 꼴로 바꾼다: 세션 id 꼴 안의 값은 그대로, 깨진 UTF-8 은 JSON 이 하듯 바이트마다 U+FFFD,
// SessionRefMax 바이트를 넘으면 글자 경계에서 자른다 - 잘린 값은 세션 id 꼴의 상한(128)보다 길어 맞는 id 와 겹치지 않는다.
func TestSessionRef(t *testing.T) {
	valid := strings.Repeat("a", 128)
	long := strings.Repeat("가", 200) // 600 바이트
	for _, c := range []struct{ in, want string }{
		{"s1", "s1"},
		{valid, valid},
		{"a\xffb\xfe", "a\ufffdb\ufffd"},
		{long, strings.Repeat("가", SessionRefMax/3)},
	} {
		got := SessionRef(c.in)
		if got != c.want {
			t.Errorf("SessionRef(%q) = %q, 기대 %q", c.in, got, c.want)
		}
		if len(got) > SessionRefMax || !utf8.ValidString(got) {
			t.Errorf("SessionRef(%q) = %d 바이트 · 유효 UTF-8 %v", c.in, len(got), utf8.ValidString(got))
		}
	}
	// JSON 을 거쳐도 같은 값이다(서버가 해석한 글 = 기기가 보낸 글의 JSON 꼴) - 기기는 제 id 에 SessionRef 를 씌워 맞댄다.
	b, _ := json.Marshal("a\xffb")
	var back string
	if err := json.Unmarshal(b, &back); err != nil || SessionRef(back) != SessionRef("a\xffb") {
		t.Errorf("JSON 을 거친 값 %q, SessionRef %q", back, SessionRef("a\xffb"))
	}
	if r := SessionRef(long); len(r) <= 128 {
		t.Errorf("잘린 값이 세션 id 꼴의 상한(128) 안이다: %d 바이트", len(r))
	}
}

func TestCheckAttemptReport(t *testing.T) {
	ok := func() model.AttemptReport {
		return model.AttemptReport{Agent: agentA, Gen: 1, Attempts: []model.AttemptReportItem{
			{ID: 1, Gen: 1, Lease: 1, CreatedAt: reportStamp, Round: 1, Session: "s1", Outcome: model.OutcomeDelivered},
			{ID: 2, Gen: 1, Lease: 2, CreatedAt: reportStamp, Round: 2, Session: "s2", Outcome: model.OutcomeFailed, Why: model.WhyDeadRefused},
		}}
	}
	if r := CheckAttemptReport(ok()); r != nil {
		t.Fatalf("맞는 꼴을 거절했다: %v", r)
	}
	settle := func(outcome, why string) func(*model.AttemptReport) {
		return func(r *model.AttemptReport) { r.Attempts[0].Outcome, r.Attempts[0].Why = outcome, why }
	}
	var many []model.AttemptReportItem
	for i := range model.AttemptReportMax + 1 {
		many = append(many, model.AttemptReportItem{ID: int64(i + 1), Gen: 1, Lease: 1, CreatedAt: reportStamp, Round: 1, Session: "s1",
			Outcome: model.OutcomeDelivered})
	}
	for _, c := range []struct {
		name string
		mod  func(*model.AttemptReport)
		code string
	}{
		{"agent 꼴", func(r *model.AttemptReport) { r.Agent = "x" }, model.CodeBadReport},
		{"gen 0", func(r *model.AttemptReport) { r.Gen = 0 }, model.CodeBadReport},
		{"빈 묶음", func(r *model.AttemptReport) { r.Attempts = nil }, model.CodeBadReport},
		{"17개", func(r *model.AttemptReport) { r.Attempts = many }, model.CodeBadReport},
		{"id 0", func(r *model.AttemptReport) { r.Attempts[0].ID = 0 }, model.CodeBadReport},
		{"항목 gen 0", func(r *model.AttemptReport) { r.Attempts[0].Gen = 0 }, model.CodeBadReport},
		{"lease 0", func(r *model.AttemptReport) { r.Attempts[0].Lease = 0 }, model.CodeBadReport},
		{"created_at 없음", func(r *model.AttemptReport) { r.Attempts[1].CreatedAt = "" }, model.CodeBadReport},
		{"created_at 소수 3자리", func(r *model.AttemptReport) { r.Attempts[0].CreatedAt = "2026-12-01T12:00:00.000Z" }, model.CodeBadReport},
		{"created_at 시 한 자리", func(r *model.AttemptReport) { r.Attempts[0].CreatedAt = "2026-12-01T9:00:00.000000Z" }, model.CodeBadReport},
		{"created_at 시간대", func(r *model.AttemptReport) { r.Attempts[0].CreatedAt = "2026-12-01T12:00:00.000000+09:00" }, model.CodeBadReport},
		{"round 0", func(r *model.AttemptReport) { r.Attempts[1].Round = 0 }, model.CodeBadReport},
		{"session 빔", func(r *model.AttemptReport) { r.Attempts[1].Session = "" }, model.CodeBadReport},
		{"expired 보고", settle(model.OutcomeExpired, model.WhyLease), model.CodeBadReport},
		{"skipped 보고", settle(model.OutcomeSkipped, model.WhyActor), model.CodeBadReport},
		{"delivered 에 까닭", func(r *model.AttemptReport) { r.Attempts[0].Why = model.WhyTimeout }, model.CodeBadWhy},
		{"failed 에 목록 밖 까닭", func(r *model.AttemptReport) { r.Attempts[1].Why = model.WhyWriteBroken }, model.CodeBadWhy},
		{"같은 id", func(r *model.AttemptReport) { r.Attempts[1].ID = 1 }, model.CodeDupAttempt},
	} {
		rep := ok()
		c.mod(&rep)
		r := CheckAttemptReport(rep)
		if r == nil || r.Code != c.code {
			t.Errorf("%s: %v, 기대 %s", c.name, r, c.code)
		}
	}
	full := ok()
	full.Attempts = many[:model.AttemptReportMax]
	if r := CheckAttemptReport(full); r != nil {
		t.Errorf("상한 %d 개를 거절했다: %v", model.AttemptReportMax, r)
	}
}

func TestAttemptTransition(t *testing.T) {
	key := AttemptKey{CreatedAt: reportStamp, Round: 2, Session: "s1"}
	item := func(gen, lease int64, outcome string) model.AttemptReportItem {
		return model.AttemptReportItem{ID: 1, Gen: gen, Lease: lease, CreatedAt: key.CreatedAt, Round: key.Round, Session: key.Session,
			Outcome: outcome}
	}
	cur := func(outcome string) AttemptLease {
		return AttemptLease{HolderGen: 3, Lease: 2, Key: key, Outcome: outcome}
	}
	rekey := func(f func(*model.AttemptReportItem)) model.AttemptReportItem {
		it := item(3, 2, model.OutcomeDelivered)
		f(&it)
		return it
	}
	withWhy := func(why string) AttemptLease {
		c := cur(model.OutcomeExpired)
		c.Why = why
		return c
	}
	reassigned := func() AttemptLease { return withWhy(model.WhyReassigned) }
	for _, c := range []struct {
		name string
		cur  AttemptLease
		item model.AttemptReportItem
		want Transition
	}{
		{"stale gen", cur(""), item(2, 2, model.OutcomeDelivered), TransitionStale},
		{"stale lease", cur(""), item(3, 1, model.OutcomeDelivered), TransitionStale},
		{"stale 는 끝난 행에도", cur(model.OutcomeDelivered), item(3, 3, model.OutcomeFailed), TransitionStale},
		// 임대(gen, lease)가 맞아도 논리 키가 다르면 다른 시도다(덤프 복원 뒤 번호 재사용) - 칸마다 따로 잰다.
		{"stale 난 때", cur(""), rekey(func(i *model.AttemptReportItem) { i.CreatedAt = "2026-12-01T12:00:00.000001Z" }), TransitionStale},
		{"stale 회차", cur(""), rekey(func(i *model.AttemptReportItem) { i.Round = 1 }), TransitionStale},
		{"stale 세션", cur(""), rekey(func(i *model.AttemptReportItem) { i.Session = "s2" }), TransitionStale},
		{"논리 키 다름은 상충보다 먼저", cur(model.OutcomeFailed), rekey(func(i *model.AttemptReportItem) { i.Round = 1 }), TransitionStale},
		{"planned → delivered", cur(""), item(3, 2, model.OutcomeDelivered), TransitionSettled},
		{"planned → failed", cur(""), item(3, 2, model.OutcomeFailed), TransitionSettled},
		{"expired 늦은 보고 받음", cur(model.OutcomeExpired), item(3, 2, model.OutcomeUnknown), TransitionSettled},
		// 넘기기가 다른 대화로 옮긴 임대(expired · reassigned)의 늦은 보고는 받지 않는다 - 옛 대화가 받았다는 보고로 새 대화의 답을 닫지 않게.
		{"reassigned 늦은 보고는 stale", reassigned(), item(3, 2, model.OutcomeDelivered), TransitionStale},
		{"reassigned 늦은 failed 도 stale", reassigned(), item(3, 2, model.OutcomeFailed), TransitionStale},
		{"lease 로 끝난 expired 는 받는다", withWhy(model.WhyLease), item(3, 2, model.OutcomeDelivered), TransitionSettled},
		{"withdrawn 으로 끝난 expired 는 받는다", withWhy(model.WhyWithdrawn), item(3, 2, model.OutcomeDelivered), TransitionSettled},
		{"같은 임대 같은 값 unchanged", cur(model.OutcomeDelivered), item(3, 2, model.OutcomeDelivered), TransitionUnchanged},
		{"failed 같은 값 unchanged", cur(model.OutcomeFailed), item(3, 2, model.OutcomeFailed), TransitionUnchanged},
		{"다른 값 409", cur(model.OutcomeDelivered), item(3, 2, model.OutcomeUnknown), TransitionConflict},
		{"failed 뒤 delivered 409", cur(model.OutcomeFailed), item(3, 2, model.OutcomeDelivered), TransitionConflict},
		{"skipped 에 보고 409", cur(model.OutcomeSkipped), item(3, 2, model.OutcomeDelivered), TransitionConflict},
	} {
		if got := AttemptTransition(c.cur, c.item); got != c.want {
			t.Errorf("%s: %v, 기대 %v", c.name, got, c.want)
		}
	}
	for tr, want := range map[Transition]string{TransitionSettled: model.ReportSettled, TransitionUnchanged: model.ReportUnchanged,
		TransitionStale: model.ReportStale} {
		if tr.Result() != want {
			t.Errorf("%v.Result() = %q, 기대 %q", tr, tr.Result(), want)
		}
	}
}

func TestCanReportAttempt(t *testing.T) {
	dev := auth.Principal{Kind: auth.KindDevice, AccountID: "a", MachineID: "m"}
	mine := ReportedAttempt{Found: true, Notification: 7, Account: "a", Machine: "m"}
	holder := ReportHolder{Agent: agentA, Gen: 3, Row: &DeviceReportRow{Agent: agentA, Run: run1, Gen: 3}}
	with := func(f func(*ReportedAttempt)) ReportedAttempt { a := mine; f(&a); return a }
	hold := func(f func(*ReportHolder)) ReportHolder { h := holder; f(&h); return h }
	for _, c := range []struct {
		name string
		p    auth.Principal
		a    ReportedAttempt
		h    ReportHolder
		want ReportAuthz
	}{
		{"받음", dev, mine, holder, ReportAllowed},
		{"없는 시도", dev, ReportedAttempt{}, holder, ReportNotFound},
		{"다른 알림의 시도", dev, with(func(a *ReportedAttempt) { a.Notification = 8 }), holder, ReportNotFound},
		{"남의 계정 시도", dev, with(func(a *ReportedAttempt) { a.Account = "b" }), holder, ReportNotFound},
		{"기기 토큰 아님", auth.Principal{Kind: auth.KindWeb, AccountID: "a"}, mine, holder, ReportNotFound},
		{"계정 없는 주체", auth.Principal{Kind: auth.KindDevice, MachineID: "m"}, mine, holder, ReportNotFound},
		{"다른 기기의 시도", dev, with(func(a *ReportedAttempt) { a.Machine = "m2" }), holder, ReportForbidden},
		{"점유 없음", dev, mine, hold(func(h *ReportHolder) { h.Row = nil }), ReportSuperseded},
		{"다른 agent", dev, mine, hold(func(h *ReportHolder) { h.Agent = agentB }), ReportSuperseded},
		{"옛 세대", dev, mine, hold(func(h *ReportHolder) { h.Gen = 2 }), ReportSuperseded},
		// 차례: 계정 → 기기 → 점유. 앞 갈래가 뒤 갈래를 가린다(남의 계정 시도에 기기 · 점유 답을 내지 않는다).
		{"남의 계정 + 다른 기기 → 404", dev, with(func(a *ReportedAttempt) { a.Account = "b"; a.Machine = "m2" }), holder, ReportNotFound},
		{"다른 기기 + 점유 바뀜 → 403", dev, with(func(a *ReportedAttempt) { a.Machine = "m2" }), hold(func(h *ReportHolder) { h.Gen = 2 }),
			ReportForbidden},
	} {
		if got := CanReportAttempt(c.p, 7, c.a, c.h); got != c.want {
			t.Errorf("%s: %v, 기대 %v", c.name, got, c.want)
		}
	}
}

func TestJudgeReport(t *testing.T) {
	dev := auth.Principal{Kind: auth.KindDevice, AccountID: "a", MachineID: "m"}
	row := func(machine, account string, gen, lease int64, outcome string) ReportedRow {
		return ReportedRow{ReportedAttempt: ReportedAttempt{Found: true, Notification: 7, Account: account, Machine: machine},
			Lease: AttemptLease{HolderGen: gen, Lease: lease, Key: AttemptKey{CreatedAt: reportStamp, Round: 1, Session: "s1"}, Outcome: outcome}}
	}
	rows := map[int64]ReportedRow{
		1: row("m", "a", 3, 1, ""), 2: row("m", "a", 3, 1, model.OutcomeDelivered), 3: row("m", "a", 3, 2, ""),
		4: row("m2", "a", 3, 1, ""), 5: row("m", "b", 3, 1, ""), 6: row("m", "a", 3, 1, model.OutcomeExpired),
	}
	in := func(items ...model.AttemptReportItem) ReportInput {
		return ReportInput{Principal: dev, Notification: 7, TargetMine: true, Rows: rows,
			Report: model.AttemptReport{Agent: agentA, Gen: 3, Attempts: items},
			Holder: &DeviceReportRow{Agent: agentA, Run: run1, Gen: 3}}
	}
	it := func(id, lease int64, outcome string) model.AttemptReportItem {
		return model.AttemptReportItem{ID: id, Gen: 3, Lease: lease, CreatedAt: reportStamp, Round: 1, Session: "s1", Outcome: outcome}
	}
	t.Run("논리 키가 다른 항목은 stale - 같은 묶음의 유효 항목은 적는다", func(t *testing.T) {
		other := it(6, 1, model.OutcomeDelivered)
		other.CreatedAt = "2026-12-02T12:00:00.000000Z"
		v := JudgeReport(in(it(1, 1, model.OutcomeDelivered), other))
		want := []model.AttemptReportResult{{ID: 1, Result: model.ReportSettled}, {ID: 6, Result: model.ReportStale}}
		if v.NotFound || v.Refusal != nil || !slices.Equal(v.Results, want) || len(v.Settle) != 1 || v.Settle[0].ID != 1 {
			t.Fatalf("판정 %+v, 기대 결과 %v · 적을 항목 1", v, want)
		}
	})
	t.Run("유효 항목만", func(t *testing.T) {
		v := JudgeReport(in(it(1, 1, model.OutcomeDelivered), it(2, 1, model.OutcomeDelivered), it(3, 1, model.OutcomeFailed),
			it(6, 1, model.OutcomeUnknown)))
		if v.NotFound || v.Refusal != nil {
			t.Fatalf("거절: %+v", v)
		}
		want := []model.AttemptReportResult{{ID: 1, Result: model.ReportSettled}, {ID: 2, Result: model.ReportUnchanged},
			{ID: 3, Result: model.ReportStale}, {ID: 6, Result: model.ReportSettled}}
		if !slices.Equal(v.Results, want) {
			t.Errorf("결과 %v, 기대 %v", v.Results, want)
		}
		if len(v.Settle) != 2 || v.Settle[0].ID != 1 || v.Settle[1].ID != 6 {
			t.Errorf("적을 항목 %v, 기대 1 · 6", v.Settle)
		}
	})
	for _, c := range []struct {
		name      string
		mod       func(*ReportInput)
		items     []model.AttemptReportItem
		notFound  bool
		code      string
		attempts  []int64
		wantEmpty bool
	}{
		{"대상이 내 것 아님", func(i *ReportInput) { i.TargetMine = false }, []model.AttemptReportItem{it(1, 1, model.OutcomeDelivered)}, true, "", nil, true},
		{"없는 시도 섞임 → 404", nil, []model.AttemptReportItem{it(1, 1, model.OutcomeDelivered), it(99, 1, model.OutcomeDelivered)}, true, "", nil, true},
		{"남의 계정 시도 + 다른 기기 → 404", nil, []model.AttemptReportItem{it(4, 1, model.OutcomeDelivered), it(5, 1, model.OutcomeDelivered)},
			true, "", nil, true},
		{"다른 기기 + 상충 → 403", nil, []model.AttemptReportItem{it(4, 1, model.OutcomeDelivered), it(2, 1, model.OutcomeFailed)}, false,
			model.CodeAttemptForbidden, []int64{4}, true},
		{"점유 바뀜 + 상충 → 409 superseded", func(i *ReportInput) { i.Report.Gen = 2 },
			[]model.AttemptReportItem{it(2, 1, model.OutcomeFailed)}, false, model.CodeAgentSuperseded, nil, true},
		{"상충 + 받음 → 409 settled", nil, []model.AttemptReportItem{it(1, 1, model.OutcomeDelivered), it(2, 1, model.OutcomeFailed)}, false,
			model.CodeAttemptSettled, []int64{2}, true},
	} {
		i := in(c.items...)
		if c.mod != nil {
			c.mod(&i)
		}
		v := JudgeReport(i)
		if v.NotFound != c.notFound {
			t.Errorf("%s: NotFound %v, 기대 %v", c.name, v.NotFound, c.notFound)
		}
		if c.code != "" {
			if v.Refusal == nil || v.Refusal.Code != c.code {
				t.Errorf("%s: 거절 %v, 기대 %s", c.name, v.Refusal, c.code)
			} else if c.attempts != nil {
				d, ok := v.Refusal.Current.(model.AttemptsDetail)
				if !ok || !slices.Equal(d.Attempts, c.attempts) {
					t.Errorf("%s: 본문 id %v, 기대 %v", c.name, v.Refusal.Current, c.attempts)
				}
			}
		}
		if c.wantEmpty && (len(v.Settle) > 0 || len(v.Results) > 0) {
			t.Errorf("%s: 거절인데 적을 항목 %v · 결과 %v", c.name, v.Settle, v.Results)
		}
	}
}
