package store

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
)

// 선점 구간(claimFold)과 타임라인 읽기(Timeline - 선점 이력 문장 하나 · ok 로 닫힌 랜딩 줄 행)를 잠근다.

// oldClaimHolder 는 구간 규칙을 한 함수로 옮기기 전 ClaimHolderAt 의 접기를 글 그대로 옮긴 시험 안 사본이다(대조의 기준). 세는 종류
// 넷(item.claim · item.finish · claim.reclaim · web.claim.reclaim)만 받는 문장이었다 - 입력 evs 는 그 문장이 읽던 행(종류로 거른 뒤)이다.
func oldClaimHolder(evs []claimEvent, itemID string, at time.Time) (string, error) {
	holder := ""
	for _, e := range evs {
		if e.At.After(at) {
			break
		}
		switch e.Kind {
		case "item.claim", "item.finish", "claim.reclaim", "web.claim.reclaim":
		default:
			continue
		}
		item, ok, err := payloadTopString(e.Payload, "item")
		if err != nil {
			return "", err
		}
		if !ok || item != itemID || PayloadRolledBack(e.Payload) {
			continue
		}
		if e.Kind == "item.claim" {
			holder = e.SessionID
			continue
		}
		holder = ""
	}
	return holder, nil
}

// spanHolderAt 은 구간들에서 시각 at 에 항목 item 을 쥔 세션이다(반열림 [Start, End)). 두 구간이 한 시각에 같은 항목을 쥐면 시험 실패다.
func spanHolderAt(t *testing.T, spans []ClaimSpan, item string, at time.Time) string {
	t.Helper()
	got := ""
	for _, sp := range spans {
		if sp.Item != item || !sp.Holds(at) {
			continue
		}
		if got != "" {
			t.Fatalf("%s 를 %s 에 두 구간이 함께 쥐었다(%s · %s)", item, fmtTime(at), got, sp.SessionID)
		}
		got = sp.SessionID
	}
	return got
}

// randomClaimEvents 는 항목 둘 · 세션 셋의 무작위 이벤트 열이다(같은 마이크로초 동점 · 롤백 표시 · 안 세는 종류를 섞는다). kinds 에서 고른다.
func randomClaimEvents(r *rand.Rand, n int, kinds []string, t0 time.Time) []claimEvent {
	items := []string{"a", "b"}
	sessions := []string{"s1", "s2", "s3"}
	var out []claimEvent
	at := t0
	for i := 0; i < n; i++ {
		if r.Intn(3) > 0 { // 셋에 하나는 앞 행과 같은 시각이다(동점은 id 가 가른다)
			at = at.Add(time.Duration(1+r.Intn(3)) * time.Microsecond)
		}
		kind := kinds[r.Intn(len(kinds))]
		item := items[r.Intn(len(items))]
		payload := fmt.Sprintf(`{"item":%q}`, item)
		switch {
		case kind == claimLeaveKind:
			payload = fmt.Sprintf(`{"items":[%q,%q],"bytes":3}`, item, items[r.Intn(len(items))])
		case r.Intn(6) == 0:
			payload = fmt.Sprintf(`{"item":%q,%q:%q}`, item, TxOutcomeKey, TxRolledBack)
		case r.Intn(6) == 0:
			payload = fmt.Sprintf(`{"item":%q,%q:%q}`, item, TxOutcomeKey, TxCommitted)
		}
		out = append(out, claimEvent{ID: int64(i + 1), At: at, Kind: kind, SessionID: sessions[r.Intn(len(sessions))], Payload: payload})
	}
	return out
}

// boundaryTimes 는 이벤트 열의 모든 경계 시각이다: 각 행의 시각과 그 앞 · 뒤 마이크로초.
func boundaryTimes(evs []claimEvent) []time.Time {
	var out []time.Time
	for _, e := range evs {
		out = append(out, e.At.Add(-time.Microsecond), e.At, e.At.Add(time.Microsecond))
	}
	return out
}

// 옛 네 종류와 안 세는 종류(fail · refused · resume)만 있는 열에서는 새 접기(claimFold)의 구간이 옛 ClaimHolderAt 과 **모든 경계 시각에서**
// 같다 - 뜻이 바뀐 것은 더한 두 종류(놓기 · 폐기)뿐이다. 무작위 열 여럿을 고정 씨앗으로 잰다.
func TestClaimFoldKeepsTheOldRuleForTheOldKinds(t *testing.T) {
	kinds := []string{"item.claim", "item.claim", "item.finish", "claim.reclaim", "web.claim.reclaim",
		"item.claim.fail", "item.finish.refused", "item.finish.fail", "item.resume"}
	t0 := time.Date(2026, 5, 6, 7, 8, 9, 0, time.UTC)
	for seed := int64(1); seed <= 200; seed++ {
		evs := randomClaimEvents(rand.New(rand.NewSource(seed)), 40, kinds, t0)
		fold := newClaimFold(nil)
		for _, e := range evs {
			if !slices.Contains(claimKinds, e.Kind) {
				continue // 문장(claimHistorySQL)이 종류로 거른다
			}
			if err := fold.step(e); err != nil {
				t.Fatal(err)
			}
		}
		spans := fold.spans()
		for _, at := range boundaryTimes(evs) {
			for _, item := range []string{"a", "b"} {
				want, err := oldClaimHolder(evs, item, at)
				if err != nil {
					t.Fatal(err)
				}
				if got := spanHolderAt(t, spans, item, at); got != want {
					t.Fatalf("씨앗 %d: %s 의 %s 점유자 = %q(옛 규칙 %q)", seed, item, fmtTime(at), got, want)
				}
			}
		}
	}
}

// 놓기(claim.leave - items 배열)와 폐기(web.item.drop)는 구간을 닫는다(둘 다 같은 Tx 에서 선점을 푼다). 롤백 표시 행은 안 닫고, 같은
// 세션의 재선점은 구간을 끊지 않으며, 다른 세션의 선점은 앞 반납 기록 없는 다음 선점(끝 종류 item.claim)이다. 깨진 payload 는 오류다.
func TestClaimFoldClosesOnLeaveAndDrop(t *testing.T) {
	t0 := time.Date(2026, 5, 6, 7, 8, 9, 0, time.UTC)
	at := func(s int) time.Time { return t0.Add(time.Duration(s) * time.Second) }
	evs := []claimEvent{
		{1, at(0), "item.claim", "s1", "", `{"item":"a"}`},
		{2, at(0), "item.claim", "s1", "", `{"item":"b"}`},
		{3, at(1), "item.claim", "s1", "", `{"item":"a"}`}, // 같은 세션 재선점 - 그대로
		{4, at(2), "claim.leave", "s1", "", fmt.Sprintf(`{"items":["a","b"],%q:%q}`, TxOutcomeKey, TxRolledBack)},
		{5, at(3), "claim.leave", "s1", "", `{"items":["a","b",7]}`},
		{6, at(4), "item.claim", "s2", "", `{"item":"c"}`},
		{7, at(5), "item.claim", "s3", "", `{"item":"c"}`}, // 앞 반납 없이 다음 선점
		{8, at(6), "web.item.drop", "", "", `{"item":"c","state":"claimed","actor_kind":"account"}`},
		{9, at(7), "claim.leave", "s1", "", `{"items":"a"}`}, // 배열이 아니면 없음
	}
	fold := newClaimFold(nil)
	for _, e := range evs {
		if err := fold.step(e); err != nil {
			t.Fatal(err)
		}
	}
	var got []string
	for _, sp := range fold.spans() {
		end := "열림"
		if sp.End != nil {
			end = sp.End.Sub(t0).String() + " " + sp.EndKind
		}
		got = append(got, fmt.Sprintf("%s %s %s~%s", sp.Item, sp.SessionID, sp.Start.Sub(t0), end))
	}
	want := []string{"a s1 0s~3s claim.leave", "b s1 0s~3s claim.leave", "c s2 4s~5s item.claim", "c s3 5s~6s web.item.drop"}
	if !slices.Equal(got, want) {
		t.Fatalf("구간 %q(기대 %q)", got, want)
	}
	if err := newClaimFold(nil).step(claimEvent{ID: 1, Kind: "claim.leave", Payload: `{"items":[`}); err == nil {
		t.Fatal("깨진 payload 를 건너뛰었다")
	}
}

// 놓기 · 끝내기는 그것이 놓은 선점의 회차(payload holders · holder - 쥔 카드와 취득 시각)의 구간만 닫는다.
//   - 같은 대화의 형제 카드(행위 카드 s1b)가 s1 의 선점을 놓으면 s1 의 구간이 닫힌다.
//   - 커밋 뒤 늦게 들어온 놓기는 다른 카드의 다음 선점 구간도, 같은 카드가 곧바로 다시 집은 다음 회차의 구간도 닫지 않는다(그 재선점은
//     회차가 달라 앞 구간을 닫고 새로 연다).
//   - 회차를 실은 끝내기도 같은 규칙이다. holders · holder 가 없는 옛 행은 행위 카드 · 열린 구간으로 잰다(옛 뜻). 꼴이 아닌 값은 없음이다.
func TestClaimFoldClosesOnlyTheRoundItReleased(t *testing.T) {
	t0 := time.Date(2026, 5, 6, 7, 8, 9, 0, time.UTC)
	at := func(s int) time.Time { return t0.Add(time.Duration(s) * time.Second) }
	evs := []claimEvent{
		{1, at(0), "item.claim", "s1", "", `{"item":"a","claimed_at":"R1"}`},
		{2, at(1), "claim.leave", "s1b", "", `{"items":["a"],"holders":{"a":{"card":"s1","at":"R1"}}}`}, // 형제가 s1 의 선점을 놓았다
		{3, at(2), "item.claim", "s2", "", `{"item":"b","claimed_at":"R2"}`},
		{4, at(3), "claim.leave", "s1b", "", `{"items":["b"],"holders":{"b":{"card":"s1","at":"R0"}}}`}, // 늦은 놓기 - b 의 지금 구간은 s2 다
		{5, at(4), "claim.leave", "s3", "", `{"items":["b"]}`},                                          // holders 없는 옛 행 - 행위 카드 s3 ≠ s2
		{6, at(5), "claim.leave", "s3", "", `{"items":["b"],"holders":{"b":"s2"}}`},                     // 객체 아닌 값은 없음 - 행위 카드로
		{7, at(6), "claim.leave", "s3", "", `{"items":["b"],"holders":["s2"]}`},                         // 객체 아닌 holders 는 없음
		{8, at(7), "claim.leave", "s2", "", `{"items":["b"]}`},
		// 같은 카드의 재취득: 형제 s4b 가 s4 의 R3 을 놓았는데 그 놓기가 s4 의 재선점(R4)보다 늦게 들어왔다.
		{9, at(8), "item.claim", "s4", "", `{"item":"c","claimed_at":"R3"}`},
		{10, at(9), "item.claim", "s4", "", `{"item":"c","claimed_at":"R4"}`},
		{11, at(10), "claim.leave", "s4b", "", `{"items":["c"],"holders":{"c":{"card":"s4","at":"R3"}}}`},
		// 회차를 실은 끝내기: 늦은 앞 회차의 끝내기는 다음 회차를 닫지 않고, 제 회차의 끝내기는 닫는다. 회차 없는 옛 끝내기는 열린 구간을 닫는다.
		{12, at(11), "item.claim", "s5", "", `{"item":"d","claimed_at":"R6"}`},
		{13, at(12), "item.finish", "s5b", "", `{"item":"d","holder":{"card":"s5","at":"R5"}}`},
		{14, at(13), "item.finish", "s5b", "", `{"item":"d","holder":{"card":"s5","at":"R6"}}`},
		{15, at(14), "item.claim", "s6", "", `{"item":"e"}`},
		{16, at(15), "item.finish", "s7", "", `{"item":"e"}`},
		// 같은 회차의 재선점(회차를 모르는 옛 행 포함)은 구간을 끊지 않는다.
		{17, at(16), "item.claim", "s8", "", `{"item":"f","claimed_at":"R8"}`},
		{18, at(17), "item.claim", "s8", "", `{"item":"f","claimed_at":"R8"}`},
		{19, at(18), "item.claim", "s8", "", `{"item":"f"}`},
	}
	fold := newClaimFold(nil)
	for _, e := range evs {
		if err := fold.step(e); err != nil {
			t.Fatal(err)
		}
	}
	var got []string
	for _, sp := range fold.spans() {
		end := "열림"
		if sp.End != nil {
			end = sp.End.Sub(t0).String()
		}
		got = append(got, fmt.Sprintf("%s %s %s~%s", sp.Item, sp.SessionID, sp.Start.Sub(t0), end))
	}
	slices.Sort(got)
	want := []string{"a s1 0s~1s", "b s2 2s~7s", "c s4 8s~9s", "c s4 9s~열림", "d s5 11s~13s", "e s6 14s~15s", "f s8 16s~열림"}
	if !slices.Equal(got, want) {
		t.Fatalf("구간 %q(기대 %q)", got, want)
	}
}

// claimKinds · claimNullProjectKinds 는 이력 문장의 두 IN 목록(이 프로젝트 · project 가 NULL 인 옛 회수)과 같다(문장은 계획 목록이 글 그대로
// 재므로 상수 글로 둔다 - 두 벌이 어긋나면 접기가 못 받은 종류를 기다리거나 SQL 이 안 읽은 종류를 접기가 센다). NULL 을 받는 종류는 선점
// 종류의 일부다.
func TestClaimKindsAreTheSQLLists(t *testing.T) {
	ms := regexp.MustCompile(`kind IN \(([^)]*)\)`).FindAllStringSubmatch(claimHistorySQL, -1)
	if len(ms) != 2 {
		t.Fatalf("IN 목록이 %d 개다(기대 둘): %s", len(ms), claimHistorySQL)
	}
	list := func(m []string) []string {
		var out []string
		for _, k := range strings.Split(m[1], ",") {
			out = append(out, strings.Trim(strings.TrimSpace(k), "'"))
		}
		return out
	}
	if got := list(ms[0]); !slices.Equal(got, claimKinds) {
		t.Errorf("이 프로젝트 몫의 종류 %q(기대 %q)", got, claimKinds)
	}
	if got := list(ms[1]); !slices.Equal(got, claimNullProjectKinds) {
		t.Errorf("project NULL 몫의 종류 %q(기대 %q)", got, claimNullProjectKinds)
	}
	for _, k := range claimNullProjectKinds {
		if !slices.Contains(claimKinds, k) {
			t.Errorf("NULL 을 받는 %s 가 선점 종류가 아니다", k)
		}
	}
}

// 놓기(claim.leave)는 제 구간만 닫는다: A 가 쥐고 B 가 앞 반납 기록 없이 선점한 뒤(예약 이벤트는 커밋 뒤 따로 기록돼 A 의 놓기가 늦게 들어온다)
// A 의 claim.leave 가 와도 B 의 구간은 열린 채다. 같은 열에서 B 의 놓기는 닫는다. 세션 없는 놓기도 남의 구간을 안 닫는다.
func TestClaimFoldLeaveClosesOnlyItsOwnSpan(t *testing.T) {
	t0 := time.Date(2026, 5, 6, 7, 8, 9, 0, time.UTC)
	at := func(s int) time.Time { return t0.Add(time.Duration(s) * time.Second) }
	fold := newClaimFold(nil)
	for _, e := range []claimEvent{
		{1, at(0), "item.claim", "A", "", `{"item":"a"}`},
		{2, at(1), "item.claim", "B", "", `{"item":"a"}`},     // 앞 반납 기록 없이 다음 선점
		{3, at(1), "claim.leave", "A", "", `{"items":["a"]}`}, // A 의 늦은 놓기 - B 의 구간을 안 닫는다
		{4, at(2), "claim.leave", "", "", `{"items":["a"]}`},  // 세션 없는 놓기도 남의 구간이다
	} {
		if err := fold.step(e); err != nil {
			t.Fatal(err)
		}
	}
	if b, ok := fold.open["a"]; !ok || b.SessionID != "B" || fold.heldBy("B", nil)[0] != "a" || len(fold.heldBy("A", nil)) != 0 {
		t.Fatalf("늦은 남의 놓기가 B 의 구간을 닫았다: 열림 %+v · B %v · A %v", fold.open, fold.heldBy("B", nil), fold.heldBy("A", nil))
	}
	if err := fold.step(claimEvent{5, at(3), "claim.leave", "B", "", `{"items":["a"]}`}); err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, sp := range fold.spans() {
		got = append(got, fmt.Sprintf("%s %s %s~%s %s", sp.Item, sp.SessionID, sp.Start.Sub(t0), sp.End.Sub(t0), sp.EndKind))
	}
	if want := []string{"a A 0s~1s item.claim", "a B 1s~3s claim.leave"}; !slices.Equal(got, want) || len(fold.bySession) != 0 {
		t.Fatalf("구간 %q(기대 %q) · 세션별 열린 카드 %v", got, want, fold.bySession)
	}
}

// 넘겨받기(claim.reclaim 의 via take)가 닫은 구간의 끝 종류는 claim.take 다 - 사람 회수(via 없음)와 접기는 같고 끝 글만 가른다(보드 타임라인
// 「넘겨받음」). via 가 다른 값 · 글이 아니면 회수 그대로다.
func TestClaimFoldMarksTakeEndsApartFromReclaim(t *testing.T) {
	t0 := time.Date(2026, 5, 6, 7, 8, 9, 0, time.UTC)
	at := func(s int) time.Time { return t0.Add(time.Duration(s) * time.Second) }
	fold := newClaimFold(nil)
	for _, e := range []claimEvent{
		{1, at(0), "item.claim", "H", "", `{"item":"a"}`},
		{2, at(1), "claim.reclaim", "R", "", `{"item":"a","via":"` + ClaimTakeVia + `","tx":"committed"}`},
		{3, at(1), "item.claim", "R", "", `{"item":"a"}`},
		{4, at(2), "claim.reclaim", "", "", `{"item":"a"}`},
		{5, at(3), "item.claim", "X", "", `{"item":"a"}`},
		{6, at(4), "claim.reclaim", "", "", `{"item":"a","via":"other"}`},
		{7, at(5), "item.claim", "Y", "", `{"item":"a"}`},
		{8, at(6), "claim.reclaim", "", "", `{"item":"a","via":1}`},
	} {
		if err := fold.step(e); err != nil {
			t.Fatal(err)
		}
	}
	var got []string
	for _, sp := range fold.spans() {
		got = append(got, fmt.Sprintf("%s %s", sp.SessionID, sp.EndKind))
	}
	want := []string{"H " + ClaimTakeEndKind, "R claim.reclaim", "X claim.reclaim", "Y claim.reclaim"}
	if !slices.Equal(got, want) {
		t.Fatalf("끝 종류 %q(기대 %q)", got, want)
	}
}

// 같은 원장의 이벤트 열에서 ClaimHolderAt(시각 하나)과 Timeline 의 구간(기간)이 **모든 경계 시각에서** 같은 점유자를 낸다 - 이력(seed)과
// 창을 잇는 자리도 잰다(창 시작을 열 가운데 둔 좁은 창). 놓기 · 폐기 · project 가 NULL 인 옛 회수 · 남의 프로젝트 행을 섞는다.
func TestTimelineSpansAgreeWithClaimHolderAt(t *testing.T) {
	onLedger(t, func(t *testing.T, s *Store) {
		ctx := context.Background()
		seed(t, s, "p")
		seed(t, s, "q")
		kinds := []string{"item.claim", "item.claim", "item.claim", "item.finish", "claim.reclaim", "web.claim.reclaim", "claim.leave",
			"web.item.drop", "item.claim.fail", "item.resume", "lane.report"}
		t0 := time.Date(2026, 5, 6, 7, 8, 9, 0, time.UTC)
		evs := randomClaimEvents(rand.New(rand.NewSource(7)), 160, kinds, t0)
		r := rand.New(rand.NewSource(8))
		for _, e := range evs {
			project := "p"
			switch n := r.Intn(10); {
			case n == 0:
				project = "" // project 가 NULL - 옛 회수 종류면 두 프로젝트 모두에 걸리고, 그 밖 종류면 어느 프로젝트에도 안 걸린다
			case n == 1:
				project = "q" // 남의 프로젝트의 같은 항목 이름 - 안 걸린다
			}
			var p any = project
			if project == "" {
				p = nil
			}
			pgExec(t, s, `INSERT INTO event (at, project, session_id, kind, payload) VALUES (?,?,?,?,?)`,
				fmtTime(e.At), p, e.SessionID, e.Kind, e.Payload)
		}
		last := evs[len(evs)-1].At
		for _, w := range []struct{ start, end time.Time }{
			{t0.Add(-time.Second), last.Add(time.Second)},    // 열 전체
			{evs[len(evs)/2].At, last.Add(time.Second)},      // 창 시작이 열 가운데 - 이력(seed)과 창을 잇는다
			{evs[len(evs)/3].At.Add(time.Microsecond), last}, // 창 끝이 마지막 행 앞
		} {
			tl, err := s.Timeline(ctx, TimelineQuery{Project: "p", Items: []string{"a", "b"}, Start: w.start, End: w.end})
			if err != nil || tl.SpansErr != nil {
				t.Fatalf("타임라인 읽기: %v · %v", err, tl.SpansErr)
			}
			checked := 0
			for _, at := range boundaryTimes(evs) {
				if at.Before(w.start) || !at.Before(w.end) {
					continue // 창 밖 시각은 구간이 답하지 않는다(창과 안 겹치는 구간은 안 싣는다)
				}
				for _, item := range []string{"a", "b"} {
					want, err := s.ClaimHolderAt(ctx, "p", item, at)
					if err != nil {
						t.Fatal(err)
					}
					if got := spanHolderAt(t, tl.Spans, item, at); got != want {
						t.Fatalf("창 %s~%s: %s 의 %s 점유자 = %q(ClaimHolderAt %q)", fmtTime(w.start), fmtTime(w.end), item, fmtTime(at), got, want)
					}
					checked++
				}
			}
			if checked < 100 {
				t.Fatalf("잰 시각이 %d 개뿐이다 - 대조가 비었다", checked)
			}
			for _, sp := range tl.Spans {
				if sp.End != nil && !sp.End.After(w.start) {
					t.Fatalf("창 앞에서 끝난 구간을 실었다: %+v", sp)
				}
			}
		}
	})
}

// project 가 NULL 인 행은 옛 회수 종류(claimNullProjectKinds)만 이 프로젝트에 건다: 다른 프로젝트의 같은 id 카드에 NULL 선점 · 마무리 한
// 행씩이 있어도 p 의 구간 · ClaimHolderAt 에 섞이지 않고, NULL 회수 행은 여전히 p 의 구간을 닫는다(옛 행의 회수를 놓치지 않는다).
func TestClaimHistoryTakesNullProjectOnlyForOldReclaims(t *testing.T) {
	onLedger(t, func(t *testing.T, s *Store) {
		ctx := context.Background()
		f := newTimelineFixture(t, s)
		f.event(t, 10, "", "sx", "item.claim", `{"item":"a"}`)  // NULL 선점(어느 프로젝트의 것인지 모른다) - p 에 안 건다
		f.event(t, 20, "p", "s1", "item.claim", `{"item":"b"}`) //
		f.event(t, 30, "", "sx", "item.finish", `{"item":"b"}`) // NULL 마무리 - p 의 b 를 안 닫는다
		f.event(t, 40, "p", "s1", "item.claim", `{"item":"c"}`) //
		f.event(t, 50, "", "", "claim.reclaim", `{"item":"c"}`) // NULL 옛 회수 - 닫는다
		f.event(t, 60, "p", "s2", "item.claim", `{"item":"d"}`) //
		f.event(t, 70, "", "", "web.claim.reclaim", `{"item":"d"}`)
		tl, err := s.Timeline(ctx, TimelineQuery{Project: "p", Items: []string{"a", "b", "c", "d"}, Start: f.at(0), End: f.at(100)})
		if err != nil || tl.SpansErr != nil {
			t.Fatalf("읽기: %v · %v", err, tl.SpansErr)
		}
		var got []string
		for _, sp := range tl.Spans {
			end := "열림"
			if sp.End != nil {
				end = fmt.Sprint(sp.End.Sub(f.t0).Seconds()) + " " + sp.EndKind
			}
			got = append(got, fmt.Sprintf("%s %s %v~%s", sp.Item, sp.SessionID, sp.Start.Sub(f.t0).Seconds(), end))
		}
		slices.Sort(got)
		if want := []string{"b s1 20~열림", "c s1 40~50 claim.reclaim", "d s2 60~70 web.claim.reclaim"}; !slices.Equal(got, want) {
			t.Fatalf("구간 %q(기대 %q)", got, want)
		}
		for item, want := range map[string]string{"a": "", "b": "s1", "c": "", "d": ""} {
			if h, err := s.ClaimHolderAt(ctx, "p", item, f.at(90)); err != nil || h != want {
				t.Fatalf("ClaimHolderAt(%s) = %q, %v(기대 %q)", item, h, err, want)
			}
		}
	})
}

// timelineFixture 는 타임라인 읽기 시험의 원장이다: 프로젝트 p(카드 a · b · c)와 q(같은 이름 카드 a). t0 기준 초 단위 시각.
type timelineFixture struct {
	s  *Store
	t0 time.Time
}

func (f timelineFixture) at(sec int) time.Time { return f.t0.Add(time.Duration(sec) * time.Second) }

func (f timelineFixture) event(t *testing.T, sec int, project, session, kind, payload string) {
	t.Helper()
	var p any = project
	if project == "" {
		p = nil
	}
	pgExec(t, f.s, `INSERT INTO event (at, project, session_id, kind, payload) VALUES (?,?,?,?,?)`, fmtTime(f.at(sec)), p, session, kind, payload)
}

// judgment 는 판단 하나를 원장에 바로 세운다(시각을 고정해야 창 경계를 잰다). links 는 「프로젝트/항목」 꼴이다(프로젝트가 비면 판단의 것).
func (f timelineFixture) judgment(t *testing.T, sec int, project, id, kind, title, body string, links ...string) {
	t.Helper()
	pgExec(t, f.s, `INSERT INTO judgment (id, project, at, kind, title, body, author, via) VALUES (?,?,?,?,?,?,NULL,'web')`,
		id, project, fmtTime(f.at(sec)), kind, title, body)
	for _, l := range links {
		tp, item, _ := strings.Cut(l, "/")
		var target any = tp
		if tp == "" {
			target = nil
		}
		pgExec(t, f.s, `INSERT INTO judgment_link (judgment_id, target_kind, target_id, target_project) VALUES (?, 'item', ?, ?)`, id, item, target)
	}
}

// landing 은 세션 session 의 랜딩 줄 행 하나를 원장에 바로 세운다(줄 선 때는 그 1초 앞, 닫힌 때 sec - kind 가 비면 아직 줄에 있다). 세션 행이
// 없으면 만든다(줄 행의 참조 대상).
func (f timelineFixture) landing(t *testing.T, sec int, project, session, kind string) {
	t.Helper()
	pgExec(t, f.s, `INSERT INTO session(id, project, machine_id, worktree, cc_session_id, state, opened_at) VALUES (?, ?, 'm1', ?, ?, 'active', ?)
		ON CONFLICT (id) DO NOTHING`, session, project, "/w/"+session, "cc-"+session, fmtTime(f.t0))
	var left, lk, detail any
	if kind != "" {
		left, lk = fmtTime(f.at(sec)), kind
		if kind != "ok" && kind != "finish" {
			detail = "사유"
		}
	}
	pgExec(t, f.s, `INSERT INTO landing_queue(project, session_id, enqueued_at, left_at, left_kind, left_detail) VALUES (?, ?, ?, ?, ?, ?)`,
		project, session, fmtTime(f.at(sec-1)), left, lk, detail)
}

func newTimelineFixture(t *testing.T, s *Store) timelineFixture {
	t.Helper()
	seed(t, s, "p")
	seed(t, s, "q")
	return timelineFixture{s: s, t0: time.Date(2026, 5, 6, 0, 0, 0, 0, time.UTC)}
}

// 기간 [100s, 200s) 의 타임라인: 창 앞에서 열려 창을 지나는 구간(열린 구간)은 창 앞 시작 그대로, 창 앞에서 끝난 구간은 빠지고, 창 안
// 구간은 그대로다. 거른 카드 밖 카드의 구간도 싣되(서비스가 「읽은 장 밖」으로 센다) 그 세션 행은 안 읽는다. 랜딩은 이 프로젝트에서 창 안에
// **ok 로 닫힌 줄 행**만이고(fail · force(회수) · finish · leave · 아직 줄에 있는 행 · 세션이 보낸 ok 보고 이벤트는 아니다) 그 순간 그 세션이
// 쥔 거른 카드를 싣는다. 판단은 거른 카드에 걸린 창 안 것만(여러 카드면 한 줄). 남의 프로젝트(q)의 같은 이름 카드 · 판단 · 랜딩은 0 이다.
func TestTimelineReadsTheWindowOfOneProject(t *testing.T) {
	onLedger(t, func(t *testing.T, s *Store) {
		ctx := context.Background()
		f := newTimelineFixture(t, s)
		f.event(t, 10, "p", "s1", "item.claim", `{"item":"a"}`)  // 창 앞에서 열려 아직 쥐었다
		f.event(t, 20, "p", "s2", "item.claim", `{"item":"b"}`)  // 창 앞에서 끝난다
		f.event(t, 30, "p", "s2", "item.finish", `{"item":"b"}`) //
		f.event(t, 90, "p", "s3", "item.claim", `{"item":"c"}`)  // 창 앞에서 열려 창 안에서 놓는다
		f.event(t, 150, "p", "s3", "claim.leave", `{"items":["c"]}`)
		f.event(t, 160, "p", "s2", "item.claim", `{"item":"b"}`)               // 창 안에서 열려 창 끝 뒤에 끝난다
		f.event(t, 250, "p", "s2", "item.finish", `{"item":"b"}`)              // 창 밖 - 안 읽는다
		f.landing(t, 120, "p", "s1", "ok")                                     // 랜딩 - s1 이 쥔 a
		f.landing(t, 100, "p", "s3", "ok")                                     // 창 시작(반열림)의 랜딩 - s3 이 쥔 c
		f.landing(t, 121, "p", "s1", "fail")                                   // 실패 보고 - 아니다
		f.landing(t, 122, "p", "s3", "force")                                  // 회수 - 아니다
		f.landing(t, 124, "p", "s2", "finish")                                 // 마무리가 닫음 - 아니다
		f.landing(t, 125, "p", "s2", "leave")                                  // 스스로 빠짐 - 아니다
		f.landing(t, 126, "p", "s1", "")                                       // 아직 줄에 있다 - 아니다
		f.landing(t, 123, "q", "s1", "ok")                                     // 남의 프로젝트
		f.landing(t, 200, "p", "s2", "ok")                                     // 창 끝의 랜딩(반열림) - 안 읽는다
		f.event(t, 127, "p", "s1", "lane.report", `{"mode":"ok","scope":"p"}`) // 세션이 보낸 ok 보고 이벤트 - 근거가 아니다
		f.event(t, 100, "q", "s9", "item.claim", `{"item":"a"}`)               // 남의 프로젝트의 같은 이름 카드
		f.event(t, 105, "p", "s7", "item.claim", `{"item":"z"}`)               // 거른 카드 밖 - 구간은 싣고 세션은 안 읽는다
		f.event(t, 200, "p", "s4", "item.claim", `{"item":"c"}`)               // 창 끝(반열림) - 안 읽는다
		f.judgment(t, 110, "p", "j1", "decision", "결정", "본문 하나", "/a", "/c")   // 카드 둘 - 한 줄
		f.judgment(t, 130, "p", "j2", "handoff", "", "넘김", "/b")
		f.judgment(t, 99, "p", "j0", "decision", "", "창 앞", "/a")       // 창 앞
		f.judgment(t, 200, "p", "j3", "decision", "", "창 끝(반열림)", "/a") // 창 끝 - 안 든다
		f.judgment(t, 140, "p", "j4", "decision", "", "거른 카드 밖", "/z")
		f.judgment(t, 141, "q", "jq", "decision", "", "남의 프로젝트", "/a")
		f.judgment(t, 142, "p", "jx", "decision", "", "다른 프로젝트 카드에 건 판단", "q/a")

		tl, err := s.Timeline(ctx, TimelineQuery{Project: "p", Items: []string{"a", "b", "c"}, Start: f.at(100), End: f.at(200)})
		if err != nil || tl.SpansErr != nil || tl.JudgmentsErr != nil {
			t.Fatalf("읽기: %v · %v · %v", err, tl.SpansErr, tl.JudgmentsErr)
		}
		var spans []string
		for _, sp := range tl.Spans {
			end := "열림"
			if sp.End != nil {
				end = fmt.Sprint(sp.End.Sub(f.t0).Seconds()) + " " + sp.EndKind
			}
			spans = append(spans, fmt.Sprintf("%s %s %v~%s", sp.Item, sp.SessionID, sp.Start.Sub(f.t0).Seconds(), end))
		}
		slices.Sort(spans)
		if want := []string{"a s1 10~열림", "b s2 160~열림", "c s3 90~150 claim.leave", "z s7 105~열림"}; !slices.Equal(spans, want) {
			t.Fatalf("구간 %q(기대 %q)", spans, want)
		}
		var lands []string
		for _, l := range tl.Landings {
			lands = append(lands, fmt.Sprintf("%v %s %s", l.At.Sub(f.t0).Seconds(), l.SessionID, strings.Join(l.Items, ",")))
		}
		if want := []string{"100 s3 c", "120 s1 a"}; !slices.Equal(lands, want) {
			t.Fatalf("랜딩 %q(기대 %q - ok 로 닫힌 줄 행만, 닫힌 때 순)", lands, want)
		}
		var js []string
		for _, j := range tl.Judgments {
			js = append(js, j.ID+" "+strings.Join(j.Items, ","))
		}
		if want := []string{"j2 b", "j1 a,c"}; !slices.Equal(js, want) {
			t.Fatalf("판단 %q(기대 %q - 최신 먼저)", js, want)
		}
		if j := tl.Judgments[1]; j.Title != "결정" || j.Body != "본문 하나" || j.Via != "web" || j.Kind != "decision" {
			t.Fatalf("판단 칸 %+v", j)
		}
		for _, id := range []string{"s1", "s2", "s3"} {
			if _, ok := tl.Sessions[id]; !ok {
				t.Fatalf("가리킨 세션 %s 의 칸이 없다: %v", id, tl.Sessions)
			}
		}
		for _, id := range []string{"s9", "s7"} {
			if _, ok := tl.Sessions[id]; ok {
				t.Fatalf("세션 %s 를 읽었다 - 남의 프로젝트 · 거른 카드 밖 구간의 세션은 안 읽는다", id)
			}
		}

		// 남의 프로젝트(q)의 타임라인에는 p 의 것이 하나도 없다.
		tq, err := s.Timeline(ctx, TimelineQuery{Project: "q", Items: []string{"a"}, Start: f.at(100), End: f.at(200)})
		if err != nil {
			t.Fatal(err)
		}
		if len(tq.Spans) != 1 || tq.Spans[0].SessionID != "s9" || len(tq.Landings) != 1 || len(tq.Landings[0].Items) != 0 || len(tq.Judgments) != 2 {
			t.Fatalf("q 의 타임라인 %+v", tq)
		}
		for _, j := range tq.Judgments {
			if j.ID != "jq" && j.ID != "jx" {
				t.Fatalf("q 에 p 의 판단 %s 가 섞였다", j.ID)
			}
		}
	})
}

// 상한: 이력 · 창 · 랜딩 행이 상한을 넘으면 구간 · 랜딩 축만 실패하고(일부만 접은 구간을 「전부」로 그리지 않는다) 판단은 읽히며, 판단 행이
// 넘으면 판단 축만 실패한다. 넘침의 말은 축마다다: 창 앞 이력은 기간을 좁혀도 줄지 않고, 창 안 · 랜딩 · 판단은 좁히라고 한다. 기간 끝이 원장
// 표기로 정확하지 않거나 시작이 끝보다 앞이 아니면 PeriodBoundError 다.
func TestTimelineCapsFailOneAxis(t *testing.T) {
	onLedger(t, func(t *testing.T, s *Store) {
		ctx := context.Background()
		f := newTimelineFixture(t, s)
		for i := 0; i < 4; i++ {
			f.event(t, 10+i, "p", "s1", "item.claim", fmt.Sprintf(`{"item":"i%d"}`, i)) // 창 앞 4행
			f.event(t, 110+i, "p", "s1", "item.finish", fmt.Sprintf(`{"item":"i%d"}`, i))
			f.judgment(t, 120+i, "p", fmt.Sprintf("j%d", i), "decision", "", "본문", fmt.Sprintf("/i%d", i))
			f.landing(t, 130+2*i, "p", fmt.Sprintf("s%d", i), "ok")
		}
		q := TimelineQuery{Project: "p", Items: []string{"i0", "i1", "i2", "i3"}, Start: f.at(100), End: f.at(200)}
		read := func() TimelineRead {
			t.Helper()
			tl, err := s.Timeline(ctx, q)
			if err != nil {
				t.Fatal(err)
			}
			return tl
		}
		if tl := read(); tl.SpansErr != nil || tl.JudgmentsErr != nil || len(tl.Spans) != 4 || len(tl.Judgments) != 4 || len(tl.Landings) != 4 {
			t.Fatalf("상한 안: %+v", tl)
		}
		for _, c := range []struct {
			name  string
			cap   *int
			spans bool
			say   string
		}{{"이력", &TimelineSeedRows, true, "창 앞 선점 이력이 상한(3)을 넘었다 - 기간을 좁혀도 줄지 않는다"},
			{"창", &TimelineWindowRows, true, "기간 안 선점 이벤트가 상한(3)을 넘었다 - 기간을 좁혀라"},
			{"랜딩", &TimelineLandingRows, true, "기간 안 랜딩 줄 행이 상한(3)을 넘었다 - 기간을 좁혀라"},
			{"판단", &TimelineJudgmentRows, false, "기간 안 판단 행이 상한(3)을 넘었다 - 기간을 좁혀라"}} {
			t.Run(c.name, func(t *testing.T) {
				was := *c.cap
				*c.cap = 4 // 꼭 맞으면 읽는다
				if tl := read(); tl.SpansErr != nil || tl.JudgmentsErr != nil {
					t.Fatalf("상한과 같은 행 수를 거절했다: %v · %v", tl.SpansErr, tl.JudgmentsErr)
				}
				*c.cap = 3
				defer func() { *c.cap = was }()
				tl := read()
				if c.spans && (tl.SpansErr == nil || !strings.Contains(tl.SpansErr.Error(), c.say) || tl.Spans != nil || tl.Landings != nil ||
					tl.JudgmentsErr != nil || len(tl.Judgments) != 4) {
					t.Fatalf("구간 축: %v · %v · 판단 %d", tl.SpansErr, tl.Spans, len(tl.Judgments))
				}
				if !c.spans && (tl.JudgmentsErr == nil || !strings.Contains(tl.JudgmentsErr.Error(), c.say) || tl.Judgments != nil ||
					tl.SpansErr != nil || len(tl.Spans) != 4) {
					t.Fatalf("판단 축: %v · %v · 구간 %d", tl.JudgmentsErr, tl.Judgments, len(tl.Spans))
				}
			})
		}
		// 판단 묶음 경계: 카드 id 묶음을 둘로 쪼개도 같은 답이고, 상한은 묶음을 가로질러 센다.
		was := boardLinkBatch
		boardLinkBatch = 3
		defer func() { boardLinkBatch = was }()
		if tl := read(); tl.JudgmentsErr != nil || len(tl.Judgments) != 4 {
			t.Fatalf("묶음 둘: %v · %d", tl.JudgmentsErr, len(tl.Judgments))
		}
		TimelineJudgmentRows = 3
		tl := read()
		TimelineJudgmentRows = 20_000
		if tl.JudgmentsErr == nil {
			t.Fatal("묶음을 가로지른 판단 행 수를 안 셌다")
		}

		var bound *PeriodBoundError
		for _, bad := range []TimelineQuery{
			{Project: "p", Start: f.at(100).Add(time.Nanosecond), End: f.at(200)},
			{Project: "p", Start: f.at(100), End: f.at(200).Add(time.Nanosecond)},
			{Project: "p", Start: f.at(200), End: f.at(200)},
		} {
			if _, err := s.Timeline(ctx, bad); !errors.As(err, &bound) {
				t.Fatalf("기간 %v~%v 를 받았다: %v", bad.Start, bad.End, err)
			}
		}
	})
}

// 랜딩 순간의 카드는 접기가 (at, id) 차례로 그 자리를 지날 때 잡는다(사후 시각 조인이 아니다): 같은 마이크로초의 item.finish · item.claim
// 보다 랜딩이 먼저라(두 표는 id 를 나누지 않는다 - land → finish 차례) 그 마이크로초에 반납한 카드는 걸리고 그때 새로 쥔 카드는 안 걸린다.
// 1µs 앞에 반납한 카드는 안 걸린다(안 걸린 랜딩). 카드는 그 세션이 쥔 거른 카드만이다(남의 세션 · 거른 카드 밖은 안 걸린다).
func TestTimelineLandingTakesTheCardsHeldInFoldOrder(t *testing.T) {
	onLedger(t, func(t *testing.T, s *Store) {
		ctx := context.Background()
		f := newTimelineFixture(t, s)
		us := func(sec, micro int) time.Time { return f.at(sec).Add(time.Duration(micro) * time.Microsecond) }
		ev := func(at time.Time, session, kind, item string) {
			pgExec(t, s, `INSERT INTO event (at, project, session_id, kind, payload) VALUES (?, 'p', ?, ?, ?)`,
				fmtTime(at), session, kind, fmt.Sprintf(`{"item":%q}`, item))
		}
		f.landing(t, 50, "p", "s1", "ok") // 50s 정각
		f.landing(t, 60, "p", "s2", "ok")
		f.landing(t, 70, "p", "s3", "ok")
		ev(us(10, 0), "s1", "item.claim", "a")
		ev(us(11, 0), "s1", "item.claim", "b")
		ev(us(12, 0), "s2", "item.claim", "c")
		ev(us(13, 0), "s3", "item.claim", "z")  // 거른 카드 밖
		ev(us(50, 0), "s1", "item.finish", "a") // 랜딩과 같은 µs 의 반납 - 랜딩 순간에는 쥐었다
		ev(us(50, 0), "s1", "item.claim", "d")  // 랜딩과 같은 µs 의 새 선점 - 랜딩 뒤다
		ev(us(59, 999999), "s2", "item.finish", "c")
		tl, err := s.Timeline(ctx, TimelineQuery{Project: "p", Items: []string{"a", "b", "c", "d"}, Start: f.at(40), End: f.at(100)})
		if err != nil || tl.SpansErr != nil {
			t.Fatalf("읽기: %v · %v", err, tl.SpansErr)
		}
		var got []string
		for _, l := range tl.Landings {
			got = append(got, l.SessionID+" "+strings.Join(l.Items, ","))
		}
		if want := []string{"s1 a,b", "s2 ", "s3 "}; !slices.Equal(got, want) {
			t.Fatalf("랜딩 카드 %q(기대 %q)", got, want)
		}
	})
}
