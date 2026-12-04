package service

import (
	"strings"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
)

// 진행 화면이 싣는 판정 셋(디스크 · 스냅숏 낡음 · 탈락 사유 분포)을 **판정 함수를 직접** 불러 잰다 - 옛 대시보드(web)에서 옮긴 시험이다.
// 화면은 이 값을 그대로 그린다(판정을 새로 짓지 않는다).

func TestJudgeSnapshot(t *testing.T) {
	cases := []struct {
		name       string
		in, cur    string
		want       SnapshotState
		wantInText string
	}{
		{"같다", "abc123", "abc123", SnapshotCurrent, "같다"},
		{"다르다", "abc123", "def456", SnapshotStale, "이 숫자는 낡았다"},
		{"보관 해시 없음", "", "def456", SnapshotUnknown, "대조할 축이 없다"},
		{"현재 해시 없음", "abc123", "", SnapshotUnknown, "대조할 축이 없다"},
		{"둘 다 없음", "", "", SnapshotUnknown, "말할 수 없다"},
		// 표 밖 — 저장 과정에서 붙은 공백. 이것으로 낡음이 되면 상시 점등이 된다.
		{"공백만 다르다", " abc123\n", "abc123", SnapshotCurrent, "같다"},
		{"공백뿐인 해시", "   ", "abc123", SnapshotUnknown, "대조할 축이 없다"},
		// 표 밖 — 짧은 sha 는 접두가 같아도 같다고 보지 않는다(무엇을 대조했는지가 흐려진다).
		{"접두만 같다", "abc123", "abc1234567", SnapshotStale, "이 숫자는 낡았다"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := JudgeSnapshot(c.in, c.cur)
			if got.State != c.want {
				t.Fatalf("state = %q, 기대 %q (사유: %s)", got.State, c.want, got.Reason)
			}
			if got.Reason == "" {
				t.Fatal("사유가 비었다 — 공허한 판정은 왜 그런지 답하지 못한다")
			}
			if !strings.Contains(got.Reason, c.wantInText) {
				t.Fatalf("사유 %q 에 %q 가 없다", got.Reason, c.wantInText)
			}
		})
	}
}

func TestJudgeDisk(t *testing.T) {
	cases := []struct {
		name  string
		known bool
		pct   float64
		want  string
	}{
		{"넉넉", true, 62.5, "ok"},
		{"주의 경계 위", true, 15, "ok"},
		{"주의", true, 14.9, "warn"},
		{"임계 경계 위", true, 5, "warn"},
		{"임계", true, 4.9, "crit"},
		{"가득 참", true, 0, "crit"},
		// 표 밖 — 못 잰 것을 0% 로 접으면 그 플랫폼에서 상시 빨간불이 된다.
		{"못 쟀다", false, 0, "unknown"},
		{"못 쟀는데 값이 남아 있다", false, 62.5, "unknown"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := JudgeDisk(c.known, c.pct)
			if got.Level != c.want {
				t.Fatalf("level = %q, 기대 %q (%s)", got.Level, c.want, got.Text)
			}
			if got.Text == "" {
				t.Fatal("설명이 비었다")
			}
		})
	}
	// 0% 와 "못 쟀다"가 같은 문장을 내면 둘이 화면에서 구분되지 않는다.
	if JudgeDisk(true, 0).Text == JudgeDisk(false, 0).Text {
		t.Fatal("가득 참과 못 쟀음이 같은 문장이다")
	}
}

func TestRejectionDistribution(t *testing.T) {
	at := time.Date(2026, 8, 3, 14, 0, 0, 0, time.UTC)
	evals := []model.PickEval{
		{At: at, Picked: "a-1", Rejected: []model.Rejection{
			{Item: "b-1", Reason: "claimed", Detail: "세션 S1 가 선점했다"},
			{Item: "c-1", Reason: judge.RejectNotTop, Detail: "적격이지만 추천 2순위다"},
		}},
		{At: at.Add(time.Hour), Rejected: []model.Rejection{
			{Item: "b-1", Reason: "claimed", Detail: "세션 S1 가 선점했다"},
			{Item: "d-1", Reason: "after-unknown", Detail: "dep_item=x 의 상태를 조회하지 않았다"},
			{Item: "e-1", Reason: "", Detail: "코드가 없는 줄"},
			{Item: "f-1", Reason: "claimed", Detail: "세션 S2 가 선점했다"},
			{Item: "g-1", Reason: "claimed", Detail: "세션 S2 가 선점했다"},
		}},
	}
	st := RejectionDistribution(evals)

	if st.Evals != 2 || st.Picked != 1 || st.None != 1 {
		t.Fatalf("판정 집계가 틀렸다: %+v", st)
	}
	// not-top 은 거르는 축이 아니라 원장 완결용이라 분포에서 뺀다. 다만 버리지도 않는다.
	if st.NotTop != 1 {
		t.Fatalf("not-top = %d, 기대 1", st.NotTop)
	}
	if st.Total != 6 {
		t.Fatalf("탈락 줄 %d, 기대 6(not-top 제외)", st.Total)
	}
	if len(st.Reasons) != 3 {
		t.Fatalf("사유 %d종, 기대 3: %+v", len(st.Reasons), st.Reasons)
	}
	if st.Reasons[0].Reason != "claimed" || st.Reasons[0].Count != 4 {
		t.Fatalf("가장 흔한 사유가 틀렸다: %+v", st.Reasons[0])
	}
	if len(st.Reasons[0].Items) != 3 {
		t.Fatalf("예시가 %d건, 기대 3건 상한: %+v", len(st.Reasons[0].Items), st.Reasons[0].Items)
	}
	if st.Reasons[0].Example == "" {
		t.Fatal("상세가 비었다 — 사유 코드만으로는 무엇을 고쳐야 하는지 모른다")
	}
	// 표 밖 — 사유 코드가 빈 줄. 버리면 "사유를 안 남긴 판정"이 통계에서 사라진다.
	var sawEmpty bool
	for _, r := range st.Reasons {
		if r.Reason == "(사유 코드 없음)" {
			sawEmpty = true
		}
	}
	if !sawEmpty {
		t.Fatalf("사유 코드 없는 줄이 조용히 사라졌다: %+v", st.Reasons)
	}
	if !st.Since.Equal(at) || !st.Until.Equal(at.Add(time.Hour)) {
		t.Fatalf("구간이 틀렸다: %v ~ %v", st.Since, st.Until)
	}

	// 표 밖 — 입력이 아예 없다. "분포 0"과 "판정 기록 0"은 다른 사실이다.
	empty := RejectionDistribution(nil)
	if empty.Evals != 0 || len(empty.Reasons) != 0 || !empty.Since.IsZero() {
		t.Fatalf("빈 입력에서 값을 지어냈다: %+v", empty)
	}
}
