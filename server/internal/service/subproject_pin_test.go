package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/store"
)

// 카드 고정(PinSubproject)의 서비스 몫을 잰다: 거절은 원장 변화 0, 고정 · 기록 · 멱등 기록은 한 트랜잭션, 재생은 지금 관문 뒤의 첫
// 응답 바이트, 판정은 잠금 아래에서 다시 읽은 값으로.

// pinFixture 는 subFixture 에 정의 둘(board · hooks), 멤버 svc(services/svc), 명부와 겹쳐 가려진 정의 api(services)를 더하고, 카드
// 몇 장(경로 · 상태)을 넣는다.
type pinFixture struct {
	subFixture
}

func newPinFixture(t *testing.T) pinFixture {
	t.Helper()
	f := newSubprojectFixture(t)
	c := context.Background()
	f.revise(t, aliceDevice(), subSet("board", "board"))
	f.revise(t, aliceDevice(), subSet("hooks", "hooks"))
	f.revise(t, aliceDevice(), subSet("api", "services"))
	if err := f.st.UpsertProject(c, model.Project{ID: "svc", Path: "/nope/svc", DefaultBranch: "main"}); err != nil {
		t.Fatal(err)
	}
	if err := f.st.ReplaceWorkspaceMembers(c, "p", []model.WorkspaceMember{{Project: "svc", Path: "services/svc"}}, time.Now()); err != nil {
		t.Fatal(err)
	}
	for _, it := range []model.Item{
		{Project: "p", ID: "b1", Paths: []string{"board/a.go"}},
		{Project: "p", ID: "span", Paths: []string{"board/a.go", "hooks/x"}},
		{Project: "p", ID: "run", Paths: []string{"hooks/x"}},
		{Project: "p", ID: "fin", Paths: []string{"board/a.go"}},
		{Project: "svc", ID: "s1", Paths: []string{"x.go"}},
	} {
		it.Title, it.Body, it.CreatedAt = "t", "b", time.Now()
		if err := f.st.AddItem(c, it); err != nil {
			t.Fatal(err)
		}
	}
	rawExec(t, f.st, `UPDATE item SET state = 'claimed' WHERE id = 'run'`,
		`UPDATE item SET state = 'done' WHERE id = 'fin'`)
	return pinFixture{f}
}

// pinLedger 는 고정 쓰기가 건드릴 수 있는 자리다: 고정 칸 전부 · 고정 기록 수 · 멱등 기록 수.
func (f pinFixture) pinLedger(t *testing.T) string {
	t.Helper()
	rows, err := f.st.DB().Query(`SELECT project || '/' || id || '=' || COALESCE(subproject_pin, '-') FROM item ORDER BY project, id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var pins []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatal(err)
		}
		pins = append(pins, s)
	}
	return fmt.Sprintf("고정 %s · 기록 %d · 멱등 %d", strings.Join(pins, " "),
		countRows(t, f.st, `SELECT count(*) FROM event WHERE kind = 'item.subproject_pin'`),
		countRows(t, f.st, `SELECT count(*) FROM idempotency`))
}

func pinOf(f pinFixture, t *testing.T, id string) string {
	t.Helper()
	var pin *string
	if err := f.st.DB().QueryRow(`SELECT subproject_pin FROM item WHERE id = $1`, id).Scan(&pin); err != nil {
		t.Fatal(err)
	}
	if pin == nil {
		return ""
	}
	return *pin
}

func pinTo(id, name string) PinInput { return PinInput{Project: "p", ItemID: id, Name: name} }
func pinAuto(id string) PinInput     { return PinInput{Project: "p", ItemID: id, Auto: true} }
func ptr[T any](v T) *T              { return &v }

func keyedPin(in PinInput, key string) PinInput {
	in.Idem = TxIdem{Key: key, FP: "fp-" + key, ContentType: "application/json; charset=utf-8", TTL: time.Hour, Max: 64}
	return in
}

// 거절은 모두 원장 변화 0 이다(고정 칸 · 기록 · 멱등 기록) - 꼴 · 인가 · 세션 · 명부 · 항목 · 닫힘 · 대상 · 기대값 · 멱등 키 충돌.
func TestPinSubprojectRefusalsLeaveTheLedger(t *testing.T) {
	f := newPinFixture(t)
	c := context.Background()
	if err := f.st.UpsertProject(c, model.Project{ID: "q", Path: "/nope/q", DefaultBranch: "main"}); err != nil {
		t.Fatal(err)
	}
	if err := f.st.UpsertMachine(c, model.Machine{ID: "m2", Hostname: "h2"}); err != nil {
		t.Fatal(err)
	}
	rawExec(t, f.st, `UPDATE machine SET account_id = 'bob', token_hash = 'th-b' WHERE id = 'm2'`)
	bobs, _, err := f.st.OpenSession(c, "p", "m2", "/wt2", "cc2", "", time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.PinSubproject(aliceDevice(), keyedPin(pinTo("b1", "hooks"), "k1")); err != nil {
		t.Fatal(err)
	}
	if err := f.st.AddItem(c, model.Item{Project: "q", ID: "q1", Title: "t", Body: "b", CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	device := aliceDevice()
	edit := func(in PinInput, e func(*PinInput)) PinInput { e(&in); return in }
	for _, cs := range []struct {
		name string
		ctx  context.Context
		in   PinInput
		code string
	}{
		{"이름과 auto 둘 다", device, edit(pinTo("b1", "board"), func(in *PinInput) { in.Auto = true }), CodeSubprojectPinTarget},
		{"이름도 auto 도 없다", device, pinTo("b1", ""), CodeSubprojectPinTarget},
		{"이름 꼴", device, pinTo("b1", "Board"), CodeSubprojectName},
		{"공백 품은 이름", device, pinTo("b1", " board"), CodeSubprojectName},
		{"기대 고정 꼴", device, edit(pinTo("b1", "board"), func(in *PinInput) { in.ExpectedPin = ptr("X Y") }), CodeSubprojectPinExpected},
		{"빈 항목", device, pinTo(" ", "board"), "refused"},
		{"공용 토큰", sharedCtx(), pinTo("b1", "board"), "forbidden"},
		{"화면 + 세션", aliceScreen(), edit(pinTo("b1", "board"), func(in *PinInput) { in.SessionID = f.sess }), CodeSubprojectSession},
		{"남의 기기 세션", device, edit(pinTo("b1", "board"), func(in *PinInput) { in.SessionID = bobs.ID }), "session_forbidden"},
		{"없는 세션", device, edit(pinTo("b1", "board"), func(in *PinInput) { in.SessionID = "no-such" }), "not_found"},
		{"세션 명부 밖 대상", device, PinInput{Project: "q", ItemID: "q1", Auto: true, SessionID: f.sess}, "refused"},
		{"없는 항목", device, pinTo("nope", "board"), "not_found"},
		{"없는 프로젝트", device, PinInput{Project: "nope", ItemID: "b1", Name: "board"}, "not_found"},
		{"없는 정의", device, pinTo("b1", "web"), judge.SubprojectNotFound},
		{"가려진 정의", device, pinTo("b1", "api"), CodeSubprojectShadowed},
		{"멤버 id 는 정의가 아니다", device, pinTo("b1", "svc"), judge.SubprojectNotFound},
		{"끝난 카드에 새 고정", device, pinTo("fin", "board"), "item_closed"},
		{"기대 고정이 다르다", device, edit(pinTo("b1", "board"), func(in *PinInput) { in.ExpectedPin = ptr("") }), CodeSubprojectPinMismatch},
		{"기대 정의 개정이 다르다", device, edit(pinTo("b1", "board"), func(in *PinInput) { in.ExpectedDefRev = ptr(int64(1)) }),
			CodeSubprojectRevMismatch},
		{"멱등 키를 다른 요청에", device, edit(keyedPin(pinTo("b1", "board"), "k1"), func(in *PinInput) { in.Idem.FP = "other" }),
			CodeIdempotencyConflict},
	} {
		before := f.pinLedger(t)
		_, err := f.s.PinSubproject(cs.ctx, cs.in)
		if got := subprojectCode(err); got != cs.code {
			t.Errorf("%s: %q 여야 한다, %q(%v)", cs.name, cs.code, got, err)
		}
		if after := f.pinLedger(t); after != before {
			t.Errorf("%s: 거절했는데 원장이 바뀌었다\n  %s\n→ %s", cs.name, before, after)
		}
		var con *SubprojectConflictError
		if cs.code == CodeSubprojectPinMismatch {
			cur, ok := func() (*SubprojectPinCurrent, bool) {
				if !errors.As(err, &con) {
					return nil, false
				}
				c, ok := con.Current.(*SubprojectPinCurrent)
				return c, ok
			}()
			if !ok || cur.Pin == nil || *cur.Pin != "hooks" || cur.Subproject.Why != judge.AttachPinned {
				t.Errorf("%s: current(지금 고정 hooks 와 그 갈래)를 실어야 한다: %+v", cs.name, cur)
			}
			// 부모 어긋남과 같은 꼴(「기대한 X: a, 지금 X: b」)이고, 자동 갈래가 틀리면 고정 대신 카드 경로를 고치라고 안내한다.
			if con == nil || con.Reason != "기대한 고정: 자동, 지금 고정: hooks - 그 사이 다른 쓰기가 있었다" ||
				!strings.Contains(con.Guidance, "fd amend <항목> --path") {
				t.Errorf("%s: 어긋남 글 = %+v", cs.name, con)
			}
		}
		if cs.code == CodeSubprojectRevMismatch && (!errors.As(err, &con) || !strings.HasPrefix(con.Reason, "기대한 정의 개정: 1, 지금 정의 개정: ")) {
			t.Errorf("%s: 정의 개정 어긋남 글 = %v", cs.name, err)
		}
		if cs.code == judge.SubprojectNotFound && (!errors.As(err, &con) || !con.NotFound) {
			t.Errorf("%s: 404 로 분류돼야 한다: %v", cs.name, err)
		}
	}
}

// 고정 · 풀기 · 그대로의 결과와 원장: 바꾸면 고정 칸과 기록 하나(같은 트랜잭션), 이미 그 값이면 unchanged 이고 기대값보다 먼저다
// (쓰기 0 · 기록 0 - 멱등 기록은 남긴다). 진행 중 카드는 고정을 받고, 끝난 카드는 풀기만 받는다. 응답의 갈래는 쓴 뒤 값이다.
func TestPinSubprojectWritesOneRowAndOneRecord(t *testing.T) {
	f := newPinFixture(t)
	events := func() int { return countRows(t, f.st, `SELECT count(*) FROM event WHERE kind = 'item.subproject_pin'`) }

	sess := keyedPin(pinTo("span", "board"), "k-span")
	sess.SessionID = f.sess
	out, err := f.s.PinSubproject(aliceDevice(), sess)
	if err != nil {
		t.Fatal(err)
	}
	r := out.Result
	if r.Before != nil || r.After == nil || *r.After != "board" || r.Unchanged || r.Via != "session" || r.SessionID != f.sess ||
		r.Subproject.Why != judge.AttachPinned || r.Subproject.Branch == nil || r.Subproject.Branch.Name != "board" || r.DefRev != 3 {
		t.Fatalf("고정 결과: %+v", r)
	}
	if body, _ := json.Marshal(r); string(body) != string(out.Body) || out.Replayed {
		t.Fatalf("응답 바이트가 결과의 직렬화가 아니다:\n%s\n%s", body, out.Body)
	}
	if pinOf(f, t, "span") != "board" || events() != 1 || countRows(t, f.st, `SELECT count(*) FROM idempotency`) != 1 {
		t.Fatalf("고정 뒤 원장: %s", f.pinLedger(t))
	}
	var payload string
	if err := f.st.DB().QueryRow(`SELECT payload FROM event WHERE kind = 'item.subproject_pin'`).Scan(&payload); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(payload, `"before":null`) || !strings.Contains(payload, `"after":"board"`) || !strings.Contains(payload, `"via":"session"`) {
		t.Fatalf("기록 꼴: %s", payload)
	}

	// 이미 board 다 - 틀린 기대값이 와도 unchanged 가 먼저다(원하는 끝 상태가 원장에 있다).
	same := keyedPin(editPin(pinTo("span", "board"), func(in *PinInput) { in.ExpectedPin = ptr("hooks") }), "k-same")
	out, err = f.s.PinSubproject(aliceDevice(), same)
	if err != nil || !out.Result.Unchanged || events() != 1 || countRows(t, f.st, `SELECT count(*) FROM idempotency`) != 2 {
		t.Fatalf("그대로: %+v %v · %s", out.Result, err, f.pinLedger(t))
	}

	if out, err = f.s.PinSubproject(aliceDevice(), pinAuto("span")); err != nil || out.Result.Unchanged ||
		out.Result.Subproject.Why != judge.AttachSpan || len(out.Result.Subproject.Span) != 2 || pinOf(f, t, "span") != "" {
		t.Fatalf("풀기: %+v %v", out.Result, err)
	}
	if out, err = f.s.PinSubproject(aliceDevice(), pinTo("run", "board")); err != nil || pinOf(f, t, "run") != "board" {
		t.Fatalf("진행 중 카드 고정: %+v %v", out.Result, err)
	}
	if _, err = f.s.PinSubproject(aliceDevice(), editPin(pinAuto("fin"), func(in *PinInput) { in.ExpectedPin = ptr("") })); err != nil {
		t.Fatalf("끝난 카드의 자동 그대로: %v", err)
	}
	rawExec(t, f.st, `UPDATE item SET subproject_pin = 'board' WHERE id = 'fin'`)
	if out, err = f.s.PinSubproject(aliceDevice(), pinAuto("fin")); err != nil || out.Result.Unchanged || pinOf(f, t, "fin") != "" {
		t.Fatalf("끝난 카드의 고정 풀기(내림을 막는 고정을 풀 길): %+v %v", out.Result, err)
	}
	if out, err = f.s.PinSubproject(aliceDevice(), editPin(pinTo("b1", "hooks"),
		func(in *PinInput) { in.ExpectedPin, in.ExpectedDefRev = ptr(""), ptr(int64(3)) })); err != nil || out.Result.Via != "cli" {
		t.Fatalf("맞는 기대값: %+v %v", out.Result, err)
	}
	if n := events(); n != 5 {
		t.Fatalf("고정 기록 %d 개(바꾼 쓰기 다섯이어야 한다)", n)
	}
}

func editPin(in PinInput, e func(*PinInput)) PinInput { e(&in); return in }

// 순서 1: 키 K 로 고정(커밋) → 응답을 잃는다 → 다른 키로 남이 푼다 → K 재전송은 첫 응답 바이트 그대로이고 값을 되돌리지 않는다.
// 재생도 지금 주체의 인가를 지난다(공용 토큰이면 403).
func TestPinReplayIsTheFirstResponseAndDoesNotRevert(t *testing.T) {
	f := newPinFixture(t)
	k := keyedPin(pinTo("b1", "hooks"), "K")
	first, err := f.s.PinSubproject(aliceDevice(), k)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.PinSubproject(aliceDevice(), keyedPin(pinAuto("b1"), "K2")); err != nil {
		t.Fatal(err)
	}
	f.revise(t, aliceDevice(), subRm("hooks")) // 정의 · 머리도 바뀐다 - 재생은 지금 값을 다시 짓지 않는다
	before := f.pinLedger(t)
	again, err := f.s.PinSubproject(aliceDevice(), k)
	if err != nil || !again.Replayed || string(again.Body) != string(first.Body) || again.ContentType != first.ContentType {
		t.Fatalf("재생 %v(replayed %v):\n처음 %s\n재생 %s", err, again.Replayed, first.Body, again.Body)
	}
	if again.Result.After == nil || *again.Result.After != "hooks" {
		t.Fatalf("재생 결과를 첫 응답에서 못 읽었다: %+v", again.Result)
	}
	if after := f.pinLedger(t); after != before || pinOf(f, t, "b1") != "" {
		t.Fatalf("재생이 원장을 바꿨다(값을 되돌렸다)\n  %s\n→ %s", before, after)
	}
	if _, err := f.s.PinSubproject(sharedCtx(), k); subprojectCode(err) != "forbidden" {
		t.Fatalf("재생이 지금 주체의 인가를 안 거쳤다: %v", err)
	}
}

// 순서 2: 세션 몫으로 멤버 프로젝트 카드를 고정(키 K) → 멤버가 명부에서 빠진다 → 같은 K 재전송은 거절(명부 밖)이고 아무것도 안
// 남긴다. 재생도 처음 처리와 같은 세션 · 명부 관문을 먼저 지난다.
func TestPinReplayPassesTheRosterGateFirst(t *testing.T) {
	f := newPinFixture(t)
	c := context.Background()
	rawExec(t, f.st, `UPDATE item SET subproject_pin = 'old' WHERE id = 's1'`)
	k := keyedPin(PinInput{Project: "svc", ItemID: "s1", Auto: true, SessionID: f.sess}, "K")
	if out, err := f.s.PinSubproject(aliceDevice(), k); err != nil || out.Result.Via != "session" || out.Result.Before == nil {
		t.Fatalf("명부 안 멤버 카드 풀기: %+v %v", out.Result, err)
	}
	if err := f.st.ReplaceWorkspaceMembers(c, "p", nil, time.Now()); err != nil {
		t.Fatal(err)
	}
	before := f.pinLedger(t)
	if _, err := f.s.PinSubproject(aliceDevice(), k); subprojectCode(err) != "refused" {
		t.Fatalf("명부에서 빠진 뒤 같은 키: %v - 명부 밖 거절이어야 한다", err)
	}
	if after := f.pinLedger(t); after != before {
		t.Fatalf("거절된 재생이 원장을 바꿨다\n  %s\n→ %s", before, after)
	}
}

// 순서 3: 기록(item.subproject_pin) INSERT 가 실패하면 고정과 멱등 기록이 함께 되감긴다 - 같은 키의 다음 시도는 새로 선다(키가 거절에
// 굳지 않았다).
func TestPinRollsBackWhenTheRecordCannotBeWritten(t *testing.T) {
	f := newPinFixture(t)
	rawExec(t, f.st, `CREATE FUNCTION no_pin_event() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN IF NEW.kind = 'item.subproject_pin' THEN RAISE EXCEPTION 'no pin event'; END IF; RETURN NEW; END $$`,
		`CREATE TRIGGER no_pin_event BEFORE INSERT ON event FOR EACH ROW EXECUTE FUNCTION no_pin_event()`)
	before := f.pinLedger(t)
	k := keyedPin(pinTo("b1", "board"), "K")
	if _, err := f.s.PinSubproject(aliceDevice(), k); err == nil {
		t.Fatal("기록이 막혔는데 고정이 섰다")
	}
	if after := f.pinLedger(t); after != before {
		t.Fatalf("기록 실패가 고정 · 멱등 기록을 남겼다 - 한 트랜잭션이 아니다\n  %s\n→ %s", before, after)
	}
	rawExec(t, f.st, `DROP TRIGGER no_pin_event ON event`)
	if out, err := f.s.PinSubproject(aliceDevice(), k); err != nil || out.Replayed || pinOf(f, t, "b1") != "board" {
		t.Fatalf("되감긴 뒤 같은 키: %+v %v", out, err)
	}
}

// 순서 5(잠금): 잠금 밖 관문을 지난 뒤 쓰기 Tx 앞 틈(afterGate)에 정의가 지워지거나, 남이 고정을 바꾸거나, 기기가 계정에서 풀리면
// 판정은 잠금 아래에서 다시 읽은 값으로 한다 - 밖에서 읽어 둔 정의 · 고정 · 주체로 쓰면 지운 이름에 고정이 서거나, 기대값 검사가
// 헛돌거나, 권한 없는 주체가 쓴다. 셋 다 원장 변화 0 이다.
func TestPinJudgesWhatItReadsUnderTheLock(t *testing.T) {
	cases := []struct {
		name string
		gap  func(f pinFixture)
		in   PinInput
		code string
	}{
		{"틈에 정의를 지웠다", func(f pinFixture) {
			if _, err := f.s.ReviseSubprojects(aliceDevice(), subRm("board")); err != nil {
				t.Fatal(err)
			}
		}, pinTo("b1", "board"), judge.SubprojectNotFound},
		{"틈에 남이 고정했다", func(f pinFixture) {
			rawExec(t, f.st, `UPDATE item SET subproject_pin = 'hooks' WHERE id = 'b1'`)
		}, editPin(pinTo("b1", "board"), func(in *PinInput) { in.ExpectedPin = ptr("") }), CodeSubprojectPinMismatch},
		{"틈에 카드가 닫혔다", func(f pinFixture) {
			rawExec(t, f.st, `UPDATE item SET state = 'done' WHERE id = 'b1'`)
		}, pinTo("b1", "board"), "item_closed"},
		{"틈에 계정이 꺼졌다", func(f pinFixture) {
			rawExec(t, f.st, `UPDATE account SET disabled_at = '2026-01-01T00:00:00Z' WHERE id = 'alice'`)
		}, pinTo("b1", "board"), "actor_gone"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newPinFixture(t)
			fired, before := false, ""
			f.s.afterGate = func() {
				if !fired {
					fired = true
					c.gap(f)
					before = f.pinLedger(t) // 틈의 쓰기까지가 「앞」이다 - 거절은 그 뒤로 아무것도 안 바꾼다
				}
			}
			_, err := f.s.PinSubproject(aliceDevice(), keyedPin(c.in, "K"))
			f.s.afterGate = nil
			if !fired || subprojectCode(err) != c.code {
				t.Fatalf("끼움 %v · 거절 %q(%v) - %q 여야 한다", fired, subprojectCode(err), err, c.code)
			}
			if after := f.pinLedger(t); after != before {
				t.Fatalf("잠금 아래 거절인데 원장이 바뀌었다\n  %s\n→ %s", before, after)
			}
		})
	}
}

// 인가는 두 겹이다(잠금 밖 관문 · 쓰기 Tx 안 재판정) - 한 겹을 빼도 다른 겹이 같은 403 을 내므로 겹마다 따로 잰다. 밖 겹은 잠금
// 전에 거절해 틈(afterGate)에 닿지 않는다. 안 겹은 지금 주체로 같은 판정(CanReviseSubprojects)을 다시 부른다 - 정의 쓰기와 고정
// 쓰기가 함께 쓰는 subprojectActor 를 직접 부른다(밖 겹을 지난 주체의 칸은 잠금 안에서 바뀌지 않아 공개 입구로는 이 겹만 못 세운다).
func TestPinAuthzLayersEachRefuse(t *testing.T) {
	f := newPinFixture(t)
	fired := false
	f.s.afterGate = func() { fired = true }
	_, err := f.s.PinSubproject(sharedCtx(), pinTo("b1", "board"))
	f.s.afterGate = nil
	if subprojectCode(err) != "forbidden" || fired {
		t.Fatalf("밖 겹: 거절 %q(%v) · 틈에 닿음 %v - 잠금 전 403 이어야 한다", subprojectCode(err), err, fired)
	}
	shared, _ := auth.FromContext(sharedCtx())
	err = f.st.Tx(context.Background(), func(tx *store.Tx) error {
		_, err := f.s.subprojectActor(tx, shared)
		return err
	})
	if subprojectCode(err) != "forbidden" {
		t.Fatalf("안 겹: 거절 %q(%v) - 403 이어야 한다", subprojectCode(err), err)
	}
}

// 같은 「자동이었다」 기대로 동시에 온 두 고정은 하나만 서고 하나는 pin_mismatch 다 - 판정이 잠금 아래 재읽기가 아니면 둘 다 선다.
func TestPinConcurrentWritesOneWins(t *testing.T) {
	f := newPinFixture(t)
	for i := range 20 {
		rawExec(t, f.st, `UPDATE item SET subproject_pin = NULL WHERE id = 'b1'`)
		var wg sync.WaitGroup
		errs := make([]error, 2)
		for j, name := range []string{"board", "hooks"} {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, errs[j] = f.s.PinSubproject(aliceDevice(), editPin(pinTo("b1", name), func(in *PinInput) { in.ExpectedPin = ptr("") }))
			}()
		}
		wg.Wait()
		codes := []string{subprojectCode(errs[0]), subprojectCode(errs[1])}
		if !(codes[0] == "" && codes[1] == CodeSubprojectPinMismatch) && !(codes[1] == "" && codes[0] == CodeSubprojectPinMismatch) {
			t.Fatalf("%d 번째: %q - 하나만 서고 하나는 pin_mismatch 여야 한다", i, codes)
		}
	}
}

// 고정이 개정 번호 · 사람 차례 표지를 안 바꾼다 - 보드가 보낸 /act 기대값이 고정 뒤에도 맞는다.
func TestPinDoesNotMoveTheItemMark(t *testing.T) {
	f := newPinFixture(t)
	c := context.Background()
	before, err := f.st.ItemSnapshot(c, "p", "b1", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.PinSubproject(aliceDevice(), pinTo("b1", "board")); err != nil {
		t.Fatal(err)
	}
	after, err := f.st.ItemSnapshot(c, "p", "b1", nil)
	if err != nil {
		t.Fatal(err)
	}
	if after.Rev != before.Rev || after.Turn != before.Turn || after.Item.State != before.Item.State {
		t.Fatalf("고정이 표지를 바꿨다: 개정 %d→%d · 차례 %+v→%+v", before.Rev, after.Rev, before.Turn, after.Turn)
	}
}

// 읽기: show 는 스냅숏의 갈래를 싣고(고정이면 pinned, 지운 이름이면 pin_lost), 갈래도 명부도 없는 프로젝트는 why=none 이다. 보드는
// IncludeQueue 일 때만 갈래 축을 싣고 카드가 없어도 cards 는 `{}` 다(안 물으면 칸이 없다). 서브 프로젝트 한 장은 갈래마다 열린 ·
// 진행 중 카드 수를 낸다.
func TestBranchReadsOnShowBoardAndSubprojects(t *testing.T) {
	f := newPinFixture(t)
	c := context.Background()
	if _, err := f.s.PinSubproject(aliceDevice(), pinTo("run", "board")); err != nil {
		t.Fatal(err)
	}
	show := func(project, id string) ShowResult {
		t.Helper()
		res, err := f.s.ShowItem(c, ShowInput{Project: project, ItemID: id})
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	if a := show("p", "run").Subproject; a == nil || a.Why != judge.AttachPinned {
		t.Fatalf("고정 카드의 show 갈래: %+v", a)
	}
	if a := show("p", "b1").Subproject; a == nil || a.Why != judge.AttachInside || a.Branch.Name != "board" || a.Pinned {
		t.Fatalf("자동 카드의 show 갈래: %+v", a)
	}
	if a := show("svc", "s1").Subproject; a == nil || a.Why != judge.AttachNone {
		t.Fatalf("갈래 없는 프로젝트의 show 갈래: %+v", a)
	}
	f.revise(t, aliceDevice(), subRm("board"))
	// 읽기(show · 보드 · 서브 프로젝트 한 장)는 아무것도 안 쓴다: 고정 · 기록 · 멱등 기록 · 이벤트 · 세션 행이 그대로다.
	readLedger := func() string {
		return f.pinLedger(t) + fmt.Sprintf(" · 이벤트 %d · 세션 %d", countRows(t, f.st, `SELECT count(*) FROM event`),
			countRows(t, f.st, `SELECT count(*) FROM session`))
	}
	beforeReads := readLedger()
	if a := show("p", "run").Subproject; a == nil || a.PinLost == nil || a.PinLost.Why != judge.PinGone || a.Why != judge.AttachInside ||
		a.Branch.Name != "hooks" {
		t.Fatalf("지운 이름에 고정된 카드: %+v", a)
	}

	view, err := f.s.Board(c, "p", BoardOptions{IncludeQueue: true})
	if err != nil {
		t.Fatal(err)
	}
	if view.Subprojects == nil || len(view.Subprojects.Cards) != 4 || view.Subprojects.Cards["run"].PinLost == nil ||
		view.Subprojects.ProjectShareOpen != 3 || view.Subprojects.Cards["b1"].Why != judge.AttachOutside {
		t.Fatalf("보드 갈래 축: %+v", view.Subprojects)
	}
	if bare, err := f.s.Board(c, "p", BoardOptions{}); err != nil || bare.Subprojects != nil {
		t.Fatalf("큐를 안 물은 보드에 갈래 축이 있다: %+v %v", bare.Subprojects, err)
	}
	if _, err := f.s.Subprojects(c, "p", SubprojectsQuery{}); err != nil {
		t.Fatal(err)
	}
	if after := readLedger(); after != beforeReads {
		t.Fatalf("읽기가 원장을 바꿨다\n  %s\n→ %s", beforeReads, after)
	}
	rawExec(t, f.st, `UPDATE item SET state = 'done' WHERE project = 'svc'`)
	empty, err := f.s.Board(c, "svc", BoardOptions{IncludeQueue: true})
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := json.Marshal(empty.Subprojects); !strings.Contains(string(b), `"cards":{}`) || !strings.Contains(string(b), `"branches":[]`) {
		t.Fatalf("카드 없는 보드의 갈래 축은 빈 지도 · 빈 배열이어야 한다: %s", b)
	}

	// 정의를 못 읽으면 그 축만 실패다: 보드는 갈래 축 없이 서고 subproject 파생 실패를 싣는다, show 도 같다.
	hasAxis := func(fs []DerivedFailure) bool {
		for _, x := range fs {
			if x.Axis == "subproject" {
				return true
			}
		}
		return false
	}
	rawExec(t, f.st, `ALTER TABLE project_subproject RENAME TO project_subproject_gone`)
	broken, err := f.s.Board(c, "p", BoardOptions{IncludeQueue: true})
	if err != nil || broken.Subprojects != nil || !hasAxis(broken.Derived.Failures) || len(broken.OpenItems) == 0 {
		t.Fatalf("정의를 못 읽는 보드: %v · 갈래 %+v · 실패 %+v", err, broken.Subprojects, broken.Derived.Failures)
	}
	if res := show("p", "b1"); res.Subproject != nil || !hasAxis(res.Derived.Failures) {
		t.Fatalf("정의를 못 읽는 show: 갈래 %+v · 실패 %+v", res.Subproject, res.Derived.Failures)
	}
	rawExec(t, f.st, `ALTER TABLE project_subproject_gone RENAME TO project_subproject`)

	page, err := f.s.Subprojects(c, "p", SubprojectsQuery{})
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]int{}
	for _, b := range page.Branches {
		got[b.Kind+":"+b.Name] = b.Open
	}
	if len(page.Branches) != 2 || got["subproject:hooks"] != 1 || got["member:svc"] != 0 || page.ProjectShareOpen != 3 ||
		len(page.PinsLost) != 1 || page.PinsLost[0] != (SubprojectPinLostCount{Name: "board", Why: judge.PinGone, Open: 1}) ||
		len(page.Shadowed) != 1 || page.Shadowed[0].Name != "api" {
		t.Fatalf("서브 프로젝트 한 장의 집계: %+v", page.SubprojectBranches)
	}
}

// 지우기(rm) 응답은 그 이름에 고정돼 있던 카드 수를 싣는다(열림 = open · claimed, 닫힘 = done · dropped) - 재생도 같은 값이다.
func TestSubprojectRmReportsPinnedCards(t *testing.T) {
	f := newPinFixture(t)
	for _, id := range []string{"b1", "run"} {
		if _, err := f.s.PinSubproject(aliceDevice(), pinTo(id, "board")); err != nil {
			t.Fatal(err)
		}
	}
	rawExec(t, f.st, `UPDATE item SET subproject_pin = 'board' WHERE id = 'fin'`)
	rm := subRm("board")
	rm.IdemKey, rm.IdemFP = "k-rm", "f-rm"
	first := f.revise(t, aliceDevice(), rm)
	if first.Pinned == nil || *first.Pinned != (SubprojectPinnedView{Open: 2, Closed: 1}) {
		t.Fatalf("rm 의 고정 셈: %+v", first.Pinned)
	}
	again := f.revise(t, aliceDevice(), rm)
	if !again.Replayed || again.Pinned == nil || *again.Pinned != *first.Pinned {
		t.Fatalf("rm 재생의 고정 셈: %+v", again.Pinned)
	}
	if set := f.revise(t, aliceDevice(), subSet("web", "web")); set.Pinned != nil {
		t.Fatalf("set 응답에 고정 셈이 붙었다: %+v", set.Pinned)
	}
}

// 「풀린 고정」은 그 rm 직전에 **유효했던** 고정만이다: 명부와 겹쳐 가려진 정의(api)에 고정된 카드는 이미 자동으로 읽히므로 그 rm 이
// 푸는 것이 없다 - 셈 없음. 고정이 하나도 없던 이름의 rm 도 셈 없음이다. 셈 없음은 응답의 pinned 칸이 없고 개정 행의 두 칸이 NULL 이다
// (0 을 남기지 않는다 - 그래야 고정 없는 원장의 내림을 rm 이력이 막지 않는다). 재생도 같다.
func TestSubprojectRmCountsOnlyLivePins(t *testing.T) {
	f := newPinFixture(t)
	rawExec(t, f.st, `UPDATE item SET subproject_pin = 'api' WHERE id IN ('b1', 'fin')`)
	nulls := func(name string) string {
		t.Helper()
		return fmt.Sprint(countRows(t, f.st, `SELECT count(*) FROM project_subproject_revision WHERE op = 'rm' AND name = '`+name+
			`' AND pinned_open IS NULL AND pinned_closed IS NULL`), "/", countRows(t, f.st,
			`SELECT count(*) FROM project_subproject_revision WHERE op = 'rm' AND name = '`+name+`'`))
	}
	for _, c := range []struct{ name, why string }{{"api", "가려진 정의(고정 두 장)"}, {"hooks", "고정 없는 정의"}} {
		rm := subRm(c.name)
		rm.IdemKey, rm.IdemFP = "k-"+c.name, "f-"+c.name
		first := f.revise(t, aliceDevice(), rm)
		again := f.revise(t, aliceDevice(), rm)
		raw, _ := json.Marshal(first)
		if first.Pinned != nil || !again.Replayed || again.Pinned != nil || strings.Contains(string(raw), `"pinned"`) {
			t.Fatalf("%s 의 rm 셈: 처음 %+v · 재생 %+v(%v) · %s - 셈이 없어야 한다", c.why, first.Pinned, again.Pinned, again.Replayed, raw)
		}
		if got := nulls(c.name); got != "1/1" {
			t.Fatalf("%s 의 rm 개정 행: 두 칸 NULL 인 행/rm 행 = %s(1/1 이어야 한다)", c.why, got)
		}
	}
}

// 잠금을 안 거친 같은 키의 기록이 「기록 없음」을 본 뒤 · 첫 응답을 남기기 전에 들어오면(store.ErrIdemKeyTaken) 그 시도는 통째로
// 되감기고(고정 · 기록 0), 같은 판정을 한 번 더 지나 승자 기록으로 가른다: 같은 지문이면 그 바이트의 재생, 다르면 409 다 - 500 이 아니다.
func TestPinIdemKeyTakenRereadsTheWinner(t *testing.T) {
	for _, c := range []struct {
		name, fp, code string
	}{{"같은 지문", "fp-K", ""}, {"다른 지문", "fp-other", CodeIdempotencyConflict}} {
		t.Run(c.name, func(t *testing.T) {
			f := newPinFixture(t)
			winner := `{"winner":true}`
			attempts := 0
			f.s.beforeIdemPut = func(attempt int) {
				attempts++
				if attempt == 0 {
					rawExec(t, f.st, `INSERT INTO idempotency(key, fingerprint, status, ctype, body, at)
						VALUES ('K', '`+c.fp+`', 201, 'application/json', '`+winner+`', '`+time.Now().UTC().Format("2006-01-02T15:04:05.000000Z")+`')`)
				}
			}
			before := f.pinLedger(t)
			out, err := f.s.PinSubproject(aliceDevice(), keyedPin(pinTo("b1", "hooks"), "K"))
			switch {
			case c.code == "" && (err != nil || !out.Replayed || string(out.Body) != winner || out.Status != 201): // 상태도 기록 그대로
				t.Fatalf("승자 기록의 재생이어야 한다: %+v %s %v", out, out.Body, err)
			case c.code != "" && subprojectCode(err) != c.code:
				t.Fatalf("다른 지문의 승자: %v - %s 여야 한다", err, c.code)
			}
			if attempts != 1 {
				t.Fatalf("첫 응답 남기기 직전 후크가 %d 번 불렸다(1 - 둘째 시도는 승자를 재생 · 거절해 저장까지 안 간다)", attempts)
			}
			if !strings.HasSuffix(before, " · 멱등 0") {
				t.Fatalf("전제가 깨졌다 - 시작 원장에 멱등 기록이 있다: %s", before)
			}
			want := strings.TrimSuffix(before, "0") + "1" // 승자 기록 하나만 늘었다
			if after := f.pinLedger(t); after != want || pinOf(f, t, "b1") != "" {
				t.Fatalf("되감긴 시도가 원장을 남겼다\n  %s\n→ %s(기대 %s)", before, after, want)
			}
		})
	}
}
