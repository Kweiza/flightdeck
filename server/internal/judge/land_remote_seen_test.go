package judge

import (
	"strings"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/model"
)

func TestLandPushDetailRoundTrip(t *testing.T) {
	sha := strings.Repeat("a", 40)
	for _, r := range []LandPushReport{{Tip: "origin/main", SHA: sha, Confirmed: true}, {Tip: "up/release/1", SHA: sha}} {
		got, ok := ParseLandPushDetail(LandPushDetail(r))
		if !ok || got != r {
			t.Errorf("%+v → %q → %+v %v", r, LandPushDetail(r), got, ok)
		}
	}
	if d := LandPushDetail(LandPushReport{Tip: "origin/main", SHA: sha, Confirmed: true}); d != "원격 랜딩 origin/main "+sha+" · 원격 확인" {
		t.Errorf("보고 꼴이 바뀌었다(옛 클라이언트가 쓴 행을 못 읽는다): %q", d)
	}
	for _, bad := range []string{
		"", "고정본 랜딩", "원격 랜딩 origin/main " + sha, // 확인 꼬리 없음
		"원격 랜딩 origin/main xyz · 원격 확인",          // sha 꼴 아님
		"원격 랜딩 main " + sha + " · 원격 확인",         // 원격 없는 이름
		"원격 랜딩 origin/ma$in " + sha + " · 원격 확인", // 셸 글자
		"원격 랜딩 origin/main " + sha + " extra · 원격 확인",
		"원격 랜딩 origin/main " + sha + " · 확인됨",
	} {
		if r, ok := ParseLandPushDetail(bad); ok {
			t.Errorf("%q 를 보고로 읽었다: %+v", bad, r)
		}
	}
}

func TestLandRemoteSeen(t *testing.T) {
	landed, other := strings.Repeat("a", 40), strings.Repeat("b", 40)
	at := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	rep := LandPushReport{Tip: "origin/main", SHA: landed}
	tip := func(sha string, when time.Time) TipPick {
		return TipPick{SHA: sha, Name: "main", Remote: "origin", From: TipFromRemote, Status: TipOK, At: when, Machines: []string{"m1"}}
	}
	ans := func(machine, result string) []TipAnswer {
		return []TipAnswer{{Machine: machine, Key: ObsKey{ObsKindAncestry, landed, other}, Result: result}}
	}
	after, before := at.Add(time.Minute), at.Add(-time.Minute)
	local := tip(landed, after)
	local.From, local.Remote = TipFromLocal, ""
	otherRemote := tip(landed, after)
	otherRemote.Remote = "up"
	for _, c := range []struct {
		name    string
		tip     TipPick
		answers []TipAnswer
		want    string
	}{
		{"관측 없음", TipPick{Status: TipNone}, nil, LandUnseenNoObs},
		{"로컬 끝뿐", local, nil, LandUnseenNoObs},
		{"다른 원격", otherRemote, nil, LandUnseenOther},
		{"같은 값 - 보고 앞 관측이어도", tip(landed, before), nil, LandSeen},
		{"조상", tip(other, after), ans("m1", model.ObsAncestor), LandSeen},
		{"조상 - 보고 앞 끝이어도", tip(other, before), ans("m1", model.ObsAncestor), LandSeen},
		{"조상 아님 - 보고 뒤", tip(other, after), ans("m1", model.ObsNotAncestor), LandUnseenAbsent},
		{"조상 아님 - 보고 앞", tip(other, before), ans("m1", model.ObsNotAncestor), LandUnseenBefore},
		{"답 없음 - 보고 뒤", tip(other, after), nil, LandUnseenPending},
		{"답 없음 - 보고 앞", tip(other, before), nil, LandUnseenBefore},
		{"무리 밖 기기의 답은 안 센다", tip(other, after), ans("m9", model.ObsAncestor), LandUnseenPending},
		{"엇갈린 답은 모름", tip(other, after), append(ans("m1", model.ObsAncestor), TipAnswer{Machine: "m1",
			Key: ObsKey{ObsKindAncestry, landed, other}, Result: model.ObsNotAncestor}), LandUnseenPending},
	} {
		if got := LandRemoteSeen(rep, at, c.tip, c.answers); got != c.want {
			t.Errorf("%s: %s, 기대 %s", c.name, got, c.want)
		}
	}
}

func TestLandUnseenLine(t *testing.T) {
	rep := LandPushReport{Tip: "origin/main", SHA: strings.Repeat("a", 40)}
	v := LandUnseenView{State: LandUnseenPending, Report: rep, Row: 7, Session: "s1", Observed: "origin/main", ObservedSHA: strings.Repeat("b", 40), Ago: "3분"}
	want := "⚠ 랜딩 보고했으나 원격에서 아직 못 봄 — 줄 행 7 · 세션 s1 · origin/main ← aaaaaaaaaaaa · 보고 3분 전 · 관측 끝 origin/main=bbbbbbbbbbbb · " +
		"보고 뒤 원격 끝의 조상인지 답이 아직 없다"
	if got := LandUnseenLine(v); got != want {
		t.Errorf("줄 = %q", got)
	}
	v.Observed, v.State = "", LandUnseenNoObs
	if got := LandUnseenLine(v); !strings.Contains(got, "관측 끝 - · 원격 끝 관측이 없다") {
		t.Errorf("관측 없는 줄 = %q", got)
	}
	v.State = LandSeen
	if got := LandUnseenLine(v); got != "" {
		t.Errorf("본 것의 줄 = %q", got)
	}
}
